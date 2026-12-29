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

import type { InvestigationCounters } from "./aqua-types";

export interface CounterField {
  key: keyof InvestigationCounters;
  label: string;
  help: string;
}

/** The name of the counter `insights_recurring` in the pipeline, the
 *  counters and the hover cards. */
export const RECURRING_OCCURRENCES_LABEL = "Recurring occurrences";

/** The one definition of `RECURRING_OCCURRENCES_LABEL`. An earlier insight
 *  counts in every investigation that saw it, so a period can have more
 *  recurring occurrences than insights. */
export const RECURRING_OCCURRENCES_HELP =
  "An occurrence is one investigation that saw an insight. An earlier insight counts once in each investigation that saw it again.";

export const COUNTER_FIELDS: readonly CounterField[] = [
  {
    key: "trajectories_scanned",
    label: "All trajectories",
    help: "Every trajectory in the window, before sampling: the base of the shares.",
  },
  {
    key: "trajectories_ingested",
    label: "Completely ingested",
    help: "Sampled trajectories that came in completely.",
  },
  {
    key: "trajectories_ingested_partial",
    label: "Partially ingested",
    help: "Sampled trajectories that came in with part of their telemetry missing.",
  },
  {
    key: "trajectories_ingested_failed",
    label: "Ingestion failed",
    help: "Sampled trajectories that did not come in: they could not be parsed, or had no content. They have no verdict.",
  },
  {
    key: "trajectories_unread",
    label: "Left unread",
    help: "Sampled trajectories that AQuA did not read because it neared its memory limit. They have no verdict.",
  },
  {
    key: "trajectories_evaluated",
    // Not "evaluated": the trajectories that came back with a verdict can
    // be fewer.
    label: "Sent for evaluation",
    help: "Sampled trajectories sent for evaluation. The ones with a verdict are Passed and Failed.",
  },
  {
    key: "trajectories_eval_passed",
    label: "Passed",
    help: "Trajectories that passed their evaluation: every verdict passed.",
  },
  {
    key: "trajectories_eval_failed",
    label: "Failed",
    help: "Trajectories that failed their evaluation: at least one verdict failed.",
  },
  {
    key: "trajectories_eval_errored",
    label: "Evaluation errors",
    help: "The evaluation crashed or timed out on the trajectory, so it has no verdict. This is a failure of AQuA, not a defect of the agent.",
  },
  {
    key: "estimated_trajectories_eval_passed",
    label: "Estimated passed",
    help: "Estimated number of all trajectories in the window that pass their evaluation.",
  },
  {
    key: "estimated_trajectories_eval_failed",
    label: "Estimated failed",
    help: "Estimated number of all trajectories in the window that fail their evaluation.",
  },
  {
    key: "trajectories_evaluated_with_risk_signals",
    label: "With risk signals",
    help: "Evaluated trajectories that had at least one risk signal. A risk signal raises the chance that a trajectory is sampled.",
  },
  {
    key: "rubrics_generated",
    label: "Verdicts",
    help: "One verdict of one metric on one trajectory, passed or failed.",
  },
  {
    key: "findings_generated",
    label: "Findings",
    help: "Failed verdicts with their text, sent for grouping into candidate insights.",
  },
  {
    key: "findings_errored",
    label: "Findings with a grouping error",
    help: "Findings whose grouping ended with an error, so they reached no insight.",
  },
  {
    key: "findings_unclustered",
    label: "Findings not grouped",
    help: "Findings that are in no candidate insight: the grouping left them out, or dropped the candidate insight they were in.",
  },
  {
    key: "clusters_created",
    label: "Candidate insights",
    help: "Groups of findings that this investigation formed. A candidate insight becomes an insight after a second pass.",
  },
  {
    key: "clusters_verified",
    label: "Candidate insights confirmed",
    help: "Candidate insights that the second pass confirmed.",
  },
  {
    key: "clusters_rejected",
    label: "Candidate insights rejected",
    help: "Candidate insights that the second pass judged to be no defect of the agent. They still become insights unless the installation settings say to drop them.",
  },
  {
    key: "clusters_verify_skipped",
    label: "Candidate insights not judged",
    help: "Candidate insights that the second pass did not judge: it had no trajectory for them, or it reached its limit for one investigation.",
  },
  {
    key: "clusters_verify_failed",
    label: "Candidate insights with an error",
    help: "Candidate insights whose second pass ended with an error. They become no insight.",
  },
  {
    key: "insights_created",
    label: "New insights",
    help: "Insights seen for the first time in any investigation.",
  },
  {
    key: "insights_recurring",
    label: RECURRING_OCCURRENCES_LABEL,
    help: RECURRING_OCCURRENCES_HELP,
  },
];

/**
 * Reads a counter as a number that is safe to divide by and to add.
 *
 * @param value - The counter as the server sent it, or null or nothing.
 * @returns The value when it is a positive finite number, else 0, so that
 *   arithmetic never produces `NaN%`.
 */
export function count(value: number | null | undefined): number {
  const n = Number(value);
  return Number.isFinite(n) && n > 0 ? n : 0;
}
