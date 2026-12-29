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

"""Common interface for telemetry ingestion fetchers.

Wiring::

    _sweep, _common, preview
        │ precheck_selector(), count_scanned(), count_by_agent(),
        │ submit_query(), fetch_page()
        ▼
    BaseFetcher (ABC) ◄── implements ── TraceFileFetcher, atif_fetcher.AtifFetcher
        ▲ implements
        │
        │   observed_agent_config.access_check
        │     │ load_table(), count_scanned(), get_payload_ref()
        │     ▼
    BigQueryJobFetcher ─┬─► BigQuery: query jobs, dry runs, result pages
        ▲ subclass      ├─► selector: wrap(), find_table_violation(),
        │               │             build_selector_table_ref()
        │               ├─► sampling: build_weighted_target_ctes(),
        │               │             build_uniform_target_cte(),
        │               │             parse_sampling_record()
        │               ├─► TrajectoryRecorder.flush()
        │               └─► MemoryGuard: should_stop()
        │
        ├── BigQueryEvalCaseFetcher ─┬─► TrajectoryRecorder.add()
        │       ▲ subclass           └─► trajectory_files: store_trajectory_files()
        │       │                              └─► TrajectoryFileStore ──► ObjectStore
        │       ├── BigQueryFetcher
        │       └── CloudOpsFetcher, CloudLoggingFetcher
        │               └──► TraceAgentDataConverter ──► CachingGcsReader ──► GCS
        │
        └── bigquery_atif_fetcher.BigQueryAtifFetcher
                ▲ subclass   └──► atif_ingest.AtifDocumentIngestor
                │                     └──► TrajectoryRecorder.add()
                └── cloud_ops_atif_fetcher.CloudOpsAtifFetcher
"""

from __future__ import annotations

import abc
import dataclasses
import datetime as dt
import logging
import re
import uuid
from collections.abc import Callable, Sequence
from typing import Any, ClassVar, Protocol, runtime_checkable
from urllib.parse import urlparse

from agentplatform._genai.types import EvalCase, EvaluationDataset
from ambient_quality_agent import clients
from ambient_quality_agent.core._memory import MemoryGuard
from ambient_quality_agent.core.labels import build_request_labels
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import sampling, selector
from ambient_quality_agent.tools.ingestion.models import (
    IngestedTrajectory,
    IngestionCounts,
    MappedRow,
    Page,
    SamplingRecord,
)
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    TrajectoryFilesReport,
    TrajectoryFileStore,
    store_trajectory_files,
)
from ambient_quality_agent.tools.trajectories.models import IngestStatus
from ambient_quality_agent.tools.trajectories.recorder import (
    NullTrajectoryRecorder,
    TrajectoryRecorder,
)
from google.api_core import exceptions as api_exceptions
from google.cloud import bigquery, storage

logger = logging.getLogger(__name__)

# Resolves a ``gs://`` URI to its text content.
GcsReader = Callable[[str], str]

AGENT_COUNT_LIMIT = 20
"""Most agent names `BaseFetcher.count_by_agent` returns. Its answer is quoted
in an error message, where a shared telemetry table could otherwise list
hundreds."""

JOIN_BACK_MARGIN_DAYS = 7
"""Days an ingestion query reads past each end of the window when it joins the
selected sessions or traces back to the telemetry table for their rows. The
bound lets BigQuery prune partitions and satisfies `require_partition_filter`.
A session that started more than this margin before the window, or continues
more than this margin after it, is read only within that range."""


DEFAULT_JOB_TIMEOUT_MS = 30 * 60 * 1000
"""Server-side timeout of a telemetry query job when the caller sets none."""

MAX_BYTES_BILLED = 1 << 40
"""Most bytes one telemetry query job may bill: 1 TiB. BigQuery fails a job
that would bill more before it runs, and charges nothing for it."""

_BYTES_BILLED_LIMIT_REASON = "bytesBilledLimitExceeded"
"""BigQuery error reason of a job that `MAX_BYTES_BILLED` stopped."""


class QueryTooLargeError(Exception):
    """A telemetry query job would bill more than `MAX_BYTES_BILLED`."""

    def __init__(self) -> None:
        super().__init__(
            "The telemetry query would bill more than AQuA's limit of "
            f"{MAX_BYTES_BILLED >> 40} TiB per query. Shorten the lookback "
            "window (data_lookback_window) or use a narrower selector."
        )


def build_join_back_window(column: str) -> str:
    """Builds the filter bounding a join-back read to the widened window.

    Args:
        column: Timestamp column of the telemetry table, qualified by its alias.

    Returns:
        A SQL boolean expression on `column` that binds `@window_start` and
        `@window_end`, widened by `JOIN_BACK_MARGIN_DAYS` on both sides.
    """
    return (
        f"{column} BETWEEN"
        f" TIMESTAMP_SUB(@window_start, INTERVAL {JOIN_BACK_MARGIN_DAYS} DAY)"
        f" AND TIMESTAMP_ADD(@window_end, INTERVAL {JOIN_BACK_MARGIN_DAYS} DAY)"
    )


# Cache file content for tool definitions and system instructions as the
# filename is a hash of the content - no need to re-download the same
# content for every mapped row.
_CACHEABLE_REF_SUFFIXES = (
    "_tool.definitions.jsonl",
    "_system_instruction.jsonl",
)


@runtime_checkable
class GcsBytesReader(Protocol):
    """Protocol for GCS readers that return raw payload bytes without decoding."""

    def read_bytes(self, gcs_uri: str) -> bytes:
        """Reads raw bytes from a ``gs://`` URI.

        Args:
            gcs_uri: Cloud Storage object URI.

        Returns:
            Raw object bytes.
        """
        ...


class GcsClientReader:
    """Reads ``gs://`` URIs through one reused, injected `storage.Client`."""

    def __init__(self, client: storage.Client | None = None) -> None:
        self._client = client or clients.create_storage_client()

    def _resolve_blob(self, gcs_uri: str) -> storage.Blob:
        """Resolves a ``gs://`` URI to a `storage.Blob` handle.

        Args:
            gcs_uri: Cloud Storage object URI.

        Returns:
            Blob handle for `gcs_uri`.

        Raises:
            ValueError: If `gcs_uri` is not a valid ``gs://bucket/path`` URI.
        """
        parsed = urlparse(gcs_uri)
        if parsed.scheme != "gs" or not parsed.netloc:
            raise ValueError(f"Expected a gs:// URI, got {gcs_uri!r}.")
        return self._client.bucket(parsed.netloc).blob(parsed.path.lstrip("/"))

    def read_bytes(self, gcs_uri: str) -> bytes:
        """Downloads raw bytes from `gcs_uri` without decoding UTF-8.

        Args:
            gcs_uri: Cloud Storage object URI.

        Returns:
            Raw object bytes.
        """
        return self._resolve_blob(gcs_uri).download_as_bytes()

    def __call__(self, gcs_uri: str) -> str:
        return self._resolve_blob(gcs_uri).download_as_text()


class CachingGcsReader:
    """Reads and caches content-addressed GCS offload payloads by URI."""

    def __init__(self, reader: GcsReader | None = None) -> None:
        self._reader = reader if reader is not None else GcsClientReader()
        self._cache: dict[str, str] = {}
        self._bytes_cache: dict[str, bytes] = {}

    def _read_raw_bytes(self, gcs_uri: str) -> bytes:
        """Reads raw bytes from the underlying reader without round-tripping text.

        Args:
            gcs_uri: Cloud Storage object URI.

        Returns:
            Raw object bytes.
        """
        if isinstance(self._reader, GcsBytesReader):
            return self._reader.read_bytes(gcs_uri)
        return self._reader(gcs_uri).encode("utf-8")

    def read_bytes(self, gcs_uri: str) -> bytes:
        """Reads raw bytes from `gcs_uri`, caching content-addressed suffixes.

        Args:
            gcs_uri: Cloud Storage object URI.

        Returns:
            Raw object bytes.
        """
        if not gcs_uri.endswith(_CACHEABLE_REF_SUFFIXES):
            return self._read_raw_bytes(gcs_uri)
        cached = self._bytes_cache.get(gcs_uri)
        if cached is None:
            cached = self._read_raw_bytes(gcs_uri)
            self._bytes_cache[gcs_uri] = cached
        return cached

    def __call__(self, gcs_uri: str) -> str:
        if not gcs_uri.endswith(_CACHEABLE_REF_SUFFIXES):
            return self._reader(gcs_uri)
        cached = self._cache.get(gcs_uri)
        if cached is None:
            cached = self._reader(gcs_uri)
            self._cache[gcs_uri] = cached
        return cached


@dataclasses.dataclass(frozen=True)
class MappedPage:
    """One mapped BigQuery result page: either eval cases or ATIF trajectories."""

    cases: list[EvalCase] = dataclasses.field(default_factory=list)
    trajectories: tuple[IngestedTrajectory, ...] = ()
    revisions: dict[str, str] = dataclasses.field(default_factory=dict)
    samplings: dict[str, SamplingRecord] = dataclasses.field(
        default_factory=dict
    )


class BaseFetcher(abc.ABC):
    """Abstract telemetry fetcher."""

    counts: IngestionCounts
    """What this fetcher scanned, ingested and dropped over its whole scope."""

    @property
    @abc.abstractmethod
    def has_selector(self) -> bool:
        """Whether custom SQL filtering is configured for this fetcher.

        Determines if `precheck_selector` runs; fetchers without a selector
        use default sampling and require no validation.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def precheck_selector(
        self,
        agent_name: str,
        start: dt.datetime,
        end: dt.datetime,
        limit: int = 100,
    ) -> selector.PrecheckResult:
        """Validates the configured selector without executing the query.

        Verifies query syntax, projected columns, and table access (see
        `ambient_quality_agent.tools.ingestion.selector`). A lexical guard
        requires the selector to read the source's selector table by name and
        name no other table or view of its footprint, which a dry run of the
        selector table itself resolves; dry runs of both the standalone
        selector and the wrapped ingestion query must then reference exactly
        that footprint and call no routine outside it.

        Args:
            agent_name: Name of the target agent to bind in the query.
            start: Inclusive start timestamp of the ingestion window.
            end: Inclusive end timestamp of the ingestion window.
            limit: Maximum number of sessions to evaluate.

        Returns:
            Precheck outcome containing rejection details if validation fails.

        Raises:
            ValueError: If this fetcher has no selector configured.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def count_scanned(
        self,
        agent_name: str,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
    ) -> int:
        """Count the traces the window holds, before any sampling.

        The candidates `submit_query` samples from, without the sampling -- so
        the answer is the population the investigation's budget sampled from,
        and the denominator its ingestion counts are read against. Records the
        result on `counts` as well as returning it.

        Args:
            agent_name: Name of the observed agent.
            metric_type: Evaluation scope, which fixes the unit counted --
                sessions for ``MULTI_TURN``, traces/invocations for
                ``SINGLE_TURN``.
            start: Inclusive start of the time window.
            end: Inclusive end of the time window.

        Returns:
            How many traces the window holds for that agent and scope.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def count_by_agent(
        self,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
    ) -> dict[str, int]:
        """Count the traces the window holds for each agent name in it.

        The unit `count_scanned` counts, grouped by agent name instead of
        filtered on one, and with no selector applied. It answers the question
        an empty window raises: which names the telemetry does record, when the
        configured one matched nothing.

        Args:
            metric_type: Evaluation scope, which fixes the unit counted, as in
                `count_scanned`.
            start: Inclusive start of the time window.
            end: Inclusive end of the time window.

        Returns:
            Trace counts keyed by agent name, largest first and at most
            `AGENT_COUNT_LIMIT` of them. Traces that record no agent name are
            left out.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def submit_query(
        self,
        agent_name: str,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
        limit: int,
        *,
        sampling_seed: str | None = None,
    ) -> str:
        """Start a fetch for the given window and wait until it is ready.

        Args:
            agent_name: Name of the observed agent.
            metric_type: Evaluation scope selecting the query/mapping
                shape.
            start: Inclusive start of the time window.
            end: Inclusive end of the time window.
            limit: Maximum sessions (multi-turn) or turns (single-turn).
            sampling_seed: Seed of a weighted sample's random keys: the same
                seed over the same candidates picks the same sample. None
                draws a fresh seed.

        Returns:
            An opaque ``execution_id`` to pass to `fetch_page`.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def fetch_page(
        self,
        execution_id: str,
        metric_type: MetricType,
        page_token: str | None = None,
    ) -> Page:
        """Fetch one page of mapped evaluation cases.

        Args:
            execution_id: An id returned by `submit_query`.
            metric_type: Evaluation scope selecting the mapping shape.
                Must match the metric type passed to the originating
                `submit_query`.
            page_token: Token from a previous call; ``None`` starts at the
                first page.

        Returns:
            A `Page` wrapping an `EvaluationDataset` plus the next page
            token (``page.is_exhausted`` is ``True`` once none remain).
        """
        raise NotImplementedError


class BigQueryJobFetcher(BaseFetcher):
    """`BaseFetcher` that runs a paged BigQuery job over a single table.

    Owns the mechanical BigQuery plumbing shared by every table-backed
    fetcher: the client, the ``project.dataset.table`` reference, the
    submit-and-wait query with the standard
    ``agent_name``/``window_start``/``window_end``/``limit`` parameter
    binding, and the destination-table paging behind `fetch_page`.

    Subclasses supply only the parts that reflect their schema: the telemetry
    source they serve (`TELEMETRY_SOURCE`), its selector table's time
    column (`SELECTOR_TIME_COLUMN`) and starter selector
    (`STARTER_SELECTOR`), the SQL (the candidates of `_resolve_candidates`,
    `_build_ingestion_sql`, `_build_count_by_agent_sql` and the risk
    measures of `_build_measures_sql`), the required table schema
    (`SCHEMA_FILE`), and the page mapping (`_map_page_result`).
    `_build_target_ctes` turns a subclass's candidates into the sample the
    configured `sampling.SamplingMethod` calls for, and `_build_count_sql`
    counts them.
    """

    TELEMETRY_SOURCE: ClassVar[str]
    """Telemetry source key for this fetcher, determining its selector table."""

    SELECTOR_TIME_COLUMN: ClassVar[str]
    """Timestamp column of the selector table, which the footprint dry run
    filters on the investigation window."""

    STARTER_SELECTOR: ClassVar[str]
    """Selector over the selector table that picks the sessions multi-turn
    random sampling picks from, with a ``{table_ref}`` placeholder for the
    selector table. See `starter.build_starter_selector`."""

    SCHEMA_FILE: ClassVar[str]
    """File in `ambient_quality_shared.schemas` listing the columns this
    fetcher's queries require; update it when they change."""

    FOLLOWS_PAYLOAD_REFS: ClassVar[bool] = False
    """Whether ingestion reads message content from ``gs://`` objects the
    telemetry points at, and so needs read access to the payload bucket."""

    PAGE_SIZE: ClassVar[int | None] = None
    """Maximum rows requested per `list_rows` page, or None for BigQuery's
    default page sizing."""

    def __init__(
        self,
        project_id: str,
        dataset: str,
        table: str,
        location: str,
        *,
        observed_project_id: str = "",
        memory_guard: Callable[[], bool] | None = None,
        recorder: TrajectoryRecorder | NullTrajectoryRecorder | None = None,
        trajectory_file_store: TrajectoryFileStore | None = None,
        selector_sql: str = "",
        selector_ai_model: str = "",
        job_timeout_ms: int = DEFAULT_JOB_TIMEOUT_MS,
        sampling_method: sampling.SamplingMethod = sampling.SamplingMethod.UNIFORM,
    ) -> None:
        """Initialize the fetcher.

        Args:
            project_id: GCP project the query jobs run in: AQuA's own.
            dataset: BigQuery dataset holding `table`.
            table: BigQuery table/view to query.
            location: BigQuery location/region of the job and dataset
                (e.g. ``"us-central1"``).
            observed_project_id: GCP project of the observed agent, which
                owns `dataset`, when it is not `project_id`.
            memory_guard: Returns ``True`` when the process is near its
                memory limit; mapping then stops early (see
                `_map_page_result`).
                Inject an investigation-shared guard so both scopes measure growth from
                the same baseline; a fresh `MemoryGuard` is used when omitted.
            recorder: Where to report the trajectories this fetcher samples,
                injected the way a logger is -- it knows which investigation and agent
                the rows belong to, which a fetcher does not. Omitted outside a
                sweep, and then nothing is written.
            trajectory_file_store: Store for files attached to sampled
                conversations (see `trajectory_files`). When omitted, top-level
                files become text placeholders, and files in tool results
                remain inline.
            selector_sql: Agent-authored SQL query targeting specific sessions
                to review (see `ambient_quality_agent.tools.ingestion.selector`).
                When empty, multi-turn ingestion defaults to random sampling
                across the window.
            selector_ai_model: Model endpoint substituted into the selector's
                `AI.IF` calls (see
                `ambient_quality_agent.tools.ingestion.selector.wrap`).
            job_timeout_ms: Server-side execution timeout in milliseconds for
                every query job except dry runs, which do not execute.
            sampling_method: How `submit_query` picks trajectories from the
                candidates, with or without a selector (see
                `ambient_quality_agent.tools.ingestion.sampling`). Weighted
                sampling falls back to uniform when `count_scanned` last
                counted more than `sampling.WEIGHTED_CANDIDATE_LIMIT`
                candidates.
        """
        self._project_id = project_id
        self._observed_project_id = observed_project_id or project_id
        self._dataset = dataset
        self._table = table
        self._location = location
        self._client = clients.create_bigquery_client(project_id, location)
        self._memory_guard: Callable[[], bool] = (
            memory_guard or MemoryGuard().should_stop
        )
        self._memory_truncated = False
        self._recorder = recorder or NullTrajectoryRecorder()
        self._trajectory_file_store = trajectory_file_store
        self._selector_sql = selector_sql
        self._selector_ai_model = selector_ai_model
        self._job_timeout_ms = job_timeout_ms
        self._sampling_method = sampling_method
        self._candidates: int | None = None
        self.counts = IngestionCounts()

    @property
    def table_ref(self) -> str:
        """Fully-qualified ``project.dataset.table`` reference."""
        return f"{self._observed_project_id}.{self._dataset}.{self._table}"

    def load_table(self) -> bigquery.Table:
        """Reads the telemetry table's metadata.

        Returns:
            The table, with its schema.
        """
        return self._client.get_table(self.table_ref)

    @property
    def selector_table_id(self) -> str:
        """Table ID of the one table in the telemetry dataset a selector may read.

        See `selector.resolve_selector_table_id`.
        """
        return selector.resolve_selector_table_id(
            self.TELEMETRY_SOURCE, self._table
        )

    @property
    def has_selector(self) -> bool:
        """Whether a custom selector query replaces the default targets CTE."""
        return bool(self._selector_sql.strip())

    def _substitute_table_ref(self, template: str) -> str:
        """Substitute `table_ref` into a static SQL template.

        Template substitution occurs before splicing agent-authored SQL to
        prevent `str.format` from misinterpreting SQL braces (such as regex
        quantifiers or JSON literals) as format placeholders.

        Args:
            template: SQL template string containing a ``{table_ref}`` placeholder.

        Returns:
            SQL string with the fully-qualified table reference populated.
        """
        return template.format(table_ref=self.table_ref)

    def _resolve_targets(self, default_targets: str, id_column: str) -> str:
        """Resolve the targets CTE fragment for the current investigation.

        Uses the wrapped agent selector when provided; otherwise falls back to
        the default window-scoped targets template with the table reference
        substituted.

        Args:
            default_targets: Default targets SQL template containing a
                ``{table_ref}`` placeholder.
            id_column: ID column name required by the outer query join.

        Returns:
            SQL fragment ready for splicing into the main query CTE.
        """
        if not self.has_selector:
            return self._substitute_table_ref(default_targets)
        return selector.wrap(
            self._selector_sql,
            id_column,
            ai_model=self._selector_ai_model,
        )

    @abc.abstractmethod
    def _build_measures_sql(self, metric_type: MetricType) -> str:
        """Return the subquery of each window trajectory's risk measures.

        Weighted sampling scores the candidates on these; see
        `ambient_quality_agent.tools.ingestion.sampling`. The subquery reads
        the observed agent's telemetry in the window on its own, without the
        candidates, so that a selector among them runs only once.

        Args:
            metric_type: Ingestion scope, which fixes the unit measured:
                sessions for ``MULTI_TURN``, turns for ``SINGLE_TURN``.

        Returns:
            SQL subquery projecting the unit's id column and
            `sampling.MEASURE_COLUMNS`, at most one row per id, binding
            `@agent_name`, `@window_start` and `@window_end`.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def _resolve_candidates(self, metric_type: MetricType) -> tuple[str, str]:
        """Return the subquery of the trajectories an investigation samples from.

        The configured selector's matches where one applies, otherwise every
        trajectory of the observed agent in the window.

        Args:
            metric_type: Ingestion scope, which fixes the unit: sessions for
                ``MULTI_TURN``, turns for ``SINGLE_TURN``.

        Returns:
            The subquery, projecting the distinct candidate ids and binding at
            most `@agent_name`, `@window_start` and `@window_end`, and the
            name of its id column.
        """
        raise NotImplementedError

    def _build_target_ctes(
        self, metric_type: MetricType, target_cte: str
    ) -> str:
        """Builds the common table expressions that sample the candidates.

        Args:
            metric_type: Ingestion scope, passed to `_resolve_candidates` and
                `_build_measures_sql`.
            target_cte: Name of the expression holding the sample.

        Returns:
            The expressions, without ``WITH``; `target_cte` projects the
            candidates' id column and `sampling.SAMPLING_COLUMN`.
        """
        candidates, id_column = self._resolve_candidates(metric_type)
        if self._resolve_sampling_method() is sampling.SamplingMethod.WEIGHTED:
            return sampling.build_weighted_target_ctes(
                candidates=candidates,
                measures=self._build_measures_sql(metric_type),
                id_column=id_column,
                target_cte=target_cte,
            )
        return sampling.build_uniform_target_cte(
            candidates=candidates, id_column=id_column, target_cte=target_cte
        )

    def _resolve_sampling_method(self) -> sampling.SamplingMethod:
        """Chooses how the next ingestion query samples.

        Returns:
            The configured method, or uniform sampling in place of weighted
            when `count_scanned` last counted more candidates than
            `sampling.WEIGHTED_CANDIDATE_LIMIT`.
        """
        if (
            self._sampling_method is sampling.SamplingMethod.WEIGHTED
            and self._candidates is not None
            and self._candidates > sampling.WEIGHTED_CANDIDATE_LIMIT
        ):
            return sampling.SamplingMethod.UNIFORM
        return self._sampling_method

    def _build_count_sql(self, metric_type: MetricType) -> str:
        """Builds the query counting the candidates `_build_target_ctes` samples.

        Args:
            metric_type: Ingestion scope, passed to `_resolve_candidates`.

        Returns:
            SQL returning one row with a ``scanned`` count.
        """
        candidates, _ = self._resolve_candidates(metric_type)
        return f"SELECT COUNT(*) AS scanned FROM ({candidates})"  # noqa: S608 - may embed agent selector SQL, gated by precheck_selector's table guard and dry-run allowlist

    def _build_run_parameters(
        self,
        agent_name: str,
        start: dt.datetime,
        end: dt.datetime,
        limit: int,
        seed: str,
    ) -> list[bigquery.ScalarQueryParameter]:
        """Builds the parameters an ingestion query binds.

        Args:
            agent_name: Name of the observed agent.
            start: Window start timestamp.
            end: Window end timestamp.
            limit: Sampling budget.
            seed: Seed of a weighted sample's random keys.

        Returns:
            The scoping parameters and ``@limit``, plus
            `sampling.build_sampling_parameters` under weighted sampling.
        """
        parameters = _build_run_parameters(agent_name, start, end, limit)
        if self._resolve_sampling_method() is sampling.SamplingMethod.WEIGHTED:
            parameters += sampling.build_sampling_parameters(limit, seed)
        return parameters

    @abc.abstractmethod
    def _build_ingestion_sql(self, metric_type: MetricType) -> str:
        """Return the complete ingestion query for ``metric_type``.

        Args:
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            Executable SQL query string.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def _build_count_by_agent_sql(self, metric_type: MetricType) -> str:
        """Return the per-agent count query for ``metric_type``.

        The default targets population of `_build_count_sql`, without its agent
        filter, grouped by agent name. The agent-name column is where the
        sources' schemas differ, which is why each fetcher writes its own.

        Args:
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            Executable SQL query returning one ``agent_name`` and ``scanned``
            row per non-null agent name, binding only the window parameters.
        """
        raise NotImplementedError

    @abc.abstractmethod
    def _map_page_result(
        self, rows: list[dict[str, Any]], metric_type: MetricType
    ) -> MappedPage:
        """Map one page of raw query rows into cases or ATIF trajectories.

        Args:
            rows: Raw result rows for the page.
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            A `MappedPage` carrying the page's mapped trajectories or cases,
            revisions, and sampling records.
        """
        raise NotImplementedError

    def _build_job_config(
        self,
        parameters: Sequence[
            bigquery.ScalarQueryParameter | bigquery.ArrayQueryParameter
        ],
    ) -> bigquery.QueryJobConfig:
        """Builds the configuration every query job of this fetcher runs with.

        Args:
            parameters: Query parameters referenced by the query.

        Returns:
            A configuration binding `parameters`, labeled for billing, and
            bounded by the job timeout and `MAX_BYTES_BILLED`.
        """
        return bigquery.QueryJobConfig(
            query_parameters=list(parameters),
            # Billing attributes BigQuery bytes to the job, not to the caller,
            # so AQuA's label goes on the job.
            labels=build_request_labels(),
            job_timeout_ms=self._job_timeout_ms,
            maximum_bytes_billed=MAX_BYTES_BILLED,
        )

    def count_scanned(
        self,
        agent_name: str,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
    ) -> int:
        """Run the counting query and record its answer on `counts`.

        No ``limit`` is bound: the whole point of this query is that it has no
        ``LIMIT`` to bind one to.

        A zero logs at ``WARNING``. The sweep that follows will report a clean
        run over nothing, which reads the same in the logs whether the agent was
        idle or the name it filters on is wrong -- so the one line that knows the
        window was empty says so loudly enough to be found.

        Under a selector, the count reflects the selector subquery's matched rows
        rather than their intersection with telemetry. Enforcing that selectors
        read the selector table during `precheck_selector` prevents unbound or
        synthetic ID overcounting.

        Args:
            agent_name: Watched agent name.
            metric_type: Evaluation metric scope.
            start: Window start timestamp.
            end: Window end timestamp.

        Returns:
            Total matching trace count across the window.
        """
        sql = self._build_count_sql(metric_type)
        job_config = self._build_job_config(
            _build_scoping_parameters(agent_name, start, end)
        )
        rows = list(
            _wait_for_job(self._client.query(sql, job_config=job_config))
        )
        scanned = int(rows[0]["scanned"] or 0) if rows else 0
        logger.log(
            logging.WARNING if scanned == 0 else logging.INFO,
            "%s window holds %d trace(s) for agent %r before sampling.",
            metric_type.value,
            scanned,
            agent_name,
        )
        self.counts.scanned += scanned
        self._candidates = scanned
        return scanned

    def count_by_agent(
        self,
        metric_type: MetricType,
        start: dt.datetime,
        end: dt.datetime,
    ) -> dict[str, int]:
        """Run the per-agent counting query.

        Leaves `counts` alone: these traces are not the investigation's population.

        Args:
            metric_type: Evaluation metric scope.
            start: Window start timestamp.
            end: Window end timestamp.

        Returns:
            Trace counts keyed by agent name, largest first, at most
            `AGENT_COUNT_LIMIT` of them.
        """
        sql = (
            f"SELECT agent_name, scanned FROM ({self._build_count_by_agent_sql(metric_type)})\n"  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
            f"ORDER BY scanned DESC, agent_name\nLIMIT {AGENT_COUNT_LIMIT}"
        )
        job_config = self._build_job_config(
            [
                bigquery.ScalarQueryParameter(
                    "window_start", "TIMESTAMP", start
                ),
                bigquery.ScalarQueryParameter("window_end", "TIMESTAMP", end),
            ]
        )
        rows = _wait_for_job(self._client.query(sql, job_config=job_config))
        return {
            str(row["agent_name"]): int(row["scanned"] or 0) for row in rows
        }

    def get_payload_ref(
        self, agent_name: str, start: dt.datetime, end: dt.datetime
    ) -> str | None:
        """Returns one ``gs://`` payload reference from the agent's telemetry in a window.

        Ingestion follows these references to read offloaded message content, so
        reading one proves the payload bucket is readable. A source that does
        not follow references (`FOLLOWS_PAYLOAD_REFS` false) keeps this default.

        Args:
            agent_name: Watched agent name.
            start: Window start timestamp.
            end: Window end timestamp.

        Returns:
            A ``gs://`` URI, or None when the window holds no reference.
        """
        del agent_name, start, end
        return None

    def _select_payload_ref(
        self,
        template: str,
        agent_name: str,
        start: dt.datetime,
        end: dt.datetime,
    ) -> str | None:
        """Runs a query returning at most one ``ref`` column, and returns its value.

        Args:
            template: SQL template containing a ``{table_ref}`` placeholder and
                binding `@agent_name`, `@window_start` and `@window_end`.
            agent_name: Watched agent name.
            start: Window start timestamp.
            end: Window end timestamp.

        Returns:
            The reference, or None when the query returned none.
        """
        job_config = self._build_job_config(
            _build_scoping_parameters(agent_name, start, end)
        )
        sql = self._substitute_table_ref(template)
        rows = list(
            _wait_for_job(self._client.query(sql, job_config=job_config))
        )
        return str(rows[0]["ref"]) if rows and rows[0]["ref"] else None

    def precheck_selector(
        self,
        agent_name: str,
        start: dt.datetime,
        end: dt.datetime,
        limit: int = 100,
    ) -> selector.PrecheckResult:
        """Validates this fetcher's selector using lexical checks and BigQuery dry runs.

        The selector table's footprint comes from a dry run of the selector
        table itself, so a view the user attached as the telemetry table
        brings whatever base tables that dry run reports, in any dataset. The
        checks run in this order (see
        `ambient_quality_agent.tools.ingestion.selector`):
        1. `selector.find_lexical_violation`, then the lexical table guard
           (`selector.find_table_violation`) requiring the selector to name
           `selector_table_id`, both before any BigQuery call.
        2. Footprint dry run: reads the selector table over the window; its
           tables, views and routines form the footprint.
        3. The table guard again, refusing every other footprint entry; it is
           the only check that distinguishes a view from its base tables.
        4. Wrapped multi-turn query: verifies query validity and projection of
           `TARGET_COLUMN`, refuses routines outside the footprint, and
           requires its referenced tables and views to equal the footprint.
        5. Standalone selector query: requires the same for the isolated
           selector, catching tables pruned by the outer query and rejecting
           selectors that read no tables (e.g. literal ID lists) or only part
           of a view's footprint.

        Args:
            agent_name: Observed agent name, bound as `@agent_name`.
            start: Window start timestamp, bound as `@window_start`.
            end: Window end timestamp, bound as `@window_end`.
            limit: Evaluation sampling limit, bound as `@limit`.

        Returns:
            A `selector.PrecheckResult` indicating validation status and any
            rejection; when valid, the investigation query's referenced tables
            and estimated bytes.

        Raises:
            ValueError: If the fetcher does not have a configured `selector_sql`.
        """
        if not self.has_selector:
            raise ValueError("This fetcher holds no selector to precheck.")
        violation = selector.find_lexical_violation(self._selector_sql)
        if violation is None:
            violation = selector.find_table_violation(
                self._selector_sql,
                dataset=self._dataset,
                selector_table_id=self.selector_table_id,
                other_tables=frozenset(),
            )
        if violation is not None:
            return selector.PrecheckResult(rejection=violation)

        allowed = f"{self._dataset}.{self.selector_table_id}"
        footprint_job = self._submit_dry_run(
            self._build_footprint_sql(),
            _build_window_parameters(start, end),
            access_denied=selector.Rejection(
                reason=selector.RejectionReason.SELECTOR_TABLE_UNREADABLE,
                explanation=(
                    f"AQuA cannot read the selector table {allowed}, so no "
                    "selector over it can run. Grant AQuA's service account "
                    "read access to it; rewriting the selector will not help."
                ),
            ),
        )
        if isinstance(footprint_job, selector.PrecheckResult):
            return footprint_job
        footprint = frozenset(_extract_referenced_tables(footprint_job))
        footprint_routines = _extract_referenced_routines(footprint_job)
        violation = selector.find_table_violation(
            self._selector_sql,
            dataset=self._dataset,
            selector_table_id=self.selector_table_id,
            other_tables=frozenset(
                (entry.dataset_id, entry.table_id)
                for entry in footprint
                if not entry.matches(self._dataset, self.selector_table_id)
            ),
        )
        if violation is not None:
            return selector.PrecheckResult(rejection=violation)

        reads_unreadable_table = selector.Rejection(
            reason=selector.RejectionReason.UNAUTHORIZED_TABLE,
            explanation=(
                f"The selector may only read the selector table {allowed}. "
                "It reads a table AQuA cannot read."
            ),
        )
        run_sql = self._build_ingestion_sql(MetricType.MULTI_TURN)
        run_job = self._submit_dry_run(
            run_sql,
            # A dry run picks nothing, so any seed will do.
            self._build_run_parameters(
                agent_name, start, end, limit, seed="precheck"
            ),
            access_denied=reads_unreadable_table,
        )
        if isinstance(run_job, selector.PrecheckResult):
            return run_job
        if (
            routine_call := _find_routine_violation(run_job, footprint_routines)
        ) is not None:
            return routine_call
        run_tables = _extract_referenced_tables(run_job)
        off_allowlist = self._find_footprint_violation(run_tables, footprint)
        if off_allowlist is not None:
            return off_allowlist

        # Dry-run the standalone selector to verify it reads the selector table.
        # Omits `@limit` because standalone selectors do not accept sampling limits.
        selector_job = self._submit_dry_run(
            selector.build_standalone_selector(
                self._selector_sql,
                ai_model=self._selector_ai_model,
            ),
            _build_scoping_parameters(agent_name, start, end),
            access_denied=reads_unreadable_table,
        )
        if isinstance(selector_job, selector.PrecheckResult):
            return selector_job
        if (
            routine_call := _find_routine_violation(
                selector_job, footprint_routines
            )
        ) is not None:
            return routine_call
        off_selector_table = self._find_footprint_violation(
            _extract_referenced_tables(selector_job), footprint
        )
        if off_selector_table is not None:
            return off_selector_table

        return selector.PrecheckResult(
            referenced_tables=_format_table_names(run_tables),
            estimated_bytes=int(run_job.total_bytes_processed or 0),
        )

    def _build_footprint_sql(self) -> str:
        """Builds the query whose dry run resolves the selector table's footprint.

        It filters on the window as every legitimate selector does, so a table
        that requires a partition filter accepts it.

        Returns:
            SQL reading every column of the selector table, binding
            `@window_start` and `@window_end`.
        """
        table_ref = selector.build_selector_table_ref(
            self.TELEMETRY_SOURCE,
            project_id=self._observed_project_id,
            dataset=self._dataset,
            telemetry_table=self._table,
        )
        return (
            f"SELECT * FROM `{table_ref}` "  # noqa: S608 - trusted identifiers from deployment configuration
            f"WHERE {self.SELECTOR_TIME_COLUMN} BETWEEN @window_start AND @window_end"
        )

    def _submit_dry_run(
        self,
        sql: str,
        parameters: list[bigquery.ScalarQueryParameter],
        *,
        access_denied: selector.Rejection,
    ) -> bigquery.QueryJob | selector.PrecheckResult:
        """Executes a dry run to validate a query without running it.

        Args:
            sql: SQL query to validate.
            parameters: Scalar query parameters referenced by the query.
            access_denied: Rejection to return when BigQuery refuses the dry
                run with reason `accessDenied`.

        Returns:
            The planned BigQuery QueryJob, or a rejected `PrecheckResult` if
            BigQuery returns a client error (4xx). Server errors (5xx)
            propagate.
        """
        job_config = bigquery.QueryJobConfig(
            query_parameters=parameters,
            labels=build_request_labels(),
            dry_run=True,
            # Query caching is disabled so the dry run reports actual table references and byte estimates.
            use_query_cache=False,
        )
        try:
            return self._client.query(sql, job_config=job_config)
        except api_exceptions.ClientError as exc:
            if _extract_error_reason(exc) == "accessDenied":
                return selector.PrecheckResult(rejection=access_denied)
            return selector.PrecheckResult(
                rejection=_build_sanitized_rejection(exc, sql)
            )

    def _find_footprint_violation(
        self, referenced: tuple[_Table, ...], footprint: frozenset[_Table]
    ) -> selector.PrecheckResult | None:
        """Verifies that a dry run resolved exactly the selector table's footprint.

        Args:
            referenced: Table and view references resolved during the dry run.
            footprint: Tables and views the selector table's own dry run
                resolved.

        Returns:
            None if the referenced tables and views equal a non-empty
            `footprint`; otherwise a rejected PrecheckResult detailing the
            mismatch.
        """
        if footprint and frozenset(referenced) == footprint:
            return None
        return selector.PrecheckResult(
            rejection=selector.Rejection(
                reason=selector.RejectionReason.UNAUTHORIZED_TABLE,
                explanation=_explain_table_mismatch(
                    referenced,
                    footprint,
                    dataset=self._dataset,
                    selector_table_id=self.selector_table_id,
                ),
            ),
            referenced_tables=_format_table_names(referenced),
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
        """Submit a background query job and wait for it to complete.

        The query shape depends on ``metric_type`` (session-level for
        ``MULTI_TURN``, turn-level for ``SINGLE_TURN``). ``limit`` is the
        per-metric budget: the number of sessions/turns to retrieve.

        Args:
            agent_name: Watched agent's name (bound as ``@agent_name``).
            metric_type: Evaluation scope selecting the query.
            start: Inclusive start of the time window.
            end: Inclusive end of the time window.
            limit: Maximum sessions (multi-turn) or turns (single-turn).
            sampling_seed: Seed of a weighted sample's random keys (bound as
                ``@sampling_seed``); None draws a fresh one. Unused under
                uniform sampling.

        Returns:
            The completed job's id, usable with `fetch_page`.
        """
        method = self._resolve_sampling_method()
        if method is not self._sampling_method:
            logger.warning(
                "The %s window holds %d candidates, more than weighted "
                "sampling can rank (%d); sampling them uniformly.",
                metric_type.value,
                self._candidates,
                sampling.WEIGHTED_CANDIDATE_LIMIT,
            )
        sql = self._build_ingestion_sql(metric_type)
        seed = uuid.uuid4().hex if sampling_seed is None else sampling_seed
        job_config = self._build_job_config(
            self._build_run_parameters(agent_name, start, end, limit, seed)
        )

        query_job = self._client.query(sql, job_config=job_config)
        logger.info(
            "Submitted %s ingestion job %s for agent %r (limit=%d, %s sampling, "
            "seed %r).",
            metric_type.value,
            query_job.job_id,
            agent_name,
            limit,
            method.value,
            seed,
        )
        _wait_for_job(query_job)
        logger.info("Ingestion job %s completed.", query_job.job_id)
        return query_job.job_id

    def fetch_page(
        self,
        execution_id: str,
        metric_type: MetricType,
        page_token: str | None = None,
    ) -> Page:
        """Fetch one page of a completed query's results.

        Args:
            execution_id: A BigQuery job id returned by `submit_query`.
            metric_type: Evaluation scope selecting the mapping shape.
                Must match the metric type used in the originating
                `submit_query`.
            page_token: Token from a previous call; ``None`` starts at the
                first page.

        Returns:
            A `Page` carrying the mapped `EvaluationDataset` (eval-case
            fetchers) or ATIF `trajectories` (ATIF fetchers), together with the
            token for the next page (``page.is_exhausted`` is ``True`` once
            none remain).
        """
        rows, next_page_token, total_rows = self._fetch_page_rows(
            execution_id, page_token
        )
        mapped = self._map_page_result(rows, metric_type)
        # One write per page: the unit ingestion produces, and what the store
        # is sized for.
        self._recorder.flush()
        if self._memory_truncated:
            if total_rows is not None:
                attempted = (
                    self.counts.ingested
                    + self.counts.partial
                    + self.counts.failed
                )
                self.counts.unread = max(
                    self.counts.unread, total_rows - attempted
                )
            next_page_token = None
        logger.debug(
            "Fetched page from job %s: %d case(s), %d trajectory(s), "
            "exhausted=%s, truncated=%s.",
            execution_id,
            len(mapped.cases),
            len(mapped.trajectories),
            next_page_token is None,
            self._memory_truncated,
        )
        return Page(
            dataset=EvaluationDataset(eval_cases=mapped.cases),
            next_page_token=next_page_token,
            memory_truncated=self._memory_truncated,
            revisions=mapped.revisions,
            trajectories=mapped.trajectories,
            sampling=mapped.samplings,
        )

    def _fetch_page_rows(
        self, execution_id: str, page_token: str | None
    ) -> tuple[list[dict[str, Any]], str | None, int | None]:
        """Read one page of a completed job's destination table.

        Args:
            execution_id: BigQuery job ID whose destination table to page.
            page_token: Next page token, or None for the initial page.

        Returns:
            The page's raw rows (as dicts), the next page token (or ``None``
            once no pages remain), and the destination table's total row count
            when reported by BigQuery.
        """
        query_job = self._client.get_job(execution_id, location=self._location)
        if not isinstance(query_job, bigquery.QueryJob):
            raise TypeError(
                f"Job {execution_id} is a {type(query_job).__name__}, not a QueryJob."
            )
        destination = query_job.destination
        if destination is None:
            raise ValueError(
                f"Job {execution_id} has no destination table to page over."
            )

        if self.PAGE_SIZE is not None:
            row_iterator = self._client.list_rows(
                destination, page_token=page_token, page_size=self.PAGE_SIZE
            )
        else:
            row_iterator = self._client.list_rows(
                destination, page_token=page_token
            )
        page = next(row_iterator.pages)
        rows = [dict(row.items()) for row in page]
        total_rows = (
            row_iterator.total_rows
            if type(row_iterator.total_rows) is int
            else None
        )
        return rows, (row_iterator.next_page_token or None), total_rows


class BigQueryEvalCaseFetcher(BigQueryJobFetcher):
    """`BigQueryJobFetcher` that maps each query row to an `EvalCase`.

    Handles row-level memory guarding, inline file storage via
    `store_trajectory_files`, outcome counting, and recording for `AgentData`
    fetchers.
    """

    @abc.abstractmethod
    def _map_row(
        self, row: dict[str, Any], metric_type: MetricType
    ) -> MappedRow:
        """Map one raw row to a `MappedRow`: a case, no case, or a partial one.

        Args:
            row: Raw query result row dictionary.
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            Mapped row carrying the case and ingestion metadata.
        """
        raise NotImplementedError

    def _map_page_result(
        self, rows: list[dict[str, Any]], metric_type: MetricType
    ) -> MappedPage:
        """Wraps `_map_page` into a `MappedPage` for `BigQueryJobFetcher`.

        Args:
            rows: Raw result rows for the page.
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            A `MappedPage` carrying cases, revisions, and sampling records.
        """
        cases, revisions, samplings = self._map_page(rows, metric_type)
        return MappedPage(cases=cases, revisions=revisions, samplings=samplings)

    def _map_page(
        self, rows: list[dict[str, Any]], metric_type: MetricType
    ) -> tuple[list[EvalCase], dict[str, str], dict[str, SamplingRecord]]:
        """Map a page of rows to cases, tallying outcomes and guarding memory.

        Results accumulate across pages, and a row's content (inline or
        GCS-resolved) can be large; on a memory-capped job this risks an
        OOM-kill with no traceback. Before each row the memory guard checks
        whether little headroom remains: when so, stop mapping and set
        `_memory_truncated` so `fetch_page` stops paging. The cases mapped
        so far are still evaluated.

        Every row in `rows` lands in exactly one bucket of `counts` --
        attempted rows in `ingested`, `partial` or `failed`, and rows a memory
        stop left unmapped in `unread`. Each attempted row is reported to the
        recorder with the matching `IngestStatus`, so a row's counter and its
        stored status are the same decision rather than two that can disagree.

        Every attempted row is also reported to the recorder, dropped ones
        included: a row that produced no case is still a trajectory the
        investigation sampled and failed to use, and it is what explains a
        sample smaller than the budget. Rows a memory stop left unread are
        counted in `counts.unread` and reported to nobody, as they were never
        ingested.

        The case goes with the ids, so the recorder can store the trajectory
        bundle as well as name it. A dropped row passes ``None``, and is the
        one case that gets an investigation trajectory and no trajectory bundle
        -- there is nothing to store.

        Before classifying and recording a case, `store_trajectory_files`
        replaces inline file bytes with object store links or text
        placeholders, so neither the recorder nor the returned cases retain
        top-level file bytes. A failed file write marks the row as partial,
        just like an unreadable payload reference.

        Args:
            rows: Raw result rows for the page.
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            Tuple of `(cases, revisions, samplings)`, where `revisions` and
            `samplings` are keyed by ``eval_case_id``.
        """
        total = len(rows)
        cases: list[EvalCase] = []
        revisions: dict[str, str] = {}
        files = TrajectoryFilesReport()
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
            # Every 100th row, plus the last, so small pages still report once.
            if index % 100 == 0 or index == total:
                logger.info("Mapping row %d/%d.", index, total)
            mapped = self._map_row(row, metric_type)
            if mapped.case is not None:
                stored = store_trajectory_files(
                    mapped.case, self._trajectory_file_store
                )
                files.add(stored)
                if stored.failed and not mapped.partial:
                    mapped = dataclasses.replace(mapped, partial=True)
            # One classification, used twice: it picks the counter to bump and
            # it is the status the trajectory store keeps. A fetcher says what
            # it found; this says what became of it.
            status = _resolve_ingest_status(mapped)
            record = sampling.parse_sampling_record(
                row.get(sampling.SAMPLING_COLUMN)
            )
            # The case goes with the ids: this is the one moment that holds
            # both, and archiving it here is what keeps the payload store off
            # every other phase's plumbing.
            self._recorder.add(
                trajectory_id=mapped.trajectory_id,
                session_id=mapped.session_id,
                trace_ids=mapped.trace_ids,
                status=status,
                case=mapped.case,
                agent_revision=mapped.agent_revision,
                sampling=record,
            )
            if mapped.case is None:
                self.counts.failed += 1
                continue
            if status is IngestStatus.PARTIAL:
                self.counts.partial += 1
            else:
                self.counts.ingested += 1
            cases.append(mapped.case)
            if mapped.agent_revision and mapped.case.eval_case_id:
                revisions[mapped.case.eval_case_id] = mapped.agent_revision
            if record is not None and mapped.case.eval_case_id:
                samplings[mapped.case.eval_case_id] = record
        if files.total:
            logger.info(
                "Trajectory files on this page: %d stored, %d not stored, "
                "%d failed.",
                files.stored,
                files.not_stored,
                files.failed,
            )
        return cases, revisions, samplings


def _build_scoping_parameters(
    agent_name: str, start: dt.datetime, end: dt.datetime
) -> list[bigquery.ScalarQueryParameter]:
    """Constructs query parameters for agent scoping and time window boundaries.

    Args:
        agent_name: Name of the observed agent (`@agent_name`).
        start: Start timestamp of the window (`@window_start`).
        end: End timestamp of the window (`@window_end`).

    Returns:
        List of configured BigQuery scalar query parameters.
    """
    return [
        bigquery.ScalarQueryParameter("agent_name", "STRING", agent_name),
        *_build_window_parameters(start, end),
    ]


def _build_window_parameters(
    start: dt.datetime, end: dt.datetime
) -> list[bigquery.ScalarQueryParameter]:
    """Constructs query parameters for the time window boundaries.

    Args:
        start: Start timestamp of the window (`@window_start`).
        end: End timestamp of the window (`@window_end`).

    Returns:
        List of configured BigQuery scalar query parameters.
    """
    return [
        bigquery.ScalarQueryParameter("window_start", "TIMESTAMP", start),
        bigquery.ScalarQueryParameter("window_end", "TIMESTAMP", end),
    ]


def _build_run_parameters(
    agent_name: str, start: dt.datetime, end: dt.datetime, limit: int
) -> list[bigquery.ScalarQueryParameter]:
    """Build standard query parameters for BigQuery ingestion jobs.

    Args:
        agent_name: Name of the observed agent.
        start: Window start timestamp.
        end: Window end timestamp.
        limit: Sampling budget limit.

    Returns:
        List of configured scalar query parameters.
    """
    return [
        *_build_scoping_parameters(agent_name, start, end),
        bigquery.ScalarQueryParameter("limit", "INT64", limit),
    ]


def _wait_for_job(job: bigquery.QueryJob) -> bigquery.table.RowIterator:
    """Waits for a query job to finish, translating a byte-cap failure.

    Args:
        job: Submitted query job.

    Returns:
        The job's result rows.

    Raises:
        QueryTooLargeError: If the job would bill more than `MAX_BYTES_BILLED`.
    """
    try:
        return job.result()
    except api_exceptions.GoogleAPICallError as exc:
        # BigQuery reports the cap as a 500 whose error carries a server stack
        # trace, so the reason identifies it and the original is not chained.
        if _extract_error_reason(exc) == _BYTES_BILLED_LIMIT_REASON:
            raise QueryTooLargeError() from None
        raise


def _extract_error_reason(exc: Exception) -> str | None:
    """Extracts the reason of the first error a BigQuery failure reports.

    Args:
        exc: Exception raised by BigQuery.

    Returns:
        The reason, such as ``"invalidQuery"``, or None when there is none.
    """
    errors = getattr(exc, "errors", None) or []
    first = errors[0] if errors else None
    return first.get("reason") if isinstance(first, dict) else None


@dataclasses.dataclass(frozen=True, order=True)
class _Table:
    """Table reference resolved by a BigQuery dry run."""

    project: str
    dataset_id: str
    table_id: str

    def __str__(self) -> str:
        return f"{self.project}.{self.dataset_id}.{self.table_id}"

    def matches(self, dataset: str, table: str) -> bool:
        """Check whether this table matches a dataset and table name regardless of project.

        Args:
            dataset: Expected dataset name.
            table: Expected table name.

        Returns:
            True if dataset and table IDs match, False otherwise.
        """
        return self.dataset_id == dataset and self.table_id == table


def _extract_query_statistics(job: bigquery.QueryJob) -> dict[str, Any]:
    """Extract the `statistics.query` section of a query job's resource.

    The client library exposes `referencedTables` but neither
    `referencedLogicalViews` nor `referencedRoutines`, and `to_api_repr` leaves
    the statistics out, so they are read from the resource the job holds.

    Args:
        job: BigQuery query job.

    Returns:
        The job's query statistics, or an empty dict when it has none.
    """
    return job._properties.get("statistics", {}).get("query", {})


def _extract_referenced_tables(job: bigquery.QueryJob) -> tuple[_Table, ...]:
    """Extract sorted, deduplicated table and view references resolved by a dry run.

    Args:
        job: BigQuery query job from a dry run.

    Returns:
        Sorted tuple of the unique tables and logical views referenced by the
        job.
    """
    views = _extract_query_statistics(job).get("referencedLogicalViews", ())
    return tuple(
        sorted(
            {
                _Table(table.project, table.dataset_id, table.table_id)
                for table in job.referenced_tables
            }
            | {
                _Table(view["projectId"], view["datasetId"], view["tableId"])
                for view in views
            }
        )
    )


def _extract_referenced_routines(job: bigquery.QueryJob) -> frozenset[str]:
    """Extracts the routines a dry run resolved.

    Args:
        job: BigQuery query job from a dry run.

    Returns:
        The routines, as ``project.dataset.routine``.
    """
    return frozenset(
        f"{routine['projectId']}.{routine['datasetId']}.{routine['routineId']}"
        for routine in _extract_query_statistics(job).get(
            "referencedRoutines", ()
        )
    )


def _find_routine_violation(
    job: bigquery.QueryJob, allowed: frozenset[str]
) -> selector.PrecheckResult | None:
    """Verifies that a dry run resolved no routine beyond the allowed ones.

    Args:
        job: BigQuery query job from a dry run.
        allowed: Routines the selector table's own definition calls, as
            ``project.dataset.routine``; empty allows none.

    Returns:
        None if every routine the job references is in `allowed`; otherwise
        a rejected PrecheckResult naming the others.
    """
    routines = sorted(_extract_referenced_routines(job) - allowed)
    if not routines:
        return None
    return selector.PrecheckResult(
        rejection=selector.Rejection(
            reason=selector.RejectionReason.UNAUTHORIZED_ROUTINE,
            explanation=(
                "A selector may call only built-in functions and the routines "
                f"its selector table calls; this one calls {', '.join(routines)}."
            ),
        ),
        referenced_tables=_format_table_names(_extract_referenced_tables(job)),
    )


def _format_table_names(referenced: tuple[_Table, ...]) -> tuple[str, ...]:
    """Format table references as fully qualified strings for diagnostic output.

    Args:
        referenced: Table references to format.

    Returns:
        Tuple of formatted 'project.dataset.table' strings.
    """
    return tuple(str(table) for table in referenced)


def _explain_table_mismatch(
    referenced: tuple[_Table, ...],
    expected: frozenset[_Table],
    *,
    dataset: str,
    selector_table_id: str,
) -> str:
    """Generates an explanation when resolved tables do not match the footprint.

    Names only table references to avoid leaking raw BigQuery error details.

    Args:
        referenced: Tables and views resolved by the dry run.
        expected: Tables and views the selector table's own dry run resolved.
        dataset: Telemetry dataset holding the selector table.
        selector_table_id: Table ID of the one table the selector may read.

    Returns:
        Explanation naming the selector table as ``dataset.table``, the tables
        read that are not allowed, and the footprint tables not read.
    """
    allowed = f"{dataset}.{selector_table_id}"
    if not referenced:
        return (
            f"The selector must read the selector table {allowed}, "
            "but it reads no table at all."
        )
    parts = [f"The selector may only read the selector table {allowed}."]
    not_allowed = sorted(frozenset(referenced) - expected)
    if not_allowed:
        parts.append(
            f"It reads tables it may not: {', '.join(_format_table_names(tuple(not_allowed)))}."
        )
    missing = sorted(expected - frozenset(referenced))
    if missing:
        parts.append(
            f"It does not resolve to {', '.join(_format_table_names(tuple(missing)))}, which "
            f"reading {allowed} requires."
        )
    return " ".join(parts)


_ERROR_LOCATION = re.compile(r"\[(\d+):\d+\]")
"""BigQuery line-column error pointer pattern."""

_MAX_SNIPPET_CHARS = 120
"""Maximum character length for quoted SQL error snippets."""


def _build_sanitized_rejection(exc: Exception, sql: str) -> selector.Rejection:
    """Construct a sanitized `Rejection` from a BigQuery dry-run failure.

    Omits raw error messages to avoid exposing row data, returning only the
    BigQuery error reason and the truncated line of query text referenced in the error.

    Args:
        exc: Exception raised by BigQuery.
        sql: Query submitted to BigQuery, used to locate the error line.

    Returns:
        A `selector.Rejection` with reason `INVALID_SQL`.
    """
    reason = _extract_error_reason(exc)
    detail = f"BigQuery rejected the selector (reason: {reason or type(exc).__name__})."
    location = _ERROR_LOCATION.search(str(exc))
    if location is not None:
        lines = sql.splitlines()
        index = int(location.group(1)) - 1
        if 0 <= index < len(lines):
            snippet = lines[index].strip()[:_MAX_SNIPPET_CHARS]
            detail += f" Check this line of the query: {snippet!r}"
    return selector.Rejection(
        reason=selector.RejectionReason.INVALID_SQL, explanation=detail
    )


def _resolve_ingest_status(mapped: MappedRow) -> IngestStatus:
    """Classify one attempted row: what did ingestion make of it?

    Dropped outranks partial. A row that produced no case lost everything
    rather than some of it, so `MappedRow.partial` says nothing about it.

    Args:
        mapped: Mapped row result.

    Returns:
        IngestStatus outcome (NOT_INGESTED, PARTIAL, or INGESTED).
    """
    if mapped.case is None:
        return IngestStatus.NOT_INGESTED
    return IngestStatus.PARTIAL if mapped.partial else IngestStatus.INGESTED
