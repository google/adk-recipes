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

"""Storage protocol for normalized per-trajectory findings."""

from __future__ import annotations

from dataclasses import dataclass
from typing import TYPE_CHECKING, Protocol, runtime_checkable

if TYPE_CHECKING:
    from collections.abc import Sequence

    from ambient_quality_agent.tools.insights.findings import Finding


@dataclass(frozen=True)
class StoredFinding:
    """One persisted finding linked to both an occurrence and a trajectory."""

    finding_id: str
    occurrence_id: str
    trajectory_id: str
    expected_behavior: str
    actual_behavior: str
    attributed_agent_id: str = ""
    agent_revision: str | None = None


@runtime_checkable
class FindingsStore(Protocol):
    """Storage interface for normalized findings linking trajectories to occurrences."""

    def record_findings(
        self, occurrence_id: str, findings: Sequence[Finding]
    ) -> list[StoredFinding]:
        """Persist findings linked to one `InsightOccurrence`.

        Args:
            occurrence_id: Owning occurrence identifier.
            findings: Findings to persist.

        Returns:
            List of persisted `StoredFinding` records with assigned IDs.
        """
        ...

    def list_by_occurrence(self, occurrence_id: str) -> list[StoredFinding]:
        """List all findings stored for a single occurrence.

        Args:
            occurrence_id: Occurrence identifier.

        Returns:
            List of `StoredFinding` records.
        """
        ...

    def list_by_trajectory(self, trajectory_id: str) -> list[StoredFinding]:
        """List all findings discovered in a given trajectory.

        Args:
            trajectory_id: Trajectory identifier.

        Returns:
            List of `StoredFinding` records linked to `trajectory_id`.
        """
        ...
