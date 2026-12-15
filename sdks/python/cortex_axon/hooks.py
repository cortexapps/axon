from dataclasses import dataclass, field
from enum import Enum, IntEnum
from typing import Any, Callable, Optional

from generated import cortex_axon_agent_pb2


class _AgentEnum(IntEnum):
    """Mirrors an enum of the agent's protocol. Newer agents may add values;
    one this SDK doesn't know yet reads as UNSPECIFIED, so the hook still
    runs for it."""

    @classmethod
    def _missing_(cls, value):
        return cls.UNSPECIFIED if isinstance(value, int) else None


class FailureReason(_AgentEnum):
    """Why an invocation failed."""

    UNSPECIFIED = cortex_axon_agent_pb2.FAILURE_REASON_UNSPECIFIED
    # The handler raised.
    HANDLER_ERROR = cortex_axon_agent_pb2.HANDLER_ERROR
    # The invocation did not finish within its timeout.
    TIMEOUT = cortex_axon_agent_pb2.TIMEOUT
    # The invocation never ran: the agent's queue was full, or it expired
    # waiting for a free handler.
    NO_RESOURCES = cortex_axon_agent_pb2.NO_RESOURCES


class FailureSource(_AgentEnum):
    """Who is at fault."""

    UNSPECIFIED = cortex_axon_agent_pb2.FAILURE_SOURCE_UNSPECIFIED
    # Handler code failed.
    APPLICATION = cortex_axon_agent_pb2.APPLICATION
    # Axon failed: the agent, the SDK, or a Cortex API call.
    RUNTIME = cortex_axon_agent_pb2.RUNTIME


class FailureAction(Enum):
    """What a failure hook asks the agent to do. Not an IntEnum, unlike the
    enums above: a hook must return one of these members, and a bare number
    or string that happens to match is treated as a mistake and dropped."""

    # Do nothing more with the invocation.
    DROP = "drop"
    # Have the agent queue the invocation again as its next attempt.
    RETRY = "retry"

    def to_proto(self) -> int:
        if self == FailureAction.RETRY:
            return cortex_axon_agent_pb2.FAILURE_ACTION_RETRY
        return cortex_axon_agent_pb2.FAILURE_ACTION_DROP


@dataclass(frozen=True)
class InvocationInfo:
    """Identifies one invocation. For a webhook, args holds the inbound
    message: "body", "content-type" and "url"."""

    invocation_id: str
    handler_name: str
    invoke_type: int
    args: dict[str, str] = field(hash=False)
    # 1 for the first delivery, counting up with each retry.
    attempt: int
    # The agent's own message for this invocation, for anything not above.
    invoke: Any = field(repr=False, compare=False)

    @classmethod
    def from_proto(cls, invoke: cortex_axon_agent_pb2.DispatchHandlerInvoke) -> "InvocationInfo":
        return cls(
            invocation_id=invoke.invocation_id,
            handler_name=invoke.handler_name,
            invoke_type=invoke.reason,
            args=dict(invoke.args),
            attempt=max(invoke.attempt, 1),
            invoke=invoke,
        )


@dataclass(frozen=True)
class Failure:
    reason: FailureReason
    source: FailureSource
    message: str
    # Whoever sent the invocation was told it was not accepted (a webhook
    # sender got a 503), so it may arrive again.
    caller_rejected: bool = False

    def to_proto(self) -> cortex_axon_agent_pb2.InvocationFailure:
        return cortex_axon_agent_pb2.InvocationFailure(
            reason=self.reason,
            source=self.source,
            message=self.message,
            caller_rejected=self.caller_rejected,
        )

    @classmethod
    def from_proto(cls, failure: cortex_axon_agent_pb2.InvocationFailure) -> "Failure":
        return cls(
            reason=FailureReason(failure.reason),
            source=FailureSource(failure.source),
            message=failure.message,
            caller_rejected=failure.caller_rejected,
        )


# Runs for every failed invocation, wherever it failed: in this process, or in
# the agent, such as an invocation that never reached this process. The agent
# sends each failure here and applies the answer. Returning None, or anything
# but a FailureAction, means FailureAction.DROP. It can run more than once for
# the same invocation_id, if the connection drops before its answer arrives.
FailureHook = Callable[[InvocationInfo, Failure], Optional[FailureAction]]
