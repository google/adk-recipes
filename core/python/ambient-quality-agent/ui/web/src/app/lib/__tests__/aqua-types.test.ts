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
  buildAgentHref,
  buildAgentPath,
  buildAgentScope,
  buildCounterQueryKey,
  buildTrajectoryAttachmentUrl,
  buildTrajectoryBundlePath,
  isConversationShown,
  parseAgentSearch,
  withInsightDefaults,
  withOccurrenceDefaults,
  withStatsDefaults,
} from "../aqua-types";

describe("aqua-types helpers", () => {
  it("builds agent-scoped paths and hrefs without duplicating parameters", () => {
    expect(buildAgentPath("/api/health", undefined)).toBe("/api/health");
    expect(buildAgentPath("/api/health", "my/agent")).toBe(
      "/api/health?agent_key=my%2Fagent",
    );
    expect(buildAgentPath("/api/insights?pageSize=10", "alpha")).toBe(
      "/api/insights?pageSize=10&agent_key=alpha",
    );
    expect(buildAgentHref("/insights/abc?tab=1#top", "alpha")).toBe(
      "/insights/abc?tab=1&agent=alpha#top",
    );
    expect(buildAgentHref("/insights/abc?agent=beta", "alpha")).toBe(
      "/insights/abc?agent=beta",
    );
    expect(buildAgentScope(undefined)).toEqual(["aqua", "agent", null]);
    expect(buildAgentScope("alpha")).toEqual(["aqua", "agent", "alpha"]);
  });

  it("keeps the plain key of the totals and the daily counters, and gives a read with options its own key under it", () => {
    // Without options: the key every page and prefetch already shares.
    expect(buildCounterQueryKey("alpha", "stats")).toEqual([
      "aqua",
      "agent",
      "alpha",
      "stats",
    ]);
    expect(buildCounterQueryKey(undefined, "daily")).toEqual([
      "aqua",
      "agent",
      null,
      "daily",
    ]);
    // With options: the period and the trigger are part of the key, so two
    // blocks with different scopes never read each other's rows.
    expect(
      buildCounterQueryKey("alpha", "daily", { days: 31, trigger: "ambient" }),
    ).toEqual(["aqua", "agent", "alpha", "daily", 31, "ambient"]);
    expect(buildCounterQueryKey("alpha", "daily", { days: 31 })).toEqual([
      "aqua",
      "agent",
      "alpha",
      "daily",
      31,
      "all",
    ]);
    expect(
      buildCounterQueryKey("alpha", "stats", { trigger: "ambient" }),
    ).toEqual(["aqua", "agent", "alpha", "stats", 14, "ambient"]);
  });

  it("parses agent search and checks trajectory ownership", () => {
    expect(parseAgentSearch({ agent: "  alpha  " })).toBe("alpha");
    expect(parseAgentSearch({ agent: "   " })).toBeUndefined();
    expect(
      isConversationShown(undefined, { shownKey: "def", defaultKey: "def" }),
    ).toBe(true);
    expect(
      isConversationShown("other", { shownKey: "def", defaultKey: "def" }),
    ).toBe(false);
  });

  it("fills insight, occurrence, and stats defaults safely", () => {
    const insight = withInsightDefaults({ insight_id: "i1", label: "bug" });
    expect(insight.diagnosis).toBe("");
    expect(insight.impact).toBe(0);

    const occ = withOccurrenceDefaults({ occurrence_id: "o1" });
    expect(occ.evidence_trajectory_ids).toEqual([]);
    expect(occ.console_urls).toEqual({});

    const stats = withStatsDefaults(undefined);
    expect(stats.trajectories_evaluated).toBe(0);
  });

  it("encodes trajectory bundle and attachment URLs", () => {
    expect(
      buildTrajectoryBundlePath("alpha", "inv-1", "trial-1/agent/traj.json"),
    ).toBe(
      "/api/investigations/inv-1/trajectories/trial-1%2Fagent%2Ftraj.json?agent_key=alpha",
    );
    expect(
      buildTrajectoryAttachmentUrl(
        undefined,
        "inv-1",
        "traj/1",
        "deadbeef",
        "steps[0].message[1]",
      ),
    ).toBe(
      "/api/investigations/inv-1/attachments/deadbeef?trajectory_id=traj%2F1&location=steps%5B0%5D.message%5B1%5D",
    );
  });
});
