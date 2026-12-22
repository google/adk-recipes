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
  computed,
  DestroyRef,
  effect,
  Injectable,
  inject,
  type Signal,
  signal,
  untracked,
  type WritableSignal,
} from "@angular/core";
import { AquaHttpService } from "../api/aqua-http";
import { prefetchAgentCard } from "../lib/a2a-client";
import {
  type AgentKey,
  buildAgentScope,
  HttpError,
  type InvestigationListItem,
  ReadTimeoutError,
} from "../lib/aqua-types";
import {
  listInFlightInvestigations,
  listScheduledInvestigations,
  POLL_INTERVAL_MS,
} from "../lib/investigation-state";
import { isTransportError } from "../lib/is-transport-error";
import { isViewerMode } from "../lib/viewer-mode";
import { loadOpenInsights } from "./open-insights";
import { buildOpenInsightsKey } from "./query-keys";

const STORAGE_KEY = "aqua.query-cache.v2";
const RETIRED_STORAGE_KEYS = ["aqua.query-cache.v1"];
const MAX_AGE_MS = 24 * 60 * 60 * 1000;
const WRITE_DEBOUNCE_MS = 300;
const DEFAULT_MAX_ENTRIES = 120;
const DEFAULT_MAX_RETRIES = 2;
const RETRY_BASE_DELAY_MS = 300;
export const DEFAULT_STALE_TIME_MS = 30_000;

type QueryStatus = "idle" | "loading" | "success" | "error";

interface QueryState<T> {
  status: QueryStatus;
  data: T | undefined;
  error: unknown;
  updatedAt: number;
  isFetching: boolean;
}

const IDLE_STATE: QueryState<never> = {
  status: "idle",
  data: undefined,
  error: undefined,
  updatedAt: 0,
  isFetching: false,
};

export interface QueryRef<T> {
  readonly state: Signal<QueryState<T>>;
  readonly data: Signal<T | undefined>;
  readonly error: Signal<unknown>;
  readonly loading: Signal<boolean>;
  readonly isFetching: Signal<boolean>;
  readonly updatedAt: Signal<number>;
  refresh: () => Promise<T | undefined>;
}

interface CacheRecord<T = unknown> {
  key: readonly unknown[];
  serializedKey: string;
  state: WritableSignal<QueryState<T>>;
  fetcher?: () => Promise<T>;
  staleTime: number;
  invalidated: boolean;
  generation: number;
  subscribers: number;
}

interface PersistedEntry {
  key: readonly unknown[];
  data: unknown;
  updatedAt: number;
}

function serializeKey(key: readonly unknown[]): string {
  return JSON.stringify(key);
}

function hasKeyPrefix(
  key: readonly unknown[],
  prefix: readonly unknown[],
): boolean {
  if (prefix.length > key.length) return false;
  for (let i = 0; i < prefix.length; i++) {
    if (key[i] !== prefix[i]) return false;
  }
  return true;
}

function readStorage(): Storage | null {
  try {
    return typeof window === "undefined" ? null : window.localStorage;
  } catch {
    return null;
  }
}

function isDocumentHidden(): boolean {
  return (
    typeof document !== "undefined" && document.visibilityState === "hidden"
  );
}

function isRetryableError(error: unknown): boolean {
  if (error instanceof ReadTimeoutError) return true;
  if (error instanceof HttpError) {
    return error.status >= 500 || error.status === 408 || error.status === 429;
  }
  return isTransportError(error);
}

function waitMs(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * Signal-based root query cache with:
 * - generation-guarded fetches (stale pre-invalidation responses are discarded),
 * - scoped refetches (only actively observed/subscribed queries refetch on invalidation),
 * - bounded LRU eviction,
 * - exponential retry backoff on transient errors,
 * - hidden-tab polling pause, and
 * - `watch()` for reactive queries managed outside `computed()`.
 */
@Injectable({ providedIn: "root" })
export class QueryCache {
  private readonly api = inject(AquaHttpService);
  private readonly destroyRef = inject(DestroyRef);

  private readonly entries = new Map<string, CacheRecord>();
  private readonly inFlight = new Map<string, Promise<unknown>>();
  private writeTimer: ReturnType<typeof setTimeout> | null = null;
  private cardPrefetched = false;
  private maxEntries = DEFAULT_MAX_ENTRIES;

  constructor() {
    this.hydrate();
    this.installFlushListeners();
  }

  /**
   * Creates a lifecycle-managed reactive `QueryRef<T>` whose key and enabled
   * state are tracked via `effect()` rather than creating cache records inside
   * `computed()`. Automatically increments/decrements subscriber counts so
   * unmounted views never trigger background refetches.
   */
  watch<T>(
    keyFn: () => readonly unknown[] | null,
    fetcherFn: () => Promise<T>,
    opts?: {
      staleTime?: number;
      enabled?: () => boolean;
      destroyRef?: DestroyRef;
    },
  ): QueryRef<T> {
    const activeRecord = signal<CacheRecord<T> | null>(null);
    const staleTime = opts?.staleTime ?? DEFAULT_STALE_TIME_MS;
    const ownerDestroy = opts?.destroyRef ?? inject(DestroyRef);

    let subscribedRecord: CacheRecord<T> | null = null;
    const detach = () => {
      if (subscribedRecord) {
        subscribedRecord.subscribers = Math.max(
          0,
          subscribedRecord.subscribers - 1,
        );
        subscribedRecord = null;
      }
    };

    const ref = effect(() => {
      const enabled = opts?.enabled ? opts.enabled() : true;
      const key = enabled ? keyFn() : null;
      if (!key) {
        detach();
        activeRecord.set(null);
        return;
      }

      const record = untracked(() => this.getOrCreateRecord<T>(key, staleTime));
      record.fetcher = fetcherFn;
      record.staleTime = staleTime;

      if (subscribedRecord !== record) {
        detach();
        record.subscribers += 1;
        subscribedRecord = record;
      }
      activeRecord.set(record);

      if (untracked(() => this.isStale(record))) {
        const queuedGeneration = record.generation;
        queueMicrotask(() => {
          if (
            subscribedRecord === record &&
            record.generation === queuedGeneration &&
            untracked(() => this.isStale(record))
          ) {
            void this.executeFetch(record);
          }
        });
      }
    });

    ownerDestroy.onDestroy(() => {
      ref.destroy();
      detach();
    });

    const state = computed<QueryState<T>>(() => {
      const rec = activeRecord();
      return rec ? rec.state() : (IDLE_STATE as QueryState<T>);
    });

    return {
      state,
      data: computed(() => state().data),
      error: computed(() => state().error),
      loading: computed(
        () => state().status === "loading" && state().data === undefined,
      ),
      isFetching: computed(() => state().isFetching),
      updatedAt: computed(() => state().updatedAt),
      refresh: async () => {
        const rec = activeRecord();
        if (!rec) return undefined;
        return this.executeFetch(rec);
      },
    };
  }

  /** Warms a single cache entry if missing or stale without marking it active. */
  async prefetch<T>(
    key: readonly unknown[],
    fetcher: () => Promise<T>,
    opts?: { staleTime?: number },
  ): Promise<void> {
    const staleTime = opts?.staleTime ?? DEFAULT_STALE_TIME_MS;
    const record = this.getOrCreateRecord<T>(key, staleTime);
    record.fetcher = fetcher;
    record.staleTime = staleTime;
    if (this.isStale(record)) {
      await this.executeFetch(record).catch(() => {});
    }
  }

  /** Sets data directly in the cache (useful for optimistic updates and tests). */
  setData<T>(key: readonly unknown[], data: T, updatedAt = Date.now()): void {
    const record = this.getOrCreateRecord<T>(key, DEFAULT_STALE_TIME_MS);
    record.generation += 1;
    record.invalidated = false;
    this.inFlight.delete(record.serializedKey);
    record.state.set({
      status: "success",
      data,
      error: undefined,
      updatedAt,
      isFetching: false,
    });
    this.schedulePersist();
  }

  /** Reads cached data for an exact key without triggering a network call. */
  getData<T>(key: readonly unknown[]): T | undefined {
    const serialized = serializeKey(key);
    const record = this.entries.get(serialized);
    if (!record) return undefined;
    this.touch(record);
    return record.state().data as T | undefined;
  }

  /** Lists all cached values whose key starts with `prefix`. */
  listByPrefix<T>(prefix: readonly unknown[]): T[] {
    const out: T[] = [];
    for (const record of this.entries.values()) {
      if (!hasKeyPrefix(record.key, prefix)) continue;
      const value = record.state().data;
      if (value !== undefined) out.push(value as T);
    }
    return out;
  }

  /**
   * Marks an exact key stale, bumps its generation (invalidating any stale
   * in-flight response), and refetches it immediately if a view is subscribed to it.
   */
  invalidateKey(
    key: readonly unknown[],
    opts?: { refetch?: "active" | "all" | "none" },
  ): void {
    const record = this.entries.get(serializeKey(key));
    if (!record) return;
    this.invalidateRecord(record, opts?.refetch ?? "active");
  }

  /**
   * Marks every key starting with `prefix` stale, bumps each generation, and
   * refetches only the keys a view is subscribed to by default.
   */
  invalidatePrefix(
    prefix: readonly unknown[],
    opts?: { refetch?: "active" | "all" | "none" },
  ): void {
    const mode = opts?.refetch ?? "active";
    for (const record of [...this.entries.values()]) {
      if (!hasKeyPrefix(record.key, prefix)) continue;
      this.invalidateRecord(record, mode);
    }
  }

  /**
   * Fires the prefetch of the reads the pages open with, on boot and agent
   * switch, so tab switches paint from cache immediately.
   */
  prefetchForAgent(agentKey: AgentKey): void {
    const viewer = isViewerMode();
    if (!viewer && !this.cardPrefetched) {
      this.cardPrefetched = true;
      prefetchAgentCard();
    }
    const scope = buildAgentScope(agentKey);
    void this.prefetch(
      [...scope, "investigations"],
      () => this.api.getInvestigations(agentKey),
      { staleTime: DEFAULT_STALE_TIME_MS },
    );
    void this.prefetch(
      buildOpenInsightsKey(scope),
      () => loadOpenInsights(this.api, agentKey),
      { staleTime: DEFAULT_STALE_TIME_MS },
    );
    if (viewer) return;
    void this.prefetch([...scope, "goal"], () => this.api.getGoal(agentKey), {
      staleTime: DEFAULT_STALE_TIME_MS,
    });
    void this.prefetch(
      [...scope, "memories"],
      () => this.api.getMemories(agentKey),
      { staleTime: DEFAULT_STALE_TIME_MS },
    );
    void this.prefetch(
      [...scope, "effective-config"],
      () => this.api.getConfig(agentKey),
      { staleTime: 5 * 60_000 },
    );
  }

  /**
   * Polls `/api/investigations` every `POLL_INTERVAL_MS` while any
   * investigation for `agentKey` is running, pending, or scheduled, pausing
   * automatically while the browser tab is hidden and resuming immediately on
   * visibility return.
   */
  watchActiveInvestigations(agentKey: AgentKey): () => void {
    let disposed = false;

    const tick = async () => {
      if (disposed || isDocumentHidden()) return;
      const scope = buildAgentScope(agentKey);
      const list = this.getData<InvestigationListItem[]>([
        ...scope,
        "investigations",
      ]);
      const inFlight = listInFlightInvestigations(list).length;
      const scheduled = listScheduledInvestigations(list).length;

      if (inFlight > 0 || scheduled > 0) {
        const record = this.getOrCreateRecord<InvestigationListItem[]>(
          [...scope, "investigations"],
          DEFAULT_STALE_TIME_MS,
        );
        record.fetcher = () => this.api.getInvestigations(agentKey);
        await this.executeFetch(record).catch(() => {});
        // Also refresh any active day-filtered list queries under the same prefix.
        for (const entry of [...this.entries.values()]) {
          if (
            entry !== record &&
            hasKeyPrefix(entry.key, [...scope, "investigations"])
          ) {
            this.invalidateRecord(entry, "active");
          }
        }
      }
    };

    const timer = setInterval(() => {
      void tick();
    }, POLL_INTERVAL_MS);

    const onVisibility = () => {
      if (!isDocumentHidden()) {
        void tick();
      }
    };
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onVisibility);
    }

    return () => {
      disposed = true;
      clearInterval(timer);
      if (typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onVisibility);
      }
    };
  }

  /** Persists successful `["aqua", ...]` entries to `localStorage` immediately. */
  flush(): void {
    if (this.writeTimer !== null) {
      clearTimeout(this.writeTimer);
      this.writeTimer = null;
    }
    const store = readStorage();
    if (!store) return;

    const persisted: PersistedEntry[] = [];
    for (const record of this.entries.values()) {
      const s = record.state();
      if (s.status !== "success") continue;
      if (record.key[0] !== "aqua") continue;
      persisted.push({
        key: record.key,
        data: s.data,
        updatedAt: s.updatedAt,
      });
    }
    try {
      store.setItem(STORAGE_KEY, JSON.stringify(persisted));
    } catch {
      // Over quota: clear rather than wedging subsequent writes.
      store.removeItem(STORAGE_KEY);
    }
  }

  /** Overrides the maximum LRU cache size (for deterministic unit tests). */
  setMaxEntriesForTest(limit: number): void {
    this.maxEntries = Math.max(1, limit);
    this.evictIfNeeded();
  }

  /** Clears in-memory state (for isolated unit tests). */
  clearForTest(): void {
    if (this.writeTimer !== null) {
      clearTimeout(this.writeTimer);
      this.writeTimer = null;
    }
    this.entries.clear();
    this.inFlight.clear();
    this.maxEntries = DEFAULT_MAX_ENTRIES;
  }

  private invalidateRecord(
    record: CacheRecord,
    refetch: "active" | "all" | "none",
  ): void {
    record.generation += 1;
    record.invalidated = true;
    this.inFlight.delete(record.serializedKey);
    const shouldRefetch =
      refetch === "all" || (refetch === "active" && record.subscribers > 0);
    if (shouldRefetch && record.fetcher) {
      void this.executeFetch(record).catch(() => {});
    } else {
      this.clearStaleFetching(record);
    }
  }

  private clearStaleFetching(record: CacheRecord): void {
    if (this.inFlight.has(record.serializedKey)) return;
    const current = record.state();
    if (!current.isFetching) return;
    const nextStatus: QueryStatus =
      current.status === "loading" && current.data === undefined
        ? current.error !== undefined
          ? "error"
          : "idle"
        : current.status;
    record.state.set({
      ...current,
      status: nextStatus,
      isFetching: false,
    });
  }

  private touch(record: CacheRecord): void {
    if (!this.entries.has(record.serializedKey)) return;
    this.entries.delete(record.serializedKey);
    this.entries.set(record.serializedKey, record);
  }

  private evictIfNeeded(): void {
    if (this.entries.size <= this.maxEntries) return;
    for (const [key, record] of this.entries) {
      if (this.entries.size <= this.maxEntries) break;
      if (record.subscribers > 0 || this.inFlight.has(key)) continue;
      this.entries.delete(key);
    }
  }

  private getOrCreateRecord<T>(
    key: readonly unknown[],
    staleTime: number,
  ): CacheRecord<T> {
    const serializedKey = serializeKey(key);
    const existing = this.entries.get(serializedKey);
    if (existing) {
      this.touch(existing);
      return existing as CacheRecord<T>;
    }
    const record: CacheRecord<T> = {
      key,
      serializedKey,
      state: signal<QueryState<T>>({
        status: "idle",
        data: undefined,
        error: undefined,
        updatedAt: 0,
        isFetching: false,
      }),
      staleTime,
      invalidated: false,
      generation: 0,
      subscribers: 0,
    };
    this.entries.set(serializedKey, record as CacheRecord);
    this.evictIfNeeded();
    return record;
  }

  private isStale(record: CacheRecord): boolean {
    const s = record.state();
    if (s.isFetching) return false;
    if (record.invalidated) return true;
    if (s.status === "idle") return true;
    return Date.now() - s.updatedAt >= record.staleTime;
  }

  private executeFetch<T>(record: CacheRecord<T>): Promise<T | undefined> {
    const fetcher = record.fetcher;
    if (!fetcher) return Promise.resolve(record.state().data);

    const active = this.inFlight.get(record.serializedKey);
    if (active) return active as Promise<T | undefined>;

    const fetchGeneration = record.generation;
    // A view's fetcher reads its inputs (the agent, a filter) when it runs.
    // Once the last view has left the key, a retry would read the inputs of
    // another key and store the answer under this one.
    const watched = record.subscribers > 0;
    const prev = record.state();
    record.state.set({
      ...prev,
      status: prev.data === undefined ? "loading" : prev.status,
      isFetching: true,
    });

    const runWithRetries = async (): Promise<T | undefined> => {
      let attempt = 0;
      while (true) {
        try {
          const data = await fetcher();
          if (record.generation !== fetchGeneration) {
            // Stale answer from before an invalidation or setData: discard.
            this.clearStaleFetching(record);
            return undefined;
          }
          record.invalidated = false;
          record.state.set({
            status: "success",
            data,
            error: undefined,
            updatedAt: Date.now(),
            isFetching: false,
          });
          this.schedulePersist();
          return data;
        } catch (error: unknown) {
          if (record.generation !== fetchGeneration) {
            this.clearStaleFetching(record);
            return undefined;
          }
          if (attempt < DEFAULT_MAX_RETRIES && isRetryableError(error)) {
            const delayMs = RETRY_BASE_DELAY_MS * 2 ** attempt;
            attempt += 1;
            await waitMs(delayMs);
            if (record.generation !== fetchGeneration) {
              this.clearStaleFetching(record);
              return undefined;
            }
            if (watched && record.subscribers === 0) {
              // The entry of this read is released first: the state is
              // reset only for a key with no read in flight, and a state
              // left at "fetching" would keep the next view from reading.
              if (this.inFlight.get(record.serializedKey) === promise) {
                this.inFlight.delete(record.serializedKey);
              }
              this.clearStaleFetching(record);
              return undefined;
            }
            continue;
          }
          const current = record.state();
          record.invalidated = false;
          record.state.set({
            ...current,
            status: "error",
            error,
            updatedAt: Date.now(),
            isFetching: false,
          });
          return undefined;
        }
      }
    };

    const promise: Promise<T | undefined> = runWithRetries().finally(() => {
      if (this.inFlight.get(record.serializedKey) === promise) {
        this.inFlight.delete(record.serializedKey);
      }
    });

    this.inFlight.set(record.serializedKey, promise);
    return promise;
  }

  private hydrate(): void {
    const store = readStorage();
    if (!store) return;
    for (const retired of RETIRED_STORAGE_KEYS) {
      try {
        store.removeItem(retired);
      } catch {
        // Ignore storage errors.
      }
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(store.getItem(STORAGE_KEY) ?? "[]");
    } catch {
      store.removeItem(STORAGE_KEY);
      return;
    }
    if (!Array.isArray(parsed)) return;

    const cutoff = Date.now() - MAX_AGE_MS;
    for (const entry of parsed as PersistedEntry[]) {
      if (
        !entry ||
        !Array.isArray(entry.key) ||
        typeof entry.updatedAt !== "number" ||
        entry.updatedAt < cutoff
      ) {
        continue;
      }
      const record = this.getOrCreateRecord(entry.key, DEFAULT_STALE_TIME_MS);
      record.state.set({
        status: "success",
        data: entry.data,
        error: undefined,
        updatedAt: entry.updatedAt,
        isFetching: false,
      });
    }
  }

  private schedulePersist(): void {
    if (this.writeTimer !== null) clearTimeout(this.writeTimer);
    this.writeTimer = setTimeout(() => {
      this.flush();
    }, WRITE_DEBOUNCE_MS);
  }

  private installFlushListeners(): void {
    if (typeof window === "undefined" || typeof document === "undefined")
      return;
    const onPageHide = () => this.flush();
    const onVisibilityChange = () => {
      if (document.visibilityState === "hidden") this.flush();
    };
    window.addEventListener("pagehide", onPageHide);
    document.addEventListener("visibilitychange", onVisibilityChange);
    this.destroyRef.onDestroy(() => {
      if (this.writeTimer !== null) clearTimeout(this.writeTimer);
      window.removeEventListener("pagehide", onPageHide);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    });
  }
}
