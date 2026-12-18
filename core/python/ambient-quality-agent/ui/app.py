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

"""Roll-your-own FastAPI dashboard for the AQA agent.

Wiring::

    ui/web bundle (browser)
      │
      ├─ /, any other path ──► serve_dashboard_shell(), serve_spa() ──► static_v2 files
      │                          _serve_shell()
      │
      ├─ /api/* ──► _get_backend_client() ──► AgentRuntimeClient | AdkHttpClient
      │               _create_default_backend_client()    │ post_command()
      │               build_client_from_env()             ▼
      │                                     fast_api_app: core.command_routes
      │
      ├─ /a2a, agent card ──► proxy_a2a_request() ──► fast_api_app: chat A2A route
      │     _resolve_a2a_upstream() ──► resolve_a2a_base_url()
      │     get_adc_token(), _forward(), _stream_a2a()
      │
      ├─ /api/investigations/{id}/attachments ──► post_command() (manifest check), then
      │     attachment_reader ──► GCS, or the bytes from the command
      │
      ├─ /lha/contexts ──► task_reader ──► GCS, or _proxy_local_contexts() ──► fast_api_app
      │     list_contexts(), list_context_tasks(), delete_context(),
      │     save_context_title()
      │
      └─ other /lha/*, /feedback ──► _build_lha_unavailable_response()

    host process ──► build_read_only_dashboard_app(backend) ──► app
                       GET/HEAD only, no chat                   _get_backend_client() ──► backend

This is the *leanest* option: it reuses the exact web stack `adk web` already
ships (FastAPI + Starlette + uvicorn) and the shared, SDK-agnostic client -- so
it talks to either:

  * a real **Agent Runtime** in Gemini platform
    (``AGENT_ENGINE_RESOURCE_ID``) via HTTP command routes -- the default, or
  * a **local** ``fast_api_app`` served by ``tools/local_ui.sh``
    (``AGENT_ADK_BASE_URL`` + ``AQA_BACKEND=adk``) via HTTP command routes.

The browser front-end is the React app in ``ui/web``, built to a ``static_v2``
bundle this module serves. Every dashboard action is an HTTP command route
rather than a chat turn, so the UI never depends on the LLM to route a click.

Endpoints
---------
GET  /                          -> the dashboard shell (static_v2/index.html)
GET  /api/config                -> {config: {...}, ambient: {...}, ongoing_investigations, starter_selector}
GET  /api/investigations        -> {investigations: [...]} for the investigations table
POST /api/investigations        -> start one -> {investigation: {...}} | {ok: true} | {error}
GET  /api/stats                 -> {stats: {...}} totals across every investigation
GET  /api/investigations/{id}   -> {investigation: {...}} for one investigation
GET  /api/daily                 -> {days: [...]} per-day figures for the charts
GET  /api/insights              -> {insights: [...], total, next_page_token}
GET  /api/insights/{id}         -> {insight: {...}, occurrences: [...], next_page_token}
POST /api/insights/{id}/dismiss -> the agent's reply -- hide it from the list
POST /api/insights/{id}/merge   -> the agent's reply -- record it as a duplicate
GET  /api/health                -> {verdict, reason, ...} -- is the loop turning
GET  /api/agents                -> {agents: [...], default_agent_key} -- for the selector
GET  /api/schedule              -> {available, agent_key, investigation_schedule, ...}
PUT  /api/schedule              -> the agent's reply -- change an attached agent's schedule
POST /api/telemetry/check       -> {checks, filled, grants, refusal, ...} -- check a table
PUT  /api/telemetry             -> the agent's reply -- change an attached agent's table
POST /api/telemetry/grants      -> {recorded} -- record grants on an attachment
POST /api/selector/check        -> {refusal, changes} -- check an investigation selector
PUT  /api/selector              -> the agent's reply -- store or clear the selector
GET  /api/source                -> {available, reason} -- can findings cite code
GET  /api/investigations/{id}/trajectories/{trajectory}
                                -> {trajectory_bundle: {...}} -- one trajectory;
                                   `trajectory` may contain `/`
GET  /api/investigations/{id}/attachments/{sha256}?trajectory_id=[&location=]
                                -> the bytes of one attachment the trajectory's
                                   manifest lists
GET  /healthz                   -> liveness probe

Every ``/api/*`` route but ``/api/agents`` reads the agent the dashboard has
selected from an ``?agent_key=`` query parameter and passes it on in its
command body (``PUT /api/schedule`` and the ``/api/telemetry`` and
``/api/selector`` routes take it in the request body). Without one, the agent
answers for its default agent.

``/`` serves the dashboard: ``/assets/*`` and any other file in the bundle are
served beside it, every unclaimed path falls through to the shell so the
client-side router can match it, and ``/v2/*`` permanently redirects to ``/*``.

A host process that shows finished investigations read-only serves
``build_read_only_dashboard_app(backend)``; its docstring is the contract.
"""

from __future__ import annotations

import asyncio
import base64
import contextvars
import functools
import json
import logging
import os
import re
from collections.abc import AsyncIterator, Mapping
from typing import Any, TypeVar

import attachment_reader
import google.auth.transport.requests
import google.oauth2.id_token
import httpx
import task_reader
from ambient_quality_shared import grant_commands
from ambient_quality_shared.access_checks import is_refusing_check
from ambient_quality_shared.agent_client import (
    AdkHttpClient,
    AgentRuntimeClient,
    build_client_from_env,
    get_adc_token,
    resolve_a2a_base_url,
)
from ambient_quality_shared.agent_key import AGENT_KEY_RE
from ambient_quality_shared.protocol import (
    AGENTS_APPLIED_ROUTE,
    AGENTS_ATTACH_ROUTE,
    AGENTS_LIST_ROUTE,
    ATTACHMENT_NOT_FOUND,
    ATTACHMENT_TOO_LARGE,
    CHAT_A2A_APP,
    CONFIG_ROUTE,
    GOAL_GET_ROUTE,
    GOAL_SET_ROUTE,
    GOAL_VERSIONS_ROUTE,
    HEALTH_ROUTE,
    INSIGHTS_DISMISS_ROUTE,
    INSIGHTS_GET_ROUTE,
    INSIGHTS_LIST_ROUTE,
    INSIGHTS_MERGE_ROUTE,
    INVESTIGATIONS_CANCEL_ROUTE,
    INVESTIGATIONS_DAILY_ROUTE,
    INVESTIGATIONS_GET_ROUTE,
    INVESTIGATIONS_LIST_ROUTE,
    INVESTIGATIONS_SCHEDULE_ROUTE,
    INVESTIGATIONS_STATS_ROUTE,
    MEMORIES_DELETE_ROUTE,
    MEMORIES_LIST_ROUTE,
    SOURCE_ROUTE,
    TRAJECTORY_ATTACHMENT_ROUTE,
    TRAJECTORY_BUNDLE_ROUTE,
    AgentKeyArgs,
    AttachAgentArgs,
    CancelInvestigationArgs,
    DeleteMemoryArgs,
    DismissInsightArgs,
    GetInsightArgs,
    GetInvestigationArgs,
    GetSourceSnapshotArgs,
    GetTrajectoryAttachmentArgs,
    GetTrajectoryBundleArgs,
    ListInsightsArgs,
    MergeInsightArgs,
    RecordAppliedArgs,
    SetGoalArgs,
    WindowArgs,
)
from ambient_quality_shared.usage_headers import build_usage_headers
from fastapi import FastAPI, HTTPException, Request, Response
from fastapi.responses import (
    FileResponse,
    HTMLResponse,
    JSONResponse,
    PlainTextResponse,
    RedirectResponse,
    StreamingResponse,
)
from fastapi.staticfiles import StaticFiles
from starlette.datastructures import MutableHeaders
from starlette.types import ASGIApp, Message, Receive, Scope, Send
from starlette.websockets import WebSocketClose

HERE = os.path.dirname(os.path.abspath(__file__))

# The front end (ui/web, built to a `static_v2` bundle). The image copies it in
# beside this file, and the ui/web build writes it there in a checkout;
# `AQA_STATIC_V2_DIR` overrides the location.
STATIC_V2_DIR = os.environ.get("AQA_STATIC_V2_DIR") or os.path.join(
    HERE, "static_v2"
)
V2_INDEX = os.path.join(STATIC_V2_DIR, "index.html")

# Whether there is a front end to serve at all. There is nothing to fall back
# to, so this decides between the dashboard and a page that says how to build
# one -- and the API keeps answering either way, which is why a missing bundle
# is not an import error. An image without one is misbuilt; a checkout has none
# until `npm run build` has been run once.
BUNDLE_AVAILABLE = os.path.isfile(V2_INDEX)

_NO_BUNDLE = (
    "No built front end at {dir}. Build it with:\n"
    "    npm --prefix ui/web ci && npm --prefix ui/web run build\n"
    "(the image builds it itself, in the Dockerfile's Node stage)."
)

if not BUNDLE_AVAILABLE:
    logging.getLogger(__name__).warning(_NO_BUNDLE.format(dir=STATIC_V2_DIR))

app = FastAPI(title="AQA FastAPI dashboard")

logger = logging.getLogger(__name__)

# --------------------------------------------------------------------------- #
# IAP JWT verification (defense-in-depth).
#
# Cloud Run IAP already blocks unauthenticated requests.  This middleware
# verifies the signed JWT header so a request that bypasses the platform
# (e.g. direct network access) is still rejected.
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
    """Returns a cached transport for fetching Google's IAP public keys."""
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


@app.middleware("http")
async def check_iap_jwt(request: Request, call_next: Any) -> Response:
    """Rejects requests without a valid IAP JWT when verification is on.

    Skips health-check paths and runs verification in a thread to avoid
    blocking the event loop.
    """
    if not _IAP_VERIFY_JWT or request.url.path in _IAP_SKIP_PATHS:
        return await call_next(request)
    jwt_token = request.headers.get("x-goog-iap-jwt-assertion")
    if not jwt_token:
        return JSONResponse(
            {"error": "Missing IAP JWT header"}, status_code=401
        )
    try:
        await asyncio.to_thread(verify_iap_jwt, jwt_token)
    except (ValueError, Exception) as exc:
        logger.warning("IAP JWT verification failed: %s", exc)
        return JSONResponse({"error": "Invalid IAP JWT"}, status_code=401)
    return await call_next(request)


# Set only while `build_read_only_dashboard_app`'s app handles a request, so
# a viewer and the regular `app` can share a process without sharing a
# backend.
_viewer_backend: contextvars.ContextVar[Any] = contextvars.ContextVar(
    "aqua_viewer_backend", default=None
)


# --------------------------------------------------------------------------- #
# The target comes from the environment, which is fixed for the process, so
# one client serves every request.
# --------------------------------------------------------------------------- #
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


def _extract_window_args(request: Request) -> WindowArgs:
    """Reads telemetry time window parameters from the request query.

    Normalizes query parameter names into agent arguments. Absent parameters
    are omitted so backend tools apply their internal defaults.

    Args:
        request: Incoming HTTP request.

    Returns:
        Mapping containing non-empty `window_start` and `window_end` bounds.
    """
    params = request.query_params
    window = WindowArgs()
    if start := params.get("windowStart"):
        window["window_start"] = start
    if end := params.get("windowEnd"):
        window["window_end"] = end
    return window


_AgentArgsT = TypeVar("_AgentArgsT", bound=AgentKeyArgs)


def _read_selected_agent(request: Request) -> str:
    """Reads the agent the dashboard has selected from the request query.

    Every command route takes the key in its body, so each `/api/*` route
    passes it through. Without one, the agent answers for its default agent.

    Args:
        request: Incoming HTTP request, with an optional `agent_key` parameter.

    Returns:
        The selected agent's key, or an empty string when none is selected.
    """
    return (request.query_params.get("agent_key") or "").strip()


def _add_selected_agent(args: _AgentArgsT, request: Request) -> _AgentArgsT:
    """Adds the agent the dashboard has selected to a command's body.

    Args:
        args: The command's body.
        request: Incoming HTTP request, with an optional `agent_key` parameter.

    Returns:
        `args`, with `agent_key` set when the request selects an agent.
    """
    if agent_key := _read_selected_agent(request):
        args["agent_key"] = agent_key
    return args


def _encode_tri_state(value: str | None) -> str:
    """Convert a tri-state query parameter into the backend filter sentinel.

    Args:
        value: The raw query parameter string, or ``None`` if omitted.

    Returns:
        ``"true"``, ``"false"``, or ``""`` for no preference.

    Uses strings rather than booleans so that ``False`` is not discarded
    when forwarding routes strip falsy parameters.

    Duplicated by ``core.command_routes._encode_tri_state`` and
    ``tools.orchestrator.insight_tools._parse_tri_state``: the UI image and the
    agent ship as separate deployables with no shared import path, so each end
    of the sentinel contract carries its own copy. Change all three together.
    """
    if value in ("1", "true", "True"):
        return "true"
    if value in ("0", "false", "False"):
        return "false"
    return ""


def _parse_count(value: str | None) -> int:
    """Parses an integer count parameter, returning 0 when absent or invalid.

    Zero represents no preference in forwarding routes, allowing tools to
    apply default pagination limits.

    Args:
        value: Raw count query parameter string, or None.

    Returns:
        Parsed non-negative integer, or 0 if omitted or invalid.
    """
    try:
        return int(value or 0)
    except ValueError:
        return 0


@app.get("/")
async def serve_dashboard_shell() -> Response:
    """Serves the dashboard shell index.html or build instructions if absent.

    Returns 503 rather than 404 when the bundle is missing to guide resolution,
    while keeping API routes accessible.

    Returns:
        The shell (`_serve_shell`), or PlainTextResponse on 503.
    """
    if BUNDLE_AVAILABLE:
        return _serve_shell()
    return PlainTextResponse(
        _NO_BUNDLE.format(dir=STATIC_V2_DIR), status_code=503
    )


VIEWER_META_TAG = '<meta name="aqua-viewer" content="1">'
"""Marks a shell served by a viewer (`build_read_only_dashboard_app`)."""

# Comments are matched too, and skipped, as one can hold a `<head` before the
# real one; an unclosed comment runs to the end, as it does for a browser.
_HEAD_OPEN_OR_COMMENT = re.compile(
    r"<!--.*?(?:-->|\Z)|(<head\b[^>]*>)", re.IGNORECASE | re.DOTALL
)


def _serve_shell() -> Response:
    """Serves the bundle's index.html, marked as a viewer's inside one.

    Returns:
        The shell as built, or inside a viewer the shell with
        `VIEWER_META_TAG` opening its head, or a 500 when it has no head.
    """
    if _viewer_backend.get() is None:
        return FileResponse(V2_INDEX)
    with open(V2_INDEX, encoding="utf-8") as index:
        html = index.read()
    for match in _HEAD_OPEN_OR_COMMENT.finditer(html):
        if match.group(1):
            end = match.end()
            return HTMLResponse(html[:end] + VIEWER_META_TAG + html[end:])
    # Unmarked, the shell would offer chat and writes the viewer refuses.
    return PlainTextResponse(
        "The dashboard's index.html has no <head> to mark read-only.",
        status_code=500,
    )


# --------------------------------------------------------------------------- #
# Dashboard API.
#
# Routes catch failures into an ``{"error": ...}`` body (``/api/source`` into
# ``{available, reason}``), which mutation routes pair with a 400/404/502 status,
# so the UI degrades gracefully instead of surfacing a raw 5xx. Route ordering is irrelevant: FastAPI path
# params don't span ``/``, so ``/{investigation_id}`` and its siblings never collide.
# The exception is ``{trajectory_id:path}``, which does span ``/``: it must
# stay the only route under ``/api/investigations/{id}/trajectories/``.
# --------------------------------------------------------------------------- #

_NOT_DEPLOYED = (
    "AQuA's agent is not serving its API yet. The Agent Runtime agent is still "
    "running the placeholder image Terraform creates it with, or is rolling out "
    "a new revision; either takes several minutes. Retry shortly, and run "
    "`agents-cli deploy` if no deploy has finished against this engine."
)
"""What a panel says when nothing behind the engine serves the routes.

Terraform creates the engine with a hello-world placeholder image, which
answers every command route with a body that is not JSON until `agents-cli
deploy` replaces it. The dashboard draws this amber rather than red by matching
its first sentence -- see `NOT_DEPLOYED_RE` in `ui/web/lib/failure.ts`.
"""


def _is_not_deployed(exc: BaseException) -> bool:
    """Checks whether an exception indicates the backend service is not deployed.

    Identifies non-JSON response bodies or gateway errors (502/503/504) during
    container revisions. Excludes 404 errors, which indicate version skew.

    Args:
        exc: Exception raised during backend communication.

    Returns:
        True if the exception indicates an undeployed or restarting backend.
    """
    if isinstance(exc, json.JSONDecodeError):
        return True
    response = getattr(exc, "response", None)
    return getattr(response, "status_code", None) in (502, 503, 504)


def _format_error(exc: BaseException) -> str:
    """Formats an exception into a user-facing error message.

    Args:
        exc: Exception caught during command execution.

    Returns:
        Descriptive single-line error message string.
    """
    if _is_not_deployed(exc):
        return _NOT_DEPLOYED
    if detail := _extract_rejection_detail(exc):
        return detail
    return f"{type(exc).__name__}: {exc}"


def _extract_rejection_detail(exc: BaseException) -> str:
    """Extracts the reason a command route gave for refusing a request.

    A route answers a request it refuses, such as one that selects an agent
    that is not attached, with a 400 and the reason as FastAPI's `detail`.
    That reason says what to fix; the status line alone does not.

    Args:
        exc: Exception caught during command execution.

    Returns:
        The route's `detail` text, or an empty string when the exception
        carries none.
    """
    response = getattr(exc, "response", None)
    if response is None or getattr(response, "status_code", None) != 400:
        return ""
    try:
        detail = response.json().get("detail")
    except Exception:
        return ""
    return detail if isinstance(detail, str) else ""


@app.get("/api/config")
async def get_effective_config(request: Request) -> dict:
    """Fetches the effective runtime configuration and ongoing status.

    Args:
        request: Incoming HTTP request.

    Returns:
        Dictionary containing the configuration object or an error message;
        `ambient` and `ongoing_investigations` when reported by the agent;
        `starter_selector`, the SQL the selector editor starts from, when the
        agent sends one; and `demo: true` when the agent serves generated
        data, as the mock `make demo` runs does; a deployed agent never says
        so.
    """
    try:
        result = await _get_backend_client().post_command(
            CONFIG_ROUTE, _add_selected_agent(AgentKeyArgs(), request) or None
        )
    except Exception as exc:
        return {"error": _format_error(exc)}
    config = (result or {}).get("config")
    if not isinstance(config, dict):
        return {"error": "The agent returned no configuration."}
    answer: dict[str, Any] = {"config": config}
    if isinstance(result.get("ambient"), dict):
        answer["ambient"] = result["ambient"]
    if "ongoing_investigations" in result:
        answer["ongoing_investigations"] = result["ongoing_investigations"]
    if isinstance(result.get("ongoing_investigations_error"), str):
        answer["ongoing_investigations_error"] = result[
            "ongoing_investigations_error"
        ]
    starter = result.get("starter_selector")
    if isinstance(starter, str):
        answer["starter_selector"] = starter
    if result.get("demo") is True:
        answer["demo"] = True
    return answer


@app.get("/api/health")
async def get_ambient_health(request: Request) -> dict:
    """Fetches the ambient loop execution health verdict.

    Reports empty payloads as errors so the UI badge does not misinterpret
    missing verdicts as healthy operation.

    Args:
        request: Incoming HTTP request.

    Returns:
        Dictionary containing the health verdict or an error message.
    """
    try:
        result = await _get_backend_client().post_command(
            HEALTH_ROUTE, _add_selected_agent(AgentKeyArgs(), request) or None
        )
    except Exception as exc:
        return {"error": _format_error(exc)}
    if not result:
        return {"error": "The agent returned no health verdict."}
    return result


@app.get("/api/agents")
async def list_agents() -> dict:
    """Lists the agents attached to AQuA, for the dashboard's agent selector.

    Returns:
        Dictionary with one entry per attached agent (its key, name, project
        and whether it is the default), and the key of the agent a request
        that selects none gets; or an error message.
    """
    try:
        result = await _get_backend_client().post_command(AGENTS_LIST_ROUTE)
    except Exception as exc:
        return {"agents": [], "error": _format_error(exc)}
    if not result:
        return {"agents": [], "error": "The agent returned no attached agents."}
    if result.get("error"):
        return {"agents": [], "error": result["error"]}
    agents = [
        {
            "agent_key": entry.get("agent_key"),
            "agent_name": entry.get("agent_name"),
            "project_id": _extract_key_project(entry.get("agent_key")),
            "default": bool(entry.get("watched")),
            **({"error": entry["error"]} if entry.get("error") else {}),
        }
        for entry in result.get("agents") or []
        if entry.get("agent_key")
    ]
    default_key = next((a["agent_key"] for a in agents if a["default"]), None)
    return {"agents": agents, "default_agent_key": default_key}


def _extract_key_project(agent_key: Any) -> str | None:
    """Extracts the project an agent key names.

    Args:
        agent_key: An agent key, `<project id>__<agent name>`, or the bare
            name an agent in AQuA's own project keeps.

    Returns:
        The project id, or None for a bare name, whose agent runs in AQuA's
        own project.
    """
    if not isinstance(agent_key, str):
        return None
    match = AGENT_KEY_RE.match(agent_key)
    return match["project"] if match else None


_SCHEDULE_FIELDS = ("investigation_schedule", "scheduled_trigger_enabled")
"""The attachment fields the schedule card changes."""

_CHECKED_FIELDS = (
    "telemetry_dataset",
    "telemetry_table",
    "telemetry_payload_bucket",
)
"""The telemetry fields a user enters: the dataset and table in the agent's
project, and the payload bucket for message content."""

_TELEMETRY_FIELDS = (
    *_CHECKED_FIELDS,
    "telemetry_location",
    "telemetry_ingestion_source",
)
"""The attachment fields the telemetry card changes: the fields a user enters,
plus the location and source filled in from the table.

The dashboard changes only these, the schedule fields and the investigation
selector. Every other field is left to `aqua attach`, which discovers and checks
them before storing them."""

_BINDING_FIELDS = frozenset({"resource", "role", "member"})
"""The keys of a grant recorded on an attachment."""


@app.get("/api/schedule")
async def get_schedule(request: Request) -> dict:
    """Fetches the schedule of the selected agent.

    Args:
        request: Incoming HTTP request, with the selected agent in its query.
            Without one, the schedule is the default agent's.

    Returns:
        Dictionary with `available`, and the agent's key, name, cron, whether
        its scheduled investigations are on and when its attachment was last saved; or
        `available: false` with the reason; or an error message when the agent
        cannot be reached.
    """
    try:
        result = await _get_backend_client().post_command(AGENTS_LIST_ROUTE)
    except Exception as exc:
        return {"error": _format_error(exc)}
    if not result:
        return {"error": "The agent returned no attached agents."}
    if result.get("error"):
        return {"available": False, "reason": result["error"]}
    agents = result.get("agents") or []
    selected_key = _read_selected_agent(request)
    if selected_key:
        selected = next(
            (a for a in agents if a.get("agent_key") == selected_key), None
        )
        if selected is None:
            return {"error": f"Agent {selected_key!r} is not attached."}
    else:
        selected = next((a for a in agents if a.get("watched")), None)
    if selected is None:
        return {
            "available": False,
            "reason": (
                "No agent is attached. Attach one with `agents-cli aqua attach`."
            ),
        }
    if selected.get("error"):
        return {
            "error": f"Could not read the attachment of "
            f"{selected.get('agent_key')}: {selected['error']}"
        }
    observed_engine_id = str(selected.get("observed_engine_id") or "")
    unapplied = selected.get("unapplied_fields")
    update_enabled = selected.get("update_trigger_enabled")
    if not isinstance(update_enabled, bool):
        update_enabled = (
            bool(observed_engine_id)
            and isinstance(unapplied, list)
            and len(unapplied) == 0
        )
    return {
        "available": True,
        "agent_key": selected.get("agent_key"),
        "agent_name": selected.get("agent_name"),
        "investigation_schedule": selected.get("investigation_schedule"),
        "scheduled_trigger_enabled": selected.get("scheduled_trigger_enabled"),
        "observed_engine_id": observed_engine_id,
        "update_trigger_enabled": update_enabled,
        "updated_at": selected.get("updated_at"),
    }


@app.put("/api/schedule")
async def save_schedule(request: Request) -> Any:
    """Changes the schedule of an attached agent.

    Args:
        request: Incoming HTTP request with a JSON body holding `agent_key`,
            and `investigation_schedule`, `scheduled_trigger_enabled` or both.

    Returns:
        The changes, whether they were stored and when; a 400 with the agent's
        message when the body is refused or the agent returns an error; or a
        502 when the agent cannot be reached or sends nothing back.
    """
    body = await _read_change(request)
    if isinstance(body, JSONResponse):
        return body
    fields = {f: body[f] for f in _SCHEDULE_FIELDS if f in body}
    if not fields:
        return JSONResponse(
            {
                "error": f"Nothing to change: send {' or '.join(_SCHEDULE_FIELDS)}."
            },
            status_code=400,
        )
    return await _store_fields(body["agent_key"], fields)


@app.post("/api/telemetry/check")
async def check_telemetry(request: Request) -> Any:
    """Checks whether investigations of an agent can read a telemetry table.

    Asks the agent for the `aqua attach` dry-run plan: fills in the location
    and source from the table, and tries every read an investigation makes as
    AQuA's service account. Nothing is stored.

    Args:
        request: Incoming HTTP request with a JSON body holding `agent_key`,
            `telemetry_dataset`, `telemetry_table`, and optionally
            `telemetry_payload_bucket`.

    Returns:
        The read checks (`checks`), the service account that ran them
        (`service_account`), the fields filled in from the table (`filled`),
        the changes a save would make, the grant command for each denied read
        (`grants`), denied reads without a grant command (`ungranted`), and why
        the table cannot be saved (`refusal`, empty when it can). Returns 400
        with the reason when the body or the agent refuses, or 502 when the
        agent cannot be reached.
    """
    body = await _read_change(request)
    if isinstance(body, JSONResponse):
        return body
    fields = {f: body[f] for f in _CHECKED_FIELDS if f in body}
    if refusal := _validate_table(fields):
        return JSONResponse({"error": refusal}, status_code=400)
    try:
        plan = await _get_backend_client().post_command(
            AGENTS_ATTACH_ROUTE,
            AttachAgentArgs(
                agent_key=body["agent_key"],
                fields=fields,
                dry_run=True,
                check_access=True,
                fill_from_table=True,
            ),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if not plan:
        return JSONResponse(
            {"error": "The agent returned no plan."}, status_code=502
        )
    if plan.get("error"):
        return JSONResponse({"error": plan["error"]}, status_code=400)
    access = plan.get("access") or {}
    checks = access.get("checks") or []
    grants, ungranted = grant_commands.build_grants(access)
    return {
        "service_account": access.get("service_account") or "",
        "checks": checks,
        "filled": plan.get("filled") or [],
        "changes": plan.get("changes") or [],
        "grants": [
            {
                "resource": grant.resource,
                "role": grant.role,
                "member": grant.member,
                "checks": list(grant.checks),
                "command": grant.render(),
            }
            for grant in grants
        ],
        "ungranted": ungranted,
        "refusal": _find_refusal(checks),
    }


@app.put("/api/telemetry")
async def save_telemetry(request: Request) -> Any:
    """Saves a telemetry table on an attached agent.

    Args:
        request: Incoming HTTP request with a JSON body holding `agent_key`,
            `telemetry_dataset`, `telemetry_table`, and optionally
            `telemetry_payload_bucket`, `telemetry_location`, and
            `telemetry_ingestion_source`. Other attachment fields are left
            unchanged.

    Returns:
        The changes, whether they were stored, and when; a 400 with the reason
        when the body or the agent refuses; or a 502 when the agent cannot be
        reached or sends nothing back.
    """
    body = await _read_change(request)
    if isinstance(body, JSONResponse):
        return body
    fields = {f: body[f] for f in _TELEMETRY_FIELDS if f in body}
    if refusal := _validate_table(fields):
        return JSONResponse({"error": refusal}, status_code=400)
    return await _store_fields(body["agent_key"], fields)


@app.post("/api/telemetry/grants")
async def record_telemetry_grants(request: Request) -> Any:
    """Records grants on an agent's attachment so `detach` revokes them.

    When a re-check confirms that a denied read is now allowed, the telemetry
    card records the grant here so `detach` revokes it along with grants from
    `aqua attach`.

    Args:
        request: Incoming HTTP request with a JSON body holding `agent_key`
            and `granted`, a list of `{resource, role, member}`.

    Returns:
        `{recorded}` with the count of recorded grants; a 400 with the reason
        when the body or the agent refuses; or a 502 when the agent cannot be
        reached or sends nothing back.
    """
    body = await _read_change(request)
    if isinstance(body, JSONResponse):
        return body
    granted = body.get("granted")
    if not (
        isinstance(granted, list)
        and granted
        and all(
            isinstance(grant, dict)
            and set(grant) == _BINDING_FIELDS
            and all(isinstance(v, str) and v for v in grant.values())
            for grant in granted
        )
    ):
        return JSONResponse(
            {
                "error": "granted must list bindings as {resource, role, member}."
            },
            status_code=400,
        )
    try:
        result = await _get_backend_client().post_command(
            AGENTS_APPLIED_ROUTE,
            RecordAppliedArgs(agent_key=body["agent_key"], granted=granted),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if not result:
        return JSONResponse(
            {"error": "The agent returned no reply to the record."},
            status_code=502,
        )
    if result.get("error"):
        return JSONResponse({"error": result["error"]}, status_code=400)
    return {"recorded": len(granted)}


_SELECTOR_FIELD = "investigation_selector_sql"

_SELECTOR_REFUSAL_RE = re.compile(
    rf"{_SELECTOR_FIELD} is refused \([a-z_]+\): (?P<explanation>.+)", re.DOTALL
)
"""Matches the refusal `commands._render_selector_refusal` renders."""

_SELECTOR_MODE_REFUSAL = f"{_SELECTOR_FIELD} needs quality_analysis_mode"
"""Starts the refusal `commands._validate_selector_mode` renders."""


@app.post("/api/selector/check")
async def check_selector(request: Request) -> Any:
    """Checks whether an attached agent may store an investigation selector.

    Asks the agent for an `aqua attach` dry run with the access check, which
    also prechecks the selector in BigQuery. Nothing is stored.

    Args:
        request: Incoming HTTP request with a JSON body holding `agent_key`
            and `investigation_selector_sql`.

    Returns:
        Why the selector cannot be saved (`refusal`, empty when it can) and
        the changes a save would make; a 400 with the reason when the body or
        the agent refuses the request for another reason; or a 502 when the
        agent cannot be reached or sends nothing back.
    """
    body = await _read_selector_change(request)
    if isinstance(body, JSONResponse):
        return body
    return await _check_selector(body["agent_key"], body[_SELECTOR_FIELD])


@app.put("/api/selector")
async def save_selector(request: Request) -> Any:
    """Stores an investigation selector on an attached agent.

    Checks a selector first, as `POST /api/selector/check` does, so that a
    stale page or another client cannot store one every investigation refuses.

    Args:
        request: Incoming HTTP request with a JSON body holding `agent_key`
            and `investigation_selector_sql`, empty to clear the selector.

    Returns:
        The changes, whether they were stored, and when; a 400 with the reason
        when the body, the check or the agent refuses; or a 502 when the agent
        cannot be reached or sends nothing back.
    """
    body = await _read_selector_change(request)
    if isinstance(body, JSONResponse):
        return body
    agent_key, sql = body["agent_key"], body[_SELECTOR_FIELD]
    if sql:
        checked = await _check_selector(agent_key, sql)
        if isinstance(checked, JSONResponse):
            return checked
        if checked["refusal"]:
            return JSONResponse({"error": checked["refusal"]}, status_code=400)
    return await _store_fields(agent_key, {_SELECTOR_FIELD: sql})


async def _check_selector(
    agent_key: str, sql: str
) -> dict[str, Any] | JSONResponse:
    """Asks the agent whether it may store a selector, without storing it.

    Args:
        agent_key: The attachment to check against.
        sql: The selector to check.

    Returns:
        `{refusal, changes}`, with the refusal's explanation alone for a
        refused selector and empty when it may be stored; a 400 with the
        agent's message when it fails for another reason; or a 502 when the
        agent cannot be reached or sends nothing back.
    """
    try:
        plan = await _get_backend_client().post_command(
            AGENTS_ATTACH_ROUTE,
            AttachAgentArgs(
                agent_key=agent_key,
                fields={_SELECTOR_FIELD: sql},
                dry_run=True,
                check_access=True,
            ),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if not plan:
        return JSONResponse(
            {"error": "The agent returned no plan."}, status_code=502
        )
    if error := plan.get("error"):
        # The card's heading already says the selector is refused.
        if refused := _SELECTOR_REFUSAL_RE.search(error):
            return {"refusal": refused["explanation"], "changes": []}
        if _SELECTOR_MODE_REFUSAL in error:
            return {"refusal": error, "changes": []}
        return JSONResponse({"error": error}, status_code=400)
    # The agent prechecks the selector only on a table it can read.
    checks = (plan.get("access") or {}).get("checks") or []
    return {
        "refusal": _find_refusal(checks),
        "changes": plan.get("changes") or [],
    }


async def _read_selector_change(
    request: Request,
) -> dict[str, Any] | JSONResponse:
    """Reads the JSON body of a selector change.

    Args:
        request: Incoming HTTP request whose body names the agent in
            `agent_key` and holds `investigation_selector_sql`.

    Returns:
        The body, or a 400 response saying what it lacks.
    """
    body = await _read_change(request)
    if not isinstance(body, JSONResponse) and not isinstance(
        body.get(_SELECTOR_FIELD), str
    ):
        return JSONResponse(
            {"error": f"{_SELECTOR_FIELD} is required."}, status_code=400
        )
    return body


async def _read_change(request: Request) -> dict[str, Any] | JSONResponse:
    """Reads the JSON body of a change to an attached agent.

    Args:
        request: Incoming HTTP request whose body names the agent in
            `agent_key`.

    Returns:
        The body, or a 400 response saying what it lacks.
    """
    try:
        body = await request.json()
    except ValueError:
        return JSONResponse({"error": "Expected a JSON body."}, status_code=400)
    if not isinstance(body, dict):
        return JSONResponse(
            {"error": "Expected a JSON object."}, status_code=400
        )
    agent_key = body.get("agent_key")
    if not isinstance(agent_key, str) or not agent_key.strip():
        # Without a key the change has no attachment to apply to.
        return JSONResponse(
            {"error": "agent_key is required."}, status_code=400
        )
    return body


async def _store_fields(agent_key: str, fields: dict[str, Any]) -> Any:
    """Stores fields on an attached agent through the attach route.

    Args:
        agent_key: The attachment to change.
        fields: Settable fields to change, keyed by field name.

    Returns:
        The changes, whether they were stored and when; a 400 with the agent's
        message when it refuses; or a 502 when it cannot be reached or sends
        nothing back.
    """
    try:
        result = await _get_backend_client().post_command(
            AGENTS_ATTACH_ROUTE,
            AttachAgentArgs(agent_key=agent_key, fields=fields, dry_run=False),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if not result:
        return JSONResponse(
            {"error": "The agent returned no reply to the change."},
            status_code=502,
        )
    if result.get("error"):
        # The agent's refusals (a cron it cannot run, a detached key) and its
        # storage failures carry no kind to tell them apart, so all are 400;
        # the message says which.
        return JSONResponse({"error": result["error"]}, status_code=400)
    # Not the trigger target or the object path the reply also carries, which
    # name the engine's resources.
    return {
        "written": bool(result.get("written")),
        "changes": result.get("changes") or [],
        "updated_at": result.get("updated_at"),
    }


def _validate_table(fields: dict[str, Any]) -> str:
    """Checks that a telemetry change names the table to read.

    Args:
        fields: The telemetry fields of the change.

    Returns:
        The reason the change is refused, or an empty string if it is not.
    """
    for name in ("telemetry_dataset", "telemetry_table"):
        value = fields.get(name)
        if not isinstance(value, str) or not value.strip():
            return f"{name} is required."
    return ""


def _find_refusal(checks: list[dict[str, Any]]) -> str:
    """Returns why a checked table cannot be saved, using `aqua attach`'s rule.

    Refuses a table when it does not exist, its columns match no source, or its
    `table` or `rows` check fails for a reason other than an empty table or a
    missing permission (`access_checks.is_refusing_check`). An empty table (a
    new agent may have no traffic yet) or a denied read (a grant can follow)
    does not refuse a save.

    Args:
        checks: The access check results, in order.

    Returns:
        The refusal reason, or an empty string when the table can be saved.
    """
    refusing = [c for c in checks if is_refusing_check(c)]
    missing = next((c for c in refusing if c.get("status") == "missing"), None)
    if missing is not None:
        return f"{missing.get('target') or missing.get('name')} does not exist."
    mismatch = next(
        (c for c in refusing if c.get("status") == "mismatch"), None
    )
    if mismatch is not None:
        return str(mismatch.get("detail") or "The table is in another format.")
    if refusing:
        failed = refusing[0]
        target = failed.get("target") or failed.get("name")
        return f"Reading {target} failed: {failed.get('detail')}"
    return ""


@app.get("/api/source")
async def get_source_snapshot(request: Request) -> dict:
    """Checks whether the observed agent's source code is available for citation.

    Args:
        request: Incoming HTTP request.

    Returns:
        Dictionary indicating source availability and status details.
    """
    try:
        result = await _get_backend_client().post_command(
            SOURCE_ROUTE, _build_source_args(request) or None
        )
    except Exception as exc:
        return {"available": False, "reason": _format_error(exc)}
    return result or {
        "available": False,
        "reason": "The agent returned nothing.",
    }


def _build_source_args(request: Request) -> GetSourceSnapshotArgs:
    """Builds the `source` command's body for the selected agent.

    Args:
        request: Incoming HTTP request, with an optional `agent_key` parameter.

    Returns:
        The body, naming the selected agent when the request selects one.
    """
    args = GetSourceSnapshotArgs()
    if agent_key := _read_selected_agent(request):
        args["agent_key"] = agent_key
    return args


# `:path`, because an ATIF trajectory id can be a path such as
# `trial-1/agent/trajectory.json`: the server decodes the client's `%2F`
# before routing, so the id arrives as several segments.
@app.get(
    "/api/investigations/{investigation_id}/trajectories/{trajectory_id:path}"
)
async def get_trajectory_bundle(
    investigation_id: str, trajectory_id: str, request: Request
) -> dict:
    """Retrieves the trajectory bundle of one trajectory an investigation sampled.

    Fetches the observed agent's conversation rather than investigation steps.

    Args:
        investigation_id: Investigation identifier.
        trajectory_id: Trajectory identifier.
        request: Incoming HTTP request.

    Returns:
        Dictionary containing the trajectory bundle or an error message.
    """
    try:
        result = await _get_backend_client().post_command(
            TRAJECTORY_BUNDLE_ROUTE,
            _add_selected_agent(
                GetTrajectoryBundleArgs(
                    trajectory_id=trajectory_id,
                    investigation_id=investigation_id,
                ),
                request,
            ),
        )
    except Exception as exc:
        return {"error": _format_error(exc)}
    if not result:
        return {
            "error": f"No trajectory bundle returned for {trajectory_id!r}."
        }
    if result.get("error"):
        return {"error": result["error"]}
    return result


_INLINE_EXTENSIONS: dict[str, str] = {
    "image/png": "png",
    "image/jpeg": "jpg",
    "image/gif": "gif",
    "image/webp": "webp",
}
"""The attachments the dashboard may render inline, mapped to their filename
extension. Every other media type is sent as a download of
`application/octet-stream` with `.bin`, so an HTML, SVG or script attachment
cannot run in the dashboard's origin, whatever type the input declared."""

_SHA256_RE = re.compile(r"[0-9a-f]{64}")


def _build_attachment_headers(attachment: dict[str, Any]) -> dict[str, str]:
    """Builds the response headers of one served attachment.

    Args:
        attachment: The manifest entry the engine returned, with `sha256` and
            `media_type`.

    Returns:
        Response headers setting inline vs download disposition, `nosniff`, a
        sandboxing CSP and private caching.
    """
    media_type = (
        str(attachment.get("media_type") or "").split(";", 1)[0].strip().lower()
    )
    ext = _INLINE_EXTENSIONS.get(media_type)
    inline = ext is not None
    filename = f"{attachment['sha256']}.{ext or 'bin'}"
    disposition = "inline" if inline else "attachment"
    return {
        "content-type": media_type if inline else "application/octet-stream",
        "content-disposition": f'{disposition}; filename="{filename}"',
        "x-content-type-options": "nosniff",
        "content-security-policy": "default-src 'none'; sandbox",
        "cache-control": "private, max-age=3600",
    }


_ATTACHMENT_ERROR_HEADERS = {
    "x-content-type-options": "nosniff",
    "content-security-policy": "default-src 'none'; sandbox",
    "cache-control": "no-store",
}


def _build_attachment_error(status_code: int, message: str) -> Response:
    """Builds an error answer of the attachment route.

    Carries the success path's `nosniff` and CSP, and a fixed message: the
    route never relays an exception, which can name the bucket, the object
    or the principal; it logs it instead.

    Args:
        status_code: HTTP status.
        message: One of the route's fixed messages.

    Returns:
        A JSON response with `{"error": message}`.
    """
    return JSONResponse(
        {"error": message},
        status_code=status_code,
        headers=_ATTACHMENT_ERROR_HEADERS,
    )


@app.get("/api/investigations/{investigation_id}/attachments/{sha256}")
async def get_trajectory_attachment(
    investigation_id: str, sha256: str, request: Request
) -> Response:
    """Serves one attachment of one trajectory, by its digest.

    1. Asks the engine for the manifest entry, which it returns only when
       `sha256` is in the `attachments` of the trajectory the dashboard would
       show for the selected agent, and only under the name
       `TrajectoryFileStore` gives those bytes for that agent; so the browser
       cannot name an arbitrary object or another agent's copy.
    2. With a jobs bucket, streams the object from it, which the dashboard's
       service account can read. Without one (a standalone run, or a local
       dashboard not given `AQA_JOBS_GCS_BUCKET`) or in a viewer, whose
       backend is the host's, the engine returns the bytes with the entry,
       up to its cap.

    Args:
        investigation_id: Investigation the page is opened from, passed on so
            a viewer's host can refuse investigations it does not show.
        sha256: Lowercase hexadecimal digest of the attachment.
        request: Incoming HTTP request, with `trajectory_id`, and the
            optional `location` and `agent_key`, in its query.

    Returns:
        The bytes, as a download unless they are a PNG, JPEG, GIF or WebP
        image (`_build_attachment_headers`); or a JSON error
        (`_build_attachment_error`) with 400 for no `trajectory_id`, 404 for
        an attachment not listed or whose copy is gone, 413 for bytes over
        the engine's cap, and 502 when the engine or the bucket fails.
    """
    trajectory_id = request.query_params.get("trajectory_id") or ""
    if not trajectory_id:
        return _build_attachment_error(400, "trajectory_id is required.")
    if not _SHA256_RE.fullmatch(sha256):
        return _build_attachment_error(404, "No such attachment.")
    bucket = "" if _viewer_backend.get() is not None else _read_jobs_bucket()
    args = GetTrajectoryAttachmentArgs(
        trajectory_id=trajectory_id,
        sha256=sha256,
        investigation_id=investigation_id,
    )
    if location := request.query_params.get("location"):
        args["location"] = location
    if not bucket:
        args["include_bytes"] = True
    try:
        result = await _get_backend_client().post_command(
            TRAJECTORY_ATTACHMENT_ROUTE, _add_selected_agent(args, request)
        )
    except Exception as exc:
        logger.warning("attachment command failed: %s", _format_error(exc))
        return _build_attachment_error(502, "The agent could not be asked.")
    result = result or {}
    attachment = result.get("attachment")
    if not isinstance(attachment, dict):
        if result.get(ATTACHMENT_NOT_FOUND):
            return _build_attachment_error(404, "No such attachment.")
        if result.get(ATTACHMENT_TOO_LARGE):
            return _build_attachment_error(
                413,
                "The attachment is too large to serve without the jobs bucket.",
            )
        logger.warning("attachment command answered: %s", result.get("error"))
        return _build_attachment_error(
            502, "The agent could not read the attachment."
        )
    if attachment.get("sha256") != sha256:
        return _build_attachment_error(
            502, "The agent returned another attachment."
        )
    headers = _build_attachment_headers(attachment)
    if bucket:
        uri = str(attachment.get("uri") or "")
        if not attachment_reader.is_copy_name(uri, sha256):
            return _build_attachment_error(404, "No such attachment.")
        try:
            chunks = await attachment_reader.stream_attachment(bucket, uri)
        except attachment_reader.AttachmentMissingError:
            return _build_attachment_error(
                404, "The attachment's copy is gone."
            )
        except Exception as exc:
            logger.warning(
                "streaming an attachment failed: %s", _format_error(exc)
            )
            return _build_attachment_error(
                502, "The attachment could not be read."
            )
        return StreamingResponse(chunks, headers=headers)
    encoded = attachment.get("data_base64")
    try:
        if not isinstance(encoded, str):
            raise ValueError("no bytes")
        data = base64.b64decode(encoded, validate=True)
    except ValueError:
        return _build_attachment_error(
            502, "The agent returned no readable bytes."
        )
    return Response(content=data, headers=headers)


@app.get("/api/investigations")
async def list_investigations(request: Request) -> dict:
    """Lists investigations matching the optional time window.

    Forwards backend errors so storage read failures are not rendered as
    empty investigation history.

    Args:
        request: Incoming HTTP request containing optional time window parameters.

    Returns:
        Dictionary containing investigations and optional error message.
    """
    try:
        result = await _get_backend_client().post_command(
            INVESTIGATIONS_LIST_ROUTE,
            _add_selected_agent(_extract_window_args(request), request) or None,
        )
    except Exception as exc:
        return {"investigations": [], "error": _format_error(exc)}
    result = result or {}
    investigations = result.get("investigations") or []
    if result.get("error"):
        return {"investigations": investigations, "error": result["error"]}
    return {"investigations": investigations}


@app.post("/api/investigations")
async def start_investigation(request: Request) -> dict:
    """Starts an investigation.

    Schedules the execution job and returns the new investigation record or confirmation.
    Prioritizes error reporting over investigation IDs if job submission fails.

    Args:
        request: Incoming HTTP request.

    Returns:
        Dictionary containing the scheduled investigation details, success confirmation, or error.
    """
    try:
        result = await _get_backend_client().post_command(
            INVESTIGATIONS_SCHEDULE_ROUTE,
            _add_selected_agent(AgentKeyArgs(), request) or None,
        )
    except Exception as exc:
        return {"error": _format_error(exc)}
    if result and result.get("error"):
        return {"error": result["error"]}
    if result and result.get("investigation_id"):
        return {"investigation": result}
    return {"ok": True}


@app.get("/api/stats")
async def get_investigation_stats(request: Request) -> dict:
    """Aggregates counter totals across investigations in the time window.

    Args:
        request: Incoming HTTP request with optional window boundaries.

    Returns:
        Dictionary with aggregated stats, window metadata, or error details.
    """
    try:
        result = await _get_backend_client().post_command(
            INVESTIGATIONS_STATS_ROUTE,
            _add_selected_agent(_extract_window_args(request), request) or None,
        )
    except Exception as exc:
        return {"stats": {}, "window": {}, "error": _format_error(exc)}
    result = result or {}
    stats = result.get("stats") or {}
    window = result.get("window") or {}
    if result.get("error"):
        return {"stats": stats, "window": window, "error": result["error"]}
    return {"stats": stats, "window": window}


@app.get("/api/investigations/{investigation_id}")
async def get_investigation_record(
    investigation_id: str, request: Request
) -> dict:
    """Retrieves an investigation record with full event history.

    Args:
        investigation_id: Identifier of the investigation.
        request: Incoming HTTP request.

    Returns:
        Dictionary containing the investigation record or error message.
    """
    try:
        result = await _get_backend_client().post_command(
            INVESTIGATIONS_GET_ROUTE,
            _add_selected_agent(
                GetInvestigationArgs(investigation_id=investigation_id), request
            ),
        )
    except Exception as exc:
        return {"error": _format_error(exc)}
    if not result:
        return {
            "error": f"No record returned for investigation {investigation_id!r}."
        }
    if result.get("error") and not result.get("investigation_id"):
        return {"error": result["error"]}
    return {"investigation": result}


@app.post("/api/investigations/{investigation_id}/cancel")
async def cancel_investigation(investigation_id: str, request: Request) -> Any:
    """Cancels a scheduled, pending or running investigation.

    Args:
        investigation_id: Identifier of the investigation to cancel.
        request: Incoming HTTP request, with the selected agent in its query.

    Returns:
        The cancelled investigation as `{"investigation": ...}`, or an error
        with a 502 status when the agent is unreachable and 409 when it
        refuses (an unknown investigation, or one that has already finished).
    """
    try:
        result = await _get_backend_client().post_command(
            INVESTIGATIONS_CANCEL_ROUTE,
            _add_selected_agent(
                CancelInvestigationArgs(investigation_id=investigation_id),
                request,
            ),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if not result:
        return JSONResponse(
            {
                "error": (
                    f"No record returned for investigation {investigation_id!r}."
                )
            },
            status_code=502,
        )
    if result.get("error") and not result.get("investigation_id"):
        return JSONResponse({"error": result["error"]}, status_code=409)
    return {"investigation": result}


@app.get("/api/daily")
async def get_daily_trends(request: Request) -> dict:
    """Retrieves daily aggregated metric trends for trend charts.

    Days without sweeps are omitted rather than zeroed, distinguishing inactivity
    from zero detected issues.

    Args:
        request: Incoming HTTP request containing optional time window parameters.

    Returns:
        Dictionary containing the daily trend list or error details.
    """
    try:
        result = await _get_backend_client().post_command(
            INVESTIGATIONS_DAILY_ROUTE,
            _add_selected_agent(_extract_window_args(request), request) or None,
        )
    except Exception as exc:
        return {"days": [], "error": _format_error(exc)}
    result = result or {}
    days = result.get("days") or []
    if result.get("error"):
        return {"days": days, "error": result["error"]}
    return {"days": days}


@app.get("/api/insights")
async def list_insights(request: Request) -> dict:
    """Lists grouped defect insights matching filter and pagination criteria.

    Args:
        request: Incoming HTTP request with optional query filters (status,
            investigationId, hasRootCause, pageToken, page, orderBy, pageSize, day,
            q, window).

    Returns:
        Dictionary containing formatted insights, total count, affected
        conversation counts, and next page token.
    """
    params = request.query_params
    args = _add_selected_agent(
        ListInsightsArgs(**_extract_window_args(request)), request
    )
    if status := params.get("status"):
        args["status"] = status
    if investigation_id := params.get("investigationId"):
        args["investigation_id"] = investigation_id
    if has_root_cause := _encode_tri_state(params.get("hasRootCause")):
        args["has_root_cause"] = has_root_cause
    if page_token := params.get("pageToken"):
        args["page_token"] = page_token
    if page := _parse_count(params.get("page")):
        args["page"] = page
    if order_by := params.get("orderBy"):
        args["order_by"] = order_by
    if page_size := _parse_count(params.get("pageSize")):
        args["page_size"] = page_size
    if day := params.get("day"):
        args["day"] = day
    if query := (params.get("q") or "").strip():
        args["query"] = query
    try:
        result = await _get_backend_client().post_command(
            INSIGHTS_LIST_ROUTE, args
        )
    except Exception as exc:
        return {"insights": [], "error": _format_error(exc)}
    if not result:
        return {
            "insights": [],
            "error": "The agent returned no insights payload.",
        }
    if result.get("error"):
        return {"insights": [], "error": result["error"]}
    return {
        "insights": [
            _format_insight_for_v2(i) for i in result.get("insights") or []
        ],
        "total": result.get("total", 0),
        # Passed through as the route aggregated it, over the whole filtered
        # set. The header renders this instead of summing the page it was
        # handed, which states a fraction of the deployment as the total and
        # counts one conversation once per sweep and once per insight.
        "conversations": result.get("conversations"),
        "next_page_token": result.get("next_page_token"),
    }


# --------------------------------------------------------------------------- #
# The v2 dashboard's vocabulary
#
# The replacement dashboard was built against a schema whose insight records
# carry root causes, confidence metrics, and verification source lines.
# This deployment records root causes through `record_root_cause` in the chat
# agent during on-demand triage rather than during investigation sweeps.
#
# Vocabulary reconciliation lives here in the dashboard service because the
# underlying command routes serve CLI and agent clients that do not require
# front-end specific fields.
#
# **Nothing here invents a value.** Where we hold a field under another name
# it is projected; where we do not hold it, the key is left absent and the
# client decides how the gap reads. `confidence` is not measured by this
# pipeline, so the dashboard does not render it.
# --------------------------------------------------------------------------- #

VERIFICATION_STEP = "verification"
"""Key under which a sighting's cluster-verification result is stored in
`analyses`. A hand-copy of the agent's `VERIFICATION_ANALYSIS_KEY`, because
this image ships without the agent's packages; `tests/test_ui_investigations.py`
holds the two level."""


def _extract_verification_field(analyses: Any, name: str) -> str:
    """Extracts a string field from cluster-verification analyses.

    Args:
        analyses: Analyses dictionary or object from a sighting.
        name: Key name inside the verification step to retrieve.

    Returns:
        Stripped string value, or an empty string if absent or invalid.
    """
    if not isinstance(analyses, dict):
        return ""
    step = analyses.get(VERIFICATION_STEP)
    if not isinstance(step, dict):
        return ""
    value = step.get(name)
    return value.strip() if isinstance(value, str) else ""


def _extract_diagnosis(analyses: Any) -> str:
    """Extracts the verification explanation from the sighting analyses map.

    Args:
        analyses: Analyses mapping from an occurrence.

    Returns:
        Explanation string, or an empty string if missing.
    """
    return _extract_verification_field(analyses, "explanation")


def _extract_refined_label(analyses: Any) -> str:
    """Extracts the refined label proposed during verification.

    The original `Insight.label` is preserved as the recurrence key for later
    sweeps; this value serves purely as a display name.

    Args:
        analyses: Analyses mapping from an occurrence.

    Returns:
        Refined label string, or an empty string if missing.
    """
    return _extract_verification_field(analyses, "refined_label")


def _format_insight_for_v2(
    insight: dict,
    occurrences: list[dict] | None = None,
    root_causes: list[dict] | None = None,
) -> dict:
    """Formats an insight record for the dashboard interface.

    1. Rounds the engine's `impact`, the figure it ranks insights by, to
       whole conversations (`_resolve_impact`).
    2. Extracts `diagnosis` from the most recent sighting's verification analysis.
    3. Computes `has_root_cause` to allow summary badges without full record fetches.
       Investigation sweeps do not record root causes during detection; root causes
       are recorded on demand by `record_root_cause` during interactive triage.
       Undiagnosed insights represent active findings awaiting diagnosis.
    4. Applies `refined_label` from verification analysis when available.

    Args:
        insight: Raw insight record from the backend store.
        occurrences: Optional list of occurrence records for this insight.
        root_causes: Optional list of root cause analysis records.

    Returns:
        Formatted insight dictionary with impact, diagnosis, and status markers.
    """
    diagnosis = insight.get("diagnosis") or ""
    if not diagnosis and occurrences:
        diagnosis = str(occurrences[0].get("diagnosis") or "")
    diagnosed = (
        bool(insight.get("has_root_cause"))
        or bool(root_causes)
        or any(
            occurrence.get("root_causes") for occurrence in occurrences or []
        )
    )
    refined_label = insight.get("refined_label") or ""
    if not refined_label and occurrences:
        refined_label = str(occurrences[0].get("refined_label") or "")
    context_ids = _extract_root_cause_context_ids(
        insight, occurrences, root_causes
    )
    return {
        **insight,
        "impact": _resolve_impact(insight),
        "diagnosis": diagnosis,
        "has_root_cause": diagnosed,
        "root_cause_context_ids": context_ids,
        "refined_label": refined_label,
    }


def _extract_root_cause_context_ids(
    insight: dict,
    occurrences: list[dict] | None,
    root_causes: list[dict] | None,
) -> list[str]:
    """Collects distinct non-empty chat context IDs across root-cause sources.

    Args:
        insight: Raw insight dictionary (may carry `root_cause_context_ids`).
        occurrences: Optional occurrence dicts with nested `root_causes`.
        root_causes: Optional top-level root-cause dicts.

    Returns:
        Deduplicated list of non-empty `context_id` strings.
    """
    candidates: list[str] = []
    for cid in insight.get("root_cause_context_ids") or []:
        if isinstance(cid, str) and cid.strip():
            candidates.append(cid.strip())
    for record in root_causes or []:
        cid = record.get("context_id") if isinstance(record, dict) else None
        if isinstance(cid, str) and cid.strip():
            candidates.append(cid.strip())
    for occurrence in occurrences or []:
        for record in occurrence.get("root_causes") or []:
            cid = record.get("context_id") if isinstance(record, dict) else None
            if isinstance(cid, str) and cid.strip():
                candidates.append(cid.strip())
    return list(dict.fromkeys(candidates))


def _resolve_impact(insight: dict) -> int:
    """Resolves the figure the dashboard shows as an insight's impact.

    Args:
        insight: Insight view from the engine.

    Returns:
        Its `impact` (`reader.compute_impact`: estimated conversations, or
        reviewed ones where there is no estimate) rounded to a whole number,
        or its affected trajectory count from an engine that reports none.
    """
    impact = insight.get("impact")
    if impact is None:
        return int(insight.get("trajectory_count") or 0)
    return round(float(impact))


def _format_occurrence_for_v2(occurrence: dict) -> dict:
    """Formats a sighting occurrence for the dashboard interface.

    1. Projects `trajectory_ids` to `evidence_trajectory_ids`.
    2. Maps `trajectory_count` to `trajectories_checked`.
    3. Populates Cloud Trace console links and the risk signals each
       trajectory was picked for, keyed by trajectory ID.
    4. Extracts `diagnosis` and `refined_label` from verification analyses without
       conflating autorater evaluations with human or agent diagnoses.

    Args:
        occurrence: Raw occurrence record from the backend store.

    Returns:
        Formatted occurrence dictionary for dashboard display.
    """
    view = dict(occurrence)
    view.setdefault(
        "evidence_trajectory_ids", occurrence.get("trajectory_ids") or []
    )
    view.setdefault(
        "trajectories_checked", int(occurrence.get("trajectory_count") or 0)
    )
    view.setdefault("console_urls", _extract_console_urls(occurrence))
    view.setdefault("sampling_signals", _extract_sampling_signals(occurrence))
    view["root_causes"] = occurrence.get("root_causes") or []
    if not view.get("diagnosis"):
        view["diagnosis"] = _extract_diagnosis(occurrence.get("analyses"))
    if not view.get("refined_label"):
        view["refined_label"] = _extract_refined_label(
            occurrence.get("analyses")
        )
    return view


def _extract_console_urls(occurrence: dict) -> dict[str, str]:
    """Maps conversation trajectory IDs to their Cloud Trace console URLs.

    Returns a dictionary keyed by trajectory ID so caller-defined iteration order
    in `evidence_trajectory_ids` is preserved.

    Args:
        occurrence: Sighting occurrence record containing trajectory metadata.

    Returns:
        Dictionary mapping trajectory IDs to Cloud Trace console URLs.
    """
    return {
        trajectory["trajectory_id"]: trajectory["console_url"]
        for trajectory in occurrence.get("investigation_trajectories") or []
        if trajectory.get("trajectory_id") and trajectory.get("console_url")
    }


def _extract_sampling_signals(occurrence: dict) -> dict[str, dict]:
    """Maps trajectory IDs to the risk signals weighted sampling scored them on.

    Args:
        occurrence: Sighting occurrence record containing trajectory metadata.

    Returns:
        Dictionary mapping trajectory IDs to their sampling signals; a
        trajectory sampled uniformly has no entry.
    """
    return {
        trajectory["trajectory_id"]: trajectory["sampling_signals"]
        for trajectory in occurrence.get("investigation_trajectories") or []
        if trajectory.get("trajectory_id")
        and trajectory.get("sampling_signals")
    }


@app.get("/api/insights/{insight_id}")
async def get_insight_detail(insight_id: str, request: Request) -> dict:
    """Retrieves detailed insight information including occurrences and root causes.

    Conversation turns stored on finding examples are omitted unless requested
    via `includeTraces=1`; insight correlation stores examples without them.

    Args:
        insight_id: Unique insight identifier.
        request: Incoming HTTP request containing optional query parameters
            (`investigationId`, `pageToken`, `includeTraces`).

    Returns:
        Dictionary containing the formatted insight, occurrences, root causes,
        and next page token.
    """
    params = request.query_params
    args = GetInsightArgs(
        insight_id=insight_id,
        investigation_id=params.get("investigationId") or "",
        page_token=params.get("pageToken") or "",
        include_traces=params.get("includeTraces") in ("1", "true"),
        # The links, without the conversations they link to. The panel shows
        # each failing rubric's expected/actual behavior and offers a way out
        # to the trace.
        include_trajectories=True,
    )
    _add_selected_agent(args, request)
    try:
        result = await _get_backend_client().post_command(
            INSIGHTS_GET_ROUTE, args
        )
    except Exception as exc:
        return {"error": _format_error(exc)}
    if not result:
        return {"error": f"No record returned for insight {insight_id!r}."}
    if result.get("error"):
        return {"error": result["error"]}
    occurrences = [
        _format_occurrence_for_v2(o) for o in result.get("occurrences") or []
    ]
    root_causes = result.get("root_causes") or []
    return {
        # Occurrences first: the insight's diagnosis is the newest sighting's.
        "insight": _format_insight_for_v2(
            result.get("insight") or {}, occurrences, root_causes
        ),
        "occurrences": occurrences,
        # Top-level root causes ensure diagnoses remain accessible even if an
        # occurrence ID was regenerated during a retry.
        "root_causes": root_causes,
        "next_page_token": result.get("next_page_token"),
    }


# --------------------------------------------------------------------------- #
# The two judgements an operator makes on the insight list.
#
# Both take the id in the path and answer a one-key object, because that is what
# the front end was written against and it is not ours to choose. Dismiss sends
# no body at all -- not an empty one -- so nothing here may read it.
#
# Neither hides anything client-side: both mutations just re-read
# `/api/insights`, so it is the agent's list query that has to stop returning
# the row. A 4xx here is the button reading as broken, which is the state this
# pair of routes exists to end.
# --------------------------------------------------------------------------- #


@app.post("/api/insights/{insight_id}/dismiss")
async def dismiss_insight(insight_id: str, request: Request) -> Any:
    """Dismisses an insight, hiding it from default active listings.

    Args:
        insight_id: Identifier of the insight to dismiss.
        request: Incoming HTTP request, with the selected agent in its query.

    Returns:
        JSON response with the backend result or HTTP error status.
    """
    try:
        result = await _get_backend_client().post_command(
            INSIGHTS_DISMISS_ROUTE,
            _add_selected_agent(
                DismissInsightArgs(insight_id=insight_id), request
            ),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if result.get("error"):
        return JSONResponse({"error": result["error"]}, status_code=404)
    return result


@app.post("/api/insights/{insight_id}/merge")
async def merge_insight(insight_id: str, request: Request) -> Any:
    """Merges an insight into a target insight as a duplicate.

    Args:
        insight_id: Identifier of the source insight being merged.
        request: Incoming HTTP request containing `target_insight_id` in JSON body.

    Returns:
        JSON response confirming the merge or returning an HTTP error.
    """
    try:
        body = await request.json()
    except ValueError:
        return JSONResponse({"error": "Expected a JSON body."}, status_code=400)
    target = str((body or {}).get("target_insight_id") or "")
    if not target:
        return JSONResponse(
            {"error": "target_insight_id is required."}, status_code=400
        )
    try:
        result = await _get_backend_client().post_command(
            INSIGHTS_MERGE_ROUTE,
            _add_selected_agent(
                MergeInsightArgs(
                    insight_id=insight_id, target_insight_id=target
                ),
                request,
            ),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if result.get("error"):
        # Both refusals are about which insights were named, so they read as the
        # caller's mistake rather than this service's.
        return JSONResponse({"error": result["error"]}, status_code=400)
    return result


@app.get("/healthz")
async def get_liveness() -> dict:
    return {"status": "ok"}


# --------------------------------------------------------------------------- #
# A2A proxy for the dashboard's chat agent.
#
# The browser holds no ADC and this service does not share an origin with the
# deployed engine, so a JSON-RPC call from the dashboard's A2A client has to
# land here first and be forwarded with a bearer token. Everything the browser
# sees is same-origin: it hardcodes `/a2a` for RPC and reads the agent card
# from the well-known root, which is why both aliases below exist.
# --------------------------------------------------------------------------- #

AGENT_CARD_SUFFIX = "/.well-known/agent-card.json"


def _resolve_a2a_upstream() -> tuple[str, bool]:
    """Resolves the upstream base URL and authentication requirement for A2A proxying.

    Returns:
        Tuple of `(base_url, needs_auth)` where `needs_auth` indicates if bearer
        tokens must be attached.

    Raises:
        RuntimeError: If no supported backend client is configured.
    """
    # The environment's client, as a viewer's backend has no A2A route and a
    # viewer refuses chat before it reaches here.
    return resolve_a2a_base_url(_create_default_backend_client())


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


def _build_json_error(status_code: int, message: str) -> Response:
    return Response(
        content=json.dumps({"error": message}),
        status_code=status_code,
        media_type="application/json",
    )


@app.get(AGENT_CARD_SUFFIX)
async def proxy_a2a_agent_card(request: Request) -> Any:
    """Proxies the A2A agent card at the well-known discovery path.

    Args:
        request: Incoming HTTP request.

    Returns:
        Response containing the rewritten agent card JSON.
    """
    return await proxy_a2a_request(
        f"{CHAT_A2A_APP}{AGENT_CARD_SUFFIX}", request
    )


@app.post("/a2a")
async def proxy_a2a_rpc(request: Request) -> Any:
    """Proxies the chat agent JSON-RPC endpoint.

    Args:
        request: Incoming HTTP request.

    Returns:
        Proxied JSON-RPC response or streaming SSE response.
    """
    return await proxy_a2a_request(CHAT_A2A_APP, request)


@app.api_route("/a2a/{path:path}", methods=["GET", "POST"])
async def proxy_a2a_request(path: str, request: Request) -> Any:
    """Forwards an A2A agent card or JSON-RPC request to the upstream backend.

    Args:
        path: Target subpath under the A2A application route.
        request: Incoming HTTP request.

    Returns:
        Proxied Response or StreamingResponse.
    """
    try:
        base, needs_auth = _resolve_a2a_upstream()
    except RuntimeError as exc:
        return _build_json_error(503, str(exc))

    headers = {
        "content-type": request.headers.get("content-type", "application/json")
    }
    if needs_auth:
        headers["authorization"] = f"Bearer {get_adc_token()}"

    url = f"{base}/a2a/{path}"
    body = await request.body()
    if _is_streaming_send(body):
        return StreamingResponse(
            _stream_a2a(url, headers, body),
            media_type="text/event-stream",
            # Buffering a stream defeats the point of relaying it frame by
            # frame, and an intermediary will do it unless told not to.
            headers={"cache-control": "no-cache", "x-accel-buffering": "no"},
        )

    upstream = await _forward(
        request.method, url, headers=headers, content=body or None
    )
    if upstream.status_code < 400 and not _carries_json(upstream):
        # A2A speaks JSON; a success that is not JSON is the placeholder's own
        # page, which the browser's A2A client can only fail to parse.
        return _build_json_error(503, _NOT_DEPLOYED)
    content = upstream.content
    if path.endswith(AGENT_CARD_SUFFIX) and upstream.status_code == 200:
        content = _rewrite_card_to_same_origin(content, base)
    return Response(
        content=content,
        status_code=upstream.status_code,
        media_type=upstream.headers.get("content-type", "application/json"),
    )


def _carries_json(response: Any) -> bool:
    """Checks whether an HTTP response carries a valid JSON body.

    Args:
        response: Upstream HTTP response object.

    Returns:
        True if the response content type or body is valid JSON.
    """
    if not response.content:
        return False
    media = (
        (response.headers.get("content-type") or "")
        .split(";")[0]
        .strip()
        .lower()
    )
    if media.endswith("json"):
        return True
    try:
        json.loads(response.content)
    except ValueError:
        return False
    return True


# Streaming methods that return Server-Sent Events rather than buffered responses.
_STREAMING_METHODS = frozenset(
    {
        "message/stream",
        "SendStreamingMessage",
        "tasks/resubscribe",
        "TaskSubscription",
    }
)


def _is_streaming_send(body: bytes) -> bool:
    """Checks whether a JSON-RPC request calls a streaming method.

    Args:
        body: Raw request body bytes.

    Returns:
        True if the JSON-RPC payload specifies a streaming method.
    """
    try:
        payload = json.loads(body or b"{}")
    except (ValueError, UnicodeDecodeError):
        return False
    return (
        isinstance(payload, dict)
        and payload.get("method") in _STREAMING_METHODS
    )


async def _stream_a2a(
    url: str, headers: dict[str, str], body: bytes
) -> AsyncIterator[bytes]:
    """Relays upstream SSE frames, synthesizing missing artifact updates if dropped.

    1. Streams frames incrementally from upstream without buffering.
    2. Translates non-200 responses and unframed error bodies into SSE error frames.
    3. Forwards intermediate frames, tracking task identifiers and holding the final frame.
    4. If no artifact updates were streamed before completion, fetches the task to
       reconstruct and emit the missing artifact frames.
    5. Yields the withheld final terminal frame to close the turn.

    Args:
        url: Upstream endpoint URL.
        headers: Request headers.
        body: Request body bytes.

    Yields:
        SSE data frame bytes.
    """
    saw_artifact = False
    final_frame: bytes | None = None
    task_id = context_id = rpc_id = None
    async with _create_streaming_client() as http:
        async with http.stream(
            "POST", url, headers=headers, content=body
        ) as upstream:
            if upstream.status_code != 200:
                # Without this an upstream failure is an empty stream, which
                # the browser draws as a reply that never arrives.
                detail = (await upstream.aread()).decode(errors="replace")[:500]
                yield _build_sse_frame(
                    _extract_request_id(body),
                    {"code": upstream.status_code, "message": detail},
                    key="error",
                )
                return
            if not _is_event_stream(upstream.headers.get("content-type")):
                # A rejected request is answered with 200 and a plain JSON-RPC
                # error body, no SSE framing at all: every line of it fails the
                # `data:` test below, so the relay ends having yielded nothing
                # and the browser hangs exactly as it does on a failure.
                yield _unframed_body_to_error_frame(
                    await upstream.aread(), _extract_request_id(body)
                )
                return
            async for line in upstream.aiter_lines():
                if not line.startswith("data:"):
                    continue
                frame = line[len("data:") :].strip()
                try:
                    parsed = json.loads(frame) or {}
                except ValueError:
                    yield f"data: {frame}\n\n".encode()
                    continue
                if "error" in parsed:
                    # A2A reports a refusal as a 200 carrying an error object.
                    yield f"data: {frame}\n\n".encode()
                    continue
                result = parsed.get("result") or {}
                rpc_id = parsed.get("id", rpc_id)
                task = result.get("task") if "task" in result else result
                if isinstance(task, dict) and task.get("id"):
                    task_id = task_id or task.get("id")
                    context_id = context_id or task.get("contextId")
                if (
                    "artifactUpdate" in result
                    or result.get("kind") == "artifact-update"
                ):
                    saw_artifact = True
                if _is_final_frame(result):
                    final_frame = f"data: {frame}\n\n".encode()
                    continue
                yield f"data: {frame}\n\n".encode()

    if not saw_artifact and task_id:
        for repaired in await _fetch_task_artifact_frames(
            url, headers, task_id, context_id, rpc_id
        ):
            yield repaired
    if final_frame:
        yield final_frame


# The spec dialect marks the last frame with `final: true`; the proto-JSON one
# has no such field and signals it with a terminal state instead.
_TERMINAL_STATES = frozenset(
    {
        "completed",
        "failed",
        "canceled",
        "cancelled",
        "rejected",
        "task_state_completed",
        "task_state_failed",
        "task_state_canceled",
        "task_state_cancelled",
        "task_state_rejected",
    }
)


def _is_final_frame(result: dict[str, Any]) -> bool:
    """Checks whether an SSE result payload represents a terminal turn state.

    Args:
        result: Decoded result dictionary from an SSE data frame.

    Returns:
        True if the frame signals completion, cancellation, or failure.
    """
    update = result.get("statusUpdate") if "statusUpdate" in result else result
    if not isinstance(update, dict):
        return False
    if update.get("final"):
        return True
    state = (update.get("status") or {}).get("state")
    return isinstance(state, str) and state.lower() in _TERMINAL_STATES


async def _fetch_task_artifact_frames(
    url: str,
    headers: dict[str, str],
    task_id: str,
    context_id: str | None,
    rpc_id: Any,
) -> list[bytes]:
    """Fetches a completed task to synthesize missing artifact frames.

    Args:
        url: Upstream endpoint URL.
        headers: HTTP request headers.
        task_id: Identifier of the completed task.
        context_id: Associated conversation context identifier, if any.
        rpc_id: Original JSON-RPC request identifier.

    Returns:
        List of encoded SSE artifact update frames.
    """
    request = {
        "jsonrpc": "2.0",
        "id": rpc_id if rpc_id is not None else 1,
        # `id`, not the proto-ish `name`: `GetTaskRequest` has no `name` field
        # and rejects it as invalid params.
        "method": "GetTask",
        "params": {"id": task_id},
    }
    try:
        response = await _forward(
            "POST", url, headers=headers, content=json.dumps(request).encode()
        )
        result = (response.json() or {}).get("result") or {}
    except Exception:
        # Repair is best effort: the turn's text already reached the browser,
        # and failing here would discard it along with the withheld final frame.
        return []
    task = result.get("task") if "task" in result else result
    if not isinstance(task, dict):
        return []
    return [
        _build_sse_frame(
            rpc_id,
            {
                "artifactUpdate": {
                    "taskId": task_id,
                    "contextId": context_id,
                    "artifact": artifact,
                    "append": False,
                    "lastChunk": True,
                }
            },
        )
        for artifact in task.get("artifacts") or []
    ]


def _build_sse_frame(rpc_id: Any, result: Any, key: str = "result") -> bytes:
    return (
        b"data: "
        + json.dumps({"id": rpc_id, "jsonrpc": "2.0", key: result}).encode()
        + b"\n\n"
    )


def _is_event_stream(content_type: str | None) -> bool:
    """Checks whether the Content-Type header specifies a text/event-stream.

    Args:
        content_type: Value of the Content-Type header.

    Returns:
        True if the media type is text/event-stream.
    """
    return (content_type or "").split(";")[
        0
    ].strip().lower() == "text/event-stream"


def _extract_request_id(body: bytes) -> Any:
    """Extracts the JSON-RPC request identifier from the request body.

    Args:
        body: Raw request body bytes.

    Returns:
        JSON-RPC request identifier, or None if invalid or absent.
    """
    try:
        payload = json.loads(body or b"{}")
    except (ValueError, UnicodeDecodeError):
        return None
    return payload.get("id") if isinstance(payload, dict) else None


def _unframed_body_to_error_frame(body: bytes, rpc_id: Any) -> bytes:
    """Converts an unframed upstream response body into an SSE error frame.

    Args:
        body: Raw response bytes from the upstream server.
        rpc_id: JSON-RPC request identifier.

    Returns:
        Formatted SSE error frame bytes.
    """
    text = body.decode(errors="replace").strip()
    try:
        error = (json.loads(text) or {}).get("error")
    except (ValueError, AttributeError):
        error = None
    if not isinstance(error, dict):
        error = {"code": -32603, "message": text[:500] or _NOT_DEPLOYED}
    return _build_sse_frame(rpc_id, error, key="error")


def _rewrite_card_to_same_origin(content: bytes, base: str) -> bytes:
    """Rewrites absolute upstream URLs in an agent card to same-origin proxy paths.

    Args:
        content: Raw agent card JSON bytes.
        base: Upstream base URL prefix to strip.

    Returns:
        Modified agent card JSON bytes with relative proxy endpoints.
    """
    try:
        card = json.loads(content)
    except ValueError:
        return content

    def rewrite(url: object) -> object:
        if isinstance(url, str) and url.startswith(base):
            return url[len(base) :] or "/"
        return url

    if "url" in card:
        card["url"] = rewrite(card["url"])
    for key in ("supportedInterfaces", "additionalInterfaces"):
        for interface in card.get(key) or []:
            if isinstance(interface, dict) and "url" in interface:
                interface["url"] = rewrite(interface["url"])
    return json.dumps(card).encode()


# --------------------------------------------------------------------------- #
# `/lha/*` -- surfaces the replacement dashboard calls that AQuA does not have.
#
# These answer 501, and the wording matters. An empty object renders as
# "nothing here", which is indistinguishable from a real empty state and is a
# lie about a surface that does not exist; the client also short-circuits on
# 501 and would otherwise retry a route that will never appear. Two exceptions:
# `/lha/sessions`, which answers an empty list, and `/lha/contexts`, which is
# backed by the task store and saved chat names.
# --------------------------------------------------------------------------- #

# `/lha` originates from the Long Horizon Agent implementation:
# https://github.com/google/adk-samples/tree/main/core/python/long-horizon-harness

_LHA_ABSENT = {
    "state": "AQuA has no workspace state; the dashboard reads /api/config.",
    "workspace": "AQuA watches one deployed agent, so there is no workspace tree.",
    "uploads": "AQuA ingests telemetry from the observed agent, not uploads.",
    "feedback": "Feedback is filed as an issue in google/adk-recipes.",
}


def _build_lha_unavailable_response(area: str) -> JSONResponse:
    """Returns an HTTP 501 Not Implemented response for unsupported LHA routes.

    Args:
        area: Route area name (e.g. workspace, uploads, feedback).

    Returns:
        JSONResponse with HTTP 501 status and error details.
    """
    return JSONResponse(
        status_code=501,
        content={
            "error": "not available in AQuA",
            "area": area,
            "detail": _LHA_ABSENT.get(area, "Not implemented in AQuA."),
        },
    )


# --------------------------------------------------------------------------- #
# The goal and the memories
#
# Pass-throughs, like every other panel: the agent owns these documents, so the
# object layout, the goal's versions, the memory ids and the write paths live
# there and this process only relays.
# Reading them from GCS here as well would be a second implementation of the
# same contract, and the two would drift.
# --------------------------------------------------------------------------- #


@app.get("/api/goal")
async def get_goal(request: Request) -> dict:
    """Retrieves the active quality goal and version for the observed agent.

    Args:
        request: Incoming HTTP request, with the selected agent in its query.

    Returns:
        Dictionary containing the goal text and active version or error details.
    """
    try:
        result = await _get_backend_client().post_command(
            GOAL_GET_ROUTE, _add_selected_agent(AgentKeyArgs(), request)
        )
    except Exception as exc:
        return {
            "goal": None,
            "available": False,
            "reason": _format_error(exc),
        }
    if not result:
        return {
            "goal": None,
            "available": False,
            "reason": "The agent returned no goal payload.",
        }
    return result


@app.put("/api/goal")
async def put_goal(request: Request) -> Any:
    """Updates the quality goal for the observed agent.

    Args:
        request: Incoming HTTP request with JSON body containing `goal`.

    Returns:
        JSON response with the updated goal or HTTP error.
    """
    try:
        body = await request.json()
    except ValueError:
        return JSONResponse({"error": "Expected a JSON body."}, status_code=400)
    try:
        result = await _get_backend_client().post_command(
            GOAL_SET_ROUTE,
            _add_selected_agent(
                SetGoalArgs(goal=str((body or {}).get("goal") or "")), request
            ),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if result.get("error"):
        # The agent refuses a goal over 8 KiB; that is the caller's mistake,
        # not a failure of this service.
        return JSONResponse({"error": result["error"]}, status_code=400)
    return result


@app.get("/api/goal/versions")
async def get_goal_versions(request: Request) -> dict:
    """Lists every saved version of the goal, most recently active first.

    Restoring one is a PUT of its text to /api/goal.

    Args:
        request: Incoming HTTP request, with the selected agent in its query.

    Returns:
        Dictionary containing the versions or error details.
    """
    try:
        result = await _get_backend_client().post_command(
            GOAL_VERSIONS_ROUTE, _add_selected_agent(AgentKeyArgs(), request)
        )
    except Exception as exc:
        return {
            "versions": [],
            "available": False,
            "reason": _format_error(exc),
        }
    if not result:
        return {
            "versions": [],
            "available": False,
            "reason": "The agent returned no goal versions payload.",
        }
    return result


@app.get("/api/memories")
async def list_memories(request: Request) -> dict:
    """Lists the memories the developer asked the chat to keep, newest first.

    Args:
        request: Incoming HTTP request, with the selected agent in its query.

    Returns:
        Dictionary containing the memories or error details.
    """
    try:
        result = await _get_backend_client().post_command(
            MEMORIES_LIST_ROUTE, _add_selected_agent(AgentKeyArgs(), request)
        )
    except Exception as exc:
        return {
            "memories": [],
            "available": False,
            "reason": _format_error(exc),
        }
    if not result:
        return {
            "memories": [],
            "available": False,
            "reason": "The agent returned no memories payload.",
        }
    return result


@app.delete("/api/memories/{memory_id}")
async def delete_memory(memory_id: str, request: Request) -> Any:
    """Deletes a memory by identifier.

    Args:
        memory_id: Identifier of the memory to delete.
        request: Incoming HTTP request, with the selected agent in its query.

    Returns:
        JSON response confirming deletion or HTTP error.
    """
    try:
        result = await _get_backend_client().post_command(
            MEMORIES_DELETE_ROUTE,
            _add_selected_agent(DeleteMemoryArgs(memory_id=memory_id), request),
        )
    except Exception as exc:
        return JSONResponse({"error": _format_error(exc)}, status_code=502)
    if result.get("error"):
        return JSONResponse({"error": result["error"]}, status_code=404)
    return result


def _read_jobs_bucket() -> str:
    """Reads the configured Cloud Storage jobs bucket name from the environment.

    Returns:
        Bucket name string, or empty string if unset.
    """
    return os.getenv("AQA_JOBS_GCS_BUCKET", "")


def _resolve_local_adk_base_url() -> str:
    """Resolves the local ADK/mock base URL when running without an engine or bucket.

    Returns:
        Normalized ``AGENT_ADK_BASE_URL`` when ``AQA_BACKEND=adk`` or no engine
        is configured, otherwise ``""``.
    """
    base = os.getenv("AGENT_ADK_BASE_URL", "").strip().rstrip("/")
    if not base:
        return ""
    backend = os.getenv("AQA_BACKEND", "").strip().lower()
    if backend == "adk":
        return base
    if (
        os.getenv("AGENT_ENGINE_RESOURCE_ID", "").strip()
        or os.getenv("AGENT_ENGINE_URL", "").strip()
    ):
        return ""
    return base


async def _proxy_local_contexts(
    method: str,
    subpath: str = "",
    *,
    payload: dict[str, Any] | None = None,
    fallback_body: dict[str, Any] | None = None,
) -> Any:
    """Proxies a `/lha/contexts` operation to the local ADK or mock server.

    Args:
        method: HTTP method (`GET`, `PUT`, or `DELETE`).
        subpath: Subpath under `/lha/contexts` (e.g. ``/{id}/tasks``).
        payload: Optional JSON body dictionary.
        fallback_body: Additional fields merged into 502 error payloads.

    Returns:
        Upstream Response, or an HTTP 501/502 JSONResponse.
    """
    base = _resolve_local_adk_base_url()
    if not base:
        return _build_lha_unavailable_response("contexts")
    url = f"{base}/lha/contexts{subpath}"
    content = json.dumps(payload).encode() if payload is not None else None
    try:
        upstream = await _forward(
            method,
            url,
            headers={"content-type": "application/json"},
            content=content,
        )
    except Exception as exc:
        body: dict[str, Any] = {
            **(fallback_body or {}),
            "error": f"{type(exc).__name__}: {exc}",
        }
        return JSONResponse(body, status_code=502)
    return Response(
        content=upstream.content,
        status_code=upstream.status_code,
        media_type=upstream.headers.get("content-type", "application/json"),
    )


async def _list_contexts() -> Any:
    """Lists conversations stored in Cloud Storage or the local backend.

    Returns:
        Dictionary mapping "contexts" to conversation summaries, or error response.
    """
    bucket = _read_jobs_bucket()
    if not bucket:
        return await _proxy_local_contexts(
            "GET", fallback_body={"contexts": []}
        )
    try:
        contexts = await task_reader.list_contexts(bucket)
    except Exception as exc:
        return JSONResponse(
            {"contexts": [], "error": f"{type(exc).__name__}: {exc}"},
            status_code=502,
        )
    return {"contexts": contexts}


@app.get("/lha/contexts")
@app.get("/lha/contexts/")
async def list_lha_contexts() -> Any:
    return await _list_contexts()


@app.get("/lha/contexts/{context_id}/tasks")
async def list_lha_context_tasks(context_id: str) -> Any:
    """Retrieves task transcripts for a conversation context, ordered chronologically.

    Args:
        context_id: Conversation context identifier.

    Returns:
        Dictionary mapping "tasks" to the list of task records, or error response.
    """
    bucket = _read_jobs_bucket()
    if not bucket:
        return await _proxy_local_contexts(
            "GET",
            f"/{context_id}/tasks",
            fallback_body={"tasks": []},
        )
    try:
        tasks = await task_reader.list_context_tasks(bucket, context_id)
    except Exception as exc:
        return JSONResponse(
            {"tasks": [], "error": f"{type(exc).__name__}: {exc}"},
            status_code=502,
        )
    return {"tasks": tasks}


@app.delete("/lha/contexts/{context_id}")
async def delete_lha_context(context_id: str) -> Any:
    """Deletes a conversation context's task blobs and saved name from storage.

    Removing the underlying task blobs ensures the deleted conversation is not
    resurfaced during subsequent context listings.

    Args:
        context_id: Identifier of the conversation context to delete.

    Returns:
        Dict mapping "deleted" to the number of erased task blobs (the saved
        name is not counted), or an HTTP 501/502 JSONResponse on failure.
    """
    bucket = _read_jobs_bucket()
    if not bucket:
        return await _proxy_local_contexts("DELETE", f"/{context_id}")
    try:
        deleted = await task_reader.delete_context(bucket, context_id)
    except Exception as exc:
        # Omit count on failure because partial deletes leave the remaining count indeterminate.
        return JSONResponse(
            {"error": f"{type(exc).__name__}: {exc}"}, status_code=502
        )
    return {"deleted": deleted}


# The dashboard caps a name at 80 UTF-16 code units, so this limit only rejects
# requests from other callers.
_CONTEXT_TITLE_MAX_LENGTH = 200


def _extract_context_title(body: Any) -> str:
    """Extracts and validates the chat name from a rename request body.

    Args:
        body: Decoded JSON request body.

    Returns:
        The name with surrounding whitespace removed.

    Raises:
        ValueError: If the name is missing, blank, or exceeds
            `_CONTEXT_TITLE_MAX_LENGTH` characters.
    """
    title = body.get("title") if isinstance(body, dict) else None
    if not isinstance(title, str) or not title.strip():
        raise ValueError("Expected a non-empty string `title`.")
    title = title.strip()
    if len(title) > _CONTEXT_TITLE_MAX_LENGTH:
        raise ValueError(
            f"`title` is longer than {_CONTEXT_TITLE_MAX_LENGTH} characters."
        )
    return title


@app.put("/lha/contexts/{context_id}/title")
async def save_lha_context_title(context_id: str, request: Request) -> Any:
    """Saves the name a user gave a conversation, so every browser shows it.

    Args:
        context_id: Conversation context identifier.
        request: Incoming HTTP request with JSON body containing `title`.

    Returns:
        Dict mapping "title" to the saved name, or an HTTP 400/501/502
        JSONResponse on failure.
    """
    bucket = _read_jobs_bucket()
    local_base = "" if bucket else _resolve_local_adk_base_url()
    if not bucket and not local_base:
        return _build_lha_unavailable_response("contexts")
    try:
        body = await request.json()
    except ValueError:
        return JSONResponse({"error": "Expected a JSON body."}, status_code=400)
    try:
        title = _extract_context_title(body)
    except ValueError as exc:
        return JSONResponse({"error": str(exc)}, status_code=400)
    if not bucket:
        return await _proxy_local_contexts(
            "PUT", f"/{context_id}/title", payload={"title": title}
        )
    try:
        await task_reader.save_context_title(bucket, context_id, title)
    except Exception as exc:
        return JSONResponse(
            {"error": f"{type(exc).__name__}: {exc}"}, status_code=502
        )
    return {"title": title}


@app.api_route(
    "/lha/sessions", methods=["GET", "POST", "PUT", "DELETE", "PATCH"]
)
@app.api_route(
    "/lha/sessions/", methods=["GET", "POST", "PUT", "DELETE", "PATCH"]
)
def list_lha_sessions() -> Any:
    """Returns an empty session list for client-managed sessions.

    Returns:
        Dictionary with an empty sessions list and note.
    """
    return {"sessions": [], "note": "Conversations are held client-side."}


# Declared after the named routes above, so they never shadow them. Both
# shapes exist because `/lha/uploads` and `/lha/uploads/x` are separate paths
# to FastAPI, and wiring one leaves the other unanswered.
@app.api_route("/lha/{area}", methods=["GET", "POST", "PUT", "DELETE", "PATCH"])
def report_lha_area_unavailable(area: str) -> Any:
    return _build_lha_unavailable_response(area)


@app.api_route(
    "/lha/{area}/{rest:path}", methods=["GET", "POST", "PUT", "DELETE", "PATCH"]
)
def report_lha_subpath_unavailable(area: str, rest: str) -> Any:
    del rest
    return _build_lha_unavailable_response(area)


@app.api_route("/feedback", methods=["GET", "POST"])
def report_feedback_unavailable() -> Any:
    return _build_lha_unavailable_response("feedback")


# --------------------------------------------------------------------------- #
# The front end. Everything below is registered last, on purpose: FastAPI
# matches routes in registration order, and the catch-all at the end matches
# every path there is. Declared any earlier it would shadow /api/*.
# --------------------------------------------------------------------------- #

# First path segments the catch-all must not answer with the HTML shell. Ours,
# so a miss is a genuine 404:
_OURS_404 = frozenset({"api", "healthz"})
# Data prefixes the front end calls. All four are served for real further up --
# `/a2a` and the agent card are proxied, `/lha/*` and `/feedback` answer above --
# and are listed here anyway: this set is a backstop, and its value is that it
# holds whether or not a route exists. Answering a data request with the HTML
# shell is the failure being prevented -- 200 plus a `<!doctype html>` reads to
# `fetch` as success -- and the way that happens is somebody adding or moving a
# route without noticing the catch-all below. It still answers the gaps the
# routes above leave: bare `/lha`, `/feedback/<anything>`, any other
# `/.well-known/*`.
_NOT_IMPLEMENTED_501 = frozenset({"lha", "a2a", ".well-known", "feedback"})

if BUNDLE_AVAILABLE:
    # Hashed filenames, so they are immutable and worth a real static handler.
    # Vite emits them as absolute /assets/... because `base` is "/".
    app.mount(
        "/assets",
        StaticFiles(directory=os.path.join(STATIC_V2_DIR, "assets")),
        name="assets_v2",
    )

    @app.get("/v2")
    @app.get("/v2/{sub_path:path}")
    async def redirect_v2_path(
        request: Request, sub_path: str = ""
    ) -> RedirectResponse:
        """Permanently redirects /v2 paths to root-relative paths.

        Uses HTTP 308 so request method and body are preserved across the redirect.

        Args:
            request: Incoming HTTP request.
            sub_path: Trailing path segments to preserve.

        Returns:
            RedirectResponse with HTTP 308 status code.
        """
        query = request.url.query
        return RedirectResponse(
            f"/{sub_path}" + (f"?{query}" if query else ""), status_code=308
        )

    @app.get("/{spa_path:path}")
    async def serve_spa(spa_path: str) -> Response:
        """Serves static assets or falls back to the SPA HTML shell.

        Routes belonging to the API or unsupported integrations return 404 or 501
        to prevent HTML fallback responses on data requests.

        Args:
            spa_path: Requested path within the single-page application.

        Returns:
            FileResponse serving the static file, or the shell (`_serve_shell`).

        Raises:
            HTTPException: 404 for missing API routes; 501 for unimplemented endpoints.
        """
        head = spa_path.split("/", 1)[0]
        if head in _OURS_404:
            raise HTTPException(status_code=404, detail="Not Found")
        if head in _NOT_IMPLEMENTED_501:
            # The contract the front end is written against: it short-circuits
            # on a 501 and would retry against anything else. A2A's routes and
            # the real /lha/contexts land as explicit routes above this one.
            raise HTTPException(
                status_code=501,
                detail=f"/{head} is not available in AQuA yet.",
            )
        candidate = os.path.normpath(os.path.join(STATIC_V2_DIR, spa_path))
        if (
            spa_path
            and os.path.commonpath([candidate, STATIC_V2_DIR]) == STATIC_V2_DIR
            and os.path.isfile(candidate)
            and candidate != os.path.normpath(V2_INDEX)
        ):
            return FileResponse(candidate)
        return _serve_shell()


# Chat and feedback, which a viewer refuses even on GET: their routes act
# through the environment's engine or bucket, never the host's backend.
_VIEWER_REFUSED_PREFIXES = frozenset({"a2a", ".well-known", "lha", "feedback"})


def build_read_only_dashboard_app(backend: Any) -> ASGIApp:
    """Returns the dashboard served read-only over a backend a host provides.

    For a host showing finished investigations, such as an evaluation over
    sensitive data, a demo or a shared snapshot. Every `/api/*` route reads
    from `backend` while the returned app handles the request; `app` itself
    keeps reading from the environment's backend, so both can be served from
    one process. The returned app, at the root or mounted under a prefix,
    answers:

    1. 405, with `Allow: GET, HEAD`, to any method but GET and HEAD, and
       closes every websocket with 1008;
    2. 501 to the chat and feedback paths (`/a2a`, `/.well-known`, `/lha`,
       `/feedback`), on which the front end stops retrying;
    3. anything else as `app` answers GET, without the body for HEAD. The
       shell carries `VIEWER_META_TAG` at the top of its head, which marks it
       so a front end with viewer mode keeps its storage in memory and hides
       chat and write controls; a shell with no head to mark is refused with
       500.

    Every response carries `Cache-Control: no-store`.

    Args:
        backend: What the `/api/*` routes run command routes on: any object
            with an async `post_command(path, payload)` that returns the
            route's decoded JSON answer, as the agent clients have. The viewer
            only sends it the commands behind GET routes, but does not filter
            them further; a backend that holds data it must not show refuses
            those commands itself.

    Returns:
        An ASGI app, for example for `uvicorn.run`.

    Raises:
        TypeError: If `backend` is None, which would leave `app` reading from
            the environment's backend.
    """
    if backend is None:
        raise TypeError(
            "build_read_only_dashboard_app needs a backend to read from."
        )

    async def serve_viewer(scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] == "lifespan":
            await app(scope, receive, send)
            return
        if scope["type"] != "http":
            await WebSocketClose(code=1008)(scope, receive, send)
            return
        head_only = scope["method"] == "HEAD"

        async def send_no_store(message: Message) -> None:
            if message["type"] == "http.response.start":
                MutableHeaders(scope=message)["cache-control"] = "no-store"
            elif head_only and message["type"] == "http.response.body":
                message = {**message, "body": b""}
            await send(message)

        # Under a mount, `path` still carries the mount's prefix.
        path = scope["path"]
        root_path = scope.get("root_path", "")
        if root_path and path.startswith(root_path):
            path = path[len(root_path) :]
        segment = path.lstrip("/").split("/", 1)[0]
        if scope["method"] not in ("GET", "HEAD"):
            refusal: Response | None = JSONResponse(
                {"error": "This dashboard is read-only."},
                status_code=405,
                headers={"allow": "GET, HEAD"},
            )
        elif segment in _VIEWER_REFUSED_PREFIXES:
            refusal = JSONResponse(
                {
                    "error": f"/{segment} is not available in a read-only dashboard."
                },
                status_code=501,
            )
        else:
            refusal = None
        if refusal is not None:
            await refusal(scope, receive, send_no_store)
            return
        # `app` routes GET only; a HEAD is served as one, and its body dropped.
        if head_only:
            scope = {**scope, "method": "GET"}
        token = _viewer_backend.set(backend)
        try:
            await app(scope, receive, send_no_store)
        finally:
            _viewer_backend.reset(token)

    return serve_viewer


def main() -> None:
    import uvicorn

    port = int(os.getenv("PORT", "8080"))
    uvicorn.run(app, host="0.0.0.0", port=port)  # noqa: S104 - direct runs mirror the container CMD's all-interfaces bind


if __name__ == "__main__":
    main()
