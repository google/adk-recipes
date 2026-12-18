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

"""Tests for `correlation_loop` (offline, no model).

A `ScriptedModel` plays the model: each call returns the next scripted answer,
and every prompt it was sent is kept, so a test asserts both on the clusters
the loop produced and on what the model was shown.
"""

from __future__ import annotations

import datetime as dt
import json
import threading
from collections.abc import Sequence
from typing import Any

import pytest
from ambient_quality_agent.tools.insights import correlation_loop, embeddings
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.models import Insight, InsightStatus

_ROOT = "travel_desk"
_SUB = "flight_booker"
_NOW = dt.datetime(2026, 11, 2, tzinfo=dt.UTC)


@pytest.fixture(autouse=True)
def one_turn_at_a_time(monkeypatch: pytest.MonkeyPatch) -> None:
    """Scripted answers are consumed in order, so agents and their anchor findings must
    run in order.

    Concurrency has a test of its own below that sets it back.
    """
    monkeypatch.setattr(correlation_loop, "SUBAGENT_CONCURRENCY", 1)
    monkeypatch.setattr(
        correlation_loop, "CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT", 1
    )


def _embed_by_keyword(batch: Sequence[str]) -> list[list[float]]:
    """Embeds texts about tickets, refunds and anything else on separate axes.

    Args:
        batch: Texts to embed.

    Returns:
        One unit vector per text: tickets, refunds and the rest are orthogonal.
    """
    vectors = []
    for text in batch:
        if "ticket" in text:
            vectors.append([1.0, 0.0, 0.0])
        elif "refund" in text:
            vectors.append([0.0, 1.0, 0.0])
        else:
            vectors.append([0.0, 0.0, 1.0])
    return vectors


class ScriptedModel:
    """A `ModelCall` that replays scripted answers in order.

    An answer is a dict sent as JSON, a raw string, or an exception to raise.
    """

    def __init__(self, answers: Sequence[dict[str, Any] | str | Exception]):
        self.answers = list(answers)
        self.prompts: list[str] = []
        self._lock = threading.Lock()

    def __call__(self, prompt: str) -> str:
        with self._lock:
            self.prompts.append(prompt)
            if not self.answers:
                raise AssertionError("the model was called more than scripted")
            answer = self.answers.pop(0)
        if isinstance(answer, Exception):
            raise answer
        if isinstance(answer, str):
            return answer
        return json.dumps({"reason": "same defect", **answer})


def _build_finding(actual: str, agent_id: str = "") -> Finding:
    """Builds a finding whose actual behavior is ``actual``.

    Args:
        actual: The finding's actual behavior; also seeds its trajectory id.
        agent_id: The attributed agent; empty for an unattributed finding.

    Returns:
        The finding.
    """
    return Finding(
        expected_behavior="help the user",
        actual_behavior=actual,
        trajectory_id=f"t-{actual[:8]}",
        agent_id=agent_id,
    )


def _build_insight(
    insight_id: str,
    label: str,
    agent_id: str = _ROOT,
    observed_agent_key: str = _ROOT,
) -> Insight:
    """Builds a stored open insight.

    Args:
        insight_id: The insight's id.
        label: The insight's label.
        agent_id: The attributed agent; empty for an unattributed insight.
        observed_agent_key: The key the insight is stored under.

    Returns:
        The insight.
    """
    return Insight(
        insight_id=insight_id,
        observed_agent_key=observed_agent_key,
        agent_id=agent_id,
        label=label,
        status=InsightStatus.NEW,
        created_at=_NOW,
        updated_at=_NOW,
    )


def _correlate(
    findings: Sequence[Finding],
    model: ScriptedModel,
    open_insights: Sequence[Insight] = (),
) -> correlation_loop.CorrelationResult:
    """Correlates findings for the root agent with keyword embeddings.

    Args:
        findings: The sweep's findings.
        model: The scripted model.
        open_insights: The stored insights a cluster may attach to.

    Returns:
        The loop's result.
    """
    return correlation_loop.correlate_findings(
        findings,
        root_agent_id=_ROOT,
        open_insights=open_insights,
        model_call=model,
        embed_call=_embed_by_keyword,
    )


def test_one_answer_builds_a_cluster_and_the_next_finding_gets_its_own_turn() -> (
    None
):
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("never opened a ticket"),
        _build_finding("issued no refund"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0, 1], "new_label": "did not call create_ticket"},
            {"finding_ids": [2], "new_label": "issued no refund"},
        ]
    )

    result = _correlate(findings, model)

    assert [(c.label, c.finding_ids) for c in result.clusters] == [
        ("did not call create_ticket", [0, 1]),
        ("issued no refund", [2]),
    ]
    assert result.matched_insight_ids == [None, None]
    assert len(model.prompts) == 2


def test_the_prompt_lists_the_nearest_findings_and_stored_insights() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("never opened a ticket"),
        _build_finding("issued no refund"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0, 1], "target_id": "ins-1"},
            {"finding_ids": [2], "new_label": "issued no refund"},
        ]
    )

    _correlate(
        findings, model, [_build_insight("ins-1", "did not create a ticket")]
    )

    prompt = model.prompts[0]
    assert "Anchor finding 0:" in prompt
    assert '"id": 1' in prompt and "never opened a ticket" in prompt
    assert "issued no refund" not in prompt
    assert '"id": "ins-1"' in prompt
    assert "near-duplicates" not in prompt


def test_a_cluster_attaches_to_a_stored_insight() -> None:
    findings = [_build_finding("did not call create_ticket")]
    model = ScriptedModel([{"finding_ids": [0], "target_id": "ins-1"}])

    result = _correlate(
        findings, model, [_build_insight("ins-1", "did not create a ticket")]
    )

    assert result.matched_insight_ids == ["ins-1"]
    assert result.clusters[0].label == "did not create a ticket"


def test_a_later_turn_joins_an_issue_built_earlier_in_the_sweep() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("never opened a ticket"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "did not call create_ticket"},
            {"finding_ids": [1], "target_id": "sweep-1"},
        ]
    )

    result = _correlate(findings, model)

    assert [c.finding_ids for c in result.clusters] == [[0, 1]]
    assert '"id": "sweep-1"' in model.prompts[1]


def test_only_the_findings_the_model_names_join_nothing_unread() -> None:
    """Near-duplicates the model did not name stay out of the cluster, even
    when the answer still carries an ``include_similar_above``."""
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("no ticket was created"),
        _build_finding("forgot the ticket"),
        _build_finding("issued no refund"),
    ]
    model = ScriptedModel(
        [
            {
                "finding_ids": [0],
                "new_label": "did not call create_ticket",
                "include_similar_above": 0.9,
            },
            {"finding_ids": [1, 2], "target_id": "sweep-1"},
            {"finding_ids": [3], "new_label": "issued no refund"},
        ]
    )

    result = _correlate(findings, model)

    assert [c.finding_ids for c in result.clusters] == [[0, 1, 2], [3]]
    assert len(model.prompts) == 3


def test_the_window_lists_assigned_findings_by_their_issue(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    findings = [
        _build_finding(f"did not call create_ticket {i}") for i in range(60)
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "x"},
            {"finding_ids": list(range(1, 60)), "target_id": "sweep-1"},
        ]
    )

    _correlate(findings, model)

    window = model.prompts[0].split("Nearest findings by meaning:")[1]
    window = window.split("Issues of this sweep")[0]
    assert window.count('"id": ') == correlation_loop.MAX_NEIGHBORS
    second = model.prompts[1].split("Nearest findings by meaning:")[1]
    second = second.split("Issues of this sweep")[0]
    assert '"id": 0, "similarity": 1.0, "assigned_to": "sweep-1"' in second
    assert '"expected"' in second
    assert '"id": "sweep-1"' in model.prompts[1]


def test_findings_below_the_window_similarity_are_not_listed() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("issued no refund"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "did not call create_ticket"},
            {"finding_ids": [1], "new_label": "issued no refund"},
        ]
    )

    _correlate(findings, model)

    assert '"id": 1' not in model.prompts[0]


def test_unknown_and_taken_findings_are_dropped_and_the_anchor_is_kept() -> (
    None
):
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("never opened a ticket"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [1], "new_label": "did not call create_ticket"},
            {"finding_ids": [0, 1, 99], "target_id": "sweep-1"},
        ]
    )

    result = _correlate(findings, model)

    assert [c.finding_ids for c in result.clusters] == [[0, 1]]


def test_an_answer_with_no_usable_issue_is_retried_with_the_error() -> None:
    model = ScriptedModel(
        [
            {"finding_ids": [0], "target_id": "ins-unknown"},
            {"finding_ids": [0], "new_label": "did not call create_ticket"},
        ]
    )

    result = _correlate([_build_finding("did not call create_ticket")], model)

    assert result.clusters[0].label == "did not call create_ticket"
    assert "ins-unknown is not a listed issue id" in model.prompts[1]


def test_two_rejected_answers_leave_the_anchor_finding_unclustered() -> None:
    model = ScriptedModel(["not json", {"finding_ids": [0]}])

    result = _correlate([_build_finding("did not call create_ticket")], model)

    assert result.clusters == []
    assert result.info.unclustered_findings == 1
    assert (
        len(model.prompts) == correlation_loop.MAX_ATTEMPTS_PER_ANCHOR_FINDING
    )


def test_an_unknown_target_with_a_label_creates_the_label() -> None:
    model = ScriptedModel(
        [{"finding_ids": [0], "target_id": "nope", "new_label": "made no call"}]
    )

    result = _correlate([_build_finding("did not call create_ticket")], model)

    assert result.clusters[0].label == "made no call"
    assert result.matched_insight_ids == [None]


def test_a_new_label_equal_to_a_known_one_joins_it() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("other"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "Made No Call"},
            {"finding_ids": [1], "new_label": "made no call"},
        ]
    )

    result = _correlate(findings, model)

    assert [c.finding_ids for c in result.clusters] == [[0, 1]]


def test_a_failed_call_counts_the_anchor_finding_as_errored() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("issued no refund"),
    ]
    model = ScriptedModel(
        [
            RuntimeError("quota"),
            {"finding_ids": [1], "new_label": "issued no refund"},
        ]
    )

    result = _correlate(findings, model)

    assert [c.finding_ids for c in result.clusters] == [[1]]
    assert result.info.errored_findings == 1


def test_a_sweep_whose_every_call_failed_raises_the_first_error() -> None:
    """A sweep that correlated nothing because the model was unreachable is
    broken, not empty, so it must not go on to resolve stale insights."""
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("issued no refund"),
    ]
    model = ScriptedModel([RuntimeError("quota"), RuntimeError("quota again")])

    with pytest.raises(RuntimeError, match=r"^quota$"):
        _correlate(findings, model)


def test_an_unattributed_stored_insight_is_listed_for_unattributed_findings() -> (
    None
):
    """`list_open_insights` returns only this agent's insights, whatever key
    they are stored under, so an unattributed one joins the root agent's pool
    as unattributed findings do."""
    model = ScriptedModel([{"finding_ids": [0], "target_id": "ins-legacy"}])

    result = _correlate(
        [_build_finding("did not call create_ticket")],
        model,
        [
            _build_insight(
                "ins-legacy",
                "did not create a ticket",
                agent_id="",
                observed_agent_key=f"proj-123__{_ROOT}",
            )
        ],
    )

    assert '"id": "ins-legacy"' in model.prompts[0]
    assert result.matched_insight_ids == ["ins-legacy"]


def test_agents_never_share_an_issue_or_a_stored_insight() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("did not call create_ticket", agent_id=_SUB),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0, 1], "new_label": "made no call"},
            {"finding_ids": [1, 0], "target_id": "ins-sub"},
        ]
    )

    result = _correlate(
        findings,
        model,
        [_build_insight("ins-sub", "made no call", agent_id=_SUB)],
    )

    by_agent = {c.agent_id: c for c in result.clusters}
    assert by_agent[_ROOT].finding_ids == [0]
    assert by_agent[_SUB].finding_ids == [1]
    assert result.matched_insight_ids == [None, "ins-sub"]
    assert "ins-sub" not in model.prompts[0]


def test_the_turn_budget_leaves_the_rest_unclustered(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(correlation_loop, "MAX_ANCHOR_FINDINGS_PER_SUBAGENT", 1)
    model = ScriptedModel([{"finding_ids": [0], "new_label": "x"}])

    result = _correlate(
        [_build_finding("a"), _build_finding("b"), _build_finding("c")], model
    )

    assert result.info.unclustered_findings == 2


def test_concurrent_turns_never_assign_a_finding_twice(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(
        correlation_loop, "CONCURRENT_ANCHOR_FINDINGS_PER_SUBAGENT", 8
    )
    findings = [
        _build_finding(f"did not call create_ticket {i}") for i in range(40)
    ]

    def claim_everything(prompt: str) -> str:
        anchor = int(
            prompt.split("Anchor finding ")[1].split(":", maxsplit=1)[0]
        )
        return json.dumps(
            {
                "reason": "same",
                "finding_ids": [anchor, *range(40)],
                "new_label": f"label {anchor}",
            }
        )

    result = correlation_loop.correlate_findings(
        findings,
        root_agent_id=_ROOT,
        open_insights=[],
        model_call=claim_everything,
        embed_call=_embed_by_keyword,
    )

    assigned = [f for c in result.clusters for f in c.finding_ids]
    assert sorted(assigned) == list(range(40))


def test_the_anchor_finding_is_the_one_least_like_the_running_turns() -> None:
    findings = [
        _build_finding("did not call create_ticket"),
        _build_finding("never opened a ticket"),
        _build_finding("issued no refund"),
    ]
    loop = correlation_loop._CorrelationLoop(
        _ROOT,
        list(enumerate(findings)),
        [],
        {},
        ScriptedModel([]),
        embeddings.build_index(
            {
                i: correlation_loop._render_search_text(f)
                for i, f in enumerate(findings)
            },
            _embed_by_keyword,
        ),
        _embed_by_keyword,
    )
    loop._in_flight.add(0)

    assert loop._pick_anchor_finding() == 2


def test_no_findings_make_no_calls() -> None:
    result = _correlate([], ScriptedModel([]))

    assert result.clusters == []


def test_a_cluster_neither_near_by_findings_nor_by_label_is_not_listed() -> (
    None
):
    """A cluster is listed through its findings near the anchor finding or
    by a label near it, so a growing cluster cannot rank near every anchor
    finding by size alone, and unrelated clusters do not crowd the prompt."""
    findings = [
        _build_finding("issued no refund"),
        _build_finding("did not call create_ticket"),
        _build_finding("never opened a ticket"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "issued no refund"},
            {"finding_ids": [1, 2], "new_label": "did not call create_ticket"},
        ]
    )

    _correlate(findings, model)

    # Finding 1's neighbors are the ticket findings, none of them in the
    # refund cluster, and the refund label is far from it.
    sweep_list = model.prompts[1].split("Issues of this sweep")[1]
    assert '"id": "sweep-1"' not in sweep_list


def _embed_label_twins(batch: Sequence[str]) -> list[list[float]]:
    """Embeds texts so labels can sit near a finding its cluster's findings miss.

    Findings about ``list_model_ids`` and the label ``failed to call
    list_model_ids`` share one axis; the ``alpha`` finding sits apart from
    the ``beta`` one (similarity 0.6, below the window) yet close to the
    ``beta`` label; ``near twin`` scores 0.95 and ``far twin`` 0.85 against
    the ``base twin`` label. ``boom`` fails, as a broken request would.

    Args:
        batch: Texts to embed.

    Returns:
        One vector per text.

    Raises:
        RuntimeError: For a text containing ``boom``.
    """
    vectors = []
    for text in batch:
        if "boom" in text:
            raise RuntimeError("embedding unavailable")
        if "list_model_ids" in text:
            vectors.append([1.0, 0.0, 0.0, 0.0])
        elif "alpha" in text:
            vectors.append([0.0, 1.0, 0.0, 0.0])
        elif "beta label" in text:
            vectors.append([0.0, 0.95, 0.312, 0.0])
        elif "beta" in text:
            vectors.append([0.0, 0.6, 0.8, 0.0])
        elif "base twin" in text:
            vectors.append([0.0, 0.0, 0.0, 1.0])
        elif "near twin" in text:
            vectors.append([0.312, 0.0, 0.0, 0.95])
        elif "far twin" in text:
            vectors.append([0.527, 0.0, 0.0, 0.85])
        else:
            vectors.append([0.0, 0.0, 1.0, 0.0])
    return vectors


def _correlate_with(
    findings: Sequence[Finding],
    model: ScriptedModel,
    embed_call: embeddings.EmbedCall,
    open_insights: Sequence[Insight] = (),
) -> correlation_loop.CorrelationResult:
    """Correlates findings for the root agent with the given embeddings.

    Args:
        findings: The sweep's findings.
        model: The scripted model.
        embed_call: The embedding request.
        open_insights: The stored insights a cluster may attach to.

    Returns:
        The loop's result.
    """
    return correlation_loop.correlate_findings(
        findings,
        root_agent_id=_ROOT,
        open_insights=open_insights,
        model_call=model,
        embed_call=embed_call,
    )


def test_a_sweep_cluster_whose_label_is_near_the_anchor_is_listed() -> None:
    """The ``beta`` cluster's only finding is below the window similarity to
    the ``alpha`` finding, but its label is near it, so it is listed."""
    findings = [_build_finding("beta case"), _build_finding("alpha case")]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "beta label"},
            {"finding_ids": [1], "target_id": "sweep-1"},
        ]
    )

    result = _correlate_with(findings, model, _embed_label_twins)

    assert '"id": 1' not in model.prompts[0]
    assert '"id": "sweep-1"' in model.prompts[1]
    assert '"label_similarity": 0.95' in model.prompts[1]
    assert [c.finding_ids for c in result.clusters] == [[0, 1]]


def test_the_sweep_issue_list_is_capped_and_never_repeats_an_issue(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A cluster found both by nearby findings and by label is listed once,
    and the list never exceeds the cap."""
    monkeypatch.setattr(correlation_loop, "SWEEP_CLUSTER_LIST_SIZE", 2)
    findings = [
        _build_finding("did not call list_model_ids"),
        _build_finding("skipped list_model_ids"),
        _build_finding("other one"),
        _build_finding("other two"),
        _build_finding("list_model_ids was never called"),
    ]
    model = ScriptedModel(
        [
            {
                "finding_ids": [0, 1],
                "new_label": "failed to call list_model_ids",
            },
            {"finding_ids": [2], "new_label": "alpha label"},
            {"finding_ids": [3], "new_label": "second other"},
            {"finding_ids": [4], "target_id": "sweep-1"},
        ]
    )

    result = _correlate_with(findings, model, _embed_label_twins)

    assert len(result.clusters) == 3
    sweep_list = model.prompts[3].split("Issues of this sweep")[1]
    assert sweep_list.count('"id": "sweep-1"') == 1
    assert sweep_list.count('"id": "sweep-') <= 2


def test_a_new_label_close_to_a_known_label_still_makes_its_own_issue() -> None:
    """The model saw the known cluster and chose a new label, so its choice
    stands: the loop lists clusters by label but never overrides the model."""
    findings = [_build_finding("first case"), _build_finding("second case")]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "base twin"},
            {"finding_ids": [1], "new_label": "near twin"},
        ]
    )

    result = _correlate_with(findings, model, _embed_label_twins)

    assert [(c.label, c.finding_ids) for c in result.clusters] == [
        ("base twin", [0]),
        ("near twin", [1]),
    ]


def test_a_label_that_fails_to_embed_still_makes_an_issue(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The label is not listed by meaning, but the assignment succeeds."""
    findings = [
        _build_finding("first case"),
        _build_finding("second case"),
        _build_finding("third case"),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "boom base twin"},
            {"finding_ids": [1], "new_label": "base twin"},
            {"finding_ids": [2], "new_label": "near twin"},
        ]
    )

    with caplog.at_level("WARNING"):
        result = _correlate_with(findings, model, _embed_label_twins)

    assert [(c.label, c.finding_ids) for c in result.clusters] == [
        ("boom base twin", [0]),
        ("base twin", [1]),
        ("near twin", [2]),
    ]
    assert "could not embed the label 'boom base twin'" in caplog.text
    assert result.info.errored_findings == 0


def test_agents_never_see_each_others_issues_by_label() -> None:
    findings = [
        _build_finding("first case"),
        _build_finding("second case", agent_id=_SUB),
    ]
    model = ScriptedModel(
        [
            {"finding_ids": [0], "new_label": "base twin"},
            {"finding_ids": [1], "new_label": "near twin"},
        ]
    )

    result = _correlate_with(findings, model, _embed_label_twins)

    assert [(c.agent_id, c.label, c.finding_ids) for c in result.clusters] == [
        (_ROOT, "base twin", [0]),
        (_SUB, "near twin", [1]),
    ]
