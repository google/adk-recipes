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
import { counters } from "../__fixtures__/counters";
import { buildInvestigation } from "../__fixtures__/investigations";
import type { InvestigationListItem } from "../aqua-types";
import {
  DEFAULT_INVESTIGATION_SORT,
  sortInvestigations,
} from "../investigation-sort";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
} from "../table-sort";

const NOW_MS = Date.parse("2026-12-04T12:10:00Z");

/** A finished investigation that was created, finished and had its
 *  window at one instant; `passed` of 100 evaluated trajectories, or no
 *  counters for null. */
function buildSortRow(
  id: string,
  createdAt: string,
  passed: number | null,
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return buildInvestigation({
    investigation_id: id,
    observed_agent_key: "travel_desk_agent",
    created_at: createdAt,
    finished_at: createdAt,
    window_start: createdAt,
    window_end: createdAt,
    counters:
      passed === null
        ? undefined
        : counters({
            trajectories_scanned: 400,
            trajectories_ingested: 100,
            trajectories_evaluated: 100,
            trajectories_eval_passed: passed,
            trajectories_eval_failed: 100 - passed,
            insights_created: passed % 3,
            insights_recurring: 2,
          }),
    ...overrides,
  });
}

describe("table-sort", () => {
  it("keeps a row without a value last in both directions", () => {
    expect(compareNullableNumber(1, 2, 1)).toBeLessThan(0);
    expect(compareNullableNumber(1, 2, -1)).toBeGreaterThan(0);
    expect(compareNullableNumber(null, 2, 1)).toBeGreaterThan(0);
    expect(compareNullableNumber(null, 2, -1)).toBeGreaterThan(0);
    expect(compareNullableNumber(2, undefined, -1)).toBeLessThan(0);
    expect(compareNullableNumber(null, Number.NaN, 1)).toBe(0);
  });

  it("compares texts without regard to case, numbers in numeric order, and an empty text last", () => {
    expect(compareText("alpha", "Beta", 1)).toBeLessThan(0);
    expect(compareText("metric_10", "metric_9", 1)).toBeGreaterThan(0);
    expect(compareText("", "a", 1)).toBeGreaterThan(0);
    expect(compareText("", "a", -1)).toBeGreaterThan(0);
  });

  it("keeps the given order between rows that compare equal", () => {
    const rows = [
      { id: "a", value: 2 },
      { id: "b", value: 1 },
      { id: "c", value: 2 },
      { id: "d", value: null },
    ];
    const sorted = (direction: "asc" | "desc") =>
      sortRowsStable(rows, direction, (a, b, dir) =>
        compareNullableNumber(a.value, b.value, dir),
      ).map((row) => row.id);
    expect(sorted("desc")).toEqual(["a", "c", "b", "d"]);
    expect(sorted("asc")).toEqual(["b", "a", "c", "d"]);
  });
});

describe("sortInvestigations", () => {
  const newest = buildSortRow("inv-3", "2026-12-04T12:00:00Z", 70);
  const failed = buildSortRow("inv-2", "2026-12-04T06:00:00Z", null, {
    status: "failed",
    error: "quota",
    trigger_type: "manual",
  });
  const oldest = buildSortRow("inv-1", "2026-12-04T00:00:00Z", 90);
  const list = [newest, failed, oldest];
  const ids = (items: readonly InvestigationListItem[]) =>
    items.map((item) => item.investigation_id);

  it("returns the list as it is for the newest window first", () => {
    expect(sortInvestigations(list, DEFAULT_INVESTIGATION_SORT, NOW_MS)).toBe(
      list,
    );
  });

  it("sorts by the value a cell prints and keeps an investigation without it last", () => {
    expect(
      ids(
        sortInvestigations(
          list,
          { active: "passRate", direction: "desc" },
          NOW_MS,
        ),
      ),
    ).toEqual(["inv-1", "inv-3", "inv-2"]);
    expect(
      ids(
        sortInvestigations(
          list,
          { active: "passRate", direction: "asc" },
          NOW_MS,
        ),
      ),
    ).toEqual(["inv-3", "inv-1", "inv-2"]);
    expect(
      ids(
        sortInvestigations(
          list,
          { active: "window", direction: "asc" },
          NOW_MS,
        ),
      ),
    ).toEqual(["inv-1", "inv-2", "inv-3"]);
    // By the words of the cell: "Done" before "Failed", "Manual" before
    // "Scheduled"; the newest first decides between equal rows.
    expect(
      ids(
        sortInvestigations(
          list,
          { active: "status", direction: "asc" },
          NOW_MS,
        ),
      ),
    ).toEqual(["inv-3", "inv-1", "inv-2"]);
    expect(
      ids(
        sortInvestigations(
          list,
          { active: "trigger", direction: "desc" },
          NOW_MS,
        ),
      ),
    ).toEqual(["inv-3", "inv-1", "inv-2"]);
  });
});
