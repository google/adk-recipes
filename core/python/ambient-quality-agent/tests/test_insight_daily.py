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

"""The per-day figures of insights, read through `InMemoryInsightReader`.

A share of several days is a sum of numerators over a sum of denominators, so
the reader returns both per UTC day and leaves the windows to the caller. These
tests hold the rules that decide which investigation counts on which day, and
that the days add up to the share the list already shows.

`test_insight_reader` covers the SQL the BigQuery reader emits for the same
contract, and `test_insight_tools` the range the tool asks for.
"""

from __future__ import annotations

import asyncio
import datetime as dt
from typing import Any

import pytest
from ambient_quality_agent.standalone.insight_reader import (
    InMemoryInsightReader,
)
from ambient_quality_agent.standalone.insights import InMemoryInsightStore
from ambient_quality_agent.standalone.store import InMemoryStore, Insights
from ambient_quality_agent.tools.insights.models import (
    Insight,
    InsightOccurrence,
    InsightStatus,
    OccurrenceState,
)
from ambient_quality_agent.tools.insights.reader import (
    is_counted_investigation,
)
from ambient_quality_agent.tools.investigations.models import (
    CustomOverrides,
    Investigation,
    InvestigationCounters,
    InvestigationStatus,
)
from ambient_quality_agent.tools.orchestrator import insight_tools

from .conftest import StateContext

_AGENT = "watched-agent"
_TODAY = dt.date(2026, 12, 5)
_START = dt.date(2026, 11, 5)


@pytest.fixture
def backing() -> InMemoryStore:
    return InMemoryStore()


@pytest.fixture
def reader(backing: InMemoryStore) -> InMemoryInsightReader:
    return InMemoryInsightReader(backing, observed_agent_key=_AGENT)


def _build_investigation(
    investigation_id: str,
    window_end: str | None,
    *,
    scanned: int = 1000,
    judged: int = 100,
    estimated: bool = True,
    **fields: Any,
) -> Investigation:
    """Builds a finished investigation of the agent.

    Args:
        investigation_id: Its id.
        window_end: When its window ended.
        scanned: Its `trajectories_scanned`.
        judged: Conversations it passed; zero for one without a result.
        estimated: Whether it recorded estimates.
        **fields: Field overrides for the record.

    Returns:
        The investigation.
    """
    defaults: dict[str, Any] = {
        "observed_agent_key": _AGENT,
        "status": InvestigationStatus.DONE,
        "trigger_type": "scheduled",
        "counters": InvestigationCounters(
            trajectories_scanned=scanned,
            trajectories_evaluated=judged,
            trajectories_eval_passed=judged,
            estimated_trajectories_eval_passed=scanned if estimated else 0,
        ),
    }
    return Investigation(
        investigation_id=investigation_id,
        window_end=window_end,
        **{**defaults, **fields},
    )


def _build_occurrence(
    investigation_id: str,
    insight_id: str = "a",
    *,
    reviewed: int = 1,
    estimated: float | None = None,
) -> InsightOccurrence:
    return InsightOccurrence(
        occurrence_id=f"occ-{insight_id}-{investigation_id}",
        insight_id=insight_id,
        occurrence_state=OccurrenceState.TRACKED,
        investigation_id=investigation_id,
        created_at=dt.datetime(2026, 12, 1, tzinfo=dt.UTC),
        observed_agent_key=_AGENT,
        label="an issue",
        trajectory_count=reviewed,
        estimated_trajectory_count=estimated,
    )


def _seed(
    backing: InMemoryStore,
    investigations: list[Investigation],
    occurrences: list[InsightOccurrence],
    insight_ids: tuple[str, ...] = ("a",),
) -> None:
    """Stores investigations, insights and their occurrences.

    Args:
        backing: The store to fill.
        investigations: The investigations.
        occurrences: The occurrences.
        insight_ids: The insights to create.
    """
    for investigation in investigations:
        backing.save_investigation(investigation)
    moment = dt.datetime(2026, 12, 1, tzinfo=dt.UTC)
    backing.update_insights(
        lambda current: Insights(
            {
                insight_id: Insight(
                    insight_id=insight_id,
                    observed_agent_key=_AGENT,
                    label="an issue",
                    status=InsightStatus.NEW,
                    created_at=moment,
                    updated_at=moment,
                )
                for insight_id in insight_ids
            },
            list(occurrences),
            current.root_causes,
        )
    )


def _read(
    reader: InMemoryInsightReader,
    ambient: bool | None = None,
    insight_ids: tuple[str, ...] = ("a",),
) -> tuple[list[dict[str, Any]], dict[str, list[dict[str, Any]]]]:
    """Reads the totals and the insights' days of the whole test range.

    Args:
        reader: The reader under test.
        ambient: The trigger class to count.
        insight_ids: The insights to look up.

    Returns:
        A tuple of (the totals, each insight's days), as JSON-safe dicts.
    """
    totals = reader.list_daily_totals(
        start_day=_START, end_day=_TODAY, ambient=ambient
    )
    days = reader.get_insight_daily(
        insight_ids, start_day=_START, end_day=_TODAY, ambient=ambient
    )
    return (
        [total.model_dump(mode="json") for total in totals],
        {
            insight_id: [point.model_dump(mode="json") for point in points]
            for insight_id, points in days.items()
        },
    )


def test_a_day_sums_the_investigations_whose_window_ended_on_it(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing,
        [
            _build_investigation(
                "r1", "2026-12-03T06:00:00+00:00", scanned=500
            ),
            _build_investigation(
                "r2", "2026-12-03T18:00:00+00:00", scanned=700
            ),
            _build_investigation(
                "r3", "2026-12-04T06:00:00+00:00", scanned=300
            ),
        ],
        [
            _build_occurrence("r1", reviewed=4, estimated=40.0),
            _build_occurrence("r2", reviewed=6, estimated=33.5),
            _build_occurrence("r3", reviewed=2, estimated=10.0),
        ],
    )

    totals, days = _read(reader)

    assert totals == [
        {
            "day": "2026-12-03",
            "investigations": 2,
            "share_investigations": 2,
            "trajectories_scanned": 1200,
        },
        {
            "day": "2026-12-04",
            "investigations": 1,
            "share_investigations": 1,
            "trajectories_scanned": 300,
        },
    ]
    assert days == {
        "a": [
            {
                "day": "2026-12-03",
                "trajectory_count": 10,
                "estimated_trajectory_count": 73.5,
                "investigations": 2,
            },
            {
                "day": "2026-12-04",
                "trajectory_count": 2,
                "estimated_trajectory_count": 10.0,
                "investigations": 1,
            },
        ]
    }


def test_a_day_is_the_utc_day_of_the_window_end(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing,
        [_build_investigation("r1", "2026-12-03T23:30:00-02:00")],
        [_build_occurrence("r1")],
    )

    totals, days = _read(reader)

    assert [total["day"] for total in totals] == ["2026-12-04"]
    assert [point["day"] for point in days["a"]] == ["2026-12-04"]


def test_an_on_demand_investigation_is_left_out_of_the_ambient_figures(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    """It reads the look-back again, so counted with the automatic ones it
    would put the same conversations into a share twice."""
    _seed(
        backing,
        [
            _build_investigation(
                "auto", "2026-12-03T06:00:00+00:00", scanned=500
            ),
            _build_investigation(
                "asked",
                "2026-12-03T09:00:00+00:00",
                scanned=900,
                trigger_type="manual",
            ),
        ],
        [
            _build_occurrence("auto", reviewed=4, estimated=40.0),
            _build_occurrence("asked", reviewed=7, estimated=70.0),
        ],
    )

    figures = {
        ambient: (
            _read(reader, ambient)[0][0]["trajectories_scanned"],
            _read(reader, ambient)[1]["a"][0]["trajectory_count"],
            _read(reader, ambient)[1]["a"][0]["estimated_trajectory_count"],
            _read(reader, ambient)[1]["a"][0]["investigations"],
        )
        for ambient in (True, False, None)
    }

    assert figures == {
        True: (500, 4, 40.0, 1),
        False: (900, 7, 70.0, 1),
        None: (1400, 11, 110.0, 2),
    }


@pytest.mark.parametrize(
    "counters",
    [
        InvestigationCounters(),
        InvestigationCounters(
            trajectories_scanned=500,
            trajectories_evaluated=40,
            trajectories_eval_errored=40,
        ),
    ],
    ids=["failed with zero counters", "every evaluation errored"],
)
def test_an_investigation_that_judged_nothing_is_not_counted(
    backing: InMemoryStore,
    reader: InMemoryInsightReader,
    counters: InvestigationCounters,
) -> None:
    """A day whose only investigation passed and failed nothing is not a day
    with a result: it has no pass rate and no share."""
    _seed(
        backing,
        [
            _build_investigation(
                "r1",
                "2026-12-03T06:00:00+00:00",
                status=InvestigationStatus.FAILED,
                counters=counters,
            )
        ],
        [_build_occurrence("r1")],
    )

    assert _read(reader) == ([], {})


def test_an_investigation_without_a_window_is_not_counted(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing, [_build_investigation("r1", None)], [_build_occurrence("r1")]
    )

    assert _read(reader) == ([], {})
    assert not is_counted_investigation(_build_investigation("r1", None), None)


def test_a_selector_investigation_counts_as_reviewed_but_has_no_estimate(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    """It reviewed the conversations it chose, not a sample of all traffic, so
    its conversations are counted and its estimate is not."""
    _seed(
        backing,
        [
            _build_investigation(
                "stored",
                "2026-12-03T06:00:00+00:00",
                effective_config={"investigation_selector_sql": "SELECT 1"},
            ),
            _build_investigation(
                "custom",
                "2026-12-03T09:00:00+00:00",
                custom_overrides=CustomOverrides(selector_sql="SELECT 2"),
            ),
        ],
        [
            _build_occurrence("stored", reviewed=5, estimated=50.0),
            _build_occurrence("custom", reviewed=3, estimated=30.0),
        ],
    )

    totals, days = _read(reader)

    assert totals == [
        {
            "day": "2026-12-03",
            "investigations": 2,
            "share_investigations": 0,
            "trajectories_scanned": 0,
        }
    ]
    assert days["a"] == [
        {
            "day": "2026-12-03",
            "trajectory_count": 8,
            "estimated_trajectory_count": None,
            "investigations": 2,
        }
    ]


def test_a_day_mixes_a_share_investigation_with_one_that_has_no_estimate(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    """The numerator and the denominator leave out the same investigation."""
    _seed(
        backing,
        [
            _build_investigation(
                "share", "2026-12-03T06:00:00+00:00", scanned=400
            ),
            _build_investigation(
                "plain",
                "2026-12-03T09:00:00+00:00",
                scanned=900,
                estimated=False,
            ),
        ],
        [
            _build_occurrence("share", reviewed=2, estimated=20.0),
            _build_occurrence("plain", reviewed=3, estimated=None),
        ],
    )

    totals, days = _read(reader)

    assert totals[0]["investigations"] == 2
    assert totals[0]["share_investigations"] == 1
    assert totals[0]["trajectories_scanned"] == 400
    assert days["a"][0]["trajectory_count"] == 5
    assert days["a"][0]["estimated_trajectory_count"] == 20.0


def test_a_day_the_insight_was_not_seen_is_absent_from_its_points_and_present_in_the_totals(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    """Absent from the points and present in the totals is a real zero; absent
    from both is a day without a result."""
    _seed(
        backing,
        [
            _build_investigation("r1", "2026-12-01T06:00:00+00:00"),
            _build_investigation("r2", "2026-12-02T06:00:00+00:00"),
            _build_investigation("r4", "2026-12-04T06:00:00+00:00"),
        ],
        [_build_occurrence("r2")],
        insight_ids=("a", "never-seen"),
    )

    totals, days = _read(reader, insight_ids=("a", "never-seen"))

    assert [total["day"] for total in totals] == [
        "2026-12-01",
        "2026-12-02",
        "2026-12-04",
    ]
    assert [point["day"] for point in days["a"]] == ["2026-12-02"]
    assert "never-seen" not in days


def test_the_range_includes_both_of_its_days(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing,
        [
            _build_investigation("before", "2026-11-04T23:59:59+00:00"),
            _build_investigation("first", "2026-11-05T00:00:00+00:00"),
            _build_investigation("last", "2026-12-05T23:59:59+00:00"),
            _build_investigation("after", "2026-12-06T00:00:00+00:00"),
        ],
        [
            _build_occurrence("before"),
            _build_occurrence("first"),
            _build_occurrence("last"),
            _build_occurrence("after"),
        ],
    )

    totals, days = _read(reader)

    assert [total["day"] for total in totals] == ["2026-11-05", "2026-12-05"]
    assert [point["day"] for point in days["a"]] == ["2026-11-05", "2026-12-05"]


def test_a_merged_duplicate_counts_for_its_target(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing,
        [_build_investigation("r1", "2026-12-03T06:00:00+00:00")],
        [
            _build_occurrence("r1", "kept", reviewed=2, estimated=20.0),
            _build_occurrence("r1", "duplicate", reviewed=3, estimated=30.0),
        ],
        insight_ids=("kept", "duplicate"),
    )
    InMemoryInsightStore(backing, observed_agent_key=_AGENT).merge_insight(
        insight_id="duplicate", target_insight_id="kept"
    )

    _, days = _read(reader, insight_ids=("kept", "duplicate"))

    assert days == {
        "kept": [
            {
                "day": "2026-12-03",
                "trajectory_count": 5,
                "estimated_trajectory_count": 50.0,
                # Two occurrences, one investigation.
                "investigations": 1,
            }
        ]
    }


def test_another_agents_investigation_is_not_counted(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing,
        [
            _build_investigation(
                "theirs",
                "2026-12-03T06:00:00+00:00",
                observed_agent_key="somebody-else",
            )
        ],
        [_build_occurrence("theirs")],
    )

    assert _read(reader) == ([], {})


def test_looking_up_no_insight_returns_no_day(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    _seed(
        backing,
        [_build_investigation("r1", "2026-12-03T06:00:00+00:00")],
        [_build_occurrence("r1")],
    )

    totals, days = _read(reader, insight_ids=())

    assert len(totals) == 1
    assert days == {}


def test_first_seen_is_the_window_end_of_the_first_investigation_whatever_its_trigger(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    """An insight first seen by an on-demand investigation is not new later,
    when the automatic ones see it: its first day is before their days."""
    _seed(
        backing,
        [
            _build_investigation(
                "asked", "2026-11-20T06:00:00+00:00", trigger_type="manual"
            ),
            _build_investigation("auto", "2026-12-03T06:00:00+00:00"),
        ],
        [],
    )
    older = _build_occurrence("asked").model_copy(
        update={"created_at": dt.datetime(2026, 11, 20, 7, tzinfo=dt.UTC)}
    )
    backing.update_insights(
        lambda current: Insights(
            current.insights,
            [older, _build_occurrence("auto")],
            current.root_causes,
        )
    )

    view = reader.get_insight("a")
    _, days = _read(reader, ambient=True)

    assert view is not None
    assert view.first_seen_at == dt.datetime(2026, 11, 20, 6, tzinfo=dt.UTC)
    assert view.first_investigation_id == "asked"
    assert view.first_seen_at.date() < dt.date.fromisoformat(
        days["a"][0]["day"]
    )


def test_the_days_sum_to_the_lifetime_share(
    backing: InMemoryStore, reader: InMemoryInsightReader
) -> None:
    """Sum of the numerators over sum of the denominators, from the first day
    the insight was seen to the last, is the share the list shows for it."""
    _seed(
        backing,
        [
            _build_investigation(
                "r0", "2026-11-30T06:00:00+00:00", scanned=5000
            ),
            _build_investigation(
                "r1", "2026-12-01T06:00:00+00:00", scanned=2044
            ),
            _build_investigation(
                "r2", "2026-12-02T06:00:00+00:00", scanned=1547
            ),
            _build_investigation(
                "r3", "2026-12-02T18:00:00+00:00", scanned=800
            ),
            _build_investigation(
                "r4", "2026-12-03T06:00:00+00:00", scanned=1100
            ),
            _build_investigation(
                "r5", "2026-12-04T06:00:00+00:00", scanned=9000
            ),
        ],
        [
            _build_occurrence("r1", reviewed=67, estimated=73.2),
            _build_occurrence("r3", reviewed=12, estimated=16.6),
            _build_occurrence("r4", reviewed=5, estimated=6.9),
        ],
    )

    totals, days = _read(reader)
    view = reader.get_insight("a")

    points = days["a"]
    seen = {point["day"] for point in points}
    lived = [
        total
        for total in totals
        if min(seen) <= total["day"] <= max(seen)
        and total["share_investigations"]
    ]
    numerator = sum(point["estimated_trajectory_count"] for point in points)
    denominator = sum(total["trajectories_scanned"] for total in lived)
    assert view is not None
    assert denominator == 2044 + 1547 + 800 + 1100
    assert view.estimated_share == pytest.approx(numerator / denominator)
    assert numerator / denominator == pytest.approx(96.7 / 5491)


# --- through the tools ------------------------------------------------------ #


@pytest.fixture
def use_reader(
    monkeypatch: pytest.MonkeyPatch, reader: InMemoryInsightReader
) -> InMemoryInsightReader:
    """Installs the reader behind the tools, and pins today to `_TODAY`."""
    monkeypatch.setattr(insight_tools, "reader_factory", lambda state: reader)
    monkeypatch.setattr(insight_tools, "_read_utc_today", lambda: _TODAY)
    return reader


def _seed_two_days(backing: InMemoryStore) -> None:
    """Stores an insight seen on one of two days with a result.

    Args:
        backing: The store to fill.
    """
    _seed(
        backing,
        [
            _build_investigation(
                "r1", "2026-12-03T06:00:00+00:00", scanned=2000
            ),
            _build_investigation(
                "r2", "2026-12-05T06:00:00+00:00", scanned=1000
            ),
            _build_investigation(
                "asked",
                "2026-12-05T09:00:00+00:00",
                scanned=3000,
                trigger_type="custom",
            ),
        ],
        [
            _build_occurrence("r1", reviewed=4, estimated=40.0),
            _build_occurrence("asked", reviewed=9, estimated=90.0),
        ],
        insight_ids=("a", "quiet"),
    )


def test_the_list_carries_the_days_and_their_totals(
    backing: InMemoryStore, use_reader: InMemoryInsightReader
) -> None:
    _seed_two_days(backing)

    out = asyncio.run(
        insight_tools.list_insights(
            StateContext(), daily_days=31, daily_trigger="Ambient"
        )
    )

    assert out["daily_totals"] == {
        "start_day": "2026-11-05",
        "end_day": "2026-12-05",
        "trigger": "ambient",
        "days": [
            {
                "day": "2026-12-03",
                "investigations": 1,
                "share_investigations": 1,
                "trajectories_scanned": 2000,
            },
            {
                "day": "2026-12-05",
                "investigations": 1,
                "share_investigations": 1,
                "trajectories_scanned": 1000,
            },
        ],
    }
    by_id = {insight["insight_id"]: insight for insight in out["insights"]}
    assert by_id["a"]["daily"] == [
        {
            "day": "2026-12-03",
            "trajectory_count": 4,
            "estimated_trajectory_count": 40.0,
            "investigations": 1,
        }
    ]
    # Never seen in the range: an empty list, not null, which says "asked".
    assert by_id["quiet"]["daily"] == []


def test_without_a_trigger_the_days_count_every_investigation(
    backing: InMemoryStore, use_reader: InMemoryInsightReader
) -> None:
    _seed_two_days(backing)

    out = asyncio.run(insight_tools.list_insights(StateContext(), daily_days=3))

    assert out["daily_totals"]["start_day"] == "2026-12-03"
    assert out["daily_totals"]["trigger"] == ""
    assert [
        (day["day"], day["investigations"], day["trajectories_scanned"])
        for day in out["daily_totals"]["days"]
    ] == [("2026-12-03", 1, 2000), ("2026-12-05", 2, 4000)]
    by_id = {insight["insight_id"]: insight for insight in out["insights"]}
    assert [point["day"] for point in by_id["a"]["daily"]] == [
        "2026-12-03",
        "2026-12-05",
    ]


def test_without_daily_days_the_answer_has_no_days(
    backing: InMemoryStore, use_reader: InMemoryInsightReader
) -> None:
    _seed_two_days(backing)

    listed = asyncio.run(insight_tools.list_insights(StateContext()))
    detail = asyncio.run(
        insight_tools.get_insight(
            StateContext(), insight_id="a", include_traces=False
        )
    )

    assert listed["daily_totals"] is None
    assert {insight["daily"] for insight in listed["insights"]} == {None}
    assert detail["daily_totals"] is None
    assert detail["insight"]["daily"] is None


def test_the_detail_carries_the_days_of_its_insight(
    backing: InMemoryStore, use_reader: InMemoryInsightReader
) -> None:
    _seed_two_days(backing)

    detail = asyncio.run(
        insight_tools.get_insight(
            StateContext(),
            insight_id="a",
            include_traces=False,
            daily_days=31,
            daily_trigger="non_ambient",
        )
    )

    assert detail["daily_totals"]["trigger"] == "non_ambient"
    assert detail["daily_totals"]["days"] == [
        {
            "day": "2026-12-05",
            "investigations": 1,
            "share_investigations": 1,
            "trajectories_scanned": 3000,
        }
    ]
    assert detail["insight"]["daily"] == [
        {
            "day": "2026-12-05",
            "trajectory_count": 9,
            "estimated_trajectory_count": 90.0,
            "investigations": 1,
        }
    ]
