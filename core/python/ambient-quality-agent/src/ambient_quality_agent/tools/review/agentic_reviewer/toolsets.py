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

"""Toolsets for the session reviewer.

`prompts.REVIEW_TOOLSET` selects one toolset per review:

- ``grep_read`` (default): the `grep` and `read` tools (`tools.grep_read`).
- ``jq``: the `query_trajectory` jq tool (`tools.jq`).

Both toolsets only read the trajectory. `reviewer.review_trajectory` adds the
`ask_about_file` tool (`tools.attachment`) when the session links a file the
tool can read, with a type the attachment model accepts.

When ``grep_read`` is active:
1. The system instruction uses `prompts.GREP_READ_TOOLS_PARAGRAPH` in place of
   `prompts.JQ_TOOLS_PARAGRAPH`.
2. The instruction outline uses `read` line numbers.
3. String stubs include line counts.

Each `ReviewDocument` supplies its format's tool descriptions and path wording
in `ToolCopy`.

Wiring::

    build_review_tools()
        ──► grep_read.GrepTool(), grep_read.ReadTool()
        or  jq.JqQueryTool()
    build_tool_declarations() ──► build_review_tools()
"""

from __future__ import annotations

import dataclasses
from typing import TYPE_CHECKING, Any, Protocol

from ambient_quality_agent.tools.review.agentic_reviewer.tools import (
    grep_read,
    jq,
)

if TYPE_CHECKING:
    from google.adk.tools.base_tool import BaseTool
    from google.genai import types

JQ = "jq"
"""Toolset of the `query_trajectory` jq tool."""

GREP_READ = "grep_read"
"""Toolset of the `grep` and `read` tools."""

TOOLSETS = (JQ, GREP_READ)
"""Every toolset name, in the order the harness knob lists them."""


@dataclasses.dataclass(frozen=True)
class ToolCopy:
    """Tool descriptions and path wording for one document format."""

    grep_read: grep_read.GrepReadCopy
    """Path wording and examples for `grep` and `read`."""

    jq_examples: str
    """Indented jq examples for `query_trajectory`."""


AGENT_DATA_TOOL_COPY = ToolCopy(
    grep_read=grep_read.AGENT_DATA_COPY,
    jq_examples=jq.AGENT_DATA_EXAMPLES,
)
"""Default tool copy for `AgentData` trajectories."""


class ToolDocument(Protocol):
    """Document fields needed to bind review tools."""

    @property
    def data(self) -> dict[str, Any]:
        """Full trajectory JSON queried by the tools."""
        ...

    @property
    def tool_copy(self) -> ToolCopy:
        """Tool descriptions and path wording for this document."""
        ...


@dataclasses.dataclass(frozen=True)
class _EmptyToolDocument:
    """Empty `ToolDocument` used to build tool declarations without a session."""

    tool_copy: ToolCopy
    data: dict[str, Any] = dataclasses.field(default_factory=dict)


def build_review_tools(toolset: str, document: ToolDocument) -> list[BaseTool]:
    """Build the tools of one review bound to `document`.

    Each review needs its own tools, bound to its trajectory JSON; the jq tool
    also holds its page origins.

    Args:
        toolset: Toolset name from `TOOLSETS`.
        document: Review document supplying `data` and `tool_copy`.

    Returns:
        The toolset's tools, in declaration order.

    Raises:
        ValueError: If `toolset` is not in `TOOLSETS`.
    """
    if toolset == JQ:
        return [
            jq.JqQueryTool(
                document.data, examples=document.tool_copy.jq_examples
            )
        ]
    if toolset == GREP_READ:
        return [
            grep_read.GrepTool(
                document.data, copy=document.tool_copy.grep_read
            ),
            grep_read.ReadTool(
                document.data, copy=document.tool_copy.grep_read
            ),
        ]
    raise ValueError(
        f"unknown review toolset {toolset!r}; expected one of "
        f"{', '.join(TOOLSETS)}"
    )


def build_tool_declarations(
    toolset: str, *, tool_copy: ToolCopy = AGENT_DATA_TOOL_COPY
) -> list[types.FunctionDeclaration]:
    """Build the function declarations a toolset sends to the model.

    Args:
        toolset: Toolset name from `TOOLSETS`.
        tool_copy: Format-specific tool copy; defaults to
            `AGENT_DATA_TOOL_COPY`.

    Returns:
        One declaration per tool, in declaration order.

    Raises:
        ValueError: If `toolset` is not in `TOOLSETS`.
    """
    return [
        declaration
        for tool in build_review_tools(toolset, _EmptyToolDocument(tool_copy))
        if (declaration := tool._get_declaration()) is not None
    ]
