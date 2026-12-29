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

"""Writes an ATIF v1.8 document from agent call records.

This module knows ATIF only. It reads the records, and from a record's span
only the span id and the start time.
"""

from __future__ import annotations

import datetime
import itertools
import json
import urllib.parse
from collections.abc import Mapping, Sequence
from typing import Any

from adk_otel_aqua.agent_calls import (
    CODE_EXECUTION_TOOL_NAME,
    FUNCTION_TOOL_TYPE,
    AgentCall,
    BlobPart,
    MediaPart,
    Message,
    ModelCall,
    Part,
    ReasoningPart,
    ServerToolCallPart,
    ServerToolResponsePart,
    SpanError,
    TextPart,
    ToolCallPart,
    ToolDefinition,
    ToolExecution,
    WorkflowRun,
    list_model_calls_with_tool_executions,
    list_workflow_runs,
)

_SCHEMA_VERSION = "ATIF-v1.8"
_EPOCH = datetime.datetime(1970, 1, 1, tzinfo=datetime.UTC)
_NANOS_PER_MICROSECOND = 1_000
_TEXT_SEPARATOR = "\n\n"
# The Gemini code execution outcome of a run that succeeded; the others,
# such as `OUTCOME_FAILED`, are failures.
_CODE_EXECUTION_OK = "OUTCOME_OK"
# The ATIF v1.8 `ImageSource` allows only these media types.
_ATIF_IMAGE_MEDIA_TYPES = frozenset(
    {"image/jpeg", "image/png", "image/gif", "image/webp"}
)
# Mirrors the ATIF v1.8 `AudioMediaType` and the aliases that ATIF reads as
# one of its types, such as `audio/mp3`, which the Gemini API writes.
_ATIF_AUDIO_MEDIA_TYPES = frozenset(
    {
        "audio/wav",
        "audio/mpeg",
        "audio/mp4",
        "audio/aac",
        "audio/ogg",
        "audio/flac",
        "audio/webm",
        "audio/aiff",
        "audio/mp3",
        "audio/mpga",
        "audio/x-mpeg",
        "audio/x-wav",
        "audio/wave",
        "audio/vnd.wave",
        "audio/x-m4a",
        "audio/m4a",
        "audio/x-aac",
        "audio/x-flac",
        "audio/x-aiff",
    }
)
_METRIC_TOTALS = (
    ("prompt_tokens", "total_prompt_tokens"),
    ("completion_tokens", "total_completion_tokens"),
    ("cached_tokens", "total_cached_tokens"),
)


def agent_calls_to_atif(
    root: Sequence[AgentCall] | Sequence[WorkflowRun],
) -> dict[str, Any]:
    """Writes the ATIF v1.8 document of a trajectory from its root records.

    For a `Workflow` root, `_build_workflow_root_trajectory` writes the
    document. For an agent root, the root agent is the agent of the first
    root entry. For each root entry, in order:

    1. When the entry holds the user message of its invocation, add a user
       step (`_build_user_step`).
    2. For an entry of the root agent, add its steps (`_append_steps`). A
       model call whose system instructions differ from those of the model
       call before it, across all entries of the root agent, gets a system
       step.
    3. For an entry of another agent, the turn of an active sub-agent, add a
       delegation system step that references the entry's subagent
       trajectory.

    `_build_trajectory` then adds the agent metadata, the system step, the
    final metrics, the referenced subagent trajectories and the root
    `extra`.

    Args:
        root: The root records in start order (at least one), as returned by
            `telemetry_to_agent_calls`: the root entries of an agent root, or
            the runs of a root `Workflow`.

    Returns:
        The ATIF v1.8 document as a JSON-serializable dict, with
        `subagent_trajectories` only when a step references one.
    """
    root_runs = [record for record in root if isinstance(record, WorkflowRun)]
    if root_runs:
        return _build_workflow_root_trajectory(root_runs)
    root_entries = [record for record in root if isinstance(record, AgentCall)]
    root_agent_name = root_entries[0].agent_name
    root_agent_calls = [
        entry for entry in root_entries if entry.agent_name == root_agent_name
    ]
    changed_instruction_span_ids = _list_span_ids_with_changed_instructions(
        _list_model_calls(root_agent_calls)
    )
    steps: list[dict[str, Any]] = []
    referenced: list[AgentCall | WorkflowRun] = []
    for entry in root_entries:
        timestamp = _format_timestamp(entry.span.start_time_unix_nano)
        if entry.user_message is not None:
            steps.append(_build_user_step(timestamp, entry.user_message))
        if entry.agent_name == root_agent_name:
            referenced.extend(
                _append_steps(entry, steps, changed_instruction_span_ids)
            )
            continue
        steps.append(
            {
                "source": "system",
                "timestamp": timestamp,
                "message": "",
                "observation": {
                    "results": [
                        {
                            "subagent_trajectory_ref": (
                                _build_subagent_trajectory_ref(entry)
                            )
                        }
                    ]
                },
            }
        )
        referenced.append(entry)
    return _build_trajectory(
        name=root_agent_name,
        version=_resolve_latest_agent_version(root_entries),
        session_id=root_entries[0].session_id,
        trajectory_id=root_entries[0].session_id,
        model_calls=_list_model_calls(root_agent_calls),
        steps=steps,
        referenced=referenced,
        is_root=True,
    )


def _build_workflow_root_trajectory(
    root_runs: Sequence[WorkflowRun],
) -> dict[str, Any]:
    """Writes the ATIF v1.8 document of a session whose root is a `Workflow`.

    For each root run, in order:

    1. When the run starts its invocation, add a user step
       (`_build_user_step`) timestamped at the start of the run. A run
       resumed after a pause continues the previous run's invocation.
    2. Add the steps of its node runs (`_append_node_run_steps`).

    Args:
        root_runs: The runs of the root workflow in start order (at least
            one), as returned by `telemetry_to_agent_calls`.

    Returns:
        The document. The root trajectory uses the session id as its id and
        the workflow name and version as its agent. It has no model name, tool
        definitions, or system step because the workflow calls no model.
    """
    steps: list[dict[str, Any]] = []
    referenced: list[AgentCall | WorkflowRun] = []
    for root_run in root_runs:
        if root_run.starts_invocation:
            steps.append(
                _build_user_step(
                    _format_timestamp(root_run.span.start_time_unix_nano),
                    root_run.user_message,
                )
            )
        referenced.extend(_append_node_run_steps(root_run, steps))
    return _build_trajectory(
        name=root_runs[0].workflow_name,
        version=_resolve_latest_agent_version(
            _list_workflow_version_records(root_runs)
        ),
        session_id=root_runs[0].session_id,
        trajectory_id=root_runs[0].session_id,
        model_calls=[],
        steps=steps,
        referenced=referenced,
        is_root=True,
    )


def _resolve_latest_agent_version(
    records: Sequence[AgentCall | WorkflowRun],
) -> str | None:
    """Picks the latest non-empty agent version across chronological records.

    A multi-turn session spanning an agent redeploy (or with partial
    `service.version` tagging) takes the latest recorded revision.

    Args:
        records: Agent calls or workflow runs in start order.

    Returns:
        The latest non-empty `agent_version`, or None when none is set.
    """
    for record in reversed(records):
        if record.agent_version:
            return record.agent_version
    return None


def _list_workflow_version_records(
    root_runs: Sequence[WorkflowRun],
) -> list[AgentCall | WorkflowRun]:
    """Collects workflow runs and LLM node runs in span start order.

    Args:
        root_runs: Root workflow runs of the session.

    Returns:
        All workflow runs (including nested ones) and LLM node `AgentCall`
        records sorted by span start timestamp.
    """
    records: list[AgentCall | WorkflowRun] = []
    for root_run in root_runs:
        for workflow_run in list_workflow_runs(root_run):
            records.append(workflow_run)
            for node_run in workflow_run.node_runs:
                if isinstance(node_run, AgentCall):
                    records.append(node_run)
    records.sort(key=lambda record: record.span.start_time_unix_nano)
    return records


def _build_user_step(
    timestamp: str, user_message: Message | None
) -> dict[str, Any]:
    """Builds the user step of an invocation.

    Args:
        timestamp: The start of the root entry or root run that holds the
            invocation's user message.
        user_message: The user's message; None when no model input holds it.

    Returns:
        The step, without its step id. `extra.aqua.message` holds the
        message parts when the ATIF message cannot hold them, and
        `extra.video_metadata` holds the video settings of its parts (see
        `_render_parts`). For a missing message, `message` is empty and
        `extra.aqua.missing` is `["message"]`.
    """
    if user_message is None:
        return {
            "source": "user",
            "timestamp": timestamp,
            "message": "",
            "extra": {"aqua": {"missing": ["message"]}},
        }
    message, aqua_message, video_metadata = _render_parts(user_message.parts)
    return _drop_none_values(
        {
            "source": "user",
            "timestamp": timestamp,
            "message": message,
            "extra": _drop_none_values(
                {
                    "video_metadata": video_metadata,
                    "aqua": None
                    if aqua_message is None
                    else {"message": aqua_message},
                }
            )
            or None,
        }
    )


def _build_subagent_trajectory(
    record: AgentCall | WorkflowRun,
) -> dict[str, Any]:
    """Builds the subagent trajectory of an agent call or a nested workflow.

    Args:
        record: The turn of an active sub-agent, an agent call that a tool, a
            workflow agent or a workflow node started, or the run of a nested
            workflow.

    Returns:
        The trajectory, with the id from `_format_subagent_trajectory_id`; it
        holds no user step.
    """
    steps: list[dict[str, Any]] = []
    if isinstance(record, WorkflowRun):
        return _build_trajectory(
            name=record.workflow_name,
            version=record.agent_version,
            session_id=record.session_id,
            trajectory_id=_format_subagent_trajectory_id(record),
            model_calls=[],
            steps=steps,
            referenced=_append_node_run_steps(record, steps),
        )
    model_calls = _list_model_calls([record])
    referenced = _append_steps(
        record, steps, _list_span_ids_with_changed_instructions(model_calls)
    )
    return _build_trajectory(
        name=record.agent_name,
        version=record.agent_version,
        session_id=record.session_id,
        trajectory_id=_format_subagent_trajectory_id(record),
        model_calls=model_calls,
        steps=steps,
        referenced=referenced,
    )


def _format_subagent_trajectory_id(record: AgentCall | WorkflowRun) -> str:
    """Formats the id of the subagent trajectory of a record.

    Args:
        record: An agent call outside the root trajectory, or the run of a
            nested workflow.

    Returns:
        `<agent name>:<invoke_agent span id>` or
        `<workflow name>:<invoke_workflow span id>`, unique in the telemetry
        because span ids are.
    """
    name = (
        record.workflow_name
        if isinstance(record, WorkflowRun)
        else record.agent_name
    )
    return f"{name}:{record.span.span_id}"


def _build_subagent_trajectory_ref(
    record: AgentCall | WorkflowRun,
) -> list[dict[str, str]]:
    """Builds the reference to the subagent trajectory of a record.

    Args:
        record: An agent call outside the root trajectory, or the run of a
            nested workflow.

    Returns:
        The `subagent_trajectory_ref` value of an observation result: one
        reference with the id from `_format_subagent_trajectory_id`.
    """
    return [{"trajectory_id": _format_subagent_trajectory_id(record)}]


def _build_trajectory(
    *,
    name: str,
    version: str | None,
    session_id: str,
    trajectory_id: str,
    model_calls: Sequence[ModelCall],
    steps: Sequence[dict[str, Any]],
    referenced: Sequence[AgentCall | WorkflowRun],
    is_root: bool = False,
) -> dict[str, Any]:
    """Builds a trajectory document around its steps.

    1. Build the `agent` metadata: name, version, `model_name` (when all
       `model_calls` request the same model), and the union of their tool
       definitions in first-seen order.
    2. Put a system step from the first model call's system instructions,
       when present, before `steps`, and number the steps from 1. The
       system steps for changed instructions are already in `steps`.
    3. Sum the step metrics and the step count into `final_metrics`,
       excluding subagent trajectories.
    4. Build the subagent trajectory of each referenced record, in step
       order (`_build_subagent_trajectory`).
    5. For the root trajectory, declare that the document records tool
       errors: the writer puts `extra.error` on every tool result whose
       telemetry records a failure (the error type of a tool run, or a code
       execution outcome other than `OUTCOME_OK`).

    Args:
        name: The name of the trajectory's agent or workflow.
        version: The agent version; None when not recorded.
        session_id: The ADK session id.
        trajectory_id: The id of the trajectory; the session id for the root
            trajectory.
        model_calls: The model calls of the trajectory's agent, which give
            the agent metadata and the system step, in order; empty for a
            workflow agent call and a workflow.
        steps: The steps of the trajectory without the system step and without
            step ids, in order.
        referenced: The agent calls and workflow runs that the steps
            reference, in step order.
        is_root: Whether this is the root trajectory of the document. Only
            the root sets `extra.aqua.records_tool_errors`, which AQuA
            applies to the whole document, including embedded subagent
            trajectories.

    Returns:
        The trajectory document, without the keys whose value is None.
    """
    agent: dict[str, Any] = {"name": name, "version": version or ""}
    request_models = {model_call.request_model for model_call in model_calls}
    if len(request_models) == 1 and None not in request_models:
        agent["model_name"] = request_models.pop()
    tool_definitions: dict[str, ToolDefinition] = {}
    for model_call in model_calls:
        for definition in model_call.tool_definitions or ():
            tool_definitions.setdefault(definition.name, definition)
    if tool_definitions:
        agent["tool_definitions"] = [
            {
                "type": "function",
                "function": _drop_none_values(
                    {
                        "name": definition.name,
                        "description": definition.description,
                        "parameters": definition.parameters,
                    }
                ),
            }
            if definition.tool_type == FUNCTION_TOOL_TYPE
            else {"type": definition.tool_type}
            for definition in tool_definitions.values()
        ]

    system_steps: list[dict[str, Any]] = (
        [{"source": "system", "message": model_calls[0].system_instructions}]
        if model_calls and model_calls[0].system_instructions is not None
        else []
    )
    all_steps: list[dict[str, Any]] = [
        {"step_id": step_id, **step}
        for step_id, step in enumerate([*system_steps, *steps], start=1)
    ]

    final_metrics: dict[str, Any] = {}
    for metric, total in _METRIC_TOTALS:
        values = [
            step["metrics"][metric]
            for step in all_steps
            if metric in step.get("metrics", {})
        ]
        if values:
            final_metrics[total] = sum(values)
    final_metrics["total_steps"] = len(all_steps)

    return _drop_none_values(
        {
            "schema_version": _SCHEMA_VERSION,
            "session_id": session_id,
            "trajectory_id": trajectory_id,
            "agent": agent,
            "steps": all_steps,
            "final_metrics": final_metrics,
            "extra": {"aqua": {"records_tool_errors": True}}
            if is_root
            else None,
            "subagent_trajectories": [
                _build_subagent_trajectory(record) for record in referenced
            ]
            or None,
        }
    )


def _list_model_calls(agent_calls: Sequence[AgentCall]) -> list[ModelCall]:
    """Lists the model calls of agent calls.

    Args:
        agent_calls: The agent calls, in start order.

    Returns:
        The model calls of all agent calls, in order; empty for workflow agent
        calls.
    """
    return [
        model_call
        for agent_call in agent_calls
        for model_call, _ in list_model_calls_with_tool_executions(agent_call)
    ]


def _list_span_ids_with_changed_instructions(
    model_calls: Sequence[ModelCall],
) -> set[str]:
    """Lists the span ids of the model calls whose instructions changed.

    Args:
        model_calls: The model calls of a trajectory, in order.

    Returns:
        The span ids of the model calls whose system instructions differ from
        those of the model call before them; the first model call is never
        listed because its instructions open the trajectory.
    """
    return {
        model_call.span.span_id
        for previous, model_call in itertools.pairwise(model_calls)
        if model_call.system_instructions != previous.system_instructions
    }


def _append_node_run_steps(
    workflow_run: WorkflowRun, steps: list[dict[str, Any]]
) -> list[AgentCall | WorkflowRun]:
    """Appends the steps of a workflow run's node runs to `steps`.

    A function node run adds an agent step (`llm_call_count: 0`) that records
    the node as a tool call with `{}` arguments and its result
    (`_build_tool_result`); a result without a known output is marked in its
    `extra.aqua.missing`. An LLM node run or nested workflow run adds a
    dispatch step (`_build_dispatch_step`) that references the run's subagent
    trajectory. The dispatch step holds no error because the failed node run
    holds it (for example, on the result of a function node that raised).

    Args:
        workflow_run: The workflow run.
        steps: The steps so far, without step ids, which this function
            extends.

    Returns:
        The LLM node runs and nested workflow runs that the new steps
        reference, in step order.
    """
    referenced: list[AgentCall | WorkflowRun] = []
    for node_run in workflow_run.node_runs:
        timestamp = _format_timestamp(node_run.span.start_time_unix_nano)
        if not isinstance(node_run, ToolExecution):
            steps.append(
                _build_dispatch_step([node_run], workflow_run.span.span_id)
            )
            referenced.append(node_run)
            continue
        steps.append(
            {
                "source": "agent",
                "timestamp": timestamp,
                "message": "",
                "tool_calls": [
                    {
                        "tool_call_id": node_run.call_id,
                        "function_name": node_run.name,
                        "arguments": node_run.arguments,
                    }
                ],
                "observation": {
                    "results": [
                        # Function node spans do not record output; only a
                        # following LLM node's input does.
                        _build_tool_result(
                            node_run.call_id,
                            node_run,
                            is_absent_result_unrecorded=True,
                        )
                    ]
                },
                "llm_call_count": 0,
                "extra": {"span_id": node_run.span.span_id},
            }
        )
    return referenced


def _append_steps(
    agent_call: AgentCall,
    steps: list[dict[str, Any]],
    changed_instruction_span_ids: set[str],
) -> list[AgentCall]:
    """Appends the steps of one agent call to `steps`.

    An agent call with model calls adds one agent step per model call
    (`_build_agent_step`). When the model call changed the system
    instructions, a system step with the new instructions, timestamped at the
    start of the model call, precedes the agent step. A workflow agent call adds
    one dispatch step per group of its sub-agent calls: an agent step without
    a model call whose results reference the subagent trajectories of the
    group. An agent call without children and without sub-agent calls adds
    one agent step without a model call, timestamped at the start of the
    agent call, with its callback answer as the message (and
    `extra.aqua.message` and `extra.video_metadata`, see `_render_parts`) and
    its error in `extra.error`.

    Args:
        agent_call: The agent call.
        steps: The steps so far, without step ids, which this function
            extends.
        changed_instruction_span_ids: The span ids of the model calls of the
            trajectory whose system instructions changed (see
            `_list_span_ids_with_changed_instructions`).

    Returns:
        The agent calls that the new steps reference, in step order.
    """
    referenced: list[AgentCall] = []
    if not agent_call.children and not agent_call.sub_agent_calls:
        message, aqua_message, video_metadata = (
            ("", None, None)
            if agent_call.callback_answer is None
            else _render_parts(agent_call.callback_answer.parts)
        )
        steps.append(
            {
                "source": "agent",
                "timestamp": _format_timestamp(
                    agent_call.span.start_time_unix_nano
                ),
                "message": message,
                "llm_call_count": 0,
                "extra": _drop_none_values(
                    {
                        "span_id": agent_call.span.span_id,
                        "error": _format_error(agent_call.error),
                        "video_metadata": video_metadata,
                        "aqua": None
                        if aqua_message is None
                        else {"message": aqua_message},
                    }
                ),
            }
        )
    for model_call, tool_executions in list_model_calls_with_tool_executions(
        agent_call
    ):
        if model_call.span.span_id in changed_instruction_span_ids:
            steps.append(
                {
                    "source": "system",
                    "timestamp": _format_timestamp(
                        model_call.span.start_time_unix_nano
                    ),
                    "message": model_call.system_instructions,
                }
            )
        steps.append(_build_agent_step(model_call, tool_executions))
        referenced.extend(
            execution.agent_call
            for execution in tool_executions
            if execution.agent_call is not None
        )
    for group in agent_call.sub_agent_calls:
        steps.append(_build_dispatch_step(group, agent_call.span.span_id))
        referenced.extend(group)
    return referenced


def _build_dispatch_step(
    records: Sequence[AgentCall | WorkflowRun], span_id: str
) -> dict[str, Any]:
    """Builds the agent step that starts subagent trajectories.

    The step stands for a workflow agent or a `Workflow` that starts runs
    without calling a model.

    Args:
        records: The agent calls or workflow runs that start together, in
            start order (at least one).
        span_id: The span of the workflow agent call or the workflow run that
            starts them.

    Returns:
        The step, without its step id, timestamped at the start of the first
        record, with one result per record that references its trajectory.
    """
    return {
        "source": "agent",
        "timestamp": _format_timestamp(records[0].span.start_time_unix_nano),
        "message": "",
        "observation": {
            "results": [
                {
                    "subagent_trajectory_ref": _build_subagent_trajectory_ref(
                        record
                    )
                }
                for record in records
            ]
        },
        "llm_call_count": 0,
        "extra": {"span_id": span_id},
    }


def _build_agent_step(
    model_call: ModelCall,
    tool_executions: Sequence[ToolExecution],
) -> dict[str, Any]:
    """Builds the agent step of one model call.

    A model call that records no messages produces a step with an empty
    `message`, `{}` for any missing tool `arguments` (required by ATIF), and
    no `content` for any missing tool result; after a model call with
    messages, `telemetry_to_agent_calls` has already filled every tool's
    arguments. Each unrecorded field is marked in `extra.aqua.missing` on the
    object that holds it, because AQuA accepts one field name per object:
    `["message"]` on the step, `["arguments"]` on each tool call without
    arguments, and `["content"]` on each tool result without a result. Steps
    from model calls with messages never set these markers, because their
    fields are omitted only when the agent recorded no value; this includes a
    failed or blocked model call, which records its input but has no output.

    The server tool calls of the output message come first in `tool_calls` and
    `observation.results`, in part order, then the function tool executions:
    the server ran its tools during the model call, and ADK runs function
    tools after it. Each tool execution adds one `tool_calls` entry with the
    arguments of its first run, then one result for itself and one per re-run,
    all with its call id, because ADK ran the same call again after the user
    confirmed it or granted a credential. A pending tool execution adds no
    result because the telemetry holds none. After all tool execution
    results, each long-running tool call of a paused workflow node adds the
    function response that the user sent when the workflow resumed, using its
    call id. When the model call has no tool
    executions, each function call of the output message adds a `tool_calls`
    entry without a result: the client stopped reading the event stream before
    ADK ran the calls.

    Args:
        model_call: The model call.
        tool_executions: The tool executions after the model call, in start
            order.

    Returns:
        The step, without its step id and without the keys whose value is
        None or empty, except `message`, which is always present. `message`
        is the output message, else the callback answer that replaced a
        missing output, else empty. `reasoning_effort` is the thinking
        budget, and `reasoning_content` the reasoning texts of the output
        message, joined with a blank line. `extra.error` holds the error of
        a failed model call.
        The result of a tool execution that ran an agent call references its
        trajectory in `subagent_trajectory_ref`, with the id
        `<agent name>:<invoke_agent span id>`. A server tool call without an
        id in the message takes the id `call-<span id>-<i>`, where `<span id>`
        is the id of the model call span and `<i>` is the 0-based index of the
        call part in the output message; a function call without a tool
        execution takes an id of the same form, because the id in the message
        is not ADK's id of the call. The result content of a server tool call
        is the response as JSON text, and a code execution whose outcome is
        not `OUTCOME_OK` holds the outcome as its `extra.error.type`; a tool
        execution's result is built by `_build_tool_result`.
        `extra.aqua.message` holds the message parts when the ATIF message
        cannot hold them, and `extra.video_metadata` holds the video settings
        of its parts (see `_render_parts`).
    """
    output_message = model_call.output_message
    tool_calls: list[dict[str, Any]] = []
    results: list[dict[str, Any]] = []
    parts = () if output_message is None else output_message.parts
    # The parsers guarantee that each call part is directly followed by its
    # response part, so a pair holds a call and its result.
    for index, (part, next_part) in enumerate(itertools.pairwise(parts)):
        if isinstance(part, ServerToolCallPart) and isinstance(
            next_part, ServerToolResponsePart
        ):
            call_id = part.call_id
            if call_id is None:
                call_id = f"call-{model_call.span.span_id}-{index}"
            tool_calls.append(
                {
                    "tool_call_id": call_id,
                    "function_name": part.name,
                    "arguments": part.arguments,
                }
            )
            result: dict[str, Any] = {
                "source_call_id": call_id,
                "content": json.dumps(next_part.response, ensure_ascii=False),
            }
            outcome = (
                next_part.response.get("outcome")
                if part.name == CODE_EXECUTION_TOOL_NAME
                and isinstance(next_part.response, Mapping)
                else None
            )
            if isinstance(outcome, str) and outcome != _CODE_EXECUTION_OK:
                result["extra"] = {"error": {"type": outcome}}
            results.append(result)
    records_messages = bool(model_call.input_messages)
    runs = [
        (execution, run)
        for execution in tool_executions
        if not execution.pending
        for run in (execution, *execution.reruns)
    ]
    for execution in tool_executions:
        tool_call: dict[str, Any] = {
            "tool_call_id": execution.call_id,
            "function_name": execution.name,
            "arguments": execution.arguments,
        }
        if execution.arguments is None and not records_messages:
            tool_call["arguments"] = {}
            tool_call["extra"] = {"aqua": {"missing": ["arguments"]}}
        tool_calls.append(tool_call)
    if not tool_executions:
        tool_calls.extend(
            {
                "tool_call_id": f"call-{model_call.span.span_id}-{index}",
                "function_name": part.name,
                "arguments": part.arguments,
            }
            for index, part in enumerate(parts)
            if isinstance(part, ToolCallPart)
        )
    results.extend(
        _build_tool_result(
            execution.call_id,
            run,
            is_absent_result_unrecorded=not records_messages,
        )
        for execution, run in runs
    )
    results.extend(
        {
            "source_call_id": execution.call_id,
            "content": execution.resumed_result,
        }
        for execution in tool_executions
        if execution.resumed_result is not None
    )
    metrics = _drop_none_values(
        {
            "prompt_tokens": model_call.input_tokens,
            "completion_tokens": model_call.output_tokens,
            "cached_tokens": model_call.cache_read_tokens,
            "extra": _drop_none_values(
                {
                    "reasoning_tokens": model_call.reasoning_tokens,
                    "cache_creation_tokens": model_call.cache_creation_tokens,
                    "prompt_tokens_by_modality": dict(
                        model_call.input_tokens_by_modality
                    )
                    or None,
                    "completion_tokens_by_modality": dict(
                        model_call.output_tokens_by_modality
                    )
                    or None,
                    "cached_tokens_by_modality": dict(
                        model_call.cache_read_tokens_by_modality
                    )
                    or None,
                }
            )
            or None,
        }
    )
    shown_message = output_message or model_call.callback_answer
    message, aqua_message, video_metadata = (
        ("", None, None)
        if shown_message is None
        else _render_parts(shown_message.parts)
    )
    # AQuA rejects `missing` alongside `message` in `extra.aqua`.
    aqua: dict[str, Any] | None = None
    if aqua_message is not None:
        aqua = {"message": aqua_message}
    elif not records_messages and shown_message is None:
        aqua = {"missing": ["message"]}
    return _drop_none_values(
        {
            "source": "agent",
            "timestamp": _format_timestamp(
                model_call.span.start_time_unix_nano
            ),
            "model_name": model_call.response_model or model_call.request_model,
            "reasoning_effort": model_call.reasoning_tokens_limit,
            "message": message,
            "reasoning_content": None
            if output_message is None
            else _TEXT_SEPARATOR.join(
                part.text
                for part in output_message.parts
                if isinstance(part, ReasoningPart)
            )
            or None,
            "tool_calls": tool_calls or None,
            "observation": {"results": results} if results else None,
            "metrics": metrics or None,
            "llm_call_count": 1,
            "extra": _drop_none_values(
                {
                    "invocation_id": model_call.invocation_id,
                    "span_id": model_call.span.span_id,
                    "event_id": model_call.event_id,
                    "finish_reason": model_call.finish_reason,
                    "error": _format_error(model_call.error),
                    "video_metadata": video_metadata,
                    "aqua": aqua,
                }
            ),
        }
    )


def _build_tool_result(
    call_id: str, run: ToolExecution, *, is_absent_result_unrecorded: bool
) -> dict[str, Any]:
    """Builds the observation result of one run of a tool execution.

    A result with media is rendered as a text part with the result followed
    by the media parts (`_render_parts`), so it follows the rules of a
    message: images and audio of the ATIF types fit in `content`, any other
    media moves every part to `extra.aqua.content`, and
    `extra.video_metadata` holds the video settings of the parts.

    Args:
        call_id: The call id of the tool execution, which its re-runs share.
        run: The tool execution, or one of its re-runs.
        is_absent_result_unrecorded: Whether an absent `run.result` was not
            recorded by telemetry, so the result is marked in
            `extra.aqua.missing` rather than treated as empty.

    Returns:
        The result, without the keys whose value is None:
        `subagent_trajectory_ref` references the trajectory of the agent call
        of the run, `extra.error` holds its error type, and
        `extra.aqua.missing` is `["content"]` when the content is absent and
        `is_absent_result_unrecorded` is set. `content` is the result text
        when the run has no result media; otherwise the ATIF content parts,
        or absent when `extra.aqua.content` holds the parts.
    """
    content: str | list[dict[str, Any]] | None = run.result
    aqua_content = None
    video_metadata = None
    if run.result_media:
        text_parts = () if run.result is None else (TextPart(text=run.result),)
        rendered, aqua_content, video_metadata = _render_parts(
            (*text_parts, *run.result_media)
        )
        content = rendered or None
    # AQuA rejects `missing` alongside `content` in `extra.aqua`.
    aqua: dict[str, Any] | None = None
    if aqua_content is not None:
        aqua = {"content": aqua_content}
    elif is_absent_result_unrecorded and content is None:
        aqua = {"missing": ["content"]}
    return _drop_none_values(
        {
            "source_call_id": call_id,
            "content": content,
            "subagent_trajectory_ref": None
            if run.agent_call is None
            else _build_subagent_trajectory_ref(run.agent_call),
            "extra": _drop_none_values(
                {
                    "error": None
                    if run.error_type is None
                    else {"type": run.error_type},
                    "video_metadata": video_metadata,
                    "aqua": aqua,
                }
            )
            or None,
        }
    )


def _format_error(error: SpanError | None) -> dict[str, str] | None:
    """Formats the error of a span as the `extra.error` of a step.

    Args:
        error: The error, or None.

    Returns:
        `{"type": ..., "message": ...}`, without `message` when the span has
        no status message; None when `error` is None.
    """
    if error is None:
        return None
    return _drop_none_values(
        {"type": error.error_type, "message": error.message}
    )


def _render_parts(
    parts: Sequence[Part],
) -> tuple[
    str | list[dict[str, Any]],
    list[dict[str, Any]] | None,
    dict[str, dict[str, Any]] | None,
]:
    """Renders text and media parts as ATIF content.

    The caller writes the first value to the ATIF field (`message` of a step
    or `content` of an observation result), the second value to the list
    that AQuA reads in place of it (`extra.aqua.message` or
    `extra.aqua.content`), and the third value to `extra.video_metadata`.
    Other parts, such as reasoning parts, are skipped: the agent step holds
    reasoning in `reasoning_content`. The ATIF field holds text, images of
    the types in `_ATIF_IMAGE_MEDIA_TYPES` and audio of the types in
    `_ATIF_AUDIO_MEDIA_TYPES` only. When any media part has another media
    type, the ATIF field is empty and the AQuA list holds every text and
    media part so no media is lost; AQuA rejects that list unless a part
    needs a `file` part. A content part has no field for video settings, so
    they go to the object that holds the part.

    Args:
        parts: The parts of a message or tool result, in order.

    Returns:
        The ATIF value, the AQuA list and the video settings:
        - Without media: the texts of the text parts joined with a blank
          line (or the empty string when there is no text part), and None.
        - With media of the ATIF types only: the ATIF content parts in part
          order (`{"type": "text", "text": ...}` for text,
          `{"type": "image", "source": {"media_type": ..., "path": ...}}` for
          images, and `{"type": "audio", "source": ...}` for audio), and None.
        - With any other media: the empty string, and every text and media
          part in part order, with each part of an ATIF type as above and
          every other media part as
          `{"type": "file", "source": {"media_type": ..., "path": ...}}`.
        A media path is a `data:` URL for inline media and the URI otherwise.
        The video settings map each part's 0-based index (as a string) in the
        returned part list to its settings, such as `{"4": {"fps": 2}}`; None
        when no part sets them.
    """
    if not any(isinstance(part, MediaPart) for part in parts):
        return (
            _TEXT_SEPARATOR.join(
                part.text for part in parts if isinstance(part, TextPart)
            ),
            None,
            None,
        )
    content_parts: list[dict[str, Any]] = []
    video_metadata: dict[str, dict[str, Any]] = {}
    for part in parts:
        if isinstance(part, TextPart):
            content_parts.append({"type": "text", "text": part.text})
        elif isinstance(part, MediaPart):
            if part.video_metadata is not None:
                video_metadata[str(len(content_parts))] = dict(
                    part.video_metadata
                )
            if part.mime_type in _ATIF_IMAGE_MEDIA_TYPES:
                part_type = "image"
            # ATIF matches audio types after it lowercases and strips them.
            elif part.mime_type.strip().lower() in _ATIF_AUDIO_MEDIA_TYPES:
                part_type = "audio"
            else:
                part_type = "file"
            # RFC 2397 requires URL escaping in the media type: a raw comma
            # would end the media type early in the `data:` URL.
            content_parts.append(
                {
                    "type": part_type,
                    "source": {
                        "media_type": part.mime_type,
                        "path": (
                            "data:"
                            + urllib.parse.quote(part.mime_type, safe="/;=+")
                            + f";base64,{part.data}"
                        )
                        if isinstance(part, BlobPart)
                        else part.uri,
                    },
                }
            )
    if all(part["type"] != "file" for part in content_parts):
        return content_parts, None, video_metadata or None
    return "", content_parts, video_metadata or None


def _format_timestamp(unix_nano: int) -> str:
    """Formats a span start time as an ATIF timestamp.

    Args:
        unix_nano: The time in nanoseconds since the epoch.

    Returns:
        An RFC 3339 UTC string with microseconds, such as
        `2026-01-01T00:00:00.002000Z`.
    """
    moment = _EPOCH + datetime.timedelta(
        microseconds=unix_nano // _NANOS_PER_MICROSECOND
    )
    return moment.strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def _drop_none_values(values: dict[str, Any]) -> dict[str, Any]:
    """Returns `values` without keys whose value is None, preserving order.

    Args:
        values: Key-value pairs in output order.

    Returns:
        A copy of `values` with None-valued entries omitted.
    """
    return {key: value for key, value in values.items() if value is not None}
