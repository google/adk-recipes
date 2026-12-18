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
"""Motor insurance claims triage with the Vertex AI Decisions API.

An ADK 2.0 graph workflow. One multimodal Decisions API call answers typed
questions about a claim (policy PDF + damage photo + first notice of loss)
with calibrated probabilities; a deterministic gate applies per-question
confidence thresholds from config and picks the route::

    START -> load_claim --found--> decide -> gate
                 +--help--> list_claims

    gate --straight_through--> straight_through -> record
    gate --adjuster--> adjuster_brief -> request_adjuster -> check_adjuster
                                              ^                   |
                                              +----invalid--------+--valid--> record
    gate --siu--> siu_referral -> record

- load_claim (function): finds a bundled claim id in the message.
- decide (function): one Decisions API call (`gemini-decision-2`, global
  endpoint) with the policy PDF, the photo and the FNOL record as input.
- gate (function): applies the thresholds in `app/config.py`; code picks the
  route, never prompt text.
- straight_through (function): approves the claim with a payout band.
- adjuster_brief (single_turn Agent, Gemini on Vertex AI): drafts a brief
  for the adjuster from the same evidence, citing policy clauses, photo
  evidence and the probabilities behind each uncertain answer.
- request_adjuster (function): pauses the workflow with an ADK 2.0
  `RequestInput` until a human adjuster decides.
- check_adjuster (function): accepts only an explicit decision (approve,
  deny, refer_siu, request_info); anything else, such as "do not approve",
  is rejected and the adjuster is asked again.
- siu_referral (function): refers high fraud risk to the special
  investigations unit (SIU).
- record (function): writes the audit record: every answer's probabilities
  and confidence, the threshold applied, the route, and who made the final
  call (rule or adjuster).
"""

import asyncio
import datetime
import json
import logging
import os
from typing import Any, Literal

from google.adk import Agent, Context, Event, Workflow
from google.adk.apps import App
from google.adk.events import RequestInput
from google.adk.models import Gemini, LlmRequest, LlmResponse
from google.adk.workflow import BaseNode
from google.genai import types
from pydantic import BaseModel, Field, ValidationError

from . import claims, config, decisions
from .gate import (
    ADJUSTER,
    SIU,
    STRAIGHT_THROUGH,
    below_threshold,
    evaluate_gate,
    payout_band,
    stp_probability,
)

logger = logging.getLogger(__name__)

FOUND = "found"
HELP = "help"
VALID = "valid"
INVALID = "invalid"

_CLAIM_KEY = "triage_claim"
_DECISION_KEY = "triage_decision"
_GATE_KEY = "triage_gate"
_BRIEF_KEY = "triage_brief"
_AUDIT_KEY = "triage_audit_log"

DEFAULT_MODEL = "gemini-3.8-flash"

_OUTCOMES = {
    "approve": "approved",
    "deny": "denied",
    "refer_siu": "referred to the special investigations unit",
    "request_info": "returned to the claimant for more information",
}


# ---------------------------------------------------------------------------
# Schemas
# ---------------------------------------------------------------------------


class AdjusterDecision(BaseModel):
    """What the human adjuster sends back to resume the workflow."""

    decision: Literal["approve", "deny", "refer_siu", "request_info"] = Field(
        description="The adjuster's call on the claim."
    )
    payout: float | None = Field(
        default=None, description="Approved payout, for `approve` only."
    )
    notes: str = Field(default="", description="Reasons, for the audit log.")
    adjuster_id: str = Field(
        default="", description="Who made the call, for the audit log."
    )


def parse_adjuster_response(
    response: Any,
) -> tuple[AdjusterDecision | None, str]:
    """Strictly parses the adjuster's reply.

    Only an explicit decision value counts. Free text such as "do not
    approve" is never read as an approval: anything that does not validate
    as an AdjusterDecision leaves the claim pending.
    """
    if isinstance(response, AdjusterDecision):
        return response, ""
    if isinstance(response, str):
        text = response.strip()
        try:
            response = json.loads(text)
        except json.JSONDecodeError:
            # A bare decision keyword is accepted; any other text is not.
            response = {"decision": text.lower()}
    if isinstance(response, dict) and set(response) == {"result"}:
        return parse_adjuster_response(response["result"])
    try:
        return AdjusterDecision.model_validate(response), ""
    except ValidationError as exc:
        return None, f"invalid adjuster response: {exc.errors()[0]['msg']}"


# ---------------------------------------------------------------------------
# Function nodes
# ---------------------------------------------------------------------------


def load_claim(ctx: Context, node_input: str = "") -> Event:
    """Finds a bundled claim id (for example `CLM-007`) in the message."""
    claim_id = claims.find_claim_id(str(node_input or ""))
    if claim_id is None:
        return Event(route=HELP, output=str(node_input or ""))
    claim = claims.get_claim(claim_id)
    ctx.state[_CLAIM_KEY] = claim
    fnol = claim["fnol"]
    return Event(
        route=FOUND,
        message=(
            f"Triaging {claim_id}: {claim['policy']['product_name']},"
            f" incident {fnol['incident_date']}, reported"
            f" {fnol['reported_date']}, claimed {fnol['claimed_amount']:,}"
            f" {fnol['currency']}."
        ),
        output=claim,
    )


def list_claims(node_input: str = "") -> Event:
    """Explains how to use the agent and lists the bundled claims."""
    rows = [
        f"- `{c['claim_id']}` ({c['policy']['product']}):"
        f" {c['fnol']['description'][:80]}..."
        for c in claims.labelled_claims()
    ]
    text = (
        "Send a claim id to triage it, for example `Triage CLM-001`. The"
        " bundled synthetic claims are:\n\n" + "\n".join(rows)
    )
    return Event(message=text, output=text)


async def decide(ctx: Context, node_input: dict[str, Any]) -> Event:
    """Answers the question policy with ONE Decisions API call."""
    claim = node_input
    body = decisions.build_request(claims.decision_input(claim))
    result: dict[str, Any] = {
        "model": decisions.decision_model(),
        "answers": {},
        "usage": {},
        "error": None,
    }
    try:
        response = await asyncio.to_thread(decisions.call_decisions, body)
        result["answers"] = decisions.normalize_answers(response)
        result["usage"] = decisions.usage_summary(response)
    except decisions.DecisionsError as exc:
        # Never invent probabilities: with no decision the gate escalates to
        # a human, and the generative brief still summarizes the evidence.
        logger.warning(
            "Decisions API failed for %s: %s", claim["claim_id"], exc
        )
        result["error"] = str(exc)
    ctx.state[_DECISION_KEY] = result
    return Event(output=result)


def _answer_row(key: str, answer: dict[str, Any], threshold: float) -> str:
    if answer["type"] == "noul":
        value = f"{answer['answer']} (P(yes) {answer['value']:.2f})"
    elif answer["type"] == "choice":
        p_top = answer["probabilities"].get(answer["value"], 0.0)
        value = f"{answer['value']} ({p_top:.2f})"
    else:
        value = f"{answer['value']:.2f}"
    p = stp_probability(key, answer)
    status = "pass" if p >= threshold else "**below**"
    return (
        f"| {key} | {value} | {answer['confidence']:.2f} | {p:.2f} |"
        f" {threshold} | {status} |"
    )


def brief_input(
    claim: dict[str, Any], decision: dict[str, Any], result: dict[str, Any]
) -> dict[str, Any]:
    """The adjuster brief's JSON input (the media is attached separately)."""
    cfg = config.gate_config(result.get("profile"))
    return {
        "claim": claims.claim_record(claim),
        "route_reasons": result["reasons"],
        "adjuster_type": result.get("adjuster_type", "desk"),
        "below_threshold": below_threshold(decision["answers"], cfg),
        "answers": decision["answers"],
        "thresholds": cfg.thresholds,
        "decision_error": decision["error"],
    }


def attach_evidence(
    callback_context: Any, llm_request: LlmRequest
) -> LlmResponse | None:
    """Adds the policy PDF and damage photo to the brief's model request.

    The brief reads the same evidence as the decision model. Attaching it
    here, rather than passing it between nodes, keeps the media out of the
    session events and state, which hold only JSON.
    """
    claim = callback_context.state.get(_CLAIM_KEY)
    if not claim or not llm_request.contents:
        return None
    target = llm_request.contents[-1]
    target.parts = [
        types.Part.from_bytes(
            data=claims.policy_pdf(claim), mime_type="application/pdf"
        ),
        types.Part.from_bytes(
            data=claims.photo_bytes(claim), mime_type="image/jpeg"
        ),
        *(target.parts or []),
    ]
    return None


def gate(ctx: Context, node_input: dict[str, Any]) -> Event:
    """Applies the configured thresholds and routes the claim."""
    claim = ctx.state[_CLAIM_KEY]
    decision = node_input
    cfg = config.gate_config()
    if decision["error"]:
        result: dict[str, Any] = {
            "route": ADJUSTER,
            "adjuster_type": "desk",
            "profile": cfg.name,
            "checks": [],
            "reasons": [f"decision model unavailable: {decision['error']}"],
        }
    else:
        result = evaluate_gate(decision["answers"], claim, cfg)
    ctx.state[_GATE_KEY] = result
    heading = f"**Gate ({cfg.name} profile): {result['route']}**"
    if result["route"] == ADJUSTER:
        heading += f" ({result['adjuster_type']} adjuster)"
    lines = [heading]
    if decision["answers"]:
        lines += [
            "",
            "| Question | Answer | Confidence | P(straight-through answer) |"
            " Threshold | Gate |",
            "| --- | --- | --- | --- | --- | --- |",
        ]
        lines += [
            _answer_row(k, a, cfg.thresholds[k])
            for k, a in decision["answers"].items()
        ]
    if result["reasons"]:
        lines += [
            "",
            "Referred to SIU because:"
            if result["route"] == SIU
            else "Not straight-through because:",
        ]
        lines += [f"- {reason}" for reason in result["reasons"]]
    output: Any = result
    if result["route"] == ADJUSTER:
        output = brief_input(claim, decision, result)
    return Event(route=result["route"], message="\n".join(lines), output=output)


def straight_through(ctx: Context, node_input: Any = None) -> Event:
    """Approves a confident, covered, minor claim without a human."""
    return Event(
        output={
            "decision": "approve",
            "decided_by": "rule",
            "payout_band": payout_band(ctx.state[_CLAIM_KEY]),
            "notes": "Every gate check passed.",
        }
    )


def siu_referral(ctx: Context, node_input: Any = None) -> Event:
    """Refers a claim with high fraud risk to the SIU."""
    return Event(
        output={
            "decision": "refer_siu",
            "decided_by": "rule",
            "notes": "; ".join(ctx.state[_GATE_KEY]["reasons"]),
        }
    )


def request_adjuster(ctx: Context, node_input: Any):  # type: ignore[no-untyped-def]
    """Pauses the workflow for the human adjuster's decision (RequestInput).

    The first time, `node_input` is the brief. If `check_adjuster` rejected
    the previous reply, it is that error and the request is repeated. The
    adjuster's reply becomes this node's output.
    """
    if isinstance(node_input, dict) and "error" in node_input:
        note = f"Your previous reply was rejected ({node_input['error']}).\n\n"
    else:
        ctx.state[_BRIEF_KEY] = str(node_input or "").strip()
        note = ""
    brief = ctx.state.get(_BRIEF_KEY, "")
    claim = ctx.state[_CLAIM_KEY]
    result = ctx.state[_GATE_KEY]
    # No response_schema: an invalid reply must reach check_adjuster, which
    # asks again, instead of failing the run. The schema travels in the
    # payload for UIs that render a form.
    yield RequestInput(
        message=(
            f"{note}{brief}\n\n---\nAdjuster decision needed for"
            f" {claim['claim_id']} ({result.get('adjuster_type', 'desk')}"
            ' adjuster). Reply with JSON, for example `{"decision":'
            ' "approve", "payout": 600, "notes": "...", "adjuster_id":'
            ' "..."}`, where `decision` is one of approve, deny, refer_siu'
            " or request_info."
        ),
        payload={
            "claim_id": claim["claim_id"],
            "route_reasons": result["reasons"],
            "claimed_amount": claim["fnol"]["claimed_amount"],
            "response_schema": AdjusterDecision.model_json_schema(),
        },
    )


def check_adjuster(node_input: Any = None) -> Event:
    """Accepts only an explicit adjuster decision; otherwise asks again."""
    parsed, error = parse_adjuster_response(node_input)
    if parsed is None:
        return Event(
            route=INVALID,
            message=f"Adjuster reply rejected: {error}. Asking again.",
            output={"error": error},
        )
    return Event(
        route=VALID,
        output={
            "decision": parsed.decision,
            "decided_by": "adjuster",
            "payout": parsed.payout if parsed.decision == "approve" else None,
            "notes": parsed.notes,
            "adjuster_id": parsed.adjuster_id,
        },
    )


def build_audit_record(
    claim: dict[str, Any],
    decision: dict[str, Any],
    result: dict[str, Any],
    final: dict[str, Any],
    brief: str | None = None,
) -> dict[str, Any]:
    """The decision record kept for every claim."""
    cfg = config.gate_config(result.get("profile"))
    return {
        "claim_id": claim["claim_id"],
        "recorded_at": datetime.datetime.now(datetime.UTC).isoformat(
            timespec="seconds"
        ),
        "decision_model": decision["model"],
        "decision_error": decision["error"],
        "usage": decision["usage"],
        "gate_profile": cfg.name,
        "answers": {
            key: {
                **answer,
                "p_straight_through": stp_probability(key, answer),
                "threshold": cfg.thresholds[key],
            }
            for key, answer in decision["answers"].items()
        },
        "route": result["route"],
        "adjuster_type": result.get("adjuster_type"),
        "checks": result["checks"],
        "route_reasons": result["reasons"],
        "adjuster_brief": brief,
        "final_decision": final["decision"],
        "decided_by": final["decided_by"],
        "payout": final.get("payout"),
        "payout_band": final.get("payout_band"),
        "notes": final.get("notes", ""),
        "adjuster_id": final.get("adjuster_id"),
    }


def record(ctx: Context, node_input: dict[str, Any]) -> Event:
    """Writes the audit record and reports the outcome."""
    claim = ctx.state[_CLAIM_KEY]
    decision = ctx.state[_DECISION_KEY]
    result = ctx.state[_GATE_KEY]
    brief = ctx.state.get(_BRIEF_KEY) if result["route"] == ADJUSTER else None
    final = dict(node_input)
    audit = build_audit_record(claim, decision, result, final, brief)
    ctx.state[_AUDIT_KEY] = [*ctx.state.get(_AUDIT_KEY, []), audit]
    logger.info("claim decision record: %s", json.dumps(audit))

    lines = [
        f"## {claim['claim_id']}: {_OUTCOMES[final['decision']]}",
        "",
        f"Route **{result['route']}**, final call by **{final['decided_by']}**"
        f" ({audit['gate_profile']} gate profile).",
    ]
    band = final.get("payout_band")
    if band:
        lines.append(
            f"Estimated payout band: {band['low']:,.0f} to {band['high']:,.0f}"
            f" {band['currency']} (claimed amount less the excess)."
        )
    if final.get("payout") is not None:
        lines.append(f"Approved payout: {final['payout']:,.0f}.")
    if final.get("notes"):
        lines.append(f"Notes: {final['notes']}")
    summary = {
        k: v
        for k, v in audit.items()
        if k not in {"checks", "adjuster_brief", "answers"}
    }
    summary["answers"] = {
        k: {
            "value": a["value"],
            "confidence": round(a["confidence"], 3),
            "threshold": a["threshold"],
        }
        for k, a in audit["answers"].items()
    }
    lines += ["", "Audit record:", "", "```json", json.dumps(summary, indent=1)]
    lines.append("```")
    return Event(message="\n".join(lines), output=audit)


# ---------------------------------------------------------------------------
# LLM node
# ---------------------------------------------------------------------------

BRIEF_INSTRUCTION = """\
You draft a brief for a human motor insurance adjuster. The input has the
policy wording (PDF), the damage photo, and a JSON record with the claim, the
reasons the confidence gate did not approve it automatically, the decision
model's answers (probabilities and confidence per question), the gate
threshold for each question and the questions below their threshold.

Write at most 220 words of Markdown under the heading "### Adjuster brief":
1. One sentence on the claim.
2. "Why it needs you": each gate reason in plain words.
3. "Evidence": for each answer below its threshold, cite the policy clause
   by its number (for example S3, E1, G1), describe what the photo shows,
   and give the probability and confidence from the input.
4. "Suggested next step": one or two concrete actions.

Quote probabilities as given, rounded to two decimals. Do not decide the
claim: the adjuster does. If `decision_error` is set, say the decision model
was unavailable and work from the evidence alone.
"""


def _model() -> Gemini:
    return Gemini(
        model=os.getenv("MODEL_NAME") or DEFAULT_MODEL,
        retry_options=types.HttpRetryOptions(attempts=3),
    )


def create_brief_agent() -> Agent:
    """The only generative step: a brief for the human adjuster."""
    return Agent(
        name="adjuster_brief",
        model=_model(),
        mode="single_turn",
        include_contents="none",
        description="Drafts the adjuster brief for an escalated claim.",
        instruction=BRIEF_INSTRUCTION,
        before_model_callback=attach_evidence,
        # The brief summarizes evidence the decision model already scored;
        # low thinking keeps it fast and cheap.
        generate_content_config=types.GenerateContentConfig(
            thinking_config=types.ThinkingConfig(
                thinking_level=types.ThinkingLevel.LOW
            )
        ),
    )


def create_workflow(brief_agent: BaseNode | None = None) -> Workflow:
    """Builds the triage graph.

    Args:
        brief_agent: Node named "adjuster_brief". Defaults to the Gemini
            agent; tests pass a stub.
    """
    brief = brief_agent or create_brief_agent()
    return Workflow(
        name="claims_triage_decisions",
        description=(
            "Triages motor insurance claims with the Vertex AI Decisions API:"
            " calibrated answers, deterministic confidence gates, and"
            " straight-through processing or escalation to a human adjuster"
            " or the special investigations unit."
        ),
        edges=[
            ("START", load_claim, {FOUND: decide, HELP: list_claims}),
            (decide, gate),
            (
                gate,
                {
                    STRAIGHT_THROUGH: straight_through,
                    ADJUSTER: brief,
                    SIU: siu_referral,
                },
            ),
            (brief, request_adjuster, check_adjuster),
            (check_adjuster, {VALID: record, INVALID: request_adjuster}),
            (straight_through, record),
            (siu_referral, record),
        ],
    )


root_agent = create_workflow()

app = App(root_agent=root_agent, name="app")
