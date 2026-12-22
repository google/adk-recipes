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

import type { InvestigationAlert } from "./aqua-types";
import { formatNounCount } from "./formatters";

/** One reason of an alert, as the server names it, and what it means. */
export interface AlertRule {
  readonly reason: string;
  /** What happened, as a sentence about the investigation. */
  readonly sentence: string;
}

/** The reasons of an alert, in the order the server tries them: an
 *  investigation raises the first that holds. */
export const ALERT_RULES: readonly AlertRule[] = [
  { reason: "investigation_failed", sentence: "It failed." },
  { reason: "new_insights", sentence: "It found a new insight." },
  {
    reason: "evaluation_errors",
    sentence: "It could not evaluate some trajectories.",
  },
  {
    reason: "ungrouped_failures",
    sentence: "It has failed trajectories that no insight accounts for.",
  },
];

/**
 * Says why an investigation raised an alert.
 *
 * @param alert - The alert of the investigation, or nothing.
 * @returns The reason with its count, such as "3 new insights"; null for an
 *   investigation without an alert.
 */
export function describeAlert(
  alert: InvestigationAlert | null | undefined,
): string | null {
  if (!alert?.reason) return null;
  const count = Number.isFinite(alert.count) ? alert.count : 0;
  switch (alert.reason) {
    case "investigation_failed":
      return "the investigation failed";
    case "new_insights":
      return count > 0 ? formatNounCount(count, "new insight") : "new insights";
    case "evaluation_errors":
      return count > 0
        ? formatNounCount(count, "evaluation error")
        : "evaluation errors";
    case "ungrouped_failures":
      return "failed trajectories that no insight accounts for";
    default:
      // A reason a newer server adds is printed in its words.
      return alert.reason.replace(/_/g, " ");
  }
}
