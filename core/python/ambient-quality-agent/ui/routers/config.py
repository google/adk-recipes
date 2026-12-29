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

"""Schedule, telemetry, selector, source snapshot, goal, and memory routes."""

from __future__ import annotations

import re
from typing import Any

from ambient_quality_shared import grant_commands
from ambient_quality_shared.access_checks import is_refusing_check
from ambient_quality_shared.protocol import (
    AGENTS_APPLIED_ROUTE,
    AGENTS_ATTACH_ROUTE,
    AGENTS_LIST_ROUTE,
    GOAL_GET_ROUTE,
    GOAL_SET_ROUTE,
    GOAL_VERSIONS_ROUTE,
    MEMORIES_DELETE_ROUTE,
    MEMORIES_LIST_ROUTE,
    SOURCE_ROUTE,
    AgentKeyArgs,
    AttachAgentArgs,
    DeleteMemoryArgs,
    GetSourceSnapshotArgs,
    RecordAppliedArgs,
    SetGoalArgs,
)
from ambient_quality_shared.ui_schemas import (
    DeleteMemoryResponse,
    ErrorResponse,
    FieldsUpdateResponse,
    GoalResponse,
    GoalUpdateRequest,
    GoalUpdateResponse,
    GoalVersionsResponse,
    MemoriesResponse,
    ScheduleResponse,
    ScheduleUpdateRequest,
    SelectorCheckRequest,
    SelectorCheckResponse,
    SelectorUpdateRequest,
    SourceSnapshotResponse,
    TelemetryCheckRequest,
    TelemetryCheckResponse,
    TelemetryGrantsRequest,
    TelemetryGrantsResponse,
    TelemetryUpdateRequest,
)
from fastapi import APIRouter, Query, Request
from fastapi.responses import JSONResponse

from routers.runtime import (
    UNCONFIRMED_CHANGE,
    UiRuntime,
    add_selected_agent,
    build_json_error,
    build_request_body_openapi,
    format_error,
    parse_json_model,
    post_write_command,
    read_selected_agent,
)

SCHEDULE_FIELDS = ("investigation_schedule", "scheduled_trigger_enabled")
"""The attachment fields the schedule card changes."""

CHECKED_FIELDS = (
    "telemetry_dataset",
    "telemetry_table",
    "telemetry_payload_bucket",
)
"""Telemetry fields entered by the user: dataset, table, and payload bucket."""

TELEMETRY_FIELDS = (
    *CHECKED_FIELDS,
    "telemetry_location",
    "telemetry_ingestion_source",
)
"""Attachment fields the telemetry card changes."""

BINDING_FIELDS = frozenset({"resource", "role", "member"})
"""The keys of a grant recorded on an attachment."""

SELECTOR_FIELD = "investigation_selector_sql"

_SELECTOR_REFUSAL_RE = re.compile(
    rf"{SELECTOR_FIELD} is refused \([a-z_]+\): (?P<explanation>.+)", re.DOTALL
)
"""Matches the refusal `commands._render_selector_refusal` renders."""

_SELECTOR_MODE_REFUSAL = f"{SELECTOR_FIELD} needs quality_analysis_mode"
"""Starts the refusal `commands._validate_selector_mode` renders."""


def validate_table(fields: dict[str, Any]) -> str:
    """Checks that a telemetry change names the table to read.

    Args:
        fields: The telemetry fields of the change.

    Returns:
        The reason the change is refused, or an empty string if valid.
    """
    for name, label in (
        ("telemetry_dataset", "Dataset"),
        ("telemetry_table", "Table"),
    ):
        value = fields.get(name)
        if not isinstance(value, str) or not value.strip():
            return f"{label} is required."
    return ""


def find_refusal(checks: list[dict[str, Any]]) -> str:
    """Returns why a checked table cannot be saved, using `aqua attach`'s rule.

    Refuses a table when it does not exist, its columns match no source, or its
    `table` or `rows` check fails for a reason other than an empty table or a
    missing permission (`access_checks.is_refusing_check`).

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
        return str(
            mismatch.get("detail")
            or "The table's columns do not match any telemetry format AQuA reads."
        )
    if refusing:
        failed = refusing[0]
        target = failed.get("target") or failed.get("name")
        return f"AQuA couldn't read {target}: {failed.get('detail')}"
    return ""


async def _read_change(request: Request) -> dict[str, Any] | JSONResponse:
    """Reads the JSON body of a change to an attached agent.

    Args:
        request: Incoming HTTP request whose body names the agent in `agent_key`.

    Returns:
        The decoded body dictionary, or a 400 response describing what it lacks.
    """
    try:
        body = await request.json()
    except ValueError:
        return build_json_error(400, "Expected a JSON body.")
    if not isinstance(body, dict):
        return build_json_error(400, "Expected a JSON object.")
    agent_key = body.get("agent_key")
    if not isinstance(agent_key, str) or not agent_key.strip():
        return build_json_error(400, "The key of the agent is required.")
    return body


async def _read_selector_change(
    request: Request,
) -> dict[str, Any] | JSONResponse:
    """Reads the JSON body of a selector change.

    Args:
        request: Incoming HTTP request with `agent_key` and
            `investigation_selector_sql`.

    Returns:
        The body dictionary, or a 400 response saying what it lacks.
    """
    body = await _read_change(request)
    if not isinstance(body, JSONResponse) and not isinstance(
        body.get(SELECTOR_FIELD), str
    ):
        return build_json_error(400, "A selector is required.")
    return body


def _extract_given_fields(
    body: dict[str, Any], names: tuple[str, ...]
) -> dict[str, Any]:
    """Extracts the attachment fields a change gives a value for.

    A JSON `null` counts as not given: the published request schemas default
    every optional field to `null`, and the agent refuses `None` for each of
    these fields. An empty string is kept, because it clears a stored field.

    Args:
        body: The decoded body of the change.
        names: The fields the route may change.

    Returns:
        The fields of `names` that `body` holds with a value other than `None`.
    """
    return {f: body[f] for f in names if body.get(f) is not None}


async def _store_fields(
    runtime: UiRuntime, agent_key: str, fields: dict[str, Any]
) -> Any:
    """Stores fields on an attached agent through the attach route.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        agent_key: The attachment to change.
        fields: Settable fields to change, keyed by field name.

    Returns:
        The changes, whether they were stored and when; a 400 with the agent's
        message when it refuses; or a 502 when unreachable or empty.
    """
    result = await post_write_command(
        runtime,
        AGENTS_ATTACH_ROUTE,
        AttachAgentArgs(agent_key=agent_key, fields=fields, dry_run=False),
        empty_message=UNCONFIRMED_CHANGE,
    )
    if isinstance(result, JSONResponse):
        return result
    # Exclude engine-internal resource paths such as trigger_target or object.
    return {
        "written": bool(result.get("written")),
        "changes": result.get("changes") or [],
        "updated_at": result.get("updated_at"),
    }


async def _check_selector(
    runtime: UiRuntime, agent_key: str, sql: str
) -> dict[str, Any] | JSONResponse:
    """Asks the agent whether it may store a selector, without storing it.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.
        agent_key: The attachment to check against.
        sql: The selector SQL expression to check.

    Returns:
        `{refusal, changes}`, or a 400/502 JSONResponse on failure.
    """
    try:
        plan = await runtime.get_backend_client().post_command(
            AGENTS_ATTACH_ROUTE,
            AttachAgentArgs(
                agent_key=agent_key,
                fields={SELECTOR_FIELD: sql},
                dry_run=True,
                check_access=True,
            ),
        )
    except Exception as exc:
        return build_json_error(502, format_error(exc))
    if not plan:
        return build_json_error(502, "AQuA returned no result of the check.")
    if error := plan.get("error"):
        if refused := _SELECTOR_REFUSAL_RE.search(error):
            return {"refusal": refused["explanation"], "changes": []}
        if _SELECTOR_MODE_REFUSAL in error:
            return {"refusal": error, "changes": []}
        return build_json_error(400, error)
    checks = (plan.get("access") or {}).get("checks") or []
    return {
        "refusal": find_refusal(checks),
        "changes": plan.get("changes") or [],
    }


def build_config_router(runtime: UiRuntime) -> APIRouter:
    """Builds the FastAPI router for schedule, telemetry, selector, source, goal, and memory routes.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Configured `APIRouter` for configuration and document endpoints.
    """
    router = APIRouter(tags=["config"])

    @router.get(
        "/api/schedule",
        responses={200: {"model": ScheduleResponse}},
    )
    async def get_schedule(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Fetches the schedule of the selected agent.

        Args:
            request: Incoming HTTP request, with optional `agent_key` query.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary with availability and schedule fields, or an error.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                AGENTS_LIST_ROUTE
            )
        except Exception as exc:
            return {"error": format_error(exc)}
        if not result:
            return {"error": "AQuA returned no list of agents."}
        if result.get("error"):
            return {"available": False, "reason": result["error"]}
        agents = result.get("agents") or []
        selected_key = read_selected_agent(request)
        if selected_key:
            selected = next(
                (a for a in agents if a.get("agent_key") == selected_key), None
            )
            if selected is None:
                return {
                    "error": f"No agent with the key {selected_key} is attached."
                }
        else:
            selected = next((a for a in agents if a.get("watched")), None)
        if selected is None:
            return {
                "available": False,
                "reason": (
                    "No agent is attached. Attach one with "
                    "agents-cli aqua attach."
                ),
            }
        if selected.get("error"):
            return {
                "error": f"Couldn't read the settings of "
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
            "scheduled_trigger_enabled": selected.get(
                "scheduled_trigger_enabled"
            ),
            "observed_engine_id": observed_engine_id,
            "update_trigger_enabled": update_enabled,
            "updated_at": selected.get("updated_at"),
        }

    @router.put(
        "/api/schedule",
        responses={
            200: {"model": FieldsUpdateResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(ScheduleUpdateRequest),
    )
    async def save_schedule(request: Request) -> Any:
        """Changes the schedule of an attached agent.

        Args:
            request: Incoming HTTP request with JSON body holding `agent_key`
                and `investigation_schedule`, `scheduled_trigger_enabled`, or both.

        Returns:
            Stored changes or a 400/502 JSON error response.
        """
        body = await _read_change(request)
        if isinstance(body, JSONResponse):
            return body
        fields = _extract_given_fields(body, SCHEDULE_FIELDS)
        if not fields:
            return build_json_error(
                400,
                "Nothing to change: send a schedule or the schedule switch.",
            )
        return await _store_fields(runtime, body["agent_key"], fields)

    @router.post(
        "/api/telemetry/check",
        responses={
            200: {"model": TelemetryCheckResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(TelemetryCheckRequest),
    )
    async def check_telemetry(request: Request) -> Any:
        """Checks whether investigations of an agent can read a telemetry table.

        Args:
            request: Incoming HTTP request with `agent_key`, `telemetry_dataset`,
                `telemetry_table`, and optional `telemetry_payload_bucket`.

        Returns:
            Dry-run check results, inferred fields, grant commands, and refusal.
        """
        body = await _read_change(request)
        if isinstance(body, JSONResponse):
            return body
        fields = _extract_given_fields(body, CHECKED_FIELDS)
        if refusal := validate_table(fields):
            return build_json_error(400, refusal)
        plan = await post_write_command(
            runtime,
            AGENTS_ATTACH_ROUTE,
            AttachAgentArgs(
                agent_key=body["agent_key"],
                fields=fields,
                dry_run=True,
                check_access=True,
                fill_from_table=True,
            ),
            empty_message="AQuA returned no result of the check.",
        )
        if isinstance(plan, JSONResponse):
            return plan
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
            "refusal": find_refusal(checks),
        }

    @router.put(
        "/api/telemetry",
        responses={
            200: {"model": FieldsUpdateResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(TelemetryUpdateRequest),
    )
    async def save_telemetry(request: Request) -> Any:
        """Saves a telemetry table on an attached agent.

        Args:
            request: Incoming HTTP request with telemetry fields and `agent_key`.

        Returns:
            Stored changes or a 400/502 JSON error response.
        """
        body = await _read_change(request)
        if isinstance(body, JSONResponse):
            return body
        fields = _extract_given_fields(body, TELEMETRY_FIELDS)
        if refusal := validate_table(fields):
            return build_json_error(400, refusal)
        return await _store_fields(runtime, body["agent_key"], fields)

    @router.post(
        "/api/telemetry/grants",
        responses={
            200: {"model": TelemetryGrantsResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(TelemetryGrantsRequest),
    )
    async def record_telemetry_grants(request: Request) -> Any:
        """Records grants on an agent's attachment so `detach` revokes them.

        Args:
            request: Incoming HTTP request with `agent_key` and `granted` list.

        Returns:
            `{"recorded": N}` or a 400/502 JSON error response.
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
                and set(grant) == BINDING_FIELDS
                and all(isinstance(v, str) and v for v in grant.values())
                for grant in granted
            )
        ):
            return build_json_error(
                400, "Each grant must name a resource, a role and a member."
            )
        result = await post_write_command(
            runtime,
            AGENTS_APPLIED_ROUTE,
            RecordAppliedArgs(agent_key=body["agent_key"], granted=granted),
            empty_message="AQuA did not confirm the grants.",
        )
        if isinstance(result, JSONResponse):
            return result
        return {"recorded": len(granted)}

    @router.post(
        "/api/selector/check",
        responses={
            200: {"model": SelectorCheckResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(SelectorCheckRequest),
    )
    async def check_selector(request: Request) -> Any:
        """Checks whether an attached agent may store an investigation selector.

        Args:
            request: Incoming HTTP request with `agent_key` and
                `investigation_selector_sql`.

        Returns:
            `{refusal, changes}` or a 400/502 JSON error response.
        """
        body = await _read_selector_change(request)
        if isinstance(body, JSONResponse):
            return body
        return await _check_selector(
            runtime, body["agent_key"], body[SELECTOR_FIELD]
        )

    @router.put(
        "/api/selector",
        responses={
            200: {"model": FieldsUpdateResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(SelectorUpdateRequest),
    )
    async def save_selector(request: Request) -> Any:
        """Stores an investigation selector on an attached agent.

        Prechecks non-empty selectors before saving so stale clients cannot
        store a selector every investigation refuses.

        Args:
            request: Incoming HTTP request with `agent_key` and
                `investigation_selector_sql` (empty string to clear).

        Returns:
            Stored changes or a 400/502 JSON error response.
        """
        body = await _read_selector_change(request)
        if isinstance(body, JSONResponse):
            return body
        agent_key, sql = body["agent_key"], body[SELECTOR_FIELD]
        if sql:
            checked = await _check_selector(runtime, agent_key, sql)
            if isinstance(checked, JSONResponse):
                return checked
            if checked["refusal"]:
                return build_json_error(400, checked["refusal"])
        return await _store_fields(runtime, agent_key, {SELECTOR_FIELD: sql})

    @router.get(
        "/api/source",
        responses={200: {"model": SourceSnapshotResponse}},
    )
    async def get_source_snapshot(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Checks whether the observed agent's source code is available for citation.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary indicating source availability and status details.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                SOURCE_ROUTE,
                add_selected_agent(GetSourceSnapshotArgs(), request) or None,
            )
        except Exception as exc:
            return {"available": False, "reason": format_error(exc)}
        return result or {
            "available": False,
            "reason": "AQuA returned no source snapshot.",
        }

    @router.get(
        "/api/goal",
        responses={200: {"model": GoalResponse}},
    )
    async def get_goal(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Retrieves the active quality goal and version for the observed agent.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the goal text and active version or error details.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                GOAL_GET_ROUTE, add_selected_agent(AgentKeyArgs(), request)
            )
        except Exception as exc:
            return {
                "goal": None,
                "available": False,
                "reason": format_error(exc),
            }
        if not result:
            return {
                "goal": None,
                "available": False,
                "reason": "AQuA returned no goal.",
            }
        return result

    @router.put(
        "/api/goal",
        responses={
            200: {"model": GoalUpdateResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(GoalUpdateRequest),
    )
    async def save_goal(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> Any:
        """Updates the quality goal for the observed agent.

        Args:
            request: Incoming HTTP request with JSON body containing `goal`.
            agent_key: Optional observed agent key selector.

        Returns:
            JSON response with the updated goal or HTTP error.
        """
        del agent_key
        parsed, error_response = await parse_json_model(
            request, GoalUpdateRequest
        )
        if error_response is not None or parsed is None:
            return error_response
        return await post_write_command(
            runtime,
            GOAL_SET_ROUTE,
            add_selected_agent(SetGoalArgs(goal=parsed.goal), request),
            empty_message=UNCONFIRMED_CHANGE,
        )

    @router.get(
        "/api/goal/versions",
        responses={200: {"model": GoalVersionsResponse}},
    )
    async def get_goal_versions(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Lists every saved version of the goal, most recently active first.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the versions or error details.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                GOAL_VERSIONS_ROUTE, add_selected_agent(AgentKeyArgs(), request)
            )
        except Exception as exc:
            return {
                "versions": [],
                "available": False,
                "reason": format_error(exc),
            }
        if not result:
            return {
                "versions": [],
                "available": False,
                "reason": "AQuA returned no goal versions.",
            }
        return result

    @router.get(
        "/api/memories",
        responses={200: {"model": MemoriesResponse}},
    )
    async def list_memories(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Lists the memories the developer asked the chat to keep, newest first.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the memories or error details.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                MEMORIES_LIST_ROUTE, add_selected_agent(AgentKeyArgs(), request)
            )
        except Exception as exc:
            return {
                "memories": [],
                "available": False,
                "reason": format_error(exc),
            }
        if not result:
            return {
                "memories": [],
                "available": False,
                "reason": "AQuA returned no memories.",
            }
        return result

    @router.delete(
        "/api/memories/{memory_id}",
        responses={
            200: {"model": DeleteMemoryResponse},
            404: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
    )
    async def delete_memory(
        memory_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> Any:
        """Deletes a memory by identifier.

        Args:
            memory_id: Identifier of the memory to delete.
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            JSON response confirming deletion or HTTP error.
        """
        del agent_key
        return await post_write_command(
            runtime,
            MEMORIES_DELETE_ROUTE,
            add_selected_agent(DeleteMemoryArgs(memory_id=memory_id), request),
            empty_message=UNCONFIRMED_CHANGE,
            refusal_status=404,
        )

    return router
