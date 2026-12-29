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
import { roundTenth } from "../lib/chart-buckets";

const WIDTH_PX = 72;
const HEIGHT_PX = 20;

/** Inset that keeps the round caps of the line inside the box. */
const INSET_PX = 2;

/**
 * One series over a few days as a small line in a table row: the shape of
 * the series, with the number beside it in its own column. The scale runs
 * from zero to the highest value of the series, so a steady series is a flat
 * line and noise is not drawn as a spike. A gap in the values is a gap in
 * the line; a value with no neighbor is a dot.
 */
@Component({
  selector: "aqua-sparkline",
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <svg
      class="spark"
      role="img"
      [attr.aria-label]="label()"
      [attr.width]="widthPx"
      [attr.height]="heightPx"
      [attr.viewBox]="'0 0 ' + widthPx + ' ' + heightPx"
    >
      @for (path of marks().paths; track $index) {
        <path class="line" [attr.d]="path" />
      }
      @for (dot of marks().dots; track $index) {
        <circle class="dot" [attr.cx]="dot.x" [attr.cy]="dot.y" r="2" />
      }
    </svg>
  `,
  styles: `
    :host {
      display: inline-block;
      vertical-align: middle;
      line-height: 0;
    }

    .spark {
      display: block;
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
      .spark {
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
export class SparklineComponent {
  /** One value per day, oldest first; null for a day without a value. */
  readonly values = input.required<readonly (number | null)[]>();
  /** The series as text, for a reader who does not see the line. */
  readonly label = input.required<string>();
  readonly widthPx = WIDTH_PX;
  readonly heightPx = HEIGHT_PX;

  readonly marks = computed(() => {
    // A value that is not a finite number is a gap, and a value under zero
    // stands on the zero line: no mark leaves the box.
    const values = this.values().map((value) =>
      value !== null && Number.isFinite(value) ? Math.max(0, value) : null,
    );
    const width = WIDTH_PX - 2 * INSET_PX;
    const height = HEIGHT_PX - 2 * INSET_PX;
    const max = Math.max(0, ...values.map((value) => value ?? 0));
    const step = values.length > 1 ? width / (values.length - 1) : 0;
    const place = (value: number, index: number) => ({
      x: roundTenth(INSET_PX + index * step),
      y: roundTenth(INSET_PX + (max > 0 ? 1 - value / max : 1) * height),
    });
    const paths: string[] = [];
    const dots: { x: number; y: number }[] = [];
    let run: { x: number; y: number }[] = [];
    const closeRun = (): void => {
      const [first] = run;
      if (run.length === 1 && first) dots.push(first);
      if (run.length > 1) {
        paths.push(
          run
            .map(
              (point, index) =>
                `${index === 0 ? "M" : "L"}${point.x} ${point.y}`,
            )
            .join(" "),
        );
      }
      run = [];
    };
    values.forEach((value, index) => {
      if (value === null) closeRun();
      else run.push(place(value, index));
    });
    closeRun();
    return { paths, dots };
  });
}
