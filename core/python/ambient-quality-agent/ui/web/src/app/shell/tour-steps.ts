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

import type { AquaHttpService } from "../api/aqua-http";
import { loadOpenInsights, type OpenInsights } from "../data/open-insights";
import type { QueryCache } from "../data/query-cache";
import { buildOpenInsightsKey } from "../data/query-keys";
import {
  type AgentKey,
  buildAgentScope,
  type InvestigationListItem,
} from "../lib/aqua-types";
import { newestFirst } from "../lib/investigation-state";

/** Resolver context passed to dynamic tour step page resolvers. */
export interface TourPageResolverContext {
  readonly cache: QueryCache;
  readonly api: AquaHttpService;
  readonly agentKey: AgentKey;
}

/** Route command segments for a tour step, e.g. `["/insights", id]`. */
export type TourRouteSegments = readonly string[];

/** Async resolver returning route segments, or `null` when no record exists. */
export type TourPageResolver = (
  ctx: TourPageResolverContext,
) => Promise<TourRouteSegments | null>;

/** One stop of the guided tour: a spotlight target and its callout copy. */
export interface TourStep {
  /** Value of the `data-tour` attribute on the highlighted element. */
  readonly target: string;
  readonly title: string;
  readonly body: string;
  /** Route segments for the step, omitted to stay on the current page. A
   *  resolver function returns `null` when the deployment has no matching
   *  record, so the tour skips the step. */
  readonly page?: TourRouteSegments | TourPageResolver;
}

/**
 * Resolves the detail route segments for the highest-impact open insight.
 *
 * @param ctx - Query cache, HTTP client, and selected agent key.
 * @returns Route segments `["/insights", id]`, or `null` when no open insight exists.
 */
export async function resolveTopInsightPage(
  ctx: TourPageResolverContext,
): Promise<TourRouteSegments | null> {
  const scope = buildAgentScope(ctx.agentKey);
  const cached = ctx.cache.getData<OpenInsights>(buildOpenInsightsKey(scope));
  const open = cached ?? (await loadOpenInsights(ctx.api, ctx.agentKey));
  if (open.insights.length === 0) return null;
  const top = open.insights.reduce((best, item) =>
    (item.impact ?? 0) > (best.impact ?? 0) ? item : best,
  );
  return ["/insights", top.insight_id];
}

/**
 * Resolves the detail route segments for the newest finished investigation, or
 * the newest investigation of any status when none has finished.
 *
 * @param ctx - Query cache, HTTP client, and selected agent key.
 * @returns Route segments `["/investigations", id]`, or `null` when none exists.
 */
export async function resolveLatestInvestigationPage(
  ctx: TourPageResolverContext,
): Promise<TourRouteSegments | null> {
  const scope = buildAgentScope(ctx.agentKey);
  const cached = ctx.cache.getData<InvestigationListItem[]>([
    ...scope,
    "investigations",
  ]);
  const investigations =
    cached ?? (await ctx.api.getInvestigations(ctx.agentKey));
  if (investigations.length === 0) return null;
  const finished = investigations.filter(
    (investigation) => investigation.status === "done",
  );
  const pool = finished.length > 0 ? finished : investigations;
  const latest = newestFirst(pool)[0] ?? null;
  return latest ? ["/investigations", latest.investigation_id] : null;
}

/**
 * Resolves every step's route segments in one pass, deduplicating shared
 * resolver functions and treating failed reads as unavailable (`null`).
 *
 * @param steps - Ordered tour steps.
 * @param ctx - Query cache, HTTP client, and selected agent key.
 * @returns Array aligned with `steps`: route segments, `undefined` for current
 *   page, or `null` to skip.
 */
export function resolveTourPages(
  steps: readonly TourStep[],
  ctx: TourPageResolverContext,
): Promise<(TourRouteSegments | null | undefined)[]> {
  const pending = new Map<
    TourPageResolver,
    Promise<TourRouteSegments | null>
  >();
  return Promise.all(
    steps.map((step) => {
      if (typeof step.page !== "function") return Promise.resolve(step.page);
      const resolver = step.page;
      let promise = pending.get(resolver);
      if (!promise) {
        promise = resolver(ctx).catch(() => null);
        pending.set(resolver, promise);
      }
      return promise;
    }),
  );
}

/** Ordered steps of the guided tour across Overview, Insights, and
 *  Investigations. */
export const TOUR_STEPS: readonly TourStep[] = [
  {
    target: "health",
    page: ["/"],
    title: "Is AQuA watching?",
    body:
      "Check here first. Green means AQuA is evaluating your agent on its " +
      "own; amber or red means it needs you.",
  },
  {
    target: "pass-rate",
    page: ["/"],
    title: "Pass rate over time",
    body:
      "Track how your agent's pass rate moves over the chosen period, " +
      "alongside deployments that may explain a shift.",
  },
  {
    target: "ask",
    page: ["/"],
    title: "Ask in plain words",
    body:
      "Ask why something fails, what changed, or where in your code to fix it. " +
      "AQuA can also start an investigation for you.",
  },
  {
    target: "insights-strip",
    page: ["/"],
    title: "The worst problems first",
    body:
      "Each insight is one defect, grouped from the trajectories where your " +
      "agent failed. Fix the top one and you fix the most trajectories.",
  },
  {
    target: "recent-investigations",
    page: ["/"],
    title: "Investigations are automatic",
    body:
      "AQuA investigates on a schedule and after every new revision of your " +
      "agent. Open one to see what it read and what it found.",
  },
  {
    target: "insights-toolbar",
    page: ["/insights"],
    title: "Filter and group insights",
    body:
      "Group open insights by state or sub-agent, switch between now and the " +
      "last 31 days, filter for undiagnosed items, or search the list.",
  },
  {
    target: "insight-actions",
    page: resolveTopInsightPage,
    title: "Find the root cause",
    body:
      "Diagnose in chat asks AQuA to read the code of the failing revision, " +
      "record the root cause, and propose a code change.",
  },
  {
    target: "insight-evidence",
    page: resolveTopInsightPage,
    title: "The evidence",
    body:
      "Every insight comes with the real trajectories behind it. Open one to " +
      "replay it turn by turn and see where it went wrong.",
  },
  {
    target: "pipeline",
    page: ["/investigations"],
    title: "From traffic to insights",
    body:
      "See how much of your agent's traffic AQuA evaluated, and what it found. " +
      "A big drop in the flow diagram is worth a look; click a linked count " +
      "to open Insights.",
  },
  {
    target: "investigation-header",
    page: resolveLatestInvestigationPage,
    title: "Inside an investigation",
    body:
      "See what one investigation sampled, evaluated, and found from start to " +
      "finish. Check the window in the header above, or open Log below to " +
      "trace every step.",
  },
  {
    target: "tour-button",
    title: "Take the tour again",
    body: "It is here, on every page, whenever you need it.",
  },
];

/** Steps for chat controls that read-only viewer mode hides. */
export const WRITE_STEPS: ReadonlySet<string> = new Set([
  "ask",
  "insight-actions",
]);

/**
 * Lists the tour steps available for the current access mode.
 *
 * @param viewerMode - True when the dashboard runs in read-only viewer mode.
 * @returns The ordered tour steps, omitting write steps in viewer mode.
 */
export function listTourSteps(viewerMode: boolean): readonly TourStep[] {
  return viewerMode
    ? TOUR_STEPS.filter((step) => !WRITE_STEPS.has(step.target))
    : TOUR_STEPS;
}
