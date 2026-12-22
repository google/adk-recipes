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
  inject,
  input,
  linkedSignal,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatButtonToggleModule } from "@angular/material/button-toggle";
import { MatFormFieldModule } from "@angular/material/form-field";
import {
  MatPaginatorIntl,
  MatPaginatorModule,
  type PageEvent,
} from "@angular/material/paginator";
import { MatSelectModule } from "@angular/material/select";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import { RouterLink } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { buildInvestigationTrajectoriesKey } from "../../data/query-keys";
import {
  DatatipDirective,
  type DatatipModel,
} from "../../design/datatip.directive";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { ScrollRegionComponent } from "../../design/scroll-region.component";
import { SearchFieldComponent } from "../../design/search-field.component";
import { buildAgentScope } from "../../lib/aqua-types";
import { formatPickedSignal } from "../../lib/estimates";
import { formatAquaNumber } from "../../lib/formatters";
import { ABSENT } from "../../lib/investigation-summary";
import type { TableSort } from "../../lib/table-sort";
import {
  buildTrajectoryRows,
  countTrajectoryOutcomes,
  filterTrajectoryRows,
  loadInvestigationTrajectories,
  OUTCOME_LABELS,
  sortTrajectoryRows,
  TRAJECTORY_OUTCOMES,
  type TrajectoryColumn,
  type TrajectoryFilter,
  type TrajectoryList,
} from "./investigation-trajectories-model";
import { AquaPaginatorIntl } from "./paginator-intl";

/** Rows of a page of the table. */
const PAGE_SIZE = 25;

const PAGE_SIZE_OPTIONS: readonly number[] = [25, 50, 100];

/**
 * The sampled trajectories that one investigation read, in a table: what
 * the investigation did with each, and why it picked it. A row leads to the page
 * of the trajectory.
 */
@Component({
  selector: "aqua-investigation-trajectories",
  imports: [
    DatatipDirective,
    EmptyStateComponent,
    ErrorStateComponent,
    LoadingStateComponent,
    MatButtonModule,
    MatButtonToggleModule,
    MatFormFieldModule,
    MatPaginatorModule,
    MatSelectModule,
    MatSortModule,
    MatTableModule,
    MatTooltipModule,
    RouterLink,
    ScrollRegionComponent,
    SearchFieldComponent,
  ],
  providers: [{ provide: MatPaginatorIntl, useClass: AquaPaginatorIntl }],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <!-- A read that fails keeps the rows the panel holds: the failure
         stands above them. -->
    @if (listQuery.error(); as err) {
      <aqua-error-state
        leadIn="Couldn't load the trajectories of this investigation"
        [error]="err"
        (retry)="refresh()"
      />
    }
    @if (!listQuery.data()) {
      @if (!listQuery.error()) {
        <aqua-loading-state
          label="Loading the trajectories of this investigation…"
          variant="inline"
          [rows]="4"
          [columns]="tableSkeletonColumns"
        />
      }
    } @else if (rows().length === 0) {
      <p class="aqua-empty-line">
        No trajectory is recorded for this investigation.
      </p>
    } @else {
      <div class="aqua-toolbar trajectories-toolbar">
        <div class="aqua-toolbar-start">
          <span class="aqua-toolbar-control">
            <span class="aqua-toolbar-label" aria-hidden="true">Outcome</span>
            <mat-button-toggle-group
              class="outcome-switch"
              aria-label="Outcome"
              [value]="filter()"
              (change)="setFilter($event.value)"
            >
              <mat-button-toggle value="all">All</mat-button-toggle>
              @for (choice of outcomeChoices(); track choice.value) {
                <mat-button-toggle [value]="choice.value">{{
                  choice.label
                }}</mat-button-toggle>
              }
            </mat-button-toggle-group>
            <!-- A narrow panel has no room for the names of the outcomes
                 side by side: the same choice is a select there. -->
            <mat-form-field
              class="outcome-select aqua-toolbar-select"
              appearance="outline"
              subscriptSizing="dynamic"
            >
              <mat-select
                aria-label="Outcome"
                [value]="filter()"
                (selectionChange)="setFilter($event.value)"
              >
                <mat-option value="all">All</mat-option>
                @for (choice of outcomeChoices(); track choice.value) {
                  <mat-option [value]="choice.value">{{
                    choice.label
                  }}</mat-option>
                }
              </mat-select>
            </mat-form-field>
          </span>
        </div>
        <div class="aqua-toolbar-end">
          <aqua-search-field
            label="Search trajectory IDs"
            [value]="query()"
            (valueChange)="setQuery($event)"
          />
        </div>
      </div>

      @if (sortedRows().length > 0) {
        <aqua-scroll-region
          class="trajectories-scroll"
          label="Trajectories of this investigation"
        >
          <!-- The rows arrive in the order of the server, which is no
               column: a third click on a header returns to it. -->
          <table
            mat-table
            matSort
            class="aqua-table aqua-table-inset trajectories-table"
            [class.paged]="hasPages()"
            [dataSource]="pageRows()"
            (matSortChange)="onSortChange($event)"
            aria-label="Trajectories of this investigation"
          >
            <ng-container matColumnDef="trajectory">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="trajectory"
                start="asc"
                sortActionDescription="Sort by trajectory"
                [aquaDatatip]="headerTips.trajectory"
                [aquaDatatipAnchor]="trajectoryHead"
              >
                <span #trajectoryHead class="aqua-tip-trigger"
                  >Trajectory</span
                >
              </th>
              <td mat-cell *matCellDef="let row">
                @if (row.hasPage) {
                  <a
                    class="aqua-link aqua-mono trajectory-id"
                    [routerLink]="[
                      '/investigations',
                      investigationId(),
                      'trajectories',
                      row.id,
                    ]"
                    [queryParams]="agentQueryParams()"
                    [matTooltip]="row.id"
                    [matTooltipDisabled]="!row.isShortened"
                    >{{ row.shortId }}</a
                  >
                } @else {
                  <span
                    class="aqua-mono trajectory-id"
                    [matTooltip]="row.id"
                    [matTooltipDisabled]="!row.isShortened"
                    >{{ row.shortId }}</span
                  >
                }
              </td>
            </ng-container>
            <ng-container matColumnDef="outcome">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="outcome"
                start="asc"
                sortActionDescription="Sort by outcome"
                [aquaDatatip]="headerTips.outcome"
                [aquaDatatipAnchor]="outcomeHead"
              >
                <span #outcomeHead class="aqua-tip-trigger">Outcome</span>
              </th>
              <td mat-cell *matCellDef="let row" class="outcome-col">
                <span>{{ row.outcomeLabel }}</span>
                @if (row.outcomeNote; as note) {
                  <span class="outcome-note">{{ note }}</span>
                }
              </td>
            </ng-container>
            <ng-container matColumnDef="picked">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="picked"
                start="desc"
                sortActionDescription="Sort by risk signals"
                class="picked-col"
                [aquaDatatip]="headerTips.picked"
                [aquaDatatipAnchor]="pickedHead"
              >
                <span #pickedHead class="aqua-tip-trigger">Risk signals</span>
              </th>
              <td mat-cell *matCellDef="let row" class="picked-col">
                @if (row.signals.length > 0) {
                  <ul class="signals" aria-label="Risk signals">
                    @for (signal of row.signals; track signal.key) {
                      <li
                        class="aqua-pill"
                        tabindex="0"
                        [matTooltip]="signal.description"
                      >
                        {{ formatSignal(signal) }}
                      </li>
                    }
                  </ul>
                } @else {
                  <span class="cell-muted">{{ absent }}</span>
                }
              </td>
            </ng-container>
            <ng-container matColumnDef="tokens">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="tokens"
                start="desc"
                arrowPosition="before"
                sortActionDescription="Sort by tokens"
                class="num-col tokens-col"
                [aquaDatatip]="headerTips.tokens"
                [aquaDatatipAnchor]="tokensHead"
                aquaDatatipAlign="end"
              >
                <span #tokensHead class="aqua-tip-trigger">Tokens</span>
              </th>
              <td
                mat-cell
                *matCellDef="let row"
                class="num-col tokens-col aqua-tabular"
              >
                {{ row.tokensText }}
              </td>
            </ng-container>
            <ng-container matColumnDef="slowest">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="slowest"
                start="desc"
                arrowPosition="before"
                sortActionDescription="Sort by slowest turn"
                class="num-col slowest-col"
                [aquaDatatip]="headerTips.slowest"
                [aquaDatatipAnchor]="slowestHead"
                aquaDatatipAlign="end"
              >
                <span #slowestHead class="aqua-tip-trigger">Slowest turn</span>
              </th>
              <td
                mat-cell
                *matCellDef="let row"
                class="num-col slowest-col aqua-tabular"
              >
                {{ row.slowestText }}
              </td>
            </ng-container>
            <tr mat-header-row *matHeaderRowDef="columns"></tr>
            <tr mat-row *matRowDef="let row; columns: columns"></tr>
          </table>
        </aqua-scroll-region>
        @if (truncatedNote(); as note) {
          <p class="aqua-table-note trajectories-note">{{ note }}</p>
        }
        @if (hasPages()) {
          <mat-paginator
            class="trajectories-paginator aqua-tabular"
            aria-label="Pages of trajectories"
            [length]="sortedRows().length"
            [pageIndex]="askedPage()"
            [pageSize]="pageSize()"
            [pageSizeOptions]="pageSizeOptions"
            showFirstLastButtons
            (page)="onPage($event)"
          />
        }
      } @else {
        <aqua-empty-state [heading]="emptyHeading()" [compact]="true">
          <button
            aquaEmptyActions
            type="button"
            matButton="tonal"
            (click)="clearFilters()"
          >
            {{ filter() === "all" ? "Clear search" : "Clear filters" }}
          </button>
        </aqua-empty-state>
      }
    }
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* A failure above kept rows stands as far over them as the toolbar
       over the table. */
    aqua-error-state:not(:last-child) {
      margin-bottom: var(--app-space-m);
    }

    /* The toolbar stands 12px over the head of the table, as the lines of a
       wrapped toolbar are apart. */
    .trajectories-toolbar {
      margin-bottom: var(--app-space-m);
    }

    /* Inside a padded panel the ring of the region stands around it, clear
       of the first column. */
    .trajectories-scroll {
      --scroll-ring-offset: 2px;
      --scroll-ring-radius: var(--mat-sys-corner-extra-small);
      --scroll-ring-room: 7px;
    }

    .trajectories-table {
      width: 100%;
      background-color: transparent;
    }

    /* A row is as tall as a row that holds a signal: the rows are equally
       tall with and without one. The last row ends at the padding of the
       panel, and at the rule of the paginator when the table has pages. */
    .trajectories-table tr[mat-row]:not(:last-child),
    .trajectories-table.paged tr[mat-row] {
      height: calc(
        var(--app-space-xxl) + 2 * (var(--app-space-s) + var(--app-space-xxs)) +
          var(--app-border-width)
      );
    }

    .trajectories-table.paged tr[mat-row]:last-child td {
      padding-bottom: calc(var(--app-space-s) + var(--app-space-xxs));
    }

    /* An ID in the small code font, as in the Evidence of an insight. */
    .trajectory-id {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      white-space: nowrap;
    }

    span.trajectory-id {
      color: var(--mat-sys-on-surface);
    }

    .outcome-col {
      white-space: nowrap;
    }

    /* The second line of an outcome, in the form of a line under a name. */
    .outcome-note {
      display: block;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .signals {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-xs);
      margin: 0;
      padding: 0;
      list-style: none;
    }

    .cell-muted {
      color: var(--mat-sys-on-surface-variant);
    }

    .num-col {
      text-align: right;
      white-space: nowrap;
    }

    .trajectories-note {
      padding-inline: 0;
    }

    /* The paginator ends at the edges of the table, inside the panel. */
    .trajectories-paginator {
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    /* A narrow panel drops the two measures first and then the signals: the
       trajectory and its outcome stay. */
    :host {
      container: trajectories / inline-size;
    }

    @container trajectories (max-width: 699px) {
      .trajectories-table th.tokens-col,
      .trajectories-table td.tokens-col,
      .trajectories-table th.slowest-col,
      .trajectories-table td.slowest-col {
        display: none;
      }
    }

    /* Room for the longest name of an outcome. */
    .outcome-select {
      display: none;
      width: 176px;
      max-width: 100%;
    }

    @container trajectories (max-width: 519px) {
      /* As specific as the rule of the theme that lays the switch out. */
      mat-button-toggle-group.outcome-switch[role="radiogroup"] {
        display: none;
      }

      .outcome-select {
        display: inline-flex;
      }
    }

    @container trajectories (max-width: 479px) {
      .trajectories-table th.picked-col,
      .trajectories-table td.picked-col {
        display: none;
      }
    }
  `,
})
export class InvestigationTrajectoriesComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);

  readonly investigationId = input.required<string>();

  readonly absent = ABSENT;
  readonly pageSizeOptions = PAGE_SIZE_OPTIONS;
  readonly formatSignal = formatPickedSignal;
  readonly columns: readonly TrajectoryColumn[] = [
    "trajectory",
    "outcome",
    "picked",
    "tokens",
    "slowest",
  ];
  readonly tableSkeletonColumns = [
    "8rem",
    "7rem",
    "minmax(0, 1fr)",
    "5rem",
  ] as const;

  readonly headerTips: Readonly<Record<TrajectoryColumn, DatatipModel>> = {
    trajectory: {
      title: "Trajectory",
      summary:
        "The ID of a sampled trajectory that this investigation read. It opens the trajectory with its findings.",
    },
    outcome: {
      title: "Outcome",
      summary:
        "What the investigation did with the trajectory. In an insight: a finding of the trajectory is part of an insight. No insight: it was evaluated and reached no insight, because it passed or because its findings formed none. Ingestion failed: no usable content came in, so it was not evaluated.",
    },
    picked: {
      title: "Risk signals",
      summary:
        "The risk signals that raised the chance that the trajectory was picked. A trajectory without one had the lowest chance.",
    },
    tokens: {
      title: "Tokens",
      summary: "Total tokens across the trajectory.",
    },
    slowest: {
      title: "Slowest turn",
      summary: "Duration of the slowest turn of the trajectory.",
    },
  };

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly listQuery = this.cache.watch<TrajectoryList>(
    () =>
      buildInvestigationTrajectoriesKey(
        buildAgentScope(this.agentContext.agentKey()),
        this.investigationId(),
      ),
    () =>
      loadInvestigationTrajectories((pageToken) =>
        this.api.getInvestigationTrajectories(
          this.agentContext.agentKey(),
          this.investigationId(),
          pageToken,
        ),
      ),
  );

  readonly rows = computed(() =>
    buildTrajectoryRows(this.listQuery.data()?.trajectories ?? []),
  );

  /** The outcomes that a trajectory of this investigation has: a filter
   *  without a row is no choice. */
  readonly outcomeChoices = computed(() => {
    const counts = countTrajectoryOutcomes(this.rows());
    return TRAJECTORY_OUTCOMES.filter((value) => counts[value] > 0).map(
      (value) => ({ value, label: OUTCOME_LABELS[value] }),
    );
  });

  /** The filter, the search and the order belong to one investigation. */
  readonly filter = linkedSignal<string, TrajectoryFilter>({
    source: () => this.investigationId(),
    computation: () => "all",
  });
  readonly query = linkedSignal<string, string>({
    source: () => this.investigationId(),
    computation: () => "",
  });
  private readonly sort = linkedSignal<
    string,
    TableSort<TrajectoryColumn> | null
  >({
    source: () => this.investigationId(),
    computation: () => null,
  });
  readonly pageSize = signal(PAGE_SIZE);

  readonly sortedRows = computed(() =>
    sortTrajectoryRows(
      filterTrajectoryRows(this.rows(), this.filter(), this.query()),
      this.sort(),
    ),
  );

  /** The page asked for; a filter, a search or a sort starts at the first
   *  page. */
  readonly askedPage = linkedSignal<unknown, number>({
    source: () => [this.sortedRows(), this.pageSize()],
    computation: () => 0,
  });

  /** A list of one page at the smallest size has no paginator. */
  readonly hasPages = computed(() => this.sortedRows().length > PAGE_SIZE);

  readonly pageRows = computed(() => {
    const start = this.askedPage() * this.pageSize();
    return this.sortedRows().slice(start, start + this.pageSize());
  });

  /** Says that the table holds a part of the sample; null when it holds
   *  all of it. */
  readonly truncatedNote = computed<string | null>(() => {
    const list = this.listQuery.data();
    if (!list?.truncated) return null;
    const read = formatAquaNumber(list.trajectories.length);
    return list.total !== null
      ? `The first ${read} of ${formatAquaNumber(list.total)} trajectories.`
      : `The first ${read} trajectories.`;
  });

  readonly emptyHeading = computed(() => {
    const query = this.query().trim();
    if (query) return `No trajectory matches "${query}".`;
    return "No trajectory matches the filter.";
  });

  setFilter(value: TrajectoryFilter): void {
    this.filter.set(value);
  }

  setQuery(value: string): void {
    this.query.set(value);
  }

  clearFilters(): void {
    this.filter.set("all");
    this.query.set("");
  }

  onSortChange(sort: Sort): void {
    this.sort.set(
      sort.direction
        ? {
            active: sort.active as TrajectoryColumn,
            direction: sort.direction,
          }
        : null,
    );
  }

  onPage(event: PageEvent): void {
    if (event.pageSize !== this.pageSize()) {
      this.pageSize.set(event.pageSize);
      return;
    }
    this.askedPage.set(event.pageIndex);
  }

  refresh(): void {
    void this.listQuery.refresh();
  }
}
