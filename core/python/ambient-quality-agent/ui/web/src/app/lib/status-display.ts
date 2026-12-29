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

import { describeFailure } from "./failure";
import { formatPoints } from "./formatters";
import {
  type InvestigationLike,
  inFlightAge,
  isStalled,
} from "./investigation-state";
import { formatSentenceCase } from "./utils";

export type StatusPresentation =
  | "plain"
  | "working"
  | "warning"
  | "error"
  | "positive"
  | "new-badge";

export interface StatusDisplay {
  key: string;
  label: string;
  presentation: StatusPresentation;
  icon?: string;
  detail?: string;
}

export interface InvestigationStatusInput extends InvestigationLike {
  error?: string | null;
}

function sentenceCase(raw: string): string {
  const clean = raw.trim().replace(/[_-]+/g, " ");
  if (!clean) return "Unknown";
  return formatSentenceCase(clean.toLowerCase());
}

/**
 * Single authoritative derivation of an investigation's displayed status across
 * tables, detail headers, and navigation chrome.
 */
export function deriveInvestigationStatus(
  investigation: InvestigationStatusInput | null | undefined,
  now: number = Date.now(),
): StatusDisplay {
  if (!investigation) {
    return { key: "unknown", label: "Unknown", presentation: "plain" };
  }

  if (isStalled(investigation, now)) {
    const age = inFlightAge(investigation, now);
    return {
      key: "stalled",
      label: "Stalled",
      presentation: "warning",
      icon: "warning",
      ...(age ? { detail: `No update for ${age}` } : {}),
    };
  }

  const rawStatus = String(
    investigation.status || (investigation.error ? "failed" : "done"),
  )
    .trim()
    .toLowerCase();

  if (
    investigation.error &&
    describeFailure(investigation.error).kind === "no-data"
  ) {
    return { key: "no-data", label: "No data", presentation: "plain" };
  }

  switch (rawStatus) {
    case "running":
      return { key: "running", label: "Running", presentation: "working" };
    case "pending":
      return { key: "pending", label: "Pending", presentation: "working" };
    case "scheduled":
      // The record's status `scheduled` is an investigation that waits for
      // its due time after a deployment. "Scheduled" is the name of a kind
      // of investigation, so the status has a word of its own.
      return { key: "scheduled", label: "Waiting", presentation: "plain" };
    case "done":
      return {
        key: "done",
        label: "Done",
        presentation: "positive",
        icon: "check_circle",
      };
    case "failed":
      return {
        key: "failed",
        label: "Failed",
        presentation: "error",
        icon: "error",
      };
    case "cancelled":
      return { key: "cancelled", label: "Canceled", presentation: "plain" };
    case "skipped":
      return { key: "skipped", label: "Skipped", presentation: "plain" };
    default:
      return {
        key: rawStatus || "unknown",
        label: sentenceCase(rawStatus),
        presentation: "plain",
      };
  }
}

/**
 * Derives the status of a change of a pass rate: a rate that drops is a
 * warning, since a drop asks for a look and nothing failed, and a rate that
 * does not drop is positive.
 *
 * @param points - The signed whole points between the rate now and before.
 * @returns The status with the arrow of its direction and the points.
 */
export function derivePassRateChange(points: number): StatusDisplay {
  const down = points < 0;
  return {
    key: down ? "down" : "up",
    label: formatPoints(String(Math.abs(points))),
    presentation: down ? "warning" : "positive",
    icon: down ? "arrow_downward" : "arrow_upward",
  };
}

/** Derives the ambient health verdict display. */
export function deriveAmbientVerdict(
  verdict: string | null | undefined,
): StatusDisplay {
  const key = String(verdict ?? "")
    .trim()
    .toLowerCase();
  switch (key) {
    case "watching":
      return {
        key: "watching",
        label: "Watching",
        presentation: "positive",
        icon: "check_circle",
      };
    case "overdue":
      return {
        key: "overdue",
        label: "Overdue",
        presentation: "warning",
        icon: "warning",
      };
    case "failing":
      return {
        key: "failing",
        label: "Failing",
        presentation: "error",
        icon: "error",
      };
    case "disabled":
      return { key: "disabled", label: "Paused", presentation: "plain" };
    case "never":
      return { key: "never", label: "Never run", presentation: "plain" };
    default:
      return {
        key: key || "unknown",
        label: sentenceCase(key),
        presentation: "plain",
      };
  }
}
