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

"""Hermetic tests for the `/a2a/...` proxy and its SSE relay.

Drives the FastAPI app in-process with `httpx.ASGITransport`, the same seam
`tests/test_ui_investigations.py` uses -- no socket and no real engine. The
proxy's own outbound call is stubbed at `app._forward`, which exists as a
separate function for exactly this reason: `httpx.AsyncClient` is also how the
ASGI test client below talks to the app under test, so patching that name
globally would stub both sides of one test.
"""

from __future__ import annotations

import asyncio
import json
import logging
from typing import Any, ClassVar

import httpx
import pytest
from routers.chat import is_final_frame, is_streaming_send, stream_a2a
from routers.runtime import NOT_DEPLOYED

# The UI is not a package -- it is flattened to the image root -- so `app` is
# a top-level module. `pythonpath` in pyproject.toml puts both roots in place.
import app as ui_app

_ENGINE_ID = "projects/123/locations/us-east1/reasoningEngines/456"
_ENGINE_API = f"https://us-east1-aiplatform.googleapis.com/reasoningEngines/v1/{_ENGINE_ID}/api"


@pytest.fixture(autouse=True)
def _fresh_backend_choice() -> Any:
    """`app._create_default_backend_client` is cached for the process, which is right in production
    and wrong here: each test picks its own backend through the environment."""
    ui_app._create_default_backend_client.cache_clear()
    yield
    ui_app._create_default_backend_client.cache_clear()


class _FakeUpstreamResponse:
    def __init__(
        self, status_code: int, content: bytes, content_type: str
    ) -> None:
        self.status_code = status_code
        self.content = content
        self.headers = {"content-type": content_type}

    def json(self) -> Any:
        return json.loads(self.content)


class _CallRecorder:
    """Records every call to the stubbed `_forward`; returns a canned reply."""

    def __init__(self, response: _FakeUpstreamResponse) -> None:
        self.response = response
        self.calls: list[dict[str, Any]] = []

    async def __call__(
        self, method: str, url: str, **kwargs: Any
    ) -> _FakeUpstreamResponse:
        self.calls.append({"method": method, "url": url, **kwargs})
        return self.response


def _inject_upstream(
    monkeypatch: pytest.MonkeyPatch, response: _FakeUpstreamResponse
) -> _CallRecorder:
    fake = _CallRecorder(response)
    monkeypatch.setattr(ui_app, "_forward", fake)
    return fake


def _use_engine(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("AGENT_ADK_BASE_URL", raising=False)
    monkeypatch.delenv("AQA_BACKEND", raising=False)
    monkeypatch.setenv("AGENT_ENGINE_RESOURCE_ID", _ENGINE_ID)
    monkeypatch.setattr(ui_app, "get_adc_token", lambda: "fake-token")


async def _request(method: str, path: str, **kwargs: Any) -> httpx.Response:
    transport = httpx.ASGITransport(app=ui_app.app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://test"
    ) as client:
        return await client.request(method, path, **kwargs)


# --- routing and auth ------------------------------------------------------ #


def test_the_local_adk_backend_is_forwarded_without_a_token(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The local-dev path: no ADC, plain forward."""
    monkeypatch.setenv("AGENT_ADK_BASE_URL", "http://127.0.0.1:8801")
    monkeypatch.delenv("AGENT_ENGINE_RESOURCE_ID", raising=False)
    fake = _inject_upstream(
        monkeypatch,
        _FakeUpstreamResponse(200, b'{"ok": true}', "application/json"),
    )

    resp = asyncio.run(
        _request("POST", "/a2a/aqa_chat", content=b'{"method": "message/send"}')
    )

    assert resp.status_code == 200
    assert resp.json() == {"ok": True}
    assert fake.calls[0]["url"] == "http://127.0.0.1:8801/a2a/aqa_chat"
    assert "authorization" not in fake.calls[0]["headers"]


def test_the_deployed_engine_gets_an_adc_bearer_token(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The browser holds no ADC, so this hop has to attach one -- against the
    same container passthrough the command routes already use."""
    _use_engine(monkeypatch)
    fake = _inject_upstream(
        monkeypatch, _FakeUpstreamResponse(200, b"{}", "application/json")
    )

    resp = asyncio.run(
        _request("GET", "/a2a/aqa_chat/.well-known/agent-card.json")
    )

    assert resp.status_code == 200
    call = fake.calls[0]
    assert (
        call["url"] == f"{_ENGINE_API}/a2a/aqa_chat/.well-known/agent-card.json"
    )
    assert call["headers"]["authorization"] == "Bearer fake-token"


def test_the_upstream_is_whatever_client_from_env_resolved(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The proxy asks the shared client which backend is live instead of
    re-reading the environment, so the chat transport and the command-route
    transport cannot disagree. `AGENT_ENGINE_URL` alone is the case that
    catches a reimplementation: `build_client_from_env` honours it and a
    resource-id-only reading does not."""
    monkeypatch.delenv("AGENT_ADK_BASE_URL", raising=False)
    monkeypatch.delenv("AGENT_ENGINE_RESOURCE_ID", raising=False)
    monkeypatch.delenv("AQA_BACKEND", raising=False)
    monkeypatch.setenv(
        "AGENT_ENGINE_URL",
        f"https://us-east1-aiplatform.googleapis.com/v1/{_ENGINE_ID}",
    )
    monkeypatch.setattr(ui_app, "get_adc_token", lambda: "fake-token")
    fake = _inject_upstream(
        monkeypatch, _FakeUpstreamResponse(200, b"{}", "application/json")
    )

    resp = asyncio.run(
        _request("POST", "/a2a", content=b'{"method": "message/send"}')
    )

    assert resp.status_code == 200
    assert fake.calls[0]["url"] == f"{_ENGINE_API}/a2a/aqa_chat"


def test_no_configured_backend_is_a_503_that_says_why(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    for name in (
        "AGENT_ADK_BASE_URL",
        "AGENT_ENGINE_RESOURCE_ID",
        "AGENT_ENGINE_URL",
        "AQA_BACKEND",
    ):
        monkeypatch.delenv(name, raising=False)

    resp = asyncio.run(
        _request("GET", "/a2a/aqa_chat/.well-known/agent-card.json")
    )

    assert resp.status_code == 503
    assert "AGENT_ENGINE_RESOURCE_ID" in resp.json()["error"]


def test_the_root_aliases_reach_the_chat_agent(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The dashboard's client hardcodes `/a2a` and the well-known root, so both
    have to resolve to the chat agent without the browser naming it."""
    _use_engine(monkeypatch)
    fake = _inject_upstream(
        monkeypatch, _FakeUpstreamResponse(200, b"{}", "application/json")
    )

    asyncio.run(_request("POST", "/a2a", content=b'{"method": "message/send"}'))
    asyncio.run(_request("GET", "/.well-known/agent-card.json"))

    assert fake.calls[0]["url"] == f"{_ENGINE_API}/a2a/aqa_chat"
    assert fake.calls[1]["url"] == (
        f"{_ENGINE_API}/a2a/aqa_chat/.well-known/agent-card.json"
    )


# --- the agent card -------------------------------------------------------- #


def test_the_card_is_rewritten_to_point_back_at_this_proxy(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """An A2A client builds its transport from the card's URLs. Passed through
    unchanged they name an endpoint the browser cannot call, so the card fetch
    succeeds and every call after it goes nowhere."""
    _use_engine(monkeypatch)
    upstream_card = json.dumps(
        {
            "name": "aqa_chat",
            "url": f"{_ENGINE_API}/a2a/aqa_chat",
            "supportedInterfaces": [{"url": f"{_ENGINE_API}/a2a/aqa_chat"}],
        }
    ).encode()
    _inject_upstream(
        monkeypatch,
        _FakeUpstreamResponse(200, upstream_card, "application/json"),
    )

    resp = asyncio.run(_request("GET", "/.well-known/agent-card.json"))

    card = resp.json()
    assert card["url"] == "/a2a/aqa_chat"
    assert card["supportedInterfaces"][0]["url"] == "/a2a/aqa_chat"


def test_a_placeholder_engine_answers_503_rather_than_a_page_the_client_cannot_read(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Terraform creates the engine with a hello-world placeholder image, which
    answers every path with its own page under a 200. Passed through, the card
    fetch succeeds and the browser's A2A client fails on HTML."""
    _use_engine(monkeypatch)
    _inject_upstream(
        monkeypatch,
        _FakeUpstreamResponse(
            200, b"<html>Congratulations</html>", "text/html"
        ),
    )

    resp = asyncio.run(_request("GET", "/.well-known/agent-card.json"))

    assert resp.status_code == 503
    assert resp.json()["error"] == NOT_DEPLOYED


def test_an_empty_success_is_read_the_same_way(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """An engine swapping revisions answers 200 with nothing at all, which is
    no more readable than the placeholder's page."""
    _use_engine(monkeypatch)
    _inject_upstream(
        monkeypatch, _FakeUpstreamResponse(200, b"", "application/json")
    )

    resp = asyncio.run(
        _request("POST", "/a2a", content=b'{"method": "message/send"}')
    )

    assert resp.status_code == 503
    assert resp.json()["error"] == NOT_DEPLOYED


def test_a_card_that_fails_upstream_is_passed_through_unrewritten(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Rewriting a 404 body would dress a failure up as a card."""
    _use_engine(monkeypatch)
    _inject_upstream(
        monkeypatch,
        _FakeUpstreamResponse(404, b'{"error": "no such agent"}', "text/x"),
    )

    resp = asyncio.run(_request("GET", "/.well-known/agent-card.json"))

    assert resp.status_code == 404
    assert resp.json() == {"error": "no such agent"}


# --- which calls stream ---------------------------------------------------- #


def test_streaming_methods_are_relayed_and_others_are_not() -> None:
    """Cancelling a turn needs the task id while the turn is still running, so
    a streaming call must not be buffered into one reply at the end."""
    assert is_streaming_send(b'{"method": "message/stream"}')
    assert is_streaming_send(b'{"method": "SendStreamingMessage"}')
    assert not is_streaming_send(b'{"method": "GetTask"}')
    assert not is_streaming_send(b'{"method": "message/send"}')
    assert not is_streaming_send(b"not json")
    assert not is_streaming_send(b"")


def test_resubscribe_streams_too() -> None:
    """Their version listed only the two send methods, so a resubscribe took
    the buffered branch and arrived as one blob at the end of the turn. It has
    not bitten them because nothing calls resubscribe yet."""
    assert is_streaming_send(b'{"method": "tasks/resubscribe"}')
    assert is_streaming_send(b'{"method": "TaskSubscription"}')


# --- the relay ------------------------------------------------------------- #


def _fake_stream(
    monkeypatch: pytest.MonkeyPatch,
    status: int,
    lines: list[str],
    content_type: str = "text/event-stream",
) -> None:
    """Stubs the upstream streaming client with an in-memory SSE response.

    Args:
        monkeypatch: Pytest monkeypatch fixture.
        status: HTTP status code for the upstream response.
        lines: Lines of the streaming response body.
        content_type: Media type header value.
    """
    streaming = status == 200 and content_type.startswith("text/event-stream")

    class _Upstream:
        status_code = status
        headers: ClassVar[dict[str, str]] = {"content-type": content_type}

        async def __aenter__(self) -> Any:
            return self

        async def __aexit__(self, *_exc: Any) -> bool:
            return False

        async def aread(self) -> bytes:
            return "\n".join(lines).encode()

        async def aiter_lines(self) -> Any:
            if not streaming:
                raise AssertionError(
                    "must not read lines from an unframed response"
                )
            for line in lines:
                yield line

    class _Client:
        async def __aenter__(self) -> Any:
            return self

        async def __aexit__(self, *_exc: Any) -> bool:
            return False

        def stream(self, *_a: Any, **_k: Any) -> Any:
            return _Upstream()

    # `ui_app._create_streaming_client`, not `ui_app.httpx.AsyncClient`: that name is the
    # shared httpx module, which is also how the ASGI client below reaches the
    # app, so patching it there stubs both sides of the test.
    monkeypatch.setattr(ui_app, "_create_streaming_client", _Client)


def _relay(body: bytes = b"{}") -> list[str]:
    async def collect() -> list[str]:
        return [
            chunk.decode()
            async for chunk in stream_a2a(
                ui_app._runtime, "http://up/a2a/x", {}, body
            )
        ]

    return asyncio.run(collect())


def test_a_stream_missing_its_artifacts_is_repaired_before_the_final_frame(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Agent Runtime drops the artifact updates ADK emits during a run, so
    without the repair the browser gets a reply with no tool calls -- and the
    repaired frames have to precede the frame a client may stop reading at."""
    _fake_stream(
        monkeypatch,
        200,
        [
            'data: {"id":1,"result":{"task":{"id":"t9","contextId":"c9"}}}',
            'data: {"id":1,"result":{"statusUpdate":{"final":true,'
            '"status":{"state":"completed"}}}}',
        ],
    )

    async def fake_forward(_m: str, _u: str, **_k: Any) -> Any:
        # Yields to the event loop to simulate asynchronous network forwarding.
        await asyncio.sleep(0)
        return _FakeUpstreamResponse(
            200,
            json.dumps(
                {
                    "result": {
                        "task": {
                            "artifacts": [
                                {"parts": [{"data": {"name": "list_insights"}}]}
                            ]
                        }
                    }
                }
            ).encode(),
            "application/json",
        )

    monkeypatch.setattr(ui_app, "_forward", fake_forward)

    frames = _relay()

    kinds = [
        next(iter(json.loads(f[len("data: ") :])["result"])) for f in frames
    ]
    assert kinds == ["task", "artifactUpdate", "statusUpdate"]
    assert "list_insights" in frames[1]


def test_a_stream_that_carried_its_artifacts_is_left_alone(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Repairing unconditionally would duplicate every tool call."""
    _fake_stream(
        monkeypatch,
        200,
        [
            'data: {"id":1,"result":{"task":{"id":"t1","contextId":"c1"}}}',
            'data: {"id":1,"result":{"artifactUpdate":{"artifact":{"parts":[]}}}}',
            'data: {"id":1,"result":{"statusUpdate":{"final":true}}}',
        ],
    )

    async def must_not_fetch(*_a: Any, **_k: Any) -> Any:
        await asyncio.sleep(0)
        raise AssertionError(
            "a stream that carried artifacts must not be repaired"
        )

    monkeypatch.setattr(ui_app, "_forward", must_not_fetch)

    assert len(_relay()) == 3


def test_a_failed_repair_still_delivers_the_turn(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The text already reached the browser. Letting the GetTask failure
    propagate would discard it along with the withheld final frame."""
    _fake_stream(
        monkeypatch,
        200,
        [
            'data: {"id":1,"result":{"task":{"id":"t9","contextId":"c9"}}}',
            'data: {"id":1,"result":{"statusUpdate":{"final":true}}}',
        ],
    )

    async def boom(*_a: Any, **_k: Any) -> Any:
        await asyncio.sleep(0)
        raise RuntimeError("GetTask exploded")

    monkeypatch.setattr(ui_app, "_forward", boom)

    frames = _relay()

    assert len(frames) == 2
    assert "statusUpdate" in frames[-1]


def test_an_upstream_failure_becomes_one_error_frame_not_silence(
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Iterating a non-200 body for `data:` lines yields nothing, and an empty
    stream renders as a reply that never arrives. The body can hold a traceback
    or the user's message, so the browser gets a fixed sentence and the log
    gets the text only at DEBUG, on one line."""
    _fake_stream(
        monkeypatch,
        500,
        ['{"error":"engine exploded"}', "forged=line"],
        content_type="text/plain",
    )

    with caplog.at_level(logging.DEBUG, logger="routers.chat"):
        frames = _relay()

    assert len(frames) == 1
    assert json.loads(frames[0][len("data: ") :])["error"] == {
        "code": 500,
        "message": "AQuA returned HTTP 500.",
    }
    by_level = {
        record.levelno: record.getMessage() for record in caplog.records
    }
    assert by_level[logging.WARNING] == (
        "Failed A2A stream answer: status=500 content_type=text/plain "
        "body_bytes=39 upstream_error=replaced"
    )
    assert by_level[logging.DEBUG] == (
        'Failed A2A stream answer body: {"error":"engine exploded"} forged=line'
    )


@pytest.mark.parametrize(
    ("status", "upstream_body", "expected"),
    [
        pytest.param(
            429,
            '{"error":{"code":429,"message":"Quota exceeded.","status":"RESOURCE_EXHAUSTED"}}',
            {"code": 429, "message": "Quota exceeded."},
            id="google-api-error",
        ),
        pytest.param(
            500,
            '{"error":{"code":-32603,"message":"Internal error.",'
            '"data":{"trace":"File x.py"},"details":[{"stack":"y.py"}]}}',
            {"code": -32603, "message": "Internal error."},
            id="data-and-details-are-dropped",
        ),
        pytest.param(
            429,
            '{"error":{"code":"RESOURCE_EXHAUSTED","message":"Quota exceeded."}}',
            {"code": 429, "message": "Quota exceeded."},
            id="code-that-is-no-integer",
        ),
        pytest.param(
            500,
            '{"error":{"code":true,"message":" Internal error. "}}',
            {"code": 500, "message": "Internal error."},
            id="code-that-is-a-boolean",
        ),
        pytest.param(
            500,
            '{"error":{"code":-32001,"message":" "}}',
            {"code": -32001, "message": "AQuA returned HTTP 500."},
            id="blank-message-keeps-the-code",
        ),
        pytest.param(
            500,
            '{"error":{"code":413,"message":"Internal error."}}',
            {"code": 500, "message": "Internal error."},
            id="code-413-without-the-status-413",
        ),
        pytest.param(
            413,
            '{"error":{"code":-32600,"message":"Request rejected."}}',
            {"code": 413, "message": "AQuA returned HTTP 413."},
            id="too-large-keeps-the-status-in-the-text",
        ),
        pytest.param(
            500,
            '{"error":{"code":NaN,"message":"Internal error.",'
            '"data":{"score":NaN}}}',
            {"code": 500, "message": "Internal error."},
            id="nan-is-a-code-that-is-no-integer",
        ),
        pytest.param(
            500,
            "[" * 200_000,
            {"code": 500, "message": "AQuA returned HTTP 500."},
            id="nesting-too-deep-to-parse",
        ),
        pytest.param(
            400,
            '{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"'
            + "x" * 600
            + '"}}',
            {"code": -32602, "message": "x" * 500},
            id="long-message-is-cut",
        ),
        pytest.param(
            403,
            '{"error":{"message":"Permission denied."}}',
            {"code": 403, "message": "Permission denied."},
            id="status-fills-a-missing-code",
        ),
        pytest.param(
            500,
            '{"error":{"code":500,"message":["not", "text"]}}',
            {"code": 500, "message": "AQuA returned HTTP 500."},
            id="message-that-is-not-text",
        ),
        pytest.param(
            502,
            '{"detail":"Bad Gateway"}',
            {"code": 502, "message": "AQuA returned HTTP 502."},
            id="json-without-error-object",
        ),
    ],
)
def test_an_upstream_failure_relays_the_code_and_message_of_a_structured_error(
    monkeypatch: pytest.MonkeyPatch,
    status: int,
    upstream_body: str,
    expected: dict[str, Any],
) -> None:
    """A quota or a missing permission arrives as a JSON `error` object; its
    message is the reason the user needs. Its other keys can hold a traceback,
    so they stay behind. An answer without a usable message gets the fixed
    sentence, with the code of its `error` object when that is an integer."""
    _fake_stream(
        monkeypatch, status, [upstream_body], content_type="application/json"
    )

    frames = _relay()

    assert len(frames) == 1
    assert json.loads(frames[0][len("data: ") :])["error"] == expected


def test_a_relayed_upstream_failure_is_logged_without_its_message(
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The stream route answers 200 whatever the upstream said, so this line
    is the only server-side trace of the failure. The message can echo what
    the user wrote, and the content type is upstream text that must not add a
    field to the line."""
    _fake_stream(
        monkeypatch,
        429,
        ['{"error":{"code":429,"message":"Quota exceeded."}}'],
        content_type="application/json; status=200 " + "x" * 200,
    )

    with caplog.at_level(logging.DEBUG, logger="routers.chat"):
        _relay()

    assert [record.levelno for record in caplog.records] == [logging.WARNING]
    assert caplog.records[0].getMessage() == (
        "Failed A2A stream answer: status=429 "
        "content_type=application/json;%20status%3D200%20"
        + "x" * 99
        + " body_bytes=50 upstream_error=relayed"
    )
    assert "Quota" not in caplog.text


def test_the_text_of_a_failed_answer_is_not_built_for_the_log_with_debug_off(
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A failed answer can be megabytes; with DEBUG off the line that would
    hold its text is not built."""
    _fake_stream(monkeypatch, 500, ["engine exploded"])
    monkeypatch.setattr(
        "routers.chat.replace_control_characters",
        lambda _text: pytest.fail("the body text was built"),
    )

    with caplog.at_level(logging.WARNING, logger="routers.chat"):
        frames = _relay()

    assert "AQuA returned HTTP 500." in frames[0]


@pytest.mark.parametrize(
    ("upstream_body", "expected"),
    [
        pytest.param(
            '{"error":{"code":-32600,"message":"Invalid request",'
            '"data":{"trace":"File x.py"}}}',
            {"code": -32600, "message": "Invalid request"},
            id="data-is-dropped",
        ),
        pytest.param(
            '{"error":{"code":null,"message":"' + "x" * 600 + '"}}',
            {"code": -32603, "message": "x" * 500},
            id="code-that-is-no-integer-and-long-message",
        ),
        pytest.param(
            '{"error":{"code":-32001,"message":""}}',
            {
                "code": -32001,
                "message": "AQuA returned an answer that cannot be read.",
            },
            id="blank-message-keeps-the-code",
        ),
        pytest.param(
            '{"error":{"code":Infinity,"message":"Invalid request"}}',
            {"code": -32603, "message": "Invalid request"},
            id="infinity-is-a-code-that-is-no-integer",
        ),
        pytest.param(
            '{"error":{"code":413,"message":"Invalid request"}}',
            {"code": -32603, "message": "Invalid request"},
            id="code-413-without-the-status-413",
        ),
    ],
)
def test_an_unframed_error_relays_its_code_and_message_only(
    monkeypatch: pytest.MonkeyPatch,
    upstream_body: str,
    expected: dict[str, Any],
) -> None:
    """A 200 answer goes through the same allow-list as a failed one, with the
    JSON-RPC internal error code where the upstream code cannot be used."""
    _fake_stream(
        monkeypatch, 200, [upstream_body], content_type="application/json"
    )

    frames = _relay()

    assert json.loads(frames[0][len("data: ") :])["error"] == expected


def test_a_jsonrpc_error_frame_is_passed_straight_through(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A2A reports a refusal as a 200 carrying an error object; it is the
    turn's answer, not a transport failure."""
    _fake_stream(
        monkeypatch,
        200,
        ['data: {"id":1,"error":{"code":-32000,"message":"nope"}}'],
    )

    frames = _relay()

    assert len(frames) == 1
    assert json.loads(frames[0][len("data: ") :])["error"]["message"] == "nope"


def test_a_200_without_sse_framing_becomes_one_error_frame_not_silence(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A rejected request is answered with 200 and a bare JSON-RPC error body.
    None of it starts with `data:`, so relaying it line by line yields nothing
    -- the same hang as an upstream failure, from a response that succeeded."""
    _fake_stream(
        monkeypatch,
        200,
        [
            '{"jsonrpc":"2.0","id":7,"error":{"code":-32600,"message":"Invalid request"}}'
        ],
        content_type="application/json",
    )

    frames = _relay(b'{"jsonrpc":"2.0","id":7,"method":"message/stream"}')

    assert len(frames) == 1
    error = json.loads(frames[0][len("data: ") :])["error"]
    assert error == {"code": -32600, "message": "Invalid request"}


def test_an_unframed_body_that_is_not_jsonrpc_is_reported_as_not_deployed(
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """An intermediary answering 200 with an HTML page carries no error object
    to reuse. The browser does not get the page; the log gets its text only at
    DEBUG."""
    _fake_stream(
        monkeypatch,
        200,
        ["<html>upstream ate it</html>"],
        content_type="text/html",
    )

    with caplog.at_level(logging.DEBUG, logger="routers.chat"):
        frames = _relay()

    assert json.loads(frames[0][len("data: ") :])["error"] == {
        "code": -32603,
        "message": NOT_DEPLOYED,
    }
    warnings = [
        record.getMessage()
        for record in caplog.records
        if record.levelno == logging.WARNING
    ]
    assert warnings == [
        "Failed A2A stream answer: status=200 content_type=text/html "
        "body_bytes=28 upstream_error=replaced"
    ]
    assert "upstream ate it" not in warnings[0]
    assert "upstream ate it" in caplog.text


@pytest.mark.parametrize(
    ("upstream_body", "message"),
    [
        pytest.param("", NOT_DEPLOYED, id="empty"),
        pytest.param("Hello, World!", NOT_DEPLOYED, id="not-json"),
        pytest.param(
            '{"jsonrpc":"2.0","id":1,"result":{"kind":"task"}}',
            "AQuA returned an answer that cannot be read.",
            id="json-result-without-framing",
        ),
        pytest.param(
            '{"error":"a string"}',
            "AQuA returned an answer that cannot be read.",
            id="error-that-is-no-object",
        ),
        pytest.param(
            "[1, 2]",
            "AQuA returned an answer that cannot be read.",
            id="json-that-is-no-object",
        ),
    ],
)
def test_an_unframed_body_reads_as_not_deployed_only_when_it_is_not_json(
    monkeypatch: pytest.MonkeyPatch, upstream_body: str, message: str
) -> None:
    """The browser draws `NOT_DEPLOYED` as "wait or deploy". Only the
    placeholder image (an empty or non-JSON body) means that; a JSON answer
    comes from a serving AQuA."""
    _fake_stream(
        monkeypatch, 200, [upstream_body], content_type="application/json"
    )

    frames = _relay()

    assert json.loads(frames[0][len("data: ") :])["error"] == {
        "code": -32603,
        "message": message,
    }


def test_a_synthesized_error_frame_carries_the_id_of_the_request(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The client matches every frame's id against the one it sent and raises
    a mismatch, which would reach the user in place of the error itself."""
    _fake_stream(monkeypatch, 500, ['{"error":"engine exploded"}'])

    frames = _relay(b'{"jsonrpc":"2.0","id":42,"method":"message/stream"}')

    assert json.loads(frames[0][len("data: ") :])["id"] == 42


def test_an_unparseable_frame_is_forwarded_rather_than_dropped(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Silently swallowing it would leave the client waiting on a frame that
    was sent."""
    _fake_stream(monkeypatch, 200, ["data: {not json", "ignored: heartbeat"])

    frames = _relay()

    assert frames == ["data: {not json\n\n"]


def test_a_streaming_call_leaves_the_route_as_an_event_stream(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The tests above cover the relay; this one covers the route choosing it.
    A streaming send that took the buffered branch would still answer 200 with
    the right bytes, just all at the end -- so from outside, the media type and
    the no-buffering header are what tell the two apart."""
    _use_engine(monkeypatch)
    _fake_stream(
        monkeypatch,
        200,
        [
            'data: {"id":1,"result":{"task":{"id":"t1","contextId":"c1"}}}',
            'data: {"id":1,"result":{"artifactUpdate":{"artifact":{"parts":[]}}}}',
            'data: {"id":1,"result":{"statusUpdate":{"final":true}}}',
        ],
    )

    async def go() -> tuple[httpx.Response, str]:
        transport = httpx.ASGITransport(app=ui_app.app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://t"
        ) as client:
            async with client.stream(
                "POST", "/a2a", content=b'{"method": "message/stream"}'
            ) as response:
                body = "".join([chunk async for chunk in response.aiter_text()])
                return response, body

    resp, body = asyncio.run(go())

    assert resp.status_code == 200
    assert resp.headers["content-type"].startswith("text/event-stream")
    assert resp.headers["x-accel-buffering"] == "no"
    assert body.count("data: ") == 3


# --- final-frame detection ------------------------------------------------- #


def test_a_terminal_state_counts_as_the_final_frame() -> None:
    """The proto-JSON dialect has no `final` field. Detecting only `final:
    true` lets the repaired artifacts arrive after the frame that ends the
    turn, which a client is entitled to stop reading at."""
    assert is_final_frame(
        {"statusUpdate": {"status": {"state": "TASK_STATE_COMPLETED"}}}
    )
    assert is_final_frame({"kind": "status-update", "final": True})
    assert is_final_frame(
        {"statusUpdate": {"status": {"state": "TASK_STATE_FAILED"}}}
    )
    assert is_final_frame({"status": {"state": "completed"}})
    assert not is_final_frame(
        {"statusUpdate": {"status": {"state": "TASK_STATE_WORKING"}}}
    )
    assert not is_final_frame({"task": {"id": "t"}})


# --- usage analytics headers --------------------------------------------------- #


def _serve_outbound(
    monkeypatch: pytest.MonkeyPatch,
) -> list[httpx.Request]:
    """Routes the proxy's own `httpx.AsyncClient` to a mock transport.

    Safe here because these tests call the proxy's helpers directly rather
    than through the ASGI test client.

    Args:
        monkeypatch: Pytest monkeypatch fixture.

    Returns:
        The requests sent, in order.
    """
    sent: list[httpx.Request] = []
    real = httpx.AsyncClient

    def answer(request: httpx.Request) -> httpx.Response:
        sent.append(request)
        return httpx.Response(200, json={})

    monkeypatch.setattr(
        ui_app.httpx,
        "AsyncClient",
        lambda **kwargs: real(transport=httpx.MockTransport(answer), **kwargs),
    )
    return sent


async def _send_forwarded_and_streamed() -> None:
    """Sends one request through each of the proxy's two outbound paths."""
    await ui_app._forward(
        "POST",
        f"{_ENGINE_API}/a2a/aqa_chat",
        headers={"authorization": "Bearer tok"},
        content=b"{}",
    )
    async with ui_app._create_streaming_client() as http:
        await http.post(f"{_ENGINE_API}/a2a/aqa_chat", content=b"{}")


def test_proxied_requests_send_the_product_token(
    monkeypatch: pytest.MonkeyPatch, usage_analytics_on
) -> None:
    from ambient_quality_shared.usage_headers import build_product_token

    sent = _serve_outbound(monkeypatch)

    asyncio.run(_send_forwarded_and_streamed())

    assert len(sent) == 2
    for request in sent:
        assert request.headers["user-agent"] == build_product_token()
        assert request.headers["x-goog-api-client"] == build_product_token()
    assert sent[0].headers["authorization"] == "Bearer tok"


def test_proxied_requests_send_httpx_defaults_with_the_switch_off(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from ambient_quality_shared import usage_headers

    monkeypatch.setattr(usage_headers, "USAGE_ANALYTICS_ENABLED", False)
    sent = _serve_outbound(monkeypatch)

    asyncio.run(_send_forwarded_and_streamed())

    assert len(sent) == 2
    for request in sent:
        assert request.headers["user-agent"] == (
            f"python-httpx/{httpx.__version__}"
        )
        assert "x-goog-api-client" not in request.headers


def test_stream_joins_multiline_data_and_preserves_heartbeat_comments(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    _fake_stream(
        monkeypatch,
        200,
        [
            ": keep-alive",
            'data: {"jsonrpc":"2.0","id":1,',
            'data: "result":{"msg":"multi-line"}}',
            "",
        ],
    )

    frames = _relay()

    assert frames[0] == ": keep-alive\n\n"
    data_payload = "\n".join(
        line[len("data: ") :]
        for line in frames[1].strip().splitlines()
        if line.startswith("data: ")
    )
    assert json.loads(data_payload) == {
        "jsonrpc": "2.0",
        "id": 1,
        "result": {"msg": "multi-line"},
    }


def test_upstream_connect_error_returns_502_json_and_sse_error_frame(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    _use_engine(monkeypatch)

    async def fail_forward(*_a: Any, **_kw: Any) -> Any:
        raise httpx.ConnectError("connection refused to http://10.0.0.1:9999")

    monkeypatch.setattr(ui_app, "_forward", fail_forward)
    resp = asyncio.run(_request("GET", "/.well-known/agent-card.json"))
    assert resp.status_code == 502
    assert resp.json()["error"] == "Couldn't reach AQuA."
    assert "10.0.0.1" not in resp.text

    # Non-JSON 500 traceback is replaced with a sanitized JSON 502 error.
    _inject_upstream(
        monkeypatch,
        _FakeUpstreamResponse(
            500, b"Traceback: secret at /srv/app.py", "text/plain"
        ),
    )
    err_resp = asyncio.run(_request("GET", "/.well-known/agent-card.json"))
    assert err_resp.status_code == 502
    assert err_resp.json()["error"] == "AQuA returned HTTP 500."
    assert "Traceback" not in err_resp.text

    # Streaming connection error yields an SSE JSON-RPC error frame instead of an empty 200.
    class _BrokenStreamClient:
        async def __aenter__(self) -> Any:
            return self

        async def __aexit__(self, *_e: Any) -> bool:
            return False

        def stream(self, *_a: Any, **_kw: Any) -> Any:
            raise httpx.ConnectError("down")

    monkeypatch.setattr(ui_app, "_create_streaming_client", _BrokenStreamClient)
    frames = _relay()
    assert len(frames) == 1
    parsed = json.loads(frames[0].removeprefix("data: ").strip())
    assert parsed["error"]["message"] == "Couldn't reach AQuA."


def test_agent_card_rewrite_enforces_host_boundaries_and_prefix() -> None:
    from routers.chat import rewrite_card_to_same_origin

    raw = json.dumps(
        {
            "url": "http://host:80801/a2a/aqa_chat",
            "supportedInterfaces": [{"url": "http://host:8080/a2a/aqa_chat"}],
            # Outside `/a2a/`, so only the origin comparison decides whether
            # this URL is rewritten.
            "additionalInterfaces": [{"url": "http://host:80801/rpc"}],
        }
    ).encode()
    rewritten = json.loads(
        rewrite_card_to_same_origin(raw, "http://host:8080", root_path="/dash")
    )
    assert rewritten["url"] == "/dash/a2a/aqa_chat"
    assert rewritten["supportedInterfaces"][0]["url"] == "/dash/a2a/aqa_chat"
    assert (
        rewritten["additionalInterfaces"][0]["url"] == "http://host:80801/rpc"
    )
