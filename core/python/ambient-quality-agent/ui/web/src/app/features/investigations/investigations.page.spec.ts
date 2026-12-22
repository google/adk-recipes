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

import { BreakpointObserver } from "@angular/cdk/layout";
import { TestbedHarnessEnvironment } from "@angular/cdk/testing/testbed";
import { TestBed } from "@angular/core/testing";
import { MatButtonHarness } from "@angular/material/button/testing";
import { MatButtonToggleGroupHarness } from "@angular/material/button-toggle/testing";
import {
  MatChipHarness,
  MatChipOptionHarness,
} from "@angular/material/chips/testing";
import { MatDialogHarness } from "@angular/material/dialog/testing";
import { MatExpansionPanelHarness } from "@angular/material/expansion/testing";
import type { PageEvent } from "@angular/material/paginator";
import { MatPaginatorHarness } from "@angular/material/paginator/testing";
import { MatSnackBar } from "@angular/material/snack-bar";
import { By } from "@angular/platform-browser";
import {
  ActivatedRoute,
  convertToParamMap,
  provideRouter,
  Router,
} from "@angular/router";
import { BehaviorSubject, map, of } from "rxjs";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  AquaHttpService,
  type InvestigationsPageOptions,
} from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import {
  buildInFlightKey,
  buildInvestigationInsightsKey,
  buildInvestigationsPageKey,
  buildMetricTrendKey,
} from "../../data/query-keys";
import {
  DatatipDirective,
  type DatatipModel,
} from "../../design/datatip.directive";
import { counters } from "../../lib/__fixtures__/counters";
import { buildInvestigation as buildInvestigationItem } from "../../lib/__fixtures__/investigations";
import {
  type AmbientHealth,
  buildAgentScope,
  buildCounterQueryKey,
  type Day,
  HttpError,
  type InsightView,
  type Investigation,
  type InvestigationCounters,
  type InvestigationListItem,
  type InvestigationsPage,
  type Stats,
} from "../../lib/aqua-types";
import { formatUtcDay } from "../../lib/formatters";
import { renderScheduledText } from "../../lib/investigation-summary";
import { provideAquaIcons } from "../../shared/icon-registry";
import {
  InvestigationDetailComponent,
  linkNarrativeTrajectories,
} from "./investigation-detail.component";
import { InvestigationInsightsSectionComponent } from "./investigation-insights-section.component";
import { InvestigationsPageComponent } from "./investigations.page";

const MOCK_STATS: Stats = {
  investigations: 3,
  trajectories_scanned: 120,
  trajectories_ingested: 60,
  trajectories_ingested_partial: 4,
  trajectories_ingested_failed: 2,
  trajectories_evaluated: 64,
  trajectories_eval_passed: 54,
  trajectories_eval_failed: 8,
  trajectories_eval_errored: 2,
  insights_created: 2,
  insights_recurring: 1,
};

const TODAY_DAY = new Date().toISOString().slice(0, 10);

const MOCK_DAYS: Day[] = [
  {
    day: TODAY_DAY,
    trajectories_evaluated: 40,
    trajectories_eval_passed: 34,
    trajectories_eval_failed: 5,
    trajectories_eval_errored: 1,
    investigations: 2,
    investigations_done: 2,
    investigations_failed: 0,
  },
];

const MOCK_HEALTH: AmbientHealth = {
  verdict: "watching",
  reason: "",
  schedule: "0 12 * * *",
  max_age_hours: 24,
  last_scheduled_finish: null,
  last_investigation: null,
  open_findings: 0,
  worst_finding: null,
};

const DAILY_KEY = buildCounterQueryKey(undefined, "daily", { days: 14 });
const COVERAGE_KEY = buildCounterQueryKey(undefined, "stats", {
  days: 14,
  trigger: "ambient",
});

function buildPage(
  investigations: InvestigationListItem[],
  total: number | null = investigations.length,
): InvestigationsPage {
  return { investigations, total, next_page_token: null };
}

/** Seeds every read of the list view, so a test fetches nothing. */
function seedListView(
  cache: QueryCache,
  seed: {
    newest?: InvestigationListItem[];
    inFlight?: InvestigationListItem[];
    page?: InvestigationsPage;
    days?: Day[];
    stats?: Stats;
    health?: AmbientHealth;
  } = {},
): void {
  const scope = buildAgentScope(undefined);
  const newest = seed.newest ?? MOCK_INVESTIGATIONS;
  cache.setData([...scope, "investigations"], newest);
  cache.setData(buildInFlightKey(scope), buildPage(seed.inFlight ?? []));
  cache.setData(
    buildInvestigationsPageKey(scope),
    seed.page ?? buildPage(newest),
  );
  cache.setData(DAILY_KEY, seed.days ?? MOCK_DAYS);
  cache.setData(COVERAGE_KEY, seed.stats ?? MOCK_STATS);
  cache.setData([...scope, "health"], seed.health ?? MOCK_HEALTH);
}

function buildInvestigation(
  id: string,
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return buildInvestigationItem({ investigation_id: id, ...overrides });
}

/** The UTC day `offset` days before today, as `YYYY-MM-DD`. */
function resolveDayBefore(offset: number): string {
  return new Date(Date.now() - offset * 86_400_000).toISOString().slice(0, 10);
}

/** The rows of the attention list: title, supporting line and button. */
function readAttentionRows(el: HTMLElement): string[] {
  return [...el.querySelectorAll(".aqua-notice-row")].map((item) =>
    [...item.querySelectorAll(".aqua-notice-title, .attention-detail, button")]
      .map((part) => (part.textContent ?? "").replace(/\s+/g, " ").trim())
      .join(" | "),
  );
}

const MOCK_INVESTIGATIONS: InvestigationListItem[] = [
  {
    investigation_id: "inv-fail-001",
    observed_agent_key: "checkout-agent",
    trigger_type: "scheduled",
    created_at: "2026-12-04T12:00:00Z",
    finished_at: "2026-12-04T12:02:00Z",
    status: "done",
    window_start: "2026-12-04T06:00:00Z",
    window_end: "2026-12-04T12:00:00Z",
    elapsed_seconds: 120,
    metrics_passed: 20,
    metrics_failed: 4,
    metrics_errored: 0,
    counters: counters({
      trajectories_scanned: 80,
      trajectories_ingested: 40,
      trajectories_evaluated: 40,
      trajectories_eval_passed: 30,
      trajectories_eval_failed: 10,
      rubrics_generated: 40,
      findings_generated: 5,
      clusters_created: 1,
      clusters_verified: 1,
      insights_created: 1,
    }),
    error: null,
  },
  {
    investigation_id: "inv-clean-002",
    observed_agent_key: "checkout-agent",
    trigger_type: "scheduled",
    created_at: "2026-12-04T06:00:00Z",
    finished_at: "2026-12-04T06:01:00Z",
    status: "done",
    window_start: "2026-12-04T00:00:00Z",
    window_end: "2026-12-04T06:00:00Z",
    elapsed_seconds: 60,
    metrics_passed: 30,
    metrics_failed: 0,
    metrics_errored: 0,
    counters: counters({
      trajectories_scanned: 40,
      trajectories_ingested: 20,
      trajectories_evaluated: 20,
      trajectories_eval_passed: 20,
      rubrics_generated: 20,
    }),
    error: null,
  },
];

const MOCK_INSIGHT: InsightView = {
  insight_id: "ins-1",
  label: "calls file_expense with invalid category",
  refined_label: undefined,
  diagnosis: "",
  status: "RECURRING",
  impact: 1200,
  occurrence_count: 14,
  trajectory_count: 1050,
  estimated_share: 0.024,
  has_root_cause: false,
  root_cause_context_ids: [],
  observed_agent_key: "checkout-agent",
  agent_id: "expense_subagent",
  last_investigation_at: "2026-12-04T12:02:00Z",
  first_seen_at: "2026-11-20T12:00:00Z",
  first_investigation_id: "inv-older-000",
  in_investigation: {
    occurrence_count: 14,
    trajectory_count: 9,
    finding_count: 14,
    estimated_trajectory_count: 2,
  },
};

/** The insights investigation `inv-fail-001` saw, as the loader stores them. */
const MOCK_INVESTIGATION_INSIGHTS: { insights: InsightView[] } = {
  insights: [
    MOCK_INSIGHT,
    {
      ...MOCK_INSIGHT,
      insight_id: "ins-2",
      label: "books the same hotel twice",
      status: "NEW",
      agent_id: undefined,
      estimated_share: 0.008,
      first_seen_at: "2026-12-04T12:00:00Z",
      first_investigation_id: "inv-fail-001",
      in_investigation: {
        occurrence_count: 5,
        trajectory_count: 3,
        finding_count: 5,
        estimated_trajectory_count: 1,
      },
    },
  ],
};

const MOCK_DETAIL: Investigation = {
  investigation_id: "inv-fail-001",
  status: "done",
  observed_agent_key: "checkout-agent",
  trigger_type: "scheduled",
  created_at: "2026-12-04T12:00:00Z",
  finished_at: "2026-12-04T12:05:36Z",
  window_start: "2026-12-04T06:00:00Z",
  window_end: "2026-12-04T12:00:00Z",
  elapsed_seconds: 336,
  budget_per_metric: 50,
  metrics_passed: 20,
  metrics_failed: 4,
  metrics_errored: 0,
  // 30 of the 40 sampled trajectories passed; for all 80 the estimate is 64.
  counters: {
    ...(MOCK_INVESTIGATIONS[0]?.counters as InvestigationCounters),
    estimated_trajectories_eval_passed: 64,
    estimated_trajectories_eval_failed: 16,
    insights_created: 1,
    insights_recurring: 1,
  },
  summary: {
    metrics_by_name: {
      checkout_contrast: { passed: 18, failed: 2, errored: 0 },
    },
    metrics_detail: {
      checkout_contrast: {
        kind: "local",
        expected: "trajectory",
        threshold: 0.8,
      },
    },
    multi_turn_metrics: ["task_success"],
    single_turn_metrics: ["tool_use_quality"],
  },
  events: [
    {
      investigation_id: "inv-fail-001",
      created_at: "2026-12-04T12:00:10Z",
      source: "ingest",
      text: "**Ingestion** Loaded 40 trajectories; cases: case-9408a5, case-fafa4b.",
    },
    {
      investigation_id: "inv-fail-001",
      created_at: "2026-12-04T12:01:00Z",
      source: "analyze",
      text: "**Analysis** Ran check.\n```python\nprint('case-ignored-in-code')\n```",
    },
  ],
};

/** Seeds the page of one investigation, so a test fetches nothing. */
function seedDetail(
  cache: QueryCache,
  investigation: Investigation,
  insights: { insights: InsightView[] } = { insights: [] },
): void {
  const scope = buildAgentScope(undefined);
  const id = investigation.investigation_id;
  cache.setData([...scope, "investigation", id], { investigation });
  cache.setData(buildInvestigationInsightsKey(scope, id), insights);
}

/** The text of an element as a reader sees it: its pieces of text in
 *  order, one space apart, whatever elements hold them. */
function readText(el: Element | null | undefined): string {
  if (!el) return "";
  const pieces: string[] = [];
  const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    const piece = (node.textContent ?? "").replace(/\s+/g, " ").trim();
    if (piece) pieces.push(piece);
  }
  return pieces.join(" ");
}

function createApiStub() {
  return {
    getStats: vi.fn().mockResolvedValue(MOCK_STATS),
    getDaily: vi.fn().mockResolvedValue(MOCK_DAYS),
    getInvestigations: vi.fn().mockResolvedValue(MOCK_INVESTIGATIONS),
    getInvestigationsPage: vi
      .fn()
      .mockResolvedValue(buildPage(MOCK_INVESTIGATIONS)),
    getHealth: vi.fn().mockResolvedValue(MOCK_HEALTH),
    getInvestigation: vi.fn().mockResolvedValue({ investigation: MOCK_DETAIL }),
    getUnseenInsights: vi.fn().mockResolvedValue({}),
    getInvestigationTrajectories: vi.fn().mockResolvedValue({
      investigation_trajectories: [],
      total: 0,
      next_page_token: null,
    }),
    getInsights: vi
      .fn()
      .mockResolvedValue({ ...MOCK_INVESTIGATION_INSIGHTS, total: 2 }),
    getConfig: vi.fn().mockResolvedValue({ config: {} }),
    cancelInvestigation: vi.fn().mockResolvedValue({
      ...MOCK_DETAIL,
      status: "cancelled",
    }),
  };
}

describe("InvestigationsPageComponent", () => {
  beforeEach(() => {
    window.localStorage.clear();
    for (const m of document.querySelectorAll('meta[name="aqua-viewer"]')) {
      m.remove();
    }
  });

  afterEach(() => {
    TestBed.inject(MatSnackBar).dismiss();
    vi.useRealTimers();
  });

  /** Sets the date of the page to the day after the fixtures, for a test
   *  whose text depends on the 14 days that the page shows. Only the date
   *  is replaced: timers run as they do. */
  function freezeDate(): void {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-05T12:00:00Z"));
  }

  it("links case-* and non-case trajectory IDs in narrative prose while leaving fenced code untouched", () => {
    const out = linkNarrativeTrajectories(
      "Investigated cases: case-9408a5, session-991a, custom_77; also run-42 and trace_id: trc_88a.\n```py\nx = 'case-not-linked'\n```",
      "inv-1",
    );
    expect(out).toContain(
      "[case-9408a5](/investigations/inv-1/trajectories/case-9408a5)",
    );
    expect(out).toContain(
      "[session-991a](/investigations/inv-1/trajectories/session-991a)",
    );
    // A token without a known prefix after linked ones stays text.
    expect(out).toContain(", custom_77;");
    expect(out).toContain(
      "[run-42](/investigations/inv-1/trajectories/run-42)",
    );
    expect(out).toContain(
      "[trc_88a](/investigations/inv-1/trajectories/trc_88a)",
    );
    expect(out).toContain("x = 'case-not-linked'");
    expect(out).not.toContain("[case-not-linked]");
  });

  it("leaves a word of prose that has the prefix of a trajectory ID and no digit", () => {
    const prose =
      "The match is case-sensitive at run-time, a session-level setting.";
    expect(linkNarrativeTrajectories(prose, "inv-1")).toBe(prose);
    // A long run of spaces before the colon is read once.
    const spaces = `cases${" ".repeat(20_000)}x`;
    expect(linkNarrativeTrajectories(spaces, "inv-1")).toBe(spaces);
  });

  it("renders the attention list, investigations per day, coverage and the window table", async () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });

    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, {
      inFlight: [
        buildInvestigation("stalled-0001", {
          status: "running",
          created_at: "2026-11-01T08:00:00Z",
          finished_at: null,
          elapsed_seconds: null,
        }),
      ],
    });

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("h1")?.textContent?.trim()).toBe("Investigations");
    // The header says the scope once: the period, the schedule, how far the
    // trajectories were read, and the time zone of every clock time.
    const subtitle = el.querySelector("aqua-page-frame .subtitle")?.textContent;
    expect(subtitle).toContain(" · scheduled daily at 12:00 PM UTC · ");
    expect(subtitle).toContain("trajectories read up to Dec 4, 12:00 PM");
    expect(subtitle?.trim().endsWith("times in UTC")).toBe(true);
    // The page's main action is in its header, before Refresh.
    expect(
      el.querySelector(
        'aqua-page-frame .actions aqua-run-investigation-button.page-action [aria-label="Run investigation"]',
      ),
    ).not.toBeNull();

    // Top to bottom: what needs attention, the two diagrams, the table.
    const attention = el.querySelector('[aria-label="Needs attention"]');
    const h2s = [...el.querySelectorAll("h2")];
    expect(h2s.map((h) => h.textContent?.trim())).toEqual([
      "Investigations per day",
      "Pipeline",
    ]);
    const tableEl = el.querySelector("table");
    const inOrder = (
      first: Element | null | undefined,
      second: Element | null,
    ) =>
      Boolean(
        first &&
          second &&
          first.compareDocumentPosition(second) &
            Node.DOCUMENT_POSITION_FOLLOWING,
      );
    expect(inOrder(attention, h2s[0] ?? null)).toBe(true);
    expect(inOrder(h2s[0], h2s[1] ?? null)).toBe(true);
    expect(inOrder(h2s[1], tableEl)).toBe(true);
    expect(el.querySelector("aqua-bars-per-day-chart")).not.toBeNull();
    expect(el.querySelector("aqua-pipeline-funnel")).not.toBeNull();
    expect(el.querySelector("aqua-pipeline-chart")).toBeNull();
    expect(el.querySelector("aqua-daily-bar-chart")).toBeNull();
    expect(el.textContent).not.toMatch(/Totals/i);

    // Pipeline separates All trajectories -> Sampled (by how they came in)
    // -> Evaluated (passed/failed, and lost) -> Insights (new/recurring).
    const coverageSheetEl = h2s[1]?.closest("aqua-section-sheet");
    expect(coverageSheetEl?.querySelector(".subtitle")).toBeNull();
    const coverageTrigger = coverageSheetEl?.querySelector(
      "h2 .aqua-tip-trigger",
    ) as HTMLElement;
    coverageTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain(
      "The trajectories of the automatic investigations (scheduled and after deployment) by stage",
    );
    coverageTrigger.click();
    fixture.detectChanges();
    // The pipeline counts trajectories as every page does: 62 of 120 got
    // a verdict; of the 66 sampled, 2 evaluation errors and 2 failed
    // ingestions are lost, and the share of the loss names its base.
    const pipeline = el.querySelector("aqua-pipeline-funnel") as HTMLElement;
    expect(readText(pipeline.querySelector(".aqua-chart-readout"))).toBe(
      "Evaluated 52% of 120 trajectories · lost 6.1% of the sample",
    );
    expect([...pipeline.querySelectorAll(".stage-head")].map(readText)).toEqual(
      [
        "All trajectories 120",
        "Sampled 55% of all trajectories 66",
        "Evaluated 52% of all trajectories 62",
        // The insights first seen in the period, not the occurrences.
        "New insights 2",
      ],
    );
    expect(
      [...pipeline.querySelectorAll(".aqua-chart-legend")].map(readText),
    ).toEqual([
      "Completely ingested 60 Partially ingested 4 Ingestion failed 2",
      "Passed 54 Failed 8 Lost 4 Evaluation errors 2",
      "Recurring occurrences 1",
    ]);

    expect(
      [...el.querySelectorAll("thead th")].map((th) =>
        th.textContent?.replace(/\s+/g, " ").trim(),
      ),
    ).toEqual([
      "Window",
      "Status",
      "Trigger",
      "Evaluated",
      "Pass rate",
      "Insights",
    ]);
    expect(el.querySelectorAll("tbody tr").length).toBe(2);
    expect(el.textContent).toContain("Dec 4, 6 AM – 12 PM");
    expect(el.textContent).toContain("inv-fail");
    expect(el.textContent).not.toContain("NaN");
    // Two rows need no paginator.
    expect(el.querySelector("mat-paginator")).toBeNull();

    // The trigger switch and the two filter chips are URL state.
    const triggerGroup = await loader.getHarness(
      MatButtonToggleGroupHarness.with({ selector: '[aria-label="Trigger"]' }),
    );
    const triggerLabels = await Promise.all(
      (await triggerGroup.getToggles()).map((t) => t.getText()),
    );
    // The four kinds of the product, each with a choice of its own: the
    // page filters the rows itself, by the kind the Trigger column prints.
    expect(triggerLabels).toEqual([
      "All",
      "Scheduled",
      "After deployment",
      "Manual",
      "Custom",
    ]);
    // The filters are the chips of the Insights toolbar: no checkbox.
    expect(el.querySelector("mat-checkbox")).toBeNull();

    // One filter chip: an investigation with a failed trajectory is
    // nearly every investigation, so that is no filter.
    expect([...el.querySelectorAll("mat-chip-option")].map(readText)).toEqual([
      "Failed or stalled",
    ]);

    const needsAttentionChip = await loader.getHarness(
      MatChipOptionHarness.with({ text: "Failed or stalled" }),
    );
    await needsAttentionChip.select();
    expect(navSpy).toHaveBeenCalledWith(
      [],
      expect.objectContaining({
        queryParams: {
          day: null,
          trigger: null,
          attention: "1",
          page: null,
        },
        replaceUrl: true,
        scroll: "manual",
      }),
    );
    // The filter reads the failed investigations, paged.
    await vi.waitFor(() => {
      expect(api.getInvestigationsPage).toHaveBeenCalledWith(undefined, {
        page: 1,
        pageSize: 25,
        status: ["failed"],
      });
    });

    // A paused schedule is said in place of the schedule; without an answer
    // from the health check, and without a finished investigation, the two
    // parts are left out.
    const scope = buildAgentScope(undefined);
    const readSubtitle = () => {
      fixture.detectChanges();
      return readText(el.querySelector("aqua-page-frame .subtitle"));
    };
    cache.setData([...scope, "health"], {
      ...MOCK_HEALTH,
      verdict: "disabled",
    });
    expect(readSubtitle()).toContain(" · schedule paused · trajectories read");
    // A schedule on one weekday and one every 15 minutes read as words; an
    // expression without words is shown as the cron expression it is.
    const setSchedule = (schedule: string) =>
      cache.setData([...scope, "health"], { ...MOCK_HEALTH, schedule });
    setSchedule("0 12 * * 1");
    expect(readSubtitle()).toContain(
      " · scheduled weekly on Monday at 12:00 PM UTC · ",
    );
    setSchedule("*/15 * * * *");
    expect(readSubtitle()).toContain(" · scheduled every 15 minutes · ");
    setSchedule("0  12 */3 * *");
    expect(readSubtitle()).toContain(" · schedule 0 12 */3 * * (cron) · ");
    expect(readSubtitle()).not.toContain("scheduled");
    // A schedule of spaces only is no schedule: no empty expression.
    setSchedule("   ");
    expect(readSubtitle()).not.toContain("schedule");
    expect(readSubtitle()).not.toContain("(cron)");
    cache.setData([...scope, "health"], { ...MOCK_HEALTH, schedule: null });
    cache.setData([...scope, "investigations"], []);
    expect(readSubtitle()).toMatch(
      /^[A-Z][a-z]{2} \d+ ?– ?(?:[A-Z][a-z]{2} )?\d+ · times in UTC$/,
    );
  });

  it("puts the stalled investigations before the failed ones under Failed or stalled, on the first page and for the chosen day", () => {
    const api = createApiStub();
    const queryParamMap$ = new BehaviorSubject(
      convertToParamMap({ attention: "1" }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: of({}),
          },
        },
      ],
    });
    const stalled = (id: string, windowEnd: string) =>
      buildInvestigation(id, {
        status: "running",
        created_at: "2026-11-01T08:00:00Z",
        finished_at: null,
        elapsed_seconds: null,
        window_end: windowEnd,
      });
    const failed = buildInvestigation("failed-0001", {
      status: "failed",
      error: "quota exceeded",
    });
    // "No data" is a failure of the read, listed with its own status.
    const noData = buildInvestigation("nodata-0001", {
      status: "failed",
      created_at: "2026-12-04T06:00:00Z",
      error: "Not found: Table demo.sessions",
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, {
      inFlight: [
        stalled("stalled-dec4", "2026-12-04T12:00:00Z"),
        stalled("stalled-dec3", "2026-12-03T12:00:00Z"),
      ],
    });
    const scope = buildAgentScope(undefined);
    const failedKey = (options: { page?: number; day?: string }) =>
      buildInvestigationsPageKey(scope, { ...options, status: ["failed"] });
    cache.setData(failedKey({}), buildPage([failed, noData], 40));
    cache.setData(failedKey({ page: 2 }), buildPage([noData], 40));
    cache.setData(failedKey({ day: "2026-12-03" }), buildPage([], 0));

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const readRows = () => {
      fixture.detectChanges();
      return [...el.querySelectorAll("tbody tr")].map((row) => [
        row.querySelector("a.row-link")?.getAttribute("data-investigation-id"),
        readText(row.querySelector("td.mat-column-status")),
      ]);
    };

    expect(readRows()).toEqual([
      ["stalled-dec4", "Stalled"],
      ["stalled-dec3", "Stalled"],
      ["failed-0001", "Failed"],
      ["nodata-0001", "No data"],
    ]);
    // The paginator counts the failed ones.
    expect(readText(el.querySelector(".mat-mdc-paginator-range-label"))).toBe(
      "1 – 25 of 40",
    );

    // Later pages hold failed investigations alone.
    queryParamMap$.next(convertToParamMap({ attention: "1", page: "2" }));
    expect(readRows()).toEqual([["nodata-0001", "No data"]]);

    // With a day, only the stalled one whose window ended on it.
    queryParamMap$.next(
      convertToParamMap({ attention: "1", day: "2026-12-03" }),
    );
    expect(readRows()).toEqual([["stalled-dec3", "Stalled"]]);

    // Nothing stalled and nothing failed on that day: one sentence and a
    // way out of the filters.
    cache.setData(buildInFlightKey(scope), buildPage([]));
    fixture.detectChanges();
    expect(el.querySelector("aqua-investigation-rows-table")).toBeNull();
    expect(readText(el.querySelector("aqua-empty-state"))).toBe(
      "No failed or stalled investigation. Clear filters",
    );
    // The way out of an empty state is a tonal button on every page.
    expect(
      el.querySelector("aqua-empty-state button")?.getAttribute("matButton"),
    ).toBe("tonal");
  });

  it("says in one sentence that there is no investigation yet, and keeps the centered part for a filter without a match", () => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: createApiStub() },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { newest: [], days: [] });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    // A block without content: one muted sentence at the start of the sheet,
    // without an icon, a bold heading or a button.
    const sheets = [...el.querySelectorAll("aqua-section-sheet")];
    const tableSheet = sheets.at(-1) as HTMLElement;
    expect(readText(tableSheet.querySelector("p.aqua-empty-line"))).toBe(
      "No investigations yet. Run an investigation to evaluate recent trajectories.",
    );
    expect(el.querySelector("aqua-empty-state")).toBeNull();
    expect(tableSheet.querySelector("button, mat-icon")).toBeNull();
    // The chart without a day says so the same way.
    expect(
      readText(el.querySelector("aqua-bars-per-day-chart p.aqua-empty-line")),
    ).toBe("No investigations in the last 14 days.");

    // A filter without a match is the centered part with its way out.
    cache.setData(
      buildInvestigationsPageKey(buildAgentScope(undefined), {
        status: ["failed"],
      }),
      buildPage([]),
    );
    fixture.componentInstance.attentionOnly.set(true);
    fixture.detectChanges();
    expect(tableSheet.querySelector("p.aqua-empty-line")).toBeNull();
    expect(readText(tableSheet.querySelector("aqua-empty-state"))).toBe(
      "No failed or stalled investigation. Clear filters",
    );
  });

  it("strips removed query params and moves focus to the Show filter after clearing the day chip", async () => {
    const api = createApiStub();
    const queryParamMap$ = new BehaviorSubject(
      convertToParamMap({
        day: "2026-11-01",
        trigger: "manual",
        failures: "only",
        attention: "yes",
        page: "1",
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: of({}),
          },
        },
      ],
    });

    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache);
    cache.setData(
      buildInvestigationsPageKey(buildAgentScope(undefined), {
        day: "2026-11-01",
      }),
      buildPage(MOCK_INVESTIGATIONS),
    );

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    // Invalid values leave the URL; valid day and trigger stay.
    expect(navSpy).toHaveBeenCalledWith(
      [],
      expect.objectContaining({
        queryParams: {
          day: "2026-11-01",
          trigger: "manual",
          attention: null,
          page: null,
        },
        replaceUrl: true,
      }),
    );
    expect(fixture.componentInstance.triggerFilter()).toBe("manual");
    expect(fixture.componentInstance.attentionOnly()).toBe(false);
    expect(fixture.componentInstance.pageNumber()).toBe(1);

    // A page number that is no whole number above 1 is stripped too.
    for (const page of ["0", "two", "2.5", "-3"]) {
      navSpy.mockClear();
      queryParamMap$.next(convertToParamMap({ page }));
      expect(fixture.componentInstance.pageNumber()).toBe(1);
      expect(navSpy).toHaveBeenCalledTimes(1);
    }
    navSpy.mockClear();
    queryParamMap$.next(
      convertToParamMap({
        day: "2026-11-01",
        trigger: "scheduled",
        attention: "1",
        page: "3",
      }),
    );
    expect(navSpy).not.toHaveBeenCalled();
    expect(fixture.componentInstance.triggerFilter()).toBe("scheduled");
    expect(fixture.componentInstance.attentionOnly()).toBe(true);
    expect(fixture.componentInstance.pageNumber()).toBe(3);
    queryParamMap$.next(convertToParamMap({ day: "2026-11-01" }));
    fixture.detectChanges();

    const chip = await loader.getHarness(
      MatChipHarness.with({ text: /^Day Nov 1/ }),
    );
    await chip.remove();
    await Promise.resolve();
    fixture.detectChanges();

    expect(fixture.componentInstance.dayFilter()).toBeUndefined();
    const checked = (fixture.nativeElement as HTMLElement).querySelector(
      '[aria-label="Trigger"] [aria-checked="true"]',
    );
    expect(checked?.textContent?.trim()).toBe("All");
    expect(document.activeElement).toBe(checked);
  });

  it("does not duplicate a live running investigation into the settled table when nothing has settled and names progress bars", () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });

    const live = buildInvestigation("live-only-1", {
      trigger_type: "manual",
      created_at: new Date().toISOString(),
      finished_at: null,
      status: "running",
      elapsed_seconds: null,
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    // The strip is drawn from the read of investigations in flight.
    seedListView(cache, { newest: [live], inFlight: [live] });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(
      el.querySelector('[aria-label="Investigations in progress"]')
        ?.textContent,
    ).toContain("live-onl");
    const bar = el.querySelector("mat-progress-bar");
    expect(bar?.getAttribute("aria-label")).toContain("live-onl");
    // No duplicate settled table row when every investigation is live.
    expect(el.querySelector("aqua-investigation-rows-table table")).toBeNull();
    // An investigation that shows signs of life needs no attention.
    expect(el.querySelector('[aria-label="Needs attention"]')).toBeNull();
    expect(el.textContent).not.toContain("No investigations yet");
  });

  it("degrades cleanly without NaN when nothing survives ingestion and in viewer mode", () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);

    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    TestBed.inject(AgentContext).refreshViewerMode();

    const stalled = buildInvestigation("run-1", {
      observed_agent_key: "agent-a",
      created_at: "2026-11-01T10:00:00Z",
      finished_at: null,
      status: "running",
      elapsed_seconds: null,
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, {
      newest: [stalled],
      inFlight: [stalled],
      days: [],
      // Trajectories were found and none was sampled.
      stats: {
        ...MOCK_STATS,
        trajectories_ingested: 0,
        trajectories_ingested_partial: 0,
        trajectories_ingested_failed: 0,
        trajectories_evaluated: 0,
        trajectories_eval_passed: 0,
        trajectories_eval_failed: 0,
        trajectories_eval_errored: 0,
        insights_created: 0,
        insights_recurring: 0,
      },
    });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(
      el.querySelector("aqua-investigation-rows-table table"),
    ).not.toBeNull();
    expect(el.textContent).toContain("run-1");
    expect(el.textContent).toContain("Stalled");
    expect(el.textContent).not.toContain("NaN");
    // Nothing was sampled: the shares are zero, without a division.
    expect(
      (el.querySelector("aqua-pipeline-funnel")?.textContent ?? "").replace(
        /\s+/g,
        " ",
      ),
    ).toContain("Evaluated 0% of 120 trajectories · lost 0% of the sample");
    expect(el.textContent).toContain("No investigations in the last 14 days.");
    // The attention row stays; cancel controls and the run action do not.
    // This test runs on the real clock, so the age is matched by its form.
    expect(readAttentionRows(el)[0]).toMatch(
      /^Investigation run-1: no update for \d+d\. /,
    );
    const buttons = [...el.querySelectorAll("button")].map(
      (b) => b.textContent?.trim() ?? "",
    );
    expect(buttons.some((t) => /Cancel/i.test(t))).toBe(false);
    expect(el.querySelector('[aria-label="Run investigation"]')).toBeNull();
  });

  it("lists at most three attention rows, finds a stalled investigation older than the newest 50, and leaves out a recovered failure and a No data failure", async () => {
    freezeDate();
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });

    // Only the read of investigations in flight holds the stalled one.
    const stalled = buildInvestigation("old-stalled-1", {
      status: "running",
      created_at: "2026-11-01T12:00:00Z",
      finished_at: null,
      elapsed_seconds: null,
      progress: {
        stage: "Multi-turn evaluation",
        evaluated: 0,
        total: 333,
        updated_at: "2026-11-01T18:00:00Z",
      },
    });
    const failed = (id: string, hour: string, error: string) =>
      buildInvestigation(id, {
        status: "failed",
        created_at: `2026-12-04T${hour}:00:00Z`,
        finished_at: `2026-12-04T${hour}:02:00Z`,
        error,
      });
    const newest = [
      failed("failed-new-1", "18", "quota exceeded for model\nTraceback: ..."),
      // An empty deployment is a state, not a failure of the investigation.
      failed("nodata-0001", "17", "Not found: Table demo.sessions"),
      // An on-demand failure does not stop the scheduled monitoring.
      buildInvestigation("manual-fail", {
        status: "failed",
        trigger_type: "manual",
        created_at: "2026-12-04T16:00:00Z",
        error: "bad selector",
      }),
      buildInvestigation("done-00001", {
        created_at: "2026-12-04T12:00:00Z",
        window_start: "2026-12-04T06:00:00Z",
        window_end: "2026-12-04T12:00:00Z",
      }),
      // Failed before the last finished one: the monitoring recovered.
      failed("recovered-1", "06", "timeout"),
      buildInvestigation("done-00002", {
        created_at: "2026-12-04T00:00:00Z",
        window_start: "2026-12-03T18:00:00Z",
        window_end: "2026-12-04T00:00:00Z",
      }),
    ];
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { newest, inFlight: [stalled] });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const region = el.querySelector('[aria-label="Needs attention"]');
    expect(region?.getAttribute("role")).toBe("region");
    expect(readAttentionRows(el)).toEqual([
      "Investigation old-stal: no update for 33d. | Multi-turn evaluation · 0 of 333 trajectories | Cancel",
      "Investigation failed-n failed at Dec 4, 6:02 PM. | Latest error: quota exceeded for model",
      "Dec 4, 12 AM – 6 AM was never read.",
    ]);
    const links = [...el.querySelectorAll(".aqua-notice-row a")].map((a) =>
      a.getAttribute("href"),
    );
    expect(links).toEqual([
      "/investigations/old-stalled-1",
      "/investigations/failed-new-1",
    ]);
    // Icon and text, never color alone.
    expect(
      [...el.querySelectorAll(".aqua-notice-row .aqua-notice-icon")].map(
        (icon) => icon.getAttribute("data-mat-icon-name"),
      ),
    ).toEqual(["warning", "error", "warning"]);
    // "Cancel" is the outlined button with the stop icon, as in the header
    // of the investigation and beside a row in flight.
    const cancelButton = el.querySelector(".aqua-notice-action");
    expect(cancelButton?.getAttribute("matButton")).toBe("outlined");
    expect(
      cancelButton
        ?.querySelector("mat-icon")
        ?.getAttribute("data-mat-icon-name"),
    ).toBe("stop");
    expect(cancelButton?.textContent?.trim()).toBe("Cancel");

    // The row's button opens the cancel dialog for that investigation.
    const cancel = await TestbedHarnessEnvironment.loader(fixture).getHarness(
      MatButtonHarness.with({ selector: ".aqua-notice-action" }),
    );
    await cancel.click();
    const dialog =
      await TestbedHarnessEnvironment.documentRootLoader(fixture).getHarness(
        MatDialogHarness,
      );
    expect(await dialog.getTitleText()).toBe("Cancel this investigation?");
    expect(await dialog.getContentText()).toContain(
      "Cancels investigation old-stal. A canceled investigation records no counts, so it has no pass rate.",
    );
    await dialog.close();

    // Several of a kind are one row each, which opens the filtered table.
    const scope = buildAgentScope(undefined);
    cache.setData(
      buildInFlightKey(scope),
      buildPage([
        stalled,
        buildInvestigation("old-stalled-2", {
          status: "pending",
          created_at: "2026-11-02T09:30:00Z",
          finished_at: null,
        }),
      ]),
    );
    cache.setData(
      [...scope, "investigations"],
      [
        failed("failed-new-1", "18", "quota exceeded for model"),
        failed("failed-new-2", "12", "timeout"),
      ],
    );
    fixture.detectChanges();
    expect(readAttentionRows(el)).toEqual([
      "2 investigations without an update, the oldest for 33d.",
      "2 automatic investigations failed since Dec 4, 12:02 PM. | Latest error: quota exceeded for model",
    ]);
    expect(
      [...el.querySelectorAll(".aqua-notice-row a")].map((a) =>
        a.getAttribute("href"),
      ),
    ).toEqual(["/investigations?attention=1", "/investigations?attention=1"]);
    expect(el.querySelector(".aqua-notice-action")).toBeNull();

    // Nothing to act on: the block is absent.
    cache.setData(buildInFlightKey(scope), buildPage([]));
    cache.setData([...scope, "investigations"], MOCK_INVESTIGATIONS);
    fixture.detectChanges();
    expect(el.querySelector('[aria-label="Needs attention"]')).toBeNull();
  });

  it("draws finished and failed per day, falls back when the two counts are absent, and names the other statuses in the day's description", async () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });

    const day = (
      offset: number,
      counts: Pick<
        Day,
        "investigations" | "investigations_done" | "investigations_failed"
      >,
    ): Day => ({
      day: resolveDayBefore(offset),
      trajectories_evaluated: 0,
      trajectories_eval_passed: 0,
      trajectories_eval_failed: 0,
      trajectories_eval_errored: 0,
      ...counts,
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, {
      days: [
        day(0, {
          investigations: 6,
          investigations_done: 3,
          investigations_failed: 1,
        }),
        // A server without the two counts: everything that ran is finished.
        day(1, { investigations: 4 }),
        day(2, {
          investigations: 2,
          investigations_done: 2,
          investigations_failed: 0,
        }),
      ],
    });

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const chart = el.querySelector("aqua-bars-per-day-chart") as HTMLElement;

    // One option per day of the period, oldest first.
    const options = [...chart.querySelectorAll('[role="option"]')].map((o) =>
      o.getAttribute("aria-label"),
    );
    expect(options.length).toBe(14);
    expect(options.slice(-3)).toEqual([
      `${formatUtcDay(resolveDayBefore(2))}: 2 done`,
      `${formatUtcDay(resolveDayBefore(1))}: 4 done`,
      `${formatUtcDay(resolveDayBefore(0))}: 3 done, 1 failed, 2 skipped, canceled or not finished`,
    ]);
    expect(options[0]).toBe(
      `${formatUtcDay(resolveDayBefore(13))}: no investigation`,
    );
    // At rest the readout sums the period; the legend names the two parts.
    const readout = chart.querySelector(".aqua-chart-readout")?.textContent;
    expect(readout?.replace(/\s+/g, " ").trim()).toBe("Done 9 Failed 1");
    expect(
      [...chart.querySelectorAll(".aqua-chart-legend-item")].map((item) =>
        item.textContent?.trim(),
      ),
    ).toEqual(["Done", "Failed"]);
    // The axis holds the tallest day: 3 finished and 1 failed need 6.
    expect(
      [...chart.querySelectorAll(".y-axis span")].map((t) =>
        t.textContent?.trim(),
      ),
    ).toEqual(expect.arrayContaining(["0", "2", "4", "6"]));
    // One bar part per count above zero: three finished, one failed.
    // Finished has the color "Done" has in the table under the chart.
    expect(chart.querySelectorAll(".bar.aqua-chart-mark-positive").length).toBe(
      3,
    );
    expect(chart.querySelectorAll(".bar.aqua-chart-mark-failed").length).toBe(
      1,
    );

    // A day is a filter of the table, and the same day again clears it.
    fixture.componentInstance.selectDay(resolveDayBefore(1));
    expect(navSpy).toHaveBeenLastCalledWith(
      [],
      expect.objectContaining({
        queryParams: {
          day: resolveDayBefore(1),
          trigger: null,
          attention: null,
          page: null,
        },
      }),
    );
    fixture.componentInstance.selectDay(resolveDayBefore(1));
    expect(fixture.componentInstance.dayFilter()).toBeUndefined();

    // Days that hold only skipped, cancelled or in-flight investigations:
    // the sentence stands over the table that holds their counts.
    cache.setData(DAILY_KEY, [
      day(0, {
        investigations: 2,
        investigations_done: 0,
        investigations_failed: 0,
      }),
    ]);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(
      chart.querySelector(".aqua-chart-readout")?.textContent?.trim(),
    ).toBe("No investigation is done or failed in the last 14 days.");
    // The table has a row for the one day that has investigations.
    const tableRows = [...chart.querySelectorAll("table tbody tr")];
    expect(tableRows.length).toBe(1);
    expect(
      [...chart.querySelectorAll("table thead th")].map((th) =>
        th.textContent?.trim(),
      ),
    ).toEqual(["Day", "Done", "Failed", "Other"]);
    expect(
      [...(tableRows.at(-1)?.querySelectorAll("td") ?? [])].map((td) =>
        td.textContent?.trim(),
      ),
    ).toEqual([formatUtcDay(resolveDayBefore(0)), "0", "0", "2"]);

    // Nothing ran: one sentence, no plot.
    cache.setData(DAILY_KEY, []);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(chart.textContent).toContain(
      "No investigations in the last 14 days.",
    );
    expect(chart.querySelector('[role="listbox"]')).toBeNull();
  });

  it("leaves on-demand investigations out of coverage and says so when no automatic investigation ran", async () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const noAutomatic: Stats = {
      ...MOCK_STATS,
      investigations: 0,
      trajectories_scanned: 0,
    };
    api.getStats.mockResolvedValue(noAutomatic);
    // One investigation in the period, and none of the automatic trigger.
    api.getDaily.mockImplementation(
      async (_key: unknown, options: { trigger?: string } = {}) =>
        options.trigger ? [] : [{ ...MOCK_DAYS[0], investigations: 1 }],
    );
    TestBed.inject(QueryCache).clearForTest();

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const coverageSheet = () =>
      [...el.querySelectorAll("h2")]
        .find((h) => h.textContent?.trim() === "Pipeline")
        ?.closest("aqua-section-sheet");
    // Each block names itself while it loads.
    expect(coverageSheet()?.textContent).toContain("Loading the pipeline…");

    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(el.querySelector("aqua-pipeline-funnel")).not.toBeNull();
    });
    // Coverage reads the totals of the investigations the monitoring starts
    // on its own; the chart of days reads every trigger.
    expect(api.getStats).toHaveBeenCalledWith(undefined, {
      days: 14,
      trigger: "ambient",
    });
    expect(api.getDaily).toHaveBeenCalledWith(undefined, { days: 14 });
    // Without a finished automatic investigation the days of that trigger
    // say how many of the investigations are not on demand.
    expect(api.getDaily).toHaveBeenCalledWith(undefined, {
      days: 14,
      trigger: "ambient",
    });

    const bar = () => el.querySelector("aqua-pipeline-funnel") as HTMLElement;
    expect(bar().textContent?.trim()).toBe(
      "No automatic investigation finished in this period, so the pipeline is not shown. 1 investigation started by a user is in the table.",
    );
    expect(bar().querySelector(".aqua-chart-track")).toBeNull();
    // No count of trajectories is claimed for investigations that did not run.
    expect(coverageSheet()?.textContent).not.toContain(
      "trajectories in the windows",
    );

    const cache = TestBed.inject(QueryCache);
    cache.setData(DAILY_KEY, [
      { ...MOCK_DAYS[0], investigations: 2 },
      { ...MOCK_DAYS[0], day: resolveDayBefore(1), investigations: 1 },
    ]);
    fixture.detectChanges();
    expect(bar().textContent).toContain(
      "3 investigations started by a user are in the table.",
    );

    // Automatic investigations that failed or are in flight are in the
    // table too: they are not counted as on demand, and when every
    // investigation is automatic the sentence about the others is absent.
    const automaticDailyKey = buildCounterQueryKey(undefined, "daily", {
      days: 14,
      trigger: "ambient",
    });
    cache.setData(automaticDailyKey, [{ ...MOCK_DAYS[0], investigations: 2 }]);
    fixture.detectChanges();
    expect(bar().textContent).toContain(
      "1 investigation started by a user is in the table.",
    );
    cache.setData(automaticDailyKey, [{ ...MOCK_DAYS[0], investigations: 3 }]);
    fixture.detectChanges();
    expect(bar().textContent?.trim()).toBe("No trajectories in this period.");
    expect(bar().textContent).not.toContain("started by a user");
    cache.setData(automaticDailyKey, []);
    fixture.detectChanges();

    // Nothing ran at all: the plain empty sentence.
    cache.setData(DAILY_KEY, []);
    fixture.detectChanges();
    expect(bar().textContent?.trim()).toBe("No trajectories in this period.");

    // One trajectory is singular in the readout; a period whose automatic
    // investigations read none shows the empty sentence.
    cache.setData(COVERAGE_KEY, {
      ...MOCK_STATS,
      investigations: 1,
      trajectories_scanned: 1,
    });
    fixture.detectChanges();
    expect(readText(bar().querySelector(".aqua-chart-readout"))).toContain(
      "of 1 trajectory",
    );
    cache.setData(COVERAGE_KEY, {
      ...noAutomatic,
      investigations: 3,
    });
    fixture.detectChanges();
    expect(coverageSheet()?.querySelector(".subtitle")).toBeNull();
    expect(bar().textContent?.trim()).toBe("No trajectories in this period.");
    cache.setData(COVERAGE_KEY, noAutomatic);
    fixture.detectChanges();

    // A failed read says which block it is, and leaves the others standing.
    api.getStats.mockRejectedValue(new Error("the totals are gone"));
    fixture.componentInstance.refreshAll();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(coverageSheet()?.textContent).toContain(
        "Couldn't load the pipeline",
      );
    });
    expect(el.querySelector("aqua-bars-per-day-chart")).not.toBeNull();

    // An agent without telemetry is a state, not an error of the block.
    api.getStats.mockRejectedValue(
      new Error("Not found: Table demo.sessions was not found"),
    );
    fixture.componentInstance.refreshAll();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(coverageSheet()?.textContent).not.toContain("Couldn't load");
    });
    expect(el.querySelector("aqua-pipeline-funnel")).not.toBeNull();
  });

  it("folds three or more rows without trajectories into one row that opens in place", async () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    /** A finished investigation whose window held no trajectories. */
    const idle = (id: string, hour: number) =>
      buildInvestigation(id, {
        created_at: `2026-12-03T0${hour + 1}:00:00Z`,
        window_start: `2026-12-03T0${hour}:00:00Z`,
        window_end: `2026-12-03T0${hour + 1}:00:00Z`,
      });
    const rows = [
      MOCK_INVESTIGATIONS[0] as InvestigationListItem,
      idle("idle-3", 3),
      buildInvestigation("skip-2", {
        status: "skipped",
        created_at: "2026-12-03T03:00:00Z",
        window_start: "2026-12-03T02:00:00Z",
        window_end: "2026-12-03T03:00:00Z",
      }),
      idle("idle-1", 1),
      // A failed investigation is never folded, and ends the run.
      buildInvestigation("inv-failed", {
        status: "failed",
        created_at: "2026-12-03T00:30:00Z",
        error: "quota exceeded",
      }),
      idle("idle-a", 6),
      idle("idle-b", 5),
    ];
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { newest: MOCK_INVESTIGATIONS, page: buildPage(rows) });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const tableRows = () =>
      el.querySelectorAll("aqua-investigation-rows-table tbody tr");

    // One row for the three idle ones; two idle rows in a row stay apart.
    expect(tableRows().length).toBe(5);
    const fold = el.querySelector("tr.fold-row") as HTMLElement;
    expect(fold.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "3 investigations, Dec 3, 1 AM – 4 AM, no trajectories Show",
    );
    expect(el.textContent).not.toContain("idle-3");
    expect(el.textContent).toContain("inv-fail");
    expect(el.textContent).toContain("idle-a");

    const show = await TestbedHarnessEnvironment.loader(fixture).getHarness(
      MatButtonHarness.with({ text: "Show" }),
    );
    await show.click();
    fixture.detectChanges();

    // The line stays above its rows as "Hide", and keeps the focus.
    const foldButton = fold.querySelector("button") as HTMLButtonElement;
    expect(el.querySelector("tr.fold-row")).toBe(fold);
    expect(foldButton.textContent?.trim()).toBe("Hide");
    expect(foldButton.getAttribute("aria-expanded")).toBe("true");
    expect(foldButton.getAttribute("aria-label")).toBe(
      "Hide 3 investigations, Dec 3, 1 AM – 4 AM, no trajectories",
    );
    expect(tableRows().length).toBe(8);
    expect(
      [...el.querySelectorAll("a.row-link")].map((a) =>
        a.getAttribute("data-investigation-id"),
      ),
    ).toEqual([
      "inv-fail-001",
      "idle-3",
      "skip-2",
      "idle-1",
      "inv-failed",
      "idle-a",
      "idle-b",
    ]);

    // "Hide" folds the rows again.
    foldButton.focus();
    foldButton.click();
    fixture.detectChanges();
    expect(tableRows().length).toBe(5);
    expect(el.textContent).not.toContain("idle-3");
    const closed = el.querySelector("tr.fold-row button") as HTMLButtonElement;
    expect(closed.textContent?.trim()).toBe("Show");
    expect(closed.getAttribute("aria-expanded")).toBe("false");
    expect(document.activeElement).toBe(closed);
  });

  it("opens page N with one call, keeps it in the URL, and goes back to page 1 when the size changes", async () => {
    const api = createApiStub();
    const queryParamMap$ = new BehaviorSubject(
      convertToParamMap({ page: "54" }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: of({}),
          },
        },
      ],
    });
    api.getInvestigationsPage.mockImplementation(
      async (_key: unknown, options: { status?: string[] } = {}) =>
        options.status?.includes("pending")
          ? buildPage([])
          : buildPage(MOCK_INVESTIGATIONS, 1344),
    );
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    // The table names itself while it loads.
    expect(el.textContent).toContain("Loading the investigations…");
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(el.querySelectorAll("tbody tr").length).toBe(2);
    });

    // One read for the table: page 54 itself, not the pages before it.
    const pageCalls = () =>
      api.getInvestigationsPage.mock.calls
        .map(([, options]) => options as { page?: number; status?: string[] })
        .filter((options) => !options.status);
    expect(pageCalls()).toEqual([{ page: 54, pageSize: 25 }]);
    expect(navSpy).not.toHaveBeenCalled();

    const paginator =
      await TestbedHarnessEnvironment.loader(fixture).getHarness(
        MatPaginatorHarness,
      );
    expect(await paginator.getRangeLabel()).toBe("1,326 – 1,344 of 1,344");
    expect(await paginator.getPageSize()).toBe(25);

    await paginator.goToPreviousPage();
    expect(navSpy).toHaveBeenLastCalledWith(
      [],
      expect.objectContaining({
        queryParams: {
          day: null,
          trigger: null,
          attention: null,
          page: "53",
        },
        replaceUrl: true,
      }),
    );
    await vi.waitFor(() => {
      expect(pageCalls()).toEqual([
        { page: 54, pageSize: 25 },
        { page: 53, pageSize: 25 },
      ]);
    });

    // Another size starts again from the first page.
    await paginator.setPageSize(50);
    expect(navSpy).toHaveBeenLastCalledWith(
      [],
      expect.objectContaining({
        queryParams: {
          day: null,
          trigger: null,
          attention: null,
          page: null,
        },
      }),
    );
    await vi.waitFor(() => {
      expect(pageCalls().at(-1)).toEqual({ page: 1, pageSize: 50 });
    });
    expect(await paginator.getRangeLabel()).toBe("1 – 50 of 1,344");

    // A page past the end: the server reports 60 rows and page 3 of 50 has
    // none. The reader lands on the last page, with one change of the URL.
    api.getInvestigationsPage.mockImplementation(
      async (_key: unknown, options: { page?: number } = {}) =>
        options.page === 2
          ? buildPage(MOCK_INVESTIGATIONS, 60)
          : buildPage([], 60),
    );
    navSpy.mockClear();
    queryParamMap$.next(convertToParamMap({ page: "3" }));
    fixture.componentInstance.pageSize.set(50);
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(fixture.componentInstance.pageNumber()).toBe(2);
      expect(el.querySelectorAll("tbody tr").length).toBe(2);
    });
    expect(navSpy).toHaveBeenCalledTimes(1);
    expect(navSpy).toHaveBeenCalledWith(
      [],
      expect.objectContaining({
        queryParams: {
          day: null,
          trigger: null,
          attention: null,
          page: "2",
        },
        replaceUrl: true,
      }),
    );
    expect(el.textContent).not.toContain("No investigations yet");
    expect(await paginator.getRangeLabel()).toBe("51 – 60 of 60");

    // The same without a total from the server: the first page, not the
    // heading for an agent without investigations.
    api.getInvestigationsPage.mockImplementation(
      async (_key: unknown, options: { page?: number } = {}) =>
        (options.page ?? 1) === 1
          ? buildPage(MOCK_INVESTIGATIONS, null)
          : buildPage([], null),
    );
    queryParamMap$.next(convertToParamMap({ page: "7" }));
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(fixture.componentInstance.pageNumber()).toBe(1);
    });
    expect(el.textContent).not.toContain("No investigations yet");
  });

  it("says that it loads, not that there are no investigations, while a link to a page past the end finds the last page", async () => {
    const api = createApiStub();
    const queryParamMap$ = new BehaviorSubject(
      convertToParamMap({ page: "9" }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: of({}),
          },
        },
      ],
    });
    // 60 rows: page 9 of 25 has none, and page 3 is the last.
    let sendLastPage: (page: InvestigationsPage) => void = () => undefined;
    const lastPage = new Promise<InvestigationsPage>((resolve) => {
      sendLastPage = resolve;
    });
    api.getInvestigationsPage.mockImplementation(
      async (
        _key: unknown,
        options: { page?: number; status?: string[] } = {},
      ) =>
        options.status?.includes("pending")
          ? buildPage([])
          : options.page === 3
            ? lastPage
            : buildPage([], 60),
    );
    TestBed.inject(QueryCache).clearForTest();
    vi.spyOn(TestBed.inject(Router), "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const seen: string[] = [];
    const look = () => {
      fixture.detectChanges();
      seen.push(
        (el.textContent ?? "").includes("No investigations yet")
          ? "empty"
          : "loading",
      );
    };
    await vi.waitFor(() => {
      look();
      expect(fixture.componentInstance.pageNumber()).toBe(3);
    });
    // The last page has not arrived: the block still loads.
    look();
    await Promise.resolve();
    look();
    expect(el.querySelector("aqua-loading-state")).not.toBeNull();
    expect(el.textContent).not.toContain("No investigations yet");
    expect(seen).not.toContain("empty");

    sendLastPage(buildPage(MOCK_INVESTIGATIONS, 60));
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(el.querySelectorAll("tbody tr").length).toBe(2);
    });
  });

  it("shows the in-flight strip on the first page of every investigation only, and the empty sentence with Clear filters under a filter", () => {
    const api = createApiStub();
    const queryParamMap$ = new BehaviorSubject(convertToParamMap({}));
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: of({}),
          },
        },
      ],
    });
    const live = buildInvestigation("live-00001", {
      status: "running",
      created_at: new Date().toISOString(),
      finished_at: null,
      elapsed_seconds: null,
      window_start: "2026-12-04T06:00:00Z",
      window_end: "2026-12-04T12:00:00Z",
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { inFlight: [live] });
    const scope = buildAgentScope(undefined);
    const empty = buildPage([], 0);
    cache.setData(
      buildInvestigationsPageKey(scope, { status: ["failed"] }),
      empty,
    );
    cache.setData(
      buildInvestigationsPageKey(scope, { day: "2026-12-03" }),
      empty,
    );
    cache.setData(
      buildInvestigationsPageKey(scope, { day: "2026-12-04" }),
      buildPage([live], 1),
    );
    cache.setData(
      buildInvestigationsPageKey(scope, { page: 2 }),
      buildPage(MOCK_INVESTIGATIONS, 27),
    );

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const open = (params: Record<string, string>) => {
      queryParamMap$.next(convertToParamMap(params));
      fixture.detectChanges();
      return {
        hasStrip:
          el.querySelector('[aria-label="Investigations in progress"]') !==
          null,
        empty: readText(el.querySelector("aqua-empty-state")),
      };
    };

    expect(open({})).toEqual({ hasStrip: true, empty: "" });
    // A healthy running investigation needs no attention.
    expect(open({ attention: "1" })).toEqual({
      hasStrip: false,
      empty: "No failed or stalled investigation. Clear filters",
    });
    // A day without investigations: the live one belongs to another day.
    expect(open({ day: "2026-12-03" })).toEqual({
      hasStrip: false,
      empty: "No investigations on Dec 3. Clear filters",
    });
    // The day on which its window ended shows it.
    expect(open({ day: "2026-12-04" })).toEqual({ hasStrip: true, empty: "" });
    // A later page holds settled rows alone.
    expect(open({ page: "2" })).toEqual({ hasStrip: false, empty: "" });
    expect(el.querySelectorAll("tbody tr").length).toBe(2);
  });

  it("drops the rows of another filter while the new ones load", async () => {
    const api = createApiStub();
    // The read of the failed investigations does not answer.
    api.getInvestigationsPage.mockImplementation(
      () => new Promise<never>(() => {}),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { page: buildPage(MOCK_INVESTIGATIONS, 60) });
    vi.spyOn(TestBed.inject(Router), "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelectorAll("tbody tr").length).toBe(2);

    // Another page of the same filter: the rows stay until the next arrive.
    fixture.componentInstance.onPage({
      pageIndex: 1,
      pageSize: 25,
      length: 60,
    });
    fixture.detectChanges();
    expect(el.querySelectorAll("tbody tr").length).toBe(2);

    // Another filter: unfiltered rows never stand under "Failed or stalled".
    fixture.componentInstance.setAttentionOnly(true);
    fixture.detectChanges();
    expect(el.querySelector("tbody tr")).toBeNull();
    expect(el.textContent).toContain("Loading the investigations…");
  });

  it("drops the rows of one page while the whole list loads for a search", async () => {
    const api = createApiStub();
    // The read of the whole list does not answer.
    api.getInvestigationsPage.mockImplementation(
      () => new Promise<never>(() => {}),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { page: buildPage(MOCK_INVESTIGATIONS, 60) });
    vi.spyOn(TestBed.inject(Router), "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelectorAll("tbody tr").length).toBe(2);

    // A search covers every page: the 2 rows of page 1 are not its answer.
    fixture.componentInstance.searchQuery.set("no-such-investigation");
    fixture.detectChanges();
    expect(el.querySelector("tbody tr")).toBeNull();
    expect(el.textContent).toContain("Loading the investigations…");
  });

  it("filters by trigger and by search over the investigations of every page, and pages the rows that match", async () => {
    const api = createApiStub();
    // 130 investigations, newest first: every fifth is a manual one.
    const stamp = (hoursBack: number) =>
      new Date(
        Date.parse("2026-12-04T12:00:00Z") - hoursBack * 3_600_000,
      ).toISOString();
    const all = Array.from({ length: 130 }, (_, index) =>
      buildInvestigation(`inv-${String(index).padStart(3, "0")}`, {
        trigger_type: index % 5 === 0 ? "manual" : "scheduled",
        created_at: stamp(6 * index),
        finished_at: stamp(6 * index),
        window_start: stamp(6 * index + 6),
        window_end: stamp(6 * index),
        // A row with trajectories: rows without any fold into one line.
        counters: MOCK_INVESTIGATIONS[0]?.counters,
      }),
    );
    api.getInvestigationsPage.mockImplementation(
      async (_agent: unknown, options: InvestigationsPageOptions = {}) => {
        const size = options.pageSize ?? 25;
        const start = ((options.page ?? 1) - 1) * size;
        return buildPage(all.slice(start, start + size), all.length);
      },
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, {
      newest: all.slice(0, 25),
      page: buildPage(all.slice(0, 25), all.length),
    });
    vi.spyOn(TestBed.inject(Router), "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const rowIds = () =>
      [...el.querySelectorAll("a.row-link")].map((a) =>
        a.getAttribute("data-investigation-id"),
      );
    const readRange = () =>
      readText(el.querySelector(".mat-mdc-paginator-range-label"));

    expect(rowIds().length).toBe(25);
    expect(readRange()).toBe("1 – 25 of 130");

    // The trigger filter reads every page, 100 rows at a time: the 26
    // manual investigations of all 130, and a paginator for them.
    api.getInvestigationsPage.mockClear();
    fixture.componentInstance.setTriggerFilter("manual");
    fixture.detectChanges();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(readRange()).toBe("1 – 25 of 26");
    });
    expect(api.getInvestigationsPage.mock.calls.map(([, o]) => o)).toEqual([
      { page: 1, pageSize: 100 },
      { page: 2, pageSize: 100 },
    ]);
    expect(rowIds()[0]).toBe("inv-000");
    expect(rowIds().at(-1)).toBe("inv-120");
    expect(el.querySelector(".aqua-table-note")).toBeNull();

    // The second page holds the one that is left, from the 130th row.
    fixture.componentInstance.onPage({
      pageIndex: 1,
      pageSize: 25,
      length: 26,
    } as PageEvent);
    fixture.detectChanges();
    expect(rowIds()).toEqual(["inv-125"]);
    expect(readRange()).toBe("26 – 26 of 26");

    // A search starts on its first page, and finds a row of a later page of
    // the server without another request.
    api.getInvestigationsPage.mockClear();
    fixture.componentInstance.setSearchQuery("inv-12");
    fixture.detectChanges();
    expect(fixture.componentInstance.pageNumber()).toBe(1);
    expect(rowIds()).toEqual(["inv-120", "inv-125"]);
    expect(api.getInvestigationsPage).not.toHaveBeenCalled();

    // A page past the rows that match lands on the last page that has rows.
    fixture.componentInstance.setSearchQuery("");
    fixture.componentInstance.pageNumber.set(9);
    fixture.detectChanges();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(fixture.componentInstance.pageNumber()).toBe(2);
    });

    fixture.componentInstance.setTriggerFilter("scheduled");
    fixture.detectChanges();
    expect(readRange()).toBe("1 – 25 of 104");
  });

  it("filters the rows by each of the four kinds, by the kind the Trigger column prints", async () => {
    const api = createApiStub();
    const all = [
      ["inv-sched", "scheduled"],
      ["inv-deploy", "task_fire"],
      ["inv-manual", "manual"],
      ["inv-custom", "custom"],
    ].map(([id, trigger_type], index) =>
      buildInvestigation(id ?? "", {
        trigger_type,
        window_start: `2026-12-0${4 - index}T00:00:00Z`,
        window_end: `2026-12-0${4 - index}T06:00:00Z`,
        counters: MOCK_INVESTIGATIONS[0]?.counters,
      }),
    );
    api.getInvestigationsPage.mockResolvedValue(buildPage(all));
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedListView(cache, { newest: all, page: buildPage(all) });
    vi.spyOn(TestBed.inject(Router), "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const page = fixture.componentInstance;
    const readRows = () =>
      page.filteredPageRows().map((item) => item.investigation_id);

    // "Scheduled" keeps the scheduled rows alone: an investigation after a
    // deployment has a choice of its own.
    const expected = {
      scheduled: "inv-sched",
      after_deployment: "inv-deploy",
      manual: "inv-manual",
      custom: "inv-custom",
    } as const;
    for (const kind of page.triggerKinds) {
      page.setTriggerFilter(kind);
      fixture.detectChanges();
      await vi.waitFor(() => {
        fixture.detectChanges();
        expect(readRows()).toEqual([expected[kind]]);
      });
      // Every row the filter keeps prints the kind of the filter.
      expect(
        [...el.querySelectorAll("td.mat-column-trigger")].map(readText),
      ).toEqual([page.triggerNames[kind]]);
    }
    page.setTriggerFilter("all");
    fixture.detectChanges();
    expect(readRows().length).toBe(4);

    // A kind without a row says so in its own words.
    api.getInvestigationsPage.mockResolvedValue(buildPage([]));
    cache.clearForTest();
    seedListView(cache, { newest: [], page: buildPage([]) });
    const empty = {
      scheduled: "No scheduled investigations.",
      after_deployment: "No investigations after a deployment.",
      manual: "No manual investigations.",
      custom: "No custom investigations.",
    } as const;
    for (const kind of page.triggerKinds) {
      page.setTriggerFilter(kind);
      expect(page.filterEmptyHeading()).toBe(empty[kind]);
    }
    // The choice of a kind says in its tooltip what the kind is.
    expect(page.triggerHints.manual).toBe(
      "Started by a user with Run investigation or the command line.",
    );
  });

  it("renders the summary sentence, coverage, the insights of this investigation, metrics and four closed panels", async () => {
    const api = createApiStub();
    // A bookmarked link carries retired parameters: a status filter and a
    // page of the insights block.
    const queryParamMap$ = new BehaviorSubject(
      convertToParamMap({ status: "recurring", page: "2" }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: queryParamMap$.asObservable(),
            queryParams: of({}),
          },
        },
      ],
    });

    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, MOCK_DETAIL, MOCK_INVESTIGATION_INSIGHTS);
    // The shell names the agent on screen, as it does in the app.
    TestBed.inject(AgentContext).setAgents(
      [
        {
          agent_key: "checkout-agent",
          agent_name: "checkout_root",
          project_id: null,
          default: true,
        },
      ],
      "checkout-agent",
    );

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-fail-001");
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const el = fixture.nativeElement as HTMLElement;
    // The title prints the short id, as the list and the panels do.
    expect(readText(el.querySelector("h1"))).toBe("Investigation inv-fail");
    // The header says the scope once: the window in UTC and the duration in
    // the shared format (336s -> 5m 36s).
    expect(readText(el.querySelector("aqua-page-frame .subtitle"))).toBe(
      "Window Dec 4, 6 AM – 12 PM UTC · took 5m 36s",
    );
    expect(readText(el.querySelector(".back-link"))).toBe("Investigations");
    // The status and the trigger by their one name.
    const actions = readText(el.querySelector(".header-actions"));
    expect(actions).toBe("Done Scheduled");

    // What it did, in one sentence with both pass rates, and why they differ.
    expect(readText(el.querySelector(".summary-sentence"))).toBe(
      "The window held 80 trajectories. 40 were evaluated (50%). Pass rate 80% for all trajectories; in the evaluated sample, 30 of 40 passed (75%), because trajectories with risk signals are sampled more often. 2 insights seen, 1 new.",
    );
    expect(
      [...el.querySelectorAll(".summary-sentence strong")].map(readText),
    ).toEqual(["80%", "2 insights seen, 1 new."]);
    // The pipeline of this window, with the table toggle and without a
    // readout: the sentence above already says the share.
    const pipeline = el.querySelector("aqua-pipeline-funnel") as HTMLElement;
    expect(pipeline.querySelectorAll(".aqua-chart-track").length).toBe(3);
    expect(pipeline.querySelector(".aqua-chart-toggle")).not.toBeNull();
    expect(pipeline.querySelector(".aqua-chart-readout")).toBeNull();
    // A part that is zero has no entry, and one entry is no legend: the
    // ingested bar has none. The pipeline ends in the verdicts: the insights
    // stand in the table under it.
    expect(
      [...pipeline.querySelectorAll(".aqua-chart-legend")].map(readText),
    ).toEqual(["Passed 30 Failed 10"]);
    expect([...pipeline.querySelectorAll(".stage-head")].map(readText)).toEqual(
      [
        "All trajectories 80",
        "Sampled 50% of all trajectories 40",
        "Evaluated 50% of all trajectories 40",
      ],
    );
    expect(el.querySelector("aqua-pipeline-chart")).toBeNull();
    // A done investigation has no notice.
    expect(el.querySelector(".aqua-notice")).toBeNull();

    const h2s = [...el.querySelectorAll("h2")].map(readText);
    expect(h2s).toEqual(["Insights seen in this investigation", "Metrics"]);

    // The insights of this investigation in the table of the Insights
    // page, with the numbers of this investigation: the largest share first.
    const insights = el.querySelector(
      "aqua-investigation-insights-section",
    ) as HTMLElement;
    expect(insights.querySelector(".subtitle")).toBeNull();
    expect(insights.querySelector("aqua-insights-table")).not.toBeNull();
    expect(
      insights
        .querySelector("aqua-insights-table table")
        ?.getAttribute("aria-label"),
    ).toBe("Insights seen in this investigation");
    expect([...insights.querySelectorAll("thead th")].map(readText)).toEqual([
      "Insight",
      "Sub-agent",
      "Age",
      "Impact",
      "Diagnosis",
    ]);
    const insightRows = [...insights.querySelectorAll("tbody tr")].map((row) =>
      [...row.querySelectorAll("td")].map(readText),
    );
    // The age counts to the day of the investigation, Dec 4: an insight it
    // saw first is 0 days old there.
    expect(insightRows.map((cells) => cells[2])).toEqual(["14d", "0d"]);
    expect(
      insightRows.map(([label, agent, , impact]) => [label, agent, impact]),
    ).toEqual([
      // One row belongs to a sub-agent, so every row names its agent: the
      // observed agent by its name.
      ["calls file_expense with invalid category", "expense_subagent", "2.4%"],
      // The insight this investigation saw first says so.
      ["books the same hotel twice First seen here", "checkout_root", "0.8%"],
    ]);
    // The tooltip of a share holds the trajectories of this investigation,
    // of the 80 its window held, and the failed checks behind them.
    const impactTip = fixture.debugElement
      .query(By.css("aqua-investigation-insights-section td .impact-pct"))
      .injector.get(DatatipDirective)
      .aquaDatatip() as DatatipModel;
    expect(impactTip.title).toBe("Impact (Dec 4, 6 AM – 12 PM)");
    expect(
      impactTip.sections?.flatMap((part) =>
        part.rows.map((row) => `${row.label} ${row.value}`),
      ),
    ).toEqual([
      "Estimated trajectories about 2",
      "All trajectories 80",
      "Seen in sample 9",
      "Findings 14",
    ]);
    // The metrics table scrolls in its own region; the table of insights is
    // the shared one.
    expect(el.querySelectorAll("aqua-scroll-region").length).toBe(1);
    // Its keyboard stops are the seven sort headers: no row is one.
    expect(
      [...el.querySelectorAll("aqua-scroll-region [tabindex]")].map((stop) =>
        stop.closest("th")?.textContent?.trim(),
      ),
    ).toEqual([
      "Metric",
      "Expects",
      "Pass threshold",
      "Share failed",
      "Passed",
      "Failed",
      "Errors",
    ]);
    const insightLinks = [...insights.querySelectorAll("a.row-link")];
    expect(insightLinks.map((a) => a.getAttribute("href"))).toEqual([
      "/insights/ins-1",
      "/insights/ins-2",
    ]);
    // The page of an insight leads back to this investigation.
    const section = fixture.debugElement.query(
      By.directive(InvestigationInsightsSectionComponent),
    ).componentInstance as InvestigationInsightsSectionComponent;
    expect(section.currentInvestigationHref()).toBe(
      "/investigations/inv-fail-001",
    );
    // One keyboard target per row; the actions on an insight are on its page.
    expect(insights.querySelectorAll("button").length).toBe(0);
    expect(insights.querySelector("mat-paginator")).toBeNull();
    expect(insights.querySelector("mat-button-toggle-group")).toBeNull();
    // The retired parameters leave the URL.
    expect(navSpy).toHaveBeenCalledWith(
      [],
      expect.objectContaining({
        queryParams: { status: null, page: null },
        queryParamsHandling: "merge",
        replaceUrl: true,
      }),
    );

    // Metrics: the built-in evaluation first, then each metric with its kind.
    const metrics = [...el.querySelectorAll("aqua-section-sheet")].find(
      (sheet) => readText(sheet.querySelector("h2")) === "Metrics",
    ) as HTMLElement;
    expect(metrics.querySelector(".subtitle")).toBeNull();
    const metricsTrigger = metrics.querySelector(
      "h2 .aqua-tip-trigger",
    ) as HTMLElement;
    metricsTrigger.click();
    fixture.detectChanges();
    const metricsCard = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(metricsCard).toContain(
      "40 trajectories were sent for evaluation; 40 got a verdict.",
    );
    expect(metricsCard).toContain(
      "Built-in first, then by share failed, highest first",
    );
    metricsTrigger.click();
    fixture.detectChanges();
    expect([...metrics.querySelectorAll("thead th")].map(readText)).toEqual([
      "Metric",
      "Expects",
      "Pass threshold",
      "Share failed",
      "Passed",
      "Failed",
      "Errors",
    ]);
    // Every column header has a hover card.
    expect(metrics.querySelectorAll("thead th .aqua-tip-trigger").length).toBe(
      7,
    );
    // The icon under a name says who decides the metric: a model or code.
    expect(
      [...metrics.querySelectorAll("tbody tr")]
        .slice(0, 2)
        .map((row) =>
          row
            .querySelector(".sub-line mat-icon")
            ?.getAttribute("data-mat-icon-name"),
        ),
    ).toEqual(["smart_toy", "code"]);
    expect(
      [...metrics.querySelectorAll("tbody tr")].map((row) =>
        [...row.querySelectorAll("td")].map(readText),
      ),
    ).toEqual([
      [
        // The kind and the count of the metrics the row sums. Its numbers
        // count one evaluation for each trajectory and metric, which the
        // card of the header "Passed" says.
        "Built-in metrics LLM judge · 2 metrics",
        "task_success, tool_use_quality",
        "—",
        "17%",
        "20",
        "4",
        "0",
      ],
      [
        "checkout_contrast Python, local",
        "trajectory",
        "0.8",
        "10%",
        "18",
        "2",
        "0",
      ],
    ]);
    expect(
      [...metrics.querySelectorAll('aqua-share-bar [role="img"]')].map((bar) =>
        bar.getAttribute("aria-label"),
      ),
    ).toEqual(["4 of 24 failed", "2 of 20 failed"]);
    // The names came with the investigation: the configuration is not read.
    expect(api.getConfig).not.toHaveBeenCalled();

    // The details are in four closed panels, in this order. The first one
    // counts the sampled trajectories: the 40 that were ingested.
    const panels = await loader.getAllHarnesses(MatExpansionPanelHarness);
    expect(await Promise.all(panels.map((panel) => panel.getTitle()))).toEqual([
      "Trajectories",
      "Counters by stage",
      "Warnings",
      "Raw investigation",
    ]);
    expect(
      await Promise.all(panels.map((panel) => panel.getDescription())),
    ).toEqual([
      "the 40 trajectories this investigation sampled",
      "every counter that is not zero",
      "2 entries",
      "full JSON payload for inv-fail",
    ]);
    // Four subjects, not one list: no accordion joins their corners.
    expect(el.querySelector("mat-accordion")).toBeNull();
    const headers = [
      ...el.querySelectorAll(
        ".panels > mat-expansion-panel > mat-expansion-panel-header",
      ),
    ];
    expect(
      headers.map((header) => header.getAttribute("aria-expanded")),
    ).toEqual(["false", "false", "false", "false"]);
    // A closed panel reads nothing: the list waits for a reader.
    expect(api.getInvestigationTrajectories).not.toHaveBeenCalled();
    // No interactive element sits inside a panel header.
    expect(
      el.querySelectorAll("mat-expansion-panel-header :is(a, button)").length,
    ).toBe(0);
    expect(el.textContent).not.toContain("Step ledger");
    expect(el.querySelector("aqua-trajectory-doc-viewer")).toBeNull();

    // Counters by stage: the record, then one group per stage, zero rows
    // hidden until the reader asks for them.
    await panels[1]?.expand();
    fixture.detectChanges();
    const counters = el.querySelector(".counter-groups") as HTMLElement;
    expect([...counters.querySelectorAll("h3")].map(readText)).toEqual([
      "Investigation",
      "Trajectories",
      "Sample",
      "Evaluation",
      "Verdicts and findings",
      "Insights",
    ]);
    const counterText = readText(counters);
    expect(counterText).toContain("Started Dec 4, 12:00 PM");
    expect(counterText).toContain("Finished Dec 4, 12:05 PM");
    expect(counterText).toContain("Sample cap per metric 50");
    expect(counterText).toContain("All trajectories");
    expect(counterText).not.toContain("Evaluation errors");
    expect(counterText).not.toMatch(
      /conversation|eval service|\bchecks?\b|cluster|sighting/i,
    );
    // The cards of the metrics table: the threshold by its name, and the
    // share failed, which is not the complement of the pass rate.
    const detail = fixture.debugElement.query(
      By.directive(InvestigationDetailComponent),
    ).componentInstance as InvestigationDetailComponent;
    expect(detail.metricHeaderTips.passAt.title).toBe("Pass threshold");
    expect(detail.metricHeaderTips.share).toEqual({
      title: "Share failed",
      summary:
        "Failed evaluations of the metric as a share of all its evaluations in the sample, errors included. It is not the complement of the pass rate, which counts trajectories and leaves errors out.",
    });
    expect(
      el.querySelector("aqua-kpi-strip")?.getAttribute("aria-label") ??
        el
          .querySelector("aqua-kpi-strip [aria-label]")
          ?.getAttribute("aria-label"),
    ).toBe("Investigation summary");
    const showAll = await loader.getHarness(
      MatButtonHarness.with({ text: "Show all 23 counters" }),
    );
    await showAll.click();
    fixture.detectChanges();
    expect(readText(counters)).toContain("Evaluation errors");
    expect(
      await loader.getHarness(
        MatButtonHarness.with({ text: "Hide zero counters" }),
      ),
    ).toBeTruthy();

    // Log: the entries with their trajectories as links, in UTC.
    await panels[2]?.expand();
    fixture.detectChanges();
    const trajLink = el.querySelector(
      'a[href*="/investigations/inv-fail-001/trajectories/case-9408a5"]',
    );
    expect(trajLink).not.toBeNull();
    expect(readText(el.querySelector(".narrative-list"))).toContain(
      "Dec 4, 12:00 PM",
    );
    expect(el.textContent).not.toContain("NaN");
    // A click on a header sorts the metrics; the built-in row stays first,
    // and "Share failed" returns to the first order.
    const metricNames = () =>
      [...metrics.querySelectorAll("tbody tr .metric-name")].map((name) =>
        name.textContent?.trim(),
      );
    const defaultOrder = metricNames();
    (
      metrics.querySelector(
        "th.mat-column-name .mat-sort-header-container",
      ) as HTMLElement
    ).click();
    fixture.detectChanges();
    expect(metricNames()[0]).toBe("Built-in metrics");
    expect(metricNames().slice(1)).toEqual(
      [...defaultOrder.slice(1)].sort((a, b) =>
        (a ?? "").localeCompare(b ?? ""),
      ),
    );
    (
      metrics.querySelector(
        "th.mat-column-share .mat-sort-header-container",
      ) as HTMLElement
    ).click();
    fixture.detectChanges();
    expect(metricNames()).toEqual(defaultOrder);
  });

  it("shows 25 insights and the rest on request, and counts the trajectories when no row has a share", async () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    // Thirty insights of a selector agent: no share of all trajectories.
    const insights = Array.from(
      { length: 30 },
      (_, index): InsightView => ({
        ...MOCK_INSIGHT,
        insight_id: `ins-${String(index).padStart(2, "0")}`,
        estimated_share: null,
        in_investigation: {
          occurrence_count: index + 1,
          trajectory_count: index + 1,
          finding_count: 2 * (index + 1),
          estimated_trajectory_count: null,
        },
      }),
    );
    // A row without counts for this investigation prints a dash, last.
    insights.push({
      ...MOCK_INSIGHT,
      insight_id: "ins-uncounted",
      estimated_share: null,
      in_investigation: null,
    });
    seedDetail(cache, MOCK_DETAIL, { insights });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-fail-001");
    fixture.detectChanges();
    const section = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-investigation-insights-section",
    ) as HTMLElement;

    expect(section.querySelector(".subtitle")).toBeNull();
    // Without a share the number column counts the trajectories reviewed.
    expect([...section.querySelectorAll("thead th")].map(readText)).toEqual([
      "Insight",
      "Sub-agent",
      "Age",
      "Trajectories evaluated",
      "Diagnosis",
    ]);
    // Most trajectories first; the 26th row offers the rest.
    const rows = () => [...section.querySelectorAll("tbody tr")];
    const readNumber = (row: Element | undefined) =>
      readText(row?.querySelector("td.num-col"));
    expect(rows().length).toBe(26);
    expect(readNumber(rows()[0])).toBe("30");
    expect(readText(rows().at(-1))).toBe("6 more rows · Show all 31");

    const showAll = await TestbedHarnessEnvironment.loader(fixture).getHarness(
      MatButtonHarness.with({ text: "Show all 31" }),
    );
    await showAll.click();
    fixture.detectChanges();
    expect(rows().length).toBe(32);
    // A row without counts for this investigation prints a dash, last.
    expect(readNumber(rows().at(-2))).toBe("—");
    expect(readText(rows().at(-1))).toBe("Showing all 31 rows · Show less");

    const showLess = await TestbedHarnessEnvironment.loader(fixture).getHarness(
      MatButtonHarness.with({ text: "Show less" }),
    );
    await showLess.click();
    fixture.detectChanges();
    expect(rows().length).toBe(26);
    expect(readText(rows().at(-1))).toBe("6 more rows · Show all 31");
  });

  it("reads the insights of an investigation again when it finishes while its page is open", () => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: createApiStub() },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    const running: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-live",
      status: "running",
      created_at: new Date().toISOString(),
      finished_at: null,
      elapsed_seconds: null,
      counters: undefined,
      summary: null,
      events: [],
    };
    seedDetail(cache, running);
    const scope = buildAgentScope(undefined);
    const insightsKey = buildInvestigationInsightsKey(scope, "inv-live");

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-live");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(
      readText(el.querySelector("aqua-investigation-insights-section")),
    ).toContain("Insights appear when the investigation finishes.");
    const invalidateKey = vi.spyOn(cache, "invalidateKey");

    // A poll answers that it is done: the block must not keep the empty
    // answer it read while the investigation ran.
    cache.setData([...scope, "investigation", "inv-live"], {
      investigation: { ...MOCK_DETAIL, investigation_id: "inv-live" },
    });
    fixture.detectChanges();
    expect(invalidateKey).toHaveBeenCalledWith(insightsKey);
  });

  it("shows stalled banner, hides empty narrative/ledger and all-zero counters, and renders server cancel errors inline", async () => {
    const api = createApiStub();
    let attempt = 0;
    api.cancelInvestigation.mockImplementation(async () => {
      attempt += 1;
      if (attempt === 1) {
        throw new HttpError("Worker already terminated", 409);
      }
      return { ...MOCK_DETAIL, status: "cancelled" };
    });

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });

    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    const stalledInv: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-stalled-999",
      status: "running",
      created_at: "2026-11-01T08:00:00Z",
      finished_at: null,
      elapsed_seconds: null,
      events: [],
      counters: undefined,
      summary: null,
      metrics_passed: 0,
      metrics_failed: 0,
      progress: {
        stage: "Multi-turn evaluation",
        evaluated: 45,
        total: 180,
        updated_at: "2026-11-01T08:20:00Z",
      },
    };
    seedDetail(cache, stalledInv);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-stalled-999");
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);

    const el = fixture.nativeElement as HTMLElement;
    // Stalled banner explains why it stalled.
    const callout = el.querySelector(".aqua-notice") as HTMLElement;
    expect(callout.classList.contains("aqua-notice-warning")).toBe(true);
    expect(readText(callout)).toMatch(
      /^This investigation appears stalled No update for \d+d\. The record still says running, but you can run a new investigation\.$/,
    );
    // The last report of a stalled investigation is still what it reached.
    expect(readText(el.querySelector(".progress-panel"))).toBe(
      "Multi-turn evaluation 45 of 180 trajectories The full counts are recorded when the investigation finishes.",
    );
    expect(
      el.querySelector("mat-progress-bar")?.getAttribute("aria-valuenow"),
    ).toBe("25");
    expect(readText(el.querySelector("aqua-page-frame .subtitle"))).toBe(
      "Window Dec 4, 6 AM – 12 PM UTC · started Nov 1, 8:00 AM",
    );
    expect(el.querySelector("aqua-pipeline-funnel")).toBeNull();
    // The insights block says when it fills; there is no metrics block.
    expect([...el.querySelectorAll("h2")].map(readText)).toEqual([
      "Insights seen in this investigation",
    ]);
    expect(
      readText(el.querySelector("aqua-investigation-insights-section")),
    ).toBe(
      "Insights seen in this investigation Insights appear when the investigation finishes.",
    );
    // Without events there are no warnings, and without a counter above zero
    // there is no panel of counters.
    const panels = await TestbedHarnessEnvironment.loader(
      fixture,
    ).getAllHarnesses(MatExpansionPanelHarness);
    expect(await Promise.all(panels.map((panel) => panel.getTitle()))).toEqual([
      "Raw investigation",
    ]);

    const cancelTrigger = await TestbedHarnessEnvironment.loader(
      fixture,
    ).getHarness(MatButtonHarness.with({ text: "Cancel investigation" }));
    await cancelTrigger.click();
    fixture.detectChanges();

    const dialog = await rootLoader.getHarness(MatDialogHarness);
    expect(await dialog.getTitleText()).toBe("Cancel this investigation?");

    const confirmBtn = await dialog.getHarness(
      MatButtonHarness.with({ text: "Cancel investigation" }),
    );
    await confirmBtn.click();
    await fixture.whenStable();
    fixture.detectChanges();

    // Server detail shown inline instead of raw status string.
    const alert = document.querySelector('mat-dialog-content [role="alert"]');
    expect(alert?.textContent).toContain("Worker already terminated");

    // Second click succeeds and closes dialog.
    await confirmBtn.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api.cancelInvestigation).toHaveBeenCalledTimes(2);
    expect(api.cancelInvestigation).toHaveBeenCalledWith(
      undefined,
      "inv-stalled-999",
    );
  });

  it("shows one layout for scheduled, pending, running, failed, No data, cancelled and skipped without NaN, an empty section or a red callout for No data", () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();

    const soon = new Date(Date.now() + 3_600_000).toISOString();
    const justNow = new Date().toISOString();
    const bare: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-state",
      finished_at: null,
      elapsed_seconds: null,
      counters: undefined,
      summary: null,
      events: [],
      metrics_passed: 0,
      metrics_failed: 0,
      metrics_errored: 0,
    };
    seedDetail(cache, bare);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-state");
    const el = fixture.nativeElement as HTMLElement;
    const scope = buildAgentScope(undefined);

    /** Draws the page for one record and reads its blocks. */
    const render = (investigation: Investigation) => {
      cache.setData([...scope, "investigation", "inv-state"], {
        investigation,
      });
      fixture.detectChanges();
      // No block is an empty frame, and no number is a failed division.
      for (const sheet of el.querySelectorAll("aqua-section-sheet")) {
        expect(readText(sheet)).not.toBe("");
      }
      expect(el.textContent).not.toContain("NaN");
      const callout = el.querySelector(".aqua-notice");
      return {
        subtitle: readText(el.querySelector("aqua-page-frame .subtitle")),
        status: readText(
          el.querySelector(".header-actions aqua-status-display"),
        ),
        callout: callout ? readText(callout) : null,
        calloutTone:
          [...(callout?.classList ?? [])].find((name) =>
            name.startsWith("aqua-notice-"),
          ) ?? null,
        summary: readText(el.querySelector(".summary")),
        hasCoverage: el.querySelector("aqua-pipeline-funnel") !== null,
        h2s: [...el.querySelectorAll("h2")].map(readText),
        panels: [...el.querySelectorAll("mat-panel-title")].map(readText),
        hasCancel: [...el.querySelectorAll("button")].some(
          (button) => readText(button) === "Cancel investigation",
        ),
      };
    };

    // Scheduled: when it starts, and the raw record alone.
    const localized = vi.spyOn(Intl, "DateTimeFormat");
    const scheduled = render({
      ...bare,
      status: "scheduled",
      trigger_type: "task_fire",
      window_start: null,
      window_end: null,
      due_at: soon,
    });
    // The due time is asked for in UTC, so the sentence does not follow the
    // time zone of the machine that runs the test.
    expect(localized.mock.calls.length).toBeGreaterThan(0);
    for (const [, options] of localized.mock.calls) {
      expect(options?.timeZone).toBe("UTC");
    }
    localized.mockRestore();
    // "Scheduled" is a kind: the status that waits for its due time is
    // "Waiting".
    expect(scheduled.status).toBe("Waiting");
    expect(scheduled.subtitle).toMatch(/^Due .+ UTC$/);
    // The sentence is the shared one, with its time in UTC.
    expect(scheduled.summary).toBe(
      renderScheduledText(
        { status: "scheduled", due_at: soon },
        Date.now(),
        "UTC",
      ),
    );
    expect(scheduled.callout).toBeNull();
    expect(scheduled.summary).toMatch(
      /^Starts at .+\. After a deployment of the agent, AQuA waits so that the trajectories of the new revision can accumulate\.$/,
    );
    expect(scheduled.h2s).toEqual([]);
    expect(scheduled.panels).toEqual(["Raw investigation"]);
    expect(scheduled.hasCancel).toBe(true);
    expect(readText(el.querySelector(".header-actions"))).toContain(
      "After deployment",
    );

    // Pending, without a report yet: the reason there are no counts.
    const pending = render({ ...bare, status: "pending", created_at: justNow });
    expect(pending.status).toBe("Pending");
    expect(pending.subtitle).toMatch(
      /^Window Dec 4, 6 AM – 12 PM UTC · started .+$/,
    );
    expect(pending.callout).toBeNull();
    expect(pending.summary).toBe(
      "No counts yet: they are recorded when the investigation finishes.",
    );
    expect(pending.hasCoverage).toBe(false);
    expect(pending.h2s).toEqual(["Insights seen in this investigation"]);
    // No stage has counted anything yet: no panel of counters.
    expect(pending.panels).toEqual(["Raw investigation"]);

    // Running: the stage it reached, with a real progress bar.
    const running = render({
      ...bare,
      status: "running",
      created_at: justNow,
      progress: {
        stage: "Evaluation",
        evaluated: 90,
        total: 180,
        findings: 12,
        updated_at: justNow,
      },
    });
    expect(running.status).toBe("Running");
    expect(running.summary).toBe(
      "Evaluation 90 of 180 trajectories, 12 findings The full counts are recorded when the investigation finishes.",
    );
    expect(
      el.querySelector("mat-progress-bar")?.getAttribute("aria-valuenow"),
    ).toBe("50");
    expect(running.h2s).toEqual(["Insights seen in this investigation"]);
    expect(
      readText(el.querySelector("aqua-investigation-insights-section")),
    ).toContain("Insights appear when the investigation finishes.");
    expect(running.hasCancel).toBe(true);

    // Failed without counts: a red callout with the error, and why there is
    // no pass rate. The insights and metrics blocks wait for a row.
    const failed = render({
      ...bare,
      status: "failed",
      finished_at: "2026-12-04T12:01:00Z",
      elapsed_seconds: 60,
      error: "quota exceeded for model",
    });
    expect(failed.status).toBe("Failed");
    expect(failed.subtitle).toBe("Window Dec 4, 6 AM – 12 PM UTC · took 1m");
    expect(failed.calloutTone).toBe("aqua-notice-error");
    expect(el.querySelector(".aqua-notice")?.getAttribute("role")).toBe(
      "alert",
    );
    expect(failed.callout).toBe(
      "This investigation failed quota exceeded for model",
    );
    expect(failed.summary).toBe(
      "No counts: a failed investigation records none. Without counts this window has no pass rate.",
    );
    expect(failed.hasCoverage).toBe(false);
    expect(failed.h2s).toEqual([]);
    // "No counts" is not followed by a panel of counters.
    expect(failed.panels).toEqual(["Raw investigation"]);
    expect(failed.hasCancel).toBe(false);

    // Failed with counts: what was read, with its coverage and no pass rate.
    const failedLate = render({
      ...bare,
      status: "failed",
      error: "clustering crashed",
      counters: MOCK_DETAIL.counters,
    });
    expect(failedLate.summary).toContain(
      "The window held 80 trajectories. 40 were evaluated (50%).",
    );
    expect(failedLate.summary).not.toContain("Pass rate");
    expect(failedLate.hasCoverage).toBe(true);
    expect(failedLate.panels).toEqual([
      "Trajectories",
      "Counters by stage",
      "Raw investigation",
    ]);

    // No data: an empty deployment is a state, said in a neutral notice.
    const noData = render({
      ...bare,
      status: "failed",
      error: "Not found: Table demo.sessions was not found in location US",
    });
    expect(noData.status).toBe("No data");
    expect(noData.calloutTone).toBe("aqua-notice-neutral");
    expect(el.querySelector(".aqua-notice")?.getAttribute("role")).toBe(
      "status",
    );
    expect(el.querySelector('[role="alert"]')).toBeNull();
    expect(noData.callout).toContain("No trajectories to evaluate yet.");
    expect(noData.callout).toContain("The telemetry table does not exist yet.");
    expect(noData.callout).not.toContain("failed");
    // An agent without telemetry did not fail.
    expect(noData.summary).toBe("No counts were recorded.");
    expect(noData.h2s).toEqual([]);

    // Cancelled: no notice, the sentence of a failed one.
    const cancelled = render({ ...bare, status: "cancelled" });
    expect(cancelled.status).toBe("Canceled");
    expect(cancelled.callout).toBeNull();
    expect(cancelled.summary).toBe(
      "No counts: a canceled investigation records none. Without counts this window has no pass rate.",
    );
    expect(cancelled.h2s).toEqual([]);

    // Skipped: the reason in a neutral notice.
    const skipped = render({
      ...bare,
      status: "skipped",
      error: "Another investigation already covers this window.",
    });
    expect(skipped.status).toBe("Skipped");
    expect(skipped.calloutTone).toBe("aqua-notice-neutral");
    expect(skipped.callout).toBe(
      "Another investigation already covers this window.",
    );
    expect(skipped.summary).toBe("No counts were recorded.");
    expect(skipped.h2s).toEqual([]);
    expect(skipped.panels).toEqual(["Raw investigation"]);

    // Done with an empty window: one sentence and the panels.
    const empty = render({ ...bare, status: "done", elapsed_seconds: 4 });
    expect(empty.callout).toBeNull();
    expect(empty.summary).toBe("No trajectories in this window.");
    expect(empty.hasCoverage).toBe(false);
    expect(empty.h2s).toEqual([]);

    // A scheduled investigation that has its window keeps its due time.
    expect(
      render({
        ...bare,
        status: "scheduled",
        due_at: "2026-12-04T15:15:00Z",
      }).subtitle,
    ).toMatch(/^Due (Dec 4, )?3:15 PM UTC · window Dec 4, 6 AM – 12 PM UTC$/);
    // A window of several days: the time zone stands with the days.
    expect(
      render({
        ...bare,
        status: "done",
        window_start: "2026-11-28T00:00:00Z",
        window_end: "2026-12-05T00:00:00Z",
        elapsed_seconds: 90,
      }).subtitle,
    ).toBe("Window Nov 28 – Dec 5 UTC · 7 days · took 1m 30s");
    // Half a window has no label: the subtitle does not print a dash.
    expect(
      render({
        ...bare,
        status: "done",
        window_start: null,
        elapsed_seconds: 4,
      }).subtitle,
    ).toBe("Took 4s");
    // An investigation without a recorded chat has no line about it,
    // whatever started it; a recorded chat keeps its link.
    for (const trigger of ["manual", "custom", "adhoc", "scheduled"]) {
      render({ ...bare, status: "done", trigger_type: trigger });
      expect(el.querySelector(".request-lines")).toBeNull();
      expect(el.textContent).not.toContain("No chat recorded");
    }
    render({
      ...bare,
      status: "done",
      trigger_type: "manual",
      context_id: "ctx-1",
    });
    expect(readText(el.querySelector(".request-lines"))).toBe(
      "Open the chat that started this investigation",
    );

    // Stopped near the memory limit: a warning beside whatever else shows.
    const truncated = render({
      ...bare,
      status: "done",
      counters: {
        ...(MOCK_DETAIL.counters as InvestigationCounters),
        trajectories_unread: 12,
      },
    });
    expect(truncated.calloutTone).toBe("aqua-notice-warning");
    // The notice keeps the reason and the unread count; the sentence under
    // it starts with the window, so no number of the sheet stands twice in
    // the two.
    expect(truncated.callout).toBe(
      "Part of the sample was left unread AQuA neared its memory limit: 12 trajectories were left unread.",
    );
    expect(readText(el.querySelector(".summary-sentence"))).toMatch(
      /^The window held 80 trajectories\. 40 were evaluated \(50%\)\. /,
    );
    // One count of the sample on the page: the 40 that came in and the 12
    // left unread. The tile, the pipeline and the panel of the trajectories
    // say 52 sampled, and the panel says how many of them it lists.
    expect(readText(el.querySelector("aqua-kpi-strip"))).toContain(
      "52 sampled",
    );
    expect(
      [...el.querySelectorAll("aqua-pipeline-funnel .stage-head")].map(
        readText,
      ),
    ).toContain("Sampled 65% of all trajectories 52");
    expect(readText(el.querySelector("#trajectories"))).toContain(
      "40 of the 52 sampled trajectories; 12 were left unread",
    );
    // Lost is one number: the tile and the pipeline both say 12, the
    // sample without the evaluated trajectories.
    expect(readText(el.querySelector("aqua-kpi-strip"))).toMatch(
      /Lost 12 23% of the sample · 52 sampled/,
    );
    expect(
      [...el.querySelectorAll("aqua-pipeline-funnel .aqua-chart-legend")].map(
        readText,
      ),
    ).toContain("Passed 30 Failed 10 Lost 12");
    expect(el.textContent).not.toContain("sampled trajectories were left");
    expect(truncated.h2s).toEqual([
      "Insights seen in this investigation",
      "Metrics",
    ]);
    // The counters of this record say two insights and the list has no
    // row: the block says where they went, and the metrics say none ran.
    expect(
      readText(el.querySelector("aqua-investigation-insights-section")),
    ).toBe(
      "Insights seen in this investigation 2 insights were seen in this investigation. None of them is in the list now: an insight leaves the list when it is merged or dismissed.",
    );
    // With verdicts and without a metric, the block says where the
    // verdicts come from.
    expect(readText(el)).toContain(
      "Metrics No metric was run: each trajectory was evaluated as a whole.",
    );
  });

  it("strips the retired status and page parameters on a page without an insights block", () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: ActivatedRoute,
          useValue: {
            queryParamMap: of(convertToParamMap({ status: "new", page: "3" })),
            queryParams: of({}),
          },
        },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, {
      ...MOCK_DETAIL,
      investigation_id: "inv-skipped",
      status: "skipped",
      counters: undefined,
      summary: null,
    });
    const navSpy = vi
      .spyOn(TestBed.inject(Router), "navigate")
      .mockResolvedValue(true);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-skipped");
    fixture.detectChanges();

    expect(
      (fixture.nativeElement as HTMLElement).querySelector(
        "aqua-investigation-insights-section",
      ),
    ).toBeNull();
    expect(navSpy).toHaveBeenCalledWith(
      [],
      expect.objectContaining({
        queryParams: { status: null, page: null },
        queryParamsHandling: "merge",
        replaceUrl: true,
      }),
    );
  });

  it("says that every evaluation ended in an error and prints no pass rate", () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    const allErrored: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-errors",
      metrics_passed: 0,
      metrics_failed: 0,
      metrics_errored: 0,
      summary: null,
      counters: {
        ...(MOCK_DETAIL.counters as InvestigationCounters),
        trajectories_eval_passed: 0,
        trajectories_eval_failed: 0,
        trajectories_eval_errored: 40,
        estimated_trajectories_eval_passed: 0,
        estimated_trajectories_eval_failed: 0,
        insights_created: 0,
        insights_recurring: 0,
      },
    };
    seedDetail(cache, allErrored);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-errors");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const summary = readText(el.querySelector(".summary-sentence"));
    expect(summary).toBe(
      "The window held 80 trajectories. All 40 evaluations ended in an evaluation error, so there is no pass rate.",
    );
    /** The sentence for other counters of the same investigation. */
    const readSentence = (counters: Partial<InvestigationCounters>) => {
      cache.setData(
        [...buildAgentScope(undefined), "investigation", "inv-errors"],
        {
          investigation: {
            ...allErrored,
            counters: {
              ...(allErrored.counters as InvestigationCounters),
              ...counters,
            },
          },
        },
      );
      fixture.detectChanges();
      return readText(el.querySelector(".summary-sentence"));
    };
    // A window of one trajectory is one trajectory, in every sentence.
    expect(
      readSentence({ trajectories_scanned: 1, trajectories_eval_errored: 1 }),
    ).toBe(
      "The window held 1 trajectory. The only evaluation ended in an evaluation error, so there is no pass rate.",
    );
    expect(
      readSentence({ trajectories_scanned: 1, trajectories_eval_errored: 0 }),
    ).toBe("The window held 1 trajectory. None was evaluated.");
    expect(
      readSentence({
        trajectories_scanned: 1,
        trajectories_eval_errored: 0,
        trajectories_eval_passed: 1,
      }),
    ).toBe(
      "The window held 1 trajectory. 1 was evaluated (100%). In the evaluated sample, 1 of 1 passed (100%). An estimate for all trajectories is not available.",
    );
    readSentence({});
    // No pass rate anywhere in the summary: its only percents are coverage.
    expect(summary).not.toContain("%");
    expect(summary).not.toMatch(/pass rate \d/i);
    // The pipeline shows the loss: no verdict, 40 evaluation errors.
    expect(
      [...el.querySelectorAll("aqua-pipeline-funnel .aqua-chart-legend")].map(
        readText,
      ),
    ).toContain("Lost 40 Evaluation errors 40");
    expect(el.textContent).not.toContain("NaN");
    // The two blocks stay, each with its empty sentence.
    expect([...el.querySelectorAll("h2")].map(readText)).toEqual([
      "Insights seen in this investigation",
      "Metrics",
    ]);
    expect(readText(el)).toContain(
      "No insight was seen in this investigation.",
    );
    expect(readText(el)).toContain("No metric was run.");

    // Read, and nothing sent to evaluation at all.
    cache.setData(
      [...buildAgentScope(undefined), "investigation", "inv-errors"],
      {
        investigation: {
          ...allErrored,
          counters: {
            ...(allErrored.counters as InvestigationCounters),
            trajectories_eval_errored: 0,
          },
        },
      },
    );
    fixture.detectChanges();
    expect(readText(el.querySelector(".summary-sentence"))).toBe(
      "The window held 80 trajectories. None was evaluated.",
    );
  });

  it("names the alert an investigation raised, under its summary", async () => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: createApiStub() },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, {
      ...MOCK_DETAIL,
      alert: { reason: "new_insights", count: 2 },
    });
    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-fail-001");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const readLines = () =>
      [...el.querySelectorAll(".focus-line")].map(readText);
    expect(readLines()).toEqual(["Alert raised: 2 new insights"]);

    // An investigation without an alert has no line.
    seedDetail(cache, { ...MOCK_DETAIL, alert: null });
    fixture.detectChanges();
    expect(readLines()).toEqual([]);
  });

  it("draws the share failed of a metric over the 14 days up to the investigation, when earlier days have a result", async () => {
    const api = createApiStub();
    // The day of the investigation and one day before it: 2 of 20 and
    // 10 of 20 evaluations of the metric failed.
    api.getInvestigationsPage.mockResolvedValue(
      buildPage([
        buildInvestigation("inv-fail-001", {
          summary: {
            metrics_by_name: {
              checkout_contrast: { passed: 18, failed: 2, errored: 0 },
            },
          },
        }),
        buildInvestigation("inv-earlier", {
          window_end: "2026-12-02T12:00:00Z",
          summary: {
            metrics_by_name: {
              checkout_contrast: { passed: 10, failed: 10, errored: 0 },
            },
          },
        }),
      ]),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, MOCK_DETAIL);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-fail-001");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const readHeads = () =>
      [...el.querySelectorAll('table[aria-label="Metrics"] th')].map(readText);
    // Without the list of the earlier days the table has its own columns.
    expect(readHeads()).not.toContain("Last 14 days");

    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(readHeads()).toEqual([
        "Metric",
        "Expects",
        "Pass threshold",
        "Share failed",
        "Last 14 days",
        "Passed",
        "Failed",
        "Errors",
      ]);
    });
    // The list is read once, for the finished investigations of the 14 days.
    expect(api.getInvestigationsPage).toHaveBeenCalledWith(undefined, {
      page: 1,
      pageSize: 100,
      status: ["done"],
      window: {
        start: "2026-11-21T00:00:00.000Z",
        end: "2026-12-04T23:59:59.999999Z",
      },
    });
    const lines = [
      ...el.querySelectorAll('table[aria-label="Metrics"] aqua-sparkline svg'),
    ].map((svg) => svg.getAttribute("aria-label"));
    expect(lines).toContain(
      "Last 14 days: highest 50% on Dec 2, latest 10% on Dec 4",
    );
  });

  it("shows built-in metrics without custom ones, sorts by failed share with a zero-safe formula, and folds metrics that did not run into one line", async () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);

    const api = createApiStub();
    api.getConfig.mockResolvedValue({
      config: {
        multi_turn_metrics: ["task_success"],
        single_turn_metrics: ["tool_use_quality", "trajectory_quality"],
      },
    });
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    TestBed.inject(AgentContext).refreshViewerMode();
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();

    // Built-in tallies alone: no custom metric, and no names recorded.
    const builtInOnly: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-builtin",
      summary: null,
    };
    seedDetail(cache, builtInOnly);

    const readMetricRows = (el: HTMLElement) => {
      const sheet = [...el.querySelectorAll("aqua-section-sheet")].find(
        (candidate) => readText(candidate.querySelector("h2")) === "Metrics",
      );
      return [...(sheet?.querySelectorAll("tbody tr") ?? [])].map((row) =>
        [...row.querySelectorAll("td")].map(readText),
      );
    };

    const viewer = TestBed.createComponent(InvestigationsPageComponent);
    viewer.componentRef.setInput("investigationId", "inv-builtin");
    viewer.detectChanges();
    await viewer.whenStable();
    viewer.detectChanges();
    const viewerEl = viewer.nativeElement as HTMLElement;
    // A viewer has no configuration: the row stands without the names.
    expect(readMetricRows(viewerEl)).toEqual([
      ["Built-in metrics LLM judge", "—", "—", "17%", "20", "4", "0"],
    ]);
    expect(api.getConfig).not.toHaveBeenCalled();
    viewer.destroy();

    // With access, the configuration names them.
    meta.remove();
    TestBed.inject(AgentContext).refreshViewerMode();
    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-builtin");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(readMetricRows(el)[0]?.slice(0, 2)).toEqual([
        "Built-in metrics LLM judge · 3 metrics",
        "task_success, tool_use_quality, trajectory_quality",
      ]);
    });
    expect(api.getConfig).toHaveBeenCalledTimes(1);

    // Custom metrics: most failures first by the share that failed, then by
    // the count, then by the name; a metric without outcomes divides by
    // nothing; metrics that did not run are one line.
    cache.setData(
      [...buildAgentScope(undefined), "investigation", "inv-builtin"],
      {
        investigation: {
          ...builtInOnly,
          metrics_passed: 0,
          metrics_failed: 0,
          metrics_errored: 0,
          summary: {
            metrics_by_name: {
              b_low_share: { passed: 90, failed: 10, errored: 0 },
              a_high_share: { passed: 10, failed: 9, errored: 1 },
              d_same_share_more: { passed: 20, failed: 20, errored: 0 },
              c_same_share_less: { passed: 2, failed: 2, errored: 0 },
              e_never_scored: { passed: 0, failed: 0, errored: 0 },
              bleu: { passed: 0, failed: 0, errored: 0 },
            },
            metrics_detail: {
              a_high_share: {
                kind: "judged",
                expected: "The reply is polite.",
                threshold: 0.7,
                model_modules: ["genai"],
              },
              b_low_share: { kind: "remote", threshold: 1 },
              c_same_share_less: {
                kind: "local",
                scores: { count: 4, mean: 0.5, min: 0, max: 1 },
              },
              d_same_share_more: { kind: "refused" },
              f_listed_only: { kind: "predefined" },
              bleu: {
                kind: "predefined",
                not_run: "it only parameterizes a metric computed elsewhere",
              },
              schema_conformance: {
                kind: "local",
                not_run:
                  "it sets both custom_function and custom_function_file",
              },
            },
          },
        } satisfies Investigation,
      },
    );
    fixture.detectChanges();
    expect(readMetricRows(el)).toEqual([
      ["d_same_share_more Refused", "—", "—", "50%", "20", "20", "0"],
      [
        "c_same_share_less Python, local",
        "—",
        "scores only · mean 0.50",
        "50%",
        "2",
        "2",
        "0",
      ],
      [
        // Plain text in the line under the name, not a colored note.
        "a_high_share LLM judge · calls a model",
        "The reply is polite.",
        "0.7",
        "45%",
        "10",
        "9",
        "1",
      ],
      [
        "b_low_share Python, evaluation service",
        "—",
        "1.0",
        "10%",
        "90",
        "10",
        "0",
      ],
      ["e_never_scored", "—", "—", "0%", "0", "0", "0"],
      ["f_listed_only Predefined", "—", "—", "—", "—", "—", "—"],
    ]);
    // The metrics that did not run are not rows: one line names them all.
    expect(readText(el.querySelector(".not-run-line"))).toBe(
      "Not run: bleu (it only parameterizes a metric computed elsewhere) · schema_conformance (it sets both custom_function and custom_function_file)",
    );
    // One bar per metric with outcomes, each with the text of its numbers;
    // a metric without any outcome has an empty bar, not a failed division.
    expect(
      [...el.querySelectorAll('aqua-share-bar [role="img"]')].map((bar) =>
        bar.getAttribute("aria-label"),
      ),
    ).toEqual([
      "20 of 40 failed",
      "2 of 4 failed",
      "9 of 20 failed",
      "10 of 100 failed",
      "0 of 0 failed",
    ]);
    expect(el.querySelectorAll("aqua-share-bar .part").length).toBe(4);
    expect(el.textContent).not.toContain("NaN");
    expect(el.textContent).not.toContain("--multi-turn-metric");
    // Without a built-in row the heading tip names only the order.
    const metricsSheet = () =>
      [...el.querySelectorAll("aqua-section-sheet")].find(
        (sheet) => readText(sheet.querySelector("h2")) === "Metrics",
      ) as HTMLElement;
    expect(metricsSheet().querySelector(".subtitle")).toBeNull();
    const metricsTrigger = metricsSheet().querySelector(
      "h2 .aqua-tip-trigger",
    ) as HTMLElement;
    metricsTrigger.click();
    fixture.detectChanges();
    const metricsTip = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(metricsTip).toContain(
      "40 trajectories were sent for evaluation; 40 got a verdict.",
    );
    expect(metricsTip).toContain("By share failed, highest first");
    metricsTrigger.click();
    fixture.detectChanges();

    // Only metrics that did not run: the line alone, without the header of
    // an empty table and without the rule of a last row.
    cache.setData(
      [...buildAgentScope(undefined), "investigation", "inv-builtin"],
      {
        investigation: {
          ...builtInOnly,
          metrics_passed: 0,
          metrics_failed: 0,
          metrics_errored: 0,
          summary: {
            metrics_detail: {
              bleu: {
                kind: "predefined",
                not_run: "it only parameterizes a metric computed elsewhere",
              },
            },
          },
        } satisfies Investigation,
      },
    );
    fixture.detectChanges();
    expect(metricsSheet().querySelector("table")).toBeNull();
    expect(metricsSheet().querySelector("th")).toBeNull();
    const notRun = metricsSheet().querySelector(".not-run-line");
    expect(notRun?.classList.contains("not-run-line-alone")).toBe(true);
    expect(readText(notRun)).toBe(
      "Not run: bleu (it only parameterizes a metric computed elsewhere)",
    );
  });

  it("chooses the columns of the metrics table by the width of its region, and shows Metric, Failed and Passed on a phone", () => {
    const phone = new BehaviorSubject(false);
    const reports: Array<(width: number) => void> = [];
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(
          private readonly callback: (
            entries: { contentRect: { width: number } }[],
          ) => void,
        ) {}
        // Only the components of the app report: the table of the component
        // library observes its own cells.
        observe(target: Element): void {
          if (!target.tagName.startsWith("AQUA-")) return;
          reports.push((width) => this.callback([{ contentRect: { width } }]));
        }
        disconnect(): void {}
      },
    );
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
        {
          provide: BreakpointObserver,
          useValue: {
            observe: () =>
              phone.pipe(map((matches) => ({ matches, breakpoints: {} }))),
          },
        },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, MOCK_DETAIL, MOCK_INVESTIGATION_INSIGHTS);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-fail-001");
    const el = fixture.nativeElement as HTMLElement;
    fixture.detectChanges();
    /** The headers of the metrics table in a region of the given width. */
    const readHeaders = (regionWidth: number) => {
      for (const report of reports) report(regionWidth);
      fixture.detectChanges();
      const table = el.querySelector('table[aria-label="Metrics"]');
      return [...(table?.querySelectorAll("thead th") ?? [])].map(readText);
    };
    const all = [
      "Metric",
      "Expects",
      "Pass threshold",
      "Share failed",
      "Passed",
      "Failed",
      "Errors",
    ];
    const narrow = ["Metric", "Pass threshold", "Passed", "Failed", "Errors"];
    // Which metric fails most, without a sideways scroll.
    const compact = ["Metric", "Failed", "Passed"];
    const table = () => el.querySelector('table[aria-label="Metrics"]');

    // A window of 1024px with the navigation open leaves a region of 680px:
    // the two widest columns are left out there, whatever the window is.
    expect(readHeaders(848)).toEqual(all);
    expect(readHeaders(847)).toEqual(narrow);
    expect(readHeaders(680)).toEqual(narrow);
    expect(readHeaders(520)).toEqual(narrow);
    expect(table()?.classList).not.toContain("data-table-compact");
    expect(readHeaders(519)).toEqual(compact);
    // In the compact set a long metric name may break.
    expect(table()?.classList).toContain("data-table-compact");

    phone.next(true);
    expect(readHeaders(1180)).toEqual(compact);
    vi.unstubAllGlobals();
  });

  it("says one rate once in the summary, and where counted insights went when the list has none", () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    // The whole window was read: 4 of 6 passed, and the estimate for all
    // trajectories is the same 67%. The counters say two insights were
    // seen, and the list has no row for the investigation.
    const sameRate: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-same",
      counters: {
        ...(MOCK_DETAIL.counters as InvestigationCounters),
        trajectories_scanned: 6,
        trajectories_ingested: 6,
        trajectories_ingested_partial: 0,
        trajectories_ingested_failed: 0,
        trajectories_unread: 0,
        trajectories_evaluated: 6,
        trajectories_eval_passed: 4,
        trajectories_eval_failed: 2,
        trajectories_eval_errored: 0,
        estimated_trajectories_eval_passed: 4,
        estimated_trajectories_eval_failed: 2,
        insights_created: 1,
        insights_recurring: 1,
      },
    };
    seedDetail(cache, sameRate);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-same");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const scope = buildAgentScope(undefined);
    const render = (counters: Partial<InvestigationCounters>) => {
      cache.setData([...scope, "investigation", "inv-same"], {
        investigation: {
          ...sameRate,
          counters: {
            ...(sameRate.counters as InvestigationCounters),
            ...counters,
          },
        },
      });
      fixture.detectChanges();
      return {
        summary: readText(el.querySelector(".summary-sentence")),
        insights: readText(
          el.querySelector("aqua-investigation-insights-section"),
        ),
      };
    };

    const same = render({});
    expect(same.summary).toBe(
      "The window held 6 trajectories. 6 were evaluated (100%). Pass rate 67% : 4 of 6 evaluated trajectories passed. 2 insights seen, 1 new.",
    );
    expect(same.summary.match(/67%/g)?.length).toBe(1);
    // No space stands between the rate and its colon on the screen.
    expect(
      el.querySelector(".summary-sentence")?.textContent?.replace(/\s+/g, " "),
    ).toContain("Pass rate 67%: 4 of 6 evaluated trajectories passed.");
    // The block does not contradict "2 insights seen".
    expect(same.insights).toBe(
      "Insights seen in this investigation 2 insights were seen in this investigation. None of them is in the list now: an insight leaves the list when it is merged or dismissed.",
    );

    expect(render({ insights_recurring: 0 }).insights).toBe(
      "Insights seen in this investigation 1 insight was seen in this investigation. It is not in the list now: an insight leaves the list when it is merged or dismissed.",
    );
    expect(
      render({ insights_created: 0, insights_recurring: 0 }).insights,
    ).toBe(
      "Insights seen in this investigation No insight was seen in this investigation.",
    );
    // Two rates that differ are both said, with the reason.
    expect(
      render({
        estimated_trajectories_eval_passed: 5,
        estimated_trajectories_eval_failed: 1,
      }).summary,
    ).toContain(
      "Pass rate 83% for all trajectories; in the evaluated sample, 4 of 6 passed (67%), because trajectories with risk signals are sampled more often.",
    );
  });

  it("names no agent in the insights table of an agent without sub-agents, and renders a label as markdown", () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    // Both insights belong to the observed agent itself.
    seedDetail(cache, MOCK_DETAIL, {
      insights: [
        {
          ...MOCK_INSIGHT,
          agent_id: "checkout-agent",
          label: "calls `file_expense` with an invalid category",
        },
        { ...MOCK_INSIGHT, insight_id: "ins-2", agent_id: undefined },
      ],
    });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-fail-001");
    fixture.detectChanges();
    const section = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-investigation-insights-section",
    ) as HTMLElement;

    expect([...section.querySelectorAll("thead th")].map(readText)).toEqual([
      "Insight",
      "Age",
      "Impact",
      "Diagnosis",
    ]);
    // A name in backticks is code, as in the table of the Insights page.
    expect(readText(section.querySelector("a.row-link code"))).toBe(
      "file_expense",
    );
    expect(readText(section.querySelector("a.row-link"))).toBe(
      "calls file_expense with an invalid category",
    );
  });

  it("renders quiet empty state when investigation detail is not found", async () => {
    const api = createApiStub();
    api.getInvestigation.mockRejectedValue(
      new HttpError("No investigation found with id 'missing-123'.", 404),
    );

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    TestBed.inject(QueryCache).clearForTest();

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "missing-123");
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(el.textContent).toContain("Investigation not found");
    });
    expect(el.querySelector('[role="alert"]')).toBeNull();
  });

  it("says 'not found' once, in the sheet, for an answer without an investigation", async () => {
    const api = createApiStub();
    api.getInvestigation.mockResolvedValue({});
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    TestBed.inject(QueryCache).clearForTest();

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "missing-123");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    // Before the answer the page says nothing about the investigation.
    expect(el.textContent).not.toContain("Investigation not found");

    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(
        el.querySelector("aqua-section-sheet aqua-empty-state")?.textContent,
      ).toContain("Investigation not found");
    });
    expect(el.querySelectorAll("aqua-empty-state").length).toBe(1);
  });

  it("keeps the page of an investigation and shows the failure when a refresh fails", async () => {
    const api = createApiStub();
    api.getInvestigation.mockRejectedValue(new HttpError("Bad gateway", 502));
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, { ...MOCK_DETAIL, investigation_id: "inv-kept" });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-kept");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("aqua-kpi-strip")).not.toBeNull();

    const detail = fixture.debugElement.query(
      By.directive(InvestigationDetailComponent),
    ).componentInstance as InvestigationDetailComponent;
    await detail.queryRef.refresh();
    fixture.detectChanges();
    // The block the page frame reads to announce a refresh that failed.
    const failure = el.querySelector(
      'aqua-page-frame aqua-error-state [data-kind="error"] .summary',
    );
    expect(readText(failure)).toContain("Couldn't load the investigation");
    const kept = el.querySelector("aqua-kpi-strip");
    expect(kept).not.toBeNull();
    expect(
      (failure as Element).compareDocumentPosition(kept as Element) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("leaves a panel the reader closed alone when a navigation keeps the fragment", async () => {
    const api = createApiStub();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, { ...MOCK_DETAIL, investigation_id: "inv-kept" });
    const router = TestBed.inject(Router);
    await router.navigateByUrl("/?from=a#counters");

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-kept");
    fixture.detectChanges();
    const detail = fixture.debugElement.query(
      By.directive(InvestigationDetailComponent),
    ).componentInstance as InvestigationDetailComponent;
    expect(detail.countersOpen()).toBe(true);

    detail.countersOpen.set(false);
    await router.navigateByUrl("/?from=b#counters");
    fixture.detectChanges();
    expect(detail.countersOpen()).toBe(false);
  });

  it("says 'not found' for a stored investigation that the server answers with a 404", async () => {
    const api = createApiStub();
    api.getInvestigation.mockRejectedValue(
      new HttpError(
        "No investigation with ID inv-gone exists for this agent.",
        404,
      ),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, { ...MOCK_DETAIL, investigation_id: "inv-gone" });

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-gone");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("aqua-kpi-strip")).not.toBeNull();

    const detail = fixture.debugElement.query(
      By.directive(InvestigationDetailComponent),
    ).componentInstance as InvestigationDetailComponent;
    await detail.queryRef.refresh();
    fixture.detectChanges();
    expect(detail.queryRef.data()).toBeDefined();
    expect(el.textContent).toContain("Investigation not found");
    expect(el.querySelector("aqua-kpi-strip")).toBeNull();
    expect(el.querySelector("aqua-status-display")).toBeNull();
    expect(el.querySelector("aqua-error-state")).toBeNull();
  });

  it("reads the trajectories panel again on the Refresh of the page, so a failure it shows leaves", async () => {
    const kept = { ...MOCK_DETAIL, investigation_id: "inv-kept" };
    const api = createApiStub();
    api.getInvestigation.mockResolvedValue({ investigation: kept });
    api.getInvestigationTrajectories.mockRejectedValueOnce(
      new HttpError("Bad request", 400),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, kept);

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-kept");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const detail = fixture.debugElement.query(
      By.directive(InvestigationDetailComponent),
    ).componentInstance as InvestigationDetailComponent;
    detail.trajectoriesOpen.set(true);
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(
        el.querySelector("aqua-investigation-trajectories aqua-error-state"),
      ).not.toBeNull();
    });

    detail.refresh();
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(
        el.querySelector("aqua-investigation-trajectories aqua-error-state"),
      ).toBeNull();
    });
    expect(api.getInvestigationTrajectories).toHaveBeenCalledTimes(2);
  });

  it("reads the metric trend of the day again when the open investigation settles, and not while it runs", () => {
    const running: Investigation = {
      ...MOCK_DETAIL,
      investigation_id: "inv-running",
      status: "running",
      finished_at: null,
      elapsed_seconds: null,
      progress: { stage: "evaluating", updated_at: "2026-12-04T12:01:00Z" },
    };
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: createApiStub() },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    seedDetail(cache, running);
    const scope = buildAgentScope(undefined);
    const detailKey = [...scope, "investigation", "inv-running"];
    const trendKey = buildMetricTrendKey(scope, "2026-12-04");
    const invalidated = vi.spyOn(cache, "invalidateKey");

    const fixture = TestBed.createComponent(InvestigationsPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-running");
    fixture.detectChanges();

    cache.setData(detailKey, {
      investigation: {
        ...running,
        progress: { stage: "evaluating", updated_at: "2026-12-04T12:02:00Z" },
      },
    });
    fixture.detectChanges();
    expect(invalidated).not.toHaveBeenCalledWith(trendKey);

    cache.setData(detailKey, {
      investigation: { ...MOCK_DETAIL, investigation_id: "inv-running" },
    });
    fixture.detectChanges();
    expect(invalidated).toHaveBeenCalledWith(trendKey);
  });
});
