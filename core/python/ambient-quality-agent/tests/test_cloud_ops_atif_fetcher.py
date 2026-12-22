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

"""Tests for `BigQueryAtifFetcher`, `CloudOpsAtifFetcher`, and ATIF helpers."""

from __future__ import annotations

import base64
import dataclasses
import datetime as dt
import json
import logging
import re
from collections.abc import Sequence
from pathlib import Path
from typing import Any
from unittest import mock

import pytest
from adk_otel_aqua import SPAN_COLUMNS, telemetry_to_atif
from adk_otel_aqua.rows import LogRow
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import atif_fetcher, sampling
from ambient_quality_agent.tools.ingestion.atif_fetcher import INGEST_ERROR
from ambient_quality_agent.tools.ingestion.atif_ingest import (
    MAX_SESSION_ID_CHARS,
    AtifDocumentIngestor,
    ingest_atif_document,
    resolve_inline_attachments,
)
from ambient_quality_agent.tools.ingestion.atif_source import AtifFileSource
from ambient_quality_agent.tools.ingestion.base import (
    JOIN_BACK_MARGIN_DAYS,
    BigQueryJobFetcher,
    CachingGcsReader,
    GcsClientReader,
    QueryTooLargeError,
)
from ambient_quality_agent.tools.ingestion.bigquery_atif_fetcher import (
    BigQueryAtifFetcher,
)
from ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher import (
    CloudOpsAtifFetcher,
)
from ambient_quality_agent.tools.ingestion.cloud_ops_fetcher import (
    CloudOpsFetcher,
)
from ambient_quality_agent.tools.ingestion.log_fetcher import (
    LOG_TIME_BUFFER,
    LogFetcher,
)
from ambient_quality_agent.tools.ingestion.models import IngestionCounts
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    ExternalAttachment,
    LoadedDocument,
)
from ambient_quality_agent.tools.telemetry import schema as telemetry_schema
from ambient_quality_agent.tools.trajectories.models import IngestStatus
from aqua_atif import Reason, list_placed_markers
from google.api_core import exceptions as api_exceptions
from google.cloud import bigquery, logging_v2
from google.protobuf import struct_pb2, timestamp_pb2

from .conftest import (
    FakeTrajectoryRecorder,
    build_trajectory_file_store,
    load_schema_fixture,
)

_PROJECT = "test-project"
_DATASET = "trace_spans_linked"
_TABLE = "_AllSpans"
_LOCATION = "us-central1"
_START = dt.datetime(2026, 1, 1, tzinfo=dt.UTC)
_END = dt.datetime(2026, 1, 8, tzinfo=dt.UTC)
_TRACE_1 = "00000000000000000000000000000001"
_TRACE_2 = "00000000000000000000000000000002"
_TRACE_3 = "00000000000000000000000000000003"
_PNG_BYTES = b"\x89PNG\r\n\x1a\n" + b"\x00" * 16
_PNG_B64 = base64.b64encode(_PNG_BYTES).decode("ascii")
_PNG_DATA_URL = f"data:image/png;base64,{_PNG_B64}"


def _dt_to_nanos(value: dt.datetime) -> int:
    return int(value.timestamp()) * 1_000_000_000 + value.microsecond * 1_000


@dataclasses.dataclass(frozen=True)
class _SessionFixture:
    row: dict[str, Any]
    trace_ids: tuple[str, ...]
    spans: tuple[dict[str, Any], ...]


def _build_span_dict(
    span_id: str,
    parent_span_id: str | None,
    start_ns: int,
    attributes: dict[str, Any],
    *,
    end_ns: int | None = None,
    trace_id: str = _TRACE_1,
    name: str | None = None,
    resource_attributes: dict[str, Any] | None = None,
    scope: str = "gcp.vertex.agent",
) -> dict[str, Any]:
    return {
        "trace_id": trace_id,
        "span_id": span_id,
        "parent_span_id": parent_span_id,
        "name": name or attributes.get("gen_ai.operation.name", "span"),
        "kind": 1,
        "start_time_unix_nano": start_ns,
        "end_time_unix_nano": (
            end_ns if end_ns is not None else start_ns + 1_000_000
        ),
        "attributes": attributes,
        "dropped_attributes_count": 0,
        "events": [],
        "dropped_events_count": 0,
        "status": {"code": None, "message": None},
        "resource": {"attributes": resource_attributes or {}},
        "instrumentation_scope": {"name": scope, "version": "2.13.0"},
    }


def _build_session_fixture(
    session_id: str = "session-1",
    *,
    trace_id: str = _TRACE_1,
    extra_trace_ids: Sequence[str] = (),
    user_parts: list[dict[str, Any]] | None = None,
    answer_text: str = "Sunny.",
    service_version: str = "7",
    extra_spans: list[dict[str, Any]] | None = None,
    sampling_record: dict[str, Any] | None = None,
    include_model_messages: bool = True,
    window_start: dt.datetime | None = _START,
    window_end: dt.datetime | None = _END,
    span_start_ns: int = 1_767_225_600_000_000_000,
    span_end_ns: int | None = None,
) -> _SessionFixture:
    input_messages = [
        {
            "role": "user",
            "parts": user_parts or [{"type": "text", "content": "Weather?"}],
        }
    ]
    output_messages = [
        {
            "role": "assistant",
            "parts": [{"type": "text", "content": answer_text}],
        }
    ]
    model_attrs: dict[str, Any] = {"gen_ai.operation.name": "generate_content"}
    if include_model_messages:
        model_attrs["gen_ai.input.messages"] = json.dumps(input_messages)
        model_attrs["gen_ai.output.messages"] = json.dumps(output_messages)
    model_start_ns = (
        span_start_ns
        if span_end_ns is not None and span_end_ns < span_start_ns
        else span_start_ns + 1_000_000_000
    )
    spans = [
        _build_span_dict(
            "0000000000000001",
            None,
            span_start_ns,
            {
                "gen_ai.operation.name": "invoke_agent",
                "gen_ai.agent.name": "weather_agent",
                "gen_ai.conversation.id": session_id,
            },
            end_ns=span_end_ns,
            trace_id=trace_id,
            resource_attributes={"service.version": service_version}
            if service_version
            else {},
        ),
        _build_span_dict(
            "0000000000000002",
            "0000000000000001",
            model_start_ns,
            model_attrs,
            end_ns=span_end_ns,
            trace_id=trace_id,
            resource_attributes={"service.version": service_version}
            if service_version
            else {},
        ),
        *(extra_spans or []),
    ]
    row: dict[str, Any] = {"session_id": session_id}
    if window_start is not None:
        row["window_start"] = window_start
    if window_end is not None:
        row["window_end"] = window_end
    if sampling_record is not None:
        row[sampling.SAMPLING_COLUMN] = sampling_record
    return _SessionFixture(
        row=row,
        trace_ids=(trace_id, *extra_trace_ids),
        spans=tuple(spans),
    )


class _FakeLogPage:
    def __init__(self, entries: list[Any]) -> None:
        self.entries = entries


class _FakeLogResponse:
    def __init__(self, pages: list[list[Any]]) -> None:
        self.pages = [_FakeLogPage(entries) for entries in pages]


class _FakeLoggingClient:
    def __init__(
        self,
        entries: list[Any] | None = None,
        *,
        error: Exception | None = None,
    ) -> None:
        self._entries = entries or []
        self._error = error
        self.requests: list[Any] = []

    def list_log_entries(
        self, request: Any, retry: Any = None
    ) -> _FakeLogResponse:
        del retry
        self.requests.append(request)
        if self._error is not None:
            raise self._error
        return _FakeLogResponse([self._entries])


def _extract_query_params(
    job_config: bigquery.QueryJobConfig | None,
) -> dict[str, Any]:
    if job_config is None:
        return {}
    params: dict[str, Any] = {}
    for param in job_config.query_parameters or ():
        if isinstance(param, bigquery.ArrayQueryParameter):
            params[param.name] = list(param.values)
        else:
            params[param.name] = param.value
    return params


def _build_bq_client(
    sessions: Sequence[_SessionFixture],
    *,
    next_page_token: str | None = None,
    total_rows: int | None = None,
    span_query_error: Exception | None = None,
    span_result_error: Exception | None = None,
) -> mock.MagicMock:
    client = mock.MagicMock()
    main_job = mock.MagicMock(spec=bigquery.QueryJob)
    main_job.job_id = "job-1"
    main_job.destination = mock.MagicMock()
    main_job.result.return_value = []
    client.get_job.return_value = main_job

    session_traces_by_id: dict[str, list[str]] = {}
    all_spans: list[dict[str, Any]] = []
    for session in sessions:
        sid = str(session.row.get("session_id") or "")
        if sid:
            session_traces_by_id.setdefault(sid, []).extend(session.trace_ids)
        all_spans.extend(session.spans)

    def _run_query(
        sql: str, *, job_config: bigquery.QueryJobConfig | None = None
    ) -> mock.MagicMock:
        del sql
        params = _extract_query_params(job_config)
        if "session_ids" in params:
            if span_query_error is not None:
                raise span_query_error
            requested = set(params["session_ids"])
            result_rows = [
                {"session_id": sid, "trace_id": tid}
                for sid in sorted(requested)
                for tid in sorted(set(session_traces_by_id.get(sid, ())))
            ]
            job = mock.MagicMock(spec=bigquery.QueryJob)
            if span_result_error is not None:
                job.result.side_effect = span_result_error
            else:
                job.result.return_value = result_rows
            return job
        if "trace_ids" in params:
            if span_query_error is not None:
                raise span_query_error
            requested_traces = set(params["trace_ids"])
            result_rows = [
                span
                for span in all_spans
                if span.get("trace_id") in requested_traces
            ]
            job = mock.MagicMock(spec=bigquery.QueryJob)
            if span_result_error is not None:
                job.result.side_effect = span_result_error
            else:
                job.result.return_value = result_rows
            return job
        return main_job

    client.query.side_effect = _run_query

    rows = [session.row for session in sessions]
    row_iterator = mock.MagicMock()
    row_iterator.pages = iter([rows])
    row_iterator.next_page_token = next_page_token
    row_iterator.total_rows = (
        total_rows if total_rows is not None else len(rows)
    )
    client.list_rows.return_value = row_iterator
    return client


def _build_fetcher(
    client: mock.MagicMock,
    *,
    logging_client: _FakeLoggingClient | None = None,
    gcs_reader: Any | None = None,
    recorder: Any | None = None,
    trajectory_file_store: Any | None = None,
    memory_guard: Any | None = None,
    copy_attachments: bool = True,
) -> CloudOpsAtifFetcher:
    fake_log_fetcher = LogFetcher(
        _PROJECT, client=logging_client or _FakeLoggingClient()
    )
    with (
        mock.patch(
            "ambient_quality_agent.tools.ingestion.base.bigquery.Client",
            return_value=client,
        ),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher",
            return_value=fake_log_fetcher,
        ),
    ):
        return CloudOpsAtifFetcher(
            project_id=_PROJECT,
            dataset=_DATASET,
            table=_TABLE,
            location=_LOCATION,
            gcs_reader=gcs_reader or (lambda uri: ""),
            recorder=recorder,
            trajectory_file_store=trajectory_file_store,
            memory_guard=memory_guard,
            copy_attachments=copy_attachments,
        )


def test_class_hierarchy_keeps_legacy_and_atif_fetchers_siblings() -> None:
    fetcher = _build_fetcher(_build_bq_client([]))

    assert isinstance(fetcher, BigQueryJobFetcher)
    assert isinstance(fetcher, BigQueryAtifFetcher)
    assert not isinstance(fetcher, CloudOpsFetcher)


def test_single_turn_is_rejected() -> None:
    fetcher = _build_fetcher(_build_bq_client([]))

    with pytest.raises(ValueError, match="whole sessions only"):
        fetcher.submit_query(
            "weather_agent", MetricType.SINGLE_TURN, _START, _END
        )
    with pytest.raises(ValueError, match="whole sessions only"):
        fetcher._build_ingestion_sql(MetricType.SINGLE_TURN)
    with pytest.raises(ValueError, match="whole sessions only"):
        fetcher._build_count_by_agent_sql(MetricType.SINGLE_TURN)


def test_ingestion_sql_returns_sampled_target_sessions_with_window_bounds() -> (
    None
):
    fetcher = _build_fetcher(_build_bq_client([]))

    sql = fetcher._build_ingestion_sql(MetricType.MULTI_TURN)

    assert "FROM TargetSessions" in sql
    assert "@window_start AS window_start" in sql
    assert "@window_end AS window_end" in sql
    assert "ARRAY_AGG" not in sql
    assert "log_windows" not in sql
    assert "agent_revision" not in sql
    for column in SPAN_COLUMNS:
        assert column in fetcher._span_reader._query
    assert "ORDER BY start_time_unix_nano, span_id" in (
        fetcher._span_reader._query
    )


def test_fetch_page_converts_session_to_atif_and_deduplicates_spans() -> None:
    duplicate_span = _build_span_dict(
        "0000000000000002",
        "0000000000000001",
        1_767_225_601_000_000_000,
        {"gen_ai.operation.name": "generate_content"},
        trace_id=_TRACE_1,
        resource_attributes={"service.version": "7"},
    )
    session = _build_session_fixture(
        "session-1",
        extra_spans=[duplicate_span],
        sampling_record={"inclusion_probability": 0.5},
    )
    recorder = FakeTrajectoryRecorder()
    client = _build_bq_client([session])
    fetcher = _build_fetcher(client, recorder=recorder)

    job_id = fetcher.submit_query(
        "weather_agent", MetricType.MULTI_TURN, _START, _END
    )
    page = fetcher.fetch_page(job_id, MetricType.MULTI_TURN)

    assert page.dataset.eval_cases == []
    assert len(page.trajectories) == 1
    trajectory = page.trajectories[0]
    assert trajectory.trajectory_id == "session-1"
    assert trajectory.partial is False
    assert page.revisions == {"session-1": "7"}
    assert page.sampling["session-1"].inclusion_probability == 0.5
    assert fetcher.counts.ingested == 1
    assert fetcher.counts.failed == 0
    assert len(recorder.records) == 1
    assert recorder.records[0].session_id == "session-1"
    assert recorder.records[0].trace_ids == (_TRACE_1,)
    assert recorder.records[0].ingest_status is IngestStatus.INGESTED
    assert recorder.records[0].trajectory is trajectory.document
    _, list_kwargs = client.list_rows.call_args
    assert list_kwargs["page_size"] == atif_fetcher.PAGE_SIZE


def test_google_api_error_aborts_sweep_without_recording_failure() -> None:
    session = _build_session_fixture("session-1", include_model_messages=False)
    recorder = FakeTrajectoryRecorder()
    logging_client = _FakeLoggingClient(
        error=api_exceptions.ServiceUnavailable("logging down")
    )
    fetcher = _build_fetcher(
        _build_bq_client([session]),
        logging_client=logging_client,
        recorder=recorder,
    )

    with pytest.raises(api_exceptions.ServiceUnavailable):
        fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert recorder.records == []
    assert fetcher.counts.failed == 0


def test_non_convertible_and_unexpected_errors_isolate_per_session(
    caplog: pytest.LogCaptureFixture,
) -> None:
    empty_content = _build_session_fixture(
        "session-empty", trace_id=_TRACE_1, include_model_messages=False
    )
    bad_session = _build_session_fixture("session-bad", trace_id=_TRACE_2)
    good_session = _build_session_fixture("session-good", trace_id=_TRACE_3)
    recorder = FakeTrajectoryRecorder()
    fetcher = _build_fetcher(
        _build_bq_client([empty_content, bad_session, good_session]),
        recorder=recorder,
    )

    def _fail_bad_session(telemetry: Any) -> dict[str, Any]:
        if any(span.trace_id == _TRACE_2 for span in telemetry.spans):
            raise RuntimeError("SECRET-CONVERSATION-TEXT")
        return telemetry_to_atif(telemetry)

    with (
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.telemetry_to_atif",
            side_effect=_fail_bad_session,
        ),
        caplog.at_level(logging.WARNING),
    ):
        page = fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["session-good"]
    assert fetcher.counts.ingested == 1
    assert fetcher.counts.failed == 2
    assert [r.session_id for r in recorder.records] == [
        "session-empty",
        "session-bad",
        "session-good",
    ]
    assert recorder.records[0].ingest_status is IngestStatus.NOT_INGESTED
    assert recorder.records[0].trace_ids == (_TRACE_1,)
    assert "no content" in (recorder.records[0].reason or "")
    assert recorder.records[1].ingest_status is IngestStatus.NOT_INGESTED
    assert recorder.records[1].trace_ids == (_TRACE_2,)
    assert recorder.records[1].reason == INGEST_ERROR
    assert "SECRET-CONVERSATION-TEXT" not in caplog.text


def test_memory_guard_stops_paging_and_counts_unread() -> None:
    sessions = [
        _build_session_fixture("session-1", trace_id=_TRACE_1),
        _build_session_fixture("session-2", trace_id=_TRACE_2),
    ]
    # Checked once before `_prepare_page`, then before each row on the page.
    checks = iter([False, False, True])
    fetcher = _build_fetcher(
        _build_bq_client(sessions, next_page_token="tok-2", total_rows=5),
        memory_guard=lambda: next(checks),
    )

    page = fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["session-1"]
    assert page.memory_truncated is True
    assert page.next_page_token is None
    assert fetcher.counts.ingested == 1
    assert fetcher.counts.unread == 4


def test_log_fetcher_list_json_entries_normalizes_grpc_struct_floats() -> None:
    ts = timestamp_pb2.Timestamp(seconds=1767225601, nanos=123456789)
    payload = struct_pb2.Struct()
    payload.update(
        {
            "index": 0,
            "score": 1.5,
            "nested": [{"count": 2, "ratio": 0.25, "ok": True}],
        }
    )
    json_entry = logging_v2.types.LogEntry(
        log_name=f"projects/{_PROJECT}/logs/gen_ai.choice",
        trace=f"projects/{_PROJECT}/traces/{_TRACE_1}",
        span_id="0000000000000002",
        timestamp=ts,
        labels={"event.name": "gen_ai.choice"},
        json_payload=payload,
    )
    text_entry = logging_v2.types.LogEntry(
        log_name=f"projects/{_PROJECT}/logs/gen_ai.system.message",
        trace=_TRACE_1,
        span_id="0000000000000002",
        timestamp=ts,
        labels={"event.name": "gen_ai.system.message"},
        text_payload="plain text",
    )
    # ListLogEntries requests newest-first and reverses to chronological order.
    client = _FakeLoggingClient([text_entry, json_entry])
    fetcher = LogFetcher(_PROJECT, client=client)

    entries = fetcher.list_json_entries('spanId!=""')

    assert len(entries) == 2
    first, second = entries
    assert first["timestamp"] == "2026-01-01T00:00:01.123456789Z"
    assert first["jsonPayload"]["index"] == 0
    assert type(first["jsonPayload"]["index"]) is int
    assert first["jsonPayload"]["score"] == 1.5
    assert type(first["jsonPayload"]["score"]) is float
    assert first["jsonPayload"]["nested"][0]["count"] == 2
    assert type(first["jsonPayload"]["nested"][0]["count"]) is int
    assert first["jsonPayload"]["nested"][0]["ratio"] == 0.25
    assert first["jsonPayload"]["nested"][0]["ok"] is True
    assert second["textPayload"] == "plain text"


def test_log_fetcher_list_json_entries_omits_payload_for_payloadless_grpc_entry() -> (
    None
):
    ts = timestamp_pb2.Timestamp(seconds=1767225601, nanos=0)
    empty_entry = logging_v2.types.LogEntry(
        log_name=f"projects/{_PROJECT}/logs/gen_ai.system.message",
        trace=_TRACE_1,
        span_id="0000000000000002",
        timestamp=ts,
        labels={"event.name": "gen_ai.system.message"},
    )
    fetcher = LogFetcher(_PROJECT, client=_FakeLoggingClient([empty_entry]))

    entries = fetcher.list_json_entries('spanId!=""')

    assert len(entries) == 1
    assert "jsonPayload" not in entries[0]
    assert "textPayload" not in entries[0]
    assert LogRow.from_log_entry(entries[0]).body is None


def test_log_windows_skip_when_spans_have_messages_and_query_when_missing() -> (
    None
):
    window_start = dt.datetime(2026, 1, 1, 12, 0, tzinfo=dt.UTC)
    window_end = dt.datetime(2026, 1, 1, 12, 5, tzinfo=dt.UTC)
    inline_session = _build_session_fixture(
        "session-inline",
        span_start_ns=_dt_to_nanos(window_start),
        span_end_ns=_dt_to_nanos(window_end),
    )
    inline_logging = _FakeLoggingClient([])
    inline_fetcher = _build_fetcher(
        _build_bq_client([inline_session]), logging_client=inline_logging
    )

    inline_page = inline_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert len(inline_page.trajectories) == 1
    assert inline_logging.requests == []

    log_only_session = _build_session_fixture(
        "session-logs",
        include_model_messages=False,
        span_start_ns=_dt_to_nanos(window_start),
        span_end_ns=_dt_to_nanos(window_end),
    )
    log_only_client = _FakeLoggingClient([])
    log_only_fetcher = _build_fetcher(
        _build_bq_client([log_only_session]), logging_client=log_only_client
    )

    log_only_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert len(log_only_client.requests) == 1
    log_filter = log_only_client.requests[0].filter
    assert (window_start - LOG_TIME_BUFFER).isoformat() in log_filter
    assert (window_end + LOG_TIME_BUFFER).isoformat() in log_filter
    assert _TRACE_1 in log_filter


def test_resolve_inline_attachments_matches_file_source_and_marks_unreadable_uris(
    tmp_path: Path,
) -> None:
    document: dict[str, Any] = {
        "schema_version": "ATIF-v1.8",
        "session_id": "s1",
        "agent": {"name": "a", "version": "1"},
        "steps": [
            {
                "step_id": 1,
                "source": "user",
                "message": [
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": _PNG_DATA_URL,
                        },
                    },
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": "gs://untrusted-bucket/secret.png",
                        },
                    },
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": "https://example.com/public.png",
                        },
                    },
                ],
                "extra": {
                    "aqua": {
                        "message": [
                            {
                                "type": "file",
                                "source": {
                                    "media_type": "application/pdf",
                                    "path": "data:application/pdf;base64,JVBERg==",
                                },
                            },
                            {
                                "type": "file",
                                "source": {
                                    "media_type": "application/pdf",
                                    "path": "data:application/pdf;base64,!!!",
                                },
                            },
                        ]
                    }
                },
            },
            {
                "step_id": 2,
                "source": "agent",
                "message": "",
                "observation": {
                    "results": [
                        {
                            "content": [
                                {
                                    "type": "image",
                                    "source": {
                                        "media_type": "image/png",
                                        "path": _PNG_DATA_URL,
                                    },
                                }
                            ],
                            "extra": {
                                "aqua": {
                                    "content": [
                                        {
                                            "type": "file",
                                            "source": {
                                                "media_type": "text/plain",
                                                "path": "data:text/plain;base64,aGk=",
                                            },
                                        }
                                    ]
                                }
                            },
                        }
                    ]
                },
            },
        ],
    }

    locations, markers = resolve_inline_attachments(document)

    # Compare inline part paths with AtifFileSource on the same document.
    atif_file = tmp_path / "traj.atif.json"
    atif_file.write_text(json.dumps(document), encoding="utf-8")
    source = AtifFileSource(str(tmp_path))
    loaded = next(source.load_trajectories(["traj.atif.json"]))
    assert isinstance(loaded, LoadedDocument)
    assert set(locations) == set(loaded.locations)
    assert len(locations) == 4
    assert [(m.marker.path, m.marker.reason) for m in markers] == [
        ("message[1]", Reason.OUT_OF_SCOPE),
        ("extra.aqua.message[1]", Reason.INVALID_CONTENT),
    ]

    # Empty paths get `invalid_content` (`empty_path`), and inline `data:` refs
    # beyond `max_references` get `too_large`.
    capped_doc: dict[str, Any] = {
        "schema_version": "ATIF-v1.8",
        "session_id": "s-cap",
        "agent": {"name": "a", "version": "1"},
        "steps": [
            {
                "step_id": 1,
                "source": "user",
                "message": [
                    {
                        "type": "image",
                        "source": {"media_type": "image/png", "path": ""},
                    },
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": _PNG_DATA_URL,
                        },
                    },
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": _PNG_DATA_URL,
                        },
                    },
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": _PNG_DATA_URL,
                        },
                    },
                ],
            }
        ],
    }
    capped_locations, capped_markers = resolve_inline_attachments(
        capped_doc, max_references=2
    )
    assert len(capped_locations) == 2
    assert [
        (m.marker.path, m.marker.reason, m.marker.detail)
        for m in capped_markers
    ] == [
        ("message[0]", Reason.INVALID_CONTENT, "empty_path"),
        ("message[3]", Reason.TOO_LARGE, "2"),
    ]


def test_inline_media_copied_with_store_and_marked_partial_without_store(
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    session = _build_session_fixture(
        "session-media",
        user_parts=[
            {"type": "text", "content": "See attached."},
            {
                "type": "blob",
                "modality": "image",
                "mime_type": "image/png",
                "content": _PNG_B64,
            },
            {
                "type": "uri",
                "modality": "image",
                "mime_type": "image/png",
                "uri": "gs://untrusted-bucket/never-read.png",
            },
        ],
    )
    gcs_calls: list[str] = []

    def fail_on_gcs(uri: str) -> str:
        gcs_calls.append(uri)
        raise AssertionError(f"Unexpected GCS read: {uri}")

    store, objects = build_trajectory_file_store(tmp_path)
    fetcher_with_store = _build_fetcher(
        _build_bq_client([session]),
        gcs_reader=fail_on_gcs,
        trajectory_file_store=store,
    )
    page_with_store = fetcher_with_store.fetch_page(
        "job-1", MetricType.MULTI_TURN
    )

    assert gcs_calls == []
    assert len(page_with_store.trajectories) == 1
    traj = page_with_store.trajectories[0]
    assert traj.partial is False
    assert len(traj.attachments) == 1
    assert objects.list_names("")
    stored_parts = traj.document["steps"][0]["message"]
    assert stored_parts[1]["source"]["path"].startswith(
        "data:image/png;sha256="
    )
    assert (
        stored_parts[2]["source"]["path"]
        == "gs://untrusted-bucket/never-read.png"
    )
    assert [
        (entry.marker.path, entry.marker.reason)
        for entry in list_placed_markers(traj.document)
        if entry.holder == ("steps", 0)
    ] == [("message[2]", Reason.OUT_OF_SCOPE)]

    # Without a file store while `copy_attachments=True`, inline media become
    # omitted placeholders alongside a `read_error` marker (`partial`),
    # matching `AtifFetcher`.
    fetcher_no_store = _build_fetcher(
        _build_bq_client([session]),
        gcs_reader=fail_on_gcs,
        trajectory_file_store=None,
    )
    page_no_store = fetcher_no_store.fetch_page("job-1", MetricType.MULTI_TURN)

    assert len(page_no_store.trajectories) == 1
    assert page_no_store.trajectories[0].partial is True
    assert fetcher_no_store.counts.ingested == 0
    assert fetcher_no_store.counts.partial == 1
    no_store_parts = page_no_store.trajectories[0].document["steps"][0][
        "message"
    ]
    assert no_store_parts[1]["source"]["path"] == "data:image/png;omitted"
    assert [
        (entry.marker.path, entry.marker.reason)
        for entry in list_placed_markers(page_no_store.trajectories[0].document)
        if entry.holder == ("steps", 0)
    ] == [
        ("message[2]", Reason.OUT_OF_SCOPE),
        ("message[1]", Reason.READ_ERROR),
    ]

    # When attachment copying is explicitly disabled (preview /
    # AQA_STORE_TRAJECTORY_FILES=false), inline media become omitted
    # placeholders with `out_of_scope`, no warnings, and clean `ingested` status.
    fetcher_opt_out = _build_fetcher(
        _build_bq_client([session]),
        gcs_reader=fail_on_gcs,
        trajectory_file_store=None,
        copy_attachments=False,
    )
    with caplog.at_level(logging.WARNING):
        caplog.clear()
        page_opt_out = fetcher_opt_out.fetch_page(
            "job-1", MetricType.MULTI_TURN
        )

    assert len(page_opt_out.trajectories) == 1
    assert page_opt_out.trajectories[0].partial is False
    assert fetcher_opt_out.counts.ingested == 1
    assert fetcher_opt_out.counts.partial == 0
    assert "Could not copy the attachment" not in caplog.text
    opt_out_parts = page_opt_out.trajectories[0].document["steps"][0]["message"]
    assert opt_out_parts[1]["source"]["path"] == "data:image/png;omitted"
    assert [
        (entry.marker.path, entry.marker.reason)
        for entry in list_placed_markers(page_opt_out.trajectories[0].document)
        if entry.holder == ("steps", 0)
    ] == [
        ("message[2]", Reason.OUT_OF_SCOPE),
        ("message[1]", Reason.OUT_OF_SCOPE),
    ]


def test_ingest_atif_document_with_no_source_refuses_external_attachments(
    tmp_path: Path,
) -> None:
    store, _ = build_trajectory_file_store(tmp_path)
    document: dict[str, Any] = {
        "schema_version": "ATIF-v1.8",
        "session_id": "s1",
        "agent": {"name": "a", "version": "1"},
        "steps": [
            {
                "step_id": 1,
                "source": "user",
                "message": [
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": "gs://bucket/file.png",
                        },
                    }
                ],
            }
        ],
    }
    loaded = LoadedDocument(
        key="s1",
        document=document,
        locations={
            ("steps", 0, "message", 0): ExternalAttachment(
                uri="gs://bucket/file.png", key="file.png", size=10
            )
        },
    )

    ingested = ingest_atif_document(
        loaded, source=None, ledger={}, trajectory_file_store=store
    )

    assert ingested.status is IngestStatus.INGESTED
    assert ingested.document is not None
    placed = list_placed_markers(ingested.document)
    assert any(
        entry.marker.reason is Reason.OUT_OF_SCOPE
        and entry.marker.path == "message[0]"
        for entry in placed
    )


def _build_ref_session_fixture(
    session_id: str, ref_uri: str
) -> _SessionFixture:
    spans = (
        _build_span_dict(
            "0000000000000001",
            None,
            1_767_225_600_000_000_000,
            {
                "gen_ai.operation.name": "invoke_agent",
                "gen_ai.agent.name": "weather_agent",
                "gen_ai.conversation.id": session_id,
            },
            resource_attributes={"service.version": "7"},
        ),
        _build_span_dict(
            "0000000000000002",
            "0000000000000001",
            1_767_225_601_000_000_000,
            {
                "gen_ai.operation.name": "generate_content",
                "gen_ai.input.messages_ref": ref_uri,
                "gen_ai.output.messages": json.dumps(
                    [
                        {
                            "role": "assistant",
                            "parts": [{"type": "text", "content": "Sunny."}],
                        }
                    ]
                ),
            },
            resource_attributes={"service.version": "7"},
        ),
    )
    return _SessionFixture(
        row={
            "session_id": session_id,
            "window_start": _START,
            "window_end": _END,
        },
        trace_ids=(_TRACE_1,),
        spans=spans,
    )


def test_gcs_outage_aborts_sweep() -> None:
    session = _build_ref_session_fixture("s-outage", "gs://bucket/input.jsonl")

    def fail_gcs(_uri: str) -> str:
        raise api_exceptions.ServiceUnavailable("gcs down")

    fetcher = _build_fetcher(_build_bq_client([session]), gcs_reader=fail_gcs)
    with pytest.raises(api_exceptions.ServiceUnavailable):
        fetcher.fetch_page("job-1", MetricType.MULTI_TURN)


@pytest.mark.parametrize(
    "exc",
    [
        api_exceptions.NotFound("expired object"),
        api_exceptions.Forbidden("deleted or unreadable bucket"),
    ],
    ids=["not-found", "forbidden"],
)
def test_gcs_missing_or_forbidden_fails_only_that_session_and_continues(
    exc: api_exceptions.GoogleAPIError,
) -> None:
    missing_session = _build_ref_session_fixture(
        "s-missing", "gs://bucket/gone.jsonl"
    )
    good_session = _build_session_fixture("s-good", trace_id=_TRACE_2)

    def raise_unavailable(_uri: str) -> str:
        raise exc

    recorder = FakeTrajectoryRecorder()
    fetcher = _build_fetcher(
        _build_bq_client([missing_session, good_session]),
        gcs_reader=raise_unavailable,
        recorder=recorder,
    )
    page = fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["s-good"]
    assert fetcher.counts.failed == 1
    assert fetcher.counts.ingested == 1
    assert [r.ingest_status for r in recorder.records] == [
        IngestStatus.NOT_INGESTED,
        IngestStatus.INGESTED,
    ]


def test_cloud_ops_atif_schema_file_matches_sql_and_live_all_spans_view() -> (
    None
):
    required = telemetry_schema.load_required_schema(
        CloudOpsAtifFetcher.SCHEMA_FILE
    )
    required_names = {field.name for field in required}
    assert required_names == set(SPAN_COLUMNS) | {"start_time", "end_time"}

    fetcher = _build_fetcher(_build_bq_client([]))
    sql = "\n".join(
        [
            fetcher._build_ingestion_sql(MetricType.MULTI_TURN),
            fetcher._build_count_sql(MetricType.MULTI_TURN),
            fetcher._build_count_by_agent_sql(MetricType.MULTI_TURN),
            fetcher._build_measures_sql(MetricType.MULTI_TURN),
            fetcher._span_reader._session_query,
            fetcher._span_reader._query,
        ]
    )
    unread = [
        column.name
        for column in required
        if not re.search(rf"\b{column.name}\b", sql)
    ]
    assert unread == []

    # The live Cloud Trace `_AllSpans` view satisfies `all_spans_atif.schema.json`,
    # whereas the narrower `all_spans.schema.json` does not.
    assert (
        telemetry_schema.list_schema_mismatches(
            load_schema_fixture("all_spans_view.json"), required
        )
        == {}
    )
    narrow = telemetry_schema.load_required_schema(CloudOpsFetcher.SCHEMA_FILE)
    mismatches = telemetry_schema.list_schema_mismatches(narrow, required)
    assert {
        "kind",
        "start_time_unix_nano",
        "end_time_unix_nano",
        "dropped_attributes_count",
        "dropped_events_count",
        "instrumentation_scope",
    } <= set(mismatches)


def test_log_window_with_missing_end_time_and_uppercase_trace_id_reads_logs() -> (
    None
):
    window_start = dt.datetime(2026, 1, 1, 12, 0, tzinfo=dt.UTC)
    lower_trace = "abcdef0123456789abcdef0123456789"
    upper_trace = lower_trace.upper()
    session = _build_session_fixture(
        "session-open-window",
        trace_id=upper_trace,
        include_model_messages=False,
        span_start_ns=_dt_to_nanos(window_start),
        span_end_ns=0,
    )
    logging_client = _FakeLoggingClient([])
    fetcher = _build_fetcher(
        _build_bq_client([session]), logging_client=logging_client
    )

    fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert len(logging_client.requests) == 1
    log_filter = logging_client.requests[0].filter
    assert lower_trace in log_filter
    assert upper_trace not in log_filter
    assert (window_start - LOG_TIME_BUFFER).isoformat() in log_filter
    assert (
        window_start + dt.timedelta(hours=1) + LOG_TIME_BUFFER
    ).isoformat() in log_filter


def test_gcs_bytes_reader_caches_and_preserves_invalid_utf8_reason() -> None:
    storage_client = mock.MagicMock()
    blob = storage_client.bucket.return_value.blob.return_value
    blob.download_as_bytes.return_value = b"\xff\xfeinvalid"
    caching_reader = CachingGcsReader(GcsClientReader(storage_client))
    cacheable_uri = "gs://bucket/abc_tool.definitions.jsonl"

    first = caching_reader.read_bytes(cacheable_uri)
    second = caching_reader.read_bytes(cacheable_uri)

    assert first == b"\xff\xfeinvalid"
    assert second == first
    assert blob.download_as_bytes.call_count == 1
    assert blob.download_as_text.call_count == 0

    session = _build_ref_session_fixture("s-bad-utf8", "gs://bucket/bad.jsonl")
    recorder = FakeTrajectoryRecorder()
    fetcher = _build_fetcher(
        _build_bq_client([session]),
        gcs_reader=caching_reader,
        recorder=recorder,
    )
    fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert len(recorder.records) == 1
    assert recorder.records[0].ingest_status is IngestStatus.NOT_INGESTED
    assert "is not UTF-8 text" in (recorder.records[0].reason or "")


def test_ingestor_record_drops_oversized_caller_session_id() -> None:
    recorder = FakeTrajectoryRecorder()
    ingestor = AtifDocumentIngestor(
        recorder=recorder,
        counts=IngestionCounts(),
        trajectory_file_store=None,
    )
    ingested = ingestor.load_and_ingest(
        "s-oversized",
        lambda: LoadedDocument(
            key="s-oversized",
            document={
                "schema_version": "ATIF-v1.8",
                "session_id": "short-doc-id",
                "agent": {"name": "a", "version": "1"},
                "steps": [{"step_id": 1, "source": "user", "message": "hello"}],
            },
            locations={},
        ),
    )

    ingestor.record(ingested, session_id="x" * (MAX_SESSION_ID_CHARS + 1))
    recorder.flush()

    assert len(recorder.records) == 1
    assert recorder.records[0].session_id == "short-doc-id"


def test_redeploy_across_turns_ingests_with_latest_agent_revision() -> None:
    turn2_spans = [
        _build_span_dict(
            "0000000000000011",
            None,
            1_767_225_700_000_000_000,
            {
                "gen_ai.operation.name": "invoke_agent",
                "gen_ai.agent.name": "weather_agent",
                "gen_ai.conversation.id": "session-redeploy",
            },
            trace_id=_TRACE_2,
            resource_attributes={"service.version": "5"},
        ),
        _build_span_dict(
            "0000000000000012",
            "0000000000000011",
            1_767_225_701_000_000_000,
            {
                "gen_ai.operation.name": "generate_content",
                "gen_ai.input.messages": json.dumps(
                    [
                        {
                            "role": "user",
                            "parts": [{"type": "text", "content": "Weather?"}],
                        },
                        {
                            "role": "assistant",
                            "parts": [{"type": "text", "content": "Sunny."}],
                        },
                        {
                            "role": "user",
                            "parts": [{"type": "text", "content": "Follow up"}],
                        },
                    ]
                ),
                "gen_ai.output.messages": json.dumps(
                    [
                        {
                            "role": "assistant",
                            "parts": [{"type": "text", "content": "Updated!"}],
                            "finish_reason": "stop",
                        }
                    ]
                ),
            },
            trace_id=_TRACE_2,
            resource_attributes={"service.version": "5"},
        ),
    ]
    session = _build_session_fixture(
        "session-redeploy",
        trace_id=_TRACE_1,
        extra_trace_ids=(_TRACE_2,),
        service_version="4",
        extra_spans=turn2_spans,
    )
    recorder = FakeTrajectoryRecorder()
    fetcher = _build_fetcher(_build_bq_client([session]), recorder=recorder)

    page = fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["session-redeploy"]
    assert page.revisions == {"session-redeploy": "5"}
    assert recorder.records[0].ingest_status is IngestStatus.INGESTED
    assert recorder.records[0].agent_revision == "5"
    assert recorder.records[0].trace_ids == (_TRACE_1, _TRACE_2)


def test_sql_queries_discover_workflow_roots_via_workflow_name() -> None:
    fetcher = _build_fetcher(_build_bq_client([]))
    expected_coalesce = (
        "COALESCE(JSON_VALUE(attributes, '$.\"gen_ai.agent.name\"'), "
        "JSON_VALUE(attributes, '$.\"gen_ai.workflow.name\"'))"
    )
    for sql in (
        fetcher._build_ingestion_sql(MetricType.MULTI_TURN),
        fetcher._build_count_sql(MetricType.MULTI_TURN),
        fetcher._build_count_by_agent_sql(MetricType.MULTI_TURN),
        fetcher._build_measures_sql(MetricType.MULTI_TURN),
    ):
        assert expected_coalesce in sql


def test_fetch_page_batches_span_reader_queries_with_widened_bounds_and_config() -> (
    None
):
    sessions = [
        _build_session_fixture("session-1", trace_id=_TRACE_1),
        _build_session_fixture("session-2", trace_id=_TRACE_2),
    ]
    client = _build_bq_client(sessions)
    fetcher = _build_fetcher(client)

    # Stateless `fetch_page` uses row-projected `window_start`/`window_end`.
    page = fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == [
        "session-1",
        "session-2",
    ]
    assert client.query.call_count == 2
    expected_read_start = _START - dt.timedelta(days=JOIN_BACK_MARGIN_DAYS)
    expected_read_end = _END + dt.timedelta(days=JOIN_BACK_MARGIN_DAYS)

    first_sql, first_kwargs = client.query.call_args_list[0]
    first_config = first_kwargs["job_config"]
    first_params = _extract_query_params(first_config)
    assert "IN UNNEST(@session_ids)" in first_sql[0]
    assert first_params == {
        "session_ids": ["session-1", "session-2"],
        "read_start": expected_read_start,
        "read_end": expected_read_end,
    }
    assert first_config.job_timeout_ms is not None
    assert int(first_config.job_timeout_ms) == fetcher._job_timeout_ms
    assert first_config.maximum_bytes_billed is not None
    assert first_config.labels

    second_sql, second_kwargs = client.query.call_args_list[1]
    second_config = second_kwargs["job_config"]
    second_params = _extract_query_params(second_config)
    assert "IN UNNEST(@trace_ids)" in second_sql[0]
    assert second_params == {
        "trace_ids": [_TRACE_1, _TRACE_2],
        "read_start": expected_read_start,
        "read_end": expected_read_end,
    }
    assert second_config.job_timeout_ms is not None
    assert int(second_config.job_timeout_ms) == fetcher._job_timeout_ms
    assert second_config.maximum_bytes_billed is not None
    assert second_config.labels


def test_fetch_page_window_bounds_fallback_and_missing_error() -> None:
    session_without_bounds = _build_session_fixture(
        "session-1", window_start=None, window_end=None
    )
    fetcher_missing = _build_fetcher(_build_bq_client([session_without_bounds]))
    with pytest.raises(ValueError, match="missing window_start or window_end"):
        fetcher_missing.fetch_page("job-1", MetricType.MULTI_TURN)

    client_with_submit = _build_bq_client([session_without_bounds])
    fetcher_with_submit = _build_fetcher(client_with_submit)
    job_id = fetcher_with_submit.submit_query(
        "weather_agent", MetricType.MULTI_TURN, _START, _END
    )
    page = fetcher_with_submit.fetch_page(job_id, MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["session-1"]
    assert client_with_submit.query.call_count == 3


def test_empty_page_and_pre_page_memory_guard_skip_span_reader_queries() -> (
    None
):
    empty_client = _build_bq_client([])
    empty_fetcher = _build_fetcher(empty_client)
    empty_page = empty_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert empty_page.trajectories == ()
    assert empty_client.query.call_count == 0

    sessions = [
        _build_session_fixture("session-1", trace_id=_TRACE_1),
        _build_session_fixture("session-2", trace_id=_TRACE_2),
    ]
    guarded_client = _build_bq_client(sessions, next_page_token="tok-2")
    guarded_fetcher = _build_fetcher(guarded_client, memory_guard=lambda: True)

    guarded_page = guarded_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert guarded_page.trajectories == ()
    assert guarded_page.memory_truncated is True
    assert guarded_page.next_page_token is None
    assert guarded_fetcher.counts.unread == 2
    assert guarded_client.query.call_count == 0


def test_span_reader_errors_abort_sweep_without_recording_failure() -> None:
    session = _build_session_fixture("session-1")

    recorder_outage = FakeTrajectoryRecorder()
    outage_fetcher = _build_fetcher(
        _build_bq_client(
            [session],
            span_query_error=api_exceptions.ServiceUnavailable("bq down"),
        ),
        recorder=recorder_outage,
    )
    with pytest.raises(api_exceptions.ServiceUnavailable):
        outage_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)
    assert recorder_outage.records == []
    assert outage_fetcher.counts.failed == 0

    recorder_cap = FakeTrajectoryRecorder()
    cap_error = api_exceptions.InternalServerError(
        "Query exceeded limit for bytes billed",
        errors=[{"reason": "bytesBilledLimitExceeded"}],
    )
    cap_fetcher = _build_fetcher(
        _build_bq_client([session], span_result_error=cap_error),
        recorder=recorder_cap,
    )
    with pytest.raises(QueryTooLargeError):
        cap_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)
    assert recorder_cap.records == []
    assert cap_fetcher.counts.failed == 0


def test_trace_ids_ordered_chronologically_and_log_windows_split_by_hour() -> (
    None
):
    hour_10 = dt.datetime(2026, 1, 1, 10, 15, tzinfo=dt.UTC)
    hour_12 = dt.datetime(2026, 1, 1, 12, 30, tzinfo=dt.UTC)
    # `_TRACE_2` is lexicographically after `_TRACE_1` but runs two hours
    # earlier and lacks inline messages, so only the 10:xx window hits logs.
    early_spans = [
        _build_span_dict(
            "0000000000000021",
            None,
            _dt_to_nanos(hour_10),
            {
                "gen_ai.operation.name": "invoke_agent",
                "gen_ai.agent.name": "weather_agent",
                "gen_ai.conversation.id": "session-multi-hour",
            },
            end_ns=_dt_to_nanos(hour_10 + dt.timedelta(seconds=5)),
            trace_id=_TRACE_2,
        ),
        _build_span_dict(
            "0000000000000022",
            "0000000000000021",
            _dt_to_nanos(hour_10 + dt.timedelta(seconds=1)),
            {"gen_ai.operation.name": "generate_content"},
            end_ns=_dt_to_nanos(hour_10 + dt.timedelta(seconds=5)),
            trace_id=_TRACE_2,
        ),
    ]
    session = _build_session_fixture(
        "session-multi-hour",
        trace_id=_TRACE_1,
        extra_trace_ids=(_TRACE_2,),
        span_start_ns=_dt_to_nanos(hour_12),
        span_end_ns=_dt_to_nanos(hour_12 + dt.timedelta(seconds=5)),
        extra_spans=early_spans,
    )
    logging_client = _FakeLoggingClient([])
    recorder = FakeTrajectoryRecorder()
    fetcher = _build_fetcher(
        _build_bq_client([session]),
        logging_client=logging_client,
        recorder=recorder,
    )

    fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert recorder.records[0].trace_ids == (_TRACE_2, _TRACE_1)
    assert len(logging_client.requests) == 1
    log_filter = logging_client.requests[0].filter
    assert _TRACE_2 in log_filter
    assert _TRACE_1 not in log_filter
    assert (hour_10 - LOG_TIME_BUFFER).isoformat() in log_filter
    assert (
        hour_10 + dt.timedelta(seconds=5) + LOG_TIME_BUFFER
    ).isoformat() in log_filter


def test_malformed_span_in_page_batch_isolates_only_bad_session(
    caplog: pytest.LogCaptureFixture,
) -> None:
    good_session = _build_session_fixture("session-good", trace_id=_TRACE_1)
    bad_session = _build_session_fixture(
        "session-malformed",
        trace_id=_TRACE_2,
        extra_spans=[
            {
                "trace_id": _TRACE_2,
                "span_id": "0000000000000099",
                "name": "",
                "start_time_unix_nano": "SECRET-CONVERSATION-TEXT",
                "end_time_unix_nano": None,
            }
        ],
    )
    recorder = FakeTrajectoryRecorder()
    client = _build_bq_client([good_session, bad_session])
    fetcher = _build_fetcher(client, recorder=recorder)

    with caplog.at_level(logging.WARNING):
        page = fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["session-good"]
    assert fetcher.counts.ingested == 1
    assert fetcher.counts.failed == 1
    assert [r.session_id for r in recorder.records] == [
        "session-good",
        "session-malformed",
    ]
    assert recorder.records[0].ingest_status is IngestStatus.INGESTED
    assert recorder.records[1].ingest_status is IngestStatus.NOT_INGESTED
    assert recorder.records[1].trace_ids == (_TRACE_2,)
    assert recorder.records[1].reason == INGEST_ERROR
    assert "SECRET-CONVERSATION-TEXT" not in caplog.text
    # 1 fetch_session_trace_ids + 1 failing batch fetch_spans + 2 per-session retries.
    assert client.query.call_count == 4
