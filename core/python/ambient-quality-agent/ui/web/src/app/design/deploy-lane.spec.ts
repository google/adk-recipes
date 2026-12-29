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

import { describe, expect, it } from "vitest";
import { placePopover } from "./deploy-lane.component";

describe("placePopover", () => {
  it("stands beside the column on the side with more room", () => {
    // A column in the first half: the card starts 8px after its line.
    expect(placePopover(100, 800, 200)).toBe(108);
    // A column in the second half: the card ends 8px before its line.
    expect(placePopover(700, 800, 200)).toBe(492);
  });

  it("takes the other side when only that has room", () => {
    // 180px to the left, 212px to the right: the card of 200px fits right.
    expect(placePopover(188, 408, 200)).toBe(196);
  });

  it("stays inside the plot where no side has room, as on a phone", () => {
    // A plot of 286px and a card of 219px: over the column, clamped.
    for (const anchor of [10, 143, 280]) {
      const left = placePopover(anchor, 286, 219);
      expect(left).toBeGreaterThanOrEqual(0);
      expect(left + 219).toBeLessThanOrEqual(286);
    }
    // A card as wide as the plot starts at its edge.
    expect(placePopover(143, 286, 286)).toBe(0);
  });
});
