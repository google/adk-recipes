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

import { Component, inject } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import {
  NavigationCancel,
  NavigationEnd,
  NavigationStart,
  provideRouter,
  Router,
} from "@angular/router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  computeScrollHold,
  ScrollHoldDirective,
} from "./scroll-hold.directive";

@Component({
  imports: [ScrollHoldDirective],
  template: `<main><div class="page" aquaScrollHold>Page</div></main>`,
})
class ScrollHoldHostComponent {}

describe("computeScrollHold", () => {
  it("is the part of the window the document does not reach", () => {
    // 800px into a 1,000px document with a 600px window: 400px are missing.
    expect(computeScrollHold(800, 600, 1000)).toBe(400);
    // The document reaches the bottom of the window, or goes on below it.
    expect(computeScrollHold(400, 600, 1000)).toBe(0);
    expect(computeScrollHold(0, 600, 5000)).toBe(0);
    // A part of a pixel still needs a whole pixel of room.
    expect(computeScrollHold(100.4, 600, 700)).toBe(1);
  });
});

describe("ScrollHoldDirective", () => {
  // The test runner has no layout, so the test supplies the three numbers the
  // directive reads and plays the browser's part: it moves the scroll
  // position up when the document ends above the bottom of the window.
  let contentHeight = 3000;
  let scrollTop = 0;
  let resize: (() => void) | undefined;
  const viewport = 600;
  const spacerHeight = () =>
    Number.parseFloat(
      (document.querySelector("main > div[aria-hidden]") as HTMLElement).style
        .height,
    );
  // A page shorter than the window still fills it: the shell is at least one
  // window tall, and the spacer first takes up the room the page leaves.
  const documentHeight = () =>
    Math.max(viewport, contentHeight + spacerHeight());
  const layout = () => {
    scrollTop = Math.min(scrollTop, documentHeight() - viewport);
  };

  beforeEach(() => {
    contentHeight = 3000;
    scrollTop = 0;
    resize = undefined;
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(callback: () => void) {
          resize = callback;
        }
        observe(): void {}
        disconnect(): void {}
      },
    );
    Object.defineProperty(window, "innerHeight", {
      configurable: true,
      get: () => viewport,
    });
    Object.defineProperty(window, "scrollY", {
      configurable: true,
      get: () => {
        layout();
        return scrollTop;
      },
    });
    Object.defineProperty(window, "scrollTo", {
      configurable: true,
      value: (options: { top: number }) => {
        scrollTop = options.top;
        layout();
      },
    });
    Object.defineProperty(document.documentElement, "scrollHeight", {
      configurable: true,
      get: documentHeight,
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    Reflect.deleteProperty(document.documentElement, "scrollHeight");
  });

  /** Moves the scroll position as a user does, and reports it. */
  function scrollBy(delta: number): void {
    scrollTop += delta;
    layout();
    window.dispatchEvent(new Event("scroll"));
  }

  it("keeps the scroll position when the page gets shorter, and lets go as the user scrolls up", async () => {
    const fixture = TestBed.createComponent(ScrollHoldHostComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const host = fixture.nativeElement as HTMLElement;

    // The spacer is the element after the page, empty and hidden from
    // assistive technology.
    const spacer = host.querySelector(".page")?.nextElementSibling;
    expect(spacer?.getAttribute("aria-hidden")).toBe("true");
    expect(spacerHeight()).toBe(0);

    // The user is 1,500px into a 3,000px page. A filter leaves 900px: the
    // page would end 1,200px above the bottom of the window.
    scrollBy(1500);
    contentHeight = 900;
    resize?.();
    expect(spacerHeight()).toBe(1200);
    expect(scrollTop).toBe(1500);

    // Scrolling up by 500px releases 500px of the spacer.
    scrollBy(-500);
    expect(spacerHeight()).toBe(700);
    expect(scrollTop).toBe(1000);

    // The content grows back: no spacer is needed any more.
    contentHeight = 3000;
    resize?.();
    expect(spacerHeight()).toBe(0);
    expect(scrollTop).toBe(1000);

    // A page that gets shorter but still reaches the bottom of the window
    // needs no spacer.
    contentHeight = 2000;
    resize?.();
    expect(spacerHeight()).toBe(0);
    expect(scrollTop).toBe(1000);
  });

  it("keeps the scroll position when the page gets shorter a second time before a queued scroll event arrives", async () => {
    const fixture = TestBed.createComponent(ScrollHoldHostComponent);
    fixture.detectChanges();
    await fixture.whenStable();

    // The user is 1,500px into a 3,000px page. A filter shows its loading
    // state, 900px, and the position is held.
    scrollBy(1500);
    contentHeight = 900;
    resize?.();
    expect(scrollTop).toBe(1500);
    expect(spacerHeight()).toBe(1200);

    // The short list arrives before the next frame: 700px. The frame starts
    // with the scroll event of the move back, and the browser has already
    // moved the position for the new height. That is not where the user is.
    contentHeight = 700;
    window.dispatchEvent(new Event("scroll"));
    expect(scrollTop).toBe(1500);
    resize?.();
    expect(scrollTop).toBe(1500);
    expect(spacerHeight()).toBe(1400);

    // A user who scrolls up from there is followed.
    scrollBy(-500);
    expect(scrollTop).toBe(1000);
    expect(spacerHeight()).toBe(900);
  });

  it("keeps the scroll position when the page gets shorter than the window", async () => {
    const fixture = TestBed.createComponent(ScrollHoldHostComponent);
    fixture.detectChanges();
    await fixture.whenStable();

    // The user is 1,500px into a 3,000px page. A filter leaves 400px, less
    // than the 600px window: the document still fills the window, and the
    // spacer has to make up for the page, not for the window.
    scrollBy(1500);
    contentHeight = 400;
    resize?.();
    expect(spacerHeight()).toBe(1700);
    expect(scrollTop).toBe(1500);

    // The content grows back: no spacer is needed any more.
    contentHeight = 3000;
    resize?.();
    expect(spacerHeight()).toBe(0);
    expect(scrollTop).toBe(1500);
  });

  it("holds the scroll position again after a guard cancels the navigation to another page", async () => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          { path: "", component: ScrollHoldHostComponent },
          {
            path: "blocked",
            component: ScrollHoldHostComponent,
            canActivate: [() => false],
          },
        ]),
      ],
    });
    vi.stubGlobal("requestAnimationFrame", (callback: () => void) => {
      callback();
      return 1;
    });
    vi.stubGlobal("cancelAnimationFrame", () => {});
    const fixture = TestBed.createComponent(ScrollHoldHostComponent);
    fixture.detectChanges();
    await fixture.whenStable();

    scrollBy(1500);
    // The reader stays on the page: the guard refuses the other one.
    expect(await TestBed.inject(Router).navigateByUrl("/blocked")).toBe(false);

    contentHeight = 900;
    resize?.();
    expect(spacerHeight()).toBe(1200);
    expect(scrollTop).toBe(1500);
  });

  it("stays out of the way while a guard redirects the navigation to a page that takes longer than a frame", async () => {
    let openPage: (allowed: boolean) => void = () => {};
    const pageOpened = new Promise<boolean>((resolve) => {
      openPage = resolve;
    });
    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          { path: "", component: ScrollHoldHostComponent },
          {
            path: "moved",
            component: ScrollHoldHostComponent,
            canActivate: [() => inject(Router).parseUrl("/slow")],
          },
          {
            path: "slow",
            component: ScrollHoldHostComponent,
            canActivate: [() => pageOpened],
          },
        ]),
      ],
    });
    const frames = new Map<number, () => void>();
    let lastFrame = 0;
    vi.stubGlobal("requestAnimationFrame", (callback: () => void) => {
      lastFrame += 1;
      frames.set(lastFrame, callback);
      return lastFrame;
    });
    vi.stubGlobal("cancelAnimationFrame", (frame: number) => {
      frames.delete(frame);
    });
    const runFrames = () => {
      for (const [frame, callback] of [...frames]) {
        frames.delete(frame);
        callback();
      }
    };
    const fixture = TestBed.createComponent(ScrollHoldHostComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const router = TestBed.inject(Router);
    const events: string[] = [];
    const subscription = router.events.subscribe((event) => {
      if (
        event instanceof NavigationStart ||
        event instanceof NavigationCancel ||
        event instanceof NavigationEnd
      ) {
        events.push(`${event.constructor.name} ${event.url}`);
      }
    });

    scrollBy(1500);
    // The guard of the first page sends the reader on to a second page,
    // which is not ready within the next frame.
    const navigated = router.navigateByUrl("/moved");
    await vi.waitFor(() =>
      expect(events).toEqual([
        "NavigationStart /moved",
        "NavigationCancel /moved",
        "NavigationStart /slow",
      ]),
    );
    runFrames();

    // The outlet draws the second page, which is shorter than the window.
    // The router sets its scroll position: no spacer keeps the old one.
    contentHeight = 400;
    resize?.();
    expect(spacerHeight()).toBe(0);

    openPage(true);
    await navigated;
    expect(events.at(-1)).toBe("NavigationEnd /slow");
    runFrames();
    subscription.unsubscribe();

    // On the second page the directive holds the scroll position again.
    contentHeight = 3000;
    resize?.();
    scrollBy(1500);
    contentHeight = 900;
    resize?.();
    expect(spacerHeight()).toBe(1200);
    expect(scrollTop).toBe(1500);
  });
});
