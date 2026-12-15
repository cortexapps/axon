import contextlib
import queue
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import grpc
import pytest

import cortex_axon.axon_client as axon_client
from cortex_axon import (
    AxonClient,
    FailureAction,
    FailureReason,
    FailureSource,
)
from cortex_axon.handler import CortexWebhook
from generated import (
    common_pb2,
    cortex_api_pb2,
    cortex_api_pb2_grpc,
    cortex_axon_agent_pb2,
    cortex_axon_agent_pb2_grpc,
)

HANDLER = "my_hooked_webhook"


class HookAgent(cortex_axon_agent_pb2_grpc.AxonAgentServicer):
    """Sends a fixed set of invocations and failure events, then holds both
    streams open, recording what the client sends back."""

    def __init__(self, invokes=(), events=(), events_code=None, resend_events=False,
                 drop_first_events_stream=False, work_completed=False):
        self.invokes = list(invokes)
        self.events = list(events)
        self.events_code = events_code
        # Send the same events on every stream, as the real agent does for
        # ones that were never answered.
        self.resend_events = resend_events
        # Fail the first events stream once a hook has started.
        self.drop_first_events_stream = drop_first_events_stream
        self.hook_started = threading.Event()
        self.work_completed = work_completed
        self.report_codes = []
        self.dispatch_requests = queue.Queue()
        self.events_requests = queue.Queue()
        self.resolutions = queue.Queue()
        # (which events stream, invocation id) for each resolution.
        self.resolution_streams = queue.Queue()
        self.events_calls = 0
        self.reports = queue.Queue()
        self.stop = threading.Event()

    def RegisterHandler(self, request, context):
        return cortex_axon_agent_pb2.RegisterHandlerResponse(
            error=common_pb2.Error(code="0", message="OK"),
            id=request.dispatch_id,
        )

    def Dispatch(self, request_iterator, context):
        request = next(request_iterator)
        self.dispatch_requests.put(request)
        for invoke in self.invokes:
            yield cortex_axon_agent_pb2.DispatchMessage(
                type=cortex_axon_agent_pb2.DISPATCH_MESSAGE_INVOKE,
                invoke=invoke,
            )
        self.invokes = []
        if self.work_completed:
            yield cortex_axon_agent_pb2.DispatchMessage(
                type=cortex_axon_agent_pb2.DISPATCH_MESSAGE_WORK_COMPLETED,
            )
            return
        self.stop.wait(timeout=10)

    def DispatchEvents(self, request_iterator, context):
        self.events_calls += 1
        call = self.events_calls
        if self.events_code:
            context.abort(self.events_code, "not here")
        self.events_requests.put(next(request_iterator))

        def read_answers():
            # Ends with an error when the client goes away at teardown.
            with contextlib.suppress(Exception):
                for request in request_iterator:
                    if request.HasField("resolution"):
                        self.resolution_streams.put((call, request.resolution.invocation_id))
                        self.resolutions.put(request.resolution)

        threading.Thread(target=read_answers, daemon=True).start()
        events = self.events
        if not self.resend_events:
            self.events = []
        yield from events
        if self.drop_first_events_stream and call == 1:
            self.hook_started.wait(timeout=5)
            context.abort(grpc.StatusCode.UNAVAILABLE, "blip")
        self.stop.wait(timeout=10)

    def ReportInvocation(self, request, context):
        if self.report_codes:
            context.abort(self.report_codes.pop(0), "not now")
        self.reports.put(request)
        return cortex_axon_agent_pb2.ReportInvocationResponse()


class SlowApi(cortex_api_pb2_grpc.CortexApiServicer):
    def __init__(self):
        self.release = threading.Event()

    def Call(self, request, context):
        self.release.wait(timeout=10)
        context.abort(grpc.StatusCode.UNAVAILABLE, "too late")


def invoke(invocation_id="1", timeout_ms=0, deadline_in=None, **args):
    msg = cortex_axon_agent_pb2.DispatchHandlerInvoke(
        invocation_id=invocation_id,
        handler_id=HANDLER,
        handler_name=HANDLER,
        reason=cortex_axon_agent_pb2.WEBHOOK,
        timeout_ms=timeout_ms,
        args=args,
    )
    if deadline_in is not None:
        msg.deadline.FromMicroseconds(int((time.time() + deadline_in) * 1e6))
    return msg


def failure_event(invocation_id, attempt=1, **args):
    msg = invoke(invocation_id, **args)
    msg.attempt = attempt
    return cortex_axon_agent_pb2.DispatchEvent(
        invoke=msg,
        failure=cortex_axon_agent_pb2.InvocationFailure(
            reason=cortex_axon_agent_pb2.NO_RESOURCES,
            source=cortex_axon_agent_pb2.RUNTIME,
            message="dispatch queue is full",
            caller_rejected=True,
        ),
    )


def serve(servicer, add):
    server = grpc.server(ThreadPoolExecutor(max_workers=8))
    port = server.add_insecure_port("127.0.0.1:0")
    add(servicer, server)
    server.start()
    return server, port


class Hooks:
    def __init__(self, action=None):
        self.action = action
        self.failures = queue.Queue()

    def on_failure(self, info, failure):
        self.failures.put((info, failure))
        return self.action


@pytest.fixture
def run_client():
    servers = []
    agents = []
    clients = []

    def start(agent, handler, hooks=None, api=None, max_concurrent_handlers=4, late_hook=False):
        server, port = serve(agent, cortex_axon_agent_pb2_grpc.add_AxonAgentServicer_to_server)
        servers.append(server)
        agents.append(agent)
        api_port = port
        if api:
            api_server, api_port = serve(api, cortex_api_pb2_grpc.add_CortexApiServicer_to_server)
            servers.append(api_server)

        webhook = CortexWebhook(id="hook")
        webhook.set_func(handler)
        client = AxonClient(
            agent_host="127.0.0.1",
            agent_port=port,
            cortex_host="127.0.0.1",
            cortex_port=api_port,
            handlers=[webhook],
            max_concurrent_handlers=max_concurrent_handlers,
            on_failure=hooks.on_failure if hooks and not late_hook else None,
        )
        if late_hook:
            client.on_failure = hooks.on_failure
        client.run_thread = threading.Thread(target=client.run, daemon=True)
        client.run_thread.start()
        clients.append(client)
        return client

    yield start
    for agent in agents:
        agent.stop.set()
    # Waits for handler and hook threads, so none is still printing when the
    # interpreter exits.
    for client in clients:
        client.close()
        client.run_thread.join(timeout=5)
    for server in servers:
        server.stop(grace=None)


def returns_ok():
    # Handlers are found by their function's name.
    def my_hooked_webhook(ctx):
        return "ok"

    return my_hooked_webhook


def reported_failure(agent):
    report = agent.reports.get(timeout=5)
    return report.failure if report.HasField("failure") else None


def test_success_reports_no_failure(run_client):
    agent = HookAgent(invokes=[invoke(body="payload")])

    def my_hooked_webhook(ctx):
        return "ok"

    run_client(agent, my_hooked_webhook, Hooks())

    assert reported_failure(agent) is None


def test_handler_error_is_reported_not_hooked_locally(run_client):
    hooks = Hooks(action=FailureAction.RETRY)
    agent = HookAgent(invokes=[invoke(body="payload")])

    def my_hooked_webhook(ctx):
        raise ValueError("ohnoes")

    run_client(agent, my_hooked_webhook, hooks)

    failure = reported_failure(agent)
    assert failure.reason == FailureReason.HANDLER_ERROR
    assert failure.source == FailureSource.APPLICATION
    assert failure.message == "ohnoes"
    # The agent sends it back as an event; the SDK doesn't run the hook itself.
    with pytest.raises(queue.Empty):
        hooks.failures.get(timeout=0.5)


def test_api_timeout_is_reported_as_runtime(run_client):
    api = SlowApi()
    agent = HookAgent(invokes=[invoke(timeout_ms=200)])

    def my_hooked_webhook(ctx):
        ctx.cortex_api_call("/api/v1/slow", "GET")

    try:
        run_client(agent, my_hooked_webhook, Hooks(), api=api)
        failure = reported_failure(agent)
    finally:
        api.release.set()
    assert failure.reason == FailureReason.TIMEOUT
    assert failure.source == FailureSource.RUNTIME


def test_slow_handler_is_reported_as_application_timeout(run_client):
    agent = HookAgent(invokes=[invoke(timeout_ms=200)])
    finished = threading.Event()

    def my_hooked_webhook(ctx):
        time.sleep(0.6)
        finished.set()

    run_client(agent, my_hooked_webhook, Hooks())

    report = agent.reports.get(timeout=5)
    assert report.error.code == "timeout"
    assert report.failure.reason == FailureReason.TIMEOUT
    assert report.failure.source == FailureSource.APPLICATION

    # The late finish is dropped: no second report.
    assert finished.wait(timeout=5)
    time.sleep(0.2)
    assert agent.reports.empty()


def test_expired_invocation_is_reported_not_started(run_client):
    """The agent has reported, or is about to report, an invocation past its
    deadline, so the SDK must not run it: a failure hook may be replaying
    it."""
    ran = queue.Queue()
    agent = HookAgent(invokes=[
        invoke("stale", timeout_ms=10000, deadline_in=0.5),
        invoke("fresh", timeout_ms=10000, deadline_in=60),
    ])

    def my_hooked_webhook(ctx):
        ran.put(ctx.args)

    run_client(agent, my_hooked_webhook, Hooks())

    reports = {r.handler_invoke.invocation_id: r for r in (agent.reports.get(timeout=5) for _ in range(2))}
    assert reports["stale"].failure.reason == FailureReason.TIMEOUT
    assert reports["stale"].failure.source == FailureSource.RUNTIME
    assert not reports["fresh"].HasField("failure")
    assert ran.qsize() == 1


def test_invocation_with_too_little_time_left_is_not_started(run_client):
    """Half a second of a one-minute timeout is left: the handler could only
    be cut off part way, after which a retry would run it a second time."""
    ran = threading.Event()
    agent = HookAgent(invokes=[invoke(timeout_ms=60000, deadline_in=1.5)])

    def my_hooked_webhook(ctx):
        ran.set()

    run_client(agent, my_hooked_webhook, Hooks())

    failure = reported_failure(agent)
    assert failure.reason == FailureReason.TIMEOUT
    assert failure.source == FailureSource.RUNTIME
    assert not ran.is_set()


def test_timeout_after_a_long_wait_is_runtime(run_client):
    # A quarter of its 2s is left: enough to start, but the wait is to blame.
    agent = HookAgent(invokes=[invoke(timeout_ms=2000, deadline_in=1.5)])
    release = threading.Event()

    def my_hooked_webhook(ctx):
        release.wait(timeout=5)

    try:
        run_client(agent, my_hooked_webhook, Hooks())
        report = agent.reports.get(timeout=5)
    finally:
        release.set()
    assert report.failure.reason == FailureReason.TIMEOUT
    assert report.failure.source == FailureSource.RUNTIME
    assert "waited for a free handler" in report.failure.message
    # The time the handler really had, not its nominal timeout.
    assert report.duration_ms < 1500


def budget_for(timeout_ms, remaining=None):
    msg = invoke(timeout_ms=timeout_ms)
    if remaining is not None:
        msg.deadline.FromMicroseconds(int((1000 + remaining + axon_client.DEADLINE_MARGIN_SECONDS) * 1e6))
    return axon_client._invoke_budget(msg, 1000)


@pytest.mark.parametrize(
    "timeout_ms, remaining, seconds, waited, skip",
    [
        # No deadline, from an older agent: the timeout alone.
        (2000, None, 2.0, False, False),
        (0, None, None, False, False),
        # The deadline leaves the whole timeout.
        (2000, 6.0, 2.0, False, False),
        (2000, 2.0, 2.0, False, False),
        # A short wait: the handler loses a little, and is still to blame.
        (2000, 1.9, 1.9, False, False),
        # At the share where the wait takes the blame.
        (2000, 1.8, 1.8, True, False),
        (2000, 0.5, 0.5, True, False),
        # At the least it can start with, and just under it.
        (2000, 0.2, 0.2, True, False),
        (2000, 0.19, None, True, True),
        (2000, 0.0, None, True, True),
        (2000, -3.0, None, True, True),
        # No timeout of its own: the deadline is the only limit.
        (0, 3.0, 3.0, True, False),
        (0, -1.0, None, True, True),
        # A deadline too far off to be real means the clocks disagree.
        (2000, 3600.0, 2.0, False, False),
    ],
)
def test_invoke_budget(timeout_ms, remaining, seconds, waited, skip):
    budget = budget_for(timeout_ms, remaining)
    assert budget.seconds == pytest.approx(seconds)
    assert (budget.waited, budget.skip) == (waited, skip)


class QuickApi(cortex_api_pb2_grpc.CortexApiServicer):
    def __init__(self, code=None):
        self.code = code

    def Call(self, request, context):
        if self.code:
            context.abort(self.code, "no")
        return cortex_api_pb2.CallResponse(status_code=200, body="{}")


def test_overrun_made_of_quick_api_calls_is_application(run_client):
    """A call being open when the time runs out doesn't make it the cause."""
    agent = HookAgent(invokes=[invoke(timeout_ms=1000)])

    def my_hooked_webhook(ctx):
        end = time.monotonic() + 1.5
        while time.monotonic() < end:
            ctx.cortex_api_call("/api/v1/quick", "GET")

    run_client(agent, my_hooked_webhook, Hooks(), api=QuickApi())

    failure = reported_failure(agent)
    assert failure.reason == FailureReason.TIMEOUT
    assert failure.source == FailureSource.APPLICATION


def test_api_deadline_error_from_the_agent_is_not_a_timeout(run_client):
    """The agent can answer DEADLINE_EXCEEDED long before the handler's own
    deadline. A handler that then fails for another reason simply failed."""
    agent = HookAgent(invokes=[invoke(timeout_ms=5000)])

    def my_hooked_webhook(ctx):
        with contextlib.suppress(grpc.RpcError):
            ctx.cortex_api_call("/api/v1/slow-upstream", "GET")
        raise ValueError("unrelated")

    run_client(agent, my_hooked_webhook, Hooks(), api=QuickApi(grpc.StatusCode.DEADLINE_EXCEEDED))

    failure = reported_failure(agent)
    assert failure.reason == FailureReason.HANDLER_ERROR
    assert failure.source == FailureSource.APPLICATION
    assert failure.message == "unrelated"


def test_timeout_report_carries_the_logs_so_far(run_client):
    agent = HookAgent(invokes=[invoke(timeout_ms=200)])
    release = threading.Event()

    def my_hooked_webhook(ctx):
        ctx.log("got this far")
        release.wait(timeout=5)

    try:
        run_client(agent, my_hooked_webhook, Hooks())
        report = agent.reports.get(timeout=5)
    finally:
        release.set()
    assert report.error.code == "timeout"
    assert [log.message for log in report.logs] == ["got this far"]


def test_handler_finishing_at_its_deadline_is_reported_once(run_client):
    """The timer and the handler race to report; exactly one may win."""
    count = 30
    agent = HookAgent(invokes=[invoke(str(i), timeout_ms=100) for i in range(count)])

    def my_hooked_webhook(ctx):
        time.sleep(0.1)

    run_client(agent, my_hooked_webhook, Hooks(), max_concurrent_handlers=count)

    ids = [agent.reports.get(timeout=5).handler_invoke.invocation_id for _ in range(count)]
    time.sleep(0.5)
    while not agent.reports.empty():
        ids.append(agent.reports.get().handler_invoke.invocation_id)
    assert sorted(ids, key=int) == [str(i) for i in range(count)]


def test_slot_is_freed_when_a_timed_out_handler_finishes(run_client):
    agent = HookAgent(invokes=[invoke("slow", timeout_ms=200), invoke("next", timeout_ms=5000)])

    def my_hooked_webhook(ctx):
        if not ran.is_set():
            ran.set()
            time.sleep(0.6)
        return "done"

    ran = threading.Event()
    run_client(agent, my_hooked_webhook, Hooks(), max_concurrent_handlers=1)

    first, second = agent.reports.get(timeout=5), agent.reports.get(timeout=5)
    assert first.handler_invoke.invocation_id == "slow"
    assert first.failure.reason == FailureReason.TIMEOUT
    assert second.handler_invoke.invocation_id == "next"
    assert second.result.value == "done"


def test_result_is_reported_after_the_dispatch_stream_resets(run_client):
    """The dispatch loop closes its channel when the stream fails. A handler
    that was running then must not lose its result: the agent would report
    it as timed out, and a hook would retry work that succeeded."""
    started = threading.Event()

    class DropsDispatch(HookAgent):
        def Dispatch(self, request_iterator, context):
            first = not started.is_set()
            yield from super().Dispatch(request_iterator, context) if not first else self.once(request_iterator, context)

        def once(self, request_iterator, context):
            next(request_iterator)
            yield cortex_axon_agent_pb2.DispatchMessage(
                type=cortex_axon_agent_pb2.DISPATCH_MESSAGE_INVOKE, invoke=invoke("in-flight"),
            )
            started.wait(timeout=5)
            context.abort(grpc.StatusCode.UNAVAILABLE, "blip")

    agent = DropsDispatch()

    def my_hooked_webhook(ctx):
        started.set()
        time.sleep(0.5)
        return "ok"

    run_client(agent, my_hooked_webhook, Hooks())

    report = agent.reports.get(timeout=5)
    assert report.handler_invoke.invocation_id == "in-flight"
    assert report.result.value == "ok"


def test_report_is_retried_when_the_agent_is_unavailable(run_client, monkeypatch):
    monkeypatch.setattr(axon_client, "REPORT_RETRY_WAIT_SECONDS", 0.05)
    agent = HookAgent(invokes=[invoke("r1")])
    agent.report_codes = [grpc.StatusCode.UNAVAILABLE, grpc.StatusCode.UNAVAILABLE]

    run_client(agent, returns_ok(), Hooks())

    assert agent.reports.get(timeout=5).result.value == "ok"
    assert agent.report_codes == []


def test_report_that_fails_does_not_stop_later_invocations(run_client):
    agent = HookAgent(invokes=[invoke("lost"), invoke("kept")])
    agent.report_codes = [grpc.StatusCode.INTERNAL]

    run_client(agent, returns_ok(), Hooks(), max_concurrent_handlers=1)

    assert agent.reports.get(timeout=5).handler_invoke.invocation_id == "kept"


def test_unknown_handler_does_not_reset_the_stream(run_client):
    other = invoke("other")
    other.handler_name = "not_registered"
    agent = HookAgent(invokes=[other, invoke("known")])

    run_client(agent, returns_ok(), Hooks())

    assert agent.reports.get(timeout=5).handler_invoke.invocation_id == "known"
    assert agent.dispatch_requests.qsize() == 1


def test_failure_event_runs_hook_and_answers(run_client):
    hooks = Hooks(action=FailureAction.RETRY)
    agent = HookAgent(events=[failure_event("lost-1", attempt=2, body="payload")])

    run_client(agent, lambda ctx: None, hooks)

    first = agent.events_requests.get(timeout=5)
    assert first.dispatch_id
    assert not first.HasField("resolution")

    info, failure = hooks.failures.get(timeout=5)
    assert info.invocation_id == "lost-1"
    assert info.args == {"body": "payload"}
    assert info.attempt == 2
    assert failure.reason == FailureReason.NO_RESOURCES
    assert failure.source == FailureSource.RUNTIME
    assert failure.caller_rejected

    answer = agent.resolutions.get(timeout=5)
    assert answer.invocation_id == "lost-1"
    assert answer.action == cortex_axon_agent_pb2.FAILURE_ACTION_RETRY


def test_hook_returning_nothing_drops(run_client):
    agent = HookAgent(events=[failure_event("lost-1")])
    run_client(agent, lambda ctx: None, Hooks(action=None))

    assert agent.resolutions.get(timeout=5).action == cortex_axon_agent_pb2.FAILURE_ACTION_DROP


def test_hook_errors_drop_and_are_contained(run_client):
    agent = HookAgent(events=[failure_event("lost-1"), failure_event("lost-2")])

    class Broken(Hooks):
        def on_failure(self, info, failure):
            raise RuntimeError("hook bug")

    run_client(agent, lambda ctx: None, Broken())

    answers = [agent.resolutions.get(timeout=5) for _ in range(2)]
    assert {a.invocation_id for a in answers} == {"lost-1", "lost-2"}
    assert all(a.action == cortex_axon_agent_pb2.FAILURE_ACTION_DROP for a in answers)


def test_unknown_reason_and_source_from_newer_agent_still_run_hook(run_client):
    ev = failure_event("future-1")
    ev.failure.reason = 99
    ev.failure.source = 98
    agent = HookAgent(events=[ev])
    hooks = Hooks(action=FailureAction.RETRY)

    run_client(agent, lambda ctx: None, hooks)

    info, failure = hooks.failures.get(timeout=5)
    assert info.invocation_id == "future-1"
    assert failure.reason == FailureReason.UNSPECIFIED
    assert failure.source == FailureSource.UNSPECIFIED
    answer = agent.resolutions.get(timeout=5)
    assert answer.action == cortex_axon_agent_pb2.FAILURE_ACTION_RETRY


@pytest.mark.parametrize("returned", ["retry", True, 2])
def test_hook_returning_a_non_action_drops(run_client, returned):
    agent = HookAgent(events=[failure_event("odd-1")])

    run_client(agent, lambda ctx: None, Hooks(action=returned))

    answer = agent.resolutions.get(timeout=5)
    assert answer.invocation_id == "odd-1"
    assert answer.action == cortex_axon_agent_pb2.FAILURE_ACTION_DROP


def test_event_that_cannot_be_read_is_still_answered(run_client, monkeypatch):
    """Anything that goes wrong before the hook runs still answers DROP, so
    the event doesn't stay pending in the agent."""
    import cortex_axon.axon_client as axon_client

    def broken(invoke):
        raise RuntimeError("cannot read event")

    monkeypatch.setattr(axon_client.InvocationInfo, "from_proto", staticmethod(broken))
    agent = HookAgent(events=[failure_event("bad-1")])
    hooks = Hooks(action=FailureAction.RETRY)

    run_client(agent, lambda ctx: None, hooks)

    answer = agent.resolutions.get(timeout=5)
    assert answer.invocation_id == "bad-1"
    assert answer.action == cortex_axon_agent_pb2.FAILURE_ACTION_DROP
    assert hooks.failures.empty()


def test_dispatch_request_advertises_failure_events(run_client):
    with_hooks = HookAgent()
    run_client(with_hooks, lambda ctx: None, Hooks())
    assert with_hooks.dispatch_requests.get(timeout=5).failure_events

    without_hooks = HookAgent()
    run_client(without_hooks, lambda ctx: None)
    assert not without_hooks.dispatch_requests.get(timeout=5).failure_events
    assert without_hooks.events_calls == 0


def test_failure_events_reach_hook_while_handlers_are_saturated(run_client):
    """The agent reports lost invocations exactly when every handler slot is
    busy. Those events must not wait behind the slots."""
    slots = 2
    release = threading.Event()
    started = threading.Barrier(slots + 1)
    events = [failure_event(f"lost-{i}", body=f"msg-{i}") for i in range(20)]
    # More invocations than slots, so the dispatch reader blocks.
    agent = HookAgent(invokes=[invoke(str(i)) for i in range(slots + 2)], events=events)
    hooks = Hooks(action=FailureAction.RETRY)

    def my_hooked_webhook(ctx):
        with contextlib.suppress(threading.BrokenBarrierError):
            started.wait(timeout=5)
        release.wait(timeout=10)

    try:
        run_client(agent, my_hooked_webhook, hooks, max_concurrent_handlers=slots)
        started.wait(timeout=5)

        seen = [hooks.failures.get(timeout=5) for _ in events]
        bodies = sorted(info.args["body"] for info, _ in seen)
        assert bodies == sorted(f"msg-{i}" for i in range(20))
        answered = {agent.resolutions.get(timeout=5).invocation_id for _ in events}
        assert answered == {f"lost-{i}" for i in range(20)}
    finally:
        release.set()
        started.abort()


def test_older_agent_without_failure_events(run_client):
    ran = queue.Queue()
    agent = HookAgent(invokes=[invoke()], events_code=grpc.StatusCode.UNIMPLEMENTED)

    def my_hooked_webhook(ctx):
        ran.put(True)

    run_client(agent, my_hooked_webhook, Hooks())
    ran.get(timeout=5)
    assert agent.events_calls == 1


def test_agent_that_gains_failure_events_is_picked_up(run_client, monkeypatch):
    """The client goes on telling the agent it handles failure events, so it
    must go on asking for them: an agent upgraded under a running client
    queues failures for it from then on."""
    monkeypatch.setattr(axon_client, "UNIMPLEMENTED_RETRY_SECONDS", 0.1)
    agent = HookAgent(events_code=grpc.StatusCode.UNIMPLEMENTED)
    hooks = Hooks(action=FailureAction.RETRY)

    run_client(agent, lambda ctx: None, hooks)
    wait_until(lambda: agent.events_calls >= 2)
    agent.events = [failure_event("after-upgrade")]
    agent.events_code = None

    info, _ = hooks.failures.get(timeout=5)
    assert info.invocation_id == "after-upgrade"
    assert agent.resolutions.get(timeout=5).action == cortex_axon_agent_pb2.FAILURE_ACTION_RETRY


def wait_until(condition, timeout=5):
    deadline = time.monotonic() + timeout
    while not condition():
        assert time.monotonic() < deadline, "timed out waiting"
        time.sleep(0.01)


def test_event_is_handled_again_after_the_stream_drops(run_client, monkeypatch):
    """The stream fails while the hook is running. Its answer has nowhere to
    go, the agent sends the event again, and that one is answered."""
    monkeypatch.setattr(axon_client, "RECONNECT_WAIT_SECONDS", 0.1)
    agent = HookAgent(events=[failure_event("x-0")], resend_events=True, drop_first_events_stream=True)
    calls = []

    class SlowHooks(Hooks):
        def on_failure(self, info, failure):
            calls.append(info.invocation_id)
            agent.hook_started.set()
            time.sleep(0.5)
            return FailureAction.RETRY

    run_client(agent, lambda ctx: None, SlowHooks())

    assert agent.resolution_streams.get(timeout=5) == (2, "x-0")
    assert agent.resolutions.get(timeout=5).action == cortex_axon_agent_pb2.FAILURE_ACTION_RETRY
    assert calls == ["x-0", "x-0"]


def test_events_queued_for_a_dropped_stream_do_not_run_the_hook_twice(run_client, monkeypatch):
    """Events still waiting for a hook worker when their stream fails are
    skipped: the agent sends them again, and only that copy runs."""
    monkeypatch.setattr(axon_client, "RECONNECT_WAIT_SECONDS", 0.1)
    count = 8
    agent = HookAgent(
        events=[failure_event(f"x-{i}") for i in range(count)],
        resend_events=True, drop_first_events_stream=True,
    )
    calls = []

    class SlowHooks(Hooks):
        def on_failure(self, info, failure):
            calls.append(info.invocation_id)
            agent.hook_started.set()
            time.sleep(0.2)
            return FailureAction.RETRY

    run_client(agent, lambda ctx: None, SlowHooks())

    answered = [agent.resolution_streams.get(timeout=10) for _ in range(count)]
    assert sorted(answered) == sorted((2, f"x-{i}") for i in range(count))
    # Only the hooks already running when the stream failed ran twice; the
    # pool has two workers.
    assert len(calls) <= count + 2


def test_more_slow_hooks_than_hook_workers_are_all_answered(run_client):
    events = [failure_event(f"lost-{i}") for i in range(7)]
    agent = HookAgent(events=events)

    class SlowHooks(Hooks):
        def on_failure(self, info, failure):
            time.sleep(0.2)
            return FailureAction.RETRY

    run_client(agent, lambda ctx: None, SlowHooks())

    answered = {agent.resolutions.get(timeout=10).invocation_id for _ in events}
    assert answered == {f"lost-{i}" for i in range(7)}


def test_event_this_sdk_does_not_understand_is_skipped(run_client):
    """A newer agent may send events with no invocation in them. They are
    ignored, and the stream carries on."""
    agent = HookAgent(events=[cortex_axon_agent_pb2.DispatchEvent(), failure_event("after")])
    hooks = Hooks()

    run_client(agent, lambda ctx: None, hooks)

    assert agent.resolutions.get(timeout=5).invocation_id == "after"
    assert hooks.failures.qsize() == 1
    assert agent.events_calls == 1


def test_attempt_unset_by_the_agent_reads_as_the_first(run_client):
    agent = HookAgent(events=[failure_event("first", attempt=0)])
    hooks = Hooks()

    run_client(agent, lambda ctx: None, hooks)

    info, _ = hooks.failures.get(timeout=5)
    assert info.attempt == 1


def test_error_on_the_events_stream_does_not_end_it_for_good(run_client, monkeypatch):
    monkeypatch.setattr(axon_client, "RECONNECT_WAIT_SECONDS", 0.1)
    submit = AxonClient._submit_failure
    failed = threading.Event()

    def flaky(self, event, stream):
        if not failed.is_set():
            failed.set()
            raise RuntimeError("unexpected")
        submit(self, event, stream)

    monkeypatch.setattr(AxonClient, "_submit_failure", flaky)
    agent = HookAgent(events=[failure_event("x-0")], resend_events=True)

    run_client(agent, lambda ctx: None, Hooks())

    assert agent.resolution_streams.get(timeout=5) == (2, "x-0")


def test_hook_set_after_construction_is_used(run_client):
    agent = HookAgent(events=[failure_event("late-1")])
    hooks = Hooks(action=FailureAction.RETRY)

    run_client(agent, lambda ctx: None, hooks, late_hook=True)

    assert agent.dispatch_requests.get(timeout=5).failure_events
    assert agent.resolutions.get(timeout=5).action == cortex_axon_agent_pb2.FAILURE_ACTION_RETRY


def test_failures_are_answered_before_run_returns_on_work_completed(run_client):
    """A run-once client is told the work is done within a second of its last
    report. The failure of that last invocation must still reach the hook,
    and the hook's answer the agent, before run() returns."""
    agent = HookAgent(events=[failure_event("last")], work_completed=True)

    class SlowHooks(Hooks):
        def on_failure(self, info, failure):
            time.sleep(0.5)
            return FailureAction.RETRY

    client = run_client(agent, lambda ctx: None, SlowHooks())

    client.run_thread.join(timeout=10)
    assert not client.run_thread.is_alive()
    answer = agent.resolutions.get(timeout=1)
    assert answer.invocation_id == "last"
    assert answer.action == cortex_axon_agent_pb2.FAILURE_ACTION_RETRY


def test_close_stops_run(run_client):
    agent = HookAgent()
    client = run_client(agent, lambda ctx: None, Hooks())
    agent.dispatch_requests.get(timeout=5)
    agent.events_requests.get(timeout=5)

    client.close()

    client.run_thread.join(timeout=5)
    assert not client.run_thread.is_alive()
    assert not client._events_thread.is_alive()
