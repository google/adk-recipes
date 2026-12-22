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
import type { DailyTotals, InsightView } from "../../lib/aqua-types";
import {
  buildDailyTotals,
  buildInsightDay,
} from "../../lib/__fixtures__/daily";
import { formatShare } from "../../lib/estimates";
import {
  buildImpactTileDatatip,
  buildInsightsTableModel,
  type InsightTablePeriod,
} from "../../shared/insights-table-model";
import {
  buildImpactTiles,
  buildPerDayChart,
  formatImpactReportLine,
  formatLifetimeCounts,
  resolveInsightImpact,
} from "./insight-detail-model";

/** The request day is Dec 5: Now is Dec 3 to 5, Before is Nov 30 and Dec 1. */
const TOTALS = buildDailyTotals([
  ["2026-11-30", 1],
  ["2026-12-01", 1],
  ["2026-12-03", 1],
  ["2026-12-04", 1],
  ["2026-12-05", 1],
]);

/** Seen since Nov 10: 50 of 3,000 now, 20 of 2,000 before. */
const OLD: InsightView = {
  insight_id: "ins-old",
  observed_agent_key: "agent",
  label: "an insight",
  status: "RECURRING",
  occurrence_count: 5,
  trajectory_count: 42,
  estimated_trajectory_count: 310,
  estimated_share: 0.084,
  impact: 320,
  last_investigation_id: "inv-1",
  last_investigation_at: "2026-12-04T18:00:00Z",
  first_seen_at: "2026-11-10T12:00:00Z",
  diagnosis: "",
  daily: [
    buildInsightDay("2026-12-01", 2, 20),
    buildInsightDay("2026-12-04", 5, 50),
  ],
};

/** The texts of the two tiles and the report line of one insight. */
function describeImpact(insight: InsightView, totals: DailyTotals | null) {
  const impact = resolveInsightImpact(insight, totals);
  if (!impact) return null;
  const [share, period] = buildImpactTiles(impact);
  return {
    impact,
    share: [share?.label, share?.value, share?.detail],
    /** The direction of the change, as the tile draws it. */
    change: share?.status
      ? [share.status.icon, share.status.label, share.status.presentation]
      : null,
    period: [period?.label, period?.value, period?.detail],
    report: formatImpactReportLine(insight, totals),
  };
}

/** The text of the first number cell of the table for the same data. */
function readCell(
  insight: InsightView,
  totals: DailyTotals | null,
  period: InsightTablePeriod = "now",
): string {
  return (
    buildInsightsTableModel([insight], totals, "agent", undefined, period)
      .rows[0]?.primary.text ?? ""
  );
}

describe("The impact of one insight", () => {
  it("shows the share of the last three days with its change, and the whole period beside it", () => {
    const shown = describeImpact(OLD, TOTALS);
    expect(shown?.share).toEqual([
      "Impact (Dec 3–5)",
      "1.7%",
      "estimated 50 of all 3,000 trajectories (5 seen in sample) · vs 1.0% in Nov 30 – Dec 1",
    ]);
    // 1.7% against 1.0%: rising failure share uses core error (red).
    expect(shown?.change).toEqual(["arrow_upward", "0.7 pts", "error"]);
    expect(shown?.period).toEqual([
      "Impact (last 31 days)",
      "1.4%",
      "estimated 70 of all 5,000 trajectories (7 seen in sample) · Nov 30 – Dec 5",
    ]);
    // Tile 1 is the cell of the table, and the share of tile 2 is the cell
    // of the table over the period.
    expect(shown?.share[1]).toBe(readCell(OLD, TOTALS));
    expect(shown?.impact.period.share).toBe(readCell(OLD, TOTALS, "31d"));
    expect(shown?.report).toBe(
      "**Impact:** 1.7% of all trajectories in Dec 3–5 (+0.7 pts vs 1.0% in Nov 30 – Dec 1): estimated 50 of all 3,000 trajectories (5 seen in sample); estimated 70 of all 5,000 trajectories (7 seen in sample) in Nov 30 – Dec 5, 1.4%",
    );
    // The tile carries a structured Impact datatip with the active days.
    const [tile] = buildImpactTiles(shown?.impact as never);
    expect(tile?.tip).toEqual(buildImpactTileDatatip("Dec 3–5"));
    expect(tile?.id).toBe("impact");
  });

  it("draws less of the insight as good news, notes a short baseline, and draws no arrow for a steady share", () => {
    // First seen on the last day before: 2.0% there, over one day.
    const young = describeImpact(
      { ...OLD, first_seen_at: "2026-12-01T06:00:00Z" },
      TOTALS,
    );
    expect(young?.share[2]).toBe(
      "estimated 50 of all 3,000 trajectories (5 seen in sample) · vs 2.0% in Nov 30 – Dec 1 (1 day)",
    );
    expect(young?.change).toEqual(["arrow_downward", "0.3 pts", "positive"]);
    // The report says the short baseline too, as the tile.
    expect(young?.report).toContain(
      "(−0.3 pts vs 2.0% in Nov 30 – Dec 1, 1 day): estimated 50 of all 3,000 trajectories (5 seen in sample)",
    );

    // 1.7% against 1.6%: under 0.3 points there is no direction, and the
    // report names the share before without points.
    const steady = describeImpact(
      {
        ...OLD,
        daily: [
          buildInsightDay("2026-12-01", 3, 32),
          buildInsightDay("2026-12-04", 5, 50),
        ],
      },
      TOTALS,
    );
    expect(steady?.share[2]).toMatch(/ · vs 1\.6% in Nov 30 – Dec 1$/);
    expect(steady?.change).toBeNull();
    expect(steady?.report).toContain(
      "(vs 1.6% in Nov 30 – Dec 1): estimated 50 of all 3,000 trajectories (5 seen in sample)",
    );
  });

  it("measures an insight first seen inside the last three days from its first day, without a change", () => {
    const twoDays: InsightView = {
      ...OLD,
      first_seen_at: "2026-12-04T06:00:00Z",
      daily: [buildInsightDay("2026-12-04", 7, 80)],
    };
    const two = describeImpact(twoDays, TOTALS);
    expect(two?.share).toEqual([
      "Impact (Dec 4–5)",
      "4.0%",
      "estimated 80 of all 2,000 trajectories (7 seen in sample) · first seen Dec 4",
    ]);
    expect(two?.change).toBeNull();
    // The period keeps the denominator of every insight: 80 of 5,000.
    expect(two?.period).toEqual([
      "Impact (last 31 days)",
      "1.6%",
      "estimated 80 of all 5,000 trajectories (7 seen in sample) · Nov 30 – Dec 5",
    ]);
    expect(two?.share[1]).toBe(readCell(twoDays, TOTALS));
    expect(two?.impact.period.share).toBe(readCell(twoDays, TOTALS, "31d"));
    expect(two?.report).toBe(
      "**Impact:** 4.0% of all trajectories in Dec 4–5: estimated 80 of all 2,000 trajectories (7 seen in sample); estimated 80 of all 5,000 trajectories (7 seen in sample) in Nov 30 – Dec 5, 1.6%",
    );

    // One day takes "on"; an estimate equal to the sample count is said once.
    const oneDay: InsightView = {
      ...OLD,
      first_seen_at: "2026-12-05T06:00:00Z",
      daily: [buildInsightDay("2026-12-05", 6, 6.2)],
    };
    const one = describeImpact(oneDay, TOTALS);
    expect(one?.share).toEqual([
      "Impact (Dec 5)",
      "0.6%",
      "6 seen in sample of all 1,000 trajectories · first seen Dec 5",
    ]);
    expect(one?.period).toEqual([
      "Impact (last 31 days)",
      "0.1%",
      "6 seen in sample of all 5,000 trajectories · Nov 30 – Dec 5",
    ]);
    expect(one?.report).toBe(
      "**Impact:** 0.6% of all trajectories on Dec 5: 6 seen in sample of all 1,000 trajectories; 6 seen in sample of all 5,000 trajectories in Nov 30 – Dec 5, 0.1%",
    );
  });

  it("says why there is nothing to compare with", () => {
    const nowOnly = buildDailyTotals([
      ["2026-12-03", 1],
      ["2026-12-04", 1],
      ["2026-12-05", 1],
    ]);
    expect(describeImpact(OLD, nowOnly)?.share[2]).toBe(
      "estimated 50 of all 3,000 trajectories (5 seen in sample) · no earlier days to compare with yet",
    );
    const noEstimateBefore = buildDailyTotals([
      ["2026-11-30", 0],
      ["2026-12-01", 0],
      ["2026-12-03", 1],
      ["2026-12-04", 1],
      ["2026-12-05", 1],
    ]);
    const shown = describeImpact(OLD, noEstimateBefore);
    expect(shown?.share[2]).toBe(
      "estimated 50 of all 3,000 trajectories (5 seen in sample) · earlier investigations have no impact to compare with",
    );
    expect(shown?.change).toBeNull();
    expect(shown?.report).not.toContain("vs");
  });

  it("names the latest result when the last three days have none, without a change", () => {
    const latest = buildDailyTotals([["2026-12-01", 1]]);
    const shown = describeImpact(OLD, latest);
    expect(shown?.share).toEqual([
      "Impact (latest, Dec 1)",
      "2.0%",
      "estimated 20 of all 1,000 trajectories (2 seen in sample) · no evaluated trajectories for 4d",
    ]);
    expect(shown?.share[1]).toBe(readCell(OLD, latest));
    // The period has that one result day: a second tile would say the same
    // 20 of 1,000 and the same 2.0% again, so the strip has one tile.
    expect(buildImpactTiles(shown?.impact as never)).toHaveLength(1);
    expect(shown?.report).toBe(
      "**Impact:** 2.0% of all trajectories on Dec 1, the latest day with evaluated trajectories: estimated 20 of all 1,000 trajectories (2 seen in sample); estimated 20 of all 1,000 trajectories (2 seen in sample) on Dec 1, 2.0%",
    );

    // A stale day is not compared, also when the days before it have an
    // estimate: 2.0% against 0% would be a change of 2 points.
    const withEarlier = describeImpact(
      OLD,
      buildDailyTotals([
        ["2026-11-20", 1],
        ["2026-12-01", 1],
      ]),
    );
    expect(typeof withEarlier?.impact.before).toBe("object");
    expect(withEarlier?.change).toBeNull();
    expect(withEarlier?.share[2]).toMatch(
      / · no evaluated trajectories for 4d$/,
    );
    expect(withEarlier?.report).not.toContain("vs");
  });

  it("rounds a count to a whole number, which the share is not computed from", () => {
    // 3.4 of 716 is 0.5%; the whole number 3 over 716 would be 0.4%.
    const totals: DailyTotals = {
      ...TOTALS,
      days: TOTALS.days.map((day) => ({ ...day, trajectories_scanned: 716 })),
    };
    const shown = describeImpact(
      {
        ...OLD,
        first_seen_at: "2026-12-05T06:00:00Z",
        daily: [buildInsightDay("2026-12-05", 3, 3.4)],
      },
      totals,
    );
    expect(shown?.share[1]).toBe("0.5%");
    expect(shown?.share[2]).toMatch(
      /^3 seen in sample of all 716 trajectories · /,
    );
    expect(formatShare(3.4 / 716)).toBe("0.5%");
    expect(formatShare(3 / 716)).not.toBe("0.5%");
  });

  it("has no impact when no scheduled investigation has a result, and reports the lifetime counts", () => {
    for (const totals of [null, buildDailyTotals([])]) {
      // The table of this state can count trajectories for every row: the
      // page of one insight shows no impact, although it has a lifetime
      // share.
      expect(OLD.estimated_share).not.toBeNull();
      expect(resolveInsightImpact(OLD, totals)).toBeNull();
      expect(formatImpactReportLine(OLD, totals)).toBe(
        "**Trajectories:** 42 trajectories seen in sample, estimated 310 across all trajectories",
      );
    }
  });

  it("says the estimate over the lifetime only when its rounded number differs from the sample count", () => {
    const insight = { ...OLD, trajectory_count: 32 };
    expect(
      formatLifetimeCounts({ ...insight, estimated_trajectory_count: 32.4 }),
    ).toBe("32 trajectories seen in sample");
    expect(
      formatLifetimeCounts({ ...insight, estimated_trajectory_count: 32.6 }),
    ).toBe(
      "32 trajectories seen in sample, estimated 33 across all trajectories",
    );
    expect(
      formatLifetimeCounts({ ...insight, estimated_trajectory_count: null }),
    ).toBe("32 trajectories seen in sample");
  });

  it("says the sample count, never zero, when the estimate rounds to zero", () => {
    const shown = describeImpact(
      {
        ...OLD,
        first_seen_at: "2026-12-04T06:00:00Z",
        daily: [buildInsightDay("2026-12-04", 2, 0.2)],
      },
      TOTALS,
    );
    expect(shown?.share).toEqual([
      "Impact (Dec 4–5)",
      "<0.1%",
      "2 seen in sample of all 2,000 trajectories · first seen Dec 4",
    ]);
    expect(shown?.period).toEqual([
      "Impact (last 31 days)",
      "<0.1%",
      "2 seen in sample of all 5,000 trajectories · Nov 30 – Dec 5",
    ]);
    expect(shown?.report).toBe(
      "**Impact:** <0.1% of all trajectories in Dec 4–5: 2 seen in sample of all 2,000 trajectories; 2 seen in sample of all 5,000 trajectories in Nov 30 – Dec 5, <0.1%",
    );
    expect(`${shown?.share} ${shown?.period} ${shown?.report}`).not.toContain(
      "about 0",
    );
  });

  it("names the days of the period its denominator covers", () => {
    // An early day with an investigation and no estimate is not counted.
    const totals: DailyTotals = {
      ...TOTALS,
      days: [
        {
          day: "2026-11-10",
          investigations: 1,
          share_investigations: 0,
          trajectories_scanned: 1000,
        },
        ...TOTALS.days,
      ],
    };
    const shown = describeImpact(OLD, totals);
    expect(shown?.period[2]).toBe(
      "estimated 70 of all 5,000 trajectories (7 seen in sample) · Nov 30 – Dec 5",
    );
    expect(
      buildInsightsTableModel([OLD], totals, "agent", undefined, "31d")
        .primaryHeader.range,
    ).toBe("Nov 30 – Dec 5");
  });

  it("says zero for an insight that was not seen", () => {
    const shown = describeImpact({ ...OLD, daily: [] }, TOTALS);
    expect(shown?.share).toEqual([
      "Impact (Dec 3–5)",
      "0%",
      "0 of all 3,000 trajectories · vs 0% in Nov 30 – Dec 1",
    ]);
    expect(shown?.change).toBeNull();
    expect(shown?.period).toEqual([
      "Impact (last 31 days)",
      "0%",
      "0 of all 5,000 trajectories · Nov 30 – Dec 5",
    ]);
    // "0 of all", as the tile: "0 seen in sample" alone would omit the
    // window's traffic.
    expect(shown?.report).toBe(
      "**Impact:** 0% of all trajectories in Dec 3–5 (vs 0% in Nov 30 – Dec 1): 0 of all 3,000 trajectories; 0 of all 5,000 trajectories in Nov 30 – Dec 5",
    );
  });

  it("has no impact for a resolved insight and for counts", () => {
    expect(resolveInsightImpact({ ...OLD, status: "RESOLVED" }, TOTALS)).toBe(
      null,
    );
    // "Now" has no share investigation: the tables count trajectories.
    const counts = buildDailyTotals([
      ["2026-12-03", 0],
      ["2026-12-04", 0],
    ]);
    expect(resolveInsightImpact(OLD, counts)).toBeNull();
    // The report then says the counts the header line of the page says.
    expect(formatImpactReportLine(OLD, counts)).toBe(
      "**Trajectories:** 42 trajectories seen in sample, estimated 310 across all trajectories",
    );
    expect(
      formatImpactReportLine(
        { ...OLD, estimated_trajectory_count: null, trajectory_count: 1 },
        counts,
      ),
    ).toBe("**Trajectories:** 1 trajectory seen in sample");
  });

  it("draws the last 14 days for an insight first seen within them, and marks the deployments of the days it draws", () => {
    // An old insight has the 31 days, and no legend without a deployment.
    const old = buildPerDayChart(OLD, TOTALS);
    expect(old.buckets.length).toBe(31);
    expect(old.legend).toEqual([]);
    expect(old.tableColumns).not.toContain("Deployments");

    // First seen on Dec 1, four days before the request: its own days.
    const young = buildPerDayChart(
      {
        ...OLD,
        first_seen_at: "2026-12-01T12:00:00Z",
        daily: [buildInsightDay("2026-12-04", 5, 50)],
      },
      TOTALS,
      [
        { deployed_at: "2026-12-03T17:12:00Z", revision: "16" },
        // Before the first day of the plot: not marked.
        { deployed_at: "2026-11-10T09:00:00Z", revision: "15" },
      ],
    );
    expect(young.buckets.length).toBe(14);
    expect(young.buckets[0]?.key).toBe("2026-11-22");
    expect(young.buckets.at(-1)?.key).toBe("2026-12-05");
    // The line at rest counts the days of the plot.
    expect(young.restReadout).toEqual([
      { label: "Highest", value: "5.0% on Dec 4" },
      { label: "Days seen", value: "1 of 5 days" },
    ]);
    const deployed = young.buckets.filter(
      (bucket) => (bucket.deployments?.length ?? 0) > 0,
    );
    expect(deployed.map((bucket) => bucket.key)).toEqual(["2026-12-03"]);
    expect(deployed[0]?.badge).toEqual({
      label: "revision 16",
      detail: "5:12 PM UTC",
    });
    expect(deployed[0]?.cells.at(-1)).toBe("revision 16 (5:12 PM UTC)");
    expect(young.buckets.at(-1)?.cells.at(-1)).toBe("—");
    expect(young.tableColumns.at(-1)).toBe("Deployments");
    expect(young.legend).toEqual([
      { label: "Impact", tone: "first" },
      { label: "Agent deployed", tone: "event" },
    ]);
  });

  it("names the chart per day by its unit, and says at rest what the tiles do not: the highest day and the days the insight was seen", () => {
    const shares = buildPerDayChart(OLD, TOTALS);
    expect(shares.heading).toBe("Impact per day");
    expect(shares.tableColumns[0]).toBe("Impact");
    // 20 of 1,000 on Dec 1 and 50 of 1,000 on Dec 4, of five result days.
    expect(shares.restReadout).toEqual([
      { label: "Highest", value: "5.0% on Dec 4" },
      { label: "Days seen", value: "2 of 5 days" },
    ]);
    // No fact repeats the days or the shares of the first tile.
    const tile = describeImpact(OLD, TOTALS);
    for (const fact of shares.restReadout) {
      expect(`${fact.label} ${fact.value}`).not.toContain("Dec 3–5");
      expect(`${fact.label} ${fact.value}`).not.toContain("Nov 30");
      expect(fact.value).not.toContain(tile?.share[1] ?? "");
    }
    // Of two days with the same share the newest is the peak.
    expect(
      buildPerDayChart(
        {
          ...OLD,
          daily: [
            buildInsightDay("2026-12-01", 2, 50),
            buildInsightDay("2026-12-04", 5, 50),
          ],
        },
        TOTALS,
      ).restReadout[0],
    ).toEqual({ label: "Highest", value: "5.0% on Dec 4" });

    const counts = buildPerDayChart(
      OLD,
      buildDailyTotals([
        ["2026-12-03", 0],
        ["2026-12-04", 0],
      ]),
    );
    expect(counts.heading).toBe("Trajectories per day");
    expect(counts.tableColumns).toEqual(["Evaluated trajectories"]);
    expect(counts.restReadout).toEqual([
      { label: "Highest", value: "5 evaluated on Dec 4" },
      { label: "Days seen", value: "1 of 2 days" },
    ]);

    // A resolved insight names its last day and the day it was resolved.
    expect(
      buildPerDayChart(
        {
          ...OLD,
          status: "RESOLVED",
          resolved_at: "2026-12-05T10:00:00Z",
        },
        TOTALS,
      ).restReadout,
    ).toEqual([
      { label: "Last seen", value: "Dec 4" },
      { label: "Resolved", value: "Dec 5" },
    ]);
  });
});
