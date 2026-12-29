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
import type { InvestigationCounters } from "../lib/aqua-types";
import { computeTrajectoryCounts } from "../lib/trajectory-counts";
import {
  buildPipelineFlow,
  FLOW_MIN_WIDTH_PX,
  type PipelineFlow,
} from "./pipeline-flow";

/** 1,000 trajectories: 500 sampled (450 complete, 30 partial, 20 failed),
 *  465 with a verdict (400 passed, 65 failed) and 15 evaluation errors. */
const COUNTERS: Partial<InvestigationCounters> = {
  trajectories_scanned: 1000,
  trajectories_ingested: 450,
  trajectories_ingested_partial: 30,
  trajectories_ingested_failed: 20,
  trajectories_eval_passed: 400,
  trajectories_eval_failed: 65,
  trajectories_eval_errored: 15,
};

function readLabels(flow: PipelineFlow | null): string[] {
  return (flow?.labels ?? []).map((label) =>
    [label.label, label.share, label.total].filter(Boolean).join(" "),
  );
}

function findNode(flow: PipelineFlow | null, key: string) {
  return flow?.nodes.find((node) => node.key === key);
}

describe("buildPipelineFlow", () => {
  it("draws every node on one scale, from all trajectories to the two verdicts", () => {
    const flow = buildPipelineFlow(COUNTERS, 544);

    expect(flow?.nodes.map((node) => [node.key, node.tone])).toEqual([
      ["trajectories", "first"],
      ["sampled", "first"],
      ["not-sampled", "rest"],
      ["evaluated", "first"],
      ["lost", "failed"],
      ["passed", "positive"],
      ["failed", "failed"],
    ]);
    // 120px for 1,000 trajectories: a node is as tall as its count.
    expect(findNode(flow, "trajectories")?.height).toBe(120);
    expect(findNode(flow, "sampled")?.height).toBe(60);
    expect(findNode(flow, "not-sampled")?.height).toBe(60);
    expect(findNode(flow, "evaluated")?.height).toBe(56);
    expect(findNode(flow, "lost")?.height).toBe(4);
    expect(findNode(flow, "passed")?.height).toBe(48);
    expect(findNode(flow, "failed")?.height).toBe(8);
    // A second node of a column stands under the first, 12px apart.
    expect(findNode(flow, "not-sampled")?.y).toBe(72);
    expect(findNode(flow, "lost")?.y).toBe(68);
    // Four columns from the start of the plot to the room of the labels.
    expect(findNode(flow, "trajectories")?.x).toBe(0);
    expect(findNode(flow, "passed")?.x).toBe(544 - 128 - 8);
    expect(flow?.ribbons.map((ribbon) => [ribbon.key, ribbon.tone])).toEqual([
      ["sampled", "first"],
      ["not-sampled", "rest"],
      ["evaluated", "first"],
      ["lost", "failed"],
      ["passed", "positive"],
      ["failed", "failed"],
    ]);
    expect(readLabels(flow)).toEqual([
      "All trajectories 1,000",
      // Every share names its base.
      "Sampled 50% of all 500",
      "Not sampled 500",
      "Evaluated 47% of all 465",
      "Lost 35",
      "Passed 400",
      "Failed 65",
    ]);
    expect(flow?.summary).toBe(
      "1,000 trajectories: 500 sampled, 465 evaluated, 400 passed their evaluation, 65 failed their evaluation, 35 lost",
    );
    expect(flow?.notes.map((note) => note.label)).toEqual([
      "Ingestion failed 20",
      "Evaluation errors 15",
      "Partially ingested 30",
    ]);
  });

  it("starts at the sample when the sample is a small part of all trajectories", () => {
    const flow = buildPipelineFlow(
      { ...COUNTERS, trajectories_scanned: 1_000_000 },
      544,
    );

    // On the scale of all trajectories the sample would be a hairline.
    expect(flow?.nodes.map((node) => node.key)).toEqual([
      "sampled",
      "evaluated",
      "lost",
      "passed",
      "failed",
    ]);
    expect(findNode(flow, "sampled")?.height).toBe(120);
    expect(readLabels(flow)).toEqual([
      "Sampled <0.1% of all 500",
      "Evaluated <0.1% of all 465",
      "Lost 35",
      "Passed 400",
      "Failed 65",
    ]);
  });

  it("keeps a thin node visible and the labels of the verdicts on a line each", () => {
    const flow = buildPipelineFlow(
      {
        trajectories_scanned: 203,
        trajectories_ingested: 203,
        trajectories_eval_passed: 1,
        trajectories_eval_failed: 202,
      },
      544,
    );

    expect(findNode(flow, "passed")?.height).toBe(2);
    expect(findNode(flow, "lost")).toBeUndefined();
    expect(findNode(flow, "not-sampled")).toBeUndefined();
    const [passed, failed] = (flow?.labels ?? []).filter((label) =>
      ["passed", "failed"].includes(label.key),
    );
    expect((failed?.top ?? 0) - (passed?.top ?? 0)).toBeGreaterThanOrEqual(18);
  });

  it("counts as lost every sampled trajectory without a verdict, by the formula of the other pages", () => {
    // 500 sampled and 300 with a verdict; the counters of the causes
    // explain 35 of the 200 without one.
    const partWay = {
      ...COUNTERS,
      trajectories_eval_passed: 250,
      trajectories_eval_failed: 50,
    };
    const flow = buildPipelineFlow(partWay, 544);
    const counts = computeTrajectoryCounts(partWay);

    expect(counts.lostTotal).toBe(200);
    expect(counts.sample - counts.evaluated).toBe(counts.lostTotal);
    expect(readLabels(flow)).toContain("Lost 200");
    expect(flow?.summary).toContain("200 lost");
    // Left unread is a part of the sample, and lost.
    const unread = computeTrajectoryCounts({
      ...COUNTERS,
      trajectories_unread: 10,
    });
    expect([unread.sample, unread.lostTotal]).toEqual([510, 45]);
    expect(
      readLabels(
        buildPipelineFlow({ ...COUNTERS, trajectories_unread: 10 }, 544),
      ),
    ).toEqual(expect.arrayContaining(["Sampled 51% of all 510", "Lost 45"]));
  });

  it("draws nothing without a sample, without trajectories, and in a narrow plot", () => {
    expect(buildPipelineFlow(COUNTERS, FLOW_MIN_WIDTH_PX - 1)).toBeNull();
    expect(buildPipelineFlow(COUNTERS, null)).toBeNull();
    expect(buildPipelineFlow({}, 544)).toBeNull();
    expect(buildPipelineFlow({ trajectories_scanned: 50 }, 544)).toBeNull();
    // Counters that disagree never draw more than the whole.
    const odd = buildPipelineFlow(
      { trajectories_scanned: 10, trajectories_eval_passed: 30 },
      544,
    );
    expect(findNode(odd, "trajectories")?.height).toBe(120);
    expect(findNode(odd, "passed")?.height).toBe(120);
  });
});
