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

"""BigQuery implementation of `FeedbackSnapshotWriter`, scoped to one agent.

Writes ``<aqa_dataset>.trajectory_feedback_snapshots`` in
``aqa_dataset_location``, decoupled from customer feedback source readers so
AQuA's internal snapshot archive can evolve independently (for example, to
Cloud SQL).
"""

from __future__ import annotations

import datetime as dt
import logging
import time
from collections.abc import Sequence
from typing import Any

from ambient_quality_agent.core.labels import build_request_labels
from ambient_quality_agent.tools.feedback.models import (
    TrajectoryFeedback,
    TrajectoryFeedbackSnapshot,
)
from ambient_quality_agent.tools.feedback.store import (
    FEEDBACK_SNAPSHOTS_TABLE,
    is_valid_feedback_table_ref,
)
from google.api_core import exceptions as api_exceptions
from google.cloud import bigquery

logger = logging.getLogger(__name__)

__all__ = [
    "FEEDBACK_SNAPSHOTS_TABLE",
    "BigQueryFeedbackSnapshotStore",
]

_WRITE_ATTEMPTS = 3
_RETRY_BACKOFF_SECONDS = 2.0
_PERMANENT_LOAD_ERRORS = (
    api_exceptions.BadRequest,
    api_exceptions.NotFound,
    api_exceptions.Forbidden,
)


class BigQueryFeedbackSnapshotStore:
    """Archives feedback snapshots into AQuA's BigQuery dataset."""

    def __init__(
        self,
        *,
        snapshot_client: bigquery.Client,
        project_id: str,
        dataset: str,
        observed_agent_key: str,
    ) -> None:
        """Initializes the snapshot store for one observed agent.

        Args:
            snapshot_client: BigQuery client bound to ``aqa_dataset_location``.
            project_id: GCP project owning `dataset`.
            dataset: BigQuery dataset holding ``trajectory_feedback_snapshots``.
            observed_agent_key: Observed agent key scoping archived snapshots.

        Raises:
            ValueError: If the snapshot table coordinates fail validation.
        """
        self._snapshot_client = snapshot_client
        self._observed_agent_key = observed_agent_key
        self._snapshot_table_ref = (
            f"{project_id}.{dataset}.{FEEDBACK_SNAPSHOTS_TABLE}"
        )
        if not is_valid_feedback_table_ref(self._snapshot_table_ref):
            raise ValueError(
                f"{FEEDBACK_SNAPSHOTS_TABLE} needs a project_id and dataset "
                "containing only letters, digits, underscores, or hyphens; "
                f"got {self._snapshot_table_ref!r}."
            )

    def record_feedback_snapshots(
        self,
        snapshots: Sequence[TrajectoryFeedback],
        *,
        snapshot_at: dt.datetime | None = None,
    ) -> None:
        """Appends feedback snapshots to ``trajectory_feedback_snapshots``.

        Args:
            snapshots: Feedback records to archive.
            snapshot_at: Optional UTC snapshot timestamp; defaults to now.
        """
        if not snapshots:
            return
        effective_snapshot_at = snapshot_at or dt.datetime.now(dt.UTC)
        rows = [
            _snapshot_to_row(
                TrajectoryFeedbackSnapshot.from_feedback(
                    item,
                    observed_agent_key=self._observed_agent_key,
                    snapshot_at=effective_snapshot_at,
                )
            )
            for item in snapshots
        ]
        self._insert_rows(rows)

    def _insert_rows(self, rows: list[dict[str, Any]]) -> None:
        """Appends JSON rows via a load job with linear backoff on transient failure.

        Args:
            rows: Serialized row dictionaries matching
                ``trajectory_feedback_snapshots.json``.

        Raises:
            Exception: If loading fails permanently or exhausts retries.
        """
        job_config = bigquery.LoadJobConfig(
            write_disposition=bigquery.WriteDisposition.WRITE_APPEND,
            create_disposition=bigquery.CreateDisposition.CREATE_NEVER,
            autodetect=False,
            labels=build_request_labels(),
        )
        for attempt in range(1, _WRITE_ATTEMPTS + 1):
            try:
                self._snapshot_client.load_table_from_json(
                    rows,
                    self._snapshot_table_ref,
                    job_config=job_config,
                ).result()
            except _PERMANENT_LOAD_ERRORS:
                raise
            except Exception as exc:
                if attempt == _WRITE_ATTEMPTS:
                    raise
                logger.warning(
                    "Could not load %d row(s) into %s, attempt %d of %d: %s",
                    len(rows),
                    self._snapshot_table_ref,
                    attempt,
                    _WRITE_ATTEMPTS,
                    exc,
                )
                time.sleep(_RETRY_BACKOFF_SECONDS * attempt)
            else:
                return


def _snapshot_to_row(snapshot: TrajectoryFeedbackSnapshot) -> dict[str, Any]:
    """Converts a `TrajectoryFeedbackSnapshot` into a BigQuery JSON load row.

    Writes ``JSON`` columns (`runtime_metadata`, `metadata`) as native dicts
    when present and omits them when ``None`` because BigQuery's
    `load_table_from_json` loads an explicit ``None`` into a ``JSON`` column as
    JSON ``null`` rather than SQL ``NULL``.

    Args:
        snapshot: Snapshot model to serialize.

    Returns:
        Dictionary matching ``trajectory_feedback_snapshots.json``.
    """
    row: dict[str, Any] = {
        "agent_name": snapshot.observed_agent_key,
        "trajectory_id": snapshot.trajectory_id,
        "feedback_id": snapshot.feedback_id,
        "snapshot_at": snapshot.snapshot_at.isoformat(),
        "step_id": snapshot.step_id,
        "created_at": snapshot.created_at.isoformat(),
        "score": snapshot.score,
        "tags": list(snapshot.tags),
        "comment": snapshot.comment,
        "producer_type": snapshot.producer_type,
        "producer_id": snapshot.producer_id,
        "provider": snapshot.provider,
        "provider_ref": snapshot.provider_ref,
        "is_hydrated": snapshot.is_hydrated,
    }
    if snapshot.runtime_metadata is not None:
        row["runtime_metadata"] = snapshot.runtime_metadata
    if snapshot.metadata is not None:
        row["metadata"] = snapshot.metadata
    return row
