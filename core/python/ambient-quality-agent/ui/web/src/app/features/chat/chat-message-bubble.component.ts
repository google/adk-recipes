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
import { Clipboard } from "@angular/cdk/clipboard";
import { TextFieldModule } from "@angular/cdk/text-field";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  type ElementRef,
  effect,
  inject,
  input,
  output,
  signal,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatDialog } from "@angular/material/dialog";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressBarModule } from "@angular/material/progress-bar";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AlertLineComponent } from "../../design/alert-line.component";
import { CodeComponent } from "../../design/code.component";
import { MarkdownComponent } from "../../design/markdown.component";
import { StatusDisplayComponent } from "../../design/status-display.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import type { AgentKey } from "../../lib/aqua-types";
import { findToolLabel } from "../../lib/chat-segments";
import type { ChatMessage, MessageSegment } from "../../lib/chat-types";
import { downloadFileSegment } from "../../lib/download-file";
import { resolveFileIcon } from "../../lib/file-icon";
import { formatAquaDate, formatAquaDuration } from "../../lib/formatters";
import type { StatusDisplay } from "../../lib/status-display";
import {
  type FilePreviewData,
  FilePreviewDialogComponent,
} from "../../shared/file-preview-dialog.component";
import {
  HitlCardComponent,
  type HitlResponseEvent,
} from "../../shared/hitl-card.component";
import {
  buildSafeFileImageSrc,
  formatRootCausePreview,
  type MarkdownBlockPart,
  RECORD_ROOT_CAUSE_TOOL,
  splitMarkdownCodeBlocks,
} from "./chat-models";
import { ChatRootCauseResultComponent } from "./chat-root-cause-result.component";

type ToolSegment = Extract<MessageSegment, { kind: "tool" }>;
type FileSegmentData = Extract<MessageSegment, { kind: "file" }>["file"];

function inferTextLanguage(file: FileSegmentData): string | null {
  const mime = (file.mimeType ?? "").toLowerCase();
  const name = (file.name ?? "").toLowerCase();
  if (mime.includes("markdown") || name.endsWith(".md")) return "markdown";
  if (mime.includes("json") || name.endsWith(".json")) return "json";
  if (mime.includes("python") || name.endsWith(".py")) return "python";
  if (mime.includes("sql") || name.endsWith(".sql")) return "sql";
  if (mime.includes("yaml") || name.endsWith(".yml") || name.endsWith(".yaml"))
    return "yaml";
  if (mime.startsWith("text/") || /\.(txt|log|csv|tsv)$/.test(name))
    return "text";
  return null;
}

function decodeBase64Utf8(bytes: string): string | null {
  try {
    const bin = atob(bytes);
    const arr = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) {
      arr[i] = bin.charCodeAt(i);
    }
    return new TextDecoder("utf-8", { fatal: false }).decode(arr);
  } catch {
    return null;
  }
}

/**
 * Renders one chat message (user, assistant, or system) using shared
 * design-kit primitives (`MarkdownComponent`, `CodeComponent`,
 * `MatExpansionPanel`, `HitlCardComponent`), plain pre-wrapped user text,
 * inline artifact/image preview, live elapsed thinking timer and screen-reader
 * announcements, and failed-send retry.
 */
@Component({
  selector: "aqua-chat-message-bubble",
  imports: [
    AlertLineComponent,
    ChatRootCauseResultComponent,
    CodeComponent,
    HitlCardComponent,
    MarkdownComponent,
    MatButtonModule,
    MatExpansionModule,
    MatIconModule,
    MatProgressBarModule,
    MatProgressSpinnerModule,
    MatTooltipModule,
    StatusDisplayComponent,
    TextFieldModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    "(click)": "onMarkdownAreaClick($event)",
  },
  template: `
    <article
      class="bubble-wrapper"
      [attr.data-msg-id]="message().id"
      [attr.data-role]="message().role"
      [class.highlighted]="highlighted()"
    >
      @if (message().role === "system" && message().tone === "error") {
        <!-- A failure stays in the transcript as an alert on one line. -->
        <div class="aqua-alert-line aqua-alert-line-error" role="alert">
          <span class="aqua-icon-slot" aria-hidden="true">
            <mat-icon
              class="aqua-alert-line-icon"
              svgIcon="error"
              aria-hidden="true"
            />
          </span>
          <span>
            @for (seg of message().segments; track $index) {
              @if (seg.kind === "text") {
                {{ seg.text }}
              }
            }
          </span>
        </div>
      } @else if (message().role === "system") {
        <div class="system-pill" role="status">
          @for (seg of message().segments; track $index) {
            @if (seg.kind === "text") {
              <p class="system-text">{{ seg.text }}</p>
            }
          }
        </div>
      } @else if (message().role === "user") {
        <span class="aqua-sr-only">You said</span>
        <div class="user-column">
          @for (seg of message().segments; track $index) {
            @if (seg.kind === "file") {
              @let imgSrc = buildSafeImageSrc(seg.file);
              @if (imgSrc) {
                <button
                  type="button"
                  matButton="text"
                  class="image-preview-trigger"
                  [attr.aria-label]="
                    'Preview image ' + (seg.file.name || 'attachment')
                  "
                  (click)="previewFile(seg.file)"
                >
                  <img
                    class="inline-image"
                    [src]="imgSrc"
                    [alt]="seg.file.name || 'Attached image'"
                  />
                </button>
              } @else {
                <button
                  type="button"
                  matButton="outlined"
                  (click)="previewFile(seg.file)"
                >
                  <mat-icon
                    matButtonIcon
                    [svgIcon]="resolveFileIconName(seg.file.mimeType)"
                    aria-hidden="true"
                  />
                  <span class="aqua-mono">{{
                    seg.file.name || "attachment"
                  }}</span>
                </button>
              }
            } @else if (seg.kind === "text") {
              @if (editing()) {
                <div class="user-bubble user-bubble-editing">
                  <textarea
                    #editInput
                    cdkTextareaAutosize
                    cdkAutosizeMinRows="1"
                    class="edit-textarea"
                    rows="1"
                    aria-label="Edit message"
                    [value]="editDraft()"
                    (input)="onEditInput($event)"
                  ></textarea>
                </div>
                <div class="edit-actions">
                  <button type="button" matButton="text" (click)="cancelEdit()">
                    Cancel
                  </button>
                  <button
                    type="button"
                    matButton="filled"
                    [disabled]="!canSaveEdit()"
                    (click)="commitEdit()"
                  >
                    Save and send
                  </button>
                </div>
              } @else {
                <div class="user-turn">
                  <div class="user-bubble" [class.failed-bubble]="failed()">
                    <p class="user-plain-text">{{ seg.text }}</p>
                  </div>
                  <div class="user-actions">
                    <button
                      type="button"
                      mat-icon-button
                      aria-label="Edit and resend"
                      matTooltip="Edit and resend"
                      [aria-disabled]="busy()"
                      (click)="startEdit(seg.text)"
                    >
                      <mat-icon svgIcon="edit" aria-hidden="true" />
                    </button>
                    <button
                      type="button"
                      mat-icon-button
                      aria-label="Resend"
                      matTooltip="Resend"
                      [aria-disabled]="busy()"
                      (click)="requestResend()"
                    >
                      <mat-icon svgIcon="refresh" aria-hidden="true" />
                    </button>
                  </div>
                </div>
              }
            } @else if (seg.kind === "data") {
              <aqua-code [code]="formatJson(seg.data)" language="json" />
            }
          }

          @if (failed()) {
            <!-- While the message is sent again the line is away, so that
                 a second failure is a new alert; the button keeps its
                 place and the focus. -->
            <div class="failed-row">
              @if (!retrying()) {
                <aqua-alert-line message="Not sent: connection lost." />
              }
              <button
                type="button"
                matButton="outlined"
                [aria-disabled]="busy()"
                (click)="requestResend()"
              >
                @if (retrying()) {
                  <mat-spinner
                    matButtonIcon
                    class="aqua-button-spinner"
                    diameter="16"
                    strokeWidth="2"
                    aria-hidden="true"
                  />
                }
                @if (retrying()) {
                  Sending…
                } @else {
                  Try again
                }
              </button>
            </div>
          }
        </div>
      } @else {
        <span class="aqua-sr-only">AQuA replied</span>
        <div class="assistant-column">
          @for (seg of message().segments; track $index) {
            @if (seg.kind === "text") {
              <div class="assistant-text-block">
                <div class="assistant-blocks">
                  @for (block of splitMarkdown(seg.text); track $index) {
                    @if (block.kind === "code") {
                      <aqua-code
                        [code]="block.code"
                        [language]="block.language"
                      />
                    } @else {
                      <aqua-markdown
                        [markdown]="block.text"
                        [agentKey]="agentKey()"
                      />
                    }
                  }
                </div>
                @if (seg.text.trim().length > 0 && !message().pending) {
                  <div class="assistant-actions">
                    <button
                      type="button"
                      mat-icon-button
                      class="copy-text-btn"
                      [matTooltip]="
                        copiedIndex() === $index ? 'Copied' : 'Copy reply'
                      "
                      [attr.aria-label]="
                        copiedIndex() === $index ? 'Copied' : 'Copy reply'
                      "
                      (click)="copyText(seg.text, $index)"
                    >
                      <mat-icon
                        [svgIcon]="
                          copiedIndex() === $index ? 'check' : 'content_copy'
                        "
                        aria-hidden="true"
                      />
                    </button>
                  </div>
                }
              </div>
            } @else if (seg.kind === "tool") {
              <mat-expansion-panel
                class="tool-panel"
                [expanded]="shouldDefaultOpenTool(seg)"
              >
                <mat-expansion-panel-header>
                  <mat-panel-title class="tool-title aqua-kind-line">
                    <span class="aqua-icon-slot" aria-hidden="true">
                      <mat-icon
                        svgIcon="build"
                        class="aqua-kind-icon"
                        aria-hidden="true"
                      />
                    </span>
                    <!-- A tool the UI knows has a label in the words of the
                         pages; any other tool is shown by its name. -->
                    @if (findToolLabel(seg.name); as label) {
                      <span>{{ label }}</span
                      >&ngsp;
                    } @else {
                      <span class="aqua-mono">{{ seg.name }}</span
                      >&ngsp;
                    }
                  </mat-panel-title>
                  <mat-panel-description class="tool-desc">
                    @if (formatToolPreview(seg); as preview) {
                      <span class="tool-preview">{{ preview }}</span>
                    }
                    <!-- The state closes the line, as the status of a row:
                         the error icon for a diagnosis that was not
                         recorded, a check for any other call with a result,
                         the spinner and the word while it runs, the plain
                         word once the reply ended without its result. -->
                    @if (seg.hasResult && didToolFail(seg)) {
                      <span class="aqua-sr-only">Failed</span>
                      <mat-icon
                        svgIcon="error"
                        class="tool-done-icon tool-failed-icon"
                        aria-hidden="true"
                      />
                    } @else if (seg.hasResult) {
                      <span class="aqua-sr-only">Done</span>
                      <mat-icon
                        svgIcon="check_circle"
                        class="tool-done-icon"
                        aria-hidden="true"
                      />
                    } @else {
                      <aqua-status-display
                        class="tool-state"
                        [status]="
                          message().pending ? toolRunning : toolWithoutResult
                        "
                      />
                    }
                  </mat-panel-description>
                </mat-expansion-panel-header>

                <div class="tool-body">
                  @if (seg.name === rootCauseToolName) {
                    <aqua-chat-root-cause-result
                      [result]="seg.result"
                      [hasResult]="!!seg.hasResult"
                    />
                  } @else {
                    @if (findToolLabel(seg.name)) {
                      <div class="tool-section">
                        <span class="tool-section-label">Tool</span>
                        <span class="tool-name aqua-mono">{{ seg.name }}</span>
                      </div>
                    }
                    @if (seg.args) {
                      <div class="tool-section">
                        <span class="tool-section-label">Arguments</span>
                        <aqua-code
                          [code]="formatJson(seg.args)"
                          language="json"
                          size="condensed"
                        />
                      </div>
                    }
                    @if (seg.hasResult) {
                      <div class="tool-section">
                        <span class="tool-section-label">Response</span>
                        <aqua-code
                          [code]="formatJson(seg.result)"
                          language="json"
                          size="condensed"
                        />
                      </div>
                    }
                  }
                </div>
              </mat-expansion-panel>
            } @else if (seg.kind === "clarify") {
              <aqua-hitl-card
                kind="clarify"
                [callId]="seg.callId"
                [prompt]="seg.question"
                [choices]="seg.choices"
                [answer]="seg.answer"
                [disabled]="busy()"
                (respond)="hitlRespond.emit($event)"
              />
            } @else if (seg.kind === "confirmation") {
              <aqua-hitl-card
                kind="confirmation"
                [callId]="seg.callId"
                [prompt]="seg.hint"
                [originalCall]="seg.originalCall"
                [payload]="seg.payload"
                [answer]="seg.answer"
                [disabled]="busy()"
                (respond)="hitlRespond.emit($event)"
              />
            } @else if (seg.kind === "file") {
              @let imgSrc = buildSafeImageSrc(seg.file);
              @if (imgSrc) {
                <button
                  type="button"
                  matButton="text"
                  class="image-preview-trigger"
                  [attr.aria-label]="
                    'Preview image ' + (seg.file.name || 'artifact')
                  "
                  (click)="previewFile(seg.file)"
                >
                  <img
                    class="inline-image"
                    [src]="imgSrc"
                    [alt]="seg.file.name || 'Image from AQuA'"
                  />
                </button>
              } @else {
                <div class="file-actions">
                  <button
                    type="button"
                    matButton="outlined"
                    (click)="previewFile(seg.file)"
                  >
                    <mat-icon
                      matButtonIcon
                      [svgIcon]="resolveFileIconName(seg.file.mimeType)"
                      aria-hidden="true"
                    />
                    <span class="aqua-mono">{{
                      seg.file.name || seg.file.mimeType || "Preview file"
                    }}</span>
                  </button>
                  <button
                    type="button"
                    mat-icon-button
                    aria-label="Download file"
                    matTooltip="Download file"
                    (click)="downloadFile(seg.file)"
                  >
                    <mat-icon svgIcon="download" aria-hidden="true" />
                  </button>
                </div>
              }
            } @else if (seg.kind === "data") {
              <aqua-code [code]="formatJson(seg.data)" language="json" />
            }
          }

          @if (message().pending && message().segments.length === 0) {
            <div class="thinking-row" role="status" aria-live="polite">
              <mat-icon
                svgIcon="auto_awesome"
                class="thinking-icon"
                aria-hidden="true"
              />
              <span class="aqua-shimmer-status">
                Thinking…
                @if (elapsedSec() > 0) {
                  <span class="aqua-tabular">{{ elapsedLabel() }}</span>
                }
              </span>
            </div>
          } @else if (message().pending) {
            <mat-progress-bar
              mode="indeterminate"
              aria-label="AQuA is replying"
            />
          } @else if (timestampLabel(); as ts) {
            <span class="timestamp">{{ ts }}</span>
          }
        </div>
      }
    </article>
  `,
  styles: `
    .bubble-wrapper {
      display: flex;
      flex-direction: column;
      width: 100%;
      max-width: 720px;
      margin: 0 auto;
      border-radius: var(--mat-sys-corner-large);
      transition: background-color var(--app-duration-fast)
        var(--app-easing-standard);
    }

    /* The band of the found message reaches 8px around it as an outline in
       the fill of the band, which takes no room: the message does not move
       when it is found. */
    .bubble-wrapper.highlighted {
      background-color: var(--mat-sys-primary-container);
      outline: var(--app-space-s) solid var(--mat-sys-primary-container);
    }

    .system-pill {
      align-self: center;
      padding: var(--app-space-xs) var(--app-space-l);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface-variant);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .system-pill {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .system-text {
      margin: 0;
    }

    .user-column {
      display: flex;
      flex-direction: column;
      align-items: flex-end;
    }

    /* The bubble with its actions under it, both against the end edge. */
    .user-turn {
      display: flex;
      flex-direction: column;
      align-items: flex-end;
      max-width: 85%;
    }

    .user-bubble {
      max-width: 100%;
      padding: var(--app-space-m) var(--app-space-xl);
      border-radius: var(--app-radius-large-max);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface);
      font-size: var(--mat-sys-body-large-size);
      font-weight: var(--mat-sys-body-large-weight);
      line-height: var(--mat-sys-body-large-line-height);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .user-bubble {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .failed-bubble {
      border: var(--app-border-width) solid var(--app-status-error-text);
      padding: calc(var(--app-space-m) - var(--app-border-width))
        calc(var(--app-space-xl) - var(--app-border-width));
    }

    .user-plain-text {
      margin: 0;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      font-variant-ligatures: none;
    }

    /* Hidden with opacity, never display, so the buttons stay focusable. */
    .user-actions {
      display: flex;
      align-items: center;
      padding-block: var(--app-space-xs);
      opacity: 0;
      transition: opacity var(--app-duration-fast) var(--app-easing-standard);
    }

    .user-turn:hover .user-actions,
    .user-turn:has(:focus-visible) .user-actions {
      opacity: 1;
    }

    /* The action rows use 32px buttons with 20px glyphs. */
    .user-actions,
    .assistant-actions {
      --mat-icon-button-state-layer-size: 32px;
      --mat-icon-button-icon-size: var(--app-icon-m-size);
    }

    .failed-row {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-s);
    }

    /* While editing, the bubble fills the column on the page surface with an
       accent hairline; the padding gives the border's width back. */
    .user-bubble-editing {
      width: 100%;
      border: var(--app-border-width) solid var(--mat-sys-secondary);
      padding: calc(var(--app-space-m) - var(--app-border-width))
        calc(var(--app-space-xl) - var(--app-border-width));
      background-color: var(--app-canvas-surface);
    }

    .edit-textarea {
      display: block;
      width: 100%;
      margin: 0;
      padding: 0;
      resize: none;
      overflow: hidden;
      border: 0;
      background: transparent;
      color: var(--mat-sys-on-surface);
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-large-size);
      font-weight: var(--mat-sys-body-large-weight);
      line-height: var(--mat-sys-body-large-line-height);
      letter-spacing: 0;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      font-variant-ligatures: none;
      outline: none;
    }

    .edit-actions {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
      margin-block-start: var(--app-space-s);
    }

    .assistant-column {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: var(--app-space-l);
      width: 100%;
    }

    .assistant-text-block {
      width: 100%;
    }

    .assistant-blocks {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
    }

    .assistant-actions {
      display: flex;
      align-items: center;
      padding-block: var(--app-space-xs);
    }

    @media (hover: none) {
      .user-actions {
        opacity: 1;
      }
    }

    /* As wide as the column of the messages, its border inside. */
    .tool-panel {
      box-sizing: border-box;
      width: 100%;
      border-radius: var(--mat-sys-corner-large);
      box-shadow: var(--app-card-ring);
    }

    /* A kind line: the icon of a tool 4px before its name. */
    .tool-title {
      display: inline-flex;
      align-items: baseline;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    /* The preview and the state of a tool call stand at the end of the
       header and take the room the name leaves. The selector names the
       panel, so it outranks the shared header rule whatever the order of
       the two style sheets. */
    .tool-panel .tool-desc {
      display: inline-flex;
      flex: 1 1 0;
      flex-wrap: nowrap;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
      min-width: 0;
    }

    .tool-preview {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .tool-done-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      color: var(--app-positive);
      flex-shrink: 0;
    }

    .tool-done-icon.tool-failed-icon {
      color: var(--mat-sys-error);
    }

    .tool-state {
      flex-shrink: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .tool-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .tool-section {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .tool-name {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .tool-section-label {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .image-preview-trigger {
      padding: 0;
      height: auto;
      border-radius: var(--mat-sys-corner-extra-large);
      overflow: hidden;
    }

    .inline-image {
      display: block;
      max-width: min(420px, 100%);
      max-height: 320px;
      border-radius: var(--mat-sys-corner-extra-large);
      object-fit: contain;
    }

    .file-actions {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
    }

    /* The working line: a 20px mark and the text in the reply's own face. */
    .thinking-row {
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
      font-size: var(--mat-sys-body-large-size);
      font-weight: var(--mat-sys-body-large-weight);
      line-height: var(--mat-sys-body-large-line-height);
      color: var(--mat-sys-on-surface);
    }

    .thinking-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      flex: none;
      color: var(--mat-sys-on-surface);
    }

    .timestamp {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }
  `,
})
export class ChatMessageBubbleComponent {
  private readonly clipboard = inject(Clipboard);
  private readonly dialog = inject(MatDialog);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly destroyRef = inject(DestroyRef);

  readonly message = input.required<ChatMessage>();
  readonly agentKey = input<AgentKey>(undefined);
  readonly busy = input<boolean>(false);
  readonly failed = input<boolean>(false);
  /** True while `Try again` sends this message again. */
  readonly retrying = input<boolean>(false);
  readonly highlighted = input<boolean>(false);

  readonly hitlRespond = output<HitlResponseEvent>();
  readonly resend = output<ChatMessage>();
  readonly editAndResend = output<{ message: ChatMessage; text: string }>();

  readonly rootCauseToolName = RECORD_ROOT_CAUSE_TOOL;
  /** The state of a tool call without a result: while the reply runs, and
   *  once it ended. The page knows only that no response came: the reply was
   *  stopped, or the connection was lost, and the tool may have run. */
  readonly toolRunning: StatusDisplay = {
    key: "running",
    label: "Running",
    presentation: "working",
  };
  readonly toolWithoutResult: StatusDisplay = {
    key: "no-result",
    label: "No response",
    presentation: "plain",
  };
  readonly editing = signal(false);
  readonly editDraft = signal("");
  readonly copiedIndex = signal<number | null>(null);
  readonly elapsedSec = signal(0);
  readonly elapsedLabel = computed(() => formatAquaDuration(this.elapsedSec()));
  private readonly clockTick = signal(Date.now());
  private readonly editInput =
    viewChild<ElementRef<HTMLTextAreaElement>>("editInput");
  private copyResetTimer: ReturnType<typeof setTimeout> | null = null;

  readonly canSaveEdit = computed(
    () => !this.busy() && this.editDraft().trim().length > 0,
  );

  readonly timestampLabel = computed<string | null>(() => {
    this.clockTick();
    const ts = this.message().createdAt;
    if (ts < 1_000_000_000_000) return null;
    return formatAquaDate(ts);
  });

  constructor() {
    // Live relative timestamp ticker and thinking elapsed timer.
    const minuteTimer = setInterval(() => {
      this.clockTick.set(Date.now());
    }, 60_000);

    effect(() => {
      if (!this.editing()) return;
      const el = this.editInput()?.nativeElement;
      if (el) {
        el.focus();
      }
    });

    effect((onCleanup) => {
      if (!this.message().pending) {
        this.elapsedSec.set(0);
        return;
      }
      const started = Date.now();
      const timer = setInterval(() => {
        this.elapsedSec.set(Math.floor((Date.now() - started) / 1000));
      }, 1000);
      onCleanup(() => clearInterval(timer));
    });

    this.destroyRef.onDestroy(() => {
      clearInterval(minuteTimer);
      if (this.copyResetTimer !== null) clearTimeout(this.copyResetTimer);
    });
  }

  splitMarkdown(text: string): MarkdownBlockPart[] {
    return splitMarkdownCodeBlocks(text);
  }

  onMarkdownAreaClick(event: MouseEvent): void {
    const target = event.target as HTMLElement | null;
    if (target?.tagName !== "IMG" || !target.closest(".assistant-text-block")) {
      return;
    }
    const img = target as HTMLImageElement;
    const src = img.getAttribute("src");
    if (!src) return;
    const name = img.alt?.trim() || "Image";
    this.dialog.open<FilePreviewDialogComponent, FilePreviewData>(
      FilePreviewDialogComponent,
      {
        maxWidth: "860px",
        width: "min(860px, 94vw)",
        data: {
          name,
          imageSrc: src,
          rawFile: { uri: src, name },
        },
      },
    );
  }

  findToolLabel(name: string): string | null {
    return findToolLabel(name);
  }

  shouldDefaultOpenTool(seg: ToolSegment): boolean {
    return seg.name === RECORD_ROOT_CAUSE_TOOL;
  }

  /** A diagnosis that was not recorded is a call that failed: its header
   *  has the error mark, as its body has the error line. */
  didToolFail(seg: ToolSegment): boolean {
    if (seg.name !== RECORD_ROOT_CAUSE_TOOL) return false;
    const result = seg.result;
    if (!result || typeof result !== "object") return false;
    const payload = result as { recorded?: boolean; error?: unknown };
    return Boolean(payload.error) || payload.recorded === false;
  }

  formatToolPreview(seg: ToolSegment): string {
    if (seg.name === RECORD_ROOT_CAUSE_TOOL) {
      return formatRootCausePreview(seg.args);
    }
    const keys = Object.keys(seg.args ?? {});
    if (keys.length === 0) return "";
    const first = keys[0];
    const val = seg.args?.[first];
    if (typeof val === "string") {
      const compact = val.replace(/\s+/g, " ").trim();
      return compact.length > 60 ? `${compact.slice(0, 57)}…` : compact;
    }
    return `${keys.length} argument${keys.length === 1 ? "" : "s"}`;
  }

  formatJson(value: unknown): string {
    if (typeof value === "string") return value;
    try {
      return JSON.stringify(value, null, 2);
    } catch {
      return String(value);
    }
  }

  buildSafeImageSrc(file: FileSegmentData): string | null {
    return buildSafeFileImageSrc(file);
  }

  resolveFileIconName(mimeType: string | undefined): string {
    return resolveFileIcon(mimeType ?? "");
  }

  previewFile(file: FileSegmentData): void {
    const imageSrc = buildSafeFileImageSrc(file);
    const language = inferTextLanguage(file);
    // An empty file has bytes too: an empty text, not a type without a
    // preview.
    const textContent =
      !imageSrc && language && typeof file.bytes === "string"
        ? decodeBase64Utf8(file.bytes)
        : null;
    this.dialog.open<FilePreviewDialogComponent, FilePreviewData>(
      FilePreviewDialogComponent,
      {
        maxWidth: "860px",
        width: "min(860px, 94vw)",
        data: {
          name: file.name || file.mimeType || "Attachment",
          mimeType: file.mimeType,
          imageSrc,
          textContent,
          language,
          rawFile: file,
        },
      },
    );
  }

  downloadFile(file: FileSegmentData): void {
    downloadFileSegment(file);
  }

  /** Asks the page to send the message again. While a reply runs the
   *  buttons keep the focus and do nothing. */
  requestResend(): void {
    if (this.busy()) return;
    this.resend.emit(this.message());
  }

  startEdit(initialText: string): void {
    if (this.busy()) return;
    this.editDraft.set(initialText);
    this.editing.set(true);
  }

  onEditInput(event: Event): void {
    const target = event.target as HTMLTextAreaElement | null;
    this.editDraft.set(target?.value ?? "");
  }

  cancelEdit(): void {
    this.editing.set(false);
  }

  commitEdit(): void {
    const next = this.editDraft().trim();
    if (!next) return;
    this.editing.set(false);
    this.editAndResend.emit({ message: this.message(), text: next });
  }

  copyText(text: string, index: number): void {
    const ok = this.clipboard.copy(text);
    if (!ok) {
      this.notifications.notifyFailure("Couldn't copy the reply");
      return;
    }
    this.copiedIndex.set(index);
    void this.liveAnnouncer.announce("Reply copied");
    if (this.copyResetTimer !== null) clearTimeout(this.copyResetTimer);
    this.copyResetTimer = setTimeout(() => {
      this.copiedIndex.set(null);
      this.copyResetTimer = null;
    }, 1800);
  }
}
