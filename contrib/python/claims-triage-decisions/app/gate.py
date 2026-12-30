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
"""The deterministic confidence gate. Code picks the route, never a prompt.

`evaluate_gate` is a pure function of the normalized Decisions API answers,
the claim and a GateConfig, so it is unit-tested on recorded responses and
replayed by the eval at every threshold setting without new API calls.
"""

from typing import Any

from .config import ALL_QUESTIONS, SCORE_QUESTIONS, GateConfig

STRAIGHT_THROUGH = "straight_through"
ADJUSTER = "adjuster"
SIU = "siu"
ROUTES = (STRAIGHT_THROUGH, ADJUSTER, SIU)

# What each question must say for straight-through processing.
STP_ANSWER = {
    "covered": "yes",
    "within_reporting_window": "yes",
    "damage_consistent": "yes",
    "fraud_indicators": "no",
    "damage_category": "not total_loss",
    "coverage_section": "a section other than none",
    "route": "straight_through",
    "severity": "a confident score",
    "fraud_risk": "a confident score",
}


def stp_probability(key: str, answer: dict[str, Any]) -> float:
    """Probability that the answer to `key` allows straight-through.

    For rubric scores this is the Decisions API's confidence in the score;
    the score itself is checked against its own limit.
    """
    if key in SCORE_QUESTIONS:
        return answer["confidence"]
    if key == "fraud_indicators":
        return 1.0 - answer["value"]
    if answer["type"] == "noul":
        return answer["value"]
    probabilities = answer["probabilities"]
    if key == "damage_category":
        return 1.0 - probabilities.get("total_loss", 0.0)
    if key == "coverage_section":
        return 1.0 - probabilities.get("none", 0.0)
    return probabilities.get(STRAIGHT_THROUGH, 0.0)


def _check(name: str, passed: bool, detail: str) -> dict[str, Any]:
    return {"check": name, "passed": bool(passed), "detail": detail}


def evaluate_gate(
    answers: dict[str, dict[str, Any]],
    claim: dict[str, Any],
    cfg: GateConfig,
) -> dict[str, Any]:
    """Routes one claim from its Decisions API answers.

    1. SIU when the fraud indicators and the fraud-risk score both cross
       their SIU thresholds.
    2. Straight-through when every question clears its threshold and the
       severity, fraud-risk and amount limits hold.
    3. Otherwise a human adjuster ("field" for severe damage or a possible
       total loss, "desk" for the rest).

    Returns a dict with `route`, `checks` (each threshold applied with the
    observed value), `reasons` (the failed checks), `profile` and, for
    adjuster routes, `adjuster_type`.
    """
    missing = [q for q in ALL_QUESTIONS if q not in answers]
    if missing:
        reason = "Decisions API returned no answer for: " + ", ".join(missing)
        return {
            "route": ADJUSTER,
            "adjuster_type": "desk",
            "profile": cfg.name,
            "checks": [_check("all_answers_present", False, reason)],
            "reasons": [reason],
        }

    p_fraud = answers["fraud_indicators"]["value"]
    fraud_risk = answers["fraud_risk"]["value"]
    if (
        p_fraud >= cfg.siu_fraud_probability
        and fraud_risk >= cfg.siu_fraud_risk
    ):
        reason = (
            f"P(fraud indicators) {p_fraud:.2f} >= {cfg.siu_fraud_probability}"
            f" and fraud-risk score {fraud_risk:.2f} >= {cfg.siu_fraud_risk}"
        )
        return {
            "route": SIU,
            "profile": cfg.name,
            "checks": [_check("below_siu_thresholds", False, reason)],
            "reasons": [reason],
        }

    checks = []
    for key in ALL_QUESTIONS:
        p = stp_probability(key, answers[key])
        threshold = cfg.thresholds[key]
        label = "confidence" if key in SCORE_QUESTIONS else "P"
        checks.append(
            _check(
                key,
                p >= threshold,
                f"{key}: {label}({STP_ANSWER[key]}) {p:.2f}"
                f" (needs >= {threshold})",
            )
        )
    severity = answers["severity"]["value"]
    checks.append(
        _check(
            "severity_limit",
            severity <= cfg.max_stp_severity,
            f"severity score {severity:.2f} (max {cfg.max_stp_severity})",
        )
    )
    checks.append(
        _check(
            "fraud_risk_limit",
            fraud_risk <= cfg.max_stp_fraud_risk,
            f"fraud-risk score {fraud_risk:.2f} (max {cfg.max_stp_fraud_risk})",
        )
    )
    amount = float(claim["fnol"]["claimed_amount"])
    checks.append(
        _check(
            "amount_limit",
            amount <= cfg.max_stp_amount,
            f"claimed amount {amount:,.0f} (max {cfg.max_stp_amount:,.0f})",
        )
    )

    reasons = [c["detail"] for c in checks if not c["passed"]]
    if not reasons:
        return {
            "route": STRAIGHT_THROUGH,
            "profile": cfg.name,
            "checks": checks,
            "reasons": [],
        }
    p_total_loss = answers["damage_category"]["probabilities"].get(
        "total_loss", 0.0
    )
    field = (
        p_total_loss >= 0.5
        or severity >= 3.0
        or answers["route"]["value"] == "field_adjuster"
    )
    return {
        "route": ADJUSTER,
        "adjuster_type": "field" if field else "desk",
        "profile": cfg.name,
        "checks": checks,
        "reasons": reasons,
    }


def below_threshold(
    answers: dict[str, dict[str, Any]], cfg: GateConfig
) -> list[str]:
    """Questions whose straight-through probability is below threshold."""
    return [
        key
        for key in ALL_QUESTIONS
        if key in answers
        and stp_probability(key, answers[key]) < cfg.thresholds[key]
    ]


def payout_band(claim: dict[str, Any]) -> dict[str, Any]:
    """Estimated payout band for a straight-through claim.

    The claimed amount less the policy excess, with a 15% allowance below
    it for the repairer's final invoice. A real insurer would use its own
    repair-cost model here.
    """
    amount = float(claim["fnol"]["claimed_amount"])
    excess = float(claim["policy"]["excess"])
    high = max(0.0, amount - excess)
    low = max(0.0, round(amount * 0.85) - excess)
    return {"low": low, "high": high, "currency": claim["fnol"]["currency"]}
