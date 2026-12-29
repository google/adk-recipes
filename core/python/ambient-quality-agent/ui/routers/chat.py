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

"""A2A chat proxy, SSE relay, and `/api/chats*` conversation routes."""

from __future__ import annotations

import asyncio
import json
import logging
import os
import posixpath
import urllib.parse
from collections.abc import AsyncIterator
from typing import Any

import httpx
import task_reader
from ambient_quality_shared.agent_client import resolve_a2a_base_url
from ambient_quality_shared.protocol import CHAT_A2A_APP
from ambient_quality_shared.ui_schemas import (
    ChatContextsResponse,
    ChatContextTasksResponse,
    ChatTitleUpdateRequest,
    ChatTitleUpdateResponse,
    DeleteChatContextResponse,
    ErrorResponse,
    LhaUnavailableResponse,
)
from fastapi import APIRouter, Request, Response
from fastapi.responses import JSONResponse, StreamingResponse

from routers.runtime import (
    NOT_DEPLOYED,
    UiRuntime,
    build_json_error,
    build_request_body_openapi,
    format_error,
    read_jobs_bucket,
    replace_control_characters,
    sanitize_log_field,
)

logger = logging.getLogger(__name__)
_GET_TASK_REPAIR_TIMEOUT_SECONDS = 10.0

AGENT_CARD_SUFFIX = "/.well-known/agent-card.json"

_UNREADABLE_ANSWER = "AQuA returned an answer that cannot be read."
_RELAYED_MESSAGE_MAX_CHARS = 500
_LOGGED_BODY_MAX_CHARS = 500
_LOGGED_CONTENT_TYPE_MAX_CHARS = 128

_STREAMING_METHODS = frozenset(
    {
        "message/stream",
        "SendStreamingMessage",
        "tasks/resubscribe",
        "TaskSubscription",
    }
)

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

_LHA_ABSENT = {
    "state": "AQuA has no workspace state; the dashboard reads /api/config.",
    "workspace": "AQuA watches one deployed agent, so there is no workspace tree.",
    "uploads": "AQuA ingests telemetry from the observed agent, not uploads.",
    "feedback": "Feedback is filed as an issue in google/adk-recipes.",
}

# The dashboard caps a name at 80 UTF-16 code units, so this limit only rejects
# requests from other callers.
_CONTEXT_TITLE_MAX_LENGTH = 200


def carries_json(response: Any) -> bool:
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


def is_streaming_send(body: bytes) -> bool:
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


def is_final_frame(result: dict[str, Any]) -> bool:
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


def build_sse_frame(rpc_id: Any, result: Any, key: str = "result") -> bytes:
    """Encodes a JSON-RPC payload as one Server-Sent Events data frame.

    Args:
        rpc_id: JSON-RPC request identifier.
        result: Result or error object to embed.
        key: Envelope key (`"result"` or `"error"`).

    Returns:
        Encoded SSE frame bytes ending with a blank line.
    """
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


def _log_failed_stream_answer(
    status_code: int, content_type: str | None, body: bytes, *, relayed: bool
) -> None:
    """Logs an upstream stream answer that the browser gets as an error frame.

    The body can echo the user's message, so the WARNING line carries only the
    status, the content type, the length and whether the upstream message was
    relayed; the text of an answer that is not relayed is written at DEBUG.

    Args:
        status_code: HTTP status of the upstream answer.
        content_type: `Content-Type` header of the upstream answer.
        body: Raw response bytes from the upstream server.
        relayed: Whether the browser gets the message of the upstream error.
    """
    logger.warning(
        "Failed A2A stream answer: status=%d content_type=%s body_bytes=%d "
        "upstream_error=%s",
        status_code,
        sanitize_log_field(
            (content_type or "")[:_LOGGED_CONTENT_TYPE_MAX_CHARS]
        ),
        len(body),
        "relayed" if relayed else "replaced",
    )
    if not relayed and logger.isEnabledFor(logging.DEBUG):
        # One character takes at most four bytes, so this slice holds every
        # character the line keeps.
        text = body[: _LOGGED_BODY_MAX_CHARS * 4].decode(errors="replace")
        logger.debug(
            "Failed A2A stream answer body: %s",
            replace_control_characters(text[:_LOGGED_BODY_MAX_CHARS]),
        )


def _parse_error_body(body: bytes) -> tuple[bool, dict[str, Any] | None]:
    """Reads the `error` object of an upstream body.

    Args:
        body: Raw response bytes from the upstream server.

    Returns:
        Whether the body is JSON, and its `error` object when it has one.
    """
    try:
        payload = json.loads(body.decode(errors="replace"))
    except (ValueError, RecursionError):
        return False, None
    error = payload.get("error") if isinstance(payload, dict) else None
    return True, error if isinstance(error, dict) else None


def _extract_relayed_code(
    error: dict[str, Any] | None, fallback_code: int
) -> int:
    """Extracts the code the browser gets from an upstream `error` object.

    The dashboard recognizes "too large" by the number 413, so that code is
    relayed only for an answer with HTTP 413, where it is the fallback.

    Args:
        error: The `error` object of the upstream body, if it has one.
        fallback_code: Code to send when the upstream code cannot be used.

    Returns:
        The upstream code when it is an integer other than 413, else the
        fallback.
    """
    code = error.get("code") if error is not None else None
    if not isinstance(code, int) or isinstance(code, bool) or code == 413:
        return fallback_code
    return code


def _extract_relayed_message(error: dict[str, Any] | None) -> str | None:
    """Extracts the message the browser gets from an upstream `error` object.

    Only the code and the message of the object are relayed: any other key
    (`data`, `details`) can hold a traceback or an internal URL.

    Args:
        error: The `error` object of the upstream body, if it has one.

    Returns:
        The message without surrounding space, cut to the relayed length, or
        None when the object has no message text.
    """
    message = error.get("message") if error is not None else None
    if not isinstance(message, str) or not message.strip():
        return None
    return message.strip()[:_RELAYED_MESSAGE_MAX_CHARS]


def convert_failed_answer_to_error_frame(
    status_code: int, content_type: str | None, body: bytes, rpc_id: Any
) -> bytes:
    """Converts a non-200 upstream answer into an SSE error frame.

    A structured error names the reason (a quota, a missing permission), so
    its code and message are relayed. Any other body can hold a traceback or
    an internal URL and is replaced by a fixed sentence. So is every 413
    answer: the dashboard recognizes "too large" by the status in that
    sentence.

    Args:
        status_code: HTTP status of the upstream answer.
        content_type: `Content-Type` header of the upstream answer.
        body: Raw response bytes from the upstream server.
        rpc_id: JSON-RPC request identifier.

    Returns:
        Formatted SSE error frame bytes.
    """
    error = None if status_code == 413 else _parse_error_body(body)[1]
    message = _extract_relayed_message(error)
    _log_failed_stream_answer(
        status_code, content_type, body, relayed=message is not None
    )
    return build_sse_frame(
        rpc_id,
        {
            "code": _extract_relayed_code(error, status_code),
            "message": message or f"AQuA returned HTTP {status_code}.",
        },
        key="error",
    )


def unframed_body_to_error_frame(
    body: bytes, rpc_id: Any, *, content_type: str | None = None
) -> bytes:
    """Converts an unframed upstream response body into an SSE error frame.

    The code and the message of an `error` object are relayed. An empty body
    or one that is not JSON is what the placeholder image answers, so it reads
    as not deployed. Any other JSON body is an answer of a serving AQuA that
    the relay cannot use.

    Args:
        body: Raw response bytes from the upstream server.
        rpc_id: JSON-RPC request identifier.
        content_type: `Content-Type` header of the upstream answer.

    Returns:
        Formatted SSE error frame bytes.
    """
    is_json, error = _parse_error_body(body)
    message = _extract_relayed_message(error)
    if message is None:
        if body.strip():
            _log_failed_stream_answer(200, content_type, body, relayed=False)
        message = _UNREADABLE_ANSWER if is_json else NOT_DEPLOYED
    return build_sse_frame(
        rpc_id,
        {"code": _extract_relayed_code(error, -32603), "message": message},
        key="error",
    )


def rewrite_card_to_same_origin(
    content: bytes, base: str, *, root_path: str = ""
) -> bytes:
    """Rewrites absolute upstream URLs in an agent card to same-origin proxy paths.

    Matches origin and path boundaries cleanly (so `http://host:8080` cannot
    prefix-match `http://host:80801`), falls back to keeping `/a2a/...` paths
    when an engine advertises an alternate origin (logging a warning), and
    prepends `root_path` when mounted under a prefix.

    Args:
        content: Raw agent card JSON bytes.
        base: Upstream base URL prefix to strip.
        root_path: Optional ASGI mount prefix (e.g. `"/dash"`).

    Returns:
        Modified agent card JSON bytes with relative proxy endpoints.
    """
    try:
        card = json.loads(content)
    except ValueError:
        return content

    parsed_base = urllib.parse.urlsplit(base.rstrip("/"))
    base_origin = (parsed_base.scheme.lower(), parsed_base.netloc.lower())
    base_path = parsed_base.path.rstrip("/")
    mount_prefix = root_path.rstrip("/")

    def rewrite(url: object) -> object:
        """Converts an upstream agent card endpoint URL into a same-origin path.

        Args:
            url: Raw URL value from an agent card field.

        Returns:
            Same-origin proxy path for matching or `/a2a/` URLs, else `url`.
        """
        if not isinstance(url, str):
            return url
        parsed = urllib.parse.urlsplit(url)
        if not parsed.scheme and not parsed.netloc:
            rel = url if url.startswith("/") else f"/{url}"
            return f"{mount_prefix}{rel}" if mount_prefix else rel
        origin = (parsed.scheme.lower(), parsed.netloc.lower())
        path = parsed.path or "/"
        if origin == base_origin and (
            not base_path
            or path == base_path
            or path.startswith(f"{base_path}/")
        ):
            rel = path[len(base_path) :] or "/"
            if not rel.startswith("/"):
                rel = f"/{rel}"
            return f"{mount_prefix}{rel}" if mount_prefix else rel
        a2a_idx = path.find("/a2a/")
        if a2a_idx >= 0:
            rel = path[a2a_idx:]
            logger.warning(
                "Agent card URL origin differs from configured upstream base; "
                "rewriting path %s to same-origin proxy.",
                rel,
            )
            return f"{mount_prefix}{rel}" if mount_prefix else rel
        return url

    if "url" in card:
        card["url"] = rewrite(card["url"])
    for key in ("supportedInterfaces", "additionalInterfaces"):
        for interface in card.get(key) or []:
            if isinstance(interface, dict) and "url" in interface:
                interface["url"] = rewrite(interface["url"])
    return json.dumps(card).encode()


async def _fetch_task_artifact_frames(
    runtime: UiRuntime,
    url: str,
    headers: dict[str, str],
    task_id: str,
    context_id: str | None,
    rpc_id: Any,
) -> list[bytes]:
    """Fetches a completed task to synthesize missing artifact frames.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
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
        "method": "GetTask",
        "params": {"id": task_id},
    }
    try:
        response = await asyncio.wait_for(
            runtime.forward(
                "POST",
                url,
                headers=headers,
                content=json.dumps(request).encode(),
            ),
            timeout=_GET_TASK_REPAIR_TIMEOUT_SECONDS,
        )
        result = (response.json() or {}).get("result") or {}
    except Exception:
        return []
    task = result.get("task") if "task" in result else result
    if not isinstance(task, dict):
        return []
    return [
        build_sse_frame(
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


async def stream_a2a(
    runtime: UiRuntime,
    url: str,
    headers: dict[str, str],
    body: bytes,
) -> AsyncIterator[bytes]:
    """Relays upstream SSE frames, synthesizing missing artifact updates if dropped.

    1. Streams frames incrementally from upstream without buffering.
    2. Translates non-200 responses and unframed error bodies into SSE error frames.
    3. Forwards intermediate frames, tracking task identifiers and holding the final frame.
    4. If no artifact updates were streamed before completion, fetches the task to
       reconstruct and emit the missing artifact frames.
    5. Yields the withheld final terminal frame to close the turn.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        url: Upstream endpoint URL.
        headers: Request headers.
        body: Request body bytes.

    Yields:
        SSE data frame bytes.
    """
    saw_artifact = False
    final_frame: bytes | None = None
    task_id = context_id = rpc_id = None

    def _encode_event(payload_text: str) -> bytes:
        """Encodes one event payload as an SSE frame.

        Args:
            payload_text: Event payload, possibly spanning several lines.

        Returns:
            The frame bytes, one `data:` line per payload line.
        """
        lines = payload_text.split("\n")
        return ("".join(f"data: {part}\n" for part in lines) + "\n").encode()

    def _resolve_event_frame(payload_text: str) -> bytes | None:
        """Records what one upstream event says and picks the frame to relay.

        Args:
            payload_text: Event payload from the upstream stream.

        Returns:
            The frame to relay, or None for the final frame, which is held
            back until the stream ends.
        """
        nonlocal saw_artifact, final_frame, task_id, context_id, rpc_id
        try:
            parsed = json.loads(payload_text) or {}
        except ValueError:
            return _encode_event(payload_text)
        if not isinstance(parsed, dict) or "error" in parsed:
            return _encode_event(payload_text)
        result = parsed.get("result") or {}
        rpc_id = parsed.get("id", rpc_id)
        if isinstance(result, dict):
            task = result.get("task") if "task" in result else result
            if isinstance(task, dict) and task.get("id"):
                task_id = task_id or task.get("id")
                context_id = context_id or task.get("contextId")
            if (
                "artifactUpdate" in result
                or result.get("kind") == "artifact-update"
            ):
                saw_artifact = True
            if is_final_frame(result):
                final_frame = _encode_event(payload_text)
                return None
        return _encode_event(payload_text)

    data_lines: list[str] = []
    try:
        async with runtime.create_streaming_client() as http:
            async with http.stream(
                "POST", url, headers=headers, content=body
            ) as upstream:
                if upstream.status_code != 200:
                    yield convert_failed_answer_to_error_frame(
                        upstream.status_code,
                        upstream.headers.get("content-type"),
                        await upstream.aread(),
                        _extract_request_id(body),
                    )
                    return
                if not _is_event_stream(upstream.headers.get("content-type")):
                    yield unframed_body_to_error_frame(
                        await upstream.aread(),
                        _extract_request_id(body),
                        content_type=upstream.headers.get("content-type"),
                    )
                    return
                async for raw_line in upstream.aiter_lines():
                    line = raw_line.rstrip("\r")
                    if line == "":
                        if data_lines:
                            out = _resolve_event_frame("\n".join(data_lines))
                            data_lines.clear()
                            if out is not None:
                                yield out
                        continue
                    if line.startswith(":"):
                        yield f"{line}\n\n".encode()
                        continue
                    if line.startswith("data:"):
                        if data_lines:
                            buffered = "\n".join(data_lines)
                            try:
                                json.loads(buffered)
                            except ValueError:
                                pass
                            else:
                                out = _resolve_event_frame(buffered)
                                data_lines.clear()
                                if out is not None:
                                    yield out
                        value = line[len("data:") :]
                        if value.startswith(" "):
                            value = value[1:]
                        data_lines.append(value)
                if data_lines:
                    out = _resolve_event_frame("\n".join(data_lines))
                    data_lines.clear()
                    if out is not None:
                        yield out
    except (httpx.HTTPError, OSError, RuntimeError) as exc:
        yield build_sse_frame(
            _extract_request_id(body),
            {"code": -32603, "message": format_error(exc)},
            key="error",
        )
        return

    if not saw_artifact and task_id:
        for repaired in await _fetch_task_artifact_frames(
            runtime, url, headers, task_id, context_id, rpc_id
        ):
            yield repaired
    if final_frame:
        yield final_frame


def build_lha_unavailable_response(area: str) -> JSONResponse:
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


def _is_cloudsql_storage() -> bool:
    """Checks whether the deployment stores AQuA's state in Cloud SQL.

    On Cloud SQL the chats are rows in the agent's database, so the dashboard
    reaches them through the agent's `/lha/contexts` API rather than the jobs
    bucket.

    Returns:
        True when `AQA_STORAGE_BACKEND` is ``cloudsql``.
    """
    return os.getenv("AQA_STORAGE_BACKEND", "").strip().lower() == "cloudsql"


def _resolve_local_adk_base_url() -> str:
    """Resolves the local ADK/mock base URL when running without an engine or bucket.

    Returns:
        Normalized ``AGENT_ADK_BASE_URL`` when ``AQA_STORAGE_BACKEND=cloudsql``,
        ``AQA_BACKEND=adk``, or no engine is configured, otherwise ``""``.
    """
    base = os.getenv("AGENT_ADK_BASE_URL", "").strip().rstrip("/")
    if not base:
        return ""
    if _is_cloudsql_storage():
        return base
    backend = os.getenv("AQA_BACKEND", "").strip().lower()
    if backend == "adk":
        return base
    if (
        os.getenv("AGENT_ENGINE_RESOURCE_ID", "").strip()
        or os.getenv("AGENT_ENGINE_URL", "").strip()
    ):
        return ""
    return base


def _resolve_contexts_upstream(runtime: UiRuntime) -> tuple[str, bool]:
    """Resolves where `/lha/contexts*` requests go, and whether they need auth.

    On Cloud SQL the upstream is the A2A upstream, so a deployed Agent Runtime
    (with an ADC bearer token) and a local ADK server (without one) both work.
    Otherwise only a local ADK or mock server serves the contexts.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Tuple of `(base_url, needs_auth)`; `base_url` is ``""`` when no
        upstream is available.
    """
    if _is_cloudsql_storage():
        try:
            base, needs_auth = resolve_a2a_base_url(
                runtime.create_default_backend_client()
            )
        except RuntimeError:
            return "", False
        return base.rstrip("/"), needs_auth
    return _resolve_local_adk_base_url(), False


async def _proxy_local_contexts(
    runtime: UiRuntime,
    method: str,
    subpath: str = "",
    *,
    payload: dict[str, Any] | None = None,
    fallback_body: dict[str, Any] | None = None,
) -> Any:
    """Proxies a context operation to the agent API, local ADK, or mock server.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        method: HTTP method (`GET`, `PUT`, or `DELETE`).
        subpath: Subpath under `/lha/contexts` (e.g. ``/{id}/tasks``).
        payload: Optional JSON body dictionary.
        fallback_body: Additional fields merged into 502 error payloads.

    Returns:
        Upstream Response, or an HTTP 501/502 JSONResponse.
    """
    base, needs_auth = _resolve_contexts_upstream(runtime)
    if not base:
        return build_lha_unavailable_response("contexts")
    url = f"{base}/lha/contexts{subpath}"
    content = json.dumps(payload).encode() if payload is not None else None
    headers = {"content-type": "application/json"}
    if needs_auth:
        try:
            token = await asyncio.to_thread(runtime.get_adc_token)
        except Exception as exc:
            logger.warning(
                "Failed to acquire ADC bearer token for contexts proxy",
                exc_info=exc,
            )
            return JSONResponse(
                {
                    **(fallback_body or {}),
                    "error": "Couldn't authenticate to AQuA.",
                },
                status_code=502,
            )
        headers["authorization"] = f"Bearer {token}"
    try:
        upstream = await runtime.forward(
            method,
            url,
            headers=headers,
            content=content,
        )
    except Exception as exc:
        body: dict[str, Any] = {
            **(fallback_body or {}),
            "error": format_error(exc),
        }
        return JSONResponse(body, status_code=502)
    try:
        parsed = json.loads(upstream.content) if upstream.content else {}
    except (ValueError, UnicodeDecodeError):
        body = {
            **(fallback_body or {}),
            "error": _UNREADABLE_ANSWER,
        }
        return JSONResponse(body, status_code=502)
    return JSONResponse(parsed, status_code=upstream.status_code)


def _quote_context_id(context_id: str) -> str:
    """Encodes a context id as exactly one segment of an upstream URL path.

    The id arrives percent-decoded, so it can hold `?` or `#`, or be `..`,
    which `httpx` would resolve against the path before sending.

    Args:
        context_id: Conversation context identifier from the request path.

    Returns:
        The id with every reserved character, and the dots of a dot-only
        id, percent-encoded.
    """
    quoted = urllib.parse.quote(context_id, safe="")
    return quoted.replace(".", "%2E") if set(context_id) <= {"."} else quoted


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
        raise ValueError("The name of a chat cannot be empty.")
    title = title.strip()
    if len(title) > _CONTEXT_TITLE_MAX_LENGTH:
        raise ValueError(
            "The name of a chat is longer than "
            f"{_CONTEXT_TITLE_MAX_LENGTH} characters."
        )
    return title


async def _list_contexts(runtime: UiRuntime) -> Any:
    """Lists conversations stored in Cloud SQL, Cloud Storage, or the local backend.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Dictionary mapping "contexts" to conversation summaries, or error response.
    """
    bucket = read_jobs_bucket()
    if _is_cloudsql_storage() or not bucket:
        return await _proxy_local_contexts(
            runtime, "GET", fallback_body={"contexts": []}
        )
    try:
        contexts = await task_reader.list_contexts(bucket)
    except Exception as exc:
        return JSONResponse(
            {"contexts": [], "error": format_error(exc)},
            status_code=502,
        )
    return {"contexts": contexts}


async def _list_context_tasks(runtime: UiRuntime, context_id: str) -> Any:
    """Retrieves task transcripts for a conversation context, oldest first.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        context_id: Conversation context identifier.

    Returns:
        Dictionary mapping "tasks" to task records, or an error response.
    """
    bucket = read_jobs_bucket()
    if _is_cloudsql_storage() or not bucket:
        return await _proxy_local_contexts(
            runtime,
            "GET",
            f"/{_quote_context_id(context_id)}/tasks",
            fallback_body={"tasks": []},
        )
    try:
        tasks = await task_reader.list_context_tasks(bucket, context_id)
    except Exception as exc:
        return JSONResponse(
            {"tasks": [], "error": format_error(exc)},
            status_code=502,
        )
    return {"tasks": tasks}


async def _delete_context(runtime: UiRuntime, context_id: str) -> Any:
    """Deletes a conversation context's task blobs and saved name.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        context_id: Conversation context identifier.

    Returns:
        Dictionary with count of deleted task blobs, or a 501/502 JSONResponse.
    """
    bucket = read_jobs_bucket()
    if _is_cloudsql_storage() or not bucket:
        return await _proxy_local_contexts(
            runtime, "DELETE", f"/{_quote_context_id(context_id)}"
        )
    try:
        deleted = await task_reader.delete_context(bucket, context_id)
    except Exception as exc:
        return build_json_error(502, format_error(exc))
    return {"deleted": deleted}


async def _save_context_title(
    runtime: UiRuntime, context_id: str, request: Request
) -> Any:
    """Saves the user-assigned name for a conversation context.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        context_id: Conversation context identifier.
        request: Incoming HTTP request with JSON body containing `title`.

    Returns:
        Dictionary with the saved title, or a 400/501/502 JSONResponse.
    """
    bucket = "" if _is_cloudsql_storage() else read_jobs_bucket()
    upstream_base = "" if bucket else _resolve_contexts_upstream(runtime)[0]
    if not bucket and not upstream_base:
        return build_lha_unavailable_response("contexts")
    try:
        body = await request.json()
    except ValueError:
        return build_json_error(400, "Expected a JSON body.")
    try:
        title = _extract_context_title(body)
    except ValueError as exc:
        return build_json_error(400, str(exc))
    if not bucket:
        return await _proxy_local_contexts(
            runtime,
            "PUT",
            f"/{_quote_context_id(context_id)}/title",
            payload={"title": title},
        )
    try:
        await task_reader.save_context_title(bucket, context_id, title)
    except Exception as exc:
        return build_json_error(502, format_error(exc))
    return {"title": title}


def resolve_safe_a2a_subpath(raw_path: str) -> str | None:
    """Validates and normalizes a subpath destined for `{base}/a2a/{path}`.

    Rejects traversal segments, backslashes, query/fragment delimiters, control
    characters, and encoded variants so requests cannot escape `/a2a/`.

    Args:
        raw_path: Raw or percent-encoded subpath after `/a2a/`.

    Returns:
        Normalized subpath string safe to append under `/a2a/`, or None if
        rejected.
    """
    if not raw_path:
        return None
    candidate = raw_path
    for _ in range(4):
        if (
            candidate.startswith(("/", "\\"))
            or candidate.endswith(("/", "\\"))
            or any(ch in candidate for ch in ("\\", "?", "#"))
            or any(ord(ch) < 32 or ord(ch) == 127 for ch in candidate)
        ):
            return None
        segments = candidate.split("/")
        if any(seg in ("", ".", "..") for seg in segments):
            return None
        decoded = urllib.parse.unquote(candidate)
        if decoded == candidate:
            break
        candidate = decoded
    else:
        return None
    normalized = posixpath.normpath(f"/a2a/{candidate}")
    if normalized != f"/a2a/{candidate}" or not normalized.startswith("/a2a/"):
        return None
    return candidate


def build_chat_router(runtime: UiRuntime) -> APIRouter:
    """Builds the FastAPI router for A2A chat proxy, `/api/chats*`, and `/lha/*`.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Configured `APIRouter` for chat and LHA compatibility routes.
    """
    router = APIRouter(tags=["chat"])

    def _resolve_a2a_upstream() -> tuple[str, bool]:
        """Resolves the upstream A2A base URL and bearer auth requirement.

        Returns:
            Tuple of `(base_url, needs_auth)`.
        """
        return resolve_a2a_base_url(runtime.create_default_backend_client())

    async def _proxy_a2a_request(path: str, request: Request) -> Any:
        """Forwards an A2A agent card or JSON-RPC call upstream.

        Args:
            path: Target subpath under `/a2a/`.
            request: Incoming HTTP request.

        Returns:
            Proxied `Response` or `StreamingResponse`.
        """
        safe_path = resolve_safe_a2a_subpath(path)
        raw_scope_path = request.scope.get("raw_path")
        if isinstance(raw_scope_path, bytes) and raw_scope_path.startswith(
            b"/a2a/"
        ):
            raw_subpath = raw_scope_path[len(b"/a2a/") :].decode(
                "latin-1", errors="strict"
            )
            if resolve_safe_a2a_subpath(raw_subpath) is None:
                safe_path = None
        if safe_path is None:
            return build_json_error(404, "Not Found")

        try:
            base, needs_auth = _resolve_a2a_upstream()
        except RuntimeError as exc:
            return build_json_error(503, str(exc))

        headers = {
            "content-type": request.headers.get(
                "content-type", "application/json"
            )
        }
        if needs_auth:
            try:
                token = await asyncio.to_thread(runtime.get_adc_token)
            except Exception as exc:
                logger.warning(
                    "Failed to acquire ADC bearer token for A2A proxy",
                    exc_info=exc,
                )
                return build_json_error(502, "Couldn't authenticate to AQuA.")
            headers["authorization"] = f"Bearer {token}"

        url = f"{base}/a2a/{safe_path}"
        body = await request.body()
        if is_streaming_send(body):
            return StreamingResponse(
                stream_a2a(runtime, url, headers, body),
                media_type="text/event-stream",
                headers={
                    "cache-control": "no-cache",
                    "x-accel-buffering": "no",
                },
            )

        try:
            upstream = await runtime.forward(
                request.method, url, headers=headers, content=body or None
            )
        except Exception as exc:
            return build_json_error(502, format_error(exc))
        if upstream.status_code < 400:
            if not carries_json(upstream):
                return build_json_error(503, NOT_DEPLOYED)
            content = upstream.content
            if path.endswith(AGENT_CARD_SUFFIX) and upstream.status_code == 200:
                root_path = str(request.scope.get("root_path") or "")
                content = rewrite_card_to_same_origin(
                    content, base, root_path=root_path
                )
            else:
                try:
                    content = json.dumps(json.loads(content)).encode()
                except (ValueError, UnicodeDecodeError):
                    return build_json_error(503, NOT_DEPLOYED)
            return Response(
                content=content,
                status_code=upstream.status_code,
                media_type="application/json",
            )
        try:
            err_json = json.loads(upstream.content)
        except (ValueError, UnicodeDecodeError):
            return build_json_error(
                502,
                f"AQuA returned HTTP {upstream.status_code}.",
            )
        return JSONResponse(err_json, status_code=upstream.status_code)

    @router.get(AGENT_CARD_SUFFIX, include_in_schema=False)
    async def proxy_a2a_agent_card(request: Request) -> Any:
        """Proxies the A2A agent card at the well-known discovery path.

        Args:
            request: Incoming HTTP request.

        Returns:
            Response containing the rewritten agent card JSON.
        """
        return await _proxy_a2a_request(
            f"{CHAT_A2A_APP}{AGENT_CARD_SUFFIX}", request
        )

    @router.post("/a2a", include_in_schema=False)
    async def proxy_a2a_rpc(request: Request) -> Any:
        """Proxies the chat agent JSON-RPC endpoint.

        Args:
            request: Incoming HTTP request.

        Returns:
            Proxied JSON-RPC response or streaming SSE response.
        """
        return await _proxy_a2a_request(CHAT_A2A_APP, request)

    @router.get("/a2a/{path:path}", include_in_schema=False)
    async def proxy_a2a_get_request(path: str, request: Request) -> Any:
        """Forwards a GET A2A request (such as an agent card) upstream.

        Args:
            path: Target subpath under the A2A application route.
            request: Incoming HTTP request.

        Returns:
            Proxied Response.
        """
        return await _proxy_a2a_request(path, request)

    @router.post("/a2a/{path:path}", include_in_schema=False)
    async def proxy_a2a_post_request(path: str, request: Request) -> Any:
        """Forwards a POST A2A JSON-RPC request upstream.

        Args:
            path: Target subpath under the A2A application route.
            request: Incoming HTTP request.

        Returns:
            Proxied Response or StreamingResponse.
        """
        return await _proxy_a2a_request(path, request)

    # Canonical `/api/chats*` endpoints sharing handlers with `/lha/contexts*`.
    _contexts_responses: dict[int | str, dict[str, Any]] = {
        200: {"model": ChatContextsResponse},
        501: {"model": LhaUnavailableResponse},
        502: {"model": ChatContextsResponse},
    }
    _tasks_responses: dict[int | str, dict[str, Any]] = {
        200: {"model": ChatContextTasksResponse},
        501: {"model": LhaUnavailableResponse},
        502: {"model": ChatContextTasksResponse},
    }
    _delete_responses: dict[int | str, dict[str, Any]] = {
        200: {"model": DeleteChatContextResponse},
        501: {"model": LhaUnavailableResponse},
        502: {"model": ErrorResponse},
    }
    _title_responses: dict[int | str, dict[str, Any]] = {
        200: {"model": ChatTitleUpdateResponse},
        400: {"model": ErrorResponse},
        501: {"model": LhaUnavailableResponse},
        502: {"model": ErrorResponse},
    }

    @router.get("/api/chats", responses=_contexts_responses)
    async def list_chats() -> Any:
        """Lists chat conversation contexts ordered newest first.

        Returns:
            Dictionary mapping "contexts" to summaries, or an error response.
        """
        return await _list_contexts(runtime)

    @router.get("/api/chats/{context_id}/tasks", responses=_tasks_responses)
    async def list_chat_tasks(context_id: str) -> Any:
        """Retrieves task transcripts for one chat context, oldest first.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Dictionary mapping "tasks" to task records, or an error response.
        """
        return await _list_context_tasks(runtime, context_id)

    @router.delete("/api/chats/{context_id}", responses=_delete_responses)
    async def delete_chat(context_id: str) -> Any:
        """Deletes a chat conversation's task blobs and saved name.

        Args:
            context_id: Identifier of the conversation context to delete.

        Returns:
            Dictionary with count of deleted task blobs, or a 501/502 response.
        """
        return await _delete_context(runtime, context_id)

    @router.put(
        "/api/chats/{context_id}/title",
        responses=_title_responses,
        openapi_extra=build_request_body_openapi(ChatTitleUpdateRequest),
    )
    async def save_chat_title(context_id: str, request: Request) -> Any:
        """Saves a user-chosen name for a chat conversation.

        Args:
            context_id: Conversation context identifier.
            request: Incoming HTTP request with JSON body containing `title`.

        Returns:
            Dictionary with the saved title, or a 400/501/502 response.
        """
        return await _save_context_title(runtime, context_id, request)

    # Alias `/lha/contexts*` routes sharing the `/api/chats*` handlers (hidden from OpenAPI).
    @router.get("/lha/contexts", include_in_schema=False)
    @router.get("/lha/contexts/", include_in_schema=False)
    async def list_lha_contexts() -> Any:
        """Lists chat conversation contexts via the `/lha/contexts` alias.

        Returns:
            Dictionary mapping "contexts" to summaries, or an error response.
        """
        return await _list_contexts(runtime)

    @router.get("/lha/contexts/{context_id}/tasks", include_in_schema=False)
    async def list_lha_context_tasks(context_id: str) -> Any:
        """Retrieves task transcripts via the `/lha/contexts` alias.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Dictionary mapping "tasks" to task records, or an error response.
        """
        return await _list_context_tasks(runtime, context_id)

    @router.delete("/lha/contexts/{context_id}", include_in_schema=False)
    async def delete_lha_context(context_id: str) -> Any:
        """Deletes a conversation context via the `/lha/contexts` alias.

        Args:
            context_id: Conversation context identifier.

        Returns:
            Dictionary with count of deleted task blobs, or a 501/502 response.
        """
        return await _delete_context(runtime, context_id)

    @router.put("/lha/contexts/{context_id}/title", include_in_schema=False)
    async def save_lha_context_title(context_id: str, request: Request) -> Any:
        """Saves a conversation's name via the `/lha/contexts` alias.

        Args:
            context_id: Conversation context identifier.
            request: Incoming HTTP request with JSON body containing `title`.

        Returns:
            Dictionary with the saved title, or a 400/501/502 response.
        """
        return await _save_context_title(runtime, context_id, request)

    @router.api_route(
        "/lha/sessions",
        methods=["GET", "POST", "PUT", "DELETE", "PATCH"],
        include_in_schema=False,
    )
    @router.api_route(
        "/lha/sessions/",
        methods=["GET", "POST", "PUT", "DELETE", "PATCH"],
        include_in_schema=False,
    )
    def list_lha_sessions() -> Any:
        """Returns an empty session list for client-managed sessions.

        Returns:
            Dictionary with an empty sessions list and note.
        """
        return {"sessions": [], "note": "Chats are kept in the browser."}

    # Declared after `/lha/contexts*` and `/lha/sessions` so they never shadow
    # those routes.
    @router.api_route(
        "/lha/{area}",
        methods=["GET", "POST", "PUT", "DELETE", "PATCH"],
        include_in_schema=False,
    )
    @router.api_route(
        "/lha/{area}/{rest:path}",
        methods=["GET", "POST", "PUT", "DELETE", "PATCH"],
        include_in_schema=False,
    )
    def report_lha_area_unavailable(area: str, rest: str = "") -> Any:
        """Reports an unsupported `/lha/{area}` route or subpath with HTTP 501.

        Args:
            area: Unimplemented LHA area name.
            rest: Remaining path segments, if any.

        Returns:
            HTTP 501 JSONResponse describing why the area is unavailable.
        """
        del rest
        return build_lha_unavailable_response(area)

    @router.api_route(
        "/feedback",
        methods=["GET", "POST"],
        include_in_schema=False,
    )
    def report_feedback_unavailable() -> Any:
        """Reports the unsupported `/feedback` route with HTTP 501.

        Returns:
            HTTP 501 JSONResponse directing feedback to GitHub issues.
        """
        return build_lha_unavailable_response("feedback")

    return router
