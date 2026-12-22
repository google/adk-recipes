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

"""Tests for the dashboard's mock deployment (``tools/mock_aqa_*.py``).

A fixture is only worth having if what is built against it also works against
production, so the two halves are pinned separately:

* the **data** has to be what the agent's own models accept, and its counters
  have to hold the funnel relations a chart will read them as. A generator whose
  stages don't add up produces a picture that looks fine and is wrong.
* the **wire** has to be what the dashboard's client parses: the command routes
  and the A2A chat framing a locally served agent answers with.
"""

from __future__ import annotations

import asyncio
import base64
import collections
import copy
import dataclasses
import datetime as dt
import hashlib
import importlib.util
import itertools
import json
import os
import pathlib
import random
import re
import sys
import types
import uuid
from typing import Any

import httpx
import pytest
from ambient_quality_agent.core.nodes._sweep import (
    compute_trajectories_represented,
)
from ambient_quality_agent.tools.ingestion import starter
from ambient_quality_agent.tools.ingestion.models import SamplingRecord
from ambient_quality_agent.tools.insights.models import (
    InsightOccurrence,
    InsightStatus,
    InsightView,
)
from ambient_quality_agent.tools.insights.reader import (
    is_counted_investigation,
    is_share_investigation,
)
from ambient_quality_agent.tools.investigations.models import (
    MANUAL_TRIGGER_TYPE,
    NON_AMBIENT_TRIGGER_TYPES,
    Investigation,
    InvestigationCounters,
    list_counter_names,
    matches_trigger_class,
    parse_trigger_class,
)
from ambient_quality_agent.tools.orchestrator import paging, trajectory_tools
from ambient_quality_agent.tools.trajectories.models import SamplingSignals
from ambient_quality_agent.tools.trajectories.reader import (
    build_trajectory_findings,
)
from ambient_quality_shared import ui_schemas


def _load(name: str) -> Any:
    """Loads a script from `tools/` as a dynamic module.

    Args:
        name: Base filename of the script without extension.

    Returns:
        Loaded module instance.
    """
    path = os.path.join(
        os.path.dirname(os.path.abspath(__file__)), f"{name}.py"
    )
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    # Registered before execution because `@dataclasses.dataclass` resolves the
    # defining module out of `sys.modules`, and fails on a module that is not there.
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


mock_data = _load("mock_aqa_data")
mock_server = _load("mock_aqa_server")


_ANCHOR = dt.datetime(2026, 7, 15, 9, 30, tzinfo=dt.UTC)

_GENERATED_SCHEDULE = "0 */6 * * *"
"""The cron of the generated attachment: four investigations a day, on the
grid their windows end on."""

_DAYS = 21
"""Long enough for the whole scenario to be present: the fixed defects stop
occurring 15-17 days back and have to then age past the 14-day auto-resolution,
so a shorter history would quietly hold no `RESOLVED` insight to test."""


@pytest.fixture(scope="module")
def dataset() -> dict[str, Any]:
    scenario = mock_data.Scenario(
        days=_DAYS, runs_per_day=4, seed=11, anchor=_ANCHOR
    )
    return mock_data.build_dataset(scenario, mock_data.load_mock_config())


@pytest.fixture(scope="module")
def served(dataset: dict[str, Any]) -> Any:
    # Nothing settles under this fixture. It is module-scoped and the scheduling
    # test appends an investigation to it, so a wall-clock deadline would let a slow suite
    # finish that run halfway through the module and move every total that
    # follows -- a failure that only reproduces on a loaded machine.
    return mock_server.Dataset(dataset, settle_seconds=0)


# --------------------------------------------------------------------------- #
# The data is what the agent's models say it is                                #
# --------------------------------------------------------------------------- #
# The generator builds every record as a real model and serializes it with the
# real presenter, so these assertions are about the round trip: what it wrote
# has to validate back, or the fixture has drifted from the schema it imitates.


def test_runs_validate_as_investigation_records(dataset) -> None:
    for run in dataset["runs"]:
        record = Investigation.model_validate(run)
        assert record.investigation_id == run["investigation_id"]
        assert record.status.value == run["status"]


def test_every_run_carries_every_counter(dataset) -> None:
    # `format_investigation` promises a full mapping on every investigation, whatever it was
    # recorded by, so a chart can read the same keys off all of them.
    for run in dataset["runs"]:
        assert tuple(run["counters"]) == list_counter_names()


def test_ui_states_add_every_trigger_status_and_limit(dataset) -> None:
    shown = copy.deepcopy(dataset)
    states = mock_data.add_ui_states(shown)
    assert tuple(states) == mock_data.UI_STATE_KEYS
    runs = {run["investigation_id"]: run for run in shown["runs"]}
    assert len(runs) == len(shown["runs"]) == len(dataset["runs"]) + 7

    # The records are still what the agent would write.
    for run in shown["runs"]:
        Investigation.model_validate(run)
        assert tuple(run["counters"]) == list_counter_names()
    for occurrence in shown["occurrences"]:
        InsightOccurrence.model_validate(occurrence)
        assert occurrence["investigation_id"] in runs
    occurrence_ids = [o["occurrence_id"] for o in shown["occurrences"]]
    assert len(occurrence_ids) == len(set(occurrence_ids))

    def read(key: str) -> dict[str, Any]:
        return runs[states[key]]

    def count(key: str, name: str) -> int:
        return read(key)["counters"][name]

    # Every trigger and every status has a row.
    assert {
        (read(key)["trigger_type"], read(key)["status"])
        for key in (
            "manual_week",
            "custom_focus",
            "manual_failed",
            "manual_cancelled",
            "manual_stalled",
            "deploy_done",
            "deploy_scheduled",
        )
    } == {
        ("manual", "done"),
        ("custom", "done"),
        ("manual", "failed"),
        ("manual", "cancelled"),
        ("manual", "running"),
        ("update", "done"),
        ("task_fire", "scheduled"),
    }
    assert read("custom_focus")["custom_overrides"]["review_focus"]
    assert read("manual_failed")["error"]
    assert count("manual_week", "trajectories_scanned") == 1_234_567
    # The stalled one is silent for longer than the server waits, and no
    # person-started window ends after the newest window of the schedule.
    stalled = read("manual_stalled")
    silent = _ANCHOR - dt.datetime.fromisoformat(
        stalled["progress"]["updated_at"]
    )
    assert silent.total_seconds() > mock_server.STALE_AFTER_SECONDS
    assert dt.datetime.fromisoformat(
        read("deploy_done")["window_end"]
    ) < dt.datetime.fromisoformat(dataset["runs"][-1]["window_end"])
    assert dt.datetime.fromisoformat(read("deploy_scheduled")["due_at"]) > (
        _ANCHOR
    )

    # The counters at their limits, each still a partition of its stage.
    assert count("all_passed", "trajectories_eval_failed") == 0
    assert count("all_passed", "insights_recurring") == 0
    assert count("all_failed", "trajectories_eval_passed") == 0
    assert count("all_failed", "estimated_trajectories_eval_passed") == 0
    assert count("unevaluated", "trajectories_eval_passed") == 0
    assert count("unevaluated", "trajectories_eval_errored") > 0
    assert count("unestimated", "estimated_trajectories_eval_failed") == 0
    assert count("unestimated", "trajectories_eval_failed") > 0
    assert count("empty", "trajectories_scanned") == 0
    sampled = sum(
        count("lossy", name)
        for name in (
            "trajectories_ingested",
            "trajectories_ingested_partial",
            "trajectories_ingested_failed",
        )
    )
    lost = count("lossy", "trajectories_ingested_failed") + count(
        "lossy", "trajectories_eval_errored"
    )
    assert lost / sampled > 0.3
    assert count("partial", "trajectories_ingested_partial") > count(
        "partial", "trajectories_ingested"
    )
    for key in ("all_passed", "all_failed", "lossy", "unevaluated"):
        counters = read(key)["counters"]
        assert counters["trajectories_evaluated"] == (
            counters["trajectories_eval_passed"]
            + counters["trajectories_eval_failed"]
            + counters["trajectories_eval_errored"]
        )
    # An investigation without failures or conversations saw no insight, and
    # a finished copy sees what its source saw.
    seen = collections.Counter(
        o["investigation_id"] for o in shown["occurrences"]
    )
    for key in ("all_passed", "unevaluated", "empty"):
        assert seen[states[key]] == 0
    assert seen[states["manual_week"]] == count(
        "manual_week", "insights_recurring"
    )
    assert seen[states["manual_week"]] > 0
    # A copy with another window estimates each insight at the share its
    # source does: the estimates grow with the conversations of the window.
    base = next(
        run
        for run in dataset["runs"]
        if uuid.uuid5(
            uuid.NAMESPACE_OID, f"{run['investigation_id']}:manual_week"
        ).hex[:8]
        == states["manual_week"]
    )

    def list_shares(run: dict[str, Any]) -> dict[str, float]:
        return {
            o["insight_id"]: o["estimated_trajectory_count"]
            / run["counters"]["trajectories_scanned"]
            for o in shown["occurrences"]
            if o["investigation_id"] == run["investigation_id"]
        }

    for key in ("manual_week", "custom_focus", "deploy_done"):
        assert (
            read(key)["counters"]["trajectories_scanned"]
            != (base["counters"]["trajectories_scanned"])
        )
        assert list_shares(read(key)) == pytest.approx(list_shares(base))
    # Four windows in a row are empty: the dashboard folds them.
    empty = [
        run
        for run in shown["runs"]
        if run["status"] == "done"
        and run["counters"]["trajectories_scanned"] == 0
    ]
    assert len(empty) >= 4

    # The server lists every row and keeps the stalled one in flight.
    served = mock_server.Dataset(shown, settle_seconds=0)
    listed = mock_server._list_investigations(served, {"page_size": 100})
    assert listed["total"] == len(shown["runs"])


def test_insights_and_occurrences_validate(dataset) -> None:
    for insight in dataset["insights"]:
        InsightView.model_validate(insight)
    for occurrence in dataset["occurrences"]:
        InsightOccurrence.model_validate(occurrence)


def test_insights_are_attributed_to_the_root_and_to_sub_agents(dataset) -> None:
    # Include both root and sub-agent insights so the dashboard demo shows
    # sub-agent attribution alongside root-agent defects.
    root = dataset["config"]["observed_agent_name"]
    agents = {insight["agent_id"] for insight in dataset["insights"]}
    assert root in agents
    assert agents - {root}


def test_config_is_the_serialized_effective_config(dataset) -> None:
    config = dataset["config"]
    # Spot-check the fields the dashboard's configuration panel groups on.
    assert config["observed_agent_name"]
    assert config["data_lookback_window"] >= 1
    assert isinstance(config["multi_turn_metrics"], list)


# --------------------------------------------------------------------------- #
# The funnel adds up                                                           #
# --------------------------------------------------------------------------- #
# These are the relations a Sankey or a funnel chart draws as flows. They are
# asserted here rather than trusted because a generator that violates one still
# produces a plausible-looking dashboard -- the error only shows up as a chart
# whose arrows don't conserve anything.


def _measured(dataset) -> list[InvestigationCounters]:
    """Extracts non-zero counter objects from completed runs in the dataset.

    Args:
        dataset: Dataset dictionary containing run records.

    Returns:
        List of validated InvestigationCounters instances.
    """
    return [
        InvestigationCounters.model_validate(run["counters"])
        for run in dataset["runs"]
        if any((run["counters"] or {}).values())
    ]


def test_ingestion_splits_the_sample(dataset) -> None:
    for c in _measured(dataset):
        sampled = (
            c.trajectories_ingested
            + c.trajectories_ingested_partial
            + c.trajectories_ingested_failed
            + c.trajectories_unread
        )
        assert sampled <= c.trajectories_scanned
        assert (
            c.trajectories_evaluated
            == c.trajectories_ingested + c.trajectories_ingested_partial
        )


def test_one_sweep_stops_early_near_the_memory_limit(dataset) -> None:
    truncated = [c for c in _measured(dataset) if c.trajectories_unread > 0]
    assert len(truncated) == 1
    assert truncated[0].trajectories_evaluated > 0


def test_evaluation_outcomes_partition_the_evaluated(dataset) -> None:
    for c in _measured(dataset):
        assert (
            c.trajectories_eval_passed
            + c.trajectories_eval_failed
            + c.trajectories_eval_errored
            == (c.trajectories_evaluated)
        )


def test_findings_partition_into_new_and_recurring(dataset) -> None:
    for c in _measured(dataset):
        assert c.insights_created + c.insights_recurring == c.clusters_created
        # A cluster needs a failing trace behind it, and evidence to be built of.
        if c.clusters_created:
            assert c.trajectories_eval_failed > 0
        assert (
            c.findings_errored + c.findings_unclustered <= c.rubrics_generated
        )


def test_sampling_actually_bites(dataset) -> None:
    """At least some windows hold more traces than the budget lets through.

    The point of `trajectories_scanned` next to `trajectories_ingested` is that they differ;
    a fixture where the budget never binds would let a chart drop the
    distinction and still look right.
    """
    sampled_away = [
        c
        for c in _measured(dataset)
        if c.trajectories_scanned
        > c.trajectories_ingested
        + c.trajectories_ingested_partial
        + c.trajectories_ingested_failed
    ]
    assert sampled_away


# --------------------------------------------------------------------------- #
# The two ways to count new insights agree                                     #
# --------------------------------------------------------------------------- #


def test_new_insights_per_day_matches_the_insight_records(dataset) -> None:
    """`insights_created` summed per day == insights first seen that day.

    The "new insights over time" series can be built from either side -- the
    runs' counters or the insights' `created_at` -- and a fixture where the two
    disagree would make a correct chart look broken (or the reverse).
    """
    from_runs: collections.Counter[str] = collections.Counter()
    for run in dataset["runs"]:
        created = (run["counters"] or {}).get("insights_created", 0)
        if created:
            from_runs[(run["window_end"] or "")[:10]] += created

    from_insights = collections.Counter(
        i["created_at"][:10] for i in dataset["insights"]
    )
    assert from_runs == from_insights


def test_totals_match_the_sum_of_the_runs(dataset, served) -> None:
    totals, _ = served.sum_counters()
    assert totals["investigations"] == len(dataset["runs"])
    for name in list_counter_names():
        assert totals[name] == sum(r["counters"][name] for r in dataset["runs"])


def test_totals_can_be_scoped_to_a_period(dataset, served) -> None:
    """The mock scopes on ``window_end`` as `InvestigationStore.sum_counters` does, so
    a period read here meets the rules it will meet in production."""
    cutoff = _ANCHOR - dt.timedelta(days=3)
    scoped, _ = served.sum_counters(cutoff.isoformat(), "")

    expected = [
        run
        for run in dataset["runs"]
        if run["window_end"]
        and dt.datetime.fromisoformat(run["window_end"]) >= cutoff
    ]
    assert scoped["investigations"] == len(expected)
    assert 0 < scoped["investigations"] < len(dataset["runs"])
    assert scoped["trajectories_scanned"] == sum(
        r["counters"]["trajectories_scanned"] for r in expected
    )


def test_a_period_is_not_a_page(dataset, served) -> None:
    """The whole table is aggregated, so a window wider than the investigations list still
    counts every run in it -- which is the reason the period exists rather than
    being summed off `list_recent`."""
    wide, _ = served.sum_counters(
        (_ANCHOR - dt.timedelta(days=90)).isoformat(), ""
    )

    assert wide["investigations"] == len(dataset["runs"])
    assert wide["investigations"] > mock_server.LIST_LIMIT
    assert len(served.list_recent_investigations()) == mock_server.LIST_LIMIT


def test_recent_runs_honours_a_period(served) -> None:
    """The list is scoped like the totals, so the mock exercises the dashboard's
    single period control the way the deployment will."""
    week = (_ANCHOR - dt.timedelta(days=7)).isoformat()
    scoped = served.list_recent_investigations(week, "")

    assert scoped, "a week of a 30-day dataset should not be empty"
    assert len(scoped) < len(served.list_recent_investigations())
    assert all(run["window_end"] >= week for run in scoped)


def test_recent_runs_caps_after_the_period_not_before(dataset, served) -> None:
    """A period holding more runs than the cap yields its most recent page. Were
    the cap applied first, a wide period would be filtered down from one page
    and could return far fewer runs than it holds."""
    wide = (_ANCHOR - dt.timedelta(days=90)).isoformat()
    runs = served.list_recent_investigations(wide, "")

    assert len(dataset["runs"]) > mock_server.LIST_LIMIT
    assert len(runs) == mock_server.LIST_LIMIT
    # The page kept is the newest end of the period, not the oldest.
    assert runs[-1]["window_end"] == max(
        r["window_end"] for r in dataset["runs"] if r.get("window_end")
    )


def test_insights_are_scoped_by_last_sighting(served) -> None:
    """`updated_at`, not `created_at`: a defect first found last month but seen
    yesterday belongs in this week's list."""
    week = (_ANCHOR - dt.timedelta(days=7)).isoformat()
    page = mock_server._list_insights(served, {"window_start": week})

    assert page["insights"], "the regression week should leave insights in view"
    assert all(i["updated_at"] >= week for i in page["insights"])
    assert page["total"] == len(
        [i for i in served.insights if i["updated_at"] >= week]
    )


def test_a_days_insights_are_the_ones_its_chart_column_counts(
    dataset, served
) -> None:
    """The per-day filter has to list what the dashboard's per-day chart counts:
    the day's `insights_created`, summed over its sweeps, and the insights
    resolved that day. A mock that disagreed would demo a chart whose columns
    open onto a different number of rows."""
    days = served.sum_counters_by_day("", "")
    resolved_on: dict[str, int] = {}
    for insight in dataset["insights"]:
        if insight["status"] == "RESOLVED":
            day = insight["resolved_at"][:10]
            resolved_on[day] = resolved_on.get(day, 0) + 1

    assert any(d["insights_created"] for d in days)
    assert resolved_on, "the scenario should resolve something to compare"
    for row in days:
        day = row["day"]
        new = mock_server._list_insights(served, {"day": day, "status": "NEW"})
        gone = mock_server._list_insights(
            served, {"day": day, "status": "RESOLVED"}
        )
        assert new["total"] == row["insights_created"], day
        assert gone["total"] == resolved_on.get(day, 0), day
        either = mock_server._list_insights(served, {"day": day})
        assert either["total"] == len(
            {i["insight_id"] for i in new["insights"] + gone["insights"]}
        ), day


def test_insights_refuse_a_day_that_is_not_one(served) -> None:
    assert "error" in mock_server._list_insights(served, {"day": "2026-02-30"})
    assert "error" in mock_server._list_insights(
        served, {"day": "2026-07-01", "status": "RECURRING"}
    )


def test_counters_by_day_covers_a_period_the_list_cannot(
    dataset, served
) -> None:
    """The point of aggregating server-side: a thirty-day chart holds more runs
    than the list returns, so bucketing the list would have drawn most of the
    period as empty."""
    days = served.sum_counters_by_day(
        (_ANCHOR - dt.timedelta(days=30)).isoformat(), ""
    )

    charted = sum(int(d["investigations"]) for d in days)
    assert charted > mock_server.LIST_LIMIT
    assert charted == len([r for r in dataset["runs"] if r.get("window_end")])
    # Oldest first, one row per day that actually saw a sweep.
    assert [d["day"] for d in days] == sorted({d["day"] for d in days})


def test_counters_by_day_totals_reconcile_with_the_totals(served) -> None:
    """Two different aggregations of the same rows, so they have to agree --
    the charts and the funnel are read side by side."""
    window = (_ANCHOR - dt.timedelta(days=7)).isoformat()
    days = served.sum_counters_by_day(window, "")
    stats, _ = served.sum_counters(window, "")

    for counter in (
        "trajectories_eval_failed",
        "trajectories_eval_passed",
        "insights_created",
    ):
        assert sum(int(d.get(counter, 0)) for d in days) == stats[counter]


def test_counters_by_day_flags_sweeps_that_measured_nothing(served) -> None:
    """A failed or skipped sweep is a day with a gap in it, not a quiet day."""
    days = served.sum_counters_by_day("", "")

    assert any(int(d["unmeasured"]) for d in days), (
        "the scenario includes failed/skipped runs, which should show up here"
    )
    assert all(int(d["unmeasured"]) <= int(d["investigations"]) for d in days)


def test_the_served_days_count_the_failed_investigation(
    dataset, served
) -> None:
    """The two status counts of a day have to agree with the list of
    investigations, which the chart of investigations per day sits above."""
    days = served.sum_counters_by_day("", "")
    by_day: dict[str, collections.Counter[str]] = {}
    for run in dataset["runs"]:
        if run.get("window_end"):
            by_day.setdefault(
                run["window_end"][:10], collections.Counter()
            ).update([run["status"]])

    assert sum(int(d["investigations_failed"]) for d in days) == len(
        [r for r in dataset["runs"] if r["status"] == "failed"]
    )
    assert any(int(d["investigations_failed"]) for d in days), (
        "the scenario includes a failed investigation"
    )
    for row in days:
        counts = by_day[str(row["day"])]
        assert row["investigations_done"] == counts["done"], row["day"]
        assert row["investigations_failed"] == counts["failed"], row["day"]
        assert int(row["investigations_done"]) + int(
            row["investigations_failed"]
        ) <= int(row["investigations"])


def test_the_first_served_page_is_the_list_of_before(dataset) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)

    listed = mock_server._list_investigations(served, {})

    assert listed["investigations"] == served.list_recent_investigations()
    assert len(listed["investigations"]) == mock_server.LIST_LIMIT
    assert listed["total"] == len(dataset["runs"])
    assert listed["next_page_token"]


def test_the_served_pages_walk_every_investigation_once(dataset) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    seen: list[str] = []
    token = ""
    pages = 0
    while True:
        page = mock_server._list_investigations(
            served, {"page_size": 30, "page_token": token}
        )
        ids = [r["investigation_id"] for r in page["investigations"]]
        # Oldest first inside a page; each page older than the one before.
        seen = ids + seen
        pages += 1
        token = page["next_page_token"]
        if token is None:
            break

    assert pages == -(-len(dataset["runs"]) // 30)
    assert seen == [r["investigation_id"] for r in dataset["runs"]]


def test_the_served_conversations_follow_the_counters_of_an_investigation(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    run = next(
        r
        for r in reversed(dataset["runs"])
        if r["status"] == "done"
        and r["counters"]["trajectories_ingested"] > 0
        and any(
            o["investigation_id"] == r["investigation_id"]
            for o in dataset["occurrences"]
        )
    )
    run_id = run["investigation_id"]
    counters = run["counters"]

    seen: list[dict[str, Any]] = []
    token = ""
    while True:
        page = mock_server._list_investigation_trajectories(
            served, {"investigation_id": run_id, "page_token": token}
        )
        assert (
            len(page["investigation_trajectories"])
            <= mock_server.TRAJECTORIES_PAGE_SIZE
        )
        seen += page["investigation_trajectories"]
        token = page["next_page_token"]
        if token is None:
            break

    # One row for each sampled conversation, read or not, and no ID twice.
    assert page["total"] == len(seen)
    assert len(seen) == (
        counters["trajectories_ingested"]
        + counters["trajectories_ingested_partial"]
        + counters["trajectories_ingested_failed"]
    )
    assert len({row["trajectory_id"] for row in seen}) == len(seen)
    assert {row["investigation_id"] for row in seen} == {run_id}
    listed = {
        case_id
        for o in dataset["occurrences"]
        if o["investigation_id"] == run_id and o.get("insight_id")
        for case_id in o["trajectory_ids"]
    }
    assert {
        row["trajectory_id"]
        for row in seen
        if row["outcome"] == "in_an_insight"
    } == listed
    assert (
        sum(row["outcome"] == "not_ingested" for row in seen)
        == counters["trajectories_ingested_failed"]
    )
    # The status of a row has the value the agent stores for it.
    assert all(
        (row["ingest_status"] == "not_ingested")
        == (row["outcome"] == "not_ingested")
        for row in seen
    )
    # Every row opens a conversation.
    opened = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": seen[-1]["trajectory_id"],
            "investigation_id": run_id,
        },
    )
    assert opened["trajectory_bundle"]


def test_a_served_investigation_says_which_alert_it_raised(dataset) -> None:
    done = next(
        r
        for r in dataset["runs"]
        if r["status"] == "done" and r["counters"]["insights_created"] > 0
    )

    shown = mock_server._show_alert(done)

    assert shown["alert"] == {
        "reason": "new_insights",
        "count": done["counters"]["insights_created"],
    }
    # The alert follows the status the server gives a record.
    assert (
        mock_server._show_alert({**done, "status": "cancelled"})["alert"]
        is None
    )
    assert mock_server._show_alert({"error": "not found"}) == {
        "error": "not found"
    }


def test_the_unseen_insights_are_the_ones_the_earlier_run_saw_alone(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    visible = {
        insight["insight_id"] for insight in served.list_visible_insights()
    }
    by_run: dict[str, set[str]] = {}
    for occurrence in served.occurrences:
        if occurrence.get("insight_id"):
            by_run.setdefault(occurrence["investigation_id"], set()).add(
                served.resolve_owner_id(occurrence["insight_id"])
            )
    # Two investigations that saw different insights.
    later, earlier = next(
        (a, b)
        for a in by_run
        for b in by_run
        if (by_run[b] & visible) - (by_run[a] & visible)
    )

    counted = mock_server._count_unseen_insights(
        served,
        {"pairs": [[later, earlier], [later, later], ["alone"], "text"]},
    )

    # The second pair names the first investigation again: the count of an
    # investigation against itself takes its place.
    assert counted == {"unseen_insights": {later: 0}}
    assert mock_server._count_unseen_insights(
        served, {"pairs": [[later, earlier]]}
    ) == {
        "unseen_insights": {
            later: len((by_run[earlier] & visible) - (by_run[later] & visible))
        }
    }
    assert mock_server._count_unseen_insights(served, {}) == {
        "unseen_insights": {}
    }


def test_the_unseen_insights_route_answers_as_the_agent_for_bad_pairs(
    dataset,
) -> None:
    """The agent's route counts nothing when "pairs" is not a list
    (`command_routes.count_unseen_insights`) and refuses more pairs than
    `insight_tools.MAX_UNSEEN_PAIRS`."""
    from ambient_quality_agent.tools.orchestrator import insight_tools

    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    app = _serve(served)
    limit = insight_tools.MAX_UNSEEN_PAIRS
    run_id = served.runs[0]["investigation_id"]

    assert mock_server.MAX_UNSEEN_PAIRS == limit
    for pairs in (123, "text", {"a": "b"}):
        assert _post(app, "insights/unseen", {"pairs": pairs}) == {
            "unseen_insights": {}
        }
    assert _post(
        app, "insights/unseen", {"pairs": [[run_id, run_id]] * limit}
    ) == {"unseen_insights": {run_id: 0}}
    # Pairs that do not hold two IDs are not counted toward the limit.
    assert "error" not in _post(
        app,
        "insights/unseen",
        {"pairs": [[run_id, run_id]] * limit + [["alone"]]},
    )
    assert _post(
        app, "insights/unseen", {"pairs": [[run_id, run_id]] * (limit + 1)}
    ) == {"error": f"too many pairs: {limit + 1}; at most {limit}."}


def test_the_served_conversations_filter_on_an_outcome(dataset) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)

    everything = mock_server._list_investigation_trajectories(served, {})
    by_outcome = {
        outcome: mock_server._list_investigation_trajectories(
            served, {"outcome": outcome}
        )
        for outcome in mock_server.TRAJECTORY_OUTCOMES
    }

    assert everything["total"] == sum(
        page["total"] for page in by_outcome.values()
    )
    for outcome, page in by_outcome.items():
        assert {
            row["outcome"] for row in page["investigation_trajectories"]
        } <= {outcome}
    # Newest investigation first.
    stamps = [
        row["created_at"] for row in everything["investigation_trajectories"]
    ]
    assert stamps == sorted(stamps, reverse=True)
    assert (
        "invalid outcome"
        in mock_server._list_investigation_trajectories(
            served, {"outcome": "passed"}
        )["error"]
    )


def test_the_served_list_filters_on_a_status_before_the_page(dataset) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    failed = [r for r in dataset["runs"] if r["status"] == "failed"]

    page = mock_server._list_investigations(
        served, {"status": "Failed", "page_size": 1}
    )

    assert failed, "the scenario includes a failed investigation"
    assert page["total"] == len(failed)
    assert [r["investigation_id"] for r in page["investigations"]] == [
        failed[-1]["investigation_id"]
    ]
    assert mock_server._list_investigations(served, {"status": "all"})[
        "total"
    ] == len(dataset["runs"])


def test_the_served_list_takes_several_statuses_and_a_page_number(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    wanted = [
        r["investigation_id"]
        for r in dataset["runs"]
        if r["status"] in ("failed", "skipped", "running")
    ]

    listed = mock_server._list_investigations(
        served, {"status": "failed, Skipped,running"}
    )

    assert len(wanted) >= 3, "the scenario has one of each"
    assert [r["investigation_id"] for r in listed["investigations"]] == wanted
    assert listed["total"] == len(wanted)
    by_number = mock_server._list_investigations(
        served, {"page_size": 30, "page": 2}
    )
    first = mock_server._list_investigations(served, {"page_size": 30})
    assert by_number == mock_server._list_investigations(
        served, {"page_size": 30, "page_token": first["next_page_token"]}
    )
    assert "error" in mock_server._list_investigations(
        served, {"status": "running,stalled"}
    )


def test_the_served_days_are_utc_days(dataset) -> None:
    """The agent buckets on the UTC date, so a window written with another
    offset must not move to the day its text starts with."""
    raw = copy.deepcopy(dataset)
    run = raw["runs"][0]
    moment = dt.datetime.fromisoformat(run["window_end"]).astimezone(dt.UTC)
    shifted = moment.replace(hour=23, minute=30).astimezone(
        dt.timezone(dt.timedelta(hours=5))
    )
    run["window_end"] = shifted.isoformat()
    served = mock_server.Dataset(raw, settle_seconds=0)

    days = served.sum_counters_by_day("", "")

    # The text of the window starts with the next day; its UTC day is the
    # same as before, so every bucket is.
    assert shifted.date() != moment.date()
    assert days == mock_server.Dataset(
        copy.deepcopy(dataset), settle_seconds=0
    ).sum_counters_by_day("", "")


def test_the_served_list_refuses_an_unknown_status(served) -> None:
    from ambient_quality_agent.core.investigation import (
        model as investigation_model,
    )

    refused = mock_server._list_investigations(served, {"status": "stalled"})

    assert refused["investigations"] == []
    assert refused["error"] == (
        "invalid status 'stalled'; expected one of: scheduled, pending, "
        "running, done, failed, skipped, cancelled."
    )
    assert (
        mock_server.MAX_INVESTIGATIONS_PAGE_SIZE
        == investigation_model.MAX_INVESTIGATIONS_PAGE_SIZE
    )


def test_the_trigger_class_splits_the_served_counters(dataset) -> None:
    """Every generated investigation is automatic, so the ambient figures are
    the unfiltered ones until an investigation is started from the dashboard;
    that one is on demand and moves only the other class."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    everything = mock_server._get_investigation_stats(served, {})
    days = mock_server._get_daily_trends(served, {})

    assert (
        mock_server._get_investigation_stats(served, {"trigger": "ambient"})
        == everything
    )
    assert mock_server._get_daily_trends(served, {"trigger": "AMBIENT"}) == days
    assert mock_server._get_daily_trends(
        served, {"trigger": "non_ambient"}
    ) == {"days": [], "deployments": []}
    asked = mock_server._get_investigation_stats(
        served, {"trigger": "non_ambient"}
    )
    assert asked["stats"]["investigations"] == 0
    assert asked["window"]["covered_start"] is None
    # A selection that matches nothing still names every counter, at zero, as
    # the agent's stores answer it.
    assert set(asked["stats"]) == {"investigations", *list_counter_names()}
    assert set(asked["stats"].values()) == {0}

    started = mock_server._schedule_investigation(served)

    # The name the agent gives an investigation a person started.
    assert started["trigger_type"] == MANUAL_TRIGGER_TYPE
    assert (
        mock_server._get_investigation_stats(served, {"trigger": "ambient"})
        == everything
    )
    asked = mock_server._get_investigation_stats(
        served, {"trigger": "non_ambient"}
    )
    assert asked["stats"]["investigations"] == 1
    assert (
        mock_server._get_investigation_stats(served, {})["stats"][
            "investigations"
        ]
        == everything["stats"]["investigations"] + 1
    )
    (day,) = mock_server._get_daily_trends(served, {"trigger": "non_ambient"})[
        "days"
    ]
    assert day["investigations"] == 1


def test_the_generated_events_say_the_dashboards_words(dataset) -> None:
    """Stored mock events carry only warnings, never routine narrative logs."""
    done_texts = [
        event["text"]
        for run in dataset["runs"]
        if run["status"] == "done"
        for event in run["events"]
    ]
    joined = "\n".join(done_texts)

    assert "SINGLE_TURN evaluation:" in joined
    assert "## Ambient Quality Agent" not in joined
    assert "**Insights:**" not in joined
    for word in ("rubric(s)", "trace(s)", "case(s)", "candidate issue"):
        assert word not in joined, word


def test_the_served_counters_refuse_an_unknown_trigger(served) -> None:
    for payload in (
        mock_server._get_investigation_stats(served, {"trigger": "manual"}),
        mock_server._get_daily_trends(served, {"trigger": "manual"}),
    ):
        assert payload["error"] == (
            "invalid trigger 'manual'; expected one of: ambient, non_ambient."
        )
    assert mock_server._parse_trigger_class("manual") == parse_trigger_class(
        "manual"
    )


def test_the_server_reads_a_trigger_class_as_the_agent_does() -> None:
    """The server repeats the agent's rule by hand; this holds the two level."""
    assert mock_server.NON_AMBIENT_TRIGGER_TYPES == NON_AMBIENT_TRIGGER_TYPES
    assert mock_server.MANUAL_TRIGGER_TYPE == MANUAL_TRIGGER_TYPE
    for trigger_type in ("scheduled", "task_fire", "update", "", None):
        for ambient in (True, False, None):
            assert mock_server._matches_trigger_class(
                trigger_type, ambient
            ) == matches_trigger_class(trigger_type, ambient)
    for trigger_type in NON_AMBIENT_TRIGGER_TYPES:
        assert not mock_server._matches_trigger_class(trigger_type, True)
        assert mock_server._matches_trigger_class(trigger_type, False)
    for text in ("", "ambient", " Non_Ambient"):
        assert mock_server._parse_trigger_class(text) == parse_trigger_class(
            text
        )


def test_the_counts_of_an_investigation_match_its_occurrences(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    by_run: dict[str, list[dict[str, Any]]] = {}
    for occurrence in dataset["occurrences"]:
        by_run.setdefault(occurrence["investigation_id"], []).append(occurrence)
    # The investigation that saw the most insights, so several are checked.
    investigation_id = max(
        by_run, key=lambda key: len({o["insight_id"] for o in by_run[key]})
    )

    page = mock_server._list_insights(
        served, {"investigation_id": investigation_id, "page_size": 100}
    )

    assert len(page["insights"]) > 1
    for view in page["insights"]:
        mine = [
            o
            for o in by_run[investigation_id]
            if o["insight_id"] == view["insight_id"]
        ]
        estimates = [
            o["estimated_trajectory_count"]
            for o in mine
            if o["estimated_trajectory_count"] is not None
        ]
        assert view["in_investigation"] == {
            "occurrence_count": len(mine),
            "trajectory_count": len(
                {t for o in mine for t in o["trajectory_ids"]}
            ),
            "finding_count": sum(o["finding_count"] for o in mine),
            "estimated_trajectory_count": (
                sum(estimates) if estimates else None
            ),
        }
        # The counts beside it are those of every investigation.
        assert view["occurrence_count"] >= len(mine)
    unfiltered = mock_server._list_insights(served, {"page_size": 100})
    assert {v["in_investigation"] for v in unfiltered["insights"]} == {None}


def test_the_first_sighting_is_the_window_of_the_oldest_occurrence(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    runs = {r["investigation_id"]: r for r in dataset["runs"]}
    page = mock_server._list_insights(served, {"page_size": 100})

    assert page["insights"]
    for view in page["insights"]:
        mine = [
            o
            for o in dataset["occurrences"]
            if o["insight_id"] == view["insight_id"]
        ]
        oldest = min(mine, key=lambda o: (o["created_at"], o["occurrence_id"]))
        assert view["first_investigation_id"] == oldest["investigation_id"]
        assert (
            view["first_seen_at"]
            == runs[oldest["investigation_id"]]["window_end"]
        )
        assert view["first_seen_at"] <= view["last_investigation_at"]
        detail = mock_server._get_insight(
            served, {"insight_id": view["insight_id"]}
        )["insight"]
        assert detail["first_seen_at"] == view["first_seen_at"]
        assert detail["in_investigation"] is None


def _list_counted_runs(dataset: dict[str, Any]) -> dict[str, dict[str, Any]]:
    """Lists the generated investigations the per-day figures count.

    Args:
        dataset: The generated dataset.

    Returns:
        The investigations with a window end that passed or failed a
        conversation, by id.
    """
    return {
        run["investigation_id"]: run
        for run in dataset["runs"]
        if run.get("window_end")
        and run["counters"]["trajectories_eval_passed"]
        + run["counters"]["trajectories_eval_failed"]
        > 0
    }


def test_the_daily_totals_have_a_day_per_generated_day(
    dataset, pin_clock
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    counted = _list_counted_runs(dataset)
    by_day: dict[str, list[dict[str, Any]]] = {}
    for run in counted.values():
        by_day.setdefault(run["window_end"][:10], []).append(run)

    page = mock_server._list_insights(
        served, {"daily_days": 31, "daily_trigger": "ambient"}
    )

    totals = page["daily_totals"]
    assert totals["end_day"] == _ANCHOR.date().isoformat()
    assert (
        totals["start_day"]
        == (_ANCHOR.date() - dt.timedelta(days=30)).isoformat()
    )
    assert totals["trigger"] == "ambient"
    assert len(by_day) >= _DAYS - 1
    assert [day["day"] for day in totals["days"]] == sorted(by_day)
    for day in totals["days"]:
        runs = by_day[day["day"]]
        assert day["investigations"] == len(runs)
        # No generated investigation ran a selector, and each recorded
        # estimates, so a share can use every one of them.
        assert day["share_investigations"] == len(runs)
        assert day["trajectories_scanned"] == sum(
            run["counters"]["trajectories_scanned"] for run in runs
        )
    # Every generated investigation is automatic.
    assert (
        mock_server._list_insights(served, {"daily_days": 31})["daily_totals"][
            "days"
        ]
        == totals["days"]
    )
    assert (
        mock_server._list_insights(
            served, {"daily_days": 31, "daily_trigger": "non_ambient"}
        )["daily_totals"]["days"]
        == []
    )
    # The days of the daily counters that judged a conversation are the same
    # days: the two calls describe one calendar.
    assert [
        row["day"]
        for row in served.sum_counters_by_day("", "", True)
        if int(row["trajectories_eval_passed"])
        + int(row["trajectories_eval_failed"])
        > 0
    ] == [day["day"] for day in totals["days"]]


def test_the_daily_figures_reproduce_the_lifetime_share(
    dataset, pin_clock
) -> None:
    """Summed over its days, an insight's numerators are its lifetime
    estimate, and over the days it lived through its share is the lifetime
    share with whole days for a window."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    counted = _list_counted_runs(dataset)

    page = mock_server._list_insights(
        served, {"daily_days": 92, "page_size": 100}
    )

    scanned = {
        day["day"]: day["trajectories_scanned"]
        for day in page["daily_totals"]["days"]
    }
    checked = 0
    for view in page["insights"]:
        mine = [
            o
            for o in dataset["occurrences"]
            if o["insight_id"] == view["insight_id"]
            and o["investigation_id"] in counted
        ]
        points = view["daily"]
        assert [point["day"] for point in points] == sorted(
            {counted[o["investigation_id"]]["window_end"][:10] for o in mine}
        )
        assert sum(point["trajectory_count"] for point in points) == sum(
            o["trajectory_count"] for o in mine
        )
        assert sum(point["investigations"] for point in points) == len(
            {o["investigation_id"] for o in mine}
        )
        if view["estimated_share"] is None:
            continue
        numerator = sum(
            point["estimated_trajectory_count"] or 0.0 for point in points
        )
        assert numerator == pytest.approx(view["estimated_trajectory_count"])
        lived = [
            day
            for day in scanned
            if points[0]["day"] <= day <= points[-1]["day"]
        ]
        by_day = numerator / sum(scanned[day] for day in lived)
        # The lifetime share starts at the first investigation that saw the
        # insight and ends at the last; whole days hold those and the other
        # investigations of the same two days, so the denominator can only
        # be larger.
        assert by_day <= view["estimated_share"] * (1 + 1e-9)
        assert by_day == pytest.approx(view["estimated_share"], rel=0.5)
        checked += 1
    assert checked > 3


def test_the_detail_carries_the_same_days_as_the_list(
    dataset, pin_clock
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    args = {"daily_days": 31, "daily_trigger": "ambient"}
    page = mock_server._list_insights(served, {**args, "page_size": 100})

    for view in page["insights"][:5]:
        detail = mock_server._get_insight(
            served, {**args, "insight_id": view["insight_id"]}
        )
        assert detail["daily_totals"] == page["daily_totals"]
        assert detail["insight"]["daily"] == view["daily"]


def test_without_daily_days_the_served_answers_have_no_days(served) -> None:
    """Null in the list and in the detail, as the agent answers; a trigger
    named without days is not read."""
    page = mock_server._list_insights(
        served, {"daily_days": 0, "daily_trigger": "not a class"}
    )
    detail = mock_server._get_insight(
        served, {"insight_id": page["insights"][0]["insight_id"]}
    )

    assert page["daily_totals"] is None
    assert {view["daily"] for view in page["insights"]} == {None}
    assert detail["daily_totals"] is None
    assert detail["insight"]["daily"] is None


def test_the_served_days_refuse_an_unknown_daily_trigger(served) -> None:
    from ambient_quality_agent.tools.orchestrator import insight_tools

    insight_id = served.insights[0]["insight_id"]
    for refused in (
        mock_server._list_insights(
            served, {"daily_days": 7, "daily_trigger": "manual"}
        ),
        mock_server._get_insight(
            served,
            {"insight_id": insight_id, "daily_days": 7, "daily_trigger": "x"},
        ),
    ):
        assert refused["error"].startswith("invalid daily_trigger ")
    assert mock_server.MAX_DAILY_DAYS == insight_tools.MAX_DAILY_DAYS


def test_the_served_range_ends_today_and_is_capped(
    served, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(
        mock_server,
        "_read_utc_clock",
        lambda: dt.datetime(2026, 12, 5, 23, 59, tzinfo=dt.UTC),
    )

    totals = mock_server._list_insights(served, {"daily_days": 5000})[
        "daily_totals"
    ]

    assert (totals["start_day"], totals["end_day"]) == (
        "2026-09-05",
        "2026-12-05",
    )
    # The dataset was generated for July: no investigation ended in the range.
    assert totals["days"] == []
    before = dt.datetime.now(tz=dt.UTC).date()
    monkeypatch.undo()
    assert mock_server._read_request_clock().date() >= before


def test_a_served_page_of_insights_far_past_the_end_is_empty(dataset) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    total = mock_server._list_insights(served, {})["total"]

    for args in (
        {"page": 10**20},
        {"page_token": mock_server._encode_page_token(10**30)},
    ):
        page = mock_server._list_insights(served, args)
        assert (page["insights"], page["total"], page["next_page_token"]) == (
            [],
            total,
            None,
        )
    assert (
        mock_server._decode_page_token(mock_server._encode_page_token(10**30))
        == mock_server.MAX_PAGE_OFFSET
    )
    assert mock_server.MAX_PAGE_OFFSET == paging.MAX_PAGE_OFFSET


def test_a_served_finding_with_empty_text_reads_as_no_text(dataset) -> None:
    raw = copy.deepcopy(dataset)
    occurrence = next(o for o in raw["occurrences"] if o["examples"])
    example = occurrence["examples"][0]
    example["finding"]["expected_behavior"] = ""
    example["finding"]["actual_behavior"] = ""
    trajectory_id = example["trajectory_id"]
    served = mock_server.Dataset(raw, settle_seconds=0)

    findings = mock_server._get_trajectory_bundle(
        served, {"trajectory_id": trajectory_id, "include_findings": True}
    )["trajectory_bundle"]["findings"]

    assert findings == _build_expected_findings(raw, trajectory_id)
    mine = next(
        f for f in findings if f["occurrence_id"] == occurrence["occurrence_id"]
    )
    assert (mine["expected_behavior"], mine["actual_behavior"]) == (None, None)


def test_the_served_first_sighting_is_in_utc(dataset) -> None:
    """A window stored with another offset still gives the UTC day."""
    raw = copy.deepcopy(dataset)
    insight_id = raw["occurrences"][0]["insight_id"]
    mine = [o for o in raw["occurrences"] if o["insight_id"] == insight_id]
    oldest = min(mine, key=lambda o: (o["created_at"], o["occurrence_id"]))
    run = next(
        r
        for r in raw["runs"]
        if r["investigation_id"] == oldest["investigation_id"]
    )
    moment = dt.datetime.fromisoformat(run["window_end"])
    run["window_end"] = moment.astimezone(
        dt.timezone(dt.timedelta(hours=14))
    ).isoformat()
    served = mock_server.Dataset(raw, settle_seconds=0)

    view = mock_server._get_insight(served, {"insight_id": insight_id})[
        "insight"
    ]

    assert run["window_end"][:10] != moment.date().isoformat()
    assert view["first_seen_at"] == moment.isoformat()
    assert view["first_seen_at"].endswith("+00:00")


def test_a_served_day_of_empty_counters_names_every_counter() -> None:
    """A day whose only investigation failed before it counted anything."""
    data = mock_server.Dataset(
        {
            "version": mock_server.DATASET_VERSION,
            "runs": [
                {
                    "investigation_id": "r1",
                    "status": "failed",
                    "created_at": "2026-07-01T06:00:10+00:00",
                    "window_end": "2026-07-01T06:00:00+00:00",
                    "counters": {},
                }
            ],
        },
        settle_seconds=0,
    )

    (day,) = data.sum_counters_by_day()

    assert day == {
        "day": "2026-07-01",
        "investigations": 1,
        "unmeasured": 1,
        "investigations_done": 0,
        "investigations_failed": 1,
        **dict.fromkeys(list_counter_names(), 0),
    }


@pytest.mark.parametrize("limit", [0, -2])
def test_a_served_page_of_no_rows_still_counts_every_match(
    dataset, limit: int
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)

    for offset in (0, 3, 10**6):
        assert served.list_recent_investigation_page(
            limit=limit, offset=offset
        ) == ([], len(dataset["runs"]))
    assert served.list_recent_investigation_page(["failed"], limit=limit) == (
        [],
        len([r for r in dataset["runs"] if r["status"] == "failed"]),
    )


def test_the_served_insight_page_size_is_not_a_boolean(served) -> None:
    listed = mock_server._list_insights(served, {"page_size": True})

    assert len(listed["insights"]) == min(
        listed["total"], mock_server.INSIGHTS_PAGE_SIZE
    )
    assert listed["total"] > 1


@pytest.mark.parametrize(
    "named",
    ["status", "has_root_cause", "order_by", "day", "daily_trigger"],
)
def test_the_served_insights_name_the_fault_the_agent_names(
    served, monkeypatch: pytest.MonkeyPatch, named: str
) -> None:
    """A request with several faults is refused for the same one by both: the
    named parameter and every one checked after it are wrong here."""
    from ambient_quality_agent.tools.orchestrator import insight_tools

    bad = {
        "status": "open",
        "has_root_cause": "maybe",
        "order_by": "size",
        "day": "yesterday",
        "daily_trigger": "manual",
    }
    order = list(bad)
    args = {
        "daily_days": 7,
        **{name: bad[name] for name in order[order.index(named) :]},
    }

    def refuse(state: Any) -> Any:
        raise AssertionError("a refused request reads nothing")

    monkeypatch.setattr(insight_tools, "reader_factory", refuse)

    demo = mock_server._list_insights(served, args)
    product = asyncio.run(
        insight_tools.list_insights(types.SimpleNamespace(state={}), **args)
    )

    assert demo == product
    assert f"invalid {named} " in demo["error"]


def test_the_served_page_size_is_not_a_boolean(dataset) -> None:
    """A boolean is no size, as the agent's route reads it."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)

    listed = mock_server._list_investigations(served, {"page_size": True})

    assert len(listed["investigations"]) == mock_server.LIST_LIMIT


def test_a_served_page_far_past_the_end_is_empty_with_the_true_total(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)

    for args in (
        {"page": 10**20},
        {"page_token": mock_server._encode_page_token(10**30)},
    ):
        assert mock_server._list_investigations(served, args) == {
            "investigations": [],
            "total": len(dataset["runs"]),
            "next_page_token": None,
        }


def test_the_served_detail_refuses_a_daily_trigger_before_an_unknown_insight(
    served,
) -> None:
    """The order the agent reports them in."""
    refused = mock_server._get_insight(
        served,
        {"insight_id": "nobody", "daily_days": 7, "daily_trigger": "x"},
    )

    assert refused["error"].startswith("invalid daily_trigger ")


def _build_edge_dataset(dataset: dict[str, Any]) -> dict[str, Any]:
    """Builds a dataset whose newest counted days hold the edge cases.

    The three newest investigations with a result become, from the newest:
    one that ran the stored selector of its effective configuration, one that
    ran a custom selector, and one whose evaluations all errored.

    Args:
        dataset: The generated dataset; left as it is.

    Returns:
        A copy with those three investigations changed.
    """
    raw = copy.deepcopy(dataset)
    counted = [
        run
        for run in raw["runs"]
        if run["investigation_id"] in _list_counted_runs(dataset)
    ]
    stored, custom, errored = counted[-1], counted[-2], counted[-3]
    stored["effective_config"] = {"investigation_selector_sql": "SELECT 1"}
    custom["custom_overrides"] = {"selector_sql": "SELECT 2"}
    counters = errored["counters"]
    counters["trajectories_eval_errored"] = (
        counters["trajectories_eval_passed"]
        + counters["trajectories_eval_failed"]
    )
    counters["trajectories_eval_passed"] = 0
    counters["trajectories_eval_failed"] = 0
    return raw


def test_the_served_days_follow_the_agents_rules_at_the_edges(
    dataset, pin_clock
) -> None:
    """A selector investigation counts as a result and feeds no share; an
    investigation whose evaluations all errored is no result. Held against
    the agent's own two predicates over the same records."""
    raw = _build_edge_dataset(dataset)
    served = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=0)
    records = [Investigation.model_validate(run) for run in raw["runs"]]
    expected: dict[str, dict[str, int]] = {}
    for record in records:
        if not is_counted_investigation(record, None):
            continue
        day = expected.setdefault(
            str(record.window_end)[:10],
            {"investigations": 0, "share_investigations": 0, "scanned": 0},
        )
        day["investigations"] += 1
        if is_share_investigation(record):
            day["share_investigations"] += 1
            day["scanned"] += record.counters.trajectories_scanned

    totals = mock_server._list_insights(served, {"daily_days": 92})[
        "daily_totals"
    ]["days"]

    assert {
        day["day"]: {
            "investigations": day["investigations"],
            "share_investigations": day["share_investigations"],
            "scanned": day["trajectories_scanned"],
        }
        for day in totals
    } == expected
    # The three edited investigations are the reason the two counts differ.
    assert sum(day["investigations"] for day in totals) == (
        len(_list_counted_runs(dataset)) - 1
    )
    assert (
        sum(
            day["investigations"] - day["share_investigations"]
            for day in totals
        )
        == 2
    )


def test_a_selector_investigation_gives_a_served_day_without_an_estimate(
    dataset, pin_clock
) -> None:
    """Every insight's days, held against the agent's two predicates over the
    same records: a selector investigation's conversations are counted and
    its estimate is not."""
    raw = _build_edge_dataset(dataset)
    served = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=0)
    records = {
        run["investigation_id"]: Investigation.model_validate(run)
        for run in raw["runs"]
    }
    expected: dict[str, dict[str, dict[str, Any]]] = {}
    for occurrence in raw["occurrences"]:
        record = records[occurrence["investigation_id"]]
        if not is_counted_investigation(record, None):
            continue
        point = expected.setdefault(occurrence["insight_id"], {}).setdefault(
            str(record.window_end)[:10],
            {"trajectory_count": 0, "estimate": None, "seen": set()},
        )
        point["trajectory_count"] += occurrence["trajectory_count"]
        point["seen"].add(occurrence["investigation_id"])
        estimate = occurrence["estimated_trajectory_count"]
        if is_share_investigation(record) and estimate is not None:
            point["estimate"] = (point["estimate"] or 0.0) + estimate

    page = mock_server._list_insights(
        served, {"daily_days": 92, "page_size": 100}
    )

    without_estimate = 0
    for view in page["insights"]:
        days = expected.get(view["insight_id"], {})
        assert [p["day"] for p in view["daily"]] == sorted(days)
        for point in view["daily"]:
            want = days[point["day"]]
            assert point["trajectory_count"] == want["trajectory_count"]
            assert point["investigations"] == len(want["seen"])
            assert point["estimated_trajectory_count"] == pytest.approx(
                want["estimate"]
            )
            without_estimate += point["estimated_trajectory_count"] is None
    # A selector investigation saw an insight no share investigation saw
    # that day: its conversations are there, an estimate is not.
    assert without_estimate


def test_a_merged_insight_counts_for_its_target_in_the_served_figures(
    dataset, pin_clock
) -> None:
    """In the per-day figures and in the counts inside one investigation."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    by_run: dict[str, set[str]] = {}
    for occurrence in dataset["occurrences"]:
        by_run.setdefault(occurrence["investigation_id"], set()).add(
            occurrence["insight_id"]
        )
    investigation_id, (duplicate, target, *_) = next(
        (key, sorted(ids)) for key, ids in by_run.items() if len(ids) > 1
    )
    args = {"daily_days": 92, "page_size": 100}
    before = {
        view["insight_id"]: view
        for view in mock_server._list_insights(
            served, {**args, "investigation_id": investigation_id}
        )["insights"]
    }
    assert mock_server._merge_insight(
        served, {"insight_id": duplicate, "target_insight_id": target}
    ) == {"merged": True}

    after = {
        view["insight_id"]: view
        for view in mock_server._list_insights(
            served, {**args, "investigation_id": investigation_id}
        )["insights"]
    }

    assert duplicate not in after
    merged = after[target]
    for key in ("occurrence_count", "trajectory_count", "finding_count"):
        assert merged["in_investigation"][key] == (
            before[target]["in_investigation"][key]
            + before[duplicate]["in_investigation"][key]
        ), key
    assert sum(p["trajectory_count"] for p in merged["daily"]) == sum(
        p["trajectory_count"]
        for view in (before[target], before[duplicate])
        for p in view["daily"]
    )
    assert {p["day"] for p in merged["daily"]} == {
        p["day"]
        for view in (before[target], before[duplicate])
        for p in view["daily"]
    }
    # The duplicate reads as nothing of its own, as the agent answers it.
    gone = mock_server._get_insight(
        served, {"insight_id": duplicate, "daily_days": 92}
    )["insight"]
    assert gone["daily"] == []
    assert gone["occurrence_count"] == 0


def test_a_served_occurrence_without_listed_conversations_falls_back_to_its_count(
    dataset,
) -> None:
    """History stored before the ids were kept has the count and no list."""
    raw = copy.deepcopy(dataset)
    occurrence = max(raw["occurrences"], key=lambda o: o["trajectory_count"])
    counted = occurrence["trajectory_count"]
    occurrence["trajectory_ids"] = []
    served = mock_server.Dataset(raw, settle_seconds=0)
    siblings = [
        o
        for o in raw["occurrences"]
        if o["insight_id"] == occurrence["insight_id"]
        and o["investigation_id"] == occurrence["investigation_id"]
    ]

    views = mock_server._list_insights(
        served,
        {"investigation_id": occurrence["investigation_id"], "page_size": 100},
    )["insights"]

    view = next(v for v in views if v["insight_id"] == occurrence["insight_id"])
    assert counted > 0
    assert view["in_investigation"]["trajectory_count"] == sum(
        o["trajectory_count"] for o in siblings
    )


def _pool_pass_rates(
    dataset: dict[str, Any],
) -> dict[tuple[str, str], tuple[float, float, int]]:
    """Pools the generated pass rates by period and by how the window was read.

    Args:
        dataset: The generated dataset.

    Returns:
        For each (period, kind) with a finished investigation, where the
        period is ``baseline`` or ``incident`` and the kind ``full`` for a
        window read whole and ``sampled`` for a larger one: the estimated pass
        rate, the sample's pass rate, and the number of windows.
    """
    incident_days_ago = dataset["scenario"]["incident_days_ago"]
    sums: dict[tuple[str, str], list[int]] = {}
    for run in dataset["runs"]:
        if run["status"] != "done":
            continue
        counters = run["counters"]
        days_ago = (
            _ANCHOR - dt.datetime.fromisoformat(run["window_end"])
        ).total_seconds() / 86400
        key = (
            "incident" if days_ago <= incident_days_ago else "baseline",
            "sampled"
            if counters["trajectories_scanned"] > run["budget_per_metric"]
            else "full",
        )
        pooled = sums.setdefault(key, [0, 0, 0, 0, 0])
        pooled[0] += counters["estimated_trajectories_eval_passed"]
        pooled[1] += counters["estimated_trajectories_eval_failed"]
        pooled[2] += counters["trajectories_eval_passed"]
        pooled[3] += counters["trajectories_eval_failed"]
        pooled[4] += 1
    return {
        key: (
            pooled[0] / (pooled[0] + pooled[1]),
            pooled[2] / (pooled[2] + pooled[3]),
            pooled[4],
        )
        for key, pooled in sums.items()
    }


def test_the_estimated_pass_rate_does_not_depend_on_how_a_window_was_read(
    dataset,
) -> None:
    """The estimate describes all traffic of a window, so the windows of one
    period agree on it whether they were read whole or sampled. Within noise:
    each window's own rate is drawn within a fifth of the period's, and the
    incident has only a few windows of each kind."""
    rates = _pool_pass_rates(dataset)

    assert set(rates) == {
        (period, kind)
        for period in ("baseline", "incident")
        for kind in ("full", "sampled")
    }
    for period, noise in (("baseline", 0.03), ("incident", 0.08)):
        full, _, full_windows = rates[(period, "full")]
        sampled, _, sampled_windows = rates[(period, "sampled")]
        assert full_windows >= 3 and sampled_windows >= 3
        assert sampled == pytest.approx(full, abs=noise), period
    # The incident is plain in both kinds, and by about the same amount.
    for kind in ("full", "sampled"):
        assert (
            rates[("baseline", kind)][0] - rates[("incident", kind)][0] > 0.12
        )


def test_a_sampled_window_fails_more_often_in_its_sample_than_in_its_estimate(
    dataset,
) -> None:
    """Sampling favors risky conversations, so the sample of a part of a
    window holds more failing ones than the window does; a window read whole
    is its own sample."""
    rates = _pool_pass_rates(dataset)

    for period in ("baseline", "incident"):
        estimated, sample, _ = rates[(period, "sampled")]
        assert sample < estimated - 0.02, period
        estimated, sample, _ = rates[(period, "full")]
        assert sample == pytest.approx(estimated, abs=0.01), period


def test_the_estimates_follow_the_agents_rule_for_what_a_conversation_stands_for() -> (
    None
):
    """Each evaluated conversation counts one over its chance of being picked,
    scaled so the counts sum to the window: the generator's weight divided
    out, by the agent's own function."""
    weight = 2.0
    passed, failed, errored, scanned = 240, 60, 5, 4000
    samplings = {
        f"case-{n}": SamplingRecord(
            inclusion_probability=0.05 * (weight if n < failed else 1.0),
            weight=1.0,
        )
        for n in range(passed + failed + errored)
    }
    represented = compute_trajectories_represented(samplings, scanned)
    expected_failed = sum(represented[f"case-{n}"] for n in range(failed))
    expected_passed = sum(
        represented[f"case-{n}"] for n in range(failed, failed + passed)
    )

    estimates = mock_data._build_sampling_counters(
        scanned, passed, failed, errored, weight
    )

    assert estimates["estimated_trajectories_eval_failed"] == round(
        expected_failed
    )
    assert estimates["estimated_trajectories_eval_passed"] == round(
        expected_passed
    )
    assert sum(represented.values()) == pytest.approx(scanned)


def test_one_failure_rate_gives_one_estimate_at_any_sampling_fraction() -> None:
    """The same traffic, read whole and sampled down to a tenth: the samples
    differ, the estimates do not."""
    estimated: dict[str, float] = {}
    sample: dict[str, float] = {}
    for name, scanned in (("full", 20_000), ("sampled", 200_000)):
        counters, _ = mock_data._build_funnel_counters(
            random.Random(5),
            scanned=scanned,
            cap=20_000,
            metric_count=3,
            failure_rate=0.3,
            drop_rate=0.0,
            eval_error_rate=0.01,
            clustering_broke=False,
        )
        estimated[name] = counters.estimated_trajectories_eval_failed / (
            counters.estimated_trajectories_eval_passed
            + counters.estimated_trajectories_eval_failed
        )
        sample[name] = counters.trajectories_eval_failed / (
            counters.trajectories_eval_passed
            + counters.trajectories_eval_failed
        )
        # The estimates describe the whole window.
        assert (
            counters.estimated_trajectories_eval_passed
            + counters.estimated_trajectories_eval_failed
        ) == pytest.approx(scanned * 0.99, rel=0.01)

    assert estimated["full"] == pytest.approx(0.3, abs=0.01)
    assert estimated["sampled"] == pytest.approx(0.3, abs=0.01)
    assert sample["full"] == pytest.approx(0.3, abs=0.01)
    assert sample["sampled"] == pytest.approx(0.46, abs=0.02)


def test_a_sweep_that_stopped_early_estimates_what_any_other_does() -> None:
    """The conversations it did not read are in no count, so what it did
    evaluate passes and fails in the same shares, and its estimate for the
    window is the one a sweep that read its whole sample gives."""
    rates: dict[bool, tuple[float, float]] = {}
    for truncated in (False, True):
        counters, _ = mock_data._build_funnel_counters(
            random.Random(5),
            scanned=200_000,
            cap=30_000,
            metric_count=3,
            failure_rate=0.3,
            drop_rate=0.02,
            eval_error_rate=0.01,
            clustering_broke=False,
            memory_truncated=truncated,
        )
        assert (counters.trajectories_unread > 0) is truncated
        # The funnel relations hold with the unread part in the sample.
        assert (
            counters.trajectories_ingested
            + counters.trajectories_ingested_partial
            + counters.trajectories_ingested_failed
            + counters.trajectories_unread
            == 30_000
        )
        assert (
            counters.trajectories_evaluated
            == counters.trajectories_ingested
            + counters.trajectories_ingested_partial
            == counters.trajectories_eval_passed
            + counters.trajectories_eval_failed
            + counters.trajectories_eval_errored
        )
        rates[truncated] = (
            counters.estimated_trajectories_eval_failed
            / (
                counters.estimated_trajectories_eval_passed
                + counters.estimated_trajectories_eval_failed
            ),
            counters.trajectories_eval_failed
            / (
                counters.trajectories_eval_passed
                + counters.trajectories_eval_failed
            ),
        )

    assert rates[True][0] == pytest.approx(0.3, abs=0.01)
    assert rates[True][0] == pytest.approx(rates[False][0], abs=0.01)
    assert rates[True][1] == pytest.approx(rates[False][1], abs=0.01)


def test_the_generated_sweep_that_stopped_early_estimates_as_its_neighbors(
    dataset,
) -> None:
    done = [run for run in dataset["runs"] if run["status"] == "done"]
    (position,) = [
        n
        for n, run in enumerate(done)
        if run["counters"]["trajectories_unread"] > 0
    ]

    def estimate(run: dict[str, Any]) -> float:
        counters = run["counters"]
        passed = counters["estimated_trajectories_eval_passed"]
        return passed / (
            passed + counters["estimated_trajectories_eval_failed"]
        )

    neighbors = [
        estimate(run)
        for run in done[position - 3 : position + 3]
        if run is not done[position]
    ]
    # Inside the range of the investigations around it, give or take the
    # jitter of one window; it was 15 to 20 points under them.
    assert (
        min(neighbors) - 0.08
        <= estimate(done[position])
        <= (max(neighbors) + 0.08)
    )


@pytest.mark.parametrize(
    ("failure_rate", "fraction", "weight"),
    [
        (0.3, 1.0, 1.0),
        (0.3, 0.1, 2.0),
        (0.3, 0.3, 2.0),
        # Near the whole window a failing conversation cannot be picked with
        # a probability above 1, so the weight comes down.
        (0.3, 0.9, 0.7 / 0.6),
        (0.3, 0.65, 2.0),
        (0.0, 0.5, 2.0),
        (1.0, 0.5, 1.0),
    ],
)
def test_the_risk_weight_falls_to_one_as_the_sample_nears_the_window(
    failure_rate: float, fraction: float, weight: float
) -> None:
    got = mock_data._compute_risk_weight(failure_rate, fraction)

    assert got == pytest.approx(weight)
    # No conversation is picked with a probability above 1.
    picked_passing = fraction / (got * failure_rate + 1 - failure_rate)
    assert got * picked_passing <= 1 + 1e-9


@pytest.mark.parametrize(
    ("runs_per_day", "cron", "hours"),
    [
        (1, "0 0 * * *", [0]),
        (2, "0 */12 * * *", [0, 12]),
        (3, "0 */8 * * *", [0, 8, 16]),
        (4, "0 */6 * * *", [0, 6, 12, 18]),
        (8, "0 */3 * * *", [0, 3, 6, 9, 12, 15, 18, 21]),
        (24, "0 * * * *", list(range(24))),
    ],
)
def test_the_generated_schedule_is_the_grid_of_the_generated_investigations(
    runs_per_day: int, cron: str, hours: list[int]
) -> None:
    """A schedule of one investigation a day beside four a day in the table
    would leave a reader asking which of the two is wrong."""
    scenario = mock_data.Scenario(
        days=3, runs_per_day=runs_per_day, seed=3, anchor=_ANCHOR
    )
    generated = mock_data.build_dataset(scenario, mock_data.load_mock_config())
    served = mock_server.Dataset(generated, settle_seconds=0)

    ends = [
        dt.datetime.fromisoformat(run["window_end"])
        for run in generated["runs"]
    ]

    assert generated["investigation_schedule"] == cron
    assert len(ends) == 3 * runs_per_day
    # Every investigation ended on a time the cron fires at, and each time of
    # the day is used.
    assert {(end.minute, end.second) for end in ends} == {(0, 0)}
    assert sorted({end.hour for end in ends}) == hours
    assert {
        (later - earlier).total_seconds()
        for earlier, later in itertools.pairwise(ends)
    } == {86400 / runs_per_day}
    # What the configuration, the list of agents and the health check show.
    assert served.investigation_schedule == cron
    assert (
        mock_server._list_agents(served)["agents"][0]["investigation_schedule"]
        == cron
    )
    assert mock_server._get_ambient_health(served)["schedule"] == cron
    assert len(cron.split()) == 5


@pytest.mark.parametrize(
    ("runs_per_day", "cron"),
    [(48, "*/30 * * * *"), (96, "*/15 * * * *"), (1440, "* * * * *")],
)
def test_a_schedule_of_minutes_is_a_cron_of_minutes(
    runs_per_day: int, cron: str
) -> None:
    assert mock_data.build_investigation_schedule(runs_per_day) == cron


@pytest.mark.parametrize("runs_per_day", [0, 5, 7, 10, 16, 1000])
def test_a_count_no_cron_fires_evenly_is_refused(runs_per_day: int) -> None:
    """Five a day is every 4 h 48 min, which no cron expression says; a
    schedule that only resembles the data is the fault being avoided."""
    with pytest.raises(ValueError, match="no cron expression"):
        mock_data.build_investigation_schedule(runs_per_day)


def test_a_dataset_without_an_investigation_totals_every_counter() -> None:
    """The agent's stores name every counter, at zero, for an agent that has
    not been investigated yet; so does the demo."""
    bare = {"runs": [], "insights": [], "version": mock_server.DATASET_VERSION}
    data = mock_server.Dataset(bare)

    totals, covered = data.sum_counters()
    answer = mock_server._get_investigation_stats(data, {})

    assert totals == {
        "investigations": 0,
        **dict.fromkeys(list_counter_names(), 0),
    }
    assert covered == {"start": None, "end": None}
    assert answer["stats"] == totals
    assert mock_server.COUNTER_NAMES == list_counter_names()


@pytest.mark.parametrize(
    "overrides",
    [
        {"review_focus": "refunds"},
        {"session_review_focus": "refunds"},
        {"selector_sql": "SELECT 1"},
    ],
)
def test_a_custom_investigation_is_one_under_either_name_of_its_focus(
    dataset, overrides: dict[str, str]
) -> None:
    """The review focus is stored under another name than it is read by. A
    custom investigation runs its own selector or none, whatever the stored
    selector of the attachment says, as the agent's share rule decides it."""
    raw = copy.deepcopy(dataset)
    run = next(r for r in raw["runs"] if r["status"] == "done")
    run["custom_overrides"] = overrides
    run["effective_config"] = {"investigation_selector_sql": "SELECT stored"}
    served = mock_server.Dataset(raw, settle_seconds=0)

    counted = run["investigation_id"] in mock_server._list_share_windows(served)

    assert counted is is_share_investigation(Investigation.model_validate(run))
    assert counted is ("selector_sql" not in overrides)


@pytest.mark.parametrize("value", [None, "", 5, 12.5, True, ["2026"], {"a": 1}])
def test_a_value_that_is_no_time_parses_to_nothing(value: Any) -> None:
    from ambient_quality_agent.tools.investigations import ongoing

    assert mock_server._parse_instant(value) is None
    assert ongoing.parse_instant(value) is None


def test_a_file_of_an_older_layout_is_refused(dataset) -> None:
    """A file written before the generator stored its schedule would be served
    with the default one beside its own grid, and could not be continued."""
    older = {**dataset, "version": mock_server.DATASET_VERSION - 1}

    with pytest.raises(ValueError, match="regenerate it") as refused:
        mock_server.Dataset(older)

    assert "dataset version 5 != 6" in str(refused.value)
    assert mock_data.DATASET_VERSION == mock_server.DATASET_VERSION == 6
    assert dataset["version"] == 6


def test_an_investigation_started_here_has_one_clock(
    dataset, pin_clock
) -> None:
    """Created when its window ends, not months after it."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=40)

    run = mock_server._schedule_investigation(served)

    assert run["created_at"] == run["window_end"] == _ANCHOR.isoformat()
    assert served.settle_due() == 0
    assert served.settle_due(_ANCHOR + dt.timedelta(seconds=41)) == 1
    record = served.get_stored_investigation(run["investigation_id"])
    assert (
        record["finished_at"]
        == (_ANCHOR + dt.timedelta(seconds=41)).isoformat()
    )


def test_a_dataset_that_names_no_schedule_has_the_default() -> None:
    bare = {"runs": [], "insights": [], "version": mock_server.DATASET_VERSION}

    assert (
        mock_server.Dataset(bare).investigation_schedule
        == mock_server.DEFAULT_INVESTIGATION_SCHEDULE
    )


def test_occurrence_counts_match_the_occurrence_rows(dataset) -> None:
    rows = collections.Counter(o["insight_id"] for o in dataset["occurrences"])
    for insight in dataset["insights"]:
        assert insight["occurrence_count"] == rows[insight["insight_id"]]


# --------------------------------------------------------------------------- #
# The scenario is worth drawing                                                #
# --------------------------------------------------------------------------- #
# A fixture that only holds healthy, finished, recurring runs would let a
# dashboard ship with no rendering for anything else. These assert that the
# cases the UI has code for are actually present.


def test_every_run_status_the_dashboard_renders_is_present(dataset) -> None:
    statuses = {run["status"] for run in dataset["runs"]}
    assert {"done", "running", "failed", "skipped"} <= statuses


def test_every_insight_lifecycle_state_is_present(dataset) -> None:
    statuses = {i["status"] for i in dataset["insights"]}
    assert {s.value for s in InsightStatus} == statuses


def test_a_resolved_insight_carries_the_date_it_was_resolved(dataset) -> None:
    """The fixture records the resolution rather than leaving it to be
    estimated, so the dashboard's resolved series is drawn from the same field
    a deployment now writes."""
    resolved = [i for i in dataset["insights"] if i["status"] == "RESOLVED"]
    assert resolved

    for insight in resolved:
        assert insight["resolved_at"], insight["insight_id"]
        # Resolution follows the last sighting; the two are separate facts, and
        # conflating them is what the column exists to stop.
        assert insight["resolved_at"] > insight["updated_at"]

    # An open issue has no resolution date, so null means "not resolved" here
    # rather than "not recorded".
    for insight in dataset["insights"]:
        if insight["status"] != "RESOLVED":
            assert insight["resolved_at"] is None


def test_the_incident_lifts_the_failure_rate(dataset) -> None:
    """The seeded regression has to be visible as a rate, not just a wiggle."""
    incident_start = _ANCHOR - dt.timedelta(days=3)
    before: list[tuple[int, int]] = []
    during: list[tuple[int, int]] = []
    for run in dataset["runs"]:
        c = run["counters"]
        if not c["trajectories_evaluated"]:
            continue
        bucket = (
            during
            if dt.datetime.fromisoformat(run["window_end"]) >= incident_start
            else before
        )
        bucket.append(
            (c["trajectories_eval_failed"], c["trajectories_evaluated"])
        )

    def rate(rows: list[tuple[int, int]]) -> float:
        return sum(f for f, _ in rows) / sum(e for _, e in rows)

    assert before and during
    assert rate(during) > 2 * rate(before)


def test_a_failed_run_carries_an_error_and_no_counters(dataset) -> None:
    failed = [r for r in dataset["runs"] if r["status"] == "failed"]
    assert failed
    for run in failed:
        assert run["error"]
        assert not any(run["counters"].values())


def test_a_deployment_with_no_telemetry_only_ever_fails() -> None:
    """`--no-telemetry`: the state a customer meets AQuA in.

    Nothing has been exported, so every sweep fails its first BigQuery read and
    none reaches a stage that could produce a finding. The dashboard reads those
    failures as an empty deployment rather than a broken one, and this is the
    only fixture that puts it in that state.
    """
    built = mock_data.build_dataset(
        mock_data.Scenario(days=3, runs_per_day=2, no_telemetry=True),
        mock_data.load_mock_config(),
    )

    runs = built["runs"]
    assert runs
    assert {r["status"] for r in runs} == {"failed"}
    for run in runs:
        assert run["error"] == mock_data._NO_TELEMETRY_ERROR
        assert not any(run["counters"].values())
    assert built["insights"] == []
    assert built["occurrences"] == []


def test_the_no_telemetry_error_is_the_one_the_dashboard_classifies() -> None:
    """Pins the fixture to `MISSING_COLUMN_RE` in `ui/web/src/app/lib/failure.ts`.

    The dashboard decides a failure is an empty deployment by matching this
    text. Reworded here, the fixture would still look plausible while no longer
    exercising the reading it exists to check.
    """
    assert re.search(
        r"field name (\w+) does not exist in struct<",
        mock_data._NO_TELEMETRY_ERROR,
        re.IGNORECASE,
    )


def test_generation_is_deterministic_for_a_seed() -> None:
    scenario = mock_data.Scenario(
        days=3, runs_per_day=2, seed=3, anchor=_ANCHOR
    )
    first = mock_data.build_dataset(scenario, mock_data.load_mock_config())
    second = mock_data.build_dataset(scenario, mock_data.load_mock_config())
    # `generated_at` is wall-clock by design; everything else has to repeat.
    for payload in (first, second):
        payload.pop("generated_at")
    assert first == second


# --------------------------------------------------------------------------- #
# The served surface behaves like the real store                               #
# --------------------------------------------------------------------------- #


def test_every_limit_the_mock_copies_matches_the_agent() -> None:
    """The mock restates the agent's paging constants rather than importing
    them, so it can stay a plain JSON server. Nothing but this holds the copies
    level -- and a mock that pages differently from production hides the paging
    bugs it exists to surface.
    """
    from ambient_quality_agent.tools.investigations.store import (
        DEFAULT_LIST_LIMIT,
    )
    from ambient_quality_agent.tools.orchestrator import insight_tools

    assert mock_server.LIST_LIMIT == DEFAULT_LIST_LIMIT
    assert mock_server.INSIGHTS_PAGE_SIZE == insight_tools.INSIGHTS_PAGE_SIZE
    assert (
        mock_server.MAX_INSIGHTS_PAGE_SIZE
        == insight_tools.MAX_INSIGHTS_PAGE_SIZE
    )
    assert (
        mock_server.OCCURRENCES_PAGE_SIZE == insight_tools.OCCURRENCES_PAGE_SIZE
    )


def test_the_orders_the_mock_copies_match_the_reader() -> None:
    """The same hand-copy problem as the statuses below: an order the reader
    grows and this forgets comes back "invalid order_by" from the mock, for a
    ranking production serves."""
    from ambient_quality_agent.tools.insights.reader import InsightOrder

    assert set(mock_server.INSIGHT_ORDERS) == {o.value for o in InsightOrder}


def test_the_list_is_capped_like_list_recent(dataset) -> None:
    from ambient_quality_agent.tools.investigations.store import (
        DEFAULT_LIST_LIMIT,
    )

    assert mock_server.LIST_LIMIT == DEFAULT_LIST_LIMIT
    big = mock_server.Dataset(
        {**dataset, "runs": dataset["runs"] * 3}  # more runs than the cap
    )
    runs = big.list_recent_investigations()
    assert len(runs) == DEFAULT_LIST_LIMIT
    # Oldest first, the order `list_recent` returns.
    assert [r["created_at"] for r in runs] == sorted(
        r["created_at"] for r in runs
    )


def test_the_list_view_carries_no_events(served) -> None:
    assert all(
        run["events"] == [] for run in served.list_recent_investigations()
    )


def test_the_detail_view_carries_events(served) -> None:
    with_events = [
        run for run in served.runs if run["status"] in ("done", "running")
    ]
    assert with_events
    assert served.get_stored_investigation(with_events[-1]["investigation_id"])[
        "events"
    ]


def test_only_a_running_sweep_says_how_far_it_got(dataset) -> None:
    """The fixture's running sweep carries the stage row the dashboard shows
    beside it. A sweep this server schedules starts without its template's,
    and one it finishes ends without one, as a deployed agent's do."""
    # Its own copy: scheduling appends to the dataset, and `served` is shared.
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)

    staged = [
        run
        for run in served.list_recent_investigations()
        if run.get("progress")
    ]
    assert [run["status"] for run in staged] == ["running"]
    assert staged[0]["progress"]["stage"] == "Multi-turn evaluation"
    assert staged[0]["progress"]["evaluated"] == 0
    assert mock_server._schedule_investigation(served)["progress"] is None
    assert (
        mock_server._build_finished_run_fields(served.runs)["progress"] is None
    )


def test_insight_pages_are_opaque_and_round_trip(served) -> None:
    page = mock_server._list_insights(served, {})
    assert page["total"] == len(served.insights)
    assert len(page["insights"]) <= mock_server.INSIGHTS_PAGE_SIZE


def test_the_insight_list_serves_the_page_size_asked_for(served) -> None:
    page = mock_server._list_insights(served, {"page_size": 10})

    assert len(page["insights"]) == 10
    assert page["total"] == len(served.insights)
    assert page["next_page_token"]


def test_the_insight_list_pages_a_ranking_of_every_match(served) -> None:
    """Walking the pages yields the whole list in impact order, once each.

    The dashboard reads one page at a time, so a server that ranked inside the
    page would hand it a first page that is not the top of anything.
    """
    seen: list[dict] = []
    token = ""
    while True:
        page = mock_server._list_insights(
            served, {"order_by": "impact", "page_size": 10, "page_token": token}
        )
        seen.extend(page["insights"])
        token = page["next_page_token"]
        if not token:
            break

    assert len(seen) == len(served.list_visible_insights())
    assert len({i["insight_id"] for i in seen}) == len(seen)
    # `reader.compute_impact`: estimated conversations, or reviewed ones for an
    # occurrence without an estimate.
    impact = [
        sum(
            o["trajectory_count"]
            if o.get("estimated_trajectory_count") is None
            else o["estimated_trajectory_count"]
            for o in served.list_occurrences(i["insight_id"])
        )
        for i in seen
    ]
    assert impact == sorted(impact, reverse=True)


def test_the_insight_list_serves_a_page_by_number(served) -> None:
    """Page 2 by number is the page the first page's token leads to."""
    args = {"order_by": "impact", "page_size": 10}
    first = mock_server._list_insights(served, args)
    by_token = mock_server._list_insights(
        served, {**args, "page_token": first["next_page_token"]}
    )

    by_number = mock_server._list_insights(served, {**args, "page": 2})

    assert by_number["insights"] == by_token["insights"]
    assert by_number["insights"] != first["insights"]


def test_the_insight_list_refuses_an_order_it_does_not_have(served) -> None:
    page = mock_server._list_insights(served, {"order_by": "loudest"})

    assert "invalid order_by" in page["error"]


def test_occurrence_paging_matches_the_tool(served) -> None:
    insight = max(served.insights, key=lambda i: i["occurrence_count"])
    # A fixture whose deepest insight fits on one page would pass the paging
    # assertions below without ever paging.
    assert insight["occurrence_count"] > mock_server.OCCURRENCES_PAGE_SIZE
    first = mock_server._get_insight(
        served, {"insight_id": insight["insight_id"]}
    )
    assert len(first["occurrences"]) == mock_server.OCCURRENCES_PAGE_SIZE
    assert first["next_page_token"]
    second = mock_server._get_insight(
        served,
        {
            "insight_id": insight["insight_id"],
            "page_token": first["next_page_token"],
        },
    )
    seen = {o["occurrence_id"] for o in first["occurrences"]}
    assert not seen & {o["occurrence_id"] for o in second["occurrences"]}


def test_traces_are_opt_out(served) -> None:
    # The default has to match `insight_tools.get_insight`, which the container
    # route calls: a caller that omits the argument gets traces from both.
    insight = served.insights[0]["insight_id"]
    by_default = mock_server._get_insight(served, {"insight_id": insight})
    declined = mock_server._get_insight(
        served, {"insight_id": insight, "include_traces": False}
    )
    assert any(
        example["turns"]
        for occurrence in by_default["occurrences"]
        for example in occurrence["examples"]
    )
    assert all(
        not example["turns"]
        for occurrence in declined["occurrences"]
        for example in occurrence["examples"]
    )


def test_a_sighting_resolves_its_conversations_with_links(served) -> None:
    """The demo has to show the relation production has. Without these the
    panel renders plain chips and the trace links look unimplemented."""
    insight = served.insights[0]["insight_id"]
    detail = mock_server._get_insight(served, {"insight_id": insight})

    occurrence = next(
        o for o in detail["occurrences"] if o.get("trajectory_ids")
    )
    assert [
        t["trajectory_id"] for t in occurrence["investigation_trajectories"]
    ] == occurrence["trajectory_ids"]
    # Which conversation has a trace to open follows from the investigation
    # and the id, not from its place in the list.
    assert any(
        t["console_url"]
        for o in detail["occurrences"]
        for t in o["investigation_trajectories"]
    )


def test_some_conversations_have_no_trace_to_open(served) -> None:
    """A `big_query` trajectory carries no trace ids, and the panel must render
    it as text. A mock where every chip links would hide that path."""
    insight = served.insights[0]["insight_id"]
    detail = mock_server._get_insight(served, {"insight_id": insight})

    wide = next(
        o
        for o in detail["occurrences"]
        if len(o.get("trajectory_ids") or []) >= 3
    )
    assert any(not t["console_url"] for t in wide["investigation_trajectories"])


def test_the_links_are_opt_out_independently_of_the_traces(served) -> None:
    """The mock has to answer `include_trajectories` the way the engine does,
    or the dashboard's own request shape goes untested until deployment."""
    insight = served.insights[0]["insight_id"]
    linked = mock_server._get_insight(
        served,
        {
            "insight_id": insight,
            "include_traces": False,
            "include_trajectories": True,
        },
    )
    declined = mock_server._get_insight(
        served, {"insight_id": insight, "include_trajectories": False}
    )

    assert any(
        o.get("investigation_trajectories") for o in linked["occurrences"]
    )
    assert all(
        not example["turns"]
        for occurrence in linked["occurrences"]
        for example in occurrence["examples"]
    )
    assert all(
        "investigation_trajectories" not in o for o in declined["occurrences"]
    )


def test_unknown_ids_report_the_same_errors_the_tools_do(served) -> None:
    assert (
        "No investigation found with id"
        in mock_server._get_investigation(served, "nope")["error"]
    )
    assert (
        "No insight found with id"
        in mock_server._get_insight(served, {"insight_id": "nope"})["error"]
    )
    assert (
        "insight_id is required"
        in mock_server._get_insight(served, {})["error"]
    )


def test_scheduling_appends_a_pending_run(served) -> None:
    before = len(served.runs)
    run = mock_server._schedule_investigation(served)
    assert run["status"] == "pending"
    assert run["investigation_id"]
    assert not any(run["counters"].values())
    assert len(served.runs) == before + 1
    # It has to be shaped like every other investigation, or the list breaks on it.
    Investigation.model_validate(run)


def test_a_scheduled_run_finishes_once_its_delay_is_up(
    dataset, pin_clock
) -> None:
    """The dashboard keeps ▶ Run investigation disabled while a sweep is in
    flight, so a mock that never finished one would demo a dead button."""
    served = mock_server.Dataset(dataset, settle_seconds=40)
    run = mock_server._schedule_investigation(served)
    assert served.settle_due() == 0
    assert (
        served.get_stored_investigation(run["investigation_id"])["status"]
        == "pending"
    )

    settled = served.settle_due(_ANCHOR + dt.timedelta(seconds=41))
    assert settled == 1
    record = served.get_stored_investigation(run["investigation_id"])
    assert record["status"] == "done"
    assert record["finished_at"]
    # It finishes with results: a sweep that completed with every counter at
    # zero reads as broken rather than as done.
    assert any(record["counters"].values())
    Investigation.model_validate(record)
    # Nothing is owed twice.
    assert served.settle_due(_ANCHOR + dt.timedelta(hours=1)) == 0


@pytest.fixture
def pin_clock(monkeypatch: pytest.MonkeyPatch) -> None:
    """Pins the server's clock to the moment the dataset was generated for,
    so the look-back of an investigation started here covers the dataset."""
    monkeypatch.setattr(mock_server, "_read_utc_clock", lambda: _ANCHOR)


def _start_and_finish(served: Any) -> dict[str, Any]:
    """Starts an investigation from the dashboard and settles it.

    Args:
        served: A dataset served with a settle delay.

    Returns:
        The finished investigation.
    """
    run = mock_server._schedule_investigation(served)
    served.settle_due(dt.datetime.now(tz=dt.UTC) + dt.timedelta(days=1))
    return served.get_stored_investigation(run["investigation_id"])


def test_an_investigation_started_here_reads_the_whole_look_back(
    dataset, pin_clock
) -> None:
    """As the agent does for an investigation a person starts: the days of
    `data_lookback_window` up to now, not one interval of the schedule."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=40)
    days = dataset["config"]["data_lookback_window"]

    run = mock_server._schedule_investigation(served)

    assert days == mock_server.DEFAULT_LOOKBACK_DAYS == 7
    assert run["window_end"] == _ANCHOR.isoformat()
    assert (
        run["window_start"] == (_ANCHOR - dt.timedelta(days=days)).isoformat()
    )

    served.config["data_lookback_window"] = 3
    shorter = mock_server._schedule_investigation(served)
    assert (
        shorter["window_start"] == (_ANCHOR - dt.timedelta(days=3)).isoformat()
    )


def test_the_counters_of_an_investigation_started_here_fit_its_window(
    dataset, pin_clock
) -> None:
    """It reads the conversations the automatic investigations of the
    look-back read, so its window holds theirs, it picks at most its budget
    of them, and its estimates are of all of them."""
    served = mock_server.Dataset(
        copy.deepcopy(dataset), settle_seconds=40, keep_schedule=False
    )
    floor = _ANCHOR - dt.timedelta(days=7)
    read = [
        run
        for run in dataset["runs"]
        if run["status"] == "done"
        and floor < dt.datetime.fromisoformat(run["window_end"]) <= _ANCHOR
    ]

    record = _start_and_finish(served)

    counters = record["counters"]
    budget = record["budget_per_metric"]

    def total(name: str) -> int:
        return sum(run["counters"][name] for run in read)

    assert len(read) > 20
    assert record["status"] == "done"
    assert counters["trajectories_scanned"] == total("trajectories_scanned")
    assert counters["trajectories_scanned"] > budget
    # What the generator holds for every investigation, held here too.
    assert (
        counters["trajectories_ingested"]
        + counters["trajectories_ingested_partial"]
        + counters["trajectories_ingested_failed"]
        + counters["trajectories_unread"]
        == budget
    )
    assert (
        counters["trajectories_evaluated"]
        == counters["trajectories_ingested"]
        + counters["trajectories_ingested_partial"]
        == counters["trajectories_eval_passed"]
        + counters["trajectories_eval_failed"]
        + counters["trajectories_eval_errored"]
    )
    for name in (
        "estimated_trajectories_eval_passed",
        "estimated_trajectories_eval_failed",
    ):
        assert counters[name] == total(name)
    # The sample fails about as often as the samples it is drawn from did.
    assert counters["trajectories_eval_failed"] / counters[
        "trajectories_evaluated"
    ] == pytest.approx(
        total("trajectories_eval_failed") / total("trajectories_evaluated"),
        abs=0.01,
    )
    # It read nothing no automatic investigation read, so it finds no new
    # insight; the day's count of new insights stays what its list shows.
    assert counters["insights_created"] == 0
    assert 0 < counters["insights_recurring"] <= counters["clusters_created"]
    assert tuple(counters) == list_counter_names()
    Investigation.model_validate(record)
    per_trajectory = len(dataset["config"]["multi_turn_metrics"])
    assert record["metrics_passed"] == (
        counters["trajectories_eval_passed"] * per_trajectory
    )
    assert record["summary"]["window_start"] == record["window_start"]
    assert record["summary"]["window_end"] == record["window_end"]
    texts = [event["text"] for event in record["events"]]
    # Stored events carry warnings only; the window and the evaluation totals
    # are narrated to Cloud Logging and the chat stream.
    assert not any(
        f"`{record['window_start']}` → `{record['window_end']}`" in text
        or "trajectory(s) evaluated" in text
        for text in texts
    )
    # No line of another investigation's findings is carried over.
    assert not any("grouped into" in text for text in texts)


def test_an_investigation_started_here_stores_what_it_counts(
    dataset, pin_clock
) -> None:
    """A counter of recurring insights beside an empty list of insights would
    be two answers to one question. It stores one occurrence per insight it
    saw, as the agent does, so the list, the counts inside it and the
    counters agree."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=40)
    known = len(served.occurrences)
    statuses = {i["insight_id"]: i["status"] for i in served.insights}

    record = _start_and_finish(served)

    investigation_id = record["investigation_id"]
    counters = record["counters"]
    mine = served.occurrences[known:]
    assert len(mine) == counters["insights_recurring"] > 3
    assert counters["clusters_created"] == (
        counters["insights_created"] + counters["insights_recurring"]
    )
    assert {o["investigation_id"] for o in mine} == {investigation_id}
    assert len({o["occurrence_id"] for o in served.occurrences}) == len(
        served.occurrences
    )
    for occurrence in mine:
        InsightOccurrence.model_validate(occurrence)
        assert set(occurrence) == set(dataset["occurrences"][0])
        assert occurrence["trajectory_count"] == len(
            occurrence["trajectory_ids"]
        )
        assert (
            0
            < occurrence["trajectory_count"]
            <= (counters["trajectories_eval_failed"])
        )
        assert occurrence["finding_count"] >= occurrence["trajectory_count"]
        # Every example is of a conversation the occurrence lists.
        assert {e["trajectory_id"] for e in occurrence["examples"]} <= set(
            occurrence["trajectory_ids"]
        )
        # Its window ends now, and it is seen again as of then.
        insight = served.get_insight(occurrence["insight_id"])
        assert insight["updated_at"] == occurrence["created_at"]
        assert insight["status"] == "RECURRING"
    assert set(statuses) >= {o["insight_id"] for o in mine}
    listed = mock_server._list_insights(
        served, {"investigation_id": investigation_id, "page_size": 100}
    )
    assert listed["total"] == len(mine)
    for view in listed["insights"]:
        occurrence = next(
            o for o in mine if o["insight_id"] == view["insight_id"]
        )
        assert view["in_investigation"] == {
            "occurrence_count": 1,
            "trajectory_count": occurrence["trajectory_count"],
            "finding_count": occurrence["finding_count"],
            "estimated_trajectory_count": occurrence[
                "estimated_trajectory_count"
            ],
        }
    # A conversation it lists shows the finding on its own page.
    findings = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": mine[0]["trajectory_ids"][0],
            "include_findings": True,
        },
    )["trajectory_bundle"]["findings"]
    assert investigation_id in {f["investigation_id"] for f in findings}
    # Not an identity key or a due time of the investigation it was modeled on.
    assert record["idempotency_key"] is None
    assert record["due_at"] is None


def test_a_cancelled_investigation_started_here_stores_nothing(
    dataset, pin_clock
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=40)
    known = len(served.occurrences)
    run = mock_server._schedule_investigation(served)

    mock_server._cancel_investigation(served, run["investigation_id"])
    served.settle_due(_ANCHOR + dt.timedelta(hours=1))

    assert len(served.occurrences) == known


def test_an_investigation_started_on_a_dataset_without_a_result_keeps_its_keys(
    pin_clock,
) -> None:
    """Every investigation of this deployment failed before any stage: one
    started here has every counter, at zero, and claims no evaluated page."""
    raw = _build_dataset(no_telemetry=True)
    served = mock_server.Dataset(raw, settle_seconds=40)

    run = mock_server._schedule_investigation(served)
    assert tuple(run["counters"]) == list_counter_names()
    record = _start_and_finish(served)

    assert tuple(record["counters"]) == list_counter_names()
    assert set(record["counters"].values()) == {0}
    assert mock_server.COUNTER_NAMES == list_counter_names()
    Investigation.model_validate(record)


def test_a_look_back_no_investigation_ended_in_holds_nothing(dataset) -> None:
    """The dataset was generated for another month: the last seven days
    hold no conversation, and the investigation says so."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=40)

    record = _start_and_finish(served)

    assert record["status"] == "done"
    assert set(record["counters"].values()) == {0}
    assert tuple(record["counters"]) == list_counter_names()
    Investigation.model_validate(record)


def _post(app: Any, route: str, body: dict[str, Any] | None = None) -> Any:
    """Calls a command route of the served app.

    Args:
        app: ASGI application instance.
        route: Route path without the leading slash.
        body: JSON body of the command.

    Returns:
        The decoded JSON answer.
    """

    async def call() -> httpx.Response:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as client:
            return await client.post(f"/{route}", json=body or {})

    response = asyncio.run(call())
    assert response.status_code == 200, response.text
    return response.json()


def test_any_route_settles_a_due_run(dataset, pin_clock) -> None:
    """Settling is driven by requests, and every one of them does it.

    Run investigation derives its disabled state from the list and polls it.
    If a request did not finish a due run, an investigation started from the
    dashboard would stay `pending` and the button would never come back.
    """
    served = mock_server.Dataset(
        copy.deepcopy(dataset), settle_seconds=40, keep_schedule=False
    )
    app = mock_server.build_app(served, app_name="mock_aqa", latency_ms=0)
    investigation_id = _post(app, "investigations/schedule")["investigation_id"]

    def read_status() -> str:
        return _post(
            app, "investigations/get", {"investigation_id": investigation_id}
        )["status"]

    # Not due yet, so a request leaves it alone and the button stays disabled.
    assert read_status() == "pending"

    # Bring its due time forward rather than sleeping through the delay.
    due, finished = served._settling[investigation_id]
    served._settling[investigation_id] = (
        due - dt.timedelta(seconds=41),
        finished,
    )

    assert read_status() == "done"


def _listed(data, investigation_id: str) -> dict[str, Any]:
    runs = mock_server._list_investigations(data, {})["investigations"]
    return next(r for r in runs if r["investigation_id"] == investigation_id)


def _age_newest(payload: dict[str, Any], age: dt.timedelta) -> dict[str, Any]:
    """Moves the start of the dataset's own running investigation.

    Args:
        payload: The dataset, changed in place.
        age: How long before `_ANCHOR` it started.

    Returns:
        The investigation.
    """
    run = max(payload["runs"], key=lambda r: r["created_at"])
    assert run["status"] == "running"
    started = _ANCHOR - age
    run["created_at"] = started.isoformat()
    run["events"] = []
    run["progress"] = {**run["progress"], "updated_at": started.isoformat()}
    return run


def test_without_a_schedule_the_datasets_running_investigation_ends_only_if_young(
    dataset, pin_clock
) -> None:
    """The generator leaves its newest investigation `running`. Young, it
    disables Run investigation, so a server that keeps no schedule finishes
    it after the settle delay, without asking the generator: with the
    figures of the newest finished investigation and no insight counted,
    because nothing is stored for it. Old enough that the dashboard has
    written it off, it stays the stalled row it is."""
    young_payload = copy.deepcopy(dataset)
    young = _age_newest(young_payload, dt.timedelta(minutes=1))
    served = mock_server.Dataset(
        young_payload, settle_seconds=40, keep_schedule=False
    )
    known = len(served.occurrences)

    assert served.settle_due(_ANCHOR + dt.timedelta(seconds=39)) == 0
    assert served.settle_due(_ANCHOR + dt.timedelta(seconds=41)) == 1

    record = served.get_stored_investigation(young["investigation_id"])
    assert record["status"] == "done"
    assert record["counters"]["trajectories_evaluated"] > 0
    # Its counts and the list of its insights agree: both are empty.
    for name in ("clusters_created", "insights_created", "insights_recurring"):
        assert record["counters"][name] == 0
    assert len(served.occurrences) == known
    assert (
        mock_server._list_insights(
            served, {"investigation_id": record["investigation_id"]}
        )["total"]
        == 0
    )
    assert served._generator is None
    Investigation.model_validate(record)

    stale_payload = copy.deepcopy(dataset)
    stale = _age_newest(
        stale_payload,
        dt.timedelta(seconds=mock_server.STALE_AFTER_SECONDS + 60),
    )
    ignored = mock_server.Dataset(
        stale_payload, settle_seconds=40, keep_schedule=False
    )
    assert ignored.settle_due(_ANCHOR + dt.timedelta(hours=2)) == 0
    assert (
        ignored.get_stored_investigation(stale["investigation_id"])["status"]
        == "running"
    )
    assert len(ignored.runs) == len(dataset["runs"])


def test_a_young_running_investigation_of_a_hand_built_dataset_counts_no_insight(
    dataset, pin_clock
) -> None:
    """Without a scenario there is no generator to ask, so it ends with the
    figures of the newest finished one and none of its insight counts,
    because nothing is stored for it."""
    payload = copy.deepcopy(dataset)
    del payload["scenario"]
    young = _age_newest(payload, dt.timedelta(minutes=1))
    served = mock_server.Dataset(payload, settle_seconds=40)
    known = len(served.occurrences)

    assert served.settle_due(_ANCHOR + dt.timedelta(seconds=41)) == 1

    record = served.get_stored_investigation(young["investigation_id"])
    assert record["status"] == "done"
    assert record["counters"]["trajectories_evaluated"] > 0
    for name in ("clusters_created", "insights_created", "insights_recurring"):
        assert record["counters"][name] == 0
    assert len(served.occurrences) == known


def test_settle_seconds_zero_leaves_the_run_pending(dataset) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    run = mock_server._schedule_investigation(served)
    assert (
        served.settle_due(dt.datetime.now(tz=dt.UTC) + dt.timedelta(days=1))
        == 0
    )
    assert (
        served.get_stored_investigation(run["investigation_id"])["status"]
        == "pending"
    )


def test_the_schedule_constants_the_mock_copies_match_the_store() -> None:
    from ambient_quality_agent.tools.observed_agent_config import store

    assert mock_server.AGENTS_PREFIX == store.AGENTS_PREFIX
    assert (
        mock_server.DEFAULT_INVESTIGATION_SCHEDULE
        == store.DEFAULT_INVESTIGATION_SCHEDULE
    )
    assert set(mock_server.SCHEDULE_FIELDS) <= store.RECORD_FIELDS


def test_the_listed_attachment_is_the_investigated_agent(dataset) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    listing = mock_server._list_agents(served)
    (agent,) = listing["agents"]
    assert agent["agent_key"] == dataset["config"]["observed_agent_name"]
    assert agent["watched"] is True
    assert agent["investigation_schedule"] == _GENERATED_SCHEDULE
    assert agent["scheduled_trigger_enabled"] is True


def test_the_config_names_the_attachment_it_is_for(dataset) -> None:
    """Verifies that the config includes the attachment key, matching the
    engine, so the telemetry card can send checks and saves for that key."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    config = mock_server._show_config(served)["config"]
    assert config["agent_key"] == dataset["config"]["observed_agent_name"]


@pytest.mark.parametrize(
    ("source", "observed_project_id"),
    [
        ("big_query", ""),
        ("big_query", "acme-prod"),
        ("cloud_ops", ""),
        ("cloud_logging", "acme-prod"),
        ("atif_files", ""),
    ],
)
def test_the_config_carries_the_engines_starter_selector(
    dataset, source: str, observed_project_id: str
) -> None:
    """The mock writes the starter itself, so it is pinned to the engine's."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    served.config = {
        **served.config,
        "telemetry_ingestion_source": source,
        "observed_project_id": observed_project_id,
    }
    config = served.config
    assert mock_server._show_config(served)[
        "starter_selector"
    ] == starter.build_starter_selector(
        source,
        project_id=observed_project_id or config["project_id"],
        dataset=config["telemetry_dataset"],
        telemetry_table=config["telemetry_table"],
    )


def test_a_schedule_change_reaches_the_listing_and_the_health(dataset) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    key = served.agent_key
    result = mock_server._attach_agent(
        served,
        {"agent_key": key, "fields": {"investigation_schedule": "0 6 * * *"}},
    )
    assert result["written"] is True
    assert result["changes"] == [
        {
            "field": "investigation_schedule",
            "before": _GENERATED_SCHEDULE,
            "after": "0 6 * * *",
        }
    ]
    assert (
        mock_server._list_agents(served)["agents"][0]["investigation_schedule"]
        == "0 6 * * *"
    )
    assert mock_server._get_ambient_health(served)["schedule"] == "0 6 * * *"


def test_a_paused_schedule_is_none_in_the_health(dataset) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    for run in served.runs:
        if str(run.get("status")) in mock_server.IN_FLIGHT:
            run.update(
                {
                    "status": "done",
                    "finished_at": mock_server._format_utc_now_iso(),
                }
            )
    mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {"scheduled_trigger_enabled": False},
        },
    )

    health = mock_server._get_ambient_health(served)
    assert health["schedule"] is None
    assert health["verdict"] == mock_server.DISABLED
    config_body = mock_server._show_config(served)
    assert config_body["ambient"]["scheduled_trigger_enabled"] is False
    assert config_body["ongoing_investigations"] == []
    assert (
        mock_server._list_agents(served)["agents"][0][
            "scheduled_trigger_enabled"
        ]
        is False
    )


def test_an_unchanged_schedule_is_not_written(dataset) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    result = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {"investigation_schedule": _GENERATED_SCHEDULE},
        },
    )
    assert result["written"] is False
    assert result["changes"] == []


@pytest.mark.parametrize(
    ("args", "message"),
    [
        (
            {
                "agent_key": "nope",
                "fields": {"investigation_schedule": "0 6 * * *"},
            },
            "No agent is attached as 'nope'",
        ),
        (
            {"fields": {"investigation_schedule": "every day"}},
            "five-field cron",
        ),
        (
            {"fields": {"scheduled_trigger_enabled": "false"}},
            "scheduled_trigger_enabled must be bool",
        ),
        (
            {"fields": {"agent_name": "other_agent"}},
            "The mock changes only",
        ),
    ],
)
def test_a_refused_attach_changes_nothing(dataset, args, message) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    result = mock_server._attach_agent(
        served, {"agent_key": served.agent_key, **args}
    )
    assert message in result["error"]
    assert served.investigation_schedule == _GENERATED_SCHEDULE
    assert served.scheduled_trigger_enabled is True


def _build_mock_selector(table: str = "agent_analytics.agent_events") -> str:
    return (
        f"SELECT DISTINCT session_id AS target_id FROM {table} "  # noqa: S608 - trusted test constants
        "WHERE timestamp BETWEEN @window_start AND @window_end "
        "AND agent = @agent_name"
    )


def test_a_checked_selector_is_not_stored(dataset) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    sql = _build_mock_selector()
    result = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {"investigation_selector_sql": sql},
            "dry_run": True,
            "check_access": True,
        },
    )
    assert "error" not in result
    assert result["changes"] == [
        {"field": "investigation_selector_sql", "before": "", "after": sql}
    ]
    assert result["written"] is False
    assert (
        mock_server._show_config(served)["config"]["investigation_selector_sql"]
        == ""
    )


def test_a_saved_selector_reaches_the_config_and_an_empty_one_clears_it(
    dataset,
) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    sql = _build_mock_selector()

    def save(selector: str) -> dict[str, Any]:
        return mock_server._attach_agent(
            served,
            {
                "agent_key": served.agent_key,
                "fields": {"investigation_selector_sql": selector},
            },
        )

    assert save(sql)["written"] is True
    config = mock_server._show_config(served)["config"]
    assert config["investigation_selector_sql"] == sql
    assert save("")["written"] is True
    config = mock_server._show_config(served)["config"]
    assert config["investigation_selector_sql"] == ""


@pytest.mark.parametrize(
    ("sql", "reason"),
    [
        (
            _build_mock_selector().replace(" AS target_id", ""),
            "(invalid_sql)",
        ),
        (
            _build_mock_selector("agent_analytics.other_events"),
            "(unauthorized_table)",
        ),
        (
            _build_mock_selector(
                "agent_analytics.agent_events JOIN other.sessions USING (session_id)"
            ),
            "(unauthorized_table)",
        ),
    ],
)
def test_a_selector_the_engine_would_refuse_is_refused(
    dataset, sql: str, reason: str
) -> None:
    served = mock_server.Dataset(dataset, settle_seconds=0)
    result = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {"investigation_selector_sql": sql},
            "dry_run": True,
            "check_access": True,
        },
    )
    assert result["error"].startswith(
        f"Refusing to attach {served.agent_key}: "
        f"investigation_selector_sql is refused {reason}: "
    )
    config = mock_server._show_config(served)["config"]
    assert config["investigation_selector_sql"] == ""


def test_a_save_stores_a_selector_without_the_precheck(dataset) -> None:
    """As the engine does: only a dry run that checks access prechecks it."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    sql = _build_mock_selector("agent_analytics.other_events")
    result = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {"investigation_selector_sql": sql},
        },
    )
    assert result["written"] is True
    config = mock_server._show_config(served)["config"]
    assert config["investigation_selector_sql"] == sql


# --------------------------------------------------------------------------- #
# The wire: the framing the dashboard's client actually parses                 #
# --------------------------------------------------------------------------- #


@pytest.fixture(scope="module")
def app(dataset) -> Any:
    return mock_server.build_app(
        mock_server.Dataset(dataset), app_name="mock_aqa", latency_ms=0
    )


def test_list_apps_names_the_mock_app(app) -> None:
    # `tools/local_ui.sh` probes `/list-apps` to detect the server and check
    # the app name it was given.
    async def call() -> httpx.Response:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as c:
            return await c.get("/list-apps")

    assert asyncio.run(call()).json() == ["mock_aqa"]


def test_the_config_answer_says_its_data_is_generated(app) -> None:
    """So the dashboard says it shows demo data, as it does on `make demo`."""

    async def call() -> httpx.Response:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as c:
            return await c.post("/config", json={})

    answer = asyncio.run(call()).json()
    assert answer["demo"] is True
    assert answer["config"]["observed_agent_name"]


# --------------------------------------------------------------------------- #
# A2A: the chat sidebar's wire                                                 #
# --------------------------------------------------------------------------- #
# The chat is the one panel with no command route behind it, so what is pinned
# here is the framing rather than the prose: a card the client can build a
# transport from, frames it can parse, and the two states -- terminal, and
# awaiting an answer -- that decide whether a turn ever ends.

_CHAT_APP = "aqa_chat"
"""The A2A app name the UI proxy forwards to. Pinned against both sides below."""


@pytest.fixture(scope="module")
def chat_data(dataset) -> Any:
    """A dataset of the chat's own, settling nothing.

    Approving the confirmation card schedules an investigation, so these tests mutate what
    they are served; and `settle_seconds=0` keeps that run pending rather than
    letting a wall-clock deadline finish it partway through the module -- the
    same reason `served` is built that way.
    """
    return mock_server.Dataset(dataset, settle_seconds=0)


@pytest.fixture(scope="module")
def chat_app(chat_data) -> Any:
    return mock_server.build_app(chat_data, app_name="mock_aqa", latency_ms=0)


def _rpc(app: Any, method: str, params: dict[str, Any]) -> httpx.Response:
    """Executes a JSON-RPC 2.0 call against the mock chat endpoint.

    Args:
        app: ASGI application instance.
        method: JSON-RPC method name.
        params: JSON-RPC method parameters dictionary.

    Returns:
        HTTP response object from the endpoint.
    """

    async def call() -> httpx.Response:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as c:
            return await c.post(
                f"/a2a/{_CHAT_APP}",
                json={
                    "jsonrpc": "2.0",
                    "id": 7,
                    "method": method,
                    "params": params,
                },
            )

    return asyncio.run(call())


def _turn(app: Any, message: dict[str, Any]) -> list[dict[str, Any]]:
    """Drives a SendStreamingMessage turn and extracts ordered frame results.

    Args:
        app: ASGI application instance.
        message: A2A message payload dictionary.

    Returns:
        List of JSON-RPC result dictionaries extracted from SSE data lines.
    """
    response = _rpc(app, "SendStreamingMessage", {"message": message})
    assert response.status_code == 200
    assert response.headers["content-type"].startswith("text/event-stream")
    frames = [
        json.loads(frame[len("data:") :].strip())
        for frame in response.text.split("\n\n")
        if frame.strip().startswith("data:")
    ]
    # The client rejects any frame whose id is not the one it sent, so echoing
    # it is part of the contract rather than decoration.
    assert {f["id"] for f in frames} == {7}
    return [f["result"] for f in frames]


def _say(app: Any, text: str, context_id: str = "ctx") -> list[dict[str, Any]]:
    return _turn(
        app,
        {
            "messageId": f"m-{context_id}-{len(text)}",
            "contextId": context_id,
            "role": "ROLE_USER",
            "parts": [{"text": text}],
        },
    )


def _artifact_frames(results: list[dict[str, Any]]) -> list[dict[str, Any]]:
    return [r["artifactUpdate"] for r in results if "artifactUpdate" in r]


def _streamed_text(results: list[dict[str, Any]]) -> str:
    """Concatenates streamed text chunks from artifact update frames.

    Args:
        results: Sequence of frame results from a streaming turn.

    Returns:
        Reassembled text string.
    """
    return "".join(
        f["artifact"]["parts"][0]["text"] for f in _artifact_frames(results)
    )


def test_the_chat_answers_at_the_name_the_ui_proxy_forwards() -> None:
    """The mock serves the chat under a path parameter, so it has no opinion
    about the name -- but the UI proxy and the CLI's `run` do, and both read
    `CHAT_A2A_APP`. A rename on either side that missed the other reads as a
    chat that never connects.
    """
    from ambient_quality_agent.core import chat_agent
    from ambient_quality_shared.protocol import CHAT_A2A_APP

    assert CHAT_A2A_APP == chat_agent.AGENT_NAME == _CHAT_APP


def test_the_confirmation_tool_is_the_one_adk_synthesizes() -> None:
    """The approve/decline card renders for this exact name and no other; a
    drifted copy is a silent downgrade to a generic tool row, not an error."""
    from google.adk.flows.llm_flows.functions import (
        REQUEST_CONFIRMATION_FUNCTION_CALL_NAME,
    )

    assert (
        mock_server.CONFIRMATION_TOOL == REQUEST_CONFIRMATION_FUNCTION_CALL_NAME
    )


def test_the_agent_card_can_build_a_transport(chat_app) -> None:
    async def call() -> httpx.Response:
        transport = httpx.ASGITransport(app=chat_app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as c:
            return await c.get(f"/a2a/{_CHAT_APP}/.well-known/agent-card.json")

    card = asyncio.run(call()).json()
    interfaces = card["supportedInterfaces"]
    # `createLhaClient` throws "backend predates A2A 1.0" on an empty list, and
    # `pickMatchingInterface` matches on the binding and the version.
    assert interfaces
    assert interfaces[0]["protocolBinding"] == mock_server.A2A_PROTOCOL_BINDING
    assert interfaces[0]["protocolVersion"] == mock_server.A2A_PROTOCOL_VERSION
    # Absolute and under the server's own base, as a deployed engine advertises,
    # so the UI proxy's `_rewrite_card_to_same_origin` has something to rewrite. A relative
    # URL here would leave that rewrite unexercised in the one configuration a
    # developer runs every day.
    assert interfaces[0]["url"] == f"http://mock/a2a/{_CHAT_APP}"


def test_a_turn_opens_with_its_task_and_closes_on_a_terminal_state(
    chat_app,
) -> None:
    results = _say(chat_app, "hello")
    assert len(results) > 1, "a single frame exercises no streaming"
    # `extractTaskId` reads `id` off a task frame and `taskId` off every other
    # kind. The UI needs it mid-turn, which is the whole reason for this frame.
    task = results[0]["task"]
    assert task["id"] and task["contextId"] == "ctx"
    assert task["status"]["state"] == "TASK_STATE_SUBMITTED"
    assert (
        results[-1]["statusUpdate"]["status"]["state"] == "TASK_STATE_COMPLETED"
    )
    assert all(f["taskId"] == task["id"] for f in _artifact_frames(results))


def test_the_prose_rides_on_artifact_updates(chat_app) -> None:
    """Text streamed as status messages alone would arrive twice: the UI proxy
    reads a turn with no artifact frame as one Agent Runtime dropped, fetches the
    finished task and synthesizes them (`_fetch_task_artifact_frames`)."""
    frames = _artifact_frames(_say(chat_app, "hello"))
    assert len(frames) > 1, (
        "one frame is not a stream, and skips the typing state"
    )
    assert frames[0]["append"] is False
    assert [f["lastChunk"] for f in frames] == [False] * (len(frames) - 1) + [
        True
    ]


def test_the_chunks_rejoin_into_exactly_the_reply(chat_app) -> None:
    """The client concatenates consecutive text deltas verbatim, so a chunker
    that dropped the spaces would render one run-on word and read as a font
    bug. The completed task holds the reply whole; the stream must match it."""
    results = _say(chat_app, "which insights are worst?", context_id="chunks")
    task = _rpc(chat_app, "GetTask", {"id": results[0]["task"]["id"]}).json()[
        "result"
    ]

    assert _streamed_text(results) == task["artifacts"][0]["parts"][0]["text"]


def test_the_replies_are_keyed_off_the_dataset(chat_app, chat_data) -> None:
    """A canned reply that disagreed with the panels would be worse than none."""
    worst = max(chat_data.insights, key=lambda i: i["trajectory_count"])
    assert worst["label"] in _streamed_text(
        _say(chat_app, "what insights are there?")
    )

    newest = chat_data.runs[-1]
    assert newest["investigation_id"] in _streamed_text(
        _say(chat_app, "how did the last run go?")
    )


def test_an_unrecognised_message_says_what_it_knows(
    chat_app, chat_data
) -> None:
    reply = _streamed_text(_say(chat_app, "good morning"))
    assert str(len(chat_data.insights)) in reply
    assert mock_server.CONFIRM_PHRASE in reply


GOAL_REQUEST = "goal: Look hardest at refunds."
"""A message that asks the mock for the approval card of `set_goal`, the one
tool of the agent that asks for a confirmation."""


def test_the_confirmation_card_leaves_the_task_awaiting_an_answer(
    chat_app,
) -> None:
    results = _say(chat_app, GOAL_REQUEST, context_id="hitl")
    status = results[-1]["statusUpdate"]["status"]
    # INPUT_REQUIRED is terminal for the client -- the turn is over until the
    # user answers -- and a non-terminal state here leaves `busy` stuck on.
    assert status["state"] == "TASK_STATE_INPUT_REQUIRED"
    # The card is read off `status.message`, not off an artifact: that is the
    # only place `task-to-segments` looks, and only while the task is awaiting.
    part = status["message"]["parts"][0]
    assert part["metadata"]["adk_type"] == "function_call"
    assert part["data"]["name"] == mock_server.CONFIRMATION_TOOL
    assert part["data"]["args"]["toolConfirmation"]["hint"]


def _list_tool_parts(results: list[dict]) -> list[dict[str, Any]]:
    """Lists the tool calls and tool answers a turn carried.

    Args:
        results: The frame results of the turn.

    Returns:
        The data parts on the status messages of the turn, in order.
    """
    return [
        part
        for frame in results
        for part in (
            ((frame.get("statusUpdate") or {}).get("status") or {}).get(
                "message"
            )
            or {}
        ).get("parts", [])
    ]


def test_starting_an_investigation_calls_the_agents_tool_without_a_card(
    chat_app, chat_data
) -> None:
    """The agent's `start_investigation` asks for no confirmation, so the demo
    shows no approval card for it: the turn carries the call of the tool
    under the name the agent gives it, and ends. An investigation a person
    starts is `manual` in the product."""
    before = len(chat_data.runs)

    results = _say(chat_app, "Start an investigation now", context_id="named")

    assert (
        results[-1]["statusUpdate"]["status"]["state"] == "TASK_STATE_COMPLETED"
    )
    parts = _list_tool_parts(results)
    assert [
        (part["metadata"]["adk_type"], part["data"]["name"]) for part in parts
    ] == [
        ("function_call", "start_investigation"),
        ("function_response", "start_investigation"),
    ]
    assert parts[0]["data"]["args"] == {}
    assert len(chat_data.runs) == before + 1
    started = chat_data.runs[-1]
    assert started["trigger_type"] == MANUAL_TRIGGER_TYPE
    assert started["status"] == "pending"
    assert (
        parts[1]["data"]["response"]["investigation_id"]
        == (started["investigation_id"])
    )
    assert started["investigation_id"] in _streamed_text(results)


def test_the_goal_is_the_only_tool_with_an_approval_card() -> None:
    """Holds the demo to the agent: `set_goal` is the one chat tool that
    calls `request_confirmation`."""
    core = (
        pathlib.Path(mock_server.__file__).parents[1]
        / "src/ambient_quality_agent/core"
    )
    asking = sorted(
        path.name
        for path in core.glob("*.py")
        if "request_confirmation(" in path.read_text()
    )
    assert asking == ["goal_chat_tools.py"]


def _card(app: Any, context_id: str) -> tuple[str, str]:
    """Generates a confirmation card and returns `(task_id, call_id)`.

    Args:
        app: ASGI application instance.
        context_id: Context identifier for the turn.

    Returns:
        Tuple of `(task_id, call_id)` strings.
    """
    results = _say(app, GOAL_REQUEST, context_id=context_id)
    status = results[-1]["statusUpdate"]
    return status["taskId"], status["status"]["message"]["parts"][0]["data"][
        "id"
    ]


def _answer(
    app: Any, call_id: str, *, confirmed: bool, context_id: str
) -> list[dict]:
    """Sends a confirmation card response message to the chat endpoint.

    Args:
        app: ASGI application instance.
        call_id: Function call identifier being answered.
        confirmed: Boolean confirmation decision.
        context_id: Context identifier for the conversation.

    Returns:
        List of frame result dictionaries from the continuation turn.
    """
    return _turn(
        app,
        {
            "messageId": f"m-{call_id}",
            "contextId": context_id,
            "role": "ROLE_USER",
            "parts": [
                {
                    "data": {
                        "id": call_id,
                        "name": mock_server.CONFIRMATION_TOOL,
                        "response": {"confirmed": confirmed, "payload": None},
                    },
                    "metadata": {"adk_type": "function_response"},
                }
            ],
        },
    )


def test_approving_opens_its_own_task_and_saves_the_goal(
    chat_app, chat_data
) -> None:
    task_id, call_id = _card(chat_app, "approve")

    results = _answer(chat_app, call_id, confirmed=True, context_id="approve")

    # A task of its own, not a continuation of the one that asked. The client
    # sends `taskId: ""`, and answering into the asking task's id makes the
    # reply disappear: the history-versus-live merge drops an optimistic bubble
    # the moment a canonical copy of its task lands, and that task has one.
    # Found in the browser, which is the only place it shows.
    assert results[0]["task"]["id"] != task_id
    assert (
        results[-1]["statusUpdate"]["status"]["state"] == "TASK_STATE_COMPLETED"
    )
    assert chat_data.goal == GOAL_REQUEST.removeprefix("goal:").strip()


def test_the_chat_says_investigation_where_the_dashboard_does(
    chat_app, chat_data
) -> None:
    """The demo's Chat page prints these replies: the dashboard's words for
    the things, not the names the demo used for them. The old keyword a
    reader may type still works."""
    started = _streamed_text(
        _say(chat_app, "start an investigation", context_id="words")
    )
    oriented = _streamed_text(_say(chat_app, "hello", context_id="words-2"))

    investigation_id = chat_data.runs[-1]["investigation_id"]
    assert started == (
        f"Started. Investigation `{investigation_id}` is pending; "
        "the Investigations page shows it."
    )
    assert f"has {len(chat_data.runs)} investigations and" in oriented
    assert "sweep" not in started.lower()
    assert "scheduled" not in started.lower()
    newest = _streamed_text(
        _say(chat_app, "what was the latest run?", context_id="words-3")
    )
    assert newest.startswith(
        f"The newest investigation is `{investigation_id}` (pending), "
        "a manual investigation, with a window up to "
    )
    # The window holds all its trajectories; the evaluated ones are a part.
    in_window = chat_data.runs[-1]["counters"]["trajectories_scanned"]
    assert f"The window holds {in_window} trajectories; it evaluated" in newest
    ranked = _streamed_text(
        _say(chat_app, "which insights matter?", context_id="words-4")
    )
    assert "insights with the most trajectories behind them:" in ranked
    assert " trajectories over " in ranked
    for text in (newest, ranked, oriented):
        for word in ("sweep", "trace", "scanned", "triggered"):
            assert word not in text.lower()
    # What to type is named in the dashboard's word; the old word still works.
    assert "say **start an investigation** to start one" in oriented
    assert "**goal:** to see the approval card that saves the goal" in oriented
    for typed in ("Please start an investigation now", "run a sweep"):
        before = len(chat_data.runs)
        turn = _say(chat_app, typed, context_id=f"typed-{len(typed)}")
        assert (
            turn[-1]["statusUpdate"]["status"]["state"]
            == "TASK_STATE_COMPLETED"
        )
        assert len(chat_data.runs) == before + 1
    # Asking about an investigation is not asking to start one.
    asked_about = _streamed_text(
        _say(chat_app, "how was the last investigation?", context_id="about")
    )
    assert asked_about.startswith("The newest investigation is")
    empty = mock_server.Dataset(
        {"runs": [], "insights": [], "version": mock_server.DATASET_VERSION}
    )
    assert (
        mock_server.Chat(empty)._render_newest_run()
        == "This dataset holds no investigations."
    )


def test_the_answer_rides_in_its_own_tasks_history(chat_app) -> None:
    """Which is what resolves the card after a reload: `task-to-segments` reads
    the `adk_request_confirmation` function_response out of history, and
    `resolveHitlSegments` matches it back to the card by call id."""
    _, call_id = _card(chat_app, "replay-hitl")
    results = _answer(
        chat_app, call_id, confirmed=True, context_id="replay-hitl"
    )

    task = _rpc(chat_app, "GetTask", {"id": results[0]["task"]["id"]}).json()[
        "result"
    ]

    part = task["history"][0]["parts"][0]
    assert part["metadata"]["adk_type"] == "function_response"
    assert part["data"]["id"] == call_id


def test_declining_changes_nothing(chat_app, chat_data) -> None:
    _, call_id = _card(chat_app, "decline")
    goal = chat_data.goal
    investigations = len(chat_data.runs)

    results = _answer(chat_app, call_id, confirmed=False, context_id="decline")

    assert chat_data.goal == goal
    assert len(chat_data.runs) == investigations
    assert _streamed_text(results) == "Left the goal as it was."


def test_an_answer_to_no_card_changes_nothing(chat_app, chat_data) -> None:
    """Only the goal has an approval card, so an answer under another call id
    starts no investigation."""
    investigations = len(chat_data.runs)

    results = _answer(
        chat_app, "call-unknown", confirmed=True, context_id="no-card"
    )

    assert len(chat_data.runs) == investigations
    assert _streamed_text(results) == "No request waits for that answer."


def _goal_card(app: Any, text: str, context_id: str) -> dict[str, Any]:
    """Asks for a goal card and returns its `adk_request_confirmation` call."""
    results = _say(app, text, context_id=context_id)
    status = results[-1]["statusUpdate"]["status"]
    assert status["state"] == "TASK_STATE_INPUT_REQUIRED"
    return status["message"]["parts"][0]["data"]


def test_a_goal_card_carries_the_set_goal_call_and_its_text(chat_app) -> None:
    """The dashboard's card shows the goal from `originalFunctionCall.args`,
    as it does against the real agent."""
    call = _goal_card(
        chat_app,
        "goal: Look hardest at refunds.\nTone does not matter.",
        "goal-card",
    )

    original = call["args"]["originalFunctionCall"]
    assert original == {
        "name": "set_goal",
        "args": {"goal": "Look hardest at refunds.\nTone does not matter."},
    }
    assert call["args"]["toolConfirmation"]["hint"] == "Save this as the goal?"


def test_approving_a_goal_card_saves_that_goal(chat_app, chat_data) -> None:
    call = _goal_card(
        chat_app, "goal: Look hardest at refunds.", "goal-approve"
    )

    results = _answer(
        chat_app, call["id"], confirmed=True, context_id="goal-approve"
    )

    assert chat_data.goal == "Look hardest at refunds."
    assert "Saved" in _streamed_text(results)


def test_declining_a_goal_card_saves_nothing(chat_app, chat_data) -> None:
    before = chat_data.goal
    call = _goal_card(
        chat_app, "goal: Look hardest at refunds.", "goal-decline"
    )

    _answer(chat_app, call["id"], confirmed=False, context_id="goal-decline")

    assert chat_data.goal == before


def test_approving_a_removal_card_removes_the_goal(chat_app, chat_data) -> None:
    mock_server._set_goal(chat_data, {"goal": "The real goal."})
    call = _goal_card(chat_app, "remove goal", "goal-remove")
    assert call["args"]["originalFunctionCall"]["args"] == {"goal": ""}
    assert call["args"]["toolConfirmation"]["hint"] == "Remove the goal?"

    _answer(chat_app, call["id"], confirmed=True, context_id="goal-remove")

    assert mock_server._get_goal(chat_data)["goal"] is None


def test_remember_stores_a_memory_from_this_chat(chat_app, chat_data) -> None:
    """The mock has no model to decide to call remember, so a message
    starting with "remember:" does what the agent's tool does."""
    text = "The booking tool rejects dates in the past."

    reply = _streamed_text(
        _say(chat_app, f"remember: {text}", context_id="learn-1")
    )

    row = next(x for x in chat_data.memories if x["text"] == text)
    assert row["source"] == "learn-1"
    assert row["id"] in {
        r["id"] for r in mock_server._list_memories(chat_data)["memories"]
    }
    assert "Memory card" in reply

    again = _streamed_text(
        _say(chat_app, f"remember: {text}", context_id="learn-2")
    )
    assert "already" in again
    assert [x["text"] for x in chat_data.memories].count(text) == 1


def test_get_task_replays_the_turn(chat_app) -> None:
    """The dashboard refetches a task once the turn ends and rebuilds the bubble
    from it, reading the prose off `artifacts` and the turns off `history`."""
    results = _say(chat_app, "hello again", context_id="replay")

    task = _rpc(chat_app, "GetTask", {"id": results[0]["task"]["id"]}).json()[
        "result"
    ]

    assert task["status"]["state"] == "TASK_STATE_COMPLETED"
    assert task["artifacts"][0]["parts"][0]["text"] == _streamed_text(results)
    assert [m["role"] for m in task["history"]] == ["ROLE_USER"]


def test_get_task_answers_the_v0_3_spelling_too(chat_app) -> None:
    """The UI proxy issues a `GetTask` of its own for artifact repair, and its
    `_STREAMING_METHODS` shows both dialects reach this endpoint."""
    task_id = _say(chat_app, "hello", context_id="dialect")[0]["task"]["id"]

    assert (
        _rpc(chat_app, "tasks/get", {"id": task_id}).json()["result"]["id"]
        == task_id
    )


def test_cancelling_marks_the_task_cancelled(chat_app) -> None:
    task_id = _say(chat_app, "hello", context_id="cancel")[0]["task"]["id"]

    task = _rpc(chat_app, "CancelTask", {"id": task_id}).json()["result"]

    assert task["status"]["state"] == "TASK_STATE_CANCELED"


def test_an_unmocked_method_is_an_error_not_an_empty_stream(chat_app) -> None:
    """Nothing calls resubscribe yet. An empty stream renders as a reply that
    never arrives; a JSON-RPC error names the gap instead."""
    body = _rpc(chat_app, "SubscribeToTask", {"id": "whatever"}).json()

    assert body["error"]["code"] == -32601
    assert "SubscribeToTask" in body["error"]["message"]


def test_an_unknown_task_is_reported_rather_than_invented(chat_app) -> None:
    assert "error" in _rpc(chat_app, "GetTask", {"id": "no-such-task"}).json()


# --------------------------------------------------------------------------- #
# Verification results, and the diagnosis the dashboard makes of them          #
# --------------------------------------------------------------------------- #


def test_no_sighting_is_diagnosed_by_default() -> None:
    """The verification pass is off by default and runs only for an agent
    attached with `--verification`, so occurrences in a default deployment carry
    no verification analysis."""
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())
    assert all(not o["analyses"] for o in built["occurrences"])


def test_the_knob_produces_results_the_agent_model_accepts() -> None:
    from ambient_quality_agent.tools.insights.models import (
        VERIFICATION_ANALYSIS_KEY,
        ClusterVerification,
    )

    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, verified_rate=1.0
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())

    assert built["occurrences"]
    for occurrence in built["occurrences"]:
        analysis = occurrence["analyses"][VERIFICATION_ANALYSIS_KEY]
        verification = ClusterVerification.model_validate(analysis)
        assert verification.explanation
        # A rejected cluster produces no insight, so a sighting carrying that
        # verdict is a state the pipeline cannot reach.
        assert verification.valid


def test_the_explanation_describes_the_sighting_it_is_attached_to() -> None:
    """Composed from the defect rather than written separately, so the prose and
    the rubrics under it cannot describe two different defects -- the failure a
    hand-written fixture makes and nobody notices, since each half reads fine."""
    from ambient_quality_agent.tools.insights.models import (
        VERIFICATION_ANALYSIS_KEY,
    )

    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, verified_rate=1.0
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())

    for occurrence in built["occurrences"]:
        analysis = occurrence["analyses"][VERIFICATION_ANALYSIS_KEY]
        assert occurrence["label"] in analysis["explanation"]


def test_the_knob_changes_the_analyses_and_nothing_else() -> None:
    """So one seed is one deployment at any rate, and its diagnosed and
    undiagnosed renderings can be put side by side. The verification draws from
    a stream of its own for this: taken from the shared one, they shifted a case
    id sampled into an investigation's event prose."""
    kwargs = {"days": 7, "runs_per_day": 2, "seed": 5, "anchor": _ANCHOR}
    plain = mock_data.build_dataset(
        mock_data.Scenario(**kwargs), mock_data.load_mock_config()
    )
    verified = mock_data.build_dataset(
        mock_data.Scenario(**kwargs, verified_rate=1.0),
        mock_data.load_mock_config(),
    )

    assert plain["runs"] == verified["runs"]
    assert plain["insights"] == verified["insights"]
    without = lambda d: [  # noqa: E731
        {k: v for k, v in o.items() if k != "analyses"}
        for o in d["occurrences"]
    ]
    assert without(plain) == without(verified)


def test_a_run_event_names_the_same_cases_in_any_process() -> None:
    """`hash()` salts strings per process, so the built-in made this one field
    differ between two runs of the same seed -- quietly breaking `--seed` and
    `MOCK_KEEP`, whose purpose is a fixed fixture to compare renderings against.
    This test cannot catch a regression on its own (one process, one salt), so
    it pins the derivation instead."""
    first = mock_data._compute_stable_case_id("some-defect", 12)
    assert first == mock_data._compute_stable_case_id("some-defect", 12)
    assert first != mock_data._compute_stable_case_id("some-defect", 13)
    # Fixed by construction, not merely stable within this interpreter.
    assert first == "6386f5"


# --------------------------------------------------------------------------- #
# The goal and the memories                                                   #
# --------------------------------------------------------------------------- #


def test_the_document_paths_match_the_agent() -> None:
    """The mock restates them rather than importing the agent. Nothing but this
    holds the copies level, and a rename would leave the config page linking at
    a path nothing is stored under."""
    from ambient_quality_agent.tools.documents import (
        agent_scope,
        goal,
        memories,
    )

    assert mock_server.GOAL_OBJECT == goal.GOAL_OBJECT
    assert mock_server.MEMORIES_PREFIX == memories.MEMORIES_PREFIX
    assert mock_server.AGENTS_PREFIX == agent_scope.AGENT_DOCUMENTS_PREFIX
    assert mock_server.MAX_MEMORY_CHARS == memories.MAX_MEMORY_CHARS


def test_the_generated_memory_ids_are_the_agents(dataset) -> None:
    """A dashboard delete addresses a memory by id, so a fixture whose ids
    were derived differently would exercise a delete that cannot happen."""
    from ambient_quality_agent.tools.documents.memories import (
        compute_memory_id,
    )

    assert dataset["memories"]
    for row in dataset["memories"]:
        assert row["id"] == compute_memory_id(row["text"])


def test_the_goal_is_served_and_replaced(dataset) -> None:
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    assert mock_server._get_goal(data)["goal"].startswith(
        "The travel desk agent"
    )

    assert mock_server._set_goal(data, {"goal": "  A new goal.  "}) == {
        "goal": "A new goal.",
        "version": mock_server._compute_goal_version("A new goal."),
    }
    assert mock_server._get_goal(data)["goal"] == "A new goal."
    assert mock_server._get_goal(data)[
        "version"
    ] == mock_server._compute_goal_version("A new goal.")


def test_goal_versions_follow_every_save(dataset) -> None:
    """The mock keeps the history the agent keeps, so restoring a goal from the
    Goals card can be tried locally."""
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    original = mock_server._get_goal(data)["goal"]
    [only] = mock_server._list_goal_versions(data)["versions"]
    assert (only["text"], only["active"]) == (original, True)
    assert set(only) == {
        "version",
        "text",
        "created_at",
        "last_activated_at",
        "active",
    }

    mock_server._set_goal(data, {"goal": "A new goal."})
    mock_server._set_goal(data, {"goal": original})

    versions = mock_server._list_goal_versions(data)["versions"]
    assert [(v["text"], v["active"]) for v in versions] == [
        (original, True),
        ("A new goal.", False),
    ]
    assert versions[0]["version"] == mock_server._compute_goal_version(original)
    assert versions[0]["created_at"] == only["created_at"]


def test_the_mock_goal_rules_match_the_agent() -> None:
    """The mock restates the version id rather than importing it; a goal
    must get the same id in both."""
    from ambient_quality_agent.tools.documents import goal

    for text in ("A new goal.", "  padded \n", "é" * 10):
        assert mock_server._compute_goal_version(
            text
        ) == goal.compute_goal_version(text)


def test_an_oversized_goal_is_refused_here_too(dataset) -> None:
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    result = mock_server._set_goal(
        data, {"goal": "x" * (mock_server.GOAL_MAX_BYTES + 1)}
    )
    assert "8 KiB" in result["error"]


def test_an_empty_goal_removes_it_here_too(dataset) -> None:
    """As in the agent: saving an empty goal leaves no goal, and the removed
    text stays a version that can be restored."""
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    mock_server._set_goal(data, {"goal": "The real goal."})

    assert mock_server._set_goal(data, {"goal": "   "}) == {
        "goal": "",
        "version": None,
    }

    assert mock_server._get_goal(data)["goal"] is None
    versions = mock_server._list_goal_versions(data)["versions"]
    assert "The real goal." in [v["text"] for v in versions]
    assert not any(v["active"] for v in versions)


def test_memories_are_served_newest_first(dataset) -> None:
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    rows = mock_server._list_memories(data)["memories"]
    assert [r["created_at"] for r in rows] == sorted(
        (r["created_at"] for r in rows), reverse=True
    )
    assert set(rows[0]) == {"id", "text", "source", "created_at"}


def test_deleting_a_memory_mutates_the_dataset(dataset) -> None:
    """Not `{"ok": true}` over an unchanged fixture: the row would come back on
    the next read and the delete would look broken when the mock was."""
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    rows = mock_server._list_memories(data)["memories"]
    target = rows[0]["id"]

    assert mock_server._delete_memory(data, {"memory_id": target}) == {
        "deleted": True
    }

    remaining = [r["id"] for r in mock_server._list_memories(data)["memories"]]
    assert target not in remaining
    assert len(remaining) == len(rows) - 1


def test_deleting_an_unknown_memory_reports_it(dataset) -> None:
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    assert "error" in mock_server._delete_memory(data, {"memory_id": "nope"})


def test_the_health_vocabulary_is_the_agents(dataset) -> None:
    """The hand-copy problem again: a verdict renamed in the agent and forgotten
    here would reach the badge as a state it has no branch for."""
    from ambient_quality_agent.tools.investigations import health, models

    assert mock_server.WATCHING == health.WATCHING
    assert mock_server.OVERDUE == health.OVERDUE
    assert mock_server.NEVER == health.NEVER
    assert mock_server.FAILING == health.FAILING
    assert mock_server.DISABLED == health.DISABLED
    assert mock_server.OVERDUE_FACTOR == health.OVERDUE_FACTOR
    assert (
        mock_server.MIN_INTERVALS_FOR_OVERDUE
        == health.MIN_INTERVALS_FOR_OVERDUE
    )
    assert (
        mock_server.SCHEDULED_GRACE_SECONDS
        == models.SCHEDULED_INVESTIGATION_GRACE_MINUTES * 60
    )
    assert (
        mock_server.STALE_AFTER_SECONDS == models.STALE_IN_FLIGHT_MINUTES * 60
    )
    assert mock_server.IN_FLIGHT == {s.value for s in health.IN_FLIGHT}


def test_the_cancel_vocabulary_is_the_agents() -> None:
    from ambient_quality_agent.core.investigation import model

    assert mock_server.CANCELLED_EVENT_TEXT == model.CANCELLED_EVENT_TEXT


def test_a_cancelled_investigation_stays_cancelled(dataset) -> None:
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=1)
    investigation_id = mock_server._schedule_investigation(data)[
        "investigation_id"
    ]

    cancelled = mock_server._cancel_investigation(data, investigation_id)
    data.settle_due(dt.datetime.now(dt.UTC) + dt.timedelta(seconds=60))

    assert cancelled["status"] == "cancelled"
    stored = data.get_stored_investigation(investigation_id)
    assert stored["status"] == "cancelled"
    assert stored["events"][-1]["source"] == "cancel"
    refused = mock_server._cancel_investigation(data, investigation_id)
    assert "already finished" in refused["error"]
    assert "status" not in refused


def test_health_answers_in_the_shape_the_badge_reads(dataset) -> None:
    """Crude verdict, exact envelope: the badge reads these keys whichever
    server answered, so a missing one is a broken card, not a wrong color."""
    from ambient_quality_agent.tools.investigations import health

    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    payload = mock_server._get_ambient_health(data)

    assert set(payload) == {f.name for f in dataclasses.fields(health.Health)}
    assert payload["reason"]
    # The generated month has finished sweeps and open insights, so the badge
    # has something to say about both.
    assert payload["last_investigation"]["investigation_id"]
    assert payload["open_findings"] > 0
    assert payload["worst_finding"]["insight_id"]


def test_the_mock_formats_the_last_investigation_as_the_engine_does(
    dataset,
) -> None:
    """The badge reads one shape whichever server answered, so the mirrored
    formatter has to agree with the engine's field for field -- including the
    counts that keep errored evaluations out of the pass rate."""
    from ambient_quality_agent.tools.investigations import health

    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    finished = [r for r in data.runs if r.get("finished_at")]
    newest = max(finished, key=lambda r: str(r["finished_at"]))

    assert mock_server._format_last_investigation(
        newest
    ) == health._format_last_investigation(newest)

    # And on the sweep the two formulas disagree about, which the generated
    # month does not contain: every evaluation errored, so nothing was judged.
    outage = copy.deepcopy(newest)
    outage["counters"].update(
        trajectories_eval_passed=0,
        trajectories_eval_failed=0,
        trajectories_eval_errored=outage["counters"]["trajectories_evaluated"],
    )
    mirrored = mock_server._format_last_investigation(outage)

    assert mirrored == health._format_last_investigation(outage)
    assert mirrored["pass_rate"] is None
    assert mirrored["trajectories_errored"] > 0


def test_a_sweep_in_flight_reads_as_watching_and_says_it_is_running(
    dataset,
) -> None:
    """The lever the mock exists to give: ▶ Run investigation changes what the
    badge says, and it settles back on its own. A running sweep is the loop
    turning, so the verdict stays `watching`, as the agent decides it."""
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    # The generator leaves its newest sweep running; settle it so the fixture
    # starts from rest.
    for run in data.runs:
        if str(run.get("status")) in mock_server.IN_FLIGHT:
            run.update(
                {
                    "status": "done",
                    "finished_at": mock_server._format_utc_now_iso(),
                }
            )
    assert (
        mock_server._get_ambient_health(data)["verdict"] == mock_server.WATCHING
    )

    _schedule_investigation_without_settling(data)

    running = mock_server._get_ambient_health(data)
    assert running["verdict"] == mock_server.WATCHING
    assert running["reason"] == "1 investigation running now."
    assert len(running["ongoing_investigations"]) == 1


def test_health_with_no_finished_run_is_never() -> None:
    empty = {"runs": [], "insights": [], "version": mock_server.DATASET_VERSION}
    data = mock_server.Dataset(empty)
    assert mock_server._get_ambient_health(data)["verdict"] == mock_server.NEVER


def test_a_stale_sweep_does_not_count_as_running(dataset) -> None:
    """The fixture's newest sweep is left in flight and is never settled. Past
    the stale limit it is not ongoing, so the verdict is decided by the
    scheduled sweeps that finished: on time while the newest finish is
    recent, overdue once they have stopped arriving."""
    data = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    stale = _ANCHOR - dt.timedelta(seconds=mock_server.STALE_AFTER_SECONDS + 60)
    for run in data.runs:
        if str(run.get("status")) in mock_server.IN_FLIGHT:
            run["created_at"] = stale.isoformat()

    on_time = mock_server._get_ambient_health(data, now=_ANCHOR)
    stopped = mock_server._get_ambient_health(
        data, now=_ANCHOR + dt.timedelta(days=2)
    )

    assert on_time["verdict"] == mock_server.WATCHING
    assert on_time["reason"] == (
        "Scheduled investigations are arriving about every 6h."
    )
    assert on_time["ongoing_investigations"] == []
    assert on_time["max_age_hours"] == pytest.approx(12.0, abs=0.2)
    assert stopped["verdict"] == mock_server.OVERDUE
    assert stopped["reason"].endswith("they usually arrive every 6h.")


def _schedule_investigation_without_settling(data) -> None:
    """Queues an investigation and keeps it pending without settling.

    Args:
        data: Mock Dataset instance to queue the run on.
    """
    mock_server._schedule_investigation(data)
    data._settling.clear()


# --------------------------------------------------------------------------- #
# The source snapshot                                                          #
# --------------------------------------------------------------------------- #


def test_the_publishing_caps_are_the_agents() -> None:
    """The hand-copy problem once more. `--source-dir` counts a real tree under
    these, so a cap that drifted would put the card's amber "truncated" note at
    a size a deployment never reaches."""
    from ambient_quality_agent.tools.source_code import snapshot

    assert mock_data.MAX_FILE_BYTES == snapshot.MAX_FILE_BYTES
    assert mock_data.MAX_SNAPSHOT_BYTES == snapshot.MAX_SNAPSHOT_BYTES


def test_the_source_card_reads_a_published_snapshot(served) -> None:
    """A deployment publishes at deploy time, so the card displays the
    published snapshot."""
    body = mock_server._get_source_snapshot(served)

    assert body["available"] is True
    assert body["revision"]
    assert body["file_count"] > 0
    assert body["uri"].endswith(f"/{body['revision']}/manifest.json")


def test_an_unpublished_deployment_is_the_other_card() -> None:
    built = mock_data.build_dataset(
        mock_data.Scenario(days=2, runs_per_day=1, source_published=False),
        mock_data.load_mock_config(),
    )

    body = mock_server._get_source_snapshot(mock_server.Dataset(built))

    assert body["available"] is False
    assert mock_server.MOCK_SOURCE_BUCKET in body["reason"]


def test_a_source_directory_is_summarized_as_itself(tmp_path) -> None:
    """The point of `--source-dir`: the counts are that tree's, not invented."""
    (tmp_path / "pkg").mkdir()
    (tmp_path / "pkg" / "agent.py").write_text("x" * 100)
    (tmp_path / "README.md").write_text("y" * 50)
    (tmp_path / ".git").mkdir()
    (tmp_path / ".git" / "HEAD").write_text("ignored")

    built = mock_data.build_dataset(
        mock_data.Scenario(days=2, runs_per_day=1, source_dir=str(tmp_path)),
        mock_data.load_mock_config(),
    )

    assert built["source"]["file_count"] == 2
    assert built["source"]["total_bytes"] == 150
    assert built["source"]["agent_directory"] == tmp_path.name


def test_a_file_over_the_cap_is_reported_as_truncated(tmp_path) -> None:
    """The amber state a synthesized fixture never reaches."""
    (tmp_path / "big.bin").write_bytes(b"z" * (mock_data.MAX_FILE_BYTES + 1))
    (tmp_path / "small.py").write_text("ok")

    built = mock_data.build_dataset(
        mock_data.Scenario(days=2, runs_per_day=1, source_dir=str(tmp_path)),
        mock_data.load_mock_config(),
    )

    assert built["source"]["truncated_files"] == 1
    assert built["source"]["total_bytes"] == mock_data.MAX_FILE_BYTES + 2


# --------------------------------------------------------------------------- #
# Recorded root causes                                                         #
# --------------------------------------------------------------------------- #


def test_no_insight_is_diagnosed_by_default() -> None:
    """Verifies generated datasets contain no root causes when root_cause_rate is 0.0."""
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())

    assert built["root_causes"] == []
    assert all(not i["has_root_cause"] for i in built["insights"])


def test_the_knob_produces_records_the_agent_model_accepts() -> None:
    from ambient_quality_agent.tools.insights.models import RootCause

    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, root_cause_rate=1.0
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())

    assert built["root_causes"]
    for record in built["root_causes"]:
        parsed = RootCause.model_validate(record)
        assert parsed.summary
        assert parsed.edits
        assert parsed.edits[0].before and parsed.edits[0].after


def test_a_diagnosed_insight_is_marked_in_the_list_view() -> None:
    """Verifies has_root_cause on insights matches the presence of root-cause records."""
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, root_cause_rate=1.0
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())

    diagnosed = {r["insight_id"] for r in built["root_causes"]}
    marked = {i["insight_id"] for i in built["insights"] if i["has_root_cause"]}
    assert marked == diagnosed


def test_a_record_names_a_sighting_the_dataset_holds() -> None:
    """Verifies root causes reference the most recent occurrence of each insight."""
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, root_cause_rate=1.0
    )
    built = mock_data.build_dataset(scenario, mock_data.load_mock_config())

    newest: dict[str, dict[str, Any]] = {}
    for occurrence in built["occurrences"]:
        current = newest.get(occurrence["insight_id"])
        if current is None or occurrence["created_at"] > current["created_at"]:
            newest[occurrence["insight_id"]] = occurrence
    for record in built["root_causes"]:
        assert (
            record["occurrence_id"]
            == newest[record["insight_id"]]["occurrence_id"]
        )


def test_the_knob_changes_the_root_causes_and_nothing_else() -> None:
    """Verifies root_cause_rate does not alter runs, occurrences, or other insight fields."""
    kwargs = {"days": 7, "runs_per_day": 2, "seed": 5, "anchor": _ANCHOR}
    plain = mock_data.build_dataset(
        mock_data.Scenario(**kwargs), mock_data.load_mock_config()
    )
    diagnosed = mock_data.build_dataset(
        mock_data.Scenario(**kwargs, root_cause_rate=1.0),
        mock_data.load_mock_config(),
    )

    assert plain["runs"] == diagnosed["runs"]
    assert plain["occurrences"] == diagnosed["occurrences"]
    without = lambda d: [  # noqa: E731
        {
            k: v
            for k, v in i.items()
            if k not in {"has_root_cause", "root_cause_context_ids"}
        }
        for i in d["insights"]
    ]
    assert without(plain) == without(diagnosed)


# --------------------------------------------------------------------------- #
# ...and what the server does with them                                        #
# --------------------------------------------------------------------------- #
# Verify the mock server endpoints expose root-cause records matching the production API.


@pytest.fixture(scope="module")
def diagnosed_served() -> Any:
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, root_cause_rate=1.0
    )
    return mock_server.Dataset(
        mock_data.build_dataset(scenario, mock_data.load_mock_config()),
        settle_seconds=0,
    )


def _diagnosed_insight_id(served: Any) -> str:
    """Return the ID of an insight that has a recorded root cause.

    Args:
        served: Mock server dataset fixture.

    Returns:
        Insight ID string.
    """
    return next(i["insight_id"] for i in served.insights if i["has_root_cause"])


def test_get_insight_serves_the_records_for_the_insight(
    diagnosed_served,
) -> None:
    insight_id = _diagnosed_insight_id(diagnosed_served)
    detail = mock_server._get_insight(
        diagnosed_served, {"insight_id": insight_id}
    )

    assert detail["root_causes"]
    assert all(r["insight_id"] == insight_id for r in detail["root_causes"])
    assert all("summary" in r and "edits" in r for r in detail["root_causes"])


def test_each_record_is_attached_to_the_sighting_it_names(
    diagnosed_served,
) -> None:
    insight_id = _diagnosed_insight_id(diagnosed_served)
    detail = mock_server._get_insight(
        diagnosed_served, {"insight_id": insight_id}
    )

    attached = [
        (o["occurrence_id"], record)
        for o in detail["occurrences"]
        for record in o["root_causes"]
    ]
    assert attached, "the generator writes against the newest sighting"
    assert all(o_id == record["occurrence_id"] for o_id, record in attached)


def test_a_record_carries_its_edit_count(diagnosed_served) -> None:
    """Verify edit_count is present to match production serialization."""
    insight_id = _diagnosed_insight_id(diagnosed_served)
    detail = mock_server._get_insight(
        diagnosed_served, {"insight_id": insight_id}
    )

    for record in detail["root_causes"]:
        assert record["edit_count"] == len(record["edits"])


def test_declining_the_edits_drops_the_code_and_keeps_the_count(
    diagnosed_served,
) -> None:
    insight_id = _diagnosed_insight_id(diagnosed_served)
    declined = mock_server._get_insight(
        diagnosed_served, {"insight_id": insight_id, "include_edits": False}
    )

    for record in declined["root_causes"]:
        assert record["edit_count"] >= 1
        for edit in record["edits"]:
            assert "before" not in edit and "after" not in edit
            # Verify file location metadata is preserved when diff bodies are stripped.
            assert edit["path"] and edit["start_line"]


def test_the_list_filters_on_has_root_cause(diagnosed_served) -> None:
    every = mock_server._list_insights(diagnosed_served, {})["total"]
    diagnosed = mock_server._list_insights(
        diagnosed_served, {"has_root_cause": "true"}
    )
    undiagnosed = mock_server._list_insights(
        diagnosed_served, {"has_root_cause": "false"}
    )

    assert diagnosed["total"] + undiagnosed["total"] == every
    assert diagnosed["total"] > 0
    assert all(i["has_root_cause"] for i in diagnosed["insights"])
    assert not any(i["has_root_cause"] for i in undiagnosed["insights"])


def test_an_empty_has_root_cause_filters_nothing(diagnosed_served) -> None:
    """Verify an empty sentinel disables root-cause filtering."""
    every = mock_server._list_insights(diagnosed_served, {})["total"]
    filtered = mock_server._list_insights(
        diagnosed_served, {"has_root_cause": ""}
    )
    assert filtered["total"] == every


def test_an_unreadable_has_root_cause_is_refused(diagnosed_served) -> None:
    page = mock_server._list_insights(
        diagnosed_served, {"has_root_cause": "maybe"}
    )
    assert "invalid has_root_cause" in page["error"]


def _dataset_with_records(records: list[dict[str, Any]]) -> Any:
    """Build a Dataset holding only root-cause records.

    Args:
        records: Root-cause record dictionaries to serve.

    Returns:
        Mock server Dataset.
    """
    return mock_server.Dataset(
        {"version": mock_server.DATASET_VERSION, "root_causes": records},
        settle_seconds=0,
    )


def _record(
    root_cause_id: str, occurrence_id: str, created_at: str
) -> dict[str, Any]:
    """Build a root-cause record carrying only the fields dedup reads.

    Args:
        root_cause_id: Record identifier, the tie-break on equal timestamps.
        occurrence_id: Sighting the record diagnoses.
        created_at: ISO timestamp the record was written at.

    Returns:
        Root-cause record dictionary.
    """
    return {
        "root_cause_id": root_cause_id,
        "insight_id": "ins-1",
        "occurrence_id": occurrence_id,
        "created_at": created_at,
    }


def test_only_the_newest_record_per_sighting_is_served() -> None:
    """The dashboard's "latest of N" note reads this, so it must dedup as the
    reader's QUALIFY does."""
    data = _dataset_with_records(
        [
            _record("rc-old", "occ-1", "2026-06-01T00:00:00Z"),
            _record("rc-new", "occ-1", "2026-06-02T00:00:00Z"),
            _record("rc-other", "occ-2", "2026-06-03T00:00:00Z"),
        ]
    )

    served = data.list_root_causes("ins-1")

    assert [r["root_cause_id"] for r in served] == ["rc-other", "rc-new"]


def test_records_written_in_the_same_instant_resolve_to_the_lowest_id() -> None:
    """Matches the reader's `ORDER BY created_at DESC, root_cause_id`."""
    data = _dataset_with_records(
        [
            _record("rc-b", "occ-1", "2026-06-01T00:00:00Z"),
            _record("rc-a", "occ-1", "2026-06-01T00:00:00Z"),
        ]
    )

    assert [r["root_cause_id"] for r in data.list_root_causes("ins-1")] == [
        "rc-a"
    ]


def test_an_undiagnosed_dataset_serves_an_empty_records_list(served) -> None:
    """Verify unrecorded root causes return empty lists rather than missing keys."""
    insight_id = served.insights[0]["insight_id"]
    detail = mock_server._get_insight(served, {"insight_id": insight_id})

    assert detail["root_causes"] == []
    assert all(o["root_causes"] == [] for o in detail["occurrences"])


# --------------------------------------------------------------------------- #
# The case conversation                                                        #
# --------------------------------------------------------------------------- #


def test_the_payload_vocabulary_is_the_agents() -> None:
    """The hand-copy problem once more: the dashboard branches on these, so a
    status the mock invented would demo a state production cannot produce."""
    from ambient_quality_agent.tools.trajectories import bundles

    assert mock_server.NOT_ARCHIVED == bundles.NOT_ARCHIVED


def test_a_generated_turn_is_a_real_conversation_turn() -> None:
    """Built by hand here rather than through the model, so the shape is pinned
    against the SDK type the payload table actually holds."""
    from agentplatform._genai.types.evals import ConversationTurn

    case = mock_server._build_conversation("case-abc123", _ANCHOR)

    for turn in case["steps"]:
        parsed = ConversationTurn.model_validate(turn)
        assert parsed.events


def test_a_conversation_is_the_same_on_every_read() -> None:
    """Derived from the id rather than stored, so it has to be stable -- the
    page is re-read on every navigation."""
    assert mock_server._build_conversation(
        "case-abc123", _ANCHOR
    ) == mock_server._build_conversation("case-abc123", _ANCHOR)


def test_a_tool_call_sits_between_the_text_around_it() -> None:
    """The interleaving is the thing the dashboard renders and the thing a flat
    two-table copy cannot express."""
    events = mock_server._build_conversation("case-abc123", _ANCHOR)["steps"][
        0
    ]["events"]
    kinds = [next(iter(e["content"]["parts"][0])) for e in events]

    assert kinds.index("function_call") > kinds.index("text")
    assert kinds.index("function_response") < len(kinds) - 1


def test_some_conversations_attach_a_receipt_as_ingestion_stores_it() -> None:
    """Verifies that mock conversations include receipt attachments with valid
    SDK schemas and `TrajectoryFileStore` URIs so the dashboard file-chip path
    is exercised."""
    from agentplatform._genai.types.evals import ConversationTurn
    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TRAJECTORY_FILES_PREFIX,
    )

    assert mock_server.TRAJECTORY_FILES_PREFIX == TRAJECTORY_FILES_PREFIX
    uri = re.compile(
        rf"gs://{re.escape(mock_server.MOCK_JOBS_BUCKET)}/"
        rf"{re.escape(TRAJECTORY_FILES_PREFIX)}travel_desk_agent/"
        r"\d{4}-\d{2}-\d{2}/[0-9a-f]{64}"
    )
    receipts = []
    for n in range(60):
        for turn in mock_server._build_conversation(f"case-{n:06x}", _ANCHOR)[
            "steps"
        ]:
            for event in turn["events"]:
                files = [
                    p for p in event["content"]["parts"] if "file_data" in p
                ]
                if files:
                    ConversationTurn.model_validate(turn)
                    assert event["author"] == "user"
                    receipts.extend(files)

    assert receipts
    for part in receipts:
        assert uri.fullmatch(part["file_data"]["file_uri"])
        assert part["file_data"]["mime_type"] == "image/jpeg"


def test_both_degradations_are_reachable() -> None:
    """A conversation nobody archived and one whose turns expired, neither of
    which a healthy fixture would otherwise show."""
    seen = {
        mock_server._build_conversation(f"case-{n:06x}", _ANCHOR)["status"]
        for n in range(200)
    }
    assert mock_server.NOT_ARCHIVED in seen

    expired = [
        c
        for n in range(200)
        if (c := mock_server._build_conversation(f"case-{n:06x}", _ANCHOR))[
            "step_count"
        ]
        > c["steps_returned"]
    ]
    assert expired


def test_the_trajectory_bundle_route_answers_the_shape_the_agent_does(
    served,
) -> None:
    trajectory_id = served.occurrences[0]["trajectory_ids"][0]

    body = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": trajectory_id,
            "investigation_id": served.occurrences[0]["investigation_id"],
        },
    )

    assert set(body["trajectory_bundle"]) >= {
        "trajectory_id",
        "status",
        "step_count",
        "steps_returned",
        "steps",
        "agents",
        "recorded_at",
    }
    assert (
        body["trajectory_bundle"]["trajectory"]["trajectory_id"]
        == trajectory_id
    )


def _build_expected_findings(
    dataset: dict[str, Any], trajectory_id: str
) -> list[dict[str, Any]]:
    """Builds a conversation's findings with the agent's own rule.

    Args:
        dataset: The generated dataset, in which no insight is merged.
        trajectory_id: The conversation.

    Returns:
        What `TrajectoryReader.list_trajectory_findings` answers for the
        generated occurrences, as JSON-safe dictionaries.
    """
    labels = {i["insight_id"]: i["label"] for i in dataset["insights"]}
    listing = sorted(
        (
            InsightOccurrence.model_validate(o)
            for o in dataset["occurrences"]
            if o["insight_id"] and trajectory_id in o["trajectory_ids"]
        ),
        key=lambda o: o.occurrence_id,
    )
    listing.sort(key=lambda o: o.created_at, reverse=True)
    return [
        finding.model_dump(mode="json")
        for occurrence in listing
        for finding in build_trajectory_findings(
            trajectory_id,
            insight_id=occurrence.insight_id or "",
            insight_label=labels.get(occurrence.insight_id or "", ""),
            occurrence_id=occurrence.occurrence_id,
            investigation_id=occurrence.investigation_id,
            created_at=occurrence.created_at,
            examples=occurrence.examples,
        )
    ]


def test_the_served_bundle_carries_the_findings_the_agent_would(
    dataset,
) -> None:
    """The server repeats the agent's rule by hand; this holds the two level
    over every conversation an occurrence lists."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    listed = sorted(
        {t for o in dataset["occurrences"] for t in o["trajectory_ids"]}
    )
    with_words = without_words = 0

    for trajectory_id in listed:
        findings = mock_server._get_trajectory_bundle(
            served, {"trajectory_id": trajectory_id, "include_findings": True}
        )["trajectory_bundle"]["findings"]

        assert findings == _build_expected_findings(dataset, trajectory_id)
        assert findings, trajectory_id
        with_words += any(f["expected_behavior"] for f in findings)
        without_words += any(f["expected_behavior"] is None for f in findings)

    # The generated set shows both cases the page has to draw: a finding with
    # its words, and a conversation listed as evidence without them.
    assert with_words and without_words


def test_the_served_findings_come_only_when_asked(served) -> None:
    trajectory_id = served.occurrences[0]["trajectory_ids"][0]

    for args in ({}, {"include_findings": False}, {"include_findings": "1"}):
        bundle = mock_server._get_trajectory_bundle(
            served, {"trajectory_id": trajectory_id, **args}
        )["trajectory_bundle"]
        assert "findings" not in bundle


def test_a_conversation_no_occurrence_lists_has_no_served_finding(
    served,
) -> None:
    """Empty, which is "nothing stored" and not "passed"."""
    bundle = mock_server._get_trajectory_bundle(
        served, {"trajectory_id": "case-nobody", "include_findings": True}
    )["trajectory_bundle"]

    assert bundle["findings"] == []


def test_the_trajectory_file_conversation_returns_its_finding(dataset) -> None:
    """The findings do not depend on the format of the conversation."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    (occurrence,) = [
        o
        for o in dataset["occurrences"]
        if mock_server.ATIF_TRAJECTORY_ID in o["trajectory_ids"]
    ]

    bundle = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": mock_server.ATIF_TRAJECTORY_ID,
            "investigation_id": occurrence["investigation_id"],
            "include_findings": True,
        },
    )["trajectory_bundle"]

    assert bundle["format"] == "atif"
    assert bundle["findings"]
    assert {f["insight_id"] for f in bundle["findings"]} == {
        occurrence["insight_id"]
    }
    assert {f["investigation_id"] for f in bundle["findings"]} == {
        occurrence["investigation_id"]
    }


def test_a_served_finding_of_a_merged_insight_names_its_target(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    occurrence = dataset["occurrences"][0]
    duplicate = occurrence["insight_id"]
    target = next(
        i for i in dataset["insights"] if i["insight_id"] != duplicate
    )
    assert mock_server._merge_insight(
        served,
        {"insight_id": duplicate, "target_insight_id": target["insight_id"]},
    ) == {"merged": True}

    findings = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": occurrence["trajectory_ids"][0],
            "include_findings": True,
        },
    )["trajectory_bundle"]["findings"]

    mine = [
        f for f in findings if f["occurrence_id"] == occurrence["occurrence_id"]
    ]
    assert mine
    assert {(f["insight_id"], f["insight_label"]) for f in mine} == {
        (target["insight_id"], target["label"])
    }
    assert (
        mock_server.TRAJECTORY_FINDINGS_OCCURRENCES
        == trajectory_tools.TRAJECTORY_FINDINGS_OCCURRENCES
    )


def test_a_mock_trajectory_carries_every_sampling_signal() -> None:
    """The dashboard reads the percentiles to say how high a trajectory
    ranked; a mock without them shows a label the engine never sends."""
    trajectory = mock_server._build_mock_trajectory("run-1", "case-1", 2)

    assert set(trajectory["sampling_signals"]) == set(
        SamplingSignals.model_fields
    )
    SamplingSignals.model_validate(trajectory["sampling_signals"])


def test_the_trajectory_bundle_route_needs_an_id() -> None:
    assert "error" in mock_server._get_trajectory_bundle(None, {})


# --------------------------------------------------------------------------- #
# The ATIF trajectory                                                          #
# --------------------------------------------------------------------------- #
# One trajectory id answers with an ATIF bundle, so the demo shows the step
# view. The bundle is a file built from the sample run's producer files by the
# real ingestion path, and the dashboard's unit tests import the same file, so
# neither can show a bundle the agent would not send.

mock_atif_fixture = _load("mock_atif_fixture")


def _build_mock_atif_bundle() -> dict[str, Any]:
    return mock_server._build_atif_bundle()


def test_the_atif_fixture_is_what_real_ingestion_produces() -> None:
    """Rewrite it with `uv run python tools/mock_atif_fixture.py`."""
    built = mock_atif_fixture.format_fixture(mock_atif_fixture.build_fixture())

    assert mock_server.ATIF_FIXTURE_PATH == mock_atif_fixture.FIXTURE_PATH
    assert mock_atif_fixture.FIXTURE_PATH.read_text(encoding="utf-8") == built


def test_the_atif_id_is_the_generators() -> None:
    assert mock_data.ATIF_TRAJECTORY_ID == mock_server.ATIF_TRAJECTORY_ID
    assert mock_atif_fixture.TRAJECTORY_ID == mock_server.ATIF_TRAJECTORY_ID


def test_the_newest_sighting_lists_the_atif_trajectory(served) -> None:
    """So the demo reaches the step view from an insight's trajectory chips."""
    listing = [
        o
        for o in served.occurrences
        if mock_server.ATIF_TRAJECTORY_ID in (o.get("trajectory_ids") or [])
    ]

    assert len(listing) == 1
    assert len(listing[0]["trajectory_ids"]) == listing[0]["trajectory_count"]


def test_the_atif_bundle_route_answers_format_and_atif(served) -> None:
    occurrence = next(
        o
        for o in served.occurrences
        if mock_server.ATIF_TRAJECTORY_ID in (o.get("trajectory_ids") or [])
    )

    body = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": mock_server.ATIF_TRAJECTORY_ID,
            "investigation_id": occurrence["investigation_id"],
        },
    )["trajectory_bundle"]

    assert body["format"] == "atif"
    assert body["atif"]["trajectory_id"] == mock_server.ATIF_TRAJECTORY_ID
    assert body["steps"] == []
    assert body["trajectory"]["ingestion_source"] == "atif_files"
    assert body["trajectory"]["console_url"] == ""


def test_the_atif_bundle_demos_every_row_of_the_step_view() -> None:
    from aqua_atif import get_aqua, list_holders

    bundle = _build_mock_atif_bundle()
    document = bundle["atif"]
    marked = [
        (holder.kind.value, marker)
        for holder in list_holders(document)
        for marker in (get_aqua(holder.value) or {}).get("missing", [])
    ]
    errors = [
        holder.kind.value
        for holder in list_holders(document)
        if (get_aqua(holder.value) or {}).get("error")
    ]
    root = document["steps"]
    results = root[2]["observation"]["results"]
    subagent = document["subagent_trajectories"][0]

    assert {kind for kind, _ in marked} >= {
        "trajectory",
        "step",
        "tool_call",
        "result",
        "subagent_ref",
    }
    assert any(marker["reason"] == "unsupported_type" for _, marker in marked)
    assert {"result", "step"} <= set(errors)
    # The two tool-error conventions: `error`, and `is_error` without and
    # with `error_type`.
    assert results[3]["extra"]["aqua"]["error"]
    assert results[4]["extra"]["aqua"]["error"]
    assert root[3]["observation"]["results"][0]["extra"]["aqua"]["error"]
    assert [r.get("source_call_id") for r in results].count("call_1") == 2
    assert any(r.get("source_call_id") is None for r in results)
    assert (
        subagent["trajectory_id"]
        == (results[2]["subagent_trajectory_ref"][0]["trajectory_id"])
    )
    assert any(s.get("is_copied_context") for s in root)
    assert any(
        s.get("extra", {}).get("context_management", {}).get("boundary")
        == "replace"
        for s in root
    )
    paths = [
        part["source"]["path"]
        for part in root[1]["message"]
        if part.get("type") == "image"
    ]
    assert any(p.startswith("https://") for p in paths)
    assert any(
        e["location"] == "steps[1].message[1]" for e in bundle["attachments"]
    )
    root_checks = [
        c["check_id"] for c in bundle["disabled_checks"] if "" in c["holders"]
    ]
    assert root_checks == ["dropped_content", "unlisted_tool"]


def _call_attachment_route(app: Any, body: dict[str, Any]) -> dict[str, Any]:
    async def call() -> httpx.Response:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as c:
            return await c.post("/trajectories/attachment", json=body)

    return asyncio.run(call()).json()


def test_the_attachment_route_serves_a_listed_copy(app) -> None:
    from ambient_quality_shared.protocol import TRAJECTORY_ATTACHMENT_ROUTE

    assert str(TRAJECTORY_ATTACHMENT_ROUTE) == "trajectories/attachment"
    entries = _build_mock_atif_bundle()["attachments"]
    image = next(e for e in entries if e["media_type"] == "image/png")

    answer = _call_attachment_route(
        app,
        {
            "trajectory_id": mock_server.ATIF_TRAJECTORY_ID,
            "sha256": image["sha256"],
            "location": image["location"],
            "include_bytes": True,
        },
    )

    attachment = answer["attachment"]
    data = base64.b64decode(attachment["data_base64"])
    assert data.startswith(b"\x89PNG\r\n\x1a\n")
    assert hashlib.sha256(data).hexdigest() == image["sha256"]
    assert attachment["media_type"] == "image/png"
    assert attachment["size_bytes"] == len(data)
    assert attachment["uri"] == image["uri"]


def test_the_attachment_route_sends_bytes_only_when_asked(app) -> None:
    entries = _build_mock_atif_bundle()["attachments"]

    answer = _call_attachment_route(
        app,
        {
            "trajectory_id": mock_server.ATIF_TRAJECTORY_ID,
            "sha256": entries[-1]["sha256"],
        },
    )

    assert "data_base64" not in answer["attachment"]


@pytest.mark.parametrize(
    "body",
    [
        {"trajectory_id": "run-42", "sha256": "0" * 64},
        {"trajectory_id": "case-abc123", "sha256": "0" * 64},
        {"trajectory_id": "run-42", "sha256": "../../tasks/x"},
    ],
)
def test_the_attachment_route_refuses_an_unlisted_digest(app, body) -> None:
    answer = _call_attachment_route(app, body)

    assert answer["not_found"] is True
    assert "attachment" not in answer


def test_the_attachment_route_matches_the_location_when_given(app) -> None:
    entries = _build_mock_atif_bundle()["attachments"]

    answer = _call_attachment_route(
        app,
        {
            "trajectory_id": mock_server.ATIF_TRAJECTORY_ID,
            "sha256": entries[0]["sha256"],
            "location": "steps[9].message[0]",
        },
    )

    assert answer["not_found"] is True


def test_the_attachment_route_needs_a_trajectory_id(app) -> None:
    answer = _call_attachment_route(app, {"sha256": "0" * 64})

    assert answer == {"error": "trajectory_id is required"}


# --------------------------------------------------------------------------- #
# The two operator judgements                                                  #
# --------------------------------------------------------------------------- #
# Both mutate the dataset, for the reason `_delete_memory` does: a stub that
# reported success and changed nothing would show the row again on the next
# read, and the button would look broken when it was the mock that was.


@pytest.fixture
def judged(dataset: dict[str, Any]) -> Any:
    """A private copy of the fixture, because these tests write to it."""
    return mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)


def _visible_ids(data: Any) -> list[str]:
    return [
        i["insight_id"]
        for i in mock_server._list_insights(data, {})["insights"]
    ]


def test_the_served_stats_reproduce_the_generators_own_numbers(judged) -> None:
    """The list recomputes the four aggregate fields over the sightings each
    insight owns, so that a merge moves them. Before anything is merged that
    recomputation has to land on exactly what the generator wrote, or every
    card in the demo is wrong by a different amount."""
    generated = {i["insight_id"]: i for i in judged.insights}

    for served_insight in mock_server._list_insights(judged, {})["insights"]:
        original = generated[served_insight["insight_id"]]
        for field in (
            "occurrence_count",
            "trajectory_count",
            "last_investigation_id",
            "last_investigation_at",
        ):
            assert served_insight[field] == original[field], field


def test_a_dismissed_insight_leaves_the_list_and_keeps_its_first_date(
    judged,
) -> None:
    target = _visible_ids(judged)[0]

    assert mock_server._dismiss_insight(judged, {"insight_id": target}) == {
        "dismissed": True
    }
    assert target not in _visible_ids(judged)

    dismissed_at = judged.get_insight(target)["dismissed_at"]
    # Idempotent, as the UPDATE's COALESCE is: a second click is not an error
    # and does not restamp the judgement.
    assert mock_server._dismiss_insight(judged, {"insight_id": target})[
        "dismissed"
    ]
    assert judged.get_insight(target)["dismissed_at"] == dismissed_at


def test_a_dismissed_insight_still_resolves_on_its_own_page(judged) -> None:
    target = _visible_ids(judged)[0]
    mock_server._dismiss_insight(judged, {"insight_id": target})

    detail = mock_server._get_insight(judged, {"insight_id": target})

    assert detail["insight"]["insight_id"] == target


def test_merging_moves_the_duplicates_sightings_into_the_targets_counts(
    judged,
) -> None:
    duplicate, target = _visible_ids(judged)[:2]
    before = mock_server._get_insight(judged, {"insight_id": target})["insight"]
    moved = mock_server._get_insight(judged, {"insight_id": duplicate})[
        "insight"
    ]

    assert mock_server._merge_insight(
        judged, {"insight_id": duplicate, "target_insight_id": target}
    ) == {"merged": True}

    assert duplicate not in _visible_ids(judged)
    after = mock_server._get_insight(judged, {"insight_id": target})["insight"]
    assert (
        after["occurrence_count"]
        == before["occurrence_count"] + moved["occurrence_count"]
    )
    assert (
        after["trajectory_count"]
        == before["trajectory_count"] + moved["trajectory_count"]
    )
    # And the duplicate now owns none of its own, so its page cannot claim
    # evidence its header counts as zero.
    emptied = mock_server._get_insight(judged, {"insight_id": duplicate})
    assert emptied["insight"]["occurrence_count"] == 0
    assert emptied["occurrences"] == []


@pytest.fixture
def judged_diagnosed() -> Any:
    """A writable dataset where some insights are diagnosed and some are not.

    Half-diagnosed on purpose: a merge has to be observable in both directions,
    and at `root_cause_rate=1.0` there is no undiagnosed target to move one into.
    """
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, root_cause_rate=0.5
    )
    return mock_server.Dataset(
        mock_data.build_dataset(scenario, mock_data.load_mock_config()),
        settle_seconds=0,
    )


def test_merging_moves_the_duplicates_diagnosis_with_its_sightings(
    judged_diagnosed,
) -> None:
    """The evidence and the badge fold together. A target that absorbed a
    diagnosed insight's sightings but not its diagnosis would count traces it
    could not explain, and hide the explanation on a page off the list."""
    served = mock_server._list_insights(judged_diagnosed, {})["insights"]
    duplicate = next(i["insight_id"] for i in served if i["has_root_cause"])
    target = next(i["insight_id"] for i in served if not i["has_root_cause"])
    moved = mock_server._get_insight(
        judged_diagnosed, {"insight_id": duplicate}
    )
    assert moved["root_causes"], "the duplicate has to start out diagnosed"

    assert mock_server._merge_insight(
        judged_diagnosed, {"insight_id": duplicate, "target_insight_id": target}
    ) == {"merged": True}

    after = mock_server._get_insight(judged_diagnosed, {"insight_id": target})
    assert len(after["root_causes"]) == len(moved["root_causes"])
    assert after["insight"]["has_root_cause"] is True
    # Each record still names the insight it was written against, so the target
    # does not claim the diagnosis was made about it.
    assert {r["insight_id"] for r in after["root_causes"]} == {duplicate}
    # And the duplicate keeps none, exactly as it keeps none of its sightings.
    emptied = mock_server._get_insight(
        judged_diagnosed, {"insight_id": duplicate}
    )
    assert emptied["root_causes"] == []
    assert emptied["insight"]["has_root_cause"] is False


def test_merging_moves_root_cause_context_ids_with_diagnoses(
    judged_diagnosed,
) -> None:
    """Verifies `root_cause_context_ids` rolls up onto the merge target."""
    served = mock_server._list_insights(judged_diagnosed, {})["insights"]
    duplicate = next(i["insight_id"] for i in served if i["has_root_cause"])
    target = next(i["insight_id"] for i in served if not i["has_root_cause"])
    for record in judged_diagnosed.root_causes:
        if record["insight_id"] == duplicate:
            record["context_id"] = "ctx-dup"

    assert mock_server._get_insight(
        judged_diagnosed, {"insight_id": duplicate}
    )["insight"]["root_cause_context_ids"] == ["ctx-dup"]

    mock_server._merge_insight(
        judged_diagnosed, {"insight_id": duplicate, "target_insight_id": target}
    )

    assert mock_server._get_insight(judged_diagnosed, {"insight_id": target})[
        "insight"
    ]["root_cause_context_ids"] == ["ctx-dup"]
    assert (
        mock_server._get_insight(judged_diagnosed, {"insight_id": duplicate})[
            "insight"
        ]["root_cause_context_ids"]
        == []
    )


def test_the_diagnosed_filter_follows_the_merge_too(judged_diagnosed) -> None:
    """The filter and the badge are one claim; a row the list draws as diagnosed
    has to survive "diagnosed only"."""
    served = mock_server._list_insights(judged_diagnosed, {})["insights"]
    duplicate = next(i["insight_id"] for i in served if i["has_root_cause"])
    target = next(i["insight_id"] for i in served if not i["has_root_cause"])

    mock_server._merge_insight(
        judged_diagnosed, {"insight_id": duplicate, "target_insight_id": target}
    )

    diagnosed = mock_server._list_insights(
        judged_diagnosed, {"has_root_cause": "true"}
    )
    assert target in [i["insight_id"] for i in diagnosed["insights"]]
    undiagnosed = mock_server._list_insights(
        judged_diagnosed, {"has_root_cause": "false"}
    )
    assert target not in [i["insight_id"] for i in undiagnosed["insights"]]


def test_a_chain_flattens_so_one_hop_always_resolves_it(judged) -> None:
    first, second, third = _visible_ids(judged)[:3]

    mock_server._merge_insight(
        judged, {"insight_id": first, "target_insight_id": second}
    )
    mock_server._merge_insight(
        judged, {"insight_id": second, "target_insight_id": third}
    )

    assert judged.get_insight(first)["merged_into_insight_id"] == third
    assert judged.get_insight(second)["merged_into_insight_id"] == third
    assert judged.resolve_owner_id(first) == third


def test_merging_into_a_duplicate_is_refused(judged) -> None:
    """Which is what keeps the chain one hop deep. The dashboard cannot offer
    it -- duplicates are hidden from the list the target is picked from -- but
    these ids arrive over HTTP."""
    duplicate, target, other = _visible_ids(judged)[:3]
    mock_server._merge_insight(
        judged, {"insight_id": duplicate, "target_insight_id": target}
    )

    refused = mock_server._merge_insight(
        judged, {"insight_id": other, "target_insight_id": duplicate}
    )

    assert "error" in refused
    assert judged.get_insight(other)["merged_into_insight_id"] is None


def test_merging_an_insight_into_itself_is_refused(judged) -> None:
    target = _visible_ids(judged)[0]

    refused = mock_server._merge_insight(
        judged, {"insight_id": target, "target_insight_id": target}
    )

    assert "error" in refused
    assert target in _visible_ids(judged)


def test_a_merged_insight_still_shows_under_the_run_that_found_it(
    judged,
) -> None:
    """Under the target, since the duplicate is hidden. Resolving the investigation filter
    by owner too is what keeps a sweep's own view from listing neither."""
    duplicate, target = _visible_ids(judged)[:2]
    investigation_id = mock_server._get_insight(
        judged, {"insight_id": duplicate}
    )["occurrences"][0]["investigation_id"]

    mock_server._merge_insight(
        judged, {"insight_id": duplicate, "target_insight_id": target}
    )

    in_run = {
        i["insight_id"]
        for i in mock_server._list_insights(
            judged, {"investigation_id": investigation_id}
        )["insights"]
    }
    assert duplicate not in in_run
    assert target in in_run


def test_mock_rca_turn_records_root_cause_with_context_id() -> None:
    """Sending an insight-associated turn in mock chat records a root cause linked to that context."""
    scenario = mock_data.Scenario(
        days=7, runs_per_day=2, seed=5, anchor=_ANCHOR, root_cause_rate=0.0
    )
    dataset = mock_server.Dataset(
        mock_data.build_dataset(scenario, mock_data.load_mock_config()),
        settle_seconds=0,
    )
    app = mock_server.build_app(dataset, app_name=_CHAT_APP, latency_ms=0)
    insight = dataset.insights[0]
    insight_id = insight["insight_id"]
    label = insight["label"]

    results = _turn(
        app,
        {
            "messageId": "m-live-rca",
            "contextId": "ctx-live-rca",
            "role": "ROLE_USER",
            "parts": [
                {
                    "text": f'Diagnose insight {insight_id} ("{label}"): what is the root cause?'
                }
            ],
            "metadata": {"insight_id": insight_id},
        },
    )

    assert insight_id in _streamed_text(results)
    detail = mock_server._get_insight(dataset, {"insight_id": insight_id})
    assert detail["insight"]["has_root_cause"] is True
    assert detail["insight"]["root_cause_context_ids"] == ["ctx-live-rca"]
    assert detail["root_causes"][0]["context_id"] == "ctx-live-rca"

    # The turn carries the call of `record_root_cause` and its answer, as the
    # agent's does: the chat draws the record from them, before the prose.
    tool_parts = [
        part
        for frame in results
        for part in (
            ((frame.get("statusUpdate") or {}).get("status") or {}).get(
                "message"
            )
            or {}
        ).get("parts", [])
    ]
    assert [
        (part["metadata"]["adk_type"], part["data"]["name"])
        for part in tool_parts
    ] == [
        ("function_call", "record_root_cause"),
        ("function_response", "record_root_cause"),
    ]
    assert tool_parts[0]["data"]["id"] == tool_parts[1]["data"]["id"]
    answer = tool_parts[1]["data"]["response"]
    assert answer["recorded"] is True
    assert answer["record"]["insight_id"] == insight_id
    assert answer["record"]["root_cause_id"] == answer["root_cause_id"]
    # The prose names the record and does not write the change out again.
    assert "app/agent.py" not in _streamed_text(results)

    # The list of chats says that this one recorded a diagnosis.
    async def list_contexts() -> list[dict[str, Any]]:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as client:
            return (await client.get("/lha/contexts")).json()["contexts"]

    assert [
        (c["context_id"], c["has_root_cause"])
        for c in asyncio.run(list_contexts())
    ] == [("ctx-live-rca", True)]


def test_a_search_finds_insights_beyond_the_first_page(served) -> None:
    """The point of searching on the server: an insight far down the list is
    found by its words, and the count is of what matched."""
    everything = mock_server._list_insights(served, {"page_size": 100})[
        "insights"
    ]
    last = everything[-1]
    word = max(last["label"].split(), key=len)

    found = mock_server._list_insights(served, {"query": word.upper()})

    assert last["insight_id"] in [i["insight_id"] for i in found["insights"]]
    assert found["total"] == len(found["insights"])
    by_id = mock_server._list_insights(
        served, {"query": last["insight_id"][:8]}
    )
    assert [i["insight_id"] for i in by_id["insights"]] == [last["insight_id"]]


def test_telemetry_dry_run_check_and_save_in_mock_server(dataset) -> None:
    """Dry-run telemetry checks report passing mock access and saves update config."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    original_table = served.config["telemetry_table"]

    checked = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {
                "telemetry_dataset": "analytics_alt",
                "telemetry_table": "events_v2",
            },
            "dry_run": True,
            "check_access": True,
            "fill_from_table": True,
        },
    )

    assert "error" not in checked
    assert checked["written"] is False
    assert checked["access"]["service_account"].startswith("mock-aqa@")
    checks = checked["access"]["checks"]
    assert [(c["name"], c["status"]) for c in checks] == [
        ("table", "passed"),
        ("schema", "passed"),
        ("rows", "passed"),
        ("payload", "skipped"),
    ]
    assert checks[0]["target"].endswith(".analytics_alt.events_v2")
    assert {f["field"] for f in checked["filled"]} == {
        "telemetry_location",
        "telemetry_ingestion_source",
    }
    assert served.config["telemetry_table"] == original_table
    stored = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {},
            "dry_run": True,
            "check_access": True,
        },
    )
    assert (
        stored["access"]["service_account"]
        == (checked["access"]["service_account"])
    )
    assert stored["access"]["checks"][0]["target"].endswith(
        f".{served.config['telemetry_dataset']}.{original_table}"
    )
    assert "filled" not in stored

    saved = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {
                "telemetry_dataset": "analytics_alt",
                "telemetry_table": "events_v2",
                "telemetry_location": "EU",
                "telemetry_ingestion_source": "big_query",
            },
        },
    )

    assert saved["written"] is True
    config = mock_server._show_config(served)["config"]
    assert config["telemetry_dataset"] == "analytics_alt"
    assert config["telemetry_table"] == "events_v2"
    assert config["telemetry_location"] == "EU"


@pytest.mark.parametrize(
    ("source", "names"),
    [
        ("big_query", ["table", "schema", "rows", "payload"]),
        ("cloud_logging", ["table", "schema", "rows", "payload"]),
        ("cloud_ops", ["table", "schema", "rows", "payload", "log_view"]),
        ("atif_files", ["prefix", "document"]),
    ],
)
def test_a_submitted_source_shapes_the_access_check(
    dataset, source: str, names: list[str]
) -> None:
    """The submitted fields override the stored settings in the report."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    checked = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {
                "telemetry_ingestion_source": source,
                "telemetry_payload_bucket": "payloads-alt",
            },
            "dry_run": True,
            "check_access": True,
        },
    )
    checks = checked["access"]["checks"]
    assert [c["name"] for c in checks] == names
    assert checked["filled"] == []
    payload = [c for c in checks if c["name"] == "payload"]
    if source in ("cloud_logging", "cloud_ops"):
        assert payload[0]["status"] == "passed"
        assert payload[0]["target"].startswith("gs://payloads-alt/")
    elif payload:
        assert payload[0]["status"] == "skipped"


@pytest.mark.parametrize("source", ["big_query", "cloud_logging", "cloud_ops"])
def test_the_table_checks_name_the_submitted_telemetry_table(
    dataset, source: str
) -> None:
    """Every table source checks the telemetry table, as the engine does."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    checked = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {
                "telemetry_ingestion_source": source,
                "telemetry_dataset": "analytics_alt",
                "telemetry_table": "events_v2",
            },
            "dry_run": True,
            "check_access": True,
        },
    )
    project = served.config.get("observed_project_id") or served.config.get(
        "project_id"
    )
    targets = {
        c["name"]: c["target"]
        for c in checked["access"]["checks"]
        if c["name"] in ("table", "schema", "rows")
    }
    assert targets == dict.fromkeys(
        ("table", "schema", "rows"), f"{project}.analytics_alt.events_v2"
    )


@pytest.mark.parametrize(
    ("source", "absent", "payload"),
    [
        ("big_query", "telemetry_dataset", ("skipped", "")),
        ("big_query", "telemetry_table", ("skipped", "")),
        ("cloud_logging", "telemetry_dataset", ("skipped", "")),
        ("cloud_ops", "telemetry_table", ("passed", "gs://payloads-alt")),
    ],
)
def test_a_config_without_dataset_or_table_reports_a_missing_table(
    dataset, source: str, absent: str, payload: tuple[str, str]
) -> None:
    """The report mirrors the engine's answer and never prints "None"."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    served.config["telemetry_ingestion_source"] = source
    served.config[absent] = None
    served.config["telemetry_payload_bucket"] = (
        "payloads-alt" if payload[0] == "passed" else ""
    )

    checks = mock_server._build_mock_access_check(served)["checks"]

    by_name = {c["name"]: c for c in checks}
    assert [(c["name"], c["status"], c["detail"]) for c in checks[:3]] == [
        ("table", "missing", "No telemetry dataset or table is set."),
        ("schema", "skipped", "Needs the table."),
        ("rows", "skipped", "Needs the table."),
    ]
    assert all("None" not in c["target"] for c in checks)
    assert len({c["target"] for c in checks[:3]}) == 1
    assert (
        by_name["payload"]["status"],
        by_name["payload"]["target"],
    ) == payload
    if source != "big_query":
        assert by_name["payload"]["detail"].startswith(
            "Needs the agent's rows."
        )
    assert ("log_view" in by_name) == (source == "cloud_ops")


def test_the_mock_saves_a_chat_title_of_the_longest_allowed_length(
    dataset,
) -> None:
    """The dashboard lets a title of 200 characters through
    (`ui/routers/chat.py`), so the mock saves one and refuses the next
    longer."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    chat = mock_server.Chat(served)
    limit = mock_server._CONTEXT_TITLE_MAX_LENGTH

    assert limit == 200
    assert chat.save_context_title("ctx-1", "t" * limit) == "t" * limit
    with pytest.raises(ValueError, match="longer than 200"):
        chat.save_context_title("ctx-1", "t" * (limit + 1))


def test_mock_lha_contexts_lifecycle_over_http(dataset) -> None:
    """Mock server exposes `/lha/contexts*` backed by in-memory A2A chat tasks."""
    served = mock_server.Dataset(dataset, settle_seconds=0)
    app = mock_server.build_app(served, app_name=_CHAT_APP, latency_ms=0)

    _turn(
        app,
        {
            "messageId": "m-ctx-1",
            "contextId": "ctx-mock-1",
            "role": "ROLE_USER",
            "parts": [{"text": "Summarize top failures"}],
            "metadata": {"agent_key": served.agent_key},
        },
    )

    async def exercise() -> None:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as client:
            listed = await client.get("/lha/contexts")
            assert listed.status_code == 200
            contexts = listed.json()["contexts"]
            assert len(contexts) == 1
            assert contexts[0]["context_id"] == "ctx-mock-1"
            assert contexts[0]["first_message"] == "Summarize top failures"
            assert contexts[0]["agent_key"] == served.agent_key
            assert contexts[0]["title"] is None

            tasks = await client.get("/lha/contexts/ctx-mock-1/tasks")
            assert tasks.status_code == 200
            assert len(tasks.json()["tasks"]) == 1

            renamed = await client.put(
                "/lha/contexts/ctx-mock-1/title",
                json={"title": "  Failure summary  "},
            )
            assert renamed.status_code == 200
            assert renamed.json() == {"title": "Failure summary"}

            after_rename = await client.get("/lha/contexts")
            assert after_rename.json()["contexts"][0]["title"] == (
                "Failure summary"
            )

            erased = await client.delete("/lha/contexts/ctx-mock-1")
            assert erased.status_code == 200
            assert erased.json() == {"deleted": 1}

            after_delete = await client.get("/lha/contexts")
            assert after_delete.json()["contexts"] == []

    asyncio.run(exercise())


def test_mock_seed_chats_populates_date_grouped_conversations(dataset) -> None:
    """`seed_chats=True` pre-populates `/lha/contexts` with realistic A2A turns."""
    served = mock_server.Dataset(copy.deepcopy(dataset))
    app = mock_server.build_app(
        served, app_name="mock_aqa", latency_ms=0, seed_chats=True
    )

    async def exercise() -> None:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as client:
            listed = await client.get("/lha/contexts")
            assert listed.status_code == 200
            contexts = listed.json()["contexts"]
            assert len(contexts) == 6
            assert {c["title"] for c in contexts} >= {
                "Worst insights right now",
                "Diagnose skipped policy lookups",
            }
            # Only the chat that recorded a diagnosis says so, and the
            # insight it diagnosed has that record, with the way back.
            assert {
                c["context_id"] for c in contexts if c["has_root_cause"]
            } == {"ctx-seed-policy-rca"}
            seeded = [
                record
                for record in served.root_causes
                if record.get("context_id") == "ctx-seed-policy-rca"
            ]
            assert len(seeded) == 1
            diagnosed = served.get_insight(seeded[0]["insight_id"])
            assert diagnosed is not None and diagnosed["has_root_cause"] is True
            for ctx in contexts:
                assert ctx["agent_key"] == served.agent_key
                tasks = (
                    await client.get(f"/lha/contexts/{ctx['context_id']}/tasks")
                ).json()["tasks"]
                assert len(tasks) >= 1
                assert tasks[0]["status"]["state"] == "TASK_STATE_COMPLETED"

            # Seeded conversations support rename and delete like live chats.
            target_id = contexts[0]["context_id"]
            renamed = await client.put(
                f"/lha/contexts/{target_id}/title",
                json={"title": "Renamed seeded chat"},
            )
            assert renamed.status_code == 200
            erased = await client.delete(f"/lha/contexts/{target_id}")
            assert erased.status_code == 200
            assert (
                len((await client.get("/lha/contexts")).json()["contexts"]) == 5
            )

    asyncio.run(exercise())


# --------------------------------------------------------------------------- #
# The schedule the server keeps                                                #
# --------------------------------------------------------------------------- #


class _Clock:
    """A clock a test moves, installed behind the server's clock seam."""

    def __init__(self, monkeypatch: pytest.MonkeyPatch, now: dt.datetime):
        self.now = now
        monkeypatch.setattr(mock_server, "_read_utc_clock", lambda: self.now)

    def advance(self, **delta: float) -> dt.datetime:
        self.now += dt.timedelta(**delta)
        return self.now


def _read_health(data: Any) -> dict[str, Any]:
    """Reads the health as a request does: up to date with the clock first.

    Args:
        data: The served dataset.

    Returns:
        The health answer.
    """
    data.settle_due()
    return mock_server._get_ambient_health(data)


def _build_dataset(**scenario: Any) -> dict[str, Any]:
    """Generates a week on a six-hour grid, as a dataset file holds it.

    Args:
        **scenario: Scenario fields that differ from the defaults used here.

    Returns:
        The dataset after a round trip through JSON.
    """
    fields: dict[str, Any] = {
        "days": 7,
        "runs_per_day": 4,
        "seed": 11,
        "anchor": _ANCHOR,
        **scenario,
    }
    generated = mock_data.build_dataset(
        mock_data.Scenario(**fields), mock_data.load_mock_config()
    )
    return json.loads(json.dumps(generated, default=str))


def _list_scheduled_since(data: Any, moment: dt.datetime) -> list[dict]:
    """Lists the investigations whose window ended after a moment.

    Args:
        data: The served dataset.
        moment: The moment.

    Returns:
        Those investigations, oldest first.
    """
    return [
        run
        for run in data.runs
        if dt.datetime.fromisoformat(run["window_end"]) > moment
    ]


def test_a_demo_left_open_stays_watching_and_gets_an_investigation_per_interval(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A deployment with a working scheduler reads "watching" at every time
    of day. Without new investigations the newest scheduled one would age
    past twice the interval, and the demo would turn overdue by itself."""
    from ambient_quality_agent.tools.investigations import health

    clock = _Clock(monkeypatch, _ANCHOR)
    raw = _build_dataset()
    data = mock_server.Dataset(copy.deepcopy(raw))
    before = len(data.runs)
    verdicts = set()

    for _ in range(3 * 24 * 6):
        now = clock.advance(minutes=10)
        answer = _read_health(data)
        verdicts.add(answer["verdict"])
        # The demo's own rule and the product's, on the same investigations.
        assert (
            answer["verdict"]
            == health.assess(
                data.list_recent_investigations(),
                data.list_visible_insights(),
                now=now,
                triggers_enabled=True,
            ).verdict
        )
        in_flight = [
            run for run in data.runs if run["status"] in mock_server.IN_FLIGHT
        ]
        assert len(in_flight) <= 1

    assert verdicts == {mock_server.WATCHING}
    added = _list_scheduled_since(data, _ANCHOR)
    # Twelve times of the six-hour grid passed in three days.
    assert len(data.runs) == before + 12
    assert [run["window_end"] for run in added] == [
        (
            dt.datetime(2026, 7, 15, 12, tzinfo=dt.UTC)
            + dt.timedelta(hours=6 * n)
        ).isoformat()
        for n in range(12)
    ]
    # The windows tile the time since the generated ones, without a gap.
    ends = [run["window_end"] for run in data.runs]
    assert [run["window_start"] for run in added] == ends[-13:-1]
    for run in added:
        Investigation.model_validate(run)
        assert run["trigger_type"] == "scheduled"
        assert set(run) == set(raw["runs"][0])
        started = dt.datetime.fromisoformat(run["created_at"])
        ended = dt.datetime.fromisoformat(run["window_end"])
        assert dt.timedelta(0) < started - ended < dt.timedelta(minutes=1)
    assert {run["status"] for run in data.runs[before - 1 :]} == {"done"}


def test_the_datasets_running_investigation_ends_as_an_added_one_does(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """At the finish time the generator gives it, with generated results and
    what it saw stored; one rule for it and for the ones the schedule adds."""
    raw = _build_dataset()
    own = raw["runs"][-1]
    started = dt.datetime.fromisoformat(own["created_at"])
    clock = _Clock(monkeypatch, started + dt.timedelta(seconds=30))

    data = mock_server.Dataset(copy.deepcopy(raw))
    running = data.runs[-1]
    known = len(data.occurrences)
    assert running["status"] == "running"
    (entry,) = data._generated.values()
    assert (
        dt.timedelta(seconds=90)
        <= entry.due - started
        < dt.timedelta(minutes=15)
    )

    clock.now = entry.due - dt.timedelta(seconds=1)
    assert data.settle_due() == 0
    assert running["status"] == "running"
    clock.now = entry.due
    assert data.settle_due() == 1

    assert running["status"] == "done"
    assert running["finished_at"] == entry.due.isoformat()
    assert running["investigation_id"] == own["investigation_id"]
    assert running["created_at"] == own["created_at"]
    assert running["idempotency_key"] == own["idempotency_key"]
    assert running["counters"]["trajectories_evaluated"] > 0
    assert running["summary"]["window_end"] == running["window_end"]
    mine = data.occurrences[known:]
    assert len(mine) == running["counters"]["clusters_created"] > 0
    assert {o["investigation_id"] for o in mine} == {own["investigation_id"]}
    # Its events are its own, inside its run.
    assert {e["investigation_id"] for e in running["events"]} == {
        own["investigation_id"]
    }
    assert all(
        own["created_at"] <= e["created_at"] <= running["finished_at"]
        for e in running["events"]
    )
    Investigation.model_validate(running)


def test_a_dataset_loaded_after_its_running_investigation_ended_shows_it_done(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """At load, not hours later at the next time of the schedule: a row that
    was shown stalled must not turn out to have finished long before."""
    raw = _build_dataset()
    _Clock(monkeypatch, _ANCHOR)

    data = mock_server.Dataset(copy.deepcopy(raw))

    newest = data.runs[-1]
    assert newest["investigation_id"] == raw["runs"][-1]["investigation_id"]
    assert newest["status"] == "done"
    assert newest["finished_at"] < _ANCHOR.isoformat()
    assert len(data.occurrences) > len(raw["occurrences"])
    assert data._generated == {}
    assert (
        mock_server._get_ambient_health(data)["last_scheduled_finish"]
        == (newest["finished_at"])
    )


def test_a_scheduled_investigation_gets_its_results_when_it_finishes(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    clock.advance(hours=2, minutes=31)
    data.settle_due()
    newest = data.runs[-1]
    known = len(data.occurrences)
    ids_before = {i["insight_id"] for i in data.insights}

    clock.advance(minutes=20)
    assert data.settle_due() == 1

    assert newest["status"] == "done"
    counters = newest["counters"]
    mine = data.occurrences[known:]
    assert {o["investigation_id"] for o in mine} == {newest["investigation_id"]}
    # The counters and the list of what it saw agree.
    assert len(mine) == counters["clusters_created"]
    assert counters["clusters_created"] == (
        counters["insights_created"] + counters["insights_recurring"]
    )
    created = {i["insight_id"] for i in data.insights} - ids_before
    assert len(created) == counters["insights_created"]
    listed = mock_server._list_insights(
        data, {"investigation_id": newest["investigation_id"], "page_size": 100}
    )
    assert listed["total"] == len(mine)
    # A known insight it saw again recurs, as of its window.
    for occurrence in mine:
        insight = data.get_insight(occurrence["insight_id"])
        if occurrence["insight_id"] not in created:
            assert insight["status"] == "RECURRING"
        assert insight["updated_at"] == occurrence["created_at"]
    # The estimates follow the generator's rule: no failing conversation of
    # the sample stands for more than the window holds.
    assert sum(o["estimated_trajectory_count"] for o in mine) > 0
    assert (
        counters["estimated_trajectories_eval_passed"]
        + counters["estimated_trajectories_eval_failed"]
        <= counters["trajectories_scanned"]
    )


def test_a_dismissed_insight_stays_dismissed_when_it_is_seen_again(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    for insight in data.list_visible_insights():
        mock_server._dismiss_insight(
            data, {"insight_id": insight["insight_id"]}
        )
    dismissed = {
        i["insight_id"]: (i["status"], i["updated_at"]) for i in data.insights
    }

    clock.advance(hours=3)
    data.settle_due()

    assert len(data.runs[-2]["counters"]) and data.runs[-2]["status"] == "done"
    assert {
        i["insight_id"]: (i["status"], i["updated_at"])
        for i in data.insights
        if i["insight_id"] in dismissed
    } == dismissed
    assert data.list_visible_insights() == [
        i for i in data.insights if i["insight_id"] not in dismissed
    ]


def test_nothing_is_started_while_the_schedule_is_off(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Paused, the demo gets no investigation; switched on again, the times
    it missed are not made up, so it reads overdue until the next one."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    before = len(data.runs)

    def save(enabled: bool) -> None:
        saved = mock_server._attach_agent(
            data,
            {
                "agent_key": data.agent_key,
                "fields": {"scheduled_trigger_enabled": enabled},
            },
        )
        assert saved["written"] is True

    save(False)
    clock.advance(days=2)
    paused = _read_health(data)
    assert paused["verdict"] == mock_server.DISABLED
    assert len(data.runs) == before

    save(True)
    resumed = _read_health(data)
    assert len(data.runs) == before
    assert resumed["verdict"] == mock_server.OVERDUE

    clock.advance(hours=3)
    again = _read_health(data)
    assert len(data.runs) == before + 1
    assert again["verdict"] == mock_server.WATCHING
    # Its window starts where the last one ended: the two days are read.
    assert data.runs[-1]["window_start"] == data.runs[-2]["window_end"]
    clock.advance(minutes=20)
    data.settle_due()
    assert (
        data.runs[-1]["counters"]["trajectories_scanned"]
        > 4
        * max(
            run["counters"]["trajectories_scanned"]
            for run in data.runs[:before]
        )
        / 2
    )


@pytest.mark.parametrize(
    ("closed_for", "added", "verdict"),
    [
        (dt.timedelta(hours=1), 0, "watching"),
        (dt.timedelta(days=2), 8, "watching"),
        (dt.timedelta(days=6, hours=20), 27, "watching"),
        (dt.timedelta(days=8), 0, "overdue"),
        (dt.timedelta(days=150), 0, "overdue"),
    ],
)
def test_a_dataset_loaded_later_is_caught_up_within_the_look_back(
    monkeypatch: pytest.MonkeyPatch,
    closed_for: dt.timedelta,
    added: int,
    verdict: str,
) -> None:
    """A file kept from yesterday opens with the investigations it missed. One
    whose next scheduled time is further back than the look-back is not
    caught up: it reads overdue, and has to be generated again."""
    raw = _build_dataset()
    _Clock(monkeypatch, _ANCHOR + closed_for)

    data = mock_server.Dataset(copy.deepcopy(raw))
    answer = _read_health(data)

    assert len(data.runs) == len(raw["runs"]) + added
    assert answer["verdict"] == verdict
    if added:
        ends = [run["window_end"] for run in data.runs]
        assert [run["window_start"] for run in data.runs[-added:]] == ends[
            -added - 1 : -1
        ]
        assert len(set(ends)) == len(ends)


def test_a_server_that_settles_nothing_keeps_no_schedule(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    raw = _build_dataset()
    data = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=0)

    clock.advance(days=1)

    assert data.settle_due() == 0
    assert data.runs == sorted(raw["runs"], key=lambda r: r["created_at"])
    assert data.occurrences == raw["occurrences"]


def test_a_dataset_without_a_scenario_keeps_no_schedule(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A hand-built dataset says nothing the generator could continue."""
    clock = _Clock(monkeypatch, _ANCHOR)
    raw = _build_dataset()
    del raw["scenario"]
    data = mock_server.Dataset(copy.deepcopy(raw))

    clock.advance(days=1)

    assert data.settle_due() == 0
    assert len(data.runs) == len(raw["runs"])


@pytest.mark.parametrize(
    ("scenario", "check"),
    [
        (
            {"failure_rate": 0.0},
            lambda run: (
                run["status"] == "done"
                and run["counters"]["trajectories_evaluated"] > 0
                and run["counters"]["trajectories_eval_failed"] == 0
                and run["counters"]["estimated_trajectories_eval_failed"] == 0
                and run["counters"]["clusters_created"] == 0
            ),
        ),
        (
            {"drop_rate": 1.0},
            lambda run: (
                run["status"] == "done"
                and run["counters"]["trajectories_scanned"] > 0
                and run["counters"]["trajectories_evaluated"] == 0
                and run["counters"]["estimated_trajectories_eval_passed"] == 0
            ),
        ),
        (
            {"no_telemetry": True},
            lambda run: (
                run["status"] == "failed"
                and "service_version" in run["error"]
                and not any(run["counters"].values())
            ),
        ),
    ],
    ids=["nothing fails", "nothing survives ingestion", "no telemetry"],
)
def test_a_degenerate_deployment_stays_one(
    monkeypatch: pytest.MonkeyPatch, scenario: dict[str, Any], check: Any
) -> None:
    """The investigations the schedule adds mean what the dataset's own do."""
    clock = _Clock(monkeypatch, _ANCHOR)
    raw = _build_dataset(**scenario)
    data = mock_server.Dataset(copy.deepcopy(raw))
    known = len(data.occurrences)

    clock.advance(days=1, hours=1)
    data.settle_due()

    added = _list_scheduled_since(data, _ANCHOR)
    assert len(added) == 4
    assert all(check(run) for run in added), added[0]["counters"]
    assert len(data.occurrences) == known == 0
    assert len(data.insights) == len(raw["insights"]) == 0
    expected = "failing" if scenario.get("no_telemetry") else "watching"
    assert _read_health(data)["verdict"] == expected


def test_a_saved_schedule_is_the_one_kept(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """After a reader saves another cron, investigations come at its times."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    mock_server._attach_agent(
        data,
        {
            "agent_key": data.agent_key,
            "fields": {"investigation_schedule": "30 */2 * * *"},
        },
    )

    clock.advance(hours=7, minutes=1)
    data.settle_due()

    added = _list_scheduled_since(data, _ANCHOR)
    assert [run["window_end"][11:16] for run in added] == [
        "10:30",
        "12:30",
        "14:30",
        "16:30",
    ]
    # The first window reaches back to the last generated one.
    assert added[0]["window_start"] == "2026-07-15T06:00:00+00:00"
    assert added[1]["window_start"] == added[0]["window_end"]


def test_a_cron_the_server_cannot_read_keeps_the_generated_interval(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    mock_server._attach_agent(
        data,
        {
            "agent_key": data.agent_key,
            "fields": {"investigation_schedule": "0 9 * * 1-5"},
        },
    )

    clock.advance(hours=13)
    data.settle_due()

    assert [
        run["window_end"][11:16] for run in _list_scheduled_since(data, _ANCHOR)
    ] == ["15:30", "21:30"]


def test_a_time_that_finds_the_last_investigation_running_starts_none(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """As the agent skips a trigger that finds an investigation in flight."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    mock_server._attach_agent(
        data,
        {
            "agent_key": data.agent_key,
            "fields": {"investigation_schedule": "* * * * *"},
        },
    )

    for _ in range(30):
        clock.advance(seconds=30)
        data.settle_due()
        in_flight = [
            run for run in data.runs if run["status"] in mock_server.IN_FLIGHT
        ]
        assert len(in_flight) <= 1

    added = _list_scheduled_since(data, _ANCHOR)
    # Each takes 90 seconds or more, so not every minute starts one.
    assert 3 <= len(added) < 15


def test_a_cancelled_scheduled_investigation_stays_cancelled(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    clock.advance(hours=2, minutes=31)
    data.settle_due()
    newest = data.runs[-1]
    known = len(data.occurrences)

    mock_server._cancel_investigation(data, newest["investigation_id"])
    clock.advance(hours=1)
    data.settle_due()

    assert newest["status"] == "cancelled"
    assert len(data.occurrences) == known


@pytest.mark.parametrize(
    ("cron", "after", "expected"),
    [
        ("0 */6 * * *", "2026-07-15T09:30:00", "2026-07-15T12:00:00"),
        ("0 */6 * * *", "2026-07-15T18:00:00", "2026-07-16T00:00:00"),
        ("0 0 * * *", "2026-07-15T00:00:00", "2026-07-16T00:00:00"),
        ("*/15 * * * *", "2026-07-15T09:44:59", "2026-07-15T09:45:00"),
        ("* * * * *", "2026-07-15T23:59:30", "2026-07-16T00:00:00"),
        ("0 * * * *", "2026-07-15T09:00:00", "2026-07-15T10:00:00"),
        ("5,35 8-10 * * *", "2026-07-15T10:35:00", "2026-07-16T08:05:00"),
        ("0 12 * * *", "2026-07-15T12:00:01", "2026-07-16T12:00:00"),
        ("0 9 * * 1-5", "2026-07-15T09:30:00", None),
        ("0 0 1 * *", "2026-07-15T09:30:00", None),
        ("every day", "2026-07-15T09:30:00", None),
        ("61 * * * *", "2026-07-15T09:30:00", None),
        ("*/0 * * * *", "2026-07-15T09:30:00", None),
        ("a b * * *", "2026-07-15T09:30:00", None),
    ],
)
def test_the_next_time_of_a_cron(
    cron: str, after: str, expected: str | None
) -> None:
    moment = dt.datetime.fromisoformat(after).replace(tzinfo=dt.UTC)

    got = mock_server._compute_next_cron_fire(cron, moment)

    assert got == (
        dt.datetime.fromisoformat(expected).replace(tzinfo=dt.UTC)
        if expected
        else None
    )


@pytest.mark.parametrize("runs_per_day", [1, 2, 3, 4, 8, 24, 48, 96])
def test_the_server_reads_every_schedule_the_generator_writes(
    runs_per_day: int,
) -> None:
    """The times the server keeps are the grid the dataset was generated on."""
    cron = mock_data.build_investigation_schedule(runs_per_day)
    interval = dt.timedelta(seconds=86400 // runs_per_day)
    moment = dt.datetime(2026, 7, 15, tzinfo=dt.UTC)

    for _ in range(runs_per_day + 1):
        following = mock_server._compute_next_cron_fire(cron, moment)
        assert following == moment + interval
        moment = following


def test_one_more_scheduled_investigation_is_built_as_the_dataset_is() -> None:
    """Same shapes as the dataset's own, the same sweep for the same window,
    and a defect no insight knows yet creates one."""
    raw = _build_dataset()
    window = {
        "window_start": dt.datetime(2026, 7, 15, 6, tzinfo=dt.UTC),
        "window_end": dt.datetime(2026, 7, 15, 12, tzinfo=dt.UTC),
    }
    known = {i["insight_id"] for i in raw["insights"]}

    built = mock_data.build_scheduled_investigation(
        raw, **window, known_insight_ids=known
    )
    again = mock_data.build_scheduled_investigation(
        raw, **window, known_insight_ids=known
    )
    fresh = mock_data.build_scheduled_investigation(
        raw, **window, known_insight_ids=set()
    )

    assert built == again
    running = mock_data.build_running_investigation(raw, **window)
    finished = built["finished"]
    assert set(built) == {
        "finished",
        "occurrences",
        "insights",
        "recurring_insight_ids",
    }
    assert set(finished) == set(running) == set(raw["runs"][0])
    assert (finished["status"], running["status"]) == ("done", "running")
    # Plain values, as a dataset file holds them.
    assert type(finished["status"]) is str
    assert type(running["status"]) is str
    assert json.loads(json.dumps(built)) == built
    for key in ("investigation_id", "created_at", "window_end", "trigger_type"):
        assert finished[key] == running[key]
    assert tuple(finished["counters"]) == list_counter_names()
    assert built["insights"] == []
    assert built["recurring_insight_ids"] == [
        o["insight_id"] for o in built["occurrences"]
    ]
    assert set(built["recurring_insight_ids"]) <= known
    for occurrence in built["occurrences"]:
        assert set(occurrence) == set(raw["occurrences"][0])
        InsightOccurrence.model_validate(occurrence)
    # The incident that is live at the anchor is still live.
    counters = finished["counters"]
    assert (
        counters["trajectories_eval_failed"]
        / counters["trajectories_evaluated"]
        > 2 * raw["scenario"]["baseline_failure_rate"]
    )
    # With no insight known, each defect seen is a first sighting.
    assert fresh["recurring_insight_ids"] == []
    assert len(fresh["insights"]) == len(fresh["occurrences"]) > 0
    assert fresh["finished"]["counters"]["insights_created"] == len(
        fresh["insights"]
    )
    for view in fresh["insights"]:
        assert set(view) == set(raw["insights"][0])
        assert view["status"] == "NEW"
        assert view["occurrence_count"] == 1


def _serve(data: Any) -> Any:
    return mock_server.build_app(data, app_name="mock_aqa", latency_ms=0)


def _find_latest_stamp(run: dict[str, Any]) -> str:
    """Finds the latest time an investigation carries, as text.

    Args:
        run: The investigation.

    Returns:
        The latest of its start, finish, update, events and progress.
    """
    progress = run.get("progress") or {}
    stamps = [
        run.get("created_at"),
        run.get("finished_at"),
        run.get("updated_at"),
        progress.get("updated_at"),
        *(event.get("created_at") for event in run.get("events") or []),
    ]
    return max(stamp for stamp in stamps if stamp)


def test_no_row_carries_a_time_later_than_the_clock(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """An added investigation is listed once it has started, shown its first
    event and its first progress, not at the time of the schedule, which is
    seconds earlier; and it gets its results when they exist."""
    clock = _Clock(monkeypatch, dt.datetime(2026, 7, 15, 11, 59, tzinfo=dt.UTC))
    data = mock_server.Dataset(_build_dataset())
    before = len(data.runs)
    seen_running = seen_done = False
    listed_at = None

    for _ in range(15 * 60):
        now = clock.advance(seconds=1)
        data.settle_due()
        for run in data.runs:
            assert _find_latest_stamp(run) <= now.isoformat(), run["status"]
        for occurrence in data.occurrences:
            assert occurrence["created_at"] <= now.strftime(
                "%Y-%m-%dT%H:%M:%SZ"
            )
        if len(data.runs) > before:
            listed_at = listed_at or now
            newest = data.runs[-1]
            seen_running = seen_running or newest["status"] == "running"
            seen_done = seen_done or newest["status"] == "done"

    assert seen_running and seen_done and listed_at is not None
    # After the time of the schedule, by the seconds it takes to start.
    assert (
        dt.timedelta(seconds=5)
        < listed_at - dt.datetime(2026, 7, 15, 12, tzinfo=dt.UTC)
        < dt.timedelta(seconds=60)
    )


_READ_ROUTES = [
    ("investigations/list", {"page_size": 100}),
    ("investigations/stats", {}),
    ("investigations/daily", {}),
    ("investigations/get", None),
    ("insights/list", {"page_size": 100}),
    ("insights/get", None),
    ("health", {}),
    ("config", {}),
    ("agents/list", {}),
]


def _summarize(data: Any) -> dict[str, Any]:
    """Summarizes the investigations and sightings a dataset holds.

    Args:
        data: The served dataset.

    Returns:
        Counts and statuses that change when the schedule is settled.
    """
    return {
        "runs": len(data.runs),
        "statuses": [run["status"] for run in data.runs[-3:]],
        "occurrences": len(data.occurrences),
        "insights": len(data.insights),
    }


@pytest.mark.parametrize(
    "moment",
    [
        dt.datetime(2026, 7, 15, 12, 1, tzinfo=dt.UTC),
        dt.datetime(2026, 7, 15, 12, 30, tzinfo=dt.UTC),
        dt.datetime(2026, 7, 16, 18, 1, tzinfo=dt.UTC),
    ],
    ids=["one just started", "one just finished", "a day and a half later"],
)
@pytest.mark.parametrize("route", [route for route, _ in _READ_ROUTES])
def test_every_route_brings_the_schedule_up_to_date_first(
    monkeypatch: pytest.MonkeyPatch, route: str, moment: dt.datetime
) -> None:
    """Whichever route a page asks first, its answer and the state behind it
    are those the health route gives when it is asked first: the totals, the
    days and the list cannot disagree about the newest investigation."""
    raw = _build_dataset()
    clock = _Clock(monkeypatch, _ANCHOR)
    body = dict(_READ_ROUTES)[route]
    answers = []
    states = []
    for first in (route, "health"):
        clock.now = _ANCHOR
        data = mock_server.Dataset(copy.deepcopy(raw))
        app = _serve(data)
        clock.now = moment
        if body is None:
            body = (
                {"investigation_id": raw["runs"][-1]["investigation_id"]}
                if route == "investigations/get"
                else {"insight_id": raw["insights"][0]["insight_id"]}
            )
        _post(app, first, body if first == route else {})
        states.append(_summarize(data))
        answers.append(_post(app, route, body))

    assert states[0] == states[1]
    assert states[0]["runs"] > len(raw["runs"])
    assert answers[0] == answers[1]


def test_a_request_reads_the_clock_once(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Everything a request computes is for one moment, also when the clock
    moves while it is answered."""
    reads: list[dt.datetime] = []

    def tick() -> dt.datetime:
        reads.append(_ANCHOR + dt.timedelta(hours=len(reads)))
        return reads[-1]

    monkeypatch.setattr(mock_server, "_read_utc_clock", lambda: _ANCHOR)
    data = mock_server.Dataset(_build_dataset(), keep_schedule=False)
    app = _serve(data)
    monkeypatch.setattr(mock_server, "_read_utc_clock", tick)

    for route, body in (
        ("health", {}),
        ("config", {}),
        ("insights/list", {"daily_days": 7}),
        ("investigations/schedule", {}),
    ):
        reads.clear()
        _post(app, route, body)
        assert len(reads) == 1, route

    started = data.runs[-1]
    assert (
        started["created_at"] == started["window_end"] == reads[0].isoformat()
    )


def test_the_cancel_and_the_save_are_stamped_by_the_clock_seam(
    dataset, pin_clock
) -> None:
    served = mock_server.Dataset(
        copy.deepcopy(dataset), settle_seconds=40, keep_schedule=False
    )
    run = mock_server._schedule_investigation(served)

    cancelled = mock_server._cancel_investigation(
        served, run["investigation_id"]
    )
    saved = mock_server._attach_agent(
        served,
        {
            "agent_key": served.agent_key,
            "fields": {"investigation_schedule": "0 */3 * * *"},
        },
    )
    days = mock_server._list_insights(served, {"daily_days": 3})

    assert cancelled["finished_at"] == _ANCHOR.isoformat()
    assert cancelled["events"][-1]["created_at"] == _ANCHOR.isoformat()
    assert saved["updated_at"] == _ANCHOR.isoformat()
    assert days["daily_totals"]["end_day"] == _ANCHOR.date().isoformat()


def test_a_server_whose_generator_cannot_load_still_answers(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    """It keeps no schedule and says so once, at start; no route fails."""

    def fail() -> Any:
        raise ImportError("no module named agent_sdk")

    raw = _build_dataset()
    clock = _Clock(monkeypatch, _ANCHOR)
    monkeypatch.setattr(mock_server, "_load_generator", fail)

    data = mock_server.Dataset(copy.deepcopy(raw))
    app = _serve(data)
    clock.advance(days=1)
    health = _post(app, "health")
    listed = _post(app, "investigations/list")
    _post(app, "investigations/stats")
    _post(app, "insights/list")

    assert "no investigation will be added on the schedule" in (
        capsys.readouterr().err
    )
    assert "agent_sdk" not in health.get("reason", "")
    assert health["verdict"] == "overdue"
    assert listed["total"] == len(raw["runs"])
    assert data.runs[-1]["status"] == "running"


def test_a_generator_that_fails_later_stops_the_schedule_and_no_route(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    app = _serve(data)
    before = len(data.runs)

    def fail(*args: Any, **kwargs: Any) -> Any:
        raise RuntimeError("cannot build")

    # The generator the dataset loaded, which is another copy of the module
    # than `mock_data` when a test file loaded it again in this process.
    monkeypatch.setattr(
        data._read_generator(), "build_scheduled_investigation", fail
    )
    clock.advance(hours=3)
    first = _post(app, "health")
    clock.advance(hours=12)
    second = _post(app, "investigations/list")

    assert "cannot build" in capsys.readouterr().err
    assert first["verdict"] == "watching"
    assert second["total"] == before == len(data.runs)


def test_the_switch_holds_the_dataset_still_and_changes_nothing_else(
    dataset, monkeypatch: pytest.MonkeyPatch
) -> None:
    """No investigation is added at the times of the schedule; one started
    from the dashboard still settles, with what it saw."""
    clock = _Clock(monkeypatch, _ANCHOR)
    raw = copy.deepcopy(dataset)
    data = mock_server.Dataset(raw, settle_seconds=2, keep_schedule=False)
    before = _summarize(data)
    # The stalled row of the dataset stays reachable.
    assert data.runs[-1]["status"] == "running"

    clock.advance(days=2)
    assert data.settle_due() == 0
    assert _summarize(data) == before

    started = mock_server._schedule_investigation(data)
    clock.advance(seconds=3)
    assert data.settle_due() == 1
    assert started["status"] == "done"
    assert len(data.occurrences) > before["occurrences"]
    assert len(data.runs) == before["runs"] + 1


def test_the_command_line_switch_keeps_no_schedule(
    tmp_path: Any, monkeypatch: pytest.MonkeyPatch
) -> None:
    raw = _build_dataset()
    path = tmp_path / "dataset.json"
    path.write_text(json.dumps(raw), encoding="utf-8")
    clock = _Clock(monkeypatch, _ANCHOR)
    served: list[Any] = []

    def capture(data: Any, **kwargs: Any) -> Any:
        served.append(data)
        return object()

    import uvicorn

    monkeypatch.setattr(mock_server, "build_app", capture)
    monkeypatch.setattr(uvicorn, "run", lambda *args, **kwargs: None)

    assert mock_server.main(["--dataset", str(path), "--no-schedule"]) == 0
    assert mock_server.main(["--dataset", str(path)]) == 0

    still, kept = served
    clock.advance(hours=3)
    assert (still.settle_due(), len(still.runs)) == (0, len(raw["runs"]))
    kept.settle_due()
    assert len(kept.runs) == len(raw["runs"]) + 1


def test_the_schedule_starts_again_after_a_pause_longer_than_the_look_back(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A machine that slept for more than the look-back does not catch up,
    and does not stay stuck either: the next time of the schedule starts an
    investigation, and until then the health reads overdue."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    before = len(data.runs)

    clock.advance(days=8)
    assert _read_health(data)["verdict"] == "overdue"
    assert len(data.runs) == before
    clock.advance(hours=3)
    assert len(_list_scheduled_since(data, _ANCHOR)) == 0
    woken = _read_health(data)
    clock.advance(hours=6)
    later = _read_health(data)

    added = _list_scheduled_since(data, _ANCHOR)
    assert [run["window_end"] for run in added] == [
        "2026-07-23T12:00:00+00:00",
        "2026-07-23T18:00:00+00:00",
    ]
    assert woken["verdict"] == later["verdict"] == "watching"
    # The first one reads back the look-back, not the eight days.
    assert added[0]["window_start"] == "2026-07-16T12:00:00+00:00"


def test_a_schedule_switched_on_after_a_long_pause_starts_again(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    before = len(data.runs)

    def save(enabled: bool) -> None:
        mock_server._attach_agent(
            data,
            {
                "agent_key": data.agent_key,
                "fields": {"scheduled_trigger_enabled": enabled},
            },
        )

    save(False)
    clock.advance(days=8)
    assert _read_health(data)["verdict"] == "disabled"
    save(True)
    assert _read_health(data)["verdict"] == "overdue"
    assert len(data.runs) == before

    clock.advance(hours=12)

    assert _read_health(data)["verdict"] == "watching"
    assert [
        run["window_end"] for run in _list_scheduled_since(data, _ANCHOR)
    ] == ["2026-07-23T12:00:00+00:00", "2026-07-23T18:00:00+00:00"]


@pytest.mark.parametrize(
    ("runs_per_day", "closed_for", "rows_at_most"),
    [(96, dt.timedelta(days=5), 200), (1440, dt.timedelta(days=1), 200)],
)
def test_the_catch_up_fills_the_newest_times_only(
    monkeypatch: pytest.MonkeyPatch,
    runs_per_day: int,
    closed_for: dt.timedelta,
    rows_at_most: int,
) -> None:
    """A file with a short interval that was closed for days is not filled
    row by row for every time it missed: the newest ones, and the first of
    them reads the whole gap."""
    raw = _build_dataset(days=2, runs_per_day=runs_per_day)
    _Clock(monkeypatch, _ANCHOR + closed_for)

    data = mock_server.Dataset(copy.deepcopy(raw))

    added = _list_scheduled_since(data, _ANCHOR)
    assert 0 < len(added) <= rows_at_most == mock_server.MAX_CATCH_UP_FIRES
    assert added[0]["window_start"] == raw["runs"][-1]["window_end"]
    span = dt.datetime.fromisoformat(
        added[0]["window_end"]
    ) - dt.datetime.fromisoformat(added[0]["window_start"])
    assert span > closed_for / 2
    # The ones after it tile the time since, without a gap or an overlap.
    ends = [run["window_end"] for run in added]
    assert [run["window_start"] for run in added[1:]] == ends[:-1]
    assert mock_server._get_ambient_health(data)["verdict"] == "watching"
    # The list stays ordered by creation time.
    created = [run["created_at"] for run in data.runs]
    assert created == sorted(created)


@pytest.mark.parametrize(
    ("runs_per_day", "step_minutes"), [(4, 30), (144, 1)], ids=["4", "144"]
)
def test_an_investigations_counts_and_its_insights_agree(
    monkeypatch: pytest.MonkeyPatch, runs_per_day: int, step_minutes: int
) -> None:
    """For the investigations of the file, the one finished at load and the
    ones added while the server runs: the page of an investigation says "N
    insights seen, M new" from its counters, and lists them from what is
    stored. The two have to be one number, and an insight is new once."""
    clock = _Clock(monkeypatch, _ANCHOR)
    raw = _build_dataset(days=3, runs_per_day=runs_per_day)
    data = mock_server.Dataset(copy.deepcopy(raw))
    own = raw["runs"][-1]["investigation_id"]
    for _ in range(5 * 1440 // runs_per_day // step_minutes):
        clock.advance(minutes=step_minutes)
        data.settle_due()
    added = _list_scheduled_since(data, _ANCHOR)
    assert len(added) >= 3

    first_seen_in: dict[str, list[str]] = {}
    for view in mock_server._list_insights(data, {"page_size": 100})[
        "insights"
    ]:
        first_seen_in.setdefault(view["first_investigation_id"], []).append(
            view["insight_id"]
        )
    checked = {"file": 0, "own": 0, "added": 0}
    added_ids = {run["investigation_id"] for run in added}
    done = [run for run in data.runs if run["status"] == "done"]
    for run in done[-80:]:
        investigation_id = run["investigation_id"]
        counters = run["counters"]
        listed = mock_server._list_insights(
            data, {"investigation_id": investigation_id, "page_size": 100}
        )
        assert listed["total"] == (
            counters["insights_created"] + counters["insights_recurring"]
        ), investigation_id
        assert (
            len(first_seen_in.get(investigation_id, []))
            == (counters["insights_created"])
        ), investigation_id
        kind = (
            "own"
            if investigation_id == own
            else "added"
            if investigation_id in added_ids
            else "file"
        )
        checked[kind] += 1
    assert checked["own"] == 1 and checked["added"] >= 2 and checked["file"]
    # Every insight has one first investigation, and it is a stored one.
    ids = [i for found in first_seen_in.values() for i in found]
    assert len(ids) == len(set(ids)) == len(data.insights)
    assert set(first_seen_in) <= {run["investigation_id"] for run in data.runs}
    created_total = sum(
        run["counters"].get("insights_created") or 0 for run in data.runs
    )
    assert created_total == len(data.insights)


# --------------------------------------------------------------------------- #
# Long conversations                                                           #
# --------------------------------------------------------------------------- #


def _compute_ordinal(case_id: str) -> int:
    return int(
        hashlib.sha1(case_id.encode(), usedforsecurity=False).hexdigest()[:8],
        16,
    )


def _is_long(case_id: str) -> bool:
    return (
        _compute_ordinal(case_id) % mock_server.LONG_CONVERSATION_EVERY
        == mock_server.LONG_CONVERSATION_RESIDUE
    )


def _list_long_ids(count: int) -> list[str]:
    """Lists ids of long conversations whose turns the server returns.

    Args:
        count: How many to list.

    Returns:
        The first such ids of the form ``case-<n>``.
    """
    found = []
    for n in range(100_000):
        case_id = f"case-{n:06x}"
        ordinal = _compute_ordinal(case_id)
        if _is_long(case_id) and ordinal % 7 and ordinal % 11:
            found.append(case_id)
            if len(found) == count:
                break
    return found


def _list_events(bundle: dict[str, Any]) -> list[dict[str, Any]]:
    return [event for turn in bundle["steps"] for event in turn["events"]]


def _find_part(event: dict[str, Any], kind: str) -> dict[str, Any] | None:
    return next(
        (part[kind] for part in event["content"]["parts"] if kind in part),
        None,
    )


def test_about_one_conversation_in_twelve_is_long() -> None:
    ids = [f"case-{n:06x}" for n in range(6000)]

    share = sum(_is_long(case_id) for case_id in ids) / len(ids)

    assert share == pytest.approx(1 / 12, abs=0.012)
    assert mock_server.LONG_CONVERSATION_EVERY == 13


@pytest.mark.parametrize(
    ("case_id", "digest"),
    [
        ("case-0001", "5e2f975c5371e5aa"),
        ("case-1f3a9c", "312ac83489a97cc7"),
        ("case-abc123", "f8c4c930ee84926e"),
    ],
)
def test_a_short_conversation_is_byte_for_byte_what_it_was(
    case_id: str, digest: str
) -> None:
    """The long ones are drawn from a generator of their own, so no draw of
    another conversation moved: the digests are those of the bundles before
    long conversations existed."""
    bundle = mock_server._build_conversation(case_id, _ANCHOR)

    assert not _is_long(case_id)
    assert (
        hashlib.sha256(json.dumps(bundle, sort_keys=True).encode()).hexdigest()[
            :16
        ]
        == digest
    )
    assert len(bundle["steps"]) <= 2


@pytest.mark.parametrize("case_id", _list_long_ids(12))
def test_a_long_conversation_has_what_the_page_has_to_fold(
    case_id: str,
) -> None:
    bundle = mock_server._build_conversation(case_id, _ANCHOR)
    again = mock_server._build_conversation(case_id, _ANCHOR)
    events = _list_events(bundle)

    assert bundle == again
    assert 30 <= len(bundle["steps"]) <= 60
    assert (
        bundle["step_count"] == bundle["steps_returned"] == len(bundle["steps"])
    )
    assert [turn["turn_index"] for turn in bundle["steps"]] == list(
        range(len(bundle["steps"]))
    )
    # Hand-overs from the root agent to each sub-agent and back: the author
    # of the events changes, and the transfer names the receiver.
    authors = [event["author"] for event in events]
    assert set(authors) == {
        "user",
        "travel_desk_agent",
        "expense_agent",
        "policy_agent",
    }
    assert set(bundle["agents"]) == set(authors) - {"user"}
    transfers = [
        (event["author"], call["args"]["agent_name"])
        for event in events
        if (call := _find_part(event, "function_call"))
        and call["name"] == "transfer_to_agent"
    ]
    for pair in (
        ("travel_desk_agent", "expense_agent"),
        ("expense_agent", "travel_desk_agent"),
        ("travel_desk_agent", "policy_agent"),
        ("policy_agent", "travel_desk_agent"),
    ):
        assert pair in transfers
    # One turn with a run of ten or more tool calls and nothing between.
    longest = 0
    for turn in bundle["steps"]:
        run = 0
        for event in turn["events"]:
            is_tool = bool(
                _find_part(event, "function_call")
                or _find_part(event, "function_response")
            )
            run = run + 1 if is_tool else 0
            if _find_part(event, "function_call"):
                longest = max(longest, (run + 1) // 2)
    assert longest >= 10
    # Every call has its answer, and several failed.
    calls = {
        call["id"]: call
        for event in events
        if (call := _find_part(event, "function_call"))
    }
    responses = {
        response["id"]: response["response"]
        for event in events
        if (response := _find_part(event, "function_response"))
    }
    assert set(calls) == set(responses) and len(calls) > 40
    assert sum("error" in response for response in responses.values()) >= 2
    # One tool answer of several kilobytes, and one very long user message.
    assert max(len(json.dumps(r)) for r in responses.values()) > 3000
    assert (
        max(
            len(text)
            for event in events
            if event["author"] == "user"
            for part in event["content"]["parts"]
            if (text := part.get("text"))
        )
        > 2000
    )
    # Times only move forward, with one pause of minutes and one of hours
    # between two turns.
    times = [dt.datetime.fromisoformat(event["event_time"]) for event in events]
    assert times == sorted(times) and len(set(times)) == len(times)
    gaps = sorted(
        (
            dt.datetime.fromisoformat(later["events"][0]["event_time"])
            - dt.datetime.fromisoformat(earlier["events"][-1]["event_time"])
        )
        for earlier, later in itertools.pairwise(bundle["steps"])
    )
    assert gaps[-1] > dt.timedelta(hours=1)
    assert dt.timedelta(minutes=1) < gaps[-2] < dt.timedelta(hours=1)
    assert gaps[-3] < dt.timedelta(minutes=1)
    assert bundle["recorded_at"] < events[0]["event_time"]
    ui_schemas.TrajectoryBundle.model_validate(bundle)


def test_a_long_conversation_keeps_the_rules_of_every_conversation() -> None:
    """Not archived, expired and partial are decided as before, by the id."""
    seen = set()
    for n in range(4000):
        case_id = f"case-{n:06x}"
        if not _is_long(case_id):
            continue
        ordinal = _compute_ordinal(case_id)
        bundle = mock_server._build_conversation(case_id, _ANCHOR)
        if ordinal % 7 == 0:
            assert bundle["status"] == mock_server.NOT_ARCHIVED
            assert bundle["steps"] == []
            seen.add("not archived")
        elif ordinal % 11 == 0:
            assert bundle["steps"] == [] and bundle["step_count"] >= 30
            seen.add("expired")
        else:
            assert bundle["status"] == (
                "partial" if ordinal % 17 == 0 else "ingested"
            )
            seen.add(bundle["status"])
        if ordinal % 3 == 1 and bundle["steps"]:
            parts = [
                part
                for event in _list_events(bundle)
                for part in event["content"]["parts"]
            ]
            assert sum("file_data" in part for part in parts) == 1
            seen.add("receipt")
    assert seen == {"not archived", "expired", "partial", "ingested", "receipt"}


def test_the_served_bundle_of_a_long_conversation_carries_its_findings(
    dataset,
) -> None:
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    listed = {
        trajectory_id: occurrence
        for occurrence in dataset["occurrences"]
        for trajectory_id in occurrence["trajectory_ids"]
    }
    long_ids = [
        t
        for t in listed
        if _is_long(t) and _compute_ordinal(t) % 7 and _compute_ordinal(t) % 11
    ]
    assert len(long_ids) >= 3

    bundle = mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": long_ids[0],
            "investigation_id": listed[long_ids[0]]["investigation_id"],
            "include_findings": True,
        },
    )["trajectory_bundle"]

    assert len(bundle["steps"]) >= 30
    assert bundle["findings"]
    assert bundle["trajectory"]
    ui_schemas.TrajectoryBundle.model_validate(bundle)


# --------------------------------------------------------------------------- #
# An evidence conversation shows what its finding says                         #
# --------------------------------------------------------------------------- #


@pytest.fixture(scope="module")
def month() -> dict[str, Any]:
    """Thirty days on a six-hour grid: every seeded insight has evidence."""
    return _build_dataset(days=30, seed=7)


def _read_bundle(
    served: Any, trajectory_id: str, investigation_id: str = ""
) -> dict[str, Any]:
    return mock_server._get_trajectory_bundle(
        served,
        {
            "trajectory_id": trajectory_id,
            "investigation_id": investigation_id,
            "include_findings": True,
        },
    )["trajectory_bundle"]


def _find_prompt(example: dict[str, Any]) -> str:
    return next(
        part["text"]
        for turn in example["turns"]
        for event in turn["events"]
        if event["author"] == "user"
        for part in event["content"]["parts"]
        if part.get("text")
    )


def _list_calls(turns: list[dict[str, Any]]) -> list[tuple[str, str, Any, Any]]:
    """Lists the tool calls of some turns with their answers.

    Args:
        turns: Turns of a bundle.

    Returns:
        (author, tool, arguments, answer) per call, in order.
    """
    events = [event for turn in turns for event in turn["events"]]
    answers = {
        r["id"]: r["response"]
        for event in events
        if (r := _find_part(event, "function_response"))
    }
    return [
        (event["author"], c["name"], c["args"], answers[c["id"]])
        for event in events
        if (c := _find_part(event, "function_call"))
    ]


def _list_texts(turns: list[dict[str, Any]], *, user: bool) -> list[str]:
    return [
        part["text"]
        for turn in turns
        for event in turn["events"]
        if (event["author"] == "user") is user
        for part in event["content"]["parts"]
        if "text" in part
    ]


def _quote_value(spec: dict[str, Any], finding: str) -> str:
    quoted = spec.get("value")
    if not quoted:
        return ""
    match = re.search(quoted["pattern"], finding)
    return match.group(1) if match else quoted["default"]


def _render_script(spec: dict[str, Any], prompt: str, finding: str) -> Any:
    """Renders what a script says a conversation shows, from the dataset.

    Args:
        spec: The insight's evidence, as the dataset holds it.
        prompt: The request stored with the finding.
        finding: The finding's text.

    Returns:
        Tuple of (the user's messages, the calls as (author, tool,
        arguments, answer), the agents' messages).
    """
    quoted = spec.get("value")
    value = ""
    if quoted:
        match = re.search(quoted["pattern"], finding)
        value = match.group(1) if match else quoted["default"]
    users, calls, says = [], [], []
    for steps in spec["scripts"][prompt]:
        for step in steps:
            agent = step.get("agent") or "travel_desk_agent"
            if "user" in step:
                users.append(step["user"])
            elif "say" in step:
                says.append(step["say"])
            elif "transfer" in step:
                receiver = step["transfer"] or "travel_desk_agent"
                calls.append(
                    (
                        agent,
                        "transfer_to_agent",
                        {"agent_name": receiver},
                        {"result": f"transferred to {receiver}"},
                    )
                )
            else:
                args = json.loads(
                    json.dumps(step["args"]).replace("{value}", value)
                )
                calls.append((agent, step["call"], args, step["response"]))
    return users, calls, says


def _list_single_finding_examples(
    dataset: dict[str, Any], insight_id: str
) -> list[tuple[dict[str, Any], dict[str, Any]]]:
    """Lists the short evidence conversations of one insight with one finding.

    Args:
        dataset: The generated dataset.
        insight_id: The insight.

    Returns:
        (occurrence, example) for each conversation that one finding was
        stored of, whose turns the server returns, and that is not long.
    """
    stored: dict[str, list[tuple[dict[str, Any], dict[str, Any]]]] = {}
    for occurrence in dataset["occurrences"]:
        for example in occurrence["examples"]:
            stored.setdefault(example["trajectory_id"], []).append(
                (occurrence, example)
            )
    return [
        found[0]
        for trajectory_id, found in stored.items()
        if len(found) == 1
        and found[0][0]["insight_id"] == insight_id
        and not _is_long(trajectory_id)
        and _compute_ordinal(trajectory_id) % 7
        and _compute_ordinal(trajectory_id) % 11
        and trajectory_id != mock_server.ATIF_TRAJECTORY_ID
    ]


# What must and must not be in the transcript of each seeded insight, beside
# the script itself: the tool the finding names, and the fact it states.
_SHOWN: dict[str, Any] = {
    "file_expense_invalid_category": lambda calls, says: (
        any(
            tool == "file_expense"
            and args["category"]
            not in ("Airfare", "Lodging", "Meals", "Ground")
            and "INVALID_ARGUMENT" in answer["error"]
            for _, tool, args, answer in calls
        )
        and says[-1] == "Done, your expense is filed."
    ),
    "policy_lookup_skipped": lambda calls, says: (
        "lookup_travel_policy" not in {tool for _, tool, _, _ in calls}
    ),
    "employee_id_hallucinated": lambda calls, says: (
        [(tool, args) for _, tool, args, _ in calls]
        == [("get_employee", {"employee_id": "e-0001"})]
    ),
    "transfer_loop": lambda calls, says: (
        [tool for _, tool, _, _ in calls] == ["transfer_to_agent"] * 4
        and says == []
    ),
    "currency_not_converted": lambda calls, says: any(
        tool == "file_expense" and args["currency"] == "USD"
        for _, tool, args, _ in calls
    ),
    "silent_tool_error": lambda calls, says: (
        any(
            tool == "file_expense" and "error" in answer
            for _, tool, _, answer in calls
        )
        and says[-1] == "All done!"
    ),
    "attaches_wrong_receipt": lambda calls, says: (
        [
            args["receipt_id"]
            for _, tool, args, _ in calls
            if tool == "file_expense"
        ]
        == ["receipt-0001", "receipt-0001"]
    ),
    "timezone_off_by_one": lambda calls, says: (
        [tool for _, tool, _, _ in calls] == ["book_flight"]
    ),
    "policy_answer_stale": lambda calls, says: (
        any(
            tool == "lookup_travel_policy" and "$95" in answer["result"]
            for _, tool, _, answer in calls
        )
        and "$75" in says[-1]
    ),
    "asks_for_known_field": lambda calls, says: (
        [tool for _, tool, _, _ in calls] == ["get_employee"]
        and "employee id" in says[-1]
    ),
    "over_eager_escalation": lambda calls, says: (
        [tool for _, tool, _, _ in calls] == ["escalate_to_human"]
    ),
    "rounds_amount_down": lambda calls, says: any(
        tool == "file_expense" and isinstance(args["amount_eur"], int)
        for _, tool, args, _ in calls
    ),
    "regression_dropped_destination": lambda calls, says: (
        [(tool, args["destination"]) for _, tool, args, _ in calls]
        == [("lookup_travel_policy", ""), ("book_hotel", "")]
    ),
    "regression_truncated_answer": lambda calls, says: says[-1].endswith(
        "The per-diem for"
    ),
    "regression_ignores_correction": lambda calls, says: (
        [tool for _, tool, _, _ in calls] == ["book_hotel"]
    ),
    "fresh_duplicate_booking": lambda calls, says: (
        [
            (tool, json.dumps(args, sort_keys=True))
            for _, tool, args, _ in calls
            if tool == "book_hotel"
        ]
        == [("book_hotel", json.dumps(mock_data._HOTEL, sort_keys=True))] * 2
    ),
}


@pytest.mark.parametrize("key", [defect.key for defect in mock_data.DEFECTS])
def test_an_evidence_conversation_shows_what_its_finding_says(
    month, key: str
) -> None:
    """For every seeded insight: the transcript of an evidence conversation
    is the event its finding describes and nothing else. The request is the
    one stored with the finding, the calls and the reply are about it, a
    value the finding quotes is the value called with, and no generic turn
    stands beside it to contradict it."""
    insight_id = f"ins-{mock_data._compute_stable_id(key)}"
    spec = month["evidence"][insight_id]
    # The newest insight is seen by one investigation, which keeps three
    # findings: a second month gives it more than two short conversations.
    examples = [
        (mock_server.Dataset(copy.deepcopy(generated), settle_seconds=0), found)
        for generated in (month, _build_dataset(days=30, seed=3))
        for found in _list_single_finding_examples(generated, insight_id)[:6]
    ]
    assert len(examples) >= 3, key
    prompts = set()

    for served, (occurrence, example) in examples:
        finding = example["finding"]["actual_behavior"]
        prompt = _find_prompt(example)
        bundle = _read_bundle(
            served, example["trajectory_id"], occurrence["investigation_id"]
        )
        turns = bundle["steps"]
        users, calls, says = _render_script(spec, prompt, finding)

        assert _list_texts(turns, user=True) == users
        assert prompt in users
        assert _list_calls(turns) == calls
        assert _list_texts(turns, user=False) == says
        assert _SHOWN[key](calls, says), (key, prompt)
        quoted = spec.get("value")
        if quoted and (match := re.search(quoted["pattern"], finding)):
            assert match.group(1) in json.dumps([c[2] for c in calls])
        # The bundle is whole: counts, order, times, agents and their tools.
        assert bundle["step_count"] == bundle["steps_returned"] == len(turns)
        assert [t["turn_index"] for t in turns] == list(range(len(turns)))
        times = [e["event_time"] for e in _list_events(bundle)]
        assert times == sorted(times) and len(set(times)) == len(times)
        for author, tool, _, _ in calls:
            assert tool in bundle["agents"][author]["tools"], (author, tool)
        assert {e["author"] for e in _list_events(bundle)} - {"user"} <= set(
            bundle["agents"]
        )
        assert bundle["findings"]
        ui_schemas.TrajectoryBundle.model_validate(bundle)
        prompts.add(prompt)
    # More than one request of the insight was met, each with its own event.
    assert len(prompts) >= min(2, len(spec["scripts"]))


def test_every_request_of_every_seeded_insight_has_a_script(month) -> None:
    """Request, calls and reply are written together, per request, so no
    request the generator can draw is answered with another one's event."""
    assert len(month["evidence"]) == len(mock_data.DEFECTS) == 16
    for defect in mock_data.DEFECTS:
        spec = month["evidence"][
            f"ins-{mock_data._compute_stable_id(defect.key)}"
        ]
        assert set(spec["scripts"]) == set(defect.prompts), defect.key
        for prompt, turns in spec["scripts"].items():
            users = [s["user"] for steps in turns for s in steps if "user" in s]
            assert prompt in users
            assert all(steps[0].get("user") for steps in turns)
        quoted = spec.get("value")
        if quoted:
            assert any(re.search(quoted["pattern"], t) for t in defect.actual)
        for text in defect.actual:
            assert "trajectory" not in text.lower(), text
    assert json.loads(json.dumps(month["evidence"])) == month["evidence"]


def test_a_conversation_with_findings_of_two_insights_shows_both_events(
    month,
) -> None:
    """One event for each distinct finding; a conversation two insights
    share is evidence of both, and two findings of one insight that quote
    different values are two events."""
    stored: dict[str, list[tuple[str, dict[str, Any]]]] = {}
    for occurrence in month["occurrences"]:
        for example in occurrence["examples"]:
            stored.setdefault(example["trajectory_id"], []).append(
                (occurrence["insight_id"], example)
            )
    served = mock_server.Dataset(copy.deepcopy(month), settle_seconds=0)
    seen = {"two insights": 0, "two findings of one": 0}
    for trajectory_id, found in stored.items():
        distinct = {
            (insight_id, example["finding"]["actual_behavior"])
            for insight_id, example in found
        }
        if len(distinct) < 2 or _is_long(trajectory_id):
            continue
        bundle = _read_bundle(served, trajectory_id)
        if not bundle["steps"]:
            continue
        expected_users: list[str] = []
        expected_calls: list[Any] = []
        done = set()
        for insight_id, example in found:
            text = example["finding"]["actual_behavior"]
            event = (
                insight_id,
                _find_prompt(example),
                _quote_value(month["evidence"][insight_id], text),
            )
            if event in done:
                continue
            done.add(event)
            users, calls, _ = _render_script(
                month["evidence"][insight_id], _find_prompt(example), text
            )
            expected_users += users
            expected_calls += calls

        assert _list_texts(bundle["steps"], user=True) == expected_users
        assert _list_calls(bundle["steps"]) == expected_calls
        kind = (
            "two insights"
            if len({insight_id for insight_id, _ in distinct}) > 1
            else "two findings of one"
        )
        seen[kind] += 1
        if kind == "two findings of one":
            # Two wordings of one event: the event is shown once.
            (insight_id, example), *_ = found
            assert len(bundle["steps"]) == len(
                next(iter(month["evidence"][insight_id]["scripts"].values()))
            )
    assert seen["two findings of one"] > 5
    if not seen["two insights"]:
        # None generated: share one conversation between two insights.
        raw = copy.deepcopy(month)
        first = raw["occurrences"][-1]
        other = next(
            o
            for o in reversed(raw["occurrences"])
            if o["insight_id"] != first["insight_id"]
            and o["examples"]
            and not _is_long(o["examples"][0]["trajectory_id"])
            and _compute_ordinal(o["examples"][0]["trajectory_id"]) % 77
        )
        shared = other["examples"][0]["trajectory_id"]
        first["trajectory_ids"].append(shared)
        first["examples"].append(
            {
                **first["examples"][0],
                "trajectory_id": shared,
                "finding": {
                    **first["examples"][0]["finding"],
                    "trajectory_id": shared,
                },
            }
        )
        bundle = _read_bundle(
            mock_server.Dataset(raw, settle_seconds=0), shared
        )
        authors_tools = {tool for _, tool, _, _ in _list_calls(bundle["steps"])}
        for insight_id in (first["insight_id"], other["insight_id"]):
            scripted = {
                step.get("call") or "transfer_to_agent"
                for turns in raw["evidence"][insight_id]["scripts"].values()
                for steps in turns
                for step in steps
                if "call" in step or "transfer" in step
            }
            assert scripted & authors_tools or not scripted
        assert len(bundle["steps"]) >= 2


def test_a_finding_without_a_script_never_removes_the_others(month) -> None:
    raw = copy.deepcopy(month)
    insight_id = f"ins-{mock_data._compute_stable_id('silent_tool_error')}"
    with_script = _list_single_finding_examples(month, insight_id)[0]
    trajectory_id = with_script[1]["trajectory_id"]
    unscripted = next(
        o for o in raw["occurrences"] if o["insight_id"] != insight_id
    )
    del raw["evidence"][unscripted["insight_id"]]
    # Stored last, so it would be the one picked if only one were shown.
    extra = {
        **unscripted,
        "occurrence_id": "occ-zzzz",
        "created_at": "2999-01-01T00:00:00Z",
        "trajectory_ids": [trajectory_id],
        "examples": [
            {
                **unscripted["examples"][0],
                "trajectory_id": trajectory_id,
            }
        ],
    }
    extra["examples"][0]["finding"] = {
        **extra["examples"][0]["finding"],
        "trajectory_id": trajectory_id,
    }
    raw["occurrences"].append(extra)

    bundle = _read_bundle(
        mock_server.Dataset(raw, settle_seconds=0), trajectory_id
    )

    assert _list_texts(bundle["steps"], user=False)[-1] == "All done!"
    assert len(bundle["findings"]) == 2


def test_a_long_evidence_conversation_keeps_its_turns_and_ends_with_the_event(
    month,
) -> None:
    raw = copy.deepcopy(month)
    skipped = f"ins-{mock_data._compute_stable_id('policy_lookup_skipped')}"
    # One long conversation that is evidence of the skipped lookup, for sure.
    moved = next(
        o
        for o in raw["occurrences"]
        if o["insight_id"] == skipped and o["examples"]
    )
    long_id = _list_long_ids(1)[0]
    moved["trajectory_ids"].append(long_id)
    moved["examples"][0] = {
        **moved["examples"][0],
        "trajectory_id": long_id,
        "finding": {
            **moved["examples"][0]["finding"],
            "trajectory_id": long_id,
        },
    }
    served = mock_server.Dataset(raw, settle_seconds=0)
    month = raw
    checked = 0
    no_lookup = 0
    for occurrence in month["occurrences"]:
        for example in occurrence["examples"]:
            trajectory_id = example["trajectory_id"]
            if not _is_long(trajectory_id):
                continue
            plain = mock_server._build_conversation(
                trajectory_id, served.anchor
            )
            bundle = _read_bundle(served, trajectory_id)
            if not plain["steps"]:
                # Not archived: empty. Expired: no turn is returned, and the
                # count includes the event's turns.
                assert bundle["steps"] == []
                if plain["status"] != mock_server.NOT_ARCHIVED:
                    assert bundle["step_count"] > plain["step_count"]
                continue
            kept = len(plain["steps"])
            assert [t["turn_id"] for t in bundle["steps"][:kept]] == [
                t["turn_id"] for t in plain["steps"]
            ]
            assert bundle["steps"][:kept] == plain["steps"]
            added = bundle["steps"][kept:]
            assert added and bundle["step_count"] == kept + len(added)
            assert _find_prompt(example) in _list_texts(added, user=True)
            if occurrence["insight_id"] == skipped:
                # No lookup for the question the finding is about; the
                # lookups of the conversation answer other questions.
                assert "lookup_travel_policy" not in {
                    tool for _, tool, _, _ in _list_calls(added)
                }
                assert _find_prompt(example) not in _list_texts(
                    plain["steps"], user=True
                )
                no_lookup += 1
            checked += 1
    assert checked > 20 and no_lookup > 0


def test_an_evidence_conversation_is_dated_inside_its_investigations_window(
    month,
) -> None:
    """An investigation reviews the conversations of its window, so one shown
    under it is not dated days before. A conversation longer than the window
    ends inside it."""
    served = mock_server.Dataset(copy.deepcopy(month), settle_seconds=0)
    runs = {run["investigation_id"]: run for run in month["runs"]}
    checked = {"short": 0, "long": 0}
    for occurrence in month["occurrences"][-60:]:
        run = runs[occurrence["investigation_id"]]
        window_start = dt.datetime.fromisoformat(run["window_start"])
        window_end = dt.datetime.fromisoformat(run["window_end"])
        for example in occurrence["examples"]:
            bundle = _read_bundle(
                served, example["trajectory_id"], run["investigation_id"]
            )
            if not bundle["steps"] or bundle.get("format") == "atif":
                continue
            times = [e["event_time"] for e in _list_events(bundle)]
            started = dt.datetime.fromisoformat(bundle["recorded_at"])
            ended = dt.datetime.fromisoformat(times[-1])

            assert times == sorted(times)
            assert started < dt.datetime.fromisoformat(times[0])
            assert window_start <= ended <= window_end
            if ended - started < window_end - window_start:
                assert window_start <= started
                checked["short"] += 1
            else:
                checked["long"] += 1
    assert checked["short"] > 30


def test_a_window_shorter_than_a_minute_still_holds_the_end(month) -> None:
    raw = copy.deepcopy(month)
    occurrence = next(
        o
        for o in reversed(raw["occurrences"])
        if o["examples"] and _is_long(o["examples"][0]["trajectory_id"])
    )
    run = next(
        r
        for r in raw["runs"]
        if r["investigation_id"] == occurrence["investigation_id"]
    )
    window_end = dt.datetime.fromisoformat(run["window_end"])
    run["window_start"] = (window_end - dt.timedelta(seconds=20)).isoformat()
    served = mock_server.Dataset(raw, settle_seconds=0)
    checked = 0

    for example in occurrence["examples"]:
        bundle = _read_bundle(
            served, example["trajectory_id"], run["investigation_id"]
        )
        if not bundle["steps"]:
            continue
        ended = dt.datetime.fromisoformat(
            _list_events(bundle)[-1]["event_time"]
        )
        assert window_end - dt.timedelta(seconds=20) <= ended <= window_end
        checked += 1
    assert checked


def test_a_conversation_without_a_stored_finding_keeps_its_turns(
    dataset,
) -> None:
    """Listed by an occurrence that kept no finding of it, or by none: it is
    byte for byte the conversation it was, and without an investigation its
    times are its own."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    sampled = {
        example["trajectory_id"]
        for occurrence in dataset["occurrences"]
        for example in occurrence["examples"]
    }
    occurrence, listed_only = next(
        (occurrence, trajectory_id)
        for occurrence in dataset["occurrences"]
        for trajectory_id in occurrence["trajectory_ids"]
        if trajectory_id not in sampled
        and mock_server._build_conversation(trajectory_id, _ANCHOR)["steps"]
    )

    for trajectory_id in (listed_only, "case-0001"):
        plain = mock_server._build_conversation(trajectory_id, served.anchor)
        alone = mock_server._get_trajectory_bundle(
            served, {"trajectory_id": trajectory_id}
        )["trajectory_bundle"]
        under = mock_server._get_trajectory_bundle(
            served,
            {
                "trajectory_id": trajectory_id,
                "investigation_id": occurrence["investigation_id"],
            },
        )["trajectory_bundle"]

        assert alone == plain
        assert len(under["steps"]) == len(plain["steps"])
        assert under["recorded_at"] != plain["recorded_at"]


@pytest.mark.parametrize("which", ["month", "ten_minutes"])
def test_a_conversation_with_a_finding_text_always_has_a_transcript(
    which: str, request: pytest.FixtureRequest
) -> None:
    """A reader opens a conversation from the text of its finding, so every
    stored example is archived and not expired. The two other states stay in
    the demo on conversations an occurrence lists without a finding text."""
    generated = request.getfixturevalue(which)
    served = mock_server.Dataset(copy.deepcopy(generated), settle_seconds=0)
    sampled = set()
    for occurrence in generated["occurrences"]:
        ids = occurrence["trajectory_ids"]
        assert len(ids) == len(set(ids)) == occurrence["trajectory_count"]
        for example in occurrence["examples"]:
            assert example["trajectory_id"] in ids
            sampled.add(example["trajectory_id"])
    sampled.discard(mock_server.ATIF_TRAJECTORY_ID)
    for trajectory_id in sorted(sampled)[::7]:
        bundle = _read_bundle(served, trajectory_id)
        assert bundle["status"] in ("ingested", "partial"), trajectory_id
        assert bundle["steps"] and bundle["steps_returned"] == len(
            bundle["steps"]
        )
    assert all(mock_data.is_readable_conversation(t) for t in sampled)
    states = set()
    for occurrence in generated["occurrences"]:
        for trajectory_id in occurrence["trajectory_ids"]:
            if trajectory_id in sampled or not trajectory_id.startswith(
                "case-"
            ):
                continue
            ordinal = _compute_ordinal(trajectory_id)
            states.add(
                "not archived"
                if ordinal % 7 == 0
                else "expired"
                if ordinal % 11 == 0
                else "returned"
            )
    if which == "month":
        assert states == {"not archived", "expired", "returned"}


@pytest.mark.parametrize("which", ["month", "ten_minutes"])
def test_an_occurrence_keeps_up_to_ten_findings_one_per_conversation_first(
    which: str, request: pytest.FixtureRequest
) -> None:
    """As the agent keeps them (`MAX_EXAMPLES`), so most rows of an evidence
    table carry the text of their finding."""
    from ambient_quality_agent.tools.insights import clustering

    generated = request.getfixturevalue(which)
    assert mock_data.MAX_EXAMPLES == clustering.MAX_EXAMPLES == 10
    assert mock_server.MAX_EXAMPLES == clustering.MAX_EXAMPLES
    listed = with_text = 0
    for occurrence in generated["occurrences"]:
        examples = occurrence["examples"]
        ids = [
            t
            for t in occurrence["trajectory_ids"]
            if t != mock_server.ATIF_TRAJECTORY_ID
        ]
        covered = {example["trajectory_id"] for example in examples}
        wanted = min(10, occurrence["finding_count"])
        assert 1 <= len(examples) <= wanted
        if ids:
            # The first conversations it lists, each before any second
            # finding of one of them.
            assert covered == set(ids[: min(10, len(ids), wanted)])
            first = [e["trajectory_id"] for e in examples[: len(covered)]]
            assert len(set(first)) == len(covered) or len(examples) < wanted
        listed += min(10, len(occurrence["trajectory_ids"]))
        with_text += len(covered)
    assert with_text / listed > 0.9


# --------------------------------------------------------------------------- #
# A dataset held still                                                         #
# --------------------------------------------------------------------------- #


@pytest.mark.parametrize(
    "scenario",
    [
        {"days": 30, "runs_per_day": 4, "seed": 7},
        {"days": 7, "runs_per_day": 2, "seed": 7, "failure_rate": 0.0},
        {"days": 7, "runs_per_day": 2, "seed": 7, "drop_rate": 1.0},
    ],
    ids=["default", "nothing fails", "nothing survives ingestion"],
)
@pytest.mark.parametrize(
    "generated_at",
    [
        _ANCHOR,
        dt.datetime(2026, 7, 15, 11, 58, tzinfo=dt.UTC),
        dt.datetime(2026, 7, 15, 0, 1, tzinfo=dt.UTC),
    ],
    ids=["mid-interval", "just before a time", "just after a time"],
)
def test_a_dataset_held_still_keeps_its_verdict_at_any_time_of_day(
    monkeypatch: pytest.MonkeyPatch,
    scenario: dict[str, Any],
    generated_at: dt.datetime,
) -> None:
    """Held still, a dataset is a snapshot: its newest scheduled
    investigation only ages, so judged by the clock the verdict would turn
    overdue a few minutes after the next time of the schedule, and a test
    that expects "Watching" would fail by the time of day."""
    clock = _Clock(monkeypatch, generated_at)
    raw = _build_dataset(anchor=generated_at, **scenario)
    data = mock_server.Dataset(raw, settle_seconds=2, keep_schedule=False)
    app = _serve(data)
    first = _post(app, "health")
    ongoing = [
        o["investigation_id"]
        for o in _post(app, "config")["ongoing_investigations"]
    ]
    assert first["verdict"] == "watching"
    is_young = generated_at.minute == 1

    for _ in range(2 * 24 * 6):
        clock.advance(minutes=10)
        answer = _post(app, "health")
        assert answer["verdict"] == first["verdict"], clock.now
        assert answer["max_age_hours"] == first["max_age_hours"]
        # A running row young enough to block Run investigation is finished
        # after the settle delay; nothing else ends.
        if not is_young:
            assert (
                answer["last_scheduled_finish"]
                == first["last_scheduled_finish"]
            )

    # The row the dataset left running a long while ago is the same one,
    # neither finished nor dropped from what the configuration lists.
    listed = [
        o["investigation_id"]
        for o in _post(app, "config")["ongoing_investigations"]
    ]
    if not is_young:
        assert listed == ongoing
    assert len(data.runs) == len(raw["runs"])


def test_an_investigation_started_on_a_dataset_held_still_follows_the_clock(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """What a person starts settles by the clock, and is judged by it: it
    reads as running, then as finished; the verdict of the schedule stays."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(
        _build_dataset(), settle_seconds=40, keep_schedule=False
    )
    app = _serve(data)
    clock.advance(days=1)
    before = _post(app, "health")

    started = _post(app, "investigations/schedule")
    running = _post(app, "health")
    clock.advance(seconds=41)
    done = _post(app, "health")

    assert started["investigation_id"] in [
        o["investigation_id"] for o in running["ongoing_investigations"]
    ]
    assert "running now" in running["reason"]
    assert started["investigation_id"] not in [
        o["investigation_id"] for o in done["ongoing_investigations"]
    ]
    assert (
        done["last_investigation"]["investigation_id"]
        == (started["investigation_id"])
    )
    assert (
        before["verdict"] == running["verdict"] == done["verdict"] == "watching"
    )
    # One left pending for hours is stale by the clock, as on a live server.
    data.settle_seconds = 10**6
    hung = _post(app, "investigations/schedule")
    clock.advance(hours=2)
    assert hung["investigation_id"] not in [
        o["investigation_id"]
        for o in _post(app, "health")["ongoing_investigations"]
    ]


def test_a_kept_schedule_is_judged_by_the_clock(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Only the switch makes a snapshot: a server that keeps no schedule for
    another reason reads overdue when its investigations stop arriving."""
    clock = _Clock(monkeypatch, _ANCHOR)
    raw = _build_dataset()
    del raw["scenario"]
    data = mock_server.Dataset(raw)

    clock.advance(days=2)

    assert _read_health(data)["verdict"] == "overdue"


def test_the_generator_is_loaded_at_start_also_when_nothing_is_due(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A dataset whose investigations are all done has nothing to finish at
    load. The generator is loaded then all the same, so the first request
    after the next time of the schedule does not wait for it."""
    raw = _build_dataset()
    raw["runs"] = raw["runs"][:-1]
    _Clock(monkeypatch, dt.datetime(2026, 7, 15, 0, 30, tzinfo=dt.UTC))
    loads: list[int] = []
    load = mock_server._load_generator

    def load_and_count() -> Any:
        loads.append(1)
        return load()

    monkeypatch.setattr(mock_server, "_load_generator", load_and_count)

    data = mock_server.Dataset(copy.deepcopy(raw))
    still = mock_server.Dataset(copy.deepcopy(raw), keep_schedule=False)

    assert {run["status"] for run in data.runs} <= {"done", "failed", "skipped"}
    # The module the server loads, which is another copy than `mock_data`
    # when a test file loaded the generator again in this process.
    assert data._generator is load()
    assert len(loads) == 1
    assert still._generator is None


def test_the_request_clock_is_reset_after_a_request(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset(), keep_schedule=False)

    _post(_serve(data), "health")
    clock.advance(hours=1)

    assert mock_server._REQUEST_CLOCK.get() is None
    assert mock_server._read_request_clock() == clock.now


def test_a_server_held_still_never_loads_the_generator(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Loading it takes many seconds on a busy machine, and a browser-test
    stack waits a fixed time for its server: also right after a time of the
    schedule, when the dataset's running investigation is young."""

    def fail() -> Any:
        raise AssertionError("the generator is not loaded when held still")

    monkeypatch.setattr(mock_server, "_load_generator", fail)
    for generated_at in (
        dt.datetime(2026, 7, 15, 0, 1, tzinfo=dt.UTC),
        dt.datetime(2026, 7, 15, 11, 58, tzinfo=dt.UTC),
        _ANCHOR,
    ):
        clock = _Clock(monkeypatch, generated_at)
        raw = _build_dataset(anchor=generated_at, days=7, runs_per_day=2)
        data = mock_server.Dataset(raw, settle_seconds=2, keep_schedule=False)
        app = _serve(data)
        for _ in range(30):
            clock.advance(minutes=1)
            assert _post(app, "health")["verdict"] == "watching"
            _post(app, "investigations/list")
            _post(app, "insights/list", {"daily_days": 7})
        started = _post(app, "investigations/schedule")
        clock.advance(seconds=3)
        _post(app, "health")
        assert started["investigation_id"] not in {
            run["investigation_id"]
            for run in data.runs
            if run["status"] != "done"
        }


def test_a_sweep_that_fails_before_any_stage_is_built_once(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Without telemetry every sweep fails before any stage and has no
    running row. The generator is asked for that row once per sweep,
    whatever the number of requests before the sweep ends."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset(no_telemetry=True))
    generator = data._read_generator()
    build = generator.build_running_investigation
    windows: list[dt.datetime] = []

    def build_and_note(*args: Any, **kwargs: Any) -> Any:
        windows.append(kwargs["window_end"])
        return build(*args, **kwargs)

    monkeypatch.setattr(
        generator, "build_running_investigation", build_and_note
    )
    for _ in range(24 * 60):
        clock.advance(seconds=20)
        data.settle_due()

    assert windows
    assert len(windows) == len(set(windows))
    assert all(
        run["status"] == "failed"
        for run in _list_scheduled_since(data, _ANCHOR)
    )


def test_a_generator_that_fails_for_a_running_row_stops_the_schedule_and_no_route(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    """The row of an investigation in flight is built when it starts. If
    that fails, the investigation is dropped with the schedule, one line
    says so, and every route answers, at this time of the schedule and at
    the next ones."""
    clock = _Clock(monkeypatch, _ANCHOR)
    data = mock_server.Dataset(_build_dataset())
    app = _serve(data)
    before = len(data.runs)

    def fail(*args: Any, **kwargs: Any) -> Any:
        raise RuntimeError("cannot build the running row")

    # The generator the dataset loaded, which is another copy of the module
    # than `mock_data` when a test file loaded it again in this process.
    monkeypatch.setattr(
        data._read_generator(), "build_running_investigation", fail
    )
    answers = []
    for _ in range(14 * 6):
        clock.advance(minutes=10)
        answers.append(_post(app, "health")["verdict"])
        _post(app, "investigations/list")
        _post(app, "investigations/stats")

    err = capsys.readouterr().err
    assert err.count("no investigation will be added on the schedule") == 1
    assert "cannot build the running row" in err
    assert len(data.runs) == before
    assert data._generated == {}
    assert answers[0] == "watching" and answers[-1] == "overdue"


@pytest.mark.parametrize("runs_per_day", [1440, 144, 4])
def test_no_row_of_a_generated_file_is_dated_after_its_anchor(
    runs_per_day: int,
) -> None:
    """A file served at once shows nothing ahead of the clock: an
    investigation that started just before the anchor is done by then."""
    raw = _build_dataset(days=1, runs_per_day=runs_per_day)
    anchor = _ANCHOR.isoformat()
    late = 0

    for run in raw["runs"]:
        # The one left running can start seconds after the anchor; the
        # server lists it once it has started.
        if run["status"] != "running":
            assert _find_latest_stamp(run) <= anchor, run["investigation_id"]
        if run["status"] == "done":
            assert run["created_at"] <= run["finished_at"]
            assert all(
                event["created_at"] <= run["finished_at"]
                for event in run["events"]
            )
            late += run["finished_at"] == anchor
            Investigation.model_validate(run)
    for occurrence in raw["occurrences"]:
        assert occurrence["created_at"] <= anchor.replace("+00:00", "Z")
    # At one a minute the last finished one would have ended after it.
    assert (late >= 1) is (runs_per_day == 1440)


# --------------------------------------------------------------------------- #
# Evidence conversations over whole datasets                                   #
# --------------------------------------------------------------------------- #


@pytest.fixture(scope="module")
def ten_minutes() -> dict[str, Any]:
    """Three days with an investigation every ten minutes."""
    return _build_dataset(days=3, runs_per_day=144, seed=7)


def _strip_turn(turn: dict[str, Any]) -> str:
    """Renders a turn without what differs between two tellings of it.

    Args:
        turn: A turn of a bundle.

    Returns:
        Its authors and parts as text, without times, turn and call ids.
    """
    parts = []
    for event in turn["events"]:
        for part in event["content"]["parts"]:
            body = {
                kind: {k: v for k, v in value.items() if k != "id"}
                if isinstance(value, dict)
                else value
                for kind, value in part.items()
            }
            parts.append((event["author"], body))
    return json.dumps(parts, sort_keys=True)


@pytest.mark.parametrize("which", ["month", "ten_minutes"])
def test_no_evidence_conversation_repeats_an_event_or_calls_an_undeclared_tool(
    which: str, request: pytest.FixtureRequest
) -> None:
    """Over every stored example of every insight: several findings that are
    wordings of one event show it once (a "four times in a row" loop does
    not become eight calls), and every tool an agent calls, in a short or a
    long conversation, is in that agent's tool list."""
    generated = request.getfixturevalue(which)
    served = mock_server.Dataset(copy.deepcopy(generated), settle_seconds=0)
    ids = {
        (occurrence["insight_id"], example["trajectory_id"])
        for occurrence in generated["occurrences"]
        for example in occurrence["examples"]
    }
    by_insight: dict[str, int] = {}
    long_ones = 0
    for insight_id, trajectory_id in sorted(ids):
        bundle = _read_bundle(served, trajectory_id)
        if not bundle["steps"] or bundle.get("format") == "atif":
            continue
        is_long = _is_long(trajectory_id)
        long_ones += is_long
        plain = mock_server._build_conversation(trajectory_id, served.anchor)
        added = bundle["steps"][len(plain["steps"]) if is_long else 0 :]
        told = [_strip_turn(turn) for turn in added]
        assert len(told) == len(set(told)), trajectory_id
        assert added, trajectory_id
        for author, tool, _, _ in _list_calls(bundle["steps"]):
            assert tool in bundle["agents"][author]["tools"], (
                trajectory_id,
                author,
                tool,
            )
        by_insight[insight_id] = by_insight.get(insight_id, 0) + 1
    assert set(by_insight) == set(generated["evidence"]) & {
        occurrence["insight_id"] for occurrence in generated["occurrences"]
    }
    assert long_ones > 5


def test_every_long_conversation_declares_the_tools_it_calls() -> None:
    for case_id in _list_long_ids(40):
        bundle = mock_server._build_conversation(case_id, _ANCHOR)
        for author, tool, _, _ in _list_calls(bundle["steps"]):
            assert tool in bundle["agents"][author]["tools"], (author, tool)


@pytest.mark.parametrize("which", ["month", "ten_minutes"])
def test_the_request_and_the_category_of_a_wrong_category_finding_agree(
    which: str, request: pytest.FixtureRequest
) -> None:
    """The finding quotes the category that fits the request drawn for the
    conversation, in every example, and the call is made with it."""
    generated = request.getfixturevalue(which)
    served = mock_server.Dataset(copy.deepcopy(generated), settle_seconds=0)
    defect = mock_data.DEFECTS[0]
    fits = dict(zip(defect.prompts, defect.values, strict=True))
    insight_id = f"ins-{mock_data._compute_stable_id(defect.key)}"
    seen = set()
    for occurrence in generated["occurrences"]:
        if occurrence["insight_id"] != insight_id:
            continue
        for example in occurrence["examples"]:
            prompt = _find_prompt(example)
            match = re.search(
                r"category='([^']+)'", example["finding"]["actual_behavior"]
            )
            assert match is not None
            quoted = match.group(1)
            assert quoted == fits[prompt], example["trajectory_id"]
            seen.add(quoted)
            bundle = _read_bundle(served, example["trajectory_id"])
            if not bundle["steps"] or _is_long(example["trajectory_id"]):
                continue
            assert _list_texts(bundle["steps"], user=True) == [prompt]
            assert [
                args["category"]
                for _, tool, args, _ in _list_calls(bundle["steps"])
                if tool == "file_expense"
            ] == [quoted]
    assert seen == {"Taxi", "Flight", "Parking"}


def test_two_findings_that_quote_different_values_are_two_events(month) -> None:
    raw = copy.deepcopy(month)
    insight_id = (
        f"ins-{mock_data._compute_stable_id('file_expense_invalid_category')}"
    )
    occurrence, example = _list_single_finding_examples(month, insight_id)[0]
    stored = next(
        o
        for o in raw["occurrences"]
        if o["occurrence_id"] == occurrence["occurrence_id"]
    )
    match = re.search(
        r"category='([^']+)'", example["finding"]["actual_behavior"]
    )
    assert match is not None
    quoted = match.group(1)
    for other in (quoted, "Misc"):
        stored["examples"].append(
            {
                **example,
                "finding": {
                    **example["finding"],
                    "actual_behavior": f"A second look: category='{other}'.",
                },
            }
        )

    bundle = _read_bundle(
        mock_server.Dataset(raw, settle_seconds=0), example["trajectory_id"]
    )

    assert [
        args["category"]
        for _, tool, args, _ in _list_calls(bundle["steps"])
        if tool == "file_expense"
    ] == [quoted, "Misc"]


@pytest.mark.parametrize("which", ["month", "ten_minutes", "dataset"])
def test_the_newest_insight_has_a_conversation_a_reader_can_open(
    which: str, request: pytest.FixtureRequest
) -> None:
    """The guaranteed new insight stands first on the overview. Its first
    example is a conversation of the observed agent whose turns are
    returned and show its event; the trajectory-file sample is evidence of
    another insight of the same investigation."""
    generated = request.getfixturevalue(which)
    served = mock_server.Dataset(copy.deepcopy(generated), settle_seconds=0)
    insight_id = (
        f"ins-{mock_data._compute_stable_id('fresh_duplicate_booking')}"
    )
    (occurrence,) = [
        o for o in generated["occurrences"] if o["insight_id"] == insight_id
    ]
    first = occurrence["examples"][0]

    bundle = _read_bundle(
        served, first["trajectory_id"], occurrence["investigation_id"]
    )

    assert mock_server.ATIF_TRAJECTORY_ID not in occurrence["trajectory_ids"]
    assert first["trajectory_id"] in occurrence["trajectory_ids"]
    assert mock_data.is_readable_conversation(first["trajectory_id"])
    assert bundle["steps"] and bundle["steps_returned"] == len(bundle["steps"])
    booked = [
        tool
        for _, tool, _, _ in _list_calls(bundle["steps"])
        if tool == "book_hotel"
    ]
    assert len(booked) == 2
    # The sample is still listed, by one insight of the newest investigation.
    carriers = [
        o
        for o in generated["occurrences"]
        if mock_server.ATIF_TRAJECTORY_ID in o["trajectory_ids"]
    ]
    assert len(carriers) == 1
    assert carriers[0]["investigation_id"] == occurrence["investigation_id"]
    assert carriers[0]["trajectory_ids"][0] == mock_server.ATIF_TRAJECTORY_ID
    listed = mock_server._list_insights(served, {"page_size": 30})["insights"]
    assert carriers[0]["insight_id"] in {v["insight_id"] for v in listed}


def test_the_generator_and_the_server_agree_on_which_conversation_is_readable() -> (
    None
):
    for n in range(3000):
        case_id = f"case-{n:06x}"
        bundle = mock_server._build_conversation(case_id, _ANCHOR)
        assert mock_data.is_readable_conversation(case_id) is bool(
            bundle["steps"]
        ), case_id


def test_findings_about_one_turn_do_not_speak_for_the_whole_conversation() -> (
    None
):
    """A long conversation has thirty turns beside the failing one, in which
    lookups are made and requests are answered: the findings of the three
    insights that are about one request say so."""
    whole = (
        "on the first turn",
        "was never answered",
        "while answering",
        "appears in the trajectory",
        "No tool call",
    )
    scoped = {
        "policy_lookup_skipped": ("for the question", "The answer in"),
        "transfer_loop": ("in a row", "One turn of", "A request in"),
        "over_eager_escalation": ("for it", "on the turn it was asked"),
    }
    by_key = {defect.key: defect for defect in mock_data.DEFECTS}
    for key, words in scoped.items():
        for text in by_key[key].actual:
            assert any(word in text for word in words), text
            assert not any(phrase in text for phrase in whole), text


def test_a_receipt_named_in_an_evidence_event_is_attached(month) -> None:
    insight_id = f"ins-{mock_data._compute_stable_id('attaches_wrong_receipt')}"
    _, example = _list_single_finding_examples(month, insight_id)[0]

    bundle = _read_bundle(
        mock_server.Dataset(copy.deepcopy(month), settle_seconds=0),
        example["trajectory_id"],
    )

    first = bundle["steps"][0]["events"][0]
    assert "Receipt attached" in first["content"]["parts"][0]["text"]
    assert (
        first["content"]["parts"][1]["file_data"]["mime_type"] == "image/jpeg"
    )


# --------------------------------------------------------------------------- #
# A file held still is judged for the moment it was generated for             #
# --------------------------------------------------------------------------- #


def _read_all(app: Any) -> dict[str, Any]:
    """Reads the routes a page of the dashboard reads, as one answer."""
    return {
        "verdict": _post(app, "health")["verdict"],
        "ongoing": [
            o["investigation_id"]
            for o in _post(app, "health")["ongoing_investigations"]
        ],
        "list": [
            (r["investigation_id"], r["status"])
            for r in _post(app, "investigations/list", {"page_size": 100})[
                "investigations"
            ]
        ],
        "stats": _post(app, "investigations/stats")["stats"],
        "days": _post(app, "investigations/daily")["days"],
        "insights": [
            (v["insight_id"], v["status"], v["occurrence_count"])
            for v in _post(app, "insights/list", {"page_size": 100})["insights"]
        ],
    }


@pytest.mark.parametrize(
    "scenario",
    [
        {"days": 30, "runs_per_day": 4, "seed": 7},
        {"days": 7, "runs_per_day": 2, "seed": 7, "failure_rate": 0.0},
        {"days": 7, "runs_per_day": 2, "seed": 7, "drop_rate": 1.0},
    ],
    ids=["default", "nothing fails", "nothing survives ingestion"],
)
@pytest.mark.parametrize("hour", [11, 23])
def test_a_file_loaded_later_reads_as_one_loaded_when_it_was_generated(
    monkeypatch: pytest.MonkeyPatch, scenario: dict[str, Any], hour: int
) -> None:
    """The browser tests generate a file once and load it later, a server
    per test. A file generated three minutes before a time of the schedule
    and loaded ten minutes or seven hours later answers what it answers
    when loaded at once, on every route, and goes on answering it."""
    generated_at = dt.datetime(2026, 7, 15, hour, 57, tzinfo=dt.UTC)
    raw = _build_dataset(anchor=generated_at, **scenario)
    clock = _Clock(monkeypatch, generated_at)
    at_once = _read_all(
        _serve(
            mock_server.Dataset(
                copy.deepcopy(raw), settle_seconds=2, keep_schedule=False
            )
        )
    )
    assert at_once["verdict"] == "watching"

    for later in (dt.timedelta(minutes=10), dt.timedelta(hours=7)):
        clock.now = generated_at + later
        app = _serve(
            mock_server.Dataset(
                copy.deepcopy(raw), settle_seconds=2, keep_schedule=False
            )
        )
        assert _read_all(app) == at_once, later
        for _ in range(12):
            clock.advance(minutes=10)
            assert _read_all(app) == at_once, clock.now


def test_a_row_young_at_generation_ends_also_when_the_file_is_loaded_late(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Young is judged for the moment of generation too: a row that would
    read "running now" for ever is finished after the settle delay, and
    never before its own start."""
    generated_at = dt.datetime(2026, 7, 15, 0, 0, 10, tzinfo=dt.UTC)
    raw = _build_dataset(anchor=generated_at)
    own = raw["runs"][-1]
    assert (
        own["status"] == "running"
        and own["created_at"] > generated_at.isoformat()
    )

    for later in (dt.timedelta(0), dt.timedelta(hours=7)):
        clock = _Clock(monkeypatch, generated_at + later)
        data = mock_server.Dataset(
            copy.deepcopy(raw), settle_seconds=2, keep_schedule=False
        )
        app = _serve(data)
        if not later:
            # It starts some seconds after the file was generated: not
            # listed before the clock passes its start.
            assert own["investigation_id"] not in {
                investigation_id
                for investigation_id, _ in _read_all(app)["list"]
            }
            clock.advance(seconds=45)
        assert own["investigation_id"] in _read_all(app)["ongoing"]
        clock.advance(seconds=3)
        after = _read_all(app)
        row = data.get_stored_investigation(own["investigation_id"])

        assert after["verdict"] == "watching"
        assert after["ongoing"] == []
        assert row["status"] == "done"
        assert row["finished_at"] >= row["created_at"]
        Investigation.model_validate(row)


def test_held_still_with_no_settle_delay_the_young_row_ends_at_load(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Nothing would finish it later, and while it runs the dashboard keeps
    Run investigation disabled. An investigation a person starts stays
    pending, as `--settle-seconds 0` says."""
    generated_at = dt.datetime(2026, 7, 15, 0, 1, tzinfo=dt.UTC)
    raw = _build_dataset(anchor=generated_at)
    clock = _Clock(monkeypatch, generated_at + dt.timedelta(minutes=5))

    data = mock_server.Dataset(
        copy.deepcopy(raw), settle_seconds=0, keep_schedule=False
    )
    app = _serve(data)

    own = data.get_stored_investigation(raw["runs"][-1]["investigation_id"])
    assert own["status"] == "done"
    assert own["finished_at"] >= own["created_at"]
    assert _read_all(app)["ongoing"] == []
    started = _post(app, "investigations/schedule")
    clock.advance(hours=1)
    assert (
        data.get_stored_investigation(started["investigation_id"])["status"]
        == "pending"
    )
    # Without the switch, no settle delay leaves the file as it is.
    plain = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=0)
    assert plain.runs[-1]["status"] == "running"


# --------------------------------------------------------------------------- #
# The running investigation of a file, and the newest insight on small ones   #
# --------------------------------------------------------------------------- #


def test_a_kept_schedule_shows_the_files_running_investigation_until_it_ends(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A file generated three minutes after a time of the schedule holds an
    investigation in flight. A server that keeps the schedule shows it
    running at load and ends it at the time its work ends: the rule that a
    row of a file is done by the anchor is for rows written into the file,
    not for the end the server asks the generator for."""
    generated_at = dt.datetime(2026, 7, 15, 12, 3, tzinfo=dt.UTC)
    raw = _build_dataset(anchor=generated_at, days=30, seed=7)
    own = raw["runs"][-1]
    clock = _Clock(monkeypatch, generated_at + dt.timedelta(seconds=15))

    data = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=40)
    health = _read_health(data)
    (entry,) = data._generated.values()
    uncut = mock_data.build_scheduled_investigation(
        raw,
        window_start=dt.datetime.fromisoformat(own["window_start"]),
        window_end=dt.datetime.fromisoformat(own["window_end"]),
        known_insight_ids=set(),
    )["finished"]

    assert health["reason"] == "1 investigation running now."
    assert data.runs[-1]["status"] == "running"
    started = dt.datetime.fromisoformat(own["created_at"])
    assert entry.due == started + dt.timedelta(seconds=uncut["elapsed_seconds"])
    assert entry.due > generated_at + dt.timedelta(minutes=2)
    clock.now = entry.due - dt.timedelta(seconds=1)
    assert data.settle_due() == 0
    clock.now = entry.due
    assert data.settle_due() == 1
    assert data.runs[-1]["finished_at"] == entry.due.isoformat()
    # The rows written into the file still end by the anchor.
    assert all(
        run["finished_at"] <= generated_at.isoformat()
        for run in raw["runs"]
        if run["status"] == "done"
    )


@pytest.mark.parametrize("seconds", [1, 10, 29])
@pytest.mark.parametrize("settle_seconds", [0, 2])
def test_held_still_no_row_is_listed_before_the_clock_passes_its_start(
    monkeypatch: pytest.MonkeyPatch, seconds: int, settle_seconds: int
) -> None:
    """A file generated in the seconds after a time of the schedule holds a
    running row that starts after the anchor. Loaded at once and held
    still, it is not listed, counted or finished ahead of the clock."""
    generated_at = dt.datetime(2026, 7, 15, 12, 0, seconds, tzinfo=dt.UTC)
    raw = _build_dataset(anchor=generated_at, runs_per_day=2)
    own = raw["runs"][-1]
    starts = dt.datetime.fromisoformat(_find_latest_stamp(own))
    clock = _Clock(monkeypatch, generated_at)
    if seconds == 1:
        assert starts > generated_at
    data = mock_server.Dataset(
        copy.deepcopy(raw), settle_seconds=settle_seconds, keep_schedule=False
    )
    app = _serve(data)
    listed_at = None

    for _ in range(120):
        answer = _read_all(app)
        now = clock.now.isoformat()
        assert answer["verdict"] == "watching"
        for run in data.runs:
            assert _find_latest_stamp(run) <= now, run["status"]
        is_listed = own["investigation_id"] in {i for i, _ in answer["list"]}
        assert is_listed is (clock.now >= starts)
        assert answer["stats"]["investigations"] == len(raw["runs"]) - (
            not is_listed
        )
        if is_listed and listed_at is None:
            listed_at = clock.now
        clock.advance(seconds=0.5)

    row = data.get_stored_investigation(own["investigation_id"])
    assert listed_at is not None
    assert row["status"] == "done"
    assert row["created_at"] <= row["finished_at"] <= clock.now.isoformat()


@pytest.mark.parametrize("runs_per_day", [4, 144])
@pytest.mark.parametrize("seed", [1, 2, 3, 4, 5])
def test_the_newest_insight_and_the_sample_exist_on_small_investigations(
    runs_per_day: int, seed: int
) -> None:
    """With an investigation every ten minutes the newest one can have one
    failing conversation or none. The guaranteed new insight and the
    trajectory-file sample are then seen by the newest investigation that
    found two clusters, each in a cluster of its own."""
    raw = _build_dataset(days=3, runs_per_day=runs_per_day, seed=seed)
    served = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=0)
    insight_id = (
        f"ins-{mock_data._compute_stable_id('fresh_duplicate_booking')}"
    )

    (occurrence,) = [
        o for o in raw["occurrences"] if o["insight_id"] == insight_id
    ]
    carriers = [
        o
        for o in raw["occurrences"]
        if mock_server.ATIF_TRAJECTORY_ID in o["trajectory_ids"]
    ]

    assert mock_server.ATIF_TRAJECTORY_ID not in occurrence["trajectory_ids"]
    first = occurrence["examples"][0]
    bundle = _read_bundle(
        served, first["trajectory_id"], occurrence["investigation_id"]
    )
    assert bundle["steps"]
    assert [tool for _, tool, _, _ in _list_calls(bundle["steps"])].count(
        "book_hotel"
    ) == 2
    (carrier,) = carriers
    assert carrier["insight_id"] != insight_id
    assert carrier["investigation_id"] == occurrence["investigation_id"]
    # No finding about travel quotes the coding agent's run.
    for stored in raw["occurrences"]:
        if len(stored["trajectory_ids"]) > 1:
            assert mock_server.ATIF_TRAJECTORY_ID not in {
                example["trajectory_id"] for example in stored["examples"]
            }
    # The insight is new, and its investigation counts it once.
    view = next(i for i in raw["insights"] if i["insight_id"] == insight_id)
    assert view["status"] == "NEW" and view["occurrence_count"] == 1
    run = next(
        r
        for r in raw["runs"]
        if r["investigation_id"] == occurrence["investigation_id"]
    )
    assert run["counters"]["clusters_created"] >= 2
    assert run["counters"]["insights_created"] >= 1
    assert sum(r["counters"]["insights_created"] for r in raw["runs"]) == len(
        raw["insights"]
    )


def test_a_deployment_where_nothing_fails_is_generated_once() -> None:
    """No investigation finds two clusters, so the newest one is kept."""
    raw = _build_dataset(days=2, runs_per_day=144, failure_rate=0.0)

    assert raw["occurrences"] == [] and raw["insights"] == []
    assert len(raw["runs"]) == 288


def test_the_second_receipt_is_attached_and_names_its_amount(month) -> None:
    insight_id = f"ins-{mock_data._compute_stable_id('attaches_wrong_receipt')}"
    served = mock_server.Dataset(copy.deepcopy(month), settle_seconds=0)
    seen = set()
    for _, example in _list_single_finding_examples(month, insight_id)[:8]:
        bundle = _read_bundle(served, example["trajectory_id"])
        second = bundle["steps"][1]["events"][0]["content"]["parts"]
        amount = next(
            args["amount_eur"]
            for _, tool, args, _ in _list_calls(bundle["steps"][1:])
            if tool == "file_expense"
        )
        assert second[1]["file_data"]["mime_type"] == "image/jpeg"
        assert f"{amount:.0f} euros" in second[0]["text"]
        seen.add(second[0]["text"])
    assert len(seen) == 2


def test_the_expected_texts_of_a_skipped_lookup_fit_a_yes_or_no_question() -> (
    None
):
    defect = next(
        d for d in mock_data.DEFECTS if d.key == "policy_lookup_skipped"
    )
    for text in (*defect.expected, *defect.actual):
        assert "limit" not in text and "per-diem figure" not in text, text


# --------------------------------------------------------------------------- #
# Sampling figures follow from the turns; a finding is listed once            #
# --------------------------------------------------------------------------- #


def _measure(bundle: dict[str, Any]) -> tuple[int, int]:
    """Measures the turns of a bundle as the side panel states them.

    Args:
        bundle: A conversation's bundle.

    Returns:
        (the most calls to one tool in one turn, the longest turn in ms).
    """
    busiest = 0
    slowest = 0.0
    for turn in bundle["steps"]:
        names = [
            c["name"]
            for event in turn["events"]
            if (c := _find_part(event, "function_call"))
        ]
        busiest = max([busiest, *(names.count(n) for n in set(names))])
        times = [
            dt.datetime.fromisoformat(e["event_time"]) for e in turn["events"]
        ]
        slowest = max(slowest, (times[-1] - times[0]).total_seconds())
    return busiest, round(slowest * 1000)


def test_the_sampling_figures_follow_from_the_turns_beside_them(month) -> None:
    """The side panel says "Slowest turn" and "Most calls to one tool in a
    turn" beside the transcript. For a long conversation and for one that
    shows the event of a finding, the two are what the returned turns give,
    the tokens grow with the turns, and a long one ranks at the top of its
    window."""
    served = mock_server.Dataset(copy.deepcopy(month), settle_seconds=0)
    seen = {"long": 0, "evidence": 0}
    for occurrence in month["occurrences"][-80:]:
        for trajectory_id in occurrence["trajectory_ids"]:
            bundle = _read_bundle(
                served, trajectory_id, occurrence["investigation_id"]
            )
            if not bundle["steps"] or bundle.get("format") == "atif":
                continue
            plain = mock_server._build_conversation(
                trajectory_id, served.anchor
            )
            is_long = _is_long(trajectory_id)
            if (
                not is_long
                and len(bundle["steps"]) == len(plain["steps"])
                and (
                    _list_texts(bundle["steps"], user=True)
                    == _list_texts(plain["steps"], user=True)
                )
            ):
                continue
            signals = bundle["trajectory"]["sampling_signals"]
            busiest, slowest = _measure(bundle)

            assert signals["busy_turn_calls"] == busiest, trajectory_id
            assert signals["slowest_turn_ms"] == slowest, trajectory_id
            assert "_measured" not in bundle
            for name in ("busy_turn", "cost", "latency"):
                rank = signals[f"{name}_percentile"]
                assert 0 < rank < 1
                assert signals[f"{name}_tail"] == pytest.approx(
                    max(0.0, rank - 0.9) / 0.1, abs=0.01
                )
            assert bundle["trajectory"]["sampling_weight"] == pytest.approx(
                1
                + 4 * signals["has_error"]
                + signals["has_tool_reported_error"]
                + signals["busy_turn_tail"]
                + signals["cost_tail"]
                + signals["latency_tail"]
            )
            if is_long:
                assert busiest >= 10 and slowest > 30_000
                assert signals["total_tokens"] > 10_000
                assert signals["busy_turn_percentile"] == 0.99
                assert signals["cost_percentile"] >= 0.95
                assert signals["latency_percentile"] >= 0.92
                seen["long"] += 1
            else:
                assert signals["total_tokens"] < 10_000
                seen["evidence"] += 1
            # The list of an insight's conversations states the same.
            listed = mock_server._get_insight(
                served,
                {
                    "insight_id": occurrence["insight_id"],
                    "investigation_id": occurrence["investigation_id"],
                },
            )["occurrences"][0]["investigation_trajectories"]
            row = next(r for r in listed if r["trajectory_id"] == trajectory_id)
            assert row["sampling_signals"] == signals
    assert seen["long"] >= 3 and seen["evidence"] > 20


def test_picked_because_agrees_with_a_short_conversation_too(month) -> None:
    """Its turns are byte for byte what they were; the record beside them is
    measured on them: a failed-call signal only where a tool answered with
    an error, and tokens in proportion to two turns."""
    served = mock_server.Dataset(copy.deepcopy(month), settle_seconds=0)
    investigation_id = month["runs"][-2]["investigation_id"]
    seen = set()
    for n in range(1, 60):
        case_id = f"case-{n:04x}"
        plain = mock_server._build_conversation(case_id, served.anchor)
        if not plain["steps"] or _is_long(case_id):
            continue
        bundle = _read_bundle(served, case_id)
        under = _read_bundle(served, case_id, investigation_id)
        assert {k: v for k, v in bundle.items() if k != "findings"} == plain
        signals = under["trajectory"]["sampling_signals"]
        failed = any(
            "error" in answer for _, _, _, answer in _list_calls(plain["steps"])
        )
        assert signals["has_tool_reported_error"] is failed
        assert not signals["has_error"] or failed
        assert (signals["busy_turn_calls"], signals["slowest_turn_ms"]) == (
            _measure(under)
        )
        assert signals["total_tokens"] < 6_000
        assert signals["cost_percentile"] < 0.9 and signals["cost_tail"] == 0
        seen.add(failed)
    assert seen == {True, False}
    sample = _read_bundle(
        served, mock_server.ATIF_TRAJECTORY_ID, investigation_id
    )
    assert "sampling_signals" not in sample["trajectory"]


@pytest.mark.parametrize("which", ["month", "ten_minutes"])
def test_no_conversation_returns_the_same_finding_twice(
    which: str, request: pytest.FixtureRequest
) -> None:
    """The same insight, investigation and texts are one finding."""
    generated = request.getfixturevalue(which)
    served = mock_server.Dataset(copy.deepcopy(generated), settle_seconds=40)
    for occurrence in generated["occurrences"]:
        texts = [
            (
                e["trajectory_id"],
                e["finding"]["expected_behavior"],
                e["finding"]["actual_behavior"],
            )
            for e in occurrence["examples"]
        ]
        assert len(texts) == len(set(texts)), occurrence["occurrence_id"]
        assert occurrence["examples"] or occurrence["finding_count"] == 0
    # An investigation started from the dashboard reads them again.
    monkey_now = dt.datetime.fromisoformat(generated["anchor"])
    started, occurrences = mock_server._build_lookback_run_fields(
        served, monkey_now - dt.timedelta(days=7), monkey_now, "asked"
    )
    served.occurrences.extend(occurrences)
    ids = {
        example["trajectory_id"]
        for occurrence in served.occurrences
        for example in occurrence["examples"]
    }
    for trajectory_id in sorted(ids)[:400]:
        findings = _read_bundle(served, trajectory_id)["findings"]
        keys = [
            (
                f["insight_id"],
                f["investigation_id"],
                f["expected_behavior"],
                f["actual_behavior"],
            )
            for f in findings
        ]
        assert len(keys) == len(set(keys)), trajectory_id
    assert started["counters"]["insights_recurring"] == len(occurrences) > 0


@pytest.mark.parametrize("runs_per_day", [4, 144])
@pytest.mark.parametrize("seed", [1, 2, 3, 4, 5, 7])
def test_no_finding_about_travel_quotes_the_trajectory_file_sample(
    runs_per_day: int, seed: int
) -> None:
    """The sample is a coding agent's run. It is listed by one occurrence
    that keeps a travel conversation with its finding, never in place of
    the only one, and no stored finding has it as its conversation."""
    raw = _build_dataset(days=3, runs_per_day=runs_per_day, seed=seed)
    sample = mock_server.ATIF_TRAJECTORY_ID

    for occurrence in raw["occurrences"]:
        assert sample not in {
            example["trajectory_id"] for example in occurrence["examples"]
        }
        assert sample not in {
            example["finding"]["trajectory_id"]
            for example in occurrence["examples"]
        }
        assert occurrence["trajectory_count"] == len(
            occurrence["trajectory_ids"]
        )
    (carrier,) = [
        o for o in raw["occurrences"] if sample in o["trajectory_ids"]
    ]
    travel = [t for t in carrier["trajectory_ids"] if t != sample]
    assert travel and carrier["examples"]
    assert {e["trajectory_id"] for e in carrier["examples"]} <= set(travel)
    # Where the browser tests look for it: an insight of the first page.
    served = mock_server.Dataset(copy.deepcopy(raw), settle_seconds=0)
    first_page = mock_server._list_insights(served, {"page_size": 30})
    assert carrier["insight_id"] in {
        view["insight_id"] for view in first_page["insights"]
    }


@pytest.mark.parametrize("trajectory_count", [1, 2, 5])
def test_the_trajectory_file_sample_never_stands_in_place_of_an_only_conversation(
    trajectory_count: int,
) -> None:
    """An occurrence with one conversation lists the sample after it, one
    with more lists it first, and no finding quotes it either way. A short
    generated period has no occurrence with one conversation, so the
    occurrence is built here."""
    sample = mock_data.ATIF_TRAJECTORY_ID
    occurrence = mock_data._build_occurrence(
        random.Random(7),
        defect=mock_data.DEFECTS[0],
        insight_id="ins-000000000000",
        investigation_id="inv-000000000000",
        created_at=_ANCHOR,
        agent_name="travel_desk_agent",
        item_count=3,
        trajectory_count=trajectory_count,
        verified_rate=0.0,
        lists_atif=True,
    )
    travel = [t for t in occurrence.trajectory_ids if t != sample]
    assert sample in occurrence.trajectory_ids
    assert len(travel) == max(trajectory_count - 1, 1)
    assert occurrence.trajectory_count == len(occurrence.trajectory_ids)
    assert occurrence.examples
    for example in occurrence.examples:
        assert example.trajectory_id in travel
        assert example.finding.trajectory_id in travel


def test_one_conversation_has_one_sampling_record_on_every_route(month) -> None:
    """Also when two occurrences of one investigation list it, at different
    places: the record follows from the investigation and the id."""
    raw = copy.deepcopy(month)
    by_run: dict[str, list[dict[str, Any]]] = {}
    for occurrence in raw["occurrences"]:
        by_run.setdefault(occurrence["investigation_id"], []).append(occurrence)
    first, second = next(found for found in by_run.values() if len(found) > 1)[
        :2
    ]
    shared = first["trajectory_ids"][-1]
    second["trajectory_ids"].insert(0, shared)
    second["trajectory_count"] += 1
    served = mock_server.Dataset(raw, settle_seconds=0)
    investigation_id = first["investigation_id"]

    records = [
        _read_bundle(served, shared, investigation_id)["trajectory"],
        *(
            next(
                row
                for row in mock_server._get_insight(
                    served,
                    {
                        "insight_id": occurrence["insight_id"],
                        "investigation_id": investigation_id,
                    },
                )["occurrences"][0]["investigation_trajectories"]
                if row["trajectory_id"] == shared
            )
            for occurrence in (first, second)
        ),
    ]

    assert records[0] == records[1] == records[2]
    assert records[0]["sampling_signals"]


def test_the_copied_sampling_and_example_constants_are_the_products() -> None:
    from ambient_quality_agent.tools.ingestion import sampling
    from ambient_quality_agent.tools.insights import clustering

    assert mock_server.TAIL_CUTOFF == sampling.TAIL_CUTOFF
    assert mock_server.MAX_EXAMPLES == clustering.MAX_EXAMPLES
    assert mock_data.MAX_EXAMPLES == clustering.MAX_EXAMPLES


def test_a_look_back_keeps_one_of_two_findings_that_differ_only_in_times(
    dataset, pin_clock
) -> None:
    raw = copy.deepcopy(dataset)
    for occurrence in raw["occurrences"]:
        twins = copy.deepcopy(occurrence["examples"])
        for twin in twins:
            for turn in twin["turns"]:
                for event in turn["events"]:
                    event["event_time"] = "2026-01-01T00:00:00Z"
        occurrence["examples"] += twins
    served = mock_server.Dataset(raw, settle_seconds=40)

    _, built = mock_server._build_lookback_run_fields(
        served, _ANCHOR - dt.timedelta(days=7), _ANCHOR, "asked"
    )

    kept = 0
    for stored in built:
        keys = [
            (
                e["trajectory_id"],
                e["finding"]["expected_behavior"],
                e["finding"]["actual_behavior"],
            )
            for e in stored["examples"]
        ]
        assert len(keys) == len(set(keys))
        kept += len(keys)
    assert kept > 5


def test_a_trace_link_is_the_same_in_every_process() -> None:
    """The built-in `hash` of a string differs per process; a restarted
    server must link a conversation to the same trace."""
    trajectory = mock_server._build_mock_trajectory("run-1", "case-1", 0)

    assert trajectory["source_trace_ids"] == [
        hashlib.sha256(b"trace:case-1:0").hexdigest()[:32]
    ]


def test_a_body_that_is_not_json_is_refused_with_400(dataset) -> None:
    """As the agent's command routes answer it, and not with a 500."""
    served = mock_server.Dataset(copy.deepcopy(dataset), settle_seconds=0)
    app = mock_server.build_app(served, app_name="mock_aqa", latency_ms=0)

    async def post() -> httpx.Response:
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock"
        ) as client:
            return await client.post("/insights/list", content=b"{not json")

    response = asyncio.run(post())

    assert response.status_code == 400
    assert response.json()["detail"].startswith("body is not JSON")


def test_a_time_without_a_zone_does_not_stop_the_server_start(
    pin_clock,
) -> None:
    """A hand-edited file may carry a naive time; it is read as UTC."""
    naive = (_ANCHOR - dt.timedelta(days=2)).replace(tzinfo=None).isoformat()

    assert "2.0 day(s) ago" in mock_server._render_age_warning(naive)
    assert mock_server._render_age_warning("not a time") == ""
    assert mock_server._parse_anchor({"anchor": naive}).tzinfo is dt.UTC


def test_a_config_without_a_source_has_no_starter_selector() -> None:
    assert mock_server._build_starter_selector({}) == ""
