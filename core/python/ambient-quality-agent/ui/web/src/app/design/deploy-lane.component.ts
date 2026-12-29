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
  afterRenderEffect,
  ChangeDetectionStrategy,
  Component,
  computed,
  ElementRef,
  inject,
  input,
  output,
  signal,
} from "@angular/core";
import { roundTenth } from "../lib/chart-buckets";
import {
  buildDeploymentTopLane,
  formatDeploymentTimeUtc,
  formatRevisionFull,
} from "../lib/deployment-markers";
import type { ChartDeployment } from "./chart-types";

/** A column of a plot as the lane reads it: its key and its deployments. */
export interface DeployLaneBucket {
  readonly key: string;
  readonly deployments?: readonly ChartDeployment[];
}

/** One vertical line from a deployment dot down through the plot. */
export interface DeployGuideLine {
  readonly key: string;
  readonly x: number;
  readonly active: boolean;
}

interface DeployTopDot {
  readonly key: string;
  readonly leftPx: number;
  readonly widthPx: number;
  readonly active: boolean;
}

/** The deployments of the active column, for the card beside it. */
export interface DeployPopover {
  /** The center of the active column, in pixels inside the plot. */
  readonly anchorPx: number;
  /** The width of the plot: the card stays inside it. */
  readonly plotWidthPx: number;
  /** The newest deployments, newest first; at most `MAX_POPOVER_ROWS`. */
  readonly rows: readonly {
    readonly revision: string;
    readonly time: string;
  }[];
  /** How many earlier deployments of the column the rows leave out. */
  readonly earlier: number;
}

/** The most lines of the card: more would leave the lowest plot. */
const MAX_POPOVER_ROWS = 4;

/** The distance in pixels between the card and the line of its column. */
const POPOVER_GAP_PX = 8;

/**
 * The lane of agent deployments above the plot of a chart per day or per
 * week: one dot above each column with a deployment, grouped revision
 * labels, and a bar that joins the dots of one group. The chart places it in
 * the top lane of its frame, draws `guideLines` behind its own marks, and
 * shows `popover` in the overlay of its plot, so a deployment looks the same
 * above a line and above bars.
 */
@Component({
  selector: "aqua-deploy-lane",
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    class: "deploy-top-lane aqua-tabular",
    "[class.with-ids]": "layout().hasInlineLabels",
    "aria-hidden": "true",
  },
  template: `
    @for (cluster of layout().clusters; track cluster.indices[0]) {
      @if (cluster.hasBar) {
        <span
          class="span-bar"
          [style.left.px]="cluster.leftX"
          [style.width.px]="cluster.rightX - cluster.leftX"
        ></span>
      }
      @if (cluster.label) {
        <span
          class="span-label"
          [class.active]="isClusterActive(cluster.indices)"
          [style.left.px]="cluster.labelX"
        >
          {{ cluster.label }}
        </span>
      }
    }
    @for (dot of topDots(); track dot.key) {
      <!-- For the pointer only: the plot under the lane has the keyboard,
           and the whole lane is hidden from assistive technology. -->
      <div
        class="top-dot-hit"
        aria-hidden="true"
        [class.active]="dot.active"
        [style.left.px]="dot.leftPx"
        [style.width.px]="dot.widthPx"
        (pointerenter)="activated.emit(dot.key)"
        (click)="selected.emit(dot.key)"
      >
        <span class="deploy-dot"></span>
      </div>
    }
  `,
  styles: `
    /* Dedicated top lane strictly above the top gridline. */
    :host {
      display: block;
      grid-column: 2;
      position: relative;
      height: var(--app-space-l);
    }

    :host(.with-ids) {
      height: var(--app-space-xxxl);
    }

    .top-dot-hit {
      position: absolute;
      top: 0;
      bottom: 0;
      display: flex;
      align-items: flex-end;
      justify-content: center;
      padding-bottom: var(--app-space-xxs);
    }

    .deploy-dot {
      width: calc(var(--app-space-s) - var(--app-space-xxs));
      height: calc(var(--app-space-s) - var(--app-space-xxs));
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-on-surface);
      flex-shrink: 0;
    }

    .top-dot-hit.active .deploy-dot {
      transform: scale(1.33);
    }

    /* The dot grows in one step for a reader who asked for less motion. */
    @media (prefers-reduced-motion: no-preference) {
      .deploy-dot {
        transition: transform var(--app-duration-fast)
          var(--app-easing-standard);
      }
    }

    .span-bar {
      position: absolute;
      bottom: calc(var(--app-space-xs) + var(--app-border-width));
      height: var(--app-border-width);
      background-color: var(--mat-sys-on-surface-variant);
      pointer-events: none;
    }

    .span-label {
      position: absolute;
      bottom: calc(var(--app-space-s) + var(--app-space-xxs));
      transform: translateX(-50%);
      font-size: var(--mat-sys-label-small-size);
      line-height: var(--mat-sys-label-small-line-height);
      font-weight: var(--mat-sys-title-medium-weight);
      color: var(--mat-sys-on-surface-variant);
      white-space: nowrap;
      pointer-events: none;
      user-select: none;
      transition: color var(--app-duration-fast) var(--app-easing-standard);
    }

    .span-label.active {
      color: var(--mat-sys-on-surface);
    }

    @media (forced-colors: active) {
      .deploy-dot,
      .span-bar {
        forced-color-adjust: none;
        background-color: Highlight;
      }
    }
  `,
})
export class DeployLaneComponent {
  // The chart reads the lines and the card of the lane while it draws its
  // own plot, before the lane has its inputs: each input has a value from
  // the start, and a lane without a width draws nothing.
  /** The columns the plot draws, in their order. */
  readonly buckets = input<readonly DeployLaneBucket[]>([]);
  /** The measured width of the plot. */
  readonly widthPx = input(0);
  /** The column under the pointer or the keyboard focus. */
  readonly activeKey = input<string | null>(null);
  /** True when a column is a week: a time is then printed with its day. */
  readonly weekly = input(false);

  readonly activated = output<string>();
  readonly selected = output<string>();

  readonly layout = computed(() =>
    buildDeploymentTopLane(this.buckets(), this.widthPx(), this.weekly()),
  );

  readonly topDots = computed<readonly DeployTopDot[]>(() => {
    const width = this.widthPx();
    const buckets = this.buckets();
    if (width <= 0 || buckets.length === 0) return [];
    const colW = width / buckets.length;
    const active = this.activeKey();
    return this.layout().deployedIndices.map((idx) => {
      const bucket = buckets[idx];
      return {
        key: bucket.key,
        leftPx: roundTenth(idx * colW),
        widthPx: roundTenth(colW),
        active: bucket.key === active,
      };
    });
  });

  /** The lines at rest, and the line of the active column in a dense lane. */
  readonly guideLines = computed<readonly DeployGuideLine[]>(() => {
    const width = this.widthPx();
    const buckets = this.buckets();
    if (width <= 0 || buckets.length === 0) return [];
    const lane = this.layout();
    const active = this.activeKey();
    const colW = width / buckets.length;
    const lines: DeployGuideLine[] = [];
    for (const idx of lane.deployedIndices) {
      const bucket = buckets[idx];
      const isActive = bucket.key === active;
      if (!lane.showRestingLines && !isActive) continue;
      lines.push({
        key: bucket.key,
        x: roundTenth((idx + 0.5) * colW),
        active: isActive,
      });
    }
    return lines;
  });

  /** The card of the active column: only for several deployments, or for a
   *  column whose label is not printed in the lane. */
  readonly popover = computed<DeployPopover | null>(() => {
    const width = this.widthPx();
    const active = this.activeKey();
    const buckets = this.buckets();
    if (width <= 0 || !active || buckets.length === 0) return null;
    const idx = buckets.findIndex((bucket) => bucket.key === active);
    if (idx < 0) return null;
    const deps = buckets[idx].deployments ?? [];
    if (deps.length === 0) return null;
    const cluster = this.layout().clusters.find((c) => c.indices.includes(idx));
    const needsPopover =
      deps.length > 1 ||
      (cluster !== undefined && (cluster.indices.length > 1 || !cluster.label));
    if (!needsPopover) return null;
    const colW = width / buckets.length;
    const newestFirst = [...deps].reverse();
    // With more deployments than lines, the last line counts the others.
    const shown =
      newestFirst.length > MAX_POPOVER_ROWS
        ? newestFirst.slice(0, MAX_POPOVER_ROWS - 1)
        : newestFirst;
    return {
      anchorPx: roundTenth((idx + 0.5) * colW),
      plotWidthPx: width,
      rows: shown.map((d) => ({
        revision: formatRevisionFull(d.revision),
        time: formatDeploymentTimeUtc(d.deployed_at, this.weekly()),
      })),
      earlier: newestFirst.length - shown.length,
    };
  });

  isClusterActive(indices: readonly number[]): boolean {
    const active = this.activeKey();
    if (!active) return false;
    const buckets = this.buckets();
    return indices.some((idx) => buckets[idx]?.key === active);
  }
}

/**
 * The card of the active column of a plot that lists its deployments,
 * newest first. It stands inside the plot: beside the line of the column on
 * the side with more room, and over the column where neither side has room
 * for it (a plot of a phone).
 */
@Component({
  selector: "aqua-deploy-popover",
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    class: "deploy-popover aqua-tabular",
    "[style.left.px]": "leftPx() ?? 0",
    "[style.max-width.px]": "popover().plotWidthPx",
    "[style.visibility]": "leftPx() === null ? 'hidden' : null",
    "aria-hidden": "true",
  },
  template: `
    @for (row of popover().rows; track $index) {
      <div class="pop-row">
        <span class="pop-rev">{{ row.revision }}</span>
        @if (row.time) {
          <span class="pop-time">{{ row.time }}</span>
        }
      </div>
    }
    @if (popover().earlier; as earlier) {
      <div class="pop-row pop-time">
        {{ earlier }} earlier {{ earlier === 1 ? "deployment" : "deployments" }}
      </div>
    }
  `,
  styles: `
    /* An inverse card inside the plot. It is placed after it is measured,
       and is not drawn before. A line wider than the plot wraps. */
    :host {
      position: absolute;
      top: var(--app-space-s);
      z-index: 2;
      box-sizing: border-box;
      pointer-events: none;
      padding: var(--app-space-xs) var(--app-space-m);
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--mat-sys-inverse-surface);
      color: var(--mat-sys-inverse-on-surface);
      box-shadow: var(--mat-sys-level2);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxs);
    }

    .pop-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0 var(--app-space-s);
    }

    .pop-rev {
      overflow-wrap: anywhere;
      font-weight: var(--mat-sys-title-medium-weight);
    }

    .pop-time {
      white-space: nowrap;
      color: color-mix(
        in srgb,
        var(--mat-sys-inverse-on-surface) 70%,
        transparent
      );
    }

    @media (forced-colors: active) {
      :host {
        border: var(--app-border-width) solid CanvasText;
      }
    }
  `,
})
export class DeployPopoverComponent {
  readonly popover = input.required<DeployPopover>();

  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);

  /** The left edge of the card inside the plot; null until it is measured. */
  readonly leftPx = signal<number | null>(null);

  constructor() {
    afterRenderEffect(() => {
      const { anchorPx, plotWidthPx } = this.popover();
      const width = this.host.nativeElement.offsetWidth;
      this.leftPx.set(placePopover(anchorPx, plotWidthPx, width));
    });
  }
}

/**
 * Places the card of a column inside the plot.
 *
 * @param anchorPx - The center of the column.
 * @param plotWidthPx - The width of the plot.
 * @param widthPx - The measured width of the card.
 * @returns The left edge of the card: beside the column on the side with
 *   more room; on the other side when only that has room; over the column,
 *   kept inside the plot, when neither has.
 */
export function placePopover(
  anchorPx: number,
  plotWidthPx: number,
  widthPx: number,
): number {
  const leftRoom = anchorPx - POPOVER_GAP_PX;
  const rightRoom = plotWidthPx - anchorPx - POPOVER_GAP_PX;
  const onLeft = roundTenth(anchorPx - POPOVER_GAP_PX - widthPx);
  const onRight = roundTenth(anchorPx + POPOVER_GAP_PX);
  const preferLeft = leftRoom > rightRoom;
  if (preferLeft && widthPx <= leftRoom) return onLeft;
  if (widthPx <= rightRoom) return onRight;
  if (widthPx <= leftRoom) return onLeft;
  return roundTenth(
    Math.min(
      Math.max(0, anchorPx - widthPx / 2),
      Math.max(0, plotWidthPx - widthPx),
    ),
  );
}
