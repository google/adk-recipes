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

/** The two windows every comparison uses: "Now" and "Before".
 *
 * "Now" is the last three UTC days, today included, as far as they have a
 * result. "Before" is the 14 days in front of it. Both are derived here, once,
 * so the pass rate tile, the insight tables and their column headers cannot
 * disagree about which days they compare.
 *
 * The windows are built from per-day rows of the automatic investigations
 * only. On-demand investigations read the look-back again, so their days
 * would count trajectories twice.
 *
 * The windows follow from the UTC day the caller passes, which for the
 * insight figures is the last day the server reported. Nothing here reads the
 * clock: the label of a range takes its year rule from that day too.
 */

import type { DailyShareTotal, Day, InsightDay } from "./aqua-types";
import { dayKey, shiftDay } from "./day-buckets";
import { roundSharePercent } from "./estimates";
import { formatDayRange, formatPoints } from "./formatters";
import { compareNullableNumber } from "./table-sort";

/** Days of "Now", today included. */
const NOW_DAYS = 3;

/** Days of "Before", ending the day in front of "Now". */
const BEFORE_DAYS = 14;

/** Smallest difference of two pass rates worth showing, in points. */
const MIN_RATE_DIFFERENCE_POINTS = 2;

/** The verdict counters of one UTC day, as `/api/daily` returns them. */
export type VerdictDay = Readonly<
  Pick<
    Day,
    | "day"
    | "trajectories_eval_passed"
    | "trajectories_eval_failed"
    | "estimated_trajectories_eval_passed"
    | "estimated_trajectories_eval_failed"
  >
>;

/** One day of the `daily_totals` that come with the insight figures. */
export type ShareTotalDay = Readonly<DailyShareTotal>;

export interface ComparisonWindow<T> {
  /** First header line. "Latest" replaces "Now" when the newest result is
   *  older than the last three days. */
  readonly word: "Now" | "Latest" | "Before";
  /** Second header line: the first and last day with a result, such as
   *  "Dec 2–4". */
  readonly range: string;
  /** First calendar day of the window, `YYYY-MM-DD`, UTC. */
  readonly startDay: string;
  /** Last calendar day of the window. */
  readonly endDay: string;
  /** The days of the window that have a result, oldest first; never empty. */
  readonly days: readonly T[];
}

export interface ComparisonWindows<T> {
  readonly now: ComparisonWindow<T>;
  /** Null when no day in front of "Now" has a result: a page then leaves the
   *  column out and says so, and never draws a column of dashes. */
  readonly before: ComparisonWindow<T> | null;
  /** True when "Now" is the newest day with a result, not the last three. */
  readonly latest: boolean;
}

export interface WindowPassRates {
  /** Passed over passed and failed in "Now", from 0 to 1. */
  readonly now: number | null;
  /** The same in "Before"; null without a "Before" window. */
  readonly before: number | null;
  /** True when both rates are estimates for all trajectories; false when
   *  they hold "in the sample" only. */
  readonly estimated: boolean;
}

/** What an insight table counts: a share of all trajectories, or the
 *  trajectories reviewed when a share is not available. */
export type InsightUnit = "share" | "reviewed";

/** What one insight counted on one UTC day. A point can come without its
 *  estimate. */
export type InsightDayPoint = Readonly<
  Pick<InsightDay, "day" | "trajectory_count"> &
    Partial<Pick<InsightDay, "estimated_trajectory_count">>
>;

export interface InsightWindowValue {
  /** A share from 0 to 1, or a count of reviewed trajectories, by the unit.
   *  Null when the insight did not exist in the window. */
  readonly value: number | null;
  /** The days with a result the value covers, set only when the insight is
   *  younger than the window and so was measured over fewer days than it
   *  has. */
  readonly measuredDays: number | null;
}

/** The fields an insight list is sorted by. */
export interface InsightSortRow {
  readonly now: number | null;
  readonly before: number | null;
  readonly updatedAt: string | null;
  readonly id: string;
}

function buildWindow<T extends { day: string }>(
  word: ComparisonWindow<T>["word"],
  startDay: string,
  endDay: string,
  days: readonly T[],
  now: number,
): ComparisonWindow<T> {
  return {
    word,
    range: formatDayRange(
      days[0]?.day ?? startDay,
      days.at(-1)?.day ?? endDay,
      now,
    ),
    startDay,
    endDay,
    days,
  };
}

function resolveWindows<T extends { day: string }>(
  resultDays: readonly T[],
  today: string,
): ComparisonWindows<T> | null {
  const results = resultDays
    .filter((day) => day.day <= today)
    .sort((a, b) => a.day.localeCompare(b.day));
  const newest = results.at(-1);
  if (!newest) return null;

  const recentStart = shiftDay(today, 1 - NOW_DAYS);
  if (recentStart === null) return null;
  const recent = results.filter((day) => day.day >= recentStart);
  const latest = recent.length === 0;
  const nowStart = latest ? newest.day : recentStart;
  const nowEnd = latest ? newest.day : today;

  // The year of a range is named by its distance from `today`, not from
  // the clock.
  const now = Date.parse(`${today}T00:00:00Z`);
  const beforeStart = shiftDay(nowStart, -BEFORE_DAYS);
  const beforeEnd = shiftDay(nowStart, -1);
  if (beforeStart === null || beforeEnd === null) return null;
  const beforeDays = results.filter(
    (day) => day.day >= beforeStart && day.day <= beforeEnd,
  );

  return {
    now: buildWindow(
      latest ? "Latest" : "Now",
      nowStart,
      nowEnd,
      latest ? [newest] : recent,
      now,
    ),
    before:
      beforeDays.length > 0
        ? buildWindow("Before", beforeStart, beforeEnd, beforeDays, now)
        : null,
    latest,
  };
}

function sumEstimatedVerdicts(day: VerdictDay): number {
  return (
    (day.estimated_trajectories_eval_passed ?? 0) +
    (day.estimated_trajectories_eval_failed ?? 0)
  );
}

/**
 * Resolves "Now" and "Before" from the per-day counters.
 *
 * A day has a result when its investigations judged at least one
 * trajectory, in the sample counters: an investigation that ran and
 * evaluated nothing says nothing about the agent.
 *
 * @param days - The rows of the automatic investigations for the last 31 UTC
 *   days, as `/api/daily` returns them.
 * @param today - The UTC day key of today.
 * @returns The two windows, or null when no day has a result.
 */
export function resolveComparisonWindows<T extends VerdictDay>(
  days: readonly T[],
  today: string,
): ComparisonWindows<T> | null {
  return resolveWindows(
    days.filter(
      (day) => day.trajectories_eval_passed + day.trajectories_eval_failed > 0,
    ),
    today,
  );
}

/**
 * Resolves "Now" and "Before" for the insight figures.
 *
 * @param totals - The days of the `daily_totals` of the automatic
 *   investigations; each listed day has a result.
 * @param today - The last day of the `daily_totals` range.
 * @returns The two windows, or null when no day has a result.
 */
export function resolveInsightWindows<T extends ShareTotalDay>(
  totals: readonly T[],
  today: string,
): ComparisonWindows<T> | null {
  return resolveWindows(
    totals.filter((day) => day.investigations > 0),
    today,
  );
}

function listEstimatedDays<T extends VerdictDay>(
  window: ComparisonWindow<T>,
): T[] {
  return window.days.filter((day) => sumEstimatedVerdicts(day) > 0);
}

function computePassRate(
  days: readonly VerdictDay[],
  estimated: boolean,
): number | null {
  let passed = 0;
  let total = 0;
  for (const day of days) {
    passed += estimated
      ? (day.estimated_trajectories_eval_passed ?? 0)
      : day.trajectories_eval_passed;
    total += estimated
      ? sumEstimatedVerdicts(day)
      : day.trajectories_eval_passed + day.trajectories_eval_failed;
  }
  return total > 0 ? passed / total : null;
}

/**
 * The pass rates of "Now" and "Before", always from the same counters so the
 * two can be compared: the estimates for all trajectories when both windows
 * have some (summed over the days that have one), otherwise the sampled
 * verdicts of both, and the text beside the numbers then says "in the
 * sample".
 *
 * @param windows - The windows of `resolveComparisonWindows`.
 * @returns The two rates and whether they are estimates.
 */
export function computeWindowPassRates(
  windows: ComparisonWindows<VerdictDay>,
): WindowPassRates {
  const nowEstimated = listEstimatedDays(windows.now);
  const beforeEstimated = windows.before
    ? listEstimatedDays(windows.before)
    : [];
  const estimated =
    nowEstimated.length > 0 &&
    (windows.before === null || beforeEstimated.length > 0);
  return {
    now: computePassRate(
      estimated ? nowEstimated : windows.now.days,
      estimated,
    ),
    before: windows.before
      ? computePassRate(
          estimated ? beforeEstimated : windows.before.days,
          estimated,
        )
      : null,
    estimated,
  };
}

function hasShareDay(window: ComparisonWindow<ShareTotalDay>): boolean {
  return window.days.some((day) => day.share_investigations > 0);
}

/**
 * The unit of an insight table. It follows "Now" alone: a table of shares
 * whose "Before" has no estimate leaves that column out, and a table of
 * counts has no "Before" at all, because counts over windows of different
 * length cannot be compared.
 *
 * @param windows - The windows of the insight figures.
 * @returns "share" when "Now" has a share investigation; otherwise
 *   "reviewed".
 */
export function resolveInsightUnit(
  windows: ComparisonWindows<ShareTotalDay>,
): InsightUnit {
  return hasShareDay(windows.now) ? "share" : "reviewed";
}

/**
 * Whether an insight table can compare "Now" with "Before": only shares can
 * be compared across windows of different length, and "Before" needs an
 * estimate of its own.
 *
 * @param windows - The windows of the insight figures.
 * @returns True when the unit is "share" and "Before" has a share
 *   investigation.
 */
export function hasComparableBefore(
  windows: ComparisonWindows<ShareTotalDay>,
): boolean {
  return (
    resolveInsightUnit(windows) === "share" &&
    windows.before !== null &&
    hasShareDay(windows.before)
  );
}

/**
 * The UTC day an insight was first seen.
 *
 * @param insight - Its `first_seen_at`, and `created_at` as the fallback.
 * @returns The day key, or null when neither field holds a date.
 */
export function resolveInsightFirstDay(insight: {
  first_seen_at?: string | null;
  created_at?: string | null;
}): string | null {
  return dayKey(insight.first_seen_at) ?? dayKey(insight.created_at);
}

/** The counts a window holds for one insight, on the days it is measured. */
export interface InsightWindowBasis {
  /** The result days from the insight's first day on, oldest first; never
   *  empty. */
  readonly livedDays: readonly string[];
  /** True when the insight is younger than the window. */
  readonly isPartial: boolean;
  /** Trajectories with the insight, estimated for all trajectories, on
   *  the share days of `livedDays`. */
  readonly estimated: number;
  /** All trajectories of those share days. */
  readonly scanned: number;
  /** Reviewed trajectories that show the insight: on the share days for a
   *  share, on every lived day for a count. */
  readonly reviewed: number;
}

/**
 * The counts behind the value of one insight in a window.
 *
 * Days before the insight's first day are left out, so an insight found
 * yesterday is not diluted by days on which it could not have been seen. A
 * share also leaves out the days without a share investigation, in the
 * numerator and in the denominator alike.
 *
 * @param window - "Now" or "Before" of the insight figures.
 * @param unit - The unit of the table.
 * @param points - The insight's per-day counts; a day without a point is 0.
 * @param firstDay - The UTC day the insight was first seen, or null.
 * @returns The counts, or null when the insight did not exist in the window.
 */
export function resolveInsightWindowBasis(
  window: ComparisonWindow<ShareTotalDay>,
  unit: InsightUnit,
  points: readonly InsightDayPoint[],
  firstDay: string | null,
): InsightWindowBasis | null {
  const lived = window.days.filter(
    (day) => firstDay === null || day.day >= firstDay,
  );
  if (lived.length === 0) return null;
  const counted =
    unit === "share"
      ? lived.filter((day) => day.share_investigations > 0)
      : lived;
  const countedDays = new Set(counted.map((day) => day.day));
  let estimated = 0;
  let reviewed = 0;
  for (const point of points) {
    if (!countedDays.has(point.day)) continue;
    estimated += point.estimated_trajectory_count ?? 0;
    reviewed += point.trajectory_count;
  }
  return {
    livedDays: lived.map((day) => day.day),
    isPartial: lived.length < window.days.length,
    estimated,
    scanned: counted.reduce((sum, day) => sum + day.trajectories_scanned, 0),
    reviewed,
  };
}

/**
 * How much of a window shows one insight, from the counts of
 * `resolveInsightWindowBasis`.
 *
 * @param window - "Now" or "Before" of the insight figures.
 * @param unit - The unit of the table.
 * @param points - The insight's per-day counts; a day without a point is 0.
 * @param firstDay - The UTC day the insight was first seen, or null.
 * @returns The value and, for an insight younger than the window, the number
 *   of days with a result it covers. Without a value there is no number of
 *   days either.
 */
export function resolveInsightWindowValue(
  window: ComparisonWindow<ShareTotalDay>,
  unit: InsightUnit,
  points: readonly InsightDayPoint[],
  firstDay: string | null,
): InsightWindowValue {
  const basis = resolveInsightWindowBasis(window, unit, points, firstDay);
  if (!basis) return { value: null, measuredDays: null };
  const measuredDays = basis.isPartial ? basis.livedDays.length : null;
  if (unit === "reviewed") return { value: basis.reviewed, measuredDays };
  // Nothing was scanned on the days the insight lived: there is no share,
  // and so no count of days under it.
  if (basis.scanned <= 0) return { value: null, measuredDays: null };
  return { value: basis.estimated / basis.scanned, measuredDays };
}

/**
 * Whether an insight is "New": open, and first seen on or after the first
 * calendar day of "Now".
 *
 * @param windows - The resolved windows.
 * @param firstDay - The UTC day the insight was first seen, or null.
 * @param isOpen - Whether the insight is open.
 * @returns True for a new insight.
 */
export function isNewInsight(
  windows: ComparisonWindows<unknown>,
  firstDay: string | null,
  isOpen: boolean,
): boolean {
  return isOpen && firstDay !== null && firstDay >= windows.now.startDay;
}

/**
 * The order of every insight list: the value now, then the value before,
 * then the latest update, each largest first, then the id. A missing value
 * sorts last.
 *
 * @param a - One row.
 * @param b - Another row.
 * @returns A negative number when `a` comes first.
 */
export function compareInsightRows(
  a: InsightSortRow,
  b: InsightSortRow,
): number {
  return (
    compareNullableNumber(a.now, b.now, -1) ||
    compareNullableNumber(a.before, b.before, -1) ||
    compareNullableNumber(
      a.updatedAt === null ? null : Date.parse(a.updatedAt),
      b.updatedAt === null ? null : Date.parse(b.updatedAt),
      -1,
    ) ||
    // Plain code-unit order: the same in every browser locale.
    (a.id < b.id ? -1 : a.id > b.id ? 1 : 0)
  );
}

/**
 * The difference of two pass rates in points, taken between the rounded
 * percents so it agrees with the two numbers printed beside it.
 *
 * @param now - The pass rate now, from 0 to 1.
 * @param before - The pass rate before.
 * @returns The signed whole number of points, or null when a rate is missing
 *   or not a finite number, or the difference is under 2 points.
 */
export function resolveRateDifference(
  now: number | null,
  before: number | null,
): number | null {
  if (now === null || before === null) return null;
  if (!Number.isFinite(now) || !Number.isFinite(before)) return null;
  const points = Math.round(now * 100) - Math.round(before * 100);
  return Math.abs(points) >= MIN_RATE_DIFFERENCE_POINTS ? points : null;
}

/** Smallest difference of two shares that has a direction, in points. A
 *  difference of 0.0 to 0.2 points reads as "Steady", so a fluctuation in
 *  the last printed digit raises no warning and no good news. */
export const MIN_SHARE_CHANGE_POINTS = 0.3;

/**
 * The difference of two shares in points, taken between the percents as
 * they are printed so it agrees with the two numbers beside it.
 *
 * @param now - The share now, from 0 to 1.
 * @param before - The share before.
 * @returns The signed points in exact tenths, or null when a share is
 *   missing or not a finite number.
 */
export function resolveShareDifference(
  now: number | null,
  before: number | null,
): number | null {
  if (now === null || before === null) return null;
  if (!Number.isFinite(now) || !Number.isFinite(before)) return null;
  return (
    Math.round((roundSharePercent(now) - roundSharePercent(before)) * 10) / 10
  );
}

/**
 * Formats a difference of two shares.
 *
 * @param absPoints - The points, without their sign.
 * @returns "0.5 pts", "7.0 pts", "1.0 pt"; whole points from 10 on, "12 pts".
 */
export function formatChangePoints(absPoints: number): string {
  return formatPoints(
    absPoints < 10 ? absPoints.toFixed(1) : String(Math.round(absPoints)),
  );
}

/** The counts of one insight over every result day the server reports. */
export interface InsightPeriodBasis {
  /** Trajectories with the insight, estimated for all trajectories. */
  readonly estimated: number;
  /** All trajectories of the counted days. */
  readonly scanned: number;
  /** Reviewed trajectories that show the insight. */
  readonly reviewed: number;
  /** `estimated` over `scanned`; null for counts, and when nothing was
   *  scanned. */
  readonly share: number | null;
  /** The counted days on which the insight was seen. */
  readonly activeDays: number;
  /** The counted days. */
  readonly resultDays: number;
}

/**
 * The counts of one insight over the whole period of the per-day figures.
 *
 * No day is left out for a young insight: every insight has the same
 * denominator, so the share and the estimated count of the period are
 * proportional and put the insights in one order.
 *
 * @param days - The result days of the period.
 * @param unit - The unit of the table; a share counts the days with a share
 *   investigation only, a count the days with an investigation.
 * @param points - The insight's per-day counts; a day without a point is 0.
 * @returns The counts.
 */
export function resolveInsightPeriodBasis(
  days: readonly ShareTotalDay[],
  unit: InsightUnit,
  points: readonly InsightDayPoint[],
): InsightPeriodBasis {
  const counted = days.filter((day) =>
    unit === "share" ? day.share_investigations > 0 : day.investigations > 0,
  );
  const byDay = new Map(points.map((point) => [point.day, point]));
  let estimated = 0;
  let reviewed = 0;
  let activeDays = 0;
  for (const day of counted) {
    const point = byDay.get(day.day);
    const dayEstimated =
      unit === "share" ? (point?.estimated_trajectory_count ?? 0) : 0;
    const dayReviewed = point?.trajectory_count ?? 0;
    estimated += dayEstimated;
    reviewed += dayReviewed;
    if (dayEstimated > 0 || dayReviewed > 0) activeDays += 1;
  }
  const scanned =
    unit === "share"
      ? counted.reduce((sum, day) => sum + day.trajectories_scanned, 0)
      : 0;
  return {
    estimated,
    scanned,
    reviewed,
    share: unit === "share" && scanned > 0 ? estimated / scanned : null,
    activeDays,
    resultDays: counted.length,
  };
}
