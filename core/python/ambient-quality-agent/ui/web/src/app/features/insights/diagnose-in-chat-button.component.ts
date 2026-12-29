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
  inject,
  input,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatDividerModule } from "@angular/material/divider";
import { MatIconModule } from "@angular/material/icon";
import { MatMenuModule } from "@angular/material/menu";
import { MatTooltipModule } from "@angular/material/tooltip";
import { Router } from "@angular/router";
import { AgentContext } from "../../data/agent-context";
import { ChatContextsService } from "../../data/chat-contexts.service";
import { ConversationsStore } from "../../data/conversations-store";
import { prefetchAgentCard } from "../../lib/a2a-client";
import {
  type InsightChatThread,
  resolveInsightChats,
} from "../../lib/insight-chats";
import { insightRcaPrompt } from "../../lib/insight-helpers";
import { isAuthoritativeContextList } from "../../lib/lha-contexts";
import { formatAquaDate, formatNounCount } from "../../lib/formatters";

/** The text of the main button when a chat about the insight exists: it
 *  opens the newest one. */
const CONTINUE_IN_CHAT = "Continue in chat";

/**
 * Insight chat entry point built on Material buttons, trailing caret for
 * multi-thread menus, Label-in-Name accessible naming, and shared
 * `ConversationsStore` lookup.
 *
 * Without a chat about the insight the button starts a diagnosis in a new
 * chat ("Diagnose in chat"). With one it reads "Continue in chat" and opens
 * the newest; its menu lists the chats and offers "Diagnose in a new chat".
 */
@Component({
  selector: "aqua-diagnose-in-chat-button",
  imports: [
    MatButtonModule,
    MatDividerModule,
    MatIconModule,
    MatMenuModule,
    MatTooltipModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (!viewerMode()) {
      @if (startsNewChat() || chats().length === 0) {
        <button
          type="button"
          [matButton]="buttonAppearance()"
          [attr.aria-label]="accessibleName()"
          (mouseenter)="warmChat()"
          (focus)="warmChat()"
          (click)="onStartNewChat($event)"
        >
          <mat-icon matButtonIcon svgIcon="chat" aria-hidden="true" />
          <span>{{ buttonText() }}</span>
        </button>
      } @else {
        <div class="split-group">
          <button
            type="button"
            [matButton]="buttonAppearance()"
            [attr.aria-label]="accessibleName()"
            (mouseenter)="warmChat()"
            (focus)="warmChat()"
            (click)="onOpenExistingChat($event, chats()[0].id)"
          >
            <mat-icon matButtonIcon svgIcon="chat" aria-hidden="true" />
            <span>{{ visibleLabel() }}</span>
          </button>
          <button
            type="button"
            mat-icon-button
            matTooltip="Chats about this insight"
            [attr.aria-label]="'Chats about this insight: ' + label()"
            [matMenuTriggerFor]="chatMenu"
            (mouseenter)="warmChat()"
            (focus)="warmChat()"
            (click)="stopEvent($event)"
          >
            <mat-icon svgIcon="expand_more" aria-hidden="true" />
          </button>
        </div>
      }

      <mat-menu #chatMenu="matMenu" xPosition="before">
        @if (chats().length > 0) {
          <div class="menu-header">
            <span>Chats about this insight</span>
            <span class="menu-header-note">{{ chatCountNote() }}</span>
          </div>
          @for (chat of chats(); track chat.id) {
            <button
              type="button"
              mat-menu-item
              (click)="onOpenExistingChat($event, chat.id)"
            >
              <mat-icon svgIcon="chat" aria-hidden="true" />
              <span class="menu-item-body">
                <span class="menu-item-title">{{ chat.title }}</span>
                @if (chat.lastUpdated > 0 || chat.hasRootCause) {
                  <span class="menu-item-meta">
                    @if (chat.lastUpdated > 0) {
                      <span>{{ formatUpdated(chat.lastUpdated) }}</span>
                    }
                    @if (chat.hasRootCause) {
                      <span>Diagnosis recorded</span>
                    }
                  </span>
                }
              </span>
            </button>
          }
        }
        <mat-divider />
        <button type="button" mat-menu-item (click)="onStartNewChat($event)">
          <mat-icon svgIcon="add" aria-hidden="true" />
          <span>Diagnose in a new chat</span>
        </button>
      </mat-menu>
    }
  `,
  styles: `
    :host {
      display: inline-flex;
      align-items: center;
    }

    .split-group {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
    }

    /* A menu section header. */
    .menu-header {
      box-sizing: border-box;
      min-height: 28px;
      padding: var(--app-space-s) var(--app-space-m) var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      max-width: 260px;
      display: flex;
      justify-content: space-between;
      gap: var(--app-space-m);
    }

    .menu-header-note {
      white-space: nowrap;
    }

    .menu-item-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .menu-item-title {
      max-width: 220px;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .menu-item-meta {
      display: flex;
      gap: var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }
  `,
})
export class DiagnoseInChatButtonComponent {
  private readonly router = inject(Router);
  private readonly agentContext = inject(AgentContext);
  private readonly conversationsStore = inject(ConversationsStore);

  readonly insightId = input.required<string>();
  readonly label = input.required<string>();
  readonly ariaLabel = input<string | undefined>(undefined);
  readonly rootCauseContextIds = input<readonly string[]>([]);
  readonly rootCauseTimestamps = input<ReadonlyMap<string, number> | undefined>(
    undefined,
  );
  readonly emphasis = input<"primary" | "outlined" | "subtle">("subtle");
  readonly buttonText = input<string>("Diagnose in chat");
  /** True for an action that always opens a new chat ("Diagnose again"):
   *  the button then lists no earlier chat. */
  readonly startsNewChat = input(false);

  readonly viewerMode = this.agentContext.viewerMode;

  private readonly chatContexts = inject(ChatContextsService);
  private readonly serverContexts = this.chatContexts.serverChats;

  constructor() {
    this.chatContexts.refreshStaleServerChats();
  }

  readonly buttonAppearance = computed<"filled" | "outlined" | "text">(() => {
    const mode = this.emphasis();
    if (mode === "primary") return "filled";
    if (mode === "outlined") return "outlined";
    return "text";
  });

  readonly chats = computed<InsightChatThread[]>(() => {
    if (this.viewerMode()) return [];
    const serverContexts = this.serverContexts();
    return resolveInsightChats({
      insightId: this.insightId(),
      rootCauseContextIds: this.rootCauseContextIds(),
      rootCauseTimestamps: this.rootCauseTimestamps(),
      conversations: [...this.conversationsStore.conversations()],
      serverContexts,
      authoritativeServer: isAuthoritativeContextList(serverContexts),
      selection: this.agentContext.selection(),
    });
  });

  /** True when the button opens a chat that exists; it then starts no
   *  diagnosis, and its text says so. */
  private readonly opensExistingChat = computed(
    () => !this.startsNewChat() && this.chats().length > 0,
  );

  readonly visibleLabel = computed(() =>
    this.opensExistingChat() ? CONTINUE_IN_CHAT : this.buttonText(),
  );

  /** How many chats the menu lists: "1 chat", "2 chats". */
  readonly chatCountNote = computed(() =>
    formatNounCount(this.chats().length, "chat"),
  );

  /**
   * Ensures the accessible name always begins with the visible text so
   * WCAG 2.5.3 (Label in Name) holds for voice control.
   */
  readonly accessibleName = computed(() => {
    const visible = this.visibleLabel();
    const custom = this.ariaLabel()?.trim();
    if (custom?.toLowerCase().startsWith(visible.toLowerCase())) {
      return custom;
    }
    return `${visible}: ${this.label()}`;
  });

  warmChat(): void {
    if (this.viewerMode()) return;
    prefetchAgentCard();
  }

  stopEvent(event: Event): void {
    event.preventDefault();
    event.stopPropagation();
  }

  onStartNewChat(event: Event): void {
    event.preventDefault();
    event.stopPropagation();
    void this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({
        q: insightRcaPrompt(this.insightId(), this.label()),
        insight: this.insightId(),
      }),
    });
  }

  onOpenExistingChat(event: Event, contextId: string): void {
    event.preventDefault();
    event.stopPropagation();
    void this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({ id: contextId }),
    });
  }

  formatUpdated(epochMs: number): string {
    return formatAquaDate(epochMs);
  }
}
