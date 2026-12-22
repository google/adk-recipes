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
import type { InsightView, InvestigationListItem } from "../aqua-types";
import {
  isIdQuery,
  listMatchingInsights,
  listMatchingInvestigations,
  mergeInsightMatches,
} from "../palette-search";

const mkInsight = (id: string, label: string): InsightView => ({
  insight_id: id,
  observed_agent_key: "agent-a",
  label,
  status: "NEW",
  occurrence_count: 1,
  trajectory_count: 2,
  impact: 1,
  last_investigation_at: null,
  diagnosis: "",
});

const mkInv = (id: string): InvestigationListItem => ({
  investigation_id: id,
  observed_agent_key: "agent-a",
  created_at: "2026-01-01T00:00:00Z",
  finished_at: null,
  status: "done",
  elapsed_seconds: 10,
  metrics_passed: 1,
  metrics_failed: 0,
  metrics_errored: 0,
  error: null,
});

describe("palette-search", () => {
  it("recognizes short/full id queries", () => {
    expect(isIdQuery("abcd1234")).toBe(true);
    expect(isIdQuery("inv_2026_01")).toBe(true);
    expect(isIdQuery("planner")).toBe(false);
    expect(isIdQuery("abc12")).toBe(false);
  });

  it("ranks id prefix matches ahead of label matches and deduplicates merges", () => {
    const a = mkInsight("1234abcd", "timeout bug");
    const b = mkInsight("9999ffff", "1234 mentioned in label");
    const c = mkInsight("8888eeee", "another timeout");
    expect(
      listMatchingInsights([b, a], "1234", 5).map((i) => i.insight_id),
    ).toEqual(["1234abcd", "9999ffff"]);
    expect(
      mergeInsightMatches([a], [a, c], 5).map((i) => i.insight_id),
    ).toEqual(["1234abcd", "8888eeee"]);
  });

  it("matches investigations by id prefix", () => {
    const list = [mkInv("inv-1001"), mkInv("inv-2002")];
    expect(
      listMatchingInvestigations(list, "inv-2", 5).map(
        (i) => i.investigation_id,
      ),
    ).toEqual(["inv-2002"]);
  });

  it("matches investigations by their window, after the ones matched by id", () => {
    const list = [
      {
        ...mkInv("aaaa1111"),
        window_start: "2026-12-10T12:00:00Z",
        window_end: "2026-12-10T18:00:00Z",
      },
      { ...mkInv("dec1bbbb") },
      {
        ...mkInv("cccc3333"),
        window_start: "2026-12-09T12:00:00Z",
        window_end: "2026-12-09T18:00:00Z",
      },
    ];
    expect(
      listMatchingInvestigations(list, "dec 10", 5).map(
        (i) => i.investigation_id,
      ),
    ).toEqual(["aaaa1111"]);
    // An id that starts with the search stands first.
    expect(
      listMatchingInvestigations(list, "dec 1", 5).map(
        (i) => i.investigation_id,
      ),
    ).toEqual(["aaaa1111"]);
    expect(
      listMatchingInvestigations(list, "dec1", 5).map(
        (i) => i.investigation_id,
      ),
    ).toEqual(["dec1bbbb"]);
  });

  it("matches a scheduled investigation by the label of its row", () => {
    const list = [
      { ...mkInv("ba07f226"), due_at: "2026-12-10T22:52:00Z" },
      mkInv("cccc3333"),
    ];
    expect(
      listMatchingInvestigations(list, "due dec 10", 5).map(
        (i) => i.investigation_id,
      ),
    ).toEqual(["ba07f226"]);
  });
});
