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

/** When an investigation counts as still in flight.
 *
 * The pages list what runs now, name what stopped moving, and read the lists
 * again while something runs. "Is anything in flight?" is the one judgement
 * they rest on, which is why it lives here as pure functions over the list:
 * nothing below touches the DOM, the clock or the network.
 */

/** What these predicates need off an investigation. A structural subset of
 *  `InvestigationListItem` so callers holding partial records still type-check. */
export interface InvestigationLike {
  investigation_id?: string;
  status?: string | null;
  created_at?: string | null;
  /** Fallback timestamp when `created_at` is absent on the record. */
  window_end?: string | null;
  /** When a `scheduled` investigation's delayed trigger is due to fire. */
  due_at?: string | null;
  /** How far the investigation got, whose `updated_at` is its last sign of
   *  life. */
  progress?: { updated_at: string } | null;
}

/** The two statuses an investigation passes through before it settles.
 *  `format_investigation` emits them in the same vocabulary the status pill
 *  renders (done / pending / running / failed); anything else -- an unknown
 *  status, a missing one -- is treated as settled, so an unrecognised value
 *  is never listed as running. A `scheduled` investigation is left out too:
 *  nothing runs for it until its trigger fires. */
export const IN_FLIGHT_STATUSES = ["pending", "running"];

/** How long an investigation may claim to be in flight without a sign of life
 *  before we stop believing it. A job that dies without writing its record
 *  leaves a `pending` row behind forever, and a page that believed that row
 *  would list it as running for good -- also across a reload, because the
 *  state is the server's. A running investigation writes how far it got as each stage
 *  starts, and again every few minutes while one runs
 *  (`PROGRESS_INTERVAL_SECONDS` in core/nodes/_stage.py), so a long one keeps
 *  showing it is alive and a dead one falls silent. Half an hour without a
 *  word is a long silence, and short enough that a wedged record is soon
 *  named as stalled. */
export const STALE_AFTER_MS = 30 * 60 * 1000;

/** How long past `due_at` a `scheduled` investigation still counts as queued
 *  before its delayed trigger is treated as overdue/lost
 *  (`SCHEDULED_INVESTIGATION_GRACE_MINUTES` in `tools/investigations/models.py`). */
export const SCHEDULED_GRACE_MS = 60 * 60 * 1000;

/** How often the list is re-read while something is in flight. */
export const POLL_INTERVAL_MS = 30000;

/** When an investigation started, by whichever timestamp the record carries, or
 *  null when it carries neither. */
export function startedAt(
  investigation: InvestigationLike | null | undefined,
): number | null {
  const t = Date.parse(
    (investigation &&
      (investigation.created_at ||
        investigation.due_at ||
        investigation.window_end)) ||
      "",
  );
  return Number.isFinite(t) ? t : null;
}

/** When an investigation last showed it was working: the last time it said how
 *  far it got, or its start when it has said nothing yet. Null when the record
 *  carries neither. */
function resolveLastActiveAt(
  investigation: InvestigationLike | null | undefined,
): number | null {
  const started = startedAt(investigation);
  const staged = Date.parse(investigation?.progress?.updated_at || "");
  if (!Number.isFinite(staged)) return started;
  return started === null ? staged : Math.max(started, staged);
}

function isUnsettled(
  investigation: InvestigationLike | null | undefined,
): boolean {
  return IN_FLIGHT_STATUSES.includes(
    String(investigation?.status || "").toLowerCase(),
  );
}

/** An investigation we are still waiting on: unsettled status, and heard from
 *  recently enough that the record need not be assumed abandoned. An
 *  investigation with no usable timestamp counts as in flight -- it cannot be
 *  shown to be stale, and treating "unknown" as expired would re-enable the
 *  button in exactly the case where a second investigation is most likely to duplicate
 *  the first. */
export function isInFlight(
  investigation: InvestigationLike | null | undefined,
  now: number,
): boolean {
  if (!isUnsettled(investigation)) return false;
  const active = resolveLastActiveAt(investigation);
  if (active === null) return true;
  return !(now - active > STALE_AFTER_MS);
}

export function listInFlightInvestigations<T extends InvestigationLike>(
  investigations: readonly T[] | null | undefined,
  now: number = Date.now(),
): T[] {
  return (investigations || []).filter((investigation) =>
    isInFlight(investigation, now),
  );
}

/** An investigation the record still calls pending or running, and that we have
 *  stopped waiting on. Worth naming rather than just ignoring: the row says
 *  "running" while the button is available, and a reader is owed the reason. */
export function isStalled(
  investigation: InvestigationLike | null | undefined,
  now: number = Date.now(),
): boolean {
  return isUnsettled(investigation) && !isInFlight(investigation, now);
}

export function listStalledInvestigations<T extends InvestigationLike>(
  investigations: readonly T[] | null | undefined,
  now: number = Date.now(),
): T[] {
  return (investigations || []).filter((investigation) =>
    isStalled(investigation, now),
  );
}

/** How long an investigation claiming to be in flight has gone without a sign
 *  of life, coarsely -- "45m", "6h", "2d". Coarse on purpose: the figure is
 *  context for "this is not moving", and a live-looking "6h 04m" beside an
 *  investigation nothing is watching would be a fiction. */
export function inFlightAge(
  investigation: InvestigationLike | null | undefined,
  now: number = Date.now(),
): string {
  const active = resolveLastActiveAt(investigation);
  if (active === null) return "";
  const minutes = Math.floor((now - active) / 60000);
  if (minutes < 1) return "under a minute";
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  return hours < 48 ? `${hours}h` : `${Math.floor(hours / 24)}d`;
}

/** A copy of the investigations, newest first by whichever start timestamp each
 *  record carries, with the undated ones last, in the order given. By time, not
 *  by string: offsets written as "Z" and as "+00:00" do not sort as text. */
export function newestFirst<T extends InvestigationLike>(
  investigations: readonly T[],
): T[] {
  return [...investigations].sort((a, b) => {
    const ta = startedAt(a) ?? -Infinity;
    const tb = startedAt(b) ?? -Infinity;
    // Equal first: two undated investigations would otherwise give -Infinity -
    // -Infinity, which is NaN.
    return ta === tb ? 0 : tb - ta;
  });
}

/** Whether a `scheduled` investigation is still within its due-time grace
 *  window (`ongoing.is_ongoing_investigation` in `tools/investigations/ongoing.py`).
 *
 * Args:
 *   investigation: Investigation record to check.
 *   now: Reference epoch timestamp in milliseconds; defaults to the current time.
 *
 * Returns:
 *   True if `investigation` is `scheduled` and not past `due_at + SCHEDULED_GRACE_MS`.
 */
export function isScheduledActive(
  investigation: InvestigationLike | null | undefined,
  now: number = Date.now(),
): boolean {
  if (String(investigation?.status || "").toLowerCase() !== "scheduled") {
    return false;
  }
  const due = Date.parse(investigation?.due_at || "");
  if (!Number.isFinite(due)) return true;
  return now <= due + SCHEDULED_GRACE_MS;
}

/** Active `scheduled` investigations within their due-time grace window,
 *  ordered newest first. */
export function listScheduledInvestigations<T extends InvestigationLike>(
  investigations: readonly T[] | null | undefined,
  now: number = Date.now(),
): T[] {
  return newestFirst(
    (investigations || []).filter((investigation) =>
      isScheduledActive(investigation, now),
    ),
  );
}

/** Investigations currently running/queued (`pending`/`running` within
 *  `STALE_AFTER_MS`) or awaiting a delayed update trigger (`scheduled` within
 *  `SCHEDULED_GRACE_MS`), ordered newest first. */
export function listOngoingInvestigations<T extends InvestigationLike>(
  investigations: readonly T[] | null | undefined,
  now: number = Date.now(),
): T[] {
  return newestFirst(
    (investigations || []).filter(
      (investigation) =>
        isInFlight(investigation, now) || isScheduledActive(investigation, now),
    ),
  );
}

/** What an investigation that settles makes stale: the totals, the days,
 *  the lists of insights, the health, and the entries of one insight and of
 *  one investigation. Each is the first key segment after the agent scope. */
export const SETTLED_INVESTIGATION_KEYS: readonly string[] = [
  "stats",
  "daily",
  "insights",
  "health",
  "insight",
  "investigation",
];

/**
 * Tells whether an investigation left the running set between two polls.
 * The count of running investigations says too little: with two in flight,
 * one can finish while the count stays above zero.
 *
 * @param previous - The ids in flight at the poll before.
 * @param current - The ids in flight now.
 * @returns True when an id of `previous` is not in `current`.
 */
export function hasSettledInvestigation(
  previous: ReadonlySet<string>,
  current: ReadonlySet<string>,
): boolean {
  for (const id of previous) {
    if (!current.has(id)) return true;
  }
  return false;
}
