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
import { MatIconModule } from "@angular/material/icon";

type ConfigNoticeTone = "info" | "success" | "warning" | "error";

/**
 * Shared inline notice and verdict box for Configuration sections: a block
 * inside its card. A verdict or an alert (success, warning, error) has the
 * container fill of its tone, with its icon and its title in the status
 * color; a plain note is neutral, on `--mat-sys-surface-dim`.
 */
@Component({
  selector: "aqua-config-notice",
  imports: [MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="notice"
      [attr.data-tone]="tone()"
      [attr.role]="tone() === 'error' ? 'alert' : 'status'"
    >
      <mat-icon class="icon" [svgIcon]="iconName()" aria-hidden="true" />
      <div class="copy">
        @if (heading(); as label) {
          <p class="title">{{ label }}</p>
        }
        <div class="body">
          <ng-content />
        </div>
      </div>
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* The block of a failed read has the same fill, corners and inset. The
       icon stands on the first line of the text. */
    .notice {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-m);
      padding: var(--app-space-l);
      border-radius: var(--mat-sys-corner-extra-large);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .notice {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    /* As tall as the first line of the text. */
    .icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      flex-shrink: 0;
      color: var(--mat-sys-on-surface-variant);
    }

    .notice[data-tone="success"] {
      background-color: var(--app-positive-container);
    }

    .notice[data-tone="warning"] {
      background-color: var(--app-warning-container);
    }

    .notice[data-tone="error"] {
      background-color: var(--mat-sys-error-container);
    }

    .notice[data-tone="success"] .icon {
      color: var(--app-positive);
    }

    .notice[data-tone="success"] .title {
      color: var(--app-status-positive-text);
    }

    .notice[data-tone="warning"] .icon {
      color: var(--app-warning);
    }

    .notice[data-tone="warning"] .title {
      color: var(--app-status-warning-text);
    }

    .notice[data-tone="error"] .icon {
      color: var(--mat-sys-error);
    }

    .notice[data-tone="error"] .title {
      color: var(--app-status-error-text);
    }

    .copy {
      min-width: 0;
      flex: 1 1 auto;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .title {
      margin: 0;
      font-size: var(--mat-sys-title-small-size);
      line-height: var(--mat-sys-title-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
      overflow-wrap: break-word;
    }

    .body {
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-body-medium-weight);
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }
  `,
})
export class ConfigNoticeComponent {
  readonly tone = input<ConfigNoticeTone>("info");
  readonly heading = input<string | null>(null);

  readonly iconName = computed(() => {
    switch (this.tone()) {
      case "success":
        return "check_circle";
      case "warning":
        return "warning";
      case "error":
        return "error";
      default:
        return "info";
    }
  });
}
