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

"""Tests for writing an ATIF document from agent call records."""

from __future__ import annotations

import dataclasses
import json
import typing
from typing import Any

import adk_otel_aqua.agent_calls_to_atif as agent_calls_to_atif_module
import pytest
from adk_otel_aqua import SpanRow
from adk_otel_aqua.agent_calls import (
    AgentCall,
    BlobPart,
    MediaPart,
    Message,
    ModelCall,
    ReasoningPart,
    Role,
    ServerToolCallPart,
    ServerToolResponsePart,
    SpanError,
    TextPart,
    ToolCallPart,
    ToolDefinition,
    ToolExecution,
    ToolResponsePart,
    UriPart,
    WorkflowRun,
)
from adk_otel_aqua.agent_calls_to_atif import agent_calls_to_atif
from aqua_atif.models import content as atif_content

# 2026-01-01T00:00:00Z in nanoseconds since the epoch.
_START = 1_767_225_600_000_000_000
_MILLISECOND = 1_000_000

_USER_TEXT = Message(Role.USER, (TextPart("Weather in Paris?"),))
_TOOL_CALL = Message(
    Role.MODEL, (ToolCallPart("get_weather", {"city": "Paris"}, "c0"),)
)
_TOOL_RESPONSE = Message(
    Role.USER, (ToolResponsePart("c0", {"weather": "sunny"}),)
)
_ANSWER = Message(Role.MODEL, (TextPart("Sunny."),))


def _build_span(span_id: str, start: int) -> SpanRow:
    """Builds the span of a record.

    Args:
        span_id: The span id.
        start: The start time, in milliseconds after `_START`.

    Returns:
        The span.
    """
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": span_id,
            "name": "span",
            "start_time_unix_nano": _START + start * _MILLISECOND,
            "end_time_unix_nano": _START + (start + 1) * _MILLISECOND,
        }
    )


def _build_model_call(
    span_id: str,
    start: int,
    input_messages: tuple[Message, ...],
    output_message: Message | None,
    **fields: Any,
) -> ModelCall:
    """Builds a model call with no optional fields unless given.

    Args:
        span_id: The span id.
        start: The start time, in milliseconds after `_START`.
        input_messages: The messages sent to the model. The writer reads the
            user message from the agent call, not from these messages.
        output_message: The message returned by the model; None when the
            model returned no output or the call records no messages.
        **fields: Values for the optional fields of `ModelCall`.

    Returns:
        The model call.
    """
    defaults: dict[str, Any] = {
        "system_instructions": None,
        "tool_definitions": None,
        "request_model": None,
        "response_model": None,
        "finish_reason": None,
        "invocation_id": None,
        "event_id": None,
        "input_tokens": None,
        "output_tokens": None,
        "cache_read_tokens": None,
        "cache_creation_tokens": None,
        "reasoning_tokens": None,
        "reasoning_tokens_limit": None,
        "input_tokens_by_modality": {},
        "output_tokens_by_modality": {},
        "cache_read_tokens_by_modality": {},
        "error": None,
    }
    return ModelCall(
        span=_build_span(span_id, start),
        input_messages=input_messages,
        output_message=output_message,
        **(defaults | fields),
    )


def _build_tool_execution(
    span_id: str,
    start: int,
    result: str | None = '{"weather": "sunny"}',
    error_type: str | None = None,
) -> ToolExecution:
    """Builds a tool execution of `get_weather`.

    Args:
        span_id: The span id; the call id is `call-<span id>`.
        start: The start time, in milliseconds after `_START`.
        result: The function response as JSON text, or None.
        error_type: The error of the tool span, or None.

    Returns:
        The tool execution, which did not raise.
    """
    return ToolExecution(
        span=_build_span(span_id, start),
        name="get_weather",
        call_id=f"call-{span_id}",
        arguments={"city": "Paris"},
        result=result,
        error_type=error_type,
        raised=False,
    )


def _build_agent_call(
    span_id: str,
    start: int,
    children: tuple[ModelCall | ToolExecution, ...],
    user_message: Message | None = _USER_TEXT,
) -> AgentCall:
    """Builds an agent call of `weather_agent` in session `session-1`.

    Args:
        span_id: The span id.
        start: The start time, in milliseconds after `_START`.
        children: The model calls and tool executions, in start order.
        user_message: The user's message of the invocation, or None.

    Returns:
        The agent call, without a version.
    """
    return AgentCall(
        span=_build_span(span_id, start),
        agent_name="weather_agent",
        session_id="session-1",
        agent_version=None,
        children=children,
        user_message=user_message,
    )


def _build_agent_call_with_tool() -> AgentCall:
    """Builds an agent call: a model call, a tool execution, a model call.

    Returns:
        The agent call, starting at 1 ms; its first model call starts at 2 ms.
    """
    return _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            _build_tool_execution("04", 3),
            _build_model_call("05", 4, (_TOOL_RESPONSE,), _ANSWER),
        ),
    )


def test_the_document_names_the_session_and_the_agent() -> None:
    document = agent_calls_to_atif([_build_agent_call_with_tool()])

    assert document["schema_version"] == "ATIF-v1.8"
    assert document["session_id"] == document["trajectory_id"] == "session-1"
    assert document["agent"] == {"name": "weather_agent", "version": ""}


def test_the_agent_version_is_the_version_of_the_runs() -> None:
    agent_call = dataclasses.replace(
        _build_agent_call_with_tool(), agent_version="1.2.0"
    )

    assert agent_calls_to_atif([agent_call])["agent"]["version"] == "1.2.0"


@pytest.mark.parametrize(
    ("versions", "expected"),
    [
        (("4", "5"), "5"),
        ((None, "5"), "5"),
        (("5", None), "5"),
        ((None, None), ""),
    ],
)
def test_the_agent_version_takes_the_latest_non_empty_revision(
    versions: tuple[str | None, str | None], expected: str
) -> None:
    first = dataclasses.replace(
        _build_agent_call_with_tool(), agent_version=versions[0]
    )
    second = dataclasses.replace(
        _build_agent_call_with_tool(),
        span=dataclasses.replace(
            _build_agent_call_with_tool().span,
            span_id="99",
            start_time_unix_nano=100,
        ),
        agent_version=versions[1],
    )

    assert agent_calls_to_atif([first, second])["agent"]["version"] == expected


def test_the_system_instructions_of_the_first_model_call_are_the_system_step() -> (
    None
):
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03",
                2,
                (_USER_TEXT,),
                _ANSWER,
                system_instructions="Answer weather questions.",
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[0] == {
        "step_id": 1,
        "source": "system",
        "message": "Answer weather questions.",
    }


def test_changed_system_instructions_add_a_timestamped_system_step() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _TOOL_CALL, system_instructions="A"
            ),
            _build_tool_execution("04", 3),
            _build_model_call(
                "05", 4, (_USER_TEXT,), _ANSWER, system_instructions="B"
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert [(step["source"], step["message"]) for step in steps] == [
        ("system", "A"),
        ("user", "Weather in Paris?"),
        ("agent", ""),
        ("system", "B"),
        ("agent", "Sunny."),
    ]
    assert steps[3] == {
        "step_id": 4,
        "source": "system",
        "timestamp": "2026-01-01T00:00:00.004000Z",
        "message": "B",
    }
    assert steps[4]["step_id"] == 5


def test_system_instructions_that_stay_the_same_add_one_system_step() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _TOOL_CALL, system_instructions="A"
            ),
            _build_tool_execution("04", 3),
            _build_model_call(
                "05", 4, (_USER_TEXT,), _ANSWER, system_instructions="A"
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert [step["source"] for step in steps] == [
        "system",
        "user",
        "agent",
        "agent",
    ]


def test_system_instructions_are_compared_across_the_root_agent_calls() -> None:
    def build_entry(span_id: str, start: int, instructions: str) -> AgentCall:
        return _build_agent_call(
            span_id,
            start,
            (
                _build_model_call(
                    f"{span_id}-m",
                    start + 1,
                    (_USER_TEXT,),
                    _ANSWER,
                    system_instructions=instructions,
                ),
            ),
            user_message=None,
        )

    entries = [
        build_entry("02", 1, "A"),
        build_entry("12", 10, "B"),
        build_entry("22", 20, "B"),
        build_entry("32", 30, "A"),
    ]

    steps = agent_calls_to_atif(entries)["steps"]

    assert [
        (step["source"], step["message"], step.get("timestamp"))
        for step in steps
        if step["source"] == "system"
    ] == [
        ("system", "A", None),
        ("system", "B", "2026-01-01T00:00:00.011000Z"),
        ("system", "A", "2026-01-01T00:00:00.031000Z"),
    ]


@pytest.mark.parametrize(
    ("second_root_instructions", "expected_root_system_messages"),
    [("X", ["X"]), ("Z", ["X", "Z"])],
    ids=["same-as-first-root-entry", "new-instructions"],
)
def test_an_active_sub_agent_turn_does_not_change_the_root_instructions(
    second_root_instructions: str, expected_root_system_messages: list[str]
) -> None:
    def build_root_entry(
        span_id: str, start: int, instructions: str
    ) -> AgentCall:
        return _build_agent_call(
            span_id,
            start,
            (
                _build_model_call(
                    f"{span_id}-m",
                    start + 1,
                    (_USER_TEXT,),
                    _ANSWER,
                    system_instructions=instructions,
                ),
            ),
            user_message=None,
        )

    entries = [
        build_root_entry("02", 1, "X"),
        _build_sub_agent_call("12", 10, "booking"),
        build_root_entry("22", 20, second_root_instructions),
    ]

    document = agent_calls_to_atif(entries)

    system_messages = [
        step["message"]
        for step in document["steps"]
        if step["source"] == "system" and "observation" not in step
    ]
    assert system_messages == expected_root_system_messages
    (subagent,) = document["subagent_trajectories"]
    assert subagent["steps"][0] == {
        "step_id": 1,
        "source": "system",
        "message": "You are booking.",
    }


def test_a_subagent_trajectory_adds_a_system_step_for_changed_instructions() -> (
    None
):
    researcher = _build_researcher_call("06", 4)
    changed = dataclasses.replace(
        researcher,
        children=(
            researcher.children[0],
            _build_tool_execution("07", 6),
            _build_model_call(
                "08",
                7,
                (_USER_TEXT,),
                _ANSWER,
                system_instructions="Restricted mode.",
            ),
        ),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            dataclasses.replace(
                _build_tool_execution("04", 3), agent_call=changed
            ),
            _build_model_call("05", 8, (_TOOL_RESPONSE,), _ANSWER),
        ),
    )

    (subagent,) = agent_calls_to_atif([agent_call])["subagent_trajectories"]

    assert [
        (step["source"], step["message"]) for step in subagent["steps"]
    ] == [
        ("system", "Research advisories."),
        ("agent", "Normal precautions."),
        ("system", "Restricted mode."),
        ("agent", "Sunny."),
    ]
    assert subagent["steps"][2]["timestamp"] == "2026-01-01T00:00:00.007000Z"


def test_a_new_user_message_is_a_user_step_at_the_start_of_its_agent_call() -> (
    None
):
    steps = agent_calls_to_atif([_build_agent_call_with_tool()])["steps"]

    assert steps[0] == {
        "step_id": 1,
        "source": "user",
        "timestamp": "2026-01-01T00:00:00.001000Z",
        "message": "Weather in Paris?",
    }


def test_a_function_response_adds_no_user_step() -> None:
    steps = agent_calls_to_atif([_build_agent_call_with_tool()])["steps"]

    assert [step["source"] for step in steps] == ["user", "agent", "agent"]


def test_a_second_agent_call_with_a_new_user_message_adds_a_user_step() -> None:
    second_text = Message(
        Role.USER, (TextPart("And in Rome?"), TextPart("Thanks."))
    )
    second_agent_call = _build_agent_call(
        "12",
        10,
        (_build_model_call("13", 11, (second_text,), _ANSWER),),
        user_message=second_text,
    )
    first_agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), _ANSWER),)
    )

    steps = agent_calls_to_atif([first_agent_call, second_agent_call])["steps"]

    assert [step["source"] for step in steps] == [
        "user",
        "agent",
        "user",
        "agent",
    ]
    assert steps[2] == {
        "step_id": 3,
        "source": "user",
        "timestamp": "2026-01-01T00:00:00.010000Z",
        "message": "And in Rome?\n\nThanks.",
    }


def test_an_agent_step_holds_the_model_call() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03",
                2,
                (_USER_TEXT,),
                _ANSWER,
                request_model="gemini-2.5-flash",
                response_model="gemini-2.5-flash-001",
                finish_reason="stop",
                invocation_id="e-1",
                event_id="event-1",
                input_tokens=75,
                output_tokens=20,
                cache_read_tokens=32,
                reasoning_tokens=8,
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1] == {
        "step_id": 2,
        "source": "agent",
        "timestamp": "2026-01-01T00:00:00.002000Z",
        "model_name": "gemini-2.5-flash-001",
        "message": "Sunny.",
        "metrics": {
            "prompt_tokens": 75,
            "completion_tokens": 20,
            "cached_tokens": 32,
            "extra": {"reasoning_tokens": 8},
        },
        "llm_call_count": 1,
        "extra": {
            "invocation_id": "e-1",
            "span_id": "03",
            "event_id": "event-1",
            "finish_reason": "stop",
        },
    }


def test_a_tool_execution_attaches_to_the_step_of_the_model_call_before_it() -> (
    None
):
    steps = agent_calls_to_atif([_build_agent_call_with_tool()])["steps"]

    assert steps[1]["message"] == ""
    assert steps[1]["tool_calls"] == [
        {
            "tool_call_id": "call-04",
            "function_name": "get_weather",
            "arguments": {"city": "Paris"},
        }
    ]
    assert steps[1]["observation"] == {
        "results": [
            {"source_call_id": "call-04", "content": '{"weather": "sunny"}'}
        ]
    }
    assert "tool_calls" not in steps[2]
    assert "observation" not in steps[2]


def test_a_tool_execution_without_a_result_has_no_content() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            _build_tool_execution("04", 3, result=None),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["observation"] == {
        "results": [{"source_call_id": "call-04"}]
    }


def test_a_user_message_with_media_is_a_list_of_content_parts() -> None:
    message = Message(
        Role.USER,
        (
            TextPart("Here is my view."),
            BlobPart("image/png", "iVBORw0K"),
            UriPart("image/jpeg", "gs://bucket/view.jpg"),
        ),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (message,), _ANSWER),),
        user_message=message,
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[0]["message"] == [
        {"type": "text", "text": "Here is my view."},
        {
            "type": "image",
            "source": {
                "media_type": "image/png",
                "path": "data:image/png;base64,iVBORw0K",
            },
        },
        {
            "type": "image",
            "source": {
                "media_type": "image/jpeg",
                "path": "gs://bucket/view.jpg",
            },
        },
    ]


def test_a_media_type_is_percent_encoded_in_the_data_url() -> None:
    media_type = 'application/pdf; name="résumé,v2.pdf"'
    message = Message(Role.USER, (BlobPart(media_type, "QUJD"),))
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (message,), _ANSWER),),
        user_message=message,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]
    source = step["extra"]["aqua"]["message"][0]["source"]

    assert source == {
        "media_type": media_type,
        "path": (
            "data:application/pdf;%20name=%22r%C3%A9sum%C3%A9%2Cv2.pdf%22"
            ";base64,QUJD"
        ),
    }


def test_a_user_message_with_only_an_image_is_a_user_step() -> None:
    message = Message(Role.USER, (BlobPart("image/png", "iVBORw0K"),))
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (message,), _ANSWER),),
        user_message=message,
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert [step["source"] for step in steps] == ["user", "agent"]


def test_an_answer_with_an_image_is_a_list_of_content_parts() -> None:
    answer = Message(
        Role.MODEL, (TextPart("Here."), BlobPart("image/png", "iVBORw0K"))
    )
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), answer),)
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["message"] == [
        {"type": "text", "text": "Here."},
        {
            "type": "image",
            "source": {
                "media_type": "image/png",
                "path": "data:image/png;base64,iVBORw0K",
            },
        },
    ]


def test_reasoning_parts_are_the_reasoning_content_and_not_the_message() -> (
    None
):
    answer = Message(
        Role.MODEL,
        (ReasoningPart("Mild."), ReasoningPart("Hilly."), TextPart("Layers.")),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), answer, reasoning_tokens_limit=512
            ),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["message"] == "Layers."
    assert step["reasoning_content"] == "Mild.\n\nHilly."
    assert step["reasoning_effort"] == 512


def test_a_step_without_reasoning_leaves_out_the_reasoning_fields() -> None:
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), _ANSWER),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert "reasoning_content" not in step
    assert "reasoning_effort" not in step


def test_a_tool_result_with_an_error_names_its_type() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            _build_tool_execution(
                "04", 3, result="Traceback", error_type="RuntimeError"
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["observation"] == {
        "results": [
            {
                "source_call_id": "call-04",
                "content": "Traceback",
                "extra": {"error": {"type": "RuntimeError"}},
            }
        ]
    }


def test_metrics_extra_holds_the_token_counts_by_modality() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03",
                2,
                (_USER_TEXT,),
                _ANSWER,
                reasoning_tokens=21,
                input_tokens_by_modality={"text": 412, "image": 3},
                output_tokens_by_modality={"text": 14},
                cache_read_tokens_by_modality={"text": 256},
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["metrics"] == {
        "extra": {
            "reasoning_tokens": 21,
            "prompt_tokens_by_modality": {"text": 412, "image": 3},
            "completion_tokens_by_modality": {"text": 14},
            "cached_tokens_by_modality": {"text": 256},
        }
    }
    assert list(steps[1]["metrics"]["extra"]) == [
        "reasoning_tokens",
        "prompt_tokens_by_modality",
        "completion_tokens_by_modality",
        "cached_tokens_by_modality",
    ]


def test_metrics_extra_leaves_out_an_empty_modality_mapping() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03",
                2,
                (_USER_TEXT,),
                _ANSWER,
                output_tokens_by_modality={"audio": 2},
            ),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["metrics"] == {
        "extra": {"completion_tokens_by_modality": {"audio": 2}}
    }


def test_metrics_leave_out_absent_values() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (_USER_TEXT,), _ANSWER, input_tokens=52),),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["metrics"] == {"prompt_tokens": 52}


def test_final_metrics_sum_the_steps_that_have_a_value() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03",
                2,
                (_USER_TEXT,),
                _TOOL_CALL,
                input_tokens=52,
                output_tokens=6,
            ),
            _build_tool_execution("04", 3),
            _build_model_call(
                "05",
                4,
                (_TOOL_RESPONSE,),
                _ANSWER,
                input_tokens=75,
                output_tokens=20,
                cache_read_tokens=32,
            ),
        ),
    )

    document = agent_calls_to_atif([agent_call])

    assert document["final_metrics"] == {
        "total_prompt_tokens": 127,
        "total_completion_tokens": 26,
        "total_cached_tokens": 32,
        "total_steps": 3,
    }


def test_the_step_model_name_falls_back_to_the_request_model() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _ANSWER, request_model="gemini-2.5-pro"
            ),
        ),
    )

    document = agent_calls_to_atif([agent_call])

    assert document["steps"][1]["model_name"] == "gemini-2.5-pro"
    assert document["agent"]["model_name"] == "gemini-2.5-pro"


def test_the_agent_has_no_model_name_when_model_calls_request_two_models() -> (
    None
):
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _TOOL_CALL, request_model="model-a"
            ),
            _build_tool_execution("04", 3),
            _build_model_call(
                "05",
                4,
                (_TOOL_RESPONSE,),
                _ANSWER,
                request_model="model-b",
            ),
        ),
    )

    assert "model_name" not in agent_calls_to_atif([agent_call])["agent"]


def test_the_tool_definitions_are_the_union_over_all_model_calls() -> None:
    weather = ToolDefinition(
        "get_weather", "function", "Returns the weather.", {"type": "object"}
    )
    clock = ToolDefinition("get_time", "function", None, None)
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _TOOL_CALL, tool_definitions=(weather,)
            ),
            _build_tool_execution("04", 3),
            _build_model_call(
                "05",
                4,
                (_TOOL_RESPONSE,),
                _ANSWER,
                tool_definitions=(clock, weather),
            ),
        ),
    )

    agent = agent_calls_to_atif([agent_call])["agent"]

    assert agent["tool_definitions"] == [
        {
            "type": "function",
            "function": {
                "name": "get_weather",
                "description": "Returns the weather.",
                "parameters": {"type": "object"},
            },
        },
        {"type": "function", "function": {"name": "get_time"}},
    ]


def test_a_built_in_tool_definition_is_its_type_alone() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03",
                2,
                (_USER_TEXT,),
                _ANSWER,
                tool_definitions=(
                    ToolDefinition(
                        "google_search", "google_search", None, None
                    ),
                    ToolDefinition("get_time", "function", None, None),
                ),
            ),
        ),
    )

    agent = agent_calls_to_atif([agent_call])["agent"]

    assert agent["tool_definitions"] == [
        {"type": "google_search"},
        {"type": "function", "function": {"name": "get_time"}},
    ]


def test_the_agent_has_no_tool_definitions_when_no_model_call_records_any() -> (
    None
):
    assert (
        "tool_definitions"
        not in agent_calls_to_atif([_build_agent_call_with_tool()])["agent"]
    )


def _build_researcher_call(span_id: str, start: int) -> AgentCall:
    """Builds the agent call of a `researcher` agent that a tool ran.

    Args:
        span_id: The span id of the agent call; its model call has the span
            id `<span id>-m`.
        start: The start time, in milliseconds after `_START`.

    Returns:
        The agent call, in session `nested-session`, with one model call that
        has system instructions and an input token count of 40.
    """
    return dataclasses.replace(
        _build_agent_call(
            span_id,
            start,
            (
                _build_model_call(
                    f"{span_id}-m",
                    start + 1,
                    (Message(Role.USER, (TextPart("Advisory for Portugal"),)),),
                    Message(Role.MODEL, (TextPart("Normal precautions."),)),
                    system_instructions="Research advisories.",
                    request_model="research-model-1",
                    input_tokens=40,
                ),
            ),
            user_message=None,
        ),
        agent_name="researcher",
        session_id="nested-session",
    )


def test_an_agent_tool_result_references_its_subagent_trajectory() -> None:
    agent_tool = dataclasses.replace(
        _build_tool_execution("04", 3),
        agent_call=_build_researcher_call("06", 4),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _TOOL_CALL, input_tokens=9
            ),
            agent_tool,
            _build_model_call("05", 8, (_TOOL_RESPONSE,), _ANSWER),
        ),
    )

    document = agent_calls_to_atif([agent_call])

    assert document["steps"][1]["observation"]["results"] == [
        {
            "source_call_id": "call-04",
            "content": '{"weather": "sunny"}',
            "subagent_trajectory_ref": [{"trajectory_id": "researcher:06"}],
        }
    ]
    assert document["final_metrics"]["total_prompt_tokens"] == 9
    (subagent,) = document["subagent_trajectories"]
    assert subagent == {
        "schema_version": "ATIF-v1.8",
        "session_id": "nested-session",
        "trajectory_id": "researcher:06",
        "agent": {
            "name": "researcher",
            "version": "",
            "model_name": "research-model-1",
        },
        "steps": [
            {
                "step_id": 1,
                "source": "system",
                "message": "Research advisories.",
            },
            {
                "step_id": 2,
                "source": "agent",
                "timestamp": "2026-01-01T00:00:00.005000Z",
                "model_name": "research-model-1",
                "message": "Normal precautions.",
                "metrics": {"prompt_tokens": 40},
                "llm_call_count": 1,
                "extra": {"span_id": "06-m"},
            },
        ],
        "final_metrics": {"total_prompt_tokens": 40, "total_steps": 2},
    }


def test_only_the_root_declares_that_it_records_tool_errors() -> None:
    agent_tool = dataclasses.replace(
        _build_tool_execution("04", 3),
        agent_call=_build_researcher_call("06", 4),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL), agent_tool),
    )

    document = agent_calls_to_atif([agent_call])

    assert document["extra"] == {"aqua": {"records_tool_errors": True}}
    (subagent,) = document["subagent_trajectories"]
    assert "extra" not in subagent


def test_subagent_trajectories_nest_and_follow_step_order() -> None:
    inner = _build_researcher_call("09", 6)
    middle = dataclasses.replace(
        _build_researcher_call("07", 4),
        children=(
            _build_researcher_call("07", 4).children[0],
            dataclasses.replace(
                _build_tool_execution("08", 5), agent_call=inner
            ),
        ),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            dataclasses.replace(
                _build_tool_execution("04", 3), agent_call=middle
            ),
            _build_model_call("05", 10, (_TOOL_RESPONSE,), _TOOL_CALL),
            dataclasses.replace(
                _build_tool_execution("06", 11),
                agent_call=_build_researcher_call("12", 12),
            ),
        ),
    )

    document = agent_calls_to_atif([agent_call])

    assert [
        trajectory["trajectory_id"]
        for trajectory in document["subagent_trajectories"]
    ] == ["researcher:07", "researcher:12"]
    (nested,) = document["subagent_trajectories"][0]["subagent_trajectories"]
    assert nested["trajectory_id"] == "researcher:09"


def test_a_trajectory_without_agent_tools_has_no_subagent_trajectories() -> (
    None
):
    document = agent_calls_to_atif([_build_agent_call_with_tool()])

    assert "subagent_trajectories" not in document


def test_metrics_extra_holds_the_cache_creation_tokens() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call(
                "03", 2, (_USER_TEXT,), _ANSWER, cache_creation_tokens=64
            ),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["metrics"] == {"extra": {"cache_creation_tokens": 64}}


def _build_messageless_model_call(
    span_id: str, start: int, **fields: Any
) -> ModelCall:
    """Builds a model call that recorded no messages.

    Args:
        span_id: The span id.
        start: The start time, in milliseconds after `_START`.
        **fields: Values for the optional fields of `ModelCall`.

    Returns:
        The model call, with no input and no output messages.
    """
    return _build_model_call(span_id, start, (), None, **fields)


def test_a_step_without_messages_marks_its_missing_fields() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_messageless_model_call("03", 2),
            dataclasses.replace(
                _build_tool_execution("04", 3, result=None), arguments=None
            ),
            _build_messageless_model_call("05", 4, finish_reason="stop"),
        ),
        user_message=None,
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[0] == {
        "step_id": 1,
        "source": "agent",
        "timestamp": "2026-01-01T00:00:00.002000Z",
        "message": "",
        "tool_calls": [
            {
                "tool_call_id": "call-04",
                "function_name": "get_weather",
                "arguments": {},
                "extra": {"aqua": {"missing": ["arguments"]}},
            }
        ],
        "observation": {
            "results": [
                {
                    "source_call_id": "call-04",
                    "extra": {"aqua": {"missing": ["content"]}},
                }
            ]
        },
        "llm_call_count": 1,
        "extra": {"span_id": "03", "aqua": {"missing": ["message"]}},
    }
    assert steps[1]["message"] == ""
    assert steps[1]["extra"] == {
        "span_id": "05",
        "finish_reason": "stop",
        "aqua": {"missing": ["message"]},
    }


def test_a_step_without_messages_marks_only_absent_tool_content() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_messageless_model_call("03", 2),
            _build_tool_execution("04", 3),
        ),
        user_message=None,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]

    assert step["tool_calls"][0] == {
        "tool_call_id": "call-04",
        "function_name": "get_weather",
        "arguments": {"city": "Paris"},
    }
    assert step["observation"] == {
        "results": [
            {"source_call_id": "call-04", "content": '{"weather": "sunny"}'}
        ]
    }
    assert step["extra"]["aqua"] == {"missing": ["message"]}


def test_a_step_with_messages_has_no_missing_marker() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            _build_tool_execution("04", 3, result=None),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert "aqua" not in step["extra"]
    assert "extra" not in step["tool_calls"][0]
    assert step["observation"] == {"results": [{"source_call_id": "call-04"}]}


def test_a_step_without_messages_marks_only_a_missing_result() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_messageless_model_call("03", 2),
            _build_tool_execution("04", 3, result=None),
        ),
        user_message=None,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]

    assert step["tool_calls"][0]["arguments"] == {"city": "Paris"}
    assert "extra" not in step["tool_calls"][0]
    assert step["observation"] == {
        "results": [
            {
                "source_call_id": "call-04",
                "extra": {"aqua": {"missing": ["content"]}},
            }
        ]
    }
    assert step["extra"]["aqua"] == {"missing": ["message"]}


def test_a_missing_result_marker_joins_the_error_of_the_result() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_messageless_model_call("03", 2),
            _build_tool_execution(
                "04", 3, result=None, error_type="TOOL_ERROR"
            ),
        ),
        user_message=None,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]

    assert step["observation"] == {
        "results": [
            {
                "source_call_id": "call-04",
                "extra": {
                    "error": {"type": "TOOL_ERROR"},
                    "aqua": {"missing": ["content"]},
                },
            }
        ]
    }


def test_a_step_with_messages_does_not_replace_absent_arguments() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            dataclasses.replace(_build_tool_execution("04", 3), arguments=None),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    # `telemetry_to_agent_calls` fills the arguments after a model call with
    # messages, so only a model call without messages gets `{}` and a marker.
    assert step["tool_calls"][0]["arguments"] is None
    assert "aqua" not in step["extra"]
    assert "extra" not in step["tool_calls"][0]


_CALLBACK_ANSWER = Message(Role.MODEL, (TextPart("Please ask again later."),))


def test_a_failed_model_call_step_holds_its_error_without_a_marker() -> None:
    model_call = _build_model_call(
        "03",
        2,
        (_USER_TEXT,),
        None,
        error=SpanError("429", "429 RESOURCE_EXHAUSTED."),
    )
    agent_call = _build_agent_call("02", 1, (model_call,))

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step == {
        "step_id": 2,
        "source": "agent",
        "timestamp": "2026-01-01T00:00:00.002000Z",
        "message": "",
        "llm_call_count": 1,
        "extra": {
            "span_id": "03",
            "error": {"type": "429", "message": "429 RESOURCE_EXHAUSTED."},
        },
    }


def test_a_blocked_model_call_step_has_no_error_and_no_marker() -> None:
    model_call = _build_model_call(
        "03", 2, (_USER_TEXT,), None, finish_reason="safety"
    )
    agent_call = _build_agent_call("02", 1, (model_call,))

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["message"] == ""
    assert step["extra"] == {"span_id": "03", "finish_reason": "safety"}


def test_a_model_call_error_without_a_status_message_has_only_its_type() -> (
    None
):
    model_call = _build_model_call(
        "03",
        2,
        (_USER_TEXT,),
        None,
        error=SpanError("httpx.ConnectError", None),
    )
    agent_call = _build_agent_call("02", 1, (model_call,))

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["extra"]["error"] == {"type": "httpx.ConnectError"}


def test_the_callback_answer_of_a_failed_model_call_is_its_message() -> None:
    model_call = _build_model_call(
        "03",
        2,
        (_USER_TEXT,),
        None,
        error=SpanError("503", "503 UNAVAILABLE."),
        callback_answer=_CALLBACK_ANSWER,
    )
    agent_call = _build_agent_call("02", 1, (model_call,))

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["message"] == "Please ask again later."
    assert step["extra"]["error"] == {
        "type": "503",
        "message": "503 UNAVAILABLE.",
    }
    assert "aqua" not in step["extra"]


def test_an_agent_call_without_children_is_one_agent_step() -> None:
    agent_call = dataclasses.replace(
        _build_agent_call("02", 1, ()), callback_answer=_CALLBACK_ANSWER
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps == [
        {
            "step_id": 1,
            "source": "user",
            "timestamp": "2026-01-01T00:00:00.001000Z",
            "message": "Weather in Paris?",
        },
        {
            "step_id": 2,
            "source": "agent",
            "timestamp": "2026-01-01T00:00:00.001000Z",
            "message": "Please ask again later.",
            "llm_call_count": 0,
            "extra": {"span_id": "02"},
        },
    ]


def test_an_agent_call_without_children_holds_its_error() -> None:
    agent_call = dataclasses.replace(
        _build_agent_call("02", 1, ()),
        error=SpanError("RuntimeError", "RuntimeError: read-only"),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step == {
        "step_id": 2,
        "source": "agent",
        "timestamp": "2026-01-01T00:00:00.001000Z",
        "message": "",
        "llm_call_count": 0,
        "extra": {
            "span_id": "02",
            "error": {
                "type": "RuntimeError",
                "message": "RuntimeError: read-only",
            },
        },
    }


def test_the_error_of_an_agent_call_with_children_is_not_written() -> None:
    agent_call = dataclasses.replace(
        _build_agent_call_with_tool(),
        error=SpanError("RuntimeError", "RuntimeError: timed out"),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert all("error" not in step.get("extra", {}) for step in steps)


def _build_sub_agent_call(
    span_id: str, start: int, agent_name: str, **fields: Any
) -> AgentCall:
    """Builds the agent call of a sub-agent with one model call.

    Args:
        span_id: The span id; its model call has the span id `<span id>-m`.
        start: The start time, in milliseconds after `_START`.
        agent_name: The agent name.
        **fields: Values for other fields of `AgentCall`.

    Returns:
        The agent call, without a user message.
    """
    return dataclasses.replace(
        _build_agent_call(
            span_id,
            start,
            (
                _build_model_call(
                    f"{span_id}-m",
                    start + 1,
                    (_USER_TEXT,),
                    _ANSWER,
                    system_instructions=f"You are {agent_name}.",
                ),
            ),
            user_message=None,
        ),
        agent_name=agent_name,
        **fields,
    )


def _build_workflow_agent_call(
    span_id: str,
    start: int,
    sub_agent_calls: tuple[tuple[AgentCall, ...], ...],
    user_message: Message | None = None,
) -> AgentCall:
    """Builds the agent call of a workflow agent `pipeline`.

    Args:
        span_id: The span id.
        start: The start time, in milliseconds after `_START`.
        sub_agent_calls: The groups of its sub-agent calls.
        user_message: The user's message of the invocation, or None.

    Returns:
        The agent call, without model calls.
    """
    return dataclasses.replace(
        _build_agent_call(span_id, start, (), user_message=user_message),
        agent_name="pipeline",
        sub_agent_calls=sub_agent_calls,
    )


def test_an_entry_of_another_agent_is_a_delegation_step() -> None:
    booking = _build_sub_agent_call(
        "12",
        10,
        "booking",
        user_message=Message(Role.USER, (TextPart("Yes."),)),
    )

    document = agent_calls_to_atif([_build_agent_call_with_tool(), booking])

    assert [step["source"] for step in document["steps"]] == [
        "user",
        "agent",
        "agent",
        "user",
        "system",
    ]
    assert document["steps"][3:] == [
        {
            "step_id": 4,
            "source": "user",
            "timestamp": "2026-01-01T00:00:00.010000Z",
            "message": "Yes.",
        },
        {
            "step_id": 5,
            "source": "system",
            "timestamp": "2026-01-01T00:00:00.010000Z",
            "message": "",
            "observation": {
                "results": [
                    {
                        "subagent_trajectory_ref": [
                            {"trajectory_id": "booking:12"}
                        ]
                    }
                ]
            },
        },
    ]
    (trajectory,) = document["subagent_trajectories"]
    assert trajectory["trajectory_id"] == "booking:12"
    assert [step["source"] for step in trajectory["steps"]] == [
        "system",
        "agent",
    ]
    assert document["final_metrics"]["total_steps"] == 5


def test_an_entry_without_a_user_message_has_no_user_step() -> None:
    second = _build_agent_call(
        "12",
        10,
        (_build_model_call("13", 11, (_USER_TEXT,), _ANSWER),),
        user_message=None,
    )

    steps = agent_calls_to_atif([_build_agent_call_with_tool(), second])[
        "steps"
    ]

    assert [step["source"] for step in steps] == [
        "user",
        "agent",
        "agent",
        "agent",
    ]


def test_a_workflow_agent_writes_one_dispatch_step_per_group() -> None:
    planner = _build_sub_agent_call("03", 3, "planner")
    hotel_scout = _build_sub_agent_call("05", 5, "hotel_scout")
    activity_scout = _build_sub_agent_call("07", 5, "activity_scout")
    pipeline = _build_workflow_agent_call(
        "02", 1, ((planner,), (hotel_scout, activity_scout))
    )
    transfer = dataclasses.replace(
        _build_tool_execution("04", 3), agent_call=pipeline
    )
    root = _build_agent_call(
        "10",
        0,
        (_build_model_call("11", 0, (_USER_TEXT,), _TOOL_CALL), transfer),
    )

    document = agent_calls_to_atif([root])

    (trajectory,) = document["subagent_trajectories"]
    assert trajectory["agent"] == {"name": "pipeline", "version": ""}
    assert trajectory["final_metrics"] == {"total_steps": 2}
    assert trajectory["steps"] == [
        {
            "step_id": 1,
            "source": "agent",
            "timestamp": "2026-01-01T00:00:00.003000Z",
            "message": "",
            "observation": {
                "results": [
                    {
                        "subagent_trajectory_ref": [
                            {"trajectory_id": "planner:03"}
                        ]
                    }
                ]
            },
            "llm_call_count": 0,
            "extra": {"span_id": "02"},
        },
        {
            "step_id": 2,
            "source": "agent",
            "timestamp": "2026-01-01T00:00:00.005000Z",
            "message": "",
            "observation": {
                "results": [
                    {
                        "subagent_trajectory_ref": [
                            {"trajectory_id": "hotel_scout:05"}
                        ]
                    },
                    {
                        "subagent_trajectory_ref": [
                            {"trajectory_id": "activity_scout:07"}
                        ]
                    },
                ]
            },
            "llm_call_count": 0,
            "extra": {"span_id": "02"},
        },
    ]
    assert [
        nested["trajectory_id"]
        for nested in trajectory["subagent_trajectories"]
    ] == ["planner:03", "hotel_scout:05", "activity_scout:07"]


def test_a_workflow_root_has_no_system_step_and_no_model_name() -> None:
    root = _build_workflow_agent_call(
        "02",
        1,
        ((_build_sub_agent_call("03", 3, "drafter"),),),
        user_message=_USER_TEXT,
    )

    document = agent_calls_to_atif([root])

    assert document["agent"] == {"name": "pipeline", "version": ""}
    assert [step["source"] for step in document["steps"]] == ["user", "agent"]
    assert document["final_metrics"] == {"total_steps": 2}
    assert [
        trajectory["trajectory_id"]
        for trajectory in document["subagent_trajectories"]
    ] == ["drafter:03"]


def test_server_tool_calls_come_before_the_function_tools_of_a_step() -> None:
    output = Message(
        Role.MODEL,
        (
            ServerToolCallPart(
                "google_search_web", {"queries": ["Lisbon"]}, "search-1"
            ),
            ServerToolResponsePart(
                "google_search_web", "search-1", {"results": ["Fair"]}
            ),
            ServerToolCallPart("code_execution", {"code": "1"}, None),
            ServerToolResponsePart(
                "code_execution", None, {"outcome": "OUTCOME_OK", "output": "é"}
            ),
            ToolCallPart("get_weather", {"city": "Paris"}, "c0"),
        ),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), output),
            _build_tool_execution("04", 3),
            _build_model_call("05", 4, (_TOOL_RESPONSE,), _ANSWER),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["tool_calls"] == [
        {
            "tool_call_id": "search-1",
            "function_name": "google_search_web",
            "arguments": {"queries": ["Lisbon"]},
        },
        {
            "tool_call_id": "call-03-2",
            "function_name": "code_execution",
            "arguments": {"code": "1"},
        },
        {
            "tool_call_id": "call-04",
            "function_name": "get_weather",
            "arguments": {"city": "Paris"},
        },
    ]
    assert step["observation"]["results"] == [
        {
            "source_call_id": "search-1",
            "content": '{"results": ["Fair"]}',
        },
        {
            "source_call_id": "call-03-2",
            "content": '{"outcome": "OUTCOME_OK", "output": "é"}',
        },
        {"source_call_id": "call-04", "content": '{"weather": "sunny"}'},
    ]


def test_a_failed_code_execution_result_holds_its_outcome_as_error() -> None:
    response = {"outcome": "OUTCOME_FAILED", "output": "NameError: x"}
    output = Message(
        Role.MODEL,
        (
            ServerToolCallPart("code_execution", {"code": "x"}, None),
            ServerToolResponsePart("code_execution", None, response),
            TextPart("It failed."),
        ),
    )
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), output),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["observation"] == {
        "results": [
            {
                "source_call_id": "call-03-0",
                "content": json.dumps(response),
                "extra": {"error": {"type": "OUTCOME_FAILED"}},
            }
        ]
    }


def test_an_outcome_field_of_another_server_tool_is_not_an_error() -> None:
    output = Message(
        Role.MODEL,
        (
            ServerToolCallPart("google_search_web", {"queries": ["x"]}, "s1"),
            ServerToolResponsePart(
                "google_search_web", "s1", {"outcome": "OUTCOME_FAILED"}
            ),
        ),
    )
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), output),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert "extra" not in step["observation"]["results"][0]


def test_a_step_with_only_a_server_tool_has_its_call_and_result() -> None:
    output = Message(
        Role.MODEL,
        (
            ServerToolCallPart("code_execution", {"code": "1"}, None),
            ServerToolResponsePart("code_execution", None, {"output": "1"}),
            TextPart("One."),
        ),
    )
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), output),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["message"] == "One."
    assert step["tool_calls"] == [
        {
            "tool_call_id": "call-03-0",
            "function_name": "code_execution",
            "arguments": {"code": "1"},
        }
    ]
    assert step["observation"] == {
        "results": [
            {"source_call_id": "call-03-0", "content": '{"output": "1"}'}
        ]
    }


_DOCUMENTS = Message(
    Role.USER,
    (
        TextPart("My invoice and my view."),
        BlobPart("application/pdf", "JVBE"),
        UriPart("image/png", "gs://bucket/view.png"),
    ),
)
_DOCUMENT_PARTS = [
    {"type": "text", "text": "My invoice and my view."},
    {
        "type": "file",
        "source": {
            "media_type": "application/pdf",
            "path": "data:application/pdf;base64,JVBE",
        },
    },
    {
        "type": "image",
        "source": {"media_type": "image/png", "path": "gs://bucket/view.png"},
    },
]


_WAV = BlobPart("audio/wav", "UklG")
_WAV_PART = {
    "type": "audio",
    "source": {"media_type": "audio/wav", "path": "data:audio/wav;base64,UklG"},
}


def _build_user_step_from_message(message: Message) -> dict[str, Any]:
    """Converts an agent call whose user message is `message`.

    Args:
        message: The user message.

    Returns:
        The user step of the document.
    """
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (message,), _ANSWER),),
        user_message=message,
    )
    return agent_calls_to_atif([agent_call])["steps"][0]


def test_a_user_message_with_text_an_image_and_audio_is_native_content() -> (
    None
):
    message = Message(
        Role.USER,
        (TextPart("My view."), BlobPart("image/png", "iVBO"), _WAV),
    )

    step = _build_user_step_from_message(message)

    assert step["message"] == [
        {"type": "text", "text": "My view."},
        {
            "type": "image",
            "source": {
                "media_type": "image/png",
                "path": "data:image/png;base64,iVBO",
            },
        },
        _WAV_PART,
    ]
    assert "extra" not in step


def test_audio_next_to_a_pdf_stays_an_audio_part_in_the_aqua_list() -> None:
    message = Message(Role.USER, (BlobPart("application/pdf", "JVBE"), _WAV))

    step = _build_user_step_from_message(message)

    assert step["message"] == ""
    assert step["extra"] == {
        "aqua": {"message": [_DOCUMENT_PARTS[1], _WAV_PART]}
    }


@pytest.mark.parametrize("media_type", ["audio/mp3", "audio/MP3"])
def test_audio_of_an_alias_media_type_is_native_content(
    media_type: str,
) -> None:
    message = Message(Role.USER, (UriPart(media_type, "gs://bucket/memo.mp3"),))

    step = _build_user_step_from_message(message)

    assert step["message"] == [
        {
            "type": "audio",
            "source": {
                "media_type": media_type,
                "path": "gs://bucket/memo.mp3",
            },
        }
    ]


def test_the_audio_media_types_match_the_atif_audio_types() -> None:
    # Reads a private name of `aqua_atif` on purpose, to keep the copy in sync.
    aliases = atif_content._AUDIO_MEDIA_TYPE_ALIASES

    assert agent_calls_to_atif_module._ATIF_AUDIO_MEDIA_TYPES == {
        *typing.get_args(atif_content.AudioMediaType),
        *aliases,
    }


def test_the_image_media_types_match_the_atif_image_types() -> None:
    assert agent_calls_to_atif_module._ATIF_IMAGE_MEDIA_TYPES == set(
        typing.get_args(atif_content.ImageMediaType)
    )


def test_a_user_message_with_media_that_atif_cannot_hold_is_in_the_extra() -> (
    None
):
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (_DOCUMENTS,), _ANSWER),),
        user_message=_DOCUMENTS,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]

    assert step["message"] == ""
    assert step["extra"] == {"aqua": {"message": _DOCUMENT_PARTS}}


def test_an_answer_with_media_that_atif_cannot_hold_is_in_the_extra() -> None:
    answer = dataclasses.replace(_DOCUMENTS, role=Role.MODEL)
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), answer),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["message"] == ""
    assert step["extra"] == {
        "span_id": "03",
        "aqua": {"message": _DOCUMENT_PARTS},
    }


def test_a_tool_execution_with_a_rerun_has_one_result_per_run() -> None:
    tool = _build_tool_execution("04", 3, result='{"error": "Confirm."}')
    rerun = dataclasses.replace(
        _build_tool_execution("13", 100, error_type="TOOL_ERROR"),
        call_id=tool.call_id,
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            dataclasses.replace(tool, reruns=(rerun,)),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["tool_calls"] == [
        {
            "tool_call_id": "call-04",
            "function_name": "get_weather",
            "arguments": {"city": "Paris"},
        }
    ]
    assert step["observation"]["results"] == [
        {"source_call_id": "call-04", "content": '{"error": "Confirm."}'},
        {
            "source_call_id": "call-04",
            "content": '{"weather": "sunny"}',
            "extra": {"error": {"type": "TOOL_ERROR"}},
        },
    ]


def test_a_pending_tool_execution_has_a_call_and_no_result() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            dataclasses.replace(
                _build_tool_execution("04", 3, result=None), pending=True
            ),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert [call["tool_call_id"] for call in step["tool_calls"]] == ["call-04"]
    assert "observation" not in step


def test_function_calls_without_tool_executions_follow_the_server_tools() -> (
    None
):
    output = Message(
        Role.MODEL,
        (
            ServerToolCallPart("code_execution", {"code": "1"}, None),
            ServerToolResponsePart("code_execution", None, {"output": "1"}),
            ToolCallPart("get_weather", {"city": "Paris"}, "get_weather_2"),
            ToolCallPart("get_time", {}, "get_time_3"),
        ),
    )
    agent_call = _build_agent_call(
        "02", 1, (_build_model_call("03", 2, (_USER_TEXT,), output),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["tool_calls"] == [
        {
            "tool_call_id": "call-03-0",
            "function_name": "code_execution",
            "arguments": {"code": "1"},
        },
        {
            "tool_call_id": "call-03-2",
            "function_name": "get_weather",
            "arguments": {"city": "Paris"},
        },
        {
            "tool_call_id": "call-03-3",
            "function_name": "get_time",
            "arguments": {},
        },
    ]
    assert step["observation"] == {
        "results": [
            {"source_call_id": "call-03-0", "content": '{"output": "1"}'}
        ]
    }


def test_a_callback_answer_with_a_pdf_is_in_the_extra_of_its_step() -> None:
    agent_call = dataclasses.replace(
        _build_agent_call("02", 1, ()),
        callback_answer=dataclasses.replace(_DOCUMENTS, role=Role.MODEL),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["llm_call_count"] == 0
    assert step["message"] == ""
    assert step["extra"] == {
        "span_id": "02",
        "aqua": {"message": _DOCUMENT_PARTS},
    }


def test_the_video_metadata_of_an_image_part_is_in_the_step_extra() -> None:
    video_metadata = {"start_offset": "2s", "end_offset": "12s", "fps": 2}
    message = Message(
        Role.USER,
        (
            TextPart("My walk."),
            UriPart("image/jpeg", "gs://bucket/walk.jpg", video_metadata),
        ),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_model_call("03", 2, (message,), _ANSWER),),
        user_message=message,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]

    assert step["message"] == [
        {"type": "text", "text": "My walk."},
        {
            "type": "image",
            "source": {
                "media_type": "image/jpeg",
                "path": "gs://bucket/walk.jpg",
            },
        },
    ]
    assert step["extra"] == {"video_metadata": {"1": video_metadata}}


def _build_agent_call_with_result_media(
    result: str | None, media: tuple[MediaPart, ...]
) -> AgentCall:
    """Builds an agent call whose tool result holds media.

    Args:
        result: The function response as JSON text, or None.
        media: The media of the function response.

    Returns:
        The agent call: a model call, the tool execution `04`, a model call.
    """
    tool = dataclasses.replace(
        _build_tool_execution("04", 3, result=result), result_media=media
    )
    return _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            tool,
            _build_model_call("05", 4, (_TOOL_RESPONSE,), _ANSWER),
        ),
    )


def test_a_tool_result_with_an_image_is_a_list_of_content_parts() -> None:
    agent_call = _build_agent_call_with_result_media(
        '{"weather": "sunny"}', (BlobPart("image/png", "iVBO"),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["observation"]["results"] == [
        {
            "source_call_id": "call-04",
            "content": [
                {"type": "text", "text": '{"weather": "sunny"}'},
                {
                    "type": "image",
                    "source": {
                        "media_type": "image/png",
                        "path": "data:image/png;base64,iVBO",
                    },
                },
            ],
        }
    ]


def test_a_tool_result_with_media_that_atif_cannot_hold_is_in_the_extra() -> (
    None
):
    agent_call = _build_agent_call_with_result_media(
        '{"weather": "sunny"}',
        (
            BlobPart("application/pdf", "JVBE"),
            UriPart("image/png", "gs://bucket/view.png"),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["observation"]["results"] == [
        {
            "source_call_id": "call-04",
            "extra": {
                "aqua": {
                    "content": [
                        {"type": "text", "text": '{"weather": "sunny"}'},
                        *_DOCUMENT_PARTS[1:],
                    ]
                }
            },
        }
    ]


def test_a_result_whose_parts_are_in_the_aqua_list_is_not_marked_missing() -> (
    None
):
    tool = dataclasses.replace(
        _build_tool_execution("04", 3, result=None),
        result_media=(BlobPart("application/pdf", "JVBE"),),
    )
    agent_call = _build_agent_call(
        "02",
        1,
        (_build_messageless_model_call("03", 2), tool),
        user_message=None,
    )

    step = agent_calls_to_atif([agent_call])["steps"][0]

    assert step["observation"]["results"] == [
        {
            "source_call_id": "call-04",
            "extra": {"aqua": {"content": [_DOCUMENT_PARTS[1]]}},
        }
    ]


def test_a_tool_result_of_only_an_image_holds_no_text_part() -> None:
    agent_call = _build_agent_call_with_result_media(
        None, (UriPart("image/png", "gs://bucket/view.png"),)
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["observation"]["results"] == [
        {
            "source_call_id": "call-04",
            "content": [
                {
                    "type": "image",
                    "source": {
                        "media_type": "image/png",
                        "path": "gs://bucket/view.png",
                    },
                }
            ],
        }
    ]


def test_the_video_metadata_of_a_file_part_is_keyed_by_its_aqua_index() -> None:
    video_metadata = {"fps": 1}
    agent_call = _build_agent_call_with_result_media(
        '{"weather": "sunny"}',
        (
            BlobPart("application/pdf", "JVBE"),
            UriPart("video/mp4", "gs://bucket/walk.mp4", video_metadata),
        ),
    )

    step = agent_calls_to_atif([agent_call])["steps"][1]

    assert step["observation"]["results"][0]["extra"] == {
        "video_metadata": {"2": video_metadata},
        "aqua": {
            "content": [
                {"type": "text", "text": '{"weather": "sunny"}'},
                _DOCUMENT_PARTS[1],
                {
                    "type": "file",
                    "source": {
                        "media_type": "video/mp4",
                        "path": "gs://bucket/walk.mp4",
                    },
                },
            ]
        },
    }


def _build_node_execution(
    span_id: str,
    start: int,
    result: str | None = '{"city": "Paris"}',
    error_type: str | None = None,
) -> ToolExecution:
    """Builds a function node run of `parse_request`.

    Args:
        span_id: The span id; the call id is `call-<span id>`.
        start: The start time, in milliseconds after `_START`.
        result: The node output, or the exception text of a node that
            raised; None when unknown.
        error_type: The error of a node that raised; None for a node that
            returned.

    Returns:
        The function node run, which raised when `error_type` is set.
    """
    return ToolExecution(
        span=_build_span(span_id, start),
        name="parse_request",
        call_id=f"call-{span_id}",
        arguments={},
        result=result,
        error_type=error_type,
        raised=error_type is not None,
    )


def _build_workflow_run(
    span_id: str,
    start: int,
    node_runs: tuple[ToolExecution | AgentCall | WorkflowRun, ...],
    workflow_name: str = "trip_request",
    starts_invocation: bool = True,
    user_message: Message | None = _USER_TEXT,
) -> WorkflowRun:
    """Builds a workflow run in session `session-1`.

    Args:
        span_id: The span id.
        start: The start time, in milliseconds after `_START`.
        node_runs: The node runs, in start order.
        workflow_name: The workflow name.
        starts_invocation: Whether the run starts its invocation.
        user_message: The user's message of the invocation, or None.

    Returns:
        The workflow run, without a version.
    """
    return WorkflowRun(
        span=_build_span(span_id, start),
        workflow_name=workflow_name,
        session_id="session-1",
        agent_version=None,
        node_runs=node_runs,
        starts_invocation=starts_invocation,
        user_message=user_message,
    )


def _build_node_agent_call() -> AgentCall:
    """Builds the run of an LLM node: one model call that answers.

    Returns:
        The agent call `03` of `weather_agent` at 3 ms, without a user
        message.
    """
    return _build_agent_call(
        "03",
        3,
        (_build_model_call("04", 4, (_USER_TEXT,), _ANSWER),),
        user_message=None,
    )


def test_a_workflow_root_trajectory_is_named_after_the_workflow() -> None:
    document = agent_calls_to_atif(
        [_build_workflow_run("01", 1, (_build_node_execution("02", 2),))]
    )

    assert {key: document[key] for key in document if key != "steps"} == {
        "schema_version": "ATIF-v1.8",
        "session_id": "session-1",
        "trajectory_id": "session-1",
        "agent": {"name": "trip_request", "version": ""},
        "final_metrics": {"total_steps": 2},
        "extra": {"aqua": {"records_tool_errors": True}},
    }


def test_a_workflow_run_that_starts_its_invocation_adds_a_user_step() -> None:
    steps = agent_calls_to_atif(
        [_build_workflow_run("01", 1, (_build_node_execution("02", 2),))]
    )["steps"]

    assert steps[0] == {
        "step_id": 1,
        "source": "user",
        "timestamp": "2026-01-01T00:00:00.001000Z",
        "message": "Weather in Paris?",
    }


def test_a_user_message_that_no_model_saw_is_marked_missing() -> None:
    steps = agent_calls_to_atif(
        [
            _build_workflow_run(
                "01", 1, (_build_node_execution("02", 2),), user_message=None
            )
        ]
    )["steps"]

    assert steps[0] == {
        "step_id": 1,
        "source": "user",
        "timestamp": "2026-01-01T00:00:00.001000Z",
        "message": "",
        "extra": {"aqua": {"missing": ["message"]}},
    }


def test_a_resumed_workflow_run_adds_no_user_step() -> None:
    document = agent_calls_to_atif(
        [
            _build_workflow_run("01", 1, (_build_node_execution("02", 2),)),
            _build_workflow_run(
                "11",
                11,
                (_build_node_execution("12", 12),),
                starts_invocation=False,
                user_message=None,
            ),
        ]
    )

    assert [step["source"] for step in document["steps"]] == [
        "user",
        "agent",
        "agent",
    ]


def test_a_function_node_run_is_an_agent_step_with_a_tool_call() -> None:
    steps = agent_calls_to_atif(
        [_build_workflow_run("01", 1, (_build_node_execution("02", 2),))]
    )["steps"]

    assert steps[1] == {
        "step_id": 2,
        "source": "agent",
        "timestamp": "2026-01-01T00:00:00.002000Z",
        "message": "",
        "tool_calls": [
            {
                "tool_call_id": "call-02",
                "function_name": "parse_request",
                "arguments": {},
            }
        ],
        "observation": {
            "results": [
                {"source_call_id": "call-02", "content": '{"city": "Paris"}'}
            ]
        },
        "llm_call_count": 0,
        "extra": {"span_id": "02"},
    }


def test_a_function_node_run_without_a_known_output_is_marked_missing() -> None:
    steps = agent_calls_to_atif(
        [
            _build_workflow_run(
                "01", 1, (_build_node_execution("02", 2, result=None),)
            )
        ]
    )["steps"]

    assert steps[1]["observation"] == {
        "results": [
            {
                "source_call_id": "call-02",
                "extra": {"aqua": {"missing": ["content"]}},
            }
        ]
    }
    assert steps[1]["extra"] == {"span_id": "02"}


def test_a_function_node_run_that_raised_holds_its_error_on_its_result() -> (
    None
):
    steps = agent_calls_to_atif(
        [
            _build_workflow_run(
                "01",
                1,
                (
                    _build_node_execution(
                        "02", 2, "Traceback: boom", error_type="RuntimeError"
                    ),
                ),
            )
        ]
    )["steps"]

    assert steps[1]["observation"] == {
        "results": [
            {
                "source_call_id": "call-02",
                "content": "Traceback: boom",
                "extra": {"error": {"type": "RuntimeError"}},
            }
        ]
    }
    assert steps[1]["extra"] == {"span_id": "02"}


def test_an_llm_node_run_is_a_dispatch_step_to_its_trajectory() -> None:
    document = agent_calls_to_atif(
        [_build_workflow_run("01", 1, (_build_node_agent_call(),))]
    )

    assert document["steps"][1] == {
        "step_id": 2,
        "source": "agent",
        "timestamp": "2026-01-01T00:00:00.003000Z",
        "message": "",
        "observation": {
            "results": [
                {
                    "subagent_trajectory_ref": [
                        {"trajectory_id": "weather_agent:03"}
                    ]
                }
            ]
        },
        "llm_call_count": 0,
        "extra": {"span_id": "01"},
    }
    (trajectory,) = document["subagent_trajectories"]
    assert trajectory["trajectory_id"] == "weather_agent:03"
    assert [step["source"] for step in trajectory["steps"]] == ["agent"]


def test_a_nested_workflow_run_is_a_trajectory_of_its_own() -> None:
    nested = _build_workflow_run(
        "05",
        5,
        (_build_node_execution("06", 6), _build_node_agent_call()),
        workflow_name="booking",
        starts_invocation=False,
        user_message=None,
    )

    document = agent_calls_to_atif([_build_workflow_run("01", 1, (nested,))])

    assert document["steps"][1]["observation"] == {
        "results": [
            {"subagent_trajectory_ref": [{"trajectory_id": "booking:05"}]}
        ]
    }
    (booking,) = document["subagent_trajectories"]
    assert {
        key: booking[key]
        for key in booking
        if key not in ("steps", "subagent_trajectories")
    } == {
        "schema_version": "ATIF-v1.8",
        "session_id": "session-1",
        "trajectory_id": "booking:05",
        "agent": {"name": "booking", "version": ""},
        "final_metrics": {"total_steps": 2},
    }
    assert [step["extra"]["span_id"] for step in booking["steps"]] == [
        "06",
        "05",
    ]
    assert [
        trajectory["trajectory_id"]
        for trajectory in booking["subagent_trajectories"]
    ] == ["weather_agent:03"]


def test_a_resumed_result_follows_the_result_of_its_tool_execution() -> None:
    agent_call = _build_agent_call(
        "02",
        1,
        (
            _build_model_call("03", 2, (_USER_TEXT,), _TOOL_CALL),
            dataclasses.replace(
                _build_tool_execution("04", 3, '{"status": "pending"}'),
                resumed_result='{"status": "approved"}',
            ),
            _build_model_call("05", 4, (_TOOL_RESPONSE,), _ANSWER),
        ),
    )

    steps = agent_calls_to_atif([agent_call])["steps"]

    assert steps[1]["observation"] == {
        "results": [
            {"source_call_id": "call-04", "content": '{"status": "pending"}'},
            {"source_call_id": "call-04", "content": '{"status": "approved"}'},
        ]
    }
