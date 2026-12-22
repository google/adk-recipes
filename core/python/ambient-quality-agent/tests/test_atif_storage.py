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

"""Storing ATIF bundles: version ranking, BigQuery rows, and the startup check
of the trajectory tables.

* **The latest version of a file wins** in both rank implementations
  (`compute_manifest_rank` and `PAYLOAD_PREFERENCE`), and rows without
  `source_updated_at` fall back to status and creation time.
* **The BigQuery rows** carry `subagent_path` as an array and the manifest's
  ATIF fields, and read back as written.
* **The startup check** stops an engine whose trajectory tables lack a column.

Offline: mock BigQuery clients.
"""

from __future__ import annotations

import asyncio
import dataclasses
import datetime as dt
import json
import logging
import random
import re
import sqlite3
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent import startup_checks
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.standalone.trajectories import (
    InMemoryTrajectoryReader,
    InMemoryTrajectoryStore,
)
from ambient_quality_agent.tools.trajectories.bigquery_reader import (
    PAYLOAD_PREFERENCE,
    BigQueryTrajectoryReader,
)
from ambient_quality_agent.tools.trajectories.bigquery_store import (
    BigQueryTrajectoryStore,
)
from ambient_quality_agent.tools.trajectories.bundles import (
    TrajectoryBundle,
    format_bundle,
)
from ambient_quality_agent.tools.trajectories.models import (
    INVESTIGATION_TRAJECTORY_FIELD_TO_COLUMN,
    IngestStatus,
    InvestigationTrajectory,
    TrajectoryAttachment,
    TrajectoryManifest,
    TrajectoryStatus,
    TrajectoryStep,
    list_columns,
)
from ambient_quality_agent.tools.trajectories.store import (
    compute_manifest_rank,
)

_AGENT = "watched-agent"
_OTHER = "other-agent"
_NOW = dt.datetime(2026, 6, 1, tzinfo=dt.UTC)
_MONDAY = _NOW
_FRIDAY = _NOW + dt.timedelta(days=4)


def _build_attachment(index: int = 0) -> TrajectoryAttachment:
    """Builds a minimal `TrajectoryAttachment` for ranking tests.

    Args:
        index: Zero-based part index used in the attachment location.

    Returns:
        A synthetic `TrajectoryAttachment` entry.
    """
    return TrajectoryAttachment(
        location=f"steps[0].message[{index}]",
        uri=f"gs://jobs/aqa-trajectory-files/agent/2026-06-01/{index:064x}",
        media_type="image/png",
        sha256=f"{index:064x}",
        size_bytes=16,
    )


def _build_manifest(
    *,
    status: TrajectoryStatus = TrajectoryStatus.INGESTED,
    created_at: dt.datetime = _NOW,
    source_updated_at: dt.datetime | None = None,
    steps: int = 1,
    agent: str = _AGENT,
    attachments: list[TrajectoryAttachment] | None = None,
) -> TrajectoryManifest:
    """Builds a `TrajectoryManifest` for ranking and storage tests.

    Args:
        status: Manifest ingestion status.
        created_at: Ingestion timestamp.
        source_updated_at: Source modification timestamp for ATIF manifests.
        steps: Recorded step count.
        agent: Observed agent key.
        attachments: Copied attachments stored with the manifest, or None.

    Returns:
        The built `TrajectoryManifest`.
    """
    return TrajectoryManifest(
        observed_agent_key=agent,
        trajectory_id="runs/1/agent/trajectory.json",
        created_at=created_at,
        status=status,
        step_count=steps,
        trajectory_format="atif" if source_updated_at else None,
        source_updated_at=source_updated_at,
        attachments=attachments,
    )


def _build_bundle(manifest: TrajectoryManifest) -> TrajectoryBundle:
    """Builds a `TrajectoryBundle` with synthetic steps matching `manifest`.

    Args:
        manifest: Manifest describing the trajectory and its `step_count`.

    Returns:
        A `TrajectoryBundle` carrying `manifest` and `manifest.step_count` steps.
    """
    return TrajectoryBundle(
        manifest=manifest,
        steps=tuple(
            TrajectoryStep(
                observed_agent_key=manifest.observed_agent_key,
                trajectory_id=manifest.trajectory_id,
                subagent_path=[],
                step_index=index,
                created_at=manifest.created_at,
                step={"step_id": index + 1},
            )
            for index in range(manifest.step_count)
        ),
    )


# --- the latest version of a file wins ------------------------------------- #

_RANKED = [
    pytest.param(
        _build_manifest(source_updated_at=_FRIDAY, created_at=_FRIDAY, steps=9),
        _build_manifest(source_updated_at=_MONDAY, created_at=_MONDAY, steps=4),
        id="a rewritten file replaces the earlier copy",
    ),
    pytest.param(
        _build_manifest(
            source_updated_at=_FRIDAY,
            created_at=_FRIDAY,
            status=TrajectoryStatus.PARTIAL,
        ),
        _build_manifest(source_updated_at=_MONDAY, created_at=_MONDAY),
        id="the later version wins even when partial",
    ),
    pytest.param(
        _build_manifest(source_updated_at=_MONDAY, created_at=_FRIDAY),
        _build_manifest(
            source_updated_at=_MONDAY,
            created_at=_MONDAY,
            status=TrajectoryStatus.PARTIAL,
        ),
        id="one version: ingested over partial",
    ),
    pytest.param(
        _build_manifest(source_updated_at=_MONDAY, created_at=_MONDAY),
        _build_manifest(source_updated_at=_MONDAY, created_at=_FRIDAY),
        id="one version: the earliest copy",
    ),
    pytest.param(
        _build_manifest(created_at=_FRIDAY),
        _build_manifest(created_at=_MONDAY, status=TrajectoryStatus.PARTIAL),
        id="other sources: a whole copy over an earlier partial one",
    ),
    pytest.param(
        _build_manifest(created_at=_MONDAY),
        _build_manifest(created_at=_FRIDAY, status=TrajectoryStatus.PARTIAL),
        id="other sources: a later partial copy does not downgrade",
    ),
    pytest.param(
        _build_manifest(created_at=_MONDAY),
        _build_manifest(created_at=_FRIDAY),
        id="other sources: two of a kind keep the earlier",
    ),
    pytest.param(
        _build_manifest(created_at=_FRIDAY, attachments=[_build_attachment(0)]),
        _build_manifest(created_at=_MONDAY, attachments=[]),
        id="other sources: a sweep with attachments replaces an earlier preview without",
    ),
    pytest.param(
        _build_manifest(
            created_at=_FRIDAY,
            status=TrajectoryStatus.PARTIAL,
            attachments=[_build_attachment(0)],
        ),
        _build_manifest(created_at=_MONDAY, attachments=[]),
        id="other sources: a partial sweep with attachments replaces an earlier preview without",
    ),
]


@pytest.mark.parametrize(("winner", "loser"), _RANKED)
def test_the_python_rank_prefers_the_winner(
    winner: TrajectoryManifest, loser: TrajectoryManifest
) -> None:
    assert compute_manifest_rank(winner) < compute_manifest_rank(loser)


@pytest.mark.parametrize(("winner", "loser"), _RANKED)
def test_the_in_memory_store_keeps_the_winner_in_either_order(
    winner: TrajectoryManifest, loser: TrajectoryManifest
) -> None:
    for first, second in ((winner, loser), (loser, winner)):
        backing = InMemoryStore()
        store = InMemoryTrajectoryStore(backing, observed_agent_key=_AGENT)
        store.record_trajectory_bundles([_build_bundle(first)])
        store.record_trajectory_bundles([_build_bundle(second)])

        kept = backing.trajectory_bundles[_AGENT, winner.trajectory_id]
        assert kept.manifest == winner


def test_a_naive_source_time_ranks_as_utc() -> None:
    aware = _build_manifest(source_updated_at=_FRIDAY)
    naive = _build_manifest(source_updated_at=_FRIDAY.replace(tzinfo=None))

    assert compute_manifest_rank(aware) == compute_manifest_rank(naive)


def _rank_in_sql(manifests: list[TrajectoryManifest]) -> TrajectoryManifest:
    """Picks the copy the reader's SQL picks, running `PAYLOAD_PREFERENCE`.

    SQLite orders `NULLS LAST` and booleans as BigQuery does; times are
    stored as UTC text of one fixed width, which sorts as the instants do.

    Args:
        manifests: The stored copies.

    Returns:
        The copy the `ORDER BY` puts first.
    """

    def format_utc_text(moment: dt.datetime | None) -> str | None:
        """Formats a timestamp as fixed-width UTC text for SQLite ordering.

        Args:
            moment: Timestamp to format, or None.

        Returns:
            ISO-like UTC string sortable by instant, or None.
        """
        if moment is None:
            return None
        if moment.tzinfo is None:
            moment = moment.replace(tzinfo=dt.UTC)
        return moment.astimezone(dt.UTC).strftime("%Y-%m-%dT%H:%M:%S.%f")

    connection = sqlite3.connect(":memory:")

    def query_json_array(raw: str | None) -> str | None:
        if raw is None:
            return None
        parsed = json.loads(raw)
        return json.dumps(parsed) if isinstance(parsed, list) else None

    def array_length(raw: str | None) -> int | None:
        if raw is None:
            return None
        return len(json.loads(raw))

    connection.create_function("JSON_QUERY_ARRAY", 1, query_json_array)
    connection.create_function("ARRAY_LENGTH", 1, array_length)
    connection.execute(
        "CREATE TABLE payloads (row INTEGER, source_updated_at TEXT, "
        "attachments TEXT, status TEXT, created_at TEXT)"
    )
    connection.executemany(
        "INSERT INTO payloads VALUES (?, ?, ?, ?, ?)",
        [
            (
                index,
                format_utc_text(manifest.source_updated_at),
                json.dumps(
                    [
                        item.model_dump(mode="json")
                        for item in manifest.attachments
                    ]
                )
                if manifest.attachments is not None
                else None,
                manifest.status.value,
                format_utc_text(manifest.created_at),
            )
            for index, manifest in enumerate(manifests)
        ],
    )
    (row,) = connection.execute(
        f"SELECT row FROM payloads ORDER BY {PAYLOAD_PREFERENCE} LIMIT 1"  # noqa: S608 - a constant clause
    ).fetchone()
    return manifests[row]


def test_both_rank_implementations_pick_the_same_copy() -> None:
    """The SQL `PAYLOAD_PREFERENCE` and the Python `compute_manifest_rank` are
    one rule in two spellings; random sets of copies hold them to it."""
    generator = random.Random(1155)
    zones = [dt.UTC, dt.timezone(dt.timedelta(hours=5)), None]

    def pick_moment() -> dt.datetime:
        """Draws a random nearby timestamp with a random timezone or None.

        Returns:
            A naive or timezone-aware datetime near `_NOW`.
        """
        value = _NOW + dt.timedelta(
            seconds=generator.randrange(4), microseconds=generator.randrange(3)
        )
        zone = generator.choice(zones)
        return (
            value.replace(tzinfo=None)
            if zone is None
            else value.astimezone(zone)
        )

    for _ in range(2000):
        manifests = [
            _build_manifest(
                status=generator.choice(list(TrajectoryStatus)),
                created_at=pick_moment().replace(tzinfo=dt.UTC)
                if generator.random() < 0.5
                else _NOW + dt.timedelta(seconds=generator.randrange(4)),
                source_updated_at=pick_moment()
                if generator.random() < 0.6
                else None,
                attachments=(
                    None
                    if generator.random() < 0.3
                    else [
                        _build_attachment(idx)
                        for idx in range(generator.randrange(3))
                    ]
                ),
            )
            for _ in range(generator.randrange(1, 6))
        ]

        in_python = min(manifests, key=compute_manifest_rank)
        in_sql = _rank_in_sql(manifests)

        assert compute_manifest_rank(in_sql) == compute_manifest_rank(in_python)


def test_a_path_shaped_id_is_kept_per_agent() -> None:
    """An ATIF id defaults to the file's path under the prefix, which two
    agents can share."""
    backing = InMemoryStore()
    for agent, steps in ((_AGENT, 1), (_OTHER, 4)):
        InMemoryTrajectoryStore(
            backing, observed_agent_key=agent
        ).record_trajectory_bundles(
            [_build_bundle(_build_manifest(agent=agent, steps=steps))]
        )

    trajectory_id = "runs/1/agent/trajectory.json"
    for agent, steps in ((_AGENT, 1), (_OTHER, 4)):
        found = InMemoryTrajectoryReader(
            backing, observed_agent_key=agent
        ).get_trajectory_bundles([trajectory_id])
        assert found[trajectory_id].manifest.step_count == steps


# --- BigQuery rows ----------------------------------------------------------- #

_ATTACHMENT = TrajectoryAttachment(
    location="steps[0].message[1]",
    uri="gs://jobs/aqa-trajectory-files/watched-agent/2026-06-01/cd",
    media_type="image/png",
    sha256="cd",
    size_bytes=3,
)


def _build_atif_bundle() -> TrajectoryBundle:
    """Builds a sample ATIF `TrajectoryBundle` with a nested subagent step.

    Returns:
        An ATIF `TrajectoryBundle` with root and nested subagent steps.
    """
    manifest = TrajectoryManifest(
        observed_agent_key=_AGENT,
        trajectory_id="root-1",
        created_at=_NOW,
        status=TrajectoryStatus.INGESTED,
        step_count=2,
        trajectory_format="atif",
        header={
            "schema_version": "ATIF-v1.7",
            "agent": {"name": "a"},
            "subagent_trajectories": [
                {
                    "trajectory_id": "qa",
                    "subagent_trajectories": [{"trajectory_id": "qa/inner"}],
                }
            ],
        },
        source_uri="gs://bucket/runs/1/agent/trajectory.json",
        source_updated_at=_FRIDAY,
        attachments=[_ATTACHMENT],
    )
    return TrajectoryBundle(
        manifest=manifest,
        steps=(
            TrajectoryStep(
                observed_agent_key=_AGENT,
                trajectory_id="root-1",
                subagent_path=[],
                step_index=0,
                created_at=_NOW,
                step={"step_id": 1, "message": "root step"},
            ),
            TrajectoryStep(
                observed_agent_key=_AGENT,
                trajectory_id="root-1",
                subagent_path=["qa", "qa/inner"],
                step_index=0,
                created_at=_NOW,
                step={"step_id": 1, "message": "nested subagent step"},
            ),
        ),
    )


def _collect_written_rows(
    bundle: TrajectoryBundle,
) -> dict[str, list[dict[str, Any]]]:
    """Records `bundle` against a mocked BigQuery client and returns loaded rows.

    Args:
        bundle: Trajectory bundle to write.

    Returns:
        Mapping from table name to the JSON rows passed to `load_table_from_json`.
    """
    client = mock.MagicMock()
    BigQueryTrajectoryStore(
        client=client,
        project_id="p",
        dataset="d",
        observed_agent_key=_AGENT,
    ).record_trajectory_bundles([bundle])
    return {
        call.args[1].rsplit(".", 1)[-1]: call.args[0]
        for call in client.load_table_from_json.call_args_list
    }


def test_the_store_writes_the_atif_columns() -> None:
    rows = _collect_written_rows(_build_atif_bundle())

    manifest = rows["trajectory_payloads"][0]
    assert manifest["trajectory_format"] == "atif"
    assert manifest["header"] == {
        "schema_version": "ATIF-v1.7",
        "agent": {"name": "a"},
        "subagent_trajectories": [
            {
                "trajectory_id": "qa",
                "subagent_trajectories": [{"trajectory_id": "qa/inner"}],
            }
        ],
    }
    assert manifest["source_uri"] == "gs://bucket/runs/1/agent/trajectory.json"
    assert manifest["source_updated_at"] == _FRIDAY.isoformat()
    assert "raw_uri" not in manifest
    assert "raw_sha256" not in manifest
    assert manifest["attachments"] == [_ATTACHMENT.model_dump(mode="json")]
    assert manifest["agents"] is None
    assert [
        row["subagent_path"] for row in rows["trajectory_payload_turns"]
    ] == [
        [],
        ["qa", "qa/inner"],
    ]


def test_an_agentdata_bundle_leaves_the_new_columns_out() -> None:
    """BigQuery loads an explicit `None` into a JSON column as JSON `null`; an
    omitted key loads as SQL NULL."""
    bundle = _build_bundle(_build_manifest())
    bundle = dataclasses.replace(
        bundle,
        steps=tuple(
            step.model_copy(update={"subagent_path": None})
            for step in bundle.steps
        ),
    )

    rows = _collect_written_rows(bundle)

    assert set(rows["trajectory_payloads"][0]) == {
        "agent_name",
        "trajectory_id",
        "created_at",
        "status",
        "turn_count",
        "agents",
        "agent_revision",
    }
    assert set(rows["trajectory_payload_turns"][0]) == {
        "agent_name",
        "trajectory_id",
        "turn_index",
        "created_at",
        "turn",
    }


def test_an_atif_root_keeps_its_empty_subagent_path() -> None:
    rows = _collect_written_rows(_build_atif_bundle())

    assert rows["trajectory_payload_turns"][0]["subagent_path"] == []


@pytest.mark.parametrize(
    "stored",
    [
        pytest.param({}, id="a key absent from the row"),
        pytest.param(
            {"subagent_path": None, "header": None, "attachments": None},
            id="SQL NULL or JSON null, both None in the client",
        ),
    ],
)
def test_an_agentdata_row_reads_back_whatever_null_it_holds(
    stored: dict[str, Any],
) -> None:
    """A row that lacks the ATIF columns and a row that holds null in them
    both read as `AgentData`."""
    row = {
        "agent_name": _AGENT,
        "trajectory_id": "s1",
        "created_at": _NOW,
        "status": "ingested",
        "turn_count": 1,
        "agents": None,
        "agent_revision": None,
        "turn_index": 0,
        "turn": {"turn_index": 0},
        **stored,
    }
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [row]
    reader = BigQueryTrajectoryReader(
        client=client, project_id="p", dataset="d", observed_agent_key=_AGENT
    )

    bundle = reader.get_trajectory_bundles(["s1"])["s1"]

    assert bundle.manifest.trajectory_format is None
    assert bundle.manifest.header is None
    assert bundle.manifest.attachments is None
    assert [step.subagent_path for step in bundle.steps] == [None]
    assert "format" not in format_bundle("s1", bundle)


def _read_back(bundle: TrajectoryBundle) -> tuple[TrajectoryBundle, str]:
    """Serves the rows the store wrote through the reader, as BigQuery would.

    The rows come back in the order the query's final `ORDER BY` gives:
    `TO_JSON_STRING(subagent_path)` sorts `["zeta"]` before the root's `[]`.

    Args:
        bundle: The bundle to write and read.

    Returns:
        The bundle the reader built, and the SQL it ran.
    """
    rows = _collect_written_rows(bundle)
    manifest = rows["trajectory_payloads"][0]
    joined = sorted(
        (
            {
                **manifest,
                "created_at": bundle.manifest.created_at,
                "source_updated_at": bundle.manifest.source_updated_at,
                "subagent_path": turn["subagent_path"],
                "turn_index": turn["turn_index"],
                "turn": turn["turn"],
            }
            for turn in rows["trajectory_payload_turns"]
        ),
        key=lambda row: (
            json.dumps(row["subagent_path"], separators=(",", ":")),
            row["turn_index"],
        ),
    )
    client = mock.MagicMock()
    client.query.return_value.result.return_value = joined
    found = BigQueryTrajectoryReader(
        client=client, project_id="p", dataset="d", observed_agent_key=_AGENT
    ).get_trajectory_bundles([bundle.manifest.trajectory_id])
    return found[bundle.manifest.trajectory_id], client.query.call_args.args[0]


def test_an_atif_bundle_reads_back_as_written() -> None:
    bundle = _build_atif_bundle()

    read, _ = _read_back(bundle)

    assert read.manifest == bundle.manifest
    assert sorted(
        read.steps, key=lambda s: (s.subagent_path or [], s.step_index)
    ) == sorted(
        bundle.steps, key=lambda s: (s.subagent_path or [], s.step_index)
    )
    formatted = format_bundle("root-1", read)
    assert formatted["atif"]["steps"] == [
        {"step_id": 1, "message": "root step"}
    ]
    nested = formatted["atif"]["subagent_trajectories"][0][
        "subagent_trajectories"
    ][0]
    assert nested["steps"] == [
        {"step_id": 1, "message": "nested subagent step"}
    ]


def _extract_clause(sql: str, cte: str, keyword: str) -> list[str]:
    """Extracts the comma-separated terms after `keyword` in one CTE's window.

    Args:
        sql: The query.
        cte: The CTE name, such as `picked_turns`.
        keyword: `PARTITION BY` or `ORDER BY`.

    Returns:
        The terms, whitespace-normalized.
    """
    body = sql.split(f"{cte} AS (", 1)[1].split("\n)", 1)[0]
    match = re.search(
        rf"{keyword}\s+(.*?)\s+(?:ORDER BY|\) = 1)", body, flags=re.DOTALL
    )
    assert match is not None, f"no {keyword} in {cte}"
    terms, depth, current = [], 0, ""
    for char in match.group(1):
        depth += {"(": 1, ")": -1}.get(char, 0)
        if char == "," and depth == 0:
            terms.append(" ".join(current.split()))
            current = ""
        else:
            current += char
    return [*terms, " ".join(current.split())]


def test_the_reader_keys_and_orders_steps_by_subagent_path() -> None:
    """Two trajectories of one document both have a step 0: deduplicating
    without the path would drop one of them."""
    _, sql = _read_back(_build_atif_bundle())

    assert set(_extract_clause(sql, "picked_turns", "PARTITION BY")) == {
        "agent_name",
        "trajectory_id",
        "created_at",
        "turn_index",
        "TO_JSON_STRING(subagent_path)",
    }
    assert _extract_clause(sql, "chosen", "PARTITION BY") == [
        "agent_name",
        "trajectory_id",
    ]
    assert _extract_clause(sql, "chosen", "ORDER BY") == [
        term.strip() for term in PAYLOAD_PREFERENCE.split(",")
    ]
    assert sql.rstrip().endswith(
        "ORDER BY c.trajectory_id, t.subagent_key, t.turn_index"
    )
    for column in list_columns(TrajectoryManifest):
        assert column in sql
    for column in list_columns(TrajectoryStep):
        assert column in sql


def test_the_reader_selects_and_reads_ingest_reason() -> None:
    row = {
        "run_id": "inv-1",
        "agent_name": _AGENT,
        "trajectory_id": "bad.atif.json",
        "created_at": _NOW,
        "source": "atif_files",
        "source_session_id": None,
        "source_trace_ids": [],
        "ingest_status": IngestStatus.NOT_INGESTED.value,
        "ingest_reason": "invalid JSON",
        "outcome": "not_ingested",
    }
    client = mock.MagicMock()
    client.query.side_effect = [
        mock.MagicMock(**{"result.return_value": [{"total": 1}]}),
        mock.MagicMock(**{"result.return_value": [row]}),
        mock.MagicMock(**{"result.return_value": [row]}),
    ]
    reader = BigQueryTrajectoryReader(
        client=client, project_id="p", dataset="d", observed_agent_key=_AGENT
    )

    listed, total = reader.list_investigation_trajectories(limit=10, offset=0)
    fetched = reader.get_investigation_trajectories(
        [("inv-1", "bad.atif.json")]
    )

    assert total == 1
    assert listed[0].ingest_reason == "invalid JSON"
    assert fetched[("inv-1", "bad.atif.json")].ingest_reason == "invalid JSON"
    assert "t.ingest_reason" in client.query.call_args_list[1].args[0]
    assert "t.ingest_reason" in client.query.call_args_list[2].args[0]


# --- the startup check -------------------------------------------------------- #


@dataclasses.dataclass
class _Field:
    name: str
    fields: list[_Field] = dataclasses.field(default_factory=list)


def _build_trajectory_store(get_table: Any) -> BigQueryTrajectoryStore:
    """Builds a `BigQueryTrajectoryStore` backed by a mock client.

    Args:
        get_table: Callable bound to `client.get_table`.

    Returns:
        A `BigQueryTrajectoryStore` using the mocked client.
    """
    client = mock.MagicMock()
    client.get_table = get_table
    return BigQueryTrajectoryStore(
        client=client, project_id="p", dataset="d", observed_agent_key="a"
    )


def _build_deployed_get_table(drop: str | None = None) -> Any:
    """Builds a fake `client.get_table` returning all declared columns minus `drop`.

    Args:
        drop: Optional column name to omit from the simulated BigQuery schema.

    Returns:
        A callable matching `bigquery.Client.get_table`.
    """
    from ambient_quality_agent.tools.trajectories.models import SamplingSignals

    def get_table(ref: str, **_kwargs: Any) -> Any:
        """Returns a mock BigQuery table schema for `ref`.

        Args:
            ref: Fully qualified table reference string.
            **_kwargs: Ignored keyword arguments.

        Returns:
            Mock table carrying the simulated `schema` fields.
        """
        table = mock.MagicMock()
        if ref.endswith(".trajectories"):
            columns = list_columns(
                InvestigationTrajectory,
                INVESTIGATION_TRAJECTORY_FIELD_TO_COLUMN,
            )
            table.schema = [
                _Field(
                    name,
                    [_Field(f) for f in SamplingSignals.model_fields]
                    if name == "sampling_signals"
                    else [],
                )
                for name in columns
                if name != drop
            ]
            return table
        if ref.endswith("trajectory_payloads"):
            columns = list_columns(TrajectoryManifest)
        else:
            columns = list_columns(TrajectoryStep)
        table.schema = [_Field(name) for name in columns if name != drop]
        return table

    return get_table


def test_tables_with_every_column_report_nothing_missing() -> None:
    assert _build_trajectory_store(
        _build_deployed_get_table()
    ).list_missing_columns() == {
        "trajectories": [],
        "trajectory_payloads": [],
        "trajectory_payload_turns": [],
    }


def test_a_missing_column_stops_startup_naming_it(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """Rollout order: Terraform adds the columns before the engine runs, and
    an engine deployed first fails here rather than at every sweep's write."""
    store = _build_trajectory_store(
        _build_deployed_get_table(drop="subagent_path")
    )
    monkeypatch.setattr(
        startup_checks, "_build_trajectory_store", lambda _cfg: store
    )

    with (
        caplog.at_level(logging.ERROR),
        pytest.raises(
            RuntimeError,
            match="trajectory_payload_turns is missing column\\(s\\) subagent_path",
        ),
    ):
        asyncio.run(startup_checks.check_trajectory_payloads_schema())

    assert "subagent_path" in caplog.text


def test_a_trajectories_table_without_ingest_reason_stops_startup(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    store = _build_trajectory_store(
        _build_deployed_get_table(drop="ingest_reason")
    )
    monkeypatch.setattr(
        startup_checks, "_build_trajectory_store", lambda _cfg: store
    )

    with pytest.raises(
        RuntimeError,
        match="trajectories is missing column\\(s\\) ingest_reason",
    ):
        asyncio.run(startup_checks.check_trajectory_payloads_schema())


def test_an_unreachable_payload_table_does_not_stop_startup(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    def explode(*_a: Any, **_k: Any) -> Any:
        """Simulates an unreachable BigQuery client.

        Args:
            *_a: Ignored positional arguments.
            **_k: Ignored keyword arguments.

        Raises:
            RuntimeError: Always raised to simulate missing credentials.
        """
        raise RuntimeError("no credentials here")

    store = _build_trajectory_store(explode)
    monkeypatch.setattr(
        startup_checks, "_build_trajectory_store", lambda _cfg: store
    )

    with caplog.at_level(logging.INFO):
        asyncio.run(startup_checks.check_trajectory_payloads_schema())

    assert "skipping the schema check" in caplog.text


def test_one_unreachable_table_does_not_mask_missing_columns_in_another(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    deployed = _build_deployed_get_table(drop="subagent_path")

    def fail_trajectories_table(ref: str, **_kwargs: Any) -> Any:
        """Raises on `.trajectories` and delegates all other table lookups.

        Args:
            ref: Fully qualified table reference string.
            **_kwargs: Ignored keyword arguments.

        Returns:
            Mock table from `deployed` for non-trajectories tables.

        Raises:
            RuntimeError: When `ref` targets the `trajectories` table.
        """
        if ref.endswith(".trajectories"):
            raise RuntimeError("temporarily unreachable")
        return deployed(ref)

    store = _build_trajectory_store(fail_trajectories_table)
    monkeypatch.setattr(
        startup_checks, "_build_trajectory_store", lambda _cfg: store
    )

    with pytest.raises(
        RuntimeError,
        match="trajectory_payload_turns is missing column\\(s\\) subagent_path",
    ):
        asyncio.run(startup_checks.check_trajectory_payloads_schema())


def test_a_check_that_cannot_build_its_store_does_not_stop_startup(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def explode(*_a: Any, **_k: Any) -> Any:
        """Simulates a failing store factory during startup checks.

        Args:
            *_a: Ignored positional arguments.
            **_k: Ignored keyword arguments.

        Raises:
            RuntimeError: Always raised to simulate missing configuration.
        """
        raise RuntimeError("no config")

    monkeypatch.setattr(startup_checks, "_build_trajectory_store", explode)

    asyncio.run(startup_checks.check_trajectory_payloads_schema())
