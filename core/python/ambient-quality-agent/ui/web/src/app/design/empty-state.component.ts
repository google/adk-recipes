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

/**
 * Quiet empty-state display for sections and views with no matching records.
 */
@Component({
  selector: "aqua-empty-state",
  imports: [MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="empty" [class.compact]="compact()">
      @if (icon(); as iconName) {
        <mat-icon class="icon" [svgIcon]="iconName" aria-hidden="true" />
      }
      <p class="heading">{{ heading() }}</p>
      @if (description(); as desc) {
        <p class="description">{{ desc }}</p>
      }
      <div class="actions">
        <ng-content select="[aquaEmptyActions]" />
      </div>
    </div>
  `,
  styles: `
    :host {
      display: block;
    }

    .empty {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      text-align: center;
      gap: var(--app-space-s);
      padding: var(--app-space-xxxxl) var(--app-space-xxl);
    }

    .empty.compact {
      padding: var(--app-space-xxl) var(--app-space-l);
    }

    .icon {
      width: var(--app-icon-xl-size);
      height: var(--app-icon-xl-size);
      color: var(--mat-sys-on-surface-variant);
      margin-bottom: var(--app-space-xs);
    }

    .heading {
      margin: 0;
      font-size: var(--mat-sys-title-medium-size);
      line-height: var(--mat-sys-title-medium-line-height);
      font-weight: var(--mat-sys-title-medium-weight);
      color: var(--mat-sys-on-surface);
    }

    .description {
      margin: 0;
      max-width: 48ch;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .actions {
      margin-top: var(--app-space-s);
      display: flex;
      flex-wrap: wrap;
      justify-content: center;
      gap: var(--app-space-s);
    }

    .actions:empty {
      display: none;
    }
  `,
})
export class EmptyStateComponent {
  readonly heading = input.required<string>();
  readonly description = input<string | null>(null);
  readonly icon = input<string | null>(null);
  readonly compact = input(false);
}
