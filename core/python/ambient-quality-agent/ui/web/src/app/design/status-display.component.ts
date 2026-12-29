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
import { MatIconModule } from "@angular/material/icon";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MatTooltipModule } from "@angular/material/tooltip";
import type { StatusDisplay } from "../lib/status-display";

/**
 * Low-noise status display aligned with ui/web/DESIGN.md Section 5:
 * - Normal states render as plain words.
 * - In-flight states pair the word with a compact trackless spinner.
 * - Warning, error, and positive states pair semantic ink on surface-bright with an icon.
 * - The label badge (`new-badge` in `primary-container`): a borderless 24px
 *   pill, 8px inline padding, 12px corners, body-small on `on-surface` ink.
 * - Inside a table cell, and where they lead a line of text
 *   (`.aqua-status-lead`), plain and semantic words take the type size of
 *   their context; the badge keeps `body-small`.
 */
@Component({
  selector: "aqua-status-display",
  imports: [MatIconModule, MatProgressSpinnerModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <span
      class="status"
      [attr.data-presentation]="status().presentation"
      [attr.data-key]="status().key"
      [matTooltip]="status().detail ?? ''"
      [matTooltipDisabled]="!status().detail"
    >
      @if (status().presentation === "working") {
        <span class="aqua-icon-slot" aria-hidden="true">
          <mat-progress-spinner
            class="spinner"
            mode="indeterminate"
            [diameter]="16"
            [strokeWidth]="2"
            aria-hidden="true"
          />
        </span>
      } @else if (status().icon; as iconName) {
        <span class="aqua-icon-slot" aria-hidden="true">
          <mat-icon class="icon" [svgIcon]="iconName" aria-hidden="true" />
        </span>
      }
      <span class="label">{{ status().label }}</span>
    </span>
  `,
  styles: `
    :host {
      display: inline-flex;
      vertical-align: middle;
    }

    /* The word stands on the text baseline of its line and the icon is
       centered on that line, so a status beside a larger value shares the
       baseline of the value. */
    .status {
      display: inline-flex;
      align-items: baseline;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      white-space: nowrap;
      color: var(--mat-sys-on-surface-variant);
    }

    .status[data-presentation="working"] {
      color: var(--mat-sys-on-surface);
      font-weight: var(--mat-sys-title-small-weight);
    }

    .status[data-presentation="warning"] {
      color: var(--app-status-warning-text);
      font-weight: var(--mat-sys-title-small-weight);
    }

    .status[data-presentation="warning"] .icon {
      color: var(--app-warning);
    }

    .status[data-presentation="error"] {
      color: var(--app-status-error-text);
      font-weight: var(--mat-sys-title-small-weight);
    }

    .status[data-presentation="error"] .icon {
      color: var(--mat-sys-error);
    }

    .status[data-presentation="positive"] {
      color: var(--app-status-positive-text);
      font-weight: var(--mat-sys-title-small-weight);
    }

    .status[data-presentation="positive"] .icon {
      color: var(--app-positive);
    }

    /* The accent label badge. The height follows the root font size, so
       the pill grows with text zoom. */
    .status[data-presentation="new-badge"] {
      box-sizing: border-box;
      align-items: center;
      justify-content: center;
      height: max(var(--app-space-xxl), 1.5rem);
      padding: 0 var(--app-space-s);
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--mat-sys-primary-container);
      color: var(--mat-sys-on-surface);
      font-weight: var(--mat-sys-body-small-weight);
    }

    /* A fill alone marks the badge, so forced colors give it an edge, as
       the neutral pill beside it. */
    @media (forced-colors: active) {
      .status[data-presentation="new-badge"] {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .aqua-icon-slot {
      align-self: center;
    }

    /* A status in a table cell is the cell's value: it follows the table's
       type size, on the baseline of the other cells of the row. A status
       that leads a line of text (\`.aqua-status-lead\`) follows the size of
       that line in the same way. The New badge keeps its own size. */
    :host-context(td),
    :host-context(.aqua-status-lead) {
      vertical-align: baseline;
    }

    :host-context(td) .status:not([data-presentation="new-badge"]),
    :host-context(.aqua-status-lead)
      .status:not([data-presentation="new-badge"]) {
      font-size: inherit;
      line-height: inherit;
    }

    .icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .spinner {
      flex-shrink: 0;
    }
  `,
})
export class StatusDisplayComponent {
  readonly status = input.required<StatusDisplay>();
}
