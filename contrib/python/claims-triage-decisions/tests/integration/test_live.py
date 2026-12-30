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
"""Live tests against Vertex AI: the Decisions API and the full workflow.

Run locally with Application Default Credentials and GOOGLE_CLOUD_PROJECT:

    uv run pytest tests/integration/test_live.py -s
"""

import asyncio

from google.adk.apps import App
from google.adk.runners import InMemoryRunner
from google.genai import types

from app import claims, config, decisions
from app.agent import create_workflow

REQUEST_INPUT = "adk_request_input"


def test_decisions_api_answers_every_question() -> None:
    claim = claims.get_claim("CLM-001")
    response = decisions.call_decisions(
        decisions.build_request(claims.decision_input(claim))
    )
    answers = decisions.normalize_answers(response)
    assert set(answers) == set(config.ALL_QUESTIONS)
    usage = decisions.usage_summary(response)
    assert usage["output_tokens"] == 0
    assert usage["input_tokens_by_modality"].get("image", 0) > 0
    for key in config.YES_NO_QUESTIONS:
        assert 0.0 <= answers[key]["value"] <= 1.0
    probs = answers["route"]["probabilities"]
    assert abs(sum(probs.values()) - 1.0) < 0.01


async def _send(runner: InMemoryRunner, session_id: str, part: types.Part):
    message = types.Content(role="user", parts=[part])
    return [
        e
        async for e in runner.run_async(
            user_id="u", session_id=session_id, new_message=message
        )
    ]


def _texts(events: list) -> list[str]:
    return [
        p.text
        for e in events
        if e.content
        for p in e.content.parts or []
        if p.text
    ]


def _request_input(events: list) -> types.FunctionCall | None:
    calls = [
        p.function_call
        for e in events
        if e.content
        for p in e.content.parts or []
        if p.function_call and p.function_call.name == REQUEST_INPUT
    ]
    return calls[-1] if calls else None


def test_workflow_three_routes_live() -> None:
    """Straight-through, adjuster escalation with RequestInput, and SIU."""

    async def go() -> None:
        runner = InMemoryRunner(
            app=App(root_agent=create_workflow(), name="app")
        )

        async def new_session() -> str:
            session = await runner.session_service.create_session(
                app_name="app", user_id="u"
            )
            return session.id

        sid = await new_session()
        events = await _send(runner, sid, types.Part(text="Triage CLM-001"))
        assert any("## CLM-001: approved" in t for t in _texts(events))

        sid = await new_session()
        events = await _send(runner, sid, types.Part(text="Triage CLM-010"))
        call = _request_input(events)
        assert call is not None, _texts(events)
        assert "### Adjuster brief" in call.args["message"]
        events = await _send(
            runner,
            sid,
            types.Part(
                function_response=types.FunctionResponse(
                    id=call.id,
                    name=REQUEST_INPUT,
                    response={"decision": "deny", "notes": "E1 racing."},
                )
            ),
        )
        assert any("## CLM-010: denied" in t for t in _texts(events))

        sid = await new_session()
        events = await _send(runner, sid, types.Part(text="Triage CLM-017"))
        assert any(
            "## CLM-017: referred to the special investigations unit" in t
            for t in _texts(events)
        )

    asyncio.run(go())
