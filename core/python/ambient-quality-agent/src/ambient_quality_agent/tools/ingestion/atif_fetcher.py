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

"""Adapts a `TrajectorySource` to the `BaseFetcher` interface.

`AtifFetcher` lists and samples window keys in `submit_query`. Each
`fetch_page` call loads the next batch of documents one at a time, ingests each
with `atif_ingest.ingest_atif_document`, records it with the recorder, and
returns the ingested documents in `Page.trajectories`.

Wiring::

    _sweep.run_sweep
        │ precheck_selector(), count_scanned(), submit_query(), fetch_page()
        ▼
    AtifFetcher ──► TrajectorySource: count_trajectories(),
        │           list_trajectory_keys(), load_trajectories()
        ├─► MemoryGuard: should_stop()
        ├─► atif_ingest.ingest_atif_document()
        └─► TrajectoryRecorder: add(), flush()
"""

from __future__ import annotations

import logging
import uuid
from typing import TYPE_CHECKING, ClassVar

from agentplatform._genai.types import EvaluationDataset
from ambient_quality_agent.core._memory import MemoryGuard
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import selector
from ambient_quality_agent.tools.ingestion.atif_ingest import (
    IngestedDocument,
    ingest_atif_document,
    reject_loaded_document,
)
from ambient_quality_agent.tools.ingestion.base import BaseFetcher
from ambient_quality_agent.tools.ingestion.models import (
    IngestedTrajectory,
    IngestionCounts,
    Page,
    SamplingRecord,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    LOAD_ERROR,
    FailedDocument,
    LoadedDocument,
    SampledKey,
    TrajectorySource,
    bound_text,
)
from ambient_quality_agent.tools.trajectories.models import IngestStatus
from ambient_quality_agent.tools.trajectories.recorder import (
    NullTrajectoryRecorder,
    TrajectoryRecorder,
)

if TYPE_CHECKING:
    import datetime as dt
    from collections.abc import Callable

    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )

logger = logging.getLogger(__name__)

PAGE_SIZE = 20
"""Maximum number of documents loaded per `fetch_page` call."""

PAGE_MAX_BYTES = 64 * 1024 * 1024
"""Maximum total raw JSON bytes buffered in one `fetch_page` call. At least one
document is always loaded per page so a document up to the 256 MiB cap advances
as a single-document page, flushing its bundle and yielding the page to the
sweep before the next large document is loaded."""

INGEST_ERROR = "could not ingest the document"
"""Rejection reason when ingestion fails unexpectedly; the exception type is
logged."""


class AtifFetcher(BaseFetcher):
    """Serves ATIF documents from a `TrajectorySource` to the sweep."""

    TELEMETRY_SOURCE: ClassVar[str] = selector.ATIF_FILES_SOURCE
    """Telemetry source key for ATIF files."""

    def __init__(
        self,
        source: TrajectorySource,
        *,
        trajectory_file_store: TrajectoryFileStore | None,
        investigation_id: str = "",
        memory_guard: Callable[[], bool] | None = None,
        recorder: TrajectoryRecorder | NullTrajectoryRecorder | None = None,
        selector_sql: str = "",
        page_size: int = PAGE_SIZE,
        page_max_bytes: int = PAGE_MAX_BYTES,
    ) -> None:
        """Initializes the fetcher without reading from `source`.

        Args:
            source: Trajectory source that lists and loads documents.
            trajectory_file_store: Store for copied attachments, or None
                (treated as a failing store).
            investigation_id: Investigation id used as the `submit_query`
                execution id; a random hex id is generated when empty.
            memory_guard: Callable returning True when memory headroom is low,
                checked before each document. Uses a fresh `MemoryGuard` when
                omitted.
            recorder: Recorder that receives each attempted document.
            selector_sql: Investigation selector SQL, which this source
                rejects.
            page_size: Maximum number of documents per page.
            page_max_bytes: Maximum total raw JSON bytes of ingested documents
                per page; at least one document is always loaded per page.
        """
        self._source = source
        self._trajectory_file_store = trajectory_file_store
        self._investigation_id = investigation_id
        self._memory_guard: Callable[[], bool] = (
            memory_guard or MemoryGuard().should_stop
        )
        self._recorder = recorder or NullTrajectoryRecorder()
        self._selector_sql = selector_sql
        self._page_size = max(1, page_size)
        self._page_max_bytes = max(1, page_max_bytes)
        self._sampled: dict[str, list[SampledKey]] = {}
        self._ledger: dict[str, str] = {}
        self._memory_truncated = False
        self.counts = IngestionCounts()

    @property
    def has_selector(self) -> bool:
        """Whether the investigation carries a selector, which is refused."""
        return bool(self._selector_sql.strip())

    def precheck_selector(
        self,
        agent_name: str,
        start: dt.datetime,
        end: dt.datetime,
        limit: int = 100,
    ) -> selector.PrecheckResult:
        """Rejects the configured selector: a file source takes none.

        Args:
            agent_name: Unused.
            start: Unused.
            end: Unused.
            limit: Unused.

        Returns:
            A rejected `selector.PrecheckResult`.

        Raises:
            ValueError: If no selector is configured.
        """
        del agent_name, start, end, limit
        if not self.has_selector:
            raise ValueError("This fetcher holds no selector to precheck.")
        return selector.PrecheckResult(
            rejection=selector.build_source_rejection(self.TELEMETRY_SOURCE)
        )

    def count_scanned(
        self,
        agent_name: str,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
    ) -> int:
        """Counts the root documents in the window and records it on `counts`.

        Args:
            agent_name: Unused: a source holds one agent's trajectories.
            metric_type: Evaluation scope; a document is one session.
            start: Window start.
            end: Window end.

        Returns:
            How many root documents are in the window.
        """
        del agent_name
        counted = self._source.count_trajectories(start, end)
        scanned = counted.count
        logger.log(
            logging.WARNING if scanned == 0 else logging.INFO,
            "%s window holds %s%d ATIF document(s) before sampling.",
            metric_type.value,
            "at least " if counted.truncated else "",
            scanned,
        )
        self.counts.scanned += scanned
        return scanned

    def count_by_agent(
        self,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
    ) -> dict[str, int]:
        """Returns no agent names: AQuA does not filter files by `agent.name`.

        The empty-window message names `atif_uri` instead
        (`_sweep.render_empty_window_error`).

        Args:
            metric_type: Unused.
            start: Unused.
            end: Unused.

        Returns:
            An empty mapping.
        """
        del metric_type, start, end
        return {}

    def submit_query(
        self,
        agent_name: str,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
        limit: int = 100,
        *,
        sampling_seed: str | None = None,
    ) -> str:
        """Lists and samples window keys and stores them for paging.

        Args:
            agent_name: Unused because a source holds one agent's trajectories.
            metric_type: Evaluation scope; only multi-turn is supported.
            start: Window start.
            end: Window end.
            limit: Maximum number of documents to sample.
            sampling_seed: Optional seed forwarded to
                `TrajectorySource.list_trajectory_keys`.

        Returns:
            Execution id to pass to `fetch_page`: `investigation_id`, or a
            random hex id when `investigation_id` is empty.

        Raises:
            ValueError: If `metric_type` is single-turn.
        """
        if metric_type is not MetricType.MULTI_TURN:
            raise ValueError(
                f"{self.TELEMETRY_SOURCE} serves whole sessions only; single-turn "
                "evaluation of ATIF documents is not supported."
            )
        del agent_name
        sampled = self._source.list_trajectory_keys(
            start, end, limit, sampling_seed=sampling_seed
        )
        execution_id = self._investigation_id or uuid.uuid4().hex
        self._sampled[execution_id] = list(sampled)
        logger.info(
            "Sampled %d ATIF document(s) for investigation %s (limit=%d).",
            len(sampled),
            execution_id,
            limit,
        )
        return execution_id

    def fetch_page(
        self,
        execution_id: str,
        metric_type: MetricType,
        page_token: str | None = None,
    ) -> Page:
        """Loads, ingests, and records the next page of sampled documents.

        Checks the memory guard before loading each document. When memory
        headroom is low, stops the page, sets `memory_truncated`, and clears
        `next_page_token`. Documents processed before the stop are returned on
        the page, and unread documents are counted in `counts.unread`.

        Also ends the page early (without setting `memory_truncated`) once
        ingested document bytes reach `page_max_bytes`, flushing the recorder
        and returning `next_page_token` so large documents do not accumulate
        across a full `page_size` batch in memory.

        Args:
            execution_id: Execution id returned by `submit_query`.
            metric_type: Evaluation scope (unused beyond `submit_query`).
            page_token: Token from a previous call, or None for the first page.

        Returns:
            A `Page` with ingested documents in `trajectories`, each item's
            `SamplingRecord` in `sampling` when reported by the source, and an
            empty `dataset`.

        Raises:
            KeyError: If `execution_id` was not returned by `submit_query`.
        """
        del metric_type
        sampled = self._sampled[execution_id]
        start = int(page_token or 0)
        batch = sampled[start : start + self._page_size]
        trajectories: list[IngestedTrajectory] = []
        revisions: dict[str, str] = {}
        samplings: dict[str, SamplingRecord] = {}
        read = 0
        page_bytes = 0
        for position, entry in enumerate(batch):
            index = start + position + 1
            if self._memory_guard():
                logger.warning(
                    "Near memory limit before ATIF document %d/%d; stopping "
                    "page early.",
                    index,
                    len(sampled),
                )
                self._memory_truncated = True
                break
            read += 1
            ingested = self._load_and_ingest(entry.key)
            status = self._record(ingested, sampling=entry.sampling)
            if ingested.document is None or status is IngestStatus.NOT_INGESTED:
                continue
            trajectories.append(
                IngestedTrajectory(
                    trajectory_id=ingested.trajectory_id,
                    document=ingested.document,
                    partial=status is IngestStatus.PARTIAL,
                )
            )
            if ingested.agent_revision:
                revisions[ingested.trajectory_id] = ingested.agent_revision
            if entry.sampling is not None:
                samplings[ingested.trajectory_id] = entry.sampling
            page_bytes += ingested.size_bytes
            if page_bytes >= self._page_max_bytes:
                break
        self._recorder.flush()
        end = start + read
        if self._memory_truncated:
            self.counts.unread += len(sampled) - end
        next_page_token = (
            str(end)
            if end < len(sampled) and not self._memory_truncated
            else None
        )
        if next_page_token is None:
            self._sampled.pop(execution_id, None)
        return Page(
            dataset=EvaluationDataset(eval_cases=[]),
            next_page_token=next_page_token,
            memory_truncated=self._memory_truncated,
            revisions=revisions,
            trajectories=tuple(trajectories),
            sampling=samplings,
        )

    def _load_and_ingest(self, key: str) -> IngestedDocument:
        """Loads and ingests one sampled document without raising.

        Args:
            key: Key returned by `list_trajectory_keys`.

        Returns:
            The ingestion result for the document.
        """
        loaded: LoadedDocument | FailedDocument | None = None
        try:
            loaded = next(
                iter(self._source.load_trajectories([key])),
                FailedDocument(key=key, reason=LOAD_ERROR),
            )
            return ingest_atif_document(
                loaded,
                source=self._source,
                ledger=self._ledger,
                trajectory_file_store=self._trajectory_file_store,
            )
        except Exception as exc:
            logger.warning(
                "Ingesting ATIF document %r failed: %s",
                bound_text(key),
                type(exc).__name__,
            )
            return reject_loaded_document(
                FailedDocument(
                    key=key,
                    reason=INGEST_ERROR,
                    source_uri=loaded.source_uri
                    if loaded is not None
                    else None,
                    source_updated_at=loaded.source_updated_at
                    if loaded is not None
                    else None,
                ),
                INGEST_ERROR,
                ledger=self._ledger,
            )

    def _record(
        self,
        ingested: IngestedDocument,
        *,
        sampling: SamplingRecord | None = None,
    ) -> IngestStatus:
        """Records one ingested document and updates `counts`.

        Args:
            ingested: Ingestion result for the document.
            sampling: How the source picked the document, or None when unknown.

        Returns:
            The recorded and counted `IngestStatus`.
        """
        status = ingested.status
        self._recorder.add(
            trajectory_id=ingested.trajectory_id,
            session_id=ingested.session_id,
            trace_ids=(),
            status=status,
            agent_revision=ingested.agent_revision,
            trajectory=ingested.document,
            provenance=ingested.provenance,
            reason=ingested.reason,
            sampling=sampling,
        )
        if status is IngestStatus.NOT_INGESTED:
            self.counts.failed += 1
        elif status is IngestStatus.PARTIAL:
            self.counts.partial += 1
        else:
            self.counts.ingested += 1
        return status
