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

/**
 * The share that failed as one 8px bar, for a table cell that stands between
 * text columns with the same numbers.
 */
@Component({
  selector: "aqua-share-bar",
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="aqua-chart-track" role="img" [attr.aria-label]="label()">
      @if (percent() > 0) {
        <span
          class="part aqua-chart-mark-failed"
          [style.width.%]="percent()"
        ></span>
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* A share above zero stays visible. */
    .part {
      min-width: var(--app-space-xs);
    }
  `,
})
export class ShareBarComponent {
  /** The share that failed, from 0 to 1. */
  readonly share = input.required<number>();
  /** The same fact as text, such as "12 of 320 failed". */
  readonly label = input.required<string>();

  readonly percent = computed(() => {
    const share = this.share();
    return Number.isFinite(share) ? Math.min(1, Math.max(0, share)) * 100 : 0;
  });
}
