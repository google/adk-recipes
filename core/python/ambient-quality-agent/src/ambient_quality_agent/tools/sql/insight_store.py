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

"""Cloud SQL implementations of `InsightStore` and `InsightReader`."""

from __future__ import annotations

import datetime as dt
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.insights import matching
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.models import (
    DailyShareTotal,
    FindingExample,
    Insight,
    InsightDay,
    InsightOccurrence,
    InsightView,
    OccurrenceState,
    ProposedEdit,
    RootCause,
)
from ambient_quality_agent.tools.insights.reader import (
    InsightOrder,
    compute_estimated_share,
    is_counted_investigation,
    is_share_investigation,
)
from ambient_quality_agent.tools.investigations.models import (
    CustomOverrides,
    Investigation,
    InvestigationCounters,
)
from ambient_quality_agent.tools.sql.engine import SCHEMA
from ambient_quality_agent.tools.sql.findings_store import build_finding_row
from ambient_quality_agent.tools.sql.locks import lock_agent
from ambient_quality_agent.tools.sql.schema import (
    findings as findings_table,
)
from ambient_quality_agent.tools.sql.schema import (
    insight_occurrences,
    insights,
    investigations,
    root_causes,
)
from ambient_quality_shared.models import InsightStatus
from sqlalchemy import (
    ARRAY,
    Text,
    and_,
    any_,
    bindparam,
    delete,
    exists,
    func,
    insert,
    literal,
    or_,
    select,
    text,
    update,
)

if TYPE_CHECKING:
    from collections.abc import Mapping, Sequence

    from ambient_quality_agent.tools.insights.clustering import Cluster
    from sqlalchemy import Connection, Engine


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


def _row_to_insight(row: Any) -> Insight:
    """Convert a SQLAlchemy row from `aqa.insights` to `Insight`.

    Args:
        row: Result row from `aqa.insights`.

    Returns:
        `Insight` instance.
    """
    return Insight(
        insight_id=row.insight_id,
        observed_agent_key=row.observed_agent_key,
        agent_id=row.attributed_agent_id or "",
        label=row.label,
        status=InsightStatus(row.status),
        created_at=row.first_seen_at,
        updated_at=row.last_seen_at,
        resolved_at=row.resolved_at,
        dismissed_at=row.dismissed_at,
        merged_into_insight_id=row.merged_into_insight_id,
        merged_at=row.merged_at,
    )


def _row_to_insight_view(row: Any) -> InsightView:
    """Convert a joined `insights` + `insight_stats` row to `InsightView`.

    Args:
        row: SQLAlchemy result row with `insights` and `insight_stats` columns.

    Returns:
        `InsightView` instance.
    """
    return InsightView(
        insight_id=row.insight_id,
        observed_agent_key=row.observed_agent_key,
        agent_id=row.attributed_agent_id or "",
        label=row.label,
        status=InsightStatus(row.status),
        created_at=row.first_seen_at,
        updated_at=row.last_seen_at,
        resolved_at=row.resolved_at,
        dismissed_at=row.dismissed_at,
        merged_into_insight_id=row.merged_into_insight_id,
        merged_at=row.merged_at,
        occurrence_count=int(row.occurrence_count or 0),
        trajectory_count=int(row.trajectory_count or 0),
        estimated_trajectory_count=row.estimated_trajectory_count,
        impact=float(row.impact or 0.0),
        last_investigation_id=row.last_investigation_id,
        last_investigation_at=row.last_investigation_at,
        has_root_cause=bool(row.has_root_cause),
        root_cause_context_ids=list(row.root_cause_conversation_ids or []),
    )


def _row_to_root_cause(row: Any) -> RootCause:
    """Convert a row from `aqa.root_causes` into `RootCause`.

    Args:
        row: SQLAlchemy result row.

    Returns:
        `RootCause` instance.
    """
    edits = [ProposedEdit.model_validate(e) for e in (row.edits or [])]
    return RootCause(
        root_cause_id=row.root_cause_id,
        insight_id=row.insight_id,
        occurrence_id=row.occurrence_id,
        agent_revision=row.agent_revision or "",
        context_id=row.conversation_id or "",
        summary=row.summary,
        edits=edits,
        created_at=row.created_at,
    )


def _build_owned_insight_filter(
    column: Any, observed_agent_key: str, insight_id: str
) -> Any:
    """Build `column = ANY(insight_id and the insights merged into it)`.

    A merged insight owns nothing: its evidence counts for its target, so the
    array is empty when `insight_id` has itself been merged. PostgreSQL
    computes the array once, then looks each ID up in the child
    table's `insight_id` index. A `COALESCE` over a join to `insights`, or an
    `IN (subquery)` the planner may turn into a join, can walk the whole index
    instead.

    Args:
        column: The child table's `insight_id` column.
        observed_agent_key: Key of the observed agent.
        insight_id: Owning insight identifier.

    Returns:
        A boolean SQL expression.
    """
    return column == any_(
        func.array(
            _build_owned_insight_ids(observed_agent_key, [insight_id])
            .with_only_columns(insights.c.insight_id)
            .scalar_subquery()
        )
    )


def _build_owned_insight_ids(
    observed_agent_key: str, insight_ids: Sequence[str]
) -> Any:
    """Build a query of the insight IDs that `insight_ids` own.

    Each unmerged insight owns itself and every insight merged into it; a
    merged insight owns nothing. Both branches are index lookups on
    `insights` (its primary key and `ix_insights_merged_into`).

    Args:
        observed_agent_key: Key of the observed agent.
        insight_ids: Owning insight identifiers.

    Returns:
        A select of `insight_id` and, as `owner_id`, the owning insight.
    """
    owner = func.coalesce(
        insights.c.merged_into_insight_id, insights.c.insight_id
    )
    return select(insights.c.insight_id, owner.label("owner_id")).where(
        insights.c.observed_agent_key == observed_agent_key,
        or_(
            and_(
                insights.c.insight_id.in_(insight_ids),
                insights.c.merged_into_insight_id.is_(None),
            ),
            insights.c.merged_into_insight_id.in_(insight_ids),
        ),
    )


_SHARE_RULE_COLUMNS = (
    investigations.c.investigation_id,
    investigations.c.trigger_type,
    investigations.c.window_end,
    investigations.c.counters,
    investigations.c.custom_overrides,
    investigations.c.effective_config[
        "investigation_selector_sql"
    ].astext.label("stored_selector"),
)
"""Columns `is_share_investigation` and `is_counted_investigation` read."""


def _row_to_rule_investigation(
    row: Any, observed_agent_key: str
) -> Investigation:
    """Build the part of an `Investigation` the share and counting rules read.

    Reads `counters` and `custom_overrides` under their Python field names, as
    `SqlInvestigationStore` writes them.

    Args:
        row: Row of `_SHARE_RULE_COLUMNS`.
        observed_agent_key: Key of the observed agent.

    Returns:
        An `Investigation` with only the fields the rules read filled in.
    """
    return Investigation(
        investigation_id=row.investigation_id,
        observed_agent_key=observed_agent_key,
        trigger_type=row.trigger_type,
        window_end=row.window_end.isoformat(),
        counters=InvestigationCounters.model_validate(row.counters or {}),
        custom_overrides=(
            CustomOverrides.model_validate(row.custom_overrides)
            if row.custom_overrides
            else None
        ),
        effective_config=(
            {"investigation_selector_sql": row.stored_selector}
            if row.stored_selector
            else {}
        ),
    )


class SqlInsightStore:
    """PostgreSQL-backed implementation of `InsightStore`.

    Every write that changes more than one row, or reads before it writes,
    first takes the agent lock (`lock_agent`), so one agent's insight writes
    run one at a time and cannot deadlock each other. Within that,
    `save_investigation_result` and `merge_insight` also lock the insight rows
    they change in sorted `insight_id` order (`SELECT ... FOR UPDATE`).
    """

    def __init__(
        self,
        engine: Engine,
        observed_agent_key: str,
        *,
        matcher: matching.Matcher | None = None,
    ) -> None:
        """Initialize the insight store for one observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent.
            matcher: Same-issue judge for `find_existing_insights`. Defaults
                to `matching.match_all_candidates`.
        """
        self._engine = engine
        self._agent_key = observed_agent_key
        self._matcher = matcher or matching.match_all_candidates

    def list_open_insights(self) -> list[Insight]:
        """List non-resolved, non-merged insights for this agent, newest first.

        Dismissed insights are included so matching can keep suppressing them.

        Returns:
            List of open `Insight` records.
        """
        stmt = (
            select(insights)
            .where(
                insights.c.observed_agent_key == self._agent_key,
                insights.c.status != InsightStatus.RESOLVED.value,
                insights.c.merged_into_insight_id.is_(None),
            )
            .order_by(
                insights.c.last_seen_at.desc(),
                insights.c.insight_id.asc(),
            )
        )
        with self._engine.connect() as conn:
            return [_row_to_insight(row) for row in conn.execute(stmt)]

    def find_existing_insights(
        self, candidates: Sequence[Cluster]
    ) -> dict[int, str | None]:
        """Match candidate clusters against open insights of the same agent.

        `matching.match_candidates_by_scope` compares each candidate only with
        insights attributed to the same agent. Scope is taken from
        `Cluster.agent_id` and `Insight.agent_id`, defaulting to this store's
        root agent when empty.

        Args:
            candidates: Candidate clusters from correlation.

        Returns:
            Mapping from candidate index to matched `insight_id`, or `None`.

        Raises:
            Exception: The exception raised by the matcher, if it failed for
                every agent it was called for.
        """
        if not candidates:
            return {}
        open_insights = self.list_open_insights()
        if not open_insights:
            return dict.fromkeys(range(len(candidates)))
        hits = matching.match_candidates_by_scope(
            [(c.agent_id or self._agent_key, c.label) for c in candidates],
            [(i.agent_id or self._agent_key, i.label) for i in open_insights],
            self._matcher,
        )
        return {
            index: (open_insights[hit].insight_id if hit is not None else None)
            for index, hit in hits.items()
        }

    def save_investigation_result(
        self,
        new_insights: Sequence[Insight],
        seen_insight_ids: Sequence[str],
        recurring_insight_ids: Sequence[str],
        occurrences: Sequence[InsightOccurrence],
        now: dt.datetime,
        *,
        relabelled: Mapping[str, str] | None = None,
    ) -> None:
        """Persist sweep results (insights, occurrences, findings) in one transaction.

        Takes the agent lock, then locks touched existing insight rows in
        sorted `insight_id` order, resolves merge pointers so occurrences and
        updates land on the merge target, inserts new
        insights/occurrences/findings, and updates existing insights'
        `last_seen_at`, `status`, and optional labels.

        Args:
            new_insights: Newly discovered `Insight` rows to insert.
            seen_insight_ids: Existing insight IDs matched in this sweep.
            recurring_insight_ids: Subset of `seen_insight_ids` promoted to `RECURRING`.
            occurrences: `InsightOccurrence` records (including `examples` saved to `findings`).
            now: UTC timestamp for the sweep.
            relabelled: Optional mapping of `insight_id` to refined label.
        """
        relabel_map = dict(relabelled or {})
        touched_ids = sorted(
            {
                *seen_insight_ids,
                *recurring_insight_ids,
                *relabel_map.keys(),
                *(o.insight_id for o in occurrences if o.insight_id),
            }
        )

        with self._engine.begin() as conn:
            lock_agent(conn, self._agent_key)
            # 1. Lock existing referenced insights in sorted order and resolve merge targets.
            merge_target: dict[str, str] = {}
            if touched_ids:
                locked_rows = conn.execute(
                    select(
                        insights.c.insight_id,
                        insights.c.merged_into_insight_id,
                    )
                    .where(
                        insights.c.observed_agent_key == self._agent_key,
                        insights.c.insight_id.in_(touched_ids),
                    )
                    .order_by(insights.c.insight_id.asc())
                    .with_for_update()
                ).all()
                for row in locked_rows:
                    if row.merged_into_insight_id:
                        merge_target[row.insight_id] = (
                            row.merged_into_insight_id
                        )

            def _resolve(iid: str) -> str:
                return merge_target.get(iid, iid)

            # 2. Insert new insights.
            if new_insights:
                conn.execute(
                    insert(insights),
                    [
                        {
                            "insight_id": item.insight_id,
                            "observed_agent_key": item.observed_agent_key
                            or self._agent_key,
                            "attributed_agent_id": item.agent_id,
                            "label": item.label,
                            "status": str(item.status),
                            "first_seen_at": item.created_at,
                            "last_seen_at": item.updated_at,
                            "resolved_at": item.resolved_at,
                            "dismissed_at": item.dismissed_at,
                            "merged_into_insight_id": item.merged_into_insight_id,
                            "merged_at": item.merged_at,
                        }
                        for item in new_insights
                    ],
                )

            # 3. Insert occurrences and their normalized findings rows.
            if occurrences:
                occ_rows: list[dict[str, Any]] = []
                finding_rows: list[dict[str, Any]] = []
                for occ in occurrences:
                    resolved_iid = (
                        _resolve(occ.insight_id)
                        if occ.insight_id is not None
                        else None
                    )
                    occ_rows.append(
                        {
                            "occurrence_id": occ.occurrence_id,
                            "insight_id": resolved_iid,
                            "occurrence_state": str(occ.occurrence_state),
                            "investigation_id": occ.investigation_id,
                            "observed_agent_key": occ.observed_agent_key
                            or self._agent_key,
                            "created_at": occ.created_at,
                            "agent_revision": occ.agent_revision or None,
                            "analysis_mode": occ.analysis_mode or None,
                            "label": occ.label or None,
                            "finding_count": occ.finding_count,
                            "trajectory_ids": list(occ.trajectory_ids),
                            "estimated_trajectory_count": (
                                occ.estimated_trajectory_count
                            ),
                        }
                    )
                    finding_rows.extend(
                        build_finding_row(
                            occ.occurrence_id,
                            ex.finding,
                            trajectory_id=ex.trajectory_id,
                        )
                        for ex in occ.examples
                    )
                conn.execute(insert(insight_occurrences), occ_rows)
                if finding_rows:
                    conn.execute(insert(findings_table), finding_rows)

            # 4. Update existing seen / recurring / relabelled insights.
            resolved_seen = sorted({_resolve(i) for i in seen_insight_ids})
            resolved_recurring = {_resolve(i) for i in recurring_insight_ids}
            resolved_relabel = {_resolve(k): v for k, v in relabel_map.items()}
            for iid in resolved_seen:
                values: dict[str, Any] = {"last_seen_at": now}
                if iid in resolved_recurring:
                    values["status"] = InsightStatus.RECURRING.value
                if iid in resolved_relabel:
                    values["label"] = resolved_relabel[iid]
                conn.execute(
                    update(insights)
                    .where(
                        insights.c.observed_agent_key == self._agent_key,
                        insights.c.insight_id == iid,
                    )
                    .values(**values)
                )

    def resolve_stale_insights(
        self, now: dt.datetime, window_days: int
    ) -> None:
        """Mark open insights unseen for `window_days` as `RESOLVED`.

        Args:
            now: Reference UTC timestamp.
            window_days: Number of days without activity before resolving.
        """
        if window_days <= 0:
            return
        cutoff = now - dt.timedelta(days=window_days)
        stmt = (
            update(insights)
            .where(
                insights.c.observed_agent_key == self._agent_key,
                insights.c.status != InsightStatus.RESOLVED.value,
                insights.c.merged_into_insight_id.is_(None),
                insights.c.last_seen_at < cutoff,
            )
            .values(status=InsightStatus.RESOLVED.value, resolved_at=now)
        )
        with self._engine.begin() as conn:
            lock_agent(conn, self._agent_key)
            conn.execute(stmt)

    def dismiss_insight(self, insight_id: str) -> bool:
        """Idempotently dismiss an insight by stamping `dismissed_at`.

        Args:
            insight_id: Identifier of the insight to dismiss.

        Returns:
            True if a matching insight existed, False otherwise.
        """
        now = dt.datetime.now(dt.UTC)
        stmt = (
            update(insights)
            .where(
                insights.c.observed_agent_key == self._agent_key,
                insights.c.insight_id == insight_id,
            )
            .values(dismissed_at=func.coalesce(insights.c.dismissed_at, now))
        )
        with self._engine.begin() as conn:
            result = conn.execute(stmt)
        return bool(result.rowcount)

    def merge_insight(self, *, insight_id: str, target_insight_id: str) -> bool:
        """Merge `insight_id` into `target_insight_id` using pointer-only merge.

        Refuses self-merge and already-merged source/target insights, takes
        the agent lock, locks both rows in sorted order, flattens transitive
        merge chains, and widens the target's `(first_seen_at, last_seen_at)`
        range.

        Args:
            insight_id: Source duplicate insight ID.
            target_insight_id: Target canonical insight ID.

        Returns:
            True if the merge succeeded, False if rejected or not found.
        """
        if not insight_id or not target_insight_id:
            return False
        if insight_id == target_insight_id:
            return False

        now = dt.datetime.now(dt.UTC)
        pair = sorted([insight_id, target_insight_id])

        with self._engine.begin() as conn:
            lock_agent(conn, self._agent_key)
            locked = conn.execute(
                select(
                    insights.c.insight_id,
                    insights.c.first_seen_at,
                    insights.c.last_seen_at,
                    insights.c.merged_into_insight_id,
                )
                .where(
                    insights.c.observed_agent_key == self._agent_key,
                    insights.c.insight_id.in_(pair),
                )
                .order_by(insights.c.insight_id.asc())
                .with_for_update()
            ).all()
            by_id = {row.insight_id: row for row in locked}
            src = by_id.get(insight_id)
            tgt = by_id.get(target_insight_id)
            if src is None or tgt is None:
                return False
            if src.merged_into_insight_id is not None:
                return False
            if tgt.merged_into_insight_id is not None:
                return False

            # Repoint source and flatten any transitive children pointing at source.
            conn.execute(
                update(insights)
                .where(
                    insights.c.observed_agent_key == self._agent_key,
                    or_(
                        insights.c.insight_id == insight_id,
                        insights.c.merged_into_insight_id == insight_id,
                    ),
                )
                .values(
                    merged_into_insight_id=target_insight_id,
                    merged_at=func.coalesce(insights.c.merged_at, now),
                )
            )

            # Widen the target's time range to cover the source.
            widened_first = min(tgt.first_seen_at, src.first_seen_at)
            widened_last = max(tgt.last_seen_at, src.last_seen_at)
            conn.execute(
                update(insights)
                .where(
                    insights.c.observed_agent_key == self._agent_key,
                    insights.c.insight_id == target_insight_id,
                )
                .values(
                    first_seen_at=widened_first,
                    last_seen_at=widened_last,
                )
            )
        return True

    def delete_failed_insights(self, investigation_id: str) -> None:
        """Delete occurrences for a failed investigation and any orphaned insights.

        An insight is orphaned when neither it nor any insight merged into it
        has an occurrence left: `insight_stats` counts a merged insight's
        occurrences toward its target, and the merged rows reference the
        target. Foreign keys (`ON DELETE CASCADE`) automatically remove child
        `findings` and the orphans' `root_causes`.

        Args:
            investigation_id: Failed investigation identifier.
        """
        with self._engine.begin() as conn:
            lock_agent(conn, self._agent_key)
            conn.execute(
                delete(insight_occurrences).where(
                    insight_occurrences.c.observed_agent_key == self._agent_key,
                    insight_occurrences.c.investigation_id == investigation_id,
                )
            )
            has_occ = exists(
                select(literal(1)).where(
                    insight_occurrences.c.insight_id == insights.c.insight_id
                )
            )
            child = insights.alias("child")
            has_child_occ = exists(
                select(literal(1))
                .select_from(
                    child.join(
                        insight_occurrences,
                        insight_occurrences.c.insight_id == child.c.insight_id,
                    )
                )
                .where(child.c.merged_into_insight_id == insights.c.insight_id)
            )
            conn.execute(
                delete(insights).where(
                    insights.c.observed_agent_key == self._agent_key,
                    ~has_occ,
                    ~has_child_occ,
                )
            )


class SqlInsightReader:
    """PostgreSQL-backed implementation of `InsightReader`."""

    def __init__(self, engine: Engine, observed_agent_key: str) -> None:
        """Initialize the insight reader for one observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent.
        """
        self._engine = engine
        self._agent_key = observed_agent_key

    def _build_filtered_insights_query(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        day: str | None = None,
        query: str | None = None,
    ) -> tuple[str, dict[str, Any]]:
        """Build the WHERE clause and bind parameters for `list_insights` / counts.

        Args:
            statuses: Optional status filter.
            investigation_id: Optional investigation filter.
            window_start: Optional inclusive lower bound on `last_seen_at`.
            window_end: Optional inclusive upper bound on `last_seen_at`.
            has_root_cause: Optional root cause filter.
            day: Optional UTC day (`YYYY-MM-DD`) filter.
            query: Optional case-insensitive label substring or ID prefix.

        Returns:
            Tuple of `(where_sql, params)`.
        """
        clauses = [
            "i.observed_agent_key = :agent_key",
            "i.dismissed_at IS NULL",
            "i.merged_into_insight_id IS NULL",
        ]
        params: dict[str, Any] = {"agent_key": self._agent_key}

        if day:
            # With a day, statuses name the change that happened on it (created
            # or resolved), not the insight's current status.
            wanted = {str(s) for s in statuses} if statuses else None
            day_clauses = []
            if wanted is None or InsightStatus.NEW.value in wanted:
                day_clauses.append(
                    "DATE(i.first_seen_at AT TIME ZONE 'UTC') = :day"
                )
            if wanted is None or InsightStatus.RESOLVED.value in wanted:
                day_clauses.append(
                    "DATE(i.resolved_at AT TIME ZONE 'UTC') = :day"
                )
            clauses.append(
                f"({' OR '.join(day_clauses)})" if day_clauses else "FALSE"
            )
            params["day"] = dt.date.fromisoformat(day)
        elif statuses:
            clauses.append("i.status = ANY(:statuses)")
            params["statuses"] = [str(s) for s in statuses]

        if investigation_id:
            clauses.append(
                f"EXISTS (SELECT 1 FROM {SCHEMA}.insight_occurrences o "  # noqa: S608
                f"LEFT JOIN {SCHEMA}.insights m "
                "ON m.insight_id = o.insight_id "
                "AND m.observed_agent_key = o.observed_agent_key "
                "WHERE o.observed_agent_key = :agent_key "
                "AND o.investigation_id = :inv_id "
                "AND o.occurrence_state = 'TRACKED' "
                "AND COALESCE(m.merged_into_insight_id, o.insight_id) = i.insight_id)"
            )
            params["inv_id"] = investigation_id

        if start_dt := _parse_iso_datetime(window_start):
            clauses.append("i.last_seen_at >= :window_start")
            params["window_start"] = start_dt

        if end_dt := _parse_iso_datetime(window_end):
            clauses.append("i.last_seen_at <= :window_end")
            params["window_end"] = end_dt

        if has_root_cause is not None:
            # Checked against `root_causes` directly, so a count needs no join
            # to `insight_stats`, which aggregates the agent's whole evidence.
            # Listed insights are never merged, so they own their own root
            # causes and those of insights merged into them.
            owns_root_cause = (
                f"(EXISTS (SELECT 1 FROM {SCHEMA}.root_causes rc "  # noqa: S608 - trusted identifiers and fixed SQL
                "WHERE rc.insight_id = i.insight_id) "
                f"OR EXISTS (SELECT 1 FROM {SCHEMA}.insights rm "
                f"JOIN {SCHEMA}.root_causes rc ON rc.insight_id = rm.insight_id "
                "WHERE rm.merged_into_insight_id = i.insight_id))"
            )
            clauses.append(
                owns_root_cause if has_root_cause else f"NOT {owns_root_cause}"
            )

        if query and query.strip():
            # STRPOS and STARTS_WITH match the text literally, so `%` and `_`
            # in a search are not wildcards.
            clauses.append(
                "(STRPOS(LOWER(i.label), :q) > 0 "
                "OR STARTS_WITH(LOWER(i.insight_id), :q))"
            )
            params["q"] = query.strip().lower()

        return " AND ".join(clauses), params

    def list_insights(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        limit: int,
        offset: int,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        order_by: InsightOrder = InsightOrder.RECENT,
        day: str | None = None,
        query: str | None = None,
    ) -> tuple[list[InsightView], int]:
        """List active insights joined with `aqa.insight_stats` and paginated.

        Args:
            statuses: Optional status filter.
            investigation_id: Optional investigation filter.
            limit: Maximum rows to return.
            offset: Offset into the ordered result set.
            window_start: Optional inclusive lower bound on `last_seen_at`.
            window_end: Optional inclusive upper bound on `last_seen_at`.
            has_root_cause: Optional root cause filter.
            order_by: Sort order (`RECENT` or `IMPACT`).
            day: Optional UTC day filter.
            query: Optional case-insensitive label substring or ID prefix.

        Returns:
            Tuple of `(views, total_count)`.
        """
        where_sql, params = self._build_filtered_insights_query(
            statuses=statuses,
            investigation_id=investigation_id,
            window_start=window_start,
            window_end=window_end,
            has_root_cause=has_root_cause,
            day=day,
            query=query,
        )
        order_sql = (
            "COALESCE(s.impact, 0) DESC, i.insight_id ASC"
            if order_by == InsightOrder.IMPACT
            else "i.last_seen_at DESC, i.insight_id ASC"
        )
        join_sql = (
            f"FROM {SCHEMA}.insights i "
            f"LEFT JOIN {SCHEMA}.insight_stats s "
            "ON s.insight_id = i.insight_id "
            "AND s.observed_agent_key = i.observed_agent_key "
            f"WHERE {where_sql}"
        )
        count_sql = (
            f"SELECT COUNT(*) FROM {SCHEMA}.insights i WHERE {where_sql}"  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        )
        page_sql = (
            "SELECT i.insight_id, i.observed_agent_key, i.attributed_agent_id, "
            "i.label, i.status, i.first_seen_at, i.last_seen_at, "
            "i.resolved_at, i.dismissed_at, i.merged_into_insight_id, "
            "i.merged_at, s.occurrence_count, s.trajectory_count, "
            "s.estimated_trajectory_count, s.impact, s.last_investigation_id, "
            "s.last_investigation_at, s.has_root_cause, "
            f"s.root_cause_conversation_ids {join_sql} "
            f"ORDER BY {order_sql} LIMIT :limit OFFSET :offset"
        )
        page_params = {**params, "limit": limit, "offset": offset}

        with self._engine.connect() as conn:
            total = int(conn.execute(text(count_sql), params).scalar_one())
            rows = conn.execute(text(page_sql), page_params).all()
            views = self._compute_estimated_shares(
                conn,
                [_row_to_insight_view(row) for row in rows],
                investigation_id=investigation_id,
            )
        return views, total

    def count_affected_conversations(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        day: str | None = None,
        query: str | None = None,
    ) -> int:
        """Count distinct trajectory IDs across occurrences of matching insights.

        Args:
            statuses: Optional status filter.
            investigation_id: Optional investigation filter.
            window_start: Optional inclusive lower bound on `last_seen_at`.
            window_end: Optional inclusive upper bound on `last_seen_at`.
            has_root_cause: Optional root cause filter.
            day: Optional UTC day filter.
            query: Optional case-insensitive label substring or ID prefix.

        Returns:
            Count of distinct affected trajectories.
        """
        where_sql, params = self._build_filtered_insights_query(
            statuses=statuses,
            investigation_id=investigation_id,
            window_start=window_start,
            window_end=window_end,
            has_root_cause=has_root_cause,
            day=day,
            query=query,
        )
        sql = (
            f"WITH matching_insights AS ("  # noqa: S608
            f"  SELECT i.insight_id "
            f"  FROM {SCHEMA}.insights i "
            f"  WHERE {where_sql}"
            f") "
            f"SELECT COUNT(DISTINCT tid) "
            f"FROM {SCHEMA}.insight_occurrences o "
            f"LEFT JOIN {SCHEMA}.insights m "
            f"  ON m.insight_id = o.insight_id "
            f" AND m.observed_agent_key = o.observed_agent_key "
            f"JOIN matching_insights mi "
            f"  ON mi.insight_id = COALESCE(m.merged_into_insight_id, o.insight_id), "
            f"LATERAL UNNEST(o.trajectory_ids) AS tid "
            f"WHERE o.observed_agent_key = :agent_key "
            f"  AND o.occurrence_state = 'TRACKED'"
        )
        with self._engine.connect() as conn:
            return int(conn.execute(text(sql), params).scalar_one() or 0)

    def get_insight(self, insight_id: str) -> InsightView | None:
        """Fetch a single insight (including dismissed or merged) with stats.

        Args:
            insight_id: Insight identifier.

        Returns:
            `InsightView`, or `None` if not found.
        """
        sql = (
            "SELECT i.insight_id, i.observed_agent_key, i.attributed_agent_id, "  # noqa: S608
            "i.label, i.status, i.first_seen_at, i.last_seen_at, "
            "i.resolved_at, i.dismissed_at, i.merged_into_insight_id, "
            "i.merged_at, s.occurrence_count, s.trajectory_count, "
            "s.estimated_trajectory_count, s.impact, s.last_investigation_id, "
            "s.last_investigation_at, s.has_root_cause, "
            f"s.root_cause_conversation_ids "
            f"FROM {SCHEMA}.insights i "
            f"LEFT JOIN {SCHEMA}.insight_stats s "
            "ON s.insight_id = i.insight_id "
            "AND s.observed_agent_key = i.observed_agent_key "
            "WHERE i.observed_agent_key = :agent_key "
            "AND i.insight_id = :insight_id"
        )
        with self._engine.connect() as conn:
            row = conn.execute(
                text(sql),
                {"agent_key": self._agent_key, "insight_id": insight_id},
            ).first()
            if row is None:
                return None
            (view,) = self._compute_estimated_shares(
                conn, [_row_to_insight_view(row)]
            )
        return view

    def _list_share_windows(
        self, conn: Connection
    ) -> dict[str, tuple[dt.datetime, int]]:
        """List the investigations an insight's share is estimated from.

        Args:
            conn: Open connection.

        Returns:
            For each of this agent's investigations `is_share_investigation`
            accepts, its window end and `trajectories_scanned`, keyed by id.
        """
        rows = conn.execute(
            select(*_SHARE_RULE_COLUMNS).where(
                investigations.c.observed_agent_key == self._agent_key,
                investigations.c.window_end.is_not(None),
            )
        ).all()
        windows: dict[str, tuple[dt.datetime, int]] = {}
        for row in rows:
            investigation = _row_to_rule_investigation(row, self._agent_key)
            if is_share_investigation(investigation):
                windows[row.investigation_id] = (
                    row.window_end,
                    investigation.counters.trajectories_scanned,
                )
        return windows

    def _compute_estimated_shares(
        self,
        conn: Connection,
        views: list[InsightView],
        *,
        investigation_id: str | None = None,
    ) -> list[InsightView]:
        """Fill in `estimated_share` on insight views with `compute_estimated_share`.

        Args:
            conn: Open connection.
            views: Insight views to complete.
            investigation_id: When set, the share in that investigation alone.

        Returns:
            The views with `estimated_share` set, in the same order.
        """
        if not views:
            return views
        # Two steps, so the occurrence lookup is `insight_id = ANY(:ids)` on
        # its index rather than a join the planner may run as a full walk.
        owner_by_id = dict(
            conn.execute(
                _build_owned_insight_ids(
                    self._agent_key, [v.insight_id for v in views]
                )
            ).all()
        )
        stmt = select(
            insight_occurrences.c.insight_id,
            insight_occurrences.c.occurrence_id,
            insight_occurrences.c.investigation_id,
            insight_occurrences.c.created_at,
            insight_occurrences.c.estimated_trajectory_count,
        ).where(
            insight_occurrences.c.insight_id
            == any_(
                bindparam("owned_ids", list(owner_by_id), type_=ARRAY(Text))
            ),
            insight_occurrences.c.observed_agent_key == self._agent_key,
            insight_occurrences.c.occurrence_state
            == OccurrenceState.TRACKED.value,
            insight_occurrences.c.estimated_trajectory_count.is_not(None),
        )
        if investigation_id:
            stmt = stmt.where(
                insight_occurrences.c.investigation_id == investigation_id
            )
        rows = conn.execute(stmt).all() if owner_by_id else []
        owned: dict[str, list[InsightOccurrence]] = {}
        for row in rows:
            owner_id = owner_by_id[row.insight_id]
            owned.setdefault(owner_id, []).append(
                InsightOccurrence(
                    occurrence_id=row.occurrence_id,
                    insight_id=owner_id,
                    occurrence_state=OccurrenceState.TRACKED,
                    investigation_id=row.investigation_id,
                    created_at=row.created_at,
                    observed_agent_key=self._agent_key,
                    label="",
                    estimated_trajectory_count=row.estimated_trajectory_count,
                )
            )
        windows = self._list_share_windows(conn) if owned else {}
        return [
            view.model_copy(
                update={
                    "estimated_share": compute_estimated_share(
                        owned.get(view.insight_id, []),
                        windows,
                        investigation_id=investigation_id,
                    )
                }
            )
            for view in views
        ]

    def count_unseen_insights(
        self, pairs: Sequence[tuple[str, str]]
    ) -> dict[str, int]:
        """Count the insights an earlier investigation saw and a later one did not.

        An insight counts when it is neither dismissed nor merged, as
        `list_insights` lists them; an occurrence of a merged insight counts
        for the insight it was merged into.

        Args:
            pairs: Tuples of ``(investigation_id, earlier_investigation_id)``.

        Returns:
            Dictionary from the investigation ID of each pair to the number of
            insights its earlier investigation saw and it did not.
        """
        if not pairs:
            return {}
        ids = sorted({i for pair in pairs for i in pair})
        sql = (
            "SELECT DISTINCT o.investigation_id, i.insight_id "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
            f"FROM {SCHEMA}.insight_occurrences o "
            f"JOIN {SCHEMA}.insights m "
            "ON m.insight_id = o.insight_id "
            "AND m.observed_agent_key = o.observed_agent_key "
            f"JOIN {SCHEMA}.insights i "
            "ON i.insight_id = COALESCE(m.merged_into_insight_id, o.insight_id) "
            "AND i.observed_agent_key = o.observed_agent_key "
            "WHERE o.observed_agent_key = :agent_key "
            "AND o.investigation_id = ANY(:ids) "
            "AND o.occurrence_state = 'TRACKED' "
            "AND i.dismissed_at IS NULL "
            "AND i.merged_into_insight_id IS NULL"
        )
        seen: dict[str, set[str]] = {i: set() for i in ids}
        with self._engine.connect() as conn:
            for row in conn.execute(
                text(sql), {"agent_key": self._agent_key, "ids": ids}
            ):
                seen[row.investigation_id].add(row.insight_id)
        return {
            investigation_id: len(seen[earlier_id] - seen[investigation_id])
            for investigation_id, earlier_id in pairs
        }

    def list_daily_totals(
        self, *, start_day: dt.date, end_day: dt.date, ambient: bool | None
    ) -> list[DailyShareTotal]:
        """List the counted investigations of each UTC day in a range.

        Args:
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `is_counted_investigation` counts.

        Returns:
            One entry per day with at least one counted investigation, oldest
            first.
        """
        with self._engine.connect() as conn:
            counted = self._list_counted_investigations(
                conn, start_day, end_day, ambient
            )
        totals: dict[dt.date, DailyShareTotal] = {}
        for day, is_share, scanned in counted.values():
            total = totals.setdefault(day, DailyShareTotal(day=day))
            total.investigations += 1
            if is_share:
                total.share_investigations += 1
                total.trajectories_scanned += scanned
        return [totals[day] for day in sorted(totals)]

    def get_insight_daily(
        self,
        insight_ids: Sequence[str],
        *,
        start_day: dt.date,
        end_day: dt.date,
        ambient: bool | None,
    ) -> dict[str, list[InsightDay]]:
        """Load what the counted investigations of each UTC day saw of each insight.

        Args:
            insight_ids: Insights to look up; empty costs no query.
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `is_counted_investigation` counts.

        Returns:
            For each named insight seen in the range, its days oldest first,
            keyed by insight ID.
        """
        if not insight_ids:
            return {}
        with self._engine.connect() as conn:
            counted = self._list_counted_investigations(
                conn, start_day, end_day, ambient
            )
            owner_by_id = dict(
                conn.execute(
                    _build_owned_insight_ids(self._agent_key, list(insight_ids))
                ).all()
            )
            if not counted or not owner_by_id:
                return {}
            rows = conn.execute(
                select(
                    insight_occurrences.c.insight_id,
                    insight_occurrences.c.investigation_id,
                    func.coalesce(
                        func.cardinality(insight_occurrences.c.trajectory_ids),
                        0,
                    ).label("trajectory_count"),
                    insight_occurrences.c.estimated_trajectory_count,
                ).where(
                    insight_occurrences.c.insight_id
                    == any_(
                        bindparam(
                            "owned_ids", list(owner_by_id), type_=ARRAY(Text)
                        )
                    ),
                    insight_occurrences.c.observed_agent_key == self._agent_key,
                    insight_occurrences.c.occurrence_state
                    == OccurrenceState.TRACKED.value,
                    insight_occurrences.c.investigation_id
                    == any_(
                        bindparam(
                            "counted_ids", list(counted), type_=ARRAY(Text)
                        )
                    ),
                )
            ).all()
        days: dict[str, dict[dt.date, InsightDay]] = {}
        seen: dict[tuple[str, dt.date], set[str]] = {}
        for row in rows:
            owner_id = owner_by_id[row.insight_id]
            day, is_share, _ = counted[row.investigation_id]
            point = days.setdefault(owner_id, {}).setdefault(
                day, InsightDay(day=day)
            )
            point.trajectory_count += int(row.trajectory_count)
            if is_share and row.estimated_trajectory_count is not None:
                point.estimated_trajectory_count = (
                    point.estimated_trajectory_count or 0.0
                ) + row.estimated_trajectory_count
            investigations_seen = seen.setdefault((owner_id, day), set())
            investigations_seen.add(row.investigation_id)
            point.investigations = len(investigations_seen)
        return {
            owner_id: [by_day[day] for day in sorted(by_day)]
            for owner_id, by_day in days.items()
        }

    def _list_counted_investigations(
        self,
        conn: Connection,
        start_day: dt.date,
        end_day: dt.date,
        ambient: bool | None,
    ) -> dict[str, tuple[dt.date, bool, int]]:
        """List the investigations the per-day figures of a range count.

        Reads the rows from the database and applies `is_counted_investigation`
        and `is_share_investigation` in Python, so the rules stay those of the
        other readers.

        Args:
            conn: Open connection.
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `is_counted_investigation` counts.

        Returns:
            For each of this agent's counted investigations whose window ended
            in the range: the UTC day of its window end, whether
            `is_share_investigation` accepts it, and its
            `trajectories_scanned`, keyed by id.
        """
        range_start = dt.datetime.combine(start_day, dt.time(), tzinfo=dt.UTC)
        range_end = dt.datetime.combine(
            end_day + dt.timedelta(days=1), dt.time(), tzinfo=dt.UTC
        )
        rows = conn.execute(
            select(*_SHARE_RULE_COLUMNS).where(
                investigations.c.observed_agent_key == self._agent_key,
                investigations.c.window_end >= range_start,
                investigations.c.window_end < range_end,
            )
        ).all()
        counted: dict[str, tuple[dt.date, bool, int]] = {}
        for row in rows:
            investigation = _row_to_rule_investigation(row, self._agent_key)
            if not is_counted_investigation(investigation, ambient):
                continue
            counted[row.investigation_id] = (
                row.window_end.astimezone(dt.UTC).date(),
                is_share_investigation(investigation),
                investigation.counters.trajectories_scanned,
            )
        return counted

    def get_insight_with_occurrences(
        self,
        *,
        insight_id: str,
        investigation_id: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[InsightView, list[InsightOccurrence], int] | None:
        """Fetch an insight view together with its paginated occurrences.

        Args:
            insight_id: Insight identifier.
            investigation_id: Optional investigation filter.
            limit: Maximum occurrences to return.
            offset: Offset into the occurrence list.

        Returns:
            Tuple of `(view, occurrences, total_occurrences)`, or `None`.
        """
        view = self.get_insight(insight_id)
        if view is None:
            return None
        occurrences, total = self.list_occurrences(
            insight_id=insight_id,
            investigation_id=investigation_id,
            limit=limit,
            offset=offset,
        )
        return view, occurrences, total

    def list_occurrences(
        self,
        *,
        insight_id: str | None = None,
        investigation_id: str | None = None,
        occurrence_id: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[list[InsightOccurrence], int]:
        """List occurrences with hydrated `examples` loaded from `aqa.findings`.

        Resolves merge ownership when `insight_id` is provided so occurrences
        from merged duplicates appear under the merge target.

        Args:
            insight_id: Optional insight owner filter.
            investigation_id: Optional investigation filter.
            occurrence_id: Optional single-occurrence filter.
            limit: Maximum occurrences to return.
            offset: Offset into the ordered list.

        Returns:
            Tuple of `(occurrences, total_count)`.

        Raises:
            ValueError: If neither `insight_id` nor `occurrence_id` is given.
        """
        if not insight_id and not occurrence_id:
            raise ValueError(
                "list_occurrences requires insight_id or occurrence_id."
            )

        # Only a TRACKED occurrence names an insight; saying so lets the
        # partial `ix_insight_occurrences_tracked` index serve the query.
        base = select(insight_occurrences).where(
            insight_occurrences.c.observed_agent_key == self._agent_key,
            insight_occurrences.c.occurrence_state
            == OccurrenceState.TRACKED.value,
            insight_occurrences.c.insight_id.is_not(None),
        )
        if insight_id:
            base = base.where(
                _build_owned_insight_filter(
                    insight_occurrences.c.insight_id,
                    self._agent_key,
                    insight_id,
                )
            )
        if investigation_id:
            base = base.where(
                insight_occurrences.c.investigation_id == investigation_id
            )
        if occurrence_id:
            base = base.where(
                insight_occurrences.c.occurrence_id == occurrence_id
            )

        count_stmt = select(func.count()).select_from(base.subquery())
        page_stmt = (
            base.order_by(
                insight_occurrences.c.created_at.desc(),
                insight_occurrences.c.occurrence_id.asc(),
            )
            .limit(limit)
            .offset(offset)
        )

        with self._engine.connect() as conn:
            total = int(conn.execute(count_stmt).scalar_one())
            rows = conn.execute(page_stmt).all()

            occ_ids = [row.occurrence_id for row in rows]
            examples_by_occ: dict[str, list[FindingExample]] = {}
            if occ_ids:
                f_rows = conn.execute(
                    select(findings_table)
                    .where(findings_table.c.occurrence_id.in_(occ_ids))
                    .order_by(findings_table.c.finding_id.asc())
                ).all()
                for frow in f_rows:
                    examples_by_occ.setdefault(frow.occurrence_id, []).append(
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

        occurrences = [
            InsightOccurrence(
                occurrence_id=row.occurrence_id,
                insight_id=row.insight_id,
                occurrence_state=OccurrenceState(row.occurrence_state),
                investigation_id=row.investigation_id,
                created_at=row.created_at,
                observed_agent_key=row.observed_agent_key,
                agent_revision=row.agent_revision or "",
                analysis_mode=row.analysis_mode or "",
                label=row.label or "",
                finding_count=row.finding_count,
                trajectory_count=len(row.trajectory_ids or []),
                trajectory_ids=list(row.trajectory_ids or []),
                estimated_trajectory_count=row.estimated_trajectory_count,
                examples=examples_by_occ.get(row.occurrence_id, []),
            )
            for row in rows
        ]
        return occurrences, total

    def list_root_causes(
        self, insight_id: str, *, history: bool = False
    ) -> list[RootCause]:
        """List root causes owned by `insight_id` (including merged sources).

        Args:
            insight_id: Target insight identifier.
            history: When False, returns only the newest root cause per
                occurrence; when True, returns all revisions.

        Returns:
            List of `RootCause` records ordered newest first.
        """
        stmt = (
            select(root_causes)
            .where(
                root_causes.c.observed_agent_key == self._agent_key,
                _build_owned_insight_filter(
                    root_causes.c.insight_id, self._agent_key, insight_id
                ),
            )
            .order_by(
                root_causes.c.created_at.desc(),
                root_causes.c.root_cause_id.desc(),
            )
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()

        results = [_row_to_root_cause(row) for row in rows]
        if history:
            return results

        seen_occurrences: set[str] = set()
        latest_only: list[RootCause] = []
        for rc in results:
            if rc.occurrence_id in seen_occurrences:
                continue
            seen_occurrences.add(rc.occurrence_id)
            latest_only.append(rc)
        return latest_only
