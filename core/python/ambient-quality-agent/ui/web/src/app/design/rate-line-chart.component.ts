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
  viewChild,
} from "@angular/core";
import { resolveRateAxis, roundTenth } from "../lib/chart-buckets";
import { ChartFrameComponent } from "./chart-frame.component";
import type {
  ChartBucket,
  ChartDeployment,
  ChartLegendItem,
  ReadoutFact,
} from "./chart-types";
import {
  DeployLaneComponent,
  DeployPopoverComponent,
} from "./deploy-lane.component";

/** A bucket of the line chart: its rate from 0 to 1, or null for none. */
export type RateBucket = ChartBucket & {
  readonly rate: number | null;
  readonly deployments?: readonly ChartDeployment[];
};

const PLOT_HEIGHT_PX = 144;

/** Radius of the dot on the last point and on a point without a neighbor. */
const DOT_RADIUS_PX = 4;

interface LineMarks {
  /** One path per run of two or more adjacent buckets with a rate. */
  readonly paths: readonly string[];
  readonly dots: readonly { readonly x: number; readonly y: number }[];
}

const DEPLOY_LEGEND: readonly ChartLegendItem[] = [
  { label: "Pass rate", tone: "first" },
  { label: "Agent deployed", tone: "event" },
];

/**
 * A rate per day as one line: straight segments, a break where a day has no
 * rate, and a dot on the last point. Drawn at the measured size of the plot.
 *
 * When buckets carry agent deployments, renders a dedicated top lane above
 * the 100% gridline with grouped revision labels, ink dots, resting
 * vertical drop-lines (suppressed automatically above 25% marked buckets),
 * and a side-anchored popover for multi-deploy or unlabeled buckets.
 */
@Component({
  selector: "aqua-rate-line-chart",
  imports: [ChartFrameComponent, DeployLaneComponent, DeployPopoverComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-chart-frame
      [buckets]="buckets()"
      [dataKeys]="dataKeys()"
      [chartName]="chartName()"
      [ticks]="axis().ticks"
      [plotHeightPx]="plotHeightPx"
      [restReadout]="restReadout()"
      [tableColumns]="tableColumns()"
      [tableColumnTips]="tableColumnTips()"
      [bucketNoun]="bucketNoun()"
      [openAsTable]="openAsTable()"
      [emptyText]="emptyText()"
      [legend]="legend()"
    >
      @if (hasDeployments()) {
        <aqua-deploy-lane
          aquaChartTopLane
          [buckets]="buckets()"
          [widthPx]="widthPx()"
          [activeKey]="activeKey()"
          [weekly]="bucketNoun() === 'Week'"
          (activated)="activateBucket($event)"
          (selected)="activateBucket($event)"
        />
      }

      @if (marks(); as drawn) {
        <svg
          class="line-layer"
          [attr.width]="widthPx()"
          [attr.height]="plotHeightPx"
          [attr.viewBox]="'0 0 ' + widthPx() + ' ' + plotHeightPx"
        >
          @for (guide of guideLines(); track guide.key) {
            <line
              class="deploy-guide aqua-chart-deploy-guide"
              [class.active]="guide.active"
              [attr.x1]="guide.x"
              y1="0"
              [attr.x2]="guide.x"
              [attr.y2]="plotHeightPx"
            />
          }
          @for (path of drawn.paths; track $index) {
            <path class="line" [attr.d]="path" />
          }
          @for (dot of drawn.dots; track $index) {
            <circle
              class="dot"
              [attr.cx]="dot.x"
              [attr.cy]="dot.y"
              [attr.r]="dotRadiusPx"
            />
          }
        </svg>
      }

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

    /* A dot on the top or the bottom grid line is drawn whole. */
    .line-layer {
      display: block;
      overflow: visible;
    }

    .line {
      fill: none;
      stroke: var(--app-dataviz-3);
      stroke-width: var(--app-space-xxs);
      stroke-linecap: round;
      stroke-linejoin: round;
    }

    .dot {
      fill: var(--app-dataviz-3);
    }

    @media (forced-colors: active) {
      .line-layer {
        forced-color-adjust: none;
      }

      .line {
        stroke: CanvasText;
      }

      .dot {
        fill: CanvasText;
      }
    }
  `,
})
export class RateLineChartComponent {
  readonly buckets = input.required<readonly RateBucket[]>();
  readonly chartName = input.required<string>();
  readonly restReadout = input<readonly ReadoutFact[]>([]);
  readonly tableColumns = input<readonly string[]>([]);
  readonly tableColumnTips = input<Readonly<Record<string, string>>>({});
  readonly bucketNoun = input<"Day" | "Week">("Day");
  readonly openAsTable = input(false);
  readonly emptyText = input("No pass rate yet.");

  readonly plotHeightPx = PLOT_HEIGHT_PX;
  readonly dotRadiusPx = DOT_RADIUS_PX;

  private readonly frame = viewChild.required(ChartFrameComponent);

  readonly dataKeys = computed(
    () =>
      new Set(
        this.buckets()
          .filter((bucket) => hasRate(bucket))
          .map((bucket) => bucket.key),
      ),
  );

  readonly hasDeployments = computed(() =>
    this.buckets().some((bucket) => (bucket.deployments?.length ?? 0) > 0),
  );

  readonly legend = computed<readonly ChartLegendItem[]>(() =>
    this.hasDeployments() ? DEPLOY_LEGEND : [],
  );

  readonly axis = computed(() =>
    resolveRateAxis(
      this.buckets().map((bucket) => (hasRate(bucket) ? bucket.rate : null)),
    ),
  );

  readonly widthPx = computed(() => this.frame().plotWidthPx());

  readonly activeKey = computed(() => this.frame().activeKey());

  private readonly lane = viewChild(DeployLaneComponent);

  readonly guideLines = computed(() => this.lane()?.guideLines() ?? []);

  readonly popover = computed(() => this.lane()?.popover() ?? null);

  readonly marks = computed<LineMarks | null>(() => {
    const width = this.widthPx();
    if (width <= 0) return null;
    const buckets = this.buckets();
    const height = PLOT_HEIGHT_PX;
    const { bottom, top } = this.axis();
    const points = buckets.map((bucket, index) => {
      if (!hasRate(bucket)) return null;
      const rate = Math.min(1, Math.max(0, bucket.rate));
      return {
        // The center of the bucket's column.
        x: roundTenth((width * (index + 0.5)) / buckets.length),
        y: roundTenth(height * (1 - (rate - bottom) / (top - bottom))),
      };
    });

    const runs: Array<Array<{ x: number; y: number }>> = [];
    let open = false;
    for (const point of points) {
      if (!point) {
        open = false;
        continue;
      }
      if (!open) runs.push([]);
      runs.at(-1)?.push(point);
      open = true;
    }

    const paths: string[] = [];
    const dots: Array<{ x: number; y: number }> = [];
    runs.forEach((run, runIndex) => {
      if (run.length > 1) {
        paths.push(
          run
            .map((p, index) => `${index === 0 ? "M" : "L"}${p.x} ${p.y}`)
            .join(""),
        );
      }
      // A point without a neighbor is a dot; so is the last point. A day
      // that is both gets one dot.
      const last = run.at(-1);
      if (last && (run.length === 1 || runIndex === runs.length - 1)) {
        dots.push(last);
      }
    });
    return { paths, dots };
  });

  activateBucket(key: string): void {
    this.frame().setActiveKey(key);
  }
}

/** A rate that is not a finite number is no rate. */
function hasRate(bucket: RateBucket): bucket is RateBucket & { rate: number } {
  return bucket.rate !== null && Number.isFinite(bucket.rate);
}
