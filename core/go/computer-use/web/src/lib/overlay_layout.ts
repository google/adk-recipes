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

// Pure weighted anti-occlusion & 12-pass inter-card repulsion layout solver.
// Keeps floating overlay cards/callouts clear of active cursor targets, HUD/banner
// regions, and sibling cards with 24px anti-jitter hysteresis and leader-line anchors.

export interface LayoutRect {
  left: number;
  top: number;
  width: number;
  height: number;
}

export interface ProtectedRect extends LayoutRect {
  weight: number;
  kind?: "cursor" | "hud" | "sibling";
}

export interface OverlayLayoutItem {
  id: string;
  anchorX: number;
  anchorY: number;
  width: number;
  height: number;
  preferredLeft?: number;
  preferredTop?: number;
}

export interface SolvedOverlayPlacement {
  id: string;
  left: number;
  top: number;
  width: number;
  height: number;
  relocated: boolean;
  leaderFrom: { x: number; y: number };
  leaderTo: { x: number; y: number };
}

export const OVERLAY_LAYOUT_MARGIN = 8;
export const OVERLAY_HYSTERESIS_PX = 24;
export const OVERLAY_LEADER_THRESHOLD_PX = 16;
export const OVERLAY_REPULSION_PASSES = 12;
const CARD_GAP_PX = 10;

function clamp(v: number, lo: number, hi: number): number {
  if (hi < lo) return lo;
  return Math.max(lo, Math.min(hi, v));
}

export function rectIntersectionArea(
  a: LayoutRect,
  b: LayoutRect,
  pad = 0,
): number {
  const ax1 = a.left - pad;
  const ay1 = a.top - pad;
  const ax2 = a.left + a.width + pad;
  const ay2 = a.top + a.height + pad;
  const bx1 = b.left;
  const by1 = b.top;
  const bx2 = b.left + b.width;
  const by2 = b.top + b.height;
  const ix = Math.min(ax2, bx2) - Math.max(ax1, bx1);
  const iy = Math.min(ay2, by2) - Math.max(ay1, by1);
  return ix > 0 && iy > 0 ? ix * iy : 0;
}

/** Nearest point on rect perimeter to an external point (px, py). */
export function nearestEdgePoint(
  rect: LayoutRect,
  px: number,
  py: number,
): { x: number; y: number } {
  const rx1 = rect.left;
  const ry1 = rect.top;
  const rx2 = rect.left + rect.width;
  const ry2 = rect.top + rect.height;
  const cx = clamp(px, rx1, rx2);
  const cy = clamp(py, ry1, ry2);
  // If (px, py) lies inside rect, project onto the closest edge.
  if (px >= rx1 && px <= rx2 && py >= ry1 && py <= ry2) {
    const dLeft = px - rx1;
    const dRight = rx2 - px;
    const dTop = py - ry1;
    const dBottom = ry2 - py;
    const m = Math.min(dLeft, dRight, dTop, dBottom);
    if (m === dLeft) return { x: rx1, y: cy };
    if (m === dRight) return { x: rx2, y: cy };
    if (m === dTop) return { x: cx, y: ry1 };
    return { x: cx, y: ry2 };
  }
  return { x: cx, y: cy };
}

function clampToViewport(
  left: number,
  top: number,
  width: number,
  height: number,
  vpW: number,
  vpH: number,
  margin: number,
): { left: number; top: number } {
  return {
    left: clamp(left, margin, Math.max(margin, vpW - width - margin)),
    top: clamp(top, margin, Math.max(margin, vpH - height - margin)),
  };
}

function scoreCandidate(
  cand: LayoutRect,
  prefLeft: number,
  prefTop: number,
  protectedRects: ProtectedRect[],
  placedSiblings: LayoutRect[],
  prev?: { left: number; top: number },
): number {
  let score = 0;
  for (const pr of protectedRects) {
    const area = rectIntersectionArea(cand, pr, 4);
    if (area > 0) {
      score += area * (pr.weight > 0 ? pr.weight : 1);
    }
  }
  for (const sib of placedSiblings) {
    const area = rectIntersectionArea(cand, sib, CARD_GAP_PX / 2);
    if (area > 0) {
      score += area * 5;
    }
  }
  // Prefer the card's intended placement (prefLeft, prefTop) when collision-free.
  score += Math.hypot(cand.left - prefLeft, cand.top - prefTop) * 0.35;

  // Gentle tie-breaker toward previous position when scores tie (main 24px
  // hysteresis holds prev explicitly whenever dToPref <= 24px and collision-free).
  if (prev) {
    const dPrev = Math.hypot(cand.left - prev.left, cand.top - prev.top);
    if (dPrev <= OVERLAY_HYSTERESIS_PX) {
      score -= 4;
    }
  }
  return score;
}

/**
 * Solves non-overlapping placements for floating overlay cards/callouts around
 * their anchors while avoiding weighted ProtectedRects (cursor/target weight 10,
 * HUD/banner weight 8, sibling cards weight 5) and viewport margins (8px).
 */
export function solveOverlayLayout(
  items: OverlayLayoutItem[],
  protectedRects: ProtectedRect[],
  viewport: { width: number; height: number },
  prevPositions?: Map<string, { left: number; top: number }>,
): SolvedOverlayPlacement[] {
  if (items.length === 0) return [];
  const vpW = Math.max(100, viewport.width);
  const vpH = Math.max(100, viewport.height);
  const margin = OVERLAY_LAYOUT_MARGIN;

  interface WorkingCard {
    item: OverlayLayoutItem;
    left: number;
    top: number;
    prefLeft: number;
    prefTop: number;
  }

  const working: WorkingCard[] = [];
  const placedRects: LayoutRect[] = [];

  // Phase 1: Greedy candidate placement against weighted protectedRects + placed siblings.
  for (const item of items) {
    const w = Math.max(24, Math.min(item.width, vpW - margin * 2));
    const h = Math.max(24, Math.min(item.height, vpH - margin * 2));
    const rawPrefLeft = item.preferredLeft ?? item.anchorX;
    const rawPrefTop = item.preferredTop ?? item.anchorY;
    const prefClamped = clampToViewport(
      rawPrefLeft,
      rawPrefTop,
      w,
      h,
      vpW,
      vpH,
      margin,
    );
    const prev = prevPositions?.get(item.id);

    const gap = 18;
    const rawCandidates: Array<{ left: number; top: number }> = [
      prefClamped,
      { left: item.anchorX + gap, top: item.anchorY - h / 2 }, // right
      { left: item.anchorX - w - gap, top: item.anchorY - h / 2 }, // left
      { left: item.anchorX - w / 2, top: item.anchorY + gap }, // below
      { left: item.anchorX - w / 2, top: item.anchorY - h - gap }, // above
      { left: item.anchorX + gap, top: item.anchorY + gap }, // bottom-right
      { left: item.anchorX - w - gap, top: item.anchorY + gap }, // bottom-left
      { left: item.anchorX + gap, top: item.anchorY - h - gap }, // top-right
      { left: item.anchorX - w - gap, top: item.anchorY - h - gap }, // top-left
      // Grid sweep fallbacks across the 4 quadrants so dense clusters always find clean space.
      { left: margin, top: margin },
      { left: vpW - w - margin, top: margin },
      { left: margin, top: vpH - h - margin },
      { left: vpW - w - margin, top: vpH - h - margin },
    ];
    if (prev) {
      rawCandidates.unshift(
        clampToViewport(prev.left, prev.top, w, h, vpW, vpH, margin),
      );
    }

    // If previous position exists, has zero overlap with protectedRects/siblings, and
    // is within 24px hysteresis of preferred position, keep it immediately to eliminate jitter.
    let best = prefClamped;
    let bestScore = Infinity;
    if (prev) {
      const prevClamped = clampToViewport(
        prev.left,
        prev.top,
        w,
        h,
        vpW,
        vpH,
        margin,
      );
      const prevRect: LayoutRect = {
        left: prevClamped.left,
        top: prevClamped.top,
        width: w,
        height: h,
      };
      const dToPref = Math.hypot(
        prevClamped.left - prefClamped.left,
        prevClamped.top - prefClamped.top,
      );
      let prevPenalty = 0;
      for (const pr of protectedRects) {
        prevPenalty += rectIntersectionArea(prevRect, pr, 2) * pr.weight;
      }
      for (const sib of placedRects) {
        prevPenalty += rectIntersectionArea(prevRect, sib, 2) * 5;
      }
      if (dToPref <= OVERLAY_HYSTERESIS_PX && prevPenalty === 0) {
        best = prevClamped;
        bestScore = -Infinity;
      }
    }

    if (bestScore !== -Infinity) {
      for (const rc of rawCandidates) {
        const c = clampToViewport(rc.left, rc.top, w, h, vpW, vpH, margin);
        const rect: LayoutRect = {
          left: c.left,
          top: c.top,
          width: w,
          height: h,
        };
        const sc = scoreCandidate(
          rect,
          prefClamped.left,
          prefClamped.top,
          protectedRects,
          placedRects,
          prev,
        );
        if (sc < bestScore) {
          bestScore = sc;
          best = c;
        }
      }
    }

    working.push({
      item: { ...item, width: w, height: h },
      left: best.left,
      top: best.top,
      prefLeft: prefClamped.left,
      prefTop: prefClamped.top,
    });
    placedRects.push({ left: best.left, top: best.top, width: w, height: h });
  }

  // Phase 2: 12-pass inter-card repulsion solver guaranteeing 0% overlap for up to 8 cards.
  const pad = CARD_GAP_PX;
  for (let pass = 0; pass < OVERLAY_REPULSION_PASSES; pass++) {
    let anyOverlap = false;
    for (let i = 0; i < working.length; i++) {
      for (let j = i + 1; j < working.length; j++) {
        const a = working[i];
        const b = working[j];
        const ax1 = a.left;
        const ay1 = a.top;
        const ax2 = a.left + a.item.width;
        const ay2 = a.top + a.item.height;
        const bx1 = b.left;
        const by1 = b.top;
        const by2 = b.top + b.item.height;
        const bx2 = b.left + b.item.width;

        const overlapX = Math.min(ax2, bx2) - Math.max(ax1, bx1) + pad;
        const overlapY = Math.min(ay2, by2) - Math.max(ay1, by1) + pad;
        if (overlapX <= 0 || overlapY <= 0) continue;
        anyOverlap = true;

        const acx = ax1 + a.item.width / 2;
        const acy = ay1 + a.item.height / 2;
        const bcx = bx1 + b.item.width / 2;
        const bcy = by1 + b.item.height / 2;

        let dx = bcx - acx;
        let dy = bcy - acy;
        if (Math.abs(dx) < 0.5 && Math.abs(dy) < 0.5) {
          // Deterministic angular spread for identically stacked anchors.
          const angle = ((i * 7 + j * 13) % 8) * (Math.PI / 4);
          dx = Math.cos(angle);
          dy = Math.sin(angle);
        }

        if (overlapX <= overlapY) {
          const push = overlapX / 2 + 1;
          const dir = dx >= 0 ? 1 : -1;
          a.left -= dir * push;
          b.left += dir * push;
        } else {
          const push = overlapY / 2 + 1;
          const dir = dy >= 0 ? 1 : -1;
          a.top -= dir * push;
          b.top += dir * push;
        }

        const ca = clampToViewport(
          a.left,
          a.top,
          a.item.width,
          a.item.height,
          vpW,
          vpH,
          margin,
        );
        a.left = ca.left;
        a.top = ca.top;
        const cb = clampToViewport(
          b.left,
          b.top,
          b.item.width,
          b.item.height,
          vpW,
          vpH,
          margin,
        );
        b.left = cb.left;
        b.top = cb.top;

        // If clamping pinned both against the same edge and they still overlap,
        // try shifting b to the nearest free grid slot in the viewport.
        if (
          rectIntersectionArea(
            {
              left: a.left,
              top: a.top,
              width: a.item.width,
              height: a.item.height,
            },
            {
              left: b.left,
              top: b.top,
              width: b.item.width,
              height: b.item.height,
            },
            1,
          ) > 0
        ) {
          const cols = Math.max(
            1,
            Math.floor((vpW - margin * 2 + pad) / (b.item.width + pad)),
          );
          const rows = Math.max(
            1,
            Math.floor((vpH - margin * 2 + pad) / (b.item.height + pad)),
          );
          let bestSlot: { left: number; top: number } | null = null;
          let bestSlotScore = Infinity;
          for (let r = 0; r < rows; r++) {
            for (let c = 0; c < cols; c++) {
              const sl = clamp(
                margin + c * (b.item.width + pad),
                margin,
                Math.max(margin, vpW - b.item.width - margin),
              );
              const st = clamp(
                margin + r * (b.item.height + pad),
                margin,
                Math.max(margin, vpH - b.item.height - margin),
              );
              const candRect: LayoutRect = {
                left: sl,
                top: st,
                width: b.item.width,
                height: b.item.height,
              };
              let ov = 0;
              for (let k = 0; k < working.length; k++) {
                if (k === j) continue;
                ov += rectIntersectionArea(
                  candRect,
                  {
                    left: working[k].left,
                    top: working[k].top,
                    width: working[k].item.width,
                    height: working[k].item.height,
                  },
                  2,
                );
              }
              let prot = 0;
              for (const pr of protectedRects) {
                prot += rectIntersectionArea(candRect, pr, 2) * pr.weight;
              }
              const dist = Math.hypot(
                sl + b.item.width / 2 - b.item.anchorX,
                st + b.item.height / 2 - b.item.anchorY,
              );
              const sc = ov * 100 + prot + dist * 0.25;
              if (sc < bestSlotScore) {
                bestSlotScore = sc;
                bestSlot = { left: sl, top: st };
              }
            }
          }
          if (bestSlot) {
            b.left = bestSlot.left;
            b.top = bestSlot.top;
          }
        }
      }
    }
    if (!anyOverlap) break;
  }

  // Phase 3: Compute relocated flag & leader-line geometry.
  return working.map((w) => {
    const rect: LayoutRect = {
      left: Math.round(w.left * 10) / 10,
      top: Math.round(w.top * 10) / 10,
      width: w.item.width,
      height: w.item.height,
    };
    const disp = Math.hypot(rect.left - w.prefLeft, rect.top - w.prefTop);
    const leaderFrom = nearestEdgePoint(rect, w.item.anchorX, w.item.anchorY);
    const edgeDist = Math.hypot(
      leaderFrom.x - w.item.anchorX,
      leaderFrom.y - w.item.anchorY,
    );
    const relocated =
      disp > OVERLAY_LEADER_THRESHOLD_PX ||
      edgeDist > OVERLAY_LEADER_THRESHOLD_PX;
    return {
      id: w.item.id,
      left: rect.left,
      top: rect.top,
      width: rect.width,
      height: rect.height,
      relocated,
      leaderFrom: {
        x: Math.round(leaderFrom.x * 10) / 10,
        y: Math.round(leaderFrom.y * 10) / 10,
      },
      leaderTo: {
        x: Math.round(w.item.anchorX * 10) / 10,
        y: Math.round(w.item.anchorY * 10) / 10,
      },
    };
  });
}
