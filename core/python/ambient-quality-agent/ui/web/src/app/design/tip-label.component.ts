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
import { DatatipDirective, type DatatipModel } from "./datatip.directive";

/**
 * Renders a heading or label that reveals a structured datatip card on hover,
 * keyboard focus, or click/tap when `tip` is present. Without a tip, renders
 * plain text with no underline or interactive semantics.
 */
@Component({
  selector: "aqua-tip-label",
  imports: [DatatipDirective],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (tip(); as model) {
      <span
        #trigger="aquaDatatip"
        class="tip-label aqua-tip-trigger"
        role="button"
        tabindex="0"
        [attr.aria-expanded]="trigger.isOpen()"
        [aquaDatatip]="model"
        [aquaDatatipAlign]="align()"
        [aquaDatatipPinOnClick]="true"
        (keydown.enter)="onActivate($event, trigger)"
        (keydown.space)="onActivate($event, trigger)"
        >{{ label() }}</span
      >
    } @else {
      <span>{{ label() }}</span>
    }
  `,
  styles: `
    :host {
      display: inline;
    }

    .tip-label {
      border-radius: var(--mat-sys-corner-extra-small);
    }
  `,
})
export class TipLabelComponent {
  readonly label = input.required<string>();
  readonly tip = input<DatatipModel | null>(null);
  readonly align = input<"start" | "end">("start");

  onActivate(event: Event, trigger: DatatipDirective): void {
    event.preventDefault();
    trigger.togglePin();
  }
}
