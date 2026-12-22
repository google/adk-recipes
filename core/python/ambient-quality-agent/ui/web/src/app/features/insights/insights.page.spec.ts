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
import {
  HttpTestingController,
  provideHttpClientTesting,
  type TestRequest,
} from "@angular/common/http/testing";
import { Component } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatSnackBar } from "@angular/material/snack-bar";
import { By } from "@angular/platform-browser";
import { MatSnackBarHarness } from "@angular/material/snack-bar/testing";
import {
  provideRouter,
  Router,
  withComponentInputBinding,
} from "@angular/router";
import { RouterTestingHarness } from "@angular/router/testing";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { AgentContext } from "../../data/agent-context";
import { ChatContextsService } from "../../data/chat-contexts.service";
import type { OpenInsights } from "../../data/open-insights";
import {
  pendingDismissedInsightIds,
  resetPendingDismissedInsights,
} from "../../data/pending-dismissals";
import { QueryCache } from "../../data/query-cache";
import {
  buildOpenInsightsKey,
  buildResolvedInsightsKey,
} from "../../data/query-keys";
import {
  rememberConversation,
  resetConversationsForTest,
} from "../../lib/aqua-conversations";
import {
  buildAgentScope,
  type DailyTotals,
  type InsightDetail,
  type InsightOccurrence,
  type InsightView,
  type RootCause,
} from "../../lib/aqua-types";
import {
  buildDailyTotals,
  buildInsightDay,
} from "../../lib/__fixtures__/daily";
import { formatPickedSignal } from "../../lib/estimates";
import { provideAquaIcons } from "../../shared/icon-registry";
import {
  buildEvidenceRows,
  buildPerDayChart,
  formatImpactReportLine,
  groupEvidenceRows,
  resolveInsightState,
} from "./insight-detail-model";
import {
  formatBugReport,
  isInsightDiagnosed,
  readExampleFinding,
} from "./insight-helpers";
import { InsightsPageComponent } from "./insights.page";

@Component({
  selector: "aqua-test-stub",
  template: "<p>stub</p>",
})
class StubRouteComponent {}

/** The request day is Dec 5: Now is Dec 3 to 5, Before is Nov 30 and Dec 1. */
const TOTALS = buildDailyTotals([
  ["2026-11-30", 1],
  ["2026-12-01", 1],
  ["2026-12-03", 1],
  ["2026-12-04", 1],
  ["2026-12-05", 1],
]);

/** Recurring, diagnosed, of a sub-agent: 1.7% now, 1% before. */
const INSIGHT_A: InsightView = {
  insight_id: "ins-alpha",
  observed_agent_key: "travel_desk_agent",
  agent_id: "expense_sub_agent",
  label: "file_expense rejects missing receipt",
  refined_label: "file_expense rejects missing receipt attachment",
  status: "RECURRING",
  occurrence_count: 5,
  trajectory_count: 42,
  estimated_trajectory_count: 310,
  estimated_share: 0.084,
  impact: 320,
  last_investigation_id: "inv-100",
  last_investigation_at: "2026-12-04T18:00:00Z",
  first_seen_at: "2026-11-10T12:00:00Z",
  updated_at: "2026-12-04T18:00:00Z",
  diagnosis: "The file_expense tool fails when receipt_url is omitted.",
  has_root_cause: true,
  root_cause_context_ids: ["ctx-rc-1"],
  daily: [
    buildInsightDay("2026-12-01", 2, 20),
    buildInsightDay("2026-12-04", 5, 50),
  ],
};

/** New since Dec 4, not diagnosed: 4% over its 2 days. */
const INSIGHT_B: InsightView = {
  insight_id: "ins-beta",
  observed_agent_key: "travel_desk_agent",
  label: "book_hotel drops timezone suffix",
  status: "NEW",
  occurrence_count: 2,
  trajectory_count: 7,
  impact: 85,
  last_investigation_id: "inv-100",
  last_investigation_at: "2026-12-04T18:00:00Z",
  first_seen_at: "2026-12-04T06:00:00Z",
  updated_at: "2026-12-04T18:00:00Z",
  diagnosis: "",
  has_root_cause: false,
  daily: [buildInsightDay("2026-12-04", 7, 80)],
};

/** New since Dec 5, with an explanation but no recorded diagnosis: 1%. */
const INSIGHT_C: InsightView = {
  insight_id: "ins-gamma",
  observed_agent_key: "travel_desk_agent",
  label: "duplicate expense submission error",
  status: "NEW",
  occurrence_count: 1,
  trajectory_count: 3,
  impact: 40,
  last_investigation_id: "inv-100",
  last_investigation_at: "2026-12-05T18:00:00Z",
  first_seen_at: "2026-12-05T06:00:00Z",
  updated_at: "2026-12-05T18:00:00Z",
  diagnosis: "Duplicate expense tool failure on missing receipt.",
  has_root_cause: false,
  daily: [buildInsightDay("2026-12-05", 3, 10)],
};

const RESOLVED_D: InsightView = {
  ...INSIGHT_C,
  insight_id: "ins-delta",
  label: "quotes a superseded per-diem",
  status: "RESOLVED",
  last_investigation_at: "2026-11-12T18:00:00Z",
  resolved_at: "2026-11-26T18:00:00Z",
  daily: [],
};

const ROOT_CAUSE_A: RootCause = {
  root_cause_id: "rc-1",
  insight_id: INSIGHT_A.insight_id,
  occurrence_id: "occ-latest",
  agent_revision: "rev-42",
  context_id: "ctx-rc-1",
  summary:
    "receipt_url is validated as required before checking cash expenses.",
  edits: [
    {
      path: "agents/expense/tools.py",
      start_line: 40,
      end_line: 45,
      before: "if not receipt_url:\n    raise ValueError('missing receipt')",
      after:
        "if not receipt_url and amount > 25:\n    raise ValueError('missing receipt')",
      rationale: "Allow small cash expenses without a receipt URL.",
    },
  ],
  created_at: "2026-08-28T19:30:00Z",
};

const OCC_LATEST: InsightOccurrence = {
  occurrence_id: "occ-latest",
  investigation_id: "inv-100",
  created_at: "2026-08-28T18:00:00Z",
  diagnosis: INSIGHT_A.diagnosis,
  label: INSIGHT_A.label,
  finding_count: 3,
  trajectory_count: 3,
  trajectories_checked: 20,
  evidence_trajectory_ids: ["run-42", "case-0123456789ab"],
  console_urls: {
    "run-42": "https://console.cloud.google.com/traces/list?tid=run-42",
  },
  examples: [
    {
      trajectory_id: "run-42",
      finding: {
        trajectory_id: "run-42",
        expected_behavior: "Accept cash expenses under $25 without receipt.",
        actual_behavior: "Raised ValueError from `file_expense`.",
      },
    },
    {
      trajectory_id: "run-42",
      finding: {
        trajectory_id: "run-42",
        expected_behavior: "A second finding of the same trajectory.",
        actual_behavior: "Repeated the failing call.",
      },
    },
  ],
  sampling_signals: {
    "run-42": {
      has_error: false,
      has_abnormal_finish: false,
      has_tool_reported_error: true,
      busy_turn_tail: 0,
      cost_percentile: 0.95,
      cost_tail: 0.5,
      latency_tail: 0,
    },
  },
};

const OCC_OLDER: InsightOccurrence = {
  occurrence_id: "occ-older",
  investigation_id: "inv-099",
  created_at: "2026-08-27T12:00:00Z",
  diagnosis: INSIGHT_A.diagnosis,
  label: INSIGHT_A.label,
  finding_count: 2,
  trajectory_count: 2,
  trajectories_checked: 15,
  evidence_trajectory_ids: ["run-11"],
  console_urls: {},
  examples: [],
};

const DETAIL_A: InsightDetail = {
  insight: INSIGHT_A,
  occurrences: [OCC_LATEST, OCC_OLDER],
  root_causes: [ROOT_CAUSE_A],
  next_page_token: null,
  daily_totals: TOTALS,
};

const DETAIL_URL = "?dailyDays=31&dailyTrigger=ambient";

/** Time for a test that renders hundreds of rows, on a busy machine. */
const HEAVY_TEST_TIMEOUT_MS = 30_000;

async function flushAsync(harness?: RouterTestingHarness): Promise<void> {
  await Promise.resolve();
  await new Promise((resolve) => setTimeout(resolve, 0));
  if (harness) {
    await harness.fixture.whenStable();
    harness.detectChanges();
  }
  await Promise.resolve();
}

describe("Insights helpers", () => {
  it("formats bug report Markdown with agent, state, permalink, diagnosis, and evidence", () => {
    const report = formatBugReport({
      insight: INSIGHT_A,
      state: resolveInsightState(INSIGHT_A, TOTALS),
      impactLine: formatImpactReportLine(INSIGHT_A, TOTALS),
      occurrences: [OCC_LATEST],
      rootCause: ROOT_CAUSE_A,
      origin: "http://localhost:8080",
      agentKey: "proj__travel",
    });

    expect(report).toContain(
      "# [Bug report] file_expense rejects missing receipt attachment",
    );
    expect(report).toContain("**Observed agent:** travel_desk_agent");
    expect(report).toContain("**Sub-agent:** expense_sub_agent");
    expect(report).toContain("**State:** Recurring");
    expect(report).not.toContain("**Status:**");
    // One line says how much the insight matters, from the numbers of the
    // two tiles of its page; the lifetime sum and the count of occurrences
    // are not in the report.
    expect(report).toContain(
      "\n**Impact:** 1.7% of all trajectories in Dec 3–5 (+0.7 pts vs 1.0% in Nov 30 – Dec 1): estimated 50 of all 3,000 trajectories (5 seen in sample); estimated 70 of all 5,000 trajectories (7 seen in sample) in Nov 30 – Dec 5, 1.4%\n",
    );
    expect(report.match(/\*\*Impact:\*\*/g)).toHaveLength(1);
    expect(report).not.toContain("320");
    expect(report).not.toContain("Affected Trajectories");
    expect(report).toContain(
      "**Link:** http://localhost:8080/insights/ins-alpha?agent=proj__travel",
    );
    // The headings of the page: what the investigations saw, then the
    // diagnosis with its two parts, as the page names them.
    expect(report).toContain(
      `## What went wrong\n\n${INSIGHT_A.diagnosis}\n\n## Diagnosis\n\n**Root cause:** ${ROOT_CAUSE_A.summary}\n\n**Proposed fix:** (not run or tested)\n\n- \`agents/expense/tools.py:40-45\`: Allow small cash expenses without a receipt URL.\n`,
    );
    expect(report.match(/^## Diagnosis$/gm)).toHaveLength(1);
    expect(report).not.toContain("Recorded diagnosis");
    expect(report).toContain(
      "**Original label:** file_expense rejects missing receipt",
    );
    expect(report).not.toContain("Triage signature");
    // The evidence is of one occurrence, and its heading says of which.
    expect(report).toContain(
      "## Evidence (latest investigation, Aug 28)\n\n- **Actual:** Raised ValueError from `file_expense`.\n- **Expected:** Accept cash expenses under $25 without receipt.\n\nTrajectory IDs:\n\n- `run-42`\n",
    );
    expect(report).not.toMatch(/## Example finding|## Trajectories/);
    expect(report).not.toMatch(/Conversation|\*\*Cause:\*\*/);

    const undiagnosed = formatBugReport({
      insight: INSIGHT_B,
      state: resolveInsightState(INSIGHT_B, TOTALS),
      impactLine: formatImpactReportLine(INSIGHT_B, TOTALS),
      occurrences: [],
    });
    expect(undiagnosed).toContain(
      "## Diagnosis\n\nNot diagnosed yet: AQuA recorded what went wrong, not why it happened.\n",
    );
    // An insight without a text has no empty section.
    expect(undiagnosed).not.toContain("## What went wrong");
    expect(undiagnosed).not.toContain("Proposed fix");
    expect(undiagnosed).toContain("**State:** New");
  });

  it("gives an insight one state on its page and in the bug report, by the rule of the list", () => {
    // The status of the server says NEW; the insight was first seen before
    // the days of "Now", so the list groups it under "Recurring".
    const oldNew: InsightView = { ...INSIGHT_A, status: "NEW" };
    expect(resolveInsightState(oldNew, TOTALS)).toBe("Recurring");
    // The reverse: RECURRING on the server, first seen inside "Now".
    const youngRecurring: InsightView = { ...INSIGHT_B, status: "RECURRING" };
    expect(resolveInsightState(youngRecurring, TOTALS)).toBe("New");
    // Without a comparison window no insight is new, as in the list.
    expect(resolveInsightState(INSIGHT_B, null)).toBe("Recurring");
    expect(resolveInsightState(RESOLVED_D, TOTALS)).toBe("Resolved");
    expect(
      resolveInsightState(
        { ...INSIGHT_B, dismissed_at: "2026-12-05T10:00:00Z" } as InsightView,
        TOTALS,
      ),
    ).toBe("Dismissed");
    expect(
      resolveInsightState(
        { ...INSIGHT_B, merged_into_insight_id: "ins-alpha" } as InsightView,
        TOTALS,
      ),
    ).toBe("Merged");
    expect(
      formatBugReport({
        insight: oldNew,
        state: resolveInsightState(oldNew, TOTALS),
        impactLine: "",
        occurrences: [],
      }),
    ).toContain("**State:** Recurring");
  });

  it("decides Diagnosed by one rule for the tables, the page and the bug report", () => {
    // A loaded record alone does not make the insight diagnosed: the
    // tables count the flag, and the report agrees with them.
    const unflagged: InsightView = { ...INSIGHT_A, has_root_cause: false };
    expect(isInsightDiagnosed(unflagged)).toBe(false);
    const recordOnly = formatBugReport({
      insight: unflagged,
      state: "Recurring",
      impactLine: "",
      occurrences: [],
      rootCause: ROOT_CAUSE_A,
    });
    expect(recordOnly).toContain(
      "## Diagnosis\n\nNot diagnosed yet: AQuA recorded what went wrong, not why it happened.\n",
    );
    expect(recordOnly).not.toContain("**Root cause:**");

    // The flag without a loaded record: diagnosed, and the report says
    // that the text is missing, not that no diagnosis exists.
    expect(isInsightDiagnosed(INSIGHT_A)).toBe(true);
    const flagOnly = formatBugReport({
      insight: INSIGHT_A,
      state: "Recurring",
      impactLine: "",
      occurrences: [],
    });
    expect(flagOnly).toContain(
      "## Diagnosis\n\nA diagnosis is recorded. Its text is not loaded.\n",
    );
    expect(flagOnly).not.toContain("Not diagnosed yet");

    // A record without a root cause text keeps its proposed fix.
    const noSummary = formatBugReport({
      insight: INSIGHT_A,
      state: "Recurring",
      impactLine: "",
      occurrences: [],
      rootCause: { ...ROOT_CAUSE_A, summary: "", edits: [] },
    });
    expect(noSummary).toContain(
      "## Diagnosis\n\n**Proposed fix:** No code changes proposed.\n",
    );
  });

  it("takes the evidence of the bug report from the newest occurrence, in the order of the page", () => {
    const report = formatBugReport({
      insight: INSIGHT_A,
      state: "Recurring",
      impactLine: "",
      // The server sent the older occurrence first.
      occurrences: [OCC_OLDER, OCC_LATEST],
    });
    expect(report).toContain("## Evidence (latest investigation, Aug 28)");
    expect(report).toContain("- `run-42`");
    expect(report).not.toContain("- `run-11`");
  });

  it("reads expected and actual findings defensively", () => {
    const found = readExampleFinding({
      finding: { expected_behavior: "  Do A  ", actual_behavior: "Did B" },
    });
    expect(found).toEqual({
      expected: "Do A",
      actual: "Did B",
    });
  });

  it("draws shares as fractions, a day without an estimate as no data, and reviewed counts when no day has an estimate", () => {
    // Dec 4 has a result but no investigation a share can be taken from.
    const mixed = buildPerDayChart(
      {
        ...INSIGHT_A,
        daily: [
          buildInsightDay("2026-12-01", 2, 20),
          buildInsightDay("2026-12-04", 5, null),
          buildInsightDay("2026-12-05", 9, 2500),
        ],
      },
      buildDailyTotals([
        ["2026-11-30", 1],
        ["2026-12-01", 1],
        ["2026-12-04", 0],
        ["2026-12-05", 1],
      ]),
    );
    expect(mixed.emptyText).toBeNull();
    expect(mixed.headingTip.summary).toBe(
      "Estimated share of all trajectories of each day that show this insight, weighted from the evaluated sample.",
    );
    expect(mixed.headingTip.sections?.[0]?.rows).toEqual([
      { label: "One bar", value: "One UTC day" },
    ]);
    expect(mixed.buckets).toHaveLength(31);
    expect(mixed.buckets.at(-1)?.key).toBe("2026-12-05");
    const byDay = new Map(mixed.buckets.map((bucket) => [bucket.key, bucket]));
    expect(byDay.get("2026-12-01")?.value).toBeCloseTo(0.02);
    expect(byDay.get("2026-12-01")?.description).toBe(
      "2.0% · estimated 20 of all 1,000 trajectories (2 seen in sample)",
    );
    expect(byDay.get("2026-12-01")?.cells).toEqual([
      "2.0%",
      "20",
      "2",
      "1,000",
    ]);
    // When the rounded estimate equals the sample count, the description says
    // the count once without repeating "estimated N (N seen in sample)".
    const equalDay = buildPerDayChart(
      {
        ...INSIGHT_A,
        daily: [buildInsightDay("2026-12-05", 9, 9.24)],
      },
      {
        ...buildDailyTotals([["2026-12-05", 1]]),
        days: [
          {
            day: "2026-12-05",
            investigations: 1,
            share_investigations: 1,
            trajectories_scanned: 130,
          },
        ],
      },
    );
    expect(equalDay.buckets.at(-1)?.description).toBe(
      "7.1% · 9 seen in sample of all 130 trajectories",
    );
    expect(equalDay.buckets.at(-1)?.cells).toEqual(["7.1%", "9", "9", "130"]);
    // A real zero on a day with an estimate; no bar without one.
    expect(byDay.get("2026-11-30")).toMatchObject({
      value: 0,
      description: "not seen",
    });
    expect(byDay.get("2026-12-04")).toMatchObject({
      value: null,
      description: "no share that day",
      cells: ["—", "—", "5", "1,000"],
    });
    expect(byDay.get("2026-12-02")).toMatchObject({
      value: null,
      description: "no investigation",
    });
    // An estimate above the day's trajectories is cut at the whole.
    expect(byDay.get("2026-12-05")?.value).toBe(1);
    for (const bucket of mixed.buckets) {
      expect(bucket.value ?? 0).toBeLessThanOrEqual(1);
    }
    expect(mixed.ticks.map((tick) => tick.label)).toEqual([
      "0%",
      "33%",
      "67%",
      "100%",
    ]);
    expect(mixed.tableColumns).toEqual([
      "Impact",
      "Estimated",
      "Seen in sample",
      "All trajectories",
    ]);
    expect(mixed.restReadout.map((fact) => fact.label)).toEqual([
      "Highest",
      "Days seen",
    ]);

    // No day of Now has an estimate: every bar counts trajectories reviewed.
    const reviewed = buildPerDayChart(
      {
        ...INSIGHT_A,
        daily: [
          buildInsightDay("2026-12-01", 2, 20),
          buildInsightDay("2026-12-04", 5, null),
        ],
      },
      buildDailyTotals([
        ["2026-12-01", 1],
        ["2026-12-04", 0],
      ]),
    );
    expect(reviewed.headingTip.summary).toBe(
      "Evaluated trajectories per day that show this insight.",
    );
    expect(reviewed.headingTip.sections?.[0]?.rows).toEqual([
      { label: "One bar", value: "One UTC day" },
    ]);
    const reviewedByDay = new Map(reviewed.buckets.map((b) => [b.key, b]));
    expect(reviewedByDay.get("2026-12-04")).toMatchObject({
      value: 5,
      description: "5 evaluated",
    });
    expect(reviewedByDay.get("2026-12-01")?.value).toBe(2);
    expect(reviewed.ticks.map((tick) => tick.label)).toEqual([
      "0",
      "2",
      "4",
      "6",
    ]);
    expect(reviewed.tableColumns).toEqual(["Evaluated trajectories"]);
    expect(reviewed.restReadout[0]).toEqual({
      label: "Highest",
      value: "5 evaluated on Dec 4",
    });

    // Nothing in the 31 days, and no scheduled result at all.
    expect(
      buildPerDayChart({ ...INSIGHT_A, daily: [] }, TOTALS).emptyText,
    ).toBe("Not seen in the last 31 days.");
    expect(buildPerDayChart(INSIGHT_A, buildDailyTotals([])).emptyText).toBe(
      "Not seen in automatic investigations in the last 31 days.",
    );
    expect(buildPerDayChart(INSIGHT_A, null).emptyText).toBe(
      "Not seen in automatic investigations in the last 31 days.",
    );

    // A resolved insight says when it was last seen and when it was resolved.
    const resolved = buildPerDayChart(
      {
        ...INSIGHT_A,
        status: "RESOLVED",
        last_investigation_at: "2026-12-01T18:00:00Z",
        resolved_at: "2026-12-05T08:00:00Z",
        daily: [buildInsightDay("2026-12-01", 2, 20)],
      },
      TOTALS,
    );
    expect(resolved.restReadout).toEqual([
      { label: "Last seen", value: "Dec 1" },
      { label: "Resolved", value: "Dec 5" },
    ]);
  });

  it("lists one evidence row per trajectory, newest occurrence first, and names an occurrence recorded in chat", () => {
    const rows = buildEvidenceRows([
      // The API allows an occurrence without a time: it sorts last.
      {
        ...OCC_OLDER,
        occurrence_id: "occ-undated",
        created_at: null,
        examples: [],
        evidence_trajectory_ids: ["run-05"],
      },
      OCC_OLDER,
      OCC_LATEST,
      {
        ...OCC_OLDER,
        occurrence_id: "occ-chat",
        investigation_id: "chat-ctx-77",
        created_at: "2026-08-26T12:00:00Z",
        evidence_trajectory_ids: ["run-07"],
      },
      {
        ...OCC_OLDER,
        occurrence_id: "occ-chat-unattributed",
        investigation_id: "chat-unattributed",
        created_at: "2026-08-25T12:00:00Z",
        evidence_trajectory_ids: ["run-06"],
      },
    ]);

    expect(rows.map((row) => row.trajectoryId)).toEqual([
      "run-42",
      "case-0123456789ab",
      "run-11",
      "run-07",
      "run-06",
      "run-05",
    ]);
    expect(rows[5]?.createdAt).toBeNull();
    // The first finding of a trajectory that has two.
    expect(rows[0]).toMatchObject({
      investigationId: "inv-100",
      actual: "Raised ValueError from `file_expense`.",
      expected: "Accept cash expenses under $25 without receipt.",
    });
    expect(rows[0]?.hasFindingText).toBe(true);
    expect(rows[0]?.signals.map(formatPickedSignal)).toEqual([
      "Tool reported failure",
      "High token usage · top 5%",
    ]);
    expect(rows[1]).toMatchObject({
      actual: "No finding text was kept for this trajectory.",
      hasFindingText: false,
      expected: "",
      signals: [],
    });
    expect(rows[3]).toMatchObject({
      investigationId: null,
      recordedInChat: true,
      chatContextId: "ctx-77",
    });
    expect(rows[4]).toMatchObject({
      investigationId: null,
      recordedInChat: true,
      chatContextId: null,
    });

    // Grouping combines consecutive rows by investigation/source and keeps
    // each group's total loaded count when a slice is shown.
    const groups = groupEvidenceRows(rows.slice(0, 1), rows);
    expect(groups).toHaveLength(1);
    expect(groups[0]).toMatchObject({
      key: "inv:inv-100",
      investigationId: "inv-100",
      totalCount: 2,
    });
    expect(groups[0]?.rows).toHaveLength(1);
  });
});

describe("InsightsPageComponent", () => {
  let httpMock: HttpTestingController;
  let router: Router;
  let cache: QueryCache;
  let harness: RouterTestingHarness;
  /** True once the test created its harness: a test may create only one. */
  let harnessCreated = false;

  /** Opens a URL in a fresh instance of the page, with an empty cache. */
  async function visit(url: string): Promise<void> {
    if (harnessCreated) {
      // Leave the page first, so the next URL builds it again.
      await harness.navigateByUrl("/c");
      cache.clearForTest();
      await harness.navigateByUrl(url);
    } else {
      harness = await RouterTestingHarness.create(url);
      harnessCreated = true;
    }
  }

  beforeEach(() => {
    harnessCreated = false;
    window.localStorage.clear();
    resetConversationsForTest();

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = typeof input === "string" ? input : input.toString();
        if (url.startsWith("/api/chats")) {
          return new Response(JSON.stringify({ contexts: [] }), {
            status: 501,
          });
        }
        return new Response("{}", { status: 200 });
      }),
    );

    TestBed.configureTestingModule({
      providers: [
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        provideRouter(
          [
            { path: "insights", component: InsightsPageComponent },
            { path: "insights/:insightId", component: InsightsPageComponent },
            { path: "c", component: StubRouteComponent },
            {
              path: "investigations/:investigationId",
              component: StubRouteComponent,
            },
            {
              path: "investigations/:investigationId/trajectories/:trajectoryId",
              component: StubRouteComponent,
            },
          ],
          withComponentInputBinding(),
        ),
      ],
    });

    httpMock = TestBed.inject(HttpTestingController);
    router = TestBed.inject(Router);
    cache = TestBed.inject(QueryCache);
    cache.clearForTest();
  });

  afterEach(() => {
    vi.useRealTimers();
    TestBed.inject(MatSnackBar).dismiss();
    resetPendingDismissedInsights();
    vi.restoreAllMocks();
    for (const meta of document.querySelectorAll('meta[name="aqua-viewer"]')) {
      meta.remove();
    }
    window.localStorage.clear();
    resetConversationsForTest();
  });

  interface ApiAnswers {
    /** The open insights; each request gets the ones of its status. */
    open?: InsightView[];
    totals?: DailyTotals | null;
    resolved?: InsightView[];
    resolvedTotal?: number;
    resolvedNextToken?: string | null;
    /** The insights of a request with `investigationId`. */
    seen?: InsightView[];
  }

  /** The list requests the page made since the last flush, for assertions. */
  let listRequests: TestRequest[] = [];

  /** Answers every pending read of the list page.
   *
   * @returns The number of requests answered.
   */
  function flushApi(answers: ApiAnswers = {}): number {
    let answered = 0;
    const open = answers.open ?? [INSIGHT_A, INSIGHT_B, INSIGHT_C];
    const totals = answers.totals === undefined ? TOTALS : answers.totals;
    for (const req of httpMock.match(
      (r) => r.url === "/api/config" && r.method === "GET",
    )) {
      req.flush({ config: { insights_auto_resolve_days: 14 } });
      answered += 1;
    }
    for (const req of httpMock.match(
      (r) => r.url.startsWith("/api/investigations") && r.method === "GET",
    )) {
      req.flush({ investigations: [] });
      answered += 1;
    }
    const reqs = httpMock.match(
      (r) => r.url.startsWith("/api/insights?") && r.method === "GET",
    );
    listRequests.push(...reqs);
    answered += reqs.length;
    for (const req of reqs) {
      const params = new URLSearchParams(req.request.url.split("?")[1]);
      const status = params.get("status");
      if (params.has("investigationId")) {
        const seen = answers.seen ?? [];
        req.flush({ insights: seen, total: seen.length, daily_totals: totals });
      } else if (status === "RESOLVED" && params.get("pageSize") === "1") {
        req.flush({ insights: [], total: answers.resolvedTotal ?? 2 });
      } else if (status === "RESOLVED") {
        const resolved = answers.resolved ?? [RESOLVED_D];
        req.flush({
          insights: resolved,
          total: answers.resolvedTotal ?? 2,
          next_page_token: answers.resolvedNextToken ?? null,
        });
      } else {
        const query = params.get("q")?.toLowerCase();
        const rows = open.filter(
          (insight) =>
            insight.status === status &&
            (!query || insight.label.toLowerCase().includes(query)),
        );
        const page = Number(params.get("page") ?? "1");
        const pageSize = Number(params.get("pageSize") ?? "100");
        req.flush({
          insights: rows.slice((page - 1) * pageSize, page * pageSize),
          total: rows.length,
          daily_totals: totals,
        });
      }
    }
    return answered;
  }

  /** Lets the page read, answers it, and repeats until nothing is pending:
   *  the pages of the open insights are read one after another. */
  async function settle(answers: ApiAnswers = {}): Promise<void> {
    let quietPasses = 0;
    for (let pass = 0; pass < 30 && quietPasses < 2; pass++) {
      await flushAsync(harness);
      quietPasses = flushApi(answers) === 0 ? quietPasses + 1 : 0;
    }
    await flushAsync(harness);
  }

  async function openList(
    url = "/insights",
    answers: ApiAnswers = {},
  ): Promise<HTMLElement> {
    listRequests = [];
    await visit(url);
    await settle(answers);
    return harness.routeNativeElement as HTMLElement;
  }

  function rowHrefs(root: HTMLElement): (string | null)[] {
    return [...root.querySelectorAll("aqua-insights-table a.row-link")].map(
      (a) => a.getAttribute("href"),
    );
  }

  function groupRows(root: HTMLElement): string[] {
    return [...root.querySelectorAll(".group-heading")].map((heading) =>
      [...heading.children]
        .map((child) => child.textContent?.trim() ?? "")
        .join(" ")
        .replace(/\s+/g, " ")
        .trim(),
    );
  }

  function headerLines(root: HTMLElement): string[][] {
    const firstTable = root.querySelector("aqua-insights-table table");
    return [...(firstTable?.querySelectorAll("th") ?? [])].map((th) => {
      const lines = [...th.querySelectorAll(".head-word, .head-line")].map(
        (line) => line.textContent?.trim() ?? "",
      );
      return lines.length > 0 ? lines : [th.textContent?.trim() ?? ""];
    });
  }

  function numberCells(root: HTMLElement): string[][] {
    return [...root.querySelectorAll("aqua-insights-table tr.data-row")].map(
      (row) =>
        [...row.querySelectorAll("td.num-col")].map((cell) => {
          const pct = cell.querySelector(".impact-pct")?.textContent?.trim();
          if (pct !== undefined) return pct;
          return cell.textContent?.replace(/\s+/g, " ").trim() ?? "";
        }),
    );
  }

  it("renders open insights in two groups with Sub-agent, Age, and merged Impact, sorted by the impact", async () => {
    const root = await openList();

    expect(root.querySelector("h1")?.textContent?.trim()).toBe("Insights");
    expect(root.querySelector(".subtitle")?.textContent?.trim()).toBe(
      "3 open · 2 resolved · 2 not diagnosed",
    );

    // Every open insight is read once, with 31 days of scheduled figures.
    const openReads = listRequests
      .map((req) => new URLSearchParams(req.request.url.split("?")[1]))
      .filter((params) => params.has("dailyDays"));
    expect(openReads.map((params) => params.get("status")).sort()).toEqual([
      "NEW",
      "RECURRING",
    ]);
    for (const params of openReads) {
      expect(params.get("dailyDays")).toBe("31");
      expect(params.get("dailyTrigger")).toBe("ambient");
      expect(params.get("pageSize")).toBe("100");
    }

    expect(headerLines(root)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Last 14 days"],
      ["Impact"],
      ["Diagnosis"],
      ["Actions"],
    ]);
    expect(groupRows(root)).toEqual(["New since Dec 3 2", "Recurring 1"]);
    // Sorted by the impact inside each group; a young insight is
    // measured from its first day.
    expect(rowHrefs(root)).toEqual([
      "/insights/ins-beta",
      "/insights/ins-gamma",
      "/insights/ins-alpha",
    ]);
    expect(numberCells(root)).toEqual([["4.0%"], ["1.0%"], ["1.7%"]]);
    expect(
      [...root.querySelectorAll("aqua-insights-table .impact-cell")].map(
        (cell) => cell.getAttribute("data-trend"),
      ),
    ).toEqual(["none", "none", "up"]);

    const rows = [...root.querySelectorAll("tr.data-row")];
    // The row text is the refined label, else the label; not the diagnosis.
    expect(rows[2]?.querySelector("a.row-link")?.textContent?.trim()).toBe(
      INSIGHT_A.refined_label,
    );
    expect(rows[2]?.textContent).not.toContain(INSIGHT_A.diagnosis);
    expect(rows[2]?.querySelector("td.agent-col")?.textContent?.trim()).toBe(
      "expense_sub_agent",
    );
    expect(rows[0]?.querySelector("td.agent-col")?.textContent?.trim()).toBe(
      "travel_desk_agent",
    );
    expect(
      rows.map((row) => row.querySelector("td.age-col")?.textContent?.trim()),
    ).toEqual(["1d", "Today", "25d"]);
    expect(
      rows.map((row) =>
        Boolean(row.querySelector('[data-presentation="new-badge"]')),
      ),
    ).toEqual([true, true, false]);
    // The column "Diagnosis": the action of a row without a diagnosis, and
    // the state of a diagnosed one.
    expect(
      rows.map((row) =>
        row.querySelector("td.diagnosis-col")?.textContent?.trim(),
      ),
    ).toEqual(["Diagnose", "Diagnose", "Diagnosed"]);
    // Badges follow the link in the single-line label flex row.
    const badgeLine = rows[0]?.querySelector(".label-line");
    expect(badgeLine?.firstElementChild?.matches("a.row-link")).toBe(true);
    expect(badgeLine?.lastElementChild?.matches("aqua-status-display")).toBe(
      true,
    );
    // Single-line open rows carry no sub-line under the title.
    expect(
      root.querySelector("aqua-insights-table aqua-insight-sub-line"),
    ).toBeNull();
    // Descriptive unit caption and (i) buttons are replaced by heading and column hover cards.
    expect(root.querySelector(".unit-line")).toBeNull();
    const headingTrigger = root.querySelector(
      "h1 .aqua-tip-trigger",
    ) as HTMLElement;
    expect(headingTrigger).not.toBeNull();
    headingTrigger.click();
    harness.fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("New and recurring");
    headingTrigger.click();
    harness.fixture.detectChanges();

    // No status tabs, no sort menu, no paginator, no impact figure.
    expect(
      root.querySelector('[role="radiogroup"][aria-label="Status"]'),
    ).toBeNull();
    expect(root.querySelector("mat-paginator")).toBeNull();
    expect(root.textContent).not.toMatch(/Sort:|Root cause/i);
    expect(root.textContent).not.toContain("NaN");
  });

  it("names the first period Latest, as the table does, when the last three days have no evaluated trajectories", async () => {
    // The request day is Dec 5; the newest day with a share is Dec 1.
    const root = await openList("/insights", {
      totals: buildDailyTotals([
        ["2026-11-30", 1],
        ["2026-12-01", 1],
      ]),
    });
    const period = root.querySelector(
      '[role="radiogroup"][aria-label="Period"]',
    ) as HTMLElement;
    expect(
      [...period.querySelectorAll("button")].map((b) => b.textContent?.trim()),
    ).toEqual(["Latest", "Last 31 days"]);
  });

  it("switches the table to the last 31 days through ?period=31d, and back", async () => {
    const root = await openList();
    const period = root.querySelector(
      '[role="radiogroup"][aria-label="Period"]',
    ) as HTMLElement;
    const segment = (name: string) =>
      [...period.querySelectorAll("button")].find(
        (b) => b.textContent?.trim() === name,
      ) as HTMLButtonElement;
    expect(
      [...period.querySelectorAll("button")].map((b) => b.textContent?.trim()),
    ).toEqual(["Now", "Last 31 days"]);
    expect(segment("Now").getAttribute("aria-checked")).toBe("true");

    segment("Last 31 days").click();
    await settle();
    expect(router.url).toBe("/insights?period=31d");
    expect(segment("Last 31 days").getAttribute("aria-checked")).toBe("true");
    // The whole period, and the share now beside it: 70, 80 and 10 of the
    // 5,000 trajectories of the five result days.
    expect(headerLines(root)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Last 14 days"],
      ["Impact", "Nov 30 – Dec 5"],
      ["Now", "Dec 3–5"],
      ["Diagnosis"],
      ["Actions"],
    ]);
    expect(groupRows(root)).toEqual(["New since Dec 3 2", "Recurring 1"]);
    expect(numberCells(root)).toEqual([
      ["1.6%", "4.0%"],
      ["0.2%", "1.0%"],
      ["1.4%", "1.7%"],
    ]);

    segment("Now").click();
    await settle();
    expect(router.url).toBe("/insights");
    expect(headerLines(root)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Last 14 days"],
      ["Impact"],
      ["Diagnosis"],
      ["Actions"],
    ]);

    // The address opens the period; any other value is "Now".
    const direct = await openList("/insights?period=31d");
    expect(headerLines(direct)[4]).toEqual(["Impact", "Nov 30 – Dec 5"]);
    const other = await openList("/insights?period=7d");
    expect(headerLines(other)[4]).toEqual(["Impact"]);
    expect(other.querySelector(".unit-line")).toBeNull();
    expect(
      other
        .querySelector(
          '[role="radiogroup"][aria-label="Period"] button[aria-checked="true"]',
        )
        ?.textContent?.trim(),
    ).toBe("Now");
  });

  it("groups by sub-agent through ?group=agent, hides Group by for one sub-agent, and offers a select above eight", async () => {
    const root = await openList("/insights?agent=billing__agent");

    const group = root.querySelector(
      '[role="radiogroup"][aria-label="Group by"]',
    ) as HTMLElement;
    const segment = (name: string) =>
      [...group.querySelectorAll("button")].find(
        (b) => b.textContent?.trim() === name,
      ) as HTMLButtonElement;
    expect(
      [...group.querySelectorAll("button")].map((b) => b.textContent?.trim()),
    ).toEqual(["State", "Sub-agent"]);
    expect(segment("State").getAttribute("aria-checked")).toBe("true");

    segment("Sub-agent").click();
    await settle();
    expect(router.url).toBe("/insights?agent=billing__agent&group=agent");
    expect(segment("Sub-agent").getAttribute("aria-checked")).toBe("true");
    // One group per sub-agent, the one with the highest impact first.
    expect(groupRows(root)).toEqual([
      "billing__agent 2",
      "expense_sub_agent 1",
    ]);
    // Inside a sub-agent grouping the Sub-agent column is omitted.
    expect(root.querySelector("aqua-insights-table th.agent-col")).toBeNull();

    segment("State").click();
    await settle();
    expect(router.url).toBe("/insights?agent=billing__agent");
    expect(groupRows(root)[0]).toBe("New since Dec 3 2");
    expect(
      root.querySelector("aqua-insights-table th.agent-col"),
    ).not.toBeNull();

    // One sub-agent: Group by hides cleanly.
    const single = await openList("/insights?group=agent", {
      open: [INSIGHT_B, INSIGHT_C],
    });
    expect(
      single.querySelector('[role="radiogroup"][aria-label="Group by"]'),
    ).toBeNull();
    expect(single.querySelector("mat-select")).toBeNull();
    expect(groupRows(single)).toEqual(["New since Dec 3 2"]);
    // No open insight has a sub-agent: no Sub-agent column.
    expect(single.querySelector("aqua-insights-table th.agent-col")).toBeNull();

    // Nine sub-agents: a select filters sub-agents instead of Group by.
    const many = Array.from({ length: 9 }, (_, index) => ({
      ...INSIGHT_A,
      insight_id: `ins-agent-${index}`,
      agent_id: `sub_agent_${index}`,
    }));
    const filtered = await openList("/insights?subagent=sub_agent_4", {
      open: many,
    });
    expect(
      filtered.querySelector('[role="radiogroup"][aria-label="Group by"]'),
    ).toBeNull();
    // The select is a control of the toolbar: its label stands before it.
    const select = filtered.querySelector("mat-select");
    expect(select?.getAttribute("aria-label")).toBe("Sub-agent");
    expect(
      select
        ?.closest(".aqua-toolbar-control")
        ?.querySelector(".aqua-toolbar-label")
        ?.textContent?.trim(),
    ).toBe("Sub-agent");
    expect(rowHrefs(filtered)).toEqual(["/insights/ins-agent-4"]);
    expect(groupRows(filtered)).toEqual(["Recurring 1"]);
  });

  it("filters to the sub-agent of ?subagent= where Group by is offered, and shows the select that clears it", async () => {
    const root = await openList(
      "/insights?agent=billing__agent&subagent=expense_sub_agent",
    );

    expect(
      root.querySelector('[role="radiogroup"][aria-label="Group by"]'),
    ).not.toBeNull();
    const select = root.querySelector("mat-select");
    expect(select?.getAttribute("aria-label")).toBe("Sub-agent");
    expect(select?.textContent).toContain("expense_sub_agent");
    const shown = rowHrefs(root);
    expect(shown.length).toBe(1);

    // Without the filter the page shows every open insight and no select.
    const all = await openList("/insights?agent=billing__agent");
    expect(all.querySelector("mat-select")).toBeNull();
    expect(rowHrefs(all).length).toBe(3);
    expect(rowHrefs(all)).toContain(shown[0]);

    // A name no open insight has filters nothing.
    const unknown = await openList(
      "/insights?agent=billing__agent&subagent=no_such_agent",
    );
    expect(unknown.querySelector("mat-select")).toBeNull();
    expect(rowHrefs(unknown).length).toBe(3);
  });

  it("keeps the focus in the toolbar when All is picked in a Sub-agent select that then leaves the page", async () => {
    const root = await openList(
      "/insights?agent=billing__agent&subagent=expense_sub_agent",
    );
    const select = harness.fixture.debugElement.query(By.css("mat-select"));
    (select.nativeElement as HTMLElement).focus();
    expect(document.activeElement).toBe(select.nativeElement);

    select.triggerEventHandler("selectionChange", { value: "" });
    await settle();

    expect(router.url).toBe("/insights?agent=billing__agent");
    expect(root.querySelector("mat-select")).toBeNull();
    expect(document.activeElement).not.toBe(document.body);
    expect(
      root.querySelector(".aqua-toolbar")?.contains(document.activeElement),
    ).toBe(true);
  });

  /**
   * Opens the page of `ins-beta` with a chat about it that the server lists,
   * and deletes the chat as the chat page does. The read of the chats that
   * follows the delete stays without an answer until the returned function
   * is called, and then fails.
   */
  async function openInsightWithDeletedChat(
    insight: InsightView,
    rootCauses: RootCause[],
    check: (root: HTMLElement) => void,
  ): Promise<{ root: HTMLElement; failChats: () => void }> {
    const answerChats = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            contexts: [
              {
                context_id: "ctx-deleted",
                task_ids: ["task-1"],
                updated_at: "2026-12-04T10:00:00Z",
                title: "A chat the reader deletes",
                insight_id: "ins-beta",
              },
            ],
          }),
          { status: 200 },
        ),
    );
    vi.stubGlobal("fetch", answerChats);
    await visit("/insights/ins-beta");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-beta${DETAIL_URL}`).flush({
      insight,
      occurrences: [],
      root_causes: rootCauses,
      daily_totals: TOTALS,
    });
    await flushAsync(harness);
    const root = harness.routeNativeElement as HTMLElement;
    check(root);

    let failChats!: () => void;
    answerChats.mockImplementation(
      () =>
        new Promise<Response>((resolve) => {
          failChats = () => resolve(new Response("{}", { status: 403 }));
        }),
    );
    TestBed.inject(ChatContextsService).markDeleted("ctx-deleted");
    cache.invalidateKey(["aqua", "chats"]);
    await flushAsync(harness);
    return { root, failChats };
  }

  it("reads the chats of the server again when the page of an insight opens after the list has gone stale", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-05T12:00:00Z"));
    const countChatReads = () =>
      vi
        .mocked(fetch)
        .mock.calls.filter(([input]) => String(input).startsWith("/api/chats"))
        .length;
    // The navigation rail reads the chats when the app starts.
    TestBed.inject(ChatContextsService);
    await flushAsync();
    expect(countChatReads()).toBe(1);

    vi.setSystemTime(new Date("2026-12-05T12:01:00Z"));
    await visit("/insights/ins-beta");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-beta${DETAIL_URL}`).flush({
      insight: INSIGHT_B,
      occurrences: [],
      root_causes: [],
      daily_totals: TOTALS,
    });
    await flushAsync(harness);
    expect(countChatReads()).toBe(2);
  });

  it("does not offer Continue in chat for a chat deleted in this session while the server still lists it, also when the next read of the chats fails", async () => {
    const readButtonText = (root: HTMLElement) =>
      root
        .querySelector("aqua-diagnose-in-chat-button button")
        ?.textContent?.trim();
    const { root, failChats } = await openInsightWithDeletedChat(
      INSIGHT_B,
      [],
      (page) => expect(readButtonText(page)).toBe("Continue in chat"),
    );
    expect(readButtonText(root)).toBe("Diagnose in chat");

    // A read that fails keeps the list of the read before it.
    failChats();
    await flushAsync(harness);
    expect(readButtonText(root)).toBe("Diagnose in chat");
  });

  it("does not list or link a chat deleted in this session on the page of a diagnosed insight while the server still lists it", async () => {
    const { root, failChats } = await openInsightWithDeletedChat(
      { ...INSIGHT_B, has_root_cause: true },
      [
        {
          ...ROOT_CAUSE_A,
          insight_id: INSIGHT_B.insight_id,
          context_id: "ctx-deleted",
        },
      ],
      (page) => {
        expect(page.textContent).toContain("Chats about this insight");
        expect(page.textContent).toContain("Open the chat");
      },
    );
    expect(root.textContent).not.toContain("Chats about this insight");
    expect(root.textContent).not.toContain("Open the chat");

    failChats();
    await flushAsync(harness);
    expect(root.textContent).not.toContain("Chats about this insight");
    expect(root.textContent).not.toContain("Open the chat");
  });

  it("opens the Resolved panel for an old ?status=resolved link and strips removed parameters", async () => {
    const root = await openList(
      "/insights?status=resolved&sort=recent&page=3&day=2026-08-28&hasRootCause=true&q=expense",
    );

    // What the page does not have any more leaves the URL; the search stays.
    expect(router.url).toBe("/insights?q=expense");
    const panel = root.querySelector("mat-expansion-panel") as HTMLElement;
    expect(panel.classList.contains("mat-expanded")).toBe(true);
    expect(panel.querySelector("mat-panel-title")?.textContent?.trim()).toBe(
      "Resolved",
    );
    expect(
      panel.querySelector("mat-panel-description")?.textContent?.trim(),
    ).toBe("2 insights · no investigation saw them for 14 days");

    // The panel read its first page, newest first.
    const resolvedRead = listRequests
      .map((req) => new URLSearchParams(req.request.url.split("?")[1]))
      .find((params) => params.get("orderBy") === "recent");
    expect(resolvedRead?.get("status")).toBe("RESOLVED");
    expect(resolvedRead?.get("pageSize")).toBe("25");
    const table = panel.querySelector("table") as HTMLElement;
    expect(
      [...table.querySelectorAll("th")].map((th) => th.textContent?.trim()),
    ).toEqual(["Insight", "Sub-agent", "Last seen", "Resolved"]);
    // The columns of the open tables: the agent the open rows name, and the
    // two days as UTC days.
    expect(
      [...table.querySelectorAll("tbody td")].map((td) =>
        td.textContent?.replace(/\s+/g, " ").trim(),
      ),
    ).toEqual([
      "quotes a superseded per-diem",
      "travel_desk_agent",
      "Nov 12",
      "Nov 26",
    ]);
    // Every header has a hover card.
    expect(table.querySelectorAll("th .aqua-tip-trigger").length).toBe(4);
    expect(table.querySelector("tbody a")?.getAttribute("href")).toBe(
      "/insights/ins-delta",
    );
    expect(panel.textContent).not.toContain("Show 25 more");
  });

  it("loads the Resolved panel on first open and the next page on Show 25 more", async () => {
    const root = await openList("/insights", { resolvedTotal: 40 });
    const panel = root.querySelector("mat-expansion-panel") as HTMLElement;
    expect(panel.classList.contains("mat-expanded")).toBe(false);
    expect(
      listRequests.some((req) => req.request.url.includes("orderBy=recent")),
    ).toBe(false);

    (panel.querySelector("mat-expansion-panel-header") as HTMLElement).click();
    await settle({ resolvedTotal: 40, resolvedNextToken: "token-2" });
    expect(panel.querySelectorAll("tbody tr").length).toBe(1);

    const more = [...panel.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Show 25 more",
    ) as HTMLButtonElement;
    listRequests = [];
    more.click();
    await settle({
      resolvedTotal: 40,
      resolved: [{ ...RESOLVED_D, insight_id: "ins-epsilon" }],
    });
    const nextRead = new URLSearchParams(
      listRequests
        .find((req) => req.request.url.includes("pageToken"))
        ?.request.url.split("?")[1],
    );
    expect(nextRead.get("pageToken")).toBe("token-2");
    expect(
      [...panel.querySelectorAll("tbody a")].map((a) => a.getAttribute("href")),
    ).toEqual(["/insights/ins-delta", "/insights/ins-epsilon"]);
    expect(panel.textContent).not.toContain("Show 25 more");

    // No resolved insight: the panel is left out, also for an old link
    // that asks for it.
    const empty = await openList("/insights?status=resolved", {
      resolved: [],
      resolvedTotal: 0,
    });
    expect(empty.querySelector("mat-expansion-panel")).toBeNull();
    expect(empty.textContent).not.toContain("Resolved");
  });

  it("drops the next page of resolved insights when the list was read again meanwhile", async () => {
    const root = await openList("/insights", { resolvedTotal: 40 });
    const panel = root.querySelector("mat-expansion-panel") as HTMLElement;
    (panel.querySelector("mat-expansion-panel-header") as HTMLElement).click();
    await settle({ resolvedTotal: 40, resolvedNextToken: "token-2" });

    const more = [...panel.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Show 25 more",
    ) as HTMLButtonElement;
    more.click();
    await flushAsync(harness);
    const nextPage = httpMock.expectOne((r) => r.url.includes("pageToken"));

    // A newer first page reaches the cache while the next page is fetched.
    cache.setData(buildResolvedInsightsKey(buildAgentScope(undefined)), {
      insights: [{ ...RESOLVED_D, insight_id: "ins-zeta" }],
      total: 40,
      next_page_token: "token-9",
    });
    nextPage.flush({
      insights: [{ ...RESOLVED_D, insight_id: "ins-epsilon" }],
      total: 40,
      next_page_token: null,
    });
    await settle({ resolvedTotal: 40 });

    expect(
      [...panel.querySelectorAll("tbody a")].map((a) => a.getAttribute("href")),
    ).toEqual(["/insights/ins-zeta"]);
    expect(panel.textContent).toContain("Show 25 more");
  });

  it("keeps the selection of a merge in flight", async () => {
    const root = await openList("/insights", { open: [INSIGHT_A, INSIGHT_C] });
    (
      [...root.querySelectorAll("button")].find((b) =>
        /Merge duplicates/i.test(b.textContent ?? ""),
      ) as HTMLButtonElement
    ).click();
    harness.detectChanges();
    const checkboxes = [
      ...root.querySelectorAll<HTMLInputElement>('input[type="checkbox"]'),
    ];
    checkboxes[0]?.click();
    checkboxes[1]?.click();
    harness.detectChanges();
    // One button per selected insight; the one of the merge says "Merging…".
    const findKeepButtons = () => [
      ...root.querySelectorAll<HTMLButtonElement>("button.keep-btn"),
    ];
    expect(findKeepButtons()).toHaveLength(2);
    findKeepButtons()[0]?.click();
    await flushAsync(harness);
    const mergeReq = httpMock.expectOne((r) => r.url.endsWith("/merge"));

    // A click on a row while the merge runs changes nothing.
    checkboxes[0]?.click();
    await flushAsync(harness);
    expect(findKeepButtons()).toHaveLength(2);

    mergeReq.flush({ merged: true });
    await settle({ open: [INSIGHT_A] });
  });

  it("filters to not diagnosed through ?hasRootCause=false", async () => {
    const root = await openList();

    const chip = root.querySelector("mat-chip-option") as HTMLElement;
    expect(chip.textContent?.trim()).toBe("Not diagnosed");
    const chipBtn = chip.querySelector("button") as HTMLButtonElement;
    expect(chipBtn.getAttribute("aria-selected")).toBe("false");

    chipBtn.click();
    await settle();
    expect(router.url).toBe("/insights?hasRootCause=false");
    expect(chipBtn.getAttribute("aria-selected")).toBe("true");
    // The diagnosed insight goes, and its group with it.
    expect(rowHrefs(root)).toEqual([
      "/insights/ins-beta",
      "/insights/ins-gamma",
    ]);
    expect(groupRows(root)).toEqual(["New since Dec 3 2"]);
    // The Sub-agent column stays visible because the whole open list has a
    // sub-agent, even after the filter leaves only observed-agent rows.
    expect(
      root.querySelector("tr.data-row td.agent-col")?.textContent?.trim(),
    ).toBe("travel_desk_agent");
    // The header still counts every open insight.
    expect(root.querySelector(".subtitle")?.textContent?.trim()).toBe(
      "3 open · 2 resolved · 2 not diagnosed",
    );

    chipBtn.click();
    await settle();
    expect(router.url).toBe("/insights");
    expect(rowHrefs(root)).toHaveLength(3);

    // A link with the filter opens with the chip selected and stays there.
    const linked = await openList("/insights?hasRootCause=false");
    expect(router.url).toBe("/insights?hasRootCause=false");
    expect(
      linked
        .querySelector("mat-chip-option button")
        ?.getAttribute("aria-selected"),
    ).toBe("true");
    expect(rowHrefs(linked)).toHaveLength(2);

    // Any other value is not a filter of the page and leaves the URL.
    await openList("/insights?hasRootCause=yes");
    expect(router.url).toBe("/insights");
  });

  it("searches in the browser, says when nothing matches, and clears the filters", async () => {
    const root = await openList("/insights?q=EXPENSE");
    // The labels, the diagnosis, the sub-agent and the id are searched.
    expect(rowHrefs(root)).toEqual([
      "/insights/ins-gamma",
      "/insights/ins-alpha",
    ]);

    // A search alone has the way out "Clear search".
    const searchOnly = await openList("/insights?q=zzz");
    expect(searchOnly.textContent).toContain('No open insight matches "zzz".');
    expect(
      [...searchOnly.querySelectorAll("button")].some(
        (b) => b.textContent?.trim() === "Clear search",
      ),
    ).toBe(true);

    const none = await openList("/insights?q=zzz&hasRootCause=false");
    expect(none.textContent).toContain('No open insight matches "zzz".');
    expect(none.querySelector("aqua-insights-table")).toBeNull();
    const clear = [...none.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Clear filters",
    ) as HTMLButtonElement;
    clear.click();
    await settle();
    expect(router.url).toBe("/insights");
    expect(rowHrefs(none)).toHaveLength(3);
  });

  it("shows the rows of one investigation for ?investigationId=", async () => {
    const root = await openList("/insights?investigationId=inv-100abcdef", {
      seen: [INSIGHT_A, INSIGHT_C],
    });

    const seenRead = listRequests
      .map((req) => new URLSearchParams(req.request.url.split("?")[1]))
      .find((params) => params.has("investigationId"));
    expect(seenRead?.get("investigationId")).toBe("inv-100abcdef");
    expect(seenRead?.get("dailyDays")).toBe("31");
    expect(seenRead?.get("dailyTrigger")).toBe("ambient");
    expect(seenRead?.get("pageSize")).toBe("100");
    expect(root.textContent).toContain("Investigation inv-100a");
    expect(rowHrefs(root)).toEqual([
      "/insights/ins-gamma",
      "/insights/ins-alpha",
    ]);

    (
      root.querySelector(
        'button[aria-label="Clear investigation filter"]',
      ) as HTMLButtonElement
    ).click();
    await settle();
    expect(router.url).toBe("/insights");
    expect(rowHrefs(root)).toHaveLength(3);
  });

  it("supports merging duplicate insights and canceling merge mode", async () => {
    const root = await openList("/insights", { open: [INSIGHT_A, INSIGHT_C] });
    expect(root.querySelector(".subtitle")?.textContent).toContain("2 open");

    const mergeBtn = [...root.querySelectorAll("button")].find((b) =>
      /Merge duplicates/i.test(b.textContent ?? ""),
    ) as HTMLButtonElement;
    expect(mergeBtn).toBeDefined();

    mergeBtn.click();
    harness.detectChanges();

    const mergeRegion = root.querySelector(
      '[role="region"][aria-label="Merge duplicate insights"]',
    ) as HTMLElement;
    expect(mergeRegion).not.toBeNull();

    // Cancel exits merge mode cleanly.
    const cancelBtn = [...mergeRegion.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Cancel",
    ) as HTMLButtonElement;
    cancelBtn.click();
    harness.detectChanges();
    expect(
      root.querySelector(
        '[role="region"][aria-label="Merge duplicate insights"]',
      ),
    ).toBeNull();

    // Re-enter merge mode, select both insights, and keep INSIGHT_A.
    const mergeBtnAgain = [...root.querySelectorAll("button")].find((b) =>
      /Merge duplicates/i.test(b.textContent ?? ""),
    ) as HTMLButtonElement;
    mergeBtnAgain.click();
    harness.detectChanges();

    const checkboxes = [
      ...root.querySelectorAll<HTMLInputElement>('input[type="checkbox"]'),
    ];
    expect(checkboxes).toHaveLength(2);
    expect(
      checkboxes.map((checkbox) => checkbox.getAttribute("aria-label")),
    ).toEqual([
      `Select insight: ${INSIGHT_C.label}`,
      `Select insight: ${INSIGHT_A.refined_label}`,
    ]);
    // A row that is a choice has no link and no menu.
    expect(root.querySelector("aqua-insights-table a.row-link")).toBeNull();
    expect(
      root.querySelector('button[aria-label^="More actions:"]'),
    ).toBeNull();

    checkboxes[0]?.click();
    checkboxes[1]?.click();
    harness.detectChanges();

    const activeRegion = root.querySelector(
      '[role="region"][aria-label="Merge duplicate insights"]',
    ) as HTMLElement;
    const keepAlphaBtn = [...activeRegion.querySelectorAll("button")].find(
      (b) =>
        (b.textContent ?? "").includes("Keep:") &&
        (b.textContent ?? "").includes(INSIGHT_A.refined_label ?? ""),
    ) as HTMLButtonElement;
    expect(keepAlphaBtn).toBeDefined();
    expect(keepAlphaBtn.disabled).toBe(false);
    // The name has the space that the two parts of the button do not.
    // The button names the insight by its label, as its row does, not by
    // the text of "What went wrong".
    expect(keepAlphaBtn.getAttribute("aria-label")).toBe(
      `Keep: ${INSIGHT_A.refined_label}`,
    );
    expect(keepAlphaBtn.textContent).not.toContain(INSIGHT_A.diagnosis);
    expect(activeRegion.textContent).toContain("Choose the insight to keep:");
    expect(activeRegion.textContent).not.toContain("diagnosis");

    keepAlphaBtn.click();
    await flushAsync(harness);

    const mergeReq = httpMock.expectOne("/api/insights/ins-gamma/merge");
    expect(mergeReq.request.method).toBe("POST");
    expect(mergeReq.request.body).toEqual({ target_insight_id: "ins-alpha" });
    mergeReq.flush({ merged: true });
    await flushAsync(harness);
    // The row and the count change at once, before the list is read again.
    expect(rowHrefs(root)).toEqual(["/insights/ins-alpha"]);
    expect(root.querySelector(".subtitle")?.textContent).toContain("1 open");
    await settle({ open: [INSIGHT_A] });

    expect(
      root.querySelector(
        '[role="region"][aria-label="Merge duplicate insights"]',
      ),
    ).toBeNull();
    expect(root.textContent).not.toContain(INSIGHT_C.label);
    // Focus lands on the insight that was kept.
    expect(document.activeElement?.getAttribute("data-insight-id")).toBe(
      "ins-alpha",
    );
  });

  it("supports undoable dismiss via the row overflow menu and invalidates health/stats on commit", async () => {
    cache.setData(["aqua", "default", "health"], { verdict: "watching" });
    const invalidateSpy = vi.spyOn(cache, "invalidatePrefix");

    const root = await openList("/insights", { open: [INSIGHT_A, INSIGHT_B] });
    const menuButton = () =>
      root.querySelector(
        `button[aria-label="More actions: ${INSIGHT_B.label}"]`,
      ) as HTMLButtonElement | null;
    const triggerDismiss = async () => {
      const moreBtn = menuButton();
      expect(moreBtn).not.toBeNull();
      moreBtn?.click();
      await flushAsync(harness);

      const dismissItem = [
        ...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]'),
      ].find((b) => /Dismiss insight/i.test(b.textContent ?? ""));
      expect(dismissItem).toBeDefined();
      dismissItem?.click();
      await flushAsync(harness);
    };

    // First dismiss: the row, its group and the count go at once; Undo
    // restores them with no POST.
    await triggerDismiss();
    expect(menuButton()).toBeNull();
    expect(groupRows(root)).toEqual(["Recurring 1"]);
    expect(root.querySelector(".subtitle")?.textContent).toContain("1 open");
    expect(document.activeElement).not.toBe(document.body);

    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(
      harness.fixture,
    );
    const snackBar = await rootLoader.getHarness(MatSnackBarHarness);
    await snackBar.dismissWithAction();
    await vi.waitFor(() => {
      harness.fixture.detectChanges();
      expect(menuButton()).not.toBeNull();
    });
    expect(root.querySelector(".subtitle")?.textContent).toContain("2 open");
    httpMock.expectNone("/api/insights/ins-beta/dismiss");

    // Second dismiss: letting the snackbar expire commits the POST & invalidates.
    await triggerDismiss();
    TestBed.inject(MatSnackBar).dismiss();
    const req = await vi.waitFor(() => {
      harness.fixture.detectChanges();
      return httpMock.expectOne("/api/insights/ins-beta/dismiss");
    });
    expect(req.request.method).toBe("POST");
    req.flush({ dismissed: true });
    await settle({ open: [INSIGHT_A] });

    expect(menuButton()).toBeNull();
    for (const suffix of ["insights", "health", "stats"]) {
      expect(invalidateSpy).toHaveBeenCalledWith([
        "aqua",
        "agent",
        null,
        suffix,
      ]);
    }
  });

  it("counts an insight whose dismissal waits for its undo the same way for the Sub-agent column and for Group by", async () => {
    // One insight of a sub-agent and one of the observed agent: two agents.
    const root = await openList("/insights", { open: [INSIGHT_A, INSIGHT_B] });
    const groupButtons = () =>
      [
        ...root.querySelectorAll(
          '[role="radiogroup"][aria-label="Group by"] button',
        ),
      ].map((b) => b.textContent?.trim());
    const agentCells = () =>
      [...root.querySelectorAll("tr.data-row td.agent-col")].map((cell) =>
        cell.textContent?.trim(),
      );
    expect(groupButtons()).toEqual(["State", "Sub-agent"]);
    expect(agentCells()).toEqual(["travel_desk_agent", "expense_sub_agent"]);

    // The insight of the sub-agent goes: one agent is left, so the Sub-agent
    // column and the Group-by toggle disappear together.
    root
      .querySelector<HTMLButtonElement>(
        `button[aria-label="More actions: ${INSIGHT_A.refined_label}"]`,
      )
      ?.click();
    await flushAsync(harness);
    [...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')]
      .find((item) => /Dismiss insight/.test(item.textContent ?? ""))
      ?.click();
    await flushAsync(harness);
    expect(agentCells()).toEqual([]);
    expect(groupButtons()).toEqual([]);

    // Undo brings both back.
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(
      harness.fixture,
    );
    await (await rootLoader.getHarness(MatSnackBarHarness)).dismissWithAction();
    await vi.waitFor(() => {
      harness.fixture.detectChanges();
      expect(agentCells()).toEqual(["travel_desk_agent", "expense_sub_agent"]);
    });
    expect(groupButtons()).toEqual(["State", "Sub-agent"]);
  });

  it("navigates to /c with RCA prompt from the row overflow menu", async () => {
    const root = await openList("/insights", { open: [INSIGHT_B] });

    const moreBtn = root.querySelector(
      `button[aria-label="More actions: ${INSIGHT_B.label}"]`,
    ) as HTMLButtonElement;
    expect(moreBtn).not.toBeNull();

    moreBtn.click();
    await flushAsync(harness);

    const chatItem = [
      ...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]'),
    ].find((b) => /Diagnose in chat/i.test(b.textContent ?? ""));
    expect(chatItem).toBeDefined();

    chatItem?.click();
    await flushAsync(harness);

    expect(router.url).toContain("/c?");
    expect(router.url).toContain("insight=ins-beta");
    expect(decodeURIComponent(router.url)).toContain(
      "Diagnose insight ins-beta",
    );
  });

  it("preserves trailing spaces while typing search, restores focus on Clear search, and says why no insight is open", async () => {
    const root = await openList("/insights", { open: [] });
    // Investigations ran and found nothing: one sentence, no table header.
    expect(root.querySelector("p.aqua-empty-line")?.textContent?.trim()).toBe(
      "No open insights in 5 automatic investigations since Nov 5.",
    );
    expect(root.querySelector("aqua-empty-state")).toBeNull();
    expect(root.querySelector("aqua-insights-table")).toBeNull();
    expect(root.querySelector(".subtitle")?.textContent?.trim()).toBe(
      "0 open · 2 resolved · 0 not diagnosed",
    );
    // The Resolved panel stays; a chip that filters nothing does not.
    expect(root.querySelector("mat-expansion-panel")).not.toBeNull();
    expect(root.querySelector("mat-chip-option")).toBeNull();

    const input = root.querySelector(
      'input[aria-label="Search insights"]',
    ) as HTMLInputElement;
    expect(input).not.toBeNull();
    input.value = "file ";
    input.dispatchEvent(new Event("input"));
    harness.detectChanges();

    // After the debounce the URL has the trimmed "file"; the input keeps its
    // trailing space.
    await vi.waitFor(() => expect(router.url).toContain("q=file"), {
      timeout: 2000,
    });
    await settle({ open: [] });

    expect(router.url).toContain("q=file");
    expect(input.value).toBe("file ");

    const clearBtn = root.querySelector(
      'button[aria-label="Clear search"]',
    ) as HTMLButtonElement;
    expect(clearBtn).not.toBeNull();
    // The button has the focus when it is pressed, and it leaves the page
    // with the click: the focus goes to the field.
    clearBtn.focus();
    expect(document.activeElement).toBe(clearBtn);
    clearBtn.click();
    harness.detectChanges();
    expect(document.activeElement).toBe(input);
    expect(input.value).toBe("");

    // No scheduled result and no investigation with a verdict.
    const never = await openList("/insights", {
      open: [],
      totals: buildDailyTotals([]),
    });
    expect(never.textContent).toContain("No investigation has finished yet.");
    expect(never.textContent).not.toContain("NaN");
  });

  it(
    "shows 25 rows per group and all of them after Show all",
    async () => {
      const insights: InsightView[] = Array.from(
        { length: 200 },
        (_, index) => ({
          ...(index < 40 ? INSIGHT_B : INSIGHT_A),
          insight_id: `ins-${String(index).padStart(3, "0")}`,
          label: `Insight ${index}`,
          refined_label: undefined,
        }),
      );
      const root = await openList("/insights", { open: insights });

      // One read per 100: 40 new in one page, 160 recurring in two.
      const pages = listRequests
        .map((req) => new URLSearchParams(req.request.url.split("?")[1]))
        .filter((params) => params.has("dailyDays"))
        .map((params) => `${params.get("status")}:${params.get("page") ?? "1"}`)
        .sort();
      expect(pages).toEqual(["NEW:1", "RECURRING:1", "RECURRING:2"]);
      expect(root.querySelector(".subtitle")?.textContent).toContain(
        "200 open",
      );

      expect(groupRows(root)).toEqual(["New since Dec 3 40", "Recurring 160"]);
      expect(root.querySelectorAll("tr.data-row").length).toBe(50);
      const moreRows = [...root.querySelectorAll("tr.more-row")];
      expect(
        moreRows.map((row) => row.textContent?.replace(/\s+/g, " ").trim()),
      ).toEqual(["15 more rows · Show all 40", "135 more rows · Show all 160"]);

      moreRows[1]?.querySelector<HTMLButtonElement>("button")?.click();
      harness.detectChanges();
      expect(root.querySelectorAll("tr.data-row").length).toBe(25 + 160);
      expect(root.querySelectorAll("tr.more-row").length).toBe(1);
      expect(root.querySelector("mat-paginator")).toBeNull();
    },
    HEAVY_TEST_TIMEOUT_MS,
  );

  it(
    "says that the list is partial above 500 open insights, and searches on the server then",
    async () => {
      const insights: InsightView[] = Array.from(
        { length: 620 },
        (_, index) => ({
          ...INSIGHT_A,
          insight_id: `ins-${String(index).padStart(3, "0")}`,
          // Nine sub-agents: the page offers the select that filters to one.
          // The insight the search looks for belongs to the observed agent.
          agent_id: index === 619 ? undefined : `sub_agent_${index % 9}`,
          label: index === 619 ? "the needle" : `Insight ${index}`,
          refined_label: undefined,
        }),
      );
      const root = await openList("/insights", { open: insights });

      expect(
        [...root.querySelectorAll('[role="note"]')].map((note) =>
          note.textContent?.trim(),
        ),
      ).toEqual([
        "Showing 500 of 620 open insights. Search to find the others.",
      ]);
      // The loaded rows are a part of the list: no count of them beside the
      // total of the server.
      expect(root.querySelector(".subtitle")?.textContent?.trim()).toBe(
        "620 open · 2 resolved",
      );
      expect(root.querySelector("mat-select")).not.toBeNull();

      listRequests = [];
      await harness.navigateByUrl("/insights?q=needle");
      await settle({ open: insights });
      const searchReads = listRequests
        .map((req) => new URLSearchParams(req.request.url.split("?")[1]))
        .filter((params) => params.get("q") === "needle");
      expect(searchReads.map((params) => params.get("status")).sort()).toEqual([
        "NEW",
        "RECURRING",
      ]);
      // The match is beyond the 500 loaded rows: the server found it.
      expect(rowHrefs(root)).toEqual(["/insights/ins-619"]);
      // The match has no sub-agent, and its row still names its agent in the
      // Sub-agent column: the loaded open insights decide that, not the search.
      expect(
        root.querySelector("tr.data-row td.agent-col")?.textContent?.trim(),
      ).toBe("travel_desk_agent");
      expect(
        root
          .querySelector(
            'tr.data-row td.diagnosis-col [data-presentation="positive"]',
          )
          ?.textContent?.trim(),
      ).toBe("Diagnosed");
      // The answer of the server covers every open insight: no notice of a
      // partial list, and the match does not change the control for
      // sub-agents.
      expect(root.querySelector('[role="note"]')).toBeNull();
      expect(root.querySelector("mat-select")).not.toBeNull();
      expect(
        root.querySelector('[role="radiogroup"][aria-label="Group by"]'),
      ).toBeNull();

      // A dismissed row leaves the search result at once.
      const menu = root.querySelector<HTMLButtonElement>(
        'button[aria-label="More actions: the needle"]',
      );
      menu?.click();
      await flushAsync(harness);
      [...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')]
        .find((item) => /Dismiss insight/.test(item.textContent ?? ""))
        ?.click();
      await flushAsync(harness);
      TestBed.inject(MatSnackBar).dismiss();
      const dismissReq = await vi.waitFor(() => {
        harness.fixture.detectChanges();
        return httpMock.expectOne("/api/insights/ins-619/dismiss");
      });
      dismissReq.flush({ dismissed: true });
      await flushAsync(harness);
      expect(rowHrefs(root)).toEqual([]);
      expect(root.textContent).toContain('No open insight matches "needle".');
    },
    HEAVY_TEST_TIMEOUT_MS,
  );

  it("changes the whole table to trajectories reviewed with one notice when there is no estimate", async () => {
    const root = await openList("/insights", {
      totals: buildDailyTotals([
        ["2026-12-01", 0],
        ["2026-12-04", 0],
        ["2026-12-05", 0],
      ]),
    });

    expect(headerLines(root)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Last 14 days"],
      ["Now", "Dec 4–5 · evaluated"],
      ["Diagnosis"],
      ["Actions"],
    ]);
    // One number column: counts over windows of different length are not
    // put side by side.
    expect(numberCells(root)).toEqual([["7"], ["3"], ["5"]]);
    expect(root.querySelector(".aqua-table-note")).toBeNull();
    expect(
      root.querySelector("aqua-insights-table")?.textContent,
    ).not.toContain("%");
    const notices = [...root.querySelectorAll('[role="note"]')];
    expect(notices).toHaveLength(1);
    expect(notices[0]?.textContent?.trim()).toBe(
      "Investigations of this agent evaluate a selected set of trajectories, so the impact cannot be estimated. The table counts evaluated trajectories.",
    );
    // The notice says the unit: the line of the unit of shares is not there.
    expect(root.querySelector(".unit-line")).toBeNull();
  });

  it("shows the lifetime share in one column when no scheduled investigation has a result", async () => {
    const root = await openList("/insights", {
      open: [
        { ...INSIGHT_A, estimated_share: 0.084 },
        { ...INSIGHT_B, estimated_share: 0.2 },
      ],
      totals: buildDailyTotals([]),
    });

    expect(headerLines(root)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Impact"],
      ["Diagnosis"],
      ["Actions"],
    ]);
    expect(root.querySelector(".unit-line")).toBeNull();
    expect(numberCells(root)).toEqual([["20%"], ["8.4%"]]);
    // Without a result day there is no period to switch.
    expect(
      root.querySelector('[role="radiogroup"][aria-label="Period"]'),
    ).toBeNull();
    expect(root.textContent).toContain(
      "No automatic investigation has evaluated trajectories in the last 31 days.",
    );
    // Without the windows nothing is new: no groups, no badge.
    expect(groupRows(root)).toEqual([]);
    expect(root.querySelector('[data-presentation="new-badge"]')).toBeNull();
    expect(root.querySelector('[role="note"]')).toBeNull();
  });

  it("leaves out Before with one sentence when no earlier result exists", async () => {
    const root = await openList("/insights", {
      totals: buildDailyTotals([
        ["2026-12-04", 1],
        ["2026-12-05", 1],
      ]),
    });

    expect(headerLines(root)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Last 14 days"],
      ["Impact"],
      ["Diagnosis"],
      ["Actions"],
    ]);
    expect(root.querySelector(".unit-line")).toBeNull();
    expect(
      [...root.querySelectorAll(".aqua-table-note")].map((p) => p.textContent),
    ).toEqual([
      "No earlier days with evaluated trajectories to compare with yet.",
    ]);
    expect(numberCells(root).every((cells) => cells.length === 1)).toBe(true);
  });

  it("scopes keyboard navigation to the rows, and restores focus across merge mode", async () => {
    const root = await openList();

    // ArrowDown on a Group by segment must NOT jump focus into the rows.
    const group = root.querySelector(
      '[role="radiogroup"][aria-label="Group by"]',
    ) as HTMLElement;
    const ageBtn = group.querySelector("button") as HTMLButtonElement;
    ageBtn.focus();
    ageBtn.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true }),
    );
    harness.detectChanges();
    expect(document.activeElement).not.toBe(document.body);
    expect(document.activeElement?.classList.contains("row-link")).toBe(false);

    // ArrowDown and j move down the row links, across a group row; k and
    // ArrowUp move back; the ends do not wrap.
    const rowLinks = [
      ...root.querySelectorAll<HTMLAnchorElement>("a.row-link"),
    ];
    const press = (key: string) => {
      document.activeElement?.dispatchEvent(
        new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true }),
      );
      harness.detectChanges();
    };
    rowLinks[0]?.focus();
    press("ArrowDown");
    expect(document.activeElement).toBe(rowLinks[1]);
    press("j");
    expect(document.activeElement).toBe(rowLinks[2]);
    press("j");
    expect(document.activeElement).toBe(rowLinks[2]);
    press("k");
    expect(document.activeElement).toBe(rowLinks[1]);
    press("ArrowUp");
    press("ArrowUp");
    expect(document.activeElement).toBe(rowLinks[0]);

    // Entering merge mode focuses first checkbox; x toggles selection; Cancel returns focus to Merge duplicates.
    const mergeBtn = [...root.querySelectorAll("button")].find((b) =>
      /Merge duplicates/i.test(b.textContent ?? ""),
    ) as HTMLButtonElement;
    mergeBtn.click();
    await flushAsync(harness);

    const checkboxes = [
      ...root.querySelectorAll<HTMLInputElement>('input[type="checkbox"]'),
    ];
    expect(document.activeElement).toBe(checkboxes[0]);

    press("x");
    expect(checkboxes[0]?.checked).toBe(true);
    press("j");
    expect(document.activeElement).toBe(checkboxes[1]);

    const cancelBtn = [
      ...root.querySelectorAll<HTMLButtonElement>(
        '[role="region"][aria-label="Merge duplicate insights"] button',
      ),
    ].find((b) => b.textContent?.trim() === "Cancel");
    cancelBtn?.click();
    await flushAsync(harness);
    const restoredMergeBtn = [...root.querySelectorAll("button")].find((b) =>
      /Merge duplicates/i.test(b.textContent ?? ""),
    );
    expect(document.activeElement).toBe(restoredMergeBtn);
  });

  it("renders the impact tiles, the diagnosis block, the impact per day and evidence, and copies the bug report", async () => {
    // Only the date is replaced: the chat is five minutes old on the page.
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-05T12:00:00Z"));
    rememberConversation(
      "ctx-rc-1",
      "Diagnose expense failure",
      undefined,
      "ins-alpha",
    );
    vi.setSystemTime(new Date("2026-12-05T12:05:00Z"));
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });

    await visit("/insights/ins-alpha");
    await flushAsync(harness);

    // One read brings the per-day figures of 31 days of scheduled investigations.
    const detailReq = httpMock.expectOne(
      `/api/insights/ins-alpha${DETAIL_URL}`,
    );
    detailReq.flush(DETAIL_A);
    await flushAsync(harness);

    const root = harness.routeNativeElement as HTMLElement;
    // H1 shows the concise refined_label rather than repeating full diagnosis.
    expect(root.querySelector("h1")?.textContent?.trim()).toBe(
      INSIGHT_A.refined_label,
    );
    // The strip says the counts of the days of its impact: the header line
    // has no count.
    expect(root.querySelector(".subtitle")?.textContent?.trim()).toBe(
      "Recurring · expense_sub_agent · first seen Nov 10 · last seen Dec 4",
    );
    expect(
      [...root.querySelectorAll("h2")].map((h) => h.textContent?.trim()),
    ).toEqual(["What went wrong", "Diagnosis", "Impact per day", "Evidence"]);
    // Two tiles between the header and the sheets: the impact of the last
    // three days with its change, and the whole period.
    const strip = root.querySelector("aqua-kpi-strip") as HTMLElement;
    expect(
      strip.querySelector('[role="group"]')?.getAttribute("aria-label"),
    ).toBe("Impact of this insight");
    expect(
      [...strip.querySelectorAll(".tile")].map((tile) =>
        [".label", ".value", ".detail"].map((part) =>
          tile.querySelector(part)?.textContent?.replace(/\s+/g, " ").trim(),
        ),
      ),
    ).toEqual([
      [
        "Impact (Dec 3–5)",
        "1.7%",
        "estimated 50 of all 3,000 trajectories (5 seen in sample) · vs 1.0% in Nov 30 – Dec 1",
      ],
      [
        "Impact (last 31 days)",
        "1.4%",
        "estimated 70 of all 5,000 trajectories (7 seen in sample) · Nov 30 – Dec 5",
      ],
    ]);
    expect(
      strip.compareDocumentPosition(
        [...root.querySelectorAll("h2")][0] as Node,
      ) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    const impactTileTrigger = strip.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    expect(impactTileTrigger?.textContent?.trim()).toBe("Impact (Dec 3–5)");
    impactTileTrigger.click();
    harness.fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Weighted sampling");
    impactTileTrigger.click();
    harness.fixture.detectChanges();
    // 1.7% against 1.0%: rising failure share uses core error (red) with an arrow up.
    const change = strip.querySelector("aqua-status-display .status");
    expect([
      change?.getAttribute("data-key"),
      change?.getAttribute("data-presentation"),
      change?.textContent?.trim(),
    ]).toEqual(["up", "error", "0.7 pts"]);

    // What went wrong: the text of the investigation, in a sheet of its
    // own over the diagnosis.
    const sheets = [...root.querySelectorAll("aqua-section-sheet")];
    expect(sheets[0]?.querySelector("h2")?.textContent?.trim()).toBe(
      "What went wrong",
    );
    expect(sheets[0]?.querySelector("aqua-markdown")?.textContent?.trim()).toBe(
      INSIGHT_A.diagnosis,
    );
    // Diagnosis: the state with the mark of a diagnosed row, then the
    // newest record as two named parts in the same sheet, and closed panels.
    const cause = root.querySelector('[data-testid="root-cause-summary"]');
    expect(cause?.querySelector("dt")?.textContent?.trim()).toBe("Root cause");
    expect(cause?.querySelector("aqua-markdown")?.textContent?.trim()).toBe(
      ROOT_CAUSE_A.summary,
    );
    expect(cause?.closest("aqua-section-sheet")).toBe(sheets[1]);
    expect(
      root
        .querySelector('[data-testid="diagnosis-record"]')
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toMatch(/^Diagnosed .+ for revision rev-42 · Open the chat$/);
    const panelTitles = [...root.querySelectorAll("mat-panel-title")].map(
      (title) => title.textContent?.trim(),
    );
    expect(panelTitles).toEqual([
      "Chats about this insight",
      "Trajectories without finding text",
      "Raw insight",
    ]);
    expect(root.querySelector("mat-expansion-panel.mat-expanded")).toBeNull();
    expect(
      [...root.querySelectorAll(".thread-time")].map((time) =>
        time.textContent?.trim(),
      ),
    ).toEqual(["5m ago"]);
    const diagnosisSheet = root
      .querySelector('[data-testid="diagnosis-record"]')
      ?.closest("aqua-section-sheet");
    expect(
      diagnosisSheet
        ?.querySelector('[data-testid="diagnosis-record"] .status')
        ?.getAttribute("data-presentation"),
    ).toBe("positive");
    const changes = diagnosisSheet?.querySelector(
      '[data-testid="root-cause-changes"]',
    );
    expect(changes?.querySelector("dt")?.textContent?.trim()).toBe(
      "Proposed fix",
    );
    // A change: its reason, then its diff, which starts with its place.
    expect(
      [...(changes?.querySelector(".edit")?.children ?? [])].map((part) =>
        part.tagName.toLowerCase(),
      ),
    ).toEqual(["p", "aqua-diff"]);
    expect(changes?.querySelector(".edit-rationale")?.textContent?.trim()).toBe(
      "Allow small cash expenses without a receipt URL.",
    );
    expect(
      changes?.querySelector("aqua-diff .caption")?.textContent?.trim(),
    ).toBe("agents/expense/tools.py:40-45");
    expect(
      changes?.querySelector("aqua-diff pre")?.getAttribute("aria-label"),
    ).toBe("Proposed code change: agents/expense/tools.py:40-45");
    expect(changes?.querySelector(".part-note")?.textContent?.trim()).toBe(
      "1 code change · not run or tested",
    );
    expect(root.textContent).toContain("Diagnose expense failure");
    // A diagnosed insight has one action, on the heading line of the
    // block: "Diagnose again", which opens a new chat although the insight
    // has a chat. The chat of the record is the link of the state line.
    const diagnose = [...root.querySelectorAll("button")].filter((b) =>
      /Diagnose/.test(b.textContent ?? ""),
    );
    expect(diagnose.map((b) => b.textContent?.trim())).toEqual([
      "Diagnose again",
    ]);
    expect(diagnose[0]?.getAttribute("aria-label")).toBe(
      `Diagnose again: ${INSIGHT_A.refined_label}`,
    );
    expect(diagnose[0]?.closest(".section-header")).not.toBeNull();
    expect(diagnose[0]?.closest("aqua-section-sheet")).toBe(sheets[1]);
    expect(sheets[1]?.querySelector('button[aria-label^="Chats:"]')).toBeNull();
    expect(
      root.querySelector("aqua-page-frame .actions")?.textContent,
    ).not.toContain("Diagnose");

    // Impact per day: one bar chart over 31 days. At rest it names the highest
    // day and the days the insight was seen on, and repeats no tile.
    const chart = root.querySelector("aqua-bars-per-day-chart") as HTMLElement;
    expect(chart).not.toBeNull();
    expect(
      chart
        .querySelector(".aqua-chart-readout")
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toBe("Highest 5.0% on Dec 4 Days seen 2 of 5 days");
    const rateTrigger = [
      ...root.querySelectorAll<HTMLElement>("h2 .aqua-tip-trigger"),
    ].find((node) => node.textContent?.trim() === "Impact per day");
    expect(rateTrigger).toBeDefined();
    rateTrigger?.click();
    harness.fixture.detectChanges();
    const rateTip = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    )?.textContent;
    expect(rateTip).toContain(
      "Estimated share of all trajectories of each day that show this insight, weighted from the evaluated sample.",
    );
    expect(rateTip).toContain("One UTC day");
    rateTrigger?.click();
    harness.fixture.detectChanges();

    // Evidence: grouped by investigation in a hairline list, newest first.
    const evidence = root.querySelector(
      '[role="region"][aria-label="Evidence"]',
    ) as HTMLElement;
    expect(evidence).not.toBeNull();
    // The investigation is named once in its group header by UTC day and
    // short id in code font, with the example count beside it.
    const groupHead = evidence.querySelector(
      ".evidence-group-head",
    ) as HTMLElement;
    const investigationLink = groupHead.querySelector("a") as HTMLAnchorElement;
    expect(investigationLink.getAttribute("href")).toBe(
      "/investigations/inv-100",
    );
    // The icon says that the examples come from an investigation.
    expect(
      groupHead.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
    ).toBe("science");
    // The word the icon stands for stays in the text for a screen reader.
    expect(investigationLink.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Investigation Aug 28 · inv-100",
    );
    expect(investigationLink.querySelector(".aqua-mono")?.textContent).toBe(
      "inv-100",
    );
    expect(
      groupHead.querySelector(".evidence-group-count")?.textContent?.trim(),
    ).toBe("1");

    // Only trajectories whose finding text was kept are items in the stream.
    const items = [...evidence.querySelectorAll("li.evidence-item")];
    expect(items).toHaveLength(1);
    const firstLink = items[0]?.querySelector(
      "a.evidence-conv",
    ) as HTMLAnchorElement;
    expect(firstLink.textContent?.trim()).toBe("run-42");
    // The link carries the insight, so the trajectory can show the finding.
    expect(firstLink.getAttribute("href")).toBe(
      "/investigations/inv-100/trajectories/run-42?insight=ins-alpha",
    );
    // The pair of a finding: what the agent did, then what was expected,
    // each behind its mark.
    const readSide = (side: string): (string | undefined)[] =>
      [
        ...(items[0]?.querySelectorAll(
          `aqua-finding-pair [data-side="${side}"] > *`,
        ) ?? []),
      ].map((part) => part.textContent?.replace(/\s+/g, " ").trim());
    expect(readSide("actual")).toEqual([
      "Actual",
      "Raised ValueError from file_expense.",
    ]);
    expect(readSide("expected")).toEqual([
      "Expected",
      "Accept cash expenses under $25 without receipt.",
    ]);
    expect(
      [...(items[0]?.querySelectorAll("aqua-finding-pair mat-icon") ?? [])].map(
        (icon) => icon.getAttribute("data-mat-icon-name"),
      ),
    ).toEqual(["cancel", "check_circle"]);
    expect(
      [...(items[0]?.querySelectorAll(".signal-pill") ?? [])].map((pill) =>
        pill.textContent?.trim(),
      ),
    ).toEqual(["Tool reported failure", "High token usage · top 5%"]);

    // Additional trajectories without finding text stand in their own
    // closed expansion panel under the Evidence sheet, never inside a row.
    expect(root.textContent).not.toContain(
      "No finding text was kept for this trajectory.",
    );
    const barePanel = root.querySelector(
      ".detail-panels mat-expansion-panel.bare-panel",
    ) as HTMLElement;
    expect(barePanel).not.toBeNull();
    expect(
      barePanel.querySelector("mat-panel-title")?.textContent?.trim(),
    ).toBe("Trajectories without finding text");
    expect(
      barePanel.querySelector("mat-panel-description")?.textContent?.trim(),
    ).toBe("2 additional trajectories");
    expect(barePanel.querySelector("ul.bare-list")).toBeNull();
    (
      barePanel.querySelector("mat-expansion-panel-header") as HTMLElement
    ).click();
    harness.detectChanges();
    expect(
      [...barePanel.querySelectorAll("ul.bare-list li")].map((item) => [
        item.textContent?.replace(/\s+/g, " ").trim(),
        ...[...item.querySelectorAll("a")].map((a) => a.getAttribute("href")),
      ]),
    ).toEqual([
      [
        "…456789ab · Investigation Aug 28 · inv-100",
        "/investigations/inv-100/trajectories/case-0123456789ab?insight=ins-alpha",
        "/investigations/inv-100",
      ],
      [
        "run-11 · Investigation Aug 27 · inv-099",
        "/investigations/inv-099/trajectories/run-11?insight=ins-alpha",
        "/investigations/inv-099",
      ],
    ]);
    // The closed panels stand on the page, under the sheets: no box in a box.
    expect(
      root.querySelector("aqua-section-sheet mat-expansion-panel"),
    ).toBeNull();
    // The proposed changes are a part of the Diagnosis sheet, not a panel.
    expect(
      root.querySelectorAll(".diagnosis-panels > mat-expansion-panel"),
    ).toHaveLength(1);
    expect(
      root.querySelectorAll(".detail-panels > mat-expansion-panel"),
    ).toHaveLength(2);
    // The footer counts what the stream shows.
    expect(root.querySelector(".evidence-note")?.textContent?.trim()).toBe(
      "1 of 1 trajectory shown. Each investigation keeps up to 10 trajectories.",
    );

    // What the page does not show any more.
    expect(root.textContent).not.toMatch(
      /Latest occurrence|Earlier occurrences|Linked chat threads|RCA|impact|Undiagnosed/,
    );

    // Copy as bug report copies exact Markdown and flips button text to Copied
    const copyBtn = [...root.querySelectorAll("button")].find((b) =>
      /Copy as bug report/i.test(b.textContent ?? ""),
    ) as HTMLButtonElement;
    expect(copyBtn).toBeDefined();

    copyBtn.click();
    await flushAsync(harness);

    expect(writeText).toHaveBeenCalledTimes(1);
    const copiedMarkdown = writeText.mock.calls[0]?.[0] as string;
    expect(copiedMarkdown).toContain("# [Bug report]");
    expect(copiedMarkdown).toContain("**Observed agent:** travel_desk_agent");
    // The state of the report is the state of the subtitle of the page.
    expect(copiedMarkdown).toContain("**State:** Recurring");
    expect(root.querySelector(".subtitle")?.textContent?.trim()).toMatch(
      /^Recurring · /,
    );
    expect(copiedMarkdown).toContain("**Link:**");
    expect(copiedMarkdown).toContain("/insights/ins-alpha");
    expect(copiedMarkdown).toContain("## Diagnosis\n\n**Root cause:** ");
    expect(copiedMarkdown).toContain("**Proposed fix:** ");
    expect(copiedMarkdown).toContain(
      "## Evidence (latest investigation, Aug 28)",
    );
    expect(root.textContent).toContain("Copied");
  });

  it("reads Continue in chat when a chat about the insight exists, and offers Diagnose in a new chat in its menu", async () => {
    // Only the date is replaced: the chats are five minutes old on the page.
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-12-05T12:00:00Z"));
    rememberConversation("ctx-beta-1", "First look", undefined, "ins-beta");
    rememberConversation("ctx-beta-2", "Second look", undefined, "ins-beta");
    vi.setSystemTime(new Date("2026-12-05T12:05:00Z"));
    await visit("/insights/ins-beta");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-beta${DETAIL_URL}`).flush({
      insight: INSIGHT_B,
      occurrences: [],
      root_causes: [],
      daily_totals: TOTALS,
    });
    await flushAsync(harness);
    const root = harness.routeNativeElement as HTMLElement;
    const group = root.querySelector(
      "aqua-diagnose-in-chat-button .split-group",
    ) as HTMLElement;
    const [main, caret] = [...group.querySelectorAll("button")] as [
      HTMLButtonElement,
      HTMLButtonElement,
    ];
    // The main button opens a chat that exists, and says so: it starts no
    // diagnosis, and it carries no count in parentheses.
    expect(main.textContent?.trim()).toBe("Continue in chat");
    expect(main.getAttribute("aria-label")).toBe(
      `Continue in chat: ${INSIGHT_B.label}`,
    );
    expect(root.textContent).not.toMatch(/Diagnose in chat|\(2\)/);
    expect(caret.getAttribute("aria-label")).toBe(
      `Chats about this insight: ${INSIGHT_B.label}`,
    );

    caret.click();
    await flushAsync(harness);
    const menu = document.querySelector(".mat-mdc-menu-panel") as HTMLElement;
    expect(
      [...menu.querySelectorAll(".menu-header span")].map((part) =>
        part.textContent?.trim(),
      ),
    ).toEqual(["Chats about this insight", "2 chats"]);
    const items = [...menu.querySelectorAll("button[mat-menu-item]")];
    expect(items).toHaveLength(3);
    expect(items.at(-1)?.textContent?.trim()).toBe("Diagnose in a new chat");
    expect(menu.textContent).not.toMatch(/Start a new chat|Diagnosed/);
    // Each chat says its age.
    expect(
      [...menu.querySelectorAll(".menu-item-meta")].map((meta) =>
        meta.textContent?.trim(),
      ),
    ).toEqual(["5m ago", "5m ago"]);

    main.click();
    await flushAsync(harness);
    expect(router.url).toMatch(/^\/c\?id=ctx-beta-[12]$/);
  });

  it("shows the two diagnosis states, with and without a text of the investigation", async () => {
    const openDetail = async (id: string, detail: InsightDetail) => {
      await visit(`/insights/${id}`);
      await flushAsync(harness);
      httpMock.expectOne(`/api/insights/${id}${DETAIL_URL}`).flush(detail);
      await flushAsync(harness);
      return harness.routeNativeElement as HTMLElement;
    };
    const diagnoseButtons = (root: HTMLElement) =>
      [...root.querySelectorAll("button")].filter((b) =>
        /Diagnose in chat/.test(b.textContent ?? ""),
      );
    const headings = (root: HTMLElement) =>
      [...root.querySelectorAll("h2")].map((h) => h.textContent?.trim());

    // Nothing recorded: one neutral banner with the action.
    const none = await openDetail("ins-beta", {
      insight: INSIGHT_B,
      occurrences: [{ ...OCC_OLDER, diagnosis: "" }],
      root_causes: [],
      daily_totals: TOTALS,
    });
    const banner = none.querySelector('[role="note"]') as HTMLElement;
    expect(banner.querySelector(".aqua-notice-title")?.textContent).toBe(
      "Not diagnosed yet",
    );
    // Beside the action, what it does and what it leaves alone.
    expect(
      banner
        .querySelector(".aqua-notice-body")
        ?.textContent?.replace(/\s+/g, " ")
        .trim(),
    ).toBe(
      "AQuA recorded what went wrong, not why it happened. A diagnosis reads the source code of the agent and the trajectories behind the insight, names the root cause and proposes a fix. It changes nothing in the agent.",
    );
    expect(diagnoseButtons(none)).toHaveLength(1);
    expect(banner.contains(diagnoseButtons(none)[0] as Node)).toBe(true);
    expect(none.querySelector(".subtitle")?.textContent?.trim()).toBe(
      "New · travel_desk_agent · first seen Dec 4 · last seen Dec 4",
    );

    expect(headings(none)[0]).toBe("Diagnosis");

    // A text of the investigation is what went wrong, not the cause: it
    // has its own sheet, and the block says the same as without it.
    const explained = await openDetail("ins-gamma", {
      insight: INSIGHT_C,
      occurrences: [],
      root_causes: [],
      daily_totals: TOTALS,
    });
    expect(headings(explained).slice(0, 2)).toEqual([
      "What went wrong",
      "Diagnosis",
    ]);
    const explainedSheets = [
      ...explained.querySelectorAll("aqua-section-sheet"),
    ];
    expect(
      explainedSheets[0]?.querySelector("aqua-markdown")?.textContent?.trim(),
    ).toBe(INSIGHT_C.diagnosis);
    const explainedBanner = explainedSheets[1]?.querySelector(
      '[role="note"]',
    ) as HTMLElement;
    expect(
      explainedBanner.querySelector(".aqua-notice-title")?.textContent,
    ).toBe("Not diagnosed yet");
    expect(explainedBanner.textContent).toContain(
      "It changes nothing in the agent.",
    );
    expect(explainedBanner.textContent).not.toContain(INSIGHT_C.diagnosis);
    expect(diagnoseButtons(explained)).toHaveLength(1);
    expect(
      explainedBanner.contains(diagnoseButtons(explained)[0] as Node),
    ).toBe(true);
    expect(
      explained.querySelector("mat-panel-title")?.textContent?.trim(),
    ).toBe("Raw insight");
    expect(explained.textContent).toContain(
      "No trajectory was kept as evidence for this insight.",
    );

    // A recorded diagnosis: the newest record, the earlier ones in a panel.
    const diagnosed = await openDetail("ins-alpha", {
      ...DETAIL_A,
      root_causes: [
        ROOT_CAUSE_A,
        {
          ...ROOT_CAUSE_A,
          root_cause_id: "rc-0",
          context_id: undefined,
          summary: "An earlier guess.",
          created_at: "2026-08-20T10:00:00Z",
        },
      ],
      next_page_token: "more",
    });
    expect(diagnosed.textContent).toContain(ROOT_CAUSE_A.summary);
    expect(diagnosed.querySelector('[role="note"]')).toBeNull();
    expect(
      [...diagnosed.querySelectorAll("mat-panel-title")].map((title) =>
        title.textContent?.trim(),
      ),
    ).toEqual([
      "Earlier diagnoses",
      "Chats about this insight",
      "Trajectories without finding text",
      "Raw insight",
    ]);
    // The count of a panel is the note after its title.
    const panelNotes = [
      ...diagnosed.querySelectorAll("mat-panel-description"),
    ].map((note) => note.textContent?.replace(/\s+/g, " ").trim());
    expect(panelNotes).toContain("1 diagnosis");
    expect(panelNotes).toContain("1 chat");
    expect(diagnoseButtons(diagnosed)).toHaveLength(0);
    expect(diagnosed.textContent).toContain("Diagnose again");
    // The response has a next page: the note says so.
    expect(diagnosed.querySelector(".evidence-note")?.textContent).toContain(
      "Older trajectories are not loaded.",
    );
  });

  it("calls an insight New by the rule of the tables, not by its status, and diagnosed only when the insight says so", async () => {
    const openDetail = async (id: string, detail: InsightDetail) => {
      await visit(`/insights/${id}`);
      await flushAsync(harness);
      httpMock.expectOne(`/api/insights/${id}${DETAIL_URL}`).flush(detail);
      await flushAsync(harness);
      return harness.routeNativeElement as HTMLElement;
    };
    const subtitle = (root: HTMLElement) =>
      root.querySelector(".subtitle")?.textContent?.trim() ?? "";
    const base = { occurrences: [], root_causes: [], daily_totals: TOTALS };

    // Recurring for the server, first seen inside Now: "New" as in the list.
    const recurring = await openDetail("ins-recurring", {
      ...base,
      insight: {
        ...INSIGHT_B,
        insight_id: "ins-recurring",
        status: "RECURRING",
        first_seen_at: "2026-12-04T06:00:00Z",
      },
    });
    expect(subtitle(recurring)).toMatch(/^New · travel_desk_agent · /);

    // Status NEW, seen once three weeks ago: "Recurring", as its group in
    // the list.
    const old = await openDetail("ins-old", {
      ...base,
      insight: {
        ...INSIGHT_B,
        insight_id: "ins-old",
        first_seen_at: "2026-11-12T06:00:00Z",
      },
    });
    expect(subtitle(old)).toMatch(
      /^Recurring · travel_desk_agent · first seen Nov 12/,
    );

    // Without a comparison window nothing is "New".
    const unwindowed = await openDetail("ins-unwindowed", {
      ...base,
      daily_totals: null,
      insight: { ...INSIGHT_B, insight_id: "ins-unwindowed" },
    });
    expect(subtitle(unwindowed)).toMatch(/^Recurring · travel_desk_agent · /);

    // A record alone does not make the insight diagnosed: the tables count
    // `has_root_cause`, and the page agrees with them.
    const recordOnly = await openDetail("ins-record-only", {
      ...base,
      root_causes: [{ ...ROOT_CAUSE_A, insight_id: "ins-record-only" }],
      insight: { ...INSIGHT_B, insight_id: "ins-record-only" },
    });
    expect(recordOnly.textContent).toContain("Not diagnosed yet");
    expect(recordOnly.querySelector(".diagnosis-panels")).toBeNull();

    // Without a strip (here: no result day) the header line keeps the
    // counts over the lifetime. An estimate equal to the count of reviewed
    // trajectories adds no number, and a missing one neither: the subtitle
    // ends with the count.
    const reviewed = INSIGHT_B.trajectory_count;
    const noStrip = { ...base, daily_totals: null };
    const equal = await openDetail("ins-equal", {
      ...noStrip,
      insight: {
        ...INSIGHT_B,
        insight_id: "ins-equal",
        estimated_trajectory_count: reviewed,
      },
    });
    expect(subtitle(equal)).toMatch(/ trajector(?:y|ies) seen in sample$/);
    expect(equal.querySelector("aqua-kpi-strip")).toBeNull();
    const missing = await openDetail("ins-no-estimate", {
      ...noStrip,
      insight: {
        ...INSIGHT_B,
        insight_id: "ins-no-estimate",
        estimated_trajectory_count: null,
      },
    });
    expect(subtitle(missing)).toMatch(/ trajector(?:y|ies) seen in sample$/);
    const larger = await openDetail("ins-larger", {
      ...noStrip,
      insight: {
        ...INSIGHT_B,
        insight_id: "ins-larger",
        estimated_trajectory_count: reviewed + 30,
      },
    });
    expect(subtitle(larger)).toMatch(
      / seen in sample, estimated \d+ across all trajectories$/,
    );
  });

  it("shows no strip and keeps the counts in the header line when no scheduled investigation has a result", async () => {
    // The insight has a share over its lifetime, which the table of this
    // state prints under "Impact" and "All time": its page shows no impact.
    expect(INSIGHT_A.estimated_share).not.toBeNull();
    for (const [index, totals] of [null, buildDailyTotals([])].entries()) {
      const id = `ins-no-window-${index}`;
      await visit(`/insights/${id}`);
      await flushAsync(harness);
      httpMock.expectOne(`/api/insights/${id}${DETAIL_URL}`).flush({
        ...DETAIL_A,
        insight: { ...INSIGHT_A, insight_id: id },
        daily_totals: totals,
      });
      await flushAsync(harness);
      const root = harness.routeNativeElement as HTMLElement;
      expect(root.querySelector("aqua-kpi-strip")).toBeNull();
      expect(root.querySelector(".subtitle")?.textContent?.trim()).toBe(
        "Recurring · expense_sub_agent · first seen Nov 10 · last seen Dec 4 · 42 trajectories seen in sample, estimated 310 across all trajectories",
      );
      expect(
        [...root.querySelectorAll("h2")].map((h) => h.textContent?.trim())[0],
      ).toBe("What went wrong");
    }
  });

  it("takes a dismissed insight out of the cached list before the mark that hides it is cleared", async () => {
    await visit("/insights/ins-alpha");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-alpha${DETAIL_URL}`).flush(DETAIL_A);
    await flushAsync(harness);
    const root = harness.routeNativeElement as HTMLElement;
    // The Insights list was read before: its entry holds the insight.
    const openKey = buildOpenInsightsKey(buildAgentScope(undefined));
    cache.setData<OpenInsights>(openKey, {
      insights: [INSIGHT_A, INSIGHT_B],
      total: 2,
      daily_totals: TOTALS,
      truncated: false,
    });

    root
      .querySelector<HTMLButtonElement>('button[aria-label="More actions"]')
      ?.click();
    await flushAsync(harness);
    [...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')]
      .find((item) => /Dismiss insight/.test(item.textContent ?? ""))
      ?.click();
    await flushAsync(harness);
    expect(pendingDismissedInsightIds().has("ins-alpha")).toBe(true);

    // The undo expires: the dismissal is sent.
    TestBed.inject(MatSnackBar).dismiss();
    const req = await vi.waitFor(() => {
      harness.detectChanges();
      return httpMock.expectOne("/api/insights/ins-alpha/dismiss");
    });
    req.flush({ dismissed: true });
    await flushAsync(harness);

    // The mark is cleared, and no read of the list has been answered yet:
    // the cached list must already be without the insight, or the row would
    // come back until the answer arrives.
    expect(pendingDismissedInsightIds().has("ins-alpha")).toBe(false);
    const cached = cache.getData<OpenInsights>(openKey);
    expect(cached?.insights.map((insight) => insight.insight_id)).toEqual([
      INSIGHT_B.insight_id,
    ]);
    expect(cached?.total).toBe(1);
    for (const pending of httpMock.match(() => true)) pending.flush({});
  });

  it("names the destination in the back link, also for an insight opened from an investigation", async () => {
    // The link that opened the page recorded where it came from.
    const previous = history.state;
    history.replaceState(
      { listHref: "/investigations/inv-100?agent=travel_desk_agent" },
      "",
    );
    await visit("/insights/ins-alpha");
    await flushAsync(harness);
    history.replaceState(previous, "");
    const root = harness.routeNativeElement as HTMLElement;
    const back = root.querySelector("a.back-link");
    expect(back?.textContent?.trim()).toBe("Investigation");
    expect(back?.getAttribute("href")).toBe(
      "/investigations/inv-100?agent=travel_desk_agent",
    );
    httpMock.match(() => true);
  });

  it("folds the evidence after five examples, shows signals only on rows that have them, and moves bare trajectories into a panel below", async () => {
    await visit("/insights/ins-alpha");
    await flushAsync(harness);
    const withText = Array.from({ length: 14 }, (_, index) => `run-${index}`);
    httpMock.expectOne(`/api/insights/ins-alpha${DETAIL_URL}`).flush({
      ...DETAIL_A,
      occurrences: [
        {
          ...OCC_OLDER,
          examples: withText.map((id) => ({
            trajectory_id: id,
            finding: {
              trajectory_id: id,
              expected_behavior: "",
              actual_behavior: `What ${id} did.`,
            },
          })),
          evidence_trajectory_ids: [...withText, "bare-1", "bare-2", "bare-3"],
          sampling_signals: {
            "run-0": { ...OCC_LATEST.sampling_signals?.["run-42"] },
          },
        },
      ],
    });
    await flushAsync(harness);
    const root = harness.routeNativeElement as HTMLElement;

    const evidence = root.querySelector(
      '[role="region"][aria-label="Evidence"]',
    ) as HTMLElement;
    expect(evidence.querySelectorAll("li.evidence-item")).toHaveLength(5);
    expect(
      evidence.querySelector(".evidence-group-count")?.textContent?.trim(),
    ).toBe("14");
    // Only the row with signals prints signal badges; clean rows print none.
    const items = [...evidence.querySelectorAll("li.evidence-item")];
    expect(
      [...(items[0]?.querySelectorAll(".signal-pill") ?? [])].map((pill) =>
        pill.textContent?.trim(),
      ),
    ).toEqual(["Tool reported failure", "High token usage · top 5%"]);
    expect(items[1]?.querySelector(".evidence-signals")).toBeNull();

    const note = () =>
      root.querySelector(".evidence-note")?.textContent?.trim();
    expect(note()).toBe(
      "5 of 14 trajectories shown. Each investigation keeps up to 10 trajectories.",
    );
    expect(
      root
        .querySelector(".bare-panel mat-panel-description")
        ?.textContent?.trim(),
    ).toBe("3 additional trajectories");

    const showAll = [...root.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Show all 14",
    ) as HTMLButtonElement;
    showAll.click();
    harness.detectChanges();
    expect(evidence.querySelectorAll("li.evidence-item")).toHaveLength(14);
    expect(
      evidence.querySelector(".evidence-group-count")?.textContent?.trim(),
    ).toBe("14");
    expect(note()).toBe(
      "14 of 14 trajectories shown. Each investigation keeps up to 10 trajectories.",
    );
    expect(root.textContent).not.toContain("Show all 14");
  });

  it("counts the trajectories inside the sheet when no finding text was kept", async () => {
    await visit("/insights/ins-alpha");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-alpha${DETAIL_URL}`).flush({
      ...DETAIL_A,
      occurrences: [OCC_OLDER],
    });
    await flushAsync(harness);
    const root = harness.routeNativeElement as HTMLElement;
    expect(
      root.querySelector('[role="region"][aria-label="Evidence"]'),
    ).toBeNull();
    expect(root.querySelector(".bare-panel")).toBeNull();
    expect(
      root.querySelector(".evidence-bare .fold-summary")?.textContent?.trim(),
    ).toBe("1 trajectory shows this insight; no finding text was kept for it.");
    const showBare = root.querySelector(
      ".evidence-bare button",
    ) as HTMLButtonElement;
    expect(showBare.getAttribute("aria-expanded")).toBe("false");
    showBare.focus();
    showBare.click();
    harness.detectChanges();
    expect(showBare.textContent?.trim()).toBe("Hide");
    expect(showBare.getAttribute("aria-expanded")).toBe("true");
    expect(document.activeElement).toBe(showBare);
    expect(
      root.querySelector(".evidence-bare ul.bare-list")?.textContent,
    ).toContain("run-11");
    expect(root.querySelector(".evidence-note")?.textContent?.trim()).toBe(
      "Each investigation keeps up to 10 trajectories.",
    );
  });

  it("renders quiet empty state instead of error alert for HTTP 404 and backend not-found payloads", async () => {
    await visit("/insights/ins-missing");
    await flushAsync(harness);

    httpMock
      .expectOne(`/api/insights/ins-missing${DETAIL_URL}`)
      .flush({ error: "No insight found with id 'ins-missing'." });
    await flushAsync(harness);

    const root = harness.routeNativeElement as HTMLElement;
    expect(root.textContent).toContain("Insight not found");
    expect(root.querySelector('[role="alert"]')).toBeNull();

    await harness.navigateByUrl("/insights/ins-missing-404");
    await flushAsync(harness);
    httpMock
      .expectOne(`/api/insights/ins-missing-404${DETAIL_URL}`)
      .flush({ detail: "Not found" }, { status: 404, statusText: "Not Found" });
    await flushAsync(harness);

    const root404 = harness.routeNativeElement as HTMLElement;
    expect(root404.textContent).toContain("Insight not found");
    expect(root404.querySelector('[role="alert"]')).toBeNull();

    // The sentence the dashboard server writes for an empty answer.
    await harness.navigateByUrl("/insights/ins-absent");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-absent${DETAIL_URL}`).flush({
      error: "No insight with ID ins-absent exists for this agent.",
    });
    await flushAsync(harness);

    const rootAbsent = harness.routeNativeElement as HTMLElement;
    expect(rootAbsent.textContent).toContain("Insight not found");
    expect(rootAbsent.querySelector('[role="alert"]')).toBeNull();
  });

  it("takes What went wrong from the newest occurrence when the server sends an older one first", async () => {
    await visit("/insights/ins-alpha");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-alpha${DETAIL_URL}`).flush({
      ...DETAIL_A,
      insight: { ...INSIGHT_A, diagnosis: "" },
      occurrences: [
        { ...OCC_OLDER, diagnosis: "The older text." },
        { ...OCC_LATEST, diagnosis: "The newest text." },
      ],
    });
    await flushAsync(harness);

    const root = harness.routeNativeElement as HTMLElement;
    const sheet = root.querySelector("aqua-section-sheet");
    expect(sheet?.querySelector("h2")?.textContent?.trim()).toBe(
      "What went wrong",
    );
    expect(sheet?.querySelector("aqua-markdown")?.textContent?.trim()).toBe(
      "The newest text.",
    );
  });

  it("renders archived banner for dismissed and merged insights on detail view", async () => {
    await visit("/insights/ins-dismissed");
    await flushAsync(harness);

    httpMock.expectOne(`/api/insights/ins-dismissed${DETAIL_URL}`).flush({
      ...DETAIL_A,
      insight: {
        ...INSIGHT_A,
        insight_id: "ins-dismissed",
        dismissed_at: "2026-12-04T18:15:27Z",
      },
    });
    await flushAsync(harness);

    const root = harness.routeNativeElement as HTMLElement;
    expect(root.textContent).toContain("This insight was dismissed");
    expect(root.querySelector(".subtitle")?.textContent).toMatch(
      /^\s*Dismissed · /,
    );

    await harness.navigateByUrl("/insights/ins-merged");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-merged${DETAIL_URL}`).flush({
      ...DETAIL_A,
      insight: {
        ...INSIGHT_A,
        insight_id: "ins-merged",
        merged_into_insight_id: "ins-alpha",
      },
    });
    await flushAsync(harness);

    const mergedRoot = harness.routeNativeElement as HTMLElement;
    expect(mergedRoot.textContent).toContain("This insight was merged");
    expect(mergedRoot.querySelector(".subtitle")?.textContent).toMatch(
      /^\s*Merged · /,
    );
    expect(
      mergedRoot.querySelector('a[href*="/insights/ins-alpha"]'),
    ).not.toBeNull();
  });

  it("renders FailureNote when detail fetch fails", async () => {
    await visit("/insights/ins-broken");
    await flushAsync(harness);

    vi.useFakeTimers();
    try {
      for (const delay of [0, 300, 600]) {
        if (delay > 0) await vi.advanceTimersByTimeAsync(delay);
        httpMock
          .expectOne(`/api/insights/ins-broken${DETAIL_URL}`)
          .flush(
            { error: "Backend offline" },
            { status: 503, statusText: "Unavailable" },
          );
        await Promise.resolve();
      }
    } finally {
      vi.useRealTimers();
    }
    await flushAsync(harness);

    const root = harness.routeNativeElement as HTMLElement;
    expect(root.querySelector('[role="alert"]')?.textContent).toContain(
      "Couldn't load the insight",
    );
  });

  it("hides all write, chat, and copy controls in read-only viewer mode", async () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);
    TestBed.inject(AgentContext).refreshViewerMode();

    const listRoot = await openList("/insights", {
      open: [INSIGHT_A, INSIGHT_B],
    });
    expect(listRoot.querySelector("a.row-link")?.getAttribute("href")).toBe(
      "/insights/ins-beta",
    );
    expect(listRoot.textContent).not.toContain("Merge duplicates");
    expect(
      listRoot.querySelector('button[aria-label*="More actions:"]'),
    ).toBeNull();
    expect(listRoot.textContent).not.toContain("Diagnose in chat");
    // The configuration is not read in viewer mode: the panel has the count
    // alone.
    httpMock.expectNone("/api/config");
    expect(
      listRoot.querySelector("mat-panel-description")?.textContent?.trim(),
    ).toBe("2 insights");

    // Navigate to detail view in viewer mode.
    await harness.navigateByUrl("/insights/ins-alpha");
    await flushAsync(harness);
    httpMock.expectOne(`/api/insights/ins-alpha${DETAIL_URL}`).flush({
      ...DETAIL_A,
      occurrences: [
        OCC_LATEST,
        { ...OCC_OLDER, investigation_id: "chat-ctx-77" },
      ],
    });
    await flushAsync(harness);

    const detailRoot = harness.routeNativeElement as HTMLElement;
    expect(detailRoot.querySelector("h1")?.textContent?.trim()).toBe(
      INSIGHT_A.refined_label,
    );
    expect(detailRoot.textContent).not.toContain("Copy as bug report");
    expect(detailRoot.textContent).not.toContain("Copy permalink");
    expect(detailRoot.textContent).not.toContain("Diagnose in chat");
    expect(detailRoot.textContent).not.toContain("Open the chat");
    expect(detailRoot.textContent).not.toContain("Chats about this insight");
    expect(
      detailRoot.querySelector('button[aria-label*="Dismiss insight"]'),
    ).toBeNull();
    // An occurrence recorded in chat is named, without a link to the chat.
    // It kept no finding text, so it is in the panel under Evidence.
    (
      detailRoot.querySelector(
        ".bare-panel mat-expansion-panel-header",
      ) as HTMLElement
    ).click();
    harness.detectChanges();
    expect(
      detailRoot.querySelector(".bare-panel ul.bare-list")?.textContent,
    ).toContain("Recorded in chat");
    expect(detailRoot.querySelector('a[href^="/c"]')).toBeNull();
  });
});
