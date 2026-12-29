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

/** The rows and columns of a table of insights.
 *
 * The table measures the last three days ("Now") against the 14 days before
 * them, or the whole period of 31 days. The windows are resolved once from
 * the days the server reports (`comparison-windows.ts`), and every number of
 * the table is derived here from them, so the header, the cells, the "New"
 * mark and the order of the rows cannot disagree.
 */

import type {
  DatatipBadge,
  DatatipModel,
  DatatipRow,
  DatatipSection,
  DatatipTone,
} from "../design/datatip.directive";
import { stripMarkdownForSummary } from "../lib/aqa-markdown";
import type {
  DailyShareTotal,
  DailyTotals,
  InsightView,
  InvestigationListItem,
} from "../lib/aqua-types";
import {
  type ComparisonWindow,
  type ComparisonWindows,
  compareInsightRows,
  formatChangePoints,
  hasComparableBefore,
  type InsightDayPoint,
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
} from "../lib/comparison-windows";
import { countDaysBetween, DAY_MS, dayKey } from "../lib/day-buckets";
import { formatShare, WEIGHTING_HELP } from "../lib/estimates";
import {
  formatAquaNumber,
  formatDayRange,
  formatInRange,
  formatUtcDay,
} from "../lib/formatters";
import { resolveSubAgent } from "../lib/insight-agent";
import {
  DIAGNOSIS_READ_ONLY_SENTENCE,
  DIAGNOSIS_SENTENCE,
} from "../lib/insight-helpers";
import { ABSENT } from "../lib/investigation-summary";
import type { StatusDisplay } from "../lib/status-display";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../lib/table-sort";

/** Fewest reviewed trajectories with an insight for which a share stands
 *  without a note. With n such trajectories the relative error of the share is at
 *  least about 1/√n, a third at n = 10, and no interval can be printed
 *  because the sampling weights are not served: below this number the cell
 *  says how many trajectories it rests on. */
export const FEW_REVIEWED_LIMIT = 10;

const SEVERAL_INSIGHTS_SENTENCE =
  "One trajectory can show several insights, so the percentages do not add up to the share of trajectories that failed.";

/** What Impact is, in one sentence: the header of a table, the tile of an
 *  insight and the cards of the Overview say it with the same words. The
 *  figures come from the automatic investigations (`dailyTrigger: "ambient"`). */
export const IMPACT_SENTENCE =
  "Estimated share of all trajectories that show an insight in these days, weighted from the evaluated sample of automatic investigations.";

/** Impact without days: a table of every investigation of an agent. */
const IMPACT_ALL_TIME_SENTENCE =
  "Estimated share of all trajectories that show an insight, weighted from the evaluated sample.";

/** Impact inside one investigation: the base is its window. */
const IMPACT_IN_INVESTIGATION_SENTENCE =
  "Estimated share of the trajectories in the window of this investigation that show an insight, weighted from the evaluated sample.";

/** Summary sentence explaining what an insight represents. */
const INSIGHTS_SUMMARY =
  "An insight is a group of findings that show the same failure of the agent, so you can fix the defect once.";

/** Structured hover datatip explaining what Insights represent and how statuses work. */
export const INSIGHTS_DATATIP: DatatipModel = {
  title: "Insights",
  summary: INSIGHTS_SUMMARY,
  sections: [
    {
      layout: "definitions",
      rows: [
        {
          label: "New and recurring",
          value:
            'New insights were first seen inside the days of "Now" and have no days before to compare with yet. Recurring insights were first seen before those days, and investigations still see them.',
        },
        {
          label: "Resolved",
          value:
            "AQuA resolves an insight that no investigation saw for a number of days (set in Configuration). Resolved insights are in the Resolved panel.",
        },
        {
          label: "Diagnosed",
          value:
            "Diagnosed insights have a recorded diagnosis. The others record what failed, not why.",
        },
        {
          label: "Occurrences and counts",
          value:
            "An occurrence is one investigation that saw the insight. One trajectory can show several insights, so counts are not added across insights. Hover any row or impact value for its counts.",
        },
      ],
    },
  ],
};

/**
 * Builds the structured datatip explaining Impact for a single insight's KPI tile.
 *
 * @param days - Active window label (e.g. "Dec 6–8" or "latest, Dec 1").
 * @returns Structured datatip card for the Impact tile label.
 */
export function buildImpactTileDatatip(days: string): DatatipModel {
  return {
    title: "Impact",
    value: days,
    summary: `${IMPACT_SENTENCE} The line under the share gives the estimated count of those trajectories.`,
    sections: [
      {
        layout: "definitions",
        rows: [
          {
            label: "Weighted sampling",
            value: WEIGHTING_HELP,
          },
          {
            label: "Overlapping insights",
            value: SEVERAL_INSIGHTS_SENTENCE,
          },
          {
            label: "New insights",
            value:
              "An insight first seen inside these days is measured from its first day.",
          },
        ],
      },
    ],
  };
}

/**
 * Builds the structured hover datatip for an age-group heading
 * ("New since …" or "Recurring").
 *
 * @param key - "new" or "recurring".
 * @param windows - The resolved comparison windows, or null without daily totals.
 * @returns Structured datatip card for the group heading.
 */
export function buildInsightGroupDatatip(
  key: "new" | "recurring",
  windows: ComparisonWindows<DailyShareTotal> | null,
): DatatipModel {
  if (key === "new") {
    const since = windows ? formatUtcDay(windows.now.startDay) : null;
    return {
      title: since ? `New since ${since}` : "New insights",
      ...(windows ? { value: windows.now.range } : {}),
      summary: windows
        ? `Insights first seen inside ${windows.now.range}. ${NO_DAYS_BEFORE_SENTENCE}`
        : `Insights first seen recently. ${NO_DAYS_BEFORE_SENTENCE}`,
    };
  }
  const since = windows ? formatUtcDay(windows.now.startDay) : null;
  if (windows && since) {
    return {
      title: "Recurring insights",
      summary: windows.before
        ? `Insights first seen before ${since} that investigations still see. The impact arrows compare ${windows.now.word.toLowerCase()} (${windows.now.range}) with before (${windows.before.range}).`
        : `Insights first seen before ${since} that investigations still see.`,
    };
  }
  return {
    title: "Recurring insights",
    summary:
      "Insights that earlier investigations saw and that investigations still see.",
  };
}

/** The days a table of insights measures: the last three days ("Now"), or
 *  every result day of the 31 days the server reports. */
export type InsightTablePeriod = "now" | "31d";

/** The notice of a table that counts trajectories reviewed. */
export const REVIEWED_UNIT_NOTICE =
  "Investigations of this agent evaluate a selected set of trajectories, so the impact cannot be estimated. The table counts evaluated trajectories.";

const NO_RESULT_NOTICE =
  "No automatic investigation has evaluated trajectories in the last 31 days.";

const NO_BEFORE_NOTICE =
  "No earlier days with evaluated trajectories to compare with yet.";
const NO_BEFORE_ESTIMATE_NOTICE =
  "The earlier investigations evaluated a selected set of trajectories, so they have no impact to compare with.";

/** What a new insight lacks: the days of "Before" are older than it. */
export const NO_DAYS_BEFORE_SENTENCE = "No days before to compare with yet.";

/** The name of the share of all trajectories that show an insight. */
export const IMPACT_WORD = "Impact";

/** The name of that share over the whole period: the header card of a table
 *  and the second tile of the page of an insight. */
export const IMPACT_31_DAYS = "Impact (last 31 days)";

/** The badge of a row in the table of one investigation that saw the
 *  insight first. It is not the state "New", which follows the days of "Now". */
export const NEW_IN_INVESTIGATION_WORD = "First seen here";

/** What that badge says in its hover card. */
export const NEW_IN_INVESTIGATION = "First seen in this investigation.";

/** One number cell: its text, or a status in its place. */
export interface InsightCell {
  /** A share from 0 to 1, a count, or signed points of change, by the
   *  column; null when the insight has no value there. */
  readonly value: number | null;
  readonly text: string;
  /** A change with a direction: the cell draws it in place of the text. */
  readonly status?: StatusDisplay;
}

/** The two header lines of a number column. */
export interface InsightColumnHeader {
  /** "Impact", "Change", "Now", "Latest", "All time" or "Last 31 days". */
  readonly word: string;
  /** The days of the column, "vs" in front of the days a change is taken
   *  against; null when a column of counts has no window. */
  readonly range: string | null;
  /** "evaluated" in a table of counts: the unit stands beside the days. */
  readonly unit: string | null;
}

export interface InsightTableRow {
  readonly insight: InsightView;
  readonly id: string;
  /** The label as markdown: `refined_label`, else `label`. */
  readonly label: string;
  readonly plainLabel: string;
  /** The sub-agent the insight belongs to, or the observed agent's name. */
  readonly agent: string;
  /** "Dec 2", or null when the insight carries no date. */
  readonly firstSeen: string | null;
  /** "Dec 7", or null when the insight carries no last-seen date. */
  readonly lastSeen: string | null;
  /** Compact duration since first seen ("Today", "2d", "31d"), or null. */
  readonly age: string | null;
  /** Whole UTC days since first seen (`0` for Today), or null when unknown. */
  readonly ageDays: number | null;
  /** Epoch milliseconds of `first_seen_at` / `created_at` for Age tiebreaking. */
  readonly firstSeenMs: number | null;
  /** Structured hover datatip for the Age column. */
  readonly ageDatatip: DatatipModel | null;
  /** Structured hover datatip for the Insight column. */
  readonly insightDatatip: DatatipModel;
  /** Structured hover datatip for the Impact cell. */
  readonly impactDatatip: DatatipModel | null;
  /** Structured hover datatip for the secondary column ("Now" in 31-day mode). */
  readonly secondaryDatatip: DatatipModel | null;
  readonly diagnosed: boolean;
  /** Open, and first seen inside "Now". */
  readonly isNew: boolean;
  /** The last 14 days of the insight as a small line; null in a table of one
   *  investigation and when fewer than two of the days have a result. */
  readonly trend: InsightTrend | null;
  /** The first number column: the value the rows are sorted by. */
  readonly primary: InsightCell;
  /** The second number column; null when the table has none. */
  readonly secondary: InsightCell | null;
}

/** The values of an insight over the last days, for the line in its row. */
export interface InsightTrend {
  /** One value per UTC day, oldest first: the share of all trajectories, or
   *  the reviewed trajectories in a table of counts; null for a day without
   *  a result. */
  readonly values: readonly (number | null)[];
  /** The line as text: "Last 14 days: highest 4.5% on Dec 7, latest 4.3% on
   *  Dec 10". */
  readonly label: string;
  readonly datatip: DatatipModel;
}

/** What a table of insights measures: the days the server reports, or one
 *  investigation. */
export type InsightTableScope = "days" | "investigation";

export interface InsightsTableModel {
  /** What the numbers and the "New" mark of the rows are taken from. */
  readonly scope: InsightTableScope;
  /** The windows of the insight figures; null when no scheduled
   *  investigation has a result in the days the server reports, and the
   *  table then has one column over the insight's lifetime. */
  readonly windows: ComparisonWindows<DailyShareTotal> | null;
  /** What the first number column counts. */
  readonly unit: InsightUnit;
  /** The days the first number column measures. */
  readonly period: InsightTablePeriod;
  readonly primaryHeader: InsightColumnHeader;
  /** "Change" beside the impact now, or "Now" beside the impact of the
   *  period; null when the table has one number column. */
  readonly secondaryHeader: InsightColumnHeader | null;
  /** Sentences that stand above the table. */
  readonly notices: readonly string[];
  /** True when the table has the Sub-agent column, which names the agent
   *  of each row. */
  readonly namesAgents: boolean;
  /** The rows, sorted by the first number column. */
  readonly rows: readonly InsightTableRow[];
}

/**
 * Whether the rows of a list of insights name their agent: every row does
 * when at least one insight of the list belongs to a sub-agent, and no row
 * does otherwise, where the name would be the observed agent on every row.
 *
 * @param insights - The whole loaded list, before any search, filter or cut,
 *   so the answer does not change while the reader narrows the list.
 * @returns True when the rows name their agent.
 */
export function shouldNameAgents(
  insights: readonly Pick<InsightView, "agent_id" | "observed_agent_key">[],
): boolean {
  return insights.some((insight) => resolveSubAgent(insight) !== undefined);
}

/**
 * The agent a row names: the sub-agent of the insight, or the observed
 * agent for an insight that belongs to none.
 *
 * @param insight - The insight of the row.
 * @param agentName - The observed agent's name as the app shows it; empty
 *   when it is not known.
 * @returns The name.
 */
export function resolveRowAgent(
  insight: Pick<InsightView, "agent_id" | "observed_agent_key">,
  agentName: string,
): string {
  return resolveSubAgent(insight) ?? (agentName || insight.observed_agent_key);
}

/** Most sub-agents Insights offers "Group by" for; above it the page
 *  offers a select that filters to one sub-agent, and does not group by
 *  sub-agent. */
export const SUB_AGENT_GROUP_LIMIT = 8;

/** What the cells of the column "Sub-agent" hold: `resolveRowAgent`. */
export const SUB_AGENT_COLUMN_SENTENCE =
  "The sub-agent the insight belongs to, or the observed agent for an insight that belongs to none.";

function isOpen(insight: InsightView): boolean {
  return insight.status === "NEW" || insight.status === "RECURRING";
}

function formatCellValue(value: number | null, unit: InsightUnit): string {
  if (value === null || !Number.isFinite(value)) return ABSENT;
  return unit === "share" ? formatShare(value) : formatAquaNumber(value);
}

/** Most result days of "Before" for which its cell says how many days it
 *  covers. A "Before" no longer than "Now" is not a baseline, and the reader
 *  must know; from 4 days on the first-seen date of the row says enough. */
const BEFORE_SUB_LINE_MAX_DAYS = 3;

/**
 * The note of a "Before" value that an insight lived through only in part.
 * The hover card of a change prints it, and the page of an insight prints
 * it after the value.
 *
 * @param measuredDays - The result days of "Before" the value covers; null
 *   when it covers the whole window.
 * @returns "1 day", "3 days"; null for the whole window and from 4 days on.
 */
export function formatBeforeDaysNote(
  measuredDays: number | null,
): string | null {
  return formatDaysNote(measuredDays, BEFORE_SUB_LINE_MAX_DAYS);
}

/**
 * The note of a "Now" value of an insight first seen inside that window.
 *
 * @param measuredDays - The result days of "Now" the value covers; null
 *   when it covers the whole window.
 * @returns "1 day", "2 days"; null for the whole window.
 */
function formatNowDaysNote(measuredDays: number | null): string | null {
  return formatDaysNote(measuredDays, null);
}

function formatDaysNote(
  measuredDays: number | null,
  maxDays: number | null,
): string | null {
  if (measuredDays === null) return null;
  if (maxDays !== null && measuredDays > maxDays) return null;
  return `${measuredDays} ${measuredDays === 1 ? "day" : "days"}`;
}

/** The value of one insight in a window, with the counts behind it. */
interface WindowFigures {
  readonly value: number | null;
  readonly measuredDays: number | null;
  readonly estimated: number;
  readonly reviewed: number;
  readonly scanned: number;
}

function resolveWindowFigures(
  window: ComparisonWindow<DailyShareTotal>,
  unit: InsightUnit,
  insight: InsightView,
  firstDay: string | null,
): WindowFigures {
  const points = insight.daily ?? [];
  const { value, measuredDays } = resolveInsightWindowValue(
    window,
    unit,
    points,
    firstDay,
  );
  const basis = resolveInsightWindowBasis(window, unit, points, firstDay);
  return {
    value,
    measuredDays,
    estimated: basis?.estimated ?? 0,
    reviewed: basis?.reviewed ?? 0,
    scanned: basis?.scanned ?? 0,
  };
}

/** The cell of a value in "Now": a share or a count. */
function buildNowCell(figures: WindowFigures, unit: InsightUnit): InsightCell {
  return {
    value: figures.value,
    text: formatCellValue(figures.value, unit),
  };
}

const NO_CHANGE: InsightCell = { value: null, text: ABSENT };

/**
 * The status of a change of a share that has a direction. A share that
 * grows uses core error (red); a share that drops uses positive (green).
 *
 * @param points - The signed points of `resolveShareDifference`.
 * @param detail - The tooltip of the status, or nothing.
 * @returns The status, or null for a difference under 0.3 points.
 */
export function buildChangeStatus(
  points: number,
  detail?: string,
): StatusDisplay | null {
  if (Math.abs(points) < MIN_SHARE_CHANGE_POINTS) return null;
  const up = points > 0;
  return {
    key: up ? "up" : "down",
    label: formatChangePoints(Math.abs(points)),
    presentation: up ? "error" : "positive",
    icon: up ? "arrow_upward" : "arrow_downward",
    ...(detail ? { detail } : {}),
  };
}

/** The cell of "Change": the difference of the share now and before. */
function buildChangeCell(
  now: WindowFigures,
  before: WindowFigures,
  beforeRange: string,
  isNew: boolean,
): InsightCell {
  // The badge beside the label says "New": the cell says it as plain text.
  if (isNew) return { value: null, text: "New" };
  if (before.value === null) return NO_CHANGE;
  const points = resolveShareDifference(now.value, before.value);
  if (points === null) return NO_CHANGE;
  const detail = `Was ${formatShare(before.value)} ${formatInRange(beforeRange)}`;
  const status = buildChangeStatus(points, detail);
  return status
    ? { value: points, text: status.label, status }
    : {
        value: points,
        text: "Steady",
        // No icon and no color: the tooltip still says the share before.
        status: {
          key: "steady",
          label: "Steady",
          presentation: "plain",
          detail,
        },
      };
}

/**
 * The days of the whole period, as a table and the page of an insight print
 * them.
 *
 * @param dailyTotals - The days of the automatic investigations.
 * @param unit - The unit of the numbers the days stand beside.
 * @returns The first and the last day the numbers cover, "Nov 6 – Dec 6":
 *   the days with a share investigation for a share, the days with an
 *   investigation for a count.
 */
export function formatPeriodRange(
  dailyTotals: DailyTotals,
  unit: InsightUnit,
): string {
  const days = dailyTotals.days
    .filter((day) =>
      unit === "share" ? day.share_investigations > 0 : day.investigations > 0,
    )
    .map((day) => day.day)
    .sort();
  return formatDayRange(
    days[0] ?? dailyTotals.start_day,
    days.at(-1) ?? dailyTotals.end_day,
  );
}

/** Sortable column identifiers on `InsightsTableComponent`. */
export type InsightSortColumn =
  | "insight"
  | "agent"
  | "age"
  | "primary"
  | "secondary"
  | "diagnosis";

export type InsightTableSort = TableSort<InsightSortColumn>;

export const DEFAULT_INSIGHT_SORT: InsightTableSort = {
  active: "primary",
  direction: "desc",
};

/**
 * Computes whole UTC days elapsed between an insight's first-seen day and the
 * table's end reference day.
 */
export function computeInsightAgeDays(
  firstDay: string | null,
  referenceDay: string | null,
): number | null {
  if (!firstDay || !referenceDay) return null;
  const days = countDaysBetween(firstDay, referenceDay);
  return Number.isFinite(days) ? Math.max(0, days) : null;
}

/**
 * Sorts insight table rows by any visible column while keeping missing values
 * last and preserving the default Impact order on ties.
 */
export function sortInsightRows(
  rows: readonly InsightTableRow[],
  sort: InsightTableSort,
): readonly InsightTableRow[] {
  if (
    rows.length <= 1 ||
    (sort.active === DEFAULT_INSIGHT_SORT.active &&
      sort.direction === DEFAULT_INSIGHT_SORT.direction)
  ) {
    return rows;
  }
  return sortRowsStable(rows, sort.direction, (a, b, dir) => {
    let cmp = 0;
    switch (sort.active) {
      case "insight":
        cmp = compareText(a.plainLabel, b.plainLabel, dir);
        break;
      case "agent":
        cmp = compareText(a.agent, b.agent, dir);
        break;
      case "age":
        cmp = compareNullableNumber(a.ageDays, b.ageDays, dir);
        // Within the same day age, break ties by exact first-seen instant
        // (newest first for asc, oldest first for desc).
        if (cmp === 0) {
          cmp = compareNullableNumber(
            a.firstSeenMs,
            b.firstSeenMs,
            dir === 1 ? -1 : 1,
          );
        }
        break;
      case "primary":
        cmp = compareNullableNumber(a.primary.value, b.primary.value, dir);
        break;
      case "secondary":
        cmp = compareNullableNumber(
          a.secondary?.value ?? null,
          b.secondary?.value ?? null,
          dir,
        );
        break;
      case "diagnosis":
        // Ascending puts the insights without a diagnosis first: the ones
        // that still ask for the action of the column.
        cmp = (Number(a.diagnosed) - Number(b.diagnosed)) * dir;
        break;
    }
    return cmp;
  });
}

function buildInsightDatatip(
  insight: InsightView,
  windows: ComparisonWindows<DailyShareTotal> | null,
  isNew: boolean,
  diagnosed: boolean,
  firstSeen: string | null,
  lastSeen: string | null,
): DatatipModel {
  const lifecycleBadge: DatatipBadge = isNew
    ? { label: "New", tone: "info" }
    : insight.status === "RESOLVED"
      ? { label: "Resolved", tone: "neutral" }
      : { label: "Recurring", tone: "neutral" };
  const diagnosisBadge: DatatipBadge = diagnosed
    ? { label: "Diagnosed", tone: "positive", icon: "check" }
    : { label: "Not diagnosed", tone: "neutral" };

  const summary = isNew
    ? windows
      ? `First seen inside ${windows.now.range}. ${NO_DAYS_BEFORE_SENTENCE}`
      : "First seen recently."
    : insight.status === "RESOLVED"
      ? lastSeen
        ? `No investigation saw it since ${lastSeen}.`
        : "No investigation saw it for the number of days set in Configuration."
      : windows
        ? `First seen before ${formatUtcDay(windows.now.startDay)}, and investigations still see it.`
        : "Earlier investigations saw it, and investigations still see it.";

  const historyRows: DatatipRow[] = [];
  if (
    Number.isFinite(insight.occurrence_count) &&
    insight.occurrence_count > 0
  ) {
    historyRows.push({
      label: "Occurrences",
      value: formatAquaNumber(insight.occurrence_count),
    });
  }
  const reviewed = insight.trajectory_count;
  const rawEst = insight.estimated_trajectory_count;
  const roundedEst =
    rawEst != null && Number.isFinite(rawEst) ? Math.round(rawEst) : null;
  if (roundedEst !== null && roundedEst > 0 && roundedEst !== reviewed) {
    historyRows.push({
      label: "Estimated trajectories",
      value: `about ${formatAquaNumber(roundedEst)}`,
    });
  }
  if (reviewed > 0) {
    historyRows.push({
      label: "Seen in sample",
      value: formatAquaNumber(reviewed),
    });
  }

  const timelineRows: DatatipRow[] = [];
  if (firstSeen) {
    timelineRows.push({ label: "First seen", value: firstSeen });
  }
  if (lastSeen && lastSeen !== firstSeen) {
    timelineRows.push({ label: "Last seen", value: lastSeen });
  }

  const sections: DatatipSection[] = [];
  if (historyRows.length > 0) {
    sections.push({
      title: "All-time history",
      layout: "metrics",
      rows: historyRows,
    });
  }
  if (timelineRows.length > 0) {
    sections.push({
      title: "Timeline",
      layout: "metrics",
      rows: timelineRows,
    });
  }

  return {
    badges: [lifecycleBadge, diagnosisBadge],
    summary,
    sections,
  };
}

function buildAgeDatatip(
  ageDays: number | null,
  firstSeen: string | null,
  lastSeen: string | null,
  occurrenceCount: number,
): DatatipModel | null {
  const rows: DatatipRow[] = [];
  if (firstSeen) rows.push({ label: "First seen", value: firstSeen });
  if (lastSeen) rows.push({ label: "Last seen", value: lastSeen });
  if (Number.isFinite(occurrenceCount) && occurrenceCount > 0) {
    rows.push({
      label: "Occurrences",
      value: formatAquaNumber(occurrenceCount),
    });
  }
  if (rows.length === 0) return null;
  const value =
    ageDays === null
      ? undefined
      : ageDays === 0
        ? "Today"
        : ageDays === 1
          ? "1 day"
          : `${formatAquaNumber(ageDays)} days`;
  return {
    title: "Age",
    ...(value ? { value } : {}),
    sections: [{ layout: "metrics", rows }],
  };
}

function buildTrajectoryRows(
  estimated: number,
  reviewed: number,
  scanned: number,
  unit: InsightUnit,
): DatatipRow[] {
  if (unit === "reviewed") {
    return reviewed > 0
      ? [
          {
            label: "Evaluated trajectories",
            value: formatAquaNumber(reviewed),
          },
        ]
      : [];
  }
  const rounded = Math.round(estimated);
  const rows: DatatipRow[] = [];
  if (rounded > 0 && rounded !== reviewed) {
    rows.push({
      label: "Estimated trajectories",
      value: `about ${formatAquaNumber(rounded)}`,
    });
  }
  if (scanned > 0) {
    rows.push({ label: "All trajectories", value: formatAquaNumber(scanned) });
  }
  if (reviewed > 0 || (rounded === 0 && scanned > 0)) {
    rows.push({ label: "Seen in sample", value: formatAquaNumber(reviewed) });
  }
  return rows;
}

function buildImpactDatatip(params: {
  readonly title: string;
  readonly windowRange: string | null;
  readonly primary: InsightCell;
  readonly secondary: InsightCell | null;
  readonly includeChangeDetail: boolean;
  readonly beforeRange: string | null;
  readonly beforeShare: number | null;
  readonly isNew: boolean;
  readonly firstSeen: string | null;
  readonly estimated: number;
  readonly reviewed: number;
  readonly scanned: number;
  readonly unit: InsightUnit;
  readonly daysNote: string | null;
  /** The result days of a short "Before", or null. */
  readonly beforeDaysNote: string | null;
}): DatatipModel | null {
  if (params.primary.value === null) return null;

  const status = params.includeChangeDetail ? params.secondary?.status : null;
  const valueTone: DatatipTone =
    status?.key === "up"
      ? "error"
      : status?.key === "down"
        ? "positive"
        : "neutral";
  const prefix =
    status?.key === "up" ? "↑ " : status?.key === "down" ? "↓ " : "";

  const sections: DatatipSection[] = [];

  if (status) {
    const changeRows: DatatipRow[] = [];
    if (status.key === "up") {
      changeRows.push({
        label: "Change",
        value: `Up ${status.label}`,
        tone: "error",
      });
    } else if (status.key === "down") {
      changeRows.push({
        label: "Change",
        value: `Down ${status.label}`,
        tone: "positive",
      });
    } else if (status.key === "steady") {
      changeRows.push({ label: "Change", value: "Steady", tone: "neutral" });
    }
    if (params.beforeShare !== null) {
      changeRows.push({
        label: params.beforeRange ? `Before (${params.beforeRange})` : "Before",
        value: formatShare(params.beforeShare),
      });
    }
    if (params.beforeDaysNote) {
      changeRows.push({
        label: "Days in Before",
        value: params.beforeDaysNote,
      });
    }
    if (changeRows.length > 0) {
      sections.push({
        title: "Change vs before",
        layout: "metrics",
        rows: changeRows,
      });
    }
  }

  const volumeRows = buildTrajectoryRows(
    params.estimated,
    params.reviewed,
    params.scanned,
    params.unit,
  );
  if (volumeRows.length > 0) {
    sections.push({
      title: params.windowRange
        ? `Trajectories (${params.windowRange})`
        : "Trajectories",
      layout: "metrics",
      rows: volumeRows,
    });
  }

  const footnoteParts: string[] = [];
  if (params.includeChangeDetail && params.isNew && params.firstSeen) {
    footnoteParts.push(
      `First seen ${params.firstSeen}. ${NO_DAYS_BEFORE_SENTENCE}`,
    );
  }
  if (params.daysNote) {
    footnoteParts.push(`Measured over ${params.daysNote}.`);
  }
  const footnote =
    footnoteParts.length > 0 ? footnoteParts.join(" ") : undefined;

  if (sections.length === 0 && !footnote) return null;

  // A title that ends with its period in parentheses ("Impact (last 31 days)")
  // takes its days after a dot: two parentheses in a row read badly.
  const title =
    !params.windowRange || params.windowRange === params.title
      ? params.title
      : params.title.endsWith(")")
        ? `${params.title} · ${params.windowRange}`
        : `${params.title} (${params.windowRange})`;

  return {
    title,
    value: `${prefix}${params.primary.text}`,
    valueTone,
    sections,
    ...(footnote ? { footnote } : {}),
  };
}

/**
 * Builds structured hover datatips for every visible column header of an
 * insights table (`Insight`, `Sub-agent`, `Age`, `Impact`, `Now`,
 * `Diagnosis`).
 *
 * @param model - The resolved insights table model.
 * @param canDiagnose - Whether a row without a diagnosis offers "Diagnose".
 * @returns Structured datatip cards keyed by sort column id.
 */
export function buildColumnHeaderDatatips(
  model: InsightsTableModel,
  canDiagnose = false,
): Readonly<Record<InsightSortColumn, DatatipModel>> {
  const beforeRange =
    model.secondaryHeader?.word === "Change"
      ? (model.secondaryHeader.range?.replace(/^vs\s+/i, "") ?? null)
      : null;

  const primarySections: DatatipSection[] = [];
  if (model.unit === "share" && model.period === "now") {
    const rows: DatatipRow[] = [];
    if (model.primaryHeader.range) {
      // A table that compares nothing (the insights of one investigation)
      // has one window, which is not "Now".
      rows.push({
        label: model.windows?.now.word ?? "Window",
        value: model.windows?.now.range ?? model.primaryHeader.range,
      });
    }
    if (beforeRange) {
      rows.push({ label: "Before", value: beforeRange });
      rows.push({
        label: "Rising share",
        value: "↑ red arrow",
        tone: "error",
      });
      rows.push({
        label: "Falling share",
        value: "↓ green arrow",
        tone: "positive",
      });
    }
    if (rows.length > 0) {
      primarySections.push({
        ...(model.windows
          ? {
              title: beforeRange ? "Windows and change" : "Window",
            }
          : {}),
        layout: "metrics",
        rows,
      });
    }
  } else if (model.primaryHeader.range) {
    primarySections.push({
      layout: "metrics",
      rows: [{ label: "Window", value: model.primaryHeader.range }],
    });
  }

  const ofInvestigation = model.scope === "investigation";
  // A table without windows ("All time") has no "Now": no row of it is
  // new, so its cards do not explain "New".
  const hasNew = ofInvestigation || model.windows !== null;
  // "Now" is the single newest day when no result is in the last 3 days, so
  // a sentence names the real days, or the column when it has none.
  const nowDays = model.windows?.now.range ?? 'the days of "Now"';
  if (model.unit === "share") {
    primarySections.push({
      title: "How it is measured",
      layout: "definitions",
      rows: [
        // One investigation has no days an insight could miss.
        ...(ofInvestigation || !hasNew
          ? []
          : [
              {
                label: "New insights",
                value:
                  "An insight first seen inside these days is measured from its first day.",
              },
            ]),
        {
          label: "Overlapping insights",
          value: SEVERAL_INSIGHTS_SENTENCE,
        },
      ],
    });
  }

  const primaryDatatip: DatatipModel =
    model.unit === "reviewed"
      ? {
          title: model.primaryHeader.word,
          ...(model.primaryHeader.range
            ? { value: model.primaryHeader.range }
            : {}),
          summary:
            "Count of evaluated trajectories showing this insight (sampling weights for all trajectories are not available for this agent).",
          sections: primarySections,
        }
      : {
          title: model.period === "31d" ? IMPACT_31_DAYS : IMPACT_WORD,
          ...(model.primaryHeader.range
            ? { value: model.primaryHeader.range }
            : {}),
          summary: ofInvestigation
            ? IMPACT_IN_INVESTIGATION_SENTENCE
            : model.windows
              ? IMPACT_SENTENCE
              : IMPACT_ALL_TIME_SENTENCE,
          sections: primarySections,
          footnote: ofInvestigation
            ? "Hover any percentage for the trajectories and the findings behind it."
            : `Hover any percentage for exact counts, the share before and the count in the sample (especially below ${FEW_REVIEWED_LIMIT} evaluated trajectories).`,
        };

  return {
    insight: {
      title: "Insight",
      summary: "A group of findings that show the same failure of the agent.",
      sections: hasNew
        ? [
            {
              title: "Row badge",
              layout: "definitions",
              rows: [
                ofInvestigation
                  ? {
                      label: NEW_IN_INVESTIGATION_WORD,
                      value: NEW_IN_INVESTIGATION,
                    }
                  : {
                      label: "New",
                      value: `First seen inside ${nowDays}. ${NO_DAYS_BEFORE_SENTENCE}`,
                    },
              ],
            },
          ]
        : [],
      footnote: "Hover any row for occurrences and all-time counts.",
    },
    agent: {
      title: "Sub-agent",
      summary: SUB_AGENT_COLUMN_SENTENCE,
      footnote: "Shown when an insight belongs to a sub-agent.",
    },
    age: {
      title: "Age",
      summary: ofInvestigation
        ? "UTC days from the first investigation that saw this insight to this investigation."
        : "UTC days elapsed since the first investigation that saw this insight.",
      sections: [
        {
          layout: "metrics",
          rows: [
            ofInvestigation
              ? {
                  label: "0d",
                  value: "First seen on the day of this investigation",
                }
              : { label: "Today", value: "First seen on the latest day" },
            { label: "Nd", value: "Days since first seen" },
          ],
        },
      ],
      footnote: "Hover any age for first seen, last seen and occurrences.",
    },
    primary: primaryDatatip,
    secondary: {
      title: model.secondaryHeader?.word ?? "Now",
      ...(model.secondaryHeader?.range
        ? { value: model.secondaryHeader.range }
        : {}),
      summary: `The impact in ${nowDays}, beside the impact of the last 31 days. An insight that investigations still see has an impact in both columns; an older one has it only in the last 31 days.`,
      footnote: "Hover any cell for the counts of those days.",
    },
    diagnosis: {
      title: "Diagnosis",
      summary: DIAGNOSIS_SENTENCE,
      sections: [
        {
          layout: "definitions",
          rows: [
            {
              label: "Diagnosed",
              value:
                "A diagnosis is recorded. The page of the insight shows the root cause and the proposed fix.",
            },
            canDiagnose
              ? {
                  label: "Diagnose",
                  value: `Opens a chat where AQuA diagnoses the insight. ${DIAGNOSIS_READ_ONLY_SENTENCE}`,
                }
              : {
                  label: "Not diagnosed",
                  value: "The insight records what failed, not why.",
                },
          ],
        },
      ],
    },
  };
}

/** The parts of a row that its number columns do not change. */
type InsightRowIdentity = Omit<
  InsightTableRow,
  "primary" | "secondary" | "impactDatatip" | "secondaryDatatip"
>;

/**
 * Builds the label, the agent, the age and the badges of a row.
 *
 * @param insight - The insight of the row.
 * @param agentName - The observed agent's name, for an insight that belongs
 *   to no sub-agent.
 * @param referenceDay - The UTC day the age is counted to, or null.
 * @param windows - The windows of the table, or null without them.
 * @param isNew - Whether the row carries the "New" mark.
 * @returns The row without its number columns.
 */
function buildRowIdentity(
  insight: InsightView,
  agentName: string,
  referenceDay: string | null,
  windows: ComparisonWindows<DailyShareTotal> | null,
  isNew: boolean,
): InsightRowIdentity {
  const firstDay = resolveInsightFirstDay(insight);
  // The day of the last investigation that saw the insight, or none: an
  // update (a merge, a diagnosis, a new label) is not an occurrence.
  const lastDay = dayKey(insight.last_investigation_at);
  const firstSeen = firstDay ? formatUtcDay(firstDay) : null;
  const lastSeen = lastDay ? formatUtcDay(lastDay) : null;
  const ageDays = computeInsightAgeDays(firstDay, referenceDay);
  const age =
    ageDays === null
      ? null
      : ageDays === 0
        ? "Today"
        : `${formatAquaNumber(ageDays)}d`;
  const rawFirst = insight.first_seen_at ?? insight.created_at;
  const parsedFirst = rawFirst ? Date.parse(rawFirst) : Number.NaN;
  const firstSeenMs = Number.isFinite(parsedFirst) ? parsedFirst : null;
  const label = insight.refined_label || insight.label;
  const diagnosed = insight.has_root_cause === true;
  return {
    insight,
    id: insight.insight_id,
    label,
    plainLabel: stripMarkdownForSummary(label, { inline: true }),
    agent: resolveRowAgent(insight, agentName),
    firstSeen,
    lastSeen,
    age,
    ageDays,
    firstSeenMs,
    ageDatatip: buildAgeDatatip(
      ageDays,
      firstSeen,
      lastSeen,
      insight.occurrence_count,
    ),
    insightDatatip: buildInsightDatatip(
      insight,
      windows,
      isNew,
      diagnosed,
      firstSeen,
      lastSeen,
    ),
    diagnosed,
    isNew,
    trend: null,
  };
}

/** UTC days of the line in a row. */
export const TREND_DAYS = 14;

/**
 * The line of an insight over the last 14 days.
 *
 * @param totals - The days and denominators of the automatic investigations.
 * @param unit - What the table counts.
 * @param points - What the investigations of each day saw of the insight.
 * @returns One value per day: on a day with a result the share of all
 *   trajectories (zero when the insight was not seen), or the reviewed
 *   trajectories in a table of counts; null on a day without a result, or
 *   without an estimate in a table of shares. Null when fewer than two days
 *   have a value.
 */
export function buildInsightTrend(
  totals: DailyTotals,
  unit: InsightUnit,
  points: readonly InsightDayPoint[],
): InsightTrend | null {
  const totalByDay = new Map(totals.days.map((day) => [day.day, day]));
  const pointByDay = new Map(points.map((point) => [point.day, point]));
  const end = Date.parse(`${totals.end_day}T00:00:00Z`);
  if (!Number.isFinite(end)) return null;
  const days: { day: string; value: number | null }[] = [];
  for (let offset = TREND_DAYS - 1; offset >= 0; offset--) {
    const day = dayKey(new Date(end - offset * DAY_MS)) as string;
    const total = totalByDay.get(day);
    const point = pointByDay.get(day);
    let value: number | null = null;
    if (total && total.investigations > 0) {
      if (unit === "reviewed") {
        value = point?.trajectory_count ?? 0;
      } else if (
        total.share_investigations > 0 &&
        total.trajectories_scanned > 0
      ) {
        value = Math.min(
          1,
          (point?.estimated_trajectory_count ?? 0) / total.trajectories_scanned,
        );
      }
    }
    days.push({ day, value });
  }
  const measured = days.filter(
    (entry): entry is { day: string; value: number } => entry.value !== null,
  );
  // One day is a dot, the same in every row: it says nothing a line would.
  const latest = measured.at(-1);
  if (!latest || measured.length < 2) return null;
  const highest = measured.reduce((best, entry) =>
    entry.value > best.value ? entry : best,
  );
  const describe = (entry: { day: string; value: number }): string =>
    `${formatCellValue(entry.value, unit)}${unit === "reviewed" ? " evaluated" : ""} on ${formatUtcDay(entry.day)}`;
  return {
    values: days.map((entry) => entry.value),
    label: `Last ${TREND_DAYS} days: highest ${describe(highest)}, latest ${describe(latest)}`,
    datatip: {
      title: `Last ${TREND_DAYS} days`,
      summary:
        unit === "reviewed"
          ? "Evaluated trajectories with the insight on each UTC day. The line has its own scale, from zero to its highest day."
          : "Share of all trajectories with the insight on each UTC day. The line has its own scale, from zero to its highest day.",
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
}

/** The investigation a table of insights is about. */
export interface InsightTableInvestigation {
  readonly id: string;
  /** Its window as the page prints it, "Dec 9, 12 PM – 6 PM"; null when it
   *  has none. */
  readonly windowRange: string | null;
  /** The trajectories its window held; 0 when it is not known. */
  readonly trajectories: number;
}

/**
 * Builds the table of the insights one investigation saw, in the columns of
 * the table of open insights: the numbers are those of this investigation
 * only, and "First seen here" marks an insight it saw first.
 *
 * @param insights - The insights of the investigation, each with what the
 *   investigation saw of it (`in_investigation`) and its share there.
 * @param investigation - The investigation.
 * @param agentName - The observed agent's name, for an insight that belongs
 *   to no sub-agent.
 * @param referenceDay - The UTC day of the investigation, which the ages
 *   are counted to: an insight it saw first is "0d" old there. Null when
 *   the investigation has no day.
 * @returns The model: one number column, "Impact" (the estimated share of
 *   the trajectories of the window), or the trajectories reviewed for
 *   every row as soon as one row has no share.
 */
export function buildInvestigationInsightsModel(
  insights: readonly InsightView[],
  investigation: InsightTableInvestigation,
  agentName: string,
  referenceDay: string | null,
): InsightsTableModel {
  const unit: InsightUnit = insights.some(
    (insight) => insight.estimated_share == null,
  )
    ? "reviewed"
    : "share";
  const isShare = unit === "share";
  const rows = insights
    .map((insight): InsightTableRow => {
      const isNew = insight.first_investigation_id === investigation.id;
      const identity = buildRowIdentity(
        insight,
        agentName,
        referenceDay,
        null,
        isNew,
      );
      const here = insight.in_investigation ?? null;
      const reviewed = here?.trajectory_count ?? 0;
      const estimated = here?.estimated_trajectory_count ?? reviewed;
      const value = isShare
        ? (insight.estimated_share ?? null)
        : here
          ? reviewed
          : null;
      const primary: InsightCell = {
        value,
        text: formatCellValue(value, unit),
      };
      const datatip = buildImpactDatatip({
        title: isShare ? IMPACT_WORD : "Trajectories",
        windowRange: investigation.windowRange,
        primary,
        secondary: null,
        includeChangeDetail: false,
        beforeRange: null,
        beforeShare: null,
        isNew,
        firstSeen: identity.firstSeen,
        estimated,
        reviewed,
        scanned: investigation.trajectories,
        unit,
        daysNote: null,
        beforeDaysNote: null,
      });
      const findings: DatatipSection[] = here
        ? [
            {
              layout: "metrics",
              rows: [
                {
                  label: "Findings",
                  value: formatAquaNumber(here.finding_count),
                },
              ],
            },
          ]
        : [];
      // "Today" is the day of the reader; this age ends on the day of the
      // investigation.
      const sameDay = identity.ageDays === 0;
      return {
        ...identity,
        age: sameDay ? "0d" : identity.age,
        ageDatatip:
          sameDay && identity.ageDatatip
            ? { ...identity.ageDatatip, value: "0 days" }
            : identity.ageDatatip,
        // The row says what this investigation knows: that it saw the
        // insight first. The state "New" follows the days of "Now".
        insightDatatip: isNew
          ? {
              ...identity.insightDatatip,
              badges: [
                { label: NEW_IN_INVESTIGATION_WORD, tone: "info" },
                ...(identity.insightDatatip.badges ?? []).slice(1),
              ],
              summary: NEW_IN_INVESTIGATION,
            }
          : identity.insightDatatip,
        primary,
        secondary: null,
        impactDatatip: datatip
          ? { ...datatip, sections: [...(datatip.sections ?? []), ...findings] }
          : null,
        secondaryDatatip: null,
      };
    })
    .sort((a, b) =>
      compareInsightRows(
        {
          now: a.primary.value,
          before: null,
          updatedAt: a.insight.updated_at ?? null,
          id: a.id,
        },
        {
          now: b.primary.value,
          before: null,
          updatedAt: b.insight.updated_at ?? null,
          id: b.id,
        },
      ),
    );
  return {
    scope: "investigation",
    windows: null,
    unit,
    period: "now",
    primaryHeader: isShare
      ? { word: IMPACT_WORD, range: investigation.windowRange, unit: null }
      : { word: "Trajectories", range: null, unit: "evaluated" },
    secondaryHeader: null,
    notices: [],
    namesAgents: shouldNameAgents(insights),
    rows,
  };
}

/**
 * Builds the rows and the headers of a table of insights.
 *
 * @param insights - The insights, each with its per-day figures.
 * @param dailyTotals - The days of the automatic investigations those
 *   figures cover; null when the server sent none.
 * @param agentName - The observed agent's name, for an insight that belongs
 *   to no sub-agent.
 * @param namesAgents - Whether the rows name their agent, decided on the
 *   whole loaded list; without it the given insights decide.
 * @param period - The days the first number column measures. The whole
 *   period needs a result day; without one the table is as for "now".
 * @returns The model. For "now" a table of shares has "Impact" and, when
 *   the days before have an estimate and "Now" is not a stale latest day,
 *   "Change". For "31d" it has "Impact" over the period and the share now.
 *   Without a result day it has one "All time" column: the share over the
 *   insight's lifetime, or the trajectories reviewed for every row as soon
 *   as one row has no share. A table of counts has one column.
 */
export function buildInsightsTableModel(
  insights: readonly InsightView[],
  dailyTotals: DailyTotals | null | undefined,
  agentName: string,
  namesAgents: boolean = shouldNameAgents(insights),
  period: InsightTablePeriod = "now",
): InsightsTableModel {
  const windows = dailyTotals
    ? resolveInsightWindows(dailyTotals.days, dailyTotals.end_day)
    : null;
  const lifetimeUnit: InsightUnit = insights.some(
    (insight) => insight.estimated_share == null,
  )
    ? "reviewed"
    : "share";
  const unit = windows ? resolveInsightUnit(windows) : lifetimeUnit;
  const isShare = unit === "share";
  const wholePeriod = period === "31d" && windows !== null && dailyTotals;
  const before =
    !wholePeriod &&
    windows?.before &&
    hasComparableBefore(windows) &&
    !windows.latest
      ? windows.before
      : null;

  interface SortedRow {
    readonly row: InsightTableRow;
    /** The share or count now: the second sort key of the whole period. */
    readonly now: number | null;
    /** The share before: the second sort key of "now". */
    readonly before: number | null;
  }
  const referenceDay = dailyTotals?.end_day ?? dayKey(new Date()) ?? null;

  const sorted = insights.map((insight): SortedRow => {
    const firstDay = resolveInsightFirstDay(insight);
    const isNew = windows
      ? isNewInsight(windows, firstDay, isOpen(insight))
      : false;
    const base = {
      ...buildRowIdentity(insight, agentName, referenceDay, windows, isNew),
      trend:
        windows && dailyTotals
          ? buildInsightTrend(dailyTotals, unit, insight.daily ?? [])
          : null,
    };
    const { firstSeen } = base;
    if (!windows) {
      const lifetime = isShare
        ? (insight.estimated_share ?? null)
        : insight.trajectory_count;
      const primary: InsightCell = {
        value: lifetime,
        text: formatCellValue(lifetime, unit),
      };
      const lifetimeEst =
        insight.estimated_trajectory_count ?? insight.trajectory_count;
      return {
        row: {
          ...base,
          primary,
          secondary: null,
          impactDatatip: buildImpactDatatip({
            title: isShare ? "Impact" : "All time",
            windowRange: "All time",
            primary,
            secondary: null,
            includeChangeDetail: false,
            beforeRange: null,
            beforeShare: null,
            isNew,
            firstSeen,
            estimated: lifetimeEst,
            reviewed: insight.trajectory_count,
            scanned: 0,
            unit,
            daysNote: null,
            beforeDaysNote: null,
          }),
          secondaryDatatip: null,
        },
        now: lifetime,
        before: null,
      };
    }
    const now = resolveWindowFigures(windows.now, unit, insight, firstDay);
    if (wholePeriod) {
      const periodRange = formatPeriodRange(dailyTotals, unit);
      const basis = resolveInsightPeriodBasis(
        dailyTotals.days,
        unit,
        insight.daily ?? [],
      );
      const value = isShare ? basis.share : basis.reviewed;
      const daysNote = formatNowDaysNote(now.measuredDays);
      const primary: InsightCell = {
        value,
        text: formatCellValue(value, unit),
      };
      const secondary: InsightCell | null = isShare
        ? {
            value: now.value,
            text: formatCellValue(now.value, unit),
          }
        : null;
      const secondaryDatatip = secondary
        ? buildImpactDatatip({
            title: windows.now.word,
            windowRange: windows.now.range,
            primary: secondary,
            secondary: null,
            includeChangeDetail: false,
            beforeRange: null,
            beforeShare: null,
            isNew,
            firstSeen,
            estimated: now.estimated,
            reviewed: now.reviewed,
            scanned: now.scanned,
            unit,
            daysNote,
            beforeDaysNote: null,
          })
        : null;
      return {
        row: {
          ...base,
          primary,
          secondary,
          impactDatatip: buildImpactDatatip({
            title: isShare ? IMPACT_31_DAYS : "Last 31 days",
            windowRange: periodRange,
            primary,
            secondary: null,
            includeChangeDetail: false,
            beforeRange: null,
            beforeShare: null,
            isNew,
            firstSeen,
            estimated: basis.estimated,
            reviewed: basis.reviewed,
            scanned: basis.scanned,
            unit,
            daysNote: null,
            beforeDaysNote: null,
          }),
          secondaryDatatip,
        },
        now: now.value,
        before: null,
      };
    }
    const earlier = before
      ? resolveWindowFigures(before, unit, insight, firstDay)
      : null;
    const primary = buildNowCell(now, unit);
    const secondary =
      before && earlier
        ? buildChangeCell(now, earlier, before.range, isNew)
        : null;
    const daysNote = formatNowDaysNote(now.measuredDays);
    return {
      row: {
        ...base,
        primary,
        secondary,
        impactDatatip: buildImpactDatatip({
          title: isShare ? "Impact" : windows.now.word,
          windowRange: windows.now.range,
          primary,
          secondary,
          includeChangeDetail: true,
          beforeRange: before?.range ?? null,
          beforeShare: earlier?.value ?? null,
          isNew,
          firstSeen,
          estimated: now.estimated,
          reviewed: now.reviewed,
          scanned: now.scanned,
          unit,
          daysNote,
          beforeDaysNote: formatBeforeDaysNote(earlier?.measuredDays ?? null),
        }),
        secondaryDatatip: null,
      },
      now: now.value,
      before: earlier?.value ?? null,
    };
  });
  sorted.sort((a, b) =>
    compareInsightRows(
      {
        now: a.row.primary.value,
        before: wholePeriod ? a.now : a.before,
        updatedAt: a.row.insight.updated_at ?? null,
        id: a.row.id,
      },
      {
        now: b.row.primary.value,
        before: wholePeriod ? b.now : b.before,
        updatedAt: b.row.insight.updated_at ?? null,
        id: b.row.id,
      },
    ),
  );
  const rows = sorted.map((entry) => entry.row);

  // A table of counts keeps the days of its windows and adds the unit. A
  // table of shares names its first number column "Impact" and says the
  // days, or what stands in for them, on the second line.
  const unitWord = isShare ? null : "evaluated";
  const shared = { scope: "days" as const, windows, unit, namesAgents, rows };
  if (!windows || !dailyTotals) {
    return {
      ...shared,
      period: "now",
      primaryHeader: isShare
        ? { word: IMPACT_WORD, range: "All time", unit: null }
        : { word: "All time", range: null, unit: unitWord },
      secondaryHeader: null,
      notices: [NO_RESULT_NOTICE],
    };
  }
  if (wholePeriod) {
    const range = formatPeriodRange(dailyTotals, unit);
    return {
      ...shared,
      period: "31d",
      primaryHeader: isShare
        ? { word: IMPACT_WORD, range, unit: null }
        : { word: "Last 31 days", range, unit: unitWord },
      // The share now stands beside the share of the period. While the
      // period holds the days of "now" alone (an agent in its first days),
      // the two are one number, and it stands once.
      secondaryHeader:
        isShare && range !== windows.now.range
          ? { word: windows.now.word, range: windows.now.range, unit: null }
          : null,
      notices: [],
    };
  }
  // A table of counts says once that it counts, above the table, and a
  // stale latest day says so in its header: neither has a sentence about
  // the days before.
  const notices =
    before || !isShare || windows.latest
      ? []
      : [windows.before ? NO_BEFORE_ESTIMATE_NOTICE : NO_BEFORE_NOTICE];
  return {
    ...shared,
    period: "now",
    primaryHeader: isShare
      ? {
          word: IMPACT_WORD,
          range: windows.latest
            ? `latest, ${windows.now.range}`
            : windows.now.range,
          unit: null,
        }
      : { word: windows.now.word, range: windows.now.range, unit: unitWord },
    // A change stands only in a table of shares, which names no unit.
    secondaryHeader: before
      ? { word: "Change", range: `vs ${before.range}`, unit: null }
      : null,
    notices,
  };
}

/**
 * The sentence a page shows in place of the table when no insight is open.
 *
 * @param dailyTotals - The days of the automatic investigations.
 * @param investigations - The newest investigations of any trigger, or
 *   undefined while they are not loaded.
 * @returns The sentence: how many investigations found nothing, that none
 *   has a result yet, or that none has finished yet. Null while the answer
 *   needs the investigations and they are not loaded.
 */
export function resolveNoOpenInsightsText(
  dailyTotals: DailyTotals | null | undefined,
  investigations: readonly InvestigationListItem[] | undefined,
): string | null {
  const counted = (dailyTotals?.days ?? []).reduce(
    (sum, day) => sum + day.investigations,
    0,
  );
  if (dailyTotals && counted > 0) {
    return `No open insights in ${formatAquaNumber(counted)} ${
      counted === 1 ? "automatic investigation" : "automatic investigations"
    } since ${formatUtcDay(dailyTotals.start_day)}.`;
  }
  if (investigations === undefined) return null;
  const hasVerdict = investigations.some(
    (investigation) =>
      (investigation.counters?.trajectories_eval_passed ?? 0) +
        (investigation.counters?.trajectories_eval_failed ?? 0) >
      0,
  );
  if (hasVerdict) return "No open insights.";
  const hasFinished = investigations.some(
    (investigation) =>
      Boolean(investigation.finished_at) ||
      String(investigation.status).toLowerCase() === "done",
  );
  return hasFinished
    ? "No investigation has evaluated a trajectory yet."
    : "No investigation has finished yet.";
}
