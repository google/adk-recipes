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

"""Resolves invocations and node inputs for root `Workflow` runs.

Workflow spans record neither node inputs nor node outputs. ADK passes each
node's output to the next node as its input, so an LLM node's first model
input holds the preceding function node's output (or the user message when
the LLM node starts the invocation). When the user answers a long-running
tool call, ADK resumes the workflow in a new trace: the paused LLM node runs
again, and its first model input holds the paused run's history with the
user's function response.
"""

from __future__ import annotations

import dataclasses
import json
import operator
from collections.abc import Mapping, Sequence

from adk_otel_aqua.agent_calls import (
    AgentCall,
    Message,
    ModelCall,
    NodeRun,
    Role,
    TextPart,
    ToolExecution,
    ToolResponsePart,
    UserContentPart,
    WorkflowRun,
    list_model_calls_with_tool_executions,
    list_workflow_runs,
)
from adk_otel_aqua.telemetry import TrajectoryNotConvertible
from adk_otel_aqua.tool_executions import is_long_running_tool_span

_START_ORDER = operator.attrgetter("start_time_unix_nano", "span_id")


def resolve_workflow_runs(
    root_runs: Sequence[WorkflowRun],
    agent_calls_by_span_id: Mapping[str, AgentCall],
) -> tuple[WorkflowRun, ...]:
    """Resolves the invocations, user messages and node results of root runs.

    1. Resolve the invocation id of each root run: the `invocation_id` of the
       first model call of its first LLM node run in start order, at any
       depth; None when it has no LLM node run. A root run continues the
       invocation of the root run just before it when both ids are equal and
       not None. Every other root run starts an invocation.
    2. Read the first model input of each LLM node run
       (`_resolve_node_input`).
    3. Rebuild the records once (`_build_resolved_workflow_run`). A function
       node run that did not raise and that no LLM node run follows keeps no
       result.

    Args:
        root_runs: The runs of the root workflow, one per trace, in start
            order.
        agent_calls_by_span_id: The LLM node runs of all workflow runs, at
            any depth, with their tool content resolved by
            `_resolve_agent_calls`, by span id.

    Returns:
        The root runs in the same order, with the resolved LLM node runs, the
        results of the function node runs, `starts_invocation`, the user
        message of each invocation on the root run that starts it, and the
        resumed results of the paused LLM node runs.

    Raises:
        TrajectoryNotConvertible: A root run has the invocation id of an
            earlier root run that is not just before it; a root run that
            continues an invocation does not start with an agent node run;
            `_resolve_node_input` rejects the input of an LLM node run; or
            the runs of one invocation hold different user messages.
    """
    invocation_ids = [
        _resolve_invocation_id(root_run) for root_run in root_runs
    ]
    resolved_agent_calls = dict(agent_calls_by_span_id)
    results_by_span_id: dict[str, str] = {}
    user_message_by_start_index: dict[int, Message] = {}
    starts_invocation: list[bool] = []
    start_index = 0
    for index, root_run in enumerate(root_runs):
        invocation_id = invocation_ids[index]
        continues = (
            index > 0
            and invocation_id is not None
            and invocation_id == invocation_ids[index - 1]
        )
        if (
            not continues
            and invocation_id is not None
            and invocation_id in invocation_ids[:index]
        ):
            raise TrajectoryNotConvertible(
                f"span {root_run.span.span_id!r}: the workflow run has the"
                f" invocation id {invocation_id!r} of an earlier run that is"
                f" not just before it; the converter does not support it"
            )
        starts_invocation.append(not continues)
        # A root run that continues an invocation has an invocation_id, so
        # `node_runs` is non-empty.
        if not continues:
            start_index = index
        elif not isinstance(root_run.node_runs[0], AgentCall):
            raise TrajectoryNotConvertible(
                f"span {root_run.span.span_id!r}: the resumed run does not"
                f" start with an agent node run, so it does not continue the"
                f" paused run; the converter does not support it"
            )
        for workflow_run in list_workflow_runs(root_run):
            for node_index, node_run in enumerate(workflow_run.node_runs):
                if not isinstance(node_run, AgentCall):
                    continue
                is_first_of_root_run = (
                    workflow_run is root_run and node_index == 0
                )
                user_message = _resolve_node_input(
                    resolved_agent_calls[node_run.span.span_id],
                    previous=workflow_run.node_runs[node_index - 1]
                    if node_index > 0
                    else None,
                    is_first_of_root_run=is_first_of_root_run,
                    paused=root_runs[index - 1].node_runs[-1]
                    if continues and is_first_of_root_run
                    else None,
                    results_by_span_id=results_by_span_id,
                    resolved_agent_calls=resolved_agent_calls,
                )
                if user_message is not None and (
                    user_message_by_start_index.setdefault(
                        start_index, user_message
                    )
                    != user_message
                ):
                    raise TrajectoryNotConvertible(
                        f"span {node_run.span.span_id!r}: the first model"
                        f" input holds another user message than an earlier"
                        f" run of its invocation; the converter does not"
                        f" support it"
                    )
    return tuple(
        dataclasses.replace(
            _build_resolved_workflow_run(
                root_run, results_by_span_id, resolved_agent_calls
            ),
            starts_invocation=starts_invocation[index],
            user_message=user_message_by_start_index.get(index),
        )
        for index, root_run in enumerate(root_runs)
    )


def _resolve_node_input(
    agent_call: AgentCall,
    *,
    previous: NodeRun | None,
    is_first_of_root_run: bool,
    paused: NodeRun | None,
    results_by_span_id: dict[str, str],
    resolved_agent_calls: dict[str, AgentCall],
) -> Message | None:
    """Resolves what the first model input of an LLM node run holds.

    The node run's position determines what its first model input holds:

    1. First node run of a root run that continues an invocation: the input
       resumes the paused run (`_resolve_resumed_run`).
    2. First node run of a root run that starts an invocation: the input is
       the invocation's user message (`_extract_user_message`).
    3. Node run following a function node run that returned and ended before
       this run started: the input is that function node's output
       (`_extract_node_output`).
    4. Any other position (first in a nested workflow, or after an agent
       node, nested workflow, or function node that raised) fails because ADK
       builds the input from data that the spans do not record.

    Args:
        agent_call: The LLM node run, with its tool content resolved.
        previous: The node run before it in its workflow run; None for the
            first one.
        is_first_of_root_run: Whether it is the first node run of a root run.
        paused: For the first node run of a root run that continues an
            invocation, the last node run of the root run before; None
            otherwise.
        results_by_span_id: The output of each function node run that an LLM
            node run read, by span id, which this function extends.
        resolved_agent_calls: The resolved LLM node runs, by span id; this
            function replaces a paused run with its resumed results.

    Returns:
        The user message of the invocation for cases 1 and 2; None for
        case 3.

    Raises:
        TrajectoryNotConvertible: The node run does not start with a model
            call, such as a workflow agent node; the node run is in case 4;
            the function node run before it ended after it started, so the
            output may be another node's; or a function in cases 1 to 3
            rejects the input.
    """
    # A workflow agent call passes `_check_agent_calls_are_supported`
    # without model calls.
    first_child = agent_call.children[0] if agent_call.children else None
    if not isinstance(first_child, ModelCall):
        raise TrajectoryNotConvertible(
            f"span {agent_call.span.span_id!r}: the agent node run does not"
            f" start with a model call, so its input is unknown; the"
            f" converter does not support it"
        )
    inputs = first_child.input_messages
    if paused is not None:
        user_message, paused_with_results = _resolve_resumed_run(
            resolved_agent_calls.get(paused.span.span_id, paused),
            agent_call,
            inputs,
        )
        resolved_agent_calls[paused_with_results.span.span_id] = (
            paused_with_results
        )
        return user_message
    if is_first_of_root_run:
        return _extract_user_message(agent_call, inputs)
    if not isinstance(previous, ToolExecution) or previous.raised:
        raise TrajectoryNotConvertible(
            f"span {agent_call.span.span_id!r}: the LLM node run is not the"
            f" first node of the root workflow and does not follow a function"
            f" node run that returned, so its input is unknown; the converter"
            f" does not support it"
        )
    if previous.span.end_time_unix_nano > agent_call.span.start_time_unix_nano:
        raise TrajectoryNotConvertible(
            f"span {agent_call.span.span_id!r}: the function node run"
            f" {previous.span.span_id!r} before it ended after it started, so"
            f" its input may be the output of another node; the converter"
            f" does not support it"
        )
    results_by_span_id[previous.span.span_id] = _extract_node_output(
        agent_call, inputs
    )
    return None


def _resolve_invocation_id(root_run: WorkflowRun) -> str | None:
    """Resolves the ADK invocation id of a run of the root workflow.

    The spans of a workflow run record no invocation id, so it comes from
    the first model call of the run.

    Args:
        root_run: The run of the root workflow.

    Returns:
        The `invocation_id` of the first model call of the first LLM node run
        in start order, at any depth; None when the run has no LLM node run
        with a model call.
    """
    agent_calls = [
        node_run
        for workflow_run in list_workflow_runs(root_run)
        for node_run in workflow_run.node_runs
        if isinstance(node_run, AgentCall)
    ]
    if not agent_calls:
        return None
    first = min(
        agent_calls, key=lambda agent_call: _START_ORDER(agent_call.span)
    )
    first_child = first.children[0] if first.children else None
    if not isinstance(first_child, ModelCall):
        return None
    return first_child.invocation_id


def _extract_user_message(
    agent_call: AgentCall, inputs: Sequence[Message]
) -> Message:
    """Extracts the user message from the first model input of an LLM node.

    Args:
        agent_call: The LLM node run, for error messages.
        inputs: The input messages of its first model call.

    Returns:
        The one input message.

    Raises:
        TrajectoryNotConvertible: The input is not one user message with
            only text and media parts.
    """
    if not (len(inputs) == 1 and _is_user_content(inputs[0])):
        raise TrajectoryNotConvertible(
            f"span {agent_call.span.span_id!r}: the first input of the LLM"
            f" node run that starts the invocation is not one user message"
            f" with only text and media; the converter does not support it"
        )
    return inputs[0]


def _extract_node_output(
    agent_call: AgentCall, inputs: Sequence[Message]
) -> str:
    """Extracts the output of the function node run before an LLM node run.

    Args:
        agent_call: The LLM node run, for error messages.
        inputs: The input messages of its first model call.

    Returns:
        The text of the one input message.

    Raises:
        TrajectoryNotConvertible: The input is not one user message with one
            text part.
    """
    message = inputs[0] if len(inputs) == 1 else None
    part = (
        message.parts[0]
        if message is not None
        and message.role is Role.USER
        and len(message.parts) == 1
        else None
    )
    if not isinstance(part, TextPart):
        raise TrajectoryNotConvertible(
            f"span {agent_call.span.span_id!r}: the first input of the LLM"
            f" node run after a function node run is not one user message"
            f" with one text part, so the output of the function node is"
            f" unknown; the converter does not support it"
        )
    return part.text


def _resolve_resumed_run(
    paused: NodeRun, agent_call: AgentCall, inputs: Sequence[Message]
) -> tuple[Message, AgentCall]:
    """Resolves the run of an LLM node that resumes a paused run.

    The paused run ended its invocation after a long-running tool call; its
    last model call answered without function calls. The resumed run's first
    model input (`inputs`) holds the history of the paused run's last model
    call (`held`), with two differences:

    1. `inputs[0]` is the user message of the invocation, where `held[0]` is
       the node input of the paused run.
    2. The last message holds the user's function response to each
       long-running tool call of the model call before the last one, where
       `held[-1]` holds the result that the tool returned. The response of
       every other tool call is the same.

    Args:
        paused: The last node run of the root run before, with its tool
            content resolved.
        agent_call: The resumed LLM node run, for error messages.
        inputs: The input messages of its first model call.

    Returns:
        The user message of the invocation, and `paused` with the
        `resumed_result` of each long-running tool call: the user's function
        response as JSON text.

    Raises:
        TrajectoryNotConvertible: `paused` is not an agent node run of the
            same agent with at least two model calls whose last model call
            ran no tools; or `inputs` does not continue its history as
            described above; or no tool call of the model call before the
            last one is long-running.
    """
    not_resumed = TrajectoryNotConvertible(
        f"span {agent_call.span.span_id!r}: the resumed run does not continue"
        f" the paused run; the converter does not support it"
    )
    # `resolve_workflow_runs` already validated the previous root run, so any
    # `AgentCall` in it starts with a `ModelCall`.
    if (
        not isinstance(paused, AgentCall)
        or paused.agent_name != agent_call.agent_name
    ):
        raise not_resumed
    model_calls = list_model_calls_with_tool_executions(paused)
    if len(model_calls) < 2 or model_calls[-1][1]:
        raise not_resumed
    held = model_calls[-1][0].input_messages
    tool_executions = model_calls[-2][1]
    if not (
        len(held) >= 2
        and len(inputs) == len(held)
        and _is_user_content(inputs[0])
        and inputs[1:-1] == held[1:-1]
    ):
        raise not_resumed
    held_responses = _list_function_responses(held[-1])
    responses = _list_function_responses(inputs[-1])
    if (
        held_responses is None
        or responses is None
        or not len(held_responses) == len(responses) == len(tool_executions)
    ):
        raise not_resumed
    resumed_by_span_id: dict[str, ToolExecution] = {}
    for tool, held_response, response in zip(
        tool_executions, held_responses, responses, strict=True
    ):
        if held_response.call_id != response.call_id:
            raise not_resumed
        if not is_long_running_tool_span(tool.span):
            if response != held_response:
                raise not_resumed
            continue
        if response.response is None or response.media:
            raise not_resumed
        resumed_by_span_id[tool.span.span_id] = dataclasses.replace(
            tool,
            resumed_result=json.dumps(response.response, ensure_ascii=False),
        )
    if not resumed_by_span_id:
        raise not_resumed
    return inputs[0], dataclasses.replace(
        paused,
        children=tuple(
            resumed_by_span_id.get(child.span.span_id, child)
            if isinstance(child, ToolExecution)
            else child
            for child in paused.children
        ),
    )


def _is_user_content(message: Message) -> bool:
    """Checks whether a message is user content.

    Args:
        message: The message.

    Returns:
        True for a user message with at least one part and only text and
        media parts.
    """
    return (
        message.role is Role.USER
        and bool(message.parts)
        and all(isinstance(part, UserContentPart) for part in message.parts)
    )


def _list_function_responses(
    message: Message,
) -> list[ToolResponsePart] | None:
    """Lists the function responses of a message of only function responses.

    Args:
        message: The message.

    Returns:
        The parts in order; None when the message is not a user message, has
        no parts, or holds a part other than a function response.
    """
    responses = [
        part for part in message.parts if isinstance(part, ToolResponsePart)
    ]
    if (
        message.role is not Role.USER
        or not responses
        or len(responses) != len(message.parts)
    ):
        return None
    return responses


def _build_resolved_workflow_run(
    workflow_run: WorkflowRun,
    results_by_span_id: Mapping[str, str],
    agent_calls_by_span_id: Mapping[str, AgentCall],
) -> WorkflowRun:
    """Builds a workflow run with its resolved node runs.

    Args:
        workflow_run: The workflow run, as built from the spans.
        results_by_span_id: The output of each function node run that an
            LLM node run read, by span id.
        agent_calls_by_span_id: The resolved LLM node runs, by span id.

    Returns:
        The workflow run, with the results of its function node runs, its
        resolved LLM node runs, and its nested workflow runs rebuilt the
        same way, recursively.
    """
    node_runs: list[NodeRun] = []
    for node_run in workflow_run.node_runs:
        span_id = node_run.span.span_id
        if isinstance(node_run, ToolExecution):
            node_runs.append(
                dataclasses.replace(
                    node_run,
                    result=results_by_span_id.get(span_id, node_run.result),
                )
            )
        elif isinstance(node_run, AgentCall):
            node_runs.append(agent_calls_by_span_id[span_id])
        else:
            node_runs.append(
                _build_resolved_workflow_run(
                    node_run, results_by_span_id, agent_calls_by_span_id
                )
            )
    return dataclasses.replace(workflow_run, node_runs=tuple(node_runs))
