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
  afterNextRender,
  DestroyRef,
  Directive,
  ElementRef,
  effect,
  inject,
  input,
} from "@angular/core";

/**
 * Keeps its host at least as tall as it has been since the key last changed.
 *
 * A paged table is shorter on its last page, which moves the paginator under
 * it away from the pointer. With the key set to what defines the pages (the
 * number of rows and the page size), the table keeps the height of its
 * tallest page, and the paginator stays where it is from page to page. A
 * host whose key is null has no pages: it keeps its natural height.
 */
@Directive({ selector: "[aquaHoldHeight]" })
export class HoldHeightDirective {
  /** The value whose change lets the host take its natural height again. */
  readonly key = input.required<unknown>({ alias: "aquaHoldHeight" });

  constructor() {
    const host = inject<ElementRef<HTMLElement>>(ElementRef).nativeElement;
    const destroyRef = inject(DestroyRef);
    let held = 0;

    const release = () => {
      held = 0;
      host.style.minHeight = "";
    };

    effect(() => {
      this.key();
      release();
    });

    afterNextRender(() => {
      const win = host.ownerDocument.defaultView;
      if (!win || typeof ResizeObserver === "undefined") return;
      // Another window width wraps the content differently, so the height
      // held for the old width no longer fits.
      win.addEventListener("resize", release, { passive: true });
      destroyRef.onDestroy(() => win.removeEventListener("resize", release));
      const observer = new ResizeObserver((entries) => {
        const size = entries[entries.length - 1]?.borderBoxSize?.[0];
        const height = Math.ceil(size?.blockSize ?? host.offsetHeight);
        if (this.key() != null && height > held) {
          held = height;
          // The measured height is the border box, so the minimum is one too.
          host.style.boxSizing = "border-box";
          host.style.minHeight = `${height}px`;
        }
      });
      observer.observe(host);
      destroyRef.onDestroy(() => observer.disconnect());
    });
  }
}
