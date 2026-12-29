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

"""Cloud SQL implementations of `FeedbackSourceReader` and `FeedbackSnapshotStore`."""

from __future__ import annotations

import datetime as dt
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.feedback.models import TrajectoryFeedback
from ambient_quality_agent.tools.sql.schema import (
    trajectory_feedback,
    trajectory_feedback_snapshots,
)
from sqlalchemy import or_, select, tuple_
from sqlalchemy.dialects.postgresql import insert as pg_insert

if TYPE_CHECKING:
    from collections.abc import Sequence

    from sqlalchemy import Engine

DEFAULT_FEEDBACK_RETENTION_DAYS = 30
"""Default retention horizon for `trajectory_feedback_snapshots` rows."""


def _row_to_feedback(
    row: Any, *, agent_name: str | None = None
) -> TrajectoryFeedback:
    """Convert a SQL row from feedback tables into `TrajectoryFeedback`.

    Args:
        row: SQLAlchemy result row.
        agent_name: Fallback agent name when reading from snapshot rows.

    Returns:
        `TrajectoryFeedback` model.
    """
    is_hydrated = getattr(row, "is_hydrated", None)
    data: dict[str, Any] = {
        "feedback_id": row.feedback_id,
        "trajectory_id": row.trajectory_id,
        "agent_name": getattr(row, "agent_name", agent_name),
        "step_id": row.step_id,
        "created_at": row.created_at,
        "score": row.score,
        "tags": list(row.tags or []),
        "comment": row.comment,
        "producer_type": row.producer_type,
        "producer_id": row.producer_id,
        "provider": row.provider,
        "provider_ref": row.provider_ref,
        "runtime_metadata": row.runtime_metadata,
        "metadata": row.metadata,
    }
    if is_hydrated is not None:
        data["hydrated"] = bool(is_hydrated)
    return TrajectoryFeedback.model_validate(data)


class SqlFeedbackSourceReader:
    """PostgreSQL-backed implementation of `FeedbackSourceReader`."""

    def __init__(self, engine: Engine) -> None:
        """Initialize the reader with a shared SQLAlchemy Engine.

        Args:
            engine: Process-wide SQLAlchemy Engine.
        """
        self._engine = engine

    def list_trajectory_feedback(
        self,
        agent_name: str,
        trajectory_ids: Sequence[str],
        window_start: dt.datetime,
    ) -> dict[str, list[TrajectoryFeedback]]:
        """Read feedback rows for the given agent and trajectories since `window_start`.

        Args:
            agent_name: Observed agent name.
            trajectory_ids: Trajectory identifiers to look up.
            window_start: Inclusive lower bound on `created_at`.

        Returns:
            Dict mapping `trajectory_id` to chronologically ordered feedback.
        """
        ids = list(dict.fromkeys(t for t in trajectory_ids if t))
        if not ids:
            return {}
        stmt = (
            select(trajectory_feedback)
            .where(
                # A single-agent source leaves agent_name NULL; its rows
                # belong to whichever agent reads it.
                or_(
                    trajectory_feedback.c.agent_name == agent_name,
                    trajectory_feedback.c.agent_name.is_(None),
                ),
                trajectory_feedback.c.trajectory_id.in_(ids),
                trajectory_feedback.c.created_at >= window_start,
            )
            .order_by(
                trajectory_feedback.c.created_at.asc(),
                trajectory_feedback.c.feedback_id.asc(),
            )
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()

        grouped: dict[str, list[TrajectoryFeedback]] = {}
        for row in rows:
            fb = _row_to_feedback(row)
            grouped.setdefault(row.trajectory_id, []).append(fb)
        return grouped


def _keep_newest_snapshots(
    snapshots: Sequence[TrajectoryFeedback],
) -> list[TrajectoryFeedback]:
    """Keep one snapshot per `(trajectory_id, feedback_id)`, the newest vote.

    PostgreSQL rejects an `ON CONFLICT DO UPDATE` statement that touches the
    same key twice, so duplicates are resolved before the insert.

    Args:
        snapshots: Feedback snapshots in arrival order.

    Returns:
        One snapshot per key: the latest `created_at`, and the later item on
        a tie.
    """
    newest: dict[tuple[str, str], TrajectoryFeedback] = {}
    for fb in snapshots:
        key = (fb.trajectory_id, fb.feedback_id)
        kept = newest.get(key)
        if kept is None or fb.created_at >= kept.created_at:
            newest[key] = fb
    return list(newest.values())


class SqlFeedbackSnapshotStore:
    """PostgreSQL-backed implementation of `FeedbackSnapshotStore`."""

    def __init__(
        self,
        engine: Engine,
        observed_agent_key: str,
        *,
        retention_days: int = DEFAULT_FEEDBACK_RETENTION_DAYS,
    ) -> None:
        """Initialize the snapshot store for one observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent.
            retention_days: Days until stored snapshot rows expire.
        """
        self._engine = engine
        self._agent_key = observed_agent_key
        self._retention_days = retention_days

    def record_feedback_snapshots(
        self,
        snapshots: Sequence[TrajectoryFeedback],
        *,
        snapshot_at: dt.datetime | None = None,
    ) -> None:
        """Upsert hydrated feedback snapshots, keeping the newest by `(created_at, snapshot_at)`.

        Args:
            snapshots: Feedback snapshots to persist.
            snapshot_at: Optional snapshot timestamp (defaults to UTC now).
        """
        if not snapshots:
            return
        now = snapshot_at or dt.datetime.now(dt.UTC)
        expire_at = now + dt.timedelta(days=self._retention_days)

        rows = [
            {
                "observed_agent_key": self._agent_key,
                "trajectory_id": fb.trajectory_id,
                "feedback_id": fb.feedback_id,
                "step_id": fb.step_id,
                "created_at": fb.created_at,
                "snapshot_at": now,
                "expire_at": expire_at,
                "score": fb.score,
                "tags": list(fb.tags),
                "comment": fb.comment,
                "producer_type": fb.producer_type,
                "producer_id": fb.producer_id,
                "provider": fb.provider,
                "provider_ref": fb.provider_ref,
                "is_hydrated": fb.hydrated,
                "runtime_metadata": fb.runtime_metadata,
                "metadata": fb.metadata,
            }
            for fb in _keep_newest_snapshots(snapshots)
        ]
        stmt = pg_insert(trajectory_feedback_snapshots).values(rows)
        stmt = stmt.on_conflict_do_update(
            index_elements=[
                trajectory_feedback_snapshots.c.observed_agent_key,
                trajectory_feedback_snapshots.c.trajectory_id,
                trajectory_feedback_snapshots.c.feedback_id,
            ],
            set_={
                "step_id": stmt.excluded.step_id,
                "created_at": stmt.excluded.created_at,
                "snapshot_at": stmt.excluded.snapshot_at,
                "expire_at": stmt.excluded.expire_at,
                "score": stmt.excluded.score,
                "tags": stmt.excluded.tags,
                "comment": stmt.excluded.comment,
                "producer_type": stmt.excluded.producer_type,
                "producer_id": stmt.excluded.producer_id,
                "provider": stmt.excluded.provider,
                "provider_ref": stmt.excluded.provider_ref,
                "is_hydrated": stmt.excluded.is_hydrated,
                "runtime_metadata": stmt.excluded.runtime_metadata,
                "metadata": stmt.excluded.metadata,
            },
            where=tuple_(stmt.excluded.created_at, stmt.excluded.snapshot_at)
            >= tuple_(
                trajectory_feedback_snapshots.c.created_at,
                trajectory_feedback_snapshots.c.snapshot_at,
            ),
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)

    def list_feedback_snapshots(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, list[TrajectoryFeedback]]:
        """List stored feedback snapshots for the given trajectories, oldest first.

        Args:
            trajectory_ids: Trajectory identifiers to look up.

        Returns:
            Dict mapping `trajectory_id` to chronologically ordered snapshots.
        """
        ids = list(dict.fromkeys(t for t in trajectory_ids if t))
        if not ids:
            return {}
        stmt = (
            select(trajectory_feedback_snapshots)
            .where(
                trajectory_feedback_snapshots.c.observed_agent_key
                == self._agent_key,
                trajectory_feedback_snapshots.c.trajectory_id.in_(ids),
            )
            .order_by(
                trajectory_feedback_snapshots.c.created_at.asc(),
                trajectory_feedback_snapshots.c.feedback_id.asc(),
            )
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()

        grouped: dict[str, list[TrajectoryFeedback]] = {}
        for row in rows:
            fb = _row_to_feedback(row)
            grouped.setdefault(row.trajectory_id, []).append(fb)
        return grouped
