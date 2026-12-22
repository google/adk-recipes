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

"""One suite, both implementations: ConversationStore and A2A TaskStore.

Every test runs against both the local implementation (`ObjectConversationStore`
backed by `FileObjectStore`, or A2A's `InMemoryTaskStore`) and the Cloud SQL
implementation (`SqlConversationStore`, `SqlConversationTaskStore`). The `sql`
parameter is marked `postgres` so CI runs it against a real PostgreSQL instance
while local runs skip it when `AQA_DATABASE_URL` is unset.
"""

from __future__ import annotations

import asyncio
from typing import TYPE_CHECKING

import pytest
from a2a.server.context import ServerCallContext
from a2a.server.tasks import InMemoryTaskStore, TaskStore
from a2a.types import a2a_pb2
from a2a.utils.errors import InvalidParamsError
from ambient_quality_agent.standalone.files import FileObjectStore
from ambient_quality_agent.tools.conversations import (
    ConversationStore,
    ObjectConversationStore,
)
from ambient_quality_agent.tools.sql.conversation_store import (
    SqlConversationStore,
    SqlConversationTaskStore,
)
from google.protobuf.timestamp_pb2 import Timestamp

from tests._sql_helpers import open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path


def _build_task(
    task_id: str,
    context_id: str,
    *,
    state: a2a_pb2.TaskState = a2a_pb2.TASK_STATE_COMPLETED,
    seconds: int | None = 1_700_000_000,
) -> a2a_pb2.Task:
    """Build a minimal `a2a_pb2.Task` with an optional status timestamp.

    Args:
        task_id: Unique task identifier.
        context_id: Conversation context identifier.
        state: Task lifecycle state.
        seconds: Unix epoch seconds for `status.timestamp`, or `None` to omit.

    Returns:
        `a2a_pb2.Task` instance.
    """
    status = (
        a2a_pb2.TaskStatus(state=state, timestamp=Timestamp(seconds=seconds))
        if seconds is not None
        else a2a_pb2.TaskStatus(state=state)
    )
    return a2a_pb2.Task(id=task_id, context_id=context_id, status=status)


@pytest.fixture(
    params=["object", pytest.param("sql", marks=pytest.mark.postgres)]
)
def conversation_store(
    request: pytest.FixtureRequest, tmp_path: Path
) -> Iterator[ConversationStore]:
    """Yield an empty `ConversationStore` for each backend."""
    if request.param == "object":
        yield ObjectConversationStore(FileObjectStore(tmp_path / "convs"))
        return

    with open_postgres_engine() as eng:
        yield SqlConversationStore(eng)


@pytest.fixture(
    params=["in_memory", pytest.param("sql", marks=pytest.mark.postgres)]
)
def task_store(request: pytest.FixtureRequest) -> Iterator[TaskStore]:
    """Yield an empty A2A `TaskStore` for each backend."""
    if request.param == "in_memory":
        yield InMemoryTaskStore()
        return

    with open_postgres_engine() as eng:
        yield SqlConversationTaskStore(eng)


# ---------------------------------------------------------------------------
# ConversationStore contract
# ---------------------------------------------------------------------------


def test_conversation_store_save_get_batch_overwrite_and_delete(
    conversation_store: ConversationStore,
) -> None:
    """Titles save with trimming, overwrite cleanly, batch-read, and delete."""
    assert conversation_store.get_title("conv-1") is None
    assert conversation_store.get_title("   ") is None
    assert conversation_store.get_titles(["conv-1", "conv-2"]) == {}
    assert conversation_store.get_titles(["", "  "]) == {}
    assert conversation_store.delete_title("conv-1") is False
    assert conversation_store.delete_title("   ") is False

    conversation_store.save_title(" conv-1 ", "  Investigate checkout lag  ")
    conversation_store.save_title("conv-2", "Review search recall")

    assert conversation_store.get_title("conv-1") == "Investigate checkout lag"
    assert conversation_store.get_titles(["conv-1"]) == {
        "conv-1": "Investigate checkout lag"
    }
    assert conversation_store.get_titles(["conv-1", "conv-2", "missing"]) == {
        "conv-1": "Investigate checkout lag",
        "conv-2": "Review search recall",
    }

    # Overwriting replaces the existing title.
    conversation_store.save_title("conv-1", "Updated title")
    assert conversation_store.get_title("conv-1") == "Updated title"

    # Deleting removes the title and is idempotent.
    assert conversation_store.delete_title("conv-1") is True
    assert conversation_store.delete_title("conv-1") is False
    assert conversation_store.get_title("conv-1") is None
    assert conversation_store.get_titles(["conv-1", "conv-2"]) == {
        "conv-2": "Review search recall"
    }


def test_conversation_store_validation(
    conversation_store: ConversationStore,
) -> None:
    """Blank IDs, blank titles, and titles over 200 chars raise `ValueError`."""
    with pytest.raises(ValueError, match="context_id"):
        conversation_store.save_title("   ", "Valid title")
    with pytest.raises(ValueError, match="title"):
        conversation_store.save_title("conv-1", "   ")
    with pytest.raises(ValueError, match="200 characters"):
        conversation_store.save_title("conv-1", "a" * 201)


# ---------------------------------------------------------------------------
# A2A TaskStore contract
# ---------------------------------------------------------------------------


def test_task_store_save_get_upsert_and_delete(task_store: TaskStore) -> None:
    """Tasks round-trip, overwrite on repeat save, and delete cleanly."""
    ctx = ServerCallContext()

    async def _run() -> None:
        assert await task_store.get("missing", ctx) is None

        t1 = _build_task(
            "t-1", "ctx-a", state=a2a_pb2.TASK_STATE_WORKING, seconds=100
        )
        await task_store.save(t1, ctx)
        loaded = await task_store.get("t-1", ctx)
        assert loaded is not None
        assert loaded.id == "t-1"
        assert loaded.context_id == "ctx-a"
        assert loaded.status.state == a2a_pb2.TASK_STATE_WORKING

        # Upsert updates state and timestamp.
        t1_done = _build_task(
            "t-1", "ctx-a", state=a2a_pb2.TASK_STATE_COMPLETED, seconds=200
        )
        await task_store.save(t1_done, ctx)
        updated = await task_store.get("t-1", ctx)
        assert updated is not None
        assert updated.status.state == a2a_pb2.TASK_STATE_COMPLETED
        assert updated.status.timestamp.seconds == 200

        await task_store.delete("t-1", ctx)
        assert await task_store.get("t-1", ctx) is None
        # Deleting a missing task is a no-op.
        await task_store.delete("t-1", ctx)

    asyncio.run(_run())


def test_task_store_list_filters_ordering_and_pagination(
    task_store: TaskStore,
) -> None:
    """`list` orders newest-first with ID tie-breaking, filters, and paginates."""
    ctx = ServerCallContext()

    async def _run() -> None:
        await task_store.save(
            _build_task(
                "t-1", "ctx-a", state=a2a_pb2.TASK_STATE_COMPLETED, seconds=100
            ),
            ctx,
        )
        await task_store.save(
            _build_task(
                "t-2", "ctx-a", state=a2a_pb2.TASK_STATE_WORKING, seconds=200
            ),
            ctx,
        )
        await task_store.save(
            _build_task(
                "t-3", "ctx-a", state=a2a_pb2.TASK_STATE_COMPLETED, seconds=200
            ),
            ctx,
        )
        await task_store.save(
            _build_task(
                "t-4", "ctx-b", state=a2a_pb2.TASK_STATE_COMPLETED, seconds=300
            ),
            ctx,
        )
        await task_store.save(
            _build_task(
                "t-epoch0",
                "ctx-a",
                state=a2a_pb2.TASK_STATE_COMPLETED,
                seconds=0,
            ),
            ctx,
        )
        await task_store.save(
            _build_task(
                "t-notime",
                "ctx-a",
                state=a2a_pb2.TASK_STATE_COMPLETED,
                seconds=None,
            ),
            ctx,
        )

        # Filter by context_id + status.
        working = await task_store.list(
            a2a_pb2.ListTasksRequest(
                context_id="ctx-a", status=a2a_pb2.TASK_STATE_WORKING
            ),
            ctx,
        )
        assert working.total_size == 1
        assert [t.id for t in working.tasks] == ["t-2"]

        # Filter by status_timestamp_after (inclusive, excludes untimestamped).
        recent = await task_store.list(
            a2a_pb2.ListTasksRequest(
                status_timestamp_after=Timestamp(seconds=200)
            ),
            ctx,
        )
        assert recent.total_size == 3
        assert [t.id for t in recent.tasks] == ["t-4", "t-3", "t-2"]

        # Pagination walks newest-first with ID DESC tie-breaking.
        page1 = await task_store.list(
            a2a_pb2.ListTasksRequest(
                status_timestamp_after=Timestamp(seconds=100), page_size=2
            ),
            ctx,
        )
        assert page1.total_size == 4
        assert [t.id for t in page1.tasks] == ["t-4", "t-3"]
        assert page1.next_page_token

        page2 = await task_store.list(
            a2a_pb2.ListTasksRequest(
                status_timestamp_after=Timestamp(seconds=100),
                page_size=2,
                page_token=page1.next_page_token,
            ),
            ctx,
        )
        assert [t.id for t in page2.tasks] == ["t-2", "t-1"]
        assert page2.next_page_token == ""

        # Unknown page token raises InvalidParamsError.
        with pytest.raises(InvalidParamsError):
            await task_store.list(
                a2a_pb2.ListTasksRequest(page_token="nonexistent-token"),
                ctx,
            )

    asyncio.run(_run())
