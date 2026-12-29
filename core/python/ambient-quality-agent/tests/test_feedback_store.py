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

"""Tests for BigQuery and in-memory feedback source readers and snapshot writers."""

from __future__ import annotations

import datetime as dt
import json
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent.standalone.feedback import (
    InMemoryFeedbackSnapshotStore,
    InMemoryFeedbackSourceReader,
)
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.tools.feedback.bigquery_snapshot_store import (
    BigQueryFeedbackSnapshotStore,
)
from ambient_quality_agent.tools.feedback.bigquery_source_reader import (
    BigQueryFeedbackSourceReader,
    parse_json_object,
)
from ambient_quality_agent.tools.feedback.models import TrajectoryFeedback
from google.api_core import exceptions as api_exceptions
from google.cloud import bigquery

_WINDOW_START = dt.datetime(2026, 6, 1, 0, 0, tzinfo=dt.UTC)
_T1 = dt.datetime(2026, 6, 1, 10, 0, tzinfo=dt.UTC)
_T2 = dt.datetime(2026, 6, 1, 12, 0, tzinfo=dt.UTC)
_T3 = dt.datetime(2026, 6, 3, 9, 0, tzinfo=dt.UTC)


def _build_feedback(**overrides: Any) -> TrajectoryFeedback:
    """Builds a `billing_agent` rating with the given fields overridden.

    Args:
        **overrides: `TrajectoryFeedback` fields to set.

    Returns:
        The rating.
    """
    fields: dict[str, Any] = {
        "feedback_id": "fb-1",
        "trajectory_id": "traj-1",
        "agent_name": "billing_agent",
        "created_at": _T1,
        "score": 0.0,
        "producer_type": "user",
        "provider": "static",
        "comment": "Wrong total.",
        "producer_id": "user-1",
    }
    return TrajectoryFeedback(**{**fields, **overrides})


def _create_snapshot_store(
    snapshot_client: Any, observed_agent_key: str = "agent_key"
) -> BigQueryFeedbackSnapshotStore:
    """Creates a snapshot store over ``aqua-proj.aqua_insights``.

    Args:
        snapshot_client: Fake BigQuery client receiving the load jobs.
        observed_agent_key: Agent key the snapshots are scoped to.

    Returns:
        The store.
    """
    return BigQueryFeedbackSnapshotStore(
        snapshot_client=snapshot_client,
        project_id="aqua-proj",
        dataset="aqua_insights",
        observed_agent_key=observed_agent_key,
    )


def _build_source_row(**overrides: Any) -> dict[str, Any]:
    """Builds a feedback query result row with the given columns overridden.

    Args:
        **overrides: Result columns to set.

    Returns:
        The row, keyed by the columns `_build_page_feedback_sql` selects.
    """
    row: dict[str, Any] = {
        "feedback_id": "fb-1",
        "trajectory_id": "traj-1",
        "agent_name": "billing_agent",
        "step_id": None,
        "created_at": _T1,
        "score": 0.0,
        "producer_type": "user",
        "provider": "static",
        "provider_ref": None,
        "tags": [],
        "comment": None,
        "producer_id": None,
        "runtime_metadata_json": None,
        "metadata_json": None,
    }
    return {**row, **overrides}


@pytest.fixture
def sleep_mock(monkeypatch: pytest.MonkeyPatch) -> mock.MagicMock:
    sleep = mock.MagicMock()
    monkeypatch.setattr(
        "ambient_quality_agent.tools.feedback.bigquery_snapshot_store.time.sleep",
        sleep,
    )
    return sleep


def test_bigquery_source_reader_rejects_invalid_source_table_at_init() -> None:
    with pytest.raises(ValueError, match="feedback_table"):
        BigQueryFeedbackSourceReader(
            source_client=mock.MagicMock(),
            source_table_ref="bad`ref.ds.tbl",
        )


def test_bigquery_snapshot_store_rejects_invalid_coordinates_at_init() -> None:
    with pytest.raises(ValueError, match="trajectory_feedback_snapshots"):
        BigQueryFeedbackSnapshotStore(
            snapshot_client=mock.MagicMock(),
            project_id="bad`proj",
            dataset="aqua_insights",
            observed_agent_key="agent_key",
        )


def test_in_memory_source_reader_deduplicates_updated_votes_and_filters_window() -> (
    None
):
    backing = InMemoryStore()
    reader = InMemoryFeedbackSourceReader(backing)

    backing.append_source_feedback(
        [
            # Before window_start -> excluded.
            _build_feedback(
                feedback_id="fb-old",
                trajectory_id="traj-old",
                created_at=_WINDOW_START - dt.timedelta(minutes=5),
            ),
            # Another agent -> excluded, while NULL agent_name is included.
            _build_feedback(
                feedback_id="fb-other-agent",
                trajectory_id="traj-other",
                agent_name="other_agent",
            ),
            _build_feedback(
                feedback_id="fb-shared-view",
                trajectory_id="traj-shared",
                agent_name=None,
                score=0.25,
            ),
            # Newer vote (1.0 at _T2) arrives before older vote (0.0 at _T1) -> 1.0 wins on created_at.
            _build_feedback(
                feedback_id="fb-vote",
                trajectory_id="traj-flipped",
                created_at=_T2,
                score=1.0,
            ),
            _build_feedback(
                feedback_id="fb-vote",
                trajectory_id="traj-flipped",
                created_at=_T1,
            ),
            # Post-window rating (_T3) on a session inside the window -> included.
            _build_feedback(
                feedback_id="fb-late",
                trajectory_id="traj-neg",
                created_at=_T3,
            ),
        ]
    )

    grouped = reader.list_trajectory_feedback(
        "billing_agent",
        ["traj-old", "traj-other", "traj-shared", "traj-flipped", "traj-neg"],
        _WINDOW_START,
    )
    assert set(grouped) == {"traj-shared", "traj-flipped", "traj-neg"}
    assert [item.score for item in grouped["traj-flipped"]] == [1.0]
    assert grouped["traj-shared"][0].score == 0.25
    assert grouped["traj-neg"][0].created_at == _T3


def test_bigquery_source_reader_lists_feedback_and_parses_json_columns() -> (
    None
):
    source_client = mock.MagicMock()
    source_client.query.return_value.result.return_value = [
        _build_source_row(
            feedback_id="fb-geap",
            step_id=3,
            created_at="2026-06-01T10:00:00+00:00",
            producer_type="support_tier2",
            provider="geap_feedback_service",
            provider_ref="projects/p/locations/l/reasoningEngines/1/feedbackEntries/9",
            tags=["hallucination"],
            runtime_metadata_json=json.dumps({"event_id": "evt-1"}),
        ),
        # Out-of-range score row from a customer view is skipped without failing the page.
        _build_source_row(feedback_id="fb-bad", score=1.5, comment="bad row"),
    ]

    reader = BigQueryFeedbackSourceReader(
        source_client=source_client,
        source_table_ref="cust-proj.eu_ds.feedback_view",
    )

    assert (
        reader.list_trajectory_feedback("billing_agent", [], _WINDOW_START)
        == {}
    )
    source_client.query.assert_not_called()

    grouped = reader.list_trajectory_feedback(
        "billing_agent", ["traj-1", "traj-1"], _WINDOW_START
    )
    assert list(grouped) == ["traj-1"]
    assert len(grouped["traj-1"]) == 1
    item = grouped["traj-1"][0]
    assert item.feedback_id == "fb-geap"
    assert item.hydrated is False
    assert item.runtime_metadata == {"event_id": "evt-1"}
    assert item.metadata is None
    sql = source_client.query.call_args.args[0]
    assert "PARTITION BY trajectory_id, feedback_id" in sql
    job_config = source_client.query.call_args.kwargs["job_config"]
    assert job_config.maximum_bytes_billed == 1 << 40
    assert int(job_config.job_timeout_ms) == 30 * 60 * 1000
    assert job_config.labels["component"] == "aqa"
    params = {param.name: param for param in job_config.query_parameters}
    assert params["window_start"].value == _WINDOW_START
    assert params["agent_name"].value == "billing_agent"
    assert params["trajectory_ids"].values == ["traj-1"]


def test_bigquery_source_reader_handles_real_bigquery_rows_and_null_provider() -> (
    None
):
    valid = _build_source_row(
        feedback_id="fb-row",
        step_id=1,
        score=0.25,
        tags=["billing"],
        comment="Wrong invoice",
        producer_id="user-9",
        runtime_metadata_json=json.dumps({"event_id": "evt-99"}),
        metadata_json=json.dumps({"tier": "enterprise"}),
    )
    null_provider = _build_source_row(
        feedback_id="fb-null-provider", provider=None
    )
    valid_row, null_provider_row = (
        bigquery.table.Row(
            tuple(row.values()), {name: i for i, name in enumerate(row)}
        )
        for row in (valid, null_provider)
    )

    source_client = mock.MagicMock()
    source_client.query.return_value.result.return_value = [
        valid_row,
        null_provider_row,
    ]
    reader = BigQueryFeedbackSourceReader(
        source_client=source_client,
        source_table_ref="cust-proj.eu_ds.feedback_view",
    )

    grouped = reader.list_trajectory_feedback(
        "billing_agent", ["traj-1"], _WINDOW_START
    )
    assert len(grouped["traj-1"]) == 1
    item = grouped["traj-1"][0]
    assert item.feedback_id == "fb-row"
    assert item.runtime_metadata == {"event_id": "evt-99"}
    assert item.metadata == {"tier": "enterprise"}
    assert item.created_at.tzinfo == dt.UTC
    assert item.created_at == dt.datetime(2026, 6, 1, 10, 0, tzinfo=dt.UTC)


def test_in_memory_source_reader_scopes_dedup_by_trajectory_and_feedback_id() -> (
    None
):
    backing = InMemoryStore()
    reader = InMemoryFeedbackSourceReader(backing)
    backing.append_source_feedback(
        [
            _build_feedback(
                feedback_id="1",
                trajectory_id="traj-a",
                created_at=_T1,
            ),
            _build_feedback(
                feedback_id="1",
                trajectory_id="traj-b",
                created_at=_T2,
                score=1.0,
            ),
        ]
    )

    grouped = reader.list_trajectory_feedback(
        "billing_agent", ["traj-a", "traj-b"], _WINDOW_START
    )
    assert [item.score for item in grouped["traj-a"]] == [0.0]
    assert [item.score for item in grouped["traj-b"]] == [1.0]


def test_in_memory_source_reader_handles_mixed_naive_and_aware_timestamps() -> (
    None
):
    backing = InMemoryStore()
    reader = InMemoryFeedbackSourceReader(backing)
    naive_window_start = dt.datetime(2026, 6, 1, 0, 0)
    naive_created = dt.datetime(2026, 6, 1, 11, 0)
    backing.append_source_feedback(
        [
            _build_feedback(
                feedback_id="fb-aware",
                trajectory_id="traj-1",
                created_at=_T1,
                score=0.25,
            ),
            _build_feedback(
                feedback_id="fb-naive",
                trajectory_id="traj-1",
                created_at=naive_created,
                score=0.75,
            ),
        ]
    )

    grouped = reader.list_trajectory_feedback(
        "billing_agent", ["traj-1"], naive_window_start
    )
    assert [item.feedback_id for item in grouped["traj-1"]] == [
        "fb-aware",
        "fb-naive",
    ]


def test_parse_json_object_parses_bigquery_json_strings() -> None:
    assert parse_json_object(None) is None
    assert parse_json_object("null") is None
    assert parse_json_object(json.dumps({"event_id": "evt-42"})) == {
        "event_id": "evt-42"
    }
    assert parse_json_object(json.dumps([1, 2, 3])) is None
    assert parse_json_object("{not-json") is None
    assert parse_json_object(json.dumps("not-json")) is None
    assert parse_json_object(json.dumps("[1, 2, 3]")) is None


def test_in_memory_snapshot_store_records_agent_scoped_snapshots() -> None:
    backing = InMemoryStore()
    store_a = InMemoryFeedbackSnapshotStore(
        backing, observed_agent_key="agent_a"
    )
    store_b = InMemoryFeedbackSnapshotStore(
        backing, observed_agent_key="agent_b"
    )

    store_a.record_feedback_snapshots([], snapshot_at=_T1)
    assert backing.feedback_snapshots == ()

    store_a.record_feedback_snapshots(
        [
            _build_feedback(
                feedback_id="fb-1",
                created_at=_T1,
                tags=["wrong_amount"],
                metadata={"tier": "enterprise"},
            )
        ],
        snapshot_at=_T2,
    )
    store_b.record_feedback_snapshots(
        [_build_feedback(feedback_id="fb-2", score=1.0, comment="Clean.")],
        snapshot_at=_T2,
    )

    assert len(backing.feedback_snapshots) == 2
    first, second = backing.feedback_snapshots
    assert first.observed_agent_key == "agent_a"
    assert first.feedback_id == "fb-1"
    assert first.snapshot_at == _T2
    assert first.is_hydrated is True
    assert first.metadata == {"tier": "enterprise"}
    assert second.observed_agent_key == "agent_b"
    assert second.feedback_id == "fb-2"


def test_bigquery_snapshot_store_serializes_rows_with_native_json_objects() -> (
    None
):
    snapshot_client = mock.MagicMock()
    store = _create_snapshot_store(snapshot_client, "billing_agent_key")

    store.record_feedback_snapshots([], snapshot_at=_T1)
    snapshot_client.load_table_from_json.assert_not_called()

    store.record_feedback_snapshots(
        [
            _build_feedback(
                feedback_id="fb-1",
                trajectory_id="traj-1",
                created_at=_T1,
                score=0.25,
                tags=["wrong_total"],
                comment="Charged twice.",
                runtime_metadata={"event_id": "evt-1"},
                metadata={"tier": "enterprise"},
            ),
            _build_feedback(
                feedback_id="fb-2",
                trajectory_id="traj-2",
                created_at=_T1,
                score=1.0,
                runtime_metadata=None,
                metadata=None,
            ),
        ],
        snapshot_at=_T2,
    )

    snapshot_client.load_table_from_json.assert_called_once()
    rows, table_ref = snapshot_client.load_table_from_json.call_args.args
    assert table_ref == "aqua-proj.aqua_insights.trajectory_feedback_snapshots"
    assert rows == [
        {
            "agent_name": "billing_agent_key",
            "trajectory_id": "traj-1",
            "feedback_id": "fb-1",
            "snapshot_at": _T2.isoformat(),
            "step_id": None,
            "created_at": _T1.isoformat(),
            "score": 0.25,
            "tags": ["wrong_total"],
            "comment": "Charged twice.",
            "producer_type": "user",
            "producer_id": "user-1",
            "provider": "static",
            "provider_ref": None,
            "is_hydrated": True,
            "runtime_metadata": {"event_id": "evt-1"},
            "metadata": {"tier": "enterprise"},
        },
        {
            "agent_name": "billing_agent_key",
            "trajectory_id": "traj-2",
            "feedback_id": "fb-2",
            "snapshot_at": _T2.isoformat(),
            "step_id": None,
            "created_at": _T1.isoformat(),
            "score": 1.0,
            "tags": [],
            "comment": "Wrong total.",
            "producer_type": "user",
            "producer_id": "user-1",
            "provider": "static",
            "provider_ref": None,
            "is_hydrated": True,
        },
    ]
    assert "runtime_metadata" not in rows[1]
    assert "metadata" not in rows[1]
    job_config = snapshot_client.load_table_from_json.call_args.kwargs[
        "job_config"
    ]
    assert (
        job_config.write_disposition == bigquery.WriteDisposition.WRITE_APPEND
    )
    assert (
        job_config.create_disposition == bigquery.CreateDisposition.CREATE_NEVER
    )
    assert job_config.autodetect is False
    assert job_config.labels["component"] == "aqa"


@pytest.mark.usefixtures("sleep_mock")
def test_bigquery_snapshot_store_retries_transient_write_error() -> None:
    snapshot_client = mock.MagicMock()
    failing_job = mock.MagicMock()
    failing_job.result.side_effect = RuntimeError("transient 503")
    ok_job = mock.MagicMock()
    ok_job.result.return_value = None
    snapshot_client.load_table_from_json.side_effect = [failing_job, ok_job]

    store = _create_snapshot_store(snapshot_client)
    store.record_feedback_snapshots([_build_feedback()], snapshot_at=_T1)

    assert snapshot_client.load_table_from_json.call_count == 2
    target_table = snapshot_client.load_table_from_json.call_args.args[1]
    assert (
        target_table == "aqua-proj.aqua_insights.trajectory_feedback_snapshots"
    )


@pytest.mark.parametrize(
    "error",
    [
        api_exceptions.BadRequest("invalid schema"),
        api_exceptions.NotFound("missing table"),
        api_exceptions.Forbidden("access denied"),
    ],
)
def test_bigquery_snapshot_store_does_not_retry_permanent_load_errors(
    sleep_mock: mock.MagicMock, error: Exception
) -> None:
    snapshot_client = mock.MagicMock()
    failing_job = mock.MagicMock()
    failing_job.result.side_effect = error
    snapshot_client.load_table_from_json.return_value = failing_job

    store = _create_snapshot_store(snapshot_client)
    with pytest.raises(type(error)):
        store.record_feedback_snapshots([_build_feedback()], snapshot_at=_T1)

    assert snapshot_client.load_table_from_json.call_count == 1
    sleep_mock.assert_not_called()


@pytest.mark.usefixtures("sleep_mock")
def test_bigquery_snapshot_store_raises_after_retry_exhaustion() -> None:
    snapshot_client = mock.MagicMock()
    failing_job = mock.MagicMock()
    failing_job.result.side_effect = RuntimeError("persistent 503")
    snapshot_client.load_table_from_json.return_value = failing_job

    store = _create_snapshot_store(snapshot_client)
    with pytest.raises(RuntimeError, match="persistent 503"):
        store.record_feedback_snapshots([_build_feedback()], snapshot_at=_T1)

    assert snapshot_client.load_table_from_json.call_count == 3
