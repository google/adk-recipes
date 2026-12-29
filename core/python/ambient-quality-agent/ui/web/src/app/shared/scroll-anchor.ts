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

import { afterNextRender, type Injector } from "@angular/core";

/**
 * Keeps an anchor element stationary in the viewport when collapsing an
 * expanded list (`Show less`), adjusting `window.scrollBy` by the vertical
 * delta after Angular commits the shorter DOM.
 *
 * @param anchor - Element to keep anchored (typically the Show less button or
 *   its enclosing footer).
 * @param collapse - State mutation that collapses the list.
 * @param injector - Host component injector for `afterNextRender`.
 */
export function anchorElementOnCollapse(
  anchor: HTMLElement | null | undefined,
  collapse: () => void,
  injector: Injector,
): void {
  const beforeTop = anchor?.getBoundingClientRect().top ?? null;
  collapse();
  if (beforeTop === null || typeof window === "undefined") return;
  afterNextRender(
    () => {
      if (!anchor?.isConnected) return;
      const delta = anchor.getBoundingClientRect().top - beforeTop;
      if (Math.abs(delta) > 1 && typeof window.scrollBy === "function") {
        window.scrollBy({ top: delta, behavior: "instant" });
      }
    },
    { injector },
  );
}
