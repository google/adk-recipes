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

"""Cloud SQL implementations of `ConversationStore` and A2A `TaskStore`."""

from __future__ import annotations

import asyncio
import datetime as dt
import json
from typing import TYPE_CHECKING, Any

from a2a.server.tasks import TaskStore
from a2a.types import a2a_pb2
from a2a.utils.constants import DEFAULT_LIST_TASKS_PAGE_SIZE
from a2a.utils.errors import InvalidParamsError
from a2a.utils.task import decode_page_token, encode_page_token
from ambient_quality_agent.tools.conversations import MAX_TITLE_CHARS
from ambient_quality_agent.tools.sql.schema import (
    agent_conversation_tasks,
    agent_conversations,
)
from google.protobuf import json_format
from sqlalchemy import and_, delete, func, or_, select
from sqlalchemy.dialects.postgresql import aggregate_order_by
from sqlalchemy.dialects.postgresql import insert as pg_insert

if TYPE_CHECKING:
    from collections.abc import Iterable, Sequence

    from a2a.server.context import ServerCallContext
    from sqlalchemy import Engine


def _extract_task_updated_at(task: a2a_pb2.Task) -> dt.datetime:
    """Extract the UTC timestamp from an A2A Task's status, defaulting to now.

    Args:
        task: A2A protobuf Task.

    Returns:
        Timezone-aware UTC datetime.
    """
    if task.HasField("status") and task.status.HasField("timestamp"):
        return task.status.timestamp.ToDatetime(tzinfo=dt.UTC)
    return dt.datetime.now(dt.UTC)


class SqlConversationStore:
    """PostgreSQL-backed implementation of `ConversationStore`."""

    def __init__(self, engine: Engine) -> None:
        """Initialize the store with a shared SQLAlchemy Engine.

        Args:
            engine: Process-wide SQLAlchemy Engine.
        """
        self._engine = engine

    def get_title(self, context_id: str) -> str | None:
        """Read the saved title for a conversation context.

        Args:
            context_id: Conversation identifier.

        Returns:
            Saved title, or `None` if blank or not set.
        """
        cid = (context_id or "").strip()
        if not cid:
            return None
        stmt = select(agent_conversations.c.title).where(
            agent_conversations.c.conversation_id == cid
        )
        with self._engine.connect() as conn:
            row = conn.execute(stmt).first()
        if row is None:
            return None
        return row.title.strip() or None

    def get_titles(self, context_ids: Iterable[str]) -> dict[str, str]:
        """Read the saved titles for the given conversation contexts in one query.

        Args:
            context_ids: Conversation identifiers to look up.

        Returns:
            Mapping of `conversation_id` to its saved title.
        """
        wanted = sorted(
            {cid for raw in context_ids if (cid := (raw or "").strip())}
        )
        if not wanted:
            return {}
        stmt = select(
            agent_conversations.c.conversation_id,
            agent_conversations.c.title,
        ).where(agent_conversations.c.conversation_id.in_(wanted))
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return {
            row.conversation_id: cleaned
            for row in rows
            if (cleaned := row.title.strip())
        }

    def save_title(self, context_id: str, title: str) -> None:
        """Upsert the title for a conversation context.

        Args:
            context_id: Conversation identifier.
            title: Display name for the conversation.

        Raises:
            ValueError: If `context_id` or `title` is empty, or `title` exceeds
                `MAX_TITLE_CHARS`.
        """
        cid = (context_id or "").strip()
        if not cid:
            raise ValueError("context_id cannot be empty.")
        cleaned = (title or "").strip()
        if not cleaned:
            raise ValueError("title cannot be empty.")
        if len(cleaned) > MAX_TITLE_CHARS:
            raise ValueError(
                f"title is at most {MAX_TITLE_CHARS} characters; shorten it."
            )
        now = dt.datetime.now(dt.UTC)
        stmt = pg_insert(agent_conversations).values(
            conversation_id=cid,
            title=cleaned,
            updated_at=now,
        )
        stmt = stmt.on_conflict_do_update(
            index_elements=[agent_conversations.c.conversation_id],
            set_={"title": stmt.excluded.title, "updated_at": now},
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)

    def delete_title(self, context_id: str) -> bool:
        """Delete the saved title for a conversation context.

        Args:
            context_id: Conversation identifier.

        Returns:
            True if a title row was deleted, False otherwise.
        """
        cid = (context_id or "").strip()
        if not cid:
            return False
        stmt = delete(agent_conversations).where(
            agent_conversations.c.conversation_id == cid
        )
        with self._engine.begin() as conn:
            result = conn.execute(stmt)
        return bool(result.rowcount)


class SqlConversationTaskStore(TaskStore):
    """PostgreSQL-backed A2A `TaskStore` storing tasks in `agent_conversation_tasks`."""

    def __init__(self, engine: Engine) -> None:
        """Initialize the task store with a shared SQLAlchemy Engine.

        Args:
            engine: Process-wide SQLAlchemy Engine.
        """
        self._engine = engine

    async def save(
        self, task: a2a_pb2.Task, context: ServerCallContext
    ) -> None:
        """Upsert an A2A `Task` into `agent_conversation_tasks`.

        Args:
            task: A2A protobuf Task to persist.
            context: A2A server call context.
        """
        payload = json.loads(json_format.MessageToJson(task))
        state_name = a2a_pb2.TaskState.Name(task.status.state)
        updated_at = _extract_task_updated_at(task)

        def _upsert() -> None:
            stmt = pg_insert(agent_conversation_tasks).values(
                task_id=task.id,
                conversation_id=task.context_id,
                state=state_name,
                updated_at=updated_at,
                task=payload,
            )
            stmt = stmt.on_conflict_do_update(
                index_elements=[agent_conversation_tasks.c.task_id],
                set_={
                    "conversation_id": stmt.excluded.conversation_id,
                    "state": stmt.excluded.state,
                    "updated_at": stmt.excluded.updated_at,
                    "task": stmt.excluded.task,
                },
            )
            with self._engine.begin() as conn:
                conn.execute(stmt)

        await asyncio.to_thread(_upsert)

    async def get(
        self, task_id: str, context: ServerCallContext
    ) -> a2a_pb2.Task | None:
        """Load a single A2A `Task` by ID.

        Args:
            task_id: Task identifier.
            context: A2A server call context.

        Returns:
            Parsed `a2a_pb2.Task`, or `None` if not found.
        """

        def _read_task() -> dict[str, Any] | None:
            stmt = select(agent_conversation_tasks.c.task).where(
                agent_conversation_tasks.c.task_id == task_id
            )
            with self._engine.connect() as conn:
                row = conn.execute(stmt).first()
            return row.task if row is not None else None

        payload = await asyncio.to_thread(_read_task)
        if payload is None:
            return None
        return json_format.ParseDict(payload, a2a_pb2.Task())

    async def delete(self, task_id: str, context: ServerCallContext) -> None:
        """Delete a single A2A `Task` by ID.

        Args:
            task_id: Task identifier.
            context: A2A server call context.
        """

        def _delete() -> None:
            stmt = delete(agent_conversation_tasks).where(
                agent_conversation_tasks.c.task_id == task_id
            )
            with self._engine.begin() as conn:
                conn.execute(stmt)

        await asyncio.to_thread(_delete)

    async def list(
        self, params: a2a_pb2.ListTasksRequest, context: ServerCallContext
    ) -> a2a_pb2.ListTasksResponse:
        """List A2A tasks, newest first, one page at a time.

        Follows the paging contract of the A2A `InMemoryTaskStore`: the page
        token encodes the ID of the first task on the next page, and ties on
        `updated_at` are broken by `task_id` so pages never overlap.

        Args:
            params: Request with optional `context_id`, `status`,
                `status_timestamp_after`, `page_size`, and `page_token`.
            context: A2A server call context.

        Returns:
            `ListTasksResponse` with one page of tasks, `total_size`,
            `page_size` and `next_page_token`.

        Raises:
            InvalidParamsError: If `page_token` names no matching task.
        """
        page_size = params.page_size or DEFAULT_LIST_TASKS_PAGE_SIZE
        start_task_id = (
            decode_page_token(params.page_token) if params.page_token else None
        )

        def _query() -> tuple[int, list[tuple[str, dict[str, Any]]]] | None:
            filters = []
            if params.context_id:
                filters.append(
                    agent_conversation_tasks.c.conversation_id
                    == params.context_id
                )
            if params.status:
                filters.append(
                    agent_conversation_tasks.c.state
                    == a2a_pb2.TaskState.Name(params.status)
                )
            if params.HasField("status_timestamp_after"):
                after = params.status_timestamp_after.ToDatetime(tzinfo=dt.UTC)
                filters.append(
                    agent_conversation_tasks.c.task["status"][
                        "timestamp"
                    ].astext.is_not(None)
                )
                filters.append(agent_conversation_tasks.c.updated_at >= after)
            with self._engine.connect() as conn:
                total = conn.execute(
                    select(func.count())
                    .select_from(agent_conversation_tasks)
                    .where(*filters)
                ).scalar_one()
                page = select(
                    agent_conversation_tasks.c.task_id,
                    agent_conversation_tasks.c.task,
                ).where(*filters)
                if start_task_id is not None:
                    start = conn.execute(
                        select(agent_conversation_tasks.c.updated_at).where(
                            agent_conversation_tasks.c.task_id == start_task_id,
                            *filters,
                        )
                    ).first()
                    if start is None:
                        return None
                    page = page.where(
                        or_(
                            agent_conversation_tasks.c.updated_at
                            < start.updated_at,
                            and_(
                                agent_conversation_tasks.c.updated_at
                                == start.updated_at,
                                agent_conversation_tasks.c.task_id
                                <= start_task_id,
                            ),
                        )
                    )
                # One row past the page tells whether another page follows.
                page = page.order_by(
                    agent_conversation_tasks.c.updated_at.desc(),
                    agent_conversation_tasks.c.task_id.desc(),
                ).limit(page_size + 1)
                rows = [(row.task_id, row.task) for row in conn.execute(page)]
            return total, rows

        result = await asyncio.to_thread(_query)
        if result is None:
            raise InvalidParamsError(f"Invalid page token: {params.page_token}")
        total, rows = result
        next_page_token = (
            encode_page_token(rows[page_size][0])
            if len(rows) > page_size
            else None
        )
        tasks = [
            json_format.ParseDict(payload, a2a_pb2.Task())
            for _, payload in rows[:page_size]
        ]
        return a2a_pb2.ListTasksResponse(
            tasks=tasks,
            next_page_token=next_page_token,
            total_size=total,
            page_size=page_size,
        )

    async def list_contexts(self) -> Sequence[dict[str, Any]]:
        """List one summary entry per conversation, newest first.

        Groups in the database, so the read is one row per conversation, not
        one per task.

        Returns:
            Sequence of dicts with `context_id`, `task_ids` (oldest first), and
            `updated_at` (ISO 8601 UTC string).
        """
        tasks = agent_conversation_tasks.c
        latest = func.max(tasks.updated_at).label("updated_at")
        stmt = (
            select(
                tasks.conversation_id,
                func.array_agg(
                    aggregate_order_by(
                        tasks.task_id,
                        tasks.updated_at.asc(),
                        tasks.task_id.asc(),
                    )
                ).label("task_ids"),
                latest,
            )
            .group_by(tasks.conversation_id)
            .order_by(latest.desc(), tasks.conversation_id.asc())
        )

        def _query() -> list[dict[str, Any]]:
            with self._engine.connect() as conn:
                return [
                    {
                        "context_id": row.conversation_id,
                        "task_ids": list(row.task_ids),
                        "updated_at": row.updated_at.isoformat(),
                    }
                    for row in conn.execute(stmt)
                ]

        return await asyncio.to_thread(_query)

    async def list_context_summaries(self) -> Sequence[dict[str, Any]]:
        """Build `/lha/contexts` summary dicts in one query joined with titles.

        Returns:
            Sequence of `/lha/contexts` summary dictionaries ordered newest first.
        """
        from ambient_quality_agent.app_utils.task_store import (
            build_context_summaries,
        )

        def _query() -> list[dict[str, Any]]:
            stmt = select(
                agent_conversation_tasks.c.conversation_id,
                agent_conversation_tasks.c.task,
                agent_conversations.c.title,
            ).select_from(
                agent_conversation_tasks.outerjoin(
                    agent_conversations,
                    agent_conversation_tasks.c.conversation_id
                    == agent_conversations.c.conversation_id,
                )
            )
            payloads: list[dict[str, Any]] = []
            titles: dict[str, str] = {}
            with self._engine.connect() as conn:
                for row in conn.execute(stmt):
                    payloads.append(row.task)
                    if row.title:
                        titles[row.conversation_id] = row.title
            return list(build_context_summaries(payloads, titles))

        return await asyncio.to_thread(_query)

    async def list_context_tasks(
        self, context_id: str
    ) -> Sequence[dict[str, Any]]:
        """List raw serialized tasks for one conversation ordered chronologically.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Sequence of serialized task dictionaries.
        """
        from ambient_quality_agent.app_utils.task_store import (
            list_tasks_for_context,
        )

        def _query() -> list[dict[str, Any]]:
            stmt = select(agent_conversation_tasks.c.task).where(
                agent_conversation_tasks.c.conversation_id == context_id
            )
            with self._engine.connect() as conn:
                payloads = [row.task for row in conn.execute(stmt)]
            return list(list_tasks_for_context(payloads, context_id))

        return await asyncio.to_thread(_query)

    async def delete_context(self, context_id: str) -> int:
        """Delete every task row belonging to `context_id`.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Number of deleted task rows.
        """
        if not context_id:
            return 0

        def _delete() -> int:
            stmt = delete(agent_conversation_tasks).where(
                agent_conversation_tasks.c.conversation_id == context_id
            )
            with self._engine.begin() as conn:
                res = conn.execute(stmt)
            return int(res.rowcount or 0)

        return await asyncio.to_thread(_delete)
