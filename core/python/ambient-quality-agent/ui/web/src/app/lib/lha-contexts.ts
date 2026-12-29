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
import { HttpError, READ_TIMEOUT_MS, ReadTimeoutError } from "./aqua-types";

/** One chat the engine kept, as `/api/chats` reports it. */
export interface StoredContext {
  context_id: string;
  task_ids: string[];
  updated_at: string;
  title?: string | null;
  first_message?: string | null;
  agent_key?: string | null;
  insight_id?: string | null;
  /** True when the chat recorded a diagnosis. */
  has_root_cause?: boolean;
}

// Marks degraded fallback arrays (HTTP 501 or non-contexts test stubs) so
// callers can distinguish "no jobs bucket" from an authoritative empty bucket.
const fallbackContexts = new WeakSet<readonly StoredContext[]>();

function createFallbackContexts(): StoredContext[] {
  const empty: StoredContext[] = [];
  fallbackContexts.add(empty);
  return empty;
}

/**
 * Checks whether `contexts` came from an authoritative `/api/chats` listing
 * rather than a 501 no-bucket fallback.
 */
export function isAuthoritativeContextList(
  contexts: readonly StoredContext[] | undefined,
): contexts is readonly StoredContext[] {
  return Array.isArray(contexts) && !fallbackContexts.has(contexts);
}

const CHATS_PATH = "/api/chats";

/**
 * Reads the text of a failed answer: the `error` or the `detail` of a JSON
 * body, or the body as text.
 *
 * @param response - The failed answer.
 * @returns The text, or null when the body is empty, is the page of a
 *   proxy, or cannot be read.
 */
async function readErrorText(response: Response): Promise<string | null> {
  const raw = (await response.text().catch(() => "")).trim();
  // A page of a proxy is not a text for a reader.
  if (!raw || raw.startsWith("<") || raw.length > 400) return null;
  try {
    const body: unknown = JSON.parse(raw);
    if (body && typeof body === "object") {
      const record = body as Record<string, unknown>;
      for (const key of ["error", "detail"]) {
        const text = record[key];
        if (typeof text === "string" && text.trim()) return text.trim();
      }
      return null;
    }
  } catch {
    // Not JSON: the body is the text.
  }
  return raw;
}

/**
 * Fetches stored chat summaries from `/api/chats`.
 *
 * A failed read throws an `HttpError` in the form of every other read of
 * the dashboard: the text of the server, or the label `<path> -> <status>`
 * for an answer without one, also for a 200 answer that is not JSON.
 *
 * A read without an answer after `READ_TIMEOUT_MS` throws a
 * `ReadTimeoutError`, as every other read of the dashboard does.
 *
 * Returns a marked empty fallback array on HTTP 501.
 */
export async function fetchContexts(): Promise<StoredContext[]> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), READ_TIMEOUT_MS);
  try {
    const r = await fetch(CHATS_PATH, {
      cache: "no-store",
      signal: controller.signal,
    });
    if (r.status === 501 || r.status === 404) return createFallbackContexts();
    if (!r.ok) {
      const text = await readErrorText(r);
      throw new HttpError(text ?? `${CHATS_PATH} -> ${r.status}`, r.status);
    }
    let body: { contexts?: unknown };
    try {
      body = (await r.json()) as { contexts?: unknown };
    } catch {
      // The answer cannot be used: the text of the parser says nothing to a
      // reader.
      throw new HttpError(`${CHATS_PATH} -> ${r.status}`, r.status);
    }
    if (!Array.isArray(body?.contexts)) return createFallbackContexts();
    return body.contexts as StoredContext[];
  } catch (err) {
    if (controller.signal.aborted) throw new ReadTimeoutError(CHATS_PATH);
    throw err;
  } finally {
    clearTimeout(timer);
  }
}

/**
 * Merges the chats the server reports with the chats this browser
 * knows, so the chat list in the navigation rail stays current with both
 * live and mock backends.
 */
export function mergeContextsWithLocal(
  server: readonly StoredContext[] | undefined,
  local: readonly StoredConversation[],
  deletedIds?: ReadonlySet<string>,
): StoredContext[] {
  const byId = new Map<string, StoredContext>();

  for (const ctx of server ?? []) {
    if (deletedIds?.has(ctx.context_id)) continue;
    const normalizedTitle =
      ctx.title || buildConversationTitle(ctx.first_message) || null;
    byId.set(ctx.context_id, {
      ...ctx,
      title: normalizedTitle,
    });
  }

  for (const conv of local) {
    if (deletedIds?.has(conv.id)) continue;
    const existing = byId.get(conv.id);
    const localIso = new Date(conv.lastUpdated).toISOString();
    if (!existing) {
      byId.set(conv.id, {
        context_id: conv.id,
        task_ids: conv.taskIds ?? [],
        updated_at: localIso,
        title: conv.title,
        first_message: conv.title,
        agent_key: conv.agentKey ?? null,
        insight_id: conv.insightId ?? null,
      });
      continue;
    }
    const mergedTaskIds = Array.from(
      new Set([...(existing.task_ids ?? []), ...(conv.taskIds ?? [])]),
    );
    const preferLocalTitle = conv.derivedTitle === false || !existing.title;
    const existingTime = Date.parse(existing.updated_at);
    const latestIso =
      Number.isFinite(existingTime) && existingTime > conv.lastUpdated
        ? existing.updated_at
        : localIso;
    byId.set(conv.id, {
      ...existing,
      task_ids: mergedTaskIds,
      updated_at: latestIso,
      title: preferLocalTitle ? conv.title : existing.title,
      agent_key: existing.agent_key ?? conv.agentKey ?? null,
      insight_id: existing.insight_id ?? conv.insightId ?? null,
    });
  }

  return [...byId.values()].sort((a, b) => {
    const ta = Date.parse(a.updated_at) || 0;
    const tb = Date.parse(b.updated_at) || 0;
    return tb - ta;
  });
}
