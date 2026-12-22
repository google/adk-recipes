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
 * An alert on one line that stays on the page: the fill, the icon and the
 * status text of its tone. As an error it is the line of a failed action,
 * announced as an alert: a failure in a chat, and a failed save or check on
 * a line of its own over the buttons of a Configuration card. As a warning
 * it is a note about what the block under it shows, announced as a status.
 */
@Component({
  selector: "aqua-alert-line",
  imports: [MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <p
      class="aqua-alert-line"
      [class.aqua-alert-line-error]="tone() === 'error'"
      [class.aqua-alert-line-warning]="tone() === 'warning'"
      [attr.role]="tone() === 'error' ? 'alert' : 'status'"
    >
      <span class="aqua-icon-slot" aria-hidden="true">
        <mat-icon
          class="aqua-alert-line-icon"
          [svgIcon]="tone()"
          aria-hidden="true"
        />
      </span>
      <span>{{ message() }}</span>
    </p>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }
  `,
})
export class AlertLineComponent {
  /** The sentence: "Couldn't save the goal: <cause>." */
  readonly message = input.required<string>();
  /** The tone, which is also the name of its icon. */
  readonly tone = input<"error" | "warning">("error");
}
