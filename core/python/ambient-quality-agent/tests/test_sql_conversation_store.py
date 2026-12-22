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

"""Tests for Cloud SQL conversation title and A2A task stores."""

from __future__ import annotations

import asyncio
from typing import TYPE_CHECKING, Any

import pytest
from a2a.server.context import ServerCallContext
from a2a.server.tasks import TaskStore
from a2a.types import a2a_pb2
from a2a.utils.errors import InvalidParamsError
from ambient_quality_agent.tools.conversations import ConversationStore
from ambient_quality_agent.tools.sql.conversation_store import (
    SqlConversationStore,
    SqlConversationTaskStore,
)
from google.protobuf.timestamp_pb2 import Timestamp

from tests._sql_helpers import open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator

    from sqlalchemy import Engine


def _build_a2a_task(
    task_id: str,
    context_id: str,
    state: a2a_pb2.TaskState = a2a_pb2.TASK_STATE_COMPLETED,
    seconds: int = 1_700_000_000,
) -> a2a_pb2.Task:
    """Build a minimal `a2a_pb2.Task` with a deterministic timestamp.

    Args:
        task_id: Unique task identifier.
        context_id: Conversation context identifier.
        state: Task lifecycle state.
        seconds: Unix epoch seconds for the status timestamp.

    Returns:
        `a2a_pb2.Task` instance.
    """
    ts = Timestamp(seconds=seconds)
    return a2a_pb2.Task(
        id=task_id,
        context_id=context_id,
        status=a2a_pb2.TaskStatus(state=state, timestamp=ts),
    )


# ---------------------------------------------------------------------------
# Unit tests (no PostgreSQL required)
# ---------------------------------------------------------------------------


def test_sql_conversation_stores_satisfy_protocols() -> None:
    """Conversation and A2A task SQL stores satisfy their Protocols."""
    fake_engine: Any = object()
    assert isinstance(SqlConversationStore(fake_engine), ConversationStore)
    assert isinstance(SqlConversationTaskStore(fake_engine), TaskStore)


def test_sql_conversation_store_validates_inputs_before_querying() -> None:
    """Input validation fails fast without touching the database."""
    fake_engine: Any = object()
    conv_store = SqlConversationStore(fake_engine)
    assert conv_store.get_title("  ") is None
    assert conv_store.get_titles(["", "  "]) == {}
    assert conv_store.delete_title("") is False
    with pytest.raises(ValueError, match="context_id"):
        conv_store.save_title("  ", "Hello")
    with pytest.raises(ValueError, match="title"):
        conv_store.save_title("conv-1", "   ")
    with pytest.raises(ValueError, match="200 characters"):
        conv_store.save_title("conv-1", "a" * 201)


# ---------------------------------------------------------------------------
# PostgreSQL integration tests (`make test-postgres` / CI)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestSqlConversationStoreWithPostgres:
    """Round-trip integration tests against a live PostgreSQL instance."""

    @pytest.fixture(autouse=True)
    def _postgres_engine(self) -> Iterator[Engine]:
        """Create a fresh migrated schema before each test and clean up after."""
        with open_postgres_engine() as eng:
            self._engine = eng
            yield eng

    def test_conversation_store_and_task_store_round_trip(self) -> None:
        """Conversations and A2A tasks persist, filter by context, and delete."""
        titles = SqlConversationStore(self._engine)
        tasks = SqlConversationTaskStore(self._engine)
        ctx = ServerCallContext()

        titles.save_title("conv-1", "Flight booking")
        titles.save_title("conv-2", "Hotel search")
        assert titles.get_title("conv-1") == "Flight booking"
        assert titles.get_titles(["conv-1", "conv-2", "missing"]) == {
            "conv-1": "Flight booking",
            "conv-2": "Hotel search",
        }
        titles.save_title("conv-1", "Flight booking renamed")
        assert titles.get_title("conv-1") == "Flight booking renamed"
        assert titles.delete_title("conv-2") is True
        assert titles.get_title("conv-2") is None

        t1 = _build_a2a_task("t-1", "conv-1", seconds=1_700_000_001)
        t2 = _build_a2a_task("t-2", "conv-1", seconds=1_700_000_002)
        t3 = _build_a2a_task(
            "t-3",
            "conv-2",
            state=a2a_pb2.TASK_STATE_FAILED,
            seconds=1_700_000_003,
        )

        async def _exercise_tasks() -> None:
            await tasks.save(t1, ctx)
            await tasks.save(t2, ctx)
            await tasks.save(t3, ctx)

            loaded = await tasks.get("t-1", ctx)
            assert loaded is not None
            assert loaded.id == "t-1"
            assert loaded.context_id == "conv-1"
            assert await tasks.get("missing", ctx) is None

            by_ctx = await tasks.list(
                a2a_pb2.ListTasksRequest(context_id="conv-1"), ctx
            )
            assert {t.id for t in by_ctx.tasks} == {"t-1", "t-2"}

            by_state = await tasks.list(
                a2a_pb2.ListTasksRequest(status=a2a_pb2.TASK_STATE_FAILED), ctx
            )
            assert [t.id for t in by_state.tasks] == ["t-3"]

            contexts = await tasks.list_contexts()
            assert [c["context_id"] for c in contexts] == ["conv-2", "conv-1"]
            assert contexts[1]["task_ids"] == ["t-1", "t-2"]

            # Pages are newest first and never overlap.
            first = await tasks.list(a2a_pb2.ListTasksRequest(page_size=2), ctx)
            assert [t.id for t in first.tasks] == ["t-3", "t-2"]
            assert first.total_size == 3
            assert first.next_page_token
            second = await tasks.list(
                a2a_pb2.ListTasksRequest(
                    page_size=2, page_token=first.next_page_token
                ),
                ctx,
            )
            assert [t.id for t in second.tasks] == ["t-1"]
            assert not second.next_page_token
            with pytest.raises(InvalidParamsError):
                await tasks.list(
                    a2a_pb2.ListTasksRequest(
                        context_id="conv-2", page_token=first.next_page_token
                    ),
                    ctx,
                )

            await tasks.delete("t-3", ctx)
            assert await tasks.get("t-3", ctx) is None

        asyncio.run(_exercise_tasks())
