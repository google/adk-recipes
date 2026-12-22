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

"""Storage contracts and table-reference validation for feedback and snapshots."""

from __future__ import annotations

import re
from typing import TYPE_CHECKING, Protocol

if TYPE_CHECKING:
    import datetime as dt
    from collections.abc import Sequence

    from ambient_quality_agent.tools.feedback.models import (
        TrajectoryFeedback,
        TrajectoryFeedbackSnapshot,
    )

FEEDBACK_TABLE = "trajectory_feedback"
"""Canonical source feedback table identifier."""

FEEDBACK_SNAPSHOTS_TABLE = "trajectory_feedback_snapshots"
"""Archived feedback snapshots table identifier."""

FEEDBACK_TABLE_REF_PATTERN = re.compile(
    r"^(?:[a-zA-Z0-9][a-zA-Z0-9.-]*:)?[\w-]+(\.[\w-]+){2}$",
    re.ASCII,
)
"""Strict ``[domain:]project.dataset.table`` allow-list preventing SQL injection."""


def is_valid_feedback_table_ref(table_ref: str) -> bool:
    """Checks whether `table_ref` is a safe ``project.dataset.table`` identifier.

    Args:
        table_ref: Candidate BigQuery table or view reference.

    Returns:
        ``True`` if `table_ref` matches `FEEDBACK_TABLE_REF_PATTERN`.
    """
    return bool(FEEDBACK_TABLE_REF_PATTERN.fullmatch(table_ref))


def parse_feedback_table_ref(table_ref: str) -> tuple[str, str, str]:
    """Parses and validates a ``project.dataset.table`` BigQuery reference.

    Supports both standard project IDs (``proj.ds.tbl``) and domain-scoped GCP
    project IDs (``example.com:proj.ds.tbl``).

    Args:
        table_ref: Fully-qualified BigQuery table or view identifier.

    Returns:
        Tuple of ``(project_id, dataset_id, table_id)``.

    Raises:
        ValueError: If `table_ref` is not a valid three-part identifier.
    """
    if not is_valid_feedback_table_ref(table_ref):
        raise ValueError(
            "feedback_table must match '[domain:]project.dataset.table' "
            "containing only letters, digits, underscores, or hyphens; "
            f"got {table_ref!r}."
        )
    project_id, dataset_id, table_id = table_ref.rsplit(".", 2)
    return project_id, dataset_id, table_id


class FeedbackSourceReader(Protocol):
    """Reads canonical customer feedback from a source table or view."""

    def list_trajectory_feedback(
        self,
        agent_name: str,
        trajectory_ids: Sequence[str],
        window_start: dt.datetime,
    ) -> dict[str, list[TrajectoryFeedback]]:
        """Lists deduplicated source feedback items for sampled trajectories.

        Args:
            agent_name: Observed agent's telemetry name.
            trajectory_ids: Sampled trajectory identifiers on the current page.
            window_start: Inclusive lower bound on ``created_at`` for partition
                pruning.

        Returns:
            Mapping from ``trajectory_id`` to chronologically ordered
            `TrajectoryFeedback` items. Trajectories without feedback are omitted.
        """


def compute_snapshot_rank(
    snapshot: TrajectoryFeedbackSnapshot,
) -> tuple[dt.datetime, dt.datetime]:
    """Computes a sort key where higher values indicate fresher snapshots.

    Orders by ``created_at`` first so an updated vote supersedes an earlier vote
    for the same ``feedback_id``, breaking ties by ``snapshot_at`` so newly
    hydrated details win over earlier snapshots of the same vote.

    Args:
        snapshot: Stored feedback snapshot to rank.

    Returns:
        Tuple of ``(created_at, snapshot_at)`` suitable for ``max()`` comparison.
    """
    return (snapshot.created_at, snapshot.snapshot_at)


class FeedbackSnapshotWriter(Protocol):
    """Archives feedback snapshots into AQuA's internal store."""

    def record_feedback_snapshots(
        self,
        snapshots: Sequence[TrajectoryFeedback],
        *,
        snapshot_at: dt.datetime | None = None,
    ) -> None:
        """Appends feedback snapshots for sampled trajectories.

        Args:
            snapshots: Feedback records to archive.
            snapshot_at: Optional UTC snapshot timestamp; defaults to now.
        """


class FeedbackSnapshotStore(FeedbackSnapshotWriter, Protocol):
    """Archives and reads hydrated feedback snapshots in AQuA's internal store."""

    def list_feedback_snapshots(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, list[TrajectoryFeedback]]:
        """Reads the latest archived feedback snapshots for `trajectory_ids`.

        Deduplicates per ``(observed_agent_key, trajectory_id, feedback_id)``
        using `compute_snapshot_rank`.

        Args:
            trajectory_ids: Trajectory identifiers to fetch snapshots for.

        Returns:
            Mapping from ``trajectory_id`` to chronologically ordered
            `TrajectoryFeedback` records.
        """
