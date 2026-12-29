# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""The contract of a scenario script, and the loop that runs its turns.

Each `scenarios/<name>/script.py` defines a module-level `SCENARIO`. The
recorder passes an `AgentModels` factory to the scenario's root builder, and
runs the user turns through a real ADK `Runner`. The root is an agent or a
workflow. The factory returns one model per agent: a Gemini model whose HTTP
layer is faked, or a scripted non-Gemini model. Every model answers from its
agent's own queue of scripted replies. Agents that run at the same time,
such as the branches of a `ParallelAgent`, can then call their models in any
order: the model request does not name the agent, so one shared queue would
hand a reply to whichever agent calls first.
`build_gemini_reply` and `build_gemini_usage` build the scripted Gemini
response bodies that every script uses.

The module imports ADK only inside functions, so the plugin tests check the
turn outcome logic and the reply queues without ADK.
"""

from __future__ import annotations

import collections
import contextlib
import dataclasses
import functools
from collections.abc import Callable, Mapping, Sequence
from typing import TYPE_CHECKING, Any, Protocol, TypeAlias

if TYPE_CHECKING:
    from google.adk.events import Event
    from google.adk.models import BaseLlm, LlmResponse
    from google.adk.runners import Runner
    from google.adk.workflow import BaseNode
    from google.genai import types

APP_NAME = "adk-otel-recorder"
USER_ID = "user-1"
SESSION_ID = "session-1"

GEMINI_MODEL_VERSION = "gemini-2.5-flash-001"

MessageBuilder = Callable[[Sequence["Event"]], "types.Content"]
FunctionResponseBuilder = Callable[[Mapping[str, Any]], dict[str, Any]]
# The string form keeps ADK out of the runtime imports.
ReplyBody: TypeAlias = "Mapping[str, Any] | Exception | LlmResponse"


class AgentModels(Protocol):
    """Builds the scripted model of each agent of a scenario."""

    def build_gemini_model(self, agent: str) -> BaseLlm:
        """Builds a Gemini model that answers from the agent's replies.

        Args:
            agent: The name of the agent that uses the model.

        Returns:
            The model, whose replies are Gemini REST JSON bodies or
            exceptions.
        """
        ...

    def build_non_gemini_model(self, agent: str, model_id: str) -> BaseLlm:
        """Builds a non-Gemini model that answers from the agent's replies.

        Args:
            agent: The name of the agent that uses the model.
            model_id: The model id that requests and spans carry, such as
                `claude-sonnet-4-5`.

        Returns:
            The model, whose replies are ADK `LlmResponse` objects.
        """
        ...


@dataclasses.dataclass(frozen=True)
class ScenarioTurn:
    """One user message of a scenario, and the first error of its invocation.

    The expected error is the invocation's first error. A turn can report an
    error and still succeed: for example, a workflow node that fails and then
    succeeds when its retry policy runs it again, because the node runner
    yields an error event for each failed attempt. For a tool that raises,
    the pinned ADK versions first yield an event with an `error_code`, then
    raise the error from `Runner.run_async`.

    Attributes:
        message: The user message that starts the invocation, or a function
            that builds it from the session events before the turn. A built
            message can answer a function call whose id ADK generates.
        expected_error: A substring of the invocation's first error, or None
            when the invocation must have no error. The error is the first
            error event's `error_code` and `error_message`, or else the
            exception's type name and message. The invocation can continue
            and succeed after that error. A specific substring keeps a
            recorder failure, such as running out of scripted replies, from
            passing as the expected error.
        stop_after_events: The number of events that the client reads before
            it stops reading and closes the event stream, as a client that
            disconnects does; None reads every event.
    """

    message: types.Content | MessageBuilder
    expected_error: str | None = None
    stop_after_events: int | None = None

    def __post_init__(self) -> None:
        """Checks that a turn that stops early reads at least one event.

        Returns:
            None.

        Raises:
            ValueError: `stop_after_events` is set and less than 1.
        """
        if self.stop_after_events is not None and self.stop_after_events < 1:
            raise ValueError(
                "stop_after_events must be at least 1, got"
                f" {self.stop_after_events}"
            )

    @classmethod
    def from_text(
        cls,
        text: str,
        *,
        expected_error: str | None = None,
        stop_after_events: int | None = None,
    ) -> ScenarioTurn:
        """Builds a turn whose user message is one text part.

        Args:
            text: The text of the user message.
            expected_error: A substring of the invocation's first error, or
                None when the invocation must have no error.
            stop_after_events: The number of events that the client reads
                before it closes the event stream; None reads every event.

        Returns:
            The turn.
        """
        from google.genai import types

        return cls(
            message=types.Content(role="user", parts=[types.Part(text=text)]),
            expected_error=expected_error,
            stop_after_events=stop_after_events,
        )

    @classmethod
    def from_function_response(
        cls,
        function_name: str,
        build_response: FunctionResponseBuilder,
        *,
        expected_error: str | None = None,
    ) -> ScenarioTurn:
        """Builds a turn whose user message answers a client-side function call.

        ADK sends calls such as `adk_request_confirmation` to the client with
        ids that it generates, so the message is built only when the turn
        starts.

        Args:
            function_name: The name of the call to answer. The turn answers
                the latest call with this name.
            build_response: Builds the function response from the call's
                args.
            expected_error: A substring of the invocation's first error, or
                None when the invocation must have no error.

        Returns:
            The turn.
        """
        return cls(
            message=functools.partial(
                build_function_response_message, function_name, build_response
            ),
            expected_error=expected_error,
        )


def build_function_response_message(
    function_name: str,
    build_response: FunctionResponseBuilder,
    events: Sequence[Event],
) -> types.Content:
    """Builds a user message that answers the latest call of a function.

    Args:
        function_name: The name of the call to answer.
        build_response: Builds the function response from the call's args.
        events: The session events, oldest first.

    Returns:
        A user message with one function response part that carries the
        call's id and name.

    Raises:
        ValueError: No event holds a call of the function.
    """
    from google.genai import types

    calls = [
        call
        for event in events
        for call in event.get_function_calls()
        if call.name == function_name
    ]
    if not calls:
        raise ValueError(f"The session holds no call of {function_name!r}")
    call = calls[-1]
    return types.Content(
        role="user",
        parts=[
            types.Part(
                function_response=types.FunctionResponse(
                    id=call.id,
                    name=call.name,
                    response=build_response(call.args or {}),
                )
            )
        ],
    )


@dataclasses.dataclass(frozen=True)
class AgentReply:
    """One scripted model reply, and the agent whose model returns it.

    Attributes:
        agent: The name of the agent whose model call consumes the reply.
        body: For a Gemini model, the response body in the Gemini REST JSON
            shape, such as `{"candidates": [...], "usageMetadata": {...}}`,
            or an exception that the HTTP layer raises in place of the
            response. For a non-Gemini model, the `LlmResponse`
            that the model yields.
    """

    agent: str
    body: ReplyBody


def build_gemini_usage(
    prompt: int, candidates: int, **extra: Any
) -> dict[str, Any]:
    """Builds the `usageMetadata` of a scripted Gemini reply.

    Args:
        prompt: The prompt token count.
        candidates: The candidates token count.
        **extra: More `usageMetadata` fields in the Gemini REST JSON shape,
            such as `thoughtsTokenCount` or `cachedContentTokenCount`.

    Returns:
        The usage. Its total counts the prompt, candidates and thought
        tokens, as Gemini does.
    """
    return {
        "promptTokenCount": prompt,
        "candidatesTokenCount": candidates,
        "totalTokenCount": prompt
        + candidates
        + extra.get("thoughtsTokenCount", 0),
        **extra,
    }


def build_gemini_reply(
    agent: str,
    parts: Sequence[Mapping[str, Any]],
    usage: Mapping[str, Any],
    response_id: str,
) -> AgentReply:
    """Builds a scripted Gemini response body with one candidate.

    Args:
        agent: The name of the agent whose model call returns the reply.
        parts: The parts of the candidate, in the Gemini REST JSON shape.
        usage: The `usageMetadata` of the response, such as the result of
            `build_gemini_usage`.
        response_id: The `responseId` of the response.

    Returns:
        The reply, with finish reason STOP and `GEMINI_MODEL_VERSION`.
    """
    return AgentReply(
        agent,
        {
            "candidates": [
                {
                    "content": {"role": "model", "parts": list(parts)},
                    "finishReason": "STOP",
                }
            ],
            "usageMetadata": dict(usage),
            "modelVersion": GEMINI_MODEL_VERSION,
            "responseId": response_id,
        },
    )


@dataclasses.dataclass(frozen=True)
class Scenario:
    """One scripted agent session.

    Attributes:
        name: The scenario name; equals the name of its directory below
            `scenarios/`.
        build_root: Builds the root agent or workflow. It asks the factory for
            the model of each agent, by the agent's name.
        user_turns: The user turns, in order.
        model_replies: The scripted replies of every model. The model calls
            of one agent consume that agent's replies in their order here;
            the order between agents does not matter.
        resumable: Whether the app is resumable (ADK `ResumabilityConfig`).
            A workflow root needs it to pause at a long-running tool call and
            to resume when a later user message answers the call.
    """

    name: str
    build_root: Callable[[AgentModels], BaseNode]
    user_turns: tuple[ScenarioTurn, ...]
    model_replies: tuple[AgentReply, ...]
    resumable: bool = False


class AgentReplyQueues:
    """Hands out the scripted replies of each agent in order."""

    def __init__(self, replies: Sequence[AgentReply]) -> None:
        """Splits the replies into one queue per agent.

        Args:
            replies: The scripted replies of every agent.

        Returns:
            None.
        """
        self._queues: dict[str, collections.deque[ReplyBody]] = {}
        for reply in replies:
            self._queues.setdefault(reply.agent, collections.deque()).append(
                reply.body
            )
        self._reply_counts = collections.Counter(
            reply.agent for reply in replies
        )

    def take_next_reply(self, agent: str) -> ReplyBody:
        """Removes and returns the next reply of an agent.

        Args:
            agent: The name of the agent that calls its model.

        Returns:
            The body of the agent's next reply.

        Raises:
            RuntimeError: The agent has no reply left.
        """
        queue = self._queues.get(agent)
        if not queue:
            count = self._reply_counts[agent]
            raise RuntimeError(
                f"Model call {count + 1} of agent {agent!r} has no scripted"
                f" reply: the scenario has {count}"
            )
        return queue.popleft()

    def check_all_replies_used(self) -> None:
        """Checks that every agent consumed every one of its replies.

        Returns:
            None.

        Raises:
            RuntimeError: Some replies were never requested, so the scenario
                script and the agents disagree. The message counts the unused
                replies per agent.
        """
        unused = {
            agent: len(queue) for agent, queue in self._queues.items() if queue
        }
        if unused:
            raise RuntimeError(
                f"Scripted model replies were never requested: {unused}"
            )


class UnexpectedTurnOutcome(Exception):
    """A turn ended differently from what the script expects."""


@dataclasses.dataclass(frozen=True)
class TurnError:
    """The first error of an invocation.

    Attributes:
        description: The error event's code and message, or the exception's
            type name and message.
        exception: The exception that `Runner.run_async` raised, if any.
    """

    description: str
    exception: Exception | None = None


async def run_scenario_turns(
    scenario: Scenario,
    models: AgentModels,
    *,
    session_id: str = SESSION_ID,
    detach_trace_context: bool = False,
) -> None:
    """Runs every user turn of a scenario in one ADK session.

    Args:
        scenario: The scenario to run.
        models: Builds the scripted model of each agent.
        session_id: The ADK session id used for every turn.
        detach_trace_context: When True, each turn runs with a fresh empty
            OpenTelemetry context so every turn starts its own root trace even
            when invoked inside an HTTP request span.

    Returns:
        None.

    Raises:
        UnexpectedTurnOutcome: A turn ended with an error that the script
            does not expect, or without the error that it expects.
    """
    from google.adk.apps import App, ResumabilityConfig
    from google.adk.runners import Runner
    from google.adk.sessions import InMemorySessionService
    from google.genai import types

    session_service = InMemorySessionService()
    runner = Runner(
        app=App(
            name=APP_NAME,
            root_agent=scenario.build_root(models),
            resumability_config=ResumabilityConfig(
                is_resumable=scenario.resumable
            ),
        ),
        session_service=session_service,
    )
    await session_service.create_session(
        app_name=APP_NAME, user_id=USER_ID, session_id=session_id
    )
    for number, turn in enumerate(scenario.user_turns, start=1):
        message = turn.message
        if not isinstance(message, types.Content):
            session = await session_service.get_session(
                app_name=APP_NAME, user_id=USER_ID, session_id=session_id
            )
            message = message(session.events if session else [])
        error = await run_user_turn(
            runner,
            message,
            session_id=session_id,
            stop_after_events=turn.stop_after_events,
            detach_trace_context=detach_trace_context,
        )
        check_turn_outcome(number, turn, error)


async def run_user_turn(
    runner: Runner,
    message: types.Content,
    *,
    session_id: str = SESSION_ID,
    stop_after_events: int | None = None,
    detach_trace_context: bool = False,
) -> TurnError | None:
    """Runs one invocation and reports its first error, if any.

    Args:
        runner: The runner of the scenario session.
        message: The user message that starts the invocation.
        session_id: The ADK session id passed to `Runner.run_async`.
        stop_after_events: The number of events to read before the client
            closes the event stream; None reads to the end.
        detach_trace_context: When True, detaches any active OpenTelemetry
            context while running the turn so the invocation starts its own
            root trace.

    Returns:
        The first error: an error event, or else the exception that
        `Runner.run_async` raised. None when the invocation had no error. An
        exception that follows an error event is kept on the returned error,
        so a failed check can chain it.
    """
    error: TurnError | None = None
    read_events = 0
    otel_token: Any = None
    otel_context: Any = None
    if detach_trace_context:
        from opentelemetry import context as _otel_context

        otel_context = _otel_context
        otel_token = otel_context.attach(otel_context.Context())
    try:
        # The telemetry of a turn is complete only after the event stream
        # has ended. Closing the stream early ends it as a client that
        # disconnects does.
        async with contextlib.aclosing(
            runner.run_async(
                user_id=USER_ID, session_id=session_id, new_message=message
            )
        ) as events:
            async for event in events:
                if event.error_code and error is None:
                    error = TurnError(
                        f"error event {event.error_code}: {event.error_message}"
                    )
                read_events += 1
                if read_events == stop_after_events:
                    break
    except Exception as exception:
        # The script decides whether the error is expected, so every
        # exception is reported rather than raised.
        if error is None:
            return TurnError(
                f"{type(exception).__name__}: {exception}", exception
            )
        return dataclasses.replace(error, exception=exception)
    finally:
        if otel_context is not None and otel_token is not None:
            otel_context.detach(otel_token)
    return error


def check_turn_outcome(
    number: int, turn: ScenarioTurn, error: TurnError | None
) -> None:
    """Checks that a turn's first error matches the one the script expects.

    Args:
        number: The 1-based number of the turn.
        turn: The turn as the script defines it.
        error: The first error of the turn, or None when it had no error.

    Returns:
        None.

    Raises:
        UnexpectedTurnOutcome: The turn reported no error although it
            expects one, reported an error although it expects none, or
            reported a first error that does not contain
            `turn.expected_error`. It is chained to the exception of the
            turn, if any.
    """
    if error is None:
        if turn.expected_error is not None:
            raise UnexpectedTurnOutcome(
                f"Turn {number} expects an error with {turn.expected_error!r},"
                " but it reported no error"
            )
        return
    if turn.expected_error is None:
        message = f"Turn {number} expects no error, but it reported"
    elif turn.expected_error not in error.description:
        message = (
            f"Turn {number} expects an error with {turn.expected_error!r},"
            " but it reported"
        )
    else:
        return
    raise UnexpectedTurnOutcome(
        f"{message} {error.description}"
    ) from error.exception
