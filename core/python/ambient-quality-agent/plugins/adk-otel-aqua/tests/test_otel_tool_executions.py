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

"""Tests for reading a tool span into a tool execution record."""

from __future__ import annotations

import dataclasses
import re
from typing import Any

import pytest
from adk_otel_aqua import SpanRow, TrajectoryNotConvertible
from adk_otel_aqua.agent_calls import AgentCall, ToolExecution
from adk_otel_aqua.tool_executions import (
    build_node_execution,
    build_task_tool_execution,
    build_tool_execution,
    ends_agent_call,
    is_long_running_tool_span,
    is_merged_tools_span,
    is_single_turn_agent_tool_span,
    is_task_tool_execution,
    is_transfer_tool_span,
)

_RESULT = '{"city": "Paris", "weather": "sunny"}'
# A span with ADK's tool content and without the GenAI tool content.
_ADK_CONTENT = {
    "gen_ai.tool.call.arguments": None,
    "gen_ai.tool.call.result": None,
    "gcp.vertex.agent.tool_call_args": '{"city": "Paris"}',
    "gcp.vertex.agent.tool_response": _RESULT,
}


def _build_tool_span(
    overrides: dict[str, Any] | None = None,
    events: list[dict[str, Any]] | None = None,
    status_code: int = 0,
) -> SpanRow:
    """Builds an `execute_tool` span that holds its arguments and result.

    Args:
        overrides: Attribute values that replace the defaults; None as a
            value removes the attribute.
        events: The span events.
        status_code: The OpenTelemetry status code; 2 is ERROR.

    Returns:
        The span, with id `0000000000000004`.
    """
    attributes: dict[str, Any] = {
        "gen_ai.operation.name": "execute_tool",
        "gen_ai.tool.name": "get_weather",
        "gen_ai.tool.call.id": "adk-e443df78",
        "gen_ai.tool.call.arguments": '{"city": "Paris"}',
        "gen_ai.tool.call.result": _RESULT,
    }
    attributes |= overrides or {}
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "0000000000000004",
            "name": "execute_tool get_weather",
            "start_time_unix_nano": 10,
            "end_time_unix_nano": 20,
            "attributes": {
                k: v for k, v in attributes.items() if v is not None
            },
            "events": events or [],
            "status": {"code": status_code},
        }
    )


def _build_exception_event(
    message: str, stacktrace: str | None = None
) -> dict[str, Any]:
    """Builds the `exception` span event of a `RuntimeError`.

    Args:
        message: The exception message.
        stacktrace: The stack trace; None records none.

    Returns:
        The event.
    """
    attributes = {
        "exception.type": "RuntimeError",
        "exception.message": message,
    }
    if stacktrace is not None:
        attributes["exception.stacktrace"] = stacktrace
    return {"name": "exception", "time_unix_nano": 15, "attributes": attributes}


def test_a_tool_span_builds_a_tool_execution_with_the_result_as_json_text() -> (
    None
):
    span = _build_tool_span()

    execution = build_tool_execution(span)

    assert execution == ToolExecution(
        span=span,
        name="get_weather",
        call_id="adk-e443df78",
        arguments={"city": "Paris"},
        result=_RESULT,
        error_type=None,
        raised=False,
    )


def test_a_tool_span_without_a_result_builds_a_tool_execution_without_one() -> (
    None
):
    span = _build_tool_span({"gen_ai.tool.call.result": None})

    assert build_tool_execution(span).result is None


def test_a_tool_span_without_arguments_and_result_holds_no_content() -> None:
    span = _build_tool_span(
        {
            "gen_ai.tool.call.arguments": None,
            "gen_ai.tool.call.result": None,
        }
    )

    assert build_tool_execution(span) == ToolExecution(
        span=span,
        name="get_weather",
        call_id="adk-e443df78",
        arguments=None,
        result=None,
        error_type=None,
        raised=False,
    )


def test_a_tool_span_with_a_result_but_no_arguments_fails_the_conversion() -> (
    None
):
    span = _build_tool_span({"gen_ai.tool.call.arguments": None})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000004'.*'gen_ai\.tool\.call\.result'.*"
        r"'gen_ai\.tool\.call\.arguments'",
    ):
        build_tool_execution(span)


@pytest.mark.parametrize("key", ["gen_ai.tool.name", "gen_ai.tool.call.id"])
def test_a_tool_span_without_a_required_attribute_fails_the_conversion(
    key: str,
) -> None:
    span = _build_tool_span({key: None})

    with pytest.raises(
        TrajectoryNotConvertible, match=rf"'0000000000000004'.*'{key}'"
    ):
        build_tool_execution(span)


def test_tool_arguments_that_are_not_a_json_object_fail_the_conversion() -> (
    None
):
    span = _build_tool_span({"gen_ai.tool.call.arguments": '["Paris"]'})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000004'.*'gen_ai\.tool\.call\.arguments'",
    ):
        build_tool_execution(span)


@pytest.mark.parametrize(
    "result", ['{"city": "Par', "<not serializable>"], ids=["cut", "adk-marker"]
)
def test_a_tool_result_that_is_not_valid_json_fails_the_conversion(
    result: str,
) -> None:
    span = _build_tool_span({"gen_ai.tool.call.result": result})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000004'.*'gen_ai\.tool\.call\.result'",
    ):
        build_tool_execution(span)


def test_a_tool_span_with_adks_tool_content_builds_a_tool_execution() -> None:
    span = _build_tool_span(_ADK_CONTENT)

    assert build_tool_execution(span) == ToolExecution(
        span=span,
        name="get_weather",
        call_id="adk-e443df78",
        arguments={"city": "Paris"},
        result=_RESULT,
        error_type=None,
        raised=False,
    )


@pytest.mark.parametrize(
    ("arguments", "result", "expected"),
    [
        ("{}", _RESULT, ({}, _RESULT)),
        ('{"city": "Paris"}', "{}", ({"city": "Paris"}, "{}")),
    ],
    ids=["no-arguments", "empty-result"],
)
def test_adks_tool_content_with_one_empty_object_is_the_span_content(
    arguments: str, result: str, expected: tuple[Any, str]
) -> None:
    span = _build_tool_span(
        _ADK_CONTENT
        | {
            "gcp.vertex.agent.tool_call_args": arguments,
            "gcp.vertex.agent.tool_response": result,
        }
    )

    execution = build_tool_execution(span)

    assert (execution.arguments, execution.result) == expected


@pytest.mark.parametrize(
    "missing",
    ["gcp.vertex.agent.tool_response", "gcp.vertex.agent.tool_call_args"],
    ids=["arguments-only", "response-only"],
)
def test_only_one_of_adks_tool_content_attributes_fails_the_conversion(
    missing: str,
) -> None:
    span = _build_tool_span(_ADK_CONTENT | {missing: None})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000004'.*but not '{re.escape(missing)}'",
    ):
        build_tool_execution(span)


@pytest.mark.parametrize(
    "genai_key", ["gen_ai.tool.call.arguments", "gen_ai.tool.call.result"]
)
def test_genai_and_adk_tool_content_on_one_span_fail_the_conversion(
    genai_key: str,
) -> None:
    span = _build_tool_span(_ADK_CONTENT | {genai_key: "{}"})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000004'.*'{re.escape(genai_key)}'.*content in"
        r" both places",
    ):
        build_tool_execution(span)


@pytest.mark.parametrize(
    ("key", "value"),
    [
        ("gcp.vertex.agent.tool_response", '{"city": "Par'),
        ("gcp.vertex.agent.tool_call_args", '{"city": "Par'),
        ("gcp.vertex.agent.tool_call_args", '["Paris"]'),
    ],
    ids=["cut-response", "cut-arguments", "arguments-not-an-object"],
)
def test_malformed_adk_tool_content_fails_the_conversion(
    key: str, value: str
) -> None:
    span = _build_tool_span(_ADK_CONTENT | {key: value})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000004'.*'{re.escape(key)}'",
    ):
        build_tool_execution(span)


def test_adks_own_content_attributes_holding_the_empty_object_are_ignored() -> (
    None
):
    with_content = _build_tool_span(
        {
            "gcp.vertex.agent.tool_call_args": "{}",
            "gcp.vertex.agent.tool_response": "{}",
        }
    )
    without_content = _build_tool_span(
        {
            "gen_ai.tool.call.arguments": None,
            "gen_ai.tool.call.result": None,
            "gcp.vertex.agent.tool_call_args": "{}",
            "gcp.vertex.agent.tool_response": "{}",
        }
    )

    execution = build_tool_execution(with_content)

    assert (execution.arguments, execution.result) == (
        {"city": "Paris"},
        _RESULT,
    )
    assert build_tool_execution(without_content).arguments is None


def test_an_mcp_tool_span_fails_the_conversion() -> None:
    span = _build_tool_span({"gcp.mcp.server.destination.id": "mcp-1"})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000004'.*'gcp\.mcp\.server\.destination\.id'",
    ):
        build_tool_execution(span)


def test_the_span_of_merged_parallel_tool_calls_is_the_merged_tools_span() -> (
    None
):
    span = _build_tool_span({"gen_ai.tool.name": "(merged tools)"})

    assert is_merged_tools_span(span) is True


def test_the_span_of_a_named_tool_is_not_the_merged_tools_span() -> None:
    assert is_merged_tools_span(_build_tool_span()) is False


@pytest.mark.parametrize(
    ("attributes", "expected"),
    [
        ({"gen_ai.tool.type": "FinishTaskTool"}, True),
        ({"gen_ai.tool.type": "SetModelResponseTool"}, True),
        ({"gen_ai.tool.type": "TransferToAgentTool"}, True),
        (
            {
                "gen_ai.tool.type": "FunctionTool",
                "gen_ai.tool.name": "exit_loop",
            },
            True,
        ),
        ({"gen_ai.tool.type": "FunctionTool"}, False),
        (
            {"gen_ai.tool.type": "AgentTool", "gen_ai.tool.name": "exit_loop"},
            False,
        ),
        ({"gen_ai.tool.type": None}, False),
    ],
    ids=[
        "finish-task",
        "set-model-response",
        "transfer",
        "exit-loop",
        "function-tool",
        "agent-tool-named-exit-loop",
        "no-type",
    ],
)
def test_a_tool_span_ends_its_agent_call_by_its_type_and_name(
    attributes: dict[str, str | None], expected: bool
) -> None:
    span = _build_tool_span(attributes)

    assert ends_agent_call(span) is expected


@pytest.mark.parametrize(
    ("tool_type", "expected"),
    [("TransferToAgentTool", True), ("FunctionTool", False), (None, False)],
    ids=["transfer", "function-tool", "no-type"],
)
def test_a_tool_span_is_a_transfer_by_its_tool_type(
    tool_type: str | None, expected: bool
) -> None:
    span = _build_tool_span({"gen_ai.tool.type": tool_type})

    assert is_transfer_tool_span(span) is expected


def test_a_tool_span_with_an_unknown_call_id_takes_an_id_from_its_span_id() -> (
    None
):
    span = _build_tool_span({"gen_ai.tool.call.id": "<not specified>"})

    assert build_tool_execution(span).call_id == "call-0000000000000004"


_PENDING_CALL = {
    "gen_ai.tool.type": "LongRunningFunctionTool",
    "gen_ai.tool.call.id": "<not specified>",
    "gen_ai.tool.call.result": None,
}


def test_a_long_running_call_without_a_result_or_an_id_is_pending() -> None:
    execution = build_tool_execution(_build_tool_span(_PENDING_CALL))

    assert (execution.pending, execution.call_id, execution.result) == (
        True,
        "call-0000000000000004",
        None,
    )


@pytest.mark.parametrize(
    ("overrides", "events"),
    [
        ({"gen_ai.tool.call.result": _RESULT}, None),
        ({}, [_build_exception_event("timed out")]),
        ({"gen_ai.tool.call.id": "adk-e443df78"}, None),
        ({"gen_ai.tool.type": "FunctionTool"}, None),
    ],
    ids=[
        "with-a-result",
        "with-an-exception",
        "with-an-adk-id",
        "function-tool",
    ],
)
def test_a_tool_call_that_differs_from_a_pending_long_running_call_is_not_pending(
    overrides: dict[str, Any], events: list[dict[str, Any]] | None
) -> None:
    span = _build_tool_span(_PENDING_CALL | overrides, events=events)

    assert build_tool_execution(span).pending is False


def test_a_long_running_call_with_adks_placeholder_result_is_pending() -> None:
    span = _build_tool_span(
        _PENDING_CALL
        | _ADK_CONTENT
        | {"gcp.vertex.agent.tool_response": '{"result": "<not specified>"}'}
    )

    execution = build_tool_execution(span)

    assert (execution.pending, execution.arguments, execution.result) == (
        True,
        {"city": "Paris"},
        None,
    )


@pytest.mark.parametrize(
    ("overrides", "result"),
    [
        ({"gen_ai.tool.type": "FunctionTool"}, '{"result": "<not specified>"}'),
        (
            {"gen_ai.tool.call.id": "adk-e443df78"},
            '{"result": "<not specified>"}',
        ),
        ({}, '{"result": "<not specified>", "job": 1}'),
    ],
    ids=["function-tool", "with-an-adk-id", "other-result"],
)
def test_a_placeholder_like_result_of_another_call_stays_its_result(
    overrides: dict[str, Any], result: str
) -> None:
    span = _build_tool_span(
        _PENDING_CALL
        | _ADK_CONTENT
        | {"gcp.vertex.agent.tool_response": result}
        | overrides
    )

    execution = build_tool_execution(span)

    assert (execution.pending, execution.result) == (False, result)


def test_a_tool_error_with_an_error_result_keeps_its_result() -> None:
    span = _build_tool_span(
        {
            "error.type": "TOOL_ERROR",
            "gen_ai.tool.call.result": '{"error": "No data."}',
        },
        status_code=2,
    )

    execution = build_tool_execution(span)

    assert (execution.error_type, execution.raised, execution.result) == (
        "TOOL_ERROR",
        False,
        '{"error": "No data."}',
    )


def test_a_tool_that_raised_has_the_stack_trace_of_its_first_exception() -> (
    None
):
    span = _build_tool_span(
        {
            "error.type": "RuntimeError",
            "gen_ai.tool.call.result": '{"result": "<not specified>"}',
        },
        events=[
            _build_exception_event("timed out", "Traceback: first"),
            _build_exception_event("timed out", "Traceback: second"),
        ],
        status_code=2,
    )

    execution = build_tool_execution(span)

    assert (execution.error_type, execution.raised, execution.result) == (
        "RuntimeError",
        True,
        "Traceback: first",
    )


def test_a_tool_that_raised_without_a_stack_trace_has_its_type_and_message() -> (
    None
):
    span = _build_tool_span(
        {"gen_ai.tool.call.result": None},
        events=[_build_exception_event("timed out")],
        status_code=2,
    )

    execution = build_tool_execution(span)

    assert (execution.error_type, execution.result) == (
        "RuntimeError",
        "RuntimeError: timed out",
    )


def test_a_tool_that_raised_with_dropped_event_attributes_fails() -> None:
    event = _build_exception_event("timed out", "Traceback: first")
    event["dropped_attributes_count"] = 1
    span = _build_tool_span(
        {"error.type": "RuntimeError"}, events=[event], status_code=2
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000004': the exception event dropped attributes",
    ):
        build_tool_execution(span)


@pytest.mark.parametrize(
    "attributes",
    [
        {"exception.type": "RuntimeError"},
        {"exception.message": "timed out", "error.type": "RuntimeError"},
        {"exception.type": "RuntimeError", "exception.message": 5},
    ],
    ids=["no-message", "no-type", "message-not-a-string"],
)
def test_a_tool_that_raised_without_a_text_for_its_result_fails(
    attributes: dict[str, Any],
) -> None:
    event_attributes = {
        key: value
        for key, value in attributes.items()
        if key.startswith("exception.")
    }
    span = _build_tool_span(
        {"error.type": attributes.get("error.type")},
        events=[
            {
                "name": "exception",
                "time_unix_nano": 15,
                "attributes": event_attributes,
            }
        ],
        status_code=2,
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000004': the exception event has no string"
        r" 'exception\.stacktrace'",
    ):
        build_tool_execution(span)


@pytest.mark.parametrize(
    ("tool_type", "expected"),
    [
        ("LongRunningFunctionTool", True),
        ("FunctionTool", False),
        (None, False),
    ],
    ids=["long-running", "function", "no-type"],
)
def test_a_tool_span_is_long_running_by_its_tool_type(
    tool_type: str | None, expected: bool
) -> None:
    span = _build_tool_span({"gen_ai.tool.type": tool_type})

    assert is_long_running_tool_span(span) is expected


def _build_node_span(
    name: str = "invoke_node parse_request",
    events: list[dict[str, Any]] | None = None,
    status_code: int = 0,
) -> SpanRow:
    """Builds the `invoke_node` span of a function node run.

    Args:
        name: The span name.
        events: The span events.
        status_code: The OpenTelemetry status code; 2 is ERROR.

    Returns:
        The span, with id `0000000000000003`.
    """
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "0000000000000003",
            "name": name,
            "start_time_unix_nano": 10,
            "end_time_unix_nano": 20,
            "attributes": {
                "gen_ai.operation.name": "invoke_node",
                "gen_ai.conversation.id": "session-1",
            },
            "events": events or [],
            "status": {"code": status_code},
        }
    )


def test_a_node_span_builds_a_tool_execution_named_after_the_node() -> None:
    span = _build_node_span()

    assert build_node_execution(span) == ToolExecution(
        span=span,
        name="parse_request",
        call_id="call-0000000000000003",
        arguments={},
        result=None,
        error_type=None,
        raised=False,
    )


def test_a_node_that_raised_has_the_stack_trace_and_type_of_its_exception() -> (
    None
):
    span = _build_node_span(
        events=[_build_exception_event("timed out", "Traceback: node")],
        status_code=2,
    )

    execution = build_node_execution(span)

    assert (execution.error_type, execution.raised, execution.result) == (
        "RuntimeError",
        True,
        "Traceback: node",
    )


def test_a_node_that_raised_without_a_stack_trace_has_its_type_and_message() -> (
    None
):
    span = _build_node_span(
        events=[_build_exception_event("timed out")], status_code=2
    )

    assert build_node_execution(span).result == "RuntimeError: timed out"


@pytest.mark.parametrize(
    "name",
    ["invoke_node", "invoke_node ", "execute_node parse_request"],
    ids=["no-name", "empty-name", "other-prefix"],
)
def test_a_node_span_without_a_node_name_fails_the_conversion(
    name: str,
) -> None:
    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003': the span name .* so the node name is"
        r" unknown",
    ):
        build_node_execution(_build_node_span(name))


def test_a_node_that_raised_with_dropped_event_attributes_fails() -> None:
    event = _build_exception_event("timed out", "Traceback: node")
    event["dropped_attributes_count"] = 1

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003': the 'exception' event dropped attributes",
    ):
        build_node_execution(_build_node_span(events=[event], status_code=2))


@pytest.mark.parametrize(
    ("tool_type", "expected"),
    [("_SingleTurnAgentTool", True), ("AgentTool", False), (None, False)],
    ids=["single-turn-agent-tool", "agent-tool", "no-type"],
)
def test_a_tool_span_runs_a_single_turn_agent_by_its_tool_type(
    tool_type: str | None, expected: bool
) -> None:
    span = _build_tool_span({"gen_ai.tool.type": tool_type})

    assert is_single_turn_agent_tool_span(span) is expected


def test_a_task_tool_execution_stands_on_the_span_of_its_agent_call() -> None:
    agent_span = SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "0000000000000005",
            "name": "invoke_agent check_in",
            "start_time_unix_nano": 10,
            "end_time_unix_nano": 20,
        }
    )
    agent_call = AgentCall(
        span=agent_span,
        agent_name="check_in",
        session_id="session-1",
        agent_version=None,
        children=(),
    )

    task_tool = build_task_tool_execution(agent_call)

    assert task_tool == ToolExecution(
        span=agent_span,
        name="check_in",
        call_id="call-0000000000000005",
        arguments=None,
        result=None,
        error_type=None,
        raised=False,
        agent_call=agent_call,
    )
    assert is_task_tool_execution(task_tool) is True
    assert is_task_tool_execution(build_tool_execution(_build_tool_span())) is (
        False
    )


@pytest.mark.parametrize("status_code", [2, 0], ids=["status-error", "unset"])
def test_a_node_with_an_error_type_but_no_exception_event_fails(
    status_code: int,
) -> None:
    span = _build_node_span(status_code=status_code)
    span = dataclasses.replace(
        span, attributes={**span.attributes, "error.type": "TimeoutError"}
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003': the function node records the error"
        r" 'TimeoutError' but no 'exception' event, so its error result is"
        r" unknown",
    ):
        build_node_execution(span)
