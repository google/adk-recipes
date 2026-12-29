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
import { buildInsightDay } from "../__fixtures__/daily";
import {
  compareInsightRows,
  computeWindowPassRates,
  formatChangePoints,
  hasComparableBefore,
  isNewInsight,
  MIN_SHARE_CHANGE_POINTS,
  resolveComparisonWindows,
  resolveInsightFirstDay,
  resolveInsightPeriodBasis,
  resolveInsightUnit,
  resolveInsightWindows,
  resolveInsightWindowValue,
  resolveRateDifference,
  resolveShareDifference,
  type ShareTotalDay,
  type VerdictDay,
} from "../comparison-windows";
import { formatShare } from "../estimates";

const TODAY = "2026-12-05";

/** A day of `/api/daily`: sampled verdicts and, by default, the estimate
 *  for all trajectories at four times the sample. */
function buildDay(
  day: string,
  passed: number,
  failed: number,
  estimateFactor = 4,
): VerdictDay {
  return {
    day,
    trajectories_eval_passed: passed,
    trajectories_eval_failed: failed,
    estimated_trajectories_eval_passed: passed * estimateFactor,
    estimated_trajectories_eval_failed: failed * estimateFactor,
  };
}

/** A day of `daily_totals`; `shareInvestigations` 0 is a day without an
 *  estimate, as a selector agent has. */
function buildTotal(
  day: string,
  scanned: number,
  shareInvestigations = 4,
): ShareTotalDay {
  return {
    day,
    investigations: 4,
    share_investigations: shareInvestigations,
    trajectories_scanned: scanned,
  };
}

function listDays(window: { days: readonly { day: string }[] } | null) {
  return window?.days.map((day) => day.day);
}

describe("resolveComparisonWindows", () => {
  it("Now is the days of the last 3 that have a result", () => {
    const windows = resolveComparisonWindows(
      [
        buildDay("2026-12-02", 90, 10),
        buildDay("2026-12-03", 70, 30),
        // Dec 4 ran and judged nothing: it has no result.
        buildDay("2026-12-04", 0, 0),
        buildDay("2026-12-05", 10, 10),
      ],
      TODAY,
    );
    if (!windows) throw new Error("expected windows");
    expect(windows.latest).toBe(false);
    expect(windows.now.word).toBe("Now");
    expect(listDays(windows.now)).toEqual(["2026-12-03", "2026-12-05"]);
    // The header prints the first and last day with a result.
    expect(windows.now.range).toBe("Dec 3–5");
    expect(windows.now.startDay).toBe("2026-12-03");
    expect(windows.now.endDay).toBe("2026-12-05");
    // Summed before dividing: (70 + 10) / (100 + 20), not a mean of rates.
    expect(computeWindowPassRates(windows)).toEqual({
      now: 80 / 120,
      // Dec 2 is the day in front of Now.
      before: 0.9,
      estimated: true,
    });

    const oneDay = resolveComparisonWindows(
      [buildDay("2026-12-04", 9, 1)],
      TODAY,
    );
    expect(oneDay?.now.range).toBe("Dec 4");
    // Today is a parameter: the same rows read from another day give another
    // window, whatever the clock says.
    expect(
      resolveComparisonWindows([buildDay("2026-12-04", 9, 1)], "2026-12-06")
        ?.now.startDay,
    ).toBe("2026-12-04");
  });

  it("Now falls back to the newest result and is called Latest", () => {
    const windows = resolveComparisonWindows(
      [
        buildDay("2026-11-20", 90, 10),
        buildDay("2026-11-29", 60, 40),
        // Dec 2 is three days back: outside Dec 3–5.
        buildDay("2026-12-02", 0, 0),
      ],
      TODAY,
    );
    if (!windows) throw new Error("expected windows");
    expect(windows.latest).toBe(true);
    expect(windows.now.word).toBe("Latest");
    expect(windows.now.range).toBe("Nov 29");
    expect(listDays(windows.now)).toEqual(["2026-11-29"]);
    expect(computeWindowPassRates(windows).now).toBeCloseTo(0.6);
    // Before ends the day in front of the latest day.
    expect(windows.before?.startDay).toBe("2026-11-15");
    expect(windows.before?.endDay).toBe("2026-11-28");
    expect(listDays(windows.before)).toEqual(["2026-11-20"]);

    // No day with a result: no windows at all.
    expect(resolveComparisonWindows([], TODAY)).toBeNull();
    expect(
      resolveComparisonWindows([buildDay("2026-12-04", 0, 0)], TODAY),
    ).toBeNull();
    // A row dated after today cannot be a result of the past.
    expect(
      resolveComparisonWindows([buildDay("2026-12-06", 5, 5)], TODAY),
    ).toBeNull();
    // A "today" that names no day gives no windows, and does not throw.
    expect(
      resolveComparisonWindows([buildDay("2026-12-04", 5, 5)], "today"),
    ).toBeNull();
    expect(
      resolveComparisonWindows([buildDay("2026-12-04", 5, 5)], ""),
    ).toBeNull();
  });

  it("Before is the 14 days before Now", () => {
    const windows = resolveComparisonWindows(
      [
        // One day in front of the window: left out.
        buildDay("2026-11-18", 1, 999),
        buildDay("2026-11-20", 95, 5),
        buildDay("2026-12-01", 95, 5),
        buildDay("2026-12-03", 80, 20),
      ],
      TODAY,
    );
    if (!windows?.before) throw new Error("expected a Before window");
    expect(windows.before.word).toBe("Before");
    expect(windows.before.startDay).toBe("2026-11-19");
    expect(windows.before.endDay).toBe("2026-12-02");
    expect(listDays(windows.before)).toEqual(["2026-11-20", "2026-12-01"]);
    // The header prints the first and last day with a result, not the span.
    expect(windows.before.range).toBe("Nov 20 – Dec 1");
    expect(computeWindowPassRates(windows).before).toBeCloseTo(0.95);

    // Nothing in front of Now has a result: there is no Before window, so a
    // page leaves the column out.
    expect(
      resolveComparisonWindows([buildDay("2026-12-05", 8, 2)], TODAY)?.before,
    ).toBeNull();
  });

  it("two pass rates are compared on the same counters: estimates when both windows have them, else the sample", () => {
    const estimatedBoth = resolveComparisonWindows(
      [
        // The estimate weighs this day by its traffic: 900 of 1,000.
        buildDay("2026-12-03", 9, 1, 100),
        // No estimate on this day: left out of a window that has one.
        buildDay("2026-12-04", 1, 99, 0),
        buildDay("2026-11-25", 40, 10),
      ],
      TODAY,
    );
    if (!estimatedBoth) throw new Error("expected windows");
    expect(listDays(estimatedBoth.now)).toEqual(["2026-12-03", "2026-12-04"]);
    expect(computeWindowPassRates(estimatedBoth)).toEqual({
      now: 0.9,
      before: 0.8,
      estimated: true,
    });

    // Before has no estimate: both rates fall back to the sample, so an
    // estimate is never compared with a sample rate.
    const sampleBefore = resolveComparisonWindows(
      [
        buildDay("2026-12-03", 9, 1, 100),
        buildDay("2026-12-04", 1, 99, 0),
        buildDay("2026-11-25", 40, 10, 0),
      ],
      TODAY,
    );
    if (!sampleBefore) throw new Error("expected windows");
    expect(computeWindowPassRates(sampleBefore)).toEqual({
      now: 10 / 110,
      before: 0.8,
      estimated: false,
    });

    // The other way round, Now without an estimate and Before with one: the
    // sample again, for both.
    const sampleNow = resolveComparisonWindows(
      [buildDay("2026-12-04", 30, 20, 0), buildDay("2026-11-25", 4, 1, 100)],
      TODAY,
    );
    if (!sampleNow) throw new Error("expected windows");
    expect(computeWindowPassRates(sampleNow)).toEqual({
      now: 0.6,
      before: 0.8,
      estimated: false,
    });

    // No Before window: Now alone decides, and there is nothing to compare.
    const alone = resolveComparisonWindows(
      [buildDay("2026-12-04", 9, 1, 100)],
      TODAY,
    );
    if (!alone) throw new Error("expected windows");
    expect(computeWindowPassRates(alone)).toEqual({
      now: 0.9,
      before: null,
      estimated: true,
    });
    const aloneSampled = resolveComparisonWindows(
      [buildDay("2026-12-04", 9, 1, 0)],
      TODAY,
    );
    if (!aloneSampled) throw new Error("expected windows");
    expect(computeWindowPassRates(aloneSampled)).toEqual({
      now: 0.9,
      before: null,
      estimated: false,
    });
  });
});

describe("insight windows", () => {
  const TOTALS = [
    buildTotal("2026-11-25", 22000),
    buildTotal("2026-12-03", 2044),
    buildTotal("2026-12-04", 1547),
    buildTotal("2026-12-05", 1100),
  ];

  it("an insight younger than Now is measured from its first day", () => {
    const windows = resolveInsightWindows(TOTALS, TODAY);
    if (!windows?.before) throw new Error("expected both windows");
    expect(windows.now.range).toBe("Dec 3–5");
    expect(windows.before.range).toBe("Nov 25");
    expect(resolveInsightUnit(windows)).toBe("share");

    const old = [
      {
        day: "2026-11-25",
        trajectory_count: 298,
        estimated_trajectory_count: 320,
      },
      {
        day: "2026-12-03",
        trajectory_count: 67,
        estimated_trajectory_count: 73.2,
      },
      {
        day: "2026-12-04",
        trajectory_count: 12,
        estimated_trajectory_count: 16.6,
      },
    ];
    const oldNow = resolveInsightWindowValue(
      windows.now,
      "share",
      old,
      "2026-11-05",
    );
    // A day of the window without a point counts as zero: 89.8 / 4,691.
    expect(oldNow.value).toBeCloseTo(89.8 / 4691);
    expect(oldNow.measuredDays).toBeNull();
    expect(
      resolveInsightWindowValue(windows.before, "share", old, "2026-11-05")
        .value,
    ).toBeCloseTo(320 / 22000);
    expect(isNewInsight(windows, "2026-11-05", true)).toBe(false);

    // First seen on Dec 4: Dec 3 is left out of both sums.
    const young = [
      {
        day: "2026-12-04",
        trajectory_count: 5,
        estimated_trajectory_count: 6.9,
      },
      {
        day: "2026-12-05",
        trajectory_count: 30,
        estimated_trajectory_count: 37.4,
      },
    ];
    const youngNow = resolveInsightWindowValue(
      windows.now,
      "share",
      young,
      "2026-12-04",
    );
    expect(youngNow.value).toBeCloseTo(44.3 / 2647);
    expect(youngNow.measuredDays).toBe(2);
    expect(
      resolveInsightWindowValue(windows.now, "share", young, "2026-12-05")
        .measuredDays,
    ).toBe(1);
    // It did not exist before: no value, not a zero.
    expect(
      resolveInsightWindowValue(windows.before, "share", young, "2026-12-04"),
    ).toEqual({ value: null, measuredDays: null });
    expect(isNewInsight(windows, "2026-12-04", true)).toBe(true);
    // First seen on the first day of Now: new, and no day is cut.
    expect(isNewInsight(windows, "2026-12-03", true)).toBe(true);
    expect(
      resolveInsightWindowValue(windows.now, "share", young, "2026-12-03")
        .measuredDays,
    ).toBeNull();
    // A resolved insight is never new.
    expect(isNewInsight(windows, "2026-12-05", false)).toBe(false);
  });

  it("an insight first seen after the window, or on days without a share, has no value and no count of days", () => {
    // The monitoring paused: the newest result is Nov 29. An on-demand
    // investigation finds an insight on Dec 5, after the Latest window.
    const paused = resolveInsightWindows(
      [buildTotal("2026-11-20", 900), buildTotal("2026-11-29", 1000)],
      TODAY,
    );
    if (!paused?.before) throw new Error("expected both windows");
    expect(paused.latest).toBe(true);
    const point = [
      {
        day: "2026-12-05",
        trajectory_count: 3,
        estimated_trajectory_count: 4,
      },
    ];
    for (const window of [paused.now, paused.before]) {
      for (const unit of ["share", "reviewed"] as const) {
        expect(
          resolveInsightWindowValue(window, unit, point, "2026-12-05"),
        ).toEqual({ value: null, measuredDays: null });
      }
    }
    // It is new all the same: first seen after the first day of the window.
    expect(isNewInsight(paused, "2026-12-05", true)).toBe(true);

    // Dec 3 has a share investigation, Dec 4 has none. An insight first seen
    // on Dec 4 lived only on a day nothing was scanned for a share: no
    // value, and no "1 day" under a dash.
    const mixed = resolveInsightWindows(
      [buildTotal("2026-12-03", 2044), buildTotal("2026-12-04", 0, 0)],
      TODAY,
    );
    if (!mixed) throw new Error("expected windows");
    expect(
      resolveInsightWindowValue(
        mixed.now,
        "share",
        [
          {
            day: "2026-12-04",
            trajectory_count: 9,
            estimated_trajectory_count: null,
          },
        ],
        "2026-12-04",
      ),
    ).toEqual({ value: null, measuredDays: null });
  });

  it("without estimates the unit is trajectories reviewed", () => {
    const points = [
      {
        day: "2026-11-30",
        trajectory_count: 4,
        estimated_trajectory_count: null,
      },
      {
        day: "2026-12-04",
        trajectory_count: 9,
        estimated_trajectory_count: null,
      },
      {
        day: "2026-12-05",
        trajectory_count: 2,
        estimated_trajectory_count: null,
      },
    ];
    const selector = resolveInsightWindows(
      [
        buildTotal("2026-11-30", 0, 0),
        buildTotal("2026-12-04", 0, 0),
        buildTotal("2026-12-05", 0, 0),
      ],
      TODAY,
    );
    if (!selector?.before) throw new Error("expected both windows");
    expect(resolveInsightUnit(selector)).toBe("reviewed");
    // Counts over 3 days and over 14 days cannot be compared.
    expect(hasComparableBefore(selector)).toBe(false);
    // Whole counts, not shares. A table of counts has no Before, so only
    // Now is counted.
    expect(
      resolveInsightWindowValue(selector.now, "reviewed", points, null).value,
    ).toBe(11);

    // The unit follows Now alone. Estimates now, none before: shares, and
    // no Before to compare them with.
    const mixed = resolveInsightWindows(
      [buildTotal("2026-11-30", 0, 0), buildTotal("2026-12-04", 1547)],
      TODAY,
    );
    if (!mixed?.before) throw new Error("expected both windows");
    expect(resolveInsightUnit(mixed)).toBe("share");
    expect(hasComparableBefore(mixed)).toBe(false);

    // Estimates before, none now: counts, and no Before either.
    const lost = resolveInsightWindows(
      [buildTotal("2026-11-30", 1547), buildTotal("2026-12-04", 0, 0)],
      TODAY,
    );
    if (!lost?.before) throw new Error("expected both windows");
    expect(resolveInsightUnit(lost)).toBe("reviewed");
    expect(hasComparableBefore(lost)).toBe(false);

    // Estimates in both windows: shares that can be compared.
    const both = resolveInsightWindows(
      [buildTotal("2026-11-30", 1547), buildTotal("2026-12-04", 1547)],
      TODAY,
    );
    if (!both) throw new Error("expected windows");
    expect(resolveInsightUnit(both)).toBe("share");
    expect(hasComparableBefore(both)).toBe(true);

    // No Before window at all does not take the share away.
    const fresh = resolveInsightWindows(
      [buildTotal("2026-12-05", 1100)],
      TODAY,
    );
    if (!fresh) throw new Error("expected windows");
    expect(fresh.before).toBeNull();
    expect(resolveInsightUnit(fresh)).toBe("share");
    expect(hasComparableBefore(fresh)).toBe(false);

    // A day without a share investigation is left out of a share, in the
    // numerator and in the denominator.
    const partial = resolveInsightWindows(
      [buildTotal("2026-12-04", 999, 0), buildTotal("2026-12-05", 1000)],
      TODAY,
    );
    if (!partial) throw new Error("expected windows");
    expect(
      resolveInsightWindowValue(
        partial.now,
        "share",
        [
          {
            day: "2026-12-04",
            trajectory_count: 9,
            estimated_trajectory_count: null,
          },
          {
            day: "2026-12-05",
            trajectory_count: 2,
            estimated_trajectory_count: 50,
          },
        ],
        null,
      ).value,
    ).toBeCloseTo(0.05);

    // A listed day always has an investigation with a result; a row without
    // one is not a result day.
    expect(
      resolveInsightWindows(
        [{ ...buildTotal("2026-12-05", 10), investigations: 0 }],
        TODAY,
      ),
    ).toBeNull();
  });

  it("the first day of an insight is the UTC day it was first seen, or else created", () => {
    expect(
      resolveInsightFirstDay({
        first_seen_at: "2026-12-03T23:30:00-02:00",
        created_at: "2026-12-01T00:00:00Z",
      }),
    ).toBe("2026-12-04");
    expect(
      resolveInsightFirstDay({
        first_seen_at: null,
        created_at: "2026-12-01T10:00:00Z",
      }),
    ).toBe("2026-12-01");
    expect(resolveInsightFirstDay({})).toBeNull();
  });
});

describe("compareInsightRows", () => {
  it("sorts by Now, then Before, then the latest update, then the id, with missing values last", () => {
    const rows = [
      { id: "e", now: null, before: 0.5, updatedAt: null },
      { id: "z", now: 0, before: null, updatedAt: null },
      { id: "c", now: 0.02, before: null, updatedAt: "2026-12-01T00:00:00Z" },
      { id: "a", now: 0.041, before: null, updatedAt: null },
      { id: "d", now: 0.02, before: null, updatedAt: "2026-12-04T00:00:00Z" },
      { id: "b", now: 0.02, before: 0.011, updatedAt: null },
      { id: "g", now: Number.NaN, before: null, updatedAt: null },
      // Ids tie in code-unit order: an upper-case letter before a lower-case.
      { id: "Z", now: null, before: null, updatedAt: null },
      { id: "f", now: null, before: null, updatedAt: "not a date" },
    ];
    expect(rows.sort(compareInsightRows).map((row) => row.id)).toEqual([
      "a",
      "b",
      "d",
      "c",
      "z",
      "e",
      "Z",
      "f",
      "g",
    ]);
  });
});

describe("resolveRateDifference", () => {
  it("is the signed difference of the rounded percents and is hidden under 2 points", () => {
    expect(resolveRateDifference(0.8, 0.95)).toBe(-15);
    expect(resolveRateDifference(0.906, 0.884)).toBe(3);
    // 80.4% and 81.4% print as 80% and 81%: one point, not shown.
    expect(resolveRateDifference(0.804, 0.814)).toBeNull();
    expect(resolveRateDifference(0.8, 0.8)).toBeNull();
    expect(resolveRateDifference(null, 0.8)).toBeNull();
    expect(resolveRateDifference(0.8, null)).toBeNull();
    expect(resolveRateDifference(Number.NaN, 0.8)).toBeNull();
    expect(resolveRateDifference(Number.POSITIVE_INFINITY, 0.8)).toBeNull();
    expect(resolveRateDifference(0.8, Number.NEGATIVE_INFINITY)).toBeNull();
  });
});

describe("resolveShareDifference", () => {
  it("takes the points between the two shares as they are printed, in exact tenths", () => {
    // 1.6% and 2.1%.
    expect(resolveShareDifference(0.0162, 0.0214)).toBe(-0.5);
    // 0.34% prints as 0.3% and 0.06% as "<0.1%", which counts as zero.
    expect(resolveShareDifference(0.0034, 0.0006)).toBe(0.3);
    expect(resolveShareDifference(0.0006, 0.0004)).toBe(0);
    // From 10% a share is a whole percent: 11% and 2.2%.
    expect(resolveShareDifference(0.1123, 0.0221)).toBe(8.8);
    expect(resolveShareDifference(0.126, 0.104)).toBe(3);
    // 9.96% prints as 10%.
    expect(resolveShareDifference(0.0996, 0.05)).toBe(5);
    // Never above 100%, and nothing below zero.
    expect(resolveShareDifference(1.4, 0)).toBe(100);
    expect(resolveShareDifference(0, 0)).toBe(0);
    expect(resolveShareDifference(-0.1, 0.02)).toBe(-2);
  });

  it("rounds a half tenth as the printed percent does", () => {
    // 3 of 2,000 is 0.15%, which prints as "0.1%", not as 0.2%.
    expect(formatShare(3 / 2000)).toBe("0.1%");
    expect(resolveShareDifference(3 / 2000, 0)).toBe(0.1);
    // 9 of 2,000 against 4 of 2,000: the difference of the two printed
    // percents, which is under the smallest change with a direction.
    const points = resolveShareDifference(9 / 2000, 4 / 2000);
    expect(points).toBe(
      Math.round(
        (Number.parseFloat(formatShare(9 / 2000)) -
          Number.parseFloat(formatShare(4 / 2000))) *
          10,
      ) / 10,
    );
    expect(points).toBe(0.2);
    expect(Math.abs(points ?? 1)).toBeLessThan(MIN_SHARE_CHANGE_POINTS);
  });

  it("has no difference without both shares", () => {
    expect(resolveShareDifference(null, 0.02)).toBeNull();
    expect(resolveShareDifference(0.02, null)).toBeNull();
    expect(resolveShareDifference(Number.NaN, 0.02)).toBeNull();
    expect(resolveShareDifference(0.02, Number.POSITIVE_INFINITY)).toBeNull();
  });

  it("formats points with one decimal under 10 and whole from 10 on", () => {
    expect(formatChangePoints(0.5)).toBe("0.5 pts");
    expect(formatChangePoints(7)).toBe("7.0 pts");
    expect(formatChangePoints(9.9)).toBe("9.9 pts");
    expect(formatChangePoints(10)).toBe("10 pts");
    expect(formatChangePoints(12.4)).toBe("12 pts");
    expect(MIN_SHARE_CHANGE_POINTS).toBe(0.3);
  });
});

describe("resolveInsightPeriodBasis", () => {
  const day = (
    key: string,
    shareInvestigations: number,
    scanned: number,
  ): ShareTotalDay => ({
    day: key,
    investigations: 1,
    share_investigations: shareInvestigations,
    trajectories_scanned: scanned,
  });
  const days = [
    day("2026-11-20", 1, 1000),
    // A day without a share investigation: not counted for a share.
    day("2026-11-25", 0, 500),
    day("2026-12-04", 1, 2000),
    day("2026-12-05", 1, 1000),
  ];

  it("gives every insight the same denominator, whatever its first day", () => {
    const old = resolveInsightPeriodBasis(days, "share", [
      buildInsightDay("2026-11-20", 4, 40),
      buildInsightDay("2026-11-25", 9, null),
      buildInsightDay("2026-12-05", 2, 20),
    ]);
    expect(old).toEqual({
      estimated: 60,
      scanned: 4000,
      reviewed: 6,
      share: 60 / 4000,
      activeDays: 2,
      resultDays: 3,
    });
    // Seen on the last day only: the same 4,000 trajectories.
    const young = resolveInsightPeriodBasis(days, "share", [
      buildInsightDay("2026-12-05", 3, 30),
    ]);
    expect(young.scanned).toBe(old.scanned);
    expect(young.share).toBe(30 / 4000);
    // The share and the estimate are proportional: one order.
    expect(old.estimated / young.estimated).toBeCloseTo(
      (old.share ?? 0) / (young.share ?? 1),
    );
    // A day reviewed without an estimate counts as a day seen.
    expect(
      resolveInsightPeriodBasis(days, "share", [
        buildInsightDay("2026-12-04", 1, null),
      ]),
    ).toMatchObject({ estimated: 0, reviewed: 1, share: 0, activeDays: 1 });
    expect(resolveInsightPeriodBasis(days, "share", [])).toMatchObject({
      estimated: 0,
      reviewed: 0,
      share: 0,
      activeDays: 0,
      resultDays: 3,
    });
  });

  it("counts reviewed trajectories on every day, without a share", () => {
    expect(
      resolveInsightPeriodBasis(days, "reviewed", [
        buildInsightDay("2026-11-20", 4, 40),
        buildInsightDay("2026-11-25", 9, null),
        buildInsightDay("2026-12-01", 7, 70),
      ]),
    ).toEqual({
      estimated: 0,
      scanned: 0,
      reviewed: 13,
      share: null,
      activeDays: 2,
      resultDays: 4,
    });
    // A day without an investigation is no result day.
    expect(
      resolveInsightPeriodBasis(
        [...days, { ...day("2026-12-06", 0, 0), investigations: 0 }],
        "reviewed",
        [buildInsightDay("2026-12-06", 3, null)],
      ),
    ).toMatchObject({ reviewed: 0, activeDays: 0, resultDays: 4 });
    // Nothing scanned: no share.
    expect(
      resolveInsightPeriodBasis([day("2026-12-05", 1, 0)], "share", []).share,
    ).toBeNull();
  });
});
