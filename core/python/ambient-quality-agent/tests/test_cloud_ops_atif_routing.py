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

"""Routing and end-to-end wiring tests for default `cloud_ops` ATIF ingestion."""

from __future__ import annotations

import asyncio
import datetime as dt
import json
import logging
from pathlib import Path
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent import backends
from ambient_quality_agent.core.investigation import preview
from ambient_quality_agent.core.nodes import _common, review
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.standalone.trajectories import (
    InMemoryTrajectoryStore,
)
from ambient_quality_agent.tools.documents.goal import InvestigationGoal
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher import (
    CloudOpsAtifFetcher,
    should_ingest_as_atif,
)
from ambient_quality_agent.tools.ingestion.cloud_ops_fetcher import (
    CloudOpsFetcher,
)
from ambient_quality_agent.tools.metrics.library import MetricLibrary
from ambient_quality_agent.tools.review.agentic_reviewer import AtifTrajectory
from ambient_quality_agent.tools.telemetry import schema as telemetry_schema
from ambient_quality_agent.tools.trajectories.models import TrajectoryStatus
from ambient_quality_agent.tools.trajectories.recorder import (
    NullTrajectoryRecorder,
    TrajectoryRecorder,
)
from aqua_atif import Reason, list_placed_markers
from google.cloud import bigquery

from .conftest import (
    StateContext,
    build_trajectory_file_store,
    load_schema_fixture,
    make_code_metric,
    make_config,
)
from .test_cloud_ops_atif_fetcher import (
    _PNG_B64,
    _build_bq_client,
    _build_session_fixture,
)


def _build_legacy_bq_client(
    rows: list[dict[str, Any]],
) -> mock.MagicMock:
    client = mock.MagicMock()
    job = mock.MagicMock(spec=bigquery.QueryJob)
    job.job_id = "job-legacy"
    job.destination = mock.MagicMock()
    job.result.return_value = [{"scanned": len(rows)}]
    client.query.return_value = job
    client.get_job.return_value = job
    row_iterator = mock.MagicMock()
    row_iterator.pages = iter([rows])
    row_iterator.next_page_token = None
    row_iterator.total_rows = len(rows)
    client.list_rows.return_value = row_iterator
    return client


def _attach_count_and_dry_run(
    bq_client: mock.MagicMock,
    *,
    scanned: int = 1,
    dry_run_job: Any | None = None,
) -> None:
    count_job = mock.MagicMock(spec=bigquery.QueryJob)
    count_job.result.return_value = [{"scanned": scanned}]
    base_run_query = bq_client.query.side_effect

    def run_query(sql: str, job_config: Any = None) -> Any:
        if (
            dry_run_job is not None
            and job_config is not None
            and getattr(job_config, "dry_run", False)
        ):
            return dry_run_job
        if "COUNT(*)" in sql:
            return count_job
        return base_run_query(sql, job_config=job_config)

    bq_client.query.side_effect = run_query


_START = dt.datetime(2026, 1, 1, tzinfo=dt.UTC)
_END = dt.datetime(2026, 1, 8, tzinfo=dt.UTC)


def _build_cloud_ops_state(**overrides: Any) -> dict[str, Any]:
    state: dict[str, Any] = {
        "project_id": "test-project",
        "observed_agent_name": "weather_agent",
        "agent_key": "test-project__weather_agent",
        "investigation_id": "inv-1",
        "telemetry_ingestion_source": "cloud_ops",
        "telemetry_dataset": "trace_spans",
        "telemetry_table": "_AllSpans",
        "telemetry_location": "us-central1",
        "quality_analysis_mode": "session_review",
        "insights_verification_enabled": None,
        "custom_metrics_published": False,
        "window_start": _START.isoformat(),
        "window_end": _END.isoformat(),
        "budget_per_metric": 10,
    }
    state.update(overrides)
    return state


@pytest.mark.parametrize(
    ("settings", "expected"),
    [
        pytest.param(
            {
                "telemetry_ingestion_source": "cloud_ops",
                "telemetry_table": "_AllSpans",
                "quality_analysis_mode": "session_review",
            },
            True,
            id="default-cloud-ops-session-review",
        ),
        pytest.param(
            {
                "telemetry_ingestion_source": "cloud_ops",
                "telemetry_table": "_AllSpans",
                "quality_analysis_mode": "session_review",
                "insights_verification_enabled": False,
                "custom_metrics_published": False,
            },
            True,
            id="explicit-false-flags",
        ),
        pytest.param(
            {
                "telemetry_ingestion_source": "big_query",
                "telemetry_table": "_AllSpans",
                "quality_analysis_mode": "session_review",
            },
            False,
            id="non-cloud-ops-source",
        ),
        pytest.param(
            {
                "telemetry_ingestion_source": "cloud_ops",
                "telemetry_table": "custom_adapter_view",
                "quality_analysis_mode": "session_review",
            },
            False,
            id="adapter-view-table",
        ),
        pytest.param(
            {
                "telemetry_ingestion_source": "cloud_ops",
                "telemetry_table": "_AllSpans",
                "quality_analysis_mode": "eval_service",
            },
            False,
            id="eval-service-mode",
        ),
        pytest.param(
            {
                "telemetry_ingestion_source": "cloud_ops",
                "telemetry_table": "_AllSpans",
                "quality_analysis_mode": "session_review",
                "insights_verification_enabled": True,
            },
            False,
            id="verification-enabled",
        ),
        pytest.param(
            {
                "telemetry_ingestion_source": "cloud_ops",
                "telemetry_table": "_AllSpans",
                "quality_analysis_mode": "session_review",
                "custom_metrics_published": True,
            },
            False,
            id="custom-metrics-published",
        ),
        pytest.param({}, False, id="empty-settings"),
    ],
)
def test_should_ingest_as_atif_clauses(
    settings: dict[str, Any], expected: bool
) -> None:
    assert should_ingest_as_atif(settings) is expected


@pytest.mark.parametrize(
    ("overrides", "expected_cls"),
    [
        pytest.param({}, CloudOpsAtifFetcher, id="default-atif"),
        pytest.param(
            {"telemetry_table": "my_adapter_view"},
            CloudOpsFetcher,
            id="adapter-view-fallback",
        ),
        pytest.param(
            {"quality_analysis_mode": "eval_service"},
            CloudOpsFetcher,
            id="eval-service-fallback",
        ),
        pytest.param(
            {"insights_verification_enabled": True},
            CloudOpsFetcher,
            id="verification-fallback",
        ),
        pytest.param(
            {"custom_metrics_published": True},
            CloudOpsFetcher,
            id="custom-metrics-fallback",
        ),
    ],
)
def test_build_fetcher_routes_cloud_ops_by_predicate(
    overrides: dict[str, Any], expected_cls: type[Any]
) -> None:
    state = _build_cloud_ops_state(**overrides)
    with (
        mock.patch.object(backends.bigquery, "Client"),
        mock.patch("google.cloud.storage.Client"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_fetcher.LogFetcher"
        ),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        fetcher = _common.build_fetcher(
            StateContext(state), recorder=NullTrajectoryRecorder()
        )

    assert type(fetcher) is expected_cls


def test_review_node_cloud_ops_defaults_to_atif_without_custom_metrics(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    state = _build_cloud_ops_state()
    session = _build_session_fixture("session-atif-1")
    bq_client = _build_bq_client([session])
    _attach_count_and_dry_run(bq_client, scanned=1)
    seen_fetchers: list[Any] = []
    reviewed_subjects: list[Any] = []

    def build_and_record(ctx: Any) -> Any:
        fetcher = _common.build_fetcher(
            ctx, recorder=NullTrajectoryRecorder(), store_trajectory_files=False
        )
        seen_fetchers.append(fetcher)
        return fetcher

    def record_reviewed_subject(
        subject: Any, *_args: Any, **_kwargs: Any
    ) -> list[Any]:
        reviewed_subjects.append(subject)
        return []

    monkeypatch.setattr(_common, "fetcher_factory", build_and_record)
    monkeypatch.setattr(
        _common, "goal_loader", lambda _ctx: InvestigationGoal()
    )
    monkeypatch.setattr(
        _common, "metric_library_factory", lambda _ctx: (MetricLibrary({}), "")
    )
    monkeypatch.setattr(
        _common,
        "session_reviewer_factory",
        lambda _ctx: record_reviewed_subject,
    )
    monkeypatch.setattr(
        "ambient_quality_agent.core.state.event_writer", lambda *_a, **_kw: None
    )

    with (
        mock.patch(
            "ambient_quality_agent.tools.ingestion.base.bigquery.Client",
            return_value=bq_client,
        ),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        review.review_node._func(StateContext(state))

    assert state["custom_metrics_published"] is False
    assert len(seen_fetchers) == 1
    assert isinstance(seen_fetchers[0], CloudOpsAtifFetcher)
    assert len(reviewed_subjects) == 1
    assert isinstance(reviewed_subjects[0], AtifTrajectory)
    assert reviewed_subjects[0].document["session_id"] == "session-atif-1"


def test_review_node_cloud_ops_falls_back_to_legacy_when_metric_published(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    state = _build_cloud_ops_state()
    legacy_row = {
        "session_id": "session-legacy-1",
        "agent_revision": "3",
        "log_windows": [],
        "traces": [
            {
                "trace_id": "00000000000000000000000000000001",
                "spans": [
                    {
                        "span_id": "a1",
                        "parent_span_id": "root",
                        "name": "invoke_agent",
                        "attributes": json.dumps(
                            {"gen_ai.agent.name": "weather_agent"}
                        ),
                        "status_code": None,
                        "status_message": None,
                        "events": "[]",
                    },
                    {
                        "span_id": "m1",
                        "parent_span_id": "a1",
                        "name": "call_llm",
                        "attributes": json.dumps(
                            {
                                "gcp.vertex.agent.llm_request": json.dumps(
                                    {
                                        "contents": [
                                            {
                                                "role": "user",
                                                "parts": [{"text": "Hi"}],
                                            }
                                        ]
                                    }
                                ),
                                "gcp.vertex.agent.llm_response": json.dumps(
                                    {
                                        "content": {
                                            "role": "model",
                                            "parts": [{"text": "Hello"}],
                                        }
                                    }
                                ),
                            }
                        ),
                        "status_code": None,
                        "status_message": None,
                        "events": "[]",
                    },
                ],
            }
        ],
    }
    bq_client = _build_legacy_bq_client([legacy_row])
    seen_fetchers: list[Any] = []

    def build_and_record(ctx: Any) -> Any:
        fetcher = _common.build_fetcher(
            ctx, recorder=NullTrajectoryRecorder(), store_trajectory_files=False
        )
        seen_fetchers.append(fetcher)
        return fetcher

    library = MetricLibrary({"m": make_code_metric({"score": 1.0})})

    monkeypatch.setattr(_common, "fetcher_factory", build_and_record)
    monkeypatch.setattr(
        _common, "goal_loader", lambda _ctx: InvestigationGoal()
    )
    monkeypatch.setattr(
        _common, "metric_library_factory", lambda _ctx: (library, "")
    )
    monkeypatch.setattr(
        _common, "session_reviewer_factory", lambda _ctx: lambda *_a, **_k: []
    )
    monkeypatch.setattr(
        "ambient_quality_agent.core.state.event_writer", lambda *_a, **_kw: None
    )

    with (
        mock.patch(
            "ambient_quality_agent.tools.ingestion.base.bigquery.Client",
            return_value=bq_client,
        ),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_fetcher.LogFetcher"
        ),
    ):
        review.review_node._func(StateContext(state))

    assert state["custom_metrics_published"] is True
    assert len(seen_fetchers) == 1
    assert isinstance(seen_fetchers[0], CloudOpsFetcher)
    assert state["metrics_by_name"]["m"]["passed"] == 1


def test_preview_selector_end_to_end_with_cloud_ops_atif_fetcher(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    cfg = make_config(
        observed_agent_name="weather_agent",
        project_id="test-project",
        telemetry_ingestion_source="cloud_ops",
        telemetry_dataset="trace_spans",
        telemetry_table="_AllSpans",
        quality_analysis_mode="session_review",
    )
    session = _build_session_fixture("session-preview-1")
    bq_client = _build_bq_client([session])
    dry_run_job = mock.MagicMock()
    table_ref = mock.MagicMock()
    table_ref.project = "test-project"
    table_ref.dataset_id = "trace_spans"
    table_ref.table_id = "_AllSpans"
    dry_run_job.referenced_tables = [table_ref]
    dry_run_job.referenced_routines = []
    dry_run_job._properties = {}
    dry_run_job.total_bytes_processed = 1024
    dry_run_job.schema = [bigquery.SchemaField("target_id", "STRING")]
    _attach_count_and_dry_run(bq_client, scanned=1, dry_run_job=dry_run_job)

    stored_bundles: list[Any] = []

    class _FakeBundleStore:
        def record_trajectory_bundles(self, bundles: list[Any]) -> None:
            stored_bundles.extend(bundles)

    monkeypatch.setattr(
        preview, "store_factory", lambda _cfg: _FakeBundleStore()
    )
    monkeypatch.setattr(
        "ambient_quality_agent.tools.observed_agent_config.effective_config.load",
        lambda _ctx: cfg,
    )

    selector_sql = (
        "SELECT JSON_VALUE(attributes, '$.\"gen_ai.conversation.id\"') AS target_id "
        "FROM `test-project.trace_spans._AllSpans` "
        "WHERE start_time BETWEEN @window_start AND @window_end "
        "AND JSON_VALUE(attributes, '$.\"gen_ai.agent.name\"') = @agent_name "
        "GROUP BY target_id"
    )

    with (
        mock.patch(
            "ambient_quality_agent.tools.ingestion.base.bigquery.Client",
            return_value=bq_client,
        ),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        result = asyncio.run(
            preview.preview_selector(
                StateContext(),
                selector_sql=selector_sql,
                window_start=_START.isoformat(),
                window_end=_END.isoformat(),
            )
        )

    assert result.is_valid
    assert result.matched == 1
    assert len(result.examples) == 1
    assert result.examples[0].trajectory_id == "session-preview-1"
    assert result.examples[0].first_user_message == "Weather?"
    assert result.examples[0].step_count >= 2
    assert result.examples[0].trace_url is not None
    assert len(stored_bundles) == 1
    assert stored_bundles[0].manifest.trajectory_format == "atif"


def test_build_fetcher_falls_back_when_all_spans_table_lacks_otel_columns() -> (
    None
):
    narrow_schema = list(
        telemetry_schema.load_required_schema(CloudOpsFetcher.SCHEMA_FILE)
    )
    full_schema = load_schema_fixture("all_spans_view.json")

    narrow_state = _build_cloud_ops_state()
    narrow_client = mock.MagicMock()
    narrow_client.get_table.return_value = mock.MagicMock(schema=narrow_schema)
    with (
        mock.patch.object(
            backends.bigquery, "Client", return_value=narrow_client
        ),
        mock.patch("google.cloud.storage.Client"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_fetcher.LogFetcher"
        ),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        narrow_fetcher = _common.build_fetcher(
            StateContext(narrow_state), recorder=NullTrajectoryRecorder()
        )

    assert type(narrow_fetcher) is CloudOpsFetcher
    assert narrow_state["cloud_ops_atif_schema_supported"] is False
    assert narrow_client.get_table.call_count == 1
    narrow_client.close.assert_called_once()

    full_state = _build_cloud_ops_state()
    full_client = mock.MagicMock()
    full_client.get_table.return_value = mock.MagicMock(schema=full_schema)
    with (
        mock.patch.object(
            backends.bigquery, "Client", return_value=full_client
        ),
        mock.patch("google.cloud.storage.Client"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_fetcher.LogFetcher"
        ),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        full_fetcher = _common.build_fetcher(
            StateContext(full_state), recorder=NullTrajectoryRecorder()
        )

    assert type(full_fetcher) is CloudOpsAtifFetcher
    assert full_state["cloud_ops_atif_schema_supported"] is True
    assert full_client.get_table.call_count == 1
    full_client.close.assert_called_once()

    failing_state = _build_cloud_ops_state()
    failing_client = mock.MagicMock()
    failing_client.get_table.side_effect = RuntimeError("bq unavailable")
    with mock.patch.object(
        backends.bigquery, "Client", return_value=failing_client
    ):
        assert _common.should_use_cloud_ops_atif(failing_state) is False
    assert failing_state["cloud_ops_atif_schema_supported"] is False
    failing_client.close.assert_called_once()


def test_review_node_caches_schema_check_across_routing_and_fetcher(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    state = _build_cloud_ops_state()
    session = _build_session_fixture("session-cached-1")
    bq_client = _build_bq_client([session])
    _attach_count_and_dry_run(bq_client, scanned=1)
    bq_client.get_table.return_value = mock.MagicMock(
        schema=load_schema_fixture("all_spans_view.json")
    )
    seen_fetchers: list[Any] = []

    def build_and_record(ctx: Any) -> Any:
        fetcher = _common.build_fetcher(
            ctx, recorder=NullTrajectoryRecorder(), store_trajectory_files=False
        )
        seen_fetchers.append(fetcher)
        return fetcher

    monkeypatch.setattr(_common, "fetcher_factory", build_and_record)
    monkeypatch.setattr(
        _common, "goal_loader", lambda _ctx: InvestigationGoal()
    )
    monkeypatch.setattr(
        _common, "metric_library_factory", lambda _ctx: (MetricLibrary({}), "")
    )
    monkeypatch.setattr(
        _common, "session_reviewer_factory", lambda _ctx: lambda *_a, **_k: []
    )
    monkeypatch.setattr(
        "ambient_quality_agent.core.state.event_writer", lambda *_a, **_kw: None
    )

    with (
        mock.patch.object(backends.bigquery, "Client", return_value=bq_client),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        review.review_node._func(StateContext(state))

    assert state["cloud_ops_atif_schema_supported"] is True
    assert bq_client.get_table.call_count == 1
    assert len(seen_fetchers) == 1
    assert isinstance(seen_fetchers[0], CloudOpsAtifFetcher)


def test_review_node_cloud_ops_with_only_failed_metrics_omits_atif_skip_message(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    state = _build_cloud_ops_state()
    session = _build_session_fixture("session-failed-metrics")
    bq_client = _build_bq_client([session])
    _attach_count_and_dry_run(bq_client, scanned=1)
    seen_fetchers: list[Any] = []

    def build_and_record(ctx: Any) -> Any:
        fetcher = _common.build_fetcher(
            ctx, recorder=NullTrajectoryRecorder(), store_trajectory_files=False
        )
        seen_fetchers.append(fetcher)
        return fetcher

    library = MetricLibrary({})
    library.declined = (("declined_m", "uses a model", "local"),)
    library.failures = (("broken_m", "SyntaxError"),)

    monkeypatch.setattr(_common, "fetcher_factory", build_and_record)
    monkeypatch.setattr(
        _common, "goal_loader", lambda _ctx: InvestigationGoal()
    )
    monkeypatch.setattr(
        _common,
        "metric_library_factory",
        lambda _ctx: (library, "\n\n*Warning: broken_m failed to load.*"),
    )
    monkeypatch.setattr(
        _common, "session_reviewer_factory", lambda _ctx: lambda *_a, **_k: []
    )
    monkeypatch.setattr(
        "ambient_quality_agent.core.state.event_writer", lambda *_a, **_kw: None
    )

    with (
        mock.patch.object(backends.bigquery, "Client", return_value=bq_client),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        review.review_node._func(StateContext(state))

    assert state["custom_metrics_published"] is False
    assert len(seen_fetchers) == 1
    assert isinstance(seen_fetchers[0], CloudOpsAtifFetcher)
    assert state["metrics_detail"] == {
        "declined_m": {"kind": "local", "not_run": "uses a model"},
        "broken_m": {"kind": "refused", "not_run": "SyntaxError"},
    }
    progress = json.dumps(state.get("progress_log", ""))
    assert "Custom metrics are not run on ATIF trajectories." not in progress
    assert "broken_m failed to load" in progress


def test_multimodal_preview_marks_out_of_scope_and_yields_to_later_sweep(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    cfg = make_config(
        project_id="test-project",
        observed_agent_name="weather_agent",
        telemetry_ingestion_source="cloud_ops",
        telemetry_dataset="trace_spans",
        telemetry_table="_AllSpans",
        telemetry_location="us-central1",
    )
    session = _build_session_fixture(
        "session-multimodal-preview",
        user_parts=[
            {"type": "text", "content": "Inspect this chart."},
            {
                "type": "blob",
                "modality": "image",
                "mime_type": "image/png",
                "content": _PNG_B64,
            },
        ],
    )
    bq_client = _build_bq_client([session])
    bq_client.get_table.return_value = mock.MagicMock(
        schema=load_schema_fixture("all_spans_view.json")
    )
    dry_run_job = mock.MagicMock(spec=bigquery.QueryJob)
    table_ref = mock.MagicMock()
    table_ref.project = "test-project"
    table_ref.dataset_id = "trace_spans"
    table_ref.table_id = "_AllSpans"
    dry_run_job.referenced_tables = [table_ref]
    dry_run_job.referenced_routines = []
    dry_run_job._properties = {}
    dry_run_job.total_bytes_processed = 1024
    dry_run_job.schema = [bigquery.SchemaField("target_id", "STRING")]
    _attach_count_and_dry_run(bq_client, scanned=1, dry_run_job=dry_run_job)

    backing = InMemoryStore()
    trajectory_store = InMemoryTrajectoryStore(
        backing, observed_agent_key=cfg.resolve_agent_key()
    )
    monkeypatch.setattr(preview, "store_factory", lambda _cfg: trajectory_store)
    monkeypatch.setattr(
        "ambient_quality_agent.tools.observed_agent_config.effective_config.load",
        lambda _ctx: cfg,
    )
    selector_sql = (
        "SELECT JSON_VALUE(attributes, '$.\"gen_ai.conversation.id\"') AS target_id "
        "FROM `test-project.trace_spans._AllSpans` "
        "WHERE start_time BETWEEN @window_start AND @window_end "
        "AND JSON_VALUE(attributes, '$.\"gen_ai.agent.name\"') = @agent_name "
        "GROUP BY target_id"
    )

    with (
        caplog.at_level(logging.WARNING),
        mock.patch.object(backends.bigquery, "Client", return_value=bq_client),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        caplog.clear()
        result = asyncio.run(
            preview.preview_selector(
                StateContext(),
                selector_sql=selector_sql,
                window_start=_START.isoformat(),
                window_end=_END.isoformat(),
            )
        )

    assert len(result.examples) == 1
    assert "Could not copy the attachment" not in caplog.text
    preview_bundle = backing.trajectory_bundles[
        cfg.resolve_agent_key(), "session-multimodal-preview"
    ]
    assert preview_bundle.manifest.status is TrajectoryStatus.INGESTED
    assert preview_bundle.manifest.attachments == []
    preview_step = preview_bundle.steps[0].step
    assert preview_step["message"][1]["source"]["path"] == (
        "data:image/png;omitted"
    )
    assert [
        (entry.marker.path, entry.marker.reason)
        for entry in list_placed_markers({"steps": [preview_step]})
    ] == [("message[1]", Reason.OUT_OF_SCOPE)]

    # A subsequent real sweep that stores the attachment replaces the preview
    # bundle in the shared TrajectoryStore.
    file_store, _ = build_trajectory_file_store(tmp_path)
    sweep_client = _build_bq_client([session])
    sweep_client.get_table.return_value = mock.MagicMock(
        schema=load_schema_fixture("all_spans_view.json")
    )
    sweep_recorder = TrajectoryRecorder(
        store=trajectory_store,
        investigation_id="inv-real",
        observed_agent_key=cfg.resolve_agent_key(),
        source="cloud_ops",
    )
    monkeypatch.setattr(
        _common,
        "_create_default_trajectory_file_store",
        lambda _ctx: file_store,
    )
    with (
        mock.patch.object(
            backends.bigquery, "Client", return_value=sweep_client
        ),
        mock.patch("ambient_quality_agent.tools.ingestion.base.storage"),
        mock.patch(
            "ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher.LogFetcher"
        ),
    ):
        sweep_fetcher = _common.build_fetcher(
            StateContext(_build_cloud_ops_state()), recorder=sweep_recorder
        )
        sweep_fetcher.fetch_page("job-1", MetricType.MULTI_TURN)

    kept_bundle = backing.trajectory_bundles[
        cfg.resolve_agent_key(), "session-multimodal-preview"
    ]
    assert kept_bundle.manifest.status is TrajectoryStatus.INGESTED
    assert kept_bundle.manifest.attachments is not None
    assert len(kept_bundle.manifest.attachments) == 1
    assert (
        kept_bundle.steps[0]
        .step["message"][1]["source"]["path"]
        .startswith("data:image/png;sha256=")
    )
