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

import type {
  InvestigationTrajectoriesPage,
  InvestigationTrajectoryRow,
  TrajectoryOutcome,
} from "../../lib/aqua-types";
import { listPickedFor, type PickedSignal } from "../../lib/estimates";
import { formatAquaDuration, formatAquaNumber } from "../../lib/formatters";
import { ABSENT } from "../../lib/investigation-summary";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../../lib/table-sort";
import { formatShortTrajectoryId } from "../../lib/utils";

/** Pages read for the list of one investigation, 100 rows each: 2,000
 *  trajectories, more than an investigation samples by default. */
export const TRAJECTORY_PAGES = 20;

/** Every trajectory an investigation sampled, in the order of the server.
 *  The panel filters, sorts and pages this list itself. */
export interface TrajectoryList {
  readonly trajectories: readonly InvestigationTrajectoryRow[];
  /** The trajectories the investigation sampled; null when the server sent
   *  no count. */
  readonly total: number | null;
  /** True when the investigation sampled more trajectories than were read. */
  readonly truncated: boolean;
}

/**
 * Reads every page of the trajectories of one investigation, up to
 * `TRAJECTORY_PAGES` pages.
 *
 * @param readPage - Reads one page; the token is undefined for the first.
 * @returns The rows of every page read, each trajectory once.
 */
export async function loadInvestigationTrajectories(
  readPage: (pageToken?: string) => Promise<InvestigationTrajectoriesPage>,
): Promise<TrajectoryList> {
  const trajectories: InvestigationTrajectoryRow[] = [];
  const seen = new Set<string>();
  let total: number | null = null;
  let pageToken: string | undefined;
  let hasMore = false;
  for (let page = 1; page <= TRAJECTORY_PAGES; page++) {
    const answer = await readPage(pageToken);
    total = answer.total;
    for (const row of answer.investigation_trajectories) {
      if (seen.has(row.trajectory_id)) continue;
      seen.add(row.trajectory_id);
      trajectories.push(row);
    }
    hasMore = Boolean(answer.next_page_token);
    if (!hasMore || answer.investigation_trajectories.length === 0) break;
    pageToken = answer.next_page_token ?? undefined;
  }
  return { trajectories, total, truncated: hasMore };
}

/** The outcomes in the order of the pipeline's end: the trajectories a
 *  reader looks for first stand first. */
export const TRAJECTORY_OUTCOMES: readonly TrajectoryOutcome[] = [
  "in_an_insight",
  "no_insight",
  "not_ingested",
];

/** The name of each outcome, in the filter and in the table. The last one
 *  has the name of its count in the pipeline. */
export const OUTCOME_LABELS: Readonly<Record<TrajectoryOutcome, string>> = {
  in_an_insight: "In an insight",
  no_insight: "No insight",
  not_ingested: "Ingestion failed",
};

/** The choice of the outcome filter. */
export type TrajectoryFilter = "all" | TrajectoryOutcome;

/** A sortable column of the trajectories table. */
export type TrajectoryColumn =
  | "trajectory"
  | "outcome"
  | "picked"
  | "tokens"
  | "slowest";

/** One row of the trajectories table. */
export interface TrajectoryRow {
  readonly id: string;
  readonly shortId: string;
  /** True when `shortId` leaves part of the ID out. */
  readonly isShortened: boolean;
  /** False for a trajectory without stored content: it has no page. */
  readonly hasPage: boolean;
  /** Null for an outcome this page does not know. */
  readonly outcome: TrajectoryOutcome | null;
  readonly outcomeLabel: string;
  /** A second line under the outcome, such as "Partially ingested". */
  readonly outcomeNote: string | null;
  readonly signals: readonly PickedSignal[];
  readonly tokens: number | null;
  readonly tokensText: string;
  readonly slowestMs: number | null;
  readonly slowestText: string;
}

function isOutcome(value: string): value is TrajectoryOutcome {
  return (TRAJECTORY_OUTCOMES as readonly string[]).includes(value);
}

function readFinite(value: number | null | undefined): number | null {
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

/**
 * Builds the rows of the trajectories table.
 *
 * @param trajectories - The sampled trajectories, in the order of the
 *   server.
 * @returns One row per trajectory, in the same order.
 */
export function buildTrajectoryRows(
  trajectories: readonly InvestigationTrajectoryRow[],
): TrajectoryRow[] {
  return trajectories.map((item) => {
    const id = item.trajectory_id;
    const shortId = formatShortTrajectoryId(id);
    const outcome = isOutcome(item.outcome) ? item.outcome : null;
    const tokens = readFinite(item.sampling_signals?.total_tokens);
    const slowestMs = readFinite(item.sampling_signals?.slowest_turn_ms);
    return {
      id,
      shortId,
      isShortened: shortId !== id.trim(),
      hasPage: outcome !== "not_ingested",
      outcome,
      outcomeLabel: outcome ? OUTCOME_LABELS[outcome] : item.outcome || ABSENT,
      outcomeNote:
        item.ingest_status === "partial" ? "Partially ingested" : null,
      signals: listPickedFor(item.sampling_signals),
      tokens,
      tokensText: tokens === null ? ABSENT : formatAquaNumber(tokens),
      slowestMs,
      slowestText:
        slowestMs === null ? ABSENT : formatAquaDuration(slowestMs / 1000),
    };
  });
}

/**
 * Counts the rows of each outcome, for the filter.
 *
 * @param rows - The rows of the table.
 * @returns The count of each outcome; zero for an outcome without a row.
 */
export function countTrajectoryOutcomes(
  rows: readonly TrajectoryRow[],
): Record<TrajectoryOutcome, number> {
  const counts: Record<TrajectoryOutcome, number> = {
    in_an_insight: 0,
    no_insight: 0,
    not_ingested: 0,
  };
  for (const row of rows) {
    if (row.outcome) counts[row.outcome] += 1;
  }
  return counts;
}

/**
 * Keeps the rows of one outcome whose ID contains the search text.
 *
 * @param rows - The rows of the table.
 * @param filter - The outcome to keep, or "all".
 * @param query - The search text; an empty text keeps every row.
 * @returns The rows that match both, in the given order.
 */
export function filterTrajectoryRows(
  rows: readonly TrajectoryRow[],
  filter: TrajectoryFilter,
  query: string,
): readonly TrajectoryRow[] {
  const needle = query.trim().toLowerCase();
  if (filter === "all" && !needle) return rows;
  return rows.filter(
    (row) =>
      (filter === "all" || row.outcome === filter) &&
      (!needle || row.id.toLowerCase().includes(needle)),
  );
}

/**
 * Sorts the rows by one column. Rows that compare equal keep the order of
 * the server.
 *
 * @param rows - The rows in the order of the server.
 * @param sort - The sorted column and its direction; null for the order of
 *   the server.
 * @returns The sorted rows.
 */
export function sortTrajectoryRows(
  rows: readonly TrajectoryRow[],
  sort: TableSort<TrajectoryColumn> | null,
): readonly TrajectoryRow[] {
  if (sort === null) return rows;
  const readOutcomeRank = (row: TrajectoryRow): number | null =>
    row.outcome ? TRAJECTORY_OUTCOMES.indexOf(row.outcome) : null;
  return sortRowsStable(rows, sort.direction, (a, b, dir) => {
    switch (sort.active) {
      case "trajectory":
        return compareText(a.id, b.id, dir);
      case "outcome":
        return compareNullableNumber(
          readOutcomeRank(a),
          readOutcomeRank(b),
          dir,
        );
      case "picked":
        return compareNullableNumber(a.signals.length, b.signals.length, dir);
      case "tokens":
        return compareNullableNumber(a.tokens, b.tokens, dir);
      case "slowest":
        return compareNullableNumber(a.slowestMs, b.slowestMs, dir);
    }
  });
}
