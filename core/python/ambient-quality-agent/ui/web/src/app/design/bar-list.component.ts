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

import { ChangeDetectionStrategy, Component, input } from "@angular/core";
import { RouterLink } from "@angular/router";

/** One row of a bar list: a name, its count, and its part of the whole. */
export interface BarListRow {
  readonly key: string;
  readonly label: string;
  /** The count at the end of the head line, such as "9". */
  readonly value: string;
  /** The filled part of the track, from 0 to 1. */
  readonly share: number;
  /** The same fact as text, such as "9 of 14 open insights". */
  readonly trackLabel: string;
  /** One line under the bar, such as "Highest impact 4.4%". */
  readonly detail?: string;
  /** Where the name leads; a row without it prints the name as text. */
  readonly routerLink?: string | readonly string[];
  readonly queryParams?: Record<string, string | number | null | undefined>;
}

/**
 * A short list of names that share one total: each row is a head line with
 * the name and its count, one 8px track with the part of the total in the
 * mark color of a neutral series, and one line of detail. The rows read as
 * the stages of the pipeline do.
 */
@Component({
  selector: "aqua-bar-list",
  imports: [RouterLink],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="rows" role="list" [attr.aria-label]="ariaLabel()">
      @for (row of rows(); track row.key) {
        <div class="row" role="listitem">
          <p class="row-head aqua-tabular">
            @if (row.routerLink; as link) {
              <a
                class="aqua-link row-label"
                [class.aqua-mono]="monoLabels()"
                [routerLink]="link"
                [queryParams]="row.queryParams"
                >{{ row.label }}</a
              >
            } @else {
              <span class="row-label" [class.aqua-mono]="monoLabels()">{{
                row.label
              }}</span>
            }
            <span class="row-value">{{ row.value }}</span>
          </p>
          <div
            class="aqua-chart-track"
            role="img"
            [attr.aria-label]="row.trackLabel"
          >
            @if (row.share > 0) {
              <span
                class="part aqua-chart-mark"
                [style.width.%]="clampPercent(row.share)"
              ></span>
            }
          </div>
          @if (row.detail; as detail) {
            <p class="row-detail aqua-tabular">{{ detail }}</p>
          }
        </div>
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* One column in a narrow sheet; in a wide one the rows stand side by
       side, so a bar is never much longer than its name. A column is at
       most as wide as the sheet, so the count stays inside it. */
    .rows {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(min(15rem, 100%), 1fr));
      gap: var(--app-space-m) var(--app-space-xl);
    }

    .row {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      min-width: 0;
    }

    /* The name at the start and the count at the end, in the type of a
       readout. */
    /* Over the track: the focus ring of the name reaches into the gap. */
    .row-head {
      position: relative;
      z-index: 1;
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-m);
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    .row-label {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .row-value {
      flex-shrink: 0;
    }

    .row-detail {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* A share above zero stays visible. */
    .part {
      min-width: var(--app-space-xs);
    }
  `,
})
export class BarListComponent {
  readonly rows = input.required<readonly BarListRow[]>();
  readonly ariaLabel = input.required<string>();
  /** True for names that are identifiers: they print in the code font. */
  readonly monoLabels = input(false);

  clampPercent(share: number): number {
    return Number.isFinite(share) ? Math.min(1, Math.max(0, share)) * 100 : 0;
  }
}
