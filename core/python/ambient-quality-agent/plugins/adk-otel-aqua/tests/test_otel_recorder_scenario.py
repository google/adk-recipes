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

"""Tests for the scenario loop and the scripted reply queues, without ADK."""

from __future__ import annotations

import asyncio
import dataclasses
import sys
from collections.abc import AsyncIterator, Sequence
from pathlib import Path
from typing import Any, cast

import pytest
from adk_otel_recorder import run_recording
from adk_otel_recorder.scenario import (
    GEMINI_MODEL_VERSION,
    AgentReply,
    AgentReplyQueues,
    ScenarioTurn,
    TurnError,
    UnexpectedTurnOutcome,
    build_function_response_message,
    build_gemini_reply,
    build_gemini_usage,
    check_turn_outcome,
    run_user_turn,
)
from google.genai import types

_MESSAGE: Any = "user message"


@dataclasses.dataclass(frozen=True)
class _FakeEvent:
    """The event fields that the scenario loop reads."""

    error_code: str | None = None
    error_message: str | None = None


class _FakeRunner:
    """Yields fixed events, then raises an optional error, like `Runner`."""

    def __init__(
        self, events: Sequence[_FakeEvent], error: Exception | None = None
    ) -> None:
        """Stores the events and the error of the one invocation.

        Args:
            events: The events to yield.
            error: The error to raise after the events, or None.

        Returns:
            None.
        """
        self._events = events
        self._error = error
        self.messages: list[Any] = []
        self.session_ids: list[str] = []
        self.seen_otel_values: list[object] = []
        self.yielded_events = 0
        self.closed = False

    async def run_async(
        self, *, user_id: str, session_id: str, new_message: Any
    ) -> AsyncIterator[_FakeEvent]:
        """Yields the events, then raises the error, if any.

        Args:
            user_id: The user id; unused.
            session_id: The session id, which the fake records.
            new_message: The user message, which the fake records.

        Returns:
            An iterator of the events.

        Raises:
            Exception: The error given to the constructor.
        """
        from opentelemetry import context as otel_context

        del user_id
        self.session_ids.append(session_id)
        self.seen_otel_values.append(otel_context.get_value("test-key"))
        self.messages.append(new_message)
        try:
            for event in self._events:
                self.yielded_events += 1
                yield event
        except GeneratorExit:
            self.closed = True
            raise
        if self._error is not None:
            raise self._error


@dataclasses.dataclass(frozen=True)
class _FakeSessionEvent:
    """A session event that holds function calls, like ADK's `Event`."""

    function_calls: tuple[types.FunctionCall, ...] = ()

    def get_function_calls(self) -> list[types.FunctionCall]:
        """Returns the function calls of the event.

        Returns:
            The function calls, in order.
        """
        return list(self.function_calls)


def _run_turn(
    runner: _FakeRunner, stop_after_events: int | None = None
) -> TurnError | None:
    """Runs one turn through the fake runner.

    Args:
        runner: The fake runner.
        stop_after_events: The number of events to read before the client
            closes the stream; None reads every event.

    Returns:
        The error that `run_user_turn` returns.
    """
    return asyncio.run(
        run_user_turn(
            cast(Any, runner), _MESSAGE, stop_after_events=stop_after_events
        )
    )


def test_a_raised_error_satisfies_an_expected_error() -> None:
    exception = RuntimeError("tool failed")
    runner = _FakeRunner([_FakeEvent()], exception)

    error = _run_turn(runner)

    assert error == TurnError("RuntimeError: tool failed", exception)
    assert runner.messages == [_MESSAGE]
    check_turn_outcome(
        3, ScenarioTurn(_MESSAGE, expected_error="RuntimeError"), error
    )


def test_an_error_event_satisfies_an_expected_error() -> None:
    runner = _FakeRunner(
        [_FakeEvent(), _FakeEvent("RuntimeError", "tool failed"), _FakeEvent()]
    )

    error = _run_turn(runner)

    assert error == TurnError("error event RuntimeError: tool failed")
    check_turn_outcome(
        3, ScenarioTurn(_MESSAGE, expected_error="tool failed"), error
    )


def test_the_first_error_event_is_reported() -> None:
    runner = _FakeRunner(
        [_FakeEvent("FIRST", "first"), _FakeEvent("SECOND", "second")]
    )

    assert _run_turn(runner) == TurnError("error event FIRST: first")


def test_an_error_event_before_an_exception_is_reported() -> None:
    exception = RuntimeError("raised later")
    runner = _FakeRunner([_FakeEvent("RuntimeError", "tool failed")], exception)

    error = _run_turn(runner)

    assert error == TurnError(
        "error event RuntimeError: tool failed", exception
    )


def test_a_missing_expected_error_fails() -> None:
    error = _run_turn(_FakeRunner([_FakeEvent(), _FakeEvent()]))

    assert error is None
    with pytest.raises(UnexpectedTurnOutcome, match="Turn 3 expects an error"):
        check_turn_outcome(
            3, ScenarioTurn(_MESSAGE, expected_error="RuntimeError"), error
        )


def test_an_error_that_does_not_match_the_expected_error_fails() -> None:
    exception = IndexError("no scripted Gemini reply left")
    error = _run_turn(_FakeRunner([], exception))

    with pytest.raises(
        UnexpectedTurnOutcome,
        match=r"Turn 3 expects an error with 'RuntimeError'.*IndexError",
    ) as raised:
        check_turn_outcome(
            3, ScenarioTurn(_MESSAGE, expected_error="RuntimeError"), error
        )
    assert raised.value.__cause__ is exception


@pytest.mark.parametrize(
    "runner",
    [
        _FakeRunner([], RuntimeError("tool failed")),
        _FakeRunner([_FakeEvent("RuntimeError", "tool failed")]),
    ],
    ids=["raised", "event"],
)
def test_an_unexpected_error_fails(runner: _FakeRunner) -> None:
    error = _run_turn(runner)

    with pytest.raises(
        UnexpectedTurnOutcome, match=r"Turn 2 expects no error.*tool failed"
    ) as raised:
        check_turn_outcome(2, ScenarioTurn(_MESSAGE), error)
    assert raised.value.__cause__ is (error.exception if error else None)


def test_a_successful_turn_passes() -> None:
    error = _run_turn(_FakeRunner([_FakeEvent()]))

    assert error is None
    check_turn_outcome(1, ScenarioTurn(_MESSAGE), error)


def test_a_turn_without_a_stop_reads_every_event() -> None:
    runner = _FakeRunner([_FakeEvent(), _FakeEvent()])

    assert _run_turn(runner) is None
    assert runner.yielded_events == 2
    assert not runner.closed


def test_a_client_that_stops_reading_closes_the_stream_after_its_events() -> (
    None
):
    runner = _FakeRunner([_FakeEvent(), _FakeEvent(), _FakeEvent()])

    error = _run_turn(runner, stop_after_events=1)

    assert error is None
    assert runner.yielded_events == 1
    assert runner.closed


def test_a_client_that_stops_reading_reports_an_error_event_before_the_stop() -> (
    None
):
    runner = _FakeRunner(
        [_FakeEvent("RuntimeError", "tool failed"), _FakeEvent()]
    )

    error = _run_turn(runner, stop_after_events=1)

    assert error == TurnError("error event RuntimeError: tool failed")
    assert runner.closed


@pytest.mark.parametrize("stop_after_events", [0, -1])
def test_a_turn_that_stops_before_its_first_event_is_rejected(
    stop_after_events: int,
) -> None:
    with pytest.raises(
        ValueError, match="stop_after_events must be at least 1"
    ):
        ScenarioTurn(_MESSAGE, stop_after_events=stop_after_events)


def test_a_text_turn_holds_one_user_text_part() -> None:
    turn = ScenarioTurn.from_text(
        "Hello", expected_error="RuntimeError", stop_after_events=2
    )

    assert isinstance(turn.message, types.Content)
    assert turn.message.role == "user"
    assert [part.text for part in turn.message.parts or []] == ["Hello"]
    assert turn.expected_error == "RuntimeError"
    assert turn.stop_after_events == 2


def test_a_function_response_turn_answers_the_latest_call() -> None:
    events = [
        _FakeSessionEvent(
            (
                types.FunctionCall(
                    id="call-1", name="adk_request_confirmation", args={}
                ),
            )
        ),
        _FakeSessionEvent(),
        _FakeSessionEvent(
            (
                types.FunctionCall(id="call-2", name="lookup_flight"),
                types.FunctionCall(
                    id="call-3",
                    name="adk_request_confirmation",
                    args={"hint": "Cancel CA-5821?"},
                ),
            )
        ),
    ]
    turn = ScenarioTurn.from_function_response(
        "adk_request_confirmation",
        lambda call_args: {"confirmed": True, **call_args},
        expected_error="RuntimeError",
    )

    assert not isinstance(turn.message, types.Content)
    message = turn.message(cast(Any, events))

    assert message.role == "user"
    assert [part.function_response for part in message.parts or []] == [
        types.FunctionResponse(
            id="call-3",
            name="adk_request_confirmation",
            response={"confirmed": True, "hint": "Cancel CA-5821?"},
        )
    ]
    assert turn.expected_error == "RuntimeError"


def test_a_function_response_without_its_call_fails() -> None:
    events = [
        _FakeSessionEvent((types.FunctionCall(id="1", name="lookup_flight"),))
    ]

    with pytest.raises(ValueError, match="no call of 'adk_request_credential'"):
        build_function_response_message(
            "adk_request_credential", dict, cast(Any, events)
        )


def test_each_agent_consumes_its_own_replies_in_order() -> None:
    replies = AgentReplyQueues(
        [
            AgentReply("root", {"id": "root-1"}),
            AgentReply("scout_a", {"id": "a-1"}),
            AgentReply("scout_b", {"id": "b-1"}),
            AgentReply("root", {"id": "root-2"}),
        ]
    )

    taken = [
        replies.take_next_reply(agent)
        for agent in ("scout_b", "root", "scout_a", "root")
    ]

    assert taken == [
        {"id": "b-1"},
        {"id": "root-1"},
        {"id": "a-1"},
        {"id": "root-2"},
    ]
    replies.check_all_replies_used()


def test_a_call_past_the_last_reply_of_an_agent_fails() -> None:
    replies = AgentReplyQueues([AgentReply("root", {"id": "root-1"})])
    replies.take_next_reply("root")

    with pytest.raises(
        RuntimeError, match="Model call 2 of agent 'root' has no scripted"
    ):
        replies.take_next_reply("root")


def test_a_call_by_an_agent_without_replies_fails() -> None:
    replies = AgentReplyQueues([AgentReply("root", {"id": "root-1"})])

    with pytest.raises(RuntimeError, match="agent 'booking'"):
        replies.take_next_reply("booking")


def test_the_queues_hand_out_every_kind_of_reply_body() -> None:
    error = RuntimeError("model overloaded")
    llm_response = cast(Any, object())
    replies = AgentReplyQueues(
        [
            AgentReply("root", error),
            AgentReply("root", {"id": "root-2"}),
            AgentReply("researcher", llm_response),
        ]
    )

    assert replies.take_next_reply("root") is error
    assert replies.take_next_reply("researcher") is llm_response
    assert replies.take_next_reply("root") == {"id": "root-2"}
    replies.check_all_replies_used()


def test_unused_replies_of_every_kind_are_reported() -> None:
    replies = AgentReplyQueues(
        [
            AgentReply("root", {"id": "root-1"}),
            AgentReply("root", RuntimeError("model overloaded")),
            AgentReply("researcher", cast(Any, object())),
        ]
    )
    replies.take_next_reply("root")

    with pytest.raises(
        RuntimeError,
        match=r"never requested: \{'root': 1, 'researcher': 1\}",
    ):
        replies.check_all_replies_used()


def test_the_gemini_usage_total_counts_thought_tokens() -> None:
    usage = build_gemini_usage(75, 12, thoughtsTokenCount=8)

    assert usage == {
        "promptTokenCount": 75,
        "candidatesTokenCount": 12,
        "totalTokenCount": 95,
        "thoughtsTokenCount": 8,
    }


def test_a_gemini_reply_has_one_finished_candidate() -> None:
    reply = build_gemini_reply(
        "root", [{"text": "Hi"}], build_gemini_usage(3, 1), "root-1"
    )

    assert reply == AgentReply(
        "root",
        {
            "candidates": [
                {
                    "content": {"role": "model", "parts": [{"text": "Hi"}]},
                    "finishReason": "STOP",
                }
            ],
            "usageMetadata": {
                "promptTokenCount": 3,
                "candidatesTokenCount": 1,
                "totalTokenCount": 4,
            },
            "modelVersion": GEMINI_MODEL_VERSION,
            "responseId": "root-1",
        },
    )


def test_unused_replies_are_reported_per_agent() -> None:
    replies = AgentReplyQueues(
        [
            AgentReply("root", {"id": "root-1"}),
            AgentReply("root", {"id": "root-2"}),
            AgentReply("scout", {"id": "scout-1"}),
        ]
    )
    replies.take_next_reply("root")

    with pytest.raises(
        RuntimeError, match=r"never requested: \{'root': 1, 'scout': 1\}"
    ):
        replies.check_all_replies_used()


def test_a_scenario_script_can_define_dataclasses(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    script = tmp_path / "dataclass_scenario" / "script.py"
    script.parent.mkdir()
    script.write_text(
        "from __future__ import annotations\n"
        "import dataclasses\n"
        "from adk_otel_recorder.scenario import Scenario\n"
        "@dataclasses.dataclass(frozen=True)\n"
        "class Result:\n"
        "    value: int\n"
        "SCENARIO = Scenario(\n"
        "    name='dataclass_scenario', build_root=print, user_turns=(),\n"
        "    model_replies=(),\n"
        ")\n",
        encoding="utf-8",
    )
    monkeypatch.setattr(run_recording, "SCENARIOS_DIR", tmp_path)

    try:
        scenario = run_recording.load_scenario("dataclass_scenario")
    finally:
        sys.modules.pop("adk_otel_scenarios.dataclass_scenario", None)

    assert scenario.name == "dataclass_scenario"


def test_run_user_turn_passes_explicit_session_id() -> None:
    runner = _FakeRunner([_FakeEvent()])

    error = asyncio.run(
        run_user_turn(cast(Any, runner), _MESSAGE, session_id="e2e-session-42")
    )

    assert error is None
    assert runner.session_ids == ["e2e-session-42"]


def test_run_user_turn_can_detach_active_otel_context() -> None:
    from opentelemetry import context as otel_context

    runner = _FakeRunner([_FakeEvent()])
    token = otel_context.attach(otel_context.set_value("test-key", "parent"))
    try:
        error = asyncio.run(
            run_user_turn(
                cast(Any, runner), _MESSAGE, detach_trace_context=True
            )
        )
        restored = otel_context.get_value("test-key")
    finally:
        otel_context.detach(token)

    assert error is None
    assert runner.seen_otel_values == [None]
    assert restored == "parent"
