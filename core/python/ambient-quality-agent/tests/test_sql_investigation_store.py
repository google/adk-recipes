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

"""Tests for `SqlInvestigationStore`."""

from __future__ import annotations

import datetime as dt
import json
import threading
from typing import TYPE_CHECKING, Any

import pytest
from ambient_quality_agent.tools.investigations.models import (
    STAGE_EVENT_SOURCE,
    CustomOverrides,
    Investigation,
    InvestigationCounters,
)
from ambient_quality_agent.tools.sql.agent_config_store import (
    SqlAgentConfigStore,
)
from ambient_quality_agent.tools.sql.investigation_store import (
    SqlInvestigationStore,
)
from ambient_quality_shared.models import InvestigationStatus
from sqlalchemy.exc import IntegrityError

from tests._sql_helpers import build_test_agent_record, open_postgres_engine

if TYPE_CHECKING:
    from collections.abc import Iterator

    from sqlalchemy import Engine


# ---------------------------------------------------------------------------
# Unit tests (no PostgreSQL required)
# ---------------------------------------------------------------------------


def test_empty_stage_events_lookup_short_circuits() -> None:
    """Empty investigation ID list returns immediately without querying."""
    fake_engine: Any = object()
    store = SqlInvestigationStore(fake_engine, "agent-a")
    assert store.list_latest_stage_events([]) == []


# ---------------------------------------------------------------------------
# PostgreSQL integration tests (`make test-postgres` / CI)
# ---------------------------------------------------------------------------


@pytest.mark.postgres
class TestSqlInvestigationStoreWithPostgres:
    """Integration tests for `SqlInvestigationStore` against live PostgreSQL."""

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

    def test_investigation_lifecycle_progress_warnings_and_idempotency(
        self,
    ) -> None:
        """Investigations upsert in place, track progress/warnings, and enforce idempotency."""
        store = SqlInvestigationStore(self._engine, self._agent_key)
        now = dt.datetime.now(dt.UTC)
        inv = Investigation(
            investigation_id="inv-1",
            observed_agent_key=self._agent_key,
            trigger_type="scheduled",
            status=InvestigationStatus.RUNNING,
            window_start=(now - dt.timedelta(hours=1)).isoformat(),
            window_end=now.isoformat(),
            idempotency_key="demo:2026-12-15T12",
            custom_overrides=CustomOverrides(review_focus="tool errors"),
            counters=InvestigationCounters(
                trajectories_scanned=10, trajectories_evaluated=8
            ),
        )
        store.append(inv)
        assert store.count_in_flight(self._agent_key) == 1

        # Stage progress updates progress JSONB in place.
        store.append_event(
            "inv-1",
            json.dumps({"stage": "Session review", "evaluated": 4, "total": 8}),
            source=STAGE_EVENT_SOURCE,
        )
        stage_events = store.list_latest_stage_events(["inv-1"])
        assert len(stage_events) == 1
        assert json.loads(stage_events[0].text)["evaluated"] == 4

        # Non-stage event appends to warnings JSONB.
        store.append_event(
            "inv-1", "Stopped early near memory limit.", source="review"
        )
        loaded = store.get("inv-1", include_events=True)
        assert loaded is not None
        assert loaded.counters.trajectories_scanned == 10
        assert loaded.custom_overrides is not None
        assert loaded.custom_overrides.review_focus == "tool errors"
        assert any(
            e.text == "Stopped early near memory limit." for e in loaded.events
        )

        # Duplicate active idempotency_key is rejected by partial unique index.
        dup = Investigation(
            investigation_id="inv-2",
            observed_agent_key=self._agent_key,
            trigger_type="scheduled",
            status=InvestigationStatus.PENDING,
            idempotency_key="demo:2026-12-15T12",
        )
        with pytest.raises(IntegrityError):
            store.append(dup)

        # Completing the sweep updates watermark and drops in-flight count.
        store.append(
            loaded.model_copy(
                update={
                    "status": InvestigationStatus.DONE,
                    "finished_at": now.isoformat(),
                }
            )
        )
        assert store.count_in_flight(self._agent_key) == 0
        assert store.get_last_finished_window_end(self._agent_key) is not None

        totals, span = store.sum_counters()
        assert totals["investigations"] == 1
        assert totals["trajectories_scanned"] == 10
        assert span["start"] is not None
        assert len(store.sum_counters_by_day()) == 1

    def test_progress_warnings_and_list_columns(self) -> None:
        """Progress is replaced, warnings accumulate, lists skip the config."""
        store = SqlInvestigationStore(self._engine, self._agent_key)
        store.append(
            Investigation(
                investigation_id="inv-p",
                observed_agent_key=self._agent_key,
                trigger_type="manual",
                status=InvestigationStatus.RUNNING,
                effective_config={"budget": 5},
            )
        )
        store.save_progress("inv-p", {"stage": "review", "evaluated": 1})
        store.save_progress("inv-p", {"stage": "review", "evaluated": 2})

        threads = [
            threading.Thread(
                target=store.append_warning,
                args=("inv-p", f"warning {i}"),
                kwargs={"source": "eval"},
            )
            for i in range(10)
        ]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        loaded = store.get("inv-p", include_events=True)
        assert loaded is not None
        warnings = [e.text for e in loaded.events if e.source == "eval"]
        assert sorted(warnings) == sorted(f"warning {i}" for i in range(10))
        stage = [e for e in loaded.events if e.source == STAGE_EVENT_SOURCE]
        assert [json.loads(e.text)["evaluated"] for e in stage] == [2]
        assert loaded.effective_config == {"budget": 5}

        (listed,) = store.list_recent()
        assert listed.effective_config == {}

        # A finished investigation's progress is left as it was.
        store.append(
            loaded.model_copy(update={"status": InvestigationStatus.DONE})
        )
        store.save_progress("inv-p", {"stage": "late keep-alive"})
        (event,) = store.list_latest_stage_events(["inv-p"])
        assert json.loads(event.text)["evaluated"] == 2

    def test_counter_totals_and_daily_buckets(self) -> None:
        """Totals and per-day buckets add up across investigations."""
        store = SqlInvestigationStore(self._engine, self._agent_key)
        day1 = dt.datetime(2026, 12, 1, 23, 30, tzinfo=dt.UTC)
        day2 = dt.datetime(2026, 12, 2, 1, 0, tzinfo=dt.UTC)
        for inv_id, window_end, counters in (
            ("inv-a", day1, InvestigationCounters(trajectories_scanned=3)),
            ("inv-b", day1, InvestigationCounters()),
            ("inv-c", day2, InvestigationCounters(trajectories_scanned=4)),
        ):
            store.append(
                Investigation(
                    investigation_id=inv_id,
                    observed_agent_key=self._agent_key,
                    trigger_type="scheduled",
                    status=InvestigationStatus.DONE,
                    window_end=window_end.isoformat(),
                    counters=counters,
                )
            )

        totals, span = store.sum_counters()
        assert totals["investigations"] == 3
        assert totals["trajectories_scanned"] == 7
        assert span == {"start": day1.isoformat(), "end": day2.isoformat()}

        days = store.sum_counters_by_day()
        assert [d["day"] for d in days] == ["2026-12-01", "2026-12-02"]
        assert days[0]["investigations"] == 2
        assert days[0]["trajectories_scanned"] == 3
        assert days[0]["unmeasured"] == 1
        assert days[1]["unmeasured"] == 0

        totals, _ = store.sum_counters(window_start=day2.isoformat())
        assert totals["investigations"] == 1

    def test_append_drops_summary_events(self) -> None:
        """A summary's `events` key is not stored, so list views stay small."""
        store = SqlInvestigationStore(self._engine, self._agent_key)
        store.append(
            Investigation(
                investigation_id="inv-s1",
                observed_agent_key=self._agent_key,
                trigger_type="manual",
                status=InvestigationStatus.DONE,
                summary={"events": ["step 1", "step 2"], "report": "ok"},
            )
        )

        (listed,) = store.list_recent()
        assert listed.summary == {"report": "ok"}
