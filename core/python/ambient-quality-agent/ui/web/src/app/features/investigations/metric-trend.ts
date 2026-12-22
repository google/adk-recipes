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

import type { DatatipModel } from "../../design/datatip.directive";
import type { InvestigationListItem } from "../../lib/aqua-types";
import { count } from "../../lib/counters";
import { DAY_MS, dayKey } from "../../lib/day-buckets";
import { formatShare } from "../../lib/estimates";
import { formatUtcDay } from "../../lib/formatters";

/** The days of the line of a metric, the last one included. */
export const METRIC_TREND_DAYS = 14;

/** The share failed of one metric over the last days, as a small line. */
export interface MetricTrend {
  /** One share failed per UTC day, oldest first; null for a day on which no
   *  investigation evaluated the metric. */
  readonly values: readonly (number | null)[];
  /** The line as text: "Last 14 days: highest 18% on Dec 7, latest 12% on
   *  Dec 10". */
  readonly label: string;
  readonly datatip: DatatipModel;
}

/** The lines of the metrics of one investigation. */
export interface MetricTrends {
  /** The line of each metric that has one, by the name of the metric. */
  readonly byName: ReadonlyMap<string, MetricTrend>;
  /** The line of the built-in evaluation; null when it has none. */
  readonly builtIn: MetricTrend | null;
}

/**
 * Names the window of the investigations a line of 14 days reads.
 *
 * @param endDay - The last UTC day of the line, `YYYY-MM-DD`.
 * @returns The first instant of the first day and the last of the last day;
 *   null for a day that does not exist.
 */
export function buildMetricTrendWindow(
  endDay: string,
): { start: string; end: string } | null {
  const end = Date.parse(`${endDay}T00:00:00Z`);
  if (!Number.isFinite(end)) return null;
  const firstDay = dayKey(new Date(end - (METRIC_TREND_DAYS - 1) * DAY_MS));
  return {
    start: `${firstDay}T00:00:00.000Z`,
    // The last microsecond of the day: the bound of the server is inclusive.
    end: `${endDay}T23:59:59.999999Z`,
  };
}

interface Tally {
  failed: number;
  total: number;
}

function addOutcome(
  tally: Tally | undefined,
  outcome: { passed?: number; failed?: number; errored?: number },
): Tally {
  const failed = count(outcome.failed);
  const total = failed + count(outcome.passed) + count(outcome.errored);
  return {
    failed: (tally?.failed ?? 0) + failed,
    total: (tally?.total ?? 0) + total,
  };
}

/**
 * Builds the line of each metric over the 14 UTC days that end on a day.
 *
 * The rate of a day is the one of the metrics table: the failed evaluations
 * of the metric over all its evaluations, summed over the investigations
 * whose window ended on that day.
 *
 * @param investigations - The finished investigations of the 14 days.
 * @param endDay - The last UTC day of the line, `YYYY-MM-DD`.
 * @returns The lines. A metric with fewer than two measured days has none:
 *   one day is a dot, which says nothing a line would.
 */
export function buildMetricTrends(
  investigations: readonly InvestigationListItem[],
  endDay: string,
): MetricTrends {
  const end = Date.parse(`${endDay}T00:00:00Z`);
  if (!Number.isFinite(end)) return { byName: new Map(), builtIn: null };
  const days: string[] = [];
  for (let offset = METRIC_TREND_DAYS - 1; offset >= 0; offset--) {
    days.push(dayKey(new Date(end - offset * DAY_MS)) as string);
  }
  const shown = new Set(days);

  // Metric name -> day -> tally.
  const byMetric = new Map<string, Map<string, Tally>>();
  const builtIn = new Map<string, Tally>();
  for (const item of investigations) {
    const day = dayKey(item.window_end ?? item.finished_at ?? item.created_at);
    if (day === null || !shown.has(day)) continue;
    for (const [name, outcome] of Object.entries(
      item.summary?.metrics_by_name ?? {},
    )) {
      const perDay = byMetric.get(name) ?? new Map<string, Tally>();
      perDay.set(day, addOutcome(perDay.get(day), outcome));
      byMetric.set(name, perDay);
    }
    builtIn.set(
      day,
      addOutcome(builtIn.get(day), {
        passed: item.metrics_passed,
        failed: item.metrics_failed,
        errored: item.metrics_errored,
      }),
    );
  }

  const buildTrend = (
    perDay: ReadonlyMap<string, Tally>,
  ): MetricTrend | null => {
    const points = days.map((day) => {
      const tally = perDay.get(day);
      return {
        day,
        value: tally && tally.total > 0 ? tally.failed / tally.total : null,
      };
    });
    const measured = points.filter(
      (point): point is { day: string; value: number } => point.value !== null,
    );
    const latest = measured.at(-1);
    if (!latest || measured.length < 2) return null;
    const highest = measured.reduce((best, point) =>
      point.value > best.value ? point : best,
    );
    const describe = (point: { day: string; value: number }): string =>
      `${formatShare(point.value)} on ${formatUtcDay(point.day)}`;
    return {
      values: points.map((point) => point.value),
      label: `Last ${METRIC_TREND_DAYS} days: highest ${describe(highest)}, latest ${describe(latest)}`,
      datatip: {
        title: `Last ${METRIC_TREND_DAYS} days`,
        summary:
          "Share of the evaluations of the metric that failed on each UTC day, over the investigations whose window ended on that day. The line has its own scale, from zero to its highest day.",
        sections: [
          {
            layout: "metrics",
            rows: [
              { label: "Highest", value: describe(highest) },
              { label: "Latest", value: describe(latest) },
            ],
          },
        ],
      },
    };
  };

  const byName = new Map<string, MetricTrend>();
  for (const [name, perDay] of byMetric) {
    const trend = buildTrend(perDay);
    if (trend) byName.set(name, trend);
  }
  return { byName, builtIn: buildTrend(builtIn) };
}
