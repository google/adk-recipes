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

import { HttpClient, HttpErrorResponse } from "@angular/common/http";
import { Injectable, inject } from "@angular/core";
import { firstValueFrom, TimeoutError, timeout } from "rxjs";
import {
  type AgentDeployment,
  type AgentKey,
  type AgentsResponse,
  type AmbientHealth,
  buildAgentPath,
  buildTrajectoryBundlePath,
  type CounterQueryOptions,
  type DailyTrends,
  type Day,
  type EffectiveConfigResponse,
  type FilledSetting,
  type GoalResponse,
  type GoalVersionsResponse,
  type GrantCommand,
  HttpError,
  type InsightDetail,
  type InsightOrder,
  type InsightsPage,
  type Investigation,
  type InvestigationListItem,
  type InvestigationStatus,
  type InvestigationsPage,
  type InvestigationTrajectoriesPage,
  type MemoriesResponse,
  READ_TIMEOUT_MS,
  ReadTimeoutError,
  type ScheduleChange,
  type ScheduleResponse,
  type SelectorCheck,
  type SettingChange,
  type SourceResponse,
  type Stats,
  type TelemetryCheck,
  type TelemetryTable,
  type TrajectoryBundle,
  type TriggerClass,
  withInsightDefaults,
  withOccurrenceDefaults,
  withStatsDefaults,
} from "../lib/aqua-types";
import { DASHBOARD_DAYS, dayWindow, windowStart } from "../lib/day-buckets";
import { newestFirst } from "../lib/investigation-state";
import { fetchContexts, type StoredContext } from "../lib/lha-contexts";
import type { paths as ApiPaths } from "./schema";

type OpenApiRoute = keyof ApiPaths;

/** Compile-time assertion that a dashboard route exists in `schema.d.ts`. */
function assertApiRoute<P extends OpenApiRoute>(route: P): P {
  return route;
}

export interface InsightsQueryArgs {
  investigationId?: string;
  status?: string;
  hasRootCause?: boolean;
  pageSize?: number;
  orderBy?: InsightOrder;
  page?: number;
  day?: string;
  query?: string;
  /** Asks for per-day figures over this many UTC days, today included. */
  dailyDays?: number;
  /** The trigger class the per-day figures count. */
  dailyTrigger?: TriggerClass;
  pageToken?: string;
}

/** The per-day figures to read with one insight. */
export interface InsightDailyOptions {
  dailyDays?: number;
  dailyTrigger?: TriggerClass;
}

/** Which page of the list of investigations to read. */
export interface InvestigationsPageOptions {
  /** 1-based. */
  page?: number;
  pageSize?: number;
  /** Keeps the investigations in one of these statuses. */
  status?: readonly InvestigationStatus[];
  /** Keeps the investigations whose window ended on this UTC day. */
  day?: string;
  /** Keeps the investigations whose window ended between two instants, both
   *  included. A day takes its place. */
  window?: { start: string; end: string };
}

export interface AppConfig {
  feedbackUrl?: string;
}

/**
 * Typed HTTP client for every `/api/*` dashboard endpoint.
 *
 * Automatically attaches `?agent_key=` for agent-scoped reads and normalizes
 * backend error envelopes (`{ error: string }`), HTTP status failures
 * (`HttpError`), and read timeouts (`ReadTimeoutError`).
 */
@Injectable({ providedIn: "root" })
export class AquaHttpService {
  private readonly http = inject(HttpClient);

  getAgents(): Promise<AgentsResponse> {
    return this.getJson<AgentsResponse>(assertApiRoute("/api/agents"));
  }

  getHealth(agentKey?: AgentKey): Promise<AmbientHealth> {
    return this.getJson<AmbientHealth>(
      buildAgentPath(assertApiRoute("/api/health"), agentKey),
    );
  }

  getConfig(agentKey?: AgentKey): Promise<EffectiveConfigResponse> {
    return this.getJson<EffectiveConfigResponse>(
      buildAgentPath(assertApiRoute("/api/config"), agentKey),
    );
  }

  async getStats(
    agentKey?: AgentKey,
    options: CounterQueryOptions = {},
  ): Promise<Stats> {
    const res = await this.getJson<{ stats?: Partial<Stats> }>(
      buildAgentPath(
        this.scoped(assertApiRoute("/api/stats"), options),
        agentKey,
      ),
    );
    return withStatsDefaults(res.stats);
  }

  async getDailyTrends(
    agentKey?: AgentKey,
    options: CounterQueryOptions = {},
  ): Promise<DailyTrends> {
    const res = await this.getJson<{
      days?: Day[];
      deployments?: AgentDeployment[];
    }>(
      buildAgentPath(
        this.scoped(assertApiRoute("/api/daily"), options),
        agentKey,
      ),
    );
    return {
      days: res.days ?? [],
      deployments: res.deployments ?? [],
    };
  }

  async getDaily(
    agentKey?: AgentKey,
    options: CounterQueryOptions = {},
  ): Promise<Day[]> {
    const res = await this.getDailyTrends(agentKey, options);
    return res.days;
  }

  async getInvestigations(
    agentKey?: AgentKey,
    day?: string,
  ): Promise<InvestigationListItem[]> {
    const base = assertApiRoute("/api/investigations");
    const path = day ? `${base}?${new URLSearchParams(dayWindow(day))}` : base;
    const res = await this.getJson<{
      investigations?: InvestigationListItem[];
    }>(buildAgentPath(path, agentKey));
    return res.investigations ?? [];
  }

  /**
   * Reads one page of the list of investigations. The rows come back newest
   * first, whatever order the server uses inside a page.
   */
  async getInvestigationsPage(
    agentKey?: AgentKey,
    options: InvestigationsPageOptions = {},
  ): Promise<InvestigationsPage> {
    const params = new URLSearchParams(
      options.day
        ? dayWindow(options.day)
        : options.window
          ? {
              windowStart: options.window.start,
              windowEnd: options.window.end,
            }
          : undefined,
    );
    if (options.page && options.page > 1) {
      params.set("page", String(options.page));
    }
    if (options.pageSize) params.set("pageSize", String(options.pageSize));
    if (options.status?.length) params.set("status", options.status.join(","));
    const qs = params.toString();
    const base = assertApiRoute("/api/investigations");
    const res = await this.getJson<Partial<InvestigationsPage>>(
      buildAgentPath(qs ? `${base}?${qs}` : base, agentKey),
    );
    return {
      investigations: newestFirst(res.investigations ?? []),
      total: res.total ?? null,
      next_page_token: res.next_page_token ?? null,
    };
  }

  getInvestigation(
    agentKey: AgentKey,
    investigationId: string,
  ): Promise<{ investigation: Investigation }> {
    return this.getJson<{ investigation: Investigation }>(
      buildAgentPath(
        `/api/investigations/${encodeURIComponent(investigationId)}`,
        agentKey,
      ),
    );
  }

  /**
   * Reads one page of the trajectories an investigation sampled, 100 rows
   * at most, in the order of the server.
   */
  async getInvestigationTrajectories(
    agentKey: AgentKey,
    investigationId: string,
    pageToken?: string,
  ): Promise<InvestigationTrajectoriesPage> {
    const params = new URLSearchParams({ investigationId });
    if (pageToken) params.set("pageToken", pageToken);
    const res = await this.getJson<Partial<InvestigationTrajectoriesPage>>(
      buildAgentPath(
        `${assertApiRoute("/api/trajectories")}?${params}`,
        agentKey,
      ),
    );
    return {
      investigation_trajectories: res.investigation_trajectories ?? [],
      total: res.total ?? null,
      next_page_token: res.next_page_token ?? null,
    };
  }

  async startInvestigation(
    agentKey?: AgentKey,
  ): Promise<{ investigation?: Investigation; ok?: boolean; error?: string }> {
    const url = buildAgentPath("/api/investigations", agentKey);
    try {
      return await firstValueFrom(
        this.http.post<{
          investigation?: Investigation;
          ok?: boolean;
          error?: string;
        }>(url, {}),
      );
    } catch (err) {
      if (err instanceof HttpErrorResponse) {
        const body = this.readErrorBody(err);
        if (body?.error) return { error: body.error };
        throw new HttpError(`start investigation -> ${err.status}`, err.status);
      }
      throw err;
    }
  }

  async cancelInvestigation(
    agentKey: AgentKey,
    investigationId: string,
  ): Promise<Investigation> {
    const url = buildAgentPath(
      `/api/investigations/${encodeURIComponent(investigationId)}/cancel`,
      agentKey,
    );
    const body = await this.requestJson<{
      investigation?: Investigation;
      error?: string;
    }>("POST", url, undefined, `cancel ${investigationId}`);
    if (!body.investigation) {
      throw new HttpError(`cancel ${investigationId} -> empty response`, 502);
    }
    return body.investigation;
  }

  async getInsights(
    agentKey: AgentKey,
    args?: InsightsQueryArgs,
  ): Promise<InsightsPage> {
    const params = new URLSearchParams();
    if (args?.investigationId) {
      params.set("investigationId", args.investigationId);
    }
    if (args?.status) params.set("status", args.status);
    if (args?.hasRootCause !== undefined) {
      params.set("hasRootCause", String(args.hasRootCause));
    }
    if (args?.pageSize) params.set("pageSize", String(args.pageSize));
    if (args?.orderBy) params.set("orderBy", args.orderBy);
    if (args?.page && args.page > 1) params.set("page", String(args.page));
    if (args?.day) params.set("day", args.day);
    if (args?.query) params.set("q", args.query);
    if (args?.dailyDays) params.set("dailyDays", String(args.dailyDays));
    if (args?.dailyTrigger) params.set("dailyTrigger", args.dailyTrigger);
    if (args?.pageToken) params.set("pageToken", args.pageToken);
    const qs = params.toString();
    const page = await this.getJson<InsightsPage>(
      buildAgentPath(qs ? `/api/insights?${qs}` : "/api/insights", agentKey),
    );
    return {
      ...page,
      insights: (page.insights ?? []).map(withInsightDefaults),
    };
  }

  async getInsight(
    agentKey: AgentKey,
    insightId: string,
    options: InsightDailyOptions = {},
  ): Promise<InsightDetail> {
    const params = new URLSearchParams();
    if (options.dailyDays) params.set("dailyDays", String(options.dailyDays));
    if (options.dailyTrigger) params.set("dailyTrigger", options.dailyTrigger);
    const qs = params.toString();
    const path = `/api/insights/${encodeURIComponent(insightId)}`;
    const detail = await this.getJson<Partial<InsightDetail>>(
      buildAgentPath(qs ? `${path}?${qs}` : path, agentKey),
    );
    return {
      insight: withInsightDefaults(detail.insight ?? {}),
      occurrences: (detail.occurrences ?? []).map(withOccurrenceDefaults),
      root_causes: detail.root_causes ?? [],
      next_page_token: detail.next_page_token ?? null,
      daily_totals: detail.daily_totals ?? null,
    };
  }

  /**
   * Counts, for each investigation, the insights the investigation before
   * saw and it did not. A pair the server does not count has no entry.
   */
  async getUnseenInsights(
    agentKey: AgentKey,
    pairs: readonly (readonly [string, string])[],
  ): Promise<Record<string, number>> {
    const params = new URLSearchParams({
      pairs: pairs.map((pair) => pair.join(":")).join(","),
    });
    const res = await this.getJson<{
      unseen_insights?: Record<string, number>;
    }>(
      buildAgentPath(
        `${assertApiRoute("/api/unseen-insights")}?${params}`,
        agentKey,
      ),
    );
    return res.unseen_insights ?? {};
  }

  async dismissInsight(
    agentKey: AgentKey,
    insightId: string,
  ): Promise<{ dismissed: boolean }> {
    const url = buildAgentPath(
      `/api/insights/${encodeURIComponent(insightId)}/dismiss`,
      agentKey,
    );
    const body = await this.requestJson<{ dismissed?: boolean }>(
      "POST",
      url,
      undefined,
      `dismiss ${insightId}`,
    );
    return { dismissed: Boolean(body.dismissed) };
  }

  async mergeInsights(
    agentKey: AgentKey,
    args: { insightId: string; targetInsightId: string },
  ): Promise<{ merged: boolean }> {
    const url = buildAgentPath(
      `/api/insights/${encodeURIComponent(args.insightId)}/merge`,
      agentKey,
    );
    const body = await this.requestJson<{ merged?: boolean }>(
      "POST",
      url,
      { target_insight_id: args.targetInsightId },
      `merge ${args.insightId}`,
    );
    return { merged: Boolean(body.merged) };
  }

  getGoal(agentKey?: AgentKey): Promise<GoalResponse> {
    return this.getJson<GoalResponse>(buildAgentPath("/api/goal", agentKey));
  }

  getGoalVersions(agentKey?: AgentKey): Promise<GoalVersionsResponse> {
    return this.getJson<GoalVersionsResponse>(
      buildAgentPath("/api/goal/versions", agentKey),
    );
  }

  async saveGoal(
    agentKey: AgentKey,
    text: string,
  ): Promise<{ goal: string; version?: string }> {
    const url = buildAgentPath("/api/goal", agentKey);
    const body = await this.requestJson<{ goal?: string; version?: string }>(
      "PUT",
      url,
      { goal: text },
      "PUT /api/goal",
    );
    return { goal: body.goal ?? "", version: body.version };
  }

  getMemories(agentKey?: AgentKey): Promise<MemoriesResponse> {
    return this.getJson<MemoriesResponse>(
      buildAgentPath("/api/memories", agentKey),
    );
  }

  async deleteMemory(
    agentKey: AgentKey,
    id: string,
  ): Promise<{ deleted: boolean }> {
    const url = buildAgentPath(
      `/api/memories/${encodeURIComponent(id)}`,
      agentKey,
    );
    const body = await this.requestJson<{ deleted?: boolean }>(
      "DELETE",
      url,
      undefined,
      `delete memory ${id}`,
    );
    return { deleted: Boolean(body.deleted) };
  }

  getSchedule(agentKey?: AgentKey): Promise<ScheduleResponse> {
    return this.getJson<ScheduleResponse>(
      buildAgentPath("/api/schedule", agentKey),
    );
  }

  async saveSchedule(change: ScheduleChange): Promise<{ written: boolean }> {
    const body = await this.requestJson<{ written?: boolean }>(
      "PUT",
      "/api/schedule",
      {
        agent_key: change.agentKey,
        investigation_schedule: change.investigationSchedule,
        scheduled_trigger_enabled: change.scheduledTriggerEnabled,
      },
      "PUT /api/schedule",
    );
    return { written: Boolean(body.written) };
  }

  getSource(agentKey?: AgentKey): Promise<SourceResponse> {
    return this.getJson<SourceResponse>(
      buildAgentPath("/api/source", agentKey),
    );
  }

  checkTelemetry(table: TelemetryTable): Promise<TelemetryCheck> {
    return this.requestJson<TelemetryCheck>(
      "POST",
      "/api/telemetry/check",
      this.buildTableFields(table),
      "POST /api/telemetry/check",
    );
  }

  async saveTelemetry(
    table: TelemetryTable,
    filled: FilledSetting[],
  ): Promise<{ written: boolean; changes: SettingChange[] }> {
    const body = await this.requestJson<{
      written?: boolean;
      changes?: SettingChange[];
    }>(
      "PUT",
      "/api/telemetry",
      {
        ...this.buildTableFields(table),
        ...Object.fromEntries(filled.map((s) => [s.field, s.value])),
      },
      "PUT /api/telemetry",
    );
    return { written: Boolean(body.written), changes: body.changes ?? [] };
  }

  recordGrants(
    agentKey: string,
    grants: GrantCommand[],
  ): Promise<{ recorded: number }> {
    return this.requestJson<{ recorded: number }>(
      "POST",
      "/api/telemetry/grants",
      {
        agent_key: agentKey,
        granted: grants.map(({ resource, role, member }) => ({
          resource,
          role,
          member,
        })),
      },
      "POST /api/telemetry/grants",
    );
  }

  checkSelector(agentKey: string, sql: string): Promise<SelectorCheck> {
    return this.requestJson<SelectorCheck>(
      "POST",
      "/api/selector/check",
      {
        agent_key: agentKey,
        investigation_selector_sql: sql,
      },
      "POST /api/selector/check",
    );
  }

  async saveSelector(
    agentKey: string,
    sql: string,
  ): Promise<{ written: boolean }> {
    const body = await this.requestJson<{ written?: boolean }>(
      "PUT",
      "/api/selector",
      {
        agent_key: agentKey,
        investigation_selector_sql: sql,
      },
      "PUT /api/selector",
    );
    return { written: Boolean(body.written) };
  }

  getTrajectoryBundle(
    agentKey: AgentKey,
    investigationId: string,
    trajectoryId: string,
  ): Promise<{ trajectory_bundle: TrajectoryBundle }> {
    return this.getJson<{ trajectory_bundle: TrajectoryBundle }>(
      buildTrajectoryBundlePath(agentKey, investigationId, trajectoryId),
    );
  }

  getContexts(): Promise<StoredContext[]> {
    return fetchContexts();
  }

  async deleteContext(contextId: string): Promise<void> {
    await this.requestJson<Record<string, unknown>>(
      "DELETE",
      `/api/chats/${encodeURIComponent(contextId)}`,
      undefined,
      `DELETE /api/chats/${contextId}`,
    );
  }

  async renameContext(contextId: string, title: string): Promise<void> {
    await this.requestJson<Record<string, unknown>>(
      "PUT",
      `/api/chats/${encodeURIComponent(contextId)}/title`,
      { title },
      `PUT /api/chats/${contextId}/title`,
    );
  }

  async getAppConfig(): Promise<AppConfig> {
    try {
      return await firstValueFrom(
        this.http
          .get<AppConfig>("/app-config.json")
          .pipe(timeout(READ_TIMEOUT_MS)),
      );
    } catch {
      return {};
    }
  }

  private scoped(
    path: string,
    { days = DASHBOARD_DAYS, trigger }: CounterQueryOptions,
  ): string {
    const scoped = `${path}?windowStart=${encodeURIComponent(windowStart(days))}`;
    return trigger ? `${scoped}&trigger=${trigger}` : scoped;
  }

  private buildTableFields(table: TelemetryTable) {
    return {
      agent_key: table.agentKey,
      telemetry_dataset: table.dataset,
      telemetry_table: table.table,
      telemetry_payload_bucket: table.payloadBucket || undefined,
    };
  }

  private async getJson<T>(path: string): Promise<T> {
    try {
      const body = await firstValueFrom(
        this.http
          .get<T & { error?: string }>(path)
          .pipe(timeout(READ_TIMEOUT_MS)),
      );
      if (body && typeof body === "object" && body.error) {
        throw new Error(body.error);
      }
      return body;
    } catch (err) {
      if (err instanceof TimeoutError) {
        throw new ReadTimeoutError(path);
      }
      if (err instanceof HttpErrorResponse) {
        const message = this.readErrorMessage(err);
        throw new HttpError(message ?? `${path} -> ${err.status}`, err.status);
      }
      throw err;
    }
  }

  private async requestJson<T>(
    method: "POST" | "PUT" | "DELETE",
    path: string,
    payload: unknown,
    label: string,
  ): Promise<T> {
    try {
      const body = await firstValueFrom(
        this.http.request<T & { error?: string }>(method, path, {
          body: payload,
        }),
      );
      if (body && typeof body === "object" && body.error) {
        throw new Error(body.error);
      }
      return body;
    } catch (err) {
      if (err instanceof HttpErrorResponse) {
        const message = this.readErrorMessage(err);
        throw new HttpError(message ?? `${label} -> ${err.status}`, err.status);
      }
      throw err;
    }
  }

  private readErrorBody(err: HttpErrorResponse): { error?: string } | null {
    const message = this.readErrorMessage(err);
    return message ? { error: message } : null;
  }

  private readErrorMessage(err: HttpErrorResponse): string | null {
    const payload = err.error;
    if (payload && typeof payload === "object") {
      const rec = payload as Record<string, unknown>;
      if (typeof rec["error"] === "string" && rec["error"].trim()) {
        return rec["error"].trim();
      }
      if (typeof rec["detail"] === "string" && rec["detail"].trim()) {
        return rec["detail"].trim();
      }
      if (Array.isArray(rec["detail"])) {
        const parts = rec["detail"]
          .map((item) =>
            item && typeof item === "object" && "msg" in item
              ? String((item as { msg?: unknown }).msg ?? "").trim()
              : "",
          )
          .filter(Boolean);
        if (parts.length > 0) return parts.join("; ");
      }
    }
    if (typeof payload === "string") {
      const trimmed = payload.trim();
      if (trimmed && !trimmed.startsWith("<") && trimmed.length <= 400) {
        return trimmed;
      }
    }
    return null;
  }
}
