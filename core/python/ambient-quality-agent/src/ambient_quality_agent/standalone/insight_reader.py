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

"""Adapts `InMemoryStore` insights to implement the `InsightReader` contract.

Exposes in-memory insights to dashboard routes and chat tools through the same
interface as `BigQueryInsightReader`.

## Reconciled Ownership on Write

When insights merge, `InMemoryInsightStore.merge_insight` reassigns occurrence and
diagnosis records directly to the surviving insight. Consequently, each
occurrence's `insight_id` directly identifies its active owner, eliminating the
need for join-time ownership coalescing during reads.

## Behavioral Parity

Filtering, ordering, and pagination rules match the production contract:
1. Dismissed and merged insights are omitted from listings but remain accessible
   via direct lookups.
2. Window filters evaluate the most recent sighting timestamp.
3. Total counts represent the entire matching dataset rather than the current page.
4. Conversations are deduplicated across multiple sweeps.
"""

from __future__ import annotations

import datetime as dt
import logging
from typing import TYPE_CHECKING

from ambient_quality_agent.tools.insights.models import (
    DailyShareTotal,
    InsightDay,
    InsightStatus,
    InsightView,
    InvestigationSighting,
)
from ambient_quality_agent.tools.insights.reader import (
    InsightOrder,
    compute_estimated_share,
    compute_impact,
    is_counted_investigation,
    is_share_investigation,
)

if TYPE_CHECKING:
    from collections.abc import Sequence

    from ambient_quality_agent.standalone.store import InMemoryStore
    from ambient_quality_agent.tools.insights.models import (
        Insight,
        InsightOccurrence,
        RootCause,
    )

logger = logging.getLogger(__name__)


class InMemoryInsightReader:
    """One agent's insights, read out of the in-process `InMemoryStore`."""

    def __init__(
        self, store: InMemoryStore, *, observed_agent_key: str
    ) -> None:
        self._store = store
        self._observed_agent_key = observed_agent_key

    # --- The list, and the header above it ----------------------------------- #

    def list_insights(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        limit: int,
        offset: int,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        order_by: InsightOrder = InsightOrder.RECENT,
        day: str | None = None,
        query: str | None = None,
    ) -> tuple[list[InsightView], int]:
        """Returns a paginated list of insights and the total match count.

        Args:
            statuses: Optional sequence of insight statuses to filter by.
            investigation_id: Optional investigation ID to filter occurrences by.
            limit: Maximum number of insight views to return.
            offset: Number of matching insights to skip.
            window_start: Optional ISO timestamp lower bound for last sighting.
            window_end: Optional ISO timestamp upper bound for last sighting.
            has_root_cause: Optional boolean filter for whether diagnoses exist.
            order_by: Sorting criterion (recency or conversation impact).
            day: Optional ISO date string (YYYY-MM-DD) for status change date filter.
            query: Optional text to match against the label or id prefix.

        Returns:
            A tuple of (paginated list of InsightView records, total match count).
        """
        matching = self._list_matching_insights(
            statuses,
            investigation_id,
            window_start,
            window_end,
            has_root_cause,
            day=day,
            query=query,
        )
        windows = self._list_share_windows()
        views = [
            self._build_insight_view(
                insight, windows, investigation_id=investigation_id
            )
            for insight in matching
        ]
        if order_by is InsightOrder.IMPACT:
            views.sort(key=lambda v: (-v.impact, v.insight_id))
        else:
            views.sort(key=_compute_recency_key)
        # A limit of zero or less is a page of no rows, as the query returns.
        return views[offset : offset + max(limit, 0)], len(views)

    def count_unseen_insights(
        self, pairs: Sequence[tuple[str, str]]
    ) -> dict[str, int]:
        """Counts the insights an earlier investigation saw and a later one did not.

        Args:
            pairs: Tuples of ``(investigation_id, earlier_investigation_id)``.

        Returns:
            Dictionary from the investigation ID of each pair to the number of
            insights its earlier investigation saw and it did not.
        """
        seen: dict[str, set[str]] = {}

        def list_seen(investigation_id: str) -> set[str]:
            if investigation_id not in seen:
                seen[investigation_id] = {
                    insight.insight_id
                    for insight in self._list_matching_insights(
                        None, investigation_id, None, None, None
                    )
                }
            return seen[investigation_id]

        return {
            investigation_id: len(
                list_seen(earlier_id) - list_seen(investigation_id)
            )
            for investigation_id, earlier_id in pairs
        }

    def count_affected_conversations(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        day: str | None = None,
        query: str | None = None,
    ) -> int:
        """Counts unique conversations across insights matching the given filters.

        Shares filtering logic with `list_insights` so summary counts align with
        listed rows.

        Args:
            statuses: Optional sequence of insight statuses to filter by.
            investigation_id: Optional investigation ID to filter occurrences by.
            window_start: Optional ISO timestamp lower bound for last sighting.
            window_end: Optional ISO timestamp upper bound for last sighting.
            has_root_cause: Optional boolean filter for whether diagnoses exist.
            day: Optional ISO date string (YYYY-MM-DD) for status change date filter.
            query: Optional text to match against the label or id prefix.

        Returns:
            Number of distinct conversation trajectory IDs across matching insights.
        """
        conversations: set[str] = set()
        for insight in self._list_matching_insights(
            statuses,
            investigation_id,
            window_start,
            window_end,
            has_root_cause,
            day=day,
            query=query,
        ):
            for occurrence in self._list_owned_occurrences(insight.insight_id):
                conversations.update(occurrence.trajectory_ids)
        return len(conversations)

    # --- One insight ---------------------------------------------------------- #

    def get_insight(self, insight_id: str) -> InsightView | None:
        """Retrieves an insight with aggregate statistics by ID.

        Does not filter out dismissed or merged insights, allowing direct lookups
        and bookmark links to resolve.

        Args:
            insight_id: Unique identifier of the insight.

        Returns:
            The `InsightView` if found and owned by this agent, or None.
        """
        insight = self._store.insights.get(insight_id)
        if insight is None or not self._is_mine(insight):
            return None
        return self._build_insight_view(insight)

    def get_insight_with_occurrences(
        self,
        *,
        insight_id: str,
        investigation_id: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[InsightView, list[InsightOccurrence], int] | None:
        """Retrieves an insight along with a paginated page of its occurrence evidence.

        Args:
            insight_id: Unique identifier of the insight.
            investigation_id: Optional investigation ID to filter occurrences by.
            limit: Maximum number of occurrences to return.
            offset: Number of occurrences to skip.

        Returns:
            A tuple of (insight view, occurrences list, total occurrences count),
            or None if the insight does not exist or belongs to another agent.
        """
        view = self.get_insight(insight_id)
        if view is None:
            return None
        occurrences, total = self.list_occurrences(
            insight_id=insight_id,
            investigation_id=investigation_id,
            limit=limit,
            offset=offset,
        )
        return view, occurrences, total

    def list_occurrences(
        self,
        *,
        insight_id: str | None = None,
        investigation_id: str | None = None,
        occurrence_id: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[list[InsightOccurrence], int]:
        """Returns a paginated list of occurrences, newest first.

        Args:
            insight_id: Optional insight ID to filter occurrences by.
            investigation_id: Optional investigation ID to filter occurrences by.
            occurrence_id: Optional occurrence ID to fetch a specific occurrence.
            limit: Maximum number of occurrences to return.
            offset: Number of matching occurrences to skip.

        Returns:
            A tuple of (list of InsightOccurrence records, total matching count).

        Raises:
            ValueError: If neither insight_id nor occurrence_id is provided.
        """
        if not insight_id and not occurrence_id:
            raise ValueError(
                "list_occurrences needs an insight_id or an occurrence_id"
            )
        matching = [
            occurrence
            for occurrence in self._store.insight_occurrences
            if occurrence.observed_agent_key == self._observed_agent_key
            # Exclude unconfirmed or rejected candidate occurrences that lack an insight ID.
            and occurrence.insight_id is not None
            and (insight_id is None or occurrence.insight_id == insight_id)
            and (
                investigation_id is None
                or occurrence.investigation_id == investigation_id
            )
            and (
                occurrence_id is None
                or occurrence.occurrence_id == occurrence_id
            )
        ]
        matching.sort(
            key=lambda o: (-o.created_at.timestamp(), o.occurrence_id)
        )
        return matching[offset : offset + limit], len(matching)

    # --- Per day --------------------------------------------------------------- #

    def list_daily_totals(
        self, *, start_day: dt.date, end_day: dt.date, ambient: bool | None
    ) -> list[DailyShareTotal]:
        """Lists the counted investigations of each UTC day in a range.

        Args:
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `is_counted_investigation` counts.

        Returns:
            One entry per day with at least one counted investigation, oldest
            first.
        """
        totals: dict[dt.date, DailyShareTotal] = {}
        for day, is_share, scanned in self._list_counted_investigations(
            start_day, end_day, ambient
        ).values():
            total = totals.setdefault(day, DailyShareTotal(day=day))
            total.investigations += 1
            if is_share:
                total.share_investigations += 1
                total.trajectories_scanned += scanned
        return [totals[day] for day in sorted(totals)]

    def get_insight_daily(
        self,
        insight_ids: Sequence[str],
        *,
        start_day: dt.date,
        end_day: dt.date,
        ambient: bool | None,
    ) -> dict[str, list[InsightDay]]:
        """Loads what the counted investigations of each UTC day saw of each insight.

        Args:
            insight_ids: Insights to look up.
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `is_counted_investigation` counts.

        Returns:
            For each named insight seen in the range, its days oldest first,
            keyed by insight ID.
        """
        counted = self._list_counted_investigations(start_day, end_day, ambient)
        found: dict[str, list[InsightDay]] = {}
        for insight_id in dict.fromkeys(insight_ids):
            days: dict[dt.date, InsightDay] = {}
            seen: dict[dt.date, set[str]] = {}
            for occurrence in self._list_owned_occurrences(insight_id):
                if occurrence.investigation_id not in counted:
                    continue
                day, is_share, _ = counted[occurrence.investigation_id]
                point = days.setdefault(day, InsightDay(day=day))
                point.trajectory_count += occurrence.trajectory_count
                if (
                    is_share
                    and occurrence.estimated_trajectory_count is not None
                ):
                    point.estimated_trajectory_count = (
                        point.estimated_trajectory_count or 0.0
                    ) + occurrence.estimated_trajectory_count
                seen.setdefault(day, set()).add(occurrence.investigation_id)
                point.investigations = len(seen[day])
            if days:
                found[insight_id] = [days[day] for day in sorted(days)]
        return found

    def list_root_causes(
        self, insight_id: str, *, history: bool = False
    ) -> list[RootCause]:
        """Returns diagnoses for an insight, sorted newest first.

        Args:
            insight_id: Unique identifier of the insight.
            history: If True, returns all diagnosis revisions; if False, returns
                only the latest diagnosis for each occurrence.

        Returns:
            List of `RootCause` records.
        """
        records = [
            record
            for record in self._store.root_causes
            if record.insight_id == insight_id
        ]
        records.sort(
            key=lambda r: (r.created_at, r.root_cause_id), reverse=True
        )
        if history:
            return records
        # Select only the latest revision per occurrence from the already-sorted list.
        seen: set[str] = set()
        current = []
        for record in records:
            if record.occurrence_id in seen:
                continue
            seen.add(record.occurrence_id)
            current.append(record)
        return current

    # --- Shared rules ---------------------------------------------------------- #

    def _is_mine(self, insight: Insight) -> bool:
        return insight.observed_agent_key == self._observed_agent_key

    def _list_matching_insights(
        self,
        statuses: Sequence[InsightStatus] | None,
        investigation_id: str | None,
        window_start: str | None,
        window_end: str | None,
        has_root_cause: bool | None,
        *,
        day: str | None = None,
        query: str | None = None,
    ) -> list[Insight]:
        """Filters insights by lifecycle status, investigation, sighting window, and diagnoses.

        Dismissed and merged insights are excluded so user actions immediately
        remove rows from listing views.

        Args:
            statuses: Optional sequence of insight statuses to filter by.
            investigation_id: Optional investigation ID to filter occurrences by.
            window_start: Optional ISO timestamp lower bound for last sighting.
            window_end: Optional ISO timestamp upper bound for last sighting.
            has_root_cause: Optional boolean filter for diagnosis presence.
            day: Optional ISO date string (YYYY-MM-DD) for status change date filter.
            query: Optional text to match against the label or id prefix.

        Returns:
            List of matching `Insight` records.
        """
        start = _parse_instant(window_start)
        end = _parse_instant(window_end)
        changed_on = dt.date.fromisoformat(day) if day else None
        wanted = set(statuses) if statuses else None
        needle = query.lower() if query else None
        kept = []
        for insight in self._store.insights.values():
            if not self._is_mine(insight):
                continue
            if insight.dismissed_at is not None:
                continue
            if insight.merged_into_insight_id is not None:
                continue
            if changed_on is not None:
                # When filtering by day, statuses represent state transitions rather than current states.
                if not _has_changed_on(insight, changed_on, wanted):
                    continue
            elif wanted is not None and insight.status not in wanted:
                continue
            # Filter by the most recent sighting timestamp to match active issues in the window.
            if start is not None and insight.updated_at < start:
                continue
            if end is not None and insight.updated_at > end:
                continue
            if investigation_id is not None and not any(
                o.investigation_id == investigation_id
                for o in self._list_owned_occurrences(insight.insight_id)
            ):
                continue
            if has_root_cause is not None and (
                bool(self.list_root_causes(insight.insight_id))
                != has_root_cause
            ):
                continue
            if needle is not None and not _matches_query(insight, needle):
                continue
            kept.append(insight)
        return kept

    def _list_owned_occurrences(
        self, insight_id: str
    ) -> list[InsightOccurrence]:
        """Returns all occurrences belonging to an insight.

        Occurrences directly reference their active insight ID following merges.

        Args:
            insight_id: Unique identifier of the insight.

        Returns:
            List of `InsightOccurrence` records belonging to this insight and agent.
        """
        return [
            occurrence
            for occurrence in self._store.insight_occurrences
            if occurrence.observed_agent_key == self._observed_agent_key
            and occurrence.insight_id == insight_id
        ]

    def _list_counted_investigations(
        self, start_day: dt.date, end_day: dt.date, ambient: bool | None
    ) -> dict[str, tuple[dt.date, bool, int]]:
        """Lists the investigations the per-day figures of a range count.

        Args:
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `is_counted_investigation` counts.

        Returns:
            For each of this agent's investigations `is_counted_investigation`
            accepts whose window ended in the range: the UTC day of its window
            end, whether `is_share_investigation` accepts it, and its
            `trajectories_scanned`, keyed by id.
        """
        counted: dict[str, tuple[dt.date, bool, int]] = {}
        for investigation in self._store.investigations.values():
            if (
                investigation.observed_agent_key != self._observed_agent_key
                or not is_counted_investigation(investigation, ambient)
            ):
                continue
            end = _parse_instant(investigation.window_end)
            if end is None:
                continue
            day = end.astimezone(dt.UTC).date()
            if start_day <= day <= end_day:
                counted[investigation.investigation_id] = (
                    day,
                    is_share_investigation(investigation),
                    investigation.counters.trajectories_scanned,
                )
        return counted

    def _resolve_first_seen(self, oldest: InsightOccurrence) -> dt.datetime:
        """Resolves when an insight was first seen from its oldest occurrence.

        Reads this agent's investigation of any trigger and any status, not
        only those a share is estimated from.

        Args:
            oldest: The oldest occurrence the insight owns.

        Returns:
            The window end of the occurrence's investigation, or the
            occurrence's `created_at` when the investigation has no record or
            no window; in UTC, as BigQuery answers a timestamp, so its date is
            the UTC day.
        """
        investigation = self._store.investigations.get(oldest.investigation_id)
        mine = (
            investigation is not None
            and investigation.observed_agent_key == self._observed_agent_key
        )
        seen = (
            _parse_instant(investigation.window_end) if mine else None
        ) or oldest.created_at
        # A time stored without a zone is UTC, as `_parse_instant` reads it,
        # not the local time `astimezone` would take it for.
        if seen.tzinfo is None:
            seen = seen.replace(tzinfo=dt.UTC)
        return seen.astimezone(dt.UTC)

    def _list_share_windows(self) -> dict[str, tuple[dt.datetime, int]]:
        """Lists the investigations an insight's share is estimated from.

        Returns:
            For each of this agent's investigations `is_share_investigation`
            accepts, its window end and `trajectories_scanned`, keyed by id.
        """
        windows: dict[str, tuple[dt.datetime, int]] = {}
        for investigation in self._store.investigations.values():
            if (
                investigation.observed_agent_key != self._observed_agent_key
                or not is_share_investigation(investigation)
            ):
                continue
            end = _parse_instant(investigation.window_end)
            if end is not None:
                windows[investigation.investigation_id] = (
                    end,
                    investigation.counters.trajectories_scanned,
                )
        return windows

    def _build_insight_view(
        self,
        insight: Insight,
        windows: dict[str, tuple[dt.datetime, int]] | None = None,
        *,
        investigation_id: str | None = None,
    ) -> InsightView:
        """Assembles an `InsightView` with aggregated stats for an insight.

        Args:
            insight: Base insight record.
            windows: The investigations its share is estimated from, as
                `_list_share_windows` returns them; read from the store when
                None.
            investigation_id: When set, the share is that investigation's,
                and the view says what that investigation saw of the insight.

        Returns:
            `InsightView` combining insight attributes with occurrence and
            trajectory counts and the estimates for all traffic.
        """
        owned = self._list_owned_occurrences(insight.insight_id)
        newest = max(
            owned, key=lambda o: (o.created_at, o.occurrence_id), default=None
        )
        oldest = min(
            owned, key=lambda o: (o.created_at, o.occurrence_id), default=None
        )
        history = self.list_root_causes(insight.insight_id, history=True)
        context_ids = list(
            dict.fromkeys(r.context_id for r in history if r.context_id)
        )
        estimates = [
            o.estimated_trajectory_count
            for o in owned
            if o.estimated_trajectory_count is not None
        ]
        return InsightView(
            **insight.model_dump(),
            occurrence_count=len(owned),
            trajectory_count=sum(o.trajectory_count for o in owned),
            estimated_trajectory_count=sum(estimates) if estimates else None,
            impact=compute_impact(owned),
            estimated_share=compute_estimated_share(
                owned,
                self._list_share_windows() if windows is None else windows,
                investigation_id=investigation_id,
            ),
            last_investigation_id=newest.investigation_id if newest else None,
            last_investigation_at=newest.created_at if newest else None,
            first_seen_at=self._resolve_first_seen(oldest) if oldest else None,
            first_investigation_id=(
                oldest.investigation_id if oldest else None
            ),
            in_investigation=(
                _build_sighting(
                    [o for o in owned if o.investigation_id == investigation_id]
                )
                if investigation_id
                else None
            ),
            has_root_cause=bool(history),
            root_cause_context_ids=context_ids,
        )


def _build_sighting(
    occurrences: Sequence[InsightOccurrence],
) -> InvestigationSighting:
    """Sums what one investigation saw of an insight.

    The same figures `BigQueryInsightReader._build_in_run_ctes` computes in
    SQL.

    Args:
        occurrences: The occurrences the insight owns in the investigation.

    Returns:
        Their counts. Trajectories are counted once each by ID, unless an
        occurrence counts trajectories it lists no ID for, in which case the
        occurrences' counts are summed.
    """
    estimates = [
        o.estimated_trajectory_count
        for o in occurrences
        if o.estimated_trajectory_count is not None
    ]
    has_unlisted = any(
        not o.trajectory_ids and o.trajectory_count > 0 for o in occurrences
    )
    return InvestigationSighting(
        occurrence_count=len(occurrences),
        trajectory_count=(
            sum(o.trajectory_count for o in occurrences)
            if has_unlisted
            else len({t for o in occurrences for t in o.trajectory_ids})
        ),
        finding_count=sum(o.finding_count for o in occurrences),
        estimated_trajectory_count=sum(estimates) if estimates else None,
    )


def _matches_query(insight: Insight, needle: str) -> bool:
    """Returns whether the insight's label contains the text or its id starts with it.

    The same test `BigQueryInsightReader._build_insight_filters` applies in SQL.

    Args:
        insight: The insight to test.
        needle: The text to look for, already lowercased.

    Returns:
        True if the label contains `needle` or the id starts with it.
    """
    return (
        needle in insight.label.lower()
        or insight.insight_id.lower().startswith(needle)
    )


def _has_changed_on(
    insight: Insight, day: dt.date, wanted: set[InsightStatus] | None
) -> bool:
    """Checks whether an insight was created (NEW) or resolved (RESOLVED) on a UTC day.

    Args:
        insight: Insight record to check.
        day: Target UTC calendar day.
        wanted: Optional set of statuses to restrict the check to.

    Returns:
        True if the insight transitioned to a wanted status on the specified day.
    """

    def is_on_day(moment: dt.datetime | None) -> bool:
        return moment is not None and moment.astimezone(dt.UTC).date() == day

    # Evaluated against the insight created_at timestamp in UTC, whereas the
    # dashboard home chart groups by the creating investigation's window_end date.
    found = is_on_day(insight.created_at) and (
        wanted is None or InsightStatus.NEW in wanted
    )
    resolved = is_on_day(insight.resolved_at) and (
        wanted is None or InsightStatus.RESOLVED in wanted
    )
    return found or resolved


def _compute_recency_key(view: InsightView) -> tuple[object, ...]:
    """Sort key for ordering insights by recency descending.

    Breaks timestamp ties using `insight_id` to guarantee stable pagination.

    Args:
        view: Insight view to compute the sort key for.

    Returns:
        Tuple representing the sort key.
    """
    return (-view.updated_at.timestamp(), view.insight_id)


def _parse_instant(stamp: str | None) -> dt.datetime | None:
    """Parses an ISO timestamp string into an offset-aware UTC datetime.

    Args:
        stamp: ISO timestamp string or None.

    Returns:
        Offset-aware UTC datetime, or None if unparseable or empty.
    """
    if not stamp:
        return None
    try:
        moment = dt.datetime.fromisoformat(stamp)
    except ValueError:
        logger.warning("insights: unparseable window bound %r", stamp)
        return None
    return moment if moment.tzinfo else moment.replace(tzinfo=dt.UTC)
