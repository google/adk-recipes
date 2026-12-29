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

import { describe, expect, it, vi } from "vitest";
import type { InsightsQueryArgs } from "../api/aqua-http";
import { buildDailyTotals } from "../lib/__fixtures__/daily";
import type { AgentKey, InsightsPage, InsightView } from "../lib/aqua-types";
import {
  loadInvestigationInsights,
  loadOpenInsights,
  OPEN_INSIGHTS_LIMIT,
  type OpenInsights,
  pruneOpenInsights,
} from "./open-insights";

const TOTALS = buildDailyTotals([["2026-12-04", 1]]);

function makeInsights(prefix: string, count: number): InsightView[] {
  return Array.from(
    { length: count },
    (_, index) => ({ insight_id: `${prefix}-${index}` }) as InsightView,
  );
}

/**
 * A server that holds `totals[status]` insights per status and pages them by
 * 100, and the list of the requests it got.
 */
function makeApi(totals: Record<string, number>) {
  const getInsights = vi.fn(
    async (
      _agentKey: AgentKey,
      args?: InsightsQueryArgs,
    ): Promise<InsightsPage> => {
      const status = args?.status ?? args?.investigationId ?? "";
      const total = totals[status] ?? 0;
      const page = args?.page ?? 1;
      const size = args?.pageSize ?? 10;
      const count = Math.max(0, Math.min(size, total - (page - 1) * size));
      return {
        insights: makeInsights(`${status}-p${page}`, count),
        total,
        daily_totals: args?.dailyDays ? TOTALS : null,
      };
    },
  );
  const listRequests = () =>
    getInsights.mock.calls.map(
      ([, args]) => `${args?.status ?? args?.investigationId} p${args?.page}`,
    );
  return { api: { getInsights }, getInsights, listRequests };
}

describe("loadOpenInsights", () => {
  it("reads both statuses, sums the totals and keeps daily_totals", async () => {
    const { api, getInsights, listRequests } = makeApi({
      NEW: 3,
      RECURRING: 11,
    });

    const open = await loadOpenInsights(api, "alpha");

    // One page of each status holds everything: two requests, no more.
    expect(listRequests()).toEqual(["NEW p1", "RECURRING p1"]);
    expect(getInsights).toHaveBeenCalledWith("alpha", {
      status: "NEW",
      page: 1,
      pageSize: 100,
      orderBy: "impact",
      dailyDays: 31,
      dailyTrigger: "ambient",
    });
    expect(open.total).toBe(14);
    expect(open.insights).toHaveLength(14);
    expect(open.insights[0]?.insight_id).toBe("NEW-p1-0");
    expect(open.insights[3]?.insight_id).toBe("RECURRING-p1-0");
    expect(open.daily_totals).toEqual(TOTALS);
    expect(open.truncated).toBe(false);

    // No open insight: an empty list, and still the days of the period.
    const none = await loadOpenInsights(makeApi({}).api, undefined);
    expect(none).toEqual({
      insights: [],
      total: 0,
      daily_totals: TOTALS,
      truncated: false,
    });
  });

  it("reads the later pages of a status until every row is held", async () => {
    const { api, listRequests } = makeApi({ NEW: 20, RECURRING: 250 });

    const open = await loadOpenInsights(api, "alpha");

    expect(listRequests()).toEqual([
      "NEW p1",
      "RECURRING p1",
      "RECURRING p2",
      "RECURRING p3",
    ]);
    expect(open.insights).toHaveLength(270);
    expect(new Set(open.insights.map((i) => i.insight_id)).size).toBe(270);
    expect(open.total).toBe(270);
    expect(open.truncated).toBe(false);
  });

  it("stops at 500 rows and says it is truncated, taking turns between the statuses", async () => {
    const { api, listRequests } = makeApi({ NEW: 400, RECURRING: 380 });

    const open = await loadOpenInsights(api, "alpha");

    // 200 rows after the first pages, then one page of each status in turn:
    // 300, 400, 500. Neither status is read to its end before the other.
    expect(listRequests()).toEqual([
      "NEW p1",
      "RECURRING p1",
      "NEW p2",
      "RECURRING p2",
      "NEW p3",
    ]);
    expect(open.insights).toHaveLength(OPEN_INSIGHTS_LIMIT);
    expect(open.total).toBe(780);
    expect(open.truncated).toBe(true);
  });

  it("ends a status whose total promises more rows than its pages hold", async () => {
    const getInsights = vi.fn(
      async (
        _agentKey: AgentKey,
        args?: InsightsQueryArgs,
      ): Promise<InsightsPage> => ({
        insights:
          args?.status === "NEW" && args.page === 1
            ? makeInsights("NEW", 100)
            : [],
        total: args?.status === "NEW" ? 150 : 0,
      }),
    );

    const open = await loadOpenInsights({ getInsights }, "alpha");

    // The second page is empty: the loader stops asking.
    expect(getInsights).toHaveBeenCalledTimes(3);
    expect(open.insights).toHaveLength(100);
    expect(open.daily_totals).toBeNull();
  });
});

describe("loadInvestigationInsights", () => {
  it("loadInvestigationInsights returns up to five pages as one object with an insights field", async () => {
    const small = makeApi({ "inv-1": 130 });
    const result = await loadInvestigationInsights(small.api, "alpha", "inv-1");
    expect(small.listRequests()).toEqual(["inv-1 p1", "inv-1 p2"]);
    expect(small.getInsights).toHaveBeenCalledWith("alpha", {
      investigationId: "inv-1",
      page: 1,
      pageSize: 100,
      orderBy: "impact",
    });
    expect(Object.keys(result)).toEqual(["insights"]);
    expect(result.insights).toHaveLength(130);

    // Five pages at most, whatever the total.
    const large = makeApi({ "inv-2": 900 });
    const capped = await loadInvestigationInsights(
      large.api,
      undefined,
      "inv-2",
    );
    expect(large.listRequests()).toEqual([
      "inv-2 p1",
      "inv-2 p2",
      "inv-2 p3",
      "inv-2 p4",
      "inv-2 p5",
    ]);
    expect(capped.insights).toHaveLength(500);

    // An investigation that saw nothing: one request, an empty list.
    const empty = makeApi({});
    expect(
      await loadInvestigationInsights(empty.api, "alpha", "inv-3"),
    ).toEqual({ insights: [] });
    expect(empty.getInsights).toHaveBeenCalledTimes(1);
  });

  it("pruneOpenInsights takes insights out of the loaded list and lowers the total", () => {
    const insight = (id: string) => ({ insight_id: id }) as InsightView;
    const open: OpenInsights = {
      insights: [insight("a"), insight("b"), insight("c")],
      total: 40,
      daily_totals: null,
      truncated: true,
    };
    const pruned = pruneOpenInsights(open, new Set(["b", "zzz"]));
    expect(pruned.insights.map((item) => item.insight_id)).toEqual(["a", "c"]);
    expect(pruned.total).toBe(39);
    expect(pruned.truncated).toBe(true);
    // Nothing to take out: the same object, so no reader is woken.
    expect(pruneOpenInsights(open, new Set(["zzz"]))).toBe(open);
    expect(pruneOpenInsights(open, new Set())).toBe(open);
  });
});
