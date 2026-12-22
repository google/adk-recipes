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

"""One suite, both implementations: AgentConfigStore, GoalStore, and MemoryStore.

Every test runs against both the `FileObjectStore`-backed adapters
(`ObjectAgentConfigStore`, `ObjectGoalStore`, `ObjectMemoryStore`) and the
Cloud SQL implementations (`SqlAgentConfigStore`, `SqlGoalStore`,
`SqlMemoryStore`). The `sql` parameter is marked `postgres` so CI runs it
against a real PostgreSQL instance while local runs skip it when
`AQA_DATABASE_URL` is unset.
"""

from __future__ import annotations

import dataclasses
import re
import time
from typing import TYPE_CHECKING

import pytest
from ambient_quality_agent.config import ObservedAgentConfig
from ambient_quality_agent.standalone.files import FileObjectStore
from ambient_quality_agent.tools.documents.goal import (
    GOAL_MAX_BYTES,
    GoalStore,
    ObjectGoalStore,
)
from ambient_quality_agent.tools.documents.memories import (
    MAX_MEMORIES,
    MAX_MEMORY_CHARS,
    MemoryStore,
    ObjectMemoryStore,
)
from ambient_quality_agent.tools.observed_agent_config.store import (
    AgentConfigStore,
    AgentRecord,
    ObjectAgentConfigStore,
)
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.goal_store import SqlGoalStore
from ambient_quality_agent.tools.sql.memory_store import SqlMemoryStore
from ambient_quality_shared.protocol import ERROR_GOAL_TOO_LONG

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path


@pytest.fixture(
    params=["object", pytest.param("sql", marks=pytest.mark.postgres)]
)
def agent_config_store(
    request: pytest.FixtureRequest, tmp_path: Path
) -> Iterator[AgentConfigStore]:
    """Yield an empty `AgentConfigStore` for each backend."""
    if request.param == "object":
        yield ObjectAgentConfigStore(FileObjectStore(tmp_path / "agents"))
        return

    with open_postgres_engine() as eng:
        yield SqlAgentConfigStore(eng)


@pytest.fixture(
    params=["object", pytest.param("sql", marks=pytest.mark.postgres)]
)
def goal_stores(
    request: pytest.FixtureRequest, tmp_path: Path
) -> Iterator[tuple[GoalStore, GoalStore]]:
    """Yield two isolated `GoalStore` instances (agent A and agent B)."""
    if request.param == "object":
        yield (
            ObjectGoalStore(FileObjectStore(tmp_path / "goal-a")),
            ObjectGoalStore(FileObjectStore(tmp_path / "goal-b")),
        )
        return

    with open_postgres_engine() as eng:
        cfg_store = SqlAgentConfigStore(eng)
        rec_a = cfg_store.save_agent_record(
            build_test_agent_record("agent-a", "proj-1")
        )
        rec_b = cfg_store.save_agent_record(
            build_test_agent_record("agent-b", "proj-1")
        )
        yield (
            SqlGoalStore(eng, rec_a.agent_key),
            SqlGoalStore(eng, rec_b.agent_key),
        )


@pytest.fixture(
    params=["object", pytest.param("sql", marks=pytest.mark.postgres)]
)
def memory_stores(
    request: pytest.FixtureRequest, tmp_path: Path
) -> Iterator[tuple[MemoryStore, MemoryStore]]:
    """Yield two isolated `MemoryStore` instances (agent A and agent B)."""
    if request.param == "object":
        yield (
            ObjectMemoryStore(FileObjectStore(tmp_path / "mem-a")),
            ObjectMemoryStore(FileObjectStore(tmp_path / "mem-b")),
        )
        return

    with open_postgres_engine() as eng:
        cfg_store = SqlAgentConfigStore(eng)
        rec_a = cfg_store.save_agent_record(
            build_test_agent_record("agent-a", "proj-1")
        )
        rec_b = cfg_store.save_agent_record(
            build_test_agent_record("agent-b", "proj-1")
        )
        yield (
            SqlMemoryStore(eng, rec_a.agent_key),
            SqlMemoryStore(eng, rec_b.agent_key),
        )


# ---------------------------------------------------------------------------
# AgentConfigStore contract
# ---------------------------------------------------------------------------


def test_agent_config_round_trip_list_delete_and_reattach(
    agent_config_store: AgentConfigStore,
) -> None:
    """Agents save, load, list sorted, delete, and re-attach cleanly."""
    assert agent_config_store.list_agents() == []
    assert agent_config_store.get_agent_record("missing") is None
    assert agent_config_store.delete_agent_record("missing") is False

    rec_b = build_test_agent_record("beta", "proj-1")
    rec_a = build_test_agent_record("alpha", "proj-1")

    saved_b = agent_config_store.save_agent_record(rec_b)
    saved_a = agent_config_store.save_agent_record(rec_a)
    assert saved_b.agent_key == rec_b.agent_key
    assert saved_a.agent_key == rec_a.agent_key

    assert agent_config_store.list_agents() == sorted(
        [rec_a.agent_key, rec_b.agent_key]
    )

    loaded_a = agent_config_store.get_agent_record(rec_a.agent_key)
    assert loaded_a is not None
    assert loaded_a.config.observed_agent_name == "alpha"
    assert loaded_a.config.observed_project_id == "proj-1"

    # Deleting removes the agent from reads and listings; repeating is False.
    assert agent_config_store.delete_agent_record(rec_a.agent_key) is True
    assert agent_config_store.delete_agent_record(rec_a.agent_key) is False
    assert agent_config_store.get_agent_record(rec_a.agent_key) is None
    assert agent_config_store.list_agents() == [rec_b.agent_key]

    # Saving again re-attaches the agent.
    agent_config_store.save_agent_record(rec_a)
    assert agent_config_store.get_agent_record(rec_a.agent_key) is not None
    assert agent_config_store.list_agents() == sorted(
        [rec_a.agent_key, rec_b.agent_key]
    )


def test_agent_config_rejects_record_without_key(
    agent_config_store: AgentConfigStore,
) -> None:
    """Saving an `AgentRecord` with no key raises `ValueError`."""
    empty = AgentRecord(config=ObservedAgentConfig(observed_agent_name=""))
    with pytest.raises(ValueError, match="no key"):
        agent_config_store.save_agent_record(empty)


def test_agent_config_resolve_default_rules(
    agent_config_store: AgentConfigStore,
) -> None:
    """`resolve_default` prefers flagged records, else first alphabetically."""
    assert agent_config_store.resolve_default() is None

    rec_b = build_test_agent_record("beta", "proj-1")
    rec_a = build_test_agent_record("alpha", "proj-1")
    agent_config_store.save_agent_record(rec_b)
    agent_config_store.save_agent_record(rec_a)

    # Without any explicit default flag, alphabetically first wins.
    assert agent_config_store.resolve_default() == rec_a.agent_key

    # Pending unsaved record flagged default beats unflagged stored records.
    rec_c_default = dataclasses.replace(
        build_test_agent_record("gamma", "proj-1"), default=True
    )
    assert (
        agent_config_store.resolve_default(pending=rec_c_default)
        == rec_c_default.agent_key
    )

    # Explicit default flag overrides alphabetical order.
    rec_b_default = dataclasses.replace(rec_b, default=True)
    assert (
        agent_config_store.resolve_default(pending=rec_b_default)
        == rec_b.agent_key
    )
    agent_config_store.save_agent_record(rec_b_default)
    assert agent_config_store.resolve_default() == rec_b.agent_key

    # When two records are flagged default, alphabetically first wins.
    assert (
        agent_config_store.resolve_default(pending=rec_c_default)
        == rec_b.agent_key
    )


# ---------------------------------------------------------------------------
# GoalStore contract
# ---------------------------------------------------------------------------


def test_goal_store_empty_save_dedup_reactivate_and_isolation(
    goal_stores: tuple[GoalStore, GoalStore],
) -> None:
    """Goals version by content, re-activate on repeat save, clear, and isolate."""
    store_a, store_b = goal_stores

    assert store_a.read_goal() is None
    assert store_a.list_versions() == []
    empty_goal = store_a.load_investigation_goal()
    assert empty_goal.text == ""
    assert empty_goal.version is None

    assert store_a.save_goal("  Keep latency under 1s.  ") == (
        "Keep latency under 1s."
    )
    assert store_a.read_goal() == "Keep latency under 1s."
    assert store_b.read_goal() is None
    v1 = store_a.load_investigation_goal().version
    assert v1

    time.sleep(0.01)
    assert store_a.save_goal("Keep latency under 500ms.") == (
        "Keep latency under 500ms."
    )
    loaded_v2 = store_a.load_investigation_goal()
    assert loaded_v2.text == "Keep latency under 500ms."
    assert loaded_v2.version != v1

    versions = store_a.list_versions()
    assert [v.version for v in versions] == [loaded_v2.version, v1]

    # Saving v1's text again re-activates v1 without creating a third version.
    time.sleep(0.01)
    store_a.save_goal("Keep latency under 1s.")
    versions_after = store_a.list_versions()
    assert [v.version for v in versions_after] == [v1, loaded_v2.version]
    assert store_a.read_goal() == "Keep latency under 1s."

    # Saving empty text removes the active goal while preserving version history.
    assert store_a.save_goal("   ") == ""
    assert store_a.read_goal() is None
    assert [v.version for v in store_a.list_versions()] == [
        v1,
        loaded_v2.version,
    ]


def test_goal_store_rejects_oversized_goal(
    goal_stores: tuple[GoalStore, GoalStore],
) -> None:
    """Goals exceeding `GOAL_MAX_BYTES` (UTF-8 bytes) raise `ValueError`."""
    store_a, _ = goal_stores
    with pytest.raises(ValueError, match=re.escape(ERROR_GOAL_TOO_LONG)):
        store_a.save_goal("é" * (GOAL_MAX_BYTES // 2 + 1))


# ---------------------------------------------------------------------------
# MemoryStore contract
# ---------------------------------------------------------------------------


def test_memory_store_record_dedup_delete_and_isolation(
    memory_stores: tuple[MemoryStore, MemoryStore],
) -> None:
    """Memories deduplicate by normalized text, delete by ID, and isolate agents."""
    store_a, store_b = memory_stores

    assert store_a.load_memories() == []
    assert store_a.delete_memory("not-a-hex-id") is False
    assert store_a.delete_memory("0" * 16) is False

    m1, created_1 = store_a.record_memory(
        "Checkout retries time out on Friday.", source="conv-1"
    )
    assert created_1 is True
    assert store_b.load_memories() == []

    # Re-recording equivalent stripped text deduplicates.
    m1_dup, created_dup = store_a.record_memory(
        "  Checkout retries time out on Friday.  ", source="conv-2"
    )
    assert created_dup is False
    assert m1_dup.id == m1.id
    assert len(store_a.load_memories()) == 1

    time.sleep(0.01)
    m2, created_2 = store_a.record_memory(
        "Search index rebuilds at midnight.", source="conv-2"
    )
    assert created_2 is True
    assert [m.id for m in store_a.load_memories()] == [m2.id, m1.id]

    assert store_a.delete_memory(m1.id) is True
    assert store_a.delete_memory(m1.id) is False
    assert [m.id for m in store_a.load_memories()] == [m2.id]


def test_memory_store_validation_and_capacity(
    memory_stores: tuple[MemoryStore, MemoryStore],
) -> None:
    """Memories enforce non-empty text, max length, and `MAX_MEMORIES` cap."""
    store_a, _ = memory_stores

    with pytest.raises(ValueError, match="cannot be empty"):
        store_a.record_memory("   ", source="conv-1")
    with pytest.raises(ValueError, match="at most"):
        store_a.record_memory("x" * (MAX_MEMORY_CHARS + 1), source="conv-1")

    for i in range(MAX_MEMORIES):
        _, created = store_a.record_memory(f"Memory #{i}", source="conv-1")
        assert created is True

    # Re-recording an existing memory still succeeds at capacity.
    _, created_dup = store_a.record_memory("Memory #0", source="conv-1")
    assert created_dup is False

    # Adding a brand-new memory beyond the cap raises ValueError.
    with pytest.raises(ValueError, match="at most"):
        store_a.record_memory("One memory too many", source="conv-1")
