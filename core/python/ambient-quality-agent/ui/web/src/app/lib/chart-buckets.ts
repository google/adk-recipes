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

/** Calendar buckets and axes for the charts.
 *
 * A chart column is a calendar bucket: one UTC day, or one UTC week when the
 * period is longer than a month. A bucket exists whether or not the server
 * sent a row for it, so a quiet day stays a gap and time is never compressed
 * (see `day-buckets.ts`).
 *
 * Every axis has four ticks at equal steps, so the grid of every chart has
 * the same rhythm and a tick label never needs more digits than its top.
 */

import { alignToDays, DAY_MS, dayKey, shiftDay } from "./day-buckets";
import { formatAquaNumber, formatDayRange, formatUtcDay } from "./formatters";

/** Number of steps between the four ticks of an axis. */
const AXIS_STEPS = 3;

/** One UTC day of a chart: its key, its label and the server's row. */
export interface DayBucket<T> {
  /** `YYYY-MM-DD`, UTC. */
  readonly key: string;
  /** The day as text, such as "Dec 4". */
  readonly label: string;
  /** The server's row, or null when no investigation ended on that day. */
  readonly row: T | null;
}

/** The passed and failed trajectories of one UTC day. */
export interface RateDay {
  readonly passed: number;
  readonly failed: number;
}

/** One UTC week, Monday to Sunday, with the rows of its days. */
export interface WeekBucket<T> {
  /** The Monday of the week, `YYYY-MM-DD`, UTC. */
  readonly key: string;
  /** The week as text, such as "Nov 30 – Dec 6". The first and the last
   *  week name only their days inside the span, so a label never names a
   *  day the chart does not cover or that has not come. */
  readonly label: string;
  /** The server's rows of the week's days, oldest first. */
  readonly rows: readonly T[];
}

export interface ChartTick {
  readonly value: number;
  readonly label: string;
}

/** The four ticks of an axis, from its bottom to its top. */
export interface ChartAxis {
  readonly bottom: number;
  readonly top: number;
  readonly ticks: readonly ChartTick[];
}

export interface RateAxis extends ChartAxis {
  /** Where the axis starts, for the sentence that names it: "40%" or "0%". */
  readonly startLabel: string;
}

/**
 * One bucket per UTC day of the span, ending today, oldest first.
 *
 * @param rows - The server's per-day rows; a row outside the span is dropped.
 * @param options - `span` is the number of days; `now` defaults to the clock.
 * @returns The buckets, each with its row or null.
 */
export function buildDayBuckets<T extends { day: string }>(
  rows: readonly T[],
  options: { span: number; now?: Date },
): Array<DayBucket<T>> {
  const now = options.now?.getTime();
  return alignToDays(rows, options).map((column) => ({
    key: column.day,
    label: formatUtcDay(column.day, now),
    row: column.row,
  }));
}

/** The Monday of the UTC week a day belongs to. */
function resolveWeekStart(day: string): string {
  const date = new Date(`${day}T00:00:00Z`);
  const daysSinceMonday = (date.getUTCDay() + 6) % 7;
  return dayKey(new Date(date.getTime() - daysSinceMonday * DAY_MS)) as string;
}

/**
 * One bucket per UTC week (Monday to Sunday) that the span touches, oldest
 * first. The caller sums the rows of a week before it takes a rate or a
 * share, so a busy day weighs more than a quiet one.
 *
 * @param rows - The server's per-day rows; a row outside the span is dropped.
 * @param options - `span` is the number of days; `now` defaults to the clock.
 * @returns The weeks, each with the rows of its days; a week in which no
 *   investigation ended has none.
 */
export function buildWeekBuckets<T extends { day: string }>(
  rows: readonly T[],
  options: { span: number; now?: Date },
): Array<WeekBucket<T>> {
  const columns = alignToDays(rows, options);
  const firstDay = columns[0]?.day ?? "";
  const lastDay = columns.at(-1)?.day ?? "";
  const weeks = new Map<string, T[]>();
  for (const column of columns) {
    const key = resolveWeekStart(column.day);
    const week = weeks.get(key) ?? [];
    if (column.row) week.push(column.row);
    weeks.set(key, week);
  }
  return [...weeks].map(([key, weekRows]) => {
    const sunday = shiftDay(key, 6) as string;
    return {
      key,
      label: formatDayRange(
        key > firstDay ? key : firstDay,
        sunday < lastDay ? sunday : lastDay,
        options.now?.getTime(),
      ),
      rows: weekRows,
    };
  });
}

/**
 * The pass rate of a bucket: the counts of its days are summed before the
 * division.
 *
 * @param days - The passed and failed counts of the bucket's days.
 * @returns Passed over passed and failed, or null without a verdict.
 */
export function computeBucketRate(days: readonly RateDay[]): number | null {
  let passed = 0;
  let failed = 0;
  for (const day of days) {
    passed += day.passed;
    failed += day.failed;
  }
  return passed + failed > 0 ? passed / (passed + failed) : null;
}

function buildAxis(
  bottom: number,
  top: number,
  formatLabel: (value: number) => string,
): ChartAxis {
  const ticks = Array.from({ length: AXIS_STEPS + 1 }, (_, step) => {
    const value = bottom + ((top - bottom) * step) / AXIS_STEPS;
    return { value, label: formatLabel(value) };
  });
  return { bottom, top, ticks };
}

/**
 * The axis of a pass rate: from 40% while every rate is 45% or more, so the
 * usual range fills the plot, and from 0% as soon as one rate is lower.
 *
 * @param rates - The rates of the buckets, from 0 to 1; null for no result.
 * @returns The axis with ticks 40%, 60%, 80%, 100% or 0%, 33%, 67%, 100%;
 *   without any rate, the first.
 */
export function resolveRateAxis(rates: readonly (number | null)[]): RateAxis {
  const hasLowRate = rates.some((rate) => rate !== null && rate < 0.45);
  const axis = buildAxis(hasLowRate ? 0 : 0.4, 1, (value) =>
    formatAquaNumber(value, "percent"),
  );
  return { ...axis, startLabel: axis.ticks[0]?.label ?? "" };
}

/** Tops that divide into three steps: 1, 2, 3, 4 and 5 times 3. */
const TOP_MULTIPLES = [3, 6, 9, 12, 15] as const;

/**
 * The axis of a count: whole ticks at 0, a third, two thirds and the top.
 *
 * @param max - The largest value drawn.
 * @returns The axis; its top is the smallest of 3, 6, 9, 12, 15, 30, 60, …
 *   that holds `max`, and 3 for a `max` that is not a finite number.
 */
export function resolveCountAxis(max: number): ChartAxis {
  // A value that is not a number, such as the sum of a missing counter, has
  // no top that holds it: it reads as nothing drawn.
  const ceiling = Number.isFinite(max) && max > 0 ? max : 0;
  let scale = 1;
  for (;;) {
    const top = TOP_MULTIPLES.find((multiple) => multiple * scale >= ceiling);
    if (top !== undefined) {
      return buildAxis(0, top * scale, (value) => formatAquaNumber(value));
    }
    scale *= 10;
  }
}

/** Tops of a share axis, in percent. */
const SHARE_TOPS = [0.3, 0.6, 0.9, 1.2, 1.5, 3, 6, 9, 12, 15, 30, 60, 90];
const SHARE_TOLERANCE = 1e-9;

/**
 * The axis of a share of trajectories, from 0 to a top of at most 100%.
 *
 * @param max - The largest share drawn, from 0 to 1.
 * @returns The axis. Labels have one decimal under a top of 3%, and whole
 *   percents from there. A `max` that is not a number gets the whole axis.
 */
export function resolveShareAxis(max: number): ChartAxis {
  // The small allowance keeps a share that sits on a top, such as 0.9%, on
  // that top when its product with 100 is a hair above it.
  const top =
    SHARE_TOPS.find((percent) => percent >= max * 100 - SHARE_TOLERANCE) ?? 100;
  return buildAxis(0, top / 100, (value) => {
    const percent = value * 100;
    if (percent === 0) return "0%";
    return top < 3 ? `${percent.toFixed(1)}%` : `${Math.round(percent)}%`;
  });
}

/**
 * Rounds a coordinate to a tenth of a pixel, which keeps the attributes of
 * an SVG short.
 *
 * @param value - The coordinate in pixels.
 * @returns The coordinate with one decimal at most.
 */
export function roundTenth(value: number): number {
  return Math.round(value * 10) / 10;
}
