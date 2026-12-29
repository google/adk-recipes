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

"""Tests for the orchestrator insight tools.

Fakes go in behind the `reader_factory` and `store_factory` seams, so these
exercise the tools' argument handling, pagination-token round-tripping and JSON
shaping without any BigQuery. The SQL itself is covered by
`test_insight_reader.py` and `test_insight_store.py`.
"""

from __future__ import annotations

import asyncio
import datetime as dt
from typing import Any

import pytest
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.models import (
    DailyShareTotal,
    FindingExample,
    InsightDay,
    InsightOccurrence,
    InsightStatus,
    InsightView,
    OccurrenceState,
    ProposedEdit,
    RootCause,
)
from ambient_quality_agent.tools.insights.reader import InsightOrder
from ambient_quality_agent.tools.orchestrator import (
    insight_tools,
    paging,
    trajectory_tools,
)
from ambient_quality_agent.tools.trajectories.models import (
    IngestStatus,
    InvestigationTrajectory,
)
from google.api_core.exceptions import NotFound

from .conftest import StateContext

_NOW = dt.datetime(2026, 6, 1, tzinfo=dt.UTC)


def _call_list(*args: Any, **kwargs: Any) -> dict[str, Any]:
    """Executes the async `list_insights` tool synchronously for testing.

    Args:
        *args: Positional arguments for `list_insights`.
        **kwargs: Keyword arguments for `list_insights`.

    Returns:
        Dictionary result from `list_insights`.
    """
    return asyncio.run(insight_tools.list_insights(*args, **kwargs))


def _call_get(*args: Any, **kwargs: Any) -> dict[str, Any]:
    """Executes the async `get_insight` tool synchronously for testing.

    Args:
        *args: Positional arguments for `get_insight`.
        **kwargs: Keyword arguments for `get_insight`.

    Returns:
        Dictionary result from `get_insight`.
    """
    return asyncio.run(insight_tools.get_insight(*args, **kwargs))


def _summary(insight_id: str = "ins-1", count: int = 3) -> InsightView:
    return InsightView(
        insight_id=insight_id,
        observed_agent_key="agent",
        label="made no tool call",
        status=InsightStatus.RECURRING,
        created_at=_NOW,
        updated_at=_NOW,
        occurrence_count=count,
        last_investigation_id="run-9",
        last_investigation_at=_NOW,
    )


def _occurrence(
    investigation_id: str = "run-9",
    with_trace: bool = True,
    trajectory_ids: list[str] | None = None,
) -> InsightOccurrence:
    return InsightOccurrence(
        occurrence_id=f"occ-{investigation_id}",
        insight_id="ins-1",
        occurrence_state=OccurrenceState.TRACKED,
        investigation_id=investigation_id,
        created_at=_NOW,
        observed_agent_key="agent",
        label="made no tool call",
        finding_count=1,
        trajectory_ids=trajectory_ids if trajectory_ids is not None else [],
        examples=[
            FindingExample(
                finding=Finding(
                    expected_behavior="call create_ticket",
                    actual_behavior="no tool call was made",
                    trajectory_id="case-1",
                ),
                trajectory_id="case-1",
                turns=[{"role": "user"}] if with_trace else [],
            )
        ],
    )


class _FakeReader:
    """Records read-method calls and returns canned pages."""

    def __init__(
        self,
        *,
        summaries: list[InsightView] | None = None,
        total: int = 0,
        insight: InsightView | None = None,
        occurrences: list[InsightOccurrence] | None = None,
        occ_total: int = 0,
        root_causes: list[RootCause] | None = None,
        conversations: int = 0,
    ) -> None:
        self._summaries = summaries or []
        self._total = total
        self._insight = insight
        self._occurrences = occurrences or []
        self._occ_total = occ_total
        self._root_causes = root_causes or []
        self._conversations = conversations
        self.list_calls: list[dict[str, Any]] = []
        self.conversation_calls: list[dict[str, Any]] = []
        self.occ_calls: list[dict[str, Any]] = []
        self.root_cause_calls: list[dict[str, Any]] = []
        self.daily_totals_calls: list[dict[str, Any]] = []
        self.daily_calls: list[dict[str, Any]] = []
        self.daily_error: Exception | None = None

    def list_daily_totals(self, *, start_day, end_day, ambient):
        self.daily_totals_calls.append(
            {"start_day": start_day, "end_day": end_day, "ambient": ambient}
        )
        if self.daily_error is not None:
            raise self.daily_error
        return [
            DailyShareTotal(
                day=end_day,
                investigations=4,
                share_investigations=3,
                trajectories_scanned=2044,
            )
        ]

    def get_insight_daily(self, insight_ids, *, start_day, end_day, ambient):
        self.daily_calls.append(
            {
                "insight_ids": list(insight_ids),
                "start_day": start_day,
                "end_day": end_day,
                "ambient": ambient,
            }
        )
        return {
            "ins-1": [
                InsightDay(
                    day=end_day,
                    trajectory_count=67,
                    estimated_trajectory_count=73.2,
                    investigations=4,
                )
            ]
        }

    def list_insights(
        self,
        *,
        statuses,
        investigation_id,
        limit,
        offset,
        window_start=None,
        window_end=None,
        has_root_cause=None,
        order_by=InsightOrder.RECENT,
        day=None,
        query=None,
    ):
        self.list_calls.append(
            {
                "day": day,
                "query": query,
                "statuses": statuses,
                "investigation_id": investigation_id,
                "limit": limit,
                "offset": offset,
                "window_start": window_start,
                "window_end": window_end,
                "has_root_cause": has_root_cause,
                "order_by": order_by,
            }
        )
        return self._summaries, self._total

    def count_affected_conversations(
        self,
        *,
        statuses,
        investigation_id,
        window_start=None,
        window_end=None,
        has_root_cause=None,
        day=None,
        query=None,
    ):
        self.conversation_calls.append(
            {
                "day": day,
                "query": query,
                "statuses": statuses,
                "investigation_id": investigation_id,
                "window_start": window_start,
                "window_end": window_end,
                "has_root_cause": has_root_cause,
            }
        )
        return self._conversations

    def get_insight(self, insight_id):
        return self._insight

    def list_root_causes(self, insight_id, *, history=False):
        self.root_cause_calls.append(
            {"insight_id": insight_id, "history": history}
        )
        return [r for r in self._root_causes if r.insight_id == insight_id]

    def list_occurrences(self, *, insight_id, investigation_id, limit, offset):
        self.occ_calls.append(
            {
                "insight_id": insight_id,
                "investigation_id": investigation_id,
                "limit": limit,
                "offset": offset,
            }
        )
        return self._occurrences, self._occ_total

    def get_insight_with_occurrences(
        self, *, insight_id, investigation_id, limit, offset
    ):
        # Mirror the real reader: compose the summary + occurrence reads, so the
        # tool tests still observe the recorded occurrence call.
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


@pytest.fixture
def use_reader(monkeypatch: pytest.MonkeyPatch):
    """Return a setter that installs a fake reader behind the tool factory."""

    def _install(reader: _FakeReader) -> _FakeReader:
        monkeypatch.setattr(
            insight_tools, "reader_factory", lambda state: reader
        )
        return reader

    return _install


# --- page token codec ---------------------------------------------------------


def test_page_token_round_trip() -> None:
    assert paging.decode_page_token(paging.encode_page_token(60)) == 60
    assert paging.decode_page_token("") == 0
    assert paging.decode_page_token("not-a-token") == 0


# --- list_insights ------------------------------------------------------------


def test_list_insights_returns_page_and_next_token(use_reader) -> None:
    # 30 returned out of 70 total -> there is a next page.
    reader = use_reader(
        _FakeReader(
            summaries=[_summary(f"ins-{i}") for i in range(30)], total=70
        )
    )

    out = _call_list(StateContext())

    assert len(out["insights"]) == 30
    assert out["total"] == 70
    assert out["next_page_token"] is not None
    assert reader.list_calls[0]["limit"] == insight_tools.INSIGHTS_PAGE_SIZE
    assert reader.list_calls[0]["offset"] == 0
    # Results are JSON-safe dicts, not models.
    assert out["insights"][0]["status"] == "RECURRING"


def test_list_insights_last_page_has_no_next_token(use_reader) -> None:
    use_reader(_FakeReader(summaries=[_summary()], total=1))

    out = _call_list(StateContext())

    assert out["next_page_token"] is None


def test_list_insights_counts_conversations_over_the_whole_set(
    use_reader,
) -> None:
    """The page is capped; the count is not. A caller that summed what it was
    handed would state a fraction of the deployment as the total."""
    use_reader(
        _FakeReader(
            summaries=[_summary(f"ins-{i}") for i in range(30)],
            total=70,
            conversations=41,
        )
    )

    out = _call_list(StateContext())

    assert out["conversations"] == 41


def test_list_insights_counts_conversations_under_the_page_filters(
    use_reader,
) -> None:
    """Two reads, one question. A count over a different set than the list
    describes would be a figure about something the reader cannot see."""
    reader = use_reader(_FakeReader(summaries=[_summary()], total=1))

    _call_list(
        StateContext(),
        status="NEW",
        investigation_id="run-7",
        has_root_cause="true",
        window_start="2026-06-01T00:00:00Z",
    )

    listed = dict(reader.list_calls[0])
    # Paging and ranking shape the page, not the set the count covers.
    del listed["limit"], listed["offset"], listed["order_by"]
    assert reader.conversation_calls[0] == listed


def test_list_insights_forwards_a_day_to_the_list_and_its_header(
    use_reader,
) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    out = _call_list(StateContext(), status="new", day="2026-09-20")

    assert "error" not in out
    assert reader.list_calls[0]["day"] == "2026-09-20"
    assert reader.list_calls[0]["statuses"] == [InsightStatus.NEW]
    assert reader.conversation_calls[0]["day"] == "2026-09-20"


@pytest.mark.parametrize(
    "day", ["2026-02-30", "20260920", "2026-9-20", "yesterday"]
)
def test_list_insights_refuses_a_day_that_is_not_one(
    use_reader, day: str
) -> None:
    """Refused rather than dropped: a caller that asked for one day and got
    every insight would read the whole list as that day's."""
    reader = use_reader(_FakeReader())

    out = _call_list(StateContext(), day=day)

    assert "YYYY-MM-DD" in out["error"]
    assert reader.list_calls == []


def test_list_insights_refuses_recurring_on_a_day(use_reader) -> None:
    """No day is stamped with a recurrence, so the answer would always be an
    empty list that reads as "nothing recurred"."""
    reader = use_reader(_FakeReader())

    out = _call_list(StateContext(), status="RECURRING", day="2026-09-20")

    assert "RECURRING" in out["error"]
    assert reader.list_calls == []


def test_list_insights_page_token_advances_offset(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[_summary()], total=100))
    token = paging.encode_page_token(30)

    _call_list(StateContext(), page_token=token)

    assert reader.list_calls[0]["offset"] == 30


@pytest.mark.parametrize(
    ("page", "offset"), [(0, 0), (1, 0), (2, 10), (4, 30), (-3, 0)]
)
def test_list_insights_page_number_counts_pages_of_the_page_size(
    use_reader, page: int, offset: int
) -> None:
    reader = use_reader(_FakeReader(summaries=[_summary()], total=100))

    _call_list(StateContext(), page_size=10, page=page)

    assert reader.list_calls[0]["offset"] == offset


@pytest.mark.parametrize(
    "past_the_end",
    [
        {"page": 10**20},
        {"page_size": 100, "page": 2**62},
        {"page_token": paging.encode_page_token(10**30)},
    ],
    ids=["huge page", "product overflows", "forged token"],
)
def test_list_insights_bounds_a_page_far_past_the_end(
    use_reader, past_the_end: dict
) -> None:
    """An offset the database cannot hold would be its error, not an empty
    page; the list of investigations bounds its offset the same way."""
    reader = use_reader(_FakeReader(summaries=[], total=7))

    out = _call_list(StateContext(), **past_the_end)

    assert reader.list_calls[0]["offset"] == paging.MAX_PAGE_OFFSET == 2**63 - 1
    assert out["insights"] == []
    assert out["total"] == 7
    assert out["next_page_token"] is None


def test_a_page_offset_is_resolved_from_the_token_before_the_number() -> None:
    token = paging.encode_page_token(40)

    assert paging.resolve_page_offset(token, 9, 10) == 40
    assert paging.resolve_page_offset("", 3, 10) == 20
    assert paging.resolve_page_offset("", 0, 10) == 0
    assert paging.resolve_page_offset("", -4, 10) == 0
    assert paging.resolve_page_offset("not a token", 3, 10) == 0


def test_list_insights_page_token_wins_over_a_page_number(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[_summary()], total=100))

    _call_list(
        StateContext(),
        page_size=10,
        page=5,
        page_token=paging.encode_page_token(30),
    )

    assert reader.list_calls[0]["offset"] == 30


def test_list_insights_status_filter_parsed(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext(), status="recurring")

    assert reader.list_calls[0]["statuses"] == [InsightStatus.RECURRING]


def test_list_insights_invalid_status_returns_error(use_reader) -> None:
    use_reader(_FakeReader())

    out = _call_list(StateContext(), status="bogus")

    assert "error" in out


def test_list_insights_all_status_is_no_filter(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext(), status="all")

    assert reader.list_calls[0]["statuses"] is None


def test_list_insights_defaults_to_the_recent_order(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext())

    assert reader.list_calls[0]["order_by"] is InsightOrder.RECENT


def test_list_insights_order_reaches_the_reader(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext(), order_by="impact")

    assert reader.list_calls[0]["order_by"] is InsightOrder.IMPACT


def test_list_insights_invalid_order_returns_error(use_reader) -> None:
    # Not a silent fallback to the default: the caller asked for a ranking, and
    # reading another one as "the top" is the mistake worth refusing.
    reader = use_reader(_FakeReader(summaries=[], total=0))

    out = _call_list(StateContext(), order_by="worst")

    assert "invalid order_by" in out["error"]
    assert reader.list_calls == []


def test_list_insights_page_size_reaches_the_reader(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext(), page_size=10)

    assert reader.list_calls[0]["limit"] == 10


def test_list_insights_page_size_is_capped(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext(), page_size=5_000)

    assert reader.list_calls[0]["limit"] == insight_tools.MAX_INSIGHTS_PAGE_SIZE


def test_list_insights_unset_page_size_takes_the_default(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext(), page_size=0)
    _call_list(StateContext(), page_size=-1)

    assert [call["limit"] for call in reader.list_calls] == [
        insight_tools.INSIGHTS_PAGE_SIZE,
        insight_tools.INSIGHTS_PAGE_SIZE,
    ]


def test_list_insights_offers_no_page_after_an_exact_last_one(
    use_reader,
) -> None:
    """A final page that is full still ends the listing.

    Thirty matches at ten a page: the third page fills itself, and the token is
    what says there is no fourth. An off-by-one here is a page of nothing that
    a client is invited to fetch.
    """
    use_reader(
        _FakeReader(
            summaries=[_summary(f"ins-{i}") for i in range(10)], total=30
        )
    )

    out = _call_list(
        StateContext(), page_size=10, page_token=paging.encode_page_token(20)
    )

    assert len(out["insights"]) == 10
    assert out["next_page_token"] is None


def test_list_insights_next_token_follows_the_page_size(use_reader) -> None:
    # The token is an offset, so a short page has to advance by what it held
    # rather than by the default -- otherwise paging skips rows.
    reader = use_reader(
        _FakeReader(
            summaries=[_summary(f"ins-{i}") for i in range(10)], total=70
        )
    )

    out = _call_list(StateContext(), page_size=10)
    _call_list(StateContext(), page_size=10, page_token=out["next_page_token"])

    assert reader.list_calls[1]["offset"] == 10


# --- per-day figures ----------------------------------------------------------

_TODAY = dt.date(2026, 12, 5)


@pytest.fixture
def pin_today(monkeypatch: pytest.MonkeyPatch) -> None:
    """Pins the UTC day the range of per-day figures ends on."""
    monkeypatch.setattr(insight_tools, "_read_utc_today", lambda: _TODAY)


def _has_running_loop() -> bool:
    """Says whether the calling thread runs an asyncio event loop.

    Returns:
        True on the event loop's thread, False on a worker thread.
    """
    try:
        asyncio.get_running_loop()
    except RuntimeError:
        return False
    return True


def test_the_reader_is_built_off_the_event_loop(
    monkeypatch: pytest.MonkeyPatch, pin_today
) -> None:
    """A deployed factory loads the agent's configuration, a blocking read
    that would stall every other request if it ran on the loop."""
    reader = _FakeReader(
        summaries=[_summary("ins-1")],
        total=1,
        insight=_summary("ins-1"),
    )
    built_on_loop: list[bool] = []

    def _build_reader(state: Any) -> _FakeReader:
        built_on_loop.append(_has_running_loop())
        return reader

    monkeypatch.setattr(insight_tools, "reader_factory", _build_reader)

    listed = _call_list(StateContext(), daily_days=7)
    got = _call_get(
        StateContext(), insight_id="ins-1", include_traces=False, daily_days=7
    )

    assert "error" not in listed and "error" not in got
    assert built_on_loop and not any(built_on_loop)


def test_the_range_ends_on_the_utc_day_of_the_call(
    use_reader, pin_today
) -> None:
    """Today included, so the range describes the days a caller's own clock
    asks the daily counters for."""
    reader = use_reader(
        _FakeReader(summaries=[_summary("ins-1"), _summary("ins-2")], total=2)
    )

    out = _call_list(StateContext(), daily_days=31, daily_trigger=" Ambient")

    expected = {
        "start_day": dt.date(2026, 11, 5),
        "end_day": _TODAY,
        "ambient": True,
    }
    assert reader.daily_totals_calls == [expected]
    # One read for the ids of the page, not one per insight.
    assert reader.daily_calls == [
        {"insight_ids": ["ins-1", "ins-2"], **expected}
    ]
    assert out["daily_totals"] == {
        "start_day": "2026-11-05",
        "end_day": "2026-12-05",
        "trigger": "ambient",
        "days": [
            {
                "day": "2026-12-05",
                "investigations": 4,
                "share_investigations": 3,
                "trajectories_scanned": 2044,
            }
        ],
    }
    first, second = out["insights"]
    assert first["daily"] == [
        {
            "day": "2026-12-05",
            "trajectory_count": 67,
            "estimated_trajectory_count": 73.2,
            "investigations": 4,
        }
    ]
    assert second["daily"] == []


def test_the_seam_reads_the_utc_date() -> None:
    before = dt.datetime.now(tz=dt.UTC).date()
    today = insight_tools._read_utc_today()
    after = dt.datetime.now(tz=dt.UTC).date()

    assert before <= today <= after


def test_one_day_is_today_alone(use_reader, pin_today) -> None:
    reader = use_reader(_FakeReader(summaries=[_summary()], total=1))

    _call_list(StateContext(), daily_days=1)

    assert reader.daily_totals_calls == [
        {"start_day": _TODAY, "end_day": _TODAY, "ambient": None}
    ]


def test_daily_days_above_the_cap_are_cut(use_reader, pin_today) -> None:
    reader = use_reader(_FakeReader(summaries=[_summary()], total=1))

    out = _call_list(StateContext(), daily_days=5000)

    assert insight_tools.MAX_DAILY_DAYS == 92
    assert reader.daily_totals_calls[0]["start_day"] == _TODAY - dt.timedelta(
        days=91
    )
    assert out["daily_totals"]["start_day"] == "2026-09-05"


@pytest.mark.parametrize("daily_days", [0, -5])
def test_without_daily_days_no_daily_read_is_made(
    use_reader, pin_today, daily_days: int
) -> None:
    """The list costs what it cost before, and its answer has no days. A
    trigger named without days is not read, so it cannot be refused."""
    reader = use_reader(_FakeReader(summaries=[_summary()], total=1))

    out = _call_list(
        StateContext(), daily_days=daily_days, daily_trigger="not a class"
    )

    assert "error" not in out
    assert reader.daily_totals_calls == []
    assert reader.daily_calls == []
    assert out["daily_totals"] is None
    assert out["insights"][0]["daily"] is None


def test_an_unknown_daily_trigger_is_refused(use_reader, pin_today) -> None:
    """Refused rather than ignored: figures of every investigation, served
    for a filter that was misspelled, would read as the filtered ones."""
    reader = use_reader(
        _FakeReader(summaries=[_summary()], total=1, insight=_summary())
    )

    listed = _call_list(StateContext(), daily_days=31, daily_trigger="manual")
    detail = _call_get(
        StateContext(),
        insight_id="ins-1",
        daily_days=31,
        daily_trigger="manual",
    )

    for out in (listed, detail):
        assert out == {
            "error": (
                "invalid daily_trigger 'manual'; expected one of: ambient, "
                "non_ambient."
            )
        }
    assert reader.list_calls == []
    assert reader.occ_calls == []


def test_the_daily_trigger_never_filters_the_list(
    use_reader, pin_today
) -> None:
    reader = use_reader(_FakeReader(summaries=[_summary()], total=1))

    _call_list(StateContext(), daily_days=31, daily_trigger="non_ambient")
    _call_list(StateContext())

    assert reader.list_calls[0] == reader.list_calls[1]
    assert reader.daily_calls[0]["ambient"] is False


def test_a_failed_daily_read_fails_the_list(use_reader, pin_today) -> None:
    """Days served without their totals would read as a share of nothing."""
    reader = use_reader(
        _FakeReader(summaries=[_summary()], total=1, insight=_summary())
    )
    reader.daily_error = RuntimeError("no such table")

    listed = _call_list(StateContext(), daily_days=7)
    detail = _call_get(
        StateContext(), insight_id="ins-1", include_traces=False, daily_days=7
    )

    assert listed == {"error": "failed to list insights: no such table"}
    assert detail == {"error": "failed to get insight: no such table"}


def test_get_insight_carries_the_days_of_its_insight(
    use_reader, pin_today
) -> None:
    reader = use_reader(
        _FakeReader(insight=_summary(), occurrences=[_occurrence()])
    )

    out = _call_get(
        StateContext(),
        insight_id="ins-1",
        include_traces=False,
        daily_days=31,
        daily_trigger="ambient",
    )
    plain = _call_get(StateContext(), insight_id="ins-1", include_traces=False)

    assert reader.daily_calls == [
        {
            "insight_ids": ["ins-1"],
            "start_day": dt.date(2026, 11, 5),
            "end_day": _TODAY,
            "ambient": True,
        }
    ]
    assert out["daily_totals"]["trigger"] == "ambient"
    assert out["daily_totals"]["days"][0]["trajectories_scanned"] == 2044
    assert out["insight"]["daily"][0]["estimated_trajectory_count"] == 73.2
    assert plain["daily_totals"] is None
    assert plain["insight"]["daily"] is None
    assert len(reader.daily_calls) == 1


# --- get_insight --------------------------------------------------------------


def test_get_insight_requires_id(use_reader) -> None:
    use_reader(_FakeReader())
    assert "error" in _call_get(StateContext(), insight_id="")


def test_get_insight_unknown_id_errors(use_reader) -> None:
    use_reader(_FakeReader(insight=None))

    out = _call_get(StateContext(), insight_id="missing")

    assert "error" in out


def test_get_insight_default_returns_full_history(use_reader) -> None:
    reader = use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(f"run-{i}") for i in range(30)],
            occ_total=90,
        )
    )

    out = _call_get(StateContext(), insight_id="ins-1")

    assert out["insight"]["insight_id"] == "ins-1"
    # Default view pages the whole occurrence history (no investigation_id filter).
    assert len(out["occurrences"]) == 30
    assert out["next_page_token"] is not None
    assert reader.occ_calls[0]["limit"] == insight_tools.OCCURRENCES_PAGE_SIZE
    assert reader.occ_calls[0]["investigation_id"] is None


def test_get_insight_run_id_filters_occurrence(use_reader) -> None:
    reader = use_reader(
        _FakeReader(
            insight=_summary(), occurrences=[_occurrence("run-3")], occ_total=1
        )
    )

    out = _call_get(
        StateContext(), insight_id="ins-1", investigation_id="run-3"
    )

    assert reader.occ_calls[0]["investigation_id"] == "run-3"
    assert out["next_page_token"] is None


def test_get_insight_can_strip_traces(use_reader) -> None:
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(with_trace=True)],
            occ_total=1,
        )
    )

    out = _call_get(StateContext(), insight_id="ins-1", include_traces=False)

    assert out["occurrences"][0]["examples"][0]["turns"] == []


def test_get_insight_keeps_traces_by_default(use_reader) -> None:
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(with_trace=True)],
            occ_total=1,
        )
    )

    out = _call_get(StateContext(), insight_id="ins-1")

    assert out["occurrences"][0]["examples"][0]["turns"] == [{"role": "user"}]


# --- resolving an occurrence's trajectories -----------------------------------


class _FakeTrajectoryReader:
    """Returns canned trajectory rows for the pairs it is asked about."""

    def __init__(
        self, rows: dict[tuple[str, str], InvestigationTrajectory] | None = None
    ) -> None:
        self._rows = rows or {}
        self.calls: list[list[tuple[str, str]]] = []

    def get_investigation_trajectories(self, keys):
        self.calls.append(list(keys))
        return {key: row for key, row in self._rows.items() if key in set(keys)}


@pytest.fixture
def use_trajectories(monkeypatch: pytest.MonkeyPatch):
    """Install a fake behind the trajectory tools' reader seam.

    `get_insight` reaches it through that module rather than through a seam of
    its own, so this is the one place to swap.
    """

    def _install(reader: _FakeTrajectoryReader) -> _FakeTrajectoryReader:
        monkeypatch.setattr(
            trajectory_tools, "reader_factory", lambda state: reader
        )
        return reader

    return _install


def _trajectory(
    trajectory_id: str, trace_ids: list[str] | None = None
) -> InvestigationTrajectory:
    return InvestigationTrajectory(
        investigation_id="run-9",
        observed_agent_key="agent",
        trajectory_id=trajectory_id,
        created_at=_NOW,
        ingestion_source="cloud_ops",
        source_trace_ids=["trace-1"] if trace_ids is None else trace_ids,
        ingest_status=IngestStatus.INGESTED,
    )


def test_an_occurrence_names_its_conversations_and_links_to_them(
    use_reader, use_trajectories
) -> None:
    """The payoff of the ids column: an insight resolves to the conversations it
    was found in, each openable in the console."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1"])],
            occ_total=1,
        )
    )
    use_trajectories(
        _FakeTrajectoryReader({("run-9", "case-1"): _trajectory("case-1")})
    )

    out = _call_get(StateContext(), insight_id="ins-1")

    trajectories = out["occurrences"][0]["investigation_trajectories"]
    assert [t["trajectory_id"] for t in trajectories] == ["case-1"]
    assert trajectories[0]["console_url"].endswith("&tid=trace-1")


def test_the_conversations_keep_the_order_the_occurrence_stored(
    use_reader, use_trajectories
) -> None:
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-2", "case-1"])],
            occ_total=1,
        )
    )
    use_trajectories(
        _FakeTrajectoryReader(
            {
                ("run-9", "case-1"): _trajectory("case-1"),
                ("run-9", "case-2"): _trajectory("case-2"),
            }
        )
    )

    out = _call_get(StateContext(), insight_id="ins-1")

    assert [
        t["trajectory_id"]
        for t in out["occurrences"][0]["investigation_trajectories"]
    ] == [
        "case-2",
        "case-1",
    ]


def test_an_id_the_store_never_saw_is_left_out(
    use_reader, use_trajectories
) -> None:
    """The trajectory store is younger than the insight tables, so an older
    sweep's occurrence names conversations that were never recorded."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1", "case-old"])],
            occ_total=1,
        )
    )
    use_trajectories(
        _FakeTrajectoryReader({("run-9", "case-1"): _trajectory("case-1")})
    )

    out = _call_get(StateContext(), insight_id="ins-1")

    assert [
        t["trajectory_id"]
        for t in out["occurrences"][0]["investigation_trajectories"]
    ] == ["case-1"]


def test_the_page_is_resolved_in_one_read(use_reader, use_trajectories) -> None:
    """Not one query per occurrence: a page is thirty of them."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[
                _occurrence(
                    investigation_id="run-9", trajectory_ids=["case-1"]
                ),
                _occurrence(
                    investigation_id="run-8", trajectory_ids=["case-2"]
                ),
            ],
            occ_total=2,
        )
    )
    reader = use_trajectories(_FakeTrajectoryReader())

    _call_get(StateContext(), insight_id="ins-1")

    assert len(reader.calls) == 1
    assert reader.calls[0] == [("run-9", "case-1"), ("run-8", "case-2")]


def test_the_links_can_be_had_without_the_conversations(
    use_reader, use_trajectories
) -> None:
    """What the dashboard asks for: a way out to each conversation, and not the
    conversation itself. The two are different costs -- a rubric's trace is a
    heavy payload already on the row, this is one extra query for a few ids --
    so a reader has to be able to ask for one without the other."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1"])],
            occ_total=1,
        )
    )
    use_trajectories(
        _FakeTrajectoryReader({("run-9", "case-1"): _trajectory("case-1")})
    )

    out = _call_get(
        StateContext(),
        insight_id="ins-1",
        include_traces=False,
        include_trajectories=True,
    )

    occurrence = out["occurrences"][0]
    assert occurrence["investigation_trajectories"][0]["console_url"].endswith(
        "&tid=trace-1"
    )
    assert all(example["turns"] == [] for example in occurrence["examples"])


def test_the_conversations_can_be_had_without_the_links(
    use_reader, use_trajectories
) -> None:
    """The other way round, so the flag is a real axis rather than a rename of
    the first: the extra query is skipped and the rubric evidence is not."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1"])],
            occ_total=1,
        )
    )
    reader = use_trajectories(_FakeTrajectoryReader())

    out = _call_get(
        StateContext(),
        insight_id="ins-1",
        include_traces=True,
        include_trajectories=False,
    )

    assert reader.calls == []
    assert out["occurrences"][0]["investigation_trajectories"] == []


def test_unset_the_links_follow_the_conversations(
    use_reader, use_trajectories
) -> None:
    """The default a harness wants -- the conversations and their provenance
    together, or neither -- so no existing caller changes behaviour."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1"])],
            occ_total=1,
        )
    )
    use_trajectories(
        _FakeTrajectoryReader({("run-9", "case-1"): _trajectory("case-1")})
    )

    out = _call_get(StateContext(), insight_id="ins-1", include_traces=True)

    assert out["occurrences"][0]["investigation_trajectories"] != []


def test_stripping_traces_also_skips_the_extra_read(
    use_reader, use_trajectories
) -> None:
    """`include_traces=False` is the cheap scan; a second query would undo that.

    Still true when nothing asks otherwise: `include_trajectories` is what a
    caller that wants the links without the conversations sets, and unset
    leaves this exactly as it was."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1"])],
            occ_total=1,
        )
    )
    reader = use_trajectories(_FakeTrajectoryReader())

    out = _call_get(StateContext(), insight_id="ins-1", include_traces=False)

    assert reader.calls == []
    assert out["occurrences"][0]["investigation_trajectories"] == []


def test_an_occurrence_with_no_ids_asks_for_nothing(
    use_reader, use_trajectories
) -> None:
    """Every occurrence written before the ids column."""
    use_reader(
        _FakeReader(
            insight=_summary(), occurrences=[_occurrence()], occ_total=1
        )
    )
    reader = use_trajectories(_FakeTrajectoryReader())

    out = _call_get(StateContext(), insight_id="ins-1")

    assert reader.calls == []
    assert out["occurrences"][0]["investigation_trajectories"] == []


def test_a_failed_resolution_does_not_cost_the_caller_its_evidence(
    use_reader, use_trajectories
) -> None:
    """A dataset whose deploy has not caught up has no trajectories table, and
    the rubrics are still what a harness came for."""

    class _Boom(_FakeTrajectoryReader):
        def get_investigation_trajectories(self, keys):
            raise RuntimeError("table not found")

    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(trajectory_ids=["case-1"])],
            occ_total=1,
        )
    )
    use_trajectories(_Boom())

    out = _call_get(StateContext(), insight_id="ins-1")

    assert "error" not in out
    assert out["occurrences"][0]["investigation_trajectories"] == []
    assert out["occurrences"][0]["examples"][0]["turns"] == [{"role": "user"}]


# --- root causes --------------------------------------------------------------


def _root_cause(
    occurrence_id: str = "occ-run-9", **overrides: Any
) -> RootCause:
    record = {
        "root_cause_id": f"rc-{occurrence_id}",
        "insight_id": "ins-1",
        "occurrence_id": occurrence_id,
        "agent_revision": "agent-00042-abc",
        "summary": "The instruction states the step as a preference.",
        "edits": [
            ProposedEdit(
                path="app/agent.py",
                start_line=42,
                end_line=44,
                before="old\n",
                after="new\n",
                rationale="States it as a constraint.",
            )
        ],
        "created_at": _NOW,
    }
    record.update(overrides)
    return RootCause(**record)


def test_the_root_cause_filter_reaches_the_reader(use_reader) -> None:
    reader = use_reader(_FakeReader())

    _call_list(StateContext({}), has_root_cause="true")

    assert reader.list_calls[0]["has_root_cause"] is True


def test_the_negative_root_cause_filter_reaches_the_reader(use_reader) -> None:
    """Verifies passing 'false' for has_root_cause filters for undiagnosed insights."""
    reader = use_reader(_FakeReader())

    _call_list(StateContext({}), has_root_cause="false")

    assert reader.list_calls[0]["has_root_cause"] is False


def test_an_unset_root_cause_filter_is_no_filter(use_reader) -> None:
    reader = use_reader(_FakeReader())

    _call_list(StateContext({}))

    assert reader.list_calls[0]["has_root_cause"] is None


def test_an_unparseable_root_cause_filter_is_reported(use_reader) -> None:
    reader = use_reader(_FakeReader())

    result = _call_list(StateContext({}), has_root_cause="maybe")

    assert "invalid has_root_cause" in result["error"]
    assert reader.list_calls == []


def test_a_filter_against_a_missing_table_reports_the_error(use_reader) -> None:
    """Verifies NotFound from reader is propagated in the result error field."""

    class _NoTable(_FakeReader):
        def list_insights(self, **kwargs):
            raise NotFound("insight_root_causes does not exist")

    use_reader(_NoTable())

    result = _call_list(StateContext({}), has_root_cause="true")

    assert "insight_root_causes" in result["error"]


def test_get_insight_carries_the_root_causes_of_the_insight(use_reader) -> None:
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence()],
            occ_total=1,
            root_causes=[_root_cause()],
        )
    )

    result = _call_get(StateContext({}), insight_id="ins-1")

    assert [r["root_cause_id"] for r in result["root_causes"]] == [
        "rc-occ-run-9"
    ]


def test_a_root_cause_is_injected_into_the_sighting_it_names(
    use_reader,
) -> None:
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[
                _occurrence(investigation_id="run-9"),
                _occurrence(investigation_id="run-8"),
            ],
            occ_total=2,
            root_causes=[_root_cause(occurrence_id="occ-run-9")],
        )
    )

    result = _call_get(StateContext({}), insight_id="ins-1")

    diagnosed, undiagnosed = result["occurrences"]
    assert [r["root_cause_id"] for r in diagnosed["root_causes"]] == [
        "rc-occ-run-9"
    ]
    assert undiagnosed["root_causes"] == []


def test_a_record_whose_sighting_is_gone_still_surfaces(use_reader) -> None:
    """Verifies root causes whose occurrence IDs are missing from the page appear in the top-level list."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence(investigation_id="run-9")],
            occ_total=1,
            root_causes=[_root_cause(occurrence_id="occ-retired")],
        )
    )

    result = _call_get(StateContext({}), insight_id="ins-1")

    assert result["occurrences"][0]["root_causes"] == []
    assert [r["occurrence_id"] for r in result["root_causes"]] == [
        "occ-retired"
    ]


def test_dropping_the_edits_keeps_the_summary_and_the_count(use_reader) -> None:
    """Verifies include_edits=False strips before/after code blocks while preserving metadata."""
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence()],
            occ_total=1,
            root_causes=[_root_cause()],
        )
    )

    result = _call_get(
        StateContext({}), insight_id="ins-1", include_edits=False
    )

    record = result["root_causes"][0]
    assert record["summary"]
    assert record["edit_count"] == 1
    edit = record["edits"][0]
    assert "before" not in edit
    assert "after" not in edit
    # Edit path and line ranges are retained when code bodies are omitted.
    assert edit["path"] == "app/agent.py"
    assert (edit["start_line"], edit["end_line"]) == (42, 44)


def test_the_edits_are_carried_whole_by_default(use_reader) -> None:
    use_reader(
        _FakeReader(
            insight=_summary(),
            occurrences=[_occurrence()],
            occ_total=1,
            root_causes=[_root_cause()],
        )
    )

    result = _call_get(StateContext({}), insight_id="ins-1")

    edit = result["root_causes"][0]["edits"][0]
    assert edit["before"] == "old\n"
    assert edit["after"] == "new\n"


def test_a_failed_root_cause_read_does_not_cost_the_evidence(
    use_reader,
) -> None:
    """Verifies root cause read failures do not prevent returning occurrence rubrics."""

    class _Broken(_FakeReader):
        def list_root_causes(self, insight_id, *, history=False):
            raise RuntimeError("bigquery is unhappy")

    use_reader(
        _Broken(insight=_summary(), occurrences=[_occurrence()], occ_total=1)
    )

    result = _call_get(StateContext({}), insight_id="ins-1")

    assert result["root_causes"] == []
    assert result["occurrences"][0]["examples"]


def test_get_insight_builds_one_reader(monkeypatch: pytest.MonkeyPatch) -> None:
    """Verifies get_insight reuses a single reader instance across queries."""
    built: list[_FakeReader] = []
    reader = _FakeReader(
        insight=_summary(), occurrences=[_occurrence()], occ_total=1
    )

    def _factory(state):
        built.append(reader)
        return reader

    monkeypatch.setattr(insight_tools, "reader_factory", _factory)

    _call_get(StateContext({}), insight_id="ins-1", include_trajectories=False)

    assert len(built) == 1


# --- the two operator judgements ----------------------------------------------


class _FakeStore:
    """Records what the two write tools ask for, and answers what it is told to."""

    def __init__(self, *, dismissed: bool = True, merged: bool = True) -> None:
        self._dismissed = dismissed
        self._merged = merged
        self.calls: list[tuple[str, ...]] = []

    def dismiss_insight(self, insight_id: str) -> bool:
        self.calls.append(("dismiss", insight_id))
        return self._dismissed

    def merge_insight(self, *, insight_id: str, target_insight_id: str) -> bool:
        self.calls.append(("merge", insight_id, target_insight_id))
        return self._merged


@pytest.fixture
def use_store(monkeypatch: pytest.MonkeyPatch):
    """Return a setter that installs a fake store behind the tool factory."""

    def _install(store: _FakeStore) -> _FakeStore:
        monkeypatch.setattr(insight_tools, "store_factory", lambda state: store)
        return store

    return _install


def _call_dismiss(*args: Any, **kwargs: Any) -> dict[str, Any]:
    return asyncio.run(insight_tools.dismiss_insight(*args, **kwargs))


def _call_merge(*args: Any, **kwargs: Any) -> dict[str, Any]:
    return asyncio.run(insight_tools.merge_insight(*args, **kwargs))


def test_dismiss_reaches_the_store_and_reports_the_one_key_the_client_reads(
    use_store,
) -> None:
    store = use_store(_FakeStore())

    out = _call_dismiss(StateContext(), insight_id="ins-1")

    assert out == {"dismissed": True}
    assert store.calls == [("dismiss", "ins-1")]


def test_dismissing_an_unknown_insight_is_an_error_not_a_silent_success(
    use_store,
) -> None:
    use_store(_FakeStore(dismissed=False))

    out = _call_dismiss(StateContext(), insight_id="nope")

    assert "nope" in out["error"]


def test_dismiss_without_an_insight_id_never_reaches_the_store(
    use_store,
) -> None:
    store = use_store(_FakeStore())

    assert "insight_id" in _call_dismiss(StateContext())["error"]
    assert store.calls == []


def test_merge_reaches_the_store_with_both_ids(use_store) -> None:
    store = use_store(_FakeStore())

    out = _call_merge(
        StateContext(), insight_id="ins-1", target_insight_id="ins-2"
    )

    assert out == {"merged": True}
    assert store.calls == [("merge", "ins-1", "ins-2")]


def test_merging_an_insight_into_itself_is_refused_before_the_write(
    use_store,
) -> None:
    """The dashboard excludes the target from the ids it fans out, but these
    arrive over HTTP. Left to the UPDATE it would point a row at itself, which
    hides it from the list with nothing to say where it went."""
    store = use_store(_FakeStore())

    out = _call_merge(
        StateContext(), insight_id="ins-1", target_insight_id="ins-1"
    )

    assert "cannot be a duplicate of itself" in out["error"]
    assert store.calls == []


def test_a_refused_merge_names_both_insights(use_store) -> None:
    use_store(_FakeStore(merged=False))

    out = _call_merge(
        StateContext(), insight_id="ins-1", target_insight_id="ins-2"
    )

    assert "ins-1" in out["error"]
    assert "ins-2" in out["error"]


def test_merge_without_a_target_never_reaches_the_store(use_store) -> None:
    store = use_store(_FakeStore())

    assert (
        "target_insight_id"
        in _call_merge(StateContext(), insight_id="ins-1")["error"]
    )
    assert store.calls == []


def test_a_write_that_raises_comes_back_as_an_error_payload(use_store) -> None:
    """Same shape as the reads: the dashboard renders `error`, and an exception
    crossing the route boundary would be a 500 it has nothing to say about."""

    class _Boom(_FakeStore):
        def dismiss_insight(self, insight_id: str) -> bool:
            raise RuntimeError("table not found")

    use_store(_Boom())

    out = _call_dismiss(StateContext(), insight_id="ins-1")

    assert "table not found" in out["error"]


def test_list_insights_forwards_a_query_to_the_list_and_its_header(
    use_reader,
) -> None:
    """Both reads: the header's conversation count describes the same set the
    search returned."""
    reader = use_reader(_FakeReader(summaries=[], total=0))

    out = _call_list(StateContext(), query="  employee id ")

    assert "error" not in out
    assert reader.list_calls[0]["query"] == "employee id"
    assert reader.conversation_calls[0]["query"] == "employee id"


def test_list_insights_sends_no_query_when_none_is_given(use_reader) -> None:
    reader = use_reader(_FakeReader(summaries=[], total=0))

    _call_list(StateContext())

    assert reader.list_calls[0]["query"] is None


class _UnseenReader:
    """Reader that counts what it is asked, and records the pairs."""

    def __init__(self, counts: dict[str, int] | None = None) -> None:
        self.counts = counts or {}
        self.asked: list[list[tuple[str, str]]] = []

    def count_unseen_insights(
        self, pairs: list[tuple[str, str]]
    ) -> dict[str, int]:
        self.asked.append(list(pairs))
        return self.counts


def _call_count_unseen(*args: Any, **kwargs: Any) -> dict[str, Any]:
    return asyncio.run(insight_tools.count_unseen_insights(*args, **kwargs))


def test_count_unseen_asks_the_reader_for_the_pairs_that_hold_two_ids(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    reader = _UnseenReader({"later": 2})
    monkeypatch.setattr(insight_tools, "reader_factory", lambda state: reader)

    out = _call_count_unseen(
        StateContext(),
        pairs=[["later", "earlier"], ["alone"], ["", "x"], "text", [1, 2]],
    )

    assert out == {"unseen_insights": {"later": 2}}
    assert reader.asked == [[("later", "earlier")]]


def test_count_unseen_without_a_pair_never_reaches_the_reader(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    reader = _UnseenReader()
    monkeypatch.setattr(insight_tools, "reader_factory", lambda state: reader)

    assert _call_count_unseen(StateContext()) == {"unseen_insights": {}}
    assert reader.asked == []


def test_count_unseen_refuses_more_pairs_than_a_table_page_holds(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    reader = _UnseenReader()
    monkeypatch.setattr(insight_tools, "reader_factory", lambda state: reader)
    pairs = [
        [f"later-{index}", f"earlier-{index}"]
        for index in range(insight_tools.MAX_UNSEEN_PAIRS + 1)
    ]

    assert (
        "too many pairs"
        in _call_count_unseen(StateContext(), pairs=pairs)["error"]
    )
    assert reader.asked == []


def test_count_unseen_reports_a_failed_read(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _Broken:
        def count_unseen_insights(self, pairs: Any) -> dict[str, int]:
            raise RuntimeError("warehouse down")

    monkeypatch.setattr(
        insight_tools, "reader_factory", lambda state: _Broken()
    )

    out = _call_count_unseen(StateContext(), pairs=[["later", "earlier"]])

    assert "warehouse down" in out["error"]
