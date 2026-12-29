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

"""Read-only query contract for investigation trajectories and trajectory bundles.

Implemented by `bigquery_reader.BigQueryTrajectoryReader` for deployments and
`standalone.InMemoryTrajectoryReader` for standalone mode. Kept separate from
`store.TrajectoryStore` so read paths cannot invoke write operations.

Both implementations enforce two rules:
1. **Processing outcomes are derived at read time.** A trajectory is
   ``not_ingested`` when `ingest_status` is ``NOT_INGESTED``, ``in_an_insight``
   when a tracked `InsightOccurrence` from the same investigation references it,
   and ``no_insight`` otherwise.
2. **Duplicate trajectory bundles resolve to a single preferred copy.** When a
   trajectory has been stored multiple times, the copy preferred by
   `store.compute_manifest_rank` (`bigquery_reader.PAYLOAD_PREFERENCE`) is
   returned.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Protocol

from ambient_quality_agent.tools.trajectories.models import TrajectoryFinding

if TYPE_CHECKING:
    import datetime as dt
    from collections.abc import Iterable, Sequence

    from ambient_quality_agent.tools.insights.models import FindingExample
    from ambient_quality_agent.tools.trajectories.bundles import (
        TrajectoryBundle,
    )
    from ambient_quality_agent.tools.trajectories.models import (
        DailyOutcome,
        InvestigationTrajectory,
        InvestigationTrajectoryView,
        TrajectoryAttachment,
        TrajectoryProcessingState,
    )

_TRACE_CONSOLE_BASE = "https://console.cloud.google.com/traces/list"
"""Base URL for the Cloud Trace deep link (see `build_trace_console_url`)."""


def build_trace_console_url(project_id: str, trace_ids: Sequence[str]) -> str:
    """Constructs a Google Cloud Trace console URL for a trajectory.

    For multi-turn sessions, links to the first trace in chronological order,
    representing the opening turn.

    Args:
        project_id: GCP project identifier.
        trace_ids: Chronologically ordered trace IDs.

    Returns:
        Console URL string, or empty string if project_id or trace_ids are empty.
    """
    if not project_id or not trace_ids or not trace_ids[0]:
        return ""
    return f"{_TRACE_CONSOLE_BASE}?project={project_id}&tid={trace_ids[0]}"


def build_trajectory_findings(
    trajectory_id: str,
    *,
    insight_id: str,
    insight_label: str,
    occurrence_id: str,
    investigation_id: str,
    created_at: dt.datetime,
    examples: Iterable[FindingExample],
) -> list[TrajectoryFinding]:
    """Builds the findings one occurrence holds about one trajectory.

    An example names its trajectory itself or through its finding, so both
    are read.

    Args:
        trajectory_id: The trajectory, which the occurrence lists.
        insight_id: The insight the occurrence counts for.
        insight_label: That insight's label.
        occurrence_id: The occurrence.
        investigation_id: The investigation that produced it.
        created_at: When the occurrence was created.
        examples: The findings the occurrence kept, of any trajectory.

    Returns:
        One finding per kept example of the trajectory, in stored order; or,
        when the occurrence kept none of it, one finding without words. A
        text stored empty reads as None, as a text that was not kept does.
    """
    found = [
        TrajectoryFinding(
            insight_id=insight_id,
            insight_label=insight_label,
            occurrence_id=occurrence_id,
            investigation_id=investigation_id,
            created_at=created_at,
            expected_behavior=example.finding.expected_behavior or None,
            actual_behavior=example.finding.actual_behavior or None,
            agent_id=example.finding.agent_id or None,
        )
        for example in examples
        if (example.trajectory_id or example.finding.trajectory_id)
        == trajectory_id
    ]
    return found or [
        TrajectoryFinding(
            insight_id=insight_id,
            insight_label=insight_label,
            occurrence_id=occurrence_id,
            investigation_id=investigation_id,
            created_at=created_at,
        )
    ]


class TrajectoryReader(Protocol):
    """One agent's investigation trajectories and trajectory bundles, as the
    dashboard reads them back."""

    def count_daily_outcomes(
        self, *, window_start: str | None = None, window_end: str | None = None
    ) -> list[DailyOutcome]:
        """Counts sampled trajectories per day and outcome within a time window.

        Args:
            window_start: Optional ISO timestamp lower bound on creation time.
            window_end: Optional ISO timestamp upper bound on creation time.

        Returns:
            List of DailyOutcome records ordered chronologically.
        """

    def list_investigation_trajectories(
        self,
        *,
        investigation_id: str | None = None,
        outcome: TrajectoryProcessingState | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[list[InvestigationTrajectoryView], int]:
        """Lists investigation trajectories matching filters, with a total count.

        Args:
            investigation_id: Optional investigation ID filter.
            outcome: Optional derived processing outcome filter.
            window_start: Optional ISO timestamp lower bound on creation time.
            window_end: Optional ISO timestamp upper bound on creation time.
            limit: Maximum records to return.
            offset: Number of records to skip.

        Returns:
            Tuple of (list of InvestigationTrajectoryView records, total match
            count).
        """

    def get_investigation_trajectories(
        self, keys: Sequence[tuple[str, str]]
    ) -> dict[tuple[str, str], InvestigationTrajectory]:
        """Fetches investigation trajectories for (investigation_id, trajectory_id) pairs.

        Args:
            keys: Sequence of (investigation_id, trajectory_id) tuples.

        Returns:
            Mapping of (investigation_id, trajectory_id) to InvestigationTrajectory records.
        """

    def get_trajectory_bundles(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, TrajectoryBundle]:
        """Fetches the trajectory bundles of trajectory IDs.

        Args:
            trajectory_ids: Sequence of trajectory IDs to query.

        Returns:
            Mapping of trajectory ID to TrajectoryBundle objects.
        """

    def get_trajectory_attachments(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, list[TrajectoryAttachment]]:
        """Fetches the manifest `attachments` of trajectory IDs.

        Reads the copy `get_trajectory_bundles` returns, without its steps,
        so the dashboard can check one requested attachment cheaply.

        Args:
            trajectory_ids: Sequence of trajectory IDs to query.

        Returns:
            Mapping of trajectory ID to the attachments its preferred copy
            lists; empty for a copy that lists none. A trajectory with no
            stored copy is absent.
        """

    def list_trajectory_findings(
        self, trajectory_id: str, *, limit: int
    ) -> list[TrajectoryFinding]:
        """Lists the stored findings about a trajectory, across investigations.

        Reads the agent's occurrences that list the trajectory and name an
        insight, so a rejected or unjudged candidate gives nothing. An empty
        list does not mean the trajectory passed: a trajectory whose findings
        were not clustered leaves none either.

        Args:
            trajectory_id: The trajectory to look up.
            limit: Maximum occurrences to read, newest first.

        Returns:
            The findings of each such occurrence
            (`build_trajectory_findings`), newest occurrence first and then
            by occurrence ID.
        """
