<!--
  Copyright 2026 Google LLC

  Licensed under the Apache License, Version 2.0 (the "License");
  you may not use this file except in compliance with the License.
  You may obtain a copy of the License at

      http://www.apache.org/licenses/LICENSE-2.0

  Unless required by applicable law or agreed to in writing, software
  distributed under the License is distributed on an "AS IS" BASIS,
  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
  See the License for the specific language governing permissions and
  limitations under the License.
-->

<script lang="ts">
  // Full-screen transparent overlay canvas (`computer-use.html#/overlay`, and the
  // embedded Stage preview). Scales normalized 0..1000 coordinates to stage
  // pixels with hand-drawn SVG annotations, typed JSON cards, the ghost cursor,
  // and per-item hover-X click-through hitRects.
  import Check from '@lucide/svelte/icons/check'
  import X from '@lucide/svelte/icons/x'
  import { tick } from 'svelte'
  import GhostCursor from './GhostCursor.svelte'
  import ComputerUseCard from './ComputerUseCard.svelte'
  import { collectHitRects, collectHoverRects, computerUse, postBridgeMessage } from './client.svelte'
  import {
    solveOverlayLayout,
    type OverlayLayoutItem,
    type ProtectedRect,
    type SolvedOverlayPlacement,
  } from './overlay_layout'
  import {
    buildShapeGeometry,
    clampRotation,
    getTextFieldSpec,
    resolveFontSizeToken,
    resolveStickerName,
    resolveTextFieldVariant,
    roundedRectPath,
    sanitizeCssColor,
    shapeFillStyle,
    STICKER_CATALOG,
    STICKER_DEFAULT_SIZE,
  } from './overlay_primitives'
  import type { Annotation, OverlayCard } from './protocol'
  import {
    computeAnnotationLabelLayout,
    dismissOverlayLocally,
    OVERLAY_EDGE_MARGIN,
    sanitizeSvgDataUri,
  } from './state'
  import { ensureContrastingForeground } from './text_format'

  let {
    standalone = false,
    embedded = false,
  }: {
    standalone?: boolean
    embedded?: boolean
  } = $props()

  const uid = $props.id()
  const DEFAULT_INK = '#3b82f6'
  const FADE_MS = 350
  const STOCK_BG = new Set(['rgba(15, 23, 42, 0.88)', 'rgba(15, 23, 42, 0.92)', 'rgba(15, 23, 42, 0.94)'])

  let rootEl = $state<HTMLElement>()
  let stageW = $state(typeof window !== 'undefined' ? window.innerWidth : 1000)
  let stageH = $state(typeof window !== 'undefined' ? window.innerHeight : 625)
  let nowMs = $state(Date.now())

  const overlays = $derived(computerUse.state.overlays)
  const isGuideMode = $derived(Boolean(computerUse.state.settings.dry_run))
  const hoveredSet = $derived(new Set(computerUse.hoveredOverlayIds))

  function sx(n: number): number {
    return (n / 1000) * stageW
  }
  function sy(n: number): number {
    return (n / 1000) * stageH
  }

  function f(n: number): string {
    return n.toFixed(1)
  }

  /** Consistently treat (x, y) as center for circle annotations whether w/h are 0 or explicit. */
  function circleMetrics(a: Annotation): {
    cx: number
    cy: number
    rx: number
    ry: number
    w: number
    h: number
  } {
    const w = Math.max(28, a.w && a.w > 0 ? sx(a.w) : 96)
    const h = Math.max(28, a.h && a.h > 0 ? sy(a.h) : 56)
    return {
      cx: sx(a.x),
      cy: sy(a.y),
      rx: w / 2,
      ry: h / 2,
      w,
      h,
    }
  }

  /**
   * Hand-drawn ellipse: wobbled control points and an overlapping close, like a
   * pen loop. `pass` 1 is a lighter second loop drawn slightly wider and rotated.
   */
  function organicCirclePath(a: Annotation, pass = 0): string {
    const m = circleMetrics(a)
    const cx = m.cx
    const cy = m.cy
    const rx = m.rx * (pass ? 1.045 : 1)
    const ry = m.ry * (pass ? 0.95 : 1)
    const k = 0.5522847498
    const ox = rx * k
    const oy = ry * k
    const j = pass ? -1 : 1
    return [
      `M ${f(cx - rx * 0.96)} ${f(cy - ry * 0.14 * j)}`,
      `C ${f(cx - rx * 1.03)} ${f(cy - oy * 1.06)}, ${f(cx - ox * 0.95)} ${f(cy - ry * (1.04 - 0.03 * pass))}, ${f(cx + rx * 0.04)} ${f(cy - ry * 0.99)}`,
      `C ${f(cx + ox * 1.04)} ${f(cy - ry * 0.96)}, ${f(cx + rx * 1.05)} ${f(cy - oy * 0.94)}, ${f(cx + rx * 0.99)} ${f(cy + ry * 0.05 * j)}`,
      `C ${f(cx + rx * 0.96)} ${f(cy + oy * 1.05)}, ${f(cx + ox * 0.95)} ${f(cy + ry * 1.04)}, ${f(cx - rx * 0.05)} ${f(cy + ry * 0.98)}`,
      `C ${f(cx - ox * 1.05)} ${f(cy + ry * 0.95)}, ${f(cx - rx * 1.02)} ${f(cy + oy * 0.94)}, ${f(cx - rx * (pass ? 0.8 : 0.88))} ${f(cy - ry * (pass ? 0.4 : 0.28))}`,
    ].join(' ')
  }

  /** Shared pixel rect for box/highlight SVG stroke and DOM anchor bounds. */
  function boxMetrics(a: Annotation): { x: number; y: number; w: number; h: number } {
    return {
      x: sx(a.x),
      y: sy(a.y),
      w: Math.max(24, sx(a.w && a.w > 0 ? a.w : 100)),
      h: Math.max(24, sy(a.h && a.h > 0 ? a.h : 50)),
    }
  }

  /** Quadratic Bezier arrow with a notched, architectural arrowhead. */
  function arrowGeometry(a: Annotation): {
    curve: string
    head: string
    midX: number
    midY: number
    minX: number
    minY: number
  } {
    const x1 = sx(a.x)
    const y1 = sy(a.y)
    const x2 = sx(a.x2 ?? Math.min(1000, a.x + 120))
    const y2 = sy(a.y2 ?? Math.min(1000, a.y + 60))
    const dx = x2 - x1
    const dy = y2 - y1
    const len = Math.hypot(dx, dy) || 1
    // Gentle perpendicular bow for a natural curved pointer feel.
    const bend = Math.min(48, len * 0.2)
    const cx = (x1 + x2) / 2 - (dy / len) * bend
    const cy = (y1 + y2) / 2 + (dx / len) * bend

    // Tangent at t=1 points from control point (cx, cy) to (x2, y2).
    const tx = x2 - cx
    const ty = y2 - cy
    const tlen = Math.hypot(tx, ty) || 1
    const ux = tx / tlen
    const uy = ty / tlen
    const headLen = 15
    const headW = 7
    const bx = x2 - ux * headLen
    const by = y2 - uy * headLen
    const nx = x2 - ux * headLen * 0.62
    const ny = y2 - uy * headLen * 0.62
    const px = -uy * headW
    const py = ux * headW
    // Stop the shaft inside the head so the tip stays sharp.
    const ex = x2 - ux * headLen * 0.55
    const ey = y2 - uy * headLen * 0.55

    return {
      curve: `M ${f(x1)} ${f(y1)} Q ${f(cx)} ${f(cy)} ${f(ex)} ${f(ey)}`,
      head: `M ${f(x2)} ${f(y2)} L ${f(bx + px)} ${f(by + py)} L ${f(nx)} ${f(ny)} L ${f(bx - px)} ${f(by - py)} Z`,
      midX: 0.25 * x1 + 0.5 * cx + 0.25 * x2,
      midY: 0.25 * y1 + 0.5 * cy + 0.25 * y2,
      minX: Math.min(x1, x2),
      minY: Math.min(y1, y2),
    }
  }

  function freehandPath(a: Annotation): string {
    const pts = a.points ?? []
    if (!pts.length) return ''
    if (pts.length === 1) return `M ${f(sx(pts[0][0]))} ${f(sy(pts[0][1]))}`
    // Midpoint quadratic smoothing turns raw points into a pen line.
    const P = pts.map((p) => [sx(p[0]), sy(p[1])] as const)
    const parts = [`M ${f(P[0][0])} ${f(P[0][1])}`]
    for (let i = 1; i < P.length - 1; i++) {
      const mx = (P[i][0] + P[i + 1][0]) / 2
      const my = (P[i][1] + P[i + 1][1]) / 2
      parts.push(`Q ${f(P[i][0])} ${f(P[i][1])} ${f(mx)} ${f(my)}`)
    }
    const last = P[P.length - 1]
    parts.push(`L ${f(last[0])} ${f(last[1])}`)
    return parts.join(' ')
  }

  /** Curved drag trajectory with start dot, optional waypoints, and arrowhead. */
  function dragPathGeometry(a: Annotation): {
    startX: number
    startY: number
    curve: string
    head: string
  } {
    const pts = a.points ?? []
    if (pts.length >= 2) {
      const P = pts.map((p) => [sx(p[0]), sy(p[1])] as const)
      const parts = [`M ${f(P[0][0])} ${f(P[0][1])}`]
      for (let i = 1; i < P.length - 1; i++) {
        const mx = (P[i][0] + P[i + 1][0]) / 2
        const my = (P[i][1] + P[i + 1][1]) / 2
        parts.push(`Q ${f(P[i][0])} ${f(P[i][1])} ${f(mx)} ${f(my)}`)
      }
      const prev = P[P.length - 2]
      const end = P[P.length - 1]
      const tx = end[0] - prev[0]
      const ty = end[1] - prev[1]
      const tlen = Math.hypot(tx, ty) || 1
      const ux = tx / tlen
      const uy = ty / tlen
      const headLen = 14
      const headW = 6.5
      const bx = end[0] - ux * headLen
      const by = end[1] - uy * headLen
      const nx = end[0] - ux * headLen * 0.62
      const ny = end[1] - uy * headLen * 0.62
      const px = -uy * headW
      const py = ux * headW
      parts.push(`L ${f(end[0] - ux * headLen * 0.55)} ${f(end[1] - uy * headLen * 0.55)}`)
      return {
        startX: P[0][0],
        startY: P[0][1],
        curve: parts.join(' '),
        head: `M ${f(end[0])} ${f(end[1])} L ${f(bx + px)} ${f(by + py)} L ${f(nx)} ${f(ny)} L ${f(bx - px)} ${f(by - py)} Z`,
      }
    }
    const g = arrowGeometry(a)
    return { startX: sx(a.x), startY: sy(a.y), curve: g.curve, head: g.head }
  }

  /** Step badge number: explicit step_number, leading number parsed from label, or 1. */
  function stepBadgeNumber(a: Annotation): number {
    if (typeof a.step_number === 'number' && Number.isFinite(a.step_number) && a.step_number > 0) {
      return Math.round(a.step_number)
    }
    const m = /^\s*#?(\d+)[\s).:-]*/.exec(a.label ?? '')
    if (m) {
      const parsed = Number.parseInt(m[1], 10)
      if (parsed > 0) return parsed
    }
    return 1
  }

  /** Strip a redundant leading step prefix when displayed beside a numbered step badge. */
  function stepCleanLabel(a: Annotation): string {
    const raw = (a.label ?? '').trim()
    if (!raw) return ''
    return raw.replace(/^#?\d+[\s).:-]+/, '').trim() || raw
  }

  /** Spotlight cutout rect clamped inside the stage. */
  function spotlightRect(a: Annotation): { x: number; y: number; w: number; h: number } {
    const w = Math.max(32, sx(a.w && a.w > 0 ? a.w : 180))
    const h = Math.max(32, sy(a.h && a.h > 0 ? a.h : 90))
    const x = Math.max(0, Math.min(Math.max(0, stageW - w), sx(a.x)))
    const y = Math.max(0, Math.min(Math.max(0, stageH - h), sy(a.y)))
    return { x, y, w, h }
  }

  /** Stable previous solved positions for 24px anti-jitter hysteresis (plain bookkeeping). */
  const prevCardPositions = new Map<string, { left: number; top: number }>()

  const solvedCards = $derived.by(() => {
    const cards = overlays.cards
    if (cards.length === 0) return new Map<string, SolvedOverlayPlacement>()

    const protectedRects: ProtectedRect[] = []
    const cur = overlays.cursor
    if (cur && cur.visible !== false) {
      const cx = sx(cur.x)
      const cy = sy(cur.y)
      protectedRects.push({
        left: cx - 28,
        top: cy - 28,
        width: 56,
        height: 56,
        weight: 10,
        kind: 'cursor',
      })
    }
    // Protect top-center HUD pill / banner band (weight 8).
    const hudW = Math.min(360, stageW * 0.45)
    protectedRects.push({
      left: (stageW - hudW) / 2,
      top: 0,
      width: hudW,
      height: 64,
      weight: 8,
      kind: 'hud',
    })
    for (const a of overlays.annotations) {
      if (a.kind === 'spotlight') continue
      const b = anchorBounds(a)
      protectedRects.push({
        left: b.x,
        top: b.y,
        width: Math.min(b.w, 160),
        height: Math.min(b.h, 80),
        weight: a.kind === 'pointer' ? 10 : 5,
        kind: a.kind === 'pointer' ? 'cursor' : 'sibling',
      })
    }

    const items: OverlayLayoutItem[] = cards.map((card) => {
      const w = Math.min(
        420,
        Math.max(200, Math.min(Math.max(200, stageW - OVERLAY_EDGE_MARGIN * 2), (card.w / 1000) * stageWidthOrDefault(stageW))),
      )
      const h = Math.min(420, stageH * 0.4, Math.max(120, (card.h / 1000) * stageH))
      const ax = sx(card.x)
      const ay = sy(card.y)
      return {
        id: card.id,
        anchorX: ax,
        anchorY: ay,
        width: w,
        height: h,
        preferredLeft: ax,
        preferredTop: ay,
      }
    })

    const solved = solveOverlayLayout(items, protectedRects, { width: stageW, height: stageH }, prevCardPositions)
    const map = new Map<string, SolvedOverlayPlacement>()
    for (const s of solved) {
      map.set(s.id, s)
    }
    return map
  })

  function stageWidthOrDefault(w: number): number {
    return w > 0 ? w : 1000
  }

  $effect(() => {
    const active = new Set<string>()
    for (const [id, s] of solvedCards) {
      active.add(id)
      prevCardPositions.set(id, { left: s.left, top: s.top })
    }
    for (const id of prevCardPositions.keys()) {
      if (!active.has(id)) prevCardPositions.delete(id)
    }
  })

  function anchorBounds(a: Annotation): { x: number; y: number; w: number; h: number } {
    if (a.kind === 'circle') {
      const m = circleMetrics(a)
      return {
        x: m.cx - m.rx,
        y: m.cy - m.ry,
        w: m.w,
        h: m.h,
      }
    }
    if (a.kind === 'spotlight') {
      return spotlightRect(a)
    }
    if (a.kind === 'arrow' || a.kind === 'drag_path') {
      const pts = a.points ?? []
      if (a.kind === 'drag_path' && pts.length >= 2) {
        const xs = pts.map((p) => sx(p[0]))
        const ys = pts.map((p) => sy(p[1]))
        const minX = Math.min(...xs)
        const minY = Math.min(...ys)
        return {
          x: minX,
          y: minY,
          w: Math.max(36, Math.max(...xs) - minX),
          h: Math.max(36, Math.max(...ys) - minY),
        }
      }
      const x1 = sx(a.x)
      const y1 = sy(a.y)
      const x2 = sx(a.x2 ?? Math.min(1000, a.x + 120))
      const y2 = sy(a.y2 ?? Math.min(1000, a.y + 60))
      return {
        x: Math.min(x1, x2),
        y: Math.min(y1, y2),
        w: Math.max(36, Math.abs(x2 - x1)),
        h: Math.max(36, Math.abs(y2 - y1)),
      }
    }
    if (a.kind === 'step') {
      return { x: sx(a.x) - 16, y: sy(a.y) - 16, w: 32, h: 32 }
    }
    if (a.kind === 'freehand' && a.points?.length) {
      const xs = a.points.map((p) => sx(p[0]))
      const ys = a.points.map((p) => sy(p[1]))
      const minX = Math.min(...xs)
      const minY = Math.min(...ys)
      return {
        x: minX,
        y: minY,
        w: Math.max(32, Math.max(...xs) - minX),
        h: Math.max(32, Math.max(...ys) - minY),
      }
    }
    if (a.kind === 'svg') {
      const rw = Math.max(48, sx(a.w || 180))
      const rh = Math.max(48, sy(a.h || a.w || 180))
      return { x: sx(a.x) - rw / 2, y: sy(a.y) - rh / 2, w: rw, h: rh }
    }
    if (a.kind === 'sticker') {
      const rw = Math.max(48, sx(a.w || STICKER_DEFAULT_SIZE))
      const rh = Math.max(48, sy(a.h || a.w || STICKER_DEFAULT_SIZE))
      return { x: sx(a.x) - rw / 2, y: sy(a.y) - rh / 2, w: rw, h: rh }
    }
    if (a.kind === 'shape') {
      return buildShapeGeometry(a, sx, sy).bounds
    }
    if (a.kind === 'textfield') {
      const spec = getTextFieldSpec(a.variant)
      const variant = spec.name
      if (spec.autoSize) {
        const w = a.w && a.w > 0 ? Math.min(320, Math.max(64, sx(a.w))) : 140
        const clampedX = Math.max(OVERLAY_EDGE_MARGIN, Math.min(Math.max(OVERLAY_EDGE_MARGIN, stageW - w - OVERLAY_EDGE_MARGIN), sx(a.x)))
        const clampedY = Math.max(OVERLAY_EDGE_MARGIN, Math.min(Math.max(OVERLAY_EDGE_MARGIN, stageH - 40 - OVERLAY_EDGE_MARGIN), sy(a.y)))
        return { x: clampedX, y: clampedY, w, h: 36 }
      }
      const w = Math.min(Math.max(150, stageW - OVERLAY_EDGE_MARGIN * 2), Math.min(460, Math.max(150, sx(a.w && a.w > 0 ? a.w : spec.w))))
      const body = textFieldBody(a)
      const charsPerLine = Math.max(18, Math.floor((w - 28) / 8))
      const rawLines = body ? body.split('\n') : []
      let estLines = 0
      for (const ln of rawLines) {
        estLines += Math.max(1, Math.ceil(ln.length / charsPerLine))
      }
      const lineH = a.font_size === 'xl' ? 28 : a.font_size === 'lg' ? 23 : a.font_size === 'sm' ? 17 : 20
      const headerH = a.title || variant === 'code' || variant === 'field' ? 28 : 0
      const estH = Math.min(Math.max(72, stageH - OVERLAY_EDGE_MARGIN * 2), Math.min(460, Math.max(64, 28 + headerH + Math.max(1, estLines) * lineH)))
      const h = a.h && a.h > 0 ? Math.max(48, Math.min(460, sy(a.h))) : estH
      const clampedX = Math.max(OVERLAY_EDGE_MARGIN, Math.min(Math.max(OVERLAY_EDGE_MARGIN, stageW - w - OVERLAY_EDGE_MARGIN), sx(a.x)))
      const clampedY = Math.max(OVERLAY_EDGE_MARGIN, Math.min(Math.max(OVERLAY_EDGE_MARGIN, stageH - h - OVERLAY_EDGE_MARGIN), sy(a.y)))
      return { x: clampedX, y: clampedY, w, h }
    }
    if (a.kind === 'pointer' || a.kind === 'note' || a.kind === 'callout') {
      return { x: sx(a.x), y: sy(a.y), w: 140, h: 40 }
    }
    return boxMetrics(a)
  }

  function safeInk(raw: string | undefined): string {
    return sanitizeCssColor(raw) || DEFAULT_INK
  }

  function textFieldColors(a: Annotation, color: string): { bg: string; fg: string } {
    const spec = getTextFieldSpec(a.variant)
    const rawBg = sanitizeCssColor(a.bg_color, true)
    const bg =
      rawBg && rawBg !== 'none' && !STOCK_BG.has(rawBg)
        ? rawBg
        : spec.renderBg === 'accent'
          ? color
          : spec.renderBg
    const fg = ensureContrastingForeground(bg, spec.name === 'sticky' ? '#1e293b' : '#f2f4f8')
    return { bg, fg }
  }

  function textFieldBody(a: Annotation): string {
    const t = (a.text ?? '').trim()
    if (t) return t
    return (a.label ?? '').trim()
  }

  /** Edge-clamped dismiss button offset inside `.ann-anchor` so X never clips viewport edges. */
  function clampedDismissOffset(bounds: { x: number; y: number }): { left: number; top: number } {
    const absX = Math.max(8, Math.min(Math.max(8, stageW - 28), bounds.x - 10))
    const absY = Math.max(8, Math.min(Math.max(8, stageH - 28), bounds.y - 10))
    return {
      left: absX - bounds.x,
      top: absY - bounds.y,
    }
  }

  /** Edge-clamped label alignment so annotation pills never clip off viewport edges. */
  function labelLayout(
    a: Annotation,
    bounds: { x: number; y: number; w: number; h: number },
  ) {
    return computeAnnotationLabelLayout(a, bounds, stageW, stageH)
  }

  function noteBg(raw: string | undefined): string {
    const v = sanitizeCssColor(raw, true)
    return !v || v === 'none' || STOCK_BG.has(v) ? 'rgba(13, 15, 21, 0.96)' : v
  }

  function noteFg(rawBg: string | undefined): string {
    return ensureContrastingForeground(noteBg(rawBg), '#f2f4f8')
  }

  function dismiss(id: string) {
    computerUse.dismissOverlay([id])
  }

  const annotationSeenAt = new Map<string, number>()
  const cardSeenAt = new Map<string, number>()

  function annotationExpiresAtMs(a: Annotation, now: number): number | null {
    if (typeof a.ttl_s !== 'number' || !Number.isFinite(a.ttl_s) || a.ttl_s <= 0) return null
    if (typeof a.created_at === 'number' && Number.isFinite(a.created_at) && a.created_at > 0) {
      return (a.created_at + a.ttl_s) * 1000
    }
    let seen = annotationSeenAt.get(a.id)
    if (seen === undefined) {
      seen = now
      annotationSeenAt.set(a.id, seen)
    }
    return seen + a.ttl_s * 1000
  }

  function cardExpiresAtMs(c: OverlayCard, now: number): number | null {
    if (c.pinned) return null
    if (typeof c.ttl_s !== 'number' || !Number.isFinite(c.ttl_s) || c.ttl_s <= 0) return null
    if (typeof c.updated_at === 'number' && Number.isFinite(c.updated_at) && c.updated_at > 0) {
      return (c.updated_at + c.ttl_s) * 1000
    }
    let seen = cardSeenAt.get(c.id)
    if (seen === undefined) {
      seen = now
      cardSeenAt.set(c.id, seen)
    }
    return seen + c.ttl_s * 1000
  }

  function isAnnotationFading(a: Annotation, now: number): boolean {
    const exp = annotationExpiresAtMs(a, now)
    return exp !== null && exp - now <= FADE_MS
  }

  function isCardFading(c: OverlayCard, now: number): boolean {
    const exp = cardExpiresAtMs(c, now)
    return exp !== null && exp - now <= FADE_MS
  }

  // Schedule local ttl_s fade-out and expiry for annotations and unpinned cards.
  $effect(() => {
    const anns = overlays.annotations
    const cards = overlays.cards
    const activeAnnIds = new Set(anns.map((a) => a.id))
    for (const id of annotationSeenAt.keys()) {
      if (!activeAnnIds.has(id)) annotationSeenAt.delete(id)
    }
    const activeCardIds = new Set(cards.map((c) => c.id))
    for (const id of cardSeenAt.keys()) {
      if (!activeCardIds.has(id)) cardSeenAt.delete(id)
    }

    const now = Math.max(nowMs, Date.now())
    let nextWakeMs = Infinity
    const consider = (exp: number | null) => {
      if (exp === null) return
      const fadeAt = exp - FADE_MS
      const wake = fadeAt > now ? fadeAt : exp
      if (wake < nextWakeMs) nextWakeMs = wake
    }
    for (const a of anns) consider(annotationExpiresAtMs(a, now))
    for (const c of cards) consider(cardExpiresAtMs(c, now))
    if (!Number.isFinite(nextWakeMs)) return

    const delay = Math.max(0, Math.ceil(nextWakeMs - now) + 15)
    const timer = setTimeout(() => {
      const t = Date.now()
      nowMs = t
      const expired: string[] = []
      for (const a of overlays.annotations) {
        const exp = annotationExpiresAtMs(a, t)
        if (exp !== null && exp <= t) expired.push(a.id)
      }
      for (const c of overlays.cards) {
        const exp = cardExpiresAtMs(c, t)
        if (exp !== null && exp <= t) expired.push(c.id)
      }
      if (expired.length > 0) {
        computerUse.state = dismissOverlayLocally(computerUse.state, expired)
      }
    }, delay)
    return () => clearTimeout(timer)
  })

  // Keep stage dimensions synced to the container. Layout size (clientWidth), not the
  // painted rect, so a CSS-scaled Stage preview keeps true proportions.
  $effect(() => {
    const el = rootEl
    if (!el) return
    const sync = () => {
      let w = el.clientWidth
      let h = el.clientHeight
      if (!(w > 0 && h > 0)) {
        const rect = el.getBoundingClientRect()
        w = rect.width
        h = rect.height
      }
      if (w > 0 && h > 0) {
        stageW = w
        stageH = h
      }
    }
    sync()
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(sync)
    ro.observe(el)
    return () => ro.disconnect()
  })

  // Standalone native WKWebView bridge: ready + 500ms heartbeat + hitRects + hoverRects.
  $effect(() => {
    if (!standalone) return
    postBridgeMessage('overlay', { ready: true, heartbeat: Date.now() })
    const push = () => {
      postBridgeMessage('overlay', {
        heartbeat: Date.now(),
        hitRects: collectHitRects(rootEl),
        hoverRects: collectHoverRects(rootEl),
      })
    }
    void tick().then(push)
    const timer = setInterval(push, 500)
    return () => clearInterval(timer)
  })

  // Re-report hitRects & hoverRects immediately whenever overlay items change.
  $effect(() => {
    void overlays.version
    void overlays.annotations.length
    void overlays.cards.length
    if (!standalone) return
    void tick().then(() => {
      postBridgeMessage('overlay', {
        heartbeat: Date.now(),
        hitRects: collectHitRects(rootEl),
        hoverRects: collectHoverRects(rootEl),
      })
    })
  })
</script>

<div
  class="adkcu-overlay"
  class:standalone
  class:embedded
  bind:this={rootEl}
  data-testid="adkcu-overlay"
>
  {#if isGuideMode}
    <div
      class="guide-mode-badge"
      data-testid="adkcu-guide-badge"
      role="status"
      aria-label="Guide mode active — zero OS clicks"
    >
      <span class="guide-dot" aria-hidden="true"></span>
      <span>GUIDE · 0-CLICK</span>
    </div>
  {/if}

  <!-- Vector annotation layer -->
  <svg
    class="annotation-svg"
    viewBox="0 0 {stageW} {stageH}"
    width={stageW}
    height={stageH}
    fill="none"
    aria-hidden="true"
  >
    <defs>
      <filter id="{uid}-halo" x="-30%" y="-30%" width="160%" height="160%">
        <feGaussianBlur stdDeviation="5" />
      </filter>
      <filter id="{uid}-lift" x="-20%" y="-20%" width="140%" height="140%">
        <feDropShadow dx="0" dy="1" stdDeviation="1.2" flood-color="#000000" flood-opacity="0.35" />
      </filter>
      {#each overlays.annotations as ann (ann.id)}
        {#if ann.kind === 'spotlight'}
          {@const sr = spotlightRect(ann)}
          <mask id="{uid}-spot-{ann.id}">
            <rect x="0" y="0" width={stageW} height={stageH} fill="#ffffff" />
            <rect x={sr.x} y={sr.y} width={sr.w} height={sr.h} rx="12" ry="12" fill="#000000" />
          </mask>
        {/if}
      {/each}
    </defs>

    <!-- Fullscreen spotlight veils render beneath other vector annotations -->
    {#each overlays.annotations as ann (ann.id)}
      {#if ann.kind === 'spotlight'}
        {@const color = safeInk(ann.color)}
        {@const sr = spotlightRect(ann)}
        {@const fading = isAnnotationFading(ann, nowMs)}
        <g class="ann-g spotlight-g" class:is-fading={fading} data-testid="adkcu-spotlight-{ann.id}">
          <rect
            x="0"
            y="0"
            width={stageW}
            height={stageH}
            fill="rgba(7, 10, 18, 0.48)"
            mask="url(#{uid}-spot-{ann.id})"
          />
          <rect
            class="draw-stroke"
            x={sr.x}
            y={sr.y}
            width={sr.w}
            height={sr.h}
            rx="12"
            ry="12"
            stroke={color}
            stroke-width="2.2"
            pathLength="100"
            filter="url(#{uid}-lift)"
          />
        </g>
      {/if}
    {/each}

    <!-- Anti-occlusion dashed leader lines for relocated cards -->
    {#each overlays.cards as card (card.id)}
      {@const solved = solvedCards.get(card.id)}
      {#if solved && solved.relocated}
        <g class="card-leader-g" data-testid="adkcu-leader-{card.id}">
          <line
            class="card-leader-line"
            x1={solved.leaderFrom.x}
            y1={solved.leaderFrom.y}
            x2={solved.leaderTo.x}
            y2={solved.leaderTo.y}
            stroke={card.accent_color || DEFAULT_INK}
            stroke-width="1.5"
            stroke-dasharray="4 4"
            stroke-opacity="0.72"
          />
          <circle
            cx={solved.leaderTo.x}
            cy={solved.leaderTo.y}
            r="3.5"
            fill={card.accent_color || DEFAULT_INK}
            fill-opacity="0.9"
          />
        </g>
      {/if}
    {/each}

    {#each overlays.annotations as ann (ann.id)}
      {@const color = safeInk(ann.color)}
      {@const fading = isAnnotationFading(ann, nowMs)}
      {#if ann.kind === 'circle'}
        <g class="ann-g" class:is-fading={fading}>
          <path class="halo" d={organicCirclePath(ann)} stroke={color} stroke-width="12" filter="url(#{uid}-halo)" />
          <path
            class="draw-stroke"
            d={organicCirclePath(ann)}
            stroke={color}
            stroke-width="3.2"
            stroke-linecap="round"
            stroke-linejoin="round"
            pathLength="100"
            filter="url(#{uid}-lift)"
          />
          <path
            class="draw-stroke second"
            d={organicCirclePath(ann, 1)}
            stroke={color}
            stroke-width="1.4"
            stroke-linecap="round"
            stroke-opacity="0.55"
            pathLength="100"
          />
        </g>
      {:else if ann.kind === 'box' || ann.kind === 'highlight'}
        {@const bm = boxMetrics(ann)}
        {@const d = roundedRectPath(bm.x, bm.y, bm.w, bm.h, 10)}
        <g class="ann-g" class:is-fading={fading}>
          <path class="halo" d={d} stroke={color} stroke-width="10" filter="url(#{uid}-halo)" />
          <path
            class="box-fill"
            d={d}
            fill={color}
            fill-opacity={ann.kind === 'highlight' ? '0.16' : '0.08'}
          />
          <path
            class="draw-stroke"
            d={d}
            stroke={color}
            stroke-width="2.4"
            stroke-linejoin="round"
            pathLength="100"
            filter="url(#{uid}-lift)"
          />
        </g>
      {:else if ann.kind === 'arrow'}
        {@const geom = arrowGeometry(ann)}
        <g class="ann-g" class:is-fading={fading}>
          <path class="halo" d={geom.curve} stroke={color} stroke-width="10" stroke-linecap="round" filter="url(#{uid}-halo)" />
          <path
            class="draw-stroke"
            d={geom.curve}
            stroke={color}
            stroke-width="3"
            stroke-linecap="round"
            pathLength="100"
            filter="url(#{uid}-lift)"
          />
          <path class="arrow-head" d={geom.head} fill={color} stroke={color} stroke-width="1.2" stroke-linejoin="round" filter="url(#{uid}-lift)" />
        </g>
      {:else if ann.kind === 'drag_path'}
        {@const dp = dragPathGeometry(ann)}
        <g class="ann-g" class:is-fading={fading} data-testid="adkcu-drag-path-{ann.id}">
          <path class="halo" d={dp.curve} stroke={color} stroke-width="10" stroke-linecap="round" filter="url(#{uid}-halo)" />
          <path
            class="drag-path-stroke"
            d={dp.curve}
            stroke={color}
            stroke-width="2.8"
            stroke-linecap="round"
            stroke-dasharray="7 5"
            filter="url(#{uid}-lift)"
          />
          <circle cx={dp.startX} cy={dp.startY} r="5.5" fill={color} stroke="#ffffff" stroke-width="2" filter="url(#{uid}-lift)" />
          <path class="arrow-head" d={dp.head} fill={color} stroke={color} stroke-width="1.2" stroke-linejoin="round" filter="url(#{uid}-lift)" />
        </g>
      {:else if ann.kind === 'step' && ann.x2 != null && ann.y2 != null}
        {@const sg = arrowGeometry(ann)}
        {@const stepColor = ann.checked ? '#10b981' : color}
        <g class="ann-g" class:is-fading={fading}>
          <path
            class="step-leader-stroke"
            d={sg.curve}
            stroke={stepColor}
            stroke-width="2"
            stroke-linecap="round"
            stroke-dasharray="4 4"
            stroke-opacity="0.85"
          />
          <path class="arrow-head" d={sg.head} fill={stepColor} stroke={stepColor} stroke-width="1" stroke-linejoin="round" />
        </g>
      {:else if ann.kind === 'freehand'}
        {@const d = freehandPath(ann)}
        <g class="ann-g" class:is-fading={fading}>
          <path class="halo" d={d} stroke={color} stroke-width="10" stroke-linecap="round" filter="url(#{uid}-halo)" />
          <path
            class="draw-stroke"
            d={d}
            stroke={color}
            stroke-width="3"
            stroke-linecap="round"
            stroke-linejoin="round"
            pathLength="100"
            filter="url(#{uid}-lift)"
          />
        </g>
      {:else if ann.kind === 'shape'}
        {@const sg = buildShapeGeometry(ann, sx, sy)}
        {@const fillStyle = shapeFillStyle(ann, color, sg.fillable)}
        {@const rot = clampRotation(ann.rotation)}
        <g
          class="ann-g shape-g"
          class:is-fading={fading}
          data-testid="adkcu-shape-{ann.id}"
          transform={rot !== 0 ? `rotate(${rot} ${f(sg.cx)} ${f(sg.cy)})` : undefined}
        >
          {#each sg.paths as d}
            <path class="halo" {d} stroke={color} stroke-width="10" stroke-linecap="round" stroke-linejoin="round" filter="url(#{uid}-halo)" />
            {#if sg.fillable && fillStyle.fill !== 'none'}
              <path class="shape-fill" {d} fill={fillStyle.fill} fill-opacity={fillStyle.fillOpacity} />
            {/if}
            <path
              class="draw-stroke"
              {d}
              stroke={color}
              stroke-width={sg.strokeWidth}
              stroke-linecap="round"
              stroke-linejoin="round"
              pathLength="100"
              filter="url(#{uid}-lift)"
            />
          {/each}
          {#each sg.arrowHeads as hd}
            <path class="arrow-head" d={hd} fill={color} stroke={color} stroke-width="1.2" stroke-linejoin="round" filter="url(#{uid}-lift)" />
          {/each}
        </g>
      {:else if ann.kind === 'textfield' && resolveTextFieldVariant(ann.variant) === 'speech' && ann.x2 != null && ann.y2 != null}
        {@const tb = anchorBounds(ann)}
        {@const tx = sx(ann.x2)}
        {@const ty = sy(ann.y2)}
        {@const ox = tb.x + Math.min(tb.w * 0.35, 56)}
        {@const oy = ty < tb.y ? tb.y : tb.y + tb.h}
        <g class="ann-g" class:is-fading={fading}>
          <line
            x1={ox}
            y1={oy}
            x2={tx}
            y2={ty}
            stroke={color}
            stroke-width="2.2"
            stroke-linecap="round"
            stroke-dasharray="4 3"
            filter="url(#{uid}-lift)"
          />
          <circle cx={tx} cy={ty} r="4" fill={color} stroke="#ffffff" stroke-width="1.5" />
        </g>
      {/if}
    {/each}
  </svg>

  <!-- Annotation chrome: labels and hover-X dismiss targets -->
  {#each overlays.annotations as ann (ann.id)}
    {@const bounds = anchorBounds(ann)}
    {@const dismissPos = clampedDismissOffset(bounds)}
    {@const lbl = labelLayout(ann, bounds)}
    {@const color = safeInk(ann.color)}
    <div
      class="ann-anchor kind-{ann.kind}"
      class:is-fading={isAnnotationFading(ann, nowMs)}
      class:is-hovered={hoveredSet.has(ann.id)}
      data-adkcu-hover-id={ann.id}
      data-testid="adkcu-ann-{ann.id}"
      style:left="{bounds.x}px"
      style:top="{bounds.y}px"
      style:width="{bounds.w}px"
      style:height="{bounds.h}px"
      style:--ann-color={color}
    >
      <button
        type="button"
        class="ann-dismiss"
        data-adkcu-hit="true"
        data-testid="adkcu-dismiss-{ann.id}"
        aria-label="Dismiss annotation"
        style:left="{dismissPos.left}px"
        style:top="{dismissPos.top}px"
        onclick={() => dismiss(ann.id)}
      >
        <X size={10} strokeWidth={2.8} />
      </button>

      {#if ann.kind === 'svg' && ann.svg}
        {@const svgUri = sanitizeSvgDataUri(ann.svg)}
        {#if svgUri}
          <img
            class="ann-svg-art"
            src={svgUri}
            alt={ann.label || 'Overlay drawing'}
            draggable="false"
          />
        {/if}
      {/if}

      {#if ann.kind === 'pointer'}
        <div class="pointer-beacon" aria-hidden="true">
          <span class="beacon-ring"></span>
          <span class="beacon-ring delay"></span>
          <svg class="beacon-arrow" viewBox="0 0 24 24" width="22" height="22" fill="none">
            <path
              d="M4.5 3.6L19.6 10.1C20.4 10.4 20.3 11.5 19.5 11.8L13.4 13.6L11.4 19.6C11.1 20.4 10 20.4 9.7 19.6L3.6 4.5C3.4 3.9 3.9 3.4 4.5 3.6Z"
              fill={color}
              stroke="#ffffff"
              stroke-width="1.6"
              stroke-linejoin="round"
            />
          </svg>
        </div>
        {#if ann.label}
          <span
            class="ann-pill pointer-label"
            class:align-right={lbl.alignRight}
            class:below={lbl.below}
            dir="auto"
            style:left={lbl.leftPx !== null ? `${lbl.leftPx}px` : 'auto'}
            style:right={lbl.rightPx !== null ? `${lbl.rightPx}px` : 'auto'}
            style:top={lbl.topPx !== null ? `${lbl.topPx}px` : 'auto'}
            style:bottom={lbl.bottomPx !== null ? `${lbl.bottomPx}px` : 'auto'}
            style:max-width="{lbl.maxWidthPx}px"
          >
            {ann.label}
          </span>
        {/if}
      {:else if ann.kind === 'note'}
        <div
          class="note-pill"
          class:align-right={lbl.alignRight}
          dir="auto"
          style:left={lbl.leftPx !== null ? `${lbl.leftPx}px` : 'auto'}
          style:right={lbl.rightPx !== null ? `${lbl.rightPx}px` : 'auto'}
          style:top={lbl.topPx !== null ? `${lbl.topPx}px` : '0px'}
          style:max-width="{lbl.maxWidthPx}px"
          style:background={noteBg(ann.bg_color)}
          style:color={noteFg(ann.bg_color)}
        >
          <span>{ann.label || 'Note'}</span>
        </div>
      {:else if ann.kind === 'step'}
        {@const stepColor = ann.checked ? '#10b981' : color}
        {@const stepLabel = stepCleanLabel(ann)}
        <div
          class="step-badge-wrap"
          class:is-checked={ann.checked}
          style:--step-color={stepColor}
          data-testid="adkcu-step-{ann.id}"
        >
          <span class="step-circle" aria-label="Step {stepBadgeNumber(ann)}">
            {#if ann.checked}
              <Check size={14} strokeWidth={3} />
            {:else}
              {stepBadgeNumber(ann)}
            {/if}
          </span>
          {#if stepLabel}
            <span class="step-pill" class:checked-text={ann.checked} dir="auto">
              {stepLabel}
            </span>
          {/if}
        </div>
      {:else if ann.kind === 'callout'}
        <div
          class="callout-pill"
          class:align-right={lbl.alignRight}
          class:below={lbl.below}
          dir="auto"
          style:left={lbl.leftPx !== null ? `${lbl.leftPx}px` : 'auto'}
          style:right={lbl.rightPx !== null ? `${lbl.rightPx}px` : 'auto'}
          style:top={lbl.topPx !== null ? `${lbl.topPx}px` : '0px'}
          style:max-width="{lbl.maxWidthPx}px"
        >
          <span>{ann.label || 'Review pause'}</span>
        </div>
      {:else if ann.kind === 'sticker'}
        {@const st = STICKER_CATALOG[resolveStickerName(ann.sticker)]}
        {@const rot = clampRotation(ann.rotation)}
        <div
          class="sticker-wrap"
          data-testid="adkcu-sticker-{ann.id}"
          data-sticker={st.name}
          style:--sticker-rot="{rot}deg"
        >
          <svg class="sticker-svg" viewBox="0 0 64 64" fill="none" role="img" aria-label={ann.label || st.name}>
            <!-- Die-cut white outer silhouette -->
            <g fill="#ffffff" stroke="#ffffff" stroke-width="7" stroke-linejoin="round" stroke-linecap="round">
              {#each st.backing as part}
                {#if part.tag === 'path'}
                  <path d={part.d} />
                {:else if part.tag === 'circle'}
                  <circle cx={part.cx} cy={part.cy} r={part.r} />
                {:else if part.tag === 'rect'}
                  <rect x={part.x} y={part.y} width={part.width} height={part.height} rx={part.rx ?? 0} />
                {:else if part.tag === 'line'}
                  <line x1={part.x1} y1={part.y1} x2={part.x2} y2={part.y2} />
                {/if}
              {/each}
            </g>
            <!-- Vivid vector sticker artwork -->
            <g>
              {#each st.parts as part}
                {#if part.tag === 'path'}
                  <path
                    d={part.d}
                    fill={part.fill ?? 'none'}
                    stroke={part.stroke ?? 'none'}
                    stroke-width={part.strokeWidth ?? 0}
                    stroke-linecap={part.strokeLinecap ?? 'butt'}
                    stroke-linejoin={part.strokeLinejoin ?? 'miter'}
                    opacity={part.opacity ?? 1}
                  />
                {:else if part.tag === 'circle'}
                  <circle
                    cx={part.cx}
                    cy={part.cy}
                    r={part.r}
                    fill={part.fill ?? 'none'}
                    stroke={part.stroke ?? 'none'}
                    stroke-width={part.strokeWidth ?? 0}
                    opacity={part.opacity ?? 1}
                  />
                {:else if part.tag === 'rect'}
                  <rect
                    x={part.x}
                    y={part.y}
                    width={part.width}
                    height={part.height}
                    rx={part.rx ?? 0}
                    fill={part.fill ?? 'none'}
                    stroke={part.stroke ?? 'none'}
                    stroke-width={part.strokeWidth ?? 0}
                  />
                {:else if part.tag === 'line'}
                  <line
                    x1={part.x1}
                    y1={part.y1}
                    x2={part.x2}
                    y2={part.y2}
                    stroke={part.stroke}
                    stroke-width={part.strokeWidth}
                    stroke-linecap={part.strokeLinecap ?? 'round'}
                  />
                {/if}
              {/each}
            </g>
          </svg>
        </div>
        {#if ann.label}
          <span
            class="ann-pill"
            class:align-right={lbl.alignRight}
            class:place-above={lbl.placeAbove}
            dir="auto"
            style:left={lbl.leftPx !== null ? `${lbl.leftPx}px` : 'auto'}
            style:right={lbl.rightPx !== null ? `${lbl.rightPx}px` : 'auto'}
            style:top={lbl.topPx !== null ? `${lbl.topPx}px` : 'auto'}
            style:bottom={lbl.bottomPx !== null ? `${lbl.bottomPx}px` : 'auto'}
            style:max-width="{lbl.maxWidthPx}px"
          >
            {ann.label}
          </span>
        {/if}
      {:else if ann.kind === 'textfield'}
        {@const tfVariant = resolveTextFieldVariant(ann.variant)}
        {@const tfSize = resolveFontSizeToken(ann.font_size)}
        {@const tfCols = textFieldColors(ann, color)}
        {@const tfBody = textFieldBody(ann)}
        {@const tfRot = clampRotation(ann.rotation)}
        <div
          class="tf-card tf-{tfVariant} tf-size-{tfSize}"
          data-testid="adkcu-textfield-{ann.id}"
          data-variant={tfVariant}
          dir="auto"
          style:--tf-accent={color}
          style:--tf-rot="{tfRot}deg"
          style:background={tfCols.bg}
          style:color={tfCols.fg}
        >
          {#if tfVariant === 'code'}
            <div class="tf-code-bar">
              <span class="tf-code-dots" aria-hidden="true"><i></i><i></i><i></i></span>
              {#if ann.title}
                <span class="tf-code-title">{ann.title}</span>
              {/if}
            </div>
            <pre class="tf-code-body">{tfBody || '// snippet'}</pre>
          {:else if tfVariant === 'field'}
            <span class="tf-field-label">{ann.title || 'VALUE'}</span>
            <div class="tf-field-input">{tfBody || '\u00a0'}</div>
          {:else if tfVariant === 'badge'}
            <span class="tf-badge-text">{tfBody || ann.title || 'TAG'}</span>
          {:else if tfVariant === 'heading'}
            {#if ann.title}
              <div class="tf-heading-title">{ann.title}</div>
            {/if}
            {#if tfBody}
              <div class={ann.title ? 'tf-heading-sub' : 'tf-heading-title'}>{tfBody}</div>
            {/if}
          {:else if tfVariant === 'quote'}
            <div class="tf-quote-body">{tfBody || ann.title || 'Quote'}</div>
            {#if ann.title && tfBody}
              <div class="tf-quote-attr">{ann.title}</div>
            {/if}
          {:else}
            {#if ann.title}
              <div class="tf-title">{ann.title}</div>
            {/if}
            {#if tfBody}
              <div class="tf-body">{tfBody}</div>
            {/if}
          {/if}
          {#if tfVariant === 'speech' && (ann.x2 == null || ann.y2 == null)}
            <span class="tf-speech-tail" style:border-top-color={tfCols.bg} aria-hidden="true"></span>
          {/if}
          {#if tfVariant === 'thought'}
            <span class="tf-thought-dot dot-lg" style:background={tfCols.bg} aria-hidden="true"></span>
            <span class="tf-thought-dot dot-sm" style:background={tfCols.bg} aria-hidden="true"></span>
          {/if}
        </div>
      {:else if ann.label}
        <span
          class="ann-pill"
          class:align-right={lbl.alignRight}
          class:place-above={lbl.placeAbove}
          dir="auto"
          style:left={lbl.leftPx !== null ? `${lbl.leftPx}px` : 'auto'}
          style:right={lbl.rightPx !== null ? `${lbl.rightPx}px` : 'auto'}
          style:top={lbl.topPx !== null ? `${lbl.topPx}px` : 'auto'}
          style:bottom={lbl.bottomPx !== null ? `${lbl.bottomPx}px` : 'auto'}
          style:max-width="{lbl.maxWidthPx}px"
        >
          {ann.label}
        </span>
      {/if}
    </div>
  {/each}

  <!-- Typed JSON cards (anti-occlusion solved placements) -->
  {#each overlays.cards as card (card.id)}
    {@const solved = solvedCards.get(card.id)}
    <ComputerUseCard
      {card}
      stageWidth={stageW}
      stageHeight={stageH}
      solvedLeft={solved?.left}
      solvedTop={solved?.top}
      fading={isCardFading(card, nowMs)}
      hovered={hoveredSet.has(card.id)}
      onDismiss={dismiss}
    />
  {/each}

  <GhostCursor cursor={overlays.cursor} stageWidth={stageW} stageHeight={stageH} />
</div>

<style>
  .adkcu-overlay {
    position: fixed;
    inset: 0;
    width: 100vw;
    height: 100vh;
    background: transparent;
    pointer-events: none;
    overflow: hidden;
    user-select: none;
    -webkit-user-select: none;
    z-index: 20;
    font-family: system-ui, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, sans-serif;
    font-feature-settings: 'calt' 0, 'liga' 0;
    -webkit-font-smoothing: antialiased;
  }

  .adkcu-overlay.embedded {
    position: absolute;
    width: 100%;
    height: 100%;
  }

  .annotation-svg {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    pointer-events: none;
  }

  .halo {
    opacity: 0;
    animation: haloIn 420ms cubic-bezier(0.23, 1, 0.32, 1) 60ms forwards;
  }

  .draw-stroke {
    stroke-dasharray: 100;
    stroke-dashoffset: 100;
    animation: strokeDraw 340ms cubic-bezier(0.23, 1, 0.32, 1) forwards;
  }
  .draw-stroke.second {
    animation-duration: 420ms;
    animation-delay: 110ms;
  }

  .box-fill {
    opacity: 0;
    animation:
      fadeIn 220ms cubic-bezier(0.23, 1, 0.32, 1) 140ms forwards,
      boxBreathe 2.8s ease-in-out 420ms infinite;
  }

  .shape-fill {
    opacity: 0;
    animation: fadeIn 200ms cubic-bezier(0.23, 1, 0.32, 1) 100ms forwards;
  }

  .arrow-head {
    opacity: 0;
    transform-box: fill-box;
    transform-origin: center;
    animation: headIn 160ms cubic-bezier(0.23, 1, 0.32, 1) 220ms forwards;
  }

  .ann-g,
  .ann-anchor {
    opacity: 1;
    transition: opacity 350ms ease-out;
  }

  .ann-g.is-fading,
  .ann-anchor.is-fading {
    opacity: 0;
  }

  .ann-anchor {
    position: absolute;
    pointer-events: none;
  }

  /* Upper-left X on every annotation, faint at rest because the anchor itself lets clicks through. */
  .ann-dismiss {
    position: absolute;
    left: -10px;
    top: -10px;
    width: 20px;
    height: 20px;
    border-radius: 50%;
    border: 1px solid rgba(255, 255, 255, 0.16);
    background: rgba(18, 21, 28, 0.9);
    color: rgba(242, 244, 248, 0.86);
    display: inline-grid;
    place-items: center;
    padding: 0;
    cursor: pointer;
    pointer-events: auto;
    opacity: 0.32;
    transform: scale(0.9);
    -webkit-backdrop-filter: blur(8px);
    backdrop-filter: blur(8px);
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.08),
      0 2px 8px rgba(0, 0, 0, 0.4);
    transition:
      opacity 150ms cubic-bezier(0.2, 0.8, 0.2, 1),
      transform 150ms cubic-bezier(0.2, 0.8, 0.2, 1),
      background-color 120ms ease,
      border-color 120ms ease,
      color 120ms ease;
    z-index: 35;
  }

  /* On Stage previews and native macOS standalone overlays (which drive is-hovered via OverlayManager), X stays hidden at rest. */
  .adkcu-overlay.embedded .ann-dismiss,
  .adkcu-overlay.standalone .ann-dismiss {
    opacity: 0;
  }

  .ann-svg-art {
    width: 100%;
    height: 100%;
    object-fit: contain;
    pointer-events: none;
    user-select: none;
    filter: drop-shadow(0 2px 10px rgba(0, 0, 0, 0.55));
    animation: pillIn 240ms cubic-bezier(0.22, 1, 0.36, 1) both;
  }

  .ann-anchor:hover .ann-dismiss,
  .ann-anchor.is-hovered .ann-dismiss,
  .ann-dismiss:hover,
  .ann-dismiss:focus-visible {
    opacity: 1;
    transform: scale(1);
  }

  /* Unmistakable top-right Guide / 0-Click badge whenever Practice (dry_run) mode is active. */
  .guide-mode-badge {
    position: absolute;
    top: 14px;
    right: 16px;
    z-index: 40;
    pointer-events: none;
    display: inline-flex;
    align-items: center;
    gap: 7px;
    height: 26px;
    padding: 0 11px 0 9px;
    border-radius: 999px;
    background: rgba(49, 46, 129, 0.92);
    border: 1px solid rgba(165, 180, 252, 0.48);
    color: #eef2ff;
    font: 700 11px/1 ui-monospace, 'SF Mono', Menlo, monospace;
    letter-spacing: 0.06em;
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.16),
      0 6px 20px rgba(30, 27, 75, 0.45);
    -webkit-backdrop-filter: blur(12px);
    backdrop-filter: blur(12px);
  }
  .guide-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: #818cf8;
    box-shadow: 0 0 8px rgba(129, 140, 248, 0.9);
  }

  .ann-dismiss:hover {
    background: #f43f5e;
    border-color: rgba(255, 255, 255, 0.3);
    color: #ffffff;
  }

  .ann-dismiss:active {
    transform: scale(0.92);
  }

  .ann-dismiss:focus-visible {
    outline: none;
    box-shadow:
      0 0 0 2px rgba(11, 13, 18, 0.9),
      0 0 0 4px #3b82f6;
  }

  /* Frosted label pill shared by circle, box, arrow, freehand and pointer */
  .ann-pill,
  .note-pill,
  .callout-pill {
    position: absolute;
    display: inline-flex;
    align-items: center;
    gap: 7px;
    width: max-content;
    padding: 6px 11px;
    border-radius: 10px;
    background: rgba(13, 15, 21, 0.96);
    border: 1px solid rgba(255, 255, 255, 0.1);
    color: #f2f4f8;
    font-size: 13px;
    font-weight: 550;
    line-height: 1.3;
    letter-spacing: -0.008em;
    white-space: normal;
    text-wrap: balance;
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.09),
      0 0 0 0.5px rgba(0, 0, 0, 0.5),
      0 8px 22px -8px rgba(0, 0, 0, 0.55);
    -webkit-backdrop-filter: blur(16px) saturate(180%);
    backdrop-filter: blur(16px) saturate(180%);
    animation: pillIn 200ms cubic-bezier(0.23, 1, 0.32, 1) 60ms both;
  }

  .ann-pill {
    left: 6px;
    top: calc(100% + 8px);
    max-width: min(260px, calc(100vw - 24px));
  }

  .ann-pill.align-right {
    text-align: right;
  }

  .ann-pill.place-above {
    top: auto;
    bottom: calc(100% + 8px);
  }

  .pointer-beacon {
    position: absolute;
    left: 0;
    top: 0;
    width: 24px;
    height: 24px;
  }

  .beacon-arrow {
    position: relative;
    z-index: 2;
    filter: drop-shadow(0 2px 4px rgba(0, 0, 0, 0.4));
    animation: pointerNudge 1.6s ease-in-out infinite;
  }

  .beacon-ring {
    position: absolute;
    left: -9px;
    top: -9px;
    width: 24px;
    height: 24px;
    border-radius: 50%;
    border: 2px solid var(--ann-color);
    animation: beaconPulse 1.8s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .beacon-ring.delay {
    animation-delay: 0.7s;
  }

  .pointer-label {
    left: 26px;
    top: 6px;
  }

  .note-pill {
    max-width: min(360px, calc(100vw - 24px));
    padding: 8px 12px;
    font-weight: 500;
    line-height: 1.4;
  }

  .callout-pill {
    max-width: min(260px, calc(100vw - 24px));
    border-radius: 999px;
    padding: 6px 12px;
    background: linear-gradient(180deg, rgba(60, 14, 26, 0.96), rgba(28, 10, 16, 0.96));
    border-color: rgba(251, 113, 133, 0.4);
    color: #ffe4e8;
    font-variant-numeric: tabular-nums;
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.08),
      0 0 0 3px rgba(244, 63, 94, 0.12),
      0 10px 24px -8px rgba(80, 8, 24, 0.6);
  }

  /* Transparent native WKWebView cannot blur apps behind it; skip GPU backdrop readback. */
  .adkcu-overlay.standalone .ann-dismiss,
  .adkcu-overlay.standalone .ann-pill,
  .adkcu-overlay.standalone .note-pill,
  .adkcu-overlay.standalone .callout-pill,
  .adkcu-overlay.standalone .tf-card,
  .adkcu-overlay.standalone :global(.adkcu-card),
  .adkcu-overlay.standalone :global(.adkcu-card .dismiss-btn),
  .adkcu-overlay.standalone :global(.cursor-pill) {
    -webkit-backdrop-filter: none;
    backdrop-filter: none;
  }

  /* Die-cut vector stickers */
  .sticker-wrap {
    width: 100%;
    height: 100%;
    display: grid;
    place-items: center;
    pointer-events: none;
    transform: rotate(var(--sticker-rot, 0deg));
    animation: stickerPopIn 320ms cubic-bezier(0.22, 1.32, 0.36, 1) both;
  }

  .sticker-svg {
    width: 100%;
    height: 100%;
    overflow: visible;
    filter: drop-shadow(0 6px 14px rgba(0, 0, 0, 0.42));
  }

  @keyframes stickerPopIn {
    0% {
      opacity: 0;
      transform: scale(0.55) rotate(var(--sticker-rot, 0deg));
    }
    70% {
      opacity: 1;
      transform: scale(1.06) rotate(var(--sticker-rot, 0deg));
    }
    100% {
      opacity: 1;
      transform: scale(1) rotate(var(--sticker-rot, 0deg));
    }
  }

  /* Styled on-screen textfields (box, sticky, speech, thought, code, quote, badge, heading, field) */
  .tf-card {
    position: relative;
    width: 100%;
    max-height: min(460px, calc(100vh - 32px));
    overflow: hidden;
    padding: 11px 14px;
    border-radius: 12px;
    border: 1px solid rgba(255, 255, 255, 0.14);
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.1),
      0 12px 28px -10px rgba(0, 0, 0, 0.6);
    -webkit-backdrop-filter: blur(16px) saturate(180%);
    backdrop-filter: blur(16px) saturate(180%);
    font-size: 13.5px;
    line-height: 1.42;
    word-break: break-word;
    transform: rotate(var(--tf-rot, 0deg));
    animation: tfIn 240ms cubic-bezier(0.22, 1, 0.36, 1) both;
  }

  @keyframes tfIn {
    from {
      opacity: 0;
      transform: translateY(4px) rotate(var(--tf-rot, 0deg));
    }
    to {
      opacity: 1;
      transform: rotate(var(--tf-rot, 0deg));
    }
  }

  .tf-size-sm {
    font-size: 12px;
  }
  .tf-size-lg {
    font-size: 16px;
  }
  .tf-size-xl {
    font-size: 20px;
  }

  .tf-title {
    font-weight: 700;
    font-size: 0.96em;
    letter-spacing: -0.01em;
    margin-bottom: 4px;
  }

  .tf-body {
    white-space: pre-wrap;
    font-weight: 480;
    max-height: min(380px, calc(100vh - 110px));
    overflow: hidden;
  }

  .tf-box {
    border-top: 3px solid var(--tf-accent, #3b82f6);
  }

  .tf-sticky {
    border-radius: 4px 4px 16px 4px;
    border: 1px solid rgba(180, 130, 12, 0.28);
    padding: 13px 15px;
    box-shadow:
      inset 0 -10px 18px -14px rgba(120, 80, 0, 0.25),
      0 14px 26px -10px rgba(0, 0, 0, 0.48);
  }

  .tf-speech {
    border-radius: 16px;
    border: 1.5px solid var(--tf-accent, rgba(255, 255, 255, 0.22));
    padding: 11px 15px;
    overflow: visible;
  }

  .tf-speech-tail {
    position: absolute;
    left: 22px;
    bottom: -10px;
    width: 0;
    height: 0;
    border-left: 8px solid transparent;
    border-right: 8px solid transparent;
    border-top: 10px solid rgba(13, 15, 21, 0.96);
    filter: drop-shadow(0 3px 4px rgba(0, 0, 0, 0.35));
  }

  .tf-thought {
    border-radius: 22px;
    border: 1.5px solid rgba(255, 255, 255, 0.2);
    padding: 12px 16px;
    overflow: visible;
  }

  .tf-thought-dot {
    position: absolute;
    border-radius: 50%;
    border: 1px solid rgba(255, 255, 255, 0.2);
    box-shadow: 0 4px 10px rgba(0, 0, 0, 0.35);
  }
  .tf-thought-dot.dot-lg {
    width: 11px;
    height: 11px;
    left: 24px;
    bottom: -16px;
  }
  .tf-thought-dot.dot-sm {
    width: 7px;
    height: 7px;
    left: 14px;
    bottom: -26px;
  }

  .tf-code {
    padding: 0;
    overflow: hidden;
    border: 1px solid rgba(148, 163, 184, 0.26);
    border-radius: 11px;
  }

  .tf-code-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 7px 11px;
    background: rgba(255, 255, 255, 0.05);
    border-bottom: 1px solid rgba(255, 255, 255, 0.08);
  }

  .tf-code-dots {
    display: inline-flex;
    gap: 5px;
  }
  .tf-code-dots i {
    display: block;
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: rgba(148, 163, 184, 0.45);
  }

  .tf-code-title {
    font-family: ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace;
    font-size: 11px;
    font-weight: 600;
    opacity: 0.78;
  }

  .tf-code-body {
    margin: 0;
    padding: 10px 13px;
    font-family: ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace;
    font-size: 0.9em;
    line-height: 1.48;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .tf-quote {
    border-left: 4px solid var(--tf-accent, #3b82f6);
    border-radius: 6px 12px 12px 6px;
    padding: 11px 15px;
  }

  .tf-quote-body {
    font-style: italic;
    white-space: pre-wrap;
  }

  .tf-quote-attr {
    margin-top: 6px;
    font-size: 0.84em;
    font-weight: 650;
    opacity: 0.78;
  }

  .tf-badge {
    width: max-content;
    max-width: 100%;
    padding: 5px 12px;
    border-radius: 999px;
    border: 1.5px solid rgba(255, 255, 255, 0.3);
    font-weight: 700;
    font-size: 0.9em;
    letter-spacing: 0.02em;
    line-height: 1.2;
  }

  .tf-heading {
    padding: 12px 16px;
    border-radius: 14px;
    border: 1px solid rgba(255, 255, 255, 0.14);
  }

  .tf-heading-title {
    font-size: 1.45em;
    font-weight: 780;
    letter-spacing: -0.022em;
    line-height: 1.18;
  }

  .tf-heading-sub {
    margin-top: 4px;
    font-size: 0.92em;
    opacity: 0.84;
    white-space: pre-wrap;
  }

  .tf-field {
    padding: 10px 12px;
    border-radius: 11px;
  }

  .tf-field-label {
    display: block;
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.06em;
    text-transform: uppercase;
    opacity: 0.72;
    margin-bottom: 5px;
  }

  .tf-field-input {
    padding: 7px 10px;
    border-radius: 7px;
    background: rgba(255, 255, 255, 0.07);
    border: 1.5px solid var(--tf-accent, rgba(255, 255, 255, 0.24));
    font-family: system-ui, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, sans-serif;
    font-feature-settings: 'calt' 0, 'liga' 0;
    font-weight: 560;
    white-space: pre-wrap;
  }

  @keyframes strokeDraw {
    to {
      stroke-dashoffset: 0;
    }
  }

  @keyframes haloIn {
    to {
      opacity: 0.28;
    }
  }

  @keyframes fadeIn {
    to {
      opacity: 1;
    }
  }

  @keyframes headIn {
    from {
      opacity: 0;
      transform: scale(0.6);
    }
    to {
      opacity: 1;
      transform: scale(1);
    }
  }

  @keyframes boxBreathe {
    0%,
    100% {
      fill-opacity: 0.08;
    }
    50% {
      fill-opacity: 0.18;
    }
  }

  @keyframes pointerNudge {
    0%,
    100% {
      transform: translate(0, 0);
    }
    50% {
      transform: translate(2px, 2px);
    }
  }

  @keyframes beaconPulse {
    0% {
      transform: scale(0.45);
      opacity: 0.9;
    }
    100% {
      transform: scale(2.3);
      opacity: 0;
    }
  }

  .drag-path-stroke {
    animation: dragDashFlow 900ms linear infinite;
  }

  .step-badge-wrap {
    position: absolute;
    left: 0;
    top: 0;
    display: inline-flex;
    align-items: center;
    gap: 7px;
    pointer-events: none;
  }

  .step-circle {
    width: 28px;
    height: 28px;
    border-radius: 50%;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    background: var(--step-color, #3b82f6);
    color: #ffffff;
    border: 2px solid rgba(255, 255, 255, 0.92);
    font:
      700 13px/1 system-ui,
      -apple-system,
      BlinkMacSystemFont,
      'SF Pro Text',
      'Segoe UI',
      sans-serif;
    box-shadow: 0 4px 12px -3px rgba(0, 0, 0, 0.55);
    flex-shrink: 0;
  }

  .step-pill {
    max-width: 240px;
    padding: 5px 10px;
    border-radius: 999px;
    background: rgba(13, 15, 21, 0.94);
    border: 1px solid rgba(255, 255, 255, 0.12);
    color: #f2f4f8;
    font:
      560 12px/1.25 system-ui,
      -apple-system,
      BlinkMacSystemFont,
      'SF Pro Text',
      'Segoe UI',
      sans-serif;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    box-shadow: 0 6px 16px -6px rgba(0, 0, 0, 0.55);
  }

  .step-pill.checked-text {
    text-decoration: line-through;
    color: rgba(242, 244, 248, 0.65);
  }

  @keyframes dragDashFlow {
    from {
      stroke-dashoffset: 24;
    }
    to {
      stroke-dashoffset: 0;
    }
  }

  @keyframes pillIn {
    from {
      opacity: 0;
      transform: translateY(4px);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .draw-stroke {
      animation: none;
      stroke-dashoffset: 0;
    }
    .halo {
      animation: none;
      opacity: 0.28;
    }
    .box-fill,
    .shape-fill,
    .arrow-head,
    .ann-pill,
    .ann-svg-art,
    .note-pill,
    .callout-pill,
    .tf-card,
    .sticker-wrap {
      animation: none;
      opacity: 1;
    }
    .beacon-arrow,
    .beacon-ring,
    .drag-path-stroke {
      animation: none;
    }
  }
</style>
