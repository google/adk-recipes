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

import { InputModalityDetector } from "@angular/cdk/a11y";
import { BreakpointObserver } from "@angular/cdk/layout";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  type ElementRef,
  effect,
  Injector,
  inject,
  input,
  model,
  output,
  signal,
  viewChild,
  viewChildren,
} from "@angular/core";
import { toSignal } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressBarModule } from "@angular/material/progress-bar";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { Router, RouterLink } from "@angular/router";
import { map } from "rxjs";
import { AquaHttpService } from "../api/aqua-http";
import { QueryCache } from "../data/query-cache";
import {
  DatatipDirective,
  type DatatipModel,
} from "../design/datatip.directive";
import { observeElementWidth } from "../design/element-width";
import { HoldHeightDirective } from "../design/hold-height.directive";
import { AquaNumberPipe } from "../design/pipes";
import { StatusDisplayComponent } from "../design/status-display.component";
import { TriggerBadgeComponent } from "../design/trigger-badge.component";
import {
  AGENT_SEARCH_PARAM,
  type AgentKey,
  buildAgentScope,
  type InvestigationListItem,
} from "../lib/aqua-types";
import {
  describePassRate,
  ESTIMATE_HELP,
  formatShare,
  hasEstimates,
} from "../lib/estimates";
import {
  formatAquaDate,
  formatAquaDuration,
  formatAquaNumber,
  formatNounCount,
  formatWindow,
} from "../lib/formatters";
import { count, RECURRING_OCCURRENCES_LABEL } from "../lib/counters";
import {
  DEFAULT_INVESTIGATION_SORT,
  type InvestigationSortColumn,
  type InvestigationTableSort,
  sortInvestigations,
} from "../lib/investigation-sort";
import { STALE_AFTER_MS, startedAt } from "../lib/investigation-state";
import {
  ABSENT,
  buildInvestigationStats,
  describeProgress,
  extractCurrentProgress,
  extractReviewFocus,
  isAmbient,
  isCancellable,
  computePassRate,
  resolveRowStateHint,
  resolveTriggerKind,
  TRIGGER_KINDS,
  TRIGGER_NAMES,
} from "../lib/investigation-summary";
import {
  deriveInvestigationStatus,
  derivePassRateChange,
  type StatusDisplay,
} from "../lib/status-display";
import { shortenId } from "../lib/utils";
import { computeTrajectoryCounts } from "../lib/trajectory-counts";

type RowsColumn =
  | "window"
  | "status"
  | "trigger"
  | "evaluated"
  | "passRate"
  | "insights";

const ALL_COLUMNS: readonly RowsColumn[] = [
  "window",
  "status",
  "trigger",
  "evaluated",
  "passRate",
  "insights",
];

/** In a region without room for every column the trigger is left out. */
const MEDIUM_COLUMNS: readonly RowsColumn[] = ALL_COLUMNS.filter(
  (column) => column !== "trigger",
);

/** In a narrower region the insights, whose note is the widest cell, are
 *  left out too. */
const NARROW_COLUMNS: readonly RowsColumn[] = [
  "window",
  "status",
  "evaluated",
  "passRate",
];

/** On a phone, and in a region without room for the narrow set. */
const COMPACT_COLUMNS: readonly RowsColumn[] = ["window", "status", "passRate"];

type TableWidth = "wide" | "medium" | "narrow" | "compact";

const COLUMNS_BY_WIDTH: Readonly<Record<TableWidth, readonly RowsColumn[]>> = {
  wide: ALL_COLUMNS,
  medium: MEDIUM_COLUMNS,
  narrow: NARROW_COLUMNS,
  compact: COMPACT_COLUMNS,
};

const PHONE_QUERY = "(max-width: 599px)";

/** The narrowest region for each column set: the fixed widths of its
 *  columns after "Window" with their gutters (160px status, 152px trigger,
 *  104px evaluated, 88px pass rate, 200px insights) and 304px for the
 *  widest window label on one line, a window with minutes that crosses
 *  midnight ("Dec 9, 7:52 AM – Dec 10, 7:52 AM"). */
const WIDE_REGION_PX = 1008;
const MEDIUM_REGION_PX = 856;
const NARROW_REGION_PX = 656;

/** The share of its sample an investigation may lose before the row says so. */
const LOST_WARNING_SHARE = 0.1;

/** Rows without trajectories fold into one from this many in a row. */
const FOLD_MIN_ROWS = 3;

interface LiveRow {
  readonly item: InvestigationListItem;
  readonly id: string;
  readonly idShort: string;
  /** The window, as its page and its later row name the investigation;
   *  the start time for one without a window. */
  readonly name: string;
  readonly status: StatusDisplay;
  readonly progressText: string;
  readonly progressPct: number | null;
  readonly showTrigger: boolean;
}

interface WindowRow {
  readonly kind: "row";
  readonly item: InvestigationListItem;
  readonly id: string;
  readonly idShort: string;
  readonly windowLabel: string;
  /** The label in the pieces that stay on one line: up to the dash, and
   *  after it. */
  readonly windowParts: readonly string[];
  readonly focus: string | null;
  readonly status: StatusDisplay;
  /** The warning beside the status of a row that lost more of its sample
   *  than `LOST_WARNING_SHARE`. */
  readonly lostWarning: StatusDisplay | null;
  /** False for a row that measured nothing: its count cells print a dash. */
  readonly counted: boolean;
  readonly evaluated: number;
  readonly shareRead: number | null;
  /** The share as every page prints a share: one decimal under 10, and
   *  "<0.1%" for a share that is not zero. */
  readonly shareReadText: string | null;
  readonly passRate: number | null;
  /** The rate as a status with the arrow and the color of its change
   *  against the scheduled investigation before; null without one, and for
   *  a rate that did not change. */
  readonly passRateChange: StatusDisplay | null;
  /** The change in words, for the tooltip and for a screen reader: "Up 2
   *  pts". Null without a scheduled investigation before. */
  readonly passRateChangeText: string | null;
  readonly insightsSeen: number;
  /** What changed in the insights against the scheduled investigation
   *  before: "1 new · 2 not seen". */
  readonly insightsNote: string | null;
  readonly rowDatatip: DatatipModel;
  readonly evaluatedDatatip: DatatipModel | null;
  readonly passRateDatatip: DatatipModel | null;
  readonly insightsDatatip: DatatipModel | null;
  /** False for an investigation the schedule started: the cell of the
   *  trigger marks the others. */
  readonly showTrigger: boolean;
  readonly cancellable: boolean;
  readonly foldable: boolean;
}

interface FoldRow {
  readonly kind: "fold";
  /** The id of the newest folded investigation. */
  readonly id: string;
  readonly text: string;
  /** True when the folded rows stand under the line. */
  readonly open: boolean;
}

type TableRow = WindowRow | FoldRow;

/**
 * The investigations of one server page as a table: one row per window,
 * newest first, with the counts of trajectories that every page shares.
 * Investigations in flight stand in a strip above the table and are not
 * repeated in it. Three or more rows in a row that read no trajectories
 * fold into one row that opens in place.
 */
/** What the mark of the pass rate cell says, after its definition. */
const PASS_RATE_ARROW_HELP =
  "The arrow and the color say whether it rose or dropped against the automatic investigation before (scheduled or after deployment). An investigation started by a user is not compared.";

@Component({
  selector: "aqua-investigation-rows-table",
  imports: [
    AquaNumberPipe,
    DatatipDirective,
    HoldHeightDirective,
    MatButtonModule,
    MatIconModule,
    MatProgressBarModule,
    MatSortModule,
    MatTableModule,
    RouterLink,
    StatusDisplayComponent,
    TriggerBadgeComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="stack">
      @if (liveRows().length > 0) {
        <div
          class="live-strip"
          [class.live-strip-bordered]="tableRows().length > 0"
          role="region"
          aria-label="Investigations in progress"
        >
          @for (live of liveRows(); track live.id) {
            <div class="live-row">
              <div class="live-main">
                <a
                  class="aqua-link live-link"
                  [routerLink]="['/investigations', live.id]"
                  [queryParams]="rowQueryParams()"
                >
                  <span class="live-time">{{ live.name }}</span>
                  <span class="id-mono aqua-mono">{{ live.idShort }}</span>
                </a>
                <aqua-status-display [status]="live.status" />
                @if (live.showTrigger) {
                  <aqua-trigger-badge [investigation]="live.item" />
                }
                <span class="live-progress-copy">{{ live.progressText }}</span>
              </div>
              @if (canCancel()) {
                <button
                  type="button"
                  matButton="outlined"
                  [attr.aria-label]="'Cancel investigation ' + live.idShort"
                  (click)="onCancel($event, live.item)"
                >
                  <mat-icon matButtonIcon svgIcon="stop" aria-hidden="true" />
                  <span>Cancel</span>
                </button>
              }
              <div class="live-bar">
                <mat-progress-bar
                  [mode]="
                    live.progressPct === null ? 'indeterminate' : 'determinate'
                  "
                  [value]="live.progressPct ?? 0"
                  [attr.aria-label]="
                    'Progress of investigation ' +
                    live.idShort +
                    ': ' +
                    live.progressText
                  "
                />
              </div>
            </div>
          }
        </div>
      }

      @if (tableRows().length > 0) {
        <!-- The frame carries the focus ring: the scroll region's edge fade
             would clip a ring drawn on the region itself. -->
        <div class="table-frame">
          <div
            #tableShell
            class="table-scroll"
            [aquaHoldHeight]="heldHeightKey()"
            [class.table-scroll--fade-start]="canScrollStart()"
            [class.table-scroll--fade-end]="canScrollEnd()"
            [attr.tabindex]="shellScrolls() ? 0 : null"
            role="region"
            aria-label="Investigations"
            (focusin)="revealFocused($event)"
          >
            <table
              mat-table
              matSort
              [dataSource]="tableRows()"
              [trackBy]="trackRow"
              class="aqua-table table"
              [class.table-compact]="isCompact()"
              [matSortActive]="activeSort().active"
              [matSortDirection]="activeSort().direction"
              matSortDisableClear
              (matSortChange)="onSortChange($event)"
              aria-label="Investigations"
            >
              <ng-container matColumnDef="window">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  mat-sort-header="window"
                  start="desc"
                  sortActionDescription="Sort by window"
                  class="window-col"
                  [aquaDatatip]="headerTips.window"
                  [aquaDatatipAnchor]="windowHead"
                >
                  <span #windowHead class="aqua-tip-trigger">Window</span>
                </th>
                <td mat-cell *matCellDef="let row" class="window-col">
                  <!-- The card of the row stands clear of every line of this
                       cell, also where the cell has the ID and the review
                       focus under the window. -->
                  <div class="window-cell" #windowCell>
                    <div class="window-line">
                      <a
                        #rowLink
                        class="row-link"
                        [attr.data-investigation-id]="row.id"
                        [routerLink]="['/investigations', row.id]"
                        [queryParams]="rowQueryParams()"
                        [aquaDatatip]="row.rowDatatip"
                        [aquaDatatipAnchor]="windowCell"
                        (click)="$event.stopPropagation()"
                      >
                        @for (part of row.windowParts; track $index) {
                          <span class="window-part">{{ part }}</span>
                          @if (!$last) {
                            &ngsp;
                          }
                        }
                        @if (row.windowLabel === absent) {
                          <span class="aqua-sr-only"
                            >Investigation {{ row.idShort }}</span
                          >
                        }
                      </a>
                      <span class="id-mono aqua-mono">{{ row.idShort }}</span>
                    </div>
                    @if (row.focus; as focus) {
                      <span class="focus-note aqua-kind-line">
                        <span class="aqua-icon-slot" aria-hidden="true">
                          <mat-icon
                            class="aqua-kind-icon"
                            svgIcon="tune"
                            aria-hidden="true"
                          />
                        </span>
                        <span class="focus-text">{{ focus }}</span>
                      </span>
                    }
                  </div>
                </td>
              </ng-container>

              <ng-container matColumnDef="status">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  mat-sort-header="status"
                  start="asc"
                  sortActionDescription="Sort by status"
                  class="status-col"
                  [aquaDatatip]="headerTips.status"
                  [aquaDatatipAnchor]="statusHead"
                >
                  <span #statusHead class="aqua-tip-trigger">Status</span>
                </th>
                <td mat-cell *matCellDef="let row" class="status-col">
                  <span class="status-cell">
                    <aqua-status-display [status]="row.status" />
                    @if (row.lostWarning; as warning) {
                      &ngsp;<aqua-status-display [status]="warning" />
                    }
                  </span>
                </td>
              </ng-container>

              <ng-container matColumnDef="trigger">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  mat-sort-header="trigger"
                  start="asc"
                  sortActionDescription="Sort by trigger"
                  class="trigger-col"
                  [aquaDatatip]="headerTips.trigger"
                  [aquaDatatipAnchor]="triggerHead"
                >
                  <span #triggerHead class="aqua-tip-trigger">Trigger</span>
                </th>
                <td mat-cell *matCellDef="let row" class="trigger-col">
                  @if (row.showTrigger) {
                    <aqua-trigger-badge [investigation]="row.item" />
                  } @else {
                    <!-- A plain word: only a user and a deployment have a
                         mark, so they stand out in a column of schedules. -->
                    <aqua-status-display [status]="scheduledTrigger" />
                  }
                </td>
              </ng-container>

              <ng-container matColumnDef="evaluated">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  mat-sort-header="evaluated"
                  start="desc"
                  arrowPosition="before"
                  sortActionDescription="Sort by evaluated"
                  class="num-col evaluated-col"
                  [aquaDatatip]="headerTips.evaluated"
                  [aquaDatatipAnchor]="evaluatedHead"
                  aquaDatatipAlign="end"
                >
                  <span #evaluatedHead class="aqua-tip-trigger">Evaluated</span>
                </th>
                <td #evaluatedCell mat-cell *matCellDef="let row" class="num-col evaluated-col aqua-tabular">
                  @if (row.counted) {
                    <span
                      class="pair"
                      [aquaDatatip]="row.evaluatedDatatip"
                      [aquaDatatipAnchor]="evaluatedCell"
                      aquaDatatipAlign="end"
                    >
                      <span>{{ row.evaluated | aquaNumber }}</span>
                      @if (row.shareReadText; as share) {
                        &ngsp;<span class="muted pair-note share-read">{{
                          share
                        }}</span>
                      }
                    </span>
                  } @else {
                    <span class="muted">{{ absent }}</span>
                  }
                </td>
              </ng-container>

              <ng-container matColumnDef="passRate">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  mat-sort-header="passRate"
                  start="desc"
                  arrowPosition="before"
                  sortActionDescription="Sort by pass rate"
                  class="num-col rate-col"
                  [aquaDatatip]="passRateHeaderTip()"
                  [aquaDatatipAnchor]="rateHead"
                  aquaDatatipAlign="end"
                >
                  <span #rateHead class="aqua-tip-trigger">Pass rate</span>
                </th>
                <td #rateCell mat-cell *matCellDef="let row" class="num-col rate-col aqua-tabular">
                  @if (row.passRate !== null) {
                    <span
                      class="strong"
                      [aquaDatatip]="row.passRateDatatip"
                      [aquaDatatipAnchor]="rateCell"
                      aquaDatatipAlign="end"
                    >
                      @if (row.passRateChange; as change) {
                        <aqua-status-display [status]="change" />&ngsp;<span
                          class="aqua-sr-only"
                          >{{
                          row.passRateChangeText
                        }}</span>
                      } @else {
                        {{ row.passRate | aquaNumber: "percent" }}
                      }
                    </span>
                  } @else {
                    <span class="muted">{{ absent }}</span>
                  }
                </td>
              </ng-container>

              <ng-container matColumnDef="insights">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  mat-sort-header="insights"
                  start="desc"
                  sortActionDescription="Sort by insights"
                  class="insights-col"
                  [aquaDatatip]="headerTips.insights"
                  [aquaDatatipAnchor]="insightsHead"
                  aquaDatatipAlign="end"
                >
                  <span #insightsHead class="aqua-tip-trigger">Insights</span>
                </th>
                <td #insightsCell mat-cell *matCellDef="let row" class="insights-col aqua-tabular">
                  @if (row.cancellable && canCancel()) {
                    <!-- An investigation that can still be cancelled has no
                         insights to count: its action stands here, so no
                         column comes and goes with such a row. -->
                    <button
                      type="button"
                      matButton="text"
                      class="row-action"
                      [attr.aria-label]="'Cancel investigation ' + row.idShort"
                      (click)="onCancel($event, row.item)"
                    >
                      Cancel
                    </button>
                  } @else if (row.counted) {
                    <span
                      class="pair"
                      [aquaDatatip]="row.insightsDatatip"
                      [aquaDatatipAnchor]="insightsCell"
                      aquaDatatipAlign="end"
                    >
                      <span
                        class="insights-count"
                        [class.muted]="row.insightsSeen === 0"
                        >{{ row.insightsSeen | aquaNumber }}</span
                      >
                      @if (row.insightsNote; as note) {
                        &ngsp;<span class="muted pair-note">{{ note }}</span>
                      }
                    </span>
                  } @else {
                    <!-- In the slot of the counts, so it stands under them. -->
                    <span class="insights-count muted">{{ absent }}</span>
                  }
                </td>
              </ng-container>

              <ng-container matColumnDef="fold">
                <td
                  mat-cell
                  *matCellDef="let row"
                  class="fold-cell"
                  [attr.colspan]="visibleColumns().length"
                >
                  <!-- The line stays in place as a toggle, so the keyboard
                       focus stays on its button. -->
                  <div class="fold-line">
                    <span>{{ row.text }}</span>
                    <button
                      type="button"
                      matButton="text"
                      [attr.aria-expanded]="row.open"
                      [attr.aria-label]="
                        (row.open ? 'Hide ' : 'Show ') + row.text
                      "
                      (click)="toggleFold(row)"
                    >
                      {{ row.open ? "Hide" : "Show" }}
                    </button>
                  </div>
                </td>
              </ng-container>

              <tr
                mat-header-row
                *matHeaderRowDef="visibleColumns()"
                class="head-row"
              ></tr>
              <tr
                mat-row
                *matRowDef="let row; columns: visibleColumns()"
                class="data-row aqua-table-clickable"
                animate.enter="aqua-enter-fade"
                (click)="onRowClick($event, row.item)"
                (auxclick)="onRowAuxClick($event, row.item)"
              ></tr>
              <tr
                mat-row
                *matRowDef="let row; columns: foldColumns; when: isFold"
                class="fold-row"
              ></tr>
            </table>
          </div>
        </div>
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .stack {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    /* The inset of a table cell, so the strip starts where the rows of the
       table and the text of the other sheets start. */
    .live-strip {
      padding: var(--app-space-l);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .live-strip-bordered {
      border-bottom: var(--app-border-width) solid
        var(--mat-sys-outline-variant);
    }

    .live-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s) var(--app-space-l);
      padding-bottom: var(--app-space-m);
      border-bottom: var(--app-border-width) solid
        var(--mat-sys-outline-variant);
    }

    .live-row:last-child {
      padding-bottom: 0;
      border-bottom: 0;
    }

    .live-main {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s) var(--app-space-m);
      min-width: 0;
      flex: 1 1 260px;
    }

    /* A text link (.aqua-link): the row around it is not a link, so the
       link shows its underline. */
    .live-link {
      display: inline-flex;
      align-items: baseline;
      gap: var(--app-space-s);
    }

    .live-time {
      font-weight: var(--mat-sys-title-small-weight);
    }

    .live-progress-copy {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .live-bar {
      flex: 1 0 100%;
    }

    /* The box of the focus ring of the scroll region inside it. */
    .table-frame {
      min-width: 0;
    }

    .table-frame:has(> .table-scroll:focus-visible) {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: -3px;
      border-radius: var(--mat-sys-corner-large);
    }

    /* Horizontal scroll region. A wide table keeps its type size and its
       column gutters and scrolls sideways; an edge that still has content
       past it fades out over 48px, and a control that is brought into view
       stops clear of a faded edge. */
    .table-scroll {
      --fade-start: 0px;
      --fade-end: 0px;

      position: relative;
      box-sizing: border-box;
      width: 100%;
      overflow-x: auto;
      scroll-padding-inline: var(--fade-start) var(--fade-end);
      scrollbar-width: thin;
    }

    .table-scroll:focus-visible {
      outline: none;
    }

    .table-scroll--fade-start {
      --fade-start: calc(var(--app-space-xxl) * 2);
    }

    .table-scroll--fade-end {
      --fade-end: calc(var(--app-space-xxl) * 2);
    }

    .table-scroll--fade-start,
    .table-scroll--fade-end {
      -webkit-mask-image: linear-gradient(
        to right,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
      mask-image: linear-gradient(
        to right,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
    }

    .table-scroll--fade-start:dir(rtl),
    .table-scroll--fade-end:dir(rtl) {
      -webkit-mask-image: linear-gradient(
        to left,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
      mask-image: linear-gradient(
        to left,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
    }

    /* No fill of its own: the table shows the card it sits on. */
    .table {
      width: 100%;
      background-color: transparent;
    }

    .num-col {
      text-align: right;
      white-space: nowrap;
    }

    /* A button is taller than a line of cell text: it must not make its row
       taller than the others. */
    .row-action,
    .fold-line button {
      margin-block: calc(
        (var(--app-button-height-small) - var(--mat-sys-body-medium-line-height)) /
          -2
      );
    }

    .window-cell {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: var(--app-space-xxs);
    }

    /* The window and the muted short ID after it on one line, so a row has
       the height of the rows of Overview and Insights; the ID wraps under
       a window that leaves it no room. */
    .window-line {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: 0 var(--app-space-s);
    }

    /* First column: emphasized title-small weight matching Insights rows. */
    .row-link {
      color: var(--mat-sys-on-surface);
      text-decoration: none;
      font-weight: var(--mat-sys-title-small-weight);
    }

    /* The ring of the link has the corners of the ring of an insight row. */
    .row-link:focus-visible {
      border-radius: var(--mat-sys-corner-extra-small);
    }

    /* The window may break after its dash and nowhere else. A table with
       room keeps it on one line; a table that would be wider than its sheet
       breaks it there before it scrolls sideways. */
    .window-part {
      white-space: nowrap;
    }

    .id-mono,
    .focus-note {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      white-space: nowrap;
    }

    .focus-note {
      max-width: 26rem;
    }

    /* The note is cut after its icon, where it is longer than its room. */
    .focus-text {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .status-cell {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-s);
      white-space: nowrap;
    }

    /* In the compact set a note wraps, so it does not set the width of the
       first column. */
    .table-compact .focus-note {
      max-width: none;
      white-space: normal;
    }

    /* In the compact set the warning may stand under the status. */
    .table-compact .status-cell {
      flex-wrap: wrap;
      gap: var(--app-space-xxs) var(--app-space-s);
    }

    .muted {
      color: var(--mat-sys-on-surface-variant);
    }

    /* The pass rate is the figure of the row, in the weight of the status
       mark that holds it when it changed. */
    .strong {
      font-weight: var(--mat-sys-title-small-weight);
    }

    /* A number and the smaller note after it. The notes of a column are
       equally wide, so its numbers stand under each other. */
    .pair {
      display: inline-flex;
      align-items: baseline;
      justify-content: flex-end;
    }

    .pair-note {
      display: inline-block;
      margin-inline-start: var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      text-align: right;
      white-space: nowrap;
    }

    /* "<0.1%": the share of a sample in a very large window. */
    .share-read {
      min-width: 5ch;
    }

    /* The insights read from the left as the window and its ID do: the
       count, then what changed right after it. The counts are right-aligned
       in a slot of three digits, so they stand under each other and every
       note starts at the same place. */
    .insights-col {
      white-space: nowrap;
    }

    .insights-count {
      display: inline-block;
      min-width: 3ch;
      text-align: right;
    }

    /* Every column after the window has a fixed width and the window takes
       the rest, so a filter or another page does not move a column: the
       widths come from the header cells, not from the rows on the page. The
       compact set keeps the widths of its content. */
    .table:not(.table-compact) {
      table-layout: fixed;
    }

    /* The widths are those of the content: the gutter of a cell, wider on
       the last one, comes on top. */
    .table:not(.table-compact) .status-col,
    .table:not(.table-compact) .trigger-col,
    .table:not(.table-compact) .evaluated-col,
    .table:not(.table-compact) .rate-col,
    .table:not(.table-compact) .insights-col {
      box-sizing: content-box;
    }

    .table:not(.table-compact) .status-col {
      width: 9rem;
    }

    .table:not(.table-compact) .trigger-col {
      width: 8.5rem;
    }

    .table:not(.table-compact) .evaluated-col {
      width: 5.5rem;
    }

    .table:not(.table-compact) .rate-col {
      width: 4.5rem;
    }

    /* A gutter before the count keeps it apart from the pass rate, which
       ends at the right edge of its cell. */
    .table:not(.table-compact) .insights-col {
      width: 10.5rem;
      padding-inline-start: var(--app-space-l);
    }

    .data-row {
      cursor: pointer;
      transition: background-color var(--app-duration-fast)
        var(--app-easing-standard);
    }

    .data-row:hover {
      background-color: var(--app-state-hover);
    }

    .fold-cell {
      color: var(--mat-sys-on-surface-variant);
    }

    .fold-line {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: var(--app-space-xs) var(--app-space-m);
    }
  `,
})
export class InvestigationRowsTableComponent {
  private readonly router = inject(Router);
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly breakpoints = inject(BreakpointObserver);
  private readonly injector = inject(Injector);
  private readonly inputModality = inject(InputModalityDetector);

  readonly absent = ABSENT;
  readonly scheduledTrigger: StatusDisplay = {
    key: "scheduled",
    label: TRIGGER_NAMES.scheduled,
    presentation: "plain",
  };
  readonly foldColumns = ["fold"] as const;
  /** The card of the pass rate header: the definition follows the rows,
   *  an estimate for all trajectories or the rate of the sample. */
  readonly passRateHeaderTip = computed<DatatipModel>(() => {
    const counted = this.investigations().filter(
      (item) => count(item.counters?.trajectories_evaluated) > 0,
    );
    const estimated =
      counted.length === 0 ||
      counted.some((item) => hasEstimates(item.counters));
    return {
      title: "Pass rate",
      summary: `${describePassRate(estimated)} ${PASS_RATE_ARROW_HELP}`,
    };
  });

  readonly headerTips: Readonly<
    Record<
      "window" | "status" | "trigger" | "evaluated" | "insights",
      DatatipModel
    >
  > = {
    window: {
      title: "Window",
      summary:
        "The time, in UTC, whose trajectories the investigation reads, with the short ID of the investigation. An investigation that has not started shows when it is due.",
    },
    status: {
      title: "Status",
      summary: `Where the investigation stands: waiting, pending, running, done, failed, canceled or skipped. Waiting: due at a set time after a deployment of the agent. Pending: accepted and not running yet. Stalled: pending or running, with no update for ${STALE_AFTER_MS / 60_000} minutes. No data: the agent has no trajectories to evaluate yet. A warning beside the status counts the sampled trajectories that were lost: the ones without a verdict.`,
    },
    trigger: {
      title: "Trigger",
      summary: `The kind of the investigation: ${TRIGGER_KINDS.map((kind) => TRIGGER_NAMES[kind]).join(", ")}. The schedule starts nearly all of them, so a row has an icon and a color only for the other kinds.`,
    },
    evaluated: {
      title: "Evaluated",
      summary:
        "Sampled trajectories that got a verdict: passed or failed, and their share of all trajectories in the window.",
    },
    insights: {
      title: "Insights",
      summary:
        "Insights seen in the window. The note says how many are new, and how many of the automatic investigation before (scheduled or after deployment) were not seen again.",
    },
  };

  /** The rows of one server page, newest first. */
  readonly investigations = input.required<readonly InvestigationListItem[]>();
  /** Optional wider chronological history used to compute Change for the last visible row. */
  readonly baselineInvestigations = input<readonly InvestigationListItem[]>([]);
  /** The column the rows are sorted by. The table sorts the rows it is
   *  given; a page that has more rows than it gives binds this and sorts its
   *  whole list the same way before it takes the rows of a page. */
  readonly sort = model<InvestigationTableSort>(DEFAULT_INVESTIGATION_SORT);
  /** The investigations in flight: drawn in the strip above the table and
   *  left out of the table. */
  readonly inFlight = input<readonly InvestigationListItem[]>([]);
  readonly agentKey = input<AgentKey>(undefined);
  readonly canCancel = input(false);
  /** What defines the pages of the table: while it is unchanged the table
   *  keeps the height of its tallest page. */
  readonly holdKey = input<unknown>(null);
  readonly now = input<number | null>(null);

  readonly cancelRequested = output<InvestigationListItem>();

  private readonly tableShell =
    viewChild<ElementRef<HTMLDivElement>>("tableShell");
  private readonly rowLinks =
    viewChildren<ElementRef<HTMLAnchorElement>>("rowLink");

  readonly shellScrolls = signal(false);
  /** True while the scroll region has content past its start edge. */
  readonly canScrollStart = signal(false);
  /** True while the scroll region has content past its end edge. */
  readonly canScrollEnd = signal(false);

  /** The folds that were opened, by the id of their newest investigation. */
  private readonly openedFolds = signal<ReadonlySet<string>>(new Set());

  private readonly isPhone = toSignal(
    this.breakpoints.observe(PHONE_QUERY).pipe(map(({ matches }) => matches)),
    { initialValue: false },
  );

  /** The width of the region the table scrolls in: the host is as wide. */
  private readonly regionWidthPx = observeElementWidth();

  /** The column set follows the room of the region, not of the window: with
   *  the navigation rail open the region is far narrower than the window. A
   *  phone has the compact set at any width. */
  private readonly tableWidth = computed<TableWidth>(() => {
    if (this.isPhone()) return "compact";
    const measured = this.regionWidthPx();
    if (measured === null) return "wide";
    if (measured >= WIDE_REGION_PX) return "wide";
    if (measured >= MEDIUM_REGION_PX) return "medium";
    return measured >= NARROW_REGION_PX ? "narrow" : "compact";
  });

  readonly rowQueryParams = computed(() => {
    const key = this.agentKey();
    return key ? { [AGENT_SEARCH_PARAM]: key } : null;
  });

  readonly liveRows = computed<readonly LiveRow[]>(() => {
    const nowMs = this.now() ?? Date.now();
    return this.inFlight().map((item) => {
      const startMs = startedAt(item);
      const window = formatWindow(item.window_start, item.window_end);
      const progress = extractCurrentProgress(item, nowMs);
      const counts = progress ? describeProgress(progress) : "";
      return {
        item,
        id: item.investigation_id,
        idShort: shortenId(item.investigation_id),
        name:
          window !== ABSENT
            ? window
            : startMs === null
              ? ABSENT
              : formatAquaDate(startMs, "short", nowMs, "UTC"),
        status: deriveInvestigationStatus(item, nowMs),
        progressText: progress
          ? `${progress.stage}${counts ? ` · ${counts}` : ""}`
          : "No progress yet",
        progressPct:
          progress?.total && progress.total > 0
            ? Math.min(
                100,
                Math.round((count(progress.evaluated) / progress.total) * 100),
              )
            : null,
        showTrigger: resolveTriggerKind(item) !== "scheduled",
      };
    });
  });

  /** The investigations of the table that do not run. */
  private readonly settled = computed(() => {
    const liveIds = new Set(this.inFlight().map((i) => i.investigation_id));
    return this.investigations().filter(
      (item) => !liveIds.has(item.investigation_id),
    );
  });

  private readonly orderedAmbient = computed(() =>
    buildOrderedAmbient(this.settled(), this.baselineInvestigations()),
  );

  /** Each row with the investigation it is compared with. */
  private readonly unseenPairs = computed(() =>
    listUnseenPairs(this.settled(), this.orderedAmbient()),
  );

  /** The insights of the investigation before that each row did not see,
   *  as the server counts them. A read that fails, or a server that does
   *  not count, leaves the rows with their lower bound. */
  private readonly unseenRef = this.cache.watch<Record<string, number>>(
    () => [
      ...buildAgentScope(this.agentKey()),
      "unseen-insights",
      this.unseenPairs()
        .map((pair) => pair.join(":"))
        .join(","),
    ],
    () => this.api.getUnseenInsights(this.agentKey(), this.unseenPairs()),
    { enabled: () => this.unseenPairs().length > 0 },
  );

  private readonly unseenCounts = computed<ReadonlyMap<string, number>>(
    () => new Map(Object.entries(this.unseenRef.data() ?? {})),
  );

  private readonly windowRows = computed<readonly WindowRow[]>(() => {
    const nowMs = this.now() ?? Date.now();
    const orderedAmbient = this.orderedAmbient();
    const unseen = this.unseenCounts();
    return sortInvestigations(this.settled(), this.activeSort(), nowMs).map(
      (item) => buildWindowRow(item, nowMs, orderedAmbient, unseen),
    );
  });

  readonly tableRows = computed<readonly TableRow[]>(() => {
    const opened = this.openedFolds();
    const rows = this.windowRows();
    // A fold names the span of time of its rows, so it stands only in a
    // table in the order of time.
    if (this.activeSort().active !== "window") return rows;
    const out: TableRow[] = [];
    let index = 0;
    while (index < rows.length) {
      let end = index;
      while (rows[end]?.foldable) end += 1;
      const run = rows.slice(index, Math.max(end, index + 1));
      // The oldest window first reverses the run.
      const newestFirst = this.activeSort().direction === "desc";
      const newest = newestFirst ? run[0] : run.at(-1);
      const oldest = newestFirst ? run.at(-1) : run[0];
      if (newest && oldest && end - index >= FOLD_MIN_ROWS) {
        // The line of an open fold stays above its rows, with "Hide".
        const open = opened.has(newest.id);
        out.push(buildFoldRow(run.length, newest, oldest, open));
        if (open) out.push(...run);
      } else {
        out.push(...run);
      }
      index += run.length;
    }
    return out;
  });

  /** "Cancel" stands in the cell of the insights. A set without that column
   *  has it in the row of "Needs attention" and on the page of the
   *  investigation. */
  readonly visibleColumns = computed<readonly RowsColumn[]>(
    () => COLUMNS_BY_WIDTH[this.tableWidth()],
  );

  readonly isCompact = computed(() => this.tableWidth() === "compact");

  /** The sort in force: the chosen one while its column is shown, and the
   *  order of time when a narrower table has no such column. */
  readonly activeSort = computed<InvestigationTableSort>(() => {
    const chosen = this.sort();
    return this.visibleColumns().includes(chosen.active)
      ? chosen
      : DEFAULT_INVESTIGATION_SORT;
  });

  /** Another column set wraps the rows differently, so the height held for
   *  the set before does not fit; null without pages, where nothing is held. */
  readonly heldHeightKey = computed(() => {
    const key = this.holdKey();
    return key == null ? null : `${String(key)}:${this.tableWidth()}`;
  });

  onSortChange(sort: Sort): void {
    this.sort.set(
      sort.direction
        ? {
            active: sort.active as InvestigationSortColumn,
            direction: sort.direction,
          }
        : DEFAULT_INVESTIGATION_SORT,
    );
  }

  readonly isFold = (_index: number, row: TableRow): boolean =>
    row.kind === "fold";

  readonly trackRow = (_index: number, row: TableRow): string =>
    `${row.kind}:${row.id}`;

  constructor() {
    // The observer reports the first size and every later one after the
    // browser has laid the page out. Reading a size while the rows change
    // would force a layout before the frame.
    effect((onCleanup) => {
      const el = this.tableShell()?.nativeElement;
      if (!el || typeof ResizeObserver === "undefined") {
        this.shellScrolls.set(false);
        this.canScrollStart.set(false);
        this.canScrollEnd.set(false);
        return;
      }
      const measure = () => {
        const max = el.scrollWidth - el.clientWidth;
        // Negative in right-to-left layouts.
        const offset = Math.abs(el.scrollLeft);
        this.shellScrolls.set(max > 1);
        this.canScrollStart.set(max > 1 && offset > 1);
        this.canScrollEnd.set(max > 1 && offset < max - 1);
      };
      el.addEventListener("scroll", measure, { passive: true });
      onCleanup(() => el.removeEventListener("scroll", measure));
      const observer = new ResizeObserver(measure);
      observer.observe(el);
      const table = el.firstElementChild;
      if (table) observer.observe(table);
      onCleanup(() => observer.disconnect());
    });
  }

  /** Opens or closes a fold in place; the focus stays on its button. */
  toggleFold(row: FoldRow): void {
    this.openedFolds.update((opened) => {
      const next = new Set(opened);
      if (!next.delete(row.id)) next.add(row.id);
      return next;
    });
  }

  onRowClick(event: MouseEvent, item: InvestigationListItem): void {
    if (this.shouldIgnoreRowPointer(event)) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey) {
      this.openInNewTab(item);
      return;
    }
    void this.router.navigate(["/investigations", item.investigation_id], {
      queryParams: this.rowQueryParams() ?? undefined,
    });
  }

  onRowAuxClick(event: MouseEvent, item: InvestigationListItem): void {
    if (event.button !== 1) return;
    if (this.shouldIgnoreRowPointer(event)) return;
    event.preventDefault();
    this.openInNewTab(item);
  }

  onCancel(event: Event, item: InvestigationListItem): void {
    event.stopPropagation();
    this.cancelRequested.emit(item);
  }

  /**
   * A browser leaves a focused control where it is when a part of it shows in
   * the scroll region. After a key press the region scrolls to show all of it.
   */
  revealFocused(event: FocusEvent): void {
    const control = event.target;
    if (!(control instanceof HTMLElement) || control === event.currentTarget) {
      return;
    }
    if (this.inputModality.mostRecentModality !== "keyboard") return;
    control.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }

  /** Moves keyboard focus to the link of a row, or of the first row. */
  focusRow(investigationId?: string): void {
    afterNextRender(
      () => {
        const links = this.rowLinks();
        const match = investigationId
          ? links.find(
              (ref) =>
                ref.nativeElement.getAttribute("data-investigation-id") ===
                investigationId,
            )
          : undefined;
        (match ?? links[0])?.nativeElement.focus();
      },
      { injector: this.injector },
    );
  }

  private openInNewTab(item: InvestigationListItem): void {
    const urlTree = this.router.createUrlTree(
      ["/investigations", item.investigation_id],
      { queryParams: this.rowQueryParams() ?? undefined },
    );
    const url = this.router.serializeUrl(urlTree);
    if (typeof window !== "undefined") {
      window.open(url, "_blank", "noopener");
    }
  }

  private shouldIgnoreRowPointer(event: MouseEvent): boolean {
    const selection =
      typeof window !== "undefined" ? window.getSelection()?.toString() : "";
    if (selection && selection.trim().length > 0) return true;
    const target = event.target;
    return (
      target instanceof Element &&
      target.closest('a, button, input, [role="button"]') !== null
    );
  }
}

/** No count of the server: every row then prints its lower bound. */
const NO_UNSEEN_COUNTS: ReadonlyMap<string, number> = new Map();

/**
 * Pairs each investigation with the automatic investigation before it, for
 * the count of the insights that one saw and this one did not.
 *
 * @param rows - The investigations of the table.
 * @param orderedAmbient - The automatic investigations, newest first.
 * @returns Pairs of (investigation ID, ID of the investigation before), for
 *   the rows that have one.
 */
function listUnseenPairs(
  rows: readonly InvestigationListItem[],
  orderedAmbient: readonly InvestigationListItem[],
): readonly (readonly [string, string])[] {
  return rows.flatMap((item) => {
    const previous = findPreviousAmbientRun(item, orderedAmbient);
    return previous
      ? [[item.investigation_id, previous.prev.investigation_id] as const]
      : [];
  });
}

function buildOrderedAmbient(
  rows: readonly InvestigationListItem[],
  baseline: readonly InvestigationListItem[],
): readonly InvestigationListItem[] {
  const seen = new Set<string>();
  const combined: InvestigationListItem[] = [];
  for (const item of [...rows, ...baseline]) {
    if (!isAmbient(item) || seen.has(item.investigation_id)) continue;
    seen.add(item.investigation_id);
    combined.push(item);
  }
  // Newest first by the end of the window, in whatever order the two lists
  // arrive: the investigation before a row is then the one that ended last
  // before it. One without a date stands last.
  return combined.sort((a, b) => resolveEndMs(b) - resolveEndMs(a));
}

/** Returns when an investigation ended, or zero for one without a date. */
function resolveEndMs(item: InvestigationListItem): number {
  const end = Date.parse(
    item.window_end || item.finished_at || item.created_at || "",
  );
  return Number.isFinite(end) ? end : 0;
}

function findPreviousAmbientRun(
  item: InvestigationListItem,
  orderedAmbient: readonly InvestigationListItem[],
): { prev: InvestigationListItem; prevRate: number } | null {
  if (!isAmbient(item)) return null;
  const itemEnd = Date.parse(
    item.window_end || item.finished_at || item.created_at || "",
  );
  let seenSelf = false;
  for (const candidate of orderedAmbient) {
    if (candidate.investigation_id === item.investigation_id) {
      seenSelf = true;
      continue;
    }
    const prevRate = computePassRate(candidate);
    if (prevRate === null) continue;
    if (seenSelf) return { prev: candidate, prevRate };
    const candEnd = Date.parse(
      candidate.window_end ||
        candidate.finished_at ||
        candidate.created_at ||
        "",
    );
    if (
      Number.isFinite(itemEnd) &&
      Number.isFinite(candEnd) &&
      candEnd < itemEnd
    ) {
      return { prev: candidate, prevRate };
    }
  }
  return null;
}

function buildWindowRow(
  item: InvestigationListItem,
  nowMs: number,
  orderedAmbient: readonly InvestigationListItem[],
  unseen: ReadonlyMap<string, number> = NO_UNSEEN_COUNTS,
): WindowRow {
  const counts = computeTrajectoryCounts(item.counters);
  const status = deriveInvestigationStatus(item, nowMs);
  // Every time of the page is in UTC, the due time of a tooltip too.
  const stateHint = resolveRowStateHint(item, nowMs, "UTC");
  const rate = computePassRate(item);
  const lostShare = counts.sample > 0 ? counts.lostTotal / counts.sample : 0;
  const rawStatus = (item.status || "").toLowerCase();
  const windowLabel = formatWindow(item.window_start, item.window_end, {
    dueAt: item.due_at,
  });
  // A label may break after its dash, and a due time after its day.
  const dash = windowLabel.indexOf(" – ");
  const breakAt =
    dash >= 0
      ? dash + 2
      : windowLabel.startsWith("Due ")
        ? windowLabel.indexOf(", ") + 1
        : 0;
  const idShort = shortenId(item.investigation_id);
  const focus = extractReviewFocus(item);
  const counted = buildInvestigationStats(item) !== null;
  const shareRead =
    counts.trajectories > 0
      ? Math.min(1, counts.evaluated / counts.trajectories)
      : null;
  const elapsed = formatAquaDuration(item.elapsed_seconds);
  const rowDatatip: DatatipModel = {
    title: windowLabel === ABSENT ? `Investigation ${idShort}` : windowLabel,
    value: status.label,
    sections: [
      {
        rows: [
          { label: "Investigation ID", value: item.investigation_id },
          ...(elapsed ? [{ label: "Duration", value: elapsed }] : []),
          ...(focus ? [{ label: "Evaluation focus", value: focus }] : []),
        ],
      },
    ],
  };
  const lostRows = [
    ...(counts.lost.evaluationError > 0
      ? [
          {
            label: "Lost: evaluation errors",
            value: formatAquaNumber(counts.lost.evaluationError),
          },
        ]
      : []),
    ...(counts.lost.ingestionFailed > 0
      ? [
          {
            label: "Lost: ingestion failed",
            value: formatAquaNumber(counts.lost.ingestionFailed),
          },
        ]
      : []),
    ...(counts.lost.unread > 0
      ? [
          {
            label: "Lost: left unread",
            value: formatAquaNumber(counts.lost.unread),
          },
        ]
      : []),
    // An investigation that ended before it evaluated its whole sample has
    // lost trajectories that no counter of a cause explains.
    ...(counts.lost.other > 0
      ? [
          {
            label: "Lost: other",
            value: formatAquaNumber(counts.lost.other),
          },
        ]
      : []),
  ];
  const evaluatedDatatip: DatatipModel | null = counted
    ? {
        title: "Evaluated",
        value: formatAquaNumber(counts.evaluated),
        sections: [
          {
            rows: [
              {
                label: "All trajectories",
                value: formatAquaNumber(counts.trajectories),
              },
              { label: "Sampled", value: formatAquaNumber(counts.sample) },
              ...(shareRead !== null
                ? [{ label: "Share evaluated", value: formatShare(shareRead) }]
                : []),
            ],
          },
          ...(lostRows.length > 0 ? [{ rows: lostRows }] : []),
        ],
      }
    : null;

  const previous = findPreviousAmbientRun(item, orderedAmbient);
  const previousLabel = previous
    ? formatWindow(previous.prev.window_start, previous.prev.window_end)
    : ABSENT;
  const previousName =
    previousLabel === ABSENT ? "Investigation before" : previousLabel;
  const changePoints =
    rate !== null && previous !== null
      ? Math.round(rate * 100) - Math.round(previous.prevRate * 100)
      : null;
  const passRateChangeText =
    changePoints === null
      ? null
      : changePoints === 0
        ? "Steady"
        : `${changePoints > 0 ? "Up" : "Down"} ${derivePassRateChange(changePoints).label}`;
  const samplePassed = count(item.counters?.trajectories_eval_passed);
  const sampleRate =
    counts.evaluated > 0 ? samplePassed / counts.evaluated : null;
  const passRateDatatip: DatatipModel | null =
    rate !== null
      ? {
          title: "Pass rate",
          // A pass rate is a whole percent in every place.
          value: formatAquaNumber(rate, "percent"),
          sections: [
            {
              rows: [
                {
                  label: "In the evaluated sample",
                  value:
                    sampleRate !== null
                      ? `${formatAquaNumber(samplePassed)} of ${formatAquaNumber(counts.evaluated)} (${formatAquaNumber(sampleRate, "percent")})`
                      : `${formatAquaNumber(samplePassed)} passed`,
                },
              ],
            },
            ...(previous !== null && passRateChangeText !== null
              ? [
                  {
                    rows: [
                      {
                        label: previousName,
                        value: formatAquaNumber(previous.prevRate, "percent"),
                      },
                      { label: "Change", value: passRateChangeText },
                    ],
                  },
                ]
              : []),
          ],
          footnote: hasEstimates(item.counters) ? ESTIMATE_HELP : undefined,
        }
      : null;

  const created = count(item.counters?.insights_created);
  const recurring = count(item.counters?.insights_recurring);
  const previousSeen = previous
    ? count(previous.prev.counters?.insights_created) +
      count(previous.prev.counters?.insights_recurring)
    : null;
  // The server counts the insights of the investigation before that this
  // one did not see. Without its count the record has counts and no list
  // of insights: at least this many of them are not among the recurring
  // ones here.
  const exactNotSeen = unseen.get(item.investigation_id) ?? null;
  const notSeen =
    exactNotSeen ??
    (previousSeen !== null ? Math.max(0, previousSeen - recurring) : 0);
  const insightsNote =
    [
      ...(created > 0 ? [`${formatAquaNumber(created)} new`] : []),
      ...(notSeen > 0 ? [`${formatAquaNumber(notSeen)} not seen`] : []),
    ].join(" · ") || null;
  const insightsDatatip: DatatipModel | null = counted
    ? {
        title: "Insights",
        value: formatAquaNumber(created + recurring),
        sections: [
          {
            rows: [
              { label: "New", value: formatAquaNumber(created) },
              {
                label: RECURRING_OCCURRENCES_LABEL,
                value: formatAquaNumber(recurring),
              },
              ...(previousSeen !== null
                ? [
                    {
                      label: previousName,
                      value: formatAquaNumber(previousSeen),
                    },
                  ]
                : []),
            ],
          },
        ],
        footnote:
          notSeen > 0
            ? `${exactNotSeen === null ? "At least " : ""}${formatAquaNumber(notSeen)} of the insights of the automatic investigation before ${notSeen === 1 ? "was" : "were"} not seen again.`
            : undefined,
      }
    : null;

  return {
    kind: "row",
    item,
    id: item.investigation_id,
    idShort,
    windowLabel,
    windowParts:
      breakAt > 0
        ? [windowLabel.slice(0, breakAt), windowLabel.slice(breakAt + 1)]
        : [windowLabel],
    focus,
    status: stateHint ? { ...status, detail: stateHint } : status,
    lostWarning:
      counted && lostShare > LOST_WARNING_SHARE
        ? {
            key: "lost",
            label: `${formatAquaNumber(counts.lostTotal)} lost`,
            presentation: "warning",
            icon: "warning",
            detail: `${formatAquaNumber(counts.lostTotal)} of ${formatNounCount(counts.sample, "sampled trajectory")} ${counts.lostTotal === 1 ? "was" : "were"} lost (${formatShare(lostShare)} of the sample).`,
          }
        : null,
    counted,
    evaluated: counts.evaluated,
    shareRead,
    shareReadText: shareRead === null ? null : formatShare(shareRead),
    passRate: rate,
    passRateChange:
      rate !== null && changePoints !== null && changePoints !== 0
        ? {
            ...derivePassRateChange(changePoints),
            label: formatAquaNumber(rate, "percent"),
          }
        : null,
    passRateChangeText,
    insightsSeen: created + recurring,
    insightsNote,
    rowDatatip,
    evaluatedDatatip,
    passRateDatatip,
    insightsDatatip,
    showTrigger: resolveTriggerKind(item) !== "scheduled",
    cancellable: isCancellable(item),
    foldable:
      rawStatus === "skipped" ||
      (rawStatus === "done" && !item.error && counts.trajectories === 0),
  };
}

function buildFoldRow(
  rowCount: number,
  newest: WindowRow,
  oldest: WindowRow,
  open: boolean,
): FoldRow {
  const span = formatWindow(oldest.item.window_start, newest.item.window_end);
  const text = [
    `${formatAquaNumber(rowCount)} investigations`,
    ...(span === ABSENT ? [] : [span]),
    "no trajectories",
  ].join(", ");
  return {
    kind: "fold",
    id: newest.id,
    text,
    open,
  };
}
