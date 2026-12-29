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
  input,
  signal,
} from "@angular/core";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import {
  DatatipDirective,
  type DatatipModel,
} from "../../design/datatip.directive";
import { ScrollRegionComponent } from "../../design/scroll-region.component";
import { StatusDisplayComponent } from "../../design/status-display.component";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../../lib/table-sort";
import type { DeploymentEffectRow } from "./deployment-effect";

type EffectColumn = "deployment" | "before" | "after" | "change";

const DEFAULT_SORT: TableSort<EffectColumn> = {
  active: "deployment",
  direction: "desc",
};

/**
 * The share of an insight before and after each deployment of the agent, in
 * a table: whether a deployment made the insight rarer.
 */
@Component({
  selector: "aqua-deployment-effects",
  imports: [
    DatatipDirective,
    MatSortModule,
    MatTableModule,
    ScrollRegionComponent,
    StatusDisplayComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-scroll-region label="Before and after a deployment">
      <table
        mat-table
        matSort
        class="aqua-table effects-table"
        [dataSource]="sortedRows()"
        [matSortActive]="sort().active"
        [matSortDirection]="sort().direction"
        matSortDisableClear
        (matSortChange)="onSortChange($event)"
        aria-label="Before and after a deployment"
      >
        <ng-container matColumnDef="deployment">
          <th
            mat-header-cell
            *matHeaderCellDef
            mat-sort-header="deployment"
            start="desc"
            sortActionDescription="Sort by deployment"
            [aquaDatatip]="headerTips.deployment"
            [aquaDatatipAnchor]="deploymentHead"
          >
            <span #deploymentHead class="aqua-tip-trigger">Deployment</span>
          </th>
          <td mat-cell *matCellDef="let row">
            <span class="effect-day">{{ row.dayLabel }}</span>
            <span class="effect-note">{{ row.deployments }}</span>
          </td>
        </ng-container>
        <ng-container matColumnDef="before">
          <th
            mat-header-cell
            *matHeaderCellDef
            mat-sort-header="before"
            start="desc"
            arrowPosition="before"
            sortActionDescription="Sort by before deployment"
            class="num-col side-col"
            [aquaDatatip]="headerTips.before"
            [aquaDatatipAnchor]="beforeHead"
            aquaDatatipAlign="end"
          >
            <span #beforeHead class="aqua-tip-trigger">Before deployment</span>
          </th>
          <td mat-cell *matCellDef="let row" class="num-col side-col">
            <span class="aqua-tabular">{{ row.before.text }}</span>
            @if (row.before.range; as range) {
              <span class="effect-note"
                >{{ range
                }}<span class="effect-measured"> · {{ row.before.measured }}</span></span
              >
            }
          </td>
        </ng-container>
        <ng-container matColumnDef="after">
          <th
            mat-header-cell
            *matHeaderCellDef
            mat-sort-header="after"
            start="desc"
            arrowPosition="before"
            sortActionDescription="Sort by after deployment"
            class="num-col side-col"
            [aquaDatatip]="headerTips.after"
            [aquaDatatipAnchor]="afterHead"
            aquaDatatipAlign="end"
          >
            <span #afterHead class="aqua-tip-trigger">After deployment</span>
          </th>
          <td mat-cell *matCellDef="let row" class="num-col side-col">
            <span class="aqua-tabular">{{ row.after.text }}</span>
            @if (row.after.range; as range) {
              <span class="effect-note"
                >{{ range
                }}<span class="effect-measured"> · {{ row.after.measured }}</span></span
              >
            }
          </td>
        </ng-container>
        <ng-container matColumnDef="change">
          <th
            mat-header-cell
            *matHeaderCellDef
            mat-sort-header="change"
            start="desc"
            arrowPosition="before"
            sortActionDescription="Sort by change"
            class="num-col change-col"
            [aquaDatatip]="headerTips.change"
            [aquaDatatipAnchor]="changeHead"
            aquaDatatipAlign="end"
          >
            <span #changeHead class="aqua-tip-trigger">Change</span>
          </th>
          <td mat-cell *matCellDef="let row" class="num-col change-col">
            @if (row.status; as status) {
              <aqua-status-display [status]="status" />
            } @else {
              <span class="effect-plain">{{ row.changeText }}</span>
            }
          </td>
        </ng-container>
        <tr mat-header-row *matHeaderRowDef="columns"></tr>
        <tr mat-row *matRowDef="let row; columns: columns"></tr>
      </table>
    </aqua-scroll-region>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .effects-table {
      width: 100%;
    }

    /* The day in the weight of a row title, as the name of a metric. */
    .effect-day {
      display: block;
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
      white-space: nowrap;
    }

    /* The line under a value: what it was measured over. */
    .effect-note {
      display: block;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      white-space: nowrap;
    }

    .num-col {
      text-align: right;
      white-space: nowrap;
    }

    /* The two shares stand side by side before the change: the day takes
       the rest of the row. */
    .side-col {
      width: 17rem;
    }

    .change-col {
      width: 7rem;
    }

    /* In a narrow sheet the lines under the values break, so the four
       columns fit without a sideways scroll. */
    :host {
      container: deployment-effects / inline-size;
    }

    @container deployment-effects (max-width: 599px) {
      .effect-note {
        white-space: normal;
      }

      /* The days stay; how many of them have evaluated trajectories is in
         the chart. */
      .effect-measured {
        display: none;
      }

      .side-col,
      .change-col {
        width: auto;
      }
    }

    .effect-plain {
      color: var(--mat-sys-on-surface-variant);
    }
  `,
})
export class DeploymentEffectsComponent {
  /** The deployment days of the chart, newest first. */
  readonly rows = input.required<readonly DeploymentEffectRow[]>();

  readonly columns: readonly EffectColumn[] = [
    "deployment",
    "before",
    "after",
    "change",
  ];

  readonly headerTips: Readonly<Record<EffectColumn, DatatipModel>> = {
    deployment: {
      title: "Deployment",
      summary:
        "A UTC day on which a revision of the agent was deployed, with the revisions of that day and their times.",
    },
    before: {
      title: "Before deployment",
      summary:
        "Estimated share of all trajectories that show this insight, over the days from the previous deployment (or from the start of the chart) to the day before this one. The day of a deployment counts on neither side.",
    },
    after: {
      title: "After deployment",
      summary:
        "The same share over the days after this deployment, up to the next deployment or the end of the chart.",
    },
    change: {
      title: "Change",
      summary:
        "The points between the share before and the share after. A drop says the insight got rarer after the deployment; it does not say the deployment is the cause.",
    },
  };

  readonly sort = signal<TableSort<EffectColumn>>(DEFAULT_SORT);

  readonly sortedRows = computed(() => {
    const sort = this.sort();
    return sortRowsStable(this.rows(), sort.direction, (a, b, dir) => {
      switch (sort.active) {
        case "deployment":
          return compareText(a.day, b.day, dir);
        case "before":
          return compareNullableNumber(a.before.share, b.before.share, dir);
        case "after":
          return compareNullableNumber(a.after.share, b.after.share, dir);
        case "change":
          return compareNullableNumber(a.points, b.points, dir);
      }
    });
  });

  onSortChange(sort: Sort): void {
    this.sort.set(
      sort.direction
        ? { active: sort.active as EffectColumn, direction: sort.direction }
        : DEFAULT_SORT,
    );
  }
}
