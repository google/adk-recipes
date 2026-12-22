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

"""Security hardening tests for CSRF checks, write audit logs, CSP, and OpenAPI."""

from __future__ import annotations

import asyncio
import base64
import hashlib
import importlib
import importlib.util
import json
import logging
import os
import pathlib
import sys
from collections.abc import Iterator
from typing import Any

import httpx
import pytest
import task_reader
from fastapi.testclient import TestClient

import app as ui_app

_REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent


class _StubBackend:
    """Minimal backend client returning canned success replies."""

    def __init__(self) -> None:
        self.calls: list[tuple[str, dict[str, Any] | None]] = []

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        self.calls.append((path, payload))
        if path == "investigations/schedule":
            return {"investigation_id": "inv-1", "status": "pending"}
        if path == "documents/goal/set":
            return {"goal": (payload or {}).get("goal", "")}
        if path == "documents/memories/delete":
            return {"deleted": True}
        return {"ok": True}


def _send(
    method: str,
    path: str,
    *,
    base_url: str = "http://dashboard.example",
    **kwargs: Any,
) -> httpx.Response:
    async def run() -> httpx.Response:
        transport = httpx.ASGITransport(app=ui_app.app)
        async with httpx.AsyncClient(
            transport=transport, base_url=base_url
        ) as client:
            return await client.request(method, path, **kwargs)

    return asyncio.run(run())


def _hash_script(script: str) -> str:
    digest = hashlib.sha256(script.encode("utf-8")).digest()
    return f"'sha256-{base64.b64encode(digest).decode('ascii')}'"


@pytest.fixture
def stub_backend(monkeypatch: pytest.MonkeyPatch) -> _StubBackend:
    backend = _StubBackend()
    monkeypatch.setattr(ui_app, "_get_backend_client", lambda: backend)
    return backend


@pytest.fixture
def reloaded_bundle(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> Iterator[Any]:
    """Reloads `ui/app.py` against a caller-populated temporary bundle dir."""
    bundle_dir = tmp_path / "static_v2"
    bundle_dir.mkdir(parents=True)

    def _mount(index_html: str, files: dict[str, str] | None = None) -> Any:
        (bundle_dir / "index.html").write_text(index_html, encoding="utf-8")
        for rel_path, content in (files or {}).items():
            target = bundle_dir / rel_path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content, encoding="utf-8")
        monkeypatch.setenv("AQA_STATIC_V2_DIR", str(bundle_dir))
        return importlib.reload(ui_app)

    yield _mount
    os.environ.pop("AQA_STATIC_V2_DIR", None)
    importlib.reload(ui_app)


# --------------------------------------------------------------------------- #
# CSRF Protection                                                              #
# --------------------------------------------------------------------------- #


@pytest.mark.parametrize(
    "headers",
    [
        {"Sec-Fetch-Site": "cross-site"},
        {"Sec-Fetch-Site": "same-site"},
        {"Origin": "https://evil.example"},
        {"Origin": "http://dashboard.example:9999"},
        {"Origin": "null"},
        {"Origin": "http://user@dashboard.example"},
        {"Sec-Fetch-Site": "same-origin", "Origin": "https://evil.example"},
        {"Sec-Fetch-Site": "cross-site", "Origin": "http://dashboard.example"},
    ],
)
def test_csrf_blocks_cross_site_mutations(
    stub_backend: _StubBackend, headers: dict[str, str]
) -> None:
    response = _send("POST", "/api/investigations", headers=headers)

    assert response.status_code == 403
    assert "error" in response.json()
    assert stub_backend.calls == []


def test_csrf_allows_reverse_proxied_same_origin_via_x_forwarded_host(
    stub_backend: _StubBackend,
) -> None:
    response = _send(
        "POST",
        "/api/investigations",
        headers={
            "Sec-Fetch-Site": "same-origin",
            "Origin": "https://public-proxy.example",
            "X-Forwarded-Host": "public-proxy.example",
        },
    )

    assert response.status_code == 200
    assert len(stub_backend.calls) == 1


@pytest.mark.parametrize(
    ("method", "path", "kwargs"),
    [
        ("POST", "/api/investigations", {}),
        ("PUT", "/api/goal", {"json": {"goal": "Be concise."}}),
        ("DELETE", "/api/memories/mem-1", {}),
        ("POST", "/a2a", {"content": b'{"method": "message/send"}'}),
    ],
)
def test_csrf_blocks_every_mutating_verb(
    stub_backend: _StubBackend,
    method: str,
    path: str,
    kwargs: dict[str, Any],
) -> None:
    response = _send(
        method,
        path,
        headers={"Sec-Fetch-Site": "cross-site"},
        **kwargs,
    )

    assert response.status_code == 403
    assert stub_backend.calls == []


@pytest.mark.parametrize(
    "headers",
    [
        {},
        {"Sec-Fetch-Site": "same-origin"},
        {"Sec-Fetch-Site": "none"},
        {"Origin": "http://dashboard.example"},
        {
            "Origin": "https://dashboard.example",
            "Host": "dashboard.example:443",
        },
        {
            "Sec-Fetch-Site": "same-origin",
            "Origin": "http://dashboard.example",
        },
    ],
)
def test_csrf_allows_same_origin_and_headerless_mutations(
    stub_backend: _StubBackend, headers: dict[str, str]
) -> None:
    response = _send("POST", "/api/investigations", headers=headers)

    assert response.status_code == 200
    assert len(stub_backend.calls) == 1


def test_csrf_allows_safe_reads_with_cross_site_headers(
    stub_backend: _StubBackend,
) -> None:
    del stub_backend
    response = _send(
        "GET",
        "/healthz",
        headers={
            "Sec-Fetch-Site": "cross-site",
            "Origin": "https://evil.example",
        },
    )

    assert response.status_code == 200
    assert response.json() == {"status": "ok"}


# --------------------------------------------------------------------------- #
# Write Audit Logging                                                          #
# --------------------------------------------------------------------------- #


def test_write_audit_logs_api_mutations_without_body_pii(
    stub_backend: _StubBackend,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    del stub_backend
    monkeypatch.setenv("AQA_TRUST_IAP_HEADER", "1")
    secret_body = "TOP-SECRET-PII-PAYLOAD"
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        response = _send(
            "PUT",
            "/api/goal?agent_key=acme-prod__support",
            headers={
                "X-Goog-Authenticated-User-Email": "accounts.google.com:alice@example.com"
            },
            json={"goal": secret_body},
        )

    assert response.status_code == 200
    assert (
        "ui_write_audit method=PUT path=/api/goal agent_key=acme-prod__support "
        "actor=accounts.google.com:alice@example.com status=200" in caplog.text
    )
    assert secret_body not in caplog.text


def test_write_audit_ignores_untrusted_iap_header_and_audits_a2a(
    stub_backend: _StubBackend,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    del stub_backend
    monkeypatch.delenv("AQA_TRUST_IAP_HEADER", raising=False)
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        resp = _send(
            "POST",
            "/api/investigations?agent_key=x%20actor=root",
            headers={"X-Goog-Authenticated-User-Email": "spoofed@evil.example"},
        )
        a2a_denied = _send(
            "POST",
            "/a2a",
            headers={"Sec-Fetch-Site": "cross-site"},
            content=b"{}",
        )

    assert resp.status_code == 200
    assert a2a_denied.status_code == 403
    assert "spoofed@evil.example" not in caplog.text
    assert "agent_key=x%20actor%3Droot actor=local status=200" in caplog.text
    assert "ui_write_audit method=POST path=/a2a" in caplog.text
    assert ui_app.logger.handlers
    assert ui_app.logger.level <= logging.INFO


def test_write_audit_defaults_actor_to_local_and_logs_csrf_denials(
    stub_backend: _StubBackend, caplog: pytest.LogCaptureFixture
) -> None:
    del stub_backend
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        ok_resp = _send("DELETE", "/api/memories/m-9")
        denied_resp = _send(
            "POST",
            "/api/investigations",
            headers={"Sec-Fetch-Site": "cross-site"},
        )
        get_resp = _send("GET", "/api/config")

    assert ok_resp.status_code == 200
    assert denied_resp.status_code == 403
    assert get_resp.status_code == 200
    assert (
        "ui_write_audit method=DELETE path=/api/memories/m-9 agent_key=default "
        "actor=local status=200" in caplog.text
    )
    assert (
        "ui_write_audit method=POST path=/api/investigations agent_key=default "
        "actor=local status=403" in caplog.text
    )
    assert "method=GET" not in caplog.text


def test_write_audit_sanitizes_control_characters(
    stub_backend: _StubBackend,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    del stub_backend
    # Without trust in the IAP header the actor is logged as `local`, and the
    # header value never reaches the audit line.
    monkeypatch.setenv("AQA_TRUST_IAP_HEADER", "1")
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        response = _send(
            "POST",
            "/api/investigations?agent_key=bad%0akey",
            headers={
                "X-Goog-Authenticated-User-Email": b"alice\t\x9b@example.com"
            },
        )

    assert response.status_code == 200
    audit_lines = [
        rec.getMessage()
        for rec in caplog.records
        if "ui_write_audit" in rec.getMessage()
    ]
    assert len(audit_lines) == 1
    assert "\n" not in audit_lines[0]
    assert "\r" not in audit_lines[0]
    assert "\t" not in audit_lines[0]
    assert "\x9b" not in audit_lines[0]
    assert "agent_key=badkey actor=alice@example.com " in audit_lines[0]


@pytest.mark.parametrize(
    ("root_path", "path", "expected"),
    [
        ("", "/api/goal", "/api/goal"),
        ("/dash", "/dash/api/goal", "/api/goal"),
        ("/dash", "/dash", ""),
        ("/dash/", "/dash/api/goal", "/api/goal"),
        ("/", "/api/goal", "/api/goal"),
        # uvicorn builds the path as the root path followed by the request
        # path, so a root path ending in `/` gives a doubled slash.
        ("/dash/", "/dash//api/goal", "/api/goal"),
        ("/", "//api/goal", "/api/goal"),
        ("/", "/", ""),
        ("/dash/", "/dash/", ""),
        ("/dash/", "/dash", "/dash"),
        ("/dash/", "/dashboard/healthz", "/dashboard/healthz"),
        ("/dash", "/dashboard/healthz", "/dashboard/healthz"),
        ("/dash", "/api/goal", "/api/goal"),
    ],
)
def test_root_path_is_stripped_only_at_a_segment_boundary(
    root_path: str, path: str, expected: str
) -> None:
    scope = {"type": "http", "path": path, "root_path": root_path}

    assert ui_app._strip_root_path(scope) == expected


@pytest.mark.parametrize(
    ("origin", "host", "request_scheme"),
    [
        ("http://dashboard.example:443", "dashboard.example", "https"),
        ("https://dashboard.example:80", "dashboard.example", "http"),
        ("http://dashboard.example", "dashboard.example", "HTTPS"),
        ("http://dashboard.example", "dashboard.example", " Https "),
    ],
)
def test_same_origin_rejects_another_scheme_on_the_implied_host_port(
    origin: str, host: str, request_scheme: str
) -> None:
    assert not ui_app.is_same_origin_request(
        origin, host, request_scheme=request_scheme
    )


@pytest.mark.parametrize(
    ("origin", "host", "request_scheme"),
    [
        ("https://dashboard.example", "dashboard.example", "https"),
        ("https://dashboard.example:443", "dashboard.example", "https"),
        ("https://dashboard.example", "dashboard.example:443", "https"),
        ("http://dashboard.example", "dashboard.example", "http"),
        ("http://dashboard.example:80", "dashboard.example", "http"),
        ("http://dashboard.example:8080", "dashboard.example:8080", "http"),
        ("https://dashboard.example:8443", "dashboard.example:8443", "https"),
        # A proxy that reports the scheme of its own hop: the port named by
        # `Host` still identifies the origin.
        ("https://dashboard.example:8443", "dashboard.example:8443", "http"),
        ("https://dashboard.example", "dashboard.example:443", "http"),
        # Scheme unknown: the port of `Host` defaults to that of the origin.
        ("https://dashboard.example", "dashboard.example", ""),
        ("http://dashboard.example", "dashboard.example", ""),
    ],
)
def test_same_origin_accepts_matching_origins_with_and_without_ports(
    origin: str, host: str, request_scheme: str
) -> None:
    assert ui_app.is_same_origin_request(
        origin, host, request_scheme=request_scheme
    )


def test_csrf_blocks_another_scheme_on_the_forwarded_default_port(
    stub_backend: _StubBackend,
) -> None:
    for headers in (
        {
            "Origin": "http://dashboard.example:443",
            "X-Forwarded-Proto": "https",
        },
        {
            "Origin": "http://public-proxy.example:443",
            "X-Forwarded-Host": "public-proxy.example",
            "X-Forwarded-Proto": "https",
        },
    ):
        response = _send("POST", "/api/investigations", headers=headers)

        assert response.status_code == 403
    assert stub_backend.calls == []


async def _serve_compressible_body(
    scope: dict[str, Any], receive: Any, send: Any
) -> None:
    """Answers any request with 4 KiB that gzip would shrink."""
    del scope, receive
    await send(
        {
            "type": "http.response.start",
            "status": 200,
            "headers": [(b"content-type", b"application/octet-stream")],
        }
    )
    await send({"type": "http.response.body", "body": b"a" * 4096})


def _get_content_encoding(path: str, root_path: str = "") -> str | None:
    """Requests `path` through the gzip middleware alone, accepting gzip."""

    async def run() -> httpx.Response:
        wrapped = ui_app._GZipExceptStreamingMiddleware(
            _serve_compressible_body
        )
        transport = httpx.ASGITransport(app=wrapped, root_path=root_path)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://dashboard.example"
        ) as client:
            return await client.get(path, headers={"Accept-Encoding": "gzip"})

    return asyncio.run(run()).headers.get("content-encoding")


_ATTACHMENT_PATH = f"/api/investigations/inv-1/attachments/{'a' * 64}"


@pytest.mark.parametrize(
    ("root_path", "path"),
    [
        ("", _ATTACHMENT_PATH),
        ("/dash", f"/dash{_ATTACHMENT_PATH}"),
        ("/dash/", f"/dash/{_ATTACHMENT_PATH}"),
        ("", "/a2a/aqa_chat"),
    ],
)
def test_gzip_is_skipped_for_attachment_downloads_and_a2a(
    root_path: str, path: str
) -> None:
    assert _get_content_encoding(path, root_path) is None


@pytest.mark.parametrize(
    ("root_path", "path"),
    [
        ("", "/api/investigations"),
        ("", "/api/investigations/inv-1"),
        ("", "/api/investigations/inv-1/trajectories"),
        ("", "/api/investigations/inv-1/attachments"),
        ("", f"{_ATTACHMENT_PATH}/more"),
        ("", f"/other{_ATTACHMENT_PATH}"),
        ("", "/api/investigations/inv-1/x/attachments/abc"),
        ("", "/api/insights/attachments/abc"),
        ("/dash", "/dash/api/investigations/inv-1/trajectories"),
        # Not under the mount prefix, so the prefix is not stripped.
        ("/dash", f"/dashboard{_ATTACHMENT_PATH}"),
    ],
)
def test_gzip_still_compresses_every_other_route(
    root_path: str, path: str
) -> None:
    assert _get_content_encoding(path, root_path) == "gzip"


def test_gzip_still_compresses_a_json_list_of_investigations(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _WideBackend:
        async def post_command(
            self, path: str, payload: dict[str, Any] | None = None
        ) -> dict[str, Any]:
            del path, payload
            return {
                "investigations": [
                    {"investigation_id": f"inv-{n}", "status": "completed"}
                    for n in range(200)
                ]
            }

    monkeypatch.setattr(ui_app, "_get_backend_client", _WideBackend)

    response = _send(
        "GET", "/api/investigations", headers={"Accept-Encoding": "gzip"}
    )

    assert response.status_code == 200
    assert len(response.content) > 1024
    assert response.headers["content-encoding"] == "gzip"


def test_write_audit_logs_body_agent_key_on_validation_failure_and_success(
    stub_backend: _StubBackend, caplog: pytest.LogCaptureFixture
) -> None:
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        invalid_resp = _send(
            "PUT",
            "/api/schedule",
            json={"agent_key": "other-agent"},
        )
        override_resp = _send(
            "PUT",
            "/api/schedule?agent_key=decoy",
            json={"agent_key": "real-agent"},
        )
        ok_resp = _send(
            "PUT",
            "/api/schedule",
            json={
                "agent_key": "prod__support",
                "scheduled_trigger_enabled": True,
            },
        )
        injected_resp = _send(
            "PUT",
            "/api/schedule",
            json={"agent_key": "x actor=admin\n"},
        )

    assert invalid_resp.status_code == 400
    assert override_resp.status_code == 400
    assert ok_resp.status_code == 200
    assert injected_resp.status_code == 400
    assert len(stub_backend.calls) == 1

    audit_lines = [
        rec.getMessage()
        for rec in caplog.records
        if "ui_write_audit" in rec.getMessage()
    ]
    assert (
        "ui_write_audit method=PUT path=/api/schedule agent_key=other-agent "
        "actor=local status=400" in audit_lines
    )
    assert (
        "ui_write_audit method=PUT path=/api/schedule agent_key=real-agent "
        "actor=local status=400" in audit_lines
    )
    assert (
        "ui_write_audit method=PUT path=/api/schedule agent_key=prod__support "
        "actor=local status=200" in audit_lines
    )
    assert (
        "ui_write_audit method=PUT path=/api/schedule "
        "agent_key=x%20actor%3Dadmin actor=local status=400" in audit_lines
    )


# --------------------------------------------------------------------------- #
# Dynamic CSP, Trusted Types, and Angular Root-Level Chunks                    #
# --------------------------------------------------------------------------- #


def test_shell_csp_enforces_strict_policy_even_without_meta_tag(
    reloaded_bundle: Any, caplog: pytest.LogCaptureFixture
) -> None:
    inline_a = "window.__viewer = 1;"
    inline_b = "document.documentElement.classList.add('dark');"
    html = (
        "<!doctype html><html><head>"
        f"<script>{inline_a}</script>"
        f"<script>{inline_b}</script>"
        '<script type="module" src="/main-ABCD1234.js"></script>'
        "</head><body></body></html>"
    )
    module = reloaded_bundle(html, {"main-ABCD1234.js": "export {};"})
    with caplog.at_level(logging.WARNING, logger=module.logger.name):
        response = TestClient(module.app).get("/")

    assert response.status_code == 200
    csp = response.headers["content-security-policy"]
    assert _hash_script(inline_a) in csp
    assert _hash_script(inline_b) in csp
    assert "fonts.googleapis.com" not in csp
    assert "fonts.gstatic.com" not in csp
    assert "img-src 'self' data: blob:" in csp
    assert "img-src 'self' data: blob: https:" not in csp
    assert "form-action 'self'" in csp
    assert "require-trusted-types-for 'script'" in csp
    assert response.headers["x-content-type-options"] == "nosniff"
    assert response.headers["referrer-policy"] == "no-referrer"
    assert response.headers["cross-origin-opener-policy"] == "same-origin"
    assert response.headers["cache-control"] == "no-cache"
    assert "missing" in caplog.text


def test_trusted_types_meta_activates_strict_csp_and_angular_chunks(
    reloaded_bundle: Any,
) -> None:
    viewer_script = "(() => { window.__viewer = true; })();"
    html = (
        "<!doctype html><html><head>"
        '<meta name="aqua-trusted-types" content="1">'
        f"<script>{viewer_script}</script>"
        '<script type="module" src="/main-ABCD1234.js"></script>'
        '<link rel="stylesheet" href="/styles-EFGH5678.css">'
        "</head><body><app-root></app-root></body></html>"
    )
    # Deliberately omit `assets/` to verify Angular bundles mount without it.
    module = reloaded_bundle(
        html,
        {
            "main-ABCD1234.js": "console.log('angular22');" + (" " * 2048),
            "styles-EFGH5678.css": "body { margin: 0; }",
        },
    )
    client = TestClient(module.app)

    shell = client.get("/")
    assert shell.status_code == 200
    csp = shell.headers["content-security-policy"]
    assert "require-trusted-types-for 'script'" in csp
    assert (
        "trusted-types angular angular#bundler angular#components google#safe"
        in csp
    )
    assert "style-src 'self' 'unsafe-inline'" in csp
    assert "font-src 'self' data:" in csp
    assert "img-src 'self' data: blob:" in csp
    assert "form-action 'self'" in csp
    assert "fonts.googleapis.com" not in csp
    assert "fonts.gstatic.com" not in csp
    script_directive = next(
        part.strip()
        for part in csp.split(";")
        if part.strip().startswith("script-src ")
    )
    assert "unsafe-inline" not in script_directive
    assert _hash_script(viewer_script) in script_directive

    js_chunk = client.get("/main-ABCD1234.js")
    assert js_chunk.status_code == 200
    assert "angular22" in js_chunk.text
    assert (
        js_chunk.headers["cache-control"]
        == "public, max-age=31536000, immutable"
    )
    assert js_chunk.headers["x-content-type-options"] == "nosniff"
    etag = js_chunk.headers["etag"]
    assert (
        client.get(
            "/main-ABCD1234.js", headers={"If-None-Match": etag}
        ).status_code
        == 304
    )

    css_chunk = client.get("/styles-EFGH5678.css")
    assert css_chunk.status_code == 200
    assert "margin: 0" in css_chunk.text

    # Missing chunk returns 404 JSON rather than 200 HTML shell.
    missing_chunk = client.get("/main-OLDCHUNK.js")
    assert missing_chunk.status_code == 404
    assert missing_chunk.headers["content-type"].startswith("application/json")

    # HEAD succeeds on shell, static chunks (including with gzip), and /healthz.
    assert client.head("/").status_code == 200
    head_chunk = client.head(
        "/main-ABCD1234.js", headers={"Accept-Encoding": "gzip"}
    )
    assert head_chunk.status_code == 200
    assert head_chunk.content == b""
    assert client.head("/healthz").status_code == 200

    # /docs, /redoc, /openapi.json are disabled in production by default.
    assert client.get("/openapi.json").status_code == 404
    assert client.get("/api/no-such-route").status_code == 404
    assert client.put("/api/no-such-route", json={}).status_code == 404
    assert client.head("/api/no-such-route").status_code == 404


def test_head_and_wrong_methods_on_existing_api_routes(
    stub_backend: _StubBackend, monkeypatch: pytest.MonkeyPatch
) -> None:
    del stub_backend

    # HEAD on GET API routes mirrors GET status/headers with an empty body.
    get_cfg = _send("GET", "/api/config")
    head_cfg = _send("HEAD", "/api/config")
    assert head_cfg.status_code == get_cfg.status_code == 200
    assert head_cfg.content == b""
    assert head_cfg.headers["content-type"].startswith("application/json")
    assert (
        head_cfg.headers["content-length"] == get_cfg.headers["content-length"]
    )
    assert head_cfg.headers["cache-control"] == "no-store"

    head_agents = _send("HEAD", "/api/agents")
    assert head_agents.status_code == 200
    assert head_agents.content == b""

    # HEAD on chat history and agent card routes does not fall through to 501.
    async def fake_list_contexts(_bucket: str) -> list[dict[str, Any]]:
        return []

    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "jobs")
    monkeypatch.setattr(task_reader, "list_contexts", fake_list_contexts)
    head_contexts = _send("HEAD", "/lha/contexts")
    assert head_contexts.status_code == 200
    assert head_contexts.content == b""

    class _CardUpstream:
        status_code = 200
        content = (
            b'{"name":"aqa_chat","url":"http://127.0.0.1:8000/a2a/aqa_chat"}'
        )

        def __init__(self) -> None:
            self.headers = {"content-type": "application/json"}

    async def fake_card_forward(*_a: Any, **_kw: Any) -> _CardUpstream:
        return _CardUpstream()

    monkeypatch.setenv("AGENT_ADK_BASE_URL", "http://127.0.0.1:8000")
    monkeypatch.setenv("AQA_BACKEND", "adk")
    ui_app._create_default_backend_client.cache_clear()
    monkeypatch.setattr(ui_app, "_forward", fake_card_forward)
    head_card = _send("HEAD", "/.well-known/agent-card.json")
    assert head_card.status_code == 200
    assert head_card.content == b""

    # Wrong methods on existing routes return 405 with an Allow header, not 404/501.
    put_cfg = _send("PUT", "/api/config", json={})
    assert put_cfg.status_code == 405
    assert "GET" in put_cfg.headers["allow"]
    assert "HEAD" in put_cfg.headers["allow"]

    del_cfg = _send("DELETE", "/api/config")
    assert del_cfg.status_code == 405

    get_dismiss = _send("GET", "/api/insights/ins-1/dismiss")
    assert get_dismiss.status_code == 405
    assert get_dismiss.headers["allow"] == "POST"

    head_dismiss = _send("HEAD", "/api/insights/ins-1/dismiss")
    assert head_dismiss.status_code == 405
    assert head_dismiss.content == b""
    assert head_dismiss.headers["allow"] == "POST"

    del_schedule = _send("DELETE", "/api/schedule")
    assert del_schedule.status_code == 405
    assert set(del_schedule.headers["allow"].split(", ")) == {
        "GET",
        "HEAD",
        "PUT",
    }

    get_a2a = _send("GET", "/a2a")
    assert get_a2a.status_code == 405
    assert get_a2a.headers["allow"] == "POST"

    # Truly unknown API paths still return 404 across methods.
    assert _send("GET", "/api/does-not-exist").status_code == 404
    assert _send("HEAD", "/api/does-not-exist").status_code == 404
    assert _send("PUT", "/api/does-not-exist", json={}).status_code == 404


def test_commented_out_trusted_types_meta_is_not_detected_as_present() -> None:
    html = (
        "<!doctype html><html><head>"
        '<!-- <meta name="aqua-trusted-types" content="1"> -->'
        "</head><body></body></html>"
    )
    assert ui_app.has_trusted_types_meta(html) is False


def test_csrf_rejects_scheme_mismatch_and_oversized_body_returns_413(
    stub_backend: _StubBackend, monkeypatch: pytest.MonkeyPatch
) -> None:
    # Behind a TLS-terminating proxy omitting X-Forwarded-Proto, plain HTTP
    # with matching Host and https Origin is allowed so legitimate browser
    # writes are not blocked.
    tls_proxy_no_proto = _send(
        "POST",
        "/api/investigations",
        headers={"Origin": "https://dashboard.example"},
    )
    assert tls_proxy_no_proto.status_code == 200
    assert len(stub_backend.calls) == 1
    stub_backend.calls.clear()

    # Non-default port mismatch on https Origin is still rejected.
    wrong_port = _send(
        "POST",
        "/api/investigations",
        headers={"Origin": "https://dashboard.example:8443"},
    )
    assert wrong_port.status_code == 403

    # Direct HTTPS server rejects a plain-HTTP Origin downgrade.
    https_downgrade = _send(
        "POST",
        "/api/investigations",
        base_url="https://dashboard.example",
        headers={"Origin": "http://dashboard.example"},
    )
    assert https_downgrade.status_code == 403

    # Explicit X-Forwarded-Proto enforces the declared scheme in both directions.
    proto_https_mismatch = _send(
        "POST",
        "/api/investigations",
        headers={
            "Origin": "http://dashboard.example",
            "X-Forwarded-Proto": "https",
        },
    )
    assert proto_https_mismatch.status_code == 403

    proto_http_mismatch = _send(
        "POST",
        "/api/investigations",
        headers={
            "Origin": "https://dashboard.example",
            "X-Forwarded-Proto": "http",
        },
    )
    assert proto_http_mismatch.status_code == 403

    # Explicit X-Forwarded-Proto: http rejects https Origin even with X-Forwarded-Host.
    proxy_mismatch = _send(
        "POST",
        "/api/investigations",
        headers={
            "Origin": "https://proxy.example",
            "X-Forwarded-Host": "proxy.example",
            "X-Forwarded-Proto": "http",
        },
    )
    assert proxy_mismatch.status_code == 403

    # Request body exceeding configured limit returns 413 before hitting backend.
    monkeypatch.setenv("AQA_MAX_REQUEST_BODY_BYTES", "64")
    too_big = _send("PUT", "/api/goal", json={"goal": "x" * 200})
    assert too_big.status_code == 413
    assert "64 bytes" in too_big.json()["error"]
    assert stub_backend.calls == []


def test_body_size_cap_allows_large_a2a_attachments_but_caps_json_api(
    stub_backend: _StubBackend, monkeypatch: pytest.MonkeyPatch
) -> None:
    forwarded: list[int] = []

    class _FakeUpstream:
        status_code = 200
        content = b'{"jsonrpc":"2.0","id":1,"result":{"ok":true}}'

        def __init__(self) -> None:
            self.headers = {"content-type": "application/json"}

    async def fake_forward(
        _method: str,
        _url: str,
        *,
        headers: dict[str, str],
        content: bytes | None,
    ) -> _FakeUpstream:
        del headers
        forwarded.append(len(content or b""))
        return _FakeUpstream()

    monkeypatch.delenv("AQA_MAX_REQUEST_BODY_BYTES", raising=False)
    monkeypatch.delenv("AQA_MAX_A2A_REQUEST_BODY_BYTES", raising=False)
    monkeypatch.setenv("AGENT_ADK_BASE_URL", "http://127.0.0.1:8000")
    monkeypatch.setenv("AQA_BACKEND", "adk")
    ui_app._create_default_backend_client.cache_clear()
    monkeypatch.setattr(ui_app, "_forward", fake_forward)

    # 2.5 MiB payload exceeds the 2 MiB JSON API cap, so /api/goal returns 413,
    # while /a2a (35 MiB default cap) forwards the attachment payload cleanly.
    payload_2_5_mib = json.dumps(
        {"method": "message/send", "data": "a" * (2_621_440)}
    ).encode("utf-8")

    a2a_resp = _send(
        "POST",
        "/a2a",
        content=payload_2_5_mib,
        headers={"Content-Type": "application/json"},
    )
    assert a2a_resp.status_code == 200
    assert forwarded == [len(payload_2_5_mib)]

    api_resp = _send(
        "PUT",
        "/api/goal",
        content=payload_2_5_mib,
        headers={"Content-Type": "application/json"},
    )
    assert api_resp.status_code == 413
    assert "2 MiB" in api_resp.json()["error"]
    assert stub_backend.calls == []

    # An A2A request exceeding AQA_MAX_A2A_REQUEST_BODY_BYTES still gets 413,
    # including when streamed without a Content-Length header.
    monkeypatch.setenv("AQA_MAX_A2A_REQUEST_BODY_BYTES", "128")
    a2a_too_big = _send(
        "POST",
        "/a2a/aqa_chat",
        content=b'{"method":"message/send","data":"' + b"x" * 200 + b'"}',
        headers={"Content-Type": "application/json"},
    )
    assert a2a_too_big.status_code == 413
    assert "128 bytes" in a2a_too_big.json()["error"]

    async def chunked_stream() -> Any:
        yield b'{"goal":"'
        yield b"y" * 200
        yield b'"}'

    monkeypatch.setenv("AQA_MAX_REQUEST_BODY_BYTES", "64")
    chunked_too_big = _send(
        "PUT",
        "/api/goal",
        content=chunked_stream(),
        headers={"Content-Type": "application/json"},
    )
    assert chunked_too_big.status_code == 413
    assert "64 bytes" in chunked_too_big.json()["error"]


# --------------------------------------------------------------------------- #
# `/api/chats*` Alias and Viewer Refusal                                       #
# --------------------------------------------------------------------------- #


def test_api_chats_alias_matches_lha_contexts_and_viewer_refuses(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    saved_titles: dict[str, str] = {}

    async def fake_list_contexts(_bucket: str) -> list[dict[str, Any]]:
        return [
            {
                "context_id": "ctx-1",
                "task_ids": ["t-1"],
                "updated_at": "2026-09-01T12:00:00Z",
                "title": saved_titles.get("ctx-1"),
                "first_message": "hello",
                "agent_key": "support",
                "insight_id": None,
            }
        ]

    async def fake_list_tasks(
        _bucket: str, context_id: str
    ) -> list[dict[str, Any]]:
        return [{"id": "t-1", "contextId": context_id}]

    async def fake_save_title(
        _bucket: str, context_id: str, title: str
    ) -> None:
        saved_titles[context_id] = title

    async def fake_delete_context(_bucket: str, _context_id: str) -> int:
        return 1

    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "jobs")
    monkeypatch.setattr(task_reader, "list_contexts", fake_list_contexts)
    monkeypatch.setattr(task_reader, "list_context_tasks", fake_list_tasks)
    monkeypatch.setattr(task_reader, "save_context_title", fake_save_title)
    monkeypatch.setattr(task_reader, "delete_context", fake_delete_context)

    assert (
        _send("GET", "/api/chats").json()
        == _send("GET", "/lha/contexts").json()
    )
    assert (
        _send("GET", "/api/chats/ctx-1/tasks").json()
        == _send("GET", "/lha/contexts/ctx-1/tasks").json()
    )

    rename = _send("PUT", "/api/chats/ctx-1/title", json={"title": "Renamed"})
    assert rename.status_code == 200
    assert rename.json() == {"title": "Renamed"}

    deleted = _send("DELETE", "/api/chats/ctx-1")
    assert deleted.status_code == 200
    assert deleted.json() == {"deleted": 1}

    viewer = TestClient(ui_app.build_read_only_dashboard_app(_StubBackend()))
    assert viewer.get("/api/chats").status_code == 501
    assert viewer.get("/api/chats/ctx-1/tasks").status_code == 501
    assert (
        viewer.put("/api/chats/ctx-1/title", json={"title": "x"}).status_code
        == 405
    )
    assert viewer.delete("/api/chats/ctx-1").status_code == 405


# --------------------------------------------------------------------------- #
# OpenAPI Export & Staleness Check                                             #
# --------------------------------------------------------------------------- #


def _load_exporter() -> Any:
    path = _REPO_ROOT / "tools" / "export_ui_openapi.py"
    spec = importlib.util.spec_from_file_location("export_ui_openapi", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules["export_ui_openapi"] = module
    spec.loader.exec_module(module)
    return module


def test_export_ui_openapi_check_passes_and_detects_drift(
    tmp_path: pathlib.Path,
) -> None:
    exporter = _load_exporter()

    assert exporter.main(["--check"]) == 0

    stale = tmp_path / "stale_openapi.json"
    stale.write_text(json.dumps({"openapi": "3.1.0"}) + "\n", encoding="utf-8")
    assert exporter.main(["--check", "--output", str(stale)]) == 1

    fresh = tmp_path / "fresh_openapi.json"
    assert exporter.main(["--output", str(fresh)]) == 0
    assert exporter.main(["--check", "--output", str(fresh)]) == 0


# --------------------------------------------------------------------------- #
# A2A Proxy Path Containment & /v2 Same-Origin Redirects                       #
# --------------------------------------------------------------------------- #


@pytest.mark.parametrize(
    ("method", "raw_path"),
    [
        ("GET", "/a2a/..%2Flist-apps"),
        ("GET", "/a2a/%2e%2e%2flist-apps"),
        ("GET", "/a2a/%252e%252e%252flist-apps"),
        ("GET", "/a2a/aqa_chat/..%2F..%2Flist-apps"),
        ("GET", "/a2a/..%5clist-apps"),
        ("POST", "/a2a/..%2Finvestigations%2Fschedule"),
        ("GET", "/a2a/aqa_chat%3Ffoo=bar"),
        ("GET", "/a2a/aqa_chat%23frag"),
    ],
)
def test_a2a_proxy_rejects_path_traversal(
    monkeypatch: pytest.MonkeyPatch, method: str, raw_path: str
) -> None:
    forwarded: list[str] = []

    async def fail_if_forwarded(_method: str, url: str, **_kwargs: Any) -> Any:
        forwarded.append(url)
        raise AssertionError(f"Unexpected upstream forward to {url}")

    monkeypatch.setenv("AGENT_ADK_BASE_URL", "http://127.0.0.1:8000")
    monkeypatch.setenv("AQA_BACKEND", "adk")
    ui_app._create_default_backend_client.cache_clear()
    monkeypatch.setattr(ui_app, "_forward", fail_if_forwarded)

    response = _send(method, raw_path)
    assert response.status_code == 404
    assert forwarded == []


@pytest.mark.parametrize(
    "requested",
    [
        "/v2//evil.example/x",
        "/v2///evil.example/x",
        "/v2/\\evil.example/x",
        "/v2/%5cevil.example/x",
        "/v2//evil.example/x?next=1",
    ],
)
def test_v2_redirect_stays_same_origin(
    reloaded_bundle: Any, requested: str
) -> None:
    import urllib.parse

    mod = reloaded_bundle(
        "<!doctype html><html><head></head><body></body></html>"
    )
    client = TestClient(mod.app, follow_redirects=False)
    response = client.get(requested)
    assert response.status_code == 308
    location = response.headers["location"]
    parsed = urllib.parse.urlsplit(location)
    assert parsed.scheme == ""
    assert parsed.netloc == ""
    assert location.startswith("/")
    assert not location.startswith("//")
    assert not location.startswith("/\\")


def test_v2_redirect_drops_a_percent_encoded_control_character() -> None:
    assert ui_app._build_local_redirect_target("%0d%0afoo", "") == "/"
    assert ui_app._build_local_redirect_target("a%7fb", "", "/dash") == "/dash/"


def test_static_serving_refuses_a_symlink_that_leaves_the_bundle(
    reloaded_bundle: Any, tmp_path: pathlib.Path
) -> None:
    mod = reloaded_bundle(
        "<!doctype html><html><head></head><body></body></html>",
        {"inside.js": "export {};"},
    )
    secret = tmp_path / "secret.js"
    secret.write_text("TOP-SECRET", encoding="utf-8")
    (tmp_path / "static_v2" / "leak.js").symlink_to(secret)
    client = TestClient(mod.app)

    assert client.get("/inside.js").status_code == 200
    leaked = client.get("/leak.js")
    assert leaked.status_code == 404
    assert "TOP-SECRET" not in leaked.text


def test_static_serving_answers_404_for_an_absolute_path_and_a_relative_bundle(
    reloaded_bundle: Any,
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    mod = reloaded_bundle(
        "<!doctype html><html><head></head><body></body></html>"
    )
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(mod, "STATIC_V2_DIR", "static_v2")
    monkeypatch.setattr(mod, "V2_INDEX", "static_v2/index.html")
    client = TestClient(mod.app, raise_server_exceptions=False)

    assert client.get("http://testserver//etc/passwd.txt").status_code == 404


@pytest.mark.parametrize("path", ["/foo%00bar", "/%00", "/chunk%00.js"])
def test_static_serving_answers_404_for_a_nul_byte_in_the_path(
    reloaded_bundle: Any, path: str
) -> None:
    """The server decodes `%00` before routing, and resolving a path that
    holds a NUL byte raises; the request is answered, not failed with 500."""
    mod = reloaded_bundle(
        "<!doctype html><html><head></head><body></body></html>"
    )
    client = TestClient(mod.app, raise_server_exceptions=False)

    assert client.get(path).status_code == 404


@pytest.mark.parametrize("path", ["/", "/v2", "/v2/insights", "/insights"])
def test_a_wrong_method_on_a_page_route_names_head_as_allowed(
    path: str,
) -> None:
    """HEAD is served on every page route, so the 405 must name it."""
    response = _send("POST", path, json={})

    assert response.status_code == 405
    assert set(response.headers["allow"].split(", ")) == {"GET", "HEAD"}
