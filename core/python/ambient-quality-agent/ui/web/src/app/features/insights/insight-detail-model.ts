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

/** What the page of one insight shows, derived from its detail.
 *
 * Pure functions: the impact of the insight (two tiles and the line of the
 * bug report), the chart per day (one bar per UTC day) and "Evidence" (one
 * row per example trajectory) are built from the data alone, so each
 * state can be tested without a page.
 */

import type { BarBucket } from "../../design/bars-per-day-chart.component";
import type { ChartLegendItem, ReadoutFact } from "../../design/chart-types";
import type { DatatipModel } from "../../design/datatip.directive";
import type { KpiItem } from "../../design/kpi-strip.component";
import type {
  AgentDeployment,
  DailyTotals,
  InsightOccurrence,
  InsightView,
} from "../../lib/aqua-types";
import {
  buildDayBuckets,
  type ChartTick,
  resolveCountAxis,
  resolveShareAxis,
} from "../../lib/chart-buckets";
import {
  formatChangePoints,
  hasComparableBefore,
  type InsightUnit,
  isNewInsight,
  MIN_SHARE_CHANGE_POINTS,
  resolveInsightFirstDay,
  resolveInsightPeriodBasis,
  resolveInsightUnit,
  resolveInsightWindowBasis,
  resolveInsightWindows,
  resolveInsightWindowValue,
  resolveShareDifference,
} from "../../lib/comparison-windows";
import { countDaysBetween, dayKey } from "../../lib/day-buckets";
import {
  buildBucketDeploymentFields,
  formatDeploymentTableCell,
  groupDeploymentsByDay,
} from "../../lib/deployment-markers";
import {
  formatShare,
  listPickedFor,
  type PickedSignal,
} from "../../lib/estimates";
import {
  formatAquaNumber,
  formatDayRange,
  formatInRange,
  formatNounCount,
  formatUtcDay,
} from "../../lib/formatters";
import { compareNewestFirst } from "../../lib/utils";
import {
  buildChangeStatus,
  buildImpactTileDatatip,
  formatBeforeDaysNote,
  formatPeriodRange,
  IMPACT_31_DAYS,
  IMPACT_WORD,
} from "../../shared/insights-table-model";
import {
  buildDeploymentEffects,
  type DeploymentEffectRow,
} from "./deployment-effect";
import {
  extractChatContextId,
  isChatInvestigation,
  readExampleFinding,
} from "./insight-helpers";

/** UTC days of the chart per day, today included. */
const PER_DAY_CHART_DAYS = 31;

/** UTC days of the chart of an insight first seen within them: the plot of
 *  a young insight is then its own days, not one bar after weeks of none. */
const YOUNG_CHART_DAYS = 14;

const NOT_SEEN = "Not seen in the last 31 days.";
const NOT_SEEN_AUTOMATIC =
  "Not seen in automatic investigations in the last 31 days.";
const NO_FINDING_TEXT = "No finding text was kept for this trajectory.";

/** The chart per day: the bars, the axis and the texts around them. */
export interface PerDayChartModel {
  /** "Impact per day" for shares, "Trajectories per day" for counts. */
  readonly heading: string;
  readonly headingTip: DatatipModel;
  /** The sentence shown in place of the chart; null when bars are drawn. */
  readonly emptyText: string | null;
  readonly buckets: readonly BarBucket[];
  readonly ticks: readonly ChartTick[];
  readonly restReadout: readonly ReadoutFact[];
  readonly tableColumns: readonly string[];
  /** What each column of the table view holds, by its header. */
  readonly tableColumnTips: Readonly<Record<string, string>>;
  /** Two entries when a day of the chart has an agent deployment. */
  readonly legend: readonly ChartLegendItem[];
  /** The share of the insight before and after each deployment day of the
   *  chart, newest first; empty for a chart of counts and for one without a
   *  deployment. */
  readonly deploymentEffects: readonly DeploymentEffectRow[];
}

/** What each column of the table view of the chart per day holds. */
const PER_DAY_COLUMN_TIPS: Readonly<Record<string, string>> = {
  Impact:
    "Estimated share of all trajectories of the day that show this insight.",
  Estimated:
    "Estimated count of all trajectories of the day that show this insight, weighted from the sample.",
  "Seen in sample": "Evaluated trajectories of the day that show this insight.",
  "All trajectories":
    "Trajectories in the windows of the automatic investigations of the day, sampled or not.",
  "Evaluated trajectories":
    "Evaluated trajectories of the day that show this insight.",
  Deployments: "Revisions of the agent deployed on the day, with the UTC time.",
};

/**
 * Whether the page of an insight calls it "New": by the rule of the tables
 * of insights, not by the status the server keeps.
 *
 * @param insight - The insight.
 * @param totals - The days of the automatic investigations; null when the
 *   server sent none.
 * @returns True for an open insight first seen on or after the first day of
 *   "Now"; false without a comparison window.
 */
function isInsightNew(
  insight: InsightView,
  totals: DailyTotals | null | undefined,
): boolean {
  const windows = totals
    ? resolveInsightWindows(totals.days, totals.end_day)
    : null;
  if (!windows) return false;
  return isNewInsight(
    windows,
    resolveInsightFirstDay(insight),
    insight.status === "NEW" || insight.status === "RECURRING",
  );
}

/** The state of an insight, as every page and the bug report print it. */
export type InsightState =
  | "New"
  | "Recurring"
  | "Resolved"
  | "Dismissed"
  | "Merged";

/**
 * Resolves the state of an insight by the one rule of the list of insights:
 * the subtitle of its page and the bug report print this word.
 *
 * @param insight - The insight.
 * @param totals - The days of the automatic investigations; null when the
 *   server sent none.
 * @returns "Merged" or "Dismissed" for an insight out of the list,
 *   "Resolved" by the status of the server, "New" by `isInsightNew`, and
 *   "Recurring" for every other open insight, as its group in the list.
 */
export function resolveInsightState(
  insight: InsightView,
  totals: DailyTotals | null | undefined,
): InsightState {
  if (insight.merged_into_insight_id?.trim()) return "Merged";
  if (
    insight.dismissed_at?.trim() ||
    String(insight.status).toUpperCase() === "DISMISSED"
  ) {
    return "Dismissed";
  }
  if (insight.status === "RESOLVED") return "Resolved";
  return isInsightNew(insight, totals) ? "New" : "Recurring";
}

/**
 * Builds the chart per day: one bar per UTC day of the 31 days that end on
 * the day of the request, or of the last 14 days for an insight first seen
 * within them.
 *
 * @param insight - The insight with its per-day figures.
 * @param totals - The days of the automatic investigations and their
 *   denominators; null when the server sent none.
 * @param deployments - The observed deployments of the agent; the ones on a
 *   day of the chart are marked above that day.
 * @returns The chart. A share is a fraction of the day's trajectories; a
 *   day with a result and no estimate has no bar and says so. When the
 *   windows have no estimate every bar counts trajectories reviewed. At
 *   rest the line above the plot names the highest day and the days the
 *   insight was seen on; a resolved insight names its last day and the day
 *   it was resolved.
 */
export function buildPerDayChart(
  insight: InsightView,
  totals: DailyTotals | null | undefined,
  deployments: readonly AgentDeployment[] = [],
): PerDayChartModel {
  const windows = totals
    ? resolveInsightWindows(totals.days, totals.end_day)
    : null;
  const unit: InsightUnit = windows ? resolveInsightUnit(windows) : "share";
  const heading = unit === "share" ? "Impact per day" : "Trajectories per day";
  const headingTip: DatatipModel = {
    title: heading,
    summary:
      unit === "share"
        ? "Estimated share of all trajectories of each day that show this insight, weighted from the evaluated sample."
        : "Evaluated trajectories per day that show this insight.",
    sections: [
      {
        layout: "metrics",
        rows: [{ label: "One bar", value: "One UTC day" }],
      },
    ],
  };
  const valueColumns =
    unit === "share"
      ? ["Impact", "Estimated", "Seen in sample", "All trajectories"]
      : ["Evaluated trajectories"];
  const empty = (emptyText: string): PerDayChartModel => ({
    heading,
    headingTip,
    emptyText,
    buckets: [],
    ticks: [],
    restReadout: [],
    tableColumns: valueColumns,
    tableColumnTips: PER_DAY_COLUMN_TIPS,
    legend: [],
    deploymentEffects: [],
  });
  if (!totals || !windows) return empty(NOT_SEEN_AUTOMATIC);

  const points = new Map((insight.daily ?? []).map((p) => [p.day, p]));
  const now = new Date(`${totals.end_day}T12:00:00Z`);
  const youngDays = buildDayBuckets(totals.days, {
    span: YOUNG_CHART_DAYS,
    now,
  });
  const firstDay = resolveInsightFirstDay(insight);
  const isYoung =
    firstDay !== null && firstDay >= (youngDays[0]?.key ?? "9999-99-99");
  const days = isYoung
    ? youngDays
    : buildDayBuckets(totals.days, { span: PER_DAY_CHART_DAYS, now });
  const firstKey = days[0]?.key ?? "";
  const lastKey = days.at(-1)?.key ?? "";

  const deploysByDay = groupDeploymentsByDay(deployments, firstKey, lastKey);
  const hasDeployments = deploysByDay.size > 0;
  const tableColumns = hasDeployments
    ? [...valueColumns, "Deployments"]
    : valueColumns;

  const buckets = days.map((day): BarBucket => {
    const deployed = deploysByDay.get(day.key) ?? [];
    const base = {
      key: day.key,
      label: day.label,
      ...buildBucketDeploymentFields(deployed, false),
    };
    const withDeployCell = (cells: string[]): string[] =>
      hasDeployments
        ? [...cells, formatDeploymentTableCell(deployed, false)]
        : cells;
    const bucket = buildValueBucket(day);
    return { ...base, ...bucket, cells: withDeployCell(bucket.cells) };
  });

  /** The value of a day, its words and its table cells. */
  function buildValueBucket(
    day: (typeof days)[number],
  ): Pick<BarBucket, "value" | "description"> & { cells: string[] } {
    const total = day.row;
    if (!total || total.investigations <= 0) {
      const cells = unit === "share" ? ["—", "—", "—", "—"] : ["—"];
      return { value: null, description: "no investigation", cells };
    }
    const point = points.get(day.key);
    const reviewed = point?.trajectory_count ?? 0;
    if (unit === "reviewed") {
      return {
        value: reviewed,
        description: `${formatAquaNumber(reviewed)} evaluated`,
        cells: [formatAquaNumber(reviewed)],
      };
    }
    const scanned = total.trajectories_scanned;
    if (total.share_investigations <= 0 || scanned <= 0) {
      return {
        value: null,
        description: "no share that day",
        cells: [
          "—",
          "—",
          formatAquaNumber(reviewed),
          formatAquaNumber(scanned),
        ],
      };
    }
    const estimated = point?.estimated_trajectory_count ?? 0;
    const share = Math.min(1, estimated / scanned);
    const rounded = roundEstimate(estimated, reviewed);
    const description =
      estimated <= 0
        ? "not seen"
        : rounded === reviewed && reviewed > 0
          ? `${formatShare(share)} · ${formatAquaNumber(reviewed)} seen in sample of all ${formatNounCount(scanned, "trajectory")}`
          : reviewed > 0
            ? `${formatShare(share)} · estimated ${formatAquaNumber(rounded)} of all ${formatNounCount(scanned, "trajectory")} (${formatAquaNumber(reviewed)} seen in sample)`
            : `${formatShare(share)} · estimated ${formatAquaNumber(rounded)} of all ${formatNounCount(scanned, "trajectory")}`;
    return {
      value: share,
      description,
      cells: [
        formatShare(share),
        formatAquaNumber(rounded),
        formatAquaNumber(reviewed),
        formatAquaNumber(scanned),
      ],
    };
  }

  const max = Math.max(0, ...buckets.map((bucket) => bucket.value ?? 0));
  if (max <= 0) return empty(NOT_SEEN);

  const restReadout: ReadoutFact[] = [];
  if (insight.status === "RESOLVED") {
    const lastSeen = dayKey(insight.last_investigation_at);
    const resolved = dayKey(insight.resolved_at);
    if (lastSeen) {
      restReadout.push({ label: "Last seen", value: formatUtcDay(lastSeen) });
    }
    if (resolved) {
      restReadout.push({ label: "Resolved", value: formatUtcDay(resolved) });
    }
  } else {
    // What the bars alone do not say, and nothing the tiles above already
    // say: the highest day, and on how many days the insight was seen.
    const peak = buckets.reduce<BarBucket | null>(
      (best, bucket) =>
        (bucket.value ?? 0) > 0 && (bucket.value ?? 0) >= (best?.value ?? 0)
          ? bucket
          : best,
      null,
    );
    if (peak?.value != null) {
      const day = formatUtcDay(peak.key);
      restReadout.push({
        label: "Highest",
        value:
          unit === "share"
            ? `${formatShare(peak.value)} on ${day}`
            : `${formatAquaNumber(peak.value)} evaluated on ${day}`,
      });
    }
    // Counted over the days of the plot, so the line and the bars agree.
    const period = resolveInsightPeriodBasis(
      totals.days.filter((day) => day.day >= firstKey),
      unit,
      (insight.daily ?? []).filter((point) => point.day >= firstKey),
    );
    restReadout.push({
      label: "Days seen",
      value: `${formatAquaNumber(period.activeDays)} of ${formatNounCount(period.resultDays, "day")}`,
    });
  }

  return {
    heading,
    headingTip,
    emptyText: null,
    buckets,
    ticks: (unit === "share" ? resolveShareAxis(max) : resolveCountAxis(max))
      .ticks,
    restReadout,
    tableColumns,
    tableColumnTips: PER_DAY_COLUMN_TIPS,
    legend: hasDeployments
      ? [
          { label: unit === "share" ? "Impact" : "Evaluated", tone: "first" },
          { label: "Agent deployed", tone: "event" },
        ]
      : [],
    deploymentEffects:
      unit === "share" && hasDeployments
        ? buildDeploymentEffects(buckets, totals.days, insight.daily ?? [])
        : [],
  };
}

/** Why the impact of an insight has no share before to compare with. */
type NoBeforeReason = "firstSeenLater" | "noWindow" | "noEstimate" | "noValue";

/** The impact of one insight and the counts behind it. */
export interface InsightImpact {
  /** The share, as the cell of a table of insights prints it. */
  readonly share: string;
  /** The days the share is measured on, such as "Dec 4–6": for an insight
   *  first seen inside the window, from its first day. */
  readonly days: string;
  /** True when `days` is one day. */
  readonly isOneDay: boolean;
  /** Days since the latest result when it is older than the last three
   *  days; null otherwise. */
  readonly latestAgeDays: number | null;
  /** Trajectories with the insight on those days, estimated for all
   *  trajectories and rounded to a whole number: over `among` it can
   *  differ from `share` by a tenth of a percent. The reviewed count when
   *  the estimate rounds to zero. */
  readonly estimated: number;
  /** All trajectories of those days. */
  readonly among: number;
  /** Reviewed trajectories that show the insight on those days. */
  readonly reviewed: number;
  /** The share before, its days, the note of a partial window and the
   *  signed points between the two printed shares; or the reason there is
   *  none. */
  readonly before:
    | {
        readonly share: string;
        readonly days: string;
        readonly note: string | null;
        readonly points: number | null;
      }
    | NoBeforeReason;
  /** "Dec 6", or null when the insight carries no date. */
  readonly firstSeen: string | null;
  /** The whole period, with the denominator every insight shares: the row
   *  of the insight in a table over the period prints the same share. */
  readonly period: {
    /** The first and the last result day, "Nov 6 – Dec 6". */
    readonly range: string;
    readonly share: string;
    /** Rounded to a whole number; the reviewed count when it rounds to
     *  zero. */
    readonly estimated: number;
    readonly scanned: number;
    readonly reviewed: number;
  };
}

/** An estimate as a whole number. One that rounds to zero while
 *  trajectories were reviewed is that count: the page never says "about 0"
 *  or "0" of trajectories that were reviewed. */
function roundEstimate(estimated: number, reviewed: number): number {
  const rounded = Math.round(estimated);
  return rounded === 0 && reviewed > 0 ? reviewed : rounded;
}

/**
 * Resolves the impact of an insight by the rule of the tables of insights.
 *
 * @param insight - The insight with its per-day figures.
 * @param totals - The days of the automatic investigations; null when the
 *   server sent none.
 * @returns The impact in "Now" or "Latest"; null when the insight is
 *   resolved, when no scheduled investigation has a result in the days the
 *   server reports, or when the first number column of a table would not
 *   print a share for it.
 */
export function resolveInsightImpact(
  insight: InsightView,
  totals: DailyTotals | null | undefined,
): InsightImpact | null {
  if (insight.status === "RESOLVED") return null;
  const firstDay = resolveInsightFirstDay(insight);
  const firstSeen = firstDay ? formatUtcDay(firstDay) : null;
  const windows = totals
    ? resolveInsightWindows(totals.days, totals.end_day)
    : null;
  // Without a window a table counts trajectories for every row as soon as
  // one insight has no share, so one page must not show an impact either.
  if (!totals || !windows) return null;
  if (resolveInsightUnit(windows) !== "share") return null;
  const points = insight.daily ?? [];
  const { value } = resolveInsightWindowValue(
    windows.now,
    "share",
    points,
    firstDay,
  );
  const basis = resolveInsightWindowBasis(
    windows.now,
    "share",
    points,
    firstDay,
  );
  if (value === null || !basis) return null;

  const resolveBefore = (): InsightImpact["before"] => {
    if (!windows.before) return "noWindow";
    if (!hasComparableBefore(windows)) return "noEstimate";
    const before = resolveInsightWindowValue(
      windows.before,
      "share",
      points,
      firstDay,
    );
    if (before.value === null) {
      return firstDay !== null && firstDay > windows.before.endDay
        ? "firstSeenLater"
        : "noValue";
    }
    return {
      share: formatShare(before.value),
      days: windows.before.range,
      note: formatBeforeDaysNote(before.measuredDays),
      points: resolveShareDifference(value, before.value),
    };
  };
  const first = basis.livedDays[0] as string;
  const last = basis.livedDays.at(-1) as string;
  const period = resolveInsightPeriodBasis(totals.days, "share", points);
  return {
    share: formatShare(value),
    days: formatDayRange(first, last),
    isOneDay: first === last,
    latestAgeDays: windows.latest
      ? countDaysBetween(windows.now.startDay, totals.end_day)
      : null,
    estimated: roundEstimate(basis.estimated, basis.reviewed),
    among: basis.scanned,
    reviewed: basis.reviewed,
    before: resolveBefore(),
    firstSeen,
    period: {
      range: formatPeriodRange(totals, "share"),
      share: formatShare(period.share ?? 0),
      estimated: roundEstimate(period.estimated, period.reviewed),
      scanned: period.scanned,
      reviewed: period.reviewed,
    },
  };
}

/** "on Dec 6" for one day, "in Dec 4–6" for several. */
function formatInDays(impact: InsightImpact): string {
  return `${impact.isOneDay ? "on" : "in"} ${impact.days}`;
}

/** The change against the days before that has a direction; null for a
 *  stale latest day, without a share before, and for a steady share. */
function resolveImpactChange(impact: InsightImpact): number | null {
  if (impact.latestAgeDays !== null || typeof impact.before !== "object") {
    return null;
  }
  const { points } = impact.before;
  return points !== null && Math.abs(points) >= MIN_SHARE_CHANGE_POINTS
    ? points
    : null;
}

/**
 * The counts behind a share, in the words of the tiles and the bug report.
 *
 * @param estimated - Trajectories with the insight, estimated for all
 *   trajectories.
 * @param reviewed - Reviewed trajectories that show the insight.
 * @param among - All trajectories of the days.
 * @returns "0 of all N trajectories" when nothing was seen ("0 seen in
 *   sample" alone would omit the traffic of the days), the reviewed count
 *   alone when the estimate equals it, else the estimate with the reviewed
 *   count in parentheses.
 */
function describeShareCounts(
  estimated: number,
  reviewed: number,
  among: number,
): string {
  const all = `of all ${formatNounCount(among, "trajectory")}`;
  const seen = `${formatAquaNumber(reviewed)} seen in sample`;
  if (estimated === 0 && reviewed === 0) return `0 ${all}`;
  return estimated === reviewed
    ? `${seen} ${all}`
    : `estimated ${formatAquaNumber(estimated)} ${all} (${seen})`;
}

function describeImpactDetail(impact: InsightImpact): string {
  const counts = describeShareCounts(
    impact.estimated,
    impact.reviewed,
    impact.among,
  );
  const { before } = impact;
  const comparison =
    impact.latestAgeDays !== null
      ? `no evaluated trajectories for ${impact.latestAgeDays}d`
      : typeof before === "object"
        ? `vs ${before.share} ${formatInRange(before.days)}${before.note ? ` (${before.note})` : ""}`
        : before === "firstSeenLater"
          ? `first seen ${impact.firstSeen}`
          : before === "noWindow"
            ? "no earlier days to compare with yet"
            : before === "noEstimate"
              ? "earlier investigations have no impact to compare with"
              : null;
  return comparison ? `${counts} · ${comparison}` : counts;
}

/** The trajectories behind the share of the whole period and its days, in
 *  the words of the first tile. */
function describePeriodDetail(impact: InsightImpact): string {
  const { period } = impact;
  const counts = describeShareCounts(
    period.estimated,
    period.reviewed,
    period.scanned,
  );
  return `${counts} · ${period.range}`;
}

/**
 * Builds the two tiles of the strip above "Diagnosis".
 *
 * @param impact - The impact of the insight.
 * @returns "Impact" with its days in the label: the share, the direction of
 *   its change when it has one, and the trajectories behind it with what
 *   it is compared with; and "Impact (last 31 days)": the share of the
 *   whole period with the trajectories behind it, left out when the period
 *   has no day with evaluated trajectories beside the days of "Impact".
 */
export function buildImpactTiles(impact: InsightImpact): KpiItem[] {
  const days =
    impact.latestAgeDays !== null ? `latest, ${impact.days}` : impact.days;
  const change = resolveImpactChange(impact);
  const status = change === null ? null : buildChangeStatus(change);
  const impactTile: KpiItem = {
    id: "impact",
    label: `${IMPACT_WORD} (${days})`,
    value: impact.share,
    ...(status ? { status } : {}),
    detail: describeImpactDetail(impact),
    tip: buildImpactTileDatatip(days),
  };
  // A period whose days with evaluated trajectories are the days of the
  // first tile has its numbers: a second tile would say each of them again.
  if (impact.period.range === impact.days) return [impactTile];
  return [
    impactTile,
    {
      id: "last-31-days",
      label: IMPACT_31_DAYS,
      value: impact.period.share,
      detail: describePeriodDetail(impact),
      tip: buildImpactTileDatatip(impact.period.range),
    },
  ];
}

/**
 * The count of trajectories of an insight over its lifetime, as the header
 * line of its page says it without a strip.
 *
 * @param insight - The insight.
 * @returns "914 trajectories seen in sample", with ", estimated 1,121 across
 *   all trajectories" when the estimate adds a number.
 */
export function formatLifetimeCounts(insight: InsightView): string {
  const seen = `${formatNounCount(insight.trajectory_count, "trajectory")} seen in sample`;
  // The rounded estimate is compared: it is the number that is printed.
  const estimated =
    insight.estimated_trajectory_count == null
      ? null
      : Math.round(insight.estimated_trajectory_count);
  return estimated === null || estimated === insight.trajectory_count
    ? seen
    : `${seen}, estimated ${formatAquaNumber(estimated)} across all trajectories`;
}

/**
 * The line of the bug report that says how much an insight matters.
 *
 * @param insight - The insight with its per-day figures.
 * @param totals - The days of the automatic investigations; null when the
 *   server sent none.
 * @returns "**Impact:** …" from the numbers of the two tiles: the share of
 *   the days with its change and its counts, then the whole period. Or
 *   "**Trajectories:** …" with the lifetime counts for an insight without
 *   an impact.
 */
export function formatImpactReportLine(
  insight: InsightView,
  totals: DailyTotals | null | undefined,
): string {
  const impact = resolveInsightImpact(insight, totals);
  if (!impact) return `**Trajectories:** ${formatLifetimeCounts(insight)}`;
  const counts = describeShareCounts(
    impact.estimated,
    impact.reviewed,
    impact.among,
  );
  const latest = impact.latestAgeDays !== null;
  const days = latest
    ? `on ${impact.days}, the latest day with evaluated trajectories`
    : formatInDays(impact);
  const change = resolveImpactChange(impact);
  const signed =
    change === null
      ? ""
      : `${change > 0 ? "+" : "−"}${formatChangePoints(Math.abs(change))} `;
  const comparison =
    !latest && typeof impact.before === "object"
      ? ` (${signed}vs ${impact.before.share} ${formatInRange(impact.before.days)}${impact.before.note ? `, ${impact.before.note}` : ""})`
      : "";
  const { period } = impact;
  const periodCounts = `${describeShareCounts(
    period.estimated,
    period.reviewed,
    period.scanned,
  )} ${formatInRange(period.range)}`;
  // A period with nothing seen prints no share after its counts.
  const wholePeriod =
    period.estimated === 0 && period.reviewed === 0
      ? periodCounts
      : `${periodCounts}, ${period.share}`;
  return `**Impact:** ${impact.share} of all trajectories ${days}${comparison}: ${counts}; ${wholePeriod}`;
}

/** One example trajectory of the insight. */
export interface EvidenceRow {
  /** Key identifying the investigation or source this row belongs to. */
  readonly groupKey: string;
  /** The trajectory id; null for a finding that names no trajectory. */
  readonly trajectoryId: string | null;
  /** The investigation the trajectory can be opened in; null when the
   *  finding was recorded in chat or names no investigation. */
  readonly investigationId: string | null;
  /** When the occurrence was recorded; null when the record has no time. */
  readonly createdAt: string | null;
  /** The chat that recorded the occurrence, when its id names one. */
  readonly chatContextId: string | null;
  /** True for an occurrence recorded in chat. */
  readonly recordedInChat: boolean;
  /** What the agent did; a fixed sentence when no finding text was kept. */
  readonly actual: string;
  /** False when `actual` is that sentence. */
  readonly hasFindingText: boolean;
  readonly expected: string;
  /** Risk signals that raised this trajectory's sampling weight, strongest
   *  first; empty when picked at the base weight. */
  readonly signals: readonly PickedSignal[];
}

/** One investigation's slice of example trajectories in the Evidence list. */
export interface EvidenceGroup {
  readonly key: string;
  readonly investigationId: string | null;
  readonly createdAt: string | null;
  readonly chatContextId: string | null;
  readonly recordedInChat: boolean;
  /** Visible rows of this group, in occurrence order. */
  readonly rows: readonly EvidenceRow[];
  /** Total text-evidence rows belonging to this group across the loaded list. */
  readonly totalCount: number;
}

function resolveEvidenceGroupKey(row: {
  readonly investigationId: string | null;
  readonly recordedInChat: boolean;
  readonly chatContextId: string | null;
  readonly createdAt: string | null;
}): string {
  if (row.investigationId) return `inv:${row.investigationId}`;
  if (row.recordedInChat) return `chat:${row.chatContextId ?? "unattributed"}`;
  return `day:${row.createdAt?.slice(0, 10) ?? "undated"}`;
}

/**
 * Groups visible evidence rows by investigation (or chat / UTC day), preserving
 * newest-first order and attaching each group's total loaded count so a group
 * truncated by the initial fold says how many examples it holds.
 *
 * @param shown - The rows currently visible.
 * @param all - The full list of rows `shown` was sliced from.
 * @returns Groups in order of first appearance.
 */
export function groupEvidenceRows(
  shown: readonly EvidenceRow[],
  all: readonly EvidenceRow[] = shown,
): EvidenceGroup[] {
  const totals = new Map<string, number>();
  for (const row of all) {
    totals.set(row.groupKey, (totals.get(row.groupKey) ?? 0) + 1);
  }
  const groups: EvidenceGroup[] = [];
  const byKey = new Map<
    string,
    { group: EvidenceGroup; rows: EvidenceRow[] }
  >();
  for (const row of shown) {
    const existing = byKey.get(row.groupKey);
    if (existing) {
      existing.rows.push(row);
      continue;
    }
    const rows = [row];
    const group: EvidenceGroup = {
      key: row.groupKey,
      investigationId: row.investigationId,
      createdAt: row.createdAt,
      chatContextId: row.chatContextId,
      recordedInChat: row.recordedInChat,
      rows,
      totalCount: totals.get(row.groupKey) ?? rows.length,
    };
    byKey.set(row.groupKey, { group, rows });
    groups.push(group);
  }
  return groups;
}

function readExampleTrajectoryId(example: Record<string, unknown>): string {
  const read = (value: unknown): string =>
    typeof value === "string" ? value.trim() : "";
  const finding = example["finding"];
  return (
    read(example["trajectory_id"]) ||
    (finding && typeof finding === "object"
      ? read((finding as Record<string, unknown>)["trajectory_id"])
      : "")
  );
}

/**
 * Builds the rows of "Evidence": per occurrence, newest first, one row per
 * trajectory of its examples with that trajectory's first finding, then
 * one row per evidence trajectory that has no example.
 *
 * @param occurrences - The loaded occurrences of the insight.
 * @returns The rows.
 */
export function buildEvidenceRows(
  occurrences: readonly InsightOccurrence[],
): EvidenceRow[] {
  const rows: EvidenceRow[] = [];
  const newestFirst = [...occurrences].sort((a, b) =>
    compareNewestFirst(a.created_at, b.created_at),
  );
  for (const occurrence of newestFirst) {
    const sourceId = occurrence.investigation_id?.trim() || null;
    const recordedInChat = sourceId !== null && isChatInvestigation(sourceId);
    const baseMeta = {
      investigationId: recordedInChat ? null : sourceId,
      createdAt: occurrence.created_at,
      chatContextId:
        recordedInChat && sourceId ? extractChatContextId(sourceId) : null,
      recordedInChat,
    };
    const base = {
      ...baseMeta,
      groupKey: resolveEvidenceGroupKey(baseMeta),
    };
    const resolveSignals = (id: string | null): readonly PickedSignal[] =>
      id === null ? [] : listPickedFor(occurrence.sampling_signals?.[id]);

    const listed = new Set<string>();
    for (const example of occurrence.examples ?? []) {
      const id = readExampleTrajectoryId(example) || null;
      if (id !== null) {
        if (listed.has(id)) continue;
        listed.add(id);
      }
      const finding = readExampleFinding(example);
      const signals = resolveSignals(id);
      rows.push({
        ...base,
        trajectoryId: id,
        actual: finding.actual || NO_FINDING_TEXT,
        hasFindingText: Boolean(finding.actual),
        expected: finding.expected,
        signals,
      });
    }
    for (const id of occurrence.evidence_trajectory_ids ?? []) {
      if (typeof id !== "string" || !id || listed.has(id)) continue;
      listed.add(id);
      const signals = resolveSignals(id);
      rows.push({
        ...base,
        trajectoryId: id,
        actual: NO_FINDING_TEXT,
        hasFindingText: false,
        expected: "",
        signals,
      });
    }
  }
  return rows;
}
