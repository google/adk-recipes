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
  // Typed JSON floating card for overlays.
  // Security invariants:
  // - ZERO raw HTML injection: every block renders through typed Svelte templates.
  // - `diagram_svg` renders strictly as `<img src="data:image/svg+xml,...">`.
  // - Fixed brand badge chrome so cards can never spoof macOS dialogs.
  import Check from '@lucide/svelte/icons/check'
  import CircleAlert from '@lucide/svelte/icons/circle-alert'
  import Pin from '@lucide/svelte/icons/pin'
  import X from '@lucide/svelte/icons/x'
  import { untrack } from 'svelte'
  import { BRAND_NAME, type OverlayCard } from './protocol'
  import { clampViewportMargin, OVERLAY_EDGE_MARGIN, sanitizeSvgDataUri } from './state'
  import { ensureContrastingForeground } from './text_format'

  let {
    card,
    stageWidth = 1000,
    stageHeight = 625,
    solvedLeft,
    solvedTop,
    fading = false,
    hovered = false,
    onDismiss,
  }: {
    card: OverlayCard
    stageWidth?: number
    stageHeight?: number
    solvedLeft?: number
    solvedTop?: number
    fading?: boolean
    hovered?: boolean
    onDismiss?: (id: string) => void
  } = $props()

  const STOCK_BG = new Set(['rgba(15, 23, 42, 0.88)', 'rgba(15, 23, 42, 0.92)', 'rgba(15, 23, 42, 0.94)'])

  // Track previous scoreboard totals to roll the changed digit in.
  // prevScores is plain bookkeeping: as $state, writing it inside this effect re-ran the effect forever.
  let prevScores: Record<string, number> = {}
  let bumpedPlayers = $state<Record<string, number>>({})

  $effect(() => {
    const nextScores: Record<string, number> = {}
    const nextBumps: Record<string, number> = { ...untrack(() => bumpedPlayers) }
    let changed = false
    for (const b of card.blocks) {
      if (b.kind !== 'scoreboard') continue
      for (const p of b.players) {
        const val = b.scores[p] ?? 0
        nextScores[p] = val
        if (prevScores[p] !== undefined && prevScores[p] !== val) {
          nextBumps[p] = (nextBumps[p] ?? 0) + 1
          changed = true
        }
      }
    }
    prevScores = nextScores
    if (changed) bumpedPlayers = nextBumps
  })

  const widthPx = $derived(
    Math.min(420, Math.max(200, Math.min(Math.max(200, stageWidth - OVERLAY_EDGE_MARGIN * 2), (card.w / 1000) * stageWidth))),
  )
  const leftPx = $derived(
    solvedLeft !== undefined
      ? clampViewportMargin(solvedLeft, stageWidth - widthPx, OVERLAY_EDGE_MARGIN)
      : clampViewportMargin((card.x / 1000) * stageWidth, stageWidth - widthPx, OVERLAY_EDGE_MARGIN),
  )
  const estHeightPx = $derived(
    Math.min(420, stageHeight * 0.4, Math.max(120, (card.h / 1000) * stageHeight)),
  )
  const topPx = $derived(
    solvedTop !== undefined
      ? clampViewportMargin(solvedTop, stageHeight - estHeightPx, OVERLAY_EDGE_MARGIN)
      : clampViewportMargin((card.y / 1000) * stageHeight, stageHeight - estHeightPx, OVERLAY_EDGE_MARGIN),
  )
  // Clamp dismiss X button to viewport/stage bounds [8, stage - 30] so it never clips.
  const dismissLeftPx = $derived(
    Math.max(8, Math.min(Math.max(8, stageWidth - 30), leftPx - 9)) - leftPx,
  )
  const dismissTopPx = $derived(
    Math.max(8, Math.min(Math.max(8, stageHeight - 30), topPx - 9)) - topPx,
  )
  const accent = $derived(card.accent_color || '#1b89e4')
  const bg = $derived.by(() => {
    const raw = (card.bg_color ?? '').trim()
    return !raw || STOCK_BG.has(raw) ? 'rgba(25, 25, 25, 0.96)' : raw
  })
  const fg = $derived(ensureContrastingForeground(bg, card.fg_color || '#eaeaea'))

  function leader(scores: Record<string, number>, players: string[]): string | null {
    let best: string | null = null
    let top = -Infinity
    let tie = false
    for (const p of players) {
      const v = scores[p] ?? 0
      if (v > top) {
        top = v
        best = p
        tie = false
      } else if (v === top) {
        tie = true
      }
    }
    return tie ? null : best
  }
</script>

<article
  class="adkcu-card"
  class:is-fading={fading}
  class:is-hovered={hovered}
  dir="auto"
  data-adkcu-hover-id={card.id}
  data-testid="adkcu-card-{card.id}"
  style:left="{leftPx}px"
  style:top="{topPx}px"
  style:width="{widthPx}px"
  style:--card-accent={accent}
  style:--card-bg={bg}
  style:--card-fg={fg}
>
  <button
    type="button"
    class="dismiss-btn"
    data-adkcu-hit="true"
    data-testid="adkcu-dismiss-{card.id}"
    aria-label="Dismiss card"
    style:left="{dismissLeftPx}px"
    style:top="{dismissTopPx}px"
    onclick={() => onDismiss?.(card.id)}
  >
    <X size={11} strokeWidth={2.6} />
  </button>

  <header class="card-header">
    <span class="brand-badge">
      <span class="badge-dot"></span>
      {BRAND_NAME}
    </span>
    {#if card.pinned}
      <span class="pin-badge" title="Pinned">
        <Pin size={12} strokeWidth={2.1} />
      </span>
    {/if}
  </header>

  {#if card.title || card.subtitle}
    <div class="card-titles">
      {#if card.title}<h3 class="card-title">{card.title}</h3>{/if}
      {#if card.subtitle}<p class="card-subtitle">{card.subtitle}</p>{/if}
    </div>
  {/if}

  <div class="card-body">
    {#each card.blocks as block, idx (idx)}
      {#if block.kind === 'text'}
        <p class="blk-text {block.emphasis ?? 'normal'}">{block.text}</p>
      {:else if block.kind === 'kv'}
        <dl class="blk-kv">
          {#each block.items as item, i (i)}
            <div class="kv-row">
              <dt>{item.key}</dt>
              <dd>{item.value}</dd>
            </div>
          {/each}
        </dl>
      {:else if block.kind === 'list'}
        {#if block.ordered}
          <ol class="blk-list ordered">
            {#each block.items as item, i (i)}
              <li>{item}</li>
            {/each}
          </ol>
        {:else}
          <ul class="blk-list">
            {#each block.items as item, i (i)}
              <li>{item}</li>
            {/each}
          </ul>
        {/if}
      {:else if block.kind === 'table'}
        <div class="blk-table-wrap">
          <table class="blk-table">
            {#if block.headers.length}
              <thead>
                <tr>
                  {#each block.headers as h, i (i)}
                    <th>{h}</th>
                  {/each}
                </tr>
              </thead>
            {/if}
            <tbody>
              {#each block.rows as row, r (r)}
                <tr>
                  {#each row as cell, c (c)}
                    <td>{cell}</td>
                  {/each}
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {:else if block.kind === 'scoreboard'}
        {@const lead = leader(block.scores, block.players)}
        <div class="blk-scoreboard" data-testid="adkcu-scoreboard">
          {#if block.round !== undefined}
            <div class="sb-top">
              <span class="sb-round">Round <span class="num">{block.round}</span></span>
              <span class="sb-live"><span class="live-dot"></span>Live</span>
            </div>
          {/if}
          <div class="sb-grid" style:--cols={Math.max(2, Math.min(4, block.players.length || 2))}>
            {#each block.players as player (player)}
              {@const score = block.scores[player] ?? 0}
              {@const bump = bumpedPlayers[player] ?? 0}
              <div class="sb-cell" class:leading={lead === player}>
                <span class="sb-player">{player}</span>
                <span class="sb-score-window">
                  {#key `${player}-${score}-${bump}`}
                    <span class="sb-score" class:bumped={bump > 0}>{score}</span>
                  {/key}
                </span>
              </div>
            {/each}
          </div>
          {#if block.status}
            <p class="sb-status">{block.status}</p>
          {/if}
        </div>
      {:else if block.kind === 'progress'}
        {@const max = block.max && block.max > 0 ? block.max : 100}
        {@const pct = Math.max(0, Math.min(100, (block.value / max) * 100))}
        <div class="blk-progress">
          <div class="prog-head">
            <span class="prog-label">{block.label || 'Progress'}</span>
            <span class="prog-val">{block.max ? `${block.value} / ${max}` : `${Math.round(pct)}%`}</span>
          </div>
          <div class="prog-track">
            <div class="prog-fill" style:transform="scaleX({pct / 100})"></div>
          </div>
        </div>
      {:else if block.kind === 'steps'}
        <ul class="blk-steps">
          {#each block.steps as step, i (i)}
            <li class="step-item {step.status ?? 'pending'}">
              <span class="step-icon" aria-hidden="true">
                {#if step.status === 'done'}
                  <Check size={11} strokeWidth={3} />
                {:else if step.status === 'active'}
                  <span class="step-spin"></span>
                {:else if step.status === 'error'}
                  <CircleAlert size={12} strokeWidth={2.4} />
                {:else}
                  <span class="step-dot"></span>
                {/if}
              </span>
              <div class="step-copy">
                <span class="step-label">{step.label}</span>
                {#if step.detail}<span class="step-detail">{step.detail}</span>{/if}
              </div>
            </li>
          {/each}
        </ul>
      {:else if block.kind === 'diagram_svg'}
        {@const uri = sanitizeSvgDataUri(block.svg)}
        {#if uri}
          <div class="blk-diagram">
            <img
              src={uri}
              alt={block.alt || 'Diagram'}
              width={block.width ?? undefined}
              height={block.height ?? undefined}
              loading="eager"
            />
          </div>
        {/if}
      {/if}
    {/each}
  </div>
</article>

<style>
  .adkcu-card {
    --fg-2: color-mix(in srgb, var(--card-fg) 72%, transparent);
    --fg-3: color-mix(in srgb, var(--card-fg) 56%, transparent);
    --hair: rgba(234, 234, 234, 0.12);
    --mono: ui-monospace, 'SF Mono', Menlo, Monaco, Consolas, monospace;

    position: absolute;
    z-index: 30;
    pointer-events: auto;
    max-width: min(40vw, 420px);
    max-height: min(40vh, 420px);
    display: flex;
    flex-direction: column;
    gap: 12px;
    padding: 16px 18px 18px;
    border-radius: 24px;
    background: var(--card-bg);
    color: var(--card-fg);
    border: 1px solid var(--hair);
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.08),
      0 0 20px 0 rgba(0, 0, 0, 0.42);
    -webkit-backdrop-filter: blur(28px) saturate(180%);
    backdrop-filter: blur(28px) saturate(180%);
    font-family: system-ui, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, sans-serif;
    font-feature-settings: 'calt' 0, 'liga' 0;
    -webkit-font-smoothing: antialiased;
    animation: cardEnter 240ms cubic-bezier(0.23, 1, 0.32, 1) both;
  }

  .adkcu-card.is-fading {
    animation: cardFadeOut 350ms ease-out forwards;
    pointer-events: none;
  }

  /* Upper-left hover X, edge-clamped. */
  .dismiss-btn {
    position: absolute;
    left: -9px;
    top: -9px;
    z-index: 2;
    width: 22px;
    height: 22px;
    border-radius: 50%;
    border: 1px solid rgba(255, 255, 255, 0.16);
    background: rgba(18, 21, 28, 0.94);
    color: rgba(242, 244, 248, 0.86);
    display: inline-grid;
    place-items: center;
    padding: 0;
    cursor: pointer;
    opacity: 0;
    pointer-events: none;
    transform: scale(0.85);
    -webkit-backdrop-filter: blur(8px);
    backdrop-filter: blur(8px);
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.08),
      0 2px 8px rgba(0, 0, 0, 0.45);
    transition:
      opacity 150ms cubic-bezier(0.2, 0.8, 0.2, 1),
      transform 150ms cubic-bezier(0.2, 0.8, 0.2, 1),
      background-color 120ms ease,
      border-color 120ms ease,
      color 120ms ease;
  }

  .adkcu-card:hover .dismiss-btn,
  .adkcu-card.is-hovered .dismiss-btn,
  .adkcu-card:focus-within .dismiss-btn,
  .dismiss-btn:focus-visible {
    opacity: 1;
    pointer-events: auto;
    transform: scale(1);
  }

  /* Native overlay receives hover_ids from OverlayManager's physical mouse monitor so X stays zero-clutter at rest. */
  :global(.adkcu-overlay.standalone) .dismiss-btn {
    opacity: 0;
    pointer-events: auto;
    transform: scale(0.9);
  }
  :global(.adkcu-overlay.standalone) .adkcu-card.is-hovered .dismiss-btn,
  :global(.adkcu-overlay.standalone) .adkcu-card:hover .dismiss-btn,
  :global(.adkcu-overlay.standalone) .dismiss-btn:hover,
  :global(.adkcu-overlay.standalone) .dismiss-btn:focus-visible {
    opacity: 1;
    transform: scale(1);
  }

  .dismiss-btn:hover {
    background: #f43f5e;
    border-color: rgba(255, 255, 255, 0.3);
    color: #ffffff;
    opacity: 1;
    transform: scale(1);
  }

  .dismiss-btn:active {
    transform: scale(0.92);
  }

  .dismiss-btn:focus-visible {
    outline: none;
    box-shadow:
      0 0 0 2px rgba(11, 13, 18, 0.9),
      0 0 0 4px #3b82f6;
  }

  .card-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .brand-badge {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 20px;
    padding: 0 8px 0 7px;
    border-radius: 999px;
    background: rgba(255, 255, 255, 0.06);
    border: 1px solid var(--hair);
    color: var(--fg-2);
    font-size: 11.5px;
    font-weight: 600;
    letter-spacing: -0.005em;
  }

  .badge-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--card-accent);
    box-shadow: 0 0 0 2.5px color-mix(in srgb, var(--card-accent) 26%, transparent);
  }

  .pin-badge {
    color: var(--fg-3);
    display: inline-flex;
    align-items: center;
  }

  .card-titles {
    display: flex;
    flex-direction: column;
    gap: 3px;
  }

  .card-title {
    margin: 0;
    font-size: 16px;
    font-weight: 620;
    line-height: 1.25;
    letter-spacing: -0.018em;
    color: var(--card-fg);
  }

  .card-subtitle {
    margin: 0;
    font-size: 12.5px;
    line-height: 1.4;
    color: var(--fg-3);
  }

  .card-body {
    display: flex;
    flex-direction: column;
    gap: 12px;
    overflow-y: auto;
    min-height: 0;
    padding-right: 2px;
    scrollbar-width: thin;
    scrollbar-color: rgba(255, 255, 255, 0.18) transparent;
  }

  .num,
  .prog-val,
  .kv-row dd,
  .blk-table td {
    font-variant-numeric: tabular-nums;
  }

  .blk-text {
    margin: 0;
    font-size: 13.5px;
    line-height: 1.5;
    color: color-mix(in srgb, var(--card-fg) 88%, transparent);
  }
  .blk-text.muted {
    color: var(--fg-3);
  }
  .blk-text.strong {
    font-weight: 620;
    color: var(--card-fg);
  }
  .blk-text.accent {
    color: var(--card-accent);
    font-weight: 600;
  }

  .blk-kv {
    margin: 0;
    display: flex;
    flex-direction: column;
  }
  .kv-row {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    gap: 16px;
    font-size: 13px;
    padding: 7px 0;
    border-bottom: 1px solid var(--hair);
  }
  .kv-row:first-child {
    padding-top: 0;
  }
  .kv-row:last-child {
    border-bottom: none;
    padding-bottom: 0;
  }
  .kv-row dt {
    color: var(--fg-3);
    font-weight: 500;
  }
  .kv-row dd {
    margin: 0;
    color: var(--card-fg);
    font-weight: 560;
    text-align: right;
  }

  .blk-list {
    margin: 0;
    padding-left: 18px;
    display: flex;
    flex-direction: column;
    gap: 5px;
    font-size: 13.5px;
    line-height: 1.45;
  }
  .blk-list li::marker {
    color: var(--fg-3);
  }
  .blk-list.ordered li::marker {
    font-variant-numeric: tabular-nums;
  }

  .blk-table-wrap {
    overflow-x: auto;
    border-radius: 10px;
    border: 1px solid var(--hair);
  }
  .blk-table {
    width: 100%;
    border-collapse: collapse;
    font-size: 12.5px;
  }
  .blk-table th,
  .blk-table td {
    padding: 7px 10px;
    text-align: left;
    border-bottom: 1px solid var(--hair);
  }
  .blk-table tbody tr:last-child td {
    border-bottom: none;
  }
  .blk-table th {
    background: rgba(255, 255, 255, 0.04);
    color: var(--fg-3);
    font-weight: 560;
  }

  /* Scoreboard: big tabular numerals that roll when they change */
  .blk-scoreboard {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }
  .sb-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .sb-round {
    font-size: 12.5px;
    font-weight: 560;
    color: var(--fg-2);
  }
  .sb-live {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    font-weight: 600;
    color: #34d399;
  }
  .live-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: #10b981;
    box-shadow: 0 0 0 2.5px rgba(16, 185, 129, 0.24);
    animation: livePulse 1.6s ease-in-out infinite;
  }
  .sb-grid {
    display: grid;
    grid-template-columns: repeat(var(--cols, 2), minmax(0, 1fr));
    gap: 8px;
  }
  .sb-cell {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 4px;
    padding: 10px 12px 12px;
    border-radius: 12px;
    background: rgba(255, 255, 255, 0.04);
    border: 1px solid var(--hair);
    transition:
      border-color 240ms ease,
      background-color 240ms ease;
  }
  .sb-cell.leading {
    border-color: color-mix(in srgb, var(--card-accent) 45%, transparent);
    background: color-mix(in srgb, var(--card-accent) 10%, transparent);
  }
  .sb-player {
    font-size: 12.5px;
    font-weight: 560;
    color: var(--fg-2);
    max-width: 100%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .sb-score-window {
    display: grid;
    overflow: hidden;
    height: 40px;
  }
  .sb-score {
    grid-area: 1 / 1;
    font-size: 36px;
    font-weight: 650;
    line-height: 40px;
    letter-spacing: -0.03em;
    font-variant-numeric: tabular-nums;
    color: var(--card-fg);
  }
  .sb-score.bumped {
    animation: scoreRoll 520ms cubic-bezier(0.22, 1, 0.36, 1);
  }
  .sb-status {
    margin: 0;
    font-size: 13px;
    line-height: 1.45;
    color: color-mix(in srgb, var(--card-fg) 86%, transparent);
  }

  .blk-progress {
    display: flex;
    flex-direction: column;
    gap: 7px;
  }
  .prog-head {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    font-size: 12.5px;
    color: var(--fg-2);
  }
  .prog-val {
    font-family: var(--mono);
    font-size: 12px;
    font-weight: 500;
    color: var(--card-fg);
  }
  .prog-track {
    height: 6px;
    border-radius: 999px;
    background: rgba(255, 255, 255, 0.1);
    overflow: hidden;
  }
  .prog-fill {
    height: 100%;
    width: 100%;
    border-radius: inherit;
    background: var(--card-accent);
    transform-origin: left center;
    transition: transform 420ms cubic-bezier(0.22, 1, 0.36, 1);
  }

  .blk-steps {
    margin: 0;
    padding: 0;
    list-style: none;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .step-item {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    font-size: 13px;
  }
  .step-icon {
    width: 18px;
    height: 18px;
    flex: 0 0 18px;
    border-radius: 50%;
    display: inline-grid;
    place-items: center;
    background: rgba(255, 255, 255, 0.08);
    color: var(--fg-3);
    margin-top: 1px;
  }
  .step-item.done .step-icon {
    background: #10b981;
    color: #04130d;
  }
  .step-item.active .step-icon {
    background: color-mix(in srgb, var(--card-accent) 22%, transparent);
    color: var(--card-accent);
  }
  .step-item.error .step-icon {
    background: rgba(244, 63, 94, 0.2);
    color: #fb7185;
  }
  .step-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    background: currentColor;
  }
  .step-spin {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    border: 1.6px solid currentColor;
    border-right-color: transparent;
    animation: stepSpin 0.9s linear infinite;
  }
  .step-copy {
    display: flex;
    flex-direction: column;
    gap: 1px;
    min-width: 0;
  }
  .step-label {
    color: var(--card-fg);
    font-weight: 500;
    line-height: 1.4;
  }
  .step-item.pending .step-label {
    color: var(--fg-2);
  }
  .step-detail {
    font-size: 12px;
    color: var(--fg-3);
  }

  .blk-diagram {
    display: flex;
    justify-content: center;
    padding: 10px;
    border-radius: 12px;
    background: rgba(255, 255, 255, 0.04);
    border: 1px solid var(--hair);
  }
  .blk-diagram img {
    display: block;
    max-width: 100%;
    max-height: 180px;
    height: auto;
    object-fit: contain;
  }

  @keyframes cardEnter {
    from {
      opacity: 0;
      transform: translateY(10px) scale(0.98);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }

  @keyframes cardFadeOut {
    from {
      opacity: 1;
    }
    to {
      opacity: 0;
    }
  }

  @keyframes scoreRoll {
    0% {
      transform: translateY(70%);
      opacity: 0;
      color: var(--card-accent);
    }
    55% {
      opacity: 1;
      color: var(--card-accent);
    }
    100% {
      transform: none;
      opacity: 1;
    }
  }

  @keyframes livePulse {
    0%,
    100% {
      opacity: 1;
    }
    50% {
      opacity: 0.4;
    }
  }

  @keyframes stepSpin {
    to {
      transform: rotate(360deg);
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .adkcu-card,
    .sb-score.bumped,
    .live-dot,
    .step-spin {
      animation: none;
    }
  }
</style>
