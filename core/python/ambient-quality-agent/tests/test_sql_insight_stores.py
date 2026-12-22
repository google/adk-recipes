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

"""Tests for Cloud SQL Insight, Findings, and RootCause stores."""

from __future__ import annotations

import datetime as dt
import re
import threading
import time
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.tools.insights.clustering import Cluster
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.findings_store import FindingsStore
from ambient_quality_agent.tools.insights.models import (
    FindingExample,
    Insight,
    InsightOccurrence,
    OccurrenceState,
    ProposedEdit,
    RootCause,
)
from ambient_quality_agent.tools.insights.reader import InsightOrder
from ambient_quality_agent.tools.investigations.models import (
    Investigation,
    InvestigationCounters,
)
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.findings_store import SqlFindingsStore
from ambient_quality_agent.tools.sql.insight_store import (
    SqlInsightReader,
    SqlInsightStore,
)
from ambient_quality_agent.tools.sql.investigation_store import (
    SqlInvestigationStore,
)
from ambient_quality_agent.tools.sql.locks import lock_agent
from ambient_quality_agent.tools.sql.root_cause_store import SqlRootCauseStore
from ambient_quality_shared.models import InsightStatus, InvestigationStatus
from sqlalchemy import event

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator, Sequence

    from sqlalchemy import Engine


def _build_insight(
    agent_key: str,
    insight_id: str,
    *,
    label: str = "",
    at: dt.datetime,
    status: InsightStatus = InsightStatus.NEW,
    agent_id: str = "",
) -> Insight:
    """Build an insight first and last seen at `at`.

    Args:
        agent_key: Observed agent key.
        insight_id: Insight identifier.
        label: Insight label; defaults to the identifier.
        at: First and last seen time.
        status: Insight status.
        agent_id: Attributed root or subagent; empty for the root agent.

    Returns:
        The insight.
    """
    return Insight(
        insight_id=insight_id,
        observed_agent_key=agent_key,
        agent_id=agent_id,
        label=label or insight_id,
        status=status,
        created_at=at,
        updated_at=at,
    )


def _build_occurrence(
    agent_key: str,
    occurrence_id: str,
    insight_id: str,
    *,
    investigation_id: str,
    at: dt.datetime,
    estimated: float | None = None,
) -> InsightOccurrence:
    """Build a tracked occurrence of `insight_id` with one trajectory.

    Args:
        agent_key: Observed agent key.
        occurrence_id: Occurrence identifier.
        insight_id: Owning insight identifier.
        investigation_id: Investigation that produced it.
        at: Creation time.
        estimated: Optional estimated trajectory count.

    Returns:
        The occurrence.
    """
    return InsightOccurrence(
        occurrence_id=occurrence_id,
        insight_id=insight_id,
        occurrence_state=OccurrenceState.TRACKED,
        investigation_id=investigation_id,
        created_at=at,
        observed_agent_key=agent_key,
        label=insight_id,
        finding_count=1,
        trajectory_ids=[f"t-{occurrence_id}"],
        estimated_trajectory_count=estimated,
    )


# ---------------------------------------------------------------------------
# Unit tests (no PostgreSQL required)
# ---------------------------------------------------------------------------


def test_findings_store_protocol_conformance_and_empty_short_circuits() -> None:
    """SqlFindingsStore satisfies FindingsStore and empty inputs short-circuit."""
    fake_engine: Any = object()
    findings_store = SqlFindingsStore(fake_engine)
    assert isinstance(findings_store, FindingsStore)
    assert findings_store.record_findings("occ-1", []) == []

    insight_store = SqlInsightStore(fake_engine, "agent-a")
    assert insight_store.find_existing_insights([]) == {}
    assert (
        insight_store.merge_insight(insight_id="a", target_insight_id="a")
        is False
    )
    assert (
        insight_store.merge_insight(insight_id="", target_insight_id="b")
        is False
    )
    insight_store.resolve_stale_insights(dt.datetime.now(dt.UTC), window_days=0)

    reader = SqlInsightReader(fake_engine, "agent-a")
    with pytest.raises(ValueError, match="insight_id or occurrence_id"):
        reader.list_occurrences(limit=10, offset=0)


# ---------------------------------------------------------------------------
# PostgreSQL integration tests (`make test-postgres` / CI)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestSqlInsightStoresWithPostgres:
    """Integration tests for Insights, Findings, and RootCauses against Postgres."""

    @pytest.fixture(autouse=True)
    def _postgres_engine(self) -> Iterator[Engine]:
        """Create a fresh migrated schema and seed one observed agent."""
        with open_postgres_engine() as eng:
            self._engine = eng
            agent_rec = SqlAgentConfigStore(eng).save_agent_record(
                build_test_agent_record(agent_name="demo", project_id="proj-1")
            )
            self._agent_key = agent_rec.agent_key
            yield eng

    def test_save_read_findings_merge_and_root_cause_rollup(self) -> None:
        """Full lifecycle: sweep save, findings lookup, root cause, merge, and view."""
        store = SqlInsightStore(self._engine, self._agent_key)
        reader = SqlInsightReader(self._engine, self._agent_key)
        rc_store = SqlRootCauseStore(self._engine)
        f_store = SqlFindingsStore(self._engine)

        t1 = dt.datetime(2026, 12, 1, 10, 0, tzinfo=dt.UTC)
        t2 = dt.datetime(2026, 12, 2, 10, 0, tzinfo=dt.UTC)

        ins_a = Insight(
            insight_id="ins-a",
            observed_agent_key=self._agent_key,
            agent_id="booking_subagent",
            label="Skips seat availability check",
            status=InsightStatus.NEW,
            created_at=t1,
            updated_at=t1,
        )
        ins_b = Insight(
            insight_id="ins-b",
            observed_agent_key=self._agent_key,
            agent_id="booking_subagent",
            label="Books wrong seat class",
            status=InsightStatus.NEW,
            created_at=t2,
            updated_at=t2,
        )
        occ_a = InsightOccurrence(
            occurrence_id="occ-a",
            insight_id="ins-a",
            occurrence_state=OccurrenceState.TRACKED,
            investigation_id="inv-1",
            created_at=t1,
            observed_agent_key=self._agent_key,
            agent_revision="rev-1",
            label="Skips seat availability check",
            finding_count=2,
            trajectory_count=2,
            trajectory_ids=["traj-1", "traj-2"],
            estimated_trajectory_count=10.0,
            examples=[
                FindingExample(
                    finding=Finding(
                        expected_behavior="Check seat availability",
                        actual_behavior="Booked without checking",
                        trajectory_id="traj-1",
                        agent_id="booking_subagent",
                        agent_revision="rev-1",
                    ),
                    trajectory_id="traj-1",
                )
            ],
        )
        occ_b = InsightOccurrence(
            occurrence_id="occ-b",
            insight_id="ins-b",
            occurrence_state=OccurrenceState.TRACKED,
            investigation_id="inv-2",
            created_at=t2,
            observed_agent_key=self._agent_key,
            label="Books wrong seat class",
            finding_count=1,
            trajectory_count=1,
            trajectory_ids=["traj-2", "traj-3"],
            estimated_trajectory_count=5.0,
        )

        store.save_investigation_result(
            new_insights=[ins_a, ins_b],
            seen_insight_ids=[],
            recurring_insight_ids=[],
            occurrences=[occ_a, occ_b],
            now=t2,
        )

        # Findings are queryable by both occurrence and trajectory.
        by_traj = f_store.list_by_trajectory("traj-1")
        assert len(by_traj) == 1
        assert by_traj[0].occurrence_id == "occ-a"
        assert by_traj[0].attributed_agent_id == "booking_subagent"
        assert len(f_store.list_by_occurrence("occ-a")) == 1

        # Save a root cause on ins-a BEFORE merging ins-a -> ins-b.
        rc_store.save(
            RootCause(
                root_cause_id="rc-1",
                insight_id="ins-a",
                occurrence_id="occ-a",
                agent_revision="rev-1",
                context_id="conv-99",
                summary="Missing check_seats tool call",
                edits=[
                    ProposedEdit(
                        path="agent.py",
                        start_line=10,
                        end_line=12,
                        after="check_seats()",
                    )
                ],
                created_at=t1,
            )
        )

        # Affected conversations deduplicates traj-2 across occ-a and occ-b.
        assert reader.count_affected_conversations() == 3

        # Merge ins-a into ins-b: widens first_seen_at to t1, rolls up stats & root cause.
        assert (
            store.merge_insight(insight_id="ins-a", target_insight_id="ins-b")
            is True
        )
        # Re-merging an already-merged source is refused.
        assert (
            store.merge_insight(insight_id="ins-a", target_insight_id="ins-b")
            is False
        )

        views, total = reader.list_insights(
            limit=10, offset=0, order_by=InsightOrder.IMPACT
        )
        assert total == 1
        target = views[0]
        assert target.insight_id == "ins-b"
        assert target.created_at == t1
        assert target.occurrence_count == 2
        assert target.impact == 15.0
        assert target.has_root_cause is True
        assert target.root_cause_context_ids == ["conv-99"]

        # list_occurrences under ins-b includes occ-a with hydrated examples.
        occs, occ_total = reader.list_occurrences(
            insight_id="ins-b", limit=10, offset=0
        )
        assert occ_total == 2
        by_occ_id = {o.occurrence_id: o for o in occs}
        assert len(by_occ_id["occ-a"].examples) == 1
        assert (
            by_occ_id["occ-a"].examples[0].finding.expected_behavior
            == "Check seat availability"
        )

        # list_root_causes resolves merged ownership.
        rcs = reader.list_root_causes("ins-b")
        assert len(rcs) == 1
        assert rcs[0].context_id == "conv-99"

    def test_dismiss_resolve_stale_and_delete_failed_insights(self) -> None:
        """Dismissal, stale resolution, and failed-sweep cleanup work atomically."""
        store = SqlInsightStore(self._engine, self._agent_key)
        reader = SqlInsightReader(self._engine, self._agent_key)
        old = dt.datetime(2026, 11, 1, 10, 0, tzinfo=dt.UTC)
        now = dt.datetime(2026, 12, 15, 10, 0, tzinfo=dt.UTC)

        store.save_investigation_result(
            new_insights=[
                Insight(
                    insight_id="ins-stale",
                    observed_agent_key=self._agent_key,
                    label="Old bug",
                    status=InsightStatus.NEW,
                    created_at=old,
                    updated_at=old,
                ),
                Insight(
                    insight_id="ins-fail",
                    observed_agent_key=self._agent_key,
                    label="Failed sweep bug",
                    status=InsightStatus.NEW,
                    created_at=now,
                    updated_at=now,
                ),
            ],
            seen_insight_ids=[],
            recurring_insight_ids=[],
            occurrences=[
                InsightOccurrence(
                    occurrence_id="occ-stale",
                    insight_id="ins-stale",
                    occurrence_state=OccurrenceState.TRACKED,
                    investigation_id="inv-old",
                    created_at=old,
                    observed_agent_key=self._agent_key,
                    label="Old bug",
                    finding_count=1,
                    trajectory_ids=["t-old"],
                ),
                InsightOccurrence(
                    occurrence_id="occ-fail",
                    insight_id="ins-fail",
                    occurrence_state=OccurrenceState.TRACKED,
                    investigation_id="inv-bad",
                    created_at=now,
                    observed_agent_key=self._agent_key,
                    label="Failed sweep bug",
                    finding_count=1,
                    trajectory_ids=["t-bad"],
                ),
            ],
            now=now,
        )

        store.resolve_stale_insights(now=now, window_days=14)
        stale_view = reader.get_insight("ins-stale")
        assert stale_view is not None
        assert stale_view.status == InsightStatus.RESOLVED

        # Delete failed sweep removes occ-fail and orphaned ins-fail.
        store.delete_failed_insights("inv-bad")
        assert reader.get_insight("ins-fail") is None

        # Dismiss hides from list_insights but remains accessible via get_insight.
        assert store.dismiss_insight("ins-stale") is True
        views, total = reader.list_insights(limit=10, offset=0)
        assert total == 0
        assert views == []
        dismissed = reader.get_insight("ins-stale")
        assert dismissed is not None
        assert dismissed.dismissed_at is not None

    def _save(
        self,
        store: SqlInsightStore,
        new_insights: Sequence[Insight],
        occurrences: Sequence[InsightOccurrence],
        now: dt.datetime,
    ) -> None:
        """Save a sweep that only adds insights and occurrences.

        Args:
            store: Insight store to write to.
            new_insights: Insights to insert.
            occurrences: Occurrences to insert.
            now: Sweep time.
        """
        store.save_investigation_result(
            new_insights=new_insights,
            seen_insight_ids=[],
            recurring_insight_ids=[],
            occurrences=occurrences,
            now=now,
        )

    def test_find_existing_insights_maps_matches_to_insight_ids(self) -> None:
        """Candidates are judged only against their own agent's insights."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        calls: list[tuple[list[str], list[str]]] = []

        def _match_by_label(
            candidates: Sequence[str], existing: Sequence[str]
        ) -> dict[int, int | None]:
            calls.append((list(candidates), list(existing)))
            return {
                i: existing.index(c) if c in existing else None
                for i, c in enumerate(candidates)
            }

        store = SqlInsightStore(
            self._engine,
            self._agent_key,
            matcher=_match_by_label,  # gitleaks:allow
        )
        self._save(
            store,
            [
                _build_insight(
                    self._agent_key,
                    "ins-booking",
                    label="Skips seat check",
                    agent_id="booking_agent",
                    at=now,
                ),
                _build_insight(
                    self._agent_key,
                    "ins-payment",
                    label="Skips seat check",
                    agent_id="payment_agent",
                    at=now,
                ),
            ],
            [],
            now,
        )

        found = store.find_existing_insights(
            [
                Cluster(label="Skips seat check", agent_id="payment_agent"),
                Cluster(label="Skips seat check", agent_id="booking_agent"),
                Cluster(label="new defect", agent_id="booking_agent"),
            ]
        )
        assert found == {0: "ins-payment", 1: "ins-booking", 2: None}
        # One judge call per agent, each shown only that agent's insight.
        assert sorted(existing for _, existing in calls) == [
            ["Skips seat check"],
            ["Skips seat check"],
        ]

    def test_insight_writes_wait_for_the_agent_lock(self) -> None:
        """A merge waits while another transaction holds the agent lock."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(self._agent_key, "ins-a", at=now),
                _build_insight(self._agent_key, "ins-b", at=now),
            ],
            [],
            now,
        )

        results: list[bool] = []
        with self._engine.connect() as holder, holder.begin():
            lock_agent(holder, self._agent_key)
            worker = threading.Thread(
                target=lambda: results.append(
                    store.merge_insight(
                        insight_id="ins-a", target_insight_id="ins-b"
                    )
                )
            )
            worker.start()
            time.sleep(0.5)
            assert worker.is_alive()
        worker.join(timeout=10)
        assert results == [True]

    def test_retry_cleanup_keeps_merge_target_with_live_merged_insight(
        self,
    ) -> None:
        """Retrying the target's investigation keeps it while a merged insight has evidence."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        reader = SqlInsightReader(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(self._agent_key, "ins-a", at=now),
                _build_insight(self._agent_key, "ins-b", at=now),
            ],
            [
                _build_occurrence(
                    self._agent_key,
                    "occ-a",
                    "ins-a",
                    investigation_id="inv-1",
                    at=now,
                ),
                _build_occurrence(
                    self._agent_key,
                    "occ-b",
                    "ins-b",
                    investigation_id="inv-2",
                    at=now,
                ),
            ],
            now,
        )
        assert store.merge_insight(
            insight_id="ins-a", target_insight_id="ins-b"
        )

        store.delete_failed_insights("inv-2")

        target = reader.get_insight("ins-b")
        assert target is not None
        assert target.occurrence_count == 1

    def test_estimated_share_reads_current_counter_names(self) -> None:
        """An insight seen in 20 of 200 estimated conversations has share 0.1."""
        end = dt.datetime(2026, 12, 1, 12, tzinfo=dt.UTC)
        SqlInvestigationStore(self._engine, self._agent_key).append(
            Investigation(
                investigation_id="inv-1",
                observed_agent_key=self._agent_key,
                trigger_type="scheduled",
                status=InvestigationStatus.DONE,
                window_start=(end - dt.timedelta(hours=1)).isoformat(),
                window_end=end.isoformat(),
                counters=InvestigationCounters(
                    trajectories_scanned=200,
                    estimated_trajectories_eval_passed=180,
                    estimated_trajectories_eval_failed=20,
                ),
            )
        )
        store = SqlInsightStore(self._engine, self._agent_key)
        self._save(
            store,
            [_build_insight(self._agent_key, "ins-a", at=end)],
            [
                _build_occurrence(
                    self._agent_key,
                    "occ-a",
                    "ins-a",
                    investigation_id="inv-1",
                    at=end,
                    estimated=20.0,
                )
            ],
            end,
        )
        reader = SqlInsightReader(self._engine, self._agent_key)

        (listed,), _ = reader.list_insights(limit=10, offset=0)
        fetched = reader.get_insight("ins-a")
        assert listed.estimated_share == pytest.approx(0.1)
        assert fetched is not None
        assert fetched.estimated_share == pytest.approx(0.1)

    def test_day_filter_reads_statuses_as_changes_on_that_day(self) -> None:
        """With a day, NEW means created that day whatever the status is now."""
        day = dt.datetime(2026, 12, 1, 9, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(
                    self._agent_key,
                    "ins-a",
                    at=day,
                    status=InsightStatus.RECURRING,
                )
            ],
            [],
            day,
        )
        reader = SqlInsightReader(self._engine, self._agent_key)

        new_that_day, _ = reader.list_insights(
            limit=10, offset=0, day="2026-12-01", statuses=[InsightStatus.NEW]
        )
        recurring_that_day, _ = reader.list_insights(
            limit=10,
            offset=0,
            day="2026-12-01",
            statuses=[InsightStatus.RECURRING],
        )
        assert [v.insight_id for v in new_that_day] == ["ins-a"]
        assert recurring_that_day == []

    def test_query_matches_text_literally_and_ignores_case(self) -> None:
        """`%` and `_` are plain characters and ID prefixes ignore case."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(
                    self._agent_key,
                    "abc123",
                    label="Fails 50% of bookings",
                    at=now,
                ),
                _build_insight(
                    self._agent_key,
                    "def456",
                    label="Fails 500 bookings",
                    at=now,
                ),
                _build_insight(
                    self._agent_key, "ghi789", label="get_user fails", at=now
                ),
                _build_insight(
                    self._agent_key, "jkl012", label="getXuser fails", at=now
                ),
            ],
            [],
            now,
        )
        reader = SqlInsightReader(self._engine, self._agent_key)

        by_percent, _ = reader.list_insights(limit=10, offset=0, query="50%")
        by_underscore, _ = reader.list_insights(
            limit=10, offset=0, query="get_user"
        )
        by_prefix, _ = reader.list_insights(limit=10, offset=0, query="ABC")
        assert [v.insight_id for v in by_percent] == ["abc123"]
        assert [v.insight_id for v in by_underscore] == ["ghi789"]
        assert [v.insight_id for v in by_prefix] == ["abc123"]

    def test_root_cause_requires_an_occurrence_of_the_insight(self) -> None:
        """A root cause naming another insight's occurrence is refused."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(self._agent_key, "ins-a", at=now),
                _build_insight(self._agent_key, "ins-b", at=now),
            ],
            [
                _build_occurrence(
                    self._agent_key,
                    "occ-b",
                    "ins-b",
                    investigation_id="inv-1",
                    at=now,
                )
            ],
            now,
        )

        with pytest.raises(ValueError, match="not an occurrence"):
            SqlRootCauseStore(self._engine).save(
                RootCause(
                    root_cause_id="rc-1",
                    insight_id="ins-a",
                    occurrence_id="occ-b",
                    agent_revision="rev-1",
                    summary="wrong occurrence",
                    edits=[],
                    created_at=now,
                )
            )

    def test_occurrence_and_root_cause_lists_use_indexes(self) -> None:
        """Occurrence, root-cause and share reads look evidence up by `insight_id`."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        self._save(
            SqlInsightStore(self._engine, self._agent_key),
            [_build_insight(self._agent_key, "ins-a", at=now)],
            [],
            now,
        )
        reader = SqlInsightReader(self._engine, self._agent_key)
        captured: list[tuple[str, Any]] = []

        def _capture(
            _conn: Any,
            _cursor: Any,
            statement: str,
            params: Any,
            _context: Any,
            _executemany: bool,
        ) -> None:
            if (
                (
                    statement.lstrip().startswith("SELECT")
                    and "LIMIT" in statement
                )
                or "FROM aqa.root_causes" in statement
                or "estimated_trajectory_count IS NOT NULL" in statement
            ):
                captured.append((statement, params))

        event.listen(self._engine, "before_cursor_execute", _capture)
        try:
            reader.list_occurrences(insight_id="ins-a", limit=5, offset=0)
            reader.list_root_causes("ins-a")
            reader.get_insight("ins-a")
        finally:
            event.remove(self._engine, "before_cursor_execute", _capture)

        assert len(captured) == 3
        raw = self._engine.raw_connection()
        try:
            cursor = raw.cursor()
            cursor.execute("SET enable_seqscan = off")
            for statement, params in captured:
                cursor.execute(f"EXPLAIN {statement}", params)
                plan = "\n".join(row[0] for row in cursor.fetchall())
                assert "Seq Scan" not in plan, plan
                # The scan of the evidence table itself must be keyed on
                # insight_id, not walk the table and filter afterwards.
                assert re.search(
                    r"Scan (using \w+ )?on (insight_occurrences|root_causes)\b.*\n"
                    r"\s+(Index|Recheck) Cond: .*insight_id = ANY",
                    plan,
                ), plan
        finally:
            raw.close()

    def test_merged_insight_owns_no_evidence(self) -> None:
        """After a merge, the duplicate lists nothing and its target lists both."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        reader = SqlInsightReader(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(self._agent_key, "ins-a", at=now),
                _build_insight(self._agent_key, "ins-b", at=now),
            ],
            [
                _build_occurrence(
                    self._agent_key,
                    "occ-a",
                    "ins-a",
                    investigation_id="inv-1",
                    at=now,
                ),
                _build_occurrence(
                    self._agent_key,
                    "occ-b",
                    "ins-b",
                    investigation_id="inv-1",
                    at=now,
                ),
            ],
            now,
        )
        SqlRootCauseStore(self._engine).save(
            RootCause(
                root_cause_id="rc-a",
                insight_id="ins-a",
                occurrence_id="occ-a",
                agent_revision="rev-1",
                summary="cause",
                edits=[],
                created_at=now,
            )
        )
        assert store.merge_insight(
            insight_id="ins-a", target_insight_id="ins-b"
        )

        merged_occs, merged_total = reader.list_occurrences(
            insight_id="ins-a", limit=10, offset=0
        )
        target_occs, target_total = reader.list_occurrences(
            insight_id="ins-b", limit=10, offset=0
        )
        assert (merged_occs, merged_total) == ([], 0)
        assert reader.list_root_causes("ins-a") == []
        assert target_total == 2
        assert sorted(o.occurrence_id for o in target_occs) == [
            "occ-a",
            "occ-b",
        ]
        assert [
            rc.root_cause_id for rc in reader.list_root_causes("ins-b")
        ] == ["rc-a"]

    def test_root_cause_filter_counts_merged_root_causes(self) -> None:
        """`has_root_cause` sees a root cause recorded on a merged duplicate."""
        now = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
        store = SqlInsightStore(self._engine, self._agent_key)
        reader = SqlInsightReader(self._engine, self._agent_key)
        self._save(
            store,
            [
                _build_insight(self._agent_key, "ins-a", at=now),
                _build_insight(self._agent_key, "ins-b", at=now),
                _build_insight(self._agent_key, "ins-c", at=now),
            ],
            [
                _build_occurrence(
                    self._agent_key,
                    "occ-a",
                    "ins-a",
                    investigation_id="inv-1",
                    at=now,
                )
            ],
            now,
        )
        SqlRootCauseStore(self._engine).save(
            RootCause(
                root_cause_id="rc-a",
                insight_id="ins-a",
                occurrence_id="occ-a",
                agent_revision="rev-1",
                summary="cause",
                edits=[],
                created_at=now,
            )
        )
        assert store.merge_insight(
            insight_id="ins-a", target_insight_id="ins-b"
        )

        with_rc, with_total = reader.list_insights(
            limit=10, offset=0, has_root_cause=True
        )
        without_rc, without_total = reader.list_insights(
            limit=10, offset=0, has_root_cause=False
        )
        assert ([v.insight_id for v in with_rc], with_total) == (["ins-b"], 1)
        assert ([v.insight_id for v in without_rc], without_total) == (
            ["ins-c"],
            1,
        )
        assert reader.count_affected_conversations(has_root_cause=True) == 1
