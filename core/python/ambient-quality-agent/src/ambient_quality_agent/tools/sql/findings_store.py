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

"""Cloud SQL implementation of `FindingsStore`."""

from __future__ import annotations

import uuid
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.insights.findings_store import StoredFinding
from ambient_quality_agent.tools.sql.schema import findings as findings_table
from sqlalchemy import insert, select

if TYPE_CHECKING:
    from collections.abc import Sequence

    from ambient_quality_agent.tools.insights.findings import Finding
    from sqlalchemy import Engine


def _row_to_stored_finding(row: Any) -> StoredFinding:
    """Convert a row from `aqa.findings` into a `StoredFinding`.

    Args:
        row: SQLAlchemy result row.

    Returns:
        `StoredFinding` instance.
    """
    return StoredFinding(
        finding_id=row.finding_id,
        occurrence_id=row.occurrence_id,
        trajectory_id=row.trajectory_id,
        expected_behavior=row.expected_behavior,
        actual_behavior=row.actual_behavior,
        attributed_agent_id=row.attributed_agent_id or "",
        agent_revision=row.agent_revision,
    )


def build_finding_row(
    occurrence_id: str, finding: Finding, *, trajectory_id: str = ""
) -> dict[str, Any]:
    """Build one `aqa.findings` row with a fresh `finding_id`.

    Shared by `SqlFindingsStore.record_findings` and the sweep write in
    `SqlInsightStore.save_investigation_result`, which inserts findings in its
    own transaction.

    Args:
        occurrence_id: Owning occurrence identifier.
        finding: Finding to store.
        trajectory_id: Trajectory the finding was found in, when the caller
            knows it apart from `finding.trajectory_id`.

    Returns:
        Column values for one `aqa.findings` row.
    """
    return {
        "finding_id": uuid.uuid4().hex,
        "occurrence_id": occurrence_id,
        "trajectory_id": trajectory_id or finding.trajectory_id,
        "expected_behavior": finding.expected_behavior,
        "actual_behavior": finding.actual_behavior,
        "attributed_agent_id": finding.agent_id,
        "agent_revision": finding.agent_revision or None,
    }


class SqlFindingsStore:
    """PostgreSQL-backed implementation of `FindingsStore`."""

    def __init__(self, engine: Engine) -> None:
        """Initialize the findings store with a shared SQLAlchemy Engine.

        Args:
            engine: Process-wide SQLAlchemy Engine.
        """
        self._engine = engine

    def record_findings(
        self, occurrence_id: str, findings: Sequence[Finding]
    ) -> list[StoredFinding]:
        """Bulk-insert findings linked to `occurrence_id`.

        Args:
            occurrence_id: Owning occurrence identifier.
            findings: Findings to insert.

        Returns:
            Persisted `StoredFinding` records in input order.
        """
        if not findings:
            return []
        rows = [build_finding_row(occurrence_id, item) for item in findings]
        with self._engine.begin() as conn:
            conn.execute(insert(findings_table), rows)
        return [StoredFinding(**row) for row in rows]

    def list_by_occurrence(self, occurrence_id: str) -> list[StoredFinding]:
        """List all findings stored for a single occurrence.

        Args:
            occurrence_id: Occurrence identifier.

        Returns:
            List of `StoredFinding` records ordered by `finding_id`.
        """
        stmt = (
            select(findings_table)
            .where(findings_table.c.occurrence_id == occurrence_id)
            .order_by(findings_table.c.finding_id.asc())
        )
        with self._engine.connect() as conn:
            return [_row_to_stored_finding(row) for row in conn.execute(stmt)]

    def list_by_trajectory(self, trajectory_id: str) -> list[StoredFinding]:
        """List all findings discovered in a given trajectory.

        Args:
            trajectory_id: Trajectory identifier.

        Returns:
            List of `StoredFinding` records ordered by `finding_id`.
        """
        stmt = (
            select(findings_table)
            .where(findings_table.c.trajectory_id == trajectory_id)
            .order_by(findings_table.c.finding_id.asc())
        )
        with self._engine.connect() as conn:
            return [_row_to_stored_finding(row) for row in conn.execute(stmt)]
