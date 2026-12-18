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

"""Records of agent calls, model calls, tool executions, and messages.

A call record represents one span: `AgentCall` for `invoke_agent`, `ModelCall`
for `generate_content`, `ToolExecution` for `execute_tool` and for the
`invoke_node` span of a function node, and `WorkflowRun` for the
`invoke_workflow` span of an ADK `Workflow`. A `ModelCall`
also takes the thinking budget from ADK's `call_llm` span that encloses the
`generate_content` span, and each output, cache and reasoning count that the
`call_llm` span records. `Message` and its parts hold the input and
output messages of a model call: text, reasoning, images, function calls and
function responses, and the calls and results of built-in tools that the
model's server ran. The records form a tree with one trajectory per nested
agent call and per nested workflow run:

- a `ToolExecution` holds the `AgentCall` that it started: the agent call of
  an agent tool, of a single-turn agent tool or of a task tool, or the target
  of a transfer. It also holds the runs of the same call that ADK started in
  later invocations, after the user confirmed the call or granted a
  credential;
- a workflow agent call (sequential, parallel or loop) holds the agent calls
  of its sub-agents;
- a `WorkflowRun` holds the runs of its nodes: a `ToolExecution` per function
  node run, an `AgentCall` per LLM node run, and a `WorkflowRun` per nested
  workflow run.

A session root is either the `AgentCall` records of its root agent or the
`WorkflowRun` records of its root `Workflow` (one per trace).

`SpanError` holds the error that an agent call or a model call span records.
Field names match the telemetry names, and each call record keeps its source
span. These internal records are the only data that passes from
`telemetry_to_agent_calls` to `agent_calls_to_atif`.
"""

from __future__ import annotations

import dataclasses
import enum
from collections.abc import Mapping
from typing import Any, TypeAlias

from adk_otel_aqua.rows import SpanRow


class Role(enum.Enum):
    """Message author.

    - USER: user text or a function response sent to the model.
    - MODEL: model output.
    """

    USER = "user"
    MODEL = "model"


@dataclasses.dataclass(frozen=True)
class TextPart:
    """A text part of a message.

    Attributes:
        text: The text.
    """

    text: str


@dataclasses.dataclass(frozen=True)
class ReasoningPart:
    """Model reasoning text that precedes the answer.

    Attributes:
        text: The reasoning text.
    """

    text: str


@dataclasses.dataclass(frozen=True)
class BlobPart:
    """Media inside a message, such as an image.

    Attributes:
        mime_type: The media type, such as `image/png`.
        data: The media bytes as base64 text, re-encoded as standard padded
            base64 for messages in the Gemini SDK format.
        video_metadata: The video settings of the part, such as
            `{"start_offset": "2s", "end_offset": "12s", "fps": 2}`; None when
            the message sets none.
    """

    mime_type: str
    data: str
    video_metadata: Mapping[str, Any] | None = None


@dataclasses.dataclass(frozen=True)
class UriPart:
    """Media that a message references by URI, such as `gs://bucket/a.jpg`.

    Attributes:
        mime_type: The media type, such as `image/jpeg`.
        uri: The URI of the media.
        video_metadata: The video settings of the part, as in `BlobPart`;
            None when the message sets none.
    """

    mime_type: str
    uri: str
    video_metadata: Mapping[str, Any] | None = None


MediaPart: TypeAlias = BlobPart | UriPart


@dataclasses.dataclass(frozen=True)
class ToolCallPart:
    """A function call that the model made.

    Attributes:
        name: The function name.
        arguments: The function arguments.
        call_id: The call id in the message; None when the message has none.
    """

    name: str
    arguments: Mapping[str, Any]
    call_id: str | None


@dataclasses.dataclass(frozen=True)
class ToolResponsePart:
    """A function response sent to the model.

    Attributes:
        call_id: The id of the call that the response answers; None when the
            message has none.
        response: The function response, as decoded JSON.
        media: The media that the function returned next to its response,
            such as an image that a tool rendered, in order.
    """

    call_id: str | None
    response: Any
    media: tuple[MediaPart, ...] = ()


@dataclasses.dataclass(frozen=True)
class ServerToolCallPart:
    """A built-in tool call that the model's server ran during a model call.

    Examples are a Google Search and a code execution. In a message, each
    `ServerToolCallPart` is directly followed by the `ServerToolResponsePart`
    with the same `name` and `call_id`, and each `ServerToolResponsePart`
    directly follows such a call part; the message parsers enforce it.

    Attributes:
        name: The tool name.
        arguments: The tool arguments.
        call_id: The call id in the message; None when the message has none.
    """

    name: str
    arguments: Mapping[str, Any]
    call_id: str | None


@dataclasses.dataclass(frozen=True)
class ServerToolResponsePart:
    """The result of a `ServerToolCallPart`.

    Attributes:
        name: The name of the tool that ran.
        call_id: The id of the call that the response answers; None when the
            message has none.
        response: The tool result, as decoded JSON.
    """

    name: str
    call_id: str | None
    response: Any


Part: TypeAlias = (
    TextPart
    | ReasoningPart
    | BlobPart
    | UriPart
    | ToolCallPart
    | ToolResponsePart
    | ServerToolCallPart
    | ServerToolResponsePart
)
# Parts that originate from the user; a message with any of them produces a user step.
UserContentPart: TypeAlias = TextPart | MediaPart


@dataclasses.dataclass(frozen=True)
class Message:
    """One input or output message of a model call.

    Attributes:
        role: The author of the message.
        parts: The parts of the message, in order.
    """

    role: Role
    parts: tuple[Part, ...]


# The `ToolDefinition.tool_type` of a function.
FUNCTION_TOOL_TYPE = "function"
# The name of Gemini's code execution in server tool parts: the GenAI parts
# and the OpenTelemetry `type` of the server tool parts both use it.
CODE_EXECUTION_TOOL_NAME = "code_execution"


@dataclasses.dataclass(frozen=True)
class ToolDefinition:
    """A tool that a model call offered to the model.

    Attributes:
        name: The tool name.
        tool_type: `FUNCTION_TOOL_TYPE` for a function, otherwise the type of
            the built-in tool, such as `google_search`.
        description: The function description; None for a built-in tool and
            when not recorded.
        parameters: The JSON schema of the function parameters; None for a
            built-in tool and when not recorded.
    """

    name: str
    tool_type: str
    description: str | None
    parameters: Mapping[str, Any] | None


@dataclasses.dataclass(frozen=True)
class SpanError:
    """The error that a span records.

    Attributes:
        error_type: The `error.type` attribute of the span; otherwise the
            `exception.type` of its first `exception` event.
        message: The status message of the span; None when it is empty.
    """

    error_type: str
    message: str | None


@dataclasses.dataclass(frozen=True)
class ModelCall:
    """One `generate_content` span: a model request and its reply.

    When ADK's legacy response content on the enclosing `call_llm` span
    records token usage, the counts by modality come from that usage, and the
    input count comes from its prompt count (or from the `generate_content`
    span when the usage has none). Otherwise, both come from the
    `generate_content` span. The output, cache and reasoning counts come from
    the `call_llm` span for each count that it records, and from the
    `generate_content` span otherwise.

    Attributes:
        span: The `generate_content` span.
        input_messages: The messages sent to the model, in order; empty when
            the span records no messages. For models outside the Gemini SDK,
            ADK writes the span directly without calling the upload hook, so
            under that hook the span records no messages.
        output_message: The message returned by the model; None when the span
            records no messages, or when the model returned no output because
            the call failed or was blocked. Its input is recorded then.
        system_instructions: The system instructions; None when not recorded.
        tool_definitions: The tools offered to the model; None when not
            recorded.
        request_model: The model requested.
        response_model: The model that served the response.
        finish_reason: Why the model stopped, lower-cased, such as `stop`.
        invocation_id: The ADK invocation id.
        event_id: The ADK event id of the model response.
        input_tokens: The number of prompt tokens.
        output_tokens: The number of completion tokens.
        cache_read_tokens: The number of prompt tokens read from a cache.
        cache_creation_tokens: The number of prompt tokens written to the
            provider's cache.
        reasoning_tokens: The number of completion tokens spent on reasoning.
        reasoning_tokens_limit: The thinking budget (maximum reasoning
            completion tokens); None when not recorded.
        input_tokens_by_modality: The prompt tokens of each lower-case
            modality, such as `text`, `image` or `video`; empty when the spans
            record none. From the `generate_content` span, only `text`,
            `image` and `audio`, in that order; from the legacy usage, every
            modality in its order.
        output_tokens_by_modality: The completion tokens of each modality, in
            the same form; empty when the spans record none.
        cache_read_tokens_by_modality: The prompt tokens read from a cache for
            each modality, in the same form; empty when the spans record
            none.
        error: The error that the span records; None when it records none.
        callback_answer: For a model call without output, the answer that a
            callback, such as `on_model_error_callback`, gave in its place.
            It is read from the next model input of the same history line,
            because the spans do not record it. None otherwise.
    """

    span: SpanRow
    input_messages: tuple[Message, ...]
    output_message: Message | None
    system_instructions: str | None
    tool_definitions: tuple[ToolDefinition, ...] | None
    request_model: str | None
    response_model: str | None
    finish_reason: str | None
    invocation_id: str | None
    event_id: str | None
    input_tokens: int | None
    output_tokens: int | None
    cache_read_tokens: int | None
    cache_creation_tokens: int | None
    reasoning_tokens: int | None
    reasoning_tokens_limit: int | None
    input_tokens_by_modality: Mapping[str, int]
    output_tokens_by_modality: Mapping[str, int]
    cache_read_tokens_by_modality: Mapping[str, int]
    error: SpanError | None
    callback_answer: Message | None = None


@dataclasses.dataclass(frozen=True)
class ToolExecution:
    """One run of a function tool, usually one `execute_tool` span.

    Also represents one run of a workflow function node from its
    `invoke_node` span.

    Attributes:
        span: The `execute_tool` span. A task tool has no `execute_tool` span,
            because the run of the task agent executes the call: its span is
            the `invoke_agent` span of that run. For a function node run, its
            `invoke_node` span.
        name: The tool name; for a task tool, the name of the task agent; for
            a function node run, the node name.
        call_id: ADK's id of the function call; `call-<span id>` when ADK
            records none, which is always the case for a task tool and a
            function node run.
        arguments: The function arguments, or None when the span records no
            tool content. `telemetry_to_agent_calls` fills them from the model
            messages unless the preceding model call records no messages. A
            function node run has `{}` because spans do not record node inputs.
        result: For a tool that raised: the stack trace, or
            `<exception type>: <exception message>` when the exception event
            has no stack trace. For a function node run that did not raise:
            the output text from the first input of the following LLM node,
            or None when no LLM node follows it. Otherwise, the function
            response as JSON text,
            or None when the span records arguments without a result, the
            function response in the model messages is absent or JSON `null`,
            both the tool span and its model call record no content, or the
            span records no result and no later model call of the same agent
            holds the function response (for example, after a tool that ends
            its agent call, such as `finish_task` or a transfer). When ADK
            ran the call again and the spans record no results, this field is
            None too: the model messages hold only the result of the last
            run, and that result goes to the last re-run.
        error_type: The error recorded on the span, such as `TOOL_ERROR` or
            `RuntimeError`; None when the span records no error.
        raised: Whether the tool raised an exception, in which case the model
            received no function response and ADK ended the agent call. For a
            function node run, whether the node raised.
        agent_call: The agent call that the tool started; None when it
            started none:
            - An agent tool runs it below its tool span.
            - A single-turn agent tool runs it next to its tool span, as a
              child of the enclosing agent call.
            - A task tool or transfer runs it as the next topmost agent call
              of the trace; a transfer to the root agent holds None because
              that agent call is a root entry.
        reruns: The runs of the same call that ADK started in later
            invocations, after the user confirmed the call or granted a
            credential, in start order. Each has the call id of this tool
            execution.
        pending: Whether this is a long-running tool call that ADK left
            pending without a result.
        result_media: The media parts of the function response to this run
            from the next model call on the same history line, in order;
            empty when it has none or no model call holds the response. Only
            the model messages record them, even when the span records the
            result.
        resumed_result: For a call of a long-running tool in an LLM node of a
            workflow, the function response that the user sent when the
            workflow resumed, as JSON text; None otherwise.
    """

    span: SpanRow
    name: str
    call_id: str
    arguments: Mapping[str, Any] | None
    result: str | None
    error_type: str | None
    raised: bool
    agent_call: AgentCall | None = None
    reruns: tuple[ToolExecution, ...] = ()
    pending: bool = False
    result_media: tuple[MediaPart, ...] = ()
    resumed_result: str | None = None


@dataclasses.dataclass(frozen=True)
class AgentCall:
    """One `invoke_agent` span: a single call of an agent.

    ADK names this an agent call. It groups the model calls and tool executions
    made during that call.

    Attributes:
        span: The `invoke_agent` span.
        agent_name: The agent name.
        session_id: The ADK session id.
        agent_version: The version of the agent's service; None when not
            recorded.
        children: The model calls and tool executions of the agent call, in
            start order; empty for a workflow agent call.
        sub_agent_calls: The sub-agent calls of a workflow agent (sequential,
            parallel or loop), in start order, with concurrent calls grouped
            together; empty for an agent call with model calls.
        user_message: The user's message of the invocation, on the root entry
            (an agent call of the root agent or an active sub-agent turn)
            under which a model call first holds it; None for every other
            agent call.
        error: The error that the span records; None when it records none.
            The document holds it only for an agent call without children,
            because otherwise the tool or the model call that ended the agent
            call holds the error.
        callback_answer: For an agent call without children, the answer that
            the agent gave without a model call, such as the answer of a
            `before_model_callback`. It is read from the next model input of
            the agent, because the spans do not record it. None otherwise.
    """

    span: SpanRow
    agent_name: str
    session_id: str
    agent_version: str | None
    children: tuple[ModelCall | ToolExecution, ...]
    sub_agent_calls: tuple[tuple[AgentCall, ...], ...] = ()
    user_message: Message | None = None
    error: SpanError | None = None
    callback_answer: Message | None = None


@dataclasses.dataclass(frozen=True)
class WorkflowRun:
    """One `invoke_workflow` span: a single run of an ADK `Workflow`.

    Attributes:
        span: The `invoke_workflow` span.
        workflow_name: The workflow name.
        session_id: The ADK session id.
        agent_version: The version of the agent's service; None when not
            recorded.
        node_runs: The runs of the workflow's nodes, in start order.
        starts_invocation: For a root workflow run, whether it starts its
            invocation (a run that continues the invocation resumed the
            workflow after a pause). False for a nested run.
        user_message: On a root workflow run that starts its invocation, the
            user message when the first input of an LLM node holds it; None
            otherwise.
    """

    span: SpanRow
    workflow_name: str
    session_id: str
    agent_version: str | None
    node_runs: tuple[NodeRun, ...]
    starts_invocation: bool = False
    user_message: Message | None = None


NodeRun: TypeAlias = ToolExecution | AgentCall | WorkflowRun


def list_workflow_runs(workflow_run: WorkflowRun) -> list[WorkflowRun]:
    """Lists a workflow run and the workflow runs nested in it.

    Args:
        workflow_run: The workflow run.

    Returns:
        `workflow_run`, then each nested workflow run in node order, each
        followed by the runs nested in it.
    """
    workflow_runs = [workflow_run]
    for node_run in workflow_run.node_runs:
        if isinstance(node_run, WorkflowRun):
            workflow_runs.extend(list_workflow_runs(node_run))
    return workflow_runs


def list_model_calls_with_tool_executions(
    agent_call: AgentCall,
) -> list[tuple[ModelCall, tuple[ToolExecution, ...]]]:
    """Lists each model call of an agent call with the tool executions after it.

    Args:
        agent_call: The agent call. Its first child, if any, must be a model
            call.

    Returns:
        One entry per model call, in start order: the model call and the tool
        executions between it and the next model call, in start order. Empty
        for a workflow agent call.
    """
    model_calls_with_tools: list[tuple[ModelCall, list[ToolExecution]]] = []
    for child in agent_call.children:
        if isinstance(child, ModelCall):
            model_calls_with_tools.append((child, []))
        else:
            model_calls_with_tools[-1][1].append(child)
    return [
        (model_call, tuple(executions))
        for model_call, executions in model_calls_with_tools
    ]
