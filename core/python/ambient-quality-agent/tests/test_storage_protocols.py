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

"""Tests verifying that ObjectStore adapters conform to storage protocols."""

from __future__ import annotations

from typing import TYPE_CHECKING

import pytest
from ambient_quality_agent.config import ObservedAgentConfig
from ambient_quality_agent.tools.conversations import (
    MAX_TITLE_CHARS,
    ConversationStore,
    ObjectConversationStore,
    build_title_object_name,
)
from ambient_quality_agent.tools.documents.goal import (
    GoalStore,
    ObjectGoalStore,
)
from ambient_quality_agent.tools.documents.memories import (
    MemoryStore,
    ObjectMemoryStore,
)
from ambient_quality_agent.tools.observed_agent_config.store import (
    AgentConfigStore,
    AgentRecord,
    ObjectAgentConfigStore,
)

if TYPE_CHECKING:
    from ambient_quality_agent.standalone.files import FileObjectStore


def test_agent_config_store_round_trip(jobs_store: FileObjectStore) -> None:
    """ObjectAgentConfigStore satisfies AgentConfigStore and delegates all methods."""
    store = ObjectAgentConfigStore(jobs_store)
    assert isinstance(store, AgentConfigStore)
    assert store.list_agents() == []
    assert store.resolve_default() is None
    assert store.get_agent_record("alpha") is None

    alpha = AgentRecord(
        config=ObservedAgentConfig(
            observed_agent_name="alpha", agent_key="alpha"
        )
    )
    beta = AgentRecord(
        config=ObservedAgentConfig(
            observed_agent_name="beta", agent_key="beta"
        ),
        default=True,
    )
    saved_alpha = store.save_agent_record(alpha)
    assert saved_alpha.updated_at != ""
    assert store.list_agents() == ["alpha"]
    assert store.resolve_default() == "alpha"
    assert store.resolve_default(pending=beta) == "beta"

    store.save_agent_record(beta)
    assert store.list_agents() == ["alpha", "beta"]
    assert store.resolve_default() == "beta"
    loaded = store.get_agent_record("beta")
    assert loaded is not None
    assert loaded.agent_key == "beta"
    assert loaded.default is True

    assert store.delete_agent_record("beta") is True
    assert store.delete_agent_record("beta") is False
    assert store.resolve_default() == "alpha"


def test_goal_store_round_trip(jobs_store: FileObjectStore) -> None:
    """ObjectGoalStore satisfies GoalStore and delegates all methods."""
    store = ObjectGoalStore(jobs_store)
    assert isinstance(store, GoalStore)
    assert store.read_goal() is None
    assert store.load_investigation_goal().source == "unset"

    assert store.save_goal("  Keep answers brief.  ") == "Keep answers brief."
    assert store.read_goal() == "Keep answers brief."
    loaded = store.load_investigation_goal()
    assert loaded.source == "saved"
    assert loaded.text == "Keep answers brief."

    versions = store.list_versions()
    assert len(versions) == 1
    assert versions[0].text == "Keep answers brief."

    assert store.save_goal("") == ""
    assert store.read_goal() is None


def test_memory_store_round_trip(jobs_store: FileObjectStore) -> None:
    """ObjectMemoryStore satisfies MemoryStore and delegates all methods."""
    store = ObjectMemoryStore(jobs_store)
    assert isinstance(store, MemoryStore)
    assert store.load_memories() == []

    first, created = store.record_memory(
        "Always confirm billing IDs.", source="chat-1"
    )
    assert created is True
    duplicate, created_again = store.record_memory(
        "Always confirm billing IDs.", source="chat-2"
    )
    assert created_again is False
    assert duplicate.id == first.id

    memories = store.load_memories()
    assert [m.id for m in memories] == [first.id]

    assert store.delete_memory(first.id) is True
    assert store.delete_memory(first.id) is False
    assert store.load_memories() == []


def test_conversation_store_round_trip(jobs_store: FileObjectStore) -> None:
    """ObjectConversationStore satisfies ConversationStore across CRUD and edge cases."""
    store = ObjectConversationStore(jobs_store)
    assert isinstance(store, ConversationStore)
    assert store.get_title("ctx-1") is None
    assert store.get_title("   ") is None
    assert store.get_titles(["", "   "]) == {}
    assert store.delete_title("   ") is False

    # Trims whitespace on both context_id and title, and sanitizes slashes.
    store.save_title("  a/b  ", "  My conversation  ")
    assert store.get_title("a/b") == "My conversation"
    assert store.get_titles(["a/b"]) == {"a/b": "My conversation"}
    assert store.get_titles(["a/b", "a/b", "missing"]) == {
        "a/b": "My conversation"
    }

    # Exact MAX_TITLE_CHARS boundary is accepted.
    max_title = "x" * MAX_TITLE_CHARS
    store.save_title("ctx-max", max_title)
    assert store.get_title("ctx-max") == max_title

    assert store.delete_title("a/b") is True
    assert store.get_title("a/b") is None
    assert store.delete_title("a/b") is False


def test_conversation_store_get_titles_avoids_404_reads(
    jobs_store: FileObjectStore, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Batch get_titles lists TITLES_PREFIX once and skips reads for untitled IDs."""
    store = ObjectConversationStore(jobs_store)
    store.save_title("ctx-1", "Renamed chat")

    read_calls: list[str] = []
    list_calls: list[str] = []
    real_read = jobs_store.read_text
    real_list = jobs_store.list_names

    def _record_read(name: str) -> str | None:
        read_calls.append(name)
        return real_read(name)

    def _record_list(prefix: str) -> list[str]:
        list_calls.append(prefix)
        return real_list(prefix)

    monkeypatch.setattr(jobs_store, "read_text", _record_read)
    monkeypatch.setattr(jobs_store, "list_names", _record_list)

    # Single-ID lookup reads directly without listing.
    assert store.get_titles(["ctx-1"]) == {"ctx-1": "Renamed chat"}
    assert list_calls == []
    assert read_calls == [build_title_object_name("ctx-1")]

    read_calls.clear()
    list_calls.clear()

    # Multi-ID lookup lists once and only reads objects that exist.
    result = store.get_titles(["ctx-1", "ctx-1", "ctx-2", "ctx-3", "ctx-4"])
    assert result == {"ctx-1": "Renamed chat"}
    assert list_calls == ["chat-titles/"]
    assert read_calls == [build_title_object_name("ctx-1")]


def test_conversation_store_skips_unreadable_payloads(
    jobs_store: FileObjectStore,
) -> None:
    """Corrupt JSON, non-dict payloads, and blank titles return None."""
    store = ObjectConversationStore(jobs_store)
    jobs_store.write_text(build_title_object_name("bad-json"), "{not json")
    jobs_store.write_text(build_title_object_name("not-dict"), '["a list"]')
    jobs_store.write_text(
        build_title_object_name("blank"), '{"title": "   "}\n'
    )

    assert store.get_title("bad-json") is None
    assert store.get_title("not-dict") is None
    assert store.get_title("blank") is None
    assert store.get_titles(["bad-json", "not-dict", "blank"]) == {}


def test_conversation_store_validates_input(
    jobs_store: FileObjectStore,
) -> None:
    """save_title validates empty IDs, empty titles, and title length."""
    store = ObjectConversationStore(jobs_store)

    with pytest.raises(ValueError, match="context_id"):
        store.save_title("", "Title")

    with pytest.raises(ValueError, match="title"):
        store.save_title("ctx-1", "   ")

    with pytest.raises(ValueError, match=f"{MAX_TITLE_CHARS} characters"):
        store.save_title("ctx-1", "a" * (MAX_TITLE_CHARS + 1))
