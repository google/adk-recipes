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
"""Vertex AI Decisions API client and the claim triage question policy.

The Decisions API answers typed questions about one shared, multimodal input
with calibrated probabilities and zero output tokens. It is served only from
the `global` location on Vertex AI:

    POST https://aiplatform.googleapis.com/v1beta1/projects/PROJECT/
         locations/global/decisions

The `google-genai` releases that support decisions (3.x) cannot be installed
next to the Agent Engine SDK yet, so this module calls the REST endpoint with
Application Default Credentials (`google.auth` + `AuthorizedSession`). No API
keys are used.
"""

import base64
import os
import time
from typing import Any

from . import config

DECISIONS_LOCATION = "global"
_SCOPES = ("https://www.googleapis.com/auth/cloud-platform",)
_RETRY_STATUS = {429, 500, 502, 503, 504}
_MAX_ATTEMPTS = 3

FRAUD_INDICATORS = (
    "the incident happened within 30 days of the policy start date",
    "cover was upgraded or the excess reduced shortly before the incident",
    "the claimant asks for a cash settlement instead of a repair",
    "two or more claims in the last 12 months",
    "a vague account: no clear place, time or circumstances",
    "an unwitnessed hit-and-run at night in an isolated place",
    "the damage in the photos looks old (rust, dirt, weathering)",
    "the claimed amount is far above what the visible damage would cost",
)

CLAIM_CONTEXT = (
    "The input is one motor insurance claim: the policy wording (PDF), one or"
    " more damage photos, and a JSON record with the policy schedule (product,"
    " start date, excess, recent policy changes) and the first notice of loss"
    " (incident and reported dates, location, the claimant's description,"
    " claimed amount, vehicle market value, prior claims, settlement"
    " preference)."
)

# The question policy. Keys are stable identifiers used by the gate, the
# audit record and the eval; instructions are what the decision model reads.
QUESTIONS: dict[str, dict[str, Any]] = {
    "covered": {
        "type": "noul",
        "instructions": "Is the reported loss to the policyholder's own vehicle covered by"
        " the sections included in this policy product, with no general"
        " exclusion (racing, hire or reward, wear and tear or pre-existing"
        " damage, unlicensed or impaired driving) applying?",
    },
    "within_reporting_window": {
        "type": "noul",
        "instructions": "Was the claim reported within 30 days of the incident date, as"
        " general condition G1 requires? Compare reported_date with"
        " incident_date.",
    },
    "damage_consistent": {
        "type": "noul",
        "instructions": "Is the damage visible in the photos consistent with the incident"
        " the claimant describes: the same part of the vehicle, a plausible"
        " cause, and a similar extent?",
    },
    "fraud_indicators": {
        "type": "noul",
        "instructions": "Does the claim show any of these listed fraud indicators: "
        + "; ".join(FRAUD_INDICATORS)
        + "?",
    },
    "damage_category": {
        "type": "choice",
        "instructions": "Which category best describes the damage to the vehicle?",
        "criteria": {
            "cosmetic": "Scratches, scuffs, chips or a small dent; the"
            " vehicle is fully drivable and no part needs replacing.",
            "repairable": "Dents, broken lights, glass, mirrors or panels"
            " that a garage can repair or replace for less than the vehicle's"
            " market value.",
            "total_loss": "Destroyed, burnt out or so badly damaged that"
            " repair would cost more than the vehicle's market value.",
        },
    },
    "coverage_section": {
        "type": "choice",
        "instructions": "Which section of the policy wording would pay this claim for the"
        " policyholder's own vehicle? Answer `none` if no section included in"
        " this product covers it.",
        "criteria": {
            "fire_and_theft": "Section 2: fire, theft or attempted theft.",
            "accidental_damage": "Section 3: collision, vandalism, storm or"
            " other accidental damage to the policyholder's own vehicle.",
            "glass": "Section 4: windscreen or window damage only.",
            "none": "No included section covers the loss, or an exclusion"
            " applies.",
        },
    },
    "route": {
        "type": "choice",
        "instructions": "How should the insurer handle this claim?",
        "criteria": {
            "straight_through": "Covered, reported on time, consistent, minor"
            " and with no fraud indicators: pay without an adjuster.",
            "desk_adjuster": "Needs an adjuster's judgement on coverage,"
            " timing, consistency or amount, from the file alone.",
            "field_adjuster": "Severe damage or a possible total loss that"
            " needs a physical inspection.",
            "special_investigations": "Fraud indicators that need the special"
            " investigations unit.",
        },
    },
    "severity": {
        "type": "score",
        "instructions": "Rate the severity of the damage shown in the photos.",
        "criteria": [
            "0 none: no visible damage.",
            "1 minor: light scratches, scuffs or a chip.",
            "2 moderate: a dent, a broken light, mirror or window.",
            "3 major: several panels, structural or mechanical damage.",
            "4 severe: destroyed, burnt out or likely total loss.",
        ],
    },
    "fraud_risk": {
        "type": "score",
        "instructions": "Rate the fraud risk of this claim from the listed indicators: "
        + "; ".join(FRAUD_INDICATORS)
        + ".",
        "criteria": [
            "0 none: no indicators.",
            "1 low: one weak indicator with an innocent explanation.",
            "2 elevated: one strong or two weak indicators.",
            "3 high: several indicators together.",
        ],
    },
}

if tuple(QUESTIONS) != config.ALL_QUESTIONS:  # pragma: no cover
    raise RuntimeError("QUESTIONS keys must match config.ALL_QUESTIONS")


class DecisionsError(RuntimeError):
    """The Decisions API call failed."""


def decision_model() -> str:
    return config.required_env("DECISION_MODEL")


def endpoint(project: str) -> str:
    return (
        "https://aiplatform.googleapis.com/v1beta1/projects/"
        f"{project}/locations/{DECISIONS_LOCATION}/decisions"
    )


def media_part(kind: str, data: bytes, mime_type: str) -> dict[str, str]:
    """Builds one Decisions API input part (image, document, audio...)."""
    return {
        "type": kind,
        "data": base64.b64encode(data).decode("ascii"),
        "mime_type": mime_type,
    }


def text_part(text: str) -> dict[str, str]:
    return {"type": "text", "text": text}


def build_request(input_parts: list[dict[str, str]]) -> dict[str, Any]:
    """Returns the request body for one claim."""
    return {
        "model": decision_model(),
        "input": input_parts,
        "questions": QUESTIONS,
    }


def _session() -> tuple[Any, str]:
    import google.auth
    from google.auth.transport.requests import AuthorizedSession

    credentials, adc_project = google.auth.default(scopes=list(_SCOPES))
    project = os.getenv("GOOGLE_CLOUD_PROJECT") or adc_project
    if not project:
        raise DecisionsError(
            "GOOGLE_CLOUD_PROJECT is not set and ADC has no default project."
        )
    return AuthorizedSession(credentials), project


def call_decisions(body: dict[str, Any], timeout: float = 120) -> dict:
    """POSTs one request to the Vertex AI Decisions API and returns the JSON.

    Retries rate limits and transient server errors. Raises DecisionsError
    with the API's message (never the request, which holds claim data).
    """
    session, project = _session()
    url = endpoint(project)
    last = ""
    for attempt in range(_MAX_ATTEMPTS):
        try:
            response = session.post(url, json=body, timeout=timeout)
        except Exception as exc:  # network errors
            last = f"{type(exc).__name__}: {exc}"
        else:
            if response.status_code == 200:
                return response.json()
            last = f"HTTP {response.status_code}: {response.text[:300]}"
            if response.status_code not in _RETRY_STATUS:
                break
        time.sleep(2**attempt)
    raise DecisionsError(f"Decisions API call failed ({last})")


# ---------------------------------------------------------------------------
# Response normalization
# ---------------------------------------------------------------------------


def _as_probabilities(value: Any, labels: list[str]) -> dict[str, float]:
    """Accepts {label: p}, [{"label":..,"probability":..}] or [p, p, ...]."""
    if isinstance(value, dict):
        return {str(k): float(v) for k, v in value.items()}
    if isinstance(value, list):
        if value and isinstance(value[0], dict):
            out = {}
            for i, item in enumerate(value):
                key = item.get("label") or item.get("option") or str(i)
                out[str(key)] = float(item.get("probability", 0.0))
            return out
        return {
            (labels[i] if i < len(labels) else str(i)): float(p)
            for i, p in enumerate(value)
        }
    return {}


def normalize_answers(response: dict[str, Any]) -> dict[str, dict[str, Any]]:
    """Turns a raw Decisions API response into one flat record per question.

    Every record has `type`, `confidence` and a `value`:
    - noul: `value` is P(yes); `answer` is "yes" or "no".
    - choice: `value` is the top option; `probabilities` per option.
    - score: `value` is the probability-weighted score; `probabilities` per
      level (keyed "0", "1", ...).
    """
    answers = response.get("answers") or {}
    out: dict[str, dict[str, Any]] = {}
    for key, question in QUESTIONS.items():
        raw = answers.get(key)
        if raw is None:
            continue
        kind = question["type"]
        record: dict[str, Any] = {
            "type": kind,
            "confidence": float(raw.get("confidence", 0.0)),
        }
        if kind == "noul":
            p_yes = float(raw["noul"])
            record.update(value=p_yes, answer="yes" if p_yes >= 0.5 else "no")
        elif kind == "choice":
            labels = list(question["criteria"])
            probs = _as_probabilities(raw.get("probabilities"), labels)
            top = raw.get("choice") or (
                max(probs, key=lambda option: probs[option]) if probs else None
            )
            record.update(value=top, probabilities=probs)
        else:
            levels = [str(i) for i in range(len(question["criteria"]))]
            probs = _as_probabilities(raw.get("probabilities"), levels)
            record.update(value=float(raw["score"]), probabilities=probs)
        out[key] = record
    return out


def usage_summary(response: dict[str, Any]) -> dict[str, Any]:
    usage = response.get("usage") or {}
    return {
        "input_tokens": usage.get("total_input_tokens"),
        "output_tokens": usage.get("total_output_tokens"),
        "input_tokens_by_modality": {
            m.get("modality"): m.get("tokens")
            for m in usage.get("input_tokens_by_modality", [])
        },
    }
