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
  type ElementRef,
  effect,
  input,
  output,
  signal,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import type { ChartTick } from "../lib/chart-buckets";
import { isLabelled } from "../lib/day-buckets";
import { formatUtcDay } from "../lib/formatters";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../lib/table-sort";
import {
  CHART_MARK_CLASS,
  type ChartBucket,
  type ChartLegendItem,
  type ReadoutFact,
} from "./chart-types";
import { DatatipDirective, type DatatipModel } from "./datatip.directive";
import { ScrollRegionComponent } from "./scroll-region.component";

/** Width a label of the x axis needs, month included ("Nov 22"). */
const X_LABEL_SLOT_PX = 40;

/** Most labels the x axis shows, however wide the plot is. */
const MAX_X_LABELS = 10;

interface FrameColumn {
  readonly bucket: ChartBucket;
  readonly id: string;
  readonly ariaLabel: string;
  /** The x-axis label, or an empty string for a column without one. */
  readonly axisLabel: string;
}

let nextChartId = 0;

/** The table view starts in the order of time: its first column. */
const DEFAULT_TABLE_SORT: TableSort<string> = {
  active: "column0",
  direction: "asc",
};

/** What a cell without a value prints. */
const ABSENT_CELL = "—";

/** Returns the first number a cell prints, or null for a cell without one. */
function readCellNumber(text: string): number | null {
  const match = text.replace(/,/g, "").match(/-?\d+(?:\.\d+)?/);
  return match ? Number(match[0]) : null;
}

/** Compares two cells of the table view: by their numbers, and by their
 *  words where neither prints a number. */
function compareCells(a: string, b: string, dir: 1 | -1): number {
  const aNumber = readCellNumber(a);
  const bNumber = readCellNumber(b);
  return aNumber === null && bNumber === null
    ? compareText(a === ABSENT_CELL ? "" : a, b === ABSENT_CELL ? "" : b, dir)
    : compareNullableNumber(aNumber, bNumber, dir);
}

/**
 * The frame the per-day charts share: a readout line that follows the pointer
 * and the keyboard, four ticks with hairline grid lines, one column per
 * bucket, a legend, and a table view of the same data behind a toggle. The
 * plot is one keyboard stop; the arrow keys move between buckets.
 *
 * The chart projects its marks into the plot and reads `plotWidthPx` and
 * `visibleBuckets` to place them.
 */
@Component({
  selector: "aqua-chart-frame",
  imports: [
    DatatipDirective,
    MatButtonModule,
    MatIconModule,
    MatSortModule,
    MatTableModule,
    MatTooltipModule,
    ScrollRegionComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (buckets().length === 0 || dataKeys().size === 0) {
      <p class="aqua-empty-line">{{ emptyText() }}</p>
    } @else {
      <div class="aqua-chart-head">
        <p
          class="aqua-chart-readout aqua-tabular"
          [class.aqua-chart-readout--with-badge]="hasBadges()"
        >
          @if (activeBucket(); as bucket) {
            <span>{{ describeBucket(bucket) }}</span>
            @if (bucket.badge; as badge) {
              <span class="aqua-chart-readout-badge">
                <span
                  class="aqua-chart-readout-badge-dot"
                  aria-hidden="true"
                ></span>
                <span>{{ badge.label }}</span>
                @if (badge.detail) {
                  <span class="aqua-chart-fact-label">· {{ badge.detail }}</span>
                }
              </span>
            }
          } @else {
            @for (fact of restReadout(); track $index) {
              <span>
                <span class="aqua-chart-fact-label">{{ fact.label }}</span>
                {{ fact.value }}
              </span>
            }
          }
        </p>
        <button
          type="button"
          mat-icon-button
          class="aqua-chart-toggle"
          [matTooltip]="showTable() ? 'View as chart' : 'View as table'"
          [attr.aria-label]="toggleLabel()"
          [attr.aria-pressed]="showTable()"
          (click)="toggleView()"
        >
          <mat-icon
            [svgIcon]="showTable() ? 'bar_chart' : 'table_chart'"
            aria-hidden="true"
          />
        </button>
      </div>

      @if (showTable()) {
        <aqua-scroll-region
          class="aqua-chart-table-scroll"
          [label]="chartName() + ' as a table'"
        >
          <table
            mat-table
            matSort
            [dataSource]="sortedTableRows()"
            class="aqua-chart-table aqua-tabular"
            [matSortActive]="tableSort().active"
            [matSortDirection]="tableSort().direction"
            matSortDisableClear
            (matSortChange)="onTableSortChange($event)"
            [attr.aria-label]="chartName()"
          >
            @for (column of tableColumnIds(); track column; let index = $index) {
              <ng-container [matColumnDef]="column">
                <th
                  mat-header-cell
                  *matHeaderCellDef
                  [mat-sort-header]="column"
                  [start]="index === 0 ? 'asc' : 'desc'"
                  [arrowPosition]="index === 0 ? 'after' : 'before'"
                  [sortActionDescription]="
                    'Sort by ' + tableHeaders()[index].toLowerCase()
                  "
                  [class.num-col]="index > 0"
                  [aquaDatatip]="headerTips()[index]"
                  [aquaDatatipAnchor]="head"
                  [aquaDatatipAlign]="index > 0 ? 'end' : 'start'"
                >
                  <span
                    #head
                    [class.aqua-tip-trigger]="headerTips()[index] !== null"
                    >{{ tableHeaders()[index] }}</span
                  >
                </th>
                <td mat-cell *matCellDef="let row">{{ row[index] }}</td>
              </ng-container>
            }
            <tr
              mat-header-row
              *matHeaderRowDef="tableColumnIds()"
              class="aqua-chart-table-head"
            ></tr>
            <tr mat-row *matRowDef="let row; columns: tableColumnIds()"></tr>
          </table>
        </aqua-scroll-region>
      } @else {
        <div class="plot-row" (pointerleave)="clearActive()">
          <ng-content select="[aquaChartTopLane]" />
          <div
            class="y-axis aqua-tabular"
            aria-hidden="true"
            [style.height.px]="plotHeightPx()"
          >
            @for (tick of ticksFromTop(); track tick.value) {
              <span class="tick">{{ tick.label }}</span>
            }
          </div>
          <div
            #plot
            class="plot"
            [class.selectable]="selectable()"
            tabindex="0"
            role="listbox"
            aria-orientation="horizontal"
            [attr.aria-label]="chartName()"
            [attr.aria-activedescendant]="activeColumn()?.id ?? null"
            [style.height.px]="plotHeightPx()"
            [style.--bucket-count]="columns().length"
            (keydown)="onKeydown($event)"
            (focus)="onFocus()"
            (focusout)="clearActive()"
            (pointermove)="onPointerMove($event)"
            (pointerleave)="clearActive()"
            (click)="onClick($event)"
          >
            <div class="grid-lines" aria-hidden="true">
              @for (tick of ticksFromTop(); track tick.value) {
                <span class="grid-line"></span>
              }
            </div>
            <div class="marks" aria-hidden="true">
              <ng-content />
            </div>
            <ng-content select="[aquaChartOverlay]" />
            @for (column of columns(); track column.bucket.key) {
              <div
                class="col"
                role="option"
                [id]="column.id"
                [class.active]="column.bucket.key === activeBucket()?.key"
                [class.selected]="
                  selectable() && column.bucket.key === selectedKey()
                "
                [attr.aria-label]="column.ariaLabel"
                [attr.aria-selected]="
                  selectable() ? column.bucket.key === selectedKey() : null
                "
              ></div>
            }
          </div>
          <div
            class="x-axis aqua-tabular"
            aria-hidden="true"
            [style.--bucket-count]="columns().length"
          >
            @for (column of columns(); track column.bucket.key) {
              <span class="x-label">{{ column.axisLabel }}</span>
            }
          </div>
        </div>

        @if (legend().length > 1 || hiddenBucketCount() > 0) {
          <div class="aqua-chart-legend-row">
            @if (legend().length > 1) {
              <div class="aqua-chart-legend" aria-hidden="true">
                @for (item of legend(); track item.label) {
                  <span class="aqua-chart-legend-item">
                    @if (item.tone; as tone) {
                      <span
                        class="aqua-chart-swatch"
                        [class]="markClass[tone]"
                      ></span>
                    }
                    {{ item.label }}
                  </span>
                }
              </div>
            }
            @if (hiddenBucketCount() > 0) {
              <span class="aqua-tabular">{{ slicedNote() }}</span>
            }
          </div>
        }
      }
    }
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .plot-row {
      display: grid;
      grid-template-columns: max-content minmax(0, 1fr);
      column-gap: var(--app-space-s);
      /* The focus ring of the plot (3px, 2px away) stays clear of the labels
         under it. */
      row-gap: var(--app-space-s);
      /* Room for the upper half of the top tick label. */
      padding-top: var(--app-space-s);
    }

    .y-axis,
    .grid-lines {
      display: flex;
      flex-direction: column;
      justify-content: space-between;
    }

    .y-axis,
    .x-axis {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* A label has no height of its own, so its text centers on its line. */
    .tick {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      height: 0;
      white-space: nowrap;
    }

    .plot {
      position: relative;
      display: grid;
      grid-template-columns: repeat(var(--bucket-count), minmax(0, 1fr));
      min-width: 0;
    }

    .grid-lines,
    .marks {
      position: absolute;
      inset: 0;
      pointer-events: none;
    }

    .grid-line {
      display: block;
      height: var(--app-border-width);
      background-color: var(--mat-sys-outline-variant);
    }

    .col {
      transition: background-color var(--app-duration-fast)
        var(--app-easing-standard);
    }

    .col.active {
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--app-state-hover);
    }

    /* The selected day keeps its fill, also under the pointer. */
    .col.selected {
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-primary-container);
    }

    .selectable .col {
      cursor: pointer;
    }

    .x-axis {
      grid-column: 2;
      display: grid;
      grid-template-columns: repeat(var(--bucket-count), minmax(0, 1fr));
    }

    /* A label is centered under its column and may be wider than it. */
    .x-label {
      display: flex;
      justify-content: center;
      min-width: 0;
      white-space: nowrap;
    }

    @media (forced-colors: active) {
      .col.active {
        outline: 2px solid Highlight;
        outline-offset: -2px;
      }
    }
  `,
})
export class ChartFrameComponent {
  readonly buckets = input.required<readonly ChartBucket[]>();
  /** Keys of the buckets that have a value. Without one the frame shows its
   *  empty state. */
  readonly dataKeys = input.required<ReadonlySet<string>>();
  readonly chartName = input.required<string>();
  /** The four ticks, from the bottom of the axis to its top. */
  readonly ticks = input.required<readonly ChartTick[]>();
  readonly plotHeightPx = input.required<number>();
  readonly restReadout = input<readonly ReadoutFact[]>([]);
  readonly tableColumns = input<readonly string[]>([]);
  /** What each column of the table view holds, by its header: the text of
   *  the hover card of that header. */
  readonly tableColumnTips = input<Readonly<Record<string, string>>>({});
  /** What a bucket is: the header of the first table column. */
  readonly bucketNoun = input<"Day" | "Week">("Day");
  readonly openAsTable = input(false);
  /** The sentence the frame shows in place of a chart without data. */
  readonly emptyText = input("No data yet.");
  readonly selectable = input(false);
  readonly selectedKey = input<string | null>(null);
  readonly legend = input<readonly ChartLegendItem[]>([]);
  readonly markClass = CHART_MARK_CLASS;
  /** Smallest width of a column. When the buckets do not fit, the newest
   *  that fit are drawn. Null draws every bucket at any width. */
  readonly minPitchPx = input<number | null>(null);

  readonly bucketSelected = output<string>();

  private readonly chartId = nextChartId++;
  private readonly plot = viewChild<ElementRef<HTMLElement>>("plot");
  private readonly tableChosen = signal<boolean | null>(null);

  /** Measured width of the plot; 0 until it is laid out. */
  readonly plotWidthPx = signal(0);
  readonly activeKey = signal<string | null>(null);

  readonly showTable = computed(() => this.tableChosen() ?? this.openAsTable());

  /** The buckets the plot draws: all of them, or the newest that fit. */
  readonly visibleBuckets = computed<readonly ChartBucket[]>(() => {
    const all = this.buckets();
    const pitch = this.minPitchPx();
    const width = this.plotWidthPx();
    if (pitch === null || width <= 0 || width / all.length >= pitch) {
      return all;
    }
    return all.slice(-Math.max(1, Math.floor(width / pitch)));
  });

  readonly hiddenBucketCount = computed(
    () => this.buckets().length - this.visibleBuckets().length,
  );

  readonly slicedNote = computed(() => {
    const unit = this.bucketNoun() === "Week" ? "weeks" : "days";
    return `Last ${this.visibleBuckets().length} ${unit} shown`;
  });

  readonly columns = computed<readonly FrameColumn[]>(() => {
    const visible = this.visibleBuckets();
    const width = this.plotWidthPx();
    const maxLabels =
      width > 0
        ? Math.min(
            MAX_X_LABELS,
            Math.max(1, Math.floor(width / X_LABEL_SLOT_PX)),
          )
        : MAX_X_LABELS;
    let labeledMonth: string | null = null;
    return visible.map((bucket, index) => {
      let axisLabel = "";
      if (isLabelled(index, visible.length, maxLabels)) {
        // The month stands on the first label and where it changes.
        const month = bucket.key.slice(0, 7);
        axisLabel =
          month === labeledMonth
            ? String(Number(bucket.key.slice(8, 10)))
            : formatUtcDay(bucket.key);
        labeledMonth = month;
      }
      const baseAria = this.describeBucket(bucket, ": ");
      return {
        bucket,
        id: `aqua-chart-${this.chartId}-option-${index}`,
        ariaLabel: bucket.ariaDetail
          ? `${baseAria} · ${bucket.ariaDetail}`
          : baseAria,
        axisLabel,
      };
    });
  });

  readonly activeColumn = computed(
    () =>
      this.columns().find((column) => column.bucket.key === this.activeKey()) ??
      null,
  );

  readonly activeBucket = computed(() => this.activeColumn()?.bucket ?? null);

  readonly ticksFromTop = computed(() => [...this.ticks()].reverse());

  readonly toggleLabel = computed(() => {
    return `View as ${this.showTable() ? "chart" : "table"}: ${this.chartName()}`;
  });

  readonly tableHeaders = computed(() => [
    this.bucketNoun(),
    ...this.tableColumns(),
  ]);

  /** The hover card of each header; null for a column without a text. */
  readonly headerTips = computed<readonly (DatatipModel | null)[]>(() => {
    const tips = this.tableColumnTips();
    const bucket =
      this.bucketNoun() === "Week"
        ? "A UTC week of the period."
        : "A UTC day of the period.";
    return this.tableHeaders().map((header, index) => {
      const summary = index === 0 ? bucket : tips[header];
      return summary ? { title: header, summary } : null;
    });
  });

  readonly tableColumnIds = computed(() =>
    this.tableHeaders().map((_, index) => `column${index}`),
  );

  /** True when a bucket has a pill in the readout (a deployment): the
   *  readout then keeps the line of the pill, so the plot does not move
   *  when such a bucket becomes active. */
  readonly hasBadges = computed(() =>
    this.buckets().some((bucket) => Boolean(bucket.badge)),
  );

  /** One row per bucket that has a value or a deployment, also for the
   *  buckets a narrow plot leaves out. Another bucket has no row: the
   *  readout at rest says what the period holds. */
  readonly tableRows = computed(() => {
    const dataKeys = this.dataKeys();
    return this.buckets()
      .filter((bucket) => dataKeys.has(bucket.key) || bucket.hasMarker === true)
      .map((bucket) => [bucket.label, ...bucket.cells]);
  });

  /** The column the table view is sorted by: the days in the order of time
   *  until the reader chooses a column. */
  readonly tableSort = signal<TableSort<string>>(DEFAULT_TABLE_SORT);

  /** The rows in the order of the sorted column. The first column sorts by
   *  time; another column sorts by the number its cells print. */
  readonly sortedTableRows = computed(() => {
    const rows = this.tableRows();
    const sort = this.tableSort();
    const index = this.tableColumnIds().indexOf(sort.active);
    if (index <= 0) {
      return sort.direction === "asc" ? rows : [...rows].reverse();
    }
    return sortRowsStable(rows, sort.direction, (a, b, dir) =>
      compareCells(a[index] ?? "", b[index] ?? "", dir),
    );
  });

  onTableSortChange(sort: Sort): void {
    this.tableSort.set(
      sort.direction
        ? { active: sort.active, direction: sort.direction }
        : DEFAULT_TABLE_SORT,
    );
  }

  constructor() {
    effect((onCleanup) => {
      const plot = this.plot()?.nativeElement;
      if (!plot || typeof ResizeObserver === "undefined") return;
      const observer = new ResizeObserver((entries) => {
        this.plotWidthPx.set(entries[0]?.contentRect.width ?? 0);
      });
      observer.observe(plot);
      onCleanup(() => observer.disconnect());
    });
  }

  describeBucket(bucket: ChartBucket, separator = " · "): string {
    return bucket.description
      ? `${bucket.label}${separator}${bucket.description}`
      : bucket.label;
  }

  toggleView(): void {
    this.tableChosen.set(!this.showTable());
  }

  setActiveKey(key: string | null): void {
    this.activeKey.set(key);
  }

  clearActive(): void {
    this.activeKey.set(null);
  }

  /** Keyboard focus starts on the newest bucket that has a value. */
  onFocus(): void {
    if (this.activeBucket()) return;
    const dataKeys = this.dataKeys();
    const visible = this.visibleBuckets();
    const newest =
      [...visible].reverse().find((bucket) => dataKeys.has(bucket.key)) ??
      visible.at(-1);
    this.activeKey.set(newest?.key ?? null);
  }

  onKeydown(event: KeyboardEvent): void {
    const visible = this.visibleBuckets();
    const index = visible.findIndex(
      (bucket) => bucket.key === this.activeKey(),
    );
    const last = visible.length - 1;
    let target: number | null;
    switch (event.key) {
      case "ArrowRight":
        target = index < 0 ? last : Math.min(last, index + 1);
        break;
      case "ArrowLeft":
        target = index < 0 ? last : Math.max(0, index - 1);
        break;
      case "Home":
        target = 0;
        break;
      case "End":
        target = last;
        break;
      case "Escape":
        target = null;
        break;
      case "Enter":
      case " ": {
        event.preventDefault();
        const bucket = visible[index];
        if (bucket) this.select(bucket);
        return;
      }
      default:
        return;
    }
    event.preventDefault();
    this.activeKey.set(target === null ? null : (visible[target]?.key ?? null));
  }

  onPointerMove(event: Event): void {
    this.activeKey.set(this.findBucket(event)?.key ?? null);
  }

  /**
   * A tap has no pointer over the plot before it: the touch ends, the plot
   * takes focus, and only then the click arrives. The clicked bucket becomes
   * the active one, so the readout names the day that was tapped.
   */
  onClick(event: Event): void {
    const bucket = this.findBucket(event);
    if (!bucket) return;
    this.activeKey.set(bucket.key);
    this.select(bucket);
  }

  /** The bucket of the column an event of the plot happened on. */
  private findBucket(event: Event): ChartBucket | null {
    const target = event.target instanceof Element ? event.target : null;
    const id = target?.closest('[role="option"]')?.id;
    return this.columns().find((column) => column.id === id)?.bucket ?? null;
  }

  private select(bucket: ChartBucket): void {
    if (this.selectable()) this.bucketSelected.emit(bucket.key);
  }
}
