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
import { provideHttpClient } from "@angular/common/http";
import {
  HttpTestingController,
  provideHttpClientTesting,
} from "@angular/common/http/testing";
import { TestBed } from "@angular/core/testing";
import { MatDialog, MatDialogRef } from "@angular/material/dialog";
import { provideRouter, Router } from "@angular/router";
import { BehaviorSubject, firstValueFrom, map } from "rxjs";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { QueryCache } from "../data/query-cache";
import {
  buildInvestigationsPageKey,
  buildMetricTrendKey,
} from "../data/query-keys";
import { IME_KEY_CODE } from "../lib/ime";
import { provideAquaIcons } from "../shared/icon-registry";
import { AppShellComponent } from "./app-shell.component";
import { CommandPaletteDialogComponent } from "./command-palette-dialog.component";
import { WelcomeDialogComponent } from "./welcome-dialog.component";

describe("CommandPaletteDialogComponent", () => {
  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        { provide: MatDialogRef, useValue: { close: vi.fn() } },
      ],
    });
  });

  it("exposes combobox aria-activedescendant, updates on ArrowDown, and announces active result", () => {
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const input = host.querySelector(
      'input[role="combobox"]',
    ) as HTMLInputElement;
    const status = host.querySelector('[role="status"]') as HTMLElement;

    expect(input).not.toBeNull();
    expect(input.getAttribute("aria-activedescendant")).toBe(
      "aqua-palette-option-0",
    );
    expect(status.textContent).toContain("Overview");

    host.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown" }));
    fixture.detectChanges();

    expect(input.getAttribute("aria-activedescendant")).toBe(
      "aqua-palette-option-1",
    );
    expect(status.textContent).toContain("Insights");
  });

  it("names the two kinds of ID in the placeholder, and has the short form on a phone, where the long one does not fit", () => {
    const phone = new BehaviorSubject(false);
    TestBed.overrideProvider(BreakpointObserver, {
      useValue: {
        observe: () =>
          phone.pipe(map((matches) => ({ matches, breakpoints: {} }))),
      },
    });
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();
    const input = (fixture.nativeElement as HTMLElement).querySelector(
      'input[role="combobox"]',
    ) as HTMLInputElement;
    expect(input.placeholder).toBe(
      "Search, or paste an insight or investigation ID",
    );

    phone.next(true);
    fixture.detectChanges();
    expect(input.placeholder).toBe("Search, or paste an ID");
  });

  it("lists the pages in the order of the rail and describes Overview by what it shows", () => {
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const options = Array.from(host.querySelectorAll('[role="option"]'));
    expect(
      options
        .slice(0, 5)
        .map((option) => option.querySelector(".item-label")?.textContent),
    ).toEqual([
      "Overview",
      "Insights",
      "Chat",
      "Investigations",
      "Configuration",
    ]);
    expect(options[0]?.querySelector(".detail")?.textContent).toBe(
      "Pass rate, open insights and monitoring",
    );
    // The results stand under the name of their kind, and the footer has
    // the keys of the list and the count.
    expect(
      [...host.querySelectorAll(".group-label")].map((label) =>
        label.textContent?.trim(),
      ),
    ).toEqual(["Pages"]);
    expect(
      [...host.querySelectorAll(".footer > span")].map((part) =>
        part.textContent?.replace(/\s+/g, " ").trim(),
      ),
    ).toEqual(["↑↓ Move", "Enter Open", "Esc Close", "5 results"]);

    // The part of a label that the search matched stands out.
    fixture.componentInstance.onQueryChange("conf");
    fixture.detectChanges();
    const match = host.querySelector('[role="option"] .item-label');
    expect(match?.textContent).toBe("Configuration");
    expect(match?.querySelector(".match")?.textContent).toBe("Conf");
  });

  it("keeps Investigations in viewer mode and leaves out Chat and Configuration, in the order of the rail", () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);
    try {
      const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
      fixture.detectChanges();

      const host = fixture.nativeElement as HTMLElement;
      const labels = Array.from(host.querySelectorAll('[role="option"]')).map(
        (option) => option.querySelector(".item-label")?.textContent,
      );
      expect(labels.slice(0, 3)).toEqual([
        "Overview",
        "Insights",
        "Investigations",
      ]);
      expect(labels).not.toContain("Chat");
      expect(labels).not.toContain("Configuration");
    } finally {
      meta.remove();
    }
  });

  it("restores direct Open by ID jump actions when an ID is entered", () => {
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, "navigateByUrl").mockResolvedValue(true);
    fixture.detectChanges();

    fixture.componentInstance.onQueryChange("48594025");
    fixture.detectChanges();

    const options = Array.from(
      (fixture.nativeElement as HTMLElement).querySelectorAll(
        '[role="option"]',
      ),
    ) as HTMLElement[];
    const labels = options.map((el) => el.textContent?.trim() ?? "");
    expect(labels.some((l) => l.includes("Open insight 48594025"))).toBe(true);
    expect(labels.some((l) => l.includes("Open investigation 48594025"))).toBe(
      true,
    );

    const openInvOption = options.find((el) =>
      el.textContent?.includes("Open investigation 48594025"),
    );
    openInvOption?.click();
    expect(navSpy).toHaveBeenCalledWith("/investigations/48594025");
  });

  it("pressing Ctrl+K twice closes only the search dialog and leaves other dialogs open", async () => {
    const fixture = TestBed.createComponent(AppShellComponent);
    const dialog = TestBed.inject(MatDialog);
    fixture.detectChanges();

    // Open Welcome dialog first.
    fixture.componentInstance.openWelcome();
    fixture.detectChanges();
    expect(dialog.openDialogs.length).toBe(1);
    expect(
      dialog.openDialogs[0]?.componentInstance instanceof
        WelcomeDialogComponent,
    ).toBe(true);
    // The dialog uses the words of the pages: investigations, trajectories,
    // insights, diagnosis.
    const guide = (document.body.textContent ?? "").replace(/\s+/g, " ");
    expect(guide).toContain(
      "AQuA runs automatic investigations of your agent. Each one samples recorded trajectories, evaluates them and groups what failed into insights. A diagnosis in chat finds the root cause of an insight and proposes a fix.",
    );
    expect(guide).toContain("See the pass rate, the open insights");
    expect(guide).toContain(
      "Read each insight, its diagnosis and its proposed fix.",
    );
    expect(guide).toContain("tool calls and steps.");
    // Chat and Configuration are two entries, each to its own page.
    const pillars = [
      ...document.body.querySelectorAll<HTMLAnchorElement>("a.pillar-card"),
    ].map((card) => [
      card.querySelector(".pillar-heading")?.textContent?.trim(),
      card.getAttribute("href")?.replace(/\?.*$/, ""),
    ]);
    expect(pillars).toEqual([
      ["Overview", "/"],
      ["Insights", "/insights"],
      ["Investigations", "/investigations"],
      ["Chat", "/c"],
      ["Configuration", "/config"],
    ]);
    for (const word of ["failure pattern", "cluster", "continuously"]) {
      expect(guide).not.toContain(word);
    }

    // Ctrl+K opens the search dialog alongside Welcome.
    fixture.componentInstance.onWindowKeydown(
      new KeyboardEvent("keydown", { key: "k", ctrlKey: true }),
    );
    fixture.detectChanges();
    expect(dialog.openDialogs.length).toBe(2);
    const paletteRef = dialog.openDialogs.find(
      (d) => d.componentInstance instanceof CommandPaletteDialogComponent,
    );
    expect(paletteRef).toBeDefined();

    // Second Ctrl+K closes ONLY the search dialog, leaving Welcome open.
    const closedPromise = paletteRef
      ? firstValueFrom(paletteRef.afterClosed())
      : Promise.resolve();
    fixture.componentInstance.onWindowKeydown(
      new KeyboardEvent("keydown", { key: "k", ctrlKey: true }),
    );
    fixture.detectChanges();
    await closedPromise;

    expect(dialog.openDialogs.length).toBe(1);
    expect(
      dialog.openDialogs[0]?.componentInstance instanceof
        WelcomeDialogComponent,
    ).toBe(true);
    dialog.closeAll();
  });

  it("leaves the arrows and Enter to an IME that is composing", () => {
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();
    const navigate = vi
      .spyOn(TestBed.inject(Router), "navigateByUrl")
      .mockResolvedValue(true);
    const host = fixture.nativeElement as HTMLElement;
    const input = host.querySelector(
      'input[role="combobox"]',
    ) as HTMLInputElement;
    const press = (init: KeyboardEventInit) => {
      const event = new KeyboardEvent("keydown", {
        bubbles: true,
        cancelable: true,
        ...init,
      });
      input.dispatchEvent(event);
      fixture.detectChanges();
      return event;
    };

    for (const init of [{ isComposing: true }, { keyCode: IME_KEY_CODE }]) {
      for (const key of ["ArrowDown", "Enter"]) {
        expect(press({ key, ...init }).defaultPrevented).toBe(false);
      }
      expect(input.getAttribute("aria-activedescendant")).toBe(
        "aqua-palette-option-0",
      );
    }
    expect(navigate).not.toHaveBeenCalled();

    expect(press({ key: "Enter" }).defaultPrevented).toBe(true);
    expect(navigate).toHaveBeenCalledOnce();
  });

  it("scrolls active option into view on ArrowDown and omits empty listbox when nothing matches", async () => {
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const secondOption = host.querySelector(
      "#aqua-palette-option-1",
    ) as HTMLElement;
    const scrollSpy = vi.fn();
    secondOption.scrollIntoView = scrollSpy;

    host.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown" }));
    fixture.detectChanges();
    await Promise.resolve();
    expect(scrollSpy).toHaveBeenCalledWith({ block: "nearest" });

    // Non-matching query hides role="listbox" to avoid an empty listbox container.
    fixture.componentInstance.onQueryChange("zzzzqqq");
    fixture.detectChanges();

    const input = host.querySelector(
      'input[role="combobox"]',
    ) as HTMLInputElement;
    expect(host.querySelector('[role="listbox"]')).toBeNull();
    expect(input.getAttribute("aria-expanded")).toBe("false");
    expect(input.getAttribute("aria-controls")).toBeNull();
  });

  it("omits Open insight jump row when an ID already matches an investigation", () => {
    const cache = TestBed.inject(QueryCache);
    cache.setData(
      ["aqua", "agent", null, "investigations"],
      [
        {
          investigation_id: "89d9cf14",
          observed_agent_key: "travel_desk_agent",
          created_at: "2026-12-04T12:00:00Z",
          finished_at: "2026-12-04T12:05:00Z",
          status: "done",
          elapsed_seconds: 300,
          metrics_passed: 10,
          metrics_failed: 0,
          metrics_errored: 0,
          error: null,
        },
      ],
    );

    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();

    fixture.componentInstance.onQueryChange("89d9cf14");
    fixture.detectChanges();

    const labels = Array.from(
      (fixture.nativeElement as HTMLElement).querySelectorAll(
        '[role="option"]',
      ),
    ).map((el) => el.textContent?.trim() ?? "");

    expect(labels.some((l) => l.includes("Investigation 89d9cf14"))).toBe(true);
    expect(labels.some((l) => l.includes("Open insight 89d9cf14"))).toBe(false);
    expect(labels.some((l) => l.includes("Open investigation 89d9cf14"))).toBe(
      false,
    );
  });

  it("names the state of an insight as its page does, and keeps the footer silent without a row", () => {
    const cache = TestBed.inject(QueryCache);
    cache.setData(["aqua", "agent", null, "insights", "test"], {
      insights: [
        { insight_id: "ins-open", label: "hotel booked twice", status: "NEW" },
        {
          insight_id: "ins-resolved",
          label: "hotel price wrong",
          status: "RESOLVED",
        },
        {
          insight_id: "ins-dismissed",
          label: "hotel name missing",
          status: "DISMISSED",
        },
        {
          insight_id: "ins-merged",
          label: "hotel city wrong",
          status: "RECURRING",
          merged_into_insight_id: "ins-open",
        },
      ],
    });
    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();
    fixture.componentInstance.onQueryChange("hotel");
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    const details = [...host.querySelectorAll('[role="option"] .detail')].map(
      (el) => el.textContent?.trim(),
    );
    expect(details).toEqual(["Open", "Resolved", "Dismissed", "Merged"]);

    // The body of a dialog without a row says what the footer would.
    fixture.componentInstance.onQueryChange("zzzzqqq");
    fixture.detectChanges();
    expect(host.querySelector(".footer-note")?.textContent?.trim()).toBe("");
  });

  it("finds an investigation that only a page of the table loaded", () => {
    const cache = TestBed.inject(QueryCache);
    const scope = ["aqua", "agent", null] as const;
    // The newest investigations are a list; a page of the table is an
    // object that holds its rows.
    cache.setData([...scope, "investigations"], []);
    cache.setData(buildInvestigationsPageKey(scope, { page: 3 }), {
      investigations: [
        {
          investigation_id: "0b9d95a9c3f1",
          observed_agent_key: "travel_desk_agent",
          created_at: "2026-11-20T12:00:00Z",
          finished_at: "2026-11-20T12:05:00Z",
          status: "done",
          elapsed_seconds: 300,
          metrics_passed: 10,
          metrics_failed: 0,
          metrics_errored: 0,
          error: null,
        },
      ],
      total: 60,
      next_page_token: null,
    });

    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();
    fixture.componentInstance.onQueryChange("0b9d95a9");
    fixture.detectChanges();

    const labels = Array.from(
      (fixture.nativeElement as HTMLElement).querySelectorAll(
        '[role="option"]',
      ),
    ).map((el) => el.textContent?.trim() ?? "");
    expect(labels.some((l) => l.includes("Investigation 0b9d95a9"))).toBe(true);
    // The row is known: no jump action guesses at the id.
    expect(labels.some((l) => l.includes("Open investigation"))).toBe(false);
  });

  it("finds an investigation that only the metric trend of an investigation page loaded", () => {
    const cache = TestBed.inject(QueryCache);
    const scope = ["aqua", "agent", null] as const;
    cache.setData(buildMetricTrendKey(scope, "2026-11-20"), {
      investigations: [
        {
          investigation_id: "7c1e44d0a2b9",
          observed_agent_key: "travel_desk_agent",
          created_at: "2026-11-12T12:00:00Z",
          finished_at: "2026-11-12T12:05:00Z",
          status: "done",
          elapsed_seconds: 300,
          metrics_passed: 10,
          metrics_failed: 0,
          metrics_errored: 0,
          error: null,
        },
      ],
      whole: true,
      truncated: false,
    });

    const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
    fixture.detectChanges();
    fixture.componentInstance.onQueryChange("7c1e44d0");
    fixture.detectChanges();

    const labels = Array.from(
      (fixture.nativeElement as HTMLElement).querySelectorAll(
        '[role="option"]',
      ),
    ).map((el) => el.textContent?.trim() ?? "");
    expect(labels.some((l) => l.includes("Investigation 7c1e44d0"))).toBe(true);
    expect(labels.some((l) => l.includes("Open investigation"))).toBe(false);
  });

  it("drops the results of a search still in flight when the text gets too short to search, and when the dialog closes", async () => {
    vi.useFakeTimers();
    try {
      const httpMock = TestBed.inject(HttpTestingController);
      const fixture = TestBed.createComponent(CommandPaletteDialogComponent);
      fixture.detectChanges();
      const host = fixture.nativeElement as HTMLElement;
      const listLabels = () =>
        [...host.querySelectorAll('[role="option"] .item-label')].map(
          (label) => label.textContent,
        );
      const startSearch = async (text: string) => {
        fixture.componentInstance.onQueryChange(text);
        fixture.detectChanges();
        await vi.advanceTimersByTimeAsync(300);
        return httpMock.expectOne((req) =>
          req.url.startsWith("/api/insights?"),
        );
      };
      const page = {
        insights: [
          { insight_id: "ins-1", label: "hotel booked twice", status: "NEW" },
        ],
      };

      // The answer for "hotel" arrives after the text became "h".
      const late = await startSearch("hotel");
      fixture.componentInstance.onQueryChange("h");
      fixture.detectChanges();
      late.flush(page);
      await vi.advanceTimersByTimeAsync(0);
      fixture.detectChanges();
      expect(listLabels()).not.toContain("hotel booked twice");

      // An answer in time is listed.
      const inTime = await startSearch("hotel");
      inTime.flush(page);
      await vi.advanceTimersByTimeAsync(0);
      fixture.detectChanges();
      expect(listLabels()).toContain("hotel booked twice");

      // The answer for "hotels" arrives after the dialog closed.
      const afterClose = await startSearch("hotels");
      const insights = (
        fixture.componentInstance as unknown as {
          remoteInsights: () => unknown[];
        }
      ).remoteInsights;
      fixture.destroy();
      afterClose.flush(page);
      await vi.advanceTimersByTimeAsync(0);
      expect(insights()).toEqual([]);
    } finally {
      vi.useRealTimers();
    }
  });
});
