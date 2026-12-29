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

import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  effect,
  inject,
  input,
  linkedSignal,
  signal,
  untracked,
  viewChild,
} from "@angular/core";
import { takeUntilDestroyed } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatButtonToggleModule } from "@angular/material/button-toggle";
import {
  type MatChipSelectionChange,
  MatChipsModule,
} from "@angular/material/chips";
import { MatIconModule } from "@angular/material/icon";
import {
  MatPaginatorIntl,
  MatPaginatorModule,
  type PageEvent,
} from "@angular/material/paginator";
import { MatTooltipModule } from "@angular/material/tooltip";
import { ActivatedRoute, Router, RouterLink } from "@angular/router";
import {
  AquaHttpService,
  type InvestigationsPageOptions,
} from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import {
  buildInFlightKey,
  buildInvestigationsPageKey,
  INVESTIGATIONS_PAGE_SIZE,
} from "../../data/query-keys";
import {
  type BarBucket,
  BarsPerDayChartComponent,
} from "../../design/bars-per-day-chart.component";
import type { ChartLegendItem, ReadoutFact } from "../../design/chart-types";
import type { DatatipModel } from "../../design/datatip.directive";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { PageFrameComponent } from "../../design/page-frame.component";
import {
  type PipelineEntryKey,
  type PipelineEntryLink,
  PipelineFunnelComponent,
} from "../../design/pipeline-funnel.component";
import { SearchFieldComponent } from "../../design/search-field.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import {
  type AmbientHealth,
  buildAgentScope,
  buildCounterQueryKey,
  type CounterQueryOptions,
  type Day,
  type InvestigationCounters,
  type InvestigationListItem,
  type InvestigationStatus,
  type InvestigationsPage,
  type Stats,
} from "../../lib/aqua-types";
import { type ChartTick, resolveCountAxis } from "../../lib/chart-buckets";
import { count } from "../../lib/counters";
import {
  formatCronExpression,
  formatCronWords,
  normalizeCron,
} from "../../lib/cron";
import {
  alignToDays,
  DASHBOARD_DAYS,
  dayKey,
  parseDay,
} from "../../lib/day-buckets";
import { isNoData } from "../../lib/failure";
import {
  formatAquaDate,
  formatAquaNumber,
  formatDayRange,
  formatUtcDay,
} from "../../lib/formatters";
import {
  DEFAULT_INVESTIGATION_SORT,
  type InvestigationTableSort,
  isDefaultInvestigationSort,
  sortInvestigations,
} from "../../lib/investigation-sort";
import {
  listInFlightInvestigations,
  listStalledInvestigations,
} from "../../lib/investigation-state";
import {
  extractReviewFocus,
  isAmbient,
  resolveTriggerKind,
  TRIGGER_HINTS,
  TRIGGER_KINDS,
  TRIGGER_NAMES,
  type TriggerKind,
} from "../../lib/investigation-summary";
import { deriveAmbientVerdict } from "../../lib/status-display";
import { shortenId } from "../../lib/utils";
import { CancelInvestigationService } from "../../shared/cancel-investigation.service";
import { InvestigationRowsTableComponent } from "../../shared/investigation-rows-table.component";
import { RunInvestigationButtonComponent } from "../../shared/run-investigation-button.component";
import { InvestigationDetailComponent } from "./investigation-detail.component";
import { type AttentionItem, buildAttentionItems } from "./needs-attention";
import { AquaPaginatorIntl } from "./paginator-intl";
import {
  isTablePageLoading,
  isWholeList,
  loadWholeInvestigationList,
  resolveLandingPage,
  resolveShownPage,
  resolveWholeListLandingPage,
} from "./table-page";

/** The rows of one kind, or of every kind. The page filters the rows
 *  itself over the whole list, so each of the four kinds has a choice. */
type TriggerFilter = "all" | TriggerKind;

/** A `?trigger=` value as a filter: the key of a kind, else every kind. */
function parseTriggerFilter(raw: string | null): TriggerFilter {
  return TRIGGER_KINDS.find((kind) => kind === raw) ?? "all";
}

/** What an empty table says under the filter of a kind. */
const NO_ROWS_OF_KIND: Readonly<Record<TriggerKind, string>> = {
  scheduled: "No scheduled investigations.",
  after_deployment: "No investigations after a deployment.",
  manual: "No manual investigations.",
  custom: "No custom investigations.",
};

/** The period of the page: the per-day counts, with every trigger. */
const DAILY_OPTIONS: CounterQueryOptions = { days: DASHBOARD_DAYS };

/** Coverage counts the investigations the monitoring starts on its own: one
 *  that a user starts reads the look-back again. */
const COVERAGE_OPTIONS: CounterQueryOptions = {
  days: DASHBOARD_DAYS,
  trigger: "ambient",
};

const IN_FLIGHT_STATUSES: readonly InvestigationStatus[] = [
  "pending",
  "running",
  "scheduled",
];

const ATTENTION_STATUSES: readonly InvestigationStatus[] = ["failed"];

const PAGE_SIZE_OPTIONS: readonly number[] = [15, 25, 50];

const DAILY_LEGEND: readonly ChartLegendItem[] = [
  { label: "Done", tone: "positive" },
  { label: "Failed", tone: "failed" },
];

const NO_RESULT_READOUT: readonly ReadoutFact[] = [
  {
    label: "No investigation is done or failed in the last 14 days.",
    value: "",
  },
];

interface DailyChart {
  readonly buckets: readonly BarBucket[];
  readonly ticks: readonly ChartTick[];
  readonly legend: readonly ChartLegendItem[];
  readonly restReadout: readonly ReadoutFact[];
  readonly openAsTable: boolean;
}

/** A `?page=` value as a page number: a whole number above 1, else 1. */
function parsePageNumber(raw: string | null): number {
  if (raw === null || !/^\d+$/.test(raw)) return 1;
  const page = Number(raw);
  return Number.isSafeInteger(page) && page > 1 ? page : 1;
}

function buildDailyChart(rows: readonly Day[]): DailyChart {
  let finished = 0;
  let failedTotal = 0;
  let investigations = 0;
  let max = 0;
  const buckets = alignToDays(rows, { span: DASHBOARD_DAYS }).map(
    ({ day, row }): BarBucket => {
      const label = formatUtcDay(day);
      if (!row) {
        return {
          key: day,
          label,
          value: null,
          description: "no investigation",
          cells: ["—", "—", "—"],
        };
      }
      const total = count(row.investigations);
      const failed = count(row.investigations_failed);
      const done =
        row.investigations_done === undefined
          ? Math.max(0, total - failed)
          : count(row.investigations_done);
      const other = Math.max(0, total - done - failed);
      finished += done;
      failedTotal += failed;
      investigations += total;
      max = Math.max(max, done + failed);
      const description = [
        `${formatAquaNumber(done)} done`,
        ...(failed > 0 ? [`${formatAquaNumber(failed)} failed`] : []),
        ...(other > 0
          ? [`${formatAquaNumber(other)} skipped, canceled or not finished`]
          : []),
      ].join(", ");
      return {
        key: day,
        label,
        value: done,
        failed,
        description,
        cells: [
          formatAquaNumber(done),
          formatAquaNumber(failed),
          formatAquaNumber(other),
        ],
      };
    },
  );
  const noResult = investigations > 0 && finished + failedTotal === 0;
  return {
    buckets,
    ticks: resolveCountAxis(max).ticks,
    legend: failedTotal > 0 ? DAILY_LEGEND : [],
    restReadout: noResult
      ? NO_RESULT_READOUT
      : [
          { label: "Done", value: formatAquaNumber(finished) },
          { label: "Failed", value: formatAquaNumber(failedTotal) },
        ],
    openAsTable: noResult,
  };
}

/**
 * Investigations page routed for both `/investigations` (what needs
 * attention, investigations per day, coverage, and the paged table of
 * windows) and `/investigations/:investigationId` (detail view).
 */
@Component({
  selector: "aqua-investigations-page",
  imports: [
    BarsPerDayChartComponent,
    EmptyStateComponent,
    ErrorStateComponent,
    InvestigationDetailComponent,
    InvestigationRowsTableComponent,
    LoadingStateComponent,
    MatButtonModule,
    MatButtonToggleModule,
    MatChipsModule,
    MatIconModule,
    MatPaginatorModule,
    MatTooltipModule,
    PageFrameComponent,
    SearchFieldComponent,
    PipelineFunnelComponent,
    RouterLink,
    RunInvestigationButtonComponent,
    SectionSheetComponent,
  ],
  providers: [{ provide: MatPaginatorIntl, useClass: AquaPaginatorIntl }],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (investigationId(); as id) {
      <aqua-investigation-detail [investigationId]="id" />
    } @else {
      <aqua-page-frame
        heading="Investigations"
        [subtitle]="pageSubtitle()"
        [refreshable]="true"
        [refreshing]="isRefreshing()"
        refreshTooltip="Refresh investigations"
        (refresh)="refreshAll()"
      >
        <aqua-run-investigation-button
          aquaPageActions
          class="page-action"
        />

        @if (attentionItems().length > 0) {
          <section role="region" aria-label="Needs attention">
            <ul class="aqua-notice-list">
              @for (item of attentionItems(); track item.kind) {
                <li
                  class="aqua-notice-row"
                  [class.aqua-notice-error]="item.icon === 'error'"
                  [class.aqua-notice-warning]="item.icon !== 'error'"
                >
                  <mat-icon
                    class="aqua-notice-icon"
                    [svgIcon]="item.icon"
                    aria-hidden="true"
                  />
                  <div class="aqua-notice-copy">
                    <p class="aqua-notice-title">
                      @if (item.investigationId; as invId) {
                        <a
                          class="aqua-link"
                          [routerLink]="['/investigations', invId]"
                          [queryParams]="agentQueryParams()"
                          >{{ item.title }}</a
                        >
                      } @else if (item.opensAttentionFilter) {
                        <a
                          class="aqua-link"
                          routerLink="/investigations"
                          [queryParams]="attentionQueryParams()"
                          >{{ item.title }}</a
                        >
                      } @else {
                        {{ item.title }}
                      }
                    </p>
                    @if (item.detail; as detail) {
                      <p class="aqua-notice-note attention-detail">
                        {{ detail }}
                      </p>
                    }
                  </div>
                  @if (item.cancellable; as inv) {
                    @if (!viewerMode()) {
                      <button
                        type="button"
                        matButton="outlined"
                        class="aqua-notice-action"
                        [attr.aria-label]="
                          'Cancel investigation ' + formatShortId(inv.investigation_id)
                        "
                        (click)="confirmCancel(inv)"
                      >
                        <mat-icon matButtonIcon svgIcon="stop" aria-hidden="true" />
                        <span>Cancel</span>
                      </button>
                    }
                  }
                </li>
              }
            </ul>
          </section>
        }

        <div
          class="summary-grid"
          [class.summary-grid-single]="dailyRef.error() && isNoDataError(dailyRef.error())"
        >
          @if (dailyRef.error(); as dErr) {
            @if (!isNoDataError(dErr)) {
              <aqua-section-sheet
                heading="Investigations per day"
                [headingTip]="dailyHeadingTip"
              >
                <aqua-error-state
                  leadIn="Couldn't load the investigations per day"
                  [error]="dErr"
                  (retry)="refreshAll()"
                />
              </aqua-section-sheet>
            }
          } @else {
            <aqua-section-sheet
              heading="Investigations per day"
              [headingTip]="dailyHeadingTip"
            >
              @if (dailyChart(); as chart) {
                <aqua-bars-per-day-chart
                  chartName="Investigations per day"
                  tone="positive"
                  [buckets]="chart.buckets"
                  [ticks]="chart.ticks"
                  [plotHeightPx]="164"
                  [legend]="chart.legend"
                  [restReadout]="chart.restReadout"
                  [tableColumns]="dailyTableColumns"
                  [tableColumnTips]="dailyTableColumnTips"
                  [openAsTable]="chart.openAsTable"
                  [selectable]="true"
                  [selectedKey]="dayFilter() ?? null"
                  emptyText="No investigations in the last 14 days."
                  (bucketSelected)="selectDay($event)"
                />
              } @else {
                <aqua-loading-state
                  label="Loading the investigations per day…"
                  variant="inline"
                  [rows]="3"
                />
              }
            </aqua-section-sheet>
          }

          <aqua-section-sheet
            heading="Pipeline"
            [headingTip]="pipelineHeadingTip"
            data-tour="pipeline"
          >
            @if (coverageError(); as cErr) {
              <aqua-error-state
                leadIn="Couldn't load the pipeline"
                [error]="cErr"
                (retry)="refreshAll()"
              />
            } @else if (pipelineCounters(); as counters) {
              <aqua-pipeline-funnel
                [counters]="counters"
                [emptyText]="coverageEmptyText()"
                [entryLinks]="pipelineLinks()"
              />
            } @else {
              <aqua-loading-state
                label="Loading the pipeline…"
                variant="inline"
                [rows]="4"
              />
            }
          </aqua-section-sheet>
        </div>

        <div class="aqua-toolbar">
          <div class="aqua-toolbar-start">
            <span class="aqua-toolbar-control">
              <span class="aqua-toolbar-label" aria-hidden="true">Trigger</span>
              <mat-button-toggle-group
                #triggerGroup
                aria-label="Trigger"
                [value]="triggerFilter()"
                (change)="setTriggerFilter($event.value)"
              >
                <mat-button-toggle value="all">All</mat-button-toggle>
                @for (kind of triggerKinds; track kind) {
                  <mat-button-toggle
                    [value]="kind"
                    [matTooltip]="triggerHints[kind]"
                    >{{ triggerNames[kind] }}</mat-button-toggle
                  >
                }
              </mat-button-toggle-group>
            </span>

            <mat-chip-listbox
              class="filter-chips"
              aria-label="Additional filters"
              multiple
            >
              <mat-chip-option
                [selected]="attentionOnly()"
                (selectionChange)="onAttentionChipChange($event)"
              >
                Failed or stalled
              </mat-chip-option>
            </mat-chip-listbox>

            @if (dayFilter(); as day) {
              <mat-chip-set aria-label="Active day filter">
                <mat-chip (removed)="clearDay()">
                  <!-- A keyboard stop, so the sentence of the filter opens
                       without a pointer too. -->
                  <span
                    tabindex="0"
                    [matTooltip]="
                      'Showing investigations whose window ended on ' +
                      formatDay(day) +
                      ' (UTC).'
                    "
                    >Day {{ formatDay(day) }}</span
                  >
                  <button
                    matChipRemove
                    type="button"
                    aria-label="Clear day filter"
                  >
                    <mat-icon svgIcon="close" aria-hidden="true" />
                  </button>
                </mat-chip>
              </mat-chip-set>
            }
          </div>

          <div class="aqua-toolbar-end">
            <aqua-search-field
              label="Search investigations"
              [value]="searchQuery()"
              (valueChange)="setSearchQuery($event)"
            />
          </div>
        </div>

        <aqua-section-sheet [padding]="hasRows() ? 'flush' : 'default'">
          @if (tableError(); as iErr) {
            <aqua-error-state
              leadIn="Couldn't load the investigations"
              [error]="iErr"
              (retry)="refreshAll()"
            />
          } @else if (isTableLoading()) {
            <aqua-loading-state
              label="Loading the investigations…"
              variant="inline"
              [rows]="6"
              [columns]="tableSkeletonColumns"
            />
          } @else {
            @if (hasRows()) {
              <aqua-investigation-rows-table
                #rowsTable
                [investigations]="tableRows()"
                [baselineInvestigations]="historyInvestigations()"
                [inFlight]="visibleLiveInvestigations()"
                [agentKey]="agentKey()"
                [canCancel]="!viewerMode()"
                [holdKey]="holdKey()"
                [sort]="tableSort()"
                (sortChange)="onSort($event)"
                (cancelRequested)="confirmCancel($event)"
              />
            } @else if (filterEmptyHeading(); as heading) {
              <!-- A filter without a match: the centered part and the way
                   out of the filter. -->
              <aqua-empty-state [heading]="heading" [compact]="true">
                <button
                  aquaEmptyActions
                  type="button"
                  matButton="tonal"
                  (click)="clearAllFilters()"
                >
                  {{ clearLabel() }}
                </button>
              </aqua-empty-state>
            } @else {
              <p class="aqua-empty-line">
                No investigations yet.
                @if (!viewerMode()) {
                  Run an investigation to evaluate recent trajectories.
                }
              </p>
            }
            @if (listNote(); as note) {
              <p class="aqua-table-note list-note">{{ note }}</p>
            }
            @if (showPaginator()) {
              <mat-paginator
                class="table-paginator aqua-tabular"
                aria-label="Pages of investigations"
                [length]="totalRows()"
                [pageIndex]="pageNumber() - 1"
                [pageSize]="pageSize()"
                [pageSizeOptions]="pageSizeOptions"
                showFirstLastButtons
                (page)="onPage($event)"
              />
            }
          }
        </aqua-section-sheet>
      </aqua-page-frame>
    }
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* The supporting line of an item is one line; the rest is cut. */
    .attention-detail {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* Two sheets side by side where the page has two columns. */
    .summary-grid {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: var(--app-space-l) var(--app-space-m);
      align-items: stretch;
    }

    .summary-grid-single {
      grid-template-columns: minmax(0, 1fr);
    }

    @container aqua-page (max-width: 999px) {
      .summary-grid {
        grid-template-columns: minmax(0, 1fr);
      }
    }

    /* On a phone the supporting line has room for two lines, so less of it
       is cut. */
    @media (max-width: 599px) {
      .attention-detail {
        display: -webkit-box;
        -webkit-box-orient: vertical;
        -webkit-line-clamp: 2;
        white-space: normal;
      }
    }

    .table-paginator {
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    /* Under the rows the note has the padding above it below it too. */
    .list-note {
      padding-bottom: var(--app-space-m);
    }
  `,
})
export class InvestigationsPageComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly cancelInvestigation = inject(CancelInvestigationService);
  private readonly destroyRef = inject(DestroyRef);

  /** Route param bound via `withComponentInputBinding()` on `/investigations/:investigationId`. */
  readonly investigationId = input<string | undefined>(undefined);

  private readonly triggerGroup = viewChild<unknown, ElementRef<HTMLElement>>(
    "triggerGroup",
    { read: ElementRef },
  );
  private readonly rowsTable =
    viewChild<InvestigationRowsTableComponent>("rowsTable");

  readonly triggerFilter = signal<TriggerFilter>("all");
  readonly attentionOnly = signal<boolean>(false);
  readonly dayFilter = signal<string | undefined>(undefined);
  readonly searchQuery = signal<string>("");
  /** 1-based, as in `?page=`. */
  readonly pageNumber = signal<number>(1);
  readonly pageSize = signal<number>(INVESTIGATIONS_PAGE_SIZE);

  readonly pageSizeOptions = PAGE_SIZE_OPTIONS;
  readonly triggerKinds = TRIGGER_KINDS;
  readonly triggerNames = TRIGGER_NAMES;
  readonly triggerHints = TRIGGER_HINTS;
  readonly dailyTableColumns = ["Done", "Failed", "Other"] as const;
  readonly dailyTableColumnTips: Readonly<Record<string, string>> = {
    Done: "Investigations whose window ended on the day and that are done.",
    Failed: "Investigations whose window ended on the day and that failed.",
    Other:
      "Investigations whose window ended on the day and that are not done and did not fail: skipped, canceled or not finished yet.",
  };
  readonly tableSkeletonColumns = [
    "minmax(0, 1.5fr)",
    "8rem",
    "7.5rem",
    "6.5rem",
    "7rem",
    "7rem",
  ] as const;
  readonly viewerMode = this.agentContext.viewerMode;
  readonly agentKey = this.agentContext.agentKey;

  private readonly isListView = computed(() => !this.investigationId());

  /** The column the table is sorted by; the order of the server is the
   *  newest window first. */
  readonly tableSort = signal<InvestigationTableSort>(
    DEFAULT_INVESTIGATION_SORT,
  );

  /** The trigger, the search text and an order other than the newest first
   *  are things the server does not have: with one of them the page reads
   *  every investigation, then filters, sorts and pages the rows itself, so
   *  a filter and a sort cover the rows of every page. */
  private readonly needsWholeList = computed(
    () =>
      this.triggerFilter() !== "all" ||
      Boolean(this.searchQuery().trim()) ||
      !isDefaultInvestigationSort(this.tableSort()),
  );

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly attentionQueryParams = computed(() =>
    this.agentContext.agentQueryParams({ attention: "1" }),
  );

  /** Where the counts of the pipeline lead: the trajectories that failed
   *  and the new insights of the period are read on Insights. */
  readonly pipelineLinks = computed<
    Partial<Record<PipelineEntryKey, PipelineEntryLink>>
  >(() => {
    const insights: PipelineEntryLink = {
      routerLink: ["/insights"],
      queryParams: this.agentQueryParams(),
      opens: "Insights",
    };
    return { failed: insights, insights };
  });

  /** The newest investigations: what the attention list and the header
   *  read, and the baseline of the table. */
  private readonly newestRef = this.cache.watch<InvestigationListItem[]>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "investigations"],
    () => this.api.getInvestigations(this.agentContext.agentKey()),
    { enabled: () => this.isListView() },
  );

  private readonly inFlightRef = this.cache.watch<InvestigationsPage>(
    () => buildInFlightKey(buildAgentScope(this.agentContext.agentKey())),
    () =>
      this.api.getInvestigationsPage(this.agentContext.agentKey(), {
        status: IN_FLIGHT_STATUSES,
        pageSize: 100,
      }),
    { enabled: () => this.isListView() },
  );

  /** The filters the server has. */
  private readonly serverFilters = computed<InvestigationsPageOptions>(() => ({
    ...(this.attentionOnly() ? { status: ATTENTION_STATUSES } : {}),
    ...(this.dayFilter() ? { day: this.dayFilter() } : {}),
  }));

  private readonly pageOptions = computed<InvestigationsPageOptions>(() => ({
    page: this.pageNumber(),
    pageSize: this.pageSize(),
    ...this.serverFilters(),
  }));

  /** One page of the server, or every investigation under a filter of the
   *  page itself. */
  private readonly pageRef = this.cache.watch<InvestigationsPage>(
    () => {
      const scope = buildAgentScope(this.agentContext.agentKey());
      return this.needsWholeList()
        ? [...buildInvestigationsPageKey(scope, this.serverFilters()), "whole"]
        : buildInvestigationsPageKey(scope, this.pageOptions());
    },
    () => {
      const agentKey = this.agentContext.agentKey();
      if (!this.needsWholeList()) {
        return this.api.getInvestigationsPage(agentKey, this.pageOptions());
      }
      const filters = this.serverFilters();
      return loadWholeInvestigationList((page, pageSize) =>
        this.api.getInvestigationsPage(agentKey, {
          ...filters,
          page,
          pageSize,
        }),
      );
    },
    { enabled: () => this.isListView() },
  );

  readonly dailyRef = this.cache.watch<Day[]>(
    () =>
      buildCounterQueryKey(
        this.agentContext.agentKey(),
        "daily",
        DAILY_OPTIONS,
      ),
    () => this.api.getDaily(this.agentContext.agentKey(), DAILY_OPTIONS),
    { enabled: () => this.isListView() },
  );

  private readonly statsRef = this.cache.watch<Stats>(
    () =>
      buildCounterQueryKey(
        this.agentContext.agentKey(),
        "stats",
        COVERAGE_OPTIONS,
      ),
    () => this.api.getStats(this.agentContext.agentKey(), COVERAGE_OPTIONS),
    { enabled: () => this.isListView() },
  );

  private readonly healthRef = this.cache.watch<AmbientHealth>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "health"],
    () => this.api.getHealth(this.agentContext.agentKey()),
    { enabled: () => this.isListView() },
  );

  readonly isRefreshing = computed(
    () =>
      this.newestRef.isFetching() ||
      this.inFlightRef.isFetching() ||
      this.pageRef.isFetching() ||
      this.dailyRef.isFetching() ||
      this.statsRef.isFetching() ||
      this.healthRef.isFetching(),
  );

  readonly historyInvestigations = computed(() => this.newestRef.data() ?? []);

  private readonly inFlightInvestigations = computed(
    () => this.inFlightRef.data()?.investigations ?? [],
  );

  /** Pending and running investigations that still show signs of life. */
  private readonly liveInvestigations = computed(() =>
    listInFlightInvestigations(this.inFlightInvestigations()),
  );

  /** The live investigations the strip above the table shows. They belong
   *  to the first page of every investigation: none under "Failed or stalled"
   *  or on a later page, and under a day only those whose window ended on
   *  it. */
  readonly visibleLiveInvestigations = computed<
    readonly InvestigationListItem[]
  >(() => {
    if (this.attentionOnly() || this.pageNumber() > 1) return [];
    const day = this.dayFilter();
    const trigger = this.triggerFilter();
    return this.liveInvestigations().filter((inv) => {
      if (day && dayKey(inv.window_end) !== day) return false;
      return trigger === "all" || resolveTriggerKind(inv) === trigger;
    });
  });

  readonly pageSubtitle = computed<string>(() => {
    const days = alignToDays<Day>([], { span: DASHBOARD_DAYS });
    const parts = [formatDayRange(days[0]?.day ?? "", days.at(-1)?.day ?? "")];
    const health = this.healthRef.data();
    if (health && deriveAmbientVerdict(health.verdict).key === "disabled") {
      parts.push("schedule paused");
    } else if (normalizeCron(health?.schedule ?? "")) {
      // A schedule of spaces only is no schedule. An expression without
      // words is shown as what it is.
      const schedule = normalizeCron(health?.schedule ?? "");
      const words = formatCronWords(schedule);
      parts.push(words ? `scheduled ${words}` : formatCronExpression(schedule));
    }
    const readUpTo = this.historyInvestigations()
      .filter(
        (inv) => isAmbient(inv) && (inv.status || "").toLowerCase() === "done",
      )
      .map((inv) => Date.parse(inv.window_end ?? ""))
      .filter((time) => Number.isFinite(time))
      .reduce(
        (latest, time) => Math.max(latest, time),
        Number.NEGATIVE_INFINITY,
      );
    if (Number.isFinite(readUpTo)) {
      parts.push(
        `trajectories read up to ${formatAquaDate(readUpTo, "short", Date.now(), "UTC")}`,
      );
    }
    parts.push("times in UTC");
    return parts.join(" · ");
  });

  readonly attentionItems = computed<readonly AttentionItem[]>(() =>
    buildAttentionItems(
      this.inFlightInvestigations(),
      this.historyInvestigations(),
      Date.now(),
    ),
  );

  readonly dailyChart = computed<DailyChart | null>(() => {
    const rows = this.dailyRef.data();
    return rows ? buildDailyChart(rows) : null;
  });

  /** Investigations of every trigger in the period; null until the days
   *  are read. */
  private readonly investigationsInPeriod = computed<number | null>(() => {
    const rows = this.dailyRef.data();
    if (!rows) return null;
    return alignToDays(rows, { span: DASHBOARD_DAYS }).reduce(
      (sum, { row }) => sum + count(row?.investigations),
      0,
    );
  });

  /** True when no investigation that the monitoring started on its own
   *  finished in the period. */
  private readonly onlyOnDemand = computed(
    () => this.statsRef.data()?.investigations === 0,
  );

  /** The days of the automatic investigations alone. Read only when none
   *  of them finished in the period: the others are then what the days of
   *  every trigger hold beyond these. */
  private readonly automaticDailyRef = this.cache.watch<Day[]>(
    () =>
      buildCounterQueryKey(
        this.agentContext.agentKey(),
        "daily",
        COVERAGE_OPTIONS,
      ),
    () => this.api.getDaily(this.agentContext.agentKey(), COVERAGE_OPTIONS),
    { enabled: () => this.isListView() && this.onlyOnDemand() },
  );

  /** An agent without telemetry is a state, not an error: the block then
   *  says that the period holds no trajectories. */
  readonly coverageError = computed(() => {
    const errors = [
      this.statsRef.error(),
      this.onlyOnDemand() ? this.dailyRef.error() : null,
      this.onlyOnDemand() ? this.automaticDailyRef.error() : null,
    ];
    return errors.find((error) => error && !isNoData(error)) ?? null;
  });

  readonly pipelineCounters = computed<Partial<InvestigationCounters> | null>(
    () => {
      const stats = this.statsRef.data();
      if (!stats) {
        return isNoData(this.statsRef.error()) ? {} : null;
      }
      // The sentence for a period without automatic investigations names the
      // count of the others, which the days hold.
      if (this.onlyOnDemand()) {
        const waitsForDays =
          (this.investigationsInPeriod() === null && !this.dailyRef.error()) ||
          (this.automaticDailyRef.data() === undefined &&
            !this.automaticDailyRef.error());
        if (waitsForDays) return null;
        return {};
      }
      return count(stats.trajectories_scanned) > 0 ? stats : {};
    },
  );

  readonly dailyHeadingTip: DatatipModel = {
    title: "Investigations per day",
    summary:
      "Done and failed investigations grouped by the UTC day on which each window ended. Select a day bar to filter the table.",
  };

  readonly pipelineHeadingTip: DatatipModel = {
    title: "Pipeline",
    summary:
      "The trajectories of the automatic investigations (scheduled and after deployment) by stage: all trajectories in the windows, sampled, evaluated (passed or failed their evaluation) and lost, and the insights first seen in the period. Lost are the sampled trajectories without a verdict.",
  };

  readonly coverageEmptyText = computed<string | null>(() => {
    if (!this.onlyOnDemand()) return null;
    // An automatic investigation that failed or is in flight is in the
    // table too: it is not one a user started.
    const automatic = alignToDays(this.automaticDailyRef.data() ?? [], {
      span: DASHBOARD_DAYS,
    }).reduce((sum, { row }) => sum + count(row?.investigations), 0);
    const onDemand = Math.max(
      0,
      (this.investigationsInPeriod() ?? 0) - automatic,
    );
    if (onDemand === 0) return null;
    const others =
      onDemand === 1
        ? "1 investigation started by a user is"
        : `${formatAquaNumber(onDemand)} investigations started by a user are`;
    return `No automatic investigation finished in this period, so the pipeline is not shown. ${others} in the table.`;
  });

  /** The page on screen: the rows of the last page read stay while the
   *  next one loads, so the table does not blink between pages. Rows of
   *  another agent, filter or day never stay, and neither does a page
   *  without rows: it would read as "no investigations" while the next page
   *  loads. */
  readonly shownPage = linkedSignal<
    { page: InvestigationsPage | undefined; scope: string },
    InvestigationsPage | undefined
  >({
    source: () => ({
      page: this.pageRef.data(),
      scope: JSON.stringify([
        this.agentContext.agentKey() ?? null,
        this.attentionOnly(),
        this.dayFilter() ?? null,
        // One page of a list never stands for the whole list: a filter
        // over it would say "none" of rows it has not read.
        this.needsWholeList(),
      ]),
    }),
    computation: ({ page, scope }, previous) =>
      resolveShownPage(
        page,
        previous?.source.scope === scope ? previous.value : undefined,
      ),
  });

  /** The page the reader lands on when this one is past the end: a page
   *  without rows after the last page the total names. Without a total from
   *  the server that is the first page. Null on a page that stays. */
  readonly landingPage = computed<number | null>(() => {
    if (!this.isListView()) return null;
    const page = this.pageRef.data();
    if (this.needsWholeList()) {
      // The rows of a whole list are counted after the filters of the page.
      return isWholeList(page)
        ? resolveWholeListLandingPage(
            this.filteredPageRows().length,
            this.pageNumber(),
            this.pageSize(),
          )
        : null;
    }
    return resolveLandingPage(page, this.pageNumber(), this.pageSize());
  });

  readonly isTableLoading = computed(() =>
    isTablePageLoading(this.shownPage(), this.landingPage()),
  );

  readonly tableError = computed(() =>
    this.pageRef.data() === undefined ? this.pageRef.error() : null,
  );

  /** The rows the server sent. With "Failed or stalled" the stalled
   *  investigations stand before the failed ones of the first page. */
  readonly pageRows = computed<readonly InvestigationListItem[]>(() => {
    const page = this.shownPage();
    const rows = page?.investigations ?? [];
    if (!this.attentionOnly()) return rows;
    if (!isWholeList(page) && this.pageNumber() > 1) return rows;
    const day = this.dayFilter();
    const stalled = listStalledInvestigations(
      this.inFlightInvestigations(),
    ).filter((inv) => !day || dayKey(inv.window_end) === day);
    const stalledIds = new Set(stalled.map((inv) => inv.investigation_id));
    return [
      ...stalled,
      ...rows.filter((inv) => !stalledIds.has(inv.investigation_id)),
    ];
  });

  /** The rows that match the trigger and the search text. */
  readonly filteredPageRows = computed<readonly InvestigationListItem[]>(() => {
    const query = this.searchQuery().trim().toLowerCase();
    const trigger = this.triggerFilter();
    const rows = this.pageRows();
    if (!query && trigger === "all") return rows;
    return rows.filter((inv) => {
      if (trigger !== "all" && resolveTriggerKind(inv) !== trigger) {
        return false;
      }
      if (!query) return true;
      const fields = [
        inv.investigation_id,
        inv.status,
        inv.trigger_type,
        extractReviewFocus(inv),
        inv.error,
        inv.window_start ? formatUtcDay(dayKey(inv.window_start) ?? "") : "",
        inv.window_end ? formatUtcDay(dayKey(inv.window_end) ?? "") : "",
      ];
      return fields.some((value) => value?.toLowerCase().includes(query));
    });
  });

  readonly hasRows = computed(
    () =>
      this.visibleLiveInvestigations().length > 0 ||
      this.filteredPageRows().length > 0,
  );

  /** The rows on screen: of a whole list, the page asked for, after the
   *  sort of the table. */
  readonly tableRows = computed<readonly InvestigationListItem[]>(() => {
    const rows = this.filteredPageRows();
    if (!isWholeList(this.shownPage())) return rows;
    const sorted = sortInvestigations(rows, this.tableSort(), Date.now());
    const start = (this.pageNumber() - 1) * this.pageSize();
    return sorted.slice(start, start + this.pageSize());
  });

  /** The rows of every page: what the paginator counts. */
  readonly totalRows = computed(() => {
    const page = this.shownPage();
    if (isWholeList(page)) return this.filteredPageRows().length;
    return page?.total ?? page?.investigations.length ?? 0;
  });

  readonly showPaginator = computed(
    () =>
      this.pageNumber() > 1 ||
      this.totalRows() > Math.min(...PAGE_SIZE_OPTIONS),
  );

  /** Says that a filter of the page read a part of the investigations. */
  readonly listNote = computed<string | null>(() => {
    const page = this.shownPage();
    return isWholeList(page) && page.truncated
      ? `The trigger filter, the search and the sort cover the newest ${formatAquaNumber(page.investigations.length)} investigations.`
      : null;
  });

  readonly holdKey = computed(
    () =>
      `${this.totalRows()}:${this.pageSize()}:${this.triggerFilter()}:${this.attentionOnly()}:${this.dayFilter() ?? ""}:${this.searchQuery().trim()}:${this.tableSort().active}:${this.tableSort().direction}`,
  );

  /** What an empty table says under a filter; null without a filter. */
  readonly filterEmptyHeading = computed<string | null>(() => {
    const query = this.searchQuery().trim();
    if (query) return `No investigation matches "${query}".`;
    if (this.attentionOnly()) return "No failed or stalled investigation.";
    const trigger = this.triggerFilter();
    if (trigger !== "all") return NO_ROWS_OF_KIND[trigger];
    const day = this.dayFilter();
    return day ? `No investigations on ${formatUtcDay(day)}.` : null;
  });

  /** The way out names what it clears: the search alone, or the filters. */
  readonly clearLabel = computed(() =>
    this.attentionOnly() ||
    this.triggerFilter() !== "all" ||
    this.dayFilter() !== undefined
      ? "Clear filters"
      : "Clear search",
  );

  constructor() {
    this.route.queryParamMap
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe((params) => {
        if (this.investigationId()) return;

        const rawTrigger = params.get("trigger");
        const rawAttention = params.get("attention");
        const rawPage = params.get("page");
        const rawDay = params.get("day");
        const trigger = parseTriggerFilter(rawTrigger);
        const page = parsePageNumber(rawPage);
        const day = parseDay(rawDay);

        this.triggerFilter.set(trigger);
        this.attentionOnly.set(rawAttention === "1");
        this.dayFilter.set(day);
        this.pageNumber.set(page);

        // Strip invalid or redundant values so the URL says what is shown.
        const dirty =
          (rawTrigger !== null && trigger === "all") ||
          (rawAttention !== null && rawAttention !== "1") ||
          (rawPage !== null && rawPage !== String(page)) ||
          rawPage === "1" ||
          (rawDay !== null && day === undefined);
        if (dirty) this.syncQueryParams();
      });

    // A page past the end: the reader lands on a page that has rows, with
    // one change of the URL.
    effect(() => {
      const landing = this.landingPage();
      if (landing === null) return;
      untracked(() => {
        this.pageNumber.set(landing);
        this.syncQueryParams();
      });
    });
  }

  formatDay(day: string): string {
    return formatUtcDay(day);
  }

  setTriggerFilter(next: TriggerFilter): void {
    this.triggerFilter.set(next);
    this.pageNumber.set(1);
    this.syncQueryParams();
  }

  /** A search starts on the first page of what it finds. */
  setSearchQuery(text: string): void {
    this.searchQuery.set(text);
    if (this.pageNumber() === 1) return;
    this.pageNumber.set(1);
    this.syncQueryParams();
  }

  setAttentionOnly(attention: boolean): void {
    this.attentionOnly.set(attention);
    this.pageNumber.set(1);
    this.syncQueryParams();
  }

  onAttentionChipChange(event: MatChipSelectionChange): void {
    if (!event.isUserInput) return;
    this.setAttentionOnly(event.selected);
  }

  selectDay(day: string): void {
    this.dayFilter.set(this.dayFilter() === day ? undefined : day);
    this.pageNumber.set(1);
    this.syncQueryParams();
  }

  clearDay(): void {
    this.dayFilter.set(undefined);
    this.pageNumber.set(1);
    this.syncQueryParams();
    // Keyboard focus moves to the filter beside the chip once it unmounts.
    queueMicrotask(() => {
      this.triggerGroup()
        ?.nativeElement.querySelector<HTMLElement>('[aria-checked="true"]')
        ?.focus();
    });
  }

  clearAllFilters(): void {
    this.triggerFilter.set("all");
    this.attentionOnly.set(false);
    this.dayFilter.set(undefined);
    this.searchQuery.set("");
    this.pageNumber.set(1);
    this.syncQueryParams();
  }

  /** A new order starts at its first page. */
  onSort(sort: InvestigationTableSort): void {
    this.tableSort.set(sort);
    this.pageNumber.set(1);
    this.syncQueryParams();
  }

  onPage(event: PageEvent): void {
    if (event.pageSize !== this.pageSize()) {
      this.pageSize.set(event.pageSize);
      this.pageNumber.set(1);
    } else {
      this.pageNumber.set(event.pageIndex + 1);
    }
    this.syncQueryParams();
  }

  refreshAll(): void {
    void this.newestRef.refresh();
    void this.inFlightRef.refresh();
    void this.pageRef.refresh();
    void this.dailyRef.refresh();
    void this.statsRef.refresh();
    if (this.onlyOnDemand()) void this.automaticDailyRef.refresh();
    void this.healthRef.refresh();
  }

  async confirmCancel(inv: InvestigationListItem): Promise<void> {
    const id = inv.investigation_id;
    if (await this.cancelInvestigation.confirmCancel(id)) {
      this.rowsTable()?.focusRow(id);
    }
  }

  isNoDataError(error: unknown): boolean {
    return isNoData(error);
  }

  formatShortId(id: string): string {
    return shortenId(id);
  }

  /** Writes the filters and the page into the URL of the open page. */
  private syncQueryParams(): void {
    const page = this.pageNumber();
    const trigger = this.triggerFilter();
    // The same page with other filters: the scroll position stays.
    void this.router.navigate([], {
      relativeTo: this.route,
      queryParams: this.agentContext.agentQueryParams({
        day: this.dayFilter() ?? null,
        trigger: trigger !== "all" ? trigger : null,
        attention: this.attentionOnly() ? "1" : null,
        page: page > 1 ? String(page) : null,
      }),
      replaceUrl: true,
      scroll: "manual",
    });
  }
}
