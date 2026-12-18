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

"""Tests for the Cloud SQL stores of agent config, goals, and memories."""

from __future__ import annotations

import dataclasses
import datetime as dt
import re
import threading
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.config import ObservedAgentConfig
from ambient_quality_agent.tools.documents.goal import GOAL_MAX_BYTES, GoalStore
from ambient_quality_agent.tools.documents.memories import (
    MAX_MEMORIES,
    MAX_MEMORY_CHARS,
    MemoryStore,
)
from ambient_quality_agent.tools.observed_agent_config.store import (
    AgentConfigStore,
    AgentRecord,
)
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.goal_store import SqlGoalStore
from ambient_quality_agent.tools.sql.locks import lock_agent
from ambient_quality_agent.tools.sql.memory_store import SqlMemoryStore
from ambient_quality_agent.tools.sql.schema import investigations
from ambient_quality_shared.protocol import ERROR_GOAL_TOO_LONG
from sqlalchemy import insert, text
from sqlalchemy.exc import DBAPIError

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator

    from sqlalchemy import Engine


# ---------------------------------------------------------------------------
# Unit tests (no PostgreSQL required)
# ---------------------------------------------------------------------------


def test_sql_agent_stores_satisfy_protocols() -> None:
    """Agent config, goal, and memory SQL stores satisfy their Protocols."""
    fake_engine: Any = object()
    assert isinstance(SqlAgentConfigStore(fake_engine), AgentConfigStore)
    assert isinstance(SqlGoalStore(fake_engine, "a"), GoalStore)
    assert isinstance(SqlMemoryStore(fake_engine, "a"), MemoryStore)


def test_sql_agent_stores_validate_inputs_before_querying() -> None:
    """Input validation fails fast without touching the database."""
    fake_engine: Any = object()

    agent_store = SqlAgentConfigStore(fake_engine)
    empty_record = AgentRecord(
        config=ObservedAgentConfig(observed_agent_name="")
    )
    with pytest.raises(ValueError, match="no key"):
        agent_store.save_agent_record(empty_record)

    goal_store = SqlGoalStore(fake_engine, "agent-a")
    with pytest.raises(ValueError, match=re.escape(ERROR_GOAL_TOO_LONG)):
        goal_store.save_goal("x" * (GOAL_MAX_BYTES + 1))

    memory_store = SqlMemoryStore(fake_engine, "agent-a")
    with pytest.raises(ValueError, match="cannot be empty"):
        memory_store.record_memory("   ", source="conv-1")
    with pytest.raises(ValueError, match="at most"):
        memory_store.record_memory("x" * (MAX_MEMORY_CHARS + 1), source="c")
    assert memory_store.delete_memory("not-a-hex-id") is False


# ---------------------------------------------------------------------------
# PostgreSQL integration tests (`make test-postgres` / CI)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestSqlAgentStoresWithPostgres:
    """Round-trip integration tests against a live PostgreSQL instance."""

    @pytest.fixture(autouse=True)
    def _postgres_engine(self) -> Iterator[Engine]:
        """Create a fresh migrated schema before each test and clean up after."""
        with open_postgres_engine() as eng:
            self._engine = eng
            yield eng

    def test_agent_config_round_trip_and_soft_detach(self) -> None:
        """Agents save, list, soft-detach (keeping FK rows), and re-attach."""
        store = SqlAgentConfigStore(self._engine)
        rec_b = build_test_agent_record("beta", "proj-1")
        rec_a = build_test_agent_record("alpha", "proj-1")

        saved_b = store.save_agent_record(rec_b)
        saved_a = store.save_agent_record(rec_a)
        assert saved_a.updated_at != ""
        assert store.list_agents() == [saved_a.agent_key, saved_b.agent_key]

        loaded = store.get_agent_record(saved_a.agent_key)
        assert loaded is not None
        assert loaded.agent_name == "alpha"

        # With no agent flagged, the alphabetically first attached agent wins;
        # a flagged agent, stored or pending, takes precedence.
        assert store.resolve_default() == saved_a.agent_key
        flagged_b = dataclasses.replace(rec_b, default=True)
        assert store.resolve_default(pending=flagged_b) == saved_b.agent_key
        store.save_agent_record(flagged_b)
        assert store.resolve_default() == saved_b.agent_key
        store.save_agent_record(rec_b)

        # Child rows reference the agent; a hard DELETE would fail on them.
        SqlGoalStore(self._engine, saved_a.agent_key).save_goal("A goal")
        memories = SqlMemoryStore(self._engine, saved_a.agent_key)
        memories.record_memory("A memory", source="c-1")

        # Soft-detach hides the agent from reads/lists.
        assert store.delete_agent_record(saved_a.agent_key) is True
        assert store.delete_agent_record(saved_a.agent_key) is False
        assert store.get_agent_record(saved_a.agent_key) is None
        assert store.list_agents() == [saved_b.agent_key]

        # Re-attaching clears detached_at and brings the child rows back.
        store.save_agent_record(rec_a)
        assert store.get_agent_record(saved_a.agent_key) is not None
        assert store.list_agents() == [saved_a.agent_key, saved_b.agent_key]
        assert [m.text for m in memories.load_memories()] == ["A memory"]
        assert (
            SqlGoalStore(self._engine, saved_a.agent_key).read_goal()
            == "A goal"
        )

    def test_goal_store_versions_and_per_agent_isolation(self) -> None:
        """Goals track version activation order and isolate per agent."""
        agents = SqlAgentConfigStore(self._engine)
        rec_a = agents.save_agent_record(build_test_agent_record("alpha", "p"))
        rec_b = agents.save_agent_record(build_test_agent_record("beta", "p"))

        goals_a = SqlGoalStore(self._engine, rec_a.agent_key)
        goals_b = SqlGoalStore(self._engine, rec_b.agent_key)

        assert goals_a.read_goal() is None
        assert goals_a.load_investigation_goal().source == "unset"

        goals_a.save_goal("First goal")
        goals_a.save_goal("Second goal")
        goals_b.save_goal("First goal")  # Same text on a second agent works.

        assert goals_a.read_goal() == "Second goal"
        assert goals_b.read_goal() == "First goal"

        # Re-activating an older goal moves it back to the top.
        goals_a.save_goal("First goal")
        versions = goals_a.list_versions()
        assert [v.text for v in versions] == ["First goal", "Second goal"]
        assert goals_a.load_investigation_goal().text == "First goal"

        # Clearing deactivates the goal while keeping version history.
        assert goals_a.save_goal("") == ""
        assert goals_a.read_goal() is None
        assert len(goals_a.list_versions()) == 2

    def test_memory_store_dedup_and_per_agent_isolation(self) -> None:
        """Memories deduplicate per agent without colliding across agents."""
        agents = SqlAgentConfigStore(self._engine)
        rec_a = agents.save_agent_record(build_test_agent_record("alpha", "p"))
        rec_b = agents.save_agent_record(build_test_agent_record("beta", "p"))

        mem_a = SqlMemoryStore(self._engine, rec_a.agent_key)
        mem_b = SqlMemoryStore(self._engine, rec_b.agent_key)

        m1, created1 = mem_a.record_memory("Always verify seat", source="c-1")
        m1_dup, created_dup = mem_a.record_memory(
            "Always verify seat", source="c-2"
        )
        m1_other, created_other = mem_b.record_memory(
            "Always verify seat", source="c-3"
        )

        assert created1 is True
        assert created_dup is False
        assert m1_dup.id == m1.id
        assert m1_dup.source == "c-1"
        assert created_other is True
        assert m1_other.id == m1.id

        assert [m.id for m in mem_a.load_memories()] == [m1.id]
        assert mem_a.delete_memory(m1.id) is True
        assert mem_a.delete_memory(m1.id) is False
        assert mem_a.load_memories() == []
        # Other agent's memory stays intact.
        assert len(mem_b.load_memories()) == 1

    def test_lock_agent_queues_lockers_but_not_rows_that_reference_the_agent(
        self,
    ) -> None:
        """A second locker waits; an insert that only references the agent does not."""
        agents = SqlAgentConfigStore(self._engine)
        key = agents.save_agent_record(
            build_test_agent_record("alpha", "p")
        ).agent_key
        now = dt.datetime.now(dt.UTC)

        with self._engine.connect() as holder, holder.begin():
            lock_agent(holder, key)

            # A row referencing the agent goes in while the lock is held.
            with self._engine.begin() as conn:
                conn.execute(text("SET LOCAL lock_timeout = '1s'"))
                conn.execute(
                    insert(investigations).values(
                        investigation_id="inv-1",
                        observed_agent_key=key,
                        status="pending",
                        trigger_type="manual",
                        created_at=now,
                        updated_at=now,
                    )
                )

            # A second locker for the same agent has to wait its turn.
            with (
                pytest.raises(DBAPIError, match="lock timeout"),
                self._engine.begin() as conn,
            ):
                conn.execute(text("SET LOCAL lock_timeout = '200ms'"))
                lock_agent(conn, key)

    def test_concurrent_writes_keep_one_active_goal_and_the_memory_cap(
        self,
    ) -> None:
        """Concurrent saves for one agent neither fail nor pass the memory cap."""
        agents = SqlAgentConfigStore(self._engine)
        key = agents.save_agent_record(
            build_test_agent_record("alpha", "p")
        ).agent_key
        goals = SqlGoalStore(self._engine, key)
        memories = SqlMemoryStore(self._engine, key)
        for i in range(MAX_MEMORIES - 1):
            memories.record_memory(f"memory {i}", source="c")

        errors: list[Exception] = []
        cap_errors: list[ValueError] = []
        barrier = threading.Barrier(8)

        def _save(i: int) -> None:
            barrier.wait()
            try:
                goals.save_goal(f"goal {i}")
            except Exception as exc:
                errors.append(exc)
            # Line the threads up again: the goal lock above lets them through
            # one at a time, which alone would keep the memory saves apart.
            barrier.wait()
            try:
                memories.record_memory(f"racing memory {i}", source="c")
            except ValueError as exc:
                cap_errors.append(exc)

        threads = [threading.Thread(target=_save, args=(i,)) for i in range(8)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        assert errors == []
        # The save that committed last is both active and newest in history.
        assert goals.read_goal() == goals.list_versions()[0].text
        assert len(memories.load_memories()) == MAX_MEMORIES
        assert len(cap_errors) == 7
