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

"""Storage contracts for writing and curating insights and occurrences.

Implemented by `bigquery_store.BigQueryInsightStore` for deployments and
`standalone.InMemoryInsightStore` for standalone mode. Kept separate from
`reader.InsightReader` so read-only callers cannot invoke write operations.

On `merge_insight`, BigQuery records a `merged_into_insight_id` pointer and
resolves ownership at read time, whereas `InMemoryInsightStore` reassigns
occurrences and root causes directly on write. Both produce identical results
through `InsightReader`.
"""

from __future__ import annotations

import datetime as dt
from typing import TYPE_CHECKING, Protocol, runtime_checkable

if TYPE_CHECKING:
    from collections.abc import Mapping, Sequence

    from ambient_quality_agent.tools.insights.clustering import Cluster
    from ambient_quality_agent.tools.insights.models import (
        Insight,
        InsightOccurrence,
    )


class InsightWriter(Protocol):
    """Write interface used by `insight_correlation` during an investigation.

    Kept narrower than `InsightStore` so workflow test doubles and
    `quality.store.JsonInsightStore` only need to implement the correlation
    operations without operator curation methods.
    """

    def delete_failed_insights(self, investigation_id: str) -> None:
        """Erase a previous attempt of ``investigation_id`` so a retry starts clean.

        Drops this agent's occurrences for the investigation, then the insights that
        deletion left with no occurrence at all. Order matters: the orphan check
        reads the occurrence set as it stands *after* the first step, or it
        would spare an insight held up only by the rows being removed.

        Args:
            investigation_id: Identifier of the investigation being cleared.
        """

    def find_existing_insights(
        self, candidates: Sequence[Cluster]
    ) -> dict[int, str | None]:
        """Map each candidate to the open insight the judge deems the same.

        Candidates are keyed by position, because labels are free text and could
        collide. What is offered to the judge:

        - Resolved insights are skipped, so a recurrence after resolution mints
          a new insight instead of reopening the old one.
        - A merged insight is skipped, so the next sweep attaches the recurrence
          to the target an operator chose rather than the row they hid.
        - A dismissed one is deliberately still matched. It stays hidden either
          way, and skipping it would mint a fresh insight every sweep for
          exactly the defect somebody asked not to see.

        Each candidate is compared only against insights attributed to the same
        agent (`matching.match_candidates_by_scope`), matching
        `Cluster.agent_id` against `Insight.agent_id` and defaulting empty
        values to the store's root agent.

        Ordered newest-updated first, ``insight_id`` breaking ties -- a sweep
        stamps one timestamp across everything it touches, so ties are routine,
        and the order decides which batch of labels the judge answers from.

        Args:
            candidates: Sequence of candidate clusters to match.

        Returns:
            ``{candidate index: matched insight id or None}``. An absent key and
            a ``None`` both mean no match.

        Raises:
            Exception: Whatever the judge raised, if it raised for every agent
                it was asked about.
        """

    def list_open_insights(self) -> list[Insight]:
        """List the insights a sweep's candidates may attach to, newest first.

        The same selection `find_existing_insights` offers its judge: resolved
        and merged insights are skipped, dismissed ones kept. The
        correlation loop ranks this list directly, so both paths attach a
        candidate to the same set of insights.

        Ordered by ``updated_at`` descending, ``insight_id`` breaking ties.

        Returns:
            This agent's open insights across every attributed agent; callers
            scope them by `Insight.agent_id`.
        """

    def save_investigation_result(
        self,
        new_insights: Sequence[Insight],
        seen_insight_ids: Sequence[str],
        recurring_insight_ids: Sequence[str],
        occurrences: Sequence[InsightOccurrence],
        now: dt.datetime,
        *,
        relabelled: Mapping[str, str] | None = None,
    ) -> None:
        """Write a sweep's correlation result: mint, append, date, mark.

        A sweep establishes two separate facts about an insight it already had.
        ``seen_insight_ids`` is every insight a candidate matched, and dating
        those to ``now`` is what leaves `resolve_stale_insights` measuring from
        the last sighting. ``recurring_insight_ids`` is the subset a verdict
        confirmed, and only those change status, because an absent verdict is
        not a recurrence. The second set is contained in the first.

        ``relabelled`` renames an insight to the wording verification settled
        on, so the label a reader sees is the label the next sweep matches
        against.

        Both facts about a seen insight have to land together: no reader may
        observe one dated to this sweep while its status still says it was never
        seen again.

        Args:
            new_insights: Newly minted insights to insert.
            seen_insight_ids: Insight IDs matched by current candidates.
            recurring_insight_ids: Subset of seen insights confirmed by verdict.
            occurrences: Occurrences to persist for this investigation.
            now: Sighting timestamp.
            relabelled: Optional mapping of insight IDs to replacement labels.
        """

    def resolve_stale_insights(
        self, now: dt.datetime, window_days: int
    ) -> None:
        """Resolve this agent's insights unseen for ``window_days``.

        ``0`` disables it -- the documented "auto-resolve off" setting, which
        must touch nothing rather than resolve everything against a zero-day
        cutoff.

        Stamps ``resolved_at`` as well as the status, because when an issue went
        away is a fact nothing else records, and it cannot go in ``updated_at``:
        that is the last sighting, and it is what this very cutoff reads.
        Already-resolved insights are left alone, so a later sweep does not
        restamp a date it already wrote.

        Args:
            now: Timestamp marking resolution.
            window_days: Days of inactivity before an insight is resolved (0
                disables resolution).
        """


@runtime_checkable
class CandidateRecorder(Protocol):
    """Optional hook for a writer that measures what correlation grouped.

    The batch path shows a sweep's candidates to the writer by asking
    `InsightWriter.find_existing_insights` to match them. The correlation loop
    matches a cluster in the call that builds it, so nothing carries the
    candidates to the writer, and the occurrence saved for each one keeps only
    `clustering.MAX_EXAMPLES` of its findings. An offline evaluation harness
    that reports which findings landed together implements this; a
    deployment's store does not, and `insight_correlation` skips the call for a
    writer without it.
    """

    def record_candidates(
        self,
        candidates: Sequence[Cluster],
        matched_by_cluster: Mapping[int, str | None],
    ) -> None:
        """Records the candidates a sweep built and the insight each matched.

        Args:
            candidates: The sweep's candidate clusters, by position.
            matched_by_cluster: Candidate position to the id of the open
                insight it matched, or ``None`` where it matched none.
        """


class InsightStore(InsightWriter, Protocol):
    """A complete store: everything a sweep writes, plus what an operator does.

    `insight_tools` is typed to this, because dismissing and merging are the two
    things the dashboard can do to an insight that no sweep does.
    """

    def dismiss_insight(self, insight_id: str) -> bool:
        """Hide one insight from the list; return whether it exists.

        Idempotent, and deliberately so: the dashboard's button is one click
        with no undo, and a double click must not read as a failure. Dismissing
        twice keeps the first judgement's time, so the caller can still tell
        "already dismissed" from "no such insight".

        Args:
            insight_id: Unique insight identifier.

        Returns:
            True if the insight existed and was dismissed, False otherwise.
        """

    def merge_insight(self, *, insight_id: str, target_insight_id: str) -> bool:
        """Record ``insight_id`` as a duplicate of ``target_insight_id``.

        Neither insight is better than the other; which is which is decided by
        the order an operator clicked. Afterwards the target answers for both:
        its occurrences, its root causes, and a span covering the union of what
        the two had seen.

        Chains flatten as they are written. Merging A into B and then B into C
        must leave A answering C, not B -- anything already pointing at the
        source moves with it.

        Refuses, returning ``False``, on self-merge, when the source or target
        does not exist, or when either the source or the target is already
        merged into something. The check and the move are one step: the
        dashboard fires several of these concurrently at one target, so a
        separate check could be true when it ran and false when the write
        landed.

        Not undoable, on either implementation.

        Args:
            insight_id: Duplicate insight identifier to merge away.
            target_insight_id: Target canonical insight identifier.

        Returns:
            True if the merge succeeded, False on self-merge, if either
            insight is unknown, or if the source or target is already merged.
        """
