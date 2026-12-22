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

import { effect, untracked } from "@angular/core";
import type {
  AbstractControl,
  ValidationErrors,
  ValidatorFn,
} from "@angular/forms";
import type {
  GrantCommand,
  SettingChange,
  TelemetryCheck,
  TelemetryTable,
} from "../../lib/aqua-types";
import { readString } from "../../lib/config-fields";
import { validateCronExpression } from "../../lib/cron";
import { formatInstant } from "../../lib/investigation-summary";

const UTF8_ENCODER = new TextEncoder();

/** Returns the UTF-8 byte length of `text`. */
export function countUtf8Bytes(text: string): number {
  return UTF8_ENCODER.encode(text).length;
}

/** Reactive validator enforcing a maximum UTF-8 byte length on trimmed input. */
export function maxUtf8BytesValidator(limit: number): ValidatorFn {
  return (control: AbstractControl): ValidationErrors | null => {
    const value = typeof control.value === "string" ? control.value : "";
    const bytes = countUtf8Bytes(value.trim());
    return bytes > limit ? { maxBytes: { actual: bytes, limit } } : null;
  };
}

/** Reactive validator checking five-field UTC cron syntax and numeric bounds. */
export function fiveFieldCronValidator(): ValidatorFn {
  return (control: AbstractControl): ValidationErrors | null => {
    const value = typeof control.value === "string" ? control.value : "";
    const message = validateCronExpression(value);
    return message ? { cron: message } : null;
  };
}

/**
 * Converts a `gs://bucket/path` URI to a Google Cloud Console Storage URL.
 * Specific object URIs open the object details view (`_details`); buckets and
 * trailing-slash prefixes open the folder browser.
 */
export function buildGcsConsoleUrl(
  uri: string | null | undefined,
): string | null {
  if (!uri?.startsWith("gs://")) return null;
  const trimmed = uri.slice("gs://".length).replace(/^\/+/, "");
  if (!trimmed) return null;
  const isDirectory = trimmed.endsWith("/") || !trimmed.includes("/");
  const clean = trimmed.replace(/\/+$/, "");
  const encoded = clean
    .split("/")
    .map((part) => encodeURIComponent(part))
    .join("/");
  return isDirectory
    ? `https://console.cloud.google.com/storage/browser/${encoded}`
    : `https://console.cloud.google.com/storage/browser/_details/${encoded}`;
}

/** Formats an RFC 3339 instant as the other timestamps of the page are
 *  printed ("Dec 8, 11:52 AM"), or null if absent or unparseable. */
export function formatPublishedAt(
  value: string | null | undefined,
): string | null {
  if (!value) return null;
  return Number.isNaN(new Date(value).getTime()) ? null : formatInstant(value);
}

/** Formats a memory source, shortening UUID chat session IDs to 8 chars. */
export function describeMemorySource(source: string): string {
  return /^[0-9a-f]{8}-[0-9a-f-]{27}$/i.test(source)
    ? `chat ${source.slice(0, 8)}`
    : source;
}

const TELEMETRY_SOURCE_LABELS: Readonly<Record<string, string>> = {
  big_query: "BigQuery Agent Analytics",
  cloud_ops: "Cloud Trace spans",
  cloud_logging: "Cloud Logging sink",
  atif_files: "ATIF files",
};

/** Names a telemetry source for a reader; an unknown one stays as stored. */
export function describeTelemetrySource(source: string): string {
  return TELEMETRY_SOURCE_LABELS[source] ?? source;
}

/**
 * Names how investigations pick trajectories, in the words every block of
 * Configuration uses.
 *
 * @param config - The effective configuration.
 * @returns "a weighted sample" for the value `weighted` of `data_sampling`,
 *   and so on for any value; "a sample" when the configuration names none.
 */
export function describeSampling(config: Record<string, unknown>): string {
  const sampling = readString(config, "data_sampling").trim();
  return sampling ? `a ${sampling} sample` : "a sample";
}

/** Returns a stable resource-and-role key for a grant command. */
export function buildGrantKey(grant: GrantCommand): string {
  return `${grant.resource} ${grant.role}`;
}

/** Returns grants from `previous` that are now satisfied in `result`. */
export function findGranted(
  previous: TelemetryCheck,
  result: TelemetryCheck,
): GrantCommand[] {
  const allowed = new Set(
    result.checks
      .filter((c) => c.status === "passed" || c.status === "empty")
      .map((c) => c.name),
  );
  const needed = new Set(result.grants.map(buildGrantKey));
  return previous.grants.filter(
    (g) =>
      !needed.has(buildGrantKey(g)) && g.checks.every((n) => allowed.has(n)),
  );
}

/** Returns a shallow copy of `config` with matching fields updated from `changes`. */
export function applyConfigChanges(
  config: Record<string, unknown>,
  changes: readonly SettingChange[],
): Record<string, unknown> {
  const next: Record<string, unknown> = { ...config };
  for (const change of changes) {
    if (change.field in next) {
      next[change.field] = change.after;
    }
  }
  return next;
}

/** Checks whether two telemetry table draft specs match exactly. */
export function isSameTelemetryTable(
  a: TelemetryTable,
  b: TelemetryTable,
): boolean {
  return (
    a.agentKey === b.agentKey &&
    a.dataset === b.dataset &&
    a.table === b.table &&
    a.payloadBucket === b.payloadBucket
  );
}

/** Computes the BigQuery table identifier allowed inside an investigation selector. */
export function nameSelectorTable(config: Record<string, unknown>): string {
  const table =
    readString(config, "telemetry_ingestion_source") === "cloud_logging"
      ? "completions_view"
      : readString(config, "telemetry_table");
  return `${readString(config, "telemetry_dataset")}.${table}`;
}

const TRANSPORT_FAILURE_PATTERN =
  /\b(ConnectError|ConnectionError|ConnectTimeout|ReadTimeout|TimeoutError|RemoteProtocolError|HTTPError|ECONNREFUSED|ECONNRESET|ETIMEDOUT|ENOTFOUND|502|503|504)\b|connection attempts failed|connection refused|timed out|did not respond in time|couldn't reach AQuA|request to AQuA failed|failed to fetch|agent unreachable|bad gateway|service unavailable/i;

/**
 * Reports whether an unavailability reason reflects an agent/network transport
 * failure rather than a deliberate unconfigured state.
 */
export function isTransportFailureReason(
  reason: string | null | undefined,
): boolean {
  return Boolean(reason && TRANSPORT_FAILURE_PATTERN.test(reason));
}

/**
 * Reports whether a response holds no answer because the agent could not be
 * reached: "not available", or no agent, with the reason of a failed request.
 *
 * Args:
 *   data: The response of a card.
 *   hasAgent: False when the response names no agent.
 *
 * Returns:
 *   True when the reason is a transport failure.
 */
export function isUnreachable(
  data: { available: boolean; reason?: string | null },
  hasAgent = true,
): boolean {
  return (
    (!data.available || !hasAgent) && isTransportFailureReason(data.reason)
  );
}

/**
 * Resolves the error of a card: a failed read, or a response that says the
 * agent could not be reached.
 *
 * Args:
 *   readError: The error of the read, if any.
 *   data: The response of the card, if any.
 *   hasAgent: False when the response names no agent.
 *
 * Returns:
 *   The error to show, or undefined.
 */
export function resolveSectionError(
  readError: unknown,
  data: { available: boolean; reason?: string | null } | undefined,
  hasAgent = true,
): unknown {
  if (readError) return readError;
  if (data && isUnreachable(data, hasAgent)) {
    return new Error(data.reason ?? "Couldn't reach AQuA.");
  }
  return undefined;
}

/**
 * Runs `reset` each time another agent is selected. The page and its cards
 * stay when the agent changes, so a card drops the edits it holds: an edit
 * written for one agent must not be saved for the next. Call it in the
 * constructor of the card.
 *
 * Args:
 *   readAgentKey: Reads the key of the selected agent.
 *   reset: Drops the edits of the card.
 */
export function watchAgentChange(
  readAgentKey: () => string | undefined,
  reset: () => void,
): void {
  let shownKey = untracked(readAgentKey);
  effect(() => {
    const key = readAgentKey();
    if (key === shownKey) return;
    shownKey = key;
    untracked(reset);
  });
}
