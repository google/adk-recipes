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

/** The query cache keys of the reads that several pages share.
 *
 * A page imports a builder and never writes one of these keys by hand, so
 * two pages that read the same data share one cache entry, and a change of
 * a key is a change in one place.
 *
 * The keys of the lists start with a prefix that the invalidations reach:
 * `"investigations"` (the poll of investigations in flight refreshes every
 * entry under it) and `"insights"` (merge, dismiss and a settled
 * investigation invalidate it). The metric trend of one investigation has
 * the prefix `"investigation"`, which the poll does not reach. One insight
 * has the key `"insight"`. The command palette reads the `insights` field
 * of every entry under `"insights"`, so each value stored there is an
 * object with an `insights` array.
 */

import type { InvestigationsPageOptions } from "../api/aqua-http";
import type { buildAgentScope } from "../lib/aqua-types";

/** The start of an agent's keys, from `buildAgentScope`. */
export type AgentScope = ReturnType<typeof buildAgentScope>;

/** Rows of the paged list of investigations when a page names no size. */
export const INVESTIGATIONS_PAGE_SIZE = 25;

/** One page of the list of investigations (`getInvestigationsPage`). */
export const buildInvestigationsPageKey = (
  scope: AgentScope,
  options: InvestigationsPageOptions = {},
) =>
  [
    ...scope,
    "investigations",
    "page",
    options.page ?? 1,
    options.pageSize ?? INVESTIGATIONS_PAGE_SIZE,
    options.status?.join(",") || "all",
    options.day ?? null,
  ] as const;

/** Every investigation in flight, whatever its age: `getInvestigationsPage`
 *  with the statuses pending, running and scheduled, 100 rows. */
export const buildInFlightKey = (scope: AgentScope) =>
  [...scope, "investigations", "in-flight"] as const;

/** The newest finished investigations: `getInvestigationsPage` with the
 *  status done, 10 rows. */
export const buildNewestDoneKey = (scope: AgentScope) =>
  [...scope, "investigations", "newest-done"] as const;

/** Every open insight with its per-day figures (`loadOpenInsights`). */
export const buildOpenInsightsKey = (scope: AgentScope) =>
  [...scope, "insights", "open"] as const;

/** The count of resolved insights: `getInsights` with the status RESOLVED
 *  and one row; the page reads `total`. */
export const buildResolvedCountKey = (scope: AgentScope) =>
  [...scope, "insights", "resolved-count"] as const;

/** The insights one investigation saw (`loadInvestigationInsights`). */
export const buildInvestigationInsightsKey = (
  scope: AgentScope,
  investigationId: string,
) => [...scope, "insights", "investigation", investigationId] as const;

/** The insights one investigation saw, with their per-day figures:
 *  `getInsights` with the investigation, 100 rows, 31 days of automatic
 *  investigations. */
export const buildInvestigationInsightsDailyKey = (
  scope: AgentScope,
  investigationId: string,
) => [...scope, "insights", "investigation-daily", investigationId] as const;

/** The loaded pages of resolved insights, newest first, stored as one
 *  `{ insights, total, next_page_token }`. */
export const buildResolvedInsightsKey = (scope: AgentScope) =>
  [...scope, "insights", "resolved"] as const;

/** A search over the open insights, stored as `{ insights, daily_totals }`. */
export const buildInsightSearchKey = (
  scope: AgentScope,
  query: string,
  hasRootCause?: boolean,
) => [...scope, "insights", "search", query, hasRootCause ?? null] as const;

/** One insight with its occurrences (`getInsight`). */
export const buildInsightKey = (scope: AgentScope, insightId: string) =>
  [...scope, "insight", insightId] as const;

/** Every trajectory an investigation sampled
 *  (`loadInvestigationTrajectories`). */
export const buildInvestigationTrajectoriesKey = (
  scope: AgentScope,
  investigationId: string,
) => [...scope, "investigation-trajectories", investigationId] as const;

/** The start of the key of every metric trend. The command palette reads
 *  the `investigations` field of every entry under it. */
export const buildMetricTrendPrefix = (scope: AgentScope) =>
  [...scope, "investigation", "metric-trend"] as const;

/** The finished investigations of the 14 days that end on a UTC day: the
 *  lines of the metrics table of one investigation. The key is outside the
 *  `"investigations"` prefix, so the poll of investigations in flight does
 *  not reload these pages; an investigation that settles invalidates
 *  `"investigation"` (`SETTLED_INVESTIGATION_KEYS`) and reloads them. */
export const buildMetricTrendKey = (scope: AgentScope, day: string | null) =>
  [...buildMetricTrendPrefix(scope), day] as const;
