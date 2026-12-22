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
  deriveAmbientVerdict,
  deriveInvestigationStatus,
  derivePassRateChange,
} from "../status-display";

const NOW = Date.parse("2026-12-04T12:00:00Z");

describe("status-display derivation", () => {
  it("marks an old running or pending investigation as Stalled with warning presentation", () => {
    const stalled = deriveInvestigationStatus(
      {
        investigation_id: "48594025",
        status: "running",
        created_at: "2026-12-04T09:00:00Z",
      },
      NOW,
    );
    expect(stalled.key).toBe("stalled");
    expect(stalled.label).toBe("Stalled");
    expect(stalled.presentation).toBe("warning");
    expect(stalled.icon).toBe("warning");
    expect(stalled.detail).toContain("3h");
  });

  it("keeps a fresh running investigation as Running with working presentation", () => {
    const running = deriveInvestigationStatus(
      {
        investigation_id: "inv-live",
        status: "running",
        created_at: "2026-12-04T11:55:00Z",
      },
      NOW,
    );
    expect(running.key).toBe("running");
    expect(running.label).toBe("Running");
    expect(running.presentation).toBe("working");
  });

  it("maps done, waiting, error, and no-data investigation statuses consistently", () => {
    expect(deriveInvestigationStatus({ status: "done" }, NOW)).toEqual({
      key: "done",
      label: "Done",
      presentation: "positive",
      icon: "check_circle",
    });
    expect(deriveInvestigationStatus({ status: "scheduled" }, NOW)).toEqual({
      key: "scheduled",
      // "Scheduled" is a kind of investigation: the status that waits for
      // its due time is "Waiting".
      label: "Waiting",
      presentation: "plain",
    });
    expect(deriveInvestigationStatus({ status: "failed" }, NOW)).toEqual({
      key: "failed",
      label: "Failed",
      presentation: "error",
      icon: "error",
    });
    expect(
      deriveInvestigationStatus(
        {
          status: "failed",
          error: "NotFound: 404 Not found: Table proj:ds.events",
        },
        NOW,
      ),
    ).toEqual({
      key: "no-data",
      label: "No data",
      presentation: "plain",
    });
  });

  it("derives the change of a pass rate with the arrow of its direction: positive up, a warning down", () => {
    expect(derivePassRateChange(3)).toEqual({
      key: "up",
      label: "3 pts",
      presentation: "positive",
      icon: "arrow_upward",
    });
    expect(derivePassRateChange(-12)).toEqual({
      key: "down",
      label: "12 pts",
      presentation: "warning",
      icon: "arrow_downward",
    });
  });

  it("maps ambient health verdicts onto positive, warning, error, or plain states", () => {
    expect(deriveAmbientVerdict("watching").presentation).toBe("positive");
    expect(deriveAmbientVerdict("overdue").presentation).toBe("warning");
    expect(deriveAmbientVerdict("failing").presentation).toBe("error");
    expect(deriveAmbientVerdict("disabled")).toEqual({
      key: "disabled",
      label: "Paused",
      presentation: "plain",
    });
  });
});
