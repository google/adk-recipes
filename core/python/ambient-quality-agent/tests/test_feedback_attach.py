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

"""Tests for `--feedback-table` attachment flags and sweep snapshotting."""

from __future__ import annotations

import asyncio
import datetime as dt
from types import SimpleNamespace
from typing import Any
from unittest import mock

import pytest
from agentplatform._genai.types import EvalCase
from ambient_quality_agent.core.nodes import _common, _sweep
from ambient_quality_agent.standalone.feedback import (
    InMemoryFeedbackSnapshotStore,
    InMemoryFeedbackSourceReader,
)
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.feedback.models import TrajectoryFeedback
from ambient_quality_agent.tools.ingestion.base import JOIN_BACK_MARGIN_DAYS
from ambient_quality_agent.tools.observed_agent_config import commands
from ambient_quality_cli import aqua_cli

from tests.conftest import FakeFetcher, RecordingEvaluation, make_page

_WINDOW_START = dt.datetime(2026, 6, 1, 0, 0, tzinfo=dt.UTC)
_WINDOW_END = dt.datetime(2026, 6, 2, 0, 0, tzinfo=dt.UTC)
_CREATED_AT = dt.datetime(2026, 6, 1, 12, 0, tzinfo=dt.UTC)


_FEEDBACK_TABLE = "cust-proj.ds.feedback_view"


def _run_sweep(
    evaluation: RecordingEvaluation,
    *,
    metric_type: MetricType = MetricType.MULTI_TURN,
    **state: Any,
) -> list[str]:
    """Runs `run_sweep` over the test window for `billing_agent`.

    Args:
        evaluation: Evaluation receiving every page.
        metric_type: Scope of the sweep.
        **state: State fields to add or override, such as ``feedback_table``.

    Returns:
        The sweep's summary lines.
    """
    return _sweep.run_sweep(
        SimpleNamespace(
            state={
                "investigation_id": "inv-1",
                "observed_agent_name": "billing_agent",
                "agent_key": "billing_agent",
                "project_id": "test-project",
                "window_start": _WINDOW_START.isoformat(),
                "window_end": _WINDOW_END.isoformat(),
                **state,
            }
        ),
        [evaluation],
        node_name="review",
        budget=10,
        metric_type=metric_type,
    )


def test_cli_extract_requested_fields_maps_feedback_flags() -> None:
    attach_cmd = aqua_cli.cli.commands["attach"]
    option_flags = {
        opt for param in attach_cmd.params for opt in getattr(param, "opts", ())
    }
    assert "--feedback-table" in option_flags
    assert "--feedback-location" in option_flags

    fields = aqua_cli._extract_requested_fields(
        {
            "feedback_table": "cust-proj.eu_ds.feedback_view",
            "feedback_location": "EU",
            "multi_turn_metrics": (),
            "single_turn_metrics": (),
            "observed_agent_resource": None,
            "selector_file": None,
        }
    )
    assert fields == {
        "feedback_table": "cust-proj.eu_ds.feedback_view",
        "feedback_location": "EU",
    }

    cleared = aqua_cli._extract_requested_fields(
        {
            "feedback_table": "",
            "feedback_location": None,
            "multi_turn_metrics": (),
            "single_turn_metrics": (),
            "observed_agent_resource": None,
            "selector_file": None,
        }
    )
    assert cleared == {"feedback_table": ""}


def test_attach_rejects_invalid_feedback_table_and_eval_service_mode() -> None:
    bad_syntax = asyncio.run(
        commands.attach_agent(
            agent_name="billing_agent",
            fields={"feedback_table": "not_a_three_part_ref"},
            dry_run=True,
        )
    )
    assert "feedback_table" in bad_syntax["error"]

    wrong_mode = asyncio.run(
        commands.attach_agent(
            agent_name="billing_agent",
            fields={
                "feedback_table": _FEEDBACK_TABLE,
                "quality_analysis_mode": "eval_service",
            },
            dry_run=True,
        )
    )
    assert "quality_analysis_mode 'session_review'" in wrong_mode["error"]


def test_run_sweep_collects_feedback_per_page_and_snapshots_once_per_sweep(
    patched_factories: dict[str, Any],
) -> None:
    backing = InMemoryStore()
    backing.append_source_feedback(
        [
            TrajectoryFeedback(
                feedback_id="fb-1",
                trajectory_id="sess-1",
                agent_name="billing_agent",
                created_at=_CREATED_AT,
                score=0.0,
                producer_type="user",
                provider="static",
                tags=["wrong_amount"],
                comment="Charged twice.",
            ),
            TrajectoryFeedback(
                feedback_id="fb-2",
                trajectory_id="sess-3",
                agent_name="billing_agent",
                created_at=_CREATED_AT,
                score=1.0,
                producer_type="sme",
                provider="static",
                comment="Clean resolution.",
            ),
        ]
    )
    feedback_reader = InMemoryFeedbackSourceReader(backing)
    snapshot_store = InMemoryFeedbackSnapshotStore(
        backing, observed_agent_key="billing_agent"
    )
    patched_factories["feedback_source_reader"] = feedback_reader
    patched_factories["feedback_snapshot_store"] = snapshot_store

    patched_factories["fetcher"] = FakeFetcher(
        pages=[
            make_page(
                [
                    EvalCase(eval_case_id="sess-1"),
                    EvalCase(eval_case_id="sess-2"),
                ],
                next_page_token="p2",
            ),
            make_page([EvalCase(eval_case_id="sess-3")]),
        ]
    )

    evaluation = RecordingEvaluation()

    with (
        mock.patch.object(
            _common,
            "feedback_source_reader_factory",
            wraps=_common.feedback_source_reader_factory,
        ) as reader_factory_spy,
        mock.patch.object(
            feedback_reader,
            "list_trajectory_feedback",
            wraps=feedback_reader.list_trajectory_feedback,
        ) as list_spy,
        mock.patch.object(
            snapshot_store,
            "record_feedback_snapshots",
            wraps=snapshot_store.record_feedback_snapshots,
        ) as record_spy,
    ):
        _run_sweep(evaluation, feedback_table=_FEEDBACK_TABLE)

    assert len(evaluation.pages) == 2
    reader_factory_spy.assert_called_once()
    feedback_start = _WINDOW_START - dt.timedelta(days=JOIN_BACK_MARGIN_DAYS)
    assert list_spy.call_args_list == [
        mock.call("billing_agent", ["sess-1", "sess-2"], feedback_start),
        mock.call("billing_agent", ["sess-3"], feedback_start),
    ]
    record_spy.assert_called_once()
    assert len(backing.feedback_snapshots) == 2
    by_trajectory = {
        snap.trajectory_id: snap for snap in backing.feedback_snapshots
    }
    assert set(by_trajectory) == {"sess-1", "sess-3"}
    assert by_trajectory["sess-1"].comment == "Charged twice."
    assert by_trajectory["sess-3"].producer_type == "sme"


def test_run_sweep_skips_feedback_for_single_turn_or_unset_table(
    patched_factories: dict[str, Any],
) -> None:
    reader = mock.MagicMock()
    writer = mock.MagicMock()
    patched_factories["feedback_source_reader"] = reader
    patched_factories["feedback_snapshot_store"] = writer
    page = make_page([EvalCase(eval_case_id="sess-1")])

    for metric_type, feedback_table in (
        (MetricType.SINGLE_TURN, _FEEDBACK_TABLE),
        (MetricType.MULTI_TURN, ""),
    ):
        patched_factories["fetcher"] = FakeFetcher(pages=[page])
        with mock.patch.object(
            _common,
            "feedback_source_reader_factory",
            wraps=_common.feedback_source_reader_factory,
        ) as reader_factory_spy:
            _run_sweep(
                RecordingEvaluation(),
                metric_type=metric_type,
                feedback_table=feedback_table,
            )
        reader_factory_spy.assert_not_called()

    reader.list_trajectory_feedback.assert_not_called()
    writer.record_feedback_snapshots.assert_not_called()


def test_run_sweep_continues_when_feedback_reader_lookup_or_snapshot_write_fails(
    patched_factories: dict[str, Any],
    caplog: pytest.LogCaptureFixture,
) -> None:
    broken_reader = mock.MagicMock()
    broken_reader.list_trajectory_feedback.side_effect = RuntimeError(
        "customer view broken"
    )
    patched_factories["feedback_source_reader"] = broken_reader
    patched_factories["fetcher"] = FakeFetcher(
        pages=[make_page([EvalCase(eval_case_id="sess-1")])]
    )

    summaries = _run_sweep(
        RecordingEvaluation(), feedback_table=_FEEDBACK_TABLE
    )

    assert summaries == ["Evaluated 1 trajectories."]
    assert "could not collect feedback" in caplog.text

    caplog.clear()
    patched_factories["fetcher"] = FakeFetcher(
        pages=[make_page([EvalCase(eval_case_id="sess-1")])]
    )
    with mock.patch.object(
        _common,
        "feedback_source_reader_factory",
        side_effect=RuntimeError("no credentials"),
    ):
        summaries = _run_sweep(
            RecordingEvaluation(), feedback_table=_FEEDBACK_TABLE
        )

    assert summaries == ["Evaluated 1 trajectories."]
    assert "could not create the feedback reader" in caplog.text

    caplog.clear()
    backing = InMemoryStore()
    backing.append_source_feedback(
        [
            TrajectoryFeedback(
                feedback_id="fb-1",
                trajectory_id="sess-1",
                agent_name="billing_agent",
                created_at=_CREATED_AT,
                score=0.0,
                producer_type="user",
                provider="static",
            )
        ]
    )
    broken_writer = mock.MagicMock()
    broken_writer.record_feedback_snapshots.side_effect = RuntimeError(
        "snapshot write failed"
    )
    patched_factories["feedback_source_reader"] = InMemoryFeedbackSourceReader(
        backing
    )
    patched_factories["feedback_snapshot_store"] = broken_writer
    patched_factories["fetcher"] = FakeFetcher(
        pages=[make_page([EvalCase(eval_case_id="sess-1")])]
    )

    summaries = _run_sweep(
        RecordingEvaluation(), feedback_table=_FEEDBACK_TABLE
    )

    assert summaries == ["Evaluated 1 trajectories."]
    assert "could not record 1 feedback snapshot(s)" in caplog.text
