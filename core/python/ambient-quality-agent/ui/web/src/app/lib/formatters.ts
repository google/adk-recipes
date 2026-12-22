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

import { DAY_MS } from "./day-buckets";

const EM_DASH = "—";
/** Under this age a time reads "just now". */
const JUST_NOW_MS = 5_000;
const MINUTE_MS = 60_000;
const HOUR_MS = 3_600_000;

const MONTHS = [
  "Jan",
  "Feb",
  "Mar",
  "Apr",
  "May",
  "Jun",
  "Jul",
  "Aug",
  "Sep",
  "Oct",
  "Nov",
  "Dec",
] as const;

export type AquaDateMode = "relative" | "short" | "seconds" | "full";
export type AquaNumberFormat = "integer" | "percent";

function toDate(value: string | number | Date | null | undefined): Date | null {
  if (value === null || value === undefined || value === "") return null;
  const date = value instanceof Date ? value : new Date(value);
  return Number.isNaN(date.getTime()) ? null : date;
}

/**
 * Formats a timestamp for display per ui/web/DESIGN.md Section 8:
 * - `"relative"` (default): an age under 24h ("just now", "45s ago",
 *   "5m ago", "3h ago"), otherwise "Dec 3, 7:00 PM" (with the year when the
 *   moment is more than about eleven months from `now`). An age has no
 *   future form: a time up to 24h ahead,
 *   from a clock ahead of the reader's, reads "just now".
 * - `"short"`: always "Dec 3, 7:00 PM" (with the year when the moment is
 *   more than about eleven months from `now`).
 * - `"seconds"`: the short form with its seconds, "Dec 3, 7:00:07 PM", for
 *   moments that follow each other within a minute.
 * - `"full"`: the form with seconds and its time zone, "Dec 3, 7:00:07 PM
 *   UTC", for hover/focus tooltips (with the year by the same rule).
 */
export function formatAquaDate(
  value: string | number | Date | null | undefined,
  mode: AquaDateMode = "relative",
  now: number = Date.now(),
  timeZone?: string,
): string {
  const date = toDate(value);
  if (!date) return EM_DASH;

  if (mode === "full") {
    return new Intl.DateTimeFormat("en-US", {
      month: "short",
      day: "numeric",
      ...(needsYear(date, now) ? { year: "numeric" } : {}),
      hour: "numeric",
      minute: "2-digit",
      second: "2-digit",
      timeZoneName: "short",
      ...(timeZone ? { timeZone } : {}),
    }).format(date);
  }

  const diffMs = now - date.getTime();
  if (mode === "relative" && Math.abs(diffMs) < DAY_MS) {
    if (diffMs < JUST_NOW_MS) return "just now";
    if (diffMs < MINUTE_MS) return `${Math.floor(diffMs / 1000)}s ago`;
    if (diffMs < HOUR_MS) return `${Math.floor(diffMs / MINUTE_MS)}m ago`;
    return `${Math.floor(diffMs / HOUR_MS)}h ago`;
  }

  return new Intl.DateTimeFormat("en-US", {
    month: "short",
    day: "numeric",
    ...(needsYear(date, now) ? { year: "numeric" } : {}),
    hour: "numeric",
    minute: "2-digit",
    ...(mode === "seconds" ? { second: "2-digit" } : {}),
    ...(timeZone ? { timeZone } : {}),
  }).format(date);
}

/**
 * Formats a duration in seconds as "5m 36s", "42s", "1h 12m", or "—".
 */
export function formatAquaDuration(seconds: number | null | undefined): string {
  if (seconds === null || seconds === undefined || !Number.isFinite(seconds)) {
    return EM_DASH;
  }
  if (seconds < 0) return EM_DASH;
  if (seconds === 0) return "0s";
  if (seconds < 1) return "<1s";

  const totalSeconds = Math.round(seconds);
  if (totalSeconds < 60) return `${totalSeconds}s`;

  const totalMinutes = Math.floor(totalSeconds / 60);
  const remSeconds = totalSeconds % 60;
  if (totalMinutes < 60) {
    return remSeconds > 0
      ? `${totalMinutes}m ${remSeconds}s`
      : `${totalMinutes}m`;
  }

  const hours = Math.floor(totalMinutes / 60);
  const remMinutes = totalMinutes % 60;
  return remMinutes > 0 ? `${hours}h ${remMinutes}m` : `${hours}h`;
}

/**
 * Formats a numeric figure with locale grouping or as a percentage.
 */
export function formatAquaNumber(
  value: number | null | undefined,
  format: AquaNumberFormat = "integer",
): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return EM_DASH;
  }
  if (format === "percent") {
    return `${Math.round(value * 100)}%`;
  }
  return new Intl.NumberFormat("en-US", {
    maximumFractionDigits: 0,
  }).format(value);
}

/**
 * Adds the unit to a printed difference of two percentages: `"1 pt"` and
 * `"1.0 pt"` for exactly one point, `"0.5 pts"` and `"12 pts"` for every other
 * value.
 */
export function formatPoints(figure: string): string {
  return `${figure} ${Number(figure) === 1 ? "pt" : "pts"}`;
}

function parseUtcDay(isoDay: string): Date | null {
  return toDate(`${isoDay}T00:00:00Z`);
}

/** A date this far from now could be of two years, so it names its year. */
const YEAR_NAMED_AFTER_MS = 330 * DAY_MS;

function floorToUtcDay(ms: number): number {
  return Math.floor(ms / DAY_MS) * DAY_MS;
}

/**
 * Tells whether a date names its year. A date within about eleven months of
 * now is of one year only, so it has none, also across a new year; an older
 * or a later one has it. The UTC days decide, not the instants, so a day and
 * every moment of that day have one answer.
 */
function needsYear(date: Date, now: number): boolean {
  return (
    Math.abs(floorToUtcDay(now) - floorToUtcDay(date.getTime())) >
    YEAR_NAMED_AFTER_MS
  );
}

function formatMonthDay(date: Date): string {
  return `${MONTHS[date.getUTCMonth()]} ${date.getUTCDate()}`;
}

function formatMonthDayYear(date: Date, withYear: boolean): string {
  const day = formatMonthDay(date);
  return withYear ? `${day}, ${date.getUTCFullYear()}` : day;
}

/**
 * Formats a UTC `YYYY-MM-DD` key as `"Dec 4"`, or `"Dec 4, 2025"` for a day
 * more than about eleven months from `now`.
 */
export function formatUtcDay(isoDay: string, now: number = Date.now()): string {
  const parsed = parseUtcDay(isoDay);
  if (!parsed) return isoDay;
  return formatMonthDayYear(parsed, needsYear(parsed, now));
}

/**
 * Formats a range of UTC days: `"Dec 4"` for one day, `"Dec 2–4"` inside one
 * month, and `"Nov 18 – Dec 1"` across two. A range that ends more than
 * about eleven months from `now` names its year at its end
 * (`"Dec 2–4, 2025"`), and at both ends when it spans a new year.
 */
export function formatDayRange(
  firstDay: string,
  lastDay: string,
  now: number = Date.now(),
): string {
  const first = parseUtcDay(firstDay);
  const last = parseUtcDay(lastDay);
  if (!first || !last || firstDay === lastDay) {
    return formatUtcDay(firstDay, now);
  }
  const year = needsYear(last, now) ? `, ${last.getUTCFullYear()}` : "";
  if (first.getUTCFullYear() !== last.getUTCFullYear()) {
    const firstYear = year ? `, ${first.getUTCFullYear()}` : "";
    return `${formatMonthDay(first)}${firstYear} – ${formatMonthDay(last)}${year}`;
  }
  if (first.getUTCMonth() === last.getUTCMonth()) {
    return `${formatMonthDay(first)}–${last.getUTCDate()}${year}`;
  }
  return `${formatMonthDay(first)} – ${formatMonthDay(last)}${year}`;
}

/**
 * Puts the word of a comparison before its days: `"on Dec 6"` for one day,
 * `"in Dec 4–6"` for a range.
 *
 * @param range - The days as `formatDayRange` prints them.
 * @returns The days after `on` or `in`.
 */
export function formatInRange(range: string): string {
  return `${range.includes("–") ? "in" : "on"} ${range}`;
}

function resolveUtcDay(date: Date): string {
  return date.toISOString().slice(0, 10);
}

/** A UTC clock time as its parts: `6`, `"15"` and `"AM"` for 06:15. */
function splitUtcTime(date: Date): {
  hour: number;
  minute: string;
  meridiem: "AM" | "PM";
} {
  const hours = date.getUTCHours();
  return {
    hour: hours % 12 === 0 ? 12 : hours % 12,
    minute: String(date.getUTCMinutes()).padStart(2, "0"),
    meridiem: hours < 12 ? "AM" : "PM",
  };
}

function isUtcMidnight(date: Date): boolean {
  return date.getTime() % DAY_MS === 0;
}

function formatUtcTime(date: Date, withMinutes: boolean): string {
  const { hour, minute, meridiem } = splitUtcTime(date);
  return withMinutes ? `${hour}:${minute} ${meridiem}` : `${hour} ${meridiem}`;
}

/**
 * Formats a UTC time of day on the 12-hour clock, as `formatAquaDate` prints
 * a time: `"6:00 AM"`, `"3:42 PM"`, `"12:00 PM"` for noon.
 *
 * @param hour - The hour of the UTC day, 0 to 23.
 * @param minute - The minute of the hour, 0 to 59.
 * @returns The time without the name of the time zone.
 */
export function formatUtcClockTime(hour: number, minute: number): string {
  return formatUtcTime(new Date(Date.UTC(1970, 0, 1, hour, minute)), true);
}

/** What stands between the span of a window and its length. */
const WINDOW_LENGTH_SEPARATOR = " · ";

/**
 * Formats the window of an investigation, always in UTC:
 * - inside one UTC day: `"Dec 4, 6 AM – 12 PM"`, or with minutes
 *   `"Dec 4, 6:15 AM – 6:30 AM"` (each time names AM or PM). Minutes are
 *   dropped only when both times are on the full hour.
 * - across midnight and under 48 hours: `"Dec 4, 12 PM – Dec 5, 12 PM"`. A
 *   midnight that ends a window is named with its own UTC day, the day on
 *   which the investigation is counted: `"Dec 3, 6 PM – Dec 4, 12 AM"`.
 * - 48 hours or more, and whole UTC days of any length (from midnight to a
 *   later midnight): `"Nov 28 – Dec 5 · 7 days"`, `"Dec 4–5 · 1 day"`. The
 *   last day named is the UTC day of the end, also for an end at midnight:
 *   `"Dec 2–4 · 2 days"`.
 * - no window yet: `"Due Dec 5, 3:15 PM"` when `dueAt` is known. A moment of
 *   the record has its date at every age.
 * - `"—"` for anything else, including a window that ends before it starts.
 *
 * A day more than about eleven months from `options.now` (the clock of the
 * reader when absent) names its year, as `formatUtcDay` prints it.
 */
export function formatWindow(
  start: string | null | undefined,
  end: string | null | undefined,
  options: { dueAt?: string | null; now?: number } = {},
): string {
  const now = options.now ?? Date.now();
  const from = toDate(start);
  const to = toDate(end);
  if (!start && !end) {
    const due = toDate(options.dueAt);
    if (!due) return EM_DASH;
    return `Due ${formatUtcDay(resolveUtcDay(due), now)}, ${formatUtcTime(due, true)}`;
  }
  if (!from || !to || from.getTime() > to.getTime()) return EM_DASH;

  const firstDay = resolveUtcDay(from);
  const lastDay = resolveUtcDay(to);
  const spanMs = to.getTime() - from.getTime();
  const wholeDays = spanMs > 0 && isUtcMidnight(from) && isUtcMidnight(to);
  if (spanMs >= 2 * DAY_MS || wholeDays) {
    const days = Math.round(spanMs / DAY_MS);
    return `${formatDayRange(firstDay, lastDay, now)}${WINDOW_LENGTH_SEPARATOR}${days} ${days === 1 ? "day" : "days"}`;
  }

  const withMinutes = from.getUTCMinutes() !== 0 || to.getUTCMinutes() !== 0;
  if (firstDay !== lastDay) {
    // One answer for both ends, by the last day, as in a range of days.
    const withYear = needsYear(to, now);
    return `${formatMonthDayYear(from, withYear)}, ${formatUtcTime(from, withMinutes)} – ${formatMonthDayYear(to, withYear)}, ${formatUtcTime(to, withMinutes)}`;
  }

  return `${formatUtcDay(firstDay, now)}, ${formatUtcTime(from, withMinutes)} – ${formatUtcTime(to, withMinutes)}`;
}

/**
 * Formats the span of the window of an investigation without its length:
 * `"Nov 28 – Dec 5"` where `formatWindow` gives `"Nov 28 – Dec 5 · 7 days"`,
 * and the text of `formatWindow` for every window that has no length
 * (`"Dec 4, 6 AM – 12 PM"`, `"Due Dec 5, 3:15 PM"`, `"—"`).
 *
 * @param start - The start of the window, as `formatWindow` reads it.
 * @param end - The end of the window, as `formatWindow` reads it.
 * @param options - The options of `formatWindow`.
 * @returns The window as a subject of a sentence or as a label that names
 *   the length elsewhere.
 */
export function formatWindowSpan(
  start: string | null | undefined,
  end: string | null | undefined,
  options: { dueAt?: string | null; now?: number } = {},
): string {
  const label = formatWindow(start, end, options);
  const cut = label.indexOf(WINDOW_LENGTH_SEPARATOR);
  return cut < 0 ? label : label.slice(0, cut);
}

/**
 * Formats a count with its noun: "1 insight", "2 insights", "2 trajectories".
 *
 * Args:
 *   n: The count.
 *   noun: The singular noun. Its plural adds an "s"; a consonant and "y" at
 *     its end become "ies".
 *
 * Returns:
 *   The grouped count and the noun in the number of the count.
 */
export function formatNounCount(n: number, noun: string): string {
  return `${formatAquaNumber(n)} ${n === 1 ? noun : pluralizeNoun(noun)}`;
}

/** Returns the plural of a regular English noun: "day" gives "days",
 *  "trajectory" gives "trajectories". */
function pluralizeNoun(noun: string): string {
  return /[^aeiou]y$/.test(noun) ? `${noun.slice(0, -1)}ies` : `${noun}s`;
}
