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

/**
 * Figures for all traffic, as opposed to figures about the sample.
 *
 * Investigations may review risky trajectories more often than others, and
 * record each trajectory's chance of being picked, `p`. A figure about all
 * traffic counts each reviewed trajectory as 1 / p trajectories; the engine
 * sums those into the `estimated_*` counters and into each insight's
 * `estimated_share`. The raw counts describe the sample.
 */

import type { InvestigationCounters, SamplingSignals } from "./aqua-types";
import { count } from "./counters";

/** What weighted sampling does to a rate, in the one wording of every card. */
export const WEIGHTING_HELP =
  "Each evaluated trajectory counts for the trajectories it stands for, so evaluating risky trajectories more often does not skew the rate.";

/** Why an estimated rate differs from the sample's, for help beside one. */
export const ESTIMATE_HELP = `Estimated for every trajectory the investigation picked from: its window, or what its selector matched. ${WEIGHTING_HELP}`;

/** Whether an investigation recorded estimates for all traffic
 *  (`InvestigationCounters.has_estimates` on the engine).
 *
 * @param counters - The investigation's counters, possibly partial.
 * @returns True when the `estimated_*` counters hold estimates.
 */
export function hasEstimates(
  counters: Partial<InvestigationCounters> | undefined,
): boolean {
  return (
    count(counters?.estimated_trajectories_eval_passed) +
      count(counters?.estimated_trajectories_eval_failed) >
    0
  );
}

/** The one definition of the pass rate, where all trajectories are
 *  estimated from the sample. A verdict comes from metrics or from a review
 *  of the whole trajectory, by the mode of the deployment: the sentence
 *  holds for both. */
export const PASS_RATE_ESTIMATED_HELP =
  "Estimated share of all trajectories that pass their evaluation, weighted from the evaluated sample.";

/** The definition of the pass rate of a sample without estimates. */
export const PASS_RATE_SAMPLE_HELP =
  "Share of the evaluated trajectories that pass their evaluation.";

/**
 * Picks the definition of the pass rate for a hover card.
 *
 * @param estimated - Whether the rate is an estimate for all trajectories.
 * @returns The sentence of the estimate, or the sentence of the sample.
 */
export function describePassRate(estimated: boolean): string {
  return estimated ? PASS_RATE_ESTIMATED_HELP : PASS_RATE_SAMPLE_HELP;
}

/** A share of all trajectories as a percent a reader can take in at a
 *  glance: "0%" for none, "<0.1%" below a tenth of a percent, one decimal
 *  below 10% ("4.0%", so a column of small shares has one precision), whole
 *  percents from 10%, and never above 100%.
 *
 * @param share - The share, from 0 to 1; overlapping occurrences can push an
 *   insight's estimate above 1, which reads as 100%.
 * @returns The percent, such as "1.2%".
 */
export function formatShare(share: number): string {
  if (share <= 0) return "0%";
  const percent = roundSharePercent(share);
  if (percent === 0) return "<0.1%";
  return percent < 10 ? `${percent.toFixed(1)}%` : `${percent}%`;
}

/** The percent a share is printed as, as a number: one decimal below 10,
 *  whole from 10, never above 100, with "<0.1%" read as zero. The one
 *  rounding of `formatShare`, for a difference that must agree with the two
 *  printed shares.
 *
 * @param share - The share, from 0 to 1.
 * @returns The rounded percent.
 */
export function roundSharePercent(share: number): number {
  if (share <= 0) return 0;
  const percent = Math.min(share, 1) * 100;
  if (percent < 0.1) return 0;
  // `toFixed` and not a multiplication: the two differ at a half tenth
  // (0.15 prints as "0.1").
  const oneDecimal = Number(percent.toFixed(1));
  return oneDecimal >= 10 ? Math.round(percent) : oneDecimal;
}

/** Where among the window's trajectories a percentile puts one, such as
 *  "top 5%", or the window's highest for a percentile of 1, which "top 1%"
 *  would misstate in a small window. The table of sampled trajectories and
 *  the page of one trajectory print a rank in this one form.
 *
 * @param percentile - The percentile, from 0 to 1.
 * @param highest - The phrase for the window's highest, such as
 *     `SLOWEST_IN_WINDOW`.
 * @returns The phrase: "top 5%" in the upper half of the window, never
 *     below "top 1%"; "bottom 5%" in the lower half.
 */
export function formatWindowRank(percentile: number, highest: string): string {
  if (percentile >= 1) return highest;
  // Under the middle of the window the rank counts from the low end, so a
  // low value does not read as "top 98%". A risk signal is never that low.
  if (percentile < 0.5) {
    return `bottom ${Math.max(1, Math.round(100 * percentile))}%`;
  }
  return `top ${Math.max(1, Math.round(100 * (1 - percentile)))}%`;
}

/** The rank of the trajectory with the highest count of the window. */
export const MOST_IN_WINDOW = "most in the window";

/** The rank of the trajectory with the slowest turn of the window. */
export const SLOWEST_IN_WINDOW = "slowest in the window";

/** One risk signal that raised a trajectory's sampling weight. */
export interface PickedSignal {
  /** Stable id, one per signal. */
  key:
    | "failed_call"
    | "cut_off_response"
    | "tool_reported_failure"
    | "repeated_tool_calls"
    | "high_token_usage"
    | "slow_turn";
  /** Short label, such as "Failed call". */
  label: string;
  /** What the signal means, for a tooltip. */
  description: string;
  /** Where the trajectory ranks in the window, such as "top 5%"; only for
   *  signals that rank a measure. */
  rank?: string;
}

/** The ranked part of a tail signal that raised a weight, or null when it
 *  raised none. A tail above 0 always has a percentile.
 *
 * @param tail - The signal's tail score.
 * @param percentile - The measure's percentile.
 * @param highest - The phrase for the window's highest.
 * @returns The rank, or null.
 */
function resolveTailRank(
  tail: number,
  percentile: number | null | undefined,
  highest: string,
): string | null {
  if (!(tail > 0) || percentile == null) return null;
  return formatWindowRank(percentile, highest);
}

/** The signals that raised a trajectory's sampling weight, each with a label
 *  a reader understands without knowing the sampler, such as "Failed call" or
 *  "High token usage" (top 5%). Empty for a trajectory picked at the base
 *  weight, or under uniform sampling.
 *
 * @param signals - The trajectory's `sampling_signals`.
 * @returns The signals, strongest first.
 */
export function listPickedFor(
  signals: SamplingSignals | null | undefined,
): PickedSignal[] {
  if (!signals) return [];
  const picked: PickedSignal[] = [];
  if (signals.has_error) {
    picked.push({
      key: "failed_call",
      label: "Failed call",
      description: "A model, tool or agent call failed with an error.",
    });
  }
  if (signals.has_abnormal_finish) {
    picked.push({
      key: "cut_off_response",
      label: "Cut-off reply",
      description:
        "A reply of the model stopped before it finished: it hit the token limit, was blocked for safety or held a malformed tool call.",
    });
  }
  if (signals.has_tool_reported_error) {
    picked.push({
      key: "tool_reported_failure",
      label: "Tool reported failure",
      description:
        "A tool ran, but its response reports a failure, such as an error field or success: false.",
    });
  }
  const tails = [
    {
      key: "repeated_tool_calls",
      label: "Many calls to one tool",
      description:
        "The most calls to one tool in one turn, ranked among the window's trajectories.",
      rank: resolveTailRank(
        signals.busy_turn_tail,
        signals.busy_turn_percentile,
        MOST_IN_WINDOW,
      ),
    },
    {
      key: "high_token_usage",
      label: "High token usage",
      description:
        "Total tokens across the trajectory, ranked among the window's trajectories.",
      rank: resolveTailRank(
        signals.cost_tail,
        signals.cost_percentile,
        MOST_IN_WINDOW,
      ),
    },
    {
      key: "slow_turn",
      label: "Slow turn",
      description:
        "Duration of the trajectory's slowest turn, ranked among the window's trajectories.",
      rank: resolveTailRank(
        signals.latency_tail,
        signals.latency_percentile,
        SLOWEST_IN_WINDOW,
      ),
    },
  ] as const;
  for (const { key, label, description, rank } of tails) {
    if (rank != null) picked.push({ key, label, description, rank });
  }
  return picked;
}

/**
 * Formats one sampling signal for a compact badge: its label, followed by its
 * window rank when the signal carries one (e.g. "High token usage · top 1%").
 *
 * @param signal - One entry from `listPickedFor`.
 * @returns The badge text.
 */
export function formatPickedSignal(signal: PickedSignal): string {
  return signal.rank ? `${signal.label} · ${signal.rank}` : signal.label;
}
