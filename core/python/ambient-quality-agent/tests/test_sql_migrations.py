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

"""Tests for the Alembic migration infrastructure.

Unit tests mock alembic to verify wiring. Integration tests (marked
``@pytest.mark.postgres``) run against Docker PostgreSQL and verify
that the migration creates all tables and the view.
"""

from __future__ import annotations

import os
import types
from pathlib import Path
from typing import TYPE_CHECKING

import pytest
from ambient_quality_agent.tools.sql import engine as engine_module
from ambient_quality_agent.tools.sql.engine import SCHEMA

if TYPE_CHECKING:
    from collections.abc import Iterator


# ---------------------------------------------------------------------------
# Unit tests (no database required)
# ---------------------------------------------------------------------------


def test_run_migrations_calls_alembic_upgrade(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """run_migrations() calls alembic upgrade head with the right config."""
    from alembic.config import Config as AlembicConfig
    from ambient_quality_agent.tools.sql import migrations as migrations_module

    captured_cfg: list[AlembicConfig] = []
    calls: list[tuple[str, str]] = []

    def _fake_upgrade(cfg: AlembicConfig, revision: str) -> None:
        captured_cfg.append(cfg)
        calls.append(("upgrade", revision))

    monkeypatch.setattr(migrations_module.command, "upgrade", _fake_upgrade)

    migrations_module.run_migrations()

    assert calls == [("upgrade", "head")]
    assert len(captured_cfg) == 1
    config_file = captured_cfg[0].config_file_name or ""
    script_loc = captured_cfg[0].get_main_option("script_location") or ""
    assert config_file.endswith("alembic.ini")
    assert script_loc.endswith("alembic")
    assert Path(config_file).is_file()
    assert Path(script_loc).is_dir()


def test_startup_checks_call_migrations(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """run_startup_checks() calls run_migrations() after schema creation."""
    from ambient_quality_agent.tools.sql import migrations as migrations_module
    from ambient_quality_agent.tools.sql import startup as startup_module

    calls: list[str] = []

    # Stub the engine so SELECT 1 and CREATE SCHEMA work without a database.
    class _FakeResult:
        def scalar(self) -> int:
            return 1

        def close(self) -> None:
            pass

    class _FakeConn:
        def execute(self, stmt: object, *_a: object, **_kw: object) -> object:
            sql = str(stmt)
            if "CREATE SCHEMA" in sql:
                calls.append("create_schema")
            return _FakeResult()

        def commit(self) -> None:
            calls.append("commit")

        def __enter__(self) -> _FakeConn:
            return self

        def __exit__(self, *_a: object) -> None:
            pass

    class _FakeEngine:
        def connect(self) -> _FakeConn:
            return _FakeConn()

    monkeypatch.setattr(engine_module, "_engine", _FakeEngine())
    monkeypatch.setattr(
        migrations_module,
        "run_migrations",
        lambda: calls.append("run_migrations"),
    )

    startup_module.run_startup_checks()

    assert calls == ["create_schema", "commit", "run_migrations"]


# ---------------------------------------------------------------------------
# Integration tests (require Docker PostgreSQL via `make test-postgres`)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestMigrationsWithPostgres:
    """Tests that run Alembic migrations against a real PostgreSQL."""

    @pytest.fixture(autouse=True)
    def _reset_engine(self) -> Iterator[None]:
        """Build a fresh engine and clean up after each test."""
        original_engine = engine_module._engine
        original_connector = engine_module._connector
        engine_module._engine = None
        engine_module._connector = None
        yield
        # Drop the aqa schema so each test starts clean.
        if engine_module._engine is not None:
            from sqlalchemy import text

            with engine_module._engine.connect() as conn:
                conn.execute(text(f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE"))
                conn.commit()
            engine_module._engine.dispose()
        engine_module._engine = original_engine
        engine_module._connector = original_connector

    def _build_engine(self) -> None:
        """Build the engine from AQA_DATABASE_URL and clean up any leftover schema."""
        url = os.environ.get("AQA_DATABASE_URL")
        if not url:
            pytest.skip("AQA_DATABASE_URL not set")
        fake_cfg = types.SimpleNamespace(
            cloudsql_instance="",
            cloudsql_database="aqa",
            cloudsql_user="",
            database_url=url,
        )
        eng = engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]
        from sqlalchemy import text

        with eng.connect() as conn:
            conn.execute(text(f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE"))
            conn.commit()

    def test_migration_creates_all_tables(self) -> None:
        """The initial migration creates all 14 tables."""
        from ambient_quality_agent.tools.sql.startup import run_startup_checks

        self._build_engine()
        run_startup_checks()

        from sqlalchemy import text

        eng = engine_module.get_engine()
        with eng.connect() as conn:
            result = conn.execute(
                text(
                    "SELECT table_name FROM information_schema.tables "
                    "WHERE table_schema = :s AND table_type = 'BASE TABLE' "
                    "ORDER BY table_name"
                ),
                {"s": SCHEMA},
            )
            tables = sorted(row[0] for row in result)

        expected = sorted(
            [
                "agent_conversation_tasks",
                "agent_conversations",
                "agent_memories",
                "alembic_version",
                "findings",
                "insight_occurrences",
                "insights",
                "investigation_goals",
                "investigation_trajectories",
                "investigations",
                "observed_agents",
                "root_causes",
                "trajectories",
                "trajectory_feedback",
                "trajectory_feedback_snapshots",
            ]
        )
        assert tables == expected

    def test_migration_creates_insight_stats_view(self) -> None:
        """The initial migration creates the insight_stats view."""
        from ambient_quality_agent.tools.sql.startup import run_startup_checks

        self._build_engine()
        run_startup_checks()

        from sqlalchemy import text

        eng = engine_module.get_engine()
        with eng.connect() as conn:
            result = conn.execute(
                text(
                    "SELECT table_name FROM information_schema.views "
                    "WHERE table_schema = :s"
                ),
                {"s": SCHEMA},
            )
            views = [row[0] for row in result]

        assert "insight_stats" in views

    def test_migration_is_idempotent(self) -> None:
        """Running migrations twice succeeds without errors."""
        from ambient_quality_agent.tools.sql.startup import run_startup_checks

        self._build_engine()
        run_startup_checks()
        # Second run should be a no-op.
        from ambient_quality_agent.tools.sql.migrations import run_migrations

        run_migrations()

    def test_alembic_version_is_recorded(self) -> None:
        """After migration, alembic_version records revision '001'."""
        from ambient_quality_agent.tools.sql.startup import run_startup_checks

        self._build_engine()
        run_startup_checks()

        from sqlalchemy import text

        eng = engine_module.get_engine()
        with eng.connect() as conn:
            result = conn.execute(
                text(f"SELECT version_num FROM {SCHEMA}.alembic_version")  # noqa: S608
            )
            version = result.scalar()

        assert version == "001"

    def test_migration_downgrade_and_reupgrade(self) -> None:
        """Downgrading to base drops all tables and views, and re-upgrade restores them."""
        from alembic import command
        from ambient_quality_agent.tools.sql.migrations import (
            build_alembic_config,
            run_migrations,
        )
        from ambient_quality_agent.tools.sql.startup import run_startup_checks
        from sqlalchemy import text

        self._build_engine()
        run_startup_checks()

        command.downgrade(build_alembic_config(), "base")

        eng = engine_module.get_engine()
        with eng.connect() as conn:
            tables = [
                row[0]
                for row in conn.execute(
                    text(
                        "SELECT table_name FROM information_schema.tables "
                        "WHERE table_schema = :s AND table_type = 'BASE TABLE'"
                    ),
                    {"s": SCHEMA},
                )
            ]
            views = [
                row[0]
                for row in conn.execute(
                    text(
                        "SELECT table_name FROM information_schema.views "
                        "WHERE table_schema = :s"
                    ),
                    {"s": SCHEMA},
                )
            ]
        assert tables == ["alembic_version"]
        assert views == []

        run_migrations()
        with eng.connect() as conn:
            version = conn.execute(
                text(f"SELECT version_num FROM {SCHEMA}.alembic_version")  # noqa: S608
            ).scalar()
            views_after = [
                row[0]
                for row in conn.execute(
                    text(
                        "SELECT table_name FROM information_schema.views "
                        "WHERE table_schema = :s"
                    ),
                    {"s": SCHEMA},
                )
            ]
        assert version == "001"
        assert "insight_stats" in views_after
