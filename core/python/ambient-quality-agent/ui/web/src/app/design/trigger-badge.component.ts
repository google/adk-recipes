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
import { MatTooltipModule } from "@angular/material/tooltip";
import {
  type InvestigationRecordLike,
  resolveTriggerKind,
  TRIGGER_HINTS,
  TRIGGER_NAMES,
  type TriggerKind,
} from "../lib/investigation-summary";

type TriggerTone = "info" | "purple";

/** The two automatic kinds share one icon and one color; the two kinds a
 *  user starts share another. */
const TRIGGER_INFO: Readonly<
  Record<TriggerKind, { icon: string; tone: TriggerTone }>
> = {
  scheduled: { icon: "schedule", tone: "info" },
  after_deployment: { icon: "schedule", tone: "info" },
  manual: { icon: "person", tone: "purple" },
  custom: { icon: "person", tone: "purple" },
};

/**
 * Trigger indicator: a Material Symbol icon before one label in the status
 * text color of its kind, with a `matTooltip` that says what the kind is.
 */
@Component({
  selector: "aqua-trigger-badge",
  imports: [MatIconModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <span
      class="trigger"
      [attr.data-tone]="info().tone"
      [matTooltip]="tooltip()"
    >
      <span class="aqua-icon-slot" aria-hidden="true">
        <mat-icon class="icon" [svgIcon]="info().icon" aria-hidden="true" />
      </span>
      <span>{{ displayLabel() }}</span>
    </span>
  `,
  styles: `
    :host {
      display: inline-flex;
      align-items: center;
    }

    .trigger {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      white-space: nowrap;
    }

    .trigger[data-tone="info"] {
      color: var(--app-status-info-text);
    }

    .trigger[data-tone="purple"] {
      color: var(--app-badge-on-purple);
    }

    /* In a table cell the label is the cell's value: it follows the table's
       type size and stands on the baseline of the other cells of the row,
       with the icon centered on the line. */
    :host-context(td) {
      align-items: baseline;
      vertical-align: baseline;
    }

    :host-context(td) .trigger {
      align-items: baseline;
      font-size: inherit;
      line-height: inherit;
    }

    :host-context(td) .aqua-icon-slot {
      align-self: center;
    }

    .icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }
  `,
})
export class TriggerBadgeComponent {
  readonly investigation = input.required<InvestigationRecordLike>();

  readonly kind = computed(() => resolveTriggerKind(this.investigation()));
  readonly info = computed(() => TRIGGER_INFO[this.kind()]);
  readonly displayLabel = computed(() => TRIGGER_NAMES[this.kind()]);

  readonly tooltip = computed(() => TRIGGER_HINTS[this.kind()]);
}
