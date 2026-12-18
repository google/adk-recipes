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

"""Cloud SQL implementation of `GoalStore`."""

from __future__ import annotations

import datetime as dt
import logging
from typing import TYPE_CHECKING

from ambient_quality_agent.tools.documents.goal import (
    GOAL_MAX_BYTES,
    MAX_LISTED_VERSIONS,
    GoalVersion,
    InvestigationGoal,
    compute_goal_version,
)
from ambient_quality_agent.tools.sql.locks import lock_agent
from ambient_quality_agent.tools.sql.schema import investigation_goals
from ambient_quality_shared.protocol import ERROR_GOAL_TOO_LONG
from sqlalchemy import desc, nullslast, select, update
from sqlalchemy.dialects.postgresql import insert as pg_insert

if TYPE_CHECKING:
    from sqlalchemy import Engine

logger = logging.getLogger(__name__)


class SqlGoalStore:
    """PostgreSQL-backed implementation of `GoalStore` scoped to one agent."""

    def __init__(self, engine: Engine, observed_agent_key: str) -> None:
        """Initialize the store for a single observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Key of the observed agent owning the goals.
        """
        self._engine = engine
        self._agent_key = observed_agent_key

    def read_goal(self) -> str | None:
        """Read the active goal text for this agent.

        Returns:
            Stripped goal text, or `None` if no active goal is set.
        """
        stmt = select(investigation_goals.c.text).where(
            investigation_goals.c.observed_agent_key == self._agent_key,
            investigation_goals.c.is_active.is_(True),
        )
        with self._engine.connect() as conn:
            row = conn.execute(stmt).first()
        if row is None:
            return None
        return row.text.strip() or None

    def save_goal(self, text: str) -> str:
        """Persist text as the active goal and record its version history.

        Clearing the goal (empty text) deactivates the current active goal while
        retaining all previous versions in history. Saves for the same agent
        run one at a time, so two concurrent saves cannot both try to insert an
        active goal and trip `uq_investigation_goals_single_active`.

        Args:
            text: Goal content to save; empty string removes the active goal.

        Returns:
            Cleaned goal text that was stored, or empty string when cleared.

        Raises:
            ValueError: If `text` exceeds `GOAL_MAX_BYTES`.
        """
        cleaned = (text or "").strip()
        if len(cleaned.encode("utf-8")) > GOAL_MAX_BYTES:
            raise ValueError(ERROR_GOAL_TOO_LONG)
        deactivate_stmt = (
            update(investigation_goals)
            .where(
                investigation_goals.c.observed_agent_key == self._agent_key,
                investigation_goals.c.is_active.is_(True),
            )
            .values(is_active=False)
        )
        with self._engine.begin() as conn:
            lock_agent(conn, self._agent_key)
            # Read the clock only once the lock is held, so the save that
            # commits last also records the latest `last_activated_at`.
            now = dt.datetime.now(dt.UTC)
            conn.execute(deactivate_stmt)
            if cleaned:
                version_id = compute_goal_version(cleaned)
                upsert_stmt = pg_insert(investigation_goals).values(
                    observed_agent_key=self._agent_key,
                    goal_version_id=version_id,
                    text=cleaned,
                    created_at=now,
                    last_activated_at=now,
                    is_active=True,
                )
                upsert_stmt = upsert_stmt.on_conflict_do_update(
                    index_elements=[
                        investigation_goals.c.observed_agent_key,
                        investigation_goals.c.goal_version_id,
                    ],
                    set_={
                        "last_activated_at": now,
                        "is_active": True,
                    },
                )
                conn.execute(upsert_stmt)
        return cleaned

    def list_versions(self) -> list[GoalVersion]:
        """List saved goal versions, most recently active first.

        Returns:
            Up to `MAX_LISTED_VERSIONS` `GoalVersion` records.
        """
        stmt = (
            select(
                investigation_goals.c.goal_version_id,
                investigation_goals.c.text,
                investigation_goals.c.created_at,
                investigation_goals.c.last_activated_at,
            )
            .where(investigation_goals.c.observed_agent_key == self._agent_key)
            .order_by(
                nullslast(desc(investigation_goals.c.last_activated_at)),
                desc(investigation_goals.c.created_at),
                investigation_goals.c.goal_version_id.asc(),
            )
            .limit(MAX_LISTED_VERSIONS)
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [
            GoalVersion(
                version=row.goal_version_id,
                text=row.text,
                created_at=row.created_at.isoformat(),
                last_activated_at=(
                    row.last_activated_at.isoformat()
                    if row.last_activated_at is not None
                    else ""
                ),
            )
            for row in rows
        ]

    def load_investigation_goal(self) -> InvestigationGoal:
        """Load the goal for an investigation run without raising.

        Returns:
            `InvestigationGoal` with `source="saved"`, `"unset"`, or `"unreadable"`.
        """
        try:
            text = self.read_goal()
        except Exception:
            logger.exception(
                "goal: could not read the goal; reviewing without one."
            )
            return InvestigationGoal(source="unreadable")
        if text is None:
            return InvestigationGoal()
        if len(text.encode("utf-8")) > GOAL_MAX_BYTES:
            logger.warning(
                "goal: stored goal is longer than %d KiB; reviewing without it.",
                GOAL_MAX_BYTES // 1024,
            )
            return InvestigationGoal(source="unreadable")
        return InvestigationGoal(text=text, source="saved")
