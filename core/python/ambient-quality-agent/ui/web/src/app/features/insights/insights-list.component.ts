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
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  effect,
  Injector,
  inject,
  linkedSignal,
  signal,
  viewChild,
} from "@angular/core";
import { toSignal } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatButtonToggleModule } from "@angular/material/button-toggle";
import {
  type MatChipSelectionChange,
  MatChipsModule,
} from "@angular/material/chips";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatFormFieldModule } from "@angular/material/form-field";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressBarModule } from "@angular/material/progress-bar";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MatSelectModule } from "@angular/material/select";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import { ActivatedRoute, Router, RouterLink } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import {
  loadOpenInsights,
  type OpenInsights,
  pruneOpenInsights,
} from "../../data/open-insights";
import { pendingDismissedInsightIds } from "../../data/pending-dismissals";
import { QueryCache } from "../../data/query-cache";
import {
  buildInsightSearchKey,
  buildInvestigationInsightsDailyKey,
  buildOpenInsightsKey,
  buildResolvedCountKey,
  buildResolvedInsightsKey,
} from "../../data/query-keys";
import {
  DatatipDirective,
  type DatatipModel,
} from "../../design/datatip.directive";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { MarkdownComponent } from "../../design/markdown.component";
import { PageFrameComponent } from "../../design/page-frame.component";
import { SearchFieldComponent } from "../../design/search-field.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import {
  buildAgentScope,
  type DailyTotals,
  type EffectiveConfigResponse,
  type InsightsPage,
  type InsightView,
  type InvestigationListItem,
} from "../../lib/aqua-types";
import { dayKey } from "../../lib/day-buckets";
import { describeFailure, formatFailureSnackbar } from "../../lib/failure";
import {
  formatAquaNumber,
  formatNounCount,
  formatUtcDay,
} from "../../lib/formatters";
import {
  compareText,
  sortRowsStable,
  type TableSort,
} from "../../lib/table-sort";
import { shortenId } from "../../lib/utils";
import { InsightRowActionsService } from "../../shared/insight-row-actions";
import {
  type InsightGrouping,
  InsightsTableComponent,
} from "../../shared/insights-table.component";
import {
  buildInsightsTableModel,
  INSIGHTS_DATATIP,
  type InsightsTableModel,
  type InsightTablePeriod,
  REVIEWED_UNIT_NOTICE,
  resolveNoOpenInsightsText,
  resolveRowAgent,
  SUB_AGENT_COLUMN_SENTENCE,
  SUB_AGENT_GROUP_LIMIT,
  shouldNameAgents,
} from "../../shared/insights-table-model";
import { MergeBarComponent } from "./merge-bar.component";

const SEARCH_DEBOUNCE_MS = 220;

/** A row of the Resolved panel. */
interface ResolvedRow {
  readonly id: string;
  readonly label: string;
  /** The agent the row names; null when the open rows name none. */
  readonly agent: string | null;
  /** The UTC days the insight was last seen and was resolved: "Nov 20". */
  readonly lastSeen: string | null;
  readonly resolved: string | null;
  /** The two days as keys ("2026-11-20"), for the order of their columns. */
  readonly lastSeenKey: string | null;
  readonly resolvedKey: string | null;
  readonly insight: InsightView;
}

type ResolvedColumn = "insight" | "agent" | "lastSeen" | "resolved";

/** Rows of one page of resolved insights. */
const RESOLVED_PAGE_SIZE = 25;

/** UTC days of per-day figures: "Now" and "Before" read 31 days. */
const DAILY_DAYS = 31;

/** Retired query parameters that a bookmarked link can still carry: read
 *  once, then taken out of the URL. */
const REMOVED_PARAMS = ["status", "sort", "page", "day"] as const;

/** The insights a table is built from, with the days they are measured on. */
interface InsightsSource {
  readonly insights: readonly InsightView[];
  readonly daily_totals?: DailyTotals | null;
}

/**
 * The insights that are open now (`/insights`): one table, grouped by age
 * or by sub-agent and sorted by the share of trajectories now, with a
 * search, a filter to the insights not diagnosed yet, undoable dismiss and
 * duplicate merging. Resolved insights are in a closed panel that loads when
 * it opens.
 */
@Component({
  selector: "aqua-insights-list",
  imports: [
    DatatipDirective,
    EmptyStateComponent,
    ErrorStateComponent,
    InsightsTableComponent,
    LoadingStateComponent,
    MarkdownComponent,
    MatButtonModule,
    MatButtonToggleModule,
    MatChipsModule,
    MatExpansionModule,
    MatFormFieldModule,
    MatIconModule,
    MatProgressBarModule,
    MatProgressSpinnerModule,
    MatSelectModule,
    MatSortModule,
    MatTableModule,
    MatTooltipModule,
    MergeBarComponent,
    PageFrameComponent,
    SearchFieldComponent,
    RouterLink,
    SectionSheetComponent,
  ],
  providers: [InsightRowActionsService],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-page-frame
      #frame
      heading="Insights"
      [headingTip]="insightsTip"
      [subtitle]="summaryLine()"
      [reserveSubtitle]="true"
      [refreshable]="true"
      [refreshing]="isFetching()"
      refreshTooltip="Refresh insights"
      (refresh)="refresh()"
    >
      <!-- The button is the projected action itself, so a header without
           it has no empty box among its actions. -->
      @if (!viewerMode() && !picking() && shownRows().length >= 2) {
        <button
          #mergeDuplicatesBtn
          aquaPageActions
          type="button"
          matButton="outlined"
          (click)="startPicking()"
        >
          <mat-icon matButtonIcon svgIcon="merge" aria-hidden="true" />
          <span>Merge duplicates</span>
        </button>
      }

      <div class="aqua-toolbar" data-tour="insights-toolbar">
        <div class="aqua-toolbar-start">
          @if (showGroupToggle()) {
            <span class="aqua-toolbar-control">
              <span class="aqua-toolbar-label" aria-hidden="true">Group by</span>
              <mat-button-toggle-group
                aria-label="Group by"
                [value]="grouping()"
                (change)="selectGrouping($event.value)"
              >
                <mat-button-toggle value="age">State</mat-button-toggle>
                <mat-button-toggle value="agent">Sub-agent</mat-button-toggle>
              </mat-button-toggle-group>
            </span>
          }

          @if (showPeriodToggle()) {
            <span class="aqua-toolbar-control">
              <span class="aqua-toolbar-label" aria-hidden="true">Period</span>
              <mat-button-toggle-group
                aria-label="Period"
                [value]="shownModel().period"
                (change)="selectPeriod($event.value)"
              >
                <mat-button-toggle value="now">{{ nowWord() }}</mat-button-toggle>
                <mat-button-toggle value="31d">Last 31 days</mat-button-toggle>
              </mat-button-toggle-group>
            </span>
          }

          @if (showAgentSelect()) {
            <span class="aqua-toolbar-control">
              <span class="aqua-toolbar-label" aria-hidden="true"
                >Sub-agent</span
              >
              <mat-form-field
                class="agent-field aqua-toolbar-select"
                appearance="outline"
                subscriptSizing="dynamic"
              >
                <mat-select
                  aria-label="Sub-agent"
                  [value]="agentFilter() ?? ''"
                  (selectionChange)="selectAgent($event.value)"
                >
                  <mat-option value="">All</mat-option>
                  @for (name of subAgents(); track name) {
                    <mat-option [value]="name">{{ name }}</mat-option>
                  }
                </mat-select>
              </mat-form-field>
            </span>
          }

          @if (showNotDiagnosedChip()) {
            <mat-chip-listbox
              #filterChips
              class="filter-chips"
              aria-label="Additional filters"
            >
              <mat-chip-option
                [selected]="notDiagnosedOnly()"
                (selectionChange)="onNotDiagnosedChange($event)"
              >
                Not diagnosed
              </mat-chip-option>
            </mat-chip-listbox>
          }

          @if (investigationId(); as invId) {
            <mat-chip-set aria-label="Active investigation filter">
              <mat-chip (removed)="clearInvestigation()">
                Investigation {{ shortenId(invId) }}
                <button
                  matChipRemove
                  type="button"
                  aria-label="Clear investigation filter"
                >
                  <mat-icon svgIcon="close" aria-hidden="true" />
                </button>
              </mat-chip>
            </mat-chip-set>
          }
        </div>

        <div class="aqua-toolbar-end">
          <aqua-search-field
            #searchField
            label="Search insights"
            [value]="searchDraft()"
            (valueChange)="onSearchChange($event)"
          />
        </div>
      </div>

      <!-- A read that the page starts by itself (a search, a filter). The
           bar of a refresh that the reader asked for is in the page frame. -->
      @if (isFetching() && !isInitialLoading() && !frame.refreshRunning()) {
        <mat-progress-bar mode="indeterminate" aria-label="Loading insights" />
      }

      @for (notice of notices(); track notice) {
        <div class="aqua-notice aqua-notice-neutral" role="note">
          <mat-icon svgIcon="info" class="aqua-notice-icon" aria-hidden="true" />
          <div class="aqua-notice-copy">
            <p class="aqua-notice-body">{{ notice }}</p>
          </div>
        </div>
      }

      @if (picking() && !viewerMode()) {
        <aqua-merge-bar
          #mergeBar
          [insights]="shownInsights()"
          [selected]="selected()"
          [merging]="merging()"
          (cancelMerge)="cancelPicking()"
          (confirmMerge)="executeMerge($event)"
        />
      }

      <aqua-section-sheet [bare]="showTable()">
        @if (isInitialLoading()) {
          <aqua-loading-state
            label="Loading the insights…"
            variant="inline"
            [rows]="5"
            [columns]="tableSkeletonColumns"
          />
        } @else if (queryError(); as err) {
          <aqua-error-state
            leadIn="Couldn't load the insights"
            [error]="err"
            (retry)="refresh()"
          />
        } @else if (showTable()) {
          <aqua-insights-table
            #table
            [model]="shownModel()"
            [groups]="grouping()"
            [cardPerGroup]="true"
            [rowMenu]="!viewerMode()"
            [selectable]="picking() && !viewerMode()"
            [selected]="selected()"
            [busyId]="dismissingId()"
            [listHref]="currentListHref()"
            (selectionToggled)="toggleSelect($event)"
            (diagnose)="diagnoseInChat($event)"
            (dismiss)="dismissInsight($event)"
            (rowEntered)="prefetchInsight($event)"
          />
        } @else if (hasActiveFilter()) {
          <aqua-empty-state [heading]="noMatchHeading()" [compact]="true">
            <button
              type="button"
              matButton="tonal"
              aquaEmptyActions
              (click)="clearFilters()"
            >
              {{ clearLabel() }}
            </button>
          </aqua-empty-state>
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

      @if (hasResolved()) {
      <mat-expansion-panel
        class="resolved-panel"
        [expanded]="resolvedOpen()"
        (opened)="resolvedOpen.set(true)"
        (closed)="resolvedOpen.set(false)"
      >
        <mat-expansion-panel-header>
          <mat-panel-title>Resolved&ngsp;</mat-panel-title>
          @if (resolvedDescription(); as description) {
            <mat-panel-description>{{
              description
            }}</mat-panel-description>
          }
        </mat-expansion-panel-header>

        @if (resolvedWanted()) {
          @if (resolvedRef.loading()) {
            <aqua-loading-state
              label="Loading the resolved insights…"
              variant="inline"
              [rows]="3"
              [columns]="resolvedSkeletonColumns"
            />
          } @else if (resolvedRef.error(); as resolvedError) {
            <aqua-error-state
              leadIn="Couldn't load the resolved insights"
              [error]="resolvedError"
              (retry)="resolvedRef.refresh()"
            />
          } @else if (resolvedRows().length === 0) {
            <p class="aqua-empty-line">No resolved insights.</p>
          } @else if (sortedResolvedRows().length === 0) {
            <p class="aqua-empty-line">
              No resolved insight matches "{{ searchQuery() }}".
            </p>
          } @else {
            <div class="resolved-scroll">
              <!-- The columns of the open tables, with the two days a
                   resolved insight has. The rows arrive in the order of the
                   server, which is no column: a third click on a header
                   returns to it. -->
              <table
                mat-table
                matSort
                class="aqua-table aqua-table-inset resolved-table"
                [dataSource]="sortedResolvedRows()"
                (matSortChange)="onResolvedSortChange($event)"
                aria-label="Resolved insights"
              >
                <ng-container matColumnDef="insight">
                  <th
                    mat-header-cell
                    *matHeaderCellDef
                    mat-sort-header="insight"
                    start="asc"
                    sortActionDescription="Sort by insight"
                    [aquaDatatip]="resolvedHeaderTips.insight"
                    [aquaDatatipAnchor]="resolvedInsightHead"
                  >
                    <span #resolvedInsightHead class="aqua-tip-trigger"
                      >Insight</span
                    >
                  </th>
                  <td mat-cell *matCellDef="let row">
                    <a
                      class="resolved-link"
                      [attr.data-insight-id]="row.id"
                      [routerLink]="['/insights', row.id]"
                      [queryParams]="agentQueryParams()"
                      [state]="{ listHref: currentListHref() }"
                      (click)="$event.stopPropagation()"
                    >
                      <aqua-markdown [markdown]="row.label" [inline]="true" />
                    </a>
                  </td>
                </ng-container>
                <ng-container matColumnDef="agent">
                  <th
                    mat-header-cell
                    *matHeaderCellDef
                    mat-sort-header="agent"
                    start="asc"
                    sortActionDescription="Sort by sub-agent"
                    class="resolved-agent-col"
                    [aquaDatatip]="resolvedHeaderTips.agent"
                    [aquaDatatipAnchor]="resolvedAgentHead"
                  >
                    <span #resolvedAgentHead class="aqua-tip-trigger"
                      >Sub-agent</span
                    >
                  </th>
                  <td mat-cell *matCellDef="let row" class="resolved-agent-col">
                    <span
                      class="aqua-mono resolved-agent"
                      [matTooltip]="row.agent ?? ''"
                      matTooltipShowDelay="500"
                      >{{ row.agent ?? absent }}</span
                    >
                  </td>
                </ng-container>
                <ng-container matColumnDef="lastSeen">
                  <th
                    mat-header-cell
                    *matHeaderCellDef
                    mat-sort-header="lastSeen"
                    start="desc"
                    arrowPosition="before"
                    sortActionDescription="Sort by last seen"
                    class="resolved-day-col resolved-seen-col"
                    [aquaDatatip]="resolvedHeaderTips.lastSeen"
                    [aquaDatatipAnchor]="resolvedSeenHead"
                    aquaDatatipAlign="end"
                  >
                    <span #resolvedSeenHead class="aqua-tip-trigger"
                      >Last seen</span
                    >
                  </th>
                  <td
                    mat-cell
                    *matCellDef="let row"
                    class="resolved-day-col resolved-seen-col aqua-tabular"
                  >
                    {{ row.lastSeen ?? absent }}
                  </td>
                </ng-container>
                <ng-container matColumnDef="resolved">
                  <th
                    mat-header-cell
                    *matHeaderCellDef
                    mat-sort-header="resolved"
                    start="desc"
                    arrowPosition="before"
                    sortActionDescription="Sort by resolved"
                    class="resolved-day-col"
                    [aquaDatatip]="resolvedHeaderTips.resolved"
                    [aquaDatatipAnchor]="resolvedDayHead"
                    aquaDatatipAlign="end"
                  >
                    <span #resolvedDayHead class="aqua-tip-trigger"
                      >Resolved</span
                    >
                  </th>
                  <td
                    mat-cell
                    *matCellDef="let row"
                    class="resolved-day-col aqua-tabular"
                  >
                    {{ row.resolved ?? absent }}
                  </td>
                </ng-container>
                <tr
                  mat-header-row
                  *matHeaderRowDef="resolvedColumns()"
                  class="resolved-head"
                ></tr>
                <tr
                  mat-row
                  *matRowDef="let row; columns: resolvedColumns()"
                  class="resolved-row aqua-table-clickable"
                  (click)="onResolvedRowClick($event, row.id)"
                  (auxclick)="onResolvedRowAuxClick($event, row.id)"
                ></tr>
              </table>
            </div>
            @if (resolvedRef.data()?.next_page_token) {
              <div class="resolved-more">
                <button
                  type="button"
                  matButton="text"
                  [aria-disabled]="loadingMoreResolved()"
                  (click)="loadMoreResolved()"
                >
                  @if (loadingMoreResolved()) {
                    <mat-spinner
                      matButtonIcon
                      class="aqua-button-spinner"
                      diameter="16"
                      strokeWidth="2"
                      aria-hidden="true"
                    />
                  }
                  @if (loadingMoreResolved()) {
                    <span>Loading…</span>
                  } @else {
                    <span>Show 25 more</span>
                  }
                </button>
              </div>
            }
          }
        }
      </mat-expansion-panel>
      }
    </aqua-page-frame>
  `,
  styles: `
    /* Room for a name of a sub-agent; the label stands before the field. */
    .agent-field {
      width: 200px;
      max-width: 100%;
    }

    /* A closed panel stands 24px under the block above it, as on every
       page. */
    .resolved-panel {
      margin-top: calc(var(--app-space-xxl) - var(--app-space-l));
    }

    /* A scroll box clips at its padding edge: the padding is the reach of
       the focus ring of a sort header (7px), and the margin takes it back,
       so the table stays where it is. The padding lies over the edge of
       the panel header, so only the table takes the pointer. */
    .resolved-scroll {
      overflow-x: auto;
      scrollbar-width: thin;
      margin: -7px;
      padding: 7px;
      pointer-events: none;
    }

    .resolved-table {
      pointer-events: auto;
    }

    .resolved-link {
      color: var(--mat-sys-on-surface);
      text-decoration: none;
      font-weight: var(--mat-sys-title-small-weight);
      overflow-wrap: anywhere;
    }

    /* The columns of the open tables: the sub-agent in the small code font
       in its 176px column, the days at the end as the age is. */
    .resolved-table th.resolved-agent-col,
    .resolved-table td.resolved-agent-col {
      box-sizing: border-box;
      width: 11rem;
      min-width: 11rem;
      padding-inline: 0 var(--app-space-xl);
      white-space: nowrap;
      color: var(--mat-sys-on-surface-variant);
    }

    .resolved-agent {
      display: block;
      max-width: calc(11rem - var(--app-space-xl));
      overflow: hidden;
      text-overflow: ellipsis;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .resolved-table th.resolved-day-col,
    .resolved-table td.resolved-day-col {
      width: 6.5rem;
      text-align: right;
      white-space: nowrap;
    }

    .resolved-table td.resolved-day-col {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* A narrow panel drops the sub-agent first and then the day an insight
       was last seen, as the open tables drop their columns. */
    .resolved-scroll {
      container: resolved-table / inline-size;
    }

    @container resolved-table (max-width: 799px) {
      .resolved-table th.resolved-agent-col,
      .resolved-table td.resolved-agent-col {
        display: none;
      }
    }

    @container resolved-table (max-width: 599px) {
      .resolved-table th.resolved-seen-col,
      .resolved-table td.resolved-seen-col {
        display: none;
      }
    }

    .resolved-more {
      display: flex;
      justify-content: center;
      padding-top: var(--app-space-s);
    }
  `,
})
export class InsightsListComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly destroyRef = inject(DestroyRef);
  private readonly injector = inject(Injector);
  private readonly rowActions = inject(InsightRowActionsService);

  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly table = viewChild<InsightsTableComponent>("table");
  private readonly mergeDuplicatesBtn = viewChild("mergeDuplicatesBtn", {
    read: ElementRef,
  });
  private readonly mergeBar = viewChild<MergeBarComponent>("mergeBar");
  private readonly searchField = viewChild<SearchFieldComponent>("searchField");
  private readonly filterChipsEl = viewChild("filterChips", {
    read: ElementRef,
  });

  readonly absent = "—";
  readonly shortenId = shortenId;
  /** The Sub-agent column stands where the open tables have it: when an
   *  open insight belongs to a sub-agent. */
  readonly resolvedColumns = computed<readonly ResolvedColumn[]>(() =>
    this.namesAgents()
      ? ["insight", "agent", "lastSeen", "resolved"]
      : ["insight", "lastSeen", "resolved"],
  );
  readonly resolvedSkeletonColumns = [
    "minmax(0, 1fr)",
    "6.5rem",
    "6.5rem",
  ] as const;
  readonly resolvedHeaderTips: Readonly<Record<ResolvedColumn, DatatipModel>> =
    {
      insight: {
        title: "Insight",
        summary:
          "An insight that investigations no longer see. A row opens the insight with its evidence.",
      },
      agent: {
        title: "Sub-agent",
        summary: SUB_AGENT_COLUMN_SENTENCE,
      },
      lastSeen: {
        title: "Last seen",
        summary: "The UTC day of the last investigation that saw the insight.",
      },
      resolved: {
        title: "Resolved",
        summary:
          "The UTC day AQuA resolved the insight. AQuA resolves an insight that no investigation saw for a number of days (set in Configuration).",
      },
    };
  readonly tableSkeletonColumns = [
    "minmax(0, 1fr)",
    "11rem",
    "5.5rem",
    "6.5rem",
    "4.5rem",
  ] as const;
  readonly viewerMode = this.agentContext.viewerMode;
  readonly insightsTip = INSIGHTS_DATATIP;

  private readonly queryParamMap = toSignal(this.route.queryParamMap, {
    initialValue: this.route.snapshot.queryParamMap,
  });

  readonly investigationId = computed(() => {
    const raw = this.queryParamMap().get("investigationId")?.trim();
    return raw || undefined;
  });

  /** The chip "Not diagnosed": `?hasRootCause=false`. */
  readonly notDiagnosedOnly = computed(
    () => this.queryParamMap().get("hasRootCause") === "false",
  );

  readonly searchQuery = computed(
    () => this.queryParamMap().get("q")?.trim() ?? "",
  );

  private readonly periodParam = computed<InsightTablePeriod>(() =>
    this.queryParamMap().get("period") === "31d" ? "31d" : "now",
  );

  private readonly groupParam = computed<"age" | "agent">(() =>
    this.queryParamMap().get("group") === "agent" ? "agent" : "age",
  );

  private readonly agentParam = computed(
    () => this.queryParamMap().get("subagent")?.trim() || null,
  );

  /**
   * Preserves in-progress trailing spaces while typing by only overwriting the
   * draft when the URL query changes away from `draft.trim()`.
   */
  readonly searchDraft = linkedSignal<string, string>({
    source: this.searchQuery,
    computation: (urlQuery, previous) => {
      const prev = previous?.value ?? "";
      return prev.trim() === urlQuery ? prev : urlQuery;
    },
  });

  readonly picking = signal(false);
  readonly merging = signal(false);
  readonly dismissingId = this.rowActions.dismissingId;
  readonly resolvedOpen = signal(false);
  readonly loadingMoreResolved = signal(false);

  /** Stays true once the panel was opened, so closing it keeps its rows. */
  readonly resolvedWanted = linkedSignal<boolean, boolean>({
    source: this.resolvedOpen,
    computation: (open, previous) => open || (previous?.value ?? false),
  });

  private searchTimer: ReturnType<typeof setTimeout> | null = null;

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly currentListHref = computed(() => {
    // Read the query so the address follows every change of a filter.
    this.queryParamMap();
    return this.router.url;
  });

  private readonly scope = computed(() =>
    buildAgentScope(this.agentContext.agentKey()),
  );

  /** Every open insight: the header counts, and the table without filters
   *  that need the server. */
  private readonly openRef = this.cache.watch<OpenInsights>(
    () => buildOpenInsightsKey(this.scope()),
    () => loadOpenInsights(this.api, this.agentContext.agentKey()),
  );

  /** The open insights without the ones whose dismissal waits for its
   *  undo, and the total lowered by as many. */
  private readonly openWithoutPending = computed(() => {
    const open = this.openRef.data();
    return open
      ? pruneOpenInsights(open, pendingDismissedInsightIds())
      : undefined;
  });

  /** The insights one investigation saw, for `?investigationId=`. */
  private readonly investigationRef = this.cache.watch<InsightsPage>(
    () =>
      buildInvestigationInsightsDailyKey(
        this.scope(),
        this.investigationId() ?? "",
      ),
    () =>
      this.api.getInsights(this.agentContext.agentKey(), {
        investigationId: this.investigationId(),
        pageSize: 100,
        dailyDays: DAILY_DAYS,
        dailyTrigger: "ambient",
      }),
    { enabled: () => this.investigationId() !== undefined },
  );

  /** True when the server holds more open insights than the page loaded: a
   *  search in the browser would miss the others, so it asks the server. */
  private readonly searchesServer = computed(
    () =>
      this.investigationId() === undefined &&
      this.openRef.data()?.truncated === true &&
      this.searchQuery() !== "",
  );

  private readonly searchRef = this.cache.watch<InsightsSource>(
    () =>
      buildInsightSearchKey(
        this.scope(),
        this.searchQuery(),
        this.notDiagnosedOnly() ? false : undefined,
      ),
    () => this.searchOpenInsights(),
    { enabled: () => this.searchesServer() },
  );

  private readonly resolvedCountRef = this.cache.watch<InsightsPage>(
    () => buildResolvedCountKey(this.scope()),
    () =>
      this.api.getInsights(this.agentContext.agentKey(), {
        status: "RESOLVED",
        pageSize: 1,
      }),
  );

  /** The loaded pages of resolved insights; read when the panel opens. */
  readonly resolvedRef = this.cache.watch<InsightsPage>(
    () => buildResolvedInsightsKey(this.scope()),
    () =>
      this.api.getInsights(this.agentContext.agentKey(), {
        status: "RESOLVED",
        orderBy: "recent",
        pageSize: RESOLVED_PAGE_SIZE,
      }),
    { enabled: () => this.resolvedWanted() },
  );

  private readonly configRef = this.cache.watch<EffectiveConfigResponse>(
    () => [...this.scope(), "effective-config"],
    () => this.api.getConfig(this.agentContext.agentKey()),
    { staleTime: 5 * 60_000, enabled: () => !this.viewerMode() },
  );

  /** The read the table is built from. */
  private readonly activeRef = computed(() => {
    if (this.investigationId() !== undefined) return this.investigationRef;
    return this.searchesServer() ? this.searchRef : this.openRef;
  });

  readonly isFetching = computed(() => this.activeRef().isFetching());

  readonly isInitialLoading = computed(() => {
    const state = this.activeRef().state();
    return (
      (state.status === "idle" || state.status === "loading") &&
      state.data === undefined
    );
  });

  readonly queryError = computed(() => {
    const state = this.activeRef().state();
    return state.status === "error" ? state.error : undefined;
  });

  private readonly source = computed<InsightsSource | undefined>(() =>
    this.activeRef().data(),
  );

  /** The insights that decide what the rows and the controls say about
   *  agents: every loaded open insight and not the rows of a search, so
   *  neither changes while the reader types. A list of one investigation
   *  decides on its own rows. An insight whose dismissal waits for its undo
   *  is left out, as it is from the rows. */
  private readonly agentInsights = computed(() => {
    const open = this.openWithoutPending();
    return this.investigationId() !== undefined || !open
      ? filterPendingDismissals(this.source()?.insights ?? [])
      : open.insights;
  });

  /** Whether the table has the Sub-agent column. */
  private readonly namesAgents = computed(() =>
    shouldNameAgents(this.agentInsights()),
  );

  /** Every row of the read, without the insights whose dismissal waits for
   *  its undo: the unit and the windows of the table come from these. */
  private readonly model = computed<InsightsTableModel>(() => {
    const source = this.source();
    return buildInsightsTableModel(
      filterPendingDismissals(source?.insights ?? []),
      source?.daily_totals,
      this.agentContext.shownName(),
      this.namesAgents(),
      this.periodParam(),
    );
  });

  /** The period switch needs a result day: without one the table has the
   *  lifetime alone. */
  readonly showPeriodToggle = computed(() =>
    Boolean(this.shownModel().windows),
  );

  /** The word of the first period, as the columns and the cards of the
   *  table say it: "Latest" when the newest day with evaluated trajectories
   *  is older than the last three days, else "Now". */
  readonly nowWord = computed(
    () => this.shownModel().windows?.now.word ?? "Now",
  );

  /** The sub-agents of the open insights, sorted; an insight without one
   *  counts under the observed agent's name. They come from the same
   *  insights as the Sub-agent column. */
  readonly subAgents = computed(() => {
    const fallback = this.agentContext.shownName();
    return [
      ...new Set(
        this.agentInsights().map((insight) =>
          resolveRowAgent(insight, fallback),
        ),
      ),
    ].sort();
  });

  /** The chip filters open insights: without one it has nothing to filter,
   *  unless it is the filter that left none. */
  readonly showNotDiagnosedChip = computed(
    () => this.notDiagnosedOnly() || this.model().rows.length > 0,
  );

  readonly showGroupToggle = computed(() => {
    const count = this.subAgents().length;
    return count >= 2 && count <= SUB_AGENT_GROUP_LIMIT;
  });

  /** The sub-agent `?subagent=` filters to: a name that an open insight
   *  has. A link of Overview carries it for any number of sub-agents. With
   *  one sub-agent the filter would keep every row. */
  readonly agentFilter = computed(() => {
    const name = this.agentParam();
    const agents = this.subAgents();
    return name && agents.length >= 2 && agents.includes(name) ? name : null;
  });

  /** The select stands for "Group by" above the limit. Under it the select
   *  is shown while a link filters the page, so that the reader sees the
   *  filter and can clear it. */
  readonly showAgentSelect = computed(
    () =>
      this.subAgents().length > SUB_AGENT_GROUP_LIMIT ||
      this.agentFilter() !== null,
  );

  readonly grouping = computed<InsightGrouping>(() =>
    this.groupParam() === "agent" && this.showGroupToggle() ? "agent" : "age",
  );

  /** The model with the rows the filters keep. */
  readonly shownModel = computed<InsightsTableModel>(() => {
    const model = this.model();
    const agent = this.agentFilter();
    const notDiagnosed = this.notDiagnosedOnly();
    // A search the server answered needs no second pass in the browser.
    const query = this.searchesServer() ? "" : this.searchQuery().toLowerCase();
    const rows = model.rows.filter(
      (row) =>
        (!notDiagnosed || !row.diagnosed) &&
        (agent === null || row.agent === agent) &&
        (query === "" || matchesInsight(row.insight, query)),
    );
    return rows.length === model.rows.length ? model : { ...model, rows };
  });

  readonly shownRows = computed(() => this.shownModel().rows);

  readonly shownInsights = computed<readonly InsightView[]>(() =>
    this.shownRows().map((row) => row.insight),
  );

  readonly showTable = computed(
    () =>
      !this.isInitialLoading() &&
      !this.queryError() &&
      this.shownRows().length > 0,
  );

  /** Resets the merge selection whenever the filters change. */
  readonly selected = linkedSignal<string, Set<string>>({
    source: () =>
      [
        this.investigationId() ?? "",
        this.searchQuery(),
        this.notDiagnosedOnly(),
        this.agentFilter() ?? "",
      ].join("|"),
    computation: () => new Set<string>(),
  });

  readonly hasActiveFilter = computed(() =>
    Boolean(
      this.notDiagnosedOnly() ||
        this.agentFilter() ||
        this.investigationId() ||
        this.searchQuery(),
    ),
  );

  /** Read only when the page has no open insight to show: the sentence
   *  then says whether an investigation has finished at all. */
  readonly investigationsRef = this.cache.watch<InvestigationListItem[]>(
    () => [...this.scope(), "investigations"],
    () => this.api.getInvestigations(this.agentContext.agentKey()),
    {
      enabled: () =>
        this.openRef.data() !== undefined && this.model().rows.length === 0,
    },
  );

  readonly noOpenInsightsText = computed(() =>
    resolveNoOpenInsightsText(
      this.source()?.daily_totals,
      this.investigationsRef.data(),
    ),
  );

  /** The scope of the page, said once: the insights that are open now. */
  readonly summaryLine = computed<string | null>(() => {
    const open = this.openWithoutPending();
    if (!open) return null;
    const notDiagnosed = open.insights.filter(
      (insight) => insight.has_root_cause !== true,
    ).length;
    const resolved = this.resolvedCountRef.data()?.total;
    return [
      `${formatAquaNumber(open.total)} open`,
      ...(resolved === undefined
        ? []
        : [`${formatAquaNumber(resolved)} resolved`]),
      // The loaded rows of a truncated list are a part of the open
      // insights: a count of them beside the total would be wrong.
      ...(open.truncated
        ? []
        : [`${formatAquaNumber(notDiagnosed)} not diagnosed`]),
    ].join(" · ");
  });

  /** Sentences above the table: the change of unit, and a partial list. */
  readonly notices = computed<readonly string[]>(() => {
    const notices: string[] = [];
    if (this.showTable() && this.shownModel().unit === "reviewed") {
      notices.push(REVIEWED_UNIT_NOTICE);
    }
    const open = this.openRef.data();
    // A search the server answered covers every open insight.
    if (
      open?.truncated &&
      this.investigationId() === undefined &&
      !this.searchesServer()
    ) {
      notices.push(
        `Showing ${formatAquaNumber(open.insights.length)} of ${formatAquaNumber(open.total)} open insights. Search to find the others.`,
      );
    }
    return notices;
  });

  /** The resolved insights with their two UTC days, as the open rows print
   *  days, and the agent where the open rows name one. */
  readonly resolvedRows = computed<readonly ResolvedRow[]>(() => {
    const namesAgents = this.namesAgents();
    const agentName = this.agentContext.shownName();
    return (this.resolvedRef.data()?.insights ?? []).map((insight) => {
      const lastSeen = dayKey(insight.last_investigation_at);
      const resolved = dayKey(insight.resolved_at);
      return {
        id: insight.insight_id,
        label: insight.refined_label || insight.label,
        agent: namesAgents ? resolveRowAgent(insight, agentName) : null,
        lastSeen: lastSeen ? formatUtcDay(lastSeen) : null,
        resolved: resolved ? formatUtcDay(resolved) : null,
        lastSeenKey: lastSeen,
        resolvedKey: resolved,
        insight,
      };
    });
  });

  /** The column and the direction of the Resolved table; null for the
   *  order of the server. */
  private readonly resolvedSort = signal<TableSort<ResolvedColumn> | null>(
    null,
  );

  /** The rows the panel shows: the ones the search of the page matches, in
   *  the chosen order. The search reads the fields it reads for the open
   *  insights. */
  readonly sortedResolvedRows = computed<readonly ResolvedRow[]>(() => {
    const query = this.searchQuery().toLowerCase();
    const rows = query
      ? this.resolvedRows().filter((row) => matchesInsight(row.insight, query))
      : this.resolvedRows();
    const sort = this.resolvedSort();
    if (sort === null) return rows;
    const readSortText = (row: ResolvedRow): string =>
      (sort.active === "insight"
        ? row.label
        : sort.active === "agent"
          ? row.agent
          : sort.active === "lastSeen"
            ? row.lastSeenKey
            : row.resolvedKey) ?? "";
    return sortRowsStable(rows, sort.direction, (a, b, dir) =>
      compareText(readSortText(a), readSortText(b), dir),
    );
  });

  /** The heading of the open insights without a match names the search. On
   *  a page with a Resolved panel it speaks of the open insights only: the
   *  panel under it says for itself whether a resolved insight matches. */
  readonly noMatchHeading = computed(() => {
    const query = this.searchQuery();
    const noun = this.hasResolved() ? "open insight" : "insight";
    return query ? `No ${noun} matches "${query}".` : `No ${noun} matches.`;
  });

  /** The way out names what it clears: the search alone, or the filters. */
  readonly clearLabel = computed(() =>
    this.notDiagnosedOnly() || this.agentFilter() || this.investigationId()
      ? "Clear filters"
      : "Clear search",
  );

  /** The panel is on the page only when it has something to open. */
  readonly hasResolved = computed(
    () => (this.resolvedCountRef.data()?.total ?? 0) > 0,
  );

  readonly resolvedDescription = computed<string | null>(() => {
    const count = this.resolvedCountRef.data()?.total;
    if (count === undefined) return null;
    const days = Number(
      this.configRef.data()?.config?.["insights_auto_resolve_days"],
    );
    return count > 0 && Number.isFinite(days) && days > 0
      ? `${formatNounCount(count, "insight")} · no investigation saw them for ${formatNounCount(days, "day")}`
      : formatNounCount(count, "insight");
  });

  constructor() {
    // A bookmarked link with retired parameters opens the page: the status
    // "resolved" opens the Resolved panel, and the parameters the page does
    // not read leave the URL.
    effect(() => {
      const params = this.queryParamMap();
      if (params.get("status") === "resolved") this.resolvedOpen.set(true);
      const patch: Record<string, null> = {};
      for (const name of REMOVED_PARAMS) {
        if (params.has(name)) patch[name] = null;
      }
      // The chip filters to the insights that are not diagnosed: "false" is
      // the one value the page reads.
      if (
        params.has("hasRootCause") &&
        params.get("hasRootCause") !== "false"
      ) {
        patch["hasRootCause"] = null;
      }
      if (Object.keys(patch).length > 0) this.updateParams(patch);
    });

    this.destroyRef.onDestroy(() => {
      if (this.searchTimer !== null) clearTimeout(this.searchTimer);
    });
  }

  refresh(): void {
    this.cache.invalidatePrefix([...this.scope(), "insights"]);
  }

  selectGrouping(value: "age" | "agent"): void {
    this.updateParams({ group: value === "agent" ? "agent" : null });
  }

  selectPeriod(value: InsightTablePeriod): void {
    this.updateParams({ period: value === "31d" ? "31d" : null });
  }

  selectAgent(name: string): void {
    this.updateParams({ subagent: name || null });
    // Under the limit the select leaves the toolbar with its filter, and
    // the focus with it.
    if (!name && this.subAgents().length <= SUB_AGENT_GROUP_LIMIT) {
      this.focusAfterChipRemoval();
    }
  }

  /** The chip also reports the selection the URL gave it: only a choice of
   *  the reader changes the URL. */
  onNotDiagnosedChange(change: MatChipSelectionChange): void {
    if (!change.isUserInput) return;
    this.updateParams({ hasRootCause: change.selected ? "false" : null });
  }

  /** Follows the search field. Typing waits before it changes the address;
   *  an emptied field (Escape, the clear button) changes it at once. */
  onSearchChange(value: string): void {
    if (value === "") {
      this.clearSearch();
      return;
    }
    this.searchDraft.set(value);
    if (this.searchTimer !== null) clearTimeout(this.searchTimer);
    this.searchTimer = setTimeout(() => {
      const trimmed = value.trim();
      this.updateParams({ q: trimmed || null });
    }, SEARCH_DEBOUNCE_MS);
  }

  clearSearch(): void {
    if (this.searchTimer !== null) clearTimeout(this.searchTimer);
    this.searchDraft.set("");
    this.updateParams({ q: null });
    this.searchField()?.focus();
  }

  clearInvestigation(): void {
    this.updateParams({ investigationId: null });
    this.focusAfterChipRemoval();
  }

  clearFilters(): void {
    if (this.searchTimer !== null) clearTimeout(this.searchTimer);
    this.searchDraft.set("");
    this.updateParams({
      q: null,
      hasRootCause: null,
      subagent: null,
      investigationId: null,
    });
    this.searchField()?.focus();
  }

  async loadMoreResolved(): Promise<void> {
    const current = this.resolvedRef.data();
    const pageToken = current?.next_page_token;
    if (!current || !pageToken || this.loadingMoreResolved()) return;
    const key = buildResolvedInsightsKey(this.scope());
    this.loadingMoreResolved.set(true);
    try {
      const next = await this.api.getInsights(this.agentContext.agentKey(), {
        status: "RESOLVED",
        orderBy: "recent",
        pageSize: RESOLVED_PAGE_SIZE,
        pageToken,
      });
      // The entry may have been read again while this page was fetched: the
      // page continues only the list whose token asked for it.
      if (this.cache.getData<InsightsPage>(key) !== current) return;
      this.cache.setData<InsightsPage>(key, {
        insights: [...current.insights, ...next.insights],
        total: next.total,
        next_page_token: next.next_page_token ?? null,
      });
      // The button leaves with the last page: the focus then goes to the
      // first insight that came with it.
      const firstNew = next.insights[0]?.insight_id;
      afterNextRender(
        () => {
          if (!firstNew || document.activeElement !== document.body) return;
          // Compared in script: an ID needs no escaping this way.
          [
            ...this.host.nativeElement.querySelectorAll<HTMLElement>(
              "a[data-insight-id]",
            ),
          ]
            .find((link) => link.dataset["insightId"] === firstNew)
            ?.focus();
        },
        { injector: this.injector },
      );
    } catch (err: unknown) {
      this.notifications.notifyFailure(
        formatFailureSnackbar(
          "Couldn't load the next resolved insights",
          describeFailure(err).cause,
        ),
      );
    } finally {
      this.loadingMoreResolved.set(false);
    }
  }

  startPicking(): void {
    this.picking.set(true);
    this.selected.set(new Set());
    afterNextRender(
      () => {
        if (!this.table()?.focusRowAt(0)) {
          this.mergeBar()?.focusCancel();
        }
      },
      { injector: this.injector },
    );
  }

  cancelPicking(): void {
    this.picking.set(false);
    this.selected.set(new Set());
    afterNextRender(
      () => {
        const mergeBtn = this.mergeDuplicatesBtn()?.nativeElement as
          | HTMLElement
          | undefined;
        if (mergeBtn) {
          mergeBtn.focus();
          return;
        }
        this.focusFallbackControl();
      },
      { injector: this.injector },
    );
  }

  toggleSelect(insightId: string): void {
    // The merge in flight works on the selection it started with.
    if (this.merging()) return;
    this.selected.update((prev) => {
      const next = new Set(prev);
      if (next.has(insightId)) next.delete(insightId);
      else next.add(insightId);
      return next;
    });
  }

  diagnoseInChat(insight: InsightView): void {
    this.rowActions.openDiagnoseChat(insight);
  }

  async executeMerge(targetInsightId: string): Promise<void> {
    const visibleIds = new Set(this.shownRows().map((row) => row.id));
    const sourceIds = [...this.selected()].filter(
      (id) => id !== targetInsightId && visibleIds.has(id),
    );
    if (sourceIds.length === 0 || this.merging()) return;

    const agentKey = this.agentContext.agentKey();
    this.merging.set(true);
    try {
      const settled = await Promise.allSettled(
        sourceIds.map((insightId) =>
          this.api.mergeInsights(agentKey, { insightId, targetInsightId }),
        ),
      );
      const succeeded: string[] = [];
      const failed: string[] = [];
      settled.forEach((res, idx) => {
        const id = sourceIds[idx];
        if (!id) return;
        if (res.status === "fulfilled") succeeded.push(id);
        else failed.push(id);
      });

      if (succeeded.length > 0) {
        const removed = new Set(succeeded);
        this.rowActions.pruneOpenInsightsCache(agentKey, removed);
        this.removeFromPageCaches(removed);
        this.rowActions.invalidateAfterMutation(agentKey, [
          targetInsightId,
          ...succeeded,
        ]);
      }

      if (failed.length === 0) {
        this.selected.set(new Set());
        this.picking.set(false);
        const msg = `${formatNounCount(succeeded.length, "duplicate")} merged`;
        this.notifications.notify(msg);
        afterNextRender(
          () => {
            const table = this.table();
            if (!table?.focusRow(targetInsightId) && !table?.focusRowAt(0)) {
              this.focusFallbackControl();
            }
          },
          { injector: this.injector },
        );
      } else {
        this.selected.set(new Set([targetInsightId, ...failed]));
        this.notifications.notifyFailure(
          `${formatAquaNumber(succeeded.length)} of ${formatNounCount(sourceIds.length, "duplicate")} merged: ${formatAquaNumber(failed.length)} failed`,
        );
      }
    } finally {
      this.merging.set(false);
    }
  }

  dismissInsight(insight: InsightView): void {
    this.rowActions.dismissInsight(insight, {
      table: () => this.table(),
      focusFallback: () => this.focusFallbackControl(),
      onCommitted: (id) => this.removeFromPageCaches(new Set([id])),
    });
  }

  prefetchInsight(insightId: string): void {
    this.rowActions.prefetchInsight(insightId);
  }

  /** Asks the server for the open insights that match the search: both open
   *  statuses, with the per-day figures the table compares. */
  private async searchOpenInsights(): Promise<InsightsSource> {
    const agentKey = this.agentContext.agentKey();
    const query = this.searchQuery();
    const notDiagnosed = this.notDiagnosedOnly();
    const pages = await Promise.all(
      ["NEW", "RECURRING"].map((status) =>
        this.api.getInsights(agentKey, {
          status,
          query,
          pageSize: 100,
          dailyDays: DAILY_DAYS,
          dailyTrigger: "ambient",
          ...(notDiagnosed ? { hasRootCause: false } : {}),
        }),
      ),
    );
    return {
      insights: pages.flatMap((page) => page.insights),
      daily_totals:
        pages.find((page) => page.daily_totals)?.daily_totals ?? null,
    };
  }

  private focusAfterChipRemoval(): void {
    afterNextRender(
      () => {
        const host = this.filterChipsEl()?.nativeElement as
          | HTMLElement
          | undefined;
        const chipBtn = host?.querySelector<HTMLElement>("button");
        if (chipBtn) {
          chipBtn.focus();
          return;
        }
        this.focusFallbackControl();
      },
      { injector: this.injector },
    );
  }

  private focusFallbackControl(): void {
    this.searchField()?.focus();
  }

  /** Takes merged or dismissed insights out of the search and investigation
   *  caches at once, so filtered rows do not wait for the next read. */
  private removeFromPageCaches(idsToRemove: ReadonlySet<string>): void {
    const found = this.searchRef.data();
    if (this.searchesServer() && found) {
      const remaining = found.insights.filter(
        (item) => !idsToRemove.has(item.insight_id),
      );
      if (remaining.length < found.insights.length) {
        this.cache.setData<InsightsSource>(
          buildInsightSearchKey(
            this.scope(),
            this.searchQuery(),
            this.notDiagnosedOnly() ? false : undefined,
          ),
          { ...found, insights: remaining },
        );
      }
    }
    const investigationId = this.investigationId();
    const seen = this.investigationRef.data();
    if (investigationId !== undefined && seen) {
      const remaining = seen.insights.filter(
        (item) => !idsToRemove.has(item.insight_id),
      );
      const removed = seen.insights.length - remaining.length;
      if (removed > 0) {
        this.cache.setData<InsightsPage>(
          buildInvestigationInsightsDailyKey(this.scope(), investigationId),
          {
            ...seen,
            insights: remaining,
            total: Math.max(0, seen.total - removed),
          },
        );
      }
    }
  }

  onResolvedSortChange(sort: Sort): void {
    this.resolvedSort.set(
      sort.direction
        ? { active: sort.active as ResolvedColumn, direction: sort.direction }
        : null,
    );
  }

  onResolvedRowClick(event: MouseEvent, insightId: string): void {
    if (this.shouldIgnoreResolvedPointer(event)) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey) {
      this.openResolvedInNewTab(insightId);
      return;
    }
    void this.router.navigate(["/insights", insightId], {
      queryParams: this.agentQueryParams() ?? undefined,
      state: { listHref: this.currentListHref() },
    });
  }

  onResolvedRowAuxClick(event: MouseEvent, insightId: string): void {
    if (event.button !== 1 || this.shouldIgnoreResolvedPointer(event)) return;
    event.preventDefault();
    this.openResolvedInNewTab(insightId);
  }

  private openResolvedInNewTab(insightId: string): void {
    const urlTree = this.router.createUrlTree(["/insights", insightId], {
      queryParams: this.agentQueryParams() ?? undefined,
    });
    const url = this.router.serializeUrl(urlTree);
    if (typeof window !== "undefined") {
      window.open(url, "_blank", "noopener");
    }
  }

  private shouldIgnoreResolvedPointer(event: MouseEvent): boolean {
    const selection =
      typeof window !== "undefined" ? window.getSelection()?.toString() : "";
    if (selection && selection.trim().length > 0) return true;
    const target = event.target;
    return (
      target instanceof Element &&
      target.closest('a, button, input, [role="button"]') !== null
    );
  }

  private updateParams(patch: Record<string, string | null>): void {
    // The same page with other filters: the scroll position stays.
    void this.router.navigate([], {
      relativeTo: this.route,
      queryParams: patch,
      queryParamsHandling: "merge",
      replaceUrl: true,
      scroll: "manual",
    });
  }
}

/** The insights without the ones whose dismissal waits for its undo. */
function filterPendingDismissals(
  insights: readonly InsightView[],
): InsightView[] {
  const pending = pendingDismissedInsightIds();
  return insights.filter((insight) => !pending.has(insight.insight_id));
}

/** Whether an insight matches a search, case-insensitively, in the fields
 *  a reader can see or paste: the two labels, the diagnosis, the sub-agent
 *  and the id. */
function matchesInsight(insight: InsightView, query: string): boolean {
  return [
    insight.refined_label,
    insight.label,
    insight.diagnosis,
    insight.agent_id,
    insight.insight_id,
  ].some((field) => field?.toLowerCase().includes(query));
}
