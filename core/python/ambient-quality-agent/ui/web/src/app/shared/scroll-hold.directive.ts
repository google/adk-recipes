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

import { DOCUMENT } from "@angular/common";
import {
  afterNextRender,
  DestroyRef,
  Directive,
  ElementRef,
  inject,
} from "@angular/core";
import {
  NavigationCancel,
  NavigationEnd,
  NavigationError,
  NavigationStart,
  Router,
} from "@angular/router";

/**
 * Computes the height of the spacer that keeps a scroll position valid.
 *
 * @param scrollY The scroll position to keep, in px.
 * @param viewportHeight The height of the window, in px.
 * @param naturalHeight The height of the document without the spacer, in px.
 * @returns The spacer height in px; 0 when the document is long enough.
 */
export function computeScrollHold(
  scrollY: number,
  viewportHeight: number,
  naturalHeight: number,
): number {
  return Math.max(0, Math.ceil(scrollY + viewportHeight - naturalHeight));
}

/**
 * Extracts the path of a router URL.
 *
 * @param url The URL, with or without a query string or a fragment.
 * @returns The part before the query string and the fragment.
 */
function extractPath(url: string): string {
  return url.split(/[?#]/)[0] ?? "";
}

/**
 * Keeps the document from getting shorter than the bottom of the window.
 *
 * When content shrinks (a filter leaves fewer rows, a panel closes), the
 * document can end above the bottom of the window. The browser then moves the
 * scroll position up, and the control that was just used jumps down the
 * screen. The directive adds a spacer after its host that is exactly as tall
 * as the missing part, so the scroll position stays valid and nothing moves.
 * The spacer shrinks as the user scrolls up or the content grows, and it is
 * gone on the next page.
 */
@Directive({ selector: "[aquaScrollHold]" })
export class ScrollHoldDirective {
  private readonly host =
    inject<ElementRef<HTMLElement>>(ElementRef).nativeElement;
  private readonly doc = inject(DOCUMENT);
  private readonly router = inject(Router, { optional: true });
  private readonly spacer = this.doc.createElement("div");

  // The scroll position the user last had, the document height without the
  // spacer at the last measurement, and the spacer height.
  private scrollY = 0;
  private naturalHeight = 0;
  private hold = 0;
  // True from the start of a navigation to another page until that page is
  // drawn, or until the navigation is canceled or fails: the router sets the
  // scroll position of the new page.
  private suspended = false;

  constructor() {
    const destroyRef = inject(DestroyRef);
    afterNextRender(() => {
      const win = this.doc.defaultView;
      if (!win || typeof ResizeObserver === "undefined") return;

      this.spacer.setAttribute("aria-hidden", "true");
      this.spacer.style.height = "0px";
      this.spacer.style.flexShrink = "0";
      this.host.after(this.spacer);
      this.scrollY = win.scrollY;
      this.naturalHeight = this.measureNaturalHeight(win);

      const observer = new ResizeObserver(() => this.syncAfterResize());
      observer.observe(this.host);
      const onScroll = () => this.syncAfterScroll();
      const onInput = () => {
        this.scrollY = win.scrollY;
      };
      const onWindowResize = () => this.syncAfterResize();
      win.addEventListener("scroll", onScroll, { passive: true });
      win.addEventListener("resize", onWindowResize, { passive: true });
      // A scroll event arrives a frame after the scroll. Reading the position
      // when an interaction starts keeps it exact for the change that follows.
      this.doc.addEventListener("pointerdown", onInput, {
        capture: true,
        passive: true,
      });
      this.doc.addEventListener("keydown", onInput, {
        capture: true,
        passive: true,
      });
      let resumeFrame: number | null = null;
      const navigation = this.router?.events.subscribe((event) => {
        if (event instanceof NavigationStart) {
          if (extractPath(event.url) !== extractPath(this.router?.url ?? "")) {
            // A guard that redirects, or a newer navigation, cancels the
            // navigation before this one starts. The frame the cancel asked
            // for must not end the suspension while this one is under way.
            if (resumeFrame !== null) {
              win.cancelAnimationFrame(resumeFrame);
              resumeFrame = null;
            }
            this.suspended = true;
            this.applyHold(0);
          }
        } else if (
          this.suspended &&
          (event instanceof NavigationEnd ||
            event instanceof NavigationCancel ||
            event instanceof NavigationError)
        ) {
          if (resumeFrame !== null) win.cancelAnimationFrame(resumeFrame);
          resumeFrame = win.requestAnimationFrame(() => {
            resumeFrame = null;
            this.suspended = false;
            this.scrollY = win.scrollY;
            this.naturalHeight = this.measureNaturalHeight(win);
          });
        }
      });

      destroyRef.onDestroy(() => {
        observer.disconnect();
        navigation?.unsubscribe();
        if (resumeFrame !== null) win.cancelAnimationFrame(resumeFrame);
        win.removeEventListener("scroll", onScroll);
        win.removeEventListener("resize", onWindowResize);
        this.doc.removeEventListener("pointerdown", onInput, { capture: true });
        this.doc.removeEventListener("keydown", onInput, { capture: true });
        this.spacer.remove();
      });
    });
  }

  /**
   * Sizes the spacer after the content or the window changed size.
   *
   * 1. Measure the document without the spacer.
   * 2. If the browser moved the scroll position up to the new end of the
   *    document, the position to keep is the one the user had.
   * 3. Size the spacer for that position and go back to it.
   */
  private syncAfterResize(): void {
    const win = this.doc.defaultView;
    if (!win || this.suspended) return;
    this.naturalHeight = this.measureNaturalHeight(win);
    if (this.hold > 0) this.spacer.style.height = "0px";
    const current = win.scrollY;
    const end = this.naturalHeight - win.innerHeight;
    const moved = current >= end - 1 && this.scrollY > current + 0.5;
    const target = moved ? this.scrollY : current;
    this.applyHold(
      computeScrollHold(target, win.innerHeight, this.naturalHeight),
    );
    if (moved) win.scrollTo({ top: target, behavior: "instant" });
    this.scrollY = target;
  }

  /**
   * Measures the height of the document without the spacer.
   *
   * A page that is shorter than the window still fills it, so the height of
   * the document alone hides how much of the window the page leaves empty.
   * With the spacer one window tall the document is the page plus the
   * spacer, whatever the page's height, and the difference is the page.
   *
   * @param win The window.
   * @returns The height in px.
   */
  private measureNaturalHeight(win: Window): number {
    this.spacer.style.height = `${win.innerHeight}px`;
    const natural = this.doc.documentElement.scrollHeight - win.innerHeight;
    this.spacer.style.height = `${this.hold}px`;
    return natural;
  }

  /**
   * Releases the part of the spacer the new scroll position does not need.
   *
   * While the spacer holds a position, content can get shorter a second time
   * before a scroll event that is already queued is handled: a filter shows
   * its loading state and then a short list, and the event of the move back
   * for the first arrives after the second. The browser has then moved the
   * position again, and the event would report that position as the user's.
   * The resize pass keeps the position the user had.
   */
  private syncAfterScroll(): void {
    const win = this.doc.defaultView;
    if (!win) return;
    if (
      this.hold > 0 &&
      !this.suspended &&
      this.measureNaturalHeight(win) < this.naturalHeight
    ) {
      this.syncAfterResize();
      return;
    }
    this.scrollY = win.scrollY;
    if (this.hold === 0 || this.suspended) return;
    this.applyHold(
      Math.min(
        this.hold,
        computeScrollHold(this.scrollY, win.innerHeight, this.naturalHeight),
      ),
    );
  }

  /**
   * Sets the spacer height.
   *
   * @param height The height in px.
   */
  private applyHold(height: number): void {
    this.hold = height;
    this.spacer.style.height = `${height}px`;
  }
}
