// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import assert from "node:assert/strict";
import test from "node:test";
import {
  OVERLAY_LAYOUT_MARGIN,
  rectIntersectionArea,
  solveOverlayLayout,
  type OverlayLayoutItem,
  type ProtectedRect,
} from "./overlay_layout.ts";

test("solveOverlayLayout achieves 0% overlap across 8 stacked cards inside viewport margins", () => {
  const viewport = { width: 1440, height: 900 };
  const items: OverlayLayoutItem[] = Array.from({ length: 8 }, (_, i) => ({
    id: `card-${i + 1}`,
    anchorX: 720,
    anchorY: 450,
    width: 240,
    height: 150,
    preferredLeft: 720,
    preferredTop: 450,
  }));

  const solved = solveOverlayLayout(items, [], viewport);
  assert.equal(solved.length, 8);

  for (const s of solved) {
    assert.ok(
      s.left >= OVERLAY_LAYOUT_MARGIN - 0.1,
      `${s.id} left=${s.left} clipped`,
    );
    assert.ok(
      s.top >= OVERLAY_LAYOUT_MARGIN - 0.1,
      `${s.id} top=${s.top} clipped`,
    );
    assert.ok(
      s.left + s.width <= viewport.width - OVERLAY_LAYOUT_MARGIN + 0.1,
      `${s.id} right clipped`,
    );
    assert.ok(
      s.top + s.height <= viewport.height - OVERLAY_LAYOUT_MARGIN + 0.1,
      `${s.id} bottom clipped`,
    );
  }

  for (let i = 0; i < solved.length; i++) {
    for (let j = i + 1; j < solved.length; j++) {
      const area = rectIntersectionArea(solved[i], solved[j]);
      assert.equal(
        area,
        0,
        `expected 0 overlap between ${solved[i].id} and ${solved[j].id}, got area=${area}`,
      );
    }
  }
});

test("solveOverlayLayout avoids weighted cursor (10) and HUD (8) protected rects", () => {
  const viewport = { width: 1280, height: 800 };
  const protectedRects: ProtectedRect[] = [
    { left: 480, top: 380, width: 64, height: 64, weight: 10, kind: "cursor" },
    { left: 440, top: 0, width: 400, height: 70, weight: 8, kind: "hud" },
  ];
  const items: OverlayLayoutItem[] = [
    {
      id: "near-cursor",
      anchorX: 512,
      anchorY: 412,
      width: 220,
      height: 140,
      preferredLeft: 480,
      preferredTop: 380,
    },
    {
      id: "near-hud",
      anchorX: 640,
      anchorY: 20,
      width: 240,
      height: 130,
      preferredLeft: 520,
      preferredTop: 10,
    },
  ];

  const solved = solveOverlayLayout(items, protectedRects, viewport);
  const nearCursor = solved.find((s) => s.id === "near-cursor");
  const nearHud = solved.find((s) => s.id === "near-hud");
  assert.ok(nearCursor, "near-cursor item should be solved");
  assert.ok(nearHud, "near-hud item should be solved");

  assert.equal(
    rectIntersectionArea(nearCursor, protectedRects[0]),
    0,
    "card must not occlude active cursor",
  );
  assert.equal(
    rectIntersectionArea(nearHud, protectedRects[1]),
    0,
    "card must not occlude HUD bar",
  );
});

test("solveOverlayLayout enforces 24px anti-jitter hysteresis", () => {
  const viewport = { width: 1280, height: 800 };
  const prev = new Map<string, { left: number; top: number }>([
    ["c1", { left: 300, top: 260 }],
  ]);

  // Jitter anchor by 14px (<= 24px) -> must hold exact previous position.
  const solvedSmall = solveOverlayLayout(
    [
      {
        id: "c1",
        anchorX: 310,
        anchorY: 270,
        width: 220,
        height: 140,
        preferredLeft: 310,
        preferredTop: 270,
      },
    ],
    [],
    viewport,
    prev,
  );
  assert.equal(solvedSmall[0].left, 300);
  assert.equal(solvedSmall[0].top, 260);

  // Move anchor by 180px (> 24px) -> should follow the new anchor.
  const solvedFar = solveOverlayLayout(
    [
      {
        id: "c1",
        anchorX: 480,
        anchorY: 260,
        width: 220,
        height: 140,
        preferredLeft: 480,
        preferredTop: 260,
      },
    ],
    [],
    viewport,
    prev,
  );
  assert.ok(
    Math.abs(solvedFar[0].left - 480) < 1,
    `expected card to move to 480, got ${solvedFar[0].left}`,
  );
});

test("solveOverlayLayout sets relocated=true and valid perimeter leader line when displaced >16px", () => {
  const viewport = { width: 1280, height: 800 };
  const protectedRects: ProtectedRect[] = [
    {
      left: 560,
      top: 360,
      width: 160,
      height: 120,
      weight: 10,
      kind: "cursor",
    },
  ];
  const solved = solveOverlayLayout(
    [
      {
        id: "c-reloc",
        anchorX: 600,
        anchorY: 400,
        width: 240,
        height: 140,
        preferredLeft: 560,
        preferredTop: 360,
      },
    ],
    protectedRects,
    viewport,
  );
  const s = solved[0];
  assert.equal(
    s.relocated,
    true,
    "card pushed away from cursor must set relocated=true",
  );
  assert.deepEqual(s.leaderTo, { x: 600, y: 400 });
  // leaderFrom must lie on the solved card bounding perimeter.
  const onXEdge =
    Math.abs(s.leaderFrom.x - s.left) < 0.2 ||
    Math.abs(s.leaderFrom.x - (s.left + s.width)) < 0.2;
  const onYEdge =
    Math.abs(s.leaderFrom.y - s.top) < 0.2 ||
    Math.abs(s.leaderFrom.y - (s.top + s.height)) < 0.2;
  assert.ok(
    onXEdge || onYEdge,
    `leaderFrom (${s.leaderFrom.x},${s.leaderFrom.y}) must lie on card edge`,
  );
});
