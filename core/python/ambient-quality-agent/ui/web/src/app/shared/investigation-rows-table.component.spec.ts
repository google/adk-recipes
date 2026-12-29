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
import { Component, signal } from "@angular/core";
import { type ComponentFixture, TestBed } from "@angular/core/testing";
import { MatButtonHarness } from "@angular/material/button/testing";
import { MatTableHarness } from "@angular/material/table/testing";
import { MatTooltip } from "@angular/material/tooltip";
import { MatTooltipHarness } from "@angular/material/tooltip/testing";
import { By } from "@angular/platform-browser";
import { provideRouter, Router } from "@angular/router";
import { BehaviorSubject, map } from "rxjs";
import { describe, expect, it, vi } from "vitest";
import {
  DatatipDirective,
  type DatatipModel,
} from "../design/datatip.directive";
import type { InvestigationListItem } from "../lib/aqua-types";
import { AquaHttpService } from "../api/aqua-http";
import { QueryCache } from "../data/query-cache";
import { counters } from "../lib/__fixtures__/counters";
import { buildInvestigation as buildSharedInvestigation } from "../lib/__fixtures__/investigations";
import { provideAquaIcons } from "./icon-registry";
import { InvestigationRowsTableComponent } from "./investigation-rows-table.component";

const NOW_MS = Date.parse("2026-12-04T12:30:00Z");

const COUNTERS = counters({
  trajectories_scanned: 400,
  // 102 came in and were sent for evaluation: 100 have a verdict, 2 ended
  // in an evaluation error.
  trajectories_ingested: 100,
  trajectories_ingested_partial: 2,
  trajectories_ingested_failed: 1,
  trajectories_unread: 1,
  trajectories_evaluated: 102,
  trajectories_eval_passed: 74,
  trajectories_eval_failed: 26,
  trajectories_eval_errored: 2,
  findings_generated: 2,
  clusters_created: 1,
  clusters_verified: 1,
  insights_created: 1,
  insights_recurring: 2,
});

function buildInvestigation(
  id: string,
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return buildSharedInvestigation({
    investigation_id: id,
    observed_agent_key: "travel_desk_agent",
    finished_at: "2026-12-04T12:05:36Z",
    elapsed_seconds: 336,
    metrics_passed: 74,
    metrics_failed: 26,
    counters: COUNTERS,
    ...overrides,
  });
}

@Component({
  imports: [InvestigationRowsTableComponent],
  template: `
    <aqua-investigation-rows-table
      [investigations]="items()"
      [baselineInvestigations]="baseline()"
      [inFlight]="inFlight()"
      [agentKey]="agentKey"
      [canCancel]="canCancel()"
      [now]="now"
      (cancelRequested)="cancelled.set($event.investigation_id)"
    />
  `,
})
class TableHostComponent {
  readonly now = NOW_MS;
  readonly baseline = signal<readonly InvestigationListItem[]>([]);
  readonly agentKey = "travel_desk_agent";
  readonly items = signal<readonly InvestigationListItem[]>([
    buildInvestigation("inv-done"),
    buildInvestigation("inv-stalled", {
      status: "running",
      created_at: "2026-12-04T06:00:00Z",
      finished_at: null,
      window_start: "2026-12-04T00:00:00Z",
      window_end: "2026-12-04T06:00:00Z",
      elapsed_seconds: null,
      counters: undefined,
    }),
    buildInvestigation("inv-lossy", {
      trigger_type: "manual",
      window_start: "2026-11-27T00:00:00Z",
      window_end: "2026-12-04T00:00:00Z",
      counters: {
        ...COUNTERS,
        trajectories_scanned: 0,
        trajectories_unread: 40,
      },
    }),
  ]);
  readonly inFlight = signal<readonly InvestigationListItem[]>([]);
  readonly canCancel = signal(false);
  readonly cancelled = signal<string | null>(null);
}

/**
 * The test runner has no layout, so a test reports the width of the region
 * to every observer.
 */
function stubRegionWidth(): (width: number) => void {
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
  return (width) => {
    for (const report of reports) report(width);
  };
}

/** The API of the table: the count of the insights that an investigation
 *  did not see again. Without counts the server counts no pair. */
function createApiStub(unseen: Record<string, number> = {}) {
  return { getUnseenInsights: vi.fn().mockResolvedValue(unseen) };
}

function configure(api = createApiStub()) {
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      provideAquaIcons(),
      { provide: AquaHttpService, useValue: api },
    ],
  });
  TestBed.inject(QueryCache).clearForTest();
  const fixture = TestBed.createComponent(TableHostComponent);
  return { fixture, el: fixture.nativeElement as HTMLElement, api };
}

/** The note under the hover card of the first Insights cell. */
function readInsightsFootnote(
  fixture: ComponentFixture<unknown>,
): string | undefined {
  const cell = fixture.debugElement.query(
    By.css("td.mat-column-insights [aquaDatatipAlign]"),
  );
  return (cell.injector.get(DatatipDirective).aquaDatatip() as DatatipModel)
    .footnote;
}

describe("InvestigationRowsTableComponent", () => {
  it("renders the window, share read and lost cells and derives stalled as the detail page does", async () => {
    const { fixture, el } = configure();
    fixture.componentInstance.canCancel.set(true);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const table = await loader.getHarness(MatTableHarness);
    const [headerRow] = await table.getHeaderRows();
    const headers = await headerRow.getCellTextByIndex();
    expect(headers.map((text) => text.replace(/\s+/g, " "))).toEqual([
      "Window",
      "Status",
      "Trigger",
      "Evaluated",
      "Pass rate",
      "Insights",
    ]);

    const rows = await table.getRows();
    expect(rows.length).toBe(3);
    const done = await rows[0].getCellTextByColumnName();
    // The window is printed in UTC, over the short id.
    expect(done["window"]).toContain("Dec 4, 6 AM – 12 PM");
    expect(done["window"]).toContain("inv-done");
    // At every width the label may break after its dash and nowhere else:
    // each side of the dash is one unit that does not break, the link around
    // them does.
    const parts = [
      ...el.querySelectorAll<HTMLElement>("tbody tr:first-child .window-part"),
    ];
    expect(parts.map((part) => part.textContent)).toEqual([
      "Dec 4, 6 AM –",
      "12 PM",
    ]);
    expect(parts.map((part) => getComputedStyle(part).whiteSpace)).toEqual([
      "nowrap",
      "nowrap",
    ]);
    const link = el.querySelector<HTMLElement>(
      "tbody tr:first-child .row-link",
    );
    expect(link && getComputedStyle(link).whiteSpace).not.toBe("nowrap");
    // 4 of 104 sampled trajectories were lost: under a tenth, so the
    // status stands alone.
    expect(done["status"]).toBe("Done");
    // The schedule starts nearly every investigation: its rows have no mark
    // in the cell of the trigger, only the word for a screen reader.
    expect(done["trigger"]).toBe("Scheduled");
    const triggerCells = el.querySelectorAll("td.mat-column-trigger");
    expect(triggerCells[0]?.querySelector("aqua-trigger-badge")).toBeNull();
    // A plain word for the schedule; only the others have a mark.
    expect(
      triggerCells[0]
        ?.querySelector("aqua-status-display .status")
        ?.getAttribute("data-presentation"),
    ).toBe("plain");
    expect(triggerCells[0]?.textContent?.trim()).toBe("Scheduled");
    expect(triggerCells[2]?.querySelector("aqua-trigger-badge")).not.toBeNull();
    // Evaluated counts verdicts only: 74 passed and 26 failed of 400.
    expect(done["evaluated"]).toMatch(/^100\s+25%$/);
    // No automatic investigation before it: the rate has no change.
    expect(done["passRate"]).toBe("74%");
    // 1 new and 2 recurring insights.
    expect(done["insights"]).toMatch(/^3\s+1 new$/);

    // An investigation that fell silent reads Stalled and has no counts.
    const stalled = await rows[1].getCellTextByColumnName();
    expect(stalled["status"]).toBe("Stalled");
    expect(stalled["evaluated"]).toBe("—");
    expect(stalled["passRate"]).toBe("—");
    // It can still be cancelled: the action stands where its insights
    // would, so no column comes and goes with such a row.
    expect(stalled["insights"]).toBe("Cancel");

    // A window of a week names its days; without trajectories the count
    // of evaluated ones stands alone; a loss above a tenth of the sample is
    // a warning with an icon beside the status.
    const lossy = await rows[2].getCellTextByColumnName();
    expect(lossy["window"]).toContain("Nov 27 – Dec 4 · 7 days");
    expect(lossy["trigger"]).toBe("Manual");
    expect(lossy["evaluated"]).toBe("100");
    expect(lossy["status"]).toMatch(/^Done\s+43 lost$/);
    // Every column header has a hover card.
    expect(el.querySelectorAll("th").length).toBeGreaterThan(0);
    expect(el.querySelectorAll("th .aqua-tip-trigger").length).toBe(
      el.querySelectorAll("th").length,
    );
    const statusCells = el.querySelectorAll("td.mat-column-status");
    expect(
      statusCells[2]?.querySelector(
        '.status[data-key="lost"][data-presentation="warning"] mat-icon',
      ),
    ).not.toBeNull();
    expect(
      statusCells[0]?.querySelector('.status[data-key="lost"]'),
    ).toBeNull();
    // The warning explains itself in a tooltip, in the form of the other
    // status hints.
    const lostWarning = fixture.debugElement
      .queryAll(By.directive(MatTooltip))
      .map((debug) => debug.injector.get(MatTooltip).message)
      .filter((message) => message.includes("were lost"));
    expect(lostWarning).toEqual([
      // Lost is the sample without the evaluated trajectories, 143 - 100,
      // and its share names its base.
      "43 of 143 sampled trajectories were lost (30% of the sample).",
    ]);
    expect(el.textContent).not.toContain("NaN");

    // Cancel is offered on the row that can still be cancelled, and does
    // not open the row.
    const navSpy = vi
      .spyOn(TestBed.inject(Router), "navigate")
      .mockResolvedValue(true);
    const cancel = await loader.getHarness(
      MatButtonHarness.with({ text: "Cancel" }),
    );
    await cancel.click();
    expect(fixture.componentInstance.cancelled()).toBe("inv-stalled");
    expect(navSpy).not.toHaveBeenCalled();

    expect(el.querySelector("td button")?.getAttribute("aria-label")).toMatch(
      /^Cancel investigation /,
    );

    // Without the right to cancel the row has no button, and the columns
    // are the same.
    fixture.componentInstance.canCancel.set(false);
    fixture.detectChanges();
    expect(el.querySelector("td button")).toBeNull();
    expect(el.querySelectorAll("thead th").length).toBe(6);
  });

  it("renders a scheduled row with its due time in UTC and Cancel, and a cancelled row without counts or an action", async () => {
    const { fixture, el } = configure();
    fixture.componentInstance.canCancel.set(true);
    fixture.componentInstance.items.set([
      // Due later on the day of the test: the label names the time alone.
      buildInvestigation("inv-sched", {
        status: "scheduled",
        trigger_type: "task_fire",
        created_at: "2026-12-04T12:00:00Z",
        finished_at: null,
        window_start: null,
        window_end: null,
        due_at: "2026-12-04T15:15:00Z",
        elapsed_seconds: null,
        counters: undefined,
      }),
      buildInvestigation("inv-cancel", {
        status: "cancelled",
        counters: undefined,
      }),
    ]);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const table = await loader.getHarness(MatTableHarness);
    const rows = await table.getRows();

    const scheduled = await rows[0].getCellTextByColumnName();
    expect(scheduled["window"]).toContain("Due Dec 4, 3:15 PM");
    expect(scheduled["window"]).toContain("inv-sche");
    // "Scheduled" is a kind of investigation: the status is "Waiting".
    expect(scheduled["status"]).toBe("Waiting");
    expect(scheduled["trigger"]).toBe("After deployment");
    expect(scheduled["evaluated"]).toBe("—");
    expect(scheduled["passRate"]).toBe("—");
    expect(scheduled["insights"]).toBe("Cancel");
    // The tooltip of the status says when it starts, in UTC as every time
    // of the page.
    const tooltip = await loader.getHarness(
      MatTooltipHarness.with({ selector: "td.mat-column-status .status" }),
    );
    // The due time is asked for in UTC, so the text does not follow the
    // time zone of the machine that runs the test.
    const localized = vi.spyOn(Intl, "DateTimeFormat");
    fixture.componentInstance.items.update((items) => [...items]);
    fixture.detectChanges();
    await tooltip.show();
    expect(await tooltip.getTooltipText()).toMatch(
      /^Starts at Dec 4, 3:15 PM\. After a deployment of the agent/,
    );
    await tooltip.hide();
    expect(localized.mock.calls.length).toBeGreaterThan(0);
    for (const [, options] of localized.mock.calls) {
      expect(options?.timeZone).toBe("UTC");
    }
    localized.mockRestore();

    const cancelled = await rows[1].getCellTextByColumnName();
    expect(cancelled["window"]).toContain("Dec 4, 6 AM – 12 PM");
    expect(cancelled["status"]).toBe("Canceled");
    expect(cancelled["evaluated"]).toBe("—");
    expect(cancelled["passRate"]).toBe("—");
    expect(cancelled["insights"]).toBe("—");
    // A cancelled row is never folded.
    expect(el.querySelector("tr.fold-row")).toBeNull();
  });

  it("chooses its columns by the width of its own region, not of the window, and keeps them when a row can be cancelled", () => {
    const phone = new BehaviorSubject(false);
    const reportWidth = stubRegionWidth();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        {
          provide: BreakpointObserver,
          useValue: {
            observe: () =>
              phone.pipe(map((matches) => ({ matches, breakpoints: {} }))),
          },
        },
      ],
    });
    const fixture = TestBed.createComponent(TableHostComponent);
    const el = fixture.nativeElement as HTMLElement;
    fixture.detectChanges();
    /** The headers when the region of the table has the given width. */
    const readHeaders = (regionWidth: number) => {
      reportWidth(regionWidth);
      fixture.detectChanges();
      return [...el.querySelectorAll("thead th")].map((th) =>
        (th.textContent ?? "").replace(/\s+/g, " ").trim(),
      );
    };
    const all = [
      "Window",
      "Status",
      "Trigger",
      "Evaluated",
      "Pass rate",
      "Insights",
    ];
    const medium = all.filter((header) => header !== "Trigger");
    const narrow = ["Window", "Status", "Evaluated", "Pass rate"];
    const compact = ["Window", "Status", "Pass rate"];

    // A window of 1024px with the navigation open leaves a region of 680px:
    // the region decides, whatever the window is.
    expect(readHeaders(1008)).toEqual(all);
    expect(readHeaders(1007)).toEqual(medium);
    expect(readHeaders(856)).toEqual(medium);
    expect(readHeaders(855)).toEqual(narrow);
    expect(readHeaders(680)).toEqual(narrow);
    expect(readHeaders(656)).toEqual(narrow);
    expect(el.querySelector("table")?.classList).not.toContain("table-compact");
    expect(readHeaders(655)).toEqual(compact);
    expect(el.querySelector("table")?.classList).toContain("table-compact");

    // A row that can be cancelled changes no column: its action stands in
    // the cell of the insights, in the sets that have that column.
    fixture.componentInstance.canCancel.set(true);
    expect(readHeaders(1008)).toEqual(all);
    expect(el.querySelector("td.mat-column-insights button")).not.toBeNull();
    expect(readHeaders(856)).toEqual(medium);
    expect(el.querySelector("td.mat-column-insights button")).not.toBeNull();
    expect(readHeaders(855)).toEqual(narrow);
    expect(el.querySelector("td button")).toBeNull();
    expect(readHeaders(655)).toEqual(compact);
    expect(el.querySelector("td button")).toBeNull();

    // A phone has the compact set at any width of the region.
    phone.next(true);
    expect(readHeaders(1200)).toEqual(compact);
    expect(el.querySelector("td button")).toBeNull();
    vi.unstubAllGlobals();
  });

  it("keeps one keyboard link per row and opens a new tab on a modified click", () => {
    const { fixture, el } = configure();
    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);
    const openSpy = vi.spyOn(window, "open").mockImplementation(() => null);
    fixture.detectChanges();

    const firstRow = el.querySelector("tr.data-row") as HTMLElement;
    expect(firstRow.getAttribute("tabindex")).toBeNull();
    expect(firstRow.querySelectorAll("a, button, [tabindex]").length).toBe(1);
    const rowLink = firstRow.querySelector("a.row-link") as HTMLAnchorElement;
    expect(rowLink.getAttribute("href")).toBe(
      "/investigations/inv-done?agent=travel_desk_agent",
    );

    firstRow.dispatchEvent(
      new MouseEvent("click", { bubbles: true, ctrlKey: true }),
    );
    expect(openSpy).toHaveBeenCalledWith(
      "/investigations/inv-done?agent=travel_desk_agent",
      "_blank",
      "noopener",
    );
    expect(navSpy).not.toHaveBeenCalled();

    openSpy.mockClear();
    firstRow.dispatchEvent(
      new MouseEvent("auxclick", { bubbles: true, button: 1 }),
    );
    expect(openSpy).toHaveBeenCalledTimes(1);
    openSpy.mockRestore();

    firstRow.click();
    expect(navSpy).toHaveBeenCalledWith(["/investigations", "inv-done"], {
      queryParams: { agent: "travel_desk_agent" },
    });
  });

  it("draws investigations in flight in a strip with a named progress bar and leaves them out of the table", () => {
    const { fixture, el } = configure();
    const running = buildInvestigation("live-only-1", {
      status: "running",
      trigger_type: "manual",
      created_at: "2026-12-04T12:20:00Z",
      finished_at: null,
      elapsed_seconds: null,
      counters: undefined,
      progress: {
        stage: "Evaluation",
        evaluated: 45,
        total: 180,
        updated_at: "2026-12-04T12:25:00Z",
      },
    });
    fixture.componentInstance.items.set([running]);
    fixture.componentInstance.inFlight.set([running]);
    fixture.detectChanges();

    const strip = el.querySelector('[aria-label="Investigations in progress"]');
    expect(strip?.textContent).toContain("live-onl");
    // The row is named by its window, as its page and its later row in the
    // table name the investigation; without a window, by its start time.
    expect(strip?.querySelector(".live-time")?.textContent?.trim()).toBe(
      "Dec 4, 6 AM – 12 PM",
    );
    fixture.componentInstance.inFlight.set([
      { ...running, window_start: null, window_end: null },
    ]);
    fixture.detectChanges();
    expect(strip?.querySelector(".live-time")?.textContent?.trim()).toBe(
      "Dec 4, 12:20 PM",
    );
    fixture.componentInstance.inFlight.set([running]);
    fixture.detectChanges();
    expect(strip?.textContent).toContain("Running");
    expect(strip?.textContent).toContain("Manual");
    expect(strip?.textContent).toContain("Evaluation · 45 of 180 trajectories");
    const bar = el.querySelector("mat-progress-bar");
    expect(bar?.getAttribute("aria-label")).toContain("live-onl");
    expect(bar?.getAttribute("aria-valuenow")).toBe("25");
    // The row is not repeated under the strip.
    expect(el.querySelector("table")).toBeNull();
    // Cancel is not offered to a reader who cannot cancel.
    expect(el.querySelector("button")).toBeNull();
  });

  it("prints the change of the pass rate and of the insights against the automatic investigation before, and neither for one a user started", async () => {
    const { fixture, el, api } = configure();
    const clean = {
      ...COUNTERS,
      trajectories_ingested_failed: 0,
      trajectories_unread: 0,
      trajectories_eval_errored: 0,
    };
    fixture.componentInstance.items.set([
      buildInvestigation("inv-latest", {
        window_start: "2026-12-04T06:00:00Z",
        window_end: "2026-12-04T12:00:00Z",
        counters: {
          ...clean,
          trajectories_eval_passed: 80,
          trajectories_eval_failed: 20,
          insights_created: 1,
          insights_recurring: 3,
        },
      }),
      buildInvestigation("inv-manual", {
        trigger_type: "manual",
        window_start: "2026-12-04T03:00:00Z",
        window_end: "2026-12-04T09:00:00Z",
        counters: {
          ...clean,
          trajectories_eval_passed: 50,
          trajectories_eval_failed: 50,
          insights_created: 0,
          insights_recurring: 4,
        },
      }),
      buildInvestigation("inv-prev", {
        window_start: "2026-12-04T00:00:00Z",
        window_end: "2026-12-04T06:00:00Z",
        counters: {
          ...clean,
          trajectories_eval_passed: 70,
          trajectories_eval_failed: 30,
          insights_created: 0,
          insights_recurring: 6,
        },
      }),
      buildInvestigation("inv-older", {
        window_start: "2026-12-03T18:00:00Z",
        window_end: "2026-12-04T00:00:00Z",
        counters: {
          ...clean,
          trajectories_eval_passed: 75,
          trajectories_eval_failed: 25,
          insights_created: 0,
          insights_recurring: 6,
        },
      }),
    ]);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const table = await loader.getHarness(MatTableHarness);
    const rows = await table.getRows();
    const [latest, manual, prev, older] = await Promise.all(
      rows.map((row) => row.getCellTextByColumnName()),
    );

    // The rate is the shared status mark: the arrow before it and its color
    // say the direction, positive up and the warning color down. The points
    // stand in the tooltip, and in words for a screen reader.
    expect(latest?.["passRate"]).toMatch(/^80%\s+Up 10 pts$/);
    expect(prev?.["passRate"]).toMatch(/^70%\s+Down 5 pts$/);
    const marks = [...el.querySelectorAll("td.mat-column-passRate .status")];
    expect(
      marks.map((status) => [
        status.getAttribute("data-key"),
        status.getAttribute("data-presentation"),
        status.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
        status.querySelector(".label")?.textContent,
      ]),
    ).toEqual([
      ["up", "positive", "arrow_upward", "80%"],
      ["down", "warning", "arrow_downward", "70%"],
    ]);
    // The arrow stands before the rate.
    expect(
      marks.every(
        (status) => status.firstElementChild?.querySelector("mat-icon") != null,
      ),
    ).toBe(true);
    const datatips = fixture.debugElement
      .queryAll(By.css("td.mat-column-passRate [aquaDatatipAlign]"))
      .map(
        (debug) =>
          (debug.injector.get(DatatipDirective).aquaDatatip() as DatatipModel)
            .sections?.[1]?.rows ?? [],
      );
    expect(datatips[0]).toEqual([
      { label: "Dec 4, 12 AM – 6 AM", value: "70%" },
      { label: "Change", value: "Up 10 pts" },
    ]);
    // 1 new; of the 6 insights before, 3 are not among the 3 recurring.
    // The server counted no pair, so the card says that 3 is a lower bound.
    expect(latest?.["insights"]).toMatch(/^4\s+1 new · 3 not seen$/);
    expect(readInsightsFootnote(fixture)).toBe(
      "At least 3 of the insights of the automatic investigation before were not seen again.",
    );
    // The table asks for each automatic row with the one before it.
    expect(api.getUnseenInsights).toHaveBeenCalledWith("travel_desk_agent", [
      ["inv-latest", "inv-prev"],
      ["inv-prev", "inv-older"],
    ]);
    expect(prev?.["insights"]).toBe("6");
    // An investigation a user started is not compared, and the oldest has
    // nothing before it.
    expect(manual?.["trigger"]).toBe("Manual");
    expect(manual?.["passRate"]).toBe("50%");
    expect(manual?.["insights"]).toBe("4");
    expect(older?.["passRate"]).toBe("75%");
    // No row lost a tenth of its sample: no warning.
    expect(el.querySelector('.status[data-key="lost"]')).toBeNull();
    // A cell is text and the shared status mark: no badge.
    expect(el.querySelector('td [data-presentation$="-badge"]')).toBeNull();
  });

  it("prints the count of the server for the insights that were not seen again, and no lower bound", async () => {
    // Of the 6 insights before, the server found 5 that were not seen
    // again: the 3 recurring ones here are older insights that came back.
    const { fixture, el, api } = configure(createApiStub({ "inv-latest": 5 }));
    const clean = {
      ...COUNTERS,
      trajectories_ingested_failed: 0,
      trajectories_unread: 0,
      trajectories_eval_errored: 0,
    };
    fixture.componentInstance.items.set([
      buildInvestigation("inv-latest", {
        window_start: "2026-12-04T06:00:00Z",
        window_end: "2026-12-04T12:00:00Z",
        counters: {
          ...clean,
          trajectories_eval_passed: 80,
          trajectories_eval_failed: 20,
          insights_created: 1,
          insights_recurring: 3,
        },
      }),
      buildInvestigation("inv-prev", {
        window_start: "2026-12-04T00:00:00Z",
        window_end: "2026-12-04T06:00:00Z",
        counters: {
          ...clean,
          trajectories_eval_passed: 70,
          trajectories_eval_failed: 30,
          insights_created: 0,
          insights_recurring: 6,
        },
      }),
    ]);
    fixture.detectChanges();
    const readNotes = () =>
      [...el.querySelectorAll("td.mat-column-insights")].map((cell) =>
        (cell.textContent ?? "").replace(/\s+/g, " ").trim(),
      );

    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(readNotes()).toEqual(["4 1 new · 5 not seen", "6"]);
    });
    expect(api.getUnseenInsights).toHaveBeenCalledWith("travel_desk_agent", [
      ["inv-latest", "inv-prev"],
    ]);
    expect(readInsightsFootnote(fixture)).toBe(
      "5 of the insights of the automatic investigation before were not seen again.",
    );
  });

  it("sorts by the header that is clicked, keeps a row without the value last, and folds only in the order of time", async () => {
    const { fixture, el } = configure();
    const clean = {
      ...COUNTERS,
      trajectories_ingested_failed: 0,
      trajectories_unread: 0,
      trajectories_eval_errored: 0,
    };
    const buildRated = (id: string, end: string, passed: number) =>
      buildInvestigation(id, {
        created_at: end,
        window_end: end,
        counters: {
          ...clean,
          trajectories_eval_passed: passed,
          trajectories_eval_failed: 100 - passed,
        },
      });
    const buildSkipped = (id: string, end: string) =>
      buildInvestigation(id, {
        status: "skipped",
        created_at: end,
        window_end: end,
        counters: undefined,
      });
    fixture.componentInstance.items.set([
      buildRated("inv-70", "2026-12-04T12:00:00Z", 70),
      buildSkipped("skip-3", "2026-12-04T06:00:00Z"),
      buildSkipped("skip-2", "2026-12-04T00:00:00Z"),
      buildSkipped("skip-1", "2026-12-03T18:00:00Z"),
      buildRated("inv-90", "2026-12-03T12:00:00Z", 90),
    ]);
    fixture.detectChanges();
    const rowIds = () =>
      [...el.querySelectorAll("a.row-link")].map((link) =>
        link.getAttribute("data-investigation-id"),
      );
    const header = (column: string) =>
      el.querySelector(
        `th.mat-column-${column} .mat-sort-header-container`,
      ) as HTMLElement;
    // The order of time: the three skipped investigations are one fold.
    expect(rowIds()).toEqual(["inv-70", "inv-90"]);
    expect(el.querySelectorAll("tr.fold-row").length).toBe(1);
    expect(
      el.querySelector("th.mat-column-window")?.getAttribute("aria-sort"),
    ).toBe("descending");

    // A number column starts with its highest value; a row without the
    // value stands last, and no fold stands in an order that is not time.
    header("passRate").click();
    fixture.detectChanges();
    expect(rowIds()).toEqual([
      "inv-90",
      "inv-70",
      "skip-3",
      "skip-2",
      "skip-1",
    ]);
    expect(el.querySelectorAll("tr.fold-row").length).toBe(0);
    expect(
      el.querySelector("th.mat-column-passRate")?.getAttribute("aria-sort"),
    ).toBe("descending");
    header("passRate").click();
    fixture.detectChanges();
    expect(rowIds()).toEqual([
      "inv-70",
      "inv-90",
      "skip-3",
      "skip-2",
      "skip-1",
    ]);

    // The oldest window first keeps the fold.
    header("window").click();
    fixture.detectChanges();
    header("window").click();
    fixture.detectChanges();
    expect(
      el.querySelector("th.mat-column-window")?.getAttribute("aria-sort"),
    ).toBe("ascending");
    expect(rowIds()).toEqual(["inv-90", "inv-70"]);
    expect(el.querySelectorAll("tr.fold-row").length).toBe(1);
  });

  it("compares a row with the scheduled investigation that ended last before it, in whatever order the other investigations arrive", async () => {
    const { fixture } = configure();
    const clean = {
      ...COUNTERS,
      trajectories_ingested_failed: 0,
      trajectories_unread: 0,
      trajectories_eval_errored: 0,
    };
    const buildRated = (
      id: string,
      start: string,
      end: string,
      passed: number,
    ): InvestigationListItem =>
      buildInvestigation(id, {
        window_start: start,
        window_end: end,
        counters: {
          ...clean,
          trajectories_eval_passed: passed,
          trajectories_eval_failed: 100 - passed,
        },
      });
    // One row on the page; the investigations before it are not rows and
    // arrive oldest first, as the list of the server does.
    fixture.componentInstance.items.set([
      buildRated(
        "inv-latest",
        "2026-12-04T06:00:00Z",
        "2026-12-04T12:00:00Z",
        80,
      ),
    ]);
    fixture.componentInstance.baseline.set([
      buildRated(
        "inv-oldest",
        "2026-12-01T06:00:00Z",
        "2026-12-01T12:00:00Z",
        92,
      ),
      buildRated(
        "inv-older",
        "2026-12-03T18:00:00Z",
        "2026-12-04T00:00:00Z",
        75,
      ),
      buildRated(
        "inv-prev",
        "2026-12-04T00:00:00Z",
        "2026-12-04T06:00:00Z",
        70,
      ),
    ]);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const table = await loader.getHarness(MatTableHarness);
    const [latest] = await Promise.all(
      (await table.getRows()).map((row) => row.getCellTextByColumnName()),
    );
    expect(latest?.["passRate"]).toMatch(/^80%\s+Up 10 pts$/);
    const [rows] = fixture.debugElement
      .queryAll(By.css("td.mat-column-passRate [aquaDatatipAlign]"))
      .map(
        (debug) =>
          (debug.injector.get(DatatipDirective).aquaDatatip() as DatatipModel)
            .sections?.[1]?.rows ?? [],
      );
    expect(rows).toEqual([
      { label: "Dec 4, 12 AM – 6 AM", value: "70%" },
      { label: "Change", value: "Up 10 pts" },
    ]);
  });

  it("names the status Waiting, the kinds of the trigger, the base of a share and the automatic investigation before in its cards", () => {
    const { fixture } = configure();
    fixture.detectChanges();
    const table = fixture.debugElement.query(
      By.directive(InvestigationRowsTableComponent),
    ).componentInstance as InvestigationRowsTableComponent;

    // "Scheduled" is a kind only: the status that waits is defined as
    // Waiting, and Stalled by its rule of 30 minutes.
    const status = table.headerTips.status.summary ?? "";
    expect(status).toContain(
      "Waiting: due at a set time after a deployment of the agent.",
    );
    expect(status).toContain(
      "Stalled: pending or running, with no update for 30 minutes.",
    );
    expect(status).not.toMatch(/scheduled|a long time|telemetry/);
    expect(table.headerTips.trigger.summary).toContain(
      "Scheduled, After deployment, Manual, Custom",
    );
    // The comparison is with the last automatic investigation, of either
    // kind, as `isAmbient` selects it.
    expect(table.passRateHeaderTip().summary).toContain(
      "against the automatic investigation before (scheduled or after deployment). An investigation started by a user is not compared.",
    );
    expect(table.headerTips.insights.summary).toContain(
      "the automatic investigation before",
    );

    const tips = (column: string) =>
      fixture.debugElement
        .queryAll(By.css(`td.mat-column-${column} [aquaDatatipAlign]`))
        .map(
          (debug) =>
            debug.injector.get(DatatipDirective).aquaDatatip() as DatatipModel,
        );
    // The 40 evaluated trajectories of a sample of more: the label says
    // which sample the rate is of.
    expect(tips("passRate")[0]?.sections?.[0]?.rows?.[0]).toEqual({
      label: "In the evaluated sample",
      value: "74 of 100 (74%)",
    });
    expect(
      tips("insights")[0]?.sections?.[0]?.rows?.map((row) => row.label),
    ).toEqual(["New", "Recurring occurrences"]);
    // The card of Evaluated counts the sample once, with its lost parts.
    const evaluated = tips("evaluated")[0]?.sections ?? [];
    expect(evaluated[0]?.rows).toContainEqual({
      label: "Sampled",
      value: "104",
    });
    expect(evaluated[1]?.rows).toEqual([
      { label: "Lost: evaluation errors", value: "2" },
      { label: "Lost: ingestion failed", value: "1" },
      { label: "Lost: left unread", value: "1" },
    ]);
  });
});
