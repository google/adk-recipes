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

import type { AgentDeployment, DailyShareTotal } from "../../lib/aqua-types";
import {
  type InsightDayPoint,
  resolveShareDifference,
} from "../../lib/comparison-windows";
import { formatDeploymentTableCell } from "../../lib/deployment-markers";
import { formatShare } from "../../lib/estimates";
import {
  formatDayRange,
  formatInRange,
  formatNounCount,
  formatUtcDay,
} from "../../lib/formatters";
import type { StatusDisplay } from "../../lib/status-display";
import { buildChangeStatus } from "../../shared/insights-table-model";

/** The share of an insight over the days on one side of a deployment. */
export interface DeploymentSide {
  /** The share of all trajectories; null when no day has an estimate. */
  readonly share: number | null;
  /** The share as text, or a dash. */
  readonly text: string;
  /** The days of the side, "Dec 1–3"; null for a side without days. */
  readonly range: string | null;
  /** How many of the days have an estimate: "2 days with evaluated
   *  trajectories" or "no evaluated trajectories"; null for a side without
   *  days. */
  readonly measured: string | null;
}

/** One day of the chart with a deployment, and the insight around it. */
export interface DeploymentEffectRow {
  /** The UTC day of the deployment, `YYYY-MM-DD`. */
  readonly day: string;
  readonly dayLabel: string;
  /** The revisions of the day with their times, newest first. */
  readonly deployments: string;
  readonly before: DeploymentSide;
  readonly after: DeploymentSide;
  /** The signed points from before to after; null when a side has no
   *  share. */
  readonly points: number | null;
  /** The change with its direction; null without one. */
  readonly status: StatusDisplay | null;
  /** The change in words: the points, "Steady", or a dash. */
  readonly changeText: string;
}

/** A day of the chart per day: its key and the deployments on it. */
export interface DeploymentChartDay {
  readonly key: string;
  readonly deployments?: readonly AgentDeployment[];
}

const ABSENT = "—";

/**
 * Compares the share of an insight before and after each day of the chart
 * that has a deployment.
 *
 * A side is the days between two deployments: before, the days after the
 * deployment day before it (or from the start of the chart); after, the
 * days up to the next deployment day (or to the end of the chart). The day
 * of a deployment belongs to neither side: its trajectories ran on both
 * revisions. The share of a side is the estimated trajectories with the
 * insight over all trajectories of its days that have an estimate.
 *
 * @param chartDays - The days of the chart, oldest first.
 * @param totals - The totals of the result days.
 * @param points - What the insight counted on each day it was seen.
 * @returns One row per deployment day, newest first; empty for a chart
 *   without a deployment.
 */
export function buildDeploymentEffects(
  chartDays: readonly DeploymentChartDay[],
  totals: readonly DailyShareTotal[],
  points: readonly InsightDayPoint[],
): DeploymentEffectRow[] {
  const totalByDay = new Map(totals.map((total) => [total.day, total]));
  const pointByDay = new Map(points.map((point) => [point.day, point]));
  const deployDays = chartDays
    .map((day, index) => ({ day, index }))
    .filter(({ day }) => (day.deployments?.length ?? 0) > 0);

  const measureSide = (from: number, to: number): DeploymentSide => {
    const days = chartDays.slice(from, to);
    const first = days[0];
    const last = days.at(-1);
    if (!first || !last) {
      return { share: null, text: ABSENT, range: null, measured: null };
    }
    let estimated = 0;
    let scanned = 0;
    let measured = 0;
    for (const day of days) {
      const total = totalByDay.get(day.key);
      if (
        !total ||
        total.share_investigations <= 0 ||
        total.trajectories_scanned <= 0
      ) {
        continue;
      }
      measured += 1;
      scanned += total.trajectories_scanned;
      estimated += pointByDay.get(day.key)?.estimated_trajectory_count ?? 0;
    }
    const range = formatDayRange(first.key, last.key);
    if (measured === 0) {
      return {
        share: null,
        text: ABSENT,
        range,
        measured: "no evaluated trajectories",
      };
    }
    const share = Math.min(1, estimated / scanned);
    return {
      share,
      text: formatShare(share),
      range,
      measured: `${formatNounCount(measured, "day")} with evaluated trajectories`,
    };
  };

  return deployDays
    .map(({ day, index }, position): DeploymentEffectRow => {
      const previous = deployDays[position - 1];
      const next = deployDays[position + 1];
      const before = measureSide(previous ? previous.index + 1 : 0, index);
      const after = measureSide(
        index + 1,
        next ? next.index : chartDays.length,
      );
      const points = resolveShareDifference(after.share, before.share);
      const status =
        points === null || before.share === null
          ? null
          : buildChangeStatus(
              points,
              `Was ${formatShare(before.share)} ${formatInRange(
                formatDayRange(
                  chartDays[previous ? previous.index + 1 : 0]?.key ?? day.key,
                  chartDays[index - 1]?.key ?? day.key,
                ),
              )}`,
            );
      return {
        day: day.key,
        dayLabel: formatUtcDay(day.key),
        deployments: formatDeploymentTableCell(day.deployments ?? [], false),
        before,
        after,
        points,
        status,
        changeText: status ? status.label : points === null ? ABSENT : "Steady",
      };
    })
    .reverse();
}
