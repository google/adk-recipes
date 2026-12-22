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
import { QueryCache } from "../../data/query-cache";
import { buildAgentScope } from "../../lib/aqua-types";
import { provideAquaIcons } from "../../shared/icon-registry";
import { ConfigPageComponent } from "./config.page";
import { GOAL_MAX_BYTES } from "./config-goal-card.component";
import { buildGcsConsoleUrl } from "./config-helpers";

const DEFAULT_GOAL = {
  goal: "Every factual claim must come from a tool result.",
  available: true,
  version: "v2",
};

const DEFAULT_GOAL_VERSIONS = {
  available: true,
  versions: [
    {
      version: "v2",
      text: DEFAULT_GOAL.goal,
      created_at: "2026-04-01T12:00:00Z",
      last_activated_at: "2026-04-01T12:00:00Z",
      active: true,
    },
    {
      version: "v1",
      text: "Check refund thresholds carefully.",
      created_at: "2026-03-20T10:00:00Z",
      last_activated_at: "2026-03-20T10:00:00Z",
      active: false,
    },
  ],
};

const DEFAULT_SCHEDULE = {
  available: true,
  agent_key: "travel-desk",
  agent_name: "travel_desk_agent",
  investigation_schedule: "0 12 * * *",
  scheduled_trigger_enabled: true,
  updated_at: "2026-04-01T12:00:00Z",
};

const DEFAULT_CONFIG = {
  config: {
    agent_key: "travel-desk",
    observed_agent_name: "travel_desk_agent",
    project_id: "demo-project",
    location: "us-central1",
    quality_analysis_mode: "session_review",
    telemetry_ingestion_source: "cloud_logging",
    telemetry_dataset: "agent_logs",
    telemetry_table: "events",
    telemetry_location: "US",
    investigation_selector_sql: "",
  },
  starter_selector:
    "SELECT target_id FROM agent_logs.completions_view WHERE @window_start <= ts",
};

const DEFAULT_SOURCE = {
  available: true,
  revision: "abc1234",
  revision_count: 3,
  created_at: "2026-04-01T10:00:00Z",
  file_count: 14,
  total_bytes: 24576,
  truncated_files: 0,
  omitted_files: 0,
};

const DEFAULT_MEMORIES = {
  available: true,
  memories: [
    {
      id: "mem-1",
      text: "Prompt lives in prompts/travel.md",
      source: "12345678-1234-1234-1234-1234567890ab",
      created_at: "2026-04-01T09:00:00Z",
    },
  ],
};

async function flushMicrotasks(ticks = 6): Promise<void> {
  for (let i = 0; i < ticks; i++) {
    await Promise.resolve();
  }
}

function flushInitialConfigRequests(
  httpMock: HttpTestingController,
  overrides?: {
    memoriesError?: boolean;
    selectorSql?: string;
    config?: Record<string, unknown>;
    goal?: Record<string, unknown>;
    schedule?: Record<string, unknown>;
    source?: Record<string, unknown>;
    memories?: Record<string, unknown>;
  },
): void {
  for (const req of httpMock.match(() => true)) {
    // The read of a selected agent carries its key in the query.
    const url = req.request.url.split("?")[0] ?? "";
    if (url === "/api/goal") {
      req.flush(overrides?.goal ?? DEFAULT_GOAL);
    } else if (url === "/api/goal/versions") {
      req.flush(DEFAULT_GOAL_VERSIONS);
    } else if (url === "/api/schedule") {
      req.flush(overrides?.schedule ?? DEFAULT_SCHEDULE);
    } else if (url.startsWith("/api/investigations")) {
      req.flush({ investigations: [] });
    } else if (url === "/api/config") {
      req.flush({
        ...DEFAULT_CONFIG,
        config: {
          ...DEFAULT_CONFIG.config,
          investigation_selector_sql: overrides?.selectorSql ?? "",
          ...overrides?.config,
        },
      });
    } else if (url === "/api/source") {
      req.flush(overrides?.source ?? DEFAULT_SOURCE);
    } else if (url === "/api/memories") {
      if (overrides?.memoriesError) {
        req.flush(
          { error: "Memories backend unreachable" },
          { status: 503, statusText: "Service Unavailable" },
        );
      } else {
        req.flush(overrides?.memories ?? DEFAULT_MEMORIES);
      }
    }
  }
}

/** Returns the lines of each summary cell, keyed by the group it links to. */
function readSummaryCells(el: HTMLElement): Record<string, string[]> {
  const cells: Record<string, string[]> = {};
  for (const link of el.querySelectorAll<HTMLAnchorElement>(
    "aqua-config-summary a.cell",
  )) {
    const fragment = link.getAttribute("href")?.split("#")[1] ?? "";
    cells[fragment] = [...link.querySelectorAll(":scope > span")].map((line) =>
      (line.textContent ?? "").replace(/\s+/g, " ").trim(),
    );
  }
  return cells;
}

describe("ConfigPageComponent", () => {
  let httpMock: HttpTestingController;
  let cache: QueryCache;

  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
      ],
    });
    httpMock = TestBed.inject(HttpTestingController);
    cache = TestBed.inject(QueryCache);
    cache.clearForTest();
  });

  afterEach(() => {
    vi.useRealTimers();
    cache.clearForTest();
    window.localStorage.clear();
  });

  it("renders the summary row, four group headings, seven card headings and the closed Installation settings panel", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("h1")?.textContent?.trim()).toBe("Configuration");
    expect(
      el.querySelector("aqua-page-frame > .frame > header .subtitle"),
    ).toBeNull();

    // The summary row is the first block, above every heading.
    const summary = el.querySelector("aqua-config-summary") as HTMLElement;
    const firstH2 = el.querySelector("h2") as HTMLElement;
    expect(
      summary.compareDocumentPosition(firstH2) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();

    const h2Texts = [...el.querySelectorAll("h2")].map((h) =>
      h.textContent?.trim(),
    );
    expect(h2Texts).toEqual([
      "What AQuA reads",
      "What AQuA looks for",
      "When AQuA runs",
      "What AQuA knows",
    ]);
    for (const id of ["reads", "checks", "runs", "knows"]) {
      expect(el.querySelector(`#${id} h2`)).not.toBeNull();
    }
    // Descriptive group & card subtitles moved into heading hover cards.
    const readsTrigger = el.querySelector(
      "#reads h2 .aqua-tip-trigger",
    ) as HTMLElement;
    expect(readsTrigger).not.toBeNull();
    readsTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("The trajectories of travel_desk_agent");
    readsTrigger.click();
    fixture.detectChanges();

    const h3Texts = [...el.querySelectorAll("h3")].map((h) =>
      h.textContent?.trim(),
    );
    expect(h3Texts.slice(0, 7)).toEqual([
      "Telemetry table",
      "Investigation selector",
      "Developer goal",
      "Investigation schedule",
      "Alerts",
      "Source snapshot",
      "Memory",
    ]);
    // The card of the alerts has no setting: it lists the reasons in the
    // order the server tries them.
    expect(
      [...el.querySelectorAll("aqua-config-alerts-card li")].map((item) =>
        item.textContent?.trim(),
      ),
    ).toEqual([
      "It failed.",
      "It found a new insight.",
      "It could not evaluate some trajectories.",
      "It has failed trajectories that no insight accounts for.",
    ]);

    // Two heading levels are two elements with two classes: a group heading
    // is a section heading, a card heading is a row title.
    expect(el.querySelector("h2.aqua-card-heading")).toBeNull();
    expect(el.querySelector("h3.aqua-section-heading")).toBeNull();
    expect(el.querySelectorAll("h2.aqua-section-heading").length).toBe(4);
    expect(el.querySelectorAll("h3.aqua-card-heading").length).toBe(7);

    // Without a selector its sheet holds the sentence that says what
    // investigations review, and the button; no subtitle repeats it.
    const selectorCard = el.querySelector(
      "aqua-config-selector-card",
    ) as HTMLElement;
    expect(selectorCard.querySelector(".subtitle")).toBeNull();
    expect(
      selectorCard
        .querySelector("mat-card .empty-sentence")
        ?.textContent?.trim(),
    ).toBe(
      "Investigations evaluate a sample of travel_desk_agent's trajectories from the telemetry table.",
    );
    expect(
      selectorCard.querySelector("mat-card button")?.textContent?.trim(),
    ).toBe("Add selector");

    // The sentence follows the configuration, in the words of the summary
    // cell above it; the default configuration of this test names no
    // sampling, so it says "a sample".
    for (const sampling of ["weighted", "uniform"]) {
      cache.setData([...buildAgentScope(undefined), "effective-config"], {
        ...DEFAULT_CONFIG,
        config: { ...DEFAULT_CONFIG.config, data_sampling: sampling },
      });
      fixture.detectChanges();
      expect(
        selectorCard
          .querySelector("mat-card .empty-sentence")
          ?.textContent?.trim(),
      ).toBe(
        `Investigations evaluate a ${sampling} sample of travel_desk_agent's trajectories from the telemetry table.`,
      );
      expect(readSummaryCells(el)["reads"]?.at(-1)).toContain(
        `a ${sampling} sample`,
      );
    }
    expect(selectorCard.textContent).not.toContain("random");

    // The count of kept revisions stands in brackets: "16 of 5 kept" would
    // read as a part of a whole.
    expect(
      el
        .querySelector("aqua-config-source-card")
        ?.textContent?.replace(/\s+/g, " "),
    ).toContain("abc1234 (3 snapshots kept)");

    const panelHeader = el.querySelector(
      "aqua-config-effective-card mat-expansion-panel-header",
    ) as HTMLElement;
    expect(panelHeader.textContent).toContain("Installation settings");
    expect(panelHeader.textContent).toContain(
      "read-only · fixed when AQuA was installed · storage and limits",
    );
    expect(panelHeader.getAttribute("aria-expanded")).toBe("false");
    expect(el.textContent).not.toContain("Agent configuration");
    expect(el.textContent).toContain("daily at 12:00 PM UTC");
  });

  it("summary row shows one fact per group, links to the group, and marks an unsaved edit", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const nav = el.querySelector("aqua-config-summary nav") as HTMLElement;
    expect(nav.getAttribute("aria-label")).toBe("Configuration summary");
    // Before the reads answer, each cell holds its label and a placeholder.
    expect(nav.querySelectorAll("aqua-loading-state").length).toBe(4);

    flushInitialConfigRequests(httpMock, {
      config: {
        telemetry_ingestion_source: "big_query",
        data_sampling: "weighted",
        data_evaluation_cap: 1000,
        multi_turn_metrics: ["task_success", "tool_use_quality"],
        single_turn_metrics: ["trajectory_quality"],
      },
      goal: { ...DEFAULT_GOAL, version: "a04e03626eed" },
      schedule: { ...DEFAULT_SCHEDULE, update_trigger_enabled: false },
    });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(nav.querySelectorAll("aqua-loading-state").length).toBe(0);
    expect(readSummaryCells(el)).toEqual({
      reads: [
        "Reads",
        "agent_logs.events",
        "BigQuery Agent Analytics · a weighted sample, up to 1,000 per investigation",
      ],
      checks: [
        "Looks for",
        "Goal a04e0362 and 3 built-in metrics",
        "task_success, tool_use_quality, trajectory_quality",
      ],
      runs: [
        "Runs",
        "Daily at 12:00 PM UTC",
        "Schedule on · After deployment off",
      ],
      knows: [
        "Knows",
        "Source snapshot of revision abc1234",
        "14 files · 1 memory",
      ],
    });
    // The names of the metrics are identifiers: the code font, as in the
    // Metrics table of an investigation.
    expect(
      el
        .querySelector('aqua-config-summary a.cell[href$="#checks"] .detail')
        ?.classList.contains("aqua-mono"),
    ).toBe(true);
    expect(
      el
        .querySelector('aqua-config-summary a.cell[href$="#reads"] .detail')
        ?.classList.contains("aqua-mono"),
    ).toBe(false);
    // One request per read: the row shares the cache entries of the cards.
    httpMock.expectNone(() => true);

    const textarea = el.querySelector(
      'textarea[aria-label="Developer goal"]',
    ) as HTMLTextAreaElement;
    textarea.value = "Prioritize booking date accuracy.";
    textarea.dispatchEvent(new Event("input"));
    fixture.detectChanges();

    const cells = readSummaryCells(el);
    expect(cells["checks"]).toEqual([
      "Looks for",
      "Goal a04e0362 and 3 built-in metrics",
      "Unsaved changes",
    ]);
    expect(cells["runs"]?.[2]).toBe("Schedule on · After deployment off");
  });

  it("summary says Unavailable with the reason, No table configured for an empty table, and selector when one is set", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock, {
      selectorSql: "SELECT target_id FROM agent_logs.completions_view",
      config: {
        telemetry_ingestion_source: "big_query",
        telemetry_table: "",
        data_evaluation_cap: 250,
      },
      goal: { goal: null, available: false, reason: "Goal storage is off." },
      schedule: {
        ...DEFAULT_SCHEDULE,
        scheduled_trigger_enabled: false,
        update_trigger_enabled: true,
      },
      memories: { available: false, memories: [], reason: "No bucket." },
    });
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(readSummaryCells(el)).toEqual({
      reads: [
        "Reads",
        "No table configured",
        "BigQuery Agent Analytics · selector, up to 250 per investigation",
      ],
      checks: ["Looks for", "Unavailable", "Goal storage is off."],
      runs: ["Runs", "Schedule off", "After deployment on"],
      knows: [
        "Knows",
        "Source snapshot of revision abc1234",
        "Memories unavailable",
      ],
    });

    const summaryText =
      el.querySelector("aqua-config-summary")?.textContent ?? "";
    expect(summaryText).not.toContain("undefined");
    expect(summaryText).not.toContain("NaN");
    expect(summaryText).not.toMatch(/(^|\s)\.(\s|$)/);
  });

  it("summary leaves out what the configuration does not name and says when no goal or snapshot is saved", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock, {
      config: {
        telemetry_ingestion_source: "atif_files",
        atif_uri: "gs://conversations/travel/",
        single_turn_metrics: [],
      },
      goal: { goal: null, available: true, version: null },
      schedule: { ...DEFAULT_SCHEDULE, investigation_schedule: "*/7 3 1 * 2" },
      source: { available: false },
      memories: { available: true, memories: [] },
    });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(readSummaryCells(fixture.nativeElement as HTMLElement)).toEqual({
      reads: ["Reads", "gs://conversations/travel/", "ATIF files"],
      checks: ["Looks for", "No goal and 0 built-in metrics"],
      runs: [
        "Runs",
        "*/7 3 1 * 2",
        "Schedule on · at most one investigation every 15 minutes",
      ],
      knows: ["Knows", "No source snapshot", "0 memories"],
    });
  });

  it("summary says Goal set for a saved goal without a version", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock, {
      config: { single_turn_metrics: ["trajectory_quality"] },
      goal: {
        goal: "Quote amounts from tools.",
        available: true,
        version: null,
      },
    });
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(readSummaryCells(el)["checks"]).toEqual([
      "Looks for",
      "Goal set and 1 built-in metric",
      "trajectory_quality",
    ]);
    // The card below agrees: it shows the goal.
    expect(
      (
        el.querySelector(
          'textarea[aria-label="Developer goal"]',
        ) as HTMLTextAreaElement
      ).value,
    ).toBe("Quote amounts from tools.");
  });

  it("summary names the source when it needs no table, and the fixed view of the logging source", async () => {
    const readReads = async (config: Record<string, unknown>) => {
      TestBed.resetTestingModule();
      TestBed.configureTestingModule({
        providers: [
          provideRouter([]),
          provideHttpClient(),
          provideHttpClientTesting(),
          provideAquaIcons(),
        ],
      });
      httpMock = TestBed.inject(HttpTestingController);
      cache = TestBed.inject(QueryCache);
      cache.clearForTest();
      const fixture = TestBed.createComponent(ConfigPageComponent);
      fixture.detectChanges();
      await flushMicrotasks();
      flushInitialConfigRequests(httpMock, { config });
      await flushMicrotasks();
      fixture.detectChanges();
      return readSummaryCells(fixture.nativeElement as HTMLElement)["reads"];
    };

    expect(
      await readReads({
        telemetry_ingestion_source: "cloud_ops",
        telemetry_dataset: "",
        telemetry_table: "",
        data_sampling: "uniform",
      }),
    ).toEqual(["Reads", "Cloud Trace spans", "a uniform sample"]);
    expect(
      await readReads({
        telemetry_ingestion_source: "cloud_logging",
        telemetry_dataset: "agent_logs",
        telemetry_table: "",
      }),
    ).toEqual(["Reads", "agent_logs.completions_view", "Cloud Logging sink"]);
    expect(
      await readReads({
        telemetry_ingestion_source: "cloud_logging",
        telemetry_dataset: "",
        telemetry_table: "",
      }),
    ).toEqual(["Reads", "Cloud Logging sink"]);
    // A source that needs a table, with none set.
    expect(
      await readReads({
        telemetry_ingestion_source: "big_query",
        telemetry_table: "",
      }),
    ).toEqual(["Reads", "No table configured", "BigQuery Agent Analytics"]);
    // A files source reads a prefix, so that is what is missing.
    expect(
      await readReads({
        telemetry_ingestion_source: "atif_files",
        atif_uri: "",
      }),
    ).toEqual(["Reads", "No prefix configured", "ATIF files"]);
  });

  it("summary says Unavailable for a schedule that is on and holds no expression", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock, {
      schedule: { ...DEFAULT_SCHEDULE, investigation_schedule: "" },
    });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(
      readSummaryCells(fixture.nativeElement as HTMLElement)["runs"],
    ).toEqual(["Runs", "Unavailable"]);
  });

  it("summary keeps the goal when the configuration read fails, fails a cell whose agent could not be reached, and says when the schedule is not available", async () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();

    const flushAll = () => {
      for (const req of httpMock.match(() => true)) {
        const url = req.request.url;
        if (url === "/api/config") {
          req.flush(
            { error: "boom" },
            { status: 503, statusText: "Service Unavailable" },
          );
        } else if (url === "/api/goal") {
          req.flush({ ...DEFAULT_GOAL, version: "a04e03626eed" });
        } else if (url === "/api/goal/versions") {
          req.flush(DEFAULT_GOAL_VERSIONS);
        } else if (url === "/api/schedule") {
          req.flush({ available: false, reason: "No scheduler job." });
        } else if (url.startsWith("/api/investigations")) {
          req.flush({ investigations: [] });
        } else if (url === "/api/source") {
          req.flush({
            available: false,
            reason: "ConnectError: All connection attempts failed",
          });
        } else if (url === "/api/memories") {
          req.flush(DEFAULT_MEMORIES);
        }
      }
    };
    flushAll();
    // While the configuration read retries, the cells that wait for it load.
    await flushMicrotasks();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const loading = () =>
      [...el.querySelectorAll("aqua-config-summary a.cell")]
        .filter((cell) => cell.querySelector("aqua-loading-state"))
        .map((cell) => cell.getAttribute("href")?.split("#")[1]);
    expect(loading()).toEqual(["reads", "checks"]);
    // Each cell has the icon of its subject, while it loads too.
    expect(
      [...el.querySelectorAll("aqua-config-summary a.cell")].map((cell) =>
        cell
          .querySelector(".label mat-icon")
          ?.getAttribute("data-mat-icon-name"),
      ),
    ).toEqual(["database", "flag", "schedule", "memory"]);
    const settings = el.querySelector(
      "aqua-config-effective-card mat-expansion-panel-header",
    ) as HTMLElement;
    expect(settings.textContent).toContain("Loading…");
    settings.click();
    fixture.detectChanges();
    expect(
      el.querySelector("aqua-config-effective-card aqua-loading-state"),
    ).not.toBeNull();

    for (const delay of [300, 600]) {
      await vi.advanceTimersByTimeAsync(delay);
      flushAll();
    }
    await flushMicrotasks();
    fixture.detectChanges();

    expect(readSummaryCells(el)).toEqual({
      reads: ["Reads", "Couldn't load"],
      // The goal answered: the cell leaves out the metrics.
      checks: ["Looks for", "Goal a04e0362"],
      runs: ["Runs", "Unavailable", "No scheduler job."],
      knows: ["Knows", "Couldn't load"],
    });
    expect(
      el.querySelector("aqua-config-effective-card aqua-error-state")
        ?.textContent,
    ).toContain("Couldn't load the configuration");
  });

  it("summary marks unsaved edits of the schedule and the telemetry table, and prints a cron it cannot put into words in the code font", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    // Two spaces inside: the expression still has no words, and the summary
    // prints it with single spaces.
    flushInitialConfigRequests(httpMock, {
      schedule: { ...DEFAULT_SCHEDULE, investigation_schedule: "*/7  3 1 * 2" },
    });
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(readSummaryCells(el)["runs"]).toEqual([
      "Runs",
      "*/7 3 1 * 2",
      "Schedule on · at most one investigation every 15 minutes",
    ]);
    expect(
      el.querySelector('a.cell[href$="#runs"] .value .aqua-mono')?.textContent,
    ).toBe("*/7 3 1 * 2");
    expect(
      el.querySelector('a.cell[href$="#knows"] .value .aqua-mono')?.textContent,
    ).toBe("abc1234");

    const cronInput = el.querySelector(
      'input[aria-label="Cron schedule (UTC)"]',
    ) as HTMLInputElement;
    cronInput.value = "0 6 * * *";
    cronInput.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(readSummaryCells(el)["runs"]?.[2]).toBe("Unsaved changes");
    expect(readSummaryCells(el)["reads"]?.[2]).not.toBe("Unsaved changes");

    const telCard = el.querySelector(
      "aqua-config-telemetry-card",
    ) as HTMLElement;
    (
      [...telCard.querySelectorAll("button")].find((b) =>
        b.textContent?.includes("Change table"),
      ) as HTMLButtonElement
    ).click();
    fixture.detectChanges();
    await flushMicrotasks();
    const field = telCard.querySelector("input") as HTMLInputElement;
    field.value = `${field.value}_edited`;
    field.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(readSummaryCells(el)["reads"]?.[2]).toBe("Unsaved changes");
    expect(readSummaryCells(el)["checks"]?.[2]).not.toBe("Unsaved changes");
  });

  it("Installation settings counts one model in the singular and says when AQuA returned no configuration", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    for (const req of httpMock.match(() => true)) {
      const url = req.request.url;
      if (url === "/api/config") {
        req.flush({ ...DEFAULT_CONFIG, config: { base_model: "model-a" } });
      } else {
        req.flush(
          url === "/api/goal"
            ? DEFAULT_GOAL
            : url === "/api/goal/versions"
              ? DEFAULT_GOAL_VERSIONS
              : url === "/api/schedule"
                ? DEFAULT_SCHEDULE
                : url === "/api/source"
                  ? DEFAULT_SOURCE
                  : url === "/api/memories"
                    ? DEFAULT_MEMORIES
                    : { investigations: [] },
        );
      }
    }
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const header = el.querySelector(
      "aqua-config-effective-card mat-expansion-panel-header",
    ) as HTMLElement;
    expect(header.textContent).toContain(
      "read-only · fixed when AQuA was installed · 1 model, storage and limits",
    );

    cache.setData([...buildAgentScope(undefined), "effective-config"], {
      ...DEFAULT_CONFIG,
      config: {},
    });
    header.click();
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(header.textContent).toContain(
      "read-only · fixed when AQuA was installed · storage and limits",
    );
    expect(
      el.querySelector("aqua-config-effective-card p.aqua-empty-line")
        ?.textContent,
    ).toContain("AQuA returned no configuration.");
  });

  it("validates 8 KiB UTF-8 goal limit, saves via PUT /api/goal, and refetches GET /api/goal", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const textarea = el.querySelector(
      'textarea[aria-label="Developer goal"]',
    ) as HTMLTextAreaElement;
    expect(textarea).not.toBeNull();
    expect(textarea.value).toBe(DEFAULT_GOAL.goal);

    const findSaveBtn = () =>
      [...el.querySelectorAll("button")].find(
        (b) => b.textContent?.trim() === "Save goal",
      ) as HTMLButtonElement;

    // Over 8 KiB (UTF-8 multi-byte chars): Save must be disabled.
    const oversized = "é".repeat(GOAL_MAX_BYTES / 2 + 10);
    textarea.value = oversized;
    textarea.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(el.textContent).toContain("too long to save");
    expect(findSaveBtn().disabled).toBe(true);

    // Valid edit: Save enables, sends PUT /api/goal, invalidates + refetches GET /api/goal, shows Saved.
    const updatedGoal = "Prioritize booking date accuracy.";
    textarea.value = updatedGoal;
    textarea.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(findSaveBtn().disabled).toBe(false);

    findSaveBtn().click();
    await flushMicrotasks();

    const putReq = httpMock.expectOne(
      (r) => r.method === "PUT" && r.url === "/api/goal",
    );
    expect(putReq.request.body).toEqual({
      goal: updatedGoal,
    });
    putReq.flush({ goal: updatedGoal, version: "v3" });
    await flushMicrotasks();

    const refetchReq = httpMock.expectOne(
      (r) => r.method === "GET" && r.url === "/api/goal",
    );
    refetchReq.flush({ goal: updatedGoal, available: true, version: "v3" });

    const versionsRefetch = httpMock.match(
      (r) => r.method === "GET" && r.url === "/api/goal/versions",
    );
    for (const vr of versionsRefetch) vr.flush(DEFAULT_GOAL_VERSIONS);

    await flushMicrotasks();
    fixture.detectChanges();

    expect(el.textContent).toContain("Saved");
    expect(textarea.value).toBe(updatedGoal);
  });

  it("expands Goal Previous versions and restores an earlier version into the editor", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const toggleBtn = [
      ...el.querySelectorAll("mat-expansion-panel-header, button"),
    ].find((b) => b.textContent?.includes("Previous versions")) as HTMLElement;
    expect(toggleBtn).not.toBeNull();
    toggleBtn.click();
    fixture.detectChanges();

    const restoreBtn = el.querySelector(
      'button[aria-label="Restore version v1"]',
    ) as HTMLButtonElement;
    expect(restoreBtn).not.toBeNull();
    restoreBtn.click();
    fixture.detectChanges();

    const textarea = el.querySelector(
      'textarea[aria-label="Developer goal"]',
    ) as HTMLTextAreaElement;
    expect(textarea.value).toBe("Check refund thresholds carefully.");

    // With a draft open the button stays a keyboard stop and does nothing:
    // a press must not replace what the reader typed.
    textarea.value = "A draft of my own.";
    textarea.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(restoreBtn.getAttribute("aria-disabled")).toBe("true");
    restoreBtn.click();
    fixture.detectChanges();
    expect(textarea.value).toBe("A draft of my own.");
  });

  it("requires Check selector before enabling Save selector and resets on edits", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const addBtn = [...el.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Add selector"),
    ) as HTMLButtonElement;
    addBtn.click();
    fixture.detectChanges();
    // While the first selector is written the sentence stands above the
    // form, once.
    const selectorCard = el.querySelector(
      "aqua-config-selector-card",
    ) as HTMLElement;
    expect(selectorCard.querySelector(".subtitle")?.textContent?.trim()).toBe(
      "Investigations evaluate a sample of travel_desk_agent's trajectories from the telemetry table.",
    );
    expect(selectorCard.querySelector(".empty-sentence")).toBeNull();

    const findBtn = (label: string) =>
      [...el.querySelectorAll("button")].find(
        (b) => b.textContent?.trim() === label,
      ) as HTMLButtonElement;

    const sqlInput = el.querySelector(
      'textarea[aria-label="Investigation selector SQL"]',
    ) as HTMLTextAreaElement;
    expect(sqlInput.value).toBe(DEFAULT_CONFIG.starter_selector);
    expect(findBtn("Save selector").disabled).toBe(true);

    // Run mandatory check dry-run.
    findBtn("Check selector").click();
    await flushMicrotasks();

    const checkReq = httpMock.expectOne(
      (r) => r.method === "POST" && r.url === "/api/selector/check",
    );
    expect(checkReq.request.body).toEqual({
      agent_key: "travel-desk",
      investigation_selector_sql: DEFAULT_CONFIG.starter_selector,
    });
    checkReq.flush({
      refusal: "",
      changes: [
        {
          field: "investigation_selector_sql",
          before: "",
          after: DEFAULT_CONFIG.starter_selector,
        },
      ],
    });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(findBtn("Save selector").disabled).toBe(false);

    // Editing SQL invalidates the check and re-disables Save selector.
    sqlInput.value = `${DEFAULT_CONFIG.starter_selector} AND TRUE`;
    sqlInput.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(findBtn("Save selector").disabled).toBe(true);

    // Re-check and save.
    findBtn("Check selector").click();
    await flushMicrotasks();
    const recheckReq = httpMock.expectOne(
      (r) => r.method === "POST" && r.url === "/api/selector/check",
    );
    recheckReq.flush({
      refusal: "",
      changes: [
        {
          field: "investigation_selector_sql",
          before: "",
          after: sqlInput.value,
        },
      ],
    });
    await flushMicrotasks();
    fixture.detectChanges();

    findBtn("Save selector").click();
    await flushMicrotasks();
    const saveReq = httpMock.expectOne(
      (r) => r.method === "PUT" && r.url === "/api/selector",
    );
    expect(saveReq.request.body).toEqual({
      agent_key: "travel-desk",
      investigation_selector_sql: sqlInput.value,
    });
    saveReq.flush({ written: true });
    await flushMicrotasks();
    fixture.detectChanges();
    expect(el.textContent).toContain("Saved");
  });

  it("confirms before deleting a memory item and invalidates the memories cache", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const deleteBtn = el.querySelector(
      'button[aria-label^="Delete memory"]',
    ) as HTMLButtonElement;
    expect(deleteBtn).not.toBeNull();

    deleteBtn.click();
    await flushMicrotasks();
    fixture.detectChanges();

    // Must open confirmation dialog before calling DELETE.
    httpMock.expectNone(
      (r) => r.method === "DELETE" && r.url === "/api/memories/mem-1",
    );
    const confirmBtn = [...document.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Delete memory",
    ) as HTMLButtonElement;
    expect(confirmBtn).not.toBeNull();
    confirmBtn.click();
    await flushMicrotasks();

    const delReq = httpMock.expectOne(
      (r) => r.method === "DELETE" && r.url === "/api/memories/mem-1",
    );
    delReq.flush({ deleted: true });
    await flushMicrotasks();

    const refetchMem = httpMock.expectOne(
      (r) => r.method === "GET" && r.url === "/api/memories",
    );
    refetchMem.flush({ available: true, memories: [] });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(el.textContent).toContain("No memories yet.");
  });

  it("polls telemetry grants on [15, 45, 60, 60] backoff and records satisfied grants", async () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const telemetrySection = el.querySelector(
      "aqua-config-telemetry-card",
    ) as HTMLElement;
    const checkBtn = [...telemetrySection.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Check table",
    ) as HTMLButtonElement;
    checkBtn.click();
    await flushMicrotasks();

    const grant = {
      resource: "projects/demo-project/datasets/agent_logs",
      role: "roles/bigquery.dataViewer",
      member: "serviceAccount:aqua@demo-project.iam.gserviceaccount.com",
      checks: ["table"],
      command:
        "gcloud projects add-iam-policy-binding demo-project --role=roles/bigquery.dataViewer",
    };

    const firstCheck = httpMock.expectOne("/api/telemetry/check");
    firstCheck.flush({
      service_account: "aqua@demo-project.iam.gserviceaccount.com",
      checks: [
        {
          name: "table",
          status: "denied",
          target: "demo-project.agent_logs.events",
          detail: "Access Denied",
        },
      ],
      filled: [],
      changes: [],
      grants: [grant],
      ungranted: [],
      refusal: "",
    });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(telemetrySection.textContent).toContain(
      "AQuA checks again by itself.",
    );
    expect(telemetrySection.textContent).toContain(grant.command);

    // Advance 15 seconds for the first automatic backoff poll.
    vi.advanceTimersByTime(15_000);
    await flushMicrotasks();

    const autoCheck = httpMock.expectOne("/api/telemetry/check");
    autoCheck.flush({
      service_account: "aqua@demo-project.iam.gserviceaccount.com",
      checks: [
        {
          name: "table",
          status: "passed",
          target: "demo-project.agent_logs.events",
          detail: "Table readable",
        },
      ],
      filled: [],
      changes: [],
      grants: [],
      ungranted: [],
      refusal: "",
    });
    await flushMicrotasks();

    const recordReq = httpMock.expectOne(
      (r) => r.method === "POST" && r.url === "/api/telemetry/grants",
    );
    expect(recordReq.request.body).toEqual({
      agent_key: "travel-desk",
      granted: [
        {
          resource: grant.resource,
          role: grant.role,
          member: grant.member,
        },
      ],
    });
    recordReq.flush({ recorded: 1 });
    await flushMicrotasks();
    fixture.detectChanges();

    expect(telemetrySection.textContent).toContain("AQuA can read this table");
  });

  it("isolates card errors via ErrorState without breaking sibling sections", async () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock, { memoriesError: true });
    // Flush the two transient 503 retries in QueryCache.
    for (const delay of [300, 600]) {
      await vi.advanceTimersByTimeAsync(delay);
      flushInitialConfigRequests(httpMock, { memoriesError: true });
    }
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const memoryCard = el.querySelector(
      "aqua-config-memory-card",
    ) as HTMLElement;
    expect(memoryCard.querySelector("aqua-error-state")).not.toBeNull();
    expect(el.textContent).toContain("travel_desk_agent");
    expect(
      (
        el.querySelector(
          'textarea[aria-label="Developer goal"]',
        ) as HTMLTextAreaElement
      ).value,
    ).toBe(DEFAULT_GOAL.goal);
  });

  it("rejects out-of-range cron schedules and tracks unsaved changes on ConfigPageComponent", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    expect(fixture.componentInstance.hasUnsavedChanges()).toBe(false);

    const el = fixture.nativeElement as HTMLElement;
    const cronInput = el.querySelector(
      'input[aria-label="Cron schedule (UTC)"]',
    ) as HTMLInputElement;
    cronInput.value = "99 25 * * *";
    cronInput.dispatchEvent(new Event("input"));
    fixture.detectChanges();

    expect(fixture.componentInstance.hasUnsavedChanges()).toBe(true);
    expect(el.textContent).toContain("Minute must be between 0 and 59.");
    const saveSchedBtn = [...el.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Save schedule",
    ) as HTMLButtonElement;
    expect(saveSchedBtn.disabled).toBe(true);
  });

  it("reads the effective configuration again after the schedule is saved", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const cronInput = el.querySelector(
      'input[aria-label="Cron schedule (UTC)"]',
    ) as HTMLInputElement;
    cronInput.value = "0 */4 * * *";
    cronInput.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    const save = [...el.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Save schedule",
    ) as HTMLButtonElement;
    save.click();
    await flushMicrotasks();
    httpMock
      .expectOne((r) => r.method === "PUT" && r.url === "/api/schedule")
      .flush({ written: true });
    await flushMicrotasks();

    // The summary and the deployment settings read the schedule from the
    // effective configuration: it is read again at once, not after the five
    // minutes it is otherwise kept.
    const again = httpMock.match(
      (r) => r.method === "GET" && r.url === "/api/config",
    );
    expect(again.length).toBe(1);
    for (const req of httpMock.match(() => true)) req.flush({});
  });

  it("builds GCS object _details URLs for files and browser URLs for folders", () => {
    expect(buildGcsConsoleUrl("gs://my-bucket/agents/a1/goal.md")).toBe(
      "https://console.cloud.google.com/storage/browser/_details/my-bucket/agents/a1/goal.md",
    );
    expect(buildGcsConsoleUrl("gs://my-bucket/agents/a1/")).toBe(
      "https://console.cloud.google.com/storage/browser/my-bucket/agents/a1",
    );
    expect(buildGcsConsoleUrl("gs://my-bucket")).toBe(
      "https://console.cloud.google.com/storage/browser/my-bucket",
    );
  });

  it("does not mark unsaved changes when opening the selector editor without typing", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const addBtn = [...el.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Add selector"),
    ) as HTMLButtonElement;
    addBtn.click();
    fixture.detectChanges();

    expect(fixture.componentInstance.hasUnsavedChanges()).toBe(false);

    const sqlInput = el.querySelector(
      'textarea[aria-label="Investigation selector SQL"]',
    ) as HTMLTextAreaElement;
    sqlInput.value = `${DEFAULT_CONFIG.starter_selector} AND TRUE`;
    sqlInput.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(fixture.componentInstance.hasUnsavedChanges()).toBe(true);

    // Cancelling returns focus cleanly to the Add selector button.
    const cancelBtn = [
      ...el.querySelectorAll("aqua-config-selector-card button"),
    ].find((b) => b.textContent?.trim() === "Cancel") as HTMLButtonElement;
    cancelBtn.click();
    await flushMicrotasks();
    fixture.detectChanges();

    expect(fixture.componentInstance.hasUnsavedChanges()).toBe(false);
    const restoredAddBtn = [
      ...el.querySelectorAll("aqua-config-selector-card button"),
    ].find((b) => b.textContent?.includes("Add selector"));
    expect(restoredAddBtn).toBeDefined();
    expect(document.activeElement).toBe(restoredAddBtn);
  });

  it("keeps the fields of the telemetry table read-only while a check of the reader runs", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const telCard = el.querySelector(
      "aqua-config-telemetry-card",
    ) as HTMLElement;
    const findButton = (label: string): HTMLButtonElement =>
      [...telCard.querySelectorAll("button")].find(
        (b) => b.textContent?.trim() === label,
      ) as HTMLButtonElement;
    findButton("Change table").click();
    fixture.detectChanges();
    await flushMicrotasks();
    fixture.detectChanges();

    const fields = [...telCard.querySelectorAll<HTMLInputElement>("input")];
    expect(fields.length).toBeGreaterThan(1);
    expect(fields.every((field) => !field.readOnly)).toBe(true);

    findButton("Check table").click();
    await flushMicrotasks();
    fixture.detectChanges();
    expect(fields.every((field) => field.readOnly)).toBe(true);

    httpMock
      .expectOne("/api/telemetry/check")
      .flush(
        { error: "The dataset is not reachable" },
        { status: 500, statusText: "Internal Server Error" },
      );
    await flushMicrotasks();
    fixture.detectChanges();
    expect(fields.every((field) => !field.readOnly)).toBe(true);
    expect(telCard.textContent).toContain(
      "Couldn't check the table: The dataset is not reachable.",
    );
  });

  it("restores focus cleanly after telemetry edit cancel and memory delete without throwing", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const telCard = el.querySelector(
      "aqua-config-telemetry-card",
    ) as HTMLElement;
    const changeBtn = [...telCard.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Change table"),
    ) as HTMLButtonElement;
    changeBtn.click();
    fixture.detectChanges();
    await flushMicrotasks();

    const cancelTel = [...telCard.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Cancel",
    ) as HTMLButtonElement;
    expect(() => cancelTel.click()).not.toThrow();
    fixture.detectChanges();
    await flushMicrotasks();
    const changeBtnAfter = [...telCard.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Change table"),
    );
    expect(changeBtnAfter).toBeDefined();
    expect(document.activeElement).toBe(changeBtnAfter);

    // Deleting the sole memory item must not throw and focuses the empty state wrapper.
    const deleteBtn = el.querySelector(
      'button[aria-label^="Delete memory"]',
    ) as HTMLButtonElement;
    deleteBtn.click();
    await flushMicrotasks();
    fixture.detectChanges();

    const confirmBtn = [...document.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Delete memory",
    ) as HTMLButtonElement;
    confirmBtn.click();
    await flushMicrotasks();

    const delReq = httpMock.expectOne(
      (r) => r.method === "DELETE" && r.url === "/api/memories/mem-1",
    );
    delReq.flush({ deleted: true });
    await flushMicrotasks();

    const refetchMem = httpMock.expectOne(
      (r) => r.method === "GET" && r.url === "/api/memories",
    );
    refetchMem.flush({ available: true, memories: [] });
    await flushMicrotasks();
    fixture.detectChanges();
    await flushMicrotasks();

    expect(el.textContent).toContain("No memories yet.");
  });

  it("humanizes effective config labels, groups models, avoids mono on plain words, and makes raw JSON focusable", async () => {
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();

    for (const req of httpMock.match(() => true)) {
      if (req.request.url === "/api/config") {
        req.flush({
          config: {
            observed_agent_name: "travel_desk_agent",
            agent_key: "travel_desk_agent",
            project_id: "demo-project",
            aqa_dataset: "aqua_ds",
            jobs_gcs_bucket: "gs://aqua-jobs-bucket",
            data_sampling: "weighted",
            sync_investigation: false,
            multi_turn_metrics: [],
            telemetry_dataset: "agent_logs",
            telemetry_table: "",
            atif_glob: null,
            base_model: "gemini-2.5-pro",
            selector_ai_model: "gemini-2.5-flash",
            verification_model: "gemini-2.5-flash",
          },
          starter_selector: "",
        });
      } else if (req.request.url === "/api/goal") {
        req.flush(DEFAULT_GOAL);
      } else if (req.request.url === "/api/goal/versions") {
        req.flush(DEFAULT_GOAL_VERSIONS);
      } else if (req.request.url === "/api/schedule") {
        req.flush(DEFAULT_SCHEDULE);
      } else if (req.request.url.startsWith("/api/investigations")) {
        req.flush({ investigations: [] });
      } else if (req.request.url === "/api/source") {
        req.flush(DEFAULT_SOURCE);
      } else if (req.request.url === "/api/memories") {
        req.flush(DEFAULT_MEMORIES);
      }
    }
    await flushMicrotasks();
    fixture.detectChanges();

    const effectiveCard = fixture.nativeElement.querySelector(
      "aqua-config-effective-card",
    ) as HTMLElement;
    const settingsHeader = effectiveCard.querySelector(
      "mat-expansion-panel-header",
    ) as HTMLElement;
    expect(settingsHeader.textContent).toContain(
      "read-only · fixed when AQuA was installed · 3 models, storage and limits",
    );
    settingsHeader.click();
    fixture.detectChanges();
    await flushMicrotasks();
    expect(settingsHeader.getAttribute("aria-expanded")).toBe("true");

    const labels = [...effectiveCard.querySelectorAll("dt")].map((d) =>
      d.textContent?.trim(),
    );
    expect(labels).toContain("Name");
    expect(labels).not.toContain("Observed agent");
    expect(labels).not.toContain("Agent key");
    expect(labels).toContain("AQuA dataset");
    expect(labels).toContain("Jobs GCS bucket");
    expect(labels).toContain("Selector AI model");
    expect(labels).toContain("Verification model");

    const groupHeadings = [...effectiveCard.querySelectorAll("h3")].map((h) =>
      h.textContent?.trim(),
    );
    expect(groupHeadings).toContain("Models");
    expect(groupHeadings).not.toContain("Other");
    // A group is drawn only when a setting in it holds a value; the keys of
    // the Telemetry table card are left to that card.
    expect(groupHeadings).not.toContain("Telemetry");
    for (const group of effectiveCard.querySelectorAll(".group-block")) {
      expect(group.querySelectorAll(".kv-row").length).toBeGreaterThan(0);
    }
    expect(labels).not.toContain("telemetry dataset");
    expect(labels).not.toContain("Multi-turn metrics");
    expect(
      effectiveCard.querySelector(".unset")?.textContent?.replace(/\s+/g, " "),
    ).toContain("2 settings are not set: multi_turn_metrics, atif_glob");
    expect(
      [...effectiveCard.querySelectorAll(".unset .aqua-mono")].map(
        (key) => key.textContent,
      ),
    ).toEqual(["multi_turn_metrics", "atif_glob"]);

    // Plain words like "weighted", "no", "none" must not render in monospace.
    const rows = [...effectiveCard.querySelectorAll(".kv-row")];
    const samplingVal = rows
      .find((r) => r.querySelector("dt")?.textContent?.trim() === "Sample")
      ?.querySelector("dd");
    expect(samplingVal?.textContent?.trim()).toBe("weighted");
    expect(samplingVal?.classList.contains("aqua-mono")).toBe(false);

    const syncVal = rows
      .find(
        (r) =>
          r.querySelector("dt")?.textContent?.trim() ===
          "Investigations run synchronously",
      )
      ?.querySelector("dd");
    expect(syncVal?.textContent?.trim()).toBe("no");
    expect(syncVal?.classList.contains("aqua-mono")).toBe(false);

    const modelVal = rows
      .find((r) => r.querySelector("dt")?.textContent?.trim() === "Base model")
      ?.querySelector("dd");
    expect(modelVal?.classList.contains("aqua-mono")).toBe(true);

    // Open Raw configuration and verify the focusable, labeled scroller
    // around the shared code block.
    const rawHeader = effectiveCard.querySelector(
      ".raw-panel mat-expansion-panel-header",
    ) as HTMLElement;
    expect(rawHeader.textContent).toContain("Raw configuration");
    rawHeader.click();
    fixture.detectChanges();
    await flushMicrotasks();

    // The code region is the box that scrolls: a keyboard stop with a name.
    const rawRegion = effectiveCard.querySelector(
      "aqua-raw-json pre.code",
    ) as HTMLElement;
    expect(rawRegion).not.toBeNull();
    expect(rawRegion.getAttribute("tabindex")).toBe("0");
    expect(rawRegion.getAttribute("role")).toBe("region");
    expect(rawRegion.getAttribute("aria-label")).toBe("Raw configuration JSON");
    expect(rawRegion.textContent).toContain("{");
  });

  it("renders consistent error state with Try again when agent is unreachable on unavailable responses", async () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();

    const connectErr = "ConnectError: All connection attempts failed";
    const flushAll = () => {
      for (const req of httpMock.match(() => true)) {
        const url = req.request.url;
        if (
          url === "/api/goal" ||
          url === "/api/schedule" ||
          url === "/api/source" ||
          url === "/api/memories"
        ) {
          req.flush({ available: false, reason: connectErr });
        } else if (url === "/api/goal/versions") {
          req.flush({ available: false, versions: [] });
        } else if (url.startsWith("/api/investigations")) {
          req.flush({ investigations: [] });
        } else if (url === "/api/config") {
          req.flush(
            { error: connectErr },
            { status: 502, statusText: "Bad Gateway" },
          );
        }
      }
    };

    flushAll();
    // Flush the two transient 502 retries in QueryCache for /api/config.
    for (const delay of [300, 600]) {
      await vi.advanceTimersByTimeAsync(delay);
      flushAll();
    }
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const settingsHeader = el.querySelector(
      "aqua-config-effective-card mat-expansion-panel-header",
    ) as HTMLElement;
    expect(settingsHeader.textContent).toContain("Couldn't load");
    settingsHeader.click();
    fixture.detectChanges();

    for (const [fragment, lines] of Object.entries(readSummaryCells(el))) {
      expect(lines.slice(1), fragment).toEqual(["Couldn't load"]);
    }

    for (const selector of [
      "aqua-config-telemetry-card",
      "aqua-config-selector-card",
      "aqua-config-goal-card",
      "aqua-config-schedule-card",
      "aqua-config-source-card",
      "aqua-config-memory-card",
      "aqua-config-effective-card",
    ]) {
      const card = el.querySelector(selector) as HTMLElement;
      expect(card.querySelector("aqua-error-state")).not.toBeNull();
      const retryBtn = [...card.querySelectorAll("button")].find(
        (b) => b.textContent?.trim() === "Try again",
      );
      expect(retryBtn).toBeDefined();
    }
  });

  it("drops a goal draft when another agent is selected", async () => {
    const router = TestBed.inject(Router);
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const textarea = el.querySelector(
      'textarea[aria-label="Developer goal"]',
    ) as HTMLTextAreaElement;
    textarea.value = "A draft written for the first agent.";
    textarea.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(fixture.componentInstance.hasUnsavedChanges()).toBe(true);

    try {
      await router.navigateByUrl("/?agent=other-agent");
      for (let round = 0; round < 3; round++) {
        fixture.detectChanges();
        await flushMicrotasks();
        flushInitialConfigRequests(httpMock);
      }
      await flushMicrotasks();
      fixture.detectChanges();

      expect(fixture.componentInstance.hasUnsavedChanges()).toBe(false);
      // The card of the next agent is loading or shows its goal: in both
      // cases the draft of the first agent is gone.
      const shown = el.querySelector<HTMLTextAreaElement>(
        'textarea[aria-label="Developer goal"]',
      );
      expect(shown?.value ?? "").not.toContain("first agent");
      expect(fixture.componentInstance.unsavedSectionNames()).toEqual([]);
    } finally {
      await router.navigateByUrl("/");
    }
  });

  /**
   * Opens the page, runs `start` to put a save or a check in flight, selects
   * another agent, answers the request with `answer`, and returns the page
   * as it stands then. With `afterReturn`, the first agent is selected again
   * and `afterReturn` runs on its card before the request is answered.
   */
  const answerAfterAgentChange = async (
    start: (el: HTMLElement, render: () => void) => Promise<void>,
    request: { method: string; url: string },
    answer: Record<string, unknown>,
    afterReturn?: (el: HTMLElement, render: () => void) => Promise<void>,
  ): Promise<HTMLElement> => {
    const router = TestBed.inject(Router);
    const fixture = TestBed.createComponent(ConfigPageComponent);
    fixture.detectChanges();
    await flushMicrotasks();
    flushInitialConfigRequests(httpMock);
    await flushMicrotasks();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    await start(el, () => fixture.detectChanges());
    fixture.detectChanges();
    await flushMicrotasks();
    const inFlight = httpMock.expectOne(
      (r) => r.method === request.method && r.url === request.url,
    );

    const settle = async (): Promise<void> => {
      for (let round = 0; round < 3; round++) {
        fixture.detectChanges();
        await flushMicrotasks();
        flushInitialConfigRequests(httpMock, {
          goal: {
            goal: "The goal of the other agent.",
            available: true,
            version: "v7",
          },
        });
      }
      await flushMicrotasks();
      fixture.detectChanges();
    };
    try {
      await router.navigateByUrl("/?agent=other-agent");
      await settle();
      if (afterReturn) {
        await router.navigateByUrl("/");
        await settle();
        await afterReturn(el, () => fixture.detectChanges());
        await settle();
      }
      inFlight.flush(answer);
      await settle();
    } finally {
      await router.navigateByUrl("/");
    }
    return el;
  };
  const clickButton = (root: HTMLElement, label: string): void => {
    const button = [...root.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === label,
    ) as HTMLButtonElement;
    button.click();
  };
  const readSavedBadge = (el: HTMLElement, card: string): string =>
    el.querySelector(`${card} .saved-badge`)?.textContent?.trim() ?? "";

  it("does not show the end of a goal save on the card of the agent selected since", async () => {
    const el = await answerAfterAgentChange(
      async (page, render) => {
        const textarea = page.querySelector(
          'textarea[aria-label="Developer goal"]',
        ) as HTMLTextAreaElement;
        textarea.value = "A goal saved for the first agent.";
        textarea.dispatchEvent(new Event("input"));
        render();
        clickButton(page, "Save goal");
      },
      { method: "PUT", url: "/api/goal" },
      { goal: "A goal saved for the first agent.", version: "v3" },
    );

    expect(readSavedBadge(el, "aqua-config-goal-card")).toBe("");
    const card = el.querySelector("aqua-config-goal-card") as HTMLElement;
    expect(card.textContent).not.toContain("Saving");
    expect(
      card.querySelector<HTMLTextAreaElement>(
        'textarea[aria-label="Developer goal"]',
      )?.readOnly ?? false,
    ).toBe(false);
  });

  it("keeps a goal draft written after the first agent is selected again when the save from before ends", async () => {
    const el = await answerAfterAgentChange(
      async (page, render) => {
        const textarea = page.querySelector(
          'textarea[aria-label="Developer goal"]',
        ) as HTMLTextAreaElement;
        textarea.value = "A goal saved before the agent changed.";
        textarea.dispatchEvent(new Event("input"));
        render();
        clickButton(page, "Save goal");
      },
      { method: "PUT", url: "/api/goal" },
      { goal: "A goal saved before the agent changed.", version: "v3" },
      async (page, render) => {
        const textarea = page.querySelector(
          'textarea[aria-label="Developer goal"]',
        ) as HTMLTextAreaElement;
        textarea.value = "A draft written after the return.";
        textarea.dispatchEvent(new Event("input"));
        render();
      },
    );

    expect(readSavedBadge(el, "aqua-config-goal-card")).toBe("");
    expect(
      el.querySelector<HTMLTextAreaElement>(
        'textarea[aria-label="Developer goal"]',
      )?.value,
    ).toBe("A draft written after the return.");
  });

  it("does not show the end of a schedule save on the card of the agent selected since", async () => {
    const el = await answerAfterAgentChange(
      async (page, render) => {
        const cronInput = page.querySelector(
          'input[aria-label="Cron schedule (UTC)"]',
        ) as HTMLInputElement;
        cronInput.value = "0 */4 * * *";
        cronInput.dispatchEvent(new Event("input"));
        render();
        clickButton(page, "Save schedule");
      },
      { method: "PUT", url: "/api/schedule" },
      { written: true },
    );

    expect(readSavedBadge(el, "aqua-config-schedule-card")).toBe("");
    expect(
      el.querySelector<HTMLInputElement>(
        'input[aria-label="Cron schedule (UTC)"]',
      )?.readOnly ?? false,
    ).toBe(false);
  });

  it("does not show the end of a selector save on the card of the agent selected since", async () => {
    const el = await answerAfterAgentChange(
      async (page, render) => {
        clickButton(page, "Add selector");
        render();
        clickButton(page, "Check selector");
        await flushMicrotasks();
        httpMock
          .expectOne(
            (r) => r.method === "POST" && r.url === "/api/selector/check",
          )
          .flush({
            refusal: "",
            changes: [
              {
                field: "investigation_selector_sql",
                before: "",
                after: DEFAULT_CONFIG.starter_selector,
              },
            ],
          });
        await flushMicrotasks();
        render();
        clickButton(page, "Save selector");
      },
      { method: "PUT", url: "/api/selector" },
      { written: true },
    );

    expect(readSavedBadge(el, "aqua-config-selector-card")).toBe("");
  });

  it("does not show the result of a telemetry check on the card of the agent selected since", async () => {
    const el = await answerAfterAgentChange(
      async (page) => {
        clickButton(
          page.querySelector("aqua-config-telemetry-card") as HTMLElement,
          "Check table",
        );
      },
      { method: "POST", url: "/api/telemetry/check" },
      {
        service_account: "aqua@demo-project.iam.gserviceaccount.com",
        checks: [
          {
            name: "table",
            status: "denied",
            target: "demo-project.agent_logs.events",
            detail: "Access Denied",
          },
        ],
        filled: [],
        changes: [],
        grants: [],
        ungranted: [],
        refusal: "",
      },
    );

    const card = el.querySelector("aqua-config-telemetry-card") as HTMLElement;
    expect(card.textContent).not.toContain("Access Denied");
    expect(card.querySelector("aqua-telemetry-check-result")).toBeNull();
  });
});
