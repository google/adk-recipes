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

"""Tests for the Cloud SQL SQLAlchemy Core table definitions.

Unit tests verify metadata structure, keys, constraints, and PostgreSQL DDL
compilation without a database. Tests marked ``postgres`` execute the DDL
against a live PostgreSQL instance via ``make test-postgres``.
"""

from __future__ import annotations

import datetime as dt
import os

import pytest
import sqlalchemy
from ambient_quality_agent.tools.sql import schema
from ambient_quality_agent.tools.sql.engine import SCHEMA
from sqlalchemy import text
from sqlalchemy.dialects import postgresql
from sqlalchemy.exc import IntegrityError
from sqlalchemy.schema import CreateIndex, CreateTable

EXPECTED_TABLES = {
    "observed_agents",
    "investigations",
    "insights",
    "insight_occurrences",
    "root_causes",
    "findings",
    "investigation_trajectories",
    "trajectories",
    "trajectory_feedback",
    "trajectory_feedback_snapshots",
    "agent_memories",
    "investigation_goals",
    "agent_conversation_tasks",
    "agent_conversations",
}


def test_metadata_contains_all_expected_tables() -> None:
    """Every expected table is registered in the shared aqa metadata."""
    actual = {table.name for table in schema.metadata.tables.values()}
    assert actual == EXPECTED_TABLES
    assert all(
        table.schema == SCHEMA for table in schema.metadata.tables.values()
    )


def test_primary_keys_match_contract() -> None:
    """Every table defines its expected single or composite primary key."""
    expected_pks: dict[str, list[str]] = {
        "observed_agents": ["observed_agent_key"],
        "investigations": ["investigation_id"],
        "insights": ["insight_id"],
        "insight_occurrences": ["occurrence_id"],
        "root_causes": ["root_cause_id"],
        "findings": ["finding_id"],
        "investigation_trajectories": ["investigation_id", "trajectory_id"],
        "trajectories": ["observed_agent_key", "trajectory_id"],
        "trajectory_feedback": ["feedback_id"],
        "trajectory_feedback_snapshots": [
            "observed_agent_key",
            "trajectory_id",
            "feedback_id",
        ],
        "agent_memories": ["observed_agent_key", "memory_id"],
        "investigation_goals": ["observed_agent_key", "goal_version_id"],
        "agent_conversation_tasks": ["task_id"],
        "agent_conversations": ["conversation_id"],
    }

    for table_name, pk_cols in expected_pks.items():
        table = schema.metadata.tables[f"{SCHEMA}.{table_name}"]
        actual_pk = [col.name for col in table.primary_key.columns]
        assert actual_pk == pk_cols, f"PK mismatch on {table_name}"


def test_foreign_keys_and_cascades() -> None:
    """Child tables enforce foreign keys and cascade deletes where required."""

    def _collect_fks(table_name: str) -> set[tuple[str, str, str | None]]:
        table = schema.metadata.tables[f"{SCHEMA}.{table_name}"]
        return {
            (
                fk.parent.name,
                fk.target_fullname,
                fk.ondelete,
            )
            for fk in table.foreign_keys
        }

    assert _collect_fks("investigations") == {
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("insight_occurrences") == {
        ("insight_id", f"{SCHEMA}.insights.insight_id", None),
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("trajectories") == {
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("investigation_trajectories") == {
        (
            "investigation_id",
            f"{SCHEMA}.investigations.investigation_id",
            "CASCADE",
        ),
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("root_causes") == {
        ("insight_id", f"{SCHEMA}.insights.insight_id", "CASCADE"),
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("findings") == {
        (
            "occurrence_id",
            f"{SCHEMA}.insight_occurrences.occurrence_id",
            "CASCADE",
        ),
    }
    assert _collect_fks("insights") == {
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
        ("merged_into_insight_id", f"{SCHEMA}.insights.insight_id", None),
    }
    assert _collect_fks("trajectory_feedback_snapshots") == {
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("agent_memories") == {
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }
    assert _collect_fks("investigation_goals") == {
        (
            "observed_agent_key",
            f"{SCHEMA}.observed_agents.observed_agent_key",
            None,
        ),
    }


def test_columns_carry_state_the_stores_round_trip() -> None:
    """Columns hold what the GCS and BigQuery stores keep today."""
    tables = schema.metadata.tables

    def _collect_columns(table_name: str) -> set[str]:
        return {col.name for col in tables[f"{SCHEMA}.{table_name}"].columns}

    assert {"progress", "warnings", "idempotency_key"} <= _collect_columns(
        "investigations"
    )
    assert {
        "attributed_agent_id",
        "first_seen_at",
        "last_seen_at",
    } <= _collect_columns("insights")
    assert "not_ingested_reason" in _collect_columns(
        "investigation_trajectories"
    )
    assert {"attributed_agent_id", "agent_revision"} <= _collect_columns(
        "findings"
    )
    assert {
        "observed_agent_key",
        "observed_agent_name",
        "observed_project_id",
        "detached_at",
    } <= _collect_columns("observed_agents")
    assert "conversation_id" in _collect_columns("agent_memories")
    assert "last_activated_at" in _collect_columns("investigation_goals")
    assert {"conversation_id", "task"} <= _collect_columns(
        "agent_conversation_tasks"
    )
    assert "history" not in _collect_columns("agent_conversation_tasks")
    assert {"conversation_id", "updated_at"} <= _collect_columns(
        "agent_conversations"
    )
    assert "created_at" not in _collect_columns("agent_conversations")


def test_postgresql_ddl_compiles_cleanly() -> None:
    """Every table and index compiles to valid PostgreSQL DDL."""
    dialect = postgresql.dialect()
    compiled_tables: dict[str, str] = {}
    compiled_indexes: dict[str, str] = {}

    for table in schema.metadata.sorted_tables:
        ddl = str(CreateTable(table).compile(dialect=dialect))
        compiled_tables[table.name] = ddl
        for index in table.indexes:
            idx_ddl = str(CreateIndex(index).compile(dialect=dialect))
            assert index.name is not None
            compiled_indexes[index.name] = idx_ddl

    assert len(compiled_tables) == len(EXPECTED_TABLES)
    assert "JSONB" in compiled_tables["trajectories"]
    assert "TEXT[]" in compiled_tables["insight_occurrences"]
    assert "DOUBLE PRECISION" in compiled_tables["trajectory_feedback"]

    # Specialized PostgreSQL indexes.
    assert (
        "USING gin" in compiled_indexes["ix_insight_occurrences_trajectory_ids"]
    )
    assert (
        "UNIQUE INDEX"
        in compiled_indexes["uq_investigation_goals_single_active"]
    )
    assert (
        "WHERE is_active IS TRUE"
        in (compiled_indexes["uq_investigation_goals_single_active"])
    )
    assert (
        "(observed_agent_key)"
        in compiled_indexes["uq_investigation_goals_single_active"]
    )
    assert (
        "WHERE status = 'scheduled'"
        in (compiled_indexes["ix_investigations_scheduled_due"])
    )
    assert "ix_insights_active_agent_last_seen" in compiled_indexes
    assert (
        "UNIQUE INDEX" in compiled_indexes["uq_investigations_idempotency_key"]
    )
    assert (
        "WHERE idempotency_key IS NOT NULL AND status != 'skipped'"
        in compiled_indexes["uq_investigations_idempotency_key"]
    )
    # Leading primary-key columns already index (observed_agent_key, trajectory_id).
    assert "ix_trajectory_feedback_snapshots_agent_traj" not in compiled_indexes
    assert "ix_trajectories_expire_at" in compiled_indexes
    # Conversation lookup and 90-day retention indexes.
    assert "ix_agent_conversation_tasks_conv_updated" in compiled_indexes
    assert "ix_agent_conversation_tasks_updated_at" in compiled_indexes
    assert "ix_agent_conversations_updated_at" in compiled_indexes


def test_insight_stats_view_sql_declares_expected_columns() -> None:
    """The insight_stats view SQL projects all expected aggregate columns."""
    sql = schema.INSIGHT_STATS_VIEW_SQL
    assert f"CREATE OR REPLACE VIEW {SCHEMA}.insight_stats AS" in sql
    assert "o.observed_agent_key," in sql
    for col in (
        "insight_id",
        "occurrence_count",
        "trajectory_count",
        "estimated_trajectory_count",
        "impact",
        "last_investigation_id",
        "last_investigation_at",
        "has_root_cause",
        "root_cause_conversation_ids",
    ):
        assert f"AS {col}" in sql
    # Root causes resolve merged ownership like occurrences do.
    assert "COALESCE(rm.merged_into_insight_id, rc.insight_id)" in sql
    assert "m.observed_agent_key = o.observed_agent_key" in sql


@pytest.mark.postgres
def test_schema_creates_in_postgres() -> None:
    """All 14 tables, indexes, and the insight_stats view apply cleanly on Postgres."""
    url = os.environ.get("AQA_DATABASE_URL")
    if not url:
        pytest.skip("AQA_DATABASE_URL not set")

    eng = sqlalchemy.create_engine(url)
    try:
        with eng.begin() as conn:
            conn.execute(text(f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE"))
            conn.execute(text(f"CREATE SCHEMA {SCHEMA}"))
        schema.metadata.create_all(eng)
        with eng.begin() as conn:
            conn.execute(text(schema.INSIGHT_STATS_VIEW_SQL))

        with eng.connect() as conn:
            tables = {
                row[0]
                for row in conn.execute(
                    text(
                        "SELECT table_name FROM information_schema.tables "
                        "WHERE table_schema = :s AND table_type = 'BASE TABLE'"
                    ),
                    {"s": SCHEMA},
                )
            }
            views = {
                row[0]
                for row in conn.execute(
                    text(
                        "SELECT table_name FROM information_schema.views "
                        "WHERE table_schema = :s"
                    ),
                    {"s": SCHEMA},
                )
            }

        assert EXPECTED_TABLES.issubset(tables)
        assert "insight_stats" in views

        now = dt.datetime.now(dt.UTC)
        with eng.begin() as conn:
            conn.execute(
                schema.observed_agents.insert(),
                [
                    {
                        "observed_agent_key": key,
                        "observed_agent_name": key,
                        "observed_project_id": "p",
                        "created_at": now,
                        "updated_at": now,
                        "config": {},
                    }
                    for key in ("agent-a", "agent-b")
                ],
            )

        # Progress and warnings JSONB round-trip, and idempotency keys are
        # unique across non-skipped sweeps while NULL keys and skipped audit
        # rows never conflict.
        with eng.begin() as conn:
            conn.execute(
                schema.investigations.insert(),
                [
                    {
                        "investigation_id": inv_id,
                        "observed_agent_key": "agent-a",
                        "status": status,
                        "trigger_type": "ambient",
                        "created_at": now,
                        "updated_at": now,
                        "idempotency_key": key,
                        "progress": {"stage": "review"},
                        "warnings": [],
                    }
                    for inv_id, status, key in (
                        ("inv-1", "running", "agent-a:100"),
                        ("inv-manual-1", "done", None),
                        ("inv-manual-2", "done", None),
                        ("inv-dup-skip", "skipped", "agent-a:100"),
                    )
                ],
            )
        with pytest.raises(IntegrityError), eng.begin() as conn:
            conn.execute(
                schema.investigations.insert(),
                {
                    "investigation_id": "inv-dup-active",
                    "observed_agent_key": "agent-a",
                    "status": "pending",
                    "trigger_type": "ambient",
                    "created_at": now,
                    "updated_at": now,
                    "idempotency_key": "agent-a:100",
                    "progress": {"stage": "init"},
                    "warnings": [],
                },
            )

        # One active goal per agent: each agent may have its own.
        with eng.begin() as conn:
            conn.execute(
                schema.investigation_goals.insert(),
                [
                    {
                        "observed_agent_key": agent,
                        "goal_version_id": goal_version_id,
                        "text": goal_version_id,
                        "created_at": now,
                        "is_active": active,
                    }
                    for agent, goal_version_id, active in (
                        ("agent-a", "g-old", False),
                        ("agent-a", "g-current", True),
                        ("agent-b", "g-current", True),
                    )
                ],
            )
        with pytest.raises(IntegrityError), eng.begin() as conn:
            conn.execute(
                schema.investigation_goals.insert(),
                {
                    "observed_agent_key": "agent-a",
                    "goal_version_id": "g-conflict",
                    "text": "conflict",
                    "created_at": now,
                    "is_active": True,
                },
            )

        # The same memory text (and so the same id) can be stored per agent.
        with eng.begin() as conn:
            conn.execute(
                schema.agent_memories.insert(),
                [
                    {
                        "observed_agent_key": agent,
                        "memory_id": "3f2a9c1b7e04",
                        "text": "same text",
                        "conversation_id": "conv-1",
                        "created_at": now,
                    }
                    for agent in ("agent-a", "agent-b")
                ],
            )

        # Cover merged ownership, no root cause, blank conversation IDs,
        # multiple occurrences with timestamp ties, empty trajectory arrays,
        # and exclusion of non-TRACKED or NULL insight_id rows.
        later = now + dt.timedelta(minutes=5)
        with eng.begin() as conn:
            conn.execute(
                schema.insights.insert(),
                [
                    {
                        "insight_id": insight_id,
                        "observed_agent_key": "agent-a",
                        "label": insight_id,
                        "status": "NEW",
                        "first_seen_at": now,
                        "last_seen_at": now,
                        "merged_into_insight_id": None,
                    }
                    for insight_id in (
                        "i-target",
                        "i-source",
                        "i-no-rc",
                        "i-blank-rc",
                        "i-rejected",
                    )
                ],
            )
            conn.execute(
                schema.insights.update()
                .where(schema.insights.c.insight_id == "i-source")
                .values(merged_into_insight_id="i-target", merged_at=now)
            )
            conn.execute(
                schema.insight_occurrences.insert(),
                [
                    {
                        "occurrence_id": "o-1",
                        "insight_id": "i-source",
                        "occurrence_state": "TRACKED",
                        "investigation_id": "inv-1",
                        "observed_agent_key": "agent-a",
                        "created_at": now,
                        "finding_count": 2,
                        "trajectory_ids": ["t-1", "t-2"],
                        "estimated_trajectory_count": None,
                    },
                    {
                        "occurrence_id": "o-2",
                        "insight_id": "i-target",
                        "occurrence_state": "TRACKED",
                        "investigation_id": "inv-2",
                        "observed_agent_key": "agent-a",
                        "created_at": later,
                        "finding_count": 1,
                        "trajectory_ids": ["t-3"],
                        "estimated_trajectory_count": 15.0,
                    },
                    {
                        "occurrence_id": "o-3",
                        "insight_id": "i-target",
                        "occurrence_state": "TRACKED",
                        "investigation_id": "inv-3",
                        "observed_agent_key": "agent-a",
                        "created_at": later,
                        "finding_count": 3,
                        "trajectory_ids": ["t-4", "t-5", "t-6"],
                        "estimated_trajectory_count": None,
                    },
                    {
                        "occurrence_id": "o-4",
                        "insight_id": "i-no-rc",
                        "occurrence_state": "TRACKED",
                        "investigation_id": "inv-1",
                        "observed_agent_key": "agent-a",
                        "created_at": now,
                        "finding_count": 1,
                        "trajectory_ids": ["t-7"],
                        "estimated_trajectory_count": None,
                    },
                    {
                        "occurrence_id": "o-5",
                        "insight_id": "i-blank-rc",
                        "occurrence_state": "TRACKED",
                        "investigation_id": "inv-1",
                        "observed_agent_key": "agent-a",
                        "created_at": now,
                        "finding_count": 0,
                        "trajectory_ids": [],
                        "estimated_trajectory_count": None,
                    },
                    {
                        "occurrence_id": "o-6",
                        "insight_id": "i-rejected",
                        "occurrence_state": "REJECTED",
                        "investigation_id": "inv-1",
                        "observed_agent_key": "agent-a",
                        "created_at": now,
                        "finding_count": 1,
                        "trajectory_ids": ["t-8"],
                        "estimated_trajectory_count": 5.0,
                    },
                    {
                        "occurrence_id": "o-7",
                        "insight_id": None,
                        "occurrence_state": "TRACKED",
                        "investigation_id": "inv-1",
                        "observed_agent_key": "agent-a",
                        "created_at": now,
                        "finding_count": 1,
                        "trajectory_ids": ["t-9"],
                        "estimated_trajectory_count": 5.0,
                    },
                ],
            )
            conn.execute(
                schema.root_causes.insert(),
                [
                    {
                        "root_cause_id": "rc-1",
                        "insight_id": "i-source",
                        "occurrence_id": "o-1",
                        "observed_agent_key": "agent-a",
                        "conversation_id": "conv-42",
                        "summary": "s",
                        "edits": [],
                        "created_at": now,
                    },
                    {
                        "root_cause_id": "rc-2",
                        "insight_id": "i-target",
                        "occurrence_id": "o-2",
                        "observed_agent_key": "agent-a",
                        "conversation_id": "conv-42",
                        "summary": "dup",
                        "edits": [],
                        "created_at": later,
                    },
                    {
                        "root_cause_id": "rc-3",
                        "insight_id": "i-target",
                        "occurrence_id": "o-3",
                        "observed_agent_key": "agent-a",
                        "conversation_id": "conv-99",
                        "summary": "second",
                        "edits": [],
                        "created_at": later,
                    },
                    {
                        "root_cause_id": "rc-4",
                        "insight_id": "i-target",
                        "occurrence_id": "o-3",
                        "observed_agent_key": "agent-a",
                        "conversation_id": "",
                        "summary": "blank",
                        "edits": [],
                        "created_at": later,
                    },
                    {
                        "root_cause_id": "rc-5",
                        "insight_id": "i-blank-rc",
                        "occurrence_id": "o-5",
                        "observed_agent_key": "agent-a",
                        "conversation_id": None,
                        "summary": "null conv",
                        "edits": [],
                        "created_at": now,
                    },
                    {
                        "root_cause_id": "rc-6",
                        "insight_id": "i-blank-rc",
                        "occurrence_id": "o-5",
                        "observed_agent_key": "agent-a",
                        "conversation_id": "",
                        "summary": "empty conv",
                        "edits": [],
                        "created_at": now,
                    },
                ],
            )
        with eng.connect() as conn:
            by_id = {
                row["insight_id"]: dict(row)
                for row in conn.execute(
                    text("SELECT * FROM aqa.insight_stats")
                ).mappings()
            }
        assert set(by_id) == {"i-target", "i-no-rc", "i-blank-rc"}

        target = by_id["i-target"]
        assert target["observed_agent_key"] == "agent-a"
        assert target["occurrence_count"] == 3
        assert target["trajectory_count"] == 6
        assert target["estimated_trajectory_count"] == 15.0
        assert target["impact"] == 20.0
        assert target["last_investigation_id"] == "inv-2"
        assert target["last_investigation_at"] == later
        assert target["has_root_cause"] is True
        assert set(target["root_cause_conversation_ids"]) == {
            "conv-42",
            "conv-99",
        }

        no_rc = by_id["i-no-rc"]
        assert no_rc["occurrence_count"] == 1
        assert no_rc["trajectory_count"] == 1
        assert no_rc["estimated_trajectory_count"] is None
        assert no_rc["impact"] == 1
        assert no_rc["has_root_cause"] is False
        assert no_rc["root_cause_conversation_ids"] == []

        blank_rc = by_id["i-blank-rc"]
        assert blank_rc["occurrence_count"] == 1
        assert blank_rc["trajectory_count"] == 0
        assert blank_rc["estimated_trajectory_count"] is None
        assert blank_rc["impact"] == 0
        assert blank_rc["has_root_cause"] is True
        assert blank_rc["root_cause_conversation_ids"] == []
    finally:
        with eng.begin() as conn:
            conn.execute(text(f"DROP VIEW IF EXISTS {SCHEMA}.insight_stats"))
        schema.metadata.drop_all(eng)
        eng.dispose()
