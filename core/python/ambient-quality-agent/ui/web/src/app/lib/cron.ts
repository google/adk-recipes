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

import { formatUtcClockTime } from "./formatters";

interface CronFieldSpec {
  readonly label: string;
  readonly min: number;
  readonly max: number;
  readonly aliases?: Readonly<Record<string, number>>;
}

const MONTH_ALIASES: Readonly<Record<string, number>> = {
  JAN: 1,
  FEB: 2,
  MAR: 3,
  APR: 4,
  MAY: 5,
  JUN: 6,
  JUL: 7,
  AUG: 8,
  SEP: 9,
  OCT: 10,
  NOV: 11,
  DEC: 12,
};

const DOW_ALIASES: Readonly<Record<string, number>> = {
  SUN: 0,
  MON: 1,
  TUE: 2,
  WED: 3,
  THU: 4,
  FRI: 5,
  SAT: 6,
};

const MINUTE_FIELD: CronFieldSpec = { label: "Minute", min: 0, max: 59 };
const HOUR_FIELD: CronFieldSpec = { label: "Hour", min: 0, max: 23 };
const DAY_FIELD: CronFieldSpec = { label: "Day of month", min: 1, max: 31 };
const MONTH_FIELD: CronFieldSpec = {
  label: "Month",
  min: 1,
  max: 12,
  aliases: MONTH_ALIASES,
};
/** The week runs from Sunday (0) to Saturday (6); 7 is Sunday too. */
const WEEKDAY_FIELD: CronFieldSpec = {
  label: "Day of week",
  min: 0,
  max: 6,
  aliases: DOW_ALIASES,
};

const CRON_FIELDS = [
  MINUTE_FIELD,
  HOUR_FIELD,
  DAY_FIELD,
  MONTH_FIELD,
  WEEKDAY_FIELD,
] as const;

/** The most days a month has; February with its leap day. */
const DAYS_IN_MONTH: readonly number[] = [
  31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31,
];

const MONTH_NAMES: readonly string[] = [
  "January",
  "February",
  "March",
  "April",
  "May",
  "June",
  "July",
  "August",
  "September",
  "October",
  "November",
  "December",
];

/** What one field of a cron expression names. */
interface CronFieldValues {
  /** The field as it is written. */
  readonly raw: string;
  /** The numbers the field names, in ascending order (Sunday as 0). */
  readonly values: readonly number[];
  /** Whether a bare `*` stands in the field. */
  readonly hasStar: boolean;
}

/** The one sentence for an expression that does not have five fields, an
 *  empty one too. */
const FIVE_FIELDS_SENTENCE =
  "Enter five fields: minute, hour, day of month, month and day of week.";

/** The largest number that can be written in a field: 7 is Sunday too. */
function resolveLargestInput(spec: CronFieldSpec): number {
  return spec === WEEKDAY_FIELD ? 7 : spec.max;
}

/** The most characters of a typed field that an error quotes: the
 *  sentence stays inside the field box on a phone. */
const QUOTED_FIELD_MAX = 24;

function describeInvalidField(field: string, spec: CronFieldSpec): string {
  const quoted =
    field.length > QUOTED_FIELD_MAX
      ? `${field.slice(0, QUOTED_FIELD_MAX)}…`
      : field;
  return `${spec.label} cannot be "${quoted}".`;
}

function describeBounds(spec: CronFieldSpec): string {
  return `${spec.label} must be between ${spec.min} and ${resolveLargestInput(spec)}.`;
}

/**
 * Reads one number or name of a cron field.
 *
 * Args:
 *   raw: The number, or the three-letter name of a month or a weekday.
 *   spec: The bounds and the names of the field.
 *
 * Returns:
 *   The number (Sunday as 0), "bounds" for a number outside the field, or
 *   null for a text that is neither a number nor a name of the field.
 */
function parseCronAtom(
  raw: string,
  spec: CronFieldSpec,
): number | "bounds" | null {
  let value: number | undefined;
  if (/^\d+$/.test(raw)) {
    value = Number(raw);
  } else if (/^[A-Za-z]{3}$/.test(raw)) {
    value = spec.aliases?.[raw.toUpperCase()];
  }
  if (value === undefined) return null;
  if (value < spec.min || value > resolveLargestInput(spec)) return "bounds";
  return spec === WEEKDAY_FIELD ? value % 7 : value;
}

/**
 * Lists the numbers of a range with a step, as the cron library of the
 * server reads it, so that the words of a schedule name the times it runs
 * at.
 *
 * Args:
 *   low: The first number of the range.
 *   high: The last number of the range.
 *   step: The interval between two numbers.
 *   spec: The bounds of the field.
 *
 * Returns:
 *   The numbers of the range. A range whose two ends are equal is the whole
 *   field. A range whose first end is the larger one runs to the end of the
 *   field and on from its start.
 */
function listCronRange(
  low: number,
  high: number,
  step: number,
  spec: CronFieldSpec,
): number[] {
  const numbers: number[] = [];
  if (low === high) {
    for (let n = spec.min; n <= spec.max; n += step) numbers.push(n);
    return numbers;
  }
  if (low < high) {
    for (let n = low; n <= high; n += step) numbers.push(n);
    return numbers;
  }
  for (let n = low; n <= spec.max; n += step) numbers.push(n);
  // The second part starts where the step lands after the end of the field.
  let skipped = 0;
  const last = numbers.at(-1);
  if (last !== undefined) {
    const size = spec.max - spec.min + 1;
    const afterLast = spec.max - last;
    if (last - spec.min + step > size && afterLast < step) {
      skipped = step - afterLast;
    }
  }
  for (let n = spec.min + skipped; n <= high; n += step) numbers.push(n);
  return numbers;
}

/**
 * Reads one field of a cron expression: values, ranges, steps and `*`, in a
 * list. The syntax and the reading are those of the server, which accepts
 * unix-cron only.
 *
 * Args:
 *   field: The field as it is written.
 *   spec: The bounds and the names of the field.
 *
 * Returns:
 *   What the field names, or the sentence that says why it is refused.
 */
function parseCronField(
  field: string,
  spec: CronFieldSpec,
): CronFieldValues | string {
  const values = new Set<number>();
  let hasStar = false;
  for (const item of field.split(",")) {
    const [base = "", stepRaw, ...rest] = item.split("/");
    if (!base || rest.length > 0 || stepRaw === "") {
      return describeInvalidField(field, spec);
    }
    let step = 1;
    if (stepRaw !== undefined) {
      if (!/^\d+$/.test(stepRaw)) return describeInvalidField(field, spec);
      step = Number(stepRaw);
      if (step < 1) return `${spec.label} step must be 1 or more.`;
    }
    if (base === "*") {
      if (stepRaw === undefined) {
        hasStar = true;
      } else {
        for (const n of listCronRange(spec.min, spec.max, step, spec)) {
          values.add(n);
        }
      }
      continue;
    }
    const ends = base.split("-");
    if (ends.length > 2) return describeInvalidField(field, spec);
    const [lowRaw = "", highRaw] = ends;
    const low = parseCronAtom(lowRaw, spec);
    const high = highRaw === undefined ? low : parseCronAtom(highRaw, spec);
    if (low === null || high === null) return describeInvalidField(field, spec);
    if (low === "bounds" || high === "bounds") return describeBounds(spec);
    if (highRaw === undefined && stepRaw === undefined) {
      values.add(low);
      continue;
    }
    // A value with a step starts there and runs to the end of the field.
    const end = highRaw === undefined ? spec.max : high;
    for (const n of listCronRange(low, end, step, spec)) values.add(n);
  }
  return {
    raw: field,
    values: [...values].sort((a, b) => a - b),
    hasStar,
  };
}

/** The five fields of a cron expression, read. */
interface ParsedCron {
  readonly minute: CronFieldValues;
  readonly hour: CronFieldValues;
  readonly day: CronFieldValues;
  readonly month: CronFieldValues;
  readonly weekday: CronFieldValues;
}

/**
 * Reads a five-field cron expression.
 *
 * Args:
 *   cron: The expression as stored or typed.
 *
 * Returns:
 *   The five fields, or the sentence that says why the expression is
 *   refused.
 */
function parseCron(cron: string): ParsedCron | string {
  const trimmed = cron.trim();
  const fields = trimmed ? trimmed.split(/\s+/) : [];
  if (fields.length !== CRON_FIELDS.length) {
    return FIVE_FIELDS_SENTENCE;
  }
  const parsed: CronFieldValues[] = [];
  for (const [index, spec] of CRON_FIELDS.entries()) {
    const result = parseCronField(fields[index] ?? "", spec);
    if (typeof result === "string") return result;
    parsed.push(result);
  }
  const [minute, hour, day, month, weekday] = parsed;
  if (!minute || !hour || !day || !month || !weekday) {
    return FIVE_FIELDS_SENTENCE;
  }
  return { minute, hour, day, month, weekday };
}

/**
 * Tells whether a field stands for every value, as the cron library of the
 * server decides it. A field that lists every value counts as `*`. The day
 * of the month and the weekday are the exception: beside a weekday field
 * without a `*`, a day field that lists all 31 days stays a list, and the
 * other way round, and two lists run on a day that is in either of them.
 *
 * Args:
 *   field: The field to decide for.
 *   spec: The bounds of that field.
 *   cron: The expression the field is part of.
 *
 * Returns:
 *   True if the field puts no limit on the times of the schedule.
 */
function isEveryValue(
  field: CronFieldValues,
  spec: CronFieldSpec,
  cron: ParsedCron,
): boolean {
  if (field.hasStar) return true;
  if (field.values.length !== spec.max - spec.min + 1) return false;
  if (spec === DAY_FIELD) return cron.weekday.raw.includes("*");
  if (spec === WEEKDAY_FIELD) return cron.day.raw.includes("*");
  return true;
}

/**
 * Finds the day of the month that no month of the schedule has, such as
 * 31 February: the server refuses a schedule that can never run.
 *
 * Args:
 *   cron: The expression, read.
 *
 * Returns:
 *   The sentence that says which day never occurs, or null for a schedule
 *   with a real date.
 */
function describeImpossibleDate(cron: ParsedCron): string | null {
  const { day, month } = cron;
  const isAnyDay =
    day.values.length === 0 ||
    (!day.hasStar && isEveryValue(day, DAY_FIELD, cron));
  const isAnyMonth =
    month.values.length === 0 || (!month.hasStar && month.values.length === 12);
  if (isAnyDay || isAnyMonth) return null;
  const [firstDay = 1] = day.values;
  const longest = Math.max(
    ...month.values.map((value) => DAYS_IN_MONTH[value - 1] ?? 31),
  );
  if (firstDay <= longest) return null;
  const [onlyMonth] = month.values;
  return month.values.length === 1 && onlyMonth !== undefined
    ? `${MONTH_NAMES[onlyMonth - 1]} has no day ${firstDay}.`
    : `No month of this schedule has a day ${firstDay}.`;
}

/**
 * Validates a five-field UTC cron expression as the server does: unix-cron
 * syntax (wildcards, lists, ranges, steps, and month and weekday names)
 * within the bounds of each field, and at least one real date.
 *
 * Args:
 *   cron: Raw five-field cron string to validate.
 *
 * Returns:
 *   `null` when valid, or an actionable error message describing the first
 *   invalid field.
 */
export function validateCronExpression(cron: string): string | null {
  const parsed = parseCron(cron);
  if (typeof parsed === "string") return parsed;
  return describeImpossibleDate(parsed);
}

/** Weekday names by cron number, from Sunday (0). */
const WEEKDAY_NAMES: readonly string[] = [
  "Sunday",
  "Monday",
  "Tuesday",
  "Wednesday",
  "Thursday",
  "Friday",
  "Saturday",
];

/** The most times of day that a schedule names before it stays a cron. */
const MAX_LISTED_TIMES = 6;

/** "a", "a and b", "a, b and c". */
export function joinList(items: readonly string[]): string {
  if (items.length <= 1) return items.join("");
  return `${items.slice(0, -1).join(", ")} and ${items.at(-1)}`;
}

/**
 * Finds the interval of a minute or hour field whose values start at the
 * start of the field and keep one interval that divides it, so that the
 * interval also holds from the last value to the first of the next hour or
 * day.
 *
 * Args:
 *   values: The values of the field, in ascending order.
 *   spec: The bounds of the field.
 *
 * Returns:
 *   The interval, or null for values that keep none.
 */
function resolveEvenStep(
  values: readonly number[],
  spec: CronFieldSpec,
): number | null {
  const [first, second] = values;
  if (first !== spec.min || second === undefined) return null;
  const step = second - first;
  const size = spec.max - spec.min + 1;
  const isEven =
    size % step === 0 &&
    values.length === size / step &&
    values.every((value, index) => value === first + index * step);
  return isEven ? step : null;
}

/**
 * Lists the weekdays a schedule runs on, when the weekday alone decides the
 * day.
 *
 * Args:
 *   cron: The expression, read.
 *
 * Returns:
 *   The weekdays (Sunday as 0), all seven for a schedule of every day, or
 *   null for a schedule whose days depend on the day of the month.
 */
function listWeekdays(cron: ParsedCron): readonly number[] | null {
  const everyDay = [0, 1, 2, 3, 4, 5, 6];
  const isAnyDay = isEveryValue(cron.day, DAY_FIELD, cron);
  const isAnyWeekday = isEveryValue(cron.weekday, WEEKDAY_FIELD, cron);
  if (isAnyDay) return isAnyWeekday ? everyDay : cron.weekday.values;
  // Two lists run on a day that is in either: only two lists of every day
  // are sure to mean every day.
  const listsAllDays = cron.day.values.length === 31;
  if (isAnyWeekday) return listsAllDays ? everyDay : null;
  return listsAllDays && cron.weekday.values.length === 7 ? everyDay : null;
}

/**
 * Formats common five-field UTC cron expressions into concise English phrases.
 *
 * Recognizes fixed daily schedules (one time or a short list of hours),
 * schedules on one weekday, on a list of weekdays or on Monday to Friday,
 * hourly schedules, and simple minute/hour step intervals. The words come
 * from the values that the fields name (`parseCronField`), so a range, a
 * list and a step that name the same times have the same words, and the
 * words name the times at which the server runs the schedule. Less common
 * expressions have no words: every place that shows a schedule decides with
 * this one function whether it prints words or the expression.
 *
 * Args:
 *   cron: Five-field UTC cron expression.
 *
 * Returns:
 *   Human-readable schedule summary when recognized, otherwise null.
 */
export function formatCronWords(cron: string): string | null {
  const parsed = parseCron(cron);
  if (typeof parsed === "string") return null;
  if (describeImpossibleDate(parsed) !== null) return null;
  if (!isEveryValue(parsed.month, MONTH_FIELD, parsed)) return null;
  const weekdays = listWeekdays(parsed);
  if (weekdays === null) return null;
  const isEveryDay = weekdays.length === 7;
  const isEveryHour = isEveryValue(parsed.hour, HOUR_FIELD, parsed);

  const minutes = parsed.minute.values;
  const isEveryMinute = isEveryValue(parsed.minute, MINUTE_FIELD, parsed);
  const minuteStep = resolveEvenStep(minutes, MINUTE_FIELD);
  if (isEveryMinute || minuteStep !== null) {
    if (!isEveryDay || !isEveryHour) return null;
    return isEveryMinute ? "every minute" : `every ${minuteStep} minutes`;
  }
  const [minute] = minutes;
  if (minutes.length !== 1 || minute === undefined) return null;

  const hours = parsed.hour.values;
  const hourStep = resolveEvenStep(hours, HOUR_FIELD);
  if (isEveryHour || hourStep !== null) {
    if (!isEveryDay) return null;
    const unit = isEveryHour ? "hour" : `${hourStep} hours`;
    return `every ${unit} at :${String(minute).padStart(2, "0")} UTC`;
  }

  const [hour] = hours;
  if (hours.length === 1 && hour !== undefined) {
    const time = `${formatUtcClockTime(hour, minute)} UTC`;
    if (isEveryDay) return `daily at ${time}`;
    if (weekdays.join(",") === "1,2,3,4,5") return `weekdays at ${time}`;
    // Monday first, Sunday last.
    const names = [...weekdays]
      .sort((a, b) => ((a + 6) % 7) - ((b + 6) % 7))
      .map((day) => WEEKDAY_NAMES[day] ?? "");
    if (names.length === 1) return `weekly on ${names[0]} at ${time}`;
    return `${joinList(names)} at ${time}`;
  }

  // A short list of hours: "daily at 6:00 AM, 12:00 PM and 6:00 PM UTC".
  if (isEveryDay && hours.length <= MAX_LISTED_TIMES) {
    const times = hours.map((value) => formatUtcClockTime(value, minute));
    return `daily at ${joinList(times)} UTC`;
  }

  return null;
}

/** Minutes between two looks of AQuA at the schedule. */
const START_INTERVAL_MINUTES = 15;

/** The sentence under a schedule whose times are closer than the looks. */
export const CRON_START_LIMIT_SENTENCE = `AQuA starts at most one investigation every ${START_INTERVAL_MINUTES} minutes.`;

/**
 * Tells whether a schedule names two times less than 15 minutes apart.
 *
 * AQuA looks at the schedule every 15 minutes and starts one investigation
 * when a time passed, so such a schedule starts fewer investigations than
 * it names times.
 *
 * Args:
 *   cron: Five-field UTC cron expression.
 *
 * Returns:
 *   True when two times of one hour, or the last time of an hour and the
 *   first of the next one, are less than 15 minutes apart. False for an
 *   expression that cannot be read.
 */
export function exceedsCronStartLimit(cron: string): boolean {
  const parsed = parseCron(cron);
  if (typeof parsed === "string") return false;
  // A bare star names no values: it stands for every minute, every hour.
  if (parsed.minute.hasStar) return true;
  const minutes = parsed.minute.values;
  const hasCloseMinutes = minutes.some((minute, index) => {
    const previous = minutes[index - 1];
    return previous !== undefined && minute - previous < START_INTERVAL_MINUTES;
  });
  if (hasCloseMinutes) return true;
  const first = minutes[0];
  const last = minutes[minutes.length - 1];
  if (first === undefined || last === undefined) return false;
  const hours = parsed.hour.values;
  const hasNeighborHours =
    parsed.hour.hasStar ||
    hours.some((hour) => hours.includes((hour + 1) % 24));
  return hasNeighborHours && 60 - last + first < START_INTERVAL_MINUTES;
}

/**
 * Writes a cron expression with one space between its fields.
 *
 * Args:
 *   cron: The expression as stored or typed.
 *
 * Returns:
 *   The expression without outer spaces and with single spaces inside.
 */
export function normalizeCron(cron: string): string {
  return cron.trim().replace(/\s+/g, " ");
}

/**
 * Names a schedule without words in plain text, marked as a cron expression.
 *
 * Args:
 *   cron: The expression as stored or typed.
 *
 * Returns:
 *   "schedule {expression} (cron)", with the expression normalized.
 */
export function formatCronExpression(cron: string): string {
  return `schedule ${normalizeCron(cron)} (cron)`;
}
