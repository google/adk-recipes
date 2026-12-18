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

"""Base class for BigQuery-backed fetchers that produce ATIF trajectories.

Subclasses supply source-specific BigQuery SQL and row-to-ATIF conversion; this
module owns single-turn refusal, row-level memory guarding, inline media
listing, and delegates validation, annotation, error isolation, counting, and
recording to `atif_ingest.AtifDocumentIngestor`.

Wiring::

    _sweep.run_sweep, preview
        │ precheck_selector(), count_scanned(), submit_query(), fetch_page()
        ▼
    BigQueryAtifFetcher(BigQueryJobFetcher)
        ├─► subclass: _prepare_page(), _extract_row_ids(), _convert_row()
        ├─► atif_ingest: resolve_inline_attachments(), AtifDocumentIngestor
        │                                             └──► TrajectoryRecorder.add()
        └─► MemoryGuard: should_stop()
"""

from __future__ import annotations

import abc
import dataclasses
import logging
from collections.abc import Mapping, Sequence
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import sampling
from ambient_quality_agent.tools.ingestion.atif_ingest import (
    AtifDocumentIngestor,
    resolve_inline_attachments,
)
from ambient_quality_agent.tools.ingestion.base import (
    BigQueryJobFetcher,
    MappedPage,
)
from ambient_quality_agent.tools.ingestion.models import (
    IngestedTrajectory,
    SamplingRecord,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    FailedDocument,
    LoadedDocument,
)
from google.api_core import exceptions as api_exceptions

if TYPE_CHECKING:
    import datetime as dt

logger = logging.getLogger(__name__)


@dataclasses.dataclass(frozen=True)
class RowIds:
    """Identifiers extracted from one BigQuery row before conversion.

    Extracted ahead of conversion so rejected rows still report their session
    and trace IDs to the trajectory recorder.
    """

    key: str
    """Stable row identifier used as the document key and fallback trajectory ID."""

    session_id: str | None = None
    """Session identifier for `source_session_id`, or None when unavailable."""

    trace_ids: tuple[str, ...] = ()
    """Cloud Trace IDs belonging to the row in chronological order."""


class BigQueryAtifFetcher(BigQueryJobFetcher):
    """`BigQueryJobFetcher` whose subclasses convert each SQL row to ATIF."""

    def __init__(
        self, *args: Any, copy_attachments: bool = True, **kwargs: Any
    ) -> None:
        """Initializes BigQuery job state and the shared ATIF document ingestor.

        Args:
            *args: Positional arguments forwarded to `BigQueryJobFetcher`.
            copy_attachments: Whether inline attachment copying is enabled.
                When False, inline attachments are omitted with
                `Reason.OUT_OF_SCOPE` instead of `Reason.READ_ERROR`.
            **kwargs: Keyword arguments forwarded to `BigQueryJobFetcher`.
        """
        super().__init__(*args, **kwargs)
        self._ingestor = AtifDocumentIngestor(
            recorder=self._recorder,
            counts=self.counts,
            trajectory_file_store=self._trajectory_file_store,
            source=None,
            copy_attachments=copy_attachments,
        )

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
        """Submits the multi-turn BigQuery ingestion job for ATIF conversion.

        Args:
            agent_name: Name of the observed agent.
            metric_type: Evaluation scope; only `MetricType.MULTI_TURN` is
                supported.
            start: Start of the time window.
            end: End of the time window.
            limit: Maximum number of sessions to sample.
            sampling_seed: Optional weighted-sampling seed.

        Returns:
            Completed BigQuery job ID usable with `fetch_page`.

        Raises:
            ValueError: If `metric_type` is not `MetricType.MULTI_TURN`.
        """
        if metric_type is not MetricType.MULTI_TURN:
            raise ValueError(
                f"{self.TELEMETRY_SOURCE} ATIF ingestion serves whole sessions "
                "only; single-turn evaluation of ATIF documents is not "
                "supported."
            )
        return super().submit_query(
            agent_name,
            metric_type,
            start,
            end,
            limit,
            sampling_seed=sampling_seed,
        )

    def _prepare_page(self, rows: Sequence[Mapping[str, Any]]) -> Any:
        """Runs an optional page-level batch load before per-row mapping.

        Subclasses that fetch telemetry per page (such as `CloudOpsAtifFetcher`
        calling `adk_otel_aqua.SpanReader`) override this hook and return
        page-scoped context passed to `_extract_row_ids` and `_convert_row`.

        Args:
            rows: Raw BigQuery result rows for the current page.

        Returns:
            Page-scoped context passed to `_extract_row_ids` and
            `_convert_row`, or None when rows are self-contained.
        """
        del rows
        return None

    @abc.abstractmethod
    def _extract_row_ids(
        self, row: Mapping[str, Any], page_context: Any = None
    ) -> RowIds:
        """Extracts stable identifiers from a raw BigQuery result row.

        Args:
            row: Raw BigQuery result row dictionary.
            page_context: Optional page-scoped context returned by
                `_prepare_page`.

        Returns:
            Identifiers describing the row's key, session, and trace IDs.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def _convert_row(
        self, row: Mapping[str, Any], page_context: Any = None
    ) -> dict[str, Any] | FailedDocument:
        """Converts one BigQuery result row into an ATIF document or failure.

        Implementations should return a `FailedDocument` for expected
        non-convertible telemetry and let `GoogleAPIError` propagate so
        upstream outages fail the sweep rather than recording failed sessions.

        Args:
            row: Raw BigQuery result row dictionary.
            page_context: Optional page-scoped context returned by
                `_prepare_page`.

        Returns:
            An unvalidated ATIF document dict, or a `FailedDocument` naming
            why conversion failed.
        """
        raise NotImplementedError

    def _map_page_result(
        self, rows: list[dict[str, Any]], metric_type: MetricType
    ) -> MappedPage:
        """Converts, ingests, and records one page of BigQuery rows as ATIF.

        Args:
            rows: Raw BigQuery result rows for the page.
            metric_type: Ingestion scope (multi-turn).

        Returns:
            A `MappedPage` carrying ingested ATIF trajectories, revisions, and
            sampling records keyed by resolved trajectory ID.
        """
        del metric_type
        if not rows:
            return MappedPage()
        total = len(rows)
        if self._memory_guard():
            logger.warning(
                "Near memory limit before loading page of %d row(s); stopping early.",
                total,
            )
            self.counts.unread += total
            self._memory_truncated = True
            return MappedPage()
        page_context = self._prepare_page(rows)
        trajectories: list[IngestedTrajectory] = []
        revisions: dict[str, str] = {}
        samplings: dict[str, SamplingRecord] = {}
        for index, row in enumerate(rows, start=1):
            if self._memory_guard():
                logger.warning(
                    "Near memory limit before row %d/%d; stopping page early.",
                    index,
                    total,
                )
                self.counts.unread += total - index + 1
                self._memory_truncated = True
                break
            if index % 100 == 0 or index == total:
                logger.info("Mapping row %d/%d.", index, total)
            ids = self._extract_row_ids(row, page_context)
            ingested = self._ingestor.load_and_ingest(
                ids.key,
                lambda row=row, ids=ids: self._load_row(row, ids, page_context),
                propagate=(api_exceptions.GoogleAPIError,),
            )
            record = sampling.parse_sampling_record(
                row.get(sampling.SAMPLING_COLUMN)
            )
            trajectory = self._ingestor.record(
                ingested,
                session_id=ids.session_id,
                trace_ids=ids.trace_ids,
                sampling=record,
            )
            if trajectory is None:
                continue
            trajectories.append(trajectory)
            if ingested.agent_revision:
                revisions[ingested.trajectory_id] = ingested.agent_revision
            if record is not None:
                samplings[ingested.trajectory_id] = record
        return MappedPage(
            trajectories=tuple(trajectories),
            revisions=revisions,
            samplings=samplings,
        )

    def _load_row(
        self,
        row: Mapping[str, Any],
        ids: RowIds,
        page_context: Any = None,
    ) -> LoadedDocument | FailedDocument:
        """Converts one BigQuery row and lists its inline attachments.

        Args:
            row: Raw BigQuery result row dictionary.
            ids: Identifiers extracted ahead of conversion.
            page_context: Optional page-scoped context returned by
                `_prepare_page`.

        Returns:
            A `LoadedDocument` ready for `ingest_atif_document`, or a
            `FailedDocument` when conversion rejected the row.
        """
        converted = self._convert_row(row, page_context)
        if isinstance(converted, FailedDocument):
            return converted
        locations, markers = resolve_inline_attachments(converted)
        return LoadedDocument(
            key=ids.key,
            document=converted,
            locations=locations,
            markers=markers,
        )
