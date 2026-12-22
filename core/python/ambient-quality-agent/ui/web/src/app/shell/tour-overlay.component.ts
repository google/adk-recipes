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
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  effect,
  HostListener,
  inject,
  signal,
  untracked,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import {
  NavigationCancel,
  NavigationEnd,
  NavigationError,
  NavigationStart,
  Router,
} from "@angular/router";
import { AquaHttpService } from "../api/aqua-http";
import { AgentContext } from "../data/agent-context";
import { QueryCache } from "../data/query-cache";
import { TourService } from "./tour.service";
import {
  resolveTourPages,
  type TourRouteSegments,
  type TourStep,
} from "./tour-steps";

/** Gap between the highlighted element and the spotlight ring, in px. */
export const RING_GAP = 6;

/** Gap between the highlighted element and the callout card, in px. */
const CALLOUT_OFFSET = RING_GAP + 8;

/** Preferred callout width in px; shrinks on narrow viewports. */
const CALLOUT_WIDTH = 320;

/** Fallback callout height before the card is measured, in px. */
const DEFAULT_CALLOUT_HEIGHT = 180;

/** Minimum margin between the callout card and the viewport edges, in px. */
const VIEWPORT_PADDING = 12;

/** Duration of the spotlight glide between elements, in ms. */
const GLIDE_MS = 500;

/** Timing of the cross-page pointer animation, in ms. */
const TRAVEL_MS = 650;
const PAUSE_MS = 250;
const PRESS_MS = 350;
const FADE_MS = 250;

/** Fallback timeout waiting for Angular Router after clicking a link, in ms. */
const NAVIGATE_TIMEOUT_MS = 2000;

/** Time to wait for an async route to render its target before skipping, in ms. */
export const GRACE_MS = 2500;

/** Auto-scroll settling timings, in ms. */
const WHEEL_QUIET_MS = 150;
const RESCROLL_MS = GLIDE_MS + 200;
const SETTLE_MS = 3000;

/** Horizontal controls whose Left/Right arrows belong to the control itself. */
const HORIZONTAL_CONTROL_SELECTOR =
  'mat-button-toggle-group, [role="radiogroup"], [role="tablist"], [role="menu"], [role="menubar"], [role="listbox"], [role="slider"]';

/** Phase of the cross-page pointer indicator. */
export type PointerPhase = "travel" | "press" | "fade";

/** Outcome of awaiting an Angular Router navigation triggered by a click. */
type NavigationOutcome = "end" | "cancel" | "error" | "timeout";

/** Stable target identity for one cross-page pointer animation. */
interface PointerTarget {
  readonly link: HTMLElement;
  readonly label: string;
  readonly from: DOMRect | null;
  readonly startedAt: number;
}

/** Viewport coordinates for the callout card. */
export interface CalloutPosition {
  readonly left: number;
  readonly top: number;
  readonly side: "top" | "bottom" | "left" | "right" | "center";
}

/**
 * Checks whether the user prefers reduced motion.
 *
 * @returns True when `prefers-reduced-motion: reduce` matches.
 */
function prefersReducedMotion(): boolean {
  return (
    typeof window !== "undefined" &&
    Boolean(window.matchMedia?.("(prefers-reduced-motion: reduce)").matches)
  );
}

/**
 * Checks whether a keyboard event target is an editable control where keys
 * belong to text entry rather than tour navigation.
 *
 * @param target - The `KeyboardEvent.target`.
 * @returns True when focus is inside an input, textarea, select, or
 *   contenteditable element.
 */
export function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
  return (
    target.isContentEditable ||
    Boolean(target.closest('[contenteditable="true"], [contenteditable=""]'))
  );
}

function isInsideOverlay(target: EventTarget | null): boolean {
  return (
    target instanceof HTMLElement &&
    Boolean(target.closest(".cdk-overlay-pane"))
  );
}

function isInsideHorizontalControl(target: EventTarget | null): boolean {
  return (
    target instanceof HTMLElement &&
    Boolean(target.closest(HORIZONTAL_CONTROL_SELECTOR))
  );
}

/**
 * Finds the first visible element carrying `data-tour="<target>"`.
 *
 * @param doc - Document to query.
 * @param target - Value of the `data-tour` attribute.
 * @returns The first connected element with a non-zero bounding box, or `null`.
 */
export function findVisibleTourElement(
  doc: Document,
  target: string,
): HTMLElement | null {
  const candidates = doc.querySelectorAll<HTMLElement>("[data-tour]");
  for (const el of candidates) {
    if (el.dataset["tour"] !== target || !el.isConnected) continue;
    const rect = el.getBoundingClientRect();
    if (rect.width > 0 && rect.height > 0) return el;
  }
  return null;
}

/**
 * Strips query/hash and trailing slashes from a URL or pathname.
 *
 * @param rawUrl - Raw URL or pathname.
 * @returns Normalized pathname starting with `/`.
 */
function normalizePath(rawUrl: string): string {
  const path = (rawUrl.split("#")[0] ?? "").split("?")[0] ?? "/";
  return path.replace(/\/+$/, "") || "/";
}

/**
 * Extracts the `agent` query parameter from a URL string, if present.
 *
 * @param rawUrl - URL or path with optional query string.
 * @returns The `agent` parameter value, or `undefined`.
 */
function extractAgentParam(rawUrl: string): string | undefined {
  const query = (rawUrl.split("#")[0] ?? "").split("?")[1] ?? "";
  if (!query) return undefined;
  const value = new URLSearchParams(query).get("agent");
  return value === null ? undefined : value;
}

/**
 * Finds a visible link on the page that leads to `page` with the exact active
 * `agent` query parameter and no extra filter parameters, checking `<main>`
 * before the rest of the document so in-page links win over rail links.
 *
 * @param doc - Document to search.
 * @param page - Target serialized pathname.
 * @param expectedAgent - Active non-default `?agent=` value, or `undefined`.
 * @returns The matching link element, or `null` when none is visible.
 */
export function findVisibleLinkTo(
  doc: Document,
  page: string,
  expectedAgent?: string,
): HTMLElement | null {
  const normalizedPage = normalizePath(page);
  const baseOrigin = new URL(doc.baseURI).origin;
  const scopes: (ParentNode | null)[] = [doc.querySelector("main"), doc];
  for (const scope of scopes) {
    if (!scope) continue;
    for (const link of scope.querySelectorAll<HTMLAnchorElement>("a[href]")) {
      let url: URL;
      try {
        url = new URL(link.href, doc.baseURI);
      } catch {
        continue;
      }
      if (url.origin !== baseOrigin) continue;
      if (normalizePath(url.pathname) !== normalizedPage) continue;
      let hasExtraFilter = false;
      for (const key of url.searchParams.keys()) {
        if (key !== "agent") {
          hasExtraFilter = true;
          break;
        }
      }
      if (hasExtraFilter) continue;
      const linkAgent = url.searchParams.get("agent") ?? undefined;
      if (linkAgent !== expectedAgent) continue;
      const rect = link.getBoundingClientRect();
      if (rect.width > 0 && rect.height > 0) return link;
    }
  }
  return null;
}

/**
 * Extracts a short label from a link for the pointer badge.
 *
 * @param link - Link element the pointer clicks.
 * @returns Trimmed first line, truncated to 32 characters.
 */
function describeLink(link: HTMLElement): string {
  const text = (
    link.getAttribute("aria-label") ||
    link.innerText ||
    link.textContent ||
    ""
  )
    .trim()
    .split("\n")[0];
  return text.length > 32 ? `${text.slice(0, 31).trimEnd()}…` : text;
}

/**
 * Checks whether `rect` is visible inside the viewport and its nearest
 * scrolling ancestor.
 *
 * @param element - Highlighted element.
 * @param rect - Current bounding rect of `element`.
 * @returns True when the element is in view.
 */
function isInView(element: Element, rect: DOMRect): boolean {
  let top = 0;
  let bottom = window.innerHeight;
  for (let el = element.parentElement; el; el = el.parentElement) {
    const { overflowY } = getComputedStyle(el);
    if (overflowY === "auto" || overflowY === "scroll") {
      const scroller = el.getBoundingClientRect();
      top = Math.max(top, scroller.top);
      bottom = Math.min(bottom, scroller.bottom);
      break;
    }
  }
  if (bottom <= top) return false;
  const fits = rect.top >= top && rect.bottom <= bottom;
  const fills =
    rect.height > bottom - top && rect.top <= top && rect.bottom >= bottom;
  return (fits || fills) && rect.left >= 0 && rect.right <= window.innerWidth;
}

function isSameBox(a: DOMRect | null, b: DOMRect | null): boolean {
  if (a === null || b === null) return a === b;
  return (
    a.x === b.x && a.y === b.y && a.width === b.width && a.height === b.height
  );
}

function interpolateRect(a: DOMRect, b: DOMRect, t: number): DOMRect {
  const mix = (start: number, end: number) => start + (end - start) * t;
  return new DOMRect(
    mix(a.x, b.x),
    mix(a.y, b.y),
    mix(a.width, b.width),
    mix(a.height, b.height),
  );
}

function easeInOutCubic(t: number): number {
  return t < 0.5 ? 4 * t ** 3 : 1 - (-2 * t + 2) ** 3 / 2;
}

function computeRectCenter(rect: DOMRect): { x: number; y: number } {
  return { x: rect.left + rect.width / 2, y: rect.top + rect.height / 2 };
}

function clamp(value: number, min: number, max: number): number {
  if (max < min) return min;
  return Math.max(min, Math.min(value, max));
}

function readViewportSize(): { width: number; height: number } {
  return {
    width: typeof window !== "undefined" ? window.innerWidth : 1280,
    height: typeof window !== "undefined" ? window.innerHeight : 800,
  };
}

function resolvePointerStart(
  from: DOMRect | null,
  link: HTMLElement,
): { x: number; y: number } {
  if (from && from.width > 0 && from.height > 0) {
    const center = computeRectCenter(from);
    const { width, height } = readViewportSize();
    return {
      x: clamp(center.x, 0, width),
      y: clamp(center.y, 0, height),
    };
  }
  return computeRectCenter(link.getBoundingClientRect());
}

/**
 * Computes the viewport-clamped position for the callout card relative to the
 * highlighted element.
 *
 * @param box - Highlighted element rect, or `null` when centered.
 * @param viewportWidth - Current window inner width in px.
 * @param viewportHeight - Current window inner height in px.
 * @param cardWidth - Callout card width in px.
 * @param cardHeight - Callout card height in px.
 * @returns Clamped `left`, `top`, and chosen placement `side`.
 */
export function computeCalloutPosition(
  box: DOMRect | null,
  viewportWidth: number,
  viewportHeight: number,
  cardWidth: number = Math.min(
    CALLOUT_WIDTH,
    Math.max(0, viewportWidth - 2 * VIEWPORT_PADDING),
  ),
  cardHeight: number = DEFAULT_CALLOUT_HEIGHT,
): CalloutPosition {
  const maxLeft = viewportWidth - cardWidth - VIEWPORT_PADDING;
  const maxTop = viewportHeight - cardHeight - VIEWPORT_PADDING;

  if (!box) {
    return {
      left: clamp((viewportWidth - cardWidth) / 2, VIEWPORT_PADDING, maxLeft),
      top: clamp(viewportHeight / 3, VIEWPORT_PADDING, maxTop),
      side: "center",
    };
  }

  // Prefer below when there is room and the target is not taller than half the viewport.
  if (
    box.height <= viewportHeight / 2 &&
    box.bottom + CALLOUT_OFFSET + cardHeight + VIEWPORT_PADDING <=
      viewportHeight
  ) {
    return {
      left: clamp(box.left, VIEWPORT_PADDING, maxLeft),
      top: clamp(box.bottom + CALLOUT_OFFSET, VIEWPORT_PADDING, maxTop),
      side: "bottom",
    };
  }

  // Try above when the target sits near the bottom edge.
  if (
    box.height <= viewportHeight / 2 &&
    box.top - CALLOUT_OFFSET - cardHeight >= VIEWPORT_PADDING
  ) {
    return {
      left: clamp(box.left, VIEWPORT_PADDING, maxLeft),
      top: clamp(
        box.top - CALLOUT_OFFSET - cardHeight,
        VIEWPORT_PADDING,
        maxTop,
      ),
      side: "top",
    };
  }

  // Try right, then left, for tall sections.
  if (
    viewportWidth - box.right >=
    cardWidth + CALLOUT_OFFSET + VIEWPORT_PADDING
  ) {
    return {
      left: clamp(box.right + CALLOUT_OFFSET, VIEWPORT_PADDING, maxLeft),
      top: clamp(box.top, VIEWPORT_PADDING, maxTop),
      side: "right",
    };
  }
  if (box.left >= cardWidth + CALLOUT_OFFSET + VIEWPORT_PADDING) {
    return {
      left: clamp(
        box.left - CALLOUT_OFFSET - cardWidth,
        VIEWPORT_PADDING,
        maxLeft,
      ),
      top: clamp(box.top, VIEWPORT_PADDING, maxTop),
      side: "left",
    };
  }

  // Fallback near the bottom edge, centered horizontally.
  return {
    left: clamp((viewportWidth - cardWidth) / 2, VIEWPORT_PADDING, maxLeft),
    top: clamp(
      viewportHeight - cardHeight - VIEWPORT_PADDING,
      VIEWPORT_PADDING,
      maxTop,
    ),
    side: "bottom",
  };
}

function buildRestingRect(): DOMRect {
  const { width, height } = readViewportSize();
  return new DOMRect(width / 2, height / 3, 0, 0);
}

/**
 * Non-blocking guided tour overlay: draws a spotlight cutout around each step's
 * `data-tour` element, glides between targets, animates a pointer to visible
 * links when changing routes, and keeps the callout card inside the viewport.
 */
@Component({
  selector: "aqua-tour-overlay",
  imports: [MatButtonModule, MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (tour.isOpen() && shownStep(); as shown) {
      <div
        aria-hidden="true"
        class="tour-spotlight"
        [attr.data-testid]="hole().width > 0 ? 'tour-spotlight' : 'tour-scrim'"
        [style.left.px]="hole().left"
        [style.top.px]="hole().top"
        [style.width.px]="hole().width"
        [style.height.px]="hole().height"
        [style.box-shadow]="scrimShadow"
      >
        @if (hole().width > 0) {
          <div class="tour-ring"></div>
        }
      </div>

      @if (pointerTarget(); as pointer) {
        <div
          data-testid="tour-pointer"
          aria-hidden="true"
          class="tour-pointer"
          [style.transform]="
            'translate(' +
            (pointerPos().x - 4) +
            'px, ' +
            (pointerPos().y - 4) +
            'px)'
          "
        >
          <div
            class="tour-pointer-inner"
            [class.tour-pointer-fade]="pointerPhase() === 'fade'"
          >
            @if (pointerPhase() !== "travel") {
              <span class="tour-pointer-ripple"></span>
            }
            <svg
              class="tour-pointer-arrow"
              [class.tour-pointer-press]="pointerPhase() === 'press'"
              viewBox="0 0 24 24"
              width="22"
              height="22"
              aria-hidden="true"
            >
              <path
                d="M4 3l7.07 16.97 2.51-7.39 7.39-2.51L4 3z"
                fill="var(--app-fixed-white)"
                stroke="var(--app-fixed-black)"
                stroke-width="1.75"
                stroke-linejoin="round"
              />
            </svg>
            <span
              class="tour-pointer-label"
              [class.tour-pointer-label-left]="pointerLabelLeft()"
            >
              Click “{{ pointer.label }}”
            </span>
          </div>
        </div>
      }

      @if (!pointerTarget()) {
        <section
          #calloutEl
          data-tour-callout=""
          class="tour-callout"
          [class.tour-callout-hidden]="isCalloutHidden()"
          [attr.inert]="isCalloutHidden() ? '' : null"
          role="dialog"
          aria-modal="false"
          tabindex="-1"
          [attr.aria-labelledby]="titleId"
          [attr.aria-describedby]="bodyId"
          [style.left.px]="calloutPos().left"
          [style.top.px]="calloutPos().top"
        >
          <div class="tour-callout-header">
            <h2 [id]="titleId" class="tour-callout-title">{{ shown.title }}</h2>
            <button
              type="button"
              mat-icon-button
              class="tour-close-btn"
              aria-label="End the tour"
              (click)="endTour()"
            >
              <mat-icon svgIcon="close" aria-hidden="true" />
            </button>
          </div>

          <p [id]="bodyId" class="tour-callout-body">{{ shown.body }}</p>

          <div class="tour-callout-footer">
            <span class="tour-step-counter aqua-tabular">
              {{ stepPosition() }} of {{ totalCount() }}
            </span>
            <div class="tour-callout-actions">
              @if (canGoBack()) {
                <button
                  type="button"
                  matButton="text"
                  (click)="navigateStep(-1, $event.currentTarget)"
                >
                  Back
                </button>
              }
              <button
                #primaryBtn
                type="button"
                matButton="filled"
                (click)="navigateStep(1, $event.currentTarget)"
              >
                {{ isLastStep() ? "Done" : "Next" }}
              </button>
            </div>
          </div>
        </section>
      }
    }

    <p class="aqua-sr-only" aria-live="polite" data-testid="tour-live-region">
      {{ liveAnnouncement() }}
    </p>
  `,
  styles: `
    .tour-spotlight {
      position: fixed;
      z-index: 950;
      border-radius: var(--mat-sys-corner-medium);
      pointer-events: none;
    }

    .tour-ring {
      position: absolute;
      inset: 0;
      border-radius: var(--mat-sys-corner-medium);
      outline: 2px solid var(--mat-sys-primary);
    }

    .tour-callout {
      position: fixed;
      z-index: 960;
      box-sizing: border-box;
      width: min(320px, calc(100vw - 24px));
      padding: var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--app-float-shadow-raised);
      outline: none;
    }

    @media (prefers-reduced-motion: no-preference) {
      .tour-callout {
        transition: opacity var(--app-motion-duration-fast)
          var(--app-motion-easing-standard);
      }
    }

    .tour-callout-hidden {
      opacity: 0;
      pointer-events: none;
    }

    .tour-callout-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: var(--app-space-s);
    }

    .tour-callout-title {
      margin: 0;
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-title-medium-size);
      line-height: var(--mat-sys-title-medium-line-height);
      font-weight: var(--mat-sys-title-medium-weight);
      color: var(--mat-sys-on-surface);
    }

    .tour-close-btn {
      margin: calc(var(--app-space-xs) * -1);
      flex-shrink: 0;
    }

    .tour-callout-body {
      margin: var(--app-space-s) 0 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .tour-callout-footer {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-m);
      margin-top: var(--app-space-l);
    }

    .tour-step-counter {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .tour-callout-actions {
      display: flex;
      align-items: center;
      gap: var(--app-space-xs);
    }

    .tour-pointer {
      position: fixed;
      left: 0;
      top: 0;
      z-index: 970;
      pointer-events: none;
    }

    .tour-pointer-inner {
      position: relative;
      opacity: 1;
      transition: opacity var(--app-motion-duration-fast)
        var(--app-motion-easing-standard);
    }

    .tour-pointer-fade {
      opacity: 0;
    }

    .tour-pointer-arrow {
      display: block;
      transition: transform var(--app-duration-fast) var(--app-easing-standard);
    }

    .tour-pointer-press {
      transform: scale(0.82);
    }

    .tour-pointer-ripple {
      position: absolute;
      left: -16px;
      top: -16px;
      width: 32px;
      height: 32px;
      border-radius: var(--mat-sys-corner-full);
      background-color: color-mix(
        in srgb,
        var(--mat-sys-primary) 40%,
        transparent
      );
      animation: tour-pointer-ping var(--app-motion-duration-slow)
        var(--app-motion-easing-emphasized-decelerate) 1 forwards;
    }

    @keyframes tour-pointer-ping {
      0% {
        transform: scale(0.5);
        opacity: 0.9;
      }
      100% {
        transform: scale(1.8);
        opacity: 0;
      }
    }

    .tour-pointer-label {
      position: absolute;
      top: 24px;
      left: 20px;
      white-space: nowrap;
      padding: var(--app-space-xs) var(--app-space-s);
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--app-float-shadow);
      font-size: var(--mat-sys-label-medium-size);
      line-height: var(--mat-sys-label-medium-line-height);
      font-weight: var(--mat-sys-label-medium-weight);
    }

    .tour-pointer-label-left {
      left: auto;
      right: 24px;
    }

    @media (forced-colors: active) {
      .tour-callout,
      .tour-pointer-label {
        border: 1px solid CanvasText;
      }

      .tour-ring {
        outline-color: Highlight;
      }
    }
  `,
})
export class TourOverlayComponent {
  readonly tour = inject(TourService);
  private readonly router = inject(Router);
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly doc = inject(DOCUMENT);
  private readonly destroyRef = inject(DestroyRef);

  private readonly calloutEl = viewChild<ElementRef<HTMLElement>>("calloutEl");
  private readonly primaryBtn = viewChild<
    unknown,
    ElementRef<HTMLButtonElement>
  >("primaryBtn", { read: ElementRef });

  readonly titleId = "aqua-tour-title";
  readonly bodyId = "aqua-tour-body";
  readonly scrimShadow =
    "0 0 0 100vmax color-mix(in srgb, var(--mat-sys-scrim) 55%, transparent)";

  /** Resolved route segments per step: segments, `undefined` (current page), or `null` (skip). */
  private readonly pages = signal<
    (TourRouteSegments | null | undefined)[] | null
  >(null);
  /** Step index whose route is open. */
  private readonly arrivedAt = signal<number | null>(null);
  /** Active cross-page pointer target (stable identity per navigation) and phase. */
  readonly pointerTarget = signal<PointerTarget | null>(null);
  readonly pointerPhase = signal<PointerPhase>("travel");
  readonly pointerPos = signal<{ x: number; y: number }>({ x: 0, y: 0 });
  readonly pointerLabelLeft = signal(false);

  /** Spotlight frame state. */
  private readonly spotlightBox = signal<DOMRect | null>(null);
  readonly hole = signal<DOMRect>(buildRestingRect());
  private readonly spotlightArrived = signal(false);
  private readonly spotlightLocate = signal<string | HTMLElement | null>(null);

  /** Viewport and callout dimensions for reactive callout clamping. */
  private readonly viewport = signal<{ width: number; height: number }>(
    readViewportSize(),
  );
  private readonly calloutSize = signal<{
    width: number;
    height: number;
  } | null>(null);

  /** Active spotlight target: keeps the same link identity across travel -> press. */
  private readonly spotlightTarget = computed<string | HTMLElement | null>(
    () => {
      const pointer = this.pointerTarget();
      if (pointer && this.pointerPhase() !== "fade") return pointer.link;
      const step = this.activeStep();
      return this.isOnPage() && step ? step.target : null;
    },
  );

  /** Displayed step index, synced before the callout becomes visible. */
  private readonly shownIndex = signal(0);

  /** Travel direction used when skipping unavailable or missing steps. */
  private direction: 1 | -1 = 1;
  private pressedRect: DOMRect | null = null;
  private priorFocus: HTMLElement | null = null;
  private wasOpen = false;
  private readonly skippedMissing = signal<ReadonlySet<number>>(new Set());

  readonly activeStep = computed<TourStep | null>(() => {
    const idx = this.tour.stepIndex();
    if (idx === null) return null;
    return this.tour.steps()[idx] ?? null;
  });

  readonly shownStep = computed<TourStep | null>(() => {
    const steps = this.tour.steps();
    if (steps.length === 0) return null;
    return steps[this.shownIndex()] ?? steps[0] ?? null;
  });

  readonly isOnPage = computed(() => {
    const idx = this.tour.stepIndex();
    return idx !== null && this.arrivedAt() === idx;
  });

  readonly isCalloutHidden = computed(
    () =>
      this.pointerTarget() !== null ||
      !this.isOnPage() ||
      !this.spotlightArrived(),
  );

  readonly liveAnnouncement = computed(() => {
    if (!this.tour.isOpen() || this.isCalloutHidden()) return "";
    const step = this.shownStep();
    return step ? `${step.title}. ${step.body}` : "";
  });

  readonly totalCount = computed(() => {
    const resolved = this.pages();
    const skipped = this.skippedMissing();
    if (!resolved) return this.tour.steps().length;
    return resolved.filter((page, i) => page !== null && !skipped.has(i))
      .length;
  });

  readonly stepPosition = computed(() => {
    const idx = this.shownIndex();
    const resolved = this.pages();
    const skipped = this.skippedMissing();
    if (!resolved) return idx + 1;
    let count = 0;
    for (let i = 0; i <= idx && i < resolved.length; i++) {
      if (resolved[i] !== null && !skipped.has(i)) count += 1;
    }
    return Math.max(1, count);
  });

  readonly canGoBack = computed(() => {
    const idx = this.shownIndex();
    const resolved = this.pages();
    const skipped = this.skippedMissing();
    if (!resolved) return idx > 0;
    for (let i = idx - 1; i >= 0; i--) {
      if (resolved[i] !== null && !skipped.has(i)) return true;
    }
    return false;
  });

  readonly isLastStep = computed(() => {
    const idx = this.shownIndex();
    const steps = this.tour.steps();
    const resolved = this.pages();
    const skipped = this.skippedMissing();
    if (!resolved) return idx >= steps.length - 1;
    for (let i = idx + 1; i < resolved.length; i++) {
      if (resolved[i] !== null && !skipped.has(i)) return false;
    }
    return true;
  });

  readonly calloutPos = computed<CalloutPosition>(() => {
    this.shownIndex();
    const box = this.spotlightBox();
    const { width: vw, height: vh } = this.viewport();
    const observed = this.calloutSize();
    const cardRect = this.calloutEl()?.nativeElement.getBoundingClientRect();
    const measuredWidth =
      observed && observed.width > 0
        ? observed.width
        : cardRect && cardRect.width > 0
          ? cardRect.width
          : Math.min(CALLOUT_WIDTH, Math.max(0, vw - 2 * VIEWPORT_PADDING));
    const measuredHeight =
      observed && observed.height > 0
        ? observed.height
        : cardRect && cardRect.height > 0
          ? cardRect.height
          : DEFAULT_CALLOUT_HEIGHT;
    return computeCalloutPosition(box, vw, vh, measuredWidth, measuredHeight);
  });

  constructor() {
    // Capture prior focus on open and restore it on close.
    effect(() => {
      const open = this.tour.isOpen();
      if (open && !this.wasOpen) {
        this.wasOpen = true;
        const active = this.doc.activeElement;
        this.priorFocus =
          active instanceof HTMLElement && active !== this.doc.body
            ? active
            : null;
      } else if (!open && this.wasOpen) {
        this.wasOpen = false;
        const restoreTarget = this.priorFocus;
        this.priorFocus = null;
        if (
          restoreTarget?.isConnected &&
          !isInsideOverlay(this.doc.activeElement)
        ) {
          queueMicrotask(() => {
            if (
              restoreTarget.isConnected &&
              !isInsideOverlay(this.doc.activeElement)
            ) {
              restoreTarget.focus({ preventScroll: true });
            }
          });
        }
      }
    });

    // Move focus into the callout once it becomes visible.
    effect(() => {
      if (!this.tour.isOpen() || this.isCalloutHidden()) return;
      this.shownIndex();
      const card = this.calloutEl()?.nativeElement;
      const primary = this.primaryBtn()?.nativeElement;
      if (!card) return;
      const active = this.doc.activeElement;
      if (isInsideOverlay(active)) return;
      if (active instanceof HTMLElement && card.contains(active)) return;
      queueMicrotask(() => {
        if (this.isCalloutHidden()) return;
        const target = primary?.isConnected ? primary : card;
        target.focus({ preventScroll: true });
      });
    });

    // Observe callout card size changes for viewport clamping.
    effect((onCleanup) => {
      const el = this.calloutEl()?.nativeElement;
      if (!el || typeof ResizeObserver === "undefined") {
        this.calloutSize.set(null);
        return;
      }
      const update = () => {
        const rect = el.getBoundingClientRect();
        if (rect.width > 0 && rect.height > 0) {
          this.calloutSize.set({ width: rect.width, height: rect.height });
        }
      };
      update();
      const observer = new ResizeObserver(update);
      observer.observe(el);
      onCleanup(() => observer.disconnect());
    });

    // Resolve every step's route when the tour opens or the selected agent changes.
    effect((onCleanup) => {
      if (!this.tour.isOpen()) {
        this.resetSessionState();
        return;
      }
      const steps = this.tour.steps();
      const agentKey = this.agentContext.agentKey();

      // Synchronously clear stale per-agent resolution state before re-resolving.
      this.pages.set(null);
      this.skippedMissing.set(new Set());
      this.arrivedAt.set(null);
      this.spotlightArrived.set(false);
      this.spotlightBox.set(null);

      const currentIndex = untracked(() => this.tour.stepIndex());
      if (currentIndex !== null && currentIndex >= steps.length) {
        this.tour.show(steps.length - 1);
      }

      let active = true;
      onCleanup(() => {
        active = false;
      });
      void untracked(() =>
        resolveTourPages(steps, {
          cache: this.cache,
          api: this.api,
          agentKey,
        }),
      ).then((resolved) => {
        if (active) this.pages.set(resolved);
      });
    });

    // Navigate to the active step's route (animating a pointer to a visible link when possible).
    effect((onCleanup) => {
      const index = this.tour.stepIndex();
      const resolved = this.pages();
      if (index === null || resolved === null) return;

      // Hide the callout synchronously on every step transition so stale copy never flashes.
      this.spotlightArrived.set(false);
      this.spotlightBox.set(null);

      let active = true;
      const timers: ReturnType<typeof setTimeout>[] = [];
      const cleanups: (() => void)[] = [];
      const wait = (ms: number) =>
        new Promise<void>((resolve) => {
          timers.push(setTimeout(resolve, ms));
        });
      onCleanup(() => {
        active = false;
        for (const timer of timers) clearTimeout(timer);
        for (const cleanup of cleanups) cleanup();
        this.pointerTarget.set(null);
        this.pointerPhase.set("travel");
      });

      const segments = resolved[index];
      if (
        segments === null ||
        untracked(() => this.skippedMissing().has(index))
      ) {
        this.advancePastUnavailable(index);
        return;
      }

      const queryParams = untracked(() => this.agentContext.agentQueryParams());
      const expectedAgent =
        typeof queryParams["agent"] === "string"
          ? queryParams["agent"]
          : undefined;
      const currentPath = normalizePath(this.router.url);
      const currentAgent = extractAgentParam(this.router.url);
      const targetPath = segments
        ? normalizePath(
            this.router.serializeUrl(this.router.createUrlTree([...segments])),
          )
        : undefined;

      if (
        targetPath === undefined ||
        (targetPath === currentPath && currentAgent === expectedAgent)
      ) {
        this.shownIndex.set(index);
        this.arrivedAt.set(index);
        return;
      }

      void (async () => {
        const navigateDirectly = async (): Promise<boolean> => {
          const navigated = await this.router
            .navigate([...(segments ?? [])], {
              queryParams,
            })
            .catch(() => false);
          if (!active) return false;
          if (!navigated) {
            this.tour.end();
            return false;
          }
          return true;
        };

        const link = prefersReducedMotion()
          ? null
          : findVisibleLinkTo(this.doc, targetPath, expectedAgent);
        if (!link) {
          if (!(await navigateDirectly())) return;
          this.shownIndex.set(index);
          this.arrivedAt.set(index);
          return;
        }
        this.pointerLabelLeft.set(
          link.getBoundingClientRect().right > window.innerWidth - 220,
        );
        this.pointerPhase.set("travel");
        this.pointerTarget.set({
          link,
          label: describeLink(link),
          from: this.pressedRect,
          startedAt: performance.now(),
        });
        await wait(TRAVEL_MS + PAUSE_MS);
        if (!active) return;
        this.pointerPhase.set("press");
        await wait(PRESS_MS);
        if (!active) return;

        if (!link.isConnected) {
          if (!(await navigateDirectly())) return;
        } else {
          const navDone = this.waitForNavigation(
            NAVIGATE_TIMEOUT_MS,
            timers,
            cleanups,
          );
          link.click();
          const outcome = await navDone;
          if (!active) return;
          if (outcome === "cancel" || outcome === "error") {
            this.tour.end();
            return;
          }
          if (
            normalizePath(this.router.url) !== targetPath ||
            extractAgentParam(this.router.url) !== expectedAgent
          ) {
            if (!(await navigateDirectly())) return;
          }
        }

        this.shownIndex.set(index);
        this.arrivedAt.set(index);
        this.pointerPhase.set("fade");
        await wait(FADE_MS);
        if (active) {
          this.pointerTarget.set(null);
          this.pointerPhase.set("travel");
        }
      })();
    });

    // Animate the pointer frame-by-frame toward the link while traveling,
    // staying anchored at the link center during press and fade phases.
    effect((onCleanup) => {
      const pointer = this.pointerTarget();
      if (!pointer) return;
      const start = resolvePointerStart(pointer.from, pointer.link);
      this.pointerPos.set(start);
      let frame = 0;
      const follow = () => {
        if (pointer.link.isConnected) {
          const end = computeRectCenter(pointer.link.getBoundingClientRect());
          const phase = untracked(() => this.pointerPhase());
          const next =
            phase === "travel"
              ? (() => {
                  const t = easeInOutCubic(
                    Math.min(
                      1,
                      (performance.now() - pointer.startedAt) / TRAVEL_MS,
                    ),
                  );
                  return {
                    x: start.x + (end.x - start.x) * t,
                    y: start.y + (end.y - start.y) * t,
                  };
                })()
              : end;
          const prev = untracked(() => this.pointerPos());
          if (prev.x !== next.x || prev.y !== next.y) {
            this.pointerPos.set(next);
          }
        }
        frame = requestAnimationFrame(follow);
      };
      frame = requestAnimationFrame(follow);
      onCleanup(() => cancelAnimationFrame(frame));
    });

    // Track the active spotlight target every frame, scrolling it into view and
    // skipping the step if the target does not appear within GRACE_MS.
    effect((onCleanup) => {
      if (!this.tour.isOpen()) return;
      const locate = this.spotlightTarget();
      if (locate === null) return;

      const currentIndex = untracked(() => this.tour.stepIndex());
      const glideMs = prefersReducedMotion() ? 0 : GLIDE_MS;
      let frame = 0;
      let foundAt: number | null = null;
      let settled = false;
      let scrolledAt = Number.NEGATIVE_INFINITY;
      let wheelAt = Number.NEGATIVE_INFINITY;
      let missingSince: number | null = null;
      let box: DOMRect | null = null;
      let hole = untracked(() => this.hole());
      let arrived = false;
      let course: "element" | "rest" | null = null;
      let from = hole;
      let setOff = 0;
      let skipped = false;
      let cachedEl: HTMLElement | null = null;

      const onWheel = () => {
        wheelAt = performance.now();
      };
      window.addEventListener("wheel", onWheel, {
        capture: true,
        passive: true,
      });

      const resolveTrackedElement = (): {
        element: HTMLElement | null;
        rect: DOMRect | null;
      } => {
        if (typeof locate !== "string") {
          const el = locate.isConnected ? locate : null;
          return {
            element: el,
            rect: el ? el.getBoundingClientRect() : null,
          };
        }
        if (cachedEl?.isConnected && cachedEl.dataset["tour"] === locate) {
          const cachedRect = cachedEl.getBoundingClientRect();
          if (cachedRect.width > 0 && cachedRect.height > 0) {
            return { element: cachedEl, rect: cachedRect };
          }
        }
        cachedEl = findVisibleTourElement(this.doc, locate);
        return {
          element: cachedEl,
          rect: cachedEl ? cachedEl.getBoundingClientRect() : null,
        };
      };

      const follow = () => {
        const now = performance.now();
        const { element, rect } = resolveTrackedElement();
        let goal: DOMRect | null = null;

        if (element && rect && rect.width > 0 && rect.height > 0) {
          missingSince = null;
          foundAt ??= now;
          if (
            !settled &&
            now - foundAt < SETTLE_MS &&
            now - wheelAt > WHEEL_QUIET_MS &&
            now - scrolledAt > RESCROLL_MS
          ) {
            if (isInView(element, rect)) {
              settled = true;
            } else {
              scrolledAt = now;
              element.scrollIntoView?.({
                block: "center",
                behavior: glideMs ? "smooth" : "auto",
              });
            }
          }
          box = rect;
          goal = new DOMRect(
            rect.x - RING_GAP,
            rect.y - RING_GAP,
            rect.width + 2 * RING_GAP,
            rect.height + 2 * RING_GAP,
          );
        } else {
          missingSince ??= now;
          if (now - missingSince > GRACE_MS) {
            if (
              typeof locate === "string" &&
              currentIndex !== null &&
              !skipped
            ) {
              skipped = true;
              this.skippedMissing.update((prev) => {
                const next = new Set(prev);
                next.add(currentIndex);
                return next;
              });
              this.advancePastUnavailable(currentIndex);
              return;
            }
            box = null;
            goal = buildRestingRect();
          }
        }

        if (goal) {
          const heading = box ? "element" : "rest";
          if (heading !== course) {
            course = heading;
            from = hole;
            setOff = now;
          }
          const progress = glideMs ? Math.min(1, (now - setOff) / glideMs) : 1;
          hole =
            progress === 1
              ? goal
              : interpolateRect(from, goal, easeInOutCubic(progress));
          arrived = progress === 1;
        }

        const prevHole = untracked(() => this.hole());
        const prevBox = untracked(() => this.spotlightBox());
        const prevArrived = untracked(() => this.spotlightArrived());
        const prevLocate = untracked(() => this.spotlightLocate());
        if (
          prevLocate !== locate ||
          prevArrived !== arrived ||
          !isSameBox(prevHole, hole) ||
          !isSameBox(prevBox, box)
        ) {
          this.spotlightLocate.set(locate);
          this.spotlightBox.set(box);
          this.hole.set(hole);
          this.spotlightArrived.set(arrived);
        }

        frame = requestAnimationFrame(follow);
      };

      follow();
      onCleanup(() => {
        cancelAnimationFrame(frame);
        window.removeEventListener("wheel", onWheel, { capture: true });
      });
    });

    this.destroyRef.onDestroy(() => {
      this.resetSessionState();
    });
  }

  /**
   * Updates stored viewport dimensions on resize so callout clamping reacts.
   */
  @HostListener("window:resize")
  onWindowResize(): void {
    this.viewport.set(readViewportSize());
  }

  /**
   * Handles global keyboard navigation while the tour is open.
   *
   * @param event - Keyboard event from the window.
   */
  @HostListener("window:keydown", ["$event"])
  onWindowKeydown(event: KeyboardEvent): void {
    if (!this.tour.isOpen() || event.defaultPrevented) return;
    if (isEditableTarget(event.target)) return;
    if (event.key === "Escape") {
      if (isInsideOverlay(event.target)) return;
      event.preventDefault();
      this.endTour();
      return;
    }
    if (event.key !== "ArrowRight" && event.key !== "ArrowLeft") return;
    if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) {
      return;
    }
    if (
      isInsideOverlay(event.target) ||
      isInsideHorizontalControl(event.target)
    ) {
      return;
    }
    event.preventDefault();
    this.navigateStep(event.key === "ArrowRight" ? 1 : -1);
  }

  /**
   * Advances or rewinds the tour to the next available step in `delta` direction.
   *
   * @param delta - `1` for next, `-1` for back.
   * @param source - Button element clicked, used as the pointer origin.
   */
  navigateStep(delta: 1 | -1, source?: EventTarget | null): void {
    const idx = this.tour.stepIndex();
    if (idx === null) return;
    const origin =
      source instanceof Element
        ? source
        : (this.primaryBtn()?.nativeElement ?? null);
    this.pressedRect = origin?.getBoundingClientRect() ?? null;
    this.direction = delta;
    const targetIdx = this.findAvailableStepIndex(idx, delta);
    if (delta === 1) {
      if (targetIdx === null) {
        this.endTour();
      } else {
        this.spotlightArrived.set(false);
        this.spotlightBox.set(null);
        this.tour.show(targetIdx);
      }
      return;
    }
    if (targetIdx !== null) {
      this.spotlightArrived.set(false);
      this.spotlightBox.set(null);
      this.tour.show(targetIdx);
    }
  }

  /**
   * Closes the tour and clears overlay state.
   */
  endTour(): void {
    this.tour.end();
  }

  /**
   * Waits for the next Angular Router navigation completion event, or resolves
   * with `"timeout"` if the click did not trigger a router navigation.
   *
   * @param timeoutMs - Maximum wait time in ms.
   * @param timers - Timer list cleared on effect cleanup.
   * @param cleanups - Cleanup callback list invoked on effect cleanup.
   * @returns Outcome of the router navigation.
   */
  private waitForNavigation(
    timeoutMs: number,
    timers: ReturnType<typeof setTimeout>[],
    cleanups: (() => void)[],
  ): Promise<NavigationOutcome> {
    return new Promise<NavigationOutcome>((resolve) => {
      let settled = false;
      let fallbackTimer: ReturnType<typeof setTimeout> | null = null;
      const clearFallback = () => {
        if (fallbackTimer !== null) {
          clearTimeout(fallbackTimer);
          fallbackTimer = null;
        }
      };
      const finish = (outcome: NavigationOutcome) => {
        if (settled) return;
        settled = true;
        clearFallback();
        sub.unsubscribe();
        resolve(outcome);
      };
      const sub = this.router.events.subscribe((event) => {
        if (event instanceof NavigationStart) clearFallback();
        else if (event instanceof NavigationEnd) finish("end");
        else if (event instanceof NavigationCancel) finish("cancel");
        else if (event instanceof NavigationError) finish("error");
      });
      fallbackTimer = setTimeout(() => finish("timeout"), timeoutMs);
      timers.push(fallbackTimer);
      cleanups.push(() => {
        clearFallback();
        sub.unsubscribe();
      });
    });
  }

  private findAvailableStepIndex(
    fromIndex: number,
    delta: 1 | -1,
  ): number | null {
    const total = this.tour.steps().length;
    const resolved = this.pages();
    const skipped = this.skippedMissing();
    let candidate = fromIndex + delta;
    while (candidate >= 0 && candidate < total) {
      if (
        (!resolved || resolved[candidate] !== null) &&
        !skipped.has(candidate)
      ) {
        return candidate;
      }
      candidate += delta;
    }
    return null;
  }

  private advancePastUnavailable(fromIndex: number): void {
    const candidate = this.findAvailableStepIndex(fromIndex, this.direction);
    if (candidate !== null) {
      this.tour.show(candidate);
      return;
    }
    if (this.direction === 1) {
      this.tour.end();
      return;
    }
    // Going backwards past all earlier steps: fall forward to the first valid step or end.
    const total = this.tour.steps().length;
    const resolved = this.pages();
    const skipped = this.skippedMissing();
    for (let i = 0; i < total; i++) {
      if ((!resolved || resolved[i] !== null) && !skipped.has(i)) {
        this.tour.show(i);
        return;
      }
    }
    this.tour.end();
  }

  private resetSessionState(): void {
    this.pages.set(null);
    this.arrivedAt.set(null);
    this.pointerTarget.set(null);
    this.pointerPhase.set("travel");
    this.spotlightBox.set(null);
    this.hole.set(buildRestingRect());
    this.spotlightArrived.set(false);
    this.spotlightLocate.set(null);
    this.calloutSize.set(null);
    this.shownIndex.set(0);
    this.direction = 1;
    this.pressedRect = null;
    this.skippedMissing.set(new Set());
  }
}
