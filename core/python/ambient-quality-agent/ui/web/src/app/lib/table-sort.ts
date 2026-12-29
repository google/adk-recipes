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

/** The direction of a sorted column. */
export type SortDirection = "asc" | "desc";

/** The column a table is sorted by, and its direction. */
export interface TableSort<Column extends string> {
  readonly active: Column;
  readonly direction: SortDirection;
}

/**
 * Compares two numbers for a sorted column.
 *
 * Args:
 *   a: First value, or nothing for a row without the value.
 *   b: Second value.
 *   dir: `1` for ascending, `-1` for descending.
 *
 * Returns:
 *   The order of the two. A row without the value stands last in both
 *   directions.
 */
export function compareNullableNumber(
  a: number | null | undefined,
  b: number | null | undefined,
  dir: 1 | -1,
): number {
  const aValid = a != null && Number.isFinite(a);
  const bValid = b != null && Number.isFinite(b);
  if (aValid && bValid) return (a - b) * dir;
  if (aValid) return -1;
  if (bValid) return 1;
  return 0;
}

/**
 * Compares two texts for a sorted column, without regard to case and with
 * the numbers inside a text in numeric order.
 *
 * Args:
 *   a: First text.
 *   b: Second text.
 *   dir: `1` for ascending, `-1` for descending.
 *
 * Returns:
 *   The order of the two. An empty text stands last in both directions.
 */
export function compareText(a: string, b: string, dir: 1 | -1): number {
  const aTrim = a.trim();
  const bTrim = b.trim();
  if (aTrim && bTrim) {
    return (
      aTrim.localeCompare(bTrim, undefined, {
        sensitivity: "base",
        numeric: true,
      }) * dir
    );
  }
  if (aTrim) return -1;
  if (bTrim) return 1;
  return 0;
}

/**
 * Sorts rows by one comparison and keeps the given order between rows that
 * compare equal, so the default order of a table decides every tie.
 *
 * Args:
 *   rows: The rows in the default order of their table.
 *   direction: The direction of the sorted column.
 *   compare: Compares two rows for the sorted column in the direction `dir`.
 *
 * Returns:
 *   A sorted copy of the rows.
 */
export function sortRowsStable<Row>(
  rows: readonly Row[],
  direction: SortDirection,
  compare: (a: Row, b: Row, dir: 1 | -1) => number,
): readonly Row[] {
  if (rows.length <= 1) return rows;
  const dir: 1 | -1 = direction === "asc" ? 1 : -1;
  // `Array.prototype.sort` is stable: rows that compare equal keep their order.
  return [...rows].sort((a, b) => compare(a, b, dir));
}
