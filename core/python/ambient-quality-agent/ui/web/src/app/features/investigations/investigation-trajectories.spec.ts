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

import { Component, signal } from "@angular/core";
import { type ComponentFixture, TestBed } from "@angular/core/testing";
import { By } from "@angular/platform-browser";
import { provideRouter } from "@angular/router";
import { describe, expect, it, vi } from "vitest";
import { AquaHttpService } from "../../api/aqua-http";
import {
  HttpError,
  type InvestigationTrajectoriesPage,
  type InvestigationTrajectoryRow,
  type SamplingSignals,
} from "../../lib/aqua-types";
import { provideAquaIcons } from "../../shared/icon-registry";
import { InvestigationTrajectoriesComponent } from "./investigation-trajectories.component";
import {
  buildTrajectoryRows,
  countTrajectoryOutcomes,
  filterTrajectoryRows,
  loadInvestigationTrajectories,
  sortTrajectoryRows,
  TRAJECTORY_PAGES,
} from "./investigation-trajectories-model";

const QUIET: SamplingSignals = {
  has_error: false,
  has_abnormal_finish: false,
  has_tool_reported_error: false,
  busy_turn_tail: 0,
  cost_tail: 0,
  latency_tail: 0,
};

function buildTrajectory(
  id: string,
  outcome: string,
  extra: Partial<InvestigationTrajectoryRow> = {},
): InvestigationTrajectoryRow {
  return {
    investigation_id: "inv-1",
    trajectory_id: id,
    outcome,
    ingest_status: outcome === "not_ingested" ? "not_ingested" : "ingested",
    sampling_signals: QUIET,
    ...extra,
  };
}

const IN_INSIGHT = buildTrajectory("case-b", "in_an_insight", {
  sampling_signals: {
    ...QUIET,
    has_error: true,
    total_tokens: 9000,
    slowest_turn_ms: 12000,
  },
});
const PARTIAL = buildTrajectory("case-a", "no_insight", {
  ingest_status: "partial",
  sampling_signals: { ...QUIET, total_tokens: 1200, slowest_turn_ms: 2000 },
});
const NOT_INGESTED = buildTrajectory("case-c", "not_ingested", {
  // The sampling read the signals before the ingestion failed.
  sampling_signals: { ...QUIET, has_error: true },
});
const PASSED = buildTrajectory("case-d", "no_insight", {
  sampling_signals: { ...QUIET, total_tokens: 4000, slowest_turn_ms: 3000 },
});

const SAMPLE: readonly InvestigationTrajectoryRow[] = [
  IN_INSIGHT,
  PARTIAL,
  NOT_INGESTED,
  PASSED,
];

describe("The list of the trajectories of an investigation", () => {
  it("reads every page, follows the token and keeps each trajectory once", async () => {
    const asked: Array<string | undefined> = [];
    const pages: Record<"first" | "p2", InvestigationTrajectoriesPage> = {
      first: {
        investigation_trajectories: [IN_INSIGHT, PARTIAL],
        total: 3,
        next_page_token: "p2",
      },
      p2: {
        // The list grew between the two requests: a row comes again.
        investigation_trajectories: [PARTIAL, NOT_INGESTED],
        total: 3,
        next_page_token: null,
      },
    };
    const list = await loadInvestigationTrajectories(async (token) => {
      asked.push(token);
      return token === "p2" ? pages.p2 : pages.first;
    });

    expect(asked).toEqual([undefined, "p2"]);
    expect(list.trajectories.map((row) => row.trajectory_id)).toEqual([
      "case-b",
      "case-a",
      "case-c",
    ]);
    expect(list.total).toBe(3);
    expect(list.truncated).toBe(false);
  });

  it("stops after its pages and says that the list is a part", async () => {
    let reads = 0;
    const list = await loadInvestigationTrajectories(async () => {
      reads += 1;
      return {
        investigation_trajectories: [
          buildTrajectory(`c-${reads}`, "no_insight"),
        ],
        total: 5000,
        next_page_token: `p${reads + 1}`,
      };
    });

    expect(reads).toBe(TRAJECTORY_PAGES);
    expect(list.trajectories).toHaveLength(TRAJECTORY_PAGES);
    expect(list.truncated).toBe(true);
  });

  it("names the outcome, the signals and the measures of each trajectory", () => {
    const rows = buildTrajectoryRows(SAMPLE);

    expect(
      rows.map((row) => [
        row.id,
        row.outcomeLabel,
        row.outcomeNote,
        row.signals.map((signal) => signal.label),
        row.tokensText,
        row.slowestText,
        row.hasPage,
      ]),
    ).toEqual([
      ["case-b", "In an insight", null, ["Failed call"], "9,000", "12s", true],
      ["case-a", "No insight", "Partially ingested", [], "1,200", "2s", true],
      // Without content there is no page to open; the signals come from
      // the telemetry the sampling read.
      ["case-c", "Ingestion failed", null, ["Failed call"], "—", "—", false],
      ["case-d", "No insight", null, [], "4,000", "3s", true],
    ]);
    expect(countTrajectoryOutcomes(rows)).toEqual({
      in_an_insight: 1,
      no_insight: 2,
      not_ingested: 1,
    });
    // An outcome a newer server adds is printed as it came.
    expect(
      buildTrajectoryRows([buildTrajectory("case-x", "queued")])[0],
    ).toMatchObject({ outcome: null, outcomeLabel: "queued" });
  });

  it("filters by outcome and by a part of the ID, and sorts with the rows without a value last", () => {
    const rows = buildTrajectoryRows(SAMPLE);
    const readIds = (list: readonly { id: string }[]) =>
      list.map((row) => row.id);

    expect(readIds(filterTrajectoryRows(rows, "no_insight", ""))).toEqual([
      "case-a",
      "case-d",
    ]);
    expect(readIds(filterTrajectoryRows(rows, "all", " CASE-C "))).toEqual([
      "case-c",
    ]);
    expect(filterTrajectoryRows(rows, "in_an_insight", "case-a")).toEqual([]);
    expect(filterTrajectoryRows(rows, "all", "")).toBe(rows);

    expect(sortTrajectoryRows(rows, null)).toBe(rows);
    expect(
      readIds(
        sortTrajectoryRows(rows, { active: "tokens", direction: "desc" }),
      ),
    ).toEqual(["case-b", "case-d", "case-a", "case-c"]);
    expect(
      readIds(
        sortTrajectoryRows(rows, { active: "slowest", direction: "asc" }),
      ),
    ).toEqual(["case-a", "case-d", "case-b", "case-c"]);
    expect(
      readIds(
        sortTrajectoryRows(rows, {
          active: "trajectory",
          direction: "asc",
        }),
      ),
    ).toEqual(["case-a", "case-b", "case-c", "case-d"]);
    // Equal outcomes keep the order of the server.
    expect(
      readIds(
        sortTrajectoryRows(rows, { active: "outcome", direction: "desc" }),
      ),
    ).toEqual(["case-c", "case-a", "case-d", "case-b"]);
    expect(
      readIds(
        sortTrajectoryRows(rows, { active: "picked", direction: "desc" }),
      ),
    ).toEqual(["case-b", "case-c", "case-a", "case-d"]);
  });
});

@Component({
  imports: [InvestigationTrajectoriesComponent],
  template: `<aqua-investigation-trajectories [investigationId]="id()" />`,
})
class HostComponent {
  readonly id = signal("inv-1");
}

describe("InvestigationTrajectoriesComponent", () => {
  async function render(
    page: InvestigationTrajectoriesPage,
  ): Promise<ComponentFixture<HostComponent>> {
    const api = {
      getInvestigationTrajectories: vi.fn().mockResolvedValue(page),
    };
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });
    const fixture = TestBed.createComponent(HostComponent);
    fixture.detectChanges();
    // The list arrives after the read of the cache settles.
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(
        (fixture.nativeElement as HTMLElement).querySelector(
          "table, .aqua-empty-line",
        ),
      ).not.toBeNull();
    });
    expect(api.getInvestigationTrajectories).toHaveBeenCalledWith(
      undefined,
      "inv-1",
      undefined,
    );
    return fixture;
  }

  const readCells = (el: HTMLElement): string[][] =>
    [...el.querySelectorAll("tbody tr")].map((row) =>
      [...row.querySelectorAll("td")].map(
        (cell) => cell.textContent?.replace(/\s+/g, " ").trim() ?? "",
      ),
    );

  it("lists the trajectories with a link for each one that has a page", async () => {
    const fixture = await render({
      investigation_trajectories: [...SAMPLE],
      total: 4,
      next_page_token: null,
    });
    const el = fixture.nativeElement as HTMLElement;

    expect(
      [...el.querySelectorAll("th")].map((th) => th.textContent?.trim()),
    ).toEqual([
      "Trajectory",
      "Outcome",
      "Risk signals",
      "Tokens",
      "Slowest turn",
    ]);
    // The note of an outcome is a block under it: no space joins the two.
    expect(readCells(el)).toEqual([
      ["case-b", "In an insight", "Failed call", "9,000", "12s"],
      ["case-a", "No insightPartially ingested", "—", "1,200", "2s"],
      ["case-c", "Ingestion failed", "Failed call", "—", "—"],
      ["case-d", "No insight", "—", "4,000", "3s"],
    ]);
    expect(
      [...el.querySelectorAll("td a")].map((link) => link.getAttribute("href")),
    ).toEqual([
      "/investigations/inv-1/trajectories/case-b",
      "/investigations/inv-1/trajectories/case-a",
      "/investigations/inv-1/trajectories/case-d",
    ]);
    // Four rows are one page: no paginator, and no note about a part.
    expect(el.querySelector("mat-paginator")).toBeNull();
    expect(el.querySelector(".aqua-table-note")).toBeNull();
    // The filter offers the outcomes that the list has.
    expect(
      [...el.querySelectorAll("mat-button-toggle")].map((toggle) =>
        toggle.textContent?.trim(),
      ),
    ).toEqual(["All", "In an insight", "No insight", "Ingestion failed"]);
  });

  it("filters by outcome and search, and offers the way out of a search without a match", async () => {
    const fixture = await render({
      investigation_trajectories: [...SAMPLE],
      total: 4,
      next_page_token: null,
    });
    const el = fixture.nativeElement as HTMLElement;
    const panel = fixture.debugElement.query(
      By.directive(InvestigationTrajectoriesComponent),
    ).componentInstance as InvestigationTrajectoriesComponent;

    panel.setFilter("no_insight");
    fixture.detectChanges();
    expect(readCells(el).map((row) => row[0])).toEqual(["case-a", "case-d"]);

    panel.setQuery("case-b");
    fixture.detectChanges();
    expect(el.querySelector("table")).toBeNull();
    expect(el.querySelector("aqua-empty-state .heading")?.textContent).toBe(
      'No trajectory matches "case-b".',
    );
    const clear = el.querySelector<HTMLButtonElement>(
      "aqua-empty-state button",
    );
    expect(clear?.textContent?.trim()).toBe("Clear filters");
    clear?.click();
    fixture.detectChanges();
    expect(readCells(el)).toHaveLength(4);
  });

  it("pages a long list and starts a sorted list at its first page", async () => {
    const many = Array.from({ length: 60 }, (_, index) =>
      buildTrajectory(`case-${String(index).padStart(2, "0")}`, "no_insight", {
        sampling_signals: { ...QUIET, total_tokens: index },
      }),
    );
    const fixture = await render({
      investigation_trajectories: many,
      total: 60,
      next_page_token: null,
    });
    const el = fixture.nativeElement as HTMLElement;
    const panel = fixture.debugElement.query(
      By.directive(InvestigationTrajectoriesComponent),
    ).componentInstance as InvestigationTrajectoriesComponent;

    expect(readCells(el)).toHaveLength(25);
    expect(
      el.querySelector(".mat-mdc-paginator-range-label")?.textContent?.trim(),
    ).toBe("1 – 25 of 60");

    panel.onPage({ pageIndex: 2, pageSize: 25, length: 60 });
    fixture.detectChanges();
    expect(readCells(el).map((row) => row[0])).toEqual([
      "case-50",
      "case-51",
      "case-52",
      "case-53",
      "case-54",
      "case-55",
      "case-56",
      "case-57",
      "case-58",
      "case-59",
    ]);

    panel.onSortChange({ active: "tokens", direction: "desc" });
    fixture.detectChanges();
    expect(readCells(el)[0]?.[0]).toBe("case-59");
    expect(
      el.querySelector(".mat-mdc-paginator-range-label")?.textContent?.trim(),
    ).toBe("1 – 25 of 60");
  });

  it("keeps the rows and shows the failure above them when a refresh fails", async () => {
    const fixture = await render({
      investigation_trajectories: [...SAMPLE],
      total: 4,
      next_page_token: null,
    });
    const el = fixture.nativeElement as HTMLElement;
    const panel = fixture.debugElement.query(
      By.directive(InvestigationTrajectoriesComponent),
    ).componentInstance as InvestigationTrajectoriesComponent;
    const api = TestBed.inject(AquaHttpService) as unknown as {
      getInvestigationTrajectories: ReturnType<typeof vi.fn>;
    };
    api.getInvestigationTrajectories.mockRejectedValue(
      new HttpError("Bad request", 400),
    );

    await panel.listQuery.refresh();
    fixture.detectChanges();
    const failure = el.querySelector(
      'aqua-error-state [data-kind="error"] .summary',
    );
    expect(failure?.textContent).toContain(
      "Couldn't load the trajectories of this investigation",
    );
    expect(readCells(el)).toHaveLength(4);
    expect(el.querySelector("aqua-loading-state")).toBeNull();
    expect(
      (failure as Element).compareDocumentPosition(
        el.querySelector("table") as Element,
      ) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("says so when the investigation recorded no trajectory", async () => {
    const fixture = await render({
      investigation_trajectories: [],
      total: 0,
      next_page_token: null,
    });

    expect(
      (fixture.nativeElement as HTMLElement)
        .querySelector(".aqua-empty-line")
        ?.textContent?.trim(),
    ).toBe("No trajectory is recorded for this investigation.");
  });
});
