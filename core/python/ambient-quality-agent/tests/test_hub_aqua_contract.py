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

"""Contract tests: ACC hooks driven against the mock server's route handlers.

These drive `hub_aqua` and `hub_aqua_panels` against the real route handlers of
`tools/mock_aqa_server.py` -- the same readers the deployment's routes call --
and validate every response against the ACC JSON Schemas under
`tests/fixtures/acc/`:

- `extension-bindings-v1.schema.json`
- `panels-hook.schema.json`
- `actions-hook.schema.json`
"""

from __future__ import annotations

import datetime as dt
import importlib.util
import json
import sys
import types
from pathlib import Path
from typing import Any

import hub_aqua
import pytest
from ambient_quality_shared.models import INVESTIGATION_STATUSES
from ambient_quality_shared.telemetry import TelemetrySource

jsonschema = pytest.importorskip("jsonschema")
pytest.importorskip("ambient_quality_agent")

REPO_ROOT = Path(__file__).resolve().parent.parent
ACC_SCHEMAS = REPO_ROOT / "tests" / "fixtures" / "acc"
PANELS_SCHEMA = json.loads(
    (ACC_SCHEMAS / "panels-hook.schema.json").read_text(encoding="utf-8")
)
ACTIONS_SCHEMA = json.loads(
    (ACC_SCHEMAS / "actions-hook.schema.json").read_text(encoding="utf-8")
)
BINDINGS_SCHEMA = json.loads(
    (ACC_SCHEMAS / "extension-bindings-v1.schema.json").read_text(
        encoding="utf-8"
    )
)

LOCAL_ENV = {"AGENT_ADK_BASE_URL": "http://mock-aqa"}

# Each hook posts these routes; the mock answers them with the readers its own
# HTTP routes use. Handlers differ in shape, so each is adapted here.
_HANDLERS = {
    "agents/list": lambda ms, data, body: ms._list_agents(data),
    "insights/list": lambda ms, data, body: ms._list_insights(data, body),
    "insights/get": lambda ms, data, body: ms._get_insight(data, body),
    "investigations/list": lambda ms, data, body: ms._list_investigations(
        data, body
    ),
    "investigations/stats": lambda ms, data, body: ms._get_investigation_stats(
        data, body
    ),
    "investigations/daily": lambda ms, data, body: ms._get_daily_trends(
        data, body
    ),
    "investigations/get": lambda ms, data, body: ms._get_investigation(
        data, str(body.get("investigation_id", ""))
    ),
    "documents/goal/get": lambda ms, data, body: ms._get_goal(data),
    "documents/goal/versions": lambda ms, data, body: ms._list_goal_versions(
        data
    ),
    "documents/memories/list": lambda ms, data, body: ms._list_memories(data),
    "config": lambda ms, data, body: ms._show_config(data),
    "source": lambda ms, data, body: ms._get_source_snapshot(data),
}


def _load(name: str) -> Any:
    """Load a `tools/` script as a module, as `tools/test_mock_aqa.py` does.

    Args:
        name: Module stem under `tools/`.

    Returns:
        The loaded module object.
    """
    path = REPO_ROOT / "tools" / f"{name}.py"
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


def _extract_route(url: str) -> str:
    """Extract the AQuA route path from a local mock URL.

    Args:
        url: Request URL posted by `hub_aqua.Transport`.

    Returns:
        Matching route key in `_HANDLERS`.
    """
    path = url.split("?", 1)[0]
    return next(route for route in _HANDLERS if path.endswith(f"/{route}"))


def _validate(schema: dict[str, Any], document: Any) -> None:
    """Assert `document` is valid against a Draft 2020-12 JSON Schema.

    Args:
        schema: Parsed JSON Schema document.
        document: JSON-compatible value to validate.
    """
    validator = jsonschema.Draft202012Validator(schema)
    errors = list(validator.iter_errors(document))
    assert not errors, errors


@pytest.fixture(scope="module")
def served() -> Any:
    mock_data = _load("mock_aqa_data")
    mock_server = _load("mock_aqa_server")
    scenario = mock_data.Scenario(
        days=21,
        runs_per_day=4,
        seed=11,
        anchor=dt.datetime(2026, 7, 15, 9, 30, tzinfo=dt.UTC),
    )
    payload = mock_data.build_dataset(scenario, mock_data.load_mock_config())
    data = mock_server.Dataset(payload, settle_seconds=0)
    agent = mock_server._list_agents(data)["agents"][0]
    return types.SimpleNamespace(
        agent=agent,
        server=mock_server,
        data=data,
    )


@pytest.fixture
def wired_mock(served, monkeypatch):
    """Route `hub_aqua.fetch_json` calls to the in-process mock server."""

    def fetch_json(method, url, body=None, token=None, timeout=None):
        del method, token, timeout
        route = _extract_route(url)
        answer = _HANDLERS[route](served.server, served.data, dict(body or {}))
        reason = answer.get("error")
        if reason and answer.get("status") not in INVESTIGATION_STATUSES:
            raise hub_aqua.HookError(str(reason))
        return answer

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    return served


def _run_hook(argv: list[str], capsys) -> Any:
    """Invoke `hub_aqua.main` against the wired mock server and parse stdout.

    Args:
        argv: CLI arguments after the script name.
        capsys: Pytest stdout/stderr capture fixture.

    Returns:
        Parsed JSON output document.
    """
    code = hub_aqua.main(argv, environ=LOCAL_ENV)
    assert code == 0
    return json.loads(capsys.readouterr().out)


def test_bindings_matches_acc_schema(wired_mock, capsys):
    document = _run_hook(["bindings", "--json"], capsys)
    _validate(BINDINGS_SCHEMA, document)
    assert document["bindings"]


def test_panels_list_matches_acc_schema(wired_mock, capsys):
    agent_name = wired_mock.agent["agent_name"]
    document = _run_hook(["panels", "--agent", agent_name, "--json"], capsys)
    _validate(PANELS_SCHEMA, document)
    assert [entry["id"] for entry in document] == [
        "insights",
        "investigations",
        "quality-settings",
    ]


@pytest.mark.parametrize(
    "panel_id", ["insights", "investigations", "quality-settings"]
)
def test_each_panel_body_matches_acc_schema(wired_mock, capsys, panel_id):
    agent_name = wired_mock.agent["agent_name"]
    document = _run_hook(
        ["panels", "--agent", agent_name, "--panel", panel_id, "--json"],
        capsys,
    )
    _validate(PANELS_SCHEMA, document)
    assert document["id"] == panel_id
    assert len(document["title"]) <= 80


def test_insight_item_panel_matches_acc_schema(wired_mock, capsys):
    agent_name = wired_mock.agent["agent_name"]
    rows = wired_mock.server._list_insights(wired_mock.data, {"page_size": 100})
    insight_id = rows["insights"][0]["insight_id"]
    document = _run_hook(
        [
            "panels",
            "--agent",
            agent_name,
            "--panel",
            "insights",
            "--item",
            insight_id,
            "--json",
        ],
        capsys,
    )
    _validate(PANELS_SCHEMA, document)
    assert document["id"] == "insights"


def test_investigation_item_panels_match_acc_schema(wired_mock, capsys):
    agent_name = wired_mock.agent["agent_name"]
    rows = wired_mock.server._list_investigations(wired_mock.data, {})
    by_status: dict[str, str] = {}
    for row in rows["investigations"]:
        status = row.get("status")
        if status and status not in by_status:
            by_status[status] = row["investigation_id"]
    assert by_status, "expected at least one investigation in mock dataset"
    for investigation_id in by_status.values():
        document = _run_hook(
            [
                "panels",
                "--agent",
                agent_name,
                "--panel",
                "investigations",
                "--item",
                investigation_id,
                "--json",
            ],
            capsys,
        )
        _validate(PANELS_SCHEMA, document)
        assert document["id"] == "investigations"


@pytest.mark.parametrize(
    "argv",
    [
        ["panels", "--agent", "unknown-agent", "--json"],
        ["panels", "--agent", "unknown-agent", "--panel", "insights", "--json"],
        ["panels", "--scope", "extension", "--json"],
        ["panels", "--scope", "extension", "--panel", "insights", "--json"],
    ],
)
def test_empty_panel_responses_match_acc_schema(wired_mock, capsys, argv):
    document = _run_hook(argv, capsys)
    _validate(PANELS_SCHEMA, document)
    assert document in ([], {})


def test_actions_list_with_memories_matches_acc_schema(wired_mock, capsys):
    agent_name = wired_mock.agent["agent_name"]
    document = _run_hook(["actions", "--agent", agent_name, "--json"], capsys)
    _validate(ACTIONS_SCHEMA, document)
    ids = [entry["id"] for entry in document]
    assert "delete-memory" in ids


def test_actions_list_without_memories_matches_acc_schema(
    served, monkeypatch, capsys
):
    agent_name = served.agent["agent_name"]

    def fetch_json(method, url, body=None, token=None, timeout=None):
        del method, token, timeout
        route = _extract_route(url)
        if route == "documents/memories/list":
            return {"memories": []}
        return _HANDLERS[route](served.server, served.data, dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    document = _run_hook(["actions", "--agent", agent_name, "--json"], capsys)
    _validate(ACTIONS_SCHEMA, document)
    assert [entry["id"] for entry in document] == [
        "set-goal",
        "set-schedule",
        "check-access",
        "run-investigation",
    ]


@pytest.mark.parametrize(
    ("source", "expected_names", "expected_statuses"),
    [
        (
            TelemetrySource.BIG_QUERY,
            ["table", "schema", "rows", "payload"],
            {
                "table": "passed",
                "schema": "passed",
                "rows": "passed",
                "payload": "skipped",
            },
        ),
        (
            TelemetrySource.CLOUD_LOGGING,
            ["table", "schema", "rows", "payload"],
            {
                "table": "passed",
                "schema": "passed",
                "rows": "passed",
                "payload": "passed",
            },
        ),
        (
            TelemetrySource.CLOUD_OPS,
            ["table", "schema", "rows", "payload", "log_view"],
            {
                "table": "passed",
                "schema": "passed",
                "rows": "passed",
                "payload": "passed",
                "log_view": "passed",
            },
        ),
        (
            TelemetrySource.ATIF_FILES,
            ["prefix", "document"],
            {"prefix": "passed", "document": "passed"},
        ),
    ],
)
def test_mock_attach_prechecks_access_by_telemetry_source(
    served, monkeypatch, capsys, source, expected_names, expected_statuses
):
    agent_name = served.agent["agent_name"]
    original_source = served.data.config.get("telemetry_ingestion_source")
    monkeypatch.setitem(
        served.data.config, "telemetry_ingestion_source", source
    )

    def fetch_json(method, url, body=None, token=None, timeout=None):
        del method, token, timeout
        if url.endswith("/agents/attach"):
            answer = served.server._attach_agent(served.data, dict(body or {}))
            checks = answer["access"]["checks"]
            assert [c["name"] for c in checks] == expected_names
            assert {c["name"]: c["status"] for c in checks} == expected_statuses
            return answer
        route = _extract_route(url)
        return _HANDLERS[route](served.server, served.data, dict(body or {}))

    monkeypatch.setattr(hub_aqua, "fetch_json", fetch_json)
    document = _run_hook(
        [
            "actions",
            "run",
            "check-access",
            "--agent",
            agent_name,
            "--json",
        ],
        capsys,
    )
    assert document["outcome"] == "ok"
    assert "access checks passed" in document["message"]
    if original_source is None:
        served.data.config.pop("telemetry_ingestion_source", None)
