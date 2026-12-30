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
  type ElementRef,
  input,
  model,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { isImeComposing } from "../lib/ime";

/**
 * The search field of a toolbar: a single-line pill, 36px high with a
 * hairline and no fill, as high as the filter chips and the buttons beside
 * it. Escape and the clear button empty it, and the focus stays
 * in the field.
 *
 * In the navigation rail (`variant="rail"`) the field has the box of a rail
 * row, so its icon and its text stand on the columns of the rows around it:
 * 32px high, the corners of a row, a 20px icon and a `body-small` text.
 */
@Component({
  selector: "aqua-search-field",
  imports: [MatButtonModule, MatIconModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { "[class.search-field-rail]": "variant() === 'rail'" },
  template: `
    <div class="search-field">
      <mat-icon svgIcon="search" class="search-icon" aria-hidden="true" />
      <input
        #field
        type="text"
        class="search-input"
        [placeholder]="label()"
        [attr.aria-label]="label()"
        [value]="value()"
        (input)="value.set(field.value)"
        (keydown.escape)="onEscape($event)"
      />
      @if (value()) {
        <button
          type="button"
          mat-icon-button
          class="search-clear"
          aria-label="Clear search"
          matTooltip="Clear search"
          (click)="clearValue()"
        >
          <mat-icon svgIcon="close" aria-hidden="true" />
        </button>
      }
    </div>
  `,
  styles: `
    :host {
      display: inline-flex;
      width: 280px;
      max-width: 100%;
      min-width: 0;
    }

    .search-field {
      display: inline-flex;
      align-items: center;
      box-sizing: border-box;
      width: 100%;
      height: max(36px, 2.25rem);
      border: var(--app-border-width) solid var(--mat-sys-outline);
      border-radius: var(--mat-sys-corner-full);
      background-color: transparent;
      transition: border-color var(--app-duration-fast)
        var(--app-easing-standard);
    }

    /* Hover and focus darken the border; its width stays the same. */
    .search-field:hover,
    .search-field:focus-within {
      border-color: var(--mat-sys-on-surface-variant);
    }

    .search-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      margin-inline-start: var(--app-space-m);
      color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .search-input {
      flex: 1;
      align-self: stretch;
      min-width: 0;
      padding-block: var(--app-space-s);
      padding-inline: var(--app-space-s) var(--app-space-l);
      border: 0;
      outline: none;
      background: transparent;
      color: var(--mat-sys-on-surface);
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-body-medium-weight);
    }

    /* With the clear button after it, the input ends on the button. */
    .search-input:not(:last-child) {
      padding-inline-end: 0;
    }

    .search-input::placeholder {
      color: var(--mat-sys-on-surface-variant);
    }

    /* The smallest icon button: a 24px box around a 20px glyph. */
    .search-clear {
      --mat-icon-button-state-layer-size: var(--app-button-height-xsmall);
      --mat-icon-button-icon-size: var(--app-icon-m-size);
      margin-inline-end: var(--app-space-m);
      flex-shrink: 0;
    }

    .search-clear mat-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
    }

    /* The rail form: the box of a rail row. The hairline takes its width
       from the 8px inset of a row, so the icon stands under the row icons
       and the text under the row labels. */
    :host(.search-field-rail) {
      width: 100%;
    }

    :host(.search-field-rail) .search-field {
      height: 32px;
      border-radius: var(--mat-sys-corner-large);
    }

    :host(.search-field-rail) .search-icon {
      margin-inline-start: calc(var(--app-space-s) - var(--app-border-width));
    }

    :host(.search-field-rail) .search-input {
      padding-block: 0;
      padding-inline: var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
    }

    :host(.search-field-rail) .search-input:not(:last-child) {
      padding-inline-end: 0;
    }

    :host(.search-field-rail) .search-clear {
      margin-inline-end: var(--app-space-xs);
    }
  `,
})
export class SearchFieldComponent {
  /** What the field searches: its placeholder and its accessible name. */
  readonly label = input.required<string>();
  /** The text in the field, as typed: spaces at its ends are kept. */
  readonly value = model("");
  /** Where the field stands: above a table, or among the rows of the rail. */
  readonly variant = input<"toolbar" | "rail">("toolbar");

  private readonly field =
    viewChild.required<ElementRef<HTMLInputElement>>("field");

  /** Moves the keyboard focus into the field. */
  focus(): void {
    this.field().nativeElement.focus();
  }

  onEscape(event: Event): void {
    if (!isImeComposing(event)) this.clearValue();
  }

  /** Empties the field. The clear button leaves the page with the text, so
   *  the focus goes to the field it cleared. */
  clearValue(): void {
    if (this.value()) this.value.set("");
    this.focus();
  }
}
