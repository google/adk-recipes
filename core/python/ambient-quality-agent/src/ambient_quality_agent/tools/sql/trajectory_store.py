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

"""Cloud SQL implementations of `TrajectoryStore` and `TrajectoryReader`."""

from __future__ import annotations

import datetime as dt
import logging
import time
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.models import (
    FindingExample,
    OccurrenceState,
)
from ambient_quality_agent.tools.sql.schema import findings as findings_table
from ambient_quality_agent.tools.sql.schema import (
    insight_occurrences,
    insights,
    trajectories,
)
from ambient_quality_agent.tools.sql.schema import (
    investigation_trajectories as inv_trajectories_table,
)
from ambient_quality_agent.tools.trajectories.bundles import (
    TrajectoryBundle,
    TrajectoryManifest,
    TrajectoryStep,
)
from ambient_quality_agent.tools.trajectories.models import (
    DailyOutcome,
    IngestStatus,
    InvestigationTrajectory,
    InvestigationTrajectoryView,
    SamplingSignals,
    TrajectoryAttachment,
    TrajectoryFinding,
    TrajectoryProcessingState,
    TrajectoryStatus,
)
from ambient_quality_agent.tools.trajectories.reader import (
    build_trajectory_findings,
)
from ambient_quality_agent.tools.trajectories.store import (
    compute_manifest_rank,
)
from sqlalchemy import (
    ARRAY,
    Text,
    and_,
    bindparam,
    case,
    delete,
    exists,
    func,
    literal,
    null,
    select,
    tuple_,
    update,
)
from sqlalchemy.dialects.postgresql import array as pg_array
from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.exc import DBAPIError

if TYPE_CHECKING:
    from collections.abc import Sequence

    from sqlalchemy import Connection, Engine

logger = logging.getLogger(__name__)

DEFAULT_TRAJECTORY_RETENTION_DAYS = 30
"""Default retention horizon for `aqa.trajectories` rows."""

_WRITE_ATTEMPTS = 3
"""Times a trajectory bundle write is tried before the sweep is failed.

Losing a bundle loses the evidence an insight points at, so the write retries
before it raises, as `BigQueryTrajectoryStore` does. Safe to retry because the
whole batch is one transaction: a failed attempt wrote nothing.
"""

_RETRY_BACKOFF_SECONDS = 2.0

_MANIFEST_COLUMNS = (
    trajectories.c.observed_agent_key,
    trajectories.c.trajectory_id,
    trajectories.c.status,
    trajectories.c.step_count,
    trajectories.c.created_at,
    trajectories.c.agent_revision,
    trajectories.c.agents,
    trajectories.c.trajectory_format,
    trajectories.c.header,
    trajectories.c.source_uri,
    trajectories.c.source_updated_at,
    trajectories.c.attachments,
)
"""Columns a `TrajectoryManifest` is rebuilt from (every column but the steps
and the expiry)."""


def _parse_iso_datetime(value: str | None) -> dt.datetime | None:
    """Parse an ISO 8601 timestamp string into a UTC-aware datetime.

    Args:
        value: ISO 8601 string or `None`.

    Returns:
        UTC-aware `datetime`, or `None`.
    """
    if not value:
        return None
    parsed = dt.datetime.fromisoformat(value)
    if parsed.tzinfo is None:
        return parsed.replace(tzinfo=dt.UTC)
    return parsed.astimezone(dt.UTC)


def _row_to_manifest(row: Any) -> TrajectoryManifest:
    """Rebuild a `TrajectoryManifest` from an `aqa.trajectories` row.

    Args:
        row: Result row holding at least `_MANIFEST_COLUMNS`.

    Returns:
        The stored copy's manifest.
    """
    attachments = (
        [TrajectoryAttachment.model_validate(a) for a in row.attachments]
        if row.attachments is not None
        else None
    )
    return TrajectoryManifest(
        observed_agent_key=row.observed_agent_key,
        trajectory_id=row.trajectory_id,
        status=TrajectoryStatus(row.status),
        step_count=row.step_count,
        created_at=row.created_at,
        agent_revision=row.agent_revision,
        agents=row.agents,
        trajectory_format=row.trajectory_format,
        header=row.header,
        source_uri=row.source_uri,
        source_updated_at=row.source_updated_at,
        attachments=attachments,
    )


def _serialize_step(step: TrajectoryStep) -> dict[str, Any]:
    """Serialize a `TrajectoryStep` into a JSONB-ready dict.

    Args:
        step: Step model to serialize.

    Returns:
        JSON-serializable dictionary.
    """
    return {
        "subagent_path": step.subagent_path,
        "step_index": step.step_index,
        "created_at": step.created_at.isoformat(),
        "step": step.step,
    }


def _build_bundle_values(
    bundle: TrajectoryBundle, agent_key: str, expire_at: dt.datetime
) -> dict[str, Any]:
    """Build the `aqa.trajectories` column values for one bundle.

    Args:
        bundle: Bundle to store.
        agent_key: Agent the trajectory belongs to.
        expire_at: When the row becomes eligible for retention cleanup.

    Returns:
        Column name to value mapping for an insert or update.
    """
    manifest = bundle.manifest
    return {
        "observed_agent_key": agent_key,
        "trajectory_id": manifest.trajectory_id,
        "status": str(manifest.status),
        "step_count": manifest.step_count,
        "agent_revision": manifest.agent_revision,
        "agents": manifest.agents,
        "trajectory_format": manifest.trajectory_format,
        "header": manifest.header,
        "source_uri": manifest.source_uri,
        "source_updated_at": manifest.source_updated_at,
        "attachments": (
            [a.model_dump() for a in manifest.attachments]
            if manifest.attachments is not None
            else None
        ),
        "steps": [_serialize_step(s) for s in bundle.steps],
        "created_at": manifest.created_at,
        "expire_at": expire_at,
    }


def _deserialize_step(
    raw: dict[str, Any],
    *,
    observed_agent_key: str,
    trajectory_id: str,
) -> TrajectoryStep:
    """Reconstruct a `TrajectoryStep` from its JSONB dict.

    Args:
        raw: Stored step dictionary.
        observed_agent_key: Owning agent key.
        trajectory_id: Owning trajectory identifier.

    Returns:
        Reconstructed `TrajectoryStep`.
    """
    created_at = _parse_iso_datetime(raw.get("created_at")) or dt.datetime.now(
        dt.UTC
    )
    return TrajectoryStep(
        observed_agent_key=observed_agent_key,
        trajectory_id=trajectory_id,
        subagent_path=raw.get("subagent_path"),
        step_index=int(raw["step_index"]),
        created_at=created_at,
        step=dict(raw.get("step") or {}),
    )


def _row_to_investigation_trajectory(row: Any) -> InvestigationTrajectory:
    """Convert a row from `investigation_trajectories` to its Pydantic model.

    Args:
        row: SQLAlchemy result row.

    Returns:
        `InvestigationTrajectory` instance.
    """
    signals = (
        SamplingSignals.model_validate(row.sampling_signals)
        if row.sampling_signals
        else None
    )
    return InvestigationTrajectory(
        investigation_id=row.investigation_id,
        observed_agent_key=row.observed_agent_key,
        trajectory_id=row.trajectory_id,
        created_at=row.created_at,
        ingestion_source=row.ingestion_source,
        source_session_id=row.source_session_id,
        source_trace_ids=list(row.source_trace_ids or []),
        ingest_status=IngestStatus(row.ingest_status),
        sampling_weight=row.sampling_weight,
        inclusion_probability=row.inclusion_probability,
        sampling_signals=signals,
        ingest_reason=row.not_ingested_reason,
    )


class SqlTrajectoryStore:
    """PostgreSQL-backed implementation of `TrajectoryStore`."""

    def __init__(
        self,
        engine: Engine,
        observed_agent_key: str,
        *,
        retention_days: int = DEFAULT_TRAJECTORY_RETENTION_DAYS,
    ) -> None:
        """Initialize the trajectory store for one observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent.
            retention_days: Days until stored trajectory rows expire.
        """
        self._engine = engine
        self._agent_key = observed_agent_key
        self._retention_days = retention_days

    def delete_investigation_trajectories(self, investigation_id: str) -> None:
        """Delete all `investigation_trajectories` rows for one investigation.

        Args:
            investigation_id: Investigation identifier.
        """
        stmt = delete(inv_trajectories_table).where(
            inv_trajectories_table.c.investigation_id == investigation_id,
            inv_trajectories_table.c.observed_agent_key == self._agent_key,
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)

    def record_investigation_trajectories(
        self,
        investigation_trajectories: Sequence[InvestigationTrajectory],
    ) -> None:
        """Upsert investigation-trajectory link rows.

        Args:
            investigation_trajectories: Records to persist.
        """
        if not investigation_trajectories:
            return
        rows = [
            {
                "investigation_id": item.investigation_id,
                "trajectory_id": item.trajectory_id,
                "observed_agent_key": item.observed_agent_key
                or self._agent_key,
                "created_at": item.created_at,
                "ingest_status": str(item.ingest_status),
                "ingestion_source": item.ingestion_source,
                "source_session_id": item.source_session_id,
                "source_trace_ids": list(item.source_trace_ids),
                "sampling_weight": item.sampling_weight,
                "inclusion_probability": item.inclusion_probability,
                "sampling_signals": (
                    item.sampling_signals.model_dump()
                    if item.sampling_signals is not None
                    else None
                ),
                "not_ingested_reason": item.ingest_reason,
            }
            # PostgreSQL rejects an ON CONFLICT DO UPDATE that touches one key
            # twice, so a repeated (investigation_id, trajectory_id) keeps the
            # last record, as a second call would.
            for item in {
                (i.investigation_id, i.trajectory_id): i
                for i in investigation_trajectories
            }.values()
        ]
        stmt = pg_insert(inv_trajectories_table).values(rows)
        stmt = stmt.on_conflict_do_update(
            index_elements=[
                inv_trajectories_table.c.investigation_id,
                inv_trajectories_table.c.trajectory_id,
            ],
            set_={
                "ingest_status": stmt.excluded.ingest_status,
                "ingestion_source": stmt.excluded.ingestion_source,
                "source_session_id": stmt.excluded.source_session_id,
                "source_trace_ids": stmt.excluded.source_trace_ids,
                "sampling_weight": stmt.excluded.sampling_weight,
                "inclusion_probability": stmt.excluded.inclusion_probability,
                "sampling_signals": stmt.excluded.sampling_signals,
                "not_ingested_reason": stmt.excluded.not_ingested_reason,
            },
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)

    def record_trajectory_bundles(
        self, bundles: Sequence[TrajectoryBundle]
    ) -> None:
        """Save trajectory bundles into `aqa.trajectories`, keeping the best copy.

        Each trajectory keeps one row. A stored copy is replaced only when the
        arriving one ranks strictly better under `compute_manifest_rank`, the
        rule the BigQuery reader and the in-memory store also apply.

        Bundles are written in `(agent, trajectory_id)` order, so two sweeps
        writing overlapping batches lock rows in the same order and cannot
        deadlock. The batch is one transaction, retried up to `_WRITE_ATTEMPTS`
        times.

        Args:
            bundles: Trajectory bundles (manifest + inline steps) to persist.

        Raises:
            DBAPIError: If every attempt fails.
        """
        if not bundles:
            return
        ordered = sorted(
            bundles,
            key=lambda b: (
                b.manifest.observed_agent_key or self._agent_key,
                b.manifest.trajectory_id,
            ),
        )
        for attempt in range(1, _WRITE_ATTEMPTS + 1):
            try:
                self._save_bundles(ordered)
            except DBAPIError as exc:
                if attempt == _WRITE_ATTEMPTS:
                    raise
                logger.warning(
                    "Could not save %d trajectory bundle(s), attempt %d of %d: %s",
                    len(ordered),
                    attempt,
                    _WRITE_ATTEMPTS,
                    exc,
                )
                time.sleep(_RETRY_BACKOFF_SECONDS * attempt)
            else:
                return

    def _save_bundles(self, bundles: Sequence[TrajectoryBundle]) -> None:
        """Save each bundle in one transaction, replacing only worse copies.

        For each bundle:

        1. Insert the row, skipping it if the trajectory is already stored.
           A concurrent insert of the same trajectory makes this wait for
           that transaction, then skip.
        2. If it was skipped, lock the stored row, which now exists.
        3. Replace the stored copy only if the arriving one ranks better.

        Args:
            bundles: Bundles in the order their rows are locked.
        """
        expire_at = dt.datetime.now(dt.UTC) + dt.timedelta(
            days=self._retention_days
        )
        with self._engine.begin() as conn:
            for bundle in bundles:
                agent_key = (
                    bundle.manifest.observed_agent_key or self._agent_key
                )
                values = _build_bundle_values(bundle, agent_key, expire_at)
                inserted = conn.execute(
                    pg_insert(trajectories)
                    .values(**values)
                    .on_conflict_do_nothing(
                        index_elements=[
                            trajectories.c.observed_agent_key,
                            trajectories.c.trajectory_id,
                        ]
                    )
                    .returning(trajectories.c.trajectory_id)
                ).first()
                if inserted is None:
                    self._replace_if_better(conn, bundle, agent_key, values)

    @staticmethod
    def _replace_if_better(
        conn: Connection,
        bundle: TrajectoryBundle,
        agent_key: str,
        values: dict[str, Any],
    ) -> None:
        """Replace the stored copy of a trajectory if `bundle` ranks better.

        Args:
            conn: Connection inside the batch transaction.
            bundle: Arriving bundle.
            agent_key: Agent the trajectory belongs to.
            values: Column values of the arriving bundle.
        """
        key = (
            trajectories.c.observed_agent_key == agent_key,
            trajectories.c.trajectory_id == bundle.manifest.trajectory_id,
        )
        stored = conn.execute(
            select(*_MANIFEST_COLUMNS).where(*key).with_for_update()
        ).first()
        if stored is None:
            # Removed (by retention cleanup) since the insert was skipped.
            conn.execute(pg_insert(trajectories).values(**values))
            return
        if compute_manifest_rank(bundle.manifest) >= compute_manifest_rank(
            _row_to_manifest(stored)
        ):
            return
        replacement = {
            name: value
            for name, value in values.items()
            if name not in ("observed_agent_key", "trajectory_id")
        }
        conn.execute(update(trajectories).where(*key).values(**replacement))


class SqlTrajectoryReader:
    """PostgreSQL-backed implementation of `TrajectoryReader`."""

    def __init__(self, engine: Engine, observed_agent_key: str) -> None:
        """Initialize the trajectory reader for one observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent.
        """
        self._engine = engine
        self._agent_key = observed_agent_key

    def _build_in_insight_exists(self) -> Any:
        """Build an EXISTS predicate checking GIN containment in `insight_occurrences`.

        Returns:
            SQLAlchemy EXISTS expression.
        """
        # Uses PostgreSQL `@>` array containment so `ix_insight_occurrences_trajectory_ids`
        # (GIN index) is eligible.
        traj_array = pg_array([inv_trajectories_table.c.trajectory_id])
        return exists(
            select(literal(1)).where(
                and_(
                    insight_occurrences.c.observed_agent_key == self._agent_key,
                    insight_occurrences.c.investigation_id
                    == inv_trajectories_table.c.investigation_id,
                    insight_occurrences.c.insight_id.is_not(None),
                    insight_occurrences.c.trajectory_ids.op("@>")(traj_array),
                )
            )
        )

    def _build_outcome_expr(self) -> Any:
        """Build the SQL CASE expression computing `TrajectoryProcessingState`.

        Returns:
            SQLAlchemy CASE expression.
        """
        in_insight = self._build_in_insight_exists()
        return case(
            (
                inv_trajectories_table.c.ingest_status
                == IngestStatus.NOT_INGESTED.value,
                literal(TrajectoryProcessingState.NOT_INGESTED.value),
            ),
            (
                in_insight,
                literal(TrajectoryProcessingState.IN_AN_INSIGHT.value),
            ),
            else_=literal(TrajectoryProcessingState.NO_INSIGHT.value),
        )

    def count_daily_outcomes(
        self,
        *,
        window_start: str | None = None,
        window_end: str | None = None,
    ) -> list[DailyOutcome]:
        """Count trajectories per UTC day and processing outcome.

        Groups in the database, as `BigQueryTrajectoryReader` does. The
        estimate is null for a group holding any trajectory without an
        inclusion probability, since its weight is unknown.

        Args:
            window_start: Optional inclusive ISO lower bound on `created_at`.
            window_end: Optional inclusive ISO upper bound on `created_at`.

        Returns:
            List of `DailyOutcome` rows ordered chronologically.
        """
        per_trajectory = select(
            func.date(
                func.timezone("UTC", inv_trajectories_table.c.created_at)
            ).label("day"),
            self._build_outcome_expr().label("outcome"),
            inv_trajectories_table.c.inclusion_probability.label("probability"),
        ).where(inv_trajectories_table.c.observed_agent_key == self._agent_key)
        if start_dt := _parse_iso_datetime(window_start):
            per_trajectory = per_trajectory.where(
                inv_trajectories_table.c.created_at >= start_dt
            )
        if end_dt := _parse_iso_datetime(window_end):
            per_trajectory = per_trajectory.where(
                inv_trajectories_table.c.created_at <= end_dt
            )
        rows_sq = per_trajectory.subquery()
        stmt = (
            select(
                rows_sq.c.day,
                rows_sq.c.outcome,
                func.count().label("trajectories"),
                case(
                    (
                        func.count().filter(rows_sq.c.probability.is_(None))
                        > 0,
                        null(),
                    ),
                    else_=func.sum(1.0 / rows_sq.c.probability),
                ).label("estimated_trajectories"),
            )
            .group_by(rows_sq.c.day, rows_sq.c.outcome)
            .order_by(rows_sq.c.day, rows_sq.c.outcome)
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [
            DailyOutcome(
                day=row.day,
                outcome=TrajectoryProcessingState(row.outcome),
                trajectories=int(row.trajectories),
                estimated_trajectories=(
                    float(row.estimated_trajectories)
                    if row.estimated_trajectories is not None
                    else None
                ),
            )
            for row in rows
        ]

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
        """List investigation trajectories with computed outcomes and pagination.

        Args:
            investigation_id: Optional investigation filter.
            outcome: Optional outcome filter.
            window_start: Optional inclusive ISO lower bound on `created_at`.
            window_end: Optional inclusive ISO upper bound on `created_at`.
            limit: Page size.
            offset: Offset into the ordered result set.

        Returns:
            Tuple of `(views, total_count)`.
        """
        outcome_col = self._build_outcome_expr().label("outcome")
        base = select(inv_trajectories_table, outcome_col).where(
            inv_trajectories_table.c.observed_agent_key == self._agent_key
        )
        if investigation_id:
            base = base.where(
                inv_trajectories_table.c.investigation_id == investigation_id
            )
        if start_dt := _parse_iso_datetime(window_start):
            base = base.where(inv_trajectories_table.c.created_at >= start_dt)
        if end_dt := _parse_iso_datetime(window_end):
            base = base.where(inv_trajectories_table.c.created_at <= end_dt)

        subq = base.subquery()
        filtered = select(subq)
        if outcome is not None:
            filtered = filtered.where(subq.c.outcome == outcome.value)

        count_stmt = select(func.count()).select_from(filtered.subquery())
        page_stmt = (
            filtered.order_by(
                subq.c.created_at.desc(), subq.c.trajectory_id.asc()
            )
            .limit(limit)
            .offset(offset)
        )

        with self._engine.connect() as conn:
            total = int(conn.execute(count_stmt).scalar_one())
            rows = conn.execute(page_stmt).all()

        views = [
            InvestigationTrajectoryView(
                **_row_to_investigation_trajectory(row).model_dump(),
                outcome=TrajectoryProcessingState(row.outcome),
            )
            for row in rows
        ]
        return views, total

    def get_investigation_trajectories(
        self, keys: Sequence[tuple[str, str]]
    ) -> dict[tuple[str, str], InvestigationTrajectory]:
        """Fetch investigation-trajectory records by `(investigation_id, trajectory_id)` keys.

        Args:
            keys: Pairs of `(investigation_id, trajectory_id)`.

        Returns:
            Dict keyed by `(investigation_id, trajectory_id)`.
        """
        if not keys:
            return {}
        stmt = select(inv_trajectories_table).where(
            inv_trajectories_table.c.observed_agent_key == self._agent_key,
            tuple_(
                inv_trajectories_table.c.investigation_id,
                inv_trajectories_table.c.trajectory_id,
            ).in_(list(keys)),
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return {
            (
                row.investigation_id,
                row.trajectory_id,
            ): _row_to_investigation_trajectory(row)
            for row in rows
        }

    def get_trajectory_bundles(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, TrajectoryBundle]:
        """Load full trajectory bundles (manifest + inline steps) in one query.

        Args:
            trajectory_ids: Trajectory identifiers to fetch.

        Returns:
            Dict keyed by `trajectory_id`.
        """
        ids = list(dict.fromkeys(t for t in trajectory_ids if t))
        if not ids:
            return {}
        stmt = select(trajectories).where(
            trajectories.c.observed_agent_key == self._agent_key,
            trajectories.c.trajectory_id.in_(ids),
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()

        bundles: dict[str, TrajectoryBundle] = {}
        for row in rows:
            manifest = _row_to_manifest(row)
            # The JSONB array keeps the order the bundle was written in: root
            # steps, then each subagent's, which all restart at step_index 0.
            steps = tuple(
                _deserialize_step(
                    raw,
                    observed_agent_key=row.observed_agent_key,
                    trajectory_id=row.trajectory_id,
                )
                for raw in (row.steps or [])
            )
            bundles[row.trajectory_id] = TrajectoryBundle(
                manifest=manifest, steps=steps
            )
        return bundles

    def get_trajectory_attachments(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, list[TrajectoryAttachment]]:
        """Load attachment metadata for the requested trajectories.

        Args:
            trajectory_ids: Trajectory identifiers to fetch.

        Returns:
            Dict mapping `trajectory_id` to its list of `TrajectoryAttachment`.
        """
        ids = list(dict.fromkeys(t for t in trajectory_ids if t))
        if not ids:
            return {}
        stmt = select(
            trajectories.c.trajectory_id, trajectories.c.attachments
        ).where(
            trajectories.c.observed_agent_key == self._agent_key,
            trajectories.c.trajectory_id.in_(ids),
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return {
            row.trajectory_id: [
                TrajectoryAttachment.model_validate(a)
                for a in (row.attachments or [])
            ]
            for row in rows
        }

    def list_trajectory_findings(
        self, trajectory_id: str, *, limit: int
    ) -> list[TrajectoryFinding]:
        """List the stored findings about a trajectory, across investigations.

        Reads the agent's tracked occurrences that list the trajectory, so a
        rejected or unjudged candidate gives nothing. An occurrence of a merged
        duplicate counts for the insight it was merged into, as the insight
        reads resolve it.

        Args:
            trajectory_id: The trajectory to look up.
            limit: Maximum occurrences to read, newest first.

        Returns:
            The findings of each such occurrence (`build_trajectory_findings`),
            newest occurrence first and then by occurrence ID.
        """
        named = insights.alias("named")
        owner = insights.alias("owner")
        owner_id = func.coalesce(
            named.c.merged_into_insight_id, insight_occurrences.c.insight_id
        )
        stmt = (
            select(
                insight_occurrences.c.occurrence_id,
                insight_occurrences.c.investigation_id,
                insight_occurrences.c.created_at,
                owner_id.label("owner_id"),
                owner.c.label.label("owner_label"),
            )
            .select_from(
                insight_occurrences.outerjoin(
                    named,
                    and_(
                        named.c.insight_id == insight_occurrences.c.insight_id,
                        named.c.observed_agent_key
                        == insight_occurrences.c.observed_agent_key,
                    ),
                ).outerjoin(
                    owner,
                    and_(
                        owner.c.insight_id == owner_id,
                        owner.c.observed_agent_key
                        == insight_occurrences.c.observed_agent_key,
                    ),
                )
            )
            .where(
                insight_occurrences.c.observed_agent_key == self._agent_key,
                insight_occurrences.c.occurrence_state
                == OccurrenceState.TRACKED.value,
                insight_occurrences.c.insight_id.is_not(None),
                # `@>` lets the GIN index on `trajectory_ids` serve the lookup.
                insight_occurrences.c.trajectory_ids.op("@>")(
                    bindparam(
                        "trajectory_id_array",
                        [trajectory_id],
                        type_=ARRAY(Text),
                    )
                ),
            )
            .order_by(
                insight_occurrences.c.created_at.desc(),
                insight_occurrences.c.occurrence_id.asc(),
            )
            .limit(max(limit, 0))
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
            examples: dict[str, list[FindingExample]] = {}
            if rows:
                finding_rows = conn.execute(
                    select(findings_table)
                    .where(
                        findings_table.c.occurrence_id.in_(
                            [row.occurrence_id for row in rows]
                        ),
                        findings_table.c.trajectory_id == trajectory_id,
                    )
                    .order_by(findings_table.c.finding_id.asc())
                ).all()
                for frow in finding_rows:
                    examples.setdefault(frow.occurrence_id, []).append(
                        FindingExample(
                            finding=Finding(
                                expected_behavior=frow.expected_behavior,
                                actual_behavior=frow.actual_behavior,
                                trajectory_id=frow.trajectory_id,
                                agent_id=frow.attributed_agent_id or "",
                                agent_revision=frow.agent_revision or "",
                            ),
                            trajectory_id=frow.trajectory_id,
                        )
                    )
        found: list[TrajectoryFinding] = []
        for row in rows:
            found += build_trajectory_findings(
                trajectory_id,
                insight_id=row.owner_id,
                insight_label=row.owner_label or "",
                occurrence_id=row.occurrence_id,
                investigation_id=row.investigation_id,
                created_at=row.created_at,
                examples=examples.get(row.occurrence_id, []),
            )
        return found
