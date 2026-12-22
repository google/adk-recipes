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

"""Cloud SQL implementation of `MemoryStore`."""

from __future__ import annotations

import datetime as dt
import re
from typing import TYPE_CHECKING

from ambient_quality_agent.tools.documents.memories import (
    MAX_MEMORIES,
    MAX_MEMORY_CHARS,
    Memory,
    compute_memory_id,
)
from ambient_quality_agent.tools.sql.locks import lock_agent
from ambient_quality_agent.tools.sql.schema import agent_memories
from sqlalchemy import delete, func, insert, select

if TYPE_CHECKING:
    from sqlalchemy import Engine

_MEMORY_ID_PATTERN = re.compile(r"[0-9a-f]{12}")


class SqlMemoryStore:
    """PostgreSQL-backed implementation of `MemoryStore` scoped to one agent."""

    def __init__(self, engine: Engine, observed_agent_key: str) -> None:
        """Initialize the store for a single observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent owning the memories.
        """
        self._engine = engine
        self._agent_key = observed_agent_key

    def load_memories(self) -> list[Memory]:
        """Load every stored memory for this agent, newest first.

        Returns:
            List of `Memory` records ordered by `(created_at DESC, id DESC)`.
        """
        stmt = (
            select(
                agent_memories.c.memory_id,
                agent_memories.c.text,
                agent_memories.c.conversation_id,
                agent_memories.c.created_at,
            )
            .where(agent_memories.c.observed_agent_key == self._agent_key)
            .order_by(
                agent_memories.c.created_at.desc(),
                agent_memories.c.memory_id.desc(),
            )
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [
            Memory(
                id=row.memory_id,
                text=row.text,
                source=row.conversation_id,
                created_at=row.created_at.isoformat(),
            )
            for row in rows
        ]

    def record_memory(self, text: str, *, source: str) -> tuple[Memory, bool]:
        """Store a memory, unless the same text is already stored for this agent.

        Calls to `record_memory` for the same agent run one at a time, so
        concurrent inserts cannot both pass the `MAX_MEMORIES` check.

        Args:
            text: Memory text to record.
            source: Conversation identifier recording the memory.

        Returns:
            Tuple of `(Memory, created)` where `created` is False if the same
            memory text was already stored.

        Raises:
            ValueError: If `text` is empty, exceeds `MAX_MEMORY_CHARS`, or the
                agent already has `MAX_MEMORIES` other memories stored.
        """
        cleaned = text.strip()
        if not cleaned:
            raise ValueError("A memory cannot be empty.")
        if len(cleaned) > MAX_MEMORY_CHARS:
            raise ValueError(
                f"A memory is at most {MAX_MEMORY_CHARS} characters; shorten it."
            )
        memory_id = compute_memory_id(cleaned)

        with self._engine.begin() as conn:
            lock_agent(conn, self._agent_key)
            now = dt.datetime.now(dt.UTC)
            existing = conn.execute(
                select(
                    agent_memories.c.memory_id,
                    agent_memories.c.text,
                    agent_memories.c.conversation_id,
                    agent_memories.c.created_at,
                ).where(
                    agent_memories.c.observed_agent_key == self._agent_key,
                    agent_memories.c.memory_id == memory_id,
                )
            ).first()
            if existing is not None:
                return (
                    Memory(
                        id=existing.memory_id,
                        text=existing.text,
                        source=existing.conversation_id,
                        created_at=existing.created_at.isoformat(),
                    ),
                    False,
                )

            stored_count = conn.execute(
                select(func.count())
                .select_from(agent_memories)
                .where(agent_memories.c.observed_agent_key == self._agent_key)
            ).scalar_one()
            if stored_count >= MAX_MEMORIES:
                raise ValueError(
                    f"AQuA keeps at most {MAX_MEMORIES} memories per agent; "
                    "delete one on the Memory card first."
                )

            conn.execute(
                insert(agent_memories).values(
                    observed_agent_key=self._agent_key,
                    memory_id=memory_id,
                    text=cleaned,
                    conversation_id=source,
                    created_at=now,
                )
            )

        return (
            Memory(
                id=memory_id,
                text=cleaned,
                source=source,
                created_at=now.isoformat(),
            ),
            True,
        )

    def delete_memory(self, memory_id: str) -> bool:
        """Delete a stored memory by id.

        Args:
            memory_id: 12-hex-character memory identifier.

        Returns:
            True if a memory row was deleted, False otherwise.
        """
        if not _MEMORY_ID_PATTERN.fullmatch(memory_id):
            return False
        stmt = delete(agent_memories).where(
            agent_memories.c.observed_agent_key == self._agent_key,
            agent_memories.c.memory_id == memory_id,
        )
        with self._engine.begin() as conn:
            result = conn.execute(stmt)
        return bool(result.rowcount)
