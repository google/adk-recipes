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

"""Offline blackbox E2E tests for feedback ingestion and snapshotting.

Drives the real attach, config loading, provider bindings, multi-page ATIF
ingestion (`AtifFileSource` + `AtifFetcher`), feedback source reading, and
single-batch snapshot archiving without mocking any feedback component under
test.
"""

from __future__ import annotations

import asyncio
import datetime as dt
import json
import os
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent import backends
from ambient_quality_agent.config import Config
from ambient_quality_agent.core.nodes import _common, _sweep
from ambient_quality_agent.core.state import WorkflowState
from ambient_quality_agent.standalone.feedback import (
    InMemoryFeedbackSourceReader,
)
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.feedback.bigquery_snapshot_store import (
    BigQueryFeedbackSnapshotStore,
)
from ambient_quality_agent.tools.feedback.bigquery_source_reader import (
    BigQueryFeedbackSourceReader,
)
from ambient_quality_agent.tools.feedback.models import TrajectoryFeedback
from ambient_quality_agent.tools.ingestion.atif_fetcher import PAGE_SIZE
from ambient_quality_agent.tools.ingestion.base import JOIN_BACK_MARGIN_DAYS
from ambient_quality_agent.tools.observed_agent_config import (
    commands,
    effective_config,
)

from tests.conftest import RecordingEvaluation

_ATIF_FIXTURE_PATH = (
    Path(__file__).resolve().parent
    / "fixtures"
    / "atif"
    / "sample_run.atif.json"
)
_FEEDBACK_TABLE = "cust-proj.feedback_ds.feedback_view"
_FEEDBACK_LOCATION = "EU"
_AGENT_NAME = "checkout_agent"
# Exceeds AtifFetcher PAGE_SIZE (20) so one sweep spans two real pages.
_TRAJECTORY_COUNT = PAGE_SIZE + 2
_WINDOW_START = dt.datetime(2026, 6, 1, 0, 0, tzinfo=dt.UTC)
_WINDOW_END = dt.datetime(2026, 6, 2, 0, 0, tzinfo=dt.UTC)


@pytest.fixture
def standalone_config(monkeypatch: pytest.MonkeyPatch) -> None:
    cfg = Config(
        observed_agent_name=_AGENT_NAME,
        project_id="test-project",
        location="us-central1",
        standalone=True,
    )
    monkeypatch.setattr(commands, "env_config", cfg)
    monkeypatch.setattr(effective_config, "env_config", cfg)
    monkeypatch.setattr("ambient_quality_agent.config.config", cfg)
    monkeypatch.setattr("ambient_quality_agent.config.load", lambda: cfg)


def _build_rating(**overrides: Any) -> TrajectoryFeedback:
    """Builds a user rating of `_AGENT_NAME` with the given fields overridden.

    Args:
        **overrides: `TrajectoryFeedback` fields to set.

    Returns:
        The rating.
    """
    fields: dict[str, Any] = {
        "agent_name": _AGENT_NAME,
        "score": 0.0,
        "producer_type": "user",
        "provider": "static",
    }
    return TrajectoryFeedback(**{**fields, **overrides})


def _attach_and_sweep(
    atif_dir: Path, evaluation: RecordingEvaluation, **fields: Any
) -> tuple[Config, list[str]]:
    """Attaches `_AGENT_NAME` to the ATIF files in `atif_dir` and sweeps them.

    Runs under the caller's provider bindings, which the attach, the stored
    configuration, and the sweep all use.

    Args:
        atif_dir: Directory of ATIF files the agent is attached to.
        evaluation: Evaluation receiving every page.
        **fields: Attach fields to add, such as ``feedback_location``.

    Returns:
        Tuple of the attached agent's effective config and the sweep's
        summary lines.
    """
    attached = asyncio.run(
        commands.attach_agent(
            agent_name=_AGENT_NAME,
            fields={
                "telemetry_ingestion_source": "atif_files",
                "atif_uri": str(atif_dir),
                "feedback_table": _FEEDBACK_TABLE,
                "data_sampling": "uniform",
                **fields,
            },
            dry_run=False,
        )
    )
    assert "error" not in attached, attached
    cfg = effective_config.load(
        {effective_config.AGENT_KEY_STATE: attached["agent_key"]}
    )
    state = {
        **WorkflowState.from_config(cfg).model_dump(),
        "investigation_id": "inv-e2e",
        "window_start": _WINDOW_START.isoformat(),
        "window_end": _WINDOW_END.isoformat(),
        "store_trajectory_files": False,
    }
    summaries = _sweep.run_sweep(
        SimpleNamespace(state=state),
        [evaluation],
        node_name="review",
        budget=_TRAJECTORY_COUNT + 5,
        metric_type=MetricType.MULTI_TURN,
    )
    return cfg, summaries


def _stage_atif_run_directory(
    directory: Path, count: int, file_mtime: dt.datetime
) -> list[str]:
    """Writes `count` valid ATIF files into `directory` with a fixed mtime.

    Args:
        directory: Directory to populate with `.atif.json` files.
        count: Number of trajectory documents to create.
        file_mtime: UTC modification time placed inside the sweep window.

    Returns:
        Ordered list of created trajectory IDs.
    """
    directory.mkdir(parents=True, exist_ok=True)
    template = json.loads(_ATIF_FIXTURE_PATH.read_text(encoding="utf-8"))
    epoch = file_mtime.timestamp()
    trajectory_ids: list[str] = []
    for index in range(1, count + 1):
        trajectory_id = f"traj-{index:02d}"
        doc = {
            **template,
            "trajectory_id": trajectory_id,
            "session_id": trajectory_id,
        }
        path = directory / f"{trajectory_id}.atif.json"
        path.write_text(json.dumps(doc), encoding="utf-8")
        os.utime(path, (epoch, epoch))
        trajectory_ids.append(trajectory_id)
    return trajectory_ids


@pytest.mark.usefixtures("standalone_config")
def test_offline_blackbox_attach_and_two_page_sweep_archives_deduped_snapshots(
    tmp_path: Path,
) -> None:
    t_old = dt.datetime(2026, 6, 1, 8, 0, tzinfo=dt.UTC)
    t_new = dt.datetime(2026, 6, 1, 14, 0, tzinfo=dt.UTC)

    atif_dir = tmp_path / "atif_runs"
    trajectory_ids = _stage_atif_run_directory(
        atif_dir, _TRAJECTORY_COUNT, file_mtime=t_old
    )
    first_id = trajectory_ids[0]
    other_agent_id = trajectory_ids[1]
    expired_id = trajectory_ids[2]
    straddling_id = trajectory_ids[3]
    last_id = trajectory_ids[-1]

    store = InMemoryStore()
    store.append_source_feedback(
        [
            # Duplicate feedback_id on first trajectory: newer vote seeded first
            # so deduplication must rank by created_at rather than list order.
            _build_rating(
                feedback_id="fb-dup",
                trajectory_id=first_id,
                created_at=t_new,
                tags=["wrong_refund"],
                comment="Still charged twice.",
                metadata={"ticket": "T-101"},
            ),
            _build_rating(
                feedback_id="fb-dup",
                trajectory_id=first_id,
                created_at=t_old,
                score=1.0,
                comment="Initial thumbs up.",
            ),
            # Single-agent NULL agent_name row on a trajectory on page 2.
            _build_rating(
                feedback_id="fb-page2",
                trajectory_id=last_id,
                agent_name=None,
                created_at=t_new,
                score=0.75,
                producer_type="sme",
                comment="Helpful follow-up.",
            ),
            # Wrong agent -> excluded.
            _build_rating(
                feedback_id="fb-other-agent",
                trajectory_id=other_agent_id,
                agent_name="other_agent",
                created_at=t_new,
            ),
            # Before window_start but within the join-back margin -> kept.
            _build_rating(
                feedback_id="fb-straddling",
                trajectory_id=straddling_id,
                created_at=_WINDOW_START - dt.timedelta(days=1),
                score=0.25,
            ),
            # Older than the join-back margin before window_start -> excluded.
            _build_rating(
                feedback_id="fb-expired",
                trajectory_id=expired_id,
                created_at=_WINDOW_START
                - dt.timedelta(days=JOIN_BACK_MARGIN_DAYS, minutes=1),
            ),
            # Trajectory not present in the sweep -> excluded.
            _build_rating(
                feedback_id="fb-unsampled",
                trajectory_id="traj-not-in-window",
                created_at=t_new,
            ),
        ]
    )

    jobs_dir = tmp_path / "jobs"
    with backends.override_providers(
        standalone=True, store=store, jobs_dir=jobs_dir
    ):
        evaluation = RecordingEvaluation()
        with mock.patch.object(
            store,
            "append_feedback_snapshots",
            wraps=store.append_feedback_snapshots,
        ) as append_spy:
            cfg, summaries = _attach_and_sweep(
                atif_dir, evaluation, feedback_location=_FEEDBACK_LOCATION
            )

    assert cfg.feedback_table == _FEEDBACK_TABLE
    assert cfg.feedback_location == _FEEDBACK_LOCATION
    agent_key = cfg.resolve_agent_key()
    assert summaries == [f"Evaluated {_TRAJECTORY_COUNT} trajectories."]
    assert len(evaluation.pages) == 2
    assert set(evaluation.trajectory_ids) == set(trajectory_ids)
    # Single batched snapshot write across both pages.
    append_spy.assert_called_once()

    assert len(store.feedback_snapshots) == 3
    by_trajectory = {
        snap.trajectory_id: snap for snap in store.feedback_snapshots
    }
    assert set(by_trajectory) == {first_id, straddling_id, last_id}
    assert by_trajectory[straddling_id].feedback_id == "fb-straddling"
    assert by_trajectory[first_id].observed_agent_key == agent_key
    assert by_trajectory[first_id].feedback_id == "fb-dup"
    assert by_trajectory[first_id].score == 0.0
    assert by_trajectory[first_id].tags == ["wrong_refund"]
    assert by_trajectory[first_id].comment == "Still charged twice."
    assert by_trajectory[first_id].metadata == {"ticket": "T-101"}
    assert by_trajectory[first_id].is_hydrated is True
    assert by_trajectory[last_id].observed_agent_key == agent_key
    assert by_trajectory[last_id].feedback_id == "fb-page2"
    assert by_trajectory[last_id].score == 0.75
    assert by_trajectory[last_id].producer_type == "sme"


@pytest.mark.usefixtures("standalone_config")
def test_offline_blackbox_sweep_completes_when_feedback_source_reader_fails(
    tmp_path: Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    atif_dir = tmp_path / "atif_runs"
    _stage_atif_run_directory(
        atif_dir, 3, file_mtime=dt.datetime(2026, 6, 1, 10, 0, tzinfo=dt.UTC)
    )

    store = InMemoryStore()
    broken_reader = mock.MagicMock()
    broken_reader.list_trajectory_feedback.side_effect = RuntimeError(
        "upstream feedback view unavailable"
    )

    with (
        backends.override_providers(
            standalone=True, store=store, jobs_dir=tmp_path / "jobs"
        ),
        backends.override_bindings(
            {"feedback_source_reader": lambda _ctx: broken_reader}
        ),
    ):
        evaluation = RecordingEvaluation()
        _, summaries = _attach_and_sweep(atif_dir, evaluation)

    assert summaries == ["Evaluated 3 trajectories."]
    assert len(evaluation.trajectory_ids) == 3
    assert store.feedback_snapshots == ()
    assert "could not collect feedback" in caplog.text


def test_standalone_bindings_read_feedback_from_memory_with_feedback_table(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    create_client = mock.MagicMock()
    monkeypatch.setattr(
        "ambient_quality_agent.clients.create_bigquery_client", create_client
    )
    ctx: Any = SimpleNamespace(
        state={
            "project_id": "aqua-proj",
            "agent_key": "checkout_agent",
            "feedback_table": _FEEDBACK_TABLE,
            "feedback_location": _FEEDBACK_LOCATION,
        }
    )

    with backends.override_providers(standalone=True):
        reader = _common.feedback_source_reader_factory(ctx)

    assert isinstance(reader, InMemoryFeedbackSourceReader)
    assert (
        reader.list_trajectory_feedback(
            _AGENT_NAME, ["sess-1"], dt.datetime(2026, 1, 1, tzinfo=dt.UTC)
        )
        == {}
    )
    create_client.assert_not_called()


@pytest.mark.parametrize(
    ("feedback_location", "reader_location"),
    [
        pytest.param(_FEEDBACK_LOCATION, _FEEDBACK_LOCATION, id="explicit"),
        pytest.param("", "us-east1", id="empty-uses-aqa-dataset-location"),
    ],
)
def test_deployed_bigquery_bindings_construct_feedback_providers(
    monkeypatch: pytest.MonkeyPatch,
    feedback_location: str,
    reader_location: str,
) -> None:
    created_clients: list[tuple[str, str]] = []

    def _create_fake_client(project_id: str, location: str) -> Any:
        created_clients.append((project_id, location))
        return mock.MagicMock(name=f"bq-{project_id}-{location}")

    monkeypatch.setattr(
        "ambient_quality_agent.clients.create_bigquery_client",
        _create_fake_client,
    )
    deployed_cfg = Config(
        observed_agent_name=_AGENT_NAME,
        project_id="aqua-proj",
        location="us-central1",
        aqa_dataset="aqua_insights",
        aqa_dataset_location="us-central1",
        jobs_gcs_bucket="jobs-bucket",
        standalone=False,
    )
    monkeypatch.setattr(
        "ambient_quality_agent.config.load", lambda: deployed_cfg
    )

    ctx: Any = SimpleNamespace(
        state={
            "project_id": "aqua-proj",
            "aqa_dataset": "aqua_insights",
            "aqa_dataset_location": "us-east1",
            "agent_key": "checkout_agent",
            "feedback_table": _FEEDBACK_TABLE,
            "feedback_location": feedback_location,
        }
    )

    with backends.override_providers(standalone=False):
        reader = _common.feedback_source_reader_factory(ctx)
        writer = _common.feedback_snapshot_store_factory(ctx)

    assert isinstance(reader, BigQueryFeedbackSourceReader)
    assert isinstance(writer, BigQueryFeedbackSnapshotStore)
    assert created_clients == [
        ("aqua-proj", reader_location),
        ("aqua-proj", "us-east1"),
    ]
