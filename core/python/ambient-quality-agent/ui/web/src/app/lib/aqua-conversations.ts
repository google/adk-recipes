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

/** Local store of the chats started in this browser.
 *
 * A chat is an A2A `contextId`. This store keeps recent chats
 * available immediately and supports deployments without a jobs bucket. When
 * `/api/chats` is available, `mergeContextsWithLocal` merges server-stored
 * summaries with local entries. All writes fall back cleanly to in-memory
 * storage when `localStorage` is full or blocked.
 */

import { sliceGraphemes } from "./graphemes";

const KEY = "aqua.conversations";
const LIMIT = 50;

export interface StoredConversation {
  id: string;
  title: string;
  /** Epoch milliseconds. */
  lastUpdated: number;
  createdAt: number;
  /** A2A task ids for this chat, oldest first. */
  taskIds?: string[];
  /** True when the title was derived from the first message rather than edited. */
  derivedTitle?: boolean;
  /** The agent the chat is about, from its first send. */
  agentKey?: string;
  /** The insight this chat was started to diagnose, if any. */
  insightId?: string;
}

let memory = "[]";
let storageWritable = true;

function readRaw(): string {
  if (storageWritable) {
    try {
      const local = typeof window !== "undefined" ? window.localStorage : null;
      if (local) {
        const stored = local.getItem(KEY);
        if (stored !== null) return stored;
      }
    } catch {
      storageWritable = false;
    }
  }
  return memory;
}

function writeRaw(serialized: string): void {
  memory = serialized;
  if (!storageWritable) return;
  try {
    const local = typeof window !== "undefined" ? window.localStorage : null;
    if (local) {
      local.setItem(KEY, serialized);
    }
  } catch {
    // QuotaExceededError or private-mode restriction: stay functional in memory.
    storageWritable = false;
  }
}

export function listConversations(): StoredConversation[] {
  try {
    const raw = JSON.parse(readRaw() || "[]") as unknown;
    if (!Array.isArray(raw)) return [];
    // A stored record is not trusted: the merge with the chats of the server
    // builds a date from `lastUpdated` and throws on one that is no number,
    // so such a record is dropped. A record whose title is no text is kept
    // with an empty title, which every reader replaces by its fallback.
    return raw
      .filter((c): c is StoredConversation => {
        const record = c as Partial<StoredConversation> | null;
        return (
          typeof record?.id === "string" && Number.isFinite(record.lastUpdated)
        );
      })
      .map((c) => (typeof c.title === "string" ? c : { ...c, title: "" }))
      .sort((a, b) => b.lastUpdated - a.lastUpdated);
  } catch {
    return [];
  }
}

/** Record a chat, keeping the first message as its title, the first
 *  agent it was sent for as its agent, and any associated insight ID. */
export function rememberConversation(
  id: string,
  firstMessage?: string,
  agentKey?: string,
  insightId?: string,
): void {
  const now = Date.now();
  const existing = listConversations();
  const previous = existing.find((c) => c.id === id);
  const resolvedInsightId = previous?.insightId ?? insightId?.trim();
  const next: StoredConversation = {
    id,
    title:
      previous?.title || buildConversationTitle(firstMessage) || "New chat",
    derivedTitle: previous?.title ? previous.derivedTitle : true,
    createdAt: previous?.createdAt ?? now,
    lastUpdated: now,
    taskIds: previous?.taskIds,
    agentKey: previous?.agentKey ?? agentKey,
    ...(resolvedInsightId ? { insightId: resolvedInsightId } : {}),
  };
  const rest = existing.filter((c) => c.id !== id);
  writeRaw(JSON.stringify([next, ...rest].slice(0, LIMIT)));
  notify();
}

export function forgetConversation(id: string): void {
  writeRaw(JSON.stringify(listConversations().filter((c) => c.id !== id)));
  notify();
}

export function renameConversation(id: string, title: string): void {
  const next = listConversations().map((c) =>
    c.id === id ? { ...c, title, derivedTitle: false } : c,
  );
  writeRaw(JSON.stringify(next));
  notify();
}

/**
 * Builds a single-line sidebar title from a chat's first message.
 *
 * Args:
 *   message: The first user message, if any.
 *
 * Returns:
 *   Single-line title truncated with an ellipsis past 60 UTF-16 code units
 *   without splitting a grapheme cluster, or `""` if blank.
 */
export function buildConversationTitle(message?: string | null): string {
  const trimmed = (message ?? "").trim().replace(/\s+/g, " ");
  if (!trimmed) return "";
  return trimmed.length > 60 ? `${sliceGraphemes(trimmed, 57)}…` : trimmed;
}

const listeners = new Set<() => void>();

function notify(): void {
  for (const l of listeners) l();
}

export function subscribeConversations(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** Records the task id of a turn so the chat can be replayed. The
 *  id is known from the first event of the reply, so a turn that then fails
 *  or is stopped is recorded too. */
export function rememberTask(conversationId: string, taskId: string): void {
  const existing = listConversations();
  const previous = existing.find((c) => c.id === conversationId);
  const base: StoredConversation = previous ?? {
    id: conversationId,
    title: "New chat",
    derivedTitle: true,
    createdAt: Date.now(),
    lastUpdated: Date.now(),
  };
  const ids = base.taskIds ?? [];
  if (ids.includes(taskId)) return;
  const next = { ...base, taskIds: [...ids, taskId], lastUpdated: Date.now() };
  const rest = existing.filter((c) => c.id !== conversationId);
  writeRaw(JSON.stringify([next, ...rest].slice(0, LIMIT)));
  notify();
}

/** Task ids for a chat, oldest first. */
export function listTaskIds(conversationId: string): string[] {
  return (
    listConversations().find((c) => c.id === conversationId)?.taskIds ?? []
  );
}

/** Drop every stored chat. Test-only: isolates one spec from the next. */
export function resetConversationsForTest(): void {
  storageWritable = true;
  writeRaw("[]");
  notify();
}
