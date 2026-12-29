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

/** What the Overview shows, derived from the reads of the page.
 *
 * Every function here is pure: the page passes the rows, today's UTC day and
 * the clock, so each state of a tile or of the chart can be tested from data.
 */

import type { BarListRow } from "../../design/bar-list.component";
import type { ReadoutFact } from "../../design/chart-types";
import type { RateBucket } from "../../design/rate-line-chart.component";
import type {
  AgentDeployment,
  AmbientHealth,
  Day,
  InvestigationListItem,
} from "../../lib/aqua-types";
import {
  buildDayBuckets,
  buildWeekBuckets,
  computeBucketRate,
  type RateDay,
  resolveRateAxis,
} from "../../lib/chart-buckets";
import {
  type ComparisonWindows,
  computeWindowPassRates,
  resolveComparisonWindows,
  resolveRateDifference,
  type WindowPassRates,
} from "../../lib/comparison-windows";
import {
  formatCronExpression,
  formatCronWords,
  normalizeCron,
} from "../../lib/cron";
import { countDaysBetween, shiftDay } from "../../lib/day-buckets";
import {
  buildBucketDeploymentFields,
  formatDeploymentTableCell,
  groupDeploymentsByDay,
} from "../../lib/deployment-markers";
import {
  describePassRate,
  formatShare,
  hasEstimates,
} from "../../lib/estimates";
import {
  formatAquaDate,
  formatAquaNumber,
  formatInRange,
  formatNounCount,
  formatWindow,
} from "../../lib/formatters";
import { IN_FLIGHT_STATUSES, newestFirst } from "../../lib/investigation-state";
import {
  ABSENT,
  computePassRate,
  isAmbient,
  resolveTriggerKind,
  TRIGGER_NAMES,
} from "../../lib/investigation-summary";
import {
  deriveAmbientVerdict,
  deriveInvestigationStatus,
  derivePassRateChange,
  type StatusDisplay,
} from "../../lib/status-display";
import { formatSentenceCase } from "../../lib/utils";
import {
  type InsightsTableModel,
  SUB_AGENT_GROUP_LIMIT,
} from "../../shared/insights-table-model";

/** UTC days the comparison windows read, today included. */
export const WINDOW_DAYS = 31;

/** Days of "Now": a new agent can be compared once it has more than these. */
const NOW_DAYS = 3;

/** The periods of the page. Above 31 days one point of the line is a week. */
export type OverviewPeriod = 14 | 31 | 90;

export const DEFAULT_PERIOD: OverviewPeriod = 31;

/** The periods the toggle offers. */
export const PERIOD_CHOICES: readonly {
  value: OverviewPeriod;
  label: string;
}[] = [
  { value: 14, label: "14 days" },
  { value: 31, label: "31 days" },
  { value: 90, label: "90 days" },
];

/**
 * Reads the `?days=` parameter.
 *
 * @param raw - The parameter, or null when it is absent.
 * @returns The period: 14, 31 or 90; 31 for anything else.
 */
export function parsePeriod(raw: string | null): OverviewPeriod {
  return raw === "14" ? 14 : raw === "90" ? 90 : DEFAULT_PERIOD;
}

function sumEstimatedVerdicts(day: Day): number {
  return (
    (day.estimated_trajectories_eval_passed ?? 0) +
    (day.estimated_trajectories_eval_failed ?? 0)
  );
}

function sumVerdicts(day: Day): number {
  return day.trajectories_eval_passed + day.trajectories_eval_failed;
}

function formatRate(rate: number | null): string {
  return formatAquaNumber(rate, "percent");
}

/** The comparison of the page: the windows and their two pass rates. */
export interface OverviewComparison {
  readonly windows: ComparisonWindows<Day>;
  readonly rates: WindowPassRates;
  /** Signed points between "Now" and "Before"; null when it is not shown. */
  readonly difference: number | null;
  /** True when a day of either window has an estimate for all
   *  trajectories. */
  readonly hasEstimate: boolean;
  /** The oldest day with evaluated trajectories in the days the windows
   *  read. */
  readonly firstEvaluatedDay: string;
}

/**
 * Resolves "Now" and "Before" from the per-day rows of the automatic
 * investigations.
 *
 * @param rows - The rows of `/api/daily`; rows older than the 31 days the
 *   windows read are ignored.
 * @param today - Today's UTC day key.
 * @returns The comparison, or null when no day of the 31 has evaluated
 *   trajectories.
 */
export function resolveOverviewComparison(
  rows: readonly Day[],
  today: string,
): OverviewComparison | null {
  const firstDay = shiftDay(today, 1 - WINDOW_DAYS) as string;
  const recent = rows.filter((row) => row.day >= firstDay && row.day <= today);
  const windows = resolveComparisonWindows(recent, today);
  if (!windows) return null;
  const rates = computeWindowPassRates(windows);
  const windowDays = [...windows.now.days, ...(windows.before?.days ?? [])];
  const evaluatedDays = recent
    .filter((row) => sumVerdicts(row) > 0)
    .map((row) => row.day)
    .sort();
  return {
    windows,
    rates,
    // "Latest" is one old day: a difference to the days before it would
    // read as a change of today.
    difference: windows.latest
      ? null
      : resolveRateDifference(rates.now, rates.before),
    hasEstimate: windowDays.some((day) => sumEstimatedVerdicts(day) > 0),
    firstEvaluatedDay: evaluatedDays[0] ?? windows.now.startDay,
  };
}

/** The text of the pass rate tile. */
export interface PassRateTile {
  /** "Pass rate" with the days of the value, as the impact tile of an
   *  insight names its days. */
  readonly label: string;
  readonly value: string;
  readonly detail: string;
  /** The difference to "Before", as the status beside the value. */
  readonly status?: StatusDisplay;
  /** True when the value is an estimate for all trajectories; false when
   *  the detail says "in the sample". The hover card of the tile defines
   *  the rate by this flag, so the two never disagree. */
  readonly estimated: boolean;
}

const PASS_RATE_LABEL = "Pass rate";

function describeSample(comparison: OverviewComparison): string {
  if (comparison.rates.estimated) return "";
  return comparison.hasEstimate
    ? " · in the sample"
    : " · in the sample · no estimate for all trajectories";
}

/**
 * The pass rate tile when an automatic investigation evaluated a trajectory
 * in the 31 days.
 *
 * @param comparison - The windows and their rates.
 * @param today - Today's UTC day key.
 * @returns The label with the days of "Now", its value, the difference when
 *   it is worth showing, one line that says what it is compared with, and
 *   whether the value is an estimate for all trajectories.
 */
export function buildPassRateTile(
  comparison: OverviewComparison,
  today: string,
): PassRateTile {
  const { windows, rates, difference } = comparison;
  const { estimated } = rates;
  const value = formatRate(rates.now);
  const sample = describeSample(comparison);
  const label = `${PASS_RATE_LABEL} (${windows.now.range})`;

  if (windows.latest) {
    const day = windows.now.startDay;
    const age = countDaysBetween(day, today);
    return {
      label: `${PASS_RATE_LABEL} (latest, ${windows.now.range})`,
      value,
      detail: `No evaluated trajectories for ${age}d${sample}`,
      estimated,
    };
  }
  if (!windows.before) {
    const age = countDaysBetween(comparison.firstEvaluatedDay, today);
    const waiting = NOW_DAYS - age;
    const reason =
      waiting > 0
        ? `Comparison after ${waiting} more ${waiting === 1 ? "day" : "days"}`
        : "No earlier pass rate to compare with yet";
    return { label, value, detail: `${reason}${sample}`, estimated };
  }

  const detail = `vs ${formatRate(rates.before)} ${formatInRange(windows.before.range)}${sample}`;
  if (difference === null) return { label, value, detail, estimated };
  return {
    label,
    value,
    detail,
    status: derivePassRateChange(difference),
    estimated,
  };
}

/** The text of the tile that says how much the investigations looked at. */
export interface EvaluatedTile {
  readonly label: string;
  readonly value: string;
  readonly detail: string;
}

/**
 * The tile of the evaluated trajectories: the share of the trajectories in
 * the windows of the automatic investigations of the period that got a
 * verdict. Every pass rate of the page is computed from evaluated
 * trajectories, so the tile says how much the rates rest on.
 *
 * @param rows - The per-day rows of the automatic investigations.
 * @param period - The days of the period.
 * @param today - Today's UTC day key.
 * @returns The share with the two counts behind it; the count alone when the
 *   rows do not say how many trajectories there were; a dash for a period
 *   without a verdict.
 */
export function buildEvaluatedTile(
  rows: readonly Day[],
  period: OverviewPeriod,
  today: string,
): EvaluatedTile {
  const label = `Evaluated (${period} days)`;
  const firstDay = shiftDay(today, 1 - period) as string;
  let evaluated = 0;
  let trajectories = 0;
  for (const row of rows) {
    if (row.day < firstDay || row.day > today) continue;
    evaluated += sumVerdicts(row);
    trajectories += row.trajectories_scanned ?? 0;
  }
  if (evaluated === 0) {
    return { label, value: "—", detail: "No trajectories with a verdict" };
  }
  if (trajectories <= 0) {
    return {
      label,
      value: formatAquaNumber(evaluated),
      detail: evaluated === 1 ? "trajectory" : "trajectories",
    };
  }
  return {
    label,
    value: formatShare(Math.min(evaluated, trajectories) / trajectories),
    detail: `${formatAquaNumber(evaluated)} of ${formatNounCount(trajectories, "trajectory")}`,
  };
}

/** Rows of the list of agents; the others are counted beside it. */
const SUB_AGENT_ROWS = 4;

/** The open insights counted by the agent they belong to. */
export interface SubAgentBreakdown {
  /** The agents with the most open insights first. */
  readonly rows: readonly BarListRow[];
  /** Every agent that has an open insight: the root agent counts as one
   *  when an insight belongs to no sub-agent. */
  readonly agentCount: number;
  /** Agents the rows leave out. */
  readonly hiddenCount: number;
  /** The parameters of the link to the agents the rows leave out: Insights
   *  grouped by sub-agent where it offers that grouping, the list with its
   *  "Sub-agent" select above `SUB_AGENT_GROUP_LIMIT`. */
  readonly moreQueryParams: Record<string, string | number | null | undefined>;
}

/**
 * Counts the open insights by the agent they belong to (a sub-agent, or
 * the root agent), for the list beside the pass rate. It counts insights and does not add their impact: one trajectory can
 * show several insights, so a sum of shares would count it more than once.
 *
 * @param model - The table model of the open insights.
 * @param queryParams - The parameters every link of the page carries.
 * @returns The rows; null when no insight belongs to a sub-agent, where the
 *   list would be one row with every insight.
 */
export function buildSubAgentBreakdown(
  model: InsightsTableModel,
  queryParams: Record<string, string | number | null | undefined>,
): SubAgentBreakdown | null {
  if (!model.namesAgents || model.rows.length === 0) return null;
  const total = model.rows.length;
  const groups = new Map<
    string,
    { count: number; top: number; text: string }
  >();
  for (const row of model.rows) {
    const group = groups.get(row.agent) ?? { count: 0, top: -1, text: "" };
    group.count += 1;
    const value = row.primary.value;
    if (value !== null && value > group.top) {
      group.top = value;
      group.text = row.primary.text;
    }
    groups.set(row.agent, group);
  }
  const sorted = [...groups].sort(
    ([nameA, a], [nameB, b]) => b.count - a.count || nameA.localeCompare(nameB),
  );
  const rows = sorted.slice(0, SUB_AGENT_ROWS).map(([name, group]) => ({
    key: name,
    label: name,
    value: formatAquaNumber(group.count),
    share: group.count / total,
    trackLabel: `${formatAquaNumber(group.count)} of ${formatNounCount(total, "open insight")}`,
    ...(group.text
      ? {
          detail:
            model.unit === "reviewed"
              ? `Most seen insight: ${group.text} in sample`
              : `Highest impact ${group.text}`,
        }
      : {}),
    routerLink: ["/insights"],
    queryParams: { ...queryParams, subagent: name },
  }));
  return {
    rows,
    agentCount: sorted.length,
    hiddenCount: sorted.length - rows.length,
    moreQueryParams:
      sorted.length <= SUB_AGENT_GROUP_LIMIT
        ? { ...queryParams, group: "agent" }
        : queryParams,
  };
}

/**
 * The pass rate tile when no automatic investigation evaluated a trajectory
 * in the 31 days: the newest investigation of any kind that evaluated one.
 *
 * @param investigations - The newest finished investigations.
 * @param health - The answer of the health check; null when it gave none.
 * @returns The rate of that investigation with its kind and window; a
 *   dash when no investigation evaluated a trajectory, with the reason of the health
 *   check when monitoring is not fine. The reason of a "watching" verdict is
 *   a status note and explains nothing here.
 */
export function buildFallbackPassRateTile(
  investigations: readonly InvestigationListItem[],
  health: Pick<AmbientHealth, "verdict" | "reason"> | null,
): PassRateTile {
  const newest = newestFirst(investigations).find(
    (investigation) =>
      (investigation.counters?.trajectories_eval_passed ?? 0) +
        (investigation.counters?.trajectories_eval_failed ?? 0) >
      0,
  );
  if (!newest) {
    const reason =
      health && deriveAmbientVerdict(health.verdict).key !== "watching"
        ? health.reason?.trim()
        : "";
    return {
      label: PASS_RATE_LABEL,
      value: ABSENT,
      detail: reason || "No investigation has evaluated a trajectory yet",
      // A tile without a rate has the definition of the estimate.
      estimated: true,
    };
  }
  const trigger = TRIGGER_NAMES[resolveTriggerKind(newest)];
  const window = formatWindow(newest.window_start, newest.window_end);
  const estimated = hasEstimates(newest.counters);
  const sample = estimated ? "" : " · in the sample";
  return {
    label: PASS_RATE_LABEL,
    value: formatRate(computePassRate(newest)),
    detail: `${trigger} · ${window}${sample}`,
    estimated,
  };
}

/**
 * The detail line of the monitoring tile.
 *
 * @param health - The answer of the health check.
 * @param now - The clock, in milliseconds.
 * @returns The reason while monitoring is failing or overdue; otherwise the
 *   schedule in words, or how many investigations run now, and the last
 *   evaluation, with its kind when the schedule did not start it. An
 *   investigation that finished without a verdict is named as one that
 *   evaluated no trajectory.
 */
export function describeMonitoring(health: AmbientHealth, now: number): string {
  const reason = health.reason?.trim();
  // The verdict is compared as the tile shows it, whatever its case.
  const verdict = deriveAmbientVerdict(health.verdict).key;
  if ((verdict === "failing" || verdict === "overdue") && reason) {
    return reason;
  }
  const last = health.last_investigation;
  const finished = last?.finished_at ? Date.parse(last.finished_at) : NaN;
  const lastAge = Number.isFinite(finished)
    ? formatAquaDate(finished, "relative", now)
    : null;
  const hasVerdicts =
    (last?.trajectories_judged ?? 0) > 0 ||
    (last?.trajectories_judged == null && last?.pass_rate != null);
  const withoutVerdicts = `last investigation ${lastAge} evaluated no trajectory`;
  const parts: string[] = [];
  if (verdict === "disabled") {
    // The verdict "disabled" means that both automatic triggers are off:
    // the schedule and the one after a deployment.
    parts.push("Automatic investigations are paused");
    if (lastAge) {
      parts.push(hasVerdicts ? `last evaluation ${lastAge}` : withoutVerdicts);
    }
    return parts.join(" · ");
  }

  const running = (health.ongoing_investigations ?? []).filter(
    (investigation) =>
      IN_FLIGHT_STATUSES.includes(String(investigation.status).toLowerCase()),
  ).length;
  if (running > 0) {
    parts.push(`${formatAquaNumber(running)} running now`);
  } else if (normalizeCron(health.schedule ?? "")) {
    // A schedule of spaces only is no schedule. An expression without words
    // is shown as what it is.
    const schedule = normalizeCron(health.schedule ?? "");
    parts.push(
      formatSentenceCase(
        formatCronWords(schedule) ?? formatCronExpression(schedule),
      ),
    );
  }
  if (last && lastAge) {
    // The tile is about the schedule: the kind is named for an evaluation
    // the schedule did not start, as the trigger column marks those rows
    // only.
    const kind = resolveTriggerKind(last);
    const trigger =
      kind === "scheduled" ? "" : `, ${TRIGGER_NAMES[kind].toLowerCase()}`;
    parts.push(
      hasVerdicts ? `last evaluation ${lastAge}${trigger}` : withoutVerdicts,
    );
  }
  // Without a schedule the line starts with its last part: a capital too.
  return formatSentenceCase(parts.join(" · "));
}

/**
 * Counts the automatic investigations that failed since the last automatic
 * one with the status Done: from the newest row down to the first automatic
 * row that is done, with or without a verdict. A failure that means "no
 * data" is not a failure of the monitoring.
 *
 * @param investigations - The newest investigations of any kind.
 * @param now - The clock, in milliseconds.
 * @returns The count.
 */
export function countFailedSinceLastDone(
  investigations: readonly InvestigationListItem[],
  now: number,
): number {
  let failed = 0;
  for (const investigation of newestFirst(investigations)) {
    if (!isAmbient(investigation)) continue;
    const status = deriveInvestigationStatus(investigation, now).key;
    if (status === "done") break;
    if (status === "failed") failed += 1;
  }
  return failed;
}

/**
 * The link beside the monitoring verdict: what needs attention.
 *
 * @param stalled - Investigations that stopped reporting.
 * @param failed - Automatic investigations that failed since the last one
 *   that is done.
 * @returns The text, or null when both counts are zero. "Successful" is an
 *   investigation with the status Done, which is where the count stops.
 */
export function describeAttention(
  stalled: number,
  failed: number,
): string | null {
  if (stalled > 0 && failed > 0) {
    return `${formatAquaNumber(stalled)} stalled, ${formatAquaNumber(failed)} failed`;
  }
  if (stalled > 0) return `${formatAquaNumber(stalled)} stalled`;
  if (failed > 0) {
    return `${formatNounCount(failed, "investigation")} failed since the last successful one`;
  }
  return null;
}

/** The pass rate chart of the page. */
export interface RateChartModel {
  readonly heading: string;
  readonly bucketNoun: "Day" | "Week";
  readonly buckets: readonly RateBucket[];
  /** Column headers for the chart's table view (adds `Deployments` when any fall in the period). */
  readonly tableColumns: readonly string[];
  /** What each column holds, by its header. */
  readonly tableColumnTips: Readonly<Record<string, string>>;
  /** Days or weeks that have a pass rate. */
  readonly rateCount: number;
  /** True when the rates are estimates for all trajectories. */
  readonly estimated: boolean;
  /** Where the vertical axis starts: "40%" or "0%". */
  readonly startLabel: string;
  /** True when no two neighboring buckets have a rate: the chart would be
   *  dots without a line, and the table says more. */
  readonly openAsTable: boolean;
  /** True when the chart opens as a chart: its axis is then on screen. */
  readonly drawsAxis: boolean;
}

const RATE_TABLE_COLUMNS: readonly string[] = [
  "Pass rate",
  "Evaluated",
  "All trajectories",
];

/**
 * Lists what each column of the table view of the pass rate chart holds.
 *
 * @param weekly - Whether a row of the table is a week; a day otherwise.
 * @param estimated - Whether the pass rate is an estimate for all
 *   trajectories.
 * @returns The text of the hover card of each header, by its label.
 */
function listRateTableColumnTips(
  weekly: boolean,
  estimated: boolean,
): Readonly<Record<string, string>> {
  return {
    "Pass rate": describePassRate(estimated),
    Evaluated: "Sampled trajectories that got a verdict: passed or failed.",
    "All trajectories":
      "Trajectories in the windows of the automatic investigations, sampled or not.",
    Deployments: `Revisions of the agent deployed ${
      weekly ? "in the week" : "on the day"
    }, with the UTC time.`,
  };
}

function buildRateBucket(
  key: string,
  label: string,
  rows: readonly Day[],
  estimated: boolean,
  noun: string,
  deployments: readonly AgentDeployment[],
  includeDeployColumn: boolean,
): RateBucket {
  const isWeekly = noun === "week";
  const sum = (read: (row: Day) => number | undefined): number =>
    rows.reduce((total, row) => total + (read(row) ?? 0), 0);
  const evaluated = sum(sumVerdicts);
  const trajectories = sum((row) => row.trajectories_scanned);
  const deployMeta = buildBucketDeploymentFields(deployments, isWeekly);
  const cells = (rate: number | null): string[] => [
    formatRate(rate),
    formatAquaNumber(evaluated),
    formatAquaNumber(trajectories),
    ...(includeDeployColumn
      ? [formatDeploymentTableCell(deployments, isWeekly)]
      : []),
  ];

  if (rows.length === 0) {
    return {
      key,
      label,
      rate: null,
      // The rows are those of the automatic investigations: an investigation
      // a user started on the day is not in them.
      description: "no automatic investigation",
      cells: cells(null),
      ...deployMeta,
    };
  }
  const evaluatedRows = rows.filter((row) => sumVerdicts(row) > 0);
  if (evaluatedRows.length === 0) {
    return {
      key,
      label,
      rate: null,
      description: "no evaluated trajectories",
      cells: cells(null),
      ...deployMeta,
    };
  }
  const rateDays: RateDay[] = estimated
    ? evaluatedRows
        .filter((row) => sumEstimatedVerdicts(row) > 0)
        .map((row) => ({
          passed: row.estimated_trajectories_eval_passed ?? 0,
          failed: row.estimated_trajectories_eval_failed ?? 0,
        }))
    : evaluatedRows.map((row) => ({
        passed: row.trajectories_eval_passed,
        failed: row.trajectories_eval_failed,
      }));
  const rate = computeBucketRate(rateDays);
  if (rate === null) {
    return {
      key,
      label,
      rate,
      description: `no estimate that ${noun}`,
      cells: cells(null),
      ...deployMeta,
    };
  }
  const facts = [
    formatRate(rate),
    `${formatAquaNumber(evaluated)} evaluated of ${formatNounCount(trajectories, "trajectory")}`,
  ];
  return {
    key,
    label,
    rate,
    description: facts.join(" · "),
    cells: cells(rate),
    ...deployMeta,
  };
}

/**
 * Builds the buckets of the pass rate chart: one per UTC day of the period,
 * and one per UTC week when the period is longer than 31 days.
 *
 * @param rows - The per-day rows of the automatic investigations.
 * @param period - The days of the period.
 * @param now - The clock.
 * @param deployments - Observed agent deployments to place onto matching UTC
 *   day or week buckets.
 * @returns The chart. A bucket has a rate on a day with evaluated
 *   trajectories: from the
 *   estimates for all trajectories when any day of the period has them,
 *   otherwise from the sample.
 */
export function buildRateChart(
  rows: readonly Day[],
  period: OverviewPeriod,
  now: Date,
  deployments: readonly AgentDeployment[] = [],
): RateChartModel {
  const weekly = period > WINDOW_DAYS;
  const days = buildDayBuckets(rows, { span: period, now });
  const firstDay = days[0]?.key ?? "";
  const lastDay = days.at(-1)?.key ?? "";
  const estimated = days.some(
    (bucket) => bucket.row !== null && sumEstimatedVerdicts(bucket.row) > 0,
  );

  const deploysByDay = groupDeploymentsByDay(deployments, firstDay, lastDay);
  const hasDeployments = deploysByDay.size > 0;
  const tableColumns = hasDeployments
    ? [...RATE_TABLE_COLUMNS, "Deployments"]
    : RATE_TABLE_COLUMNS;

  const buckets = weekly
    ? buildWeekBuckets(rows, { span: period, now }).map((week) => {
        const weekEnd = shiftDay(week.key, 6) as string;
        const weekDeps: AgentDeployment[] = [];
        for (const [depDay, list] of deploysByDay) {
          if (depDay >= week.key && depDay <= weekEnd) {
            weekDeps.push(...list);
          }
        }
        weekDeps.sort((a, b) => a.deployed_at.localeCompare(b.deployed_at));
        return buildRateBucket(
          week.key,
          week.label,
          week.rows,
          estimated,
          "week",
          weekDeps,
          hasDeployments,
        );
      })
    : days.map((day) =>
        buildRateBucket(
          day.key,
          day.label,
          day.row ? [day.row] : [],
          estimated,
          "day",
          deploysByDay.get(day.key) ?? [],
          hasDeployments,
        ),
      );
  const rates = buckets.map((bucket) => bucket.rate);
  const rateCount = rates.filter((rate) => rate !== null).length;
  const hasLine = rates.some(
    (rate, index) => rate !== null && rates[index + 1] != null,
  );
  return {
    heading: weekly ? "Pass rate per week" : "Pass rate per day",
    bucketNoun: weekly ? "Week" : "Day",
    buckets,
    tableColumns,
    tableColumnTips: listRateTableColumnTips(
      weekly,
      estimated || rateCount === 0,
    ),
    rateCount,
    estimated,
    startLabel: resolveRateAxis(rates).startLabel,
    openAsTable: !hasLine,
    drawsAxis: hasLine,
  };
}

/**
 * The readout line of the chart at rest: the lowest rate of the period with
 * its day or week, or how many days or weeks have a pass rate when the chart
 * opens as a table. The rates of the two windows are in the tile of the pass
 * rate, so the line does not repeat them.
 *
 * @param chart - The chart of the period.
 * @param period - The days of the period.
 * @returns The facts, in reading order; none for a line that is flat.
 */
export function buildRateReadout(
  chart: RateChartModel,
  period: OverviewPeriod,
): readonly ReadoutFact[] {
  if (chart.openAsTable) {
    const count = formatNounCount(
      chart.rateCount,
      chart.bucketNoun === "Week" ? "week" : "day",
    );
    return [
      { label: "", value: `${count} with a pass rate in ${period} days` },
    ];
  }
  let lowest: { rate: number; label: string } | null = null;
  let highest: number | null = null;
  for (const bucket of chart.buckets) {
    if (bucket.rate === null) continue;
    if (lowest === null || bucket.rate < lowest.rate) {
      lowest = { rate: bucket.rate, label: bucket.label };
    }
    if (highest === null || bucket.rate > highest) highest = bucket.rate;
  }
  if (!lowest || formatRate(lowest.rate) === formatRate(highest)) return [];
  const where = chart.bucketNoun === "Week" ? "in" : "on";
  return [
    {
      label: "Lowest",
      value: `${formatRate(lowest.rate)} ${where} ${lowest.label}`,
    },
  ];
}

/**
 * The prompt that asks about the difference between "Now" and "Before". It
 * names the days of "Now": the page knows that their pass rate differs from
 * the days before, not on which day it changed.
 *
 * @param comparison - The windows and their rates.
 * @returns The question, such as "Why did the pass rate change in Dec 12–14?".
 */
export function buildChangePrompt(comparison: OverviewComparison): string {
  return `Why did the pass rate change ${formatInRange(comparison.windows.now.range)}?`;
}
