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
  buildConversationTitle,
  type StoredConversation,
} from "./aqua-conversations";
import { type AgentSelection, isConversationShown } from "./aqua-types";
import type { StoredContext } from "./lha-contexts";

/** One chat associated with an insight. */
export interface InsightChatThread {
  id: string;
  title: string;
  /** Epoch milliseconds of most recent activity, or 0 when unknown. */
  lastUpdated: number;
  /** True when a root-cause diagnosis for this insight was recorded in this chat. */
  hasRootCause: boolean;
}

/**
 * Checks whether a chat context ID still has a live transcript to open.
 */
export function isChatContextLive(
  contextId: string | undefined | null,
  conversations: readonly StoredConversation[],
  serverContexts: readonly StoredContext[] | undefined,
  authoritativeServer: boolean,
): boolean {
  const id = contextId?.trim();
  if (!id) return false;
  if (!authoritativeServer || !serverContexts) return true;
  return (
    conversations.some((c) => c.id === id) ||
    serverContexts.some((c) => c.context_id === id)
  );
}

/**
 * Merges browser chats, `/lha/contexts`, and recorded root-cause
 * context IDs into an ordered list of chat threads for `insightId`.
 */
export function resolveInsightChats(args: {
  insightId: string;
  rootCauseContextIds?: readonly string[];
  rootCauseTimestamps?: ReadonlyMap<string, number>;
  conversations: readonly StoredConversation[];
  serverContexts: readonly StoredContext[] | undefined;
  authoritativeServer: boolean;
  selection: Pick<AgentSelection, "shownKey" | "defaultKey">;
}): InsightChatThread[] {
  const {
    insightId,
    rootCauseContextIds,
    rootCauseTimestamps,
    conversations,
    serverContexts,
    authoritativeServer,
    selection,
  } = args;
  if (!insightId) return [];

  const localById = new Map(conversations.map((c) => [c.id, c]));
  const remoteById = new Map(
    (serverContexts ?? []).map((c) => [c.context_id, c]),
  );
  const rootCauseIds = new Set(
    (rootCauseContextIds ?? []).map((id) => id.trim()).filter(Boolean),
  );

  const matchedIds = new Set<string>();

  for (const c of conversations) {
    if (c.insightId !== insightId) continue;
    const agentKey = c.agentKey ?? remoteById.get(c.id)?.agent_key ?? undefined;
    if (isConversationShown(agentKey, selection)) {
      matchedIds.add(c.id);
    }
  }

  for (const r of serverContexts ?? []) {
    if (r.insight_id !== insightId) continue;
    const agentKey =
      localById.get(r.context_id)?.agentKey ?? r.agent_key ?? undefined;
    if (isConversationShown(agentKey, selection)) {
      matchedIds.add(r.context_id);
    }
  }

  for (const cid of rootCauseIds) {
    if (
      !isChatContextLive(
        cid,
        conversations,
        serverContexts,
        authoritativeServer,
      )
    ) {
      continue;
    }
    const knownAgent =
      localById.get(cid)?.agentKey ?? remoteById.get(cid)?.agent_key;
    if (
      knownAgent !== undefined &&
      knownAgent !== null &&
      !isConversationShown(knownAgent, selection)
    ) {
      continue;
    }
    matchedIds.add(cid);
  }

  return [...matchedIds]
    .map((id): InsightChatThread => {
      const c = localById.get(id);
      const r = remoteById.get(id);
      const serverStamp = r?.updated_at ? Date.parse(r.updated_at) || 0 : 0;
      const rcStamp = rootCauseTimestamps?.get(id) ?? 0;
      const hasRootCause = rootCauseIds.has(id);
      return {
        id,
        // A title the reader gave the chat in this browser stands over the
        // title of the server, as in the list of chats and on the chat page.
        title:
          (c?.derivedTitle === false ? c.title : "") ||
          r?.title ||
          (c && !c.derivedTitle ? c.title : "") ||
          buildConversationTitle(r?.first_message) ||
          c?.title ||
          (hasRootCause ? "Diagnosis chat" : "Untitled chat"),
        lastUpdated: Math.max(c?.lastUpdated ?? 0, serverStamp, rcStamp),
        hasRootCause,
      };
    })
    .sort((a, b) => {
      if (b.lastUpdated !== a.lastUpdated) return b.lastUpdated - a.lastUpdated;
      if (a.hasRootCause !== b.hasRootCause) return a.hasRootCause ? -1 : 1;
      return a.id.localeCompare(b.id);
    });
}
