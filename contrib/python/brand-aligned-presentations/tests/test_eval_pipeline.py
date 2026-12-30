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

import importlib
import sys
from types import SimpleNamespace
from unittest.mock import MagicMock

import pytest


@pytest.fixture
def eval_pipeline(monkeypatch):
    """Imports eval.eval_pipeline without loading the real agent."""
    monkeypatch.setitem(
        sys.modules, "app.agent", SimpleNamespace(PresentationExpertApp=object)
    )
    monkeypatch.delitem(sys.modules, "eval.eval_pipeline", raising=False)
    return importlib.import_module("eval.eval_pipeline")


def _fake_app(state):
    async def get_session(**_):
        return SimpleNamespace(state=state)

    runner = MagicMock()
    runner.run.return_value = []  # the agent emitted no events
    runner.session_service.get_session = get_session
    return SimpleNamespace(_runner=runner)


def _fake_client():
    client = MagicMock()
    client.models.generate_content.return_value = SimpleNamespace(text="0.9")
    return client


def _scenario(**overrides):
    case = {
        "name": "deck",
        "prompt": "Create a 3-slide deck mentioning AWS.",
        "expected_tools": ["generate_and_render_deck"],
        "target_keywords": ["deck"],
        "constraints": {"slide_count": 3, "required_terms": ["AWS"]},
    }
    case.update(overrides)
    return case


async def _compliance(eval_pipeline, state, **overrides):
    result = await eval_pipeline.evaluate_scenario(
        _fake_client(), _fake_app(state), _scenario(**overrides), "s"
    )
    return result["constraint_compliance_score"]


@pytest.mark.asyncio
@pytest.mark.parametrize("requires_approval", [True, False])
async def test_missing_deck_fails_constraints(eval_pipeline, requires_approval):
    score = await _compliance(
        eval_pipeline, {}, requires_approval=requires_approval
    )
    assert score == 0.0


@pytest.mark.asyncio
@pytest.mark.parametrize("requires_approval", [True, False])
async def test_matching_deck_passes_constraints(
    eval_pipeline, requires_approval
):
    deck = {"slides": [{"title": "AWS"}, {"title": "b"}, {"title": "c"}]}
    score = await _compliance(
        eval_pipeline,
        {"current_deck_spec": deck},
        requires_approval=requires_approval,
    )
    assert score == 1.0


@pytest.mark.asyncio
async def test_wrong_deck_scores_between_missing_and_matching(eval_pipeline):
    deck = {"slides": [{"title": "AWS"}]}  # right term, wrong slide count
    score = await _compliance(eval_pipeline, {"current_deck_spec": deck})
    assert score == 0.5
