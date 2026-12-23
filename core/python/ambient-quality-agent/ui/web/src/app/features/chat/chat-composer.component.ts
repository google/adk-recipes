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

import { CdkMonitorFocus, type FocusOrigin } from "@angular/cdk/a11y";
import {
  type CdkTextareaAutosize,
  TextFieldModule,
} from "@angular/cdk/text-field";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  type ElementRef,
  effect,
  Injector,
  inject,
  input,
  output,
  signal,
  viewChild,
} from "@angular/core";
import { FormsModule } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatChipsModule } from "@angular/material/chips";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AlertLineComponent } from "../../design/alert-line.component";
import { resolveFileIcon } from "../../lib/file-icon";
import { isImeComposing } from "../../lib/ime";
import { formatBytes } from "../../lib/utils";
import type { InputAttachment } from "./chat-models";

/**
 * Chat composer with `CdkTextareaAutosize`, attachment chips,
 * queued follow-up display, and single-drop-zone delegation to
 * `ChatPageComponent`.
 */
@Component({
  selector: "aqua-chat-composer",
  imports: [
    AlertLineComponent,
    CdkMonitorFocus,
    FormsModule,
    MatButtonModule,
    MatChipsModule,
    MatIconModule,
    MatTooltipModule,
    TextFieldModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="composer-outer">
      <form class="composer-box" (ngSubmit)="submit()">
        @if (queued().length > 0) {
          <!-- A box that scrolls inside is a keyboard stop with a name. -->
          <div
            #queuedStack
            class="queued-stack"
            role="group"
            aria-label="Queued follow-up messages"
            [attr.tabindex]="queuedScrolls() ? 0 : null"
          >
            @for (item of queued(); track $index) {
              <div class="queued-item">
                <span class="queued-text">{{ item }}</span>
                <button
                  type="button"
                  mat-icon-button
                  [attr.aria-label]="'Remove queued message ' + ($index + 1)"
                  [matTooltip]="'Remove queued message ' + ($index + 1)"
                  (click)="removeQueued.emit($index)"
                >
                  <mat-icon svgIcon="close" aria-hidden="true" />
                </button>
              </div>
            }
          </div>
        }

        @if (attachments().length > 0) {
          <mat-chip-set class="attachments-row" aria-label="Attached files">
            @for (att of attachments(); track att.id) {
              <mat-chip (removed)="removeAttachment.emit(att.id)">
                @if (att.previewUrl) {
                  <img
                    matChipAvatar
                    [src]="att.previewUrl"
                    [alt]="att.name"
                  />
                } @else {
                  <mat-icon
                    matChipAvatar
                    [svgIcon]="resolveFileIconName(att.mimeType)"
                    aria-hidden="true"
                  />
                }
                <span class="att-label">{{ att.name }}</span>
                <span class="att-size aqua-tabular">
                  ({{ formatBytes(att.file.size) }})
                </span>
                <button
                  matChipRemove
                  type="button"
                  [attr.aria-label]="'Remove ' + att.name"
                >
                  <mat-icon svgIcon="close" aria-hidden="true" />
                </button>
              </mat-chip>
            }
          </mat-chip-set>
        }

        @if (attachmentError(); as err) {
          <aqua-alert-line [message]="err" />
        }

        <div class="prompt-row">
          <textarea
            #composerInput
            cdkTextareaAutosize
            #autosize="cdkTextareaAutosize"
            cdkAutosizeMinRows="1"
            cdkAutosizeMaxRows="8"
            cdkMonitorElementFocus
            (cdkFocusChange)="revealOnKeyboardFocus($event)"
            class="composer-textarea"
            rows="1"
            aria-label="Message AQuA"
            [disabled]="disabled()"
            [placeholder]="placeholderText()"
            [value]="value()"
            name="chatMessage"
            (input)="onTextareaInput($event)"
            (keydown)="onKeyDown($event)"
            (paste)="onPaste($event)"
            (compositionstart)="composing = true"
            (compositionend)="composing = false"
          ></textarea>
        </div>

        <div class="toolbar-row">
          <div class="toolbar-start">
            <button
              type="button"
              mat-icon-button
              class="attach-btn"
              aria-label="Attach files"
              matTooltip="Attach files"
              [disabled]="disabled()"
              (click)="fileInput.click()"
            >
              <mat-icon svgIcon="attach_file" aria-hidden="true" />
            </button>

            <input
              #fileInput
              type="file"
              multiple
              hidden
              accept="image/*,audio/*,application/pdf,text/*,.json,.md,.csv,.log,.yaml,.yml,.xml,.html,.tsv"
              (change)="onFilePicked($event)"
            />
          </div>

          <div class="toolbar-end">
            @if (busy()) {
              @if (canSubmit()) {
                <button
                  type="submit"
                  mat-icon-button
                  class="send-btn"
                  aria-label="Queue follow-up"
                  matTooltip="Queue follow-up (Enter)"
                >
                  <mat-icon svgIcon="arrow_upward" aria-hidden="true" />
                </button>
              }
              <button
                type="button"
                mat-icon-button
                class="stop-btn"
                aria-label="Stop the reply"
                matTooltip="Stop the reply"
                (click)="requestStop()"
              >
                <mat-icon svgIcon="stop" aria-hidden="true" />
              </button>
            } @else {
              <button
                type="submit"
                mat-icon-button
                class="send-btn"
                aria-label="Send"
                matTooltip="Send (Enter)"
                [disabled]="!canSubmit()"
              >
                <mat-icon svgIcon="arrow_upward" aria-hidden="true" />
              </button>
            }
          </div>
        </div>
      </form>
    </div>
  `,
  styles: `
    /* A block, so the page can watch its height: a snackbar stands over
       the box however high it grows. */
    :host {
      display: block;
    }

    .composer-outer {
      width: 100%;
      max-width: 720px;
      margin: 0 auto;
    }

    /* Two rows: a 40px prompt row above a 40px toolbar row, inside a 12px
       inset with an 8px gap. Flat 6% hairline matching in-page cards. */
    .composer-box {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      padding: var(--app-space-m);
      border-radius: var(--app-radius-extra-large-increased);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--app-card-ring);
      overflow: hidden;
      transition: box-shadow var(--app-duration-fast)
        var(--app-easing-standard);
    }

    .composer-box:hover,
    .composer-box:focus-within {
      box-shadow: var(--app-card-ring-focus);
    }

    /* The ring shows for keyboard focus only; a click in the text shows the
       caret and nothing else. */
    .composer-box:has(.composer-textarea.cdk-keyboard-focused) {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: 2px;
    }

    @media (forced-colors: active) {
      .composer-box {
        border: var(--app-border-width) solid CanvasText;
      }

      .composer-box:has(.composer-textarea.cdk-keyboard-focused) {
        outline-color: Highlight;
      }
    }

    /* Long queued messages scroll inside the stack, so the field stays in
       the window. */
    .queued-stack {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      max-height: 30vh;
      overflow-y: auto;
    }

    .queued-item {
      flex-shrink: 0;
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
      padding: var(--app-space-xs) var(--app-space-s) var(--app-space-xs)
        var(--app-space-m);
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--mat-sys-surface-dim);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    @media (forced-colors: active) {
      .queued-item {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    /* A queued message is whole, as it will be sent. */
    .queued-text {
      flex: 1;
      min-width: 0;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }

    .att-label {
      max-width: 180px;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .att-size {
      margin-inline-start: var(--app-space-xs);
      color: var(--mat-sys-on-surface-variant);
    }

    /* 8px above and below one 24px line make the 40px row. The 8px side inset
       puts the text over the 20px glyph of the 36px button below it. */
    .prompt-row {
      display: flex;
      flex-direction: column;
      justify-content: center;
      min-height: 40px;
      padding: var(--app-space-s);
    }

    /* The scroll margin is the room of the box around the text (its insets
       and the toolbar row) plus the 5px of its ring, so the keyboard focus
       brings the whole box into view in a window the page scrolls in
       (revealOnKeyboardFocus). */
    .composer-textarea {
      display: block;
      scroll-margin-block: calc(var(--app-space-m) + var(--app-space-s) + 5px)
        calc(var(--app-space-m) + 2 * var(--app-space-s) + 40px + 5px);
      width: 100%;
      min-height: var(--mat-sys-body-large-line-height);
      resize: none;
      border: 0;
      padding: 0;
      background: transparent;
      color: var(--mat-sys-on-surface);
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-large-size);
      font-weight: var(--mat-sys-body-large-weight);
      line-height: var(--mat-sys-body-large-line-height);
      letter-spacing: 0;
      outline: none;
    }

    .composer-textarea::placeholder {
      color: var(--mat-sys-on-surface-variant);
    }

    .composer-textarea:disabled {
      cursor: not-allowed;
    }

    .toolbar-row {
      display: flex;
      align-items: center;
      gap: var(--app-space-xs);
      min-height: 40px;
    }

    .toolbar-start,
    .toolbar-end {
      display: flex;
      flex: 1 1 0;
      align-items: center;
      gap: var(--app-space-xs);
    }

    .toolbar-end {
      justify-content: flex-end;
    }

    .send-btn {
      background-color: var(--mat-sys-secondary);
      color: var(--mat-sys-on-surface);
    }

    .send-btn:disabled {
      background-color: var(--app-state-disabled);
      color: var(--app-state-disabled-label);
    }

    .stop-btn {
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface);
    }
  `,
})
export class ChatComposerComponent {
  readonly value = input.required<string>();
  readonly disabled = input<boolean>(false);
  readonly busy = input<boolean>(false);
  readonly attachments = input<readonly InputAttachment[]>([]);
  readonly attachmentError = input<string | null>(null);
  readonly queued = input<readonly string[]>([]);

  readonly valueChange = output<string>();
  readonly sendMessage = output<string>();
  readonly stopStream = output<void>();
  readonly addFiles = output<File[]>();
  readonly removeAttachment = output<string>();
  readonly removeQueued = output<number>();

  readonly formatBytes = formatBytes;
  composing = false;

  private readonly textarea =
    viewChild<ElementRef<HTMLTextAreaElement>>("composerInput");
  private readonly autosize = viewChild<CdkTextareaAutosize>("autosize");
  private readonly queuedStack =
    viewChild<ElementRef<HTMLElement>>("queuedStack");
  private readonly injector = inject(Injector);

  /** True while the queued follow-ups are higher than their box. */
  readonly queuedScrolls = signal(false);

  readonly canSubmit = computed(
    () =>
      !this.disabled() &&
      (this.value().trim().length > 0 || this.attachments().length > 0),
  );

  readonly placeholderText = computed(() => {
    if (this.busy()) return "Follow-up will be queued";
    if (this.attachments().length > 0) return "Add a message (optional)";
    return "Ask anything";
  });

  constructor() {
    effect(() => {
      this.value();
      queueMicrotask(() => {
        this.autosize()?.resizeToFitContent(true);
      });
    });
    // The follow-up that was just queued is the last one: the stack goes
    // to its end, as the transcript does for a new message.
    effect(() => {
      this.queued();
      afterNextRender(
        () => {
          const stack = this.queuedStack()?.nativeElement;
          if (!stack) {
            this.queuedScrolls.set(false);
            return;
          }
          stack.scrollTop = stack.scrollHeight;
          this.queuedScrolls.set(stack.scrollHeight > stack.clientHeight);
        },
        { injector: this.injector },
      );
    });
  }

  focus(): void {
    this.textarea()?.nativeElement.focus();
  }

  /**
   * Stops the reply. The stop button leaves the page with the reply, so
   * the focus goes to the text, the next thing a reader writes in.
   */
  requestStop(): void {
    this.stopStream.emit();
    this.focus();
  }

  /**
   * Brings the whole box into view when the keyboard moves the focus into
   * the text. The browser does not scroll for a field that is in view
   * itself, so the ring around the box could end under the window edge.
   */
  revealOnKeyboardFocus(origin: FocusOrigin): void {
    if (origin !== "keyboard") return;
    this.textarea()?.nativeElement.scrollIntoView?.({ block: "nearest" });
  }

  resolveFileIconName(mimeType: string): string {
    return resolveFileIcon(mimeType);
  }

  onTextareaInput(event: Event): void {
    const target = event.target as HTMLTextAreaElement | null;
    this.valueChange.emit(target?.value ?? "");
  }

  onKeyDown(event: KeyboardEvent): void {
    const isComposing = isImeComposing(event) || this.composing;
    if (event.key === "Enter" && !event.shiftKey && !isComposing) {
      event.preventDefault();
      this.submit();
      return;
    }
    if (
      event.key === "Backspace" &&
      this.value().length === 0 &&
      this.attachments().length > 0
    ) {
      event.preventDefault();
      const last = this.attachments()[this.attachments().length - 1];
      if (last) this.removeAttachment.emit(last.id);
    }
  }

  onFilePicked(event: Event): void {
    const inputEl = event.target as HTMLInputElement | null;
    if (!inputEl?.files?.length) return;
    this.addFiles.emit(Array.from(inputEl.files));
    inputEl.value = "";
  }

  onPaste(event: ClipboardEvent): void {
    if (this.disabled()) return;
    const items = event.clipboardData?.items;
    if (!items) return;
    const files: File[] = [];
    for (const item of Array.from(items)) {
      if (item.kind === "file") {
        const f = item.getAsFile();
        if (f) files.push(f);
      }
    }
    if (files.length > 0) {
      event.preventDefault();
      this.addFiles.emit(files);
    }
  }

  submit(): void {
    if (!this.canSubmit()) return;
    const text = this.value().trim();
    this.sendMessage.emit(text);
  }
}
