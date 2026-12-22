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

"""FastAPI dashboard backend for the AQuA agent.

Wiring::

    browser
      │
      ▼
    SecurityAndAuditMiddleware (IAP JWT, CSRF, size cap, security headers,
      │                         write audit)
      │
      ▼
    _GZipExceptStreamingMiddleware (gzip responses, bypassing /a2a* and
      │                             attachment downloads)
      │
      ├─ /, any other path ──► serve_dashboard_shell(), serve_spa()
      │                          _serve_shell() ──► build_shell_csp() + static_v2
      │
      ├─ /api/config, /api/health, /api/agents, /api/stats, /api/daily, /healthz
      │     ──► routers.dashboard ──► _get_backend_client() ──► command_routes
      │
      ├─ /api/insights*
      │     ──► routers.insights ──► _get_backend_client() ──► command_routes
      │
      ├─ /api/investigations*, trajectories, attachments
      │     ──► routers.investigations ──► _get_backend_client() + attachment_reader
      │
      ├─ /api/schedule, /api/telemetry*, /api/selector*, /api/source,
      │  /api/goal*, /api/memories*
      │     ──► routers.config ──► _get_backend_client() ──► command_routes
      │
      └─ /a2a*, /.well-known/agent-card.json, /api/chats*, /lha/*, /feedback
            ──► routers.chat ──► _forward(), stream_a2a(), task_reader

    host process ──► build_read_only_dashboard_app(backend) ──► app
                       GET/HEAD only, no chat/chats          _get_backend_client() ──► backend

This service reuses the web stack (FastAPI + Starlette + uvicorn) and the
shared, SDK-agnostic client so it talks to either:

  * a deployed **Agent Runtime** in Gemini platform
    (``AGENT_ENGINE_RESOURCE_ID``) via HTTP command routes, or
  * a **local** ``fast_api_app`` served by ``tools/local_ui.sh``
    (``AGENT_ADK_BASE_URL`` + ``AQA_BACKEND=adk``) via HTTP command routes.

The front end is built into ``static_v2`` and served beside the API routes.
Every dashboard action goes through a deterministic HTTP command route rather
than relying on the chat LLM. A host process showing finished investigations
read-only serves ``build_read_only_dashboard_app(backend)``.
"""

from __future__ import annotations

import asyncio
import base64
import contextvars
import functools
import hashlib
import json
import logging
import os
import re
import urllib.parse
from collections.abc import Mapping
from typing import Any

import google.auth.transport.requests
import google.oauth2.id_token
import httpx
from ambient_quality_shared import agent_client
from ambient_quality_shared.agent_client import (
    AdkHttpClient,
    AgentRuntimeClient,
    build_client_from_env,
)
from ambient_quality_shared.usage_headers import build_usage_headers
from fastapi import APIRouter, FastAPI, HTTPException, Request, Response
from fastapi.openapi.utils import get_openapi
from fastapi.responses import (
    FileResponse,
    HTMLResponse,
    JSONResponse,
    PlainTextResponse,
    RedirectResponse,
)
from fastapi.routing import APIRoute
from routers.chat import build_chat_router
from routers.config import build_config_router
from routers.dashboard import build_dashboard_router
from routers.insights import build_insights_router
from routers.investigations import build_investigations_router
from routers.runtime import REQUEST_BODY_MODELS, UiRuntime, sanitize_log_field
from starlette.datastructures import MutableHeaders
from starlette.middleware.gzip import GZipMiddleware
from starlette.routing import Match
from starlette.types import ASGIApp, Message, Receive, Scope, Send
from starlette.websockets import WebSocketClose

HERE = os.path.dirname(os.path.abspath(__file__))

# The built front end (`static_v2` bundle). The image copies it beside this
# file and `AQA_STATIC_V2_DIR` overrides its location.
STATIC_V2_DIR = os.environ.get("AQA_STATIC_V2_DIR") or os.path.join(
    HERE, "static_v2"
)
V2_INDEX = os.path.join(STATIC_V2_DIR, "index.html")

# Whether there is a built front end to serve. A missing bundle keeps the API
# and `/healthz` answering while SPA routes return 503 with build instructions.
BUNDLE_AVAILABLE = os.path.isfile(V2_INDEX)

_NO_BUNDLE = (
    "No built front end at {dir}. Build it with:\n"
    "    npm --prefix ui/web ci && npm --prefix ui/web run build\n"
    "(the image builds it itself, in the Dockerfile's Node stage)."
)

logger = logging.getLogger(__name__)
if not logger.handlers:
    _stderr_handler = logging.StreamHandler()
    _stderr_handler.setFormatter(
        logging.Formatter("%(levelname)s:%(name)s:%(message)s")
    )
    logger.addHandler(_stderr_handler)
if logger.level == logging.NOTSET or logger.level > logging.INFO:
    logger.setLevel(logging.INFO)

if not BUNDLE_AVAILABLE:
    logger.warning(_NO_BUNDLE.format(dir=STATIC_V2_DIR))


# --------------------------------------------------------------------------- #
# Security hardening: CSRF, request limits, headers, audit log, dynamic CSP   #
# --------------------------------------------------------------------------- #

_CSRF_SAFE_METHODS = frozenset({"GET", "HEAD", "OPTIONS"})
_CSRF_ALLOWED_FETCH_SITES = frozenset({"same-origin", "none"})
_AUDIT_WRITE_METHODS = frozenset({"POST", "PUT", "DELETE", "PATCH"})
_ATTACHMENT_PATH_RE = re.compile(r"/api/investigations/[^/]+/attachments/[^/]+")
"""The route `get_trajectory_attachment` of `routers.investigations` serves."""
_DEFAULT_MAX_REQUEST_BODY_BYTES = 2 * 1024 * 1024  # 2 MiB
_DEFAULT_MAX_A2A_REQUEST_BODY_BYTES = 35 * 1024 * 1024  # 35 MiB
_MAX_AUDIT_BODY_INSPECT_BYTES = 2 * 1024 * 1024  # 2 MiB
_BODY_AGENT_KEY_PATHS = frozenset(
    {
        "/api/schedule",
        "/api/telemetry",
        "/api/telemetry/check",
        "/api/telemetry/grants",
        "/api/selector",
        "/api/selector/check",
    }
)

_NO_STORE_PREFIXES = ("/api/", "/a2a", "/lha/", "/.well-known/")
_STATIC_ASSET_EXTS = frozenset(
    {
        ".js",
        ".mjs",
        ".css",
        ".map",
        ".woff",
        ".woff2",
        ".ttf",
        ".otf",
        ".eot",
        ".svg",
        ".png",
        ".jpg",
        ".jpeg",
        ".gif",
        ".webp",
        ".ico",
        ".json",
        ".txt",
        ".wasm",
    }
)
_HASHED_ASSET_RE = re.compile(
    r"^/?(?:media/.+|[^/]+-(?=[A-Za-z0-9_-]*[A-Z0-9])[A-Za-z0-9_-]{8}\.(?:js|mjs|css|woff2?|svg|png))$"
)
# Client SPA route prefixes that carry free-form resource IDs (which may
# contain dots or end in extensions such as `.json` or `.txt`).
_SPA_CLIENT_ROUTE_PREFIXES = frozenset(
    {"insights", "investigations", "c", "config", "dev"}
)

_INLINE_SCRIPT_RE = re.compile(
    r"<script\b([^>]*)>(.*?)</script\s*>", re.IGNORECASE | re.DOTALL
)
_SCRIPT_SRC_ATTR_RE = re.compile(r"\bsrc\s*=", re.IGNORECASE)
_META_OR_COMMENT_RE = re.compile(
    r"<!--.*?(?:-->|\Z)|(<meta\b[^>]*>)", re.IGNORECASE | re.DOTALL
)
_META_NAME_TRUSTED_TYPES_RE = re.compile(
    r"""\bname\s*=\s*(?:"aqua-trusted-types"|'aqua-trusted-types'|aqua-trusted-types\b)""",
    re.IGNORECASE,
)
_META_CONTENT_ONE_RE = re.compile(
    r"""\bcontent\s*=\s*(?:"1"|'1'|1(?=\s|/|>|$))""",
    re.IGNORECASE,
)


class _RequestBodyTooLarge(Exception):
    """Raised internally when a streaming request body exceeds the size cap."""


def _is_a2a_path(path: str) -> bool:
    """Returns whether `path` targets the A2A proxy (`/a2a` or `/a2a/*`).

    Args:
        path: Root-stripped HTTP request path.

    Returns:
        True for `/a2a` and `/a2a/*` routes.
    """
    return path == "/a2a" or path.startswith("/a2a/")


def _is_attachment_path(path: str) -> bool:
    """Returns whether `path` is the download route of one attachment.

    Args:
        path: Root-stripped HTTP request path.

    Returns:
        True for `/api/investigations/{id}/attachments/{sha256}` and for no
        other route under `/api/investigations/`.
    """
    return _ATTACHMENT_PATH_RE.fullmatch(path) is not None


def _strip_root_path(scope: Scope) -> str:
    """Returns the request path of `scope` without its ASGI mount prefix.

    The prefix is stripped only where it ends at a path segment, so a mount
    under `/dash` leaves `/dashboard/healthz` whole. A prefix that ends in `/`
    (`/dash/`, `/`) meets two shapes of path, and both give `/api/goal`:

      * `/dash//api/goal`, from a server that puts the prefix in front of the
        request path as it is, which uvicorn does;
      * `/dash/api/goal`, where the slash that ends the prefix is also the one
        that starts the rest.

    Args:
        scope: Incoming ASGI HTTP connection scope.

    Returns:
        The path as the routes of this app declare it; an empty string when
        the path is the prefix alone.
    """
    path = str(scope.get("path") or "")
    root_path = str(scope.get("root_path") or "")
    if not root_path or not path.startswith(root_path):
        return path
    rest = path[len(root_path) :]
    if not rest or rest.startswith("/"):
        return rest
    return f"/{rest}" if root_path.endswith("/") else path


def _read_forwarded_proto(headers: Mapping[str, str]) -> str:
    """Reads the scheme the first proxy saw, from `X-Forwarded-Proto`.

    Args:
        headers: Request headers with lowercased names.

    Returns:
        The lowercased scheme, or an empty string when the header is absent.
    """
    return (
        (headers.get("x-forwarded-proto") or "")
        .split(",", 1)[0]
        .strip()
        .lower()
    )


def _parse_positive_int_env(name: str, default: int) -> int:
    """Parses a positive integer environment variable, falling back to `default`.

    Args:
        name: Environment variable name.
        default: Default byte limit when unset or invalid.

    Returns:
        Positive integer value.
    """
    raw = os.getenv(name, "").strip()
    if raw:
        try:
            parsed = int(raw)
            if parsed > 0:
                return parsed
        except ValueError:
            pass
    return default


def _resolve_max_request_body_bytes(path: str = "") -> int:
    """Returns the configured maximum request body size in bytes for `path`.

    Chat A2A endpoints (`/a2a` and `/a2a/*`) carry base64-encoded user
    attachments up to 20 MB per file (~27 MiB JSON payload), so they use
    `AQA_MAX_A2A_REQUEST_BODY_BYTES` (default 35 MiB) while JSON `/api/*`
    write routes keep the tighter `AQA_MAX_REQUEST_BODY_BYTES` (default 2 MiB).

    Args:
        path: Optional root-stripped HTTP request path.

    Returns:
        Positive byte limit for the target route.
    """
    if _is_a2a_path(path):
        return _parse_positive_int_env(
            "AQA_MAX_A2A_REQUEST_BODY_BYTES",
            _DEFAULT_MAX_A2A_REQUEST_BODY_BYTES,
        )
    return _parse_positive_int_env(
        "AQA_MAX_REQUEST_BODY_BYTES",
        _DEFAULT_MAX_REQUEST_BODY_BYTES,
    )


def _format_body_too_large_message(max_bytes: int) -> str:
    """Formats a clear HTTP 413 error message including the active byte limit.

    Args:
        max_bytes: Active request body limit in bytes.

    Returns:
        Human-readable error string naming the limit.
    """
    mib = 1024 * 1024
    if max_bytes >= mib and max_bytes % mib == 0:
        limit = f"{max_bytes // mib} MiB"
    elif max_bytes >= mib:
        limit = f"{max_bytes / mib:.1f} MiB"
    else:
        limit = f"{max_bytes} bytes"
    return f"Request body too large (limit is {limit})."


def _should_trust_iap_header() -> bool:
    """Returns whether `X-Goog-Authenticated-User-Email` should be trusted.

    Only trusted when `AQA_TRUST_IAP_HEADER` is explicitly enabled so clients
    cannot spoof the audit actor when deployed without IAP.

    Returns:
        True when IAP actor extraction is enabled.
    """
    return os.getenv("AQA_TRUST_IAP_HEADER", "").strip().lower() in (
        "1",
        "true",
        "yes",
    )


def _parse_host_port(
    authority: str, default_port: int
) -> tuple[str, int] | None:
    """Parses a Host or Origin authority into a normalized `(hostname, port)`.

    Args:
        authority: Raw authority string such as `example.com` or `[::1]:8080`.
        default_port: Default port implied by the request scheme.

    Returns:
        Lowercased `(hostname, port)` tuple, or None if invalid.
    """
    if not authority or any(ch in authority for ch in "/\\@ \t\r\n"):
        return None
    try:
        parsed = urllib.parse.urlsplit(f"http://{authority}")
        hostname = parsed.hostname
        port = parsed.port
    except ValueError:
        return None
    if not hostname:
        return None
    return hostname.lower(), (port if port is not None else default_port)


def is_same_origin_request(
    origin: str, host: str, request_scheme: str = ""
) -> bool:
    """Checks whether an `Origin` header matches the request `Host` header.

    When `request_scheme` is `"http"` or `"https"`, an implicit port on `host`
    defaults to that scheme's port so cross-scheme origins (`https://host`
    against an HTTP request on `Host: host`) are rejected. An origin of the
    other scheme is accepted only when `host` names its port itself: a port
    implied by `request_scheme` belongs to that scheme, so
    `http://host:443` does not match an HTTPS request on `Host: host`.

    Args:
        origin: Value of the `Origin` HTTP header.
        host: Value of the `Host` HTTP header.
        request_scheme: Effective request scheme (`"http"` or `"https"`, in
            any letter case), or empty string when unknown (e.g. behind a
            proxy omitting `X-Forwarded-Proto`).

    Returns:
        True if `origin` is a valid HTTP(S) origin whose host and effective
        port match `host`.
    """
    try:
        parsed = urllib.parse.urlsplit(origin.strip())
        origin_port = parsed.port
    except ValueError:
        return False
    if parsed.scheme not in ("http", "https"):
        return False
    if parsed.username is not None or parsed.password is not None:
        return False
    if parsed.path or parsed.query or parsed.fragment:
        return False
    if not parsed.hostname:
        return False
    origin_default = 443 if parsed.scheme == "https" else 80
    resolved_origin = (
        parsed.hostname.lower(),
        origin_port if origin_port is not None else origin_default,
    )
    request_scheme = request_scheme.strip().lower()
    host_default = (
        (443 if request_scheme == "https" else 80)
        if request_scheme in ("http", "https")
        else origin_default
    )
    resolved_host = _parse_host_port(host.strip(), host_default)
    if resolved_host is None or resolved_origin != resolved_host:
        return False
    if request_scheme in ("http", "https") and parsed.scheme != request_scheme:
        # -1 is not a port `host` can name, so the two parses agree only when
        # `host` carries an explicit port.
        return _parse_host_port(host.strip(), -1) == resolved_host
    return True


def check_csrf_headers(
    headers: dict[str, str], *, request_scheme: str = ""
) -> str | None:
    """Validates CSRF browser headers on state-changing HTTP requests.

    Security assumptions:
      1. Direct CLI, test, and server-to-server requests that send neither
         `Sec-Fetch-Site` nor `Origin` are allowed.
      2. Browser cross-origin requests always send `Origin` and/or
         `Sec-Fetch-Site` and cannot attach `X-Forwarded-Host` without a CORS
         preflight, which this server rejects (OPTIONS -> 405).
      3. When `X-Forwarded-Proto` is provided or the ASGI connection scheme is
         `https`, the `Origin` scheme must match the effective request scheme
         unless `Host` explicitly specifies the origin's port. Plain `http`
         without `X-Forwarded-Proto` accepts `https://host` against `Host: host`
         so TLS-terminating proxies that omit `X-Forwarded-Proto` do not break
         same-origin writes.

    Args:
        headers: Lowercased HTTP request header mapping.
        request_scheme: Optional ASGI request scheme (`"http"` or `"https"`).

    Returns:
        Refusal message string when the request is cross-site, or None when
        allowed.
    """
    fetch_site = (headers.get("sec-fetch-site") or "").strip().lower()
    if fetch_site and fetch_site not in _CSRF_ALLOWED_FETCH_SITES:
        return "Cross-site request blocked."
    origin = (headers.get("origin") or "").strip()
    if origin:
        forwarded_proto = _read_forwarded_proto(headers)
        normalized_scheme = request_scheme.strip().lower()
        effective_scheme = (
            forwarded_proto
            if forwarded_proto in ("http", "https")
            else ("https" if normalized_scheme == "https" else "")
        )
        forwarded_scheme = (
            forwarded_proto if forwarded_proto in ("http", "https") else ""
        )
        forwarded_host = (
            (headers.get("x-forwarded-host") or "").split(",", 1)[0].strip()
        )
        matches_host = is_same_origin_request(
            origin, headers.get("host", ""), request_scheme=effective_scheme
        )
        matches_forwarded = bool(forwarded_host) and is_same_origin_request(
            origin, forwarded_host, request_scheme=forwarded_scheme
        )
        if not (matches_host or matches_forwarded):
            return "Cross-origin request blocked."
    return None


def _extract_scope_headers(scope: Scope) -> dict[str, str]:
    """Decodes ASGI scope headers into a lowercased string mapping.

    Args:
        scope: Incoming ASGI HTTP connection scope.

    Returns:
        Dictionary mapping lowercased header names to latin-1 strings.
    """
    decoded: dict[str, str] = {}
    for raw_name, raw_value in scope.get("headers") or ():
        name = raw_name.decode("latin-1").lower()
        decoded[name] = raw_value.decode("latin-1")
    return decoded


def _extract_query_agent_key(scope: Scope) -> str:
    """Extracts the sanitized `agent_key` query parameter from an ASGI scope.

    Args:
        scope: Incoming ASGI HTTP connection scope.

    Returns:
        Sanitized `agent_key` value, or empty string when absent.
    """
    raw_query = scope.get("query_string") or b""
    query = urllib.parse.parse_qs(raw_query.decode("latin-1"))
    values = query.get("agent_key") or []
    return sanitize_log_field(values[0]) if values else ""


def _extract_body_agent_key(body: bytes) -> str:
    """Extracts a sanitized `agent_key` from a JSON object request body.

    Args:
        body: Raw request body bytes captured while the handler read the body.

    Returns:
        Sanitized `agent_key` value, or empty string when absent or non-JSON.
    """
    if not body:
        return ""
    try:
        parsed = json.loads(body)
    except (ValueError, UnicodeDecodeError):
        return ""
    if not isinstance(parsed, dict):
        return ""
    raw_key = parsed.get("agent_key")
    if not isinstance(raw_key, str):
        return ""
    return sanitize_log_field(raw_key)


def _extract_audit_agent_key(
    scope: Scope,
    path: str = "",
    body: bytes = b"",
) -> str:
    """Resolves the sanitized `agent_key` for `ui_write_audit` logging.

    Routes that carry `agent_key` in the JSON body (such as `PUT /api/schedule`)
    prefer the body value over any query parameter; other routes prefer the
    query parameter and fall back to the JSON body.

    Args:
        scope: Incoming ASGI HTTP connection scope.
        path: Root-stripped HTTP request path.
        body: Optional request body bytes captured from the request stream.

    Returns:
        Sanitized `agent_key` value, or `"default"` when absent.
    """
    query_key = _extract_query_agent_key(scope)
    body_key = _extract_body_agent_key(body)
    if path in _BODY_AGENT_KEY_PATHS:
        return body_key or query_key or "default"
    return query_key or body_key or "default"


def _is_audited_path(path: str) -> bool:
    """Returns whether `path` belongs to a write-audited API or chat prefix.

    Args:
        path: Root-stripped HTTP request path.

    Returns:
        True for `/api/*`, `/a2a*`, and `/lha/*` paths.
    """
    return (
        path.startswith("/api/")
        or _is_a2a_path(path)
        or path.startswith("/lha/")
    )


def _is_no_store_path(path: str) -> bool:
    """Returns whether responses on `path` must carry `Cache-Control: no-store`.

    Args:
        path: Root-stripped HTTP request path.

    Returns:
        True for dynamic API, A2A, chat, and discovery endpoints.
    """
    return path == "/a2a" or path.startswith(_NO_STORE_PREFIXES)


class _GZipExceptStreamingMiddleware:
    """Applies Starlette's GZipMiddleware while keeping SSE streams unbuffered.

    Attachment downloads are passed through as stored: all but the inline
    image types are served as `application/octet-stream`, so GZipMiddleware
    cannot tell a file that is already compressed from one that is not.
    """

    def __init__(self, asgi_app: ASGIApp, minimum_size: int = 1024) -> None:
        """Wraps an ASGI application with selective GZip compression.

        Args:
            asgi_app: Inner ASGI application.
            minimum_size: Minimum response byte size before compressing.
        """
        self._app = asgi_app
        self._gzip = GZipMiddleware(asgi_app, minimum_size=minimum_size)

    async def __call__(
        self, scope: Scope, receive: Receive, send: Send
    ) -> None:
        """Bypasses gzip on `/a2a*` and attachment downloads; compresses other replies.

        Args:
            scope: Incoming ASGI connection scope.
            receive: ASGI receive callable.
            send: ASGI send callable.
        """
        if scope["type"] != "http":
            await self._app(scope, receive, send)
            return
        path = _strip_root_path(scope)
        if _is_a2a_path(path) or _is_attachment_path(path):
            await self._app(scope, receive, send)
            return
        await self._gzip(scope, receive, send)


class SecurityAndAuditMiddleware:
    """Pure ASGI middleware for the IAP JWT, CSRF, body limits, headers, audits.

    Verifies the IAP identity token when verification is on, refuses
    cross-site writes and oversized bodies, sets the security headers, and
    writes one audit line per write.

    Implemented as a raw ASGI wrapper so SSE streams (`/a2a`) and chunked
    attachment streams are relayed without buffering.
    """

    def __init__(self, asgi_app: ASGIApp) -> None:
        """Wraps an ASGI application with security controls and write auditing.

        Args:
            asgi_app: Inner ASGI application to invoke.
        """
        self._app = asgi_app

    async def __call__(
        self, scope: Scope, receive: Receive, send: Send
    ) -> None:
        """Applies IAP, CSRF, size limit, security headers, and write audits.

        Args:
            scope: Incoming ASGI connection scope.
            receive: ASGI receive callable.
            send: ASGI send callable.
        """
        if scope["type"] != "http":
            await self._app(scope, receive, send)
            return

        method = str(scope.get("method") or "").upper()
        path = _strip_root_path(scope)

        headers = _extract_scope_headers(scope)
        scheme = str(scope.get("scheme") or "").lower()
        forwarded_proto = _read_forwarded_proto(headers)
        is_https = scheme == "https" or forwarded_proto == "https"
        should_audit = method in _AUDIT_WRITE_METHODS and _is_audited_path(path)
        no_store = _is_no_store_path(path)
        head_only = method == "HEAD"
        status_code = 500
        response_started = False
        iap_email = ""

        async def send_guarded(message: Message) -> None:
            """Injects security headers, strips HEAD bodies, and records statuses.

            Args:
                message: Outbound ASGI response message.
            """
            nonlocal status_code, response_started
            if message["type"] == "http.response.start":
                response_started = True
                status_code = int(message["status"])
                resp_headers = MutableHeaders(scope=message)
                resp_headers.setdefault("x-content-type-options", "nosniff")
                resp_headers.setdefault("referrer-policy", "no-referrer")
                if is_https:
                    resp_headers.setdefault(
                        "strict-transport-security",
                        "max-age=31536000; includeSubDomains",
                    )
                if no_store:
                    resp_headers.setdefault("cache-control", "no-store")
            elif head_only and message["type"] == "http.response.body":
                message = {**message, "body": b""}
            await send(message)

        max_bytes = _resolve_max_request_body_bytes(path)
        received_bytes = 0
        should_inspect_body = (
            should_audit
            and path.startswith("/api/")
            and (
                path in _BODY_AGENT_KEY_PATHS
                or not _extract_query_agent_key(scope)
            )
        )
        audit_body = bytearray()
        audit_body_truncated = False

        async def receive_bounded() -> Message:
            """Enforces the streaming request body byte cap.

            Returns:
                Incoming ASGI request message.

            Raises:
                _RequestBodyTooLarge: When cumulative body bytes exceed the cap.
            """
            nonlocal received_bytes, audit_body_truncated
            message = await receive()
            if message["type"] == "http.request":
                chunk = message.get("body") or b""
                received_bytes += len(chunk)
                if received_bytes > max_bytes:
                    raise _RequestBodyTooLarge()
                if should_inspect_body and not audit_body_truncated and chunk:
                    if (
                        len(audit_body) + len(chunk)
                        <= _MAX_AUDIT_BODY_INSPECT_BYTES
                    ):
                        audit_body.extend(chunk)
                    else:
                        audit_body.clear()
                        audit_body_truncated = True
            return message

        try:
            if _IAP_VERIFY_JWT and path not in _IAP_SKIP_PATHS:
                iap_email, iap_refusal = await _verify_iap_assertion(headers)
                if iap_refusal:
                    response = JSONResponse(
                        {"error": iap_refusal}, status_code=401
                    )
                    await response(scope, receive, send_guarded)
                    return
            if method not in _CSRF_SAFE_METHODS:
                if refusal := check_csrf_headers(
                    headers, request_scheme=scheme
                ):
                    response = JSONResponse({"error": refusal}, status_code=403)
                    await response(scope, receive, send_guarded)
                    return
                content_length = headers.get("content-length", "").strip()
                if content_length:
                    try:
                        if int(content_length) > max_bytes:
                            response = JSONResponse(
                                {
                                    "error": _format_body_too_large_message(
                                        max_bytes
                                    )
                                },
                                status_code=413,
                            )
                            await response(scope, receive, send_guarded)
                            return
                    except ValueError:
                        pass
            inbound_receive = (
                receive_bounded if method not in _CSRF_SAFE_METHODS else receive
            )
            inner_scope = {**scope, "method": "GET"} if head_only else scope
            await self._app(inner_scope, inbound_receive, send_guarded)
        except _RequestBodyTooLarge:
            if not response_started:
                response = JSONResponse(
                    {"error": _format_body_too_large_message(max_bytes)},
                    status_code=413,
                )
                await response(scope, receive, send_guarded)
        finally:
            if should_audit:
                # With JWT verification on, the signed claim is the only
                # identity: a refused request can still carry any value in the
                # unsigned header.
                if _IAP_VERIFY_JWT:
                    raw_actor = iap_email
                elif _should_trust_iap_header():
                    raw_actor = headers.get(
                        "x-goog-authenticated-user-email", ""
                    )
                else:
                    raw_actor = ""
                actor = sanitize_log_field(raw_actor) or "local"
                agent_key = _extract_audit_agent_key(
                    scope,
                    path=path,
                    body=bytes(audit_body) if not audit_body_truncated else b"",
                )
                logger.info(
                    "ui_write_audit method=%s path=%s agent_key=%s actor=%s status=%d",
                    method,
                    sanitize_log_field(path),
                    agent_key,
                    actor,
                    status_code,
                )


def hash_inline_scripts(html: str) -> list[str]:
    """Computes CSP `'sha256-...'` source hashes for inline `<script>` tags.

    External scripts carrying a `src` attribute are skipped.

    Args:
        html: HTML document text.

    Returns:
        List of CSP SHA-256 hash expressions in document order.
    """
    hashes: list[str] = []
    for attributes, body in _INLINE_SCRIPT_RE.findall(html):
        if not _SCRIPT_SRC_ATTR_RE.search(attributes):
            digest = hashlib.sha256(body.encode("utf-8")).digest()
            encoded = base64.b64encode(digest).decode("ascii")
            hashes.append(f"'sha256-{encoded}'")
    return hashes


def has_trusted_types_meta(html: str) -> bool:
    """Checks whether `html` declares the `aqua-trusted-types` meta tag.

    Skips HTML comments so commented-out tags are ignored.

    Args:
        html: HTML document text.

    Returns:
        True when `<meta name="aqua-trusted-types" content="1">` is present.
    """
    for match in _META_OR_COMMENT_RE.finditer(html):
        tag = match.group(1)
        if (
            tag
            and _META_NAME_TRUSTED_TYPES_RE.search(tag)
            and _META_CONTENT_ONE_RE.search(tag)
        ):
            return True
    return False


def build_shell_csp(html: str) -> str:
    """Builds the strict Content-Security-Policy header for the HTML shell.

    Hashes inline `<script>` tags dynamically, enforces Trusted Types for
    script sinks, restricts images to same-origin/data/blob URIs (blocking
    remote image tracking), allows Angular component inline styles
    (`'unsafe-inline'`) and self-hosted/data fonts, and restricts form targets
    to `'self'`.

    Args:
        html: Served `index.html` document string.

    Returns:
        Serialized Content-Security-Policy header value.
    """
    if not has_trusted_types_meta(html):
        logger.warning(
            'Served HTML shell is missing <meta name="aqua-trusted-types" '
            'content="1">; enforcing strict Trusted Types CSP anyway.'
        )
    script_sources = " ".join(("'self'", *hash_inline_scripts(html)))
    directives = [
        "default-src 'self'",
        "img-src 'self' data: blob:",
        "style-src 'self' 'unsafe-inline'",
        "font-src 'self' data:",
        f"script-src {script_sources}",
        "connect-src 'self'",
        "object-src 'none'",
        "base-uri 'self'",
        "form-action 'self'",
        "frame-ancestors 'none'",
        "require-trusted-types-for 'script'",
        "trusted-types angular angular#bundler angular#components google#safe",
    ]
    return "; ".join(directives)


# --------------------------------------------------------------------------- #
# Backend client and outbound HTTP hooks                                      #
# --------------------------------------------------------------------------- #

# Set only while `build_read_only_dashboard_app`'s app serves a request, so
# a viewer and the regular `app` can share a process without sharing a backend.
_viewer_backend: contextvars.ContextVar[Any] = contextvars.ContextVar(
    "aqua_viewer_backend", default=None
)


@functools.cache
def _create_default_backend_client() -> AgentRuntimeClient | AdkHttpClient:
    """Returns the backend client for a deployed engine or a local agent server.

    Returns:
        Cached backend client instance (`AgentRuntimeClient` or `AdkHttpClient`).
    """
    return build_client_from_env()


def _get_backend_client() -> Any:
    """Returns the backend the current request reads from.

    Returns:
        The host's backend inside a viewer (`build_read_only_dashboard_app`),
        otherwise the environment's (`_create_default_backend_client`).
    """
    backend = _viewer_backend.get()
    if backend is None:
        return _create_default_backend_client()
    return backend


async def _forward(
    method: str, url: str, *, headers: dict[str, str], content: bytes | None
) -> Any:
    """Executes a non-streaming outbound HTTP request to the upstream backend.

    Args:
        method: HTTP method (e.g. GET, POST).
        url: Destination upstream URL.
        headers: Request HTTP headers.
        content: Raw request payload bytes, or None.

    Returns:
        httpx.Response from the upstream server.
    """
    async with httpx.AsyncClient(
        timeout=httpx.Timeout(60.0), headers=build_usage_headers()
    ) as http:
        return await http.request(method, url, content=content, headers=headers)


def _create_streaming_client() -> Any:
    """Creates an HTTP client with a generous timeout for streaming A2A responses.

    Returns:
        Configured `httpx.AsyncClient` instance.
    """
    return httpx.AsyncClient(
        timeout=httpx.Timeout(300.0), headers=build_usage_headers()
    )


# --------------------------------------------------------------------------- #
# FastAPI app wiring and OpenAPI schema assembly                              #
# --------------------------------------------------------------------------- #


class _DashboardApp(FastAPI):
    """FastAPI application publishing typed request bodies in OpenAPI."""

    def openapi(self) -> dict[str, Any]:
        """Builds and caches the OpenAPI schema with typed request schemas.

        Returns:
            OpenAPI 3.1 document dictionary.
        """
        return build_openapi_schema(self)


_ENABLE_OPENAPI_DOCS = os.getenv(
    "AQA_ENABLE_OPENAPI_DOCS", ""
).strip().lower() in (
    "1",
    "true",
    "yes",
)

app = _DashboardApp(
    title="AQA FastAPI dashboard",
    docs_url="/docs" if _ENABLE_OPENAPI_DOCS else None,
    redoc_url="/redoc" if _ENABLE_OPENAPI_DOCS else None,
    openapi_url="/openapi.json" if _ENABLE_OPENAPI_DOCS else None,
)
app.add_middleware(_GZipExceptStreamingMiddleware, minimum_size=1024)
app.add_middleware(SecurityAndAuditMiddleware)

# --------------------------------------------------------------------------- #
# IAP JWT verification (defense-in-depth).
#
# Cloud Run IAP already blocks unauthenticated requests.
# `SecurityAndAuditMiddleware` verifies the signed JWT header so a request
# that bypasses the platform (e.g. direct network access) is still rejected,
# and records the verified email as the actor of the write audit.
#
# Terraform sets AQA_IAP_VERIFY_JWT and AQA_IAP_EXPECTED_AUDIENCE when
# ui_iap_enabled is true.
# --------------------------------------------------------------------------- #

_IAP_VERIFY_JWT = os.getenv("AQA_IAP_VERIFY_JWT", "").strip().lower() in (
    "1",
    "true",
    "yes",
)
_IAP_EXPECTED_AUDIENCE = os.getenv("AQA_IAP_EXPECTED_AUDIENCE", "").strip()
_IAP_SKIP_PATHS = frozenset({"/healthz"})
_iap_request: google.auth.transport.requests.Request | None = None


def _get_iap_request() -> google.auth.transport.requests.Request:
    """Returns a cached transport for fetching Google's IAP public keys.

    Returns:
        The process-wide `google.auth` HTTP transport.
    """
    global _iap_request
    if _iap_request is None:
        _iap_request = google.auth.transport.requests.Request()
    return _iap_request


def verify_iap_jwt(token: str) -> Mapping[str, Any]:
    """Verifies an IAP JWT signature, audience, issuer, and email claim.

    Args:
        token: The raw JWT from the ``X-Goog-IAP-JWT-Assertion`` header.

    Returns:
        The decoded JWT claims.

    Raises:
        ValueError: If the token is invalid, expired, or claims are wrong.
    """
    if not _IAP_EXPECTED_AUDIENCE:
        raise ValueError("IAP audience is not configured")
    claims = google.oauth2.id_token.verify_token(
        token,
        _get_iap_request(),
        audience=_IAP_EXPECTED_AUDIENCE,
        certs_url="https://www.gstatic.com/iap/verify/public_key",
    )
    if claims.get("iss") != "https://cloud.google.com/iap":
        raise ValueError(f"unexpected issuer: {claims.get('iss')!r}")
    if not claims.get("email"):
        raise ValueError("IAP JWT has no email claim")
    return claims


async def _verify_iap_assertion(headers: Mapping[str, str]) -> tuple[str, str]:
    """Verifies the IAP JWT of a request, off the event loop.

    Args:
        headers: Request headers with lowercased names.

    Returns:
        Tuple `(email, refusal)`: the verified email claim and an empty
        refusal, or an empty email and the 401 error text.
    """
    jwt_token = headers.get("x-goog-iap-jwt-assertion")
    if not jwt_token:
        return "", "Missing IAP JWT header"
    try:
        claims = await asyncio.to_thread(verify_iap_jwt, jwt_token)
    except Exception as exc:
        logger.warning("IAP JWT verification failed: %s", exc)
        return "", "Invalid IAP JWT"
    return str(claims.get("email") or ""), ""


_runtime = UiRuntime(globals())

# `UiRuntime.get_adc_token` reads this name from the module namespace.
get_adc_token = agent_client.get_adc_token


def _normalize_ref_schemas(node: Any) -> None:
    """Strips redundant sibling keywords from `$ref` response schemas.

    When a FastAPI route annotates `-> dict[str, Any]` alongside
    `responses={200: {"model": Model}}`, FastAPI merges the return annotation
    keys (`type`, `additionalProperties`, `title`) beside `$ref`. Keeping only
    `$ref` ensures OpenAPI code generators resolve the named component schema
    directly.

    Args:
        node: Mutable OpenAPI schema dictionary or list to normalize in place.
    """
    if isinstance(node, dict):
        if "$ref" in node and len(node) > 1:
            ref = node["$ref"]
            node.clear()
            node["$ref"] = ref
            return
        for value in node.values():
            _normalize_ref_schemas(value)
    elif isinstance(node, list):
        for item in node:
            _normalize_ref_schemas(item)


def build_openapi_schema(fastapi_app: FastAPI = app) -> dict[str, Any]:
    """Builds the OpenAPI schema, including typed JSON request body schemas.

    Args:
        fastapi_app: Target FastAPI application to inspect.

    Returns:
        OpenAPI 3.1 document dictionary cached on `fastapi_app.openapi_schema`.
    """
    if fastapi_app.openapi_schema is not None:
        return fastapi_app.openapi_schema
    schema = get_openapi(
        title=fastapi_app.title,
        version=fastapi_app.version,
        routes=fastapi_app.routes,
    )
    components = schema.setdefault("components", {})
    schemas = components.setdefault("schemas", {})
    for model in REQUEST_BODY_MODELS:
        model_schema = model.model_json_schema(
            ref_template="#/components/schemas/{model}"
        )
        nested_defs = model_schema.pop("$defs", None)
        if isinstance(nested_defs, dict):
            for def_name, def_schema in nested_defs.items():
                schemas.setdefault(def_name, def_schema)
        schemas[model.__name__] = model_schema
    _normalize_ref_schemas(schema.get("paths") or {})
    fastapi_app.openapi_schema = schema
    return schema


# --------------------------------------------------------------------------- #
# Dashboard shell and static bundle serving                                   #
# --------------------------------------------------------------------------- #

VIEWER_META_TAG = '<meta name="aqua-viewer" content="1">'
"""Marks a shell served by a viewer (`build_read_only_dashboard_app`)."""

# Comments are matched and skipped so a `<head` inside a comment is ignored.
_HEAD_OPEN_OR_COMMENT = re.compile(
    r"<!--.*?(?:-->|\Z)|(<head\b[^>]*>)", re.IGNORECASE | re.DOTALL
)


def _matches_etag(if_none_match: str | None, etag: str) -> bool:
    """Checks whether an `If-None-Match` header matches `etag`.

    Args:
        if_none_match: Raw `If-None-Match` header value, or None.
        etag: Quoted ETag string for the current representation.

    Returns:
        True when the client already holds the matching representation.
    """
    if not if_none_match:
        return False
    target = etag.removeprefix("W/").strip()
    for raw in if_none_match.split(","):
        etag_candidate = raw.strip()
        if (
            etag_candidate == "*"
            or etag_candidate.removeprefix("W/").strip() == target
        ):
            return True
    return False


def _build_file_etag(stat_result: os.stat_result) -> str:
    """Computes a stable quoted ETag from file mtime and size.

    Args:
        stat_result: Result of `os.stat` for a static bundle file.

    Returns:
        Quoted SHA-256 prefix ETag string.
    """
    tag = f"{stat_result.st_mtime_ns}:{stat_result.st_size}".encode()
    return f'"{hashlib.sha256(tag).hexdigest()[:24]}"'


@functools.lru_cache(maxsize=8)
def _load_cached_shell(
    index_path: str, mtime_ns: int, size: int, is_viewer: bool
) -> tuple[str | None, str, str]:
    """Loads, optionally marks for viewer mode, and hashes the HTML shell.

    Keyed by file mtime and size so repeated requests hit memory with zero disk
    I/O while updated builds on disk refresh automatically.

    Args:
        index_path: Path to the bundle `index.html`.
        mtime_ns: File modification time in nanoseconds.
        size: File size in bytes.
        is_viewer: Whether to inject `VIEWER_META_TAG` inside `<head>`.

    Returns:
        Tuple of `(html_or_none, csp_header, etag)`. `html_or_none` is None
        only when `is_viewer` is True and `<head>` is absent.
    """
    del mtime_ns, size
    with open(index_path, encoding="utf-8") as index:
        html = index.read()
    if is_viewer:
        marked = False
        for match in _HEAD_OPEN_OR_COMMENT.finditer(html):
            if match.group(1):
                end = match.end()
                html = html[:end] + VIEWER_META_TAG + html[end:]
                marked = True
                break
        if not marked:
            return None, "", ""
    csp = build_shell_csp(html)
    etag = f'"{hashlib.sha256(html.encode("utf-8")).hexdigest()[:24]}"'
    return html, csp, etag


def _serve_shell(request: Request) -> Response:
    """Serves the bundle's `index.html` with cached CSP, COOP, and ETag.

    Args:
        request: Incoming HTTP request, read for its `If-None-Match` header.

    Returns:
        HTMLResponse (or 304 Response) carrying the shell and its security
        headers, or a 500 PlainTextResponse inside a viewer with no `<head>`.
    """
    stat_result = os.stat(V2_INDEX)
    is_viewer = _viewer_backend.get() is not None
    html, csp, etag = _load_cached_shell(
        V2_INDEX, stat_result.st_mtime_ns, stat_result.st_size, is_viewer
    )
    if html is None:
        return PlainTextResponse(
            "The dashboard's index.html has no <head> to mark read-only.",
            status_code=500,
        )
    headers = {
        "content-security-policy": csp,
        "x-content-type-options": "nosniff",
        "cross-origin-opener-policy": "same-origin",
        "cache-control": "no-cache",
        "etag": etag,
    }
    if not is_viewer and _matches_etag(
        request.headers.get("if-none-match"), etag
    ):
        return Response(status_code=304, headers=headers)
    return HTMLResponse(html, headers=headers)


def _serve_static_file(
    candidate: str, spa_path: str, request: Request
) -> Response:
    """Serves one static bundle file with caching headers and ETag 304 support.

    Args:
        candidate: Resolved filesystem path inside `STATIC_V2_DIR`.
        spa_path: Request path relative to the bundle root.
        request: Incoming HTTP request.

    Returns:
        FileResponse or 304 Response with appropriate `Cache-Control`.
    """
    stat_result = os.stat(candidate)
    etag = _build_file_etag(stat_result)
    cache_control = (
        "public, max-age=31536000, immutable"
        if _HASHED_ASSET_RE.search(spa_path)
        else "no-cache"
    )
    headers = {
        "cache-control": cache_control,
        "etag": etag,
    }
    if _matches_etag(request.headers.get("if-none-match"), etag):
        return Response(status_code=304, headers=headers)
    return FileResponse(candidate, headers=headers, stat_result=stat_result)


def _has_static_asset_extension(spa_path: str) -> bool:
    """Returns whether `spa_path` ends with a known static asset file extension.

    Args:
        spa_path: Request path relative to the SPA root.

    Returns:
        True when the trailing path segment has a static file extension.
    """
    base = spa_path.rsplit("/", 1)[-1]
    _, ext = os.path.splitext(base)
    return ext.lower() in _STATIC_ASSET_EXTS


@app.api_route("/", methods=["GET", "HEAD"], include_in_schema=False)
async def serve_dashboard_shell(request: Request) -> Response:
    """Serves the dashboard shell `index.html` or build instructions if absent.

    Returns 503 rather than 404 when the bundle is missing while keeping API
    routes accessible.

    Args:
        request: Incoming HTTP request.

    Returns:
        The shell (`_serve_shell`), or PlainTextResponse on 503.
    """
    if BUNDLE_AVAILABLE:
        return _serve_shell(request)
    return PlainTextResponse(
        _NO_BUNDLE.format(dir=STATIC_V2_DIR), status_code=503
    )


def _attach_router(fastapi_app: FastAPI, sub_router: APIRouter) -> None:
    """Registers each route in `sub_router` directly onto `fastapi_app`.

    Registering routes directly keeps every `APIRoute` at the top level of
    `app.routes` rather than nested inside FastAPI's `_IncludedRouter` wrapper,
    so route-inspection tests and read-only hosts see each route path directly.

    Args:
        fastapi_app: Target FastAPI application.
        sub_router: Modular `APIRouter` whose routes should be attached.
    """
    for route in sub_router.routes:
        if isinstance(route, APIRoute):
            fastapi_app.add_api_route(
                route.path,
                route.endpoint,
                response_model=route.response_model,
                status_code=route.status_code,
                tags=list(route.tags),
                dependencies=list(route.dependencies),
                summary=route.summary,
                description=route.description,
                response_description=route.response_description,
                responses=dict(route.responses),
                deprecated=route.deprecated,
                methods=(
                    list(route.methods) if route.methods is not None else None
                ),
                operation_id=route.operation_id,
                include_in_schema=route.include_in_schema,
                response_class=route.response_class,
                name=route.name,
                openapi_extra=route.openapi_extra,
            )


# Register API and chat routers before SPA catch-all routes.
_attach_router(app, build_dashboard_router(_runtime))
_attach_router(app, build_insights_router(_runtime))
_attach_router(app, build_investigations_router(_runtime))
_attach_router(app, build_config_router(_runtime))
_attach_router(app, build_chat_router(_runtime))


# First path segments the SPA catch-all must never answer with HTML.
_API_DATA_PREFIXES = frozenset({"api", "healthz"})
_NOT_IMPLEMENTED_501 = frozenset({"lha", "a2a", ".well-known", "feedback"})


def _build_local_redirect_target(
    sub_path: str, query: str, root_path: str = ""
) -> str:
    """Builds a strictly same-origin root-relative redirect target.

    Args:
        sub_path: Trailing path segments captured after `/v2`.
        query: Optional raw query string without leading `?`.
        root_path: Optional ASGI mount prefix (e.g. `"/dash"`).

    Returns:
        Root-relative path on the current origin, preserving `root_path` and
        `query`.
    """
    decoded_prefix = urllib.parse.unquote(sub_path)
    # A percent-encoded control character (`%0d%0a`) is refused like a raw one.
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in sub_path + decoded_prefix):
        clean = ""
    elif decoded_prefix.lstrip("/\\") != sub_path.lstrip("/\\"):
        clean = decoded_prefix.lstrip("/\\")
    else:
        clean = sub_path.lstrip("/\\")
    prefix = root_path.rstrip("/")
    target = f"{prefix}/{clean}" if clean else (f"{prefix}/" if prefix else "/")
    parsed = urllib.parse.urlsplit(target)
    if (
        parsed.scheme
        or parsed.netloc
        or target.startswith(("//", "/\\"))
        or urllib.parse.unquote(target).startswith(("//", "/\\"))
    ):
        target = f"{prefix}/" if prefix else "/"
    safe_query = "".join(ch for ch in query if ord(ch) >= 32 and ord(ch) != 127)
    return f"{target}?{safe_query}" if safe_query else target


def _find_allowed_methods(
    routes: list[Any],
    scope: Scope,
    *,
    exclude_endpoints: frozenset[Any],
) -> list[str]:
    """Returns sorted HTTP methods registered for the path in `scope`.

    Inspects non-catch-all routes via Starlette's matcher so wrong-method
    requests to existing paths answer 405 Method Not Allowed rather than 404
    or 501.

    Args:
        routes: Application route table (`app.routes`).
        scope: Incoming ASGI HTTP connection scope.
        exclude_endpoints: Catch-all endpoint callables to skip.

    Returns:
        Sorted list of allowed HTTP method names, or empty list when no
        registered route matches the path.
    """
    allowed: set[str] = set()
    for route in routes:
        if getattr(route, "endpoint", None) in exclude_endpoints:
            continue
        match, _ = route.matches(scope)
        if match == Match.PARTIAL:
            route_methods = getattr(route, "methods", None) or set()
            allowed.update(route_methods)
            if "GET" in route_methods:
                allowed.add("HEAD")
    return sorted(allowed)


def _build_method_not_allowed(request: Request) -> JSONResponse | None:
    """Builds the 405 for a path another method of a registered route serves.

    Args:
        request: Incoming HTTP request that reached a catch-all route.

    Returns:
        JSON 405 response with an `Allow` header, or None when no registered
        route matches the path.
    """
    allowed = _find_allowed_methods(
        request.app.routes,
        request.scope,
        exclude_endpoints=frozenset({reject_unknown_api_path, serve_spa}),
    )
    if not allowed:
        return None
    return JSONResponse(
        {"detail": "Method Not Allowed"},
        status_code=405,
        headers={"Allow": ", ".join(allowed)},
    )


@app.api_route(
    "/api/{unknown_path:path}",
    methods=["GET", "POST", "PUT", "DELETE", "PATCH"],
    include_in_schema=False,
)
async def reject_unknown_api_path(
    unknown_path: str, request: Request
) -> Response:
    """Returns JSON 405 for wrong methods on existing `/api/*` paths, else 404.

    Args:
        unknown_path: Unmatched path suffix under `/api/`.
        request: Incoming HTTP request.

    Returns:
        JSON 405 response with `Allow` header when another method exists on the
        same path.

    Raises:
        HTTPException: Raises HTTP 404 Not Found when no route matches the path.
    """
    del unknown_path
    if refusal := _build_method_not_allowed(request):
        return refusal
    raise HTTPException(status_code=404, detail="Not Found")


@app.api_route("/v2", methods=["GET", "HEAD"], include_in_schema=False)
@app.api_route(
    "/v2/{sub_path:path}", methods=["GET", "HEAD"], include_in_schema=False
)
async def redirect_v2_path(
    request: Request, sub_path: str = ""
) -> RedirectResponse:
    """Permanently redirects `/v2` paths to root-relative paths.

    Args:
        request: Incoming HTTP request.
        sub_path: Trailing path segments to preserve.

    Returns:
        RedirectResponse with HTTP 308 status code.
    """
    root_path = str(request.scope.get("root_path") or "")
    return RedirectResponse(
        _build_local_redirect_target(
            sub_path, request.url.query, root_path=root_path
        ),
        status_code=308,
    )


@app.api_route(
    "/{spa_path:path}", methods=["GET", "HEAD"], include_in_schema=False
)
async def serve_spa(spa_path: str, request: Request) -> Response:
    """Serves static assets or falls back to the SPA HTML shell.

    Serves both root-level hashed JS/CSS chunks (Angular) and nested static
    files with ETag/304 and immutable caching, returns 405 for wrong methods on
    registered routes, returns 404 for missing static asset files or unknown API
    paths, returns 501 for unimplemented integration prefixes, and returns 503
    with build instructions when no bundle is present.

    Args:
        spa_path: Requested path within the single-page application.
        request: Incoming HTTP request.

    Returns:
        Static file response, 304 response, 405 response, HTML shell, or 503
        build notice.

    Raises:
        HTTPException: 404 for missing API routes or missing asset files; 501
            for unimplemented integration endpoints.
    """
    if refusal := _build_method_not_allowed(request):
        return refusal
    head = spa_path.split("/", 1)[0]
    if head in _API_DATA_PREFIXES:
        raise HTTPException(status_code=404, detail="Not Found")
    if head in _NOT_IMPLEMENTED_501:
        raise HTTPException(
            status_code=501,
            detail=f"/{head} is not available in AQuA yet.",
        )
    if not BUNDLE_AVAILABLE:
        return PlainTextResponse(
            _NO_BUNDLE.format(dir=STATIC_V2_DIR), status_code=503
        )
    # No file name holds a NUL byte, and `os.path.realpath` raises on one.
    if "\x00" in spa_path:
        raise HTTPException(status_code=404, detail="Not Found")
    # Resolved paths keep a symlink inside the bundle from reaching a file
    # outside it, and make a relative `AQA_STATIC_V2_DIR` comparable.
    static_root = os.path.realpath(STATIC_V2_DIR)
    candidate = os.path.realpath(os.path.join(static_root, spa_path))
    if (
        spa_path
        and os.path.commonpath([candidate, static_root]) == static_root
        and os.path.isfile(candidate)
        and candidate != os.path.realpath(V2_INDEX)
    ):
        return _serve_static_file(candidate, spa_path, request)
    if head not in _SPA_CLIENT_ROUTE_PREFIXES and _has_static_asset_extension(
        spa_path
    ):
        raise HTTPException(status_code=404, detail="Not Found")
    return _serve_shell(request)


# --------------------------------------------------------------------------- #
# Read-only dashboard viewer                                                  #
# --------------------------------------------------------------------------- #

# Chat, feedback, and interactive doc endpoints refused in read-only viewers.
_VIEWER_REFUSED_PREFIXES = frozenset({"a2a", ".well-known", "lha", "feedback"})
_VIEWER_NOT_FOUND_PREFIXES = frozenset({"docs", "redoc", "openapi.json"})


def build_read_only_dashboard_app(backend: Any) -> ASGIApp:
    """Returns the dashboard served read-only over a backend a host provides.

    Every `/api/*` read route reads from `backend` while the returned app
    serves the request; `app` itself keeps reading from the environment's
    backend so both can run in one process. The returned app answers:

    1. 405, with `Allow: GET, HEAD`, to any method other than GET and HEAD,
       and closes every websocket with 1008;
    2. 501 to chat and feedback paths (`/a2a`, `/.well-known`, `/lha`,
       `/feedback`, `/api/chats`);
    3. 404 to interactive doc endpoints (`/docs`, `/redoc`, `/openapi.json`);
    4. anything else as `app` answers GET, without the body for HEAD. The
       shell carries `VIEWER_META_TAG` at the top of its head, and a shell
       with no head is refused with 500.

    Every response carries `Cache-Control: no-store`.

    Args:
        backend: Object exposing an async `post_command(path, payload)` method.

    Returns:
        An ASGI application suitable for `uvicorn.run`.

    Raises:
        TypeError: If `backend` is None.
    """
    if backend is None:
        raise TypeError(
            "build_read_only_dashboard_app needs a backend to read from."
        )

    async def serve_viewer(scope: Scope, receive: Receive, send: Send) -> None:
        """Handles an ASGI request in read-only viewer mode.

        Args:
            scope: Incoming ASGI scope.
            receive: ASGI receive callable.
            send: ASGI send callable.
        """
        if scope["type"] == "lifespan":
            await app(scope, receive, send)
            return
        if scope["type"] != "http":
            await WebSocketClose(code=1008)(scope, receive, send)
            return
        head_only = scope["method"] == "HEAD"

        async def send_no_store(message: Message) -> None:
            """Forces `Cache-Control: no-store` and drops body bytes for HEAD.

            Args:
                message: Outbound ASGI response message.
            """
            if message["type"] == "http.response.start":
                MutableHeaders(scope=message)["cache-control"] = "no-store"
            elif head_only and message["type"] == "http.response.body":
                message = {**message, "body": b""}
            await send(message)

        path = _strip_root_path(scope)
        parts = [part for part in path.lstrip("/").split("/") if part]
        segment = parts[0] if parts else ""
        is_chat_api = (
            len(parts) >= 2 and parts[0] == "api" and parts[1] == "chats"
        )
        if scope["method"] not in ("GET", "HEAD"):
            refusal: Response | None = JSONResponse(
                {"error": "This dashboard is read-only."},
                status_code=405,
                headers={"allow": "GET, HEAD"},
            )
        elif segment in _VIEWER_NOT_FOUND_PREFIXES:
            refusal = JSONResponse({"detail": "Not Found"}, status_code=404)
        elif segment in _VIEWER_REFUSED_PREFIXES or is_chat_api:
            refused_prefix = "/api/chats" if is_chat_api else f"/{segment}"
            refusal = JSONResponse(
                {
                    "error": (
                        f"{refused_prefix} is not available in a read-only dashboard."
                    )
                },
                status_code=501,
            )
        else:
            refusal = None
        if refusal is not None:
            await refusal(scope, receive, send_no_store)
            return
        token = _viewer_backend.set(backend)
        try:
            await app(scope, receive, send_no_store)
        finally:
            _viewer_backend.reset(token)

    return serve_viewer


def main() -> None:
    """Starts the uvicorn HTTP server for local or containerized execution."""
    import uvicorn

    host = os.getenv("HOST", "127.0.0.1")
    port = int(os.getenv("PORT", "8080"))
    uvicorn.run(app, host=host, port=port)


if __name__ == "__main__":
    main()
