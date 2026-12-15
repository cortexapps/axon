import json
import os
import queue
import threading
import time
import traceback
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
from typing import Any, NamedTuple, Optional
from urllib.parse import quote_plus

import grpc

from generated import (
    common_pb2,
    cortex_api_pb2,
    cortex_api_pb2_grpc,
    cortex_axon_agent_pb2,
    cortex_axon_agent_pb2_grpc,
)

from .agentversion import AGENT_VERSION
from .handler import (
    CortexAnnotation,
    find_annotated_methods,
)
from .hooks import (
    Failure,
    FailureAction,
    FailureHook,
    FailureReason,
    FailureSource,
    InvocationInfo,
)

DEFAULT_MAX_CONCURRENT_HANDLERS = 8
RECONNECT_WAIT_SECONDS = 5
# An agent without failure events may be upgraded while this process stays
# up, so keep asking, but rarely.
UNIMPLEMENTED_RETRY_SECONDS = 300
# How far ahead of the agent's deadline a handler must finish, so its report
# reaches the agent before the agent gives up on it.
DEADLINE_MARGIN_SECONDS = 1.0
# An invocation with less than this share of its timeout left is not started:
# it would most likely be cut off part way, after the agent has reported it
# failed, and a failure hook that retries it would then run it twice.
MIN_START_SHARE = 0.1
# A timeout is blamed on the wait for a free handler, or on a Cortex API
# call, only if that took at least this share of the invocation's timeout.
BLAME_SHARE = 0.1
# A deadline further away than the timeout plus this means the agent's clock
# and this one disagree, and the deadline can't be trusted.
DEADLINE_SKEW_SECONDS = 60.0
REPORT_ATTEMPTS = 3
REPORT_TIMEOUT_SECONDS = 10
REPORT_RETRY_WAIT_SECONDS = 0.5
# After the agent says the work is done, how long the failure event stream
# must stay quiet before run() returns.
DRAIN_QUIET_SECONDS = 1.0


class _Budget(NamedTuple):
    """How long a handler may run."""

    # Seconds until the handler is timed out; None for no limit.
    seconds: Optional[float]
    # The wait before the invocation got here used up a real share of its
    # timeout, so running out of time is not the handler's fault.
    waited: bool
    # Too little time is left to start it at all.
    skip: bool


def _invoke_budget(invoke, now: float) -> _Budget:
    """A handler's own timeout, cut short by the agent's deadline. now is
    wall-clock time, which the deadline is compared against: the agent and
    this process are expected to share a clock."""
    timeout = invoke.timeout_ms / 1000 if invoke.timeout_ms > 0 else None
    if not invoke.HasField("deadline"):
        return _Budget(timeout, False, False)
    remaining = invoke.deadline.ToMicroseconds() / 1e6 - now - DEADLINE_MARGIN_SECONDS
    if timeout is None:
        return _Budget(remaining if remaining > 0 else None, True, remaining <= 0)
    if remaining > timeout + DEADLINE_SKEW_SECONDS:
        return _Budget(timeout, False, False)
    if remaining <= 0 or remaining < timeout * MIN_START_SHARE:
        return _Budget(None, True, True)
    if remaining >= timeout:
        return _Budget(timeout, False, False)
    return _Budget(remaining, timeout - remaining >= timeout * BLAME_SHARE, False)


class _EventStream:
    """The client's side of one DispatchEvents stream. Answers belong to the
    stream their event came on: once it has ended the agent sends its
    unanswered events again on the next one."""

    def __init__(self):
        self.answers = queue.Queue()
        self.closed = threading.Event()

    def requests(self, first):
        yield first
        while (answer := self.answers.get()) is not None:
            yield answer

    def close(self):
        self.closed.set()
        self.answers.put(None)


# TODO Add docstrings
class CortexRequestException(IOError):
    """There was an ambiguous exception that occurred while handling your
    request.
    """

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)


class CortexHTTPError(CortexRequestException):
    """An HTTP error occurred."""


class CortexResponse:
    """
    A class to represent the response from a Cortex API call.

    Attributes:
    -----------
    status_code : int
        The HTTP status code of the response.
    text : str
        The body of the response. In plaintext
    headers : Dict[str, str]
        The headers of the response.
    """

    def __init__(self, status_code: int, text: str, headers: dict[str, str]):
        """
        Constructs all the necessary attributes for the CortexResponse object.

        Parameters:
        -----------
        status_code : int
            The HTTP status code of the response.
        body : str
            The body of the response.
        headers : Dict[str, str]
            The headers of the response.
        """
        self.status_code = status_code
        self.text = text
        self.headers = headers

    def json(self) -> Any:
        """
        Returns the JSON representation of the response body.

        Returns:
        --------
        Any
            The JSON representation of the response body.
        """
        return json.loads(self.text)

    def raise_for_status(self):
        """Raises :class:`HTTPError`, if one occurred."""

        http_error_msg = ''
        if 400 <= self.status_code < 500:
            http_error_msg = f'{self.status_code} Client Error: {self.text}'

        elif 500 <= self.status_code < 600:
            http_error_msg = f'{self.status_code} Server Error: {self.text}'

        if http_error_msg:
            raise CortexHTTPError(http_error_msg)

    @property
    def ok(self):
        """Returns True if :attr:`status_code` is less than 400, False if not.

        This attribute checks if the status code of the response is between
        400 and 600 to see if there was a client error or a server error. If
        the status code is between 200 and 400, this will return True. This
        is **not** a check to see if the response code is ``200 OK``.
        """
        try:
            self.raise_for_status()
        except CortexHTTPError:
            return False
        return True


DEFAULT_MAX_RECEIVE_MESSAGE_SIZE = 4 * 1024 * 1024
MAX_RECEIVE_MESSAGE_SIZE_ENV_VAR = "AXON_GRPC_MAX_RECEIVE_MESSAGE_SIZE"


def _resolve_max_receive_message_size(max_receive_message_size: Optional[int]) -> int:
    if max_receive_message_size is not None:
        return max_receive_message_size

    value = os.environ.get(MAX_RECEIVE_MESSAGE_SIZE_ENV_VAR)
    if not value:
        return DEFAULT_MAX_RECEIVE_MESSAGE_SIZE

    try:
        return int(value)
    except ValueError:
        raise ValueError(
            f"{MAX_RECEIVE_MESSAGE_SIZE_ENV_VAR} must be a whole number of bytes, or -1 for no limit, but is {value!r}"
        ) from None


def _client_message_iterator(initial_message: cortex_axon_agent_pb2.DispatchRequest):
    blocking_queue = queue.Queue()
    blocking_queue.put(initial_message)
    while True:
        message = blocking_queue.get()
        yield message


class AxonClient:
    def __init__(
        self,
        agent_host: str = "localhost",
        agent_port: int = 50051,
        cortex_host: str = None,
        cortex_port: int = None,
        handlers: Optional[list[CortexAnnotation]] = None,
        scope=None,
        max_receive_message_size: Optional[int] = None,
        max_concurrent_handlers: int = DEFAULT_MAX_CONCURRENT_HANDLERS,
        on_failure: Optional[FailureHook] = None,
    ):
        if max_concurrent_handlers < 1:
            raise ValueError("max_concurrent_handlers must be at least 1")

        self.id = str(datetime.now().timestamp())
        self.agent_hostport = f"{agent_host}:{agent_port}"

        cortex_api_host = cortex_host or agent_host
        cortex_api_port = cortex_port or agent_port
        self.cortex_hostport = f"{cortex_api_host}:{cortex_api_port}"

        # gRPC caps received messages at 4MB, which large Cortex API responses
        # can exceed. Sends stay at the gRPC default of no limit.
        self.grpc_channel_options = [
            (
                "grpc.max_receive_message_length",
                _resolve_max_receive_message_size(max_receive_message_size),
            ),
        ]

        self.cortex_channel = grpc.insecure_channel(
            self.cortex_hostport, options=self.grpc_channel_options
        )
        self.cortex_stub = cortex_api_pb2_grpc.CortexApiStub(
            self.cortex_channel)

        self.agent_channel = None
        self.agent_stub = None

        if not scope and not handlers:
            raise ValueError("One of scope (globals()) or handlers required")

        self.handlers = handlers or find_annotated_methods(scope)

        # Handlers run on this pool rather than inline on the dispatch stream,
        # so a slow one does not hold back every invocation behind it. The
        # semaphore stops reading once every worker is busy, which pushes
        # backpressure onto the agent instead of queueing without limit here.
        self._executor = ThreadPoolExecutor(
            max_workers=max_concurrent_handlers,
            thread_name_prefix="axon-handler",
        )
        self._handler_slots = threading.BoundedSemaphore(max_concurrent_handlers)

        # Results are reported on a channel of their own. The dispatch loop
        # closes its channel when the stream fails, and a handler that was
        # running then must still be able to report.
        self._report_channel = grpc.insecure_channel(
            self.agent_hostport, options=self.grpc_channel_options
        )
        self._report_stub = cortex_axon_agent_pb2_grpc.AxonAgentStub(self._report_channel)

        self._closed = threading.Event()
        self._dispatch_call = None

        self.on_failure = on_failure
        # Failure events have their own thread and pool, apart from the
        # handler slots: they arrive exactly when every handler is busy, and
        # must never wait for one to free up.
        self._hook_executor = None
        self._events_thread = None
        self._events_stop = threading.Event()
        self._events_call = None
        self._events_stream = None
        # Events handed to the hook pool and not yet answered, and when the
        # last one arrived.
        self._events_cond = threading.Condition()
        self._events_pending = 0
        self._events_last = 0.0

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()

    def close(self, wait: bool = True):
        """Stops run() and releases the client's threads and connections.
        With wait, handlers and failure hooks that are running finish and
        report first."""
        self._closed.set()
        self._stop_failure_events()
        call = self._dispatch_call
        if call:
            call.cancel()
        self._executor.shutdown(wait=wait, cancel_futures=True)
        if self._hook_executor:
            self._hook_executor.shutdown(wait=wait, cancel_futures=True)
        thread = self._events_thread
        if thread and thread is not threading.current_thread():
            thread.join(timeout=5)
        self._clear_stub()
        self._report_channel.close()
        self.cortex_channel.close()

    def _get_stub(self):
        if not self.agent_stub:
            self.agent_channel = grpc.insecure_channel(
                self.agent_hostport, options=self.grpc_channel_options
            )
            self.agent_stub = cortex_axon_agent_pb2_grpc.AxonAgentStub(
                self.agent_channel
            )
        return self.agent_stub

    def _clear_stub(self):
        if self.agent_stub:
            self.agent_channel.close()
            self.agent_stub = None

    def _register_handlers(self):
        for h in self.handlers:
            options = h.get_handler_options()

            print(f"Registering handler: {h.name}")
            self.agent_stub.RegisterHandler(
                cortex_axon_agent_pb2.RegisterHandlerRequest(
                    dispatch_id=self.id,
                    handler_name=h.name,
                    timeout_ms=h.timeout,
                    options=options,
                )
            )

    def _find_handler(self, name):
        for h in self.handlers:
            if h.name == name:
                return h
        return None

    def _run_failure_hook(self, info: InvocationInfo, failure: Failure) -> FailureAction:
        try:
            action = self.on_failure(info, failure)
        except Exception:
            print(f"Error in on_failure hook for {info.handler_name} (id={info.invocation_id}), dropping it")
            traceback.print_exc()
            return FailureAction.DROP
        if action is None:
            return FailureAction.DROP
        if not isinstance(action, FailureAction):
            print(
                f"on_failure hook for {info.handler_name} (id={info.invocation_id}) returned {action!r}, "
                "not a FailureAction, dropping it"
            )
            return FailureAction.DROP
        return action

    def _answer_failure(self, event, stream: _EventStream):
        # Every event gets an answer. This runs on the hook pool, which
        # swallows exceptions, and an event left unanswered stays pending in
        # the agent and comes back on every reconnect.
        try:
            if stream.closed.is_set():
                # Its answer could no longer be sent, and the agent sends the
                # event again on the next stream: running the hook here too
                # would only run it twice.
                return
            try:
                info = InvocationInfo.from_proto(event.invoke)
                action = self._run_failure_hook(info, Failure.from_proto(event.failure))
            except Exception:
                print(f"Error handling failure event for id={event.invoke.invocation_id}, dropping it")
                traceback.print_exc()
                action = FailureAction.DROP
            stream.answers.put(cortex_axon_agent_pb2.DispatchEventsRequest(
                resolution=cortex_axon_agent_pb2.FailureResolution(
                    invocation_id=event.invoke.invocation_id,
                    action=action.to_proto(),
                )
            ))
        finally:
            with self._events_cond:
                self._events_pending -= 1
                self._events_cond.notify_all()

    def _submit_failure(self, event, stream: _EventStream):
        with self._events_cond:
            self._events_pending += 1
            self._events_last = time.monotonic()
        try:
            self._hook_executor.submit(self._answer_failure, event, stream)
        except BaseException:
            with self._events_cond:
                self._events_pending -= 1
                self._events_cond.notify_all()
            raise

    def _start_failure_events(self):
        if self.on_failure is None or self._closed.is_set():
            return
        if self._events_thread and self._events_thread.is_alive():
            return
        if self._hook_executor is None:
            self._hook_executor = ThreadPoolExecutor(
                max_workers=2, thread_name_prefix="axon-hook"
            )
        self._events_stop.clear()
        self._events_thread = threading.Thread(
            target=self._run_failure_events, name="axon-failure-events", daemon=True
        )
        self._events_thread.start()

    def _stop_failure_events(self):
        self._events_stop.set()
        call = self._events_call
        if call:
            call.cancel()

    def _drain_failure_events(self):
        """Called once the agent has said the work is done: lets failures of
        the last invocations reach the hook, and its answers reach the agent,
        before the stream is closed."""
        thread = self._events_thread
        if not thread or not thread.is_alive():
            return
        started = time.monotonic()
        with self._events_cond:
            while True:
                quiet_for = time.monotonic() - max(started, self._events_last)
                if self._events_pending == 0 and quiet_for >= DRAIN_QUIET_SECONDS:
                    break
                self._events_cond.wait(timeout=0.1)
        # Ending the requests lets the answers already queued go out before
        # the agent sees the stream end.
        self._events_stop.set()
        stream = self._events_stream
        if stream:
            stream.close()
        thread.join(timeout=5)

    def _run_failure_events(self):
        # A channel of its own, so the dispatch loop resetting its channel
        # after an error doesn't cut this stream too.
        channel = grpc.insecure_channel(
            self.agent_hostport, options=self.grpc_channel_options
        )
        stub = cortex_axon_agent_pb2_grpc.AxonAgentStub(channel)
        unimplemented = False
        try:
            while not self._events_stop.is_set():
                stream = _EventStream()
                self._events_stream = stream
                wait = RECONNECT_WAIT_SECONDS
                call = None
                try:
                    call = stub.DispatchEvents(stream.requests(
                        cortex_axon_agent_pb2.DispatchEventsRequest(
                            dispatch_id=self.id, client_version=AGENT_VERSION
                        )
                    ))
                    self._events_call = call
                    if self._events_stop.is_set():
                        # Stopped while connecting, before there was a call
                        # for _stop_failure_events to cancel.
                        call.cancel()
                    for event in call:
                        unimplemented = False
                        # Anything else is from a newer agent: ignore it.
                        if event.HasField("invoke"):
                            self._submit_failure(event, stream)
                except grpc.RpcError as e:
                    if self._events_stop.is_set():
                        return
                    if e.code() == grpc.StatusCode.UNIMPLEMENTED:
                        if not unimplemented:
                            print("Agent does not send failure events, upgrade the agent to use on_failure")
                        unimplemented = True
                        wait = UNIMPLEMENTED_RETRY_SECONDS
                    else:
                        print(f"Failure event stream ended ({e.code()}), reconnecting in {wait} seconds...")
                except Exception:
                    # This thread is the only reader of failure events, so
                    # nothing may end it for good.
                    if self._events_stop.is_set():
                        return
                    print(f"Error on the failure event stream, reconnecting in {wait} seconds...")
                    traceback.print_exc()
                finally:
                    stream.close()
                    if call is not None:
                        # Does nothing to a stream that has already ended.
                        call.cancel()
                self._events_stop.wait(wait)
        finally:
            channel.close()

    def _handler_context(self, args, timeout_ms: float = 0):
        return HandlerContext(self.cortex_stub, args, timeout_ms)

    def _submit_handler(self, handler_to_invoke, invoke):
        # Blocks once every worker is busy. That is deliberate: the agent then
        # sees its own queue fill rather than this process growing without
        # bound, and the dispatch stream stays readable up to that point.
        self._handler_slots.acquire()
        try:
            future = self._executor.submit(
                self._invoke_handler, handler_to_invoke, invoke
            )
        except BaseException:
            self._handler_slots.release()
            raise
        future.add_done_callback(lambda _: self._handler_slots.release())

    def _invoke_handler(self, handler_to_invoke, invoke):
        now = datetime.now()
        started = time.monotonic()
        # Worked out here, when the handler is about to start, and nowhere
        # earlier: time can pass between a check and the start.
        budget = _invoke_budget(invoke, time.time())
        if budget.skip:
            # The agent reports this one as failed, if it hasn't already;
            # running it now could duplicate work a failure hook is replaying.
            message = "invocation ran out of time waiting for a free handler and was not started"
            print(f"Dispatch handler SKIPPED {invoke.handler_name} (id={invoke.invocation_id}): {message}")
            self._report(cortex_axon_agent_pb2.ReportInvocationRequest(
                handler_invoke=invoke,
                start_client_timestamp=now,
                duration_ms=0,
                error=common_pb2.Error(code="timeout", message=message),
                failure=Failure(
                    reason=FailureReason.TIMEOUT, source=FailureSource.RUNTIME, message=message
                ).to_proto(),
            ))
            return

        print(
            f"Dispatch handler START {invoke.handler_name} (id={invoke.invocation_id}) reason={invoke.reason}"
        )
        handler_err = None
        handler_result = None
        failure = None
        result = None
        limit = budget.seconds
        limit_ms = round(limit * 1000) if limit else 0
        ctx = self._handler_context(invoke.args, limit * 1000 if limit else 0)
        # A Cortex API call counts as the cause of a timeout only if it held
        # the handler up for a real share of its time.
        api_blame_seconds = limit * BLAME_SHARE if limit else 0.0
        duration_ms = 0

        # A Python thread can't be stopped, so at the deadline the timer
        # reports the timeout itself and the handler's eventual result is
        # dropped. Whichever finishes first claims the invocation, by taking
        # this lock, which is never released.
        claimed = threading.Lock()

        def claim() -> bool:
            return claimed.acquire(blocking=False)

        def on_timeout():
            if not claim():
                return
            source = FailureSource.APPLICATION
            message = f"handler did not finish within {limit_ms}ms"
            if ctx.blocked_on_api(api_blame_seconds):
                source = FailureSource.RUNTIME
                message += " while waiting on a Cortex API call"
            elif budget.waited:
                source = FailureSource.RUNTIME
                message = (
                    f"invocation waited for a free handler, which left {limit_ms}ms of its "
                    f"{invoke.timeout_ms}ms timeout, and ran out of time"
                )
            print(f"Dispatch handler TIMEOUT {invoke.handler_name} (id={invoke.invocation_id}): {message}")
            self._report(cortex_axon_agent_pb2.ReportInvocationRequest(
                handler_invoke=invoke,
                start_client_timestamp=now,
                duration_ms=int((time.monotonic() - started) * 1000),
                error=common_pb2.Error(code="timeout", message=message),
                failure=Failure(reason=FailureReason.TIMEOUT, source=source, message=message).to_proto(),
                logs=list(ctx.logs),
            ))

        timer = None
        if limit:
            timer = threading.Timer(limit, on_timeout)
            timer.daemon = True
            timer.start()

        try:
            result = handler_to_invoke(ctx)
            duration_ms = int(
                (datetime.now() - now).total_seconds() * 1000
            )
            if result:
                handler_result = cortex_axon_agent_pb2.InvokeResult(
                    value=str(result)
                )
            print(f"Dispatch handler SUCCESS {invoke.handler_name} (id={invoke.invocation_id}) in {round((datetime.now() - now).total_seconds() * 1000, 1)}ms. Returned result={result is not None}")
        except Exception as e:
            print(f"Dispatch handler ERROR {invoke.handler_name} (id={invoke.invocation_id}) in {round((datetime.now() - now).total_seconds() * 1000, 1)}ms. Error={e}")
            traceback.print_exc()
            duration_ms = int((time.monotonic() - started) * 1000)
            handler_err = common_pb2.Error(
                code="unexpected", message="Error calling handler: " + str(e)
            )
            if ctx.api_hit_deadline():
                # The handler's time ran out inside a Cortex API call, and it
                # let that error through.
                at_fault = ctx.blocked_on_api(api_blame_seconds) or budget.waited
                failure = Failure(
                    reason=FailureReason.TIMEOUT,
                    source=FailureSource.RUNTIME if at_fault else FailureSource.APPLICATION,
                    message=f"handler ran out of its {limit_ms}ms in a Cortex API call: {e}",
                )
            else:
                failure = Failure(
                    reason=FailureReason.HANDLER_ERROR,
                    source=FailureSource.APPLICATION,
                    message=str(e),
                )

        if timer:
            timer.cancel()
        if not claim():
            print(f"Dispatch handler {invoke.handler_name} (id={invoke.invocation_id}) finished after its timeout, result dropped")
            return

        self._report(cortex_axon_agent_pb2.ReportInvocationRequest(
            handler_invoke=invoke,
            start_client_timestamp=now,
            duration_ms=duration_ms,
            result=handler_result,
            error=handler_err,
            # The agent sends the failure back to on_failure, so it is
            # handled the same way as failures only the agent can see.
            failure=failure.to_proto() if failure else None,
            logs=ctx.logs,
        ))

    def _report(self, invoke_info):
        # A failure here must not escape the worker: the dispatch loop is no
        # longer in the call path, so an exception would be swallowed by the
        # future and the invocation would look like it vanished. A report the
        # agent never gets becomes a timeout there, so it is worth retrying;
        # the agent ignores a second report for the same invocation.
        invocation_id = invoke_info.handler_invoke.invocation_id
        for attempt in range(1, REPORT_ATTEMPTS + 1):
            try:
                report_response = self._report_stub.ReportInvocation(
                    invoke_info, timeout=REPORT_TIMEOUT_SECONDS
                )
            except Exception as e:
                retryable = isinstance(e, grpc.RpcError) and e.code() in (
                    grpc.StatusCode.UNAVAILABLE,
                    grpc.StatusCode.DEADLINE_EXCEEDED,
                )
                if retryable and attempt < REPORT_ATTEMPTS and not self._closed.is_set():
                    print(f"Error reporting invocation {invocation_id} ({e.code()}), trying again")
                    time.sleep(REPORT_RETRY_WAIT_SECONDS * attempt)
                    continue
                print(f"Error reporting invocation {invocation_id}: {e}")
                traceback.print_exc()
                return
            if report_response.error and report_response.error.code:
                print(
                    f"Error reporting invocation: {report_response.error}"
                )
            return

    def run(self):
        self._start_failure_events()
        try:
            if self._run_dispatch():
                self._drain_failure_events()
        finally:
            self._stop_failure_events()

    def _run_dispatch(self) -> bool:
        """Runs until the agent says the work is done, which returns True, or
        the client is closed."""
        registered = False
        while not self._closed.is_set():
            stub = self._get_stub()
            try:
                if not registered:
                    self._register_handlers()
                    registered = True

                initial_message = cortex_axon_agent_pb2.DispatchRequest(
                    dispatch_id=self.id,
                    client_version=AGENT_VERSION,
                    failure_events=self.on_failure is not None,
                )
                self._dispatch_call = stub.Dispatch(
                    _client_message_iterator(initial_message)
                )
                for response in self._dispatch_call:

                    if response.type == cortex_axon_agent_pb2.DISPATCH_MESSAGE_INVOKE:
                        invoke = response.invoke
                        handler_to_invoke = self._find_handler(
                            invoke.handler_name)
                        if not handler_to_invoke:
                            print(f"Unknown handler: {invoke.handler_name}")
                            continue
                        self._submit_handler(handler_to_invoke, invoke)
                    elif (
                        response.type == cortex_axon_agent_pb2.DISPATCH_MESSAGE_WORK_COMPLETED
                    ):
                        print("Work completed, shutting down...")
                        return True
                    else:
                        print(f"Unknown message type: {response.type}")

                print("Response stream disconnected... retrying in 5 seconds...")
                self._closed.wait(5)
            except Exception as e:
                if self._closed.is_set():
                    break
                print("Error calling axon server, retrying in 5 seconds...")
                print(e)
                traceback.print_exc()
                self._clear_stub()
                registered = False
                self._closed.wait(5)
                continue
        return False


class HandlerContext:

    api: cortex_api_pb2_grpc.CortexApiStub
    logs: list[cortex_axon_agent_pb2.Log]
    args: dict
    obj: dict[str, Any]

    def __init__(self, api: cortex_api_pb2_grpc.CortexApiStub, args: dict, timeout_ms: float = 0):
        self.api = api
        self.args = args
        self.logs = []
        self.obj = {}
        # Without a deadline, a Cortex API call that never returns holds its
        # worker after the agent has given up on the invocation, and once
        # every worker is held the client stops taking new invocations.
        self.deadline = time.monotonic() + timeout_ms / 1000 if timeout_ms > 0 else None
        # When each Cortex API call that is running started, and how long the
        # longest one that the deadline cut short had run. A timeout while
        # the handler was held up in one is Axon's fault, not the handler's.
        self._api_lock = threading.Lock()
        self._api_calls: dict[object, float] = {}
        self._api_cut_short_after: Optional[float] = None

    def api_hit_deadline(self) -> bool:
        """Whether the handler's deadline ended a Cortex API call."""
        with self._api_lock:
            return self._api_cut_short_after is not None

    def blocked_on_api(self, min_seconds: float = 0.0) -> bool:
        """Whether a Cortex API call has held the handler up for at least
        min_seconds: one still running, or one the deadline cut short."""
        now = time.monotonic()
        with self._api_lock:
            waits = [now - started for started in self._api_calls.values()]
            if self._api_cut_short_after is not None:
                waits.append(self._api_cut_short_after)
        return any(wait >= min_seconds for wait in waits)

    def log(self, message: str, level="INFO"):
        """
        Log a message with a given level.
        :param message:
        :param level:
        """
        self.logs.append(
            cortex_axon_agent_pb2.Log(
                timestamp=datetime.now(), level=level, message=message
            )
        )
        print(f"{level}: {message}")

    def cortex_api_call(
        self, path: str, method: str, body: str = None, content_type: str = "application/json", params: dict[str, str] = None
    ) -> CortexResponse:
        if params:
            encoded_params = {k: quote_plus(v) for k, v in params.items()}
            query_string = "&".join(f"{k}={v}" for k, v in encoded_params.items())
            path = f"{path}?{query_string}"

        request = cortex_api_pb2.CallRequest(
            method=method,
            path=path,
            body=body,
            content_type=content_type,
        )
        timeout = None
        if self.deadline is not None:
            timeout = max(self.deadline - time.monotonic(), 0)
        call = object()
        started = time.monotonic()
        with self._api_lock:
            self._api_calls[call] = started
        try:
            response = self.api.Call(request, timeout=timeout)
        except grpc.RpcError as e:
            # Only the handler's own deadline counts. The agent can answer
            # DEADLINE_EXCEEDED for its own reasons, long before it.
            ended = time.monotonic()
            if (
                e.code() == grpc.StatusCode.DEADLINE_EXCEEDED
                and self.deadline is not None
                and ended >= self.deadline - 0.05
            ):
                # Recorded before the call leaves _api_calls, so a timeout
                # check never sees neither.
                with self._api_lock:
                    self._api_cut_short_after = max(self._api_cut_short_after or 0.0, ended - started)
            raise
        finally:
            with self._api_lock:
                del self._api_calls[call]
        return CortexResponse(response.status_code, response.body, response.headers)
