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
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { HttpError, READ_TIMEOUT_MS } from "../lib/aqua-types";
import { AquaHttpService } from "./aqua-http";

describe("AquaHttpService", () => {
  let api: AquaHttpService;
  let httpMock: HttpTestingController;

  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [provideHttpClient(), provideHttpClientTesting()],
    });
    api = TestBed.inject(AquaHttpService);
    httpMock = TestBed.inject(HttpTestingController);
  });

  afterEach(() => {
    httpMock.verify();
  });

  it("attaches agent_key and normalizes insight defaults on getInsights", async () => {
    const promise = api.getInsights("my-agent", {
      orderBy: "impact",
      pageSize: 10,
    });
    const req = httpMock.expectOne(
      "/api/insights?pageSize=10&orderBy=impact&agent_key=my-agent",
    );
    expect(req.request.method).toBe("GET");
    req.flush({
      total: 1,
      insights: [{ insight_id: "ins-1", label: "Timeout" }],
    });

    const page = await promise;
    expect(page.total).toBe(1);
    expect(page.insights[0]?.diagnosis).toBe("");
    expect(page.insights[0]?.has_root_cause).toBe(false);
  });

  it("fills missing stats counters with zero", async () => {
    const promise = api.getStats("alpha");
    const req = httpMock.expectOne((r) =>
      r.url.startsWith("/api/stats?windowStart="),
    );
    expect(req.request.url).toContain("agent_key=alpha");
    req.flush({ stats: { investigations: 4 } });

    const stats = await promise;
    expect(stats.investigations).toBe(4);
    expect(stats.trajectories_evaluated).toBe(0);
  });

  it("reads the daily counters and the totals over the dashboard's 14 days and every trigger unless asked otherwise", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-05T09:30:00Z"));
    try {
      const plain = api.getDaily("alpha");
      httpMock
        .expectOne(
          "/api/daily?windowStart=2026-11-22T00%3A00%3A00.000Z&agent_key=alpha",
        )
        .flush({ days: [{ day: "2026-12-05", investigations_done: 3 }] });
      expect((await plain)[0]?.investigations_done).toBe(3);

      // 31 days, automatic investigations only.
      const month = api.getDaily("alpha", { days: 31, trigger: "ambient" });
      httpMock
        .expectOne(
          "/api/daily?windowStart=2026-11-05T00%3A00%3A00.000Z&trigger=ambient&agent_key=alpha",
        )
        .flush({});
      expect(await month).toEqual([]);

      const totals = api.getStats(undefined, { trigger: "ambient" });
      httpMock
        .expectOne(
          "/api/stats?windowStart=2026-11-22T00%3A00%3A00.000Z&trigger=ambient",
        )
        .flush({ stats: { trajectories_unread: 7 } });
      expect((await totals).trajectories_unread).toBe(7);
    } finally {
      vi.useRealTimers();
    }
  });

  it("getInsights sends dailyDays, dailyTrigger and pageToken only when set and keeps daily_totals", async () => {
    const plain = api.getInsights("alpha", { status: "NEW" });
    // Nothing of the three in a request that does not ask for them.
    httpMock
      .expectOne("/api/insights?status=NEW&agent_key=alpha")
      .flush({ total: 0, insights: [] });
    expect((await plain).daily_totals).toBeUndefined();

    const daily = api.getInsights("alpha", {
      status: "NEW",
      pageSize: 100,
      orderBy: "impact",
      page: 2,
      dailyDays: 31,
      dailyTrigger: "ambient",
      pageToken: "tok-2",
    });
    httpMock
      .expectOne(
        "/api/insights?status=NEW&pageSize=100&orderBy=impact&page=2&dailyDays=31&dailyTrigger=ambient&pageToken=tok-2&agent_key=alpha",
      )
      .flush({
        total: 1,
        insights: [
          {
            insight_id: "ins-1",
            label: "Timeout",
            first_seen_at: "2026-12-03T06:00:00+00:00",
            daily: [
              {
                day: "2026-12-03",
                trajectory_count: 67,
                estimated_trajectory_count: 73.2,
                investigations: 4,
              },
            ],
          },
        ],
        daily_totals: {
          start_day: "2026-11-05",
          end_day: "2026-12-05",
          trigger: "ambient",
          days: [
            {
              day: "2026-12-03",
              investigations: 4,
              share_investigations: 4,
              trajectories_scanned: 2044,
            },
          ],
        },
      });
    const page = await daily;
    expect(page.daily_totals?.end_day).toBe("2026-12-05");
    expect(page.daily_totals?.days[0]?.trajectories_scanned).toBe(2044);
    expect(page.insights[0]?.daily?.[0]?.estimated_trajectory_count).toBe(73.2);
    expect(page.insights[0]?.first_seen_at).toBe("2026-12-03T06:00:00+00:00");
    // The defaults of an insight still apply.
    expect(page.insights[0]?.diagnosis).toBe("");
  });

  it("getInsight forwards the daily options and keeps daily_totals", async () => {
    const plain = api.getInsight("alpha", "ins/1");
    httpMock
      .expectOne("/api/insights/ins%2F1?agent_key=alpha")
      .flush({ insight: { insight_id: "ins/1" }, occurrences: [] });
    const withoutDays = await plain;
    expect(withoutDays.daily_totals).toBeNull();
    expect(withoutDays.next_page_token).toBeNull();

    const daily = api.getInsight(undefined, "ins-1", {
      dailyDays: 31,
      dailyTrigger: "ambient",
    });
    httpMock
      .expectOne("/api/insights/ins-1?dailyDays=31&dailyTrigger=ambient")
      .flush({
        insight: { insight_id: "ins-1", daily: [] },
        occurrences: [],
        root_causes: [],
        daily_totals: {
          start_day: "2026-11-05",
          end_day: "2026-12-05",
          trigger: "ambient",
          days: [],
        },
      });
    const detail = await daily;
    expect(detail.daily_totals).toEqual({
      start_day: "2026-11-05",
      end_day: "2026-12-05",
      trigger: "ambient",
      days: [],
    });
    expect(detail.insight.daily).toEqual([]);
  });

  it("getInvestigationsPage sends page, pageSize, a status list and the day window, and returns the newest row first", async () => {
    const first = api.getInvestigationsPage("alpha");
    // The first page without options is the plain route.
    httpMock.expectOne("/api/investigations?agent_key=alpha").flush({
      // The server keeps a page oldest first.
      investigations: [
        { investigation_id: "old", created_at: "2026-12-03T06:00:00Z" },
        { investigation_id: "new", created_at: "2026-12-04T06:00:00+00:00" },
      ],
      total: 120,
      next_page_token: "tok-2",
    });
    const page = await first;
    expect(page.investigations.map((inv) => inv.investigation_id)).toEqual([
      "new",
      "old",
    ]);
    expect(page.total).toBe(120);
    expect(page.next_page_token).toBe("tok-2");

    const filtered = api.getInvestigationsPage("alpha", {
      page: 3,
      pageSize: 25,
      status: ["pending", "running", "scheduled"],
      day: "2026-12-04",
    });
    httpMock
      .expectOne(
        "/api/investigations?windowStart=2026-12-04T00%3A00%3A00.000Z&windowEnd=2026-12-04T23%3A59%3A59.999999Z&page=3&pageSize=25&status=pending%2Crunning%2Cscheduled&agent_key=alpha",
      )
      // An agent that does not page its list reports neither key.
      .flush({ investigations: [] });
    expect(await filtered).toEqual({
      investigations: [],
      total: null,
      next_page_token: null,
    });

    // Page 1 is the default and is not sent.
    const firstExplicit = api.getInvestigationsPage(undefined, {
      page: 1,
      status: ["done"],
      pageSize: 10,
    });
    httpMock.expectOne("/api/investigations?pageSize=10&status=done").flush({});
    expect((await firstExplicit).investigations).toEqual([]);
  });

  it("getInvestigations still returns the plain list", async () => {
    const list = api.getInvestigations("alpha");
    httpMock.expectOne("/api/investigations?agent_key=alpha").flush({
      investigations: [
        { investigation_id: "old", created_at: "2026-12-03T06:00:00Z" },
        { investigation_id: "new", created_at: "2026-12-04T06:00:00Z" },
      ],
      total: 2,
      next_page_token: null,
    });
    // The rows as the server sent them: an array, in the server's order.
    expect((await list).map((inv) => inv.investigation_id)).toEqual([
      "old",
      "new",
    ]);

    const ofDay = api.getInvestigations(undefined, "2026-12-04");
    httpMock
      .expectOne(
        "/api/investigations?windowStart=2026-12-04T00%3A00%3A00.000Z&windowEnd=2026-12-04T23%3A59%3A59.999999Z",
      )
      .flush({});
    expect(await ofDay).toEqual([]);
  });

  it("throws HttpError on non-OK HTTP status without error envelope", async () => {
    const promise = api.getHealth();
    const req = httpMock.expectOne("/api/health");
    req.flush("bad gateway", { status: 502, statusText: "Bad Gateway" });

    await expect(promise).rejects.toBeInstanceOf(HttpError);
  });

  it("surfaces backend error text when a POST response includes error", async () => {
    const promise = api.startInvestigation("alpha");
    const req = httpMock.expectOne("/api/investigations?agent_key=alpha");
    expect(req.request.method).toBe("POST");
    req.flush(
      { error: "already running" },
      { status: 409, statusText: "Conflict" },
    );

    const res = await promise;
    expect(res.error).toBe("already running");
  });

  it("sends PUT payload on saveGoal", async () => {
    const promise = api.saveGoal("alpha", "Be accurate.");
    const req = httpMock.expectOne("/api/goal?agent_key=alpha");
    expect(req.request.method).toBe("PUT");
    expect(req.request.body).toEqual({
      goal: "Be accurate.",
    });
    req.flush({ goal: "Be accurate.", version: "v2" });

    const res = await promise;
    expect(res).toEqual({ goal: "Be accurate.", version: "v2" });
  });

  it("calls /api/chats endpoints for renameContext and deleteContext", async () => {
    const renamePromise = api.renameContext("ctx/1", "Diagnosis chat");
    const renameReq = httpMock.expectOne("/api/chats/ctx%2F1/title");
    expect(renameReq.request.method).toBe("PUT");
    expect(renameReq.request.body).toEqual({ title: "Diagnosis chat" });
    renameReq.flush({ title: "Diagnosis chat" });
    await renamePromise;

    const deletePromise = api.deleteContext("ctx/1");
    const deleteReq = httpMock.expectOne("/api/chats/ctx%2F1");
    expect(deleteReq.request.method).toBe("DELETE");
    deleteReq.flush({ deleted: 1 });
    await deletePromise;
  });

  it("preserves server error text from error, detail, validation array, and plain text bodies", async () => {
    const p1 = api.getHealth();
    httpMock
      .expectOne("/api/health")
      .flush(
        { detail: "Telemetry table lacks SELECT permission" },
        { status: 403, statusText: "Forbidden" },
      );
    await expect(p1).rejects.toMatchObject({
      status: 403,
      message: "Telemetry table lacks SELECT permission",
    });

    const p2 = api.saveGoal("alpha", "");
    httpMock
      .expectOne("/api/goal?agent_key=alpha")
      .flush(
        { detail: [{ msg: "goal must not be empty" }] },
        { status: 422, statusText: "Unprocessable Entity" },
      );
    await expect(p2).rejects.toMatchObject({
      status: 422,
      message: "goal must not be empty",
    });
  });

  it("gives up on an app configuration that never answers and reads it as empty", async () => {
    vi.useFakeTimers();
    try {
      const config = api.getAppConfig();
      const req = httpMock.expectOne("/app-config.json");
      await vi.advanceTimersByTimeAsync(READ_TIMEOUT_MS);
      await expect(config).resolves.toEqual({});
      expect(req.cancelled).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });
});
