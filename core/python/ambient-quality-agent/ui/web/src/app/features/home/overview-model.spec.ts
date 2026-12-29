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

import { describe, expect, it } from "vitest";
import type { Day, InvestigationListItem } from "../../lib/aqua-types";
import { buildInvestigation } from "../../lib/__fixtures__/investigations";
import { dayKey } from "../../lib/day-buckets";
import {
  type InsightsTableModel,
  SUB_AGENT_GROUP_LIMIT,
} from "../../shared/insights-table-model";
import {
  buildChangePrompt,
  buildFallbackPassRateTile,
  buildPassRateTile,
  buildRateChart,
  buildRateReadout,
  buildSubAgentBreakdown,
  countFailedSinceLastDone,
  describeAttention,
  resolveOverviewComparison,
} from "./overview-model";

const DAY_MS = 86_400_000;
const NOW = new Date();
const TODAY = dayKey(NOW) as string;

function day(offset: number): string {
  return dayKey(new Date(NOW.getTime() - offset * DAY_MS)) as string;
}

/** One day of the automatic investigations: 100 verdicts in the sample, and
 *  an estimate for 1,000 trajectories unless `estimated` is false. */
function makeDay(offset: number, passed: number, estimated = true): Day {
  return {
    day: day(offset),
    trajectories_evaluated: 100,
    trajectories_eval_passed: passed,
    trajectories_eval_failed: 100 - passed,
    trajectories_eval_errored: 0,
    trajectories_scanned: 1000,
    estimated_trajectories_eval_passed: estimated ? passed * 10 : 0,
    estimated_trajectories_eval_failed: estimated ? (100 - passed) * 10 : 0,
    insights_created: 0,
    investigations: 1,
  };
}

function makeInvestigation(
  ageMs: number,
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return buildInvestigation({
    investigation_id: `inv-${ageMs}`,
    observed_agent_key: "travel_desk_agent",
    created_at: new Date(NOW.getTime() - ageMs).toISOString(),
    finished_at: new Date(NOW.getTime() - ageMs + 60_000).toISOString(),
    window_start: new Date(NOW.getTime() - ageMs - DAY_MS).toISOString(),
    window_end: new Date(NOW.getTime() - ageMs).toISOString(),
    ...overrides,
  });
}

describe("overview model", () => {
  it("gives the pass rate tile the flag its detail follows, so its card cannot say another thing", () => {
    // "Now" has estimates and "Before" has none: both rates come from the
    // sample, the detail says so, and the flag is false although the chart
    // of the same days draws estimates.
    const mixed = [
      makeDay(0, 80),
      makeDay(1, 80),
      makeDay(3, 90, false),
      makeDay(4, 90, false),
    ];
    const comparison = resolveOverviewComparison(mixed, TODAY);
    expect(comparison).not.toBeNull();
    if (!comparison) return;
    const tile = buildPassRateTile(comparison, TODAY);
    expect(tile.detail).toContain("in the sample");
    expect(tile.estimated).toBe(false);
    expect(buildRateChart(mixed, 31, NOW).estimated).toBe(true);

    const estimated = resolveOverviewComparison(
      [makeDay(0, 80), makeDay(1, 80), makeDay(3, 90), makeDay(4, 90)],
      TODAY,
    );
    expect(estimated).not.toBeNull();
    if (!estimated) return;
    const estimatedTile = buildPassRateTile(estimated, TODAY);
    expect(estimatedTile.detail).not.toContain("in the sample");
    expect(estimatedTile.estimated).toBe(true);

    // The fallback tile reads the counters of the investigation it names.
    const counters = {
      trajectories_eval_passed: 8,
      trajectories_eval_failed: 2,
    };
    const sample = buildFallbackPassRateTile(
      [makeInvestigation(1000, { trigger_type: "manual", counters } as never)],
      null,
    );
    expect(sample.detail).toContain("in the sample");
    expect(sample.estimated).toBe(false);
    const weighted = buildFallbackPassRateTile(
      [
        makeInvestigation(1000, {
          counters: {
            ...counters,
            estimated_trajectories_eval_passed: 80,
            estimated_trajectories_eval_failed: 20,
          },
        } as never),
      ],
      null,
    );
    expect(weighted.detail).not.toContain("in the sample");
    expect(weighted.estimated).toBe(true);
    expect(buildFallbackPassRateTile([], null).detail).toBe(
      "No investigation has evaluated a trajectory yet",
    );
  });

  it("counts days with a pass rate in the readout of a chart that opens as a table", () => {
    // Three rows, two of them with verdicts: the readout counts the days
    // that have a pass rate, not the rows and not the investigations.
    const rows: Day[] = [
      { ...makeDay(0, 90), investigations: 4 },
      makeDay(5, 90),
      {
        ...makeDay(9, 0, false),
        trajectories_eval_passed: 0,
        trajectories_eval_failed: 0,
      },
    ];
    const chart = buildRateChart(rows, 31, NOW);
    expect(chart.rateCount).toBe(2);
    expect(chart.openAsTable).toBe(true);
    expect(buildRateReadout(chart, 31)).toEqual([
      { label: "", value: "2 days with a pass rate in 31 days" },
    ]);
    const single = buildRateChart([makeDay(0, 90)], 31, NOW);
    expect(buildRateReadout(single, 31)[0]?.value).toBe(
      "1 day with a pass rate in 31 days",
    );
  });

  it("names a day without a row as one without an automatic investigation, and a day without verdicts as one without evaluated trajectories", () => {
    const rows: Day[] = [
      makeDay(0, 90),
      {
        ...makeDay(2, 0, false),
        trajectories_eval_passed: 0,
        trajectories_eval_failed: 0,
      },
    ];
    const buckets = buildRateChart(rows, 14, NOW).buckets;
    const describe = (key: string) =>
      buckets.find((bucket) => bucket.key === key)?.description;
    // The rows are those of the automatic investigations: an investigation a
    // user started on that day is not among them.
    expect(describe(day(1))).toBe("no automatic investigation");
    expect(describe(day(2))).toBe("no evaluated trajectories");
    expect(describe(day(0))).toBe("90% · 100 evaluated of 1,000 trajectories");
    for (const bucket of buckets) {
      expect(bucket.description).not.toBe("no investigation");
      expect(bucket.description).not.toContain("result");
    }
  });

  it("stops the count of failed investigations at the last automatic one that is done, also when it has no verdict", () => {
    const failed = { status: "failed", error: "quota exceeded" };
    const investigations = [
      makeInvestigation(1_000_000, failed),
      // An investigation a user started is not counted.
      makeInvestigation(2_000_000, { ...failed, trigger_type: "manual" }),
      makeInvestigation(3_000_000, { ...failed, trigger_type: "update" }),
      // Done without a verdict: the count stops here, as the text says.
      makeInvestigation(4_000_000, { counters: undefined }),
      makeInvestigation(5_000_000, failed),
    ];
    const count = countFailedSinceLastDone(investigations, NOW.getTime());
    expect(count).toBe(2);
    expect(describeAttention(0, count)).toBe(
      "2 investigations failed since the last successful one",
    );
    expect(describeAttention(0, 1)).toBe(
      "1 investigation failed since the last successful one",
    );
    expect(describeAttention(1, 2)).toBe("1 stalled, 2 failed");
    expect(describeAttention(0, 0)).toBeNull();
  });

  it("counts the root agent among the agents of the open insights, and says what the count of a sample is", () => {
    const row = (agent: string, value: number) => ({
      agent,
      primary: { value, text: String(value) },
    });
    const model = {
      namesAgents: true,
      unit: "reviewed",
      rows: [
        row("expense_agent", 12),
        row("expense_agent", 3),
        row("policy_agent", 2),
        // An insight of no sub-agent has the name of the root agent.
        row("travel_desk_agent", 5),
      ],
    } as unknown as InsightsTableModel;
    const breakdown = buildSubAgentBreakdown(model, {});
    expect(breakdown?.agentCount).toBe(3);
    expect(breakdown?.rows.map((entry) => entry.label)).toContain(
      "travel_desk_agent",
    );
    expect(breakdown?.rows[0]?.detail).toBe("Most seen insight: 12 in sample");
  });

  it("links the agents its rows leave out to a page of Insights that shows them", () => {
    const buildModel = (agents: number) =>
      ({
        namesAgents: true,
        unit: "trajectories",
        rows: Array.from({ length: agents }, (_, index) => ({
          agent: `sub_agent_${index}`,
          primary: { value: index, text: String(index) },
        })),
      }) as unknown as InsightsTableModel;
    const params = { agent: "travel_desk_agent" };

    // Up to the limit of "Group by", Insights groups by sub-agent.
    const grouped = buildSubAgentBreakdown(
      buildModel(SUB_AGENT_GROUP_LIMIT),
      params,
    );
    expect(grouped?.hiddenCount).toBe(SUB_AGENT_GROUP_LIMIT - 4);
    expect(grouped?.moreQueryParams).toEqual({ ...params, group: "agent" });

    // Above it Insights has no grouping by sub-agent: the link opens the
    // list, which offers the "Sub-agent" select.
    const listed = buildSubAgentBreakdown(
      buildModel(SUB_AGENT_GROUP_LIMIT + 1),
      params,
    );
    expect(listed?.moreQueryParams).toEqual(params);
  });

  it("asks why the pass rate changed in the days of Now, not on one day", () => {
    const comparison = resolveOverviewComparison(
      [makeDay(0, 80), makeDay(1, 80), makeDay(2, 80), makeDay(4, 95)],
      TODAY,
    );
    expect(comparison).not.toBeNull();
    if (!comparison) return;
    expect(buildChangePrompt(comparison)).toBe(
      `Why did the pass rate change in ${comparison.windows.now.range}?`,
    );
  });
});
