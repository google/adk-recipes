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

import { provideHttpClient } from "@angular/common/http";
import {
  HttpTestingController,
  provideHttpClientTesting,
} from "@angular/common/http/testing";
import { type DestroyRef, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  buildAgentScope,
  HttpError,
  type InvestigationListItem,
} from "../lib/aqua-types";
import { POLL_INTERVAL_MS } from "../lib/investigation-state";
import type { OpenInsights } from "./open-insights";
import { QueryCache, type QueryRef } from "./query-cache";
import {
  buildInFlightKey,
  buildInvestigationsPageKey,
  buildNewestDoneKey,
  buildOpenInsightsKey,
} from "./query-keys";

/**
 * Watches one fixed key as a mounted view does.
 *
 * @param cache - The cache under test.
 * @param key - The key of the read.
 * @param fetcher - The read.
 * @param opts - The options of `watch()`.
 * @returns The reactive reference of the read.
 */
function watchKey<T>(
  cache: QueryCache,
  key: readonly unknown[],
  fetcher: () => Promise<T>,
  opts?: { staleTime?: number },
): QueryRef<T> {
  const ref = TestBed.runInInjectionContext(() =>
    cache.watch(() => key, fetcher, opts),
  );
  TestBed.flushEffects();
  return ref;
}

/** The open insights are read as one request per open status. */
const OPEN_INSIGHT_STATUSES = ["NEW", "RECURRING"] as const;

describe("QueryCache", () => {
  let httpMock: HttpTestingController;

  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [provideHttpClient(), provideHttpClientTesting()],
    });
    httpMock = TestBed.inject(HttpTestingController);
  });

  afterEach(() => {
    httpMock.verify();
    window.localStorage.clear();
    for (const meta of document.querySelectorAll('meta[name="aqua-viewer"]')) {
      meta.remove();
    }
  });

  it("hydrates fresh aqua.query-cache.v2 entries and drops retired v1 key", () => {
    window.localStorage.setItem("aqua.query-cache.v1", "[]");
    window.localStorage.setItem(
      "aqua.query-cache.v2",
      JSON.stringify([
        {
          key: ["aqua", "agent", null, "stats"],
          data: { investigations: 7 },
          updatedAt: Date.now(),
        },
        {
          key: ["aqua", "agent", null, "expired"],
          data: { old: true },
          updatedAt: Date.now() - 48 * 60 * 60 * 1000,
        },
      ]),
    );

    const cache = TestBed.inject(QueryCache);
    expect(window.localStorage.getItem("aqua.query-cache.v1")).toBeNull();
    expect(cache.getData(["aqua", "agent", null, "stats"])).toEqual({
      investigations: 7,
    });
    expect(cache.getData(["aqua", "agent", null, "expired"])).toBeUndefined();
  });

  it("persists only aqua-prefixed entries on flush and invalidates by prefix", async () => {
    const cache = TestBed.inject(QueryCache);
    cache.setData(["aqua", "agent", "a", "stats"], { investigations: 3 });
    cache.setData(["other", "ephemeral"], { ok: true });
    cache.flush();

    const stored = JSON.parse(
      window.localStorage.getItem("aqua.query-cache.v2") ?? "[]",
    ) as Array<{ key: unknown[] }>;
    expect(stored).toHaveLength(1);
    expect(stored[0]?.key).toEqual(["aqua", "agent", "a", "stats"]);

    const fetcher = vi.fn().mockResolvedValue({ investigations: 9 });
    const ref = watchKey(cache, ["aqua", "agent", "a", "stats"], fetcher, {
      staleTime: 60_000,
    });
    expect(ref.data()).toEqual({ investigations: 3 });
    expect(fetcher).not.toHaveBeenCalled();

    cache.invalidatePrefix(["aqua", "agent", "a"]);
    await Promise.resolve();
    await Promise.resolve();
    expect(fetcher).toHaveBeenCalledOnce();
    expect(ref.data()).toEqual({ investigations: 9 });
  });

  it("prefetches the investigations, the open insights, the goal, the memories and the configuration in normal mode", () => {
    const cache = TestBed.inject(QueryCache);

    cache.prefetchForAgent("alpha");

    const openReqs = OPEN_INSIGHT_STATUSES.map((status) =>
      httpMock.expectOne(
        `/api/insights?status=${status}&pageSize=100&orderBy=impact&dailyDays=31&dailyTrigger=ambient&agent_key=alpha`,
      ),
    );
    const invReq = httpMock.expectOne("/api/investigations?agent_key=alpha");
    const goalReq = httpMock.expectOne("/api/goal?agent_key=alpha");
    const memReq = httpMock.expectOne("/api/memories?agent_key=alpha");
    const cfgReq = httpMock.expectOne("/api/config?agent_key=alpha");

    for (const req of openReqs) req.flush({ insights: [], total: 0 });
    invReq.flush({ investigations: [] });
    goalReq.flush({ goal: null, available: false });
    memReq.flush({ memories: [], available: false });
    cfgReq.flush({ config: {} });

    expect(goalReq.request.method).toBe("GET");
    expect(memReq.request.method).toBe("GET");
    expect(cfgReq.request.method).toBe("GET");
  });

  it("prefetches only the investigations and the open insights in viewer mode", () => {
    const cache = TestBed.inject(QueryCache);
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);

    cache.prefetchForAgent("alpha");

    const openReqs = OPEN_INSIGHT_STATUSES.map((status) =>
      httpMock.expectOne(
        `/api/insights?status=${status}&pageSize=100&orderBy=impact&dailyDays=31&dailyTrigger=ambient&agent_key=alpha`,
      ),
    );
    const invReq = httpMock.expectOne("/api/investigations?agent_key=alpha");

    for (const req of openReqs) req.flush({ insights: [], total: 0 });
    invReq.flush({ investigations: [] });

    // Goal, memories, and config must NOT be fetched in viewer mode.
    httpMock.expectNone("/api/goal?agent_key=alpha");
    httpMock.expectNone("/api/memories?agent_key=alpha");
    httpMock.expectNone("/api/config?agent_key=alpha");
    expect(invReq.request.method).toBe("GET");
  });

  it("stores the open insights of the prefetch under their key, as an object with an insights field", async () => {
    const cache = TestBed.inject(QueryCache);
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);

    cache.prefetchForAgent("alpha");
    httpMock.expectOne("/api/investigations?agent_key=alpha").flush({});
    const totals = {
      start_day: "2026-11-05",
      end_day: "2026-12-05",
      trigger: "ambient",
      days: [],
    };
    for (const status of OPEN_INSIGHT_STATUSES) {
      httpMock
        .expectOne((r) => r.url.startsWith(`/api/insights?status=${status}&`))
        .flush({
          insights: [{ insight_id: `ins-${status}` }],
          total: 1,
          daily_totals: totals,
        });
    }
    await vi.waitFor(() => {
      expect(
        cache.getData(buildOpenInsightsKey(buildAgentScope("alpha"))),
      ).toBeDefined();
    });

    const open = cache.getData<OpenInsights>(
      buildOpenInsightsKey(buildAgentScope("alpha")),
    );
    expect(open?.insights.map((insight) => insight.insight_id)).toEqual([
      "ins-NEW",
      "ins-RECURRING",
    ]);
    expect(open?.total).toBe(2);
    expect(open?.daily_totals).toEqual(totals);
    expect(open?.truncated).toBe(false);
  });

  it("the paged and in-flight keys are invalidated with the investigations prefix", async () => {
    const cache = TestBed.inject(QueryCache);
    const scope = buildAgentScope("alpha");
    const keys = [
      buildInvestigationsPageKey(scope, { page: 2, status: ["failed"] }),
      buildInFlightKey(scope),
      buildNewestDoneKey(scope),
    ];
    const fetchers = keys.map((key, index) => {
      cache.setData(key, { investigations: [], total: index });
      const fetcher = vi
        .fn()
        .mockResolvedValue({ investigations: [], total: index + 10 });
      // A page watches its read: the entry is active.
      watchKey(cache, key, fetcher, { staleTime: 60_000 });
      return fetcher;
    });
    // A key of another agent, and one outside the prefix, stay as they are.
    const otherAgent = vi.fn().mockResolvedValue({});
    cache.setData(buildInFlightKey(buildAgentScope("beta")), {});
    watchKey(cache, buildInFlightKey(buildAgentScope("beta")), otherAgent, {
      staleTime: 60_000,
    });
    const openInsights = vi.fn().mockResolvedValue({ insights: [] });
    cache.setData(buildOpenInsightsKey(scope), { insights: [] });
    watchKey(cache, buildOpenInsightsKey(scope), openInsights, {
      staleTime: 60_000,
    });
    for (const fetcher of fetchers) expect(fetcher).not.toHaveBeenCalled();

    cache.invalidatePrefix([...scope, "investigations"]);
    await Promise.resolve();
    await Promise.resolve();

    for (const fetcher of fetchers) expect(fetcher).toHaveBeenCalledOnce();
    expect(cache.getData(keys[1] ?? [])).toEqual({
      investigations: [],
      total: 11,
    });
    expect(otherAgent).not.toHaveBeenCalled();
    expect(openInsights).not.toHaveBeenCalled();

    // The insights prefix reaches the open insights.
    cache.invalidatePrefix([...scope, "insights"]);
    await Promise.resolve();
    await Promise.resolve();
    expect(openInsights).toHaveBeenCalledOnce();
  });

  it("discards stale pre-invalidation responses when an older fetch settles late", async () => {
    const cache = TestBed.inject(QueryCache);
    let resolveFirst!: (val: string) => void;
    let resolveSecond!: (val: string) => void;
    let calls = 0;

    const fetcher = () => {
      calls += 1;
      return new Promise<string>((resolve) => {
        if (calls === 1) resolveFirst = resolve;
        else resolveSecond = resolve;
      });
    };

    const ref = watchKey(cache, ["aqua", "race"], fetcher, {
      staleTime: 60_000,
    });
    await Promise.resolve();
    expect(calls).toBe(1);

    // Invalidate while fetch #1 is still in flight -> starts fetch #2.
    cache.invalidateKey(["aqua", "race"]);
    expect(calls).toBe(2);

    // Fetch #2 finishes first with fresh data; fetch #1 settles late with stale data.
    resolveSecond("fresh");
    await Promise.resolve();
    await Promise.resolve();
    expect(ref.data()).toBe("fresh");

    resolveFirst("stale");
    await Promise.resolve();
    await Promise.resolve();
    expect(ref.data()).toBe("fresh");
  });

  it("refetches only actively observed keys on invalidation and drops unmounted watch() consumers", async () => {
    const cache = TestBed.inject(QueryCache);
    const prefetchedFetcher = vi.fn().mockResolvedValue("prefetched");
    await cache.prefetch(["aqua", "scope", "prefetched"], prefetchedFetcher);
    expect(prefetchedFetcher).toHaveBeenCalledTimes(1);

    const destroyCallbacks: Array<() => void> = [];
    const fakeDestroyRef: DestroyRef = {
      destroyed: false,
      onDestroy(cb: () => void) {
        destroyCallbacks.push(cb);
        return () => {};
      },
    };
    const keySig = signal<readonly unknown[]>(["aqua", "scope", "watched"]);
    const watchedFetcher = vi.fn().mockResolvedValue("v1");
    const ref = TestBed.runInInjectionContext(() =>
      cache.watch(() => keySig(), watchedFetcher, {
        destroyRef: fakeDestroyRef,
      }),
    );
    TestBed.flushEffects();
    await Promise.resolve();
    await Promise.resolve();
    expect(ref.data()).toBe("v1");
    expect(watchedFetcher).toHaveBeenCalledTimes(1);

    // Prefix invalidation refetches active watch(), but does NOT refetch prefetched-only entry.
    watchedFetcher.mockResolvedValue("v2");
    cache.invalidatePrefix(["aqua", "scope"]);
    await Promise.resolve();
    await Promise.resolve();
    expect(watchedFetcher).toHaveBeenCalledTimes(2);
    expect(prefetchedFetcher).toHaveBeenCalledTimes(1);

    // Destroying the watch() subscriber prevents subsequent background refetches.
    for (const cb of destroyCallbacks) cb();
    cache.invalidatePrefix(["aqua", "scope"]);
    await Promise.resolve();
    expect(watchedFetcher).toHaveBeenCalledTimes(2);
  });

  it("evicts least-recently-used entries once cache exceeds maxEntries", () => {
    const cache = TestBed.inject(QueryCache);
    cache.setMaxEntriesForTest(2);

    cache.setData(["aqua", "k1"], 1);
    cache.setData(["aqua", "k2"], 2);
    // Touch k1 so k2 becomes the oldest LRU entry.
    expect(cache.getData(["aqua", "k1"])).toBe(1);

    cache.setData(["aqua", "k3"], 3);
    expect(cache.getData(["aqua", "k1"])).toBe(1);
    expect(cache.getData(["aqua", "k2"])).toBeUndefined();
    expect(cache.getData(["aqua", "k3"])).toBe(3);
  });

  it("resets isFetching and loading when an in-flight fetch is invalidated without refetching", async () => {
    const cache = TestBed.inject(QueryCache);
    let resolvePending!: (val: string) => void;
    let calls = 0;

    const fetcher = () => {
      calls += 1;
      if (calls === 1) {
        return new Promise<string>((resolve) => {
          resolvePending = resolve;
        });
      }
      return Promise.resolve("fresh-after-reset");
    };

    const ref = watchKey(cache, ["aqua", "cancel-no-refetch"], fetcher, {
      staleTime: 60_000,
    });
    await Promise.resolve();
    expect(calls).toBe(1);
    expect(ref.isFetching()).toBe(true);
    expect(ref.loading()).toBe(true);

    // Invalidate with refetch: "none" while fetch #1 is still in flight.
    cache.invalidateKey(["aqua", "cancel-no-refetch"], { refetch: "none" });
    expect(ref.isFetching()).toBe(false);
    expect(ref.loading()).toBe(false);
    expect(ref.state().status).toBe("idle");

    // Late resolution from fetch #1 is discarded and leaves isFetching false.
    resolvePending("stale");
    await Promise.resolve();
    await Promise.resolve();
    expect(ref.data()).toBeUndefined();
    expect(ref.isFetching()).toBe(false);
    expect(ref.loading()).toBe(false);

    // Because isFetching was reset, a later watch() sees the entry as stale and fetches.
    const nextRef = watchKey(cache, ["aqua", "cancel-no-refetch"], fetcher, {
      staleTime: 60_000,
    });
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(calls).toBe(2);
    expect(nextRef.data()).toBe("fresh-after-reset");
    expect(nextRef.isFetching()).toBe(false);

    // Background refresh on an existing success entry also clears isFetching on refetch: "none".
    let resolveBg!: (val: string) => void;
    const bgRef = watchKey(
      cache,
      ["aqua", "cancel-with-data"],
      () =>
        new Promise<string>((resolve) => {
          resolveBg = resolve;
        }),
      { staleTime: 60_000 },
    );
    cache.setData(["aqua", "cancel-with-data"], "existing");
    void bgRef.refresh();
    expect(bgRef.isFetching()).toBe(true);
    expect(bgRef.data()).toBe("existing");

    cache.invalidateKey(["aqua", "cancel-with-data"], { refetch: "none" });
    expect(bgRef.isFetching()).toBe(false);
    expect(bgRef.state().status).toBe("success");
    expect(bgRef.data()).toBe("existing");

    resolveBg("stale-bg");
    await Promise.resolve();
    await Promise.resolve();
    expect(bgRef.data()).toBe("existing");
    expect(bgRef.isFetching()).toBe(false);
  });

  it("protects watched records from LRU eviction", async () => {
    const cache = TestBed.inject(QueryCache);
    cache.setMaxEntriesForTest(2);

    let version = 1;
    const fetcher = vi.fn(async () => `v${version}`);
    const activeRef = watchKey(cache, ["aqua", "active-query"], fetcher, {
      staleTime: 60_000,
    });
    await Promise.resolve();
    await Promise.resolve();
    expect(activeRef.data()).toBe("v1");

    // Overflow the LRU cap with unobserved entries; active-query must stay resident.
    cache.setData(["aqua", "ephemeral-1"], "e1");
    cache.setData(["aqua", "ephemeral-2"], "e2");
    cache.setData(["aqua", "ephemeral-3"], "e3");

    expect(cache.getData(["aqua", "active-query"])).toBe("v1");
    expect(cache.getData(["aqua", "ephemeral-1"])).toBeUndefined();
    expect(cache.getData(["aqua", "ephemeral-2"])).toBeUndefined();
    expect(cache.getData(["aqua", "ephemeral-3"])).toBe("e3");

    // Prefix invalidation must still reach the record held by activeRef.
    version = 2;
    cache.invalidatePrefix(["aqua"]);
    await Promise.resolve();
    await Promise.resolve();
    expect(activeRef.data()).toBe("v2");
  });

  it("retries transient 503 errors with exponential backoff and skips retries on permanent 404", async () => {
    vi.useFakeTimers();
    try {
      const cache = TestBed.inject(QueryCache);

      // Transient 503 fails twice, then succeeds on 3rd attempt (300ms + 600ms backoff).
      let transientCalls = 0;
      const transientRef = watchKey(
        cache,
        ["aqua", "transient"],
        async () => {
          transientCalls += 1;
          if (transientCalls <= 2) {
            throw new HttpError("upstream unavailable", 503);
          }
          return "recovered";
        },
        { staleTime: 60_000 },
      );

      await Promise.resolve();
      await Promise.resolve();
      expect(transientCalls).toBe(1);

      await vi.advanceTimersByTimeAsync(300);
      expect(transientCalls).toBe(2);

      await vi.advanceTimersByTimeAsync(600);
      expect(transientCalls).toBe(3);
      expect(transientRef.data()).toBe("recovered");

      // Permanent 404 fails immediately with zero retries.
      const permanentFetcher = vi
        .fn()
        .mockRejectedValue(new HttpError("not found", 404));
      const permanentRef = watchKey(
        cache,
        ["aqua", "perm-404"],
        permanentFetcher,
        {
          staleTime: 60_000,
        },
      );
      await vi.advanceTimersByTimeAsync(2000);
      expect(permanentFetcher).toHaveBeenCalledTimes(1);
      expect(permanentRef.error()).toBeInstanceOf(HttpError);
    } finally {
      vi.useRealTimers();
    }
  });

  it("drops the retry of a read that its last view left during the backoff", async () => {
    vi.useFakeTimers();
    try {
      const cache = TestBed.inject(QueryCache);
      const agent = signal("alpha");
      // The fetcher reads the agent when it runs, as a view's fetcher does.
      const fetcher = vi.fn(async () => {
        if (agent() === "alpha") throw new HttpError("unavailable", 503);
        return `data of ${agent()}`;
      });
      TestBed.runInInjectionContext(() =>
        cache.watch(() => ["aqua", "agent", agent(), "stats"], fetcher),
      );
      TestBed.flushEffects();
      await Promise.resolve();
      await Promise.resolve();
      expect(fetcher).toHaveBeenCalledTimes(1);

      // The view moves to another agent while the first read waits to retry.
      agent.set("beta");
      TestBed.flushEffects();
      await vi.advanceTimersByTimeAsync(2000);

      expect(cache.getData(["aqua", "agent", "beta", "stats"])).toBe(
        "data of beta",
      );
      expect(
        cache.getData(["aqua", "agent", "alpha", "stats"]),
      ).toBeUndefined();
      expect(fetcher).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("reads a key again after the retry of its read was dropped", async () => {
    vi.useFakeTimers();
    try {
      const cache = TestBed.inject(QueryCache);
      const agent = signal("alpha");
      let isAlphaUp = false;
      const fetcher = vi.fn(async () => {
        if (agent() === "alpha" && !isAlphaUp) {
          throw new HttpError("unavailable", 503);
        }
        return `data of ${agent()}`;
      });
      const ref = TestBed.runInInjectionContext(() =>
        cache.watch(() => ["aqua", "agent", agent(), "stats"], fetcher),
      );
      TestBed.flushEffects();
      await Promise.resolve();
      await Promise.resolve();

      // The view leaves during the backoff, and the retry is dropped.
      agent.set("beta");
      TestBed.flushEffects();
      await vi.advanceTimersByTimeAsync(2000);
      expect(ref.data()).toBe("data of beta");

      // The view comes back, and the server answers.
      isAlphaUp = true;
      agent.set("alpha");
      TestBed.flushEffects();
      await vi.advanceTimersByTimeAsync(0);

      expect(ref.data()).toBe("data of alpha");
      expect(ref.isFetching()).toBe(false);
      expect(ref.loading()).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("pauses active-investigation polling when the document is hidden and resumes on visibility", async () => {
    vi.useFakeTimers();
    const origVis = Object.getOwnPropertyDescriptor(
      Document.prototype,
      "visibilityState",
    );
    let currentVisibility: DocumentVisibilityState = "hidden";
    Object.defineProperty(document, "visibilityState", {
      configurable: true,
      get: () => currentVisibility,
    });

    try {
      const cache = TestBed.inject(QueryCache);
      const running: InvestigationListItem = {
        investigation_id: "inv-live",
        observed_agent_key: "alpha",
        created_at: new Date().toISOString(),
        finished_at: null,
        status: "running",
        elapsed_seconds: null,
        metrics_passed: 0,
        metrics_failed: 0,
        metrics_errored: 0,
        error: null,
      };
      cache.setData(["aqua", "agent", "alpha", "investigations"], [running]);

      const stop = cache.watchActiveInvestigations("alpha");
      // Hidden tab: no polls fire even after multiple intervals.
      await vi.advanceTimersByTimeAsync(POLL_INTERVAL_MS * 2);
      httpMock.expectNone("/api/investigations?agent_key=alpha");

      // Tab returns to visible: immediate poll fires.
      currentVisibility = "visible";
      document.dispatchEvent(new Event("visibilitychange"));
      await Promise.resolve();
      const req = httpMock.expectOne("/api/investigations?agent_key=alpha");
      req.flush({ investigations: [running] });
      stop();
    } finally {
      if (origVis) {
        Object.defineProperty(document, "visibilityState", origVis);
      } else {
        delete (document as unknown as Record<string, unknown>)[
          "visibilityState"
        ];
      }
      vi.useRealTimers();
    }
  });
});
