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

"""One suite, all implementations: what `InvestigationStore` promises.

Every test here runs against `BigQueryInvestigationStore` (via
`FakeInvestigationStore`), `InMemoryInvestigationStore`, and
`SqlInvestigationStore`, asserting the same answer from all three. Each backend
keeps an investigation differently -- append-only snapshots in BigQuery, an
in-memory record locally, and an in-place row with JSONB progress/warnings in
Cloud SQL -- and this suite holds them to one behavior.

The BigQuery side is `FakeInvestigationStore`, which replaces the client and
nothing else, so the row shapes, the JSON encoding and the model validators are
all production code.

`test_investigation_store` covers the SQL itself, and `test_investigation_run`
the registry functions layered over this.
"""

from __future__ import annotations

import datetime as dt
import threading
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.config import ObservedAgentConfig
from ambient_quality_agent.standalone.investigations import (
    InMemoryInvestigationStore,
)
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.tools.investigations.models import (
    STAGE_EVENT_SOURCE,
    Investigation,
    InvestigationCounters,
    InvestigationStatus,
)
from ambient_quality_agent.tools.observed_agent_config.store import AgentRecord
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.investigation_store import (
    SqlInvestigationStore,
)
from ambient_quality_agent.tools.sql.schema import investigations
from sqlalchemy import update

from tests._sql_helpers import open_postgres_engine

from .conftest import FakeInvestigationStore

if TYPE_CHECKING:
    from collections.abc import Iterator

_AGENT = "watched-agent"


@pytest.fixture(
    params=[
        "bigquery",
        "local",
        pytest.param("sql", marks=pytest.mark.postgres),
    ]
)
def store(request: pytest.FixtureRequest) -> Iterator[Any]:
    """All implementations of the contract, one test body.

    Carries a ``backdate`` handle the lease tests need. Every write restamps
    ``updated_at`` and nothing in the contract sets it, so an investigation old enough to
    be stale cannot be made through the contract at all -- and how you reach
    past it is the one thing the backends do differently. What is being tested
    either side of that handle is still one behavior.
    """
    if request.param == "bigquery":
        fake = FakeInvestigationStore()

        def backdate(investigation_id: str, *, minutes: int) -> None:
            for row in fake.rows:
                if row["run_id"] == investigation_id:
                    row["updated_at"] = _aged(minutes)

        fake.backdate = backdate  # type: ignore[attr-defined]
        yield fake
        return

    if request.param == "local":
        backing = InMemoryStore()
        in_memory = InMemoryInvestigationStore(backing)

        def backdate_saved_run(investigation_id: str, *, minutes: int) -> None:
            record = backing.investigations[investigation_id]
            backing.save_investigation(
                record.model_copy(update={"updated_at": _aged(minutes)})
            )

        in_memory.backdate = backdate_saved_run  # type: ignore[attr-defined]
        yield in_memory
        return

    with open_postgres_engine() as eng:
        agent_store = SqlAgentConfigStore(eng)
        for key in (_AGENT, "somebody-else"):
            agent_store.save_agent_record(
                AgentRecord(
                    config=ObservedAgentConfig(
                        observed_agent_name=key,
                        observed_project_id="proj-1",
                        agent_key=key,
                    )
                )
            )
        sql_store = SqlInvestigationStore(eng)

        def backdate_sql_run(investigation_id: str, *, minutes: int) -> None:
            aged_at = dt.datetime.now(tz=dt.UTC) - dt.timedelta(minutes=minutes)
            with eng.begin() as conn:
                conn.execute(
                    update(investigations)
                    .where(
                        investigations.c.investigation_id == investigation_id
                    )
                    .values(updated_at=aged_at)
                )

        sql_store.backdate = backdate_sql_run  # type: ignore[attr-defined]
        yield sql_store


def _aged(minutes: int) -> str:
    """Generates an ISO timestamp offset by the specified minutes into the past.

    Args:
        minutes: Offset duration in minutes.

    Returns:
        ISO timestamp string.
    """
    return (
        dt.datetime.now(tz=dt.UTC) - dt.timedelta(minutes=minutes)
    ).isoformat()


def _run(investigation_id: str, **fields: Any) -> Investigation:
    """Builds an Investigation for testing with default fields.

    Args:
        investigation_id: Identifier for the investigation.
        **fields: Field overrides for the record.

    Returns:
        Configured Investigation instance.
    """
    defaults: dict[str, Any] = {
        "observed_agent_key": _AGENT,
        "status": InvestigationStatus.DONE,
        "trigger_type": "scheduled",
        "window_end": "2026-01-01T00:00:00+00:00",
    }
    return Investigation(
        investigation_id=investigation_id, **{**defaults, **fields}
    )


def _counters(**fields: int) -> InvestigationCounters:
    return InvestigationCounters(**fields)


# --- writing an investigation --------------------------------------------------------- #


def test_a_stored_run_reads_back(store: Any) -> None:
    store.append(_run("r1", summary={"note": "hello"}))

    record = store.get("r1")

    assert record is not None
    assert record.investigation_id == "r1"
    assert record.summary == {"note": "hello"}


def test_an_unknown_run_is_none(store: Any) -> None:
    assert store.get("nothing-wrote-this") is None


def test_storing_a_run_twice_leaves_one_run_in_its_newer_state(
    store: Any,
) -> None:
    """The contract's one genuinely load-bearing write rule.

    BigQuery gets a second snapshot and picks it on read; the local store
    replaces the record. Either way the registry holds one investigation, in the state it
    was last given -- a caller must never see the superseded one, and must never
    see two.
    """
    store.append(_run("r1", status=InvestigationStatus.PENDING))
    store.append(_run("r1", status=InvestigationStatus.DONE, error="fell over"))

    assert store.get("r1").status == InvestigationStatus.DONE
    assert store.get("r1").error == "fell over"
    assert [r.investigation_id for r in store.list_recent()] == ["r1"]


def test_appending_restamps_updated_at(store: Any) -> None:
    stored = store.append(_run("r1", updated_at="2020-01-01T00:00:00+00:00"))

    assert stored.updated_at != "2020-01-01T00:00:00+00:00"
    assert store.get("r1").updated_at == stored.updated_at


# --- events ---------------------------------------------------------------- #


def test_events_come_back_in_the_order_they_were_emitted(store: Any) -> None:
    store.append(_run("r1"))
    store.append_event("r1", "first", source="init")
    store.append_event("r1", "second", source="review")

    events = store.get("r1").events

    assert [e.text for e in events] == ["first", "second"]
    assert [e.source for e in events] == ["init", "review"]


def test_a_read_can_decline_the_events(store: Any) -> None:
    store.append(_run("r1"))
    store.append_event("r1", "noise")

    assert store.get("r1", include_events=False).events == []


def test_get_with_events_returns_plain_text_stage_event(store: Any) -> None:
    store.append(_run("r1", status=InvestigationStatus.RUNNING))
    store.append_event("r1", "Session review: 2/7", source=STAGE_EVENT_SOURCE)

    stage_events = [
        e
        for e in store.get("r1", include_events=True).events
        if e.source == STAGE_EVENT_SOURCE
    ]
    assert [e.text for e in stage_events] == ["Session review: 2/7"]


def test_updating_a_run_does_not_drop_the_events_it_already_emitted(
    store: Any,
) -> None:
    """The reason events are not a field on the record.

    A sweep emits events while it runs and the record is rewritten at the end of
    it, so a write that carried the events would erase everything the nodes said.
    """
    store.append(_run("r1", status=InvestigationStatus.RUNNING))
    store.append_event("r1", "the sweep said something")
    store.append(_run("r1", status=InvestigationStatus.DONE))

    assert [e.text for e in store.get("r1").events] == [
        "the sweep said something"
    ]


def test_a_records_own_events_are_not_written_back(store: Any) -> None:
    """Only `append_event` creates an event.

    Asserted through `include_events=False`, the read that returns the record as
    stored rather than overlaying the events on it -- and the read `update_investigation`
    makes before rewriting an investigation. A write that kept the events it was handed
    would put them back into the record on every update.
    """
    store.append(_run("r1"))
    store.append_event("r1", "once")

    store.append(store.get("r1"))

    assert store.get("r1", include_events=False).events == []
    assert [e.text for e in store.get("r1").events] == ["once"]


def test_the_newest_stage_event_of_each_named_investigation(
    store: Any,
) -> None:
    """What the list shows of an investigation still going: the last line its
    sweep wrote about how far it got, and nothing for one that wrote none."""
    for investigation_id in ("r1", "r2", "r3"):
        store.append(_run(investigation_id, status=InvestigationStatus.RUNNING))
    store.append_event("r1", "started", source="init")
    store.append_event("r1", "Session review: 0/7", source=STAGE_EVENT_SOURCE)
    store.append_event("r1", "Session review: 2/7", source=STAGE_EVENT_SOURCE)
    store.append_event("r1", "review finished", source="review")
    store.append_event(
        "r2", "Clustering: 3 findings", source=STAGE_EVENT_SOURCE
    )
    store.append_event("r3", "started", source="init")

    events = store.list_latest_stage_events(["r1", "r3"])

    assert [(e.investigation_id, e.text) for e in events] == [
        ("r1", "Session review: 2/7")
    ]
    assert store.list_latest_stage_events([]) == []


# --- listing --------------------------------------------------------------- #


def test_the_list_is_oldest_first(store: Any) -> None:
    store.append(_run("old", created_at="2026-01-01T00:00:00+00:00"))
    store.append(_run("new", created_at="2026-01-03T00:00:00+00:00"))
    store.append(_run("mid", created_at="2026-01-02T00:00:00+00:00"))

    assert [r.investigation_id for r in store.list_recent()] == [
        "old",
        "mid",
        "new",
    ]


def test_the_cap_keeps_the_most_recent_and_still_reads_oldest_first(
    store: Any,
) -> None:
    """Capped from the newest end, presented from the oldest. A cap taken off
    the front would hand a reader the deployment's first three runs forever."""
    for day in range(1, 6):
        store.append(
            _run(f"r{day}", created_at=f"2026-01-0{day}T00:00:00+00:00")
        )

    assert [r.investigation_id for r in store.list_recent(limit=3)] == [
        "r3",
        "r4",
        "r5",
    ]


def test_the_list_filters_on_the_run_current_status(store: Any) -> None:
    store.append(_run("done"))
    store.append(_run("failed", status=InvestigationStatus.FAILED))

    listed = store.list_recent(status=InvestigationStatus.FAILED)

    assert [r.investigation_id for r in listed] == ["failed"]


def test_a_run_that_moved_on_is_not_matched_on_its_old_status(
    store: Any,
) -> None:
    """The status filter applies to what the investigation *is*, not to anything it was."""
    store.append(_run("r1", status=InvestigationStatus.RUNNING))
    store.append(_run("r1", status=InvestigationStatus.DONE))

    assert store.list_recent(status=InvestigationStatus.RUNNING) == []
    assert [
        r.investigation_id
        for r in store.list_recent(status=InvestigationStatus.DONE)
    ] == ["r1"]


def test_the_window_filters_on_what_a_sweep_covered_not_when_it_ran(
    store: Any,
) -> None:
    """Product behaviour, and the one filter rule worth stating twice: a sweep
    of Monday's traffic that executed on Tuesday counts against Monday."""
    store.append(
        _run(
            "monday",
            window_end="2026-03-02T23:00:00+00:00",
            created_at="2026-03-03T09:00:00+00:00",
        )
    )
    store.append(
        _run(
            "tuesday",
            window_end="2026-03-03T23:00:00+00:00",
            created_at="2026-03-04T09:00:00+00:00",
        )
    )

    listed = store.list_recent(
        window_start="2026-03-02T00:00:00+00:00",
        window_end="2026-03-03T00:00:00+00:00",
    )

    assert [r.investigation_id for r in listed] == ["monday"]


def test_a_run_with_no_window_falls_outside_every_period(store: Any) -> None:
    store.append(_run("windowless", window_end=None))

    assert store.list_recent(window_start="2026-01-01T00:00:00+00:00") == []
    assert [r.investigation_id for r in store.list_recent()] == ["windowless"]


# --- one page of the list -------------------------------------------------- #


def _append_week(store: Any) -> None:
    """Stores seven investigations, ``r1`` the oldest and ``r7`` the newest.

    Args:
        store: The store under test.
    """
    for day in range(1, 8):
        store.append(
            _run(f"r{day}", created_at=f"2026-01-0{day}T00:00:00+00:00")
        )


def _list_ids(page: list[Investigation]) -> list[str]:
    return [record.investigation_id for record in page]


def test_pages_walk_from_newest_to_oldest_without_repeating_a_row(
    store: Any,
) -> None:
    _append_week(store)

    pages = [
        _list_ids(store.list_recent_page(limit=3, offset=offset)[0])
        for offset in (0, 3, 6)
    ]

    assert pages == [["r5", "r6", "r7"], ["r2", "r3", "r4"], ["r1"]]


def test_a_page_is_oldest_first_inside(store: Any) -> None:
    """The first page is the list `list_recent` returns, in its order, so a
    caller that never pages reads what it read before."""
    _append_week(store)

    page, _ = store.list_recent_page(limit=3)

    assert _list_ids(page) == _list_ids(store.list_recent(limit=3))
    assert _list_ids(store.list_recent_page()[0]) == _list_ids(
        store.list_recent()
    )


def test_the_total_counts_every_match_not_the_page(store: Any) -> None:
    _append_week(store)

    page, total = store.list_recent_page(limit=3, offset=3)

    assert len(page) == 3
    assert total == 7


def test_the_status_filter_applies_before_the_page(store: Any) -> None:
    """Filtered after the page, a page of the newest investigations could hold
    none of the failed ones the store has."""
    _append_week(store)
    for investigation_id in ("r1", "r2", "r6"):
        store.append(
            _run(
                investigation_id,
                status=InvestigationStatus.FAILED,
                created_at=f"2026-01-0{investigation_id[1]}T00:00:00+00:00",
            )
        )

    first, total = store.list_recent_page(
        statuses=[InvestigationStatus.FAILED], limit=2
    )
    second, _ = store.list_recent_page(
        statuses=[InvestigationStatus.FAILED], limit=2, offset=2
    )

    assert total == 3
    assert _list_ids(first) == ["r2", "r6"]
    assert _list_ids(second) == ["r1"]


def test_several_statuses_keep_the_investigations_in_any_of_them(
    store: Any,
) -> None:
    """Everything still in flight is three statuses and one read."""
    for n, status in enumerate(InvestigationStatus, start=1):
        store.append(
            _run(
                status.value,
                status=status,
                created_at=f"2026-01-0{n}T00:00:00+00:00",
            )
        )

    page, total = store.list_recent_page(
        statuses=[
            InvestigationStatus.RUNNING,
            InvestigationStatus.SCHEDULED,
            InvestigationStatus.PENDING,
        ]
    )

    assert _list_ids(page) == ["scheduled", "pending", "running"]
    assert total == 3
    assert store.list_recent_page(statuses=[])[1] == len(InvestigationStatus)


def test_the_window_and_the_status_combine(store: Any) -> None:
    for investigation_id, status, day in (
        ("in-failed", InvestigationStatus.FAILED, 2),
        ("in-done", InvestigationStatus.DONE, 2),
        ("out-failed", InvestigationStatus.FAILED, 9),
    ):
        store.append(
            _run(
                investigation_id,
                status=status,
                window_end=f"2026-03-0{day}T12:00:00+00:00",
            )
        )

    page, total = store.list_recent_page(
        statuses=[InvestigationStatus.FAILED],
        window_start="2026-03-01T00:00:00+00:00",
        window_end="2026-03-05T00:00:00+00:00",
    )

    assert _list_ids(page) == ["in-failed"]
    assert total == 1


def test_a_page_past_the_end_is_empty_and_keeps_the_total(store: Any) -> None:
    """A reader that pages past the end still learns how many there are."""
    _append_week(store)

    assert store.list_recent_page(limit=3, offset=7) == ([], 7)
    assert store.list_recent_page(limit=3, offset=40) == ([], 7)


@pytest.mark.parametrize("offset", [0, 3, 7, 40])
def test_a_page_of_no_rows_still_counts_every_match(
    store: Any, offset: int
) -> None:
    """A caller that asks for the count alone gets it, from every store."""
    _append_week(store)

    assert store.list_recent_page(limit=0, offset=offset) == ([], 7)
    assert store.list_recent_page(
        statuses=[InvestigationStatus.FAILED], limit=0, offset=offset
    ) == ([], 0)


def test_a_negative_limit_is_a_page_of_no_rows(store: Any) -> None:
    _append_week(store)

    assert store.list_recent_page(limit=-2) == ([], 7)
    assert store.list_recent_page(limit=-2, offset=5) == ([], 7)


def test_the_largest_offset_is_an_empty_page_with_the_total(store: Any) -> None:
    _append_week(store)

    assert store.list_recent_page(limit=3, offset=2**63 - 1) == ([], 7)


def test_the_last_row_is_a_page_of_its_own(store: Any) -> None:
    _append_week(store)

    page, total = store.list_recent_page(limit=3, offset=6)

    assert (_list_ids(page), total) == (["r1"], 7)


def test_a_page_of_an_empty_store_is_empty(store: Any) -> None:
    assert store.list_recent_page() == ([], 0)


def test_equal_creation_times_keep_one_order_across_pages(store: Any) -> None:
    """Without a second key, two pages could each hold the same one of two
    investigations created at one instant, and neither the other."""
    for investigation_id in ("b", "d", "a", "c"):
        store.append(
            _run(investigation_id, created_at="2026-01-01T00:00:00+00:00")
        )

    pages = [
        _list_ids(store.list_recent_page(limit=1, offset=offset)[0])
        for offset in range(4)
    ]

    assert pages == [["d"], ["c"], ["b"], ["a"]]
    assert _list_ids(store.list_recent_page(limit=4)[0]) == [
        "a",
        "b",
        "c",
        "d",
    ]


def test_a_page_omits_the_events(store: Any) -> None:
    store.append(_run("r1"))
    store.append_event("r1", "noise")

    (record,), _ = store.list_recent_page()

    assert record.events == []


# --- totals ---------------------------------------------------------------- #


def test_totals_sum_the_counters_and_report_the_span_actually_covered(
    store: Any,
) -> None:
    """A caller labelling its figures with the period it asked for rather than
    the one they cover claims a quiet fortnight where there was an empty one."""
    store.append(
        _run(
            "r1",
            window_end="2026-02-01T00:00:00+00:00",
            counters=_counters(insights_created=2, trajectories_scanned=10),
        )
    )
    store.append(
        _run(
            "r2",
            window_end="2026-02-05T00:00:00+00:00",
            counters=_counters(insights_created=3, trajectories_scanned=7),
        )
    )

    totals, covered = store.sum_counters()

    assert totals["investigations"] == 2
    assert totals["insights_created"] == 5
    assert totals["trajectories_scanned"] == 17
    assert covered == {
        "start": "2026-02-01T00:00:00+00:00",
        "end": "2026-02-05T00:00:00+00:00",
    }


def test_totals_carry_every_counter_even_at_zero(store: Any) -> None:
    """One shape off every registry, so a caller reads the same keys whatever
    produced them -- including a counter no stored run has ever carried."""
    store.append(_run("r1", counters=_counters(insights_created=1)))

    totals, _ = store.sum_counters()

    assert set(InvestigationCounters.model_fields) <= set(totals)
    assert totals["clusters_rejected"] == 0


def test_a_run_updated_several_times_is_counted_once(store: Any) -> None:
    store.append(_run("r1", counters=_counters(insights_created=4)))
    store.append(_run("r1", counters=_counters(insights_created=4)))

    totals, _ = store.sum_counters()

    assert totals["investigations"] == 1
    assert totals["insights_created"] == 4


# --- per day --------------------------------------------------------------- #


def test_days_are_bucketed_on_the_window_and_ordered_oldest_first(
    store: Any,
) -> None:
    store.append(
        _run(
            "a",
            window_end="2026-04-02T06:00:00+00:00",
            counters=_counters(insights_created=1),
        )
    )
    store.append(
        _run(
            "b",
            window_end="2026-04-02T18:00:00+00:00",
            counters=_counters(insights_created=2),
        )
    )
    store.append(
        _run(
            "c",
            window_end="2026-04-04T06:00:00+00:00",
            counters=_counters(insights_created=5),
        )
    )

    days = store.sum_counters_by_day()

    assert [d["day"] for d in days] == ["2026-04-02", "2026-04-04"]
    assert days[0]["investigations"] == 2
    assert days[0]["insights_created"] == 3
    assert days[1]["insights_created"] == 5


def test_a_day_is_the_utc_day_of_the_window_in_both_stores(store: Any) -> None:
    """A window that closed late in the evening of a positive offset belongs
    to the UTC day before the one its text starts with."""
    store.append(_run("r1", window_end="2026-04-03T01:30:00+05:00"))

    assert [d["day"] for d in store.sum_counters_by_day()] == ["2026-04-02"]


def test_a_day_nothing_ran_is_absent_rather_than_zero(store: Any) -> None:
    """A zero row cannot be told from a day the deployment was down, and only
    the caller knows which days its chart means to show."""
    store.append(_run("a", window_end="2026-04-02T06:00:00+00:00"))
    store.append(_run("c", window_end="2026-04-04T06:00:00+00:00"))

    assert [d["day"] for d in store.sum_counters_by_day()] == [
        "2026-04-02",
        "2026-04-04",
    ]


def test_a_run_that_measured_nothing_is_counted_as_unmeasured(
    store: Any,
) -> None:
    """ "Swept and found nothing" and "never swept" are different days, and
    adding the zeros in would erase the difference."""
    store.append(
        _run(
            "measured",
            window_end="2026-04-02T06:00:00+00:00",
            counters=_counters(trajectories_scanned=3),
        )
    )
    store.append(_run("empty", window_end="2026-04-02T07:00:00+00:00"))

    day = store.sum_counters_by_day()[0]

    assert day["investigations"] == 2
    assert day["unmeasured"] == 1


def test_a_run_with_no_window_is_filed_under_no_day(store: Any) -> None:
    store.append(
        _run(
            "windowless",
            window_end=None,
            counters=_counters(trajectories_scanned=9),
        )
    )

    assert store.sum_counters_by_day() == []


def test_a_day_counts_its_finished_and_its_failed_investigations(
    store: Any,
) -> None:
    """A chart of investigations per day draws two parts, and the rest of the
    day (skipped, cancelled, still going) is what the total leaves over."""
    for investigation_id, status in (
        ("finished", InvestigationStatus.DONE),
        ("fell-over", InvestigationStatus.FAILED),
        ("skipped", InvestigationStatus.SKIPPED),
        ("going", InvestigationStatus.RUNNING),
    ):
        store.append(
            _run(
                investigation_id,
                status=status,
                window_end="2026-04-02T06:00:00+00:00",
            )
        )

    day = store.sum_counters_by_day()[0]

    assert day["investigations"] == 4
    assert day["investigations_done"] == 1
    assert day["investigations_failed"] == 1


def test_a_failed_investigation_is_counted_on_the_day_its_window_ended(
    store: Any,
) -> None:
    """The day is the one the window covers, as for every other figure of the
    bucket, and the status is the one the investigation has now."""
    store.append(
        _run(
            "r1",
            status=InvestigationStatus.RUNNING,
            window_end="2026-04-02T23:00:00+00:00",
            created_at="2026-04-03T09:00:00+00:00",
        )
    )
    store.append(
        _run(
            "r1",
            status=InvestigationStatus.FAILED,
            window_end="2026-04-02T23:00:00+00:00",
            created_at="2026-04-03T09:00:00+00:00",
        )
    )
    store.append(_run("r2", window_end="2026-04-03T23:00:00+00:00"))

    days = store.sum_counters_by_day()

    assert [
        (d["day"], d["investigations_done"], d["investigations_failed"])
        for d in days
    ] == [("2026-04-02", 0, 1), ("2026-04-03", 1, 0)]


# --- by trigger class ------------------------------------------------------ #


def _append_one_of_each_trigger(store: Any) -> None:
    """Stores a scheduled, a manual and a custom investigation of one day.

    Args:
        store: The store under test.
    """
    for investigation_id, trigger_type, scanned in (
        ("scheduled", "scheduled", 100),
        ("manual", "manual", 20),
        ("custom", "custom", 3),
    ):
        store.append(
            _run(
                investigation_id,
                trigger_type=trigger_type,
                window_end="2026-04-02T06:00:00+00:00",
                counters=_counters(trajectories_scanned=scanned),
            )
        )


def test_the_ambient_filter_leaves_on_demand_investigations_out_of_the_totals(
    store: Any,
) -> None:
    """An on-demand investigation reads conversations an automatic one already
    read, so a total over both counts them twice."""
    _append_one_of_each_trigger(store)

    totals, _ = store.sum_counters(ambient=True)
    (day,) = store.sum_counters_by_day(ambient=True)

    assert totals["investigations"] == 1
    assert totals["trajectories_scanned"] == 100
    assert day["investigations"] == 1
    assert day["investigations_done"] == 1
    assert day["trajectories_scanned"] == 100


def test_the_on_demand_filter_keeps_only_manual_and_custom(store: Any) -> None:
    _append_one_of_each_trigger(store)

    totals, _ = store.sum_counters(ambient=False)
    (day,) = store.sum_counters_by_day(ambient=False)

    assert totals["investigations"] == 2
    assert totals["trajectories_scanned"] == 23
    assert day["investigations"] == 2
    assert day["trajectories_scanned"] == 23


def test_without_a_trigger_class_every_investigation_is_counted(
    store: Any,
) -> None:
    _append_one_of_each_trigger(store)

    totals, _ = store.sum_counters()
    (day,) = store.sum_counters_by_day()

    assert totals["investigations"] == 3
    assert day["trajectories_scanned"] == 123


def test_an_investigation_without_a_trigger_is_ambient(store: Any) -> None:
    """A record that names no trigger was not started by a person."""
    store.append(_run("r1", trigger_type=""))

    assert store.sum_counters(ambient=True)[0]["investigations"] == 1
    assert store.sum_counters(ambient=False)[0]["investigations"] == 0
    assert [
        d["investigations"] for d in store.sum_counters_by_day(ambient=True)
    ] == [1]
    assert store.sum_counters_by_day(ambient=False) == []


def test_a_day_with_only_on_demand_investigations_is_absent_under_the_ambient_filter(
    store: Any,
) -> None:
    """Absent rather than zero, as a day nothing ran is."""
    store.append(_run("auto", window_end="2026-04-02T06:00:00+00:00"))
    store.append(
        _run(
            "asked",
            trigger_type="manual",
            window_end="2026-04-03T06:00:00+00:00",
        )
    )

    assert [d["day"] for d in store.sum_counters_by_day(ambient=True)] == [
        "2026-04-02"
    ]
    assert [d["day"] for d in store.sum_counters_by_day(ambient=False)] == [
        "2026-04-03"
    ]


def test_the_unmeasured_count_follows_the_filter(store: Any) -> None:
    store.append(_run("auto", counters=_counters(trajectories_scanned=3)))
    store.append(_run("asked", trigger_type="manual"))

    assert store.sum_counters_by_day(ambient=True)[0]["unmeasured"] == 0
    assert store.sum_counters_by_day(ambient=False)[0]["unmeasured"] == 1


def test_list_deployment_timestamps_keeps_non_skipped_updates_in_window(
    store: Any,
) -> None:
    store.append(
        _run(
            "sched-run",
            trigger_type="scheduled",
            created_at="2026-04-01T10:00:00+00:00",
        )
    )
    store.append(
        _run(
            "deploy-1",
            trigger_type="task_fire",
            status=InvestigationStatus.SCHEDULED,
            created_at="2026-04-02T15:42:00+00:00",
            window_end=None,
        )
    )
    store.append(
        _run(
            "deploy-dup",
            trigger_type="task_fire",
            status=InvestigationStatus.SKIPPED,
            created_at="2026-04-02T15:45:00+00:00",
        )
    )
    store.append(
        _run(
            "deploy-2",
            trigger_type="update",
            status=InvestigationStatus.DONE,
            created_at="2026-04-05T17:12:00+00:00",
        )
    )

    assert store.list_deployment_timestamps() == [
        "2026-04-02T15:42:00+00:00",
        "2026-04-05T17:12:00+00:00",
    ]
    assert store.list_deployment_timestamps(
        window_start="2026-04-03T00:00:00+00:00",
        window_end="2026-04-06T00:00:00+00:00",
    ) == ["2026-04-05T17:12:00+00:00"]


def test_build_deployments_merges_updates_and_snapshots() -> None:
    from ambient_quality_agent.core.investigation.model import build_deployments

    merged = build_deployments(
        [
            "2026-03-01T10:00:00+00:00",
            "2026-04-04T17:12:00+00:00",
        ],
        [
            {"deployed_at": "2026-04-04T17:15:00+00:00", "revision": "14"},
            {"deployed_at": "2026-04-05T09:00:00+00:00", "revision": "15"},
        ],
    )
    assert merged == [
        {"deployed_at": "2026-03-01T10:00:00+00:00", "revision": None},
        {"deployed_at": "2026-04-04T17:12:00+00:00", "revision": "14"},
        {"deployed_at": "2026-04-05T09:00:00+00:00", "revision": "15"},
    ]


def test_the_covered_span_follows_the_filter(store: Any) -> None:
    """The span labels the figures, so it covers the investigations counted
    and no others."""
    store.append(_run("auto", window_end="2026-02-03T00:00:00+00:00"))
    store.append(
        _run(
            "asked",
            trigger_type="custom",
            window_end="2026-02-09T00:00:00+00:00",
        )
    )

    assert store.sum_counters(ambient=True)[1] == {
        "start": "2026-02-03T00:00:00+00:00",
        "end": "2026-02-03T00:00:00+00:00",
    }
    assert store.sum_counters(ambient=False)[1] == {
        "start": "2026-02-09T00:00:00+00:00",
        "end": "2026-02-09T00:00:00+00:00",
    }
    totals, covered = store.sum_counters(
        ambient=False, window_end="2026-02-05T00:00:00+00:00"
    )
    assert totals["investigations"] == 0
    assert covered == {"start": None, "end": None}


# --- the ambient watermark ------------------------------------------------- #


def test_the_watermark_is_the_newest_finished_ambient_window(
    store: Any,
) -> None:
    store.append(_run("older", window_end="2026-05-01T00:00:00+00:00"))
    store.append(_run("newer", window_end="2026-05-04T00:00:00+00:00"))

    assert (
        store.get_last_finished_window_end(_AGENT)
        == "2026-05-04T00:00:00+00:00"
    )


@pytest.mark.parametrize(
    ("label", "fields"),
    [
        ("unfinished", {"status": InvestigationStatus.RUNNING}),
        ("failed", {"status": InvestigationStatus.FAILED}),
        ("manual", {"trigger_type": "manual"}),
        ("a dry run", {"dry_run": True}),
        ("another agent", {"observed_agent_key": "somebody-else"}),
    ],
)
def test_the_watermark_ignores_runs_that_must_not_move_it(
    store: Any, label: str, fields: dict[str, Any]
) -> None:
    """Each of these would advance the next ambient window past telemetry no
    sweep has actually looked at."""
    store.append(_run("kept", window_end="2026-05-01T00:00:00+00:00"))
    store.append(
        _run("skipped", window_end="2026-05-09T00:00:00+00:00", **fields)
    )

    assert (
        store.get_last_finished_window_end(_AGENT)
        == "2026-05-01T00:00:00+00:00"
    ), label


def test_the_watermark_is_none_before_any_run_finishes(store: Any) -> None:
    assert store.get_last_finished_window_end(_AGENT) is None


# --- runs nothing came back for -------------------------------------------- #


def test_a_pending_run_past_its_lease_is_found(store: Any) -> None:
    """Nothing revisits an investigation once its submission returned, so a job that died
    before writing `running` leaves a row that never settles."""
    store.append(_run("abandoned", status=InvestigationStatus.PENDING))
    store.backdate("abandoned", minutes=120)

    assert store.list_stale_pending(lease_minutes=30) == ["abandoned"]


def test_a_pending_run_inside_its_lease_is_left_alone(store: Any) -> None:
    """A submitted job can sit queued a while before it writes anything."""
    store.append(_run("fresh", status=InvestigationStatus.PENDING))
    store.backdate("fresh", minutes=5)

    assert store.list_stale_pending(lease_minutes=30) == []


@pytest.mark.parametrize(
    "status",
    [
        InvestigationStatus.RUNNING,
        InvestigationStatus.DONE,
        InvestigationStatus.FAILED,
        InvestigationStatus.SKIPPED,
    ],
)
def test_only_pending_runs_are_stale(
    store: Any, status: InvestigationStatus
) -> None:
    """Anything past `pending` has reported something about itself. A long
    `running` sweep is slow, not lost, and failing it would end a live run."""
    store.append(_run("moved-on", status=status))
    store.backdate("moved-on", minutes=600)

    assert store.list_stale_pending(lease_minutes=30) == []


def test_a_run_that_left_pending_is_no_longer_stale(store: Any) -> None:
    """The age is read off the investigation's current state, not off anything it was."""
    store.append(_run("r1", status=InvestigationStatus.PENDING))
    store.append(_run("r1", status=InvestigationStatus.DONE))
    store.backdate("r1", minutes=600)

    assert store.list_stale_pending(lease_minutes=30) == []


def test_a_scheduled_run_past_its_grace_is_overdue(store: Any) -> None:
    """A deleted Cloud Task never fires, and nothing else moves the run on."""
    store.append(
        _run("lost", status=InvestigationStatus.SCHEDULED, due_at=_aged(120))
    )

    assert store.list_overdue_scheduled(grace_minutes=60) == ["lost"]


@pytest.mark.parametrize("minutes_ago", [-15, 30])
def test_a_scheduled_run_inside_its_grace_is_left_alone(
    store: Any, minutes_ago: int
) -> None:
    """Not yet due, or due a little while ago with a retry still to come."""
    store.append(
        _run(
            "waiting",
            status=InvestigationStatus.SCHEDULED,
            due_at=_aged(minutes_ago),
        )
    )

    assert store.list_overdue_scheduled(grace_minutes=60) == []


def test_a_scheduled_run_that_started_is_not_overdue(store: Any) -> None:
    """Read off the investigation's current state: its trigger fired and it moved on."""
    store.append(
        _run("r1", status=InvestigationStatus.SCHEDULED, due_at=_aged(120))
    )
    store.append(
        _run("r1", status=InvestigationStatus.PENDING, due_at=_aged(120))
    )

    assert store.list_overdue_scheduled(grace_minutes=60) == []


def test_a_scheduled_run_is_not_in_flight(store: Any) -> None:
    """Nothing runs for it until its trigger fires, so it must not hold back a
    custom investigation."""
    store.append(
        _run("waiting", status=InvestigationStatus.SCHEDULED, due_at=_aged(-15))
    )
    store.append(_run("queued", status=InvestigationStatus.PENDING))
    store.append(_run("going", status=InvestigationStatus.RUNNING))
    store.append(_run("over", status=InvestigationStatus.DONE))

    assert store.count_in_flight(_AGENT) == 2


# --- what only the in-memory store has to promise --------------------------- #


def test_a_reader_never_sees_a_half_applied_write() -> None:
    """The reason mutations rebind rather than mutate in place.

    Readers take no lock, so the only thing making them safe is that a write is
    one atomic rebinding. A reader holding the mapping keeps reading the state
    it started from, whatever a writer does next.
    """
    backing = InMemoryStore()
    store = InMemoryInvestigationStore(backing)
    store.append(_run("r1"))

    before = backing.investigations
    store.append(_run("r2"))

    assert set(before) == {"r1"}, "the mapping a reader held changed under it"
    assert set(backing.investigations) == {"r1", "r2"}


def test_concurrent_writers_lose_nothing() -> None:
    """One sweep writes at a time today, but the lock is what makes that a
    property of the store rather than of the caller."""
    backing = InMemoryStore()
    store = InMemoryInvestigationStore(backing)
    start = threading.Barrier(8)

    def write(n: int) -> None:
        start.wait(timeout=5)
        store.append(_run(f"r{n}"))
        store.append_event("shared", f"event {n}")

    threads = [threading.Thread(target=write, args=(n,)) for n in range(8)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join(timeout=5)

    assert len(backing.investigations) == 8
    assert len(backing.list_investigation_events("shared")) == 8


def test_a_day_is_the_utc_day_whatever_offset_the_window_carries() -> None:
    """BigQuery buckets on ``DATE(window_end)``, which is the UTC date. Slicing
    the first ten characters off the stored string would file a late-evening
    sweep in a positive offset under tomorrow."""
    store = InMemoryInvestigationStore(InMemoryStore())
    store.append(_run("r1", window_end="2026-04-03T01:30:00+05:00"))

    assert [d["day"] for d in store.sum_counters_by_day()] == ["2026-04-02"]


def test_an_unparseable_window_is_dropped_rather_than_raising(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A record whose window is not an instant cannot be filed or filtered, and
    must not take the dashboard down with it."""
    store = InMemoryInvestigationStore(InMemoryStore())
    store.append(_run("bad", window_end="not a timestamp"))

    with caplog.at_level("WARNING"):
        assert store.sum_counters_by_day() == []
        assert store.list_recent(window_start="2026-01-01T00:00:00+00:00") == []

    assert any("unparseable window bound" in r.message for r in caplog.records)


def test_a_naive_window_bound_is_read_as_utc() -> None:
    """Everything AQuA writes is offset-aware, but comparing aware with naive
    raises -- so a hand-built record must not crash a filtered read."""
    store = InMemoryInvestigationStore(InMemoryStore())
    store.append(_run("naive", window_end="2026-06-01T12:00:00"))

    listed = store.list_recent(
        window_start="2026-06-01T00:00:00+00:00",
        window_end="2026-06-02T00:00:00+00:00",
    )

    assert [r.investigation_id for r in listed] == ["naive"]


def test_the_store_starts_empty() -> None:
    """A standalone session begins with no history and ends with the process,
    which is what the bug asks for."""
    store = InMemoryStore()

    assert store.investigations == {}
    assert store.list_investigation_events("anything") == ()


# --- one agent's investigations (standalone) ------------------------------------------ #
# The BigQuery side's scoping is SQL, which `test_investigation_store` covers;
# `FakeInvestigationStore` replaces those reads, so it cannot be held to it here.


def test_the_standalone_store_lists_only_its_agents_runs() -> None:
    backing = InMemoryStore()
    staging = InMemoryInvestigationStore(
        backing, observed_agent_key="acme-staging__it_support_agent"
    )
    prod = InMemoryInvestigationStore(
        backing, observed_agent_key="acme-prod__it_support_agent"
    )
    for store, investigation_id in ((staging, "s1"), (prod, "p1")):
        store.append(
            Investigation(
                investigation_id=investigation_id,
                status=InvestigationStatus.DONE,
                observed_agent_key=store._observed_agent_key,
                window_end="2026-06-01T00:00:00+00:00",
            )
        )

    assert [r.investigation_id for r in staging.list_recent()] == ["s1"]
    assert staging.sum_counters()[0]["investigations"] == 1
    assert [d["investigations"] for d in staging.sum_counters_by_day()] == [1]


def test_the_standalone_store_reads_any_agents_run_by_its_id() -> None:
    """Run ids are unique across agents, so a job that selects no agent still
    finds the investigation it was started for."""
    backing = InMemoryStore()
    staging = InMemoryInvestigationStore(backing, observed_agent_key="staging")
    staging.append(
        Investigation(investigation_id="s1", observed_agent_key="staging")
    )
    staging.append_event("s1", "step\n")

    record = InMemoryInvestigationStore(backing, observed_agent_key="prod").get(
        "s1"
    )

    assert record is not None
    assert [e.text for e in record.events] == ["step\n"]


def test_the_standalone_store_fails_every_agents_lost_runs() -> None:
    """Every agent's investigations share one grace period, so any launch clears them
    all."""
    backing = InMemoryStore()
    for agent in ("a", "b"):
        InMemoryInvestigationStore(backing, observed_agent_key=agent).append(
            Investigation(
                investigation_id=f"{agent}1",
                status=InvestigationStatus.SCHEDULED,
                observed_agent_key=agent,
                due_at="2026-01-01T00:00:00+00:00",
            )
        )

    store = InMemoryInvestigationStore(backing, observed_agent_key="a")

    assert sorted(store.list_overdue_scheduled(grace_minutes=1)) == ["a1", "b1"]


# --- creating a trigger's run once ------------------------------------------------ #


def _build_trigger_run(
    status: InvestigationStatus, **fields: Any
) -> Investigation:
    """Builds the run of trigger ``op-1``, under the ID every delivery computes.

    Args:
        status: Status of the run.
        **fields: Field overrides for the record.

    Returns:
        The trigger's investigation.
    """
    defaults: dict[str, Any] = {
        "status": status,
        "trigger_type": "task_fire",
        "idempotency_key": "op-1",
    }
    return _run("trigger-op-1", **{**defaults, **fields})


def test_a_new_trigger_run_is_created(store: Any) -> None:
    """The first delivery stores its run."""
    assert store.create_if_new(_build_trigger_run(InvestigationStatus.PENDING))
    assert store.get("trigger-op-1").status == InvestigationStatus.PENDING


@pytest.mark.parametrize(
    "existing",
    [
        InvestigationStatus.PENDING,
        InvestigationStatus.RUNNING,
        InvestigationStatus.DONE,
        InvestigationStatus.CANCELLED,
        InvestigationStatus.SKIPPED,
    ],
)
def test_a_repeat_of_a_trigger_is_not_stored(
    store: Any, existing: InvestigationStatus
) -> None:
    """A run that moved on keeps its record; the repeat is refused."""
    store.append(_build_trigger_run(existing))

    assert not store.create_if_new(
        _build_trigger_run(
            InvestigationStatus.PENDING, window_end="2026-02-01T00:00:00+00:00"
        )
    )
    assert store.get("trigger-op-1").status == existing


@pytest.mark.parametrize(
    "existing", [InvestigationStatus.SCHEDULED, InvestigationStatus.FAILED]
)
def test_a_scheduled_or_failed_run_is_taken_over(
    store: Any, existing: InvestigationStatus
) -> None:
    """A run waiting for its trigger, or one that failed, is started again."""
    store.append(_build_trigger_run(existing))

    assert store.create_if_new(_build_trigger_run(InvestigationStatus.PENDING))
    assert store.get("trigger-op-1").status == InvestigationStatus.PENDING


def _create_together(store: Any, record: Investigation) -> list[bool]:
    """Calls `create_if_new` for one record from two threads released together.

    Args:
        store: Store under test.
        record: The record both copies try to create.

    Returns:
        Both results.
    """
    barrier = threading.Barrier(2)
    results: list[bool] = []

    def create() -> None:
        barrier.wait()
        results.append(store.create_if_new(record))

    threads = [threading.Thread(target=create) for _ in range(2)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    return results


@pytest.mark.parametrize(
    "store",
    ["local", pytest.param("sql", marks=pytest.mark.postgres)],
    indirect=True,
)
def test_only_one_of_two_copies_takes_over_a_scheduled_run(store: Any) -> None:
    """Released together, exactly one copy takes over the scheduled run."""
    for round_number in range(5):
        run = _run(
            f"sched{round_number}",
            status=InvestigationStatus.SCHEDULED,
            idempotency_key=f"op-{round_number}",
        )
        store.append(run)
        pending = run.model_copy(update={"status": InvestigationStatus.PENDING})

        assert sorted(_create_together(store, pending)) == [False, True]
