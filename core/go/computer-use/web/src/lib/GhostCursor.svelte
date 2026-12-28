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
  // ACC v2 sapphire-azure ghost cursor: anticipatory 160ms glide and semantic action ripples.
  import type { GhostCursor } from './protocol'

  let {
    cursor,
    stageWidth = 1000,
    stageHeight = 625,
  }: {
    cursor: GhostCursor | null
    stageWidth?: number
    stageHeight?: number
  } = $props()

  const MIN_LINGER_MS = 500
  const FADE_OUT_MS = 180

  let displayCursor = $state<GhostCursor | null>(null)
  let fading = $state(false)
  let rippleKey = $state(0)
  let nextRippleSeq = 0
  let lastCoord = ''
  let lastShownAt = 0
  let wasVisible = false

  $effect(() => {
    const c = cursor
    let lingerTimer: ReturnType<typeof setTimeout> | undefined
    let fadeTimer: ReturnType<typeof setTimeout> | undefined

    if (!c) {
      wasVisible = false
      lastCoord = ''
      fading = false
      displayCursor = null
      return
    }

    if (c.visible !== false) {
      const next = `${c.x}:${c.y}:${c.action_kind ?? ''}:${c.updated_at ?? 0}`
      displayCursor = c
      fading = false
      wasVisible = true
      lastShownAt = Date.now()
      if (next !== lastCoord) {
        lastCoord = next
        rippleKey = ++nextRippleSeq
      }
      return
    }

    // Keep mounted for at least MIN_LINGER_MS after the last visible update so glide and ripples finish.
    if (!wasVisible) {
      fading = false
      displayCursor = null
      return
    }

    const remaining = Math.max(0, MIN_LINGER_MS - (Date.now() - lastShownAt))
    lingerTimer = setTimeout(() => {
      fading = true
      fadeTimer = setTimeout(() => {
        wasVisible = false
        lastCoord = ''
        fading = false
        displayCursor = null
      }, FADE_OUT_MS)
    }, remaining)

    return () => {
      if (lingerTimer !== undefined) clearTimeout(lingerTimer)
      if (fadeTimer !== undefined) clearTimeout(fadeTimer)
    }
  })

  const px = $derived(displayCursor ? (displayCursor.x / 1000) * stageWidth : 0)
  const py = $derived(displayCursor ? (displayCursor.y / 1000) * stageHeight : 0)
  const flipLeft = $derived(displayCursor ? displayCursor.x > 780 || px + 180 > stageWidth - 10 : false)
  const flipUp = $derived(displayCursor ? displayCursor.y > 880 || py + 48 > stageHeight - 10 : false)
  const actionKind = $derived((displayCursor?.action_kind ?? '').trim().toLowerCase().replace(/[\s-]+/g, '_'))
  const rippleTheme = $derived.by(() => {
    switch (actionKind) {
      case 'double_click':
      case 'triple_click':
        return { color: 'var(--sys-color-accent-fixed, #1b89e4)', doubleRing: true, kind: 'double_click' }
      case 'right_click':
        return { color: 'var(--sys-color-warning, #fda74d)', doubleRing: false, kind: 'right_click' }
      case 'drag':
      case 'drag_and_drop':
      case 'drag_drop':
        return { color: 'var(--sys-color-positive, #3fc67f)', doubleRing: false, kind: 'drag' }
      case 'type_text':
      case 'type':
      case 'press_key':
      case 'key':
      case 'hotkey':
      case 'shortcut':
        return { color: 'var(--sys-color-accent-fixed, #1b89e4)', doubleRing: false, kind: 'type_text' }
      case 'scroll':
      case 'scroll_up':
      case 'scroll_down':
      case 'scroll_left':
      case 'scroll_right':
      case 'wheel':
        return { color: 'var(--sys-color-accent-fixed, #1b89e4)', doubleRing: false, kind: 'scroll' }
      case 'safety_blocked':
        return { color: 'var(--sys-color-error, #ff7d7a)', doubleRing: true, kind: 'safety_blocked' }
      default:
        return { color: 'var(--sys-color-accent-fixed, #1b89e4)', doubleRing: false, kind: 'click' }
    }
  })
</script>

{#if displayCursor}
  <div
    class="ghost-cursor action-{rippleTheme.kind}"
    class:fading
    data-testid="adkcu-ghost-cursor"
    data-action-kind={rippleTheme.kind}
    style:transform="translate3d({px}px, {py}px, 0)"
    style:--ripple-color={rippleTheme.color}
    aria-hidden="true"
  >
    {#key rippleKey}
      {#if rippleTheme.kind === 'type_text'}
        <span class="ripple key-ring"></span>
        <span class="key-caret"></span>
      {:else if rippleTheme.kind === 'scroll'}
        <span class="ripple scroll-ring"></span>
        <span class="scroll-wave up"></span>
        <span class="scroll-wave down"></span>
      {:else if rippleTheme.kind === 'drag'}
        <span class="ripple drag-ring"></span>
        <span class="drag-anchor"></span>
      {:else}
        <span class="ripple" class:dashed={rippleTheme.kind === 'right_click'}></span>
        {#if rippleTheme.doubleRing}
          <span class="ripple second"></span>
        {/if}
      {/if}
    {/key}

    <svg class="pointer-svg" viewBox="0 0 28 28" width="26" height="26" fill="none">
      <path
        d="M4.2 3.2L22.5 11.4C23.5 11.8 23.4 13.3 22.3 13.6L14.5 15.8L11.7 23.4C11.3 24.4 9.8 24.4 9.4 23.3L3.1 4.6C2.8 3.6 3.5 2.8 4.2 3.2Z"
        fill={rippleTheme.color}
        stroke="#ffffff"
        stroke-width="1.7"
        stroke-linejoin="round"
      />
    </svg>

    {#if displayCursor.label}
      <span class="cursor-pill" class:flip-left={flipLeft} class:flip-up={flipUp} dir="auto">
        {displayCursor.label}
      </span>
    {/if}
  </div>
{/if}

<style>
  .ghost-cursor {
    position: absolute;
    left: 0;
    top: 0;
    pointer-events: none;
    will-change: transform, opacity;
    z-index: 40;
    opacity: 1;
    transition:
      transform 160ms cubic-bezier(0.23, 1, 0.32, 1),
      opacity 180ms ease-out;
  }

  .ghost-cursor.fading {
    opacity: 0;
  }

  .pointer-svg {
    display: block;
    transform: translate(-3px, -3px);
  }

  .ripple {
    position: absolute;
    left: -15px;
    top: -15px;
    width: 30px;
    height: 30px;
    border-radius: 50%;
    border: 1.8px solid var(--ripple-color, #1b89e4);
    opacity: 0;
    animation: cursorRipple 440ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .ripple.dashed {
    border-style: dashed;
    border-width: 2px;
  }

  .ripple.second {
    animation-delay: 130ms;
    border-color: var(--ripple-color, #1b89e4);
    opacity: 0;
    box-shadow: none;
  }

  .ripple.drag-ring {
    border-width: 2px;
    animation: dragRipple 520ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .drag-anchor {
    position: absolute;
    left: -4px;
    top: -4px;
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--ripple-color, #3fc67f);
    border: 1.5px solid #ffffff;
    opacity: 0;
    animation: anchorPulse 460ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .ripple.key-ring {
    border-radius: 8px;
    animation: keyRipple 400ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .key-caret {
    position: absolute;
    left: -1px;
    top: -10px;
    width: 2.5px;
    height: 20px;
    border-radius: 2px;
    background: var(--ripple-color, #1b89e4);
    opacity: 0;
    animation: keyCaretPulse 420ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .ripple.scroll-ring {
    border-width: 1.5px;
    animation: cursorRipple 420ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .scroll-wave {
    position: absolute;
    left: -5px;
    width: 10px;
    height: 10px;
    border-right: 2px solid var(--ripple-color, #1b89e4);
    border-bottom: 2px solid var(--ripple-color, #1b89e4);
    opacity: 0;
  }

  .scroll-wave.up {
    top: -18px;
    transform: rotate(-135deg);
    animation: scrollWaveUp 420ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .scroll-wave.down {
    top: 8px;
    transform: rotate(45deg);
    animation: scrollWaveDown 420ms cubic-bezier(0.23, 1, 0.32, 1) 40ms forwards;
  }

  .cursor-pill {
    position: absolute;
    left: 20px;
    top: 18px;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    max-width: 240px;
    height: 24px;
    padding: 0 10px;
    border-radius: 999px;
    background: rgba(17, 17, 17, 0.96);
    border: 1px solid rgba(234, 234, 234, 0.12);
    color: #eaeaea;
    font:
      540 12px/1 system-ui,
      -apple-system,
      BlinkMacSystemFont,
      'SF Pro Text',
      'Segoe UI',
      sans-serif;
    font-feature-settings: 'calt' 0, 'liga' 0;
    letter-spacing: -0.005em;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.09),
      0 6px 16px -6px rgba(0, 0, 0, 0.55);
    -webkit-backdrop-filter: blur(14px) saturate(180%);
    backdrop-filter: blur(14px) saturate(180%);
  }
  .cursor-pill.flip-left {
    left: auto;
    right: 12px;
  }
  .cursor-pill.flip-up {
    top: auto;
    bottom: 12px;
  }

  @keyframes cursorRipple {
    0% {
      transform: scale(0.32);
      opacity: 0.92;
    }
    100% {
      transform: scale(2.1);
      opacity: 0;
    }
  }

  @keyframes dragRipple {
    0% {
      transform: scale(0.45);
      opacity: 0.95;
    }
    40% {
      transform: scale(1.15);
      opacity: 0.85;
    }
    100% {
      transform: scale(1.9);
      opacity: 0;
    }
  }

  @keyframes anchorPulse {
    0% {
      transform: scale(0.6);
      opacity: 0.95;
    }
    70% {
      transform: scale(1.05);
      opacity: 0.85;
    }
    100% {
      transform: scale(0.8);
      opacity: 0;
    }
  }

  @keyframes keyRipple {
    0% {
      transform: scale(0.4);
      opacity: 0.9;
    }
    100% {
      transform: scale(1.65);
      opacity: 0;
    }
  }

  @keyframes keyCaretPulse {
    0% {
      transform: scaleY(0.5);
      opacity: 0.95;
    }
    50% {
      transform: scaleY(1);
      opacity: 0.9;
    }
    100% {
      transform: scaleY(0.7);
      opacity: 0;
    }
  }

  @keyframes scrollWaveUp {
    0% {
      transform: translateY(4px) rotate(-135deg);
      opacity: 0.95;
    }
    100% {
      transform: translateY(-7px) rotate(-135deg);
      opacity: 0;
    }
  }

  @keyframes scrollWaveDown {
    0% {
      transform: translateY(-4px) rotate(45deg);
      opacity: 0.95;
    }
    100% {
      transform: translateY(7px) rotate(45deg);
      opacity: 0;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .ghost-cursor {
      transition: none;
    }
    .ripple,
    .drag-anchor,
    .key-caret,
    .scroll-wave {
      animation: none;
    }
  }
</style>
