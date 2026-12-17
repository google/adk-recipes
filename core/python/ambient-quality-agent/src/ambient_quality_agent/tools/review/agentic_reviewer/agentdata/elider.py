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

"""Elides `AgentData` trajectory JSON for the reviewer's initial message.

`render_elided_agent_data` writes the trajectory JSON with one agent and one
event per line, replacing large values with stubs and repeated texts with
`$same_as` pointers using the shared limits and helpers in `elided_trajectory`.

Wiring::

    render_elided_agent_data()
        ──► _AgentDataElider ──► elided_trajectory: build_stub(),
                                 elide_value(), TextDeduplicator
"""

from __future__ import annotations

import json
import os
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.review.agentic_reviewer import (
    elided_trajectory,
)
from ambient_quality_agent.tools.review.agentic_reviewer.agentdata.trajectory import (
    has_tool_schema,
)

if TYPE_CHECKING:
    from collections.abc import Collection


def render_elided_agent_data(
    trajectory_json: dict[str, Any],
    *,
    count_string_lines: bool = False,
    readable_links: Collection[str] = (),
) -> str:
    """Render `trajectory_json` as valid JSON with one agent and one event per line.

    Large values are replaced with stubs (see `_AgentDataElider`).

    Args:
        trajectory_json: Trajectory JSON built by `build_trajectory_json`.
        count_string_lines: Whether a string stub also gives the number of
            lines that the `read` tool shows for the string.
        readable_links: The ``file_uri`` links of files the reviewer can ask
            about. A ``file_data`` with one of them is shown in full, because
            the reviewer must copy the link exactly.

    Returns:
        Formatted JSON string without a trailing newline.
    """
    elider = _AgentDataElider(
        trajectory_json,
        count_string_lines=count_string_lines,
        readable_links=readable_links,
    )
    agents = [
        json.dumps(elider.elide_agent(agent), ensure_ascii=False)
        for agent in trajectory_json.get("agents") or []
    ]
    lines = ['{"agents": [']
    lines += elided_trajectory.format_json_lines(agents, indent=" ")
    lines += ["],", '"turns": [']
    turns = list(trajectory_json.get("turns") or [])
    for turn_number, turn in enumerate(turns):
        header = "".join(
            f"{json.dumps(key)}: "
            f"{json.dumps(elider.elide_other(value), ensure_ascii=False)}, "
            for key, value in turn.items()
            if key != "events"
        )
        lines.append(f' {{{header}"events": [')
        events = [
            json.dumps(elider.elide_event(event), ensure_ascii=False)
            for event in turn.get("events") or []
        ]
        lines += elided_trajectory.format_json_lines(events, indent="  ")
        lines.append(" ]}" + ("," if turn_number < len(turns) - 1 else ""))
    lines.append("]}")
    return "\n".join(lines)


class _AgentDataElider:
    """Elides large values in an `AgentData` trajectory JSON and deduplicates texts."""

    def __init__(
        self,
        trajectory_json: dict[str, Any],
        *,
        count_string_lines: bool,
        readable_links: Collection[str] = (),
    ) -> None:
        """Initialize the elider for `trajectory_json`.

        Args:
            trajectory_json: Trajectory JSON built by `build_trajectory_json`.
            count_string_lines: Whether string stubs give `read` line counts.
            readable_links: Links whose ``file_data`` is never elided.
        """
        self._count_string_lines = count_string_lines
        self._readable_links = frozenset(readable_links)
        self._block_instructions = {
            str(agent.get("agent_id") or ""): str(
                agent.get("instruction") or ""
            )
            for agent in trajectory_json.get("agents") or []
        }
        self._deduplicator = elided_trajectory.TextDeduplicator()

    def elide_agent(self, agent: dict[str, Any]) -> dict[str, Any]:
        """Elide an agent entry.

        Args:
            agent: Agent dict from the trajectory JSON.

        Returns:
            Agent dict with long instructions replaced by a stub and outline,
            and tools elided via `_elide_tool`.
        """
        elided: dict[str, Any] = {}
        instruction = agent.get("instruction")
        is_long = (
            isinstance(instruction, str)
            and len(instruction) > elided_trajectory.INLINE_INSTRUCTION_CHARS
        )
        for key, value in agent.items():
            if key == "agent_id":
                elided[key] = value
            elif key == "instruction":
                elided[key] = (
                    elided_trajectory.build_stub(
                        value, count_string_lines=self._count_string_lines
                    )
                    if is_long
                    else value
                )
            elif key == "instruction_outline":
                if is_long:
                    elided[key] = value
            elif key == "tools":
                elided[key] = [self._elide_tool(tool) for tool in value or []]
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_tool(self, tool: Any) -> Any:
        """Elide an entry from an agent's tool list.

        Args:
            tool: Tool name or declaration dict.

        Returns:
            Tool name when no schema is recorded; full ``name``,
            ``description``, and ``parameters`` dict when within
            `elided_trajectory.INLINE_TOOL_CHARS`; otherwise
            ``{"name": ..., "$elided": ...}``.
        """
        if not isinstance(tool, dict):
            return tool
        if not has_tool_schema(tool):
            return tool.get("name")
        declaration = {
            key: tool[key]
            for key in ("name", "description", "parameters")
            if key in tool
        }
        size = len(elided_trajectory.format_compact_json(declaration))
        if size <= elided_trajectory.INLINE_TOOL_CHARS:
            return declaration
        return {"name": tool.get("name"), "$elided": f"object, {size} chars"}

    def elide_event(self, event: dict[str, Any]) -> dict[str, Any]:
        """Elide an event entry.

        Args:
            event: Event dict from the trajectory JSON.

        Returns:
            Event dict with content parts, active tools, and state delta elided.
        """
        author = str(event.get("author") or "")
        event_id = str(event.get("event_id") or "")
        elided: dict[str, Any] = {}
        for key, value in event.items():
            if key in ("event_id", "author"):
                elided[key] = value
            elif key == "content" and isinstance(value, dict):
                elided[key] = self._elide_content(value, author, event_id)
            elif key == "active_tools":
                elided[key] = _list_active_tool_names(value)
            elif key == "state_delta" and isinstance(value, dict):
                elided[key] = self._elide_state_delta(value, author)
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_content(
        self, content: dict[str, Any], author: str, event_id: str
    ) -> dict[str, Any]:
        """Elide an event's content dict.

        Args:
            content: Event content dict.
            author: Event author.
            event_id: Event identifier (``tN.eM``).

        Returns:
            Content dict with ``role`` preserved and ``parts`` elided.
        """
        elided: dict[str, Any] = {}
        for key, value in elided_trajectory.order_keys(content, "role"):
            if key == "role":
                elided[key] = value
            elif key == "parts" and isinstance(value, list):
                elided[key] = [
                    self._elide_part(part, author, event_id)
                    if isinstance(part, dict)
                    else self.elide_other(part)
                    for part in value
                ]
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_part(
        self, part: dict[str, Any], author: str, event_id: str
    ) -> dict[str, Any]:
        """Elide a single content part.

        Args:
            part: Content part dict.
            author: Event author.
            event_id: Event identifier (``tN.eM``).

        Returns:
            Part dict with fields elided according to their type.
        """
        text = part.get("text")
        is_thought = bool(part.get("thought"))
        repeat_of = (
            self._deduplicator.resolve_reference(
                text, is_agent=author != "user", reference=event_id
            )
            if isinstance(text, str) and not is_thought
            else None
        )
        elided: dict[str, Any] = {}
        for key, value in part.items():
            if key == "text" and isinstance(value, str):
                if is_thought:
                    elided[key] = (
                        value
                        if len(value) <= elided_trajectory.INLINE_THOUGHT_CHARS
                        else elided_trajectory.build_stub(
                            value, count_string_lines=self._count_string_lines
                        )
                    )
                elif repeat_of is not None:
                    elided[key] = {"$same_as": repeat_of}
                elif "text_json" in part:
                    elided[key] = elided_trajectory.build_stub(
                        value, count_string_lines=self._count_string_lines
                    )
                else:
                    elided[key] = value
            elif key == "text_json":
                if repeat_of is None:
                    elided[key] = value
            elif key in ("thought", "text_wrapper"):
                elided[key] = value
            elif key == "thought_signature":
                # Opaque model API token; carries no session evidence.
                elided[key] = elided_trajectory.build_stub(
                    value, count_string_lines=self._count_string_lines
                )
            elif key == "file_data":
                elided[key] = self._elide_file_data(value)
            elif key == "function_call" and isinstance(value, dict):
                elided[key] = self._elide_call(value)
            elif key == "function_response" and isinstance(value, dict):
                elided[key] = {
                    name: self._elide_function_response_item(name, item)
                    for name, item in elided_trajectory.order_keys(
                        value, "name"
                    )
                }
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_function_response_item(self, name: str, item: Any) -> Any:
        """Elide one field of a ``function_response`` dict.

        A ``parts`` list with at least one ``file_data`` that links a readable
        file is elided entry by entry, so a large part does not hide that link.
        Any other ``parts`` list goes through `elide_other` as a whole.

        Args:
            name: Field name.
            item: Field value.

        Returns:
            The elided value.
        """
        if name == "response":
            return elided_trajectory.elide_value(
                item,
                elided_trajectory.INLINE_RESULT_CHARS,
                count_string_lines=self._count_string_lines,
            )
        if (
            name == "parts"
            and isinstance(item, list)
            and any(
                isinstance(n, dict)
                and self._is_readable_file_data(n.get("file_data"))
                for n in item
            )
        ):
            return [self._elide_nested_part(nested) for nested in item]
        return self.elide_other(item)

    def _elide_nested_part(self, nested: Any) -> Any:
        """Elide an entry of ``function_response.parts``.

        Args:
            nested: The entry.

        Returns:
            `nested` with its ``file_data`` elided by `_elide_file_data` and
            other fields by `elide_other`.
        """
        if not isinstance(nested, dict):
            return self.elide_other(nested)
        return {
            key: (
                self._elide_file_data(value)
                if key == "file_data"
                else self.elide_other(value)
            )
            for key, value in nested.items()
        }

    def _elide_file_data(self, file_data: Any) -> Any:
        """Elide a ``file_data`` value unless it links a readable file.

        Args:
            file_data: A ``file_data`` dict.

        Returns:
            `file_data` itself when its ``file_uri`` is in `readable_links`,
            else what `elide_other` returns, so a huge ``data:`` URI becomes a
            stub.
        """
        if self._is_readable_file_data(file_data):
            return file_data
        return self.elide_other(file_data)

    def _is_readable_file_data(self, file_data: Any) -> bool:
        """Whether a ``file_data`` value links a readable file.

        Args:
            file_data: A ``file_data`` value of any type.

        Returns:
            True if it is a dict whose ``file_uri`` is in `readable_links`.
        """
        file_uri = (
            file_data.get("file_uri") if isinstance(file_data, dict) else None
        )
        return isinstance(file_uri, str) and file_uri in self._readable_links

    def _elide_call(self, call: dict[str, Any]) -> dict[str, Any]:
        """Elide a function call dict.

        Args:
            call: ``function_call`` dict.

        Returns:
            Function call dict with ``args`` kept in full up to
            `elided_trajectory.INLINE_ARGS_CHARS` of compact JSON or stubbed.
        """
        elided: dict[str, Any] = {}
        for key, value in elided_trajectory.order_keys(call, "name"):
            if key == "args":
                elided[key] = elided_trajectory.elide_value(
                    value,
                    elided_trajectory.INLINE_ARGS_CHARS,
                    count_string_lines=self._count_string_lines,
                )
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_state_delta(
        self, state_delta: dict[str, Any], author: str
    ) -> dict[str, Any]:
        """Elide an event's ``state_delta`` dict.

        Args:
            state_delta: Event state delta.
            author: Event author.

        Returns:
            State delta with ``system_instruction`` replaced by a stub that
            includes the length of the prefix shared with `author`'s block
            instruction.
        """
        elided: dict[str, Any] = {}
        for key, value in state_delta.items():
            if key == "system_instruction" and isinstance(value, str):
                elided[key] = {
                    **elided_trajectory.build_stub(
                        value, count_string_lines=self._count_string_lines
                    ),
                    "prefix_shared_with_block_instruction": len(
                        os.path.commonprefix(
                            [self._block_instructions.get(author, ""), value]
                        )
                    ),
                }
            else:
                elided[key] = self.elide_other(value)
        return elided

    def elide_other(self, value: Any) -> Any:
        """Elide a fallback value not covered by a specific rule.

        Args:
            value: Arbitrary JSON-serializable value.

        Returns:
            `value` in full when within `elided_trajectory.INLINE_OTHER_CHARS`
            of compact JSON, else a stub.
        """
        return elided_trajectory.elide_value(
            value,
            elided_trajectory.INLINE_OTHER_CHARS,
            count_string_lines=self._count_string_lines,
        )


def _list_active_tool_names(active_tools: Any) -> list[str]:
    """List the function names an event's ``active_tools`` declares.

    Args:
        active_tools: Serialized ``active_tools`` value: a list of tools, each
            with ``function_declarations``.

    Returns:
        Declared function names.
    """
    names: list[str] = []
    for tool in active_tools or []:
        if not isinstance(tool, dict):
            continue
        for declaration in tool.get("function_declarations") or []:
            if isinstance(declaration, dict) and declaration.get("name"):
                names.append(str(declaration["name"]))
    return names
