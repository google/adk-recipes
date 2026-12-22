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

import { type Part, type Task, TaskState } from "@a2a-js/sdk";
import { LiveAnnouncer } from "@angular/cdk/a11y";
import { BreakpointObserver } from "@angular/cdk/layout";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  effect,
  HostListener,
  Injector,
  inject,
  signal,
  untracked,
  viewChild,
} from "@angular/core";
import { takeUntilDestroyed } from "@angular/core/rxjs-interop";
import { FormsModule } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatMenuModule } from "@angular/material/menu";
import { MatTooltipModule } from "@angular/material/tooltip";
import { ActivatedRoute, Router } from "@angular/router";
import { combineLatest } from "rxjs";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { ChatContextsService } from "../../data/chat-contexts.service";
import { QueryCache } from "../../data/query-cache";
import { ConfirmDialogService } from "../../design/confirm-dialog.component";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import { StatusDisplayComponent } from "../../design/status-display.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import type { ConfirmationItem, HorizonClient } from "../../lib/a2a-client";
import { makeFileBytesPart } from "../../lib/a2a-part";
import {
  buildConversationTitle,
  forgetConversation,
  listConversations,
  rememberConversation,
  rememberTask,
  renameConversation,
} from "../../lib/aqua-conversations";
import { buildAgentScope, HttpError } from "../../lib/aqua-types";
import {
  appendPartsToSegments,
  reopenHitlSegments,
  resolveHitlSegments,
  resolveToolResults,
} from "../../lib/chat-segments";
import type { ChatMessage, MessageSegment } from "../../lib/chat-types";
import { compressImageFile } from "../../lib/compress-image";
import { joinList } from "../../lib/cron";
import { loadDraft, saveDraft } from "../../lib/draft-store";
import { downloadConversation } from "../../lib/export-conversation";
import { formatActionFailure } from "../../lib/failure";
import { formatNounCount } from "../../lib/formatters";
import {
  buildReplyFailureId,
  extractParts,
  extractTaskFailure,
  extractTaskId,
  formatReplyFailure,
  isFinal,
} from "../../lib/horizon-events";
import {
  buildTaskList,
  type HorizonTaskSummary,
  isTerminalTaskStatus,
  listRecordedTasks,
} from "../../lib/horizon-tasks";
import { isImeComposing } from "../../lib/ime";
import { isResubscribeInactiveError } from "../../lib/is-resubscribe-inactive-error";
import { isTransportError } from "../../lib/is-transport-error";
import {
  forgetDeletedChat,
  forgetLastChat,
  readLastChat,
  rememberLastChat,
} from "../../lib/last-chat";
import { isAuthoritativeContextList } from "../../lib/lha-contexts";
import { mergeHistoryWithLive } from "../../lib/merge-history-with-live";
import { newId } from "../../lib/new-id";
import type { StatusDisplay } from "../../lib/status-display";
import { getTaskHistoryCache } from "../../lib/task-history-cache";
import {
  resolveHitlAcrossTasks,
  resolveToolResultsAcrossTasks,
  taskToChatMessages,
} from "../../lib/task-to-segments";
import { formatBytes, formatSizeLimit, shortenId } from "../../lib/utils";
import type { HitlResponseEvent } from "../../shared/hitl-card.component";
import { ChatComposerComponent } from "./chat-composer.component";
import { ChatFindBarComponent } from "./chat-find-bar.component";
import { ChatMessageBubbleComponent } from "./chat-message-bubble.component";
import {
  buildChatReadFailure,
  buildSafeImagePreview,
  CHAT_CLIENT_FACTORY,
  countRecordedRootCauses,
  describeChatFailureCause,
  fileSegmentToPart,
  fileToBase64,
  formatTooLargeFailure,
  type InputAttachment,
  isPayloadTooLargeError,
  MAX_ATTACHMENT_BYTES,
  type QueuedMessage,
  STARTER_PROMPTS,
} from "./chat-models";
import { ChatSessionLostBannerComponent } from "./chat-session-lost-banner.component";

const STALE_TASK_RETRY_MS = 1_500;
const STALE_TASK_MAX_RETRIES = 6;
const STICKY_BOTTOM_THRESHOLD_PX = 120;

interface PresetTurnIds {
  user: string;
  assistant: string;
  createdAt: number;
}

/** The id of the line under cards whose answer was not sent: one line,
 *  which leaves when a card is answered again. */
const CARD_ANSWER_NOT_SENT_ID = "card-answer-not-sent";

function isUnsettledTask(task: Task): boolean {
  const state = task.status?.state;
  return (
    state === TaskState.TASK_STATE_SUBMITTED ||
    state === TaskState.TASK_STATE_WORKING
  );
}

function isMissingContextStoreError(err: unknown): boolean {
  return err instanceof HttpError && (err.status === 404 || err.status === 501);
}

/**
 * Full A2A diagnostic chat workspace (`/c`) built on the shared design
 * primitives, paired with the unified chat list in the navigation rail:
 * per-chat state isolation, resilient local storage, sticky-bottom
 * scroll with Jump-to-bottom, single drop target, bounded resubscription,
 * non-destructive transport recovery, batched approval confirmation, and
 * confirmed server delete.
 */
@Component({
  selector: "aqua-chat-page",
  imports: [
    ChatComposerComponent,
    ChatFindBarComponent,
    ChatMessageBubbleComponent,
    ChatSessionLostBannerComponent,
    EmptyStateComponent,
    ErrorStateComponent,
    FormsModule,
    MatButtonModule,
    MatIconModule,
    MatMenuModule,
    MatTooltipModule,
    StatusDisplayComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="chat-layout"
      (dragover)="onContainerDragOver($event)"
      (dragleave)="onContainerDragLeave($event)"
      (drop)="onContainerDrop($event)"
    >
      @if (dragOver()) {
        <div class="page-drop-overlay" aria-hidden="true">
          <mat-icon svgIcon="upload" class="drop-icon" aria-hidden="true" />
          <span>Drop files to attach</span>
        </div>
      }

      <div class="chat-main">
        <header class="chat-header">
          <div class="header-left">

            @if (unknownConversation()) {
              <h1 class="chat-title">Chat not found</h1>
            } @else if (activeTitle(); as title) {
              @if (renaming()) {
                <form class="rename-form" (ngSubmit)="commitRename()">
                  <input
                    #renameInput
                    type="text"
                    class="rename-input"
                    aria-label="Chat title"
                    name="conversationTitle"
                    maxlength="80"
                    [value]="renameDraft()"
                    (input)="onRenameInput($event)"
                    (keydown.escape)="onRenameEscape($event)"
                  />
                  <button
                    type="submit"
                    mat-icon-button
                    aria-label="Save title"
                    matTooltip="Save title"
                    [disabled]="!renameDraft().trim()"
                  >
                    <mat-icon svgIcon="check" aria-hidden="true" />
                  </button>
                  <button
                    type="button"
                    mat-icon-button
                    aria-label="Cancel rename"
                    matTooltip="Cancel rename"
                    (click)="cancelRename()"
                  >
                    <mat-icon svgIcon="close" aria-hidden="true" />
                  </button>
                </form>
              } @else {
                <h1 class="chat-title" [matTooltip]="title">{{ title }}</h1>
                @if (activeContextId() && !isCompactHeader()) {
                  <button
                    #renameTrigger
                    type="button"
                    mat-icon-button
                    class="header-fixed-btn"
                    aria-label="Rename chat"
                    matTooltip="Rename chat"
                    (click)="startRename(title)"
                  >
                    <mat-icon svgIcon="edit" aria-hidden="true" />
                  </button>
                  <button
                    type="button"
                    mat-icon-button
                    class="header-fixed-btn"
                    aria-label="Delete chat"
                    matTooltip="Delete chat"
                    (click)="confirmDelete()"
                  >
                    <mat-icon svgIcon="delete" aria-hidden="true" />
                  </button>
                }
              }
            } @else {
              <h1 class="chat-title">New chat</h1>
            }
          </div>

          <div class="header-right">
            <aqua-status-display [status]="chatStatus()" />

            @if (!isCompactHeader()) {
              @if (displayMessages().length > 0) {
                <button
                  #findTrigger
                  type="button"
                  mat-icon-button
                  aria-label="Find in chat"
                  matTooltip="Find in chat (Ctrl+F)"
                  (click)="openFind()"
                >
                  <mat-icon svgIcon="search" aria-hidden="true" />
                </button>

                <button
                  type="button"
                  mat-icon-button
                  aria-label="Export chat"
                  matTooltip="Export chat"
                  [matMenuTriggerFor]="exportMenu"
                >
                  <mat-icon svgIcon="download" aria-hidden="true" />
                </button>
                <mat-menu #exportMenu="matMenu">
                  <button
                    type="button"
                    mat-menu-item
                    (click)="exportAs('markdown')"
                  >
                    <mat-icon svgIcon="description" aria-hidden="true" />
                    <span>Export as Markdown</span>
                  </button>
                  <button
                    type="button"
                    mat-menu-item
                    (click)="exportAs('json')"
                  >
                    <mat-icon svgIcon="code" aria-hidden="true" />
                    <span>Export as JSON</span>
                  </button>
                </mat-menu>
              }
            } @else if (
              !renaming() &&
              !unknownConversation() &&
              (activeContextId() || displayMessages().length > 0)
            ) {
              <button
                #mobileActionsTrigger
                type="button"
                mat-icon-button
                aria-label="More actions"
                matTooltip="More actions"
                [matMenuTriggerFor]="mobileActionsMenu"
              >
                <mat-icon svgIcon="more_vert" aria-hidden="true" />
              </button>
              <mat-menu #mobileActionsMenu="matMenu">
                @if (displayMessages().length > 0) {
                  <button type="button" mat-menu-item (click)="openFind()">
                    <mat-icon svgIcon="search" aria-hidden="true" />
                    <span>Find in chat</span>
                  </button>
                  <button
                    type="button"
                    mat-menu-item
                    (click)="exportAs('markdown')"
                  >
                    <mat-icon svgIcon="description" aria-hidden="true" />
                    <span>Export as Markdown</span>
                  </button>
                  <button
                    type="button"
                    mat-menu-item
                    (click)="exportAs('json')"
                  >
                    <mat-icon svgIcon="code" aria-hidden="true" />
                    <span>Export as JSON</span>
                  </button>
                }
                @if (activeContextId()) {
                  @if (activeTitle(); as mobileTitle) {
                    <button
                      type="button"
                      mat-menu-item
                      (click)="startRename(mobileTitle)"
                    >
                      <mat-icon svgIcon="edit" aria-hidden="true" />
                      <span>Rename chat</span>
                    </button>
                  }
                  <button
                    type="button"
                    mat-menu-item
                    (click)="confirmDelete()"
                  >
                    <mat-icon svgIcon="delete" aria-hidden="true" />
                    <span>Delete chat</span>
                  </button>
                }
              </mat-menu>
            }
          </div>
        </header>

        @if (headerError(); as hErr) {
          <p class="aqua-alert-line aqua-alert-line-error" role="alert">
            <span class="aqua-icon-slot" aria-hidden="true">
              <mat-icon
                class="aqua-alert-line-icon"
                svgIcon="error"
                aria-hidden="true"
              />
            </span>
            <span>{{ hErr }}</span>
          </p>
        }

        @if (sessionLost()) {
          <aqua-chat-session-lost-banner (reconnected)="reconnect()" />
        }

        @if (bootError(); as err) {
          <aqua-error-state
            leadIn="Couldn't connect to the chat"
            placement="page"
            [error]="err"
            (retry)="reconnect()"
          />
        }

        @if (unknownConversation()) {
          <section class="unknown-pane" aria-label="Chat not found">
            <aqua-empty-state
              heading="Chat not found"
              [description]="unknownChatDescription()"
              icon="chat"
            >
              <button
                aquaEmptyActions
                type="button"
                matButton="tonal"
                (click)="startNewChat()"
              >
                Start a new chat
              </button>
            </aqua-empty-state>
          </section>
        } @else if (showWelcome()) {
          <section class="welcome-pane" aria-label="Start a chat">
            <div class="welcome-hero">
              <mat-icon
                svgIcon="auto_awesome"
                class="hero-icon"
                aria-hidden="true"
              />
              <h2 class="welcome-heading">What can AQuA help diagnose?</h2>
              <p class="welcome-copy">
                Ask about insights, diagnose one, start an investigation or
                change the goal of
                @if (agentContext.shownKey(); as agentKey) {
                  <span class="agent-name">{{ agentKey }}</span
                  >.
                } @else {
                  your agent.
                }
              </p>
            </div>

            <div
              class="starter-grid"
              role="group"
              aria-label="Suggested prompts"
            >
              @for (prompt of starterPrompts; track prompt.label) {
                <button
                  type="button"
                  matButton="tonal"
                  class="starter-card"
                  [disabled]="!clientReady()"
                  (click)="handleSend(prompt.label)"
                >
                  <mat-icon
                    matButtonIcon
                    [svgIcon]="prompt.icon"
                    aria-hidden="true"
                  />
                  <span>{{ prompt.label }}</span>
                </button>
              }
            </div>
          </section>
        } @else {
          @if (findOpen()) {
            <aqua-chat-find-bar
              [messages]="displayMessages()"
              [focusSignal]="findFocusSignal()"
              (activeMatchChange)="onFindActiveMatch($event)"
              (closed)="closeFind(true)"
            />
          }

          <div class="transcript-shell">
            <div
              #transcriptEl
              class="transcript"
              role="log"
              aria-label="Chat messages"
              aria-live="off"
              (scroll)="onTranscriptScroll()"
            >
              @if (
                (historyLoading() || awaitingServerHistory()) &&
                displayMessages().length === 0
              ) {
                <p class="transcript-column aqua-empty-line" role="status">
                  Loading the chat…
                </p>
              }

              @if (historyError(); as err) {
                <aqua-error-state
                  class="transcript-column"
                  placement="page"
                  leadIn="Couldn't load the chat"
                  [error]="err"
                  (retry)="retryHistory()"
                />
              }

              @for (msg of displayMessages(); track msg.id) {
                <aqua-chat-message-bubble
                  [message]="msg"
                  [agentKey]="agentContext.agentKey()"
                  [busy]="turnActive()"
                  [failed]="failedMessageIds().has(msg.id)"
                  [retrying]="retryingMessageId() === msg.id"
                  [highlighted]="findHighlightId() === msg.id"
                  (hitlRespond)="handleHitlRespond($event)"
                  (resend)="handleResend($event)"
                  (editAndResend)="
                    handleEditAndResend($event.message, $event.text)
                  "
                />
              }
            </div>

            @if (!stickToBottom() && displayMessages().length > 0) {
              <button
                type="button"
                matButton="tonal"
                class="jump-bottom-btn"
                aria-label="Jump to bottom"
                (click)="jumpToBottom()"
              >
                <mat-icon
                  matButtonIcon
                  svgIcon="keyboard_arrow_down"
                  aria-hidden="true"
                />
                <span>Jump to bottom</span>
              </button>
            }
          </div>
        }

        @if (!unknownConversation()) {
          <footer class="composer-footer">
            <aqua-chat-composer
              #composer
              [value]="draft()"
              [disabled]="!clientReady() && !turnActive()"
              [busy]="turnActive()"
              [attachments]="attachments()"
              [attachmentError]="attachmentError()"
              [queued]="queuedLabels()"
              (valueChange)="onDraftChange($event)"
              (sendMessage)="handleSend($event, { clearDraft: true })"
              (stopStream)="handleStop()"
              (addFiles)="addFiles($event)"
              (removeAttachment)="removeAttachment($event)"
              (removeQueued)="removeQueued($event)"
            />
          </footer>
        }
      </div>
    </div>
  `,
  styles: `
    :host {
      display: block;
      height: calc(100dvh - var(--app-space-l) - var(--app-space-xxxl));
      min-height: 400px;
    }

    .chat-layout {
      position: relative;
      display: flex;
      height: 100%;
      width: 100%;
      max-width: 1240px;
      margin: 0 auto;
      min-width: 0;
    }

    .chat-main {
      flex: 1;
      min-width: 0;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      height: 100%;
    }

    /* Layered entrance matching PageFrameComponent: the header and body
       fade and rise in turn, or fade together under reduced motion. */
    @media (prefers-reduced-motion: no-preference) {
      .chat-main > .chat-header,
      .chat-main > .welcome-pane,
      .chat-main > .transcript-shell,
      .chat-main > .unknown-pane {
        animation: aqua-motion-rise var(--app-motion-duration-medium)
          var(--app-motion-easing-standard) backwards;
      }

      .chat-main > .welcome-pane,
      .chat-main > .transcript-shell,
      .chat-main > .unknown-pane {
        animation-delay: var(--app-motion-stagger);
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .chat-main > .chat-header,
      .chat-main > .welcome-pane,
      .chat-main > .transcript-shell,
      .chat-main > .unknown-pane {
        animation: aqua-motion-fade-in var(--app-motion-duration-fast)
          var(--app-easing-linear) backwards;
      }
    }

    .page-drop-overlay {
      position: absolute;
      inset: 0;
      z-index: 20;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 2px;
      border-radius: var(--app-radius-extra-large-increased);
      border: var(--app-border-width) dashed var(--mat-sys-secondary);
      background-color: color-mix(
        in srgb,
        var(--app-accent-fixed) 13%,
        transparent
      );
      backdrop-filter: blur(12px);
      color: var(--app-status-info-text);
      font-size: var(--mat-sys-body-small-size);
      font-weight: var(--mat-sys-body-small-weight);
      line-height: var(--mat-sys-body-small-line-height);
      text-align: center;
      pointer-events: none;
    }

    .drop-icon {
      width: var(--app-icon-l-size);
      height: var(--app-icon-l-size);
      color: var(--app-accent-fixed);
    }

    /* Frameless header matching PageFrameComponent: headline-m on the canvas
       with no separating rule under the title. */
    .chat-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-m);
      min-height: var(--app-icon-button-small-size);
      flex-shrink: 0;
      min-width: 0;
      max-width: 100%;
    }

    .header-left,
    .header-right {
      display: flex;
      align-items: center;
      gap: var(--app-space-xs);
      min-width: 0;
    }

    .header-left {
      flex: 1 1 auto;
      overflow: hidden;
    }

    .header-right {
      flex-shrink: 0;
    }

    .header-fixed-btn {
      flex-shrink: 0;
    }

    .chat-title {
      margin: 0;
      min-width: 0;
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-headline-medium-size);
      line-height: var(--mat-sys-headline-medium-line-height);
      font-weight: var(--mat-sys-headline-medium-weight);
      letter-spacing: var(--mat-sys-headline-medium-tracking);
      font-variation-settings: var(--app-axes-headline-m);
      color: var(--mat-sys-on-surface);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .rename-form {
      display: flex;
      align-items: center;
      gap: var(--app-space-xs);
      flex: 1 1 auto;
      min-width: 0;
    }

    .rename-input {
      flex: 1 1 auto;
      min-width: 0;
      width: 220px;
      max-width: 320px;
      height: 36px;
      padding: var(--app-space-s) var(--app-space-l);
      border-radius: var(--mat-sys-corner-full);
      border: var(--app-border-width) solid var(--mat-sys-outline);
      background-color: transparent;
      color: var(--mat-sys-on-surface);
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-body-medium-weight);
      line-height: var(--mat-sys-body-medium-line-height);
      transition: border-color var(--app-duration-fast)
        var(--app-easing-standard);
    }

    /* A compact text field in the form of the search field: hover and focus
       darken the hairline; a second ring would double the edge. */
    .rename-input:hover,
    .rename-input:focus,
    .rename-input:focus-visible {
      outline: 0;
      border-color: var(--mat-sys-on-surface-variant);
    }

    .unknown-pane {
      flex: 1;
      display: flex;
      align-items: center;
      justify-content: center;
    }

    /* Under a snackbar that stays the pane ends one snackbar higher, as
       the transcript does, so that the last prompt stands clear of it. */
    .welcome-pane {
      flex: 1;
      overflow-y: auto;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: var(--app-space-xxl);
      padding: var(--app-space-xxl) var(--app-space-m)
        calc(var(--app-space-xxl) + var(--app-snackbar-room));
      scroll-padding-bottom: calc(
        var(--app-space-l) + var(--app-snackbar-room)
      );
    }

    .welcome-hero {
      display: flex;
      flex-direction: column;
      align-items: center;
      text-align: center;
      gap: var(--app-space-s);
      max-width: 560px;
    }

    /* The icon, the heading and the text of the centered empty state. */
    .hero-icon {
      width: var(--app-icon-xl-size);
      height: var(--app-icon-xl-size);
      margin-bottom: var(--app-space-xs);
      color: var(--mat-sys-on-surface-variant);
    }

    .welcome-heading {
      margin: 0;
      font-size: var(--mat-sys-title-medium-size);
      line-height: var(--mat-sys-title-medium-line-height);
      font-weight: var(--mat-sys-title-medium-weight);
      color: var(--mat-sys-on-surface);
    }

    .welcome-copy {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .agent-name {
      color: var(--mat-sys-on-surface);
      font-weight: var(--mat-sys-title-small-weight);
    }

    /* Suggested prompts: a wrapping row of pills, 8px apart. */
    .starter-grid {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: center;
      gap: var(--app-space-s);
      width: 100%;
      max-width: 720px;
    }

    /* A long prompt stays inside a narrow column instead of widening it,
       and its pill grows with a second line. */
    .starter-card {
      max-width: 100%;
      height: auto;
      min-height: var(--app-button-height-small);
      padding-block: var(--app-space-s);
      text-align: start;
    }

    .transcript-shell {
      position: relative;
      flex: 1;
      min-height: 0;
      display: flex;
      flex-direction: column;
    }

    /* Positioned, so what is placed out of the flow inside a message (its
       label for a screen reader) scrolls with the messages and does not
       make the document higher than the window. The scroll padding keeps
       the ring of a focused control clear of the edges of the box. Under a
       snackbar that stays the box ends one snackbar higher, so that the
       actions of the last message can be scrolled clear of it. */
    .transcript {
      position: relative;
      flex: 1;
      min-height: 0;
      overflow-y: auto;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxxl);
      padding: var(--app-space-xxl) var(--app-space-s)
        calc(var(--app-space-xxxl) + var(--app-snackbar-room));
      scroll-padding-block: var(--app-space-l)
        calc(var(--app-space-l) + var(--app-snackbar-room));
      overflow-anchor: none;
      /* Softly dissolve scrolled messages at the top and bottom edges instead
         of hard-clipping text against a frameless header or composer. */
      mask-image: linear-gradient(
        to bottom,
        transparent 0,
        black var(--app-space-xl),
        black calc(100% - var(--app-space-l)),
        transparent 100%
      );
    }

    @media (forced-colors: active) {
      .transcript {
        mask-image: none;
      }
    }

    /* A line or a block that stands for the messages has their column. */
    .transcript-column {
      display: block;
      box-sizing: border-box;
      width: 100%;
      max-width: 720px;
      margin-inline: auto;
    }

    /* A float over the transcript, as the find bar: the bright surface
       with the shadow of a float, not an accent fill. It stands over a
       snackbar that stays. */
    .jump-bottom-btn {
      --mat-button-tonal-container-color: var(--mat-sys-surface-bright);

      position: absolute;
      bottom: calc(var(--app-space-m) + var(--app-snackbar-room));
      left: 50%;
      transform: translateX(-50%);
      z-index: 5;
      box-shadow: var(--mat-sys-level2);
    }

    /* The side inset of the transcript, so the composer and the messages
       share their edges at every width. */
    .composer-footer {
      flex-shrink: 0;
      padding: var(--app-space-xs) var(--app-space-s) 0;
    }

    @media (max-width: 599px) {
      :host {
        height: calc(100dvh - 64px - 2 * var(--app-space-l));
        min-height: 320px;
      }

      .chat-header {
        gap: var(--app-space-xs);
      }

      .rename-input {
        width: 100%;
      }
    }
  `,
})
export class ChatPageComponent {
  readonly agentContext = inject(AgentContext);
  private readonly chatContexts = inject(ChatContextsService);
  private readonly breakpoints = inject(BreakpointObserver);
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly confirmDialog = inject(ConfirmDialogService);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly destroyRef = inject(DestroyRef);
  private readonly injector = inject(Injector);
  private readonly clientFactory = inject(CHAT_CLIENT_FACTORY);

  readonly starterPrompts = STARTER_PROMPTS;

  private readonly transcriptEl =
    viewChild<ElementRef<HTMLDivElement>>("transcriptEl");
  private readonly composer = viewChild<ChatComposerComponent>("composer");
  private readonly composerBox = viewChild("composer", {
    read: ElementRef<HTMLElement>,
  });
  private readonly findTrigger = viewChild("findTrigger", {
    read: ElementRef,
  });
  private readonly renameTrigger = viewChild("renameTrigger", {
    read: ElementRef,
  });
  private readonly mobileActionsTrigger = viewChild("mobileActionsTrigger", {
    read: ElementRef,
  });
  private readonly renameInput =
    viewChild<ElementRef<HTMLInputElement>>("renameInput");

  readonly routeContextId = signal<string | null>(null);
  readonly client = signal<HorizonClient | null>(null);
  /** The thrown value of a failed connection; null without one. */
  readonly bootError = signal<unknown>(null);
  readonly sessionLost = signal(false);
  readonly headerError = signal<string | null>(null);
  readonly historyLoading = signal(false);
  /** Why no message of the open chat could be read; null when one could. */
  readonly historyError = signal<unknown>(null);
  readonly busy = signal(false);
  readonly activeResubscribeTaskId = signal<string | null>(null);
  readonly messages = signal<ChatMessage[]>([]);
  readonly failedMessageIds = signal<ReadonlySet<string>>(new Set());
  /** The message that `Try again` sends again: its row stays, with the
   *  busy button, until something comes back. */
  readonly retryingMessageId = signal<string | null>(null);
  readonly draft = signal("");
  readonly attachments = signal<InputAttachment[]>([]);
  readonly attachmentError = signal<string | null>(null);
  readonly queue = signal<QueuedMessage[]>([]);
  readonly dragOver = signal(false);
  readonly isCompactHeader = signal(
    typeof window !== "undefined" ? window.innerWidth <= 599 : false,
  );
  readonly stickToBottom = signal(true);

  readonly findOpen = signal(false);
  readonly findFocusSignal = signal(0);
  readonly findHighlightId = signal<string | null>(null);

  readonly renaming = signal(false);
  readonly renameDraft = signal("");
  private renameTargetContextId: string | null = null;
  private restoreRenameFocus = false;

  private readonly pendingInitialPrompt = signal<string | null>(null);
  private pendingInitialTurn: PresetTurnIds | null = null;
  private activeInsightId: string | undefined;

  private readonly liveTaskIds = new Set<string>();
  /** The chats that got a reply on this page. */
  private readonly repliedContextIds = new Set<string>();
  /** The recorded diagnoses seen in each chat. */
  private readonly recordedRootCauses = new Map<string, number>();
  /** Tasks whose resubscription failed as inactive — never re-subscribe. */
  private readonly inactiveTaskIds = new Set<string>();
  /** Pending batched answers when an assistant message contains multiple HITL cards. */
  private readonly pendingHitlBatch = new Map<string, ConfirmationItem>();
  /** Stream controllers explicitly stopped by the user via Stop. */
  private readonly userStoppedStreams = new WeakSet<AbortController>();
  private liveTaskId: string | null = null;
  private bootedContextId: string | null = null;
  private bootingContextId: string | null = null;
  private lastRehydratedTaskSig = "";
  private bootAbort: AbortController | null = null;
  private streamAbort: AbortController | null = null;
  private resubscribeAbort: AbortController | null = null;
  private historyAbort: AbortController | null = null;
  private readonly staleTimers = new Set<ReturnType<typeof setTimeout>>();
  private destroyed = false;

  readonly chatsQuery = this.chatContexts.chatsQuery;
  readonly serverChats = this.chatContexts.serverChats;
  readonly localConversations = this.chatContexts.localConversations;

  readonly activeContextId = computed<string | null>(
    () => this.routeContextId() ?? this.client()?.contextId ?? null,
  );

  readonly clientReady = computed(() => this.client() !== null);

  readonly initialTurnBooting = computed(
    () =>
      this.pendingInitialPrompt() !== null &&
      this.bootError() === null &&
      !this.sessionLost(),
  );

  readonly turnActive = computed(
    () =>
      this.busy() ||
      this.activeResubscribeTaskId() !== null ||
      this.initialTurnBooting(),
  );

  readonly queuedLabels = computed(() =>
    this.queue().map((q) => {
      const attCount = q.attachments.length;
      if (attCount === 0) return q.text;
      return q.text
        ? `${q.text} (+${attCount} file${attCount === 1 ? "" : "s"})`
        : `${attCount} attached file${attCount === 1 ? "" : "s"}`;
    }),
  );

  readonly displayMessages = computed<ChatMessage[]>(() => {
    const base = this.messages();
    const initial = this.pendingInitialPrompt();
    if (!initial || !this.pendingInitialTurn) return base;
    if (base.some((m) => m.id === this.pendingInitialTurn?.user)) return base;
    return [
      ...base,
      {
        id: this.pendingInitialTurn.user,
        role: "user",
        createdAt: this.pendingInitialTurn.createdAt,
        segments: [{ kind: "text", text: initial }],
      },
      {
        id: this.pendingInitialTurn.assistant,
        role: "assistant",
        createdAt: this.pendingInitialTurn.createdAt + 1,
        pending: true,
        segments: [],
      },
    ];
  });

  readonly awaitingServerHistory = computed<boolean>(() => {
    const cid = this.routeContextId();
    if (!cid || this.displayMessages().length > 0) return false;
    const knownLocal = this.localConversations().some((c) => c.id === cid);
    return !knownLocal && this.chatsQuery.loading();
  });

  readonly unknownChatDescription = computed<string>(
    () =>
      `No chat with ID ${shortenId(this.routeContextId() ?? "")} exists. It may have been deleted.`,
  );

  readonly unknownConversation = computed<boolean>(() => {
    const cid = this.routeContextId();
    if (!cid) return false;
    if (
      this.displayMessages().length > 0 ||
      this.historyLoading() ||
      this.chatsQuery.loading() ||
      this.pendingInitialPrompt() !== null ||
      this.turnActive() ||
      this.bootError() !== null ||
      this.sessionLost()
    ) {
      return false;
    }
    const knownServer = (this.serverChats() ?? []).some(
      (c) => c.context_id === cid,
    );
    const knownLocal = this.localConversations().some((c) => c.id === cid);
    return !knownServer && !knownLocal;
  });

  readonly showWelcome = computed(
    () =>
      !this.routeContextId() &&
      this.displayMessages().length === 0 &&
      !this.historyLoading(),
  );

  readonly activeTitle = computed<string | null>(() => {
    if (this.unknownConversation()) return null;
    const cid = this.activeContextId();
    if (!cid) return null;
    const server = this.serverChats()?.find((c) => c.context_id === cid);
    const local = this.localConversations().find((c) => c.id === cid);
    if (local && local.derivedTitle === false && local.title) {
      return local.title;
    }
    if (server?.title) return server.title;
    if (local?.title) return local.title;
    if (server?.first_message) {
      return buildConversationTitle(server.first_message);
    }
    const firstUser = this.displayMessages().find((m) => m.role === "user");
    const firstText = firstUser?.segments.find((s) => s.kind === "text");
    if (firstText && firstText.kind === "text") {
      return buildConversationTitle(firstText.text);
    }
    return this.routeContextId() ? shortenId(cid) : null;
  });

  readonly chatStatus = computed<StatusDisplay>(() => {
    if (this.sessionLost() || this.bootError() !== null) {
      return {
        key: "disconnected",
        label: "Disconnected",
        presentation: "error",
        icon: "error",
      };
    }
    if (
      !this.clientReady() ||
      this.historyLoading() ||
      this.awaitingServerHistory()
    ) {
      const loading = this.historyLoading() || this.awaitingServerHistory();
      return {
        key: loading ? "loading" : "connecting",
        label: loading ? "Loading" : "Connecting",
        presentation: "working",
      };
    }
    // A reply the page follows again is the same reply: one word.
    if (this.busy() || this.activeResubscribeTaskId()) {
      return {
        key: "thinking",
        label: "Thinking",
        presentation: "working",
      };
    }
    return {
      key: "ready",
      label: "Ready",
      presentation: "positive",
      icon: "check_circle",
    };
  });

  constructor() {
    let seenNewChatTick = untracked(() => this.chatContexts.newChatTick());

    // A recorded diagnosis changes what the lists of insights and the page
    // of the insight say. The answer of the tool can arrive after the reply
    // has ended, with the history of the chat, so the messages are watched.
    effect(() => {
      const contextId = this.activeContextId();
      const recorded = countRecordedRootCauses(this.messages());
      untracked(() => this.noteRecordedRootCauses(contextId, recorded));
    });

    // Keep the rail highlighting the open chat once it has an ID in the URL
    // or a message in flight; an empty new chat highlights "New chat" instead.
    effect(() => {
      const liveId =
        this.routeContextId() ??
        (this.displayMessages().length > 0
          ? (this.client()?.contextId ?? null)
          : null);
      this.chatContexts.setLiveContextId(liveId);
    });

    // Honor "New chat" clicks from the unified navigation rail while already on `/c`.
    effect(() => {
      const tick = this.chatContexts.newChatTick();
      if (tick === seenNewChatTick) return;
      seenNewChatTick = tick;
      untracked(() => this.startNewChat());
    });

    // The composer is the window bottom of this page: a snackbar stands
    // over it, so that the send button stays in reach.
    effect((onCleanup) => {
      const box = this.composerBox()?.nativeElement;
      if (box) onCleanup(this.notifications.keepClearOf(box));
    });

    this.breakpoints
      .observe("(max-width: 599px)")
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe((state) => {
        this.isCompactHeader.set(state.matches);
      });

    // Focus the inline rename input automatically when rename mode opens.
    effect(() => {
      if (!this.renaming()) return;
      const input = this.renameInput()?.nativeElement;
      if (!input) return;
      input.focus();
      input.select();
    });

    // Restore focus to the rename trigger (or overflow trigger / composer) after rename closes.
    effect(() => {
      if (this.renaming() || !this.restoreRenameFocus) return;
      const target =
        (this.renameTrigger()?.nativeElement as HTMLElement | undefined) ??
        (this.mobileActionsTrigger()?.nativeElement as HTMLElement | undefined);
      this.restoreRenameFocus = false;
      if (target) {
        target.focus();
      } else {
        this.composer()?.focus();
      }
    });

    // Read the history of the open chat again when it has a task the page
    // has not read. For a chat the server lists, the tasks of its server
    // entry count: a task of a turn is in the entry when `/api/chats` is
    // read after the turn, so the read comes at turn end. For a chat without
    // a server entry, or with a server that has no chat store, the tasks
    // this browser stored count: the first event of a reply stores its task.
    effect(() => {
      const cid = this.routeContextId();
      const activeClient = this.client();
      const serverChats = this.serverChats();
      const local = this.localConversations().find((c) => c.id === cid);
      if (!cid || !activeClient || activeClient.contextId !== cid) return;
      const entry = isAuthoritativeContextList(serverChats)
        ? serverChats.find((c) => c.context_id === cid)
        : undefined;
      const taskIds = entry ? entry.task_ids : (local?.taskIds ?? []);
      const taskSig = `${cid}:${taskIds.join(",")}`;
      if (taskIds.length > 0 && taskSig !== this.lastRehydratedTaskSig) {
        this.lastRehydratedTaskSig = taskSig;
        untracked(() => {
          void this.rehydrateConversation(cid, activeClient);
        });
      }
    });

    // Flush queued messages once the chat is connected and idle.
    effect(() => {
      const ready = this.clientReady();
      const active = this.turnActive();
      const queuedItems = this.queue();
      if (ready && !active && queuedItems.length > 0) {
        untracked(() => {
          this.queue.set([]);
          const combinedText = queuedItems
            .map((q) => q.text)
            .filter(Boolean)
            .join("\n\n");
          const combinedAttachments = queuedItems.flatMap((q) => q.attachments);
          void this.sendImmediate(combinedText, {
            attachments:
              combinedAttachments.length > 0 ? combinedAttachments : undefined,
          });
        });
      }
    });

    // Stick-to-bottom scrolling driven by scroll state recorded before new
    // content grows. The room under a snackbar that stays counts as
    // content: a transcript at its end stays there, clear of the snackbar.
    effect(() => {
      const msgs = this.displayMessages();
      this.notifications.room();
      if (msgs.length === 0) return;
      if (!untracked(() => this.stickToBottom())) return;
      queueMicrotask(() => {
        this.scrollTranscriptToBottom();
      });
    });

    // React to route params (`/c`, `/c?id=...&q=...&insight=...`).
    combineLatest([this.route.paramMap, this.route.queryParamMap])
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe(([paramMap, queryParamMap]) => {
        const paramId = paramMap.get("contextId")?.trim() || null;
        const queryId = queryParamMap.get("id")?.trim() || null;
        const nextContextId = paramId ?? queryId;
        const rawPrompt = queryParamMap.get("q")?.trim() || null;
        const insightId = queryParamMap.get("insight")?.trim() || undefined;

        if (rawPrompt) {
          const targetId = nextContextId ?? newId();
          this.activeInsightId = insightId;
          this.pendingInitialTurn = {
            user: newId(),
            assistant: newId(),
            createdAt: Date.now(),
          };
          this.pendingInitialPrompt.set(rawPrompt);
          this.routeContextId.set(targetId);
          this.startClientBoot(targetId, Boolean(nextContextId));
          void this.router.navigate(["/c"], {
            queryParams: this.agentContext.agentQueryParams({ id: targetId }),
            replaceUrl: true,
          });
          return;
        }

        // Bare `/c` reopens the agent's last active chat if one exists.
        if (!nextContextId && queryParamMap.get("new") !== "1") {
          const lastId = readLastChat(this.agentContext.agentKey());
          if (lastId && !this.chatContexts.isDeleted(lastId)) {
            void this.router.navigate(["/c"], {
              queryParams: this.agentContext.agentQueryParams({ id: lastId }),
              replaceUrl: true,
            });
            return;
          }
        }

        this.routeContextId.set(nextContextId);
        if (insightId) {
          this.activeInsightId = insightId;
        }

        if (
          nextContextId &&
          (nextContextId === this.bootedContextId ||
            nextContextId === this.bootingContextId)
        ) {
          return;
        }

        this.activeInsightId = insightId;
        this.pendingInitialPrompt.set(null);
        this.pendingInitialTurn = null;
        this.startClientBoot(nextContextId ?? newId(), Boolean(nextContextId));
      });

    this.destroyRef.onDestroy(() => {
      this.destroyed = true;
      this.chatContexts.setLiveContextId(null);
      this.abortAllAsync();
    });
  }

  @HostListener("window:dragend")
  @HostListener("window:drop")
  onWindowDragReset(): void {
    this.dragOver.set(false);
  }

  @HostListener("window:keydown", ["$event"])
  onWindowKeydown(event: KeyboardEvent): void {
    const key = event.key;
    if (!key) return;
    const meta = event.metaKey || event.ctrlKey;
    const hasOverlay =
      typeof document !== "undefined" &&
      document.querySelector(
        ".cdk-overlay-backdrop, mat-dialog-container, [role='menu']",
      ) !== null;

    if (
      meta &&
      key.toLowerCase() === "f" &&
      this.displayMessages().length > 0 &&
      !hasOverlay
    ) {
      event.preventDefault();
      this.openFind();
      return;
    }
    if (
      key === "Escape" &&
      this.findOpen() &&
      !hasOverlay &&
      !isImeComposing(event)
    ) {
      event.preventDefault();
      this.closeFind(true);
      return;
    }
    const target = event.target as HTMLElement | null;
    const inEditable =
      Boolean(target) &&
      (target?.tagName === "INPUT" ||
        target?.tagName === "TEXTAREA" ||
        target?.isContentEditable);
    if (key === "/" && !meta && !inEditable && !hasOverlay) {
      event.preventDefault();
      this.composer()?.focus();
      return;
    }
    if (
      key === "End" &&
      !meta &&
      !inEditable &&
      !hasOverlay &&
      this.displayMessages().length > 0
    ) {
      this.jumpToBottom();
    }
  }

  startNewChat(): void {
    forgetLastChat(this.agentContext.agentKey());
    this.bootedContextId = null;
    this.bootingContextId = null;
    this.onDraftChange("");
    this.attachments.set([]);
    this.attachmentError.set(null);
    this.headerError.set(null);
    void this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({ new: "1" }),
      replaceUrl: true,
    });
    queueMicrotask(() => {
      this.composer()?.focus();
    });
  }

  onTranscriptScroll(): void {
    const el = this.transcriptEl()?.nativeElement;
    if (!el) return;
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    this.stickToBottom.set(distanceFromBottom <= STICKY_BOTTOM_THRESHOLD_PX);
  }

  jumpToBottom(): void {
    this.stickToBottom.set(true);
    this.scrollTranscriptToBottom();
  }

  onDraftChange(text: string): void {
    this.draft.set(text);
    saveDraft(this.routeContextId() ?? undefined, text);
  }

  addFiles(files: File[]): void {
    if (files.length === 0) return;
    const maxAttachments = 10;
    const remainingSlots = Math.max(
      0,
      maxAttachments - this.attachments().length,
    );
    if (remainingSlots === 0) {
      this.attachmentError.set(
        `Not attached: ${formatNounCount(files.length, "file")} over the limit of ${maxAttachments} per message.`,
      );
      return;
    }
    const capped = files.slice(0, remainingSlots);
    const overflowCount = files.length - capped.length;
    void (async () => {
      const processed = await Promise.all(capped.map(compressImageFile));
      if (this.destroyed) return;
      const rejected: string[] = [];
      const next: InputAttachment[] = [];
      for (const f of processed) {
        if (f.size > MAX_ATTACHMENT_BYTES) {
          rejected.push(`${f.name || "file"} (${formatBytes(f.size)})`);
          continue;
        }
        const mime = f.type || "application/octet-stream";
        const previewUrl = await buildSafeImagePreview(f, mime);
        if (this.destroyed) return;
        next.push({
          id: `${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
          name: f.name || `pasted-${mime.split("/")[1] ?? "file"}`,
          mimeType: mime,
          file: f,
          previewUrl,
        });
      }
      if (rejected.length > 0) {
        this.attachmentError.set(
          `Not attached: ${joinList(rejected)} ${rejected.length === 1 ? "is" : "are"} over the limit of ${formatSizeLimit(MAX_ATTACHMENT_BYTES)}.`,
        );
      } else if (overflowCount > 0) {
        this.attachmentError.set(
          `Not attached: ${formatNounCount(overflowCount, "file")} over the limit of ${maxAttachments} per message.`,
        );
      } else {
        this.attachmentError.set(null);
      }
      if (next.length > 0) {
        this.attachments.update((prev) => [...prev, ...next]);
      }
    })();
  }

  removeAttachment(id: string): void {
    this.attachments.update((prev) => prev.filter((a) => a.id !== id));
  }

  removeQueued(index: number): void {
    this.queue.update((prev) => prev.filter((_, i) => i !== index));
  }

  onContainerDragOver(event: DragEvent): void {
    if (!Array.from(event.dataTransfer?.types ?? []).includes("Files")) return;
    event.preventDefault();
    this.dragOver.set(true);
  }

  onContainerDragLeave(event: DragEvent): void {
    const current = event.currentTarget as HTMLElement | null;
    if (current?.contains(event.relatedTarget as Node | null)) return;
    this.dragOver.set(false);
  }

  onContainerDrop(event: DragEvent): void {
    this.dragOver.set(false);
    if (!Array.from(event.dataTransfer?.types ?? []).includes("Files")) return;
    event.preventDefault();
    const files = Array.from(event.dataTransfer?.files ?? []);
    if (files.length > 0) this.addFiles(files);
  }

  openFind(): void {
    this.findOpen.set(true);
    this.findFocusSignal.update((n) => n + 1);
  }

  closeFind(restoreFocus = false): void {
    this.findOpen.set(false);
    this.findHighlightId.set(null);
    if (restoreFocus) {
      queueMicrotask(() => {
        const trigger =
          (this.findTrigger()?.nativeElement as HTMLElement | undefined) ??
          (this.mobileActionsTrigger()?.nativeElement as
            | HTMLElement
            | undefined);
        if (trigger && typeof trigger.focus === "function") {
          trigger.focus();
          return;
        }
        this.composer()?.focus();
      });
    }
  }

  onFindActiveMatch(id: string | null): void {
    this.findHighlightId.set(id);
    if (!id || typeof document === "undefined") return;
    const escaped =
      typeof CSS !== "undefined" && typeof CSS.escape === "function"
        ? CSS.escape(id)
        : id.replace(/"/g, '\\"');
    const el = document.querySelector(`[data-msg-id="${escaped}"]`);
    if (el && typeof el.scrollIntoView === "function") {
      const reducedMotion =
        typeof window !== "undefined" &&
        typeof window.matchMedia === "function" &&
        window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      el.scrollIntoView({
        block: "center",
        behavior: reducedMotion ? "auto" : "smooth",
      });
    }
  }

  exportAs(format: "markdown" | "json"): void {
    const msgs = this.displayMessages();
    if (msgs.length === 0) return;
    downloadConversation(msgs, this.activeTitle() ?? "chat", format);
    this.notifications.notify(
      `Chat exported as ${format === "markdown" ? "Markdown" : "JSON"}`,
    );
  }

  startRename(currentTitle: string): void {
    this.renameTargetContextId = this.activeContextId();
    this.renameDraft.set(currentTitle);
    this.renaming.set(true);
    this.headerError.set(null);
  }

  onRenameInput(event: Event): void {
    this.renameDraft.set(
      (event.target as HTMLInputElement | null)?.value ?? "",
    );
  }

  onRenameEscape(event: Event): void {
    if (!isImeComposing(event)) this.cancelRename();
  }

  cancelRename(): void {
    this.restoreRenameFocus = true;
    this.renaming.set(false);
    this.renameTargetContextId = null;
  }

  async commitRename(): Promise<void> {
    const cid = this.renameTargetContextId;
    const nextTitle = this.renameDraft().trim();
    if (!cid || !nextTitle) return;
    const previousTitle = this.activeTitle() ?? "";
    this.restoreRenameFocus = true;
    this.renaming.set(false);
    this.renameTargetContextId = null;
    this.headerError.set(null);
    if (nextTitle === previousTitle.trim()) return;

    renameConversation(cid, nextTitle);
    this.chatContexts.refreshLocalChats();
    try {
      await this.api.renameContext(cid, nextTitle);
      this.notifications.notify("Chat renamed");
    } catch (err: unknown) {
      if (!isMissingContextStoreError(err)) {
        // Roll back local rename and report server error.
        if (previousTitle) {
          renameConversation(cid, previousTitle);
          this.chatContexts.refreshLocalChats();
        }
        // The line under the header says it; no snackbar beside the line.
        this.headerError.set(
          formatActionFailure("Couldn't rename the chat", err),
        );
        return;
      }
    }
    this.cache.invalidateKey(["aqua", "chats"]);
  }

  async confirmDelete(): Promise<void> {
    const cid = this.activeContextId();
    if (!cid) return;
    const title = this.activeTitle() ?? shortenId(cid);
    const confirmed = await this.confirmDialog.confirm({
      heading: "Delete this chat?",
      message: `This removes "${title}" from your chat history.`,
      confirmLabel: "Delete chat",
      busyLabel: "Deleting…",
      cancelLabel: "Keep chat",
      destructive: true,
      failureLeadIn: "Couldn't delete the chat",
      onConfirm: async () => {
        try {
          await this.api.deleteContext(cid);
        } catch (err: unknown) {
          if (!isMissingContextStoreError(err)) {
            throw err;
          }
        }
        this.chatContexts.markDeleted(cid);
        forgetConversation(cid);
        forgetDeletedChat(cid);
        this.chatContexts.refreshLocalChats();
        this.cache.invalidateKey(["aqua", "chats"]);
      },
    });
    if (!confirmed) {
      // On a phone "Delete chat" is an entry of a menu that is closed by
      // then, so the dialog has nothing to return the focus to.
      if (document.activeElement === document.body) {
        (
          this.mobileActionsTrigger()?.nativeElement as HTMLElement | undefined
        )?.focus();
      }
      return;
    }
    this.bootedContextId = null;
    this.bootingContextId = null;
    this.notifications.notify("Chat deleted");
    await this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({ new: "1" }),
      replaceUrl: true,
    });
    queueMicrotask(() => {
      this.composer()?.focus();
    });
    const focusTimer = setTimeout(() => {
      this.staleTimers.delete(focusTimer);
      if (!this.destroyed) {
        this.composer()?.focus();
      }
    }, 0);
    this.staleTimers.add(focusTimer);
  }

  /** Reconnects the A2A client without discarding existing messages or queue. */
  reconnect(): void {
    const targetId =
      this.routeContextId() ?? this.client()?.contextId ?? newId();
    this.bootError.set(null);
    this.sessionLost.set(false);
    this.bootAbort?.abort();
    this.bootingContextId = targetId;
    this.connectClient(targetId, this.routeContextId() !== null);
  }

  async handleSend(
    text: string,
    opts?: { preset?: PresetTurnIds; clearDraft?: boolean },
  ): Promise<void> {
    const trimmed = text.trim();
    const pendingAttachments = this.attachments();
    if (!trimmed && pendingAttachments.length === 0) return;

    const shouldQueue = this.turnActive() || !this.clientReady();
    if (!shouldQueue && !this.client()) return;

    if (opts?.clearDraft) {
      this.onDraftChange("");
    }
    this.attachments.set([]);
    this.attachmentError.set(null);

    if (shouldQueue) {
      this.queue.update((prev) => [
        ...prev,
        { text: trimmed, attachments: pendingAttachments },
      ]);
      return;
    }

    this.stickToBottom.set(true);
    await this.sendImmediate(text, {
      attachments: pendingAttachments,
      preset: opts?.preset,
    });
  }

  async handleHitlRespond(event: HitlResponseEvent): Promise<void> {
    const activeClient = this.client();
    if (!activeClient || !event.callId || this.turnActive()) return;
    const originContextId = activeClient.contextId;

    const ownerMessage = this.messages().find((m) =>
      m.segments.some(
        (s) =>
          (s.kind === "confirmation" || s.kind === "clarify") &&
          s.callId === event.callId,
      ),
    );
    const unansweredSiblings = (ownerMessage?.segments ?? []).filter(
      (s): s is Extract<MessageSegment, { kind: "confirmation" | "clarify" }> =>
        (s.kind === "confirmation" || s.kind === "clarify") &&
        Boolean(s.callId) &&
        !s.answer,
    );

    this.messages.update((prev) =>
      resolveHitlSegments(
        prev.filter((m) => m.id !== CARD_ANSWER_NOT_SENT_ID),
        event,
      ),
    );

    const item: ConfirmationItem = {
      callId: event.callId,
      confirmed: event.confirmed,
      payload: event.payload,
    };

    // If sibling confirmations in the same turn are still unanswered, stage
    // this answer and send the whole batch once the final card is answered.
    if (unansweredSiblings.length > 1) {
      this.pendingHitlBatch.set(event.callId, item);
      // After the render: until then the answered card still has its
      // buttons, and they would be the first match.
      afterNextRender(
        () => {
          if (!this.focusWaitingCard()) this.composer()?.focus();
        },
        { injector: this.injector },
      );
      return;
    }

    const batchItems = [...this.pendingHitlBatch.values(), item];
    this.pendingHitlBatch.clear();
    const confirmedCallIds = new Set(
      batchItems.filter((b) => b.confirmed).map((b) => b.callId),
    );
    const isGoalUpdate = this.messages().some((m) =>
      m.segments.some(
        (s) =>
          s.kind === "confirmation" &&
          confirmedCallIds.has(s.callId ?? "") &&
          s.originalCall?.name === "set_goal",
      ),
    );

    const assistantMsgId = newId();
    this.stickToBottom.set(true);
    this.messages.update((prev) => [
      ...prev,
      {
        id: assistantMsgId,
        role: "assistant",
        createdAt: Date.now(),
        segments: [],
        pending: true,
      },
    ]);
    this.busy.set(true);
    void this.liveAnnouncer.announce("AQuA is replying");
    queueMicrotask(() => {
      this.composer()?.focus();
    });

    const controller = new AbortController();
    this.streamAbort = controller;
    const toolResults: Array<{
      callId: string | null;
      name: string;
      result: unknown;
    }> = [];

    const stream = activeClient.sendConfirmations(batchItems, {
      signal: controller.signal,
    });

    const notSent = await this.consumeStream(
      assistantMsgId,
      null,
      originContextId,
      stream,
      controller,
      (res) => {
        toolResults.push(res);
      },
    );

    if (this.destroyed || this.activeContextId() !== originContextId) return;

    if (notSent) {
      // The answer did not reach the server: the cards ask again, with
      // the line of a message that was not sent under them.
      this.messages.update((prev) => [
        ...reopenHitlSegments(
          prev,
          batchItems.map((b) => b.callId),
        ),
        this.buildSystemLine(
          "Not sent: connection lost.",
          "error",
          CARD_ANSWER_NOT_SENT_ID,
        ),
      ]);
      // The transcript would stay at its end, where the line is: with two
      // cards the first one is then out of view.
      this.stickToBottom.set(false);
      afterNextRender(() => this.focusWaitingCard(), {
        injector: this.injector,
      });
      return;
    }

    if (toolResults.length > 0) {
      this.messages.update((prev) => resolveToolResults(prev, toolResults));
    }

    if (isGoalUpdate) {
      const scope = buildAgentScope(this.agentContext.agentKey());
      this.cache.invalidateKey([...scope, "goal"]);
      this.cache.invalidateKey([...scope, "goal-versions"]);
    }
  }

  /**
   * Sends a message again. A message that was not sent is sent again in
   * its place: its row stays with the busy button until something comes
   * back, so the focus stays on `Try again` when the send fails again.
   *
   * Args:
   *   message: The user message to send again.
   */
  async handleResend(message: ChatMessage): Promise<void> {
    if (this.turnActive()) return;
    const { text, extraParts } = this.extractResendPayload(message);
    if (!text && extraParts.length === 0) return;
    const retry = this.failedMessageIds().has(message.id);
    this.stickToBottom.set(true);
    if (!retry) {
      await this.sendImmediate(text, {
        extraParts: extraParts.length > 0 ? extraParts : undefined,
      });
      return;
    }
    this.retryingMessageId.set(message.id);
    // The message moves to the end of the transcript when later messages
    // follow it; a moved button loses the focus, so it gets it back.
    afterNextRender(
      () => {
        if (document.activeElement !== document.body) return;
        this.findRetryButton(message.id)?.focus();
      },
      { injector: this.injector },
    );
    try {
      await this.sendImmediate(text, {
        extraParts: extraParts.length > 0 ? extraParts : undefined,
        retryOf: message,
      });
    } finally {
      if (this.retryingMessageId() === message.id) {
        this.retryingMessageId.set(null);
      }
    }
  }

  /**
   * Moves the focus to the first button of the first card that waits for
   * an answer, and brings it into view.
   *
   * Returns:
   *   True when a card waits; false when none does.
   */
  private focusWaitingCard(): boolean {
    const button =
      this.transcriptEl()?.nativeElement.querySelector<HTMLButtonElement>(
        "aqua-hitl-card .hitl-card.pending button:not([disabled])",
      );
    if (!button) return false;
    button.focus({ preventScroll: true });
    button.closest("aqua-hitl-card")?.scrollIntoView?.({ block: "nearest" });
    button.scrollIntoView?.({ block: "nearest" });
    return true;
  }

  /** Finds `Try again` under a message that was not sent. */
  private findRetryButton(messageId: string): HTMLButtonElement | null {
    const rows =
      this.transcriptEl()?.nativeElement.querySelectorAll<HTMLElement>(
        "[data-msg-id]",
      ) ?? [];
    for (const row of rows) {
      if (row.dataset["msgId"] === messageId) {
        return row.querySelector<HTMLButtonElement>(".failed-row button");
      }
    }
    return null;
  }

  /**
   * Takes the mark of a message that was not sent, when something came
   * back for it. The row of the mark leaves with `Try again`: a focus that
   * was on the button goes to the text of the composer.
   *
   * Args:
   *   messageId: The id of the user message.
   */
  private clearNotSentMark(messageId: string): void {
    if (!this.failedMessageIds().has(messageId)) return;
    const button = this.findRetryButton(messageId);
    const hadFocus = button !== null && document.activeElement === button;
    this.failedMessageIds.update((prev) => {
      const next = new Set(prev);
      next.delete(messageId);
      return next;
    });
    if (hadFocus) this.composer()?.focus();
  }

  async handleEditAndResend(
    message: ChatMessage,
    newText: string,
  ): Promise<void> {
    const trimmed = newText.trim();
    const { extraParts } = this.extractResendPayload(message);
    if (!trimmed && extraParts.length === 0) return;
    this.stickToBottom.set(true);
    await this.sendImmediate(trimmed, {
      extraParts: extraParts.length > 0 ? extraParts : undefined,
    });
  }

  handleStop(): void {
    // Cancel pending `?q=` boot turn if not yet sent.
    const pendingInitial = this.pendingInitialPrompt();
    if (pendingInitial) {
      this.pendingInitialPrompt.set(null);
      this.pendingInitialTurn = null;
      this.onDraftChange(pendingInitial);
    }

    const queuedItems = this.queue();
    if (queuedItems.length > 0) {
      const queuedTexts = queuedItems.map((q) => q.text).filter(Boolean);
      if (queuedTexts.length > 0) {
        const combined = [this.draft(), ...queuedTexts]
          .map((s) => s.trim())
          .filter(Boolean)
          .join("\n\n");
        this.onDraftChange(combined);
      }
      const queuedAttachments = queuedItems.flatMap((q) => q.attachments);
      if (queuedAttachments.length > 0) {
        this.attachments.update((prev) => [...prev, ...queuedAttachments]);
      }
      this.queue.set([]);
    }
    const activeClient = this.client();
    if (this.busy()) {
      if (this.liveTaskId && activeClient) {
        void activeClient.cancelTask(this.liveTaskId).catch(() => {});
      }
      if (this.streamAbort) {
        this.userStoppedStreams.add(this.streamAbort);
        this.streamAbort.abort();
      }
    } else if (this.activeResubscribeTaskId() && activeClient) {
      const taskId = this.activeResubscribeTaskId() as string;
      void activeClient.cancelTask(taskId).catch(() => {});
      // Marked at once: a read of the chat that answers before the stream
      // has ended must not follow the stopped task again.
      this.inactiveTaskIds.add(taskId);
      // The stop settles the reply itself and lets go of the stream, so the
      // chat is free at once and the end of the stream changes nothing,
      // whether it comes late or not at all.
      const followed = this.resubscribeAbort;
      this.resubscribeAbort = null;
      followed?.abort();
      this.settleReply(`live:${taskId}`);
      this.appendSystemLine("Stopped.");
      this.activeResubscribeTaskId.set(null);
    }
  }

  private startClientBoot(contextId: string, loadExisting = false): void {
    this.abortAllAsync();
    this.bootingContextId = contextId;
    this.bootedContextId = null;
    this.lastRehydratedTaskSig = "";
    this.client.set(null);
    this.bootError.set(null);
    this.historyError.set(null);
    this.sessionLost.set(false);
    this.headerError.set(null);
    this.messages.set([]);
    this.failedMessageIds.set(new Set());
    this.retryingMessageId.set(null);
    this.busy.set(false);
    this.activeResubscribeTaskId.set(null);
    this.queue.set([]);
    // Reset all per-chat UI state cleanly on chat switch.
    this.attachments.set([]);
    this.attachmentError.set(null);
    this.renaming.set(false);
    this.renameDraft.set("");
    this.renameTargetContextId = null;
    this.restoreRenameFocus = false;
    this.findOpen.set(false);
    this.findHighlightId.set(null);
    this.stickToBottom.set(true);
    this.liveTaskIds.clear();
    this.inactiveTaskIds.clear();
    this.pendingHitlBatch.clear();
    this.draft.set(loadDraft(loadExisting ? contextId : undefined));
    this.connectClient(contextId, loadExisting);
  }

  /**
   * Connects the client of a chat. Once connected, it reads the messages
   * of an existing chat and sends the prompt that waits for the connection.
   *
   * Args:
   *   contextId: The id of the chat.
   *   loadExisting: True when the chat can have messages on the server.
   */
  private connectClient(contextId: string, loadExisting: boolean): void {
    const controller = new AbortController();
    this.bootAbort = controller;

    void this.clientFactory({
      contextId,
      signal: controller.signal,
      resolveAgentKey: () => this.agentContext.shownKey(),
      resolveInsightId: () =>
        this.activeInsightId ??
        listConversations().find((c) => c.id === contextId)?.insightId,
    })
      .then((created) => {
        if (this.destroyed || controller.signal.aborted) return;
        this.bootedContextId = contextId;
        this.client.set(created);
        if (loadExisting) {
          void this.rehydrateConversation(contextId, created);
        }
        const initialPrompt = this.pendingInitialPrompt();
        if (initialPrompt && !this.busy()) {
          const preset = this.pendingInitialTurn ?? undefined;
          this.pendingInitialPrompt.set(null);
          this.pendingInitialTurn = null;
          this.stickToBottom.set(true);
          void this.sendImmediate(initialPrompt, { preset });
        }
      })
      .catch((err: unknown) => {
        if (this.destroyed || controller.signal.aborted) return;
        if (err instanceof DOMException && err.name === "AbortError") return;
        if (isTransportError(err)) {
          this.sessionLost.set(true);
        } else {
          this.bootError.set(err);
        }
      });
  }

  /**
   * Marks the reads of the insights stale when a chat that got a reply on
   * this page holds more recorded diagnoses than before. A chat that is
   * only read reports the diagnoses it already had.
   *
   * Args:
   *   contextId: The open chat, or null.
   *   recorded: The recorded diagnoses its messages hold.
   */
  private noteRecordedRootCauses(
    contextId: string | null,
    recorded: number,
  ): void {
    if (!contextId) return;
    const seen = this.recordedRootCauses.get(contextId) ?? 0;
    this.recordedRootCauses.set(contextId, recorded);
    if (recorded <= seen || !this.repliedContextIds.has(contextId)) return;
    const scope = buildAgentScope(this.agentContext.agentKey());
    this.cache.invalidatePrefix([...scope, "insights"]);
    this.cache.invalidatePrefix([...scope, "insight"]);
  }

  private recordConversationSend(contextId: string, text: string): void {
    try {
      rememberConversation(
        contextId,
        text,
        this.agentContext.shownKey(),
        this.activeInsightId,
      );
      rememberLastChat(contextId, this.agentContext.agentKey());
      this.chatContexts.refreshLocalChats();
    } catch {
      // Storage bookkeeping must never block sending.
    }
  }

  private async sendImmediate(
    text: string,
    opts?: {
      attachments?: InputAttachment[];
      extraParts?: Part[];
      preset?: PresetTurnIds;
      /** A message that was not sent and is sent again as it is. */
      retryOf?: ChatMessage;
    },
  ): Promise<void> {
    const activeClient = this.client();
    if (!activeClient || this.busy()) return;
    const attachments = opts?.attachments ?? [];
    const extra = opts?.extraParts ?? [];
    if (!text.trim() && attachments.length === 0 && extra.length === 0) return;

    // Set before the attachments are read, so that a second send during
    // the read is refused. The controller exists from the same moment, so
    // that Stop during the read has something to stop.
    this.busy.set(true);
    const controller = new AbortController();
    this.streamAbort = controller;
    // True when the send must not go on after the read: the page is gone,
    // the client was replaced, another send owns the stream, or the reader
    // pressed Stop.
    const isSendDropped = (): boolean =>
      this.destroyed ||
      this.client() !== activeClient ||
      this.streamAbort !== controller ||
      controller.signal.aborted;
    // A send that ends before its stream starts has no `consumeStream` to
    // clear the busy state: it clears what it still owns.
    const releaseSend = (): void => {
      if (this.destroyed || this.streamAbort !== controller) return;
      this.streamAbort = null;
      this.busy.set(false);
    };
    // A send that is dropped while it still owns the stream (Stop, or a
    // client that was replaced) gives its text and its files back to the
    // composer, as Stop does for the queued messages. A chat that was left
    // has its own composer.
    const dropSend = (): void => {
      if (!this.destroyed && this.streamAbort === controller) {
        const combined = [this.draft(), text]
          .map((s) => s.trim())
          .filter(Boolean)
          .join("\n\n");
        this.onDraftChange(combined);
        this.attachments.update((prev) => [...prev, ...attachments]);
      }
      releaseSend();
    };
    const originContextId = activeClient.contextId;

    let attachmentParts: Part[] = [];
    let userFileSegments: MessageSegment[] = [];
    if (attachments.length > 0) {
      try {
        const encoded = await Promise.all(
          attachments.map(async (a) => ({
            bytes: await fileToBase64(a.file),
            mimeType: a.mimeType,
            name: a.name,
          })),
        );
        if (isSendDropped()) {
          dropSend();
          return;
        }
        attachmentParts = encoded.map((e) =>
          makeFileBytesPart(e.bytes, {
            filename: e.name,
            mediaType: e.mimeType,
          }),
        );
        userFileSegments = encoded.map((e) => ({
          kind: "file",
          file: { bytes: e.bytes, mimeType: e.mimeType, name: e.name },
        }));
      } catch (err) {
        if (isSendDropped()) {
          dropSend();
          return;
        }
        releaseSend();
        this.appendSystemLine(
          formatActionFailure("Couldn't read the attachment", err),
          "error",
        );
        return;
      }
    }

    // Recorded only once the attachments are read: a send that was dropped
    // during the read leaves no chat in the list.
    this.recordConversationSend(originContextId, text);
    if (!this.routeContextId()) {
      this.routeContextId.set(originContextId);
      void this.router.navigate(["/c"], {
        queryParams: this.agentContext.agentQueryParams({
          id: originContextId,
        }),
        replaceUrl: true,
      });
    }

    const retryOf = opts?.retryOf;
    const userMsgId = retryOf?.id ?? opts?.preset?.user ?? newId();
    const assistantMsgId = opts?.preset?.assistant ?? newId();
    const baseCreatedAt = opts?.preset?.createdAt ?? Date.now();
    const userSegments: MessageSegment[] = [];
    if (text.trim()) userSegments.push({ kind: "text", text });
    userSegments.push(...userFileSegments);

    this.stickToBottom.set(true);
    this.messages.update((prev) => [
      ...prev.filter((m) => m.id !== userMsgId),
      retryOf ?? {
        id: userMsgId,
        role: "user",
        createdAt: baseCreatedAt,
        segments: userSegments,
      },
      {
        id: assistantMsgId,
        role: "assistant",
        createdAt: baseCreatedAt + 1,
        pending: true,
        segments: [],
      },
    ]);
    void this.liveAnnouncer.announce("AQuA is replying");

    const allExtraParts: Part[] = [...attachmentParts, ...extra];

    const stream = activeClient.sendStream(text, {
      signal: controller.signal,
      messageId: userMsgId,
      extraParts: allExtraParts.length > 0 ? allExtraParts : undefined,
    });
    await this.consumeStream(
      assistantMsgId,
      userMsgId,
      originContextId,
      stream,
      controller,
    );
  }

  private async consumeStream(
    assistantMsgId: string,
    userMsgId: string | null,
    originContextId: string,
    stream: AsyncGenerator<unknown, void, void>,
    controller: AbortController,
    onToolResult?: (r: {
      callId: string | null;
      name: string;
      result: unknown;
    }) => void,
  ): Promise<boolean> {
    const isCurrent = (): boolean =>
      !this.destroyed &&
      this.streamAbort === controller &&
      this.activeContextId() === originContextId;

    let recordedTaskId: string | null = null;
    // True when the stream ended by itself: a reply that failed or was
    // stopped is not announced as finished.
    let completed = false;
    let failed = false;
    let notSent = false;
    // True when the reply ended inside the loop, by its final event or with
    // its failure line. Leaving the loop waits for the stream to close, and
    // a Stop pressed during that wait finds nothing to stop.
    let ended = false;
    this.repliedContextIds.add(originContextId);
    try {
      for await (const event of stream) {
        if (!isCurrent() || controller.signal.aborted) break;
        const taskId = extractTaskId(event);
        if (taskId) {
          this.liveTaskIds.add(taskId);
          this.liveTaskId = taskId;
          if (taskId !== recordedTaskId) {
            recordedTaskId = taskId;
            rememberTask(originContextId, taskId);
            this.messages.update((prev) =>
              prev.map((m) =>
                m.id === assistantMsgId && m.taskId !== taskId
                  ? { ...m, taskId }
                  : m,
              ),
            );
          }
        }
        const failure = extractTaskFailure(event);
        if (failure !== null) {
          // A task that ended as failed is a reply that failed: its error
          // is the failure line, and the reply is not announced as finished.
          failed = true;
          ended = true;
          this.appendReplyFailure(
            assistantMsgId,
            formatReplyFailure(failure),
            taskId ? buildReplyFailureId(taskId) : newId(),
          );
          break;
        }
        const parts = extractParts(event);
        if (onToolResult) {
          for (const p of parts) {
            if (p.kind === "tool_result") {
              onToolResult({
                callId: p.callId,
                name: p.name,
                result: p.result,
              });
            }
          }
        }
        if (parts.length > 0) {
          // The reply has content: the message is sent.
          if (userMsgId) this.clearNotSentMark(userMsgId);
          this.appendReplyParts(assistantMsgId, parts);
        }
        if (isFinal(event)) {
          ended = true;
          break;
        }
      }
      completed = !failed && (ended || !controller.signal.aborted);
    } catch (err) {
      if (!isCurrent()) return false;
      if (ended) {
        // An error of the stream that closes after the reply ended changes
        // nothing: the reply stands as it ended.
        completed = !failed;
        return notSent;
      }
      failed = true;
      const aborted =
        (err instanceof DOMException && err.name === "AbortError") ||
        controller.signal.aborted;
      if (!aborted && isTransportError(err)) {
        const hasReply = this.messages().some(
          (m) => m.id === assistantMsgId && m.segments.length > 0,
        );
        if (hasReply) {
          // The message was sent and partly answered: the reply keeps what
          // it holds, with the failure line under it, as for an error that
          // the server sent in the stream.
          this.appendReplyFailure(
            assistantMsgId,
            `Couldn't get the reply: ${describeChatFailureCause(err)}`,
            newId(),
          );
        } else {
          // Nothing came back: the message counts as not sent, and its
          // bubble has the way to send it again.
          notSent = true;
          if (userMsgId) {
            this.failedMessageIds.update((prev) =>
              new Set(prev).add(userMsgId),
            );
          }
          this.messages.update((prev) =>
            prev.filter((m) => m.id !== assistantMsgId),
          );
        }
        this.sessionLost.set(true);
      } else if (!aborted) {
        const trailer = isPayloadTooLargeError(err)
          ? formatTooLargeFailure(err)
          : `Couldn't get the reply: ${describeChatFailureCause(err)}`;
        this.appendReplyFailure(assistantMsgId, trailer, newId());
      }
    } finally {
      if (isCurrent()) {
        if (!ended && !completed && this.userStoppedStreams.has(controller)) {
          // A stopped stream can end with an error or by itself. A reply
          // that was stopped before its first text leaves no message: the
          // line "Stopped." stands in its place.
          this.settleReply(assistantMsgId);
          this.appendSystemLine("Stopped.");
        } else {
          this.messages.update((prev) =>
            prev.map((m) =>
              m.id === assistantMsgId ? { ...m, pending: false } : m,
            ),
          );
        }
        this.busy.set(false);
        this.liveTaskId = null;
        this.streamAbort = null;
        if (userMsgId && !notSent) this.clearNotSentMark(userMsgId);
        // A reply that failed has its alert line: "AQuA is replying" must
        // not follow it when the failure comes at once. An empty
        // announcement also takes back one that is not yet spoken.
        if (failed) void this.liveAnnouncer.announce("");
        const finishedMsg = this.messages().find(
          (m) => m.id === assistantMsgId,
        );
        const awaitsHitl = (finishedMsg?.segments ?? []).some(
          (s) =>
            (s.kind === "confirmation" || s.kind === "clarify") && !s.answer,
        );
        if (completed && !awaitsHitl) {
          void this.liveAnnouncer.announce("AQuA finished replying");
        }
        this.chatContexts.refreshLocalChats();
        this.cache.invalidateKey(["aqua", "chats"]);
      }
    }
    return notSent;
  }

  /**
   * Ends a reply that failed: the reply keeps what it holds, a reply
   * without content leaves no message, and the failure line follows.
   *
   * Args:
   *   assistantMsgId: The id of the reply.
   *   text: The failure as a sentence.
   *   id: The id of the message that holds the line.
   */
  private appendReplyFailure(
    assistantMsgId: string,
    text: string,
    id: string,
  ): void {
    this.settleReply(assistantMsgId);
    this.appendSystemLine(text, "error", id);
  }

  /**
   * Ends the wait of a reply. A reply without content leaves no message.
   *
   * Args:
   *   id: The id of the reply.
   */
  private settleReply(id: string): void {
    this.messages.update((prev) =>
      prev
        .map((m) => (m.id === id ? { ...m, pending: false } : m))
        .filter((m) => !(m.id === id && m.segments.length === 0)),
    );
  }

  /**
   * Adds the parts of a stream event to a reply.
   *
   * Args:
   *   id: The id of the reply.
   *   parts: The parts to add.
   */
  private appendReplyParts(
    id: string,
    parts: Parameters<typeof appendPartsToSegments>[1],
  ): void {
    this.messages.update((prev) =>
      prev.map((m) =>
        m.id === id
          ? { ...m, segments: appendPartsToSegments(m.segments, parts) }
          : m,
      ),
    );
  }

  /**
   * Builds a line of the page in the transcript.
   *
   * Args:
   *   text: The sentence of the line.
   *   tone: "error" for a failure line; none for a plain line.
   *   id: The id of the message that holds the line.
   *
   * Returns:
   *   The system message.
   */
  private buildSystemLine(
    text: string,
    tone?: "error",
    id = newId(),
  ): ChatMessage {
    return {
      id,
      role: "system",
      ...(tone ? { tone } : {}),
      createdAt: Date.now(),
      segments: [{ kind: "text", text }],
    };
  }

  /**
   * Adds a line of the page at the end of the transcript.
   *
   * Args:
   *   text: The sentence of the line.
   *   tone: "error" for a failure line; none for a plain line.
   *   id: The id of the message that holds the line.
   */
  private appendSystemLine(text: string, tone?: "error", id?: string): void {
    this.messages.update((prev) => [
      ...prev,
      this.buildSystemLine(text, tone, id),
    ]);
  }

  private async rehydrateConversation(
    contextId: string,
    activeClient: HorizonClient,
    retryAttempt = 0,
  ): Promise<void> {
    const tasks = buildTaskList(
      contextId,
      listRecordedTasks(contextId),
      this.serverChats(),
    );
    if (tasks.length === 0) {
      this.historyLoading.set(false);
      return;
    }

    const prevHistory = this.historyAbort;
    this.historyAbort = null;
    prevHistory?.abort();
    const controller = new AbortController();
    this.historyAbort = controller;

    const cacheEntries = getTaskHistoryCache(contextId);
    const toFetch = tasks.filter(
      (t) => cacheEntries.get(t.id)?.status !== t.status,
    );

    if (toFetch.length > 0 && retryAttempt === 0) {
      this.historyLoading.set(true);
    }

    try {
      let firstFailure: unknown = null;
      const fetched = await Promise.all(
        toFetch.map(async (summary) => {
          try {
            const task = await activeClient.getTask(summary.id, {
              signal: controller.signal,
            });
            return { summary, task };
          } catch (err) {
            firstFailure ??= err;
            return null;
          }
        }),
      );
      if (this.destroyed || controller.signal.aborted) return;

      const overlay = new Map(cacheEntries);
      let activeTaskToResubscribe: string | null = null;
      let hasStale = false;

      for (const item of fetched) {
        if (!item) continue;
        const { summary, task } = item;
        if (isUnsettledTask(task)) {
          if (
            !this.liveTaskIds.has(summary.id) &&
            !this.inactiveTaskIds.has(summary.id)
          ) {
            activeTaskToResubscribe = summary.id;
          }
          if (
            isTerminalTaskStatus(summary.status) &&
            !this.inactiveTaskIds.has(summary.id)
          ) {
            hasStale = true;
          }
          overlay.set(summary.id, { status: "working", task });
        } else {
          if (isTerminalTaskStatus(summary.status)) {
            cacheEntries.set(summary.id, { status: summary.status, task });
          }
          overlay.set(summary.id, { status: summary.status, task });
        }
      }

      const rebuilt = this.rebuildHistoryMessages(tasks, overlay);
      // Always merge rebuilt history with live messages even during `?q=` boot.
      this.messages.update((prev) => mergeHistoryWithLive(prev, rebuilt));
      // A chat with some of its messages shows them; only a chat with none
      // says that the read failed.
      this.historyError.set(
        this.messages().length === 0 && firstFailure !== null
          ? buildChatReadFailure(firstFailure)
          : null,
      );
      this.historyLoading.set(false);
      queueMicrotask(() => {
        if (this.stickToBottom()) this.scrollTranscriptToBottom();
      });

      if (activeTaskToResubscribe && !this.busy()) {
        void this.resubscribeToTask(
          activeTaskToResubscribe,
          activeClient,
          retryAttempt,
        );
      } else if (hasStale && retryAttempt < STALE_TASK_MAX_RETRIES) {
        const delayMs = STALE_TASK_RETRY_MS * Math.min(4, retryAttempt + 1);
        const timer = setTimeout(() => {
          this.staleTimers.delete(timer);
          if (!this.destroyed && this.client() === activeClient) {
            void this.rehydrateConversation(
              contextId,
              activeClient,
              retryAttempt + 1,
            );
          }
        }, delayMs);
        this.staleTimers.add(timer);
      }
    } finally {
      if (!this.destroyed && this.historyAbort === controller) {
        this.historyLoading.set(false);
      }
    }
  }

  /** Reads the messages of the open chat again after a failed read. */
  retryHistory(): void {
    const cid = this.routeContextId();
    const activeClient = this.client();
    if (!cid || !activeClient) return;
    this.historyError.set(null);
    void this.rehydrateConversation(cid, activeClient);
  }

  private rebuildHistoryMessages(
    tasks: readonly HorizonTaskSummary[],
    source: Map<string, { status: HorizonTaskSummary["status"]; task: Task }>,
  ): ChatMessage[] {
    const rebuilt: ChatMessage[] = [];
    const seenIds = new Set<string>();
    const orderedTasks: Task[] = [];
    for (let i = 0; i < tasks.length; i++) {
      const taskSummary = tasks[i];
      if (!taskSummary) continue;
      const entry = source.get(taskSummary.id);
      if (!entry) continue;
      orderedTasks.push(entry.task);
      const msgs = taskToChatMessages({ task: entry.task, taskIndex: i });
      for (const msg of msgs) {
        if (seenIds.has(msg.id)) continue;
        seenIds.add(msg.id);
        rebuilt.push(msg);
      }
    }
    const withHitl = resolveHitlAcrossTasks(rebuilt, orderedTasks);
    return resolveToolResultsAcrossTasks(withHitl, orderedTasks);
  }

  private async resubscribeToTask(
    taskId: string,
    activeClient: HorizonClient,
    retryAttempt = 0,
  ): Promise<void> {
    if (
      this.liveTaskIds.has(taskId) ||
      this.inactiveTaskIds.has(taskId) ||
      this.busy()
    ) {
      return;
    }
    const prevResub = this.resubscribeAbort;
    this.resubscribeAbort = null;
    prevResub?.abort();
    const controller = new AbortController();
    this.resubscribeAbort = controller;
    this.activeResubscribeTaskId.set(taskId);

    const bubbleId = `live:${taskId}`;
    this.messages.update((prev) =>
      prev.some((m) => m.id === bubbleId)
        ? prev
        : [
            ...prev,
            {
              id: bubbleId,
              role: "assistant",
              createdAt: Date.now(),
              segments: [],
              pending: true,
              taskId,
            },
          ],
    );

    // False when the reply must not be read again after the stream: the
    // task is inactive, or the connection is lost and a reconnect reads it.
    let readAgain = true;
    try {
      const stream = activeClient.resubscribeTask(taskId, {
        signal: controller.signal,
      });
      for await (const event of stream) {
        if (
          this.destroyed ||
          this.resubscribeAbort !== controller ||
          controller.signal.aborted
        ) {
          break;
        }
        const parts = extractParts(event);
        if (parts.length > 0) this.appendReplyParts(bubbleId, parts);
        if (isFinal(event)) break;
      }
    } catch (err) {
      if (this.destroyed || this.resubscribeAbort !== controller) return;
      const aborted =
        (err instanceof DOMException && err.name === "AbortError") ||
        controller.signal.aborted;
      if (!aborted) {
        if (isResubscribeInactiveError(err)) {
          // Mark inactive so rehydrate never re-enters a resubscribe storm.
          readAgain = false;
          this.inactiveTaskIds.add(taskId);
          await this.renderTaskFallback(
            activeClient,
            taskId,
            bubbleId,
            controller.signal,
          );
        } else if (isTransportError(err)) {
          readAgain = false;
          this.sessionLost.set(true);
        } else {
          // Surface non-recoverable resubscribe errors immediately.
          this.inactiveTaskIds.add(taskId);
          readAgain = false;
          this.appendReplyFailure(
            bubbleId,
            `Couldn't reconnect to the reply: ${describeChatFailureCause(err)}`,
            newId(),
          );
        }
      }
    } finally {
      if (!this.destroyed && this.resubscribeAbort === controller) {
        this.settleReply(bubbleId);
        if (this.activeResubscribeTaskId() === taskId) {
          this.activeResubscribeTaskId.set(null);
        }
        this.resubscribeAbort = null;
        const cid = this.routeContextId();
        if (
          cid &&
          !controller.signal.aborted &&
          readAgain &&
          retryAttempt < STALE_TASK_MAX_RETRIES
        ) {
          void this.rehydrateConversation(cid, activeClient, retryAttempt + 1);
        }
      }
    }
  }

  private async renderTaskFallback(
    activeClient: HorizonClient,
    taskId: string,
    bubbleId: string,
    signal: AbortSignal,
  ): Promise<void> {
    try {
      const task = await activeClient.getTask(taskId, { signal });
      if (this.destroyed || signal.aborted) return;
      let fallbackParts = extractParts(task);
      if (fallbackParts.length === 0) {
        fallbackParts = (task.history ?? []).flatMap((msg) =>
          extractParts(msg),
        );
      }
      if (fallbackParts.length > 0) {
        this.appendReplyParts(bubbleId, fallbackParts);
      }
    } catch {
      // Fallback failed; task stays marked inactive to prevent polling loops.
    }
  }

  private extractResendPayload(message: ChatMessage): {
    text: string;
    extraParts: Part[];
  } {
    const textChunks: string[] = [];
    const extraParts: Part[] = [];
    for (const seg of message.segments) {
      if (seg.kind === "text") {
        textChunks.push(seg.text);
      } else if (seg.kind === "file") {
        const part = fileSegmentToPart(seg.file);
        if (part) extraParts.push(part);
      }
    }
    return { text: textChunks.join("\n").trim(), extraParts };
  }

  private scrollTranscriptToBottom(): void {
    const el = this.transcriptEl()?.nativeElement;
    if (el) el.scrollTop = el.scrollHeight;
  }

  private abortAllAsync(): void {
    const boot = this.bootAbort;
    this.bootAbort = null;
    boot?.abort();
    const stream = this.streamAbort;
    this.streamAbort = null;
    stream?.abort();
    const resub = this.resubscribeAbort;
    this.resubscribeAbort = null;
    resub?.abort();
    const hist = this.historyAbort;
    this.historyAbort = null;
    hist?.abort();
    for (const t of this.staleTimers) clearTimeout(t);
    this.staleTimers.clear();
  }
}
