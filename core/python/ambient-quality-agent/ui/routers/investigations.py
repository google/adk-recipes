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

"""Investigation lifecycle, trajectory bundle, and attachment routes."""

from __future__ import annotations

import base64
import logging
import re
from typing import Any

import attachment_reader
from ambient_quality_shared.protocol import (
    ATTACHMENT_NOT_FOUND,
    ATTACHMENT_TOO_LARGE,
    INVESTIGATION_TRAJECTORIES_LIST_ROUTE,
    INVESTIGATIONS_CANCEL_ROUTE,
    INVESTIGATIONS_GET_ROUTE,
    INVESTIGATIONS_LIST_ROUTE,
    INVESTIGATIONS_SCHEDULE_ROUTE,
    TRAJECTORY_ATTACHMENT_ROUTE,
    TRAJECTORY_BUNDLE_ROUTE,
    AgentKeyArgs,
    CancelInvestigationArgs,
    GetInvestigationArgs,
    GetTrajectoryAttachmentArgs,
    GetTrajectoryBundleArgs,
    ListInvestigationsArgs,
    ListInvestigationTrajectoriesArgs,
)
from ambient_quality_shared.ui_schemas import (
    CancelInvestigationResponse,
    ErrorResponse,
    InvestigationDetailResponse,
    InvestigationsListResponse,
    InvestigationTrajectoriesResponse,
    StartInvestigationResponse,
    TrajectoryBundleResponse,
)
from fastapi import APIRouter, Query, Request, Response
from fastapi.responses import JSONResponse, StreamingResponse

from routers.runtime import (
    UiRuntime,
    add_selected_agent,
    build_json_error,
    extract_window_args,
    format_error,
    parse_count,
    read_jobs_bucket,
)

logger = logging.getLogger(__name__)

_INLINE_EXTENSIONS: dict[str, str] = {
    "image/png": "png",
    "image/jpeg": "jpg",
    "image/gif": "gif",
    "image/webp": "webp",
}
"""Attachments the dashboard may render inline, mapped to filename extensions.

Every other media type is sent as a download of `application/octet-stream` with
`.bin`, preventing active content (HTML, SVG, scripts) from executing in the
dashboard origin.
"""

_SHA256_RE = re.compile(r"[0-9a-f]{64}")

_ATTACHMENT_ERROR_HEADERS = {
    "x-content-type-options": "nosniff",
    "content-security-policy": "default-src 'none'; sandbox",
    "cache-control": "no-store",
}


def build_attachment_headers(attachment: dict[str, Any]) -> dict[str, str]:
    """Builds the response headers of one served attachment.

    Args:
        attachment: The manifest entry the engine returned, with `sha256` and
            `media_type`.

    Returns:
        Response headers setting inline vs download disposition, `nosniff`, a
        sandboxing CSP, and private caching.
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


def build_attachment_error(status_code: int, message: str) -> Response:
    """Builds an error response for the attachment route.

    Carries `nosniff`, a sandboxing CSP, and a fixed message so raw backend
    exceptions (which may name buckets, objects, or principals) are logged
    instead of returned.

    Args:
        status_code: HTTP status code.
        message: Fixed client-facing error message.

    Returns:
        JSONResponse with `{"error": message}` and security headers.
    """
    return JSONResponse(
        {"error": message},
        status_code=status_code,
        headers=_ATTACHMENT_ERROR_HEADERS,
    )


def build_investigations_router(runtime: UiRuntime) -> APIRouter:
    """Builds the FastAPI router for investigation and trajectory endpoints.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Configured `APIRouter` for investigation, trajectory, and attachment routes.
    """
    router = APIRouter(tags=["investigations"])

    # `:path` handles ATIF trajectory IDs containing `/` segments after
    # percent-decoding. This must remain the only route under `/trajectories/`.
    @router.get(
        "/api/investigations/{investigation_id}/trajectories/{trajectory_id:path}",
        responses={200: {"model": TrajectoryBundleResponse}},
    )
    async def get_trajectory_bundle(
        investigation_id: str,
        trajectory_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Retrieves the trajectory bundle of one trajectory an investigation sampled.

        Args:
            investigation_id: Investigation identifier.
            trajectory_id: Trajectory identifier (may contain slashes).
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the trajectory bundle or an error message.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                TRAJECTORY_BUNDLE_ROUTE,
                add_selected_agent(
                    GetTrajectoryBundleArgs(
                        trajectory_id=trajectory_id,
                        investigation_id=investigation_id,
                        # The trajectory page shows the findings beside
                        # the transcript, so it asks for them in one call.
                        include_findings=True,
                    ),
                    request,
                ),
            )
        except Exception as exc:
            return {"error": format_error(exc)}
        if not result:
            return {
                "error": (
                    f"No trajectory with ID {trajectory_id} exists in this "
                    "investigation."
                )
            }
        if result.get("error"):
            return {"error": result["error"]}
        return result

    @router.get(
        "/api/investigations/{investigation_id}/attachments/{sha256}",
        response_class=Response,
        responses={
            200: {
                "content": {
                    "application/octet-stream": {
                        "schema": {"type": "string", "format": "binary"}
                    }
                }
            },
            400: {"model": ErrorResponse},
            404: {"model": ErrorResponse},
            413: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
    )
    async def get_trajectory_attachment(
        investigation_id: str,
        sha256: str,
        request: Request,
        trajectory_id: str | None = Query(default=None),
        location: str | None = Query(default=None),
        agent_key: str | None = Query(default=None),
    ) -> Response:
        """Serves one attachment of one trajectory, by its digest.

        1. Asks the engine for the manifest entry, which is returned only when
           `sha256` belongs to the requested trajectory and agent.
        2. With a jobs bucket (outside viewer mode), streams the object from
           Cloud Storage; otherwise decodes the inline base64 bytes from the
           engine reply.

        Args:
            investigation_id: Investigation identifier.
            sha256: Lowercase hexadecimal SHA-256 digest of the attachment.
            request: Incoming HTTP request.
            trajectory_id: Required trajectory identifier query parameter.
            location: Optional ATIF manifest location disambiguator.
            agent_key: Optional observed agent key selector.

        Returns:
            Binary response (inline for safe image types, attachment download
            otherwise) or a sandboxed JSON error response.
        """
        del trajectory_id, location, agent_key
        resolved_trajectory_id = request.query_params.get("trajectory_id") or ""
        if not resolved_trajectory_id:
            return build_attachment_error(
                400, "The ID of the trajectory is required."
            )
        if not _SHA256_RE.fullmatch(sha256):
            return build_attachment_error(404, "No such attachment.")
        bucket = (
            ""
            if runtime.get_viewer_backend() is not None
            else read_jobs_bucket()
        )
        args = GetTrajectoryAttachmentArgs(
            trajectory_id=resolved_trajectory_id,
            sha256=sha256,
            investigation_id=investigation_id,
        )
        if loc := request.query_params.get("location"):
            args["location"] = loc
        if not bucket:
            args["include_bytes"] = True
        try:
            result = await runtime.get_backend_client().post_command(
                TRAJECTORY_ATTACHMENT_ROUTE, add_selected_agent(args, request)
            )
        except Exception as exc:
            logger.warning("attachment command failed: %s", format_error(exc))
            return build_attachment_error(502, "Couldn't reach AQuA.")
        result = result or {}
        attachment = result.get("attachment")
        if not isinstance(attachment, dict):
            if result.get(ATTACHMENT_NOT_FOUND):
                return build_attachment_error(404, "No such attachment.")
            if result.get(ATTACHMENT_TOO_LARGE):
                return build_attachment_error(
                    413,
                    "The attachment is too large to serve without the jobs bucket.",
                )
            logger.warning(
                "attachment command answered: %s", result.get("error")
            )
            return build_attachment_error(
                502, "AQuA couldn't read the attachment."
            )
        if attachment.get("sha256") != sha256:
            return build_attachment_error(
                502, "AQuA returned another attachment."
            )
        headers = build_attachment_headers(attachment)
        if bucket:
            uri = str(attachment.get("uri") or "")
            if not attachment_reader.is_copy_name(uri, sha256):
                return build_attachment_error(404, "No such attachment.")
            try:
                chunks = await attachment_reader.stream_attachment(bucket, uri)
            except attachment_reader.AttachmentMissingError:
                return build_attachment_error(
                    404, "The attachment's copy is gone."
                )
            except Exception as exc:
                logger.warning(
                    "streaming an attachment failed: %s", format_error(exc)
                )
                return build_attachment_error(
                    502, "Couldn't read the attachment."
                )
            return StreamingResponse(chunks, headers=headers)
        encoded = attachment.get("data_base64")
        try:
            if not isinstance(encoded, str):
                raise ValueError("no bytes")
            data = base64.b64decode(encoded, validate=True)
        except ValueError:
            return build_attachment_error(
                502, "AQuA returned no readable bytes."
            )
        return Response(content=data, headers=headers)

    @router.get(
        "/api/investigations",
        responses={200: {"model": InvestigationsListResponse}},
    )
    async def list_investigations(
        request: Request,
        agent_key: str | None = Query(default=None),
        windowStart: str | None = Query(default=None),
        windowEnd: str | None = Query(default=None),
        status: str | None = Query(default=None),
        pageSize: str | None = Query(default=None),
        pageToken: str | None = Query(default=None),
        page: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Lists one page of investigations matching the optional filters.

        Forwards backend errors so storage read failures are not rendered as
        empty investigation history.

        Args:
            request: Incoming HTTP request containing optional window bounds.
            agent_key: Optional observed agent key selector.
            windowStart: Optional inclusive ISO 8601 window start bound.
            windowEnd: Optional inclusive ISO 8601 window end bound.
            status: Optional investigation statuses to keep, separated by
                commas.
            pageSize: Optional number of investigations per page.
            pageToken: Optional token of the page to read, from a previous
                response's ``next_page_token``.
            page: Optional 1-based page number, ignored with ``pageToken``.

        Returns:
            Dictionary containing the page of investigations, the count of all
            matching investigations and the next page's token when the agent
            reports them, and an optional error message.
        """
        del agent_key, windowStart, windowEnd, status, pageSize, pageToken, page
        params = request.query_params
        args = add_selected_agent(
            ListInvestigationsArgs(**extract_window_args(request)), request
        )
        if status_val := params.get("status"):
            args["status"] = status_val
        if page_size := parse_count(params.get("pageSize")):
            args["page_size"] = page_size
        if page_token := params.get("pageToken"):
            args["page_token"] = page_token
        if page_num := parse_count(params.get("page")):
            args["page"] = page_num
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATIONS_LIST_ROUTE, args or None
            )
        except Exception as exc:
            return {"investigations": [], "error": format_error(exc)}
        result = result or {}
        listed: dict[str, Any] = {
            "investigations": result.get("investigations") or []
        }
        # An agent that does not page its list reports neither key.
        for key in ("total", "next_page_token"):
            if key in result:
                listed[key] = result[key]
        if result.get("error"):
            listed["error"] = result["error"]
        return listed

    @router.get(
        "/api/trajectories",
        responses={200: {"model": InvestigationTrajectoriesResponse}},
    )
    async def list_investigation_trajectories(
        request: Request,
        agent_key: str | None = Query(default=None),
        investigationId: str | None = Query(default=None),
        outcome: str | None = Query(default=None),
        windowStart: str | None = Query(default=None),
        windowEnd: str | None = Query(default=None),
        pageToken: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Lists one page of the sampled trajectories, newest first.

        Forwards backend errors so a storage read failure is not rendered as
        an investigation without trajectories.

        Args:
            request: Incoming HTTP request containing the optional filters.
            agent_key: Optional observed agent key selector.
            investigationId: Optional investigation to list the trajectories
                of; without it the trajectories of every investigation.
            outcome: Optional outcome to keep ("not_ingested", "no_insight"
                or "in_an_insight").
            windowStart: Optional inclusive ISO 8601 window start bound.
            windowEnd: Optional inclusive ISO 8601 window end bound.
            pageToken: Optional token of the page to read, from a previous
                response's ``next_page_token``.

        Returns:
            Dictionary containing the page of trajectories, the count of all
            matching trajectories, the next page's token, and an optional
            error message.
        """
        del agent_key, investigationId, outcome, windowStart, windowEnd
        del pageToken
        params = request.query_params
        args = add_selected_agent(
            ListInvestigationTrajectoriesArgs(**extract_window_args(request)),
            request,
        )
        if investigation_id := params.get("investigationId"):
            args["investigation_id"] = investigation_id
        if outcome_val := params.get("outcome"):
            args["outcome"] = outcome_val
        if page_token := params.get("pageToken"):
            args["page_token"] = page_token
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATION_TRAJECTORIES_LIST_ROUTE, args or None
            )
        except Exception as exc:
            return {
                "investigation_trajectories": [],
                "error": format_error(exc),
            }
        result = result or {}
        listed: dict[str, Any] = {
            "investigation_trajectories": result.get(
                "investigation_trajectories"
            )
            or []
        }
        for key in ("total", "next_page_token"):
            if key in result:
                listed[key] = result[key]
        if result.get("error"):
            listed["error"] = result["error"]
        return listed

    @router.post(
        "/api/investigations",
        responses={
            200: {"model": StartInvestigationResponse},
            409: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
    )
    async def start_investigation(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> Any:
        """Starts an investigation.

        Schedules the execution job and returns the new investigation record or
        confirmation. Prioritizes error reporting over investigation IDs if job
        submission fails.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the scheduled investigation details or success
            confirmation, or an HTTP 409/502 JSON error response.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATIONS_SCHEDULE_ROUTE,
                add_selected_agent(AgentKeyArgs(), request) or None,
            )
        except Exception as exc:
            return build_json_error(502, format_error(exc))
        if result and result.get("error"):
            return build_json_error(409, result["error"])
        if result and result.get("investigation_id"):
            return {"investigation": result}
        return {"ok": True}

    @router.get(
        "/api/investigations/{investigation_id}",
        responses={200: {"model": InvestigationDetailResponse}},
    )
    async def get_investigation_record(
        investigation_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Retrieves an investigation record with full event history.

        Args:
            investigation_id: Identifier of the investigation.
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the investigation record or error message.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATIONS_GET_ROUTE,
                add_selected_agent(
                    GetInvestigationArgs(investigation_id=investigation_id),
                    request,
                ),
            )
        except Exception as exc:
            return {"error": format_error(exc)}
        if not result:
            return {
                "error": (
                    f"No investigation with ID {investigation_id} exists for "
                    "this agent."
                )
            }
        if result.get("error") and not result.get("investigation_id"):
            return {"error": result["error"]}
        return {"investigation": result}

    @router.post(
        "/api/investigations/{investigation_id}/cancel",
        responses={
            200: {"model": CancelInvestigationResponse},
            404: {"model": ErrorResponse},
            409: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
    )
    async def cancel_investigation(
        investigation_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> Any:
        """Cancels a scheduled, pending, or running investigation.

        Args:
            investigation_id: Identifier of the investigation to cancel.
            request: Incoming HTTP request, with the selected agent in its query.
            agent_key: Optional observed agent key selector.

        Returns:
            The cancelled investigation as `{"investigation": ...}`, or an error
            with 404 when not found, 409 when refused, and 502 when unreachable.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATIONS_CANCEL_ROUTE,
                add_selected_agent(
                    CancelInvestigationArgs(investigation_id=investigation_id),
                    request,
                ),
            )
        except Exception as exc:
            return build_json_error(502, format_error(exc))
        if not result:
            return build_json_error(
                502, "AQuA did not confirm the cancellation."
            )
        if result.get("error") and not result.get("investigation_id"):
            error_msg = str(result["error"])
            lower = error_msg.lower()
            status = (
                404
                if ("no investigation found" in lower or "not found" in lower)
                else 409
            )
            return build_json_error(status, error_msg)
        return {"investigation": result}

    return router
