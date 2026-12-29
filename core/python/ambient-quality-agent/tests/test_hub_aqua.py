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

"""Tests for the Agent Command Center hook script, `extension/hub_aqua.py`.

Covers the `bindings`, `panels`, and `actions` hooks, engine and token
resolution, HTTP transport hardening, deadline enforcement, and the extension
manifest contract.
"""

from __future__ import annotations

import email.message
import io
import json
import os
import socket
import subprocess
import sys
import threading
import time
import tomllib
from collections.abc import Mapping
from pathlib import Path
from typing import Any

import hub_aqua
import pytest
import yaml

REPO_ROOT = Path(__file__).resolve().parent.parent
MANIFEST = REPO_ROOT / "agents-cli-extension.yaml"
UV_LOCK = REPO_ROOT / "uv.lock"
HOOK = REPO_ROOT / "extension" / "hub_aqua.py"
LOCAL = "http://eng"

AGENT = {
    "agent_key": "td",
    "agent_name": "travel_desk_agent",
    "investigation_schedule": "0 */6 * * *",
    "scheduled_trigger_enabled": True,
    "update_trigger_enabled": False,
}

# An insight about a sub-agent, and one about the observed agent itself.
INSIGHT_SUBAGENT = {
    "insight_id": "ins-1",
    "label": "calls file_expense with a bad category",
    "status": "RECURRING",
    "agent_id": "expense_agent",
    "observed_agent_key": "td",
    "trajectory_count": 606,
    "estimated_share": 0.013725637,
    "created_at": "2026-11-03T12:00:00Z",
    "updated_at": "2026-12-03T00:00:00Z",
    "last_investigation_id": "60e11e33",
}
INSIGHT_ROOT = {
    "insight_id": "ins-2",
    "label": "invents an employee id",
    "status": "NEW",
    "agent_id": "td",
    "observed_agent_key": "td",
    "trajectory_count": 23,
    "estimated_share": None,
    "created_at": "2026-12-03T00:00:00Z",
    "updated_at": "2026-12-03T00:00:00Z",
}

INVESTIGATION_DONE = {
    "investigation_id": "adc",
    "status": "done",
    "trigger_type": "scheduled",
    "created_at": "2026-11-27T12:00:23Z",
    "elapsed_seconds": 361.5,
    "window_start": "2026-11-27T06:00:00Z",
    "window_end": "2026-11-27T12:00:00Z",
    "budget_per_metric": 333,
    "counters": {
        "trajectories_evaluated": 326,
        "insights_created": 1,
        "trajectories_scanned": 1283,
        "trajectories_eval_failed": 31,
        "estimated_trajectories_eval_passed": 952,
        "estimated_trajectories_eval_failed": 48,
    },
    "summary": {
        "metrics_by_name": {
            "answers_in_celsius": {
                "passed": 307,
                "failed": 16,
                "errored": 3,
                "ignored": 9,
            }
        }
    },
}
INVESTIGATION_RUNNING = {
    "investigation_id": "run1",
    "status": "running",
    "trigger_type": "scheduled",
    "created_at": "2026-12-03T06:00:37Z",
    "elapsed_seconds": None,
    "counters": {"trajectories_evaluated": 0, "insights_created": 0},
    "progress": {
        "stage": "Multi-turn evaluation",
        "evaluated": 0,
        "total": 333,
    },
}


def extract_route(url: str) -> str:
    """Extract the command route an engine URL names, local or Agent Runtime.

    Args:
        url: Request URL posted by `hub_aqua`.

    Returns:
        The matching command route suffix.
    """
    known = [
        "agents/list",
        "insights/list",
        "insights/get",
        "investigations/stats",
        "investigations/daily",
        "investigations/list",
        "investigations/get",
        "documents/goal/get",
        "documents/goal/versions",
        "documents/memories/list",
        "config",
        "source",
    ]
    path = url.split("?", 1)[0]
    return next(route for route in known if path.endswith(route))


def answer_route(route: str, body: dict[str, Any]) -> dict[str, Any]:
    """Return the canned AQuA answer for one route call.

    Args:
        route: Command route path.
        body: Request payload dictionary.

    Returns:
        The canned JSON response object.

    Raises:
        hub_aqua.HookError: For unknown insight or investigation ids.
    """
    if route == "agents/list":
        return {"agents": [AGENT]}
    if route == "insights/list":
        if body.get("investigation_id"):
            return {"insights": [INSIGHT_SUBAGENT, INSIGHT_ROOT]}
        all_rows = [INSIGHT_SUBAGENT, INSIGHT_ROOT]
        if status := body.get("status"):
            matching = [row for row in all_rows if row["status"] == status]
            return {"insights": matching, "total": len(matching)}
        return {"insights": all_rows, "total": len(all_rows)}
    if route == "insights/get":
        if body.get("investigation_id"):
            counts = {"ins-1": [5, 0], "ins-2": [10]}[body["insight_id"]]
            return {"occurrences": [{"trajectory_count": c} for c in counts]}
        if body.get("insight_id") != "ins-1":
            raise hub_aqua.HookError(
                f"No insight found with id {body.get('insight_id')!r}."
            )
        if body.get("page_token"):
            return {
                "occurrences": [
                    {
                        "created_at": "2026-12-02T00:00:00Z",
                        "trajectory_count": 5,
                    }
                ],
                "next_page_token": None,
            }
        return {
            "insight": INSIGHT_SUBAGENT,
            "occurrences": [
                {
                    "created_at": "2026-12-03T00:00:00Z",
                    "trajectory_count": 4,
                    "examples": [
                        {
                            "trajectory_id": "case-a",
                            "finding": {
                                "expected_behavior": "use an accepted category",
                                "actual_behavior": "used 'Flight'",
                            },
                        },
                        {
                            "trajectory_id": "case-b",
                            "finding": {
                                "expected_behavior": "use an accepted category",
                                "actual_behavior": "used 'Taxi'",
                            },
                        },
                    ],
                    "investigation_trajectories": [
                        {
                            "trajectory_id": "case-a",
                            "source_trace_ids": ["abc123"],
                        },
                        {"trajectory_id": "case-b", "source_trace_ids": []},
                    ],
                }
            ],
            "next_page_token": "p2",
        }
    if route == "investigations/stats":
        return {
            "stats": {
                "investigations": 28,
                "trajectories_scanned": 11034,
                "trajectories_evaluated": 5819,
                "trajectories_eval_failed": 1066,
                "insights_created": 6,
                "clusters_created": 99,
            }
        }
    if route == "investigations/daily":
        return {
            "days": [
                {
                    "day": "2026-11-26",
                    "trajectories_evaluated": 653,
                    "trajectories_eval_failed": 48,
                    "clusters_created": 7,
                }
            ]
        }
    if route == "investigations/list":
        return {"investigations": [INVESTIGATION_DONE, INVESTIGATION_RUNNING]}
    if route == "investigations/get":
        if body.get("investigation_id") == "adc":
            return dict(INVESTIGATION_DONE)
        raise hub_aqua.HookError(
            f"No investigation found with id {body.get('investigation_id')!r}."
        )
    if route == "documents/goal/get":
        return {
            "goal": "Book travel and file expenses.",
            "version": "a04e0",
            "available": True,
        }
    if route == "documents/goal/versions":
        return {
            "versions": [
                {
                    "version": "a04e0",
                    "created_at": "2026-12-03T11:12:22Z",
                    "active": True,
                }
            ]
        }
    if route == "documents/memories/list":
        return {
            "memories": [
                {
                    "id": "m1",
                    "text": "Categories are case-sensitive.",
                    "created_at": "2026-12-01T11:12:22Z",
                }
            ]
        }
    if route == "config":
        return {
            "config": {
                "telemetry_ingestion_source": "big_query",
                "observed_project_id": "",
                "project_id": "mock-aqa-project",
                "telemetry_dataset": "agent_analytics",
                "telemetry_table": "agent_events",
                "telemetry_location": "us-central1",
                "investigation_selector_sql": "",
                "multi_turn_metrics": ["task_success", "tool_use_quality"],
                "single_turn_metrics": [],
                "data_lookback_window": 7,
                "data_evaluation_cap": 1000,
                "data_sampling": "weighted",
                "review_model": {"model": "gemini-review"},
                "insights_model": {"model": "gemini-insights"},
            }
        }
    if route == "source":
        return {
            "available": True,
            "revision": "16",
            "created_at": "2026-12-01T12:53:57Z",
            "file_count": 186,
            "total_bytes": 3010644,
        }
    raise AssertionError(f"unexpected route {route!r}")


@pytest.fixture
def engine(monkeypatch):
    """Answer every route from the canned dataset over a local engine."""

    def fetch_json(method, url, body=None, token=None, timeout=None):
        return answer_route(extract_route(url), dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    return {"AGENT_ADK_BASE_URL": LOCAL}


def _build_subprocess_env(
    extra: Mapping[str, str] | None = None,
) -> dict[str, str]:
    """Build a minimal subprocess environment preserving library loader paths.

    Preserves `LD_LIBRARY_PATH` and `DYLD_LIBRARY_PATH` from the parent process
    when set, while keeping `PYTHON*`, `HOME`, `ACC_*`, and `AGENT_*` isolated
    unless explicitly passed in `extra`.

    Args:
        extra: Additional environment variables to merge into the environment.

    Returns:
        A minimal environment mapping suitable for `subprocess.run`.
    """
    env = {"PATH": "/usr/bin:/bin"}
    for key in ("LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH"):
        if value := os.environ.get(key):
            env[key] = value
    if extra:
        env.update(extra)
    return env


def build_transport() -> hub_aqua.Transport:
    """Build a local transport for calling view builders directly.

    Returns:
        An unauthenticated `Transport` pointing at `LOCAL`.
    """
    local_engine = hub_aqua.Engine(
        LOCAL,
        needs_auth=False,
        attach_command=f"AGENT_ADK_BASE_URL={LOCAL} agents-cli aqua attach",
    )
    return hub_aqua.Transport(local_engine, {}, hub_aqua.Deadline())


def run_hook(argv, environ, capsys) -> Any:
    """Run `hub_aqua.main` and return the parsed JSON stdout document.

    Args:
        argv: CLI arguments after the script name.
        environ: Process environment mapping.
        capsys: Pytest stdout/stderr capture fixture.

    Returns:
        The decoded JSON document printed to stdout.
    """
    code = hub_aqua.main(argv, environ=environ)
    assert code == 0
    out = capsys.readouterr().out
    return json.loads(out)


# --- internal view builders -------------------------------------------------


def test_insights_view_maps_counts_and_rows(engine):
    doc = hub_aqua.build_insights_view(build_transport(), AGENT)
    assert doc["counts"] == {"NEW": 1, "RECURRING": 1, "RESOLVED": 0}
    # Sorted by status priority (NEW before RECURRING) then impact.
    first, second = doc["insights"]
    assert first["insight_id"] == "ins-2"
    assert first["subagent"] is None
    assert first["estimated_share"] is None
    # `title` is the AQuA `label`; `subagent` is `agent_id`, or null for the agent itself.
    assert second["insight_id"] == "ins-1"
    assert second["title"] == "calls file_expense with a bad category"
    assert second["subagent"] == "expense_agent"
    assert second["estimated_share"] == 0.0137
    assert second["created_at"] == "2026-11-03T12:00:00Z"


def test_insight_detail_sums_days_and_maps_examples(engine):
    doc = hub_aqua.build_insight_detail(
        build_transport(), {"agent_key": "td"}, "ins-1", "travel_desk_agent"
    )
    # The chart sums trajectory counts per day across the paged occurrences.
    assert doc["days"] == [
        {"day": "2026-12-02", "trajectory_count": 5},
        {"day": "2026-12-03", "trajectory_count": 4},
    ]
    # `trace_id` is the first source trace id, or null when there is none.
    assert [e["trace_id"] for e in doc["examples"]] == ["abc123", None]
    assert doc["examples"][0]["actual_behavior"] == "used 'Flight'"


def test_investigations_view_maps_stats_days_and_rows(engine):
    doc = hub_aqua.build_investigations_view(build_transport(), AGENT)
    assert doc["schedule"] == {
        "scheduled_trigger_enabled": True,
        "investigation_schedule": "0 */6 * * *",
        "update_trigger_enabled": False,
    }
    # The stats and day rows keep only the contract's fields.
    assert set(doc["stats"]) == {
        "investigations",
        "trajectories_scanned",
        "trajectories_evaluated",
        "trajectories_eval_failed",
        "insights_created",
    }
    assert set(doc["days"][0]) == {
        "day",
        "trajectories_evaluated",
        "trajectories_eval_failed",
    }
    # Newest first; the running one carries progress, the done one a pass rate.
    assert [i["investigation_id"] for i in doc["investigations"]] == [
        "run1",
        "adc",
    ]
    running, done = doc["investigations"]
    assert running["progress"]["total"] == 333
    assert running["pass_rate"] is None and running["duration_seconds"] is None
    assert done["pass_rate"] == 0.952
    assert done["duration_seconds"] == 362


def test_investigation_detail_maps_metrics_and_insight_counts(engine):
    doc = hub_aqua.build_investigation_detail(
        build_transport(), {"agent_key": "td"}, "adc", "travel_desk_agent"
    )
    inv = doc["investigation"]
    assert inv["window_start"] == "2026-11-27T06:00:00Z"
    assert inv["budget_per_metric"] == 333
    assert inv["trajectories_scanned"] == 1283
    # Metrics keep only name/passed/failed/errored.
    assert doc["metrics"] == [
        {
            "name": "answers_in_celsius",
            "passed": 307,
            "failed": 16,
            "errored": 3,
        }
    ]
    # `trajectory_count` is the count in this investigation, highest count first.
    assert [
        (i["insight_id"], i["trajectory_count"]) for i in doc["insights"]
    ] == [
        ("ins-2", 10),
        ("ins-1", 5),
    ]


def test_settings_view_maps_goal_schedule_and_sections(engine):
    doc = hub_aqua.build_settings_view(build_transport(), AGENT)
    assert doc["goal"]["version"] == "a04e0"
    assert doc["goal"]["created_at"] == "2026-12-03T11:12:22Z"
    assert doc["memories"][0]["id"] == "m1"
    assert "goal_versions" not in doc
    telemetry = {s["title"]: s for s in doc["sections"]}["Telemetry"]
    items = {i["label"]: i["value"] for i in telemetry["items"]}
    assert items["Source"] == "BigQuery"
    assert items["Table"] == "mock-aqa-project.agent_analytics.agent_events"
    deployment = {s["title"]: s for s in doc["sections"]}["Deployment"]
    labels = {i["label"]: i["value"] for i in deployment["items"]}
    assert labels["Review limit"] == "1,000 trajectories for each investigation"
    assert labels["Source code"].startswith(
        "Revision 16, published 2026-12-01."
    )


def test_settings_with_no_goal_omits_version_and_created_at(monkeypatch):
    # The real engine answers an agent with no goal, no versions and an
    # id-less memory; `goal` carries only `text`, and the memory is dropped.
    empty = {
        "documents/goal/get": {
            "goal": None,
            "available": True,
            "version": None,
        },
        "documents/goal/versions": {"versions": None},
        "documents/memories/list": {"memories": [{"text": "no id here"}]},
        "config": {"config": {"telemetry_ingestion_source": "big_query"}},
        "source": {"available": False},
        "agents/list": {"agents": [AGENT]},
    }

    def fetch_json(method, url, body=None, token=None, timeout=None):
        return empty[extract_route(url)]

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = hub_aqua.build_settings_view(build_transport(), AGENT)
    assert doc["goal"] == {"text": ""}
    assert "goal_versions" not in doc
    assert doc["memories"] == []


# --- panels hook ------------------------------------------------------------


def test_panels_list_returns_three_agent_panels(engine, capsys):
    doc = run_hook(
        ["panels", "--agent", "travel_desk_agent", "--json"], engine, capsys
    )
    assert [panel["id"] for panel in doc] == [
        "insights",
        "investigations",
        "quality-settings",
    ]
    for panel in doc:
        assert panel["placement"] == {"mode": "agent", "group": "evaluate"}


@pytest.mark.parametrize(
    (
        "panel_id",
        "expected_title",
        "expected_blocks",
        "expected_row_count",
        "expected_link_items",
    ),
    [
        (
            "insights",
            "Insights",
            [("scorecards", None), ("table", "Insights")],
            2,
            ["ins-2", "ins-1"],
        ),
        (
            "investigations",
            "Investigations",
            [
                ("notice", "Schedule"),
                ("scorecards", None),
                ("table", "Investigations"),
            ],
            2,
            ["run1", "adc"],
        ),
        (
            "quality-settings",
            "Settings",
            [
                ("kv", "Goal"),
                ("kv", "Schedule"),
                ("table", "Memory"),
                ("kv", "Telemetry"),
                ("kv", "Deployment"),
            ],
            1,
            None,
        ),
    ],
)
def test_panels_renders_each_panel(
    engine,
    capsys,
    panel_id,
    expected_title,
    expected_blocks,
    expected_row_count,
    expected_link_items,
):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            panel_id,
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc["id"] == panel_id
    assert doc["title"] == expected_title
    assert [
        (block["type"], block.get("title")) for block in doc["blocks"]
    ] == expected_blocks
    table = next(b for b in doc["blocks"] if b["type"] == "table")
    assert len(table["rows"]) == expected_row_count
    if expected_link_items is not None:
        assert [link["item"] for link in table["row_links"]] == (
            expected_link_items
        )
    else:
        assert "row_links" not in table


def test_panels_renders_insight_item(engine, capsys):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--item",
            "ins-1",
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc["id"] == "insights"
    assert doc["title"] == INSIGHT_SUBAGENT["label"]
    assert doc["blocks"][0]["type"] == "scorecards"


def test_panels_renders_investigation_item(engine, capsys):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "investigations",
            "--item",
            "adc",
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc["id"] == "investigations"
    assert doc["title"] == "Investigation 2026-11-27 12:00"
    assert doc["blocks"][0]["type"] == "scorecards"


def test_panels_unknown_panel_returns_empty_object(engine, capsys):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "unknown-panel",
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc == {}


@pytest.mark.parametrize("panel_id", ["insights", "investigations"])
def test_panels_unknown_item_returns_empty_object(engine, capsys, panel_id):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            panel_id,
            "--item",
            "missing",
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc == {}


def test_panels_quality_settings_with_item_returns_empty_object(engine, capsys):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "quality-settings",
            "--item",
            "any-key",
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc == {}


def test_panels_unknown_agent_returns_empty_list_or_object(engine, capsys):
    assert (
        run_hook(["panels", "--agent", "nope", "--json"], engine, capsys) == []
    )
    assert (
        run_hook(
            ["panels", "--agent", "nope", "--panel", "insights", "--json"],
            engine,
            capsys,
        )
        == {}
    )


def test_panels_extension_scope_returns_empty_list_or_object(engine, capsys):
    assert (
        run_hook(["panels", "--scope", "extension", "--json"], engine, capsys)
        == []
    )
    assert (
        run_hook(
            [
                "panels",
                "--scope",
                "extension",
                "--panel",
                "insights",
                "--json",
            ],
            engine,
            capsys,
        )
        == {}
    )


@pytest.mark.parametrize(
    "argv",
    [
        ["bindings", "--json"],
        ["panels", "--agent", "travel_desk_agent", "--json"],
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "investigations",
            "--json",
        ],
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "quality-settings",
            "--json",
        ],
        ["actions", "--agent", "travel_desk_agent", "--json"],
        [
            "actions",
            "run",
            "run-investigation",
            "--agent",
            "travel_desk_agent",
            "--json",
        ],
    ],
)
def test_each_hook_resolves_engine_and_lists_agents_once(
    monkeypatch, capsys, argv
):
    resolve_calls = 0
    agents_list_calls = 0
    real_resolve = hub_aqua.resolve_engine

    def resolve_and_count(environ, deadline):
        nonlocal resolve_calls
        resolve_calls += 1
        return real_resolve(environ, deadline)

    def fetch_json(method, url, body=None, token=None, timeout=None):
        nonlocal agents_list_calls
        if url.endswith("/agents/list"):
            agents_list_calls += 1
            return {"agents": [AGENT]}
        if url.endswith("/investigations/schedule"):
            return {"investigation_id": "inv-1", "status": "pending"}
        return answer_route(extract_route(url), dict(body or {}))

    monkeypatch.setattr(hub_aqua, "resolve_engine", resolve_and_count)
    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    run_hook(argv, {"AGENT_ADK_BASE_URL": LOCAL}, capsys)
    assert resolve_calls == 1
    assert agents_list_calls == 1


# --- bindings ---------------------------------------------------------------


def test_bindings_lists_agents_and_the_attach_command(engine, capsys):
    doc = run_hook(["bindings", "--json"], engine, capsys)
    assert doc["schema"] == "extension-bindings/v1"
    assert doc["extension"] == "aqua"
    assert doc["applies_to"] == "binds"
    assert doc["bindings"] == [
        {"agent": "travel_desk_agent", "summary": "Investigated by AQuA"}
    ]
    assert doc["bind"]["title"] == "Attach an agent"
    # A local server is named through AGENT_ADK_BASE_URL.
    assert (
        doc["bind"]["command"]
        == f"AGENT_ADK_BASE_URL={LOCAL} agents-cli aqua attach"
    )


# --- the engine address order -----------------------------------------------


def test_adk_base_url_wins_and_sends_no_token(monkeypatch, capsys):
    seen = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        seen.append((url, token))
        return {"agents": []}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    environ = {
        "AGENT_ADK_BASE_URL": "http://local:9",
        "AGENT_ENGINE_RESOURCE_ID": "projects/p/locations/us-central1/reasoningEngines/1",
        "ACC_ACCESS_TOKEN": "tok",
    }
    hub_aqua.main(["bindings", "--json"], environ=environ)
    assert seen[0] == ("http://local:9/agents/list", None)


def test_engine_resource_builds_the_regional_route_with_a_token(
    monkeypatch, capsys
):
    seen = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        seen.append((url, token))
        return {"agents": []}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    resource = "projects/p/locations/us-central1/reasoningEngines/123"
    environ = {
        "AGENT_ENGINE_RESOURCE_ID": resource,
        "ACC_ACCESS_TOKEN": "tok",
    }
    doc = run_hook(["bindings", "--json"], environ, capsys)
    assert seen[0] == (
        "https://us-central1-aiplatform.googleapis.com/reasoningEngines/v1/"
        f"{resource}/api/agents/list",
        "tok",
    )
    assert (
        doc["bind"]["command"]
        == f"agents-cli aqua attach --aqua-resource {resource}"
    )


def test_catalog_is_searched_in_home_project_order(monkeypatch, capsys):
    seen = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        seen.append(url)
        if "storage.googleapis.com" in url:
            if "proj-a-agents-cli" in url:
                raise hub_aqua.HookError("HTTP 404", status=404)
            return {
                "resource": "projects/q/locations/us-east1/reasoningEngines/9"
            }
        return {"agents": []}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    # The team instance sets ACC_PROJECTS (comma-separated home projects).
    environ = {"ACC_PROJECTS": "proj-a,proj-b", "ACC_ACCESS_TOKEN": "tok"}
    hub_aqua.main(["bindings", "--json"], environ=environ)
    assert "proj-a-agents-cli" in seen[0]
    assert "proj-b-agents-cli" in seen[1]
    assert seen[2].startswith(
        "https://us-east1-aiplatform.googleapis.com/reasoningEngines/v1/"
        "projects/q/locations/us-east1/reasoningEngines/9/api/agents/list"
    )


def test_home_projects_order_dedupes(tmp_path, monkeypatch):
    config = tmp_path / "agents-cli"
    config.mkdir()
    (config / "hub.yaml").write_text("projects:\n  - proj-c\n  - proj-d\n")
    environ = {
        "ACC_HOME_PROJECTS": "proj-a, proj-b",
        "ACC_PROJECTS": "proj-b,proj-c",
        "GOOGLE_CLOUD_PROJECT": "proj-c",
        "XDG_CONFIG_HOME": str(tmp_path),
    }
    assert hub_aqua.resolve_home_projects(environ) == [
        "proj-a",
        "proj-b",
        "proj-c",
        "proj-d",
    ]


# --- identity on the team instance ------------------------------------------


def test_team_token_comes_from_the_env_without_gcloud(monkeypatch):
    # On the team image (no gcloud) the token is ACC_ACCESS_TOKEN; gcloud must
    # not be invoked.
    def fail(*args, **kwargs):
        raise AssertionError(
            "gcloud must not be run when ACC_ACCESS_TOKEN is set"
        )

    monkeypatch.setattr(hub_aqua.subprocess, "run", fail)
    assert hub_aqua.resolve_token({"ACC_ACCESS_TOKEN": "tok"}) == "tok"


def test_team_without_a_token_is_an_error_not_a_gcloud_call(monkeypatch):
    monkeypatch.setattr(
        hub_aqua.shutil, "which", lambda _name: pytest.fail("gcloud looked up")
    )
    with pytest.raises(hub_aqua.HookError, match="ACC_ACCESS_TOKEN"):
        hub_aqua.resolve_token({"ACC_HOST": "remote"})


def test_local_without_a_token_or_gcloud_is_an_error(monkeypatch):
    monkeypatch.setattr(hub_aqua.shutil, "which", lambda _name: None)
    with pytest.raises(hub_aqua.HookError):
        hub_aqua.resolve_token({})


# --- the error path ---------------------------------------------------------


def test_http_failure_is_a_reason_on_stderr_and_no_document(
    monkeypatch, capsys
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        raise hub_aqua.HookError("could not reach the engine", status=503)

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "quality-settings",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "could not reach the engine" in captured.err


def test_no_engine_configured_is_an_error(capsys):
    code = hub_aqua.main(
        ["bindings", "--json"], environ={"HOME": "/nonexistent"}
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "no AQuA engine configured" in captured.err


def test_unknown_flags_are_ignored(engine, capsys):
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "quality-settings",
            "--fleet",
            "prod",
            "--target",
            "x",
            "--json",
        ],
        engine,
        capsys,
    )
    assert doc["id"] == "quality-settings"


# --- the manifest -----------------------------------------------------------


def _load_manifest() -> dict[str, Any]:
    """Load the extension manifest YAML from the repository root.

    Returns:
        Parsed manifest dictionary.
    """
    return yaml.safe_load(MANIFEST.read_text(encoding="utf-8"))


def test_manifest_declares_the_hub_hook_commands():
    commands = _load_manifest()["commands"]["add"]
    assert "hub.aqua.quality" not in commands
    for name in (
        "hub.aqua",
        "hub.aqua.actions",
        "hub.aqua.bindings",
        "hub.aqua.panels",
    ):
        assert commands[name]["run"][-1] != "extension/acli_aqua.py"
        assert "extension/hub_aqua.py" in commands[name]["run"]
    # The hook script is standard library only: no `--with` package to install.
    assert "--with" not in commands["hub.aqua"]["run"]
    assert commands["hub.aqua.actions"]["run"][-1] == "actions"
    assert commands["hub.aqua.bindings"]["run"][-1] == "bindings"
    assert commands["hub.aqua.panels"]["run"][-1] == "panels"


def test_manifest_requires_supported_agents_cli_versions():
    spec = _load_manifest()["requires"]["agents_cli"]
    specifiers = pytest.importorskip("packaging.specifiers")
    admitted = specifiers.SpecifierSet(spec, prereleases=True)
    assert "1.13" not in admitted
    assert "1.14" in admitted
    assert "2.0.0a1" in admitted
    assert "2.0.0rc1" in admitted
    assert "2.0.0" not in admitted
    assert "2.1.0" not in admitted


def test_manifest_pins_the_aqua_command_packages_to_uv_lock():
    run = _load_manifest()["commands"]["add"]["aqua"]["run"]
    packages = [run[i + 1] for i, token in enumerate(run) if token == "--with"]
    assert packages, "expected pinned --with packages"
    locked = {
        package["name"]: package["version"]
        for package in tomllib.loads(UV_LOCK.read_text())["package"]
        if "version" in package
    }
    for package in packages:
        name, _, version = package.partition("==")
        assert version, f"{package} is not pinned to a version"
        assert locked.get(name) == version, (
            f"{name}=={version} does not match uv.lock ({locked.get(name)})"
        )


# --- the token must not reach another host ----------------------------------


@pytest.mark.parametrize(
    "resource",
    [
        "projects/p/locations/evil.example#/reasoningEngines/1",
        "projects/p/locations/us-central1@evil.example/reasoningEngines/1",
        "projects/p/locations/us central1/reasoningEngines/1",
        "projects/p/locations/../reasoningEngines/1",
        "projects/../locations/us-central1/reasoningEngines/e",
    ],
)
def test_a_hostile_resource_is_rejected_before_any_request(
    monkeypatch, capsys, resource
):
    calls = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        calls.append(url)
        return {"agents": []}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        ["bindings", "--json"],
        environ={"AGENT_ENGINE_RESOURCE_ID": resource, "ACC_ACCESS_TOKEN": "t"},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert calls == [], "no request may be sent for a hostile resource"


def test_a_well_formed_resource_keeps_the_token_on_the_aiplatform_host():
    resolved = hub_aqua.build_engine_from_resource(
        "projects/p/locations/us-central1/reasoningEngines/123"
    )
    host = hub_aqua.urllib.parse.urlsplit(resolved.route_base).netloc
    assert host == "us-central1-aiplatform.googleapis.com"


def test_a_hostile_catalog_record_keeps_the_token_off_the_engine(
    monkeypatch, capsys
):
    seen = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        seen.append(url)
        if "storage.googleapis.com" in url:
            return {
                "resource": "projects/p/locations/evil.example#/reasoningEngines/1"
            }
        raise AssertionError("the engine must not be called for a bad resource")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        ["bindings", "--json"],
        environ={"ACC_PROJECTS": "proj-a", "ACC_ACCESS_TOKEN": "t"},
    )
    assert code == 1
    # The token went only to the catalog read; the engine was never reached.
    assert all("storage.googleapis.com" in url for url in seen)


def test_a_redirect_carrying_the_token_is_refused():
    handler = hub_aqua._NoRedirectHandler()
    with pytest.raises(hub_aqua.HookError):
        handler.redirect_request(
            None, None, 302, "Found", {}, "https://evil.example/steal"
        )


def test_fetch_json_uses_the_no_redirect_opener_only_with_a_token(monkeypatch):
    used = []

    class FakeResponse:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def read(self, _limit: int = -1):
            return b"{}"

    def record(name):
        def open_it(request, timeout=None):
            used.append(name)
            return FakeResponse()

        return open_it

    monkeypatch.setattr(
        hub_aqua._AUTH_OPENER, "open", record("auth"), raising=False
    )
    monkeypatch.setattr(hub_aqua.urllib.request, "urlopen", record("plain"))
    hub_aqua.fetch_json("GET", "https://x/y", token="t")
    hub_aqua.fetch_json("GET", "https://x/y")
    assert used == ["auth", "plain"]


# --- route error envelopes fail ---------------------------------------------


@pytest.mark.parametrize(
    "panel", ["insights", "investigations", "quality-settings"]
)
def test_a_route_error_envelope_fails_the_hook(monkeypatch, capsys, panel):
    # A route reporting failure as HTTP 200 `{"error": ...}` (no status) must
    # fail the hook, not print empty data. The check lives in fetch_json.
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("agents/list"):
            return {"agents": [AGENT]}
        raise hub_aqua.HookError("the warehouse is down")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        ["panels", "--agent", "travel_desk_agent", "--panel", panel, "--json"],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "the warehouse is down" in captured.err


def test_fetch_json_raises_on_an_error_envelope(monkeypatch):
    class FakeResponse:
        def __init__(self, payload):
            self._payload = payload

        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def read(self, _limit: int = -1):
            return json.dumps(self._payload).encode()

    def urlopen(request, timeout=None):
        return FakeResponse({"days": [], "error": "quota exceeded"})

    monkeypatch.setattr(hub_aqua.urllib.request, "urlopen", urlopen)
    with pytest.raises(hub_aqua.HookError, match="quota exceeded"):
        hub_aqua.fetch_json("POST", "https://x/investigations/daily")


def test_fetch_json_keeps_a_failed_investigation_record(monkeypatch):
    # The same `error` field with an investigation status is a record, not an
    # envelope; fetch_json returns it so its page can open.
    class FakeResponse:
        def __enter__(self):
            return self

        def __exit__(self, *exc):
            return False

        def read(self, _limit: int = -1):
            return json.dumps(
                {"investigation_id": "x", "status": "failed", "error": "429"}
            ).encode()

    monkeypatch.setattr(
        hub_aqua.urllib.request,
        "urlopen",
        lambda request, timeout=None: FakeResponse(),
    )
    answer = hub_aqua.fetch_json("POST", "https://x/investigations/get")
    assert answer["status"] == "failed"
    assert answer["error"] == "429"


# --- a malformed answer gives one line, not a traceback ---------------------


def test_a_malformed_answer_is_one_line_not_a_traceback(monkeypatch, capsys):
    # An answer with no `insight` and no `error`: the lookup error is caught at
    # the top and reported as one line.
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("agents/list"):
            return {"agents": [AGENT]}
        return {"occurrences": []}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--item",
            "ins-1",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "unexpected answer from the engine" in captured.err


# A string where an object was expected raises AttributeError; it must be caught
# like the other malformed answers, not escape as a traceback.
_ATTRIBUTE_ERROR_ANSWERS = {
    "agents_list_of_strings": {"agents": ["travel_desk_agent"]},
    "agents_is_a_string": {"agents": "travel_desk_agent"},
}


@pytest.mark.parametrize("answer", list(_ATTRIBUTE_ERROR_ANSWERS.values()))
def test_an_attribute_error_from_agents_is_one_line(
    monkeypatch, capsys, answer
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        return answer

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "unexpected answer from the engine" in captured.err


def test_an_insights_list_of_strings_is_one_line(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("agents/list"):
            return {"agents": [AGENT]}
        return {"insights": ["not-an-object"], "total": 1}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "unexpected answer from the engine" in captured.err


def test_a_non_object_progress_is_one_line(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("agents/list"):
            return {"agents": [AGENT]}
        if url.endswith("investigations/stats"):
            return {"stats": {"investigations": 1}}
        if url.endswith("investigations/daily"):
            return {"days": []}
        return {
            "investigations": [
                {
                    "investigation_id": "x",
                    "status": "running",
                    "trigger_type": "scheduled",
                    "created_at": "2026-12-03T00:00:00Z",
                    "counters": "not-an-object",
                    "progress": "not-an-object",
                }
            ]
        }

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "investigations",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "unexpected answer from the engine" in captured.err


# --- the hook has a total deadline ------------------------------------------


def test_the_chart_loop_is_bounded(monkeypatch, capsys):
    # An insight whose pages never leave the window must not page forever.
    pages = {"count": 0}

    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("agents/list"):
            return {"agents": [AGENT]}
        pages["count"] += 1
        return {
            "insight": INSIGHT_SUBAGENT,
            "occurrences": [
                {"created_at": "2026-12-03T00:00:00Z", "trajectory_count": 1}
            ],
            "next_page_token": "more",
        }

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--item",
            "ins-1",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert pages["count"] <= hub_aqua.MAX_CHART_PAGES


def test_a_spent_deadline_fails_with_a_clear_reason():
    spent = hub_aqua.Deadline(0)
    with pytest.raises(hub_aqua.TimeoutHookError, match="ran out of time"):
        spent.compute_timeout()


# --- subagent attribution by key or name ------------------------------------


def test_subagent_is_null_when_agent_id_equals_the_agent_name():
    # A deployment key is `<project>__<name>`; agent_id may be the bare name.
    row = {
        "insight_id": "i",
        "label": "x",
        "status": "NEW",
        "agent_id": "travel_desk_agent",
        "observed_agent_key": "proj__travel_desk_agent",
        "trajectory_count": 1,
        "estimated_share": None,
    }
    assert hub_aqua.format_insight(row, "travel_desk_agent")["subagent"] is None
    # A genuine sub-agent is still attributed.
    row["agent_id"] = "expense_agent"
    assert (
        hub_aqua.format_insight(row, "travel_desk_agent")["subagent"]
        == "expense_agent"
    )


# --- notes compare with the true totals -------------------------------------


def test_insights_note_uses_total_not_the_page_length(monkeypatch):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if body and body.get("status") == "RECURRING":
            return {"insights": [INSIGHT_SUBAGENT], "total": 250}
        return {"insights": [], "total": 0}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = hub_aqua.build_insights_view(build_transport(), AGENT)
    assert doc["notes"] == ["Showing the first 1 of 250 insights."]


def test_investigations_note_uses_stats_total(monkeypatch):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("investigations/stats"):
            return {"stats": {"investigations": 120}}
        if url.endswith("investigations/daily"):
            return {"days": []}
        return {"investigations": [INVESTIGATION_DONE]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = hub_aqua.build_investigations_view(build_transport(), AGENT)
    assert doc["notes"] == ["Showing the newest 1 of 120 investigations."]


# --- the hook imports nothing third-party ---------------------------------


def test_the_hook_runs_under_isolated_python():
    # `-I -S` drops site-packages and user paths, so a third-party import in
    # extension/ or src/ambient_quality_shared/ fails here, not only on the
    # team image.
    done = subprocess.run(
        [sys.executable, "-I", "-S", str(HOOK), "bindings"],
        capture_output=True,
        text=True,
        env=_build_subprocess_env(),
        check=False,
    )
    # It exits cleanly to the "no engine configured" error, having imported
    # everything it needs from the standard library alone.
    assert "no AQuA engine configured" in done.stderr
    assert "ModuleNotFoundError" not in done.stderr
    assert "Traceback" not in done.stderr


def test_panels_module_imports_standalone_under_isolated_python():
    extension_dir = str(HOOK.parent)
    code = (
        f"import sys; sys.path.insert(0, {extension_dir!r}); "
        "import hub_aqua_panels; "
        "assert 'insights' in hub_aqua_panels.PANEL_IDS"
    )
    done = subprocess.run(
        [sys.executable, "-I", "-S", "-c", code],
        capture_output=True,
        text=True,
        env=_build_subprocess_env(),
        check=False,
    )
    assert done.returncode == 0, done.stderr
    assert "ModuleNotFoundError" not in done.stderr
    assert "Traceback" not in done.stderr


# --- the same finding is one example row ------------------------------------


def test_examples_drop_a_finding_repeated_across_occurrences(monkeypatch):
    # One trajectory's finding comes back from two occurrences; it is one row.
    # Two different findings of the same trajectory stay as two rows.
    finding_a = {
        "expected_behavior": "use a real id",
        "actual_behavior": "made one up",
    }
    finding_b = {
        "expected_behavior": "call the tool",
        "actual_behavior": "guessed",
    }
    trajectories = [{"trajectory_id": "t1", "source_trace_ids": ["abc123"]}]
    occurrence_one = {
        "created_at": "2026-12-03T00:00:00Z",
        "trajectory_count": 1,
        "investigation_trajectories": trajectories,
        "examples": [
            {"trajectory_id": "t1", "finding": finding_a},
            {"trajectory_id": "t1", "finding": finding_b},
        ],
    }
    occurrence_two = {
        "created_at": "2026-12-02T00:00:00Z",
        "trajectory_count": 1,
        "investigation_trajectories": trajectories,
        "examples": [{"trajectory_id": "t1", "finding": finding_a}],
    }

    def fetch_json(method, url, body=None, token=None, timeout=None):
        return {
            "insight": INSIGHT_SUBAGENT,
            "occurrences": [occurrence_one, occurrence_two],
            "next_page_token": None,
        }

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = hub_aqua.build_insight_detail(
        build_transport(), {"agent_key": "td"}, "ins-1", "travel_desk_agent"
    )
    keys = [
        (e["trajectory_id"], e["expected_behavior"], e["actual_behavior"])
        for e in doc["examples"]
    ]
    assert keys == [
        ("t1", "use a real id", "made one up"),
        ("t1", "call the tool", "guessed"),
    ]


def test_examples_note_counts_rows_after_dedup(monkeypatch):
    # 21 occurrences each repeat the one finding; after dedup there is one row
    # and no cut, so no note.
    finding = {"expected_behavior": "e", "actual_behavior": "a"}
    occurrence = {
        "created_at": "2026-12-03T00:00:00Z",
        "trajectory_count": 1,
        "investigation_trajectories": [
            {"trajectory_id": "t1", "source_trace_ids": []}
        ],
        "examples": [{"trajectory_id": "t1", "finding": finding}],
    }

    def fetch_json(method, url, body=None, token=None, timeout=None):
        return {
            "insight": INSIGHT_SUBAGENT,
            "occurrences": [occurrence] * 21,
            "next_page_token": None,
        }

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = hub_aqua.build_insight_detail(
        build_transport(), {"agent_key": "td"}, "ins-1", "travel_desk_agent"
    )
    assert len(doc["examples"]) == 1
    assert "notes" not in doc


# --- sections carry only data AQuA returns ----------------------------------


def test_sections_omit_items_and_sections_without_a_value():
    # A config with no telemetry and no deployment values: no invented item, no
    # empty section (the schema requires a section to hold at least one item).
    sections = hub_aqua.build_sections({}, {"available": False})
    assert sections == []


def test_sections_drop_a_missing_sampling_without_inventing_unknown():
    config = {
        "telemetry_ingestion_source": "big_query",
        "project_id": "p",
        "telemetry_dataset": "d",
        "telemetry_table": "t",
        "telemetry_location": "us-central1",
        "investigation_selector_sql": "",
        "multi_turn_metrics": ["task_success"],
        "data_lookback_window": 7,
        "data_evaluation_cap": 1000,
        "review_model": {"model": "r"},
        "insights_model": {"model": "i"},
    }
    sections = hub_aqua.build_sections(config, {"available": False})
    labels = {
        item["label"] for section in sections for item in section["items"]
    }
    values = [
        item["value"] for section in sections for item in section["items"]
    ]
    assert "Sampling" not in labels
    assert "Unknown" not in values
    # The honest "Selector: None" for an empty selector still shows.
    assert "Selector" in labels


# --- the hard deadline is a real limit --------------------------------------


def _serve_one_byte_at_a_time(server: socket.socket, stop: threading.Event):
    """Accept a connection and dribble a response one byte at a time.

    Args:
        server: Bound listening TCP socket.
        stop: Event signaling the server loop to stop.
    """
    while not stop.is_set():
        try:
            conn, _ = server.accept()
        except OSError:
            return
        try:
            conn.recv(65536)
            conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 4000\r\n\r\n")
            while not stop.is_set():
                conn.sendall(b"x")
                time.sleep(0.3)
        except OSError:
            pass
        finally:
            conn.close()


def test_a_dribbling_server_is_cut_off_by_the_hard_deadline():
    # A socket timeout bounds one read; a byte every 0.3s resets it forever, so
    # only the hard watchdog ends the hook. Run as a subprocess so os._exit only
    # ends that process.
    server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    server.bind(("127.0.0.1", 0))
    server.listen(4)
    port = server.getsockname()[1]
    stop = threading.Event()
    thread = threading.Thread(
        target=_serve_one_byte_at_a_time, args=(server, stop), daemon=True
    )
    thread.start()
    started = time.monotonic()
    try:
        done = subprocess.run(
            [
                sys.executable,
                str(HOOK),
                "panels",
                "--agent",
                "travel_desk_agent",
                "--panel",
                "insights",
                "--json",
            ],
            capture_output=True,
            text=True,
            env=_build_subprocess_env(
                {
                    "AGENT_ADK_BASE_URL": f"http://127.0.0.1:{port}",
                    "HUB_AQUA_DEADLINE_SECONDS": "2",
                }
            ),
            timeout=15,
            check=False,
        )
    finally:
        stop.set()
        server.close()
    elapsed = time.monotonic() - started
    assert done.returncode != 0
    assert done.stdout == ""
    assert "ran out of time" in done.stderr
    # The watchdog (2 + 1s) ends it well before ACC's 20s; bounded, not hung.
    assert elapsed < 10


# --- the status list is not a stale hand copy -----------------------------


def test_investigation_statuses_match_the_models_enum():
    models = pytest.importorskip(
        "ambient_quality_agent.tools.investigations.models"
    )
    from ambient_quality_shared import models as shared_models

    assert shared_models.InvestigationStatus is models.InvestigationStatus
    assert shared_models.INVESTIGATION_STATUSES == frozenset(
        models.InvestigationStatus
    )


# --- id and value fields are guarded --------------------------------------


def test_settings_drops_ids_that_do_not_fit_the_contract(monkeypatch):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("documents/goal/get"):
            return {"goal": "g", "version": "bad id with spaces"}
        if url.endswith("documents/goal/versions"):
            return {
                "versions": [
                    {
                        "version": "ok1",
                        "created_at": "2026-12-03T00:00:00Z",
                        "active": True,
                    },
                    {"version": "bad id", "created_at": "2026-12-02T00:00:00Z"},
                ]
            }
        if url.endswith("documents/memories/list"):
            return {
                "memories": [
                    {"id": "mem-ok", "text": "t"},
                    {"id": "bad id with spaces", "text": "t"},
                ]
            }
        if url.endswith("config"):
            return {"config": {"telemetry_location": "x" * 900}}
        return {"available": False}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = hub_aqua.build_settings_view(build_transport(), AGENT)
    # A version that is not a valid id is dropped, not emitted.
    assert "version" not in doc["goal"]
    assert "goal_versions" not in doc
    assert [m["id"] for m in doc["memories"]] == ["mem-ok"]
    # An over-long Location value is clipped to the contract limit.
    location = next(
        item["value"]
        for section in doc["sections"]
        for item in section["items"]
        if item["label"] == "Location"
    )
    assert len(location) <= 500


# --- actions hook -----------------------------------------------------------


def test_actions_list_with_memories_matches_contract(monkeypatch, capsys):
    seen: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        seen.append(url)
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        if url.endswith("/documents/memories/list"):
            return {
                "memories": [
                    {
                        "id": "m1",
                        "text": "Categories are case-sensitive.",
                        "created_at": "2026-12-01T11:12:22Z",
                    },
                    {
                        "id": "m2",
                        "text": "Keep answers concise.",
                        "created_at": "2026-12-02T11:12:22Z",
                    },
                ]
            }
        raise AssertionError(f"unexpected url {url!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "--agent",
            "travel_desk_agent",
            "--target",
            "agent_runtime",
            "--fleet",
            "prod",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert len(seen) == 2
    assert seen[0].endswith("/agents/list")
    assert seen[1].endswith("/documents/memories/list")
    assert [entry["id"] for entry in doc] == [
        "set-goal",
        "delete-memory",
        "set-schedule",
        "check-access",
        "run-investigation",
    ]
    for entry in doc:
        assert entry["result"] == "state"
        assert entry["remote"] is True
    by_id = {entry["id"]: entry for entry in doc}
    assert by_id["set-goal"]["params"] == [
        {
            "name": "goal",
            "label": "Goal",
            "required": True,
            "text": True,
            "max_length": 1024,
            "hint": "one line of at most 1,024 characters",
        }
    ]
    assert "multiline" not in by_id["set-goal"]["params"][0]
    assert by_id["delete-memory"]["destructive"] is True
    assert by_id["delete-memory"]["icon"] == "end"
    assert "Delete this memory?" in by_id["delete-memory"]["confirm"]
    assert by_id["delete-memory"]["params"] == [
        {
            "name": "memory_id",
            "label": "Memory",
            "required": True,
            "choices": ["m1", "m2"],
            "labels": {
                "m1": "Categories are case-sensitive.",
                "m2": "Keep answers concise.",
            },
        }
    ]
    assert "icon" not in by_id["check-access"]
    assert "params" not in by_id["check-access"]
    assert by_id["run-investigation"]["icon"] == "start"
    assert by_id["run-investigation"]["primary"] is True
    schedule_params = {p["name"]: p for p in by_id["set-schedule"]["params"]}
    assert schedule_params["scheduled_trigger_enabled"]["choices"] == [
        "true",
        "false",
    ]
    assert schedule_params["scheduled_trigger_enabled"]["labels"] == {
        "true": "On",
        "false": "Off",
    }


@pytest.mark.parametrize(
    "memories_answer",
    [
        {"memories": []},
        hub_aqua.HookError("memories route unavailable"),
    ],
)
def test_actions_list_omits_delete_memory_when_memories_empty_or_failed(
    monkeypatch, capsys, memories_answer
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        if isinstance(memories_answer, Exception):
            raise memories_answer
        return memories_answer

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        ["actions", "--agent", "travel_desk_agent", "--json"],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert [entry["id"] for entry in doc] == [
        "set-goal",
        "set-schedule",
        "check-access",
        "run-investigation",
    ]


def test_actions_list_for_unknown_agent_prints_empty_list(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        ["actions", "--agent", "other_agent", "--json"],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == []


@pytest.mark.parametrize(
    (
        "action_id",
        "extra_args",
        "expected_route",
        "expected_body",
        "answer",
        "expected_msg",
    ),
    [
        (
            "set-goal",
            ["--param=goal=Keep answers concise and key=value"],
            "documents/goal/set",
            {
                "agent_key": "td",
                "goal": "Keep answers concise and key=value",
            },
            {
                "goal": "Keep answers concise and key=value",
                "version": "abc123",
            },
            "Goal saved.",
        ),
        (
            "delete-memory",
            ["--param=memory_id=mem-1"],
            "documents/memories/delete",
            {"agent_key": "td", "memory_id": "mem-1"},
            {"deleted": True},
            "Memory deleted.",
        ),
        (
            "set-schedule",
            [
                "--param=investigation_schedule=0 12 * * *",
                "--param=scheduled_trigger_enabled=false",
            ],
            "agents/attach",
            {
                "agent_key": "td",
                "fields": {
                    "investigation_schedule": "0 12 * * *",
                    "scheduled_trigger_enabled": False,
                },
                "dry_run": False,
            },
            {"written": True},
            "Schedule saved.",
        ),
        (
            "check-access",
            [],
            "agents/attach",
            {"agent_key": "td", "dry_run": True, "check_access": True},
            {
                "access": {
                    "checks": [
                        {"name": "table", "status": "passed"},
                        {"name": "schema", "status": "passed"},
                        {"name": "rows", "status": "passed"},
                    ]
                }
            },
            "All 3 access checks passed.",
        ),
        (
            "run-investigation",
            [],
            "investigations/schedule",
            {"agent_key": "td"},
            {"investigation_id": "inv-1", "status": "pending"},
            "Investigation started.",
        ),
    ],
)
def test_each_action_posts_its_route_and_body(
    monkeypatch,
    capsys,
    action_id,
    extra_args,
    expected_route,
    expected_body,
    answer,
    expected_msg,
):
    sent: list[tuple[str, dict[str, Any]]] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        sent.append((url, dict(body or {})))
        return answer

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            action_id,
            "--agent",
            "travel_desk_agent",
            "--target",
            "agent_runtime",
            *extra_args,
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == {"outcome": "ok", "message": expected_msg}
    assert len(sent) == 1
    assert sent[0][0].endswith(f"/{expected_route}")
    assert sent[0][1] == expected_body


def test_check_access_names_first_failed_checks(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        return {
            "access": {
                "checks": [
                    {"name": "table", "status": "passed"},
                    {"name": "schema", "status": "mismatch"},
                    {"name": "rows", "status": "skipped"},
                    {"name": "payload", "status": "denied"},
                ]
            }
        }

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "check-access",
            "--agent",
            "travel_desk_agent",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc["outcome"] == "ok"
    assert (
        doc["message"]
        == "1 of 4 access checks passed. Skipped: rows. Failed: schema, payload."
    )


@pytest.mark.parametrize(
    ("action_id", "extra_args"),
    [
        ("unknown-action", []),
        ("dismiss-insight", ["--param=insight_id=ins-1"]),
        ("set-goal", []),
        ("set-goal", ["--param=goal=" + "x" * 1025]),
        ("set-goal", ["--param=goal=line 1\nline 2"]),
        ("set-goal", ["--param=goal=bad\x00char"]),
        ("delete-memory", []),
        ("delete-memory", ["--param=memory_id=../escape"]),
        (
            "set-schedule",
            [
                "--param=investigation_schedule=not a cron",
                "--param=scheduled_trigger_enabled=true",
            ],
        ),
        (
            "set-schedule",
            [
                "--param=investigation_schedule=0 12 * * *",
                "--param=scheduled_trigger_enabled=yes",
            ],
        ),
        ("set-goal", ["--param=no_equals_sign"]),
    ],
)
def test_bad_action_or_params_returns_bad_params_with_exit_zero(
    monkeypatch, capsys, action_id, extra_args
):
    called: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        called.append(url)
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "actions",
            "run",
            action_id,
            "--agent",
            "travel_desk_agent",
            *extra_args,
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 0
    assert captured.err == ""
    assert called == []
    doc = json.loads(captured.out)
    assert doc["outcome"] == "bad_params"


def test_action_run_never_leaks_param_values_to_stderr_or_message(
    monkeypatch, capsys
):
    secret = "PRIVATE_GOAL_SECRET_12345"

    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        raise hub_aqua.HookError(f"failed while saving {secret}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            f"--param=goal={secret}",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 0
    assert secret not in captured.err
    assert secret not in captured.out
    doc = json.loads(captured.out)
    assert doc["outcome"] == "failed"


def test_action_run_for_unattached_agent_returns_not_found(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        ["actions", "run", "check-access", "--agent", "missing", "--json"],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc["outcome"] == "not_found"


@pytest.mark.parametrize(
    ("action_id", "extra_args", "error", "expected_outcome"),
    [
        (
            "set-goal",
            ["--param=goal=hi"],
            hub_aqua.HookError("The goal is longer than 8 KiB; shorten it."),
            "bad_params",
        ),
        (
            "delete-memory",
            ["--param=memory_id=m1"],
            hub_aqua.HookError("No memory with id 'm1'."),
            "not_found",
        ),
        (
            "set-schedule",
            [
                "--param=investigation_schedule=0 0 31 2 *",
                "--param=scheduled_trigger_enabled=true",
            ],
            hub_aqua.HookError(
                "investigation_schedule must be a five-field cron expression in "
                "UTC that names a real date, got '0 0 31 2 *'; the default is "
                "'0 12 * * *'"
            ),
            "bad_params",
        ),
        (
            "check-access",
            [],
            hub_aqua.HookError(
                "Refusing to attach td: investigation_selector_sql is refused "
                "(unauthorized_table): SELECT target_id FROM private.secret_tbl"
            ),
            "refused",
        ),
        (
            "set-goal",
            ["--param=goal=hi"],
            hub_aqua.HookError("HTTP 503", status=503),
            "failed",
        ),
        (
            "set-goal",
            ["--param=goal=hi"],
            hub_aqua.HookError("HTTP 400: bad", status=400),
            "failed",
        ),
    ],
)
def test_action_route_refusals_map_to_expected_outcomes(
    monkeypatch, capsys, action_id, extra_args, error, expected_outcome
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        raise error

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "actions",
            "run",
            action_id,
            "--agent",
            "travel_desk_agent",
            *extra_args,
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 0
    assert captured.err == ""
    doc = json.loads(captured.out)
    assert doc["outcome"] == expected_outcome
    # Never echo the user's cron value or stored selector SQL in the message.
    assert "0 0 31 2 *" not in doc["message"]
    assert "private.secret_tbl" not in doc["message"]
    if action_id == "check-access" and expected_outcome == "refused":
        assert (
            doc["message"]
            == "AQuA refuses the stored investigation selector of this agent."
        )


def test_run_investigation_conflict_when_engine_returns_running_record(
    monkeypatch, capsys
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        return {"investigation_id": "inv-existing", "status": "running"}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "run-investigation",
            "--agent",
            "travel_desk_agent",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc["outcome"] == "conflict"


def test_action_run_engine_unreachable_prints_failed_json_not_stderr(
    monkeypatch, capsys
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        raise hub_aqua.TransportHookError(
            "could not reach eng: connection refused"
        )

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "actions",
            "run",
            "check-access",
            "--agent",
            "travel_desk_agent",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 0
    assert captured.err == ""
    doc = json.loads(captured.out)
    assert doc["outcome"] == "failed"
    assert "could not reach" in doc["message"]


def test_action_run_ignores_acc_id_token(monkeypatch, capsys):
    seen_tokens: list[str | None] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        seen_tokens.append(token)
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        return {"access": {"checks": [{"name": "table", "status": "passed"}]}}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    run_hook(
        [
            "actions",
            "run",
            "check-access",
            "--agent",
            "travel_desk_agent",
            "--json",
        ],
        {
            "AGENT_ENGINE_RESOURCE_ID": (
                "projects/p/locations/us-central1/reasoningEngines/1"
            ),
            "ACC_ACCESS_TOKEN": "access-tok",
            "ACC_ID_TOKEN": "id-tok-must-never-be-sent",
        },
        capsys,
    )
    assert seen_tokens == ["access-tok", "access-tok"]


# --- actions error handling and timeout behavior ----------------------------


def _build_http_400(detail: str) -> hub_aqua.urllib.error.HTTPError:
    """Build a synthetic HTTP 400 error with a JSON `detail` payload.

    Args:
        detail: Error detail string to serialize into the response body.

    Returns:
        An `HTTPError` instance with status 400.
    """
    body = json.dumps({"detail": detail}).encode("utf-8")
    return hub_aqua.urllib.error.HTTPError(
        "http://eng/documents/goal/set",
        400,
        "Bad Request",
        hdrs=email.message.Message(),
        fp=io.BytesIO(body),
    )


def test_http_400_unknown_agent_maps_to_not_found(monkeypatch, capsys):
    # Real FastAPI 400 from `_build_route_context` / `effective_config.py:268`.
    http_err = _build_http_400(
        "No agent is attached as 'td', or its attachment cannot be read."
    )

    def urlopen(request, timeout=None):
        if request.full_url.endswith("/agents/list"):

            class Resp:
                def __enter__(self):
                    return self

                def __exit__(self, *a):
                    return False

                def read(self, _limit: int = -1):
                    return json.dumps({"agents": [AGENT]}).encode()

            return Resp()
        raise http_err

    monkeypatch.setattr(hub_aqua.urllib.request, "urlopen", urlopen)
    doc = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            "--param=goal=Keep answers short.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == {
        "outcome": "not_found",
        "message": "The agent is not attached to AQuA.",
    }


def test_http_400_other_detail_maps_to_failed_with_fixed_sentence(
    monkeypatch, capsys
):
    secret_detail = "stored config invalid: private_field=xyz"
    http_err = _build_http_400(secret_detail)

    def urlopen(request, timeout=None):
        if request.full_url.endswith("/agents/list"):

            class Resp:
                def __enter__(self):
                    return self

                def __exit__(self, *a):
                    return False

                def read(self, _limit: int = -1):
                    return json.dumps({"agents": [AGENT]}).encode()

            return Resp()
        raise http_err

    monkeypatch.setattr(hub_aqua.urllib.request, "urlopen", urlopen)
    doc = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            "--param=goal=Keep answers short.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc["outcome"] == "failed"
    assert secret_detail not in doc["message"]


def test_run_investigation_failed_status_does_not_claim_it_did_not_start(
    monkeypatch, capsys
):
    # In sync mode, `investigations/schedule` waits for the whole run and can
    # return `status: "failed"` after it ran and failed.
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        return {
            "investigation_id": "inv-sync-1",
            "status": "failed",
            "error": "evaluator error",
        }

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "run-investigation",
            "--agent",
            "travel_desk_agent",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc["outcome"] == "failed"
    assert "could not start" not in doc["message"].lower()


def test_write_timeout_warns_that_change_may_still_apply(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        raise hub_aqua.TimeoutHookError("timed out contacting eng")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            "--param=goal=Keep answers short.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == {
        "outcome": "failed",
        "message": "AQuA did not answer in time; the change may still apply.",
    }


def test_slow_agents_list_soft_timeout_says_nothing_was_changed(
    monkeypatch, capsys
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        raise hub_aqua.TimeoutHookError("timed out contacting eng")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "delete-memory",
            "--agent",
            "travel_desk_agent",
            "--param=memory_id=m1",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == {
        "outcome": "failed",
        "message": "AQuA did not answer in time; nothing was changed.",
    }


def _serve_fast_list_then_dribble_write(
    server: socket.socket, stop: threading.Event
):
    """Answer `agents/list` immediately, then dribble any write route.

    Args:
        server: Bound listening TCP socket.
        stop: Event signaling the server loop to stop.
    """
    agents_body = json.dumps({"agents": [AGENT]}).encode("utf-8")
    while not stop.is_set():
        try:
            conn, _ = server.accept()
        except OSError:
            return
        try:
            raw = conn.recv(65536)
            first_line = raw.split(b"\r\n", 1)[0]
            if b"/agents/list" in first_line:
                conn.sendall(
                    b"HTTP/1.1 200 OK\r\n"
                    b"Content-Type: application/json\r\n"
                    + f"Content-Length: {len(agents_body)}\r\n\r\n".encode()
                    + agents_body
                )
            else:
                conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 4000\r\n\r\n")
                while not stop.is_set():
                    conn.sendall(b"x")
                    time.sleep(0.3)
        except OSError:
            pass
        finally:
            conn.close()


def test_action_run_watchdog_on_slow_agents_list_says_nothing_was_changed():
    server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    server.bind(("127.0.0.1", 0))
    server.listen(4)
    port = server.getsockname()[1]
    stop = threading.Event()
    thread = threading.Thread(
        target=_serve_one_byte_at_a_time, args=(server, stop), daemon=True
    )
    thread.start()
    try:
        done = subprocess.run(
            [
                sys.executable,
                str(HOOK),
                "actions",
                "run",
                "set-goal",
                "--agent",
                "travel_desk_agent",
                "--param=goal=Keep answers short.",
                "--json",
            ],
            capture_output=True,
            text=True,
            env=_build_subprocess_env(
                {
                    "AGENT_ADK_BASE_URL": f"http://127.0.0.1:{port}",
                    "HUB_AQUA_DEADLINE_SECONDS": "1",
                }
            ),
            timeout=15,
            check=False,
        )
    finally:
        stop.set()
        server.close()
    assert done.returncode == 0
    assert done.stderr == ""
    assert json.loads(done.stdout) == {
        "outcome": "failed",
        "message": "AQuA did not answer in time; nothing was changed.",
    }


def test_action_run_watchdog_on_slow_write_route_says_change_may_still_apply():
    server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    server.bind(("127.0.0.1", 0))
    server.listen(4)
    port = server.getsockname()[1]
    stop = threading.Event()
    thread = threading.Thread(
        target=_serve_fast_list_then_dribble_write,
        args=(server, stop),
        daemon=True,
    )
    thread.start()
    try:
        done = subprocess.run(
            [
                sys.executable,
                str(HOOK),
                "actions",
                "run",
                "set-goal",
                "--agent",
                "travel_desk_agent",
                "--param=goal=Keep answers short.",
                "--json",
            ],
            capture_output=True,
            text=True,
            env=_build_subprocess_env(
                {
                    "AGENT_ADK_BASE_URL": f"http://127.0.0.1:{port}",
                    "HUB_AQUA_DEADLINE_SECONDS": "1",
                }
            ),
            timeout=15,
            check=False,
        )
    finally:
        stop.set()
        server.close()
    assert done.returncode == 0
    assert done.stderr == ""
    assert json.loads(done.stdout) == {
        "outcome": "failed",
        "message": "AQuA did not answer in time; the change may still apply.",
    }


def test_action_run_deadline_leaves_margin_under_45s():
    assert hub_aqua.ACTION_RUN_DEADLINE + hub_aqua.HARD_MARGIN <= 41.0
    assert hub_aqua.ACTION_RUN_REQUEST_TIMEOUT < hub_aqua.ACTION_RUN_DEADLINE


def test_check_access_real_5_check_shape_with_empty_rows():
    # Real cloud_ops shape: 5 checks, `rows` is empty.
    answer = {
        "access": {
            "checks": [
                {"name": "table", "status": "passed", "detail": "ok"},
                {"name": "schema", "status": "passed", "detail": "ok"},
                {
                    "name": "rows",
                    "status": "empty",
                    "detail": "No sessions for travel_desk_agent in the last 7 day(s).",
                },
                {"name": "payload", "status": "passed", "detail": "ok"},
                {"name": "log_view", "status": "passed", "detail": "ok"},
            ]
        }
    }
    msg = hub_aqua.format_access_summary(answer)
    assert msg == "4 of 5 access checks passed. Empty: rows."
    assert len(msg) <= 200


def test_check_access_real_4_check_bigquery_shape_with_skipped_payload():
    # Real big_query shape: 4 checks, `payload` is skipped by design.
    answer = {
        "access": {
            "checks": [
                {"name": "table", "status": "passed", "detail": "ok"},
                {"name": "schema", "status": "passed", "detail": "ok"},
                {"name": "rows", "status": "passed", "detail": "ok"},
                {
                    "name": "payload",
                    "status": "skipped",
                    "detail": (
                        "Ingestion reads this source's content from the table "
                        "itself, so no payload bucket needs to be readable."
                    ),
                },
            ]
        }
    }
    msg = hub_aqua.format_access_summary(answer)
    assert msg == "3 of 4 access checks passed. Skipped: payload."


def test_check_access_payload_lookup_error_reported_as_failed():
    # Real `access_check.py:931` skipped payload when lookup raised an error.
    answer = {
        "access": {
            "checks": [
                {"name": "table", "status": "passed", "detail": "ok"},
                {"name": "schema", "status": "passed", "detail": "ok"},
                {"name": "rows", "status": "passed", "detail": "ok"},
                {
                    "name": "payload",
                    "status": "skipped",
                    "detail": (
                        "Could not look up a payload reference: secret_project"
                    ),
                },
            ]
        }
    }
    msg = hub_aqua.format_access_summary(answer)
    assert msg == "3 of 4 access checks passed. Failed: payload."
    assert "secret_project" not in msg


def test_set_schedule_non_cron_refusal_maps_to_failed(monkeypatch, capsys):
    # Real `commands.py` refusal unrelated to cron must NOT map to bad_params.
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        raise hub_aqua.HookError(
            "Refusing to attach td: observed_engine_id cannot be changed."
        )

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "set-schedule",
            "--agent",
            "travel_desk_agent",
            "--param=investigation_schedule=0 12 * * *",
            "--param=scheduled_trigger_enabled=true",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc["outcome"] == "failed"


@pytest.mark.parametrize(
    "goal",
    [
        "",
        "   ",
        "line 1\nline 2",
        "line 1\rline 2",
        "tab\there",
        "x" * 1025,
    ],
)
def test_set_goal_rejects_whitespace_line_breaks_and_over_1024_chars(
    monkeypatch, capsys, goal
):
    called: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        called.append(url)
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            f"--param=goal={goal}",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 0
    assert captured.err == ""
    assert called == []
    doc = json.loads(captured.out)
    assert doc["outcome"] == "bad_params"


@pytest.mark.parametrize(
    "argv",
    [
        # Repeated parameter name.
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            "--param=goal=a",
            "--param=goal=b",
            "--json",
        ],
        # Unknown parameter name for set-goal.
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            "--param=goal=a",
            "--param=extra=1",
            "--json",
        ],
        # Parameter on an action that takes none.
        [
            "actions",
            "run",
            "check-access",
            "--agent",
            "travel_desk_agent",
            "--param=extra=1",
            "--json",
        ],
        # Missing --agent on run.
        ["actions", "run", "check-access", "--json"],
        # Missing action id on run.
        ["actions", "run", "--agent", "travel_desk_agent", "--json"],
    ],
)
def test_action_run_cli_errors_print_bad_params_json_exit_zero(
    monkeypatch, capsys, argv
):
    called: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        called.append(url)
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(argv, environ={"AGENT_ADK_BASE_URL": LOCAL})
    captured = capsys.readouterr()
    assert code == 0
    assert captured.err == ""
    assert called == []
    doc = json.loads(captured.out)
    assert doc["outcome"] == "bad_params"


# --- edge cases: cut limits, dates, scope, confirm, invalid items -----------


def _build_investigation_rows(count: int) -> list[dict[str, Any]]:
    """Build `count` synthetic investigation records ordered by timestamp.

    Args:
        count: Number of investigation records to create.

    Returns:
        List of investigation dictionaries.
    """
    base = hub_aqua.dt.datetime(2026, 1, 1, tzinfo=hub_aqua.dt.UTC)
    return [
        {
            "investigation_id": f"inv-{i:03d}",
            "status": "done",
            "trigger_type": "scheduled",
            "created_at": (base + hub_aqua.dt.timedelta(hours=i)).strftime(
                "%Y-%m-%dT%H:%M:%SZ"
            ),
            "elapsed_seconds": 60,
            "counters": {"trajectories_evaluated": 10, "insights_created": 0},
        }
        for i in range(count)
    ]


def _build_insight_row(
    insight_id: str, status: str, trajectory_count: int
) -> dict[str, Any]:
    """Build one synthetic AQuA insight record.

    Args:
        insight_id: Insight identifier.
        status: Insight status (`NEW`, `RECURRING`, or `RESOLVED`).
        trajectory_count: Number of affected trajectories.

    Returns:
        Insight dictionary matching the engine route shape.
    """
    return {
        "insight_id": insight_id,
        "label": f"Insight {insight_id}",
        "status": status,
        "agent_id": "td",
        "observed_agent_key": "td",
        "trajectory_count": trajectory_count,
        "estimated_share": 0.05,
        "created_at": "2026-12-01T00:00:00Z",
        "updated_at": "2026-12-03T00:00:00Z",
    }


def _answer_insights_list(
    all_insights: list[dict[str, Any]], body: dict[str, Any]
) -> dict[str, Any]:
    """Simulate `insights/list` with status filter, impact sort, and page size.

    Args:
        all_insights: Full dataset of insight records.
        body: Request payload passed to `insights/list`.

    Returns:
        Paged response dictionary with `insights` and `total`.
    """
    status = body.get("status")
    filtered = [
        row for row in all_insights if not status or row["status"] == status
    ]
    ordered = sorted(
        filtered, key=lambda row: -int(row.get("trajectory_count") or 0)
    )
    page_size = int(body.get("page_size") or len(ordered))
    return {"insights": ordered[:page_size], "total": len(filtered)}


@pytest.mark.parametrize(
    ("total_count", "expected_note"),
    [
        (120, "Showing the newest 50 of 120 investigations."),
        (80, "Showing the newest 50 of 80 investigations."),
    ],
)
def test_investigations_panel_caps_at_50_with_matching_note(
    monkeypatch, capsys, total_count, expected_note
):
    rows = _build_investigation_rows(total_count)

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "investigations/stats":
            return {"stats": {"investigations": total_count}}
        if route == "investigations/daily":
            return {"days": []}
        if route == "investigations/list":
            return {"investigations": rows}
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "investigations",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    table = next(b for b in doc["blocks"] if b["type"] == "table")
    assert len(table["rows"]) == 50
    assert doc.get("notes") == [expected_note]


def test_insights_panel_250_total_returns_50_sorted_and_one_note(
    monkeypatch, capsys
):
    all_insights = [
        *[_build_insight_row(f"new-{i:03d}", "NEW", i + 1) for i in range(20)],
        *[
            _build_insight_row(f"rec-{i:03d}", "RECURRING", i + 1)
            for i in range(100)
        ],
        *[
            _build_insight_row(f"res-{i:03d}", "RESOLVED", i + 1)
            for i in range(130)
        ],
    ]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/list":
            return _answer_insights_list(all_insights, dict(body or {}))
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    table = next(b for b in doc["blocks"] if b["type"] == "table")
    assert len(table["rows"]) == 50
    statuses = [row[1] for row in table["rows"]]
    assert statuses == ["NEW"] * 20 + ["RECURRING"] * 30
    new_counts = [row[3] for row in table["rows"][:20]]
    rec_counts = [row[3] for row in table["rows"][20:]]
    assert new_counts == list(range(20, 0, -1))
    assert rec_counts == list(range(100, 70, -1))
    assert doc.get("notes") == ["Showing the first 50 of 250 insights."]


def test_insights_panel_80_total_prioritizes_new_over_higher_impact_resolved(
    monkeypatch, capsys
):
    all_insights = [
        *[_build_insight_row(f"new-{i:03d}", "NEW", i + 1) for i in range(10)],
        *[
            _build_insight_row(f"res-{i:03d}", "RESOLVED", 1000 + i)
            for i in range(70)
        ],
    ]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/list":
            return _answer_insights_list(all_insights, dict(body or {}))
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    table = next(b for b in doc["blocks"] if b["type"] == "table")
    assert len(table["rows"]) == 50
    statuses = [row[1] for row in table["rows"]]
    assert statuses == ["NEW"] * 10 + ["RESOLVED"] * 40
    assert [row[3] for row in table["rows"][:10]] == list(range(10, 0, -1))
    assert [row[3] for row in table["rows"][10:]] == list(range(1069, 1029, -1))
    assert doc.get("notes") == ["Showing the first 50 of 80 insights."]


def test_settings_and_actions_cap_80_memories_to_same_50_with_note(
    monkeypatch, capsys
):
    memories = [
        {
            "id": f"mem-{i:03d}",
            "text": f"Memory text {i}",
            "created_at": "2026-12-01T10:00:00Z",
        }
        for i in range(80)
    ]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "documents/memories/list":
            return {"memories": memories}
        return answer_route(route, dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    panel_doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "quality-settings",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    memory_table = next(
        b
        for b in panel_doc["blocks"]
        if b["type"] == "table" and b["title"] == "Memory"
    )
    assert len(memory_table["rows"]) == 50
    assert panel_doc.get("notes") == ["Showing 50 of 80 memories."]

    actions_doc = run_hook(
        ["actions", "--agent", "travel_desk_agent", "--json"],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    delete_action = next(a for a in actions_doc if a["id"] == "delete-memory")
    choices = delete_action["params"][0]["choices"]
    assert choices == memory_table["row_keys"]
    assert len(choices) == 50


def test_investigations_panel_60_trend_days_caps_at_48_with_48_day_note(
    monkeypatch, capsys
):
    start = hub_aqua.dt.date(2026, 1, 1)
    days = [
        {
            "day": (start + hub_aqua.dt.timedelta(days=i)).isoformat(),
            "trajectories_evaluated": i + 1,
            "trajectories_eval_failed": i % 3,
        }
        for i in range(60)
    ]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "investigations/stats":
            return {"stats": {"investigations": 2}}
        if route == "investigations/daily":
            return {"days": days}
        if route == "investigations/list":
            return {
                "investigations": [INVESTIGATION_DONE, INVESTIGATION_RUNNING]
            }
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "investigations",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    scorecards = next(b for b in doc["blocks"] if b["type"] == "scorecards")
    eval_card = next(
        item
        for item in scorecards["items"]
        if item["label"] == "Trajectories evaluated"
    )
    assert len(eval_card["sparkline"]) == 48
    notes = doc.get("notes") or []
    assert len(notes) == 1
    assert "48" in notes[0]
    assert "92" not in notes[0]


def test_investigation_item_80_insights_caps_fetches_rows_and_note_at_50(
    monkeypatch, capsys
):
    insight_rows = [
        _build_insight_row(f"ins-{i:03d}", "NEW", 100 - i) for i in range(80)
    ]
    insight_get_calls = 0

    def fetch_json(method, url, body=None, token=None, timeout=None):
        nonlocal insight_get_calls
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "investigations/get":
            return dict(INVESTIGATION_DONE)
        if route == "insights/list":
            page_size = int((body or {}).get("page_size") or len(insight_rows))
            return {
                "insights": insight_rows[:page_size],
                "total": len(insight_rows),
            }
        if route == "insights/get":
            insight_get_calls += 1
            return {"occurrences": [{"trajectory_count": 3}]}
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "investigations",
            "--item",
            "adc",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert insight_get_calls <= 50
    insights_table = next(
        b
        for b in doc["blocks"]
        if b["type"] == "table" and b["title"] == "Insights found"
    )
    assert len(insights_table["rows"]) == 50
    assert doc.get("notes") == ["Showing 50 of 80 insights."]


def test_insight_item_75_examples_caps_at_50_with_matching_note(
    monkeypatch, capsys
):
    examples = [
        {
            "trajectory_id": f"traj-{i:03d}",
            "finding": {
                "expected_behavior": f"expected {i}",
                "actual_behavior": f"actual {i}",
            },
        }
        for i in range(75)
    ]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/get":
            return {
                "insight": INSIGHT_SUBAGENT,
                "occurrences": [
                    {
                        "created_at": "2026-12-03T00:00:00Z",
                        "trajectory_count": 75,
                        "examples": examples,
                        "investigation_trajectories": [],
                    }
                ],
                "next_page_token": None,
            }
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--item",
            "ins-1",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    table = next(
        b
        for b in doc["blocks"]
        if b["type"] == "table" and b["title"] == "Affected trajectories"
    )
    assert len(table["rows"]) == 50
    assert doc.get("notes") == ["Showing 50 of 75 example trajectories."]


def test_build_daily_chart_skips_unparsable_occurrence_dates(engine):
    notes: list[str] = []
    first_page = {
        "occurrences": [
            {"created_at": "not-a-date", "trajectory_count": 9},
            {"created_at": "", "trajectory_count": 3},
            {"created_at": "2026-12-03T00:00:00Z", "trajectory_count": 4},
        ],
        "next_page_token": None,
    }
    days = hub_aqua.build_daily_chart(
        build_transport(), {"agent_key": "td"}, "ins-1", first_page, notes
    )
    assert days == [{"day": "2026-12-03", "trajectory_count": 4}]

    all_bad = {
        "occurrences": [
            {"created_at": "not-a-date", "trajectory_count": 9},
            {"created_at": "", "trajectory_count": 3},
        ],
        "next_page_token": None,
    }
    assert (
        hub_aqua.build_daily_chart(
            build_transport(), {"agent_key": "td"}, "ins-1", all_bad, notes
        )
        == []
    )


def test_panels_extension_scope_with_agent_returns_empty_without_engine_read(
    monkeypatch, capsys
):
    called: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        called.append(url)
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    assert (
        run_hook(
            [
                "panels",
                "--scope",
                "extension",
                "--agent",
                "travel_desk_agent",
                "--json",
            ],
            {"AGENT_ADK_BASE_URL": LOCAL},
            capsys,
        )
        == []
    )
    assert (
        run_hook(
            [
                "panels",
                "--scope",
                "extension",
                "--agent",
                "travel_desk_agent",
                "--panel",
                "insights",
                "--json",
            ],
            {"AGENT_ADK_BASE_URL": LOCAL},
            capsys,
        )
        == {}
    )
    assert called == []


def test_set_goal_action_includes_confirm_text(engine, capsys):
    doc = run_hook(
        ["actions", "--agent", "travel_desk_agent", "--json"], engine, capsys
    )
    set_goal = next(entry for entry in doc if entry["id"] == "set-goal")
    assert set_goal.get("confirm") == (
        "This replaces the current goal of the agent. "
        "A goal with more than one line becomes one line."
    )


@pytest.mark.parametrize("panel_id", ["insights", "investigations"])
@pytest.mark.parametrize("bad_item", ["../x", "a" * 257])
def test_panels_invalid_item_key_returns_empty_with_zero_engine_reads(
    monkeypatch, capsys, panel_id, bad_item
):
    called: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        called.append(url)
        return {"agents": [AGENT]}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            panel_id,
            "--item",
            bad_item,
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == {}
    assert called == []


def test_insights_panel_dedupes_and_filters_mismatched_status(
    monkeypatch, capsys
):
    i1 = _build_insight_row("i1", "NEW", 10)
    i300 = _build_insight_row("i300", "RESOLVED", 300)
    responses = {
        "NEW": {"insights": [i1], "total": 1},
        "RECURRING": {"insights": [i300, i1], "total": 2},
        "RESOLVED": {"insights": [i300], "total": 1},
    }

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/list":
            return responses[(body or {})["status"]]
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    scorecards = next(b for b in doc["blocks"] if b["type"] == "scorecards")
    counts = {item["label"]: item["value"] for item in scorecards["items"]}
    assert counts == {"New": 1, "Recurring": 0, "Resolved": 1}

    table = next(b for b in doc["blocks"] if b["type"] == "table")
    row_ids = [link["item"] for link in table["row_links"]]
    assert row_ids == ["i1", "i300"]


def test_insights_panel_counts_fall_back_when_total_is_missing(
    monkeypatch, capsys
):
    new_rows = [
        _build_insight_row("i1", "NEW", 12),
        _build_insight_row("i2", "NEW", 4),
    ]
    responses = {
        "NEW": {"insights": new_rows},
        "RECURRING": {"insights": []},
        "RESOLVED": {"insights": []},
    }

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/list":
            return responses[(body or {})["status"]]
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    scorecards = next(b for b in doc["blocks"] if b["type"] == "scorecards")
    counts = {item["label"]: item["value"] for item in scorecards["items"]}
    assert counts == {"New": 2, "Recurring": 0, "Resolved": 0}

    table = next(b for b in doc["blocks"] if b["type"] == "table")
    assert len(table["rows"]) == 2


def test_insights_panel_preserves_engine_impact_order_within_status(
    monkeypatch, capsys
):
    i_high_impact = _build_insight_row("i_high_impact", "NEW", 5)
    i_low_impact = _build_insight_row("i_low_impact", "NEW", 50)
    responses = {
        "NEW": {"insights": [i_high_impact, i_low_impact], "total": 2},
        "RECURRING": {"insights": [], "total": 0},
        "RESOLVED": {"insights": [], "total": 0},
    }

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/list":
            return responses[(body or {})["status"]]
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    table = next(b for b in doc["blocks"] if b["type"] == "table")
    row_ids = [link["item"] for link in table["row_links"]]
    assert row_ids == ["i_high_impact", "i_low_impact"]


def test_parse_occurrence_day_rejects_iso_week_dates(engine):
    assert hub_aqua.parse_occurrence_day({"created_at": "2026-W49-2"}) is None

    notes: list[str] = []
    first_page = {
        "occurrences": [
            {"created_at": "2026-W49-2", "trajectory_count": 9},
            {"created_at": "2026-11-27T12:00:00Z", "trajectory_count": 4},
        ],
        "next_page_token": None,
    }
    days = hub_aqua.build_daily_chart(
        build_transport(), {"agent_key": "td"}, "ins-1", first_page, notes
    )
    assert days == [{"day": "2026-11-27", "trajectory_count": 4}]


def test_insights_panel_fails_when_one_status_read_raises(monkeypatch, capsys):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "agents/list":
            return {"agents": [AGENT]}
        if route == "insights/list":
            status = (body or {}).get("status")
            if status == "RECURRING":
                raise hub_aqua.HookError("backend unavailable", status=503)
            return {"insights": [], "total": 0}
        raise AssertionError(f"unexpected route {route!r}")

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "insights",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "backend unavailable" in captured.err


@pytest.mark.parametrize(
    "bad_url",
    [
        "file:///etc/passwd",
        "http://user:secret@eng:8080",
        "http://eng:8080?x=1",
        "http://eng:8080#frag",
        "http://eng:8080;rm -rf /",
        "http://eng:8080$(whoami)",
        "http://eng:8080|cat",
        "http://eng:8080\nheader: bad",
    ],
)
def test_resolve_engine_rejects_unsafe_base_url_without_echoing(
    capsys, bad_url
):
    code = hub_aqua.main(
        ["bindings", "--json"],
        environ={"AGENT_ADK_BASE_URL": bad_url},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "AGENT_ADK_BASE_URL" in captured.err
    assert "secret" not in captured.err
    assert "whoami" not in captured.err
    assert "/etc/passwd" not in captured.err


@pytest.mark.parametrize(
    "bad_token",
    [
        "tok-secret\r\nX-Injected: 1",
        "tok-secret\nnext-line",
        "tok-secret-\u00e9",
        "tok secret with space",
    ],
)
def test_resolve_token_rejects_invalid_bearer_token_without_leak(
    capsys, bad_token
):
    code = hub_aqua.main(
        ["bindings", "--json"],
        environ={
            "AGENT_ENGINE_RESOURCE_ID": (
                "projects/p/locations/us-central1/reasoningEngines/1"
            ),
            "ACC_ACCESS_TOKEN": bad_token,
        },
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "invalid access token" in captured.err
    assert "tok-secret" not in captured.err
    assert "X-Injected" not in captured.err


@pytest.mark.parametrize(
    "engine_error",
    [
        "could not reach internal-secret-host: secret_db_token=xyz",
        "timed out waiting for private_table=secret_xyz",
    ],
)
def test_http_200_error_envelope_never_leaks_or_misreports_timeout(
    monkeypatch, capsys, engine_error
):
    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": [AGENT]}
        raise hub_aqua.HookError(engine_error)

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    doc = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "travel_desk_agent",
            "--param=goal=Keep answers short.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert doc == {"outcome": "failed", "message": "Could not save the goal."}
    assert "secret" not in doc["message"]
    assert "did not answer in time" not in doc["message"]


def test_cross_project_agent_collision_conflicts_and_disambiguates(
    monkeypatch, capsys
):
    agents = [
        {
            "agent_key": "proj-a__shared_agent",
            "agent_name": "shared_agent",
            "observed_project_id": "proj-a",
            "observed_engine_id": "engine-a",
        },
        {
            "agent_key": "proj-b__shared_agent",
            "agent_name": "shared_agent",
            "observed_project_id": "proj-b",
            "observed_engine_id": "engine-b",
        },
    ]
    seen_keys: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        if url.endswith("/agents/list"):
            return {"agents": agents}
        seen_keys.append((body or {})["agent_key"])
        return {"goal": (body or {}).get("goal", ""), "version": "v2"}

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)

    # Without --target or --fleet, run_action returns conflict and never writes.
    conflict = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "shared_agent",
            "--param=goal=Be concise.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert conflict["outcome"] == "conflict"
    assert seen_keys == []

    # Disambiguating with --target picks engine-b.
    by_target = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "shared_agent",
            "--target",
            "engine-b",
            "--param=goal=Be concise.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert by_target["outcome"] == "ok"
    assert seen_keys == ["proj-b__shared_agent"]

    # Disambiguating with --fleet picks proj-a.
    by_fleet = run_hook(
        [
            "actions",
            "run",
            "set-goal",
            "--agent",
            "shared_agent",
            "--fleet",
            "proj-a",
            "--param=goal=Be concise.",
            "--json",
        ],
        {"AGENT_ADK_BASE_URL": LOCAL},
        capsys,
    )
    assert by_fleet["outcome"] == "ok"
    assert seen_keys == ["proj-b__shared_agent", "proj-a__shared_agent"]


def test_storage_unavailable_on_goal_and_memories_raises_error(
    monkeypatch, capsys
):
    def fetch_goal_unavailable(
        method, url, body=None, token=None, timeout=None
    ):
        route = extract_route(url)
        if route == "documents/goal/get":
            return {"available": False, "goal": None}
        return answer_route(route, dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_goal_unavailable)
    code = hub_aqua.main(
        [
            "panels",
            "--agent",
            "travel_desk_agent",
            "--panel",
            "quality-settings",
            "--json",
        ],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "document storage is unavailable" in captured.err

    def fetch_memories_unavailable(
        method, url, body=None, token=None, timeout=None
    ):
        route = extract_route(url)
        if route == "documents/memories/list":
            return {"available": False, "memories": []}
        return answer_route(route, dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_memories_unavailable)
    code = hub_aqua.main(
        ["actions", "--agent", "travel_desk_agent", "--json"],
        environ={"AGENT_ADK_BASE_URL": LOCAL},
    )
    captured = capsys.readouterr()
    assert code == 1
    assert captured.out == ""
    assert "document storage is unavailable" in captured.err


def test_load_hub_yaml_projects_ignores_cwd_when_home_unset_or_xdg_relative(
    tmp_path, monkeypatch
):
    # Create `./rel_cfg/agents-cli/hub.yaml`, `./~/.config/agents-cli/hub.yaml`,
    # and `./relative_home/.config/agents-cli/hub.yaml` under cwd to verify
    # relative XDG_CONFIG_HOME, relative HOME, and unset HOME ignore them.
    rel_xdg = tmp_path / "rel_cfg" / "agents-cli"
    rel_xdg.mkdir(parents=True)
    (rel_xdg / "hub.yaml").write_text("projects: [leak-xdg]\n")

    tilde_cfg = tmp_path / "~" / ".config" / "agents-cli"
    tilde_cfg.mkdir(parents=True)
    (tilde_cfg / "hub.yaml").write_text("projects: [leak-tilde]\n")

    rel_home = tmp_path / "relative_home" / ".config" / "agents-cli"
    rel_home.mkdir(parents=True)
    (rel_home / "hub.yaml").write_text("projects:\n  - relative-sentinel\n")

    monkeypatch.chdir(tmp_path)
    assert hub_aqua.load_hub_yaml_projects({}) == []
    assert hub_aqua.load_hub_yaml_projects({"HOME": ""}) == []
    assert hub_aqua.load_hub_yaml_projects({"XDG_CONFIG_HOME": "rel_cfg"}) == []
    assert (
        hub_aqua.load_hub_yaml_projects(
            {"XDG_CONFIG_HOME": "rel_cfg", "HOME": "relative_home"}
        )
        == []
    )


def test_panel_schema_bounds_bom_goal_empty_day_label_and_insights_total(
    monkeypatch,
):
    import hub_aqua_panels

    # Empty / control-only daily chart label falls back to "-".
    inv_blocks, _ = hub_aqua_panels.build_investigations_panel(
        "travel_desk_agent",
        {
            "schedule": {},
            "stats": {"trajectories_evaluated": 10},
            "days": [
                {"day": "\ufeff\x00", "trajectories_evaluated": 4},
                {"day": "", "trajectories_evaluated": 6},
            ],
            "investigations": [],
        },
    )
    eval_card = inv_blocks[1]["items"][1]
    assert eval_card["points"] == ["-", "-"]

    # BOM-only goal renders missing-goal notice rather than `Goal: -`.
    settings_blocks, _ = hub_aqua_panels.build_settings_panel(
        {"goal": {"text": "\ufeff"}, "schedule": {}, "memories": []}
    )
    assert settings_blocks[0]["type"] == "notice"
    assert settings_blocks[0]["title"] == "Goal"
    assert "no goal" in settings_blocks[0]["text"]

    # Capped investigation detail carries and renders true `insights_total`.
    many_insights = [
        {
            "insight_id": f"ins-{i}",
            "label": f"Issue {i}",
            "status": "NEW",
            "trajectory_count": 1,
        }
        for i in range(60)
    ]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = extract_route(url)
        if route == "insights/list":
            return {"insights": many_insights[:50], "total": 60}
        if route == "insights/get":
            return {"occurrences": [{"trajectory_count": 2}]}
        return answer_route(route, dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    detail = hub_aqua.build_investigation_detail(
        build_transport(), {"agent_key": "td"}, "adc", "travel_desk_agent"
    )
    assert detail["insights_total"] == 60
    assert len(detail["insights"]) == hub_aqua.MAX_INSIGHTS
    _, detail_blocks, _ = hub_aqua_panels.build_investigation_item_panel(
        "travel_desk_agent", detail
    )
    insights_card = next(
        item
        for item in detail_blocks[0]["items"]
        if item["label"] == "Insights"
    )
    assert insights_card["value"] == 60


def test_fetch_routes_cancels_queued_futures_on_error(monkeypatch):
    seen: list[str] = []

    def fetch_json(method, url, body=None, token=None, timeout=None):
        route = url.removeprefix(f"{LOCAL}/")
        seen.append(route)
        if route == "route-1":
            raise hub_aqua.HookError("route-1 failed")
        if route == "route-2":
            # Hold the single worker briefly if route-2 started before shutdown
            # ran, so route-3 is guaranteed to still be queued when shutdown
            # cancels pending futures.
            time.sleep(0.1)
        return {}

    monkeypatch.setattr(hub_aqua, "MAX_PARALLEL", 1)
    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)

    with pytest.raises(hub_aqua.HookError, match="route-1 failed"):
        build_transport().fetch_routes(
            [
                ("first", "route-1", {}),
                ("second", "route-2", {}),
                ("third", "route-3", {}),
            ]
        )

    assert "route-1" in seen
    assert "route-3" not in seen


def test_main_cancels_watchdog_on_unhandled_exception(monkeypatch):
    timers: list[Any] = []
    real_timer = hub_aqua.threading.Timer

    class TrackingTimer(real_timer):
        def __init__(self, *args: Any, **kwargs: Any) -> None:
            super().__init__(*args, **kwargs)
            self.canceled = False
            timers.append(self)

        def cancel(self) -> None:
            self.canceled = True
            super().cancel()

    def raise_runtime_error(*_args: Any, **_kwargs: Any) -> Any:
        raise RuntimeError("boom")

    monkeypatch.setattr(hub_aqua.threading, "Timer", TrackingTimer)
    monkeypatch.setattr(hub_aqua, "build_bindings", raise_runtime_error)

    with pytest.raises(RuntimeError, match="boom"):
        hub_aqua.main(["bindings", "--json"], environ={})

    assert len(timers) == 1
    assert timers[0].canceled is True
