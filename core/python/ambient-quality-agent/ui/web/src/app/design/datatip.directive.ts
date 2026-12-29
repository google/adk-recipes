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

import {
  Overlay,
  type OverlayRef,
  type PositionStrategy,
  ScrollDispatcher,
  type ScrollStrategy,
} from "@angular/cdk/overlay";
import { ComponentPortal } from "@angular/cdk/portal";
import { DOCUMENT } from "@angular/common";
import {
  ChangeDetectionStrategy,
  Component,
  type ComponentRef,
  Directive,
  ElementRef,
  effect,
  inject,
  input,
  type OnDestroy,
  Renderer2,
  signal,
  ViewContainerRef,
} from "@angular/core";
import { MatIconModule } from "@angular/material/icon";
import { HoverSurfaceCoordinator } from "./hover-surface";

export type DatatipTone = "neutral" | "info" | "positive" | "error";

export interface DatatipBadge {
  readonly label: string;
  readonly tone?: DatatipTone;
  /** The icon the same badge has in the row the card describes. */
  readonly icon?: string;
}

export interface DatatipRow {
  readonly label: string;
  readonly value: string;
  readonly tone?: DatatipTone;
}

export interface DatatipSection {
  readonly title?: string;
  /** "metrics" aligns key left / tabular value right; "definitions" stacks term over description. */
  readonly layout?: "metrics" | "definitions";
  readonly rows: readonly DatatipRow[];
}

export interface DatatipModel {
  readonly title?: string;
  readonly value?: string;
  readonly valueTone?: DatatipTone;
  readonly badges?: readonly DatatipBadge[];
  readonly summary?: string;
  readonly sections?: readonly DatatipSection[];
  readonly footnote?: string;
}

let nextDatatipId = 0;

/** The room a card keeps to the window edges, and to its origin. */
const WINDOW_MARGIN_PX = 16;
const ORIGIN_GAP_PX = 8;

const SHOW_DELAY_MS = 140;
const HIDE_DELAY_MS = 60;

/** Holds a value between two bounds; the lower bound wins when they cross. */
function clamp(value: number, min: number, max: number): number {
  return Math.max(min, Math.min(value, max));
}

/**
 * Structured hover/focus/click datatip card backed by CDK Overlay: elevated
 * surface-bright sheet with clear header hierarchy, hairline-separated metric
 * or definition groups, tabular right-aligned figures, and muted footnote.
 */
@Component({
  selector: "aqua-datatip-card",
  imports: [MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    "[class.is-pinned]": "pinned()",
  },
  template: `
    @if (data(); as tip) {
      <div
        class="aqua-datatip-card aqua-enter-fade"
        role="tooltip"
        [id]="cardId()"
      >
        @if (tip.title || tip.value || tip.badges?.length || tip.summary) {
          <div class="dt-header">
            @if (tip.title || tip.value) {
              <div class="dt-head-row">
                @if (tip.title) {
                  <span class="dt-title">{{ tip.title }}</span>
                }
                @if (tip.value) {
                  <span
                    class="dt-value aqua-tabular"
                    [attr.data-tone]="tip.valueTone ?? 'neutral'"
                  >
                    {{ tip.value }}
                  </span>
                }
              </div>
            }
            @if (tip.badges?.length) {
              <div class="dt-badges">
                @for (badge of tip.badges; track badge.label) {
                  <span
                    class="dt-badge"
                    [attr.data-tone]="badge.tone ?? 'neutral'"
                  >
                    @if (badge.icon; as icon) {
                      <mat-icon
                        class="dt-badge-icon"
                        [svgIcon]="icon"
                        aria-hidden="true"
                      />
                    }
                    {{ badge.label }}
                  </span>
                }
              </div>
            }
            @if (tip.summary) {
              <p class="dt-summary">{{ tip.summary }}</p>
            }
          </div>
        }

        @for (section of tip.sections ?? []; track section.title ?? $index) {
          <div
            class="dt-section"
            [class.dt-section-defs]="section.layout === 'definitions'"
          >
            @if (section.title) {
              <p class="dt-section-title">{{ section.title }}</p>
            }
            <dl class="dt-rows">
              @for (row of section.rows; track row.label) {
                <div class="dt-row">
                  <dt class="dt-key">{{ row.label }}</dt>
                  <dd
                    class="dt-val"
                    [class.aqua-tabular]="section.layout !== 'definitions'"
                    [attr.data-tone]="row.tone ?? 'neutral'"
                  >
                    {{ row.value }}
                  </dd>
                </div>
              }
            </dl>
          </div>
        }

        @if (tip.footnote) {
          <p class="dt-footnote">{{ tip.footnote }}</p>
        }
      </div>
    }
  `,
  styles: `
    :host {
      display: flex;
      pointer-events: none;
    }

    :host(.is-pinned) {
      pointer-events: auto;
    }

    /* The directive limits the height to the room beside the origin, where
       a taller card scrolls. */
    .aqua-datatip-card {
      overflow-y: auto;
      box-sizing: border-box;
      min-width: 200px;
      /* On a phone a card is at most the window less 32px on each side: a
         card that starts at the text of a table cell (32px from the window
         edge) ends as far before the other edge. */
      max-width: min(380px, calc(100vw - 4 * var(--app-space-l)));
      padding: var(--app-space-l);
      border: var(--app-border-width) solid var(--app-on-surface-low);
      border-radius: var(--app-radius-large-increased);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--mat-sys-level2);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      text-align: start;
      white-space: normal;
    }

    .dt-header {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .dt-head-row {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-l);
    }

    .dt-title {
      font-size: var(--mat-sys-title-small-size);
      line-height: var(--mat-sys-title-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .dt-value {
      font-size: var(--mat-sys-title-small-size);
      line-height: var(--mat-sys-title-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      white-space: nowrap;
      flex-shrink: 0;
    }

    .dt-badges {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-xs);
    }

    /* The label badge of a table row (the shared status mark): a 24px pill
       with 12px corners, body-small in the on-surface ink, on the container
       fill of its tone. A card opens beside the badge it repeats. */
    .dt-badge {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      box-sizing: border-box;
      height: max(var(--app-space-xxl), 1.5rem);
      padding: 0 var(--app-space-s);
      border-radius: var(--mat-sys-corner-medium);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      background-color: var(--app-on-surface-low);
      color: var(--mat-sys-on-surface);
    }

    /* A fill alone marks the badge, so forced colors give it an edge, as
       the badge of the row. */
    @media (forced-colors: active) {
      .dt-badge {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .dt-badge-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .dt-badge[data-tone="positive"] .dt-badge-icon {
      color: var(--app-positive);
    }

    .dt-badge[data-tone="info"] {
      background-color: var(--mat-sys-primary-container);
    }

    .dt-badge[data-tone="positive"] {
      background-color: var(--app-positive-container);
    }

    .dt-badge[data-tone="error"] {
      background-color: var(--mat-sys-error-container);
    }

    .dt-summary {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .dt-section {
      padding-top: var(--app-space-m);
      border-top: var(--app-border-width) solid var(--app-on-surface-low);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .dt-section:first-child {
      padding-top: 0;
      border-top: 0;
    }

    .dt-section-title {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .dt-rows {
      margin: 0;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .dt-row {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-l);
    }

    .dt-key {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .dt-val {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
      text-align: end;
      white-space: nowrap;
      flex-shrink: 0;
    }

    .dt-section-defs .dt-rows {
      gap: var(--app-space-s);
    }

    .dt-section-defs .dt-row {
      flex-direction: column;
      align-items: stretch;
      gap: var(--app-space-xxs);
    }

    .dt-section-defs .dt-key {
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .dt-section-defs .dt-val {
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface-variant);
      text-align: start;
      white-space: normal;
    }

    .dt-value[data-tone="error"],
    .dt-val[data-tone="error"] {
      color: var(--app-status-error-text);
    }

    .dt-value[data-tone="positive"],
    .dt-val[data-tone="positive"] {
      color: var(--app-status-positive-text);
    }

    .dt-value[data-tone="info"],
    .dt-val[data-tone="info"] {
      color: var(--app-status-info-text);
    }

    .dt-footnote {
      margin: 0;
      padding-top: var(--app-space-s);
      border-top: var(--app-border-width) solid var(--app-on-surface-low);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }
  `,
})
export class DatatipCardComponent {
  readonly data = signal<DatatipModel | null>(null);
  readonly cardId = signal<string>("");
  readonly pinned = signal(false);
}

/**
 * Attaches a structured datatip card on hover and keyboard focus. When
 * `aquaDatatipPinOnClick` is enabled (used on headings and labels), clicking or
 * tapping keeps the card open until dismissed via Escape, outside click, or a
 * second click on the trigger.
 */
@Directive({
  selector: "[aquaDatatip]",
  exportAs: "aquaDatatip",
  host: {
    "(mouseenter)": "scheduleShow()",
    "(mouseleave)": "onMouseLeave()",
    "(focusin)": "onFocusIn()",
    "(focusout)": "onFocusOut($event)",
    "(mousedown)": "onMouseDown()",
    "(click)": "onClick($event)",
    "(keydown.escape)": "onEscape($event)",
  },
})
export class DatatipDirective implements OnDestroy {
  private readonly overlay = inject(Overlay);
  private readonly elementRef = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly viewContainerRef = inject(ViewContainerRef);
  private readonly renderer = inject(Renderer2);
  private readonly doc = inject(DOCUMENT);
  private readonly hoverSlot = inject(HoverSurfaceCoordinator);
  private readonly scrollDispatcher = inject(ScrollDispatcher);

  readonly aquaDatatip = input<DatatipModel | null>(null);
  readonly aquaDatatipAlign = input<"start" | "end">("start");
  /** Keeps the card open on click/tap for non-navigating heading and label tips. */
  readonly aquaDatatipPinOnClick = input(false);
  /** The element the card stands beside, when that is more than the host:
   *  the line of a row link whose badges wrap under the link. */
  readonly aquaDatatipAnchor = input<HTMLElement | null>(null);

  readonly isOpen = signal(false);
  readonly isPinned = signal(false);

  private readonly id = `aqua-datatip-${++nextDatatipId}`;
  private readonly closeSelf = (): void => this.hideNow();
  private overlayRef: OverlayRef | null = null;
  private cardRef: ComponentRef<DatatipCardComponent> | null = null;
  private showTimer: ReturnType<typeof setTimeout> | null = null;
  private hideTimer: ReturnType<typeof setTimeout> | null = null;
  private previousDescribedBy: string | null = null;
  private describedByAttached = false;
  private unlistenPointerDown: (() => void) | null = null;
  private unlistenEscape: (() => void) | null = null;
  private suppressFocusOpen = false;

  constructor() {
    effect(() => {
      const model = this.aquaDatatip();
      if (!model) {
        this.hideNow();
      } else if (this.cardRef) {
        this.cardRef.instance.data.set(model);
        // Other content has another size, so the card is placed again.
        this.cardRef.changeDetectorRef.detectChanges();
        this.overlayRef?.updatePosition();
      }
    });
  }

  scheduleShow(): void {
    if (this.isPinned()) return;
    this.clearTimers();
    if (!this.aquaDatatip()) return;
    if (this.overlayRef?.hasAttached()) return;
    this.showTimer = setTimeout(() => {
      this.showTimer = null;
      this.openOverlay();
    }, SHOW_DELAY_MS);
  }

  onMouseLeave(): void {
    if (this.isPinned()) return;
    this.scheduleHide();
  }

  onFocusIn(): void {
    if (this.suppressFocusOpen) return;
    // Open on keyboard focus only so mouse clicks on non-pinning links do not leave a stale card.
    if (!this.hasKeyboardFocus() || !this.aquaDatatip()) return;
    this.clearTimers();
    this.openOverlay();
  }

  onFocusOut(event: FocusEvent): void {
    if (!this.isPinned()) {
      this.hideNow();
      return;
    }
    const next = event.relatedTarget as Node | null;
    if (
      next &&
      !this.elementRef.nativeElement.contains(next) &&
      !this.overlayRef?.overlayElement.contains(next)
    ) {
      this.hideNow();
    }
  }

  onMouseDown(): void {
    if (this.aquaDatatipPinOnClick()) return;
    this.hideNow();
  }

  onClick(event: MouseEvent): void {
    if (!this.aquaDatatipPinOnClick()) {
      this.hideNow();
      return;
    }
    if (!this.aquaDatatip()) return;
    event.stopPropagation();
    this.togglePin();
  }

  onEscape(event: Event): void {
    if (!this.isOpen()) return;
    event.preventDefault();
    event.stopPropagation();
    this.hideNow();
  }

  /** Toggles pinned state for click, tap, and keyboard Enter/Space activation. */
  togglePin(): void {
    if (!this.aquaDatatip()) return;
    if (this.isPinned()) {
      this.hideNow();
      return;
    }
    this.clearTimers();
    this.isPinned.set(true);
    this.openOverlay();
    this.cardRef?.instance.pinned.set(true);
    this.attachPinListeners();
  }

  scheduleHide(): void {
    this.clearTimers();
    if (!this.overlayRef?.hasAttached()) return;
    this.hideTimer = setTimeout(() => {
      this.hideTimer = null;
      this.detachOverlay();
    }, HIDE_DELAY_MS);
  }

  hideNow(): void {
    this.clearTimers();
    this.isPinned.set(false);
    this.detachPinListeners();
    this.detachOverlay();
  }

  ngOnDestroy(): void {
    this.clearTimers();
    this.detachPinListeners();
    this.detachOverlay();
    this.overlayRef?.dispose();
    this.overlayRef = null;
  }

  private clearTimers(): void {
    if (this.showTimer !== null) {
      clearTimeout(this.showTimer);
      this.showTimer = null;
    }
    if (this.hideTimer !== null) {
      clearTimeout(this.hideTimer);
      this.hideTimer = null;
    }
  }

  private openOverlay(): void {
    const model = this.aquaDatatip();
    if (!model) return;
    this.hoverSlot.claimSurface(this.closeSelf);
    if (!this.overlayRef) {
      this.overlayRef = this.overlay.create({
        positionStrategy: this.createPositionStrategy(),
        panelClass: "aqua-datatip-pane",
        scrollStrategy: this.createScrollStrategy(),
        hasBackdrop: false,
      });
    }
    if (!this.overlayRef.hasAttached()) {
      const portal = new ComponentPortal(
        DatatipCardComponent,
        this.viewContainerRef,
      );
      this.cardRef = this.overlayRef.attach(portal);
      this.cardRef.instance.cardId.set(this.id);
      this.attachDescribedBy();
    }
    this.cardRef?.instance.data.set(model);
    this.cardRef?.instance.pinned.set(this.isPinned());
    // The card is placed by its size, so its content is drawn first.
    this.cardRef?.changeDetectorRef.detectChanges();
    this.overlayRef.updatePosition();
    this.isOpen.set(true);
  }

  /**
   * Creates the placement of a card. The card places itself: the flexible
   * strategy of the CDK tests the window margin at the end and the bottom
   * edge only, so a card could stand on the start or the top edge of the
   * window, or over its origin.
   */
  private createPositionStrategy(): PositionStrategy {
    return {
      attach: () => undefined,
      apply: () => this.placeCard(),
      dispose: () => undefined,
    };
  }

  /**
   * Places the card beside its origin.
   *
   * The card stands 8px under its origin, or over it when it fits there and
   * not under. A card taller than both rooms takes the larger one and
   * scrolls, so it never covers what it describes. It starts at the start
   * of its origin (at its end for `aquaDatatipAlign="end"`), then at the
   * other edge when it fits there only, and is else moved sideways until
   * it stands 16px inside the window. It keeps its width in every place.
   */
  private placeCard(): void {
    const pane = this.overlayRef?.overlayElement;
    const card = pane?.querySelector<HTMLElement>(".aqua-datatip-card");
    const root = this.doc.documentElement;
    if (!pane || !card) return;
    const anchor: HTMLElement =
      this.aquaDatatipAnchor() ?? this.elementRef.nativeElement;
    const origin = anchor.getBoundingClientRect();

    // The natural size: without a height limit, with the whole window width.
    card.style.maxHeight = "";
    pane.style.left = "0px";
    pane.style.top = "0px";
    const width = pane.offsetWidth;
    const naturalHeight = pane.offsetHeight;

    const reserved = WINDOW_MARGIN_PX + ORIGIN_GAP_PX;
    const roomUnder = Math.max(0, root.clientHeight - origin.bottom - reserved);
    const roomOver = Math.max(0, origin.top - reserved);
    const under =
      naturalHeight <= roomUnder ||
      (naturalHeight > roomOver && roomUnder >= roomOver);
    // An origin outside the window has more room beside it than the window
    // is high: the card is then as high as the window between its margins.
    const room = Math.floor(
      Math.min(
        under ? roomUnder : roomOver,
        root.clientHeight - 2 * WINDOW_MARGIN_PX,
      ),
    );
    const height = Math.min(naturalHeight, room);
    card.style.maxHeight = naturalHeight > room ? `${room}px` : "";

    const maxTop = root.clientHeight - WINDOW_MARGIN_PX - height;
    const top = under
      ? origin.bottom + ORIGIN_GAP_PX
      : origin.top - ORIGIN_GAP_PX - height;

    const minLeft = WINDOW_MARGIN_PX;
    const maxLeft = root.clientWidth - WINDOW_MARGIN_PX - width;
    const atStart = origin.left;
    const atEnd = origin.right - width;
    const rtl = getComputedStyle(anchor).direction === "rtl";
    const endFirst = (this.aquaDatatipAlign() === "end") !== rtl;
    const candidates = endFirst ? [atEnd, atStart] : [atStart, atEnd];
    const fits = (left: number) => left >= minLeft && left <= maxLeft;
    const left = candidates.find(fits) ?? candidates[0];

    // An origin that left the window keeps its card inside the margins.
    pane.style.top = `${Math.round(clamp(top, WINDOW_MARGIN_PX, maxTop))}px`;
    pane.style.left = `${Math.round(clamp(left, minLeft, maxLeft))}px`;
  }

  /**
   * Creates the answer of a card to a scroll of the page. A card that pins
   * or that the keyboard opened follows its origin: the scroll that brings
   * a focused origin into view must not close the card the focus opened. A
   * card under the pointer closes, because its origin leaves the pointer.
   */
  private createScrollStrategy(): ScrollStrategy {
    let subscription: { unsubscribe(): void } | null = null;
    return {
      attach: () => undefined,
      enable: () => {
        subscription ??= this.scrollDispatcher.scrolled(0).subscribe(() => {
          if (this.aquaDatatipPinOnClick() || this.hasKeyboardFocus()) {
            this.overlayRef?.updatePosition();
          } else {
            this.hideNow();
          }
        });
      },
      disable: () => {
        subscription?.unsubscribe();
        subscription = null;
      },
    };
  }

  private hasKeyboardFocus(): boolean {
    const el = this.elementRef.nativeElement;
    return (
      typeof el.matches === "function" &&
      (el.matches(":focus-visible") ||
        el.querySelector(":focus-visible") !== null)
    );
  }

  private detachOverlay(): void {
    if (this.overlayRef?.hasAttached()) {
      this.overlayRef.detach();
    }
    this.cardRef = null;
    this.isOpen.set(false);
    this.restoreDescribedBy();
    this.hoverSlot.releaseSurface(this.closeSelf);
  }

  private attachPinListeners(): void {
    this.detachPinListeners();
    this.unlistenPointerDown = this.renderer.listen(
      this.doc,
      "pointerdown",
      (event: Event) => {
        const target = event.target as Node | null;
        if (!target) return;
        if (
          this.elementRef.nativeElement.contains(target) ||
          this.overlayRef?.overlayElement.contains(target)
        ) {
          return;
        }
        this.hideNow();
      },
    );
    this.unlistenEscape = this.renderer.listen(
      this.doc,
      "keydown",
      (event: KeyboardEvent) => {
        if (event.key !== "Escape") return;
        event.preventDefault();
        event.stopPropagation();
        this.hideNow();
        this.suppressFocusOpen = true;
        try {
          this.elementRef.nativeElement.focus();
        } finally {
          this.suppressFocusOpen = false;
        }
      },
    );
  }

  private detachPinListeners(): void {
    this.unlistenPointerDown?.();
    this.unlistenPointerDown = null;
    this.unlistenEscape?.();
    this.unlistenEscape = null;
  }

  private attachDescribedBy(): void {
    if (this.describedByAttached) return;
    const el = this.elementRef.nativeElement;
    this.previousDescribedBy = el.getAttribute("aria-describedby");
    const next = this.previousDescribedBy
      ? `${this.previousDescribedBy} ${this.id}`
      : this.id;
    this.renderer.setAttribute(el, "aria-describedby", next);
    this.describedByAttached = true;
  }

  private restoreDescribedBy(): void {
    if (!this.describedByAttached) return;
    const el = this.elementRef.nativeElement;
    if (this.previousDescribedBy) {
      this.renderer.setAttribute(
        el,
        "aria-describedby",
        this.previousDescribedBy,
      );
    } else {
      this.renderer.removeAttribute(el, "aria-describedby");
    }
    this.previousDescribedBy = null;
    this.describedByAttached = false;
  }
}
