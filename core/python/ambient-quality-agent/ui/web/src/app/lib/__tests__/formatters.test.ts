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
  formatAquaDate,
  formatAquaDuration,
  formatAquaNumber,
  formatDayRange,
  formatInRange,
  formatUtcDay,
  formatWindow as formatWindowAt,
  formatWindowSpan,
} from "../formatters";

const NOW = Date.parse("2026-12-04T19:00:00Z");

/** `formatWindow` on the clock of these tests, so no label depends on the
 *  day the tests run. */
function formatWindow(
  start: string | null | undefined,
  end: string | null | undefined,
  options: { dueAt?: string | null } = {},
): string {
  return formatWindowAt(start, end, { ...options, now: NOW });
}

describe("formatters", () => {
  it("formats relative dates under 24h and short dates beyond 24h", () => {
    expect(formatAquaDate("2026-12-04T18:59:30Z", "relative", NOW, "UTC")).toBe(
      "30s ago",
    );
    expect(formatAquaDate("2026-12-04T18:45:00Z", "relative", NOW, "UTC")).toBe(
      "15m ago",
    );
    expect(formatAquaDate("2026-12-04T14:00:00Z", "relative", NOW, "UTC")).toBe(
      "5h ago",
    );
    expect(formatAquaDate("2026-12-04T20:30:00Z", "relative", NOW, "UTC")).toBe(
      "just now",
    );
    expect(formatAquaDate("2026-12-02T19:00:00Z", "relative", NOW, "UTC")).toBe(
      "Dec 2, 7:00 PM",
    );
    expect(formatAquaDate("2025-12-03T19:00:00Z", "short", NOW, "UTC")).toBe(
      "Dec 3, 2025, 7:00 PM",
    );
    expect(formatAquaDate("2026-12-03T19:00:28Z", "full", NOW, "UTC")).toBe(
      "Dec 3, 7:00:28 PM UTC",
    );
    expect(formatAquaDate("2025-12-03T19:00:28Z", "full", NOW, "UTC")).toBe(
      "Dec 3, 2025, 7:00:28 PM UTC",
    );
    expect(formatAquaDate(null, "relative", NOW, "UTC")).toBe("—");
    expect(formatAquaDate("not-a-date", "short", NOW, "UTC")).toBe("—");
  });

  it("formats the age of a Date up to the last second under 24h, and the instant from 24h on", () => {
    const formatAged = (ageMs: number, mode: "relative" | "short") =>
      formatAquaDate(new Date(NOW - ageMs), mode, NOW, "UTC");
    expect(formatAged(2_000, "relative")).toBe("just now");
    expect(formatAged(45_000, "relative")).toBe("45s ago");
    expect(formatAged(5 * 60_000, "relative")).toBe("5m ago");
    expect(formatAged(18 * 3_600_000, "relative")).toBe("18h ago");
    expect(formatAged(24 * 3_600_000 - 1_000, "relative")).toBe("23h ago");
    // From 24 hours on: the instant, as the "short" mode prints it.
    for (const [ageMs, text] of [
      [86_400_000, "Dec 3, 7:00 PM"],
      [2 * 86_400_000, "Dec 2, 7:00 PM"],
      [13 * 86_400_000, "Nov 21, 7:00 PM"],
    ] as const) {
      expect(formatAged(ageMs, "relative")).toBe(text);
      expect(formatAged(ageMs, "short")).toBe(text);
    }
  });

  it("formats durations cleanly as seconds, m s, and h m", () => {
    expect(formatAquaDuration(0)).toBe("0s");
    expect(formatAquaDuration(0.4)).toBe("<1s");
    expect(formatAquaDuration(42)).toBe("42s");
    expect(formatAquaDuration(336)).toBe("5m 36s");
    expect(formatAquaDuration(300)).toBe("5m");
    expect(formatAquaDuration(4320)).toBe("1h 12m");
    expect(formatAquaDuration(7200)).toBe("2h");
    expect(formatAquaDuration(-5)).toBe("—");
    expect(formatAquaDuration(null)).toBe("—");
  });

  it("formats grouped integers, and percentages", () => {
    expect(formatAquaNumber(21721)).toBe("21,721");
    expect(formatAquaNumber(0)).toBe("0");
    expect(formatAquaNumber(0.742, "percent")).toBe("74%");
    expect(formatAquaNumber(undefined)).toBe("—");
    expect(formatAquaNumber(Number.NaN)).toBe("—");
  });

  it("formatDayRange prints one day, one month and two months", () => {
    const now = Date.parse("2026-12-12T00:00:00Z");
    expect(formatUtcDay("2026-12-04", now)).toBe("Dec 4");
    expect(formatUtcDay("not-a-day", now)).toBe("not-a-day");
    expect(formatDayRange("2026-12-04", "2026-12-04", now)).toBe("Dec 4");
    expect(formatDayRange("2026-12-02", "2026-12-04", now)).toBe("Dec 2–4");
    expect(formatDayRange("2026-11-18", "2026-12-01", now)).toBe(
      "Nov 18 – Dec 1",
    );
    // The same month of another year is two months, not a range of day numbers.
    expect(formatDayRange("2025-12-30", "2026-12-02", now)).toBe(
      "Dec 30 – Dec 2",
    );
  });

  it("names the year of a date more than about eleven months from now, and of no nearer one", () => {
    const now = Date.parse("2027-01-02T12:00:00Z");
    // Across a new year a near date has no year: it can be of one year only.
    expect(formatUtcDay("2026-12-28", now)).toBe("Dec 28");
    expect(formatAquaDate("2026-12-30T10:00:00Z", "short", now, "UTC")).toBe(
      "Dec 30, 10:00 AM",
    );
    expect(formatDayRange("2026-12-28", "2027-01-04", now)).toBe(
      "Dec 28 – Jan 4",
    );
    // An older date names its year, in every form.
    expect(formatUtcDay("2025-12-04", now)).toBe("Dec 4, 2025");
    expect(formatAquaDate("2025-12-09T15:34:00Z", "short", now, "UTC")).toBe(
      "Dec 9, 2025, 3:34 PM",
    );
    expect(formatDayRange("2025-12-02", "2025-12-04", now)).toBe(
      "Dec 2–4, 2025",
    );
    expect(formatDayRange("2025-11-18", "2025-12-01", now)).toBe(
      "Nov 18 – Dec 1, 2025",
    );
    expect(formatDayRange("2024-12-28", "2025-01-04", now)).toBe(
      "Dec 28, 2024 – Jan 4, 2025",
    );
    expect(
      formatWindowAt("2025-12-04T06:00:00Z", "2025-12-04T12:00:00Z", { now }),
    ).toBe("Dec 4, 2025, 6 AM – 12 PM");
    expect(
      formatWindowAt("2025-11-28T00:00:00Z", "2025-12-05T00:00:00Z", { now }),
    ).toBe("Nov 28 – Dec 5, 2025 · 7 days");
    expect(
      formatWindowAt(null, null, { dueAt: "2026-12-31T23:30:00Z", now }),
    ).toBe("Due Dec 31, 11:30 PM");
    // A day is "on", a range is "in".
    expect(formatInRange("Dec 30")).toBe("on Dec 30");
    expect(formatInRange("Nov 25 – Dec 8")).toBe("in Nov 25 – Dec 8");
    expect(formatInRange("Dec 4–6")).toBe("in Dec 4–6");
  });

  it("decides the year by the UTC day, with one answer for a day, its moments and both ends of a window", () => {
    // Feb 6, 2026 is 330 UTC days before this clock, Feb 5 is 331.
    const now = Date.parse("2027-01-02T10:00:00Z");
    expect(formatUtcDay("2026-02-06", now)).toBe("Feb 6");
    expect(formatAquaDate("2026-02-06T01:00:00Z", "short", now, "UTC")).toBe(
      "Feb 6, 1:00 AM",
    );
    expect(formatAquaDate("2026-02-06T23:00:00Z", "short", now, "UTC")).toBe(
      "Feb 6, 11:00 PM",
    );
    expect(formatUtcDay("2026-02-05", now)).toBe("Feb 5, 2026");
    expect(formatAquaDate("2026-02-05T23:00:00Z", "short", now, "UTC")).toBe(
      "Feb 5, 2026, 11:00 PM",
    );
    // A window over midnight decides once, by its last day.
    expect(
      formatWindowAt("2026-02-05T18:00:00Z", "2026-02-06T00:00:00Z", { now }),
    ).toBe("Feb 5, 6 PM – Feb 6, 12 AM");
    expect(
      formatWindowAt("2026-02-04T18:00:00Z", "2026-02-05T00:00:00Z", { now }),
    ).toBe("Feb 4, 2026, 6 PM – Feb 5, 2026, 12 AM");
    expect(
      formatWindowAt("2025-12-31T18:00:00Z", "2026-01-01T00:00:00Z", { now }),
    ).toBe("Dec 31, 2025, 6 PM – Jan 1, 2026, 12 AM");
    // The form with seconds follows the same rule.
    expect(formatAquaDate("2026-12-09T20:02:38Z", "seconds", now, "UTC")).toBe(
      "Dec 9, 8:02:38 PM",
    );
    expect(formatAquaDate("2025-11-09T20:02:38Z", "seconds", now, "UTC")).toBe(
      "Nov 9, 2025, 8:02:38 PM",
    );
  });

  it("formatWindow prints the five window forms in UTC, and whole UTC days as days", () => {
    // 1. Inside one UTC day, full hours. A local reading of these instants
    //    would shift the hours; the label is UTC whatever the time zone.
    expect(formatWindow("2026-12-04T06:00:00Z", "2026-12-04T12:00:00Z")).toBe(
      "Dec 4, 6 AM – 12 PM",
    );
    expect(
      formatWindow("2026-12-04T08:00:00+02:00", "2026-12-04T14:00:00+02:00"),
    ).toBe("Dec 4, 6 AM – 12 PM");
    expect(formatWindow("2026-12-03T00:00:00Z", "2026-12-03T06:00:00Z")).toBe(
      "Dec 3, 12 AM – 6 AM",
    );
    // 2. Inside one UTC day, with minutes: each time names AM or PM, as a
    //    window of full hours does.
    expect(formatWindow("2026-12-04T06:15:00Z", "2026-12-04T06:30:00Z")).toBe(
      "Dec 4, 6:15 AM – 6:30 AM",
    );
    expect(formatWindow("2026-12-04T06:00:00Z", "2026-12-04T06:30:00Z")).toBe(
      "Dec 4, 6:00 AM – 6:30 AM",
    );
    expect(formatWindow("2026-12-05T10:57:00Z", "2026-12-05T16:57:00Z")).toBe(
      "Dec 5, 10:57 AM – 4:57 PM",
    );

    // 3. Across midnight, under 48 hours.
    expect(formatWindow("2026-12-04T12:00:00Z", "2026-12-05T12:00:00Z")).toBe(
      "Dec 4, 12 PM – Dec 5, 12 PM",
    );
    expect(formatWindow("2026-12-04T23:30:00Z", "2026-12-05T00:15:00Z")).toBe(
      "Dec 4, 11:30 PM – Dec 5, 12:15 AM",
    );
    // A midnight that ends a window is named with its own UTC day: the day
    // chart and the day filter count the investigation on that day.
    expect(formatWindow("2026-12-03T18:00:00Z", "2026-12-04T00:00:00Z")).toBe(
      "Dec 3, 6 PM – Dec 4, 12 AM",
    );
    expect(formatWindow("2026-12-03T18:15:00Z", "2026-12-04T00:00:00Z")).toBe(
      "Dec 3, 6:15 PM – Dec 4, 12:00 AM",
    );
    // Whole UTC days read as days at every length, in the form of the long
    // windows: one investigation a day prints no clock time.
    expect(formatWindow("2026-12-03T00:00:00Z", "2026-12-04T00:00:00Z")).toBe(
      "Dec 3–4 · 1 day",
    );
    expect(formatWindow("2026-11-30T00:00:00Z", "2026-12-01T00:00:00Z")).toBe(
      "Nov 30 – Dec 1 · 1 day",
    );
    // A day that does not start at midnight keeps its clock times.
    expect(formatWindow("2026-12-03T00:30:00Z", "2026-12-04T00:30:00Z")).toBe(
      "Dec 3, 12:30 AM – Dec 4, 12:30 AM",
    );

    // 4. 48 hours or more: whole days.
    expect(formatWindow("2026-11-28T12:00:00Z", "2026-12-05T12:00:00Z")).toBe(
      "Nov 28 – Dec 5 · 7 days",
    );
    // The last day named is the UTC day of the end, also for an end at
    // midnight.
    expect(formatWindow("2026-12-02T00:00:00Z", "2026-12-04T00:00:00Z")).toBe(
      "Dec 2–4 · 2 days",
    );
    expect(formatWindow("2026-11-28T00:00:00Z", "2026-12-05T00:00:00Z")).toBe(
      "Nov 28 – Dec 5 · 7 days",
    );
    expect(formatWindow("2026-12-02T06:00:00Z", "2026-12-04T06:00:00Z")).toBe(
      "Dec 2–4 · 2 days",
    );

    // 5. No window yet: the due time, with its day at every age.
    expect(formatWindow(null, null, { dueAt: "2026-12-05T15:15:00Z" })).toBe(
      "Due Dec 5, 3:15 PM",
    );

    // Nothing to print: no window and no due time, an unreadable time, half
    // a window, or a window that ends before it starts.
    expect(formatWindow(null, null, {})).toBe("—");
    expect(formatWindow(undefined, undefined)).toBe("—");
    expect(formatWindow("not-a-date", "2026-12-04T12:00:00Z")).toBe("—");
    expect(
      formatWindow("2026-12-04T06:00:00Z", null, {
        dueAt: "2026-12-04T15:15:00Z",
      }),
    ).toBe("—");
    expect(formatWindow("2026-12-04T12:00:00Z", "2026-12-04T06:00:00Z")).toBe(
      "—",
    );
  });
});

describe("formatWindowSpan", () => {
  it("gives the window without its length, as the first part of formatWindow", () => {
    for (const [start, end, dueAt] of [
      // 48 hours or more, and whole UTC days: the label has a length.
      ["2026-11-28T00:00:00Z", "2026-12-05T00:00:00Z", null],
      ["2026-12-04T00:00:00Z", "2026-12-05T00:00:00Z", null],
      ["2026-12-01T06:00:00Z", "2026-12-04T18:00:00Z", null],
      // Inside one day, across midnight, due, half a window, reversed.
      ["2026-12-04T06:00:00Z", "2026-12-04T12:00:00Z", null],
      ["2026-12-04T12:00:00Z", "2026-12-05T12:00:00Z", null],
      [null, null, "2026-12-05T15:15:00Z"],
      [null, null, null],
      ["2026-12-04T06:00:00Z", null, null],
      ["2026-12-05T00:00:00Z", "2026-12-04T00:00:00Z", null],
    ] as const) {
      const options = { dueAt, now: NOW };
      expect(formatWindowSpan(start, end, options)).toBe(
        formatWindowAt(start, end, options).split(" · ")[0],
      );
    }
  });

  it("names the days of a long window and every other window in full", () => {
    const options = { now: NOW };
    expect(
      formatWindowSpan("2026-11-28T00:00:00Z", "2026-12-05T00:00:00Z", options),
    ).toBe("Nov 28 – Dec 5");
    expect(
      formatWindowSpan("2026-12-04T06:00:00Z", "2026-12-04T12:00:00Z", options),
    ).toBe("Dec 4, 6 AM – 12 PM");
    expect(formatWindowSpan(null, null, options)).toBe("—");
  });
});
