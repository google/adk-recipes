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

"""In-memory `FeedbackSourceReader` and `FeedbackSnapshotWriter` implementations.

Mirrors `tools.feedback.bigquery_source_reader.BigQueryFeedbackSourceReader`
and `tools.feedback.bigquery_snapshot_store.BigQueryFeedbackSnapshotStore`
over `InMemoryStore.source_feedback` and `InMemoryStore.feedback_snapshots`.
"""

from __future__ import annotations

import collections
import datetime as dt
from typing import TYPE_CHECKING

from ambient_quality_agent.tools.feedback.models import (
    TrajectoryFeedback,
    TrajectoryFeedbackSnapshot,
)

if TYPE_CHECKING:
    from collections.abc import Sequence

    from ambient_quality_agent.standalone.store import InMemoryStore


class InMemoryFeedbackSourceReader:
    """Reads seeded source feedback rows from `InMemoryStore`."""

    def __init__(self, store: InMemoryStore) -> None:
        """Initializes the in-memory feedback reader.

        Args:
            store: Shared in-process backing store.
        """
        self._store = store

    def list_trajectory_feedback(
        self,
        agent_name: str,
        trajectory_ids: Sequence[str],
        window_start: dt.datetime,
    ) -> dict[str, list[TrajectoryFeedback]]:
        """Lists deduplicated source feedback items for `trajectory_ids`.

        Args:
            agent_name: Observed agent's telemetry name.
            trajectory_ids: Sampled trajectory identifiers.
            window_start: Inclusive lower bound on ``created_at``.

        Returns:
            Mapping from ``trajectory_id`` to chronologically ordered
            `TrajectoryFeedback` items.
        """
        wanted = set(trajectory_ids)
        if not wanted:
            return {}

        deduped = deduplicate_source_feedback(
            self._store.source_feedback,
            agent_name=agent_name,
            window_start=window_start,
        )
        grouped: dict[str, list[TrajectoryFeedback]] = collections.defaultdict(
            list
        )
        for record in deduped:
            if record.trajectory_id in wanted:
                grouped[record.trajectory_id].append(record)

        return {
            trajectory_id: sorted(
                items,
                key=lambda item: (
                    _normalize_utc(item.created_at),
                    item.feedback_id,
                ),
            )
            for trajectory_id, items in grouped.items()
        }


def _normalize_utc(value: dt.datetime) -> dt.datetime:
    """Normalizes a naive or timezone-aware datetime to UTC.

    Args:
        value: Datetime to normalize; naive values are treated as UTC.

    Returns:
        Timezone-aware UTC `datetime`.
    """
    return (
        value.astimezone(dt.UTC)
        if value.tzinfo is not None
        else value.replace(tzinfo=dt.UTC)
    )


def deduplicate_source_feedback(
    records: Sequence[TrajectoryFeedback],
    *,
    agent_name: str,
    window_start: dt.datetime,
) -> list[TrajectoryFeedback]:
    """Filters by agent and window, keeping the newest row per ``(trajectory_id, feedback_id)``.

    Args:
        records: Raw source feedback sequence.
        agent_name: Observed agent's telemetry name.
        window_start: Inclusive lower bound on ``created_at``.

    Returns:
        Deduplicated `TrajectoryFeedback` records matching the scope.
    """
    window_start_utc = _normalize_utc(window_start)
    latest_by_key: dict[tuple[str, str], TrajectoryFeedback] = {}
    for record in records:
        created_at_utc = _normalize_utc(record.created_at)
        if created_at_utc < window_start_utc:
            continue
        if record.agent_name is not None and record.agent_name != agent_name:
            continue
        key = (record.trajectory_id, record.feedback_id)
        existing = latest_by_key.get(key)
        if existing is None or created_at_utc >= _normalize_utc(
            existing.created_at
        ):
            latest_by_key[key] = record
    return list(latest_by_key.values())


class InMemoryFeedbackSnapshotStore:
    """One agent's archived feedback snapshot writer backed by `InMemoryStore`."""

    def __init__(
        self, store: InMemoryStore, *, observed_agent_key: str
    ) -> None:
        """Initializes the in-memory snapshot store for one observed agent.

        Args:
            store: Shared in-process backing store.
            observed_agent_key: Key of the observed agent scoping archived
                snapshots.
        """
        self._store = store
        self._observed_agent_key = observed_agent_key

    def record_feedback_snapshots(
        self,
        snapshots: Sequence[TrajectoryFeedback],
        *,
        snapshot_at: dt.datetime | None = None,
    ) -> None:
        """Appends feedback snapshots to `InMemoryStore`.

        Args:
            snapshots: Feedback records to archive.
            snapshot_at: Optional UTC snapshot timestamp; defaults to now.
        """
        if not snapshots:
            return
        effective_snapshot_at = snapshot_at or dt.datetime.now(dt.UTC)
        records = [
            TrajectoryFeedbackSnapshot.from_feedback(
                item,
                observed_agent_key=self._observed_agent_key,
                snapshot_at=effective_snapshot_at,
            )
            for item in snapshots
        ]
        self._store.append_feedback_snapshots(records)
