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

"""Hermetic tests for the AQA UI dashboard endpoints.

Drives the FastAPI app in-process with ``httpx.ASGITransport`` (no network) and
a stub client injected via ``app._get_backend_client``. The stub answers ``post_command()``
with the payload the matching agent command route returns, so these tests pin
the exact seam the dashboard relies on -- for all three of its panels
(configuration, investigations, insights).
"""

from __future__ import annotations

import asyncio
import json
from typing import Any

import httpx
import pytest
from ambient_quality_shared import ui_schemas
from routers.insights import VERIFICATION_STEP
from routers.runtime import NOT_DEPLOYED

# The UI is not a package -- it is flattened to the image root -- so `app` is
# a top-level module. `pythonpath` in pyproject.toml puts both roots in place.
import app as ui_app

# --------------------------------------------------------------------------- #
# Stub client                                                                  #
# --------------------------------------------------------------------------- #


class FakeClient:
    """Stub agent client whose ``post_command()`` answers with canned route payloads.

    The dashboard POSTs one command route per action (see
    `ambient_quality_agent.core.command_routes`) through the shared client's
    ``post_command(path, payload)``. This stub dispatches on that path and returns
    what the route's tool returns.
    """

    def __init__(
        self,
        runs: list[dict[str, Any]] | None = None,
        schedule_run: dict[str, Any] | None = None,
        config: dict[str, Any] | None = None,
        insights: dict[str, Any] | None = None,
        insight_detail: dict[str, Any] | None = None,
        insight_actions: dict[str, Any] | None = None,
        stats: dict[str, Any] | None = None,
        daily: dict[str, Any] | None = None,
        documents: dict[str, Any] | None = None,
        health: dict[str, Any] | None = None,
        unpublished: dict[str, Any] | None = None,
        trajectory_bundle: dict[str, Any] | None = None,
    ) -> None:
        self.runs = runs or []
        self.schedule_run = schedule_run
        self.config = config
        self.stats = stats
        self.daily = daily
        self.health = health
        self.trajectory_bundle = trajectory_bundle
        self.unpublished: dict[str, Any] = unpublished or {}
        """Canned payloads for `source`, keyed by route path. It answers
        `available: false` in every deployment today."""
        self.insights = insights
        self.insight_detail = insight_detail
        self.insight_actions: dict[str, Any] = insight_actions or {}
        """Canned payloads for `insights/dismiss` and `insights/merge`, keyed by
        route path; the success answer when a test names neither."""
        self.documents: dict[str, Any] = documents or {}
        """Canned payloads for the `documents/*` routes, keyed by route path."""
        self.calls: list[tuple[str, dict[str, Any] | None]] = []
        self.runs_result: dict[str, Any] | None = None
        """Whole `list_investigations` payload, when a test needs one carrying an
        ``error`` alongside its (empty) ``runs``; otherwise built from `runs`."""
        self.trajectories_result: dict[str, Any] = {}
        """Payload of `investigation_trajectories/list`."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        self.calls.append((path, payload))

        if path == "investigations/daily":
            return self.daily or {"days": []}
        if path == "investigations/list":
            if self.runs_result is not None:
                return self.runs_result
            return {"investigations": self.runs}
        if path == "investigations/schedule":
            return self.schedule_run if self.schedule_run is not None else {}
        if path == "investigations/get":
            investigation_id = (payload or {}).get("investigation_id")
            run = next(
                (
                    r
                    for r in self.runs
                    if r.get("investigation_id") == investigation_id
                ),
                None,
            )
            return run or {
                "error": f"No investigation found with id {investigation_id!r}."
            }
        if path == "investigations/cancel":
            investigation_id = (payload or {}).get("investigation_id")
            run = next(
                (
                    r
                    for r in self.runs
                    if r.get("investigation_id") == investigation_id
                ),
                None,
            )
            if run is None:
                return {
                    "error": f"No investigation found with id {investigation_id!r}."
                }
            if run.get("status") in ("done", "failed", "skipped", "cancelled"):
                return {
                    "error": f"investigation {investigation_id!r} has already finished"
                }
            return {**run, "status": "cancelled"}
        if path == "insights/list":
            return self.insights if self.insights is not None else {}
        if path == "insights/get":
            return (
                self.insight_detail if self.insight_detail is not None else {}
            )
        if path == "insights/dismiss":
            return self.insight_actions.get(path, {"dismissed": True})
        if path == "insights/merge":
            return self.insight_actions.get(path, {"merged": True})
        if path == "insights/unseen":
            return self.insight_actions.get(path, {"unseen_insights": {}})
        if path == "investigations/stats":
            return self.stats if self.stats is not None else {}
        if path == "config":
            return {"config": self.config} if self.config is not None else {}
        if path.startswith("documents/"):
            return self.documents.get(path, {})
        if path == "health":
            return self.health if self.health is not None else {}
        if path == "source":
            return self.unpublished.get(path, {})
        if path == "trajectories/bundle":
            return (
                self.trajectory_bundle
                if self.trajectory_bundle is not None
                else {}
            )
        if path == "investigation_trajectories/list":
            return self.trajectories_result
        raise AssertionError(f"unexpected command path {path!r}")

    def args_for(self, path: str) -> dict[str, Any]:
        """Returns the arguments the dashboard sent to `path` or an empty dictionary.

        Args:
            path: Target command path to look up.

        Returns:
            Dictionary payload sent to the command path.
        """
        return (
            next(payload for called, payload in self.calls if called == path)
            or {}
        )


class BoomClient:
    """Stub whose ``post_command()`` raises, to exercise the error path."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        raise RuntimeError("backend exploded")


# --------------------------------------------------------------------------- #
# Request helpers                                                              #
# --------------------------------------------------------------------------- #


async def _request(method: str, path: str, **kwargs: Any) -> httpx.Response:
    transport = httpx.ASGITransport(app=ui_app.app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://test"
    ) as client:
        return await client.request(method, path, **kwargs)


def _get(path: str, **kwargs: Any) -> httpx.Response:
    return asyncio.run(_request("GET", path, **kwargs))


def _post(path: str, **kwargs: Any) -> httpx.Response:
    return asyncio.run(_request("POST", path, **kwargs))


def _put(path: str, **kwargs: Any) -> httpx.Response:
    return asyncio.run(_request("PUT", path, **kwargs))


def _delete(path: str, **kwargs: Any) -> httpx.Response:
    return asyncio.run(_request("DELETE", path, **kwargs))


def _inject(monkeypatch: Any, client: Any) -> None:
    """Point the app's per-conversation client factory at ``client``.

    ``monkeypatch`` restores the real ``_get_backend_client`` after the test.
    """
    monkeypatch.setattr(ui_app, "_get_backend_client", lambda: client)


# --------------------------------------------------------------------------- #
# GET /api/investigations                                                      #
# --------------------------------------------------------------------------- #

_RUNS: list[dict[str, Any]] = [
    {
        "investigation_id": "aaa11111",
        "status": "done",
        "observed_agent_key": "poem_agent",
        "created_at": "2026-07-03T10:00:00+00:00",
        "events": [
            {
                "created_at": "2026-07-03T10:00:01+00:00",
                "text": "hi",
                "source": "init",
            }
        ],
    },
    {
        "investigation_id": "bbb22222",
        "status": "pending",
        "observed_agent_key": "it_support_agent",
        "created_at": "2026-07-04T11:00:00+00:00",
    },
]


def test_list_investigations_returns_runs(monkeypatch) -> None:
    fake = FakeClient(runs=_RUNS)
    _inject(monkeypatch, fake)
    r = _get("/api/investigations?conversationId=c1")
    assert r.status_code == 200
    body = r.json()
    assert [run["investigation_id"] for run in body["investigations"]] == [
        "aaa11111",
        "bbb22222",
    ]
    # The dashboard drove the list command over its own route.
    assert fake.calls[0] == ("investigations/list", None)


def test_list_investigations_forwards_a_period(monkeypatch) -> None:
    """The list is scoped by the same window the totals are, so one period
    control cannot leave the table showing runs its figures exclude."""
    fake = FakeClient(runs=_RUNS)
    _inject(monkeypatch, fake)
    r = _get(
        "/api/investigations?windowStart=2026-08-01T00:00:00%2B00:00&windowEnd=2026-08-08"
    )
    assert r.status_code == 200
    assert fake.args_for("investigations/list") == {
        "window_start": "2026-08-01T00:00:00+00:00",
        "window_end": "2026-08-08",
    }


def test_list_investigations_without_a_period_sends_no_window(
    monkeypatch,
) -> None:
    """No period means no window arguments at all, so the tool applies its own
    defaults rather than being handed two empty strings to interpret."""
    fake = FakeClient(runs=_RUNS)
    _inject(monkeypatch, fake)
    _get("/api/investigations")
    assert fake.calls[0] == ("investigations/list", None)


def test_list_insights_forwards_a_period(monkeypatch) -> None:
    """Scoped on last sighting, alongside any status filter rather than
    replacing it."""
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)
    r = _get("/api/insights?status=NEW&windowStart=2026-08-01T00:00:00%2B00:00")
    assert r.status_code == 200
    assert fake.args_for("insights/list") == {
        "status": "NEW",
        "window_start": "2026-08-01T00:00:00+00:00",
    }


def test_list_investigations_forwards_the_page_and_the_status(
    monkeypatch,
) -> None:
    fake = FakeClient(runs=_RUNS)
    _inject(monkeypatch, fake)
    r = _get(
        "/api/investigations?status=pending,running&pageSize=25&pageToken=tok"
        "&page=4&windowEnd=2026-08-08"
    )
    assert r.status_code == 200
    assert fake.args_for("investigations/list") == {
        "window_end": "2026-08-08",
        "status": "pending,running",
        "page_size": 25,
        "page_token": "tok",
        "page": 4,
    }


def test_list_investigations_leaves_out_an_unreadable_page_size(
    monkeypatch,
) -> None:
    """Unreadable is no preference, so the tool applies its default size."""
    fake = FakeClient(runs=_RUNS)
    _inject(monkeypatch, fake)
    _get("/api/investigations?pageSize=many&status=&pageToken=&page=")
    _get("/api/investigations?pageSize=-5&page=-1")
    assert fake.calls == [
        ("investigations/list", None),
        ("investigations/list", None),
    ]


def test_list_investigations_passes_the_total_and_the_token_back(
    monkeypatch,
) -> None:
    fake = FakeClient()
    fake.runs_result = {
        "investigations": _RUNS,
        "total": 120,
        "next_page_token": "tok-2",
    }
    _inject(monkeypatch, fake)
    body = _get("/api/investigations").json()
    assert body["total"] == 120
    assert body["next_page_token"] == "tok-2"
    assert len(body["investigations"]) == 2

    # The last page says so with a null token, which is passed on as it is.
    fake.runs_result = {
        "investigations": [],
        "total": 120,
        "next_page_token": None,
    }
    assert _get("/api/investigations").json() == {
        "investigations": [],
        "total": 120,
        "next_page_token": None,
    }


# --------------------------------------------------------------------------- #
# GET /api/trajectories                                                        #
# --------------------------------------------------------------------------- #

_TRAJECTORY_ROWS: list[dict[str, Any]] = [
    {
        "investigation_id": "aaa11111",
        "trajectory_id": "case-1",
        "created_at": "2026-07-03T10:00:00+00:00",
        "ingest_status": "ingested",
        "outcome": "in_an_insight",
        "console_url": "",
    },
    {
        "investigation_id": "aaa11111",
        "trajectory_id": "case-2",
        "created_at": "2026-07-03T10:00:00+00:00",
        "ingest_status": "ingested",
        "outcome": "no_insight",
        "console_url": "",
    },
]


def test_list_trajectories_forwards_the_filters_and_the_page(
    monkeypatch,
) -> None:
    fake = FakeClient()
    fake.trajectories_result = {
        "investigation_trajectories": _TRAJECTORY_ROWS,
        "total": 120,
        "next_page_token": "tok-2",
    }
    _inject(monkeypatch, fake)
    body = _get(
        "/api/trajectories?investigationId=aaa11111&outcome=no_insight"
        "&windowStart=2026-07-01T00:00:00Z&windowEnd=2026-07-04T00:00:00Z"
        "&pageToken=tok-1&agent_key=poem_agent"
    ).json()
    assert [
        row["trajectory_id"] for row in body["investigation_trajectories"]
    ] == [
        "case-1",
        "case-2",
    ]
    assert body["total"] == 120
    assert body["next_page_token"] == "tok-2"
    assert fake.args_for("investigation_trajectories/list") == {
        "agent_key": "poem_agent",
        "investigation_id": "aaa11111",
        "outcome": "no_insight",
        "window_start": "2026-07-01T00:00:00Z",
        "window_end": "2026-07-04T00:00:00Z",
        "page_token": "tok-1",
    }


def test_list_trajectories_without_filters_sends_none(monkeypatch) -> None:
    fake = FakeClient()
    fake.trajectories_result = {
        "investigation_trajectories": [],
        "total": 0,
        "next_page_token": None,
    }
    _inject(monkeypatch, fake)
    assert _get("/api/trajectories").json() == {
        "investigation_trajectories": [],
        "total": 0,
        "next_page_token": None,
    }
    assert fake.calls[0] == ("investigation_trajectories/list", None)


def test_list_trajectories_error_degrades(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())
    body = _get("/api/trajectories?investigationId=aaa11111").json()
    assert body["investigation_trajectories"] == []
    # The text of the exception stays in the log.
    assert body["error"] == "The request to AQuA failed."


def test_list_trajectories_forwards_tool_error(monkeypatch) -> None:
    fake = FakeClient()
    fake.trajectories_result = {"error": "invalid outcome 'x'"}
    _inject(monkeypatch, fake)
    body = _get("/api/trajectories?outcome=x").json()
    assert body == {
        "investigation_trajectories": [],
        "error": "invalid outcome 'x'",
    }


def test_list_investigations_empty(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(runs=[]))
    r = _get("/api/investigations")
    assert r.status_code == 200
    assert r.json() == {"investigations": []}


def test_list_investigations_error_degrades(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())
    r = _get("/api/investigations")
    assert r.status_code == 200
    body = r.json()
    assert body["investigations"] == []
    assert body["error"] == "The request to AQuA failed."
    assert "RuntimeError" not in body["error"]


def test_list_investigations_forwards_tool_error(monkeypatch) -> None:
    # The tool reports a failed BigQuery read in the payload rather than by
    # raising: `{"investigations": [], "error": ...}`. Dropping the key would draw the
    # outage as "No investigations yet", so it has to reach the SPA.
    fake = FakeClient()
    fake.runs_result = {
        "investigations": [],
        "error": "failed to list investigations: boom",
    }
    _inject(monkeypatch, fake)
    r = _get("/api/investigations")
    assert r.status_code == 200
    body = r.json()
    assert body["investigations"] == []
    assert "failed to list investigations" in body["error"]


# --------------------------------------------------------------------------- #
# POST /api/investigations                                                     #
# --------------------------------------------------------------------------- #


def test_start_investigation_ok_without_run(monkeypatch) -> None:
    # Scheduling yields no structured run record here -> {"ok": true}.
    _inject(monkeypatch, FakeClient(schedule_run=None))
    r = _post("/api/investigations")
    assert r.status_code == 200
    assert r.json() == {"ok": True}


def test_start_investigation_returns_run(monkeypatch) -> None:
    run = {"investigation_id": "ccc33333", "status": "pending"}
    _inject(monkeypatch, FakeClient(schedule_run=run))
    r = _post("/api/investigations")
    assert r.status_code == 200
    assert r.json() == {"investigation": run}


def test_start_investigation_error_degrades(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())
    r = _post("/api/investigations")
    assert r.status_code == 502
    assert r.json()["error"] == "The request to AQuA failed."


def test_start_investigation_error_wins_over_run_id(monkeypatch) -> None:
    # An investigation whose record was written but whose job failed to submit comes back
    # with BOTH an error and an investigation_id (`format_investigation` always has one). The error
    # has to win, or every such failure is reported to the user as "started".
    failed = {
        "investigation_id": "ddd44444",
        "status": "failed",
        "error": "failed to submit the durable job: quota exceeded",
    }
    _inject(monkeypatch, FakeClient(schedule_run=failed))
    r = _post("/api/investigations")
    assert r.status_code == 409
    body = r.json()
    assert "quota exceeded" in body["error"]
    assert "run" not in body


def test_cancel_investigation_unknown_id_is_not_found(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(runs=_RUNS))
    r = _post("/api/investigations/missing-id/cancel")
    assert r.status_code == 404
    assert "No investigation found" in r.json()["error"]


# --------------------------------------------------------------------------- #
# POST /api/investigations/{investigation_id}/cancel                           #
# --------------------------------------------------------------------------- #


def test_cancel_investigation_returns_the_cancelled_one(monkeypatch) -> None:
    fake = FakeClient(runs=_RUNS)
    _inject(monkeypatch, fake)
    r = _post("/api/investigations/bbb22222/cancel")
    assert r.status_code == 200
    assert r.json()["investigation"]["status"] == "cancelled"
    assert fake.args_for("investigations/cancel") == {
        "investigation_id": "bbb22222"
    }


def test_cancel_investigation_refused_is_a_conflict(monkeypatch) -> None:
    # A finished investigation is refused with the agent's own reason, which
    # the confirmation dialog shows.
    _inject(monkeypatch, FakeClient(runs=_RUNS))
    r = _post("/api/investigations/aaa11111/cancel")
    assert r.status_code == 409
    assert "already finished" in r.json()["error"]


def test_cancel_investigation_unreachable_agent_is_a_bad_gateway(
    monkeypatch,
) -> None:
    _inject(monkeypatch, BoomClient())
    r = _post("/api/investigations/bbb22222/cancel")
    assert r.status_code == 502
    assert r.json()["error"] == "The request to AQuA failed."


# --------------------------------------------------------------------------- #
# GET /api/investigations/{investigation_id}                                             #
# --------------------------------------------------------------------------- #


def test_get_investigation_record(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(runs=_RUNS))
    r = _get("/api/investigations/aaa11111")
    assert r.status_code == 200
    run = r.json()["investigation"]
    assert run["investigation_id"] == "aaa11111"
    # The detail panel's payload carries the investigation's events; the list's does not.
    assert run["events"][0]["source"] == "init"


def test_get_investigation_not_found(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(runs=_RUNS))
    r = _get("/api/investigations/missing")
    assert r.status_code == 200
    assert "error" in r.json()
    assert "run" not in r.json()


class EmptyRecordClient(FakeClient):
    """Stub engine whose `investigations/get` answers with nothing at all."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> Any:
        """Answers as `FakeClient` does, except that `investigations/get` returns
        an empty record.

        Args:
            path: The command's route.
            payload: The command's arguments.

        Returns:
            The stub's answer.
        """
        if path == "investigations/get":
            return {}
        return await super().post_command(path, payload)


def test_an_empty_record_is_reported_by_its_investigation_id(
    monkeypatch,
) -> None:
    _inject(monkeypatch, EmptyRecordClient())
    r = _get("/api/investigations/aaa11111")
    assert r.json() == {
        "error": "No investigation with ID aaa11111 exists for this agent."
    }


# --------------------------------------------------------------------------- #
# GET /api/stats                                                               #
# --------------------------------------------------------------------------- #

_STATS = {
    "investigations": 3,
    "trajectories_scanned": 900,
    "trajectories_eval_failed": 12,
}


def test_stats_returns_the_totals(monkeypatch) -> None:
    fake = FakeClient(stats={"stats": _STATS})
    _inject(monkeypatch, fake)
    r = _get("/api/stats?conversationId=c1")
    assert r.status_code == 200
    assert r.json()["stats"]["trajectories_scanned"] == 900
    # Unscoped totals send no window arguments.
    assert fake.calls[0] == ("investigations/stats", None)


def test_stats_forwards_a_period(monkeypatch) -> None:
    """The window reaches the agent as command arguments, so the totals are
    scoped in BigQuery rather than added up from the capped runs list."""
    fake = FakeClient(
        stats={"stats": _STATS, "window": {"start": "s", "end": "e"}}
    )
    _inject(monkeypatch, fake)
    r = _get(
        "/api/stats?windowStart=2026-08-01T00:00:00%2B00:00&windowEnd=2026-08-08"
    )
    assert r.status_code == 200
    assert fake.args_for("investigations/stats") == {
        "window_start": "2026-08-01T00:00:00+00:00",
        "window_end": "2026-08-08",
    }
    # Echoed back, so the caller labels the figures with the period applied.
    assert r.json()["window"] == {"start": "s", "end": "e"}


def test_daily_returns_the_buckets(monkeypatch) -> None:
    """Aggregated by the agent over the period, not bucketed out of the investigations
    list -- which returns 50 sweeps and would chart a fraction of a long
    period as though it were all of it."""
    days = [
        {
            "day": "2026-08-20",
            "investigations": 4,
            "trajectories_eval_failed": 9,
        }
    ]
    fake = FakeClient(daily={"days": days})
    _inject(monkeypatch, fake)
    r = _get("/api/daily?windowStart=2026-08-01T00:00:00%2B00:00")
    assert r.status_code == 200
    assert r.json()["days"] == days
    assert fake.args_for("investigations/daily") == {
        "window_start": "2026-08-01T00:00:00+00:00"
    }


def test_daily_forwards_the_trigger(monkeypatch) -> None:
    """The class is resolved by the agent, so the dashboard holds no list of
    trigger names and passes the word on."""
    fake = FakeClient(daily={"days": []})
    _inject(monkeypatch, fake)
    r = _get(
        "/api/daily?windowStart=2026-08-01T00:00:00%2B00:00&trigger=ambient"
    )
    assert r.status_code == 200
    assert fake.args_for("investigations/daily") == {
        "window_start": "2026-08-01T00:00:00+00:00",
        "trigger": "ambient",
    }


def test_stats_forwards_the_trigger(monkeypatch) -> None:
    fake = FakeClient(stats={"stats": _STATS})
    _inject(monkeypatch, fake)
    r = _get("/api/stats?trigger=non_ambient")
    assert r.status_code == 200
    assert fake.args_for("investigations/stats") == {"trigger": "non_ambient"}


def test_stats_without_a_trigger_sends_none(monkeypatch) -> None:
    """An absent or empty filter is left out of the body, so the tool applies
    its default: every investigation."""
    fake = FakeClient(stats={"stats": _STATS}, daily={"days": []})
    _inject(monkeypatch, fake)
    _get("/api/stats?trigger=")
    _get("/api/daily?windowEnd=2026-08-08")
    assert fake.calls == [
        ("investigations/stats", None),
        ("investigations/daily", {"window_end": "2026-08-08"}),
    ]


def test_daily_forwards_a_read_failure(monkeypatch) -> None:
    """An empty day list reads as a quiet period, so a failed read has to say
    it failed rather than degrade into one."""
    fake = FakeClient(daily={"days": [], "error": "bigquery exploded"})
    _inject(monkeypatch, fake)
    r = _get("/api/daily")
    assert r.status_code == 200
    assert r.json()["error"] == "bigquery exploded"


def test_stats_forwards_a_read_failure(monkeypatch) -> None:
    """All-zero totals read as a quiet deployment, so a failed read has to say
    it failed rather than degrade into them."""
    _inject(
        monkeypatch, FakeClient(stats={"stats": {}, "error": "no such table"})
    )
    r = _get("/api/stats")
    assert r.status_code == 200
    assert r.json()["error"] == "no such table"


def test_stats_error_degrades(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())
    r = _get("/api/stats")
    assert r.status_code == 200
    body = r.json()
    assert body["stats"] == {} and "error" in body


# --------------------------------------------------------------------------- #
# GET /api/config                                                              #
# --------------------------------------------------------------------------- #

_CONFIG = {
    "observed_agent_name": "poem_agent",
    "data_lookback_window": 7,
    "multi_turn_metrics": ["task_success"],
}


def test_config_returns_effective_config(monkeypatch) -> None:
    fake = FakeClient(config=_CONFIG)
    _inject(monkeypatch, fake)
    r = _get("/api/config")
    assert r.status_code == 200
    assert r.json()["config"]["data_lookback_window"] == 7
    # The config read takes no arguments.
    assert fake.calls[0] == ("config", None)


class DemoClient(FakeClient):
    """Stub engine that says its data is generated, as `make demo`'s mock does."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> Any:
        """Answers as `FakeClient` does, marking the config answer as demo data.

        Args:
            path: The command's route.
            payload: The command's arguments.

        Returns:
            The stub's answer.
        """
        answer = await super().post_command(path, payload)
        return {**answer, "demo": True} if path == "config" else answer


def test_config_says_when_the_engine_serves_demo_data(monkeypatch) -> None:
    _inject(monkeypatch, DemoClient(config=_CONFIG))
    assert _get("/api/config").json()["demo"] is True

    # A deployed engine never says so, and the answer stays as it was.
    _inject(monkeypatch, FakeClient(config=_CONFIG))
    assert "demo" not in _get("/api/config").json()


class StarterClient(FakeClient):
    """Stub engine whose config answer carries a starter selector."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> Any:
        """Answers as `FakeClient` does, adding the starter to the config answer.

        Args:
            path: The command's route.
            payload: The command's arguments.

        Returns:
            The stub's answer.
        """
        answer = await super().post_command(path, payload)
        if path != "config":
            return answer
        return {**answer, "starter_selector": "SELECT session_id AS target_id"}


def test_config_passes_the_starter_selector_on(monkeypatch) -> None:
    _inject(monkeypatch, StarterClient(config=_CONFIG))
    body = _get("/api/config").json()
    assert body["starter_selector"] == "SELECT session_id AS target_id"
    assert body["config"] == _CONFIG

    # An engine that sends none leaves the answer as it was.
    _inject(monkeypatch, FakeClient(config=_CONFIG))
    assert "starter_selector" not in _get("/api/config").json()


class OngoingConfigClient(FakeClient):
    """Stub engine whose config answer includes ambient and ongoing status."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> Any:
        answer = await super().post_command(path, payload)
        if path != "config":
            return answer
        return {
            **answer,
            "ambient": {
                "scheduled_trigger_enabled": True,
                "investigation_schedule": "0 12 * * *",
                "update_trigger_enabled": False,
                "observed_engine_id": "",
            },
            "ongoing_investigations": [
                {"investigation_id": "inv-1", "status": "running"}
            ],
        }


def test_config_passes_ambient_and_ongoing_investigations_on(
    monkeypatch,
) -> None:
    _inject(monkeypatch, OngoingConfigClient(config=_CONFIG))
    body = _get("/api/config").json()
    assert body["ambient"]["investigation_schedule"] == "0 12 * * *"
    assert body["ongoing_investigations"] == [
        {"investigation_id": "inv-1", "status": "running"}
    ]


def test_config_without_payload_errors(monkeypatch) -> None:
    # The turn produced no `show_config` result -> a clean error, not a 5xx.
    _inject(monkeypatch, FakeClient(config=None))
    r = _get("/api/config")
    assert r.status_code == 200
    assert "error" in r.json()


def test_config_error_degrades(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())
    r = _get("/api/config")
    assert r.status_code == 200
    assert r.json()["error"] == "The request to AQuA failed."


# --------------------------------------------------------------------------- #
# GET /api/insights                                                            #
# --------------------------------------------------------------------------- #

_INSIGHTS: dict[str, Any] = {
    "insights": [
        {
            "insight_id": "ins-1",
            "label": "stopped before completing the request",
            "status": "NEW",
            "occurrence_count": 2,
            "last_investigation_id": "aaa11111",
        }
    ],
    "total": 1,
    "next_page_token": None,
}


def test_list_insights_returns_page(monkeypatch) -> None:
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)
    r = _get("/api/insights")
    assert r.status_code == 200
    body = r.json()
    assert [i["insight_id"] for i in body["insights"]] == ["ins-1"]
    assert body["total"] == 1
    # No filters -> none sent, so the tool applies its own defaults.
    assert fake.args_for("insights/list") == {}


def test_list_insights_passes_the_counts_of_an_investigation_through(
    monkeypatch,
) -> None:
    sighting = {
        "occurrence_count": 1,
        "trajectory_count": 41,
        "finding_count": 58,
        "estimated_trajectory_count": 137.2,
    }
    fake = FakeClient(
        insights={
            "insights": [
                {
                    **_INSIGHTS["insights"][0],
                    "first_seen_at": "2026-11-05T06:00:00+00:00",
                    "first_investigation_id": "aaa11111",
                    "in_investigation": sighting,
                }
            ],
            "total": 1,
        }
    )
    _inject(monkeypatch, fake)
    r = _get("/api/insights?investigationId=aaa11111")
    assert r.status_code == 200
    (insight,) = r.json()["insights"]
    assert insight["in_investigation"] == sighting
    assert insight["first_seen_at"] == "2026-11-05T06:00:00+00:00"
    assert insight["first_investigation_id"] == "aaa11111"
    assert fake.args_for("insights/list") == {"investigation_id": "aaa11111"}


_DAILY_TOTALS = {
    "start_day": "2026-11-05",
    "end_day": "2026-12-05",
    "trigger": "ambient",
    "days": [
        {
            "day": "2026-12-03",
            "investigations": 4,
            "share_investigations": 4,
            "trajectories_scanned": 2044,
        }
    ],
}
_DAILY_POINTS = [
    {
        "day": "2026-12-03",
        "trajectory_count": 67,
        "estimated_trajectory_count": 73.2,
        "investigations": 4,
    }
]


def test_list_insights_forwards_the_daily_arguments(monkeypatch) -> None:
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)
    r = _get("/api/insights?dailyDays=31&dailyTrigger=ambient&status=NEW")
    assert r.status_code == 200
    assert fake.args_for("insights/list") == {
        "status": "NEW",
        "daily_days": 31,
        "daily_trigger": "ambient",
    }


@pytest.mark.parametrize("days", ["0", "-3", "many", ""])
def test_list_insights_leaves_out_daily_days_that_ask_for_none(
    monkeypatch, days: str
) -> None:
    """Not positive is no request, so the tool makes no per-day read."""
    fake = FakeClient(insights=_INSIGHTS, insight_detail=_INSIGHT_DETAIL)
    _inject(monkeypatch, fake)
    _get(f"/api/insights?dailyDays={days}")
    _get(f"/api/insights/ins-1?dailyDays={days}")
    assert fake.args_for("insights/list") == {}
    assert "daily_days" not in fake.args_for("insights/get")


def test_list_insights_passes_the_daily_totals_through(monkeypatch) -> None:
    fake = FakeClient(
        insights={
            "insights": [
                {**_INSIGHTS["insights"][0], "daily": _DAILY_POINTS},
            ],
            "total": 1,
            "daily_totals": _DAILY_TOTALS,
        }
    )
    _inject(monkeypatch, fake)
    body = _get("/api/insights?dailyDays=31").json()
    assert body["daily_totals"] == _DAILY_TOTALS
    assert body["insights"][0]["daily"] == _DAILY_POINTS


def test_list_insights_without_daily_days_has_null_totals(monkeypatch) -> None:
    """Null, not an empty object: nothing was asked for."""
    _inject(monkeypatch, FakeClient(insights=_INSIGHTS))
    assert _get("/api/insights").json()["daily_totals"] is None


def test_get_insight_forwards_the_daily_arguments_and_passes_the_days_back(
    monkeypatch,
) -> None:
    fake = FakeClient(
        insight_detail={
            **_INSIGHT_DETAIL,
            "insight": {**_INSIGHT_DETAIL["insight"], "daily": _DAILY_POINTS},
            "daily_totals": _DAILY_TOTALS,
        }
    )
    _inject(monkeypatch, fake)
    body = _get("/api/insights/ins-1?dailyDays=31&dailyTrigger=ambient").json()
    assert fake.args_for("insights/get") == {
        "insight_id": "ins-1",
        "investigation_id": "",
        "page_token": "",
        "include_traces": False,
        "include_trajectories": True,
        "daily_days": 31,
        "daily_trigger": "ambient",
    }
    assert body["daily_totals"] == _DAILY_TOTALS
    assert body["insight"]["daily"] == _DAILY_POINTS


def test_get_insight_without_daily_days_has_null_totals(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(insight_detail=_INSIGHT_DETAIL))
    assert _get("/api/insights/ins-1").json()["daily_totals"] is None


def test_list_insights_forwards_status_filter(monkeypatch) -> None:
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)
    r = _get("/api/insights?status=NEW")
    assert r.status_code == 200
    assert fake.args_for("insights/list")["status"] == "NEW"


def test_list_insights_forwards_the_day(monkeypatch) -> None:
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)

    r = _get("/api/insights?day=2026-09-20&status=RESOLVED")

    assert r.status_code == 200
    args = fake.args_for("insights/list")
    assert args["day"] == "2026-09-20"
    assert args["status"] == "RESOLVED"


def test_list_insights_forwards_the_page_the_client_wants(monkeypatch) -> None:
    """Size, order and token reach the engine, which is where all three apply.

    The dashboard asks for the rows it draws in the order it draws them, so
    that a page is one read and the ranking covers every match rather than
    whatever the page happened to hold.
    """
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)

    r = _get("/api/insights?pageSize=10&orderBy=impact&pageToken=tok-2")

    assert r.status_code == 200
    args = fake.args_for("insights/list")
    assert args["page_size"] == 10
    assert args["order_by"] == "impact"
    assert args["page_token"] == "tok-2"


def test_list_insights_forwards_a_page_number(monkeypatch) -> None:
    """A dashboard URL names its page by number, which the engine resolves."""
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)

    r = _get("/api/insights?pageSize=10&page=3")

    assert r.status_code == 200
    args = fake.args_for("insights/list")
    assert args["page"] == 3
    assert "page_token" not in args


def test_list_insights_passes_the_next_page_token_back(monkeypatch) -> None:
    fake = FakeClient(
        insights={**_INSIGHTS, "total": 87, "next_page_token": "tok-2"},
    )
    _inject(monkeypatch, fake)

    body = _get("/api/insights").json()

    assert body["next_page_token"] == "tok-2"
    assert body["total"] == 87


def test_list_insights_ignores_an_unreadable_page_size(monkeypatch) -> None:
    # Dropped rather than rejected: the engine's own default answers the
    # request, and a 400 would blank a list over a malformed query param.
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)

    r = _get("/api/insights?pageSize=ten")

    assert r.status_code == 200
    assert "page_size" not in fake.args_for("insights/list")


def test_list_insights_error_degrades(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())
    r = _get("/api/insights")
    assert r.status_code == 200
    body = r.json()
    assert body["insights"] == []
    assert body["error"] == "The request to AQuA failed."


def test_list_insights_passes_the_conversation_count_through(
    monkeypatch,
) -> None:
    """The header's figure is the route's, not this layer's. Recomputing it here
    is impossible anyway: this payload holds one page, and the count covers the
    whole filtered set."""
    _inject(
        monkeypatch, FakeClient(insights={**_INSIGHTS, "conversations": 41})
    )

    assert _get("/api/insights").json()["conversations"] == 41


def test_list_insights_without_a_count_reads_as_absent_not_zero(
    monkeypatch,
) -> None:
    """An agent deployed before the field sends none, and the client then
    renders no figure rather than a zero it would be stating as a fact."""
    _inject(monkeypatch, FakeClient(insights=_INSIGHTS))

    assert _get("/api/insights").json()["conversations"] is None


# --------------------------------------------------------------------------- #
# GET /api/insights/{insight_id}                                               #
# --------------------------------------------------------------------------- #

_INSIGHT_DETAIL: dict[str, Any] = {
    "insight": {
        "insight_id": "ins-1",
        "label": "stopped early",
        "status": "NEW",
    },
    "occurrences": [
        {
            "occurrence_id": "occ-1",
            "investigation_id": "aaa11111",
            "label": "stopped early",
            "examples": [
                {
                    "finding": {
                        "expected_behavior": "completes the task",
                        "actual_behavior": "stopped after the first step",
                    },
                    "trajectory_id": "case-1",
                }
            ],
        }
    ],
    "next_page_token": None,
}


def test_get_insight_detail(monkeypatch) -> None:
    fake = FakeClient(insight_detail=_INSIGHT_DETAIL)
    _inject(monkeypatch, fake)
    r = _get("/api/insights/ins-1")
    assert r.status_code == 200
    body = r.json()
    assert body["insight"]["insight_id"] == "ins-1"
    assert body["occurrences"][0]["investigation_id"] == "aaa11111"
    # The panel asks for the rubric evidence without the heavy traces -- but it
    # does ask for the trajectories, which are the links out to Cloud Trace and
    # cost one extra query rather than a conversation apiece.
    assert fake.args_for("insights/get") == {
        "insight_id": "ins-1",
        "investigation_id": "",
        "page_token": "",
        "include_traces": False,
        "include_trajectories": True,
    }


def test_get_insight_traces_opt_in(monkeypatch) -> None:
    fake = FakeClient(insight_detail=_INSIGHT_DETAIL)
    _inject(monkeypatch, fake)
    _get("/api/insights/ins-1?includeTraces=1")
    assert fake.args_for("insights/get")["include_traces"] is True


def test_get_insight_missing_payload_errors(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(insight_detail=None))
    r = _get("/api/insights/nope")
    assert r.status_code == 200
    assert "error" in r.json()


# --------------------------------------------------------------------------- #
# The v2 dashboard's vocabulary                                                #
# --------------------------------------------------------------------------- #
# The replacement dashboard reads names our records do not use. These pin the
# reconciliation in `app.py`, and -- as much -- pin what it deliberately does
# not do: a field we have no value for stays absent, so the client's defaults
# decide how the gap reads instead of a zero standing in for a measurement.


def test_an_insight_with_no_root_cause_reports_no_diagnosis(
    monkeypatch,
) -> None:
    """`has_root_cause` states whether an insight has been diagnosed.

    Verifies that undiagnosed insights report has_root_cause as False with an
    empty diagnosis and without unneeded flags.
    """
    _inject(monkeypatch, FakeClient(insight_detail=_INSIGHT_DETAIL))
    body = _get("/api/insights/ins-1").json()
    assert body["insight"]["has_root_cause"] is False
    assert body["insight"]["diagnosis"] == ""
    assert "pre_dig" not in body["insight"]


def test_the_insight_list_is_marked_too(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(insights=_INSIGHTS))
    insights = _get("/api/insights").json()["insights"]
    assert insights
    assert all(i["has_root_cause"] is False for i in insights)
    assert all("pre_dig" not in i for i in insights)


def test_trajectory_ids_are_served_as_evidence_trajectory_ids(
    monkeypatch,
) -> None:
    """#189 already writes the conversations behind a sighting. The dashboard
    calls that list something else; one column answers both."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {"occurrence_id": "o-1", "trajectory_ids": ["t-1", "t-2"]}
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    occurrence = _get("/api/insights/ins-1").json()["occurrences"][0]
    assert occurrence["evidence_trajectory_ids"] == ["t-1", "t-2"]
    # Projected, not moved: the name we store under is still the one we store.
    assert occurrence["trajectory_ids"] == ["t-1", "t-2"]


def test_an_occurrence_with_no_trajectories_gets_an_empty_list(
    monkeypatch,
) -> None:
    """Not a missing key: the detail pane reads `.length` on it unguarded."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "o-1"}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert (
        _get("/api/insights/ins-1").json()["occurrences"][0][
            "evidence_trajectory_ids"
        ]
        == []
    )


def test_a_conversation_is_served_with_its_console_link(monkeypatch) -> None:
    """The point of the whole chain: an occurrence names its conversations, and
    each one carries a way to open the trace behind it. Keyed by case id, so
    `evidence_trajectory_ids` stays the panel's ordering and this only answers
    "where does this one go"."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "trajectory_ids": ["t-1"],
                "investigation_trajectories": [
                    {
                        "trajectory_id": "t-1",
                        "console_url": "https://console/x?tid=a",
                    }
                ],
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    occurrence = _get("/api/insights/ins-1").json()["occurrences"][0]
    assert occurrence["console_urls"] == {"t-1": "https://console/x?tid=a"}


def test_a_conversation_is_served_with_the_signals_it_was_picked_for(
    monkeypatch,
) -> None:
    """Keyed like `console_urls`; a trajectory sampled uniformly has none."""
    signals = {
        "has_error": True,
        "has_abnormal_finish": False,
        "has_tool_reported_error": False,
        "busy_turn_tail": 0.0,
        "cost_tail": 0.5,
        "latency_tail": 0.0,
    }
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "trajectory_ids": ["t-1", "t-2"],
                "investigation_trajectories": [
                    {"trajectory_id": "t-1", "sampling_signals": signals},
                    {"trajectory_id": "t-2", "sampling_signals": None},
                ],
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    occurrence = _get("/api/insights/ins-1").json()["occurrences"][0]
    assert occurrence["sampling_signals"] == {"t-1": signals}


def test_a_conversation_with_no_trace_gets_no_link(monkeypatch) -> None:
    """Every `big_query` trajectory, and anything sampled without a store.
    Absent rather than empty, so the panel renders a plain chip rather
    than an anchor to nowhere."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "trajectory_ids": ["t-1", "t-2"],
                "investigation_trajectories": [
                    {"trajectory_id": "t-1", "console_url": ""},
                    {
                        "trajectory_id": "t-2",
                        "console_url": "https://console/x?tid=b",
                    },
                ],
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    occurrence = _get("/api/insights/ins-1").json()["occurrences"][0]
    assert occurrence["console_urls"] == {"t-2": "https://console/x?tid=b"}
    assert occurrence["evidence_trajectory_ids"] == ["t-1", "t-2"]


def test_an_engine_that_resolves_no_trajectories_still_serves_the_panel(
    monkeypatch,
) -> None:
    """A deployment whose trajectory table is missing, or occurrences older
    than the store. `console_urls` is a dict either way: the panel indexes it
    unguarded."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "o-1", "trajectory_ids": ["t-1"]}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert (
        _get("/api/insights/ins-1").json()["occurrences"][0]["console_urls"]
        == {}
    )


def test_an_engine_that_sends_its_own_evidence_trajectory_ids_is_left_alone(
    monkeypatch,
) -> None:
    """So this adapter cannot overwrite a real dig-phase answer with the index
    of every trajectory in the cluster, which is a different, larger set."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "trajectory_ids": ["t-1", "t-2", "t-3"],
                "evidence_trajectory_ids": ["t-2"],
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert _get("/api/insights/ins-1").json()["occurrences"][0][
        "evidence_trajectory_ids"
    ] == ["t-2"]


def test_confidence_is_the_one_field_with_no_answer(monkeypatch) -> None:
    """Nothing in this pipeline measures a confidence, so none is sent.
    The dashboard renders no confidence percentage, avoiding displaying
    uncalculated or zeroed metric claims."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "o-1", "trajectory_count": 4}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()
    assert "confidence" not in body["occurrences"][0]
    assert "confidence" not in body["insight"]


def test_impact_from_an_engine_without_one_is_the_traces_the_issue_touched(
    monkeypatch,
) -> None:
    """`trajectory_count` is SUM(o.trace_count) over the sightings, the closest
    an engine that reports no impact comes to how much an issue matters."""
    detail = {
        "insight": {"insight_id": "ins-1", "trajectory_count": 592},
        "occurrences": [],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert _get("/api/insights/ins-1").json()["insight"]["impact"] == 592


def test_impact_is_what_the_engine_ranks_by(monkeypatch) -> None:
    """500 old reviewed conversations and one new occurrence estimated at 10
    rank as 510; showing the estimate alone would contradict the order."""
    detail = {
        "insight": {
            "insight_id": "ins-1",
            "trajectory_count": 501,
            "estimated_trajectory_count": 10.0,
            "impact": 510.4,
        },
        "occurrences": [],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert _get("/api/insights/ins-1").json()["insight"]["impact"] == 510


def test_trajectories_checked_is_the_traces_the_sighting_was_evaluated_over(
    monkeypatch,
) -> None:
    """The fork counts cases an independent Cloud Trace lookup confirmed. We run
    no second check, so the conversations the sighting was evaluated over is the
    honest number."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "o-1", "trajectory_count": 6}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert (
        _get("/api/insights/ins-1").json()["occurrences"][0][
            "trajectories_checked"
        ]
        == 6
    )


def test_a_verification_explanation_becomes_the_diagnosis(monkeypatch) -> None:
    """`verify_clusters` writes what the defect is and why, and the sweep stores
    it under `analyses.verification`. The pane renders that explanation as the
    sighting's `diagnosis`.

    The fixture carries the verdict's `rationale` too, because a stored verdict
    does. The projection copies the map whole, so it reaches the client beside
    the explanation, and nothing renders it.
    """
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "analyses": {
                    "verification": {
                        "explanation": "The tool rejects any category outside its enum.",
                        "rationale": "Checked six traces; five carried a free-text value.",
                    }
                },
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()

    assert (
        body["occurrences"][0]["diagnosis"]
        == "The tool rejects any category outside its enum."
    )
    # And it lifts to the insight, which is what the header renders.
    assert body["insight"]["diagnosis"].startswith("The tool rejects")


def test_a_proposed_rename_reaches_the_pane_without_replacing_the_label(
    monkeypatch,
) -> None:
    """The pass proposes a sharper name when the stored label misleads. The
    pane shows it, and the stored label stays what later sweeps match on --
    renaming that would file one defect as two."""
    detail = {
        "insight": {
            "insight_id": "ins-1",
            "label": "handled the request poorly",
        },
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "analyses": {
                    "verification": {
                        "explanation": "The reply omitted the tracking number.",
                        "refined_label": "omitted the tracking number from order confirmations",
                    }
                },
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()

    assert (
        body["insight"]["refined_label"]
        == "omitted the tracking number from order confirmations"
    )
    assert body["insight"]["label"] == "handled the request poorly"


def test_the_verdicts_working_out_never_reaches_a_reader(monkeypatch) -> None:
    """The verdict's own bookkeeping stays out of the pane. A reader acts on the
    diagnosis and the label, and `valid` only ever reaches them as the absence
    of an insight, since an invalid candidate mints none."""
    detail = {
        "insight": {"insight_id": "ins-1", "label": "wrong start format"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "analyses": {
                    "verification": {
                        "explanation": "The booked start disagreed with the declaration.",
                        "valid": True,
                        "rationale": "The prompt demonstrates a wall-clock form the schema forbids.",
                    }
                },
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()

    # The diagnosis still reaches the pane; only the reasoning behind it does not.
    assert body["occurrences"][0]["diagnosis"].startswith("The booked start")
    assert "valid" not in body["occurrences"][0]
    assert "rationale" not in body["occurrences"][0]
    assert "valid" not in body["insight"]


def test_the_rationale_is_not_folded_into_the_diagnosis(monkeypatch) -> None:
    """It is the evidence for the verdict rather than the verdict, and the pane
    has one paragraph for this."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "o-1",
                "analyses": {
                    "verification": {
                        "explanation": "Bad category.",
                        "rationale": "Trace-by-trace working.",
                    }
                },
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert (
        _get("/api/insights/ins-1").json()["occurrences"][0]["diagnosis"]
        == "Bad category."
    )


def test_the_verification_step_key_matches_the_agent(monkeypatch) -> None:
    """`ui/` cannot import the agent's packages, so the key is a hand-copy.
    Nothing but this holds the two level, and a rename would silently turn
    every diagnosis back into "undiagnosed"."""
    from ambient_quality_agent.tools.insights.models import (
        VERIFICATION_ANALYSIS_KEY,
        ClusterVerification,
    )

    assert VERIFICATION_STEP == VERIFICATION_ANALYSIS_KEY
    # And the field the projection reads off it.
    assert "explanation" in ClusterVerification.model_fields


# --------------------------------------------------------------------------- #
# Recorded root causes                                                         #
# --------------------------------------------------------------------------- #
# Tests verifying recorded root causes, panel rendering, and filter forwarding.


def _record(**over: Any) -> dict[str, Any]:
    """Generate a sample root-cause record matching backend serialization.

    Args:
        **over: Field overrides for the record.

    Returns:
        Root-cause dictionary.
    """
    return {
        "root_cause_id": "rc-1",
        "insight_id": "ins-1",
        "occurrence_id": "occ-1",
        "agent_revision": "rev-9",
        "summary": "The refund step is phrased as a preference.",
        "edits": [
            {
                "path": "app/agent.py",
                "start_line": 42,
                "end_line": 44,
                "before": "old",
                "after": "new",
                "rationale": "Make it a constraint.",
            }
        ],
        "created_at": "2026-01-02T03:04:05Z",
        "edit_count": 1,
        **over,
    }


def test_a_sightings_root_cause_records_reach_the_panel(monkeypatch) -> None:
    """Verify structured root causes pass through intact for rich UI rendering."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "occ-1", "root_causes": [_record()]}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    occurrence = _get("/api/insights/ins-1").json()["occurrences"][0]

    assert occurrence["root_causes"] == [_record()]


def test_a_record_whose_sighting_is_off_the_page_still_reaches_the_panel(
    monkeypatch,
) -> None:
    """Verify root causes survive when their original occurrence ID is missing."""
    orphan = _record(occurrence_id="occ-gone")
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "occ-1"}],
        "root_causes": [orphan],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()

    assert body["root_causes"] == [orphan]
    assert body["occurrences"][0]["root_causes"] == []
    # Ensure insight-level flags indicate diagnosis even without occurrence match.
    assert body["insight"]["has_root_cause"] is True


def test_an_occurrence_with_no_records_carries_an_empty_list(
    monkeypatch,
) -> None:
    """Verify missing root causes default to empty arrays for safe UI access."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [{"occurrence_id": "occ-1"}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()
    assert body["occurrences"][0]["root_causes"] == []
    assert body["root_causes"] == []


def test_the_root_cause_summary_does_not_become_the_diagnosis(
    monkeypatch,
) -> None:
    """Verify root-cause summaries do not overwrite insight diagnoses or labels."""
    detail = {
        "insight": {"insight_id": "ins-1", "label": "skipped the refund"},
        "occurrences": [{"occurrence_id": "occ-1", "root_causes": [_record()]}],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    body = _get("/api/insights/ins-1").json()

    assert body["occurrences"][0]["diagnosis"] == ""
    assert body["insight"]["diagnosis"] == ""
    assert body["insight"]["label"] == "skipped the refund"
    # Confirm the record remains accessible and the insight is marked as diagnosed.
    assert body["occurrences"][0]["root_causes"] == [_record()]
    assert body["insight"]["has_root_cause"] is True


def test_the_verification_explanation_survives_a_recorded_root_cause(
    monkeypatch,
) -> None:
    """Verify autorater explanations remain intact alongside recorded root causes."""
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {
                "occurrence_id": "occ-1",
                "analyses": {"verification": {"explanation": "Bad category."}},
                "root_causes": [_record()],
            }
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    occurrence = _get("/api/insights/ins-1").json()["occurrences"][0]

    assert occurrence["diagnosis"] == "Bad category."
    assert occurrence["root_causes"][0]["summary"] == (
        "The refund step is phrased as a preference."
    )


def test_every_record_on_a_sighting_is_forwarded(monkeypatch) -> None:
    """Verify all root-cause records on a sighting are forwarded to the UI."""
    older = _record(created_at="2025-01-01T00:00:00Z", summary="Older.")
    newer = _record(created_at="2026-05-05T00:00:00Z", summary="Newer.")
    detail = {
        "insight": {"insight_id": "ins-1"},
        "occurrences": [
            {"occurrence_id": "occ-1", "root_causes": [older, newer]}
        ],
    }
    _inject(monkeypatch, FakeClient(insight_detail=detail))
    assert _get("/api/insights/ins-1").json()["occurrences"][0][
        "root_causes"
    ] == [
        older,
        newer,
    ]


def test_the_list_marks_a_diagnosed_insight(monkeypatch) -> None:
    """Verify list-level has_root_cause flags reach the card."""
    insights = {
        "insights": [{"insight_id": "ins-1", "has_root_cause": True}],
        "total": 1,
    }
    _inject(monkeypatch, FakeClient(insights=insights))
    insight = _get("/api/insights").json()["insights"][0]

    assert insight["has_root_cause"] is True


def test_an_undiagnosed_insight_stays_undiagnosed(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(insights=_INSIGHTS))
    insight = _get("/api/insights").json()["insights"][0]

    assert insight["has_root_cause"] is False


def test_the_negative_root_cause_filter_is_forwarded_as_a_string(
    monkeypatch,
) -> None:
    """Verify negative filters serialize as strings to prevent dropping falsy args."""
    fake = FakeClient(insights={"insights": [], "total": 0})
    _inject(monkeypatch, fake)

    _get("/api/insights?hasRootCause=false")

    assert fake.args_for("insights/list")["has_root_cause"] == "false"


def test_the_positive_root_cause_filter_is_forwarded(monkeypatch) -> None:
    fake = FakeClient(insights={"insights": [], "total": 0})
    _inject(monkeypatch, fake)

    _get("/api/insights?hasRootCause=true")

    assert fake.args_for("insights/list")["has_root_cause"] == "true"


def test_no_root_cause_filter_means_no_argument(monkeypatch) -> None:
    """Verify omitting filter parameter queries both diagnosed and undiagnosed."""
    fake = FakeClient(insights={"insights": [], "total": 0})
    _inject(monkeypatch, fake)

    _get("/api/insights")

    assert "has_root_cause" not in fake.args_for("insights/list")


def test_the_root_cause_filter_sentinel_matches_the_agent() -> None:
    """Verify UI filter sentinel parser matches agent backend parsing."""
    from ambient_quality_agent.tools.orchestrator.insight_tools import (
        _parse_tri_state,
    )

    for sentinel, expected in (("true", True), ("false", False), ("", None)):
        parsed, error = _parse_tri_state(sentinel, "has_root_cause")
        assert error is None
        assert parsed is expected


# --------------------------------------------------------------------------- #
# The goal and the memories                                                   #
# --------------------------------------------------------------------------- #
# Pass-throughs: the agent owns these documents, so what is pinned here is the
# relaying -- the route called, and how a refusal from the agent becomes a
# status code the dashboard can act on.


def test_the_goal_is_relayed_from_the_agent(monkeypatch) -> None:
    payload = {
        "goal": "Book travel.",
        "available": True,
        "uri": "gs://b/goal.md",
    }
    fake = FakeClient(documents={"documents/goal/get": payload})
    _inject(monkeypatch, fake)

    assert _get("/api/goal").json() == payload


def test_saving_the_goal_forwards_the_text(monkeypatch) -> None:
    fake = FakeClient(documents={"documents/goal/set": {"goal": "New goal."}})
    _inject(monkeypatch, fake)

    assert _put("/api/goal", json={"goal": "New goal."}).json() == {
        "goal": "New goal."
    }
    assert fake.args_for("documents/goal/set") == {"goal": "New goal."}


def test_a_refused_goal_is_a_400_not_a_500(monkeypatch) -> None:
    """The agent refuses a goal over 8 KiB. That is the caller's mistake, so it
    has to reach the dashboard as one -- a 500 would read as the service
    breaking."""
    fake = FakeClient(
        documents={"documents/goal/set": {"error": "longer than 8 KiB"}}
    )
    _inject(monkeypatch, fake)

    response = _put("/api/goal", json={"goal": "x" * 9000})
    assert response.status_code == 400
    assert response.json()["error"] == "longer than 8 KiB"


def test_a_goal_read_that_fails_is_reported_not_drawn_as_unset(
    monkeypatch,
) -> None:
    """ "No goal set" and "we could not look" are different, and the card says
    something different for each."""
    _inject(monkeypatch, BoomClient())

    body = _get("/api/goal").json()
    assert body["available"] is False
    assert body["goal"] is None
    assert body["reason"]


def test_goal_versions_are_relayed_from_the_agent(monkeypatch) -> None:
    payload = {
        "versions": [
            {
                "version": "0123456789ab",
                "text": "Book travel.",
                "created_at": "2026-09-01T09:00:00+00:00",
                "last_activated_at": "2026-09-01T09:00:00+00:00",
                "active": True,
            }
        ],
        "available": True,
    }
    _inject(
        monkeypatch, FakeClient(documents={"documents/goal/versions": payload})
    )

    assert _get("/api/goal/versions").json() == payload


def test_goal_versions_that_cannot_be_read_are_reported(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())

    body = _get("/api/goal/versions").json()
    assert body["available"] is False
    assert body["versions"] == []
    assert body["reason"]


def test_memories_are_relayed_from_the_agent(monkeypatch) -> None:
    payload = {
        "memories": [
            {
                "id": "abc",
                "date": "2026-09-01",
                "source": "run",
                "text": "A rule.",
            }
        ],
        "available": True,
        "uri": "gs://b/memories/",
    }
    _inject(
        monkeypatch, FakeClient(documents={"documents/memories/list": payload})
    )

    assert _get("/api/memories").json() == payload


def test_deleting_a_memory_forwards_the_id(monkeypatch) -> None:
    fake = FakeClient(
        documents={"documents/memories/delete": {"deleted": True}}
    )
    _inject(monkeypatch, fake)

    assert _delete("/api/memories/abc123").json() == {"deleted": True}
    assert fake.args_for("documents/memories/delete") == {"memory_id": "abc123"}


def test_deleting_an_unknown_memory_is_a_404(monkeypatch) -> None:
    fake = FakeClient(
        documents={
            "documents/memories/delete": {"error": "No memory with id 'x'."}
        }
    )
    _inject(monkeypatch, fake)

    assert _delete("/api/memories/x").status_code == 404


def test_a_memories_read_that_fails_is_not_an_empty_list(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())

    body = _get("/api/memories").json()
    assert body["available"] is False
    assert body["memories"] == []


# --------------------------------------------------------------------------- #
# Ambient health                                                               #
# --------------------------------------------------------------------------- #


def test_health_is_relayed_from_the_agent(monkeypatch) -> None:
    payload = {
        "verdict": "watching",
        "reason": "Sweeps arriving.",
        "open_findings": 0,
    }
    _inject(monkeypatch, FakeClient(health=payload))

    assert _get("/api/health").json() == payload


def test_an_unreachable_health_check_is_an_error_not_a_verdict(
    monkeypatch,
) -> None:
    """The dashboard draws "Health unavailable" for an `error`. A verdict here
    would be the badge asserting the loop is fine because we could not look."""
    _inject(monkeypatch, BoomClient())

    body = _get("/api/health").json()
    assert "error" in body
    assert "verdict" not in body


def test_an_empty_health_payload_is_reported_too(monkeypatch) -> None:
    _inject(monkeypatch, FakeClient(health={}))
    assert "error" in _get("/api/health").json()


# --------------------------------------------------------------------------- #
# GET /api/source -- the surface nothing publishes yet                          #
# --------------------------------------------------------------------------- #


def test_the_source_card_is_told_why_it_is_empty(monkeypatch) -> None:
    """The source configuration card renders `reason` verbatim in amber, so the
    agent's wording is the UI copy and has to survive the relay unchanged."""
    payload = {
        "available": False,
        "reason": "No source snapshot has been published.",
    }
    _inject(monkeypatch, FakeClient(unpublished={"source": payload}))

    assert _get("/api/source").json() == payload


def test_an_unreachable_source_read_is_still_an_unavailable_card(
    monkeypatch,
) -> None:
    """Not an `error`: the card asks whether findings can cite code, and a read
    that failed and a snapshot that was never published are both "no"."""
    _inject(monkeypatch, BoomClient())

    body = _get("/api/source").json()
    assert body["available"] is False
    assert body["reason"]


# --------------------------------------------------------------------------- #
# GET /api/investigations/{investigation}/trajectories/{trajectory}           #
# --------------------------------------------------------------------------- #


def test_a_trajectory_bundle_is_relayed(monkeypatch) -> None:
    payload = {
        "trajectory_bundle": {
            "trajectory_id": "case-1",
            "status": "ingested",
            "turns": [],
        }
    }
    _inject(monkeypatch, FakeClient(trajectory_bundle=payload))

    assert (
        _get("/api/investigations/run-1/trajectories/case-1").json() == payload
    )


def test_the_trajectory_bundle_route_forwards_both_ids(monkeypatch) -> None:
    """An occurrence's `evidence_trajectory_ids` are projected from `trajectory_ids`,
    so no lookup stands between the URL and the trajectory id."""
    client = FakeClient(trajectory_bundle={"trajectory_bundle": {}})
    _inject(monkeypatch, client)

    _get("/api/investigations/run-42/trajectories/case-7")

    assert client.args_for("trajectories/bundle") == {
        "trajectory_id": "case-7",
        "investigation_id": "run-42",
        "include_findings": True,
    }


def test_the_bundle_route_asks_for_findings(monkeypatch) -> None:
    """The page shows the findings beside the transcript, so it gets them with
    the trajectory instead of walking the insights of the investigation."""
    findings = [
        {
            "insight_id": "ins-1",
            "insight_label": "files a wrong category",
            "occurrence_id": "occ-1",
            "investigation_id": "run-42",
            "created_at": "2026-12-04T12:00:31+00:00",
            "expected_behavior": "use an accepted category",
            "actual_behavior": "filed under 'misc'",
            "agent_id": "expense_agent",
        }
    ]
    client = FakeClient(
        trajectory_bundle={
            "trajectory_bundle": {
                "trajectory_id": "case-7",
                "findings": findings,
            }
        }
    )
    _inject(monkeypatch, client)

    body = _get("/api/investigations/run-42/trajectories/case-7").json()

    assert client.args_for("trajectories/bundle")["include_findings"] is True
    assert body["trajectory_bundle"]["findings"] == findings
    parsed = ui_schemas.TrajectoryBundleResponse.model_validate(body)
    assert parsed.trajectory_bundle.findings[0].insight_id == "ins-1"


def test_an_unreachable_trajectory_bundle_read_is_an_error(monkeypatch) -> None:
    """Unlike the source card, an empty conversation here is a claim about what
    the agent did. A failed read has to say it failed."""
    _inject(monkeypatch, BoomClient())

    assert (
        "error" in _get("/api/investigations/run-1/trajectories/case-1").json()
    )


def test_an_empty_trajectory_bundle_payload_is_reported_too(
    monkeypatch,
) -> None:
    _inject(monkeypatch, FakeClient(trajectory_bundle={}))

    # Shown on the trajectory page, so it says "trajectory".
    assert _get("/api/investigations/run-1/trajectories/case-1").json() == {
        "error": "No trajectory with ID case-1 exists in this investigation."
    }


# --------------------------------------------------------------------------- #
# POST /api/insights/{id}/dismiss and /merge                                   #
# --------------------------------------------------------------------------- #


def test_dismiss_forwards_the_id_and_answers_the_one_key_the_client_reads(
    monkeypatch,
) -> None:
    fake = FakeClient()
    _inject(monkeypatch, fake)

    r = _post("/api/insights/ins-1/dismiss")

    assert r.status_code == 200
    assert r.json() == {"dismissed": True}
    assert fake.args_for("insights/dismiss") == {"insight_id": "ins-1"}


def test_dismiss_sends_no_body_at_all(monkeypatch) -> None:
    """The vendored client posts without one -- not an empty object -- so a route
    that read the body would 422 every Dismiss click."""
    _inject(monkeypatch, FakeClient())

    assert _post("/api/insights/ins-1/dismiss").status_code == 200


def test_dismissing_an_unknown_insight_is_a_404(monkeypatch) -> None:
    _inject(
        monkeypatch,
        FakeClient(
            insight_actions={"insights/dismiss": {"error": "No insight found."}}
        ),
    )

    r = _post("/api/insights/nope/dismiss")

    assert r.status_code == 404
    assert "No insight found." in r.json()["error"]


def test_dismiss_degrades_when_the_agent_is_unreachable(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())

    r = _post("/api/insights/ins-1/dismiss")

    assert r.status_code == 502
    assert r.json()["error"] == "The request to AQuA failed."


@pytest.mark.parametrize(
    ("method", "path", "payload"),
    [
        ("POST", "/api/insights/ins-1/merge", [1, 2]),
        ("POST", "/api/insights/ins-1/merge", {"target_insight_id": 5}),
        ("PUT", "/api/goal", [1, 2]),
        ("PUT", "/api/goal", {}),
        ("PUT", "/api/goal", {"goal": 5}),
    ],
)
def test_mutation_routes_reject_malformed_json_bodies_with_400(
    monkeypatch, method: str, path: str, payload: Any
) -> None:
    fake = FakeClient()
    _inject(monkeypatch, fake)

    resp = (
        _post(path, json=payload)
        if method == "POST"
        else _put(path, json=payload)
    )

    assert resp.status_code == 400
    assert resp.json()["error"]
    assert fake.calls == []


def test_merge_forwards_the_path_id_and_the_target_from_the_body(
    monkeypatch,
) -> None:
    fake = FakeClient()
    _inject(monkeypatch, fake)

    r = _post("/api/insights/ins-1/merge", json={"target_insight_id": "ins-2"})

    assert r.status_code == 200
    assert r.json() == {"merged": True}
    assert fake.args_for("insights/merge") == {
        "insight_id": "ins-1",
        "target_insight_id": "ins-2",
    }


def test_merge_without_a_target_never_reaches_the_agent(monkeypatch) -> None:
    fake = FakeClient()
    _inject(monkeypatch, fake)

    r = _post("/api/insights/ins-1/merge", json={})

    assert r.status_code == 400
    assert fake.calls == []


def test_a_refused_merge_reads_as_the_callers_mistake(monkeypatch) -> None:
    """Both refusals are about which insights were named, so 400 rather than
    502: nothing here failed."""
    _inject(
        monkeypatch,
        FakeClient(
            insight_actions={
                "insights/merge": {"error": "target is a duplicate"}
            }
        ),
    )

    r = _post("/api/insights/ins-1/merge", json={"target_insight_id": "ins-2"})

    assert r.status_code == 400
    assert "target is a duplicate" in r.json()["error"]


# --------------------------------------------------------------------------- #
# An engine with no agent on it                                                #
# --------------------------------------------------------------------------- #


class PlaceholderClient:
    """Stub standing in for the engine before `agents-cli deploy` has run.

    Terraform creates the Agent Runtime agent with a hello-world placeholder
    image, which answers the command routes with a body that is not JSON; the
    client's `r.json()` raises exactly this.
    """

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        raise json.JSONDecodeError("Expecting value", "", 0)


class UnavailableClient:
    """Stub standing in for the platform mid-revision-swap."""

    def __init__(self, status_code: int) -> None:
        self.status_code = status_code

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        request = httpx.Request(
            "POST", "http://engine/api/investigations/daily"
        )
        response = httpx.Response(self.status_code, request=request)
        raise httpx.HTTPStatusError(
            "upstream", request=request, response=response
        )


def test_a_placeholder_engine_is_reported_as_a_deployment_not_a_parser_error(
    monkeypatch,
) -> None:
    """`JSONDecodeError: Expecting value: line 1 column 1 (char 0)` names the
    parser rather than the situation, and reads as a broken deployment where
    the truth is an unfinished one."""
    _inject(monkeypatch, PlaceholderClient())

    body = _get("/api/daily").json()

    assert body["days"] == []
    assert body["error"] == NOT_DEPLOYED
    assert "JSONDecodeError" not in body["error"]


def test_every_panel_says_the_same_thing_about_it(monkeypatch) -> None:
    """The dashboard draws these side by side, so one window of the same cause
    must not read as several unrelated failures."""
    _inject(monkeypatch, PlaceholderClient())

    assert _get("/api/config").json()["error"] == NOT_DEPLOYED
    assert _get("/api/health").json()["error"] == NOT_DEPLOYED
    assert _get("/api/stats").json()["error"] == NOT_DEPLOYED
    assert _get("/api/investigations").json()["error"] == NOT_DEPLOYED
    assert _get("/api/insights").json()["error"] == NOT_DEPLOYED
    assert _get("/api/source").json()["reason"] == NOT_DEPLOYED
    assert _get("/api/goal").json()["reason"] == NOT_DEPLOYED
    assert _get("/api/memories").json()["reason"] == NOT_DEPLOYED


def test_a_gateway_status_while_a_revision_swaps_reads_the_same_way(
    monkeypatch,
) -> None:
    """Nothing is serving the routes yet, which is the one thing the reader
    needs to know -- whether the platform says so with an empty body or with a
    gateway status."""
    for status in (502, 503, 504):
        _inject(monkeypatch, UnavailableClient(status))

        assert _get("/api/daily").json()["error"] == NOT_DEPLOYED


def test_a_404_is_reported_as_status_without_leaking_url(monkeypatch) -> None:
    """The agent's own FastAPI answers 404 for a route it does not carry. That
    is a version skew between this image and the engine's, so it must not be
    reported as a rollout, nor leak the internal upstream URL."""
    _inject(monkeypatch, UnavailableClient(404))

    error = _get("/api/daily").json()["error"]

    assert error == "AQuA returned HTTP 404."
    assert "http://engine" not in error
    assert "HTTPStatusError" not in error
    assert error != NOT_DEPLOYED


def test_an_ordinary_backend_failure_is_sanitized(monkeypatch) -> None:
    _inject(monkeypatch, BoomClient())

    error = _get("/api/daily").json()["error"]
    assert error == "The request to AQuA failed."
    assert "RuntimeError" not in error
    assert "backend exploded" not in error


def test_the_message_is_the_one_the_dashboard_draws_amber() -> None:
    """Pins the wording to `NOT_DEPLOYED_RE` in `ui/web/src/app/lib/failure.ts`.

    The dashboard tells an unfinished deployment from a broken one by matching
    this text, and shows the first sentence alone where a pane has no room for
    the rest. Reworded here, the banner silently goes back to red.
    """
    assert "is not serving its API yet" in NOT_DEPLOYED
    first, _, rest = NOT_DEPLOYED.partition(". ")
    assert first.endswith("yet") and rest


def test_list_insights_forwards_the_search_text(monkeypatch) -> None:
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)

    r = _get("/api/insights?q=%20employee%20id%20")

    assert r.status_code == 200
    assert fake.args_for("insights/list")["query"] == "employee id"


def test_list_insights_sends_no_blank_search(monkeypatch) -> None:
    fake = FakeClient(insights=_INSIGHTS)
    _inject(monkeypatch, fake)

    _get("/api/insights?q=%20%20")

    assert "query" not in fake.args_for("insights/list")


# --------------------------------------------------------------------------- #
# GET /api/unseen-insights                                                     #
# --------------------------------------------------------------------------- #


def test_unseen_insights_forwards_the_pairs_and_answers_the_counts(
    monkeypatch,
) -> None:
    fake = FakeClient(
        insight_actions={
            "insights/unseen": {"unseen_insights": {"aaa11111": 2, "ccc3": 0}}
        }
    )
    _inject(monkeypatch, fake)

    body = _get(
        "/api/unseen-insights?pairs=aaa11111:bbb22222,ccc3:aaa11111"
        "&agent_key=poem_agent"
    ).json()

    assert body == {"unseen_insights": {"aaa11111": 2, "ccc3": 0}}
    assert fake.args_for("insights/unseen") == {
        "agent_key": "poem_agent",
        "pairs": [["aaa11111", "bbb22222"], ["ccc3", "aaa11111"]],
    }


def test_unseen_insights_leaves_out_a_pair_that_is_not_two_ids(
    monkeypatch,
) -> None:
    fake = FakeClient()
    _inject(monkeypatch, fake)

    assert _get("/api/unseen-insights?pairs=a:b:c,alone,:x,ok:fine").json() == {
        "unseen_insights": {}
    }
    assert fake.args_for("insights/unseen") == {"pairs": [["ok", "fine"]]}


def test_unseen_insights_without_a_pair_asks_the_agent_nothing(
    monkeypatch,
) -> None:
    fake = FakeClient()
    _inject(monkeypatch, fake)

    assert _get("/api/unseen-insights").json() == {"unseen_insights": {}}
    assert _get("/api/unseen-insights?pairs=,").json() == {
        "unseen_insights": {}
    }
    assert fake.calls == []


def test_unseen_insights_degrades_and_forwards_a_tool_error(
    monkeypatch,
) -> None:
    _inject(monkeypatch, BoomClient())
    assert _get("/api/unseen-insights?pairs=a:b").json() == {
        "unseen_insights": {},
        # The text of the exception stays in the log.
        "error": "The request to AQuA failed.",
    }

    fake = FakeClient(
        insight_actions={"insights/unseen": {"error": "too many pairs: 201"}}
    )
    _inject(monkeypatch, fake)
    assert _get("/api/unseen-insights?pairs=a:b").json() == {
        "unseen_insights": {},
        "error": "too many pairs: 201",
    }


class _SilentClient:
    """Stub whose ``post_command()`` answers with no content."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> None:
        return None


@pytest.mark.parametrize(
    ("method", "path", "body"),
    [
        ("POST", "/api/insights/ins-1/dismiss", None),
        ("POST", "/api/insights/ins-1/merge", {"target_insight_id": "ins-2"}),
        ("PUT", "/api/goal", {"goal": "New goal."}),
        ("DELETE", "/api/memories/abc123", None),
    ],
)
def test_a_write_the_backend_answers_with_nothing_is_a_502(
    monkeypatch, method: str, path: str, body: dict[str, Any] | None
) -> None:
    """An answer with no content is a 502 with the error envelope, as for
    every other write, and not an unhandled 500."""
    _inject(monkeypatch, _SilentClient())

    response = asyncio.run(_request(method, path, json=body))

    assert response.status_code == 502
    assert response.json() == {"error": "AQuA did not confirm the change."}


def test_a_negative_page_or_page_size_is_not_forwarded(monkeypatch) -> None:
    fake = FakeClient(insights={"insights": []})
    _inject(monkeypatch, fake)

    assert _get("/api/insights?page=-5&pageSize=-1").status_code == 200

    sent = fake.args_for("insights/list")
    assert "page" not in sent
    assert "page_size" not in sent
