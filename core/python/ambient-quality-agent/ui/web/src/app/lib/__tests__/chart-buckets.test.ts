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

import {
  buildDayBuckets,
  buildWeekBuckets,
  computeBucketRate,
  resolveCountAxis,
  resolveRateAxis,
  resolveShareAxis,
  roundTenth,
} from "../chart-buckets";

// A Saturday.
const NOW = new Date("2026-12-05T09:00:00Z");

function listLabels(axis: { ticks: readonly { label: string }[] }): string[] {
  return axis.ticks.map((tick) => tick.label);
}

describe("chart axes", () => {
  it("resolveRateAxis starts at 40% from 45% up and at 0% below", () => {
    const usual = resolveRateAxis([0.95, null, 0.45, 0.8]);
    expect(listLabels(usual)).toEqual(["40%", "60%", "80%", "100%"]);
    expect(usual.bottom).toBe(0.4);
    expect(usual.top).toBe(1);
    expect(usual.startLabel).toBe("40%");

    const low = resolveRateAxis([0.95, 0.449]);
    expect(listLabels(low)).toEqual(["0%", "33%", "67%", "100%"]);
    expect(low.bottom).toBe(0);
    expect(low.startLabel).toBe("0%");

    // No result at all keeps the usual axis; there is nothing to show lower.
    expect(resolveRateAxis([null, null]).startLabel).toBe("40%");
    expect(resolveRateAxis([]).ticks).toHaveLength(4);
  });

  it("resolveCountAxis returns four whole ticks with a top of at least 3", () => {
    expect(listLabels(resolveCountAxis(0))).toEqual(["0", "1", "2", "3"]);
    expect(listLabels(resolveCountAxis(1))).toEqual(["0", "1", "2", "3"]);
    expect(listLabels(resolveCountAxis(4))).toEqual(["0", "2", "4", "6"]);
    expect(resolveCountAxis(15).top).toBe(15);
    expect(resolveCountAxis(16).top).toBe(30);
    expect(resolveCountAxis(151).top).toBe(300);
    expect(listLabels(resolveCountAxis(1101))).toEqual([
      "0",
      "400",
      "800",
      "1,200",
    ]);
    // Not a finite number (a sum over a missing counter, the largest of an
    // empty list): the smallest axis, and the call returns.
    for (const max of [
      Number.NaN,
      Number.NEGATIVE_INFINITY,
      Number.POSITIVE_INFINITY,
      -4,
    ]) {
      expect(listLabels(resolveCountAxis(max)), String(max)).toEqual([
        "0",
        "1",
        "2",
        "3",
      ]);
    }
    for (const max of [0, 2, 7, 13, 29, 31, 149, 2044, 21721]) {
      const axis = resolveCountAxis(max);
      expect(axis.ticks, String(max)).toHaveLength(4);
      expect(axis.top, String(max)).toBeGreaterThanOrEqual(Math.max(3, max));
      for (const tick of axis.ticks) {
        expect(Number.isInteger(tick.value), `${max}: ${tick.value}`).toBe(
          true,
        );
      }
    }
  });

  it("resolveShareAxis picks a top that holds the largest share and never passes 100%", () => {
    expect(listLabels(resolveShareAxis(0.0019))).toEqual([
      "0%",
      "0.1%",
      "0.2%",
      "0.3%",
    ]);
    expect(listLabels(resolveShareAxis(0.013))).toEqual([
      "0%",
      "0.5%",
      "1.0%",
      "1.5%",
    ]);
    expect(listLabels(resolveShareAxis(0.041))).toEqual([
      "0%",
      "2%",
      "4%",
      "6%",
    ]);
    expect(listLabels(resolveShareAxis(0.9))).toEqual([
      "0%",
      "30%",
      "60%",
      "90%",
    ]);
    expect(listLabels(resolveShareAxis(0.95))).toEqual([
      "0%",
      "33%",
      "67%",
      "100%",
    ]);
    // 0.009 * 100 is a hair above 0.9 in floating point; the top stays 0.9%.
    expect(listLabels(resolveShareAxis(0.009)).at(-1)).toBe("0.9%");
    expect(resolveShareAxis(1.4).top).toBe(1);
    expect(resolveShareAxis(0).top).toBeCloseTo(0.003);
    expect(listLabels(resolveShareAxis(Number.NaN))).toEqual([
      "0%",
      "33%",
      "67%",
      "100%",
    ]);
  });
});

describe("calendar buckets", () => {
  it("buildDayBuckets returns one labeled bucket per UTC day and keeps a day without a row empty", () => {
    const buckets = buildDayBuckets(
      [
        { day: "2026-12-03", value: 7 },
        { day: "2026-11-01", value: 99 },
      ],
      { span: 3, now: NOW },
    );
    expect(buckets).toEqual([
      {
        key: "2026-12-03",
        label: "Dec 3",
        row: { day: "2026-12-03", value: 7 },
      },
      { key: "2026-12-04", label: "Dec 4", row: null },
      { key: "2026-12-05", label: "Dec 5", row: null },
    ]);
  });

  it("buildWeekBuckets sums a UTC week and keeps a week without a result empty", () => {
    const weeks = buildWeekBuckets(
      [
        // Monday Nov 16 and Sunday Nov 22 are one week.
        { day: "2026-11-16", passed: 90, failed: 10 },
        { day: "2026-11-22", passed: 10, failed: 90 },
        // Monday Nov 23 opens the next one; nothing ran in the week of Nov 30.
        { day: "2026-11-23", passed: 3, failed: 1 },
        // Outside the span: dropped, not folded into the first week.
        { day: "2026-10-01", passed: 500, failed: 0 },
      ],
      { span: 20, now: NOW },
    );
    expect(
      weeks.map((week) => ({
        key: week.key,
        label: week.label,
        days: week.rows.map((row) => row.day),
        rate: computeBucketRate(week.rows),
      })),
    ).toEqual([
      // Summed before dividing: 100 of 200, not the mean of 90% and 10%.
      {
        key: "2026-11-16",
        label: "Nov 16–22",
        days: ["2026-11-16", "2026-11-22"],
        rate: 0.5,
      },
      {
        key: "2026-11-23",
        label: "Nov 23–29",
        days: ["2026-11-23"],
        rate: 0.75,
      },
      // The current week ends today, Saturday Dec 5: its label names no day
      // that has not come.
      { key: "2026-11-30", label: "Nov 30 – Dec 5", days: [], rate: null },
    ]);
  });

  it("buildWeekBuckets names only the days of the span in its first and last week", () => {
    // 10 days end on Saturday Dec 5: the span starts on Thursday Nov 26,
    // inside the week of Monday Nov 23.
    const weeks = buildWeekBuckets([], { span: 10, now: NOW });
    expect(weeks.map((week) => [week.key, week.label])).toEqual([
      ["2026-11-23", "Nov 26–29"],
      ["2026-11-30", "Nov 30 – Dec 5"],
    ]);
  });
});

describe("roundTenth", () => {
  it("keeps one decimal at most", () => {
    expect(roundTenth(12.34)).toBe(12.3);
    expect(roundTenth(12.35)).toBe(12.4);
    expect(roundTenth(7)).toBe(7);
    expect(roundTenth(-0.04)).toBe(-0);
  });
});
