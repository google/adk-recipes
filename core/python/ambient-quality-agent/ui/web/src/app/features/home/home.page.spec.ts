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

import { TestbedHarnessEnvironment } from "@angular/cdk/testing/testbed";
import { provideHttpClient } from "@angular/common/http";
import { provideZonelessChangeDetection } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatSnackBar } from "@angular/material/snack-bar";
import { MatSnackBarHarness } from "@angular/material/snack-bar/testing";
import { provideRouter, Router } from "@angular/router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  AquaHttpService,
  type InsightsQueryArgs,
  type InvestigationsPageOptions,
} from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import {
  clearInsightPendingDismiss,
  markInsightPendingDismiss,
  resetPendingDismissedInsights,
} from "../../data/pending-dismissals";
import { QueryCache } from "../../data/query-cache";
import type {
  AgentDeployment,
  AgentKey,
  AmbientHealth,
  CounterQueryOptions,
  DailyTotals,
  DailyTrends,
  Day,
  InsightView,
  InsightsPage,
  InvestigationListItem,
  InvestigationsPage,
} from "../../lib/aqua-types";
import { counters } from "../../lib/__fixtures__/counters";
import { buildInvestigation } from "../../lib/__fixtures__/investigations";
import { dayKey } from "../../lib/day-buckets";
import { formatDayRange, formatUtcDay } from "../../lib/formatters";
import { insightRcaPrompt } from "../../lib/insight-helpers";
import { provideAquaIcons } from "../../shared/icon-registry";
import { HomePageComponent } from "./home.page";

interface MockApiConfig {
  health?: AmbientHealth | Error;
  daily?: Day[] | Error;
  deployments?: AgentDeployment[];
  investigations?: InvestigationListItem[] | Error;
  inFlight?: InvestigationListItem[];
  newestDone?: InvestigationListItem[];
  /** Open insights, split by their status. */
  open?: InsightView[] | Error;
  dailyTotals?: DailyTotals | null;
  resolvedTotal?: number;
}

const DAY_MS = 86_400_000;

/** The time of every test: the fixtures count back from it, and each test
 *  sets the date of the page to it. */
const NOW_MS = Date.parse("2026-12-05T12:00:00Z");

/** The UTC day `offset` days before today. */
function day(offset: number): string {
  return dayKey(new Date(NOW_MS - offset * DAY_MS)) as string;
}

/** One day of the automatic investigations: 100 verdicts in the sample and
 *  an estimate for 1,000 trajectories at the same rate. */
function makeDay(
  offset: number,
  passed: number,
  extra: Partial<Day> = {},
): Day {
  return {
    day: day(offset),
    trajectories_evaluated: 100,
    trajectories_eval_passed: passed,
    trajectories_eval_failed: 100 - passed,
    trajectories_eval_errored: 0,
    trajectories_scanned: 1000,
    estimated_trajectories_eval_passed: passed * 10,
    estimated_trajectories_eval_failed: (100 - passed) * 10,
    insights_created: 0,
    investigations: 1,
    ...extra,
  };
}

/** Three days at 80% now, and 95% on the 14 days before. */
const NORMAL_DAILY: Day[] = [
  ...[0, 1, 2].map((offset) => makeDay(offset, 80)),
  ...Array.from({ length: 14 }, (_, index) => makeDay(index + 3, 95)),
];

function makeTotals(offsets: readonly number[], share = 1): DailyTotals {
  return {
    start_day: day(30),
    end_day: day(0),
    trigger: "ambient",
    days: offsets
      .map((offset) => ({
        day: day(offset),
        investigations: 1,
        share_investigations: share,
        trajectories_scanned: 1000,
      }))
      .sort((a, b) => a.day.localeCompare(b.day)),
  };
}

const NORMAL_TOTALS = makeTotals(Array.from({ length: 17 }, (_, i) => i));

function makeInsight(overrides: Partial<InsightView> = {}): InsightView {
  return {
    insight_id: "ins-1",
    observed_agent_key: "travel_desk_agent",
    label: "Failed to call `create_ticket` with date",
    status: "RECURRING",
    occurrence_count: 3,
    trajectory_count: 14,
    estimated_share: 0.042,
    impact: 0.85,
    last_investigation_id: "inv-002",
    last_investigation_at: new Date(NOW_MS - 3_600_000).toISOString(),
    first_seen_at: `${day(20)}T12:00:00Z`,
    created_at: `${day(20)}T12:00:00Z`,
    updated_at: new Date(NOW_MS - 3_600_000).toISOString(),
    resolved_at: null,
    diagnosis: "",
    has_root_cause: false,
    daily: [],
    ...overrides,
  };
}

/** Six open insights: one first seen yesterday, five older. The estimated
 *  counts make their shares now 4%, 3%, 2.5%, 2%, 1.5% and 1%. */
const NORMAL_OPEN: InsightView[] = [
  makeInsight({
    insight_id: "ins-new",
    label: "Drops the destination when chaining a booking",
    status: "NEW",
    first_seen_at: `${day(1)}T12:00:00Z`,
    daily: [
      {
        day: day(1),
        trajectory_count: 8,
        estimated_trajectory_count: 80,
        investigations: 1,
      },
    ],
  }),
  ...[90, 75, 60, 45, 30].map((estimated, index) =>
    makeInsight({
      insight_id: `ins-old-${index}`,
      label:
        index === 0
          ? "Failed to call `create_ticket` with date"
          : `Recurring defect ${index}`,
      has_root_cause: index === 0,
      daily: [
        {
          day: day(0),
          trajectory_count: 9,
          estimated_trajectory_count: estimated,
          investigations: 1,
        },
        {
          day: day(5),
          trajectory_count: 2,
          estimated_trajectory_count: 10,
          investigations: 1,
        },
      ],
    }),
  ),
];

const BASE_COUNTERS = counters({
  trajectories_scanned: 400,
  trajectories_ingested: 100,
  trajectories_evaluated: 100,
  trajectories_eval_passed: 82,
  trajectories_eval_failed: 18,
  trajectories_evaluated_with_risk_signals: 12,
  rubrics_generated: 4,
  findings_generated: 18,
  clusters_created: 2,
  clusters_verified: 2,
  insights_created: 1,
  insights_recurring: 1,
});

function makeInvestigation(
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return buildInvestigation({
    investigation_id: "inv-002abcdef",
    observed_agent_key: "travel_desk_agent",
    created_at: new Date(NOW_MS - 3_600_000).toISOString(),
    finished_at: new Date(NOW_MS - 3_500_000).toISOString(),
    window_start: new Date(NOW_MS - 90_000_000).toISOString(),
    window_end: new Date(NOW_MS - 3_600_000).toISOString(),
    elapsed_seconds: 95,
    metrics_passed: 82,
    metrics_failed: 18,
    counters: { ...BASE_COUNTERS },
    ...overrides,
  });
}

const NORMAL_HEALTH: AmbientHealth = {
  verdict: "watching",
  reason: "the last scheduled investigation ran 1 hour ago",
  schedule: "0 12 * * *",
  max_age_hours: 48,
  last_scheduled_finish: new Date(NOW_MS - 3_600_000).toISOString(),
  last_investigation: {
    investigation_id: "inv-002abcdef",
    finished_at: new Date(NOW_MS - 2 * 3_600_000).toISOString(),
    status: "done",
    trigger_type: "manual",
    trajectories: 100,
    trajectories_judged: 100,
    trajectories_passed: 82,
    trajectories_errored: 0,
    pass_rate: 0.82,
  },
  open_findings: 6,
  worst_finding: null,
};

function createApiStub(cfg: MockApiConfig) {
  const resolveOrReject = <T>(val: T | Error): Promise<T> =>
    val instanceof Error ? Promise.reject(val) : Promise.resolve(val);

  return {
    getHealth: vi.fn((_key?: AgentKey) =>
      resolveOrReject(cfg.health ?? NORMAL_HEALTH),
    ),
    getDailyTrends: vi.fn((_key?: AgentKey, _options?: CounterQueryOptions) => {
      const daily = cfg.daily ?? NORMAL_DAILY;
      if (daily instanceof Error) return Promise.reject(daily);
      return Promise.resolve<DailyTrends>({
        days: daily,
        deployments: cfg.deployments ?? [],
      });
    }),
    getInvestigations: vi.fn((_key?: AgentKey) =>
      resolveOrReject(cfg.investigations ?? [makeInvestigation()]),
    ),
    getInvestigationsPage: vi.fn(
      (_key?: AgentKey, options?: InvestigationsPageOptions) =>
        Promise.resolve<InvestigationsPage>({
          investigations: options?.status?.includes("done")
            ? (cfg.newestDone ?? [])
            : (cfg.inFlight ?? []),
          total: null,
          next_page_token: null,
        }),
    ),
    getInsights: vi.fn((_key: AgentKey, args?: InsightsQueryArgs) => {
      if (args?.status === "RESOLVED") {
        return Promise.resolve<InsightsPage>({
          insights: [],
          total: cfg.resolvedTotal ?? 2,
        });
      }
      const open = cfg.open ?? NORMAL_OPEN;
      if (open instanceof Error) return Promise.reject(open);
      const matching = open.filter((item) => item.status === args?.status);
      const pageSize = args?.pageSize ?? matching.length;
      const first = ((args?.page ?? 1) - 1) * pageSize;
      return Promise.resolve<InsightsPage>({
        insights: matching.slice(first, first + pageSize),
        total: matching.length,
        daily_totals:
          cfg.dailyTotals === undefined ? NORMAL_TOTALS : cfg.dailyTotals,
      });
    }),
    getConfig: vi.fn(),
    getInsight: vi.fn(() => Promise.resolve({})),
    dismissInsight: vi.fn(() => Promise.resolve({ dismissed: true })),
  };
}

async function flushQueries(fixture: {
  detectChanges: () => void;
  whenStable: () => Promise<unknown>;
}) {
  for (let pass = 0; pass < 3; pass++) {
    fixture.detectChanges();
    await Promise.resolve();
    await new Promise((resolve) => setTimeout(resolve, 0));
    fixture.detectChanges();
    await fixture.whenStable();
  }
  fixture.detectChanges();
}

function summary(el: HTMLElement): HTMLElement {
  return el.querySelector('[aria-label="Monitoring summary"]') as HTMLElement;
}

/** The text of an element on one line, as a reader sees it. */
function readText(el: Element | null | undefined): string {
  return el?.textContent?.replace(/\s+/g, " ").trim() ?? "";
}

function tiles(el: HTMLElement): HTMLElement[] {
  return [...summary(el).querySelectorAll<HTMLElement>(".tile")];
}

function headings(el: HTMLElement): (string | undefined)[] {
  return [...el.querySelectorAll("h2")].map((h) => h.textContent?.trim());
}

describe("HomePageComponent", () => {
  beforeEach(() => {
    window.localStorage.clear();
    // Only the date is replaced: timers run as they do.
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(NOW_MS));
  });

  afterEach(() => {
    vi.useRealTimers();
    TestBed.inject(MatSnackBar).dismiss();
    resetPendingDismissedInsights();
    window.localStorage.clear();
    for (const meta of document.querySelectorAll('meta[name="aqua-viewer"]')) {
      meta.remove();
    }
  });

  function setup(cfg: MockApiConfig = {}, viewer = false) {
    if (viewer) {
      const meta = document.createElement("meta");
      meta.name = "aqua-viewer";
      meta.content = "1";
      document.head.appendChild(meta);
    }
    const apiStub = createApiStub(cfg);

    TestBed.configureTestingModule({
      providers: [
        provideZonelessChangeDetection(),
        provideHttpClient(),
        provideRouter([
          { path: "", component: HomePageComponent },
          { path: "c", component: HomePageComponent },
          { path: "insights", component: HomePageComponent },
          { path: "insights/:insightId", component: HomePageComponent },
          { path: "investigations", component: HomePageComponent },
        ]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: apiStub },
      ],
    });

    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    const fixture = TestBed.createComponent(HomePageComponent);
    return {
      fixture,
      apiStub,
      router: TestBed.inject(Router),
      agentContext: TestBed.inject(AgentContext),
    };
  }

  it("renders four tiles, the pass rate line, the ask bar and what is failing now, in this order, without NaN", async () => {
    const { fixture, apiStub } = setup();
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector("h1")?.textContent?.trim()).toBe("Overview");
    expect(el.querySelector(".subtitle")?.textContent?.trim()).toBe(
      `${formatDayRange(day(30), day(0))} · UTC days`,
    );
    // The page's main action is in its header, before Refresh.
    expect(
      el.querySelector(
        'aqua-page-frame .actions aqua-run-investigation-button.page-action [aria-label="Run investigation"]',
      ),
    ).not.toBeNull();

    // One read of the days serves the tiles, the chart and the windows.
    expect(apiStub.getDailyTrends).toHaveBeenCalledTimes(1);
    expect(apiStub.getDailyTrends).toHaveBeenCalledWith(undefined, {
      days: 31,
      trigger: "ambient",
    });

    const [passRate, openInsights, evaluated, monitoring] = tiles(el);
    expect(tiles(el).length).toBe(4);
    // The label names the days of the value, and the change stands beside
    // the value: every tile is a label, a value and one line.
    expect(passRate?.querySelector(".label")?.textContent).toBe(
      `Pass rate (${formatDayRange(day(2), day(0))})`,
    );
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("80%");
    const difference = passRate?.querySelector(
      ".value-row aqua-status-display .status",
    );
    expect(difference?.textContent?.trim()).toBe("15 pts");
    expect(difference?.getAttribute("data-presentation")).toBe("warning");
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      `vs 95% in ${formatDayRange(day(16), day(3))}`,
    );
    const passRateTrigger = passRate?.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    expect(passRateTrigger).not.toBeNull();
    passRateTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain(
      "Weighted sampling Estimated for every trajectory in the windows of the automatic investigations of these days.",
    );
    passRateTrigger.click();
    fixture.detectChanges();

    expect(openInsights?.querySelector(".value")?.textContent?.trim()).toBe(
      "6",
    );
    // The insights that still ask for a diagnosis are a link to them.
    expect(readText(openInsights?.querySelector(".detail"))).toBe(
      `1 new since ${formatUtcDay(day(2))} · 5 not diagnosed`,
    );
    expect(openInsights?.querySelector(".detail a")?.getAttribute("href")).toBe(
      "/insights?hasRootCause=false",
    );
    expect(
      openInsights?.querySelector("a.value-link")?.getAttribute("href"),
    ).toBe("/insights");
    const openInsightsTrigger = openInsights?.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    expect(openInsightsTrigger).not.toBeNull();
    openInsightsTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("New and recurring");
    openInsightsTrigger.click();
    fixture.detectChanges();

    // 17 days of 100 verdicts out of 1,000 trajectories each.
    expect(evaluated?.querySelector(".label")?.textContent).toBe(
      "Evaluated (31 days)",
    );
    expect(evaluated?.querySelector(".value")?.textContent?.trim()).toBe("10%");
    expect(evaluated?.querySelector(".detail")?.textContent?.trim()).toBe(
      "1,700 of 17,000 trajectories",
    );
    expect(evaluated?.querySelector("a.value-link")?.getAttribute("href")).toBe(
      "/investigations",
    );

    expect(monitoring?.querySelector(".value")?.textContent?.trim()).toBe(
      "Watching",
    );
    expect(monitoring?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Daily at 12:00 PM UTC · last evaluation 2h ago, manual",
    );
    expect(monitoring?.querySelector("a")).toBeNull();

    // No insight belongs to a sub-agent: the chart stands alone. Nothing
    // runs, so no section stands between the tiles and the chart.
    expect(headings(el)).toEqual([
      "Pass rate per day",
      "What is failing now",
      "Latest investigations",
    ]);
    expect(el.querySelector("aqua-bar-list")).toBeNull();

    // The chart: one bucket per day. The tile has the rates of the two
    // windows, so the line at rest says the lowest day instead.
    const chart = el.querySelector("aqua-rate-line-chart") as HTMLElement;
    expect(
      chart
        .querySelector(".aqua-chart-readout")
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toBe(`Lowest 80% on ${formatUtcDay(day(2))}`);
    expect(chart.querySelectorAll('[role="option"]').length).toBe(31);
    expect(
      chart
        .querySelector('[role="option"]:last-child')
        ?.getAttribute("aria-label"),
    ).toBe(
      `${formatUtcDay(day(0))}: 80% · 100 evaluated of 1,000 trajectories`,
    );
    // Descriptive section subtitles and info buttons are replaced by heading hover cards.
    expect(el.querySelectorAll("aqua-section-sheet .subtitle")).toHaveLength(0);
    const rateHeadingTrigger = el.querySelector(
      "aqua-section-sheet h2 .aqua-tip-trigger",
    ) as HTMLElement;
    expect(rateHeadingTrigger).not.toBeNull();
    rateHeadingTrigger.click();
    fixture.detectChanges();
    const rateCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(rateCard).toContain(
      "Estimated share of all trajectories that pass their evaluation",
    );
    expect(rateCard).toContain("One point One UTC day");
    expect(rateCard).not.toContain("Buckets");
    expect(rateCard).toContain("Starts at 40%");
    rateHeadingTrigger.click();
    fixture.detectChanges();

    // What is failing now: the first five of six rows, sorted by the impact,
    // single-line with merged delta + percentage and New / Diagnosed badges.
    const table = el.querySelector("aqua-insights-table table") as HTMLElement;
    const rows = [...table.querySelectorAll("tbody tr")];
    expect(rows.length).toBe(5);
    expect(
      rows.map((row) => row.querySelector(".impact-pct")?.textContent?.trim()),
    ).toEqual(["4.0%", "3.0%", "2.5%", "2.0%", "1.5%"]);
    expect(
      rows[0]
        ?.querySelector('[data-presentation="new-badge"]')
        ?.textContent?.trim(),
    ).toBe("New");
    // "New" carries no trend arrow; recurring rising rows show an up arrow beside %.
    expect(
      rows[0]?.querySelector(".impact-cell")?.getAttribute("data-trend"),
    ).toBe("none");
    expect(rows[0]?.querySelector(".impact-arrow")).toBeNull();
    expect(
      rows[1]?.querySelector(".impact-cell")?.getAttribute("data-trend"),
    ).toBe("up");
    expect(
      rows[1]?.querySelector(".impact-arrow")?.getAttribute("aria-label"),
    ).toBe("Up 3.0 pts");
    // Overview shares the Insights table structure, including the right-aligned Age column.
    expect(table.querySelector("th.age-col")?.textContent?.trim()).toBe("Age");
    expect(
      rows[1]
        ?.querySelector('td.diagnosis-col [data-presentation="positive"]')
        ?.textContent?.trim(),
    ).toBe("Diagnosed");
    // Single-line rows: no sub-line under the title or under the percentage.
    expect(table.querySelector("aqua-insight-sub-line")).toBeNull();
    expect(table.querySelector(".sub-line")).toBeNull();
    // A label renders its code span through the shared markdown component.
    expect(
      [...table.querySelectorAll("code")].map((c) => c.textContent?.trim()),
    ).toContain("create_ticket");
    const allLink = [...el.querySelectorAll("a")].find((a) =>
      /All 6 open insights/.test(a.textContent ?? ""),
    );
    expect(allLink?.getAttribute("href")).toBe("/insights");

    // The tiles, the chart, the ask bar under the chart, then the table at
    // the whole width of the page.
    const summary = el.querySelector(".summary-section") as HTMLElement;
    const askBar = el.querySelector("aqua-ask-bar") as HTMLElement;
    const rateChart = el.querySelector("aqua-rate-line-chart") as HTMLElement;
    const grid = el.querySelector(".detail-grid") as HTMLElement;
    expect(grid.contains(rateChart)).toBe(true);
    expect(grid.contains(table)).toBe(false);
    expect(
      summary.compareDocumentPosition(rateChart) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      rateChart.compareDocumentPosition(askBar) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(grid.contains(askBar)).toBe(false);
    expect(
      askBar.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();

    expect(el.querySelector("aqua-pipeline-chart")).toBeNull();
    expect(el.querySelector("aqua-daily-bar-chart")).toBeNull();
    expect(el.textContent).not.toContain("NaN");
  });

  it("counts the open insights by sub-agent beside the chart, and each name opens its insights", async () => {
    const { fixture } = setup({
      open: NORMAL_OPEN.map((insight, index) => ({
        ...insight,
        agent_id: index < 4 ? "expense_agent" : index < 5 ? "policy_agent" : "",
      })),
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(headings(el)).toEqual([
      "Pass rate per day",
      "Open insights by agent",
      "What is failing now",
      "Latest investigations",
    ]);
    const grid = el.querySelector(".detail-grid") as HTMLElement;
    expect(grid.classList.contains("detail-grid-single")).toBe(false);
    const list = grid.querySelector("aqua-bar-list") as HTMLElement;
    const rows = [...list.querySelectorAll('[role="listitem"]')];
    // The most insights first; the insight of no sub-agent counts for the
    // observed agent.
    expect(
      rows.map((row) => [
        row.querySelector(".row-label")?.textContent?.trim(),
        row.querySelector(".row-value")?.textContent?.trim(),
        row.querySelector(".aqua-chart-track")?.getAttribute("aria-label"),
      ]),
    ).toEqual([
      ["expense_agent", "4", "4 of 6 open insights"],
      ["policy_agent", "1", "1 of 6 open insights"],
      ["travel_desk_agent", "1", "1 of 6 open insights"],
    ]);
    expect(rows[0]?.querySelector(".row-detail")?.textContent?.trim()).toBe(
      "Highest impact 4.0%",
    );
    expect(rows[0]?.querySelector("a.row-label")?.getAttribute("href")).toBe(
      "/insights?subagent=expense_agent",
    );
    expect(
      list
        .closest("aqua-section-sheet")
        ?.querySelector(".aqua-chart-readout")
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toBe("Agents 3");
    // The readout counts the rows of the list, the observed agent too: the
    // label must not call them sub-agents.
    expect(rows).toHaveLength(3);
    expect(
      list.querySelector('[role="list"]')?.getAttribute("aria-label"),
    ).toBe("Open insights by agent");

    // The table has the whole width of the page, after the grid.
    const table = el.querySelector("aqua-insights-table") as HTMLElement;
    expect(grid.contains(table)).toBe(false);
  });

  it("lists what runs now under the tiles and the latest five investigations at the end, and keeps Run investigation available", async () => {
    const hoursAgo = (hours: number): string =>
      new Date(NOW_MS - hours * 3_600_000).toISOString();
    const running = makeInvestigation({
      investigation_id: "inv-running-1",
      trigger_type: "manual",
      status: "running",
      created_at: hoursAgo(0.1),
      finished_at: null,
    });
    const finished = Array.from({ length: 7 }, (_, index) =>
      makeInvestigation({
        investigation_id: `inv-done-${index}`,
        created_at: hoursAgo(6 * (index + 1)),
        finished_at: hoursAgo(6 * (index + 1) - 0.1),
        window_start: hoursAgo(6 * (index + 2)),
        window_end: hoursAgo(6 * (index + 1)),
      }),
    );
    const due = makeInvestigation({
      investigation_id: "inv-due",
      status: "scheduled",
      created_at: hoursAgo(0.5),
      finished_at: null,
    });
    const { fixture, apiStub } = setup({
      investigations: [due, running, ...finished],
      inFlight: [running, due],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(headings(el)).toEqual([
      "Running now",
      "Pass rate per day",
      "What is failing now",
      "Latest investigations",
    ]);
    // What runs stands directly under the tiles, with its way to cancel.
    const summary = el.querySelector(".summary-section") as HTMLElement;
    const strip = el.querySelector(".live-strip") as HTMLElement;
    const chart = el.querySelector("aqua-rate-line-chart") as HTMLElement;
    expect(
      summary.compareDocumentPosition(strip) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      strip.compareDocumentPosition(chart) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    const liveRows = [...strip.querySelectorAll(".live-row")];
    expect(liveRows.length).toBe(1);
    expect(liveRows[0]?.querySelector("a")?.getAttribute("href")).toBe(
      "/investigations/inv-running-1",
    );
    expect(liveRows[0]?.querySelector("button")?.textContent).toContain(
      "Cancel",
    );

    // The five newest investigations that started and do not run, after
    // the table of insights: not the one that runs, not the one that is due.
    const tables = [...el.querySelectorAll("aqua-investigation-rows-table")];
    const latest = tables.at(-1) as HTMLElement;
    const insights = el.querySelector("aqua-insights-table") as HTMLElement;
    expect(
      insights.compareDocumentPosition(latest) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      [...latest.querySelectorAll("a.row-link")].map((link) =>
        link.getAttribute("data-investigation-id"),
      ),
    ).toEqual([
      "inv-done-0",
      "inv-done-1",
      "inv-done-2",
      "inv-done-3",
      "inv-done-4",
    ]);
    const all = [...el.querySelectorAll("a")].find((a) =>
      /All investigations/.test(a.textContent ?? ""),
    );
    expect(all?.getAttribute("href")).toBe("/investigations");

    // The button names its action while an investigation runs.
    const run = el.querySelector(
      "aqua-run-investigation-button button",
    ) as HTMLButtonElement;
    expect(run.getAttribute("aria-label")).toBe("Run investigation");
    expect(run.getAttribute("aria-busy")).toBeNull();

    // Cancel asks first, then cancels that investigation.
    strip.querySelector<HTMLButtonElement>(".live-row button")?.click();
    fixture.detectChanges();
    const dialog = document.querySelector("mat-dialog-container");
    expect(dialog?.textContent).toContain("Cancel this investigation?");
    expect(apiStub.getInvestigations).toHaveBeenCalled();
    [...(dialog?.querySelectorAll("button") ?? [])]
      .find((button) => /Keep investigation/.test(button.textContent ?? ""))
      ?.click();
    fixture.detectChanges();
  });

  it("shows the rate without a comparison for a new agent", async () => {
    const { fixture } = setup({
      daily: [makeDay(0, 90)],
      open: [],
      dailyTotals: makeTotals([0]),
      resolvedTotal: 0,
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const [passRate, openInsights] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("90%");
    expect(passRate?.querySelector("aqua-status-display")).toBeNull();
    expect(passRate?.querySelector(".label")?.textContent).toBe(
      `Pass rate (${formatUtcDay(day(0))})`,
    );
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Comparison after 3 more days",
    );
    expect(openInsights?.querySelector(".value")?.textContent?.trim()).toBe(
      "0",
    );
    expect(openInsights?.querySelector(".detail")?.textContent?.trim()).toBe(
      "0 resolved",
    );

    // One day with a pass rate is not a trend: the chart opens as its table.
    const chart = el.querySelector("aqua-rate-line-chart") as HTMLElement;
    expect(
      chart.querySelector(".aqua-chart-readout")?.textContent?.trim(),
    ).toBe("1 day with a pass rate in 31 days");
    expect(chart.querySelector("table")).not.toBeNull();

    // A block without content: one muted sentence at the start of the
    // sheet, not a centered bold heading.
    expect(
      [...el.querySelectorAll("p.aqua-empty-line")].map((p) =>
        p.textContent?.trim(),
      ),
    ).toContain(
      `No open insights in 1 automatic investigation since ${formatUtcDay(day(30))}.`,
    );
    expect(el.querySelector("aqua-empty-state")).toBeNull();
    expect(el.querySelector("aqua-insights-table")).toBeNull();
    // Nothing changed and nothing is open: no suggested prompt.
    expect(el.querySelectorAll(".prompt-chip").length).toBe(0);
    expect(el.textContent).not.toContain("NaN");
  });

  it("says when the comparison ends for an agent whose first result is older than 3 days", async () => {
    const { fixture } = setup({
      daily: [makeDay(0, 90), makeDay(1, 90), makeDay(2, 90)],
    });
    await flushQueries(fixture);
    const [passRate] = tiles(fixture.nativeElement as HTMLElement);
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Comparison after 1 more day",
    );
  });

  it("says Latest in the tile and in the table when the newest result is older than 3 days, without a change", async () => {
    const totals = makeTotals([6, 9]);
    const { fixture } = setup({
      daily: [makeDay(6, 70), makeDay(9, 90)],
      dailyTotals: totals,
      open: [
        makeInsight({
          insight_id: "ins-late",
          status: "NEW",
          first_seen_at: `${day(6)}T12:00:00Z`,
          daily: [
            {
              day: day(6),
              trajectory_count: 5,
              estimated_trajectory_count: 50,
              investigations: 1,
            },
          ],
        }),
      ],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const [passRate, openInsights] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("70%");
    expect(passRate?.querySelector("aqua-status-display")).toBeNull();
    expect(passRate?.querySelector(".label")?.textContent).toBe(
      `Pass rate (latest, ${formatUtcDay(day(6))})`,
    );
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      "No evaluated trajectories for 6d",
    );
    expect(readText(openInsights?.querySelector(".detail"))).toBe(
      `1 new since ${formatUtcDay(day(6))} · 1 not diagnosed`,
    );

    const headers = [...el.querySelectorAll("aqua-insights-table th")].map(
      (th) => th.textContent?.replace(/\s+/g, " ").trim(),
    );
    // The heading tip carries the stale Latest day; the table shares the
    // Age, Impact, Diagnosis and Actions columns.
    expect(headers).toEqual([
      "Insight",
      "Age",
      "Last 14 days",
      "Impact",
      "Diagnosis",
      "Actions",
    ]);
    const failingTrigger = [
      ...el.querySelectorAll("aqua-section-sheet h2 .aqua-tip-trigger"),
    ][1] as HTMLElement;
    failingTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toMatch(new RegExp(`Latest\\s*${formatUtcDay(day(6))}`));
    failingTrigger.click();
    fixture.detectChanges();
    expect(el.querySelector("aqua-insights-table .impact-arrow")).toBeNull();
    // A difference to a day that old would read as a change of today: no
    // prompt asks what changed.
    expect(
      [...el.querySelectorAll(".prompt-chip")].map((chip) =>
        chip.textContent?.trim().replace(/: .*$/, ""),
      ),
    ).toEqual(["Which insight should I look at first?", "Diagnose in chat"]);
  });

  it("changes the table to trajectories reviewed when there is no estimate", async () => {
    const sampleDay = (offset: number, passed: number): Day =>
      makeDay(offset, passed, {
        estimated_trajectories_eval_passed: 0,
        estimated_trajectories_eval_failed: 0,
      });
    const { fixture } = setup({
      daily: [sampleDay(0, 80), sampleDay(5, 90)],
      dailyTotals: makeTotals([0, 5], 0),
      open: [
        makeInsight({
          insight_id: "ins-a",
          daily: [
            {
              day: day(0),
              trajectory_count: 12,
              estimated_trajectory_count: null,
              investigations: 1,
            },
            {
              day: day(5),
              trajectory_count: 4,
              estimated_trajectory_count: null,
              investigations: 1,
            },
          ],
        }),
      ],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const [passRate] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("80%");
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      `vs 90% on ${formatUtcDay(day(5))} · in the sample · no estimate for all trajectories`,
    );
    // Two results that are not neighbors would be two dots: the chart opens
    // as its table, where no axis is drawn, and the heading tip names none.
    expect(el.querySelector("aqua-rate-line-chart table")).not.toBeNull();
    const [rateTrigger, failingTrigger] = [
      ...el.querySelectorAll<HTMLElement>(
        "aqua-section-sheet h2 .aqua-tip-trigger",
      ),
    ];
    rateTrigger?.click();
    fixture.detectChanges();
    const rateCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(rateCard).toContain(
      "Share of the evaluated trajectories that pass their evaluation.",
    );
    expect(rateCard).toContain("One point One UTC day");
    expect(rateCard).not.toContain("Buckets");
    expect(rateCard).not.toContain("Starts at");
    failingTrigger?.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Evaluated trajectories with the insight");
    failingTrigger?.click();
    fixture.detectChanges();

    const table = el.querySelector("aqua-insights-table") as HTMLElement;
    const headers = [...table.querySelectorAll("th")].map((th) =>
      [...th.querySelectorAll(".head-word, .head-line")].map((line) =>
        line.textContent?.trim(),
      ),
    );
    // The header keeps the days of Now and adds the unit; a table of
    // counts has no Before.
    expect(headers).toEqual([
      [],
      [],
      [],
      ["Now", `${formatUtcDay(day(0))} · evaluated`],
      [],
      [],
    ]);
    const cells = [...table.querySelectorAll("tbody td.num-col")].map((td) =>
      td.textContent?.trim(),
    );
    expect(cells).toEqual(["12"]);
    expect(table.textContent).not.toContain("%");
    // No banner on Overview: the subtitle carries the change of unit.
    expect(el.querySelector('[role="note"]')).toBeNull();
  });

  it("falls back to the newest investigation of any trigger, with its window and trigger, when no automatic investigation evaluated a trajectory", async () => {
    const { fixture, apiStub } = setup({
      daily: [],
      dailyTotals: { ...makeTotals([]), days: [] },
      newestDone: [
        makeInvestigation({
          investigation_id: "inv-manual",
          trigger_type: "manual",
          window_start: "2026-11-28T00:00:00Z",
          window_end: "2026-12-05T00:00:00Z",
        }),
      ],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(apiStub.getInvestigationsPage).toHaveBeenCalledWith(undefined, {
      status: ["done"],
      pageSize: 10,
    });
    const [passRate, openInsights] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("82%");
    expect(passRate?.querySelector("aqua-status-display")).toBeNull();
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Manual · Nov 28 – Dec 5 · 7 days · in the sample",
    );
    expect(readText(openInsights?.querySelector(".detail"))).toBe(
      "5 not diagnosed",
    );

    // The chart has no line; the table has one column over the lifetime.
    expect(el.querySelector("aqua-rate-line-chart")).toBeNull();
    expect(el.textContent).toContain(
      "No automatic investigation evaluated a trajectory in the last 31 days.",
    );
    // The tile says "in the sample": its card has the definition of the
    // sample, not the one of the estimate.
    const fallbackTrigger = passRate?.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    fallbackTrigger.click();
    fixture.detectChanges();
    const fallbackCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(fallbackCard).toContain(
      "Share of the evaluated trajectories that pass their evaluation.",
    );
    expect(fallbackCard).not.toContain("Weighted sampling");
    fallbackTrigger.click();
    fixture.detectChanges();
    // The chart block says it: the table does not say it again.
    expect(el.querySelector("aqua-insights-table .aqua-table-note")).toBeNull();
    const table = el.querySelector("aqua-insights-table") as HTMLElement;
    expect(
      [...table.querySelectorAll("th")].map((th) => th.textContent?.trim()),
    ).toEqual(["Insight", "Age", "Impact", "Diagnosis", "Actions"]);
    const failingTrigger = [
      ...el.querySelectorAll<HTMLElement>(
        "aqua-section-sheet h2 .aqua-tip-trigger",
      ),
    ][1];
    failingTrigger?.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("All time");
    failingTrigger?.click();
    fixture.detectChanges();
    expect(
      table
        .querySelector("tbody td.num-col")
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toBe("4.2%");
    expect(el.textContent).not.toContain("NaN");
  });

  it("shows a dash and the reason of the health check when no investigation evaluated a trajectory", async () => {
    const { fixture } = setup({
      daily: [],
      open: [],
      dailyTotals: null,
      investigations: [],
      health: {
        ...NORMAL_HEALTH,
        verdict: "never",
        reason: "no investigation has run yet",
        last_investigation: null,
      },
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const [passRate, , , monitoring] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("—");
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      "no investigation has run yet",
    );
    expect(monitoring?.querySelector(".value")?.textContent?.trim()).toBe(
      "Never run",
    );
    expect(el.textContent).toContain("No investigation has finished yet.");
    expect(el.querySelector("table")).toBeNull();
    expect(el.textContent).not.toContain("NaN");
  });

  it("keeps a chart with few results a chart while two neighboring days have a result, and counts weeks in the table of a weekly chart", async () => {
    // 5 result days of 31, in two runs: a line with a gap, not a table.
    const { fixture, router } = setup({
      daily: [0, 1, 2, 10, 11].map((offset) => makeDay(offset, 90)),
    });
    await router.navigateByUrl("/");
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const chart = () => el.querySelector("aqua-rate-line-chart") as HTMLElement;
    expect(chart().querySelector("table")).toBeNull();
    expect(chart().querySelectorAll('[role="option"]').length).toBe(31);
    // Every day has the same rate: the line has no lowest day to name.
    expect(
      chart().querySelector(".aqua-chart-readout")?.textContent?.trim() ?? "",
    ).toBe("");
    expect(tiles(el)[0]?.querySelector(".detail")?.textContent?.trim()).toBe(
      `vs 90% in ${formatDayRange(day(11), day(10))}`,
    );
    const rateTrigger = el.querySelector(
      "aqua-section-sheet h2 .aqua-tip-trigger",
    ) as HTMLElement;
    rateTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Starts at");
    rateTrigger.click();
    fixture.detectChanges();
    TestBed.resetTestingModule();

    // Two result days three weeks apart: two dots, so the table, and the
    // readout counts weeks, not investigations.
    const weekly = setup({ daily: [makeDay(0, 90), makeDay(21, 90)] });
    await weekly.router.navigateByUrl("/?days=90");
    await flushQueries(weekly.fixture);
    const weeklyEl = weekly.fixture.nativeElement as HTMLElement;
    const weeklyChart = weeklyEl.querySelector(
      "aqua-rate-line-chart",
    ) as HTMLElement;
    expect(weeklyChart.querySelector("th")?.textContent?.trim()).toBe("Week");
    expect(
      weeklyChart.querySelector(".aqua-chart-readout")?.textContent?.trim(),
    ).toBe("2 weeks with a pass rate in 90 days");
    const weeklyTrigger = weeklyEl.querySelector(
      "aqua-section-sheet h2 .aqua-tip-trigger",
    ) as HTMLElement;
    weeklyTrigger.click();
    weekly.fixture.detectChanges();
    const weeklyCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(weeklyCard).toContain("One point One UTC week");
    expect(weeklyCard).not.toContain("Starts at");
    weeklyTrigger.click();
    weekly.fixture.detectChanges();
    weekly.fixture.destroy();
    TestBed.resetTestingModule();

    // A line of weeks names its lowest week by its days.
    const line = setup({
      daily: Array.from({ length: 31 }, (_, offset) =>
        makeDay(offset, offset === 20 ? 50 : 90),
      ),
    });
    await line.router.navigateByUrl("/?days=90");
    await flushQueries(line.fixture);
    expect(
      (line.fixture.nativeElement as HTMLElement)
        .querySelector("aqua-rate-line-chart .aqua-chart-readout")
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toMatch(/^Lowest \d+% in [A-Z][a-z]{2} \d+/);
    line.fixture.destroy();
  });

  it("says in the tile that the two rates come from the sample when the line shows estimates", async () => {
    const sampleDay = (offset: number, passed: number): Day =>
      makeDay(offset, passed, {
        estimated_trajectories_eval_passed: 0,
        estimated_trajectories_eval_failed: 0,
      });
    // "Now" has estimates and "Before" has none: the comparison uses the
    // sample for both, while the line draws the estimates it has.
    const { fixture } = setup({
      daily: [
        makeDay(0, 80),
        makeDay(1, 80),
        sampleDay(3, 90),
        sampleDay(4, 90),
      ],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(tiles(el)[0]?.querySelector(".value")?.textContent?.trim()).toBe(
      "80%",
    );
    expect(tiles(el)[0]?.querySelector(".detail")?.textContent?.trim()).toBe(
      `vs 90% in ${formatDayRange(day(4), day(3))} · in the sample`,
    );
    // The card of the tile follows the tile, not the line: it defines the
    // rate of the sample and has no note on weighted sampling.
    const tileTrigger = tiles(el)[0]?.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    tileTrigger.click();
    fixture.detectChanges();
    const tileCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(tileCard).toContain(
      "Share of the evaluated trajectories that pass their evaluation.",
    );
    expect(tileCard).not.toContain("Estimated");
    expect(tileCard).not.toContain("Weighted sampling");
    tileTrigger.click();
    fixture.detectChanges();
    // The line draws the estimates it has, and its card says so.
    const lineTrigger = el.querySelector(
      "aqua-section-sheet h2 .aqua-tip-trigger",
    ) as HTMLElement;
    lineTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Estimated share of all trajectories");
    lineTrigger.click();
    fixture.detectChanges();
  });

  it("names an investigation that finished without a verdict as one that evaluated no trajectory", async () => {
    const { fixture } = setup({
      daily: [],
      open: [],
      dailyTotals: { ...makeTotals([]), days: [] },
      resolvedTotal: 0,
      investigations: [makeInvestigation({ counters: undefined })],
      health: {
        ...NORMAL_HEALTH,
        // A status note, not a cause: the pass rate tile does not print it.
        reason: "scheduled investigations arrive about every 6h",
        last_investigation: {
          ...(NORMAL_HEALTH.last_investigation as NonNullable<
            AmbientHealth["last_investigation"]
          >),
          trajectories_judged: 0,
          pass_rate: null,
        },
      },
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const [passRate, , , monitoring] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("—");
    expect(passRate?.querySelector(".detail")?.textContent?.trim()).toBe(
      "No investigation has evaluated a trajectory yet",
    );
    expect(monitoring?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Daily at 12:00 PM UTC · last investigation 2h ago evaluated no trajectory",
    );
    // An investigation finished: the sentence must not say that none did.
    expect(el.textContent).toContain(
      "No investigation has evaluated a trajectory yet.",
    );
    expect(el.textContent).not.toContain("has finished yet");
    expect(el.textContent).not.toContain("last evaluation");
  });

  it("leaves out the counts of the loaded rows when the server has more open insights than the page loads", async () => {
    const many = Array.from({ length: 620 }, (_, index) =>
      makeInsight({ insight_id: `ins-${index}`, has_root_cause: true }),
    );
    const { fixture } = setup({ open: many });
    await flushQueries(fixture);
    await flushQueries(fixture);
    const [, openInsights] = tiles(fixture.nativeElement as HTMLElement);

    expect(openInsights?.querySelector(".value")?.textContent?.trim()).toBe(
      "620",
    );
    expect(openInsights?.querySelector(".detail")).toBeNull();
    expect(openInsights?.textContent).not.toMatch(/diagnosed|first seen/);
  });

  it("leaves an insight whose dismissal waits for its undo out of the table and the count", async () => {
    const { fixture } = setup({
      open: [
        makeInsight({ insight_id: "ins-keep" }),
        makeInsight({ insight_id: "ins-gone" }),
      ],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const readRows = () => {
      fixture.detectChanges();
      return [...el.querySelectorAll("aqua-insights-table a.row-link")].map(
        (a) => a.getAttribute("data-insight-id"),
      );
    };
    const readCount = () =>
      tiles(el)[1]?.querySelector(".value")?.textContent?.trim();
    expect(readRows().sort()).toEqual(["ins-gone", "ins-keep"]);
    expect(readCount()).toBe("2");

    // Dismissed on the page of the insight: the Overview does not show it
    // during the five seconds of the undo.
    markInsightPendingDismiss("ins-gone");
    expect(readRows()).toEqual(["ins-keep"]);
    expect(readCount()).toBe("1");

    // Undo brings it back.
    clearInsightPendingDismiss("ins-gone");
    expect(readRows().sort()).toEqual(["ins-gone", "ins-keep"]);
    expect(readCount()).toBe("2");
  });

  it("the period toggle changes the chart and the header, keeps the tiles, writes ?days=, and 90 days draws weeks", async () => {
    const { fixture, router, apiStub } = setup();
    await router.navigateByUrl("/");
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const group = el.querySelector(
      '[role="radiogroup"][aria-label="Period"]',
    ) as HTMLElement;
    const segments = [...group.querySelectorAll('button[role="radio"]')];
    expect(segments.map((b) => b.textContent?.trim())).toEqual([
      "14 days",
      "31 days",
      "90 days",
    ]);
    expect(segments[1]?.getAttribute("aria-checked")).toBe("true");
    // The tile of the evaluated trajectories follows the period.
    const readFixedTiles = (): string =>
      tiles(el)
        .filter((tile) => !tile.textContent?.includes("Evaluated ("))
        .map((tile) => tile.textContent)
        .join("|");
    const tilesBefore = readFixedTiles();
    expect(tiles(el)[2]?.querySelector(".label")?.textContent).toBe(
      "Evaluated (31 days)",
    );

    (segments[0] as HTMLButtonElement).click();
    await flushQueries(fixture);
    expect(router.url).toBe("/?days=14");
    expect(segments[0]?.getAttribute("aria-checked")).toBe("true");
    expect(el.querySelector(".subtitle")?.textContent?.trim()).toBe(
      `${formatDayRange(day(13), day(0))} · UTC days`,
    );
    expect(
      el.querySelectorAll('aqua-rate-line-chart [role="option"]').length,
    ).toBe(14);
    // The tiles compare the same windows whatever the period: no new read.
    expect(readFixedTiles()).toBe(tilesBefore);
    expect(tiles(el)[2]?.querySelector(".label")?.textContent).toBe(
      "Evaluated (14 days)",
    );
    expect(apiStub.getDailyTrends).toHaveBeenCalledTimes(1);

    (segments[1] as HTMLButtonElement).click();
    await flushQueries(fixture);
    expect(router.url).toBe("/");

    (segments[2] as HTMLButtonElement).click();
    await flushQueries(fixture);
    expect(router.url).toBe("/?days=90");
    expect(headings(el)[0]).toBe("Pass rate per week");
    expect(segments.map((b) => b.getAttribute("aria-checked"))).toEqual([
      "false",
      "false",
      "true",
    ]);
    expect(apiStub.getDailyTrends).toHaveBeenLastCalledWith(undefined, {
      days: 90,
      trigger: "ambient",
    });
    // 17 days with a result are three or four neighboring weeks of
    // thirteen: fewer than half, and still a line, so the chart stays a chart.
    const chart = el.querySelector("aqua-rate-line-chart") as HTMLElement;
    expect(chart.querySelector("table")).toBeNull();
    const weeks = chart.querySelectorAll('[role="option"]');
    expect(weeks.length).toBeGreaterThanOrEqual(13);
    expect(weeks.length).toBeLessThanOrEqual(14);
    const rateTrigger = el.querySelector(
      "aqua-section-sheet h2 .aqua-tip-trigger",
    ) as HTMLElement;
    rateTrigger.click();
    fixture.detectChanges();
    const weekCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(weekCard).toContain(
      "Estimated share of all trajectories that pass their evaluation",
    );
    expect(weekCard).toContain("One point One UTC week");
    expect(weekCard).toContain("Starts at");
    rateTrigger.click();
    fixture.detectChanges();

    // A period the page does not offer reads as the default and leaves the URL.
    await router.navigateByUrl("/?days=7");
    await flushQueries(fixture);
    expect(router.url).toBe("/");
    expect(segments[1]?.getAttribute("aria-checked")).toBe("true");
  });

  it("navigates from the ask bar to /c?q=... and offers three prompts from the data", async () => {
    const { fixture, router } = setup();
    await flushQueries(fixture);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);
    const el = fixture.nativeElement as HTMLElement;

    const input = el.querySelector(
      'input[aria-label="Ask AQuA"]',
    ) as HTMLInputElement;
    const sendBtn = el.querySelector(
      'button[aria-label="Send"]',
    ) as HTMLButtonElement;
    expect(input).not.toBeNull();
    expect(sendBtn).not.toBeNull();
    expect(sendBtn.disabled).toBe(true);

    const chips = [...el.querySelectorAll<HTMLButtonElement>(".prompt-chip")];
    // The third prompt names the open insight with the highest impact that
    // has no diagnosis.
    expect(chips.map((chip) => chip.textContent?.trim())).toEqual([
      `Why did the pass rate change in ${formatDayRange(day(2), day(0))}?`,
      "Which insight should I look at first?",
      "Diagnose in chat: Drops the destination when chaining a booking",
    ]);
    // Each prompt has the icon of what it asks about.
    expect(
      chips.map((chip) =>
        chip.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
      ),
    ).toEqual(["schedule", "lightbulb", "chat"]);
    chips[1]?.click();
    expect(navSpy).toHaveBeenCalledWith(["/c"], {
      queryParams: { q: "Which insight should I look at first?" },
    });
    // It opens the chat that diagnoses that insight, as its row does.
    navSpy.mockClear();
    chips[2]?.click();
    expect(navSpy).toHaveBeenCalledWith(["/c"], {
      queryParams: {
        q: insightRcaPrompt(
          "ins-new",
          "Drops the destination when chaining a booking",
        ),
        insight: "ins-new",
      },
    });

    // The prompts stay visible while the reader types.
    input.value = "  Summarize the latest run  ";
    input.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    expect(sendBtn.disabled).toBe(false);
    expect(el.querySelectorAll(".prompt-chip").length).toBe(3);

    sendBtn.click();
    expect(navSpy).toHaveBeenCalledWith(["/c"], {
      queryParams: { q: "Summarize the latest run" },
    });
  });

  it("preserves selected ?agent= across the ask bar and the links of the page", async () => {
    const { fixture, router } = setup({
      inFlight: [
        makeInvestigation({
          investigation_id: "inv-stalled",
          status: "running",
          created_at: new Date(NOW_MS - 3 * 3_600_000).toISOString(),
          finished_at: null,
        }),
      ],
    });
    await router.navigate(["/"], {
      queryParams: { agent: "billing-proj__billing_agent" },
    });
    await flushQueries(fixture);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);
    const el = fixture.nativeElement as HTMLElement;

    const input = el.querySelector(
      'input[aria-label="Ask AQuA"]',
    ) as HTMLInputElement;
    input.value = "Check billing failures";
    input.dispatchEvent(new Event("input"));
    fixture.detectChanges();
    (
      el.querySelector('button[aria-label="Send"]') as HTMLButtonElement
    ).click();
    expect(navSpy).toHaveBeenCalledWith(["/c"], {
      queryParams: {
        agent: "billing-proj__billing_agent",
        q: "Check billing failures",
      },
    });

    const allInsights = [...el.querySelectorAll("a")].find((a) =>
      /All 6 open insights/.test(a.textContent ?? ""),
    );
    expect(allInsights?.getAttribute("href")).toBe(
      "/insights?agent=billing-proj__billing_agent",
    );
    expect(
      el.querySelector("aqua-insights-table a.row-link")?.getAttribute("href"),
    ).toContain("agent=billing-proj__billing_agent");
    // The monitoring tile links to what needs attention.
    const attention = tiles(el)[3]?.querySelector("a.attention-link");
    expect(attention?.textContent?.trim()).toBe("1 stalled");
    expect(attention?.getAttribute("href")).toBe(
      "/investigations?agent=billing-proj__billing_agent&attention=1",
    );
  });

  it("hides the ask bar in viewer mode, skips /api/config and keeps four tiles while the health check answers", async () => {
    const { fixture, apiStub } = setup({}, true);
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('input[aria-label="Ask AQuA"]')).toBeNull();
    expect(el.querySelector("aqua-ask-bar")).toBeNull();
    expect(apiStub.getConfig).not.toHaveBeenCalled();
    expect(tiles(el).length).toBe(4);
    expect(summary(el).textContent).toContain("Watching");
    expect(summary(el).textContent).toContain("80%");
    expect(el.querySelector('a[href^="/config"], a[href^="/c?"]')).toBeNull();
    expect(el.textContent).not.toContain("NaN");
  });

  it("viewer mode without a health answer shows three tiles", async () => {
    const { fixture } = setup(
      { health: new Error("/api/health -> 404") },
      true,
    );
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(
      tiles(el).map((tile) => tile.querySelector(".label")?.textContent),
    ).toEqual([
      `Pass rate (${formatDayRange(day(2), day(0))})`,
      "Open insights",
      "Evaluated (31 days)",
    ]);
    expect(summary(el).textContent).toContain("80%");
    expect(summary(el).textContent).toContain("6");
    expect(el.textContent).not.toContain("Couldn't load the monitoring");
    expect(el.textContent).not.toContain("Watching");
    expect(el.textContent).not.toContain("NaN");
  });

  it("prints the reason of a failing verdict, and what failed since the last successful investigation, without repeating the verdict word", async () => {
    const { fixture } = setup({
      health: {
        ...NORMAL_HEALTH,
        verdict: "failing",
        reason: "BigQuery quota exceeded during scheduled run",
      },
      investigations: [
        makeInvestigation({
          investigation_id: "inv-failed-2",
          status: "failed",
          error: "quota exceeded",
          created_at: new Date(NOW_MS - 1_000_000).toISOString(),
        }),
        makeInvestigation({
          investigation_id: "inv-no-data",
          status: "failed",
          error: "Not found: Table demo.telemetry.sessions",
          created_at: new Date(NOW_MS - 2_000_000).toISOString(),
        }),
        makeInvestigation({
          investigation_id: "inv-manual-failed",
          trigger_type: "manual",
          status: "failed",
          error: "quota exceeded",
          created_at: new Date(NOW_MS - 3_000_000).toISOString(),
        }),
        makeInvestigation({
          investigation_id: "inv-failed-1",
          status: "failed",
          error: "quota exceeded",
          created_at: new Date(NOW_MS - 4_000_000).toISOString(),
        }),
        makeInvestigation({
          investigation_id: "inv-done",
          created_at: new Date(NOW_MS - 5_000_000).toISOString(),
        }),
        makeInvestigation({
          investigation_id: "inv-failed-before",
          status: "failed",
          error: "quota exceeded",
          created_at: new Date(NOW_MS - 6_000_000).toISOString(),
        }),
      ],
    });
    await flushQueries(fixture);
    const monitoring = tiles(fixture.nativeElement as HTMLElement)[3];

    expect(monitoring?.querySelector(".value")?.textContent?.trim()).toBe(
      "Failing",
    );
    expect(
      monitoring?.querySelector('.value-dot[data-tone="error"]'),
    ).not.toBeNull();
    expect(monitoring?.querySelector("aqua-status-display")).toBeNull();
    expect(monitoring?.querySelector(".detail")?.textContent?.trim()).toBe(
      "BigQuery quota exceeded during scheduled run",
    );
    const attention = monitoring?.querySelector("a.attention-link");
    expect(attention?.textContent?.trim()).toBe(
      "2 investigations failed since the last successful one",
    );
    expect(attention?.getAttribute("href")).toBe("/investigations?attention=1");
  });

  it("says that automatic investigations are paused while monitoring is paused, and how many run now otherwise", async () => {
    const paused = setup({
      // The verdict counts whatever its case.
      health: {
        ...NORMAL_HEALTH,
        verdict: " Disabled " as AmbientHealth["verdict"],
      },
    });
    await flushQueries(paused.fixture);
    const pausedTile = tiles(paused.fixture.nativeElement as HTMLElement)[3];
    expect(pausedTile?.querySelector(".value")?.textContent?.trim()).toBe(
      "Paused",
    );
    expect(pausedTile?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Automatic investigations are paused · last evaluation 2h ago",
    );
    // The tile defines its five values in its hover card.
    const pausedTrigger = pausedTile?.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    pausedTrigger.click();
    paused.fixture.detectChanges();
    const monitoringCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    for (const value of [
      "Watching",
      "Overdue",
      "Failing",
      "Paused",
      "Never run",
    ]) {
      expect(monitoringCard).toContain(value);
    }
    expect(monitoringCard).toContain(
      "Scheduled investigations and investigations after a deployment are turned off",
    );
    pausedTrigger.click();
    paused.fixture.detectChanges();
    TestBed.resetTestingModule();

    const running = setup({
      health: {
        ...NORMAL_HEALTH,
        ongoing_investigations: [
          { investigation_id: "inv-live", status: "running" },
        ],
      },
    });
    await flushQueries(running.fixture);
    const runningTile = tiles(running.fixture.nativeElement as HTMLElement)[3];
    expect(runningTile?.querySelector(".detail")?.textContent?.trim()).toBe(
      "1 running now · last evaluation 2h ago, manual",
    );
    running.fixture.destroy();
  });

  it("marks a schedule that has no words as a cron expression on the monitoring tile", async () => {
    const { fixture } = setup({
      health: { ...NORMAL_HEALTH, schedule: "*/7  3 1 * 2" },
    });
    await flushQueries(fixture);
    const tile = tiles(fixture.nativeElement as HTMLElement)[3];
    expect(tile?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Schedule */7 3 1 * 2 (cron) · last evaluation 2h ago, manual",
    );
    fixture.destroy();
    TestBed.resetTestingModule();

    // A schedule of spaces only is no schedule: no empty expression.
    const blank = setup({ health: { ...NORMAL_HEALTH, schedule: "   " } });
    await flushQueries(blank.fixture);
    expect(
      tiles(blank.fixture.nativeElement as HTMLElement)[3]
        ?.querySelector(".detail")
        ?.textContent?.trim(),
    ).toBe("Last evaluation 2h ago, manual");
  });

  it("names no trigger on the monitoring tile for an evaluation the schedule started", async () => {
    const { fixture } = setup({
      health: {
        ...NORMAL_HEALTH,
        last_investigation: {
          ...NORMAL_HEALTH.last_investigation,
          trigger_type: "scheduled",
        } as AmbientHealth["last_investigation"],
      },
    });
    await flushQueries(fixture);
    const tile = tiles(fixture.nativeElement as HTMLElement)[3];
    expect(tile?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Daily at 12:00 PM UTC · last evaluation 2h ago",
    );
  });

  it("a failed read shows Try again in its tile and its block only, and the retry reads that data again", async () => {
    const { fixture, apiStub } = setup({
      health: new Error("AQuA is not serving its API yet. Try again shortly."),
      daily: new Error("500 internal error"),
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    // The strip keeps its four tiles: each tile of a failed read says so.
    const [passRate, openInsights, evaluated, monitoring] = tiles(el);
    expect(passRate?.textContent).toContain("Couldn't load the pass rate");
    expect(evaluated?.textContent).toContain(
      "Couldn't load the evaluated trajectories",
    );
    expect(monitoring?.textContent).toContain(
      "Couldn't load the monitoring status",
    );
    expect(openInsights?.querySelector(".value")?.textContent?.trim()).toBe(
      "6",
    );
    expect(openInsights?.querySelector("button.retry")).toBeNull();

    // The chart block says so too; the table of insights is untouched.
    expect(el.querySelector("aqua-error-state")?.textContent).toContain(
      "Couldn't load the pass rate",
    );
    expect(el.querySelectorAll("aqua-insights-table tbody tr").length).toBe(5);

    const healthCalls = apiStub.getHealth.mock.calls.length;
    const dailyCalls = apiStub.getDailyTrends.mock.calls.length;
    const retry = monitoring?.querySelector("button") as HTMLButtonElement;
    expect(retry.textContent?.trim()).toBe("Try again");
    retry.click();
    await flushQueries(fixture);
    expect(apiStub.getHealth.mock.calls.length).toBeGreaterThan(healthCalls);
    // A targeted retry reads the health check only.
    expect(apiStub.getDailyTrends.mock.calls.length).toBe(dailyCalls);
  });

  it("places observed agent deployments on Pass rate per day with exact UTC time and table column", async () => {
    const deployDay = day(3);
    const { fixture } = setup({
      deployments: [{ deployed_at: `${deployDay}T17:12:00Z`, revision: "14" }],
    });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const chart = el.querySelector("aqua-rate-line-chart") as HTMLElement;

    expect(chart.querySelector(".deploy-top-lane")).not.toBeNull();
    expect(chart.textContent).toContain("Agent deployed");
    const deployedOption = [...chart.querySelectorAll('[role="option"]')].find(
      (opt) =>
        opt
          .getAttribute("aria-label")
          ?.includes("Deployed revision 14 at 5:12 PM UTC"),
    );
    expect(deployedOption).not.toBeUndefined();

    // Switching to table view adds a Deployments column with exact UTC time.
    const toggle = chart.querySelector(
      'button[aria-label="View as table: Pass rate per day"]',
    ) as HTMLButtonElement;
    toggle.click();
    fixture.detectChanges();
    const headers = [...chart.querySelectorAll("table th")].map((h) =>
      h.textContent?.trim(),
    );
    expect(headers).toEqual([
      "Day",
      "Pass rate",
      "Evaluated",
      "All trajectories",
      "Deployments",
    ]);
    expect(chart.querySelector("table")?.textContent).toContain(
      "revision 14 (5:12 PM UTC)",
    );
  });

  it("degrades the insights tile and the table when the insights cannot be read", async () => {
    const { fixture } = setup({ open: new Error("503 insights failed") });
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const [passRate, openInsights] = tiles(el);
    expect(passRate?.querySelector(".value")?.textContent?.trim()).toBe("80%");
    expect(openInsights?.textContent).toContain("Couldn't load the insights");
    expect(openInsights?.querySelector("button")?.textContent?.trim()).toBe(
      "Try again",
    );
    expect(el.querySelector("aqua-rate-line-chart")).not.toBeNull();
    expect(el.querySelector("aqua-insights-table")).toBeNull();
    expect(el.textContent).not.toContain("NaN");
  });

  it("wires What is failing now row actions identically to Insights (chat, prefetch, undoable dismiss, and viewer mode)", async () => {
    const { fixture, apiStub } = setup();
    await flushQueries(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const rowIds = () =>
      [...el.querySelectorAll("aqua-insights-table a.row-link")].map((link) =>
        link.getAttribute("data-insight-id"),
      );
    expect(rowIds()).toEqual([
      "ins-new",
      "ins-old-0",
      "ins-old-1",
      "ins-old-2",
      "ins-old-3",
    ]);

    // Hovering a row prefetches its insight detail.
    const firstLink = el.querySelector(
      'aqua-insights-table a.row-link[data-insight-id="ins-new"]',
    ) as HTMLAnchorElement;
    firstLink.dispatchEvent(new MouseEvent("mouseenter"));
    expect(apiStub.getInsight).toHaveBeenCalledWith(undefined, "ins-new", {
      dailyDays: 31,
      dailyTrigger: "ambient",
    });

    // Clicking the inline Chat action navigates to /c with the insight diagnosis prompt.
    const chatBtn = el.querySelector(
      'button[aria-label="Diagnose in chat: Drops the destination when chaining a booking"]',
    ) as HTMLButtonElement;
    expect(chatBtn).not.toBeNull();
    chatBtn.click();
    expect(navSpy).toHaveBeenCalledWith(["/c"], {
      queryParams: expect.objectContaining({
        insight: "ins-new",
        q: expect.stringContaining("ins-new"),
      }),
    });

    // Clicking Dismiss optimistically hides the row, promotes the 6th insight,
    // and decrements the Open insights tile and "All N open insights" link.
    const dismissBtn = () =>
      el.querySelector(
        'button[aria-label="Dismiss insight: Drops the destination when chaining a booking"]',
      ) as HTMLButtonElement | null;
    dismissBtn()?.click();
    await flushQueries(fixture);
    expect(rowIds()).toEqual([
      "ins-old-0",
      "ins-old-1",
      "ins-old-2",
      "ins-old-3",
      "ins-old-4",
    ]);
    expect(tiles(el)[1]?.querySelector(".value")?.textContent?.trim()).toBe(
      "5",
    );
    expect(el.textContent).toContain("All 5 open insights");
    expect(apiStub.dismissInsight).not.toHaveBeenCalled();

    // Clicking Undo restores the dismissed row and original counts with no API call.
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);
    const snackBar = await rootLoader.getHarness(MatSnackBarHarness);
    await snackBar.dismissWithAction();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(rowIds()).toEqual([
        "ins-new",
        "ins-old-0",
        "ins-old-1",
        "ins-old-2",
        "ins-old-3",
      ]);
    });
    // `vi.waitFor` moves a replaced date on every poll: pin it again.
    vi.setSystemTime(new Date(NOW_MS));
    expect(tiles(el)[1]?.querySelector(".value")?.textContent?.trim()).toBe(
      "6",
    );
    expect(apiStub.dismissInsight).not.toHaveBeenCalled();

    // Letting the Undo snackbar expire commits the dismissal API call.
    dismissBtn()?.click();
    await flushQueries(fixture);
    TestBed.inject(MatSnackBar).dismiss();
    await vi.waitFor(() => {
      expect(apiStub.dismissInsight).toHaveBeenCalledWith(undefined, "ins-new");
    });
    vi.setSystemTime(new Date(NOW_MS));

    // Viewer mode omits the row actions column on Overview just as on Insights.
    TestBed.resetTestingModule();
    const viewer = setup({}, true);
    await flushQueries(viewer.fixture);
    const viewerEl = viewer.fixture.nativeElement as HTMLElement;
    expect(
      viewerEl.querySelector('button[aria-label^="Diagnose in chat:"]'),
    ).toBeNull();
    expect(
      viewerEl.querySelector('button[aria-label^="Dismiss insight:"]'),
    ).toBeNull();
    expect(
      viewerEl.querySelector('button[aria-label^="More actions:"]'),
    ).toBeNull();
  });
});
