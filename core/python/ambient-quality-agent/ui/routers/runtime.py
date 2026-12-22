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

"""Shared runtime bindings, error formatting, and query helpers for UI routers."""

from __future__ import annotations

import json
import logging
import os
import re
from typing import Any, TypeVar

import httpx
from ambient_quality_shared.protocol import AgentKeyArgs, WindowArgs
from ambient_quality_shared.ui_schemas import (
    ChatTitleUpdateRequest,
    GoalUpdateRequest,
    MergeInsightRequest,
    ScheduleUpdateRequest,
    SelectorCheckRequest,
    SelectorUpdateRequest,
    TelemetryCheckRequest,
    TelemetryGrantsRequest,
    TelemetryUpdateRequest,
)
from fastapi import Request
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ValidationError

_AgentArgsT = TypeVar("_AgentArgsT", bound=AgentKeyArgs)
_ModelT = TypeVar("_ModelT", bound=BaseModel)

logger = logging.getLogger(__name__)

NOT_DEPLOYED = (
    "AQuA is not serving its API yet. Its Agent Runtime is still running the "
    "placeholder image Terraform creates it with, or is rolling out a new "
    "revision; either takes several minutes. Try again shortly, and run "
    "agents-cli deploy if no deploy of AQuA has finished."
)
"""What a panel says when nothing behind the engine serves the routes.

Terraform creates the engine with a hello-world placeholder image, which
answers every command route with a body that is not JSON until `agents-cli
deploy` replaces it. The dashboard draws this amber rather than red by matching
its first sentence -- see `NOT_DEPLOYED_RE` in `ui/web/src/app/lib/failure.ts`.
"""

_CONTROL_CHARS_RE = re.compile(r"[\x00-\x1f\x7f-\x9f\u2028\u2029]")


def replace_control_characters(text: str) -> str:
    """Replaces control characters so untrusted text stays on one log line.

    Args:
        text: Text from outside the dashboard, such as an upstream body.

    Returns:
        The text with a space in place of every control character.
    """
    return _CONTROL_CHARS_RE.sub(" ", text)


def sanitize_log_field(value: str) -> str:
    """Sanitizes untrusted text for one field of a `key=value` log line.

    Args:
        value: Text from outside the dashboard, such as an upstream header.

    Returns:
        The text without control characters, with whitespace and `=`
        percent-encoded so it cannot add a field to the line.
    """
    cleaned = _CONTROL_CHARS_RE.sub("", value).strip().replace("=", "%3D")
    return re.sub(r"\s+", "%20", cleaned)


UNCONFIRMED_CHANGE = "AQuA did not confirm the change."
"""The 502 text of a write the backend answers with no content."""

REQUEST_BODY_MODELS: tuple[type[BaseModel], ...] = (
    ChatTitleUpdateRequest,
    GoalUpdateRequest,
    MergeInsightRequest,
    ScheduleUpdateRequest,
    SelectorCheckRequest,
    SelectorUpdateRequest,
    TelemetryCheckRequest,
    TelemetryGrantsRequest,
    TelemetryUpdateRequest,
)
"""Request schemas attached to mutation routes via OpenAPI metadata."""


class UiRuntime:
    """Late-binding adapter over an `app.py` module namespace.

    Each loaded copy of `ui/app.py` (including reloads and isolated viewer
    loads) binds its own `globals()` dictionary here so route handlers read
    that module's backend client, viewer context variable, and outbound HTTP
    hooks without importing `app` from `sys.modules`.
    """

    def __init__(self, namespace: dict[str, Any]) -> None:
        """Initializes the runtime binding for one `ui/app.py` module instance.

        Args:
            namespace: The `globals()` dictionary of the owning `ui/app.py`.
        """
        self._namespace = namespace

    def get_backend_client(self) -> Any:
        """Returns the backend client for the current request.

        Returns:
            The active viewer backend or the environment's default client.
        """
        return self._namespace["_get_backend_client"]()

    def create_default_backend_client(self) -> Any:
        """Returns the cached environment backend client.

        Returns:
            The default `AgentRuntimeClient` or `AdkHttpClient`.
        """
        return self._namespace["_create_default_backend_client"]()

    def get_viewer_backend(self) -> Any:
        """Returns the current viewer backend, or None outside viewer mode.

        Returns:
            Host-provided viewer backend or None.
        """
        return self._namespace["_viewer_backend"].get()

    async def forward(
        self,
        method: str,
        url: str,
        *,
        headers: dict[str, str],
        content: bytes | None,
    ) -> Any:
        """Executes a non-streaming outbound HTTP request via the app hook.

        Args:
            method: HTTP method name.
            url: Target upstream URL.
            headers: Outbound HTTP request headers.
            content: Optional raw request body bytes.

        Returns:
            Upstream HTTP response object.
        """
        return await self._namespace["_forward"](
            method, url, headers=headers, content=content
        )

    def create_streaming_client(self) -> Any:
        """Creates an async HTTP client for streaming upstream responses.

        Returns:
            Configured streaming `httpx.AsyncClient` instance.
        """
        return self._namespace["_create_streaming_client"]()

    def get_adc_token(self) -> str:
        """Retrieves an Application Default Credentials bearer token.

        Returns:
            Bearer token string.
        """
        return str(self._namespace["get_adc_token"]())


def extract_window_args(request: Request) -> WindowArgs:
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


def read_selected_agent(request: Request) -> str:
    """Reads the agent the dashboard has selected from the request query.

    Every command route takes the key in its body, so each `/api/*` route
    passes it through. Without one, the agent answers for its default agent.

    Args:
        request: Incoming HTTP request, with an optional `agent_key` parameter.

    Returns:
        The selected agent's key, or an empty string when none is selected.
    """
    return (request.query_params.get("agent_key") or "").strip()


def add_selected_agent(args: _AgentArgsT, request: Request) -> _AgentArgsT:
    """Adds the agent the dashboard has selected to a command's body.

    Args:
        args: The command's body.
        request: Incoming HTTP request, with an optional `agent_key` parameter.

    Returns:
        `args`, with `agent_key` set when the request selects an agent.
    """
    if agent_key := read_selected_agent(request):
        args["agent_key"] = agent_key
    return args


def encode_tri_state(value: str | None) -> str:
    """Converts a tri-state query parameter into the backend filter sentinel.

    Uses strings rather than booleans so that ``False`` is not discarded
    when forwarding routes strip falsy parameters.

    Duplicated by ``core.command_routes._encode_tri_state`` and
    ``tools.orchestrator.insight_tools._parse_tri_state``: each end of the
    sentinel contract carries its own copy. Change all three together.

    Args:
        value: The raw query parameter string, or ``None`` if omitted.

    Returns:
        ``"true"``, ``"false"``, or ``""`` for no preference.
    """
    if value in ("1", "true", "True"):
        return "true"
    if value in ("0", "false", "False"):
        return "false"
    return ""


def parse_count(value: str | None) -> int:
    """Parses a count parameter, returning 0 when absent, invalid or negative.

    Zero represents no preference in forwarding routes, allowing tools to
    apply default pagination limits.

    Args:
        value: Raw count query parameter string, or None.

    Returns:
        Parsed integer, or 0 if omitted, invalid or negative.
    """
    try:
        return max(0, int(value or 0))
    except ValueError:
        return 0


def is_not_deployed(exc: BaseException) -> bool:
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


def extract_rejection_detail(exc: BaseException) -> str:
    """Extracts the reason a command route gave for refusing a request.

    A route answers a request it refuses, such as one that selects an agent
    that is not attached, with a 400 and the reason as FastAPI's `detail`.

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


def build_json_error(status_code: int, message: str) -> JSONResponse:
    """Builds a standard `{"error": message}` JSON response.

    Args:
        status_code: HTTP status code.
        message: User-facing error text.

    Returns:
        JSONResponse with `{"error": message}` and `status_code`.
    """
    return JSONResponse({"error": message}, status_code=status_code)


async def post_write_command(
    runtime: UiRuntime,
    route: str,
    args: Any,
    *,
    empty_message: str,
    refusal_status: int = 400,
) -> dict[str, Any] | JSONResponse:
    """Posts a write command and maps each failure to an error response.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        route: Command route of the write.
        args: The command's body.
        empty_message: Error text of the 502 for an answer with no content.
        refusal_status: HTTP status for an answer that carries an `error`.

    Returns:
        The command's result, or a JSONResponse: 502 when the backend is
        unreachable or answers nothing, `refusal_status` when it refuses.
    """
    try:
        result = await runtime.get_backend_client().post_command(route, args)
    except Exception as exc:
        return build_json_error(502, format_error(exc))
    if not result or not isinstance(result, dict):
        return build_json_error(502, empty_message)
    if result.get("error"):
        return build_json_error(refusal_status, result["error"])
    return result


async def parse_json_model(
    request: Request, model: type[_ModelT]
) -> tuple[_ModelT | None, JSONResponse | None]:
    """Reads a JSON object body and validates it against `model`.

    Maps invalid JSON, non-object JSON, and Pydantic validation failures to the
    dashboard's standard HTTP 400 `{"error": ...}` envelope.

    Args:
        request: Incoming HTTP request.
        model: Pydantic model class describing the expected request body.

    Returns:
        Tuple `(parsed_model, None)` on success or `(None, error_response)` on
        validation failure.
    """
    try:
        body = await request.json()
    except ValueError:
        return None, build_json_error(400, "Expected a JSON body.")
    if not isinstance(body, dict):
        return None, build_json_error(400, "Expected a JSON object body.")
    try:
        return model.model_validate(body), None
    except ValidationError as exc:
        first = exc.errors()[0] if exc.errors() else None
        if first:
            loc = ".".join(str(part) for part in first.get("loc", ()))
            msg = str(first.get("msg") or "Invalid request body.")
            detail = f"{loc}: {msg}" if loc else msg
        else:
            detail = "Invalid request body."
        return None, build_json_error(400, detail)


def format_error(exc: BaseException) -> str:
    """Formats an exception into a sanitized user-facing error message.

    Logs full exception details server-side and avoids leaking internal URLs,
    project numbers, or Python exception class names to the browser.

    Args:
        exc: Exception caught during command execution.

    Returns:
        Descriptive single-line error message string.
    """
    if is_not_deployed(exc):
        return NOT_DEPLOYED
    if detail := extract_rejection_detail(exc):
        return detail
    logger.warning(
        "Upstream backend request failed: %s", type(exc).__name__, exc_info=exc
    )
    if isinstance(exc, httpx.TimeoutException):
        return "AQuA did not respond in time."
    if isinstance(exc, httpx.HTTPStatusError):
        status = getattr(exc.response, "status_code", None)
        if status is not None:
            return f"AQuA returned HTTP {status}."
        return "AQuA returned an HTTP error."
    if isinstance(exc, httpx.RequestError):
        return "Couldn't reach AQuA."
    return "The request to AQuA failed."


def read_jobs_bucket() -> str:
    """Reads the configured Cloud Storage jobs bucket name from the environment.

    Returns:
        Bucket name string, or empty string if unset.
    """
    return os.getenv("AQA_JOBS_GCS_BUCKET", "")


def build_request_body_openapi(
    model: type[BaseModel], *, required: bool = True
) -> dict[str, Any]:
    """Builds FastAPI `openapi_extra` metadata referencing a request model.

    Used on routes that parse raw JSON manually to return HTTP 400 rather than
    FastAPI's HTTP 422 while still publishing typed request bodies in OpenAPI.

    Args:
        model: Pydantic request model class registered in `REQUEST_BODY_MODELS`.
        required: Whether the JSON request body is required.

    Returns:
        `openapi_extra` dictionary containing a `requestBody` schema reference.
    """
    return {
        "requestBody": {
            "required": required,
            "content": {
                "application/json": {
                    "schema": {"$ref": f"#/components/schemas/{model.__name__}"}
                }
            },
        }
    }
