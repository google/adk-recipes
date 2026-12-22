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

export interface ConfigKvRow {
  readonly key: string;
  readonly label: string;
  readonly value?: string;
  readonly note?: string;
  readonly pills?: readonly string[];
  readonly mono?: boolean;
  readonly tabular?: boolean;
  readonly wide?: boolean;
}

interface LayoutKvRow {
  readonly row: ConfigKvRow;
  readonly spanFull: boolean;
  readonly col: "left" | "right" | "full";
  readonly lastTwoCol: boolean;
}

/**
 * Container-query responsive key-value definition list for Configuration cards.
 * Collapses to one column whenever the card container narrows below 560px and
 * wraps long identifiers cleanly without silent truncation or orphan borders.
 */
@Component({
  selector: "aqua-config-kv-list",
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <dl class="kv-grid">
      @for (item of layoutRows(); track item.row.key) {
        <div
          class="kv-row"
          [class.kv-row-wide]="item.spanFull"
          [class.kv-row-left]="item.col === 'left'"
          [class.kv-row-right]="item.col === 'right'"
          [class.kv-row-last-2col]="item.lastTwoCol"
        >
          <dt class="kv-label">{{ item.row.label }}</dt>
          @if (item.row.pills; as pills) {
            <dd class="kv-pills">
              @for (pill of pills; track $index) {
                <span class="aqua-pill aqua-mono">{{ pill }}</span>
              }
            </dd>
          } @else {
            <dd
              class="kv-value"
              [class.aqua-mono]="item.row.mono"
              [class.aqua-tabular]="item.row.tabular"
            >
              <span>{{ item.row.value || "—" }}</span>
              @if (item.row.note; as note) {
                <span class="kv-note"> {{ note }}</span>
              }
            </dd>
          }
        </div>
      }
    </dl>
  `,
  styles: `
    :host {
      display: block;
      container-type: inline-size;
      min-width: 0;
    }

    /* The sheet has its own padding over the first row and under the last:
       the margin takes back the padding of those rows. */
    .kv-grid {
      margin: calc(var(--app-space-s) * -1) 0;
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      column-gap: 0;
    }

    .kv-row {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-m);
      padding: var(--app-space-s) 0;
      border-bottom: var(--app-border-width) solid var(--mat-sys-outline-variant);
      min-width: 0;
    }

    .kv-row-left {
      padding-inline-end: var(--app-space-m);
    }

    .kv-row-right {
      padding-inline-start: var(--app-space-m);
    }

    .kv-row-wide {
      grid-column: 1 / -1;
    }

    .kv-row-last-2col {
      border-bottom: 0;
    }

    @container (max-width: 560px) {
      .kv-grid {
        grid-template-columns: minmax(0, 1fr);
      }

      .kv-row {
        padding-inline: 0;
        border-bottom: var(--app-border-width) solid var(--mat-sys-outline-variant);
      }

      .kv-row:last-child {
        border-bottom: 0;
      }
    }

    .kv-label {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .kv-value {
      margin: 0;
      min-width: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
      text-align: right;
      overflow-wrap: anywhere;
    }

    .kv-note {
      color: var(--mat-sys-on-surface-variant);
    }

    /* The negative margin takes out what a badge adds to a line of text, so
       a row of badges is as tall as a row of text and its label sits on the
       same line as the label in the other column. */
    .kv-pills {
      --badge-height: max(24px, 1.5rem);
      margin: calc(
          (var(--mat-sys-body-small-line-height) - var(--badge-height)) / 2
        )
        0;
      display: flex;
      flex-wrap: wrap;
      justify-content: flex-end;
      gap: var(--app-space-xs);
    }

  `,
})
export class ConfigKvListComponent {
  readonly rows = input.required<readonly ConfigKvRow[]>();

  readonly layoutRows = computed<readonly LayoutKvRow[]>(() => {
    const list = this.rows();
    const bands: Array<Array<{ row: ConfigKvRow; wide: boolean }>> = [];
    let current: Array<{ row: ConfigKvRow; wide: boolean }> = [];

    for (const row of list) {
      if (row.wide) {
        if (current.length > 0) {
          bands.push(current);
          current = [];
        }
        bands.push([{ row, wide: true }]);
      } else {
        current.push({ row, wide: false });
        if (current.length === 2) {
          bands.push(current);
          current = [];
        }
      }
    }
    if (current.length > 0) {
      bands.push(current);
    }

    const out: LayoutKvRow[] = [];
    const lastBandIdx = bands.length - 1;
    for (let b = 0; b < bands.length; b++) {
      const band = bands[b];
      if (!band || band.length === 0) continue;
      const isLast = b === lastBandIdx;
      const first = band[0];
      if (!first) continue;
      if (band.length === 1) {
        const spanFull = first.wide || !isLast;
        out.push({
          row: first.row,
          spanFull,
          col: spanFull ? "full" : "left",
          lastTwoCol: isLast,
        });
      } else {
        const second = band[1];
        out.push({
          row: first.row,
          spanFull: false,
          col: "left",
          lastTwoCol: isLast,
        });
        if (second) {
          out.push({
            row: second.row,
            spanFull: false,
            col: "right",
            lastTwoCol: isLast,
          });
        }
      }
    }
    return out;
  });
}
