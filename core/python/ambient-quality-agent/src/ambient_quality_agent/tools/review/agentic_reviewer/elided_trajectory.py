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

"""Shared elision limits, stubs, `$same_as` deduplication, and outlines.

Format eliders live in `agentdata.elider` (`AgentData`) and
`atif.elider` (ATIF) and read `INLINE_*_CHARS`, `STUB_KEYS`, and
`SAME_AS_MIN_CHARS` from this module so quality-harness knobs apply to both
formats.

Wiring::

    agentdata.elider.render_elided_agent_data() ──┐
    atif.elider.render_elided_atif()            ──┼─► build_stub(), elide_value(),
    atif.elider.list_elided_atif_steps()        ──┘   TextDeduplicator,
                                                     build_instruction_outline(),
                                                     format_json_lines(),
                                                     format_compact_json(),
                                                     order_keys()
                                                       ──► grep_read.split_text_lines()
"""

from __future__ import annotations

import bisect
import json
import re
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.review.agentic_reviewer.tools import grep_read

if TYPE_CHECKING:
    from collections.abc import Sequence

INLINE_INSTRUCTION_CHARS = 4_000
"""Max length of an agent instruction shown in full in the first message."""

INLINE_THOUGHT_CHARS = 1_000
"""Max length of a thought text shown in full in the first message."""

INLINE_ARGS_CHARS = 2_000
"""Max compact-JSON length of tool-call arguments shown in full."""

INLINE_RESULT_CHARS = 300
"""Max compact-JSON length of a tool result shown in full."""

INLINE_TOOL_CHARS = 2_000
"""Max compact-JSON length of a tool declaration shown in full."""

INLINE_OTHER_CHARS = 2_000
"""Max compact-JSON length of any other value shown in full."""

STUB_KEYS = 20
"""Max object keys listed in an elided object stub."""

SAME_AS_MIN_CHARS = 100
"""Minimum text length to replace repeated occurrences with a ``$same_as``
pointer; shorter strings are repeated inline because a pointer saves little."""

# Omit level 5 and deeper headings from outlines because they mark detail
# rather than top-level navigable sections.
_HEADING = re.compile(r"#{1,4}\s+\S")

# Match standalone XML-style opening tags (e.g., `<ROLE>`) used as section
# headers in some instructions; closing tags are ignored.
_SECTION_TAG = re.compile(r"<[A-Za-z_][A-Za-z0-9_-]*>")


def build_stub(
    value: Any, *, count_string_lines: bool = False
) -> dict[str, Any]:
    """Build an ``$elided`` stub summarizing a value's type and size.

    Args:
        value: Elided value.
        count_string_lines: When True, string stubs include ``, M lines`` as
            counted by `grep_read.split_text_lines`.

    Returns:
        ``{"$elided": "string, N chars"}`` (or ``"string, N chars, M lines"``),
        ``{"$elided": "object, N chars", "keys": [...]}``,
        ``{"$elided": "array, K items, N chars"}``, or
        ``{"$elided": "<type>, N chars"}``, where ``N`` is the string length or
        compact-JSON character length.
    """
    if isinstance(value, str):
        summary = f"string, {len(value)} chars"
        if count_string_lines:
            lines = len(grep_read.split_text_lines(value))
            summary += f", {lines} lines"
        return {"$elided": summary}
    size = len(format_compact_json(value))
    if isinstance(value, dict):
        return {
            "$elided": f"object, {size} chars",
            "keys": list(value)[:STUB_KEYS],
        }
    if isinstance(value, list):
        return {"$elided": f"array, {len(value)} items, {size} chars"}
    return {"$elided": f"{type(value).__name__}, {size} chars"}


def elide_value(
    value: Any, limit: int, *, count_string_lines: bool = False
) -> Any:
    """Keep `value` inline when its compact JSON fits in `limit`, else stub it.

    Args:
        value: JSON-serializable value.
        limit: Maximum compact-JSON character length to keep inline.
        count_string_lines: Whether string stubs include `read` line counts.

    Returns:
        `value` unchanged when within `limit`, otherwise `build_stub(value)`.
    """
    if len(format_compact_json(value)) <= limit:
        return value
    return build_stub(value, count_string_lines=count_string_lines)


class TextDeduplicator:
    """Tracks first occurrences of long texts for ``{"$same_as": ...}`` pointers.

    User texts and non-user texts are tracked in separate buckets so an agent
    repeating a user prompt does not alias it across speaker roles.
    """

    def __init__(self) -> None:
        """Initialize empty user and non-user text tables."""
        self._seen: dict[bool, dict[str, str]] = {False: {}, True: {}}

    def resolve_reference(
        self, text: str, *, is_agent: bool, reference: str
    ) -> str | None:
        """Return the earlier reference for a repeated long text, or record it.

        Args:
            text: Message text to check.
            is_agent: False for user-authored texts, True otherwise.
            reference: Identifier (event ID or jq path) of this occurrence.

        Returns:
            The earlier occurrence's reference when `text` has at least
            `SAME_AS_MIN_CHARS` characters and was already seen in the same
            bucket; None otherwise.
        """
        if len(text) < SAME_AS_MIN_CHARS:
            return None
        bucket = self._seen[is_agent]
        first = bucket.get(text)
        if first is not None:
            return first
        bucket[text] = reference
        return None


def build_instruction_outline(
    instruction: str, *, line_numbers: bool
) -> list[list[int | str]]:
    """Extract section headers from `instruction` with their positions.

    Args:
        instruction: Agent system instruction text.
        line_numbers: True to use 1-based `read` line numbers as positions;
            False to use character offsets.

    Returns:
        ``[position, header_line]`` pairs in text order.
    """
    entries = _list_outline_entries(instruction)
    if not line_numbers:
        return [[offset, line] for offset, line in entries]
    starts = [start for start, _ in grep_read.split_text_lines(instruction)]
    return [
        [bisect.bisect_right(starts, offset), line] for offset, line in entries
    ]


def _list_outline_entries(text: str) -> list[tuple[int, str]]:
    """List section-header lines and their character offsets outside code fences.

    Matches markdown headings of levels 1 to 4 and lines containing a single
    opening XML tag (e.g., `<ROLE>`). Tag lines preserve leading indentation to
    indicate nesting.

    Args:
        text: Instruction text.

    Returns:
        ``(char_offset, line)`` pairs in text order.
    """
    entries: list[tuple[int, str]] = []
    in_fence = False
    offset = 0
    for line in text.splitlines(keepends=True):
        stripped = line.strip()
        if stripped.startswith("```"):
            in_fence = not in_fence
        elif not in_fence and _HEADING.match(line):
            entries.append((offset, stripped))
        elif not in_fence and _SECTION_TAG.fullmatch(stripped):
            entries.append((offset, line.rstrip()))
        offset += len(line)
    return entries


def order_keys(mapping: dict[str, Any], first: str) -> list[tuple[str, Any]]:
    """Return `mapping` items with `first` placed at the front if present.

    Args:
        mapping: Dict to iterate.
        first: Key to emit first when present in `mapping`.

    Returns:
        List of ``(key, value)`` pairs.
    """
    items: list[tuple[str, Any]] = []
    if first in mapping:
        items.append((first, mapping[first]))
    items.extend((key, value) for key, value in mapping.items() if key != first)
    return items


def format_json_lines(items: Sequence[str], *, indent: str) -> list[str]:
    """Format serialized JSON items as one indented line each, comma-separated.

    Args:
        items: Pre-serialized JSON strings.
        indent: Leading whitespace prefix for each line.

    Returns:
        Formatted lines without trailing newlines.
    """
    last = len(items) - 1
    return [
        f"{indent}{item}" + ("," if index < last else "")
        for index, item in enumerate(items)
    ]


def format_compact_json(value: Any) -> str:
    """Serialize `value` to compact JSON without whitespace after separators.

    Args:
        value: JSON-serializable value.

    Returns:
        Compact JSON string.
    """
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))
