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

"""Insights list, detail, formatting, dismissal, and merge routes."""

from __future__ import annotations

from typing import Any

from ambient_quality_shared.protocol import (
    INSIGHTS_DISMISS_ROUTE,
    INSIGHTS_GET_ROUTE,
    INSIGHTS_LIST_ROUTE,
    INSIGHTS_MERGE_ROUTE,
    INSIGHTS_UNSEEN_ROUTE,
    CountUnseenInsightsArgs,
    DismissInsightArgs,
    GetInsightArgs,
    ListInsightsArgs,
    MergeInsightArgs,
)
from ambient_quality_shared.ui_schemas import (
    DismissInsightResponse,
    ErrorResponse,
    InsightDetailResponse,
    InsightsPageResponse,
    MergeInsightRequest,
    MergeInsightResponse,
    UnseenInsightsResponse,
)
from fastapi import APIRouter, Query, Request

from routers.runtime import (
    UNCONFIRMED_CHANGE,
    UiRuntime,
    add_selected_agent,
    build_json_error,
    build_request_body_openapi,
    encode_tri_state,
    extract_window_args,
    format_error,
    parse_count,
    parse_json_model,
    post_write_command,
)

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


def _extract_root_cause_context_ids(
    insight: dict[str, Any],
    occurrences: list[dict[str, Any]] | None,
    root_causes: list[dict[str, Any]] | None,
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


def _resolve_impact(insight: dict[str, Any]) -> int:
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


def _extract_console_urls(occurrence: dict[str, Any]) -> dict[str, str]:
    """Maps conversation trajectory IDs to their Cloud Trace console URLs.

    Returns a dictionary keyed by trajectory ID so caller-defined iteration
    order in `evidence_trajectory_ids` is preserved.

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


def _extract_sampling_signals(
    occurrence: dict[str, Any],
) -> dict[str, dict[str, Any]]:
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


def format_insight_for_v2(
    insight: dict[str, Any],
    occurrences: list[dict[str, Any]] | None = None,
    root_causes: list[dict[str, Any]] | None = None,
) -> dict[str, Any]:
    """Formats an insight record for the dashboard interface.

    1. Rounds the engine's `impact`, the figure it ranks insights by, to
       whole conversations (`_resolve_impact`).
    2. Extracts `diagnosis` from the most recent sighting's verification
       analysis.
    3. Computes `has_root_cause` to allow summary badges without full record
       fetches.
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


def format_occurrence_for_v2(occurrence: dict[str, Any]) -> dict[str, Any]:
    """Formats a sighting occurrence for the dashboard interface.

    1. Projects `trajectory_ids` to `evidence_trajectory_ids`.
    2. Maps `trajectory_count` to `trajectories_checked`.
    3. Populates Cloud Trace console links and the risk signals each
       trajectory was picked for, keyed by trajectory ID.
    4. Extracts `diagnosis` and `refined_label` from verification analyses
       without conflating autorater evaluations with human or agent diagnoses.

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
        view["diagnosis"] = _extract_verification_field(
            occurrence.get("analyses"), "explanation"
        )
    if not view.get("refined_label"):
        # A display name only: `Insight.label` stays the recurrence key for
        # later sweeps.
        view["refined_label"] = _extract_verification_field(
            occurrence.get("analyses"), "refined_label"
        )
    return view


def build_insights_router(runtime: UiRuntime) -> APIRouter:
    """Builds the FastAPI router for insight listing, detail, and triage routes.

    Args:
        runtime: Runtime binding to the owning `ui/app.py` module.

    Returns:
        Configured `APIRouter` for insight endpoints.
    """
    router = APIRouter(tags=["insights"])

    @router.get(
        "/api/insights",
        responses={200: {"model": InsightsPageResponse}},
    )
    async def list_insights(
        request: Request,
        agent_key: str | None = Query(default=None),
        windowStart: str | None = Query(default=None),
        windowEnd: str | None = Query(default=None),
        status: str | None = Query(default=None),
        investigationId: str | None = Query(default=None),
        hasRootCause: str | None = Query(default=None),
        pageToken: str | None = Query(default=None),
        page: str | None = Query(default=None),
        orderBy: str | None = Query(default=None),
        pageSize: str | None = Query(default=None),
        day: str | None = Query(default=None),
        q: str | None = Query(default=None),
        dailyDays: str | None = Query(default=None),
        dailyTrigger: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Lists grouped defect insights matching filter and pagination criteria.

        Args:
            request: Incoming HTTP request with optional query filters.
            agent_key: Optional observed agent key selector.
            windowStart: Optional inclusive ISO 8601 window start bound.
            windowEnd: Optional inclusive ISO 8601 window end bound.
            status: Optional lifecycle status filter (`NEW`, `RECURRING`, `RESOLVED`).
            investigationId: Optional investigation identifier filter.
            hasRootCause: Optional tri-state root-cause filter (`true`/`false`).
            pageToken: Optional opaque pagination token.
            page: Optional 1-based page number string.
            orderBy: Optional sort order (`recent` or `impact`).
            pageSize: Optional page size string.
            day: Optional UTC calendar day (`YYYY-MM-DD`).
            q: Optional case-insensitive text search over label or id prefix.
            dailyDays: Optional number of UTC days of per-day figures.
            dailyTrigger: Optional trigger class of the per-day figures,
                ``ambient`` or ``non_ambient``.

        Returns:
            Dictionary containing formatted insights, total count, affected
            conversation counts, next page token, and the totals of the
            per-day figures when they were asked for.
        """
        del (
            agent_key,
            windowStart,
            windowEnd,
            status,
            investigationId,
            hasRootCause,
            pageToken,
            page,
            orderBy,
            pageSize,
            day,
            q,
            dailyDays,
            dailyTrigger,
        )
        params = request.query_params
        args = add_selected_agent(
            ListInsightsArgs(**extract_window_args(request)), request
        )
        if status_val := params.get("status"):
            args["status"] = status_val
        if investigation_id := params.get("investigationId"):
            args["investigation_id"] = investigation_id
        if has_root_cause := encode_tri_state(params.get("hasRootCause")):
            args["has_root_cause"] = has_root_cause
        if page_token := params.get("pageToken"):
            args["page_token"] = page_token
        if page_num := parse_count(params.get("page")):
            args["page"] = page_num
        if order_by := params.get("orderBy"):
            args["order_by"] = order_by
        if page_size := parse_count(params.get("pageSize")):
            args["page_size"] = page_size
        if day_val := params.get("day"):
            args["day"] = day_val
        if query := (params.get("q") or "").strip():
            args["query"] = query
        if daily_days := parse_count(params.get("dailyDays")):
            args["daily_days"] = daily_days
        if daily_trigger := params.get("dailyTrigger"):
            args["daily_trigger"] = daily_trigger
        try:
            result = await runtime.get_backend_client().post_command(
                INSIGHTS_LIST_ROUTE, args
            )
        except Exception as exc:
            return {"insights": [], "error": format_error(exc)}
        if not result:
            return {
                "insights": [],
                "error": "AQuA returned no insights.",
            }
        if result.get("error"):
            return {"insights": [], "error": result["error"]}
        return {
            "insights": [
                format_insight_for_v2(i) for i in result.get("insights") or []
            ],
            "total": result.get("total", 0),
            # Passed through as the route aggregated it, over the whole filtered
            # set, so the header does not double-count conversations across pages.
            "conversations": result.get("conversations"),
            "next_page_token": result.get("next_page_token"),
            "daily_totals": result.get("daily_totals"),
        }

    @router.get(
        "/api/unseen-insights",
        responses={200: {"model": UnseenInsightsResponse}},
    )
    async def count_unseen_insights(
        request: Request,
        agent_key: str | None = Query(default=None),
        pairs: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Counts the insights an earlier investigation saw and a later one did not.

        Args:
            request: Incoming HTTP request containing the pairs.
            agent_key: Optional observed agent key selector.
            pairs: Comma-separated pairs, each an investigation ID and the ID
                of the investigation it is compared with, joined by a colon
                (``later:earlier``).

        Returns:
            Dictionary with ``unseen_insights``, the count of each counted
            pair by its investigation ID, and an optional error message. A
            pair the backend does not count has no entry.
        """
        del agent_key, pairs
        wanted = [
            pair.split(":")
            for pair in (request.query_params.get("pairs") or "").split(",")
            if pair.count(":") == 1 and all(pair.split(":"))
        ]
        if not wanted:
            return {"unseen_insights": {}}
        args = add_selected_agent(
            CountUnseenInsightsArgs(pairs=wanted), request
        )
        try:
            result = await runtime.get_backend_client().post_command(
                INSIGHTS_UNSEEN_ROUTE, args
            )
        except Exception as exc:
            return {"unseen_insights": {}, "error": format_error(exc)}
        result = result or {}
        counted: dict[str, Any] = {
            "unseen_insights": result.get("unseen_insights") or {}
        }
        if result.get("error"):
            counted["error"] = result["error"]
        return counted

    @router.get(
        "/api/insights/{insight_id}",
        responses={200: {"model": InsightDetailResponse}},
    )
    async def get_insight_detail(
        insight_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
        investigationId: str | None = Query(default=None),
        pageToken: str | None = Query(default=None),
        includeTraces: str | None = Query(default=None),
        dailyDays: str | None = Query(default=None),
        dailyTrigger: str | None = Query(default=None),
    ) -> dict[str, Any]:
        """Retrieves detailed insight information including occurrences and root causes.

        Conversation turns stored on finding examples are omitted unless
        requested via `includeTraces=1`; insight correlation stores examples
        without them.

        Args:
            insight_id: Unique insight identifier.
            request: Incoming HTTP request.
            agent_key: Optional observed agent key selector.
            investigationId: Optional investigation identifier filter.
            pageToken: Optional occurrence pagination token.
            includeTraces: Optional flag (`1`/`true`) to include turns.
            dailyDays: Optional number of UTC days of per-day figures.
            dailyTrigger: Optional trigger class of the per-day figures,
                ``ambient`` or ``non_ambient``.

        Returns:
            Dictionary containing the formatted insight, occurrences, root
            causes, next page token, and the totals of the per-day figures
            when they were asked for.
        """
        del agent_key, investigationId, pageToken, includeTraces
        del dailyDays, dailyTrigger
        params = request.query_params
        args = GetInsightArgs(
            insight_id=insight_id,
            investigation_id=params.get("investigationId") or "",
            page_token=params.get("pageToken") or "",
            include_traces=params.get("includeTraces") in ("1", "true"),
            # Request trajectory links without full conversations so the detail
            # panel can render trace links in one query.
            include_trajectories=True,
        )
        if daily_days := parse_count(params.get("dailyDays")):
            args["daily_days"] = daily_days
        if daily_trigger := params.get("dailyTrigger"):
            args["daily_trigger"] = daily_trigger
        add_selected_agent(args, request)
        try:
            result = await runtime.get_backend_client().post_command(
                INSIGHTS_GET_ROUTE, args
            )
        except Exception as exc:
            return {"error": format_error(exc)}
        if not result:
            return {
                "error": f"No insight with ID {insight_id} exists for this agent."
            }
        if result.get("error"):
            return {"error": result["error"]}
        occurrences = [
            format_occurrence_for_v2(o) for o in result.get("occurrences") or []
        ]
        root_causes = result.get("root_causes") or []
        return {
            # Format occurrences first so the insight inherits the newest diagnosis.
            "insight": format_insight_for_v2(
                result.get("insight") or {}, occurrences, root_causes
            ),
            "occurrences": occurrences,
            # Top-level root causes remain accessible even when occurrence IDs
            # change across retries.
            "root_causes": root_causes,
            "next_page_token": result.get("next_page_token"),
            "daily_totals": result.get("daily_totals"),
        }

    @router.post(
        "/api/insights/{insight_id}/dismiss",
        responses={
            200: {"model": DismissInsightResponse},
            404: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
    )
    async def dismiss_insight(
        insight_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> Any:
        """Dismisses an insight, hiding it from default active listings.

        Args:
            insight_id: Identifier of the insight to dismiss.
            request: Incoming HTTP request, with the selected agent in its query.
            agent_key: Optional observed agent key selector.

        Returns:
            JSON response with the backend result or HTTP error status.
        """
        del agent_key
        return await post_write_command(
            runtime,
            INSIGHTS_DISMISS_ROUTE,
            add_selected_agent(
                DismissInsightArgs(insight_id=insight_id), request
            ),
            empty_message=UNCONFIRMED_CHANGE,
            refusal_status=404,
        )

    @router.post(
        "/api/insights/{insight_id}/merge",
        responses={
            200: {"model": MergeInsightResponse},
            400: {"model": ErrorResponse},
            502: {"model": ErrorResponse},
        },
        openapi_extra=build_request_body_openapi(MergeInsightRequest),
    )
    async def merge_insight(
        insight_id: str,
        request: Request,
        agent_key: str | None = Query(default=None),
    ) -> Any:
        """Merges an insight into a target insight as a duplicate.

        Args:
            insight_id: Identifier of the source insight being merged.
            request: Incoming HTTP request containing `target_insight_id` in JSON body.
            agent_key: Optional observed agent key selector.

        Returns:
            JSON response confirming the merge or returning an HTTP error.
        """
        del agent_key
        parsed, error_response = await parse_json_model(
            request, MergeInsightRequest
        )
        if error_response is not None or parsed is None:
            return error_response
        target = parsed.target_insight_id.strip()
        if not target:
            return build_json_error(400, "target_insight_id is required.")
        return await post_write_command(
            runtime,
            INSIGHTS_MERGE_ROUTE,
            add_selected_agent(
                MergeInsightArgs(
                    insight_id=insight_id, target_insight_id=target
                ),
                request,
            ),
            empty_message=UNCONFIRMED_CHANGE,
        )

    return router
