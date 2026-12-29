// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/** Shared domain types and pure URL / default helpers for AQuA's dashboard API.
 *
 * Kept strictly framework-free inside `lib/` so pure helpers, API services,
 * data caches, and feature components can share a single contract.
 */

import { DASHBOARD_DAYS } from "./day-buckets";

/** The agent a read or a write is for: its key, or undefined for the agent
 *  AQuA answers a request that names none (its default agent). */
export type AgentKey = string | undefined;

/** The URL query parameter the selected agent's key is kept in. */
export const AGENT_SEARCH_PARAM = "agent";

export interface AgentSelection {
  /** The key in the URL, or undefined when the default agent is shown. */
  selectedKey: AgentKey;
  /** The agent the dashboard is showing: selected, else default once known. */
  shownKey: AgentKey;
  /** The agent a request that selects none gets, once known. */
  defaultKey: AgentKey;
  /** Every attached agent, empty until the list has loaded. */
  agents: AttachedAgent[];
}

/** Reads the agent selection from a query-param map. */
export function parseAgentSearch(search: Record<string, unknown>): AgentKey {
  const value = search[AGENT_SEARCH_PARAM];
  return typeof value === "string" && value.trim() ? value.trim() : undefined;
}

/** Adds the selected agent to a dashboard link that the router does not build. */
export function buildAgentHref(href: string, agentKey: AgentKey): string {
  if (!agentKey) return href;
  const url = new URL(href, "http://dashboard.invalid");
  if (url.searchParams.has(AGENT_SEARCH_PARAM)) return href;
  url.searchParams.set(AGENT_SEARCH_PARAM, agentKey);
  return `${url.pathname}${url.search}${url.hash}`;
}

/** Checks whether a chat belongs to the agent the dashboard shows. */
export function isConversationShown(
  conversationKey: AgentKey,
  selection: Pick<AgentSelection, "shownKey" | "defaultKey">,
): boolean {
  return (conversationKey ?? selection.defaultKey) === selection.shownKey;
}

/** The start of every agent's query cache keys. */
export const buildAgentScope = (agentKey: AgentKey) =>
  ["aqua", "agent", agentKey ?? null] as const;

/** The server's two classes of triggers: `ambient` for every investigation
 *  the monitoring starts on its own, `non_ambient` for one a user started. */
export type TriggerClass = "ambient" | "non_ambient";

/**
 * What the totals and the per-day counters cover. `days` is the look-back in
 * UTC days, today included (the dashboard's horizon when omitted). `trigger`
 * `"ambient"` keeps the investigations the monitoring starts on its own and
 * leaves out the ones a user started, which read the look-back again;
 * `"non_ambient"` keeps only those.
 */
export interface CounterQueryOptions {
  readonly days?: number;
  readonly trigger?: TriggerClass;
}

/**
 * The query cache key of an agent's totals or per-day counters. A read with
 * options has a key of its own, so two blocks that ask for different periods
 * or triggers never share an entry; it still starts with the key of the plain
 * read, so invalidating that prefix refreshes both.
 */
export const buildCounterQueryKey = (
  agentKey: AgentKey,
  name: "stats" | "daily",
  options?: CounterQueryOptions,
) =>
  options
    ? ([
        ...buildAgentScope(agentKey),
        name,
        options.days ?? DASHBOARD_DAYS,
        options.trigger ?? "all",
      ] as const)
    : ([...buildAgentScope(agentKey), name] as const);

/** Adds the selected agent to a dashboard API path. */
export function buildAgentPath(path: string, agentKey: AgentKey): string {
  if (!agentKey) return path;
  const separator = path.includes("?") ? "&" : "?";
  return `${path}${separator}agent_key=${encodeURIComponent(agentKey)}`;
}

/** One agent attached to AQuA, as `/api/agents` lists it. */
export interface AttachedAgent {
  agent_key: string;
  agent_name: string | null;
  project_id: string | null;
  default: boolean;
  error?: string;
}

export interface AgentsResponse {
  agents: AttachedAgent[];
  default_agent_key?: string | null;
  error?: string;
}

/** Carries the HTTP status so retry logic can tell permanent from transient. */
export class HttpError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
    this.name = "HttpError";
  }
}

/** How long a dashboard read may hang before it is called a failure. */
export const READ_TIMEOUT_MS = 90_000;

/** A read that ran out of time, kept distinct from a read that failed. */
export class ReadTimeoutError extends Error {
  constructor(path: string) {
    super(`${path} timed out after ${READ_TIMEOUT_MS}ms`);
    this.name = "ReadTimeoutError";
  }
}

/** A proposed code replacement anchored against a source snapshot. */
export interface ProposedEdit {
  path: string;
  start_line: number;
  end_line: number;
  before: string;
  after: string;
  rationale?: string;
}

/** A recorded root cause diagnosis and its proposed code edits. */
export interface RootCause {
  root_cause_id: string;
  insight_id: string;
  occurrence_id: string;
  agent_revision: string;
  context_id?: string;
  summary: string;
  edits: ProposedEdit[];
  created_at: string;
  edit_count?: number;
}

/** What the counted investigations of one UTC day saw of an insight. */
export interface InsightDay {
  /** `YYYY-MM-DD`, UTC. */
  day: string;
  /** Reviewed trajectories that show the insight. */
  trajectory_count: number;
  /** The same, estimated for all trajectories; null without an estimate. */
  estimated_trajectory_count: number | null;
  /** Counted investigations of the day that saw the insight. */
  investigations: number;
}

/** The counted investigations of one UTC day: the denominators of a share. */
export interface DailyShareTotal {
  /** `YYYY-MM-DD`, UTC. */
  day: string;
  /** Investigations with a result on that day. */
  investigations: number;
  /** Of those, the ones a share of all trajectories can be taken from. */
  share_investigations: number;
  /** Trajectories in the windows of the share investigations. */
  trajectories_scanned: number;
}

/** The days the per-day figures of insights cover. A day without a counted
 *  investigation is absent from `days`. */
export interface DailyTotals {
  start_day: string;
  /** The UTC day of the request: "today" for the comparison windows. */
  end_day: string;
  /** The trigger class the figures count; empty for every trigger. */
  trigger: string;
  days: DailyShareTotal[];
}

/** The counts of one insight inside one investigation. */
export interface InvestigationSighting {
  occurrence_count: number;
  /** Distinct trajectories of the investigation that show the insight. */
  trajectory_count: number;
  /** Findings behind them. */
  finding_count: number;
  estimated_trajectory_count: number | null;
}

export interface InsightView {
  insight_id: string;
  observed_agent_key: string;
  agent_id?: string;
  label: string;
  status: "NEW" | "RECURRING" | "RESOLVED";
  occurrence_count: number;
  trajectory_count: number;
  estimated_trajectory_count?: number | null;
  estimated_share?: number | null;
  impact: number;
  last_investigation_id?: string | null;
  last_investigation_at: string | null;
  /** When the insight was first seen: the end of the window of the first
   *  investigation that saw it. */
  first_seen_at?: string | null;
  first_investigation_id?: string | null;
  /** Per-day figures, oldest first; only when the request asks for days. A
   *  day the insight was not seen is absent. */
  daily?: InsightDay[] | null;
  /** Only in a list that is filtered by one investigation. */
  in_investigation?: InvestigationSighting | null;
  created_at?: string | null;
  updated_at?: string | null;
  resolved_at?: string | null;
  /** When a reader dismissed the insight; null or absent for one that was
   *  not dismissed. */
  dismissed_at?: string | null;
  /** The insight this one was merged into; null or absent for one that was
   *  not merged. */
  merged_into_insight_id?: string | null;
  diagnosis: string;
  refined_label?: string;
  has_root_cause?: boolean;
  root_cause_context_ids?: string[];
}

export function withInsightDefaults(raw: Partial<InsightView>): InsightView {
  return {
    diagnosis: "",
    impact: 0,
    has_root_cause: false,
    ...raw,
  } as InsightView;
}

export interface InsightsPage {
  insights: InsightView[];
  total: number;
  conversations?: number;
  next_page_token?: string | null;
  /** Only when the request asks for per-day figures. */
  daily_totals?: DailyTotals | null;
  error?: string;
}

export type InsightOrder = "recent" | "impact";

export interface Stats {
  investigations: number;
  trajectories_scanned: number;
  trajectories_ingested: number;
  trajectories_ingested_partial: number;
  trajectories_ingested_failed: number;
  trajectories_evaluated: number;
  trajectories_eval_passed: number;
  trajectories_eval_failed: number;
  trajectories_eval_errored: number;
  insights_created: number;
  insights_recurring: number;
  trajectories_unread?: number;
  estimated_trajectories_eval_passed?: number;
  estimated_trajectories_eval_failed?: number;
}

const ZERO_STATS: Stats = {
  investigations: 0,
  trajectories_scanned: 0,
  trajectories_ingested: 0,
  trajectories_ingested_partial: 0,
  trajectories_ingested_failed: 0,
  trajectories_evaluated: 0,
  trajectories_eval_passed: 0,
  trajectories_eval_failed: 0,
  trajectories_eval_errored: 0,
  insights_created: 0,
  insights_recurring: 0,
};

export function withStatsDefaults(raw: Partial<Stats> | undefined): Stats {
  return { ...ZERO_STATS, ...(raw ?? {}) };
}

export interface Day {
  day: string;
  trajectories_evaluated: number;
  trajectories_eval_passed: number;
  trajectories_eval_failed: number;
  trajectories_eval_errored: number;
  trajectories_scanned?: number;
  trajectories_ingested?: number;
  trajectories_ingested_partial?: number;
  trajectories_ingested_failed?: number;
  trajectories_unread?: number;
  estimated_trajectories_eval_passed?: number;
  estimated_trajectories_eval_failed?: number;
  insights_created?: number;
  investigations?: number;
  /** Investigations of the day whose latest status is `done`. */
  investigations_done?: number;
  /** Investigations of the day whose latest status is `failed`. */
  investigations_failed?: number;
  unmeasured?: number;
}

/** One observed deployment of the monitored agent. */
export interface AgentDeployment {
  readonly deployed_at: string;
  readonly revision?: string | null;
}

/** Per-day counters together with observed deployments in the requested window. */
export interface DailyTrends {
  readonly days: Day[];
  readonly deployments: AgentDeployment[];
}

export interface InvestigationProgress {
  stage: string;
  evaluated?: number;
  total?: number;
  findings?: number;
  clusters?: number;
  updated_at: string;
}

export interface InvestigationCustomOverrides {
  selector_sql: string;
  review_focus: string;
}

export interface InvestigationCounters {
  trajectories_scanned: number;
  trajectories_ingested: number;
  trajectories_ingested_partial: number;
  trajectories_ingested_failed: number;
  trajectories_unread: number;
  trajectories_evaluated: number;
  trajectories_eval_passed: number;
  trajectories_eval_failed: number;
  trajectories_eval_errored: number;
  estimated_trajectories_eval_passed: number;
  estimated_trajectories_eval_failed: number;
  trajectories_evaluated_with_risk_signals: number;
  rubrics_generated: number;
  findings_generated: number;
  findings_errored: number;
  findings_unclustered: number;
  clusters_created: number;
  clusters_verified: number;
  clusters_rejected: number;
  clusters_verify_skipped: number;
  clusters_verify_failed: number;
  insights_created: number;
  insights_recurring: number;
}

/** The statuses the server stores for an investigation. "Stalled" is not
 *  one: the client derives it. */
export type InvestigationStatus =
  | "scheduled"
  | "pending"
  | "running"
  | "done"
  | "failed"
  | "skipped"
  | "cancelled";

export interface InvestigationListItem {
  investigation_id: string;
  context_id?: string | null;
  observed_agent_key: string;
  trigger_type?: string | null;
  custom_overrides?: InvestigationCustomOverrides | null;
  budget_per_metric?: number | null;
  created_at: string;
  finished_at: string | null;
  status: string;
  window_start?: string | null;
  window_end?: string | null;
  due_at?: string | null;
  elapsed_seconds: number | null;
  metrics_passed: number;
  metrics_failed: number;
  metrics_errored: number;
  counters?: InvestigationCounters;
  progress?: InvestigationProgress | null;
  /** The outcomes of each metric, on a finished investigation. */
  summary?: InvestigationSummary | null;
  error: string | null;
}

/** One page of the list of investigations. */
export interface InvestigationsPage {
  /** Newest first. */
  investigations: InvestigationListItem[];
  /** Investigations that match the filters, on every page; null from an
   *  agent that does not page its list. */
  total: number | null;
  /** Null on the last page. */
  next_page_token: string | null;
}

export interface SamplingSignals {
  has_error: boolean;
  has_abnormal_finish: boolean;
  has_tool_reported_error: boolean;
  busy_turn_calls?: number | null;
  total_tokens?: number | null;
  slowest_turn_ms?: number | null;
  busy_turn_percentile?: number | null;
  cost_percentile?: number | null;
  latency_percentile?: number | null;
  busy_turn_tail: number;
  cost_tail: number;
  latency_tail: number;
}

/** What an investigation did with a trajectory it sampled. */
export type TrajectoryOutcome = "in_an_insight" | "no_insight" | "not_ingested";

/** One sampled trajectory of an investigation, as a row of a list. */
export interface InvestigationTrajectoryRow {
  investigation_id: string;
  trajectory_id: string;
  outcome: TrajectoryOutcome | string;
  /** `ingested`, `partial` or `not_ingested`. */
  ingest_status?: string | null;
  console_url?: string | null;
  sampling_signals?: SamplingSignals | null;
}

/** One page of the sampled trajectories of an investigation. */
export interface InvestigationTrajectoriesPage {
  investigation_trajectories: InvestigationTrajectoryRow[];
  /** Trajectories that match the filters, on every page. */
  total: number | null;
  /** Null on the last page. */
  next_page_token: string | null;
}

export interface InsightOccurrence {
  occurrence_id: string;
  investigation_id?: string;
  created_at: string | null;
  diagnosis: string;
  refined_label?: string;
  label: string;
  finding_count: number;
  trajectory_count: number;
  trajectories_checked: number;
  evidence_trajectory_ids: string[];
  console_urls: Record<string, string>;
  examples?: Array<Record<string, unknown>>;
  root_causes?: RootCause[];
  sampling_signals?: Record<string, SamplingSignals>;
}

export function withOccurrenceDefaults(
  raw: Partial<InsightOccurrence>,
): InsightOccurrence {
  return {
    diagnosis: "",
    trajectories_checked: 0,
    evidence_trajectory_ids: [],
    console_urls: {},
    examples: [],
    root_causes: [],
    ...raw,
  } as InsightOccurrence;
}

export interface InsightDetail {
  insight: InsightView;
  occurrences: InsightOccurrence[];
  root_causes: RootCause[];
  next_page_token?: string | null;
  /** Null unless the request asks for per-day figures. */
  daily_totals: DailyTotals | null;
}

export interface OngoingInvestigation {
  investigation_id: string;
  status: string;
  trigger_type?: string | null;
  created_at?: string | null;
  due_at?: string | null;
  window_start?: string | null;
  window_end?: string | null;
  progress?: InvestigationProgress | null;
}

export interface AmbientConfigStatus {
  attached?: boolean | null;
  scheduled_trigger_enabled: boolean | null;
  investigation_schedule: string | null;
  update_trigger_enabled: boolean | null;
  observed_engine_id: string;
  error?: string;
}

export type AmbientVerdict =
  | "watching"
  | "overdue"
  | "never"
  | "failing"
  | "disabled";

export interface AmbientHealth {
  verdict: AmbientVerdict;
  reason: string;
  schedule: string | null;
  max_age_hours: number | null;
  last_scheduled_finish: string | null;
  last_investigation: {
    investigation_id: string;
    finished_at: string | null;
    status: string;
    trigger_type: string;
    trajectories: number | null;
    trajectories_judged?: number | null;
    trajectories_passed: number | null;
    trajectories_errored?: number | null;
    pass_rate: number | null;
    estimated_pass_rate?: number | null;
    trajectories_scanned?: number | null;
    trajectories_with_risk_signals?: number | null;
  } | null;
  ongoing_investigations?: OngoingInvestigation[];
  open_findings: number;
  worst_finding: { insight_id: string; label: string } | null;
  error?: string;
}

export interface ScheduleResponse {
  available: boolean;
  reason?: string | null;
  agent_key?: string;
  agent_name?: string;
  investigation_schedule?: string;
  scheduled_trigger_enabled?: boolean;
  observed_engine_id?: string;
  update_trigger_enabled?: boolean;
  updated_at?: string | null;
}

export interface ScheduleChange {
  agentKey: string;
  investigationSchedule?: string;
  scheduledTriggerEnabled?: boolean;
}

export const INVESTIGATIONS_LIST_LIMIT = 50;

export interface GoalResponse {
  goal: string | null;
  available: boolean;
  reason?: string | null;
  uri?: string | null;
  version?: string | null;
}

export interface GoalVersionRow {
  version: string;
  text: string;
  created_at: string;
  last_activated_at: string;
  active: boolean;
}

export interface GoalVersionsResponse {
  versions: GoalVersionRow[];
  available: boolean;
  reason?: string | null;
}

export interface SourceResponse {
  available: boolean;
  revision?: string | null;
  revision_count?: number | null;
  created_at?: string | null;
  agent_directory?: string | null;
  file_count?: number | null;
  total_bytes?: number | null;
  truncated_files?: number | null;
  omitted_files?: number | null;
  uri?: string | null;
  reason?: string | null;
}

export interface EffectiveConfigResponse {
  config?: Record<string, unknown>;
  ambient?: AmbientConfigStatus;
  ongoing_investigations?: OngoingInvestigation[] | null;
  ongoing_investigations_error?: string;
  starter_selector?: string;
  demo?: boolean;
  error?: string;
}

export interface AccessCheck {
  name: string;
  status: string;
  target: string;
  detail: string;
}

export interface GrantCommand {
  resource: string;
  role: string;
  member: string;
  checks: string[];
  command: string;
}

export interface FilledSetting {
  field: string;
  value: string;
  reason: string;
}

export interface SettingChange {
  field: string;
  before: unknown;
  after: unknown;
}

export interface TelemetryCheck {
  service_account: string;
  checks: AccessCheck[];
  filled: FilledSetting[];
  changes: SettingChange[];
  grants: GrantCommand[];
  ungranted: string[];
  refusal: string;
}

export interface TelemetryTable {
  agentKey: string;
  dataset: string;
  table: string;
  payloadBucket: string;
}

export interface SelectorCheck {
  refusal: string;
  changes: SettingChange[];
}

export interface MemoryRow {
  id: string;
  text: string;
  source: string;
  created_at: string;
}

export interface MemoriesResponse {
  memories: MemoryRow[];
  available: boolean;
  reason?: string | null;
  uri?: string | null;
}

export interface ConversationPart {
  text?: string;
  function_call?: { id?: string | null; name?: string | null; args?: unknown };
  function_response?: {
    id?: string | null;
    name?: string | null;
    response?: unknown;
  };
  file_data?: {
    file_uri?: string | null;
    mime_type?: string | null;
  };
  /** True for a part that holds the model's reasoning, not its answer. */
  thought?: boolean;
}

export interface ConversationEvent {
  author?: string | null;
  content?: { role?: string | null; parts?: ConversationPart[] } | null;
  event_time?: string | null;
}

export interface ConversationTurn {
  turn_index?: number | null;
  turn_id?: string | null;
  events?: ConversationEvent[] | null;
}

export interface AtifDisabledCheck {
  check_id: string;
  name: string;
  summary: string;
  holders: string[];
}

export interface TrajectoryAttachment {
  location: string;
  uri: string;
  media_type: string;
  sha256: string;
  size_bytes: number;
}

/** One stored finding of a trajectory: a failed check that an insight
 *  groups. The three text fields are null when the trajectory is evidence
 *  of the insight and the words were not kept. */
export interface TrajectoryFinding {
  /** The owner: a merged duplicate names its target. */
  insight_id: string;
  insight_label: string;
  occurrence_id: string;
  investigation_id: string;
  /** Of the occurrence. */
  created_at: string | null;
  expected_behavior: string | null;
  actual_behavior: string | null;
  agent_id: string | null;
}

export interface TrajectoryBundle {
  trajectory_id: string;
  status: string;
  step_count: number;
  steps_returned: number;
  steps: ConversationTurn[];
  agents?: Record<string, unknown> | null;
  recorded_at?: string | null;
  trajectory?: {
    console_url?: string | null;
    ingestion_source?: string | null;
    sampling_weight?: number | null;
    inclusion_probability?: number | null;
    sampling_signals?: SamplingSignals | null;
  } | null;
  format?: string;
  atif?: Record<string, unknown> | null;
  attachments?: TrajectoryAttachment[];
  disabled_checks?: AtifDisabledCheck[];
  source_uri?: string | null;
  source_updated_at?: string | null;
  /** The findings stored for the trajectory, newest occurrence first.
   *  Null: the read failed. Empty: none is stored, which does not mean the
   *  trajectory passed. */
  findings?: TrajectoryFinding[] | null;
}

export interface ConversationToolCall {
  callId: string | null;
  turnIndex: number;
  toolName: string | null;
  args: unknown;
  response: unknown;
  isError: boolean;
  /** Who made the call, and when, where the trajectory records them. */
  author?: string | null;
  eventTime?: string | null;
}

export interface InvestigationEvent {
  investigation_id: string;
  created_at: string;
  text: string;
  source: string | null;
}

export interface MetricOutcome {
  passed: number;
  failed: number;
  errored: number;
}

export interface MetricDetail {
  kind: string;
  expected?: string;
  threshold?: number | null;
  scores?: { count: number; mean: number; min: number; max: number };
  model_modules?: string[];
  not_run?: string;
}

export interface InvestigationSummary {
  metrics_by_name?: Record<string, MetricOutcome>;
  metrics_detail?: Record<string, MetricDetail>;
  /** Names of the metrics that judge a whole trajectory, and of those
   *  that judge one turn. */
  multi_turn_metrics?: string[];
  single_turn_metrics?: string[];
  [key: string]: unknown;
}

/** The alert a finished investigation raised: the reason the server
 *  decided on, and the number of insights or trajectories it is about. */
export interface InvestigationAlert {
  reason: string;
  count: number;
}

export interface Investigation {
  investigation_id: string;
  context_id?: string | null;
  status: string;
  observed_agent_key: string;
  trigger_type?: string;
  window_start?: string | null;
  window_end?: string | null;
  due_at?: string | null;
  budget_per_metric?: number;
  custom_overrides?: InvestigationCustomOverrides | null;
  created_at: string;
  updated_at?: string;
  finished_at?: string | null;
  elapsed_seconds?: number | null;
  metrics_passed?: number | null;
  metrics_failed?: number | null;
  metrics_errored?: number | null;
  counters?: InvestigationCounters;
  /** Skipped stages, evaluation warnings and cancellation notices. */
  warnings?: InvestigationEvent[];
  events?: InvestigationEvent[];
  progress?: InvestigationProgress | null;
  summary?: InvestigationSummary | null;
  error?: string | null;
  /** The alert the investigation raised when it finished; null for none. */
  alert?: InvestigationAlert | null;
  idempotency_key?: string | null;
}

/** Builds the path of one trajectory's bundle. */
export function buildTrajectoryBundlePath(
  agentKey: AgentKey,
  investigationId: string,
  trajectoryId: string,
): string {
  return buildAgentPath(
    `/api/investigations/${encodeURIComponent(investigationId)}/trajectories/${encodeURIComponent(trajectoryId)}`,
    agentKey,
  );
}

/** Builds the URL of one attachment of an ATIF trajectory. */
export function buildTrajectoryAttachmentUrl(
  agentKey: AgentKey,
  investigationId: string,
  trajectoryId: string,
  sha256: string,
  location?: string,
): string {
  const query = location
    ? `trajectory_id=${encodeURIComponent(trajectoryId)}&location=${encodeURIComponent(location)}`
    : `trajectory_id=${encodeURIComponent(trajectoryId)}`;
  return buildAgentPath(
    `/api/investigations/${encodeURIComponent(investigationId)}/attachments/${encodeURIComponent(sha256)}?${query}`,
    agentKey,
  );
}
