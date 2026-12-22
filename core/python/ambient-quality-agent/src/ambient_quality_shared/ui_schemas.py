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

"""Pydantic v2 request and response schemas for the AQuA dashboard HTTP API.

Shared by `ui/app.py` (for OpenAPI generation), `tools/export_ui_openapi.py`,
and conformance tests. Read response models allow extra fields and provide safe
defaults so older stored records and future backend additions validate cleanly.
"""

from __future__ import annotations

from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field


class PermissiveModel(BaseModel):
    """Base schema for dashboard responses that tolerates unknown fields."""

    model_config = ConfigDict(extra="allow")


class RequestModel(BaseModel):
    """Base schema for dashboard mutation request payloads."""

    model_config = ConfigDict(extra="ignore")


class ErrorResponse(PermissiveModel):
    """Standard error envelope returned by dashboard endpoints."""

    error: str = ""


class LivenessResponse(PermissiveModel):
    """Liveness probe response for `/healthz`."""

    status: str = "ok"


class LhaUnavailableResponse(PermissiveModel):
    """HTTP 501 response for unsupported LHA or feedback surfaces."""

    error: str = ""
    area: str = ""
    detail: str = ""


# --------------------------------------------------------------------------- #
# Agents                                                                       #
# --------------------------------------------------------------------------- #


class AttachedAgent(PermissiveModel):
    """Summary of one observed agent attached to AQuA."""

    agent_key: str = ""
    agent_name: str | None = None
    project_id: str | None = None
    default: bool = False
    error: str | None = None


class AgentsResponse(PermissiveModel):
    """Response for `GET /api/agents`."""

    agents: list[AttachedAgent] = Field(default_factory=list)
    default_agent_key: str | None = None
    error: str | None = None


# --------------------------------------------------------------------------- #
# Investigations, Stats, and Daily Trends                                      #
# --------------------------------------------------------------------------- #


class InvestigationProgress(PermissiveModel):
    """Latest stage progress reported by an in-flight investigation."""

    stage: str = ""
    evaluated: int | None = None
    total: int | None = None
    findings: int | None = None
    clusters: int | None = None
    updated_at: str = ""


class OngoingInvestigation(PermissiveModel):
    """Compact summary of an active (`scheduled`, `pending`, `running`) run."""

    investigation_id: str = ""
    status: str = ""
    trigger_type: str | None = None
    created_at: str | None = None
    due_at: str | None = None
    window_start: str | None = None
    window_end: str | None = None
    progress: InvestigationProgress | None = None


class InvestigationCustomOverrides(PermissiveModel):
    """Custom selector and focus overrides applied to a custom investigation."""

    selector_sql: str = ""
    review_focus: str = ""
    sampling: str = ""


class InvestigationCounters(PermissiveModel):
    """Per-stage pipeline counters for an investigation."""

    trajectories_scanned: int = 0
    trajectories_ingested: int = 0
    trajectories_ingested_partial: int = 0
    trajectories_ingested_failed: int = 0
    trajectories_unread: int = 0
    trajectories_evaluated: int = 0
    trajectories_eval_passed: int = 0
    trajectories_eval_failed: int = 0
    trajectories_eval_errored: int = 0
    estimated_trajectories_eval_passed: int = 0
    estimated_trajectories_eval_failed: int = 0
    trajectories_evaluated_with_risk_signals: int = 0
    rubrics_generated: int = 0
    findings_generated: int = 0
    findings_errored: int = 0
    findings_unclustered: int = 0
    clusters_created: int = 0
    clusters_verified: int = 0
    clusters_rejected: int = 0
    clusters_verify_skipped: int = 0
    clusters_verify_failed: int = 0
    insights_created: int = 0
    insights_recurring: int = 0


class InvestigationEvent(PermissiveModel):
    """Single progress event emitted during an investigation."""

    investigation_id: str = ""
    created_at: str = ""
    text: str = ""
    source: str | None = None


class MetricOutcome(PermissiveModel):
    """Per-metric trajectory outcome counts."""

    passed: int = 0
    failed: int = 0
    errored: int = 0


class MetricScoreSummary(PermissiveModel):
    """Score distribution summary for a score-only judge metric."""

    count: int = 0
    mean: float = 0.0
    min: float = 0.0
    max: float = 0.0


class MetricDetail(PermissiveModel):
    """Per-metric execution metadata and skip reasons."""

    kind: str = ""
    expected: str | None = None
    threshold: float | None = None
    scores: MetricScoreSummary | None = None
    model_modules: list[str] | None = None
    not_run: str | None = None


class InvestigationSummary(PermissiveModel):
    """Terminal execution summary attached to a finished investigation."""

    metrics_by_name: dict[str, MetricOutcome] | None = None
    metrics_detail: dict[str, MetricDetail] | None = None
    multi_turn_metrics: list[str] | None = None
    single_turn_metrics: list[str] | None = None


class InvestigationAlert(PermissiveModel):
    """The alert a finished investigation raised (`alerts.resolve_alert`)."""

    reason: str = ""
    count: int = 0


class InvestigationRecord(PermissiveModel):
    """Investigation snapshot returned in list and detail responses."""

    investigation_id: str = ""
    context_id: str | None = None
    status: str = ""
    observed_agent_key: str = ""
    trigger_type: str | None = None
    window_start: str | None = None
    window_end: str | None = None
    due_at: str | None = None
    budget_per_metric: int | None = None
    custom_overrides: InvestigationCustomOverrides | None = None
    created_at: str = ""
    updated_at: str | None = None
    finished_at: str | None = None
    elapsed_seconds: float | None = None
    metrics_passed: int | None = None
    metrics_failed: int | None = None
    metrics_errored: int | None = None
    counters: InvestigationCounters | None = None
    warnings: list[InvestigationEvent] | None = None
    events: list[InvestigationEvent] | None = None
    progress: InvestigationProgress | None = None
    summary: InvestigationSummary | None = None
    error: str | None = None
    alert: InvestigationAlert | None = None
    idempotency_key: str | None = None


class InvestigationsListResponse(PermissiveModel):
    """Response for `GET /api/investigations`."""

    investigations: list[InvestigationRecord] = Field(default_factory=list)
    total: int | None = None
    next_page_token: str | None = None
    error: str | None = None


class InvestigationDetailResponse(PermissiveModel):
    """Response for `GET /api/investigations/{investigation_id}`."""

    investigation: InvestigationRecord | None = None
    error: str | None = None


class StartInvestigationResponse(PermissiveModel):
    """Response for `POST /api/investigations`."""

    investigation: InvestigationRecord | None = None
    ok: bool | None = None
    error: str | None = None


class CancelInvestigationResponse(PermissiveModel):
    """Response for `POST /api/investigations/{investigation_id}/cancel`."""

    investigation: InvestigationRecord | None = None
    error: str | None = None


class StatsCounts(InvestigationCounters):
    """Aggregated counter totals across investigations in a window."""

    investigations: int = 0


class StatsWindow(PermissiveModel):
    """Time bounds applied to an aggregate stats query."""

    start: str | None = None
    end: str | None = None


class StatsResponse(PermissiveModel):
    """Response for `GET /api/stats`."""

    stats: StatsCounts = Field(default_factory=StatsCounts)
    window: StatsWindow = Field(default_factory=StatsWindow)
    error: str | None = None


class DailyBucket(InvestigationCounters):
    """Per-day aggregated metrics for trend charts."""

    day: str = ""
    investigations: int = 0
    unmeasured: int = 0
    investigations_done: int = 0
    investigations_failed: int = 0


class AgentDeployment(PermissiveModel):
    """One observed deployment of the monitored agent."""

    deployed_at: str = ""
    revision: str | None = None


class DailyTrendsResponse(PermissiveModel):
    """Response for `GET /api/daily`."""

    days: list[DailyBucket] = Field(default_factory=list)
    deployments: list[AgentDeployment] = Field(default_factory=list)
    error: str | None = None


# --------------------------------------------------------------------------- #
# Config and Ambient Health                                                    #
# --------------------------------------------------------------------------- #


class AmbientConfigStatus(PermissiveModel):
    """Continuous-trigger status reported alongside effective config."""

    attached: bool | None = None
    scheduled_trigger_enabled: bool | None = None
    investigation_schedule: str | None = None
    update_trigger_enabled: bool | None = None
    observed_engine_id: str = ""
    error: str | None = None


class EffectiveConfigResponse(PermissiveModel):
    """Response for `GET /api/config`."""

    config: dict[str, Any] | None = None
    ambient: AmbientConfigStatus | None = None
    ongoing_investigations: list[OngoingInvestigation] | None = None
    ongoing_investigations_error: str | None = None
    starter_selector: str | None = None
    demo: bool | None = None
    error: str | None = None


class LastInvestigationSummary(PermissiveModel):
    """Summary of the latest finished investigation in `/api/health`."""

    investigation_id: str = ""
    finished_at: str | None = None
    status: str = ""
    trigger_type: str = ""
    trajectories: int | None = None
    trajectories_judged: int | None = None
    trajectories_passed: int | None = None
    trajectories_errored: int | None = None
    pass_rate: float | None = None
    estimated_pass_rate: float | None = None
    trajectories_scanned: int | None = None
    trajectories_with_risk_signals: int | None = None


class WorstFinding(PermissiveModel):
    """Highest-impact open finding summary reported in `/api/health`."""

    insight_id: str = ""
    label: str = ""


AmbientVerdict = Literal["watching", "overdue", "never", "failing", "disabled"]


class AmbientHealthResponse(PermissiveModel):
    """Response for `GET /api/health`."""

    verdict: AmbientVerdict | str | None = None
    reason: str | None = None
    schedule: str | None = None
    max_age_hours: float | None = None
    last_scheduled_finish: str | None = None
    last_investigation: LastInvestigationSummary | None = None
    ongoing_investigations: list[OngoingInvestigation] | None = None
    open_findings: int | None = None
    worst_finding: WorstFinding | None = None
    error: str | None = None


# --------------------------------------------------------------------------- #
# Insights                                                                     #
# --------------------------------------------------------------------------- #


class ProposedEdit(PermissiveModel):
    """Proposed source file edit anchored to a pinned source snapshot."""

    path: str = ""
    start_line: int = 0
    end_line: int = 0
    before: str = ""
    after: str = ""
    rationale: str | None = None


class RootCauseRecord(PermissiveModel):
    """Recorded root-cause diagnosis and proposed edits for an insight."""

    root_cause_id: str = ""
    insight_id: str = ""
    occurrence_id: str = ""
    agent_revision: str = ""
    context_id: str | None = None
    summary: str = ""
    edits: list[ProposedEdit] = Field(default_factory=list)
    created_at: str = ""
    edit_count: int | None = None


class SamplingSignals(PermissiveModel):
    """Risk signals weighted sampling scored a trajectory on."""

    has_error: bool = False
    has_abnormal_finish: bool = False
    has_tool_reported_error: bool = False
    busy_turn_calls: int | None = None
    total_tokens: int | None = None
    slowest_turn_ms: float | None = None
    busy_turn_percentile: float | None = None
    cost_percentile: float | None = None
    latency_percentile: float | None = None
    busy_turn_tail: float = 0.0
    cost_tail: float = 0.0
    latency_tail: float = 0.0


class InsightDay(PermissiveModel):
    """What the counted investigations of one UTC day saw of an insight."""

    day: str = ""
    trajectory_count: int = 0
    estimated_trajectory_count: float | None = None
    investigations: int = 0


class DailyShareTotal(PermissiveModel):
    """The counted investigations of one UTC day."""

    day: str = ""
    investigations: int = 0
    share_investigations: int = 0
    trajectories_scanned: int = 0


class DailyTotals(PermissiveModel):
    """The days and the denominators of the per-day figures of insights."""

    start_day: str = ""
    end_day: str = ""
    trigger: str = ""
    days: list[DailyShareTotal] = Field(default_factory=list)


class InvestigationSighting(PermissiveModel):
    """Counts of one insight inside one investigation."""

    occurrence_count: int = 0
    trajectory_count: int = 0
    finding_count: int = 0
    estimated_trajectory_count: float | None = None


class InsightView(PermissiveModel):
    """Formatted insight summary displayed in list and detail panels."""

    insight_id: str = ""
    observed_agent_key: str = ""
    agent_id: str | None = None
    label: str = ""
    tool_name: str | None = None
    status: str = ""
    occurrence_count: int = 0
    trajectory_count: int = 0
    estimated_trajectory_count: float | None = None
    estimated_share: float | None = None
    impact: int = 0
    last_investigation_id: str | None = None
    last_investigation_at: str | None = None
    first_seen_at: str | None = None
    first_investigation_id: str | None = None
    in_investigation: InvestigationSighting | None = None
    daily: list[InsightDay] | None = None
    created_at: str | None = None
    updated_at: str | None = None
    resolved_at: str | None = None
    dismissed_at: str | None = None
    merged_into_insight_id: str | None = None
    diagnosis: str = ""
    refined_label: str = ""
    has_root_cause: bool = False
    root_cause_context_ids: list[str] = Field(default_factory=list)


class InsightsPageResponse(PermissiveModel):
    """Response for `GET /api/insights`."""

    insights: list[InsightView] = Field(default_factory=list)
    total: int = 0
    conversations: int | None = None
    next_page_token: str | None = None
    daily_totals: DailyTotals | None = None
    error: str | None = None


class InsightOccurrence(PermissiveModel):
    """Formatted investigation sighting of an insight."""

    occurrence_id: str = ""
    investigation_id: str | None = None
    created_at: str | None = None
    diagnosis: str = ""
    refined_label: str = ""
    label: str = ""
    finding_count: int = 0
    trajectory_count: int = 0
    trajectories_checked: int = 0
    trajectory_ids: list[str] = Field(default_factory=list)
    evidence_trajectory_ids: list[str] = Field(default_factory=list)
    console_urls: dict[str, str] = Field(default_factory=dict)
    examples: list[dict[str, Any]] = Field(default_factory=list)
    root_causes: list[RootCauseRecord] = Field(default_factory=list)
    sampling_signals: dict[str, SamplingSignals] = Field(default_factory=dict)


class InsightDetailResponse(PermissiveModel):
    """Response for `GET /api/insights/{insight_id}`."""

    insight: InsightView | None = None
    occurrences: list[InsightOccurrence] = Field(default_factory=list)
    root_causes: list[RootCauseRecord] = Field(default_factory=list)
    next_page_token: str | None = None
    daily_totals: DailyTotals | None = None
    error: str | None = None


class DismissInsightResponse(PermissiveModel):
    """Response for `POST /api/insights/{insight_id}/dismiss`."""

    dismissed: bool = False
    error: str | None = None


class MergeInsightRequest(RequestModel):
    """Request body for `POST /api/insights/{insight_id}/merge`."""

    target_insight_id: str


class MergeInsightResponse(PermissiveModel):
    """Response for `POST /api/insights/{insight_id}/merge`."""

    merged: bool = False
    error: str | None = None


# --------------------------------------------------------------------------- #
# Trajectories                                                                 #
# --------------------------------------------------------------------------- #


class ConversationFunctionCall(PermissiveModel):
    """Function call part inside a trajectory event."""

    id: str | None = None
    name: str | None = None
    args: Any = None


class ConversationFunctionResponse(PermissiveModel):
    """Function response part inside a trajectory event."""

    id: str | None = None
    name: str | None = None
    response: Any = None


class ConversationFileData(PermissiveModel):
    """Attached file metadata inside a trajectory event."""

    file_uri: str | None = None
    mime_type: str | None = None


class ConversationPart(PermissiveModel):
    """Single message part inside a trajectory event."""

    text: str | None = None
    thought: bool | None = None
    function_call: ConversationFunctionCall | None = None
    function_response: ConversationFunctionResponse | None = None
    file_data: ConversationFileData | None = None


class ConversationContent(PermissiveModel):
    """Role and parts of one trajectory event."""

    role: str | None = None
    parts: list[ConversationPart] = Field(default_factory=list)


class ConversationEvent(PermissiveModel):
    """Single event in a trajectory turn."""

    author: str | None = None
    content: ConversationContent | None = None
    event_time: str | None = None


class ConversationTurn(PermissiveModel):
    """One ADK conversation turn within a trajectory bundle."""

    turn_index: int | None = None
    turn_id: str | None = None
    events: list[ConversationEvent] | None = None


class TrajectoryMeta(PermissiveModel):
    """Investigation-level metadata for a sampled trajectory."""

    console_url: str | None = None
    ingestion_source: str | None = None
    sampling_weight: float | None = None
    inclusion_probability: float | None = None
    sampling_signals: SamplingSignals | None = None


class InvestigationTrajectoryRow(PermissiveModel):
    """One sampled trajectory of an investigation, as a row of a list."""

    investigation_id: str = ""
    trajectory_id: str = ""
    created_at: str | None = None
    outcome: str = ""
    ingest_status: str | None = None
    ingestion_source: str | None = None
    console_url: str | None = None
    sampling_weight: float | None = None
    inclusion_probability: float | None = None
    sampling_signals: SamplingSignals | None = None


class InvestigationTrajectoriesResponse(PermissiveModel):
    """Response for `GET /api/trajectories`."""

    investigation_trajectories: list[InvestigationTrajectoryRow] = Field(
        default_factory=list
    )
    total: int | None = None
    next_page_token: str | None = None
    error: str | None = None


class UnseenInsightsResponse(PermissiveModel):
    """Response for `GET /api/unseen-insights`."""

    unseen_insights: dict[str, int] = Field(default_factory=dict)
    error: str | None = None


class AtifDisabledCheck(PermissiveModel):
    """Review check disabled by markers in an ATIF trajectory document."""

    check_id: str = ""
    name: str = ""
    summary: str = ""
    holders: list[str] = Field(default_factory=list)


class TrajectoryAttachment(PermissiveModel):
    """Attachment manifest entry for an ATIF trajectory."""

    location: str = ""
    uri: str = ""
    media_type: str = ""
    sha256: str = ""
    size_bytes: int = 0


class TrajectoryFinding(PermissiveModel):
    """Stored finding about a trajectory and the insight it is evidence of."""

    insight_id: str = ""
    insight_label: str = ""
    occurrence_id: str = ""
    investigation_id: str = ""
    created_at: str | None = None
    expected_behavior: str | None = None
    actual_behavior: str | None = None
    agent_id: str | None = None


class TrajectoryBundle(PermissiveModel):
    """Stored trajectory manifest and turns or ATIF document."""

    trajectory_id: str = ""
    status: str = ""
    step_count: int = 0
    steps_returned: int = 0
    steps: list[ConversationTurn] = Field(default_factory=list)
    agents: dict[str, Any] | None = None
    recorded_at: str | None = None
    trajectory: TrajectoryMeta | None = None
    format: str | None = None
    atif: dict[str, Any] | None = None
    attachments: list[TrajectoryAttachment] | None = None
    disabled_checks: list[AtifDisabledCheck] | None = None
    source_uri: str | None = None
    source_updated_at: str | None = None
    findings: list[TrajectoryFinding] | None = None


class TrajectoryBundleResponse(PermissiveModel):
    """Response for `GET /api/investigations/{investigation_id}/trajectories/{trajectory_id}`."""

    trajectory_bundle: TrajectoryBundle | None = None
    error: str | None = None


# --------------------------------------------------------------------------- #
# Schedule, Telemetry, Selector, Source, Goal, and Memories                    #
# --------------------------------------------------------------------------- #


class ScheduleResponse(PermissiveModel):
    """Response for `GET /api/schedule`."""

    available: bool | None = None
    reason: str | None = None
    agent_key: str | None = None
    agent_name: str | None = None
    investigation_schedule: str | None = None
    scheduled_trigger_enabled: bool | None = None
    observed_engine_id: str | None = None
    update_trigger_enabled: bool | None = None
    updated_at: str | None = None
    error: str | None = None


class ScheduleUpdateRequest(RequestModel):
    """Request body for `PUT /api/schedule`."""

    agent_key: str
    investigation_schedule: str | None = None
    scheduled_trigger_enabled: bool | None = None


class SettingChange(PermissiveModel):
    """Attachment field value before and after a mutation."""

    field: str = ""
    before: Any = None
    after: Any = None


class FieldsUpdateResponse(PermissiveModel):
    """Response for `PUT /api/schedule`, `PUT /api/telemetry`, and `PUT /api/selector`."""

    written: bool = False
    changes: list[SettingChange] = Field(default_factory=list)
    updated_at: str | None = None


class AccessCheck(PermissiveModel):
    """Single telemetry access check result."""

    name: str = ""
    status: str = ""
    target: str = ""
    detail: str = ""


class FilledSetting(PermissiveModel):
    """Attachment setting inferred from the checked telemetry table."""

    field: str = ""
    value: str = ""
    reason: str = ""


class GrantCommand(PermissiveModel):
    """IAM/BigQuery grant command for a denied telemetry read."""

    resource: str = ""
    role: str = ""
    member: str = ""
    checks: list[str] = Field(default_factory=list)
    command: str = ""


class GrantBinding(RequestModel):
    """IAM grant binding recorded on an agent attachment."""

    resource: str
    role: str
    member: str


class TelemetryCheckRequest(RequestModel):
    """Request body for `POST /api/telemetry/check`."""

    agent_key: str
    telemetry_dataset: str
    telemetry_table: str
    telemetry_payload_bucket: str | None = None


class TelemetryCheckResponse(PermissiveModel):
    """Response for `POST /api/telemetry/check`."""

    service_account: str = ""
    checks: list[AccessCheck] = Field(default_factory=list)
    filled: list[FilledSetting] = Field(default_factory=list)
    changes: list[SettingChange] = Field(default_factory=list)
    grants: list[GrantCommand] = Field(default_factory=list)
    ungranted: list[str] = Field(default_factory=list)
    refusal: str = ""


class TelemetryUpdateRequest(RequestModel):
    """Request body for `PUT /api/telemetry`."""

    agent_key: str
    telemetry_dataset: str
    telemetry_table: str
    telemetry_payload_bucket: str | None = None
    telemetry_location: str | None = None
    telemetry_ingestion_source: str | None = None


class TelemetryGrantsRequest(RequestModel):
    """Request body for `POST /api/telemetry/grants`."""

    agent_key: str
    granted: list[GrantBinding]


class TelemetryGrantsResponse(PermissiveModel):
    """Response for `POST /api/telemetry/grants`."""

    recorded: int = 0


class SelectorCheckRequest(RequestModel):
    """Request body for `POST /api/selector/check`."""

    agent_key: str
    investigation_selector_sql: str


class SelectorCheckResponse(PermissiveModel):
    """Response for `POST /api/selector/check`."""

    refusal: str = ""
    changes: list[SettingChange] = Field(default_factory=list)


class SelectorUpdateRequest(RequestModel):
    """Request body for `PUT /api/selector`."""

    agent_key: str
    investigation_selector_sql: str


class SourceSnapshotResponse(PermissiveModel):
    """Response for `GET /api/source`."""

    available: bool = False
    revision: str | None = None
    revision_count: int | None = None
    created_at: str | None = None
    agent_directory: str | None = None
    file_count: int | None = None
    total_bytes: int | None = None
    truncated_files: int | None = None
    omitted_files: int | None = None
    uri: str | None = None
    reason: str | None = None


class GoalResponse(PermissiveModel):
    """Response for `GET /api/goal`."""

    goal: str | None = None
    available: bool = False
    reason: str | None = None
    uri: str | None = None
    version: str | None = None


class GoalUpdateRequest(RequestModel):
    """Request body for `PUT /api/goal`."""

    goal: str


class GoalUpdateResponse(PermissiveModel):
    """Response for `PUT /api/goal`."""

    goal: str = ""
    version: str | None = None
    error: str | None = None


class GoalVersionRow(PermissiveModel):
    """Single historical version of an agent's quality goal."""

    version: str = ""
    text: str = ""
    created_at: str = ""
    last_activated_at: str = ""
    active: bool = False


class GoalVersionsResponse(PermissiveModel):
    """Response for `GET /api/goal/versions`."""

    versions: list[GoalVersionRow] = Field(default_factory=list)
    available: bool = False
    reason: str | None = None


class MemoryRow(PermissiveModel):
    """Single saved developer memory entry."""

    id: str = ""
    text: str = ""
    source: str = ""
    created_at: str = ""


class MemoriesResponse(PermissiveModel):
    """Response for `GET /api/memories`."""

    memories: list[MemoryRow] = Field(default_factory=list)
    available: bool = False
    reason: str | None = None
    uri: str | None = None


class DeleteMemoryResponse(PermissiveModel):
    """Response for `DELETE /api/memories/{memory_id}`."""

    deleted: bool = False
    error: str | None = None


# --------------------------------------------------------------------------- #
# Chat Contexts (`/api/chats*` and `/lha/contexts*`)                           #
# --------------------------------------------------------------------------- #


class ChatContextSummary(PermissiveModel):
    """Summary of one chat conversation context."""

    context_id: str = ""
    task_ids: list[str] = Field(default_factory=list)
    updated_at: str = ""
    title: str | None = None
    first_message: str | None = None
    agent_key: str | None = None
    insight_id: str | None = None
    has_root_cause: bool = False
    """Whether `record_root_cause` stored a diagnosis in this chat."""


class ChatContextsResponse(PermissiveModel):
    """Response for `GET /api/chats` and `GET /lha/contexts`."""

    contexts: list[ChatContextSummary] = Field(default_factory=list)
    error: str | None = None


class ChatContextTasksResponse(PermissiveModel):
    """Response for `GET /api/chats/{context_id}/tasks` and `/lha/contexts/{context_id}/tasks`."""

    tasks: list[dict[str, Any]] = Field(default_factory=list)
    error: str | None = None


class DeleteChatContextResponse(PermissiveModel):
    """Response for `DELETE /api/chats/{context_id}` and `/lha/contexts/{context_id}`."""

    deleted: int = 0
    error: str | None = None


class ChatTitleUpdateRequest(RequestModel):
    """Request body for `PUT /api/chats/{context_id}/title` and `/lha/contexts/{context_id}/title`."""

    title: str


class ChatTitleUpdateResponse(PermissiveModel):
    """Response for `PUT /api/chats/{context_id}/title` and `/lha/contexts/{context_id}/title`."""

    title: str = ""
    error: str | None = None
