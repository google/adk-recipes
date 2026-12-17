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

"""`ReviewDocument` adapter for `AgentData` evaluation cases.

Wiring::

    AgentDataDocument.from_eval_case()
        ──► trajectory.build_trajectory_json()
        ──► trajectory.list_readable_files()
        ──► file_types.has_accepted_mime_type()
    AgentDataDocument.render_extra_rules()
        ──► trajectory.has_recorded_schemas(), trajectory.has_attachment()
    AgentDataDocument.render_elided()
        ──► elider.render_elided_agent_data()
"""

from __future__ import annotations

import dataclasses
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.review.agentic_reviewer import (
    prompts,
    toolsets,
)
from ambient_quality_agent.tools.review.agentic_reviewer.agentdata import (
    elider,
    trajectory,
)
from ambient_quality_agent.tools.review.agentic_reviewer.file_types import (
    has_accepted_mime_type,
)

if TYPE_CHECKING:
    from collections.abc import Mapping, Sequence

    from ambient_quality_agent.tools.agent_revision import AgentRevision
    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )


@dataclasses.dataclass(frozen=True)
class AgentDataDocument:
    """`ReviewDocument` adapter for an `AgentData` evaluation case."""

    trajectory_id: str
    """Trajectory or evaluation case identifier."""

    data: dict[str, Any]
    """Full trajectory JSON ``{"agents": [...], "turns": [...]}``."""

    agent_names: tuple[str, ...] = ()
    """Agent ids from the trajectory's revisions."""

    toolset: str = toolsets.GREP_READ
    """Active review toolset name from `toolsets.TOOLSETS`."""

    tool_copy: toolsets.ToolCopy = toolsets.AGENT_DATA_TOOL_COPY
    """`AgentData` tool descriptions and path wording."""

    readable_files: Mapping[str, str | None] = dataclasses.field(
        default_factory=dict
    )
    """Maps the ``file_uri`` of each stored file to its MIME type, or None if
    the part has none. Empty when no stored file has a type `ask_about_file`
    accepts."""

    attachment_link_prefix: str = ""
    """Prefix of stored-file links named in `prompts.ATTACHMENT_TOOL_NOTE`."""

    @classmethod
    def from_eval_case(
        cls,
        eval_case: Any,
        revisions: Sequence[AgentRevision],
        *,
        toolset: str = toolsets.GREP_READ,
        trajectory_file_store: TrajectoryFileStore | None = None,
    ) -> AgentDataDocument:
        """Build an `AgentDataDocument` from an evaluation case and revisions.

        Args:
            eval_case: Evaluation case containing the conversation turns.
            revisions: Agent definitions active during the trajectory.
            toolset: Active review toolset name from `toolsets.TOOLSETS`.
            trajectory_file_store: Optional trajectory file store used to
                identify stored files readable by `ask_about_file`.

        Returns:
            New `AgentDataDocument`.
        """
        data = trajectory.build_trajectory_json(
            eval_case,
            revisions,
            outline_line_numbers=toolset == toolsets.GREP_READ,
        )
        readable_files: dict[str, str | None] = {}
        link_prefix = ""
        if trajectory_file_store is not None:
            link_prefix = trajectory_file_store.link_prefix
            readable_files = trajectory.list_readable_files(
                data,
                lambda uri: (
                    trajectory_file_store.resolve_object_name(uri) is not None
                ),
            )
            # Every call for a file of a refused type fails, so the review gets
            # neither the tool nor the note that names it. Once one file has an
            # accepted type, the other files stay listed so the tool can explain
            # its refusal for them.
            if not has_accepted_mime_type(readable_files.values()):
                readable_files = {}
        return cls(
            trajectory_id=str(getattr(eval_case, "eval_case_id", "") or ""),
            data=data,
            agent_names=tuple(revision.agent_id for revision in revisions),
            toolset=toolset,
            readable_files=readable_files,
            attachment_link_prefix=link_prefix,
        )

    def resolve_instruction_slots(self) -> prompts.SystemInstructionSlots:
        """Return the `AgentData` system-instruction slots.

        Returns:
            `prompts.AGENT_DATA_SLOTS`.
        """
        return prompts.AGENT_DATA_SLOTS

    def render_extra_rules(self) -> str:
        """Render conditional rules for unrecorded schemas and attachments.

        Returns:
            Suffix text appended after the base system instruction.
        """
        rules = ""
        # Without recorded parameter schemas, argument names cannot be verified
        # against tool declarations.
        if not trajectory.has_recorded_schemas(self.data):
            rules += prompts.UNRECORDED_SCHEMAS_RULE
        # Attached files appear only as placeholders or links in the trajectory,
        # so tell the reviewer not to flag references to their contents as
        # ungrounded. The note that names `ask_about_file` is for reviews that
        # declare it.
        if self.readable_files:
            rules += prompts.ATTACHMENT_TOOL_NOTE.format(
                prefix=self.attachment_link_prefix
            )
        elif trajectory.has_attachment(self.data):
            rules += prompts.ATTACHMENT_NOTE
        return rules

    def render_elided(self) -> str:
        """Render the elided `AgentData` trajectory for the first message.

        Returns:
            Formatted JSON string without a trailing newline.
        """
        return elider.render_elided_agent_data(
            self.data,
            count_string_lines=self.toolset == toolsets.GREP_READ,
            readable_links=self.readable_files,
        )
