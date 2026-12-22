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

import type { InsightView, InvestigationListItem } from "./aqua-types";
import { formatWindow } from "./formatters";

/** Returns true if the query could be an id: one token of letters, digits,
 *  `-` or `_`, with a digit in it, and long enough to be the 8-character short
 *  form the dashboard shows. */
export function isIdQuery(query: string): boolean {
  const q = query.trim();
  return q.length >= 8 && /^[\w-]+$/.test(q) && /\d/.test(q);
}

/** Returns the insights a query matches, ids that start with it first. */
export function listMatchingInsights(
  insights: readonly InsightView[],
  query: string,
  limit: number,
): InsightView[] {
  const q = query.trim().toLowerCase();
  if (!q) return [];
  const byId = insights.filter((i) => i.insight_id.toLowerCase().startsWith(q));
  const byText = insights.filter(
    (i) =>
      !i.insight_id.toLowerCase().startsWith(q) &&
      [i.label, i.refined_label, i.diagnosis].some((text) =>
        text?.toLowerCase().includes(q),
      ),
  );
  return [...byId, ...byText].slice(0, limit);
}

/** Returns the investigations a query matches: the ones whose id starts
 *  with it first, then the ones whose window, as the tables print it
 *  ("Dec 10, 12 PM – 6 PM", or "Due Dec 10, 10:52 PM" before the start),
 *  has it. */
export function listMatchingInvestigations(
  investigations: readonly InvestigationListItem[],
  query: string,
  limit: number,
): InvestigationListItem[] {
  const q = query.trim().toLowerCase();
  if (!q) return [];
  const byId = investigations.filter((i) =>
    i.investigation_id.toLowerCase().startsWith(q),
  );
  const byWindow = investigations.filter(
    (i) =>
      !i.investigation_id.toLowerCase().startsWith(q) &&
      formatWindow(i.window_start, i.window_end, { dueAt: i.due_at })
        .toLowerCase()
        .includes(q),
  );
  return [...byId, ...byWindow].slice(0, limit);
}

/** Returns the loaded matches followed by the server's, each insight once. */
export function mergeInsightMatches(
  loaded: readonly InsightView[],
  searched: readonly InsightView[],
  limit: number,
): InsightView[] {
  const seen = new Set(loaded.map((i) => i.insight_id));
  return [...loaded, ...searched.filter((i) => !seen.has(i.insight_id))].slice(
    0,
    limit,
  );
}
