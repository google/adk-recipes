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

"""`ReviewDocument` protocol and the format switch for trajectory reviews.

`build_review_document` is the only place in `agentic_reviewer` that picks the
`ReviewDocument` for a trajectory. `resolve_trajectory_id` also checks the
trajectory type, because `reviewer.review_trajectory` needs the id for its
failure log before the document exists. `prompts.build_review_prompt` and
`toolsets.build_review_tools` take only a `ReviewDocument`.

Wiring::

    build_review_document()
        ├─► agentdata.AgentDataDocument.from_eval_case()
        └─► atif.AtifDocument.from_trajectory()
              │ ReviewDocument
              ▼
        prompts.build_review_prompt()
        toolsets.build_review_tools()
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Any, Protocol

from ambient_quality_agent.tools.ingestion.models import IngestedTrajectory
from ambient_quality_agent.tools.review.agentic_reviewer import (
    agentdata,
    atif,
    prompts,
    toolsets,
)

if TYPE_CHECKING:
    from collections.abc import Mapping, Sequence

    from ambient_quality_agent.tools.agent_revision import AgentRevision
    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )


class ReviewDocument(Protocol):
    """Common interface for an `AgentData` or ATIF trajectory under review."""

    @property
    def trajectory_id(self) -> str:
        """Trajectory id that findings are attributed to."""
        ...

    @property
    def data(self) -> dict[str, Any]:
        """Full trajectory JSON queried by the review tools."""
        ...

    @property
    def agent_names(self) -> tuple[str, ...]:
        """Agent ids known in this document."""
        ...

    @property
    def toolset(self) -> str:
        """Active review toolset name from `toolsets.TOOLSETS`."""
        ...

    @property
    def tool_copy(self) -> toolsets.ToolCopy:
        """Tool descriptions and path wording for this format."""
        ...

    @property
    def readable_files(self) -> Mapping[str, str | None]:
        """Stored file links readable by `ask_about_file`, mapped to MIME types."""
        ...

    def resolve_instruction_slots(self) -> prompts.SystemInstructionSlots:
        """Return format-specific sections of the base system instruction.

        Returns:
            `prompts.SystemInstructionSlots` for this format and `toolset`.
        """
        ...

    def render_extra_rules(self) -> str:
        """Render rules specific to this format and trajectory, appended to the prompt.

        Returns:
            Rule suffix text; empty string if none apply.
        """
        ...

    def render_elided(self) -> str:
        """Render the elided trajectory embedded in the initial message.

        Returns:
            Formatted JSON string without a trailing newline.
        """
        ...


def build_review_document(
    trajectory: Any,
    revisions: Sequence[AgentRevision] = (),
    *,
    toolset: str | None = None,
    trajectory_file_store: TrajectoryFileStore | None = None,
) -> ReviewDocument:
    """Adapt an evaluation case or `AtifTrajectory` into a `ReviewDocument`.

    Resolves and validates the active toolset once, storing it on the returned
    document so `prompts.build_review_prompt` and `toolsets.build_review_tools`
    read it from `document.toolset`.

    Args:
        trajectory: An `AgentData` evaluation case or an
            `atif.AtifTrajectory`.
        revisions: Agent definitions active during the trajectory; an ATIF
            document carries its own.
        toolset: Toolset name from `toolsets.TOOLSETS`; None uses
            `prompts.REVIEW_TOOLSET`.
        trajectory_file_store: Optional trajectory file store used to identify
            stored files readable by `ask_about_file`.

    Returns:
        `atif.AtifDocument` for an `AtifTrajectory`, otherwise
        `agentdata.AgentDataDocument`.

    Raises:
        ValueError: If the active toolset is not in `toolsets.TOOLSETS`.
    """
    active_toolset = prompts.REVIEW_TOOLSET if toolset is None else toolset
    if active_toolset not in toolsets.TOOLSETS:
        raise ValueError(
            f"unknown review toolset {active_toolset!r}; expected one of "
            f"{', '.join(toolsets.TOOLSETS)}"
        )
    if isinstance(trajectory, atif.AtifTrajectory):
        return atif.AtifDocument.from_trajectory(
            trajectory,
            toolset=active_toolset,
            trajectory_file_store=trajectory_file_store,
        )
    return agentdata.AgentDataDocument.from_eval_case(
        trajectory,
        revisions,
        toolset=active_toolset,
        trajectory_file_store=trajectory_file_store,
    )


def resolve_trajectory_id(trajectory: Any) -> str:
    """Resolve the trajectory id that findings are attributed to.

    Args:
        trajectory: An evaluation case, an `atif.AtifTrajectory`, or
            the `IngestedTrajectory` it is built from.

    Returns:
        The ATIF document's `trajectory_id`, or the case's `eval_case_id`;
        empty when the case has none.
    """
    if isinstance(trajectory, (atif.AtifTrajectory, IngestedTrajectory)):
        return trajectory.trajectory_id
    return str(getattr(trajectory, "eval_case_id", "") or "")
