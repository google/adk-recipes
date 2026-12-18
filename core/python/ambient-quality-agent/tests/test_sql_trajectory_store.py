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

"""Tests for `SqlTrajectoryStore` and `SqlTrajectoryReader`."""

from __future__ import annotations

import datetime as dt
import threading
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.tools.investigations.models import Investigation
from ambient_quality_agent.tools.sql import (
    trajectory_store as trajectory_store_module,
)
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.investigation_store import (
    SqlInvestigationStore,
)
from ambient_quality_agent.tools.sql.trajectory_store import (
    SqlTrajectoryReader,
    SqlTrajectoryStore,
)
from ambient_quality_agent.tools.trajectories.bundles import (
    TrajectoryBundle,
    TrajectoryManifest,
    TrajectoryStep,
)
from ambient_quality_agent.tools.trajectories.models import (
    IngestStatus,
    InvestigationTrajectory,
    TrajectoryAttachment,
    TrajectoryProcessingState,
    TrajectoryStatus,
)
from ambient_quality_shared.models import InvestigationStatus
from sqlalchemy.exc import DBAPIError

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator

    from sqlalchemy import Engine


def _build_bundle(
    agent_key: str,
    trajectory_id: str,
    *,
    status: TrajectoryStatus = TrajectoryStatus.INGESTED,
    created_at: dt.datetime,
    text: str = "hi",
    attachments: list[TrajectoryAttachment] | None = None,
) -> TrajectoryBundle:
    """Build a one-step bundle whose step text identifies the copy.

    Args:
        agent_key: Observed agent key.
        trajectory_id: Trajectory identifier.
        status: Manifest status.
        created_at: Manifest and step creation time.
        text: Step text, used to tell copies apart.
        attachments: Optional manifest attachments.

    Returns:
        The trajectory bundle.
    """
    return TrajectoryBundle(
        manifest=TrajectoryManifest(
            observed_agent_key=agent_key,
            trajectory_id=trajectory_id,
            status=status,
            step_count=1,
            created_at=created_at,
            attachments=attachments,
        ),
        steps=(
            TrajectoryStep(
                observed_agent_key=agent_key,
                trajectory_id=trajectory_id,
                step_index=0,
                created_at=created_at,
                step={"role": "user", "text": text},
            ),
        ),
    )


# ---------------------------------------------------------------------------
# Unit tests (no PostgreSQL required)
# ---------------------------------------------------------------------------


def test_record_trajectory_bundles_retries_then_raises(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A failed bundle write is retried, and raises after the last attempt."""
    store = SqlTrajectoryStore(object(), "agent-a")  # type: ignore[arg-type]
    monkeypatch.setattr(trajectory_store_module.time, "sleep", lambda _s: None)
    bundle = _build_bundle(
        "agent-a", "traj-1", created_at=dt.datetime.now(dt.UTC)
    )
    calls: list[int] = []

    def _fail_once(_bundles: Any) -> None:
        calls.append(1)
        if len(calls) == 1:
            raise DBAPIError("INSERT", {}, Exception("connection reset"))

    monkeypatch.setattr(store, "_save_bundles", _fail_once)
    store.record_trajectory_bundles([bundle])
    assert len(calls) == 2

    def _fail_every_time(_bundles: Any) -> None:
        calls.append(1)
        raise DBAPIError("INSERT", {}, Exception("connection reset"))

    calls.clear()
    monkeypatch.setattr(store, "_save_bundles", _fail_every_time)
    with pytest.raises(DBAPIError):
        store.record_trajectory_bundles([bundle])
    assert len(calls) == trajectory_store_module._WRITE_ATTEMPTS


def test_empty_trajectory_inputs_short_circuit() -> None:
    """Empty key lookups and empty writes return without touching the DB."""
    fake_engine: Any = object()
    traj_store = SqlTrajectoryStore(fake_engine, "agent-a")
    traj_store.record_investigation_trajectories([])
    traj_store.record_trajectory_bundles([])

    traj_reader = SqlTrajectoryReader(fake_engine, "agent-a")
    assert traj_reader.get_investigation_trajectories([]) == {}
    assert traj_reader.get_trajectory_bundles([]) == {}
    assert traj_reader.get_trajectory_attachments([]) == {}


# ---------------------------------------------------------------------------
# PostgreSQL integration tests (`make test-postgres` / CI)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestSqlTrajectoryStoreWithPostgres:
    """Integration tests for `SqlTrajectoryStore` and `SqlTrajectoryReader`."""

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

    def test_trajectory_store_rank_upsert_and_reader(self) -> None:
        """Trajectories keep the highest-ranked bundle and compute outcomes."""
        inv_store = SqlInvestigationStore(self._engine, self._agent_key)
        inv_store.append(
            Investigation(
                investigation_id="inv-t1",
                observed_agent_key=self._agent_key,
                trigger_type="manual",
                status=InvestigationStatus.DONE,
            )
        )

        store = SqlTrajectoryStore(self._engine, self._agent_key)
        reader = SqlTrajectoryReader(self._engine, self._agent_key)
        now = dt.datetime.now(dt.UTC)

        store.record_investigation_trajectories(
            [
                InvestigationTrajectory(
                    investigation_id="inv-t1",
                    observed_agent_key=self._agent_key,
                    trajectory_id="traj-1",
                    created_at=now,
                    ingest_status=IngestStatus.INGESTED,
                    inclusion_probability=0.5,
                ),
                InvestigationTrajectory(
                    investigation_id="inv-t1",
                    observed_agent_key=self._agent_key,
                    trajectory_id="traj-2",
                    created_at=now,
                    ingest_status=IngestStatus.NOT_INGESTED,
                    ingest_reason="empty trace",
                ),
            ]
        )

        # Record partial first, then full INGESTED (should win), then PARTIAL again (ignored).
        partial = TrajectoryBundle(
            manifest=TrajectoryManifest(
                observed_agent_key=self._agent_key,
                trajectory_id="traj-1",
                status=TrajectoryStatus.PARTIAL,
                step_count=1,
                created_at=now,
            ),
            steps=(
                TrajectoryStep(
                    observed_agent_key=self._agent_key,
                    trajectory_id="traj-1",
                    step_index=0,
                    created_at=now,
                    step={"role": "user", "text": "partial"},
                ),
            ),
        )
        full = TrajectoryBundle(
            manifest=TrajectoryManifest(
                observed_agent_key=self._agent_key,
                trajectory_id="traj-1",
                status=TrajectoryStatus.INGESTED,
                step_count=2,
                created_at=now + dt.timedelta(seconds=5),
            ),
            steps=(
                TrajectoryStep(
                    observed_agent_key=self._agent_key,
                    trajectory_id="traj-1",
                    step_index=0,
                    created_at=now,
                    step={"role": "user", "text": "hi"},
                ),
                TrajectoryStep(
                    observed_agent_key=self._agent_key,
                    trajectory_id="traj-1",
                    step_index=1,
                    created_at=now,
                    step={"role": "model", "text": "hello"},
                ),
            ),
        )
        store.record_trajectory_bundles([partial])
        store.record_trajectory_bundles([full])
        store.record_trajectory_bundles([partial])

        bundles = reader.get_trajectory_bundles(["traj-1"])
        assert bundles["traj-1"].manifest.status == TrajectoryStatus.INGESTED
        assert len(bundles["traj-1"].steps) == 2

        views, total = reader.list_investigation_trajectories(
            investigation_id="inv-t1", limit=10, offset=0
        )
        assert total == 2
        by_id = {v.trajectory_id: v for v in views}
        assert by_id["traj-1"].outcome == TrajectoryProcessingState.NO_INSIGHT
        assert by_id["traj-2"].outcome == TrajectoryProcessingState.NOT_INGESTED
        assert by_id["traj-2"].ingest_reason == "empty trace"

        outcomes = reader.count_daily_outcomes()
        assert len(outcomes) == 2
        by_outcome = {o.outcome: o for o in outcomes}
        assert (
            by_outcome[TrajectoryProcessingState.NO_INSIGHT].trajectories == 1
        )
        # 1 / 0.5: the one trajectory stands for two.
        assert (
            by_outcome[
                TrajectoryProcessingState.NO_INSIGHT
            ].estimated_trajectories
            == 2.0
        )
        # A trajectory without an inclusion probability makes the estimate unknown.
        assert (
            by_outcome[
                TrajectoryProcessingState.NOT_INGESTED
            ].estimated_trajectories
            is None
        )

    def test_trajectory_copy_with_attachments_replaces_one_without(
        self,
    ) -> None:
        """A later copy with attachments wins over an earlier copy without them."""
        store = SqlTrajectoryStore(self._engine, self._agent_key)
        reader = SqlTrajectoryReader(self._engine, self._agent_key)
        now = dt.datetime.now(dt.UTC)
        preview = _build_bundle(
            self._agent_key, "traj-a", created_at=now, text="preview"
        )
        sweep = _build_bundle(
            self._agent_key,
            "traj-a",
            created_at=now + dt.timedelta(minutes=5),
            text="sweep",
            attachments=[
                TrajectoryAttachment(
                    location="steps[0]",
                    uri="gs://bucket/a.png",
                    media_type="image/png",
                    sha256="0" * 64,
                    size_bytes=10,
                )
            ],
        )
        store.record_trajectory_bundles([preview])
        store.record_trajectory_bundles([sweep])

        stored = reader.get_trajectory_bundles(["traj-a"])["traj-a"]
        assert stored.steps[0].step["text"] == "sweep"
        assert reader.get_trajectory_attachments(["traj-a"])["traj-a"]

    def test_concurrent_saves_of_a_new_trajectory_keep_the_better_copy(
        self,
    ) -> None:
        """Two sweeps saving the same new trajectory at once keep the better copy."""
        now = dt.datetime.now(dt.UTC)
        # Each round races on one new trajectory; many rounds give the
        # unlucky interleaving (the worse copy checked first, written last)
        # many chances to happen.
        ids = [f"traj-{i:02d}" for i in range(30)]
        errors: list[Exception] = []

        def _save(bundle: TrajectoryBundle, barrier: threading.Barrier) -> None:
            barrier.wait()
            try:
                SqlTrajectoryStore(
                    self._engine, self._agent_key
                ).record_trajectory_bundles([bundle])
            except Exception as exc:
                errors.append(exc)

        for trajectory_id in ids:
            barrier = threading.Barrier(2)
            copies = (
                _build_bundle(
                    self._agent_key, trajectory_id, created_at=now, text="full"
                ),
                _build_bundle(
                    self._agent_key,
                    trajectory_id,
                    status=TrajectoryStatus.PARTIAL,
                    created_at=now,
                    text="partial",
                ),
            )
            threads = [
                threading.Thread(target=_save, args=(copy, barrier))
                for copy in copies
            ]
            for thread in threads:
                thread.start()
            for thread in threads:
                thread.join()

        assert errors == []
        stored = SqlTrajectoryReader(
            self._engine, self._agent_key
        ).get_trajectory_bundles(ids)
        assert {
            i
            for i, b in stored.items()
            if b.manifest.status != TrajectoryStatus.INGESTED
        } == set()

    def test_overlapping_batches_in_opposite_orders_do_not_deadlock(
        self, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        """Batches arriving in opposite orders lock rows in one order."""
        # One attempt, so a deadlock surfaces instead of being retried away.
        monkeypatch.setattr(trajectory_store_module, "_WRITE_ATTEMPTS", 1)
        now = dt.datetime.now(dt.UTC)
        ids = [f"traj-{i:02d}" for i in range(20)]
        store = SqlTrajectoryStore(self._engine, self._agent_key)
        store.record_trajectory_bundles(
            [
                _build_bundle(
                    self._agent_key,
                    i,
                    status=TrajectoryStatus.PARTIAL,
                    created_at=now,
                )
                for i in ids
            ]
        )
        better = [
            _build_bundle(self._agent_key, i, created_at=now) for i in ids
        ]
        barrier = threading.Barrier(2)
        errors: list[Exception] = []

        def _save(batch: list[TrajectoryBundle]) -> None:
            barrier.wait()
            try:
                SqlTrajectoryStore(
                    self._engine, self._agent_key
                ).record_trajectory_bundles(batch)
            except Exception as exc:
                errors.append(exc)

        threads = [
            threading.Thread(target=_save, args=(batch,))
            for batch in (better, list(reversed(better)))
        ]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        assert errors == []

    def test_trajectory_links_with_repeated_key_keep_last(self) -> None:
        """One batch holding the same link twice stores the last record."""
        SqlInvestigationStore(self._engine, self._agent_key).append(
            Investigation(
                investigation_id="inv-d1",
                observed_agent_key=self._agent_key,
                trigger_type="manual",
                status=InvestigationStatus.DONE,
            )
        )
        now = dt.datetime.now(dt.UTC)
        store = SqlTrajectoryStore(self._engine, self._agent_key)
        store.record_investigation_trajectories(
            [
                InvestigationTrajectory(
                    investigation_id="inv-d1",
                    observed_agent_key=self._agent_key,
                    trajectory_id="traj-1",
                    created_at=now,
                    ingest_status=status,
                )
                for status in (IngestStatus.NOT_INGESTED, IngestStatus.INGESTED)
            ]
        )

        reader = SqlTrajectoryReader(self._engine, self._agent_key)
        (link,), total = reader.list_investigation_trajectories(
            investigation_id="inv-d1", limit=10, offset=0
        )
        assert total == 1
        assert link.ingest_status == IngestStatus.INGESTED

    def test_bundle_keeps_subagent_steps_after_root_steps(self) -> None:
        """Root and subagent steps both start at index 0 and must not interleave."""
        now = dt.datetime.now(dt.UTC)
        steps = tuple(
            TrajectoryStep(
                observed_agent_key=self._agent_key,
                trajectory_id="traj-1",
                subagent_path=path,
                step_index=index,
                created_at=now,
                step={"text": f"{path}-{index}"},
            )
            for path in (None, ["sub-1"])
            for index in (0, 1)
        )
        bundle = TrajectoryBundle(
            manifest=TrajectoryManifest(
                observed_agent_key=self._agent_key,
                trajectory_id="traj-1",
                status=TrajectoryStatus.INGESTED,
                step_count=len(steps),
                created_at=now,
            ),
            steps=steps,
        )
        SqlTrajectoryStore(
            self._engine, self._agent_key
        ).record_trajectory_bundles([bundle])

        reader = SqlTrajectoryReader(self._engine, self._agent_key)
        stored = reader.get_trajectory_bundles(["traj-1"])["traj-1"]
        assert [s.step["text"] for s in stored.steps] == [
            "None-0",
            "None-1",
            "['sub-1']-0",
            "['sub-1']-1",
        ]

    def test_attachments_of_bundle_without_attachments_is_empty_list(
        self,
    ) -> None:
        """A stored bundle with no attachments reads back as an empty list."""
        SqlTrajectoryStore(
            self._engine, self._agent_key
        ).record_trajectory_bundles(
            [
                _build_bundle(
                    self._agent_key,
                    "traj-1",
                    created_at=dt.datetime.now(dt.UTC),
                )
            ]
        )

        reader = SqlTrajectoryReader(self._engine, self._agent_key)
        assert reader.get_trajectory_attachments(["traj-1", "missing"]) == {
            "traj-1": []
        }
