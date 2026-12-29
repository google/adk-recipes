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

"""Cloud SQL implementation of `RootCauseWriter`."""

from __future__ import annotations

from typing import TYPE_CHECKING

from ambient_quality_agent.tools.sql.schema import (
    insight_occurrences,
    insights,
    root_causes,
)
from sqlalchemy import func, insert, select

if TYPE_CHECKING:
    from ambient_quality_agent.tools.insights.models import RootCause
    from sqlalchemy import Engine


class SqlRootCauseStore:
    """PostgreSQL-backed implementation of `RootCauseWriter`.

    Resolves merge pointers on `record.insight_id`, checks that
    `record.occurrence_id` belongs to that insight, and derives
    `observed_agent_key` directly from `aqa.insights` so callers cannot attach
    a root cause to a mismatched agent.
    """

    def __init__(self, engine: Engine) -> None:
        """Initialize the root cause store with a shared SQLAlchemy Engine.

        Args:
            engine: Process-wide SQLAlchemy Engine.
        """
        self._engine = engine

    def save(self, record: RootCause) -> None:
        """Persist a `RootCause` record, resolving merged insight ownership.

        Args:
            record: Root cause analysis record to save.

        Raises:
            ValueError: If `record.insight_id` does not exist in `aqa.insights`,
                or `record.occurrence_id` is not one of its occurrences.
        """
        edits_json = [edit.model_dump(mode="json") for edit in record.edits]

        with self._engine.begin() as conn:
            row = conn.execute(
                select(
                    insights.c.insight_id,
                    insights.c.observed_agent_key,
                    insights.c.merged_into_insight_id,
                ).where(insights.c.insight_id == record.insight_id)
            ).first()
            if row is None:
                raise ValueError(
                    f"Cannot save root cause: insight {record.insight_id!r} not found."
                )
            owner_insight_id = row.merged_into_insight_id or row.insight_id

            # The occurrence may still name the insight it was recorded under
            # before a merge, so either side of the merge counts as its owner.
            occurrence = conn.execute(
                select(insight_occurrences.c.occurrence_id)
                .select_from(
                    insight_occurrences.join(
                        insights,
                        insights.c.insight_id
                        == insight_occurrences.c.insight_id,
                    )
                )
                .where(
                    insight_occurrences.c.occurrence_id == record.occurrence_id,
                    insight_occurrences.c.observed_agent_key
                    == row.observed_agent_key,
                    func.coalesce(
                        insights.c.merged_into_insight_id, insights.c.insight_id
                    )
                    == owner_insight_id,
                )
            ).first()
            if occurrence is None:
                raise ValueError(
                    f"Cannot save root cause: occurrence "
                    f"{record.occurrence_id!r} is not an occurrence of insight "
                    f"{record.insight_id!r}."
                )

            conn.execute(
                insert(root_causes).values(
                    root_cause_id=record.root_cause_id,
                    insight_id=owner_insight_id,
                    occurrence_id=record.occurrence_id,
                    observed_agent_key=row.observed_agent_key,
                    agent_revision=record.agent_revision or None,
                    conversation_id=record.context_id or None,
                    summary=record.summary,
                    edits=edits_json,
                    created_at=record.created_at,
                )
            )
