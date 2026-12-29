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

"""Reads `execute_tool` and `invoke_node` spans into tool execution records."""

from __future__ import annotations

import json
from collections.abc import Mapping
from typing import Any

from adk_otel_aqua.agent_calls import AgentCall, ToolExecution
from adk_otel_aqua.rows import SpanEvent, SpanRow
from adk_otel_aqua.span_attributes import (
    ADK_EMPTY_CONTENT,
    EXCEPTION_MESSAGE_KEY,
    EXCEPTION_STACKTRACE_KEY,
    EXCEPTION_TYPE_KEY,
    extract_error_type,
    extract_exception_event,
    extract_json_attribute,
    extract_required_str_attribute,
    extract_str_attribute,
)
from adk_otel_aqua.telemetry import TrajectoryNotConvertible

_TOOL_NAME_KEY = "gen_ai.tool.name"
_CALL_ID_KEY = "gen_ai.tool.call.id"
_ARGUMENTS_KEY = "gen_ai.tool.call.arguments"
_RESULT_KEY = "gen_ai.tool.call.result"
_TOOL_TYPE_KEY = "gen_ai.tool.type"
_MCP_DESTINATION_KEY = "gcp.mcp.server.destination.id"
# ADK's own tool content attributes. ADK writes the empty object to both when
# its legacy content setting is off. With the setting on, it writes the empty
# object to both only for a call without arguments that returned an empty
# dict, which the model messages hold the same way.
_ADK_ARGUMENTS_KEY = "gcp.vertex.agent.tool_call_args"
_ADK_RESULT_KEY = "gcp.vertex.agent.tool_response"
# ADK emits an additional span with this tool name when two or more tools run
# in parallel.
_MERGED_TOOLS_NAME = "(merged tools)"
_TRANSFER_TOOL_TYPE = "TransferToAgentTool"
# Tool types after which ADK calls no model in the agent call: the result
# tools of a task agent and of an agent with an output schema, and a transfer
# to another agent.
_AGENT_CALL_ENDING_TOOL_TYPES = frozenset(
    {"FinishTaskTool", "SetModelResponseTool", _TRANSFER_TOOL_TYPE}
)
# ADK's `exit_loop` tool, a plain function tool, ends the agent call and the
# enclosing loop agent.
_EXIT_LOOP_NAME = "exit_loop"
_FUNCTION_TOOL_TYPE = "FunctionTool"
# Tool type for a single-turn agent, whose `invoke_agent` span is a sibling of
# the tool span rather than its child.
_SINGLE_TURN_AGENT_TOOL_TYPE = "_SingleTurnAgentTool"
# A long-running tool that returns None leaves its call pending: ADK sends the
# model no function response until the client sends one.
_LONG_RUNNING_TOOL_TYPE = "LongRunningFunctionTool"
# ADK writes this placeholder when a call has no function response event carrying
# an id (a tool that raised, or a long-running call that returned None).
_UNKNOWN_CALL_ID = "<not specified>"
# With its legacy content setting on, ADK writes this result for a call
# without a function response: the placeholder wrapped as `{"result": ...}`.
_NO_RESPONSE_RESULT = {"result": _UNKNOWN_CALL_ID}
# The call id of a tool execution for which ADK records none.
_SPAN_CALL_ID = "call-{span.span_id}"
# ADK names a function node run span `invoke_node <node name>` and does not
# record the node name in an attribute.
_NODE_SPAN_NAME_PREFIX = "invoke_node"


def is_merged_tools_span(span: SpanRow) -> bool:
    """Checks whether a tool span is ADK's synthetic parallel-calls span.

    Args:
        span: An `execute_tool` span.

    Returns:
        True for the merged tools span (individual calls still have their own
        spans).

    Raises:
        TrajectoryNotConvertible: The tool name is not a string.
    """
    return extract_str_attribute(span, _TOOL_NAME_KEY) == _MERGED_TOOLS_NAME


def ends_agent_call(span: SpanRow) -> bool:
    """Checks whether ADK calls no model after a tool in its agent call.

    These tools are a task agent's `finish_task` (`FinishTaskTool`), whose
    arguments hold the task result; `set_model_response`
    (`SetModelResponseTool`) of an agent with an `output_schema`, whose
    arguments hold the structured answer; `transfer_to_agent`
    (`TransferToAgentTool`), which hands the turn to another agent; and
    `exit_loop`, which ends the enclosing loop agent.

    Args:
        span: An `execute_tool` span, or the `invoke_agent` span of a task
            tool execution, which has no tool attributes.

    Returns:
        True for the tool types `FinishTaskTool`, `SetModelResponseTool` and
        `TransferToAgentTool`, and for the function tool `exit_loop`.

    Raises:
        TrajectoryNotConvertible: The tool type or the tool name is not a
            string.
    """
    tool_type = extract_str_attribute(span, _TOOL_TYPE_KEY)
    return tool_type in _AGENT_CALL_ENDING_TOOL_TYPES or (
        tool_type == _FUNCTION_TOOL_TYPE
        and extract_str_attribute(span, _TOOL_NAME_KEY) == _EXIT_LOOP_NAME
    )


def is_transfer_tool_span(span: SpanRow) -> bool:
    """Checks whether a tool span is a transfer to another agent.

    Args:
        span: An `execute_tool` span, or the `invoke_agent` span of a task
            tool execution, which has no tool attributes.

    Returns:
        True when the tool type of the span is `TransferToAgentTool`.

    Raises:
        TrajectoryNotConvertible: The tool type is not a string.
    """
    return extract_str_attribute(span, _TOOL_TYPE_KEY) == _TRANSFER_TOOL_TYPE


def is_single_turn_agent_tool_span(span: SpanRow) -> bool:
    """Checks whether a tool span is the run of a single-turn agent.

    Args:
        span: An `execute_tool` span.

    Returns:
        True when the tool type of the span is `_SingleTurnAgentTool`.

    Raises:
        TrajectoryNotConvertible: The tool type is not a string.
    """
    return (
        extract_str_attribute(span, _TOOL_TYPE_KEY)
        == _SINGLE_TURN_AGENT_TOOL_TYPE
    )


def is_long_running_tool_span(span: SpanRow) -> bool:
    """Checks whether a tool span is the run of a long-running tool.

    Args:
        span: An `execute_tool` span.

    Returns:
        True when the tool type of the span is `LongRunningFunctionTool`.

    Raises:
        TrajectoryNotConvertible: The tool type is not a string.
    """
    return (
        extract_str_attribute(span, _TOOL_TYPE_KEY) == _LONG_RUNNING_TOOL_TYPE
    )


def build_tool_execution(span: SpanRow) -> ToolExecution:
    """Builds the record of one function tool run from its span.

    The span records its content in the GenAI attributes, or in ADK's own
    attributes when either holds a value other than the empty object. A span
    with an `exception` event records a tool that raised: the model got no
    function response, so the result is the exception. A result attribute on
    that span is still validated, but its value is not used.

    Args:
        span: The `execute_tool` span.

    Returns:
        The tool execution. Its call id is `call-<span id>` when ADK recorded
        none. `arguments` is None when the span records no tool content.
        `result` is the `exception.stacktrace` of the first `exception` event
        of a tool that raised, or `<exception.type>: <exception.message>` when
        the event has no stack trace; otherwise the raw JSON response text,
        or None when the span records no result. For a
        `LongRunningFunctionTool` with the recorded call id `<not specified>`,
        `{"result": "<not specified>"}` is ADK's placeholder for a missing
        function response and counts as no result. `pending` is True when the
        tool type is `LongRunningFunctionTool`, the recorded call id is
        `<not specified>`, the span has no `exception` event and it records
        no result.

    Raises:
        TrajectoryNotConvertible: The span lacks a tool name or call id; it
            holds a GenAI result without arguments, or only one of ADK's
            tool content attributes; it holds both GenAI and ADK tool
            content; its arguments are not a JSON object; its result is not a
            valid JSON string (for example, truncated at the attribute size
            limit); its error is malformed (see `extract_error_type`); the
            first `exception` event dropped attributes, or has neither a
            string stack trace nor a string type and message; or it has an
            MCP destination attribute.
    """
    if _MCP_DESTINATION_KEY in span.attributes:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {_MCP_DESTINATION_KEY!r} is not"
            f" supported; the converter does not map MCP tools"
        )
    name = extract_required_str_attribute(span, _TOOL_NAME_KEY)
    recorded_call_id = extract_required_str_attribute(span, _CALL_ID_KEY)
    call_id = recorded_call_id
    if call_id == _UNKNOWN_CALL_ID:
        call_id = _SPAN_CALL_ID.format(span=span)
    error_type = extract_error_type(span)
    exception = extract_exception_event(span)
    arguments, result = _extract_tool_content(span)
    is_long_running_without_response = (
        is_long_running_tool_span(span) and recorded_call_id == _UNKNOWN_CALL_ID
    )
    if (
        is_long_running_without_response
        and result is not None
        and json.loads(result) == _NO_RESPONSE_RESULT
    ):
        result = None
    pending = (
        is_long_running_without_response
        and exception is None
        and result is None
    )
    if exception is not None:
        result = _format_exception_result(span, exception)
    return ToolExecution(
        span=span,
        name=name,
        call_id=call_id,
        arguments=arguments,
        result=result,
        error_type=error_type,
        raised=exception is not None,
        pending=pending,
    )


def build_node_execution(span: SpanRow) -> ToolExecution:
    """Builds the record of one function node run of a workflow from its span.

    A function node run uses the shape of a tool execution, but its span
    records neither its input nor its output. A span with an `exception`
    event records a node that raised.

    Args:
        span: The `invoke_node` span.

    Returns:
        The tool execution: named after the node, with the call id
        `call-<span id>` and the empty object as arguments. `result` is the
        exception text of a node that raised, as for `build_tool_execution`;
        otherwise None, and the reader fills it from the input of the next
        node.

    Raises:
        TrajectoryNotConvertible: The span name is not `invoke_node <node
            name>`; its error is malformed (see `extract_error_type`); the
            span records an error type without an `exception` event; or the
            first `exception` event dropped attributes, or has neither a
            string stack trace nor a string type and message.
    """
    prefix, _, name = span.name.partition(" ")
    if prefix != _NODE_SPAN_NAME_PREFIX or not name:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the span name {span.name!r} does not have"
            f" the form '{_NODE_SPAN_NAME_PREFIX} <node name>', so the node"
            f" name is unknown"
        )
    error_type = extract_error_type(span)
    exception = extract_exception_event(span)
    # The exception event is the only record of a node error's text, and
    # without it the result would be the output that the next node read.
    if error_type is not None and exception is None:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the function node records the error"
            f" {error_type!r} but no 'exception' event, so its"
            f" error result is unknown"
        )
    return ToolExecution(
        span=span,
        name=name,
        call_id=_SPAN_CALL_ID.format(span=span),
        arguments={},
        result=None
        if exception is None
        else _format_exception_result(span, exception),
        error_type=error_type,
        raised=exception is not None,
    )


def build_task_tool_execution(agent_call: AgentCall) -> ToolExecution:
    """Builds the record of a task tool call from the run of its task agent.

    ADK writes no `execute_tool` span for a task tool call, because the run of
    the task agent executes it. The `invoke_agent` span of that run stands in
    for the tool span.

    Args:
        agent_call: The agent call of the task agent.

    Returns:
        The tool execution: named after the task agent, with the call id
        `call-<invoke_agent span id>`, no arguments and no result (the
        reader fills them from the model messages), and the agent call.
    """
    return ToolExecution(
        span=agent_call.span,
        name=agent_call.agent_name,
        call_id=_SPAN_CALL_ID.format(span=agent_call.span),
        arguments=None,
        result=None,
        error_type=None,
        raised=False,
        agent_call=agent_call,
    )


def is_task_tool_execution(tool: ToolExecution) -> bool:
    """Checks whether a tool execution is a task tool call.

    Args:
        tool: A tool execution.

    Returns:
        True when `tool.span` is the `invoke_agent` span of `tool.agent_call`
        (as built by `build_task_tool_execution`).
    """
    return tool.agent_call is not None and tool.span == tool.agent_call.span


def _format_exception_result(span: SpanRow, exception: SpanEvent) -> str:
    """Formats the exception of a run that raised as the result of the run.

    Args:
        span: The span of the run, for error messages.
        exception: The first `exception` event of the span.

    Returns:
        The `exception.stacktrace` of the event; `<exception.type>:
        <exception.message>` when the event has no stack trace.

    Raises:
        TrajectoryNotConvertible: The event dropped attributes, or has neither
            a string stack trace nor a string type and message.
    """
    # A dropped attribute can be the stack trace, which is the result.
    if exception.dropped_attributes_count > 0:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the exception event dropped"
            f" attributes, so the error of the run is lost"
        )
    stacktrace = exception.attributes.get(EXCEPTION_STACKTRACE_KEY)
    exception_type = exception.attributes.get(EXCEPTION_TYPE_KEY)
    message = exception.attributes.get(EXCEPTION_MESSAGE_KEY)
    if isinstance(stacktrace, str):
        return stacktrace
    if isinstance(exception_type, str) and isinstance(message, str):
        return f"{exception_type}: {message}"
    raise TrajectoryNotConvertible(
        f"span {span.span_id!r}: the exception event has no string"
        f" {EXCEPTION_STACKTRACE_KEY!r}, and no string"
        f" {EXCEPTION_TYPE_KEY!r} and {EXCEPTION_MESSAGE_KEY!r}"
    )


def _extract_tool_content(
    span: SpanRow,
) -> tuple[Mapping[str, Any] | None, str | None]:
    """Extracts the arguments and the result that a tool span records.

    Args:
        span: The `execute_tool` span.

    Returns:
        The arguments and the raw JSON result text. Both are None when the span
        records no tool content; the result is None when the span records
        arguments without a result.

    Raises:
        TrajectoryNotConvertible: The span holds a GenAI result without
            arguments, or only one of ADK's tool content attributes; it holds
            both GenAI and ADK tool content; its arguments are not a JSON
            object; or its result is not a valid JSON string.
    """
    if any(
        span.attributes.get(key, ADK_EMPTY_CONTENT) != ADK_EMPTY_CONTENT
        for key in (_ADK_ARGUMENTS_KEY, _ADK_RESULT_KEY)
    ):
        for key in (_ARGUMENTS_KEY, _RESULT_KEY):
            if key in span.attributes:
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: the span holds its tool content"
                    f" in {key!r} and in ADK's attributes; the converter does"
                    f" not support content in both places"
                )
        for key in (_ADK_ARGUMENTS_KEY, _ADK_RESULT_KEY):
            if key not in span.attributes:
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: the span has one of ADK's tool"
                    f" content attributes but not {key!r}"
                )
        arguments_key, result_key = _ADK_ARGUMENTS_KEY, _ADK_RESULT_KEY
    else:
        if _ARGUMENTS_KEY not in span.attributes:
            # ADK writes the arguments and the result under one setting, so a
            # result without arguments is a malformed span.
            if _RESULT_KEY in span.attributes:
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: the span has the attribute"
                    f" {_RESULT_KEY!r} but not {_ARGUMENTS_KEY!r}"
                )
            return None, None
        arguments_key, result_key = _ARGUMENTS_KEY, _RESULT_KEY
    # Validate that the JSON text is complete before storing the raw string.
    extract_json_attribute(span, result_key)
    arguments = extract_json_attribute(span, arguments_key)
    if not isinstance(arguments, Mapping):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {arguments_key!r} is not a"
            f" JSON object"
        )
    return arguments, extract_str_attribute(span, result_key)
