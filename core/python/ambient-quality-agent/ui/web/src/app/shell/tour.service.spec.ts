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
import { TestBed } from "@angular/core/testing";
import { provideRouter, Router } from "@angular/router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { AquaHttpService } from "../api/aqua-http";
import { AgentContext } from "../data/agent-context";
import { QueryCache } from "../data/query-cache";
import { buildOpenInsightsKey } from "../data/query-keys";
import { buildInvestigation } from "../lib/__fixtures__/investigations";
import { buildAgentScope } from "../lib/aqua-types";
import { TourService } from "./tour.service";
import {
  resolveLatestInvestigationPage,
  resolveTopInsightPage,
  resolveTourPages,
  TOUR_STEPS,
  WRITE_STEPS,
} from "./tour-steps";

describe("TourService", () => {
  let service: TourService;
  let agentContext: AgentContext;
  let cache: QueryCache;
  let api: AquaHttpService;
  let httpMock: HttpTestingController;
  let router: Router;

  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
      ],
    });
    service = TestBed.inject(TourService);
    agentContext = TestBed.inject(AgentContext);
    cache = TestBed.inject(QueryCache);
    api = TestBed.inject(AquaHttpService);
    httpMock = TestBed.inject(HttpTestingController);
    router = TestBed.inject(Router);
    cache.clearForTest();
  });

  afterEach(() => {
    for (const meta of document.querySelectorAll('meta[name="aqua-viewer"]')) {
      meta.remove();
    }
    cache.clearForTest();
    window.localStorage.clear();
  });

  it("manages start, show, and end transitions", () => {
    expect(service.isOpen()).toBe(false);
    expect(service.stepIndex()).toBeNull();
    expect(service.steps().length).toBe(TOUR_STEPS.length);

    service.start();
    expect(service.isOpen()).toBe(true);
    expect(service.stepIndex()).toBe(0);

    service.show(5);
    expect(service.stepIndex()).toBe(5);

    service.show(-3);
    expect(service.stepIndex()).toBe(0);

    // Clamps show() to the last step.
    service.show(999);
    expect(service.stepIndex()).toBe(TOUR_STEPS.length - 1);

    service.end();
    expect(service.isOpen()).toBe(false);
    expect(service.stepIndex()).toBeNull();
  });

  it("orders insight-actions before insight-evidence to match top-to-bottom page layout", () => {
    const actionsIndex = TOUR_STEPS.findIndex(
      (step) => step.target === "insight-actions",
    );
    const evidenceIndex = TOUR_STEPS.findIndex(
      (step) => step.target === "insight-evidence",
    );
    expect(actionsIndex).toBeGreaterThan(-1);
    expect(evidenceIndex).toBeGreaterThan(actionsIndex);
  });

  it("filters out write steps in read-only viewer mode", () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);
    agentContext.refreshViewerMode();

    const targets = service.steps().map((step) => step.target);
    for (const writeTarget of WRITE_STEPS) {
      expect(targets).not.toContain(writeTarget);
    }
    expect(targets).toContain("insights-toolbar");
    expect(targets.length).toBe(TOUR_STEPS.length - WRITE_STEPS.size);
  });

  it("resolves top open insight segments on cold cache (filtering to open statuses) and avoids double percent-encoding", async () => {
    const scope = buildAgentScope("agent-a");

    // Cold cache uses loadOpenInsights (NEW + RECURRING only); empty returns null.
    const emptyPromise = resolveTopInsightPage({
      cache,
      api,
      agentKey: "agent-a",
    });
    const reqs = httpMock.match((r) => r.url.startsWith("/api/insights"));
    expect(reqs.length).toBe(2);
    expect(
      reqs
        .map((r) => r.request.params.get("status") ?? r.request.url)
        .join(" "),
    ).toContain("NEW");
    expect(
      reqs
        .map((r) => r.request.params.get("status") ?? r.request.url)
        .join(" "),
    ).toContain("RECURRING");
    for (const req of reqs) req.flush({ insights: [], total: 0 });
    expect(await emptyPromise).toBeNull();

    // Cached open insights return raw segments so Angular Router encodes once (no %25 double encoding).
    const specialId = "ins:a b%100";
    cache.setData(buildOpenInsightsKey(scope), {
      insights: [
        { insight_id: "ins-low", label: "Low", impact: 2 },
        { insight_id: specialId, label: "Top", impact: 15 },
      ],
      total: 2,
      daily_totals: null,
      truncated: false,
    });
    const segments = await resolveTopInsightPage({
      cache,
      api,
      agentKey: "agent-a",
    });
    expect(segments).toEqual(["/insights", specialId]);
    const serialized = router.serializeUrl(
      router.createUrlTree([...(segments ?? [])]),
    );
    expect(serialized).toBe("/insights/ins:a%20b%25100");
    expect(serialized).not.toContain("%2525");
  });

  it("deduplicates shared page resolvers within a single resolveTourPages pass", async () => {
    const sharedResolver = vi.fn(async () => ["/insights", "ins-1"] as const);
    const steps = [
      { target: "a", title: "A", body: "A", page: sharedResolver },
      { target: "b", title: "B", body: "B", page: sharedResolver },
      { target: "c", title: "C", body: "C", page: ["/"] as const },
    ];
    const resolved = await resolveTourPages(steps, {
      cache,
      api,
      agentKey: undefined,
    });
    expect(sharedResolver).toHaveBeenCalledTimes(1);
    expect(resolved).toEqual([
      ["/insights", "ins-1"],
      ["/insights", "ins-1"],
      ["/"],
    ]);
  });

  it("resolves latest finished investigation segments, falling back to any investigation or null", async () => {
    const scope = buildAgentScope("agent-b");

    cache.setData([...scope, "investigations"], []);
    expect(
      await resolveLatestInvestigationPage({ cache, api, agentKey: "agent-b" }),
    ).toBeNull();

    cache.setData(
      [...scope, "investigations"],
      [
        buildInvestigation({
          investigation_id: "inv-old-done",
          status: "done",
          created_at: "2026-12-01T10:00:00Z",
        }),
        buildInvestigation({
          investigation_id: "inv:new done%2",
          status: "done",
          created_at: "2026-12-03T10:00:00Z",
        }),
        buildInvestigation({
          investigation_id: "inv-running",
          status: "running",
          created_at: "2026-12-04T10:00:00Z",
        }),
      ],
    );
    expect(
      await resolveLatestInvestigationPage({ cache, api, agentKey: "agent-b" }),
    ).toEqual(["/investigations", "inv:new done%2"]);

    cache.setData(
      [...scope, "investigations"],
      [
        buildInvestigation({
          investigation_id: "inv-pending",
          status: "pending",
          created_at: "2026-12-05T10:00:00Z",
        }),
      ],
    );
    expect(
      await resolveLatestInvestigationPage({ cache, api, agentKey: "agent-b" }),
    ).toEqual(["/investigations", "inv-pending"]);

    // Handles investigations without parseable timestamps.
    cache.setData(
      [...scope, "investigations"],
      [
        buildInvestigation({
          investigation_id: "inv-undated",
          status: "done",
          created_at: "",
          window_end: undefined,
        }),
      ],
    );
    expect(
      await resolveLatestInvestigationPage({ cache, api, agentKey: "agent-b" }),
    ).toEqual(["/investigations", "inv-undated"]);
  });
});
