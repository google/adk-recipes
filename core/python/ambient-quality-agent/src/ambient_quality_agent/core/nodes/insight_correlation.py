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

"""The ``insight_correlation`` node

Wiring::

    insight_correlation_node ── delete_failed_insights() ──► InsightWriter (Protocol)
        │ merge_finding_sets() ◄── state["finding_sets"]        ▲ implements
        │                                                   BigQueryInsightStore,
        │ _stage.StageReporter                              InMemoryInsightStore
        │   write() as clustering and verification start,
        │   keep_alive() from clustering through matching
        │
        ├── batch: _cluster_batch()
        │     clustering.cluster_and_label() ◄── model_call_factory()
        │       validate_clusters(), attach_examples()
        │     merge.merge_clusters() ◄── merge_call_factory()
        │
        └── loop: _correlate_loop()
              InsightWriter.list_open_insights()
              correlation_loop.correlate_findings()
                ◄── correlation_call_factory(), embedding_call_factory()
              attach_examples()
              on embeddings.EmbeddingError: the batch branch above
        ▼
    _verify() ──► verification.verify_clusters() ◄── verification_call_factory()
        │ _build_cluster_without_turns(), _Verdicts.to_match
        ▼
    batch: InsightWriter.find_existing_insights(), via _build_match_candidate()
    loop: the loop's own matches, for the clusters verification kept
          ──► CandidateRecorder.record_candidates(), where the writer has it
        │
        ▼
    _build_records_to_save() ──► InsightWriter.save_investigation_result()
        │ compute_estimated_trajectory_count() ◄── state["trajectories_represented"]
        ▼
    InsightWriter.resolve_stale_insights(), skipped on custom-triggered
    investigations and on sweeps that judged no trajectory

Clusters this investigation's findings into labeled candidate issues, one
attributed agent (root or sub-agent) at a time. When
``insights_verification_enabled`` is true (it is off by default), verifies the
largest `MAX_VERIFIED_CLUSTERS` clusters against their own trajectories. Matches
unrejected candidates against insights from earlier investigations for the same
attributed agent, and writes one occurrence per candidate so recurring defects
are tracked as a single insight with history rather than reported as new
findings every investigation.

Flow: findings -> candidate clusters -> one occurrence per candidate, and then,
based on the candidate's verification verdict:

  - tracked and matched: that insight is marked recurring;
  - tracked and unmatched: a new insight is minted;
  - unjudged, the pass having skipped the candidate or failed on it: nothing is
    minted and the occurrence names no insight, but a matched insight is dated
    to this investigation so it does not age out unseen;
  - rejected: never matched, nothing minted, the occurrence names no insight.

A negative verdict only rejects under ``insights_verification_enforced``.
Unenforced, the candidate stays tracked with the verdict attached, so a
trajectory too thin to prove the defect leaves a triager the judge's reading
rather than silence.

When verification is disabled, no candidate is judged or withheld, and every
candidate takes one of the first two branches.

``insights_correlation_mode`` picks how candidates are built, checked and
matched. The batch path clusters in large calls, merges across chunks,
verifies whole conversations, and matches on the label verification refined.
The correlation loop builds one cluster per model call and matches it to a
stored insight in the same call. Verification runs in both modes when
``insights_verification_enabled`` is set: the loop's matches are only applied
after it, so an enforced rejection withholds a loop cluster from its insight as
it does a batch one. When embedding fails, the sweep falls back to the batch
path, with a warning.
"""

from __future__ import annotations

import dataclasses
import datetime as dt
import logging
from collections.abc import Mapping, Sequence

from ambient_quality_agent import config as config_module
from ambient_quality_agent.core._logging import log_node_run
from ambient_quality_agent.core.nodes import _common, _stage, _sweep
from ambient_quality_agent.core.state import (
    WorkflowState,
    add_counts,
    count_judged_trajectories,
)
from ambient_quality_agent.tools.agent_revision import (
    AgentRevision,
    resolve_latest_revision,
)
from ambient_quality_agent.tools.insights import (
    clustering,
    correlation_loop,
    embeddings,
    merge,
    verification,
)
from ambient_quality_agent.tools.insights.clustering import (
    Cluster,
    ClusteringInfo,
)
from ambient_quality_agent.tools.insights.findings import (
    Finding,
    FindingSet,
    merge_finding_sets,
)
from ambient_quality_agent.tools.insights.models import (
    ClusterVerification,
    Insight,
    InsightOccurrence,
    InsightStatus,
    OccurrenceState,
    mint_id,
)
from ambient_quality_agent.tools.insights.store import (
    CandidateRecorder,
    InsightWriter,
)
from ambient_quality_agent.tools.insights.verification import VerifyInfo
from ambient_quality_agent.tools.investigations.models import (
    CUSTOM_TRIGGER_TYPE,
    StageProgress,
)
from google.adk.agents.context import Context
from google.adk.events.event import Event
from google.adk.sessions.state import State
from google.adk.workflow import node

logger = logging.getLogger(__name__)


@dataclasses.dataclass(frozen=True)
class _Verdict:
    """What the verification pass settled on for one candidate cluster.

    `state` is the decision and the only thing downstream reads: the pass
    tracked the candidate, threw it out, or reached no verdict on it. A pass
    that did not run tracks every candidate, so no reader of this has to know
    whether it ran -- nothing was withheld from a check nobody made.
    """

    state: OccurrenceState

    analyses: dict[str, ClusterVerification] = dataclasses.field(
        default_factory=dict
    )
    """The verdict as `InsightOccurrence.analyses` carries it, empty unless the
    pass reached one."""

    examined_trajectory_ids: frozenset[str] = frozenset()
    """Trajectories the verification pass inspected, marked ``examined`` on the
    occurrence's examples."""

    @property
    def flagged(self) -> bool:
        """Whether the judge came back negative on this candidate.

        Not `state`: unenforced, a negative verdict leaves the candidate
        tracked, and this is all that distinguishes it from a clean one.
        """
        record = self.analyses.get(verification.ANALYSIS_STEP)
        return record is not None and not record.valid


@dataclasses.dataclass(frozen=True)
class _Verdicts:
    """The verification pass's whole answer for one sweep."""

    per_cluster: list[_Verdict]
    """One verdict per candidate, indexed by cluster index."""

    tally: VerifyInfo
    """The outcome counts, all zero when the pass did not run."""

    @property
    def to_match(self) -> list[int]:
        """Indices of the clusters to put to the matching judge, in order.

        Everything but a rejection. A rejected candidate tracks no insight, so
        asking the judge which one it resurfaces is a question with no consumer;
        an unjudged one still has to find the insight it belongs to, in order to
        keep that insight alive.
        """
        return [
            index
            for index, verdict in enumerate(self.per_cluster)
            if verdict.state is not OccurrenceState.REJECTED
        ]


_Candidate = tuple[Cluster, str | None, _Verdict]
"""One cluster, the insight it matched (``None`` when it matched none, and
always for a rejected cluster, which is never matched at all), and what the
verification pass settled on for it."""


@node(name="insight_correlation")
@log_node_run("insight_correlation")
def insight_correlation_node(ctx: Context) -> Event:
    """Correlate this sweep's findings into deduplicated insights and store them in a db."""
    state = ctx.state
    # This node runs inside the durable investigation LRO, whose only window is
    # Cloud Logging -- the record_progress_event goes to the chat stream, not the logs.
    # So log each milestone at INFO (once per sweep, not noisy) so a deployed run
    # is observable without reading BigQuery.
    investigation_id = state.get("investigation_id", "")
    auto_resolve_days = state.get("insights_auto_resolve_days", 0)
    trigger_type = state.get("trigger_type", "")
    verification_enabled = config_module.is_verification_enabled(
        state.get("insights_verification_enabled")
    )
    verification_enforced = config_module.is_verification_enforced(
        state.get("insights_verification_enforced")
    )
    store = _common.insight_store_factory(ctx)
    now = dt.datetime.now(dt.UTC)

    # Erase any prior attempt of this investigation before anything else, so a crash-retry
    # cannot leave the earlier attempt's insights orphaned or double-counted.
    store.delete_failed_insights(investigation_id)

    # Merge findings across all sweep scopes to establish stable finding IDs.
    raw_sets = state.get("finding_sets") or []
    finding_set = merge_finding_sets(raw_sets)
    findings = finding_set.findings
    logger.info(
        "insight_correlation: investigation_id=%s cleaned prior attempt; merged %d finding "
        "set(s) into %d failed rubric(s) and the agent configuration(s) of "
        "%d session(s).",
        investigation_id,
        len(raw_sets),
        len(findings),
        len(finding_set.agent_revisions),
    )
    if findings:
        reporter = _stage.StageReporter(state)
        use_loop = config_module.is_loop_correlation(
            state.get("insights_correlation_mode")
        )
        # Clustering, merging, verifying and matching are each one long model
        # call that reports nothing until it returns.
        with reporter.keep_alive():
            reporter.write(
                StageProgress(stage="Clustering", findings=len(findings))
            )
            loop_matches: list[str | None] | None = None
            if use_loop:
                try:
                    clusters, clustering_info, loop_matches = _correlate_loop(
                        finding_set, store, ctx
                    )
                except embeddings.EmbeddingError:
                    # Without embeddings a prompt has no candidates, so
                    # the batch path, tested and complete, correlates this
                    # sweep instead; the next sweep tries the loop again.
                    logger.warning(
                        "insight_correlation: investigation_id=%s embedding "
                        "failed; correlating this sweep in batch.",
                        investigation_id,
                        exc_info=True,
                    )
                    use_loop = False
            if not use_loop:
                clusters, clustering_info = _cluster_batch(finding_set, ctx)
            if verification_enabled and clusters:
                reporter.write(
                    StageProgress(stage="Verification", clusters=len(clusters))
                )
            verdicts = _verify(
                clusters,
                ctx,
                agent_definitions=finding_set.agent_revisions,
                enabled=verification_enabled,
                enforced=verification_enforced,
            )
            # Verification has read the turns, and from here on only the store
            # sees the examples. The trajectory archive keeps the conversation
            # under the example's trajectory id and expires it after its
            # retention period; a copy on the occurrence would never expire.
            clusters = [_build_cluster_without_turns(c) for c in clusters]
            to_match = verdicts.to_match
            if loop_matches is not None:
                matched_by_cluster = {
                    index: loop_matches[index] for index in to_match
                }
                # No `find_existing_insights` call shows these candidates to
                # the writer, so a writer that measures the grouping is told
                # here what the loop built, in the form and order the batch
                # path would have put them to matching.
                if isinstance(store, CandidateRecorder):
                    store.record_candidates(
                        [
                            _build_match_candidate(
                                clusters[index], verdicts.per_cluster[index]
                            )
                            for index in to_match
                        ],
                        {
                            position: matched_by_cluster[index]
                            for position, index in enumerate(to_match)
                        },
                    )
            else:
                # `find_existing_insights` keys its answer by position in the
                # list it was given, so the candidate's own index has to be read
                # back out of `to_match` -- a sighting filed under the wrong
                # cluster would attach to someone else's insight.
                matches = store.find_existing_insights(
                    [
                        _build_match_candidate(
                            clusters[index], verdicts.per_cluster[index]
                        )
                        for index in to_match
                    ]
                )
                matched_by_cluster = {
                    to_match[position]: insight_id
                    for position, insight_id in matches.items()
                }
        candidates: list[_Candidate] = [
            (
                cluster,
                matched_by_cluster.get(index),
                verdicts.per_cluster[index],
            )
            for index, cluster in enumerate(clusters)
        ]
        new_insights, seen_ids, recurring_ids, relabelled, occurrences = (
            _build_records_to_save(candidates, state, now)
        )
        store.save_investigation_result(
            new_insights,
            seen_ids,
            recurring_ids,
            occurrences,
            now,
            relabelled=relabelled,
        )
        add_counts(
            state,
            clusters_created=len(clusters),
            clusters_verified=verdicts.tally.verified,
            clusters_rejected=verdicts.tally.rejected,
            clusters_verify_skipped=verdicts.tally.skipped,
            clusters_verify_failed=verdicts.tally.failed,
            insights_created=len(new_insights),
            insights_recurring=len(recurring_ids),
            findings_errored=clustering_info.errored_findings,
            findings_unclustered=clustering_info.unclustered_findings,
        )
        text = _render_correlation_summary(
            findings,
            candidates,
            clustering_info,
            verdicts.tally,
            enforced=verification_enforced,
            root_agent_id=state["observed_agent_name"],
        )
        logger.info(
            "insight_correlation: investigation_id=%s persisted %d cluster(s) as %d new "
            "insight(s) + %d recurring; %d flagged by the judge and %d "
            "unjudged; %d occurrence(s).",
            investigation_id,
            len(clusters),
            len(new_insights),
            len(recurring_ids),
            verdicts.tally.rejected,
            verdicts.tally.skipped + verdicts.tally.failed,
            len(occurrences),
        )
    else:
        text = "**Insights:** no failed rubrics to correlate.\n"
        logger.info(
            "insight_correlation: investigation_id=%s no failed rubrics; nothing to persist.",
            investigation_id,
        )

    # Auto-resolution runs on ambient sweeps to retire stale insights based on
    # continuous observation over time. Custom sweeps target user-selected
    # sessions and skip auto-resolution to avoid retiring unexamined insights.
    #
    # Custom sweeps still record sightings for matched telemetry, which is
    # mostly right: their selector ran against real production telemetry. The
    # residual wrong case is a selector naming an old window, refreshing recency
    # as though the defect were seen today. Bounded, and visible on the investigation
    # record; the fix if it bites is a `last_ambient_seen_at` column that only
    # ambient sweeps advance.
    judged = count_judged_trajectories(state)
    if trigger_type == CUSTOM_TRIGGER_TYPE:
        logger.info(
            "insight_correlation: investigation_id=%s custom run; skipped auto-resolution.",
            investigation_id,
        )
    elif not judged:
        # Resolution reads absence as evidence, so it needs a sweep that looked.
        # A sweep can finish having judged nothing and still succeed: the window
        # held no trajectories, or every evaluation errored (a reviewer whose
        # every reply is unparsable does not fail the sweep). Retiring insights
        # on that evidence would turn a telemetry or reviewer outage lasting
        # longer than the window into a clean board.
        logger.warning(
            "insight_correlation: investigation_id=%s no trajectory was judged; "
            "skipped auto-resolution.",
            investigation_id,
        )
    else:
        store.resolve_stale_insights(now, auto_resolve_days)
        logger.info(
            "insight_correlation: investigation_id=%s resolved insights stale beyond "
            "%s day(s), on %d judged trajectory/trajectories.",
            investigation_id,
            auto_resolve_days,
            judged,
        )

    return WorkflowState.record_progress_event(
        state, text, "insight_correlation"
    )


def _cluster_batch(
    finding_set: FindingSet, ctx: Context
) -> tuple[list[Cluster], ClusteringInfo]:
    """Cluster, ground, evidence and merge findings with batch model calls.

    Args:
        finding_set: The sweep's merged findings and their trajectories.
        ctx: Workflow context.

    Returns:
        The merged candidate clusters, and the findings left out by cause.
    """
    findings = finding_set.findings
    clusters, findings_skipped_to_errors = clustering.cluster_and_label(
        findings,
        root_agent_id=ctx.state["observed_agent_name"],
        model_call=_common.model_call_factory(ctx),
    )
    clusters = clustering.validate_clusters(clusters, len(findings))
    clustered = len({fid for c in clusters for fid in c.finding_ids})
    clustering_info = ClusteringInfo(
        errored_findings=findings_skipped_to_errors,
        unclustered_findings=len(findings)
        - findings_skipped_to_errors
        - clustered,
    )
    clusters = clustering.attach_examples(
        clusters, findings, finding_set.turns_by_trajectory
    )
    # After the evidence, so a folded candidate keeps a real trace, and
    # before the store, which matches candidates against saved insights but
    # never against each other -- two chunks' wordings of one defect would
    # otherwise mint an insight each.
    clusters = merge.merge_clusters(
        clusters, model_call=_common.merge_call_factory(ctx)
    )
    return clusters, clustering_info


def _correlate_loop(
    finding_set: FindingSet, store: InsightWriter, ctx: Context
) -> tuple[list[Cluster], ClusteringInfo, list[str | None]]:
    """Group findings and match them to insights with the correlation loop.

    Each turn builds one cluster and decides, in the same model call,
    whether it is one of `InsightWriter.list_open_insights` or a new issue. No
    `merge` pass or `find_existing_insights` call follows; `_verify` still runs
    when verification is enabled.

    Args:
        finding_set: The sweep's merged findings and their trajectories.
        store: The insight store, read for the open insights.
        ctx: Workflow context.

    Returns:
        The candidate clusters with evidence attached, the findings left out
        by cause, and the stored insight each cluster attaches to (``None``
        for a new issue), parallel to the clusters.
    """
    result = correlation_loop.correlate_findings(
        finding_set.findings,
        root_agent_id=ctx.state["observed_agent_name"],
        open_insights=store.list_open_insights(),
        model_call=_common.correlation_call_factory(ctx),
        embed_call=_common.embedding_call_factory(ctx),
    )
    clusters = clustering.attach_examples(
        result.clusters, finding_set.findings, finding_set.turns_by_trajectory
    )
    return clusters, result.info, result.matched_insight_ids


def _verify(
    clusters: list[Cluster],
    ctx: Context,
    *,
    agent_definitions: dict[str, list[AgentRevision]],
    enabled: bool,
    enforced: bool,
) -> _Verdicts:
    """Judges candidate clusters and returns their verification verdicts.

    When `enabled` is False, skips model calls and marks every candidate
    `TRACKED` with an empty `VerifyInfo` tally so summary lines and counters do
    not report a verification pass that did not run.

    When `enforced` is True, a negative verdict marks the candidate `REJECTED`
    and withholds it from minting or matching an insight; when False, the
    candidate remains `TRACKED` with the verdict attached in `analyses`.

    Args:
        clusters: Candidate clusters to verify.
        ctx: Workflow execution context.
        agent_definitions: Mapping of trajectory ID to agent revisions.
        enabled: Whether verification is enabled.
        enforced: Whether negative verdicts reject candidates.

    Returns:
        `_Verdicts` containing per-cluster verdicts and outcome counts.
    """
    if not enabled:
        return _Verdicts(
            [_Verdict(OccurrenceState.TRACKED) for _ in clusters], VerifyInfo()
        )

    try:
        outcomes, tally = verification.verify_clusters(
            clusters,
            model_call=_common.verification_call_factory(ctx),
            agent_definitions=agent_definitions,
        )
    except Exception:
        # `verify_clusters` raises when every call it made failed, which in a
        # sweep holding one judgeable cluster is one transient error. Letting
        # that escape discards the clustering and merge spend and writes no
        # audit row at all, when UNJUDGED already means what happened.
        logger.exception("insight_correlation: the verification pass failed.")
        return _Verdicts(
            [_Verdict(OccurrenceState.UNJUDGED) for _ in clusters],
            VerifyInfo(failed=len(clusters)),
        )
    per_cluster: list[_Verdict] = []
    for index in range(len(clusters)):
        outcome = outcomes.get(index)
        if outcome is None:
            # The pass skipped this candidate or failed on it. Absence is no
            # verdict rather than a negative one, and it is the occurrence's
            # state because an unchecked finding a reader cannot tell from a
            # verified one is what the pass exists to prevent.
            per_cluster.append(_Verdict(OccurrenceState.UNJUDGED))
            continue
        state = (
            OccurrenceState.REJECTED
            if outcome.rejected and enforced
            else OccurrenceState.TRACKED
        )
        per_cluster.append(
            _Verdict(
                state,
                analyses={verification.ANALYSIS_STEP: outcome.verification},
                examined_trajectory_ids=frozenset(
                    outcome.examined_trajectory_ids
                ),
            )
        )
    return _Verdicts(per_cluster, tally)


def _render_correlation_summary(
    findings: list[Finding],
    candidates: list[_Candidate],
    clustering_info: ClusteringInfo,
    verify_info: VerifyInfo,
    *,
    enforced: bool,
    root_agent_id: str,
) -> str:
    """Format the correlation result as human-readable markdown for the investigation log.

    Summarizes the grouping of findings into candidate clusters, recurrence
    matches against existing insights, and cluster status breakdown. Includes a
    candidate's `agent_id` only for sub-agents to keep single-agent sweep logs
    concise.

    Args:
        findings: The sweep's findings.
        candidates: Each cluster with its matched insight and verdict.
        clustering_info: Findings that produced no insight, by cause.
        verify_info: The verification pass's outcome counts.
        enforced: Whether a negative verdict rejects its candidate.
        root_agent_id: Name of the observed root agent.

    Returns:
        The summary as markdown.
    """
    statuses: list[str] = []
    lines = []
    for cluster, matched_id, verdict in candidates:
        # `new` and `recurring` are what the header counts as insights, so a
        # candidate that minted none must not land in either.
        if verdict.state is OccurrenceState.UNJUDGED:
            status = "unjudged"
        elif verdict.state is OccurrenceState.REJECTED:
            status = "rejected"
        else:
            status = "recurring" if matched_id else "new"
        statuses.append(status)
        # Distinguish flagged-but-tracked candidates in the log line without
        # altering status counts in the header summary.
        shown = (
            f"{status}, flagged"
            if verdict.flagged and verdict.state is OccurrenceState.TRACKED
            else status
        )
        if cluster.agent_id and cluster.agent_id != root_agent_id:
            shown = f"{shown}, agent `{cluster.agent_id}`"
        cases = [e.trajectory_id for e in cluster.examples if e.trajectory_id]
        cases_text = ", ".join(cases) if cases else "no case ids"
        lines.append(
            f"- _{cluster.label}_ ({shown}): {cluster.finding_count} rubric(s) "
            f"across {cluster.trajectory_count} trace(s); cases: {cases_text}\n"
        )
    header = (
        f"**Insights:** {len(findings)} failed rubric(s) grouped into "
        f"{len(candidates)} candidate issue(s): {statuses.count('new')} new, "
        f"{statuses.count('recurring')} recurring.\n"
    )
    return (
        header
        + _render_skipped_findings_line(clustering_info, len(findings))
        + _render_verification_line(verify_info, enforced=enforced)
        + "".join(lines)
    )


def _render_skipped_findings_line(
    clustering_info: ClusteringInfo, total: int
) -> str:
    """One line for the findings that produced no insight, omitted when none did."""
    if not (
        clustering_info.errored_findings or clustering_info.unclustered_findings
    ):
        return ""
    return (
        f"**Insights -- skipped finding(s):** {clustering_info.errored_findings} errored, "
        f"{clustering_info.unclustered_findings} unclustered (of {total} total); "
        f"see the logs for details.\n"
    )


def _render_verification_line(
    verify_info: VerifyInfo, *, enforced: bool
) -> str:
    """One line for the candidates the pass did not confirm, omitted when it
    confirmed them all.

    Without it a sweep that confirmed nothing reads as a clean run: the header
    counts no new issue and no recurring one, and nothing says that the pass,
    rather than an absence of defects, is why. Enforced, it is also where the
    header's arithmetic closes -- the four counts sum to the candidates, of
    which only the verified are the new and recurring ones counted above; that
    is why the line says which way a negative verdict was taken.

    A pass that did not run leaves the same four zeros and is omitted for the
    same reason: it withheld nothing, and a sweep that never verified must not
    read as one that verified nothing.

    Unenforced the same count is named flagged, because the candidate behind it
    is one the header already counted as new or recurring: calling it rejected
    reads as a candidate both thrown out and minted.
    """
    if not (verify_info.rejected or verify_info.skipped or verify_info.failed):
        return ""
    negative, verdict_use = (
        ("rejected", "only a verified candidate becomes an insight")
        if enforced
        else ("flagged", "a flagged candidate is recorded and kept")
    )
    return (
        f"**Insights -- verification:** {verify_info.verified} verified, "
        f"{verify_info.rejected} {negative}, {verify_info.skipped} skipped, "
        f"{verify_info.failed} failed; {verdict_use}.\n"
    )


def _resolve_best_label(cluster: Cluster, verdict: _Verdict) -> str:
    """The label to store: the verdict's rename when it proposed one.

    Clustering names a candidate from the finding tuples alone. Verification
    sees the trajectories and the agent's configuration, so its rename is the
    better description of the same defect, and it is what a reader and the
    recurrence judge should both be given.
    """
    verdict_record = verdict.analyses.get(verification.ANALYSIS_STEP)
    refined = verdict_record.refined_label if verdict_record else ""
    return refined or cluster.label


def _build_cluster_without_turns(cluster: Cluster) -> Cluster:
    """Builds a copy of the cluster whose examples carry no conversation turns.

    Only the turns go: the finding and the trajectory id stay, and
    model-written text in the finding can still quote the conversation.

    Args:
        cluster: The candidate, its examples' turns included.

    Returns:
        The candidate with every example's `turns` empty.
    """
    return cluster.model_copy(
        update={
            "examples": [
                example.model_copy(update={"turns": []})
                for example in cluster.examples
            ]
        }
    )


def _build_match_candidate(cluster: Cluster, verdict: _Verdict) -> Cluster:
    """The candidate as the recurrence judge should see it.

    An insight stores `_resolve_best_label`, so that is what the judge must be given for
    the candidate too. Matching the raw clustering label against a stored
    refined one compares two different kinds of description -- one names what
    the sweep observed, the other what verification concluded after reading the
    trajectory -- and a recurrence goes unrecognised.

    Only the label differs. Everything else on the cluster is the sweep's own,
    and the occurrence keeps the observed label.
    """
    return cluster.model_copy(
        update={"label": _resolve_best_label(cluster, verdict)}
    )


def compute_estimated_trajectory_count(
    trajectory_ids: Sequence[str], represented: Mapping[str, float]
) -> float | None:
    """Estimates the conversations a cluster's trajectories stand for.

    Each trajectory counts as the conversations it stands for, about
    ``1 / p`` where ``p`` is its probability of being picked, scaled as the
    sweep scaled its own estimates, so the cluster's share of them is its
    share of the window.

    Args:
        trajectory_ids: The cluster's distinct trajectory ids.
        represented: The conversations each evaluated trajectory stands for,
            keyed by id (`_sweep.compute_trajectories_represented`).

    Returns:
        The estimate, or None when the cluster names no trajectory or one
        that stands for an unknown number.
    """
    if not trajectory_ids or any(t not in represented for t in trajectory_ids):
        return None
    return sum(represented[t] for t in trajectory_ids)


def _build_records_to_save(
    candidates: list[_Candidate],
    state: State,
    now: dt.datetime,
) -> tuple[
    list[Insight], list[str], list[str], dict[str, str], list[InsightOccurrence]
]:
    """Turn this sweep's candidates into the rows `InsightStore` persists.

    Every candidate yields exactly one occurrence, carrying whatever verdict the
    verification pass reached. A tracked candidate appends to the insight it
    matched, or mints a fresh ``NEW`` one. A candidate the pass rejected or
    never judged mints nothing and names no insight: its occurrence is the
    audit trail of the sighting alone.

    The two part company over the insight each matched. A rejection leaves it
    unseen, so `InsightStore.resolve_stale_insights` ages it out, which is the
    intent. An unjudged candidate reports its match as seen, dating the insight
    without claiming it recurred: resolution is terminal, and an absent verdict
    is no evidence the defect is gone.

    Returns the insights to mint, the ids this sweep saw, the subset a verdict
    confirmed recurring, the renames a verdict proposed for insights already
    stored, and the occurrences to write.
    """
    agent_name = config_module.extract_agent_key(state)
    investigation_id = state.get("investigation_id", "")
    represented = state.get(_sweep.TRAJECTORIES_REPRESENTED_KEY) or {}

    new_insights: list[Insight] = []
    seen_ids: list[str] = []
    recurring_ids: list[str] = []
    relabelled: dict[str, str] = {}
    occurrences: list[InsightOccurrence] = []
    for cluster, matched_id, verdict in candidates:
        insight_id = matched_id
        if verdict.state is OccurrenceState.UNJUDGED:
            # A rejection is evidence the defect is not real, so letting the
            # insight age out is right. An absent verdict is no such evidence,
            # so only this branch keeps the insight it matched alive.
            insight_id = None
            if matched_id:
                seen_ids.append(matched_id)
        elif verdict.state is OccurrenceState.REJECTED:
            insight_id = None
        elif matched_id:
            seen_ids.append(matched_id)
            recurring_ids.append(matched_id)
            # The stored label is whatever clustering called this defect the
            # first time it was seen. A verdict that read the traces names it
            # better, and that name is what the next sweep matches against.
            best = _resolve_best_label(cluster, verdict)
            if best != cluster.label:
                relabelled[matched_id] = best
        else:
            insight_id = mint_id()
            new_insights.append(
                Insight(
                    insight_id=insight_id,
                    observed_agent_key=agent_name,
                    agent_id=cluster.agent_id,
                    label=_resolve_best_label(cluster, verdict),
                    status=InsightStatus.NEW,
                    created_at=now,
                    updated_at=now,
                )
            )
        occurrences.append(
            InsightOccurrence(
                occurrence_id=mint_id(),
                insight_id=insight_id,
                occurrence_state=verdict.state,
                investigation_id=investigation_id,
                created_at=now,
                observed_agent_key=agent_name,
                agent_revision=resolve_latest_revision(cluster.agent_revisions),
                label=cluster.label,
                finding_count=cluster.finding_count,
                trajectory_count=cluster.trajectory_count,
                analyses=verdict.analyses,
                trajectory_ids=cluster.trajectory_ids,
                estimated_trajectory_count=compute_estimated_trajectory_count(
                    cluster.trajectory_ids, represented
                ),
                examples=[
                    example.model_copy(update={"examined": True})
                    if example.trajectory_id in verdict.examined_trajectory_ids
                    else example
                    for example in cluster.examples
                ],
            )
        )
    return new_insights, seen_ids, recurring_ids, relabelled, occurrences
