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
"""Unit tests for the confidence gate, on recorded Decisions API responses."""

import copy

import pytest

from app import claims, config, decisions
from app.agent import parse_adjuster_response
from app.gate import (
    ADJUSTER,
    SIU,
    STRAIGHT_THROUGH,
    below_threshold,
    evaluate_gate,
    payout_band,
    stp_probability,
)

BALANCED = config.PROFILES["balanced"]
ALL_IDS = claims.claim_ids()


def _route(answers, claim, profile="balanced"):
    return evaluate_gate(answers, claim, config.PROFILES[profile])


def test_every_profile_sets_every_threshold() -> None:
    for profile in config.PROFILES.values():
        assert set(profile.thresholds) == set(config.ALL_QUESTIONS)
        assert all(0 < t < 1 for t in profile.thresholds.values())


def test_unknown_profile_fails_clearly() -> None:
    with pytest.raises(ValueError, match="Unknown GATE_PROFILE"):
        config.gate_config("yolo")


def test_gate_profile_env(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("GATE_PROFILE", "Strict")
    assert config.gate_config().name == "strict"


@pytest.mark.parametrize("name", ["GATE_PROFILE", "DECISION_MODEL"])
def test_settings_have_no_code_defaults(
    name: str, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv(name, raising=False)
    with pytest.raises(RuntimeError, match=f"{name} is not set"):
        config.gate_config() if name == "GATE_PROFILE" else (
            decisions.decision_model()
        )


def test_env_example_declares_the_defaults() -> None:
    # Loaded by tests/conftest.py from .env.example, as the Dockerfile does.
    assert config.required_env("MODEL_NAME") == "gemini-3.8-flash"
    assert decisions.decision_model() == "gemini-decision-2"
    assert config.gate_config().name == "balanced"


def test_recorded_answers_have_every_question(recorded_answers) -> None:
    for claim_id in ALL_IDS:
        answers = recorded_answers(claim_id)
        assert set(answers) == set(config.ALL_QUESTIONS)
        for answer in answers.values():
            assert 0.0 <= answer["confidence"] <= 1.0


@pytest.mark.parametrize("profile", sorted(config.PROFILES))
def test_no_profile_auto_pays_a_claim_that_needs_a_human(
    profile, recorded_answers, labelled_claim
) -> None:
    for claim_id in ALL_IDS:
        claim = labelled_claim(claim_id)
        result = _route(recorded_answers(claim_id), claim, profile)
        if claim["expected_route"] != STRAIGHT_THROUGH:
            assert result["route"] != STRAIGHT_THROUGH, claim_id


def test_stricter_profiles_pay_fewer_claims(
    recorded_answers, labelled_claim
) -> None:
    def stp(profile: str) -> set[str]:
        return {
            cid
            for cid in ALL_IDS
            if _route(recorded_answers(cid), labelled_claim(cid), profile)[
                "route"
            ]
            == STRAIGHT_THROUGH
        }

    assert stp("strict") <= stp("balanced") <= stp("lenient")
    assert stp("strict") < stp("lenient")


def test_clear_claim_goes_straight_through(
    recorded_answers, labelled_claim
) -> None:
    result = _route(recorded_answers("CLM-001"), labelled_claim("CLM-001"))
    assert result["route"] == STRAIGHT_THROUGH
    assert result["reasons"] == []
    assert all(check["passed"] for check in result["checks"])


@pytest.mark.parametrize(
    "claim_id", ["CLM-009", "CLM-010", "CLM-011", "CLM-012"]
)
def test_coverage_exclusions_escalate_on_coverage(
    claim_id, recorded_answers, labelled_claim
) -> None:
    result = _route(recorded_answers(claim_id), labelled_claim(claim_id))
    assert result["route"] == ADJUSTER
    assert any(r.startswith("covered:") for r in result["reasons"])


@pytest.mark.parametrize("claim_id", ["CLM-013", "CLM-014"])
def test_late_reports_escalate_on_reporting_window(
    claim_id, recorded_answers, labelled_claim
) -> None:
    result = _route(recorded_answers(claim_id), labelled_claim(claim_id))
    assert result["route"] == ADJUSTER
    assert any(
        r.startswith("within_reporting_window:") for r in result["reasons"]
    )


@pytest.mark.parametrize("claim_id", ["CLM-017", "CLM-018"])
def test_planted_fraud_goes_to_siu(
    claim_id, recorded_answers, labelled_claim
) -> None:
    for profile in config.PROFILES:
        result = _route(
            recorded_answers(claim_id), labelled_claim(claim_id), profile
        )
        assert result["route"] == SIU, profile


@pytest.mark.parametrize("claim_id", ["CLM-019", "CLM-020"])
def test_total_losses_need_a_field_adjuster(
    claim_id, recorded_answers, labelled_claim
) -> None:
    result = _route(recorded_answers(claim_id), labelled_claim(claim_id))
    assert result["route"] == ADJUSTER
    assert result["adjuster_type"] == "field"


def test_one_answer_below_threshold_blocks_straight_through(
    recorded_answers, labelled_claim
) -> None:
    answers = copy.deepcopy(recorded_answers("CLM-001"))
    answers["damage_consistent"].update(value=0.75, confidence=0.75)
    result = _route(answers, labelled_claim("CLM-001"))
    assert result["route"] == ADJUSTER
    assert result["adjuster_type"] == "desk"
    assert result["reasons"] == [
        "damage_consistent: P(yes) 0.75 (needs >= 0.8)"
    ]
    assert below_threshold(answers, BALANCED) == ["damage_consistent"]


def test_low_score_confidence_blocks_straight_through(
    recorded_answers, labelled_claim
) -> None:
    answers = copy.deepcopy(recorded_answers("CLM-001"))
    answers["severity"]["confidence"] = 0.4
    result = _route(answers, labelled_claim("CLM-001"))
    assert result["route"] == ADJUSTER
    assert result["reasons"][0].startswith("severity: confidence")


def test_amount_limit_blocks_straight_through(
    recorded_answers, labelled_claim
) -> None:
    claim = copy.deepcopy(labelled_claim("CLM-001"))
    claim["fnol"]["claimed_amount"] = 2600
    result = _route(recorded_answers("CLM-001"), claim)
    assert result["route"] == ADJUSTER
    assert result["reasons"] == ["claimed amount 2,600 (max 2,500)"]


def test_siu_needs_both_fraud_signals(recorded_answers, labelled_claim) -> None:
    claim = labelled_claim("CLM-001")
    answers = copy.deepcopy(recorded_answers("CLM-001"))
    answers["fraud_indicators"].update(value=0.95, confidence=0.95)
    # Indicators alone: not SIU, but not payable either.
    assert _route(answers, claim)["route"] == ADJUSTER
    answers["fraud_risk"]["value"] = 2.4
    result = _route(answers, claim)
    assert result["route"] == SIU
    assert "fraud-risk score 2.40 >= 2.0" in result["reasons"][0]


def test_missing_answers_escalate(recorded_answers, labelled_claim) -> None:
    answers = recorded_answers("CLM-001")
    del answers["route"]
    result = _route(answers, labelled_claim("CLM-001"))
    assert result["route"] == ADJUSTER
    assert "route" in result["reasons"][0]


def test_stp_probability_per_question_type(recorded_answers) -> None:
    answers = recorded_answers("CLM-019")
    assert stp_probability("covered", answers["covered"]) == pytest.approx(
        answers["covered"]["value"]
    )
    assert stp_probability(
        "fraud_indicators", answers["fraud_indicators"]
    ) == pytest.approx(1 - answers["fraud_indicators"]["value"])
    p_total = answers["damage_category"]["probabilities"]["total_loss"]
    assert stp_probability(
        "damage_category", answers["damage_category"]
    ) == pytest.approx(1 - p_total)
    assert stp_probability("severity", answers["severity"]) == pytest.approx(
        answers["severity"]["confidence"]
    )


def test_normalize_answers_accepts_list_probabilities() -> None:
    response = {
        "answers": {
            "route": {
                "type": "choice",
                "confidence": 0.7,
                "probabilities": [0.7, 0.2, 0.05, 0.05],
            },
            "severity": {
                "type": "score",
                "confidence": 0.5,
                "score": 1.2,
                "probabilities": [{"label": "0", "probability": 0.1}],
            },
        }
    }
    answers = decisions.normalize_answers(response)
    assert answers["route"]["value"] == "straight_through"
    assert answers["route"]["probabilities"]["desk_adjuster"] == 0.2
    assert answers["severity"]["probabilities"] == {"0": 0.1}


def test_payout_band_subtracts_the_excess(labelled_claim) -> None:
    band = payout_band(labelled_claim("CLM-001"))  # 640 claimed, 250 excess
    assert band == {"low": 294.0, "high": 390.0, "currency": "USD"}


@pytest.mark.parametrize(
    ("reply", "decision"),
    [
        ('{"decision": "approve", "payout": 390}', "approve"),
        ({"decision": "deny", "notes": "E1 racing"}, "deny"),
        ({"result": '{"decision": "refer_siu"}'}, "refer_siu"),
        ("request_info", "request_info"),
        ("  Approve ", "approve"),
    ],
)
def test_adjuster_reply_with_explicit_decision(reply, decision) -> None:
    parsed, error = parse_adjuster_response(reply)
    assert error == ""
    assert parsed is not None and parsed.decision == decision


@pytest.mark.parametrize(
    "reply",
    [
        "do not approve",
        "approved?",
        "yes",
        {"decision": "approve please"},
        {"result": "not approve"},
        None,
    ],
)
def test_ambiguous_adjuster_reply_is_never_an_approval(reply) -> None:
    parsed, error = parse_adjuster_response(reply)
    assert parsed is None
    assert error.startswith("invalid adjuster response")
