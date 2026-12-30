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

import { LiveAnnouncer } from "@angular/cdk/a11y";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
} from "@angular/core";
import { FormsModule } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatFormFieldModule } from "@angular/material/form-field";
import { MatIconModule } from "@angular/material/icon";
import { MatInputModule } from "@angular/material/input";
import { findToolLabel } from "../lib/chat-segments";
import { isImeComposing } from "../lib/ime";

export type HitlCardKind = "goal-confirmation" | "confirmation" | "clarify";

export interface HitlResolution {
  confirmed: boolean;
  text: string | null;
}

export interface HitlResponseEvent {
  callId: string | null;
  confirmed: boolean;
  payload: Record<string, unknown> | null;
}

let nextHitlId = 0;

/**
 * The card of a human-in-the-loop request in a chat: an accessible
 * `role="group"` with `aria-labelledby`, `<mat-label>`, live
 * arrival announcements, disabled state while another turn is streaming,
 * and shared design-system tokens.
 */
@Component({
  selector: "aqua-hitl-card",
  imports: [
    FormsModule,
    MatButtonModule,
    MatFormFieldModule,
    MatIconModule,
    MatInputModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="hitl-card"
      [class.pending]="!answer()"
      role="group"
      [attr.aria-labelledby]="promptId"
    >
      <div class="card-header">
        <div [id]="promptId" class="prompt">{{ promptText() }}</div>
      </div>

      <div class="card-body">
        @if (effectiveKind() === "goal-confirmation") {
          @if (goalText().trim()) {
            <pre
              class="goal-preview"
              role="region"
              tabindex="0"
              aria-label="Goal to save"
            >{{ goalText() }}</pre>
          } @else {
            <p class="goal-remove-note">
              Investigations run without a goal until you save another. The
              current goal stays in Previous versions on the Configuration page.
            </p>
          }
        }

        @if (originalCall(); as call) {
          <!-- A tool the UI knows has a label in the words of the pages;
               any other tool is shown by its name. -->
          <div class="tool-badge">
            <mat-icon svgIcon="build" class="pill-icon" aria-hidden="true" />
            @if (toolLabel(); as label) {
              <span>{{ label }}</span>
            } @else {
              <span class="aqua-mono">{{ call.name }}</span>
            }
          </div>
        }

        @if (answer(); as resolved) {
          <div class="resolved" [class.declined]="!resolved.confirmed">
            <span class="resolved-text">{{ describeAnswer(resolved) }}</span>
            @if (resolved.confirmed) {
              <mat-icon
                svgIcon="check_circle"
                class="resolved-icon"
                aria-hidden="true"
              />
            }
          </div>
        } @else if (effectiveKind() === "clarify") {
          @if (choices().length > 0) {
            <div class="choices">
              @for (choice of choices(); track choice) {
                <button
                  type="button"
                  matButton="outlined"
                  [disabled]="disabled()"
                  (click)="pickChoice(choice)"
                >
                  {{ choice }}
                </button>
              }
            </div>
          }

          <mat-form-field appearance="outline" class="answer-field">
            <mat-label>{{
              choices().length > 0 ? "Or type another answer" : "Your answer"
            }}</mat-label>
            <textarea
              matInput
              rows="2"
              [disabled]="disabled()"
              [ngModel]="freeform()"
              (ngModelChange)="freeform.set($event)"
              (keydown)="onTextareaKeydown($event)"
            ></textarea>
          </mat-form-field>
        }
      </div>

      @if (!answer()) {
        <div class="actions">
          @if (effectiveKind() === "clarify") {
            <button
              type="button"
              matButton="text"
              [disabled]="disabled()"
              (click)="dismissClarify()"
            >
              Skip
            </button>
            <button
              type="button"
              matButton="filled"
              [disabled]="disabled() || freeform().trim().length === 0"
              (click)="submitFreeform()"
            >
              Send
            </button>
          } @else {
            <button
              type="button"
              matButton="outlined"
              [disabled]="disabled()"
              (click)="confirm(false)"
            >
              Decline
            </button>
            <button
              type="button"
              matButton="filled"
              [disabled]="disabled()"
              (click)="confirm(true)"
            >
              Approve
            </button>
          }
        </div>
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      width: 100%;
    }

    /* A flat question card on the dim surface: no shadow and no border. */
    .hitl-card {
      display: flex;
      flex-direction: column;
      box-sizing: border-box;
      width: 100%;
      border-radius: var(--mat-sys-corner-extra-large);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .hitl-card,
      .goal-preview,
      .resolved,
      .tool-badge {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .card-header {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-m);
      padding: var(--app-space-xxxl) var(--app-space-xxxl) var(--app-space-xs);
    }

    .prompt {
      flex: 1;
      min-width: 0;
      font-size: var(--mat-sys-body-large-size);
      font-weight: var(--mat-sys-body-large-weight);
      line-height: var(--mat-sys-body-large-line-height);
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }

    .card-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      padding: var(--app-space-l) var(--app-space-l) 0;
    }

    .card-body:empty {
      display: none;
    }

    /* Without the action row the body closes the card. */
    .hitl-card:not(.pending) .card-body {
      padding-block-end: var(--app-space-xl);
    }

    /* Wells inside the card: 12px corners on the low-emphasis tint. */
    .goal-preview,
    .resolved {
      padding: var(--app-space-m) var(--app-space-l);
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--app-on-surface-low);
      color: var(--mat-sys-on-surface);
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-body-medium-weight);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .goal-preview {
      margin: 0;
      max-height: 240px;
      overflow: auto;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      font-family: var(--app-font-sans);
    }

    .goal-remove-note {
      margin: 0;
      padding-inline: var(--app-space-m);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* The smallest chip, on the bright surface so it reads on the card. */
    .tool-badge {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      width: fit-content;
      max-width: 100%;
      height: var(--app-chip-height-xsmall);
      padding: 0 var(--app-space-s) 0 var(--app-space-xs);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-bright);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
      white-space: nowrap;
    }

    .pill-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex: none;
      color: var(--mat-sys-on-surface-variant);
    }

    .choices {
      display: flex;
      flex-wrap: wrap;
      gap: var(--app-space-s);
    }

    .answer-field {
      width: 100%;
    }

    .actions {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
      padding: var(--app-space-s) var(--app-space-l) var(--app-space-l);
    }

    /* The recorded answer: the text, then the check of a finished tool call
       at the end. */
    .resolved {
      display: flex;
      align-items: center;
      gap: var(--app-space-m);
    }

    .resolved-text {
      flex: 1;
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .resolved-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex: none;
      color: var(--app-positive);
    }
  `,
})
export class HitlCardComponent {
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  readonly promptId = `aqua-hitl-prompt-${++nextHitlId}`;
  private announcedPending = false;

  readonly kind = input.required<HitlCardKind>();
  readonly callId = input<string | null>(null);
  readonly prompt = input<string>("");
  readonly choices = input<readonly string[]>([]);
  readonly originalCall = input<{
    name: string;
    args: Record<string, unknown> | null;
  } | null>(null);
  readonly payload = input<Record<string, unknown> | null>(null);
  readonly answer = input<HitlResolution | undefined>(undefined);
  readonly disabled = input<boolean>(false);

  readonly respond = output<HitlResponseEvent>();
  readonly freeform = signal("");

  constructor() {
    effect(() => {
      if (!this.answer() && !this.announcedPending) {
        this.announcedPending = true;
        const announcement =
          this.effectiveKind() === "clarify"
            ? `Input requested: ${this.promptText()}`
            : `Approval requested: ${this.promptText()}`;
        void this.liveAnnouncer.announce(announcement, "polite");
      }
    });
  }

  readonly effectiveKind = computed<HitlCardKind>(() => {
    if (
      this.kind() === "confirmation" &&
      this.originalCall()?.name === "set_goal"
    ) {
      return "goal-confirmation";
    }
    return this.kind();
  });

  readonly promptText = computed<string>(() => {
    if (this.prompt()) return this.prompt();
    return this.effectiveKind() === "goal-confirmation"
      ? "Approve goal update?"
      : "Approve action?";
  });

  readonly goalText = computed<string>(() => {
    const raw = this.originalCall()?.args?.["goal"];
    return typeof raw === "string" ? raw : "";
  });

  /** The label of the tool that waits for the approval; a `set_goal` call
   *  without a text removes the goal. Null for a tool without a label. */
  readonly toolLabel = computed<string | null>(() => {
    const name = this.originalCall()?.name;
    if (!name) return null;
    if (
      this.effectiveKind() === "goal-confirmation" &&
      !this.goalText().trim()
    ) {
      return "Remove the goal";
    }
    return findToolLabel(name);
  });

  describeAnswer(resolved: HitlResolution): string {
    if (this.effectiveKind() === "clarify") {
      return resolved.confirmed && resolved.text !== null
        ? `You answered: ${resolved.text}`
        : "Skipped";
    }
    return resolved.confirmed ? "Approved" : "Declined";
  }

  onTextareaKeydown(event: KeyboardEvent): void {
    if (event.key === "Enter" && !event.shiftKey && !isImeComposing(event)) {
      event.preventDefault();
      this.submitFreeform();
    }
  }

  pickChoice(choice: string): void {
    if (this.answer() || this.disabled()) return;
    this.respond.emit({
      callId: this.callId(),
      confirmed: true,
      payload: { choice },
    });
  }

  dismissClarify(): void {
    if (this.answer() || this.disabled()) return;
    this.respond.emit({
      callId: this.callId(),
      confirmed: false,
      payload: null,
    });
  }

  submitFreeform(): void {
    if (this.answer() || this.disabled()) return;
    const trimmed = this.freeform().trim();
    if (!trimmed) return;
    this.respond.emit({
      callId: this.callId(),
      confirmed: true,
      payload: { answer: trimmed },
    });
  }

  confirm(confirmed: boolean): void {
    if (this.answer() || this.disabled()) return;
    this.respond.emit({
      callId: this.callId(),
      confirmed,
      payload: this.payload(),
    });
  }
}
