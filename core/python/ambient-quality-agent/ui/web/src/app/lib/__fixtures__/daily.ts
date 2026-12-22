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

import type { DailyTotals, InsightDay } from "../aqua-types";

/**
 * Builds what one UTC day saw of an insight, for a unit test.
 *
 * @param day - The UTC day, as `YYYY-MM-DD`.
 * @param reviewed - The reviewed trajectories that show the insight.
 * @param estimated - The same, estimated for all trajectories; null without
 *   an estimate.
 * @returns The day, seen by one investigation.
 */
export function buildInsightDay(
  day: string,
  reviewed: number,
  estimated: number | null,
): InsightDay {
  return {
    day,
    trajectory_count: reviewed,
    estimated_trajectory_count: estimated,
    investigations: 1,
  };
}

/**
 * Builds the `daily_totals` of a list of insights, for a unit test: the
 * automatic investigations of the days from Nov 5, 2026.
 *
 * @param days - Each day with a counted investigation: its UTC day and the
 *   number of its investigations that estimate a share. Each has one
 *   investigation and 1,000 trajectories.
 * @param endDay - The UTC day of the request: "today" for the comparison
 *   windows.
 * @returns The totals.
 */
export function buildDailyTotals(
  days: readonly (readonly [day: string, shareInvestigations: number])[],
  endDay = "2026-12-05",
): DailyTotals {
  return {
    start_day: "2026-11-05",
    end_day: endDay,
    trigger: "ambient",
    days: days.map(([day, share]) => ({
      day,
      investigations: 1,
      share_investigations: share,
      trajectories_scanned: 1000,
    })),
  };
}
