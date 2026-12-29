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

import { computed, Injectable, inject, signal } from "@angular/core";
import { AquaHttpService } from "../api/aqua-http";
import { isConversationShown } from "../lib/aqua-types";
import {
  mergeContextsWithLocal,
  type StoredContext,
} from "../lib/lha-contexts";
import { AgentContext } from "./agent-context";
import { ConversationsStore } from "./conversations-store";
import { QueryCache } from "./query-cache";

/** Age after which an answer of `/api/chats` is read again. */
const CHATS_STALE_TIME_MS = 15_000;

/**
 * Shared reactive store of chats for the selected agent.
 *
 * Keeps the unified navigation rail and the chat page reading one merged
 * list from `/api/chats` plus local browser history without duplicate reads.
 */
@Injectable({ providedIn: "root" })
export class ChatContextsService {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly conversationsStore = inject(ConversationsStore);

  private readonly deletedIdsSignal = signal<ReadonlySet<string>>(new Set());
  private readonly liveContextIdSignal = signal<string | null>(null);
  private readonly newChatTickSignal = signal(0);

  readonly chatsQuery = this.cache.watch<StoredContext[]>(
    () => ["aqua", "chats"],
    () => this.api.getContexts(),
    {
      staleTime: CHATS_STALE_TIME_MS,
      enabled: () => !this.agentContext.viewerMode(),
    },
  );

  readonly localConversations = this.conversationsStore.conversations;
  readonly deletedIds = this.deletedIdsSignal.asReadonly();
  readonly liveContextId = this.liveContextIdSignal.asReadonly();
  readonly newChatTick = this.newChatTickSignal.asReadonly();

  /**
   * The chats the server lists, without the ones deleted in this session:
   * the answer of `/api/chats` lists a deleted chat until the next read of
   * it answers. Every reader of the server chats reads this list, and none
   * the cache entry. The list is the array of the answer itself while it
   * holds no deleted chat, so `isAuthoritativeContextList` tells the empty
   * fallback of a server without a chat store from an empty listing.
   */
  readonly serverChats = computed<readonly StoredContext[] | undefined>(() => {
    const listed = this.chatsQuery.data();
    const deleted = this.deletedIdsSignal();
    if (!listed?.some((ctx) => deleted.has(ctx.context_id))) return listed;
    return listed.filter((ctx) => !deleted.has(ctx.context_id));
  });

  readonly allMergedChats = computed<StoredContext[]>(() =>
    mergeContextsWithLocal(
      this.serverChats(),
      this.localConversations(),
      this.deletedIdsSignal(),
    ),
  );

  readonly agentChats = computed<StoredContext[]>(() => {
    const selection = this.agentContext.selection();
    return this.allMergedChats().filter((ctx) =>
      isConversationShown(ctx.agent_key ?? undefined, selection),
    );
  });

  /** Returns whether a context was deleted in this session. */
  isDeleted(contextId: string): boolean {
    return this.deletedIdsSignal().has(contextId);
  }

  /** Marks a context deleted so it leaves the rail and chat list at once. */
  markDeleted(contextId: string): void {
    this.deletedIdsSignal.update((prev) => {
      const next = new Set(prev);
      next.add(contextId);
      return next;
    });
  }

  /** Tracks the open chat's context ID before the URL carries `?id=`. */
  setLiveContextId(contextId: string | null): void {
    this.liveContextIdSignal.set(contextId);
  }

  /** Signals the active chat page to clear its state and start a new chat. */
  requestNewChat(): void {
    this.newChatTickSignal.update((n) => n + 1);
  }

  /**
   * Re-reads the chats this browser stores. The cache entry of `/api/chats`
   * holds the answer of the server only: a write to it would discard a read
   * in flight, and every reader merges the stored chats itself.
   */
  refreshLocalChats(): void {
    this.conversationsStore.refresh();
  }

  /**
   * Reads the server chats again when the last answer is older than its
   * stale time. A page that shows them calls this when it opens: the read of
   * this service starts once, with the app.
   */
  refreshStaleServerChats(): void {
    if (this.agentContext.viewerMode()) return;
    void this.cache.prefetch<StoredContext[]>(
      ["aqua", "chats"],
      () => this.api.getContexts(),
      { staleTime: CHATS_STALE_TIME_MS },
    );
  }

  /** Re-reads the server chat list and local storage copy. */
  refresh(): void {
    this.conversationsStore.refresh();
    this.chatsQuery.refresh();
  }
}
