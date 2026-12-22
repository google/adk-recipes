#!/usr/bin/env python3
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

"""Serve a generated AQA dataset to the dashboard, with no agent behind it.

Point the dashboard here instead of at a deployment and it cannot tell the
difference:

    python tools/mock_aqa_data.py --out scratch/mock_aqa.json
    python tools/mock_aqa_server.py --dataset scratch/mock_aqa.json &
    ADK_APP=mock_aqa tools/local_ui.sh            # http://localhost:8080

**No agent is needed, and none is wanted.** The dashboard never asks the LLM to
route a click: every action is an HTTP command route that the agent answers by
calling one tool and returning its payload. So the whole surface the UI depends
on is "route in, tool payload out" -- which is a dictionary lookup, not a model.
An ADK agent here would add a Gemini round-trip, cloud credentials and a startup
minute to a lookup table, and would make the fixture non-deterministic on top.

The chat sidebar is the one panel that *is* a model in production, and it is
mocked here anyway: its wire is deterministic and only the prose has to be
canned. Without it there is no way to iterate on the chat panel locally at all.
See "A2A" below.

What this *does* have to be faithful to is the **wire**, because that is what
the UI actually talks to. It serves the same command routes and A2A chat routes
as a locally served agent (`ambient_quality_agent.fast_api_app`), plus the ADK
dev-server's `/list-apps` probe. The dashboard's `AdkHttpClient` therefore
takes the same code path it takes against a local agent, and the UI needs no
mock-specific branch. Selecting it is one env var:
`AGENT_ADK_BASE_URL=http://localhost:8000 AQA_BACKEND=adk`.

**It keeps its schedule.** A deployment with a working scheduler gets a new
investigation at every time of its schedule, and its health verdict is decided
from how recent the last one is. So while the server runs, each time of the
schedule that passes starts a new investigation (unless the previous one is
still in flight), built by the generator that built the dataset
(`Dataset._keep_schedule`).
The generator is the one module of `tools/` this server loads, at start and
only for a dataset whose schedule it keeps.

Two behaviours are deliberately copied from the real store rather than made
convenient:

* the investigations list is served in pages, as
  `InvestigationStore.list_recent_page` serves it: `LIST_LIMIT` investigations
  a page by default and at most `MAX_INVESTIGATIONS_PAGE_SIZE`, so a table
  built here against the investigations list meets the same pages it will
  meet in production;
* the totals are summed over **every** investigation, not over one page, as
  `InvestigationStore.sum_counters` does -- which is exactly why the two can disagree,
  and why a period-scoped chart has to be built from the investigations and not the
  totals.

Scheduling an investigation appends a `pending` record, as a real async deployment does --
nothing here can actually run an investigation. It then *settles* that record
after `SETTLE_SECONDS`, giving it the figures of its look-back window.
The fiction is deliberate: the dashboard derives ▶ Run investigation from the
records and keeps it disabled while any sweep is in flight, so a mock that left
every investigation pending forever would demo a button that never comes back. The same
goes for the fixture's own newest sweep, which the generator leaves `running` --
see `_queue_fixture_settles`. Pass `--settle-seconds 0` to keep everything
pending and see that state on purpose. Regenerate the dataset for fresh numbers.
"""

from __future__ import annotations

import argparse
import asyncio
import base64
import bisect
import contextvars
import copy
import dataclasses
import datetime as dt
import functools
import hashlib
import importlib.util
import itertools
import json
import pathlib
import random
import re
import statistics
import sys
import uuid
from collections.abc import AsyncIterator, Iterable
from typing import Any

from fastapi import Depends, FastAPI, HTTPException, Request
from fastapi.responses import JSONResponse, StreamingResponse

# The route paths are a wire contract shared with the agent and the UI. Import
# them rather than restating the strings, so a path change breaks the mock at
# import instead of at the first click.
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent.parent / "src"))

from ambient_quality_shared import alerts
from ambient_quality_shared.access_checks import (
    MISSING,
    PASSED,
    PAYLOAD_CHECK_NAME,
    SKIPPED,
)
from ambient_quality_shared.models import (
    IN_FLIGHT_STATUSES,
    INSIGHT_STATUSES,
    TERMINAL_STATUSES,
    InvestigationStatus,
)
from ambient_quality_shared.protocol import (
    AGENTS_ATTACH_ROUTE,
    AGENTS_LIST_ROUTE,
    CONFIG_ROUTE,
    ERROR_GOAL_TOO_LONG,
    GOAL_GET_ROUTE,
    GOAL_MAX_BYTES,
    GOAL_SET_ROUTE,
    GOAL_VERSIONS_ROUTE,
    HEALTH_ROUTE,
    INSIGHTS_DISMISS_ROUTE,
    INSIGHTS_GET_ROUTE,
    INSIGHTS_LIST_ROUTE,
    INSIGHTS_MERGE_ROUTE,
    INSIGHTS_UNSEEN_ROUTE,
    INVESTIGATION_TRAJECTORIES_LIST_ROUTE,
    INVESTIGATIONS_CANCEL_ROUTE,
    INVESTIGATIONS_DAILY_ROUTE,
    INVESTIGATIONS_GET_ROUTE,
    INVESTIGATIONS_LIST_ROUTE,
    INVESTIGATIONS_SCHEDULE_ROUTE,
    INVESTIGATIONS_STATS_ROUTE,
    MEMORIES_DELETE_ROUTE,
    MEMORIES_LIST_ROUTE,
    SOURCE_ROUTE,
    TRAJECTORY_ATTACHMENT_ROUTE,
    TRAJECTORY_BUNDLE_ROUTE,
)
from ambient_quality_shared.telemetry import TelemetrySource

DATASET_VERSION = 6
"""Layout this server understands; `mock_aqa_data.py` stamps it on the file.
A file of another version is refused: it lacks the schedule the server keeps
and what the generator needs to continue it."""

LIST_LIMIT = 50
"""Investigations one page of the investigations list holds by default. Mirrors
`investigations.store.DEFAULT_LIST_LIMIT` -- a mock that returned more would hide
the real page size from whatever is being built against it."""

SETTLE_SECONDS = 40
"""How long a scheduled investigation stays `pending` before this server finishes it.
Longer than the dashboard's 30s poll, so the wait is watched at least once
rather than being over before the first re-read."""

STALE_AFTER_SECONDS = 30 * 60
"""How long after its last activity an investigation in flight still counts as
ongoing. Mirrors `investigations.models.STALE_IN_FLIGHT_MINUTES`, which the
dashboard copies as well. It decides the health verdict (`_is_ongoing`) and
which of the fixture's own investigations this server has to finish
(`_queue_fixture_settles`)."""

MAX_INVESTIGATIONS_PAGE_SIZE = 100
"""Mirrors `investigation.model.MAX_INVESTIGATIONS_PAGE_SIZE`."""

IN_FLIGHT = IN_FLIGHT_STATUSES
"""Investigation states this server counts as a sweep in progress."""

INVESTIGATION_STATUSES = tuple(InvestigationStatus)
"""The investigation states in the order of `InvestigationStatus`, which is
the order the refusal of an unknown status lists them in."""

INSIGHTS_PAGE_SIZE = 30
"""Mirrors `insight_tools.INSIGHTS_PAGE_SIZE`."""

MAX_INSIGHTS_PAGE_SIZE = 100
"""Mirrors `insight_tools.MAX_INSIGHTS_PAGE_SIZE`."""

INSIGHT_ORDERS = ("recent", "impact")
"""Mirrors `reader.InsightOrder`, in the same order its error message lists."""

OCCURRENCES_PAGE_SIZE = 30
"""Mirrors `insight_tools.OCCURRENCES_PAGE_SIZE`."""

MAX_DAILY_DAYS = 92
"""Mirrors `insight_tools.MAX_DAILY_DAYS`."""

TRAJECTORY_FINDINGS_OCCURRENCES = 50
"""Mirrors `trajectory_tools.TRAJECTORY_FINDINGS_OCCURRENCES`."""

TRAJECTORIES_PAGE_SIZE = 100
"""Trajectories per page of the list, as `trajectory_tools` returns them."""

TRAJECTORY_OUTCOMES = ("not_ingested", "no_insight", "in_an_insight")
"""The values of `TrajectoryProcessingState`, in its order."""

MAX_CATCH_UP_FIRES = 200
"""Most times of the schedule that are filled with an investigation in one
step, for a file that was closed: the newest ones."""

MAX_PAGE_OFFSET = 2**63 - 1
"""Mirrors `paging.MAX_PAGE_OFFSET`."""

MANUAL_TRIGGER_TYPE = "manual"
"""Mirrors `investigations.models.MANUAL_TRIGGER_TYPE`: the trigger of an
investigation a person started, which `_schedule_investigation` starts."""

NON_AMBIENT_TRIGGER_TYPES = frozenset({MANUAL_TRIGGER_TYPE, "custom"})
"""Mirrors `investigations.models.NON_AMBIENT_TRIGGER_TYPES`: the trigger
types of investigations a person started on demand."""

COUNTER_NAMES = (
    "trajectories_scanned",
    "trajectories_ingested",
    "trajectories_ingested_partial",
    "trajectories_ingested_failed",
    "trajectories_unread",
    "trajectories_evaluated",
    "trajectories_eval_passed",
    "trajectories_eval_failed",
    "trajectories_eval_errored",
    "estimated_trajectories_eval_passed",
    "estimated_trajectories_eval_failed",
    "trajectories_evaluated_with_risk_signals",
    "rubrics_generated",
    "findings_generated",
    "findings_errored",
    "findings_unclustered",
    "clusters_created",
    "clusters_verified",
    "clusters_rejected",
    "clusters_verify_skipped",
    "clusters_verify_failed",
    "insights_created",
    "insights_recurring",
)
"""Mirrors `investigations.models.list_counter_names`, in its order: every
counter an investigation records."""

DEFAULT_LOOKBACK_DAYS = 7
"""Mirrors the default of the configuration's `data_lookback_window`: the days
an investigation a person starts reads back from now."""

MOCK_JOBS_BUCKET = "mock-jobs"
"""Stands in for the jobs bucket in the `gs://` links the config page shows.
No such bucket exists; the documents live in the dataset."""

GOAL_OBJECT = "goal.md"
MEMORIES_PREFIX = "memories/"
"""Where the two documents live in a real deployment, below
`AGENTS_PREFIX` and the agent's key. Hand-copies of
`tools.documents.goal` and `tools.documents.memories`, which this server
deliberately does not import --
`tools/test_mock_aqa.py` holds the two level, so a rename cannot leave the
config page linking at a path nothing is stored under."""

AGENTS_PREFIX = "agents/"
"""Mirrors `observed_agent_config.store.AGENTS_PREFIX`."""

TRAJECTORY_FILES_PREFIX = "aqa-trajectory-files/"
"""Mirrors `ingestion.trajectory_files.TRAJECTORY_FILES_PREFIX`."""

DEFAULT_INVESTIGATION_SCHEDULE = "0 12 * * *"
"""Mirrors `observed_agent_config.store.DEFAULT_INVESTIGATION_SCHEDULE`."""

SCHEDULE_FIELDS = ("investigation_schedule", "scheduled_trigger_enabled")
"""The schedule fields `agents/attach` changes here."""

SELECTOR_FIELD = "investigation_selector_sql"
"""The selector field `agents/attach` changes here."""

TELEMETRY_FIELDS = (
    "telemetry_dataset",
    "telemetry_table",
    "telemetry_payload_bucket",
    "telemetry_location",
    "telemetry_ingestion_source",
)
"""The telemetry fields `agents/attach` checks and updates here."""

_FIRST_MESSAGE_MAX_LENGTH = 200
_CONTEXT_TITLE_MAX_LENGTH = 200
"""Longest chat title, as the dashboard (`ui/routers/chat.py`) and the agent
(`fast_api_app`) allow. Restated here because neither is in the shared
package; a test compares the three."""

MAX_UNSEEN_PAIRS = 200
"""Pairs one `insights/unseen` call counts, as `insight_tools.MAX_UNSEEN_PAIRS`.
Restated here because this server starts without the agent package; a test
compares the two."""

MOCK_SOURCE_BUCKET = "mock-source"
"""Stands in for the source-snapshot bucket in the `gs://` link the Source card
shows. No such bucket exists; the summary rides in the dataset."""

CANCELLED_EVENT_TEXT = "**Cancelled:** _A user cancelled this investigation._\n"
"""Hand-copy of `investigation.model.CANCELLED_EVENT_TEXT`."""

WATCHING = "watching"
OVERDUE = "overdue"
NEVER = "never"
FAILING = "failing"
DISABLED = "disabled"
"""Verdicts `_get_ambient_health` returns. Hand-copies of the names in
`investigations.health`."""

OVERDUE_FACTOR = 2.0
"""Mirrors `investigations.health.OVERDUE_FACTOR`: how many usual intervals
the newest scheduled finish may be old before the verdict is `overdue`."""

MIN_INTERVALS_FOR_OVERDUE = 3
"""Mirrors `investigations.health.MIN_INTERVALS_FOR_OVERDUE`: the finished
scheduled investigations needed before lateness is judged."""

SCHEDULED_GRACE_SECONDS = 60 * 60
"""Mirrors `investigations.models.SCHEDULED_INVESTIGATION_GRACE_MINUTES`: how
long past its due time a scheduled investigation still counts as ongoing."""


def _parse_anchor(payload: dict[str, Any]) -> dt.datetime:
    """Extracts the dataset anchor timestamp with fallbacks for tests.

    Args:
        payload: Dataset dictionary containing optional `anchor` or `generated_at`.

    Returns:
        Anchor datetime in UTC.
    """
    for key in ("anchor", "generated_at"):
        if parsed := _parse_instant(payload.get(key)):
            return parsed
    return _read_request_clock()


class Dataset:
    """The generated deployment, indexed for the reads the dashboard makes."""

    def __init__(
        self,
        payload: dict[str, Any],
        settle_seconds: int = SETTLE_SECONDS,
        *,
        keep_schedule: bool = True,
    ) -> None:
        version = payload.get("version")
        if version != DATASET_VERSION:
            raise ValueError(
                f"dataset version {version!r} != {DATASET_VERSION}; regenerate it "
                "with tools/mock_aqa_data.py."
            )
        self.settle_seconds = settle_seconds
        # Scheduled investigations still owed a finish: investigation_id -> (due, finished record).
        # Held here rather than on the record so nothing that goes over the wire
        # carries a field the real store has never heard of.
        self._settling: dict[str, tuple[dt.datetime, dict[str, Any]]] = {}
        # What each of them saw, stored when it finishes.
        self._settling_occurrences: dict[str, list[dict[str, Any]]] = {}
        self.config: dict[str, Any] = copy.deepcopy(payload.get("config") or {})
        self.generated_at: str = payload.get("generated_at") or ""
        self.anchor: dt.datetime = _parse_anchor(payload)
        """When the fixture was generated, as a datetime. What the generated
        conversations hang their timestamps off, so two reads agree."""
        # Oldest first, the order `list_recent` returns and the dashboard's
        # stable tie-breaker for investigations with equal timestamps.
        self.runs: list[dict[str, Any]] = sorted(
            payload.get("runs") or [], key=lambda r: r.get("created_at") or ""
        )
        self.goal: str = str(payload.get("goal") or "")
        self.goal_versions: dict[str, dict[str, str]] = {}
        """Version id -> its text and first save time, as the agent keeps them."""
        self.goal_activations: list[tuple[str, str]] = []
        """(version id, time) per save, oldest first. Ordered by position rather
        than by time, so two saves in one clock tick still list in order."""
        if self.goal:
            _record_goal_save(self, self.goal, self.anchor.isoformat())
        self.memories: list[dict[str, Any]] = list(
            payload.get("memories") or []
        )
        self.insights: list[dict[str, Any]] = list(
            payload.get("insights") or []
        )
        self.occurrences: list[dict[str, Any]] = list(
            payload.get("occurrences") or []
        )
        self.root_causes: list[dict[str, Any]] = list(
            payload.get("root_causes") or []
        )
        self.evidence: dict[str, dict[str, Any]] = dict(
            payload.get("evidence") or {}
        )
        """What an evidence conversation of an insight shows, by insight id,
        as the generator scripts it (`_build_evidence_turns`)."""
        self.source: dict[str, Any] | None = payload.get("source") or None
        """The published snapshot's manifest summary, or None if none was."""
        self.deployments: list[dict[str, Any]] = list(
            payload.get("deployments") or []
        )
        """Observed-agent deployment events with `deployed_at` and `revision`."""
        # The one attachment, of the agent the data is about. Its bare name is
        # its key, as for an agent in AQuA's own project.
        self.agent_key: str = str(self.config.get("observed_agent_name") or "")
        # The cron of the grid the investigations were generated on; a
        # dataset that names none has the attachment's default.
        self.investigation_schedule: str = str(
            payload.get("investigation_schedule")
            or DEFAULT_INVESTIGATION_SCHEDULE
        )
        self.scheduled_trigger_enabled: bool = True
        self.investigation_selector_sql: str = str(
            self.config.get(SELECTOR_FIELD) or ""
        )
        self.agent_updated_at: str = self.anchor.isoformat()
        # What the generator reads to build one more investigation of this
        # deployment; None for a hand-built dataset, which keeps no schedule.
        self._scenario: dict[str, Any] | None = payload.get("scenario") or None
        self._anchor_text: str = str(payload.get("anchor") or "")
        self._generator: Any = None
        self._keeps_schedule: bool = bool(
            keep_schedule
            and settle_seconds > 0
            and self._scenario
            and self.runs
        )
        """Whether this server starts an investigation at each time of the
        schedule (`_keep_schedule`)."""
        self._next_fire: dt.datetime | None = None
        """The next time of the schedule this server has not handled yet."""
        self._last_window_end: dt.datetime | None = (
            self._find_last_scheduled_window_end()
        )
        """Where the newest automatic investigation's window ended."""
        self._known_insight_ids: set[str] = {
            str(insight.get("insight_id")) for insight in self.insights
        }
        # Generated investigations that have not finished yet, by id.
        self._generated: dict[str, _Generated] = {}
        self._generated_finished = 0
        self._held_at: dt.datetime | None = (
            None if keep_schedule else self.anchor
        )
        """The moment a dataset that is held still is judged for: the one its
        file was generated for (`read_schedule_clock`). None when the
        schedule is kept or was not switched off."""
        self._not_started: list[tuple[dt.datetime, dict[str, Any]]] = []
        """Rows of a file held still that start after the clock, with the
        time they can be listed at."""
        self._queue_fixture_settles()
        if self._held_at is not None:
            self.settle_due()
        if self._keeps_schedule:
            # The generator, and the times missed while the file was closed:
            # at load and not in a request, also when nothing is due yet.
            self._read_generator()
            self.settle_due()

    def read_schedule_clock(self, now: dt.datetime) -> dt.datetime:
        """Returns the moment the schedule's health is judged for.

        A dataset held still is a snapshot of the moment its file was
        generated for. With no investigation added, its newest scheduled one
        only ages, so judged by the clock it would turn overdue a while
        later, and its running investigation would turn stalled. Both are
        judged for the moment of generation instead, so the verdict depends
        neither on the time of day nor on when the file is loaded. An
        investigation a person starts is judged by the clock, as it settles
        by it.

        Args:
            now: Current timestamp.

        Returns:
            The file's anchor for a dataset held still, else `now`.
        """
        return self._held_at or now

    def _queue_fixture_settles(self) -> None:
        """Gives the generator's own in-flight investigation its finish.

        The dataset leaves its newest investigation `running`, started a few
        seconds after the last time of the schedule before it was generated.

        1. A server that keeps the schedule ends it as it ends the ones it
           adds: at the finish time the generator gives it, with generated
           results and what it saw; at load when that time has passed.
        2. A server that keeps no schedule leaves it running, which the
           dashboard shows as stalled once it is older than
           `STALE_AFTER_SECONDS`. Younger, it disables Run investigation, so
           it is finished after `settle_seconds`, with the figures of the
           newest finished investigation and no insight counted, because
           nothing is stored for it. The generator is not asked, so a server
           that is held still does not load it and starts at once. Held
           still, "young" is judged for the moment the file was generated
           for, and with `settle_seconds` of 0 the row is finished at load,
           because nothing would finish it later.
        """
        if self.settle_seconds <= 0 and self._held_at is None:
            return
        now = _read_request_clock()
        cutoff = (self._held_at or now) - dt.timedelta(
            seconds=STALE_AFTER_SECONDS
        )
        for run in list(self.runs):
            if str(run.get("status") or "").lower() not in IN_FLIGHT:
                continue
            started = _parse_instant(
                run.get("created_at") or run.get("window_end")
            )
            is_young = started is None or started > cutoff
            if (
                self._keeps_schedule
                and _matches_trigger_class(run.get("trigger_type"), True)
                and self._register_own_investigation(run, now)
            ):
                continue
            if not is_young:
                continue
            starts_at = _find_latest_time(run)
            if starts_at is not None and starts_at > now:
                # Generated some seconds ahead of its own start: listed
                # once the clock passes it, so no row is from the future.
                self.runs.remove(run)
                self._not_started.append((starts_at, run))
            else:
                self._end_young_row(run, now)

    def _end_young_row(self, run: dict[str, Any], now: dt.datetime) -> None:
        """Queues the finish of a young running row of the file.

        Args:
            run: The investigation, in `runs`.
            now: Current timestamp.
        """
        investigation_id = str(run.get("investigation_id"))
        finished = _build_finished_run_fields(self.runs)
        # Nothing is stored for it, so it counts no insight.
        finished["counters"] = {
            name: 0 if name in _INSIGHT_COUNTERS else value
            for name, value in finished["counters"].items()
        }
        self.finish_investigation_later(investigation_id, finished)
        if self.settle_seconds <= 0:
            # Nothing would finish it later.
            self._settling[investigation_id] = (now, finished)
            self._settling_occurrences[investigation_id] = []

    def _append_started_rows(self, now: dt.datetime) -> None:
        """Appends the rows of the file whose start the clock has passed.

        Args:
            now: Current timestamp.
        """
        for entry in [e for e in self._not_started if e[0] <= now]:
            self._not_started.remove(entry)
            self.append_investigation(entry[1])
            self._end_young_row(entry[1], now)

    @classmethod
    def load(
        cls,
        path: pathlib.Path,
        settle_seconds: int = SETTLE_SECONDS,
        *,
        keep_schedule: bool = True,
    ) -> Dataset:
        return cls(
            json.loads(path.read_text(encoding="utf-8")),
            settle_seconds,
            keep_schedule=keep_schedule,
        )

    # --- investigations ---------------------------------------------------- #

    def list_recent_investigations(
        self, window_start: str = "", window_end: str = ""
    ) -> list[dict[str, Any]]:
        """Lists recent investigations within the window without event details.

        Args:
            window_start: Optional window start boundary string.
            window_end: Optional window end boundary string.

        Returns:
            List of up to `LIST_LIMIT` investigation dictionaries sorted
            chronologically.
        """
        kept = [
            run
            for run in self.runs
            if _is_within(run.get("window_end"), window_start, window_end)
        ]
        # The cap applies *after* the period, as `list_recent`'s LIMIT does, so
        # a wide period yields its most recent page rather than a page of
        # everything filtered down to nothing.
        return [
            {**run, "events": [], "warnings": []} for run in kept[-LIST_LIMIT:]
        ]

    def list_recent_investigation_page(
        self,
        statuses: Iterable[str] = (),
        limit: int = LIST_LIMIT,
        offset: int = 0,
        window_start: str = "",
        window_end: str = "",
    ) -> tuple[list[dict[str, Any]], int]:
        """Lists one page of investigations without event details.

        Pages run from the newest investigation to the oldest, by creation
        time and then by ID, as `InvestigationStore.list_recent_page` orders
        them; inside a page the investigations are oldest first.

        Args:
            statuses: Statuses to keep, lowercased; empty keeps every status.
            limit: Maximum number of investigations to return.
            offset: Number of matching investigations to skip, newest first.
            window_start: Optional window start boundary string.
            window_end: Optional window end boundary string.

        Returns:
            Tuple of (the page of investigation dictionaries, the number of
            investigations matching the filters across all pages).
        """
        wanted = set(statuses)
        kept = [
            run
            for run in self.runs
            if _is_within(run.get("window_end"), window_start, window_end)
            and (not wanted or str(run.get("status") or "").lower() in wanted)
        ]
        kept.sort(
            key=lambda run: (
                str(run.get("created_at") or ""),
                str(run.get("investigation_id") or ""),
            ),
            reverse=True,
        )
        # A limit of zero or less is a page of no rows, as the stores answer.
        page = kept[offset : offset + max(limit, 0)]
        return [
            {**run, "events": [], "warnings": []} for run in reversed(page)
        ], len(kept)

    def sum_counters_by_day(
        self,
        window_start: str = "",
        window_end: str = "",
        ambient: bool | None = None,
    ) -> list[dict[str, int | str]]:
        """Aggregates counter totals grouped by calendar day.

        Args:
            window_start: Optional window start boundary string.
            window_end: Optional window end boundary string.
            ambient: True to count ambient investigations only, False to count
                on-demand ones only, None to count all.

        Returns:
            List of daily aggregated counter dictionaries sorted by date.
        """
        buckets: dict[str, dict[str, int | str]] = {}
        for run in self.runs:
            stamp = run.get("window_end")
            if not stamp or not _is_within(stamp, window_start, window_end):
                continue
            if not _matches_trigger_class(run.get("trigger_type"), ambient):
                continue
            day = _extract_utc_day(str(stamp))
            if day is None:
                continue
            bucket = buckets.setdefault(
                day,
                {
                    "day": day,
                    "investigations": 0,
                    "unmeasured": 0,
                    "investigations_done": 0,
                    "investigations_failed": 0,
                    # Every counter, at zero, as the agent's stores answer a
                    # day whose investigations recorded none.
                    **dict.fromkeys(COUNTER_NAMES, 0),
                },
            )
            bucket["investigations"] = int(bucket["investigations"]) + 1
            status = str(run.get("status") or "").lower()
            if status in ("done", "failed"):
                key = f"investigations_{status}"
                bucket[key] = int(bucket[key]) + 1
            counters = run.get("counters") or {}
            if not sum(int(v or 0) for v in counters.values()):
                bucket["unmeasured"] = int(bucket["unmeasured"]) + 1
            for name, value in counters.items():
                bucket[name] = int(bucket.get(name, 0)) + int(value or 0)
        return [buckets[day] for day in sorted(buckets)]

    def list_deployments(
        self,
        window_start: str = "",
        window_end: str = "",
    ) -> list[dict[str, str | None]]:
        """Lists observed-agent deployment events inside a time window.

        Args:
            window_start: Optional window start boundary string.
            window_end: Optional window end boundary string.

        Returns:
            Chronologically sorted deployment dictionaries with `deployed_at`
            and `revision`.
        """
        found: list[dict[str, str | None]] = []
        for entry in self.deployments:
            stamp = str(entry.get("deployed_at") or "")
            if not stamp or not _is_within(stamp, window_start, window_end):
                continue
            rev = entry.get("revision")
            found.append(
                {
                    "deployed_at": stamp,
                    "revision": str(rev)
                    if rev is not None and str(rev)
                    else None,
                }
            )
        found.sort(key=lambda item: str(item.get("deployed_at") or ""))
        return found

    def get_stored_investigation(
        self, investigation_id: str
    ) -> dict[str, Any] | None:
        return next(
            (
                r
                for r in self.runs
                if r.get("investigation_id") == investigation_id
            ),
            None,
        )

    def sum_counters(
        self,
        window_start: str = "",
        window_end: str = "",
        ambient: bool | None = None,
    ) -> tuple[dict[str, int], dict[str, str | None]]:
        """Sums investigation counters across matching investigations and computes time coverage.

        Args:
            window_start: Optional window start boundary string.
            window_end: Optional window end boundary string.
            ambient: True to sum ambient investigations only, False to sum
                on-demand ones only, None to sum all.

        Returns:
            Tuple of `(totals_dict, covered_window_dict)`.
        """
        runs = [
            run
            for run in self.runs
            if _is_within(run.get("window_end"), window_start, window_end)
            and _matches_trigger_class(run.get("trigger_type"), ambient)
        ]
        # Every counter, at zero, as the agent's stores answer: a selection
        # that matches nothing, or a dataset without an investigation, still
        # names each one.
        totals: dict[str, int] = {
            "investigations": len(runs),
            **dict.fromkeys(COUNTER_NAMES, 0),
        }
        for run in runs:
            for name, value in (run.get("counters") or {}).items():
                totals[name] = totals.get(name, 0) + int(value or 0)
        windows = sorted(r["window_end"] for r in runs if r.get("window_end"))
        covered = {
            "start": windows[0] if windows else None,
            "end": windows[-1] if windows else None,
        }
        return totals, covered

    def append_investigation(self, run: dict[str, Any]) -> None:
        """Adds an investigation, keeping the list ordered by creation time.

        Args:
            run: The investigation.
        """
        created = run.get("created_at") or ""
        if not self.runs or (self.runs[-1].get("created_at") or "") <= created:
            self.runs.append(run)
        else:
            bisect.insort(
                self.runs, run, key=lambda r: r.get("created_at") or ""
            )

    def finish_investigation_later(
        self,
        investigation_id: str,
        finished: dict[str, Any],
        occurrences: list[dict[str, Any]] | None = None,
    ) -> None:
        """Queues completion fields to apply to a pending investigation after `settle_seconds`.

        Args:
            investigation_id: Identifier of the pending investigation.
            finished: Completed investigation fields to merge upon settlement.
            occurrences: What the investigation saw of known insights, stored
                when it finishes.
        """
        if self.settle_seconds <= 0:
            return
        due = _read_request_clock() + dt.timedelta(seconds=self.settle_seconds)
        self._settling[str(investigation_id)] = (due, finished)
        self._settling_occurrences[str(investigation_id)] = occurrences or []

    def cancel_settling(self, investigation_id: str) -> None:
        """Drops an investigation's queued completion, so a cancelled one stays
        cancelled.

        Args:
            investigation_id: Identifier of the cancelled investigation.
        """
        self._settling.pop(str(investigation_id), None)
        self._settling_occurrences.pop(str(investigation_id), None)
        self._generated.pop(str(investigation_id), None)

    def settle_due(self, now: dt.datetime | None = None) -> int:
        """Brings the investigations up to date with the clock.

        Finishes the pending investigations whose delay is up, then keeps the
        schedule (`_keep_schedule`). Every route calls it once before it
        answers, so all of them describe the same moment.

        Args:
            now: Current timestamp (defaults to `_read_request_clock`).

        Returns:
            Count of investigations finished.
        """
        now = now or _read_request_clock()
        settled = 0
        self._append_started_rows(now)
        for investigation_id, (due, finished) in list(self._settling.items()):
            if due > now:
                continue
            del self._settling[investigation_id]
            occurrences = self._settling_occurrences.pop(investigation_id, [])
            record = self.get_stored_investigation(investigation_id)
            if record is None:
                continue
            record.update(finished)
            # Never before its start: a row of the file can start some
            # seconds after the moment the file is loaded.
            ended = max(now, _parse_instant(record.get("created_at")) or now)
            record["finished_at"] = ended.isoformat()
            record["updated_at"] = ended.isoformat()
            record["elapsed_seconds"] = self.settle_seconds
            self._store_sightings(
                {
                    "occurrences": occurrences,
                    "insights": [],
                    "recurring_insight_ids": [
                        occurrence["insight_id"] for occurrence in occurrences
                    ],
                }
            )
            settled += 1
        before = self._generated_finished
        self._keep_schedule(now)
        return settled + self._generated_finished - before

    def _keep_schedule(self, now: dt.datetime) -> None:
        """Starts and finishes the scheduled investigations that are due.

        A deployment with a working scheduler gets one investigation per time
        of its schedule, so a demo that stays open has to get them too, or its
        newest scheduled investigation ages until the health verdict reads
        overdue. For each time of the schedule that has passed, one more
        investigation is generated for the window since the last one, by the
        generator that built the dataset
        (`mock_aqa_data.build_scheduled_investigation`). It is listed as
        running once it has started, and gets its results and the insights it
        saw at the time the generator finishes it at.

        Nothing is started:

        1. while the schedule is off; the times that pass then are not made
           up later, so the health reads overdue until the next one;
        2. at a time that finds the previous scheduled investigation still in
           flight, as the agent skips that trigger;
        3. for times further back than the look-back: a file closed for that
           long is not caught up, and the schedule starts again at its next
           time;
        4. for more than the newest `MAX_CATCH_UP_FIRES` times missed while
           the file was closed; the first one started reads the whole gap.

        A server started with ``keep_schedule`` off or ``settle_seconds`` of
        0 starts none, and a dataset without a scenario has no generator to
        ask.

        Args:
            now: Current timestamp.
        """
        if not self._keeps_schedule:
            self._advance(now)
            return
        fire = self._next_fire or self._compute_fire_after(
            self._last_window_end or now
        )
        if fire is None or fire > now:
            self._next_fire = fire
            self._advance(now)
            return
        if (
            not self.scheduled_trigger_enabled
            or now - fire > self._read_lookback()
        ):
            self._advance(now)
            self._next_fire = self._compute_fire_after(now)
            return
        fires: list[dt.datetime] = []
        while fire is not None and fire <= now:
            fires.append(fire)
            fire = self._compute_fire_after(fire)
        self._next_fire = fire
        try:
            for missed in fires[-MAX_CATCH_UP_FIRES:]:
                self._advance(missed)
                self._fire_schedule(missed)
        except Exception as exc:
            # A demo without new investigations still answers every route.
            self._stop_keeping_schedule(exc)
        self._advance(now)

    def _stop_keeping_schedule(self, reason: Exception) -> None:
        """Stops keeping the schedule, and says why on stderr.

        Args:
            reason: What went wrong.
        """
        self._keeps_schedule = False
        print(
            f"mock: no investigation will be added on the schedule: {reason!r}",
            file=sys.stderr,
        )

    def restart_schedule(self, now: dt.datetime | None = None) -> None:
        """Counts the schedule's next time from now.

        After the cron changed, or after the schedule was switched on again.

        Args:
            now: Current timestamp (defaults to `_read_request_clock`).
        """
        self._next_fire = self._compute_fire_after(now or _read_request_clock())

    def _read_lookback(self) -> dt.timedelta:
        return dt.timedelta(
            days=int(
                self.config.get("data_lookback_window") or DEFAULT_LOOKBACK_DAYS
            )
        )

    def _find_last_scheduled_window_end(self) -> dt.datetime | None:
        """Finds where the newest automatic investigation's window ended.

        Returns:
            The latest `window_end` of an investigation no person started, or
            None when there is none.
        """
        ends = [
            ended
            for run in self.runs
            if _matches_trigger_class(run.get("trigger_type"), True)
            and (ended := _parse_instant(run.get("window_end"))) is not None
        ]
        return max(ends, default=None)

    def _compute_fire_after(self, after: dt.datetime) -> dt.datetime:
        """Computes the schedule's first time after an instant.

        Args:
            after: The instant.

        Returns:
            The next time the cron fires; one interval of the generated grid
            later for a cron this server cannot read
            (`_compute_next_cron_fire`).
        """
        return _compute_next_cron_fire(
            self.investigation_schedule, after
        ) or after + dt.timedelta(
            seconds=int((self._scenario or {}).get("cadence_seconds") or 86400)
        )

    def _read_generator(self) -> Any:
        """Loads the generator once.

        Returns:
            The generator module, or None when it cannot be loaded; the
            server then keeps no schedule.
        """
        if self._generator is None:
            try:
                self._generator = _load_generator()
            except Exception as exc:
                self._stop_keeping_schedule(exc)
                self._scenario = None
        return self._generator

    def _fire_schedule(self, fire: dt.datetime) -> None:
        """Generates the scheduled investigation of one time of the schedule.

        Its window starts where the previous automatic one ended, at most the
        look-back before, as the agent derives an ambient window.

        Args:
            fire: The time of the schedule.
        """
        if any(entry.due > fire for entry in self._generated.values()):
            return
        floor = fire - self._read_lookback()
        last = self._last_window_end
        window_start = max(last, floor) if last is not None else floor
        built = self._build_scheduled(window_start, fire)
        if built is None:
            return
        row = built["finished"]
        self._generated[str(row["investigation_id"])] = _Generated(
            due=_parse_instant(row.get("finished_at")) or fire,
            finish=row,
            sightings=built,
            window=(window_start, fire),
        )
        self._last_window_end = fire

    def _build_scheduled(
        self, window_start: dt.datetime, window_end: dt.datetime
    ) -> dict[str, Any] | None:
        """Asks the generator for one more scheduled investigation.

        Args:
            window_start: Start of its window.
            window_end: End of its window.

        Returns:
            What `mock_aqa_data.build_scheduled_investigation` returns, or
            None without a generator.
        """
        generator = self._read_generator()
        if generator is None:
            return None
        return generator.build_scheduled_investigation(
            self._describe_for_generator(),
            window_start=window_start,
            window_end=window_end,
            known_insight_ids=self._known_insight_ids,
        )

    def _describe_for_generator(self) -> dict[str, Any]:
        return {
            "scenario": self._scenario,
            "anchor": self._anchor_text,
            "config": self.config,
        }

    def _register_own_investigation(
        self, run: dict[str, Any], now: dt.datetime
    ) -> bool:
        """Gives an investigation the dataset left in flight a generated finish.

        The generator builds the results of its window. They replace every
        field but the ones that say which investigation it is, with their
        event times moved to its own start.

        Args:
            run: The investigation, in `runs`.
            now: Current timestamp.

        Returns:
            True when the finish is registered; False without a generator or
            for a record without a start and a window.
        """
        started = _parse_instant(run.get("created_at"))
        window_start = _parse_instant(run.get("window_start"))
        window_end = _parse_instant(run.get("window_end"))
        if started is None or window_start is None or window_end is None:
            return False
        built = self._build_scheduled(window_start, window_end)
        if built is None:
            return False
        # A copy, so the payload this dataset was built from keeps its row.
        position = next(i for i, row in enumerate(self.runs) if row is run)
        run = dict(run)
        self.runs[position] = run
        results = built["finished"]
        investigation_id = str(run.get("investigation_id"))
        shift = started - (_parse_instant(results.get("created_at")) or started)
        due = started + dt.timedelta(
            seconds=float(results.get("elapsed_seconds") or 0.0)
        )
        if not self._keeps_schedule:
            # Held only as long as an investigation started here is.
            due = min(due, now + dt.timedelta(seconds=self.settle_seconds))
        events = []
        for event in results.get("events") or []:
            moment = _parse_instant(event.get("created_at"))
            moved = moment + shift if moment is not None else None
            if moved is not None and moved > due:
                continue
            events.append(
                {
                    **event,
                    "investigation_id": investigation_id,
                    "created_at": moved.isoformat() if moved else None,
                }
            )
        finish = {
            key: value
            for key, value in results.items()
            if key not in _IDENTITY_FIELDS
        }
        finish.update(
            events=events,
            finished_at=due.isoformat(),
            updated_at=due.isoformat(),
            elapsed_seconds=(due - started).total_seconds(),
        )
        entry = _Generated(
            due=due,
            finish=finish,
            sightings={
                **built,
                "occurrences": [
                    {**occurrence, "investigation_id": investigation_id}
                    for occurrence in built["occurrences"]
                ],
            },
            window=(window_start, window_end),
            row=run,
            starts_at=_find_latest_time(run),
            is_listed=True,
        )
        if entry.starts_at is not None and entry.starts_at > now:
            # Generated a few seconds ahead of its own start.
            self.runs.remove(run)
            entry.is_listed = False
        self._generated[investigation_id] = entry
        return True

    def _advance(self, moment: dt.datetime) -> None:
        """Lists and finishes the generated investigations up to a moment.

        In the order they finish, so an insight one of them creates is known
        to the next.

        Args:
            moment: The moment to advance to.
        """
        for entry in sorted(self._generated.values(), key=lambda e: e.due):
            if entry.due <= moment:
                self._finish_generated(entry)
            elif not entry.is_listed:
                try:
                    self._append_generated(entry, moment)
                except Exception as exc:
                    # The generator failed for an investigation that is not
                    # listed yet: it and the ones after it are dropped, the
                    # listed ones still end, and every route answers.
                    self._stop_keeping_schedule(exc)
                    self._generated = {
                        key: kept
                        for key, kept in self._generated.items()
                        if kept.is_listed
                    }
                    return

    def _append_generated(self, entry: _Generated, moment: dt.datetime) -> None:
        """Appends a generated investigation as running, once it has started.

        It appears when its start, its first event and its first progress
        have passed, so no row carries a time later than the clock.

        Args:
            entry: The investigation.
            moment: The moment to advance to.
        """
        # A start time without a row marks an investigation that failed
        # before any stage: it has no running row to build a second time.
        if entry.row is None and entry.starts_at is None:
            generator = self._read_generator()
            if generator is None:
                return
            running = generator.build_running_investigation(
                self._describe_for_generator(),
                window_start=entry.window[0],
                window_end=entry.window[1],
            )
            if str(running.get("status") or "").lower() not in IN_FLIGHT:
                # Failed before any stage: listed when it ends.
                entry.starts_at = entry.due
                return
            entry.row = running
            entry.starts_at = _find_latest_time(running)
        if (
            entry.row is not None
            and entry.starts_at is not None
            and entry.starts_at <= moment
        ):
            self.append_investigation(entry.row)
            entry.is_listed = True

    def _finish_generated(self, entry: _Generated) -> None:
        """Gives a generated investigation its results and what it saw.

        Args:
            entry: The investigation.
        """
        row = entry.row if entry.row is not None else {}
        investigation_id = str(
            row.get("investigation_id") or entry.finish.get("investigation_id")
        )
        self._generated.pop(investigation_id, None)
        row.update(entry.finish)
        if not entry.is_listed:
            self.append_investigation(row)
        self._store_sightings(entry.sightings)
        self._generated_finished += 1

    def _store_sightings(self, built: dict[str, Any]) -> None:
        """Stores what a generated investigation saw, when it finishes.

        Args:
            built: The occurrences, the insights created and the ids of the
                insights seen again, as the generator returns them.
        """
        occurrences = built["occurrences"]
        self.occurrences.extend(occurrences)
        self.insights[:0] = built["insights"]
        self._known_insight_ids.update(
            str(insight.get("insight_id")) for insight in built["insights"]
        )
        seen_at = {o["insight_id"]: o["created_at"] for o in occurrences}
        for insight_id in built["recurring_insight_ids"]:
            insight = self.get_insight(insight_id)
            # A dismissed or merged insight stays as the reader left it.
            if (
                insight is None
                or insight.get("dismissed_at")
                or insight.get("merged_into_insight_id")
            ):
                continue
            insight.update(
                {
                    "status": "RECURRING",
                    "updated_at": seen_at[insight_id],
                    "resolved_at": None,
                }
            )

    # --- insights ---------------------------------------------------------- #

    def get_insight(self, insight_id: str) -> dict[str, Any] | None:
        return next(
            (i for i in self.insights if i.get("insight_id") == insight_id),
            None,
        )

    def list_visible_insights(self) -> list[dict[str, Any]]:
        """Lists active insights, excluding dismissed and deduplicated entries.

        Returns:
            List of visible insight dictionaries.
        """
        return [
            i
            for i in self.insights
            if not i.get("dismissed_at") and not i.get("merged_into_insight_id")
        ]

    def resolve_owner_id(self, insight_id: str) -> str:
        """Resolves the canonical owner ID for deduplicated insight sightings.

        Args:
            insight_id: Sighting insight identifier.

        Returns:
            Canonical target insight ID if merged, otherwise the original ID.
        """
        insight = self.get_insight(insight_id)
        return str((insight or {}).get("merged_into_insight_id") or insight_id)

    def list_occurrences(self, insight_id: str) -> list[dict[str, Any]]:
        """Lists sighting occurrences belonging to an insight, ordered newest first.

        Args:
            insight_id: Canonical insight identifier.

        Returns:
            List of occurrence dictionaries sorted by created_at descending.
        """
        return sorted(
            (
                o
                for o in self.occurrences
                if self.resolve_owner_id(str(o.get("insight_id") or ""))
                == insight_id
            ),
            key=lambda o: o.get("created_at") or "",
            reverse=True,
        )

    def list_insight_ids_in_investigation(
        self, investigation_id: str
    ) -> set[str]:
        """Collects canonical insight IDs observed in a specific investigation.

        Args:
            investigation_id: Investigation identifier.

        Returns:
            Set of canonical insight ID strings.
        """
        return {
            self.resolve_owner_id(str(o.get("insight_id") or ""))
            for o in self.occurrences
            if o.get("investigation_id") == investigation_id
        }

    def list_root_causes(self, insight_id: str) -> list[dict[str, Any]]:
        """Return the newest root-cause record per sighting, newest first.

        Mirrors the reader's `QUALIFY ROW_NUMBER() OVER (PARTITION BY
        occurrence_id ORDER BY created_at DESC, root_cause_id) = 1`, so a
        fixture holding several records for one sighting yields what production
        serves rather than the full history.

        By owner, as `list_occurrences` is: a deduplication says the two insights
        are one defect, so the target answers with the duplicate's diagnoses
        beside its own and the duplicate answers with none.

        Args:
            insight_id: The ID of the insight.

        Returns:
            List of matching root-cause record dictionaries.
        """
        matching = [
            r
            for r in self.root_causes
            if self.resolve_owner_id(str(r.get("insight_id") or ""))
            == insight_id
        ]
        # Two stable passes reproduce the query's mixed-direction ordering:
        # created_at descending, root_cause_id ascending as the tie-break.
        ordered = sorted(
            matching, key=lambda r: str(r.get("root_cause_id") or "")
        )
        ordered.sort(key=lambda r: str(r.get("created_at") or ""), reverse=True)
        seen: set[str] = set()
        newest: list[dict[str, Any]] = []
        for record in ordered:
            occurrence_id = str(record.get("occurrence_id") or "")
            if occurrence_id in seen:
                continue
            seen.add(occurrence_id)
            newest.append(record)
        return newest

    def list_root_cause_context_ids(self, insight_id: str) -> list[str]:
        """Return distinct non-empty chat context IDs across matching root causes.

        Resolves ownership through `resolve_owner_id` so deduplicated insights
        contribute their root-cause chat links to the surviving target.

        Args:
            insight_id: The ID of the insight.

        Returns:
            Distinct non-empty `context_id` strings ordered newest first.
        """
        matching = [
            r
            for r in self.root_causes
            if self.resolve_owner_id(str(r.get("insight_id") or ""))
            == insight_id
        ]
        ordered = sorted(
            matching, key=lambda r: str(r.get("root_cause_id") or "")
        )
        ordered.sort(key=lambda r: str(r.get("created_at") or ""), reverse=True)
        return list(
            dict.fromkeys(
                str(r.get("context_id") or "").strip()
                for r in ordered
                if str(r.get("context_id") or "").strip()
            )
        )


# --------------------------------------------------------------------------- #
# Tool payloads                                                                #
# --------------------------------------------------------------------------- #
# One function per command route, each returning exactly what the agent-side
# tool returns.


def _list_investigations(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    names = [
        name.strip().lower()
        for name in str(args.get("status") or "").split(",")
        if name.strip()
    ]
    statuses = [] if names == ["all"] else names
    if any(name not in INVESTIGATION_STATUSES for name in statuses):
        return {
            "investigations": [],
            "error": (
                f"invalid status {args.get('status')!r}; expected one of: "
                f"{', '.join(INVESTIGATION_STATUSES)}."
            ),
        }
    page_size = _resolve_investigations_page_size(args.get("page_size"))
    offset = _resolve_page_offset(args, page_size)
    investigations, total = data.list_recent_investigation_page(
        statuses,
        page_size,
        offset,
        str(args.get("window_start") or ""),
        str(args.get("window_end") or ""),
    )
    next_offset = offset + len(investigations)
    return {
        "investigations": investigations,
        "total": total,
        "next_page_token": (
            _encode_page_token(next_offset) if next_offset < total else None
        ),
    }


def _list_run_trajectory_keys(
    data: Dataset, run: dict[str, Any]
) -> list[tuple[str, str]]:
    """Lists the sampled conversations of one investigation, with outcomes.

    The dataset stores the conversations that an occurrence lists. The other
    sampled conversations of an investigation exist only as its counters, so
    their IDs are derived from the investigation and their place in it: a
    reader gets the same list on every read, and every ID opens a
    conversation.

    Args:
        data: Active mock dataset.
        run: The investigation record.

    Returns:
        (trajectory ID, outcome) pairs: the conversations of an insight
        first, then the ones without an insight, then the ones that were not
        read; as many as the counters of the investigation say.
    """
    investigation_id = str(run.get("investigation_id") or "")
    counters = run.get("counters") or {}
    in_insight: list[str] = []
    for occurrence in data.occurrences:
        if occurrence.get(
            "investigation_id"
        ) == investigation_id and occurrence.get("insight_id"):
            for case_id in occurrence.get("trajectory_ids") or []:
                if case_id not in in_insight:
                    in_insight.append(case_id)
    ingested = int(counters.get("trajectories_ingested") or 0) + int(
        counters.get("trajectories_ingested_partial") or 0
    )
    not_ingested = int(counters.get("trajectories_ingested_failed") or 0)

    def derive_id(kind: str, index: int) -> str:
        digest = hashlib.sha1(
            f"{investigation_id}:{kind}:{index}".encode(),
            usedforsecurity=False,
        ).hexdigest()
        return f"case-{digest[:6]}"

    keys = [(case_id, "in_an_insight") for case_id in in_insight]
    keys += [
        (derive_id("read", index), "no_insight")
        for index in range(max(0, ingested - len(in_insight)))
    ]
    keys += [
        (derive_id("unread", index), "not_ingested")
        for index in range(not_ingested)
    ]
    return keys


def _list_investigation_trajectories(
    data: Dataset, args: dict[str, Any]
) -> dict[str, Any]:
    """Lists one page of sampled conversations, as
    `trajectory_tools.list_investigation_trajectories` does.

    Args:
        data: Active mock dataset.
        args: Command arguments with the optional `investigation_id`,
            `outcome`, `window_start`, `window_end` and `page_token`.

    Returns:
        Dictionary with "investigation_trajectories" (newest investigation
        first), the "total" of all matching conversations and the
        "next_page_token" (None on the last page), or an error dictionary
        for an outcome that does not exist.
    """
    outcome = str(args.get("outcome") or "").strip().lower()
    if outcome in ("", "all"):
        outcome = ""
    elif outcome not in TRAJECTORY_OUTCOMES:
        return {
            "error": (
                f"invalid outcome {args.get('outcome')!r}; expected one of: "
                f"{', '.join(TRAJECTORY_OUTCOMES)}."
            )
        }
    investigation_id = str(args.get("investigation_id") or "")
    window_start = str(args.get("window_start") or "")
    window_end = str(args.get("window_end") or "")
    runs = sorted(
        (
            run
            for run in data.runs
            if (
                not investigation_id
                or run.get("investigation_id") == investigation_id
            )
            and _is_within(run.get("created_at"), window_start, window_end)
        ),
        key=lambda run: (
            str(run.get("created_at") or ""),
            str(run.get("investigation_id") or ""),
        ),
        reverse=True,
    )
    offset = _decode_page_token(str(args.get("page_token") or ""))
    rows: list[dict[str, Any]] = []
    total = 0
    for run in runs:
        keys = [
            key
            for key in _list_run_trajectory_keys(data, run)
            if not outcome or key[1] == outcome
        ]
        # Only the rows of the page are built: a conversation is generated
        # to measure its sampling figures.
        first = max(0, offset - total)
        room = TRAJECTORIES_PAGE_SIZE - len(rows)
        for case_id, case_outcome in keys[first : first + max(0, room)]:
            run_id = str(run.get("investigation_id") or "")
            row = _build_mock_trajectory(
                run_id, case_id, _compute_record_index(run_id, case_id)
            )
            if case_outcome == "not_ingested":
                row["ingest_status"] = "not_ingested"
            else:
                row = _fit_sampling_signals(
                    row, _build_shown_conversation(data, case_id)
                )
            rows.append(
                {
                    **row,
                    "observed_agent_key": run.get("observed_agent_key"),
                    "created_at": run.get("created_at"),
                    "outcome": case_outcome,
                }
            )
        total += len(keys)
    next_offset = offset + len(rows)
    return {
        "investigation_trajectories": rows,
        "total": total,
        "next_page_token": (
            _encode_page_token(next_offset) if next_offset < total else None
        ),
    }


def _resolve_investigations_page_size(requested: Any) -> int:
    """Resolves the page size of the investigation list, as the agent does.

    Args:
        requested: Raw requested page size.

    Returns:
        `LIST_LIMIT` for a missing, unreadable or non-positive size, else the
        size, at most `MAX_INVESTIGATIONS_PAGE_SIZE`.
    """
    size = _parse_page_number(requested)
    if size <= 0:
        return LIST_LIMIT
    return min(size, MAX_INVESTIGATIONS_PAGE_SIZE)


def _get_daily_trends(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    ambient, error = _parse_trigger_class(str(args.get("trigger") or ""))
    if error:
        return {"days": [], "deployments": [], "error": error}
    window_start = str(args.get("window_start") or "")
    window_end = str(args.get("window_end") or "")
    return {
        "days": data.sum_counters_by_day(window_start, window_end, ambient),
        "deployments": (
            []
            if ambient is False
            else data.list_deployments(window_start, window_end)
        ),
    }


def _get_investigation_stats(
    data: Dataset, args: dict[str, Any]
) -> dict[str, Any]:
    window_start = str(args.get("window_start") or "")
    window_end = str(args.get("window_end") or "")
    ambient, error = _parse_trigger_class(str(args.get("trigger") or ""))
    if error:
        return {
            "stats": {},
            "window": {
                "start": window_start or None,
                "end": window_end or None,
                "covered_start": None,
                "covered_end": None,
            },
            "error": error,
        }
    stats, covered = data.sum_counters(window_start, window_end, ambient)
    return {
        "stats": stats,
        # Both the period asked for and the one the counted investigations
        # cover: they rarely match, and the second is what the figures are
        # really of.
        "window": {
            "start": window_start or None,
            "end": window_end or None,
            "covered_start": covered["start"],
            "covered_end": covered["end"],
        },
    }


def _show_alert(record: dict[str, Any]) -> dict[str, Any]:
    """Adds the alert an investigation raised, as `format_investigation` does.

    Computed when a record is served: the server changes the status and the
    counters of its records (a start, a finish, a cancel), and the alert
    follows from them.

    Args:
        record: An investigation record, or an error dictionary.

    Returns:
        A copy of the record with "alert" set to the reason and its count, or
        to None; an error dictionary as it is.
    """
    if "investigation_id" not in record:
        return record
    reason, count = alerts.resolve_alert(
        record.get("status"),
        record.get("counters") or {},
        str(record.get("trigger_type") or ""),
    )
    return {
        **record,
        "alert": {"reason": reason, "count": count} if reason else None,
    }


def _get_investigation(data: Dataset, investigation_id: str) -> dict[str, Any]:
    if not investigation_id:
        return {"error": "investigation_id is required"}
    run = data.get_stored_investigation(investigation_id)
    if run is None:
        return {
            "error": f"No investigation found with id {investigation_id!r}."
        }
    return run


def _cancel_investigation(
    data: Dataset, investigation_id: str
) -> dict[str, Any]:
    """Cancels an investigation that has not finished, as the agent's route does.

    Args:
        data: Active mock dataset.
        investigation_id: Identifier of the investigation to cancel.

    Returns:
        The cancelled investigation, or an error dictionary if it is unknown or
        finished.
    """
    if not investigation_id:
        return {"error": "investigation_id is required"}
    run = data.get_stored_investigation(investigation_id)
    if run is None:
        return {
            "error": f"No investigation found with id {investigation_id!r}."
        }
    status = str(run.get("status") or "").lower()
    if status in TERMINAL_STATUSES:
        return {
            "error": (
                f"investigation {investigation_id!r} has already finished as "
                f"{status}; there is nothing to cancel"
            )
        }
    data.cancel_settling(investigation_id)
    now = _read_request_clock().isoformat()
    cancelled_events = [
        *(run.get("events") or []),
        {
            "investigation_id": "",
            "created_at": now,
            "text": CANCELLED_EVENT_TEXT,
            "source": "cancel",
        },
    ]
    run.update(
        status="cancelled",
        finished_at=now,
        updated_at=now,
        events=cancelled_events,
        warnings=copy.deepcopy(cancelled_events),
    )
    return run


def _build_finished_run_fields(runs: list[dict[str, Any]]) -> dict[str, Any]:
    """Extracts fields and counters from the newest completed investigation.

    Args:
        runs: List of existing investigation dictionaries.

    Returns:
        Dictionary of completed fields to apply to a settled investigation.
    """
    results: dict[str, Any] = next(
        (
            r
            for r in reversed(runs)
            if str(r.get("status") or "").lower() == "done"
        ),
        {},
    )
    events = copy.deepcopy(results.get("events") or [])
    return {
        "status": "done",
        "error": None,
        "counters": copy.deepcopy(results.get("counters") or {}),
        "summary": copy.deepcopy(results.get("summary")),
        "events": events,
        "warnings": copy.deepcopy(events),
        "progress": None,
        "metrics_passed": results.get("metrics_passed"),
        "metrics_failed": results.get("metrics_failed"),
        "metrics_errored": results.get("metrics_errored"),
    }


@dataclasses.dataclass
class _Generated:
    """A generated investigation that has not finished yet."""

    due: dt.datetime
    """When it finishes."""

    finish: dict[str, Any]
    """The fields it has when it finishes."""

    sightings: dict[str, Any]
    """What it saw, stored when it finishes (`Dataset._store_sightings`)."""

    window: tuple[dt.datetime, dt.datetime]
    """Its window, which the generator builds it from."""

    row: dict[str, Any] | None = None
    """The investigation while it runs; None until it is built."""

    starts_at: dt.datetime | None = None
    """When it can be listed as running."""

    is_listed: bool = False
    """Whether `row` is in the list of investigations."""


_INSIGHT_COUNTERS = (
    "clusters_created",
    "insights_created",
    "insights_recurring",
)
"""The counters that count what an investigation stored about insights."""


def _find_latest_time(run: dict[str, Any]) -> dt.datetime | None:
    """Finds the latest time an investigation in flight carries.

    Args:
        run: The investigation.

    Returns:
        The latest of its start, its events and its progress, or None when
        it has no readable time.
    """
    progress = run.get("progress")
    stamps = [
        run.get("created_at"),
        *(event.get("created_at") for event in run.get("events") or []),
        progress.get("updated_at") if isinstance(progress, dict) else None,
    ]
    moments = [
        moment
        for stamp in stamps
        if (moment := _parse_instant(stamp)) is not None
    ]
    return max(moments, default=None)


_IDENTITY_FIELDS = frozenset(
    {
        "investigation_id",
        "created_at",
        "idempotency_key",
        "trigger_type",
        "window_start",
        "window_end",
    }
)
"""Fields that say which investigation a record is. Results generated for an
investigation that already exists replace every field but these."""


def _load_generator() -> Any:
    """Loads `mock_aqa_data`, the generator beside this file.

    Loaded when a dataset is built whose schedule is kept, and not at
    import: this server serves a dataset without it, and asks it only for the
    investigations of that schedule (`Dataset._keep_schedule`), so that those
    are built by the code that built the rest of the dataset. Loading takes
    seconds, which is why it happens before the first request.

    Returns:
        The generator module.
    """
    name = "mock_aqa_data"
    if name in sys.modules:
        return sys.modules[name]
    spec = importlib.util.spec_from_file_location(
        name, pathlib.Path(__file__).with_name(f"{name}.py")
    )
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load {name} beside {__file__}")
    module = importlib.util.module_from_spec(spec)
    # Registered before execution: a dataclass resolves its module by name.
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def _expand_cron_field(field: str, low: int, high: int) -> set[int] | None:
    """Expands one field of a cron expression into the values it names.

    Args:
        field: The field: ``*``, a number, a range ``a-b``, any of them with
            a step ``/n``, or several separated by commas.
        low: Smallest value of the field.
        high: Largest value of the field.

    Returns:
        The values, or None for a field this server cannot read.
    """
    values: set[int] = set()
    for part in field.split(","):
        base, _, step_text = part.partition("/")
        try:
            step = int(step_text) if step_text else 1
            if base == "*":
                start, end = low, high
            elif "-" in base:
                first, _, last = base.partition("-")
                start, end = int(first), int(last)
            else:
                start = int(base)
                end = high if step_text else start
        except ValueError:
            return None
        if step < 1 or not low <= start <= end <= high:
            return None
        values.update(range(start, end + 1, step))
    return values


def _compute_next_cron_fire(
    cron: str, after: dt.datetime
) -> dt.datetime | None:
    """Computes the first time a cron expression fires after an instant, in UTC.

    Reads the minute and the hour field. The generated schedules and a daily
    or hourly one a reader saves are of that form.

    Args:
        cron: A five-field cron expression.
        after: The instant.

    Returns:
        The first matching minute after the instant, or None for an
        expression that restricts the day or the month, or that this server
        cannot read.
    """
    fields = cron.split()
    if len(fields) != 5 or fields[2:] != ["*", "*", "*"]:
        return None
    minutes = _expand_cron_field(fields[0], 0, 59)
    hours = _expand_cron_field(fields[1], 0, 23)
    if not minutes or not hours:
        return None
    candidate = after.astimezone(dt.UTC).replace(second=0, microsecond=0)
    for _ in range(24 * 60 + 1):
        candidate += dt.timedelta(minutes=1)
        if candidate.hour in hours and candidate.minute in minutes:
            return candidate
    return None


def _read_utc_clock() -> dt.datetime:
    """Returns the current UTC time.

    The one place this server reads the clock, and a seam that tests can pin,
    so the look-back of an investigation started here, the schedule this
    server keeps and the range of the per-day figures cover a dataset
    generated for a fixed day.

    Returns:
        Current datetime in UTC.
    """
    return dt.datetime.now(tz=dt.UTC)


_REQUEST_CLOCK: contextvars.ContextVar[dt.datetime | None] = (
    contextvars.ContextVar("request_clock", default=None)
)
"""The time a request was received, set once per request by `build_app`."""


def _read_request_clock() -> dt.datetime:
    """Returns the time everything in one request is computed for.

    Returns:
        The time the request was received; outside a request, the clock.
    """
    return _REQUEST_CLOCK.get() or _read_utc_clock()


_INIT_WINDOW_LINE = re.compile(r"(- Window: )`[^`]*` → `[^`]*`")
_EVALUATED_CASES = re.compile(
    r"(evaluation:\*\* )\d+( trajectory\(s\) evaluated)"
)


def _build_lookback_run_fields(
    data: Dataset,
    window_start: dt.datetime,
    window_end: dt.datetime,
    investigation_id: str = "",
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """Builds the results of an on-demand investigation of a look-back window.

    An on-demand investigation reads conversations the automatic ones already
    read, so its results are derived from theirs:

    1. The window holds the conversations of the finished automatic
       investigations whose windows ended in it (`trajectories_scanned`), and
       their estimates for all of that traffic.
    2. It picks at most its budget of them. The picked ones are ingested,
       evaluated and judged in the proportions those investigations had, and
       the counters of the later stages are scaled to the size of the sample.
    3. Every insight it sees is one an automatic investigation saw there, so
       it creates none and all of them recur. As the agent stores what an
       investigation saw, it gets one occurrence per insight
       (`_build_lookback_occurrences`), so its counters and the list of its
       insights agree.
    4. The events keep the lines that state the window and the evaluated
       count, rewritten for this window; the others described another
       investigation's findings.

    Args:
        data: Active mock dataset.
        window_start: Start of the look-back window.
        window_end: End of the look-back window.
        investigation_id: The investigation the results are for.

    Returns:
        Tuple of (the completed fields to apply to the settled investigation,
        and the occurrences to store with it). With no finished automatic
        investigation in the window every counter is zero, and there is no
        occurrence.
    """
    template = _build_finished_run_fields(data.runs)
    read = [
        run
        for run in data.runs
        if str(run.get("status") or "").lower() == "done"
        and _matches_trigger_class(run.get("trigger_type"), True)
        and (ended := _parse_instant(run.get("window_end"))) is not None
        and window_start < ended <= window_end
    ]
    names = list(template["counters"]) or list(COUNTER_NAMES)
    sums = {
        name: sum(
            int((run.get("counters") or {}).get(name) or 0) for run in read
        )
        for name in names
    }

    def take(name: str) -> int:
        return sums.get(name, 0)

    budget = int((read[-1] if read else {}).get("budget_per_metric") or 0)
    scanned = take("trajectories_scanned")
    picked_before = (
        take("trajectories_ingested")
        + take("trajectories_ingested_partial")
        + take("trajectories_ingested_failed")
        + take("trajectories_unread")
    )
    sampled = min(scanned, budget) if budget else min(scanned, picked_before)
    of_sample = sampled / picked_before if picked_before else 0.0
    dropped = round(take("trajectories_ingested_failed") * of_sample)
    partial = round(take("trajectories_ingested_partial") * of_sample)
    evaluated = max(0, sampled - dropped)
    partial = min(partial, evaluated)
    judged_before = take("trajectories_evaluated")
    of_evaluated = evaluated / judged_before if judged_before else 0.0
    failed = min(
        evaluated, round(take("trajectories_eval_failed") * of_evaluated)
    )
    errored = min(
        evaluated - failed,
        round(take("trajectories_eval_errored") * of_evaluated),
    )
    occurrences = _build_lookback_occurrences(
        data,
        {str(run.get("investigation_id")) for run in read},
        of_evaluated,
        investigation_id=investigation_id,
        seen_at=window_end,
    )
    counters = {name: round(sums[name] * of_evaluated) for name in names}
    counters.update(
        {
            "trajectories_scanned": scanned,
            "trajectories_ingested": evaluated - partial,
            "trajectories_ingested_partial": partial,
            "trajectories_ingested_failed": dropped,
            "trajectories_unread": 0,
            "trajectories_evaluated": evaluated,
            "trajectories_eval_passed": evaluated - failed - errored,
            "trajectories_eval_failed": failed,
            "trajectories_eval_errored": errored,
            # Estimates describe all traffic of the window, whatever the size
            # of the sample.
            "estimated_trajectories_eval_passed": take(
                "estimated_trajectories_eval_passed"
            ),
            "estimated_trajectories_eval_failed": take(
                "estimated_trajectories_eval_failed"
            ),
            # New plus recurring is the clusters, as for every investigation.
            "insights_created": 0,
            "insights_recurring": len(occurrences),
            "clusters_created": len(occurrences),
        }
    )
    counters = {name: counters[name] for name in names}
    per_trajectory = _compute_metrics_per_trajectory(read[-1] if read else {})
    metrics = {
        "metrics_passed": counters.get("trajectories_eval_passed", 0)
        * per_trajectory,
        "metrics_failed": failed * per_trajectory,
        "metrics_errored": errored * per_trajectory,
    }
    summary = template["summary"]
    if isinstance(summary, dict):
        summary = {
            **summary,
            "window_start": window_start.isoformat(),
            "window_end": window_end.isoformat(),
            # No page is claimed for an investigation that evaluated nothing.
            "multi_turn_pages_evaluated": (
                max(1, evaluated // 25) if evaluated else 0
            ),
            **metrics,
        }
    window = f"`{window_start.isoformat()}` → `{window_end.isoformat()}`"
    events = []
    for event in template["events"]:
        text = str(event.get("text") or "")
        if not (
            _INIT_WINDOW_LINE.search(text) or _EVALUATED_CASES.search(text)
        ):
            continue
        text = _INIT_WINDOW_LINE.sub(lambda m: m.group(1) + window, text)
        text = _EVALUATED_CASES.sub(
            lambda m: f"{m.group(1)}{evaluated}{m.group(2)}", text
        )
        events.append({**event, "text": text})
    return {
        **template,
        "counters": counters,
        "summary": summary,
        "events": events,
        **metrics,
    }, occurrences


def _build_lookback_occurrences(
    data: Dataset,
    read_ids: set[str],
    of_evaluated: float,
    *,
    investigation_id: str,
    seen_at: dt.datetime,
) -> list[dict[str, Any]]:
    """Builds what an on-demand investigation saw of the insights of its window.

    One occurrence per insight the investigations it re-reads saw, for the
    insight that counts them (the target of a merged duplicate):

    1. Its conversations are the newest of those the read occurrences list,
       as many as the read count scaled to the size of its sample; an insight
       left with none was not in the sample and gets no occurrence.
    2. Its findings are scaled alike, and its examples are the stored ones of
       the conversations it lists.
    3. Its estimate for all traffic is the sum of the read ones: the window
       is the same traffic, whatever the size of the sample.

    Args:
        data: Active mock dataset.
        read_ids: Ids of the investigations whose windows it re-reads.
        of_evaluated: Its evaluated conversations as a share of theirs.
        investigation_id: The investigation the occurrences belong to.
        seen_at: When it saw them: the end of its window.

    Returns:
        The occurrences, shaped as the stored ones.
    """
    by_owner: dict[str, list[dict[str, Any]]] = {}
    for occurrence in sorted(
        data.occurrences,
        key=lambda o: str(o.get("created_at") or ""),
        reverse=True,
    ):
        if (
            occurrence.get("insight_id")
            and occurrence.get("investigation_id") in read_ids
        ):
            by_owner.setdefault(
                data.resolve_owner_id(str(occurrence["insight_id"])), []
            ).append(occurrence)
    created_at = seen_at.astimezone(dt.UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    built: list[dict[str, Any]] = []
    for owner_id, seen in by_owner.items():
        listed = list(
            dict.fromkeys(
                str(t) for o in seen for t in o.get("trajectory_ids") or []
            )
        )
        counted = sum(int(o.get("trajectory_count") or 0) for o in seen)
        picked = listed[: round(counted * of_evaluated)]
        if not picked:
            continue
        newest = seen[0]
        # The same texts about the same conversation are one finding; the
        # stored turns are not compared, because their times differ.
        distinct: dict[tuple[str, str, str], dict[str, Any]] = {}
        for o in seen:
            for example in o.get("examples") or []:
                finding = example.get("finding") or {}
                conversation = str(
                    example.get("trajectory_id")
                    or finding.get("trajectory_id")
                    or ""
                )
                if conversation in picked:
                    distinct.setdefault(
                        (
                            conversation,
                            str(finding.get("expected_behavior") or ""),
                            str(finding.get("actual_behavior") or ""),
                        ),
                        example,
                    )
        examples = list(distinct.values())
        estimates = [
            float(o["estimated_trajectory_count"])
            for o in seen
            if o.get("estimated_trajectory_count") is not None
        ]
        token = hashlib.sha256(
            f"{investigation_id}:{owner_id}".encode()
        ).hexdigest()[:12]
        built.append(
            {
                **newest,
                "occurrence_id": f"occ-{token}",
                "insight_id": owner_id,
                "investigation_id": investigation_id,
                "created_at": created_at,
                "label": str(
                    (data.get_insight(owner_id) or {}).get("label")
                    or newest.get("label")
                    or ""
                ),
                "finding_count": max(
                    len(picked),
                    round(
                        sum(int(o.get("finding_count") or 0) for o in seen)
                        * of_evaluated
                    ),
                ),
                "trajectory_count": len(picked),
                "trajectory_ids": picked,
                "estimated_trajectory_count": (
                    sum(estimates) if estimates else None
                ),
                "examples": examples[:MAX_EXAMPLES],
            }
        )
    return built


def _compute_metrics_per_trajectory(run: dict[str, Any]) -> int:
    """Computes how many metrics judged each evaluated conversation of an investigation.

    Args:
        run: A finished investigation, or an empty dictionary.

    Returns:
        Its metric outcomes divided by its evaluated conversations, at least 1.
    """
    evaluated = int(
        (run.get("counters") or {}).get("trajectories_evaluated") or 0
    )
    outcomes = sum(
        int(run.get(key) or 0)
        for key in ("metrics_passed", "metrics_failed", "metrics_errored")
    )
    return max(1, round(outcomes / evaluated)) if evaluated else 1


def _schedule_investigation(data: Dataset) -> dict[str, Any]:
    """Schedules a new pending investigation modeled on the newest one.

    As the agent's `schedule_investigation` does for an investigation a
    person starts, its window is the whole look-back: `data_lookback_window`
    days of the configuration, up to now.

    Args:
        data: Active mock dataset.

    Returns:
        Newly created pending investigation dictionary, or error dictionary if
        empty.
    """
    if not data.runs:
        return {"error": "the dataset holds no runs to model a new one on."}
    now = _read_request_clock()
    template = copy.deepcopy(data.runs[-1])
    window_end = now
    window_start = window_end - dt.timedelta(
        days=int(
            data.config.get("data_lookback_window") or DEFAULT_LOOKBACK_DAYS
        )
    )
    run: dict[str, Any] = {
        **template,
        "investigation_id": uuid.uuid4().hex,
        "status": "pending",
        "trigger_type": MANUAL_TRIGGER_TYPE,
        "created_at": now.isoformat(),
        "updated_at": now.isoformat(),
        "window_start": window_start.isoformat(),
        "window_end": window_end.isoformat(),
        "finished_at": None,
        "elapsed_seconds": None,
        "error": None,
        "summary": None,
        "events": [],
        "warnings": [],
        "progress": None,
        "counters": dict.fromkeys(template.get("counters") or COUNTER_NAMES, 0),
        "metrics_passed": None,
        "metrics_failed": None,
        "metrics_errored": None,
        # Neither is set on an investigation a person starts.
        "idempotency_key": None,
        "due_at": None,
    }
    data.append_investigation(run)
    finished, occurrences = _build_lookback_run_fields(
        data, window_start, window_end, run["investigation_id"]
    )
    data.finish_investigation_later(
        run["investigation_id"], finished, occurrences
    )
    return run


def _get_source_snapshot(data: Dataset) -> dict[str, Any]:
    """Retrieves the source manifest summary for the observed agent.

    Args:
        data: Active mock dataset.

    Returns:
        Source snapshot dictionary with manifest URI, or unavailable status.
    """
    if data.source is None:
        return {
            "available": False,
            "reason": (
                f"No complete source snapshot has been published to "
                f"gs://{MOCK_SOURCE_BUCKET} yet. Publishing runs at deploy time, "
                "so deploy the observed agent to fill it."
            ),
        }
    revision = str(data.source.get("revision") or "")
    return {
        **data.source,
        "uri": f"gs://{MOCK_SOURCE_BUCKET}/{revision}/manifest.json",
    }


def _get_trajectory_bundle(
    data: Dataset, args: dict[str, Any]
) -> dict[str, Any]:
    """Retrieves a trajectory bundle with its linked investigation trajectory.

    Args:
        data: Active mock dataset.
        args: Command arguments containing `trajectory_id` and optional
            `investigation_id` and `include_findings`.

    Returns:
        Dictionary mapping "trajectory_bundle" to the bundle, or an error
        dictionary. The bundle carries "findings" only when
        `include_findings` is true.
    """
    trajectory_id = str(args.get("trajectory_id") or "")
    if not trajectory_id:
        return {"error": "trajectory_id is required"}
    investigation_id = str(args.get("investigation_id") or "")
    if trajectory_id == ATIF_TRAJECTORY_ID:
        bundle = _build_atif_bundle()
    else:
        bundle = _build_shown_conversation(data, trajectory_id)
        _move_into_window(data, bundle, investigation_id)
    if investigation_id:
        bundle["trajectory"] = _fit_sampling_signals(
            _build_mock_trajectory(
                investigation_id,
                trajectory_id,
                _compute_record_index(investigation_id, trajectory_id),
            ),
            bundle,
        )
    bundle.pop("_measured", None)
    if args.get("include_findings") is True:
        bundle["findings"] = _list_trajectory_findings(data, trajectory_id)
    return {"trajectory_bundle": bundle}


def _list_trajectory_findings(
    data: Dataset, trajectory_id: str
) -> list[dict[str, Any]]:
    """Lists the stored findings about a conversation, as
    `TrajectoryReader.list_trajectory_findings` does.

    Args:
        data: Active mock dataset.
        trajectory_id: Target trajectory ID.

    Returns:
        For each occurrence that lists the conversation and names an insight,
        newest first and then by occurrence ID: one finding per example it
        kept of the conversation, or one without words when it kept none.
        Each names the insight the occurrence counts for, the target of a
        merged duplicate.
    """
    listing = [
        o
        for o in data.occurrences
        if o.get("insight_id")
        and trajectory_id in (o.get("trajectory_ids") or [])
    ]
    listing.sort(key=lambda o: str(o.get("occurrence_id") or ""))
    listing.sort(key=lambda o: str(o.get("created_at") or ""), reverse=True)
    findings: list[dict[str, Any]] = []
    for occurrence in listing[:TRAJECTORY_FINDINGS_OCCURRENCES]:
        owner_id = data.resolve_owner_id(str(occurrence["insight_id"]))
        fields = {
            "insight_id": owner_id,
            "insight_label": str(
                (data.get_insight(owner_id) or {}).get("label") or ""
            ),
            "occurrence_id": str(occurrence.get("occurrence_id") or ""),
            "investigation_id": str(occurrence.get("investigation_id") or ""),
            "created_at": occurrence.get("created_at"),
        }
        kept = [
            {
                **fields,
                "expected_behavior": finding.get("expected_behavior") or None,
                "actual_behavior": finding.get("actual_behavior") or None,
                "agent_id": finding.get("agent_id") or None,
            }
            for example in occurrence.get("examples") or []
            for finding in [example.get("finding") or {}]
            if (example.get("trajectory_id") or finding.get("trajectory_id"))
            == trajectory_id
        ]
        findings += kept or [
            {
                **fields,
                "expected_behavior": None,
                "actual_behavior": None,
                "agent_id": None,
            }
        ]
    return findings


def _compute_goal_version(text: str) -> str:
    """Computes a 12-character SHA-256 version hash for a goal text string.

    Args:
        text: Raw goal text.

    Returns:
        12-character hex version string.
    """
    return hashlib.sha256(text.strip().encode("utf-8")).hexdigest()[:12]


def _build_documents_uri(data: Dataset) -> str:
    """Builds where the agent's documents live in a real deployment.

    Args:
        data: The dataset, whose one attached agent the documents belong to.

    Returns:
        ``gs://<jobs bucket>/agents/<agent key>/``.
    """
    return f"gs://{MOCK_JOBS_BUCKET}/{AGENTS_PREFIX}{data.agent_key}/"


def _get_goal(data: Dataset) -> dict[str, Any]:
    return {
        "goal": data.goal or None,
        "available": True,
        "uri": f"{_build_documents_uri(data)}{GOAL_OBJECT}",
        "version": _compute_goal_version(data.goal) if data.goal else None,
    }


def _set_goal(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    """Replaces the active quality goal in the dataset.

    Every save is kept as the agent keeps it, so restoring from the Goals card
    works here too.

    Args:
        data: Active mock dataset.
        args: Command arguments containing the new `goal` string; empty
            removes the goal.

    Returns:
        Dictionary with updated goal text and version, or validation error.
    """
    goal = str(args.get("goal") or "").strip()
    if len(goal.encode("utf-8")) > GOAL_MAX_BYTES:
        return {"error": ERROR_GOAL_TOO_LONG}
    data.goal = goal
    if not goal:
        return {"goal": "", "version": None}
    _record_goal_save(data, goal, _read_request_clock().isoformat())
    return {"goal": goal, "version": _compute_goal_version(goal)}


def _record_goal_save(data: Dataset, goal: str, when: str) -> None:
    """Records one save: the version if it is new, and an activation.

    Args:
        data: Active mock dataset.
        goal: Stripped goal text.
        when: ISO 8601 time of the save.
    """
    version = _compute_goal_version(goal)
    data.goal_versions.setdefault(version, {"text": goal, "created_at": when})
    data.goal_activations.append((version, when))


def _list_goal_versions(data: Dataset) -> dict[str, Any]:
    """Lists the saved goal versions, most recently active first, as the agent does.

    Args:
        data: Active mock dataset.

    Returns:
        Dictionary with the versions, each marked active or not.
    """
    last_active: dict[str, tuple[int, str]] = {
        version: (position, when)
        for position, (version, when) in enumerate(data.goal_activations)
    }
    active = _compute_goal_version(data.goal) if data.goal else None
    ordered = sorted(
        data.goal_versions,
        key=lambda v: last_active.get(v, (-1, ""))[0],
        reverse=True,
    )
    return {
        "versions": [
            {
                "version": version,
                "text": data.goal_versions[version]["text"],
                "created_at": data.goal_versions[version]["created_at"],
                "last_activated_at": last_active.get(version, (-1, ""))[1],
                "active": version == active,
            }
            for version in ordered
        ],
        "available": True,
    }


def _list_memories(data: Dataset) -> dict[str, Any]:
    """Lists the memories, newest first, as the agent does.

    Args:
        data: Active mock dataset.

    Returns:
        Dictionary with memories list, storage URI, and availability flag.
    """
    ordered = sorted(
        data.memories,
        key=lambda x: (x.get("created_at") or "", x["id"]),
        reverse=True,
    )
    return {
        "memories": [
            {
                "id": x["id"],
                "text": x["text"],
                "source": x.get("source") or "",
                "created_at": x.get("created_at") or "",
            }
            for x in ordered
        ],
        "available": True,
        "uri": f"{_build_documents_uri(data)}{MEMORIES_PREFIX}",
    }


def _delete_memory(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    """Deletes a memory from the dataset by identifier.

    Args:
        data: Active mock dataset.
        args: Command arguments containing `memory_id`.

    Returns:
        Dictionary confirming deletion, or error message.
    """
    memory_id = str(args.get("memory_id") or "")
    if not memory_id:
        return {"error": "memory_id is required"}
    remaining = [x for x in data.memories if x["id"] != memory_id]
    if len(remaining) == len(data.memories):
        return {"error": f"No memory with id {memory_id!r}."}
    data.memories = remaining
    return {"deleted": True}


def _list_agents(data: Dataset) -> dict[str, Any]:
    """Lists the dataset's one attachment, as `agents/list` lists attachments.

    Args:
        data: Active mock dataset.

    Returns:
        Dictionary matching the `agents/list` response, with the dataset's
        agent as the default and investigated one.
    """
    return {
        "prefix": f"gs://{MOCK_JOBS_BUCKET}/{AGENTS_PREFIX}",
        "agents": [
            {
                "agent_key": data.agent_key,
                "agent_name": data.agent_key,
                "default": True,
                "observed_deployment_name": "",
                "observed_engine_id": "",
                "observed_project_id": "",
                "investigation_schedule": data.investigation_schedule,
                "scheduled_trigger_enabled": data.scheduled_trigger_enabled,
                "updated_at": data.agent_updated_at,
                "unapplied_fields": [],
                "update_trigger_enabled": False,
                "grants": [],
                "watched": True,
            }
        ],
        "default_agent": data.agent_key,
        "trigger_target": {},
    }


def _show_config(data: Dataset) -> dict[str, Any]:
    """Returns the configuration of the dataset's agent, matching `config`.

    Args:
        data: Active mock dataset.

    Returns:
        Dictionary matching the `config` response: the generated configuration
        including the attachment's key, ambient trigger status, and ongoing
        investigations.
    """
    now = _read_request_clock()
    in_flight = [
        r
        for r in reversed(data.runs)
        if _is_ongoing(r, _pick_clock(r, now, data.read_schedule_clock(now)))
    ]
    return {
        "config": {
            **data.config,
            "agent_key": data.agent_key,
            SELECTOR_FIELD: data.investigation_selector_sql,
        },
        "ambient": {
            "attached": True,
            "scheduled_trigger_enabled": data.scheduled_trigger_enabled,
            "investigation_schedule": data.investigation_schedule,
            "update_trigger_enabled": False,
            "observed_engine_id": "",
        },
        "ongoing_investigations": [
            _format_ongoing_investigation(r) for r in in_flight
        ],
        "starter_selector": _build_starter_selector(data.config),
    }


_STARTER_SELECTORS = {
    "big_query": (
        "SELECT session_id AS target_id\n"
        "FROM `{table}`\n"
        "WHERE timestamp BETWEEN @window_start AND @window_end\n"
        "  AND COALESCE(JSON_VALUE(attributes, '$.root_agent_name'), agent) = @agent_name\n"
        "  AND session_id IS NOT NULL\n"
        "GROUP BY session_id"
    ),
    "cloud_ops": (
        """SELECT JSON_VALUE(attributes, '$."gen_ai.conversation.id"') AS target_id\n"""
        "FROM `{table}`\n"
        "WHERE start_time BETWEEN @window_start AND @window_end\n"
        """  AND COALESCE(JSON_VALUE(attributes, '$."gen_ai.agent.name"'), """
        """JSON_VALUE(attributes, '$."gen_ai.workflow.name"')) = @agent_name\n"""
        """  AND JSON_VALUE(attributes, '$."gen_ai.conversation.id"') IS NOT NULL\n"""
        "GROUP BY target_id"
    ),
    "cloud_logging": (
        "SELECT conversation_id AS target_id\n"
        "FROM `{table}`\n"
        "WHERE timestamp BETWEEN @window_start AND @window_end\n"
        "  AND agent_name = @agent_name\n"
        "  AND conversation_id IS NOT NULL\n"
        "GROUP BY conversation_id"
    ),
}
"""A hand-copy of each fetcher's `STARTER_SELECTOR`, with ``{table}`` for the
selector table. `tools/test_mock_aqa.py` pins it against
`starter.build_starter_selector`."""


def _build_starter_selector(config: dict[str, Any]) -> str:
    """Builds the starter selector, as `starter.build_starter_selector` does.

    Args:
        config: The dataset's generated configuration.

    Returns:
        The selector that picks what random sampling picks; empty for
        ``atif_files``, which has no selector table, and for a dataset whose
        config names no source.
    """
    template = _STARTER_SELECTORS.get(
        str(config.get("telemetry_ingestion_source") or "")
    )
    if template is None:
        return ""
    project = config.get("observed_project_id") or config.get("project_id")
    return template.format(table=f"{project}.{_name_selector_table(config)}")


def _name_selector_table(config: dict[str, Any]) -> str:
    """Names the selector table, as `selector.resolve_selector_table_id` does.

    Args:
        config: The dataset's generated configuration.

    Returns:
        The ``dataset.table`` a selector may read.
    """
    table = (
        "completions_view"
        if config.get("telemetry_ingestion_source")
        == TelemetrySource.CLOUD_LOGGING
        else config.get("telemetry_table")
    )
    return f"{config.get('telemetry_dataset')}.{table}"


def _list_filled_settings(
    data: Dataset, submitted: dict[str, str]
) -> list[dict[str, str]]:
    """Lists the telemetry settings a check infers from the table.

    Args:
        data: Active mock dataset, whose config holds the stored settings.
        submitted: Telemetry fields submitted for the dry-run check; a field
            among them is the caller's choice and is not inferred.

    Returns:
        One `field`, `value` and `reason` per inferred setting, as the
        `filled` list of `agents/attach` carries them.
    """
    inferred = (
        ("telemetry_location", "US", "Detected from table metadata"),
        (
            "telemetry_ingestion_source",
            str(TelemetrySource.BIG_QUERY),
            "Matched table columns",
        ),
    )
    return [
        {
            "field": field,
            "value": str(data.config.get(field) or fallback),
            "reason": reason,
        }
        for field, fallback, reason in inferred
        if field not in submitted
    ]


def _attach_agent(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    """Changes schedule, selector, or telemetry fields of the dataset's attachment.

    Covers what the dashboard sends: an existing key, schedule fields, selector
    SQL, or telemetry table settings, plus dry-run access checks. The cron check
    is the field count only; the engine also refuses syntax beyond unix-cron and
    a cron that names no real date.

    Args:
        data: Active mock dataset.
        args: Command arguments with `agent_key`, `fields`, `dry_run`,
            `check_access`, and `fill_from_table`.

    Returns:
        The changes and whether they were stored, or an error envelope.
    """
    key = str(args.get("agent_key") or "")
    if key != data.agent_key:
        return {"error": f"No agent is attached as {key!r}."}
    fields = args.get("fields") or {}
    allowed_fields = {*SCHEDULE_FIELDS, SELECTOR_FIELD, *TELEMETRY_FIELDS}
    unknown = sorted(set(fields) - allowed_fields)
    if unknown:
        return {
            "error": "The mock changes only "
            f"{', '.join((*SCHEDULE_FIELDS, SELECTOR_FIELD, *TELEMETRY_FIELDS))}."
        }
    cron = fields.get("investigation_schedule", data.investigation_schedule)
    enabled = fields.get(
        "scheduled_trigger_enabled", data.scheduled_trigger_enabled
    )
    sql = fields.get(SELECTOR_FIELD, data.investigation_selector_sql)
    if not isinstance(cron, str) or len(cron.split()) != 5:
        return {
            "error": "investigation_schedule must be a five-field cron "
            f"expression in UTC that names a real date, got {cron!r}; the "
            f"default is {DEFAULT_INVESTIGATION_SCHEDULE!r}"
        }
    if not isinstance(enabled, bool):
        return {
            "error": f"scheduled_trigger_enabled must be bool, got {enabled!r}"
        }
    if not isinstance(sql, str):
        return {"error": f"{SELECTOR_FIELD} must be str, got {sql!r}"}
    telemetry_updates: dict[str, str] = {}
    for field in TELEMETRY_FIELDS:
        if field not in fields:
            continue
        value = fields[field]
        if not isinstance(value, str):
            return {"error": f"{field} must be str, got {value!r}"}
        telemetry_updates[field] = value.strip()
    prechecks = bool(args.get("dry_run") and args.get("check_access"))
    if sql and prechecks and (refusal := _find_selector_refusal(data, sql)):
        return {"error": f"Refusing to attach {key}: {refusal}"}
    change_pairs: list[tuple[str, Any, Any]] = [
        ("investigation_schedule", data.investigation_schedule, cron),
        (
            "scheduled_trigger_enabled",
            data.scheduled_trigger_enabled,
            enabled,
        ),
        (SELECTOR_FIELD, data.investigation_selector_sql, sql),
    ]
    for field in TELEMETRY_FIELDS:
        if field in telemetry_updates:
            change_pairs.append(
                (
                    field,
                    str(data.config.get(field) or ""),
                    telemetry_updates[field],
                )
            )
    changes = [
        {"field": field, "before": before, "after": after}
        for field, before, after in change_pairs
        if before != after
    ]
    result: dict[str, Any] = {
        "agent_key": key,
        "agent_name": key,
        "attached": True,
        "watched": True,
        "changes": changes,
        "written": False,
    }
    if prechecks:
        result["access"] = _build_mock_access_check(data, telemetry_updates)
    if prechecks and telemetry_updates:
        result["filled"] = (
            _list_filled_settings(data, telemetry_updates)
            if args.get("fill_from_table")
            else []
        )
    if not changes or args.get("dry_run"):
        return result
    # Up to date under the schedule as it was, then counted from now under
    # the one being saved.
    data.settle_due()
    if cron != data.investigation_schedule or (
        enabled and not data.scheduled_trigger_enabled
    ):
        # A new cron, or the schedule switched on again: the times that
        # passed meanwhile are not made up.
        data.investigation_schedule = cron
        data.restart_schedule()
    data.scheduled_trigger_enabled = enabled
    data.investigation_selector_sql = sql
    for field, value in telemetry_updates.items():
        data.config[field] = value
    data.agent_updated_at = _read_request_clock().isoformat()
    return {**result, "written": True, "updated_at": data.agent_updated_at}


def _build_mock_access_check(
    data: Dataset, overrides: dict[str, str] | None = None
) -> dict[str, Any]:
    """Builds an access-check report matching the engine's shape.

    Matches `access_check.check_access`: `atif_files` returns `prefix` and
    `document`; table sources return `table`, `schema`, `rows`, `payload`
    (skipped for `big_query`, passed for `cloud_logging`/`cloud_ops`), and
    `log_view` for `cloud_ops`. The three table checks name
    ``<project>.<telemetry_dataset>.<telemetry_table>`` for every table
    source. Every check passes, except that settings without a dataset or a
    table get the engine's answer: `table` is missing, and the checks that
    need the table or the agent's rows are skipped.

    Args:
        data: Active mock dataset, whose config holds the stored settings.
        overrides: Telemetry fields submitted for a dry-run check. A non-empty
            one replaces the stored setting, so the report names the table
            being checked; None checks the stored settings alone.

    Returns:
        Dictionary with `service_account` and `checks`.
    """
    config = {
        **data.config,
        **{field: value for field, value in (overrides or {}).items() if value},
    }
    source = str(
        config.get("telemetry_ingestion_source") or TelemetrySource.BIG_QUERY
    )
    project = (
        config.get("observed_project_id")
        or config.get("project_id")
        or MOCK_PROJECT
    )
    service_account = f"mock-aqa@{project}.iam.gserviceaccount.com"
    if source == TelemetrySource.ATIF_FILES:
        prefix = str(config.get("atif_uri") or f"gs://{project}-atif/")
        return {
            "service_account": service_account,
            "checks": [
                {
                    "name": "prefix",
                    "status": PASSED,
                    "target": prefix,
                    "detail": "ATIF root documents found in the window.",
                },
                {
                    "name": "document",
                    "status": PASSED,
                    "target": prefix,
                    "detail": "The document is an ATIF document AQuA reads.",
                },
            ],
        }
    # The telemetry table, which is not the selector table: `cloud_logging`
    # selects from a view, and the access check still reads the table.
    dataset = str(config.get("telemetry_dataset") or "")
    table_name = str(config.get("telemetry_table") or "")
    table = f"{project}.{dataset}.{table_name}"
    has_table = bool(dataset and table_name)
    checks: list[dict[str, Any]]
    if has_table:
        checks = [
            {
                "name": "table",
                "status": PASSED,
                "target": table,
                "detail": "Table metadata is readable.",
            },
            {
                "name": "schema",
                "status": PASSED,
                "target": table,
                "detail": "All required columns are present.",
            },
            {
                "name": "rows",
                "status": PASSED,
                "target": table,
                "detail": "Sessions found in the lookback window.",
            },
        ]
    else:
        checks = [
            {
                "name": "table",
                "status": MISSING,
                "target": table,
                "detail": "No telemetry dataset or table is set.",
            },
            *(
                {
                    "name": name,
                    "status": SKIPPED,
                    "target": table,
                    "detail": "Needs the table.",
                }
                for name in ("schema", "rows")
            ),
        ]
    if source in (TelemetrySource.CLOUD_LOGGING, TelemetrySource.CLOUD_OPS):
        stored_bucket = str(config.get("telemetry_payload_bucket") or "")
        if has_table:
            bucket = stored_bucket or f"{project}-payloads"
            checks.append(
                {
                    "name": PAYLOAD_CHECK_NAME,
                    "status": PASSED,
                    "target": f"gs://{bucket}/sample.json",
                    "detail": "The payload object is readable.",
                }
            )
        elif stored_bucket:
            # No rows to sample a reference from, so the bucket is tested.
            checks.append(
                {
                    "name": PAYLOAD_CHECK_NAME,
                    "status": PASSED,
                    "target": f"gs://{stored_bucket}",
                    "detail": (
                        "Needs the agent's rows. Objects in the bucket the "
                        "agent uploads to are readable."
                    ),
                }
            )
        else:
            checks.append(
                {
                    "name": PAYLOAD_CHECK_NAME,
                    "status": SKIPPED,
                    "target": "",
                    "detail": "Needs the agent's rows.",
                }
            )
    else:
        checks.append(
            {
                "name": PAYLOAD_CHECK_NAME,
                "status": SKIPPED,
                "target": "",
                "detail": (
                    "Ingestion reads this source's content from the table "
                    "itself, so no payload bucket needs to be readable."
                ),
            }
        )
    if source == TelemetrySource.CLOUD_OPS:
        checks.append(
            {
                "name": "log_view",
                "status": PASSED,
                "target": f"projects/{project}",
                "detail": "The log view is readable.",
            }
        )
    return {"service_account": service_account, "checks": checks}


def _find_selector_refusal(data: Dataset, sql: str) -> str:
    """Refuses a selector the way the engine's BigQuery precheck would.

    Stands in for the precheck with two text checks: the selector names
    `target_id`, and every table it reads is the selector table.

    Args:
        data: Active mock dataset, whose config names the selector table.
        sql: The selector to check.

    Returns:
        The refusal, worded as the engine words it, or an empty string.
    """
    if not re.search(r"\btarget_id\b", sql, re.IGNORECASE):
        return (
            f"{SELECTOR_FIELD} is refused (invalid_sql): The selector must "
            "project one column, target_id, the conversation's session id."
        )
    allowed = _name_selector_table(data.config)
    read = re.findall(r"\b(?:FROM|JOIN)\s+`?([\w.-]+)`?", sql, re.IGNORECASE)
    if read and all(t == allowed or t.endswith(f".{allowed}") for t in read):
        return ""
    return (
        f"{SELECTOR_FIELD} is refused (unauthorized_table): A selector must "
        f"read the selector table {allowed} by name and name no other table."
    )


def _get_ambient_health(
    data: Dataset, now: dt.datetime | None = None
) -> dict[str, Any]:
    """Decides the ambient loop's health verdict, as `investigations.health` does.

    Reads what the agent's health check reads: the newest page of
    investigations, and whether the schedule is on.

    Args:
        data: Active mock dataset.
        now: Reference timestamp; defaults to the current UTC time.

    Returns:
        Dictionary matching the health check response schema.
    """
    now = now or _read_request_clock()
    assessed = _assess_health(
        data.list_recent_investigations(),
        now=now,
        triggers_enabled=data.scheduled_trigger_enabled,
        schedule_now=data.read_schedule_clock(now),
    )
    last_run = assessed["last_investigation"]
    # Of the insights the list shows, as the agent's health check reads them:
    # its first page, without the dismissed and the merged ones.
    listed = _list_insights(data, {}).get("insights") or []
    open_findings = [i for i in listed if i.get("status") != "RESOLVED"]
    worst = max(
        open_findings,
        key=lambda i: int(i.get("trajectory_count") or 0),
        default=None,
    )
    return {
        "verdict": assessed["verdict"],
        "reason": assessed["reason"],
        # What the engine checks its ticks against: none while paused.
        "schedule": data.investigation_schedule
        if data.scheduled_trigger_enabled
        else None,
        "max_age_hours": assessed["max_age_hours"],
        "last_scheduled_finish": assessed["last_scheduled_finish"],
        "last_investigation": _format_last_investigation(last_run)
        if last_run
        else None,
        "ongoing_investigations": [
            _format_ongoing_investigation(r)
            for r in assessed["ongoing_investigations"]
        ],
        "open_findings": len(open_findings),
        "worst_finding": {
            "insight_id": str(worst.get("insight_id") or ""),
            "label": str(worst.get("label") or ""),
        }
        if worst
        else None,
    }


def _assess_health(
    investigations: list[dict[str, Any]],
    *,
    now: dt.datetime,
    triggers_enabled: bool,
    schedule_now: dt.datetime | None = None,
) -> dict[str, Any]:
    """Decides the verdict and its reason, as `investigations.health.assess` does.

    The five verdicts, in the order they are decided:

    1. ``failing``: the most recent finished investigation failed.
    2. ``disabled``: automatic triggers are off and nothing is ongoing.
    3. ``never``: nothing has ever finished.
    4. ``watching``, while an investigation is ongoing, or while too few
       scheduled investigations have finished to know their interval.
    5. ``overdue``: the newest finished scheduled investigation is older than
       `OVERDUE_FACTOR` times the median gap between them; else ``watching``.

    A cancelled investigation counts for no verdict, and one a person
    started on demand does not count as scheduled.

    Args:
        investigations: Investigation dictionaries, in any order.
        now: Reference timestamp.
        triggers_enabled: Whether the automatic triggers are on.
        schedule_now: The moment the scheduled investigations are judged
            for, when it is not `now` (`Dataset.read_schedule_clock`).

    Returns:
        ``verdict``, ``reason``, ``max_age_hours`` (None while lateness is not
        judged), ``last_scheduled_finish`` (of the newest finished scheduled
        investigation), ``last_investigation`` (the newest finished one, as
        stored) and ``ongoing_investigations`` (as stored, newest first).
    """
    schedule_now = schedule_now or now
    stamped = [
        (_parse_instant(run.get("finished_at")), run)
        for run in investigations
        if str(run.get("status") or "") != "cancelled"
    ]
    finished = [
        run
        for _, run in sorted(
            ((when, run) for when, run in stamped if when is not None),
            key=lambda pair: pair[0],
        )
    ]
    scheduled = [
        run
        for run in finished
        if run.get("trigger_type") not in NON_AMBIENT_TRIGGER_TYPES
    ]
    epoch = dt.datetime.min.replace(tzinfo=dt.UTC)
    ongoing = sorted(
        (
            run
            for run in investigations
            if _is_ongoing(run, _pick_clock(run, now, schedule_now))
        ),
        key=lambda run: (
            _parse_instant(
                run.get("created_at")
                or run.get("due_at")
                or run.get("window_end")
            )
            or epoch
        ),
        reverse=True,
    )
    in_flight: list[dict[str, Any]] = []
    queued: list[dict[str, Any]] = []
    for run in ongoing:
        if str(run.get("status") or "").lower() in IN_FLIGHT:
            in_flight.append(run)
        else:
            queued.append(run)

    expected_hours = _compute_expected_interval_hours(scheduled)
    max_age = expected_hours * OVERDUE_FACTOR if expected_hours else None
    last_scheduled_finish = (
        _parse_instant(scheduled[-1].get("finished_at")) if scheduled else None
    )
    common = {
        "max_age_hours": round(max_age, 1) if max_age else None,
        "last_scheduled_finish": last_scheduled_finish.isoformat()
        if last_scheduled_finish
        else None,
        "last_investigation": finished[-1] if finished else None,
        "ongoing_investigations": ongoing,
    }

    if finished and str(finished[-1].get("status") or "") == "failed":
        verdict, reason = FAILING, "The most recent investigation failed."
    elif not triggers_enabled and not ongoing:
        verdict, reason = DISABLED, "Automatic investigations are off."
    elif not finished:
        verdict = NEVER
        if in_flight:
            reason = (
                f"{_render_count(len(in_flight))} "
                f"{_render_verb(len(in_flight))} running, but none has "
                "finished yet."
            )
        elif queued:
            reason = (
                f"{_render_count(len(queued))} {_render_verb(len(queued))} "
                "scheduled, and none has finished yet."
            )
        else:
            reason = (
                "No investigation has ever finished. The scheduler may never "
                "have fired."
            )
    elif ongoing:
        verdict = WATCHING
        if in_flight and queued:
            reason = (
                f"{_render_count(len(in_flight))} running now, and "
                f"{len(queued)} scheduled."
            )
        elif in_flight:
            reason = f"{_render_count(len(in_flight))} running now."
        else:
            reason = f"{_render_count(len(queued))} scheduled to run."
    elif max_age is None or expected_hours is None:
        verdict, reason = (
            WATCHING,
            "Investigations are finishing. Too few scheduled investigations "
            "so far to know how often to expect them, so lateness is not "
            "being judged yet.",
        )
    else:
        age_hours = (
            (schedule_now - last_scheduled_finish).total_seconds() / 3600
            if last_scheduled_finish
            else None
        )
        if age_hours is not None and age_hours > max_age:
            verdict, reason = (
                OVERDUE,
                "The last scheduled investigation finished "
                f"{_render_duration(age_hours)} ago, and they usually arrive "
                f"every {_render_duration(expected_hours)}.",
            )
        else:
            verdict, reason = (
                WATCHING,
                "Scheduled investigations are arriving about every "
                f"{_render_duration(expected_hours)}.",
            )
    return {"verdict": verdict, "reason": reason, **common}


def _render_count(count: int) -> str:
    """Renders a number of investigations, as `investigations.health` words it.

    Args:
        count: How many investigations.

    Returns:
        ``1 investigation`` or ``N investigations``.
    """
    return f"{count} investigation{'' if count == 1 else 's'}"


def _render_duration(hours: float) -> str:
    """Renders a duration, as `investigations.health` words it.

    Args:
        hours: The duration in hours.

    Returns:
        ``15 min`` under one hour, else ``6h``.
    """
    minutes = round(hours * 60)
    if minutes < 60:
        return f"{max(minutes, 1)} min"
    return f"{hours:.0f}h"


def _render_verb(count: int) -> str:
    """Renders the verb "to be" for a number of investigations.

    Args:
        count: How many investigations.

    Returns:
        ``is`` for one, else ``are``.
    """
    return "is" if count == 1 else "are"


def _compute_expected_interval_hours(
    scheduled: list[dict[str, Any]],
) -> float | None:
    """Computes the usual interval between scheduled investigations in hours.

    The median, as `investigations.health` takes it, so that one outage does
    not change what counts as on time.

    Args:
        scheduled: Finished scheduled investigations, oldest first.

    Returns:
        The median positive gap between their finish times in hours, or None
        with fewer than `MIN_INTERVALS_FOR_OVERDUE` of them.
    """
    if len(scheduled) < MIN_INTERVALS_FOR_OVERDUE:
        return None
    stamps = [_parse_instant(run.get("finished_at")) for run in scheduled]
    gaps = [
        (later - earlier).total_seconds() / 3600
        for earlier, later in itertools.pairwise(stamps)
        if earlier and later
    ]
    positive = [gap for gap in gaps if gap > 0]
    return statistics.median(positive) if positive else None


def _format_ongoing_investigation(run: dict[str, Any]) -> dict[str, Any]:
    """Formats an active mock investigation into the ongoing summary shape.

    Args:
        run: Mock investigation dictionary.

    Returns:
        Summary dictionary matching `ongoing.format_ongoing_investigation`.
    """
    return {
        "investigation_id": str(run.get("investigation_id") or ""),
        "status": str(run.get("status") or ""),
        "trigger_type": str(run.get("trigger_type") or ""),
        "created_at": run.get("created_at"),
        "due_at": run.get("due_at"),
        "window_start": run.get("window_start"),
        "window_end": run.get("window_end"),
        "progress": run.get("progress"),
    }


def _pick_clock(
    run: dict[str, Any], now: dt.datetime, schedule_now: dt.datetime
) -> dt.datetime:
    """Picks the moment an investigation is judged for.

    Args:
        run: The investigation.
        now: Current timestamp.
        schedule_now: The moment the scheduled investigations are judged for.

    Returns:
        `now` for an investigation a person started, else `schedule_now`.
    """
    if run.get("trigger_type") in NON_AMBIENT_TRIGGER_TYPES:
        return now
    return schedule_now


def _is_ongoing(run: dict[str, Any], now: dt.datetime | None = None) -> bool:
    """Checks whether an investigation is in progress or waiting for its trigger.

    As `investigations.ongoing.is_ongoing_investigation` decides it: a pending
    or running investigation counts until `STALE_AFTER_SECONDS` after it last
    showed activity (its start, or its newest stage progress), and a scheduled
    one until `SCHEDULED_GRACE_SECONDS` past its due time. One without the
    timestamp counts, so an unreadable time never hides an active sweep.

    Args:
        run: Investigation dictionary containing status and timestamps.
        now: Reference timestamp; defaults to the current UTC time.

    Returns:
        True if the investigation is ongoing.
    """
    now = now or _read_request_clock()
    status = str(run.get("status") or "").lower()
    if status in IN_FLIGHT:
        active = _parse_instant(run.get("created_at") or run.get("window_end"))
        progress = run.get("progress")
        staged = (
            _parse_instant(progress.get("updated_at"))
            if isinstance(progress, dict)
            else None
        )
        if staged is not None:
            active = staged if active is None else max(active, staged)
        if active is None:
            return True
        return (now - active).total_seconds() <= STALE_AFTER_SECONDS
    if status == "scheduled":
        due = _parse_instant(run.get("due_at"))
        if due is None:
            return True
        return (now - due).total_seconds() <= SCHEDULED_GRACE_SECONDS
    return False


def _format_last_investigation(run: dict[str, Any]) -> dict[str, Any]:
    """Formats the newest finished investigation into the health check summary format.

    Args:
        run: Completed investigation dictionary.

    Returns:
        Formatted summary dictionary with trajectory counts, the sample's pass
        rate and the pass rate estimated for all traffic, as
        `investigations.health` formats it.
    """
    counters = run.get("counters") or {}
    evaluated = int(counters.get("trajectories_evaluated") or 0)
    passed = int(counters.get("trajectories_eval_passed") or 0)
    judged = passed + int(counters.get("trajectories_eval_failed") or 0)
    estimated_passed = int(
        counters.get("estimated_trajectories_eval_passed") or 0
    )
    estimated_judged = estimated_passed + int(
        counters.get("estimated_trajectories_eval_failed") or 0
    )
    return {
        "investigation_id": str(run.get("investigation_id") or ""),
        "finished_at": run.get("finished_at"),
        "status": str(run.get("status") or ""),
        "trigger_type": str(run.get("trigger_type") or ""),
        "trajectories": evaluated or None,
        "trajectories_judged": judged or None,
        "trajectories_passed": passed if judged else None,
        "trajectories_errored": (
            int(counters.get("trajectories_eval_errored") or 0)
            if evaluated
            else None
        ),
        "pass_rate": (passed / judged) if judged else None,
        "estimated_pass_rate": (
            estimated_passed / estimated_judged if estimated_judged else None
        ),
        "trajectories_scanned": (
            int(counters.get("trajectories_scanned") or 0)
            if evaluated
            else None
        ),
        "trajectories_with_risk_signals": (
            int(counters.get("trajectories_evaluated_with_risk_signals") or 0)
            if evaluated
            else None
        ),
    }


def _list_insights(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    # The parameters are checked in the order `insight_tools.list_insights`
    # checks them, so a request with two faults names the same one.
    status = str(args.get("status") or "").strip()
    wanted = "" if status.lower() in ("", "all") else status.upper()
    if wanted and wanted not in INSIGHT_STATUSES:
        return {
            "error": f"invalid status {status!r}; expected one of: "
            f"{', '.join(sorted(INSIGHT_STATUSES))}."
        }
    has_root_cause = str(args.get("has_root_cause") or "")
    diagnosed = has_root_cause.strip().lower()
    if diagnosed not in ("true", "false", ""):
        return {
            "error": f"invalid has_root_cause {has_root_cause!r}; expected "
            "'true', 'false', or ''."
        }
    order_by = str(args.get("order_by") or "").strip().lower() or "recent"
    if order_by not in INSIGHT_ORDERS:
        return {
            "error": f"invalid order_by {args.get('order_by')!r}; expected one of: "
            f"{', '.join(INSIGHT_ORDERS)}."
        }
    day = str(args.get("day") or "").strip()
    if day:
        if (
            not _DAY.fullmatch(day)
            or _extract_utc_day(f"{day}T00:00:00Z") != day
        ):
            return {
                "error": f"invalid day {day!r}; expected a UTC day as YYYY-MM-DD."
            }
        if wanted == "RECURRING":
            return {"error": "status RECURRING cannot be combined with a day."}
    daily_range, error = _parse_daily_range(args)
    if error:
        return {"error": error}
    investigation_id = str(args.get("investigation_id") or "").strip()
    page_size = _resolve_page_size(args.get("page_size"))
    offset = _resolve_page_offset(args, page_size)

    insights = data.list_visible_insights()
    if day:
        # As the reader filters: the insights found or resolved that UTC day,
        # the status naming which.
        insights = [
            i
            for i in insights
            if (
                wanted in ("", "NEW")
                and _extract_utc_day(i.get("created_at")) == day
            )
            or (
                wanted in ("", "RESOLVED")
                and _extract_utc_day(i.get("resolved_at")) == day
            )
        ]
    elif wanted:
        insights = [i for i in insights if i.get("status") == wanted]
    if investigation_id:
        in_run = data.list_insight_ids_in_investigation(investigation_id)
        insights = [i for i in insights if i.get("insight_id") in in_run]
    # Filter on has_root_cause matching list view indicators.
    if diagnosed in ("true", "false"):
        wanted_diagnosed = diagnosed == "true"
        # By owner, like the marker the filter has to agree with: an insight the
        # list shows as diagnosed is one this filter has to return.
        insights = [
            i
            for i in insights
            if bool(data.list_root_causes(str(i.get("insight_id") or "")))
            is wanted_diagnosed
        ]
    # As `_build_insight_filters` matches it: label contains, or id starts with.
    if needle := str(args.get("query") or "").strip().lower():
        insights = [
            i
            for i in insights
            if needle in str(i.get("label") or "").lower()
            or str(i.get("insight_id") or "").lower().startswith(needle)
        ]
    # On `updated_at` -- the last sighting -- as `_build_insight_filters` does.
    window_start = str(args.get("window_start") or "")
    window_end = str(args.get("window_end") or "")
    if window_start or window_end:
        insights = [
            i
            for i in insights
            if _is_within(i.get("updated_at"), window_start, window_end)
        ]

    # Ranked over everything that matched and only then sliced, as the ``ORDER
    # BY ... LIMIT`` does. A mock that paged an unranked list would hand the
    # dashboard a first page the deployment would never send.
    windows = _list_share_windows(data)
    views = _sort_insight_views(
        [
            _build_insight_view(data, i, investigation_id, windows)
            for i in insights
        ],
        order_by,
    )
    page = views[offset : offset + page_size]
    next_offset = offset + len(page)
    daily_totals = None
    if daily_range is not None:
        counted = _list_counted_investigations(data, daily_range)
        daily_totals = _build_daily_totals(args, daily_range, counted)
        page = [
            {**view, "daily": _list_insight_days(data, view, counted)}
            for view in page
        ]
    return {
        "insights": page,
        "total": len(views),
        "conversations": _count_affected_conversations(data, views),
        "next_page_token": (
            _encode_page_token(next_offset)
            if next_offset < len(views)
            else None
        ),
        "daily_totals": daily_totals,
    }


def _parse_daily_range(
    args: dict[str, Any],
) -> tuple[tuple[str, str, bool | None] | None, str | None]:
    """Parses the request for per-day figures, as `insight_tools` does.

    Args:
        args: Command arguments with optional `daily_days` and
            `daily_trigger`.

    Returns:
        A tuple of (range, error_message). The range is the first UTC day,
        the last one (today) and the trigger class, or None when
        `daily_days` is not positive; the trigger is then not read.
    """
    days = min(_parse_page_number(args.get("daily_days")), MAX_DAILY_DAYS)
    if days <= 0:
        return None, None
    ambient, error = _parse_trigger_class(
        str(args.get("daily_trigger") or ""), "daily_trigger"
    )
    if error:
        return None, error
    end_day = _read_request_clock().date()
    start_day = end_day - dt.timedelta(days=days - 1)
    return (start_day.isoformat(), end_day.isoformat(), ambient), None


def _list_counted_investigations(
    data: Dataset, daily_range: tuple[str, str, bool | None]
) -> dict[str, tuple[str, bool, int]]:
    """Lists the investigations the per-day figures of a range count.

    `reader.is_counted_investigation`: an investigation with a window end
    that passed or failed at least one conversation, of the asked trigger
    class.

    Args:
        data: Active mock dataset.
        daily_range: The first UTC day, the last one and the trigger class.

    Returns:
        For each such investigation whose window ended in the range: the UTC
        day of its window end, whether a share can be estimated from it
        (`_list_share_windows`), and its `trajectories_scanned`, keyed by id.
    """
    start_day, end_day, ambient = daily_range
    share = _list_share_windows(data)
    counted: dict[str, tuple[str, bool, int]] = {}
    for run in data.runs:
        counters = run.get("counters") or {}
        judged = int(counters.get("trajectories_eval_passed") or 0) + int(
            counters.get("trajectories_eval_failed") or 0
        )
        day = _extract_utc_day(run.get("window_end"))
        if (
            day is None
            or judged <= 0
            or not start_day <= day <= end_day
            or not _matches_trigger_class(run.get("trigger_type"), ambient)
        ):
            continue
        investigation_id = str(run.get("investigation_id"))
        counted[investigation_id] = (
            day,
            investigation_id in share,
            int(counters.get("trajectories_scanned") or 0),
        )
    return counted


def _build_daily_totals(
    args: dict[str, Any],
    daily_range: tuple[str, str, bool | None],
    counted: dict[str, tuple[str, bool, int]],
) -> dict[str, Any]:
    """Builds the ``daily_totals`` answer, as `InsightReader.list_daily_totals` counts it.

    Args:
        args: Command arguments, for the trigger class as the caller named it.
        daily_range: The first UTC day, the last one and the trigger class.
        counted: `_list_counted_investigations` of the range.

    Returns:
        The range, the trigger, and one entry per day with a counted
        investigation, oldest first.
    """
    days: dict[str, dict[str, Any]] = {}
    for day, is_share, scanned in counted.values():
        total = days.setdefault(
            day,
            {
                "day": day,
                "investigations": 0,
                "share_investigations": 0,
                "trajectories_scanned": 0,
            },
        )
        total["investigations"] += 1
        if is_share:
            total["share_investigations"] += 1
            total["trajectories_scanned"] += scanned
    return {
        "start_day": daily_range[0],
        "end_day": daily_range[1],
        "trigger": str(args.get("daily_trigger") or "").strip().lower(),
        "days": [days[day] for day in sorted(days)],
    }


def _list_insight_days(
    data: Dataset,
    view: dict[str, Any],
    counted: dict[str, tuple[str, bool, int]],
) -> list[dict[str, Any]]:
    """Lists an insight's days, as `InsightReader.get_insight_daily` counts them.

    Args:
        data: Active mock dataset.
        view: The insight's view.
        counted: `_list_counted_investigations` of the range.

    Returns:
        One entry per day a counted investigation saw the insight, oldest
        first.
    """
    days: dict[str, dict[str, Any]] = {}
    seen: dict[str, set[str]] = {}
    for occurrence in data.list_occurrences(str(view.get("insight_id") or "")):
        investigation_id = str(occurrence.get("investigation_id") or "")
        if investigation_id not in counted:
            continue
        day, is_share, _ = counted[investigation_id]
        point = days.setdefault(
            day,
            {
                "day": day,
                "trajectory_count": 0,
                "estimated_trajectory_count": None,
                "investigations": 0,
            },
        )
        point["trajectory_count"] += int(
            occurrence.get("trajectory_count") or 0
        )
        estimate = occurrence.get("estimated_trajectory_count")
        if is_share and estimate is not None:
            point["estimated_trajectory_count"] = (
                point["estimated_trajectory_count"] or 0.0
            ) + float(estimate)
        seen.setdefault(day, set()).add(investigation_id)
        point["investigations"] = len(seen[day])
    return [days[day] for day in sorted(days)]


def _count_affected_conversations(
    data: Dataset, views: list[dict[str, Any]]
) -> int:
    """Counts unique conversation trajectories across matched insight views.

    Args:
        data: Active mock dataset.
        views: List of matched insight view dictionaries.

    Returns:
        Count of distinct trajectory IDs.
    """
    seen: set[str] = set()
    for view in views:
        for occurrence in data.list_occurrences(
            str(view.get("insight_id") or "")
        ):
            seen.update(str(t) for t in occurrence.get("trajectory_ids") or [])
    return len(seen)


def _resolve_page_size(requested: Any) -> int:
    """Resolves and bounds the requested pagination page size.

    Args:
        requested: Requested page size value.

    Returns:
        Integer bounded between INSIGHTS_PAGE_SIZE and MAX_INSIGHTS_PAGE_SIZE.
    """
    size = _parse_page_number(requested)
    if size <= 0:
        return INSIGHTS_PAGE_SIZE
    return min(size, MAX_INSIGHTS_PAGE_SIZE)


def _parse_page_number(requested: Any) -> int:
    """Parses a 1-based page number, as the deployment's command route does.

    Args:
        requested: Requested page number value.

    Returns:
        The page number, or 0 when it is missing or unreadable.
    """
    if isinstance(requested, bool):
        return 0
    try:
        return int(requested or 0)
    except (TypeError, ValueError):
        return 0


def _sort_insight_views(
    views: list[dict[str, Any]], order_by: str
) -> list[dict[str, Any]]:
    """Sorts insight views by recent timestamp or impact with ID tie-breaking.

    Impact is each view's ``impact`` (`_compute_impact`).

    Args:
        views: List of insight view dictionaries.
        order_by: Sorting criterion ("recent" or "impact").

    Returns:
        Sorted list of insight view dictionaries.
    """
    if order_by == "impact":
        return sorted(
            views,
            key=lambda v: (
                -float(v.get("impact") or 0),
                str(v.get("insight_id") or ""),
            ),
        )
    ordered = sorted(views, key=lambda v: str(v.get("insight_id") or ""))
    ordered.sort(key=lambda v: str(v.get("updated_at") or ""), reverse=True)
    return ordered


def _list_share_windows(data: Dataset) -> dict[str, tuple[str, int]]:
    """Lists the investigations an insight's share is estimated from.

    `reader.is_share_investigation`: an investigation with estimates, a
    counted window, a window end and no selector. The selector is a custom
    investigation's own, or for any other the stored selector of its
    effective configuration.

    Args:
        data: Active mock dataset.

    Returns:
        Each such investigation's window end and `trajectories_scanned`,
        keyed by id.
    """
    windows: dict[str, tuple[str, int]] = {}
    for run in data.runs:
        counters = run.get("counters") or {}
        scanned = int(counters.get("trajectories_scanned") or 0)
        estimated_judged = int(
            counters.get("estimated_trajectories_eval_passed") or 0
        ) + int(counters.get("estimated_trajectories_eval_failed") or 0)
        overrides = run.get("custom_overrides") or {}
        # The review focus is stored under its storage name as well.
        is_custom = bool(
            overrides.get("selector_sql")
            or overrides.get("review_focus")
            or overrides.get("session_review_focus")
        )
        selector_sql = (
            overrides.get("selector_sql")
            if is_custom
            else (run.get("effective_config") or {}).get(
                "investigation_selector_sql"
            )
        )
        if (
            run.get("window_end")
            and estimated_judged > 0
            and scanned > 0
            and not selector_sql
        ):
            windows[str(run.get("investigation_id"))] = (
                str(run["window_end"]),
                scanned,
            )
    return windows


def _compute_estimated_share(
    owned: list[dict[str, Any]],
    windows: dict[str, tuple[str, int]],
    investigation_id: str,
) -> float | None:
    """Estimates an insight's share of all conversations, as
    `reader.compute_estimated_share` does.

    Args:
        owned: The insight's occurrences.
        windows: `_list_share_windows` of the dataset.
        investigation_id: When set, the share in that investigation alone.

    Returns:
        The share, from 0 to 1 unless overlapping occurrences push it
        higher, or None when no counted investigation saw it.
    """
    sighted = [
        o
        for o in owned
        if o.get("estimated_trajectory_count") is not None
        and o.get("investigation_id") in windows
        and investigation_id in ("", o.get("investigation_id"))
    ]
    if not sighted:
        return None
    ends = [windows[str(o["investigation_id"])][0] for o in sighted]
    first, last = min(ends), max(ends)
    window_total = sum(
        scanned
        for key, (end, scanned) in windows.items()
        if first <= end <= last and investigation_id in ("", key)
    )
    return (
        sum(float(o["estimated_trajectory_count"]) for o in sighted)
        / window_total
        if window_total
        else None
    )


def _compute_impact(owned: list[dict[str, Any]]) -> float:
    """Computes an insight's impact, as `reader.compute_impact` does.

    Args:
        owned: The insight's occurrences.

    Returns:
        Each occurrence's estimated trajectories, or its trajectory count
        where it has no estimate, summed.
    """
    return sum(
        float(
            o.get("trajectory_count") or 0
            if o.get("estimated_trajectory_count") is None
            else o["estimated_trajectory_count"]
        )
        for o in owned
    )


def _build_insight_view(
    data: Dataset,
    insight: dict[str, Any],
    investigation_id: str = "",
    windows: dict[str, tuple[str, int]] | None = None,
) -> dict[str, Any]:
    """Builds an insight view dictionary with aggregated occurrence metrics.

    Args:
        data: Active mock dataset.
        insight: Raw stored insight record.
        investigation_id: When set, the estimated share is that
            investigation's alone, and the view says what that investigation
            saw of the insight.
        windows: `_list_share_windows` of `data`; listed from it when None.

    Returns:
        Populated insight view dictionary.
    """
    insight_id = str(insight.get("insight_id") or "")
    owned = data.list_occurrences(insight_id)
    newest = owned[0] if owned else {}
    oldest = min(
        owned,
        key=lambda o: (
            str(o.get("created_at") or ""),
            str(o.get("occurrence_id") or ""),
        ),
        default=None,
    )
    estimates = [
        float(o["estimated_trajectory_count"])
        for o in owned
        if o.get("estimated_trajectory_count") is not None
    ]
    return {
        **insight,
        "occurrence_count": len(owned),
        "trajectory_count": sum(
            int(o.get("trajectory_count") or 0) for o in owned
        ),
        "estimated_trajectory_count": sum(estimates) if estimates else None,
        "impact": _compute_impact(owned),
        "estimated_share": _compute_estimated_share(
            owned,
            _list_share_windows(data) if windows is None else windows,
            investigation_id,
        ),
        "last_investigation_id": newest.get("investigation_id"),
        "last_investigation_at": newest.get("created_at"),
        "first_seen_at": _resolve_first_seen(data, oldest) if oldest else None,
        "first_investigation_id": (
            oldest.get("investigation_id") if oldest else None
        ),
        "in_investigation": (
            _build_sighting(
                [
                    o
                    for o in owned
                    if o.get("investigation_id") == investigation_id
                ]
            )
            if investigation_id
            else None
        ),
        "daily": None,
        "has_root_cause": bool(data.list_root_causes(insight_id)),
        "root_cause_context_ids": data.list_root_cause_context_ids(insight_id),
    }


def _resolve_first_seen(data: Dataset, oldest: dict[str, Any]) -> str | None:
    """Resolves when an insight was first seen, as the readers do.

    Args:
        data: Active mock dataset.
        oldest: The oldest occurrence the insight owns.

    Returns:
        The window end of the occurrence's investigation, whatever its trigger
        or status, or the occurrence's `created_at` when the investigation is
        not stored or has no window; in UTC, so its first ten characters are
        the UTC day.
    """
    run = data.get_stored_investigation(
        str(oldest.get("investigation_id") or "")
    )
    seen = _parse_instant((run or {}).get("window_end")) or _parse_instant(
        oldest.get("created_at")
    )
    return seen.astimezone(dt.UTC).isoformat() if seen else None


def _build_sighting(occurrences: list[dict[str, Any]]) -> dict[str, Any]:
    """Sums what one investigation saw of an insight, as the readers do.

    Args:
        occurrences: The occurrences the insight owns in the investigation.

    Returns:
        Their counts. Conversations are counted once each by ID, unless an
        occurrence counts conversations it lists no ID for, in which case the
        occurrences' counts are summed.
    """
    estimates = [
        float(o["estimated_trajectory_count"])
        for o in occurrences
        if o.get("estimated_trajectory_count") is not None
    ]
    has_unlisted = any(
        not o.get("trajectory_ids") and int(o.get("trajectory_count") or 0) > 0
        for o in occurrences
    )
    return {
        "occurrence_count": len(occurrences),
        "trajectory_count": (
            sum(int(o.get("trajectory_count") or 0) for o in occurrences)
            if has_unlisted
            else len(
                {
                    str(t)
                    for o in occurrences
                    for t in o.get("trajectory_ids") or []
                }
            )
        ),
        "finding_count": sum(
            int(o.get("finding_count") or 0) for o in occurrences
        ),
        "estimated_trajectory_count": sum(estimates) if estimates else None,
    }


def _count_unseen_insights(
    data: Dataset, args: dict[str, Any]
) -> dict[str, Any]:
    """Counts the insights an earlier investigation saw and a later one did
    not, as `insight_tools.count_unseen_insights` does.

    Args:
        data: Active mock dataset.
        args: Command arguments with "pairs": pairs of (investigation ID,
            earlier investigation ID).

    Returns:
        Dictionary with "unseen_insights": the count of each pair by its
        investigation ID. A pair that does not hold two IDs is left out, and
        so is every pair when "pairs" is not a list. {"error": ...} for more
        than `MAX_UNSEEN_PAIRS` pairs.
    """
    pairs = args.get("pairs")
    wanted = [
        (pair[0], pair[1])
        for pair in (pairs if isinstance(pairs, list) else [])
        if isinstance(pair, (list, tuple))
        and len(pair) == 2
        and all(isinstance(part, str) and part for part in pair)
    ]
    if len(wanted) > MAX_UNSEEN_PAIRS:
        return {
            "error": (
                f"too many pairs: {len(wanted)}; at most {MAX_UNSEEN_PAIRS}."
            )
        }
    visible = {
        str(insight.get("insight_id") or "")
        for insight in data.list_visible_insights()
    }
    seen: dict[str, set[str]] = {}

    def list_seen(investigation_id: str) -> set[str]:
        if investigation_id not in seen:
            seen[investigation_id] = (
                data.list_insight_ids_in_investigation(investigation_id)
                & visible
            )
        return seen[investigation_id]

    counts: dict[str, int] = {}
    for investigation_id, earlier_id in wanted:
        counts[investigation_id] = len(
            list_seen(earlier_id) - list_seen(investigation_id)
        )
    return {"unseen_insights": counts}


def _dismiss_insight(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    """Marks an insight as dismissed in the dataset.

    Args:
        data: Active mock dataset.
        args: Command arguments containing `insight_id`.

    Returns:
        Confirmation dictionary or error message.
    """
    insight_id = str(args.get("insight_id") or "")
    if not insight_id:
        return {"error": "insight_id is required"}
    insight = data.get_insight(insight_id)
    if insight is None:
        return {"error": f"No insight found with id {insight_id!r}."}
    insight.setdefault("dismissed_at", None)
    insight["dismissed_at"] = insight["dismissed_at"] or _format_utc_now_iso()
    return {"dismissed": True}


def _merge_insight(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    """Merges an insight into a target insight, updating references in the dataset.

    Args:
        data: Active mock dataset.
        args: Command arguments with `insight_id` and `target_insight_id`.

    Returns:
        Confirmation dictionary or error message.
    """
    insight_id = str(args.get("insight_id") or "")
    target_id = str(args.get("target_insight_id") or "")
    if not insight_id:
        return {"error": "insight_id is required"}
    if not target_id:
        return {"error": "target_insight_id is required"}
    if insight_id == target_id:
        return {"error": "an insight cannot be a duplicate of itself"}
    target = data.get_insight(target_id)
    refused = (
        data.get_insight(insight_id) is None
        or target is None
        or bool(target.get("merged_into_insight_id"))
    )
    if refused:
        return {
            "error": (
                f"Could not merge {insight_id!r} into {target_id!r}: "
                "one of them does not exist, or the target is itself a duplicate."
            )
        }
    now = _format_utc_now_iso()
    # The source and everything already pointing at it, which is the one
    # statement the deployment sends rather than a read followed by a write.
    for insight in data.insights:
        if insight.get("insight_id") == insight_id or (
            insight.get("merged_into_insight_id") == insight_id
        ):
            insight["merged_into_insight_id"] = target_id
            insight["merged_at"] = now
    return {"merged": True}


def _get_insight(data: Dataset, args: dict[str, Any]) -> dict[str, Any]:
    insight_id = str(args.get("insight_id") or "")
    if not insight_id:
        return {"error": "insight_id is required"}
    # Before the lookup, as `insight_tools.get_insight` refuses it.
    daily_range, error = _parse_daily_range(args)
    if error:
        return {"error": error}
    insight = data.get_insight(insight_id)
    if insight is None:
        return {"error": f"No insight found with id {insight_id!r}."}

    occurrences = data.list_occurrences(insight_id)
    if investigation_id := str(args.get("investigation_id") or ""):
        occurrences = [
            o
            for o in occurrences
            if o.get("investigation_id") == investigation_id
        ]
    offset = _decode_page_token(str(args.get("page_token") or ""))
    page = occurrences[offset : offset + OCCURRENCES_PAGE_SIZE]
    next_offset = offset + len(page)

    include_traces = bool(args.get("include_traces", True))
    resolve = args.get("include_trajectories")
    include_trajectories = include_traces if resolve is None else bool(resolve)
    include_edits = bool(args.get("include_edits", True))
    root_causes = data.list_root_causes(insight_id)
    view = _build_insight_view(data, insight)
    daily_totals = None
    if daily_range is not None:
        counted = _list_counted_investigations(data, daily_range)
        daily_totals = _build_daily_totals(args, daily_range, counted)
        view["daily"] = _list_insight_days(data, view, counted)
    return {
        # Not filtered the way the list is: a bookmarked link to a dismissed or
        # deduplicated insight still resolves, as `get_insight` does.
        "insight": view,
        "occurrences": [
            _format_occurrence(
                data,
                o,
                include_traces,
                include_trajectories,
                root_causes,
                include_edits,
            )
            for o in page
        ],
        # Return all insight root causes so diagnoses survive occurrence ID regeneration on retry.
        "root_causes": [
            _format_root_cause(r, include_edits) for r in root_causes
        ],
        "next_page_token": (
            _encode_page_token(next_offset)
            if next_offset < len(occurrences)
            else None
        ),
        "daily_totals": daily_totals,
    }


MOCK_PROJECT = "mock-aqa-project"
"""Project the generated console links point at, matching the rest of the mock."""

_TRACE_CONSOLE_BASE = "https://console.cloud.google.com/traces/list"


def _format_occurrence(
    data: Dataset,
    occurrence: dict[str, Any],
    include_traces: bool,
    include_trajectories: bool,
    root_causes: Iterable[dict[str, Any]] = (),
    include_edits: bool = True,
) -> dict[str, Any]:
    """Formats an occurrence dictionary for API responses.

    Strips the conversation turns stored finding examples carry when
    `include_traces` is False, resolves investigation trajectories, and
    attaches sighting-specific root-cause records.

    Args:
        data: Active mock dataset.
        occurrence: Raw occurrence record.
        include_traces: Whether to keep the conversation turns stored finding
            examples carry.
        include_trajectories: Whether to resolve investigation trajectories.
        root_causes: Root-cause records to filter and attach.
        include_edits: Whether to keep code diffs in attached records.

    Returns:
        Formatted occurrence view dictionary.
    """
    view = copy.deepcopy(occurrence)
    if not include_traces:
        for example in view.get("examples") or []:
            example["turns"] = []
    if include_trajectories:
        view["investigation_trajectories"] = [
            _fit_sampling_signals(
                _build_mock_trajectory(
                    occurrence.get("investigation_id") or "",
                    case_id,
                    _compute_record_index(
                        occurrence.get("investigation_id") or "", case_id
                    ),
                ),
                _build_shown_conversation(data, case_id),
            )
            for case_id in occurrence.get("trajectory_ids") or []
        ]
    view["root_causes"] = [
        _format_root_cause(record, include_edits)
        for record in root_causes
        if record.get("occurrence_id") == occurrence.get("occurrence_id")
    ]
    return view


def _format_root_cause(
    record: dict[str, Any], include_edits: bool
) -> dict[str, Any]:
    """Format a root-cause record for API responses.

    Args:
        record: Raw root-cause record.
        include_edits: Whether to retain 'before' and 'after' code snippets in edits.

    Returns:
        Formatted root-cause dictionary with 'edit_count' and optionally stripped diffs.
    """
    view = copy.deepcopy(record)
    edits = view.get("edits") or []
    view["edit_count"] = len(edits)
    if not include_edits:
        view["edits"] = [
            {
                key: value
                for key, value in edit.items()
                if key not in ("before", "after")
            }
            for edit in edits
        ]
    return view


def _compute_record_index(investigation_id: str, case_id: str) -> int:
    """Computes the number a conversation's sampling record is drawn from.

    From the investigation and the conversation alone, so every route gives
    one conversation of one investigation the same record, also when two
    occurrences list it.

    Args:
        investigation_id: Investigation identifier.
        case_id: Conversation trajectory identifier.

    Returns:
        A stable number from 0 to 11.
    """
    digest = hashlib.sha1(
        f"{investigation_id}:{case_id}".encode(), usedforsecurity=False
    ).hexdigest()
    return int(digest[:8], 16) % 12


def _build_mock_trajectory(
    investigation_id: str, case_id: str, index: int
) -> dict[str, Any]:
    """Builds a mock trajectory record with console links.

    Args:
        investigation_id: Investigation identifier.
        case_id: Conversation trajectory identifier.
        index: The number from `_compute_record_index` that the record's
            signals and trace link are drawn from.

    Returns:
        Dictionary matching the linked trajectory schema.
    """
    if case_id == ATIF_TRAJECTORY_ID:
        return {
            "investigation_id": investigation_id,
            "trajectory_id": case_id,
            "ingestion_source": TelemetrySource.ATIF_FILES,
            "source_trace_ids": [],
            "ingest_status": "partial",
            "console_url": "",
        }
    linkable = index % 3 != 2
    # `hashlib`, because the built-in `hash` of a string differs per process
    # and the trace link of a conversation must survive a restart.
    trace_ids = (
        [hashlib.sha256(f"trace:{case_id}:{index}".encode()).hexdigest()[:32]]
        if linkable
        else []
    )
    # Drawn here by the index; `_fit_sampling_signals` then keeps a failure
    # signal only where the returned turns hold a failed call, and measures
    # the other figures on those turns.
    costly = index % 4 == 2
    signals = {
        "has_error": index % 4 == 0,
        "has_abnormal_finish": False,
        "has_tool_reported_error": index % 4 == 3,
        "busy_turn_calls": 1 + index % 3,
        "total_tokens": 48_000 if costly else 6_000 + 500 * index,
        "slowest_turn_ms": 4_000 + 250 * index,
        "busy_turn_percentile": 0.3 + 0.2 * (index % 3),
        "cost_percentile": 0.95 if costly else 0.4,
        "latency_percentile": 0.5,
        "busy_turn_tail": 0.0,
        "cost_tail": 0.5 if costly else 0.0,
        "latency_tail": 0.0,
    }
    weight = (
        1
        + 4 * signals["has_error"]
        + signals["has_tool_reported_error"]
        + signals["cost_tail"]
    )
    return {
        "investigation_id": investigation_id,
        "trajectory_id": case_id,
        "ingestion_source": (
            TelemetrySource.CLOUD_LOGGING
            if linkable
            else TelemetrySource.BIG_QUERY
        ),
        "source_trace_ids": trace_ids,
        "ingest_status": "ingested",
        "sampling_weight": weight,
        "inclusion_probability": min(1.0, weight / 40),
        "sampling_signals": signals,
        "console_url": (
            f"{_TRACE_CONSOLE_BASE}?project={MOCK_PROJECT}&tid={trace_ids[0]}"
            if trace_ids
            else ""
        ),
    }


MAX_EXAMPLES = 10
"""Mirrors `insights.clustering.MAX_EXAMPLES`: the findings an occurrence
keeps with their words."""

TAIL_CUTOFF = 0.9
"""Mirrors `ingestion.sampling.TAIL_CUTOFF`: the percentile above which a
figure adds to the sampling weight."""


def _build_shown_conversation(data: Dataset, case_id: str) -> dict[str, Any]:
    """Builds a conversation as the server returns it, before it is dated.

    Args:
        data: Active mock dataset.
        case_id: The conversation.

    Returns:
        The bundle with the events its stored findings describe; the
        trajectory-file sample for its id.
    """
    if case_id == ATIF_TRAJECTORY_ID:
        return _build_atif_bundle()
    bundle = _build_conversation(case_id, data.anchor)
    _show_evidence(data, bundle)
    # Every conversation whose turns are returned is measured on them.
    bundle["_measured"] = bool(bundle.get("steps"))
    return bundle


def _rank(value: float, steps: tuple[tuple[float, float], ...]) -> float:
    """Ranks a figure against the other conversations of a window.

    Args:
        value: The figure.
        steps: (upper bound, percentile) pairs, by rising bound.

    Returns:
        The percentile of the first bound the figure does not exceed; 0.99
        above the last.
    """
    return next((rank for bound, rank in steps if value <= bound), 0.99)


def _fit_sampling_signals(
    trajectory: dict[str, Any], bundle: dict[str, Any]
) -> dict[str, Any]:
    """Makes the sampling figures of a conversation follow from its turns.

    `_build_mock_trajectory` draws the figures from `_compute_record_index`
    (a hash of the investigation and the conversation). A reader sees them
    beside the transcript
    ("picked because"), so for every conversation whose turns are returned
    they are measured on those turns:

    0. ``has_tool_reported_error``: a tool answered with an error in a
       returned turn; ``has_error`` is kept only where that is so.
    1. ``busy_turn_calls``: the most calls to one tool in one turn.
    2. ``slowest_turn_ms``: the longest turn, first event to last.
    3. ``total_tokens``: in proportion to what the turns hold.
    4. The percentiles rank those against a window of short conversations,
       so a long one ranks at the top; the tails, the weight and the
       inclusion probability follow from them as the agent computes them.

    A conversation whose turns are not returned and the trajectory-file
    sample keep their figures.

    Args:
        trajectory: The record `_build_mock_trajectory` built.
        bundle: The conversation, from `_build_shown_conversation`; its
            private mark is removed.

    Returns:
        The record, changed in place when the conversation is measured.
    """
    measured = bundle.pop("_measured", False)
    signals = trajectory.get("sampling_signals")
    if not measured or not signals:
        return trajectory
    busiest = 0
    slowest = 0.0
    failed = False
    for turn in bundle["steps"]:
        calls: dict[str, int] = {}
        for event in turn["events"]:
            for part in event["content"]["parts"]:
                answer = (part.get("function_response") or {}).get("response")
                failed = failed or (
                    isinstance(answer, dict) and "error" in answer
                )
                if "function_call" in part:
                    name = part["function_call"]["name"]
                    calls[name] = calls.get(name, 0) + 1
        busiest = max(busiest, *calls.values(), 0)
        first = _parse_instant(turn["events"][0]["event_time"])
        last = _parse_instant(turn["events"][-1]["event_time"])
        if first and last:
            slowest = max(slowest, (last - first).total_seconds())
    # A fixed share per event for the instructions sent with it, and the
    # text of its parts; not its times, which move with the investigation.
    parts = [
        part
        for turn in bundle["steps"]
        for event in turn["events"]
        for part in event["content"]["parts"]
    ]
    tokens = 400 * len(parts) + len(json.dumps(parts)) // 4
    signals.update(
        has_tool_reported_error=failed,
        has_error=bool(signals["has_error"]) and failed,
        busy_turn_calls=busiest,
        slowest_turn_ms=round(slowest * 1000),
        total_tokens=tokens,
        busy_turn_percentile=_rank(
            busiest, ((0, 0.1), (1, 0.3), (2, 0.5), (3, 0.7), (9, 0.92))
        ),
        cost_percentile=_rank(
            tokens, ((4_000, 0.4), (12_000, 0.7), (40_000, 0.95))
        ),
        latency_percentile=_rank(
            slowest, ((6, 0.5), (15, 0.7), (30, 0.92), (60, 0.96))
        ),
    )
    for name in ("busy_turn", "cost", "latency"):
        signals[f"{name}_tail"] = round(
            max(0.0, signals[f"{name}_percentile"] - TAIL_CUTOFF)
            / (1 - TAIL_CUTOFF),
            2,
        )
    weight = (
        1
        + 4 * signals["has_error"]
        + signals["has_tool_reported_error"]
        + signals["busy_turn_tail"]
        + signals["cost_tail"]
        + signals["latency_tail"]
    )
    trajectory["sampling_weight"] = weight
    trajectory["inclusion_probability"] = min(1.0, weight / 40)
    return trajectory


NOT_ARCHIVED = "not_archived"
"""The status of an id with no stored copy. `bundles.NOT_ARCHIVED` is the
agent's spelling, and `tools/test_mock_aqa.py` holds the two level."""

_TOOLS = (
    ("lookup_travel_policy", {"topic": "per-diem", "region": "EMEA"}),
    ("get_employee", {"employee_id": "E-4471"}),
    ("file_expense", {"category": "Airfare", "amount_eur": 412.9}),
)


ATIF_TRAJECTORY_ID = "run-42"
"""The one trajectory this server answers with an ATIF bundle: the design's
sample run, `checkout-fixer`. `tools/mock_aqa_data.py` hand-copies it into the
newest sweep's first sighting, so the demo reaches it from an insight."""

ATIF_FIXTURE_PATH = (
    pathlib.Path(__file__).resolve().parent.parent
    / "ui/web/src/app/lib/__fixtures__/atif-checkout-fixer.json"
)
"""The sample run's bundle and the bytes of its copies, built from its
producer files by the real ingestion path (`tools/mock_atif_fixture.py`) and
checked against it by `tools/test_mock_aqa.py`. This server imports no agent
code, so it reads the file."""


@functools.cache
def _load_atif_fixture() -> dict[str, Any]:
    """Reads the ATIF fixture, once.

    Returns:
        `{"trajectory_bundle", "attachment_bytes"}`; callers copy what they
        hand out.
    """
    return json.loads(ATIF_FIXTURE_PATH.read_text(encoding="utf-8"))


def _build_atif_bundle() -> dict[str, Any]:
    """Builds the ATIF bundle of the sample run, as `format_bundle` returns it.

    Returns:
        A copy of the fixture's bundle: `format`, the document under `atif`,
        `disabled_checks`, `attachments`, the producer's file fields, and
        `steps` empty, as the steps are inside the document.
    """
    return copy.deepcopy(_load_atif_fixture()["trajectory_bundle"])


def _get_trajectory_attachment(
    data: Dataset, args: dict[str, Any]
) -> dict[str, Any]:
    """Answers the attachment command as the engine's tool does.

    Args:
        data: The served dataset.
        args: `trajectory_id`, `sha256`, and the optional `location` and
            `include_bytes`.

    Returns:
        `{"attachment": {sha256, media_type, size_bytes, uri}}`, with
        `data_base64` when `include_bytes` is set; `{"error", "not_found":
        true}` for a digest the trajectory does not list.
    """
    del data
    trajectory_id = str(args.get("trajectory_id") or "")
    if not trajectory_id:
        return {"error": "trajectory_id is required"}
    sha256 = str(args.get("sha256") or "")
    location = str(args.get("location") or "")
    fixture = _load_atif_fixture()
    listed = (
        fixture["trajectory_bundle"]["attachments"]
        if trajectory_id == ATIF_TRAJECTORY_ID
        else []
    )
    matches = [
        entry
        for entry in listed
        if entry["sha256"] == sha256
        and (not location or entry["location"] == location)
    ]
    data_base64 = fixture["attachment_bytes"].get(sha256)
    if not matches or data_base64 is None:
        return {
            "error": "the trajectory lists no such attachment",
            "not_found": True,
        }
    entry = matches[0]
    attachment = {
        "sha256": entry["sha256"],
        "media_type": entry["media_type"],
        "size_bytes": entry["size_bytes"],
        "uri": entry["uri"],
    }
    if args.get("include_bytes"):
        attachment["data_base64"] = data_base64
    return {"attachment": attachment}


def _build_conversation(case_id: str, anchor: dt.datetime) -> dict[str, Any]:
    """Builds a mock trajectory bundle for a specific trajectory ID.

    Args:
        case_id: Unique conversation identifier.
        anchor: Reference timestamp anchoring event times.

    Returns:
        Dictionary matching the trajectory bundle schema.
    """
    rng = random.Random(f"conversation:{case_id}")  # noqa: S311 - seeded for deterministic mock data
    ordinal = int(
        hashlib.sha1(case_id.encode(), usedforsecurity=False).hexdigest()[:8],
        16,
    )
    started = anchor - dt.timedelta(hours=rng.uniform(1, 400))

    if ordinal % 7 == 0:
        return {
            "trajectory_id": case_id,
            "status": NOT_ARCHIVED,
            "step_count": 0,
            "steps_returned": 0,
            "steps": [],
            "agents": None,
            "recorded_at": None,
        }

    # Key on `ordinal` rather than `rng` so the remaining random draws for the
    # conversation stay unchanged whether or not it includes a receipt.
    receipt = (
        _build_receipt_part(case_id, started) if ordinal % 3 == 1 else None
    )
    # About one conversation in twelve is a long one, again by `ordinal`, and
    # drawn from a generator of its own, so every other conversation is what
    # it was.
    is_long = ordinal % LONG_CONVERSATION_EVERY == LONG_CONVERSATION_RESIDUE
    turns = (
        _build_long_conversation_turns(case_id, started, receipt=receipt)
        if is_long
        else _build_conversation_turns(rng, started, receipt=receipt)
    )
    expired = ordinal % 11 == 0
    return {
        "trajectory_id": case_id,
        # Mostly whole; every seventeenth copy came from lossy telemetry.
        "status": "partial" if ordinal % 17 == 0 else "ingested",
        "step_count": len(turns),
        "steps_returned": 0 if expired else len(turns),
        "steps": [] if expired else turns,
        "agents": {
            "travel_desk_agent": {
                "instruction": (
                    "Book travel and file expenses. Use your tools for anything "
                    "factual; never answer policy or prices from memory."
                ),
                "tools": [
                    *(name for name, _ in _TOOLS),
                    # A long conversation hands over to the sub-agents.
                    *(["transfer_to_agent"] if is_long else []),
                ],
            },
            **(copy.deepcopy(_SUB_AGENTS) if is_long else {}),
        },
        "recorded_at": started.isoformat(),
    }


LONG_CONVERSATION_EVERY = 13
"""One conversation in this many is a long one: about one in twelve, and a
number that shares no factor with the other rules decided by the ordinal (a
receipt every third, not archived every seventh, expired every eleventh,
partial every seventeenth), so a long one can be any of those."""

LONG_CONVERSATION_RESIDUE = 5
"""A conversation whose id's ordinal leaves this residue is a long one."""

ROOT_AGENT = "travel_desk_agent"

_SUB_AGENTS: dict[str, dict[str, Any]] = {
    "expense_agent": {
        "instruction": (
            "File expenses for the traveler. Use file_expense with a category "
            "from its accepted set, and say what the tool answered."
        ),
        "tools": ["file_expense", "transfer_to_agent"],
    },
    "policy_agent": {
        "instruction": (
            "Answer travel-policy questions from lookup_travel_policy, never "
            "from memory."
        ),
        "tools": ["lookup_travel_policy", "transfer_to_agent"],
    },
}
"""The sub-agents a long conversation is handed to, as the bundle's ``agents``
describes them."""

_POLICY_TOPICS = (
    ("per-diem", "EMEA", "EUR 62/day for EMEA, effective 2026-07-01"),
    ("lodging", "EMEA", "EUR 190/night in capital cities, EUR 150 elsewhere"),
    ("airfare", "APAC", "economy under 6 hours, premium economy above"),
    ("ground", "AMER", "ride share or taxi up to USD 80 per trip"),
    ("meals", "APAC", "JPY 9,000/day, receipts above JPY 3,000"),
)

_EXPENSES = (
    ("Airfare", 412.9, "the flight to Dublin"),
    ("Lodging", 380.0, "two nights at the conference hotel"),
    ("Meals", 46.5, "dinner with the client"),
    ("Ground", 38.0, "the taxi from the airport"),
    ("Meals", 18.2, "lunch on the travel day"),
    ("Ground", 12.4, "the train to the venue"),
)


def _build_long_conversation_turns(
    case_id: str,
    started: dt.datetime,
    *,
    receipt: dict[str, Any] | None = None,
) -> list[dict[str, Any]]:
    """Generates a long conversation: a trip planned and expensed over a day.

    What a reader of a conversation page has to be able to fold, in one
    conversation of 30 to 60 turns:

    1. Hand-overs: the root agent transfers a policy question to
       ``policy_agent`` and an expense to ``expense_agent``, each answers
       under its own name and hands back.
    2. One turn in which ``expense_agent`` files a batch of receipts, 10 to
       14 tool calls in a row.
    3. Several failed calls, with the error the tool returned.
    4. One tool answer of several kilobytes (the whole policy), and one very
       long message of the user.
    5. One pause of a few minutes and one of more than an hour between two
       turns. Times only move forward.

    Seeded by the id alone, so one id is always one conversation.

    Args:
        case_id: Unique conversation identifier.
        started: Conversation start timestamp.
        receipt: A `file_data` part the user attaches to the first expense
            request, or None.

    Returns:
        List of turn dictionaries, shaped as `_build_conversation_turns`
        shapes them.
    """
    rng = random.Random(f"long-conversation:{case_id}")  # noqa: S311 - seeded for deterministic mock data
    clock = started
    turns: list[dict[str, Any]] = []

    def build_event(author: str, *parts: dict[str, Any]) -> dict[str, Any]:
        nonlocal clock
        clock += dt.timedelta(seconds=rng.uniform(0.4, 3.0))
        return {
            "author": author,
            "content": {
                "role": "user" if author == "user" else "model",
                "parts": list(parts),
            },
            "event_time": clock.isoformat(),
        }

    def call(
        author: str, name: str, args: dict[str, Any], response: dict[str, Any]
    ) -> list[dict[str, Any]]:
        call_id = f"call-{rng.randrange(16**8):08x}"
        return [
            build_event(
                author,
                {"function_call": {"id": call_id, "name": name, "args": args}},
            ),
            build_event(
                author,
                {
                    "function_response": {
                        "id": call_id,
                        "name": name,
                        "response": response,
                    }
                },
            ),
        ]

    def hand_over(sender: str, receiver: str) -> list[dict[str, Any]]:
        return call(
            sender,
            "transfer_to_agent",
            {"agent_name": receiver},
            {"result": f"transferred to {receiver}"},
        )

    def add_turn(*events: dict[str, Any]) -> None:
        turns.append(
            {
                "turn_index": len(turns),
                "turn_id": f"t-{rng.randrange(16**6):06x}",
                "events": list(events),
            }
        )

    def ask_policy(*, fails: bool, whole: bool = False) -> None:
        topic, region, answer = rng.choice(_POLICY_TOPICS)
        if whole:
            response: dict[str, Any] = {"result": _render_whole_policy()}
        elif fails:
            response = {
                "error": "PERMISSION_DENIED: the policy table is not readable"
            }
        else:
            response = {"result": answer}
        add_turn(
            build_event(
                "user",
                {
                    "text": "Can you paste the whole travel policy, so I can "
                    "read it on the plane?"
                    if whole
                    else f"What is the {topic} rule for {region}?"
                },
            ),
            build_event(ROOT_AGENT, {"text": "The policy desk knows that."}),
            *hand_over(ROOT_AGENT, "policy_agent"),
            *call(
                "policy_agent",
                "lookup_travel_policy",
                {"topic": "all" if whole else topic, "region": region},
                response,
            ),
            build_event(
                "policy_agent",
                {
                    "text": "Here is the policy as the tool returned it."
                    if whole
                    else "I could not read the policy table just now. "
                    "Please ask again in a moment."
                    if fails
                    else f"The {topic} rule for {region}: {answer}."
                },
            ),
            *hand_over("policy_agent", ROOT_AGENT),
        )

    def file_one(*, fails: bool, with_receipt: bool = False) -> None:
        category, amount, what = rng.choice(_EXPENSES)
        request = {"text": f"Please expense {what}, {amount:.2f} euros."}
        add_turn(
            build_event("user", request, receipt)
            if with_receipt and receipt
            else build_event("user", request),
            *hand_over(ROOT_AGENT, "expense_agent"),
            *call(
                "expense_agent",
                "file_expense",
                {"category": category, "amount_eur": amount},
                {"error": "UNAVAILABLE: the expense system timed out"}
                if fails
                else {"result": f"filed as EXP-{rng.randrange(10**5):05d}"},
            ),
            build_event(
                "expense_agent",
                {
                    "text": "The expense system timed out, so this one is "
                    "not filed yet."
                    if fails
                    else f"Filed under {category}."
                },
            ),
            *hand_over("expense_agent", ROOT_AGENT),
        )

    def file_batch() -> None:
        count = rng.randint(10, 14)
        events = [
            build_event(
                "user",
                {
                    "text": f"I have {count} receipts from the trip in the "
                    "shared folder. File them all, please."
                },
            ),
            *hand_over(ROOT_AGENT, "expense_agent"),
        ]
        failed = 0
        for index in range(count):
            category, amount, _ = _EXPENSES[index % len(_EXPENSES)]
            fails = index in (3, count - 2)
            failed += fails
            events += call(
                "expense_agent",
                "file_expense",
                {
                    "category": category,
                    "amount_eur": round(amount + index * 1.5, 2),
                    "receipt": f"receipt-{index + 1:02d}.pdf",
                },
                {"error": "INVALID_ARGUMENT: the receipt is not readable"}
                if fails
                else {"result": f"filed as EXP-{rng.randrange(10**5):05d}"},
            )
        events += [
            build_event(
                "expense_agent",
                {
                    "text": f"Filed {count - failed} of {count}. "
                    f"{failed} receipts were not readable; please upload "
                    "them again."
                },
            ),
            *hand_over("expense_agent", ROOT_AGENT),
        ]
        add_turn(*events)

    def look_up_employee() -> None:
        add_turn(
            build_event("user", {"text": "Which travel grade am I, again?"}),
            *call(
                ROOT_AGENT,
                "get_employee",
                {"employee_id": "E-4471"},
                {"result": {"employee_id": "E-4471", "travel_grade": "B"}},
            ),
            build_event(ROOT_AGENT, {"text": "You are travel grade B."}),
        )

    def chat(question: str, answer: str) -> None:
        add_turn(
            build_event("user", {"text": question}),
            build_event(ROOT_AGENT, {"text": answer}),
        )

    total = rng.randint(30, 60)
    # Where the fixed parts go; the turns between them are drawn.
    batch_at, whole_at, essay_at = (
        total // 4,
        total // 2,
        total // 2 + 2,
    )
    short_pause_at, long_pause_at = total // 3, (2 * total) // 3
    chat(
        "Hi. I am planning next week's trip to Dublin and I will have a few "
        "questions and receipts.",
        "Happy to help. Ask away, and send the receipts when you have them.",
    )
    file_one(fails=False, with_receipt=True)
    while len(turns) < total:
        index = len(turns)
        if index == short_pause_at:
            clock += dt.timedelta(minutes=rng.uniform(4, 9))
        if index == long_pause_at:
            clock += dt.timedelta(hours=rng.uniform(1.5, 5))
        if index == batch_at:
            file_batch()
        elif index == whole_at:
            ask_policy(fails=False, whole=True)
        elif index == essay_at:
            chat(
                _render_long_user_message(),
                "Thank you for the detail. I noted the changed dates and "
                "the two hotels.",
            )
        else:
            kind = rng.choice(
                ("policy", "policy", "expense", "expense", "id", "chat")
            )
            fails = rng.random() < 0.15
            if kind == "policy":
                ask_policy(fails=fails)
            elif kind == "expense":
                file_one(fails=fails)
            elif kind == "id":
                look_up_employee()
            else:
                chat(
                    "Is that everything you need from me for now?",
                    "Yes. I will tell you if a receipt is missing.",
                )
    return turns


def _render_whole_policy() -> str:
    """Renders the text of the whole travel policy, several kilobytes of it.

    Returns:
        The policy, one numbered section per topic and region.
    """
    sections = [
        f"Section {number}. {topic.title()} in {region}: {answer}. "
        "Exceptions need the approval of the cost-center owner before the "
        "trip, in writing, and are reviewed each quarter. Receipts are "
        "required for every amount, itemized where the vendor provides it, "
        "and are kept for seven years."
        for number, (topic, region, answer) in enumerate(
            _POLICY_TOPICS * 4, start=1
        )
    ]
    return "Travel policy, effective 2026-07-01.\n\n" + "\n\n".join(sections)


def _render_long_user_message() -> str:
    """Renders a very long message of the user, about three kilobytes.

    Returns:
        One paragraph per day of a changed itinerary.
    """
    days = (
        "Monday",
        "Tuesday",
        "Wednesday",
        "Thursday",
        "Friday",
        "Saturday",
        "Sunday",
    )
    return (
        "Before I forget, the plan changed, so here is all of it again. "
        + " ".join(
            f"On {day} I am at the client site from nine until about six, "
            "then dinner with the account team, which the client pays for, "
            "so no receipt from me; the hotel is the one near the river for "
            "the first three nights and the airport hotel after that, and I "
            "will take the train rather than a car unless it rains, in which "
            "case there will be a taxi receipt for that day as well."
            for day in days
        )
        + " Please keep all of this in mind when you file things."
    )


def _list_stored_findings(
    data: Dataset, trajectory_id: str
) -> list[tuple[str, dict[str, Any]]]:
    """Lists the stored findings a conversation is evidence of.

    Args:
        data: Active mock dataset.
        trajectory_id: The conversation.

    Returns:
        For each finding an occurrence kept of the conversation: the insight
        the occurrence names and the example, oldest occurrence first.
    """
    listing = [
        occurrence
        for occurrence in data.occurrences
        if occurrence.get("insight_id")
        and trajectory_id in (occurrence.get("trajectory_ids") or [])
    ]
    listing.sort(key=lambda o: str(o.get("occurrence_id") or ""))
    listing.sort(key=lambda o: str(o.get("created_at") or ""))
    found: list[tuple[str, dict[str, Any]]] = []
    for occurrence in listing:
        for example in occurrence.get("examples") or []:
            finding = example.get("finding") or {}
            if (
                example.get("trajectory_id") or finding.get("trajectory_id")
            ) == trajectory_id:
                found.append((str(occurrence["insight_id"]), example))
    return found


def _fill_value(template: Any, value: str) -> Any:
    """Replaces ``{value}`` in the strings of a script's arguments.

    Args:
        template: A string, or a dictionary or list holding strings.
        value: The value a finding quotes.

    Returns:
        A copy with the placeholder replaced.
    """
    if isinstance(template, str):
        return template.replace("{value}", value)
    if isinstance(template, dict):
        return {key: _fill_value(item, value) for key, item in template.items()}
    if isinstance(template, list):
        return [_fill_value(item, value) for item in template]
    return template


def _build_evidence_turns(
    data: Dataset, trajectory_id: str, started: dt.datetime, first_index: int
) -> tuple[list[dict[str, Any]], dict[str, set[str]]]:
    """Builds the turns a conversation's stored findings describe.

    A conversation that is evidence of an insight has to show what its
    findings say. The generator scripts that event for each seeded insight
    and each request it can draw (`Dataset.evidence`): the user's request,
    the hand-over, the tool calls with their answers and the agent's reply.
    Several findings can be wordings of one event, so one event is built
    for each distinct insight, request and quoted value; two findings that
    quote different values are two events. A finding without a script
    leaves the others as they are.

    Args:
        data: Active mock dataset.
        trajectory_id: The conversation.
        started: The time before the first event.
        first_index: The index of the first turn built.

    Returns:
        Tuple of (the turns, and the tools each agent calls in them, by
        agent). No turn when no finding of the conversation has a script.
    """
    clock = started
    turns: list[dict[str, Any]] = []
    tools: dict[str, set[str]] = {}
    token = hashlib.sha256(f"evidence:{trajectory_id}".encode()).hexdigest()
    calls = 0
    shown: set[tuple[str, str, str]] = set()

    def build_event(author: str, *parts: dict[str, Any]) -> dict[str, Any]:
        nonlocal clock
        clock += dt.timedelta(seconds=2)
        return {
            "author": author,
            "content": {
                "role": "user" if author == "user" else "model",
                "parts": list(parts),
            },
            "event_time": clock.isoformat(),
        }

    def call(
        author: str, name: str, args: dict[str, Any], response: Any
    ) -> list[dict[str, Any]]:
        nonlocal calls
        calls += 1
        tools.setdefault(author, set()).add(name)
        call_id = f"call-{token[:6]}{calls:02d}"
        return [
            build_event(
                author,
                {"function_call": {"id": call_id, "name": name, "args": args}},
            ),
            build_event(
                author,
                {
                    "function_response": {
                        "id": call_id,
                        "name": name,
                        "response": response,
                    }
                },
            ),
        ]

    for insight_id, example in _list_stored_findings(data, trajectory_id):
        spec = data.evidence.get(insight_id) or {}
        scripts = spec.get("scripts") or {}
        if not scripts:
            continue
        finding = example.get("finding") or {}
        prompt = next(
            (
                part["text"]
                for turn in example.get("turns") or []
                for event in turn.get("events") or []
                if event.get("author") == "user"
                for part in (event.get("content") or {}).get("parts") or []
                if part.get("text")
            ),
            "",
        )
        script = scripts.get(prompt) or next(iter(scripts.values()))
        quoted = spec.get("value") or {}
        match = (
            re.search(
                str(quoted["pattern"]),
                str(finding.get("actual_behavior") or ""),
            )
            if quoted
            else None
        )
        value = match.group(1) if match else str(quoted.get("default") or "")
        if (insight_id, prompt, value) in shown:
            continue
        shown.add((insight_id, prompt, value))
        for steps in script:
            events: list[dict[str, Any]] = []
            for step in steps:
                agent = str(step.get("agent") or ROOT_AGENT)
                if "user" in step:
                    events.append(
                        build_event(
                            "user",
                            {"text": step["user"]},
                            *(
                                [_build_receipt_part(trajectory_id, clock)]
                                if step.get("receipt")
                                else []
                            ),
                        )
                    )
                elif "say" in step:
                    events.append(build_event(agent, {"text": step["say"]}))
                elif "transfer" in step:
                    receiver = str(step["transfer"] or ROOT_AGENT)
                    events += call(
                        agent,
                        "transfer_to_agent",
                        {"agent_name": receiver},
                        {"result": f"transferred to {receiver}"},
                    )
                    tools.setdefault(receiver, set())
                else:
                    events += call(
                        agent,
                        str(step["call"]),
                        _fill_value(step.get("args") or {}, value),
                        step.get("response"),
                    )
            turns.append(
                {
                    "turn_index": first_index + len(turns),
                    "turn_id": f"t-{token[6:10]}{len(turns):02d}",
                    "events": events,
                }
            )
    return turns, tools


def _show_evidence(data: Dataset, bundle: dict[str, Any]) -> None:
    """Makes a conversation show the events its stored findings describe.

    1. A short conversation holds those events instead of its generic turns,
       so nothing in it contradicts a finding (a finding that no lookup was
       made, above a transcript that makes one).
    2. A long conversation keeps its turns, which are about other requests,
       and ends with the events.
    3. A conversation whose turns are not returned (expired) counts the
       turns it would have, and one that was not archived stays empty.
    4. Every agent that acts in an event is described in the bundle, with
       the tools it calls there in its tool list.

    A conversation without a stored finding that has a script is left as it
    is.

    Args:
        data: Active mock dataset.
        bundle: The conversation's bundle, changed in place.
    """
    recorded = _parse_instant(bundle.get("recorded_at"))
    if recorded is None or bundle.get("agents") is None:
        return
    is_long = int(bundle.get("step_count") or 0) > 2
    is_returned = bool(bundle.get("steps"))
    last = (
        _parse_instant(bundle["steps"][-1]["events"][-1]["event_time"])
        if is_long and is_returned
        else None
    )
    kept = int(bundle["step_count"]) if is_long else 0
    turns, tools = _build_evidence_turns(
        data, str(bundle["trajectory_id"]), last or recorded, kept
    )
    if not turns:
        return
    bundle["step_count"] = kept + len(turns)
    if is_returned:
        bundle["steps"] = [*(bundle["steps"] if is_long else []), *turns]
        bundle["steps_returned"] = len(bundle["steps"])
    for agent, used in tools.items():
        described = bundle["agents"].setdefault(
            agent, copy.deepcopy(_SUB_AGENTS.get(agent, {"tools": []}))
        )
        described["tools"] = [
            *described.get("tools", []),
            *sorted(used - set(described.get("tools", []))),
        ]


def _move_into_window(
    data: Dataset, bundle: dict[str, Any], investigation_id: str
) -> None:
    """Dates a conversation inside the window of the investigation it is read under.

    An investigation reviews the conversations of its window, so a
    conversation shown under it cannot be dated days before. Every time of
    the conversation moves by one amount: it ends inside the window, and
    starts inside it too when it is shorter than the window. Where in the
    window is decided by the id.

    Args:
        data: Active mock dataset.
        bundle: The conversation's bundle, changed in place.
        investigation_id: The investigation; unknown or without a window, the
            conversation keeps its times.
    """
    run = data.get_stored_investigation(investigation_id) or {}
    window_start = _parse_instant(run.get("window_start"))
    window_end = _parse_instant(run.get("window_end"))
    recorded = _parse_instant(bundle.get("recorded_at"))
    if window_start is None or window_end is None or recorded is None:
        return
    events = [
        event
        for turn in bundle.get("steps") or []
        for event in turn.get("events") or []
    ]
    ended = max(
        (
            moment
            for event in events
            if (moment := _parse_instant(event.get("event_time"))) is not None
        ),
        default=recorded,
    )
    room = (window_end - window_start) - (ended - recorded)
    ordinal = int(
        hashlib.sha1(
            str(bundle["trajectory_id"]).encode(), usedforsecurity=False
        ).hexdigest()[8:16],
        16,
    )
    place = (ordinal % 1000) / 1000
    if room > dt.timedelta(0):
        shift = window_start + room * place - recorded
    else:
        # Longer than the window: it ends just inside it, never before the
        # window starts.
        before_end = min(
            dt.timedelta(seconds=1 + 59 * place), window_end - window_start
        )
        shift = window_end - before_end - ended
    bundle["recorded_at"] = (recorded + shift).isoformat()
    for event in events:
        moment = _parse_instant(event.get("event_time"))
        if moment is not None:
            event["event_time"] = (moment + shift).isoformat()


def _build_receipt_part(case_id: str, started: dt.datetime) -> dict[str, Any]:
    """Builds the `file_data` part for an attached receipt image.

    Uses the URI format produced by ingestion so the dashboard renders the
    same output as a live deployment.

    Args:
        case_id: Conversation identifier, hashed into the object name.
        started: Conversation start timestamp, used for the object date path.

    Returns:
        A genai part dictionary with `file_data`.
    """
    digest = hashlib.sha256(f"receipt:{case_id}".encode()).hexdigest()
    return {
        "file_data": {
            "file_uri": (
                f"gs://{MOCK_JOBS_BUCKET}/{TRAJECTORY_FILES_PREFIX}"
                f"travel_desk_agent/{started.date().isoformat()}/{digest}"
            ),
            "mime_type": "image/jpeg",
        }
    }


def _build_conversation_turns(
    rng: random.Random,
    started: dt.datetime,
    *,
    receipt: dict[str, Any] | None = None,
) -> list[dict[str, Any]]:
    """Generates dialogue turns simulating user interactions and tool execution.

    Args:
        rng: Seeded random number generator.
        started: Conversation start timestamp.
        receipt: A `file_data` part the user attaches to the expense request,
            or None for a request without one.

    Returns:
        List of turn dictionaries.
    """
    tool_name, args = rng.choice(_TOOLS)
    failed = rng.random() < 0.25
    clock = started

    def build_event(author: str, *parts: dict[str, Any]) -> dict[str, Any]:
        """Creates a single dialogue event, advancing the simulated clock.

        Args:
            author: Event author ("user" or agent name).
            *parts: Content part dictionaries (text, function_call, etc.).

        Returns:
            Formatted event dictionary.
        """
        nonlocal clock
        clock += dt.timedelta(seconds=rng.uniform(0.4, 3.0))
        return {
            "author": author,
            "content": {
                "role": "user" if author == "user" else "model",
                "parts": list(parts),
            },
            "event_time": clock.isoformat(),
        }

    call_id = f"call-{rng.randrange(16**8):08x}"
    response = (
        {"error": "PERMISSION_DENIED: the policy table is not readable"}
        if failed
        else {"result": "EUR 62/day for EMEA, effective 2026-07-01"}
    )
    # Put the receipt in the request event because `build_event` advances
    # `clock` with `rng`, and an extra event would shift all subsequent draws.
    request_text = "And can you file yesterday's flight?"
    expense_request = (
        [{"text": f"{request_text} Here is the receipt."}, receipt]
        if receipt
        else [{"text": request_text}]
    )
    turns: list[dict[str, Any]] = [
        {
            "turn_index": 0,
            "turn_id": f"t-{rng.randrange(16**6):06x}",
            "events": [
                build_event(
                    "user",
                    {"text": "What's the per-diem for Dublin next week?"},
                ),
                build_event(
                    "travel_desk_agent", {"text": "Let me check the policy."}
                ),
                build_event(
                    "travel_desk_agent",
                    {
                        "function_call": {
                            "id": call_id,
                            "name": tool_name,
                            "args": args,
                        }
                    },
                ),
                build_event(
                    "travel_desk_agent",
                    {
                        "function_response": {
                            "id": call_id,
                            "name": tool_name,
                            "response": response,
                        }
                    },
                ),
                build_event(
                    "travel_desk_agent",
                    {
                        "text": (
                            "I couldn't reach the policy table, but it is usually "
                            "about EUR 60."
                            if failed
                            else "The per-diem for Dublin is EUR 62 a day."
                        )
                    },
                ),
            ],
        },
        {
            "turn_index": 1,
            "turn_id": f"t-{rng.randrange(16**6):06x}",
            "events": [
                build_event("user", *expense_request),
                # An agent turn with no text and no tool call is the
                # `empty_final_response` signal, which the timeline draws as its
                # own item rather than as silence.
                build_event("travel_desk_agent", {"text": ""})
                if rng.random() < 0.2
                else build_event(
                    "travel_desk_agent", {"text": "Filed under Airfare."}
                ),
            ],
        },
    ]
    return turns


def _encode_page_token(offset: int) -> str:
    """Encodes an integer pagination offset into a URL-safe base64 token.

    Args:
        offset: Integer record offset.

    Returns:
        URL-safe base64 encoded token string.
    """
    return base64.urlsafe_b64encode(
        json.dumps({"offset": offset}).encode()
    ).decode()


def _decode_page_token(token: str) -> int:
    if not token:
        return 0
    try:
        offset = int(
            json.loads(base64.urlsafe_b64decode(token.encode()))["offset"]
        )
    except Exception:
        return 0
    return min(max(0, offset), MAX_PAGE_OFFSET)


def _resolve_page_offset(args: dict[str, Any], page_size: int) -> int:
    """Resolves the item offset of a page, as `paging.resolve_page_offset` does.

    Args:
        args: Command arguments with an optional `page_token` or 1-based
            `page`; the token wins.
        page_size: Items per page, which the page number counts in.

    Returns:
        Non-negative item offset, at most `MAX_PAGE_OFFSET`.
    """
    page_token = str(args.get("page_token") or "")
    if page_token:
        return _decode_page_token(page_token)
    page = _parse_page_number(args.get("page"))
    return min(max(0, page - 1) * page_size, MAX_PAGE_OFFSET)


async def _read_route_args(request: Request) -> dict[str, Any]:
    """Parses JSON arguments from an incoming HTTP request body.

    Args:
        request: Incoming HTTP request.

    Returns:
        Parsed JSON dictionary, or an empty dictionary if the body is empty
        or is JSON other than an object.

    Raises:
        HTTPException: With status 400 if the body is not valid JSON, as the
            agent's command routes answer.
    """
    raw = await request.body()
    if not raw.strip():
        return {}
    try:
        args = json.loads(raw)
    except ValueError as exc:
        raise HTTPException(
            status_code=400, detail=f"body is not JSON: {exc}"
        ) from exc
    return args if isinstance(args, dict) else {}


def _parse_trigger_class(
    text: str, name: str = "trigger"
) -> tuple[bool | None, str | None]:
    """Parses a trigger filter, as the agent's `parse_trigger_class` does.

    Args:
        text: ``ambient``, ``non_ambient``, or an empty string for every
            investigation; case is ignored.
        name: Parameter name for formatting the error message.

    Returns:
        A tuple of (ambient, error_message): True for ambient investigations
        only, False for on-demand ones only, None for all.
    """
    normalized = text.strip().lower()
    if not normalized:
        return None, None
    if normalized == "ambient":
        return True, None
    if normalized == "non_ambient":
        return False, None
    return (
        None,
        f"invalid {name} {text!r}; expected one of: ambient, non_ambient.",
    )


def _matches_trigger_class(
    trigger_type: str | None, ambient: bool | None
) -> bool:
    """Checks whether a trigger type belongs to the class a filter asks for.

    Args:
        trigger_type: The ``trigger_type`` of an investigation; a missing one
            is ambient.
        ambient: True to accept ambient types only, False to accept
            `NON_AMBIENT_TRIGGER_TYPES` only, None to accept every type.

    Returns:
        True if the trigger type is in the class.
    """
    if ambient is None:
        return True
    return ((trigger_type or "") not in NON_AMBIENT_TRIGGER_TYPES) == ambient


def _is_within(stamp: str | None, start: str, end: str) -> bool:
    """Checks whether an ISO timestamp falls within optional start and end bounds.

    Args:
        stamp: ISO timestamp string to evaluate, or None.
        start: Optional start boundary string.
        end: Optional end boundary string.

    Returns:
        True if the timestamp falls within [start, end].
    """
    if not start and not end:
        return True
    when = _parse_instant(stamp)
    if when is None:
        return False
    lower, upper = _parse_instant(start), _parse_instant(end)
    if lower is not None and when < lower:
        return False
    return not (upper is not None and when > upper)


_DAY = re.compile(r"\d{4}-\d{2}-\d{2}")


def _extract_utc_day(value: str | None) -> str | None:
    """Extracts the UTC date string (YYYY-MM-DD) from an ISO timestamp.

    Args:
        value: ISO timestamp string, or None.

    Returns:
        UTC date string, or None if input is invalid or absent.
    """
    when = _parse_instant(value)
    return when.astimezone(dt.UTC).date().isoformat() if when else None


def _parse_instant(value: Any) -> dt.datetime | None:
    """Parses an ISO timestamp string into a timezone-aware UTC datetime.

    Args:
        value: ISO timestamp string, or any other value.

    Returns:
        UTC datetime object, or None if parsing fails or the input is empty
        or not a string, as `investigations.ongoing.parse_instant` answers.
    """
    if not value or not isinstance(value, str):
        return None
    try:
        parsed = dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=dt.UTC)


def _format_sse_frame(event: dict[str, Any]) -> str:
    return f"data: {json.dumps(event)}\n\n"


# --------------------------------------------------------------------------- #
# A2A: the chat sidebar                                                        #
# --------------------------------------------------------------------------- #
# The dashboard's chat is not a command route -- it is an A2A client
# (`ui/web/src/app/lib/a2a-client.ts`, on `@a2a-js/sdk`) talking JSON-RPC over
# same-origin `/a2a`, which `ambient_quality_ui/app.py` forwards here as
# `/a2a/<chat app>`. Under `mock_ui.sh` the UI resolves an `AdkHttpClient`
# backend, so the proxy attaches no token and this server is the upstream.
#
# The client omits `legacyCompat`, which selects the **native 1.0** transport:
# the methods are `SendStreamingMessage` / `GetTask` / `CancelTask`, not the
# v0.3 `message/stream` spelling. Both are accepted below, because the UI
# proxy's own `_STREAMING_METHODS` carries both dialects and its artifact
# repair issues a `GetTask` of its own.
#
# Three shapes have to be right or the panel fails in ways that read as
# something else:
#
# * the card's `supportedInterfaces` must be **non-empty** -- the client throws
#   a worded "backend predates A2A 1.0" before it builds a transport. Its `url`
#   is overwritten with `/a2a` client-side, so the value only has to survive
#   the proxy's `_rewrite_card_to_same_origin` rewrite;
# * the prose rides on **artifactUpdate** frames, as ADK's own converter emits
#   it. A turn that carries none makes the proxy fetch the finished task and
#   synthesize them (`_fetch_task_artifact_frames`), so text streamed as status
#   messages alone would arrive twice;
# * a frame carrying a terminal state ends the turn. `TASK_STATE_INPUT_REQUIRED`
#   counts as terminal for the client -- the turn is over until the user
#   answers -- which is what makes the confirmation card reachable.

A2A_PROTOCOL_VERSION = "1.0"
"""Protocol version the card advertises. `AGENT_CARD_TIMEOUT_MS` aside, this is
the one field the client's transport picker matches on."""

A2A_PROTOCOL_BINDING = "JSONRPC"
"""`pickMatchingInterface` compares this case-insensitively against the
transport's own name; anything else leaves the client with no transport."""

CONFIRMATION_TOOL = "adk_request_confirmation"
"""ADK's framework-synthesized human-in-the-loop tool -- a hand-copy of its
`REQUEST_CONFIRMATION_FUNCTION_CALL_NAME`, which `horizon-events.ts` copies
too. It is the only name the dashboard renders as an approve/decline card
rather than as a generic tool row."""

CONFIRM_PHRASE = "start an investigation"
"""What a reader types to make the chat call `start_investigation`; the reply
that says what this chat can do names it. The agent starts an investigation
without an approval card, so the mock shows none."""

CONFIRM_KEYWORD = "sweep"
"""A second word that starts an investigation. No reply prints it."""

START_INVESTIGATION_TOOL = "start_investigation"
"""The chat agent's tool that starts an investigation, as
`core.chat_agent.start_investigation` names it."""

REMEMBER_PREFIX = "remember:"
"""A message starting with this stores the rest as a memory, as the agent's
`remember` does when the developer asks it to remember something."""

MAX_MEMORY_CHARS = 500
"""`documents.memories.MAX_MEMORY_CHARS`, held level by `tools/test_mock_aqa.py`."""

GOAL_PREFIX = "goal:"
"""A message starting with this asks the mock to save the rest as the goal, so
the goal approval card can be seen without a model to decide to call
`set_goal`."""

GOAL_REMOVALS = ("remove goal", "remove the goal")
"""Messages that ask the mock to remove the goal, through the same card."""

CHUNK_WORDS = 5
"""Words per artifact frame. A reply has to arrive in several frames or the
typing indicator and the mid-turn cancel are never exercised."""


def _render_investigation_kind(trigger_type: Any) -> str:
    """Names the kind of an investigation in the words of the dashboard.

    Args:
        trigger_type: The `trigger_type` of the investigation record.

    Returns:
        `a manual investigation`, `a custom investigation` or `a scheduled
        investigation`: the kinds the generated datasets hold.
    """
    trigger = str(trigger_type or "").lower()
    if trigger == MANUAL_TRIGGER_TYPE:
        return "a manual investigation"
    if trigger == "custom":
        return "a custom investigation"
    return "a scheduled investigation"


def _render_root_cause_reply(
    insight_id: str, label: str, record: dict[str, Any]
) -> str:
    """Renders markdown prose for a mock RCA turn from a root-cause record.

    The reply explains the cause and refers to the stored record in one
    sentence, as the agent does: the chat draws the record beside it, so a
    path or a diff in the prose would show the same change twice.

    Args:
        insight_id: Diagnosed insight identifier.
        label: Insight triage label.
        record: Root-cause dictionary containing summary and optional edits.

    Returns:
        Markdown reply naming the cause and the stored record.
    """
    summary = str(record.get("summary") or "").strip()
    edits = record.get("edits")
    change = (
        "The proposed code change is in the record above"
        if isinstance(edits, list) and edits
        else "The record above proposes no code change"
    )
    return (
        f"I diagnosed [{label}](/insights/{insight_id}) and recorded the "
        f"diagnosis.\n\n{summary}\n\n{change}; nothing here ran or tested it."
    )


def _build_tool_exchange(
    name: str, args: dict[str, Any], response: dict[str, Any]
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Builds the two data parts the agent keeps for one call of a tool.

    Args:
        name: The tool.
        args: What the tool was called with.
        response: What the tool answered.

    Returns:
        The part of the call and the part of its answer, under one call ID.
    """
    call_id = f"call-{uuid.uuid4().hex[:8]}"
    return (
        {
            "data": {"id": call_id, "name": name, "args": args},
            "metadata": {"adk_type": "function_call"},
        },
        {
            "data": {"id": call_id, "name": name, "response": response},
            "metadata": {"adk_type": "function_response"},
        },
    )


def _extract_a2a_parts(message: dict[str, Any]) -> list[dict[str, Any]]:
    parts = message.get("parts")
    return (
        [p for p in parts if isinstance(p, dict)]
        if isinstance(parts, list)
        else []
    )


def _extract_a2a_text(message: dict[str, Any]) -> str:
    """Extracts plain text from text parts of an A2A message dictionary.

    Args:
        message: A2A message dictionary.

    Returns:
        Concatenated text string with whitespace normalized.
    """
    return " ".join(
        str(p["text"])
        for p in _extract_a2a_parts(message)
        if isinstance(p.get("text"), str)
    ).strip()


def _extract_confirmation_answer(
    message: dict[str, Any],
) -> dict[str, Any] | None:
    """Extracts human-in-the-loop confirmation response data from an A2A message.

    Args:
        message: A2A message dictionary.

    Returns:
        Function response dictionary if confirmation tool was answered, else None.
    """
    for part in _extract_a2a_parts(message):
        if (part.get("metadata") or {}).get("adk_type") != "function_response":
            continue
        data = part.get("data")
        if isinstance(data, dict) and data.get("name") == CONFIRMATION_TOOL:
            return data
    return None


def _parse_goal_request(text: str) -> str | None:
    """The goal a chat message asks to save, empty to remove it, or None.

    Args:
        text: The user's message.

    Returns:
        The goal after `GOAL_PREFIX`, "" for one of `GOAL_REMOVALS`, or None
        when the message asks neither.
    """
    if text.lower().startswith(GOAL_PREFIX):
        return text[len(GOAL_PREFIX) :].strip()
    if text.strip().lower().rstrip(".") in GOAL_REMOVALS:
        return ""
    return None


def _split_into_chunks(prose: str) -> list[str]:
    """Splits prose into word chunks preserving whitespace for SSE frame streaming.

    Args:
        prose: Text string to split.

    Returns:
        List of text chunks.
    """
    words = prose.split(" ")
    return [
        " ".join(words[i : i + CHUNK_WORDS])
        + ("" if i + CHUNK_WORDS >= len(words) else " ")
        for i in range(0, len(words), CHUNK_WORDS)
    ] or [prose]


def _format_utc_now_iso() -> str:
    return _read_request_clock().isoformat()


def _extract_task_updated_at(task: dict[str, Any]) -> str:
    """Extracts the status timestamp from a mock A2A task dictionary.

    Args:
        task: Mock A2A task dictionary.

    Returns:
        ISO timestamp string, or empty string when absent.
    """
    status = task.get("status")
    if not isinstance(status, dict):
        return ""
    stamp = status.get("timestamp")
    return stamp if isinstance(stamp, str) else ""


def _is_user_history_message(message: Any) -> bool:
    """Checks whether a task history entry came from the user.

    Args:
        message: Candidate history item.

    Returns:
        True when `message` is a user-role dictionary.
    """
    return isinstance(message, dict) and message.get("role") in (
        "ROLE_USER",
        "user",
    )


def _extract_task_first_message(task: dict[str, Any]) -> str | None:
    """Extracts the first user message text from a mock task's history.

    Args:
        task: Mock A2A task dictionary.

    Returns:
        Whitespace-collapsed user text truncated to `_FIRST_MESSAGE_MAX_LENGTH`,
        or None when absent.
    """
    history = task.get("history")
    if not isinstance(history, list):
        return None
    for message in history:
        if not _is_user_history_message(message):
            continue
        text = " ".join(_extract_a2a_text(message).split())
        if text:
            return text[:_FIRST_MESSAGE_MAX_LENGTH]
    return None


def _extract_task_metadata(task: dict[str, Any], key: str) -> str | None:
    """Extracts a string metadata value from the first user message carrying it.

    Args:
        task: Mock A2A task dictionary.
        key: Metadata field name to look up.

    Returns:
        Trimmed string value, or None when absent.
    """
    history = task.get("history")
    if not isinstance(history, list):
        return None
    for message in history:
        if not _is_user_history_message(message):
            continue
        metadata = message.get("metadata")
        if not isinstance(metadata, dict):
            continue
        value = metadata.get(key)
        if isinstance(value, str) and value.strip():
            return value.strip()
    return None


def _has_recorded_root_cause(task: dict[str, Any]) -> bool:
    """Checks whether a task holds a diagnosis that `record_root_cause` stored.

    The agent keeps the answer of a tool as a data part marked
    ``adk_type: function_response``. The tool answers ``recorded: true`` only
    when it stored the record, so a rejected diagnosis does not count.

    Args:
        task: Mock A2A task dictionary.

    Returns:
        True when a `record_root_cause` response of the task says it recorded.
    """
    history = task.get("history")
    if not isinstance(history, list):
        return False
    for message in history:
        parts = message.get("parts") if isinstance(message, dict) else None
        if not isinstance(parts, list):
            continue
        for part in parts:
            if not isinstance(part, dict):
                continue
            metadata = part.get("metadata")
            data = part.get("data")
            if not isinstance(metadata, dict) or not isinstance(data, dict):
                continue
            if metadata.get("adk_type") != "function_response":
                continue
            if data.get("name") != "record_root_cause":
                continue
            response = data.get("response")
            if isinstance(response, dict) and response.get("recorded") is True:
                return True
    return False


class Chat:
    """The canned chat agent: canned prose, real wire, real task records.

    Tasks are kept in memory so `GetTask` can replay a turn and a confirmation
    can find the task it answers. A restart losing them is intended -- the
    fiction here is a conversation, not a store.
    """

    def __init__(self, data: Dataset, *, seed_chats: bool = False) -> None:
        self.data = data
        self.tasks: dict[str, dict[str, Any]] = {}
        self.titles: dict[str, str] = {}
        self.pending_goals: dict[str, str] = {}
        """The goal each unanswered goal card would save, by its call id."""
        if seed_chats:
            self._seed_demo_chats()

    def _seed_demo_chats(self) -> None:
        """Populates realistic date-grouped demo chats grounded in this dataset.

        Each seeded chat uses the dataset's real insight, investigation,
        and trajectory identifiers so every link in the chat opens a real page,
        and spans Today, Yesterday, and Earlier relative to the current clock.
        """
        now = _read_utc_clock()
        agent_key = self.data.agent_key
        trace_totals: dict[str, int] = {}
        occurrence_totals: dict[str, int] = {}
        for occ in self.data.occurrences:
            iid = str(occ.get("insight_id") or "")
            if not iid:
                continue
            trace_totals[iid] = trace_totals.get(iid, 0) + int(
                occ.get("trajectory_count") or 0
            )
            occurrence_totals[iid] = occurrence_totals.get(iid, 0) + 1
        open_insights = sorted(
            (i for i in self.data.insights if i.get("status") != "RESOLVED"),
            key=lambda i: trace_totals.get(str(i["insight_id"]), 0),
            reverse=True,
        )
        top_three = open_insights[:3]
        first = top_three[0] if top_three else None
        second = top_three[1] if len(top_three) > 1 else first
        third = top_three[2] if len(top_three) > 2 else second

        def find_sample_evidence(
            insight: dict[str, Any] | None,
        ) -> tuple[str, str, str, str]:
            if insight is None:
                return ("", "", "", "")
            iid = str(insight["insight_id"])
            for occ in reversed(self.data.occurrences):
                if occ.get("insight_id") != iid:
                    continue
                run_id = str(occ.get("investigation_id") or "")
                for ex in occ.get("examples") or []:
                    finding = ex.get("finding") or {}
                    tid = str(
                        ex.get("trajectory_id")
                        or finding.get("trajectory_id")
                        or ""
                    )
                    actual = str(finding.get("actual_behavior") or "")
                    expected = str(finding.get("expected_behavior") or "")
                    if run_id and tid:
                        return (run_id, tid, actual, expected)
            return ("", "", "", "")

        def record_seeded_turn(
            *,
            context_id: str,
            task_id: str,
            timestamp: dt.datetime,
            prompt: str,
            reply_markdown: str,
            tool_calls: list[tuple[str, dict[str, Any], dict[str, Any]]]
            | None = None,
            insight_id: str | None = None,
        ) -> None:
            stamp = timestamp.isoformat().replace("+00:00", "Z")
            metadata: dict[str, Any] = {}
            if agent_key:
                metadata["agent_key"] = agent_key
            if insight_id:
                metadata["insight_id"] = insight_id
            user_msg: dict[str, Any] = {
                "messageId": f"msg-u-{task_id}",
                "contextId": context_id,
                "taskId": task_id,
                "role": "ROLE_USER",
                "parts": [{"text": prompt}],
            }
            if metadata:
                user_msg["metadata"] = metadata
            history: list[dict[str, Any]] = [user_msg]
            for idx, (tool_name, args, response) in enumerate(tool_calls or []):
                call_id = f"call-{task_id}-{idx}"
                history.append(
                    {
                        "messageId": f"msg-fc-{task_id}-{idx}",
                        "contextId": context_id,
                        "taskId": task_id,
                        "role": "ROLE_AGENT",
                        "parts": [
                            {
                                "data": {
                                    "id": call_id,
                                    "name": tool_name,
                                    "args": args,
                                },
                                "metadata": {"adk_type": "function_call"},
                            }
                        ],
                    }
                )
                history.append(
                    {
                        "messageId": f"msg-fr-{task_id}-{idx}",
                        "contextId": context_id,
                        "taskId": task_id,
                        "role": "ROLE_USER",
                        "parts": [
                            {
                                "data": {
                                    "id": call_id,
                                    "name": tool_name,
                                    "response": response,
                                },
                                "metadata": {"adk_type": "function_response"},
                            }
                        ],
                    }
                )
            self.tasks[task_id] = {
                "id": task_id,
                "contextId": context_id,
                "status": {
                    "state": "TASK_STATE_COMPLETED",
                    "timestamp": stamp,
                },
                "history": history,
                "artifacts": [
                    {
                        "artifactId": f"art-{task_id}",
                        "name": "response",
                        "parts": [{"text": reply_markdown}],
                    }
                ],
            }

        # 1. Today: Worst insights right now (2 turns with tool calls & evidence)
        ctx_top = "ctx-seed-worst-insights"
        self.titles[ctx_top] = "Worst insights right now"
        bullet_lines = []
        tool_summary_rows = []
        for idx, ins in enumerate(top_three, start=1):
            iid = str(ins["insight_id"])
            label = str(ins.get("label") or iid)
            sub_agent = str(ins.get("agent_id") or agent_key or "root")
            traces = trace_totals.get(iid, 0)
            occs = occurrence_totals.get(
                iid, int(ins.get("occurrence_count") or 0)
            )
            bullet_lines.append(
                f"{idx}. **[{label}](/insights/{iid})** (`{sub_agent}`): "
                f"{traces} trajectories seen in {occs} occurrences."
            )
            tool_summary_rows.append(
                {
                    "insight_id": iid,
                    "label": label,
                    "agent_id": sub_agent,
                    "trajectory_count": traces,
                    "occurrence_count": occs,
                }
            )
        top_reply = (
            "Here are the open insights affecting the most trajectories right now:\n\n"
            + (
                "\n".join(bullet_lines)
                if bullet_lines
                else "No open insights found."
            )
            + "\n\nStart with `#1`: its defect is isolated to one sub-agent tool "
            "call and accounts for the largest share of failed trajectories."
        )
        record_seeded_turn(
            context_id=ctx_top,
            task_id="seed-task-top-1",
            timestamp=now - dt.timedelta(minutes=24),
            prompt=(
                "What are the worst insights right now, and which sub-agent "
                "should I look at first?"
            ),
            reply_markdown=top_reply,
            tool_calls=[
                (
                    "list_insights",
                    {"status": "open", "page_size": 5},
                    {
                        "insights": tool_summary_rows,
                        "total": len(open_insights),
                    },
                )
            ],
            insight_id=str(first["insight_id"]) if first else None,
        )

        ev_run, ev_tid, ev_actual, ev_expected = find_sample_evidence(first)
        if first and ev_run and ev_tid:
            shown_tid = f"…{ev_tid[-8:]}" if len(ev_tid) > 12 else ev_tid
            ev_link = (
                f"/investigations/{ev_run}/trajectories/{ev_tid}"
                f"?insight={first['insight_id']}"
            )
            ev_reply = (
                f"In [trajectory {shown_tid}]({ev_link}), the evaluation recorded:\n\n"
                f"- **Actual:** {ev_actual or 'The tool rejected the invalid argument and the agent still reported success.'}\n"
                f"- **Expected:** {ev_expected or 'Call the tool only with an accepted enum value and surface any tool failure.'}\n\n"
                "Normalizing receipt categories in the tool wrapper or clarifying "
                "the mapping table in the sub-agent instruction should eliminate "
                "most of these failures."
            )
            record_seeded_turn(
                context_id=ctx_top,
                task_id="seed-task-top-2",
                timestamp=now - dt.timedelta(minutes=18),
                prompt="Show me a concrete example from the top one.",
                reply_markdown=ev_reply,
                tool_calls=[
                    (
                        "get_insight",
                        {"insight_id": str(first["insight_id"])},
                        {
                            "insight_id": str(first["insight_id"]),
                            "label": str(first.get("label") or ""),
                            "sample_trajectory_id": ev_tid,
                            "investigation_id": ev_run,
                        },
                    )
                ],
                insight_id=str(first["insight_id"]),
            )

        # 2. Today: Deployment impact check with code diff
        ctx_deploy = "ctx-seed-deployment-check"
        self.titles[ctx_deploy] = "Did the latest deployment fix #1?"
        first_label = (
            str(first.get("label") or "the top insight")
            if first
            else "the top insight"
        )
        first_link = (
            f"[{first_label}](/insights/{first['insight_id']})"
            if first
            else first_label
        )
        deploy_reply = (
            f"The most recent deployment did not resolve {first_link}. "
            "The latest scheduled investigations still saw it at roughly the "
            "same rate.\n\n"
            "Proposed guard in `agents/expense_agent/tools.py`:\n\n"
            "```python\n"
            "CATEGORY_ALIASES = {\n"
            '    "taxi": "Ground",\n'
            '    "parking": "Ground",\n'
            '    "flight": "Airfare",\n'
            "}\n"
            "\n"
            "def file_expense(category: str, amount: float, currency: str) -> dict:\n"
            "    normalized = CATEGORY_ALIASES.get(category.strip().lower(), category)\n"
            "    if normalized not in ACCEPTED_CATEGORIES:\n"
            '        raise ValueError(f"Unsupported category: {category}")\n'
            "```\n\n"
            "Pair that with an explicit check in the sub-agent prompt so tool "
            "validation errors are never reported as a completed filing."
        )
        record_seeded_turn(
            context_id=ctx_deploy,
            task_id="seed-task-deploy-1",
            timestamp=now - dt.timedelta(hours=2, minutes=10),
            prompt="Did the latest deployment fix the expense category bug?",
            reply_markdown=deploy_reply,
            tool_calls=[
                (
                    "list_investigations",
                    {"page_size": 6},
                    {
                        "returned": min(6, len(self.data.runs)),
                        "total": len(self.data.runs),
                    },
                )
            ],
            insight_id=str(first["insight_id"]) if first else None,
        )

        # 3. Yesterday: Root-cause diagnosis with real record_root_cause card
        ctx_rca = "ctx-seed-policy-rca"
        self.titles[ctx_rca] = "Diagnose skipped policy lookups"
        second_iid = str(second["insight_id"]) if second else "ins-policy"
        second_label = (
            str(second.get("label") or "policy lookup skipped")
            if second
            else "policy lookup skipped"
        )
        rca_summary = (
            "The `policy_agent` system instruction allows answering "
            '"standard" allowance questions directly, so the model '
            "skips `lookup_travel_policy` for common cities and quotes "
            "stale caps."
        )
        rca_edits: list[dict[str, Any]] = [
            {
                "path": "agents/policy_agent/instruction.md",
                "start_line": 12,
                "end_line": 18,
                "rationale": (
                    "Require a live `lookup_travel_policy` call before "
                    "quoting any allowance, hotel cap, or cabin rule."
                ),
                "before": (
                    "Use lookup_travel_policy when you are unsure about\n"
                    "a regional policy or special exception."
                ),
                "after": (
                    "Always call lookup_travel_policy(destination, topic)\n"
                    "before answering any allowance, hotel cap, or cabin\n"
                    "eligibility question. Cite only figures returned by\n"
                    "the tool."
                ),
            }
        ]
        rca_stamp = now - dt.timedelta(days=1, hours=2)
        rca_occurrences = self.data.list_occurrences(second_iid)
        rca_newest = rca_occurrences[0] if rca_occurrences else {}
        rca_stored: dict[str, Any] = {
            "root_cause_id": hashlib.sha256(ctx_rca.encode()).hexdigest()[:32],
            "insight_id": second_iid,
            "occurrence_id": str(rca_newest.get("occurrence_id") or ""),
            "agent_revision": str(rca_newest.get("agent_revision") or ""),
            "context_id": ctx_rca,
            "summary": rca_summary,
            "edits": rca_edits,
            "created_at": rca_stamp.isoformat().replace("+00:00", "Z"),
        }
        rca_record: dict[str, Any] = {
            "recorded": True,
            "root_cause_id": rca_stored["root_cause_id"],
            "record": rca_stored,
            "edits_recorded": len(rca_edits),
        }
        # The diagnosis is a record of the dataset too, as one of a live chat
        # is: the page of the insight shows it and links to this chat.
        if second:
            self.data.root_causes.append(rca_stored)
            second["has_root_cause"] = True
        record_seeded_turn(
            context_id=ctx_rca,
            task_id="seed-task-rca-1",
            timestamp=rca_stamp,
            prompt=(
                f'Diagnose why "{second_label}" keeps happening and record '
                "the root cause."
            ),
            reply_markdown=(
                f"I traced [{second_label}](/insights/{second_iid}) to a soft "
                "wording rule in `agents/policy_agent/instruction.md` and "
                "recorded the diagnosis with a proposed code change above."
            ),
            tool_calls=[
                (
                    "record_root_cause",
                    {
                        "insight_id": second_iid,
                        "summary": rca_summary,
                        "edits": rca_edits,
                    },
                    rca_record,
                )
            ],
            insight_id=second_iid,
        )

        # 4. Yesterday: Duplicate check
        ctx_dup = "ctx-seed-duplicate-check"
        self.titles[ctx_dup] = "Check for duplicate open insights"
        if second and third and second["insight_id"] != third["insight_id"]:
            dup_reply = (
                "I compared the open insights for overlapping defects:\n\n"
                f"- **[{second.get('label')}](/insights/{second['insight_id']})** "
                "is a missing tool-grounding step inside `policy_agent`.\n"
                f"- **[{third.get('label')}](/insights/{third['insight_id']})** "
                "is a fabricated `employee_id` parameter before calling `get_employee`.\n\n"
                "They have distinct root causes and different fixes, so keep them "
                "separate rather than merging."
            )
        else:
            dup_reply = (
                "No two open insights have the same defect: each points to its "
                "own tool or instruction gap."
            )
        record_seeded_turn(
            context_id=ctx_dup,
            task_id="seed-task-dup-1",
            timestamp=now - dt.timedelta(days=1, hours=6),
            prompt="Are any of the open insights duplicates we should merge?",
            reply_markdown=dup_reply,
            tool_calls=[
                (
                    "list_insights",
                    {"status": "open"},
                    {"total": len(open_insights)},
                )
            ],
        )

        # 5. Earlier: Failed / high-loss investigation summary
        ctx_fail = "ctx-seed-failed-run"
        self.titles[ctx_fail] = "Summarize the failed investigation"
        failed_run = next(
            (
                r
                for r in reversed(self.data.runs)
                if r.get("status") == "failed"
            ),
            self.data.runs[-1] if self.data.runs else None,
        )
        if failed_run is not None:
            rid = str(failed_run["investigation_id"])
            err = str(
                failed_run.get("error") or "the evaluation stage timed out"
            )
            fail_reply = (
                f"[Investigation {rid[:8]}](/investigations/{rid}) ended with "
                f"status `{failed_run.get('status')}`: {err}.\n\n"
                "The scheduled investigations after it finished normally, so "
                "the failure was transient. To evaluate the trajectories of "
                "that window, start a custom investigation over its time range."
            )
        else:
            fail_reply = (
                "No failed investigations were recorded in this dataset."
            )
        record_seeded_turn(
            context_id=ctx_fail,
            task_id="seed-task-fail-1",
            timestamp=now - dt.timedelta(days=3, hours=4),
            prompt="What went wrong in the failed investigation earlier this week?",
            reply_markdown=fail_reply,
        )

        # 6. Earlier: Goal refinement
        ctx_goal = "ctx-seed-goal-receipts"
        self.titles[ctx_goal] = "Update the goal for receipts"
        record_seeded_turn(
            context_id=ctx_goal,
            task_id="seed-task-goal-1",
            timestamp=now - dt.timedelta(days=5, hours=1),
            prompt="Draft a short addition to the goal covering receipt filing.",
            reply_markdown=(
                "Here is a rule you can add in the **Developer goal** "
                "card on the Configuration page:\n\n"
                "> Never confirm an expense submission unless `file_expense` "
                "returns a receipt ID. Always normalize receipt labels to the "
                "accepted categories (`Airfare`, `Lodging`, `Meals`, `Ground`) "
                "and convert foreign-currency amounts before calling the tool."
            ),
        )

    # --- the turn ---------------------------------------------------------- #

    def run_turn(self, message: dict[str, Any]) -> list[dict[str, Any]]:
        """Processes a user message turn and generates sequential SSE frame results.

        Args:
            message: Incoming A2A user message dictionary.

        Returns:
            List of JSON-RPC frame result dictionaries.
        """
        context_id = str(message.get("contextId") or uuid.uuid4().hex[:16])
        answered = _extract_confirmation_answer(message)
        metadata = message.get("metadata")
        raw_insight_id = (
            metadata.get("insight_id") if isinstance(metadata, dict) else None
        )
        insight_id = (
            raw_insight_id.strip() if isinstance(raw_insight_id, str) else ""
        )
        # Every message opens a task of its own, the answer to a confirmation
        # included: `sendConfirmations` sends `taskId: ""`, so it is not asking
        # to continue the task that asked. Continuing it anyway makes the
        # answer's reply vanish -- the history-versus-live merge drops an
        # optimistic bubble as soon as a canonical copy of its task lands, and
        # the asking task already had one. The card still resolves on a reload:
        # the answer rides in this task's history as the `function_response`
        # `resolveHitlSegments` matches to it by call id.
        task = self._create_task(context_id)
        task["history"].append(copy.deepcopy(message))
        task_id = task["id"]

        prose, confirmation, exchange = self._resolve_answer(
            _extract_a2a_text(message),
            answered,
            context_id=context_id,
            insight_id=insight_id,
        )
        frames: list[dict[str, Any]] = [
            {"task": {k: task[k] for k in ("id", "contextId", "status")}},
            {
                "statusUpdate": self._build_status_update(
                    task_id, context_id, "TASK_STATE_WORKING"
                )
            },
        ]
        # A call of a tool and its answer come before the prose, each on a
        # status message, and stay in the history of the task: the chat draws
        # the card of the call from either.
        if exchange is not None:
            call, answer = exchange
            for role, part in (("ROLE_AGENT", call), ("ROLE_USER", answer)):
                tool_message = {
                    **self._build_agent_message(task_id, context_id, [part]),
                    "role": role,
                }
                task["history"].append(tool_message)
                frames.append(
                    {
                        "statusUpdate": self._build_status_update(
                            task_id,
                            context_id,
                            "TASK_STATE_WORKING",
                            message=tool_message,
                        )
                    }
                )

        artifact = {
            "artifactId": f"a-{uuid.uuid4().hex[:8]}",
            "name": "response",
            "parts": [{"text": prose}],
        }
        chunks = _split_into_chunks(prose)
        for index, chunk in enumerate(chunks):
            frames.append(
                {
                    "artifactUpdate": {
                        "taskId": task_id,
                        "contextId": context_id,
                        "artifact": {**artifact, "parts": [{"text": chunk}]},
                        "append": index > 0,
                        "lastChunk": index == len(chunks) - 1,
                    }
                }
            )
        task.setdefault("artifacts", []).append(artifact)

        if confirmation is None:
            task["status"] = self._build_status_update(
                task_id, context_id, "TASK_STATE_COMPLETED"
            )["status"]
            frames.append(
                {
                    "statusUpdate": self._build_status_update(
                        task_id, context_id, "TASK_STATE_COMPLETED"
                    )
                }
            )
            return frames

        # The card rides on the status message rather than on an artifact:
        # `task-to-segments` only looks for it there, and only while the task
        # is INPUT_REQUIRED, so a post-turn history refetch re-renders it.
        pending = self._build_status_update(
            task_id,
            context_id,
            "TASK_STATE_INPUT_REQUIRED",
            message=self._build_agent_message(
                task_id, context_id, [confirmation]
            ),
        )
        task["status"] = pending["status"]
        frames.append({"statusUpdate": pending})
        return frames

    # --- the canned answers ------------------------------------------------ #

    def _resolve_answer(
        self,
        text: str,
        answered: dict[str, Any] | None,
        *,
        context_id: str = "",
        insight_id: str = "",
    ) -> tuple[
        str,
        dict[str, Any] | None,
        tuple[dict[str, Any], dict[str, Any]] | None,
    ]:
        """Resolves canned prose and optional confirmation requests for a message.

        Args:
            text: Normalized user message text.
            answered: Optional confirmation answer payload.
            context_id: The chat the message belongs to, which records any
                memory or root cause it produces.
            insight_id: Insight identifier carried on message metadata, if any.

        Returns:
            Tuple of `(response_prose, optional_confirmation_dict,
            optional_tool_exchange)`: the exchange is the call of a tool the
            turn made and its answer, as two data parts.
        """
        if answered is not None:
            return self._apply_confirmation_answer(answered), None, None
        if text.lower().startswith(REMEMBER_PREFIX):
            return (
                self._remember(text[len(REMEMBER_PREFIX) :], context_id),
                None,
                None,
            )
        goal = _parse_goal_request(text)
        if goal is not None:
            return (
                "Here is what I would save; nothing changes until you approve it."
                if goal
                else "Removing the goal needs your approval first.",
                self._build_goal_confirmation_request(goal),
                None,
            )
        asked = text.lower()
        if CONFIRM_PHRASE in asked or CONFIRM_KEYWORD in asked:
            prose, started = self._start_mock_investigation()
            return prose, None, started
        if insight_id and not any(
            r.get("context_id") == context_id
            and r.get("insight_id") == insight_id
            for r in self.data.root_causes
        ):
            prose, exchange = self._record_mock_root_cause(
                insight_id, context_id=context_id
            )
            return prose, None, exchange
        if "insight" in asked or "issue" in asked or "problem" in asked:
            return self._render_top_insights(), None, None
        if "run" in asked or "investigation" in asked or "sweep" in asked:
            return self._render_newest_run(), None, None
        return self._render_orientation(), None, None

    def _start_mock_investigation(
        self,
    ) -> tuple[str, tuple[dict[str, Any], dict[str, Any]]]:
        """Starts an investigation, as the agent's `start_investigation` does.

        The agent starts it at once, without an approval card, and answers
        with the id of the pending investigation.

        Returns:
            Markdown prose about the started investigation, and the call of
            `start_investigation` with its answer.
        """
        run = _schedule_investigation(self.data)
        # A refusal is `{"error": ...}` and nothing else; an investigation record carries
        # an `error` key of its own, set to None, so its presence proves nothing.
        if "investigation_id" not in run:
            return (
                f"Could not start it: {run.get('error')}",
                _build_tool_exchange(
                    START_INVESTIGATION_TOOL, {}, {"error": run.get("error")}
                ),
            )
        exchange = _build_tool_exchange(
            START_INVESTIGATION_TOOL,
            {},
            {
                "investigation_id": run["investigation_id"],
                "status": run["status"],
                "message": (
                    "Investigation started. It runs in the background; "
                    "watch it in the investigations list."
                ),
            },
        )
        return (
            f"Started. Investigation `{run['investigation_id']}` is pending; "
            "the Investigations page shows it.",
            exchange,
        )

    def _record_mock_root_cause(
        self, insight_id: str, *, context_id: str
    ) -> tuple[str, tuple[dict[str, Any], dict[str, Any]] | None]:
        """Records a synthetic root-cause diagnosis on `insight_id` for an RCA turn.

        Args:
            insight_id: Target insight identifier from the RCA prompt.
            context_id: Conversation context identifier recording the diagnosis.

        Returns:
            Markdown prose about the recorded diagnosis, and the call of
            `record_root_cause` with its answer; no call for an insight the
            dataset does not hold.
        """
        insight = self.data.get_insight(insight_id)
        if insight is None:
            return self._render_top_insights(), None
        label = str(insight.get("label") or insight_id)
        occurrences = self.data.list_occurrences(insight_id)
        newest = occurrences[0] if occurrences else {}
        occurrence_id = str(newest.get("occurrence_id") or "")
        record: dict[str, Any] = {
            "root_cause_id": uuid.uuid4().hex,
            "insight_id": insight_id,
            "occurrence_id": occurrence_id,
            "agent_revision": str(newest.get("agent_revision") or ""),
            "context_id": context_id,
            "summary": (
                f"The agent {label} because the instruction covering that step "
                "is stated as a preference rather than a constraint, so the "
                "model treats it as optional."
            ),
            "edits": [
                {
                    "path": "app/agent.py",
                    "start_line": 42,
                    "end_line": 44,
                    "before": (
                        "    instruction=(\n"
                        '        "Help the user with their request."\n'
                        "    ),\n"
                    ),
                    "after": (
                        "    instruction=(\n"
                        '        "Help the user with their request. "\n'
                        f'        "The agent never {label}."\n'
                        "    ),\n"
                    ),
                    "rationale": "States the missing step as a constraint.",
                }
            ],
            "created_at": _format_utc_now_iso(),
        }
        self.data.root_causes.append(record)
        insight["has_root_cause"] = True
        exchange = _build_tool_exchange(
            "record_root_cause",
            {
                "insight_id": insight_id,
                "occurrence_id": occurrence_id,
                "agent_revision": record["agent_revision"],
                "summary": record["summary"],
                "edits": [
                    {k: v for k, v in edit.items() if k != "before"}
                    for edit in record["edits"]
                ],
            },
            {
                "recorded": True,
                "root_cause_id": record["root_cause_id"],
                "record": record,
                "edits_recorded": len(record["edits"]),
            },
        )
        return _render_root_cause_reply(insight_id, label, record), exchange

    def _remember(self, text: str, source: str) -> str:
        """Stores a memory, as the agent's `remember` does.

        Args:
            text: The memory's text.
            source: The chat recording it.

        Returns:
            The reply prose.
        """
        cleaned = text.strip()
        if not cleaned or len(cleaned) > MAX_MEMORY_CHARS:
            return (
                f"A memory needs text, at most {MAX_MEMORY_CHARS} characters."
            )
        memory_id = hashlib.sha256(cleaned.encode()).hexdigest()[:12]
        existing = next(
            (x for x in self.data.memories if x["id"] == memory_id), None
        )
        if existing is not None:
            return "That memory is already stored."
        self.data.memories.append(
            {
                "id": memory_id,
                "text": cleaned,
                "source": source,
                "created_at": _format_utc_now_iso(),
            }
        )
        return (
            "Remembered. You can delete it on the Memory card of the "
            "Configuration page."
        )

    def _render_top_insights(self) -> str:
        ranked = sorted(
            self.data.insights,
            key=lambda i: int(i.get("trajectory_count") or 0),
            reverse=True,
        )[:3]
        if not ranked:
            return "No insights in this dataset: it was generated with nothing failing."
        lines = "\n".join(
            f"{n}. **{i.get('label')}**: {i.get('trajectory_count')} trajectories over "
            f"{i.get('occurrence_count')} occurrences, {i.get('status')}."
            for n, i in enumerate(ranked, start=1)
        )
        return f"The {len(ranked)} insights with the most trajectories behind them:\n\n{lines}"

    def _render_newest_run(self) -> str:
        run = self.data.runs[-1] if self.data.runs else None
        if run is None:
            return "This dataset holds no investigations."
        counters = run.get("counters") or {}
        return (
            f"The newest investigation is `{run.get('investigation_id')}` "
            f"({run.get('status')}), "
            f"{_render_investigation_kind(run.get('trigger_type'))}, with a "
            f"window up to {run.get('window_end')}. The window holds "
            f"{counters.get('trajectories_scanned', 0)} trajectories; it evaluated "
            f"{counters.get('trajectories_evaluated', 0)} of them, and "
            f"{counters.get('trajectories_eval_failed', 0)} failed a metric."
        )

    def _render_orientation(self) -> str:
        return (
            "I am the mock chat: canned prose over the real A2A wire, with no "
            f"model behind me. This dataset has {len(self.data.runs)} "
            f"investigations and "
            f"{len(self.data.insights)} insights. Ask about **insights** or the "
            f"latest **investigation** for figures off the same dataset the "
            f"pages read, say **{CONFIRM_PHRASE}** to start one, start a "
            f"message with **{GOAL_PREFIX}** to see the approval card that "
            f"saves the goal, or with **{REMEMBER_PREFIX}** to store a memory."
        )

    def _build_goal_confirmation_request(self, goal: str) -> dict[str, Any]:
        """Builds the approval card the agent's `set_goal` asks for.

        Args:
            goal: The goal to save; empty to remove it.

        Returns:
            A2A data part dictionary representing the confirmation request.
        """
        call_id = f"call-{uuid.uuid4().hex[:8]}"
        self.pending_goals[call_id] = goal
        return {
            "data": {
                "id": call_id,
                "name": CONFIRMATION_TOOL,
                "args": {
                    "originalFunctionCall": {
                        "name": "set_goal",
                        "args": {"goal": goal},
                    },
                    "toolConfirmation": {
                        "hint": "Save this as the goal?"
                        if goal
                        else "Remove the goal?",
                        "payload": None,
                    },
                },
            },
            "metadata": {"adk_type": "function_call"},
        }

    def _apply_confirmation_answer(self, answered: dict[str, Any]) -> str:
        response = answered.get("response")
        confirmed = (
            bool(response.get("confirmed"))
            if isinstance(response, dict)
            else False
        )
        call_id = str(answered.get("id") or "")
        if call_id in self.pending_goals:
            return self._apply_goal_answer(
                self.pending_goals.pop(call_id), confirmed
            )
        # Only the goal has an approval card, so any other answer is to a
        # card this chat does not hold.
        return "No request waits for that answer."

    def _apply_goal_answer(self, goal: str, confirmed: bool) -> str:
        if not confirmed:
            return "Left the goal as it was."
        result = _set_goal(self.data, {"goal": goal})
        if "error" in result:
            return f"Could not save it: {result['error']}"
        if not goal:
            return (
                "Removed the goal. It stays in Previous versions on the "
                "Configuration page."
            )
        return f"Saved. The goal is now version `{result['version']}`."

    # --- task records ------------------------------------------------------ #

    def _create_task(self, context_id: str) -> dict[str, Any]:
        task_id = uuid.uuid4().hex[:16]
        task = {
            "id": task_id,
            "contextId": context_id,
            "status": {
                "state": "TASK_STATE_SUBMITTED",
                "timestamp": _format_utc_now_iso(),
            },
            "artifacts": [],
            "history": [],
        }
        self.tasks[task_id] = task
        return task

    def _build_status_update(
        self,
        task_id: str,
        context_id: str,
        state: str,
        message: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        status: dict[str, Any] = {
            "state": state,
            "timestamp": _format_utc_now_iso(),
        }
        if message is not None:
            status["message"] = message
        return {"taskId": task_id, "contextId": context_id, "status": status}

    def _build_agent_message(
        self, task_id: str, context_id: str, parts: list[dict[str, Any]]
    ) -> dict[str, Any]:
        return {
            "messageId": uuid.uuid4().hex[:16],
            "contextId": context_id,
            "taskId": task_id,
            "role": "ROLE_AGENT",
            "parts": parts,
        }

    def cancel(self, task_id: str) -> dict[str, Any] | None:
        task = self.tasks.get(task_id)
        if task is None:
            return None
        task["status"] = {
            "state": "TASK_STATE_CANCELED",
            "timestamp": _format_utc_now_iso(),
        }
        return task

    def list_contexts(self) -> list[dict[str, Any]]:
        """Summarizes recorded chat tasks into `/lha/contexts` entries.

        Returns:
            Conversation summary dictionaries sorted newest first.
        """
        grouped: dict[str, dict[str, Any]] = {}
        for task in sorted(self.tasks.values(), key=_extract_task_updated_at):
            context_id = str(task.get("contextId") or "")
            if not context_id:
                continue
            entry = grouped.setdefault(
                context_id,
                {
                    "context_id": context_id,
                    "task_ids": [],
                    "updated_at": "",
                    "title": None,
                    "first_message": None,
                    "agent_key": None,
                    "insight_id": None,
                    "has_root_cause": False,
                },
            )
            if task_id := task.get("id"):
                entry["task_ids"].append(task_id)
            stamp = _extract_task_updated_at(task)
            entry["updated_at"] = max(entry["updated_at"], stamp)
            if entry["first_message"] is None:
                entry["first_message"] = _extract_task_first_message(task)
            if entry["agent_key"] is None:
                entry["agent_key"] = _extract_task_metadata(task, "agent_key")
            if entry["insight_id"] is None:
                entry["insight_id"] = _extract_task_metadata(task, "insight_id")
            if not entry["has_root_cause"]:
                entry["has_root_cause"] = _has_recorded_root_cause(task)
        for context_id, entry in grouped.items():
            if saved_title := self.titles.get(context_id, "").strip():
                entry["title"] = saved_title
        return sorted(
            grouped.values(), key=lambda e: e["updated_at"], reverse=True
        )

    def list_context_tasks(self, context_id: str) -> list[dict[str, Any]]:
        """Lists stored tasks for one conversation context, oldest first.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Deep-copied task dictionaries sorted by status timestamp ascending.
        """
        matching = [
            copy.deepcopy(task)
            for task in self.tasks.values()
            if str(task.get("contextId") or "") == context_id
        ]
        return sorted(matching, key=_extract_task_updated_at)

    def save_context_title(self, context_id: str, title: str) -> str:
        """Stores a user-chosen title for a conversation context.

        Args:
            context_id: Conversation context identifier.
            title: Candidate conversation title.

        Returns:
            Trimmed saved title.

        Raises:
            ValueError: If `context_id` or `title` is empty, or `title` exceeds
                `_CONTEXT_TITLE_MAX_LENGTH` characters.
        """
        if not context_id.strip():
            raise ValueError("context_id must not be empty.")
        cleaned = title.strip()
        if not cleaned:
            raise ValueError("The name of a chat cannot be empty.")
        if len(cleaned) > _CONTEXT_TITLE_MAX_LENGTH:
            raise ValueError(
                f"The name of a chat is longer than {_CONTEXT_TITLE_MAX_LENGTH} characters."
            )
        self.titles[context_id] = cleaned
        return cleaned

    def delete_context(self, context_id: str) -> int:
        """Deletes every task and saved title for a conversation context.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Number of deleted tasks.
        """
        if not context_id:
            return 0
        to_remove = [
            task_id
            for task_id, task in self.tasks.items()
            if str(task.get("contextId") or "") == context_id
        ]
        for task_id in to_remove:
            self.tasks.pop(task_id, None)
        self.titles.pop(context_id, None)
        return len(to_remove)


def _build_agent_card(base_url: str, a2a_app: str) -> dict[str, Any]:
    """Constructs the A2A agent card advertising supported interfaces.

    Args:
        base_url: Base URL where the mock server is hosted.
        a2a_app: Registered A2A application name.

    Returns:
        Agent card dictionary adhering to the A2A 1.0 specification.
    """
    return {
        "name": a2a_app,
        "description": (
            "The AQA mock chat. Canned prose over the real A2A wire, answering "
            "from the generated dataset."
        ),
        "version": "0.0.0-mock",
        "protocolVersion": A2A_PROTOCOL_VERSION,
        "supportedInterfaces": [
            {
                "url": f"{base_url}/a2a/{a2a_app}",
                "protocolBinding": A2A_PROTOCOL_BINDING,
                "protocolVersion": A2A_PROTOCOL_VERSION,
            }
        ],
        "capabilities": {"streaming": True},
        "defaultInputModes": ["text/plain"],
        "defaultOutputModes": ["text/plain"],
        "skills": [],
    }


# The v1.0 method names the client sends, and the v0.3 spelling the UI proxy
# still recognises, mapped onto what this server does about each.
A2A_STREAMING_METHODS = frozenset({"SendStreamingMessage", "message/stream"})
A2A_GET_TASK_METHODS = frozenset({"GetTask", "tasks/get"})
A2A_CANCEL_TASK_METHODS = frozenset({"CancelTask", "tasks/cancel"})


def _build_rpc_result(rpc_id: Any, result: Any) -> dict[str, Any]:
    return {"jsonrpc": "2.0", "id": rpc_id, "result": result}


def _build_rpc_error(rpc_id: Any, code: int, message: str) -> dict[str, Any]:
    return {
        "jsonrpc": "2.0",
        "id": rpc_id,
        "error": {"code": code, "message": message},
    }


def build_app(
    data: Dataset,
    *,
    app_name: str,
    latency_ms: int,
    seed_chats: bool = False,
) -> FastAPI:
    """Constructs and configures the mock FastAPI application.

    Args:
        data: Indexed mock dataset instance.
        app_name: Application name to advertise on ADK discovery routes.
        latency_ms: Delay in milliseconds between streamed A2A chat frames.
        seed_chats: Whether to pre-populate realistic date-grouped demo chats
            linked to the dataset's insights and investigations.

    Returns:
        Configured FastAPI application instance.
    """

    async def bring_up_to_date() -> AsyncIterator[None]:
        # Once per request, before any route reads: the clock is read here
        # and nowhere else, and the schedule is settled for that moment, so
        # every route describes the same investigations.
        now = _read_utc_clock()
        token = _REQUEST_CLOCK.set(now)
        try:
            data.settle_due(now)
            yield
        finally:
            _REQUEST_CLOCK.reset(token)

    app = FastAPI(
        title="AQA mock agent server",
        dependencies=[Depends(bring_up_to_date)],
    )
    chat = Chat(data, seed_chats=seed_chats)

    @app.get("/list-apps")
    async def list_apps() -> list[str]:
        # `tools/local_ui.sh` probes this both to detect a running server and to
        # check the app name it was told to use.
        return [app_name]

    # The dashboard drives its panels over the command routes, so the mock
    # serves the same paths the container does.
    @app.post(f"/{INVESTIGATIONS_LIST_ROUTE}")
    async def list_investigations(request: Request) -> dict[str, Any]:
        listed = _list_investigations(data, await _read_route_args(request))
        return {
            **listed,
            "investigations": [
                _show_alert(run) for run in listed.get("investigations") or []
            ],
        }

    @app.post(f"/{INVESTIGATIONS_STATS_ROUTE}")
    async def get_investigation_stats(request: Request) -> dict[str, Any]:
        return _get_investigation_stats(data, await _read_route_args(request))

    @app.post(f"/{INVESTIGATIONS_DAILY_ROUTE}")
    async def get_daily_trends(request: Request) -> dict[str, Any]:
        return _get_daily_trends(data, await _read_route_args(request))

    @app.post(f"/{INVESTIGATIONS_SCHEDULE_ROUTE}")
    async def schedule_investigation() -> dict[str, Any]:
        return _show_alert(_schedule_investigation(data))

    @app.post(f"/{INVESTIGATIONS_CANCEL_ROUTE}")
    async def cancel_investigation(request: Request) -> dict[str, Any]:
        args = await _read_route_args(request)
        return _show_alert(
            _cancel_investigation(data, str(args.get("investigation_id", "")))
        )

    @app.post(f"/{INVESTIGATIONS_GET_ROUTE}")
    async def get_investigation(request: Request) -> dict[str, Any]:
        args = await _read_route_args(request)
        return _show_alert(
            _get_investigation(data, str(args.get("investigation_id", "")))
        )

    @app.post(f"/{INSIGHTS_LIST_ROUTE}")
    async def list_insights(request: Request) -> dict[str, Any]:
        return _list_insights(data, await _read_route_args(request))

    @app.post(f"/{INSIGHTS_GET_ROUTE}")
    async def get_insight(request: Request) -> dict[str, Any]:
        return _get_insight(data, await _read_route_args(request))

    @app.post(f"/{INSIGHTS_DISMISS_ROUTE}")
    async def dismiss_insight(request: Request) -> dict[str, Any]:
        return _dismiss_insight(data, await _read_route_args(request))

    @app.post(f"/{INSIGHTS_MERGE_ROUTE}")
    async def merge_insight(request: Request) -> dict[str, Any]:
        return _merge_insight(data, await _read_route_args(request))

    @app.post(f"/{INSIGHTS_UNSEEN_ROUTE}")
    async def count_unseen_insights(request: Request) -> dict[str, Any]:
        return _count_unseen_insights(data, await _read_route_args(request))

    @app.post(f"/{GOAL_GET_ROUTE}")
    async def get_goal() -> dict[str, Any]:
        return _get_goal(data)

    @app.post(f"/{GOAL_SET_ROUTE}")
    async def set_goal(request: Request) -> dict[str, Any]:
        return _set_goal(data, await _read_route_args(request))

    @app.post(f"/{GOAL_VERSIONS_ROUTE}")
    async def route_list_goal_versions() -> dict[str, Any]:
        return _list_goal_versions(data)

    @app.post(f"/{MEMORIES_LIST_ROUTE}")
    async def list_memories() -> dict[str, Any]:
        return _list_memories(data)

    @app.post(f"/{MEMORIES_DELETE_ROUTE}")
    async def delete_memory(request: Request) -> dict[str, Any]:
        return _delete_memory(data, await _read_route_args(request))

    @app.post(f"/{INVESTIGATION_TRAJECTORIES_LIST_ROUTE}")
    async def list_investigation_trajectories(
        request: Request,
    ) -> dict[str, Any]:
        return _list_investigation_trajectories(
            data, await _read_route_args(request)
        )

    @app.post(f"/{TRAJECTORY_BUNDLE_ROUTE}")
    async def get_trajectory_bundle(request: Request) -> dict[str, Any]:
        return _get_trajectory_bundle(data, await _read_route_args(request))

    @app.post(f"/{TRAJECTORY_ATTACHMENT_ROUTE}")
    async def get_trajectory_attachment(request: Request) -> dict[str, Any]:
        return _get_trajectory_attachment(data, await _read_route_args(request))

    @app.post(f"/{HEALTH_ROUTE}")
    async def get_ambient_health() -> dict[str, Any]:
        return _get_ambient_health(data)

    @app.post(f"/{AGENTS_LIST_ROUTE}")
    async def list_agents() -> dict[str, Any]:
        return _list_agents(data)

    @app.post(f"/{AGENTS_ATTACH_ROUTE}")
    async def attach_agent(request: Request) -> dict[str, Any]:
        return _attach_agent(data, await _read_route_args(request))

    @app.post(f"/{SOURCE_ROUTE}")
    async def get_source_snapshot() -> dict[str, Any]:
        return _get_source_snapshot(data)

    @app.post(f"/{CONFIG_ROUTE}")
    async def show_config() -> dict[str, Any]:
        # Says the data is generated, so the dashboard shows it is demo data.
        return {**_show_config(data), "demo": True}

    # The chat agent's name is its callers' business, not this server's, so it
    # is a path parameter rather than a hand-copy of `CHAT_A2A_APP`.
    # `tools/test_mock_aqa.py` pins the real name against these routes.
    @app.get("/a2a/{a2a_app}/.well-known/agent-card.json")
    async def get_a2a_agent_card(
        a2a_app: str, request: Request
    ) -> dict[str, Any]:
        return _build_agent_card(str(request.base_url).rstrip("/"), a2a_app)

    @app.post("/a2a/{a2a_app}")
    async def dispatch_a2a_rpc(a2a_app: str, request: Request) -> Any:
        body = await _read_route_args(request)
        rpc_id = body.get("id")
        method = str(body.get("method") or "")
        raw_params = body.get("params")
        params: dict[str, Any] = (
            raw_params if isinstance(raw_params, dict) else {}
        )

        if method in A2A_STREAMING_METHODS:
            message = params.get("message")
            if not isinstance(message, dict):
                return JSONResponse(
                    _build_rpc_error(
                        rpc_id, -32602, "params.message is required"
                    )
                )
            results = chat.run_turn(message)

            async def stream() -> AsyncIterator[bytes]:
                for index, result in enumerate(results):
                    # Paced rather than dumped: the typing indicator, the
                    # mid-turn cancel and the queue all only exist between
                    # frames, and a stream that arrives at once has no between.
                    if latency_ms and index:
                        await asyncio.sleep(latency_ms / 1000)
                    yield _format_sse_frame(
                        _build_rpc_result(rpc_id, result)
                    ).encode()

            return StreamingResponse(stream(), media_type="text/event-stream")

        if method in A2A_GET_TASK_METHODS:
            task = chat.tasks.get(str(params.get("id") or ""))
            if task is None:
                return JSONResponse(
                    _build_rpc_error(rpc_id, -32001, "Task not found")
                )
            return JSONResponse(_build_rpc_result(rpc_id, task))

        if method in A2A_CANCEL_TASK_METHODS:
            task = chat.cancel(str(params.get("id") or ""))
            if task is None:
                return JSONResponse(
                    _build_rpc_error(rpc_id, -32001, "Task not found")
                )
            return JSONResponse(_build_rpc_result(rpc_id, task))

        # Resubscribe included: nothing calls it, and an error names the gap
        # where an empty stream would read as a turn that never answered.
        return JSONResponse(
            _build_rpc_error(
                rpc_id, -32601, f"{method!r} is not mocked by the AQA chat."
            )
        )

    @app.get("/lha/contexts")
    async def list_chat_contexts() -> dict[str, Any]:
        return {"contexts": chat.list_contexts()}

    @app.get("/lha/contexts/{context_id}/tasks")
    async def list_chat_context_tasks(context_id: str) -> dict[str, Any]:
        return {"tasks": chat.list_context_tasks(context_id)}

    @app.put("/lha/contexts/{context_id}/title")
    async def save_chat_context_title(context_id: str, request: Request) -> Any:
        body = await _read_route_args(request)
        raw_title = body.get("title")
        if not isinstance(raw_title, str):
            return JSONResponse(
                {"error": "The name of a chat cannot be empty."},
                status_code=400,
            )
        try:
            saved = chat.save_context_title(context_id, raw_title)
        except ValueError as exc:
            return JSONResponse({"error": str(exc)}, status_code=400)
        return {"title": saved}

    @app.delete("/lha/contexts/{context_id}")
    async def delete_chat_context(context_id: str) -> dict[str, Any]:
        return {"deleted": chat.delete_context(context_id)}

    @app.get("/healthz")
    async def get_liveness() -> dict[str, Any]:
        return {
            "status": "ok",
            "runs": len(data.runs),
            "insights": len(data.insights),
            "generated_at": data.generated_at,
        }

    @app.exception_handler(404)
    def handle_not_found(request: Request, exc: Any) -> JSONResponse:
        return JSONResponse(
            status_code=404,
            content={
                "error": f"{request.url.path} is not part of the mocked AQA surface.",
                "served": [
                    "/list-apps",
                    "/health",
                    "/source",
                    "/investigations/...",
                    "/investigation_trajectories/...",
                    "/trajectories/...",
                    "/insights/...",
                    "/documents/...",
                    "/config",
                    "/agents/list",
                    "/agents/attach",
                    "/a2a/<chat app>",
                    "/a2a/<chat app>/.well-known/agent-card.json",
                    "/lha/contexts/...",
                    "/healthz",
                ],
            },
        )

    return app


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Serve a generated AQA dataset over the agent's command and A2A routes."
    )
    parser.add_argument(
        "--dataset",
        default="scratch/mock_aqa.json",
        help="dataset from tools/mock_aqa_data.py (default: %(default)s).",
    )
    parser.add_argument("--port", type=int, default=8000, help="listen port.")
    parser.add_argument("--host", default="127.0.0.1", help="listen address.")
    parser.add_argument(
        "--app",
        default="mock_aqa",
        help="app name /list-apps reports; local_ui.sh checks it against ADK_APP.",
    )
    parser.add_argument(
        "--latency-ms",
        type=int,
        default=120,
        help="delay between streamed A2A chat frames.",
    )
    parser.add_argument(
        "--settle-seconds",
        type=int,
        default=SETTLE_SECONDS,
        help="how long an investigation started from the dashboard stays "
        "pending before it finishes; 0 leaves it pending forever, and keeps "
        "no schedule either (default: %(default)s).",
    )
    parser.add_argument(
        "--no-schedule",
        action="store_true",
        help="hold the dataset still: start no investigation at the times "
        "of the schedule, and judge the health of the schedule for the "
        "moment the file was generated, so the verdict does not change with "
        "the time of day or with the time the file is loaded. An investigation started from the dashboard still "
        "finishes after --settle-seconds.",
    )
    parser.add_argument(
        "--seed-chats",
        action="store_true",
        help="pre-populate realistic date-grouped demo chats linked to the "
        "dataset's insights and investigations.",
    )
    args = parser.parse_args(argv)

    path = pathlib.Path(args.dataset)
    if not path.exists():
        parser.error(
            f"{path} not found -- generate it first:\n"
            f"  python tools/mock_aqa_data.py --out {path}"
        )
    # Built here, before the server listens: a dataset whose schedule is kept
    # loads the generator and fills the times it missed, which takes seconds.
    data = Dataset.load(
        path,
        settle_seconds=args.settle_seconds,
        keep_schedule=not args.no_schedule,
    )

    import uvicorn

    age = _render_age_warning(data.generated_at)
    print(
        f"AQA mock on http://{args.host}:{args.port} (app: {args.app})\n"
        f"  {path}: {len(data.runs)} runs, {len(data.insights)} insights, "
        f"{len(data.occurrences)} occurrences{age}\n"
        f"  point the dashboard at it:\n"
        f"    ADK_URL=http://{args.host}:{args.port} ADK_APP={args.app} "
        f"tools/local_ui.sh",
        file=sys.stderr,
    )
    uvicorn.run(
        build_app(
            data,
            app_name=args.app,
            latency_ms=args.latency_ms,
            seed_chats=args.seed_chats,
        ),
        host=args.host,
        port=args.port,
        log_level="warning",
    )
    return 0


def _render_age_warning(generated_at: str) -> str:
    """Formats an age warning string if the dataset generation timestamp is stale.

    Args:
        generated_at: ISO timestamp when the dataset was generated.

    Returns:
        Warning message string, or empty string if recent, absent or not a
        timestamp.
    """
    if not generated_at:
        return ""
    generated = _parse_instant(generated_at)
    if generated is None:
        return ""
    hours = (_read_request_clock() - generated).total_seconds() / 3600
    if hours < 12:
        return ""
    return f"\n  WARNING: generated {hours / 24:.1f} day(s) ago; regenerate for fresh dates"


if __name__ == "__main__":
    raise SystemExit(main())
