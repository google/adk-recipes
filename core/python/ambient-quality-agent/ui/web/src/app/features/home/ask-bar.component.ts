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

import { CdkMonitorFocus } from "@angular/cdk/a11y";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { Router } from "@angular/router";
import { AgentContext } from "../../data/agent-context";

/** A suggested prompt: its text, and the icon of what it asks about, as the
 *  prompts of an empty chat have. */
export interface AskPrompt {
  readonly text: string;
  readonly icon: string;
  /** What the prompt does when it is more than its text as a question. */
  readonly run?: () => void;
}

/**
 * Quick chat handoff composer on Overview. Navigates to `/c?q=...` while
 * preserving the active `?agent=` parameter. The page passes the suggested
 * prompts, which come from what it shows; they stay visible while the reader
 * types, so a suggestion can be picked without clearing the input.
 */
@Component({
  selector: "aqua-ask-bar",
  imports: [CdkMonitorFocus, MatButtonModule, MatIconModule, MatTooltipModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="ask-root">
      <form class="ask-form" (submit)="onSubmit($event)">
        <div class="ask-row">
          <mat-icon
            svgIcon="auto_awesome"
            class="ask-sparkle"
            aria-hidden="true"
          />
          <input
            type="text"
            class="ask-input"
            cdkMonitorElementFocus
            [value]="text()"
            (input)="onInput($event)"
            placeholder="Ask about the insights AQuA found"
            aria-label="Ask AQuA"
            autocomplete="off"
          />
          <button
            type="submit"
            mat-icon-button
            class="ask-submit"
            aria-label="Send"
            matTooltip="Send (Enter)"
            [disabled]="!canSend()"
          >
            <mat-icon svgIcon="arrow_upward" aria-hidden="true" />
          </button>
        </div>
      </form>

      @if (prompts().length > 0) {
        <div class="prompt-chips" role="group" aria-label="Suggested prompts">
          @for (prompt of prompts(); track prompt.text) {
            <button
              type="button"
              matButton="tonal"
              class="prompt-chip aqua-button-clip"
              (click)="prompt.run ? prompt.run() : ask(prompt.text)"
            >
              <mat-icon
                matButtonIcon
                [svgIcon]="prompt.icon"
                aria-hidden="true"
              />
              <span>{{ prompt.text }}</span>
            </button>
          }
        </div>
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .ask-root {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    /* Compact single-row pill: 4px vertical inset around a 36px control row,
       using the same flat 6% hairline as in-page cards (darkening on hover/focus). */
    .ask-form {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      padding: var(--app-space-xs) var(--app-space-s) var(--app-space-xs)
        var(--app-space-l);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--app-card-ring);
      overflow: hidden;
      transition: box-shadow var(--app-duration-fast)
        var(--app-easing-standard);
    }

    .ask-form:hover,
    .ask-form:focus-within {
      box-shadow: var(--app-card-ring-focus);
    }

    /* The ring shows for keyboard focus only; a click in the text shows the
       caret and nothing else. */
    .ask-form:has(.ask-input.cdk-keyboard-focused) {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: 2px;
    }

    @media (forced-colors: active) {
      .ask-form {
        border: var(--app-border-width) solid CanvasText;
      }

      .ask-form:has(.ask-input.cdk-keyboard-focused) {
        outline-color: Highlight;
      }
    }

    .ask-row {
      display: flex;
      flex-direction: row;
      align-items: center;
      gap: var(--app-space-s);
      padding: 2px;
    }

    .ask-sparkle {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      color: var(--app-accent-fixed);
      flex-shrink: 0;
    }

    /* The scroll margin is the reach of the pill around the field (14px)
       and of its ring (5px), so a focus that scrolls the field into view
       brings the whole ring with it. */
    .ask-input {
      scroll-margin-block: 19px;
      flex: 1;
      min-width: 0;
      border: 0;
      padding: 0;
      background: transparent;
      color: var(--mat-sys-on-surface);
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-body-medium-weight);
      line-height: var(--mat-sys-body-medium-line-height);
      letter-spacing: 0;
      text-overflow: ellipsis;
      overflow: hidden;
      outline: none;
    }

    .ask-input::placeholder {
      color: var(--mat-sys-on-surface-variant);
      opacity: 1;
      text-overflow: ellipsis;
    }

    .ask-submit {
      flex-shrink: 0;
      background-color: var(--mat-sys-secondary);
      color: var(--mat-sys-on-surface);
    }

    .ask-submit:disabled {
      background-color: var(--app-state-disabled);
      color: var(--app-state-disabled-label);
    }

    /* Centered under the bar, as the suggestions of an empty chat are. */
    .prompt-chips {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: center;
      gap: var(--app-space-s);
    }

    /* A long prompt stays inside a narrow column instead of widening it,
       and a prompt that names an insight ends in an ellipsis after 28rem:
       its whole text stays the name of the button. */
    .prompt-chip {
      max-width: min(100%, 28rem);
    }
  `,
})
export class AskBarComponent {
  private readonly router = inject(Router);
  private readonly agentContext = inject(AgentContext);

  /** Suggested questions, drawn under the bar; none draws no row. */
  readonly prompts = input<readonly AskPrompt[]>([]);

  readonly text = signal("");
  readonly canSend = computed(() => this.text().trim().length > 0);

  onInput(event: Event): void {
    const target = event.target as HTMLInputElement | null;
    this.text.set(target?.value ?? "");
  }

  onSubmit(event: Event): void {
    event.preventDefault();
    this.ask(this.text());
  }

  ask(question: string): void {
    const trimmed = question.trim();
    if (!trimmed) return;
    void this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({ q: trimmed }),
    });
  }
}
