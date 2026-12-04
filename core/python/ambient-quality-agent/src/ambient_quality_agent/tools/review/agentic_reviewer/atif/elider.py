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

"""Elides ATIF documents for the reviewer's initial message and examples.

`render_elided_atif` formats an ATIF reviewer document with one step per line,
replacing large values with stubs and repeated texts with `$same_as` pointers
using the shared limits and helpers in `elided_trajectory`.
`list_elided_atif_steps` returns the elided root steps for insight verification.

Wiring::

    render_elided_atif() ──► _render_atif_trajectory()
                               ──► _AtifElider ──► elided_trajectory:
                                                     build_stub(),
                                                     elide_value(),
                                                     TextDeduplicator,
                                                     build_instruction_outline()
    list_elided_atif_steps() ──► _AtifElider.elide_step()
"""

from __future__ import annotations

import json
from typing import Any

from ambient_quality_agent.tools.review.agentic_reviewer import (
    elided_trajectory,
)
from aqua_atif import AQUA_KEY


def render_elided_atif(
    document: dict[str, Any], *, count_string_lines: bool = False
) -> str:
    """Render an ATIF document as valid JSON with one step per line.

    Each trajectory's other keys share its first line. Embedded subagents
    follow the same shape, nested under `subagent_trajectories`.

    Args:
        document: The reviewer's document (`aqua_atif.build_reviewer_document`).
        count_string_lines: Whether a string stub includes `read` line counts
            and an instruction outline includes `read` line numbers.

    Returns:
        Formatted JSON string without a trailing newline.
    """
    elider = _AtifElider(count_string_lines=count_string_lines)
    return "\n".join(_render_atif_trajectory(elider, document, "", ""))


def list_elided_atif_steps(document: dict[str, Any]) -> list[dict[str, Any]]:
    """List the root steps of an ATIF document as the first message shows them.

    A finding's example holds these while verification reads them, so what
    the verifier reads is bounded the way the reviewer's first message is: a
    large tool result, argument, reasoning or instruction is a stub. Insight
    correlation stores the example without them. Embedded subagents are left
    out.

    Args:
        document: The reviewer's document (`aqua_atif.build_reviewer_document`).

    Returns:
        The elided root steps.
    """
    elider = _AtifElider()
    steps = document.get("steps")
    return [
        elider.elide_step(step, f".steps[{number}]")
        for number, step in enumerate(steps if isinstance(steps, list) else ())
        if isinstance(step, dict)
    ]


def _render_atif_trajectory(
    elider: _AtifElider, trajectory: dict[str, Any], path: str, indent: str
) -> list[str]:
    """Render one ATIF trajectory and its embedded subagents as lines.

    Args:
        elider: The elider shared by the whole document.
        trajectory: The trajectory object.
        path: jq path of the trajectory; empty for the root.
        indent: Leading indentation of its first and last line.

    Returns:
        The lines, which together are one JSON object.
    """
    steps = trajectory.get("steps")
    subagents = trajectory.get("subagent_trajectories")
    nested = {
        key
        for key, value in (
            ("steps", steps),
            ("subagent_trajectories", subagents),
        )
        if isinstance(value, list)
    }
    header = [
        f"{json.dumps(key)}: "
        f"{json.dumps(elider.elide_header(key, value), ensure_ascii=False)}"
        for key, value in trajectory.items()
        if key not in nested
    ]
    lines = [indent + "{" + ", ".join([*header, '"steps": ['])]
    lines += elided_trajectory.format_json_lines(
        [
            json.dumps(
                elider.elide_step(step, f"{path}.steps[{number}]"),
                ensure_ascii=False,
            )
            if isinstance(step, dict)
            else json.dumps(elider.elide_other(step), ensure_ascii=False)
            for number, step in enumerate(steps or [])
        ],
        indent=indent + " ",
    )
    if not subagents or not isinstance(subagents, list):
        lines.append(f"{indent}]}}")
        return lines
    lines.append(f'{indent}], "subagent_trajectories": [')
    for number, subagent in enumerate(subagents):
        child_path = f"{path}.subagent_trajectories[{number}]"
        child = (
            _render_atif_trajectory(elider, subagent, child_path, indent + " ")
            if isinstance(subagent, dict)
            else [
                indent
                + " "
                + json.dumps(elider.elide_other(subagent), ensure_ascii=False)
            ]
        )
        if number < len(subagents) - 1:
            child[-1] += ","
        lines += child
    lines.append(f"{indent}]}}")
    return lines


class _AtifElider:
    """Elides large values in an ATIF document and deduplicates repeated texts.

    The limits are those of `elided_trajectory`, matched by role: a system
    step's text is an instruction, `reasoning_content` a thought, a call's
    `arguments` its arguments, a result's `content` a tool result, and an entry
    of `agent.tool_definitions` a tool declaration.
    """

    def __init__(self, *, count_string_lines: bool = False) -> None:
        """Initialize the elider for one document.

        Args:
            count_string_lines: Whether string stubs include `read` line counts
                and instruction outlines include `read` line numbers.
        """
        self._count_string_lines = count_string_lines
        self._deduplicator = elided_trajectory.TextDeduplicator()

    def elide_header(self, key: str, value: Any) -> Any:
        """Elide one key of a trajectory other than its steps and subagents.

        Args:
            key: The key.
            value: Its value.

        Returns:
            The `agent` object with its tool definitions elided one by one, or
            any other value elided by `elide_other`.
        """
        if key == "agent" and isinstance(value, dict):
            return {
                name: (
                    [self._elide_tool(tool) for tool in item]
                    if name == "tool_definitions" and isinstance(item, list)
                    else self.elide_extra(item)
                    if name == "extra"
                    else self.elide_other(item)
                )
                for name, item in value.items()
            }
        if key == "final_metrics" and isinstance(value, dict):
            return self._elide_holder_with_extra(value)
        if key == "extra":
            return self.elide_extra(value)
        return self.elide_other(value)

    def _elide_holder_with_extra(self, holder: dict[str, Any]) -> Any:
        """Elide a secondary ATIF holder while keeping `extra.aqua` visible.

        Args:
            holder: A `metrics`, `final_metrics`, or `subagent_trajectory_ref`
                object.

        Returns:
            `holder` in full within `elided_trajectory.INLINE_OTHER_CHARS`, a
            stub when over the cap with no `extra`, or each field elided with
            `extra` passed through `elide_extra`.
        """
        if (
            len(elided_trajectory.format_compact_json(holder))
            <= elided_trajectory.INLINE_OTHER_CHARS
        ):
            return holder
        if "extra" not in holder:
            return elided_trajectory.build_stub(
                holder, count_string_lines=self._count_string_lines
            )
        return {
            key: (
                self.elide_extra(value)
                if key == "extra"
                else self.elide_other(value)
            )
            for key, value in holder.items()
        }

    def elide_extra(
        self,
        extra: Any,
        *,
        step_source: Any = None,
        step_path: str | None = None,
        is_result: bool = False,
    ) -> Any:
        """Elide an object's `extra`, always showing AQuA's `extra.aqua`.

        The rules point at `extra.aqua.missing` and `extra.aqua.error`, so a
        large producer key next to them must not hide them in one stub.
        Bridge parts in `extra.aqua.message` and `extra.aqua.content` are
        elided like native step messages and result contents.

        Args:
            extra: The `extra` value.
            step_source: Step `source` when eliding a step's `extra`.
            step_path: Step jq path when eliding a step's `extra`.
            is_result: True when eliding an observation result's `extra`.

        Returns:
            The producer's keys elided as one value by `elide_other`, with
            `aqua` beside them: its marker paths in full, each field of its
            error elided by `elide_other`, and any bridge `message` / `content`
            parts elided by their native rules.
        """
        if not isinstance(extra, dict) or AQUA_KEY not in extra:
            return self.elide_other(extra)
        producer = {
            key: value for key, value in extra.items() if key != AQUA_KEY
        }
        elided = self.elide_other(producer) if producer else {}
        aqua = extra[AQUA_KEY]
        if isinstance(aqua, dict):
            aqua = {
                key: (
                    {
                        name: self.elide_other(item)
                        for name, item in value.items()
                    }
                    if key == "error" and isinstance(value, dict)
                    else self.elide_other(value)
                    if key == "error"
                    else self._elide_message(
                        value, step_source, f"{step_path}.extra.aqua.message"
                    )
                    if key == "message" and step_path is not None
                    else elided_trajectory.elide_value(
                        value,
                        elided_trajectory.INLINE_RESULT_CHARS,
                        count_string_lines=self._count_string_lines,
                    )
                    if key == "content" and is_result
                    else value
                )
                for key, value in aqua.items()
            }
        return {**elided, AQUA_KEY: aqua}

    def _elide_tool(self, tool: Any) -> Any:
        """Elide an entry of `agent.tool_definitions`.

        Args:
            tool: The entry.

        Returns:
            The entry in full within `elided_trajectory.INLINE_TOOL_CHARS` of
            compact JSON, otherwise ``{"name": ..., "$elided": ...}``.
        """
        size = len(elided_trajectory.format_compact_json(tool))
        if size <= elided_trajectory.INLINE_TOOL_CHARS:
            return tool
        function = tool.get("function") if isinstance(tool, dict) else None
        name = (
            function.get("name")
            if isinstance(function, dict)
            else tool.get("name")
            if isinstance(tool, dict)
            else None
        )
        return {"name": name, "$elided": f"object, {size} chars"}

    def elide_step(self, step: dict[str, Any], path: str) -> dict[str, Any]:
        """Elide one step.

        Args:
            step: The step object.
            path: jq path of the step.

        Returns:
            The step with its message, reasoning, calls and results elided.
        """
        source = step.get("source")
        elided: dict[str, Any] = {}
        for key, value in step.items():
            if key == "message":
                elided[key] = self._elide_message(
                    value, source, f"{path}.message"
                )
            elif key == "reasoning_content" and isinstance(value, str):
                elided[key] = (
                    value
                    if len(value) <= elided_trajectory.INLINE_THOUGHT_CHARS
                    else elided_trajectory.build_stub(
                        value, count_string_lines=self._count_string_lines
                    )
                )
            elif key == "tool_calls" and isinstance(value, list):
                elided[key] = [
                    self._elide_call(call)
                    if isinstance(call, dict)
                    else self.elide_other(call)
                    for call in value
                ]
            elif key == "observation" and isinstance(value, dict):
                elided[key] = self._elide_observation(value)
            elif key == "metrics" and isinstance(value, dict):
                elided[key] = self._elide_holder_with_extra(value)
            elif key in ("step_id", "source"):
                elided[key] = value
            elif key == "extra":
                elided[key] = self.elide_extra(
                    value, step_source=source, step_path=path
                )
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_message(self, message: Any, source: Any, path: str) -> Any:
        """Elide a step's `message`.

        Args:
            message: A string or a list of content parts.
            source: The step's `source`.
            path: jq path of the message.

        Returns:
            The message with its texts elided by `_elide_text`.
        """
        if isinstance(message, str):
            return self._elide_text(message, source, path)
        if not isinstance(message, list):
            return self.elide_other(message)
        parts: list[Any] = []
        for number, part in enumerate(message):
            if isinstance(part, dict) and isinstance(part.get("text"), str):
                parts.append(
                    {
                        key: (
                            self._elide_text(
                                value, source, f"{path}[{number}].text"
                            )
                            if key == "text"
                            else self.elide_other(value)
                        )
                        for key, value in part.items()
                    }
                )
            else:
                parts.append(self.elide_other(part))
        return parts

    def _elide_text(self, text: str, source: Any, path: str) -> Any:
        """Elide one text of a step's message.

        Args:
            text: The text.
            source: The step's `source`.
            path: jq path of the text.

        Returns:
            A system step's text in full within
            `elided_trajectory.INLINE_INSTRUCTION_CHARS`, otherwise a stub with
            its outline; a user or agent text in full, or a ``$same_as``
            pointer to its first occurrence.
        """
        if source == "system":
            if len(text) <= elided_trajectory.INLINE_INSTRUCTION_CHARS:
                return text
            return {
                **elided_trajectory.build_stub(
                    text, count_string_lines=self._count_string_lines
                ),
                "outline": elided_trajectory.build_instruction_outline(
                    text, line_numbers=self._count_string_lines
                ),
            }
        first = self._deduplicator.resolve_reference(
            text, is_agent=source != "user", reference=path
        )
        if first is not None:
            return {"$same_as": first}
        return text

    def _elide_call(self, call: dict[str, Any]) -> dict[str, Any]:
        """Elide one tool call.

        Args:
            call: The tool call object.

        Returns:
            The call with `arguments` in full within
            `elided_trajectory.INLINE_ARGS_CHARS` of compact JSON, else a stub.
        """
        elided: dict[str, Any] = {}
        for key, value in call.items():
            if key == "arguments":
                elided[key] = elided_trajectory.elide_value(
                    value,
                    elided_trajectory.INLINE_ARGS_CHARS,
                    count_string_lines=self._count_string_lines,
                )
            elif key in ("tool_call_id", "function_name"):
                elided[key] = value
            elif key == "extra":
                elided[key] = self.elide_extra(value)
            else:
                elided[key] = self.elide_other(value)
        return elided

    def _elide_observation(self, observation: dict[str, Any]) -> dict[str, Any]:
        """Elide a step's `observation`.

        Args:
            observation: The observation object.

        Returns:
            The observation with each result's `content` in full within
            `elided_trajectory.INLINE_RESULT_CHARS` of compact JSON, else a
            stub.
        """
        elided: dict[str, Any] = {}
        for key, value in observation.items():
            if key != "results" or not isinstance(value, list):
                elided[key] = self.elide_other(value)
                continue
            elided[key] = [
                {
                    name: (
                        elided_trajectory.elide_value(
                            item,
                            elided_trajectory.INLINE_RESULT_CHARS,
                            count_string_lines=self._count_string_lines,
                        )
                        if name == "content"
                        else item
                        if name == "source_call_id"
                        else self.elide_extra(item, is_result=True)
                        if name == "extra"
                        else [
                            self._elide_holder_with_extra(ref)
                            if isinstance(ref, dict)
                            else self.elide_other(ref)
                            for ref in item
                        ]
                        if name == "subagent_trajectory_ref"
                        and isinstance(item, list)
                        else self.elide_other(item)
                    )
                    for name, item in result.items()
                }
                if isinstance(result, dict)
                else self.elide_other(result)
                for result in value
            ]
        return elided

    def elide_other(self, value: Any) -> Any:
        """Elide a value not covered by a specific rule.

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
