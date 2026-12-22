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
  CRON_START_LIMIT_SENTENCE,
  exceedsCronStartLimit,
  formatCronExpression,
  formatCronWords,
  normalizeCron,
  validateCronExpression,
} from "./cron";

describe("validateCronExpression", () => {
  it("accepts valid five-field cron schedules including steps, ranges, lists, and names", () => {
    expect(validateCronExpression("0 12 * * *")).toBeNull();
    expect(validateCronExpression("0  12   * * *")).toBeNull();
    expect(validateCronExpression("05 007 * * *")).toBeNull();
    expect(validateCronExpression("*/15 * * * *")).toBeNull();
    expect(validateCronExpression("0 */6 * * *")).toBeNull();
    expect(validateCronExpression("0 9 * * 1-5")).toBeNull();
    expect(validateCronExpression("0 9 * * MON-FRI")).toBeNull();
    expect(validateCronExpression("0,30 8-18/2 1-15 1-12 0-7")).toBeNull();
    expect(validateCronExpression("15 2 1 JAN,JUN SUN")).toBeNull();
  });

  it("quotes a long field up to 24 characters", () => {
    expect(validateCronExpression(`0 6 * * ${"MON,".repeat(10)}`)).toBe(
      'Day of week cannot be "MON,MON,MON,MON,MON,MON,…".',
    );
    expect(validateCronExpression("a 6 * * *")).toBe('Minute cannot be "a".');
  });

  it("rejects empty strings and wrong field counts", () => {
    expect(validateCronExpression("")).toContain("Enter five fields:");
    expect(validateCronExpression("   ")).toContain("Enter five fields:");
    expect(validateCronExpression("0 12 * *")).toContain("five fields");
    expect(validateCronExpression("0 12 * * * *")).toBe(
      "Enter five fields: minute, hour, day of month, month and day of week.",
    );
  });

  it("rejects arbitrary non-cron text, negative numbers, and malformed syntax", () => {
    expect(validateCronExpression("a b c d e")).toBe('Minute cannot be "a".');
    expect(validateCronExpression("-1 5 * * *")).toContain("Minute cannot be");
    expect(validateCronExpression("0 12 * * foo")).toContain(
      'Day of week cannot be "foo".',
    );
    expect(validateCronExpression("0,,5 12 * * *")).toContain(
      "Minute cannot be",
    );
    expect(validateCronExpression("0/5/2 12 * * *")).toContain(
      "Minute cannot be",
    );
  });

  it("rejects out-of-range values and a step of zero across all five fields", () => {
    expect(validateCronExpression("99 25 * * *")).toBe(
      "Minute must be between 0 and 59.",
    );
    expect(validateCronExpression("0 25 * * *")).toBe(
      "Hour must be between 0 and 23.",
    );
    expect(validateCronExpression("0 0-30 * * *")).toBe(
      "Hour must be between 0 and 23.",
    );
    expect(validateCronExpression("0 12 32 13 9")).toBe(
      "Day of month must be between 1 and 31.",
    );
    expect(validateCronExpression("0 12 15 13 0")).toBe(
      "Month must be between 1 and 12.",
    );
    expect(validateCronExpression("0 12 15 6 9")).toBe(
      "Day of week must be between 0 and 7.",
    );
    expect(validateCronExpression("*/0 * * * *")).toBe(
      "Minute step must be 1 or more.",
    );
    expect(validateCronExpression("0 12 0 * *")).toBe(
      "Day of month must be between 1 and 31.",
    );
  });

  it("accepts what the server runs: a range that wraps and a step of any size", () => {
    expect(validateCronExpression("30-10 * * * *")).toBeNull();
    expect(validateCronExpression("0 23-1 * * *")).toBeNull();
    expect(validateCronExpression("0 6 * * SAT-MON")).toBeNull();
    expect(validateCronExpression("0 6 * DEC-JAN *")).toBeNull();
    expect(validateCronExpression("*/99 * * * *")).toBeNull();
    expect(validateCronExpression("0 */24 * * *")).toBeNull();
  });

  it("refuses a date that never exists, as the server does", () => {
    expect(validateCronExpression("0 6 31 2 *")).toBe(
      "February has no day 31.",
    );
    expect(validateCronExpression("0 6 30,31 FEB *")).toBe(
      "February has no day 30.",
    );
    expect(validateCronExpression("0 6 31 4,6,9,11 *")).toBe(
      "No month of this schedule has a day 31.",
    );
    expect(validateCronExpression("0 6 29 2 *")).toBeNull();
    expect(validateCronExpression("0 6 31 1,2 *")).toBeNull();
    expect(validateCronExpression("0 6 30,31 4 *")).toBeNull();
    expect(formatCronWords("0 6 31 2 *")).toBeNull();
  });
});

describe("formatCronWords", () => {
  it("formats daily, weekday, hourly, and step schedules into readable UTC descriptions", () => {
    expect(formatCronWords("0 12 * * *")).toBe("daily at 12:00 PM UTC");
    expect(formatCronWords("0  12 * * *")).toBe("daily at 12:00 PM UTC");
    expect(formatCronWords("05 007 * * *")).toBe("daily at 7:05 AM UTC");
    expect(formatCronWords("*/15 * * * *")).toBe("every 15 minutes");
    expect(formatCronWords("*/1 * * * *")).toBe("every minute");
    expect(formatCronWords("15 * * * *")).toBe("every hour at :15 UTC");
    // The same schedule written as a step has the same words.
    expect(formatCronWords("15 */1 * * *")).toBe("every hour at :15 UTC");
    expect(formatCronWords("0 */6 * * *")).toBe("every 6 hours at :00 UTC");
    // A step that does not divide the day names its times: the last one and
    // the first of the next day are not that far apart.
    expect(formatCronWords("0 */5 * * *")).toBe(
      "daily at 12:00 AM, 5:00 AM, 10:00 AM, 3:00 PM and 8:00 PM UTC",
    );
    expect(formatCronWords("0 0,23 * * *")).toBe(
      "daily at 12:00 AM and 11:00 PM UTC",
    );
    expect(formatCronWords("*/7 * * * *")).toBeNull();
    expect(formatCronWords("0,45 * * * *")).toBeNull();
    expect(formatCronWords("0 9 * * 1-5")).toBe("weekdays at 9:00 AM UTC");
    expect(formatCronWords("30 14 * * MON-FRI")).toBe(
      "weekdays at 2:30 PM UTC",
    );
    expect(formatCronWords("0 12 * * 1,2,3,4,5")).toBe(
      "weekdays at 12:00 PM UTC",
    );
    expect(formatCronWords("0 12 * * 5,4,3,2,1")).toBe(
      "weekdays at 12:00 PM UTC",
    );
  });

  it("names one weekday, a list of weekdays and a list of hours", () => {
    // One weekday, by number or by name; 0 and 7 are both Sunday.
    expect(formatCronWords("0 12 * * 1")).toBe(
      "weekly on Monday at 12:00 PM UTC",
    );
    expect(formatCronWords("0 12 * * MON")).toBe(
      "weekly on Monday at 12:00 PM UTC",
    );
    expect(formatCronWords("30 6 * * mon")).toBe(
      "weekly on Monday at 6:30 AM UTC",
    );
    expect(formatCronWords("0 12 * * 0")).toBe(
      "weekly on Sunday at 12:00 PM UTC",
    );
    expect(formatCronWords("0 12 * * 7")).toBe(
      "weekly on Sunday at 12:00 PM UTC",
    );
    expect(formatCronWords("0 12 * * 0,7")).toBe(
      "weekly on Sunday at 12:00 PM UTC",
    );

    // A list of weekdays, Monday first, whatever the order typed.
    expect(formatCronWords("0 12 * * 1,3,5")).toBe(
      "Monday, Wednesday and Friday at 12:00 PM UTC",
    );
    expect(formatCronWords("0 12 * * SUN,sat")).toBe(
      "Saturday and Sunday at 12:00 PM UTC",
    );
    expect(formatCronWords("0 12 * * 5,1,1")).toBe(
      "Monday and Friday at 12:00 PM UTC",
    );

    // A list of hours, in ascending order, at most six.
    expect(formatCronWords("0 6,12,18 * * *")).toBe(
      "daily at 6:00 AM, 12:00 PM and 6:00 PM UTC",
    );
    expect(formatCronWords("15 18,6 * * *")).toBe(
      "daily at 6:15 AM and 6:15 PM UTC",
    );
    expect(formatCronWords("0 1,4,8,12,16,20 * * *")).toBe(
      "daily at 1:00 AM, 4:00 AM, 8:00 AM, 12:00 PM, 4:00 PM and 8:00 PM UTC",
    );
  });

  it("has the same words for one schedule, however its fields are written", () => {
    // A range is its list.
    expect(formatCronWords("0 6 * * 1-3")).toBe(
      "Monday, Tuesday and Wednesday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * 6-7")).toBe(
      "Saturday and Sunday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6-8,12 * * *")).toBe(
      "daily at 6:00 AM, 7:00 AM, 8:00 AM and 12:00 PM UTC",
    );
    expect(formatCronWords("0 6,6 * * *")).toBe("daily at 6:00 AM UTC");
    // A list at one interval from the start of the field is its step.
    expect(formatCronWords("0,15,30,45 * * * *")).toBe("every 15 minutes");
    expect(formatCronWords("0 0,6,12,18 * * *")).toBe(
      "every 6 hours at :00 UTC",
    );
    // A step of one, a full range and a full list are every value.
    expect(formatCronWords("30 0-23 * * *")).toBe("every hour at :30 UTC");
    expect(formatCronWords("0-59 * * * *")).toBe("every minute");
    expect(formatCronWords("0 0 */1 * *")).toBe("daily at 12:00 AM UTC");
    expect(formatCronWords("0 0 1-31 1-12 *")).toBe("daily at 12:00 AM UTC");
    expect(formatCronWords("0 0 * JAN-DEC */1")).toBe("daily at 12:00 AM UTC");
    expect(formatCronWords("0 12 * * 0,1,2,3,4,5,6")).toBe(
      "daily at 12:00 PM UTC",
    );
    expect(formatCronWords("0 6 * * 0-6")).toBe("daily at 6:00 AM UTC");
  });

  it("names the weekdays that a step and a range to Sunday fire on", () => {
    // A value with a step ends on Saturday: no second Sunday.
    expect(formatCronWords("0 6 * * 1/2")).toBe(
      "Monday, Wednesday and Friday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * 1-5/2")).toBe(
      "Monday, Wednesday and Friday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * 5/1")).toBe(
      "Friday and Saturday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * */2")).toBe(
      "Tuesday, Thursday, Saturday and Sunday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * */7")).toBe(
      "weekly on Sunday at 6:00 AM UTC",
    );
    // A range that ends on the Sunday written as 0 runs to the week's end.
    expect(validateCronExpression("0 6 * * FRI-SUN")).toBeNull();
    expect(formatCronWords("0 6 * * FRI-SUN")).toBe(
      "Friday, Saturday and Sunday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * 5-0")).toBe(
      "Friday, Saturday and Sunday at 6:00 AM UTC",
    );
    // Any range that wraps runs to the end of the field and on from its
    // start.
    expect(formatCronWords("0 6 * * SAT-MON")).toBe(
      "Monday, Saturday and Sunday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 23-1 * * *")).toBe(
      "daily at 12:00 AM, 1:00 AM and 11:00 PM UTC",
    );
  });

  it("reads a range with equal ends and a step on the last value as the whole field, as the server does", () => {
    expect(formatCronWords("0 6-6 * * *")).toBe("every hour at :00 UTC");
    expect(formatCronWords("0-0 * * * *")).toBe("every minute");
    expect(formatCronWords("0 6 * * 1-1")).toBe("daily at 6:00 AM UTC");
    expect(formatCronWords("59/2 * * * *")).toBe("every 2 minutes");
    expect(formatCronWords("0 23/2 * * *")).toBe("every 2 hours at :00 UTC");
    expect(formatCronWords("0 6 * * 6/2")).toBe(
      "Tuesday, Thursday, Saturday and Sunday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * 7/2")).toBe(
      "Tuesday, Thursday, Saturday and Sunday at 6:00 AM UTC",
    );
    expect(formatCronWords("0 6 * * 7/1")).toBe("daily at 6:00 AM UTC");
    // A step as large as the field leaves its first value.
    expect(formatCronWords("*/60 * * * *")).toBe("every hour at :00 UTC");
    expect(formatCronWords("0 6/24 * * *")).toBe("daily at 6:00 AM UTC");
  });

  it("has no words for a custom or invalid schedule, however it is spaced", () => {
    expect(formatCronWords("")).toBeNull();
    expect(formatCronWords("0 12 * *")).toBeNull();
    expect(formatCronWords("0 0 1 * *")).toBeNull();
    expect(formatCronWords("  0  0 1 *   * ")).toBeNull();
    expect(formatCronWords("99 99 * * *")).toBeNull();
    // Past the limits of the forms above an expression has no words.
    expect(formatCronWords("0 0,3,6,9,12,15,18 * * *")).toBeNull();
    expect(formatCronWords("0 12 * * 1,9")).toBeNull();
    expect(formatCronWords("0 6,25 * * *")).toBeNull();
    expect(formatCronWords("0,20 * * * *")).toBeNull();
    expect(formatCronWords("*/15 6 * * *")).toBeNull();
    expect(formatCronWords("0 */6 * * 1")).toBeNull();
    // Every day of the month beside some weekdays: crons disagree.
    expect(formatCronWords("0 12 1-31 * 1")).toBeNull();
    expect(formatCronWords("0 12 1 * 0-6")).toBeNull();
    expect(formatCronWords("0 6 */1 * 1")).toBeNull();
    expect(formatCronWords("0 6 15 * */1")).toBeNull();
    expect(formatCronWords("0 12 1 * 1")).toBeNull();
    expect(formatCronWords("0 6,12 * * 1")).toBeNull();
    expect(formatCronWords("0 12 */3 * *")).toBeNull();
  });
});

describe("a schedule without words", () => {
  it("is written with single spaces and marked as a cron expression", () => {
    expect(normalizeCron("  */7  3 1 *   2 ")).toBe("*/7 3 1 * 2");
    expect(formatCronExpression("*/7  3 1 * 2")).toBe(
      "schedule */7 3 1 * 2 (cron)",
    );
  });
});

describe("exceedsCronStartLimit", () => {
  it("is true for times less than 15 minutes apart", () => {
    expect(exceedsCronStartLimit("*/5 * * * *")).toBe(true);
    expect(exceedsCronStartLimit("* * * * *")).toBe(true);
    expect(exceedsCronStartLimit("0,10 6 * * *")).toBe(true);
    // The last time of an hour and the first of the next one.
    expect(exceedsCronStartLimit("5,55 * * * *")).toBe(true);
  });

  it("is false for times 15 minutes apart or more, and for no schedule", () => {
    expect(exceedsCronStartLimit("*/15 * * * *")).toBe(false);
    expect(exceedsCronStartLimit("0 6 * * *")).toBe(false);
    expect(exceedsCronStartLimit("5,55 6 * * *")).toBe(false);
    expect(exceedsCronStartLimit("not a cron")).toBe(false);
  });

  it("has one sentence for the limit", () => {
    expect(CRON_START_LIMIT_SENTENCE).toBe(
      "AQuA starts at most one investigation every 15 minutes.",
    );
  });
});
