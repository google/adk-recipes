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
  output,
  viewChild,
} from "@angular/core";
import type { ChartTick } from "../lib/chart-buckets";
import { ChartFrameComponent } from "./chart-frame.component";
import {
  CHART_MARK_CLASS,
  type ChartBucket,
  type ChartDeployment,
  type ChartLegendItem,
  type ChartTone,
  type ReadoutFact,
} from "./chart-types";
import {
  DeployLaneComponent,
  DeployPopoverComponent,
} from "./deploy-lane.component";

/**
 * A bucket of the bar chart: `value` is the first part, null when the bucket
 * has no data; `failed` is the second part, drawn above the first.
 */
export type BarBucket = ChartBucket & {
  readonly value: number | null;
  readonly failed?: number;
  /** Agent deployments of the day, oldest first: a dot above the plot. */
  readonly deployments?: readonly ChartDeployment[];
};

/** Smallest width of a day: an 8px bar and 4px to the next. */
const MIN_PITCH_PX = 12;

/** Smallest height of a part that is above zero, so it stays visible. */
const MIN_PART_PX = 4;

/** Gap between the two parts of a bar; the stylesheet draws the same gap. */
const PART_GAP_PX = 2;

interface BarModel {
  readonly key: string;
  readonly valuePx: number;
  readonly failedPx: number;
}

/**
 * One 8px bar per day with a flat baseline, in up to two parts: the first
 * series, in its tone, and, above it, the failed part. Days that carry agent
 * deployments get the lane of dots and labels above the plot that the line
 * chart has. When the days do not fit at 12px
 * each, the newest days that fit are drawn and a note says how many.
 */
@Component({
  selector: "aqua-bars-per-day-chart",
  imports: [ChartFrameComponent, DeployLaneComponent, DeployPopoverComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-chart-frame
      [buckets]="buckets()"
      [dataKeys]="dataKeys()"
      [chartName]="chartName()"
      [ticks]="ticks()"
      [plotHeightPx]="plotHeightPx()"
      [restReadout]="restReadout()"
      [tableColumns]="tableColumns()"
      [tableColumnTips]="tableColumnTips()"
      [bucketNoun]="bucketNoun()"
      [openAsTable]="openAsTable()"
      [emptyText]="emptyText()"
      [selectable]="selectable()"
      [selectedKey]="selectedKey()"
      [legend]="legend()"
      [minPitchPx]="minPitchPx"
      (bucketSelected)="bucketSelected.emit($event)"
    >
      @if (hasDeployments()) {
        <aqua-deploy-lane
          aquaChartTopLane
          [buckets]="laneBuckets()"
          [widthPx]="widthPx()"
          [activeKey]="activeKey()"
          [weekly]="bucketNoun() === 'Week'"
          (activated)="activateBucket($event)"
          (selected)="selectBucket($event)"
        />
      }
      @if (hasDeployments()) {
        <!-- Behind the bars: a line through a bar would cut it in two. -->
        <svg
          class="guide-layer"
          [attr.width]="widthPx()"
          [attr.height]="plotHeightPx()"
          [attr.viewBox]="'0 0 ' + widthPx() + ' ' + plotHeightPx()"
        >
          @for (guide of guideLines(); track guide.key) {
            <line
              class="deploy-guide aqua-chart-deploy-guide"
              [class.active]="guide.active"
              [attr.x1]="guide.x"
              y1="0"
              [attr.x2]="guide.x"
              [attr.y2]="plotHeightPx()"
            />
          }
        </svg>
      }
      <div class="bars" [style.--bucket-count]="bars().length">
        @for (bar of bars(); track bar.key) {
          <span class="bar-col">
            @if (bar.failedPx > 0) {
              <span
                class="bar aqua-chart-mark-failed"
                [style.height.px]="bar.failedPx"
              ></span>
            }
            @if (bar.valuePx > 0) {
              <span
                class="bar"
                [class]="markClass[tone()]"
                [class.under-part]="bar.failedPx > 0"
                [style.height.px]="bar.valuePx"
              ></span>
            }
          </span>
        }
      </div>
      @if (popover(); as pop) {
        <aqua-deploy-popover aquaChartOverlay [popover]="pop" />
      }
    </aqua-chart-frame>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .bars {
      position: relative;
      display: grid;
      grid-template-columns: repeat(var(--bucket-count), minmax(0, 1fr));
      height: 100%;
    }

    .guide-layer {
      position: absolute;
      inset: 0;
      display: block;
    }

    .bar-col {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-xxs);
      min-width: 0;
    }

    /* A pill top and a flat baseline. */
    .bar {
      flex-shrink: 0;
      width: var(--app-space-s);
      border-radius: var(--mat-sys-corner-full) var(--mat-sys-corner-full) 0 0;
    }

    /* The part under another part is flat on both ends. */
    .bar.under-part {
      border-radius: 0;
    }
  `,
})
export class BarsPerDayChartComponent {
  readonly buckets = input.required<readonly BarBucket[]>();
  readonly chartName = input.required<string>();
  /** The four ticks, from 0 to the top of the axis. */
  readonly ticks = input.required<readonly ChartTick[]>();
  /** The tone of the first part of a bar: `positive` when the bars count
   *  what finished or passed, as the legend entry of that part says. */
  readonly tone = input<Exclude<ChartTone, "failed" | "event">>("first");
  /** Drawn only with two entries: one series needs no legend. */
  readonly legend = input<readonly ChartLegendItem[]>([]);
  readonly restReadout = input<readonly ReadoutFact[]>([]);
  readonly tableColumns = input<readonly string[]>([]);
  readonly tableColumnTips = input<Readonly<Record<string, string>>>({});
  readonly bucketNoun = input<"Day" | "Week">("Day");
  readonly openAsTable = input(false);
  readonly emptyText = input("No daily data yet.");
  readonly selectable = input(false);
  readonly selectedKey = input<string | null>(null);
  readonly plotHeightPx = input(112);

  readonly bucketSelected = output<string>();

  readonly minPitchPx = MIN_PITCH_PX;
  readonly markClass = CHART_MARK_CLASS;

  private readonly frame = viewChild.required(ChartFrameComponent);

  readonly dataKeys = computed(
    () =>
      new Set(
        this.buckets()
          .filter((bucket) => hasValue(bucket))
          .map((bucket) => bucket.key),
      ),
  );

  /** The days the plot draws, each with its deployments. */
  readonly laneBuckets = computed(() => {
    const byKey = new Map(this.buckets().map((bucket) => [bucket.key, bucket]));
    return this.frame()
      .visibleBuckets()
      .map(({ key }) => ({ key, deployments: byKey.get(key)?.deployments }));
  });

  readonly hasDeployments = computed(() =>
    this.laneBuckets().some((bucket) => (bucket.deployments?.length ?? 0) > 0),
  );

  readonly widthPx = computed(() => this.frame().plotWidthPx());

  readonly activeKey = computed(() => this.frame().activeKey());

  private readonly lane = viewChild(DeployLaneComponent);

  readonly guideLines = computed(() => this.lane()?.guideLines() ?? []);

  readonly popover = computed(() => this.lane()?.popover() ?? null);

  readonly bars = computed<readonly BarModel[]>(() => {
    const byKey = new Map(this.buckets().map((bucket) => [bucket.key, bucket]));
    const height = this.plotHeightPx();
    const top = this.ticks().at(-1)?.value ?? 0;
    const scale = (value: number): number =>
      top > 0 ? Math.round((Math.min(value, top) / top) * height) : 0;

    return this.frame()
      .visibleBuckets()
      .map(({ key }) => {
        const bucket = byKey.get(key);
        if (!bucket || !hasValue(bucket)) {
          return { key, valuePx: 0, failedPx: 0 };
        }
        const value = Math.max(0, bucket.value);
        const failed = Number.isFinite(bucket.failed)
          ? Math.max(0, bucket.failed ?? 0)
          : 0;
        if (failed === 0) {
          const valuePx = value > 0 ? Math.max(MIN_PART_PX, scale(value)) : 0;
          return { key, valuePx, failedPx: 0 };
        }
        if (value === 0) {
          return {
            key,
            valuePx: 0,
            failedPx: Math.max(MIN_PART_PX, scale(failed)),
          };
        }
        // The two parts and their gap never stand above the plot: the
        // failed part keeps its height and the first part gives way.
        const failedPx = Math.min(
          height - PART_GAP_PX - MIN_PART_PX,
          Math.max(MIN_PART_PX, scale(failed)),
        );
        const valuePx = Math.min(
          height - PART_GAP_PX - failedPx,
          Math.max(MIN_PART_PX, scale(value)),
        );
        return { key, valuePx, failedPx };
      });
  });

  activateBucket(key: string): void {
    this.frame().setActiveKey(key);
  }

  selectBucket(key: string): void {
    this.frame().setActiveKey(key);
    if (this.selectable()) this.bucketSelected.emit(key);
  }
}

/** A value that is not a finite number is no data. */
function hasValue(bucket: BarBucket): bucket is BarBucket & { value: number } {
  return bucket.value !== null && Number.isFinite(bucket.value);
}
