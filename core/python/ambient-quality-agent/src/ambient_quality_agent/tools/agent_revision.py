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

"""Observed agent configurations recovered from eval cases.

`AgentRevisionCache` provides tools and system instructions for each agent in an
evaluation case as per-agent (instruction, toolset) pairs.
`build_atif_revisions` builds the same pairs from an ATIF document, from each
trajectory's `agent` object and system steps.

`resolve_latest_revision` resolves the newest revision identifier from records
carrying a single revision.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any

from aqua_atif import (
    AQUA_KEY,
    HolderKind,
    list_holders,
    resolve_agent_revision,
)
from pydantic import BaseModel, Field

if TYPE_CHECKING:
    from collections.abc import Iterable

    from google.genai.types import FunctionDeclaration


UNRECORDED_PARAMETERS = "<PARAMETERS_UNKNOWN>"
"""Prompt marker substituted when `ToolDefinition.parameters` is None, so a tool
without a recorded schema is not read as taking no arguments."""


class ToolDefinition(BaseModel):
    """Tool schema definition extracted from agent telemetry."""

    name: str
    """Unique function name of the tool."""

    parameters: list[str] | None = None
    """Sorted parameter names extracted from declaration schema or OpenAPI definitions.

    None when the telemetry recorded no schema, so the argument names are
    unknown rather than empty.
    """

    description: str = ""
    """Tool function description extracted from telemetry."""


class AgentRevision(BaseModel):
    """Static configuration (system instruction and toolset) for an agent deployment.

    An empty ``revision_id`` denotes the default unnamed deployment revision.
    """

    agent_id: str
    """The identifier of the root agent or subagent."""

    revision_id: str = ""
    """Deployment revision identifier; empty string denotes the default unnamed revision."""

    instruction: str = ""
    """Agent system instruction extracted from AgentConfig."""

    tools: list[ToolDefinition] = Field(default_factory=list)
    """Tools declared for this agent, preserving per-agent definitions for shared tool names."""


class AgentRevisionCache:
    """Interns `AgentRevision` instances by full serialized configuration.

    Identifiers alone cannot separate configurations: unversioned agents carry
    an empty ``revision_id``, while instructions and toolsets can vary per
    session (such as dynamically filtered tools, per-tenant subsets, or
    request-scoped MCP and A2A toolsets). Interning by full configuration ensures
    each session is evaluated against its exact runtime state while identical
    sessions share a single instance.
    """

    def __init__(self) -> None:
        self._interned: dict[str, AgentRevision] = {}

    def build_revisions(
        self, eval_case: Any, revision_id: str = ""
    ) -> list[AgentRevision]:
        """Returns `AgentRevision` records for all agents in an eval case.

        Identical configurations share a cached instance (treated as read-only)
        to reduce memory footprint across similar sessions. Thread-safe: concurrent
        misses converge on one shared instance.

        Args:
            eval_case: Evaluation case containing telemetry agent data. Cases
                without agent data return an empty list.
            revision_id: Deployment revision identifier.

        Returns:
            List of `AgentRevision` records sorted by `agent_id`. Agents without
            declared tools receive an empty `tools` list.
        """
        agent_data = getattr(eval_case, "agent_data", None)
        agents = (
            (getattr(agent_data, "agents", None) or {}) if agent_data else {}
        )
        revisions: list[AgentRevision] = []
        for agent_id in sorted(agents):
            revision = _build_agent_revision(
                agent_id, agents[agent_id], revision_id
            )
            # Keys on all serialized fields to prevent collisions across schema changes.
            revisions.append(
                self._interned.setdefault(revision.model_dump_json(), revision)
            )
        return revisions

    def intern_revisions(
        self, revisions: Iterable[AgentRevision]
    ) -> list[AgentRevision]:
        """Returns the cached instance of each revision, caching new ones.

        Args:
            revisions: Revisions built elsewhere, such as by
                `build_atif_revisions`.

        Returns:
            The cached instances, in the order given.
        """
        return [
            self._interned.setdefault(revision.model_dump_json(), revision)
            for revision in revisions
        ]


def build_atif_revisions(
    document: Mapping[str, Any], revision_id: str = ""
) -> list[AgentRevision]:
    """Builds an `AgentRevision` for each agent in an ATIF document.

    Each trajectory, the root and every embedded subagent, gives one: its
    `agent.name`, the text of the system steps before its first agent step,
    and its `agent.tool_definitions`. Trajectories with the same agent and
    configuration give one revision.

    Args:
        document: The root trajectory, as the session reviewer reads it
            (`aqua_atif.build_reviewer_document`).
        revision_id: Deployment revision identifier of the root's agent.

    Returns:
        The revisions sorted by `agent_id`. A subagent's `revision_id` is its
        own (`aqua_atif.resolve_agent_revision`), empty when it has none.
    """
    revisions: dict[str, AgentRevision] = {}
    for holder in list_holders(document):
        if holder.kind == HolderKind.TRAJECTORY:
            revision = _build_atif_agent_revision(
                holder.value,
                resolve_agent_revision(holder.value) or ""
                if holder.path
                else revision_id,
            )
            revisions.setdefault(revision.model_dump_json(), revision)
    return sorted(revisions.values(), key=lambda revision: revision.agent_id)


def build_atif_finding_revision_ids(
    stored: Mapping[str, Any], revision_id: str
) -> dict[str, str]:
    """Maps each agent of an ATIF document to the revision its findings carry.

    A finding names its agent, not its trajectory, so the agent name selects
    the trajectory. The root keeps `revision_id` under its name — even if an
    embedded subagent reuses `root_name` with a different `agent.version`, so
    root findings do not lose their deployment revision. A subagent's own
    distinct name maps to its revision; when subagents of that name disagree,
    it maps to an empty revision, since the finding cannot be placed.

    Args:
        stored: The stored document.
        revision_id: Deployment revision identifier of the root's agent.

    Returns:
        Revision by agent name; an empty string for an agent with no revision.
        A subagent without a name is left out, so a finding that names no
        agent keeps the root's revision.
    """
    root_name = _extract_agent_name(stored)
    found: dict[str, set[str]] = {}
    for holder in list_holders(stored):
        name = _extract_agent_name(holder.value)
        if holder.kind == HolderKind.TRAJECTORY and name not in ("", root_name):
            found.setdefault(name, set()).add(
                resolve_agent_revision(holder.value) or ""
            )
    revision_ids = {
        name: next(iter(revisions)) if len(revisions) == 1 else ""
        for name, revisions in found.items()
    }
    revision_ids[root_name] = revision_id
    return revision_ids


def _extract_agent_name(trajectory: Mapping[str, Any]) -> str:
    """Extracts a trajectory's `agent.name`.

    Args:
        trajectory: An ATIF trajectory object.

    Returns:
        The name, empty when absent.
    """
    agent = trajectory.get("agent")
    return str(agent.get("name") or "") if isinstance(agent, Mapping) else ""


def _build_atif_agent_revision(
    trajectory: Mapping[str, Any], revision_id: str
) -> AgentRevision:
    """Builds the `AgentRevision` of one ATIF trajectory's agent.

    Args:
        trajectory: An ATIF trajectory object.
        revision_id: Deployment revision identifier.

    Returns:
        The agent's revision.
    """
    agent = trajectory.get("agent")
    agent = agent if isinstance(agent, Mapping) else {}
    instructions: list[str] = []
    steps = trajectory.get("steps")
    for step in steps if isinstance(steps, list) else ():
        if not isinstance(step, Mapping) or step.get("source") == "agent":
            break
        if step.get("source") == "system":
            message = step.get("message")
            if not message:
                extra = step.get("extra")
                aqua = (
                    extra.get(AQUA_KEY) if isinstance(extra, Mapping) else None
                )
                if isinstance(aqua, Mapping) and "message" in aqua:
                    message = aqua["message"]
            text = _extract_atif_text(message)
            if text:
                instructions.append(text)
    definitions = agent.get("tool_definitions")
    return AgentRevision(
        agent_id=str(agent.get("name") or ""),
        revision_id=revision_id,
        instruction="\n\n".join(instructions),
        tools=[
            tool
            for tool in (
                _atif_definition_to_tool_definition(definition)
                for definition in (
                    definitions if isinstance(definitions, list) else ()
                )
            )
            if tool is not None
        ],
    )


def _extract_atif_text(message: Any) -> str:
    """Extracts the text of an ATIF step message.

    Args:
        message: A string, or a list of content parts.

    Returns:
        The string, or the text parts joined by newlines; other parts are
        left out.
    """
    if isinstance(message, str):
        return message
    if not isinstance(message, list):
        return ""
    return "\n".join(
        str(part.get("text") or "")
        for part in message
        if isinstance(part, Mapping) and part.get("type") == "text"
    )


def _atif_definition_to_tool_definition(
    definition: Any,
) -> ToolDefinition | None:
    """Converts one entry of an ATIF agent's `tool_definitions`.

    ATIF leaves the entry's shape to the producer. The OpenAI form
    (``{"type": "function", "function": {"name", "description",
    "parameters"}}``) and a flat ``{"name", "description", "parameters"}`` or
    ``{..., "input_schema"}`` form are read.

    Args:
        definition: The entry.

    Returns:
        The tool, with parameters None when no schema is recorded; None for an
        entry without a name.
    """
    if not isinstance(definition, Mapping):
        return None
    function = definition.get("function")
    if isinstance(function, Mapping):
        definition = function
    name = definition.get("name")
    if not isinstance(name, str) or not name:
        return None
    schema = definition.get("parameters")
    if schema is None:
        schema = definition.get("input_schema")
    parameters: list[str] | None = None
    if isinstance(schema, Mapping):
        properties = schema.get("properties")
        parameters = (
            sorted(str(key) for key in properties)
            if isinstance(properties, Mapping)
            else []
        )
    description = definition.get("description")
    return ToolDefinition(
        name=name,
        parameters=parameters,
        description=description.strip() if isinstance(description, str) else "",
    )


def _build_agent_revision(
    agent_id: str, agent_config: Any, revision_id: str
) -> AgentRevision:
    """Constructs an AgentRevision from an agent configuration.

    Args:
        agent_id: Root agent or subagent identifier.
        agent_config: Agent configuration containing instructions and tools.
        revision_id: Deployment revision identifier.

    Returns:
        The constructed AgentRevision instance.
    """
    return AgentRevision(
        agent_id=agent_id,
        revision_id=revision_id,
        instruction=str(getattr(agent_config, "instruction", "") or ""),
        tools=[
            _declaration_to_tool_definition(declaration)
            for declaration in _flatten_tools(
                getattr(agent_config, "tools", None)
            )
            if declaration.name
        ],
    )


def resolve_latest_revision(revision_ids: Iterable[str]) -> str:
    """Resolves the newest revision identifier from a collection of revision IDs.

    Resolution order:
    1. Filter out empty IDs, which denote unnamed revisions that never outrank named ones.
    2. Compare candidates numerically as integers to identify the newest build.
    3. Fall back to lexicographical comparison if any revision candidate is non-numeric.

    Args:
        revision_ids: Collection of revision identifier strings.

    Returns:
        The newest revision identifier, or an empty string if no named revision exists.
    """
    named = [revision_id for revision_id in revision_ids if revision_id]
    if not named:
        return ""
    try:
        return max(named, key=int)
    except ValueError:
        return max(named)


def _flatten_tools(tools: Any) -> Iterable[FunctionDeclaration]:
    """Yields function declarations extracted from tool objects.

    Args:
        tools: Sequence of tool objects.

    Yields:
        FunctionDeclaration objects defined on each tool.
    """
    for tool in tools or []:
        yield from getattr(tool, "function_declarations", None) or []


def _declaration_to_tool_definition(
    declaration: FunctionDeclaration,
) -> ToolDefinition:
    """Converts a FunctionDeclaration into a ToolDefinition.

    Args:
        declaration: Tool declaration containing schema details.

    Returns:
        A ToolDefinition with sorted parameter names, or None parameters when
        the declaration has no schema, and a stripped description.
    """
    parameter_names = _extract_parameter_names(declaration)
    return ToolDefinition(
        name=str(declaration.name),
        parameters=(
            sorted(parameter_names) if parameter_names is not None else None
        ),
        description=(declaration.description or "").strip(),
    )


def _extract_parameter_names(
    declaration: FunctionDeclaration,
) -> set[str] | None:
    """Extracts parameter property names from declaration schema or parameters object.

    Args:
        declaration: Function declaration containing schema definitions.

    Returns:
        Set of extracted parameter property names, empty for a schema without
        properties. None when the declaration carries no schema at all, as for
        a tool recorded by name only.
    """
    schema = getattr(declaration, "parameters_json_schema", None)
    if isinstance(schema, Mapping):
        properties = schema.get("properties")
        if isinstance(properties, Mapping):
            return {str(key) for key in properties}
    parameters = getattr(declaration, "parameters", None)
    properties = getattr(parameters, "properties", None)
    if isinstance(properties, Mapping):
        return {str(key) for key in properties}
    if schema is None and parameters is None:
        return None
    return set()
