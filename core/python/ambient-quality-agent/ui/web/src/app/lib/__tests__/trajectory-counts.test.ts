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
import { computeTrajectoryCounts } from "../trajectory-counts";

describe("computeTrajectoryCounts", () => {
  it("counts the sample by its four parts and the loss as the sample without a verdict", () => {
    const counts = computeTrajectoryCounts({
      trajectories_scanned: 1000,
      trajectories_ingested: 450,
      trajectories_ingested_partial: 30,
      trajectories_ingested_failed: 20,
      trajectories_unread: 5,
      trajectories_eval_passed: 400,
      trajectories_eval_failed: 65,
      trajectories_eval_errored: 15,
    });

    expect(counts.sample).toBe(505);
    expect(counts.evaluated).toBe(465);
    expect(counts.lostTotal).toBe(counts.sample - counts.evaluated);
    // The counters of the causes explain the whole loss here.
    expect(counts.lost).toEqual({
      evaluationError: 15,
      ingestionFailed: 20,
      unread: 5,
      other: 0,
    });
  });

  it("counts a sampled trajectory without a verdict and without a cause as lost", () => {
    // An investigation that ended part-way: 100 trajectories came in and
    // got no verdict, and no counter says why.
    const counts = computeTrajectoryCounts({
      trajectories_scanned: 1000,
      trajectories_ingested: 500,
      trajectories_eval_passed: 400,
    });

    expect(counts.lostTotal).toBe(100);
    expect(counts.lost.other).toBe(100);
  });

  it("never gives a negative loss for counters that disagree, and zeros without counters", () => {
    const more = computeTrajectoryCounts({
      trajectories_scanned: 10,
      trajectories_ingested: 5,
      trajectories_eval_passed: 30,
    });
    expect([more.sample, more.lostTotal]).toEqual([30, 0]);

    const none = computeTrajectoryCounts(undefined);
    expect([none.trajectories, none.sample, none.lostTotal]).toEqual([0, 0, 0]);
  });
});
