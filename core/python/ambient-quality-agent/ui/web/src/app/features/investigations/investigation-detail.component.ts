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

import { BreakpointObserver } from "@angular/cdk/layout";
import { ViewportScroller } from "@angular/common";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  linkedSignal,
  signal,
  viewChild,
} from "@angular/core";
import { takeUntilDestroyed, toSignal } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressBarModule } from "@angular/material/progress-bar";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import { ActivatedRoute, NavigationEnd, Router } from "@angular/router";
import { filter, map } from "rxjs";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import {
  buildInvestigationInsightsKey,
  buildInvestigationTrajectoriesKey,
  buildMetricTrendKey,
} from "../../data/query-keys";
import { CodeComponent } from "../../design/code.component";
import {
  DatatipDirective,
  type DatatipModel,
} from "../../design/datatip.directive";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import {
  type KpiItem,
  KpiStripComponent,
} from "../../design/kpi-strip.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { MarkdownComponent } from "../../design/markdown.component";
import { PageFrameComponent } from "../../design/page-frame.component";
import {
  type PipelineEntryKey,
  type PipelineEntryLink,
  PipelineFunnelComponent,
} from "../../design/pipeline-funnel.component";
import { AquaNumberPipe } from "../../design/pipes";
import { RawJsonComponent } from "../../design/raw-json.component";
import { ScrollRegionComponent } from "../../design/scroll-region.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import { ShareBarComponent } from "../../design/share-bar.component";
import { SparklineComponent } from "../../design/sparkline.component";
import { StatusDisplayComponent } from "../../design/status-display.component";
import { TipLabelComponent } from "../../design/tip-label.component";
import { TrajectoryLinkComponent } from "../../design/trajectory-link.component";
import { TriggerBadgeComponent } from "../../design/trigger-badge.component";
import { describeAlert } from "../../lib/alerts";
import { extractHeading } from "../../lib/aqa-markdown";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
  type Investigation,
  type InvestigationCounters,
  type InvestigationEvent,
  type InvestigationProgress,
} from "../../lib/aqua-types";
import { COUNTER_FIELDS, count } from "../../lib/counters";
import { dayKey } from "../../lib/day-buckets";
import { formatShare, hasEstimates } from "../../lib/estimates";
import { describeFailure, isNotFoundError } from "../../lib/failure";
import {
  formatAquaDate,
  formatAquaDuration,
  formatAquaNumber,
  formatNounCount,
  formatWindow,
  formatWindowSpan,
} from "../../lib/formatters";
import { POLL_INTERVAL_MS } from "../../lib/investigation-state";
import {
  ABSENT,
  buildInvestigationStats,
  computePassRate,
  describeNoCounts,
  describeProgress,
  extractCurrentProgress,
  extractReviewFocus,
  formatStalledHint,
  isCancellable,
  renderMemoryTruncatedText,
  renderScheduledText,
} from "../../lib/investigation-summary";
import { deriveInvestigationStatus } from "../../lib/status-display";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../../lib/table-sort";
import {
  computeTrajectoryCounts,
  type TrajectoryCounts,
} from "../../lib/trajectory-counts";
import {
  formatSentenceCase,
  formatShortTrajectoryId,
  shortenId,
} from "../../lib/utils";
import { CancelInvestigationService } from "../../shared/cancel-investigation.service";
import { InvestigationInsightsSectionComponent } from "./investigation-insights-section.component";
import { InvestigationTrajectoriesComponent } from "./investigation-trajectories.component";
import {
  buildMetricTrends,
  buildMetricTrendWindow,
  type MetricTrend,
  type MetricTrends,
} from "./metric-trend";
import {
  loadWholeInvestigationList,
  type WholeInvestigationList,
} from "./table-page";

const KIND_LABEL: Readonly<Record<string, string>> = {
  local: "Python, local",
  remote: "Python, evaluation service",
  judged: "LLM judge",
  predefined: "Predefined",
  refused: "Refused",
};

/** The stages of an investigation and the counters each one writes, in the
 *  order the investigation runs them. */
const COUNTER_STAGES: readonly {
  readonly name: string;
  readonly keys: readonly (keyof InvestigationCounters)[];
}[] = [
  { name: "Trajectories", keys: ["trajectories_scanned"] },
  {
    name: "Sample",
    keys: [
      "trajectories_ingested",
      "trajectories_ingested_partial",
      "trajectories_ingested_failed",
      "trajectories_unread",
    ],
  },
  {
    name: "Evaluation",
    keys: [
      "trajectories_evaluated",
      "trajectories_eval_passed",
      "trajectories_eval_failed",
      "trajectories_eval_errored",
      "estimated_trajectories_eval_passed",
      "estimated_trajectories_eval_failed",
      "trajectories_evaluated_with_risk_signals",
    ],
  },
  {
    name: "Verdicts and findings",
    keys: [
      "rubrics_generated",
      "findings_generated",
      "findings_errored",
      "findings_unclustered",
    ],
  },
  {
    name: "Insights",
    keys: [
      "clusters_created",
      "clusters_verified",
      "clusters_rejected",
      "clusters_verify_skipped",
      "clusters_verify_failed",
      "insights_created",
      "insights_recurring",
    ],
  },
];

/** Reads an identifier as a label: "eval_multi_turn" becomes "Eval multi turn". */
function formatKeyLabel(key: string): string {
  return formatSentenceCase(key.replace(/[_\s]+/g, " ").trim());
}

/** A whole percent of a part in a total that is above zero. */
function formatPercent(part: number, total: number): string {
  return formatAquaNumber(part / total, "percent");
}

interface CounterRow {
  readonly key: string;
  readonly label: string;
  readonly tip: DatatipModel;
  readonly value: number;
}

interface CounterGroup {
  readonly name: string;
  readonly rows: readonly CounterRow[];
}

interface MetricRow {
  readonly name: string;
  /** The row that sums the built-in evaluation, drawn before the others. */
  readonly builtIn: boolean;
  /** The line under the name: what kind of metric it is, and whether it
   *  calls a model. */
  readonly kindLabel: string;
  /** The icon of the kind: the agent mark for a metric a model judges, code
   *  for a metric a function computes. */
  readonly kindIcon: string;
  readonly expected: string;
  /** Names in the code font, for the built-in row. */
  readonly expectedNames: readonly string[];
  readonly passAt: string;
  /** Null for a metric without recorded outcomes. */
  readonly share: number | null;
  readonly shareText: string;
  readonly shareLabel: string;
  readonly passed: string;
  readonly failed: string;
  readonly failedCount: number;
  readonly errored: string;
  /** What the columns sort by: null for a value the row does not have. */
  readonly sortValues: {
    readonly passAt: number | null;
    readonly passed: number | null;
    readonly failed: number | null;
    readonly errored: number | null;
  };
}

/** A metric of the library that the investigation did not run, and why. */
interface MetricNotRun {
  readonly name: string;
  readonly reason: string;
}

type MetricColumn =
  | "name"
  | "expected"
  | "passAt"
  | "share"
  | "passed"
  | "failed"
  | "errored";

type MetricSort = TableSort<MetricColumn>;

/** A column of the metrics table: one that sorts, or the line of the last
 *  days, which has no order. */
type MetricTableColumn = MetricColumn | "trend";

/** The order the rows are built in: most failures first. */
const DEFAULT_METRIC_SORT: MetricSort = { active: "share", direction: "desc" };

/** The words of a column in the sentence that names the order: the header
 *  of the column in lower case, as in its sort description. */
const METRIC_COLUMN_WORDS: Readonly<Record<MetricColumn, string>> = {
  name: "metric",
  expected: "expects",
  passAt: "pass threshold",
  share: "share failed",
  passed: "passed",
  failed: "failed",
  errored: "errors",
};

/** The columns of words; the others hold numbers. */
const WORD_METRIC_COLUMNS: ReadonlySet<MetricColumn> = new Set([
  "name",
  "expected",
]);

/** Names an order of the metrics: its column and its direction. */
function describeMetricOrder(sort: MetricSort): string {
  const ascending = sort.direction === "asc";
  const direction = WORD_METRIC_COLUMNS.has(sort.active)
    ? ascending
      ? "A to Z"
      : "Z to A"
    : ascending
      ? "lowest first"
      : "highest first";
  return `by ${METRIC_COLUMN_WORDS[sort.active]}, ${direction}`;
}

/** Compares two metric rows for a sorted column. */
function compareMetricRows(
  a: MetricRow,
  b: MetricRow,
  column: MetricColumn,
  dir: 1 | -1,
): number {
  switch (column) {
    case "name":
      return compareText(a.name, b.name, dir);
    case "expected":
      return compareText(
        a.expected === ABSENT ? "" : a.expected,
        b.expected === ABSENT ? "" : b.expected,
        dir,
      );
    case "share":
      return compareNullableNumber(a.share, b.share, dir);
    default:
      return compareNullableNumber(
        a.sortValues[column],
        b.sortValues[column],
        dir,
      );
  }
}

const METRIC_COLUMNS: readonly MetricTableColumn[] = [
  "name",
  "expected",
  "passAt",
  "share",
  "passed",
  "failed",
  "errored",
];

/** Every column, with the line of the last days after the rate it draws. */
const TREND_METRIC_COLUMNS: readonly MetricTableColumn[] = [
  "name",
  "expected",
  "passAt",
  "share",
  "trend",
  "passed",
  "failed",
  "errored",
];

const NO_METRIC_TRENDS: MetricTrends = { byName: new Map(), builtIn: null };

const PHONE_QUERY = "(max-width: 599px)";

/** The icons of the two kinds of metric: one a model judges, one a function
 *  computes. */
const JUDGED_ICON = "smart_toy";
const COMPUTED_ICON = "code";

/** How long an expansion panel takes to reach its open height: the medium
 *  duration of the motion tokens. */
const PANEL_OPEN_MS = 400;

/** The narrowest region for each column set of the metrics table. Every
 *  column measures 844px with each name of "Expects" unbroken, the line of
 *  the last days takes 112px more, and the narrow set measures 517px. */
const METRICS_TREND_REGION_PX = 960;
const METRICS_WIDE_REGION_PX = 848;
const METRICS_NARROW_REGION_PX = 520;

/** In a region without room for every column the two widest are left out. */
const NARROW_METRIC_COLUMNS: readonly MetricTableColumn[] = [
  "name",
  "passAt",
  "passed",
  "failed",
  "errored",
];

/** On a phone, and in a region without room for the narrow set: which
 *  metric fails most, without a sideways scroll. */
const COMPACT_METRIC_COLUMNS: readonly MetricTableColumn[] = [
  "name",
  "failed",
  "passed",
];

interface NarrativeEntry {
  readonly key: string;
  readonly heading: string;
  readonly source: string | null;
  readonly createdAt: string;
  readonly body: string;
}

/** A piece of the summary sentence; `strong` marks the figure a reader
 *  looks for first. */
interface SentencePart {
  readonly text: string;
  readonly strong?: boolean;
}

interface Notice {
  readonly tone: "error" | "warning" | "neutral";
  readonly icon: "error" | "warning" | "info";
  readonly title: string | null;
  readonly body: string | null;
  /** The raw text of an error keeps the code font. */
  readonly bodyIsCode: boolean;
}

/** What the page shows for the status of its investigation. One layout:
 *  every status fills the same blocks or leaves them out. */
interface StatusLayout {
  readonly notice: Notice | null;
  readonly sentence: readonly SentencePart[];
  readonly progress: InvestigationProgress | null;
  readonly coverage: TrajectoryCounts | null;
  /** Whether the insights block is on the page at all. */
  readonly showInsights: boolean;
  /** Its sentence without rows; null leaves the block out until it has one. */
  readonly insightsEmptyText: string | null;
  /** Whether "No metric was run." stands in for an empty metrics table. */
  readonly showMetricsEmpty: boolean;
  readonly showMetrics: boolean;
  /** Whether the counters and the log are offered beside the raw record. */
  readonly showDetailPanels: boolean;
}

function buildReadSentence(counts: TrajectoryCounts): SentencePart[] {
  // "Held", not "read": AQuA reads the sampled trajectories only, and a
  // sample can have trajectories that were left unread.
  const held = `The window held ${formatNounCount(counts.trajectories, "trajectory")}.`;
  if (counts.evaluated === 0) {
    return [{ text: `${held} None was evaluated.` }];
  }
  if (counts.trajectories === 0) {
    return [
      {
        text: `Evaluated ${formatNounCount(counts.evaluated, "trajectory")}.`,
      },
    ];
  }
  // A share of the trajectories, as the tile beside it prints it: a small
  // sample of a large window is "<0.1%", not "0%".
  const share = formatShare(counts.evaluated / counts.trajectories);
  return [
    {
      text: `${held} ${formatAquaNumber(counts.evaluated)} ${counts.evaluated === 1 ? "was" : "were"} evaluated (${share}).`,
    },
  ];
}

function buildDoneSentence(
  investigation: Investigation,
  counts: TrajectoryCounts,
): SentencePart[] {
  const counters = investigation.counters;
  if (counts.evaluated === 0 && counts.lost.evaluationError > 0) {
    return [
      {
        text: `The window held ${formatNounCount(counts.trajectories, "trajectory")}. ${counts.lost.evaluationError === 1 ? "The only evaluation" : `All ${formatNounCount(counts.lost.evaluationError, "evaluation")}`} ended in an evaluation error, so there is no pass rate.`,
      },
    ];
  }
  const parts = buildReadSentence(counts);
  if (counts.evaluated === 0) return parts;

  const sample = `${formatAquaNumber(counts.passed)} of ${formatAquaNumber(counts.evaluated)} passed (${formatPercent(counts.passed, counts.evaluated)})`;
  const estimatedPassed = count(counters?.estimated_trajectories_eval_passed);
  const estimatedTotal =
    estimatedPassed + count(counters?.estimated_trajectories_eval_failed);
  if (hasEstimates(counters) && estimatedTotal > 0) {
    const estimate = formatPercent(estimatedPassed, estimatedTotal);
    const differs = estimate !== formatPercent(counts.passed, counts.evaluated);
    parts.push({ text: " Pass rate " }, { text: estimate, strong: true });
    // One rate is said once: when the estimate and the sample agree, the
    // counts follow it without a second percent.
    parts.push({
      text: differs
        ? ` for all trajectories; in the evaluated sample, ${sample}, because trajectories with risk signals are sampled more often.`
        : `: ${formatAquaNumber(counts.passed)} of ${formatNounCount(counts.evaluated, "evaluated trajectory")} passed.`,
    });
  } else {
    parts.push({
      text: ` In the evaluated sample, ${sample}. An estimate for all trajectories is not available.`,
    });
  }

  const created = count(counters?.insights_created);
  const seen = created + count(counters?.insights_recurring);
  if (seen > 0) {
    parts.push(
      { text: " " },
      {
        text: `${formatNounCount(seen, "insight")} seen, ${formatAquaNumber(created)} new.`,
        strong: true,
      },
    );
  }
  return parts;
}

/**
 * The sentence of the insights block when the list has no row for the
 * investigation. The counters may still say that insights were seen: the
 * block then says where they went, so it never contradicts the summary.
 */
function describeNoInsightRows(investigation: Investigation): string {
  const counters = investigation.counters;
  const seen =
    count(counters?.insights_created) + count(counters?.insights_recurring);
  if (seen === 0) return "No insight was seen in this investigation.";
  const counted =
    seen === 1
      ? "1 insight was seen in this investigation. It is not in the list now"
      : `${formatAquaNumber(seen)} insights were seen in this investigation. None of them is in the list now`;
  return `${counted}: an insight leaves the list when it is merged or dismissed.`;
}

function buildStatusLayout(
  investigation: Investigation,
  now: number,
): StatusLayout {
  const statusKey = deriveInvestigationStatus(investigation, now).key;
  const counts = computeTrajectoryCounts(investigation.counters);
  const hasCounts = buildInvestigationStats(investigation) !== null;
  const coverage = hasCounts && counts.trajectories > 0 ? counts : null;
  const base: StatusLayout = {
    notice: null,
    sentence: [],
    progress: null,
    coverage: null,
    showInsights: false,
    insightsEmptyText: null,
    showMetricsEmpty: false,
    showMetrics: false,
    showDetailPanels: true,
  };
  const error = investigation.error?.trim() || null;

  switch (statusKey) {
    case "scheduled":
      return {
        ...base,
        // Every time of the page is in UTC.
        sentence: [
          { text: renderScheduledText(investigation, now, "UTC") ?? "" },
        ],
        showDetailPanels: false,
      };
    case "running":
    case "pending": {
      const progress = extractCurrentProgress(investigation, now);
      return {
        ...base,
        progress,
        sentence: progress ? [] : [{ text: describeNoCounts(investigation) }],
        showInsights: true,
        insightsEmptyText: "Insights appear when the investigation finishes.",
      };
    }
    case "stalled":
      return {
        ...base,
        notice: {
          tone: "warning",
          icon: "warning",
          title: "This investigation appears stalled",
          body: formatStalledHint(investigation, now),
          bodyIsCode: false,
        },
        // The helper for an investigation in flight returns nothing for a
        // stalled one, whose last report is still what it reached.
        progress: investigation.progress ?? null,
        showInsights: true,
        insightsEmptyText: "Insights appear when the investigation finishes.",
      };
    case "no-data": {
      const failure = describeFailure(error);
      return {
        ...base,
        notice: {
          tone: "neutral",
          icon: "info",
          title: failure.cause,
          body: failure.hint ?? null,
          bodyIsCode: false,
        },
        // An agent without telemetry is a state: the investigation did not
        // fail, whatever its record says.
        sentence: [
          {
            text: describeNoCounts({
              ...investigation,
              status: "done",
              error: null,
            }),
          },
        ],
      };
    }
    case "skipped":
      return {
        ...base,
        notice: error
          ? {
              tone: "neutral",
              icon: "info",
              title: null,
              body: error,
              bodyIsCode: false,
            }
          : null,
        // The reason of a skipped investigation is in its error field: it
        // did not fail.
        sentence: [
          { text: describeNoCounts({ ...investigation, error: null }) },
        ],
      };
    case "failed":
    case "cancelled":
      return {
        ...base,
        notice:
          statusKey === "failed"
            ? {
                tone: "error",
                icon: "error",
                title: "This investigation failed",
                body: error,
                bodyIsCode: true,
              }
            : null,
        sentence: hasCounts
          ? buildReadSentence(counts)
          : [
              {
                text: `${describeNoCounts(investigation)} Without counts this window has no pass rate.`,
              },
            ],
        coverage,
        showInsights: true,
        showMetrics: true,
      };
    default: {
      // Done, and any status the server may add: a settled investigation.
      const notice: Notice | null = error
        ? {
            tone: "error",
            icon: "error",
            title: "This investigation ended with an error",
            body: error,
            bodyIsCode: true,
          }
        : null;
      if (!hasCounts || (counts.trajectories === 0 && counts.evaluated === 0)) {
        return {
          ...base,
          notice,
          sentence: [{ text: "No trajectories in this window." }],
        };
      }
      return {
        ...base,
        notice,
        sentence: buildDoneSentence(investigation, counts),
        coverage,
        showInsights: true,
        insightsEmptyText: describeNoInsightRows(investigation),
        showMetrics: true,
        showMetricsEmpty: true,
      };
    }
  }
}

const PREFIXED_TRAJECTORY_RE =
  /(?<![/[(\w`])((?:case|traj|trace|session|conv|run)-[A-Za-z0-9_-]+)\b/g;

const CONTEXT_TRAJECTORY_RE =
  /(\b(?:trajector(?:y|ies)|cases?|trace_ids?|session_ids?)\s*(?:ids?\s*)?:\s*)([A-Za-z0-9_./-]*[A-Za-z0-9_-](?:\s*,\s*[A-Za-z0-9_./-]*[A-Za-z0-9_-])*)/gi;

const CODE_OR_LINK_SPLIT_RE = /(```[\s\S]*?```|\[[^\]]+\]\([^)]+\))/g;

function looksLikeTrajectoryToken(token: string): boolean {
  if (token.length < 3) return false;
  return /[0-9]/.test(token) || /[-_/]/.test(token);
}

/**
 * Turns bare trajectory identifiers in workflow narrative prose into clickable
 * Markdown links to `/investigations/:id/trajectories/:trajId` while leaving
 * fenced code blocks and existing Markdown links untouched.
 *
 * Args:
 *   markdown: Raw narrative markdown body.
 *   investigationId: Owning investigation identifier.
 *
 * Returns:
 *   Markdown with trajectory identifiers linked.
 */
export function linkNarrativeTrajectories(
  markdown: string,
  investigationId: string,
): string {
  const encodedInv = encodeURIComponent(investigationId);
  const toLink = (id: string) =>
    `[${formatShortTrajectoryId(id)}](/investigations/${encodedInv}/trajectories/${encodeURIComponent(id)})`;

  const applyToProse = (
    text: string,
    transform: (chunk: string) => string,
  ): string =>
    text
      .split(CODE_OR_LINK_SPLIT_RE)
      .map((chunk, idx) => (idx % 2 === 1 ? chunk : transform(chunk)))
      .join("");

  // A word of prose such as "case-sensitive" or "run-time" has the prefix
  // of an identifier and no digit: only a token with a digit is a link.
  let result = applyToProse(markdown, (chunk) =>
    chunk.replace(PREFIXED_TRAJECTORY_RE, (id: string) =>
      /[0-9]/.test(id) ? toLink(id) : id,
    ),
  );

  result = applyToProse(result, (chunk) =>
    chunk.replace(
      CONTEXT_TRAJECTORY_RE,
      (_full, prefix: string, list: string) => {
        const linked = list.replace(/[A-Za-z0-9_./-]+/g, (token) =>
          looksLikeTrajectoryToken(token) ? toLink(token) : token,
        );
        return `${prefix}${linked}`;
      },
    ),
  );

  return result;
}

/**
 * The page of one investigation (`/investigations/:investigationId`): what
 * went wrong, what it did, which insights it saw, which metric fails most,
 * and the details in closed panels.
 */
@Component({
  selector: "aqua-investigation-detail",
  imports: [
    AquaNumberPipe,
    CodeComponent,
    TrajectoryLinkComponent,
    DatatipDirective,
    EmptyStateComponent,
    ErrorStateComponent,
    InvestigationTrajectoriesComponent,
    InvestigationInsightsSectionComponent,
    KpiStripComponent,
    LoadingStateComponent,
    MarkdownComponent,
    MatButtonModule,
    MatExpansionModule,
    MatIconModule,
    MatProgressBarModule,
    MatSortModule,
    MatTableModule,
    MatTooltipModule,
    PageFrameComponent,
    PipelineFunnelComponent,
    RawJsonComponent,
    ScrollRegionComponent,
    SectionSheetComponent,
    ShareBarComponent,
    SparklineComponent,
    StatusDisplayComponent,
    TipLabelComponent,
    TriggerBadgeComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-page-frame
      backLink="/investigations"
      [backQueryParams]="agentQueryParams()"
      backLabel="Investigations"
      [heading]="'Investigation ' + formatShortId(investigationId())"
      [subtitle]="pageSubtitle()"
      [refreshable]="true"
      [refreshing]="queryRef.isFetching()"
      refreshTooltip="Refresh investigation"
      (refresh)="refresh()"
    >
      @if (investigation(); as inv) {
        <div aquaPageActions class="header-actions">
          <aqua-status-display [status]="deriveStatus(inv)" />
          <aqua-trigger-badge [investigation]="inv" />
          @if (!viewerMode() && canCancel(inv)) {
            <button
              type="button"
              matButton="outlined"
              (click)="confirmCancel(inv)"
            >
              <mat-icon matButtonIcon svgIcon="stop" aria-hidden="true" />
              <span>Cancel investigation</span>
            </button>
          }
        </div>
      }

      @if (queryRef.loading()) {
        <aqua-loading-state
          [label]="'Loading the investigation ' + formatShortId(investigationId()) + '…'"
          [rows]="4"
        />
      } @else if (isNotFound()) {
        <aqua-section-sheet>
          <aqua-empty-state
            heading="Investigation not found"
            [description]="
              'No investigation with ID ' +
              investigationId() +
              ' exists for this agent.'
            "
            icon="science"
          />
        </aqua-section-sheet>
      } @else if (queryRef.error(); as err) {
        <aqua-error-state
          leadIn="Couldn't load the investigation"
          placement="page"
          [error]="err"
          (retry)="refresh()"
        />
      }
      <!-- A read that fails keeps the investigation the page holds: the
           failure stands above it. -->
      @if (investigation(); as inv) {
        @if (layout(); as view) {
          @if (view.notice; as notice) {
            <div
              class="aqua-notice"
              [class.aqua-notice-error]="notice.tone === 'error'"
              [class.aqua-notice-warning]="notice.tone === 'warning'"
              [class.aqua-notice-neutral]="notice.tone === 'neutral'"
              [attr.role]="notice.tone === 'error' ? 'alert' : 'status'"
            >
              <mat-icon
                class="aqua-notice-icon"
                [svgIcon]="notice.icon"
                aria-hidden="true"
              />
              <div class="aqua-notice-copy">
                @if (notice.title; as title) {
                  <p class="aqua-notice-title">{{ title }}</p>
                }
                @if (notice.body; as body) {
                  <p
                    class="aqua-notice-body"
                                        [class.aqua-mono]="notice.bodyIsCode"
                  >
                    {{ body }}
                  </p>
                }
              </div>
            </div>
          }

          @if (memoryTruncatedText(); as memText) {
            <div class="aqua-notice aqua-notice-warning" role="status">
              <mat-icon
                class="aqua-notice-icon"
                svgIcon="warning"
                aria-hidden="true"
              />
              <div class="aqua-notice-copy">
                <p class="aqua-notice-title">Part of the sample was left unread</p>
                <p class="aqua-notice-body">{{ memText }}</p>
              </div>
            </div>
          }

          @if (summaryKpis().length > 0) {
            <aqua-kpi-strip
              ariaLabel="Investigation summary"
              [items]="summaryKpis()"
            />
          }

          @if (
            view.sentence.length > 0 || view.progress || hasRequestLines()
          ) {
            <aqua-section-sheet data-tour="investigation-header">
              <div class="summary">
                @if (view.progress; as prog) {
                  <div class="progress-panel">
                    <div class="progress-head">
                      <span class="progress-stage">{{ prog.stage }}</span>
                      <span class="muted">{{ describeProgress(prog) }}</span>
                    </div>
                    @if (prog.total && prog.total > 0) {
                      <mat-progress-bar
                        mode="determinate"
                        [value]="computeProgressPercent(prog.evaluated, prog.total)"
                        [attr.aria-label]="buildProgressLabel(prog.stage)"
                      />
                    } @else {
                      <mat-progress-bar
                        mode="indeterminate"
                        [attr.aria-label]="buildProgressLabel(prog.stage)"
                      />
                    }
                    <p class="muted">
                      The full counts are recorded when the investigation
                      finishes.
                    </p>
                  </div>
                } @else if (view.sentence.length > 0) {
                  <p class="summary-sentence">
                    @for (part of view.sentence; track $index) {
                      @if (part.strong) {
                        <strong>{{ part.text }}</strong>
                      } @else {
                        <!-- An element, so no space of the template stands
                             between a figure and the colon after it. -->
                        <span>{{ part.text }}</span>
                      }
                    }
                  </p>
                }

                @if (view.coverage) {
                  <aqua-pipeline-funnel
                    [counters]="inv.counters"
                    [showReadout]="false"
                    [showInsights]="false"
                    [entryLinks]="pipelineLinks()"
                  />
                }

                @if (hasRequestLines()) {
                  <div class="request-lines">
                    <aqua-trajectory-link
                      [investigation]="inv"
                      [agentKey]="agentKey()"
                      [viewerMode]="viewerMode()"
                    />
                    @if (reviewFocus(); as focus) {
                      <p class="focus-line">
                        <span class="muted">Evaluation focus:</span>
                        <span class="meta-strong">{{ focus }}</span>
                      </p>
                    }
                    @if (alertText(); as alert) {
                      <p class="focus-line">
                        <span class="muted">Alert raised:</span>
                        <span class="meta-strong">{{ alert }}</span>
                      </p>
                    }
                    @if (selectorSql(); as sql) {
                      <div class="sql-block">
                        <p class="group-label">Selector SQL</p>
                        <aqua-code [code]="sql" language="sql" [maxLines]="60" />
                      </div>
                    }
                  </div>
                }
              </div>
            </aqua-section-sheet>
          }

          @if (view.showInsights) {
            <aqua-investigation-insights-section
              id="insights-seen"
              [investigationId]="inv.investigation_id"
              [windowRange]="windowRange()"
              [trajectories]="trajectoriesInWindow()"
              [day]="investigationDay()"
              [emptyText]="view.insightsEmptyText"
            />
          }

          @if (
            view.showMetrics &&
            (metricRows().length > 0 || metricsNotRun().length > 0)
          ) {
            <aqua-section-sheet
              id="metrics"
              heading="Metrics"
              [headingTip]="metricsHeadingTip()"
              padding="flush"
            >
              @if (metricRows().length > 0) {
              <aqua-scroll-region label="Metrics">
                <table
                  mat-table
                  matSort
                  [dataSource]="sortedMetricRows()"
                  class="aqua-table data-table"
                  [class.data-table-compact]="
                    metricColumns() === compactMetricColumns
                  "
                  [matSortActive]="activeMetricSort().active"
                  [matSortDirection]="activeMetricSort().direction"
                  matSortDisableClear
                  (matSortChange)="onMetricSortChange($event)"
                  aria-label="Metrics"
                >
                  <ng-container matColumnDef="name">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="name"
                      start="asc"
                      sortActionDescription="Sort by metric"
                      [aquaDatatip]="metricHeaderTips.name"
                      [aquaDatatipAnchor]="metricHead"
                    >
                      <span #metricHead class="aqua-tip-trigger">Metric</span>
                    </th>
                    <td mat-cell *matCellDef="let row">
                      <div class="metric-cell">
                        <span class="metric-line">
                          <span
                            class="metric-name"
                            [class.aqua-mono]="!row.builtIn"
                            >{{ row.name }}</span
                          >
                        </span>
                        <span class="sub-line aqua-kind-line">
                          <span class="aqua-icon-slot" aria-hidden="true">
                            <mat-icon
                              class="aqua-kind-icon"
                              [svgIcon]="row.kindIcon"
                              aria-hidden="true"
                            />
                          </span>
                          <span>{{ row.kindLabel }}</span>
                        </span>
                      </div>
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="expected">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="expected"
                      start="asc"
                      sortActionDescription="Sort by expects"
                      [aquaDatatip]="metricHeaderTips.expected"
                      [aquaDatatipAnchor]="expectsHead"
                    >
                      <span #expectsHead class="aqua-tip-trigger">Expects</span>
                    </th>
                    <td mat-cell *matCellDef="let row" class="cell-muted">
                      @if (row.expectedNames.length > 0) {
                        <span class="aqua-mono expected-names">{{
                          row.expectedNames.join(", ")
                        }}</span>
                      } @else {
                        {{ row.expected }}
                      }
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="passAt">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="passAt"
                      start="desc"
                      arrowPosition="before"
                      sortActionDescription="Sort by pass threshold"
                      class="num-col"
                      [aquaDatatip]="metricHeaderTips.passAt"
                      [aquaDatatipAnchor]="passAtHead"
                      aquaDatatipAlign="end"
                    >
                      <span #passAtHead class="aqua-tip-trigger">Pass threshold</span>
                    </th>
                    <td
                      mat-cell
                      *matCellDef="let row"
                      class="num-col cell-muted aqua-tabular"
                    >
                      {{ row.passAt }}
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="share">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="share"
                      start="desc"
                      sortActionDescription="Sort by share failed"
                      class="share-col"
                      [aquaDatatip]="metricHeaderTips.share"
                      [aquaDatatipAnchor]="shareHead"
                    >
                      <span #shareHead class="aqua-tip-trigger">Share failed</span>
                    </th>
                    <td mat-cell *matCellDef="let row" class="share-col">
                      @if (row.share !== null) {
                        <div class="share-cell">
                          <aqua-share-bar
                            class="share-bar"
                            [share]="row.share"
                            [label]="row.shareLabel"
                          />
                          <span class="share-pct aqua-tabular">{{
                            row.shareText
                          }}</span>
                        </div>
                      } @else {
                        <span class="cell-muted">{{ absent }}</span>
                      }
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="trend">
                    <!-- A header that does not sort has no button, so its
                         label is the keyboard stop that opens its card. -->
                    <th mat-header-cell *matHeaderCellDef class="trend-col">
                      <aqua-tip-label
                        label="Last 14 days"
                        [tip]="trendHeaderTip"
                      />
                    </th>
                    <td
                      #trendCell
                      mat-cell
                      *matCellDef="let row"
                      class="trend-col"
                    >
                      @if (resolveTrend(row); as trend) {
                        <span
                          class="trend-cell"
                          [aquaDatatip]="trend.datatip"
                          [aquaDatatipAnchor]="trendCell"
                        >
                          <aqua-sparkline
                            [values]="trend.values"
                            [label]="trend.label"
                          />
                        </span>
                      }
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="passed">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="passed"
                      start="desc"
                      arrowPosition="before"
                      sortActionDescription="Sort by passed"
                      class="num-col"
                      [aquaDatatip]="metricHeaderTips.passed"
                      [aquaDatatipAnchor]="passedHead"
                      aquaDatatipAlign="end"
                    >
                      <span #passedHead class="aqua-tip-trigger">Passed</span>
                    </th>
                    <td
                      mat-cell
                      *matCellDef="let row"
                      class="num-col aqua-tabular"
                    >
                      {{ row.passed }}
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="failed">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="failed"
                      start="desc"
                      arrowPosition="before"
                      sortActionDescription="Sort by failed"
                      class="num-col"
                      [aquaDatatip]="metricHeaderTips.failed"
                      [aquaDatatipAnchor]="failedHead"
                      aquaDatatipAlign="end"
                    >
                      <span #failedHead class="aqua-tip-trigger">Failed</span>
                    </th>
                    <td
                      mat-cell
                      *matCellDef="let row"
                      class="num-col aqua-tabular"
                    >
                      {{ row.failed }}
                    </td>
                  </ng-container>
                  <ng-container matColumnDef="errored">
                    <th
                      mat-header-cell
                      *matHeaderCellDef
                      mat-sort-header="errored"
                      start="desc"
                      arrowPosition="before"
                      sortActionDescription="Sort by errors"
                      class="num-col"
                      [aquaDatatip]="metricHeaderTips.errored"
                      [aquaDatatipAnchor]="erroredHead"
                      aquaDatatipAlign="end"
                    >
                      <span #erroredHead class="aqua-tip-trigger">Errors</span>
                    </th>
                    <td
                      mat-cell
                      *matCellDef="let row"
                      class="num-col cell-muted aqua-tabular"
                    >
                      {{ row.errored }}
                    </td>
                  </ng-container>
                  <tr
                    mat-header-row
                    *matHeaderRowDef="metricColumns()"
                    class="head-row"
                  ></tr>
                  <tr
                    mat-row
                    *matRowDef="let row; columns: metricColumns()"
                  ></tr>
                </table>
              </aqua-scroll-region>
              }
              @if (metricsNotRun().length > 0) {
                <p
                  class="not-run-line"
                  [class.not-run-line-alone]="metricRows().length === 0"
                >
                  Not run:
                  @for (metric of metricsNotRun(); track metric.name) {
                    <span class="aqua-mono">{{ metric.name }}</span>
                    ({{ metric.reason }})
                    @if (!$last) {
                      <span aria-hidden="true"> · </span>
                    }
                  }
                </p>
              }
            </aqua-section-sheet>
          } @else if (view.showMetricsEmpty) {
            <aqua-section-sheet id="metrics" heading="Metrics">
              <p class="aqua-empty-line">{{ noMetricsText() }}</p>
            </aqua-section-sheet>
          }

          <div class="panels">
            @if (view.showDetailPanels && listedCount() > 0) {
              <mat-expansion-panel
                id="trajectories"
                [expanded]="trajectoriesOpen()"
                (opened)="trajectoriesOpen.set(true)"
                (closed)="trajectoriesOpen.set(false)"
              >
                <mat-expansion-panel-header>
                  <mat-panel-title>Trajectories&ngsp;</mat-panel-title>
                  <mat-panel-description>
                    {{ trajectoriesDescription() }}
                  </mat-panel-description>
                </mat-expansion-panel-header>
                <ng-template matExpansionPanelContent>
                  <aqua-investigation-trajectories
                    [investigationId]="inv.investigation_id"
                  />
                </ng-template>
              </mat-expansion-panel>
            }

            @if (view.showDetailPanels && hasStageCounters()) {
              <mat-expansion-panel
                id="counters"
                [expanded]="countersOpen()"
                (opened)="countersOpen.set(true)"
                (closed)="countersOpen.set(false)"
              >
                <mat-expansion-panel-header>
                  <mat-panel-title>Counters by stage&ngsp;</mat-panel-title>
                  <mat-panel-description>
                    every counter that is not zero
                  </mat-panel-description>
                </mat-expansion-panel-header>
                <ng-template matExpansionPanelContent>
                  <div class="counter-groups">
                    <section class="counter-group">
                      <h3 class="group-label">Investigation</h3>
                      <dl class="counters-grid">
                        @for (fact of recordFacts(); track fact.label) {
                          <div class="counter-cell">
                            <dt class="counter-label">{{ fact.label }}</dt>
                            <dd
                              class="counter-value aqua-tabular"
                              [matTooltip]="fact.detail ?? ''"
                              [matTooltipDisabled]="!fact.detail"
                            >
                              {{ fact.value }}
                            </dd>
                          </div>
                        }
                      </dl>
                    </section>
                    @for (group of counterGroups(); track group.name) {
                      <section class="counter-group">
                        <h3 class="group-label">{{ group.name }}</h3>
                        <dl class="counters-grid">
                          @for (row of group.rows; track row.key) {
                            <div
                              class="counter-cell"
                              [class.counter-zero]="row.value === 0"
                            >
                              <dt class="counter-label">
                                <aqua-tip-label
                                  [label]="row.label"
                                  [tip]="row.tip"
                                />
                              </dt>
                              <dd class="counter-value aqua-tabular">
                                {{ row.value | aquaNumber }}
                              </dd>
                            </div>
                          }
                        </dl>
                      </section>
                    }
                    @if (zeroCounterCount() > 0) {
                      <div>
                        <button
                          type="button"
                          matButton="text"
                          class="counter-toggle"
                          (click)="showAllCounters.set(!showAllCounters())"
                        >
                          {{
                            showAllCounters()
                              ? "Hide zero counters"
                              : "Show all " + counterCount + " counters"
                          }}
                        </button>
                      </div>
                    }
                  </div>
                </ng-template>
              </mat-expansion-panel>
            }

            @if (view.showDetailPanels && warningEntries().length > 0) {
                <mat-expansion-panel>
                  <mat-expansion-panel-header>
                    <mat-panel-title>Warnings&ngsp;</mat-panel-title>
                    <mat-panel-description>
                      {{ warningsDescription() }}
                    </mat-panel-description>
                  </mat-expansion-panel-header>
                  <ng-template matExpansionPanelContent>
                    <ol class="narrative-list">
                      @for (entry of warningEntries(); track entry.key) {
                        <li class="narrative-item">
                          <div class="narrative-head">
                            <span class="narrative-title">{{
                              entry.heading
                            }}</span>
                            <div class="narrative-meta">
                              @if (entry.source; as src) {
                                <span class="source-label aqua-mono">{{
                                  src
                                }}</span>
                              }
                              <span
                                class="muted"
                                [matTooltip]="formatUtcFull(entry.createdAt)"
                              >
                                {{ formatUtcShort(entry.createdAt) }}
                              </span>
                            </div>
                          </div>
                          <aqua-markdown
                            [markdown]="entry.body"
                            [agentKey]="agentKey()"
                            size="condensed"
                          />
                        </li>
                      }
                    </ol>
                  </ng-template>
                </mat-expansion-panel>
            }

            <mat-expansion-panel
              [expanded]="rawOpen()"
              (opened)="rawOpen.set(true)"
              (closed)="rawOpen.set(false)"
            >
              <mat-expansion-panel-header>
                <mat-panel-title>Raw investigation&ngsp;</mat-panel-title>
                <mat-panel-description>
                  full JSON payload for {{ formatShortId(inv.investigation_id) }}
                </mat-panel-description>
              </mat-expansion-panel-header>
              @if (rawOpen()) {
                <aqua-raw-json
                  [code]="rawJson()"
                  label="Raw investigation JSON"
                />
              }
            </mat-expansion-panel>
          </div>
        }
      }
    </aqua-page-frame>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* Its children are items of the row of page actions, so they wrap one
       by one with Refresh. */
    .header-actions {
      display: contents;
    }

    /* On a phone the button with words takes the line after the status, the
       trigger and the refresh button, so no icon button stands alone. */
    @media (max-width: 599px) {
      .header-actions > button {
        order: 1;
      }
    }

    .summary {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
    }

    /* What the investigation did, in the reading size. */
    .summary-sentence {
      margin: 0;
      font-size: var(--mat-sys-body-large-size);
      line-height: var(--mat-sys-body-large-line-height);
      color: var(--mat-sys-on-surface);
    }

    .summary-sentence strong {
      font-weight: var(--mat-sys-title-medium-weight);
    }

    .request-lines {
      padding-top: var(--app-space-l);
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: var(--app-space-m);
    }

    /* Nothing stands above the lines: no rule is needed. */
    .request-lines:first-child {
      padding-top: 0;
      border-top: 0;
    }

    .focus-line {
      margin: 0;
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .meta-strong {
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .sql-block {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      align-self: stretch;
      min-width: 0;
    }

    /* The label of a group inside a panel, as in the settings of
       Configuration: body-medium, emphasized and muted. */
    .group-label {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    /* A text button under the rows starts flush with their text. */
    .counter-toggle {
      margin-inline-start: calc(var(--app-space-m) * -1);
    }

    .progress-panel {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .progress-head {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-s);
    }

    .progress-stage {
      font-size: var(--mat-sys-title-small-size);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .num-col {
      text-align: right;
      white-space: nowrap;
    }

    /* The bar stands between the text columns that hold its numbers. */
    .share-col {
      min-width: calc(4 * var(--app-space-xxxxl));
    }

    /* The line of a metric, in the column of the line of an insight. */
    .trend-col {
      width: 7rem;
      white-space: nowrap;
    }

    .trend-cell {
      display: inline-block;
    }

    .share-cell {
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
    }

    .share-bar {
      flex: 1 1 auto;
      min-width: 72px;
    }

    .share-pct {
      flex-shrink: 0;
      min-width: 4ch;
      text-align: right;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .metric-cell {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxs);
    }

    /* The name and the line under it each stay on one line, so the Metric
       column is as wide as they are and the free width goes to Expects. */
    .metric-line,
    .sub-line {
      white-space: nowrap;
    }

    /* In the compact column set a long metric name or the line under it may
       break, so the three columns fit the region without scrolling. */
    .data-table-compact .metric-line,
    .data-table-compact .sub-line {
      white-space: normal;
      overflow-wrap: anywhere;
    }

    .metric-name {
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .sub-line {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* Names in the code font have the small size a name has in a table. */
    .expected-names {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .cell-muted {
      color: var(--mat-sys-on-surface-variant);
    }

    /* The last line of the table, aligned with the dense 16px table inset. */
    .not-run-line {
      margin: 0;
      padding: var(--app-space-s) var(--app-space-l);
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

    /* Without a table above it the line is the content of the sheet. */
    .not-run-line-alone {
      border-top: 0;
    }

    /* Three subjects, not one list: each panel is one full shape with its
       own outline, a row apart, and the first 24px under the block above
       it, as on every page. */
    .panels {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      margin-top: calc(var(--app-space-xxl) - var(--app-space-l));
    }

    /* The last row of a group keeps its 8px padding, so the text of a
       group ends 20px over the label of the next, as the groups of
       "Installation settings" do. */
    .counter-groups {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .counter-group {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    /* Dividers sit between rows only: each cell draws its top edge one pixel
       above itself and the grid clips the first row's, whatever the column
       count. */
    .counters-grid {
      margin: 0;
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 0 var(--app-space-xxl);
      overflow: hidden;
    }

    .counter-cell {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-m);
      margin-top: calc(var(--app-border-width) * -1);
      padding: var(--app-space-s) 0;
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
      min-width: 0;
    }

    .counter-label {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
      min-width: 0;
    }

    .counter-value {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
      white-space: nowrap;
      flex-shrink: 0;
    }

    .counter-zero .counter-label,
    .counter-zero .counter-value {
      color: var(--mat-sys-on-surface-variant);
      font-weight: var(--mat-sys-body-medium-weight);
    }

    @media (max-width: 767px) {
      .counters-grid {
        grid-template-columns: 1fr;
      }
    }

    .muted {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .narrative-list {
      margin: 0;
      padding: 0;
      list-style: none;
    }

    .narrative-item {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      padding: var(--app-space-l) 0;
      border-bottom: var(--app-border-width) solid
        var(--mat-sys-outline-variant);
    }

    .narrative-item:first-child {
      padding-top: 0;
    }

    .narrative-item:last-child {
      padding-bottom: 0;
      border-bottom: 0;
    }

    .narrative-head {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s);
    }

    .narrative-title {
      font-size: var(--mat-sys-title-small-size);
      line-height: var(--mat-sys-title-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .narrative-meta {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-m);
    }

    .source-label {
      font-size: var(--mat-sys-body-small-size);
      color: var(--mat-sys-on-surface-variant);
    }

    @media (max-width: 599px) {
      /* The card inset is 16px on phones. */
      .data-table th:first-child,
      .data-table td:first-child {
        padding-inline-start: var(--app-space-l);
      }

      .not-run-line {
        padding-inline: var(--app-space-l);
      }

    }
  `,
})
export class InvestigationDetailComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly cancelInvestigation = inject(CancelInvestigationService);
  private readonly breakpoints = inject(BreakpointObserver);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly scroller = inject(ViewportScroller);

  readonly investigationId = input.required<string>();
  readonly absent = ABSENT;
  readonly compactMetricColumns = COMPACT_METRIC_COLUMNS;
  readonly counterCount = COUNTER_FIELDS.length;

  readonly rawOpen = linkedSignal<string, boolean>({
    source: () => this.investigationId(),
    computation: () => false,
  });

  readonly showAllCounters = linkedSignal<string, boolean>({
    source: () => this.investigationId(),
    computation: () => false,
  });

  readonly viewerMode = this.agentContext.viewerMode;
  readonly agentKey = this.agentContext.agentKey;
  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  /** The status and progress the page saw last, to tell a change. */
  private lastSeenMoment: { id: string; moment: string } | null = null;

  private readonly isPhone = toSignal(
    this.breakpoints.observe(PHONE_QUERY).pipe(map(({ matches }) => matches)),
    { initialValue: false },
  );

  private readonly metricsRegion = viewChild(ScrollRegionComponent);

  readonly queryRef = this.cache.watch<{ investigation: Investigation }>(
    () => [
      ...buildAgentScope(this.agentContext.agentKey()),
      "investigation",
      this.investigationId(),
    ],
    () =>
      this.api.getInvestigation(
        this.agentContext.agentKey(),
        this.investigationId(),
      ),
  );

  /** True for a 404, and for an answer that holds no investigation. The
   *  error of the last read decides, whatever the cache holds: a record
   *  that is gone is "not found", not its stored copy. */
  readonly isNotFound = computed(() => {
    const err = this.queryRef.error();
    if (!err) {
      const data = this.queryRef.data();
      return data !== undefined && !data.investigation;
    }
    return isNotFoundError(err, "investigation");
  });

  /** The investigation the page draws. A read that fails keeps the one the
   *  page holds; a "not found" answer leaves none. */
  readonly investigation = computed<Investigation | undefined>(() =>
    this.isNotFound() ? undefined : this.queryRef.data()?.investigation,
  );

  /** The window as the insights table names it: "Dec 9, 12 PM – 6 PM". Null
   *  for half a window, or one that ends before it starts. */
  readonly windowRange = computed<string | null>(() => {
    const inv = this.investigation();
    if (!inv || !(inv.window_start || inv.window_end)) return null;
    const span = formatWindowSpan(inv.window_start, inv.window_end);
    return span === ABSENT ? null : span;
  });

  /** The UTC day the investigation looked at: the end of its window, or
   *  the day it ran without one. */
  readonly investigationDay = computed<string | null>(() => {
    const inv = this.investigation();
    if (!inv) return null;
    return dayKey(inv.window_end ?? inv.finished_at ?? inv.created_at) ?? null;
  });

  /** The trajectories the window held: what a share of an insight is a
   *  share of. */
  readonly trajectoriesInWindow = computed(() =>
    count(this.investigation()?.counters?.trajectories_scanned),
  );

  /** The one scope of the page: the window and how long the investigation
   *  took, with every time in UTC. */
  readonly pageSubtitle = computed<string | null>(() => {
    const inv = this.investigation();
    if (!inv) return null;
    const now = Date.now();
    const status = deriveInvestigationStatus(inv, now).key;
    const parts: string[] = [];
    if (status === "scheduled") {
      const due = formatWindow(null, null, { dueAt: inv.due_at });
      if (due !== ABSENT) parts.push(`${due} UTC`);
    }
    // Half a window, or one that ends before it starts, has no label.
    const label = formatWindow(inv.window_start, inv.window_end);
    const hasWindow =
      Boolean(inv.window_start || inv.window_end) && label !== ABSENT;
    if (hasWindow) {
      // "Nov 28 – Dec 5 · 7 days": the time zone belongs to the days.
      const span = formatWindowSpan(inv.window_start, inv.window_end);
      parts.push(`window ${span} UTC${label.slice(span.length)}`);
    }
    if (inv.elapsed_seconds !== null && inv.elapsed_seconds !== undefined) {
      parts.push(`took ${formatAquaDuration(inv.elapsed_seconds)}`);
    } else if (isCancellable(inv) && status !== "scheduled") {
      const started = formatAquaDate(inv.created_at, "short", now, "UTC");
      parts.push(`started ${started}${hasWindow ? "" : " UTC"}`);
    }
    if (parts.length === 0) return null;
    const text = parts.join(" · ");
    return formatSentenceCase(text);
  });

  /** True while the page polls. A boolean, so that the answer of a poll,
   *  which is a new object each time, leaves the timer of the poll alone.
   *  A "not found" answer ends the poll: Refresh reads the record again. */
  private readonly isPolling = computed(() => {
    const inv = this.investigation();
    return Boolean(inv && isCancellable(inv));
  });

  readonly layout = computed<StatusLayout | null>(() => {
    const inv = this.investigation();
    return inv ? buildStatusLayout(inv, Date.now()) : null;
  });

  /** Four scannable summary tiles for settled investigations with counts,
   *  matching Overview and Insight detail without repeating values in details. */
  readonly summaryKpis = computed<readonly KpiItem[]>(() => {
    const inv = this.investigation();
    const view = this.layout();
    if (!inv || !view || view.progress || !view.coverage) return [];
    const stats = buildInvestigationStats(inv);
    if (!stats) return [];
    const cov = view.coverage;
    // The count of `computeTrajectoryCounts`: the number of the node "Lost"
    // of the pipeline under the tiles.
    const lostTotal = cov.lostTotal;
    const passed = count(inv.counters?.trajectories_eval_passed);
    const evaluated = cov.evaluated;
    const sampleRate = evaluated > 0 ? passed / evaluated : null;
    const rate = computePassRate(inv);
    const created = count(inv.counters?.insights_created);
    const recurring = count(inv.counters?.insights_recurring);
    const totalInsights = created + recurring;
    const evalShare =
      cov.trajectories > 0
        ? formatShare(Math.min(evaluated, cov.trajectories) / cov.trajectories)
        : null;
    const lostShare =
      cov.sample > 0 ? formatShare(lostTotal / cov.sample) : null;
    const tiles: KpiItem[] = [
      {
        id: "pass-rate",
        label: "Pass rate",
        // A pass rate is a whole percent in every place.
        value: rate !== null ? formatAquaNumber(rate, "percent") : ABSENT,
        // The rate of the sample stands in the detail only where it is
        // another number than the value: no number stands in a tile twice.
        detail:
          rate !== null && sampleRate !== null
            ? `${formatAquaNumber(passed)} of ${formatNounCount(evaluated, "evaluated trajectory")} passed${
                hasEstimates(inv.counters) &&
                formatAquaNumber(sampleRate, "percent") !==
                  formatAquaNumber(rate, "percent")
                  ? ` (${formatAquaNumber(sampleRate, "percent")})`
                  : ""
              }`
            : "No verdicts recorded",
      },
      {
        id: "evaluated",
        label: "Evaluated",
        value: formatAquaNumber(evaluated),
        detail:
          evalShare !== null
            ? `${evalShare} of all ${formatNounCount(cov.trajectories, "trajectory")}`
            : "Trajectories with verdicts",
      },
      {
        id: "lost",
        label: "Lost",
        value: formatAquaNumber(lostTotal),
        // The value is the count: for a zero the detail does not say it
        // again, and has no share of nothing.
        detail:
          lostTotal > 0 && lostShare !== null
            ? `${lostShare} of the sample · ${formatAquaNumber(cov.sample)} sampled`
            : `${formatAquaNumber(cov.sample)} sampled`,
      },
      {
        id: "insights",
        label: "Insights seen",
        value: formatAquaNumber(totalInsights),
        detail: `${formatAquaNumber(created)} new · ${formatAquaNumber(recurring)} recurring`,
      },
    ];
    return tiles;
  });

  readonly memoryTruncatedText = computed(() =>
    renderMemoryTruncatedText(this.investigation()?.counters),
  );

  readonly selectorSql = computed(
    () => this.investigation()?.custom_overrides?.selector_sql?.trim() || null,
  );

  readonly reviewFocus = computed(() => {
    const inv = this.investigation();
    return inv ? extractReviewFocus(inv) : null;
  });

  readonly hasChatMeta = computed(() => {
    const inv = this.investigation();
    if (!inv || this.viewerMode()) return false;
    return Boolean(inv.context_id?.trim());
  });

  /** Why the investigation raised an alert when it finished; null for an
   *  investigation that raised none. The deployment sends the alert by
   *  email, so the page says "raised" and not "sent". */
  readonly alertText = computed(() =>
    describeAlert(this.investigation()?.alert),
  );

  /** The lines under the summary: what a custom request asked for, and the
   *  alert of the investigation. */
  readonly hasRequestLines = computed(
    () =>
      this.hasChatMeta() ||
      this.selectorSql() !== null ||
      this.reviewFocus() !== null ||
      this.alertText() !== null,
  );

  private readonly hasCounts = computed(() => {
    const inv = this.investigation();
    return inv ? buildInvestigationStats(inv) !== null : false;
  });

  /** When the investigation was recorded, in UTC as every time here. */
  readonly recordFacts = computed<
    readonly { label: string; value: string; detail: string | null }[]
  >(() => {
    const inv = this.investigation();
    if (!inv) return [];
    const now = Date.now();
    const buildTimeFact = (label: string, iso: string | null | undefined) => ({
      label,
      value: iso ? formatAquaDate(iso, "short", now, "UTC") : ABSENT,
      detail: iso ? formatAquaDate(iso, "full", now, "UTC") : null,
    });
    return [
      buildTimeFact("Started", inv.created_at),
      buildTimeFact("Finished", inv.finished_at),
      ...(inv.due_at ? [buildTimeFact("Due", inv.due_at)] : []),
      // A cap of zero is no cap: an investigation that evaluates each
      // trajectory as a whole runs no metric.
      ...(inv.budget_per_metric
        ? [
            {
              label: "Sample cap per metric",
              value: formatAquaNumber(inv.budget_per_metric),
              detail: null,
            },
          ]
        : []),
    ];
  });

  private readonly allCounterGroups = computed<readonly CounterGroup[]>(() => {
    const counters = this.investigation()?.counters;
    if (!counters || !this.hasCounts()) return [];
    const fields = new Map(COUNTER_FIELDS.map((field) => [field.key, field]));
    return COUNTER_STAGES.map((stage) => ({
      name: stage.name,
      rows: stage.keys.flatMap((key) => {
        const field = fields.get(key);
        return field
          ? [
              {
                key,
                label: field.label,
                tip: { title: field.label, summary: field.help },
                value: counters[key] ?? 0,
              },
            ]
          : [];
      }),
    }));
  });

  /** True while the panel of counters is open: a link of the pipeline opens
   *  it, and the page of another investigation closes it. */
  readonly countersOpen = linkedSignal<string, boolean>({
    source: () => this.investigationId(),
    computation: () => false,
  });

  /** The panel of the sampled trajectories closes again on the page of
   *  another investigation. */
  readonly trajectoriesOpen = linkedSignal<string, boolean>({
    source: () => this.investigationId(),
    computation: () => false,
  });

  /** The counts of the sample, as every block of the page prints them. */
  private readonly sampleCounts = computed(() =>
    computeTrajectoryCounts(this.investigation()?.counters),
  );

  /** The trajectories the panel lists: the sample without the trajectories
   *  left unread, of which the server has no record. */
  readonly listedCount = computed(() => {
    const counts = this.sampleCounts();
    return Math.max(0, counts.sample - counts.lost.unread);
  });

  readonly trajectoriesDescription = computed(() => {
    const counts = this.sampleCounts();
    const listed = this.listedCount();
    if (counts.lost.unread > 0) {
      return `${formatAquaNumber(listed)} of the ${formatAquaNumber(counts.sample)} sampled trajectories; ${formatAquaNumber(counts.lost.unread)} ${counts.lost.unread === 1 ? "was" : "were"} left unread`;
    }
    return listed === 1
      ? "the trajectory this investigation sampled"
      : `the ${formatAquaNumber(listed)} trajectories this investigation sampled`;
  });

  /** The fragment of the address, read again after every navigation. */
  private readonly fragment = toSignal(
    this.router.events.pipe(
      filter((event) => event instanceof NavigationEnd),
      map(() => this.router.parseUrl(this.router.url).fragment),
    ),
    { initialValue: this.router.parseUrl(this.router.url).fragment },
  );

  /** The sentence of an investigation without a metric. One that has
   *  verdicts evaluated each trajectory as a whole, which is a mode of the
   *  deployment: the sentence says so, beside the counts of evaluated
   *  trajectories on the same page. */
  readonly noMetricsText = computed(() => {
    const counters = this.investigation()?.counters;
    const verdicts =
      count(counters?.trajectories_eval_passed) +
      count(counters?.trajectories_eval_failed);
    return verdicts > 0
      ? "No metric was run: each trajectory was evaluated as a whole."
      : "No metric was run.";
  });

  /** Where the counts of the pipeline lead on this page: the sampled
   *  trajectories to their list, the evaluated ones to the metrics, the
   *  failed ones to the insights seen in them, and the lost ones to the
   *  counters of the stages. */
  readonly pipelineLinks = computed<
    Partial<Record<PipelineEntryKey, PipelineEntryLink>>
  >(() => {
    const view = this.layout();
    if (!view) return {};
    const openBlock = (fragment: string, opens: string): PipelineEntryLink => ({
      routerLink: [],
      fragment,
      keepQuery: true,
      opens,
    });
    return {
      ...(view.showMetrics || view.showMetricsEmpty
        ? { evaluated: openBlock("metrics", "Metrics") }
        : {}),
      ...(view.showInsights
        ? {
            failed: openBlock(
              "insights-seen",
              "Insights seen in this investigation",
            ),
          }
        : {}),
      ...(view.showDetailPanels && this.listedCount() > 0
        ? { sampled: openBlock("trajectories", "Trajectories") }
        : {}),
      ...(view.showDetailPanels && this.hasStageCounters()
        ? { lost: openBlock("counters", "Counters by stage") }
        : {}),
    };
  });

  /** True when a stage counted something: without it the panel of the
   *  counters would hold the record times only, and is left out. */
  readonly hasStageCounters = computed(() =>
    this.allCounterGroups().some((group) =>
      group.rows.some((row) => row.value > 0),
    ),
  );

  readonly zeroCounterCount = computed(
    () =>
      this.allCounterGroups()
        .flatMap((group) => group.rows)
        .filter((row) => row.value === 0).length,
  );

  /** The groups on screen: rows at zero are left out until the reader asks
   *  for them, and a group without a row is left out with them. */
  readonly counterGroups = computed<readonly CounterGroup[]>(() => {
    if (this.showAllCounters()) return this.allCounterGroups();
    return this.allCounterGroups()
      .map((group) => ({
        name: group.name,
        rows: group.rows.filter((row) => row.value > 0),
      }))
      .filter((group) => group.rows.length > 0);
  });

  /** True when the tallies of the built-in evaluation hold a result. */
  private readonly hasBuiltInTallies = computed(() => {
    const inv = this.investigation();
    if (!inv) return false;
    const tallies = readBuiltInTallies(inv);
    return tallies.passed + tallies.failed + tallies.errored > 0;
  });

  private readonly summaryMetricNames = computed<readonly string[]>(() => {
    const summary = this.investigation()?.summary;
    return [
      ...(summary?.multi_turn_metrics ?? []),
      ...(summary?.single_turn_metrics ?? []),
    ];
  });

  /** The configuration names the built-in metrics when the investigation
   *  did not record them. A viewer has no access to it. */
  private readonly configRef = this.cache.watch<EffectiveConfigResponse>(
    () => [
      ...buildAgentScope(this.agentContext.agentKey()),
      "effective-config",
    ],
    () => this.api.getConfig(this.agentContext.agentKey()),
    {
      enabled: () =>
        !this.viewerMode() &&
        this.hasBuiltInTallies() &&
        this.summaryMetricNames().length === 0,
    },
  );

  private readonly builtInMetricNames = computed<readonly string[]>(() => {
    const recorded = this.summaryMetricNames();
    if (recorded.length > 0) return recorded;
    const config = this.configRef.data()?.config;
    return [config?.["multi_turn_metrics"], config?.["single_turn_metrics"]]
      .flatMap((names) => (Array.isArray(names) ? names : []))
      .filter((name): name is string => typeof name === "string");
  });

  /** The metrics of the summary: the ones that ran, most failures first,
   *  and the ones that did not run. */
  private readonly customMetrics = computed<{
    rows: readonly MetricRow[];
    notRun: readonly MetricNotRun[];
  }>(() => {
    const summary = this.investigation()?.summary;
    const outcomes = summary?.metrics_by_name;
    const detail = summary?.metrics_detail;
    const names = [
      ...new Set([
        ...Object.keys(outcomes ?? {}),
        ...Object.keys(detail ?? {}),
      ]),
    ];

    const rows: MetricRow[] = [];
    const notRun: MetricNotRun[] = [];
    for (const name of names.sort()) {
      const o = outcomes?.[name];
      const d = detail?.[name];
      if (d?.not_run) {
        notRun.push({ name, reason: d.not_run });
        continue;
      }
      const kind = d?.kind ?? "";
      rows.push(
        buildMetricRow({
          name,
          builtIn: false,
          kindIcon: kind === "judged" ? JUDGED_ICON : COMPUTED_ICON,
          kindLabel: [
            KIND_LABEL[kind] ?? formatKeyLabel(kind),
            ...(d?.model_modules && d.model_modules.length > 0
              ? ["calls a model"]
              : []),
          ]
            .filter((part) => part.length > 0)
            .join(" · "),
          expected: d?.expected || ABSENT,
          expectedNames: [],
          passAt: d?.scores
            ? `scores only · mean ${d.scores.mean.toFixed(2)}`
            : d?.threshold !== undefined && d?.threshold !== null
              ? formatThreshold(d.threshold)
              : ABSENT,
          passAtValue:
            !d?.scores && typeof d?.threshold === "number" ? d.threshold : null,
          outcome: o
            ? {
                passed: count(o.passed),
                failed: count(o.failed),
                errored: count(o.errored),
              }
            : null,
        }),
      );
    }
    // One formula for the order and the bar: the share that failed, then
    // the count that failed, then the name.
    rows.sort(
      (a, b) =>
        (b.share ?? 0) - (a.share ?? 0) ||
        b.failedCount - a.failedCount ||
        a.name.localeCompare(b.name),
    );
    return { rows, notRun };
  });

  /** The rows of the table: the built-in evaluation, then each metric. */
  readonly metricRows = computed<readonly MetricRow[]>(() => {
    const inv = this.investigation();
    if (!inv) return [];
    const custom = this.customMetrics().rows;
    if (!this.hasBuiltInTallies()) return custom;
    const builtIn = this.builtInMetricNames();
    const tallies = readBuiltInTallies(inv);
    return [
      buildMetricRow({
        name: "Built-in metrics",
        builtIn: true,
        kindIcon: JUDGED_ICON,
        // The form of every row: the kind, then a note. The card of the
        // header says what the built-in metrics judge against and what the
        // numbers of this row count.
        kindLabel: [
          KIND_LABEL["judged"],
          ...(builtIn.length > 0
            ? [formatNounCount(builtIn.length, "metric")]
            : []),
        ].join(" · "),
        expected: ABSENT,
        expectedNames: builtIn,
        passAt: ABSENT,
        passAtValue: null,
        outcome: tallies,
      }),
      ...custom,
    ];
  });

  readonly metricsNotRun = computed(() => this.customMetrics().notRun);

  private readonly metricSort = signal<MetricSort>(DEFAULT_METRIC_SORT);

  /** The sort in force: the chosen one while its column is shown. */
  readonly activeMetricSort = computed<MetricSort>(() => {
    const chosen = this.metricSort();
    return this.metricColumns().includes(chosen.active)
      ? chosen
      : DEFAULT_METRIC_SORT;
  });

  /** The rows in the order of the sorted column. The row of the built-in
   *  evaluation sums several metrics and stays first in every order. */
  readonly sortedMetricRows = computed<readonly MetricRow[]>(() => {
    const rows = this.metricRows();
    const sort = this.activeMetricSort();
    // The rows arrive in the default order: most failures first.
    if (
      sort.active === DEFAULT_METRIC_SORT.active &&
      sort.direction === DEFAULT_METRIC_SORT.direction
    ) {
      return rows;
    }
    return [
      ...rows.filter((row) => row.builtIn),
      ...sortRowsStable(
        rows.filter((row) => !row.builtIn),
        sort.direction,
        (a, b, dir) => compareMetricRows(a, b, sort.active, dir),
      ),
    ];
  });

  readonly metricColumns = computed<readonly MetricTableColumn[]>(() => {
    if (this.isPhone()) return COMPACT_METRIC_COLUMNS;
    // The room of the table's own region decides, not the window: with the
    // navigation rail open the region is far narrower than the window.
    const width = this.metricsRegion()?.widthPx() ?? null;
    // The line has a column only when a metric has one: a table without
    // earlier days keeps its columns.
    const hasTrend =
      this.metricTrends().builtIn !== null ||
      this.metricTrends().byName.size > 0;
    if (width === null || width >= METRICS_TREND_REGION_PX) {
      return hasTrend ? TREND_METRIC_COLUMNS : METRIC_COLUMNS;
    }
    if (width >= METRICS_WIDE_REGION_PX) {
      return METRIC_COLUMNS;
    }
    return width >= METRICS_NARROW_REGION_PX
      ? NARROW_METRIC_COLUMNS
      : COMPACT_METRIC_COLUMNS;
  });

  /** The finished investigations of the 14 days that end on the day of
   *  this investigation: the lines of the metrics table read them. */
  private readonly trendListRef = this.cache.watch<WholeInvestigationList>(
    () =>
      buildMetricTrendKey(
        buildAgentScope(this.agentContext.agentKey()),
        this.investigationDay(),
      ),
    () => {
      const window = buildMetricTrendWindow(this.investigationDay() ?? "");
      return loadWholeInvestigationList((page, pageSize) =>
        this.api.getInvestigationsPage(this.agentContext.agentKey(), {
          page,
          pageSize,
          status: ["done"],
          ...(window ? { window } : {}),
        }),
      );
    },
    {
      enabled: () =>
        this.investigationDay() !== null && this.metricRows().length > 0,
    },
  );

  /** The share failed of each metric over the last 14 days. A read that failed
   *  leaves the table without the lines: they add to it, and the table says
   *  what this investigation found without them. */
  readonly metricTrends = computed<MetricTrends>(() => {
    const day = this.investigationDay();
    const list = this.trendListRef.data();
    if (!day || !list) return NO_METRIC_TRENDS;
    return buildMetricTrends(list.investigations, day);
  });

  readonly trendHeaderTip: DatatipModel = {
    title: "Last 14 days",
    summary:
      "The share of the evaluations of the metric that failed on each of the 14 UTC days up to this investigation, as a line. Each line has its own scale, from zero to its highest day: it shows whether the metric fails more, as often or less, and the Share failed column says how often it failed here.",
  };

  /** The hover card of each column header of the metrics table. */
  readonly metricHeaderTips: Readonly<Record<MetricColumn, DatatipModel>> = {
    name: {
      title: "Metric",
      summary:
        "An evaluation metric and its kind: an LLM judge, Python code that runs locally or in the evaluation service, or Predefined, a ready-made metric of the evaluation service. The first row sums the built-in metrics, which an LLM judges against the goal.",
    },
    expected: {
      title: "Expects",
      summary:
        "What a trajectory must show to pass the metric. The row of the built-in metrics names the metrics it sums.",
    },
    passAt: {
      title: "Pass threshold",
      summary:
        "The score from which a trajectory passes the metric. A metric that only scores has no threshold and shows its mean score.",
    },
    share: {
      title: "Share failed",
      summary:
        "Failed evaluations of the metric as a share of all its evaluations in the sample, errors included. It is not the complement of the pass rate, which counts trajectories and leaves errors out.",
    },
    passed: {
      title: "Passed",
      summary:
        "Evaluations that met the metric. A metric has one evaluation for each trajectory; the built-in row has one for each trajectory and metric.",
    },
    failed: {
      title: "Failed",
      summary: "Evaluations that did not meet the metric.",
    },
    errored: {
      title: "Errors",
      summary: "Evaluations that ended with an error and have no verdict.",
    },
  };

  /** What the numbers of the table count, and its order. Each metric
   *  judged the trajectories sent for evaluation; the row of the built-in
   *  evaluation sums several metrics and is not part of the order. */
  readonly metricsHeadingTip = computed<DatatipModel>(() => {
    const sent = count(this.investigation()?.counters?.trajectories_evaluated);
    const sorted = describeMetricOrder(this.activeMetricSort());
    const order = this.hasBuiltInTallies()
      ? `Built-in first, then ${sorted}`
      : formatSentenceCase(sorted);
    return {
      title: "Metrics",
      summary:
        sent > 0
          ? `${formatNounCount(sent, "trajectory")} ${sent === 1 ? "was" : "were"} sent for evaluation; ${formatAquaNumber(this.sampleCounts().evaluated)} got a verdict.`
          : "Evaluation metrics recorded for this investigation.",
      sections: [
        {
          layout: "metrics",
          rows: [{ label: "Order", value: order }],
        },
      ],
    };
  });

  readonly warningEntries = computed<readonly NarrativeEntry[]>(() => {
    const inv = this.investigation();
    // Records written before `warnings` existed carry the same entries in
    // `events` only.
    const events: readonly InvestigationEvent[] =
      inv?.warnings ?? inv?.events ?? [];
    const invId = inv?.investigation_id ?? this.investigationId();
    return events.map((ev, i) => {
      const parsed = extractHeading(ev.text);
      const rawBody = parsed?.rest || ev.text;
      return {
        key: `${ev.created_at}-${i}`,
        heading:
          parsed?.heading ??
          (ev.source ? formatKeyLabel(ev.source) : `Entry ${i + 1}`),
        // The node id is a secondary label: drop it when it already is the
        // heading.
        source: parsed?.heading ? (ev.source ?? null) : null,
        createdAt: ev.created_at,
        body: linkNarrativeTrajectories(rawBody, invId),
      };
    });
  });

  readonly warningsDescription = computed(() => {
    const entries = this.warningEntries().length;
    return `${formatAquaNumber(entries)} ${entries === 1 ? "entry" : "entries"}`;
  });

  readonly rawJson = computed(() => {
    const inv = this.investigation();
    return inv ? JSON.stringify(inv, null, 2) : "";
  });

  constructor() {
    // A link of the pipeline to a panel opens it, and brings it into view
    // again once it has its open height.
    effect((onCleanup) => {
      const fragment = this.fragment();
      if (fragment === "counters") this.countersOpen.set(true);
      else if (fragment === "trajectories") this.trajectoriesOpen.set(true);
      else return;
      const timer = setTimeout(
        () => this.scroller.scrollToAnchor(fragment),
        PANEL_OPEN_MS,
      );
      onCleanup(() => clearTimeout(timer));
    });
    // The page has no filter and no pages of insights: the parameters for
    // them that a bookmarked link can carry leave the URL, whatever the
    // status shows.
    this.route.queryParamMap.pipe(takeUntilDestroyed()).subscribe((params) => {
      if (!params.has("status") && !params.has("page")) return;
      void this.router.navigate([], {
        relativeTo: this.route,
        queryParams: { status: null, page: null },
        queryParamsHandling: "merge",
        replaceUrl: true,
        scroll: "manual",
      });
    });

    // Poll while the investigation is running, pending, or scheduled,
    // pausing automatically while the browser tab is hidden.
    effect((onCleanup) => {
      if (!this.isPolling()) return;

      const refreshWhileVisible = () => {
        if (document.visibilityState !== "hidden") void this.queryRef.refresh();
      };
      const timer = setInterval(refreshWhileVisible, POLL_INTERVAL_MS);
      document.addEventListener("visibilitychange", refreshWhileVisible);

      onCleanup(() => {
        clearInterval(timer);
        document.removeEventListener("visibilitychange", refreshWhileVisible);
      });
    });

    // When status or progress changes, refresh the investigations list cache.
    effect(() => {
      const id = this.investigationId();
      const inv = this.investigation();
      if (!inv) return;
      const moment = `${inv.status}|${inv.progress?.updated_at ?? ""}`;
      const prev = this.lastSeenMoment;
      if (prev?.id === id && prev.moment !== moment) {
        const scope = buildAgentScope(this.agentContext.agentKey());
        this.cache.invalidatePrefix([...scope, "investigations"]);
        // The insights of this investigation exist once it settles: the
        // block under the summary reads them again.
        this.cache.invalidateKey(buildInvestigationInsightsKey(scope, id));
        // A settled investigation is a point of its own metric trend.
        if (!isCancellable(inv)) {
          this.cache.invalidateKey(
            buildMetricTrendKey(scope, this.investigationDay()),
          );
        }
      }
      this.lastSeenMoment = { id, moment };
    });
  }

  /** Finds the line of a row: the built-in row has the sum of its metrics. */
  resolveTrend(row: MetricRow): MetricTrend | null {
    const trends = this.metricTrends();
    return row.builtIn ? trends.builtIn : (trends.byName.get(row.name) ?? null);
  }

  onMetricSortChange(sort: Sort): void {
    this.metricSort.set(
      sort.direction
        ? { active: sort.active as MetricColumn, direction: sort.direction }
        : DEFAULT_METRIC_SORT,
    );
  }

  refresh(): void {
    void this.queryRef.refresh();
    // The panel of the trajectories has a read of its own: a failure it
    // shows leaves with the Refresh of the page.
    this.cache.invalidateKey(
      buildInvestigationTrajectoriesKey(
        buildAgentScope(this.agentContext.agentKey()),
        this.investigationId(),
      ),
    );
  }

  async confirmCancel(inv: Investigation): Promise<void> {
    await this.cancelInvestigation.confirmCancel(inv.investigation_id);
  }

  formatShortId(id: string): string {
    return shortenId(id);
  }

  formatUtcShort(iso: string): string {
    return formatAquaDate(iso, "short", Date.now(), "UTC");
  }

  formatUtcFull(iso: string): string {
    return formatAquaDate(iso, "full", Date.now(), "UTC");
  }

  canCancel = isCancellable;
  describeProgress = describeProgress;

  /** The name of the progress bar, as the bar of a row in flight has it. */
  buildProgressLabel(stage: string): string {
    return `Progress of investigation ${this.formatShortId(this.investigationId())}: ${stage}`;
  }

  deriveStatus(inv: Investigation) {
    return deriveInvestigationStatus(inv);
  }

  computeProgressPercent(evaluated: number | undefined, total: number): number {
    if (total <= 0) return 0;
    return Math.min(100, Math.round((count(evaluated) / total) * 100));
  }
}

/** The tallies of the built-in evaluation: one outcome per trajectory
 *  and metric. */
function readBuiltInTallies(investigation: Investigation): {
  passed: number;
  failed: number;
  errored: number;
} {
  return {
    passed: count(investigation.metrics_passed),
    failed: count(investigation.metrics_failed),
    errored: count(investigation.metrics_errored),
  };
}

/** A threshold with at least one decimal, so the column reads `1.0`, `0.8`
 *  and `0.75` on one decimal point. */
function formatThreshold(threshold: number): string {
  return Number.isInteger(threshold) ? threshold.toFixed(1) : String(threshold);
}

/** Builds one row of the metrics table: the share that failed is the failed
 *  count over every outcome, and zero when there is none. */
function buildMetricRow(metric: {
  name: string;
  builtIn: boolean;
  kindIcon: string;
  kindLabel: string;
  expected: string;
  expectedNames: readonly string[];
  passAt: string;
  /** The threshold as a number; null for scores only and without one. */
  passAtValue: number | null;
  outcome: { passed: number; failed: number; errored: number } | null;
}): MetricRow {
  const { outcome } = metric;
  const total = outcome ? outcome.passed + outcome.failed + outcome.errored : 0;
  const share = outcome ? (total > 0 ? outcome.failed / total : 0) : null;
  return {
    name: metric.name,
    builtIn: metric.builtIn,
    kindIcon: metric.kindIcon,
    kindLabel: metric.kindLabel,
    expected: metric.expected,
    expectedNames: metric.expectedNames,
    passAt: metric.passAt,
    share,
    shareText: share !== null ? formatShare(share) : ABSENT,
    shareLabel: outcome
      ? `${formatAquaNumber(outcome.failed)} of ${formatAquaNumber(total)} failed`
      : "",
    passed: outcome ? formatAquaNumber(outcome.passed) : ABSENT,
    failed: outcome ? formatAquaNumber(outcome.failed) : ABSENT,
    failedCount: outcome?.failed ?? 0,
    errored: outcome ? formatAquaNumber(outcome.errored) : ABSENT,
    sortValues: {
      passAt: metric.passAtValue,
      passed: outcome?.passed ?? null,
      failed: outcome?.failed ?? null,
      errored: outcome?.errored ?? null,
    },
  };
}
