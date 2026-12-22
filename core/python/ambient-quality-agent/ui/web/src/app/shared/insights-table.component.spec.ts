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

import { ApplicationRef, Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { provideRouter, Router } from "@angular/router";
import { describe, expect, it, vi } from "vitest";
import type { InsightView, InvestigationListItem } from "../lib/aqua-types";
import { buildDailyTotals, buildInsightDay } from "../lib/__fixtures__/daily";
import { provideAquaIcons } from "./icon-registry";
import { InsightsTableComponent } from "./insights-table.component";
import {
  buildColumnHeaderDatatips,
  buildImpactTileDatatip,
  buildInsightsTableModel,
  buildInvestigationInsightsModel,
  FEW_REVIEWED_LIMIT,
  IMPACT_SENTENCE,
  type InsightsTableModel,
  resolveNoOpenInsightsText,
  resolveRowAgent,
  shouldNameAgents,
  sortInsightRows,
} from "./insights-table-model";

function makeInsight(
  id: string,
  overrides: Partial<InsightView> = {},
): InsightView {
  return {
    insight_id: id,
    observed_agent_key: "travel_desk_agent",
    label: `Label of ${id}`,
    status: "RECURRING",
    occurrence_count: 1,
    trajectory_count: 10,
    estimated_share: 0.02,
    impact: 1,
    last_investigation_at: null,
    first_seen_at: "2026-11-10T12:00:00Z",
    updated_at: "2026-12-05T12:00:00Z",
    diagnosis: "",
    has_root_cause: false,
    daily: [],
    ...overrides,
  };
}

/** Result days Dec 3 to 5 (Now) and Nov 30, Dec 1 (Before). */
const TOTALS = buildDailyTotals([
  ["2026-11-30", 1],
  ["2026-12-01", 1],
  ["2026-12-03", 1],
  ["2026-12-04", 1],
  ["2026-12-05", 1],
]);

@Component({
  imports: [InsightsTableComponent],
  template: `<aqua-insights-table
    [model]="model()"
    [limit]="limit()"
  />`,
})
class HostComponent {
  readonly model = signal<InsightsTableModel>(
    buildInsightsTableModel([], null, "travel_desk_agent"),
  );
  readonly limit = signal<number | null>(null);
}

/** The table as the insights page uses it: grouped by age, no row limit. */
@Component({
  imports: [InsightsTableComponent],
  template: `<aqua-insights-table
    [model]="model()"
    groups="age"
    [cardPerGroup]="cardPerGroup()"
    [rowMenu]="rowMenu()"
  />`,
})
class GroupedHostComponent {
  readonly model = signal<InsightsTableModel>(
    buildInsightsTableModel([], null, "travel_desk_agent"),
  );
  readonly cardPerGroup = signal(false);
  readonly rowMenu = signal(false);
}

function render(model: InsightsTableModel, limit: number | null = null) {
  TestBed.configureTestingModule({
    providers: [provideRouter([]), provideAquaIcons()],
  });
  const fixture = TestBed.createComponent(HostComponent);
  fixture.componentInstance.model.set(model);
  fixture.componentInstance.limit.set(limit);
  fixture.detectChanges();
  return fixture.nativeElement as HTMLElement;
}

function headerLines(el: HTMLElement): string[][] {
  return [...el.querySelectorAll("th")].map((th) => {
    const lines = [...th.querySelectorAll(".head-word, .head-line")].map(
      (line) => line.textContent?.replace(/\s+/g, " ").trim() ?? "",
    );
    return lines.length > 0 ? lines : [th.textContent?.trim() ?? ""];
  });
}

function numberCells(el: HTMLElement): string[][] {
  return [...el.querySelectorAll("tbody tr.data-row")].map((row) =>
    [...row.querySelectorAll("td.num-col")].map((cell) => {
      const pct = cell.querySelector(".impact-pct")?.textContent?.trim();
      if (pct !== undefined) return pct;
      return cell.textContent?.replace(/\s+/g, " ").trim() ?? "";
    }),
  );
}

describe("InsightsTable", () => {
  it("prints Impact with the trajectories behind it and Change against the days before, sorts by the impact, and measures a young insight from its first day", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-small", {
          daily: [
            buildInsightDay("2026-12-04", 1, 30),
            buildInsightDay("2026-12-01", 1, 10),
          ],
        }),
        makeInsight("ins-young", {
          status: "NEW",
          first_seen_at: "2026-12-05T06:00:00Z",
          daily: [buildInsightDay("2026-12-05", 4, 40)],
        }),
        makeInsight("ins-large", {
          agent_id: "expense_agent",
          has_root_cause: true,
          daily: [
            buildInsightDay("2026-12-03", 9, 90),
            buildInsightDay("2026-12-05", 9, 60),
            buildInsightDay("2026-11-30", 2, 20),
          ],
        }),
        makeInsight("ins-zero"),
      ],
      TOTALS,
      "travel_desk_agent",
    );
    const el = render(model);

    expect(model.unit).toBe("share");
    expect(headerLines(el)).toEqual([
      ["Insight"],
      ["Sub-agent"],
      ["Age"],
      ["Last 14 days"],
      ["Impact"],
      ["Diagnosis"],
    ]);
    // Single-line atomic Impact cell: colored directional arrow tightly paired
    // with the share; exact delta, baseline, and counts live in the hover card.
    expect(numberCells(el)).toEqual([["5.0%"], ["4.0%"], ["1.0%"], ["0%"]]);
    expect(
      [...el.querySelectorAll("td.num-col .impact-cell")].map((cell) => [
        cell.getAttribute("data-trend"),
        cell.querySelector(".impact-arrow")?.getAttribute("aria-label") ?? null,
      ]),
    ).toEqual([
      ["up", "Up 4.0 pts"],
      ["none", null],
      ["up", "Up 0.5 pts"],
      ["steady", null],
    ]);
    expect(model.period).toBe("now");
    const rows = [...el.querySelectorAll("tbody tr")];
    expect(
      rows.map((row) => row.querySelector("a.row-link")?.getAttribute("href")),
    ).toEqual([
      "/insights/ins-large",
      "/insights/ins-young",
      "/insights/ins-small",
      "/insights/ins-zero",
    ]);
    expect(
      rows.map((row) => row.querySelector("td.agent-col")?.textContent?.trim()),
    ).toEqual([
      "expense_agent",
      "travel_desk_agent",
      "travel_desk_agent",
      "travel_desk_agent",
    ]);
    expect(
      rows.map((row) => row.querySelector("td.age-col")?.textContent?.trim()),
    ).toEqual(["25d", "Today", "25d", "25d"]);
    // "New" marks the open insight first seen inside Now. The column
    // "Diagnosis" says the state of every row: the positive word with its
    // check, or "Not diagnosed" in a table without row actions.
    expect(
      rows.map((row) =>
        Boolean(row.querySelector('[data-presentation="new-badge"]')),
      ),
    ).toEqual([false, true, false, false]);
    expect(
      rows.map((row) =>
        row.querySelector("td.diagnosis-col")?.textContent?.trim(),
      ),
    ).toEqual(["Diagnosed", "Not diagnosed", "Not diagnosed", "Not diagnosed"]);
    expect(
      rows[0]
        ?.querySelector("td.diagnosis-col .status")
        ?.getAttribute("data-presentation"),
    ).toBe("positive");
    // The same state after the label, for a table too narrow for the column.
    expect(
      rows.map((row) =>
        row.querySelector(".diagnosed-mark")?.getAttribute("aria-label"),
      ),
    ).toEqual(["Diagnosed", undefined, undefined, undefined]);
    expect(
      buildColumnHeaderDatatips(model).diagnosis.sections?.[0]?.rows.map(
        (row) => row.label,
      ),
    ).toEqual(["Diagnosed", "Not diagnosed"]);
    expect(
      buildColumnHeaderDatatips(model, true).diagnosis.sections?.[0]?.rows.map(
        (row) => row.label,
      ),
    ).toEqual(["Diagnosed", "Diagnose"]);
    const primaryTip = buildColumnHeaderDatatips(model).primary;
    expect(primaryTip.value).toBe("Dec 3–5");
    // One sentence says what Impact is, in the table and on the tile of an
    // insight; it names the investigations the figures come from.
    expect(primaryTip.summary).toBe(IMPACT_SENTENCE);
    expect(IMPACT_SENTENCE).toBe(
      "Estimated share of all trajectories that show an insight in these days, weighted from the evaluated sample of automatic investigations.",
    );
    expect(buildImpactTileDatatip("Dec 3–5").summary).toBe(
      `${IMPACT_SENTENCE} The line under the share gives the estimated count of those trajectories.`,
    );
    expect(
      primaryTip.sections?.some((s) => s.title === "How it is measured"),
    ).toBe(true);
    // The row of a new insight has one "New" badge beside its label and no
    // duplicate "New" text in the Impact delta slot.
    expect(
      rows[1]?.querySelectorAll('[data-presentation="new-badge"]').length,
    ).toBe(1);
    expect(rows[1]?.querySelector(".impact-delta aqua-status-display")).toBe(
      null,
    );
    // Single-line rows: no sub-line under the title or under the percentage.
    expect(el.querySelector("aqua-insight-sub-line")).toBeNull();
    expect(el.querySelector(".sub-line")).toBeNull();
    // A row has one keyboard target and no bar.
    expect(rows[0]?.querySelectorAll("a, button").length).toBe(1);
    expect(el.querySelector(".bar, .aqua-chart-track")).toBeNull();
    expect(el.textContent).not.toContain("NaN");
  });

  it("shows the first rows only when a page limits it", () => {
    const insights = Array.from({ length: 8 }, (_, index) =>
      makeInsight(`ins-${index}`, {
        daily: [buildInsightDay("2026-12-05", 1, 10 * (index + 1))],
      }),
    );
    const el = render(
      buildInsightsTableModel(insights, TOTALS, "travel_desk_agent"),
      5,
    );
    expect(
      [...el.querySelectorAll("a.row-link")].map((a) => a.getAttribute("href")),
    ).toEqual([7, 6, 5, 4, 3].map((index) => `/insights/ins-${index}`));

    // A sort reorders the rows the table shows and brings in no other row.
    (
      el.querySelector(
        "th.insight-col .mat-sort-header-container",
      ) as HTMLElement
    ).click();
    TestBed.inject(ApplicationRef).tick();
    expect(
      [...el.querySelectorAll("a.row-link")]
        .map((a) => a.getAttribute("href"))
        .sort(),
    ).toEqual([3, 4, 5, 6, 7].map((index) => `/insights/ins-${index}`));
  });

  it("leaves out Change with one sentence when no earlier result exists", () => {
    const model = buildInsightsTableModel(
      [makeInsight("ins-a", { daily: [buildInsightDay("2026-12-05", 2, 20)] })],
      buildDailyTotals([["2026-12-05", 1]]),
      "travel_desk_agent",
    );
    const el = render(model);

    expect(headerLines(el)).toEqual([
      ["Insight"],
      ["Age"],
      ["Impact"],
      ["Diagnosis"],
    ]);
    expect(model.primaryHeader.range).toBe("Dec 5");
    expect(
      [...el.querySelectorAll(".aqua-table-note")].map((p) => p.textContent),
    ).toEqual([
      "No earlier days with evaluated trajectories to compare with yet.",
    ]);
    expect(numberCells(el)).toEqual([["2.0%"]]);
    expect(model.secondaryHeader).toBeNull();
  });

  it("says Latest beside the day when the newest result is older than the last 3 days", () => {
    const model = buildInsightsTableModel(
      [makeInsight("ins-a", { daily: [buildInsightDay("2026-11-30", 2, 20)] })],
      buildDailyTotals([["2026-11-30", 1]]),
      "travel_desk_agent",
    );
    expect(headerLines(render(model))[2]).toEqual(["Impact"]);
    expect(model.primaryHeader.range).toBe("latest, Nov 30");
    // The header says that the day is stale: no sentence about the days
    // before.
    expect(model.notices).toEqual([]);

    // A stale latest day has no change beside it, also when the days before
    // it have an estimate.
    const withEarlier = buildInsightsTableModel(
      [
        makeInsight("ins-a", {
          daily: [
            buildInsightDay("2026-11-20", 2, 50),
            buildInsightDay("2026-11-30", 2, 20),
          ],
        }),
      ],
      buildDailyTotals([
        ["2026-11-20", 1],
        ["2026-11-30", 1],
      ]),
      "travel_desk_agent",
    );
    expect(withEarlier.windows?.before).not.toBeNull();
    expect(withEarlier.secondaryHeader).toBeNull();
    expect(withEarlier.rows[0]?.secondary).toBeNull();
    expect(withEarlier.notices).toEqual([]);
    expect(withEarlier.primaryHeader.range).toBe("latest, Nov 30");
  });

  it("counts trajectories reviewed in one column, without a change, when Now has no estimate", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-a", {
          daily: [
            buildInsightDay("2026-12-04", 12, null),
            buildInsightDay("2026-12-01", 3, 30),
          ],
        }),
        makeInsight("ins-b", {
          status: "NEW",
          first_seen_at: "2026-12-04T06:00:00Z",
          daily: [buildInsightDay("2026-12-05", 20, null)],
        }),
      ],
      buildDailyTotals([
        ["2026-12-01", 1],
        ["2026-12-03", 0],
        ["2026-12-04", 0],
        ["2026-12-05", 0],
      ]),
      "travel_desk_agent",
    );
    const el = render(model);

    expect(model.unit).toBe("reviewed");
    expect(headerLines(el)).toEqual([
      ["Insight"],
      ["Age"],
      ["Last 14 days"],
      ["Now", "Dec 3–5 · evaluated"],
      ["Diagnosis"],
    ]);
    // A count over 3 days beside a count over 14 would read as a change
    // that is not there: one number column, and no sentence about the days before.
    expect(model.secondaryHeader).toBeNull();
    expect(model.rows.every((row) => row.secondary === null)).toBe(true);
    expect(model.notices).toEqual([]);
    expect(numberCells(el)).toEqual([["20"], ["12"]]);
    expect(el.querySelector(".aqua-table-note")).toBeNull();
    expect(el.querySelector("table")?.textContent).not.toContain("%");
  });

  it("leaves out Change with its own sentence when the earlier investigations have no impact to compare with", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-a", {
          daily: [
            buildInsightDay("2026-12-04", 12, 120),
            buildInsightDay("2026-12-01", 3, null),
          ],
        }),
      ],
      buildDailyTotals([
        ["2026-12-01", 0],
        ["2026-12-04", 1],
        ["2026-12-05", 1],
      ]),
      "travel_desk_agent",
    );
    const el = render(model);

    expect(model.unit).toBe("share");
    expect(headerLines(el)).toEqual([
      ["Insight"],
      ["Age"],
      ["Last 14 days"],
      ["Impact"],
      ["Diagnosis"],
    ]);
    expect(numberCells(el)).toEqual([["6.0%"]]);
    expect(
      [...el.querySelectorAll(".aqua-table-note")].map((p) => p.textContent),
    ).toEqual([
      "The earlier investigations evaluated a selected set of trajectories, so they have no impact to compare with.",
    ]);
  });

  it("draws the last 14 days of each insight as a line with its own scale, and no column when one day has a result", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-large", {
          daily: [
            buildInsightDay("2026-12-03", 9, 90),
            buildInsightDay("2026-12-05", 9, 60),
            buildInsightDay("2026-11-30", 2, 20),
          ],
        }),
        makeInsight("ins-zero"),
      ],
      TOTALS,
      "travel_desk_agent",
    );
    // 14 days to Dec 5: a value on each day with a result, zero where the
    // insight was not seen, and a gap on a day without a result.
    const trend = model.rows.find((row) => row.id === "ins-large")?.trend;
    expect(trend?.values).toEqual([
      null,
      null,
      null,
      null,
      null,
      null,
      null,
      null,
      0.02,
      0,
      null,
      0.09,
      0,
      0.06,
    ]);
    expect(trend?.label).toBe(
      "Last 14 days: highest 9.0% on Dec 3, latest 6.0% on Dec 5",
    );
    const el = render(model);
    const sparks = [...el.querySelectorAll("td.trend-col aqua-sparkline svg")];
    expect(sparks.map((svg) => svg.getAttribute("aria-label"))).toEqual([
      "Last 14 days: highest 9.0% on Dec 3, latest 6.0% on Dec 5",
      "Last 14 days: highest 0% on Nov 30, latest 0% on Dec 5",
    ]);
    // Two runs of days: Nov 30 to Dec 1, and Dec 3 to 5. The highest day is
    // at the top of the box and a day at zero at its bottom.
    const paths = [...(sparks[0]?.querySelectorAll("path.line") ?? [])].map(
      (path) => path.getAttribute("d"),
    );
    expect(paths.length).toBe(2);
    expect(paths[1]).toMatch(/^M\S+ 2 L\S+ 18 L\S+ \S+$/);
    // A series of zeros is a flat line at the bottom.
    expect(sparks[1]?.querySelector("path.line")?.getAttribute("d")).toMatch(
      /^M\S+ 18 L\S+ 18$/,
    );
    TestBed.resetTestingModule();

    // One day with a result is a dot, the same in every row: no column.
    const single = buildInsightsTableModel(
      [
        makeInsight("ins-one", {
          daily: [buildInsightDay("2026-12-05", 4, 40)],
        }),
      ],
      buildDailyTotals([["2026-12-05", 1]]),
      "travel_desk_agent",
    );
    expect(single.rows[0]?.trend).toBeNull();
    const singleEl = render(single);
    expect(singleEl.querySelector("th.trend-col")).toBeNull();
    expect(singleEl.querySelector("aqua-sparkline")).toBeNull();
  });

  it("names the agent in a Sub-agent column when one insight of the list belongs to a sub-agent, and hides the column otherwise", () => {
    const agentCells = (el: HTMLElement) =>
      [...el.querySelectorAll("tbody td.agent-col")].map((cell) =>
        cell.textContent?.trim(),
      );
    const plain = makeInsight("ins-plain", { has_root_cause: true });
    const owned = makeInsight("ins-owned", { agent_id: "expense_agent" });

    expect(shouldNameAgents([plain, owned])).toBe(true);
    expect(shouldNameAgents([plain])).toBe(false);
    expect(shouldNameAgents([])).toBe(false);
    expect(resolveRowAgent(owned, "Travel desk")).toBe("expense_agent");
    expect(resolveRowAgent(plain, "Travel desk")).toBe("Travel desk");
    expect(resolveRowAgent(plain, "")).toBe("travel_desk_agent");

    const mixed = buildInsightsTableModel(
      [plain, owned],
      TOTALS,
      "travel_desk_agent",
    );
    expect(mixed.namesAgents).toBe(true);
    expect(agentCells(render(mixed)).sort()).toEqual([
      "expense_agent",
      "travel_desk_agent",
    ]);
    TestBed.resetTestingModule();

    // No sub-agent in the list: the Sub-agent column is omitted.
    const alone = buildInsightsTableModel([plain], TOTALS, "travel_desk_agent");
    expect(alone.namesAgents).toBe(false);
    const aloneEl = render(alone);
    expect(agentCells(aloneEl)).toEqual([]);
    expect(aloneEl.querySelector("th.agent-col")).toBeNull();
    expect(
      aloneEl
        .querySelector('td.diagnosis-col [data-presentation="positive"]')
        ?.textContent?.trim(),
    ).toBe("Diagnosed");
    TestBed.resetTestingModule();

    // The page decides on its whole list: a filtered part keeps the column.
    const part = buildInsightsTableModel(
      [plain],
      TOTALS,
      "travel_desk_agent",
      true,
    );
    expect(agentCells(render(part))).toEqual(["travel_desk_agent"]);
  });

  it("draws a change with its direction as a status with the share before in its tooltip, and notes a short baseline", () => {
    // The days before are Nov 25 to Dec 1: seven result days.
    const totals = buildDailyTotals([
      ["2026-11-25", 1],
      ["2026-11-26", 1],
      ["2026-11-27", 1],
      ["2026-11-28", 1],
      ["2026-11-29", 1],
      ["2026-11-30", 1],
      ["2026-12-01", 1],
      ["2026-12-04", 1],
      ["2026-12-05", 1],
    ]);
    const seenFrom = (id: string, firstDay: string, estimated: number) =>
      makeInsight(id, {
        first_seen_at: `${firstDay}T06:00:00Z`,
        daily: [
          buildInsightDay("2026-12-01", 10, estimated),
          buildInsightDay("2026-12-05", 10, estimated),
        ],
      });
    const model = buildInsightsTableModel(
      [
        seenFrom("ins-whole", "2026-11-10", 40),
        seenFrom("ins-four-days", "2026-11-28", 30),
        seenFrom("ins-three-days", "2026-11-29", 20),
        seenFrom("ins-one-day", "2026-12-01", 10),
        // Resolved, and first seen inside the last three days: not "New",
        // and nothing to compare with.
        makeInsight("ins-closed", {
          status: "RESOLVED",
          first_seen_at: "2026-12-04T06:00:00Z",
          daily: [buildInsightDay("2026-12-04", 10, 2)],
        }),
      ],
      totals,
      "travel_desk_agent",
    );

    // 2.0% against 0.6%, 1.5% against 0.8%, 1.0% against 0.7%, and 0.5%
    // against 1.0%: more of the insight is a warning, less is good news. A
    // baseline of 3 days or fewer says so; from 4 days on the first-seen
    // date of the row says enough.
    expect(
      model.rows.map((row) => [
        row.id,
        row.secondary?.value,
        row.secondary?.status?.key,
        row.secondary?.status?.presentation,
        row.secondary?.status?.icon,
        row.secondary?.status?.detail,
      ]),
    ).toEqual([
      [
        "ins-whole",
        1.4,
        "up",
        "error",
        "arrow_upward",
        "Was 0.6% in Nov 25 – Dec 1",
      ],
      [
        "ins-four-days",
        0.7,
        "up",
        "error",
        "arrow_upward",
        "Was 0.8% in Nov 25 – Dec 1",
      ],
      [
        "ins-three-days",
        0.3,
        "up",
        "error",
        "arrow_upward",
        "Was 0.7% in Nov 25 – Dec 1",
      ],
      [
        "ins-one-day",
        -0.5,
        "down",
        "positive",
        "arrow_downward",
        "Was 1.0% in Nov 25 – Dec 1",
      ],
      ["ins-closed", null, undefined, undefined, undefined, undefined],
    ]);
    // A baseline of 3 days or fewer is a row of the hover card.
    expect(
      model.rows.map(
        (row) =>
          row.impactDatatip?.sections
            ?.flatMap((section) => section.rows)
            .find((entry) => entry.label === "Days in Before")?.value ?? null,
      ),
    ).toEqual([null, null, "3 days", "1 day", null]);
    const el = render(model);
    // Directional arrows sit tightly beside %; short-baseline notes and point
    // deltas live in the hover tooltip.
    expect(
      [...el.querySelectorAll("td.num-col .impact-cell")].map((cell) => [
        cell.getAttribute("data-trend"),
        cell.querySelector("mat-icon")?.getAttribute("data-mat-icon-name") ??
          null,
        cell.querySelector("mat-icon")?.getAttribute("aria-label") ?? null,
      ]),
    ).toEqual([
      ["up", "arrow_upward", "Up 1.4 pts"],
      ["up", "arrow_upward", "Up 0.7 pts"],
      ["up", "arrow_upward", "Up 0.3 pts"],
      ["down", "arrow_downward", "Down 0.5 pts"],
      ["none", null, null],
    ]);
  });

  it("reads a difference under 0.3 points as Steady, without an arrow and with the share before in its tooltip", () => {
    const seen = (id: string, now: number, before: number) =>
      makeInsight(id, {
        daily: [
          buildInsightDay("2026-12-01", 20, before),
          buildInsightDay("2026-12-05", 20, now),
        ],
      });
    const model = buildInsightsTableModel(
      [
        // 2.0% against 1.8%, 1.0% against 1.2%, and 0.9% against 1.2%.
        seen("ins-up-a-little", 60, 36),
        seen("ins-down-a-little", 30, 24),
        seen("ins-down", 27, 24),
      ],
      TOTALS,
      "travel_desk_agent",
    );
    expect(
      model.rows.map((row) => [
        row.primary.text,
        row.secondary?.text,
        row.secondary?.value,
        row.secondary?.status?.presentation,
        row.secondary?.status?.icon,
        row.secondary?.status?.detail,
      ]),
    ).toEqual([
      ["2.0%", "Steady", 0.2, "plain", undefined, "Was 1.8% in Nov 30 – Dec 1"],
      [
        "1.0%",
        "Steady",
        -0.2,
        "plain",
        undefined,
        "Was 1.2% in Nov 30 – Dec 1",
      ],
      [
        "0.9%",
        "0.3 pts",
        -0.3,
        "positive",
        "arrow_downward",
        "Was 1.2% in Nov 30 – Dec 1",
      ],
    ]);
    const el = render(model);
    expect(
      [...el.querySelectorAll("td.num-col .impact-cell")].map((cell) =>
        cell.getAttribute("data-trend"),
      ),
    ).toEqual(["steady", "steady", "down"]);
    expect(el.querySelectorAll("td.num-col .impact-arrow").length).toBe(1);
  });

  it("measures the whole period with one denominator for every insight, sorts by it, and puts the share now beside it", () => {
    const insights = [
      // First seen on the last day: 60 of the 5,000 trajectories of the
      // period, and 60 of the 1,000 of its one day.
      makeInsight("ins-new", {
        status: "NEW",
        first_seen_at: "2026-12-05T06:00:00Z",
        daily: [buildInsightDay("2026-12-05", 6, 60)],
      }),
      makeInsight("ins-old", {
        daily: [
          buildInsightDay("2026-11-30", 20, 100),
          buildInsightDay("2026-12-05", 2, 10),
        ],
      }),
      makeInsight("ins-zero"),
      // The share of the period of "ins-old" with less of it now.
      makeInsight("ins-older", {
        daily: [buildInsightDay("2026-11-30", 110, 110)],
      }),
    ];
    const now = buildInsightsTableModel(insights, TOTALS, "travel_desk_agent");
    expect(now.rows.map((row) => row.id)).toEqual([
      "ins-new",
      "ins-old",
      "ins-older",
      "ins-zero",
    ]);

    const model = buildInsightsTableModel(
      insights,
      TOTALS,
      "travel_desk_agent",
      undefined,
      "31d",
    );
    expect(model.period).toBe("31d");
    const periodTips = buildColumnHeaderDatatips(model);
    expect(periodTips.primary.title).toBe("Impact (last 31 days)");
    expect(periodTips.primary.summary).toBe(IMPACT_SENTENCE);
    expect(periodTips.secondary.summary).toBe(
      "The impact in Dec 3–5, beside the impact of the last 31 days. An insight that investigations still see has an impact in both columns; an older one has it only in the last 31 days.",
    );
    expect(periodTips.primary.value).toBe("Nov 30 – Dec 5");
    expect(model.notices).toEqual([]);
    const el = render(model);
    // The days are the first and the last day with a result.
    expect(headerLines(el)).toEqual([
      ["Insight"],
      ["Age"],
      ["Last 14 days"],
      ["Impact", "Nov 30 – Dec 5"],
      ["Now", "Dec 3–5"],
      ["Diagnosis"],
    ]);
    // By the share of the period, then by the share now.
    expect(model.rows.map((row) => row.id)).toEqual([
      "ins-old",
      "ins-older",
      "ins-new",
      "ins-zero",
    ]);
    expect(numberCells(el)).toEqual([
      ["2.2%", "0.3%"],
      ["2.2%", "0%"],
      ["1.2%", "6.0%"],
      ["0%", "0%"],
    ]);
    // The share now is plain text: a period has no change.
    expect(el.querySelector("td.secondary-col aqua-status-display")).toBeNull();
    // The days of the header are the days the denominator covers: an early
    // day with an investigation and no estimate is not among them.
    const early = buildInsightsTableModel(
      insights,
      {
        ...TOTALS,
        days: [
          {
            day: "2026-11-10",
            investigations: 1,
            share_investigations: 0,
            trajectories_scanned: 1000,
          },
          ...TOTALS.days,
        ],
      },
      "travel_desk_agent",
      undefined,
      "31d",
    );
    expect(early.primaryHeader.range).toBe("Nov 30 – Dec 5");
    expect(early.rows.map((row) => row.primary.text)).toEqual(
      model.rows.map((row) => row.primary.text),
    );
    // "New" keeps its meaning: first seen inside the last three days.
    expect(model.rows.map((row) => row.isNew)).toEqual([
      false,
      false,
      true,
      false,
    ]);

    // A stale latest day is named as such.
    const stale = buildInsightsTableModel(
      insights,
      buildDailyTotals([
        ["2026-11-20", 1],
        ["2026-11-30", 1],
      ]),
      "travel_desk_agent",
      undefined,
      "31d",
    );
    expect(stale.secondaryHeader).toEqual({
      word: "Latest",
      range: "Nov 30",
      unit: null,
    });

    // Counts over the period: one column, sorted by the count.
    const counts = buildInsightsTableModel(
      insights,
      buildDailyTotals([
        ["2026-11-30", 1],
        ["2026-12-04", 0],
        ["2026-12-05", 0],
      ]),
      "travel_desk_agent",
      undefined,
      "31d",
    );
    expect(counts.unit).toBe("reviewed");
    expect(counts.primaryHeader).toEqual({
      word: "Last 31 days",
      range: "Nov 30 – Dec 5",
      unit: "evaluated",
    });
    expect(counts.secondaryHeader).toBeNull();
    expect(counts.rows.map((row) => [row.id, row.primary.text])).toEqual([
      ["ins-older", "110"],
      ["ins-old", "22"],
      ["ins-new", "6"],
      ["ins-zero", "0"],
    ]);

    // Without a result day there is no period to measure: the lifetime.
    const lifetime = buildInsightsTableModel(
      insights,
      buildDailyTotals([]),
      "travel_desk_agent",
      undefined,
      "31d",
    );
    expect(lifetime.period).toBe("now");
    expect(lifetime.primaryHeader.range).toBe("All time");
  });

  it("keeps 25 rows and a row that offers the rest when the rows have no groups", () => {
    const insights = Array.from({ length: 40 }, (_, index) =>
      makeInsight(`ins-${String(index).padStart(2, "0")}`, {
        estimated_share: (index + 1) / 1000,
      }),
    );
    // No scheduled result: no windows, so no age groups.
    const model = buildInsightsTableModel(
      insights,
      buildDailyTotals([]),
      "travel_desk_agent",
    );
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(GroupedHostComponent);
    fixture.componentInstance.model.set(model);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelectorAll("tr.data-row")).toHaveLength(25);
    const more = el.querySelector("tr.more-row") as HTMLElement;
    expect(more.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "15 more rows · Show all 40",
    );
    more.querySelector<HTMLButtonElement>("button")?.click();
    fixture.detectChanges();
    expect(el.querySelectorAll("tr.data-row")).toHaveLength(40);
    expect(el.querySelector("tr.more-row")).toBeNull();

    // Expanding exposes a quiet "Show less" row that folds back to 25 rows.
    const less = el.querySelector("tr.less-row") as HTMLElement;
    expect(less.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Showing all 40 rows · Show less",
    );
    less.querySelector<HTMLButtonElement>("button")?.click();
    fixture.detectChanges();
    expect(el.querySelectorAll("tr.data-row")).toHaveLength(25);
    expect(el.querySelector("tr.more-row")).not.toBeNull();
    expect(el.querySelector("tr.less-row")).toBeNull();
  });

  it("shows the lifetime share in one column when no scheduled investigation has a result", () => {
    const insights = [
      makeInsight("ins-low", { estimated_share: 0.004 }),
      makeInsight("ins-high", { estimated_share: 0.12, status: "NEW" }),
    ];
    const model = buildInsightsTableModel(
      insights,
      buildDailyTotals([]),
      "travel_desk_agent",
    );
    const el = render(model);

    expect(headerLines(el)).toEqual([
      ["Insight"],
      ["Age"],
      ["Impact"],
      ["Diagnosis"],
    ]);
    expect(model.primaryHeader.range).toBe("All time");
    // A table without "Now" has no new row: its cards do not explain "New".
    const allTimeTips = buildColumnHeaderDatatips(model);
    expect(allTimeTips.insight.sections).toEqual([]);
    expect(
      allTimeTips.primary.sections?.flatMap((section) =>
        section.rows.map((row) => row.label),
      ),
    ).not.toContain("New insights");
    expect(
      [...el.querySelectorAll(".aqua-table-note")].map((p) => p.textContent),
    ).toEqual([
      "No automatic investigation has evaluated trajectories in the last 31 days.",
    ]);
    // Single-line lifetime share; sample counts stay in the hover card.
    expect(numberCells(el)).toEqual([["12%"], ["0.4%"]]);
    // Without a window nothing is "new".
    expect(el.querySelector('[data-presentation="new-badge"]')).toBeNull();

    // One row without a share: every row counts trajectories reviewed.
    const counts = buildInsightsTableModel(
      [
        makeInsight("ins-x", { estimated_share: null, trajectory_count: 7 }),
        makeInsight("ins-y", { estimated_share: 0.5, trajectory_count: 90 }),
      ],
      null,
      "travel_desk_agent",
    );
    expect(counts.primaryHeader).toEqual({
      word: "All time",
      range: null,
      unit: "evaluated",
    });
    expect(counts.rows.map((row) => row.primary.text)).toEqual(["90", "7"]);
  });

  it("builds the table of one investigation in the same columns: its own share and counts, First seen here for an insight it saw first, and trajectories when a row has no share", () => {
    const investigation = {
      id: "inv-1",
      windowRange: "Dec 4, 6 AM – 12 PM",
      trajectories: 80,
    };
    const seenBefore = makeInsight("ins-old", {
      agent_id: "expense_subagent",
      estimated_share: 0.024,
      first_investigation_id: "inv-0",
      has_root_cause: true,
      in_investigation: {
        occurrence_count: 14,
        trajectory_count: 9,
        finding_count: 14,
        estimated_trajectory_count: 2,
      },
    });
    const seenFirst = makeInsight("ins-new", {
      estimated_share: 0.05,
      first_seen_at: "2026-12-04T12:00:00Z",
      first_investigation_id: "inv-1",
      in_investigation: {
        occurrence_count: 5,
        trajectory_count: 3,
        finding_count: 5,
        estimated_trajectory_count: 4,
      },
    });
    const model = buildInvestigationInsightsModel(
      [seenBefore, seenFirst],
      investigation,
      "travel_desk_agent",
      "2026-12-04",
    );

    expect(model.scope).toBe("investigation");
    expect(model.windows).toBeNull();
    expect(model.unit).toBe("share");
    expect(model.primaryHeader).toEqual({
      word: "Impact",
      range: "Dec 4, 6 AM – 12 PM",
      unit: null,
    });
    expect(model.secondaryHeader).toBeNull();
    expect(model.notices).toEqual([]);
    expect(model.namesAgents).toBe(true);
    // The largest share of this investigation first; the age counts to the
    // day of the investigation.
    expect(
      model.rows.map((row) => [
        row.id,
        row.primary.text,
        row.isNew,
        row.diagnosed,
        row.agent,
        row.age,
      ]),
    ).toEqual([
      ["ins-new", "5.0%", true, false, "travel_desk_agent", "0d"],
      ["ins-old", "2.4%", false, true, "expense_subagent", "24d"],
    ]);
    expect(model.rows[0]?.ageDatatip?.value).toBe("0 days");
    expect(model.rows[1]?.ageDatatip?.value).toBe("24 days");
    // The tooltip of a share holds the trajectories of this investigation
    // and the findings behind them.
    expect(model.rows[1]?.impactDatatip).toEqual({
      title: "Impact (Dec 4, 6 AM – 12 PM)",
      value: "2.4%",
      valueTone: "neutral",
      sections: [
        {
          title: "Trajectories (Dec 4, 6 AM – 12 PM)",
          layout: "metrics",
          rows: [
            { label: "Estimated trajectories", value: "about 2" },
            { label: "All trajectories", value: "80" },
            { label: "Seen in sample", value: "9" },
          ],
        },
        {
          layout: "metrics",
          rows: [{ label: "Findings", value: "14" }],
        },
      ],
    });
    expect(model.rows[0]?.insightDatatip.summary).toBe(
      "First seen in this investigation.",
    );
    // The badge of the card says what this investigation knows; "New" is
    // the state of the list, by the days of "Now".
    expect(model.rows[0]?.insightDatatip.badges?.[0]?.label).toBe(
      "First seen here",
    );
    expect(model.rows[1]?.insightDatatip.summary).toBe(
      "Earlier investigations saw it, and investigations still see it.",
    );
    // The headers say what the badge and "Impact" mean for one investigation.
    const tips = buildColumnHeaderDatatips(model);
    expect(tips.insight.sections?.[0]?.rows[0]).toEqual({
      label: "First seen here",
      value: "First seen in this investigation.",
    });
    expect(tips.primary.summary).toContain(
      "in the window of this investigation",
    );
    expect(tips.age.sections?.[0]?.rows[0]?.label).toBe("0d");
    expect(
      tips.primary.sections?.flatMap((section) =>
        section.rows.map((row) => row.label),
      ),
    ).toEqual(["Window", "Overlapping insights"]);

    // One row without a share: every row counts its trajectories here, and
    // a row the investigation has no counts for stands last with a dash.
    const counts = buildInvestigationInsightsModel(
      [
        { ...seenBefore, estimated_share: null },
        seenFirst,
        makeInsight("ins-uncounted", { in_investigation: null }),
      ],
      investigation,
      "travel_desk_agent",
      "2026-12-05",
    );
    expect(counts.unit).toBe("reviewed");
    expect(counts.primaryHeader).toEqual({
      word: "Trajectories",
      range: null,
      unit: "evaluated",
    });
    expect(counts.rows.map((row) => [row.id, row.primary.text])).toEqual([
      ["ins-old", "9"],
      ["ins-new", "3"],
      ["ins-uncounted", "—"],
    ]);
  });

  it("marks an insight first seen by the investigation in its table with First seen here, not New", async () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(HostComponent);
    fixture.componentInstance.model.set(
      buildInvestigationInsightsModel(
        [makeInsight("ins-new", { first_investigation_id: "inv-1" })],
        { id: "inv-1", windowRange: null, trajectories: 0 },
        "travel_desk_agent",
        "2026-12-05",
      ),
    );
    fixture.detectChanges();
    await fixture.whenStable();
    const host = fixture.nativeElement as HTMLElement;
    const badge = host.querySelector("td.insight-col aqua-status-display");
    expect(badge?.textContent?.trim()).toBe("First seen here");
    expect(badge?.querySelector(".status")?.getAttribute("data-key")).toBe(
      "new",
    );
    expect(
      [...host.querySelectorAll("thead th")].map((th) =>
        th.textContent?.trim(),
      ),
    ).toEqual(["Insight", "Age", "Impact", "Diagnosis"]);
  });

  it("says the trajectories behind a share in its hover card: the estimate and the count in the sample, and never one number twice", () => {
    const seen = (id: string, firstDay: string, reviewed: number) =>
      makeInsight(id, {
        first_seen_at: `${firstDay}T06:00:00Z`,
        daily: [
          buildInsightDay("2026-12-01", reviewed, 10),
          buildInsightDay("2026-12-05", reviewed, 10),
        ],
      });
    const model = buildInsightsTableModel(
      [
        seen("ins-06", "2026-11-10", 6),
        seen("ins-09", "2026-11-10", 9),
        seen("ins-10", "2026-11-10", 10),
        seen("ins-11", "2026-11-10", 11),
        // First seen inside the last three days: measured on Dec 5 alone.
        seen("ins-new", "2026-12-05", 8),
        makeInsight("ins-none"),
      ],
      TOTALS,
      "travel_desk_agent",
    );
    // The hover card names each count once: no estimate row when the
    // rounded estimate is the count in the sample.
    const volumeRows = (id: string) =>
      model.rows
        .find((row) => row.id === id)
        ?.impactDatatip?.sections?.flatMap((section) => section.rows)
        .filter((entry) =>
          ["Estimated trajectories", "Seen in sample"].includes(entry.label),
        )
        .map((entry) => [entry.label, entry.value]);
    expect(volumeRows("ins-06")).toEqual([
      ["Estimated trajectories", "about 10"],
      ["Seen in sample", "6"],
    ]);
    expect(volumeRows("ins-10")).toEqual([["Seen in sample", "10"]]);
    expect(FEW_REVIEWED_LIMIT).toBe(10);

    // Single-line rows add no second line under the percentage.
    const el = render(model);
    expect(el.querySelector(".sub-line")).toBeNull();
    expect(el.textContent).not.toMatch(/~|convs/);
  });

  it("says why no insight is open: nothing found, nothing counted, or nothing finished", () => {
    const totals = buildDailyTotals([
      ["2026-12-04", 1],
      ["2026-12-05", 1],
    ]);
    expect(resolveNoOpenInsightsText(totals, undefined)).toBe(
      "No open insights in 2 automatic investigations since Nov 5.",
    );
    const withVerdict = {
      counters: { trajectories_eval_passed: 5, trajectories_eval_failed: 0 },
    } as InvestigationListItem;
    expect(resolveNoOpenInsightsText(buildDailyTotals([]), [withVerdict])).toBe(
      "No open insights.",
    );
    expect(
      resolveNoOpenInsightsText(buildDailyTotals([]), undefined),
    ).toBeNull();
    // An investigation that finished without a verdict is not "none finished".
    expect(
      resolveNoOpenInsightsText(null, [
        { status: "done", finished_at: "2026-12-05T10:00:00Z" },
      ] as InvestigationListItem[]),
    ).toBe("No investigation has evaluated a trajectory yet.");
    expect(resolveNoOpenInsightsText(null, [])).toBe(
      "No investigation has finished yet.",
    );
    expect(
      resolveNoOpenInsightsText(null, [
        { counters: undefined } as InvestigationListItem,
      ]),
    ).toBe("No investigation has finished yet.");
  });

  it("sorts rows by Insight, Sub-agent, Age, Impact, and Now while keeping missing values last", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-z", {
          label: "Zeta timeout error",
          agent_id: "policy_agent",
          first_seen_at: "2026-11-25T10:00:00Z", // 10d
          daily: [
            buildInsightDay("2026-11-30", 1, 20),
            buildInsightDay("2026-12-05", 6, 120),
          ],
        }),
        makeInsight("ins-a", {
          label: "Alpha formatting bug",
          agent_id: "expense_agent",
          first_seen_at: "2026-12-04T12:00:00Z", // 1d
          daily: [
            buildInsightDay("2026-11-30", 5, 100),
            buildInsightDay("2026-12-05", 2, 30),
          ],
        }),
        makeInsight("ins-m", {
          label: "Middle missing date",
          agent_id: "billing_agent",
          first_seen_at: null,
          created_at: "",
          daily: [buildInsightDay("2026-12-05", 4, 60)],
        }),
      ],
      TOTALS,
      "travel_desk_agent",
      true,
      "31d",
    );

    expect(
      sortInsightRows(model.rows, { active: "insight", direction: "asc" }).map(
        (r) => r.id,
      ),
    ).toEqual(["ins-a", "ins-m", "ins-z"]);
    expect(
      sortInsightRows(model.rows, { active: "insight", direction: "desc" }).map(
        (r) => r.id,
      ),
    ).toEqual(["ins-z", "ins-m", "ins-a"]);

    expect(
      sortInsightRows(model.rows, { active: "agent", direction: "asc" }).map(
        (r) => r.id,
      ),
    ).toEqual(["ins-m", "ins-a", "ins-z"]);

    // Age asc = youngest first (1d -> 10d); null age always stays last even on desc.
    expect(
      sortInsightRows(model.rows, { active: "age", direction: "asc" }).map(
        (r) => r.id,
      ),
    ).toEqual(["ins-a", "ins-z", "ins-m"]);
    expect(
      sortInsightRows(model.rows, { active: "age", direction: "desc" }).map(
        (r) => r.id,
      ),
    ).toEqual(["ins-z", "ins-a", "ins-m"]);

    // Primary (31d Impact) asc vs desc.
    expect(
      sortInsightRows(model.rows, { active: "primary", direction: "asc" }).map(
        (r) => r.id,
      ),
    ).toEqual(["ins-m", "ins-a", "ins-z"]);
    // Secondary (Now) desc vs asc.
    expect(
      sortInsightRows(model.rows, {
        active: "secondary",
        direction: "desc",
      }).map((r) => r.id),
    ).toEqual(["ins-z", "ins-m", "ins-a"]);
    expect(
      sortInsightRows(model.rows, {
        active: "secondary",
        direction: "asc",
      }).map((r) => r.id),
    ).toEqual(["ins-a", "ins-m", "ins-z"]);
  });

  it("clicks column headers to sort and synchronizes sort state across separate group cards", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-new-b", {
          status: "NEW",
          label: "Beta fresh issue",
          agent_id: "policy_agent",
          first_seen_at: "2026-12-04T09:00:00Z", // 1d
          daily: [buildInsightDay("2026-12-05", 5, 100)],
        }),
        makeInsight("ins-new-a", {
          status: "NEW",
          label: "Alpha fresh issue",
          agent_id: "expense_agent",
          first_seen_at: "2026-12-05T09:00:00Z", // Today
          daily: [buildInsightDay("2026-12-05", 2, 40)],
        }),
        makeInsight("ins-old-z", {
          label: "Zeta old issue",
          agent_id: "policy_agent",
          first_seen_at: "2026-11-10T09:00:00Z", // 25d
          daily: [buildInsightDay("2026-12-05", 8, 160)],
        }),
        makeInsight("ins-old-a", {
          label: "Alpha old issue",
          agent_id: "billing_agent",
          first_seen_at: "2026-11-28T09:00:00Z", // 7d
          daily: [buildInsightDay("2026-12-05", 3, 60)],
        }),
      ],
      TOTALS,
      "travel_desk_agent",
    );

    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(GroupedHostComponent);
    fixture.componentInstance.model.set(model);
    fixture.componentInstance.cardPerGroup.set(true);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const readIds = () =>
      [...el.querySelectorAll("a.row-link")].map((a) =>
        a.getAttribute("data-insight-id"),
      );
    const tables = [...el.querySelectorAll("table")];
    expect(tables).toHaveLength(2);
    // Default order: Impact descending within each group.
    expect(readIds()).toEqual([
      "ins-new-b",
      "ins-new-a",
      "ins-old-z",
      "ins-old-a",
    ]);
    expect(
      tables.map((t) =>
        t.querySelector("th.num-col")?.getAttribute("aria-sort"),
      ),
    ).toEqual(["descending", "descending"]);

    // Click Insight header in card 1 -> alphabetical asc synced across BOTH cards.
    const insightBtn = tables[0]?.querySelector(
      "th.insight-col .mat-sort-header-container",
    ) as HTMLElement;
    insightBtn.click();
    fixture.detectChanges();
    expect(readIds()).toEqual([
      "ins-new-a",
      "ins-new-b",
      "ins-old-a",
      "ins-old-z",
    ]);
    expect(
      tables.map((t) =>
        t.querySelector("th.insight-col")?.getAttribute("aria-sort"),
      ),
    ).toEqual(["ascending", "ascending"]);

    // Click Age header in card 2 -> oldest first desc (1d -> Today; 25d -> 7d),
    // as every column of numbers starts.
    const ageBtn = tables[1]?.querySelector(
      "th.age-col .mat-sort-header-container",
    ) as HTMLElement;
    ageBtn.click();
    fixture.detectChanges();
    expect(readIds()).toEqual([
      "ins-new-b",
      "ins-new-a",
      "ins-old-z",
      "ins-old-a",
    ]);
    expect(
      tables.map((t) =>
        t.querySelector("th.age-col")?.getAttribute("aria-sort"),
      ),
    ).toEqual(["descending", "descending"]);
    // Second click on Age -> newest first asc (Today -> 1d; 7d -> 25d).
    ageBtn.click();
    fixture.detectChanges();
    expect(readIds()).toEqual([
      "ins-new-a",
      "ins-new-b",
      "ins-old-a",
      "ins-old-z",
    ]);

    // Click Sub-agent header -> alphabetical by agent within each group.
    const agentBtn = tables[0]?.querySelector(
      "th.agent-col .mat-sort-header-container",
    ) as HTMLElement;
    agentBtn.click();
    fixture.detectChanges();
    expect(readIds()).toEqual([
      "ins-new-a",
      "ins-new-b",
      "ins-old-a",
      "ins-old-z",
    ]);

    // Click Impact header -> Impact desc restored; second click -> Impact asc.
    const impactBtn = tables[0]?.querySelector(
      "th.num-col .mat-sort-header-container",
    ) as HTMLElement;
    impactBtn.click();
    fixture.detectChanges();
    expect(readIds()).toEqual([
      "ins-new-b",
      "ins-new-a",
      "ins-old-z",
      "ins-old-a",
    ]);
    impactBtn.click();
    fixture.detectChanges();
    expect(readIds()).toEqual([
      "ins-new-a",
      "ins-new-b",
      "ins-old-a",
      "ins-old-z",
    ]);
  });

  it("populates insight-specific datatips, group help tips, and inline row action buttons", () => {
    const model = buildInsightsTableModel(
      [
        makeInsight("ins-new", {
          status: "NEW",
          label: "Fresh billing failure",
          agent_id: "billing_agent",
          occurrence_count: 1,
          trajectory_count: 12,
          estimated_trajectory_count: 12,
          first_seen_at: "2026-12-05T10:00:00Z",
          last_investigation_at: "2026-12-05T10:00:00Z",
          daily: [buildInsightDay("2026-12-05", 12, 12)],
        }),
        makeInsight("ins-rec", {
          status: "RECURRING",
          label: "Recurring policy leak",
          agent_id: "policy_agent",
          has_root_cause: true,
          occurrence_count: 107,
          trajectory_count: 724,
          estimated_trajectory_count: 1400,
          first_seen_at: "2026-11-10T10:00:00Z",
          last_investigation_at: "2026-12-05T10:00:00Z",
          daily: [
            buildInsightDay("2026-11-25", 10, 50),
            buildInsightDay("2026-12-05", 20, 120),
          ],
        }),
      ],
      TOTALS,
      "travel_desk_agent",
      true,
      "31d",
    );

    const recRow = model.rows.find((row) => row.id === "ins-rec");
    // "Last seen" is the day of the last investigation that saw the
    // insight. An insight without one has no last day: the day of its last
    // update (a merge, a diagnosis) is not an occurrence.
    const unseen = buildInsightsTableModel(
      [
        makeInsight("ins-updated", {
          last_investigation_at: null,
          updated_at: "2026-12-05T12:00:00Z",
          occurrence_count: 3,
        }),
      ],
      TOTALS,
      "travel_desk_agent",
    ).rows[0];
    expect(unseen?.lastSeen).toBeNull();
    expect(
      unseen?.ageDatatip?.sections?.[0]?.rows.map((row) => row.label),
    ).toEqual(["First seen", "Occurrences"]);
    expect(recRow?.insightDatatip.badges).toEqual([
      { label: "Recurring", tone: "neutral" },
      { label: "Diagnosed", tone: "positive", icon: "check" },
    ]);
    expect(recRow?.insightDatatip.sections?.map((s) => s.title)).toEqual([
      "All-time history",
      "Timeline",
    ]);
    expect(recRow?.impactDatatip?.sections?.[0]?.title).toContain(
      "Trajectories",
    );
    expect(recRow?.ageDatatip?.title).toBe("Age");
    expect(recRow?.secondaryDatatip?.title).toContain("Now");

    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(GroupedHostComponent);
    fixture.componentInstance.model.set(model);
    fixture.componentInstance.cardPerGroup.set(true);
    fixture.componentInstance.rowMenu.set(true);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const groupTriggers = [
      ...el.querySelectorAll<HTMLElement>(".group-heading .aqua-tip-trigger"),
    ];
    expect(groupTriggers.map((node) => node.textContent?.trim())).toEqual([
      "New since Dec 3",
      "Recurring",
    ]);
    groupTriggers[0]?.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("New since Dec 3");
    groupTriggers[1]?.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Recurring insights");
    groupTriggers[1]?.click();
    fixture.detectChanges();

    const diagnosed: string[] = [];
    const dismissed: string[] = [];
    const tableCmp = fixture.debugElement.children[0]
      ?.componentInstance as InsightsTableComponent;
    tableCmp.diagnose.subscribe((ins) => diagnosed.push(ins.insight_id));
    tableCmp.dismiss.subscribe((ins) => dismissed.push(ins.insight_id));

    // The column "Diagnosis" names the action of a row without a diagnosis;
    // a diagnosed row says its state there and has no action to diagnose.
    const chatBtn = el.querySelector(
      'td.diagnosis-col button[aria-label="Diagnose in chat: Fresh billing failure"]',
    ) as HTMLButtonElement | null;
    const dismissBtn = el.querySelector(
      'button[aria-label="Dismiss insight: Recurring policy leak"]',
    ) as HTMLButtonElement | null;
    expect(chatBtn?.textContent?.trim()).toBe("Diagnose");
    expect(dismissBtn).not.toBeNull();
    // Dismiss hides an insight: its icon is not the trash of a delete.
    expect(
      dismissBtn?.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
    ).toBe("visibility_off");
    expect(
      el.querySelector('mat-icon[data-mat-icon-name="delete"]'),
    ).toBeNull();
    expect(
      el.querySelector(
        'button[aria-label="Diagnose in chat: Recurring policy leak"]',
      ),
    ).toBeNull();
    expect(
      [...el.querySelectorAll("tr.data-row td.diagnosis-col")].map((cell) =>
        cell.textContent?.trim(),
      ),
    ).toEqual(["Diagnose", "Diagnosed"]);
    chatBtn?.click();
    dismissBtn?.click();
    expect(diagnosed).toEqual(["ins-new"]);
    expect(dismissed).toEqual(["ins-rec"]);
  });

  it("navigates to the insight when clicking anywhere on a data row, while ignoring row action buttons", () => {
    const insights: InsightView[] = [
      makeInsight("ins-click", {
        label: "Clickable row insight",
        agent_id: "policy_agent",
        daily: [buildInsightDay("2026-12-05", 20, 4)],
      }),
    ];
    const model = buildInsightsTableModel(
      insights,
      TOTALS,
      "travel_desk_agent",
    );

    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);
    const openSpy = vi.spyOn(window, "open").mockReturnValue(null);

    const fixture = TestBed.createComponent(GroupedHostComponent);
    fixture.componentInstance.model.set(model);
    fixture.componentInstance.rowMenu.set(true);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const agentCell = el.querySelector<HTMLElement>("tr.data-row td.agent-col");
    expect(agentCell).not.toBeNull();
    agentCell?.click();
    expect(navSpy).toHaveBeenCalledWith(["/insights", "ins-click"], {
      queryParams: {},
      state: undefined,
    });

    navSpy.mockClear();
    const chatBtn = el.querySelector<HTMLButtonElement>(
      'button[aria-label="Diagnose in chat: Clickable row insight"]',
    );
    chatBtn?.click();
    expect(navSpy).not.toHaveBeenCalled();

    agentCell?.dispatchEvent(
      new MouseEvent("click", { bubbles: true, ctrlKey: true }),
    );
    expect(openSpy).toHaveBeenCalledWith(
      "/insights/ins-click",
      "_blank",
      "noopener",
    );
    expect(navSpy).not.toHaveBeenCalled();

    openSpy.mockRestore();
  });
});
