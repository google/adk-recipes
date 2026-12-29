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

"""Data models for canonical trajectory feedback input and archived snapshots.

``trajectory_feedback`` (`TrajectoryFeedback`) defines the canonical source
contract shared by direct table writes, offline/SME grading uploads, and
customer SQL views attached via ``--feedback-table``.
``trajectory_feedback_snapshots`` (`TrajectoryFeedbackSnapshot`) archives
hydrated feedback rows in AQuA's dataset alongside trajectory payloads.
"""

from __future__ import annotations

import datetime as dt
from typing import Any, Self

from pydantic import BaseModel, Field, model_validator

STATIC_FEEDBACK_PROVIDER = "static"
"""Provider identifier for feedback rows whose details already live in BigQuery."""


class TrajectoryFeedback(BaseModel):
    """One normalized feedback item attached to a conversation trajectory.

    Shares column names with the ``trajectory_feedback`` BigQuery schema.
    `hydrated` tracks in-process hydration state and is excluded from serialized
    table payloads.
    """

    feedback_id: str
    """Stable identifier for deduplicating repeated writes or updated votes."""

    trajectory_id: str
    """Conversation trajectory rated by this item, matching
    `InvestigationTrajectory.trajectory_id`."""

    agent_name: str | None = None
    """Observed agent's telemetry name when multiple agents share one source
    feedback table, or ``None`` when the source is single-agent."""

    step_id: int | None = Field(default=None, ge=1)
    """Optional 1-based step ordinal matching ATIF ``Step.step_id``."""

    created_at: dt.datetime
    """Timestamp when the rating was recorded by the producer."""

    score: float = Field(ge=0.0, le=1.0)
    """Normalized rating in ``[0.0, 1.0]`` (thumbs: ``0.0``/``1.0``; ``1..N``
    stars: ``(stars - 1) / (N - 1)``; percentage: ``pct / 100.0``)."""

    tags: list[str] = Field(default_factory=list)
    """Structured reason tags attached to the rating."""

    comment: str | None = None
    """Free-text comment submitted with the rating."""

    producer_type: str
    """Category of producer who submitted this feedback (for example, ``user``
    or ``sme`` for a subject matter expert)."""

    producer_id: str | None = None
    """Identifier of the end user or subject matter expert (SME) who submitted
    the feedback."""

    provider: str
    """Source provider identifier, such as ``static`` or an arbitrary external
    key."""

    provider_ref: str | None = None
    """Provider-specific lookup reference for external feedback systems, or
    ``None`` for static rows."""

    runtime_metadata: dict[str, Any] | None = None
    """Agent runtime or harness correlation attributes (such as ``event_id``
    and ``span_id``), kept separate from `metadata` so external hydration never
    overwrites runtime correlation keys."""

    metadata: dict[str, Any] | None = None
    """Feedback-system or custom business attributes."""

    hydrated: bool = Field(default=False, exclude=True)
    """Whether external details have already been loaded for this in-memory
    record."""

    @model_validator(mode="after")
    def _resolve_hydration_state(self) -> Self:
        """Marks static or reference-less rows hydrated.

        Non-static rows with a ``provider_ref`` stay unhydrated even when
        ``comment`` is populated (for example, an empty string) so external
        hydrators still fetch ``producer_id`` and ``metadata``.

        Returns:
            Validated `TrajectoryFeedback` instance with `hydrated` resolved.
        """
        if "hydrated" not in self.model_fields_set and (
            self.provider == STATIC_FEEDBACK_PROVIDER or not self.provider_ref
        ):
            self.hydrated = True
        return self


class TrajectoryFeedbackSnapshot(BaseModel):
    """Hydrated feedback snapshot stored in ``trajectory_feedback_snapshots``.

    Keyed logically by ``(observed_agent_key, trajectory_id, feedback_id)``.
    Append-only so newly arrived ratings or updated user votes can be written by
    later sweeps without mutating earlier partitions; readers pick the row with
    the newest ``(created_at, snapshot_at)`` per ``feedback_id``.

    Maps `observed_agent_key` to the ``agent_name`` BigQuery column, matching
    `TrajectoryManifest` and `InvestigationTrajectory`.
    """

    observed_agent_key: str
    """Key of the observed agent (`Config.resolve_agent_key`); stored in the
    ``agent_name`` column."""

    trajectory_id: str
    """Conversation trajectory this snapshot belongs to."""

    feedback_id: str
    """Stable feedback identifier within ``(observed_agent_key, trajectory_id)``."""

    snapshot_at: dt.datetime
    """Timestamp when AQuA archived this snapshot; serves as the partition and
    retention expiration column."""

    step_id: int | None = Field(default=None, ge=1)
    """Optional 1-based step ordinal matching ATIF ``Step.step_id``."""

    created_at: dt.datetime
    """Timestamp when the producer recorded the feedback."""

    score: float = Field(ge=0.0, le=1.0)
    """Normalized rating in ``[0.0, 1.0]``."""

    tags: list[str] = Field(default_factory=list)
    """Structured reason tags attached to the rating."""

    comment: str | None = None
    """Hydrated free-text comment."""

    producer_type: str
    """Category of producer who submitted this feedback (for example, ``user``
    or ``sme`` for a subject matter expert)."""

    producer_id: str | None = None
    """Identifier of the end user or subject matter expert (SME) who submitted
    the feedback."""

    provider: str
    """Source provider identifier that produced this snapshot."""

    provider_ref: str | None = None
    """Provider-specific lookup reference preserved from the source row."""

    is_hydrated: bool | None = None
    """Whether external hydration succeeded before archiving this snapshot."""

    runtime_metadata: dict[str, Any] | None = None
    """Agent runtime correlation attributes preserved from the source row."""

    metadata: dict[str, Any] | None = None
    """Hydrated feedback-system or custom business attributes."""

    @classmethod
    def from_feedback(
        cls,
        record: TrajectoryFeedback,
        *,
        observed_agent_key: str,
        snapshot_at: dt.datetime,
    ) -> TrajectoryFeedbackSnapshot:
        """Builds a persisted snapshot record from a feedback item.

        Args:
            record: Feedback item to archive.
            observed_agent_key: Key of the observed agent owning the snapshot.
            snapshot_at: UTC timestamp for the snapshot partition.

        Returns:
            `TrajectoryFeedbackSnapshot` ready for storage.
        """
        return cls(
            observed_agent_key=observed_agent_key,
            trajectory_id=record.trajectory_id,
            feedback_id=record.feedback_id,
            snapshot_at=snapshot_at,
            step_id=record.step_id,
            created_at=record.created_at,
            score=record.score,
            tags=list(record.tags),
            comment=record.comment,
            producer_type=record.producer_type,
            producer_id=record.producer_id,
            provider=record.provider,
            provider_ref=record.provider_ref,
            is_hydrated=record.hydrated,
            runtime_metadata=dict(record.runtime_metadata)
            if record.runtime_metadata is not None
            else None,
            metadata=dict(record.metadata)
            if record.metadata is not None
            else None,
        )

    def to_feedback(
        self, *, agent_name: str | None = None
    ) -> TrajectoryFeedback:
        """Converts a stored snapshot back into a `TrajectoryFeedback`.

        Args:
            agent_name: Optional telemetry agent name to attach.

        Returns:
            `TrajectoryFeedback` reconstructed from the snapshot, preserving
            `is_hydrated` (defaulting to ``True`` when ``is_hydrated`` is
            ``None``).
        """
        return TrajectoryFeedback(
            feedback_id=self.feedback_id,
            trajectory_id=self.trajectory_id,
            agent_name=agent_name,
            step_id=self.step_id,
            created_at=self.created_at,
            score=self.score,
            tags=list(self.tags),
            comment=self.comment,
            producer_type=self.producer_type,
            producer_id=self.producer_id,
            provider=self.provider,
            provider_ref=self.provider_ref,
            runtime_metadata=dict(self.runtime_metadata)
            if self.runtime_metadata is not None
            else None,
            metadata=dict(self.metadata) if self.metadata is not None else None,
            hydrated=True if self.is_hydrated is None else self.is_hydrated,
        )
