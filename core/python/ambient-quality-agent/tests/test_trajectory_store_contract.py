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

"""One suite, both implementations: TrajectoryStore and TrajectoryReader.

Every test runs against both `InMemoryTrajectoryStore` /
`InMemoryTrajectoryReader` and `SqlTrajectoryStore` / `SqlTrajectoryReader`.
The `sql` parameter is marked `postgres` so CI runs it against a real
PostgreSQL instance while local runs skip it when `AQA_DATABASE_URL` is unset.
"""

from __future__ import annotations

import dataclasses
import datetime as dt
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.standalone.insights import InMemoryInsightStore
from ambient_quality_agent.standalone.investigations import (
    InMemoryInvestigationStore,
)
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.standalone.trajectories import (
    InMemoryTrajectoryReader,
    InMemoryTrajectoryStore,
)
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.models import (
    FindingExample,
    Insight,
    InsightOccurrence,
    OccurrenceState,
)
from ambient_quality_agent.tools.investigations.models import Investigation
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.insight_store import SqlInsightStore
from ambient_quality_agent.tools.sql.investigation_store import (
    SqlInvestigationStore,
)
from ambient_quality_agent.tools.sql.trajectory_store import (
    SqlTrajectoryReader,
    SqlTrajectoryStore,
)
from ambient_quality_agent.tools.trajectories.bundles import (
    TrajectoryBundle,
    TrajectoryManifest,
    TrajectoryStep,
)
from ambient_quality_agent.tools.trajectories.models import (
    IngestStatus,
    InvestigationTrajectory,
    TrajectoryProcessingState,
    TrajectoryStatus,
)
from ambient_quality_shared.models import InsightStatus, InvestigationStatus

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator


@dataclasses.dataclass(frozen=True)
class _TrajectoryHarness:
    """Bundled trajectory, investigation and insight stores, and agent key."""

    agent_key: str
    store: Any
    reader: Any
    investigations: Any
    insights: Any


def _build_bundle(
    agent_key: str,
    trajectory_id: str,
    *,
    status: TrajectoryStatus = TrajectoryStatus.INGESTED,
    created_at: dt.datetime,
    steps: tuple[dict[str, Any], ...] = ({"role": "user", "text": "hello"},),
) -> TrajectoryBundle:
    """Build a `TrajectoryBundle` with one or more steps.

    Args:
        agent_key: Observed agent key.
        trajectory_id: Trajectory identifier.
        status: Manifest status.
        created_at: Creation timestamp for manifest and steps.
        steps: Sequence of step payload dicts.

    Returns:
        `TrajectoryBundle` ready to persist.
    """
    return TrajectoryBundle(
        manifest=TrajectoryManifest(
            observed_agent_key=agent_key,
            trajectory_id=trajectory_id,
            status=status,
            step_count=len(steps),
            created_at=created_at,
        ),
        steps=tuple(
            TrajectoryStep(
                observed_agent_key=agent_key,
                trajectory_id=trajectory_id,
                step_index=idx,
                created_at=created_at,
                step=payload,
            )
            for idx, payload in enumerate(steps)
        ),
    )


@pytest.fixture(
    params=["local", pytest.param("sql", marks=pytest.mark.postgres)]
)
def harness(request: pytest.FixtureRequest) -> Iterator[_TrajectoryHarness]:
    """Yield an empty trajectory store/reader harness for each backend."""
    if request.param == "local":
        backing = InMemoryStore()
        agent_key = "proj-1/demo-agent"
        yield _TrajectoryHarness(
            agent_key=agent_key,
            store=InMemoryTrajectoryStore(
                backing, observed_agent_key=agent_key
            ),
            reader=InMemoryTrajectoryReader(
                backing, observed_agent_key=agent_key
            ),
            investigations=InMemoryInvestigationStore(backing),
            insights=InMemoryInsightStore(
                backing, observed_agent_key=agent_key
            ),
        )
        return

    with open_postgres_engine() as eng:
        rec = SqlAgentConfigStore(eng).save_agent_record(
            build_test_agent_record("demo-agent", "proj-1")
        )
        yield _TrajectoryHarness(
            agent_key=rec.agent_key,
            store=SqlTrajectoryStore(eng, rec.agent_key),
            reader=SqlTrajectoryReader(eng, rec.agent_key),
            investigations=SqlInvestigationStore(eng, rec.agent_key),
            insights=SqlInsightStore(eng, rec.agent_key),
        )


def test_trajectory_bundle_round_trip_and_rank_upsert(
    harness: _TrajectoryHarness,
) -> None:
    """Higher-ranking bundles replace lower-ranking ones, never vice versa."""
    t1 = dt.datetime(2026, 12, 1, 10, 0, tzinfo=dt.UTC)
    t2 = dt.datetime(2026, 12, 1, 11, 0, tzinfo=dt.UTC)

    # Start with a lower-rank PARTIAL bundle.
    partial = _build_bundle(
        harness.agent_key,
        "traj-1",
        status=TrajectoryStatus.PARTIAL,
        created_at=t1,
        steps=({"role": "user", "text": "partial-copy"},),
    )
    harness.store.record_trajectory_bundles([partial])
    loaded = harness.reader.get_trajectory_bundles(["traj-1"])
    assert loaded["traj-1"].manifest.status == TrajectoryStatus.PARTIAL

    # A higher-rank INGESTED bundle replaces it.
    ingested = _build_bundle(
        harness.agent_key,
        "traj-1",
        status=TrajectoryStatus.INGESTED,
        created_at=t2,
        steps=(
            {"role": "user", "text": "step-0"},
            {"role": "agent", "text": "step-1"},
        ),
    )
    harness.store.record_trajectory_bundles([ingested])
    loaded_good = harness.reader.get_trajectory_bundles(["traj-1"])["traj-1"]
    assert loaded_good.manifest.status == TrajectoryStatus.INGESTED
    assert [s.step["text"] for s in loaded_good.steps] == ["step-0", "step-1"]

    # Writing a lower-rank bundle again does NOT downgrade the stored copy.
    harness.store.record_trajectory_bundles([partial])
    still_good = harness.reader.get_trajectory_bundles(["traj-1"])["traj-1"]
    assert still_good.manifest.status == TrajectoryStatus.INGESTED
    assert [s.step["text"] for s in still_good.steps] == ["step-0", "step-1"]

    assert harness.reader.get_trajectory_bundles(["missing"]) == {}


def test_investigation_trajectories_list_delete_and_daily_outcomes(
    harness: _TrajectoryHarness,
) -> None:
    """Investigation trajectories list, filter, delete, and roll up daily."""
    day1 = dt.datetime(2026, 12, 1, 9, 0, tzinfo=dt.UTC)
    day2 = dt.datetime(2026, 12, 2, 9, 0, tzinfo=dt.UTC)

    for inv_id in ("inv-1", "inv-2"):
        harness.investigations.append(
            Investigation(
                investigation_id=inv_id,
                observed_agent_key=harness.agent_key,
                status=InvestigationStatus.DONE,
                window_start=day1.isoformat(),
                window_end=day2.isoformat(),
            )
        )

    rows = [
        InvestigationTrajectory(
            investigation_id="inv-1",
            trajectory_id="t-1",
            observed_agent_key=harness.agent_key,
            ingest_status=IngestStatus.INGESTED,
            created_at=day1,
            inclusion_probability=0.5,
        ),
        InvestigationTrajectory(
            investigation_id="inv-1",
            trajectory_id="t-2",
            observed_agent_key=harness.agent_key,
            ingest_status=IngestStatus.NOT_INGESTED,
            ingest_reason="empty trace",
            created_at=day1,
            inclusion_probability=0.5,
        ),
        InvestigationTrajectory(
            investigation_id="inv-2",
            trajectory_id="t-3",
            observed_agent_key=harness.agent_key,
            ingest_status=IngestStatus.INGESTED,
            created_at=day2,
            inclusion_probability=1.0,
        ),
    ]
    harness.store.record_investigation_trajectories(rows)

    inv1_rows, inv1_total = harness.reader.list_investigation_trajectories(
        investigation_id="inv-1", limit=10, offset=0
    )
    assert inv1_total == 2
    assert {r.trajectory_id for r in inv1_rows} == {"t-1", "t-2"}

    # Daily outcomes group by UTC date and processing state.
    outcomes = harness.reader.count_daily_outcomes(
        window_start=day1.isoformat(),
        window_end=(day2 + dt.timedelta(hours=1)).isoformat(),
    )
    by_key = {(o.day, o.outcome): o.trajectories for o in outcomes}
    assert by_key == {
        (dt.date(2026, 12, 1), TrajectoryProcessingState.NO_INSIGHT): 1,
        (dt.date(2026, 12, 1), TrajectoryProcessingState.NOT_INGESTED): 1,
        (dt.date(2026, 12, 2), TrajectoryProcessingState.NO_INSIGHT): 1,
    }

    # Deleting one investigation's trajectories leaves the other intact.
    harness.store.delete_investigation_trajectories("inv-1")
    after_rows, after_total = harness.reader.list_investigation_trajectories(
        investigation_id="inv-1", limit=10, offset=0
    )
    assert after_total == 0
    assert after_rows == []
    inv2_rows, inv2_total = harness.reader.list_investigation_trajectories(
        investigation_id="inv-2", limit=10, offset=0
    )
    assert inv2_total == 1
    assert [r.trajectory_id for r in inv2_rows] == ["t-3"]


def _build_finding_example(trajectory_id: str, actual: str) -> FindingExample:
    """Build a kept finding about one trajectory.

    Args:
        trajectory_id: Trajectory the finding is about.
        actual: What the agent did.

    Returns:
        `FindingExample` naming the trajectory.
    """
    return FindingExample(
        finding=Finding(
            expected_behavior="Answer the question.",
            actual_behavior=actual,
            trajectory_id=trajectory_id,
        ),
        trajectory_id=trajectory_id,
    )


def test_trajectory_findings_follow_merges_and_list_newest_first(
    harness: _TrajectoryHarness,
) -> None:
    """Findings of a trajectory name the merge target, newest occurrence first."""
    day1 = dt.datetime(2026, 12, 1, 9, 0, tzinfo=dt.UTC)
    day2 = dt.datetime(2026, 12, 2, 9, 0, tzinfo=dt.UTC)
    for inv_id, at in (("inv-1", day1), ("inv-2", day2)):
        harness.investigations.append(
            Investigation(
                investigation_id=inv_id,
                observed_agent_key=harness.agent_key,
                status=InvestigationStatus.DONE,
                window_start=at.isoformat(),
                window_end=at.isoformat(),
            )
        )
    occurrences = [
        InsightOccurrence(
            occurrence_id="occ-1",
            insight_id="ins-dup",
            occurrence_state=OccurrenceState.TRACKED,
            investigation_id="inv-1",
            created_at=day1,
            observed_agent_key=harness.agent_key,
            label="ins-dup",
            finding_count=1,
            trajectory_ids=["t-1", "t-2"],
            trajectory_count=2,
            examples=[_build_finding_example("t-1", "Looped.")],
        ),
        InsightOccurrence(
            occurrence_id="occ-2",
            insight_id="ins-main",
            occurrence_state=OccurrenceState.TRACKED,
            investigation_id="inv-2",
            created_at=day2,
            observed_agent_key=harness.agent_key,
            label="ins-main",
            finding_count=1,
            trajectory_ids=["t-1"],
            trajectory_count=1,
            examples=[_build_finding_example("t-2", "Other trajectory.")],
        ),
    ]
    harness.insights.save_investigation_result(
        new_insights=[
            Insight(
                insight_id=insight_id,
                observed_agent_key=harness.agent_key,
                label=label,
                status=InsightStatus.NEW,
                created_at=day1,
                updated_at=day2,
            )
            for insight_id, label in (
                ("ins-main", "Main label"),
                ("ins-dup", "Duplicate"),
            )
        ],
        seen_insight_ids=[],
        recurring_insight_ids=[],
        relabelled={},
        occurrences=occurrences,
        now=day2,
    )
    assert harness.insights.merge_insight(
        insight_id="ins-dup", target_insight_id="ins-main"
    )

    found = harness.reader.list_trajectory_findings("t-1", limit=10)

    assert [
        (f.occurrence_id, f.insight_id, f.insight_label, f.actual_behavior)
        for f in found
    ] == [
        ("occ-2", "ins-main", "Main label", None),
        ("occ-1", "ins-main", "Main label", "Looped."),
    ]
    assert [
        f.occurrence_id
        for f in harness.reader.list_trajectory_findings("t-1", limit=1)
    ] == ["occ-2"]
    assert harness.reader.list_trajectory_findings("t-9", limit=10) == []
