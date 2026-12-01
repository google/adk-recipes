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

"""Builds and inspects `AgentData` trajectory JSON for the session reviewer.

`build_trajectory_json` serializes one evaluation case into
``{"agents": [...], "turns": [...]}``, with derived fields (event IDs,
instruction outlines, decoded JSON texts) that make it easy to query.
`list_readable_files` lists the session's file links accepted by a caller's
predicate, and `has_*` check schemas and attachments.

Wiring::

    build_trajectory_json()
        ──► findings.extract_trajectory_turns()
        ──► elided_trajectory.build_instruction_outline()
        ──► _add_event_fields() ──► _add_text_fields() ──► _decode_json_text()
"""

from __future__ import annotations

import json
from typing import TYPE_CHECKING, Any, Final

from ambient_quality_agent.tools.ingestion.message_parts import (
    is_attachment_placeholder,
)
from ambient_quality_agent.tools.insights.findings import (
    extract_trajectory_turns,
)
from ambient_quality_agent.tools.review.agentic_reviewer.elided_trajectory import (
    build_instruction_outline,
)

if TYPE_CHECKING:
    from collections.abc import Callable, Sequence

    from ambient_quality_agent.tools.agent_revision import AgentRevision

__all__ = [
    "TEXT_WRAPPER_NOTE",
    "build_trajectory_json",
    "has_attachment",
    "has_recorded_schemas",
    "has_tool_schema",
    "list_readable_files",
]

TEXT_WRAPPER_NOTE = "text: '…' (added by the telemetry recorder)"
"""`text_wrapper` annotation for text wrapped by the telemetry recorder."""

_WRAPPER_PREFIX = "text: '"
_WRAPPER_SUFFIX = "'"

_NO_VALUE: Final = object()
"""Sentinel for text that does not decode to a JSON object or array."""


def build_trajectory_json(
    eval_case: Any,
    revisions: Sequence[AgentRevision],
    *,
    outline_line_numbers: bool = False,
) -> dict[str, Any]:
    """Build the trajectory JSON queried by the reviewer's tools.

    The JSON holds:

    - one entry per agent with ``agent_id``, ``instruction``,
      ``instruction_outline`` (``[position, header_line]`` pairs, where
      ``position`` is a 1-based `read` line number when `outline_line_numbers`
      is True, or a character offset into ``instruction`` otherwise), and
      ``tools`` (tool name when neither parameters nor description are
      recorded, otherwise the declaration dict);
    - the serialized turns, with ``event_id`` (``tN.eM``) as the first key on
      each event, and ``text_json`` on each non-thought text part that decodes
      to a JSON object or array. Agent text wrapped as ``text: '<json>'`` by
      the telemetry recorder also gets ``text_wrapper`` and is decoded without
      the wrapper.

    Args:
        eval_case: Evaluation case containing the conversation turns.
        revisions: Agent definitions active during the session.
        outline_line_numbers: True to give outline positions as `read` line
            numbers, for the `grep` and `read` tools; False to give them as
            character offsets, for the jq tool.

    Returns:
        Trajectory JSON ``{"agents": [...], "turns": [...]}``.
    """
    turns = extract_trajectory_turns(eval_case)
    for turn_number, turn in enumerate(turns):
        events = turn.get("events") or []
        turn["events"] = [
            _add_event_fields(event, f"t{turn_number}.e{event_number}")
            for event_number, event in enumerate(events)
        ]
    return {
        "agents": [
            {
                "agent_id": revision.agent_id,
                "instruction": revision.instruction,
                "instruction_outline": build_instruction_outline(
                    str(revision.instruction or ""),
                    line_numbers=outline_line_numbers,
                ),
                "tools": [
                    tool.name
                    if tool.parameters is None and not tool.description
                    else tool.model_dump()
                    for tool in revision.tools
                ],
            }
            for revision in revisions
        ],
        "turns": turns,
    }


def has_recorded_schemas(trajectory_json: dict[str, Any]) -> bool:
    """Check whether any tool in the session has a recorded parameter schema.

    Args:
        trajectory_json: The JSON `build_trajectory_json` built.

    Returns:
        True if an agent's tool declares ``parameters``, or a function
        declaration in an event's ``active_tools`` declares ``parameters`` or
        ``parameters_json_schema``.
    """
    for agent in trajectory_json.get("agents") or []:
        for tool in agent.get("tools") or []:
            if has_tool_schema(tool):
                return True
    for turn in trajectory_json.get("turns") or []:
        for event in turn.get("events") or []:
            for tool in event.get("active_tools") or []:
                if not isinstance(tool, dict):
                    continue
                for declaration in tool.get("function_declarations") or []:
                    if isinstance(declaration, dict) and (
                        declaration.get("parameters") is not None
                        or declaration.get("parameters_json_schema") is not None
                    ):
                        return True
    return False


def has_tool_schema(tool: Any) -> bool:
    """Check whether an agent tool entry includes a parameter schema.

    Args:
        tool: Tool name or declaration dict from an agent's ``tools`` list.

    Returns:
        True if `tool` is a declaration dict with a non-None ``parameters``
        field.
    """
    return isinstance(tool, dict) and tool.get("parameters") is not None


def has_attachment(trajectory_json: dict[str, Any]) -> bool:
    """Check whether any turn carries an attachment reference from ingestion.

    Args:
        trajectory_json: The JSON `build_trajectory_json` built. Missing, None
            or malformed `events`, `content` and `parts` entries are skipped.

    Returns:
        True if a part has a `file_data` value or is an `<attachment: ...>`
        text placeholder.
    """
    for turn in trajectory_json.get("turns") or ():
        if not isinstance(turn, dict):
            continue
        for event in turn.get("events") or ():
            content = event.get("content") if isinstance(event, dict) else None
            if not isinstance(content, dict):
                continue
            for part in content.get("parts") or ():
                if not isinstance(part, dict):
                    continue
                if part.get("file_data") is not None:
                    return True
                text = part.get("text")
                if isinstance(text, str) and is_attachment_placeholder(text):
                    return True
    return False


def list_readable_files(
    trajectory_json: dict[str, Any], is_readable_link: Callable[[str], bool]
) -> dict[str, str | None]:
    """List the files of the session whose links `is_readable_link` accepts.

    Covers the ``file_data`` of content parts and of ``function_response.parts``
    entries. The predicate keeps this module independent of the file store,
    which knows the link format.

    Args:
        trajectory_json: The JSON `build_trajectory_json` built. Missing, None
            or malformed entries are skipped.
        is_readable_link: Tells whether a ``file_uri`` is a link to read.

    Returns:
        A dict mapping each accepted ``file_uri`` to its MIME type, or to None
        if no part with that link names one. A link that appears more than once
        has one entry.
    """
    files: dict[str, str | None] = {}
    for turn in trajectory_json.get("turns") or ():
        if not isinstance(turn, dict):
            continue
        for event in turn.get("events") or ():
            content = event.get("content") if isinstance(event, dict) else None
            if not isinstance(content, dict):
                continue
            for part in content.get("parts") or ():
                if not isinstance(part, dict):
                    continue
                _add_readable_file(
                    part.get("file_data"), is_readable_link, files
                )
                response = part.get("function_response")
                nested_parts = (
                    response.get("parts")
                    if isinstance(response, dict)
                    else None
                )
                for nested in nested_parts or ():
                    if isinstance(nested, dict):
                        _add_readable_file(
                            nested.get("file_data"), is_readable_link, files
                        )
    return files


def _add_readable_file(
    file_data: Any,
    is_readable_link: Callable[[str], bool],
    files: dict[str, str | None],
) -> None:
    """Add one ``file_data`` value to `files` when its link is readable.

    Args:
        file_data: A ``file_data`` value from the trajectory JSON.
        is_readable_link: Tells whether a ``file_uri`` is a link to read.
        files: The map to extend in place.
    """
    if not isinstance(file_data, dict):
        return
    file_uri = file_data.get("file_uri")
    if not isinstance(file_uri, str) or not is_readable_link(file_uri):
        return
    mime_type = file_data.get("mime_type")
    mime_type = mime_type if isinstance(mime_type, str) and mime_type else None
    if files.get(file_uri) is None:
        files[file_uri] = mime_type


def _add_event_fields(event: dict[str, Any], event_id: str) -> dict[str, Any]:
    """Add ``event_id`` and derived text fields to an event.

    Args:
        event: Serialized event.
        event_id: Event identifier (``tN.eM``).

    Returns:
        Copy of `event` with ``event_id`` first and text parts enriched.
    """
    is_agent = str(event.get("author") or "") != "user"
    content = event.get("content")
    if isinstance(content, dict) and isinstance(content.get("parts"), list):
        content = {
            **content,
            "parts": [
                _add_text_fields(part, is_agent=is_agent)
                if isinstance(part, dict)
                else part
                for part in content["parts"]
            ],
        }
        event = {**event, "content": content}
    # Drops a recorded `event_id` key so it cannot overwrite the computed one.
    return {
        "event_id": event_id,
        **{key: value for key, value in event.items() if key != "event_id"},
    }


def _add_text_fields(part: dict[str, Any], *, is_agent: bool) -> dict[str, Any]:
    """Attach ``text_wrapper`` and ``text_json`` to a JSON or wrapped text part.

    Args:
        part: Serialized content part.
        is_agent: True when the event author is an agent rather than the user.

    Returns:
        Copy of `part` with ``text_wrapper`` and/or ``text_json`` when
        applicable, or `part` unchanged.
    """
    text = part.get("text")
    if not isinstance(text, str) or part.get("thought"):
        return part
    payload = text
    wrapper: dict[str, str] = {}
    stripped = text.strip()
    if (
        is_agent
        and len(stripped) >= len(_WRAPPER_PREFIX) + len(_WRAPPER_SUFFIX)
        and stripped.startswith(_WRAPPER_PREFIX)
        and stripped.endswith(_WRAPPER_SUFFIX)
    ):
        payload = stripped[len(_WRAPPER_PREFIX) : -len(_WRAPPER_SUFFIX)]
        wrapper = {"text_wrapper": TEXT_WRAPPER_NOTE}
    decoded = _decode_json_text(payload)
    if not wrapper and decoded is _NO_VALUE:
        return part
    extended = dict(part)
    extended.pop("text_wrapper", None)
    extended.pop("text_json", None)
    extended.update(wrapper)
    if decoded is not _NO_VALUE:
        extended["text_json"] = decoded
    return extended


def _decode_json_text(text: str) -> Any:
    """Decode `text` when it contains a JSON object or array.

    The telemetry wrapper quotes text in single quotes, so embedded single
    quotes may be escaped as ``\\'`` (invalid in JSON); a failed parse is
    retried with ``\\'`` unescaped.

    Args:
        text: Unwrapped text candidate.

    Returns:
        Decoded dict or list, or `_NO_VALUE` if `text` is not a JSON object or
        array.
    """
    candidate = text.strip()
    if not candidate.startswith(("{", "[")):
        return _NO_VALUE
    attempts = [candidate]
    if "\\'" in candidate:
        attempts.append(candidate.replace("\\'", "'"))
    for attempt in attempts:
        try:
            value = json.loads(attempt)
        except (ValueError, RecursionError):
            continue
        if isinstance(value, (dict, list)):
            return value
    return _NO_VALUE
