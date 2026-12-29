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

import type { Page } from "@playwright/test";

/**
 * Waits until every finite animation and transition on the page has ended.
 *
 * Entrances fade in, so a contrast check that runs while one plays measures
 * half-transparent text. Endless animations (spinners, shimmers) are ignored.
 *
 * @param page The Playwright page to wait on.
 */
export async function waitForMotionToSettle(page: Page): Promise<void> {
  await page.waitForFunction(() =>
    document.getAnimations().every((animation) => {
      if (animation.playState !== "running") return true;
      const timing = animation.effect?.getComputedTiming();
      return timing?.iterations === Number.POSITIVE_INFINITY;
    }),
  );
}
