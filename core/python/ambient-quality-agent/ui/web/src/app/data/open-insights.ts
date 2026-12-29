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

/** Loaders that read a whole set of insights over several pages. */

import type { AquaHttpService } from "../api/aqua-http";
import type {
  AgentKey,
  DailyTotals,
  InsightsPage,
  InsightView,
} from "../lib/aqua-types";

/** Rows of one request: the most the server returns in a page. */
const PAGE_SIZE = 100;

/** Most open insights held in the browser. */
export const OPEN_INSIGHTS_LIMIT = 500;

/** UTC days of per-day figures: "Now" and "Before" read 31 days. */
const DAILY_DAYS = 31;

/** Most pages read for the insights of one investigation. */
const INVESTIGATION_INSIGHT_PAGES = 5;

const OPEN_STATUSES = ["NEW", "RECURRING"] as const;

type InsightsReader = Pick<AquaHttpService, "getInsights">;

/** Every open insight of an agent, with the figures the tables compare. */
export interface OpenInsights {
  /** Insights with the status NEW or RECURRING, each with its per-day
   *  figures; at most `OPEN_INSIGHTS_LIMIT`, in no order a page may rely on. */
  insights: InsightView[];
  /** Open insights on the server, also those not loaded. */
  total: number;
  /** The days and denominators of 31 days of automatic investigations. */
  daily_totals: DailyTotals | null;
  /** True when the server holds more open insights than were loaded. */
  truncated: boolean;
}

/**
 * Loads every open insight with its per-day figures.
 *
 * 1. Read the first page of the status NEW and of the status RECURRING at
 *    the same time, with 31 days of figures of automatic investigations.
 * 2. Sum the two totals; keep the daily totals of the first answer.
 * 3. Read the next pages, taking turns between the two statuses, until
 *    every row is read or the limit is held.
 *
 * The order by the impact is computed in the browser from these rows,
 * so it is exact only while every open insight is loaded: above the limit
 * the result says `truncated`, and a page must say that its list is partial.
 *
 * @param api - The HTTP client.
 * @param agentKey - The agent to read.
 * @returns The open insights, their count on the server, and the daily
 *   totals.
 */
export async function loadOpenInsights(
  api: InsightsReader,
  agentKey: AgentKey,
): Promise<OpenInsights> {
  const readPage = (status: string, page: number): Promise<InsightsPage> =>
    api.getInsights(agentKey, {
      status,
      page,
      pageSize: PAGE_SIZE,
      orderBy: "impact",
      dailyDays: DAILY_DAYS,
      dailyTrigger: "ambient",
    });

  const firstPages = await Promise.all(
    OPEN_STATUSES.map((status) => readPage(status, 1)),
  );
  const total = firstPages.reduce((sum, page) => sum + (page.total ?? 0), 0);
  const insights = firstPages.flatMap((page) => page.insights);
  // Per status: the rows read so far, the rows the server has, the next page.
  const cursors = OPEN_STATUSES.map((status, index) => ({
    status,
    read: firstPages[index]?.insights.length ?? 0,
    total: firstPages[index]?.total ?? 0,
    nextPage: 2,
  }));

  let pending = cursors.filter((cursor) => cursor.read < cursor.total);
  while (pending.length > 0 && insights.length < OPEN_INSIGHTS_LIMIT) {
    for (const cursor of pending) {
      if (insights.length >= OPEN_INSIGHTS_LIMIT) break;
      const page = await readPage(cursor.status, cursor.nextPage);
      insights.push(...page.insights);
      cursor.nextPage += 1;
      // An empty page ends a status even when its total promised more.
      cursor.read =
        page.insights.length > 0
          ? cursor.read + page.insights.length
          : cursor.total;
    }
    pending = cursors.filter((cursor) => cursor.read < cursor.total);
  }

  return {
    insights: insights.slice(0, OPEN_INSIGHTS_LIMIT),
    total,
    daily_totals:
      firstPages.find((page) => page.daily_totals)?.daily_totals ?? null,
    truncated: total > OPEN_INSIGHTS_LIMIT,
  };
}

/**
 * Loads the insights one investigation saw, as one object with an
 * `insights` field: up to five pages of 100, by impact.
 *
 * @param api - The HTTP client.
 * @param agentKey - The agent to read.
 * @param investigationId - The investigation.
 * @returns The insights, each with its counts inside the investigation.
 */
export async function loadInvestigationInsights(
  api: InsightsReader,
  agentKey: AgentKey,
  investigationId: string,
): Promise<{ insights: InsightView[] }> {
  const insights: InsightView[] = [];
  for (let page = 1; page <= INVESTIGATION_INSIGHT_PAGES; page++) {
    const answer = await api.getInsights(agentKey, {
      investigationId,
      page,
      pageSize: PAGE_SIZE,
      orderBy: "impact",
    });
    insights.push(...answer.insights);
    if (
      answer.insights.length === 0 ||
      insights.length >= (answer.total ?? 0)
    ) {
      break;
    }
  }
  return { insights };
}

/**
 * Takes insights out of the loaded open insights, as a dismissal or a merge
 * does on the server, so a page that reads the cached list does not show
 * them while the list is read again.
 *
 * @param open - The loaded open insights.
 * @param ids - The insights to take out.
 * @returns The list without them and its total lowered by as many; the
 *   same object when none of them was in the list.
 */
export function pruneOpenInsights(
  open: OpenInsights,
  ids: ReadonlySet<string>,
): OpenInsights {
  const remaining = open.insights.filter(
    (insight) => !ids.has(insight.insight_id),
  );
  const removed = open.insights.length - remaining.length;
  if (removed === 0) return open;
  return {
    ...open,
    insights: remaining,
    total: Math.max(0, open.total - removed),
  };
}
