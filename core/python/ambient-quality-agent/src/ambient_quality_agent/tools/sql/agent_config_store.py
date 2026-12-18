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

"""Cloud SQL implementation of `AgentConfigStore`."""

from __future__ import annotations

import dataclasses
import datetime as dt
import json
from typing import TYPE_CHECKING

from ambient_quality_agent.tools.observed_agent_config.store import (
    AgentRecord,
    agent_record_to_json,
    parse_agent_record,
)
from ambient_quality_agent.tools.sql.schema import observed_agents
from sqlalchemy import select, update
from sqlalchemy.dialects.postgresql import insert as pg_insert

if TYPE_CHECKING:
    from sqlalchemy import Engine


class SqlAgentConfigStore:
    """PostgreSQL-backed implementation of `AgentConfigStore`.

    Uses soft-detach (`detached_at`) on delete so child tables (`investigations`,
    `insights`, `agent_memories`, `investigation_goals`) keep valid foreign keys.
    Re-attaching an agent under the same key clears `detached_at`.
    """

    def __init__(self, engine: Engine) -> None:
        """Initialize the store with a shared SQLAlchemy Engine.

        Args:
            engine: Process-wide SQLAlchemy Engine from `engine.get_engine()`.
        """
        self._engine = engine

    def get_agent_record(self, agent_key: str) -> AgentRecord | None:
        """Fetch the configuration record for an attached agent.

        Args:
            agent_key: Key of the agent to look up.

        Returns:
            The parsed `AgentRecord`, or `None` if absent or detached.
        """
        stmt = select(observed_agents.c.config).where(
            observed_agents.c.observed_agent_key == agent_key,
            observed_agents.c.detached_at.is_(None),
        )
        with self._engine.connect() as conn:
            row = conn.execute(stmt).first()
        if row is None:
            return None
        return parse_agent_record(json.dumps(row.config), agent_key)

    def save_agent_record(self, record: AgentRecord) -> AgentRecord:
        """Upsert an agent configuration record and mark it attached.

        Args:
            record: Agent configuration record to persist.

        Returns:
            The saved `AgentRecord` stamped with the current UTC timestamp.

        Raises:
            ValueError: If the record has no `agent_key`.
        """
        if not record.agent_key:
            raise ValueError(f"the record for {record.agent_name!r} has no key")
        now = dt.datetime.now(dt.UTC)
        stamped = dataclasses.replace(record, updated_at=now.isoformat())
        payload = agent_record_to_json(stamped)

        stmt = pg_insert(observed_agents).values(
            observed_agent_key=stamped.agent_key,
            observed_agent_name=stamped.agent_name,
            observed_project_id=stamped.config.observed_project_id,
            created_at=now,
            updated_at=now,
            detached_at=None,
            config=payload,
        )
        stmt = stmt.on_conflict_do_update(
            index_elements=[observed_agents.c.observed_agent_key],
            set_={
                "observed_agent_name": stmt.excluded.observed_agent_name,
                "observed_project_id": stmt.excluded.observed_project_id,
                "updated_at": stmt.excluded.updated_at,
                "detached_at": None,
                "config": stmt.excluded.config,
            },
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)
        return stamped

    def delete_agent_record(self, agent_key: str) -> bool:
        """Soft-detach an agent by setting `detached_at`.

        Args:
            agent_key: Key of the agent to detach.

        Returns:
            True if an attached row was detached, False if absent or already detached.
        """
        now = dt.datetime.now(dt.UTC)
        stmt = (
            update(observed_agents)
            .where(
                observed_agents.c.observed_agent_key == agent_key,
                observed_agents.c.detached_at.is_(None),
            )
            .values(detached_at=now, updated_at=now)
        )
        with self._engine.begin() as conn:
            result = conn.execute(stmt)
        return bool(result.rowcount)

    def list_agents(self) -> list[str]:
        """List all attached agent keys in alphabetical order.

        Returns:
            Sorted list of attached `observed_agent_key` values.
        """
        stmt = (
            select(observed_agents.c.observed_agent_key)
            .where(observed_agents.c.detached_at.is_(None))
            .order_by(observed_agents.c.observed_agent_key.asc())
        )
        with self._engine.connect() as conn:
            return [row[0] for row in conn.execute(stmt)]

    def resolve_default(self, pending: AgentRecord | None = None) -> str | None:
        """Resolve the default agent for requests that specify no agent.

        Follows the same rule as `store.resolve_default`:

        1. Keep the attached agents whose `default` flag is true.
        2. Fall back to all attached agents if none is flagged.
        3. Choose the alphabetically first candidate.

        Args:
            pending: A record not yet saved, which takes the place of its
                agent's stored record.

        Returns:
            The resolved agent key, or `None` if no agents are attached.
        """
        stmt = (
            select(
                observed_agents.c.observed_agent_key, observed_agents.c.config
            )
            .where(observed_agents.c.detached_at.is_(None))
            .order_by(observed_agents.c.observed_agent_key.asc())
        )
        with self._engine.connect() as conn:
            records = {
                row.observed_agent_key: parse_agent_record(
                    json.dumps(row.config), row.observed_agent_key
                )
                for row in conn.execute(stmt)
            }
        if pending is not None:
            records[pending.agent_key] = pending
        names = sorted(records)
        flagged = [name for name in names if records[name].default]
        candidates = flagged or names
        return candidates[0] if candidates else None
