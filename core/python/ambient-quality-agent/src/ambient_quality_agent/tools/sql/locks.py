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

"""Row locks shared by the Cloud SQL stores."""

from __future__ import annotations

from typing import TYPE_CHECKING

from ambient_quality_agent.tools.sql.schema import observed_agents
from sqlalchemy import select

if TYPE_CHECKING:
    from sqlalchemy import Connection


def lock_agent(conn: Connection, observed_agent_key: str) -> None:
    """Lock the agent's `observed_agents` row until the transaction ends.

    Serializes check-then-write sequences for one agent (the memory cap, the
    single active goal) without blocking other agents. Every per-agent row
    references `observed_agents`, so the row exists whenever the write that
    follows could succeed; if it is missing, the lock is a no-op and that
    write fails on its foreign key.

    Takes `FOR NO KEY UPDATE` rather than `FOR UPDATE`: callers of this
    function still wait for each other, as do agent-config saves and
    detaches, but inserts into tables that reference the agent (such as
    investigations) only need the row to keep existing, and are not held
    back by a lock that never deletes the row or changes its key.

    Args:
        conn: Connection inside an open transaction.
        observed_agent_key: Key of the agent to lock.
    """
    conn.execute(
        select(observed_agents.c.observed_agent_key)
        .where(observed_agents.c.observed_agent_key == observed_agent_key)
        .with_for_update(key_share=True)
    )
