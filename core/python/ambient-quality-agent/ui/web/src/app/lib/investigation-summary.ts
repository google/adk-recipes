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

/** How an investigation describes itself on a row and in its detail header.
 *
 * Functions over an investigation record, without the network. They read
 * the clock for the year of a date and the document for the viewer mode. The
 * investigations table and the investigation detail render the same facts in
 * different shapes, and an investigation that reported one window on the list
 * and another on its own page would be a dashboard disagreeing with itself.
 */

import type {
  InvestigationCounters,
  InvestigationProgress,
  Stats,
} from "./aqua-types";
import { count } from "./counters";
import { hasEstimates } from "./estimates";
import { describeFailure, isNoData } from "./failure";
import {
  formatAquaDate,
  formatAquaNumber,
  formatNounCount,
} from "./formatters";
import {
  type InvestigationLike,
  inFlightAge,
  isInFlight,
  isStalled,
} from "./investigation-state";
import { isViewerMode } from "./viewer-mode";

/** What these helpers need off an investigation. A structural subset of
 *  `InvestigationListItem` so the helpers stay testable against a literal, and
 *  so a caller holding a partial record -- an older row missing half its
 *  columns -- still type-checks. */
export interface InvestigationRecordLike extends InvestigationLike {
  status?: string | null;
  error?: string | null;
  observed_agent_key?: string | null;
  trigger_type?: string | null;
  window_start?: string | null;
  window_end?: string | null;
  due_at?: string | null;
  counters?: InvestigationCounters;
  metrics_passed?: number | null;
  metrics_failed?: number | null;
  metrics_errored?: number | null;
  progress?: InvestigationProgress | null;
}

/** The em dash every unset field renders as, so "nothing recorded" looks the
 *  same everywhere rather than alternating with a blank cell. */
export const ABSENT = "—";

/** Formats an ISO timestamp in local time as the dates of the app are printed
 *  ("Sep 24, 8:00 AM", with the year when the moment is more than about
 *  eleven months from now).
 *  Unparseable strings are returned verbatim rather than replaced with
 *  `ABSENT` so malformed values remain visible. */
export function formatInstant(
  iso: string | null | undefined,
  timeZone?: string,
): string {
  if (!iso) return ABSENT;
  const d = new Date(iso);
  return Number.isNaN(d.getTime())
    ? iso
    : // An absent time zone is the time zone of the reader.
      formatAquaDate(d, "short", Date.now(), timeZone);
}

/** An investigation's counters in the shape of the totals, so one
 *  investigation is counted as the totals are. Null when every counter is
 *  zero: an investigation still running, or a record older than the
 *  counters, neither of which measured anything. */
export function buildInvestigationStats(
  investigation: InvestigationRecordLike,
): Stats | null {
  const counters = investigation.counters;
  if (!counters || !Object.values(counters).some((v) => count(v) > 0))
    return null;
  return { investigations: 1, ...counters };
}

/** Why an investigation has no counts, for the place where they would stand.
 *  An investigation still going writes its counters when it finishes, and a
 *  failed one writes none (`run_investigation_graph` in
 *  core/investigation/job_execution.py). */
export function describeNoCounts(
  investigation: InvestigationRecordLike,
): string {
  const status = (investigation.status || "").toLowerCase();
  if (status === "cancelled")
    return "No counts: a canceled investigation records none.";
  if (investigation.error || status === "failed")
    return "No counts: a failed investigation records none.";
  if (status === "scheduled") {
    return "No counts yet: the investigation has not started.";
  }
  if (status === "running" || status === "pending") {
    return "No counts yet: they are recorded when the investigation finishes.";
  }
  return "No counts were recorded.";
}

/** How far an investigation still going got, from the newest stage row its
 *  pipeline wrote.
 *
 * Null for an investigation that has settled, for a stalled one, whose last
 * row says nothing about now, and for one that has written none yet.
 */
export function extractCurrentProgress(
  investigation: InvestigationRecordLike,
  now: number = Date.now(),
): InvestigationProgress | null {
  if (!isInFlight(investigation, now)) return null;
  return investigation.progress ?? null;
}

/** The counts a stage has, in words: "45 of 205 trajectories, 12 findings",
 *  "1 finding", "3 candidate insights". */
export function describeProgress(progress: InvestigationProgress): string {
  const words: string[] = [];
  if (progress.total != null) {
    words.push(
      `${formatAquaNumber(count(progress.evaluated))} of ${formatNounCount(progress.total, "trajectory")}`,
    );
  }
  if (progress.findings != null) {
    words.push(formatNounCount(progress.findings, "finding"));
  }
  if (progress.clusters != null) {
    words.push(formatNounCount(progress.clusters, "candidate insight"));
  }
  return words.join(", ");
}

/** Whether an investigation is waiting for the delayed trigger that a
 *  deployment of the agent set: the status the pages name "Waiting". */
export function isScheduled(investigation: InvestigationRecordLike): boolean {
  return (investigation.status || "").toLowerCase() === "scheduled";
}

/** Whether an investigation has not finished, so a user can still cancel it:
 *  the statuses `model.cancel_investigation` accepts. */
export function isCancellable(investigation: InvestigationRecordLike): boolean {
  const status = (investigation.status || "").toLowerCase();
  return status === "scheduled" || status === "pending" || status === "running";
}

/** Whether a scheduled investigation's trigger is due and has not started it.
 *  The server fails such an investigation at the first submission after
 *  `SCHEDULED_INVESTIGATION_GRACE_MINUTES` (tools/investigations/models.py); until
 *  then the row says it is late rather than still waiting. */
export function isPastDue(
  investigation: InvestigationRecordLike,
  now: number = Date.now(),
): boolean {
  if (!isScheduled(investigation)) return false;
  const due = Date.parse(investigation.due_at || "");
  return Number.isFinite(due) && now > due;
}

/** When a scheduled investigation starts, and why it waits, for a tooltip or a
 *  header. Null for an investigation that is not scheduled. The due time is
 *  in `timeZone` when given (a page whose times are in UTC passes "UTC"),
 *  else in the time zone of the reader. */
export function renderScheduledText(
  investigation: InvestigationRecordLike,
  now: number = Date.now(),
  timeZone?: string,
): string | null {
  if (!isScheduled(investigation)) return null;
  const wait =
    "After a deployment of the agent, AQuA waits so that the trajectories " +
    "of the new revision can accumulate.";
  // A record without a due time says the rest without the moment.
  if (!investigation.due_at) return `Not started yet. ${wait}`;
  const due = formatInstant(investigation.due_at, timeZone);
  if (isPastDue(investigation, now)) {
    return `Was due to start at ${due} and has not started yet.`;
  }
  return `Starts at ${due}. ${wait}`;
}

/** Names an investigation's state when it has no evaluated trajectories to
 *  count: "skipped", "cancelled", "failed", "no data" (an investigation that
 *  failed because there was nothing to read), "waiting", "stalled",
 *  "running", "pending" or "no trajectories evaluated". Returns null for an
 *  investigation with evaluated trajectories, whose pass and fail counts
 *  say more. The pass rate of a row reads no rate for an investigation that
 *  has such a word. */
export function formatInvestigationStateWord(
  investigation: InvestigationRecordLike,
): string | null {
  const status = (investigation.status || "").toLowerCase();
  if (status === "skipped") return "skipped";
  if (status === "cancelled") return "cancelled";
  if (investigation.error)
    return isNoData(investigation.error) ? "no data" : "failed";
  if (status === "failed") return "failed";
  if (status === "scheduled") return "waiting";
  if (isStalled(investigation)) return "stalled";
  if (status === "running" || status === "pending") return status;
  const counters = investigation.counters;
  const reached =
    count(counters?.trajectories_eval_passed) +
    count(counters?.trajectories_eval_failed) +
    count(counters?.trajectories_eval_errored);
  if (reached === 0) return "no trajectories evaluated";
  return null;
}

/** The share of an investigation's judged trajectories that passed: passed over
 *  passed and failed. Eval-service errors are left out, being a failure of the
 *  eval service rather than of the agent (`trajectories_eval_errored` in
 *  tools/investigations/models.py). Estimated for all traffic in the window
 *  when the investigation recorded estimates (`hasEstimates`), and the sample's
 *  own rate otherwise. Null for an investigation whose row names a state
 *  instead, and for one whose every evaluation errored. */
export function computePassRate(
  investigation: InvestigationRecordLike,
): number | null {
  if (formatInvestigationStateWord(investigation)) return null;
  const counters = investigation.counters;
  const estimated = hasEstimates(counters);
  const passed = count(
    estimated
      ? counters?.estimated_trajectories_eval_passed
      : counters?.trajectories_eval_passed,
  );
  const failed = count(
    estimated
      ? counters?.estimated_trajectories_eval_failed
      : counters?.trajectories_eval_failed,
  );
  return passed + failed > 0 ? passed / (passed + failed) : null;
}

/** The trigger type of an investigation a user started with "Run
 *  investigation" or the command line (`MANUAL_TRIGGER_TYPE` in
 *  tools/investigations/models.py). */
const MANUAL_TRIGGER_TYPE = "manual";

/** The trigger type of an investigation a user started in a chat with a
 *  selector of trajectories or an evaluation focus (`CUSTOM_TRIGGER_TYPE` in
 *  tools/investigations/models.py). */
const CUSTOM_TRIGGER_TYPE = "custom";

/** Trigger types of an investigation that follows a deployment of the
 *  observed agent: the notice of the change (`update`) comes back as a
 *  delayed `task_fire`. */
const AFTER_DEPLOYMENT_TRIGGER_TYPES: ReadonlySet<string> = new Set([
  "task_fire",
  "update",
]);

/** Whether an investigation is an automatic one: scheduled or after a
 *  deployment. Automatic investigations each cover the time since the last
 *  one, so their figures compare; an investigation a user started chooses
 *  its own window or trajectories (`NON_AMBIENT_TRIGGER_TYPES` in
 *  tools/investigations/models.py). A record with no trigger is treated as
 *  automatic. */
export function isAmbient(investigation: InvestigationRecordLike): boolean {
  const kind = resolveTriggerKind(investigation);
  return kind !== "manual" && kind !== "custom";
}

/** How an investigation was started, by the name a reader sees: `manual`
 *  for one a user started with "Run investigation" or the command line,
 *  `custom` for one a user started in a chat, `after_deployment` for one
 *  that follows a deployment of the observed agent, and `scheduled` for
 *  every other trigger. */
export type TriggerKind =
  | "scheduled"
  | "after_deployment"
  | "manual"
  | "custom";

/** The kinds in the order a filter offers them: the two automatic kinds,
 *  then the two a user starts. */
export const TRIGGER_KINDS: readonly TriggerKind[] = [
  "scheduled",
  "after_deployment",
  "manual",
  "custom",
];

/** The name of each kind, the same on every page. */
export const TRIGGER_NAMES: Readonly<Record<TriggerKind, string>> = {
  scheduled: "Scheduled",
  after_deployment: "After deployment",
  manual: "Manual",
  custom: "Custom",
};

/** What each kind is, for a tooltip. No sentence names a start that has not
 *  happened: an investigation after a deployment waits for its due time. */
export const TRIGGER_HINTS: Readonly<Record<TriggerKind, string>> = {
  scheduled: "Started by the schedule.",
  after_deployment: "Follows a deployment of the agent.",
  manual: "Started by a user with Run investigation or the command line.",
  custom:
    "Started in a chat, on trajectories a user chose or with an evaluation focus.",
};

/** Sorts an investigation into its `TriggerKind`, case-insensitively.
 *
 * Args:
 *   investigation: The investigation record, read for its `trigger_type`.
 *
 * Returns:
 *   `manual`, `custom` or `after_deployment` for the trigger types of those
 *   kinds; `scheduled` for anything else, including a record with an empty
 *   or unknown `trigger_type`.
 */
export function resolveTriggerKind(
  investigation: InvestigationRecordLike,
): TriggerKind {
  const trigger = (investigation.trigger_type || "").toLowerCase();
  if (trigger === MANUAL_TRIGGER_TYPE) return "manual";
  if (trigger === CUSTOM_TRIGGER_TYPE) return "custom";
  if (AFTER_DEPLOYMENT_TRIGGER_TYPES.has(trigger)) return "after_deployment";
  return "scheduled";
}

/** Pulls the evaluation focus a custom investigation was started with off
 * its overrides.
 *
 * Args:
 *   investigation: The investigation record; `custom_overrides` is null for an
 *     automatic investigation.
 *
 * Returns:
 *   The trimmed focus, or null when the investigation has none.
 */
export function extractReviewFocus(investigation: {
  custom_overrides?: { review_focus?: string | null } | null;
}): string | null {
  return investigation.custom_overrides?.review_focus?.trim() || null;
}

/** Explains why an investigation left part of its sample unread.
 *
 * Args:
 *   counters: Counter mapping from the investigation record.
 *
 * Returns:
 *   A sentence with the cause and the unread count when
 *   `trajectories_unread` is positive,
 *   or null when the investigation read its full sample. The sample and the
 *   evaluated trajectories stand in the summary under the notice.
 */
export function renderMemoryTruncatedText(
  counters: Partial<InvestigationCounters> | undefined,
): string | null {
  const unread = count(counters?.trajectories_unread);
  if (unread === 0) return null;
  const word = unread === 1 ? "trajectory was" : "trajectories were";
  return `AQuA neared its memory limit: ${formatAquaNumber(unread)} ${word} left unread.`;
}

/**
 * Explains why an in-flight investigation is considered stalled.
 *
 * Args:
 *   investigation: Investigation record to inspect.
 *   now: Current epoch milliseconds (defaults to `Date.now()`).
 *
 * Returns:
 *   Human-readable explanation when stalled, or `null` otherwise.
 */
export function formatStalledHint(
  investigation: InvestigationRecordLike,
  now: number = Date.now(),
): string | null {
  if (!isStalled(investigation, now)) return null;
  const status = (investigation.status || "running").toLowerCase();
  const record = `No update for ${inFlightAge(investigation, now)}. The record still says ${status}`;
  // A viewer cannot run an investigation, so the sentence ends there.
  return isViewerMode()
    ? `${record}.`
    : `${record}, but you can run a new investigation.`;
}

/**
 * Returns contextual state tooltip text for failed, no-data, scheduled, or
 * stalled investigations.
 *
 * Args:
 *   investigation: Investigation record to inspect.
 *   now: Current epoch milliseconds (defaults to `Date.now()`).
 *   timeZone: Time zone of the due time of a scheduled investigation
 *     (defaults to the time zone of the reader).
 *
 * Returns:
 *   Tooltip explanation string, or `null` when no extra explanation is needed.
 */
export function resolveRowStateHint(
  investigation: InvestigationRecordLike,
  now: number = Date.now(),
  timeZone?: string,
): string | null {
  if (investigation.error) {
    const failure = describeFailure(investigation.error);
    return failure.kind === "no-data"
      ? (failure.hint ?? failure.cause)
      : investigation.error;
  }
  const scheduled = renderScheduledText(investigation, now, timeZone);
  if (scheduled) return scheduled;
  return formatStalledHint(investigation, now);
}
