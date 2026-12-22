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

"""Shared helpers for Cloud SQL PostgreSQL integration tests."""

from __future__ import annotations

import os
import types
from contextlib import contextmanager
from typing import TYPE_CHECKING

import pytest
from ambient_quality_agent.config import ObservedAgentConfig
from ambient_quality_agent.tools.observed_agent_config.store import AgentRecord
from ambient_quality_agent.tools.sql import engine as engine_module
from ambient_quality_agent.tools.sql.engine import SCHEMA
from ambient_quality_shared.agent_key import build_agent_key
from sqlalchemy import text

if TYPE_CHECKING:
    from collections.abc import Iterator

    from sqlalchemy import Engine


def build_test_agent_record(
    agent_name: str = "demo-agent",
    project_id: str = "proj-a",
) -> AgentRecord:
    """Build a minimal `AgentRecord` with a derived `agent_key` for tests.

    Args:
        agent_name: Observed agent name.
        project_id: GCP project ID of the observed agent.

    Returns:
        `AgentRecord` ready to pass to `save_agent_record`.
    """
    cfg = ObservedAgentConfig(
        observed_agent_name=agent_name,
        observed_project_id=project_id,
        agent_key=build_agent_key(project_id, agent_name),
    )
    return AgentRecord(config=cfg)


@contextmanager
def open_postgres_engine() -> Iterator[Engine]:
    """Yield a fresh SQLAlchemy `Engine` with a migrated `aqa` schema.

    Skips the calling test when `AQA_DATABASE_URL` is unset, drops any
    leftover `aqa` schema before and after the test, and restores the
    module-level singleton state on exit.

    Yields:
        Connected SQLAlchemy `Engine` pointing at a freshly migrated schema.
    """
    url = os.environ.get("AQA_DATABASE_URL")
    if not url:
        pytest.skip("AQA_DATABASE_URL not set")

    original_engine = engine_module._engine
    original_connector = engine_module._connector
    engine_module._engine = None
    engine_module._connector = None

    fake_cfg = types.SimpleNamespace(
        cloudsql_instance="",
        cloudsql_database="aqa",
        cloudsql_user="",
        database_url=url,
    )
    eng = engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]
    with eng.connect() as conn:
        conn.execute(text(f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE"))
        conn.commit()

    from ambient_quality_agent.tools.sql.startup import run_startup_checks

    run_startup_checks()
    try:
        yield eng
    finally:
        with eng.connect() as conn:
            conn.execute(text(f"DROP SCHEMA IF EXISTS {SCHEMA} CASCADE"))
            conn.commit()
        eng.dispose()
        engine_module._engine = original_engine
        engine_module._connector = original_connector
