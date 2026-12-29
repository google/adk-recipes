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
} from "@angular/core";
import { MatProgressBarModule } from "@angular/material/progress-bar";

/**
 * Quiet loading placeholder: renders either column-matched table skeleton bones
 * (when `columns` is supplied) or Material's indeterminate progress bar with
 * neutral `surface-dim` placeholder bars.
 */
@Component({
  selector: "aqua-loading-state",
  imports: [MatProgressBarModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="loading"
      [class.sheet]="variant() === 'sheet'"
      [class.loading-table]="hasTableColumns()"
    >
      @if (hasTableColumns()) {
        <p class="aqua-sr-only">{{ label() }}</p>
        <div
          class="table-skeleton"
          aria-hidden="true"
          [style.--skeleton-cols]="columnTemplate()"
        >
          <div class="table-skeleton-head">
            @for (col of columnWidths(); track $index) {
              <span
                class="bone bone-head"
                [class.bone-end]="$index >= columnWidths().length - 2"
                [style.width.%]="col"
              ></span>
            }
          </div>
          @for (rowIdx of rowIndices(); track rowIdx) {
            <div class="table-skeleton-row">
              @for (col of resolveRowBoneWidths(rowIdx); track $index) {
                <span
                  class="bone"
                  [class.bone-end]="$index >= columnWidths().length - 2"
                  [style.width.%]="col"
                ></span>
              }
            </div>
          }
        </div>
      } @else {
        <mat-progress-bar
          mode="indeterminate"
          [attr.tabindex]="null"
          aria-hidden="true"
        />
        <p class="label">{{ label() }}</p>
        @if (rowIndices().length > 0) {
          <div class="skeletons" aria-hidden="true">
            @for (idx of rowIndices(); track idx) {
              <div class="skeleton-bar" [class.short]="idx % 2 === 1"></div>
            }
          </div>
        }
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
    }

    .loading {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      padding: var(--app-space-l) 0;
    }

    .loading.loading-table {
      padding: 0;
    }

    .loading.sheet {
      padding: var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-surface-bright);
      box-shadow: var(--app-card-ring);
    }

    .label {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .table-skeleton {
      display: flex;
      flex-direction: column;
      width: 100%;
    }

    .table-skeleton-head,
    .table-skeleton-row {
      display: grid;
      grid-template-columns: var(--skeleton-cols);
      align-items: center;
      gap: var(--app-space-l);
      padding-inline: var(--app-space-l);
    }

    .table-skeleton-head {
      padding-block: var(--app-space-m) var(--app-space-s);
      border-bottom: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .table-skeleton-row {
      padding-block: calc(var(--app-space-s) + var(--app-space-xxs));
      border-bottom: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .table-skeleton-row:last-child {
      border-bottom: 0;
    }

    .bone {
      display: block;
      height: var(--app-space-m);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-dim);
    }

    .bone-head {
      height: var(--app-space-s);
    }

    .bone-end {
      justify-self: end;
    }

    .skeletons {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .skeleton-bar {
      height: var(--app-space-l);
      width: 100%;
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-surface-dim);
      background-image: linear-gradient(
        90deg,
        var(--mat-sys-surface-dim) 0%,
        var(--mat-sys-surface-dim) 38%,
        var(--mat-sys-surface-bright) 50%,
        var(--mat-sys-surface-dim) 62%,
        var(--mat-sys-surface-dim) 100%
      );
      background-size: 300vw 100%;
      background-attachment: fixed;
      background-repeat: no-repeat;
      background-position: 100% 0;
      animation: aqua-skeleton-wave var(--app-motion-duration-skeleton)
        var(--app-easing-linear) infinite;
    }

    @media (prefers-reduced-motion: reduce), (forced-colors: active) {
      .skeleton-bar {
        background-image: none;
        animation: none;
      }
    }

    .skeleton-bar.short {
      width: 68%;
    }
  `,
})
export class LoadingStateComponent {
  readonly label = input("Loading…");
  readonly variant = input<"sheet" | "inline">("sheet");
  readonly rows = input(3);
  /** Optional CSS grid track sizes to render column-matched table skeleton bones. */
  readonly columns = input<readonly string[]>([]);

  readonly hasTableColumns = computed(() => this.columns().length > 0);
  readonly columnTemplate = computed(() => this.columns().join(" "));

  readonly columnWidths = computed(() =>
    this.columns().map((_, index) => (index === 0 ? 28 : 56)),
  );

  readonly rowIndices = computed(() => {
    const count = Math.max(0, Math.min(8, Math.floor(this.rows())));
    return Array.from({ length: count }, (_, i) => i);
  });

  resolveRowBoneWidths(rowIdx: number): number[] {
    const leadWidths = [74, 62, 82, 56, 70, 66, 78, 60];
    return this.columns().map((_, colIdx) => {
      if (colIdx === 0) {
        return leadWidths[rowIdx % leadWidths.length] ?? 68;
      }
      return (rowIdx + colIdx) % 2 === 0 ? 64 : 48;
    });
  }
}
