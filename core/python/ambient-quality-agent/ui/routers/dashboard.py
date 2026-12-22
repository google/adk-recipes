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

"""Overview, health, agent selector, and aggregate metrics routes."""

from __future__ import annotations

from typing import Any

from ambient_quality_shared.agent_key import AGENT_KEY_RE
from ambient_quality_shared.protocol import (
    AGENTS_LIST_ROUTE,
    CONFIG_ROUTE,
    HEALTH_ROUTE,
    INVESTIGATIONS_DAILY_ROUTE,
    INVESTIGATIONS_STATS_ROUTE,
    AgentKeyArgs,
    CounterArgs,
)
from ambient_quality_shared.ui_schemas import (
    AgentsResponse,
    AmbientHealthResponse,
    DailyTrendsResponse,
    EffectiveConfigResponse,
    LivenessResponse,
    StatsResponse,
)
from fastapi import APIRouter, Query, Request

from routers.runtime import (
    UiRuntime,
    add_selected_agent,
    extract_window_args,
    format_error,
)


def _extract_counter_args(request: Request) -> CounterArgs:
    """Reads the time window and the trigger class from the request query.

    Args:
        request: Incoming HTTP request.

    Returns:
        Mapping with the window bounds and `trigger` the request sets; an
        absent parameter is omitted so the tool applies its default.
    """
    args = CounterArgs(**extract_window_args(request))
    if trigger := request.query_params.get("trigger"):
        args["trigger"] = trigger
    return args


def extract_key_project(agent_key: Any) -> str | None:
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


def build_dashboard_router(runtime: UiRuntime) -> APIRouter:
    """Builds the FastAPI router for overview, health, agents, and stats routes.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Configured `APIRouter` for dashboard overview endpoints.
    """
    router = APIRouter(tags=["dashboard"])

    @router.get(
        "/api/config",
        responses={200: {"model": EffectiveConfigResponse}},
    )
    async def get_effective_config(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Fetches the effective runtime configuration and ongoing status.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the configuration object or an error message;
            `ambient` and `ongoing_investigations` when reported by the agent;
            `starter_selector`, the SQL the selector editor starts from, when
            the agent sends one; and `demo: true` when the agent serves
            generated data.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                CONFIG_ROUTE,
                add_selected_agent(AgentKeyArgs(), request) or None,
            )
        except Exception as exc:
            return {"error": format_error(exc)}
        config = (result or {}).get("config")
        if not isinstance(config, dict):
            return {"error": "AQuA returned no configuration."}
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

    @router.get(
        "/api/health",
        responses={200: {"model": AmbientHealthResponse}},
    )
    async def get_ambient_health(
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Fetches the ambient loop execution health verdict.

        Reports empty payloads as errors so the UI badge does not misinterpret
        missing verdicts as healthy operation.

        Args:
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.

        Returns:
            Dictionary containing the health verdict or an error message.
        """
        del agent_key
        try:
            result = await runtime.get_backend_client().post_command(
                HEALTH_ROUTE,
                add_selected_agent(AgentKeyArgs(), request) or None,
            )
        except Exception as exc:
            return {"error": format_error(exc)}
        if not result:
            return {"error": "AQuA returned no health status."}
        return result

    @router.get(
        "/api/agents",
        responses={200: {"model": AgentsResponse}},
    )
    async def list_agents() -> dict[str, Any]:
        """Lists the agents attached to AQuA, for the dashboard's agent selector.

        Returns:
            Dictionary with one entry per attached agent (its key, name, project
            and whether it is the default), and the key of the agent a request
            that selects none gets; or an error message.
        """
        try:
            result = await runtime.get_backend_client().post_command(
                AGENTS_LIST_ROUTE
            )
        except Exception as exc:
            return {"agents": [], "error": format_error(exc)}
        if not result:
            return {
                "agents": [],
                "error": "AQuA returned no list of agents.",
            }
        if result.get("error"):
            return {"agents": [], "error": result["error"]}
        agents = [
            {
                "agent_key": entry.get("agent_key"),
                "agent_name": entry.get("agent_name"),
                "project_id": extract_key_project(entry.get("agent_key")),
                "default": bool(entry.get("watched")),
                **({"error": entry["error"]} if entry.get("error") else {}),
            }
            for entry in result.get("agents") or []
            if entry.get("agent_key")
        ]
        default_key = next(
            (a["agent_key"] for a in agents if a["default"]), None
        )
        return {"agents": agents, "default_agent_key": default_key}

    @router.get(
        "/api/stats",
        responses={200: {"model": StatsResponse}},
    )
    async def get_investigation_stats(
        request: Request,
        agent_key: str | None = Query(default=None),
        windowStart: str | None = Query(default=None),
        windowEnd: str | None = Query(default=None),
        trigger: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Aggregates counter totals across investigations in the time window.

        Args:
            request: Incoming HTTP request with optional window boundaries.
            agent_key: Optional observed agent key selector.
            windowStart: Optional inclusive ISO 8601 window start bound.
            windowEnd: Optional inclusive ISO 8601 window end bound.
            trigger: Optional trigger class, ``ambient`` or ``non_ambient``;
                omitted, every investigation is totaled.

        Returns:
            Dictionary with aggregated stats, window metadata, or error details.
        """
        del agent_key, windowStart, windowEnd, trigger
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATIONS_STATS_ROUTE,
                add_selected_agent(_extract_counter_args(request), request)
                or None,
            )
        except Exception as exc:
            return {"stats": {}, "window": {}, "error": format_error(exc)}
        result = result or {}
        stats = result.get("stats") or {}
        window = result.get("window") or {}
        if result.get("error"):
            return {"stats": stats, "window": window, "error": result["error"]}
        return {"stats": stats, "window": window}

    @router.get(
        "/api/daily",
        responses={200: {"model": DailyTrendsResponse}},
    )
    async def get_daily_trends(
        request: Request,
        agent_key: str | None = Query(default=None),
        windowStart: str | None = Query(default=None),
        windowEnd: str | None = Query(default=None),
        trigger: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Retrieves daily aggregated metric trends for trend charts.

        Days without sweeps are omitted rather than zeroed, distinguishing
        inactivity from zero detected issues.

        Args:
            request: Incoming HTTP request containing optional window bounds.
            agent_key: Optional observed agent key selector.
            windowStart: Optional inclusive ISO 8601 window start bound.
            windowEnd: Optional inclusive ISO 8601 window end bound.
            trigger: Optional trigger class, ``ambient`` or ``non_ambient``;
                omitted, every investigation is counted.

        Returns:
            Dictionary containing the daily trend list or error details.
        """
        del agent_key, windowStart, windowEnd, trigger
        try:
            result = await runtime.get_backend_client().post_command(
                INVESTIGATIONS_DAILY_ROUTE,
                add_selected_agent(_extract_counter_args(request), request)
                or None,
            )
        except Exception as exc:
            return {"days": [], "deployments": [], "error": format_error(exc)}
        result = result or {}
        days = result.get("days") or []
        deployments = result.get("deployments") or []
        if result.get("error"):
            return {
                "days": days,
                "deployments": deployments,
                "error": result["error"],
            }
        return {"days": days, "deployments": deployments}

    @router.get(
        "/healthz",
        responses={200: {"model": LivenessResponse}},
    )
    async def get_liveness() -> dict[str, str]:
        """Returns a liveness signal for Cloud Run health checks.

        Returns:
            Dictionary confirming service liveness.
        """
        return {"status": "ok"}

    return router
