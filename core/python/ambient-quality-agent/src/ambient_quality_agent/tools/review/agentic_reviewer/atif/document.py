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

"""`ReviewDocument` adapter for ATIF trajectories.

Wiring::

    AtifDocument.from_trajectory()
        ──► _resolve_readable_attachments()
              ──► file_types.is_accepted_mime_type()
        ──► _attach_file_uris()
    AtifDocument.resolve_instruction_slots()
        ──► prompts.resolve_atif_instruction_slots()
    AtifDocument.render_extra_rules()
        ──► prompts.render_check_rule(), trajectory.has_*()
    AtifDocument.render_elided()
        ──► elider.render_elided_atif()
"""

from __future__ import annotations

import dataclasses
from collections.abc import Mapping, Sequence
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.ingestion.trajectory_files import (
    MAX_TRAJECTORY_FILE_BYTES,
)
from ambient_quality_agent.tools.review.agentic_reviewer import (
    prompts as review_prompts,
)
from ambient_quality_agent.tools.review.agentic_reviewer import toolsets
from ambient_quality_agent.tools.review.agentic_reviewer.atif import (
    elider,
    prompts,
    trajectory,
)
from ambient_quality_agent.tools.review.agentic_reviewer.file_types import (
    is_accepted_mime_type,
    normalize_mime_type,
)
from aqua_atif import JsonPath, get_value, parse_json_path

if TYPE_CHECKING:
    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )
    from ambient_quality_agent.tools.trajectories.models import (
        TrajectoryAttachment,
    )


@dataclasses.dataclass(frozen=True)
class AtifDocument:
    """`ReviewDocument` adapter for an `AtifTrajectory`."""

    trajectory: trajectory.AtifTrajectory
    """The ATIF trajectory under review."""

    toolset: str = toolsets.GREP_READ
    """Active review toolset name from `toolsets.TOOLSETS`."""

    tool_copy: toolsets.ToolCopy = prompts.ATIF_TOOL_COPY
    """ATIF tool descriptions and path wording."""

    readable_files: Mapping[str, str | None] = dataclasses.field(
        default_factory=dict
    )
    """Maps the ``file_uri`` of each stored attachment with an accepted MIME
    type to its MIME type. Empty when no stored attachment is readable by
    `ask_about_file`."""

    attachment_link_prefix: str = ""
    """Prefix of stored-file links named in
    `prompts.ATIF_ATTACHMENT_TOOL_NOTE`."""

    @classmethod
    def from_trajectory(
        cls,
        atif_trajectory: trajectory.AtifTrajectory,
        *,
        toolset: str = toolsets.GREP_READ,
        trajectory_file_store: TrajectoryFileStore | None = None,
    ) -> AtifDocument:
        """Build an `AtifDocument` from an `AtifTrajectory`.

        When `trajectory_file_store` is provided and
        `atif_trajectory.attachments` contains readable copies of accepted MIME
        types within `MAX_TRAJECTORY_FILE_BYTES`, joins `source.file_uri` onto
        those stored parts in a non-mutating view of `atif_trajectory.document`
        and populates `readable_files`.

        Args:
            atif_trajectory: The ATIF trajectory under review.
            toolset: Active review toolset name from `toolsets.TOOLSETS`.
            trajectory_file_store: Optional trajectory file store used to
                identify stored attachments readable by `ask_about_file`; None
                skips attachment resolution and leaves `readable_files` empty.

        Returns:
            New `AtifDocument`.
        """
        if trajectory_file_store is None or not atif_trajectory.attachments:
            return cls(trajectory=atif_trajectory, toolset=toolset)
        readable_files, uris_by_path = _resolve_readable_attachments(
            atif_trajectory.document,
            atif_trajectory.attachments,
            trajectory_file_store,
        )
        if not readable_files:
            return cls(trajectory=atif_trajectory, toolset=toolset)
        return cls(
            trajectory=dataclasses.replace(
                atif_trajectory,
                document=_attach_file_uris(
                    atif_trajectory.document, uris_by_path
                ),
            ),
            toolset=toolset,
            readable_files=readable_files,
            attachment_link_prefix=trajectory_file_store.link_prefix,
        )

    @property
    def trajectory_id(self) -> str:
        """Trajectory ID that findings are attributed to."""
        return self.trajectory.trajectory_id

    @property
    def data(self) -> dict[str, Any]:
        """Full ATIF reviewer document queried by the tools."""
        return self.trajectory.document

    @property
    def agent_names(self) -> tuple[str, ...]:
        """Distinct `agent.name` values across root and embedded subagents."""
        return tuple(trajectory.list_agent_names(self.data))

    def resolve_instruction_slots(
        self,
    ) -> review_prompts.SystemInstructionSlots:
        """Build the ATIF system-instruction slots for `self.toolset`.

        Returns:
            ATIF `SystemInstructionSlots` with disabled-check qualifiers
            applied to the reading section and pass 3.
        """
        return prompts.resolve_atif_instruction_slots(
            self.trajectory.disabled_checks, self.toolset
        )

    def render_extra_rules(self) -> str:
        """Render the ATIF rules, disabled-check rules, and conditional notes.

        Returns:
            Suffix text appended after the base system instruction.
        """
        document = self.data
        rules = prompts.ATIF_RULES
        if trajectory.has_copied_context(document):
            rules += prompts.ATIF_COPIED_CONTEXT_RULE
        if trajectory.has_replace_boundary(document):
            rules += prompts.ATIF_CONTEXT_BOUNDARY_RULE
        if trajectory.has_missing_data(document):
            rules += prompts.ATIF_MISSING_DATA_RULE
        if trajectory.has_bridge_content(document):
            rules += prompts.ATIF_BRIDGE_CONTENT_RULE
        rules += "".join(
            dict.fromkeys(
                prompts.render_check_rule(
                    check, self.trajectory.newer_version_fields
                )
                for check in self.trajectory.disabled_checks
                if check.check_id not in prompts.READING_CHECK_IDS
            )
        )
        if not trajectory.has_recorded_schemas(document):
            rules += review_prompts.UNRECORDED_SCHEMAS_RULE
        if self.readable_files:
            rules += prompts.ATIF_ATTACHMENT_TOOL_NOTE.format(
                prefix=self.attachment_link_prefix
            )
        elif trajectory.has_attachment(document):
            rules += prompts.ATIF_ATTACHMENT_NOTE
        return rules

    def render_elided(self) -> str:
        """Render the elided ATIF document for the first message.

        Returns:
            Formatted JSON string without a trailing newline.
        """
        return elider.render_elided_atif(
            self.data,
            count_string_lines=self.toolset == toolsets.GREP_READ,
            readable_links=self.readable_files,
        )


def _resolve_readable_attachments(
    document: Mapping[str, Any],
    attachments: Sequence[TrajectoryAttachment],
    file_store: TrajectoryFileStore,
) -> tuple[Mapping[str, str | None], Mapping[JsonPath, str]]:
    """Match stored attachments readable by `ask_about_file` to media parts.

    Includes only entries whose `uri` belongs to `file_store`, whose
    `media_type` is accepted by `ask_about_file`, whose `size_bytes` fits
    within `MAX_TRAJECTORY_FILE_BYTES`, and whose `location` names a media part
    with a `source` mapping in `document`.

    Args:
        document: The reviewer's ATIF document.
        attachments: Stored attachment metadata from ingestion.
        file_store: Trajectory file store owning the copies.

    Returns:
        Tuple of `(readable_files, uris_by_path)` where `readable_files` maps
        each readable stored `uri` to its accepted MIME type and `uris_by_path`
        maps each part's `JsonPath` to its stored `uri`.
    """
    readable_files: dict[str, str | None] = {}
    uris_by_path: dict[JsonPath, str] = {}
    for entry in attachments:
        if entry.size_bytes > MAX_TRAJECTORY_FILE_BYTES:
            continue
        if not is_accepted_mime_type(normalize_mime_type(entry.media_type)):
            continue
        if file_store.resolve_object_name(entry.uri) is None:
            continue
        try:
            part_path = parse_json_path(entry.location)
        except ValueError:
            continue
        if not part_path:
            continue
        part = get_value(document, part_path)
        if not isinstance(part, Mapping) or not isinstance(
            part.get("source"), Mapping
        ):
            continue
        uris_by_path[part_path] = entry.uri
        readable_files[entry.uri] = entry.media_type
    return readable_files, uris_by_path


def _attach_file_uris(
    document: Mapping[str, Any],
    uris_by_path: Mapping[JsonPath, str],
) -> dict[str, Any]:
    """Build a view of `document` with `source.file_uri` on each listed part.

    Copies only the mappings and lists along each modified path so `document`
    is never mutated and large untouched subtrees share memory.

    Args:
        document: The reviewer's ATIF document.
        uris_by_path: Mapping from each content part's `JsonPath` to its stored
            `file_uri`.

    Returns:
        New root dict with `source.file_uri` added to each matching part.
    """
    root: dict[str, Any] = dict(document)
    copied: set[int] = {id(root)}

    def _clone_child(parent: Any, key: str | int) -> Any:
        """Clone `parent[key]` once in place if not already owned by `root`.

        Args:
            parent: Already-cloned container mapping or list.
            key: Key or index into `parent`.

        Returns:
            The owned mutable dict or list at `parent[key]`.
        """
        child = parent[key]
        if id(child) in copied:
            return child
        cloned: Any = dict(child) if isinstance(child, Mapping) else list(child)
        parent[key] = cloned
        copied.add(id(cloned))
        return cloned

    for part_path, uri in uris_by_path.items():
        cursor: Any = root
        for segment in part_path:
            cursor = _clone_child(cursor, segment)
        source = _clone_child(cursor, "source")
        source["file_uri"] = uri
    return root
