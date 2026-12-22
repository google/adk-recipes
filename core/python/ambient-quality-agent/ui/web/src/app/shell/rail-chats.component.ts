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
  input,
  output,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { RouterLink } from "@angular/router";
import { SearchFieldComponent } from "../design/search-field.component";
import { AGENT_SEARCH_PARAM, type AgentKey } from "../lib/aqua-types";
import type { StoredContext } from "../lib/lha-contexts";
import { shortenId } from "../lib/utils";

interface ChatGroup {
  readonly label: string;
  readonly items: readonly StoredContext[];
}

function classifyDateBucket(iso: string, nowMs: number): string {
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return "Earlier";
  const now = new Date(nowMs);
  const startToday = new Date(
    now.getFullYear(),
    now.getMonth(),
    now.getDate(),
  ).getTime();
  const startYesterday = new Date(
    now.getFullYear(),
    now.getMonth(),
    now.getDate() - 1,
  ).getTime();
  if (ts >= startToday) return "Today";
  if (ts >= startYesterday) return "Yesterday";
  return "Earlier";
}

/**
 * Chats section embedded in the unified left navigation rail (and its modal
 * drawer on narrow viewports).
 *
 * When expanded, lists "New chat", a search filter when chats exist, and the
 * date-grouped chats for the observed agent using the rail's row
 * style. When collapsed, keeps a single 32px icon row so Chat stays one
 * click away from every page.
 */
@Component({
  selector: "aqua-rail-chats",
  imports: [
    MatButtonModule,
    MatIconModule,
    MatTooltipModule,
    RouterLink,
    SearchFieldComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="rail-chats" [class.rail-chats-collapsed]="!expanded()">
      <div class="rail-divider" aria-hidden="true"></div>

      @if (expanded()) {
        <button
          type="button"
          matButton
          class="aqua-rail-row"
          [class.aqua-rail-row-active]="isNewChatActive()"
          [attr.aria-current]="isNewChatActive() ? 'page' : null"
          (click)="newChat.emit()"
        >
          <span class="aqua-rail-row-inner">
            <mat-icon
              class="aqua-rail-row-icon"
              svgIcon="add"
              aria-hidden="true"
            />
            <span class="aqua-rail-row-label">New chat</span>
          </span>
        </button>

        @if (showSearch()) {
          <aqua-search-field
            class="rail-chat-search"
            variant="rail"
            label="Search chats"
            [(value)]="query"
          />
        }

        <div class="rail-chats-scroll" aria-label="Chats">
          @if (loading() && chats().length === 0) {
            <p class="rail-chats-note" role="status">Loading the chats…</p>
          } @else if (hasError() && chats().length === 0) {
            <div class="rail-chats-error" role="alert">
              <p class="rail-chats-error-text">Couldn't load the chats.</p>
              <button
                type="button"
                matButton="text"
                class="rail-chats-retry"
                (click)="retry.emit()"
              >
                Try again
              </button>
            </div>
          } @else if (groups().length === 0) {
            <p class="rail-chats-note">
              {{ query().trim() ? "No chat matches." : "No chats yet." }}
            </p>
          } @else {
            @for (group of groups(); track group.label) {
              <div class="group">
                <div class="group-label">{{ group.label }}</div>
                <ul class="group-list">
                  @for (chat of group.items; track chat.context_id) {
                    <li>
                      <a
                        class="aqua-rail-row"
                        [class.aqua-rail-row-active]="isChatActive(chat)"
                        [attr.aria-current]="isChatActive(chat) ? 'page' : null"
                        [routerLink]="['/c']"
                        [queryParams]="buildChatQueryParams(chat.context_id)"
                        [matTooltip]="buildTooltip(chat)"
                        matTooltipShowDelay="500"
                        matTooltipPosition="right"
                        (click)="chatSelected.emit(chat.context_id)"
                      >
                        <span class="aqua-rail-row-inner">
                          <span class="aqua-rail-row-label">{{
                            displayTitle(chat)
                          }}</span>
                          @if (chat.has_root_cause) {
                            <!-- The check of a diagnosed insight: this chat
                                 recorded a diagnosis. -->
                            <mat-icon
                              class="chat-diagnosed"
                              svgIcon="check"
                              aria-hidden="true"
                            />
                            <span class="aqua-sr-only">, diagnosis recorded</span>
                          }
                        </span>
                      </a>
                    </li>
                  }
                </ul>
              </div>
            }
          }
        </div>
      } @else {
        <a
          class="aqua-rail-row aqua-rail-row-collapsed"
          [class.aqua-rail-row-active]="onChatRoute()"
          [attr.aria-current]="onChatRoute() ? 'page' : null"
          [routerLink]="['/c']"
          [queryParams]="buildCollapsedQueryParams()"
          matTooltip="Chat"
          matTooltipPosition="right"
          (click)="chatSelected.emit('')"
        >
          <span class="aqua-rail-row-inner">
            <mat-icon
              class="aqua-rail-row-icon"
              svgIcon="chat"
              aria-hidden="true"
            />
            <span class="aqua-rail-row-label aqua-sr-only">Chat</span>
          </span>
        </a>
      }
    </div>
  `,
  styles: `
    :host {
      display: flex;
      flex-direction: column;
      flex: 1 1 auto;
      min-width: 0;
      min-height: 0;
    }

    .rail-chats {
      display: flex;
      flex-direction: column;
      flex: 1 1 auto;
      min-width: 0;
      min-height: 0;
    }

    .rail-chats-collapsed {
      flex: 0 0 auto;
    }

    /* Hairline parting the four top-level destinations from the chat list. */
    .rail-divider {
      height: var(--app-border-width);
      margin: var(--app-space-s) var(--app-space-s);
      background-color: var(--mat-sys-outline-variant);
      flex-shrink: 0;
    }

    .rail-chats-collapsed .rail-divider {
      width: var(--app-space-l);
      margin: var(--app-space-s) var(--app-space-s);
    }

    .chat-diagnosed {
      flex-shrink: 0;
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      color: var(--app-positive);
    }

    .rail-chat-search {
      margin-top: var(--app-space-xs);
      flex-shrink: 0;
    }

    .rail-chats-scroll {
      flex: 1 1 auto;
      min-height: 0;
      overflow-y: auto;
      margin-top: var(--app-space-xs);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .group {
      display: flex;
      flex-direction: column;
    }

    /* Section heading: quiet body-small row aligned with the chat titles. */
    .group-label {
      padding: var(--app-space-xs) var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .group-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxs);
    }

    .rail-chats-note {
      margin: 0;
      padding: var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .rail-chats-error {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: var(--app-space-xs);
      padding: var(--app-space-s);
    }

    .rail-chats-error-text {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--app-status-error-text);
    }

    .rail-chats-retry {
      margin-inline-start: calc(var(--app-space-m) * -1);
    }
  `,
})
export class RailChatsComponent {
  readonly expanded = input<boolean>(true);
  readonly chats = input<readonly StoredContext[]>([]);
  readonly onChatRoute = input<boolean>(false);
  readonly activeContextId = input<string | null>(null);
  readonly agentKey = input<AgentKey>(undefined);
  readonly loading = input<boolean>(false);
  /** The error of the last failed `/api/chats` read, or nullish when clean. */
  readonly error = input<unknown>(null);

  readonly newChat = output<void>();
  readonly chatSelected = output<string>();
  readonly retry = output<void>();

  readonly query = signal("");

  readonly hasError = computed(
    () => this.error() !== null && this.error() !== undefined,
  );

  readonly showSearch = computed(
    () => this.chats().length > 0 || this.query().trim().length > 0,
  );

  readonly isNewChatActive = computed(
    () => this.onChatRoute() && !this.activeContextId(),
  );

  readonly filteredChats = computed<readonly StoredContext[]>(() => {
    const q = this.query().trim().toLowerCase();
    const list = this.chats();
    if (!q) return list;
    return list.filter((c) => {
      const haystack = [c.title, c.first_message, c.context_id]
        .filter(Boolean)
        .join(" ")
        .toLowerCase();
      return haystack.includes(q);
    });
  });

  readonly groups = computed<readonly ChatGroup[]>(() => {
    const nowMs = Date.now();
    const order = ["Today", "Yesterday", "Earlier"];
    const map = new Map<string, StoredContext[]>();
    for (const item of this.filteredChats()) {
      const bucket = classifyDateBucket(item.updated_at, nowMs);
      const list = map.get(bucket) ?? [];
      list.push(item);
      map.set(bucket, list);
    }
    return order
      .map((label) => ({ label, items: map.get(label) ?? [] }))
      .filter((g) => g.items.length > 0);
  });

  isChatActive(chat: StoredContext): boolean {
    return this.onChatRoute() && chat.context_id === this.activeContextId();
  }

  displayTitle(chat: StoredContext): string {
    return (
      chat.title?.trim() ||
      chat.first_message?.trim() ||
      `Chat ${shortenId(chat.context_id)}`
    );
  }

  /** The whole title, and what the check after it says. */
  buildTooltip(chat: StoredContext): string {
    const title = this.displayTitle(chat);
    return chat.has_root_cause ? `${title} · Diagnosis recorded` : title;
  }

  buildChatQueryParams(contextId: string): Record<string, string> {
    const params: Record<string, string> = { id: contextId };
    const key = this.agentKey();
    if (key) params[AGENT_SEARCH_PARAM] = key;
    return params;
  }

  buildCollapsedQueryParams(): Record<string, string> | null {
    const key = this.agentKey();
    return key ? { [AGENT_SEARCH_PARAM]: key } : null;
  }
}
