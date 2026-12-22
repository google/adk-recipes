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
  type ElementRef,
  effect,
  input,
  output,
  signal,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import type { ChatMessage } from "../../lib/chat-types";
import { findMatches } from "../../lib/find-in-conversation";
import { isImeComposing } from "../../lib/ime";

/**
 * In-chat find bar using up/down navigation arrows, `aria-live` match
 * count announcements, and deduplicated match emissions so streaming chunks
 * do not yank the viewport.
 */
@Component({
  selector: "aqua-chat-find-bar",
  imports: [MatButtonModule, MatIconModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="find-bar" role="search" aria-label="Find in chat">
      <input
        #queryInput
        type="text"
        class="find-input"
        aria-label="Find in chat"
        placeholder="Find in chat"
        autocomplete="off"
        spellcheck="false"
        [value]="query()"
        (input)="onQueryInput($event)"
        (keydown)="onKeyDown($event)"
      />
      <span
        class="match-count aqua-tabular"
        role="status"
        aria-live="polite"
        [class.no-matches]="matches().length === 0 && query().trim().length > 0"
      >
        {{ countLabel() }}
      </span>

      <span class="find-divider" aria-hidden="true"></span>

      <button
        type="button"
        mat-icon-button
        aria-label="Previous match"
        matTooltip="Previous match"
        [disabled]="matches().length === 0"
        (click)="step(-1)"
      >
        <mat-icon svgIcon="keyboard_arrow_up" aria-hidden="true" />
      </button>
      <button
        type="button"
        mat-icon-button
        aria-label="Next match"
        matTooltip="Next match"
        [disabled]="matches().length === 0"
        (click)="step(1)"
      >
        <mat-icon svgIcon="keyboard_arrow_down" aria-hidden="true" />
      </button>
      <button
        type="button"
        mat-icon-button
        aria-label="Close find"
        matTooltip="Close find"
        (click)="closed.emit()"
      >
        <mat-icon svgIcon="close" aria-hidden="true" />
      </button>
    </div>
  `,
  styles: `
    :host {
      display: block;
      max-width: 100%;
    }

    /* A floating pill sized by its content: the field, the count, a divider
       and three 24px buttons with 16px glyphs. */
    .find-bar {
      --mat-icon-button-state-layer-size: var(--app-button-height-xsmall);
      --mat-icon-button-icon-size: var(--app-icon-s-size);
      display: flex;
      align-items: center;
      gap: var(--app-space-xs);
      width: max-content;
      max-width: 100%;
      margin: 0 auto var(--app-space-s);
      padding: var(--app-space-xs) var(--app-space-s);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--mat-sys-level2);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .find-bar {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .find-bar button {
      flex: none;
    }

    .find-input {
      flex: 1 1 180px;
      width: 180px;
      min-width: 0;
      padding: var(--app-space-xs) var(--app-space-s);
      border: 0;
      border-radius: var(--mat-sys-corner-full);
      background-color: transparent;
      color: inherit;
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-body-medium-weight);
      line-height: var(--mat-sys-body-medium-line-height);
      letter-spacing: 0;
      outline: none;
    }

    .find-input::placeholder {
      color: var(--mat-sys-on-surface-variant);
      opacity: 1;
    }

    /* The field has no ring, as the search field of a toolbar: the caret
       says where the focus is. */

    .match-count {
      flex: none;
      min-width: 56px;
      text-align: end;
      font-size: var(--mat-sys-body-small-size);
      font-weight: var(--mat-sys-body-small-weight);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .match-count.no-matches {
      color: var(--app-status-error-text);
    }

    .find-divider {
      flex: none;
      align-self: stretch;
      width: var(--app-border-width);
      margin: var(--app-space-xs);
      background-color: var(--mat-sys-surface-dim);
    }
  `,
})
export class ChatFindBarComponent {
  readonly messages = input.required<ChatMessage[]>();
  readonly focusSignal = input<number>(0);

  readonly activeMatchChange = output<string | null>();
  readonly closed = output<void>();

  readonly query = signal("");
  readonly matchIndex = signal(0);

  private readonly queryInput =
    viewChild<ElementRef<HTMLInputElement>>("queryInput");
  private lastEmittedId: string | null | undefined = undefined;

  readonly matches = computed(() => findMatches(this.messages(), this.query()));

  readonly clampedIndex = computed(() => {
    const len = this.matches().length;
    if (len === 0) return 0;
    return Math.min(this.matchIndex(), len - 1);
  });

  /** The place among the matches; nothing for an empty field. */
  readonly countLabel = computed(() => {
    if (this.query().trim().length === 0) return "";
    const len = this.matches().length;
    return len === 0 ? "0 of 0" : `${this.clampedIndex() + 1} of ${len}`;
  });

  constructor() {
    effect(() => {
      this.focusSignal();
      queueMicrotask(() => {
        const el = this.queryInput()?.nativeElement;
        el?.focus();
        el?.select();
      });
    });

    effect(() => {
      const id = this.matches()[this.clampedIndex()] ?? null;
      if (id !== this.lastEmittedId) {
        this.lastEmittedId = id;
        this.activeMatchChange.emit(id);
      }
    });
  }

  onQueryInput(event: Event): void {
    const target = event.target as HTMLInputElement | null;
    this.query.set(target?.value ?? "");
    this.matchIndex.set(0);
  }

  step(delta: number): void {
    const len = this.matches().length;
    if (len === 0) return;
    this.matchIndex.update((i) => (i + delta + len) % len);
  }

  onKeyDown(event: KeyboardEvent): void {
    if (isImeComposing(event)) return;
    if (event.key === "Escape") {
      event.preventDefault();
      this.closed.emit();
    } else if (event.key === "Enter") {
      event.preventDefault();
      this.step(event.shiftKey ? -1 : 1);
    }
  }
}
