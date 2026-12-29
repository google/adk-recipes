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

"""Entry point of the conversion from ADK telemetry to ATIF v1.8.

Wiring::

    TrajectoryTelemetry
        │
        ▼
    telemetry_to_atif()
        │
        ├─► telemetry_to_agent_calls()
        │       ├─► _extract_root_workflow_name()  (agent root or
        │       │                              Workflow root)
        │       ├─► _build_agent_call()      (recursive: the agent call
        │       │                              that a tool ran, and the
        │       │                              sub-agent calls of a
        │       │                              workflow agent)
        │       ├─► _build_workflow_run()    (Workflow root only; recursive:
        │       │                              nested workflows; LLM nodes
        │       │                              via _build_agent_call())
        │       ├─► _check_invocation_errors_are_held()
        │       ├─► _resolve_root_entries_of_trace()  (agent root only:
        │       │                              links transfers and task
        │       │                              calls of each trace)
        │       ├─► _resolve_tool_reruns()   (agent root only: links later
        │       │                              runs of a call)
        │       ├─► _resolve_agent_calls()   (the root entries, or the LLM
        │       │     │                        node runs of a Workflow root)
        │       │     ├─► _list_agent_call_places()  (recursive)
        │       │     ├─► _check_agent_calls_are_supported()
        │       │     ├─► _resolve_session_history()
        │       │     ├─► _check_transfers_name_their_targets()
        │       │     └─► _build_resolved_agent_call()  (recursive)
        │       ├─► workflow_runs: resolve_workflow_runs()  (Workflow root
        │       │     only: invocations, node inputs, resumed results)
        │       │     └─► tool_executions: is_long_running_tool_span()
        │       ├─► model_messages ─► TrajectoryTelemetry.read_payload()
        │       │     has_messages(),
        │       │     extract_input_messages(), extract_output_message(),
        │       │     extract_system_instructions(), extract_tool_definitions()
        │       ├─► tool_executions: is_merged_tools_span(),
        │       │     ends_agent_call(), is_transfer_tool_span(),
        │       │     is_single_turn_agent_tool_span(),
        │       │     is_task_tool_execution(), build_tool_execution(),
        │       │     build_node_execution(), build_task_tool_execution()
        │       ├─► span_attributes: extract_*_attribute(),
        │       │     extract_error_type(), extract_exception_event()
        │       │     (also called by model_messages and tool_executions)
        │       │
        │       ▼
        │   records: root entries: AgentCall ─► ModelCall, ToolExecution
        │            ToolExecution ─► AgentCall; AgentCall ─► sub-agent calls
        │            ToolExecution ─► re-runs (ToolExecution)
        │        or: root runs: WorkflowRun ─► node runs (ToolExecution,
        │            AgentCall, WorkflowRun)
        │
        └─► agent_calls_to_atif()
                │   ├─► _build_workflow_root_trajectory()  (Workflow root)
                │   ├─► _build_user_step()
                │   ├─► _append_steps(), _append_node_run_steps()
                │   │     └─► _build_dispatch_step()
                │   └─► _build_trajectory() ◄─► _build_subagent_trajectory()
                │         (recursive: each agent call outside the root
                │          trajectory and each nested workflow run that a
                │          step references)
                ▼
            ATIF v1.8 document
"""

from __future__ import annotations

from typing import Any

from adk_otel_aqua.agent_calls_to_atif import agent_calls_to_atif
from adk_otel_aqua.telemetry import TrajectoryTelemetry
from adk_otel_aqua.telemetry_to_agent_calls import telemetry_to_agent_calls


def telemetry_to_atif(telemetry: TrajectoryTelemetry) -> dict[str, Any]:
    """Converts the telemetry of one trajectory to an ATIF v1.8 document.

    Args:
        telemetry: The spans, logs, and payload reader of the trajectory.

    Returns:
        The complete ATIF v1.8 document as a JSON-serializable dict.

    Raises:
        TrajectoryNotConvertible: The telemetry holds no content; data is lost
            (a trace lacks a single topmost span, a span dropped data, or an
            attribute is truncated); or the telemetry has an unsupported shape.
            The message states the reason and, when known, the span id. See
            `telemetry_to_agent_calls` for the full set of conditions.
    """
    return agent_calls_to_atif(telemetry_to_agent_calls(telemetry))
