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

"""One suite, both implementations: InsightStore, InsightReader, RootCauseStore.

Every parametrized test runs against both the in-memory implementations
(`InMemoryInsightStore`, `InMemoryInsightReader`, `InMemoryRootCauseStore`) and
the Cloud SQL implementations (`SqlInsightStore`, `SqlInsightReader`,
`SqlRootCauseStore`). The `sql` parameter is marked `postgres` so CI runs it
against a real PostgreSQL instance while local runs skip it when
`AQA_DATABASE_URL` is unset.
"""

from __future__ import annotations

import dataclasses
import datetime as dt
from typing import TYPE_CHECKING, Any
from unittest import mock

import pytest
from ambient_quality_agent.standalone.insight_reader import (
    InMemoryInsightReader,
)
from ambient_quality_agent.standalone.insights import InMemoryInsightStore
from ambient_quality_agent.standalone.investigations import (
    InMemoryInvestigationStore,
)
from ambient_quality_agent.standalone.root_causes import InMemoryRootCauseStore
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.tools.insights.bigquery_store import (
    BigQueryInsightStore,
)
from ambient_quality_agent.tools.insights.models import (
    DailyShareTotal,
    Insight,
    InsightDay,
    InsightOccurrence,
    OccurrenceState,
    RootCause,
)
from ambient_quality_agent.tools.insights.reader import InsightOrder
from ambient_quality_agent.tools.investigations.models import (
    MANUAL_TRIGGER_TYPE,
    Investigation,
    InvestigationCounters,
)
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.insight_store import (
    SqlInsightReader,
    SqlInsightStore,
)
from ambient_quality_agent.tools.sql.investigation_store import (
    SqlInvestigationStore,
)
from ambient_quality_agent.tools.sql.root_cause_store import SqlRootCauseStore
from ambient_quality_shared.models import InsightStatus, InvestigationStatus

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator


@dataclasses.dataclass(frozen=True)
class _InsightHarness:
    """Bundled insight store, reader, root-cause store, and investigation store."""

    agent_key: str
    store: Any
    reader: Any
    root_causes: Any
    investigations: Any


def _build_insight(
    agent_key: str,
    insight_id: str,
    *,
    label: str = "",
    at: dt.datetime,
    status: InsightStatus = InsightStatus.NEW,
) -> Insight:
    """Build an `Insight` first and last seen at `at`.

    Args:
        agent_key: Observed agent key.
        insight_id: Insight identifier.
        label: Optional human-readable label; defaults to `insight_id`.
        at: Timestamp for `created_at` and `updated_at`.
        status: Insight lifecycle status.

    Returns:
        `Insight` instance.
    """
    return Insight(
        insight_id=insight_id,
        observed_agent_key=agent_key,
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
    trajectory_ids: list[str] | None = None,
) -> InsightOccurrence:
    """Build a tracked `InsightOccurrence` whose `trajectory_count` matches its IDs.

    Args:
        agent_key: Observed agent key.
        occurrence_id: Occurrence identifier.
        insight_id: Owning insight identifier.
        investigation_id: Investigation that produced this occurrence.
        at: Creation timestamp.
        trajectory_ids: Trajectory IDs contributing to this occurrence.

    Returns:
        `InsightOccurrence` instance.
    """
    tids = trajectory_ids or [f"t-{occurrence_id}"]
    return InsightOccurrence(
        occurrence_id=occurrence_id,
        insight_id=insight_id,
        occurrence_state=OccurrenceState.TRACKED,
        investigation_id=investigation_id,
        created_at=at,
        observed_agent_key=agent_key,
        label=insight_id,
        finding_count=len(tids),
        trajectory_ids=tids,
        trajectory_count=len(tids),
    )


def _seed_investigation(
    harness: _InsightHarness, investigation_id: str, at: dt.datetime
) -> None:
    """Persist a completed investigation row for foreign-key satisfaction.

    Args:
        harness: Active test harness.
        investigation_id: Investigation identifier.
        at: Window timestamp.
    """
    harness.investigations.append(
        Investigation(
            investigation_id=investigation_id,
            observed_agent_key=harness.agent_key,
            status=InvestigationStatus.DONE,
            window_start=at.isoformat(),
            window_end=at.isoformat(),
        )
    )


@pytest.fixture(
    params=["local", pytest.param("sql", marks=pytest.mark.postgres)]
)
def harness(request: pytest.FixtureRequest) -> Iterator[_InsightHarness]:
    """Yield an empty insight/reader/root-cause harness for each backend."""
    if request.param == "local":
        backing = InMemoryStore()
        agent_key = "proj-1/demo-agent"
        yield _InsightHarness(
            agent_key=agent_key,
            store=InMemoryInsightStore(backing, observed_agent_key=agent_key),
            reader=InMemoryInsightReader(backing, observed_agent_key=agent_key),
            root_causes=InMemoryRootCauseStore(backing),
            investigations=InMemoryInvestigationStore(backing),
        )
        return

    with open_postgres_engine() as eng:
        rec = SqlAgentConfigStore(eng).save_agent_record(
            build_test_agent_record("demo-agent", "proj-1")
        )
        yield _InsightHarness(
            agent_key=rec.agent_key,
            store=SqlInsightStore(eng, rec.agent_key),
            reader=SqlInsightReader(eng, rec.agent_key),
            root_causes=SqlRootCauseStore(eng),
            investigations=SqlInvestigationStore(eng, rec.agent_key),
        )


def test_list_insights_impact_tie_breaking_and_occurrence_tie_breaking(
    harness: _InsightHarness,
) -> None:
    """Equal-impact insights tie-break by `insight_id ASC`; occurrences by ID ASC."""
    t1 = dt.datetime(2026, 12, 1, 10, 0, tzinfo=dt.UTC)
    t2 = dt.datetime(2026, 12, 2, 10, 0, tzinfo=dt.UTC)
    _seed_investigation(harness, "inv-1", t1)

    # ins-b is newer than ins-a, but both have identical impact (2 trajectories).
    harness.store.save_investigation_result(
        new_insights=[
            _build_insight(harness.agent_key, "ins-b", at=t2),
            _build_insight(harness.agent_key, "ins-a", at=t1),
        ],
        seen_insight_ids=[],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=[
            _build_occurrence(
                harness.agent_key,
                "occ-b",
                "ins-b",
                investigation_id="inv-1",
                at=t1,
                trajectory_ids=["t1", "t2"],
            ),
            _build_occurrence(
                harness.agent_key,
                "occ-a2",
                "ins-a",
                investigation_id="inv-1",
                at=t1,
                trajectory_ids=["t3"],
            ),
            _build_occurrence(
                harness.agent_key,
                "occ-a1",
                "ins-a",
                investigation_id="inv-1",
                at=t1,
                trajectory_ids=["t4"],
            ),
        ],
        now=t2,
    )

    by_impact, total = harness.reader.list_insights(
        order_by=InsightOrder.IMPACT, limit=10, offset=0
    )
    assert total == 2
    assert [v.insight_id for v in by_impact] == ["ins-a", "ins-b"]

    by_recency, _ = harness.reader.list_insights(
        order_by=InsightOrder.RECENT, limit=10, offset=0
    )
    assert [v.insight_id for v in by_recency] == ["ins-b", "ins-a"]

    occs, occ_total = harness.reader.list_occurrences(
        insight_id="ins-a", limit=10, offset=0
    )
    assert occ_total == 2
    assert [o.occurrence_id for o in occs] == ["occ-a1", "occ-a2"]


def test_merge_insight_edge_cases_and_time_window_widening(
    harness: _InsightHarness,
) -> None:
    """Merge refuses self/already-merged sources, widens dates, and folds counts."""
    t_early = dt.datetime(2026, 12, 1, 8, 0, tzinfo=dt.UTC)
    t_mid = dt.datetime(2026, 12, 2, 8, 0, tzinfo=dt.UTC)
    t_late = dt.datetime(2026, 12, 3, 8, 0, tzinfo=dt.UTC)
    _seed_investigation(harness, "inv-1", t_mid)

    harness.store.save_investigation_result(
        new_insights=[
            _build_insight(harness.agent_key, "ins-src", at=t_early),
            _build_insight(harness.agent_key, "ins-tgt", at=t_mid),
            _build_insight(harness.agent_key, "ins-other", at=t_late),
        ],
        seen_insight_ids=[],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=[
            _build_occurrence(
                harness.agent_key,
                "occ-src",
                "ins-src",
                investigation_id="inv-1",
                at=t_early,
            ),
            _build_occurrence(
                harness.agent_key,
                "occ-tgt",
                "ins-tgt",
                investigation_id="inv-1",
                at=t_mid,
            ),
        ],
        now=t_late,
    )

    # Self-merge is refused.
    assert (
        harness.store.merge_insight(
            insight_id="ins-tgt", target_insight_id="ins-tgt"
        )
        is False
    )

    # Merging src into tgt succeeds and widens target's created_at to t_early.
    assert (
        harness.store.merge_insight(
            insight_id="ins-src", target_insight_id="ins-tgt"
        )
        is True
    )

    # Re-merging an already-merged source is refused.
    assert (
        harness.store.merge_insight(
            insight_id="ins-src", target_insight_id="ins-other"
        )
        is False
    )
    # Merging into an already-merged target is refused.
    assert (
        harness.store.merge_insight(
            insight_id="ins-other", target_insight_id="ins-src"
        )
        is False
    )

    tgt = harness.reader.get_insight("ins-tgt")
    assert tgt is not None
    assert tgt.created_at == t_early
    assert tgt.updated_at == t_mid
    assert tgt.occurrence_count == 2


def test_dismiss_root_cause_and_resolve_stale_skips_merged(
    harness: _InsightHarness,
) -> None:
    """Dismissal, root causes, and stale resolution (skipping merged rows) match."""
    t_old = dt.datetime(2026, 11, 1, 10, 0, tzinfo=dt.UTC)
    t_now = dt.datetime(2026, 12, 1, 10, 0, tzinfo=dt.UTC)
    _seed_investigation(harness, "inv-1", t_old)

    harness.store.save_investigation_result(
        new_insights=[
            _build_insight(harness.agent_key, "ins-keep", at=t_now),
            _build_insight(harness.agent_key, "ins-stale", at=t_old),
            _build_insight(harness.agent_key, "ins-merged", at=t_old),
        ],
        seen_insight_ids=[],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=[
            _build_occurrence(
                harness.agent_key,
                "occ-keep",
                "ins-keep",
                investigation_id="inv-1",
                at=t_now,
            ),
            _build_occurrence(
                harness.agent_key,
                "occ-stale",
                "ins-stale",
                investigation_id="inv-1",
                at=t_old,
            ),
            _build_occurrence(
                harness.agent_key,
                "occ-merged",
                "ins-merged",
                investigation_id="inv-1",
                at=t_old,
            ),
        ],
        now=t_now,
    )

    # Save a root cause on ins-keep and verify has_root_cause filter.
    rc = RootCause(
        root_cause_id="rc-1",
        insight_id="ins-keep",
        occurrence_id="occ-keep",
        agent_revision="rev-1",
        summary="Retry loop drops auth header.",
        created_at=t_now,
    )
    harness.root_causes.save(rc)
    with_rc, total_rc = harness.reader.list_insights(
        has_root_cause=True, limit=10, offset=0
    )
    assert total_rc == 1
    assert [v.insight_id for v in with_rc] == ["ins-keep"]
    assert [
        r.root_cause_id for r in harness.reader.list_root_causes("ins-keep")
    ] == ["rc-1"]

    # Merge ins-merged into ins-keep, then resolve stale insights.
    assert (
        harness.store.merge_insight(
            insight_id="ins-merged", target_insight_id="ins-keep"
        )
        is True
    )
    harness.store.resolve_stale_insights(t_now, window_days=7)

    stale = harness.reader.get_insight("ins-stale")
    assert stale is not None
    assert stale.status == InsightStatus.RESOLVED

    # The merged tombstone is NOT marked RESOLVED.
    merged = harness.reader.get_insight("ins-merged")
    assert merged is not None
    assert merged.status == InsightStatus.NEW
    assert merged.merged_into_insight_id == "ins-keep"

    # Dismissing an insight works and returns False for unknown IDs.
    assert harness.store.dismiss_insight("ins-keep") is True
    assert harness.store.dismiss_insight("missing") is False
    dismissed = harness.reader.get_insight("ins-keep")
    assert dismissed is not None
    assert dismissed.dismissed_at is not None


def test_bigquery_merge_insight_refuses_self_merge_and_guards_source() -> None:
    """`BigQueryInsightStore.merge_insight` short-circuits self-merge and checks source."""
    store = BigQueryInsightStore(
        project_id="proj",
        dataset="ds",
        observed_agent_key="proj/demo",
        client=mock.MagicMock(),
    )
    with mock.patch.object(store, "_run_dml", return_value=1) as run_dml:
        assert (
            store.merge_insight(insight_id="ins-1", target_insight_id="ins-1")
            is False
        )
        assert (
            store.merge_insight(insight_id="", target_insight_id="ins-2")
            is False
        )
        run_dml.assert_not_called()

        assert (
            store.merge_insight(insight_id="ins-1", target_insight_id="ins-2")
            is True
        )
        (sql, _params) = run_dml.call_args.args
        assert "i.insight_id = @insight_id" in sql
        assert "i.merged_into_insight_id IS NULL" in sql
        assert "t.insight_id = @target_insight_id" in sql
        assert "t.merged_into_insight_id IS NULL" in sql


def test_bigquery_resolve_stale_insights_skips_merged_tombstones() -> None:
    """`BigQueryInsightStore.resolve_stale_insights` leaves merged rows alone."""
    store = BigQueryInsightStore(
        project_id="proj",
        dataset="ds",
        observed_agent_key="proj/demo",
        client=mock.MagicMock(),
    )
    with mock.patch.object(store, "_run") as run_sql:
        store.resolve_stale_insights(
            dt.datetime(2026, 12, 1, 10, 0, tzinfo=dt.UTC), window_days=14
        )
        (sql, _params) = run_sql.call_args.args
        assert "merged_into_insight_id IS NULL" in sql


_DAY_1 = dt.datetime(2026, 12, 1, 10, 0, tzinfo=dt.UTC)
_DAY_2 = dt.datetime(2026, 12, 2, 10, 0, tzinfo=dt.UTC)


def _seed_judged_investigation(
    harness: _InsightHarness,
    investigation_id: str,
    at: dt.datetime,
    *,
    judged: int,
    scanned: int,
    trigger_type: str | None = None,
) -> None:
    """Persist a finished investigation that judged `judged` trajectories.

    Args:
        harness: Active test harness.
        investigation_id: Investigation identifier.
        at: Window end, and creation time.
        judged: Trajectories that passed or failed evaluation; zero leaves the
            investigation out of the per-day figures.
        scanned: Trajectories in the investigation's window.
        trigger_type: Trigger type; None keeps the model's ambient default.
    """
    harness.investigations.append(
        Investigation(
            investigation_id=investigation_id,
            observed_agent_key=harness.agent_key,
            status=InvestigationStatus.DONE,
            **({"trigger_type": trigger_type} if trigger_type else {}),
            created_at=at.isoformat(),
            window_start=(at - dt.timedelta(hours=6)).isoformat(),
            window_end=at.isoformat(),
            counters=InvestigationCounters(
                trajectories_eval_passed=judged,
                trajectories_scanned=scanned,
                estimated_trajectories_eval_passed=judged * 10,
            ),
        )
    )


def _seed_daily_figures(harness: _InsightHarness) -> None:
    """Seed two counted investigations on day 1 and one uncounted on day 2.

    `inv-1` is ambient and `inv-2` manual; both saw `ins-a`. `inv-3` judged
    nothing, so the `ins-b` it saw is in no day.

    Args:
        harness: Active test harness.
    """
    _seed_judged_investigation(harness, "inv-1", _DAY_1, judged=3, scanned=10)
    _seed_judged_investigation(
        harness,
        "inv-2",
        _DAY_1,
        judged=1,
        scanned=5,
        trigger_type=MANUAL_TRIGGER_TYPE,
    )
    _seed_judged_investigation(harness, "inv-3", _DAY_2, judged=0, scanned=4)
    occurrences = [
        ("occ-1", "ins-a", "inv-1", ["t1", "t2"], 4.0),
        ("occ-2", "ins-a", "inv-2", ["t3"], 2.0),
        ("occ-3", "ins-b", "inv-3", ["t4"], 1.0),
    ]
    harness.store.save_investigation_result(
        new_insights=[
            _build_insight(harness.agent_key, "ins-a", at=_DAY_1),
            _build_insight(harness.agent_key, "ins-b", at=_DAY_2),
        ],
        seen_insight_ids=[],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=[
            _build_occurrence(
                harness.agent_key,
                occurrence_id,
                insight_id,
                investigation_id=investigation_id,
                at=_DAY_1,
                trajectory_ids=tids,
            ).model_copy(update={"estimated_trajectory_count": estimated})
            for occurrence_id, insight_id, investigation_id, tids, estimated in (
                occurrences
            )
        ],
        now=_DAY_2,
    )


def test_daily_totals_count_investigations_that_judged_a_trajectory(
    harness: _InsightHarness,
) -> None:
    """A day counts the investigations with a result, filtered by trigger class."""
    _seed_daily_figures(harness)
    start, end = _DAY_1.date(), _DAY_2.date()

    assert harness.reader.list_daily_totals(
        start_day=start, end_day=end, ambient=None
    ) == [
        DailyShareTotal(
            day=start,
            investigations=2,
            share_investigations=2,
            trajectories_scanned=15,
        )
    ]
    assert harness.reader.list_daily_totals(
        start_day=start, end_day=end, ambient=True
    ) == [
        DailyShareTotal(
            day=start,
            investigations=1,
            share_investigations=1,
            trajectories_scanned=10,
        )
    ]
    assert (
        harness.reader.list_daily_totals(
            start_day=end, end_day=end, ambient=None
        )
        == []
    )


def test_insight_daily_sums_what_the_counted_investigations_saw(
    harness: _InsightHarness,
) -> None:
    """Each day of an insight sums its occurrences in counted investigations."""
    _seed_daily_figures(harness)
    start, end = _DAY_1.date(), _DAY_2.date()

    assert harness.reader.get_insight_daily(
        ["ins-a", "ins-b"], start_day=start, end_day=end, ambient=None
    ) == {
        "ins-a": [
            InsightDay(
                day=start,
                trajectory_count=3,
                estimated_trajectory_count=6.0,
                investigations=2,
            )
        ]
    }
    assert harness.reader.get_insight_daily(
        ["ins-a"], start_day=start, end_day=end, ambient=True
    ) == {
        "ins-a": [
            InsightDay(
                day=start,
                trajectory_count=2,
                estimated_trajectory_count=4.0,
                investigations=1,
            )
        ]
    }
    assert (
        harness.reader.get_insight_daily(
            [], start_day=start, end_day=end, ambient=None
        )
        == {}
    )


def test_insight_daily_counts_a_merged_duplicate_for_its_target(
    harness: _InsightHarness,
) -> None:
    """An occurrence of a merged insight counts on the day of its target."""
    _seed_daily_figures(harness)
    _seed_judged_investigation(harness, "inv-4", _DAY_1, judged=2, scanned=6)
    harness.store.save_investigation_result(
        new_insights=[_build_insight(harness.agent_key, "ins-c", at=_DAY_1)],
        seen_insight_ids=[],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=[
            _build_occurrence(
                harness.agent_key,
                "occ-4",
                "ins-c",
                investigation_id="inv-4",
                at=_DAY_1,
                trajectory_ids=["t5"],
            )
        ],
        now=_DAY_2,
    )
    assert harness.store.merge_insight(
        insight_id="ins-c", target_insight_id="ins-a"
    )

    days = harness.reader.get_insight_daily(
        ["ins-a", "ins-c"],
        start_day=_DAY_1.date(),
        end_day=_DAY_2.date(),
        ambient=None,
    )
    assert list(days) == ["ins-a"]
    assert days["ins-a"][0].trajectory_count == 4
    assert days["ins-a"][0].investigations == 3


def test_unseen_insights_are_those_the_earlier_investigation_alone_saw(
    harness: _InsightHarness,
) -> None:
    """An earlier investigation's insight that the later one missed counts once."""
    _seed_daily_figures(harness)
    harness.store.save_investigation_result(
        new_insights=[],
        seen_insight_ids=["ins-b"],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=[
            _build_occurrence(
                harness.agent_key,
                "occ-5",
                "ins-b",
                investigation_id="inv-1",
                at=_DAY_1,
            )
        ],
        now=_DAY_2,
    )

    assert harness.reader.count_unseen_insights(
        [("inv-2", "inv-1"), ("inv-1", "inv-2"), ("inv-3", "inv-3")]
    ) == {"inv-2": 1, "inv-1": 0, "inv-3": 0}
    assert harness.reader.count_unseen_insights([]) == {}
