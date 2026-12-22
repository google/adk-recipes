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
import { Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatButtonHarness } from "@angular/material/button/testing";
import { MatTableHarness } from "@angular/material/table/testing";
import { provideRouter } from "@angular/router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { provideAquaIcons } from "../shared/icon-registry";
import {
  type BarBucket,
  BarsPerDayChartComponent,
} from "./bars-per-day-chart.component";
import { ChartFrameComponent } from "./chart-frame.component";
import type { ChartBucket, ChartLegendItem } from "./chart-types";
import {
  type RateBucket,
  RateLineChartComponent,
} from "./rate-line-chart.component";
import { ShareBarComponent } from "./share-bar.component";
import { SparklineComponent } from "./sparkline.component";

/** One bucket per day, Nov 5 to Dec 5; Nov 8 has no value. */
function buildBuckets(count = 31): ChartBucket[] {
  return Array.from({ length: count }, (_, i) => {
    const key = new Date(Date.UTC(2026, 11, 5 - (count - 1 - i)))
      .toISOString()
      .slice(0, 10);
    const month = key.slice(5, 7) === "11" ? "Nov" : "Dec";
    const hasValue = i !== 3;
    return {
      key,
      label: `${month} ${Number(key.slice(8))}`,
      description: hasValue ? `${60 + i}% passed` : "no investigation",
      cells: hasValue ? [`${60 + i}%`, String(100 + i)] : ["—", "—"],
    };
  });
}

/**
 * The test runner has no layout, so the tests report the width of every
 * observed plot.
 */
function stubPlotWidth(): (width: number) => void {
  const reports: Array<(width: number) => void> = [];
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(
        callback: (entries: { contentRect: { width: number } }[]) => void,
      ) {
        reports.push((width) => callback([{ contentRect: { width } }]));
      }
      observe(): void {}
      disconnect(): void {}
    },
  );
  return (width) => {
    for (const report of reports) report(width);
  };
}

function pressKey(target: HTMLElement, key: string): KeyboardEvent {
  const event = new KeyboardEvent("keydown", {
    key,
    bubbles: true,
    cancelable: true,
  });
  target.dispatchEvent(event);
  return event;
}

@Component({
  imports: [ChartFrameComponent],
  template: `
    <aqua-chart-frame
      [buckets]="buckets()"
      [dataKeys]="dataKeys()"
      chartName="Pass rate per day"
      [ticks]="ticks"
      [plotHeightPx]="112"
      [restReadout]="restReadout"
      [tableColumns]="['Pass rate', 'Trajectories']"
      [bucketNoun]="bucketNoun()"
      [openAsTable]="openAsTable()"
      [minPitchPx]="minPitchPx()"
      [selectable]="selectable()"
      [selectedKey]="selectedKey()"
      (bucketSelected)="selectedKey.set($event)"
    >
      <span class="projected-mark"></span>
    </aqua-chart-frame>
    <aqua-chart-frame
      [buckets]="buckets()"
      [dataKeys]="dataKeys()"
      chartName="Second chart"
      [ticks]="ticks"
      [plotHeightPx]="112"
    />
  `,
})
class FrameHostComponent {
  readonly buckets = signal<readonly ChartBucket[]>(buildBuckets());
  readonly dataKeys = signal<ReadonlySet<string>>(
    new Set(
      buildBuckets()
        .filter((bucket) => bucket.description !== "no investigation")
        .map((bucket) => bucket.key),
    ),
  );
  readonly selectable = signal(false);
  readonly selectedKey = signal<string | null>(null);
  readonly bucketNoun = signal<"Day" | "Week">("Day");
  readonly openAsTable = signal(false);
  readonly minPitchPx = signal<number | null>(null);
  readonly restReadout = [
    { label: "Dec 3–5", value: "80%" },
    { label: "Nov 19 – Dec 2", value: "95%" },
  ];
  readonly ticks = [
    { value: 0.4, label: "40%" },
    { value: 0.6, label: "60%" },
    { value: 0.8, label: "80%" },
    { value: 1, label: "100%" },
  ];
}

describe("Chart frame", () => {
  let reportWidth: (width: number) => void;

  beforeEach(() => {
    reportWidth = stubPlotWidth();
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  function readText(element: Element | null): string {
    return (element?.textContent ?? "").replace(/\s+/g, " ").trim();
  }

  it("Chart frame is one tab stop: arrow keys move the active day, the readout and aria-activedescendant follow, Escape restores the rest readout", () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.detectChanges();
    reportWidth(1100);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    const first = host.querySelector("aqua-chart-frame") as HTMLElement;

    // One keyboard stop: the plot. The days are options, not tab stops.
    const stops = first.querySelectorAll('[tabindex="0"]');
    expect(stops.length).toBe(1);
    const plot = stops[0] as HTMLElement;
    expect(plot.getAttribute("role")).toBe("listbox");
    expect(plot.getAttribute("aria-orientation")).toBe("horizontal");
    expect(plot.getAttribute("aria-label")).toBe("Pass rate per day");
    const options = Array.from(
      plot.querySelectorAll<HTMLElement>('[role="option"]'),
    );
    expect(options.length).toBe(31);
    expect(options[30]?.getAttribute("aria-label")).toBe("Dec 5: 90% passed");
    expect(options[3]?.getAttribute("aria-label")).toBe(
      "Nov 8: no investigation",
    );
    for (const option of options) {
      expect(option.hasAttribute("tabindex")).toBe(false);
      // A chart that is not selectable does not announce "not selected".
      expect(option.hasAttribute("aria-selected")).toBe(false);
    }
    // Everything else inside the listbox is hidden from assistive technology.
    for (const child of Array.from(plot.children)) {
      expect(
        child.getAttribute("role") === "option" ||
          child.getAttribute("aria-hidden") === "true",
      ).toBe(true);
    }
    expect(plot.querySelector(".marks .projected-mark")).not.toBeNull();
    // Option ids are unique across the charts of a page.
    const ids = Array.from(host.querySelectorAll('[role="option"]')).map(
      (option) => option.id,
    );
    expect(new Set(ids).size).toBe(62);

    // At rest: the facts of the period, and no active descendant.
    const readout = first.querySelector(".aqua-chart-readout");
    expect(readText(readout)).toBe("Dec 3–5 80% Nov 19 – Dec 2 95%");
    expect(plot.hasAttribute("aria-activedescendant")).toBe(false);
    expect(readout?.hasAttribute("aria-live")).toBe(false);

    // Focus starts on the newest day that has a value.
    plot.dispatchEvent(new FocusEvent("focus"));
    fixture.detectChanges();
    expect(plot.getAttribute("aria-activedescendant")).toBe(options[30]?.id);
    expect(readText(readout)).toBe("Dec 5 · 90% passed");
    expect(options[30]?.classList.contains("active")).toBe(true);

    // The arrow keys move one day and do not wrap; handled keys do not
    // scroll the page.
    expect(pressKey(plot, "ArrowRight").defaultPrevented).toBe(true);
    fixture.detectChanges();
    expect(plot.getAttribute("aria-activedescendant")).toBe(options[30]?.id);
    pressKey(plot, "ArrowLeft");
    fixture.detectChanges();
    expect(plot.getAttribute("aria-activedescendant")).toBe(options[29]?.id);
    expect(readText(readout)).toBe("Dec 4 · 89% passed");
    expect(pressKey(plot, "Home").defaultPrevented).toBe(true);
    fixture.detectChanges();
    expect(readText(readout)).toBe("Nov 5 · 60% passed");
    pressKey(plot, "ArrowLeft");
    fixture.detectChanges();
    expect(plot.getAttribute("aria-activedescendant")).toBe(options[0]?.id);
    pressKey(plot, "End");
    fixture.detectChanges();
    expect(readText(readout)).toBe("Dec 5 · 90% passed");
    expect(pressKey(plot, " ").defaultPrevented).toBe(true);
    // A key the chart does not handle keeps its default.
    expect(pressKey(plot, "a").defaultPrevented).toBe(false);

    // Escape restores the rest readout.
    pressKey(plot, "Escape");
    fixture.detectChanges();
    expect(readText(readout)).toBe("Dec 3–5 80% Nov 19 – Dec 2 95%");
    expect(plot.hasAttribute("aria-activedescendant")).toBe(false);

    // The pointer makes a day active; leaving the plot, or moving focus
    // away, clears it.
    options[10]?.dispatchEvent(new Event("pointermove", { bubbles: true }));
    fixture.detectChanges();
    expect(readText(readout)).toBe("Nov 15 · 70% passed");
    plot.dispatchEvent(new Event("pointerleave"));
    fixture.detectChanges();
    expect(readText(readout)).toBe("Dec 3–5 80% Nov 19 – Dec 2 95%");
    plot.dispatchEvent(new FocusEvent("focus"));
    plot.dispatchEvent(new FocusEvent("focusout", { bubbles: true }));
    fixture.detectChanges();
    expect(plot.hasAttribute("aria-activedescendant")).toBe(false);
  });

  it("Chart frame selects a day with Enter, Space or a click only when it is selectable", () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    const plot = host.querySelector('[role="listbox"]') as HTMLElement;
    const options = Array.from(
      plot.querySelectorAll<HTMLElement>('[role="option"]'),
    );

    plot.dispatchEvent(new FocusEvent("focus"));
    pressKey(plot, "Enter");
    options[5]?.click();
    fixture.detectChanges();
    expect(fixture.componentInstance.selectedKey()).toBeNull();

    fixture.componentInstance.selectable.set(true);
    fixture.detectChanges();
    pressKey(plot, "End");
    pressKey(plot, "Enter");
    fixture.detectChanges();
    expect(fixture.componentInstance.selectedKey()).toBe("2026-12-05");
    expect(options[30]?.getAttribute("aria-selected")).toBe("true");
    expect(options[29]?.getAttribute("aria-selected")).toBe("false");
    // The selected day is visible in the chart: it alone carries the fill.
    expect(
      options.filter((option) => option.classList.contains("selected")),
    ).toEqual([options[30]]);
    pressKey(plot, "ArrowLeft");
    pressKey(plot, " ");
    fixture.detectChanges();
    expect(fixture.componentInstance.selectedKey()).toBe("2026-12-04");
    options[5]?.click();
    fixture.detectChanges();
    expect(fixture.componentInstance.selectedKey()).toBe("2026-11-10");
    expect(
      options.filter((option) => option.classList.contains("selected")),
    ).toEqual([options[5]]);

    // A selection that is passed in is not drawn on a chart that is not
    // selectable.
    fixture.componentInstance.selectable.set(false);
    fixture.detectChanges();
    expect(plot.querySelector(".col.selected")).toBeNull();
  });

  it("Chart frame names the tapped day: a tap ends the pointer, moves focus, and only then clicks", () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.detectChanges();
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;
    const plot = first.querySelector('[role="listbox"]') as HTMLElement;
    const options = Array.from(
      plot.querySelectorAll<HTMLElement>('[role="option"]'),
    );

    // The event order of a touch screen. Focus alone would name the newest
    // day; the click names the day under the finger.
    plot.dispatchEvent(new Event("pointerleave"));
    plot.dispatchEvent(new FocusEvent("focus"));
    options[10]?.click();
    fixture.detectChanges();
    expect(
      first.querySelector(".aqua-chart-readout")?.textContent?.trim(),
    ).toBe("Nov 15 · 70% passed");
    expect(plot.getAttribute("aria-activedescendant")).toBe(options[10]?.id);
    expect(fixture.componentInstance.selectedKey()).toBeNull();
  });

  it("Chart frame draws four ticks with one hairline each and labels the newest day, with the month where it changes", () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.detectChanges();
    reportWidth(1100);
    fixture.detectChanges();
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;

    expect(
      Array.from(first.querySelectorAll(".y-axis .tick")).map((tick) =>
        tick.textContent?.trim(),
      ),
    ).toEqual(["100%", "80%", "60%", "40%"]);
    expect(first.querySelectorAll(".grid-lines .grid-line").length).toBe(4);
    expect(first.querySelector(".y-axis")?.getAttribute("aria-hidden")).toBe(
      "true",
    );
    // No legend row for one series with every day drawn.
    expect(first.querySelector(".aqua-chart-legend-row")).toBeNull();

    const readLabels = () =>
      Array.from(first.querySelectorAll(".x-axis .x-label"))
        .map((label) => label.textContent?.trim() ?? "")
        .filter((label) => label !== "");
    // 31 days, at most ten labels, counted from the newest day.
    expect(readLabels()).toEqual([
      "Nov 7",
      "11",
      "15",
      "19",
      "23",
      "27",
      "Dec 1",
      "5",
    ]);

    // A narrow plot has fewer labels; each keeps room for a month.
    reportWidth(280);
    fixture.detectChanges();
    expect(readLabels()).toEqual([
      "Nov 5",
      "10",
      "15",
      "20",
      "25",
      "30",
      "Dec 5",
    ]);
    expect(first.querySelectorAll('[role="option"]').length).toBe(31);

    // 14 days: at most ten labels, so every second day from the newest; the
    // first day has none.
    const fortnight = buildBuckets(14);
    fixture.componentInstance.buckets.set(fortnight);
    fixture.componentInstance.dataKeys.set(
      new Set(fortnight.map((bucket) => bucket.key)),
    );
    reportWidth(1100);
    fixture.detectChanges();
    expect(readLabels()).toEqual([
      "Nov 23",
      "25",
      "27",
      "29",
      "Dec 1",
      "3",
      "5",
    ]);
  });

  it("Chart frame names weeks: the Week header, labels from the Monday of each week, and the weeks a narrow plot shows", async () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    // Twelve weeks, each keyed by its Monday and labeled by its range.
    const weeks: ChartBucket[] = Array.from({ length: 12 }, (_, i) => {
      const monday = new Date(Date.UTC(2026, 8, 14 + i * 7));
      return {
        key: monday.toISOString().slice(0, 10),
        label: `Week ${i + 1}`,
        description: `${80 + i}%`,
        cells: [`${80 + i}%`, String(i)],
      };
    });
    fixture.componentInstance.buckets.set(weeks);
    fixture.componentInstance.dataKeys.set(
      new Set(weeks.map((bucket) => bucket.key)),
    );
    fixture.componentInstance.bucketNoun.set("Week");
    fixture.componentInstance.minPitchPx.set(12);
    fixture.detectChanges();
    reportWidth(1100);
    fixture.detectChanges();
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;

    // The label under the plot is made from the key, not from the range.
    expect(
      Array.from(first.querySelectorAll(".x-axis .x-label"))
        .map((label) => label.textContent?.trim() ?? "")
        .filter((label) => label !== ""),
    ).toEqual(["Sep 21", "Oct 5", "19", "Nov 2", "16", "30"]);
    expect(first.querySelector(".aqua-chart-legend-row")).toBeNull();

    // 100px hold eight weeks of 12px.
    reportWidth(100);
    fixture.detectChanges();
    expect(first.querySelectorAll('[role="option"]').length).toBe(8);
    expect(
      first.querySelector(".aqua-chart-legend-row")?.textContent?.trim(),
    ).toBe("Last 8 weeks shown");

    const loader = TestbedHarnessEnvironment.loader(fixture);
    const toggle = await loader.getHarness(
      MatButtonHarness.with({
        selector: 'button[aria-label="View as table: Pass rate per day"]',
      }),
    );
    await toggle.click();
    const table = await loader.getHarness(MatTableHarness);
    expect(
      await (await table.getHeaderRows())[0]?.getCellTextByIndex(),
    ).toEqual(["Week", "Pass rate", "Trajectories"]);
    expect((await table.getRows()).length).toBe(12);
  });

  it("Chart frame clears the active day when a narrower plot no longer draws it", () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.componentInstance.minPitchPx.set(12);
    fixture.detectChanges();
    reportWidth(1100);
    fixture.detectChanges();
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;
    const plot = first.querySelector('[role="listbox"]') as HTMLElement;
    const readout = first.querySelector(".aqua-chart-readout");

    plot.dispatchEvent(new FocusEvent("focus"));
    pressKey(plot, "Home");
    fixture.detectChanges();
    expect(readout?.textContent?.trim()).toBe("Nov 5 · 60% passed");
    expect(plot.hasAttribute("aria-activedescendant")).toBe(true);

    // 120px hold the newest ten days; Nov 5 is not one of them.
    reportWidth(120);
    fixture.detectChanges();
    expect(first.querySelectorAll('[role="option"]').length).toBe(10);
    expect(plot.hasAttribute("aria-activedescendant")).toBe(false);
    expect(readout?.textContent).toContain("Dec 3–5");
  });

  it("Chart frame offers the days that have a value as a mat-table behind the toggle", async () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const toggle = await loader.getHarness(
      MatButtonHarness.with({
        selector: 'button[aria-label="View as table: Pass rate per day"]',
      }),
    );
    const toggleHost = await toggle.host();
    expect(await toggleHost.getAttribute("aria-pressed")).toBe("false");
    await toggle.click();
    expect(await toggleHost.getAttribute("aria-pressed")).toBe("true");
    expect(await toggleHost.getAttribute("aria-label")).toBe(
      "View as chart: Pass rate per day",
    );

    const table = await loader.getHarness(MatTableHarness);
    expect(await (await table.host()).getAttribute("aria-label")).toBe(
      "Pass rate per day",
    );
    const headers = await (
      await table.getHeaderRows()
    )[0]?.getCellTextByIndex();
    expect(headers).toEqual(["Day", "Pass rate", "Trajectories"]);
    // Nov 8 has no value, so it has no row.
    const rows = await table.getRows();
    expect(rows.length).toBe(30);
    expect(await rows[0]?.getCellTextByIndex()).toEqual([
      "Nov 5",
      "60%",
      "100",
    ]);
    expect(await rows[2]?.getCellTextByIndex()).toEqual([
      "Nov 7",
      "62%",
      "102",
    ]);
    expect(await rows[3]?.getCellTextByIndex()).toEqual([
      "Nov 9",
      "64%",
      "104",
    ]);
    expect(await rows[29]?.getCellTextByIndex()).toEqual([
      "Dec 5",
      "90%",
      "130",
    ]);
    // The table replaces the plot.
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;
    expect(first.querySelector('[role="listbox"]')).toBeNull();
  });

  it("Chart frame opens as a table when the page asks for it, and the toggle leads to the chart", async () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.componentInstance.openAsTable.set(true);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;

    expect(first.querySelector('[role="listbox"]')).toBeNull();
    const table = await loader.getHarness(MatTableHarness);
    expect((await table.getRows()).length).toBe(30);
    const toggle = await loader.getHarness(
      MatButtonHarness.with({
        selector: 'button[aria-label="View as chart: Pass rate per day"]',
      }),
    );
    expect(await (await toggle.host()).getAttribute("aria-pressed")).toBe(
      "true",
    );
    await toggle.click();
    expect(first.querySelector('[role="listbox"]')).not.toBeNull();
    // The reader's choice stays when the page's wish changes back.
    fixture.componentInstance.openAsTable.set(false);
    fixture.detectChanges();
    expect(first.querySelector('[role="listbox"]')).not.toBeNull();
  });

  it("Chart frame shows an empty state without a toggle when no bucket has a value", () => {
    const fixture = TestBed.createComponent(FrameHostComponent);
    fixture.componentInstance.dataKeys.set(new Set());
    fixture.detectChanges();
    const first = (fixture.nativeElement as HTMLElement).querySelector(
      "aqua-chart-frame",
    ) as HTMLElement;
    expect(first.querySelector("p.aqua-empty-line")?.textContent).toContain(
      "No data yet.",
    );
    expect(first.querySelector("button")).toBeNull();
    expect(first.querySelector('[role="listbox"]')).toBeNull();

    // No bucket at all is empty too, whatever keys are passed.
    fixture.componentInstance.buckets.set([]);
    fixture.componentInstance.dataKeys.set(new Set(["2026-12-05"]));
    fixture.detectChanges();
    expect(first.querySelector("p.aqua-empty-line")).not.toBeNull();
    // A block without content is one sentence, not the centered part.
    expect(first.querySelector("aqua-empty-state")).toBeNull();
    expect(first.querySelector("button")).toBeNull();
  });
});

function buildRateBuckets(rates: readonly (number | null)[]): RateBucket[] {
  return buildBuckets(rates.length).map((bucket, index) => ({
    ...bucket,
    rate: rates[index] ?? null,
  }));
}

@Component({
  imports: [RateLineChartComponent],
  template: `
    <aqua-rate-line-chart
      [buckets]="buckets()"
      chartName="Pass rate per day"
      [tableColumns]="['Pass rate', 'Trajectories']"
    />
  `,
})
class LineHostComponent {
  readonly buckets = signal<readonly RateBucket[]>(
    buildRateBuckets([0.9, 0.8, null, 0.7, null, 0.95, 1, 0.6]),
  );
}

describe("RateLineChart", () => {
  let reportWidth: (width: number) => void;

  beforeEach(() => {
    reportWidth = stubPlotWidth();
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("RateLineChart draws one path per run of adjacent days, breaks at a day without a rate, and puts one dot on the last point", () => {
    const fixture = TestBed.createComponent(LineHostComponent);
    fixture.detectChanges();
    reportWidth(800);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // Three runs: two days, one day alone, three days. A run of one day is
    // a dot, not a path.
    const paths = Array.from(host.querySelectorAll("svg.line-layer path"));
    expect(paths.map((path) => path.getAttribute("d"))).toEqual([
      // 8 columns of 100px, centers at 50, 150, …; 144px from 40% to 100%.
      "M50 24L150 48",
      "M550 12L650 0L750 96",
    ]);
    for (const path of paths) {
      expect(path.classList.contains("line")).toBe(true);
      // Straight segments only.
      expect(path.getAttribute("d")).toMatch(/^M[\d. ]+(L[\d. ]+)+$/);
    }
    // One dot on the day alone and one on the last point; none on the
    // points inside a run.
    const dots = Array.from(host.querySelectorAll("svg.line-layer circle"));
    expect(
      dots.map((dot) => [
        dot.getAttribute("cx"),
        dot.getAttribute("cy"),
        dot.getAttribute("r"),
      ]),
    ).toEqual([
      ["350", "72", "4"],
      ["750", "96", "4"],
    ]);
    // The marks are hidden from assistive technology; the days are options.
    expect(
      host.querySelector("svg.line-layer")?.closest('[aria-hidden="true"]'),
    ).not.toBeNull();
    expect(host.querySelectorAll('[role="option"]').length).toBe(8);

    // The last day stands alone: it is one dot, not two.
    fixture.componentInstance.buckets.set(
      buildRateBuckets([0.9, 0.8, null, 0.7]),
    );
    fixture.detectChanges();
    expect(host.querySelectorAll("svg.line-layer path").length).toBe(1);
    expect(host.querySelectorAll("svg.line-layer circle").length).toBe(1);

    // The last result is not on the last day: the dot stays on the result.
    fixture.componentInstance.buckets.set(
      buildRateBuckets([0.9, 0.8, null, null]),
    );
    fixture.detectChanges();
    expect(host.querySelectorAll("svg.line-layer path").length).toBe(1);
    expect(
      host.querySelector("svg.line-layer circle")?.getAttribute("cx"),
    ).toBe("300");

    // A rate outside 0 to 1 is drawn on the edge of the plot, not beyond.
    fixture.componentInstance.buckets.set(buildRateBuckets([1.4, 0.5]));
    fixture.detectChanges();
    expect(host.querySelector("svg.line-layer path")?.getAttribute("d")).toBe(
      "M200 0L600 120",
    );

    // A rate that is not a finite number is no rate: it breaks the line and
    // never reaches the drawing.
    fixture.componentInstance.buckets.set(
      buildRateBuckets([0.9, Number.NaN, 0.8, Number.POSITIVE_INFINITY]),
    );
    fixture.detectChanges();
    expect(host.querySelectorAll("svg.line-layer path").length).toBe(0);
    expect(
      Array.from(host.querySelectorAll("svg.line-layer circle")).map((dot) =>
        dot.getAttribute("cx"),
      ),
    ).toEqual(["100", "500"]);
    expect(host.querySelector("svg.line-layer")?.innerHTML).not.toContain(
      "NaN",
    );
  });

  it("RateLineChart starts the axis at 40%, or at 0% when a rate is under 45%, always with four ticks", () => {
    const fixture = TestBed.createComponent(LineHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    const readTicks = () =>
      Array.from(host.querySelectorAll(".y-axis .tick")).map((tick) =>
        tick.textContent?.trim(),
      );
    expect(readTicks()).toEqual(["100%", "80%", "60%", "40%"]);

    fixture.componentInstance.buckets.set(buildRateBuckets([0.9, 0.44, 0]));
    fixture.detectChanges();
    reportWidth(300);
    fixture.detectChanges();
    expect(readTicks()).toEqual(["100%", "67%", "33%", "0%"]);
    // 0% sits on the bottom grid line.
    expect(
      host.querySelector("svg.line-layer circle")?.getAttribute("cy"),
    ).toBe("144");
  });

  it("RateLineChart renders top-lane deployment dots, grouped span bars, resting drop-lines, and a hover popover", () => {
    const fixture = TestBed.createComponent(LineHostComponent);
    const base = buildRateBuckets(
      Array.from({ length: 16 }, (_, i) => (i === 5 ? null : 0.9 - i * 0.01)),
    );
    const withDeploys: RateBucket[] = base.map((bucket, idx) => {
      if (idx === 3) {
        return {
          ...bucket,
          deployments: [
            { deployed_at: `${bucket.key}T15:42:00Z`, revision: "11" },
          ],
          badge: { label: "revision 11", detail: "3:42 PM UTC" },
          hasMarker: true,
        };
      }
      if (idx === 12) {
        return {
          ...bucket,
          deployments: [
            { deployed_at: `${bucket.key}T18:10:00Z`, revision: "13" },
          ],
          badge: { label: "revision 13", detail: "6:10 PM UTC" },
          hasMarker: true,
        };
      }
      if (idx === 13) {
        return {
          ...bucket,
          deployments: [
            { deployed_at: `${bucket.key}T11:20:00Z`, revision: "14" },
            { deployed_at: `${bucket.key}T17:45:00Z`, revision: "15" },
          ],
          badge: {
            label: "2 deployments (revisions 14–15)",
            detail: "latest 5:45 PM UTC",
          },
          hasMarker: true,
        };
      }
      return bucket;
    });
    fixture.componentInstance.buckets.set(withDeploys);
    fixture.detectChanges();
    reportWidth(560);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    expect(host.querySelectorAll(".deploy-top-lane .deploy-dot").length).toBe(
      3,
    );
    expect(
      host.querySelectorAll("svg.line-layer line.deploy-guide").length,
    ).toBe(3);
    // Adjacent columns 12 & 13 merge into one connected span bar + range label.
    expect(host.querySelectorAll(".deploy-top-lane .span-bar").length).toBe(1);
    expect(
      [...host.querySelectorAll(".deploy-top-lane .span-label")].map((el) =>
        el.textContent?.trim(),
      ),
    ).toEqual(["r11", "r13–15"]);
    expect(host.querySelector(".aqua-chart-legend")?.textContent).toContain(
      "Agent deployed",
    );

    // Focusing/hovering the multi-deploy column opens the side-anchored popover and readout badge.
    const dotHits = host.querySelectorAll(".deploy-top-lane .top-dot-hit");
    dotHits[2]?.dispatchEvent(new Event("pointerenter"));
    fixture.detectChanges();
    expect(
      host.querySelector(".aqua-chart-readout-badge")?.textContent,
    ).toContain("2 deployments (revisions 14–15)");
    const popover = host.querySelector(".deploy-popover");
    expect(popover).not.toBeNull();
    expect(popover?.textContent).toContain("revision 15");
    expect(popover?.textContent).toContain("5:45 PM UTC");
    expect(popover?.textContent).toContain("revision 14");
    expect(popover?.textContent).toContain("11:20 AM UTC");
  });

  it("RateLineChart draws at the measured width, not as a scaled picture", () => {
    const fixture = TestBed.createComponent(LineHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    // Nothing is drawn before the plot is measured.
    expect(host.querySelector("svg.line-layer")).toBeNull();

    for (const width of [320, 1100]) {
      reportWidth(width);
      fixture.detectChanges();
      const svg = host.querySelector("svg.line-layer");
      expect(svg?.getAttribute("viewBox")).toBe(`0 0 ${width} 144`);
      expect(svg?.getAttribute("width")).toBe(String(width));
      expect(svg?.getAttribute("height")).toBe("144");
      expect(svg?.hasAttribute("preserveAspectRatio")).toBe(false);
      // Every day is drawn at every width.
      expect(host.querySelectorAll('[role="option"]').length).toBe(8);
      expect(host.querySelector(".aqua-chart-legend-row")).toBeNull();
    }
  });

  it("RateLineChart shows an empty state when no day has a rate", () => {
    const fixture = TestBed.createComponent(LineHostComponent);
    fixture.componentInstance.buckets.set(buildRateBuckets([null, null]));
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    expect(host.querySelector("p.aqua-empty-line")?.textContent).toContain(
      "No pass rate yet.",
    );
    expect(host.querySelector("svg.line-layer")).toBeNull();
  });
});

function buildBarBuckets(
  values: readonly (number | null)[],
  failed: readonly number[] = [],
): BarBucket[] {
  return buildBuckets(values.length).map((bucket, index) => ({
    ...bucket,
    value: values[index] ?? null,
    ...(failed[index] ? { failed: failed[index] } : {}),
  }));
}

@Component({
  imports: [BarsPerDayChartComponent],
  template: `
    <aqua-bars-per-day-chart
      [buckets]="buckets()"
      chartName="Investigations per day"
      tone="positive"
      [ticks]="ticks"
      [legend]="legend()"
      [tableColumns]="['Finished', 'Failed']"
    />
  `,
})
class BarsHostComponent {
  readonly buckets = signal<readonly BarBucket[]>(
    buildBarBuckets([4, 2, null, 0, 59, 3, 0, 6], [0, 0, 0, 0, 1, 1, 2, 0]),
  );
  readonly legend = signal<readonly ChartLegendItem[]>([
    { label: "Finished", tone: "positive" },
    { label: "Failed", tone: "failed" },
  ]);
  readonly ticks = [
    { value: 0, label: "0" },
    { value: 20, label: "20" },
    { value: 40, label: "40" },
    { value: 60, label: "60" },
  ];
}

describe("BarsPerDayChart", () => {
  let reportWidth: (width: number) => void;

  beforeEach(() => {
    reportWidth = stubPlotWidth();
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  /** The heights of the parts of each day, failed part first. */
  function readBars(host: HTMLElement): string[][] {
    return Array.from(host.querySelectorAll(".bars .bar-col")).map((col) =>
      Array.from(col.querySelectorAll<HTMLElement>(".bar")).map(
        (bar) =>
          `${bar.classList.contains("aqua-chart-mark-failed") ? "failed" : "first"} ${bar.style.height}`,
      ),
    );
  }

  it("BarsPerDayChart has the deployment lane of the line chart above a day with a deployment, and its line behind the bars", () => {
    const fixture = TestBed.createComponent(BarsHostComponent);
    fixture.detectChanges();
    reportWidth(800);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    // Without a deployment: no lane.
    expect(host.querySelector("aqua-deploy-lane")).toBeNull();

    const buckets = buildBarBuckets([4, 2, null, 0, 59, 3, 0, 6]);
    const deployDay = buckets[2];
    fixture.componentInstance.buckets.set(
      buckets.map((bucket) =>
        bucket === deployDay
          ? {
              ...bucket,
              deployments: [
                { deployed_at: `${bucket.key}T17:12:00Z`, revision: "16" },
              ],
            }
          : bucket,
      ),
    );
    fixture.detectChanges();
    // The lane needs one more pass: the chart reads its lines from it.
    fixture.detectChanges();

    const lane = host.querySelector("aqua-deploy-lane");
    expect(lane?.classList.contains("deploy-top-lane")).toBe(true);
    expect(lane?.getAttribute("aria-hidden")).toBe("true");
    expect(lane?.querySelectorAll(".deploy-dot").length).toBe(1);
    expect(lane?.querySelector(".span-label")?.textContent?.trim()).toBe(
      "r16 · 5:12 PM",
    );
    // One line, in the layer that stands before the bars in the plot.
    const guides = host.querySelectorAll("svg.guide-layer line.deploy-guide");
    expect(guides.length).toBe(1);
    // The center of the third of eight columns of 100px.
    expect(guides[0]?.getAttribute("x1")).toBe("250");
    const layer = host.querySelector("svg.guide-layer") as Element;
    const bars = host.querySelector(".bars") as Element;
    expect(
      layer.compareDocumentPosition(bars) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("BarsPerDayChart draws 8px bars with a flat baseline, a failed part in the error color, and a legend only for two parts", () => {
    const fixture = TestBed.createComponent(BarsHostComponent);
    fixture.detectChanges();
    reportWidth(800);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // 112px for 60. A part above zero is at least 4px high.
    expect(readBars(host)).toEqual([
      ["first 7px"],
      ["first 4px"],
      // No data: no bar.
      [],
      // Zero: no bar either; the description of the day says so.
      [],
      // 59 + 1 fills the axis: the failed part keeps 4px, the gap 2px, and
      // the first part gives way, so the bar ends at the top grid line.
      ["failed 4px", "first 106px"],
      ["failed 4px", "first 6px"],
      // Only failed: one part, on the baseline.
      ["failed 4px"],
      ["first 11px"],
    ]);
    for (const col of Array.from(host.querySelectorAll(".bars .bar-col"))) {
      const heights = Array.from(col.querySelectorAll<HTMLElement>(".bar")).map(
        (bar) => Number.parseFloat(bar.style.height),
      );
      const gaps = Math.max(0, heights.length - 1) * 2;
      expect(heights.reduce((sum, h) => sum + h, gaps)).toBeLessThanOrEqual(
        112,
      );
    }
    // The first part is flat on both ends only under a failed part.
    const firstParts = Array.from(
      host.querySelectorAll(".bars .bar.aqua-chart-mark-positive"),
    );
    expect(
      firstParts.map((bar) => bar.classList.contains("under-part")),
    ).toEqual([false, false, true, true, false]);
    // The marks are hidden from assistive technology; each day is an option.
    expect(
      host.querySelector(".bars")?.closest('[aria-hidden="true"]'),
    ).not.toBeNull();
    expect(host.querySelectorAll('[role="option"]').length).toBe(8);

    // Two series: a legend with one round swatch each.
    const legend = host.querySelector(".aqua-chart-legend");
    expect(legend?.getAttribute("aria-hidden")).toBe("true");
    expect(
      Array.from(legend?.querySelectorAll(".aqua-chart-legend-item") ?? []).map(
        (item) => [
          item.textContent?.trim(),
          item.querySelector(".aqua-chart-swatch")?.className,
        ],
      ),
    ).toEqual([
      ["Finished", "aqua-chart-swatch aqua-chart-mark-positive"],
      ["Failed", "aqua-chart-swatch aqua-chart-mark-failed"],
    ]);

    // One series: no legend.
    fixture.componentInstance.legend.set([{ label: "Share", tone: "first" }]);
    fixture.detectChanges();
    expect(host.querySelector(".aqua-chart-legend-row")).toBeNull();

    // A value above the axis is drawn to the top, not beyond.
    fixture.componentInstance.buckets.set(buildBarBuckets([90, 30]));
    fixture.detectChanges();
    expect(readBars(host)).toEqual([["first 112px"], ["first 56px"]]);

    // A value that is not a finite number is no data: no bar, no height.
    fixture.componentInstance.buckets.set(
      buildBarBuckets([Number.NaN, 30, Number.POSITIVE_INFINITY]),
    );
    fixture.detectChanges();
    expect(readBars(host)).toEqual([[], ["first 56px"], []]);
  });

  it("BarsPerDayChart shows the newest days that fit under 12px per day and says how many", async () => {
    const fixture = TestBed.createComponent(BarsHostComponent);
    fixture.componentInstance.buckets.set(
      buildBarBuckets(Array.from({ length: 31 }, (_, i) => i + 1)),
    );
    fixture.componentInstance.legend.set([]);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    expect(host.querySelectorAll('[role="option"]').length).toBe(31);

    // 31 days fit at 12px each from 372px.
    reportWidth(372);
    fixture.detectChanges();
    expect(host.querySelectorAll('[role="option"]').length).toBe(31);
    expect(host.querySelector(".aqua-chart-legend-row")).toBeNull();

    // 320px holds 26 days: the newest 26 are drawn, with their bars.
    reportWidth(320);
    fixture.detectChanges();
    const options = Array.from(host.querySelectorAll('[role="option"]'));
    expect(options.length).toBe(26);
    expect(options[0]?.getAttribute("aria-label")).toContain("Nov 10");
    expect(options[25]?.getAttribute("aria-label")).toContain("Dec 5");
    expect(readBars(host).length).toBe(26);
    expect(readBars(host)[25]).toEqual(["first 58px"]);
    // The note is drawn without a legend and is not hidden from assistive
    // technology.
    const note = host.querySelector(".aqua-chart-legend-row");
    expect(note?.textContent?.trim()).toBe("Last 26 days shown");
    expect(note?.closest('[aria-hidden="true"]')).toBeNull();
    expect(host.querySelector(".aqua-chart-legend")).toBeNull();

    // The table view keeps every day.
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const toggle = await loader.getHarness(
      MatButtonHarness.with({
        selector: 'button[aria-label="View as table: Investigations per day"]',
      }),
    );
    await toggle.click();
    const table = await loader.getHarness(MatTableHarness);
    expect((await table.getRows()).length).toBe(31);
  });

  it("BarsPerDayChart shows an empty state when no day has data", () => {
    const fixture = TestBed.createComponent(BarsHostComponent);
    fixture.componentInstance.buckets.set(buildBarBuckets([null, null, null]));
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    expect(host.querySelector("p.aqua-empty-line")?.textContent).toContain(
      "No daily data yet.",
    );
    expect(host.querySelector(".bars")).toBeNull();
  });
});

@Component({
  imports: [ShareBarComponent],
  template: `<aqua-share-bar [share]="share()" label="12 of 320 failed" />`,
})
class ShareBarHostComponent {
  readonly share = signal(12 / 320);
}

describe("ShareBar", () => {
  it("ShareBar fills the failed share and carries its label", () => {
    const fixture = TestBed.createComponent(ShareBarHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    const track = host.querySelector(".aqua-chart-track") as HTMLElement;
    expect(track.getAttribute("role")).toBe("img");
    expect(track.getAttribute("aria-label")).toBe("12 of 320 failed");
    const readPart = () =>
      track.querySelector<HTMLElement>(".part.aqua-chart-mark-failed");
    expect(readPart()?.style.width).toBe("3.75%");
    // No readout, no legend, no toggle and no keyboard stop.
    expect(host.querySelector("button, [tabindex], p")).toBeNull();
    expect(host.textContent?.trim()).toBe("");

    // Nothing failed: an empty track.
    fixture.componentInstance.share.set(0);
    fixture.detectChanges();
    expect(readPart()).toBeNull();

    // A share outside 0 to 1, or not a number, never draws past the track.
    fixture.componentInstance.share.set(1.4);
    fixture.detectChanges();
    expect(readPart()?.style.width).toBe("100%");
    fixture.componentInstance.share.set(-0.2);
    fixture.detectChanges();
    expect(readPart()).toBeNull();
    fixture.componentInstance.share.set(Number.NaN);
    fixture.detectChanges();
    expect(readPart()).toBeNull();
  });
});

describe("Sparkline", () => {
  it("Sparkline breaks the line at a value that is not a finite number and keeps every mark inside its box", () => {
    const fixture = TestBed.createComponent(SparklineComponent);
    fixture.componentRef.setInput("label", "Last 5 days");
    fixture.componentRef.setInput("values", [
      1,
      2,
      Number.NaN,
      Number.POSITIVE_INFINITY,
      -3,
    ]);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // The scale runs from zero to 2, the highest finite value.
    const paths = [...host.querySelectorAll("path.line")];
    expect(paths.map((path) => path.getAttribute("d"))).toEqual([
      "M2 10 L19 2",
    ]);
    // The value under zero has no neighbor: a dot on the zero line.
    const dots = [...host.querySelectorAll("circle.dot")];
    expect(dots.map((dot) => dot.getAttribute("cx"))).toEqual(["70"]);
    expect(dots.map((dot) => dot.getAttribute("cy"))).toEqual(["18"]);
    expect(host.innerHTML).not.toContain("NaN");
  });
});
