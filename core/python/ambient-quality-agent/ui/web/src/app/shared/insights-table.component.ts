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

import { NgTemplateOutlet } from "@angular/common";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  Injector,
  inject,
  input,
  linkedSignal,
  output,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatCardModule } from "@angular/material/card";
import { MatCheckboxModule } from "@angular/material/checkbox";
import { MatIconModule } from "@angular/material/icon";
import { MatMenuModule } from "@angular/material/menu";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import { Router, RouterLink } from "@angular/router";
import { AgentContext } from "../data/agent-context";
import {
  DatatipDirective,
  type DatatipModel,
} from "../design/datatip.directive";
import { MarkdownComponent } from "../design/markdown.component";
import { SparklineComponent } from "../design/sparkline.component";
import { StatusDisplayComponent } from "../design/status-display.component";
import { TipLabelComponent } from "../design/tip-label.component";
import type { InsightView } from "../lib/aqua-types";
import { formatAquaNumber, formatUtcDay } from "../lib/formatters";
import type { StatusDisplay } from "../lib/status-display";
import {
  buildColumnHeaderDatatips,
  buildInsightGroupDatatip,
  DEFAULT_INSIGHT_SORT,
  type InsightSortColumn,
  type InsightsTableModel,
  type InsightTableRow,
  type InsightTableSort,
  NEW_IN_INVESTIGATION,
  NEW_IN_INVESTIGATION_WORD,
  NO_DAYS_BEFORE_SENTENCE,
  sortInsightRows,
} from "./insights-table-model";
import { anchorElementOnCollapse } from "./scroll-anchor";

const NEW_BADGE: StatusDisplay = {
  key: "new",
  label: "New",
  presentation: "new-badge",
  detail: `First seen inside the days of "Now". ${NO_DAYS_BEFORE_SENTENCE}`,
};

/** The mark in the table of one investigation: it saw the insight first. */
const NEW_IN_INVESTIGATION_BADGE: StatusDisplay = {
  ...NEW_BADGE,
  label: NEW_IN_INVESTIGATION_WORD,
  detail: NEW_IN_INVESTIGATION,
};

/** The state of a row with a diagnosis: the positive ink with its check. */
const DIAGNOSED_STATUS: StatusDisplay = {
  key: "diagnosed",
  label: "Diagnosed",
  icon: "check",
  presentation: "positive",
  detail: "A diagnosis is recorded for this insight.",
};

/** Rows a group shows before its "Show all". */
const GROUP_ROW_LIMIT = 25;

/** The key of the one group of a table without groups. */
const UNGROUPED_KEY = "all";

/** How the rows are grouped: not at all, by state ("New since …" and
 *  "Recurring", the value `age` of the URL), or by sub-agent. */
export type InsightGrouping = "none" | "age" | "agent";

type ImpactTrend = "up" | "down" | "steady" | "none";

interface RowItem {
  readonly kind: "row";
  readonly row: InsightTableRow;
  readonly trend: ImpactTrend;
  readonly trendIcon: string | null;
  readonly trendAriaLabel: string | null;
}

interface MoreItem {
  readonly kind: "more";
  readonly key: string;
  readonly hidden: number;
  readonly total: number;
}

interface LessItem {
  readonly kind: "less";
  readonly key: string;
  readonly total: number;
}

type TableItem = RowItem | MoreItem | LessItem;

interface TableSection {
  readonly key: string;
  readonly label: string;
  /** The accessible name of the table of the group, with the noun. */
  readonly tableName: string;
  readonly count: string;
  readonly tip?: DatatipModel;
  readonly items: readonly TableItem[];
}

/**
 * Shared single-line table of insights for Overview and Insights: the insight
 * label with the New badge, optional Sub-agent, right-aligned Age
 * (with First seen / Last seen tooltip), Impact (combining a colored
 * directional arrow and percentage for "Now", with full delta and trajectory
 * counts in the hover tooltip, or paired with a "Now" column for the 31-day
 * view), and Diagnosis ("Diagnosed", or the action "Diagnose" where the rows
 * have actions). With `cardPerGroup` enabled, each group renders as a section heading
 * above its own flat `mat-card` sheet. The row's one keyboard target is
 * its link; the keys `j`, `k` and the arrows move across rows and groups.
 */
@Component({
  selector: "aqua-insights-table",
  imports: [
    DatatipDirective,
    MarkdownComponent,
    MatButtonModule,
    MatCardModule,
    MatCheckboxModule,
    MatIconModule,
    MatMenuModule,
    MatSortModule,
    MatTableModule,
    MatTooltipModule,
    NgTemplateOutlet,
    RouterLink,
    SparklineComponent,
    StatusDisplayComponent,
    TipLabelComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <ng-template #tableBlock let-source let-tableAria="tableAria">
      <div class="table-scroll">
        <table
          mat-table
          matSort
          class="aqua-table table"
          [dataSource]="source"
          [trackBy]="trackItem"
          [matSortActive]="activeSort().active"
          [matSortDirection]="activeSort().direction"
          matSortDisableClear
          (matSortChange)="onSortChange($event)"
          [attr.aria-label]="tableAria"
        >
          <ng-container matColumnDef="select">
            <th mat-header-cell *matHeaderCellDef class="select-col">
              <span class="aqua-sr-only">Select</span>
            </th>
            <td mat-cell *matCellDef="let item" class="select-col">
              <mat-checkbox
                [checked]="selected().has(item.row.id)"
                [aria-label]="'Select insight: ' + item.row.plainLabel"
                (change)="selectionToggled.emit(item.row.id)"
              />
            </td>
          </ng-container>

          <ng-container matColumnDef="insight">
            <th
              mat-header-cell
              *matHeaderCellDef
              mat-sort-header="insight"
              start="asc"
              sortActionDescription="Sort by insight"
              class="insight-col"
              [aquaDatatip]="headerDatatips().insight"
              [aquaDatatipAnchor]="insightHead"
            >
              <span #insightHead class="aqua-tip-trigger col-tip-label">Insight</span>
            </th>
            <td mat-cell *matCellDef="let item" class="insight-col">
              <span class="label-line" #labelLine>
                @if (selectable()) {
                  <span
                    class="row-title"
                    [aquaDatatip]="item.row.insightDatatip"
                    [aquaDatatipAnchor]="labelLine"
                  >
                    <aqua-markdown
                      [markdown]="item.row.label"
                      [inline]="true"
                    />
                  </span>
                } @else {
                  <a
                    class="row-link"
                    [attr.data-insight-id]="item.row.id"
                    [routerLink]="['/insights', item.row.id]"
                    [queryParams]="agentQueryParams()"
                    [state]="linkState()"
                    [aquaDatatip]="item.row.insightDatatip"
                    [aquaDatatipAnchor]="labelLine"
                    (mouseenter)="onRowEnter(item.row.id)"
                    (click)="$event.stopPropagation()"
                  >
                    <aqua-markdown
                      [markdown]="item.row.label"
                      [inline]="true"
                    />
                  </a>
                }
                @if (item.row.isNew) {
                  <aqua-status-display [status]="newBadge()" />
                }
                @if (item.row.diagnosed) {
                  <mat-icon
                    class="diagnosed-mark"
                    svgIcon="check"
                    role="img"
                    aria-label="Diagnosed"
                  />
                }
              </span>
            </td>
          </ng-container>

          <ng-container matColumnDef="agent">
            <th
              mat-header-cell
              *matHeaderCellDef
              mat-sort-header="agent"
              start="asc"
              sortActionDescription="Sort by sub-agent"
              class="agent-col"
              [aquaDatatip]="headerDatatips().agent"
              [aquaDatatipAnchor]="agentHead"
            >
              <span #agentHead class="aqua-tip-trigger col-tip-label">Sub-agent</span>
            </th>
            <td mat-cell *matCellDef="let item" class="agent-col">
              <span
                class="aqua-mono agent-text"
                [matTooltip]="item.row.agent"
                matTooltipShowDelay="500"
                >{{ item.row.agent }}</span
              >
            </td>
          </ng-container>

          <ng-container matColumnDef="age">
            <th
              mat-header-cell
              *matHeaderCellDef
              mat-sort-header="age"
              start="desc"
              arrowPosition="before"
              sortActionDescription="Sort by age"
              class="age-col"
              [aquaDatatip]="headerDatatips().age"
              [aquaDatatipAnchor]="ageHead"
              aquaDatatipAlign="end"
            >
              <span #ageHead class="aqua-tip-trigger col-tip-label">Age</span>
            </th>
            <td #ageCell mat-cell *matCellDef="let item" class="age-col aqua-tabular">
              <span
                class="age-text"
                [aquaDatatip]="item.row.ageDatatip"
                [aquaDatatipAnchor]="ageCell"
                aquaDatatipAlign="end"
              >
                {{ item.row.age ?? "—" }}
              </span>
            </td>
          </ng-container>

          <ng-container matColumnDef="trend">
            <!-- A header that does not sort has no button, so its label is
                 the keyboard stop that opens its card. -->
            <th mat-header-cell *matHeaderCellDef class="trend-col">
              <aqua-tip-label
                label="Last 14 days"
                [tip]="trendHeaderDatatip"
                align="end"
              />
            </th>
            <td #trendCell mat-cell *matCellDef="let item" class="trend-col">
              @if (item.row.trend; as trend) {
                <span
                  class="trend-cell"
                  [aquaDatatip]="trend.datatip"
                  [aquaDatatipAnchor]="trendCell"
                  aquaDatatipAlign="end"
                >
                  <aqua-sparkline [values]="trend.values" [label]="trend.label" />
                </span>
              }
            </td>
          </ng-container>

          <ng-container matColumnDef="primary">
            <th
              mat-header-cell
              *matHeaderCellDef
              mat-sort-header="primary"
              start="desc"
              arrowPosition="before"
              [sortActionDescription]="
                'Sort by ' + model().primaryHeader.word.toLowerCase()
              "
              class="num-col"
              [class.primary-compact]="isCompactPrimary()"
              [aquaDatatip]="headerDatatips().primary"
              [aquaDatatipAnchor]="primaryHead"
              aquaDatatipAlign="end"
            >
              <span #primaryHead class="head-inline">
                <span class="head-word">
                  <span class="aqua-tip-trigger col-tip-label">{{
                    model().primaryHeader.word
                  }}</span>
                </span>
                @if (
                  showPrimaryRange() &&
                  (model().primaryHeader.range || model().primaryHeader.unit)
                ) {
                  <span class="head-line aqua-tabular">
                    @if (model().primaryHeader.range) {
                      <span class="head-part">{{
                        model().primaryHeader.range
                      }}</span>
                    }
                    @if (
                      model().primaryHeader.range && model().primaryHeader.unit
                    ) {
                      <span class="head-dot"> · </span>
                    }
                    @if (model().primaryHeader.unit) {
                      <span class="head-part">{{
                        model().primaryHeader.unit
                      }}</span>
                    }
                  </span>
                }
              </span>
            </th>
            <!-- The card of the number stands clear of the whole row, also
                 where the label beside it takes several lines. -->
            <td
              #impactCell
              mat-cell
              *matCellDef="let item"
              class="num-col aqua-tabular"
              [class.primary-compact]="isCompactPrimary()"
            >
              @if (mergesChange()) {
                <span
                  class="impact-cell"
                  [attr.data-trend]="item.trend"
                  [aquaDatatip]="item.row.impactDatatip"
                  [aquaDatatipAnchor]="impactCell"
                  aquaDatatipAlign="end"
                >
                  @if (item.trendIcon; as iconName) {
                    <mat-icon
                      class="impact-arrow"
                      [svgIcon]="iconName"
                      [attr.aria-label]="item.trendAriaLabel"
                    />
                  }
                  <span class="impact-pct">{{ item.row.primary.text }}</span>
                </span>
              } @else {
                <span
                  class="impact-pct"
                  [aquaDatatip]="item.row.impactDatatip"
                  [aquaDatatipAnchor]="impactCell"
                  aquaDatatipAlign="end"
                >
                  {{ item.row.primary.text }}
                </span>
              }
            </td>
          </ng-container>

          <ng-container matColumnDef="secondary">
            <th
              mat-header-cell
              *matHeaderCellDef
              mat-sort-header="secondary"
              start="desc"
              arrowPosition="before"
              [sortActionDescription]="
                'Sort by ' +
                (model().secondaryHeader?.word ?? 'now').toLowerCase()
              "
              class="num-col secondary-col"
              [aquaDatatip]="headerDatatips().secondary"
              [aquaDatatipAnchor]="secondaryHead"
              aquaDatatipAlign="end"
            >
              <span #secondaryHead class="head-inline">
                <span class="head-word">
                  <span class="aqua-tip-trigger col-tip-label">{{
                    model().secondaryHeader?.word
                  }}</span>
                </span>
                @if (model().secondaryHeader?.range; as range) {
                  <span class="head-line aqua-tabular">{{ range }}</span>
                }
              </span>
            </th>
            <td
              #secondaryCell
              mat-cell
              *matCellDef="let item"
              class="num-col secondary-col aqua-tabular"
            >
              <span
                [aquaDatatip]="item.row.secondaryDatatip"
                [aquaDatatipAnchor]="secondaryCell"
                aquaDatatipAlign="end"
              >
                {{ item.row.secondary?.text }}
              </span>
            </td>
          </ng-container>

          <ng-container matColumnDef="diagnosis">
            <th
              mat-header-cell
              *matHeaderCellDef
              mat-sort-header="diagnosis"
              start="asc"
              sortActionDescription="Sort by diagnosis"
              class="diagnosis-col"
              [aquaDatatip]="headerDatatips().diagnosis"
              [aquaDatatipAnchor]="diagnosisHead"
              aquaDatatipAlign="end"
            >
              <span #diagnosisHead class="aqua-tip-trigger col-tip-label">Diagnosis</span>
            </th>
            <td mat-cell *matCellDef="let item" class="diagnosis-col">
              @if (item.row.diagnosed) {
                <aqua-status-display [status]="diagnosedStatus" />
              } @else if (canDiagnose()) {
                <button
                  type="button"
                  matButton="text"
                  class="diagnose-btn"
                  [disabled]="busyId() === item.row.id"
                  [attr.aria-label]="
                    'Diagnose in chat: ' + item.row.plainLabel
                  "
                  (click)="diagnose.emit(item.row.insight)"
                >
                  <mat-icon
                    class="diagnose-icon"
                    svgIcon="chat"
                    aria-hidden="true"
                  />
                  Diagnose
                </button>
              } @else {
                <span class="not-diagnosed">Not diagnosed</span>
              }
            </td>
          </ng-container>

          <ng-container matColumnDef="actions">
            <th mat-header-cell *matHeaderCellDef class="actions-col">
              <span class="aqua-sr-only">Actions</span>
            </th>
            <td mat-cell *matCellDef="let item" class="actions-col">
              <span class="inline-actions">
                <button
                  type="button"
                  mat-icon-button
                  class="action-btn"
                  [disabled]="busyId() === item.row.id"
                  matTooltip="Dismiss insight"
                  [attr.aria-label]="'Dismiss insight: ' + item.row.plainLabel"
                  (click)="dismiss.emit(item.row.insight)"
                >
                  <mat-icon svgIcon="visibility_off" aria-hidden="true" />
                </button>
              </span>
              <span class="overflow-actions">
                <button
                  type="button"
                  mat-icon-button
                  [matMenuTriggerFor]="rowActions"
                  [disabled]="busyId() === item.row.id"
                  matTooltip="More actions"
                  [attr.aria-label]="'More actions: ' + item.row.plainLabel"
                >
                  <mat-icon svgIcon="more_vert" aria-hidden="true" />
                </button>
                <mat-menu #rowActions="matMenu" xPosition="before">
                  <!-- As the column "Diagnosis" of a wide table: the action
                       of a row without a diagnosis. -->
                  @if (!item.row.diagnosed) {
                    <button
                      type="button"
                      mat-menu-item
                      (click)="diagnose.emit(item.row.insight)"
                    >
                      <mat-icon svgIcon="chat" aria-hidden="true" />
                      <span>Diagnose in chat</span>
                    </button>
                  }
                  <button
                    type="button"
                    mat-menu-item
                    [disabled]="busyId() === item.row.id"
                    (click)="dismiss.emit(item.row.insight)"
                  >
                    <mat-icon svgIcon="visibility_off" aria-hidden="true" />
                    <span>Dismiss insight</span>
                  </button>
                </mat-menu>
              </span>
            </td>
          </ng-container>

          <ng-container matColumnDef="more">
            <td
              mat-cell
              *matCellDef="let item"
              class="more-cell"
              [attr.colspan]="columns().length"
            >
              <span class="aqua-tabular"
                >{{ formatCount(item.hidden) }} more
                {{ item.hidden === 1 ? "row" : "rows" }} ·</span
              >
              <button
                type="button"
                matButton="text"
                (click)="showAll(item.key)"
              >
                Show all {{ formatCount(item.total) }}
              </button>
            </td>
          </ng-container>

          <ng-container matColumnDef="less">
            <td
              mat-cell
              *matCellDef="let item"
              class="more-cell"
              [attr.colspan]="columns().length"
            >
              <span class="aqua-tabular"
                >Showing all {{ formatCount(item.total) }} rows ·</span
              >
              <button
                type="button"
                matButton="text"
                (click)="showLess(item.key, $event)"
              >
                Show less
              </button>
            </td>
          </ng-container>

          <tr mat-header-row *matHeaderRowDef="columns()" class="head-row"></tr>
          <tr
            mat-row
            *matRowDef="let item; columns: moreColumns; when: isMore"
            class="more-row"
          ></tr>
          <tr
            mat-row
            *matRowDef="let item; columns: lessColumns; when: isLess"
            class="less-row"
          ></tr>
          <tr
            mat-row
            *matRowDef="let item; columns: columns()"
            class="data-row aqua-table-clickable"
            animate.enter="aqua-enter-fade"
            [class.selected]="selectable() && selected().has(item.row.id)"
            [class.selectable]="selectable()"
            (click)="onRowClick($event, item.row.id)"
            (auxclick)="onRowAuxClick($event, item.row.id)"
            (mouseenter)="onRowEnter(item.row.id)"
            (keydown)="onRowKeydown($event, item.row.id)"
          ></tr>
        </table>
      </div>
    </ng-template>

    @for (notice of showNotices() ? model().notices : []; track notice) {
      <p class="aqua-table-note" [class.table-note-bare]="cardPerGroup()">{{ notice }}</p>
    }

    @if (cardPerGroup()) {
      <div class="group-sections">
        @for (section of sections(); track section.key) {
          <section class="group-section">
            @if (section.label) {
              <div class="group-heading">
                <h2 class="aqua-section-heading">
                  <aqua-tip-label
                    [label]="section.label"
                    [tip]="section.tip ?? null"
                  />
                </h2>
                <span class="aqua-pill aqua-tabular">{{ section.count }}</span>
              </div>
            }
            <mat-card appearance="raised" class="group-sheet">
              <ng-container
                [ngTemplateOutlet]="tableBlock"
                [ngTemplateOutletContext]="{
                  $implicit: section.items,
                  tableAria: section.label ? section.tableName : ariaLabel(),
                }"
              />
            </mat-card>
          </section>
        }
      </div>
    } @else {
      <ng-container
        [ngTemplateOutlet]="tableBlock"
        [ngTemplateOutletContext]="{
          $implicit: items(),
          tableAria: ariaLabel(),
        }"
      />
    }
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
      container-type: inline-size;
      container-name: insights-table;
    }

    /* A sentence above a table that has a card per group: it stands on the
       page, without the inset of the first column. */
    .table-note-bare {
      padding: 0 0 var(--app-space-s);
    }

    .group-sections {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
    }

    .group-section {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      min-width: 0;
    }

    /* The heading of a group is a section heading: its line is as tall as
       the heading line of a sheet and starts at the edge of the card. */
    .group-heading {
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
      min-height: var(--app-button-height-small);
    }


    .group-sheet {
      padding: 0;
      overflow: hidden;
      min-width: 0;
    }

    .table-scroll {
      box-sizing: border-box;
      width: 100%;
      overflow-x: auto;
      scrollbar-width: thin;
    }

    .insight-col {
      max-width: 0;
      width: 100%;
    }

    /* Identical th/td widths & gutters align columns across separate cards
       and across Overview and Insights. */
    .table th.agent-col,
    .table td.agent-col {
      box-sizing: border-box;
      width: 11rem;
      /* The label column asks the whole width, so only a minimum keeps the
         column as wide in a table of short names. */
      min-width: 11rem;
      padding-inline: 0 var(--app-space-xl);
      white-space: nowrap;
      color: var(--mat-sys-on-surface-variant);
    }

    .table th.age-col,
    .table td.age-col {
      width: 5.5rem;
      padding-inline: 0 calc(var(--app-space-xxl) + var(--app-space-s));
      text-align: right;
      white-space: nowrap;
      color: var(--mat-sys-on-surface-variant);
    }

    /* The line of the last days, before the number it leads to. */
    .table th.trend-col,
    .table td.trend-col {
      width: 7rem;
      padding-inline: 0 var(--app-space-xl);
      text-align: right;
      white-space: nowrap;
    }

    .trend-cell {
      display: inline-block;
    }

    /* A table narrower than 960px keeps the room for the label. */
    @container insights-table (max-width: 959px) {
      .table th.trend-col,
      .table td.trend-col {
        display: none;
      }
    }

    .agent-text,
    .age-text {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    /* A name longer than the column ends in an ellipsis, so the column has
       one width in every card; its tooltip has the whole name. */
    .agent-text {
      display: block;
      max-width: calc(11rem - var(--app-space-xl));
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .table th.num-col,
    .table td.num-col {
      text-align: right;
      white-space: nowrap;
    }

    .table th.primary-compact,
    .table td.primary-compact {
      width: 6.5rem;
    }

    td.secondary-col {
      color: var(--mat-sys-on-surface-variant);
    }

    .head-inline {
      display: inline-flex;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
    }

    .head-word {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
    }

    /* Column headers stay clickable to sort, so keep the header cursor while
       sharing .aqua-tip-trigger's dotted underline and hover darkening. */
    .col-tip-label {
      cursor: inherit;
    }

    th:hover .col-tip-label,
    th:focus-within .col-tip-label {
      text-decoration-color: var(--mat-sys-on-surface-variant);
    }

    .head-line {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    /* Atomic Impact cell: colored directional arrow tightly paired with %.
       Rising failure share uses core error (red); falling share uses positive
       (green); new and steady rows stay on primary on-surface ink. */
    .impact-cell {
      display: inline-flex;
      align-items: baseline;
      justify-content: flex-end;
      gap: var(--app-space-xxs);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .impact-cell[data-trend="up"] {
      color: var(--app-status-error-text);
    }

    .impact-cell[data-trend="up"] .impact-arrow {
      color: var(--mat-sys-error);
    }

    .impact-cell[data-trend="down"] {
      color: var(--app-status-positive-text);
    }

    .impact-cell[data-trend="down"] .impact-arrow {
      color: var(--app-positive);
    }

    /* The share stands on the baseline of the row; the arrow is centered on
       its line. */
    .impact-arrow {
      align-self: center;
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .impact-pct {
      font-weight: var(--mat-sys-title-small-weight);
    }

    /* Single-line row label with the inline New badge. The label
       ellipsizes before the badge ever wraps or clips. */
    /* As wide as the label and its badges, so the focus ring it carries
       stands around them and not around the whole cell. */
    .label-line {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-s);
      min-width: 0;
      max-width: 100%;
      vertical-align: middle;
    }

    .row-link,
    .row-title {
      flex: 0 1 auto;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      color: var(--mat-sys-on-surface);
      text-decoration: none;
      font-weight: var(--mat-sys-title-small-weight);
    }

    .row-link:focus-visible {
      outline: none;
    }

    .label-line:has(.row-link:focus-visible) {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: 2px;
      border-radius: var(--mat-sys-corner-extra-small);
    }

    .label-line aqua-status-display {
      flex-shrink: 0;
    }

    /* The check of a diagnosed row, after its label: only a table too
       narrow for the column "Diagnosis" shows it. */
    .diagnosed-mark {
      display: none;
      flex-shrink: 0;
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      color: var(--app-positive);
    }

    /* The cells of the column share two edges: a 16px icon that starts
       where the header does, and 4px after it the word. The button of a
       row without a diagnosis is as wide as its inset to the left, so its
       icon stands under the check of a diagnosed row; words without an
       icon start with the other words. */
    .table th.diagnosis-col,
    .table td.diagnosis-col {
      box-sizing: border-box;
      width: 7.25rem;
      min-width: 7.25rem;
      padding-inline: var(--app-space-xl) 0;
      white-space: nowrap;
    }

    /* As the last column (a table without row actions), the cell keeps
       the inset of a table cell at its end. */
    .table th.diagnosis-col:last-child,
    .table td.diagnosis-col:last-child {
      padding-inline-end: var(--app-space-l);
    }

    .not-diagnosed {
      padding-inline-start: calc(var(--app-icon-s-size) + var(--app-space-xs));
      color: var(--mat-sys-on-surface-variant);
    }

    .diagnose-btn {
      --mat-button-text-icon-spacing: var(--app-space-xs);
      margin-inline-start: calc(var(--app-button-icon-side-padding) * -1);
    }

    /* Two classes, so the size wins over the default size of a button icon. */
    .diagnose-btn .diagnose-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
    }

    /* The checkbox and the menu button are taller than a line of cell text:
       they must not make their row taller than the others. */
    .select-col {
      width: var(--app-button-height-small);
    }

    td.select-col mat-checkbox,
    .diagnosis-col button,
    .actions-col button {
      margin-block: calc(
        (
            var(--app-button-height-small) -
              var(--mat-sys-body-medium-line-height)
          ) /
          -2
      );
    }

    .actions-col {
      width: var(--app-button-height-small);
      padding-inline-start: 0;
      text-align: right;
      white-space: nowrap;
    }

    .inline-actions {
      display: none;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-xxs);
    }

    .overflow-actions {
      display: flex;
      align-items: center;
      justify-content: flex-end;
    }

    .action-btn {
      --mat-icon-button-icon-color: var(--mat-sys-on-surface-variant);
    }

    .action-btn:hover,
    .action-btn:focus-visible {
      --mat-icon-button-icon-color: var(--mat-sys-on-surface);
    }

    @container insights-table (min-width: 820px) {
      .inline-actions {
        display: flex;
      }

      .overflow-actions {
        display: none;
      }

    }

    /* Compact row heights. A data row keeps the height of the shared table
       primitive. */
    .table tr.more-row,
    .table tr.less-row {
      height: auto;
    }

    .more-cell {
      color: var(--mat-sys-on-surface-variant);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .more-cell button {
      margin-block: calc(
        (
            var(--app-button-height-small) -
              var(--mat-sys-body-small-line-height)
          ) /
          -2
      );
    }

    .data-row.selected {
      background-color: var(--mat-sys-primary-container);
    }

    /* Under 820px of table the name of the sub-agent and the column of
       the diagnosis give their room to the label, as the row actions fold
       into their menu there: a diagnosed row keeps its check, after its
       label, and the menu has "Diagnose in chat". */
    @container insights-table (max-width: 819px) {
      .table th.agent-col,
      .table td.agent-col,
      .table th.diagnosis-col,
      .table td.diagnosis-col,
      .secondary-col {
        display: none;
      }

      .diagnosed-mark {
        display: block;
      }
    }

    /* A table narrower than 600px, on a phone or in a narrow region, has
       no age column and wraps its labels. */
    @container insights-table (max-width: 599px) {
      .table th.age-col,
      .table td.age-col {
        display: none;
      }

      .head-inline {
        flex-direction: column;
        align-items: flex-end;
        gap: 0;
      }

      .head-part {
        display: block;
      }

      .head-dot {
        display: none;
      }

      .label-line {
        flex-wrap: wrap;
        row-gap: var(--app-space-xs);
      }

      .row-link,
      .row-title {
        white-space: normal;
        overflow-wrap: anywhere;
      }
    }
  `,
})
export class InsightsTableComponent {
  private readonly agentContext = inject(AgentContext);
  private readonly router = inject(Router);
  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly destroyRef = inject(DestroyRef);
  private readonly injector = inject(Injector);
  private focusTimer: ReturnType<typeof setTimeout> | null = null;

  constructor() {
    this.destroyRef.onDestroy(() => {
      if (this.focusTimer !== null) clearTimeout(this.focusTimer);
    });
  }

  readonly model = input.required<InsightsTableModel>();
  /** Shows the first rows only; null shows every row. */
  readonly limit = input<number | null>(null);
  readonly ariaLabel = input("Open insights");
  /** False when the page already says, beside the table, what the
   *  sentences above it would say. */
  readonly showNotices = input(true);
  readonly groups = input<InsightGrouping>("none");
  /** Renders each group as a section heading above its own flat sheet. */
  readonly cardPerGroup = input(false);
  /** Adds the menu "More actions" at the end of each row. */
  readonly rowMenu = input(false);
  /** Turns each row into a choice: a checkbox in place of its link. */
  readonly selectable = input(false);
  readonly selected = input<ReadonlySet<string>>(new Set());
  /** The insight whose action is in flight: its menu is disabled. */
  readonly busyId = input<string | null>(null);
  /** The address of the list, so the page of an insight can link back to
   *  the same filters. */
  readonly listHref = input<string | null>(null);

  readonly selectionToggled = output<string>();
  readonly diagnose = output<InsightView>();
  readonly dismiss = output<InsightView>();
  /** The pointer entered the link of a row: a page may load its insight. */
  readonly rowEntered = output<string>();

  readonly newBadge = computed<StatusDisplay>(() => {
    const model = this.model();
    if (model.scope === "investigation") return NEW_IN_INVESTIGATION_BADGE;
    return model.windows
      ? {
          ...NEW_BADGE,
          detail: `First seen inside ${model.windows.now.range}. ${NO_DAYS_BEFORE_SENTENCE}`,
        }
      : NEW_BADGE;
  });
  readonly diagnosedStatus = DIAGNOSED_STATUS;
  /** A row without a diagnosis offers "Diagnose" where the rows have
   *  actions; a reader without them, and a row that is a choice, reads
   *  "Not diagnosed". */
  readonly canDiagnose = computed(() => this.rowMenu() && !this.selectable());
  readonly moreColumns = ["more"];
  readonly lessColumns = ["less"];

  readonly headerDatatips = computed(() =>
    buildColumnHeaderDatatips(this.model(), this.canDiagnose()),
  );

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly linkState = computed(() => {
    const href = this.listHref();
    return href ? { listHref: href } : undefined;
  });

  /** True when the table merges the directional trend arrow into Impact. */
  readonly mergesChange = computed(
    () =>
      this.model().period === "now" &&
      this.model().secondaryHeader?.word === "Change",
  );

  /** Shows the range/unit beside the primary header word when needed to
   *  disambiguate columns (31d view or count-only tables). */
  readonly showPrimaryRange = computed(
    () => this.model().period === "31d" || this.model().unit !== "share",
  );

  /** Compact locked Impact column width when the header is a single word. */
  readonly isCompactPrimary = computed(
    () => !this.showPrimaryRange() && this.model().unit === "share",
  );

  /** Without the windows nothing is "new", so the rows have no age groups. */
  readonly grouping = computed<InsightGrouping>(() =>
    this.groups() === "age" && !this.model().windows ? "none" : this.groups(),
  );

  private readonly chosenSort = signal<InsightTableSort>(DEFAULT_INSIGHT_SORT);

  /** Active sort synchronized across all group cards; falls back to Impact
   *  descending if the chosen column is hidden by the current grouping or period. */
  readonly activeSort = computed<InsightTableSort>(() => {
    const chosen = this.chosenSort();
    const visible = this.columns();
    if (!visible.includes(chosen.active)) return DEFAULT_INSIGHT_SORT;
    return chosen;
  });

  /** The groups whose rows are all shown; a new grouping folds them again. */
  private readonly expanded = linkedSignal<
    InsightGrouping,
    ReadonlySet<string>
  >({
    source: this.grouping,
    computation: () => new Set<string>(),
  });

  /** Non-empty sections, each with its visible rows and optional "Show all" row. */
  readonly sections = computed<readonly TableSection[]>(() => {
    const model = this.model();
    const sort = this.activeSort();
    const limit = this.limit();
    const grouping = this.grouping();
    // A table of the first rows (the Overview) keeps the rows of the
    // default order, the highest impact, and a sort reorders those rows:
    // the heading says which rows they are.
    const sourceRows =
      limit !== null
        ? sortInsightRows(model.rows.slice(0, limit), sort)
        : model.rows;
    const rawGroups: readonly RowGroup[] =
      grouping === "none"
        ? [{ key: UNGROUPED_KEY, label: "", count: "", rows: sourceRows }]
        : grouping === "age"
          ? buildAgeGroups(sourceRows, model)
          : buildAgentGroups(sourceRows);
    const groups: readonly RowGroup[] =
      limit !== null
        ? rawGroups
        : rawGroups.map((group) => ({
            ...group,
            rows: sortInsightRows(group.rows, sort),
          }));
    const expanded = this.expanded();
    const sections: TableSection[] = [];
    for (const group of groups) {
      if (group.rows.length === 0) continue;
      const shown = expanded.has(group.key)
        ? group.rows
        : group.rows.slice(0, GROUP_ROW_LIMIT);
      const sectionItems: TableItem[] = shown.map((row) => {
        const status = row.secondary?.status;
        const trend: ImpactTrend =
          status?.key === "up"
            ? "up"
            : status?.key === "down"
              ? "down"
              : status?.key === "steady"
                ? "steady"
                : "none";
        return {
          kind: "row",
          row,
          trend,
          trendIcon:
            trend === "up"
              ? "arrow_upward"
              : trend === "down"
                ? "arrow_downward"
                : null,
          trendAriaLabel:
            trend === "up"
              ? `Up ${status?.label ?? ""}`.trim()
              : trend === "down"
                ? `Down ${status?.label ?? ""}`.trim()
                : null,
        };
      });
      if (shown.length < group.rows.length) {
        sectionItems.push({
          kind: "more",
          key: group.key,
          hidden: group.rows.length - shown.length,
          total: group.rows.length,
        });
      } else if (
        group.rows.length > GROUP_ROW_LIMIT &&
        expanded.has(group.key)
      ) {
        sectionItems.push({
          kind: "less",
          key: group.key,
          total: group.rows.length,
        });
      }
      sections.push({
        key: group.key,
        label: grouping === "none" ? "" : group.label,
        tableName: group.tableName ?? `${group.label} insights`,
        count: grouping === "none" ? "" : group.count,
        ...(group.tip ? { tip: group.tip } : {}),
        items: sectionItems,
      });
    }
    return sections;
  });

  /** The items of the one table that is drawn without `cardPerGroup`: a
   *  group has its heading only above a sheet of its own. */
  readonly items = computed<readonly TableItem[]>(() =>
    this.sections().flatMap((section) => section.items),
  );

  /** The rows in the order they are drawn, group by group. */
  readonly rows = computed<readonly InsightTableRow[]>(() =>
    this.sections().flatMap((section) =>
      section.items.flatMap((item) => (item.kind === "row" ? [item.row] : [])),
    ),
  );

  /** The line of the last days is a column when the rows have one: every
   *  row of a list has it, or none, as it depends on the days with a result. */
  readonly showsTrend = computed(() =>
    this.model().rows.some((row) => row.trend !== null),
  );

  readonly trendHeaderDatatip: DatatipModel = {
    title: "Last 14 days",
    summary:
      "The insight on each of the last 14 UTC days, as a line. Each line has its own scale, from zero to its highest day: it shows whether the insight grows, holds or fades, and the Impact column says how large it is.",
  };

  readonly columns = computed<readonly string[]>(() => [
    ...(this.selectable() ? ["select"] : []),
    "insight",
    ...(this.model().namesAgents && this.grouping() !== "agent"
      ? ["agent"]
      : []),
    "age",
    ...(this.showsTrend() ? ["trend"] : []),
    "primary",
    ...(this.model().secondaryHeader && !this.mergesChange()
      ? ["secondary"]
      : []),
    "diagnosis",
    ...(this.canDiagnose() ? ["actions"] : []),
  ]);

  /** A row keeps its element when the list is read again, and with it the
   *  keyboard focus on its link. */
  trackItem(_index: number, item: TableItem): string {
    return item.kind === "row"
      ? `row:${item.row.id}`
      : `${item.kind}:${item.key}`;
  }

  isMore(_index: number, item: TableItem): boolean {
    return item.kind === "more";
  }

  isLess(_index: number, item: TableItem): boolean {
    return item.kind === "less";
  }

  formatCount(value: number): string {
    return formatAquaNumber(value);
  }

  showAll(groupKey: string): void {
    this.expanded.update((keys) => new Set([...keys, groupKey]));
  }

  showLess(groupKey: string, event?: Event): void {
    const anchor = (event?.currentTarget as HTMLElement | null)?.closest(
      "table",
    ) as HTMLElement | null;
    anchorElementOnCollapse(
      anchor,
      () => {
        this.expanded.update((keys) => {
          const next = new Set(keys);
          next.delete(groupKey);
          return next;
        });
      },
      this.injector,
    );
  }

  onSortChange(sort: Sort): void {
    if (!sort.direction) {
      this.chosenSort.set(DEFAULT_INSIGHT_SORT);
      return;
    }
    const active = sort.active as InsightSortColumn;
    this.chosenSort.set({ active, direction: sort.direction });
  }

  onRowEnter(insightId: string): void {
    if (!this.selectable()) {
      this.rowEntered.emit(insightId);
    }
  }

  /** Clicking a row toggles selection in merge mode or opens the insight. */
  onRowClick(event: MouseEvent, insightId: string): void {
    if (this.selectable()) {
      if (this.hasActiveSelection()) return;
      const target = event.target as Element | null;
      if (target?.closest("mat-checkbox")) return;
      this.selectionToggled.emit(insightId);
      this.focusRow(insightId);
      return;
    }
    if (this.shouldIgnoreRowPointer(event)) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey) {
      this.openInsightInNewTab(insightId);
      return;
    }
    void this.router.navigate(["/insights", insightId], {
      queryParams: this.agentQueryParams() ?? undefined,
      state: this.linkState(),
    });
  }

  onRowAuxClick(event: MouseEvent, insightId: string): void {
    if (this.selectable() || event.button !== 1) return;
    if (this.shouldIgnoreRowPointer(event)) return;
    event.preventDefault();
    this.openInsightInNewTab(insightId);
  }

  private openInsightInNewTab(insightId: string): void {
    const urlTree = this.router.createUrlTree(["/insights", insightId], {
      queryParams: this.agentQueryParams() ?? undefined,
    });
    const url = this.router.serializeUrl(urlTree);
    if (typeof window !== "undefined") {
      window.open(url, "_blank", "noopener");
    }
  }

  private hasActiveSelection(): boolean {
    const selection =
      typeof window !== "undefined" ? window.getSelection()?.toString() : "";
    return Boolean(selection && selection.trim().length > 0);
  }

  private shouldIgnoreRowPointer(event: MouseEvent): boolean {
    if (this.hasActiveSelection()) return true;
    const target = event.target;
    return (
      target instanceof Element &&
      target.closest('a, button, input, mat-checkbox, [role="button"]') !== null
    );
  }

  /** `j`, `k` and the arrows move between rows; `x` toggles a choice. */
  onRowKeydown(event: KeyboardEvent, insightId: string): void {
    if (
      event.defaultPrevented ||
      event.ctrlKey ||
      event.metaKey ||
      event.altKey
    ) {
      return;
    }
    // Keys inside the row menu button belong to the button.
    const target = event.target as Element | null;
    if (target?.closest("button")) return;
    const ids = this.rows().map((row) => row.id);
    const index = ids.indexOf(insightId);
    if (index < 0) return;

    if (event.key === "j" || event.key === "ArrowDown") {
      event.preventDefault();
      this.focusRow(ids[Math.min(ids.length - 1, index + 1)] as string);
    } else if (event.key === "k" || event.key === "ArrowUp") {
      event.preventDefault();
      this.focusRow(ids[Math.max(0, index - 1)] as string);
    } else if (event.key === "x" && this.selectable()) {
      event.preventDefault();
      this.selectionToggled.emit(insightId);
    }
  }

  /**
   * Moves keyboard focus to the target of a row: its link, or its checkbox
   * while the rows are choices.
   *
   * @param insightId - The insight of the row.
   * @returns True when the row is drawn and took focus.
   */
  focusRow(insightId: string): boolean {
    const target = this.findRowTargets().find(
      (candidate) => candidate.id === insightId,
    );
    if (!target) return false;
    target.element.focus();
    if (typeof target.element.scrollIntoView === "function") {
      target.element.scrollIntoView({ block: "nearest" });
    }
    return true;
  }

  /**
   * Moves keyboard focus to the row at a position, or to the last row when
   * the position is past the end.
   *
   * @param index - The position among the rows drawn.
   * @returns True when a row took focus.
   */
  focusRowAt(index: number): boolean {
    const ids = this.rows().map((row) => row.id);
    const id = ids[Math.min(Math.max(index, 0), ids.length - 1)];
    return id === undefined ? false : this.focusRow(id);
  }

  /**
   * Moves keyboard focus to the neighboring row after a row leaves the table,
   * re-asserting focus on the next tick in case a closing overflow menu
   * returned focus to `document.body`.
   *
   * @param removedIndex - Zero-based position of the removed row.
   * @param fallback - Optional callback when no row remains to focus.
   */
  focusAfterRemoval(removedIndex: number, fallback?: () => void): void {
    const applyFocus = () => {
      if (!this.focusRowAt(removedIndex)) {
        fallback?.();
      }
    };

    afterNextRender(
      () => {
        applyFocus();
        if (this.focusTimer !== null) clearTimeout(this.focusTimer);
        this.focusTimer = setTimeout(() => {
          this.focusTimer = null;
          if (
            typeof document !== "undefined" &&
            document.activeElement === document.body
          ) {
            applyFocus();
          }
        }, 0);
      },
      { injector: this.injector },
    );
  }

  /** The focusable target of each drawn row, in order. */
  private findRowTargets(): { id: string; element: HTMLElement }[] {
    const rows = this.rows();
    const elements = [
      ...this.host.nativeElement.querySelectorAll<HTMLElement>(
        this.selectable()
          ? 'tr.data-row input[type="checkbox"]'
          : "tr.data-row a.row-link",
      ),
    ];
    return elements.flatMap((element, index) => {
      const id = rows[index]?.id;
      return id === undefined ? [] : [{ id, element }];
    });
  }
}

interface RowGroup {
  readonly key: string;
  readonly label: string;
  /** The accessible name of the table when the label with "insights" after
   *  it does not read as a name. */
  readonly tableName?: string;
  readonly count: string;
  readonly tip?: DatatipModel;
  readonly rows: readonly InsightTableRow[];
}

/** "New since {first day of Now}" and "Recurring", each with its count. */
function buildAgeGroups(
  rows: readonly InsightTableRow[],
  model: InsightsTableModel,
): RowGroup[] {
  const fresh = rows.filter((row) => row.isNew);
  const older = rows.filter((row) => !row.isNew);
  const since = model.windows ? formatUtcDay(model.windows.now.startDay) : "";
  return [
    {
      key: "new",
      label: `New since ${since}`,
      tableName: `Insights new since ${since}`,
      count: formatAquaNumber(fresh.length),
      tip: buildInsightGroupDatatip("new", model.windows),
      rows: fresh,
    },
    {
      key: "recurring",
      label: "Recurring",
      count: formatAquaNumber(older.length),
      tip: buildInsightGroupDatatip("recurring", model.windows),
      rows: older,
    },
  ];
}

/** One group per sub-agent, in the order of their first row: the rows are
 *  sorted by the value now, so the sub-agent with the highest comes first. */
function buildAgentGroups(rows: readonly InsightTableRow[]): RowGroup[] {
  const byAgent = new Map<string, InsightTableRow[]>();
  for (const row of rows) {
    const group = byAgent.get(row.agent) ?? [];
    group.push(row);
    byAgent.set(row.agent, group);
  }
  return [...byAgent].map(([agent, agentRows]) => {
    return {
      key: agent,
      label: agent,
      count: formatAquaNumber(agentRows.length),
      rows: agentRows,
    };
  });
}
