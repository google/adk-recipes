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
import { ALERT_RULES, describeAlert } from "../alerts";

describe("The alert of an investigation", () => {
  it("names the reason with its count", () => {
    expect(describeAlert({ reason: "new_insights", count: 3 })).toBe(
      "3 new insights",
    );
    expect(describeAlert({ reason: "new_insights", count: 1 })).toBe(
      "1 new insight",
    );
    expect(describeAlert({ reason: "evaluation_errors", count: 1200 })).toBe(
      "1,200 evaluation errors",
    );
    // These two carry no count.
    expect(describeAlert({ reason: "investigation_failed", count: 0 })).toBe(
      "the investigation failed",
    );
    expect(describeAlert({ reason: "ungrouped_failures", count: 0 })).toBe(
      "failed trajectories that no insight accounts for",
    );
  });

  it("says nothing for an investigation without an alert, and prints a reason it does not know", () => {
    expect(describeAlert(null)).toBeNull();
    expect(describeAlert(undefined)).toBeNull();
    expect(describeAlert({ reason: "", count: 0 })).toBeNull();
    expect(describeAlert({ reason: "budget_exhausted", count: 2 })).toBe(
      "budget exhausted",
    );
  });

  it("has a sentence for every reason the page names", () => {
    for (const rule of ALERT_RULES) {
      expect(describeAlert({ reason: rule.reason, count: 2 })).not.toBe(
        rule.reason.replace(/_/g, " "),
      );
      expect(rule.sentence.endsWith(".")).toBe(true);
    }
  });
});
