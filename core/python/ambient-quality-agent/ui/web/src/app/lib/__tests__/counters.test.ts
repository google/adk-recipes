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
  COUNTER_FIELDS,
  count,
  RECURRING_OCCURRENCES_HELP,
  RECURRING_OCCURRENCES_LABEL,
} from "../counters";

describe("COUNTER_FIELDS", () => {
  const labelOf = (key: string) =>
    COUNTER_FIELDS.find((field) => field.key === key)?.label;

  it("names the outcome of a metric a verdict, a failed one a finding and a group of findings a candidate insight", () => {
    expect(labelOf("rubrics_generated")).toBe("Verdicts");
    expect(
      COUNTER_FIELDS.find((field) => field.key === "rubrics_generated")?.help,
    ).toBe("One verdict of one metric on one trajectory, passed or failed.");
    expect(labelOf("findings_generated")).toBe("Findings");
    expect(labelOf("findings_errored")).toBe("Findings with a grouping error");
    expect(labelOf("findings_unclustered")).toBe("Findings not grouped");
    expect(labelOf("clusters_created")).toBe("Candidate insights");
    expect(labelOf("trajectories_ingested")).toBe("Completely ingested");
    expect(labelOf("trajectories_evaluated_with_risk_signals")).toBe(
      "With risk signals",
    );
  });

  it("gives the counter of recurring insights one name and one definition", () => {
    const field = COUNTER_FIELDS.find(
      (entry) => entry.key === "insights_recurring",
    );
    expect(field?.label).toBe(RECURRING_OCCURRENCES_LABEL);
    expect(field?.label).toBe("Recurring occurrences");
    expect(field?.help).toBe(RECURRING_OCCURRENCES_HELP);
  });

  it("uses no word of the engine in a label or a help text", () => {
    for (const field of COUNTER_FIELDS) {
      expect(`${field.label} ${field.help}`).not.toMatch(
        /rubric|conversation|eval service| -- |\bchecks?\b|cluster|triage|producer|worker|ungrounded|verification|sighting|defect signature|this defect/i,
      );
    }
  });
});

describe("count", () => {
  it("reads a counter as a non-negative number", () => {
    expect(count(12)).toBe(12);
    expect(count(0)).toBe(0);
  });

  it("reads a missing, negative or non-numeric counter as zero, never NaN", () => {
    expect(count(undefined)).toBe(0);
    expect(count(null)).toBe(0);
    expect(count(-3)).toBe(0);
    expect(count(Number.NaN)).toBe(0);
    expect(count(Number.POSITIVE_INFINITY)).toBe(0);
  });
});
