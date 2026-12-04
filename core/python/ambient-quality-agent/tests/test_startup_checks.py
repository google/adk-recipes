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

"""The boot-time schema checks, and the reads underneath them.

The schema tests cover models against Terraform; these cover what a deployment's
tables actually have.
"""

from __future__ import annotations

import asyncio
import dataclasses
import json
import logging
import pathlib
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent import startup_checks
from ambient_quality_agent.tools.insights.bigquery_store import (
    BigQueryInsightStore,
)
from ambient_quality_agent.tools.investigations.bigquery_store import (
    BigQueryInvestigationStore,
)
from ambient_quality_agent.tools.investigations.models import (
    list_snapshot_columns,
)
from ambient_quality_agent.tools.trajectories.bigquery_store import (
    BigQueryTrajectoryStore,
)


@dataclasses.dataclass
class _Field:
    """One column of a BigQuery table's schema, as `get_table` reports it."""

    name: str
    fields: list[_Field] = dataclasses.field(default_factory=list)


def _table_with(columns: list[str]) -> mock.MagicMock:
    table = mock.MagicMock()
    table.schema = [_Field(name) for name in columns]
    return table


_SCHEMA_DIR = (
    pathlib.Path(__file__).resolve().parents[1]
    / "terraform"
    / "modules"
    / "aqa"
    / "schemas"
)


def _investigation_store(get_table: Any) -> BigQueryInvestigationStore:
    client = mock.MagicMock()
    client.get_table = get_table
    return BigQueryInvestigationStore(
        client=client, project_id="p", dataset="d"
    )


def _terraform_columns(table_id: str) -> list[str]:
    """Reads the column names a table's Terraform schema declares.

    Args:
        table_id: BigQuery table name.

    Returns:
        The declared column names.
    """
    path = _SCHEMA_DIR / f"{table_id}.json"
    return [field["name"] for field in json.loads(path.read_text())["schema"]]


def _insight_store(get_table: Any) -> BigQueryInsightStore:
    client = mock.MagicMock()
    client.get_table = get_table
    return BigQueryInsightStore(
        client=client, project_id="p", dataset="d", observed_agent_key="a"
    )


# --- what the stores report ------------------------------------------------ #


def test_a_table_with_every_column_reports_nothing_missing() -> None:
    store = _investigation_store(
        lambda *_a, **_k: _table_with(list_snapshot_columns())
    )

    assert store.list_missing_columns() == []


def test_a_column_the_table_lacks_is_named() -> None:
    """What this exists to catch: every write touching that column fails."""
    present = [c for c in list_snapshot_columns() if c != "counters"]
    store = _investigation_store(lambda *_a, **_k: _table_with(present))

    assert store.list_missing_columns() == ["counters"]


def test_a_column_the_table_has_and_the_model_does_not_is_not_drift() -> None:
    """Somebody else's addition, not drift: reporting it would be noise."""
    store = _investigation_store(
        lambda *_a, **_k: _table_with(
            [*list_snapshot_columns(), "someone_elses_column"]
        )
    )

    assert store.list_missing_columns() == []


def test_an_unreachable_table_is_none_rather_than_clean() -> None:
    """`[]` would report a table nobody could read as one found complete."""

    def explode(*_a: Any, **_k: Any) -> Any:
        raise RuntimeError("no such dataset")

    assert _investigation_store(explode).list_missing_columns() is None


def test_insight_tables_with_their_deployed_columns_report_nothing_missing() -> (
    None
):
    """The tables hold some fields under other column names (`run_id` for
    `investigation_id`, `agent_name` for `observed_agent_key`, ...), and a
    deployed table that has every column is not drift."""

    def deployed(ref: str, **_k: Any) -> Any:
        return _table_with(_terraform_columns(ref.rsplit(".", 1)[-1]))

    assert _insight_store(deployed).list_missing_columns() == {
        "insights": [],
        "insight_occurrences": [],
        "insight_root_causes": [],
    }


def test_root_causes_table_missing_context_id_is_reported() -> None:
    """A pre-existing `insight_root_causes` table lacking `context_id` is flagged."""

    def without_context_id(ref: str, **_k: Any) -> Any:
        table_id = ref.rsplit(".", 1)[-1]
        cols = [
            c
            for c in _terraform_columns(table_id)
            if not (table_id == "insight_root_causes" and c == "context_id")
        ]
        return _table_with(cols)

    assert _insight_store(without_context_id).list_missing_columns() == {
        "insights": [],
        "insight_occurrences": [],
        "insight_root_causes": ["context_id"],
    }


def test_each_insight_table_is_reported_on_its_own() -> None:
    """One unreachable table must not hide whether the other has drifted."""

    def one_table_only(ref: str, **_k: Any) -> Any:
        if ref.endswith("insights"):
            return _table_with(["insight_id"])
        raise RuntimeError("occurrences are not there yet")

    missing = _insight_store(one_table_only).list_missing_columns()

    assert missing["insight_occurrences"] is None
    assert "label" in (missing["insights"] or [])


def _build_trajectory_store(get_table: Any) -> BigQueryTrajectoryStore:
    """Builds a trajectory store over a mock client.

    Args:
        get_table: What the client's ``get_table`` does.

    Returns:
        The store.
    """
    client = mock.MagicMock()
    client.get_table = get_table
    return BigQueryTrajectoryStore(
        client=client, project_id="p", dataset="d", observed_agent_key="a"
    )


def _build_deployed_trajectories_table(ref: str = "") -> mock.MagicMock:
    """Builds a trajectory table the Terraform schema declares, with nested records.

    Args:
        ref: Optional table ref; defaults to ``trajectories``.

    Returns:
        A mock table whose schema lists the declared columns and any nested
        record fields.
    """
    table_name = ref.rsplit(".", 1)[-1] if ref else "trajectories"
    table = mock.MagicMock()
    schema = json.loads((_SCHEMA_DIR / f"{table_name}.json").read_text())
    table.schema = [
        _Field(
            column["name"],
            [_Field(field["name"]) for field in column.get("fields", [])],
        )
        for column in schema["schema"]
    ]
    return table


def test_a_deployed_trajectories_table_reports_nothing_missing() -> None:
    store = _build_trajectory_store(
        lambda ref, *_a, **_k: _build_deployed_trajectories_table(ref)
    )

    assert store.list_missing_columns() == {
        "trajectories": [],
        "trajectory_payloads": [],
        "trajectory_payload_turns": [],
    }


def test_a_trajectories_table_without_the_sampling_columns_names_them() -> None:
    """Every load naming a column, or a record field, the table lacks fails."""
    table = _build_deployed_trajectories_table()
    table.schema = [
        field
        if field.name != "sampling_signals"
        else _Field("sampling_signals", [_Field("has_error")])
        for field in table.schema
        if field.name != "inclusion_probability"
    ]
    store = _build_trajectory_store(
        lambda ref, *_a, **_k: (
            table
            if ref.endswith(".trajectories")
            else _build_deployed_trajectories_table(ref)
        )
    )

    missing = store.list_missing_columns()["trajectories"]

    assert missing is not None
    assert "inclusion_probability" in missing
    assert "sampling_signals.cost_percentile" in missing
    assert "sampling_signals.has_error" not in missing


def test_an_unreachable_trajectories_table_is_none() -> None:
    def raise_missing_dataset(*_a: Any, **_k: Any) -> Any:
        """Fails as `get_table` does for a dataset that does not exist.

        Raises:
            RuntimeError: Always.
        """
        raise RuntimeError("no such dataset")

    store = _build_trajectory_store(raise_missing_dataset)

    assert store.list_missing_columns() == {
        "trajectories": None,
        "trajectory_payloads": None,
        "trajectory_payload_turns": None,
    }


def test_a_missing_trajectories_column_is_logged_as_an_error(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    table = _build_deployed_trajectories_table()
    table.schema = [f for f in table.schema if f.name != "sampling_weight"]
    store = _build_trajectory_store(
        lambda ref, *_a, **_k: (
            table
            if ref.endswith(".trajectories")
            else _build_deployed_trajectories_table(ref)
        )
    )
    monkeypatch.setattr(
        startup_checks, "_build_trajectory_store", lambda _cfg: store
    )

    with (
        caplog.at_level(logging.INFO),
        pytest.raises(RuntimeError, match="sampling_weight"),
    ):
        asyncio.run(startup_checks.check_trajectory_payloads_schema())

    assert "sampling_weight" in caplog.text
    assert any(record.levelno == logging.ERROR for record in caplog.records)


# --- what the checks log --------------------------------------------------- #


def test_a_missing_column_is_logged_as_an_error(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    store = _investigation_store(
        lambda *_a, **_k: _table_with(
            [c for c in list_snapshot_columns() if c != "counters"]
        )
    )
    monkeypatch.setattr(
        BigQueryInvestigationStore,
        "from_config",
        classmethod(lambda _cls, _cfg: store),
    )

    with caplog.at_level(logging.INFO):
        asyncio.run(startup_checks.check_investigations_schema())

    assert "counters" in caplog.text
    assert any(record.levelno == logging.ERROR for record in caplog.records)


def test_an_unreachable_table_does_not_read_as_drift(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """Local dev has neither dataset nor credentials; not a fault to report."""

    def explode(*_a: Any, **_k: Any) -> Any:
        raise RuntimeError("no credentials here")

    store = _investigation_store(explode)
    monkeypatch.setattr(
        BigQueryInvestigationStore,
        "from_config",
        classmethod(lambda _cls, _cfg: store),
    )

    with caplog.at_level(logging.INFO):
        asyncio.run(startup_checks.check_investigations_schema())

    assert not [r for r in caplog.records if r.levelno >= logging.ERROR]
    assert "skipping the schema check" in caplog.text


def test_a_check_that_cannot_even_build_its_store_does_not_raise(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """It runs in the lifespan: raising would stop the container serving."""

    def explode(*_a: Any, **_k: Any) -> Any:
        raise RuntimeError("no config")

    monkeypatch.setattr(
        BigQueryInvestigationStore, "from_config", classmethod(explode)
    )
    monkeypatch.setattr(startup_checks, "_build_insight_store", explode)
    monkeypatch.setattr(startup_checks, "_build_trajectory_store", explode)

    asyncio.run(startup_checks.check_investigations_schema())
    asyncio.run(startup_checks.check_insights_schema())
    asyncio.run(startup_checks.check_trajectory_payloads_schema())


def test_the_lifespan_runs_every_check(monkeypatch: pytest.MonkeyPatch) -> None:
    """A check nothing invokes reads as coverage and reports nothing."""
    from ambient_quality_agent import fast_api_app
    from fastapi import FastAPI

    ran: list[str] = []

    async def record(name: str) -> None:
        await asyncio.sleep(0)  # a real check awaits a thread; so does this
        ran.append(name)

    monkeypatch.setattr(
        fast_api_app,
        "check_investigations_schema",
        lambda: record("investigations"),
    )
    monkeypatch.setattr(
        fast_api_app, "check_insights_schema", lambda: record("insights")
    )
    monkeypatch.setattr(
        fast_api_app,
        "check_trajectory_payloads_schema",
        lambda: record("trajectory_payloads"),
    )
    # Everything the lifespan does after the checks, stubbed out.
    monkeypatch.setattr(fast_api_app, "attach_a2a_routes", mock.AsyncMock())
    monkeypatch.setattr(
        fast_api_app.chat_agent, "build_chat_agent", mock.MagicMock()
    )
    monkeypatch.setattr(fast_api_app, "_build_task_store", mock.MagicMock())
    monkeypatch.setattr(fast_api_app, "App", mock.MagicMock())
    monkeypatch.setattr(fast_api_app, "Runner", mock.MagicMock())
    monkeypatch.setattr(
        fast_api_app.services, "get_session_service", mock.MagicMock()
    )
    monkeypatch.setattr(
        fast_api_app.services, "get_artifact_service", mock.MagicMock()
    )

    async def drive() -> None:
        async with fast_api_app._lifespan(FastAPI()):
            pass

    asyncio.run(drive())

    assert ran == ["investigations", "insights", "trajectory_payloads"]
