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
import { provideHttpClientTesting } from "@angular/common/http/testing";
import { Component } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import {
  NavigationCancel,
  NavigationStart,
  provideRouter,
  type Event as RouterEvent,
  Router,
} from "@angular/router";
import { Subject } from "rxjs";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { QueryCache } from "../data/query-cache";
import { buildOpenInsightsKey } from "../data/query-keys";
import { buildAgentScope } from "../lib/aqua-types";
import { provideAquaIcons } from "../shared/icon-registry";
import { TourService } from "./tour.service";
import {
  computeCalloutPosition,
  findVisibleLinkTo,
  findVisibleTourElement,
  GRACE_MS,
  TourOverlayComponent,
} from "./tour-overlay.component";

@Component({ template: "" })
class StubPageComponent {}

@Component({
  imports: [TourOverlayComponent],
  template: `
    <main>
      <div data-tour="health" id="health-box">Health</div>
      <div data-tour="pass-rate" id="pass-rate-box">Pass rate</div>
      <div data-tour="ask" id="ask-box">Ask</div>
      <div data-tour="insights-strip" id="insights-box">Insights</div>
      <div data-tour="recent-investigations" id="recent-box">Recent</div>
      <div data-tour="insights-toolbar" id="triage-box">Toolbar</div>
      <a id="filtered-insights-link" href="/insights?subagent=travel_desk_agent"
        >Filtered</a
      >
      <a id="all-insights-link" href="/insights">All open insights</a>
    </main>
    <a id="rail-insights-link" href="/insights?agent=travel_desk_agent"
      >Rail insights</a
    >
    <div data-tour="tour-button" id="tour-btn-hidden">Hidden</div>
    <div data-tour="tour-button" id="tour-btn-visible">Visible</div>
    <input id="text-input" type="text" />
    <aqua-tour-overlay />
  `,
})
class TourHostComponent {}

function mockElementRect(
  el: Element | null,
  rect: { x: number; y: number; width: number; height: number },
): void {
  if (!el) throw new Error("Expected element to exist");
  vi.spyOn(el, "getBoundingClientRect").mockReturnValue(
    new DOMRect(rect.x, rect.y, rect.width, rect.height),
  );
}

async function flushTour(fixture: { detectChanges(): void }): Promise<void> {
  fixture.detectChanges();
  for (let i = 0; i < 4; i++) await Promise.resolve();
  fixture.detectChanges();
  for (let i = 0; i < 4; i++) await Promise.resolve();
  fixture.detectChanges();
}

describe("TourOverlayComponent", () => {
  let tour: TourService;
  let cache: QueryCache;

  beforeEach(() => {
    window.localStorage.clear();
    // Use reduced motion so spotlight glides settle immediately without timers.
    vi.spyOn(window, "matchMedia").mockImplementation((query: string) => ({
      matches: query.includes("prefers-reduced-motion"),
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    }));

    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          { path: "", component: StubPageComponent },
          { path: "insights", component: StubPageComponent },
        ]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
      ],
    });
    tour = TestBed.inject(TourService);
    cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    // Seed empty insights and investigations so dynamic steps resolve to null without HTTP.
    const scope = buildAgentScope(undefined);
    cache.setData(buildOpenInsightsKey(scope), {
      insights: [],
      total: 0,
      daily_totals: null,
      truncated: false,
    });
    cache.setData([...scope, "investigations"], []);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    tour.end();
    cache.clearForTest();
    window.localStorage.clear();
  });

  it("renders spotlight and callout and navigates via Next, Back, and Escape/Arrow keys", async () => {
    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    mockElementRect(host.querySelector("#health-box"), {
      x: 40,
      y: 60,
      width: 400,
      height: 100,
    });
    mockElementRect(host.querySelector("#pass-rate-box"), {
      x: 40,
      y: 200,
      width: 400,
      height: 120,
    });

    tour.start();
    await flushTour(fixture);

    const callout = host.querySelector("[data-tour-callout]") as HTMLElement;
    expect(callout).not.toBeNull();
    expect(callout.getAttribute("role")).toBe("dialog");
    expect(callout.getAttribute("aria-modal")).toBe("false");
    expect(callout.textContent).toContain("Is AQuA watching?");
    const counter = callout.querySelector(".tour-step-counter");
    expect(counter?.classList.contains("aqua-tabular")).toBe(true);
    expect(counter?.textContent?.trim()).toMatch(/^1 of \d+$/);
    expect(host.querySelector('[data-testid="tour-spotlight"]')).not.toBeNull();

    // Clicking the rendered Next button advances to step 2 ("Pass rate over time").
    const nextBtn = callout.querySelector(
      "button[matButton='filled']",
    ) as HTMLButtonElement;
    expect(nextBtn).not.toBeNull();
    nextBtn.click();
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(1);
    expect(callout.textContent).toContain("Pass rate over time");

    // Clicking the rendered Back button returns to step 1 ("Is AQuA watching?").
    const backBtn = callout.querySelector(
      "button[matButton='text']",
    ) as HTMLButtonElement;
    expect(backBtn).not.toBeNull();
    backBtn.click();
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);
    expect(callout.textContent).toContain("Is AQuA watching?");

    // ArrowRight advances to step 2 ("Pass rate over time").
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight" }));
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(1);
    expect(callout.textContent).toContain("Pass rate over time");

    // ArrowLeft returns to step 1 ("Is AQuA watching?").
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft" }));
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);

    // Keys dispatched from an input element are ignored.
    const input = host.querySelector("#text-input") as HTMLInputElement;
    input.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }),
    );
    fixture.detectChanges();
    expect(tour.stepIndex()).toBe(0);

    input.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true }),
    );
    fixture.detectChanges();
    expect(tour.isOpen()).toBe(true);

    // Escape outside editable controls closes the tour.
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    fixture.detectChanges();
    expect(tour.isOpen()).toBe(false);
    expect(host.querySelector("[data-tour-callout]")).toBeNull();
  });

  it("picks the first visible data-tour element when multiple match", () => {
    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    const hidden = host.querySelector("#tour-btn-hidden") as HTMLElement;
    const visible = host.querySelector("#tour-btn-visible") as HTMLElement;
    mockElementRect(hidden, { x: 0, y: 0, width: 0, height: 0 });
    mockElementRect(visible, { x: 100, y: 20, width: 40, height: 40 });

    expect(findVisibleTourElement(document, "tour-button")).toBe(visible);
  });

  it("skips a step whose target element stays missing past GRACE_MS", async () => {
    let now = 1000;
    vi.spyOn(performance, "now").mockImplementation(() => now);
    const rafCallbacks: FrameRequestCallback[] = [];
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafCallbacks.push(cb);
      return rafCallbacks.length;
    });
    vi.spyOn(window, "cancelAnimationFrame").mockImplementation(() => {});

    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // Step 0 ("health") has zero size (missing); step 1 ("pass-rate") is visible.
    mockElementRect(host.querySelector("#health-box"), {
      x: 0,
      y: 0,
      width: 0,
      height: 0,
    });
    mockElementRect(host.querySelector("#pass-rate-box"), {
      x: 40,
      y: 200,
      width: 400,
      height: 120,
    });

    tour.start();
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);

    // Advance past GRACE_MS and run the next animation frame.
    now += GRACE_MS + 50;
    const nextFrame = rafCallbacks.pop();
    nextFrame?.(now);
    await flushTour(fixture);

    expect(tour.stepIndex()).toBe(1);
  });

  it("clamps callout placement inside the viewport", () => {
    const below = computeCalloutPosition(
      new DOMRect(40, 80, 300, 100),
      1280,
      800,
    );
    expect(below.side).toBe("bottom");
    expect(below.top).toBeGreaterThan(180);

    const above = computeCalloutPosition(
      new DOMRect(40, 660, 300, 100),
      1280,
      800,
    );
    expect(above.side).toBe("top");
    expect(above.top).toBeLessThan(660);

    const right = computeCalloutPosition(
      new DOMRect(40, 60, 400, 600),
      1280,
      800,
    );
    expect(right.side).toBe("right");
    expect(right.left).toBeGreaterThan(440);

    const centered = computeCalloutPosition(null, 375, 667);
    expect(centered.side).toBe("center");
    expect(centered.left).toBeGreaterThanOrEqual(12);
    expect(centered.left + 320).toBeLessThanOrEqual(375);
  });

  it("places the aria-live announcer outside the callout dialog", async () => {
    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    mockElementRect(host.querySelector("#health-box"), {
      x: 40,
      y: 60,
      width: 400,
      height: 100,
    });

    tour.start();
    await flushTour(fixture);

    const dialog = host.querySelector('[role="dialog"]');
    const live = host.querySelector('[aria-live="polite"]');
    expect(dialog).not.toBeNull();
    expect(live).not.toBeNull();
    expect(dialog?.contains(live)).toBe(false);
  });

  it("ignores filtered links like /insights?subagent=... and requires an exact ?agent= match", () => {
    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    const filtered = host.querySelector("#filtered-insights-link");
    const mainLink = host.querySelector("#all-insights-link");
    const railLink = host.querySelector("#rail-insights-link");
    mockElementRect(filtered, { x: 10, y: 10, width: 120, height: 24 });
    mockElementRect(mainLink, { x: 10, y: 50, width: 120, height: 24 });
    mockElementRect(railLink, { x: 10, y: 90, width: 120, height: 24 });

    // Default agent (undefined): skips ?subagent= and ?agent=travel_desk_agent, picks unscoped /insights.
    expect(findVisibleLinkTo(document, "/insights", undefined)).toBe(mainLink);
    mockElementRect(mainLink, { x: 0, y: 0, width: 0, height: 0 });
    expect(findVisibleLinkTo(document, "/insights", undefined)).toBeNull();

    // Scoped agent: rejects unscoped /insights and other agents, picks ?agent=travel_desk_agent.
    mockElementRect(mainLink, { x: 10, y: 50, width: 120, height: 24 });
    expect(findVisibleLinkTo(document, "/insights", "travel_desk_agent")).toBe(
      railLink,
    );
    expect(findVisibleLinkTo(document, "/insights", "other_agent")).toBeNull();
  });

  it("ignores modifier key combos and defaultPrevented keyboard events", async () => {
    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // Live region is mounted even before the tour opens and stays empty.
    const live = host.querySelector('[data-testid="tour-live-region"]');
    expect(live).not.toBeNull();
    expect(live?.textContent?.trim()).toBe("");

    mockElementRect(host.querySelector("#health-box"), {
      x: 40,
      y: 60,
      width: 400,
      height: 100,
    });
    mockElementRect(host.querySelector("#pass-rate-box"), {
      x: 40,
      y: 200,
      width: 400,
      height: 120,
    });

    tour.start();
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);

    // Modifier keys must not advance or rewind the tour.
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", altKey: true }),
    );
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", metaKey: true }),
    );
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", ctrlKey: true }),
    );
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "ArrowRight", shiftKey: true }),
    );
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);

    // Already-handled events (defaultPrevented) are ignored.
    const prevented = new KeyboardEvent("keydown", {
      key: "ArrowRight",
      cancelable: true,
    });
    prevented.preventDefault();
    window.dispatchEvent(prevented);
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);
  });

  it("ends the tour without looping when a route guard cancels navigation", async () => {
    const router = TestBed.inject(Router);
    vi.spyOn(router, "navigate").mockResolvedValue(false);

    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    mockElementRect(host.querySelector("#recent-box"), {
      x: 40,
      y: 300,
      width: 400,
      height: 100,
    });

    // Jump to step 5 (/insights) from /: router.navigate returns false -> tour ends cleanly.
    tour.show(5);
    await flushTour(fixture);

    expect(router.navigate).toHaveBeenCalledTimes(1);
    expect(tour.isOpen()).toBe(false);
  });

  it("skips previously missing steps when navigating forward and backward", async () => {
    let now = 1000;
    vi.spyOn(performance, "now").mockImplementation(() => now);
    const rafQueue: FrameRequestCallback[] = [];
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    vi.spyOn(window, "cancelAnimationFrame").mockImplementation(() => {});
    const runFrames = () => {
      for (const cb of rafQueue.splice(0)) cb(now);
    };

    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // Step 0 ("health") visible, step 1 ("pass-rate") missing, step 2 ("ask") visible.
    mockElementRect(host.querySelector("#health-box"), {
      x: 40,
      y: 60,
      width: 400,
      height: 100,
    });
    mockElementRect(host.querySelector("#pass-rate-box"), {
      x: 0,
      y: 0,
      width: 0,
      height: 0,
    });
    mockElementRect(host.querySelector("#ask-box"), {
      x: 40,
      y: 320,
      width: 400,
      height: 80,
    });

    tour.start();
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);

    // Move to step 1 (missing) and exceed GRACE_MS -> auto-skips to step 2.
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight" }));
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(1);

    now += GRACE_MS + 50;
    runFrames();
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(2);

    // Rewinding from step 2 jumps straight over missing step 1 back to step 0.
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft" }));
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(0);

    // Advancing from step 0 jumps straight over missing step 1 to step 2.
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight" }));
    await flushTour(fixture);
    expect(tour.stepIndex()).toBe(2);
  });

  it("keeps the pointer anchored at the link center during press and fade and never flashes stale callout copy across pages", async () => {
    vi.useFakeTimers();
    try {
      // Enable animations so the pointer travels, presses, and fades.
      vi.spyOn(window, "matchMedia").mockImplementation((query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      }));

      let now = 1000;
      vi.spyOn(performance, "now").mockImplementation(() => now);
      const rafQueue: FrameRequestCallback[] = [];
      vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
        rafQueue.push(cb);
        return rafQueue.length;
      });
      vi.spyOn(window, "cancelAnimationFrame").mockImplementation(() => {});
      const runFrames = () => {
        for (const cb of rafQueue.splice(0)) cb(now);
      };

      const router = TestBed.inject(Router);
      const fixture = TestBed.createComponent(TourHostComponent);
      fixture.detectChanges();
      const host = fixture.nativeElement as HTMLElement;

      const recentBox = host.querySelector("#recent-box");
      const triageBox = host.querySelector("#triage-box");
      const mainInsightsLink = host.querySelector(
        "#all-insights-link",
      ) as HTMLAnchorElement;
      mockElementRect(recentBox, { x: 40, y: 300, width: 400, height: 100 });
      mockElementRect(triageBox, { x: 40, y: 80, width: 400, height: 80 });
      mockElementRect(mainInsightsLink, {
        x: 500,
        y: 400,
        width: 100,
        height: 40,
      });

      // Clicking the link triggers Angular Router navigation to /insights.
      mainInsightsLink.addEventListener("click", (event) => {
        event.preventDefault();
        void router.navigate(["/insights"]);
      });

      // Start on step 4 ("Investigations are automatic" on /).
      tour.show(4);
      await flushTour(fixture);
      const overlay = fixture.debugElement.children.find(
        (child) => child.componentInstance instanceof TourOverlayComponent,
      )?.componentInstance as TourOverlayComponent;

      // Advance to step 5 ("Filter and group insights" on /insights).
      const nextBtn = host.querySelector(
        "[data-tour-callout] button[matButton='filled']",
      );
      mockElementRect(nextBtn, { x: 100, y: 100, width: 60, height: 36 });
      overlay.navigateStep(1, nextBtn);
      await flushTour(fixture);

      // Callout is removed while the pointer travels to the link.
      expect(host.querySelector("[data-tour-callout]")).toBeNull();
      expect(overlay.pointerPhase()).toBe("travel");

      // Advance time past TRAVEL_MS + PAUSE_MS so phase enters "press".
      now += 950;
      await vi.advanceTimersByTimeAsync(950);
      fixture.detectChanges();
      expect(overlay.pointerPhase()).toBe("press");

      // Run a frame during "press": pointer must be anchored at link center (550, 420), not snapped back to (130, 118).
      runFrames();
      fixture.detectChanges();
      expect(overlay.pointerPos()).toEqual({ x: 550, y: 420 });

      // Advance past PRESS_MS: link clicks, router navigates to /insights, phase enters "fade".
      now += 400;
      await vi.advanceTimersByTimeAsync(400);
      await flushTour(fixture);
      expect(router.url).toBe("/insights");
      expect(overlay.pointerPhase()).toBe("fade");

      // Run a frame during "fade": pointer stays anchored at link center (550, 420).
      runFrames();
      fixture.detectChanges();
      expect(overlay.pointerPos()).toEqual({ x: 550, y: 420 });

      // Advance past FADE_MS: pointer clears and callout mounts directly with step 5 copy (never stale step 4 copy).
      now += 300;
      await vi.advanceTimersByTimeAsync(300);
      await flushTour(fixture);
      const callout = host.querySelector("[data-tour-callout]");
      expect(callout).not.toBeNull();
      expect(callout?.textContent).toContain("Filter and group insights");
      expect(callout?.textContent).not.toContain(
        "Investigations are automatic",
      );
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not re-run page resolution or reset overlay state when QueryCache updates while open", async () => {
    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    mockElementRect(host.querySelector("#health-box"), {
      x: 40,
      y: 60,
      width: 400,
      height: 100,
    });
    mockElementRect(host.querySelector("#pass-rate-box"), {
      x: 40,
      y: 200,
      width: 400,
      height: 120,
    });

    const getDataSpy = vi.spyOn(cache, "getData");
    tour.start();
    await flushTour(fixture);
    tour.show(1);
    await flushTour(fixture);
    const readsAfterOpen = getDataSpy.mock.calls.length;

    // Simulate background polling updating QueryCache entries while the tour is open.
    const scope = buildAgentScope(undefined);
    cache.setData(buildOpenInsightsKey(scope), {
      insights: [{ insight_id: "ins-new", label: "New", impact: 10 }],
      total: 1,
      daily_totals: null,
      truncated: false,
    });
    cache.setData([...scope, "investigations"], []);
    await flushTour(fixture);

    expect(getDataSpy.mock.calls.length).toBe(readsAfterOpen);
    expect(tour.stepIndex()).toBe(1);
    const callout = host.querySelector("[data-tour-callout]");
    expect(callout).not.toBeNull();
    expect(callout?.classList.contains("tour-callout-hidden")).toBe(false);
    expect(callout?.textContent).toContain("Pass rate over time");
  });

  it("ends the tour cleanly when router.navigate rejects", async () => {
    const router = TestBed.inject(Router);
    vi.spyOn(router, "navigate").mockRejectedValue(
      new Error("Chunk load failed"),
    );

    const fixture = TestBed.createComponent(TourHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    tour.show(5);
    await flushTour(fixture);

    expect(tour.isOpen()).toBe(false);
    expect(host.querySelector("[data-tour-callout]")).toBeNull();
    expect(host.querySelector('[data-testid="tour-scrim"]')).toBeNull();
  });

  it("clears the navigation fallback timer on NavigationStart and ends cleanly on late NavigationCancel", async () => {
    vi.useFakeTimers();
    try {
      vi.spyOn(window, "matchMedia").mockImplementation((query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      }));

      let now = 1000;
      vi.spyOn(performance, "now").mockImplementation(() => now);
      vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 1);
      vi.spyOn(window, "cancelAnimationFrame").mockImplementation(() => {});

      const router = TestBed.inject(Router);
      const eventsSubject = new Subject<RouterEvent>();
      vi.spyOn(router, "events", "get").mockReturnValue(
        eventsSubject.asObservable(),
      );
      const navigateSpy = vi.spyOn(router, "navigate").mockResolvedValue(true);

      const fixture = TestBed.createComponent(TourHostComponent);
      fixture.detectChanges();
      const host = fixture.nativeElement as HTMLElement;

      const mainInsightsLink = host.querySelector(
        "#all-insights-link",
      ) as HTMLAnchorElement;
      mockElementRect(mainInsightsLink, {
        x: 500,
        y: 400,
        width: 100,
        height: 40,
      });

      // Clicking the link starts a guarded navigation that waits for user confirmation.
      mainInsightsLink.addEventListener("click", (event) => {
        event.preventDefault();
        eventsSubject.next(new NavigationStart(1, "/insights"));
      });

      tour.show(5);
      await flushTour(fixture);

      // Travel + pause + press -> clicks link -> emits NavigationStart.
      now += 1400;
      await vi.advanceTimersByTimeAsync(1400);
      await flushTour(fixture);

      // User takes longer than NAVIGATE_TIMEOUT_MS (2000ms) on the guard dialog.
      now += 3500;
      await vi.advanceTimersByTimeAsync(3500);
      await flushTour(fixture);

      // Fallback timer must NOT have fired or called router.navigate.
      expect(navigateSpy).not.toHaveBeenCalled();
      expect(tour.isOpen()).toBe(true);

      // User clicks "Stay" -> NavigationCancel fires -> tour ends cleanly without retrying.
      eventsSubject.next(new NavigationCancel(1, "/insights", "guard"));
      await flushTour(fixture);

      expect(navigateSpy).not.toHaveBeenCalled();
      expect(tour.isOpen()).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });
});
