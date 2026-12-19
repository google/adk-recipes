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
"""Gate configuration: the thresholds code enforces.

Every number that decides whether a claim is paid without a human lives
here, not in a prompt. Pick a profile with GATE_PROFILE; the eval script
(tests/eval/run_eval.py) shows what each one does to the straight-through
rate and routing accuracy on the bundled claims.
"""

import os

from pydantic import BaseModel, Field

# Decisions API question keys, in the order they appear in reports.
YES_NO_QUESTIONS = (
    "covered",
    "within_reporting_window",
    "damage_consistent",
    "fraud_indicators",
)
CHOICE_QUESTIONS = ("damage_category", "coverage_section", "route")
SCORE_QUESTIONS = ("severity", "fraud_risk")
ALL_QUESTIONS = YES_NO_QUESTIONS + CHOICE_QUESTIONS + SCORE_QUESTIONS

# The questions whose straight-through answer must be near-certain.
EVIDENCE_QUESTIONS = (*YES_NO_QUESTIONS, "damage_category", "coverage_section")


class GateConfig(BaseModel):
    """Thresholds for one gate profile."""

    name: str
    thresholds: dict[str, float] = Field(
        description=(
            "Per-question threshold (0-1). For yes/no and choice questions it"
            " is the minimum probability of the straight-through answer (yes"
            " for covered, no for fraud_indicators, not total_loss, a coverage"
            " section other than none, the straight_through route). For"
            " rubric scores it is the minimum Decisions API confidence."
        )
    )
    max_stp_severity: float = Field(
        description="Highest expected severity score (0-4) paid unreviewed."
    )
    max_stp_fraud_risk: float = Field(
        description="Highest expected fraud-risk score (0-3) paid unreviewed."
    )
    max_stp_amount: float = Field(
        description="Largest claimed amount paid without an adjuster."
    )
    siu_fraud_risk: float = Field(
        description="Expected fraud-risk score at or above which, together"
        " with siu_fraud_probability, the claim goes to the special"
        " investigations unit (SIU)."
    )
    siu_fraud_probability: float = Field(
        description="Probability of listed fraud indicators at or above"
        " which, together with siu_fraud_risk, the claim goes to SIU."
    )


def _thresholds(evidence: float, route: float, score: float) -> dict:
    return {
        **dict.fromkeys(EVIDENCE_QUESTIONS, evidence),
        # The model's own route suggestion is a second opinion: the gate
        # decides, so it gets a lower bar than the evidence.
        "route": route,
        # Rubric scores spread probability over neighbouring levels, so their
        # confidence runs lower than a yes/no answer's.
        **dict.fromkeys(SCORE_QUESTIONS, score),
    }


PROFILES: dict[str, GateConfig] = {
    # Fewer claims paid automatically; every answer must be near-certain.
    "strict": GateConfig(
        name="strict",
        thresholds=_thresholds(evidence=0.95, route=0.9, score=0.8),
        max_stp_severity=2.0,
        max_stp_fraud_risk=0.5,
        max_stp_amount=1000,
        siu_fraud_risk=1.5,
        siu_fraud_probability=0.5,
    ),
    "balanced": GateConfig(
        name="balanced",
        thresholds=_thresholds(evidence=0.8, route=0.8, score=0.6),
        max_stp_severity=2.5,
        max_stp_fraud_risk=1.0,
        max_stp_amount=2500,
        siu_fraud_risk=2.0,
        siu_fraud_probability=0.7,
    ),
    # More automation, more risk: lower bars and bigger claims.
    "lenient": GateConfig(
        name="lenient",
        thresholds=_thresholds(evidence=0.7, route=0.6, score=0.5),
        max_stp_severity=3.0,
        max_stp_fraud_risk=1.5,
        max_stp_amount=5000,
        siu_fraud_risk=2.5,
        siu_fraud_probability=0.85,
    ),
}


def required_env(name: str) -> str:
    """Reads a setting declared in .env.example, failing clearly if unset.

    Defaults live in .env.example (the Dockerfile copies it to .env), not
    in code; a deployment overrides them through its environment.
    """
    value = (os.getenv(name) or "").strip()
    if not value:
        raise RuntimeError(f"{name} is not set; copy .env.example to .env.")
    return value


def gate_config(profile: str | None = None) -> GateConfig:
    """Returns the named gate profile, or the one GATE_PROFILE selects."""
    name = (profile or required_env("GATE_PROFILE")).strip().lower()
    if name not in PROFILES:
        raise ValueError(
            f"Unknown GATE_PROFILE {name!r}; choose one of {sorted(PROFILES)}."
        )
    return PROFILES[name]
