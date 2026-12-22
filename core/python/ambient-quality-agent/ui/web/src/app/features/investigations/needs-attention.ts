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

/** What a reader of the Investigations page must act on.
 *
 * At most three rows, in a fixed order: investigations that stopped making
 * progress, automatic investigations that fail and have not recovered, and a
 * window
 * that no investigation read. Pure functions over the lists the page holds.
 */

import {
  INVESTIGATIONS_LIST_LIMIT,
  type InvestigationListItem,
} from "../../lib/aqua-types";
import { DASHBOARD_DAYS } from "../../lib/day-buckets";
import { isNoData } from "../../lib/failure";
import { formatAquaDate, formatWindowSpan } from "../../lib/formatters";
import {
  inFlightAge,
  listStalledInvestigations,
  newestFirst,
} from "../../lib/investigation-state";
import { describeProgress, isAmbient } from "../../lib/investigation-summary";
import { shortenId } from "../../lib/utils";

/** How far apart two windows may be and still count as adjacent. */
const WINDOW_GAP_SLACK_MS = 60_000;

export interface AttentionItem {
  readonly kind: "stalled" | "failing" | "unread";
  readonly icon: "warning" | "error";
  readonly title: string;
  readonly detail: string | null;
  /** The investigation the row opens; null when it opens no single one. */
  readonly investigationId: string | null;
  /** Whether the row opens the table filtered to the failed and the
   *  stalled investigations. */
  readonly opensAttentionFilter: boolean;
  /** The investigation the row offers to cancel. */
  readonly cancellable: InvestigationListItem | null;
}

function formatUtcTime(iso: string | null | undefined, now: number): string {
  return formatAquaDate(iso, "short", now, "UTC");
}

function readStatus(investigation: InvestigationListItem): string {
  return (investigation.status || "").toLowerCase();
}

function buildStalledItem(
  inFlight: readonly InvestigationListItem[],
  now: number,
): AttentionItem | null {
  // Oldest sign of life first.
  const stalled = listStalledInvestigations(inFlight, now)
    .map((item) => ({
      item,
      since: item.progress?.updated_at || item.created_at,
    }))
    .sort((a, b) => Date.parse(a.since) - Date.parse(b.since));
  const first = stalled[0];
  if (!first) return null;
  if (stalled.length > 1) {
    return {
      kind: "stalled",
      icon: "warning",
      title: `${stalled.length} investigations without an update, the oldest for ${inFlightAge(first.item, now)}.`,
      detail: null,
      investigationId: null,
      opensAttentionFilter: true,
      cancellable: null,
    };
  }
  const progress = first.item.progress;
  const counts = progress ? describeProgress(progress) : "";
  return {
    kind: "stalled",
    icon: "warning",
    title: `Investigation ${shortenId(first.item.investigation_id)}: no update for ${inFlightAge(first.item, now)}.`,
    detail: progress
      ? `${progress.stage}${counts ? ` · ${counts}` : ""}`
      : "No progress yet",
    investigationId: first.item.investigation_id,
    opensAttentionFilter: false,
    cancellable: first.item,
  };
}

function buildFailingItem(
  newest: readonly InvestigationListItem[],
  now: number,
): AttentionItem | null {
  const failed: InvestigationListItem[] = [];
  let recovered = false;
  for (const item of newestFirst(newest)) {
    if (!isAmbient(item)) continue;
    if (readStatus(item) === "done") {
      recovered = true;
      break;
    }
    if (readStatus(item) === "failed" && !isNoData(item.error)) {
      failed.push(item);
    }
  }
  const latest = failed[0];
  const oldest = failed.at(-1);
  if (!latest || !oldest) return null;
  // One line: the first line of the error.
  const error = latest.error?.split("\n")[0]?.trim();
  const detail = error ? `Latest error: ${error}` : null;
  const formatFailedAt = (item: InvestigationListItem) =>
    formatUtcTime(item.finished_at ?? item.created_at, now);
  if (failed.length === 1) {
    return {
      kind: "failing",
      icon: "error",
      title: `Investigation ${shortenId(latest.investigation_id)} failed at ${formatFailedAt(latest)}.`,
      detail,
      investigationId: latest.investigation_id,
      opensAttentionFilter: false,
      cancellable: null,
    };
  }
  return {
    kind: "failing",
    icon: "error",
    // A list that is full and holds no finished investigation may be cut
    // before the first failure.
    title: `${!recovered && newest.length >= INVESTIGATIONS_LIST_LIMIT ? "At least " : ""}${failed.length} automatic investigations failed since ${formatFailedAt(oldest)}.`,
    detail,
    investigationId: null,
    opensAttentionFilter: true,
    cancellable: null,
  };
}

/** True when two times are the same but for a slow write. */
function isSameTime(a: number, b: number): boolean {
  return Math.abs(a - b) <= WINDOW_GAP_SLACK_MS;
}

interface TimeSpan {
  readonly start: number;
  readonly end: number;
  readonly item: InvestigationListItem;
}

function readWindows(
  investigations: readonly InvestigationListItem[],
): TimeSpan[] {
  return investigations
    .filter((item) => isAmbient(item))
    .map((item) => ({
      start: Date.parse(item.window_start ?? ""),
      end: Date.parse(item.window_end ?? ""),
      item,
    }))
    .filter(({ start, end }) => Number.isFinite(start) && Number.isFinite(end));
}

/**
 * Reports whether windows cover a span together: sorted by their start, each
 * begins where the ones before it have reached, and the last one reaches the
 * end of the span.
 *
 * Args:
 *   windows: The windows, in any order.
 *   start: The start of the span, in epoch milliseconds.
 *   end: The end of the span, in epoch milliseconds.
 *
 * Returns:
 *   True when no part of the span is outside every window.
 */
function coversSpan(
  windows: readonly TimeSpan[],
  start: number,
  end: number,
): boolean {
  let reached = start;
  for (const span of [...windows].sort((a, b) => a.start - b.start)) {
    if (span.start > reached + WINDOW_GAP_SLACK_MS) break;
    reached = Math.max(reached, span.end);
    if (reached >= end - WINDOW_GAP_SLACK_MS) return true;
  }
  return false;
}

function buildUnreadItem(
  inFlight: readonly InvestigationListItem[],
  newest: readonly InvestigationListItem[],
  now: number,
): AttentionItem | null {
  const windows = readWindows(
    newest.filter((item) => readStatus(item) === "done"),
  ).sort((a, b) => b.end - a.end);
  // An investigation in flight is reading its window.
  const beingRead = readWindows(inFlight);
  const failed = readWindows(
    newest.filter((item) => readStatus(item) === "failed"),
  );
  // The page shows the last 14 UTC days: an older gap is not its subject.
  const today = new Date(now);
  const periodStart = Date.UTC(
    today.getUTCFullYear(),
    today.getUTCMonth(),
    today.getUTCDate() - (DASHBOARD_DAYS - 1),
  );
  // Newest gap first: the page names one. `next` is the window with the
  // earliest start of the windows gone through: a long window covers what
  // lies between the shorter ones inside it and the windows before them.
  let next = windows[0];
  for (const previous of windows.slice(1)) {
    if (!next) break;
    const gapStart = previous.end;
    const gapEnd = next.start;
    if (gapEnd < periodStart) break;
    if (
      gapEnd - gapStart <= WINDOW_GAP_SLACK_MS ||
      coversSpan(beingRead, gapStart, gapEnd)
    ) {
      if (previous.start < next.start) next = previous;
      continue;
    }
    // The investigation that failed on exactly this window says why.
    const cause = failed.find(
      (span) =>
        isSameTime(span.start, gapStart) && isSameTime(span.end, gapEnd),
    );
    return {
      kind: "unread",
      icon: "warning",
      // The window as a subject: without the length a table row adds.
      title: `${formatWindowSpan(previous.item.window_end, next.item.window_start, { now })} was never read.`,
      detail: null,
      investigationId: cause?.item.investigation_id ?? null,
      opensAttentionFilter: false,
      cancellable: null,
    };
  }
  return null;
}

/**
 * Builds the rows of the "Needs attention" list.
 *
 * Args:
 *   inFlight: Every investigation in flight, whatever its age.
 *   newest: The newest investigations of the agent, in any order.
 *   now: The current time in epoch milliseconds.
 *
 * Returns:
 *   At most three rows: stalled, still failing, never read. Empty when
 *   nothing needs attention. A window counts as never read when it lies
 *   between two finished automatic investigations, ends inside the 14 UTC
 *   days of the page, and no investigation in flight is reading it.
 */
export function buildAttentionItems(
  inFlight: readonly InvestigationListItem[],
  newest: readonly InvestigationListItem[],
  now: number,
): readonly AttentionItem[] {
  return [
    buildStalledItem(inFlight, now),
    buildFailingItem(newest, now),
    buildUnreadItem(inFlight, newest, now),
  ].filter((item): item is AttentionItem => item !== null);
}
