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

"""Cloud Trace `_AllSpans` ingestion producing ATIF trajectories.

`CloudOpsAtifFetcher` runs AQuA's candidate-sampling query (`TargetSessions`)
in BigQuery to pick up to `limit` session IDs, then loads each page's traces
and spans through `adk_otel_aqua.SpanReader`, reads correlated Cloud Logging
entries through `adk_otel_aqua.LogReader` only when spans require log rows,
resolves offloaded GCS payloads through `CachingGcsReader`, and converts each
session to ATIF via `adk_otel_aqua.telemetry_to_atif`.

Wiring::

    _sweep.run_sweep, preview
        │ precheck_selector(), count_scanned(), submit_query(), fetch_page()
        ▼
    CloudOpsAtifFetcher(BigQueryAtifFetcher)
        ├─► cloud_ops_sql: build_multi_turn_targets(), build_measures_sql()
        ├─► adk_otel_aqua.SpanReader
        │       ├─► fetch_session_trace_ids() ──► _run_span_query() ──► BigQuery
        │       └─► fetch_spans() ─────────────► _run_span_query() ──► BigQuery
        ├─► adk_otel_aqua: needs_log_rows(), LogReader ──► LogFetcher ──► Cloud Logging
        ├─► adk_otel_aqua.telemetry_to_atif()
        │       └──► _read_payload_bytes() ──► CachingGcsReader ──► GCS
        └─► BigQueryAtifFetcher ──► atif_ingest.AtifDocumentIngestor
"""

from __future__ import annotations

import dataclasses
import datetime as dt
import logging
from collections.abc import Callable, Mapping, Sequence
from typing import TYPE_CHECKING, Any, Protocol

from adk_otel_aqua import (
    LogReader,
    LogRow,
    SpanReader,
    SpanRow,
    TrajectoryNotConvertible,
    TrajectoryTelemetry,
    needs_log_rows,
    telemetry_to_atif,
)
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import (
    atif_fetcher,
    cloud_ops_sql,
    sampling,
    selector,
)
from ambient_quality_agent.tools.ingestion.base import (
    DEFAULT_JOB_TIMEOUT_MS,
    JOIN_BACK_MARGIN_DAYS,
    CachingGcsReader,
    GcsBytesReader,
    GcsReader,
    _wait_for_job,
)
from ambient_quality_agent.tools.ingestion.bigquery_atif_fetcher import (
    BigQueryAtifFetcher,
    RowIds,
)
from ambient_quality_agent.tools.ingestion.log_fetcher import (
    LOG_TIME_BUFFER,
    LogFetcher,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    FailedDocument,
    bound_text,
)
from google.api_core import exceptions as api_exceptions
from google.cloud import bigquery

if TYPE_CHECKING:
    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )
    from ambient_quality_agent.tools.trajectories.recorder import (
        NullTrajectoryRecorder,
        TrajectoryRecorder,
    )

logger = logging.getLogger(__name__)

DEFAULT_CLOUD_OPS_TABLE = "_AllSpans"
SESSION_REVIEW_MODE = "session_review"

# Fallback duration when every span in a trace has an unset or non-increasing
# end timestamp (e.g. in-flight spans), so correlated logs are still read.
_OPEN_LOG_WINDOW_DURATION = dt.timedelta(hours=1)
_NANOS_PER_SECOND = 1_000_000_000
_NANOS_PER_MICROSECOND = 1_000


@dataclasses.dataclass(frozen=True)
class _PageTelemetry:
    """Page-scoped trace IDs and decoded spans loaded through `SpanReader`."""

    trace_ids_by_session: Mapping[str, tuple[str, ...]]
    spans_by_session: Mapping[str, tuple[SpanRow, ...]]
    decode_error_by_session: Mapping[str, ValueError] = dataclasses.field(
        default_factory=dict
    )


@dataclasses.dataclass(frozen=True)
class _LogWindow:
    """One hourly Cloud Logging fetch window derived from a session's spans."""

    trace_ids: tuple[str, ...]
    start_time: dt.datetime
    end_time: dt.datetime
    spans: tuple[SpanRow, ...]


def _nanos_to_utc(nanos: int, *, round_up: bool = False) -> dt.datetime:
    """Converts Unix nanoseconds into a timezone-aware UTC `datetime`.

    Args:
        nanos: Timestamp in nanoseconds since the Unix epoch.
        round_up: When True, rounds sub-microsecond nanoseconds upward so an
            upper time bound never truncates away a span's final nanosecond.

    Returns:
        UTC `datetime` representing `nanos`.
    """
    seconds, remainder = divmod(nanos, _NANOS_PER_SECOND)
    microseconds, sub_micro = divmod(remainder, _NANOS_PER_MICROSECOND)
    if round_up and sub_micro:
        microseconds += 1
    return dt.datetime.fromtimestamp(seconds, tz=dt.UTC) + dt.timedelta(
        microseconds=microseconds
    )


def _normalize_utc_timestamp(value: Any) -> dt.datetime | None:
    """Normalizes a BigQuery timestamp value into a timezone-aware UTC datetime.

    Args:
        value: `datetime`, ISO-8601 string, or None from a BigQuery row.

    Returns:
        Timezone-aware UTC `datetime`, or None when `value` is None.

    Raises:
        TypeError: `value` is neither `datetime`, `str`, nor None.
    """
    if value is None:
        return None
    if isinstance(value, str):
        parsed = dt.datetime.fromisoformat(value)
    elif isinstance(value, dt.datetime):
        parsed = value
    else:
        raise TypeError(
            f"Expected datetime or ISO string for window bound, got {type(value).__name__}"
        )
    if parsed.tzinfo is None:
        return parsed.replace(tzinfo=dt.UTC)
    return parsed.astimezone(dt.UTC)


def _build_span_query_parameters(
    parameters: Mapping[str, Any],
) -> list[bigquery.ScalarQueryParameter | bigquery.ArrayQueryParameter]:
    """Converts `SpanReader` named parameters into BigQuery query parameters.

    Args:
        parameters: Mapping of BigQuery parameter names to `datetime`, `str`,
            or `list[str]` values supplied by `adk_otel_aqua.SpanReader`.

    Returns:
        Configured BigQuery query parameter objects matching `SpanReader`'s
        `QueryRunner` contract.

    Raises:
        TypeError: A parameter value has an unsupported type.
    """
    bq_params: list[
        bigquery.ScalarQueryParameter | bigquery.ArrayQueryParameter
    ] = []
    for name, value in parameters.items():
        if isinstance(value, dt.datetime):
            bq_params.append(
                bigquery.ScalarQueryParameter(name, "TIMESTAMP", value)
            )
        elif isinstance(value, list):
            bq_params.append(
                bigquery.ArrayQueryParameter(name, "STRING", value)
            )
        elif isinstance(value, str):
            bq_params.append(
                bigquery.ScalarQueryParameter(name, "STRING", value)
            )
        else:
            raise TypeError(
                f"Unsupported SpanReader parameter {name!r}: {type(value).__name__}"
            )
    return bq_params


def _build_log_windows(spans: Sequence[SpanRow]) -> tuple[_LogWindow, ...]:
    """Groups a session's spans into hourly Cloud Logging query windows.

    Mirrors the hourly trace grouping used for multi-day sessions so Cloud
    Logging is queried one active hour at a time rather than across an entire
    multi-day span.

    Args:
        spans: Decoded spans belonging to one session.

    Returns:
        Hourly `_LogWindow` entries sorted by `start_time`, with lowercased
        trace IDs matching `LogReader.fetch_logs`.
    """
    if not spans:
        return ()
    spans_by_trace: dict[str, list[SpanRow]] = {}
    for span in spans:
        spans_by_trace.setdefault(span.trace_id.lower(), []).append(span)

    traces_by_hour: dict[
        dt.datetime, list[tuple[int, str, dt.datetime, dt.datetime]]
    ] = {}
    for trace_id, trace_spans in spans_by_trace.items():
        start_ns = min(span.start_time_unix_nano for span in trace_spans)
        end_ns = max(span.end_time_unix_nano for span in trace_spans)
        trace_start = _nanos_to_utc(start_ns)
        trace_end = (
            _nanos_to_utc(end_ns, round_up=True)
            if end_ns >= start_ns
            else trace_start + _OPEN_LOG_WINDOW_DURATION
        )
        hour_bucket = trace_start.replace(minute=0, second=0, microsecond=0)
        traces_by_hour.setdefault(hour_bucket, []).append(
            (start_ns, trace_id, trace_start, trace_end)
        )

    windows: list[_LogWindow] = []
    for hour_bucket in sorted(traces_by_hour):
        bucket_traces = sorted(
            traces_by_hour[hour_bucket], key=lambda item: (item[0], item[1])
        )
        trace_ids = tuple(item[1] for item in bucket_traces)
        trace_id_set = set(trace_ids)
        start_time = min(item[2] for item in bucket_traces)
        end_time = max(item[3] for item in bucket_traces)
        window_spans = tuple(
            span for span in spans if span.trace_id.lower() in trace_id_set
        )
        windows.append(
            _LogWindow(
                trace_ids=trace_ids,
                start_time=start_time,
                end_time=end_time,
                spans=window_spans,
            )
        )
    return tuple(windows)


class _SettingsLookup(Protocol):
    """Minimal key-lookup protocol satisfied by mappings and ADK `State`."""

    def get(self, key: str, default: Any = None, /) -> Any:
        """Returns the value stored for `key`, or `default` when absent.

        Args:
            key: Setting name.
            default: Value returned when `key` is absent.

        Returns:
            Setting value or `default`.
        """
        ...


def should_ingest_as_atif(settings: _SettingsLookup) -> bool:
    """Determines whether a `cloud_ops` run ingests `_AllSpans` directly as ATIF.

    Returns True only when all conditions hold:
    1. `telemetry_ingestion_source` is ``cloud_ops``.
    2. `telemetry_table` is ``_AllSpans`` (adapter views stay on `CloudOpsFetcher`).
    3. `quality_analysis_mode` is ``session_review``.
    4. `insights_verification_enabled` is not true.
    5. `custom_metrics_published` is not true.

    Absent keys are treated as false or unset. Callers that run against
    BigQuery (`_common.should_use_cloud_ops_atif`) also check that the `_AllSpans`
    table holds the columns in `CloudOpsAtifFetcher.SCHEMA_FILE` so narrower
    tables matching only `all_spans.schema.json` fall back to
    `CloudOpsFetcher`.

    Args:
        settings: Investigation state or configuration mapping.

    Returns:
        True when ingestion should use `CloudOpsAtifFetcher`, else False.
    """
    return (
        settings.get("telemetry_ingestion_source") == selector.CLOUD_OPS_SOURCE
        and settings.get("telemetry_table") == DEFAULT_CLOUD_OPS_TABLE
        and settings.get("quality_analysis_mode") == SESSION_REVIEW_MODE
        and not bool(settings.get("insights_verification_enabled"))
        and not bool(settings.get("custom_metrics_published"))
    )


class CloudOpsAtifFetcher(BigQueryAtifFetcher):
    """Fetches `_AllSpans` sessions via `SpanReader` and converts them to ATIF."""

    TELEMETRY_SOURCE = selector.CLOUD_OPS_SOURCE
    SELECTOR_TIME_COLUMN = "start_time"
    STARTER_SELECTOR = cloud_ops_sql.build_multi_turn_targets(
        selector.TARGET_COLUMN
    )
    SCHEMA_FILE = "all_spans_atif.schema.json"
    FOLLOWS_PAYLOAD_REFS = True
    PAGE_SIZE = atif_fetcher.PAGE_SIZE

    def __init__(
        self,
        *,
        project_id: str,
        dataset: str,
        table: str,
        location: str,
        observed_project_id: str = "",
        gcs_reader: GcsReader | None = None,
        memory_guard: Callable[[], bool] | None = None,
        recorder: TrajectoryRecorder | NullTrajectoryRecorder | None = None,
        trajectory_file_store: TrajectoryFileStore | None = None,
        selector_sql: str = "",
        selector_ai_model: str = "",
        job_timeout_ms: int = DEFAULT_JOB_TIMEOUT_MS,
        sampling_method: sampling.SamplingMethod = sampling.SamplingMethod.UNIFORM,
        copy_attachments: bool = True,
    ) -> None:
        """Initializes the `_AllSpans` ATIF fetcher.

        Args:
            project_id: Google Cloud project the query jobs run in.
            dataset: BigQuery linked dataset holding `_AllSpans`.
            table: BigQuery table or view holding the OTLP spans.
            location: BigQuery location of the job and dataset.
            observed_project_id: Observed agent's project owning the linked
                dataset and Cloud Logging entries when it differs from
                `project_id`.
            gcs_reader: Resolves offloaded ``gs://`` span payload refs.
            memory_guard: Run-shared memory guard.
            recorder: Recorder receiving each attempted trajectory.
            trajectory_file_store: Store for inline attachments, or None.
            selector_sql: Optional agent-authored SQL selector.
            selector_ai_model: Model endpoint for selector `AI.IF` calls.
            job_timeout_ms: Server-side timeout for BigQuery query jobs.
            sampling_method: Weighted or uniform candidate sampling method.
            copy_attachments: Whether inline attachment copying is enabled.
        """
        super().__init__(
            project_id=project_id,
            dataset=dataset,
            table=table,
            location=location,
            observed_project_id=observed_project_id,
            memory_guard=memory_guard,
            recorder=recorder,
            trajectory_file_store=trajectory_file_store,
            selector_sql=selector_sql,
            selector_ai_model=selector_ai_model,
            job_timeout_ms=job_timeout_ms,
            sampling_method=sampling_method,
            copy_attachments=copy_attachments,
        )
        self._gcs_reader: GcsReader = gcs_reader or CachingGcsReader()
        log_project = observed_project_id or project_id
        self._log_fetcher = LogFetcher(log_project)
        self._log_reader = LogReader(
            self._log_fetcher.list_json_entries, log_project
        )
        self._span_reader = SpanReader(self._run_span_query, self.table_ref)
        self._window_start: dt.datetime | None = None
        self._window_end: dt.datetime | None = None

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
        """Submits the session-sampling BigQuery job and remembers its window.

        Args:
            agent_name: Name of the observed agent.
            metric_type: Evaluation scope; only `MetricType.MULTI_TURN` is
                supported.
            start: Inclusive start of the investigation window.
            end: Inclusive end of the investigation window.
            limit: Maximum number of sessions to sample.
            sampling_seed: Optional weighted-sampling seed.

        Returns:
            Completed BigQuery job ID usable with `fetch_page`.
        """
        self._window_start = _normalize_utc_timestamp(start)
        self._window_end = _normalize_utc_timestamp(end)
        return super().submit_query(
            agent_name,
            metric_type,
            start,
            end,
            limit,
            sampling_seed=sampling_seed,
        )

    def _run_span_query(
        self, sql: str, parameters: Mapping[str, Any]
    ) -> list[dict[str, Any]]:
        """Runs a `SpanReader` SQL query with AQuA's BigQuery job config.

        Args:
            sql: GoogleSQL query built by `adk_otel_aqua.SpanReader`.
            parameters: Named parameter mapping supplied by `SpanReader`.

        Returns:
            Decoded BigQuery result rows as dictionaries.
        """
        job_config = self._build_job_config(
            _build_span_query_parameters(parameters)
        )
        rows = _wait_for_job(self._client.query(sql, job_config=job_config))
        return [dict(row.items()) for row in rows]

    def _resolve_candidates(self, metric_type: MetricType) -> tuple[str, str]:
        if metric_type is not MetricType.MULTI_TURN:
            raise ValueError(
                f"{self.TELEMETRY_SOURCE} ATIF ingestion serves whole sessions "
                "only."
            )
        return (
            self._resolve_targets(
                cloud_ops_sql.MULTI_TURN_TARGETS, "session_id"
            ),
            "session_id",
        )

    def _build_ingestion_sql(self, metric_type: MetricType) -> str:
        if metric_type is not MetricType.MULTI_TURN:
            raise ValueError(
                f"{self.TELEMETRY_SOURCE} ATIF ingestion serves whole sessions "
                "only."
            )
        target_ctes = self._build_target_ctes(metric_type, "TargetSessions")
        return f"""
WITH {target_ctes}
SELECT
  session_id,
  {sampling.SAMPLING_COLUMN},
  @window_start AS window_start,
  @window_end AS window_end
FROM TargetSessions
"""  # noqa: S608 - may embed agent selector SQL, gated by precheck_selector's table guard and dry-run allowlist

    def _build_measures_sql(self, metric_type: MetricType) -> str:
        return cloud_ops_sql.build_measures_sql(metric_type, self.table_ref)

    def _build_count_by_agent_sql(self, metric_type: MetricType) -> str:
        if metric_type is not MetricType.MULTI_TURN:
            raise ValueError(
                f"{self.TELEMETRY_SOURCE} ATIF ingestion serves whole sessions "
                "only."
            )
        return self._substitute_table_ref(
            cloud_ops_sql.MULTI_TURN_COUNT_BY_AGENT_SQL
        )

    def get_payload_ref(
        self, agent_name: str, start: dt.datetime, end: dt.datetime
    ) -> str | None:
        """Returns one payload reference from a span or a correlated log entry.

        Args:
            agent_name: Watched agent name.
            start: Window start timestamp.
            end: Window end timestamp.

        Returns:
            A ``gs://`` URI, or None when the window holds no reference.
        """
        ref = self._select_payload_ref(
            cloud_ops_sql.PAYLOAD_REF_SQL, agent_name, start, end
        )
        if ref is not None:
            return ref
        return self._log_fetcher.get_payload_ref(
            agent_name, cloud_ops_sql.PAYLOAD_REF_KEYS, start=start, end=end
        )

    def _resolve_read_window(
        self, rows: Sequence[Mapping[str, Any]]
    ) -> tuple[dt.datetime, dt.datetime]:
        """Resolves the widened `[read_start, read_end]` bounds for a page.

        Reads `window_start` / `window_end` projected by the sampling query so
        `fetch_page` stays stateless across calls, falling back to the bounds
        passed to `submit_query`.

        Args:
            rows: Sampled session rows returned for one page.

        Returns:
            `(read_start, read_end)` widened by `JOIN_BACK_MARGIN_DAYS`.

        Raises:
            ValueError: Neither the rows nor `submit_query` supplied window
                bounds.
        """
        window_start: dt.datetime | None = None
        window_end: dt.datetime | None = None
        for row in rows:
            if window_start is None:
                window_start = _normalize_utc_timestamp(row.get("window_start"))
            if window_end is None:
                window_end = _normalize_utc_timestamp(row.get("window_end"))
            if window_start is not None and window_end is not None:
                break
        if window_start is None:
            window_start = self._window_start
        if window_end is None:
            window_end = self._window_end
        if window_start is None or window_end is None:
            raise ValueError(
                "Sampled session page is missing window_start or window_end."
            )
        margin = dt.timedelta(days=JOIN_BACK_MARGIN_DAYS)
        return window_start - margin, window_end + margin

    @staticmethod
    def _order_session_telemetry(
        session_traces: Sequence[str],
        spans_by_trace: Mapping[str, Sequence[SpanRow]],
    ) -> tuple[tuple[str, ...], tuple[SpanRow, ...]]:
        """Orders one session's trace IDs and spans chronologically.

        Args:
            session_traces: Trace IDs returned for the session.
            spans_by_trace: Decoded spans grouped by lowercased trace ID.

        Returns:
            Tuple of `(ordered_trace_ids, ordered_spans)`.
        """
        if not session_traces:
            return (), ()
        session_spans: list[SpanRow] = []
        trace_start_by_id: dict[str, int] = {}
        for trace_id in session_traces:
            matched_spans = spans_by_trace.get(trace_id.lower(), ())
            if matched_spans:
                session_spans.extend(matched_spans)
                trace_start_by_id[trace_id] = min(
                    span.start_time_unix_nano for span in matched_spans
                )
        session_spans.sort(
            key=lambda span: (span.start_time_unix_nano, span.span_id)
        )
        ordered_traces = tuple(
            sorted(
                session_traces,
                key=lambda tid: (
                    tid not in trace_start_by_id,
                    trace_start_by_id.get(tid, 0),
                ),
            )
        )
        return ordered_traces, tuple(session_spans)

    def _load_page_per_session(
        self,
        session_ids: Sequence[str],
        raw_trace_ids: Mapping[str, Sequence[str]],
        read_start: dt.datetime,
        read_end: dt.datetime,
    ) -> _PageTelemetry:
        """Falls back to per-session `fetch_spans` to isolate malformed spans.

        Called only when the batched page `fetch_spans` fails with `ValueError`
        (for example a nullable `_AllSpans` column rejected by
        `SpanRow.from_dict`). `GoogleAPIError` and `QueryTooLargeError` still
        propagate so infrastructure outages abort the sweep.

        Args:
            session_ids: Distinct session IDs on the current page.
            raw_trace_ids: Trace IDs keyed by session ID from
                `fetch_session_trace_ids`.
            read_start: Widened UTC lower bound for `SpanReader`.
            read_end: Widened UTC upper bound for `SpanReader`.

        Returns:
            `_PageTelemetry` with per-session spans and any isolated
            `ValueError` decode failures deferred to `_convert_row`.
        """
        trace_ids_by_session: dict[str, tuple[str, ...]] = {}
        spans_by_session: dict[str, tuple[SpanRow, ...]] = {}
        decode_error_by_session: dict[str, ValueError] = {}
        for session_id in session_ids:
            session_traces = raw_trace_ids.get(session_id, ())
            if not session_traces:
                trace_ids_by_session[session_id] = ()
                spans_by_session[session_id] = ()
                continue
            try:
                session_rows = self._span_reader.fetch_spans(
                    session_traces, read_start, read_end
                )
            except ValueError as exc:
                decode_error_by_session[session_id] = exc
                trace_ids_by_session[session_id] = tuple(session_traces)
                spans_by_session[session_id] = ()
                continue
            spans_by_trace: dict[str, list[SpanRow]] = {}
            for span in session_rows:
                spans_by_trace.setdefault(span.trace_id.lower(), []).append(
                    span
                )
            ordered_traces, ordered_spans = self._order_session_telemetry(
                session_traces, spans_by_trace
            )
            trace_ids_by_session[session_id] = ordered_traces
            spans_by_session[session_id] = ordered_spans
        return _PageTelemetry(
            trace_ids_by_session=trace_ids_by_session,
            spans_by_session=spans_by_session,
            decode_error_by_session=decode_error_by_session,
        )

    def _prepare_page(
        self, rows: Sequence[Mapping[str, Any]]
    ) -> _PageTelemetry:
        """Batch-loads trace IDs and spans for one page via `SpanReader`.

        Falls back to per-session `fetch_spans` on `ValueError` so one
        malformed span isolates only its session instead of aborting the sweep.

        Args:
            rows: Sampled session rows for the current page.

        Returns:
            `_PageTelemetry` grouping trace IDs, ordered `SpanRow` records,
            and any isolated decode errors by session ID.
        """
        session_ids = list(
            dict.fromkeys(
                str(row["session_id"]) for row in rows if row.get("session_id")
            )
        )
        if not session_ids:
            return _PageTelemetry(trace_ids_by_session={}, spans_by_session={})
        read_start, read_end = self._resolve_read_window(rows)
        raw_trace_ids = self._span_reader.fetch_session_trace_ids(
            session_ids, read_start, read_end
        )
        all_trace_ids = list(
            dict.fromkeys(
                trace_id
                for trace_ids in raw_trace_ids.values()
                for trace_id in trace_ids
            )
        )
        try:
            page_spans = self._span_reader.fetch_spans(
                all_trace_ids, read_start, read_end
            )
        except ValueError:
            logger.warning(
                "Malformed span in page batch of %d session(s); retrying per "
                "session to isolate the failing trajectory.",
                len(session_ids),
            )
            return self._load_page_per_session(
                session_ids, raw_trace_ids, read_start, read_end
            )
        spans_by_trace: dict[str, list[SpanRow]] = {}
        for span in page_spans:
            spans_by_trace.setdefault(span.trace_id.lower(), []).append(span)

        trace_ids_by_session: dict[str, tuple[str, ...]] = {}
        spans_by_session: dict[str, tuple[SpanRow, ...]] = {}
        for session_id in session_ids:
            ordered_traces, ordered_spans = self._order_session_telemetry(
                raw_trace_ids.get(session_id, ()), spans_by_trace
            )
            trace_ids_by_session[session_id] = ordered_traces
            spans_by_session[session_id] = ordered_spans
        return _PageTelemetry(
            trace_ids_by_session=trace_ids_by_session,
            spans_by_session=spans_by_session,
        )

    def _extract_row_ids(
        self, row: Mapping[str, Any], page_context: Any = None
    ) -> RowIds:
        """Extracts session and trace identifiers for one sampled session row.

        Args:
            row: Sampled session row from `TargetSessions`.
            page_context: `_PageTelemetry` returned by `_prepare_page`.

        Returns:
            `RowIds` carrying session ID and trace IDs in chronological order.
        """
        raw_session_id = row.get("session_id")
        session_id = str(raw_session_id) if raw_session_id is not None else ""
        trace_ids: tuple[str, ...] = ()
        if isinstance(page_context, _PageTelemetry) and session_id:
            trace_ids = page_context.trace_ids_by_session.get(session_id, ())
        return RowIds(
            key=session_id,
            session_id=session_id or None,
            trace_ids=trace_ids,
        )

    def _convert_row(
        self, row: Mapping[str, Any], page_context: Any = None
    ) -> dict[str, Any] | FailedDocument:
        """Reads optional logs and converts one session's spans to ATIF.

        Args:
            row: Sampled session row from `TargetSessions`.
            page_context: `_PageTelemetry` returned by `_prepare_page`.

        Returns:
            An ATIF document dict, or a `FailedDocument` when `adk_otel_aqua`
            raises `TrajectoryNotConvertible`.
        """
        session_id = str(row.get("session_id") or "")
        if isinstance(page_context, _PageTelemetry):
            decode_error = page_context.decode_error_by_session.get(session_id)
            if decode_error is not None:
                raise decode_error
        spans: tuple[SpanRow, ...] = (
            page_context.spans_by_session.get(session_id, ())
            if isinstance(page_context, _PageTelemetry)
            else ()
        )
        logs: list[LogRow] = []
        if needs_log_rows(spans):
            for window in _build_log_windows(spans):
                if not needs_log_rows(window.spans):
                    continue
                logs.extend(
                    self._log_reader.fetch_logs(
                        window.trace_ids,
                        window.start_time - LOG_TIME_BUFFER,
                        window.end_time + LOG_TIME_BUFFER,
                    )
                )
        try:
            return telemetry_to_atif(
                TrajectoryTelemetry(
                    spans=spans,
                    read_payload=self._read_payload_bytes,
                    logs=logs,
                )
            )
        except TrajectoryNotConvertible as exc:
            return FailedDocument(key=session_id, reason=bound_text(str(exc)))

    def _read_payload_bytes(self, uri: str) -> bytes | None:
        """Reads an offloaded GCS span payload as raw bytes, or None if absent.

        Uses `GcsBytesReader.read_bytes` when available to avoid UTF-8
        decode/re-encode round-trips and preserve invalid-UTF-8 diagnostics
        downstream. Returns None for missing (`NotFound`) or inaccessible
        (`Forbidden`) objects and malformed URIs or other non-API errors so
        `adk_otel_aqua` treats only that session as unconvertible (matching
        `trace_converter._read_ref` when a shared `_AllSpans` table contains
        refs to deleted or rotated buckets, for which GCS returns 403). Other
        `GoogleAPIError` exceptions (such as transient GCS outages) propagate
        to abort the sweep.

        Args:
            uri: ``gs://`` URI referenced by a span attribute.

        Returns:
            Raw payload bytes, or None when the object is missing, forbidden,
            or the URI cannot be read locally.

        Raises:
            google.api_core.exceptions.GoogleAPIError: Re-raised for storage
                errors other than `NotFound` and `Forbidden` so outages abort
                the sweep.
        """
        try:
            if isinstance(self._gcs_reader, GcsBytesReader):
                return self._gcs_reader.read_bytes(uri)
            return self._gcs_reader(uri).encode("utf-8")
        except (api_exceptions.NotFound, api_exceptions.Forbidden) as exc:
            logger.warning(
                "Offloaded span payload unavailable (%s): %s",
                type(exc).__name__,
                getattr(exc, "message", "") or exc,
            )
            return None
        except api_exceptions.GoogleAPIError:
            raise
        except Exception as exc:
            logger.warning(
                "Could not read offloaded span payload: %s",
                type(exc).__name__,
            )
            return None
