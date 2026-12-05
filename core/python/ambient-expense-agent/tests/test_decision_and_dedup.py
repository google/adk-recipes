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

"""Unit tests for approval decision parsing and Pub/Sub deduplication."""

import asyncio
import base64
import json
from collections.abc import AsyncGenerator, AsyncIterator, Iterator
from typing import Any, cast

import httpx
import pytest
import pytest_asyncio
from google.adk import Context
from google.adk.models.base_llm import BaseLlm
from google.adk.models.google_llm import Gemini
from google.adk.models.llm_request import LlmRequest
from google.adk.models.llm_response import LlmResponse
from google.genai import types

from expense_agent.agent import process_decision
from expense_agent.fast_api_app import (
    _message_deduplicator,
    _MessageDeduplicator,
)
from expense_agent.fast_api_app import (
    app as backend_app,
)


class _StubContext:
    """Minimal Context stand-in exposing only ``state``."""

    def __init__(self, expense: dict[str, Any]) -> None:
        self.state: dict[str, Any] = {"expense_data": expense}


_TEST_EXPENSE: dict[str, Any] = {
    "amount": 250.0,
    "submitter": "alice@company.com",
    "category": "travel",
    "description": "Flight to NYC for client meeting",
    "date": "2026-04-10",
}


_TEST_SUB = "dedup-test-sub"
_TEST_SUB_FULL = f"projects/test-proj/subscriptions/{_TEST_SUB}"


def _pubsub_payload(
    expense: dict[str, Any],
    *,
    message_id: str | None = None,
    subscription: str = _TEST_SUB_FULL,
) -> dict[str, Any]:
    encoded = base64.b64encode(json.dumps(expense).encode()).decode()
    message: dict[str, Any] = {
        "data": encoded,
        "attributes": {"source": "unit-test"},
    }
    if message_id is not None:
        message["messageId"] = message_id
    return {"message": message, "subscription": subscription}


def _parse_json_logs(stdout: str) -> list[dict[str, Any]]:
    logs: list[dict[str, Any]] = []
    for line in stdout.splitlines():
        try:
            parsed = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(parsed, dict):
            logs.append(parsed)
    return logs


def _find_pending_interrupt_id(session: dict[str, Any]) -> str | None:
    """Return the unanswered adk_request_input interrupt ID for a session."""
    interrupt_id: str | None = None
    responded = False
    for event in session.get("events", []):
        content = event.get("content") or {}
        for part in content.get("parts") or []:
            fc = part.get("functionCall")
            if fc and fc.get("name") == "adk_request_input":
                interrupt_id = str(fc.get("id", ""))
            fr = part.get("functionResponse")
            if fr and fr.get("name") == "adk_request_input":
                responded = True
    if not interrupt_id or responded:
        return None
    return interrupt_id


@pytest.fixture(autouse=True)
def _clear_deduplicator() -> Iterator[None]:
    """Ensure every test starts and ends with an empty deduplication cache."""
    _message_deduplicator.clear()
    yield
    _message_deduplicator.clear()


@pytest_asyncio.fixture
async def backend() -> AsyncIterator[httpx.AsyncClient]:
    """ASGI client for the backend trigger server."""
    transport = httpx.ASGITransport(app=backend_app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://backend"
    ) as client:
        yield client


@pytest.mark.parametrize(
    "reply",
    [
        "approve",
        "Approve",
        "  APPROVE!  ",
        "approve.",
        {"decision": "approve"},
        {"decision": " APPROVE! "},
    ],
)
def test_process_decision_accepts_explicit_approve(
    reply: Any, capsys: pytest.CaptureFixture[str]
) -> None:
    """Only explicit approve decisions approve the expense."""
    ctx = cast(Context, _StubContext(_TEST_EXPENSE))
    event = process_decision(reply, ctx)
    assert isinstance(event.output, dict)
    assert event.output["status"] == "approved"
    assert "reimbursement" in event.output["message"]

    logs = _parse_json_logs(capsys.readouterr().out)
    assert len(logs) == 1
    assert logs[0] == {
        "severity": "INFO",
        "message": "Expense approved by manager",
        "decision": "approved",
    }


@pytest.mark.parametrize(
    "reply",
    [
        "reject",
        "Reject.",
        "  REJECT! ",
        {"decision": "reject"},
        {"decision": " REJECT "},
    ],
)
def test_process_decision_accepts_explicit_reject(
    reply: Any, capsys: pytest.CaptureFixture[str]
) -> None:
    """Explicit reject decisions log manager rejection."""
    ctx = cast(Context, _StubContext(_TEST_EXPENSE))
    event = process_decision(reply, ctx)
    assert isinstance(event.output, dict)
    assert event.output["status"] == "rejected"
    assert "resubmit" in event.output["message"]

    logs = _parse_json_logs(capsys.readouterr().out)
    assert len(logs) == 1
    assert logs[0] == {
        "severity": "WARNING",
        "message": "Expense rejected by manager",
        "decision": "rejected",
    }


@pytest.mark.parametrize(
    "reply",
    [
        "Please do not approve this",
        "disapprove",
        "approve? no",
        "approve?",
        "I cannot approve a $250 flight",
        "yes",
        "",
        "   ",
        {"decision": "do not approve"},
        {},
        {"decision": None},
        {"decision": 123},
        None,
        42,
    ],
)
def test_process_decision_rejects_ambiguous_or_negative_text(
    reply: Any, capsys: pytest.CaptureFixture[str]
) -> None:
    """Ambiguous, negative, or non-string replies never approve."""
    ctx = cast(Context, _StubContext(_TEST_EXPENSE))
    event = process_decision(reply, ctx)
    assert isinstance(event.output, dict)
    assert event.output["status"] == "rejected"
    assert "reimbursement" not in event.output["message"]
    assert "not recognized" in event.output["message"]

    logs = _parse_json_logs(capsys.readouterr().out)
    assert len(logs) == 1
    assert logs[0]["severity"] == "WARNING"
    assert logs[0]["decision"] == "rejected"
    assert logs[0]["message"] == "Expense rejected: decision not recognized"
    assert logs[0]["raw_decision"] == str(reply)[:200]


@pytest.mark.asyncio
async def test_hitl_free_text_refusal_end_to_end(
    backend: httpx.AsyncClient, capsys: pytest.CaptureFixture[str]
) -> None:
    """Resuming RequestInput with free-text refusal does not approve."""
    before_ids = {
        s["id"]
        for s in (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    }

    resp = await backend.post(
        "/apps/expense_agent/trigger/pubsub",
        json=_pubsub_payload(_TEST_EXPENSE, message_id="msg-hitl-refusal"),
    )
    assert resp.status_code == 200

    sessions = (
        await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
    ).json()
    new_sessions = [s for s in sessions if s["id"] not in before_ids]
    assert len(new_sessions) == 1

    session_id = new_sessions[0]["id"]
    full_session = (
        await backend.get(
            f"/apps/expense_agent/users/{_TEST_SUB}/sessions/{session_id}"
        )
    ).json()
    interrupt_id = _find_pending_interrupt_id(full_session)
    assert interrupt_id is not None

    capsys.readouterr()
    resume_body = {
        "appName": "expense_agent",
        "userId": _TEST_SUB,
        "sessionId": session_id,
        "newMessage": {
            "role": "user",
            "parts": [
                {
                    "functionResponse": {
                        "id": interrupt_id,
                        "name": "adk_request_input",
                        "response": {"result": "Please do not approve this"},
                    }
                }
            ],
        },
    }
    resume_resp = await backend.post("/run", json=resume_body)
    assert resume_resp.status_code == 200
    events = resume_resp.json()
    last_event = events[-1]
    assert last_event["output"]["status"] == "rejected"
    assert "reimbursement" not in last_event["output"]["message"]
    assert "not recognized" in last_event["output"]["message"]

    logs = _parse_json_logs(capsys.readouterr().out)
    assert any(
        entry.get("message") == "Expense rejected: decision not recognized"
        for entry in logs
    )


def test_message_deduplicator_lifecycle_and_eviction() -> None:
    """Deduplicator tracks in-flight, completed, retries, and LRU eviction."""
    dedup = _MessageDeduplicator(max_size=2)
    k1 = ("/apps/expense_agent/trigger/pubsub", "test-sub", "m-1")
    k2 = ("/apps/expense_agent/trigger/pubsub", "test-sub", "m-2")
    k3 = ("/apps/expense_agent/trigger/pubsub", "test-sub", "m-3")

    assert dedup.try_acquire(k1) == "acquired"
    assert dedup.try_acquire(k1) == "in_flight"
    dedup.release(k1)
    assert dedup.try_acquire(k1) == "acquired"
    dedup.mark_processed(k1)
    assert dedup.try_acquire(k1) == "processed"

    assert dedup.try_acquire(k2) == "acquired"
    dedup.mark_processed(k2)
    # Touch k1 so k2 becomes the least-recently-used entry.
    assert dedup.try_acquire(k1) == "processed"

    assert dedup.try_acquire(k3) == "acquired"
    dedup.mark_processed(k3)

    assert dedup.try_acquire(k1) == "processed"
    assert dedup.try_acquire(k3) == "processed"
    assert dedup.try_acquire(k2) == "acquired"

    with pytest.raises(ValueError, match="max_size"):
        _MessageDeduplicator(max_size=0)


@pytest.mark.asyncio
async def test_pubsub_redelivery_auto_approve_is_deduplicated(
    backend: httpx.AsyncClient, capsys: pytest.CaptureFixture[str]
) -> None:
    """Redelivering the same Pub/Sub messageId does not re-run the workflow."""
    before = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    payload = _pubsub_payload(
        {
            "amount": 45.0,
            "submitter": "bob@company.com",
            "category": "meals",
            "description": "Team lunch",
            "date": "2026-04-12",
        },
        message_id="msg-auto-45",
    )

    capsys.readouterr()
    first = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    second = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )

    assert first.status_code == 200
    assert first.json()["status"] == "success"
    assert second.status_code == 200
    assert second.json()["status"] == "success"
    assert second.json().get("detail") == "duplicate delivery ignored"

    logs = _parse_json_logs(capsys.readouterr().out)
    approved_logs = [
        entry for entry in logs if entry.get("decision") == "approved"
    ]
    assert len(approved_logs) == 1

    after = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    assert after - before == 1


@pytest.mark.asyncio
async def test_pubsub_redelivery_review_deduplicated_across_sub_formats(
    backend: httpx.AsyncClient,
) -> None:
    """High-value redeliveries do not create duplicate pending approvals."""
    before = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    expense = {
        "amount": 900.0,
        "submitter": "carol@company.com",
        "category": "equipment",
        "description": "Laptop",
        "date": "2026-04-13",
    }

    first = await backend.post(
        "/apps/expense_agent/trigger/pubsub",
        json=_pubsub_payload(
            expense,
            message_id="msg-review-900",
            subscription=_TEST_SUB_FULL,
        ),
    )
    second = await backend.post(
        "/apps/expense_agent/trigger/pubsub",
        json=_pubsub_payload(
            expense,
            message_id="msg-review-900",
            subscription=_TEST_SUB,
        ),
    )

    assert first.status_code == 200
    assert second.status_code == 200
    assert second.json().get("detail") == "duplicate delivery ignored"

    after = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    assert after - before == 1


@pytest.mark.asyncio
async def test_pubsub_redelivery_retries_after_failure(
    backend: httpx.AsyncClient, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A failed delivery releases its messageId so Pub/Sub retries succeed."""
    calls = 0

    async def _fail_once(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        nonlocal calls
        calls += 1
        if calls == 1:
            raise RuntimeError("transient downstream error")
        yield LlmResponse(
            content=types.Content(
                role="model",
                parts=[types.Part(text="Review complete.")],
            ),
            partial=False,
            turn_complete=True,
        )

    monkeypatch.setattr(Gemini, "generate_content_async", _fail_once)
    monkeypatch.setattr(BaseLlm, "generate_content_async", _fail_once)

    payload = _pubsub_payload(
        {
            "amount": 300.0,
            "submitter": "dana@company.com",
            "category": "travel",
            "description": "Hotel stay",
            "date": "2026-04-14",
        },
        message_id="msg-retry-300",
    )

    failed = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    assert failed.status_code == 500

    retried = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    assert retried.status_code == 200
    assert retried.json() == {"status": "success"}

    duplicate = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    assert duplicate.status_code == 200
    assert duplicate.json().get("detail") == "duplicate delivery ignored"
    assert calls == 2


@pytest.mark.asyncio
async def test_pubsub_concurrent_in_flight_duplicate_returns_409(
    backend: httpx.AsyncClient, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Concurrent duplicates while a message is in flight receive HTTP 409."""
    entered = asyncio.Event()
    proceed = asyncio.Event()

    async def _slow_llm(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        entered.set()
        await proceed.wait()
        yield LlmResponse(
            content=types.Content(
                role="model",
                parts=[types.Part(text="Review complete.")],
            ),
            partial=False,
            turn_complete=True,
        )

    monkeypatch.setattr(Gemini, "generate_content_async", _slow_llm)
    monkeypatch.setattr(BaseLlm, "generate_content_async", _slow_llm)

    before = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    payload = _pubsub_payload(
        {
            "amount": 400.0,
            "submitter": "erin@company.com",
            "category": "equipment",
            "description": "Monitor",
            "date": "2026-04-15",
        },
        message_id="msg-inflight-400",
    )

    first_task = asyncio.create_task(
        backend.post("/apps/expense_agent/trigger/pubsub", json=payload)
    )
    await entered.wait()

    concurrent = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    assert concurrent.status_code == 409
    assert concurrent.json()["status"] == "error"

    proceed.set()
    first = await first_task
    assert first.status_code == 200
    assert first.json() == {"status": "success"}

    after_done = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    assert after_done.status_code == 200
    assert after_done.json().get("detail") == "duplicate delivery ignored"

    after = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    assert after - before == 1


@pytest.mark.asyncio
async def test_pubsub_messages_without_message_id_are_not_deduplicated(
    backend: httpx.AsyncClient,
) -> None:
    """Local requests omitting messageId still execute each time."""
    before = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    payload = _pubsub_payload(
        {
            "amount": 35.0,
            "submitter": "frank@company.com",
            "category": "supplies",
            "description": "Notebooks",
            "date": "2026-04-16",
        },
        message_id=None,
    )

    first = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    second = await backend.post(
        "/apps/expense_agent/trigger/pubsub", json=payload
    )
    assert first.status_code == 200
    assert second.status_code == 200

    after = len(
        (
            await backend.get(f"/apps/expense_agent/users/{_TEST_SUB}/sessions")
        ).json()
    )
    assert after - before == 2


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "raw_body",
    [
        b"not-json",
        b"[]",
        b'{"subscription": null, "message": "not-a-dict"}',
    ],
)
async def test_pubsub_middleware_handles_malformed_body_safely(
    backend: httpx.AsyncClient, raw_body: bytes
) -> None:
    """Malformed request bodies fall through to FastAPI validation cleanly."""
    resp = await backend.post(
        "/apps/expense_agent/trigger/pubsub",
        content=raw_body,
        headers={"Content-Type": "application/json"},
    )
    assert resp.status_code == 422
