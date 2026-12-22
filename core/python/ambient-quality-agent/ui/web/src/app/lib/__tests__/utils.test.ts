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
  compareNewestFirst,
  formatSentenceCase,
  formatShortTrajectoryId,
} from "../utils";

describe("formatSentenceCase", () => {
  it("capitalizes the first letter and leaves the rest alone", () => {
    expect(formatSentenceCase("errors")).toBe("Errors");
    expect(formatSentenceCase("no data")).toBe("No data");
    expect(formatSentenceCase("AQuA investigation")).toBe("AQuA investigation");
    expect(formatSentenceCase("")).toBe("");
  });
});

describe("formatShortTrajectoryId", () => {
  it("leaves short IDs unchanged", () => {
    expect(formatShortTrajectoryId("run-42")).toBe("run-42");
    expect(formatShortTrajectoryId("session-991a")).toBe("session-991a");
    expect(formatShortTrajectoryId("")).toBe("");
  });

  it("keeps leading 8 hex characters for UUIDs", () => {
    expect(
      formatShortTrajectoryId("8f3c2a1b-4d5e-4f7a-8b9c-0d1e2f3a4b5c"),
    ).toBe("8f3c2a1b…");
  });

  it("keeps the trailing segment for slash paths with short leaves", () => {
    expect(formatShortTrajectoryId("sessions/team-a/turn-2")).toBe("…/turn-2");
    expect(
      formatShortTrajectoryId("projects/demo/locations/us/sessions/sess-07"),
    ).toBe("…/sess-07");
  });

  it("keeps the trailing 8 characters for long prefixed or timestamped IDs", () => {
    expect(
      formatShortTrajectoryId("task_20251202_041242_095_99ba2325_a63db5e8"),
    ).toBe("…a63db5e8");
    expect(formatShortTrajectoryId("case-0123456789ab")).toBe("…456789ab");
    expect(
      formatShortTrajectoryId(
        "projects/demo/sessions/task_20251202_041242_095_99ba2325_a63db5e8",
      ),
    ).toBe("…a63db5e8");
  });
});

describe("compareNewestFirst", () => {
  it("sorts the newest time first and a record without a time last", () => {
    const times = [
      null,
      "2026-12-03T10:00:00Z",
      undefined,
      "2026-12-05T10:00:00Z",
      "",
      "2026-12-04T10:00:00Z",
    ];
    expect([...times].sort(compareNewestFirst).slice(0, 3)).toEqual([
      "2026-12-05T10:00:00Z",
      "2026-12-04T10:00:00Z",
      "2026-12-03T10:00:00Z",
    ]);
    expect(compareNewestFirst(null, undefined)).toBe(0);
  });

  it("orders by the instant, whatever the spelling of the offset or the fraction", () => {
    // As text, "00Z" sorts after "00.5Z" and "12:00" after "11:00".
    expect(
      compareNewestFirst("2026-12-04T10:00:00Z", "2026-12-04T10:00:00.5Z"),
    ).toBeGreaterThan(0);
    expect(
      compareNewestFirst("2026-12-04T12:00:00+02:00", "2026-12-04T11:00:00Z"),
    ).toBeGreaterThan(0);
    expect(compareNewestFirst("not a time", "2026-12-04T11:00:00Z")).toBe(1);
  });

  it("orders two times of one millisecond as text, the later text first", () => {
    // Python writes six digits; `Date.parse` keeps three.
    const earlier = "2026-12-04T10:00:00.123456+00:00";
    const later = "2026-12-04T10:00:00.123789+00:00";
    expect(Date.parse(earlier)).toBe(Date.parse(later));
    expect(compareNewestFirst(earlier, later)).toBeGreaterThan(0);
    expect(compareNewestFirst(later, earlier)).toBeLessThan(0);
    expect([earlier, later].sort(compareNewestFirst)).toEqual([later, earlier]);
    expect(compareNewestFirst(later, later)).toBe(0);
  });

  it("gives one instant in two spellings a defined order", () => {
    const offset = "2026-12-04T10:00:00+00:00";
    const zulu = "2026-12-04T10:00:00Z";
    expect(compareNewestFirst(offset, zulu)).toBeGreaterThan(0);
    expect(compareNewestFirst(zulu, offset)).toBeLessThan(0);
  });

  it("orders two texts that are no time as text, the later text first", () => {
    expect(compareNewestFirst("alpha", "beta")).toBeGreaterThan(0);
    expect(compareNewestFirst("beta", "alpha")).toBeLessThan(0);
    expect(compareNewestFirst("alpha", "alpha")).toBe(0);
    expect(["alpha", "gamma", "beta"].sort(compareNewestFirst)).toEqual([
      "gamma",
      "beta",
      "alpha",
    ]);
    // A text that is no time still sorts after every time.
    expect(compareNewestFirst("zzz", "2026-12-04T11:00:00Z")).toBe(1);
  });
});
