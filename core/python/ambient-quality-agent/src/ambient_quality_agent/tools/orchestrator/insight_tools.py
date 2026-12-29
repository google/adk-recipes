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

"""Tools for accessing the durable insight store for RCA, coding harness, and UI.

The correlation node writes deduplicated issues to BigQuery without surfacing
them to chat. Root-cause analysis workflows and the dashboard read stored
issues through these tools, accessible either via LLM tool calls or HTTP routes
in `core.command_routes`:

1. `list_insights`: Paginated triage summaries (label, status, occurrence
   statistics) omitting heavy finding examples.
2. `get_insight`: Detailed occurrence history for an issue, including finding
   examples and recorded root causes, or a single investigation's occurrence.
3. `dismiss_insight` / `merge_insight`: Operator actions from the dashboard.
   Reachable only via HTTP routes; not exposed to chat agents because mutations
   are restricted.

Readers instantiate an agent-scoped `InsightReader` and writers instantiate an
`InsightStore` using effective configuration, automatically resolving the
observed agent name, dataset, and region.
"""

from __future__ import annotations

import asyncio
import datetime as dt
import logging
import re
from typing import TYPE_CHECKING, Any

from ambient_quality_agent import providers
from ambient_quality_agent.core.session_state import ADKStateLike, LaunchContext
from ambient_quality_agent.tools.insights.models import InsightStatus
from ambient_quality_agent.tools.insights.reader import InsightOrder
from ambient_quality_agent.tools.investigations.models import (
    parse_trigger_class,
)
from ambient_quality_agent.tools.observed_agent_config import effective_config
from ambient_quality_agent.tools.orchestrator import trajectory_tools
from ambient_quality_agent.tools.orchestrator.paging import (
    decode_page_token,
    encode_page_token,
    resolve_page_offset,
)
from ambient_quality_shared.protocol import ERROR_NO_INSIGHT_FOUND_PREFIX

if TYPE_CHECKING:
    from collections.abc import Callable, Mapping, Sequence

    from ambient_quality_agent.tools.insights.models import InsightDay
    from ambient_quality_agent.tools.insights.reader import InsightReader
    from ambient_quality_agent.tools.insights.store import InsightStore

logger = logging.getLogger(__name__)

INSIGHTS_PAGE_SIZE = 30
"""Default page size for `list_insights` when unspecified."""

MAX_INSIGHTS_PAGE_SIZE = 100
"""Maximum page size allowed for `list_insights`.

Prevents single-query performance degradation by capping page size while
allowing callers to retrieve additional results using `next_page_token`.
"""

MAX_DAILY_DAYS = 92
"""Most UTC days of per-day figures `list_insights` and `get_insight` return;
a longer request is cut to it."""

OCCURRENCES_PAGE_SIZE = 30
"""Default page size for occurrences returned by `get_insight`."""


# Bound at runtime by backends.configure_providers to ensure configured dependencies exist.
reader_factory: Callable[[ADKStateLike], InsightReader] = (
    providers.build_unbound_provider("insight reader_factory")
)
store_factory: Callable[[ADKStateLike], InsightStore] = (
    providers.build_unbound_provider("insight store_factory")
)


# Delegate trajectory reader access to trajectory_tools to maintain a single provider definition.


def _parse_statuses(
    status: str,
) -> tuple[list[InsightStatus] | None, str | None]:
    """Parses a status filter string into InsightStatus enums.

    An empty string or "all" applies no filter. Lifecycle names are accepted
    case-insensitively.

    Args:
        status: Lifecycle status name to filter by, "all", or an empty string.

    Returns:
        A tuple of (statuses, error_message). On success, error_message is None.
        When filtering is disabled, statuses is None.
    """
    normalized = (status or "").strip()
    if normalized.lower() in ("", "all"):
        return None, None
    try:
        return [InsightStatus(normalized.upper())], None
    except ValueError:
        allowed = ", ".join(s.value for s in InsightStatus)
        return None, f"invalid status {status!r}; expected one of: {allowed}."


_DAY = re.compile(r"\d{4}-\d{2}-\d{2}")


def _parse_day(
    day: str, statuses: list[InsightStatus] | None
) -> tuple[str | None, str | None]:
    """Parses a UTC day filter string into YYYY-MM-DD format.

    Requires strict YYYY-MM-DD formatting to prevent unhyphenated ISO dates
    from matching unexpected ranges. Malformed dates return an error to prevent
    unintended unfiltered queries. Combining RECURRING status with a day filter
    is rejected because recurrence is not timestamped to a single day.

    Args:
        day: Target date string formatted as YYYY-MM-DD, or an empty string.
        statuses: Active status filters to validate compatibility against.

    Returns:
        A tuple of (day_string, error_message). On success, error_message is None.
        When no date filter is requested, day_string is None.
    """
    normalized = (day or "").strip()
    if not normalized:
        return None, None
    try:
        valid = bool(_DAY.fullmatch(normalized)) and bool(
            dt.date.fromisoformat(normalized)
        )
    except ValueError:
        valid = False
    if not valid:
        return None, f"invalid day {day!r}; expected a UTC day as YYYY-MM-DD."
    if statuses and InsightStatus.RECURRING in statuses:
        return None, (
            "status RECURRING cannot be combined with a day: a day keeps the "
            "insights found (NEW) or resolved (RESOLVED) on it."
        )
    return normalized, None


def _parse_order(order_by: str) -> tuple[InsightOrder, str | None]:
    """Parses an ordering argument into an InsightOrder enum.

    Empty values resolve to the default order (RECENT). Unrecognized values
    return an error to prevent serving results with an unintended ranking.

    Args:
        order_by: Ordering strategy ("recent" or "impact"), or an empty string.

    Returns:
        A tuple of (order, error_message). On success, error_message is None.
    """
    normalized = (order_by or "").strip().lower()
    if not normalized:
        return InsightOrder.RECENT, None
    try:
        return InsightOrder(normalized), None
    except ValueError:
        allowed = ", ".join(o.value for o in InsightOrder)
        return (
            InsightOrder.RECENT,
            f"invalid order_by {order_by!r}; expected one of: {allowed}.",
        )


def _resolve_page_size(requested: int) -> int:
    """Resolves the page size for an insight query.

    Values less than or equal to zero use INSIGHTS_PAGE_SIZE. Values exceeding
    MAX_INSIGHTS_PAGE_SIZE are clamped to that maximum.

    Args:
        requested: Requested number of items per page.

    Returns:
        The resolved page size integer.
    """
    if requested <= 0:
        return INSIGHTS_PAGE_SIZE
    return min(requested, MAX_INSIGHTS_PAGE_SIZE)


def _parse_tri_state(value: str, name: str) -> tuple[bool | None, str | None]:
    """Parses a tri-state string argument into an optional boolean filter.

    Distinguishes True (matched), False (unmatched), and None (unfiltered).
    Empty strings represent unfiltered queries. Unrecognized values return an
    error to prevent returning unintended unfiltered supersets.

    Matches the encoding from ui.routers.runtime.encode_tri_state and
    core.command_routes._encode_tri_state: each end of the sentinel contract
    carries its own copy. Change all three together.

    Args:
        value: Input string to parse ('true', 'false', or '').
        name: Parameter name for formatting error messages.

    Returns:
        A tuple of (parsed_bool_or_none, error_message_or_none).
    """
    normalized = (value or "").strip().lower()
    if normalized == "":
        return None, None
    if normalized in ("true", "false"):
        return normalized == "true", None
    return None, f"invalid {name} {value!r}; expected 'true', 'false', or ''."


def _read_utc_today() -> dt.date:
    """Returns the current UTC date.

    Used as a seam that tests can pin, so the range of per-day figures is
    deterministic.

    Returns:
        Today's date in UTC.
    """
    return dt.datetime.now(tz=dt.UTC).date()


def _parse_daily_range(
    daily_days: int, daily_trigger: str
) -> tuple[tuple[dt.date, dt.date, bool | None] | None, str | None]:
    """Parses the request for per-day figures into a range of UTC days.

    The range ends on the UTC day of the call, that day included, so it
    describes the days a caller's own clock windows `get_daily_trends` by.
    Without a positive number of days nothing is requested, and the trigger
    is not read.

    Args:
        daily_days: Number of UTC days requested; above `MAX_DAILY_DAYS` it
            is cut to it.
        daily_trigger: The trigger class of the figures, as
            `parse_trigger_class` reads it.

    Returns:
        A tuple of (range, error_message). The range is (first day, last day,
        ambient), or None when no figures are requested. On success,
        error_message is None.
    """
    if daily_days <= 0:
        return None, None
    ambient, error = parse_trigger_class(daily_trigger, "daily_trigger")
    if error:
        return None, error
    end_day = _read_utc_today()
    days = min(daily_days, MAX_DAILY_DAYS)
    return (end_day - dt.timedelta(days=days - 1), end_day, ambient), None


async def _read_daily(
    reader: InsightReader,
    insight_ids: Sequence[str],
    daily_range: tuple[dt.date, dt.date, bool | None],
    daily_trigger: str,
) -> tuple[dict[str, Any], dict[str, list[InsightDay]]]:
    """Reads the per-day figures of a range, the totals and the insights' days together.

    Args:
        reader: The insight reader.
        insight_ids: The insights whose days to read.
        daily_range: The first day, the last day and the trigger class, as
            `_parse_daily_range` returns them.
        daily_trigger: The trigger class as the caller named it.

    Returns:
        A tuple of (the ``daily_totals`` answer, each insight's days keyed by
        insight ID).
    """
    start_day, end_day, ambient = daily_range
    totals, days = await asyncio.gather(
        asyncio.to_thread(
            lambda: reader.list_daily_totals(
                start_day=start_day, end_day=end_day, ambient=ambient
            )
        ),
        asyncio.to_thread(
            lambda: reader.get_insight_daily(
                insight_ids,
                start_day=start_day,
                end_day=end_day,
                ambient=ambient,
            )
        ),
    )
    return (
        {
            "start_day": start_day.isoformat(),
            "end_day": end_day.isoformat(),
            "trigger": daily_trigger.strip().lower(),
            "days": [total.model_dump(mode="json") for total in totals],
        },
        days,
    )


async def list_insights(
    tool_context: LaunchContext,
    *,
    status: str = "",
    investigation_id: str = "",
    has_root_cause: str = "",
    page_token: str = "",
    window_start: str = "",
    window_end: str = "",
    order_by: str = "",
    page_size: int = 0,
    day: str = "",
    page: int = 0,
    query: str = "",
    daily_days: int = 0,
    daily_trigger: str = "",
) -> dict[str, Any]:
    """List durable quality insights for the observed agent (paginated).

    Args:
        status: optional lifecycle filter -- ``NEW``, ``RECURRING``, or
            ``RESOLVED``; empty (the default) returns every status.
        investigation_id: keep only issues seen in that sweep (empty = every sweep).
            Each issue then carries ``in_investigation``, its counts inside
            that sweep alone (occurrences, conversations, findings, estimated
            conversations of all traffic); the counts beside it stay those of
            every sweep.
        has_root_cause: ``"true"`` keeps only diagnosed issues, ``"false"`` only
            undiagnosed ones; empty (the default) returns both.
        page_token: opaque token from a previous call's ``next_page_token``;
            omit for the first page.
        window_start: ISO instant. Keep only issues last seen at or after it;
            empty for no lower bound.
        window_end: ISO instant. Keep only issues last seen at or before it;
            empty for no upper bound.
        order_by: how to rank the issues -- ``"recent"`` (the default) for last
            seen first, ``"impact"`` for most conversations of all traffic
            affected first, by each issue's estimated conversations. The
            ranking is over everything that matches, so the first page is the
            top of the list rather than the top of one page of it.
        page_size: how many issues to return, up to `MAX_INSIGHTS_PAGE_SIZE`;
            0 (the default) takes `INSIGHTS_PAGE_SIZE`.
        day: a UTC day as ``YYYY-MM-DD``; keep only issues first found or
            resolved on it. With a day, ``status`` picks which of the two:
            ``NEW`` for found that day (whatever the status is now),
            ``RESOLVED`` for resolved that day; ``RECURRING`` is refused.
            Empty (the default) for no day.
        page: a 1-based page number of ``page_size`` issues, for a caller that
            addresses a page directly, such as a dashboard URL that names one.
            Ignored when ``page_token`` is set; 0 (the default) is the first
            page.
        query: keep only issues whose label contains this text or whose id
            starts with it, ignoring case; empty (the default) for no text
            filter. Searches every stored issue, not one page.
        daily_days: also return per-day figures for this many UTC days, 1 to
            92, counted back from today, today included; 0 (the default)
            returns none. Each issue then carries ``daily``: for each day a
            sweep with a result saw it, the reviewed conversations that show
            it (``trajectory_count``), the conversations of all traffic those
            stand for (``estimated_trajectory_count``, null without an
            estimate) and the number of sweeps that saw it; a day it was not
            seen on is absent. ``daily_totals.days`` lists every day of the
            range that has a sweep with a result, with ``trajectories_scanned``,
            the conversations in the windows of the sweeps a share can be
            estimated from. The share of an issue over some days is the sum
            of its ``estimated_trajectory_count`` over the sum of
            ``trajectories_scanned`` of the same days; a day in the totals
            without a point for the issue counts as zero.
        daily_trigger: which sweeps the per-day figures count: ``ambient``
            for the automatic ones, ``non_ambient`` for the ones a person
            started on demand, or empty (the default) for all. An on-demand
            sweep can read conversations an automatic one already read, so
            use ``ambient`` for a share over time. It never filters the list
            of issues, and is ignored without ``daily_days``.

    Returns ``{"insights": [...], "total": N, "conversations": M,
    "next_page_token": str | None, "daily_totals": {...} | None}``; each
    insight carries its label, status, timestamps, occurrence stats,
    ``first_seen_at`` and
    ``first_investigation_id`` (the window end and the id of the first sweep
    that saw it) and ``has_root_cause``, but not the finding examples (use
    `get_insight` for that).

    Investigations may review risky conversations more often than others, so
    an insight's ``trajectory_count`` counts reviewed conversations, not its
    reach. ``estimated_trajectory_count`` is how many conversations of all
    traffic those stand for, and ``estimated_share`` the estimated share of
    all conversations that show the issue, usually from 0 to 1, over the
    investigations from the first that saw it to the latest (with
    ``investigation_id``, that investigation's alone). Quote these for how
    widespread an issue is; either is null when it cannot be estimated.
    ``impact`` is what the impact order ranks by: the estimated
    conversations, counting reviewed ones where no estimate exists.

    ``conversations`` is the distinct conversations behind every insight the
    filters match, not just the returned page, so a caller can say how much
    conversation the whole filtered set covers without summing what it was
    handed -- which would count one conversation once per sweep that saw it and
    once per insight it matches.
    """
    statuses, error = _parse_statuses(status)
    if error:
        return {"error": error}
    diagnosed, error = _parse_tri_state(has_root_cause, "has_root_cause")
    if error:
        return {"error": error}
    order, error = _parse_order(order_by)
    if error:
        return {"error": error}
    changed_on, error = _parse_day(day, statuses)
    if error:
        return {"error": error}
    daily_range, error = _parse_daily_range(daily_days, daily_trigger)
    if error:
        return {"error": error}
    limit = _resolve_page_size(page_size)
    offset = resolve_page_offset(page_token, page, limit)
    state = tool_context.state
    filters: dict[str, Any] = {
        "statuses": statuses,
        "investigation_id": investigation_id or None,
        "window_start": window_start or None,
        "window_end": window_end or None,
        "has_root_cause": diagnosed,
        "day": changed_on,
        "query": query.strip() or None,
    }
    try:
        # Offload synchronous BigQuery calls to a worker thread to keep the
        # asyncio event loop unblocked.
        summaries, total = await asyncio.to_thread(
            lambda: reader_factory(state).list_insights(
                limit=limit,
                offset=offset,
                order_by=order,
                **filters,
            )
        )
        conversations = await asyncio.to_thread(
            lambda: reader_factory(state).count_affected_conversations(
                **filters
            )
        )
        daily_totals = None
        if daily_range is not None:
            daily_totals, days = await _read_daily(
                await asyncio.to_thread(reader_factory, state),
                [s.insight_id for s in summaries],
                daily_range,
                daily_trigger,
            )
            summaries = [
                s.model_copy(update={"daily": days.get(s.insight_id, [])})
                for s in summaries
            ]
    except Exception as exc:
        logger.warning("insights: list_insights failed: %s", exc)
        return {"error": f"failed to list insights: {exc}"}
    next_offset = offset + len(summaries)
    return {
        "insights": [s.model_dump(mode="json") for s in summaries],
        "total": total,
        "conversations": conversations,
        "next_page_token": (
            encode_page_token(next_offset) if next_offset < total else None
        ),
        "daily_totals": daily_totals,
    }


async def get_insight(
    tool_context: LaunchContext,
    *,
    insight_id: str = "",
    investigation_id: str = "",
    include_traces: bool = True,
    include_trajectories: bool | None = None,
    include_edits: bool = True,
    page_token: str = "",
    daily_days: int = 0,
    daily_trigger: str = "",
) -> dict[str, Any]:
    """Get one insight with its occurrences, finding examples, and root causes.

    Args:
        insight_id: the insight to fetch (required; from `list_insights`).
        investigation_id: return only that investigation's occurrence; empty
            returns the full occurrence history, newest first (paginated). The
            most recent investigation is already known from `list_insights`'
            ``last_investigation_id``, so there is no separate "latest" mode.
        include_traces: keep the conversation turns a stored finding example
            carries (default True); False empties them. Insight correlation
            stores examples without turns, so only rows stored with them
            return any; read a conversation by the example's
            ``trajectory_id`` (``get_full_trajectories``, or the trajectory
            bundle route). Also the default for ``include_trajectories``.
        include_trajectories: resolve each occurrence's trajectories to the
            traces they were built from and a console link into each, at the
            cost of one extra query. Defaults to following ``include_traces``,
            so ``include_traces=False`` alone gives the cheap scan of
            labels and reasoning; the dashboard asks for the links alone.
        include_edits: include each proposed edit's ``before``/``after`` code
            (default True). False retains edit metadata without source bodies to
            reduce token consumption.
        page_token: opaque token from a previous call's ``next_page_token``; omit
            for the first page.
        daily_days: also return per-day figures for this many UTC days, 1 to
            92, counted back from today, today included; 0 (the default)
            returns none. The insight then carries ``daily`` and the answer
            ``daily_totals``, as `list_insights` describes them: how often
            the issue was seen day by day.
        daily_trigger: which sweeps the per-day figures count: ``ambient``,
            ``non_ambient``, or empty (the default) for all, as
            `list_insights` takes it. Ignored without ``daily_days``.

    Returns ``{"insight": {...}, "occurrences": [...], "root_causes": [...],
    "next_page_token": ..., "daily_totals": {...} | None}``, or
    ``{"error": ...}`` when ``insight_id`` is missing or unknown.
    """
    if not insight_id:
        return {"error": "insight_id is required"}
    daily_range, error = _parse_daily_range(daily_days, daily_trigger)
    if error:
        return {"error": error}
    offset = decode_page_token(page_token)
    state = tool_context.state
    try:
        # Reuse a single reader to share the BigQuery client and cached table
        # existence probe across queries.
        # Offload the factory and the synchronous BigQuery calls to a worker
        # thread to keep the asyncio event loop unblocked: a deployed factory
        # loads the agent's configuration, which can be a blocking GCS read.
        reader = await asyncio.to_thread(reader_factory, state)
        detail = await asyncio.to_thread(
            lambda: reader.get_insight_with_occurrences(
                insight_id=insight_id,
                investigation_id=investigation_id or None,
                limit=OCCURRENCES_PAGE_SIZE,
                offset=offset,
            )
        )
    except Exception as exc:
        logger.warning("insights: get_insight failed: %s", exc)
        return {"error": f"failed to get insight: {exc}"}
    if detail is None:
        return {
            "error": f"{ERROR_NO_INSIGHT_FOUND_PREFIX} with id {insight_id!r}."
        }
    view, occurrences, total = detail
    daily_totals = None
    if daily_range is not None:
        try:
            daily_totals, days = await _read_daily(
                reader, [insight_id], daily_range, daily_trigger
            )
        except Exception as exc:
            logger.warning("insights: get_insight failed: %s", exc)
            return {"error": f"failed to get insight: {exc}"}
        view = view.model_copy(update={"daily": days.get(insight_id, [])})
    resolve = (
        include_traces if include_trajectories is None else include_trajectories
    )
    trajectories = (
        await _get_investigation_trajectories(state, occurrences)
        if resolve
        else {}
    )
    root_causes = await _list_root_causes(reader, insight_id)
    # Traces are kept in the observed agent's project, not AQuA's.
    project_id = effective_config.load(state).resolve_observed_project_id()
    next_offset = offset + len(occurrences)
    return {
        "insight": view.model_dump(mode="json"),
        "occurrences": [
            _format_occurrence(
                o,
                include_traces=include_traces,
                trajectories=trajectories,
                project_id=project_id,
                root_causes=root_causes,
                include_edits=include_edits,
            )
            for o in occurrences
        ],
        # Return all insight root causes at the top level because sweep retries
        # generate new occurrence IDs, allowing diagnoses to outlive individual
        # sightings paged above.
        "root_causes": [
            _format_root_cause(r, include_edits) for r in root_causes
        ],
        "next_page_token": (
            encode_page_token(next_offset) if next_offset < total else None
        ),
        "daily_totals": daily_totals,
    }


MAX_UNSEEN_PAIRS = 200
"""Pairs one `count_unseen_insights` call counts: more than a page of the
investigations table holds."""


async def count_unseen_insights(
    tool_context: LaunchContext, *, pairs: Sequence[Sequence[str]] = ()
) -> dict[str, Any]:
    """Counts the insights an earlier investigation saw and a later one did not.

    The dashboard asks for the investigations of one table page, each with
    the investigation it compares it with.

    Args:
        tool_context: Execution context providing session and agent state.
        pairs: Pairs of (investigation ID, earlier investigation ID). A pair
            that does not hold two IDs is left out.

    Returns:
        Dictionary with "unseen_insights": the count of each counted pair by
        its investigation ID, without an entry for a pair the backend does
        not count; or {"error": ...} for too many pairs or a failed read.
    """
    wanted = [
        (str(pair[0]), str(pair[1]))
        for pair in pairs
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
    if not wanted:
        return {"unseen_insights": {}}
    state = tool_context.state
    try:
        counts = await asyncio.to_thread(
            lambda: reader_factory(state).count_unseen_insights(wanted)
        )
    except Exception as exc:
        logger.warning("insights: count_unseen_insights failed: %s", exc)
        return {"error": f"failed to count unseen insights: {exc}"}
    return {"unseen_insights": counts}


async def dismiss_insight(
    tool_context: LaunchContext, *, insight_id: str = ""
) -> dict[str, Any]:
    """Hides an insight from the triage list based on operator judgment.

    Args:
        tool_context: Execution context providing session and agent state.
        insight_id: Insight identifier to dismiss.

    Returns:
        Dictionary with {"dismissed": True} on success, or {"error": ...} if
        insight_id is missing or not found. Dismissing an already-dismissed
        insight succeeds as a no-op.
    """
    if not insight_id:
        return {"error": "insight_id is required"}
    state = tool_context.state
    try:
        # Offload synchronous BigQuery calls to a worker thread to keep the
        # asyncio event loop unblocked.
        found = await asyncio.to_thread(
            lambda: store_factory(state).dismiss_insight(insight_id)
        )
    except Exception as exc:
        logger.warning("insights: dismiss_insight failed: %s", exc)
        return {"error": f"failed to dismiss insight: {exc}"}
    if not found:
        return {
            "error": f"{ERROR_NO_INSIGHT_FOUND_PREFIX} with id {insight_id!r}."
        }
    return {"dismissed": True}


async def merge_insight(
    tool_context: LaunchContext,
    *,
    insight_id: str = "",
    target_insight_id: str = "",
) -> dict[str, Any]:
    """Records an insight as a duplicate of another based on operator judgment.

    The duplicate insight retains its historical sightings but is hidden from
    triage lists. The target insight absorbs the duplicate's occurrence counts
    on read.

    Args:
        tool_context: Execution context providing session and agent state.
        insight_id: Identifier of the insight marked as duplicate.
        target_insight_id: Identifier of the primary insight being merged into.

    Returns:
        Dictionary with {"merged": True} on success, or {"error": ...} if an ID
        is missing, both IDs are identical, either ID is not found, or the target
        is already a duplicate (preventing pointer chains).
    """
    if not insight_id:
        return {"error": "insight_id is required"}
    if not target_insight_id:
        return {"error": "target_insight_id is required"}
    if insight_id == target_insight_id:
        # Prevent self-referential merge pointers that would hide the insight
        # without a valid target reference.
        return {"error": "an insight cannot be a duplicate of itself"}
    state = tool_context.state
    try:
        merged = await asyncio.to_thread(
            lambda: store_factory(state).merge_insight(
                insight_id=insight_id, target_insight_id=target_insight_id
            )
        )
    except Exception as exc:
        logger.warning("insights: merge_insight failed: %s", exc)
        return {"error": f"failed to merge insight: {exc}"}
    if not merged:
        return {
            "error": (
                f"Could not merge {insight_id!r} into {target_insight_id!r}: "
                "one of them does not exist, or one of them is already merged."
            )
        }
    return {"merged": True}


async def _list_root_causes(reader: Any, insight_id: str) -> list[Any]:
    """Retrieves current root-cause records for an insight.

    Performs a best-effort read sharing the BigQuery client and table probe
    from the parent reader instance.

    Args:
        reader: Configured InsightReader instance.
        insight_id: Target insight identifier.

    Returns:
        List of root-cause records, or empty list on failure.
    """
    try:
        return await asyncio.to_thread(
            lambda: reader.list_root_causes(insight_id)
        )
    except Exception as exc:
        logger.warning(
            "insights: could not read an insight's root causes: %s", exc
        )
        return []


async def _get_investigation_trajectories(
    state: ADKStateLike, occurrences: Sequence[Any]
) -> dict[tuple[str, str], Any]:
    """Fetches trajectory rows for occurrences, keyed by investigation ID and trajectory ID.

    Retrieves trace IDs and console links for conversations where insights were
    found. Runs as a best-effort query: failures log a warning and return empty
    dictionaries so missing trajectory tables or records do not fail the primary
    insight request.

    Args:
        state: Session state used to instantiate the trajectory reader.
        occurrences: Sequence of occurrence records containing trajectory IDs.

    Returns:
        Mapping of (investigation_id, trajectory_id) tuples to trajectory records.
    """
    keys = [
        (occurrence.investigation_id, trajectory_id)
        for occurrence in occurrences
        for trajectory_id in occurrence.trajectory_ids
    ]
    if not keys:
        return {}
    try:
        return await asyncio.to_thread(
            lambda: trajectory_tools.reader_factory(
                state
            ).get_investigation_trajectories(keys)
        )
    except Exception as exc:
        logger.warning(
            "insights: could not resolve an insight's trajectories: %s", exc
        )
        return {}


def _format_occurrence(
    occurrence: Any,
    *,
    include_traces: bool,
    trajectories: Mapping[tuple[str, str], Any],
    project_id: str,
    root_causes: Sequence[Any] = (),
    include_edits: bool = True,
) -> dict[str, Any]:
    """Serializes an occurrence, attaching resolved trajectories and matching root causes.

    Args:
        occurrence: InsightOccurrence model instance.
        include_traces: Whether to retain the conversation turns stored
            finding examples carry.
        trajectories: Mapping of (investigation_id, trajectory_id) to resolved trajectories.
        project_id: GCP project ID used to build console URLs.
        root_causes: Root-cause records for the parent insight; attached when
            matching the occurrence ID.
        include_edits: Whether to retain code diff snippets in root-cause edits.

    Returns:
        JSON-serializable dictionary representation of the occurrence.
    """
    data = occurrence.model_dump(mode="json")
    if not include_traces:
        for example in data.get("examples", []):
            example["turns"] = []
    resolved = [
        trajectories.get((occurrence.investigation_id, trajectory_id))
        for trajectory_id in occurrence.trajectory_ids
    ]
    data["investigation_trajectories"] = [
        trajectory_tools.format_linked_trajectory(found, project_id)
        for found in resolved
        if found
    ]
    data["root_causes"] = [
        _format_root_cause(record, include_edits)
        for record in root_causes
        if record.occurrence_id == occurrence.occurrence_id
    ]
    return data


def _format_root_cause(record: Any, include_edits: bool) -> dict[str, Any]:
    """Serializes a root-cause record to a dictionary.

    Args:
        record: RootCause model instance.
        include_edits: Whether to retain before/after code snippets in edits.

    Returns:
        JSON-serializable dictionary with an added edit_count field.
    """
    data = record.model_dump(mode="json")
    data["edit_count"] = len(record.edits)
    if not include_edits:
        data["edits"] = [
            {
                key: value
                for key, value in edit.items()
                if key not in ("before", "after")
            }
            for edit in data["edits"]
        ]
    return data
