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

/** The counts of trajectories that the Investigations pages print.
 *
 * One definition for the pipeline, the table of investigations, its sort and
 * the page of one investigation, so a flow, a bar, a row and a sentence that
 * describe the same counters never disagree.
 */

import type { InvestigationCounters } from "./aqua-types";
import { count } from "./counters";

/** The counters these counts are read from: those of one investigation. */
export type TrajectoryCounters = Partial<
  Pick<
    InvestigationCounters,
    | "trajectories_scanned"
    | "trajectories_ingested"
    | "trajectories_ingested_partial"
    | "trajectories_ingested_failed"
    | "trajectories_unread"
    | "trajectories_eval_passed"
    | "trajectories_eval_failed"
    | "trajectories_eval_errored"
  >
>;

/** Sampled trajectories that got no verdict, by what stopped them. */
interface CoverageLost {
  readonly evaluationError: number;
  readonly ingestionFailed: number;
  readonly unread: number;
  /** Lost trajectories that no counter of a cause explains: an
   *  investigation that ended before it evaluated its whole sample. */
  readonly other: number;
}

export interface TrajectoryCounts {
  /** Every trajectory in the window, before sampling. */
  readonly trajectories: number;
  /** The trajectories that were sampled: the ones that came in completely
   *  or in part, the ones whose ingestion failed and the ones left unread.
   *  Never less than the evaluated ones, so counters that disagree do not
   *  give a negative loss. */
  readonly sample: number;
  /** The four parts of the sample by how the trajectories came in. */
  readonly ingested: number;
  readonly partial: number;
  /** The trajectories that got a verdict: passed or failed. */
  readonly evaluated: number;
  readonly passed: number;
  readonly failed: number;
  /** Sampled trajectories without a verdict, by what stopped them. */
  readonly lost: CoverageLost;
  /** Every sampled trajectory without a verdict: the sample without the
   *  evaluated trajectories. The one formula of "Lost" on every page. */
  readonly lostTotal: number;
}

/**
 * Derives the counts of trajectories from a set of counters.
 *
 * Args:
 *   counters: The counters of an investigation or of a period; a missing
 *     counter counts as zero.
 *
 * Returns:
 *   The counts, each zero or more. `lost.other` holds the lost trajectories
 *   that no counter of a cause explains.
 */
export function computeTrajectoryCounts(
  counters: TrajectoryCounters | null | undefined,
): TrajectoryCounts {
  const ingested = count(counters?.trajectories_ingested);
  const partial = count(counters?.trajectories_ingested_partial);
  const passed = count(counters?.trajectories_eval_passed);
  const failed = count(counters?.trajectories_eval_failed);
  const evaluationError = count(counters?.trajectories_eval_errored);
  const ingestionFailed = count(counters?.trajectories_ingested_failed);
  const unread = count(counters?.trajectories_unread);
  const evaluated = passed + failed;
  const sample = Math.max(
    ingested + partial + ingestionFailed + unread,
    evaluated,
  );
  const lostTotal = sample - evaluated;
  return {
    trajectories: count(counters?.trajectories_scanned),
    sample,
    ingested,
    partial,
    evaluated,
    passed,
    failed,
    lost: {
      evaluationError,
      ingestionFailed,
      unread,
      other: Math.max(
        0,
        lostTotal - evaluationError - ingestionFailed - unread,
      ),
    },
    lostTotal,
  };
}
