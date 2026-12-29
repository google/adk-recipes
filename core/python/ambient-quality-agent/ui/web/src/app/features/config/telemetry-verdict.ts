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

import type { TelemetryCheck } from "../../lib/aqua-types";
import { configLabel } from "../../lib/config-fields";

export type TelemetryTone = "success" | "warning" | "error" | "muted";

interface TelemetryVerdict {
  readonly tone: Exclude<TelemetryTone, "muted">;
  readonly title: string;
  readonly body: string;
}

const CHECK_STATUSES: Readonly<
  Record<string, { tone: TelemetryTone; word: string }>
> = {
  passed: { tone: "success", word: "ok" },
  empty: { tone: "warning", word: "empty" },
  denied: { tone: "warning", word: "denied" },
  missing: { tone: "error", word: "missing" },
  mismatch: { tone: "error", word: "wrong format" },
  error: { tone: "error", word: "failed" },
  skipped: { tone: "muted", word: "skipped" },
};

const REFUSAL_TEXT: Readonly<Record<string, string>> = {
  missing: "The table does not exist. Check the dataset and table names.",
  mismatch: "The table's columns do not match any telemetry format AQuA reads.",
  error: "AQuA couldn't read the table.",
};

const CHECK_NAMES: Readonly<Record<string, string>> = {
  table: "Table",
  schema: "Columns",
  rows: "Trajectories",
  payload: "Message content",
  log_view: "Log view",
};

const FIELD_LABELS: Readonly<Record<string, string>> = {
  telemetry_dataset: "Dataset",
  telemetry_table: "Table",
  telemetry_location: "Location",
  telemetry_ingestion_source: "Telemetry format",
  telemetry_payload_bucket: "Message content bucket",
};

export function describeCheckStatus(status: string): {
  tone: TelemetryTone;
  word: string;
} {
  return CHECK_STATUSES[status] ?? { tone: "muted", word: status };
}

export function formatCheckName(name: string): string {
  return CHECK_NAMES[name] ?? name;
}

export function formatTelemetryField(field: string): string {
  return FIELD_LABELS[field] ?? configLabel(field);
}

/** Classifies a telemetry check response into an actionable banner verdict. */
export function judgeTelemetryCheck(
  result: TelemetryCheck,
  agentName: string,
): TelemetryVerdict {
  if (result.refusal) {
    const failed = result.checks.find(
      (c) =>
        c.status === "missing" ||
        c.status === "mismatch" ||
        (c.status === "error" && (c.name === "table" || c.name === "rows")),
    );
    return {
      tone: "error",
      title: "AQuA cannot read this table",
      body:
        (failed ? REFUSAL_TEXT[failed.status] : undefined) ?? result.refusal,
    };
  }
  const hasStatus = (status: string) =>
    result.checks.some((c) => c.status === status);
  if (hasStatus("denied")) {
    return {
      tone: "warning",
      title: "AQuA needs read access",
      body: result.changes.length
        ? "Grant access below. You can save now and grant access later."
        : "Grant access below.",
    };
  }
  if (hasStatus("error")) {
    return {
      tone: "warning",
      title: "Some reads failed",
      body: "Investigations will miss data from failed reads. See the reads below for details.",
    };
  }
  if (hasStatus("empty")) {
    return {
      tone: "warning",
      title: `No trajectories for ${agentName} yet`,
      body: [
        result.changes.length
          ? "You can save this table now."
          : "AQuA already reads this table.",
        "Investigations will find trajectories once the agent has any.",
      ].join(" "),
    };
  }
  const sessions = result.checks.find((c) => c.name === "rows")?.detail;
  return {
    tone: "success",
    title: "AQuA can read this table",
    body: [
      sessions,
      result.changes.length
        ? "Save to use this table."
        : "AQuA already reads this table.",
    ]
      .filter(Boolean)
      .join(" "),
  };
}
