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

const RCA_LABEL_LIMIT = 120;

/** Constructs the initial chat prompt for diagnosing an insight. */
export function insightRcaPrompt(insightId: string, label: string): string {
  const short = truncateInsightLabel(label, RCA_LABEL_LIMIT);
  return `Diagnose insight ${insightId} ("${short}"): what is the root cause, and how would you fix it?`;
}

/**
 * Shortens the label of an insight to a number of characters.
 *
 * @param label - The label.
 * @param limit - The most characters of the result, the ellipsis included.
 * @returns The trimmed label, cut with an ellipsis when it is longer.
 */
function truncateInsightLabel(label: string, limit: number): string {
  const trimmed = label.trim();
  return trimmed.length > limit
    ? `${trimmed.slice(0, limit - 1).trimEnd()}…`
    : trimmed;
}

/** What a diagnosis does, in one sentence: the tables of insights and the
 *  page of an insight say it with the same words. */
export const DIAGNOSIS_SENTENCE =
  "A diagnosis reads the source code of the agent and the trajectories behind the insight, names the root cause and proposes a fix.";

/** What a diagnosis leaves alone, after `DIAGNOSIS_SENTENCE`. */
export const DIAGNOSIS_READ_ONLY_SENTENCE = "It changes nothing in the agent.";
