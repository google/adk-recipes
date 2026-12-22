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

"""End-to-end conformance tests validating UI API responses against schemas.

Drives `ui/app.py` in-process against `tools/mock_aqa_server.py` backed by a
generated `tools/mock_aqa_data.py` dataset and validates every GET response
against `ambient_quality_shared.ui_schemas`.
"""

from __future__ import annotations

import asyncio
import datetime as dt
import importlib.util
import pathlib
import sys
import urllib.parse
from typing import Any

import httpx
import pytest
from ambient_quality_shared import ui_schemas
from routers import chat as chat_router

import app as ui_app

_REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
_ANCHOR = dt.datetime(2026, 7, 15, 9, 30, tzinfo=dt.UTC)


def _load_tool_module(name: str) -> Any:
    """Loads a module from `tools/` by basename.

    Args:
        name: Module stem under `tools/`.

    Returns:
        Imported module object.
    """
    if name in sys.modules:
        return sys.modules[name]
    path = _REPO_ROOT / "tools" / f"{name}.py"
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


class _MockBackendClient:
    """In-process backend client forwarding command routes to the mock server."""

    def __init__(self, mock_app: Any) -> None:
        self._mock_app = mock_app

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        transport = httpx.ASGITransport(app=self._mock_app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://mock-backend"
        ) as client:
            response = await client.post(f"/{path}", json=payload or {})
            response.raise_for_status()
            return response.json()


@pytest.fixture(scope="module")
def mock_context() -> dict[str, Any]:
    mock_data = _load_tool_module("mock_aqa_data")
    mock_server = _load_tool_module("mock_aqa_server")
    scenario = mock_data.Scenario(
        days=21, runs_per_day=3, seed=7, anchor=_ANCHOR
    )
    raw = mock_data.build_dataset(scenario, mock_data.load_mock_config())
    dataset = mock_server.Dataset(raw, settle_seconds=0)
    mock_app = mock_server.build_app(dataset, app_name="mock_aqa", latency_ms=0)
    return {
        "dataset": dataset,
        "client": _MockBackendClient(mock_app),
        "atif_id": mock_data.ATIF_TRAJECTORY_ID,
    }


@pytest.fixture
def wired_ui(
    mock_context: dict[str, Any], monkeypatch: pytest.MonkeyPatch
) -> dict[str, Any]:
    monkeypatch.setattr(
        ui_app, "_get_backend_client", lambda: mock_context["client"]
    )
    return mock_context


def _get_json(path: str) -> dict[str, Any]:
    async def run() -> httpx.Response:
        transport = httpx.ASGITransport(app=ui_app.app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://test"
        ) as client:
            return await client.get(path)

    response = asyncio.run(run())
    assert response.status_code == 200, (path, response.text)
    return response.json()


def test_liveness_conforms_to_schema() -> None:
    parsed = ui_schemas.LivenessResponse.model_validate(_get_json("/healthz"))
    assert parsed.status == "ok"


def test_config_conforms_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    parsed = ui_schemas.EffectiveConfigResponse.model_validate(
        _get_json("/api/config")
    )
    assert parsed.error is None
    assert parsed.config is not None
    assert parsed.ambient is not None
    assert parsed.demo is True


def test_health_conforms_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    parsed = ui_schemas.AmbientHealthResponse.model_validate(
        _get_json("/api/health")
    )
    assert parsed.error is None
    assert parsed.verdict in {
        "watching",
        "overdue",
        "never",
        "failing",
        "disabled",
    }
    assert parsed.last_investigation is not None


def test_agents_conforms_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    parsed = ui_schemas.AgentsResponse.model_validate(_get_json("/api/agents"))
    assert parsed.error is None
    assert len(parsed.agents) >= 1
    assert parsed.default_agent_key == parsed.agents[0].agent_key


def test_schedule_conforms_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    parsed = ui_schemas.ScheduleResponse.model_validate(
        _get_json("/api/schedule")
    )
    assert parsed.error is None
    assert parsed.available is True
    assert parsed.investigation_schedule


def test_source_conforms_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    parsed = ui_schemas.SourceSnapshotResponse.model_validate(
        _get_json("/api/source")
    )
    assert parsed.available is True
    assert parsed.revision


def test_the_mock_limits_a_chat_title_as_the_dashboard_and_the_agent() -> None:
    """A title `PUT /api/chats/{context_id}/title` lets through is one the
    mock saves, as the agent does."""
    from ambient_quality_agent import fast_api_app

    mock_server = _load_tool_module("mock_aqa_server")
    limit = chat_router._CONTEXT_TITLE_MAX_LENGTH

    assert mock_server._CONTEXT_TITLE_MAX_LENGTH == limit
    assert fast_api_app._CONTEXT_TITLE_MAX_LENGTH == limit


def test_stats_and_daily_conform_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    stats = ui_schemas.StatsResponse.model_validate(_get_json("/api/stats"))
    assert stats.error is None
    assert stats.stats.investigations > 0

    daily = ui_schemas.DailyTrendsResponse.model_validate(
        _get_json("/api/daily")
    )
    assert daily.error is None
    assert len(daily.days) > 0
    assert daily.days[0].day
    assert sum(d.investigations_done for d in daily.days) > 0
    assert all(
        d.investigations_done + d.investigations_failed <= d.investigations
        for d in daily.days
    )

    # Every generated investigation is automatic, so the ambient class holds
    # them all and the on-demand class is empty.
    ambient = ui_schemas.StatsResponse.model_validate(
        _get_json("/api/stats?trigger=ambient")
    )
    assert ambient.error is None
    assert ambient.stats.investigations == stats.stats.investigations
    on_demand = ui_schemas.DailyTrendsResponse.model_validate(
        _get_json("/api/daily?trigger=non_ambient")
    )
    assert on_demand.error is None
    assert on_demand.days == []
    # The totals of a class that holds nothing name every counter, at zero:
    # read off the raw answer, since the schema would fill a missing one in.
    raw_totals = _get_json("/api/stats?trigger=non_ambient")
    assert raw_totals["stats"]["investigations"] == 0
    assert set(raw_totals["stats"]) >= set(
        ui_schemas.InvestigationCounters.model_fields
    )
    assert set(raw_totals["stats"].values()) == {0}
    assert raw_totals["window"]["covered_start"] is None
    refused = ui_schemas.DailyTrendsResponse.model_validate(
        _get_json("/api/daily?trigger=scheduled")
    )
    assert refused.error is not None


def test_investigations_and_trajectories_conform_to_schema(
    wired_ui: dict[str, Any],
) -> None:
    listed = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations")
    )
    assert listed.error is None
    assert len(listed.investigations) > 0
    assert listed.total is not None
    assert listed.total > len(listed.investigations)
    assert listed.next_page_token

    older = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json(
            f"/api/investigations?pageSize=5&pageToken={listed.next_page_token}"
        )
    )
    assert older.error is None
    assert older.total == listed.total
    assert len(older.investigations) == 5
    assert not {r.investigation_id for r in older.investigations} & {
        r.investigation_id for r in listed.investigations
    }

    # A page opened by its number is the page its token reads.
    by_number = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations?pageSize=5&page=2")
    )
    first_page_token = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations?pageSize=5")
    ).next_page_token
    assert first_page_token is not None
    by_token = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json(
            "/api/investigations?pageSize=5&pageToken=" + first_page_token
        )
    )
    assert by_number.error is None
    assert [r.investigation_id for r in by_number.investigations] == [
        r.investigation_id for r in by_token.investigations
    ]
    assert len(by_number.investigations) == 5
    past = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations?page=100000000000000000000")
    )
    assert past.error is None
    assert (past.investigations, past.total) == ([], listed.total)

    # Several statuses in one call; the generated set has one of each.
    several = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations?status=pending,running,failed,skipped")
    )
    assert several.error is None
    assert {r.status for r in several.investigations} >= {"failed", "skipped"}
    assert {r.status for r in several.investigations} <= {
        "pending",
        "running",
        "failed",
        "skipped",
    }
    assert several.total == len(several.investigations)
    unknown = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations?status=running,stalled")
    )
    assert unknown.error is not None

    failed = ui_schemas.InvestigationsListResponse.model_validate(
        _get_json("/api/investigations?status=failed")
    )
    assert failed.error is None
    assert failed.total == len(failed.investigations) > 0
    assert {r.status for r in failed.investigations} == {"failed"}
    assert failed.next_page_token is None

    first_id = listed.investigations[0].investigation_id
    detail = ui_schemas.InvestigationDetailResponse.model_validate(
        _get_json(f"/api/investigations/{first_id}")
    )
    assert detail.error is None
    assert detail.investigation is not None
    assert detail.investigation.investigation_id == first_id

    regular_bundle = ui_schemas.TrajectoryBundleResponse.model_validate(
        _get_json(f"/api/investigations/{first_id}/trajectories/case-0001")
    )
    assert regular_bundle.error is None
    assert regular_bundle.trajectory_bundle is not None
    assert regular_bundle.trajectory_bundle.trajectory_id == "case-0001"
    # No occurrence lists this conversation: asked for, and nothing stored.
    assert regular_bundle.trajectory_bundle.findings == []

    occurrence = wired_ui["dataset"].occurrences[0]
    evidence_id = urllib.parse.quote(occurrence["trajectory_ids"][0], safe="")
    evidence = ui_schemas.TrajectoryBundleResponse.model_validate(
        _get_json(
            f"/api/investigations/{occurrence['investigation_id']}"
            f"/trajectories/{evidence_id}"
        )
    )
    assert evidence.error is None
    assert evidence.trajectory_bundle is not None
    assert evidence.trajectory_bundle.findings
    assert occurrence["occurrence_id"] in {
        finding.occurrence_id for finding in evidence.trajectory_bundle.findings
    }
    for finding in evidence.trajectory_bundle.findings:
        assert finding.insight_id
        assert finding.insight_label
        assert finding.investigation_id
        assert finding.created_at

    atif_id = urllib.parse.quote(wired_ui["atif_id"], safe="")
    atif_bundle = ui_schemas.TrajectoryBundleResponse.model_validate(
        _get_json(f"/api/investigations/{first_id}/trajectories/{atif_id}")
    )
    assert atif_bundle.error is None
    assert atif_bundle.trajectory_bundle is not None
    assert atif_bundle.trajectory_bundle.format == "atif"
    assert atif_bundle.trajectory_bundle.findings


def test_insights_and_detail_conform_to_schema(
    wired_ui: dict[str, Any],
) -> None:
    del wired_ui
    page = ui_schemas.InsightsPageResponse.model_validate(
        _get_json("/api/insights")
    )
    assert page.error is None
    assert page.total > 0
    assert len(page.insights) > 0

    first_id = page.insights[0].insight_id
    detail = ui_schemas.InsightDetailResponse.model_validate(
        _get_json(f"/api/insights/{first_id}")
    )
    assert detail.error is None
    assert detail.insight is not None
    assert detail.insight.insight_id == first_id
    assert len(detail.occurrences) > 0
    assert detail.insight.first_seen_at
    assert detail.insight.first_investigation_id
    # Declared, so the generated types carry them: an insight nobody
    # dismissed or merged sends both as null.
    raw_insight = _get_json(f"/api/insights/{first_id}")["insight"]
    assert raw_insight["dismissed_at"] is None
    assert raw_insight["merged_into_insight_id"] is None
    assert {"dismissed_at", "merged_into_insight_id"} <= set(
        ui_schemas.InsightView.model_fields
    )
    assert detail.insight.in_investigation is None
    assert page.insights[0].in_investigation is None

    investigation_id = detail.occurrences[0].investigation_id
    in_one = ui_schemas.InsightsPageResponse.model_validate(
        _get_json(f"/api/insights?investigationId={investigation_id}")
    )
    assert in_one.error is None
    assert first_id in {i.insight_id for i in in_one.insights}
    for insight in in_one.insights:
        assert insight.in_investigation is not None
        assert insight.in_investigation.occurrence_count >= 1
        assert (
            insight.in_investigation.trajectory_count
            <= insight.trajectory_count
        )


def test_the_daily_figures_of_insights_conform_to_schema(
    wired_ui: dict[str, Any], monkeypatch: pytest.MonkeyPatch
) -> None:
    del wired_ui
    # The dataset is generated for a fixed day, and the range ends today.
    monkeypatch.setattr(
        _load_tool_module("mock_aqa_server"),
        "_read_utc_clock",
        lambda: _ANCHOR,
    )

    page = ui_schemas.InsightsPageResponse.model_validate(
        _get_json("/api/insights?dailyDays=31&dailyTrigger=ambient")
    )

    assert page.error is None
    assert page.daily_totals is not None
    assert page.daily_totals.end_day == _ANCHOR.date().isoformat()
    assert page.daily_totals.trigger == "ambient"
    assert len(page.daily_totals.days) > 7
    result_days = {day.day for day in page.daily_totals.days}
    assert all(insight.daily is not None for insight in page.insights)
    seen = [insight for insight in page.insights if insight.daily]
    assert seen
    for insight in seen:
        assert {point.day for point in insight.daily} <= result_days
        assert insight.first_seen_at[:10] <= insight.daily[0].day
    # The same days as the daily counters of the same class that judged a
    # conversation, so the two calls describe one calendar.
    daily = ui_schemas.DailyTrendsResponse.model_validate(
        _get_json("/api/daily?trigger=ambient")
    )
    assert result_days == {
        bucket.day
        for bucket in daily.days
        if bucket.trajectories_eval_passed + bucket.trajectories_eval_failed > 0
    }

    first = seen[0]
    detail = ui_schemas.InsightDetailResponse.model_validate(
        _get_json(
            f"/api/insights/{first.insight_id}?dailyDays=31&dailyTrigger=ambient"
        )
    )
    assert detail.error is None
    assert detail.daily_totals == page.daily_totals
    assert detail.insight is not None
    assert detail.insight.daily == first.daily

    without = ui_schemas.InsightsPageResponse.model_validate(
        _get_json("/api/insights")
    )
    assert without.daily_totals is None
    assert {insight.daily for insight in without.insights} == {None}
    refused = ui_schemas.InsightsPageResponse.model_validate(
        _get_json("/api/insights?dailyDays=31&dailyTrigger=scheduled")
    )
    assert refused.error is not None


def _build_health_runs(runs_per_day: int = 4) -> list[dict[str, Any]]:
    """Generates a week of investigations on an even grid ending at `_ANCHOR`.

    Args:
        runs_per_day: Investigations a day; four gives a six-hour grid.

    Returns:
        The investigations, oldest first; the newest is still running.
    """
    mock_data = _load_tool_module("mock_aqa_data")
    scenario = mock_data.Scenario(
        days=7, runs_per_day=runs_per_day, seed=7, anchor=_ANCHOR
    )
    return mock_data.build_dataset(scenario, mock_data.load_mock_config())[
        "runs"
    ]


def _list_done(runs: list[dict[str, Any]]) -> list[dict[str, Any]]:
    return [run for run in runs if run["status"] == "done"]


def _end_newest_as(status: str) -> Any:
    """Builds a change that ends the newest investigation with a status.

    Args:
        status: The status it ends with.

    Returns:
        A function that changes a list of investigations in place.
    """

    def change(runs: list[dict[str, Any]]) -> None:
        runs[-1].update({"status": status, "finished_at": _ANCHOR.isoformat()})

    return change


def _keep_two_finished(runs: list[dict[str, Any]]) -> None:
    runs[:] = _list_done(runs)[-2:]


def _keep_only_a_fresh_pending(runs: list[dict[str, Any]]) -> None:
    runs[:] = [
        {**runs[-1], "status": "pending", "created_at": _ANCHOR.isoformat()}
    ]


def _add_a_finished_on_demand(runs: list[dict[str, Any]]) -> None:
    runs.append(
        {
            **_list_done(runs)[-1],
            "investigation_id": "asked",
            "trigger_type": "manual",
            "created_at": (_ANCHOR + dt.timedelta(hours=5)).isoformat(),
            "finished_at": (_ANCHOR + dt.timedelta(hours=6)).isoformat(),
        }
    )


def _add_a_scheduled_one_not_yet_due(runs: list[dict[str, Any]]) -> None:
    runs.append(
        {
            **runs[-1],
            "investigation_id": "waiting",
            "status": "scheduled",
            "created_at": _ANCHOR.isoformat(),
            "due_at": (_ANCHOR + dt.timedelta(minutes=30)).isoformat(),
            "finished_at": None,
        }
    )


def _report_progress_a_minute_ago(runs: list[dict[str, Any]]) -> None:
    runs[-1]["progress"] = {
        "stage": "Session review",
        "updated_at": (_ANCHOR - dt.timedelta(minutes=1)).isoformat(),
    }


def _empty(runs: list[dict[str, Any]]) -> None:
    runs.clear()


def _leave(runs: list[dict[str, Any]]) -> None:
    """Leaves the generated week as it is.

    Args:
        runs: Investigations list, left unchanged.
    """


def _add_scheduled(count: int, *, due_in_minutes: int = 30) -> Any:
    """Builds a change that adds investigations waiting for their trigger.

    Args:
        count: How many to add.
        due_in_minutes: When they are due, counted from `_ANCHOR`.

    Returns:
        A function that changes a list of investigations in place.
    """

    def change(runs: list[dict[str, Any]]) -> None:
        template = runs[-1]
        runs.extend(
            {
                **template,
                "investigation_id": f"waiting-{n}",
                "status": "scheduled",
                "created_at": (
                    _ANCHOR - dt.timedelta(hours=2, minutes=n)
                ).isoformat(),
                "due_at": (
                    _ANCHOR + dt.timedelta(minutes=due_in_minutes)
                ).isoformat(),
                "finished_at": None,
                "progress": None,
            }
            for n in range(count)
        )

    return change


def _run_and_schedule(runs: list[dict[str, Any]]) -> None:
    _report_progress_a_minute_ago(runs)
    _add_scheduled(2)(runs)


def _keep_only_scheduled(runs: list[dict[str, Any]]) -> None:
    del runs[:-1]
    template = runs.pop()
    runs.append(template)
    _add_scheduled(2)(runs)
    del runs[0]


def _spell_running_in_upper_case(runs: list[dict[str, Any]]) -> None:
    _report_progress_a_minute_ago(runs)
    runs[-1]["status"] = "RUNNING"


# Each case: its verdict, a change to the generated week, how long after
# `_ANCHOR` the health is read, and whether the automatic triggers are on.
# The generated week's newest investigation started at 06:00 and is still
# running; `_ANCHOR` is 09:30, so by then it is stale and counts for nothing.
_HEALTH_CASES = [
    ("failing", _end_newest_as("failed"), dt.timedelta(), True),
    ("failing", _end_newest_as("failed"), dt.timedelta(days=3), False),
    ("disabled", _leave, dt.timedelta(), False),
    ("never", _empty, dt.timedelta(), True),
    ("never", _keep_only_a_fresh_pending, dt.timedelta(minutes=5), True),
    ("overdue", _leave, dt.timedelta(days=2), True),
    # A person's investigation that just finished does not make the
    # scheduled ones on time.
    ("overdue", _add_a_finished_on_demand, dt.timedelta(hours=7), True),
    ("watching", _leave, dt.timedelta(), True),
    # Running, so the loop is turning, however late the last finish is.
    ("watching", _report_progress_a_minute_ago, dt.timedelta(), True),
    ("watching", _add_a_scheduled_one_not_yet_due, dt.timedelta(), True),
    ("watching", _keep_two_finished, dt.timedelta(days=2), True),
    ("watching", _end_newest_as("cancelled"), dt.timedelta(hours=1), True),
    ("watching", _run_and_schedule, dt.timedelta(), True),
    ("never", _keep_only_scheduled, dt.timedelta(), True),
    # Past its grace a scheduled one is not ongoing: the verdict is decided
    # by the finished ones, here still on time and then late.
    ("watching", _add_scheduled(1, due_in_minutes=-61), dt.timedelta(), True),
    (
        "overdue",
        _add_scheduled(1, due_in_minutes=-61),
        dt.timedelta(days=2),
        True,
    ),
    ("watching", _add_scheduled(1, due_in_minutes=-59), dt.timedelta(), True),
    # A skipped one is finished, and is the last investigation.
    ("watching", _end_newest_as("skipped"), dt.timedelta(hours=1), True),
    ("watching", _spell_running_in_upper_case, dt.timedelta(), True),
]


@pytest.mark.parametrize(
    ("verdict", "change", "after", "triggers_enabled"),
    _HEALTH_CASES,
    ids=[
        "failing",
        "failing though late and paused",
        "disabled",
        "never: nothing at all",
        "never: one running, none finished",
        "overdue: scheduled investigations stopped",
        "overdue though an on-demand one just finished",
        "watching: on time",
        "watching: one running",
        "watching: one scheduled to run",
        "watching: too few to judge lateness",
        "watching: a cancelled one counts for nothing",
        "watching: one running and two scheduled",
        "never: two scheduled, none finished",
        "watching: a scheduled one past its grace is not ongoing",
        "overdue: a scheduled one past its grace hides nothing",
        "watching: a scheduled one inside its grace is ongoing",
        "watching: the newest one was skipped",
        "watching: a status in upper case",
    ],
)
def test_the_demo_health_verdict_is_the_products(
    verdict: str, change: Any, after: dt.timedelta, triggers_enabled: bool
) -> None:
    """The demo backend repeats the product's health rule by hand. For the
    same investigations, read at the same moment, the two give the same
    verdict, the same reason and the same figures beside it."""
    from ambient_quality_agent.tools.investigations import health

    mock_server = _load_tool_module("mock_aqa_server")
    runs = _build_health_runs()
    now = _ANCHOR + after
    change(runs)
    data = mock_server.Dataset(
        {
            "version": mock_server.DATASET_VERSION,
            "runs": runs,
            "insights": [],
            "anchor": _ANCHOR.isoformat(),
        },
        settle_seconds=0,
    )
    data.scheduled_trigger_enabled = triggers_enabled

    demo = mock_server._get_ambient_health(data, now=now)
    product = health.assess(
        data.list_recent_investigations(),
        [],
        now=now,
        schedule=data.investigation_schedule if triggers_enabled else None,
        triggers_enabled=triggers_enabled,
    ).to_payload()

    assert product["verdict"] == verdict
    assert demo == product
    # The dashboard prints the reason word for word: the same sentence from
    # both, in the dashboard's words.
    assert demo["reason"] == product["reason"]
    assert "sweep" not in demo["reason"].lower()
    assert "(s)" not in demo["reason"]
    ui_schemas.AmbientHealthResponse.model_validate(demo)


def _add_running(count: int) -> Any:
    """Builds a change that adds investigations started at `_ANCHOR`.

    Args:
        count: How many to add.

    Returns:
        A function that changes a list of investigations in place.
    """

    def change(runs: list[dict[str, Any]]) -> None:
        template = runs[-1]
        runs.extend(
            {
                **template,
                "investigation_id": f"going-{n}",
                "status": "running",
                "created_at": _ANCHOR.isoformat(),
            }
            for n in range(count)
        )

    return change


def _keep_only_running(count: int) -> Any:
    """Builds a change that leaves only investigations started at `_ANCHOR`.

    Args:
        count: How many to leave.

    Returns:
        A function that changes a list of investigations in place.
    """

    def change(runs: list[dict[str, Any]]) -> None:
        template = runs[-1]
        runs[:] = [
            {
                **template,
                "investigation_id": f"going-{n}",
                "status": "running",
                "created_at": _ANCHOR.isoformat(),
            }
            for n in range(count)
        ]

    return change


@pytest.mark.parametrize(
    ("change", "reason"),
    [
        (_add_running(1), "1 investigation running now."),
        (_add_running(2), "2 investigations running now."),
        (
            _keep_only_running(1),
            "1 investigation is running, but none has finished yet.",
        ),
        (
            _keep_only_running(2),
            "2 investigations are running, but none has finished yet.",
        ),
        (_end_newest_as("failed"), "The most recent investigation failed."),
        (
            _leave,
            "Scheduled investigations are arriving about every 6h.",
        ),
        (
            _empty,
            "No investigation has ever finished. The scheduler may never "
            "have fired.",
        ),
    ],
)
def test_the_demo_reason_is_the_products_sentence(
    change: Any, reason: str
) -> None:
    """One or several, the demo backend words the count as the product does."""
    from ambient_quality_agent.tools.investigations import health

    mock_server = _load_tool_module("mock_aqa_server")
    runs = _build_health_runs()
    change(runs)
    data = mock_server.Dataset(
        {
            "version": mock_server.DATASET_VERSION,
            "runs": runs,
            "insights": [],
            "anchor": _ANCHOR.isoformat(),
        },
        settle_seconds=0,
    )

    demo = mock_server._get_ambient_health(data, now=_ANCHOR)
    product = health.assess(
        data.list_recent_investigations(),
        [],
        now=_ANCHOR,
        schedule=data.investigation_schedule,
        triggers_enabled=True,
    )

    assert demo["reason"] == product.reason == reason


@pytest.mark.parametrize(
    ("after", "verdict", "reason"),
    [
        (
            dt.timedelta(minutes=10),
            "watching",
            "Scheduled investigations are arriving about every 15 min.",
        ),
        (
            dt.timedelta(minutes=40),
            "overdue",
            "The last scheduled investigation finished 40 min ago, and they "
            "usually arrive every 15 min.",
        ),
        (
            dt.timedelta(hours=3),
            "overdue",
            "The last scheduled investigation finished 3h ago, and they "
            "usually arrive every 15 min.",
        ),
    ],
)
def test_a_schedule_under_one_hour_is_worded_in_minutes(
    after: dt.timedelta, verdict: str, reason: str
) -> None:
    """Ninety-six investigations a day arrive every 15 minutes, not "every
    0h", from the demo and from the product alike."""
    from ambient_quality_agent.tools.investigations import health

    mock_server = _load_tool_module("mock_aqa_server")
    runs = _build_health_runs(runs_per_day=96)
    _end_newest_as("done")(runs)
    data = mock_server.Dataset(
        {
            "version": mock_server.DATASET_VERSION,
            "runs": runs,
            "insights": [],
            "anchor": _ANCHOR.isoformat(),
        },
        settle_seconds=0,
    )
    now = _ANCHOR + after

    demo = mock_server._get_ambient_health(data, now=now)
    product = health.assess(
        data.list_recent_investigations(),
        [],
        now=now,
        schedule=data.investigation_schedule,
        triggers_enabled=True,
    ).to_payload()

    assert demo == product
    assert (demo["verdict"], demo["reason"]) == (verdict, reason)
    assert demo["max_age_hours"] == 0.5


_FUZZ_STATUSES = (
    "scheduled",
    "pending",
    "running",
    "done",
    "done",
    "done",
    "failed",
    "skipped",
    "cancelled",
    "RUNNING",
    "Pending",
    "SCHEDULED",
    "FAILED",
    "Done",
    "",
)
_FUZZ_TRIGGERS = (
    "scheduled",
    "scheduled",
    "task_fire",
    "update",
    "manual",
    "custom",
    "Manual",
    "",
    None,
)
_FUZZ_MINUTES = (
    -10,
    0,
    1,
    5,
    29,
    30,
    31,
    59,
    60,
    61,
    90,
    180,
    360,
    719,
    720,
    721,
    1440,
    4320,
    20160,
)


def _draw_instant(
    rng: Any, now: dt.datetime, *, text_only: bool = False
) -> Any:
    """Draws a time field as a stored record can hold it.

    Args:
        rng: Seeded random number generator.
        now: The moment the health is read.
        text_only: Whether to draw only a string or None.

    Returns:
        A time around the limits of the rule, written with an offset, with a
        ``Z``, or without a zone; or nothing; or a value that is no time.
    """
    kind = rng.random()
    if kind < 0.12:
        return None
    if kind < 0.16:
        return "not a time"
    if kind < 0.19 and not text_only:
        return rng.choice([5, 12.5, True, ["2026"], {"at": "2026"}])
    moment = now - dt.timedelta(
        minutes=rng.choice(_FUZZ_MINUTES), seconds=rng.choice((0, 0, 1, -1, 30))
    )
    text = moment.isoformat()
    style = rng.random()
    if style < 0.3:
        return text.replace("+00:00", "Z")
    if style < 0.4:
        return text.replace("+00:00", "")
    if style < 0.5:
        return moment.astimezone(
            dt.timezone(dt.timedelta(hours=5, minutes=30))
        ).isoformat()
    return text


def _draw_health_dataset(rng: Any, now: dt.datetime) -> dict[str, Any]:
    """Draws investigations and insights a health check could be asked about.

    Args:
        rng: Seeded random number generator.
        now: The moment the health is read.

    Returns:
        A dataset payload: up to a dozen investigations (now and then more
        than a page), in one draw of three after a history of scheduled ones
        at a regular interval that ended a while ago; and insights of every
        status with some dismissed and some merged, each open one with a
        distinct number of conversations.
    """
    runs: list[dict[str, Any]] = []
    if rng.random() < 0.35:
        interval = rng.choice((15, 360, 1440))
        late_by = interval * rng.choice((0.5, 1.9, 2.0, 2.1, 5.0))
        runs = [
            {
                "investigation_id": f"regular{n}",
                "status": "done",
                "trigger_type": "scheduled",
                "created_at": None,
                "finished_at": (
                    now - dt.timedelta(minutes=late_by + interval * n)
                ).isoformat(),
                "counters": {},
            }
            for n in range(rng.randint(2, 8))
        ]
        count = rng.choice((0, 0, 1, 2))
    else:
        count = rng.choice((0, 1, 1, 2, 3, 4, 5, 6, 8, 12, 60))
    for n in range(count):
        evaluated = rng.choice((0, 0, 7, 100))
        passed = rng.randint(0, evaluated)
        errored = rng.randint(0, evaluated - passed)
        progress = rng.choice(
            (
                None,
                None,
                "evaluating",
                {"stage": "Session review"},
                {"updated_at": _draw_instant(rng, now)},
            )
        )
        runs.append(
            {
                "investigation_id": f"r{n}",
                "status": rng.choice(_FUZZ_STATUSES),
                "trigger_type": rng.choice(_FUZZ_TRIGGERS),
                "created_at": _draw_instant(rng, now, text_only=True),
                "finished_at": _draw_instant(rng, now),
                "due_at": _draw_instant(rng, now),
                "window_start": _draw_instant(rng, now, text_only=True),
                "window_end": _draw_instant(rng, now, text_only=True),
                "progress": progress,
                "counters": {
                    "trajectories_scanned": evaluated * 3,
                    "trajectories_evaluated": evaluated,
                    "trajectories_eval_passed": passed,
                    "trajectories_eval_failed": evaluated - passed - errored,
                    "trajectories_eval_errored": errored,
                    "estimated_trajectories_eval_passed": rng.choice(
                        (0, passed * 3)
                    ),
                    "estimated_trajectories_eval_failed": 0,
                    "trajectories_evaluated_with_risk_signals": passed // 2,
                },
            }
        )
    insights = []
    occurrences = []
    # Now and then more than the first page of the insight list holds, which
    # is what the health check reads.
    sizes = rng.sample(range(1, 400), 45)
    for n in range(rng.choice((0, 0, 1, 3, 6, 12, 31, 45))):
        insight_id = f"ins-{n}"
        merged = rng.random() < 0.15 and n > 0
        insights.append(
            {
                "insight_id": insight_id,
                "label": f"issue {n}",
                "status": rng.choice(("NEW", "RECURRING", "RESOLVED")),
                "created_at": "2026-07-01T00:00:00Z",
                "updated_at": f"2026-07-{n % 28 + 1:02d}T00:00:00Z",
                "dismissed_at": (
                    "2026-07-10T00:00:00Z" if rng.random() < 0.2 else None
                ),
                "merged_into_insight_id": "ins-0" if merged else None,
            }
        )
        if not merged:
            occurrences.append(
                {
                    "occurrence_id": f"occ-{n}",
                    "insight_id": insight_id,
                    "investigation_id": "r0",
                    "created_at": f"2026-07-{n % 28 + 1:02d}T00:00:00Z",
                    "trajectory_count": sizes[n],
                    "trajectory_ids": [],
                    "finding_count": sizes[n],
                    "estimated_trajectory_count": None,
                    "examples": [],
                }
            )
    return {"runs": runs, "insights": insights, "occurrences": occurrences}


def test_the_demo_health_answer_is_the_products_for_generated_inputs() -> None:
    """The cases above name the branches. This holds the two rules level on
    inputs nobody thought of: statuses in any spelling, every trigger, times
    at each limit of the rule (30 minutes stale, 60 minutes of grace), written
    with and without a zone, missing or not a time at all, and insights that
    were dismissed or merged."""
    import random

    from ambient_quality_agent.tools.investigations import health

    mock_server = _load_tool_module("mock_aqa_server")
    rng = random.Random(20260715)
    verdicts: dict[str, int] = {}
    with_findings = 0
    beyond_a_page = 0

    for case in range(3000):
        now = _ANCHOR + dt.timedelta(minutes=rng.choice((0, 7, 600)))
        payload = _draw_health_dataset(rng, now)
        enabled = rng.random() < 0.8
        data = mock_server.Dataset(
            {
                "version": mock_server.DATASET_VERSION,
                "anchor": _ANCHOR.isoformat(),
                **payload,
            },
            settle_seconds=0,
        )
        data.scheduled_trigger_enabled = enabled
        # What the agent's health check is handed: the insights its list
        # shows, each with the conversations its occurrences count.
        counted = {
            o["insight_id"]: o["trajectory_count"]
            for o in payload["occurrences"]
        }
        visible = [
            {
                **insight,
                "trajectory_count": counted.get(insight["insight_id"], 0),
            }
            for insight in payload["insights"]
            if not insight["dismissed_at"]
            and not insight["merged_into_insight_id"]
        ]
        # The first page of the list, newest first, as the agent's tool reads.
        visible.sort(key=lambda i: i["insight_id"])
        visible.sort(key=lambda i: i["updated_at"], reverse=True)
        beyond_a_page += len(visible) > 30
        visible = visible[:30]

        demo = mock_server._get_ambient_health(data, now=now)
        product = health.assess(
            data.list_recent_investigations(),
            visible,
            now=now,
            schedule=data.investigation_schedule if enabled else None,
            triggers_enabled=enabled,
        ).to_payload()

        assert demo == product, f"case {case}"
        verdicts[demo["verdict"]] = verdicts.get(demo["verdict"], 0) + 1
        with_findings += demo["worst_finding"] is not None

    # Every verdict was reached many times, and insights were summarized.
    assert set(verdicts) == {
        "failing",
        "disabled",
        "never",
        "overdue",
        "watching",
    }
    assert min(verdicts.values()) > 100, verdicts
    assert with_findings > 500
    assert beyond_a_page > 100


def test_the_demo_health_leaves_dismissed_and_merged_insights_out(
    wired_ui: dict[str, Any],
) -> None:
    """The agent's health check reads the insights its list shows. An insight
    a reader dismissed is not an open finding, and cannot be the worst one."""
    from ambient_quality_agent.tools.investigations import health

    mock_server = _load_tool_module("mock_aqa_server")
    data = mock_server.Dataset(
        {
            "version": mock_server.DATASET_VERSION,
            "anchor": _ANCHOR.isoformat(),
            "runs": wired_ui["dataset"].runs,
            "insights": [dict(i) for i in wired_ui["dataset"].insights],
            "occurrences": wired_ui["dataset"].occurrences,
        },
        settle_seconds=0,
    )
    before = mock_server._get_ambient_health(data, now=_ANCHOR)
    worst = before["worst_finding"]["insight_id"]
    second = next(
        i["insight_id"]
        for i in data.insights
        if i["insight_id"] != worst and i["status"] != "RESOLVED"
    )

    mock_server._dismiss_insight(data, {"insight_id": worst})
    mock_server._merge_insight(
        data,
        {
            "insight_id": second,
            "target_insight_id": data.list_visible_insights()[-1]["insight_id"],
        },
    )
    after = mock_server._get_ambient_health(data, now=_ANCHOR)
    product = health.assess(
        data.list_recent_investigations(),
        mock_server._list_insights(data, {})["insights"],
        now=_ANCHOR,
        schedule=data.investigation_schedule,
        triggers_enabled=True,
    ).to_payload()

    assert after["open_findings"] == before["open_findings"] - 2
    assert after["worst_finding"]["insight_id"] not in (worst, second)
    assert after == product


def test_goal_and_memories_conform_to_schema(wired_ui: dict[str, Any]) -> None:
    del wired_ui
    goal = ui_schemas.GoalResponse.model_validate(_get_json("/api/goal"))
    assert goal.available is True

    versions = ui_schemas.GoalVersionsResponse.model_validate(
        _get_json("/api/goal/versions")
    )
    assert versions.available is True

    memories = ui_schemas.MemoriesResponse.model_validate(
        _get_json("/api/memories")
    )
    assert memories.available is True


def test_chats_alias_conforms_to_schema(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import task_reader

    async def fake_list_contexts(_bucket: str) -> list[dict[str, Any]]:
        return [
            {
                "context_id": "ctx-1",
                "task_ids": ["t-1"],
                "updated_at": "2026-09-01T12:00:00Z",
                "title": "Sample chat",
                "first_message": "Why did it fail?",
                "agent_key": "support",
                "insight_id": "ins-1",
            }
        ]

    async def fake_list_tasks(
        _bucket: str, context_id: str
    ) -> list[dict[str, Any]]:
        return [{"id": "t-1", "contextId": context_id}]

    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "jobs")
    monkeypatch.setattr(task_reader, "list_contexts", fake_list_contexts)
    monkeypatch.setattr(task_reader, "list_context_tasks", fake_list_tasks)

    chats = ui_schemas.ChatContextsResponse.model_validate(
        _get_json("/api/chats")
    )
    assert chats.error is None
    assert len(chats.contexts) == 1
    assert chats.contexts[0].context_id == "ctx-1"

    tasks = ui_schemas.ChatContextTasksResponse.model_validate(
        _get_json("/api/chats/ctx-1/tasks")
    )
    assert tasks.error is None
    assert len(tasks.tasks) == 1
    assert tasks.tasks[0]["id"] == "t-1"


@pytest.mark.parametrize(
    "hours", [0.0, 20 / 3600, 0.25, 59.4 / 60, 59.6 / 60, 1.0, 89 / 60, 6.0]
)
def test_the_demo_words_a_duration_as_the_product_does(hours: float) -> None:
    from ambient_quality_agent.tools.investigations import health

    mock_server = _load_tool_module("mock_aqa_server")

    assert mock_server._render_duration(hours) == health._render_duration(hours)


def test_a_long_conversation_conforms_to_schema(
    wired_ui: dict[str, Any],
) -> None:
    """Through the dashboard's own route: thirty turns or more, the sub-agents
    it was handed to, and its findings."""
    import hashlib

    mock_server = _load_tool_module("mock_aqa_server")

    def is_shown_long(trajectory_id: str) -> bool:
        ordinal = int(
            hashlib.sha1(
                trajectory_id.encode(), usedforsecurity=False
            ).hexdigest()[:8],
            16,
        )
        return (
            ordinal % mock_server.LONG_CONVERSATION_EVERY
            == mock_server.LONG_CONVERSATION_RESIDUE
            and ordinal % 7 != 0
            and ordinal % 11 != 0
        )

    occurrence, trajectory_id = next(
        (occurrence, trajectory_id)
        for occurrence in wired_ui["dataset"].occurrences
        for trajectory_id in occurrence["trajectory_ids"]
        if is_shown_long(trajectory_id)
    )

    answer = ui_schemas.TrajectoryBundleResponse.model_validate(
        _get_json(
            f"/api/investigations/{occurrence['investigation_id']}"
            f"/trajectories/{urllib.parse.quote(trajectory_id, safe='')}"
        )
    )

    bundle = answer.trajectory_bundle
    assert answer.error is None and bundle is not None
    assert bundle.step_count == bundle.steps_returned >= 30
    assert len(bundle.steps) == bundle.step_count
    assert set(bundle.agents) == {
        "travel_desk_agent",
        "expense_agent",
        "policy_agent",
    }
    assert bundle.findings


def test_the_schema_declares_the_fields_the_dashboard_reads(
    wired_ui: dict[str, Any],
) -> None:
    """Fields every backend sends and the dashboard reads are declared, so
    the generated types cannot drift from them: the metric names of a
    finished investigation's summary, and the thought mark of a part."""
    listed = _get_json("/api/investigations?status=done&pageSize=1")
    investigation_id = listed["investigations"][0]["investigation_id"]

    raw = _get_json(f"/api/investigations/{investigation_id}")["investigation"]
    parsed = ui_schemas.InvestigationRecord.model_validate(raw)

    config = wired_ui["dataset"].config
    assert raw["summary"]["multi_turn_metrics"] == config["multi_turn_metrics"]
    assert (
        raw["summary"]["single_turn_metrics"] == config["single_turn_metrics"]
    )
    assert parsed.summary.multi_turn_metrics == config["multi_turn_metrics"]
    assert parsed.summary.single_turn_metrics == config["single_turn_metrics"]
    assert "thought" in ui_schemas.ConversationPart.model_fields
    assert ui_schemas.ConversationPart.model_validate(
        {"text": "considering", "thought": True}
    ).thought
    assert (
        ui_schemas.ConversationPart.model_validate({"text": "hi"}).thought
        is None
    )
