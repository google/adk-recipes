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
import { DestroyRef, Injectable, inject } from "@angular/core";

/**
 * Single page-wide hover surface slot: ensures at most one hover surface
 * (`[aquaDatatip]` card or Material `matTooltip`) is visible at any time so
 * overlapping popovers never stack on top of one another.
 */
@Injectable({ providedIn: "root" })
export class HoverSurfaceCoordinator {
  private readonly doc = inject(DOCUMENT);
  private readonly destroyRef = inject(DestroyRef);

  private activeCloser: (() => void) | null = null;
  private activeTooltipTrigger: HTMLElement | null = null;

  constructor() {
    const onEnterTooltip = (event: Event) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      const trigger = target.closest<HTMLElement>(".mat-mdc-tooltip-trigger");
      if (!trigger) return;
      this.activeTooltipTrigger = trigger;
      // Entering any Material tooltip trigger dismisses any open datatip card.
      this.dismissActiveSurface();
    };

    const onLeaveTooltip = (event: Event) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      const trigger = target.closest<HTMLElement>(".mat-mdc-tooltip-trigger");
      if (trigger && trigger === this.activeTooltipTrigger) {
        this.activeTooltipTrigger = null;
      }
    };

    this.doc.addEventListener("pointerover", onEnterTooltip, true);
    this.doc.addEventListener("focusin", onEnterTooltip, true);
    this.doc.addEventListener("pointerout", onLeaveTooltip, true);
    this.doc.addEventListener("focusout", onLeaveTooltip, true);

    this.destroyRef.onDestroy(() => {
      this.doc.removeEventListener("pointerover", onEnterTooltip, true);
      this.doc.removeEventListener("focusin", onEnterTooltip, true);
      this.doc.removeEventListener("pointerout", onLeaveTooltip, true);
      this.doc.removeEventListener("focusout", onLeaveTooltip, true);
      this.activeCloser = null;
      this.activeTooltipTrigger = null;
    });
  }

  /**
   * Claims the single active hover slot, immediately closing any previously
   * active hover card and dismissing any active Material tooltip.
   */
  claimSurface(close: () => void): void {
    if (this.activeCloser && this.activeCloser !== close) {
      const prev = this.activeCloser;
      this.activeCloser = null;
      prev();
    }
    this.dismissActiveTooltip();
    this.activeCloser = close;
  }

  /** Releases the slot when the owning surface closes on its own. */
  releaseSurface(close: () => void): void {
    if (this.activeCloser === close) {
      this.activeCloser = null;
    }
  }

  /** Closes whichever custom hover surface currently owns the slot. */
  dismissActiveSurface(): void {
    const current = this.activeCloser;
    if (!current) return;
    this.activeCloser = null;
    current();
  }

  private dismissActiveTooltip(): void {
    const trigger = this.activeTooltipTrigger;
    if (!trigger) return;
    this.activeTooltipTrigger = null;
    trigger.dispatchEvent(new MouseEvent("mouseleave", { bubbles: false }));
  }
}
