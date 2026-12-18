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

"""Correlate a sweep's findings into insights, one cluster per model call.

The alternative to the batch path (`clustering` -> `merge` -> `verification`
-> `matching`), selected by ``insights_correlation_mode``. The batch path
groups thousands of findings in one call per chunk and matches labels
afterwards, so each stage inherits the previous stage's mistakes. Here each
model call sees one anchor finding with its nearest findings, the nearest
clusters of this sweep and the nearest stored insights, all looked up by
embedding, and answers with one cluster and the cluster or insight it joins.
The model has no tools: what it needs is in the prompt. The prompt calls a
cluster and an insight alike an "issue".

One defect must not end as two clusters with near-identical labels ("label
twins"): the later twin splits the defect, and the next sweep may match
either. A twin forms when the existing cluster is not in the prompt, so every
new cluster's label is embedded when it is created and the cluster is listed
for later anchor findings whose text is near its label. The model then
decides; the loop never overrides its choice.

Wiring::

    correlate_findings()
        │ embeddings.build_index() ◄── EmbedCall: findings and stored labels
        │ one _CorrelationLoop per attributed agent
        ▼
    _CorrelationLoop.run()
        │ _pick_anchor_finding(), several anchor findings at once
        ▼
    _assign_anchor_finding() ──► _render_prompt() ──► EmbeddingIndex.score_against(),
        │                                       EmbeddingIndex.list_nearest(),
        │                                       embeddings.score_vectors()
        │ ModelCall (create_model_call), then _check_answer()
        │ _embed_label() ──► embeddings.embed_text() ◄── EmbedCall: new label
        ▼
    _apply_answer() ──► _find_cluster_or_insight_by_label()
        ▼
    CorrelationResult

For each sub-agent, up to `CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT` anchor
findings at once:

1. Pick an anchor finding: an unassigned one not already being assigned, as
   unlike the other anchor findings in progress as possible
   (`_pick_anchor_finding`).
2. Render the prompt: the anchor finding, its `MAX_NEIGHBORS` nearest
   findings (unassigned ones in full, assigned ones by their cluster), the
   clusters of this sweep that nearby assigned findings went to or whose
   label is nearest to the anchor finding, and the nearest stored insights.
3. Call the model. Its JSON answer names the shown findings of the anchor
   finding's defect and either a known cluster or insight, or a new label.
   Only those findings join: nothing is added that the model did not read.
4. Check the answer under the lock. An answer naming no known cluster or
   insight and no usable new label is sent back with the error once; a
   second failure leaves the anchor finding unclustered.
5. For a new label no known label equals, ignoring case, embed the label
   outside the lock. A failed embedding is logged and the label is treated
   as unembedded.
6. Apply the answer under the lock. Findings another anchor finding's
   answer took meanwhile are dropped. A new label joins the known cluster or
   insight whose label equals it, ignoring case; otherwise it starts a new
   cluster, whose label vector is kept so later prompts can list it.
7. Repeat until the pool is empty or `MAX_ANCHOR_FINDINGS_PER_SUBAGENT` anchor
   findings have been tried.

Agents never share an anchor finding or a cluster: a look-alike defect in a
sub-agent and
the root agent needs two fixes, so it stays two insights.
"""

from __future__ import annotations

import dataclasses
import json
import logging
import threading

# Imported at runtime, not under TYPE_CHECKING: `ModelCall` below is a plain
# assignment, evaluated when the module loads.
from collections.abc import Callable, Iterable, Mapping, Sequence
from concurrent import futures
from typing import TYPE_CHECKING, Any

import numpy as np
from ambient_quality_agent.tools import genai_json
from ambient_quality_agent.tools.insights import embeddings
from ambient_quality_agent.tools.insights.clustering import (
    Cluster,
    ClusteringInfo,
)
from google.genai import types

if TYPE_CHECKING:
    from ambient_quality_agent.tools.insights.findings import Finding
    from ambient_quality_agent.tools.insights.models import Insight

logger = logging.getLogger(__name__)

ModelCall = Callable[[str], str]
"""One model call: the prompt in, the JSON answer text out."""

SUBAGENT_CONCURRENCY = 4
"""Sub-agents whose findings are correlated at once. The root agent counts as
one: each attributed agent's findings are a pool of their own."""

CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT = 8
"""Anchor findings assigned at once within one sub-agent's pool. A finding
another anchor finding's answer took while a call ran is dropped from the
answer, and an anchor finding another answer took is not assigned again."""

MAX_ANCHOR_FINDINGS_PER_SUBAGENT = 300
"""Anchor findings tried per sub-agent per sweep, failed ones included. Bounds
cost on a sweep with thousands of distinct findings; findings left when it is
reached are counted as unclustered."""

MAX_ATTEMPTS_PER_ANCHOR_FINDING = 2
"""Model calls one anchor finding may take: the answer, and one retry with
the error when the answer names no known cluster or insight and no usable
new label."""

MAX_NEIGHBORS = 8
"""Findings nearest to the anchor finding that the prompt lists: unassigned
ones in full, assigned ones by the cluster they went to."""

MIN_NEIGHBOR_SIMILARITY = 0.75
"""Lowest embedding similarity a finding needs to be listed."""

STORED_INSIGHT_LIST_SIZE = 5
"""Stored insights in the prompt's stored-insight list, nearest to the anchor
finding by label embedding; 5 held the right insight 98% of the time on
insight labels."""

SWEEP_CLUSTER_LIST_SIZE = 8
"""Clusters built earlier in this sweep in the prompt's sweep-cluster list,
taken alternately from two rankings and de-duplicated: the clusters the
anchor finding's nearest assigned findings went to, and the new clusters
whose label is nearest to the anchor finding. The first alone misses a
cluster whose findings lie just outside `MIN_NEIGHBOR_SIMILARITY`, and the
model then names the same defect again. Neither ranking scores a cluster by
all of its findings, which would let a large cluster rank near ever more
anchor findings and absorb look-alike defects; a label stays put as its
cluster grows. Assigned neighbors can still show other clusters by id."""

MIN_CLUSTER_LABEL_SIMILARITY = 0.80
"""Lowest similarity between the anchor finding and a new cluster's label for
the cluster to be listed by label. Without a floor every prompt would list up
to `SWEEP_CLUSTER_LIST_SIZE` clusters, most of them unrelated, which crowds
the prompt and invites wrong matches."""

ANCHOR_SHORTLIST_SIZE = 64
"""Earliest free findings considered when picking the next anchor finding,
so picking stays cheap on a large pool while still finding one unlike the
anchor findings in progress."""

MAX_TEXT_CHARS = 300
"""Characters of a finding's expected or actual text shown in a sample."""

MAX_LABEL_CHARS = 120
"""Longest new label accepted."""

THINKING_LEVEL = types.ThinkingLevel.LOW
"""Thinking level for each call. Each call makes one small decision."""

SWEEP_CLUSTER_PREFIX = "sweep-"
"""Prefix of the keys given to clusters created in this sweep, which
keeps them apart from stored insight ids."""

_SYSTEM_INSTRUCTION = """\
You group quality findings from one sweep of a production AI agent into issues,
one issue at a time, and decide whether each issue is already known.

A finding is one observed failure: what the agent should have done (expected)
and what it did instead (actual). An issue is one underlying defect: the single
problem one fix would address. Known issues are the agent's stored issues from
earlier sweeps and the issues created earlier in this sweep.

You are given one anchor finding and, already looked up for it:
- the agent's findings nearest to it in meaning: unassigned ones in full text,
  assigned ones by the issue they went to;
- the issues of this sweep those nearby findings went to or whose label is
  nearest to it in meaning, each with its size and a sample finding;
- the stored issues from earlier sweeps nearest to it in meaning.

Answer with the anchor finding's issue:
- finding_ids: the anchor finding and every unassigned finding shown that
  shows the same defect. Only these findings join the issue.
- target_id: the id of the known issue this defect is, when one is shown;
  otherwise new_label: a short label for a new issue.

Similar is not the same. A similarity score says two items are worth
comparing, not that one fix covers both: check each candidate's target and
failure yourself.
Same defect: the same target and the same failure, even when worded differently
("failed to call create_ticket" and "did not invoke create_ticket").
Different defects: different targets (tools, arguments, rules) or different
failure modes ("called create_ticket with an invalid priority" is not "failed to
call create_ticket").

Rules:
- Include only findings you are confident show the anchor finding's defect. A
  finding you leave out gets a turn of its own later.
- Prefer a known issue when one describes this defect. Create a new label only
  when none does.
- A new label names the failure in under 15 words, naming the exact tool,
  argument or rule, e.g. "did not call create_ticket".
"""

_RESPONSE_SCHEMA = {
    "type": "object",
    "properties": {
        "reason": {
            "type": "string",
            "description": "One sentence on why these belong together.",
        },
        "finding_ids": {
            "type": "array",
            "items": {"type": "integer"},
            "description": "The anchor finding and every finding of its defect.",
        },
        "target_id": {
            "type": "string",
            "description": "Id of the known issue this defect is.",
        },
        "new_label": {
            "type": "string",
            "description": "Label for a new issue, when no known issue fits.",
        },
    },
    "required": ["reason", "finding_ids"],
}


@dataclasses.dataclass(frozen=True)
class CorrelationResult:
    """What the loop made of one sweep's findings."""

    clusters: list[Cluster]
    """Candidate clusters, without examples; the caller attaches evidence."""

    matched_insight_ids: list[str | None]
    """The stored insight each cluster attaches to, parallel to `clusters`;
    ``None`` for a new cluster."""

    info: ClusteringInfo
    """Findings that ended in no cluster, by cause."""


@dataclasses.dataclass
class _SweepCluster:
    """A cluster built in this sweep, still growing as later answers add to it."""

    key: str
    label: str
    insight_id: str | None
    finding_ids: list[int] = dataclasses.field(default_factory=list)


@dataclasses.dataclass(frozen=True)
class _Answer:
    """A checked model answer, ready to apply."""

    finding_ids: list[int]
    target_id: str
    new_label: str


def correlate_findings(
    findings: Sequence[Finding],
    *,
    root_agent_id: str,
    open_insights: Sequence[Insight],
    model_call: ModelCall,
    embed_call: embeddings.EmbedCall,
) -> CorrelationResult:
    """Group a sweep's findings and attach each group to an insight.

    Every finding and every stored insight's label is embedded once, then
    grouping runs per attributed agent. Each new label the model proposes is
    embedded on its own as it arrives.

    Args:
        findings: The sweep's findings; a finding's id is its index here.
        root_agent_id: Name of the observed root agent, which unattributed
            findings default to.
        open_insights: The stored insights a cluster may attach to
            (`InsightWriter.list_open_insights`).
        model_call: One model call, built by `create_model_call`.
        embed_call: One embedding request, for the findings and stored labels
            up front and for each proposed new label during the loop.

    Returns:
        The clusters, the insight each attaches to, and the findings left out.

    Raises:
        embeddings.EmbeddingError: If embedding the findings or labels fails,
            before any model call runs.
        Exception: The first model call's exception, if every anchor finding
            failed.
            A sweep that correlated nothing because the model was unreachable
            must not reach `resolve_stale_insights` as if it had looked.
    """
    if not findings:
        return CorrelationResult(
            clusters=[], matched_insight_ids=[], info=ClusteringInfo()
        )
    findings_by_agent: dict[str, list[tuple[int, Finding]]] = {}
    for finding_id, finding in enumerate(findings):
        findings_by_agent.setdefault(
            finding.agent_id or root_agent_id, []
        ).append((finding_id, finding))
    # Stored insights take the keys after the findings', so one index ranks an
    # anchor finding against both.
    insight_keys = {
        insight.insight_id: len(findings) + offset
        for offset, insight in enumerate(open_insights)
    }
    texts = {i: _render_search_text(f) for i, f in enumerate(findings)}
    for insight in open_insights:
        texts[insight_keys[insight.insight_id]] = insight.label
    index = embeddings.build_index(texts, embed_call)

    loops = [
        _CorrelationLoop(
            agent_id,
            members,
            [
                insight
                for insight in open_insights
                # `list_open_insights` returns only this agent's insights, so
                # an unattributed one belongs where unattributed findings go.
                if (insight.agent_id or root_agent_id) == agent_id
            ],
            insight_keys,
            model_call,
            index,
            embed_call,
        )
        for agent_id, members in findings_by_agent.items()
    ]
    with futures.ThreadPoolExecutor(max_workers=SUBAGENT_CONCURRENCY) as pool:
        list(pool.map(_CorrelationLoop.run, loops))
    errors = [loop.first_error for loop in loops if loop.first_error]
    if errors and not any(loop.clusters for loop in loops):
        raise errors[0]
    swept = [(loop.agent_id, c) for loop in loops for c in loop.clusters]
    return CorrelationResult(
        clusters=_build_clusters(
            (agent_id, c.label, c.finding_ids) for agent_id, c in swept
        ),
        matched_insight_ids=[c.insight_id for _, c in swept],
        info=ClusteringInfo(
            errored_findings=sum(loop.errored for loop in loops),
            unclustered_findings=sum(loop.unclustered for loop in loops),
        ),
    )


def _build_clusters(
    rows: Iterable[tuple[str, str, list[int]]],
) -> list[Cluster]:
    """Build the node's `Cluster` objects, numbered in order.

    Args:
        rows: ``(agent_id, label, finding_ids)`` per cluster.

    Returns:
        Clusters without examples; the caller attaches evidence.
    """
    return [
        Cluster(
            cluster_id=number,
            agent_id=agent_id,
            label=label,
            finding_ids=list(finding_ids),
            finding_count=len(finding_ids),
        )
        for number, (agent_id, label, finding_ids) in enumerate(rows)
    ]


def create_model_call() -> ModelCall:
    """Create the Gemini call every anchor finding is assigned with.

    One client serves the whole sweep, including concurrent calls.

    Returns:
        A `ModelCall` on ``config.insights_correlation_model``.
    """
    from ambient_quality_agent import clients
    from ambient_quality_agent.config import config
    from ambient_quality_agent.core.labels import build_request_labels

    spec = config.insights_correlation_model
    client = clients.create_genai_client(
        project=config.project_id,
        location=spec.location,
        retry_options=types.HttpRetryOptions(
            attempts=genai_json.CHUNK_ATTEMPTS,
            http_status_codes=genai_json.RETRY_STATUS_CODES,
        ),
        timeout_ms=genai_json.CALL_TIMEOUT_MS,
    )

    def call_model(prompt: str) -> str:
        """Send one prompt and return the model's JSON answer.

        Args:
            prompt: One anchor finding's prompt.

        Returns:
            The answer text.
        """
        response = client.models.generate_content(
            model=spec.model,
            contents=prompt,
            config=types.GenerateContentConfig(
                system_instruction=_SYSTEM_INSTRUCTION,
                response_mime_type="application/json",
                response_json_schema=_RESPONSE_SCHEMA,
                thinking_config=types.ThinkingConfig(
                    thinking_level=THINKING_LEVEL
                ),
                labels=build_request_labels(),
            ),
        )
        return response.text or ""

    return call_model


class _CorrelationLoop:
    """The correlation loop for one attributed agent's findings."""

    def __init__(
        self,
        agent_id: str,
        members: Sequence[tuple[int, Finding]],
        insights: Sequence[Insight],
        insight_keys: Mapping[str, int],
        model_call: ModelCall,
        index: embeddings.EmbeddingIndex,
        embed_call: embeddings.EmbedCall,
    ) -> None:
        """Bind the loop to one agent.

        Args:
            agent_id: The attributed agent.
            members: ``(global index, finding)`` for each of its findings.
            insights: Its stored open insights.
            insight_keys: Each stored insight's key in ``index``.
            model_call: One model call.
            index: Embeddings of the sweep's findings, by global id, and of
                the stored insights' labels, by ``insight_keys``.
            embed_call: One embedding request, for proposed new labels.
        """
        self.agent_id = agent_id
        self.clusters: list[_SweepCluster] = []
        self.errored = 0
        self.first_error: Exception | None = None
        self.unclustered = 0
        self.model_calls = 0
        self.label_embeds = 0
        self._findings = dict(members)
        self._ids = list(self._findings)
        # A dict keeps insertion order, so the earliest finding starts first.
        self._unassigned: dict[int, None] = dict.fromkeys(self._ids)
        self._position = {
            finding_id: i for i, finding_id in enumerate(self._ids)
        }
        # The pool by position, so a prompt is built with array operations
        # rather than a Python pass over every finding.
        self._is_unassigned = np.ones(len(self._ids), dtype=bool)
        self._is_assigned = np.zeros(len(self._ids), dtype=bool)
        self._in_flight: set[int] = set()
        self._assigned_to: dict[int, _SweepCluster] = {}
        self._insights = {i.insight_id: i for i in insights}
        self._insight_by_key = {
            key: insight_id
            for insight_id, key in insight_keys.items()
            if insight_id in self._insights
        }
        self._cluster_by_key: dict[str, _SweepCluster] = {}
        self._cluster_by_insight: dict[str, _SweepCluster] = {}
        # Label vectors of the new clusters of this sweep, by cluster key, in
        # creation order. A new cluster whose label failed to embed has none.
        self._label_vectors: dict[str, np.ndarray] = {}
        self._model_call = model_call
        self._index = index
        self._embed_call = embed_call
        # Guards every field above that concurrent anchor findings share. Model
        # calls run outside it.
        self._lock = threading.Lock()

    def run(self) -> None:
        """Build clusters until every finding is assigned or the budget runs out.

        Up to `CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT` anchor findings are
        assigned at once.
        """
        anchor_findings_tried = 0
        with futures.ThreadPoolExecutor(
            max_workers=CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT
        ) as pool:
            running: dict[futures.Future[None], int] = {}
            while True:
                with self._lock:
                    while (
                        len(running) < CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT
                        and anchor_findings_tried
                        < MAX_ANCHOR_FINDINGS_PER_SUBAGENT
                    ):
                        anchor_finding = self._pick_anchor_finding()
                        if anchor_finding is None:
                            break
                        anchor_findings_tried += 1
                        self._in_flight.add(anchor_finding)
                        running[
                            pool.submit(
                                self._assign_anchor_finding, anchor_finding
                            )
                        ] = anchor_finding
                if not running:
                    break
                done, _ = futures.wait(
                    running, return_when=futures.FIRST_COMPLETED
                )
                for future in done:
                    self._release_anchor_finding(running.pop(future), future)
        self.unclustered += len(self._unassigned)
        logger.info(
            "correlation_loop: agent %r: %d finding(s) into %d cluster(s) "
            "(%d attached to stored insights) over %d anchor finding(s), %d model "
            "call(s) and %d label embedding(s); %d errored, "
            "%d unclustered.",
            self.agent_id,
            len(self._findings),
            len(self.clusters),
            sum(1 for c in self.clusters if c.insight_id),
            anchor_findings_tried,
            self.model_calls,
            self.label_embeds,
            self.errored,
            self.unclustered,
        )

    def _pick_anchor_finding(self) -> int | None:
        """Pick an unassigned finding unlike the anchor findings in progress.

        Concurrent anchor findings of one defect compete for the same findings.
        Among the earliest `ANCHOR_SHORTLIST_SIZE` free findings, this
        picks the one whose highest similarity to any running anchor finding
        is lowest; with none in progress, the earliest.

        Called with the lock held.

        Returns:
            The anchor finding's global id, or ``None`` when every unassigned
            finding is already an anchor finding in progress.
        """
        candidates: list[int] = []
        for finding_id in self._unassigned:
            if finding_id not in self._in_flight:
                candidates.append(finding_id)
                if len(candidates) == ANCHOR_SHORTLIST_SIZE:
                    break
        if not candidates:
            return None
        if not self._in_flight:
            return candidates[0]
        closest = np.full(len(candidates), -1.0, dtype=np.float32)
        for running in self._in_flight:
            closest = np.maximum(
                closest, self._index.score_against(running, candidates)
            )
        return candidates[int(np.argmin(closest))]

    def _release_anchor_finding(
        self, anchor_finding: int, future: futures.Future[None]
    ) -> None:
        """Release an anchor finding once its assignment ends, and count a failure.

        Args:
            anchor_finding: Global id of the anchor finding.
            future: Its finished `_assign_anchor_finding` call.
        """
        with self._lock:
            self._in_flight.discard(anchor_finding)
            try:
                future.result()
            except Exception as exc:
                logger.warning(
                    "correlation_loop: agent %r: assigning anchor finding %d "
                    "failed: %s",
                    self.agent_id,
                    anchor_finding,
                    exc,
                )
                if self.first_error is None:
                    self.first_error = exc
                if anchor_finding in self._unassigned:
                    self.errored += 1
                    self._remove_from_pool(anchor_finding)
                return
            # An anchor finding whose answers were all rejected leaves the pool,
            # so the loop does not pick it again.
            if anchor_finding in self._unassigned:
                self.unclustered += 1
                self._remove_from_pool(anchor_finding)

    def _remove_from_pool(self, finding_id: int) -> None:
        """Take a finding out of the unassigned pool.

        Called with the lock held.

        Args:
            finding_id: Global id of the finding.
        """
        del self._unassigned[finding_id]
        self._is_unassigned[self._position[finding_id]] = False

    def _assign_anchor_finding(self, anchor_finding: int) -> None:
        """Ask the model for the anchor finding's cluster and apply it.

        Args:
            anchor_finding: Global id of the anchor finding.
        """
        with self._lock:
            prompt = self._render_prompt(anchor_finding)
        for _ in range(MAX_ATTEMPTS_PER_ANCHOR_FINDING):
            with self._lock:
                if anchor_finding in self._assigned_to:
                    return
                self.model_calls += 1
            text = self._model_call(prompt)
            with self._lock:
                if anchor_finding in self._assigned_to:
                    return
                answer, error = self._check_answer(anchor_finding, text)
                if answer is not None and (
                    answer.target_id
                    or self._find_cluster_or_insight_by_label(answer.new_label)
                ):
                    self._apply_answer(anchor_finding, answer, None)
                    return
            if answer is not None:
                # Embedding is a request, so it runs outside the lock;
                # `_apply_answer` drops what other answers took meanwhile.
                label_vector = self._embed_label(answer.new_label)
                with self._lock:
                    self.label_embeds += 1
                    if anchor_finding not in self._assigned_to:
                        self._apply_answer(anchor_finding, answer, label_vector)
                return
            prompt = (
                f"{prompt}\nYour previous answer:\n{text}\n"
                f"It was rejected: {error}. Answer again.\n"
            )
        logger.warning(
            "correlation_loop: agent %r: gave up on finding %d after %d "
            "rejected answer(s).",
            self.agent_id,
            anchor_finding,
            MAX_ATTEMPTS_PER_ANCHOR_FINDING,
        )

    def _embed_label(self, label: str) -> np.ndarray | None:
        """Embed a proposed new label, or log why it could not be.

        A label that fails to embed still makes a valid cluster; it is only not
        listed by meaning, so the failure must not fail the assignment.

        Args:
            label: The proposed new label.

        Returns:
            The label's unit vector, or ``None`` when embedding failed.
        """
        try:
            return embeddings.embed_text(
                label, self._embed_call, dimension=self._index.dimension
            )
        except embeddings.EmbeddingError as exc:
            logger.warning(
                "correlation_loop: agent %r: could not embed the label %r, "
                "so it is not listed by meaning: %s",
                self.agent_id,
                label,
                exc,
            )
            return None

    def _render_prompt(self, anchor_finding: int) -> str:
        """Render one anchor finding's prompt.

        Called with the lock held.

        Args:
            anchor_finding: Global id of the anchor finding.

        Returns:
            The anchor finding, its nearest findings, and the nearest
            clusters of this sweep and stored insights.
        """
        finding = self._findings[anchor_finding]
        similarities = self._index.score_against(anchor_finding, self._ids)
        neighbors = self._list_neighbors(anchor_finding, similarities)
        sweep_clusters = self._list_sweep_clusters_for_prompt(
            anchor_finding, similarities
        )
        stored = (
            f" Stored issues from earlier sweeps: {len(self._insights)}."
            if self._insights
            else ""
        )
        text = (
            f"Agent: {self.agent_id}\n"
            f"Unassigned findings: {len(self._unassigned)}. Issues created "
            f"this sweep: {sum(c.insight_id is None for c in self.clusters)}."
            f"{stored}\n\n"
            f"Anchor finding {anchor_finding}:\n"
            f"  expected: {finding.expected_behavior}\n"
            f"  actual: {finding.actual_behavior}\n\n"
            "Nearest findings by meaning:\n"
            f"{_render_json(neighbors)}\n\n"
            "Issues of this sweep that nearby assigned findings went to or "
            "whose label is nearest to the anchor finding:\n"
            f"{_render_json(sweep_clusters)}\n"
        )
        if self._insight_by_key:
            stored_insights = self._list_stored_insights_for_prompt(
                anchor_finding
            )
            text += (
                "\nStored issues from earlier sweeps nearest to the anchor "
                "finding by meaning:\n"
                f"{_render_json(stored_insights)}\n"
            )
        return text

    def _list_neighbors(
        self, anchor_finding: int, similarities: np.ndarray
    ) -> list[dict[str, Any]]:
        """List the anchor finding's nearest findings, assigned or not.

        Args:
            anchor_finding: Global id of the anchor finding.
            similarities: Each of the agent's findings' similarity to it.

        Returns:
            Up to `MAX_NEIGHBORS` findings at or above
            `MIN_NEIGHBOR_SIMILARITY`, nearest first: an unassigned one in
            full, since the model may add it; an assigned one by its cluster
            or insight id and label.
        """
        listable = (similarities >= MIN_NEIGHBOR_SIMILARITY) & (
            self._is_unassigned | self._is_assigned
        )
        listable[self._position[anchor_finding]] = False
        positions = np.flatnonzero(listable)
        order = positions[np.argsort(-similarities[positions], kind="stable")]
        rows: list[dict[str, Any]] = []
        for position in order[:MAX_NEIGHBORS]:
            similarity = float(similarities[position])
            finding_id = self._ids[position]
            other = self._findings[finding_id]
            cluster = self._assigned_to.get(finding_id)
            if cluster is not None:
                rows.append(
                    {
                        "id": finding_id,
                        "similarity": round(similarity, 3),
                        "assigned_to": cluster.insight_id or cluster.key,
                        "issue_label": cluster.label,
                    }
                )
                continue
            rows.append(
                {
                    "id": finding_id,
                    "similarity": round(similarity, 3),
                    "expected": other.expected_behavior,
                    "actual": other.actual_behavior,
                }
            )
        return rows

    def _list_sweep_clusters_for_prompt(
        self, anchor_finding: int, similarities: np.ndarray
    ) -> list[dict[str, Any]]:
        """List the clusters of this sweep for the anchor finding's prompt.

        Takes alternately from two rankings, skipping a cluster already listed:
        the clusters the nearby assigned findings went to
        (`_list_clusters_of_nearby_findings`) and the new clusters whose label is
        nearest to the anchor finding (`_list_new_clusters_by_label`). Alternating
        keeps either ranking from filling the list when both have entries.

        Called with the lock held.

        Args:
            anchor_finding: Global id of the anchor finding.
            similarities: Each of the agent's findings' similarity to it.

        Returns:
            Up to `SWEEP_CLUSTER_LIST_SIZE` clusters, each with its size, one
            sample, and the similarity it was found by.
        """
        rankings = [
            self._list_clusters_of_nearby_findings(
                anchor_finding, similarities
            ),
            self._list_new_clusters_by_label(anchor_finding),
        ]
        rows: list[dict[str, Any]] = []
        seen: set[str] = set()
        for depth in range(max(len(ranking) for ranking in rankings)):
            for ranking in rankings:
                if (
                    depth >= len(ranking)
                    or len(rows) >= SWEEP_CLUSTER_LIST_SIZE
                ):
                    continue
                cluster, row = ranking[depth]
                if cluster.key in seen:
                    continue
                seen.add(cluster.key)
                rows.append(
                    {
                        "id": cluster.insight_id or cluster.key,
                        "label": cluster.label,
                        "finding_count": len(cluster.finding_ids),
                        **row,
                        "sample": self._format_sample(cluster.finding_ids[0]),
                    }
                )
        return rows

    def _list_clusters_of_nearby_findings(
        self, anchor_finding: int, similarities: np.ndarray
    ) -> list[tuple[_SweepCluster, dict[str, float]]]:
        """List the clusters of this sweep that nearby assigned findings went to.

        Called with the lock held.

        Args:
            anchor_finding: Global id of the anchor finding.
            similarities: Each of the agent's findings' similarity to it.

        Returns:
            Up to `SWEEP_CLUSTER_LIST_SIZE` distinct clusters, new or attached
            to a stored insight, in the order of
            their assigned finding nearest to the anchor finding at or above
            `MIN_NEIGHBOR_SIMILARITY`, each with ``{"similarity"}``, that
            finding's similarity.
        """
        nearby = (similarities >= MIN_NEIGHBOR_SIMILARITY) & self._is_assigned
        nearby[self._position[anchor_finding]] = False
        positions = np.flatnonzero(nearby)
        order = positions[np.argsort(-similarities[positions], kind="stable")]
        clusters: list[tuple[_SweepCluster, dict[str, float]]] = []
        seen: set[str] = set()
        for position in order:
            cluster = self._assigned_to[self._ids[position]]
            if cluster.key in seen:
                continue
            seen.add(cluster.key)
            clusters.append(
                (
                    cluster,
                    {"similarity": round(float(similarities[position]), 3)},
                )
            )
            if len(clusters) >= SWEEP_CLUSTER_LIST_SIZE:
                break
        return clusters

    def _list_new_clusters_by_label(
        self, anchor_finding: int
    ) -> list[tuple[_SweepCluster, dict[str, float]]]:
        """List the new clusters of this sweep nearest to the anchor by label.

        Only clusters created in this sweep with an embedded label take part;
        clusters attached to stored insights are listed by label in the stored
        list.

        Called with the lock held.

        Args:
            anchor_finding: Global id of the anchor finding.

        Returns:
            Up to `SWEEP_CLUSTER_LIST_SIZE` clusters whose label is at least
            `MIN_CLUSTER_LABEL_SIMILARITY` similar, nearest first and equal
            scores in creation order, each with ``{"label_similarity"}``.
        """
        query = self._index.get_vector(anchor_finding)
        if query is None or not self._label_vectors:
            return []
        keys = list(self._label_vectors)
        scores = embeddings.score_vectors(
            query, list(self._label_vectors.values())
        )
        order = np.argsort(-scores, kind="stable")[:SWEEP_CLUSTER_LIST_SIZE]
        return [
            (
                self._cluster_by_key[keys[i]],
                {"label_similarity": round(float(scores[i]), 3)},
            )
            for i in order
            if scores[i] >= MIN_CLUSTER_LABEL_SIMILARITY
        ]

    def _list_stored_insights_for_prompt(
        self, anchor_finding: int
    ) -> list[dict[str, Any]]:
        """List the stored insights nearest to the anchor finding by label.

        Args:
            anchor_finding: Global id of the anchor finding.

        Returns:
            Up to `STORED_INSIGHT_LIST_SIZE` rows, nearest first.
        """
        return [
            {
                "id": self._insight_by_key[key],
                "label": self._insights[self._insight_by_key[key]].label,
                "similarity": round(similarity, 3),
            }
            for key, similarity in self._index.list_nearest(
                anchor_finding, self._insight_by_key, STORED_INSIGHT_LIST_SIZE
            )
        ]

    def _format_sample(self, finding_id: int) -> dict[str, Any]:
        """Format one finding as a cluster's sample, with its text shortened.

        Args:
            finding_id: Global id of the finding.

        Returns:
            ``{"expected", "actual"}``.
        """
        finding = self._findings[finding_id]
        return {
            "expected": _shorten(finding.expected_behavior),
            "actual": _shorten(finding.actual_behavior),
        }

    def _check_answer(
        self, anchor_finding: int, text: str
    ) -> tuple[_Answer | None, str]:
        """Check a model answer against the pool, clusters and insights.

        Findings that are not this agent's or are no longer unassigned are
        dropped rather than rejected, and the anchor finding is always kept,
        so only an answer naming no known cluster or insight and no usable
        new label is sent back.

        Called with the lock held.

        Args:
            anchor_finding: Global id of the anchor finding.
            text: The model's answer.

        Returns:
            The answer ready to apply and ``""``, or ``None`` and the error.
        """
        try:
            raw = json.loads(text)
        except json.JSONDecodeError:
            return None, "the answer is not valid JSON"
        if not isinstance(raw, dict):
            return None, "the answer is not a JSON object"
        finding_ids = [anchor_finding]
        for value in raw.get("finding_ids") or []:
            finding_id = _parse_int(value)
            if (
                finding_id is not None
                and finding_id in self._unassigned
                and finding_id not in finding_ids
            ):
                finding_ids.append(finding_id)
        target_id = str(raw.get("target_id") or "").strip()
        new_label = " ".join(str(raw.get("new_label") or "").split())
        if target_id and not (
            target_id in self._insights or target_id in self._cluster_by_key
        ):
            if not new_label:
                return None, f"{target_id} is not a listed issue id"
            target_id = ""
        if not target_id and not new_label:
            return None, "give a target_id or a new_label"
        if not target_id and len(new_label) > MAX_LABEL_CHARS:
            return (
                None,
                f"new_label is longer than {MAX_LABEL_CHARS} characters",
            )
        return (
            _Answer(
                finding_ids=finding_ids,
                target_id=target_id,
                new_label="" if target_id else new_label,
            ),
            "",
        )

    def _apply_answer(
        self,
        anchor_finding: int,
        answer: _Answer,
        label_vector: np.ndarray | None,
    ) -> None:
        """Assign a checked answer's findings to its cluster.

        A new label equal to a known cluster's or insight's label, ignoring
        case, attaches to it: two identical labels in one agent can only mean
        one defect. Any other new label starts a new cluster, as the model
        chose. Findings another answer took since this one was checked are
        dropped.

        Called with the lock held.

        Args:
            anchor_finding: Global id of the anchor finding.
            answer: The checked answer.
            label_vector: The new label's unit vector, kept so later prompts
                can list the cluster by label; ``None`` when the answer names
                a target or the label's embedding failed.
        """
        target_id = answer.target_id or self._find_cluster_or_insight_by_label(
            answer.new_label
        )
        if target_id in self._cluster_by_key:
            cluster = self._cluster_by_key[target_id]
        elif target_id in self._insights:
            cluster = self._cluster_by_insight.get(
                target_id
            ) or self._add_cluster(
                self._insights[target_id].label, insight_id=target_id
            )
        else:
            cluster = self._add_cluster(answer.new_label, insight_id=None)
            if label_vector is not None:
                self._label_vectors[cluster.key] = label_vector
        finding_ids = [f for f in answer.finding_ids if f in self._unassigned]
        for finding_id in finding_ids:
            cluster.finding_ids.append(finding_id)
            self._assigned_to[finding_id] = cluster
            self._remove_from_pool(finding_id)
            self._is_assigned[self._position[finding_id]] = True

    def _find_cluster_or_insight_by_label(self, label: str) -> str:
        """Find a new cluster or stored insight whose label equals ``label``.

        Case is ignored. A cluster attached to a stored insight is found
        through the insight.

        Args:
            label: A proposed new label.

        Returns:
            The new cluster's key or the insight's id, or ``""`` when no label
            is equal.
        """
        wanted = label.casefold()
        for cluster in self.clusters:
            if (
                cluster.insight_id is None
                and cluster.label.casefold() == wanted
            ):
                return cluster.key
        for insight in self._insights.values():
            if insight.label.casefold() == wanted:
                return insight.insight_id
        return ""

    def _add_cluster(
        self, label: str, *, insight_id: str | None
    ) -> _SweepCluster:
        """Start a cluster this sweep has not seen yet.

        Args:
            label: The cluster's label.
            insight_id: The stored insight it attaches to, or ``None`` for new.

        Returns:
            The registered, empty cluster.
        """
        cluster = _SweepCluster(
            key=f"{SWEEP_CLUSTER_PREFIX}{len(self.clusters) + 1}",
            label=label,
            insight_id=insight_id,
        )
        self.clusters.append(cluster)
        self._cluster_by_key[cluster.key] = cluster
        if insight_id is not None:
            self._cluster_by_insight[insight_id] = cluster
        return cluster


def _render_search_text(finding: Finding) -> str:
    """Render the text a finding is embedded by.

    Args:
        finding: The finding.

    Returns:
        Its expected and actual behavior on one line.
    """
    return f"{finding.expected_behavior} | {finding.actual_behavior}"


def _render_json(rows: Sequence[dict[str, Any]]) -> str:
    """Render prompt rows as compact JSON, one row per line.

    Args:
        rows: The rows.

    Returns:
        The rows as JSON lines, or ``(none)`` when empty.
    """
    if not rows:
        return "(none)"
    return "\n".join(json.dumps(row, ensure_ascii=False) for row in rows)


def _shorten(text: str) -> str:
    """Shorten a text to `MAX_TEXT_CHARS` for a sample.

    Args:
        text: The full text.

    Returns:
        The text, cut with an ellipsis when longer than the limit.
    """
    if len(text) <= MAX_TEXT_CHARS:
        return text
    return text[: MAX_TEXT_CHARS - 3] + "..."


def _parse_int(value: Any) -> int | None:
    """Parse a model-supplied id, which JSON may carry as a float or string.

    Args:
        value: The raw value.

    Returns:
        The integer, or ``None`` when the value is not a whole number.
    """
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float) and value.is_integer():
        return int(value)
    if isinstance(value, str) and value.strip().lstrip("-").isdigit():
        return int(value)
    return None
