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

"""Storage contract for writing investigation trajectories and trajectory bundles.

Implemented by `bigquery_store.BigQueryTrajectoryStore` for deployments and
`standalone.InMemoryTrajectoryStore` for standalone mode. Kept separate from
`reader.TrajectoryReader` so read-only callers cannot delete or write rows.

Two distinct grains are stored:
1. **Investigation trajectories** are keyed by ``(investigation_id, trajectory_id)``.
   `delete_investigation_trajectories` removes a prior attempt's rows when an
   investigation retries.
2. **Trajectory bundles** are keyed by ``(observed_agent_key, trajectory_id)``
   and shared across investigations. Retry cleanup never deletes trajectory
   bundles because other investigations' insights may reference them.

When a trajectory is stored more than once, `compute_manifest_rank` defines
which copy wins (preferring the latest `source_updated_at`, then
`TrajectoryStatus.INGESTED`, then earliest `created_at`). BigQuery appends every
copy and applies this rank on read; `InMemoryTrajectoryStore` applies it on
write.
"""

from __future__ import annotations

import datetime as dt
from typing import TYPE_CHECKING, Protocol

from ambient_quality_agent.tools.trajectories.models import TrajectoryStatus

if TYPE_CHECKING:
    from collections.abc import Sequence

    from ambient_quality_agent.tools.trajectories.bundles import (
        TrajectoryBundle,
    )
    from ambient_quality_agent.tools.trajectories.models import (
        InvestigationTrajectory,
        TrajectoryManifest,
    )


_EPOCH = dt.datetime(1970, 1, 1, tzinfo=dt.UTC)


def compute_manifest_rank(
    manifest: TrajectoryManifest,
) -> tuple[bool, int, int, bool, dt.datetime]:
    """Computes a sort rank for choosing between stored copies of a trajectory.

    The same rule as `bigquery_reader.PAYLOAD_PREFERENCE`:
    1. The latest `source_updated_at`: an ATIF file can gain steps after a
       sweep stored it, and the latest version of the file wins. A copy
       without one sorts after every copy with one.
    2. More copied `attachments`: a sweep copy that stored media replaces an
       earlier preview copy that omitted media (`store_trajectory_files=False`).
    3. A fully ingested copy over a partial or truncated one.
    4. The earliest creation timestamp.

    Copies from sources other than ATIF files have no `source_updated_at`, so
    for them the rank is rules 2 through 4 alone.

    Args:
        manifest: Trajectory manifest to rank.

    Returns:
        A tuple of (has no source time, negated source time in microseconds,
        negated copied attachment count, is_incomplete, created_at) suitable
        for min() comparison.
    """
    updated_at = manifest.source_updated_at
    newest_first = 0
    if updated_at is not None:
        if updated_at.tzinfo is None:
            updated_at = updated_at.replace(tzinfo=dt.UTC)
        newest_first = -((updated_at - _EPOCH) // dt.timedelta(microseconds=1))
    return (
        updated_at is None,
        newest_first,
        -len(manifest.attachments or ()),
        manifest.status is not TrajectoryStatus.INGESTED,
        manifest.created_at,
    )


class TrajectoryStore(Protocol):
    """One agent's investigation trajectories, and the trajectory bundles
    behind them."""

    def delete_investigation_trajectories(self, investigation_id: str) -> None:
        """Deletes investigation trajectories from a prior attempt.

        Keeps ``(investigation_id, trajectory_id)`` unique across retried investigations.
        Never deletes trajectory bundles, as they may be shared across
        investigations.

        Args:
            investigation_id: Investigation identifier to clean up.
        """

    def record_investigation_trajectories(
        self, investigation_trajectories: Sequence[InvestigationTrajectory]
    ) -> None:
        """Appends a batch of investigation trajectories.

        Args:
            investigation_trajectories: Investigation trajectories to store.
        """

    def record_trajectory_bundles(
        self, bundles: Sequence[TrajectoryBundle]
    ) -> None:
        """Stores trajectory bundles: each manifest and its steps.

        When a trajectory is stored more than once, the copy that
        `compute_manifest_rank` prefers (the latest version of the file, then
        intact copies, then earliest creation time) is the one kept at write
        time or chosen at read time.

        Args:
            bundles: Trajectory bundles to store.

        Raises:
            Exception: If storage fails, after any retries the store makes.
        """
