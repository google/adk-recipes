# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Fixtures for the unit tests: recorded Decisions API responses.

tests/data/recorded_decisions.json holds one real `gemini-decision-2`
response per bundled claim, recorded by `tests/eval/run_eval.py --live`, so
the unit tests exercise the gate and the workflow without network calls.
"""

import functools
import json
from collections.abc import Callable
from pathlib import Path
from typing import Any

import pytest

from app import claims, decisions

RECORDING = (
    Path(__file__).resolve().parents[1] / "data" / "recorded_decisions.json"
)


@functools.cache
def _recording() -> dict[str, Any]:
    return json.loads(RECORDING.read_text(encoding="utf-8"))


def _response(claim_id: str) -> dict[str, Any]:
    return _recording()["claims"][claim_id]["response"]


@pytest.fixture
def recorded_response() -> Callable[[str], dict[str, Any]]:
    """Returns the raw recorded response for a claim id."""
    return _response


@pytest.fixture
def recorded_answers() -> Callable[[str], dict[str, dict[str, Any]]]:
    """Returns the normalized recorded answers for a claim id."""
    return lambda claim_id: decisions.normalize_answers(_response(claim_id))


@pytest.fixture
def labelled_claim() -> Callable[[str], dict[str, Any]]:
    """Returns a bundled claim with its eval labels."""
    by_id = {c["claim_id"]: c for c in claims.labelled_claims()}
    return by_id.__getitem__


@pytest.fixture
def replay_decisions(monkeypatch: pytest.MonkeyPatch) -> list[dict]:
    """Replaces the Decisions API call with the recorded response.

    Returns the list of request bodies the workflow sent.
    """
    sent: list[dict] = []

    def fake_call(body: dict[str, Any], timeout: float = 120) -> dict:
        sent.append(body)
        record = json.loads(body["input"][-1]["text"])
        return _response(record["claim_id"])

    monkeypatch.setattr(decisions, "call_decisions", fake_call)
    return sent
