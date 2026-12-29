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

import type { InvestigationListItem } from "./aqua-types";
import { count } from "./counters";
import { startedAt } from "./investigation-state";
import {
  buildInvestigationStats,
  computePassRate,
  resolveTriggerKind,
  TRIGGER_NAMES,
} from "./investigation-summary";
import { deriveInvestigationStatus } from "./status-display";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "./table-sort";
import { computeTrajectoryCounts } from "./trajectory-counts";

/** The columns of the investigations table, which are its sort keys. */
export type InvestigationSortColumn =
  | "window"
  | "status"
  | "trigger"
  | "evaluated"
  | "passRate"
  | "insights";

export type InvestigationTableSort = TableSort<InvestigationSortColumn>;

/** The order the lists arrive in: the newest window first. */
export const DEFAULT_INVESTIGATION_SORT: InvestigationTableSort = {
  active: "window",
  direction: "desc",
};

/** Reports whether a sort is the order the lists arrive in. */
export function isDefaultInvestigationSort(
  sort: InvestigationTableSort,
): boolean {
  return (
    sort.active === DEFAULT_INVESTIGATION_SORT.active &&
    sort.direction === DEFAULT_INVESTIGATION_SORT.direction
  );
}

/**
 * Sorts investigations by a column of their table. The values are the ones
 * the cells print, so a column sorts as it reads.
 *
 * Args:
 *   investigations: The investigations, newest first.
 *   sort: The column and its direction.
 *   nowMs: The time the status of an investigation is derived at.
 *
 * Returns:
 *   The investigations in the order of the sort. The default sort returns
 *   the list as it is; an investigation without the value of the column
 *   stands last, and the given order decides a tie.
 */
export function sortInvestigations(
  investigations: readonly InvestigationListItem[],
  sort: InvestigationTableSort,
  nowMs: number,
): readonly InvestigationListItem[] {
  if (investigations.length <= 1 || isDefaultInvestigationSort(sort)) {
    return investigations;
  }
  const keyed = investigations.map((item) => ({
    item,
    value: resolveSortValue(item, sort.active, nowMs),
  }));
  return sortRowsStable(keyed, sort.direction, (a, b, dir) =>
    typeof a.value === "string" || typeof b.value === "string"
      ? compareText(String(a.value ?? ""), String(b.value ?? ""), dir)
      : compareNullableNumber(a.value, b.value, dir),
  ).map((entry) => entry.item);
}

/** Returns what a cell of the column stands for: a number, or its words. */
function resolveSortValue(
  item: InvestigationListItem,
  column: InvestigationSortColumn,
  nowMs: number,
): number | string | null {
  switch (column) {
    case "window":
      return startedAt(item);
    case "status":
      return deriveInvestigationStatus(item, nowMs).label;
    case "trigger":
      return TRIGGER_NAMES[resolveTriggerKind(item)];
    case "evaluated":
      return isCounted(item)
        ? computeTrajectoryCounts(item.counters).evaluated
        : null;
    case "passRate":
      return computePassRate(item);
    case "insights":
      return isCounted(item)
        ? count(item.counters?.insights_created) +
            count(item.counters?.insights_recurring)
        : null;
  }
}

/** Reports whether an investigation has counts to print. */
function isCounted(item: InvestigationListItem): boolean {
  return buildInvestigationStats(item) !== null;
}
