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

import { DOCUMENT } from "@angular/common";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  viewChild,
} from "@angular/core";
import { toSignal } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatButtonToggleModule } from "@angular/material/button-toggle";
import { MatIconModule } from "@angular/material/icon";
import { ActivatedRoute, Router, RouterLink } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import {
  loadOpenInsights,
  type OpenInsights,
  pruneOpenInsights,
} from "../../data/open-insights";
import { pendingDismissedInsightIds } from "../../data/pending-dismissals";
import { DEFAULT_STALE_TIME_MS, QueryCache } from "../../data/query-cache";
import {
  buildInFlightKey,
  buildNewestDoneKey,
  buildOpenInsightsKey,
  buildResolvedCountKey,
} from "../../data/query-keys";
import { BarListComponent } from "../../design/bar-list.component";
import type { ReadoutFact } from "../../design/chart-types";
import type { DatatipModel, DatatipRow } from "../../design/datatip.directive";
import { ErrorStateComponent } from "../../design/error-state.component";
import {
  type KpiItem,
  KpiStripComponent,
} from "../../design/kpi-strip.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { PageFrameComponent } from "../../design/page-frame.component";
import { RateLineChartComponent } from "../../design/rate-line-chart.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import {
  type AmbientHealth,
  buildAgentScope,
  buildCounterQueryKey,
  type DailyTrends,
  type InsightsPage,
  type InsightView,
  type InvestigationListItem,
  type InvestigationsPage,
} from "../../lib/aqua-types";
import { dayKey } from "../../lib/day-buckets";
import {
  describePassRate,
  ESTIMATE_HELP,
  WEIGHTING_HELP,
} from "../../lib/estimates";
import {
  formatAquaNumber,
  formatDayRange,
  formatUtcDay,
} from "../../lib/formatters";
import {
  listInFlightInvestigations,
  listStalledInvestigations,
  newestFirst,
  POLL_INTERVAL_MS,
  SETTLED_INVESTIGATION_KEYS,
} from "../../lib/investigation-state";
import { deriveAmbientVerdict } from "../../lib/status-display";
import { CancelInvestigationService } from "../../shared/cancel-investigation.service";
import { InsightRowActionsService } from "../../shared/insight-row-actions";
import { InsightsTableComponent } from "../../shared/insights-table.component";
import {
  buildInsightsTableModel,
  INSIGHTS_DATATIP,
  resolveNoOpenInsightsText,
} from "../../shared/insights-table-model";
import { InvestigationRowsTableComponent } from "../../shared/investigation-rows-table.component";
import { RunInvestigationButtonComponent } from "../../shared/run-investigation-button.component";
import { AskBarComponent, type AskPrompt } from "./ask-bar.component";
import {
  buildChangePrompt,
  buildEvaluatedTile,
  buildFallbackPassRateTile,
  buildPassRateTile,
  buildRateChart,
  buildRateReadout,
  buildSubAgentBreakdown,
  countFailedSinceLastDone,
  DEFAULT_PERIOD,
  describeAttention,
  describeMonitoring,
  type OverviewPeriod,
  PERIOD_CHOICES,
  parsePeriod,
  resolveOverviewComparison,
  WINDOW_DAYS,
} from "./overview-model";

/** Rows of "What is failing now". */
const FAILING_NOW_LIMIT = 5;

/** Rows of "Latest investigations". */
const LATEST_INVESTIGATIONS_LIMIT = 5;

/** What an estimated pass rate of the Overview covers: the tile sums the
 *  automatic investigations of its days, and each of them reads its window. */
const OVERVIEW_ESTIMATE_HELP = `Estimated for every trajectory in the windows of the automatic investigations of these days. ${WEIGHTING_HELP}`;

/**
 * Builds the hover card of the pass rate tile.
 *
 * @param estimated - Whether the tile's own rate is an estimate for all
 *   trajectories; only an estimate has the note on weighted sampling.
 * @param weightingHelp - What the estimate covers: the windows of the
 *   automatic investigations, or the one investigation the tile names.
 * @returns The card.
 */
function buildPassRateTip(
  estimated: boolean,
  weightingHelp: string,
): DatatipModel {
  return {
    title: "Pass rate",
    summary: describePassRate(estimated),
    ...(estimated
      ? {
          sections: [
            {
              layout: "definitions" as const,
              rows: [{ label: "Weighted sampling", value: weightingHelp }],
            },
          ],
        }
      : {}),
  };
}

const EVALUATED_DATATIP: DatatipModel = {
  title: "Evaluated",
  summary:
    "Share of the trajectories in the windows of the automatic investigations of the period that were sampled and got a verdict: passed or failed. Every pass rate on this page is computed from evaluated trajectories.",
};

/** The values of the monitoring tile, as the health check of the server
 *  decides them (`assess` in `tools/investigations/health.py`). */
const MONITORING_DATATIP: DatatipModel = {
  title: "Monitoring",
  summary: "Whether automatic investigations run as expected.",
  sections: [
    {
      layout: "definitions",
      rows: [
        {
          label: "Watching",
          value:
            "The most recent investigation did not fail, and none is late.",
        },
        {
          label: "Overdue",
          value:
            "The last automatic investigation finished longer ago than twice the usual time between two, and none runs now.",
        },
        {
          label: "Failing",
          value: "The most recent investigation that finished failed.",
        },
        {
          label: "Paused",
          value:
            "Scheduled investigations and investigations after a deployment are turned off, and none runs now.",
        },
        {
          label: "Never run",
          value: "No investigation has finished yet.",
        },
      ],
    },
  ],
};

/**
 * Overview: four summary tiles (pass rate, open insights, evaluated,
 * monitoring), the investigations that run now, the pass rate per day beside
 * the open insights counted by agent, the ask bar under them, the
 * insights that fail most now and the latest five investigations. One scope,
 * the chosen period, said once in the header; each block reads its own
 * data, so a failed read costs one block.
 */
@Component({
  selector: "aqua-home-page",
  imports: [
    AskBarComponent,
    BarListComponent,
    ErrorStateComponent,
    InvestigationRowsTableComponent,
    InsightsTableComponent,
    KpiStripComponent,
    LoadingStateComponent,
    MatButtonModule,
    MatButtonToggleModule,
    MatIconModule,
    PageFrameComponent,
    RateLineChartComponent,
    RouterLink,
    RunInvestigationButtonComponent,
    SectionSheetComponent,
  ],
  providers: [InsightRowActionsService],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-page-frame
      heading="Overview"
      [subtitle]="pageSubtitle()"
      [refreshable]="true"
      [refreshing]="isRefreshing()"
      refreshTooltip="Refresh overview"
      (refresh)="refreshAll()"
    >
      <mat-button-toggle-group
        aquaPageActions
        class="period"
        aria-label="Period"
        [value]="period()"
        (change)="writePeriod($event.value)"
      >
        @for (choice of periodChoices; track choice.value) {
          <mat-button-toggle [value]="choice.value">
            {{ choice.label }}
          </mat-button-toggle>
        }
      </mat-button-toggle-group>
      <aqua-run-investigation-button
        aquaPageActions
        class="page-action"
      />

      <!-- The page reads from the state to its causes: the tiles, then the
           pass rate over the period with the agents the open insights
           belong to beside it, then the questions the page leads to, then
           the insights that fail most, then the latest investigations. An
           investigation that runs stands directly under the tiles. -->
      <section
        class="summary-section"
        aria-label="Monitoring summary"
        data-tour="health"
      >
        @if (summaryLoading()) {
          <aqua-loading-state
            label="Loading the summary…"
            variant="inline"
            [rows]="2"
          />
        } @else {
          <!-- The section names the tiles, so the strip has no second name. -->
          <aqua-kpi-strip [items]="kpiItems()" ariaLabel="" />
        }
      </section>

      @if (runningInvestigations().length > 0) {
        <aqua-section-sheet heading="Running now" padding="flush">
          <aqua-investigation-rows-table
            [investigations]="noInvestigations"
            [inFlight]="runningInvestigations()"
            [agentKey]="agentContext.agentKey()"
            [canCancel]="!viewerMode()"
            (cancelRequested)="cancelInvestigation($event)"
          />
        </aqua-section-sheet>
      }

      <div
        class="detail-grid"
        [class.detail-grid-single]="!subAgents()"
        [style.--tile-count]="kpiItems().length"
      >
        <aqua-section-sheet
          [heading]="rateChart().heading"
          [headingTip]="rateHeadingTip()"
          data-tour="pass-rate"
        >
          @if (dailyRef.loading()) {
            <aqua-loading-state
              label="Loading the pass rate…"
              variant="inline"
              [rows]="4"
            />
          } @else if (dailyRef.error(); as dailyError) {
            <aqua-error-state
              leadIn="Couldn't load the pass rate"
              [error]="dailyError"
              (retry)="dailyRef.refresh()"
            />
          } @else if (rateChart().rateCount === 0) {
            <p class="aqua-empty-line">{{ noRateText() }}</p>
          } @else {
            <aqua-rate-line-chart
              [buckets]="rateChart().buckets"
              [chartName]="rateChart().heading"
              [bucketNoun]="rateChart().bucketNoun"
              [restReadout]="rateReadout()"
              [tableColumns]="rateChart().tableColumns"
              [tableColumnTips]="rateChart().tableColumnTips"
              [openAsTable]="rateChart().openAsTable"
            />
          }
        </aqua-section-sheet>

        @if (subAgents(); as agents) {
          <aqua-section-sheet
            heading="Open insights by agent"
            [headingTip]="subAgentsHeadingTip"
          >
            <div class="aqua-chart-head">
              <p class="aqua-chart-readout aqua-tabular">
                <span>
                  <span class="aqua-chart-fact-label">Agents</span>
                  {{ agents.agentCount }}
                </span>
              </p>
            </div>
            <aqua-bar-list
              class="sub-agent-rows"
              ariaLabel="Open insights by agent"
              [rows]="agents.rows"
              [monoLabels]="true"
            />
            @if (agents.hiddenCount > 0) {
              <p class="sub-agent-more">
                <a
                  class="aqua-link"
                  [routerLink]="['/insights']"
                  [queryParams]="agents.moreQueryParams"
                  >{{ agents.hiddenCount }} more</a
                >
              </p>
            }
          </aqua-section-sheet>
        }
      </div>

      <!-- The questions stand under the pass rate, before the tables: a
           question about the chart is the first thing to ask. -->
      @if (!viewerMode()) {
        <aqua-ask-bar data-tour="ask" [prompts]="askPrompts()" />
      }

      <aqua-section-sheet
        heading="What is failing now"
        [headingTip]="failingHeadingTip()"
        [padding]="showFailingTable() ? 'flush' : 'default'"
        data-tour="insights-strip"
      >
        @if (openInsightCount() > 0) {
          <div aquaSectionActions>
            <a
              matButton="text"
              class="section-link"
              [routerLink]="['/insights']"
              [queryParams]="agentQueryParams()"
            >
              <span>All {{ openInsightCountText() }} open insights</span>
              <mat-icon
                svgIcon="arrow_forward"
                iconPositionEnd
                aria-hidden="true"
              />
            </a>
          </div>
        }

        @if (openInsightsRef.loading()) {
          <aqua-loading-state
            label="Loading the insights…"
            variant="inline"
            [rows]="5"
            [columns]="failingSkeletonColumns"
          />
        } @else if (openInsightsRef.error(); as insightsError) {
          <aqua-error-state
            leadIn="Couldn't load the insights"
            [error]="insightsError"
            (retry)="openInsightsRef.refresh()"
          />
        } @else if (showFailingTable()) {
          <aqua-insights-table
            #failingTable
            [model]="insightsModel()"
            [limit]="failingLimit"
            [showNotices]="!chartSaysNoRate()"
            [rowMenu]="!viewerMode()"
            [busyId]="dismissingId()"
            ariaLabel="What is failing now"
            (diagnose)="diagnoseInChat($event)"
            (dismiss)="dismissInsight($event)"
            (rowEntered)="prefetchInsight($event)"
          />
        } @else if (noOpenInsightsText(); as sentence) {
          <p class="aqua-empty-line">{{ sentence }}</p>
        } @else if (investigationsRef.error(); as investigationsError) {
          <aqua-error-state
            leadIn="Couldn't load the investigations"
            [error]="investigationsError"
            (retry)="investigationsRef.refresh()"
          />
        } @else {
          <aqua-loading-state
            label="Loading the investigations…"
            variant="inline"
            [rows]="1"
          />
        }
      </aqua-section-sheet>

      <aqua-section-sheet
        heading="Latest investigations"
        [padding]="latestInvestigations().length > 0 ? 'flush' : 'default'"
        data-tour="recent-investigations"
      >
        <div aquaSectionActions>
          <a
            matButton="text"
            class="section-link"
            [routerLink]="['/investigations']"
            [queryParams]="agentQueryParams()"
          >
            <span>All investigations</span>
            <mat-icon svgIcon="arrow_forward" iconPositionEnd aria-hidden="true" />
          </a>
        </div>

        @if (investigationsRef.loading()) {
          <aqua-loading-state
            label="Loading the investigations…"
            variant="inline"
            [rows]="5"
          />
        } @else if (investigationsRef.error(); as latestError) {
          <aqua-error-state
            leadIn="Couldn't load the investigations"
            [error]="latestError"
            (retry)="investigationsRef.refresh()"
          />
        } @else if (latestInvestigations().length > 0) {
          <aqua-investigation-rows-table
            [investigations]="latestInvestigations()"
            [baselineInvestigations]="investigationsRef.data() ?? noInvestigations"
            [agentKey]="agentContext.agentKey()"
            [canCancel]="!viewerMode()"
            (cancelRequested)="cancelInvestigation($event)"
          />
        } @else {
          <p class="aqua-empty-line">
            No investigations yet.
            @if (!viewerMode()) {
              Run an investigation to evaluate recent trajectories.
            }
          </p>
        }
      </aqua-section-sheet>
    </aqua-page-frame>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .summary-section {
      min-width: 0;
    }

    /* The columns and the gap of the tiles over it: the list of sub-agents
       stands under the last tile and the chart under the others (three of
       four tiles; two of three for a viewer without the monitoring tile).
       The two sheets end at the same height. */
    .detail-grid {
      display: grid;
      grid-template-columns: repeat(var(--tile-count, 4), minmax(0, 1fr));
      gap: var(--app-space-l) var(--app-space-m);
      align-items: stretch;
      min-width: 0;
    }

    .detail-grid > :first-child {
      grid-column: span calc(var(--tile-count, 4) - 1);
    }

    /* The chart alone for an agent without sub-agents, and one column in a
       page narrower than 1000px, where the four tiles stand in two rows. */
    .detail-grid-single > :first-child {
      grid-column: 1 / -1;
    }

    @container aqua-page (max-width: 999px) {
      .detail-grid {
        grid-template-columns: minmax(0, 1fr);
      }

      .detail-grid > :first-child {
        grid-column: auto;
      }
    }

    /* Under the head line the rows keep the distance the stages of the
       pipeline keep. */
    .sub-agent-rows {
      margin-top: var(--app-space-s);
    }

    .sub-agent-more {
      margin: var(--app-space-m) 0 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    /* The label of a link that wraps under its heading starts flush with
       the heading's text; on the heading's line the link ends at the edge
       of the section either way. */
    .section-link {
      white-space: nowrap;
      margin-inline-start: calc(
        -1 * var(--mat-button-text-horizontal-padding, var(--app-space-m))
      );
    }
  `,
})
export class HomePageComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  readonly agentContext = inject(AgentContext);
  private readonly cancelService = inject(CancelInvestigationService);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly doc = inject(DOCUMENT);
  private readonly rowActions = inject(InsightRowActionsService);

  private readonly failingTable =
    viewChild<InsightsTableComponent>("failingTable");

  readonly periodChoices = PERIOD_CHOICES;
  readonly failingLimit = FAILING_NOW_LIMIT;
  readonly failingSkeletonColumns = [
    "minmax(0, 1fr)",
    "11rem",
    "5.5rem",
    "6.5rem",
    "4.5rem",
  ] as const;
  readonly dismissingId = this.rowActions.dismissingId;

  readonly viewerMode = this.agentContext.viewerMode;

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  private readonly queryParamMap = toSignal(this.route.queryParamMap, {
    initialValue: this.route.snapshot.queryParamMap,
  });

  private readonly rawPeriod = computed(() => this.queryParamMap().get("days"));

  /** The days of the page. The subtitle, the tile "Evaluated" and the chart
   *  follow it; the table of insights and the other tiles measure "Now". */
  readonly period = computed<OverviewPeriod>(() =>
    parsePeriod(this.rawPeriod()),
  );

  readonly pageSubtitle = computed(() => {
    const today = dayKey(new Date()) as string;
    const first = dayKey(
      new Date(Date.now() - (this.period() - 1) * 86_400_000),
    ) as string;
    const range = `${formatDayRange(first, today)} · UTC days`;
    const name = this.agentContext.shownName();
    return name ? `${name} · ${range}` : range;
  });

  readonly healthRef = this.cache.watch<AmbientHealth>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "health"],
    () => this.api.getHealth(this.agentContext.agentKey()),
    { staleTime: 15_000 },
  );

  /** The days of the automatic investigations: one read for the tiles, the
   *  chart and the windows, which always need 31 days. */
  private readonly dailyOptions = computed(() => ({
    days: Math.max(WINDOW_DAYS, this.period()),
    trigger: "ambient" as const,
  }));

  readonly dailyRef = this.cache.watch<DailyTrends>(
    () =>
      buildCounterQueryKey(
        this.agentContext.agentKey(),
        "daily",
        this.dailyOptions(),
      ),
    () =>
      this.api.getDailyTrends(
        this.agentContext.agentKey(),
        this.dailyOptions(),
      ),
    { staleTime: DEFAULT_STALE_TIME_MS },
  );

  readonly investigationsRef = this.cache.watch<InvestigationListItem[]>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "investigations"],
    () => this.api.getInvestigations(this.agentContext.agentKey()),
    { staleTime: DEFAULT_STALE_TIME_MS },
  );

  readonly inFlightRef = this.cache.watch<InvestigationsPage>(
    () => buildInFlightKey(buildAgentScope(this.agentContext.agentKey())),
    () =>
      this.api.getInvestigationsPage(this.agentContext.agentKey(), {
        status: ["pending", "running", "scheduled"],
        pageSize: 100,
      }),
    { staleTime: DEFAULT_STALE_TIME_MS },
  );

  readonly openInsightsRef = this.cache.watch<OpenInsights>(
    () => buildOpenInsightsKey(buildAgentScope(this.agentContext.agentKey())),
    () => loadOpenInsights(this.api, this.agentContext.agentKey()),
    { staleTime: DEFAULT_STALE_TIME_MS },
  );

  private readonly comparison = computed(() =>
    resolveOverviewComparison(
      this.dailyRef.data()?.days ?? [],
      dayKey(new Date()) as string,
    ),
  );

  /** Read only when no automatic investigation evaluated a trajectory in
   *  the 31 days: the pass rate tile then names the newest investigation of
   *  any kind. */
  readonly newestDoneRef = this.cache.watch<InvestigationsPage>(
    () => buildNewestDoneKey(buildAgentScope(this.agentContext.agentKey())),
    () =>
      this.api.getInvestigationsPage(this.agentContext.agentKey(), {
        status: ["done"],
        pageSize: 10,
      }),
    {
      staleTime: DEFAULT_STALE_TIME_MS,
      enabled: () =>
        this.dailyRef.data() !== undefined && this.comparison() === null,
    },
  );

  /** Read only when no insight is open: the tile then says how many are
   *  resolved. */
  readonly resolvedCountRef = this.cache.watch<InsightsPage>(
    () => buildResolvedCountKey(buildAgentScope(this.agentContext.agentKey())),
    () =>
      this.api.getInsights(this.agentContext.agentKey(), {
        status: "RESOLVED",
        pageSize: 1,
      }),
    {
      staleTime: DEFAULT_STALE_TIME_MS,
      enabled: () => this.openInsightsRef.data()?.total === 0,
    },
  );

  /** The health answer, or null when the check failed or reported an error. */
  private readonly health = computed<AmbientHealth | null>(() => {
    const data = this.healthRef.data();
    return data && !data.error ? data : null;
  });

  readonly summaryLoading = computed(
    () =>
      this.dailyRef.loading() ||
      this.openInsightsRef.loading() ||
      this.healthRef.loading() ||
      this.newestDoneRef.loading(),
  );

  /** The open insights without those whose dismissal waits for its undo:
   *  the table and the count leave them out, as the Insights list does. */
  private readonly openInsights = computed<OpenInsights | undefined>(() => {
    const open = this.openInsightsRef.data();
    return open
      ? pruneOpenInsights(open, pendingDismissedInsightIds())
      : undefined;
  });

  readonly insightsModel = computed(() => {
    const open = this.openInsights();
    return buildInsightsTableModel(
      open?.insights ?? [],
      open?.daily_totals,
      this.agentContext.shownName(),
    );
  });

  readonly openInsightCount = computed(() => this.openInsights()?.total ?? 0);

  readonly openInsightCountText = computed(() =>
    formatAquaNumber(this.openInsightCount()),
  );

  readonly showFailingTable = computed(
    () =>
      !this.openInsightsRef.loading() &&
      !this.openInsightsRef.error() &&
      this.insightsModel().rows.length > 0,
  );

  readonly failingHeadingTip = computed<DatatipModel>(() => {
    const model = this.insightsModel();
    const isReviewed = this.showFailingTable() && model.unit === "reviewed";
    const rows: DatatipRow[] = [];
    if (this.showFailingTable()) {
      rows.push({
        label: "Measure",
        value: isReviewed
          ? "Evaluated trajectories with the insight"
          : "Estimated share of all trajectories",
      });
      if (model.primaryHeader.range) {
        rows.push({
          label: model.windows?.now.word ?? "Window",
          value: model.windows?.now.range ?? model.primaryHeader.range,
        });
      }
      if (
        model.secondaryHeader?.word === "Change" &&
        model.secondaryHeader.range
      ) {
        rows.push({
          label: "Before",
          value: model.secondaryHeader.range.replace(/^vs\s+/i, ""),
        });
      }
    }
    return {
      title: "What is failing now",
      summary: isReviewed
        ? "Top 5 open insights by the number of evaluated trajectories that show them (this agent has no estimate for all trajectories)."
        : "Top 5 open insights by current impact from automatic investigations.",
      ...(rows.length > 0 ? { sections: [{ layout: "metrics", rows }] } : {}),
      footnote:
        "Hover any column header or cell for full counts and definitions.",
    };
  });

  readonly noOpenInsightsText = computed(() =>
    resolveNoOpenInsightsText(
      this.openInsightsRef.data()?.daily_totals,
      this.investigationsRef.data(),
    ),
  );

  /** True when the rates of the chart are estimates for all trajectories:
   *  the card of its heading and the card of its column say the same. A
   *  period without a pass rate has the sentence of the estimate. The tile
   *  of the pass rate has its own flag, since it reads other days. */
  private readonly isChartRateEstimated = computed(() => {
    const chart = this.rateChart();
    return chart.estimated || chart.rateCount === 0;
  });

  private readonly passRateItem = computed<KpiItem>(() => {
    const base = { id: "pass-rate", label: "Pass rate" };
    const failed = (retry: () => void): KpiItem => ({
      id: base.id,
      label: base.label,
      value: "",
      error: { message: "Couldn't load the pass rate", retry },
    });
    if (this.dailyRef.error()) {
      return failed(() => void this.dailyRef.refresh());
    }
    const comparison = this.comparison();
    // The card defines the rate by the flag of the tile it belongs to, so
    // a tile that says "in the sample" has the definition of the sample.
    if (comparison) {
      const { estimated, ...tile } = buildPassRateTile(
        comparison,
        dayKey(new Date()) as string,
      );
      return {
        ...base,
        ...tile,
        tip: buildPassRateTip(estimated, OVERVIEW_ESTIMATE_HELP),
      };
    }
    if (this.newestDoneRef.error()) {
      return failed(() => void this.newestDoneRef.refresh());
    }
    const { estimated, ...tile } = buildFallbackPassRateTile(
      this.newestDoneRef.data()?.investigations ?? [],
      this.health(),
    );
    return {
      ...base,
      ...tile,
      tip: buildPassRateTip(estimated, ESTIMATE_HELP),
    };
  });

  private readonly openInsightsItem = computed<KpiItem>(() => {
    const base = { id: "open-insights", label: "Open insights" };
    if (this.openInsightsRef.error()) {
      return {
        ...base,
        value: "",
        error: {
          message: "Couldn't load the insights",
          retry: () => void this.openInsightsRef.refresh(),
        },
      };
    }
    const link = {
      routerLink: ["/insights"],
      queryParams: this.agentQueryParams(),
      tip: INSIGHTS_DATATIP,
    };
    const total = this.openInsightCount();
    if (total === 0) {
      const resolved = this.resolvedCountRef.data()?.total;
      return {
        ...base,
        ...link,
        // The value is the count of open insights: the detail does not
        // say it again.
        value: "0",
        ...(resolved === undefined
          ? {}
          : { detail: `${formatAquaNumber(resolved)} resolved` }),
      };
    }
    // Above the number of rows the page loads, the rows are a part of the
    // list: a count of them beside the total would be wrong.
    if (this.openInsightsRef.data()?.truncated) {
      return { ...base, ...link, value: formatAquaNumber(total) };
    }
    const model = this.insightsModel();
    const notDiagnosed = model.rows.filter((row) => !row.diagnosed).length;
    const notDiagnosedText = `${formatAquaNumber(notDiagnosed)} not diagnosed`;
    const fresh = model.rows.filter((row) => row.isNew).length;
    const freshText = model.windows
      ? `${formatAquaNumber(fresh)} new since ${formatUtcDay(model.windows.now.startDay)}`
      : null;
    // The insights that still ask for a diagnosis open as the filtered
    // list; a count of zero has no rows to open.
    if (notDiagnosed === 0) {
      return {
        ...base,
        ...link,
        value: formatAquaNumber(total),
        detail: [freshText, notDiagnosedText]
          .filter((part) => part !== null)
          .join(" · "),
      };
    }
    return {
      ...base,
      ...link,
      value: formatAquaNumber(total),
      ...(freshText ? { detail: freshText } : {}),
      detailLink: {
        label: notDiagnosedText,
        routerLink: ["/insights"],
        queryParams: this.agentContext.agentQueryParams({
          hasRootCause: "false",
        }),
      },
    };
  });

  /** The monitoring tile; null in viewer mode when the health check gives
   *  no answer, where the strip then has three tiles. */
  private readonly monitoringItem = computed<KpiItem | null>(() => {
    const base = {
      id: "monitoring",
      label: "Monitoring",
      tip: MONITORING_DATATIP,
    };
    const health = this.health();
    if (!health) {
      if (this.viewerMode()) return null;
      return {
        ...base,
        value: "",
        error: {
          message: "Couldn't load the monitoring status",
          retry: () => void this.healthRef.refresh(),
        },
      };
    }
    const now = Date.now();
    const verdict = deriveAmbientVerdict(health.verdict);
    const attention = describeAttention(
      listStalledInvestigations(this.inFlightRef.data()?.investigations, now)
        .length,
      countFailedSinceLastDone(this.investigationsRef.data() ?? [], now),
    );
    return {
      ...base,
      value: verdict.label,
      status: verdict,
      detail: describeMonitoring(health, now),
      ...(attention
        ? {
            attentionLink: {
              label: attention,
              routerLink: ["/investigations"],
              queryParams: this.agentContext.agentQueryParams({ attention: 1 }),
            },
          }
        : {}),
    };
  });

  /** The tile of the evaluated trajectories. It reads the days as the
   *  tile of the pass rate does, and says so when that read failed: the
   *  strip keeps its four tiles over the columns of the row under it. */
  private readonly evaluatedItem = computed<KpiItem>(() => {
    if (this.dailyRef.error()) {
      return {
        id: "evaluated",
        label: `Evaluated (${this.period()} days)`,
        value: "",
        error: {
          message: "Couldn't load the evaluated trajectories",
          retry: () => void this.dailyRef.refresh(),
        },
      };
    }
    return {
      id: "evaluated",
      tip: EVALUATED_DATATIP,
      routerLink: ["/investigations"],
      queryParams: this.agentQueryParams(),
      ...buildEvaluatedTile(
        this.dailyRef.data()?.days ?? [],
        this.period(),
        dayKey(new Date()) as string,
      ),
    };
  });

  readonly noInvestigations: readonly InvestigationListItem[] = [];

  /** Pending and running investigations that still show signs of life. */
  readonly runningInvestigations = computed(() =>
    listInFlightInvestigations(this.inFlightRef.data()?.investigations),
  );

  /** The newest investigations that started and do not run: those that run
   *  stand under the tiles, and a scheduled one has not started. */
  readonly latestInvestigations = computed(() => {
    const running = new Set(
      this.runningInvestigations().map((item) => item.investigation_id),
    );
    return newestFirst(this.investigationsRef.data() ?? [])
      .filter(
        (item) =>
          !running.has(item.investigation_id) &&
          (item.status || "").toLowerCase() !== "scheduled",
      )
      .slice(0, LATEST_INVESTIGATIONS_LIMIT);
  });

  async cancelInvestigation(
    investigation: InvestigationListItem,
  ): Promise<void> {
    await this.cancelService.confirmCancel(investigation.investigation_id);
  }

  readonly kpiItems = computed<readonly KpiItem[]>(() => {
    const monitoring = this.monitoringItem();
    return [
      this.passRateItem(),
      this.openInsightsItem(),
      this.evaluatedItem(),
      ...(monitoring ? [monitoring] : []),
    ];
  });

  /** The open insights by agent (a sub-agent, or the root agent); null
   *  while they load, when the page holds a part of them, and for an agent
   *  without sub-agents. */
  readonly subAgents = computed(() => {
    if (!this.showFailingTable() || this.openInsightsRef.data()?.truncated) {
      return null;
    }
    return buildSubAgentBreakdown(
      this.insightsModel(),
      this.agentQueryParams(),
    );
  });

  readonly subAgentsHeadingTip: DatatipModel = {
    title: "Open insights by agent",
    summary:
      "Open insights counted by the agent or sub-agent they belong to, with the highest impact of each. A name opens its insights.",
  };

  readonly rateChart = computed(() =>
    buildRateChart(
      this.dailyRef.data()?.days ?? [],
      this.period(),
      new Date(),
      this.dailyRef.data()?.deployments ?? [],
    ),
  );

  readonly rateHeadingTip = computed<DatatipModel>(() => {
    const chart = this.rateChart();
    const what = describePassRate(this.isChartRateEstimated());
    const rows: DatatipRow[] = [
      {
        label: "One point",
        value: chart.bucketNoun === "Week" ? "One UTC week" : "One UTC day",
      },
      ...(chart.drawsAxis
        ? [{ label: "Vertical axis", value: `Starts at ${chart.startLabel}` }]
        : []),
    ];
    return {
      title: chart.heading,
      summary: what,
      sections: [{ layout: "metrics", rows }],
    };
  });

  readonly rateReadout = computed<readonly ReadoutFact[]>(() =>
    buildRateReadout(this.rateChart(), this.period()),
  );

  /** True when the chart block says that no automatic investigation
   *  evaluated a trajectory in its period; the table then leaves its own
   *  sentence out. */
  readonly chartSaysNoRate = computed(
    () =>
      this.period() >= WINDOW_DAYS &&
      !this.dailyRef.loading() &&
      !this.dailyRef.error() &&
      this.rateChart().rateCount === 0 &&
      this.comparison() === null,
  );

  readonly noRateText = computed(
    () =>
      `No automatic investigation evaluated a trajectory in the last ${this.period()} days.`,
  );

  /** The open insight with the highest impact that has no diagnosis; null
   *  when every open insight has one, and while the list is a part of the
   *  open insights. */
  private readonly nextToDiagnose = computed(() => {
    if (this.openInsightsRef.data()?.truncated) return null;
    return this.insightsModel().rows.find((row) => !row.diagnosed) ?? null;
  });

  /** At most three prompts, each about something the page shows. */
  readonly askPrompts = computed<readonly AskPrompt[]>(() => {
    const prompts: AskPrompt[] = [];
    const comparison = this.comparison();
    if (comparison && comparison.difference !== null) {
      prompts.push({
        text: buildChangePrompt(comparison),
        icon: "schedule",
      });
    }
    if (this.openInsightCount() > 0) {
      prompts.push({
        text: "Which insight should I look at first?",
        icon: "lightbulb",
      });
    }
    const next = this.nextToDiagnose();
    if (next) {
      prompts.push({
        text: `Diagnose in chat: ${next.plainLabel.trim()}`,
        icon: "chat",
        run: () => this.diagnoseInChat(next.insight),
      });
    }
    return prompts;
  });

  readonly isRefreshing = computed(
    () =>
      this.healthRef.isFetching() ||
      this.dailyRef.isFetching() ||
      this.openInsightsRef.isFetching() ||
      this.investigationsRef.isFetching(),
  );

  private previousOngoingCount = 0;
  private trackedAgentKey: string | undefined;

  constructor() {
    // A `?days=` the page does not offer reads as the default: take it out of
    // the URL, so the address says what the page shows.
    effect(() => {
      const raw = this.rawPeriod();
      if (raw !== null && parsePeriod(raw) === DEFAULT_PERIOD) {
        this.writePeriod(DEFAULT_PERIOD);
      }
    });

    // Poll `/api/health` while an investigation is ongoing (paused when hidden)
    // and invalidate dependent overview queries as soon as an ongoing run finishes.
    effect((onCleanup) => {
      if (this.viewerMode()) return;
      const agent = this.agentContext.agentKey();
      const ongoingCount =
        this.healthRef.data()?.ongoing_investigations?.length ?? 0;

      if (agent !== this.trackedAgentKey) {
        this.trackedAgentKey = agent;
        this.previousOngoingCount = ongoingCount;
      } else if (ongoingCount < this.previousOngoingCount) {
        this.previousOngoingCount = ongoingCount;
        const scope = buildAgentScope(agent);
        for (const suffix of [
          ...SETTLED_INVESTIGATION_KEYS,
          "investigations",
        ]) {
          // The health entry is the one this effect reads: it is polled.
          if (suffix === "health") continue;
          this.cache.invalidatePrefix([...scope, suffix]);
        }
      } else {
        this.previousOngoingCount = ongoingCount;
      }

      if (ongoingCount === 0) return;
      const timer = setInterval(() => {
        if (!this.doc.hidden) {
          void this.healthRef.refresh();
        }
      }, POLL_INTERVAL_MS);
      onCleanup(() => clearInterval(timer));
    });
  }

  refreshAll(): void {
    this.cache.invalidatePrefix(buildAgentScope(this.agentContext.agentKey()));
  }

  diagnoseInChat(insight: InsightView): void {
    this.rowActions.openDiagnoseChat(insight);
  }

  dismissInsight(insight: InsightView): void {
    this.rowActions.dismissInsight(insight, {
      table: () => this.failingTable(),
    });
  }

  prefetchInsight(insightId: string): void {
    this.rowActions.prefetchInsight(insightId);
  }

  writePeriod(period: OverviewPeriod): void {
    // The same page over other days: the scroll position stays.
    void this.router.navigate([], {
      relativeTo: this.route,
      queryParams: { days: period === DEFAULT_PERIOD ? null : period },
      queryParamsHandling: "merge",
      replaceUrl: true,
      scroll: "manual",
    });
  }
}
