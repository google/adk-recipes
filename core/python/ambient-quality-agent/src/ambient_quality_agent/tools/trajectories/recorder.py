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

"""The seam ingestion writes trajectories through.

Injected into a fetcher the way a logger is: the fetcher calls `add` for every
row it attempts and `flush` at the end of each page, and knows nothing about
BigQuery, the sweep it is serving, or whether anyone is listening. Everything
the row needs but a fetcher cannot know -- which investigation, which agent, which
telemetry source, and when -- is bound here once, by whoever built the fetcher.

That is what keeps the ids out of the ingestion layer's return values. They are
needed to *write* a trajectory and nowhere else: no phase after ingestion reads
a session id or a trace id, and the ones that want trajectory ids get them off
the findings. So they go straight to the table and are read back from it, rather
than being ferried out through `Page` for one consumer to pick up.

`NullTrajectoryRecorder` is the default, so a fetcher built outside a sweep --
the offline quality harness, most tests -- needs no wiring and writes nothing.

An ATIF source passes the stored document as `trajectory` with its
`AtifProvenance` in place of `case`.
"""

from __future__ import annotations

import datetime as dt
import logging
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.trajectories.bundles import (
    build_atif_bundle,
    build_bundle,
)
from ambient_quality_agent.tools.trajectories.models import (
    AtifProvenance,
    IngestStatus,
    InvestigationTrajectory,
)

if TYPE_CHECKING:
    from collections.abc import Sequence

    from agentplatform._genai.types import EvalCase
    from ambient_quality_agent.tools.ingestion.models import SamplingRecord
    from ambient_quality_agent.tools.trajectories.bundles import (
        TrajectoryBundle,
    )
    from ambient_quality_agent.tools.trajectories.store import TrajectoryStore

logger = logging.getLogger(__name__)


class NullTrajectoryRecorder:
    """Accepts everything and records nothing.

    A null object rather than an optional, so no caller has to guard: ingestion
    always has somewhere to report to, and a fetcher used outside a sweep works
    unchanged.
    """

    def add(
        self,
        *,
        trajectory_id: str,
        session_id: str | None,
        trace_ids: Sequence[str],
        status: IngestStatus,
        case: EvalCase | None = None,
        agent_revision: str = "",
        trajectory: dict[str, Any] | None = None,
        provenance: AtifProvenance | None = None,
        reason: str | None = None,
        sampling: SamplingRecord | None = None,
    ) -> None:
        """No-op handler for adding an attempted trajectory row.

        Args:
            trajectory_id: Identifier of the attempted trajectory.
            session_id: Source session id, or None when absent.
            trace_ids: Source trace ids for telemetry trajectories.
            status: Ingestion outcome (`INGESTED`, `PARTIAL`, `NOT_INGESTED`).
            case: Built `EvalCase` for telemetry trajectories, if any.
            agent_revision: Active agent version string for the trajectory.
            trajectory: Annotated ATIF root document, if any.
            provenance: Source URI, timestamp, and copied attachments for ATIF.
            reason: Rejection reason when `status` is `NOT_INGESTED`.
            sampling: Sampling record from the source, if any.
        """

    def flush(self) -> None:
        """No-op handler for flushing buffered rows."""


class TrajectoryRecorder(NullTrajectoryRecorder):
    """Writes one agent's sampled trajectories for one investigation.

    Buffers a page's worth and writes them together, because that is the unit
    ingestion produces and one write per page is what the store is sized for.
    Nothing accumulates across pages.

    Both halves of a page go through this one seam -- the ids of every row
    ingestion attempted, and the conversations it built from them -- because
    ingestion has a single moment holding both, and a second seam would make a
    fetcher report the same row twice.
    """

    def __init__(
        self,
        *,
        store: TrajectoryStore,
        investigation_id: str,
        observed_agent_key: str,
        source: str,
    ) -> None:
        """Bind the recorder to one sweep.

        Args:
            store: Where both the investigation trajectories and the trajectory
                bundles go.
            investigation_id: The sweep every row is attributed to, and the key its retry
                cleanup deletes by.
            observed_agent_key: Observed agent, denormalized onto every row.
            source: Telemetry source the rows were ingested from.
        """
        self._store = store
        self._investigation_id = investigation_id
        self._observed_agent_key = observed_agent_key
        self._source = source
        self._pending: list[InvestigationTrajectory] = []
        self._pending_bundles: list[TrajectoryBundle] = []

    def add(
        self,
        *,
        trajectory_id: str,
        session_id: str | None,
        trace_ids: Sequence[str],
        status: IngestStatus,
        case: EvalCase | None = None,
        agent_revision: str = "",
        trajectory: dict[str, Any] | None = None,
        provenance: AtifProvenance | None = None,
        reason: str | None = None,
        sampling: SamplingRecord | None = None,
    ) -> None:
        """Buffers an attempted trajectory and its trajectory bundle for writing.

        Args:
            trajectory_id: Identifier for the conversation trajectory.
            session_id: Optional parent session ID for single-turn trajectories,
                or an ATIF root's `session_id`.
            trace_ids: Sequence of Cloud Trace IDs for the trajectory.
            status: Ingestion status.
            case: Assembled EvalCase, or None if ingestion could not build a case.
            agent_revision: Deployment revision associated with the trajectory.
            trajectory: Stored ATIF document, in place of `case`.
            provenance: Original ATIF trajectory file metadata and copied
                attachments for the ATIF document.
            reason: Why the trajectory is not ingested, stored on its row.
            sampling: How the ingestion query picked the trajectory, or None
                when the source reported nothing.
        """
        recorded_at = dt.datetime.now(dt.UTC)
        bundle: TrajectoryBundle | None = None
        if trajectory is not None:
            provenance = provenance or AtifProvenance()
            bundle = build_atif_bundle(
                trajectory,
                observed_agent_key=self._observed_agent_key,
                trajectory_id=trajectory_id,
                created_at=recorded_at,
                partial=status is IngestStatus.PARTIAL,
                agent_revision=agent_revision,
                source_uri=provenance.source_uri,
                source_updated_at=provenance.source_updated_at,
                attachments=provenance.attachments,
            )
        elif case is not None:
            bundle = build_bundle(
                case,
                observed_agent_key=self._observed_agent_key,
                trajectory_id=trajectory_id,
                created_at=recorded_at,
                partial=status is IngestStatus.PARTIAL,
                agent_revision=agent_revision,
            )
        self._pending.append(
            InvestigationTrajectory(
                investigation_id=self._investigation_id,
                observed_agent_key=self._observed_agent_key,
                trajectory_id=trajectory_id,
                created_at=recorded_at,
                ingestion_source=self._source or None,
                source_session_id=session_id,
                source_trace_ids=list(trace_ids),
                ingest_status=status,
                sampling_weight=sampling.weight if sampling else None,
                inclusion_probability=(
                    sampling.inclusion_probability if sampling else None
                ),
                sampling_signals=sampling.signals if sampling else None,
                ingest_reason=reason,
            )
        )
        if bundle is not None:
            self._pending_bundles.append(bundle)

    def flush(self) -> None:
        """Flushes buffered investigation trajectories and trajectory bundles.

        Writes proceed in two steps:
        1. Write investigation trajectories (best-effort; failures are logged so
           sweep execution continues).
        2. Write trajectory bundles (retried on failure; raises on final error
           to protect evidence).

        A failed investigation trajectory write does not stop the bundle write,
        so it can leave bundles without investigation trajectories. Buffers are
        cleared regardless of write outcome.
        """
        pending, self._pending = self._pending, []
        bundles, self._pending_bundles = self._pending_bundles, []
        if pending:
            try:
                self._store.record_investigation_trajectories(pending)
            except Exception as exc:
                logger.warning(
                    "Could not record %d sampled trajectory(s) of run %s: %s",
                    len(pending),
                    self._investigation_id,
                    exc,
                )
        if bundles:
            self._store.record_trajectory_bundles(bundles)

    def delete_investigation_trajectories(self) -> None:
        """Deletes investigation trajectories an earlier attempt of this investigation wrote."""
        self._store.delete_investigation_trajectories(self._investigation_id)
