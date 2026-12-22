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

import { LiveAnnouncer } from "@angular/cdk/a11y";
import { TestbedHarnessEnvironment } from "@angular/cdk/testing/testbed";
import { Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatButtonHarness } from "@angular/material/button/testing";
import { MatCardHarness } from "@angular/material/card/testing";
import { MatExpansionPanelHarness } from "@angular/material/expansion/testing";
import { MatProgressBarHarness } from "@angular/material/progress-bar/testing";
import { provideRouter } from "@angular/router";
import { describe, expect, it, vi } from "vitest";
import { HttpError, ReadTimeoutError } from "../lib/aqua-types";
import { deriveAmbientVerdict } from "../lib/status-display";
import { provideAquaIcons } from "../shared/icon-registry";
import { EmptyStateComponent } from "./empty-state.component";
import { ErrorStateComponent } from "./error-state.component";
import { type KpiItem, KpiStripComponent } from "./kpi-strip.component";
import { LoadingStateComponent } from "./loading-state.component";
import { PageFrameComponent } from "./page-frame.component";
import { SectionSheetComponent } from "./section-sheet.component";

@Component({
  imports: [PageFrameComponent],
  template: `
    <aqua-page-frame
      heading="Overview"
      subtitle="Travel desk monitoring"
      [backLink]="backLink()"
      backLabel="Investigations"
      [refreshable]="true"
      [refreshing]="refreshing()"
      (refresh)="refreshCount.set(refreshCount() + 1)"
    >
      <span aquaPageActions>Extra action</span>
      <p class="body-marker">Page body</p>
    </aqua-page-frame>
  `,
})
class PageFrameHostComponent {
  readonly backLink = signal<string | null>("/investigations");
  readonly refreshing = signal(false);
  readonly refreshCount = signal(0);
}

@Component({
  imports: [ErrorStateComponent, PageFrameComponent],
  template: `
    <aqua-page-frame
      heading="Insights"
      refreshTooltip="Refresh insights"
      [refreshable]="true"
      [refreshing]="refreshing()"
      (refresh)="refreshing.set(true)"
    >
      @if (error(); as err) {
        <aqua-error-state leadIn="Couldn't load the insights" [error]="err" />
      }
    </aqua-page-frame>
  `,
})
class RefreshOutcomeHostComponent {
  readonly refreshing = signal(false);
  readonly error = signal<unknown>(null);
}

@Component({
  imports: [SectionSheetComponent],
  template: `
    <aqua-section-sheet
      heading="Pipeline"
      subtitle="Last 14 days"
      [padding]="padding()"
      [bare]="bare()"
    >
      <span aquaSectionActions>View all</span>
      <p>Sheet content</p>
    </aqua-section-sheet>
  `,
})
class SectionSheetHostComponent {
  readonly padding = signal<"default" | "flush">("default");
  readonly bare = signal(false);
}

@Component({
  imports: [PageFrameComponent, SectionSheetComponent],
  template: `
    <aqua-page-frame
      heading="Insights"
      [subtitle]="subtitle()"
      [reserveSubtitle]="true"
    >
      <aqua-section-sheet
        heading="Recent investigations"
        [subtitle]="subtitle()"
        [reserveSubtitle]="true"
      >
        <span aquaSectionActions>Filter</span>
        <p>Rows</p>
      </aqua-section-sheet>
    </aqua-page-frame>
  `,
})
class ReservedSubtitleHostComponent {
  readonly subtitle = signal<string | null>("5 most recent");
}

@Component({
  imports: [KpiStripComponent],
  template: `<aqua-kpi-strip [items]="items()" ariaLabel="Summary metrics" />`,
})
class KpiStripHostComponent {
  readonly items = signal<readonly KpiItem[]>([
    {
      id: "status",
      label: "Status",
      value: "Watching",
      status: deriveAmbientVerdict("watching"),
    },
    {
      id: "pass-rate",
      label: "Pass rate",
      value: "74%",
      detail: "14d",
      routerLink: "/investigations",
    },
  ]);
}

@Component({
  imports: [EmptyStateComponent, ErrorStateComponent, LoadingStateComponent],
  template: `
    <aqua-empty-state
      heading="No insights yet"
      description="Run an investigation to populate findings."
      icon="lightbulb"
    />
    <aqua-error-state
      [error]="error()"
      leadIn="Couldn't load the totals"
      (retry)="retries.set(retries() + 1)"
    />
    <aqua-loading-state label="Loading the overview…" [rows]="2" />
  `,
})
class StatesHostComponent {
  readonly error = signal<unknown>(new ReadTimeoutError("GET /api/home"));
  readonly retries = signal(0);
}

describe("Design layout and state components", () => {
  it("PageFrame renders heading, back link, actions, and fires refresh", async () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(PageFrameHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const h1 = fixture.nativeElement.querySelector("h1") as HTMLElement;
    expect(h1.textContent?.trim()).toBe("Overview");
    expect(fixture.nativeElement.textContent).toContain(
      "Travel desk monitoring",
    );
    expect(fixture.nativeElement.textContent).toContain("Page body");

    const refreshBtn = await loader.getHarness(
      MatButtonHarness.with({ selector: 'button[aria-label="Refresh"]' }),
    );
    expect(await refreshBtn.isDisabled()).toBe(false);
    await refreshBtn.click();
    expect(fixture.componentInstance.refreshCount()).toBe(1);

    // While a refresh runs the button keeps the focus and does nothing.
    fixture.componentInstance.refreshing.set(true);
    fixture.detectChanges();
    const host = await refreshBtn.host();
    expect(await refreshBtn.isDisabled()).toBe(false);
    expect(await host.getAttribute("aria-disabled")).toBe("true");
    await refreshBtn.click();
    expect(fixture.componentInstance.refreshCount()).toBe(1);
  });

  it("PageFrame announces a refresh by what the page shows after it", async () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const announce = vi
      .spyOn(TestBed.inject(LiveAnnouncer), "announce")
      .mockResolvedValue();
    const fixture = TestBed.createComponent(RefreshOutcomeHostComponent);
    fixture.detectChanges();
    const refresh = fixture.nativeElement.querySelector(
      'button[aria-label="Refresh insights"]',
    ) as HTMLButtonElement;

    // A read that the page starts by itself has no bar in the frame.
    const findBar = (): HTMLElement | null =>
      fixture.nativeElement.querySelector("mat-progress-bar.refresh-bar");
    fixture.componentInstance.refreshing.set(true);
    fixture.detectChanges();
    expect(findBar()).toBeNull();
    fixture.componentInstance.refreshing.set(false);
    fixture.detectChanges();

    // The refresh of the reader has the bar, named after the button.
    refresh.click();
    fixture.detectChanges();
    expect(findBar()?.getAttribute("aria-label")).toBe("Refreshing insights");
    fixture.componentInstance.refreshing.set(false);
    fixture.detectChanges();
    await fixture.whenStable();
    expect(findBar()).toBeNull();
    expect(announce).toHaveBeenLastCalledWith("Insights refreshed", "polite");

    // A refresh that leaves a block unread is not announced as a success.
    refresh.click();
    fixture.detectChanges();
    fixture.componentInstance.error.set(new HttpError("502", 502));
    fixture.componentInstance.refreshing.set(false);
    fixture.detectChanges();
    await fixture.whenStable();
    expect(announce).toHaveBeenLastCalledWith(
      "Couldn't load the insights: couldn't reach AQuA.",
      "assertive",
    );
  });

  it("SectionSheet renders heading above an elevated mat-card and supports bare mode", async () => {
    TestBed.configureTestingModule({});
    const fixture = TestBed.createComponent(SectionSheetHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const cards = await loader.getAllHarnesses(MatCardHarness);
    expect(cards.length).toBe(1);
    const h2 = fixture.nativeElement.querySelector("h2") as HTMLElement;
    expect(h2.textContent?.trim()).toBe("Pipeline");

    fixture.componentInstance.bare.set(true);
    fixture.detectChanges();
    expect((await loader.getAllHarnesses(MatCardHarness)).length).toBe(0);
  });

  it("PageFrame and SectionSheet keep the subtitle's line when a filter leaves no subtitle", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(ReservedSubtitleHostComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const subtitles = () =>
      Array.from(el.querySelectorAll("p.subtitle")) as HTMLElement[];

    expect(subtitles().map((p) => p.textContent)).toEqual([
      "5 most recent",
      "5 most recent",
    ]);

    // No subtitle: the line stays, empty and hidden from assistive technology.
    fixture.componentInstance.subtitle.set(null);
    fixture.detectChanges();
    expect(subtitles().length).toBe(2);
    for (const line of subtitles()) {
      expect(line.textContent).toBe("\u00a0");
      expect(line.getAttribute("aria-hidden")).toBe("true");
    }
  });

  it("KpiStrip renders static tiles, linked tiles, status dot without duplicating label, and a label whose tip opens on a click", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(KpiStripHostComponent);
    fixture.componentInstance.items.set([
      {
        id: "status",
        label: "Status",
        value: "Watching",
        status: deriveAmbientVerdict("watching"),
      },
      {
        id: "pass-rate",
        label: "Pass rate",
        value: "74%",
        detail: "14d",
        tip: {
          title: "Pass rate",
          summary: "Estimated across all traffic.",
        },
      },
      {
        id: "runs",
        label: "Investigations",
        value: "12",
        routerLink: "/investigations",
      },
    ]);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const tiles = host.querySelectorAll(".tile");
    expect(tiles.length).toBe(3);
    expect(host.querySelectorAll("a.tile-link").length).toBe(1);
    expect(host.textContent).toContain("74%");
    expect((tiles[0]?.textContent?.match(/Watching/g) ?? []).length).toBe(1);
    expect(
      tiles[0]?.querySelector('.value-dot[data-tone="positive"]'),
    ).not.toBeNull();
    const tipTrigger = host.querySelector(
      ".label .aqua-tip-trigger",
    ) as HTMLElement;
    expect(tipTrigger?.textContent?.trim()).toBe("Pass rate");
    tipTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Estimated across all traffic.");
    tipTrigger.click();
    fixture.detectChanges();
  });

  it("KpiStrip shows what needs attention as a warning link beside the value, a retry on a tile whose read failed, and still draws four tiles", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(KpiStripHostComponent);
    const retry = vi.fn();
    fixture.componentInstance.items.set([
      {
        id: "monitoring",
        label: "Monitoring",
        value: "Watching",
        status: deriveAmbientVerdict("watching"),
        detail: "Every day at 12:00 PM UTC",
        attentionLink: {
          label: "1 stalled",
          routerLink: ["/investigations"],
          queryParams: { attention: 1 },
        },
      },
      {
        id: "pass-rate",
        label: "Pass rate",
        value: "",
        error: { message: "Couldn't load the pass rate", retry },
      },
      { id: "open", label: "Open insights", value: "14" },
      { id: "last", label: "Last investigation", value: "6h ago" },
    ]);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const tiles = host.querySelectorAll<HTMLElement>(".tile");
    expect(tiles.length).toBe(4);
    expect(
      host
        .querySelector<HTMLElement>(".strip")
        ?.style.getPropertyValue("--tile-count"),
    ).toBe("4");

    expect(tiles[0]?.querySelector(".detail")?.textContent?.trim()).toBe(
      "Every day at 12:00 PM UTC",
    );
    // On the value line, with the warning icon: never color alone.
    const link = tiles[0]?.querySelector<HTMLAnchorElement>(
      ".value-row a.attention-link",
    );
    expect(link?.textContent?.trim()).toBe("1 stalled");
    expect(link?.getAttribute("href")).toBe("/investigations?attention=1");
    expect(
      link?.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
    ).toBe("warning");

    expect(tiles[1]?.textContent).toContain("Pass rate");
    expect(tiles[1]?.textContent).toContain("Couldn't load the pass rate");
    expect(tiles[1]?.querySelector(".value")).toBeNull();
    // The failure is a status on a line: the error icon before its words.
    expect(
      tiles[1]
        ?.querySelector(".failure mat-icon")
        ?.getAttribute("data-mat-icon-name"),
    ).toBe("error");
    const button = tiles[1]?.querySelector<HTMLButtonElement>("button");
    expect(button?.textContent?.trim()).toBe("Try again");
    button?.click();
    expect(retry).toHaveBeenCalledTimes(1);
  });

  it("KpiStrip breaks a detail line after a separator and keeps its text", () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(KpiStripHostComponent);
    fixture.componentInstance.items.set([
      {
        id: "monitoring",
        label: "Monitoring",
        value: "Watching",
        detail: "1 running now · last evaluation 2h ago, manual",
      },
      { id: "open", label: "Open insights", value: "14", detail: "None open" },
    ]);
    fixture.detectChanges();

    const details = (
      fixture.nativeElement as HTMLElement
    ).querySelectorAll<HTMLElement>(".detail");
    // A part is one unit of the line: the separator stays at its end.
    expect(
      Array.from(details[0]?.querySelectorAll(".detail-part") ?? []).map(
        (part) => part.textContent,
      ),
    ).toEqual(["1 running now ·", "last evaluation 2h ago, manual"]);
    expect(details[0]?.textContent?.trim()).toBe(
      "1 running now · last evaluation 2h ago, manual",
    );
    expect(details[1]?.querySelectorAll(".detail-part").length).toBe(1);
    expect(details[1]?.textContent?.trim()).toBe("None open");
  });

  it("Empty, Error, and Loading states use Material harnesses and classify failures", async () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(StatesHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    // Loading state uses Material progress bar.
    const progress = await loader.getHarness(MatProgressBarHarness);
    expect(await progress.getMode()).toBe("indeterminate");

    // Error state shows classified summary, expandable technical details, and retry button.
    const alertEl = fixture.nativeElement.querySelector(
      'aqua-error-state [role="alert"]',
    ) as HTMLElement;
    expect(alertEl).not.toBeNull();
    expect(alertEl.textContent).toContain(
      "Couldn't load the totals: AQuA did not respond in time.",
    );

    const panel = await loader.getHarness(MatExpansionPanelHarness);
    expect(await panel.isExpanded()).toBe(false);
    await panel.expand();
    expect(await panel.isExpanded()).toBe(true);

    const retryBtn = await loader.getHarness(
      MatButtonHarness.with({ text: "Try again" }),
    );
    await retryBtn.click();
    expect(fixture.componentInstance.retries()).toBe(1);

    // Missing BigQuery table classifies as quiet no-data status, not red error.
    fixture.componentInstance.error.set(
      new HttpError("Not found: Table proj:ds.traces", 404),
    );
    fixture.detectChanges();
    const statusEl = fixture.nativeElement.querySelector(
      'aqua-error-state [data-kind="no-data"]',
    ) as HTMLElement;
    expect(statusEl).not.toBeNull();
    expect(statusEl.getAttribute("role")).toBe("status");
    expect(statusEl.textContent).toContain("No trajectories to evaluate yet.");
  });

  it("LoadingState renders column-matched table skeleton bones when columns are supplied", () => {
    const fixture = TestBed.createComponent(LoadingStateComponent);
    fixture.componentRef.setInput("label", "Loading the insights…");
    fixture.componentRef.setInput("rows", 4);
    fixture.componentRef.setInput("columns", [
      "1fr",
      "11rem",
      "5.5rem",
      "6.5rem",
    ]);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    expect(host.querySelector("mat-progress-bar")).toBeNull();
    expect(host.querySelectorAll(".table-skeleton-head .bone")).toHaveLength(4);
    expect(host.querySelectorAll(".table-skeleton-row")).toHaveLength(4);
    expect(host.querySelectorAll(".table-skeleton-row .bone")).toHaveLength(16);
    expect(host.querySelector(".aqua-sr-only")?.textContent?.trim()).toBe(
      "Loading the insights…",
    );
  });
});
