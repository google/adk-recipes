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

"""Tests for `SqlFeedbackSourceReader` and `SqlFeedbackSnapshotStore`."""

from __future__ import annotations

import datetime as dt
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.tools.feedback.models import TrajectoryFeedback
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.feedback_store import (
    SqlFeedbackSnapshotStore,
    SqlFeedbackSourceReader,
)
from ambient_quality_agent.tools.sql.schema import trajectory_feedback

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator

    from sqlalchemy import Engine


# ---------------------------------------------------------------------------
# Unit tests (no PostgreSQL required)
# ---------------------------------------------------------------------------


def test_empty_feedback_inputs_short_circuit() -> None:
    """Empty trajectory ID lists and empty snapshot batches skip the DB."""
    fake_engine: Any = object()
    fb_reader = SqlFeedbackSourceReader(fake_engine)
    assert (
        fb_reader.list_trajectory_feedback(
            "agent-a", [], dt.datetime.now(dt.UTC)
        )
        == {}
    )
    fb_store = SqlFeedbackSnapshotStore(fake_engine, "agent-a")
    fb_store.record_feedback_snapshots([])
    assert fb_store.list_feedback_snapshots([]) == {}


# ---------------------------------------------------------------------------
# PostgreSQL integration tests (`make test-postgres` / CI)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestSqlFeedbackStoreWithPostgres:
    """Integration tests for `SqlFeedbackSourceReader` and `SqlFeedbackSnapshotStore`."""

    @pytest.fixture(autouse=True)
    def _postgres_engine(self) -> Iterator[Engine]:
        """Create a fresh migrated schema and seed one observed agent."""
        with open_postgres_engine() as eng:
            self._engine = eng
            agent_rec = SqlAgentConfigStore(eng).save_agent_record(
                build_test_agent_record("demo", "proj-1")
            )
            self._agent_key = agent_rec.agent_key
            yield eng

    def test_feedback_reader_and_snapshot_store(self) -> None:
        """Feedback source rows and newer-wins snapshots round-trip cleanly."""
        now = dt.datetime.now(dt.UTC)
        with self._engine.begin() as conn:
            conn.execute(
                trajectory_feedback.insert().values(
                    feedback_id="fb-1",
                    trajectory_id="traj-1",
                    agent_name="demo",
                    created_at=now,
                    expire_at=now + dt.timedelta(days=30),
                    score=0.2,
                    tags=["wrong-tool"],
                    comment="missed check",
                    producer_type="human",
                    provider="static",
                )
            )

        reader = SqlFeedbackSourceReader(self._engine)
        found = reader.list_trajectory_feedback(
            "demo", ["traj-1"], now - dt.timedelta(minutes=5)
        )
        assert len(found["traj-1"]) == 1
        assert found["traj-1"][0].feedback_id == "fb-1"

        snap_store = SqlFeedbackSnapshotStore(self._engine, self._agent_key)
        older = TrajectoryFeedback(
            feedback_id="fb-1",
            trajectory_id="traj-1",
            created_at=now,
            score=0.2,
            producer_type="human",
            provider="static",
        )
        newer = TrajectoryFeedback(
            feedback_id="fb-1",
            trajectory_id="traj-1",
            created_at=now + dt.timedelta(seconds=10),
            score=0.9,
            producer_type="human",
            provider="static",
        )
        snap_store.record_feedback_snapshots([newer], snapshot_at=now)
        # Older snapshot must not overwrite newer one.
        snap_store.record_feedback_snapshots([older], snapshot_at=now)

        snaps = snap_store.list_feedback_snapshots(["traj-1"])
        assert len(snaps["traj-1"]) == 1
        assert snaps["traj-1"][0].score == 0.9

    def test_feedback_reader_includes_single_agent_rows(self) -> None:
        """Feedback rows with no agent_name belong to the agent that reads them."""
        now = dt.datetime.now(dt.UTC)
        with self._engine.begin() as conn:
            for feedback_id, agent_name in (
                ("fb-null", None),
                ("fb-demo", "demo"),
                ("fb-other", "other"),
            ):
                conn.execute(
                    trajectory_feedback.insert().values(
                        feedback_id=feedback_id,
                        trajectory_id="traj-1",
                        agent_name=agent_name,
                        created_at=now,
                        expire_at=now + dt.timedelta(days=30),
                        score=0.5,
                        tags=[],
                        producer_type="human",
                        provider="static",
                    )
                )

        found = SqlFeedbackSourceReader(self._engine).list_trajectory_feedback(
            "demo", ["traj-1"], now - dt.timedelta(minutes=5)
        )
        assert sorted(fb.feedback_id for fb in found["traj-1"]) == [
            "fb-demo",
            "fb-null",
        ]

    def test_snapshot_batch_with_repeated_vote_keeps_newest(self) -> None:
        """One batch holding the same vote twice stores the newer one."""
        now = dt.datetime.now(dt.UTC)
        votes = [
            TrajectoryFeedback(
                feedback_id="fb-1",
                trajectory_id="traj-1",
                created_at=now + dt.timedelta(seconds=offset),
                score=score,
                producer_type="human",
                provider="static",
            )
            for offset, score in ((10, 0.9), (0, 0.1))
        ]
        snap_store = SqlFeedbackSnapshotStore(self._engine, self._agent_key)
        snap_store.record_feedback_snapshots(votes, snapshot_at=now)

        snaps = snap_store.list_feedback_snapshots(["traj-1"])
        assert [fb.score for fb in snaps["traj-1"]] == [0.9]
