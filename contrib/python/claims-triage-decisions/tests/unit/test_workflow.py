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
"""End-to-end workflow tests with recorded decisions and a stub brief node.

No network: the Decisions API is replayed from tests/data and the Gemini
adjuster brief is replaced by a function node.
"""

import asyncio
import json
from types import SimpleNamespace
from typing import Any

import pytest
from google.adk import Workflow
from google.adk.apps import App
from google.adk.models import LlmRequest
from google.adk.runners import InMemoryRunner
from google.adk.workflow import FunctionNode
from google.genai import types

from app import claims, decisions
from app.agent import (
    FOUND,
    HELP,
    INVALID,
    VALID,
    attach_evidence,
    create_workflow,
)
from app.gate import ADJUSTER, SIU, STRAIGHT_THROUGH

REQUEST_INPUT = "adk_request_input"


def _stub_workflow(seen: list[Any]) -> Workflow:
    def adjuster_brief(node_input: dict) -> str:
        seen.append(node_input)
        return "### Adjuster brief\nStub brief."

    return create_workflow(
        brief_agent=FunctionNode(func=adjuster_brief, name="adjuster_brief")
    )


class _Session:
    def __init__(self, workflow: Workflow) -> None:
        self.runner = InMemoryRunner(app=App(root_agent=workflow, name="app"))
        self.session_id = ""

    async def send(self, part: types.Part) -> list:
        if not self.session_id:
            session = await self.runner.session_service.create_session(
                app_name="app", user_id="u"
            )
            self.session_id = session.id
        message = types.Content(role="user", parts=[part])
        return [
            e
            async for e in self.runner.run_async(
                user_id="u", session_id=self.session_id, new_message=message
            )
        ]

    async def state(self) -> dict:
        session = await self.runner.session_service.get_session(
            app_name="app", user_id="u", session_id=self.session_id
        )
        assert session is not None
        return dict(session.state)


def _routes(events: list) -> list[str]:
    return [e.actions.route for e in events if e.actions.route]


def _request_input_call(events: list) -> types.FunctionCall | None:
    calls = [
        part.function_call
        for event in events
        for part in ((event.content.parts if event.content else None) or [])
        if part.function_call and part.function_call.name == REQUEST_INPUT
    ]
    return calls[-1] if calls else None


def _run(workflow: Workflow, *parts: types.Part) -> tuple[list[list], dict]:
    async def go() -> tuple[list[list], dict]:
        session = _Session(workflow)
        turns = [await session.send(part) for part in parts]
        return turns, await session.state()

    return asyncio.run(go())


def _text(value: str) -> types.Part:
    return types.Part(text=value)


def _reply(call: types.FunctionCall, response: dict) -> types.Part:
    return types.Part(
        function_response=types.FunctionResponse(
            id=call.id, name=REQUEST_INPUT, response=response
        )
    )


def test_clear_claim_is_paid_straight_through(replay_decisions) -> None:
    seen: list = []
    (events,), state = _run(_stub_workflow(seen), _text("Triage CLM-001"))
    assert _routes(events) == [FOUND, STRAIGHT_THROUGH]
    assert seen == []  # no brief, no human
    audit = state["triage_audit_log"][-1]
    assert audit["final_decision"] == "approve"
    assert audit["decided_by"] == "rule"
    assert audit["payout_band"]["high"] == 390.0
    assert audit["answers"]["covered"]["threshold"] == 0.8
    assert "probabilities" in audit["answers"]["route"]
    assert events[-1].output["claim_id"] == "CLM-001"


def test_one_multimodal_decisions_call_without_labels(replay_decisions) -> None:
    _run(_stub_workflow([]), _text("please look at clm 7"))
    assert len(replay_decisions) == 1
    body = replay_decisions[0]
    assert body["model"] == "gemini-decision-2"
    assert [p["type"] for p in body["input"]] == [
        "text",
        "document",
        "image",
        "text",
    ]
    assert body["input"][1]["mime_type"] == "application/pdf"
    assert set(body["questions"]) == set(decisions.QUESTIONS)
    record = json.loads(body["input"][-1]["text"])
    assert record["claim_id"] == "CLM-007"
    # Eval labels never reach the model.
    sent = json.dumps(body["input"][-1])
    for field in ("expected_route", "labels", "scenario"):
        assert field not in sent


def test_fraud_claim_is_referred_to_siu(replay_decisions) -> None:
    (events,), state = _run(_stub_workflow([]), _text("CLM-017"))
    assert _routes(events) == [FOUND, SIU]
    audit = state["triage_audit_log"][-1]
    assert audit["final_decision"] == "refer_siu"
    assert audit["decided_by"] == "rule"
    assert "fraud" in audit["notes"]


def test_escalated_claim_waits_for_the_adjuster(replay_decisions) -> None:
    seen: list = []
    workflow = _stub_workflow(seen)

    async def go() -> None:
        session = _Session(workflow)
        events = await session.send(_text("Triage CLM-013"))
        assert _routes(events) == [FOUND, ADJUSTER]
        brief_input = seen[0]
        assert brief_input["claim"]["claim_id"] == "CLM-013"
        assert "within_reporting_window" in brief_input["below_threshold"]
        call = _request_input_call(events)
        assert call is not None
        assert "Stub brief." in call.args["message"]
        assert call.args["payload"]["claim_id"] == "CLM-013"
        assert (
            "decision" in call.args["payload"]["response_schema"]["properties"]
        )
        state = await session.state()
        assert "triage_audit_log" not in state  # paused, nothing recorded

        events = await session.send(
            _reply(
                call,
                {
                    "decision": "deny",
                    "notes": "Reported 85 days late (G1).",
                    "adjuster_id": "adj-42",
                },
            )
        )
        assert _routes(events) == [VALID]
        audit = (await session.state())["triage_audit_log"][-1]
        assert audit["final_decision"] == "deny"
        assert audit["decided_by"] == "adjuster"
        assert audit["adjuster_id"] == "adj-42"
        assert audit["adjuster_brief"].startswith("### Adjuster brief")

    asyncio.run(go())


def test_do_not_approve_is_rejected_and_asked_again(replay_decisions) -> None:
    async def go() -> tuple[dict, list]:
        session = _Session(_stub_workflow([]))
        events = await session.send(_text("Triage CLM-019"))
        first = _request_input_call(events)
        assert first is not None
        events = await session.send(_reply(first, {"result": "do not approve"}))
        assert _routes(events) == [INVALID]
        second = _request_input_call(events)
        assert second is not None
        assert "previous reply was rejected" in second.args["message"]
        state = await session.state()
        assert "triage_audit_log" not in state  # still waiting
        events = await session.send(
            _reply(second, {"result": '{"decision": "deny"}'})
        )
        return (await session.state())["triage_audit_log"], _routes(events)

    log, routes = asyncio.run(go())
    assert routes == [VALID]
    assert len(log) == 1
    assert log[0]["adjuster_type"] == "field"
    assert log[0]["final_decision"] == "deny"
    assert log[0]["payout"] is None


def test_brief_model_request_gets_the_policy_and_photo() -> None:
    request = LlmRequest(
        contents=[types.Content(role="user", parts=[types.Part(text="{}")])]
    )
    context = SimpleNamespace(
        state={"triage_claim": claims.get_claim("CLM-013")}
    )
    assert attach_evidence(context, request) is None
    parts = request.contents[-1].parts
    assert [p.inline_data.mime_type for p in parts[:2]] == [
        "application/pdf",
        "image/jpeg",
    ]
    assert parts[2].text == "{}"


def test_decision_model_outage_escalates(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def outage(body: dict, timeout: float = 120) -> dict:
        raise decisions.DecisionsError("Decisions API call failed (HTTP 503)")

    monkeypatch.setattr(decisions, "call_decisions", outage)
    seen: list = []
    (events,), state = _run(_stub_workflow(seen), _text("Triage CLM-001"))
    assert _routes(events) == [FOUND, ADJUSTER]
    assert len(seen) == 1  # the generative brief still runs
    assert seen[0]["decision_error"]
    assert state["triage_gate"]["reasons"][0].startswith(
        "decision model unavailable"
    )


def test_unknown_message_lists_the_claims(replay_decisions) -> None:
    (events,), _ = _run(_stub_workflow([]), _text("hello"))
    assert _routes(events) == [HELP]
    assert "CLM-020" in events[-1].output
    assert replay_decisions == []
