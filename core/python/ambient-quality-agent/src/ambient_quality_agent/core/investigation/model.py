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

"""The investigation registry, over its BigQuery table.

The investigation table shared by scheduling and execution:
1. `create_investigation` creates a new investigation record with the initial configuration.
2. `update_investigation` in execution records the updated state of the investigation,
   and `append_investigation_event` the events the graph emits.

A cancel is a status (`cancel_investigation`), and these two enforce it: each
reads the stored record first and raises `InvestigationCancelledError` for an
investigation a user has cancelled, so a running investigation stops at its
next write, whether it runs as a durable job or a sync-mode thread.

Every function here is async, except `append_investigation_event`, which the
graph's nodes call from their own thread: synchronous BigQuery calls are
offloaded to threads with `asyncio.to_thread` to avoid blocking the ADK event
loop.

This module also hosts the read tools (`list_investigations` /
`get_investigation`) that surface the registry to the agent, `format_investigation`,
the presentation view both return, and `cancel_investigation`, which the
dashboard and the CLI call through the `investigations/cancel` route.

Concurrency: an investigation is written as a full object; last writer wins.
"""

from __future__ import annotations

import asyncio
import datetime as dt
import json
import logging
from collections.abc import Callable, Sequence
from typing import Any
from urllib.parse import urlparse

from ambient_quality_agent import providers
from ambient_quality_agent.core.session_state import ADKStateLike, LaunchContext
from ambient_quality_agent.tools.investigations.models import (
    IN_FLIGHT_STATUSES,
    STAGE_EVENT_SOURCE,
    TERMINAL_STATUSES,
    Investigation,
    InvestigationCancelledError,
    InvestigationCounters,
    InvestigationEvent,
    InvestigationStatus,
    StageProgress,
    list_snapshot_fields,
    parse_trigger_class,
)
from ambient_quality_agent.tools.investigations.store import (
    DEFAULT_LIST_LIMIT,
    InvestigationStore,
)
from ambient_quality_agent.tools.orchestrator.paging import (
    encode_page_token,
    resolve_page_offset,
)
from ambient_quality_agent.tools.source_code import reader as source_reader
from ambient_quality_shared import alerts
from ambient_quality_shared.protocol import ERROR_NO_INVESTIGATION_FOUND_PREFIX
from pydantic import ValidationError

logger = logging.getLogger(__name__)

# Re-exported so callers keep importing the investigation vocabulary from the registry
# they use it with; the models live under `tools/` beside the store that
# persists them (as the insight models do).
__all__ = [
    "ADKStateLike",
    "Investigation",
    "InvestigationCancelledError",
    "InvestigationEvent",
    "InvestigationStatus",
    "append_investigation_event",
    "build_deployments",
    "cancel_investigation",
    "create_investigation",
    "create_investigation_if_new",
    "fail_overdue_scheduled_investigations",
    "fail_stale_pending_investigations",
    "format_investigation",
    "get_investigation",
    "get_investigation_stats",
    "get_stored_investigation",
    "list_investigations",
    "list_stored_investigation_page",
    "list_stored_investigations",
    "store_factory",
    "update_investigation",
]

CANCELLED_EVENT_TEXT = "**Cancelled:** _A user cancelled this investigation._\n"
"""Event recorded on a cancelled investigation, so its event ledger says why it
ended."""

_GCS_CONSOLE_BASE = "https://console.cloud.google.com/storage/browser/_details"
"""Base URL for the Cloud console object-details page (see `_build_gcs_console_url`)."""

MAX_INVESTIGATIONS_PAGE_SIZE = 100
"""Maximum page size allowed for `list_investigations`.

A larger request is cut to it; a caller reads further with
``next_page_token``.
"""


store_factory: Callable[[ADKStateLike], InvestigationStore] = (
    providers.build_unbound_provider("store_factory")
)
"""Swappable seam; tests replace it with an in-memory store, and standalone mode
with `standalone.InMemoryInvestigationStore`.

Typed to `InvestigationStore`, the contract, rather than to the BigQuery class
that implements it -- so a store that keeps an investigation some other way is installable
here without inheriting machinery it will never call."""


async def create_investigation(
    state: ADKStateLike, record: Investigation
) -> Investigation:
    """Persists a new investigation with its input parameters and returns it.

    Args:
        state: State dictionary to access the investigation store.
        record: Investigation record to insert.

    Returns:
        The inserted `Investigation`.
    """
    await asyncio.to_thread(lambda: store_factory(state).append(record))
    return record


async def create_investigation_if_new(
    state: ADKStateLike, record: Investigation
) -> bool:
    """Persists a new investigation, unless its trigger already created it.

    Args:
        state: State dictionary to access the investigation store.
        record: Investigation record to insert, with its final ID.

    Returns:
        True when stored; False for a repeated delivery of its trigger.
    """
    return await asyncio.to_thread(
        lambda: store_factory(state).create_if_new(record)
    )


async def get_stored_investigation(
    state: ADKStateLike, investigation_id: str
) -> Investigation | None:
    """Returns one investigation with its events, or `None` if not found.

    Args:
        state: State dictionary to access the investigation store.
        investigation_id: Unique identifier of the investigation.

    Returns:
        The matching `Investigation`, or None if not found.
    """
    return await asyncio.to_thread(
        lambda: store_factory(state).get(investigation_id)
    )


async def list_stored_investigations(
    state: ADKStateLike,
    status: InvestigationStatus | None = None,
    *,
    window_start: str | None = None,
    window_end: str | None = None,
) -> list[Investigation]:
    """Returns recent investigations ordered oldest first, excluding events.

    Args:
        state: State dictionary to access the investigation store.
        status: Optional filter by investigation status.
        window_start: Optional ISO instant filtering investigations whose window
            closed at or after it.
        window_end: Optional ISO instant filtering investigations whose window
            closed at or before it.

    Returns:
        List of recent `Investigation` records matching the criteria.
    """
    return await asyncio.to_thread(
        lambda: store_factory(state).list_recent(
            status=status, window_start=window_start, window_end=window_end
        )
    )


async def list_stored_investigation_page(
    state: ADKStateLike,
    statuses: Sequence[InvestigationStatus] | None = None,
    *,
    limit: int = DEFAULT_LIST_LIMIT,
    offset: int = 0,
    window_start: str | None = None,
    window_end: str | None = None,
) -> tuple[list[Investigation], int]:
    """Returns one page of investigations, excluding events, and the count of all that match.

    Args:
        state: State dictionary to access the investigation store.
        statuses: Optional investigation statuses to keep.
        limit: Maximum number of investigations to return.
        offset: Number of matching investigations to skip, newest first.
        window_start: Optional ISO instant filtering investigations whose window
            closed at or after it.
        window_end: Optional ISO instant filtering investigations whose window
            closed at or before it.

    Returns:
        Tuple of (the page of `Investigation` records ordered oldest first,
        the number of investigations matching the criteria across all pages).
    """
    return await asyncio.to_thread(
        lambda: store_factory(state).list_recent_page(
            statuses=statuses,
            limit=limit,
            offset=offset,
            window_start=window_start,
            window_end=window_end,
        )
    )


async def get_last_finished_window_end(
    state: ADKStateLike, agent_key: str
) -> str | None:
    """Returns the window end timestamp of the most recent finished ambient investigation.

    Args:
        state: State dictionary to access the investigation store.
        agent_key: Key the agent's investigations are recorded under.

    Returns:
        ISO-8601 window end timestamp string, or None if no completed ambient
        investigations exist.
    """
    return await asyncio.to_thread(
        lambda: store_factory(state).get_last_finished_window_end(agent_key)
    )


async def fail_stale_pending_investigations(
    state: ADKStateLike, *, lease_minutes: int
) -> list[str]:
    """Marks investigations left `pending` longer than `lease_minutes` as failed.

    Args:
        state: State dictionary to access the investigation store.
        lease_minutes: Maximum minutes an investigation may stay pending before
            failing.

    Returns:
        List of investigation IDs transitioned to `FAILED`.
    """
    if lease_minutes <= 0:
        return []
    stale_ids = await asyncio.to_thread(
        lambda: store_factory(state).list_stale_pending(
            lease_minutes=lease_minutes
        )
    )
    failed: list[str] = []
    for investigation_id in stale_ids:
        updated = await update_investigation(
            state,
            investigation_id,
            status=InvestigationStatus.FAILED,
            error=(
                f"left pending for over {lease_minutes} minute(s) with no update "
                "(a crashed job or a lost long-running query)"
            ),
        )
        if updated is not None:
            failed.append(investigation_id)
    return failed


async def fail_overdue_scheduled_investigations(
    state: ADKStateLike, *, grace_minutes: int, keep: str | None = None
) -> list[str]:
    """Marks scheduled investigations whose trigger is overdue by over `grace_minutes` as failed.

    A scheduled investigation waits for a delayed Cloud Task. If that task was
    deleted or never fired, nothing else would transition the investigation out
    of `SCHEDULED`.

    Args:
        state: State dictionary to access the investigation store.
        grace_minutes: Minutes past `due_at` a scheduled investigation may wait.
        keep: Investigation ID to leave alone (the one whose trigger is firing
            right now, however late).

    Returns:
        List of investigation IDs transitioned to `FAILED`.
    """
    overdue_ids = await asyncio.to_thread(
        lambda: store_factory(state).list_overdue_scheduled(
            grace_minutes=grace_minutes
        )
    )
    failed: list[str] = []
    for investigation_id in overdue_ids:
        if investigation_id == keep:
            continue
        updated = await update_investigation(
            state,
            investigation_id,
            status=InvestigationStatus.FAILED,
            error=(
                f"its delayed trigger did not fire within {grace_minutes} "
                "minute(s) of the due time (the Cloud Task was deleted or "
                "never dispatched)"
            ),
        )
        if updated is not None:
            failed.append(investigation_id)
    return failed


async def update_investigation(
    state: ADKStateLike, investigation_id: str, **changes: Any
) -> Investigation | None:
    """Applies updates to an existing investigation and returns the updated record.

    Reads the investigation first; updating a non-existent investigation is a
    no-op returning None. When status changes to a terminal state, sets
    `finished_at` automatically unless explicitly provided. A cancelled
    investigation takes no further update.

    Args:
        state: State dictionary to access the investigation store.
        investigation_id: Unique identifier of the investigation.
        **changes: Keyword arguments matching `Investigation` field names.

    Returns:
        Updated `Investigation`, or None if `investigation_id` was not found.

    Raises:
        InvestigationCancelledError: If a user has cancelled the investigation.
        ValueError: If a change key does not match a known snapshot field.
        pydantic.ValidationError: If an update value fails schema validation.
    """
    unknown = set(changes) - set(list_snapshot_fields())
    if unknown:
        raise ValueError(
            f"cannot persist unknown investigation field(s): {sorted(unknown)}"
        )
    return await asyncio.to_thread(
        lambda: _apply_and_append(state, investigation_id, changes)
    )


def _apply_and_append(
    state: ADKStateLike, investigation_id: str, changes: dict[str, Any]
) -> Investigation | None:
    """Reads an investigation, applies updates, and appends the newest snapshot.

    Args:
        state: State dictionary to access the investigation store.
        investigation_id: Unique identifier of the investigation.
        changes: Dictionary of validated field updates.

    Returns:
        Updated `Investigation`, or None if the investigation was not found.

    Raises:
        InvestigationCancelledError: If a user has cancelled the investigation.
    """
    store = store_factory(state)
    # Events are not fetched: they are rows of their own and are never rewritten
    # by a snapshot, so carrying them through the update would be dead weight.
    record = store.get(investigation_id, include_events=False)
    if record is None:
        return None
    _raise_if_cancelled(record)
    if (
        changes.get("status") in TERMINAL_STATUSES
        and "finished_at" not in changes
    ):
        changes = {
            **changes,
            "finished_at": dt.datetime.now(tz=dt.UTC).isoformat(),
        }
    # Revalidated, not `model_copy(update=...)`: that assigns a caller's plain
    # dict into a typed field, and pydantic only warns, at write time.
    updated = Investigation.model_validate({**record.model_dump(), **changes})
    store.append(updated)
    return updated


def append_investigation_event(
    store: InvestigationStore,
    investigation_id: str,
    text: str,
    *,
    source: str = "",
) -> None:
    """Records an event a running investigation emits.

    The graph's event writes go through here, so that, like
    `update_investigation`, each one first checks whether a user has cancelled
    the investigation. Its stage rows are among them: a sweep writes one after
    every page (`_sweep.SweepProgress`), which is how it stops within a page of
    a cancel, in a durable job and a sync-mode thread alike.

    Args:
        store: Investigation store holding the investigation.
        investigation_id: Unique identifier of the investigation.
        text: The event's text.
        source: Emitting node name, or the stage source.

    Raises:
        InvestigationCancelledError: If a user has cancelled the investigation.
    """
    record = store.get(investigation_id, include_events=False)
    if record is not None:
        _raise_if_cancelled(record)
    if source == STAGE_EVENT_SOURCE:
        try:
            payload = json.loads(text)
        except ValueError:
            payload = None
        store.save_progress(
            investigation_id,
            payload if isinstance(payload, dict) else {"text": text},
        )
        return
    store.append_warning(investigation_id, text, source=source)


def _raise_if_cancelled(record: Investigation) -> None:
    """Refuses a write for an investigation a user has cancelled.

    The one place the cancel is enforced: `cancel_investigation` only records
    the status, and every later write the investigation makes stops here.

    Args:
        record: The investigation's stored record, read just before the write.

    Raises:
        InvestigationCancelledError: If the investigation is cancelled.
    """
    if record.status == InvestigationStatus.CANCELLED:
        raise InvestigationCancelledError(
            f"investigation {record.investigation_id} was cancelled"
        )


def _format_alert(record: Investigation) -> dict[str, Any] | None:
    """Builds the alert an investigation raised, as the dashboard shows it.

    The decision is the one the engine logs when the investigation finishes
    (`alerts.resolve_alert`), read from the record: whether an email follows
    depends on the alert policy of the deployment, which the record does not
    know.

    Args:
        record: Source investigation record.

    Returns:
        Dictionary with the "reason" and the "count" it is about, or None for
        an investigation that raises no alert or has not finished.
    """
    counters = InvestigationCounters.model_validate(
        record.counters
    ).model_dump()
    reason, count = alerts.resolve_alert(
        record.status, counters, record.trigger_type or ""
    )
    return {"reason": reason, "count": count} if reason else None


def format_investigation(
    record: Investigation, stage_event: InvestigationEvent | None = None
) -> dict[str, Any]:
    """Build a compact, chat-friendly dictionary view of an investigation record.

    Derives presentation fields such as `report_console_url`, lifts outcome tallies
    to the top level for dashboards, and populates zero-default counter maps.

    Stage events say how far a running investigation got, and only the newest
    says anything: `events` and the summary leave them out, and `progress`
    carries the newest for as long as the investigation is in flight.

    Args:
        record: Source investigation record.
        stage_event: The investigation's newest stage event, for a record read
            without its events; a record read with them supplies its own.

    Returns:
        Serialized dictionary representation of the investigation record.
    """
    events = [e for e in record.events if e.source != STAGE_EVENT_SOURCE]
    stages = [e for e in record.events if e.source == STAGE_EVENT_SOURCE]
    if stage_event is None and stages:
        stage_event = stages[-1]
    elapsed: float | None = None
    if record.finished_at is not None:
        elapsed = (
            dt.datetime.fromisoformat(record.finished_at)
            - dt.datetime.fromisoformat(record.created_at)
        ).total_seconds()
    summary = record.summary or {}
    return {
        "investigation_id": record.investigation_id,
        "status": record.status,
        "observed_agent_key": record.observed_agent_key,
        "trigger_type": record.trigger_type,
        "window_start": record.window_start,
        "window_end": record.window_end,
        "due_at": record.due_at,
        "budget_per_metric": record.budget_per_metric,
        "custom_overrides": record.custom_overrides.model_dump()
        if record.custom_overrides
        else None,
        "created_at": record.created_at,
        "updated_at": record.updated_at,
        "finished_at": record.finished_at,
        "elapsed_seconds": elapsed,
        "rca_status": summary.get("rca_status"),
        "metrics_passed": summary.get("metrics_passed"),
        "metrics_failed": summary.get("metrics_failed"),
        "metrics_errored": summary.get("metrics_errored"),
        "counters": InvestigationCounters.model_validate(
            record.counters
        ).model_dump(),
        "events": [e.model_dump(mode="json") for e in events],
        "warnings": [e.model_dump(mode="json") for e in events],
        "progress": _format_progress(stage_event, record.investigation_id)
        if stage_event is not None and record.status in IN_FLIGHT_STATUSES
        else None,
        "summary": _format_summary(record, events),
        "error": record.error,
        "alert": _format_alert(record),
        "idempotency_key": record.idempotency_key,
    }


def _format_progress(
    stage_event: InvestigationEvent, investigation_id: str
) -> dict[str, Any] | None:
    """Reads how far an investigation got off its newest stage event.

    Args:
        stage_event: The stage event, whose text is a `StageProgress` in JSON.
        investigation_id: The investigation it belongs to, for the log: a
            copy nested in a record carries none of its own.

    Returns:
        The progress's fields, those it has, and the time it was written as
        ``updated_at``; None for an event whose text is not a progress record.
    """
    try:
        progress = StageProgress.model_validate_json(stage_event.text)
    except ValidationError:
        logger.warning(
            "investigations: skipped a stage event of %s that is not a "
            "progress record",
            investigation_id,
        )
        return None
    return {
        **progress.model_dump(exclude_none=True),
        "updated_at": stage_event.created_at,
    }


def _format_summary(
    record: Investigation, events: list[InvestigationEvent]
) -> dict[str, Any] | None:
    """Format stored summary with progress events and console URL.

    Args:
        record: Target investigation record.
        events: The record's events, less its stage events.

    Returns:
        Summary dictionary with reattached events and console URL, or None if empty.
    """
    summary = record.summary
    texts = [e.text for e in events]
    if not summary:
        return {"events": texts} if texts else summary
    view = dict(summary)
    if texts:
        view["events"] = texts
    if console_url := _build_gcs_console_url(
        summary.get("report_gcs_uri") or ""
    ):
        view["report_console_url"] = console_url
    return view


def _build_gcs_console_url(gcs_uri: str) -> str:
    """Convert a `gs://bucket/object` URI to a Cloud console browser URL.

    Args:
        gcs_uri: Google Cloud Storage URI string.

    Returns:
        Google Cloud console object details URL, or empty string if invalid.
    """
    parsed = urlparse(gcs_uri)
    if parsed.scheme != "gs" or not parsed.netloc:
        return ""
    object_path = parsed.path.lstrip("/")
    return f"{_GCS_CONSOLE_BASE}/{parsed.netloc}/{object_path}"


# --------------------------------------------------------------------------- #
# Chat-facing read tools                                                       #
# --------------------------------------------------------------------------- #


def _parse_statuses(
    status: str,
) -> tuple[list[InvestigationStatus] | None, str | None]:
    """Parses a status filter string into InvestigationStatus values.

    An empty string or "all" applies no filter. Several status names are
    separated by commas and accepted case-insensitively. Unrecognized values
    return an error to prevent serving an unfiltered list for a misspelled
    filter.

    Args:
        status: Status names to filter by, "all", or an empty string.

    Returns:
        A tuple of (statuses, error_message). On success, error_message is
        None. When filtering is disabled, statuses is None.
    """
    names = [name.strip().lower() for name in (status or "").split(",")]
    names = [name for name in names if name]
    if names in ([], ["all"]):
        return None, None
    try:
        return list(dict.fromkeys(InvestigationStatus(n) for n in names)), None
    except ValueError:
        allowed = ", ".join(s.value for s in InvestigationStatus)
        return None, f"invalid status {status!r}; expected one of: {allowed}."


def _resolve_page_size(requested: int) -> int:
    """Resolves the page size for an investigation list.

    Values less than or equal to zero use `DEFAULT_LIST_LIMIT`. Values
    exceeding `MAX_INVESTIGATIONS_PAGE_SIZE` are clamped to that maximum.

    Args:
        requested: Requested number of investigations per page.

    Returns:
        The resolved page size integer.
    """
    if requested <= 0:
        return DEFAULT_LIST_LIMIT
    return min(requested, MAX_INVESTIGATIONS_PAGE_SIZE)


async def list_investigations(
    tool_context: LaunchContext,
    *,
    window_start: str = "",
    window_end: str = "",
    status: str = "",
    page_size: int = 0,
    page_token: str = "",
    page: int = 0,
) -> dict[str, Any]:
    """Returns one page of investigations with their summaries and without events.

    Pages run from the newest investigation to the oldest; inside a page the
    investigations are ordered oldest first. The filters apply before the
    page, so a wide period returns its most recent page first, and ``total``
    counts every match; use `get_investigation_stats` to aggregate across an
    entire period.

    An investigation still pending or running carries `progress` once it has
    reported a stage, and null before: the stage it is in and its counts so
    far, such as
    ``{"stage": "Session review", "evaluated": 45, "total": 205,
    "findings": 12, "updated_at": ...}``.

    Args:
        tool_context: Launch context providing access to execution state.
        window_start: ISO instant lower bound on `window_end`; empty for no
            lower bound.
        window_end: ISO instant upper bound on `window_end`; empty for no upper
            bound.
        status: Keep only investigations whose current status is this one:
            ``scheduled``, ``pending``, ``running``, ``done``, ``failed``,
            ``skipped`` or ``cancelled``. Several statuses are separated by
            commas: ``pending,running,scheduled`` returns every investigation
            still in flight. Empty (the default) or ``all`` returns every
            status.
        page_size: Investigations per page, 1 to 100; 0 (the default) returns
            50.
        page_token: Opaque token from a previous call's ``next_page_token``;
            omit for the first page, which holds the newest investigations.
        page: A 1-based page number of ``page_size`` investigations, for a
            caller that addresses a page directly, such as a dashboard URL
            that names one. Ignored when ``page_token`` is set; 0 (the
            default) is the first page.

    Returns:
        Dictionary with the ``investigations`` list, ``total`` (the number of
        investigations matching the filters across all pages) and
        ``next_page_token`` (null on the last page); or with ``error`` if
        `status` names an unknown status or the read fails.
    """
    wanted, error = _parse_statuses(status)
    if error:
        return {"investigations": [], "error": error}
    limit = _resolve_page_size(page_size)
    offset = resolve_page_offset(page_token, page, limit)
    try:
        records, total = await list_stored_investigation_page(
            tool_context.state,
            wanted,
            limit=limit,
            offset=offset,
            window_start=window_start or None,
            window_end=window_end or None,
        )
    except Exception as exc:
        return {
            "investigations": [],
            "error": f"failed to list investigations: {exc}",
        }
    in_flight = [
        r.investigation_id for r in records if r.status in IN_FLIGHT_STATUSES
    ]
    try:
        stages = (
            await asyncio.to_thread(
                lambda: store_factory(
                    tool_context.state
                ).list_latest_stage_events(in_flight)
            )
            if in_flight
            else []
        )
    except Exception:
        # A row reads well without its stage, so losing them must not lose the
        # list.
        logger.warning(
            "investigations: could not read the stage events", exc_info=True
        )
        stages = []
    by_id = {e.investigation_id: e for e in stages}
    next_offset = offset + len(records)
    return {
        "investigations": [
            format_investigation(r, by_id.get(r.investigation_id))
            for r in records
        ],
        "total": total,
        "next_page_token": (
            encode_page_token(next_offset) if next_offset < total else None
        ),
    }


async def get_investigation_stats(
    tool_context: LaunchContext,
    *,
    window_start: str = "",
    window_end: str = "",
    trigger: str = "",
) -> dict[str, Any]:
    """Returns counter totals summed across all matching investigations.

    Unlike `list_investigations`, sums across all matching rows in the store
    rather than a single page. ``window`` reports both the requested bounds
    (``start``, ``end``) and the ``window_end`` span actually covered by the
    counted investigations (``covered_start``, ``covered_end``).

    The ``trajectories_*`` sums count the reviewed samples, which weighted
    sampling fills with risky trajectories on purpose, so their pass rate is
    not that of all traffic. The ``estimated_trajectories_*`` sums estimate
    all traffic (estimated passed over estimated passed plus failed), but
    only over the investigations that recorded estimates, so they must not be
    compared with the sample sums.

    Args:
        tool_context: Launch context providing access to execution state.
        window_start: ISO instant lower bound on `window_end`; empty for no
            lower bound.
        window_end: ISO instant upper bound on `window_end`; empty for no upper
            bound.
        trigger: Which investigations to total, by how they were started:
            ``ambient`` for the automatic ones (scheduled, or started by an
            update of the observed agent), ``non_ambient`` for the ones a
            person started on demand (manual or custom), or empty for all.
            An on-demand investigation can read conversations an automatic
            one already read, so totals of all count those twice.

    Returns:
        Dictionary with ``stats`` (one entry per `InvestigationCounters` field
        plus ``investigations``) and ``window``, or with ``error`` if
        `trigger` is not one of its values or the read fails.
    """
    window: dict[str, Any] = {
        "start": window_start or None,
        "end": window_end or None,
        "covered_start": None,
        "covered_end": None,
    }
    ambient, error = parse_trigger_class(trigger)
    if error:
        return {"stats": {}, "window": window, "error": error}
    try:
        stats, covered = await asyncio.to_thread(
            lambda: store_factory(tool_context.state).sum_counters(
                window_start=window_start or None,
                window_end=window_end or None,
                ambient=ambient,
            )
        )
    except Exception as exc:
        return {
            "stats": {},
            "window": window,
            "error": f"failed to total the investigations: {exc}",
        }
    window["covered_start"] = covered.get("start")
    window["covered_end"] = covered.get("end")
    return {"stats": stats, "window": window}


_DEPLOYMENT_MATCH_WINDOW = dt.timedelta(minutes=15)
"""Maximum gap between an update trigger and a published source snapshot for
both to be treated as the same deployment."""


def _parse_utc_instant(stamp: str | None) -> dt.datetime | None:
    """Parses an ISO 8601 timestamp into a UTC-aware datetime.

    Args:
        stamp: ISO 8601 timestamp string or None.

    Returns:
        UTC-aware datetime, or None if absent or unparseable.
    """
    if not stamp:
        return None
    try:
        moment = dt.datetime.fromisoformat(stamp)
    except ValueError:
        return None
    if moment.tzinfo is None:
        return moment.replace(tzinfo=dt.UTC)
    return moment.astimezone(dt.UTC)


def build_deployments(
    update_timestamps: Sequence[str],
    snapshot_deployments: Sequence[dict[str, str | None]],
) -> list[dict[str, str | None]]:
    """Merges update-trigger timestamps with published source snapshot metadata.

    Each update trigger (`task_fire` / `update`) is matched to the closest
    unmatched source snapshot within `_DEPLOYMENT_MATCH_WINDOW` so one
    deployment carries both its exact trigger instant and its revision ID.
    Unmatched update triggers keep a `None` revision; unmatched snapshots keep
    their own `created_at` and `revision`.

    Args:
        update_timestamps: Chronological UTC ISO timestamps from update
            triggers.
        snapshot_deployments: Snapshot entries with `deployed_at` and
            `revision`.

    Returns:
        Chronologically ordered deployment dicts with `deployed_at` and
        `revision`.
    """
    parsed_snapshots: list[tuple[dt.datetime, str, str | None]] = []
    for entry in snapshot_deployments:
        moment = _parse_utc_instant(entry.get("deployed_at"))
        if moment is None:
            continue
        revision = str(entry.get("revision") or "").strip() or None
        parsed_snapshots.append((moment, moment.isoformat(), revision))

    matched_indices: set[int] = set()
    merged: list[tuple[dt.datetime, dict[str, str | None]]] = []
    for stamp in update_timestamps:
        moment = _parse_utc_instant(stamp)
        if moment is None:
            continue
        best_index: int | None = None
        best_delta: dt.timedelta | None = None
        for index, (snap_moment, _, _) in enumerate(parsed_snapshots):
            if index in matched_indices:
                continue
            delta = abs(moment - snap_moment)
            if delta <= _DEPLOYMENT_MATCH_WINDOW and (
                best_delta is None or delta < best_delta
            ):
                best_index = index
                best_delta = delta
        matched_revision: str | None = None
        if best_index is not None:
            matched_indices.add(best_index)
            matched_revision = parsed_snapshots[best_index][2]
        merged.append(
            (
                moment,
                {
                    "deployed_at": moment.isoformat(),
                    "revision": matched_revision,
                },
            )
        )

    for index, (snap_moment, iso, revision) in enumerate(parsed_snapshots):
        if index not in matched_indices:
            merged.append(
                (snap_moment, {"deployed_at": iso, "revision": revision})
            )

    merged.sort(key=lambda item: (item[0], item[1].get("revision") or ""))
    return [item[1] for item in merged]


def _list_snapshot_deployments(
    state: ADKStateLike,
    *,
    window_start: str | None = None,
    window_end: str | None = None,
) -> list[dict[str, str | None]]:
    """Lists deployment timestamps and revision IDs from retained source snapshots.

    Args:
        state: Execution state selecting the observed agent.
        window_start: Optional ISO timestamp lower bound on manifest `created_at`.
        window_end: Optional ISO timestamp upper bound on manifest `created_at`.

    Returns:
        Deployment dicts with `deployed_at` and `revision` inside the window,
        or an empty list when snapshots are unconfigured or unreadable.
    """
    reader = source_reader.reader_factory(state)
    if reader is None:
        return []
    start = _parse_utc_instant(window_start)
    end = _parse_utc_instant(window_end)
    found: list[dict[str, str | None]] = []
    try:
        for revision in reader.list_revisions():
            manifest = reader.load_manifest(revision)
            if manifest is None or not manifest.created_at:
                continue
            moment = _parse_utc_instant(manifest.created_at)
            if moment is None:
                continue
            if start is not None and moment < start:
                continue
            if end is not None and moment > end:
                continue
            found.append(
                {
                    "deployed_at": moment.isoformat(),
                    "revision": manifest.revision or revision,
                }
            )
    except source_reader.READ_ERRORS as exc:
        logger.warning("daily trends: could not read source snapshots: %s", exc)
        return []
    return found


async def get_daily_trends(
    tool_context: LaunchContext,
    *,
    window_start: str = "",
    window_end: str = "",
    trigger: str = "",
) -> dict[str, Any]:
    """Returns daily aggregated counter totals and deployment events for a window.

    Aggregates across all matching investigations without pagination limits.
    Days with no investigations are omitted so callers can distinguish inactive
    days from days with zero findings; each returned day includes an
    `unmeasured` count of investigations that recorded all-zero counters, and
    `investigations_done` and `investigations_failed`, the investigations
    whose status is ``done`` or ``failed``.

    As in `get_investigation_stats`, the ``trajectories_*`` sums count the
    reviewed samples and the ``estimated_trajectories_*`` sums estimate all
    traffic over the investigations that recorded estimates. When `trigger` is
    not ``non_ambient``, also returns observed agent `deployments` merged from
    update-triggered investigations and retained source snapshots.

    Args:
        tool_context: Launch context providing access to execution state.
        window_start: Optional ISO instant lower bound on `window_end`.
        window_end: Optional ISO instant upper bound on `window_end`.
        trigger: Which investigations to count: ``ambient``, ``non_ambient``,
            or empty for all, as `get_investigation_stats` takes it. A day
            with no investigation of the class is omitted.

    Returns:
        Dictionary containing ``days`` list of daily aggregated counter dicts
        and ``deployments`` list of observed agent deployments, or with
        ``error`` if `trigger` is not one of its values or the read fails.
    """
    ambient, error = parse_trigger_class(trigger)
    if error:
        return {"days": [], "deployments": [], "error": error}
    start_bound = window_start or None
    end_bound = window_end or None
    try:

        def _read_daily() -> tuple[
            list[dict[str, int | str]], list[dict[str, str | None]]
        ]:
            # The factory runs on the worker thread too: a deployed one loads
            # the agent's configuration, which can be a blocking GCS read.
            store = store_factory(tool_context.state)
            days = store.sum_counters_by_day(
                window_start=start_bound,
                window_end=end_bound,
                ambient=ambient,
            )
            if ambient is False:
                return days, []
            updates = store.list_deployment_timestamps(
                window_start=start_bound, window_end=end_bound
            )
            snapshots = _list_snapshot_deployments(
                tool_context.state,
                window_start=start_bound,
                window_end=end_bound,
            )
            return days, build_deployments(updates, snapshots)

        days, deployments = await asyncio.to_thread(_read_daily)
    except Exception as exc:
        return {
            "days": [],
            "deployments": [],
            "error": f"failed to read the daily trends: {exc}",
        }
    return {"days": days, "deployments": deployments}


async def get_investigation(
    investigation_id: str, tool_context: LaunchContext
) -> dict[str, Any]:
    """Returns the formatted investigation record and progress events for `investigation_id`.

    While the investigation is pending or running, `progress` says how far it
    got, once it has reported a stage.

    Args:
        investigation_id: Unique identifier of the investigation.
        tool_context: Launch context providing access to execution state.

    Returns:
        Formatted investigation dictionary, or an ``{"error": ...}`` dictionary
        if `investigation_id` is empty, not found, or the read fails.
    """
    if not investigation_id:
        return {"error": "investigation_id is required"}
    try:
        record = await get_stored_investigation(
            tool_context.state, investigation_id
        )
    except Exception as exc:
        return {
            "error": f"failed to get investigation {investigation_id!r}: {exc}"
        }
    if record is None:
        return {
            "error": (
                f"{ERROR_NO_INVESTIGATION_FOUND_PREFIX} "
                f"with id {investigation_id!r}."
            )
        }
    return format_investigation(record)


async def cancel_investigation(
    investigation_id: str, tool_context: LaunchContext
) -> dict[str, Any]:
    """Cancels a scheduled, pending or running investigation.

    1. Refuse an investigation that is unknown or has already finished.
    2. Record `CANCELLED`, and an event saying a user cancelled it. The
       investigation stops itself at its next write (`_raise_if_cancelled`).

    Args:
        investigation_id: Unique identifier of the investigation to cancel.
        tool_context: Launch context providing access to execution state.

    Returns:
        The formatted cancelled investigation, or an ``{"error": ...}``
        dictionary if it cannot be cancelled.
    """
    state = tool_context.state
    try:
        record = await get_stored_investigation(state, investigation_id)
    except Exception as exc:
        return {
            "error": f"failed to get investigation {investigation_id!r}: {exc}"
        }
    if record is None:
        return {
            "error": (
                f"{ERROR_NO_INVESTIGATION_FOUND_PREFIX} "
                f"with id {investigation_id!r}."
            )
        }
    if record.status in TERMINAL_STATUSES:
        return {
            "error": (
                f"investigation {investigation_id!r} has already finished as "
                f"{record.status}; there is nothing to cancel"
            )
        }

    updated = await update_investigation(
        state, investigation_id, status=InvestigationStatus.CANCELLED
    )
    try:
        # Straight to the store: `append_investigation_event`, the
        # investigation's own event path, refuses writes for a cancelled
        # investigation, which this one now is.
        await asyncio.to_thread(
            lambda: store_factory(state).append_warning(
                investigation_id, CANCELLED_EVENT_TEXT, source="cancel"
            )
        )
    except Exception:
        logger.exception(
            "could not record the cancel event of investigation %s",
            investigation_id,
        )
    logger.info(
        "Cancelled investigation %s (was %s).", investigation_id, record.status
    )
    return format_investigation(updated or record)
