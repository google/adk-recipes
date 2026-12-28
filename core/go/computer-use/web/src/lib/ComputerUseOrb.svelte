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
  // ADK Computer Use's glass sapphire orb across all 8 runtime states.
  // In `listening`, animates a 5-bar 36fps symmetric audio-reactive waveform
  // ([0.4, 0.7, 1.0, 0.7, 0.4]) with a noise-floor gate.
  import { untrack } from 'svelte'
  import type { ComputerUseOrbState } from './protocol'

  let {
    state: orbState = 'idle',
    level = 0,
    size = 28,
    countdownProgress = 1,
  }: {
    state?: ComputerUseOrbState
    level?: number
    size?: number
    countdownProgress?: number
  } = $props()

  const uid = $props.id()
  const PROFILE = [0.4, 0.7, 1.0, 0.7, 0.4] as const
  const REST_BARS: readonly number[] = [0.2, 0.32, 0.42, 0.32, 0.2]
  const NOISE_FLOOR = 0.035
  const FRAME_MS = 1000 / 36

  let bars = $state<number[]>([...REST_BARS])
  let energy = $state(0)
  const hasSignal = $derived(level > NOISE_FLOOR)

  $effect(() => {
    if (orbState !== 'listening') {
      bars = [...REST_BARS]
      energy = 0
      return
    }
    const activeSignal = hasSignal
    if (!activeSignal && untrack(() => energy) < 0.005) {
      energy = 0
      bars = [...REST_BARS]
      return
    }
    if (typeof requestAnimationFrame === 'undefined') return
    let raf = 0
    let last = 0
    let phase = 0
    let curEnergy = untrack(() => energy)
    let curBars = [...untrack(() => bars)]
    const tick = (now: number) => {
      if (now - last >= FRAME_MS) {
        last = now
        phase += 0.24
        const gated = level > NOISE_FLOOR ? Math.min(1, (level - NOISE_FLOOR) / (1 - NOISE_FLOOR)) : 0
        curEnergy = curEnergy + (gated - curEnergy) * 0.3
        if (level <= NOISE_FLOOR && curEnergy < 0.005) {
          energy = 0
          bars = [...REST_BARS]
          raf = 0
          return
        }
        energy = curEnergy
        const e = gated > 0 ? Math.sqrt(gated) : 0.22 + 0.1 * Math.sin(phase * 0.65)
        curBars = PROFILE.map((weight, i) => {
          const wave = 0.76 + 0.24 * Math.sin(phase + i * 1.15)
          const target = Math.max(0.2, Math.min(1, 0.18 + e * weight * wave * 0.92))
          return curBars[i] + (target - curBars[i]) * 0.45
        })
        bars = curBars
      }
      raf = requestAnimationFrame(tick)
    }
    raf = requestAnimationFrame(tick)
    return () => {
      if (raf) cancelAnimationFrame(raf)
    }
  })

  const clampedCountdown = $derived(Math.max(0, Math.min(1, countdownProgress)))
  const RING_R = 17.4
  const RING_C = 2 * Math.PI * RING_R
  const ringOffset = $derived(RING_C * (1 - clampedCountdown))

  type Tone = { glow: string; hi: string; mid: string; deep: string; core: string; ring: string }
  const TONES: Record<'sapphire' | 'coral' | 'amber' | 'shield', Tone> = {
    sapphire: { glow: '#3b82f6', hi: '#e6f0ff', mid: '#6ea2ff', deep: '#1a56ff', core: '#0a1c5c', ring: '#8db8ff' },
    coral: { glow: '#f43f5e', hi: '#ffe4e8', mid: '#fb7185', deep: '#e11d48', core: '#5c0a20', ring: '#fda4af' },
    amber: { glow: '#f59e0b', hi: '#fff4d6', mid: '#fbbf24', deep: '#d97706', core: '#5a3005', ring: '#fcd34d' },
    shield: { glow: '#f97316', hi: '#ffeedd', mid: '#fb923c', deep: '#f43f5e', core: '#5c0f1c', ring: '#fdba74' },
  }

  const tone = $derived(
    orbState === 'review_pause'
      ? TONES.coral
      : orbState === 'confirm'
        ? TONES.shield
        : orbState === 'yielded'
          ? TONES.amber
          : TONES.sapphire,
  )
  const listenScale = $derived(1 + energy * 0.14)
  const visorLeft = $derived(
    orbState === 'yielded'
      ? '#f59e0b'
      : orbState === 'review_pause'
        ? '#f43f5e'
        : orbState === 'confirm'
          ? '#fb923c'
          : '#4285f4',
  )
  const visorRight = $derived(
    orbState === 'yielded'
      ? '#fbbf24'
      : orbState === 'review_pause'
        ? '#fb7185'
        : orbState === 'confirm'
          ? '#f43f5e'
          : '#34a853',
  )
</script>

<svg
  class="adkcu-orb {orbState}"
  data-testid="adkcu-orb"
  data-state={orbState}
  viewBox="0 0 40 40"
  width={size}
  height={size}
  fill="none"
  aria-hidden="true"
  style:--orb-glow={tone.glow}
>
  <defs>
    <radialGradient id="{uid}-halo" cx="50%" cy="50%" r="50%">
      <stop offset="0%" stop-color={tone.glow} stop-opacity="0.55" />
      <stop offset="55%" stop-color={tone.glow} stop-opacity="0.16" />
      <stop offset="100%" stop-color={tone.glow} stop-opacity="0" />
    </radialGradient>

    <!-- Glass body: light enters top-left, settles deep at the far rim. -->
    <radialGradient id="{uid}-body" cx="36%" cy="30%" r="74%">
      <stop offset="0%" stop-color={tone.hi} />
      <stop offset="20%" stop-color={tone.mid} />
      <stop offset="55%" stop-color={tone.deep} />
      <stop offset="100%" stop-color={tone.core} />
    </radialGradient>

    <!-- Caustic: refracted light pooling at the lower rim, as in real glass. -->
    <radialGradient id="{uid}-caustic" cx="62%" cy="86%" r="46%">
      <stop offset="0%" stop-color={tone.ring} stop-opacity="0.85" />
      <stop offset="60%" stop-color={tone.ring} stop-opacity="0.12" />
      <stop offset="100%" stop-color={tone.ring} stop-opacity="0" />
    </radialGradient>

    <radialGradient id="{uid}-spec" cx="50%" cy="50%" r="50%">
      <stop offset="0%" stop-color="#ffffff" stop-opacity="0.95" />
      <stop offset="100%" stop-color="#ffffff" stop-opacity="0" />
    </radialGradient>

    <linearGradient id="{uid}-rim" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#ffffff" stop-opacity="0.55" />
      <stop offset="45%" stop-color="#ffffff" stop-opacity="0.06" />
      <stop offset="100%" stop-color="#ffffff" stop-opacity="0.24" />
    </linearGradient>

    <linearGradient id="{uid}-arc" x1="0%" y1="0%" x2="100%" y2="0%">
      <stop offset="0%" stop-color={tone.ring} stop-opacity="0" />
      <stop offset="70%" stop-color={tone.ring} stop-opacity="0.7" />
      <stop offset="100%" stop-color="#ffffff" stop-opacity="1" />
    </linearGradient>

    <linearGradient id="{uid}-sweep" x1="0%" y1="0%" x2="100%" y2="0%">
      <stop offset="0%" stop-color="#22d3ee" stop-opacity="0" />
      <stop offset="100%" stop-color="#7dd3fc" stop-opacity="1" />
    </linearGradient>

    <clipPath id="{uid}-clip">
      <circle cx="20" cy="20" r="12.6" />
    </clipPath>
  </defs>

  <circle class="halo" cx="20" cy="20" r="19.5" fill="url(#{uid}-halo)" />

  <g class="body" style:transform={orbState === 'listening' ? `scale(${listenScale})` : undefined}>
    <!-- Obsidian glass medallion tinted subtly by runtime state -->
    <circle cx="20" cy="20" r="13.2" fill="#0b1020" />
    <circle cx="20" cy="20" r="13.2" fill="url(#{uid}-body)" opacity="0.32" />

    <!-- Slow inner current, clipped to the sphere -->
    <g clip-path="url(#{uid}-clip)">
      <g class="current">
        <ellipse cx="15" cy="23" rx="9" ry="4.2" fill={tone.mid} opacity="0.28" />
        <ellipse cx="25" cy="17" rx="7" ry="3.4" fill={tone.hi} opacity="0.14" />
      </g>
      <circle cx="20" cy="20" r="13.2" fill="url(#{uid}-caustic)" opacity="0.55" />
    </g>

    <circle cx="20" cy="20" r="12.8" stroke="url(#{uid}-rim)" stroke-width="0.85" />
    <ellipse
      class="spec"
      cx="15.4"
      cy="12.6"
      rx="4.4"
      ry="1.8"
      transform="rotate(-24 15.4 12.6)"
      fill="url(#{uid}-spec)"
      opacity="0.48"
    />

    <!-- ADK visor capsule (Blue left + Green right, tinted by safety/yield states) -->
    <g class="adk-mark">
      <!-- Dark inner visor fill for crisp icon contrast -->
      <rect x="10.2" y="11.8" width="19.6" height="11.2" rx="5.6" fill="rgba(7, 10, 20, 0.72)" />
      <!-- Left half of ADK pill visor -->
      <path
        d="M 19.6 11.8 H 15.8 A 5.6 5.6 0 0 0 15.8 23.0 H 22.0"
        stroke={visorLeft}
        stroke-width="2.15"
        stroke-linecap="round"
        stroke-linejoin="round"
        fill="none"
      />
      <!-- Right half of ADK pill visor -->
      <path
        d="M 19.4 11.8 H 24.2 A 5.6 5.6 0 0 1 24.2 23.0 H 22.2"
        stroke={visorRight}
        stroke-width="2.15"
        stroke-linecap="round"
        stroke-linejoin="round"
        fill="none"
      />

      <!-- State glyph wrapped inside the ADK visor -->
      {#if orbState === 'listening'}
        <g class="waveform">
          {#each bars as h, i (i)}
            {@const barH = Math.max(2.2, h * 7.2)}
            {@const x = 14.4 + i * 2.8}
            {@const fill = i === 2 ? '#ffffff' : i === 1 || i === 3 ? '#e0f2fe' : '#bae6fd'}
            <rect x={x - 0.8} y={17.4 - barH / 2} width="1.6" height={barH} rx="0.8" {fill} />
          {/each}
        </g>
      {:else if orbState === 'yielded' || orbState === 'review_pause'}
        <!-- Pause bars wrapped cleanly inside the ADK visor -->
        <rect x="17.2" y="14.4" width="1.9" height="6.0" rx="0.9" fill="#ffffff" opacity="0.96" />
        <rect x="20.9" y="14.4" width="1.9" height="6.0" rx="0.9" fill="#ffffff" opacity="0.96" />
      {:else if orbState === 'confirm'}
        <!-- Shield check inside the ADK visor -->
        <path d="M 17.5 17.6 L 19.2 19.3 L 22.8 15.6" stroke="#ffffff" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" />
      {:else if orbState === 'acting'}
        <!-- Bright active ADK eyes -->
        <circle class="spark" cx="16.4" cy="17.4" r="1.65" fill="#ffffff" />
        <circle class="spark" cx="23.6" cy="17.4" r="1.65" fill="#ffffff" />
      {:else}
        <!-- Iconic ADK two-dot visor eyes -->
        <circle cx="16.4" cy="17.4" r="1.55" fill="#6ea2ff" />
        <circle cx="23.6" cy="17.4" r="1.55" fill="#6ea2ff" />
      {/if}

      <!-- ADK lower code brackets `[ < >` in Google Yellow + Red -->
      <path
        d="M 14.4 25.4 H 12.6 V 29.0 H 14.4"
        stroke="#fbbc04"
        stroke-width="1.45"
        stroke-linecap="round"
        stroke-linejoin="round"
        fill="none"
      />
      <path
        d="M 19.4 25.5 L 17.2 27.2 L 19.4 28.9"
        stroke="#ea4335"
        stroke-width="1.45"
        stroke-linecap="round"
        stroke-linejoin="round"
        fill="none"
      />
      <path
        d="M 22.8 25.5 L 25.0 27.2 L 22.8 28.9"
        stroke="#ea4335"
        stroke-width="1.45"
        stroke-linecap="round"
        stroke-linejoin="round"
        fill="none"
      />
    </g>
  </g>

  {#if orbState === 'listening'}
    <circle
      class="listen-ring-outer"
      cx="20"
      cy="20"
      r="17.8"
      stroke="#7dd3fc"
      stroke-width="1.15"
      stroke-opacity={0.38 + energy * 0.42}
    />
    <circle
      class="listen-ring"
      cx="20"
      cy="20"
      r="16.2"
      stroke="#38bdf8"
      stroke-width="1.45"
      stroke-opacity={0.62 + energy * 0.38}
      style:transform="scale({1 + energy * 0.08})"
    />
  {:else if orbState === 'thinking'}
    <g class="orbit">
      <circle
        cx="20"
        cy="20"
        r="16.4"
        stroke="url(#{uid}-arc)"
        stroke-width="1.8"
        stroke-linecap="round"
        stroke-dasharray="30 73.04"
        stroke-dashoffset="30"
      />
      <circle cx="36.4" cy="20" r="1.5" fill="#ffffff" />
    </g>
  {:else if orbState === 'acting'}
    <circle class="pulse" cx="20" cy="20" r="14.5" stroke={tone.ring} stroke-width="1.4" />
    <circle class="pulse late" cx="20" cy="20" r="14.5" stroke={tone.ring} stroke-width="1" />
  {:else if orbState === 'checking'}
    <circle cx="20" cy="20" r="16.4" stroke="rgba(125, 211, 252, 0.18)" stroke-width="1.2" />
    <g class="sweep">
      <circle
        cx="20"
        cy="20"
        r="16.4"
        stroke="url(#{uid}-sweep)"
        stroke-width="1.8"
        stroke-linecap="round"
        stroke-dasharray="38 65.04"
        stroke-dashoffset="38"
      />
    </g>
  {:else if orbState === 'yielded'}
    <circle class="yield-ring" cx="20" cy="20" r="16.4" stroke={tone.ring} stroke-width="1.4" stroke-dasharray="3 3.4" />
  {:else if orbState === 'review_pause'}
    <circle cx="20" cy="20" r={RING_R} stroke="rgba(251, 113, 133, 0.22)" stroke-width="2.2" />
    <circle
      class="countdown-ring"
      cx="20"
      cy="20"
      r={RING_R}
      stroke="#fda4af"
      stroke-width="2.2"
      stroke-linecap="round"
      stroke-dasharray={RING_C}
      stroke-dashoffset={ringOffset}
      transform="rotate(-90 20 20)"
    />
  {:else if orbState === 'confirm'}
    <circle class="confirm-ring" cx="20" cy="20" r="16.6" stroke={tone.ring} stroke-width="1.5" />
  {/if}
</svg>

<style>
  .adkcu-orb {
    display: block;
    flex: none;
    overflow: visible;
  }

  .halo,
  .body,
  .listen-ring,
  .listen-ring-outer,
  .pulse,
  .spark,
  .confirm-ring,
  .yield-ring,
  .orbit,
  .sweep,
  .current {
    transform-origin: 20px 20px;
    transform-box: view-box;
  }

  .body {
    transition: transform 90ms linear;
  }

  .current {
    animation: spin 14s linear infinite;
  }

  /* Pause infinite GPU animations while idle. */
  .idle .current,
  .idle .halo,
  .idle .body {
    animation: none;
  }

  .listening .halo {
    animation: breathe 1.6s ease-in-out infinite;
    filter: brightness(1.25);
  }
  .listening .listen-ring-outer {
    animation: listenRingBreathe 2s ease-in-out infinite;
  }
  .listening .current {
    animation-duration: 6s;
  }

  .orbit {
    animation: spin 1.25s linear infinite;
  }
  .thinking .halo {
    animation: breathe 2.4s ease-in-out infinite;
  }
  .thinking .current {
    animation-duration: 4s;
  }

  .pulse {
    animation: pulse 1.4s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .pulse.late {
    animation-delay: 0.6s;
  }
  .spark {
    animation: spark 1.4s ease-in-out infinite;
  }
  .acting .current {
    animation-duration: 3s;
  }

  .sweep {
    animation: spin 0.95s linear infinite;
  }

  .yield-ring {
    animation: spin 12s linear infinite;
  }

  .review_pause .halo {
    animation: breathe 1s ease-in-out infinite;
  }
  .countdown-ring {
    transition: stroke-dashoffset 80ms linear;
  }

  .confirm .halo {
    animation: breathe 1.4s ease-in-out infinite;
  }
  .confirm-ring {
    animation: ringBeat 1.4s ease-in-out infinite;
  }

  @keyframes breathe {
    0%,
    100% {
      transform: scale(0.9);
      opacity: 0.6;
    }
    50% {
      transform: scale(1.05);
      opacity: 1;
    }
  }

  @keyframes listenRingBreathe {
    0%,
    100% {
      transform: scale(0.96);
      opacity: 0.42;
    }
    50% {
      transform: scale(1.06);
      opacity: 0.92;
    }
  }

  @keyframes pulse {
    0% {
      transform: scale(0.88);
      opacity: 0.9;
    }
    100% {
      transform: scale(1.3);
      opacity: 0;
    }
  }

  @keyframes spark {
    0%,
    100% {
      transform: scale(0.8);
      opacity: 0.75;
    }
    50% {
      transform: scale(1.15);
      opacity: 1;
    }
  }

  @keyframes ringBeat {
    0%,
    100% {
      transform: scale(0.97);
      opacity: 0.7;
    }
    50% {
      transform: scale(1.05);
      opacity: 1;
    }
  }

  @keyframes spin {
    to {
      transform: rotate(360deg);
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .halo,
    .body,
    .listen-ring,
    .listen-ring-outer,
    .current,
    .orbit,
    .pulse,
    .spark,
    .sweep,
    .yield-ring,
    .confirm-ring {
      animation: none !important;
    }
  }
</style>
