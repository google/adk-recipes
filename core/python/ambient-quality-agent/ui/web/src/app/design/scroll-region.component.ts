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

import { InputModalityDetector } from "@angular/cdk/a11y";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  type ElementRef,
  inject,
  input,
  signal,
  viewChild,
} from "@angular/core";
import { observeElementWidth } from "./element-width";

/**
 * The sideways scroll region of a table: in an edge-to-edge sheet, or the
 * table view of a chart.
 *
 * A table that is wider than its sheet keeps its type size and its gutters
 * and scrolls sideways. An edge with content past it fades out, and the
 * region is a keyboard stop only while it scrolls.
 */
@Component({
  selector: "aqua-scroll-region",
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <!-- The frame carries the focus ring: the edge fade of the scroll region
         would clip a ring drawn on the region itself. -->
    <div class="frame">
      <div
        #region
        class="region"
        [class.region--fade-start]="canScrollStart()"
        [class.region--fade-end]="canScrollEnd()"
        [attr.tabindex]="scrolls() ? 0 : null"
        role="region"
        [attr.aria-label]="label()"
        (focusin)="revealFocused($event)"
      >
        <ng-content />
      </div>
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* A flow root, so the negative margin of the region stays inside the
       frame and the frame keeps the box of the table. */
    .frame {
      display: flow-root;
      min-width: 0;
    }

    /* In an edge-to-edge sheet the ring stands inside the region and
       follows the corners of the card. A region inside a padded sheet sets
       the two properties to draw it around the region instead, clear of
       its first column. */
    .frame:has(> .region:focus-visible) {
      outline: 3px solid var(--mat-sys-on-surface);
      outline-offset: var(--scroll-ring-offset, -3px);
      border-radius: var(
        --scroll-ring-radius,
        var(--mat-sys-corner-large)
      );
    }

    /* The card is edge to edge: .aqua-table owns header top padding;
       a control that is brought into view stops clear of a faded edge. */
    .region {
      --fade-start: 0px;
      --fade-end: 0px;

      position: relative;
      box-sizing: border-box;
      /* A scroll box clips at its padding edge. A region whose cells have
         no padding at the start sets the room a focus ring needs around a
         control of its first or last column; the margin takes the room
         back, so the table stays where it is. */
      width: calc(100% + 2 * var(--scroll-ring-room, 0px));
      margin: calc(-1 * var(--scroll-ring-room, 0px));
      padding: var(--scroll-ring-room, 0px);
      overflow-x: auto;
      scroll-padding-inline: var(--fade-start) var(--fade-end);
      scrollbar-width: thin;
    }

    .region:focus-visible {
      outline: none;
    }

    .region--fade-start {
      --fade-start: calc(var(--app-space-xxl) * 2);
    }

    .region--fade-end {
      --fade-end: calc(var(--app-space-xxl) * 2);
    }

    .region--fade-start,
    .region--fade-end {
      -webkit-mask-image: linear-gradient(
        to right,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
      mask-image: linear-gradient(
        to right,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
    }

    .region--fade-start:dir(rtl),
    .region--fade-end:dir(rtl) {
      -webkit-mask-image: linear-gradient(
        to left,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
      mask-image: linear-gradient(
        to left,
        transparent,
        black var(--fade-start),
        black calc(100% - var(--fade-end)),
        transparent
      );
    }
  `,
})
export class ScrollRegionComponent {
  private readonly inputModality = inject(InputModalityDetector);

  /** The accessible name of the region. */
  readonly label = input.required<string>();

  private readonly region = viewChild<ElementRef<HTMLDivElement>>("region");

  /** The width of the region, for a table that chooses its columns by it. */
  readonly widthPx = observeElementWidth();

  /** True while the content is wider than the region. */
  readonly scrolls = signal(false);
  /** True while the region has content past its start edge. */
  readonly canScrollStart = signal(false);
  /** True while the region has content past its end edge. */
  readonly canScrollEnd = signal(false);

  constructor() {
    const destroyRef = inject(DestroyRef);
    // The observer reports the first size and every later one after the
    // browser has laid the page out, so no size is read before a frame.
    afterNextRender(() => {
      const el = this.region()?.nativeElement;
      if (!el || typeof ResizeObserver === "undefined") return;
      const measure = () => {
        const max = el.scrollWidth - el.clientWidth;
        // Negative in right-to-left layouts.
        const offset = Math.abs(el.scrollLeft);
        this.scrolls.set(max > 1);
        this.canScrollStart.set(max > 1 && offset > 1);
        this.canScrollEnd.set(max > 1 && offset < max - 1);
      };
      el.addEventListener("scroll", measure, { passive: true });
      const observer = new ResizeObserver(measure);
      observer.observe(el);
      const content = el.firstElementChild;
      if (content) observer.observe(content);
      destroyRef.onDestroy(() => {
        el.removeEventListener("scroll", measure);
        observer.disconnect();
      });
    });
  }

  /**
   * A browser leaves a focused control where it is when a part of it shows in
   * the region. After a key press the region scrolls to show all of it.
   */
  revealFocused(event: FocusEvent): void {
    const control = event.target;
    if (!(control instanceof HTMLElement) || control === event.currentTarget) {
      return;
    }
    if (this.inputModality.mostRecentModality !== "keyboard") return;
    control.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }
}
