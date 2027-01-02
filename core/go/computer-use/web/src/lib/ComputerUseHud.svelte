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
  // Floating obsidian HUD pill (`computer-use.html#/hud`, previewable on the Stage).
  // Draggable with magnetic top-edge snap (top-left, top-center, top-right),
  // an expandable command bar, one stacked card grammar for every notice,
  // a review pause countdown, and a physical-click confirm shield.
  import ArrowUp from '@lucide/svelte/icons/arrow-up'
  import Camera from '@lucide/svelte/icons/camera'
  import Check from '@lucide/svelte/icons/check'
  import Clock from '@lucide/svelte/icons/clock'
  import Copy from '@lucide/svelte/icons/copy'
  import Maximize2 from '@lucide/svelte/icons/maximize-2'
  import Mic from '@lucide/svelte/icons/mic'
  import MicOff from '@lucide/svelte/icons/mic-off'
  import MessageSquare from '@lucide/svelte/icons/message-square'
  import Minimize2 from '@lucide/svelte/icons/minimize-2'
  import Pause from '@lucide/svelte/icons/pause'
  import ShieldAlert from '@lucide/svelte/icons/shield-alert'
  import SlidersHorizontal from '@lucide/svelte/icons/sliders-horizontal'
  import Sparkles from '@lucide/svelte/icons/sparkles'
  import Square from '@lucide/svelte/icons/square'
  import TriangleAlert from '@lucide/svelte/icons/triangle-alert'
  import X from '@lucide/svelte/icons/x'
  import { tick } from 'svelte'
  import ComputerUseOrb from './ComputerUseOrb.svelte'
  import { isNativeBridge, computerUse, postBridgeMessage } from './client.svelte'
  import { BRAND_NAME, DEFAULT_SETTINGS, type ComputerUseOrbState } from './protocol'
  import {
    AMBIENT_BADGE_TTL_MS,
    BARGE_IN_FLASH_MS,
    deriveStatusLabel,
    isActiveMicListening,
    isPendingSafetyLocallyExpired,
    LIVE_ACTION_TTL_MS,
    OPTIMISTIC_PLANNING_MS,
    PROGRESS_PULSE_TTL_MS,
    safetyTargetPreview,
    splitStreamWords,
  } from './state'
  import { ensureContrastingForeground, parseSafeInlineTokens } from './text_format'
  import {
    loadStartersDismissed,
    saveStartersDismissed,
    shouldShowStarterCard,
    STARTER_SCENARIOS,
    type StarterScenario,
  } from './starters'

  type SnapAnchor = 'top-left' | 'top-center' | 'top-right'

  let {
    standalone = false,
    embedded = false,
  }: {
    standalone?: boolean
    embedded?: boolean
  } = $props()

  // Single margin reported with resize (HudPanel.swift adds outer padding).
  const EDGE = 16
  const CLIP_TOAST_MS = 5_000
  const BANNER_FADE_MS = 350
  const CONFIRM_EXPIRY_MS = 25_000
  let trackedBannerKey = ''
  let trackedBannerSeenAt = 0

  let rootEl = $state<HTMLElement>()
  let stackEl = $state<HTMLElement>()
  let pillEl = $state<HTMLElement>()
  let transcriptEl = $state<HTMLElement>()
  let inputEl = $state<HTMLInputElement>()
  let allowBtnEl = $state<HTMLButtonElement>()

  let snapAnchor = $state<SnapAnchor>('top-right')
  let dragging = $state(false)
  let stretching = $state(false)
  let dragOffsetX = $state(0)
  let dragOffsetY = $state(0)
  let dragStartClientX = 0
  let dragStartClientY = 0

  let composerOpen = $state(false)
  let draft = $state('')
  let startersDismissed = $state(loadStartersDismissed())
  let nowMs = $state(Date.now())
  let dismissedCaptionId = $state('')
  let copiedMsgId = $state('')
  let captionHovered = $state(false)
  let captionHoverStartMs = 0
  let captionPausedMs = $state(0)
  let captionHoverTargetId = ''

  const isMac =
    typeof navigator !== 'undefined' && /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent)
  const native = $derived(standalone && isNativeBridge('hud'))
  const observerHud = $derived(standalone && !native)
  const windowMode = $derived(computerUse.hudDisplayMode === 'window')
  const dockEdge = $derived<'bottom' | 'top'>(native && !windowMode ? computerUse.hudDockEdge : 'top')
  const effectiveSnapAnchor = $derived<SnapAnchor>(
    windowMode
      ? 'top-center'
      : native
        ? computerUse.hudDockAlign === 'left'
          ? 'top-left'
          : computerUse.hudDockAlign === 'center'
            ? 'top-center'
            : 'top-right'
        : snapAnchor,
  )
  const s = $derived(computerUse.state)
  const orbState = $derived(computerUse.orbState)
  const statusLabel = $derived(deriveStatusLabel(s, nowMs))
  const rawBanner = $derived(s.overlays.banner)
  // Track banner arrival on the local clock so server-vs-Mac clock skew never expires banners early.
  const bannerReceivedAtMs = $derived.by(() => {
    const b = rawBanner
    if (!b || !b.text) {
      trackedBannerKey = ''
      trackedBannerSeenAt = 0
      return null
    }
    const key = `${b.text}\0${b.updated_at ?? ''}\0${b.ttl_s ?? ''}`
    if (key !== trackedBannerKey) {
      trackedBannerKey = key
      trackedBannerSeenAt = Date.now()
    }
    return trackedBannerSeenAt
  })
  const bannerExpiresAtMs = $derived.by(() => {
    const b = rawBanner
    if (!b || !b.text || bannerReceivedAtMs === null) return null
    if (!b.ttl_s || !Number.isFinite(b.ttl_s) || b.ttl_s <= 0) return null
    return bannerReceivedAtMs + b.ttl_s * 1000
  })
  const banner = $derived.by(() => {
    const b = rawBanner
    if (!b || !b.text) return null
    if (bannerExpiresAtMs !== null && nowMs >= bannerExpiresAtMs) return null
    if (windowMode) {
      // Window Mode already shows assistant replies in the chat log; skip the duplicate toast below the composer.
      const bText = b.text.trim()
      for (let i = s.transcript.length - 1; i >= Math.max(0, s.transcript.length - 4); i--) {
        const entry = s.transcript[i]
        if (isAssistantRole(entry.role) && entry.text.trim() === bText) {
          return null
        }
      }
    }
    return b
  })
  const isBannerFading = $derived(
    banner !== null && bannerExpiresAtMs !== null && bannerExpiresAtMs - nowMs <= BANNER_FADE_MS,
  )
  const pendingSafety = $derived(s.pendingSafety)
  const isReviewPause = $derived(pendingSafety?.verdict.tier === 'review_pause')
  const isConfirm = $derived(pendingSafety?.verdict.tier === 'confirm_required')
  const targetPreview = $derived(isConfirm ? safetyTargetPreview(pendingSafety?.verdict) : null)
  const decisionsModel = $derived(s.settings.decisions_model || 'gemini-decision-2')
  const openKeys = $derived.by(() => {
    const raw = s.settings.shortcut
    if ((native || isMac) && (!raw || raw === DEFAULT_SETTINGS.shortcut)) {
      return formatKeys('Alt+Space')
    }
    return formatKeys(raw)
  })
  const micHintKeys = $derived(s.sessionActive ? '⌘D' : undefined)
  const micTooltip = $derived(
    s.micStarting
      ? 'Starting mic...'
      : s.micActive
        ? micHintKeys
          ? `End voice (${micHintKeys})`
          : 'End voice'
        : micHintKeys
          ? `Talk to ${BRAND_NAME} (${micHintKeys})`
          : `Talk to ${BRAND_NAME}`,
  )
  const showStop = $derived(
    s.sessionActive || s.micActive || s.micStarting || s.mode === 'acting' || !!pendingSafety,
  )
  const showStarterCard = $derived(
    shouldShowStarterCard(s, startersDismissed, standalone, embedded, native),
  )
  const needsCredentials = $derived(standalone && Boolean(s.backendInfo && !s.backendInfo.configured))

  function dismissStarters() {
    if (!startersDismissed) {
      startersDismissed = true
      saveStartersDismissed()
    }
    if (!s.settings.starters_dismissed) {
      void computerUse.updateSettings({ starters_dismissed: true })
    }
  }

  function runStarter(scenario: StarterScenario) {
    dismissStarters()
    computerUse.sendMessage(scenario.prompt)
  }

  // Persist dismissal automatically once the user sends their first turn or the agent acts.
  $effect(() => {
    if (!standalone || embedded || !native || startersDismissed || s.settings.starters_dismissed) return
    if (s.transcript.length > 0 || s.thinking || s.mode === 'acting') {
      dismissStarters()
    }
  })
  const showReadyKeys = $derived(
    !needsCredentials && !s.sessionActive && !s.micStarting && !s.reconnecting && orbState === 'idle' && !!openKeys,
  )
  const isBargeInFlash = $derived(s.bargeInFlashTs > 0 && nowMs - s.bargeInFlashTs < BARGE_IN_FLASH_MS)
  const hasFreshActionTicker = $derived(
    Boolean(s.liveActionLabel) && s.liveActionAt > 0 && nowMs - s.liveActionAt < LIVE_ACTION_TTL_MS,
  )
  const hasFreshProgressPulse = $derived(
    (s.thinking || s.mode === 'acting' || s.optimisticPendingAt !== null) &&
      Boolean(s.progressLabel) &&
      s.progressAt > 0 &&
      nowMs - s.progressAt < PROGRESS_PULSE_TTL_MS,
  )
  const activeProgressStep = $derived(
    !pendingSafety &&
      !s.yielded &&
      (s.thinking || s.mode === 'acting' || s.optimisticPendingAt !== null) &&
      s.progressStep >= 2
      ? s.progressStep
      : 0,
  )
  const wakeWordListening = $derived(
    s.sessionActive &&
      s.micActive &&
      !s.micStarting &&
      !s.reconnecting &&
      !s.thinking &&
      s.optimisticPendingAt === null &&
      !s.checkingSafety &&
      !s.yielded &&
      !pendingSafety &&
      !isBargeInFlash &&
      !hasFreshActionTicker &&
      !hasFreshProgressPulse &&
      !s.statusText &&
      (s.mode === 'observing' || s.mode === 'idle') &&
      s.settings.voice_activation === 'wake_word' &&
      !s.settings.push_to_talk,
  )
  const isWakeStandby = $derived(wakeWordListening && !s.wakeAwake)
  const isWakeAwake = $derived(wakeWordListening && s.wakeAwake)
  const isActiveListening = $derived(isActiveMicListening(s, orbState))
  const orbDisplayState = $derived<ComputerUseOrbState>(
    orbState === 'listening' && !isActiveListening ? 'idle' : orbState,
  )
  const micEnergy = $derived(
    isActiveListening ? Math.min(1, Math.sqrt(Math.max(0, computerUse.audioLevel))) : 0,
  )
  const LISTEN_EQ_WEIGHTS = [0.46, 0.78, 1.0, 0.74, 0.42] as const
  const MIN_EQ_WEIGHTS = [0.64, 1.0, 0.64] as const
  const displayLabel = $derived(
    isBargeInFlash
      ? 'Interrupted — listening'
      : orbState === 'yielded'
        ? 'Paused for your cursor'
        : s.reconnecting
          ? 'Reconnecting...'
          : s.micStarting
            ? 'Starting mic...'
            : needsCredentials && !s.sessionActive && orbState === 'idle'
              ? 'Credentials needed'
              : isWakeStandby
                ? `Say "${s.settings.wake_word || 'Hey ADK'}"`
                : isWakeAwake
                  ? 'Listening…'
                  : statusLabel,
  )
  const activePartialUserTranscript = $derived.by(() => {
    if (isBargeInFlash || pendingSafety || orbState === 'yielded' || s.reconnecting) return null
    const latest = s.transcript[s.transcript.length - 1]
    if (!latest || latest.role !== 'user' || latest.final) return null
    if (!latest.text.trim()) return null
    return latest
  })
  const partialPillWords = $derived.by(() => {
    if (!activePartialUserTranscript) return { truncated: false, items: [] as { key: number; word: string }[] }
    const all = splitStreamWords(activePartialUserTranscript.text.trim())
    const maxChars = windowMode ? 52 : 24
    // Handle long unspaced text (e.g., CJK) by showing the trailing characters cleanly.
    if (all.length === 1 && all[0].length > maxChars) {
      return {
        truncated: true,
        items: [{ key: 0, word: all[0].slice(-maxChars) }],
      }
    }
    let len = 0
    let start = all.length
    for (let i = all.length - 1; i >= 0; i--) {
      const nextLen = len + all[i].length
      if (start < all.length && nextLen > maxChars) break
      len = nextLen
      start = i
    }
    return {
      truncated: start > 0,
      items: all.slice(start).map((word, offset) => ({ key: start + offset, word })),
    }
  })
  const overlayItemCount = $derived(s.overlays.annotations.length + s.overlays.cards.length)

  function clearAllOverlays() {
    const ids = [
      ...s.overlays.annotations.map((a) => a.id),
      ...s.overlays.cards.map((c) => c.id),
    ]
    if (ids.length > 0) {
      computerUse.dismissOverlay(ids)
    }
  }

  function isLongReplyText(text: string): boolean {
    const trimmed = text.trim()
    return trimmed.length > 72 || trimmed.includes('\n')
  }

  function isAssistantRole(role: string): boolean {
    return role === 'computer_use' || role === 'assistant'
  }

  function onCaptionMouseEnter(id: string) {
    if (captionHoverTargetId !== id) {
      captionHoverTargetId = id
      captionPausedMs = 0
    }
    captionHovered = true
    captionHoverStartMs = Date.now()
  }

  function onCaptionMouseLeave() {
    if (captionHovered && captionHoverStartMs > 0) {
      captionPausedMs += Math.max(0, Date.now() - captionHoverStartMs)
    }
    captionHovered = false
    captionHoverStartMs = 0
  }

  // Live caption of the latest spoken/typed turn in Pill Mode so the user gets
  // immediate confirmation; assistant replies honor settings.overlay_fade_s
  // (<= 0 stays visible until dismissed/superseded) and pause auto-fade on hover.
  const liveCaption = $derived.by(() => {
    if (windowMode) return null
    const latest = s.transcript[s.transcript.length - 1]
    if (!latest || !latest.text.trim()) return null
    // Partial user speech streams inline inside the pill — never duplicate it below in liveCaption.
    if (activePartialUserTranscript && latest.id === activePartialUserTranscript.id) return null
    if (banner && banner.text) {
      const sameText = banner.text.trim() === latest.text.trim()
      // Compare both on the local Date.now() clock so remote server clock skew never hides a newer reply.
      const bannerIsOlder = bannerReceivedAtMs !== null && latest.ts > bannerReceivedAtMs
      if (sameText || !bannerIsOlder) return null
    }
    if (dismissedCaptionId === latest.id) return null
    const isLong = isLongReplyText(latest.text)
    const assistant = isAssistantRole(latest.role)
    let ttlMs: number
    if (assistant) {
      const fadeS =
        typeof s.settings.overlay_fade_s === 'number' && Number.isFinite(s.settings.overlay_fade_s)
          ? s.settings.overlay_fade_s
          : DEFAULT_SETTINGS.overlay_fade_s
      ttlMs = fadeS <= 0 ? Number.POSITIVE_INFINITY : Math.max(fadeS * 1000, isLong ? 30_000 : 15_000)
    } else {
      ttlMs = 12_000
    }
    if (!captionHovered && Number.isFinite(ttlMs)) {
      const paused = captionHoverTargetId === latest.id ? captionPausedMs : 0
      if (nowMs - latest.ts - paused > ttlMs) return null
    }
    return latest
  })
  const liveCaptionIsLong = $derived(Boolean(liveCaption && isLongReplyText(liveCaption.text)))
  const liveCaptionIsAssistant = $derived(Boolean(liveCaption && isAssistantRole(liveCaption.role)))

  // Reset hover pause bookkeeping whenever a new caption supersedes the previous one.
  $effect(() => {
    const id = liveCaption?.id ?? ''
    if (captionHoverTargetId && captionHoverTargetId !== id) {
      captionHoverTargetId = ''
      captionHovered = false
      captionHoverStartMs = 0
      captionPausedMs = 0
    }
  })

  // Persistent 2px progress hairline: shows calm ACC-azure traveling shimmer while
  // thinking/routing (`stepTotal == 0`) and seamlessly morphs to exact step fill
  // (`stepCurrent / stepTotal`) as soon as multi-step progress begins.
  const activeFunnelBadge = $derived(s.funnelBadge)
  const stepCurrent = $derived(activeFunnelBadge?.stepIndex ?? 0)
  const stepTotal = $derived(activeFunnelBadge?.totalSteps ?? 0)
  const funnelProgressFraction = $derived.by(() => {
    if (stepTotal > 0 && stepCurrent > 0) {
      return Math.max(0.08, Math.min(1, stepCurrent / stepTotal))
    }
    return null
  })
  const showProgressHairline = $derived(
    !pendingSafety &&
      (Boolean(activeFunnelBadge) ||
        s.thinking ||
        s.optimisticPendingAt !== null ||
        s.mode === 'acting' ||
        s.checkingSafety ||
        s.reconnecting ||
        s.micStarting),
  )
  const funnelReadoutText = $derived.by(() => {
    const b = activeFunnelBadge
    if (!b) return ''
    if (b.stepIndex > 0 && b.totalSteps > 0) {
      return b.summary ? `${b.stepIndex}/${b.totalSteps} · ${b.summary}` : `${b.stepIndex}/${b.totalSteps}`
    }
    return b.summary ? `${b.label} · ${b.summary}` : b.label
  })

  // Subtle indicator when the voice router classifies speech as ambient noise (auto-fades after 4s).
  const activeAmbientBadge = $derived.by(() => {
    const b = s.ambientBadge
    if (!b) return null
    if (nowMs - b.ts >= AMBIENT_BADGE_TTL_MS) return null
    return b
  })

  // Schedule exact wakeups for the response banner's 350ms fade-out and TTL expiry
  // using Date.now() so reactive nowMs ticks do not tear down the timer.
  $effect(() => {
    const exp = bannerExpiresAtMs
    if (exp === null) return
    let timer: ReturnType<typeof setTimeout> | undefined
    const schedule = () => {
      const now = Date.now()
      if (now >= exp) {
        nowMs = now
        return
      }
      const fadeAt = exp - BANNER_FADE_MS
      const nextWake = fadeAt > now ? fadeAt : exp
      const delay = Math.max(0, Math.ceil(nextWake - now) + 15)
      timer = setTimeout(() => {
        nowMs = Date.now()
        if (Date.now() < exp) schedule()
      }, delay)
    }
    schedule()
    return () => clearTimeout(timer)
  })

  // Live clock for session timer (1000ms), review-pause countdown ring (100ms),
  // Thinking->Planning phase progression (250ms while < 1.2s), confirm expiry, and live caption auto-hide.
  $effect(() => {
    const needsFastTick = isReviewPause
    const phaseAnchor = s.turnStartedAt ?? s.optimisticPendingAt
    const needsPhaseTick =
      !needsFastTick &&
      (s.thinking || s.optimisticPendingAt !== null) &&
      phaseAnchor !== null &&
      Date.now() - phaseAnchor < OPTIMISTIC_PLANNING_MS + 300
    const hasFreshActionTicker =
      Boolean(s.liveActionLabel) && s.liveActionAt > 0 && Date.now() - s.liveActionAt < LIVE_ACTION_TTL_MS
    const hasFreshProgress =
      Boolean(s.progressLabel) && s.progressAt > 0 && Date.now() - s.progressAt < PROGRESS_PULSE_TTL_MS
    const needsTick =
      needsFastTick ||
      needsPhaseTick ||
      isConfirm ||
      (s.sessionActive && s.startedAt !== null) ||
      Boolean(liveCaption) ||
      Boolean(activeAmbientBadge) ||
      hasFreshActionTicker ||
      hasFreshProgress ||
      isBargeInFlash
    if (!needsTick) return
    nowMs = Date.now()
    const timer = setInterval(
      () => {
        nowMs = Date.now()
      },
      needsFastTick ? 100 : needsPhaseTick ? 250 : 1000,
    )
    return () => clearInterval(timer)
  })

  const confirmRemainingS = $derived.by(() => {
    if (!isConfirm || !pendingSafety) return 0
    const elapsedMs = Math.max(0, nowMs - pendingSafety.receivedAt)
    return Math.max(0, Math.ceil((CONFIRM_EXPIRY_MS - elapsedMs) / 1000))
  })

  // Auto-dismiss locally past server expiry (27s for confirm, countdown_s + 2s for review pause)
  // so a safety gate can never hang forever if a safety_resolved frame drops.
  let autoDismissedSafetyId = ''
  $effect(() => {
    if (computerUse.demoMode !== 'live' || !pendingSafety || (!isConfirm && !isReviewPause)) {
      autoDismissedSafetyId = ''
      return
    }
    const actionId = pendingSafety.verdict.action_id
    if (
      isPendingSafetyLocallyExpired(pendingSafety, s.settings.review_pause_s, nowMs) &&
      autoDismissedSafetyId !== actionId
    ) {
      autoDismissedSafetyId = actionId
      if (isConfirm) {
        computerUse.expirePendingConfirm(actionId)
      } else {
        computerUse.expirePendingReviewPause(actionId)
      }
    }
  })

  const timerText = $derived.by(() => {
    if (!s.sessionActive || s.startedAt === null) return ''
    const totalSec = Math.max(0, Math.floor((nowMs - s.startedAt) / 1000))
    const mm = String(Math.floor(totalSec / 60)).padStart(2, '0')
    const ss = String(totalSec % 60).padStart(2, '0')
    return `${mm}:${ss}`
  })

  const reviewTotalS = $derived(
    isReviewPause ? Math.max(0.5, pendingSafety?.verdict.countdown_s || s.settings.review_pause_s || 3.0) : 3.0,
  )
  const reviewRemainingS = $derived.by(() => {
    if (!isReviewPause || !pendingSafety) return 0
    const elapsedS = Math.max(0, (nowMs - pendingSafety.receivedAt) / 1000)
    return Math.max(0, reviewTotalS - elapsedS)
  })
  const reviewProgress = $derived(isReviewPause ? Math.max(0, Math.min(1, reviewRemainingS / reviewTotalS)) : 1)

  // The server's stock slate tint reads as off-palette; render it as obsidian glass instead.
  const STOCK_BG = new Set(['rgba(15, 23, 42, 0.88)', 'rgba(15, 23, 42, 0.92)', 'rgba(15, 23, 42, 0.94)'])
  const toastBg = $derived.by(() => {
    const raw = (banner?.bg_color || s.settings.text_bg || '').trim()
    return !raw || STOCK_BG.has(raw) ? 'rgba(13, 15, 21, 0.97)' : raw
  })
  const toastFg = $derived(ensureContrastingForeground(toastBg, banner?.fg_color || s.settings.text_fg || '#f2f4f8'))

  const topRiskProb = $derived.by(() => {
    const probs = pendingSafety?.verdict.probabilities
    if (!probs) return null
    const val = probs[pendingSafety.verdict.tier] ?? probs.confirm_required ?? probs.review_pause
    return typeof val === 'number' && Number.isFinite(val) ? Math.round(val * 100) : null
  })

  function formatKeys(raw: string | undefined): string {
    const glyphs: Record<string, string> = {
      ctrl: '⌃',
      control: '⌃',
      alt: '⌥',
      option: '⌥',
      opt: '⌥',
      cmd: '⌘',
      command: '⌘',
      meta: '⌘',
      super: '⌘',
      shift: '⇧',
    }
    return (raw ?? '')
      .split('+')
      .map((p) => p.trim())
      .filter(Boolean)
      .map((p) => glyphs[p.toLowerCase()] ?? (p.length === 1 ? p.toUpperCase() : p))
      .join('')
  }

  function openComposer() {
    if (observerHud) return
    composerOpen = true
    postBridgeMessage('hud', { composerFocused: true })
    void tick().then(() => {
      inputEl?.focus()
      setTimeout(() => inputEl?.focus(), 40)
    })
  }

  function closeComposer() {
    composerOpen = false
    postBridgeMessage('hud', { composerFocused: false })
  }

  function onComposerFocus() {
    postBridgeMessage('hud', { composerFocused: true })
  }

  function onComposerBlur() {
    postBridgeMessage('hud', { composerFocused: false })
  }

  function onComposerKeydown(e: KeyboardEvent) {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault()
      submitDraft()
      return
    }
    if (e.key === 'Escape') {
      // Esc clears draft without firing kill switch.
      e.preventDefault()
      e.stopPropagation()
      if (draft.length > 0) {
        draft = ''
      } else {
        closeComposer()
      }
    }
  }

  function submitDraft() {
    if (!draft.trim()) return
    computerUse.sendMessage(draft)
    draft = ''
    // Blur immediately after sending so the native panel can auto-park and click
    // UI behind the window without refusing focus.
    inputEl?.blur()
    postBridgeMessage('hud', { composerFocused: false })
  }

  function toggleDisplayMode() {
    if (native) {
      postBridgeMessage('hud', { action: 'toggleWindowMode' })
      return
    }
    computerUse.hudDisplayMode = windowMode ? 'pill' : 'window'
  }

  function copyTranscriptText(id: string, text: string) {
    if (typeof navigator !== 'undefined' && navigator.clipboard) {
      void navigator.clipboard.writeText(text)
    }
    copiedMsgId = id
    setTimeout(() => {
      if (copiedMsgId === id) copiedMsgId = ''
    }, 1200)
  }

  const showThinkingPhase = $derived(
    !pendingSafety && (s.thinking || s.optimisticPendingAt !== null || s.mode === 'acting'),
  )

  // Narrow primitive key so 1 Hz session_timer frames do not re-trigger transcript auto-scroll.
  // Include showThinkingPhase and entry.final because mounting .wt-thinking (~47px with gap)
  // without scrolling previously pushed the container past the 40px near-bottom threshold and
  // silently disengaged auto-scroll for all subsequent messages.
  const lastTranscriptKey = $derived.by(() => {
    const count = s.transcript.length
    const last = count > 0 ? s.transcript[count - 1] : null
    const ambientTs = activeAmbientBadge?.ts ?? 0
    return `${count}:${last?.id ?? ''}:${last?.final ? 1 : 0}:${last?.text.length ?? 0}:${ambientTs}:${showThinkingPhase ? 1 : 0}:${pendingSafety ? 1 : 0}`
  })

  // Auto-scroll Window Mode transcript when content or container size changes, as long as
  // the user is pinned near the bottom (<= 40px), on initial mount, or on a new user turn.
  let lastScrolledTranscriptEl: HTMLElement | undefined
  let lastScrolledUserId = ''
  let stickToBottom = true
  let scrollRafId: number | null = null

  function isNearBottom(el: HTMLElement): boolean {
    return el.scrollHeight - el.scrollTop - el.clientHeight <= 40
  }

  function cancelPendingScrollRaf() {
    if (scrollRafId !== null && typeof cancelAnimationFrame !== 'undefined') {
      cancelAnimationFrame(scrollRafId)
      scrollRafId = null
    }
  }

  function handleTranscriptScroll() {
    const el = transcriptEl
    if (!el) return
    stickToBottom = isNearBottom(el)
  }

  function scheduleScrollToBottom(el: HTMLElement) {
    cancelPendingScrollRaf()
    void tick().then(() => {
      if (transcriptEl !== el) return
      el.scrollTop = el.scrollHeight
      if (typeof requestAnimationFrame !== 'undefined') {
        scrollRafId = requestAnimationFrame(() => {
          scrollRafId = null
          if (transcriptEl === el && stickToBottom) {
            el.scrollTop = el.scrollHeight
          }
        })
      }
    })
  }

  $effect.pre(() => {
    if (!windowMode || !transcriptEl) {
      lastScrolledTranscriptEl = undefined
      lastScrolledUserId = ''
      stickToBottom = true
      return
    }
    void lastTranscriptKey
    const el = transcriptEl
    const isInitialMount = lastScrolledTranscriptEl !== el
    lastScrolledTranscriptEl = el
    const last = s.transcript.length > 0 ? s.transcript[s.transcript.length - 1] : null
    const isNewUserMessage = last?.role === 'user' && last.id !== lastScrolledUserId
    if (last?.role === 'user') lastScrolledUserId = last.id
    if (isInitialMount || isNewUserMessage) {
      stickToBottom = true
    } else if (!stickToBottom) {
      stickToBottom = isNearBottom(el)
    }
    if (!stickToBottom) return
    scheduleScrollToBottom(el)
  })

  // Keep pinned to the bottom when Window Mode is resized or a banner shrinks transcript height.
  $effect(() => {
    if (!windowMode || !transcriptEl || typeof ResizeObserver === 'undefined') return
    const el = transcriptEl
    const ro = new ResizeObserver(() => {
      if (stickToBottom) {
        el.scrollTop = el.scrollHeight
      }
    })
    ro.observe(el)
    return () => {
      ro.disconnect()
      cancelPendingScrollRaf()
    }
  })

  function handleOrbCollapse() {
    composerOpen = false
    if (windowMode) {
      toggleDisplayMode()
      if (!native) {
        computerUse.hudMinimized = true
      }
      return
    }
    computerUse.hudMinimized = true
  }

  function handleMinimize() {
    if (native) {
      postBridgeMessage('hud', { action: 'minimize' })
      return
    }
    composerOpen = false
    computerUse.hudMinimized = true
  }

  function handleReviewCancel(actionId: string) {
    if (!native) return
    computerUse.decideSafety(actionId, 'cancel')
  }

  function handleReviewSkip(actionId: string) {
    if (!native) return
    computerUse.decideSafety(actionId, 'proceed', true)
  }

  function onPillStretchDown(e: PointerEvent) {
    if (windowMode) return
    e.preventDefault()
    e.stopPropagation()
    stretching = true
    ;(e.currentTarget as HTMLElement).setPointerCapture?.(e.pointerId)
    if (standalone && isNativeBridge('hud')) {
      postBridgeMessage('hud', {
        pillStretch: { phase: 'start', direction: dockEdge === 'bottom' ? 'up' : 'down' },
      })
    } else {
      computerUse.hudDisplayMode = 'window'
    }
  }

  function onPillStretchMove(e: PointerEvent) {
    if (!stretching) return
    e.preventDefault()
    if (standalone && isNativeBridge('hud')) {
      postBridgeMessage('hud', { pillStretch: { phase: 'move' } })
    }
  }

  function onPillStretchUp(e: PointerEvent) {
    if (!stretching) return
    stretching = false
    ;(e.currentTarget as HTMLElement).releasePointerCapture?.(e.pointerId)
    if (standalone && isNativeBridge('hud')) {
      postBridgeMessage('hud', { pillStretch: { phase: 'end' } })
    }
  }

  // Draggable pill with magnetic snap to top-left / top-center / top-right.
  function onPillPointerDown(e: PointerEvent) {
    const target = e.target as HTMLElement | null
    if (target?.closest('button, input, textarea, [data-no-drag="true"]')) return
    e.preventDefault()
    dragging = true
    dragStartClientX = e.clientX
    dragStartClientY = e.clientY
    dragOffsetX = 0
    dragOffsetY = 0
    ;(e.currentTarget as HTMLElement).setPointerCapture?.(e.pointerId)
    if (standalone && isNativeBridge('hud')) {
      postBridgeMessage('hud', { hudDrag: { phase: 'start' } })
    }
  }

  function onPillPointerMove(e: PointerEvent) {
    if (!dragging) return
    if (standalone && isNativeBridge('hud')) {
      postBridgeMessage('hud', { hudDrag: { phase: 'move' } })
      return
    }
    dragOffsetX = e.clientX - dragStartClientX
    dragOffsetY = Math.max(-12, Math.min(80, e.clientY - dragStartClientY))
  }

  function onPillPointerUp(e: PointerEvent) {
    if (!dragging) return
    dragging = false
    ;(e.currentTarget as HTMLElement).releasePointerCapture?.(e.pointerId)
    if (standalone && isNativeBridge('hud')) {
      postBridgeMessage('hud', { hudDrag: { phase: 'end' } })
      return
    }
    const containerW = rootEl?.getBoundingClientRect().width || window.innerWidth || 1000
    const containerLeft = rootEl?.getBoundingClientRect().left || 0
    const rel = (e.clientX - containerLeft) / Math.max(1, containerW)
    snapAnchor = rel < 0.33 ? 'top-left' : rel > 0.67 ? 'top-right' : 'top-center'
    dragOffsetX = 0
    dragOffsetY = 0
  }

  // Report the physical-click target rect of the Confirm Required "Allow once" button.
  function reportConfirmRect() {
    if (!standalone || !isConfirm || !pendingSafety || !allowBtnEl) return
    const confirmId = pendingSafety.verdict.action_id
    const r = allowBtnEl.getBoundingClientRect()
    if (r.width > 0 && r.height > 0) {
      postBridgeMessage('hud', {
        confirmRect: { confirmId, x: r.x, y: r.y, width: r.width, height: r.height },
      })
    }
  }

  $effect(() => {
    if (!standalone) return
    if (isConfirm && pendingSafety && allowBtnEl) {
      void pendingSafety.verdict.action_id
      void tick().then(reportConfirmRect)
      const timer = setInterval(reportConfirmRect, 500)
      return () => clearInterval(timer)
    } else {
      postBridgeMessage('hud', { confirmRect: { clear: true } })
    }
  })

  // The native panel recenters the stack when it resizes, so hit-rects and the Allow rect move with it.
  $effect(() => {
    if (!standalone) return
    const onResize = () => {
      reportHudHitRects()
      reportConfirmRect()
    }
    window.addEventListener('resize', onResize)
    return () => window.removeEventListener('resize', onResize)
  })

  // Standalone native WKWebView bridge: signal ready once on mount.
  $effect(() => {
    if (!standalone) return
    postBridgeMessage('hud', { ready: true })
  })

  // Report interactive hit-rects (buttons/cards only — NEVER caption text) so the
  // native macOS HUD panel stays click-through (`ignoresMouseEvents = true`) over
  // transparent regions and floating captions, only catching mouse events on controls.
  function reportHudHitRects() {
    if (!standalone || !rootEl) return
    const nodes = rootEl.querySelectorAll<HTMLElement>('[data-adkcu-hit="true"]')
    const rects: Array<{ x: number; y: number; width: number; height: number }> = []
    for (const el of nodes) {
      const r = el.getBoundingClientRect()
      if (r.width > 0 && r.height > 0) {
        rects.push({ x: r.x, y: r.y, width: r.width, height: r.height })
      }
    }
    postBridgeMessage('hud', { hitRects: rects })
  }

  // Report untransformed layout dimensions immediately via ResizeObserver so the
  // native panel resizes in <16ms without 500ms polling or hkIn scale(0.98) clipping.
  // Skipped in Window Mode so the user controls window dimensions freely via macOS 8-edge resize.
  $effect(() => {
    if (!standalone || windowMode) return
    const el = stackEl
    if (!el) return
    const pill = pillEl
    let lastW = 0
    let lastH = 0
    const reportSize = () => {
      const width = el.offsetWidth
      const height = el.offsetHeight
      if (width > 0 && height > 0) {
        const w = Math.ceil(width + EDGE * 2)
        const h = Math.ceil(height + EDGE * 2)
        if (w >= 64 && h >= 40 && (w !== lastW || h !== lastH)) {
          lastW = w
          lastH = h
          postBridgeMessage('hud', { resize: { width: w, height: h } })
        }
      }
      reportHudHitRects()
      if (isConfirm && pendingSafety) {
        reportConfirmRect()
      }
    }
    void tick().then(reportSize)
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(reportSize)
    ro.observe(el)
    if (pill) ro.observe(pill)
    return () => ro.disconnect()
  })

  // Narrow primitive key so 1 Hz session_timer frames do not re-measure and post hit-rects.
  const hudHitRectKey = $derived.by(() => {
    const noticeIds = s.hostNotices.map((n) => n.id).join(',')
    return [
      computerUse.hudMinimized ? '1' : '0',
      windowMode ? 'w' : 'p',
      composerOpen ? '1' : '0',
      pendingSafety ? `${pendingSafety.verdict.action_id}:${pendingSafety.verdict.tier}` : '',
      liveCaption?.id ?? '',
      banner ? '1' : '0',
      s.sessionNotice?.kind ?? '',
      s.error ? '1' : '0',
      needsCredentials ? '1' : '0',
      observerHud ? '1' : '0',
      showStarterCard ? '1' : '0',
      noticeIds,
      s.clipToast?.ts ?? 0,
      overlayItemCount,
      activeFunnelBadge ? `${activeFunnelBadge.label}:${activeFunnelBadge.summary}` : '',
      displayLabel,
      activeProgressStep,
      showStop ? '1' : '0',
      orbState === 'yielded' ? '1' : '0',
      s.settings.dry_run ? '1' : '0',
      isActiveListening ? '1' : '0',
      activePartialUserTranscript ? '1' : '0',
      activeAmbientBadge ? '1' : '0',
      timerText ? '1' : '0',
    ].join('|')
  })

  // Keep interactive hit-rects synchronized only when visible cards, pill state, or expanded mode change.
  $effect(() => {
    if (!standalone) return
    void hudHitRectKey
    void tick().then(() => {
      reportHudHitRects()
    })
  })

  // Auto-dismiss saved clip toast after 5 seconds.
  $effect(() => {
    const ts = s.clipToast?.ts
    if (!ts) return
    const timer = setTimeout(() => {
      computerUse.dismissClipToast()
    }, CLIP_TOAST_MS)
    return () => clearTimeout(timer)
  })
</script>

<div
  class="hud-viewport anchor-{effectiveSnapAnchor}"
  class:standalone
  class:embedded
  class:native
  class:window-mode={windowMode}
  class:edge-bottom={dockEdge === 'bottom'}
  bind:this={rootEl}
  data-testid="adkcu-hud"
  data-anchor={effectiveSnapAnchor}
  data-display-mode={windowMode ? 'window' : 'pill'}
>
  <div
    class="hud-stack"
    class:window-shell={windowMode}
    class:dragging
    bind:this={stackEl}
    style:transform={!windowMode && dragging ? `translate3d(${dragOffsetX}px, ${dragOffsetY}px, 0)` : undefined}
  >
    {#if computerUse.hudMinimized}
      <button
        type="button"
        class="hud-minimized state-{orbState}"
        class:mic-listening={isActiveListening}
        class:wake-standby={isWakeStandby}
        style:--mic-energy={micEnergy.toFixed(3)}
        data-adkcu-hit="true"
        data-testid="adkcu-hud-restore"
        aria-label="Show {BRAND_NAME}"
        title="{BRAND_NAME} ({openKeys || '⌥Space'})"
        onclick={() => (computerUse.hudMinimized = false)}
      >
        <ComputerUseOrb
          state={orbDisplayState}
          level={isActiveListening ? computerUse.audioLevel : 0}
          size={22}
          countdownProgress={reviewProgress}
        />
        {#if activeAmbientBadge}
          <span class="min-ambient" data-testid="adkcu-ambient-badge">{activeAmbientBadge.label}</span>
        {:else if isActiveListening}
          <span class="min-live" aria-hidden="true"></span>
          <span class="min-listen-eq" data-testid="adkcu-min-listen-eq" aria-hidden="true">
            {#each MIN_EQ_WEIGHTS as weight, i (i)}
              {@const barScale = Math.min(1, 0.28 + weight * 0.14 + micEnergy * weight * 0.68)}
              <span class="min-eq-bar bar-{i}" style:--bar-scale={barScale.toFixed(3)}></span>
            {/each}
          </span>
        {:else if s.sessionActive}
          <span class="min-live" aria-hidden="true"></span>
        {/if}
      </button>
    {:else}
      <div
        class="hud-pill hud-shell state-{orbState}"
        class:mic-listening={isActiveListening}
        class:wake-standby={isWakeStandby}
        class:wake-awake={isWakeAwake}
        style:--mic-energy={micEnergy.toFixed(3)}
        bind:this={pillEl}
        data-adkcu-hit="true"
        data-testid="adkcu-hud-pill"
        role="toolbar"
        aria-label="{BRAND_NAME} controls"
        tabindex="-1"
        onpointerdown={onPillPointerDown}
        onpointermove={onPillPointerMove}
        onpointerup={onPillPointerUp}
        onpointercancel={onPillPointerUp}
      >
        <button
          type="button"
          class="orb-slot orb-btn"
          data-adkcu-hit="true"
          data-testid="adkcu-orb-collapse"
          aria-label="Minimize {BRAND_NAME} to icon"
          title="Minimize to icon"
          onclick={handleOrbCollapse}
        >
          <ComputerUseOrb
            state={orbDisplayState}
            level={isActiveListening ? computerUse.audioLevel : 0}
            size={28}
            countdownProgress={reviewProgress}
          />
        </button>

        <div
          class="readout"
          class:is-barge-in={isBargeInFlash}
          class:is-streaming={Boolean(activePartialUserTranscript)}
          class:is-wake-standby={isWakeStandby}
          class:is-wake-awake={isWakeAwake}
          data-wake-state={isWakeAwake ? 'awake' : isWakeStandby ? 'standby' : undefined}
          data-testid="adkcu-status-tag"
        >
          {#if activePartialUserTranscript}
            <span class="readout-line readout-streaming" data-testid="adkcu-pill-partial">
              {#if isActiveListening}
                <span class="listen-live-dot" data-testid="adkcu-listen-dot" aria-hidden="true"></span>
              {/if}
              <span class="readout-text streaming-text" dir="auto">
                {#if partialPillWords.truncated}<span class="stream-ellipsis" aria-hidden="true">…</span>{/if}{#each partialPillWords.items as item (item.key)}<span class="acc-word-in">{item.word}</span>{/each}
              </span>
            </span>
          {:else}
            {#key displayLabel}
              <span class="readout-line">
                {#if isActiveListening}
                  <span class="listen-live-dot" data-testid="adkcu-listen-dot" aria-hidden="true"></span>
                {/if}
                <span class="readout-text" class:barge-in-text={isBargeInFlash}>{displayLabel}</span>
                {#if showReadyKeys}
                  <span class="hk-key">{openKeys}</span>
                {/if}
              </span>
            {/key}
          {/if}
          {#if s.settings.dry_run}
            <span class="readout-sub tone-muted" data-testid="adkcu-capability-sub">
              <span
                class="dryrun-badge"
                data-testid="adkcu-dryrun-badge"
                title="Dry-run preview mode: clicks and typing are simulated on screen without OS input"
              >
                Practice
              </span>
            </span>
          {/if}
        </div>

        {#if isActiveListening && !activePartialUserTranscript}
          <span class="listen-eq" data-testid="adkcu-listen-eq" aria-hidden="true">
            {#each LISTEN_EQ_WEIGHTS as weight, i (i)}
              {@const barScale = Math.min(1, 0.24 + weight * 0.14 + micEnergy * weight * 0.72)}
              <span class="listen-eq-bar bar-{i}" style:--bar-scale={barScale.toFixed(3)}></span>
            {/each}
          </span>
        {/if}

        {#if orbState === 'yielded'}
          <button
            type="button"
            class="yield-resume-btn"
            data-adkcu-hit="true"
            data-testid="adkcu-yield-resume"
            onclick={() => computerUse.resumeFromYield()}
          >
            Resume
          </button>
        {/if}

        {#if activeFunnelBadge}
          <span
            class="funnel-badge"
            class:is-proactive={activeFunnelBadge.proactive}
            data-testid="adkcu-funnel-badge"
            title={activeFunnelBadge.summary || activeFunnelBadge.goal || activeFunnelBadge.label}
          >
            <span class="funnel-dot" aria-hidden="true"></span>
            <span class="funnel-text">{funnelReadoutText}</span>
          </span>
        {:else if activeProgressStep >= 2}
          <span
            class="step-chip"
            data-testid="adkcu-step-chip"
            title="Step {activeProgressStep}"
          >
            Step {activeProgressStep}
          </span>
        {:else if activeAmbientBadge}
          <span
            class="ambient-badge"
            data-testid="adkcu-ambient-badge"
            title={activeAmbientBadge.text
              ? `Ignored as ambient noise: "${activeAmbientBadge.text}"`
              : activeAmbientBadge.reason
                ? `Ignored as ambient noise (${activeAmbientBadge.reason})`
                : 'Ignored as ambient noise'}
          >
            <span class="ambient-dot" aria-hidden="true"></span>
            <span class="ambient-text">{activeAmbientBadge.label}</span>
          </span>
        {/if}

        {#if overlayItemCount > 0}
          <button
            type="button"
            class="clear-overlays-chip"
            data-adkcu-hit="true"
            data-testid="adkcu-clear-overlays"
            aria-label="Clear {overlayItemCount} screen overlays"
            title="Clear all {overlayItemCount} annotations and cards"
            onclick={clearAllOverlays}
          >
            <span>Clear {overlayItemCount}</span>
          </button>
        {/if}

        {#if timerText}
          <span class="timer" data-testid="adkcu-timer">{timerText}</span>
        {/if}

        <span class="pill-rule" aria-hidden="true"></span>

        <div class="pill-controls">
          {#if native}
            <button
              type="button"
              class="hk-icon"
              class:active={s.micActive || s.micStarting}
              class:mic-live={isActiveListening}
              data-adkcu-hit="true"
              data-testid="adkcu-mic-toggle"
              aria-pressed={s.micActive || s.micStarting}
              aria-label={s.micStarting
                ? 'Starting microphone'
                : s.micActive
                  ? s.sessionActive
                    ? 'Mute microphone (Cmd+D)'
                    : 'Mute microphone'
                  : s.sessionActive
                    ? 'Start microphone (Cmd+D)'
                    : 'Start microphone'}
              title={micTooltip}
              onclick={() => computerUse.toggleMic()}
            >
              {#if s.micActive || s.micStarting}
                <Mic size={15} strokeWidth={2.1} />
              {:else}
                <MicOff size={15} strokeWidth={2.1} />
              {/if}
            </button>
          {/if}

          {#if !windowMode && !observerHud}
            <button
              type="button"
              class="hk-icon"
              class:active={composerOpen}
              data-adkcu-hit="true"
              data-testid="adkcu-composer-toggle"
              aria-pressed={composerOpen}
              aria-label="Type a follow-up"
              title="Type a follow-up"
              onclick={() => (composerOpen ? closeComposer() : openComposer())}
            >
              <MessageSquare size={15} strokeWidth={2.1} />
            </button>
          {/if}

          <button
            type="button"
            class="hk-icon"
            class:active={windowMode}
            data-adkcu-hit="true"
            data-testid="adkcu-window-mode-toggle"
            aria-pressed={windowMode}
            aria-label={windowMode ? 'Switch to Floating Pill (Cmd+Shift+W)' : 'Switch to Window Mode (Cmd+Shift+W)'}
            title={windowMode ? 'Floating Pill (⌘⇧W)' : 'Window Mode (⌘⇧W)'}
            onclick={toggleDisplayMode}
          >
            {#if windowMode}
              <Minimize2 size={14} strokeWidth={2.1} />
            {:else}
              <Maximize2 size={14} strokeWidth={2.1} />
            {/if}
          </button>

          {#if showStop}
            <button
              type="button"
              class="hk-icon stop"
              data-adkcu-hit="true"
              data-testid="adkcu-stop-btn"
              aria-label="Stop {BRAND_NAME} (Esc twice)"
              title="Stop (Esc ×2)"
              onclick={() => void computerUse.stop('hud_stop')}
            >
              <Square size={11} strokeWidth={2.4} fill="currentColor" />
            </button>
          {/if}

          <button
            type="button"
            class="hk-icon minimize-inline-btn"
            data-adkcu-hit="true"
            data-testid="adkcu-hud-minimize"
            aria-label="Hide {BRAND_NAME}"
            title="Hide bar ({openKeys})"
            onclick={handleMinimize}
          >
            <X size={14} strokeWidth={2.2} />
          </button>
        </div>

        {#if showProgressHairline}
          <span
            class="funnel-hairline"
            class:indeterminate={funnelProgressFraction === null}
            data-testid="adkcu-funnel-hairline"
            data-progress-mode={funnelProgressFraction === null ? 'indeterminate' : 'determinate'}
            aria-hidden="true"
          >
            <span
              class="funnel-hairline-shimmer"
              class:active={funnelProgressFraction === null}
            ></span>
            <span
              class="funnel-hairline-fill"
              class:active={funnelProgressFraction !== null}
              style:transform={`scaleX(${funnelProgressFraction ?? 0})`}
            ></span>
          </span>
        {/if}

        {#if !windowMode}
          <div
            class="pill-stretch-handle"
            class:edge-top={dockEdge === 'bottom'}
            class:edge-bottom={dockEdge !== 'bottom'}
            data-no-drag="true"
            data-adkcu-hit="true"
            data-testid="adkcu-pill-stretch"
            role="separator"
            aria-orientation="horizontal"
            aria-label="Drag to expand into Window Mode"
            title="Drag to expand into Window Mode"
            onpointerdown={onPillStretchDown}
            onpointermove={onPillStretchMove}
            onpointerup={onPillStretchUp}
            onpointercancel={onPillStretchUp}
          >
            <span class="pill-stretch-bar" aria-hidden="true"></span>
          </div>
        {/if}
      </div>
    {/if}

      <!-- Confirm Required shield: physical click only -->
      {#if isConfirm && pendingSafety}
        <div
          class="hk-gate confirm-card"
          data-adkcu-hit="true"
          data-testid="adkcu-confirm-card"
          role="alertdialog"
          aria-label="{BRAND_NAME} safety check"
          onanimationend={reportConfirmRect}
        >
          <div class="shield-head">
            <span class="shield-mark" aria-hidden="true"><ShieldAlert size={14} strokeWidth={2.2} /></span>
            <span class="shield-label">{BRAND_NAME} safety check</span>
            {#if topRiskProb !== null}
              <span class="prob-badge">{decisionsModel} <b>{topRiskProb}%</b></span>
            {/if}
          </div>
          <div class="gate-title" dir="auto">{pendingSafety.verdict.summary || 'Confirm this action'}</div>
          <p class="gate-reason" dir="auto">{pendingSafety.verdict.reason}</p>
          {#if targetPreview}
            <div class="target-preview" data-testid="adkcu-confirm-target-preview">
              <div class="target-preview-frame">
                <img
                  class="target-preview-img"
                  src={targetPreview.src}
                  alt="Target preview around click location"
                  onload={reportConfirmRect}
                />
                <span
                  class="target-crosshair"
                  data-testid="adkcu-confirm-crosshair"
                  style:left="{targetPreview.xPct}%"
                  style:top="{targetPreview.yPct}%"
                  aria-hidden="true"
                ></span>
              </div>
            </div>
          {/if}
          {#if native}
            <div class="gate-actions">
              <button
                type="button"
                class="gate-btn ghost"
                data-testid="adkcu-confirm-deny"
                onclick={() => computerUse.decideSafety(pendingSafety.verdict.action_id, 'deny', true)}
              >
                Deny
              </button>
              <button
                bind:this={allowBtnEl}
                type="button"
                class="gate-btn allow"
                data-adkcu-hit="true"
                data-testid="adkcu-confirm-allow"
                onclick={() => computerUse.decideSafety(pendingSafety.verdict.action_id, 'confirm', true)}
              >
                Allow once
              </button>
            </div>
            <p class="shield-foot">
              Only a mouse click can allow this. Voice and the model cannot. · Auto-cancels in
              <span class="tabular">{confirmRemainingS}s</span>
            </p>
          {:else}
            <p class="shield-foot" data-testid="adkcu-confirm-readonly">
              Confirm or deny on the host. · Auto-cancels in
              <span class="tabular">{confirmRemainingS}s</span>
            </p>
          {/if}
        </div>
      {/if}

      <!-- Review pause countdown -->
      {#if isReviewPause && pendingSafety}
        {@const ringR = 15}
        {@const ringC = 2 * Math.PI * ringR}
        <div class="hk-gate review-pause" data-adkcu-hit="true" data-testid="adkcu-review-pause" role="alert">
          <div class="rp-row">
            <div class="rp-ring" aria-hidden="true">
              <svg viewBox="0 0 36 36" width="40" height="40">
                <circle cx="18" cy="18" r={ringR} stroke="rgba(251, 113, 133, 0.2)" stroke-width="2.5" fill="none" />
                <circle
                  cx="18"
                  cy="18"
                  r={ringR}
                  stroke="#fb7185"
                  stroke-width="2.5"
                  stroke-linecap="round"
                  fill="none"
                  stroke-dasharray={ringC}
                  stroke-dashoffset={ringC * (1 - reviewProgress)}
                  transform="rotate(-90 18 18)"
                />
              </svg>
              <span class="rp-secs">{Math.ceil(reviewRemainingS)}</span>
            </div>
            <div class="rp-copy">
              <div class="rp-kicker">
                <span>Runs in <span class="tabular">{reviewRemainingS.toFixed(1)}s</span></span>
                {#if topRiskProb !== null}
                  <span class="prob-badge coral">{decisionsModel} <b>{topRiskProb}%</b></span>
                {/if}
              </div>
              <div class="gate-title">{pendingSafety.verdict.summary || 'Action pending'}</div>
              <p class="gate-reason">{pendingSafety.verdict.reason}</p>
            </div>
          </div>
          {#if native}
            <div class="gate-actions">
              <button
                type="button"
                class="gate-btn cancel"
                data-testid="adkcu-rp-cancel"
                onclick={() => handleReviewCancel(pendingSafety.verdict.action_id)}
              >
                Cancel <span class="hk-key dark">Esc ×2</span>
              </button>
              <button
                type="button"
                class="gate-btn ghost"
                data-testid="adkcu-rp-proceed"
                onclick={() => handleReviewSkip(pendingSafety.verdict.action_id)}
              >
                Proceed now
              </button>
            </div>
          {:else}
            <p class="shield-foot" data-testid="adkcu-rp-readonly">
              Cancel or proceed on the host.
            </p>
          {/if}
          <span class="rp-bar" style:transform="scaleX({reviewProgress})" aria-hidden="true"></span>
        </div>
      {/if}

      <!-- Window Mode scrollable conversation extension (same pill, extended downward) -->
      {#if windowMode}
        <div class="window-transcript" bind:this={transcriptEl} onscroll={handleTranscriptScroll} data-adkcu-hit="true" data-testid="adkcu-window-transcript">
          {#if s.transcript.length === 0 && !activeAmbientBadge && !s.thinking}
            <div class="window-empty">
              {#if s.micActive}
                <span>Listening…</span>
              {:else if observerHud}
                <span>Waiting for commands from CLI</span>
              {:else if s.sessionActive}
                <span>Press <kbd class="empty-kbd">⌘D</kbd> to talk, or type below</span>
              {:else}
                <span>Click the mic or type below</span>
              {/if}
            </div>
          {:else}
            {#each s.transcript as entry (entry.id)}
              {#if entry.role === 'user'}
                <div class="wt-row wt-user" class:is-interim={!entry.final}>
                  <div class="wt-user-bubble" dir="auto">
                    {#if !entry.final}
                      {#each splitStreamWords(entry.text) as word, idx (idx)}<span class="acc-word-in">{word}</span>{/each}<span class="interim-caret" aria-hidden="true"></span>
                    {:else}
                      {entry.text}
                    {/if}
                  </div>
                </div>
              {:else}
                {@const replyTokens = parseSafeInlineTokens(entry.text)}
                <div class="wt-row wt-assistant" class:is-interim={!entry.final}>
                  <div class="wt-assistant-text" dir="auto">
                    {#each replyTokens as tok, idx (idx)}
                      {#if tok.kind === 'bold'}<strong>{tok.text}</strong>{:else if tok.kind === 'code'}<code class="inline-code">{tok.text}</code>{:else if tok.kind === 'bullet'}<span class="inline-bullet" aria-hidden="true">{tok.text}</span>{:else}{tok.text}{/if}
                    {/each}{#if !entry.final}<span class="interim-caret" aria-hidden="true"></span>{/if}
                  </div>
                  <button
                    type="button"
                    class="wt-copy"
                    aria-label="Copy response"
                    title="Copy"
                    onclick={() => copyTranscriptText(entry.id, entry.text)}
                  >
                    {#if copiedMsgId === entry.id}
                      <Check size={12} strokeWidth={2.4} />
                    {:else}
                      <Copy size={12} strokeWidth={2.1} />
                    {/if}
                  </button>
                </div>
              {/if}
            {/each}
            {#if activeAmbientBadge}
              <div class="wt-ambient" data-testid="adkcu-window-ambient">
                <span class="ambient-dot" aria-hidden="true"></span>
                <span>
                  {activeAmbientBadge.label}{#if activeAmbientBadge.text}: “{activeAmbientBadge.text}”{/if}
                </span>
              </div>
            {/if}
            {#if showThinkingPhase}
              <div class="wt-thinking" data-testid="adkcu-window-phase">
                <span class="wt-thinking-dot" aria-hidden="true"></span>
                <span>{displayLabel}</span>
              </div>
            {/if}
          {/if}
        </div>
      {/if}

      <!-- Expandable command bar (always pinned at bottom in Window Mode; hidden on read-only observer browser HUD) -->
      {#if !observerHud && (composerOpen || windowMode)}
        <div class="composer-bar" class:window-composer={windowMode} data-adkcu-hit="true" data-testid="adkcu-composer">
          <input
            bind:this={inputEl}
            bind:value={draft}
            type="text"
            class="composer-input"
            placeholder="Ask {BRAND_NAME} or add a follow-up"
            aria-label="Follow-up for {BRAND_NAME}"
            data-testid="adkcu-composer-input"
            onfocus={onComposerFocus}
            onblur={onComposerBlur}
            onkeydown={onComposerKeydown}
          />
          {#if native}
            <button
              type="button"
              class="composer-icon"
              class:active={s.micActive}
              aria-label="Toggle microphone"
              aria-pressed={s.micActive}
              onclick={() => computerUse.toggleMic()}
            >
              {#if s.micActive}
                <Mic size={14} strokeWidth={2.1} />
              {:else}
                <MicOff size={14} strokeWidth={2.1} />
              {/if}
            </button>
          {/if}
          <button
            type="button"
            class="composer-send"
            disabled={!draft.trim()}
            aria-label="Send follow-up"
            onclick={submitDraft}
          >
            <ArrowUp size={15} strokeWidth={2.4} />
          </button>
        </div>
      {/if}

      <!-- Live voice/text caption: sleek inline pill for short lines, stacked full-width reader card for long replies -->
      {#if liveCaption}
        {@const captionTokens = parseSafeInlineTokens(liveCaption.text)}
        <div
          class="hk-card live-caption"
          class:click-through-caption={!liveCaptionIsLong && !liveCaptionIsAssistant}
          class:has-dismiss={liveCaptionIsAssistant || liveCaptionIsLong}
          class:is-long={liveCaptionIsLong}
          class:is-interim={!liveCaption.final}
          data-adkcu-hit={liveCaptionIsLong || liveCaptionIsAssistant ? 'true' : undefined}
          data-testid="adkcu-live-caption"
          role="status"
          aria-live="polite"
          onmouseenter={() => onCaptionMouseEnter(liveCaption.id)}
          onmouseleave={onCaptionMouseLeave}
        >
          {#if liveCaptionIsLong}
            <div class="caption-header">
              <span class="caption-role" class:is-user={liveCaption.role === 'user'}>
                {#if liveCaption.role !== 'user'}
                  <span class="caption-dot" aria-hidden="true"></span>
                {/if}
                {liveCaption.role === 'user' ? 'You' : BRAND_NAME}
              </span>
              <div class="caption-actions">
                <button
                  type="button"
                  class="hk-dismiss caption-action-btn"
                  data-adkcu-hit="true"
                  aria-label={copiedMsgId === liveCaption.id ? 'Copied' : 'Copy response'}
                  title={copiedMsgId === liveCaption.id ? 'Copied' : 'Copy'}
                  onclick={() => copyTranscriptText(liveCaption.id, liveCaption.text)}
                >
                  {#if copiedMsgId === liveCaption.id}
                    <Check size={12} strokeWidth={2.4} />
                  {:else}
                    <Copy size={12} strokeWidth={2.1} />
                  {/if}
                </button>
                <button
                  type="button"
                  class="hk-dismiss caption-action-btn"
                  data-adkcu-hit="true"
                  aria-label="Open in Window Mode"
                  title="Expand to Window Mode (⌘⇧W)"
                  onclick={toggleDisplayMode}
                >
                  <Maximize2 size={11} strokeWidth={2.2} />
                </button>
                <button
                  type="button"
                  class="hk-dismiss caption-dismiss"
                  data-adkcu-hit="true"
                  aria-label="Dismiss caption"
                  title="Dismiss"
                  onclick={() => (dismissedCaptionId = liveCaption.id)}
                >
                  <X size={12} strokeWidth={2.4} />
                </button>
              </div>
            </div>
            <div class="caption-body">
              <div class="caption-text" dir="auto">
                {#if !liveCaption.final && liveCaption.role === 'user'}
                  {#each splitStreamWords(liveCaption.text) as word, idx (idx)}<span class="acc-word-in">{word}</span>{/each}<span class="interim-caret" aria-hidden="true"></span>
                {:else}
                  {#each captionTokens as tok, idx (idx)}
                    {#if tok.kind === 'bold'}<strong>{tok.text}</strong>{:else if tok.kind === 'code'}<code class="inline-code">{tok.text}</code>{:else if tok.kind === 'bullet'}<span class="inline-bullet" aria-hidden="true">{tok.text}</span>{:else}{tok.text}{/if}
                  {/each}{#if !liveCaption.final}<span class="interim-caret" aria-hidden="true"></span>{/if}
                {/if}
              </div>
            </div>
          {:else}
            <span class="caption-role" class:is-user={liveCaption.role === 'user'}>
              {liveCaption.role === 'user' ? 'You' : BRAND_NAME}
            </span>
            <span class="caption-text" dir="auto">
              {#if !liveCaption.final && liveCaption.role === 'user'}
                {#each splitStreamWords(liveCaption.text) as word, idx (idx)}<span class="acc-word-in">{word}</span>{/each}<span class="interim-caret" aria-hidden="true"></span>
              {:else}
                {#each captionTokens as tok, idx (idx)}
                  {#if tok.kind === 'bold'}<strong>{tok.text}</strong>{:else if tok.kind === 'code'}<code class="inline-code">{tok.text}</code>{:else if tok.kind === 'bullet'}<span class="inline-bullet" aria-hidden="true">{tok.text}</span>{:else}{tok.text}{/if}
                {/each}{#if !liveCaption.final}<span class="interim-caret" aria-hidden="true"></span>{/if}
              {/if}
            </span>
            {#if liveCaptionIsAssistant}
              <button
                type="button"
                class="hk-dismiss caption-dismiss"
                data-adkcu-hit="true"
                aria-label="Dismiss caption"
                onclick={() => (dismissedCaptionId = liveCaption.id)}
              >
                <X size={12} strokeWidth={2.4} />
              </button>
            {/if}
          {/if}
        </div>
      {/if}

      <!-- Response toast in the user's chosen colours (body is click-through; dismiss button interactive) -->
      {#if banner && banner.text}
        <div
          class="hk-card response-toast click-through-caption"
          class:is-fading={isBannerFading}
          data-testid="adkcu-response-toast"
          style:color={toastFg}
          style:background={toastBg}
        >
          <p class="toast-text" dir="auto">{banner.text}</p>
          <button
            type="button"
            class="hk-dismiss"
            data-adkcu-hit="true"
            aria-label="Dismiss response"
            onclick={() => computerUse.dismissOverlay(['banner'])}
          >
            <X size={12} strokeWidth={2.4} />
          </button>
        </div>
      {/if}

      <!-- Idle pause / long session (keeps the composer draft) -->
      {#if s.sessionNotice}
        {@const sessionMicPaused = s.sessionNotice.kind === 'idle_pause' || s.sessionNotice.muted || !s.micActive}
        <div class="hk-card tone-info" data-adkcu-hit="true" data-testid="adkcu-session-notice" role="status">
          <span class="hk-chip" aria-hidden="true">
            {#if sessionMicPaused}
              <Pause size={13} strokeWidth={2.4} />
            {:else}
              <Clock size={13} strokeWidth={2.4} />
            {/if}
          </span>
          <span class="hk-copy">{s.sessionNotice.message}</span>
          <div class="hk-actions">
            {#if sessionMicPaused}
              <button
                type="button"
                class="hk-act"
                data-adkcu-hit="true"
                data-testid="adkcu-session-continue"
                onclick={() => computerUse.continueSession({ resumeMic: false })}
              >
                Continue
              </button>
              {#if native}
                <button
                  type="button"
                  class="hk-act primary"
                  data-adkcu-hit="true"
                  data-testid="adkcu-session-resume-mic"
                  onclick={() => computerUse.continueSession({ resumeMic: true })}
                >
                  Resume mic
                </button>
              {/if}
            {:else}
              <button
                type="button"
                class="hk-act"
                data-adkcu-hit="true"
                data-testid="adkcu-session-stop"
                onclick={() => void computerUse.stop('session_timer_stop')}
              >
                Stop
              </button>
              <button
                type="button"
                class="hk-act primary"
                data-adkcu-hit="true"
                data-testid="adkcu-session-continue"
                onclick={() => computerUse.continueSession({ resumeMic: false })}
              >
                Continue
              </button>
            {/if}
          </div>
        </div>
      {/if}

      <!-- Read-only observer browser HUD hint -->
      {#if observerHud && !computerUse.hudMinimized}
        <div
          class="hk-card tone-info observer-hint"
          data-adkcu-hit="true"
          data-testid="adkcu-observer-hint"
          role="note"
        >
          <span class="hk-copy">
            Observer HUD · Run commands with <code class="inline-code">adk-computer-use run "..."</code>
          </span>
        </div>
      {/if}

      <!-- Missing credentials setup notice -->
      {#if needsCredentials && !computerUse.hudMinimized}
        <div
          class="hk-card host-notice tone-warn"
          data-adkcu-hit="true"
          data-testid="adkcu-credentials-notice"
          role="alert"
        >
          <span class="hk-chip" aria-hidden="true"><TriangleAlert size={13} strokeWidth={2.3} /></span>
          <span class="hk-copy">Credentials needed · Add a Gemini API key or Vertex AI project in Settings</span>
          {#if native}
            <div class="hk-actions">
              <button
                type="button"
                class="hk-act primary"
                data-adkcu-hit="true"
                data-testid="adkcu-credentials-open-settings"
                onclick={() => computerUse.triggerHostAction('openSettings')}
              >
                Open Settings
              </button>
            </div>
          {/if}
        </div>
      {/if}

      <!-- Server / Live session error notice -->
      {#if s.error}
        <div
          class="hk-card host-notice tone-danger"
          data-adkcu-hit="true"
          data-testid="adkcu-error-notice"
          role="alert"
        >
          <span class="hk-chip" aria-hidden="true"><TriangleAlert size={13} strokeWidth={2.3} /></span>
          <span class="hk-copy">{s.error}</span>
          <div class="hk-actions">
            {#if standalone}
              <button
                type="button"
                class="hk-act"
                data-adkcu-hit="true"
                onclick={() => computerUse.triggerHostAction('openSettings')}
              >
                Settings
              </button>
            {/if}
            <button
              type="button"
              class="hk-dismiss"
              data-adkcu-hit="true"
              aria-label="Dismiss error"
              onclick={() => computerUse.clearError()}
            >
              <X size={11} strokeWidth={2.5} />
            </button>
          </div>
        </div>
      {/if}

      <!-- Host notices: capture_error, injection_denied, connection_state, permissions -->
      {#each s.hostNotices as notice (notice.id)}
        <div
          class="hk-card host-notice tone-{notice.severity === 'error' ? 'danger' : notice.severity === 'warn' ? 'warn' : 'info'}"
          data-adkcu-hit="true"
          data-testid="adkcu-host-notice-{notice.kind}"
          role="alert"
        >
          <span class="hk-chip" aria-hidden="true"><TriangleAlert size={13} strokeWidth={2.3} /></span>
          <span class="hk-copy">{notice.message}</span>
          <div class="hk-actions">
            {#if notice.action && notice.actionLabel && standalone}
              <button
                type="button"
                class="hk-act"
                data-adkcu-hit="true"
                onclick={() => notice.action && computerUse.triggerHostAction(notice.action)}
              >
                {notice.actionLabel}
              </button>
            {/if}
            <button
              type="button"
              class="hk-dismiss"
              data-adkcu-hit="true"
              aria-label="Dismiss notice"
              onclick={() => computerUse.dismissHostNotice(notice.id)}
            >
              <X size={12} strokeWidth={2.4} />
            </button>
          </div>
        </div>
      {/each}

      <!-- First-run starter scenarios card (auto-hides once user starts or dismisses) -->
      {#if showStarterCard}
        <div
          class="hk-card starter-card"
          data-adkcu-hit="true"
          data-testid="adkcu-starter-card"
          role="region"
          aria-label="Starter scenarios"
        >
          <div class="starter-head">
            <span class="starter-title">
              <Sparkles size={13} strokeWidth={2.2} />
              <span>Welcome · Try a starter</span>
            </span>
            <button
              type="button"
              class="hk-dismiss"
              data-adkcu-hit="true"
              data-testid="adkcu-starter-dismiss"
              aria-label="Dismiss starter scenarios"
              onclick={dismissStarters}
            >
              <X size={12} strokeWidth={2.4} />
            </button>
          </div>
          <div class="starter-list">
            {#each STARTER_SCENARIOS as sc (sc.id)}
              <button
                type="button"
                class="starter-item"
                data-adkcu-hit="true"
                data-testid="adkcu-starter-{sc.id}"
                onclick={() => runStarter(sc)}
              >
                <span class="starter-item-title">{sc.title}</span>
                <span class="starter-item-sub">{sc.subtitle}</span>
              </button>
            {/each}
          </div>
          {#if native}
            <div class="starter-foot">
              <button
                type="button"
                class="starter-settings-btn"
                data-adkcu-hit="true"
                data-testid="adkcu-starter-settings"
                onclick={() => {
                  dismissStarters()
                  computerUse.triggerHostAction('openSettings')
                }}
              >
                <SlidersHorizontal size={12} strokeWidth={2.1} />
                <span>Customize in Settings</span>
              </button>
            </div>
          {/if}
        </div>
      {/if}

      <!-- Saved clip -->
      {#if s.clipToast}
        {#key s.clipToast.ts}
          <div class="hk-card tone-ok clip-toast" data-adkcu-hit="true" data-testid="adkcu-clip-toast" role="status">
            <span class="hk-chip" aria-hidden="true"><Camera size={13} strokeWidth={2.2} /></span>
            <span class="hk-copy">Saved <span class="mono">{s.clipToast.filename}</span></span>
            <button
              type="button"
              class="hk-dismiss"
              data-adkcu-hit="true"
              aria-label="Dismiss saved clip notice"
              onclick={() => computerUse.dismissClipToast()}
            >
              <X size={12} strokeWidth={2.4} />
            </button>
            <span class="clip-drain" style:animation-duration="{CLIP_TOAST_MS}ms" aria-hidden="true"></span>
          </div>
        {/key}
      {/if}
  </div>
</div>

<style>
  .hud-viewport {
    /* ACC v2 dark surface ladder (#111111 / #191919 / #222222), sapphire-azure accent, neutral hairlines, native system typography. */
    color-scheme: dark;
    --bg-ground: rgba(17, 17, 17, 0.96);
    --bg-surface: rgba(25, 25, 25, 0.97);
    --bg-elevated: rgba(255, 255, 255, 0.08);
    --glass: rgba(17, 17, 17, 0.94);
    --glass-solid: var(--bg-ground);
    --hair: rgba(234, 234, 234, 0.12);
    --hair-2: rgba(234, 234, 234, 0.18);
    --specular: inset 0 1px 0 rgba(255, 255, 255, 0.08);
    --fg: #eaeaea;
    --fg-2: rgba(234, 234, 234, 0.78);
    --fg-3: rgba(234, 234, 234, 0.6);
    --sapphire: #1b89e4;
    --emerald: #3fc67f;
    --amber: #fda74d;
    --coral: #ff7d7a;
    --lift: 0 0 20px 0 rgba(0, 0, 0, 0.42), 0 4px 14px -4px rgba(0, 0, 0, 0.5);
    --ease: cubic-bezier(0.23, 1, 0.32, 1);
    --spring: cubic-bezier(0.23, 1, 0.32, 1);
    --card-w: 440px;
    --mono: ui-monospace, 'SF Mono', Menlo, Monaco, Consolas, monospace;

    position: fixed;
    inset: 0;
    pointer-events: none;
    display: flex;
    align-items: flex-start;
    padding: 14px 18px;
    z-index: 50;
    font-family: system-ui, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, sans-serif;
    font-feature-settings: 'calt' 0, 'liga' 0;
    text-rendering: optimizeLegibility;
    -webkit-font-smoothing: antialiased;
    color: var(--fg);
  }

  .hud-viewport.standalone {
    padding: 10px;
  }

  /* Native panel: the stack sets the window size, so cards keep their width and shadows stay inside the margin. */
  .hud-viewport.native {
    padding: 16px;
    --bg-ground: #131519;
    --glass: rgba(19, 21, 25, 0.98);
    --glass-solid: #131519;
    --lift: 0 0 0 0.5px rgba(0, 0, 0, 0.55), 0 8px 20px -6px rgba(0, 0, 0, 0.65), 0 1px 3px rgba(0, 0, 0, 0.32);
  }

  .hud-viewport.embedded {
    position: absolute;
    padding: 14px 16px;
    max-width: 100%;
  }

  .hud-viewport.anchor-top-left:not(.window-mode) {
    justify-content: flex-start;
  }
  .hud-viewport.anchor-top-left:not(.window-mode) .hud-stack {
    align-items: flex-start;
  }
  .hud-viewport.anchor-top-center:not(.window-mode) {
    justify-content: center;
  }
  .hud-viewport.anchor-top-right:not(.window-mode) {
    justify-content: flex-end;
  }
  .hud-viewport.anchor-top-right:not(.window-mode) .hud-stack {
    align-items: flex-end;
  }

  .hud-viewport.edge-bottom {
    align-items: flex-end;
  }
  .hud-viewport.edge-bottom .hud-stack {
    flex-direction: column-reverse;
  }

  .hud-stack {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 8px;
    max-width: 100%;
    pointer-events: none;
    transition: transform 280ms var(--spring);
  }
  .hud-stack.dragging {
    transition: none;
  }

  button {
    font-family: inherit;
    -webkit-tap-highlight-color: transparent;
  }
  button:focus-visible,
  .composer-input:focus-visible {
    outline: none;
    box-shadow: 0 0 0 2px rgba(11, 13, 18, 0.9), 0 0 0 4px var(--sapphire);
  }

  /* Minimized capsule */
  .hud-minimized {
    pointer-events: auto;
    position: relative;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 32px;
    padding: 0 6px;
    border-radius: 999px;
    border: 1px solid var(--hair);
    background: var(--glass);
    color: var(--fg);
    cursor: pointer;
    box-shadow: var(--specular), var(--lift);
    -webkit-backdrop-filter: blur(24px) saturate(180%);
    backdrop-filter: blur(24px) saturate(180%);
    animation: hkIn 240ms var(--spring) both;
    transition:
      transform 120ms var(--ease),
      border-color 120ms var(--ease);
  }
  .hud-minimized:hover {
    border-color: var(--hair-2);
  }
  .hud-minimized:active {
    transform: scale(0.95);
  }
  .hud-minimized.mic-listening {
    padding: 0 8px 0 6px;
    background: linear-gradient(180deg, rgba(14, 38, 72, 0.95) 0%, rgba(10, 22, 44, 0.97) 100%);
    border: 1.5px solid rgba(56, 189, 248, 0.9);
    box-shadow:
      inset 0 1px 0 rgba(125, 211, 252, 0.26),
      0 0 0 2.5px rgba(56, 189, 248, calc(0.22 + var(--mic-energy, 0) * 0.16)),
      0 0 12px rgba(27, 137, 228, calc(0.28 + var(--mic-energy, 0) * 0.22)),
      var(--lift);
  }
  .hud-minimized.mic-listening::after {
    content: '';
    position: absolute;
    inset: -2px;
    border-radius: inherit;
    pointer-events: none;
    border: 1.5px solid rgba(56, 189, 248, 0.72);
    animation: minSonar 2.1s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .min-ambient {
    font-size: 11px;
    font-weight: 500;
    color: var(--fg-2);
    padding-right: 2px;
    white-space: nowrap;
  }
  .click-through-caption {
    pointer-events: none;
  }
  .click-through-caption .hk-dismiss {
    pointer-events: auto;
  }
  .min-label {
    font-size: 13px;
    font-weight: 600;
    letter-spacing: -0.01em;
  }
  .min-live {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--emerald);
    box-shadow: 0 0 0 3px rgba(16, 185, 129, 0.18);
  }
  .hud-minimized.mic-listening .min-live {
    width: 7px;
    height: 7px;
    background: #38bdf8;
    box-shadow:
      0 0 0 2.5px rgba(56, 189, 248, 0.34),
      0 0 8px rgba(56, 189, 248, 0.9);
    animation: liveDotPulse 1.5s ease-in-out infinite;
  }
  .min-listen-eq {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 2px;
    height: 14px;
  }
  .min-eq-bar {
    display: block;
    width: 2px;
    height: calc(14px * var(--bar-scale, 0.32));
    min-height: 3.5px;
    border-radius: 999px;
    transform-origin: center;
    transition: height 80ms linear;
    animation: eqIdleRipple 1.2s ease-in-out infinite;
  }
  .min-eq-bar.bar-0 {
    background: linear-gradient(180deg, #60a5fa 0%, #2563eb 100%);
    animation-delay: 0ms;
  }
  .min-eq-bar.bar-1 {
    background: linear-gradient(180deg, #7dd3fc 0%, #0ea5e9 100%);
    animation-delay: 140ms;
  }
  .min-eq-bar.bar-2 {
    background: linear-gradient(180deg, #34d399 0%, #10b981 100%);
    animation-delay: 280ms;
  }

  /* The pill */
  .hud-pill {
    box-sizing: border-box;
    position: relative;
    pointer-events: auto;
    display: flex;
    align-items: center;
    gap: 6px;
    height: 38px;
    min-width: 0;
    max-width: 100%;
    padding: 0 5px;
    border-radius: 999px;
    background: var(--glass);
    border: 1px solid var(--hair);
    box-shadow: var(--specular), var(--lift);
    -webkit-backdrop-filter: blur(24px) saturate(180%);
    backdrop-filter: blur(24px) saturate(180%);
    color: var(--fg);
    cursor: grab;
    user-select: none;
    -webkit-user-select: none;
    animation: hkIn 260ms var(--spring) both;
  }
  .hud-pill:active {
    cursor: grabbing;
  }

  .pill-stretch-handle {
    position: absolute;
    left: 24%;
    right: 24%;
    height: 9px;
    display: flex;
    align-items: center;
    justify-content: center;
    cursor: ns-resize;
    z-index: 2;
    pointer-events: auto;
  }
  .pill-stretch-handle.edge-top {
    top: -4px;
  }
  .pill-stretch-handle.edge-bottom {
    bottom: -4px;
  }
  .pill-stretch-bar {
    width: 28px;
    height: 3px;
    border-radius: 999px;
    background: rgba(255, 255, 255, 0.52);
    opacity: 0;
    transform: scaleX(0.85);
    transition: opacity 150ms var(--ease), transform 150ms var(--ease);
  }
  .hud-pill:hover .pill-stretch-bar {
    opacity: 1;
  }
  .pill-stretch-handle:hover .pill-stretch-bar {
    opacity: 1;
    transform: scaleX(1.3);
  }

  /* State hairline: one quiet ring in the state colour */
  .hud-pill::after {
    content: '';
    position: absolute;
    inset: -1px;
    border-radius: inherit;
    pointer-events: none;
    border: 1px solid var(--ring, transparent);
    box-shadow: 0 0 0 3px var(--ring-soft, transparent);
    transition:
      border-color 240ms var(--ease),
      box-shadow 240ms var(--ease);
  }
  .hud-pill.mic-listening {
    background: linear-gradient(180deg, rgba(14, 38, 72, 0.95) 0%, rgba(10, 22, 44, 0.97) 100%);
    border-color: rgba(56, 189, 248, 0.9);
    --ring: rgba(56, 189, 248, 0.9);
    --ring-soft: transparent;
    box-shadow:
      inset 0 1px 0 rgba(125, 211, 252, 0.26),
      0 0 0 2.5px rgba(56, 189, 248, calc(0.22 + var(--mic-energy, 0) * 0.16)),
      0 0 12px rgba(27, 137, 228, calc(0.28 + var(--mic-energy, 0) * 0.22)),
      var(--lift);
  }
  .hud-pill.mic-listening::after {
    border-width: 1.5px;
  }
  .hud-pill.mic-listening .readout:not(.is-wake-awake):not(.is-barge-in) .readout-text:not(.streaming-text):not(.barge-in-text) {
    color: #f0f9ff;
    font-weight: 600;
  }
  .hud-pill.state-thinking,
  .hud-pill.state-acting {
    --ring: rgba(27, 137, 228, 0.34);
  }
  .hud-pill.state-checking {
    --ring: rgba(34, 211, 238, 0.4);
  }
  .hud-pill.state-yielded {
    --ring: rgba(245, 158, 11, 0.5);
    --ring-soft: rgba(245, 158, 11, 0.1);
  }
  .hud-pill.state-review_pause {
    --ring: rgba(244, 63, 94, 0.6);
    --ring-soft: rgba(244, 63, 94, 0.14);
  }
  .hud-pill.state-confirm {
    --ring: rgba(249, 115, 22, 0.6);
    --ring-soft: rgba(249, 115, 22, 0.14);
  }

  .orb-slot {
    display: inline-grid;
    place-items: center;
    flex: none;
    width: 30px;
    height: 30px;
  }
  .orb-btn {
    padding: 0;
    border: none;
    border-radius: 50%;
    background: transparent;
    cursor: pointer;
    transition: transform 90ms var(--ease);
  }
  .orb-btn:active {
    transform: scale(0.94);
  }

  .readout {
    display: flex;
    flex-direction: column;
    justify-content: center;
    gap: 1px;
    min-width: 0;
    flex: 0 1 auto;
    max-width: 180px;
    padding: 0;
  }
  /* Keep pill width fixed while partial voice words stream in so native ResizeObserver never shifts sideways. */
  .readout.is-streaming {
    flex: 0 0 180px;
    width: 180px;
  }
  .readout-line {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    animation: readoutIn 180ms var(--spring) both;
  }
  .readout-line.readout-streaming {
    animation: none;
    max-width: 100%;
    overflow: hidden;
    padding-left: 4px;
  }
  .readout-text.streaming-text {
    color: var(--fg-2);
    font-weight: 500;
  }
  .stream-ellipsis {
    color: var(--fg-3);
    margin-right: 2px;
  }
  .acc-word-in {
    display: inline;
    animation: acc-word-in 200ms cubic-bezier(0.23, 1, 0.32, 1) both;
  }
  @keyframes acc-word-in {
    from {
      opacity: 0;
    }
    to {
      opacity: 1;
    }
  }
  .readout-sub {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    min-width: 0;
    font-size: 10.5px;
    font-weight: 500;
    line-height: 1.15;
    color: var(--fg-3, rgba(255, 255, 255, 0.54));
  }
  .cap-dot {
    width: 5px;
    height: 5px;
    border-radius: 999px;
    flex-shrink: 0;
    background: #34d399;
    box-shadow: 0 0 6px rgba(52, 211, 153, 0.65);
  }
  .readout-sub.tone-muted .cap-dot {
    background: #f59e0b;
    box-shadow: 0 0 6px rgba(245, 158, 11, 0.55);
  }
  .readout-sub.tone-warn .cap-dot {
    background: #f87171;
    box-shadow: 0 0 6px rgba(248, 113, 113, 0.6);
  }
  .cap-text {
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
  }
  .dryrun-badge {
    display: inline-flex;
    align-items: center;
    flex: none;
    height: 15px;
    padding: 0 5px;
    border-radius: 999px;
    background: rgba(245, 158, 11, 0.16);
    border: 1px solid rgba(245, 158, 11, 0.38);
    color: #fcd34d;
    font-size: 9.5px;
    font-weight: 600;
    letter-spacing: 0.02em;
    line-height: 1;
    white-space: nowrap;
  }
  .readout-text {
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
    font-size: 13px;
    font-weight: 560;
    letter-spacing: -0.012em;
    color: var(--fg);
  }
  .readout.is-wake-standby .readout-text {
    color: var(--fg-3);
  }
  .readout.is-wake-awake .readout-text {
    color: #7dd3fc;
  }

  .listen-live-dot {
    flex: none;
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: #38bdf8;
    box-shadow:
      0 0 0 3px rgba(56, 189, 248, 0.28),
      0 0 10px rgba(56, 189, 248, 0.9);
    animation: liveDotPulse 1.5s ease-in-out infinite;
  }

  .listen-eq {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 2.5px;
    height: 18px;
    padding: 0 3px;
  }
  .listen-eq-bar {
    display: block;
    width: 2.5px;
    height: calc(18px * var(--bar-scale, 0.3));
    min-height: 4px;
    border-radius: 999px;
    transform-origin: center;
    transition: height 80ms linear;
    animation: eqIdleRipple 1.2s ease-in-out infinite;
  }
  .listen-eq-bar.bar-0 {
    background: linear-gradient(180deg, #60a5fa 0%, #2563eb 100%);
    animation-delay: 0ms;
  }
  .listen-eq-bar.bar-1 {
    background: linear-gradient(180deg, #38bdf8 0%, #1b89e4 100%);
    animation-delay: 110ms;
  }
  .listen-eq-bar.bar-2 {
    background: linear-gradient(180deg, #7dd3fc 0%, #0ea5e9 100%);
    animation-delay: 220ms;
  }
  .listen-eq-bar.bar-3 {
    background: linear-gradient(180deg, #2dd4bf 0%, #0ea5e9 100%);
    animation-delay: 330ms;
  }
  .listen-eq-bar.bar-4 {
    background: linear-gradient(180deg, #34d399 0%, #10b981 100%);
    animation-delay: 440ms;
  }

  .hk-key {
    display: inline-flex;
    align-items: center;
    flex: none;
    height: 19px;
    padding: 0 6px;
    border-radius: 5px;
    background: rgba(255, 255, 255, 0.07);
    border: 1px solid rgba(255, 255, 255, 0.1);
    border-bottom-color: rgba(255, 255, 255, 0.05);
    box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.06);
    color: var(--fg-2);
    font: 500 11px/1 var(--mono);
    letter-spacing: 0;
    white-space: nowrap;
  }
  .hk-key.dark {
    background: rgba(17, 19, 24, 0.08);
    border-color: rgba(17, 19, 24, 0.14);
    box-shadow: none;
    color: rgba(17, 19, 24, 0.66);
  }

  .yield-resume-btn {
    flex: none;
    height: 26px;
    padding: 0 11px;
    border-radius: 999px;
    border: none;
    background: var(--amber);
    color: #1f1300;
    font-size: 12.5px;
    font-weight: 650;
    cursor: pointer;
    transition:
      transform 120ms var(--ease),
      background-color 120ms var(--ease);
  }
  .yield-resume-btn:hover {
    background: #fbbf24;
    transform: translateY(-1px);
  }
  .yield-resume-btn:active {
    transform: scale(0.98);
  }

  .timer {
    flex: none;
    padding: 0 2px;
    color: var(--fg-3);
    font: 500 12px/1 var(--mono);
    font-variant-numeric: tabular-nums;
    letter-spacing: 0;
  }

  .step-chip {
    flex: none;
    display: inline-flex;
    align-items: center;
    height: 20px;
    padding: 0 7px;
    border-radius: 999px;
    background: rgba(255, 255, 255, 0.06);
    border: 1px solid rgba(255, 255, 255, 0.11);
    color: var(--fg-3);
    font: 500 10.5px/1 var(--mono);
    font-variant-numeric: tabular-nums;
    letter-spacing: 0.01em;
    white-space: nowrap;
    animation: readoutIn 180ms var(--spring) both;
  }

  .funnel-badge {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 20px;
    max-width: 180px;
    padding: 0 8px 0 6px;
    border-radius: 999px;
    background: rgba(27, 137, 228, 0.16);
    border: 1px solid rgba(27, 137, 228, 0.36);
    color: #c5e5ff;
    font: 560 11px/1 var(--mono);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    animation: readoutIn 180ms var(--spring) both;
  }
  .funnel-text {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .funnel-hairline {
    position: absolute;
    left: 16px;
    right: 16px;
    bottom: 0;
    height: 2px;
    border-radius: 999px;
    overflow: hidden;
    pointer-events: none;
    background: rgba(27, 137, 228, 0.16);
  }
  .funnel-hairline-shimmer,
  .funnel-hairline-fill {
    position: absolute;
    inset: 0;
    display: block;
    border-radius: inherit;
    opacity: 0;
    transition: opacity 200ms cubic-bezier(0.23, 1, 0.32, 1);
  }
  .funnel-hairline-shimmer {
    width: 44%;
    background: linear-gradient(
      90deg,
      transparent 0%,
      color-mix(in srgb, var(--sapphire) 28%, transparent) 22%,
      var(--sapphire) 52%,
      #7ec0fa 68%,
      color-mix(in srgb, var(--sapphire) 22%, transparent) 86%,
      transparent 100%
    );
    will-change: transform;
  }
  .funnel-hairline-shimmer.active {
    opacity: 1;
    animation: hairlineShimmer 1.35s cubic-bezier(0.4, 0, 0.2, 1) infinite;
  }
  .funnel-hairline-fill {
    width: 100%;
    transform-origin: left center;
    background: linear-gradient(90deg, var(--sapphire) 0%, #5aaaf3 72%, #a9d0fa 100%);
    transition:
      transform 280ms cubic-bezier(0.23, 1, 0.32, 1),
      opacity 200ms cubic-bezier(0.23, 1, 0.32, 1);
  }
  .funnel-hairline-fill.active {
    opacity: 1;
  }
  .clear-overlays-chip {
    flex: none;
    display: inline-flex;
    align-items: center;
    height: 20px;
    padding: 0 8px;
    border-radius: 999px;
    border: 1px solid rgba(148, 163, 184, 0.28);
    background: rgba(255, 255, 255, 0.06);
    color: rgba(226, 232, 240, 0.88);
    font: 600 10.5px/1 var(--mono);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
    cursor: pointer;
    transition: background-color 120ms ease, border-color 120ms ease, color 120ms ease;
  }
  .clear-overlays-chip:hover {
    background: rgba(244, 63, 94, 0.2);
    border-color: rgba(251, 113, 133, 0.45);
    color: #ffe4e6;
  }
  .readout.is-barge-in .barge-in-text {
    color: #7dd3fc;
    animation: bargeInPulse 520ms ease-out;
  }
  .is-interim {
    opacity: 0.72;
  }
  .interim-caret {
    display: inline-block;
    width: 2px;
    height: 0.9em;
    margin-left: 3px;
    vertical-align: -0.1em;
    border-radius: 1px;
    background: var(--sapphire);
    animation: caretPulse 900ms ease-in-out infinite;
  }
  .inline-code {
    font-family: var(--mono);
    font-size: 0.9em;
    padding: 0.05em 0.35em;
    border-radius: 4px;
    background: rgba(255, 255, 255, 0.09);
    border: 1px solid rgba(255, 255, 255, 0.12);
    color: #dbeafe;
  }
  .inline-bullet {
    color: var(--sapphire);
    font-weight: 700;
  }
  @keyframes hairlineShimmer {
    0% {
      transform: translateX(-110%);
    }
    100% {
      transform: translateX(260%);
    }
  }
  @keyframes caretPulse {
    0%,
    100% {
      opacity: 0.25;
    }
    50% {
      opacity: 1;
    }
  }
  @keyframes bargeInPulse {
    0% {
      opacity: 0.45;
      transform: translateY(1px);
    }
    100% {
      opacity: 1;
      transform: none;
    }
  }
  .funnel-badge.is-proactive {
    background: rgba(16, 185, 129, 0.14);
    border-color: rgba(16, 185, 129, 0.36);
    color: #a7f3d0;
  }
  .funnel-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    flex: none;
    background: var(--sapphire);
  }
  .funnel-badge.is-proactive .funnel-dot {
    background: #34d399;
    box-shadow: 0 0 6px rgba(52, 211, 153, 0.7);
  }
  .ambient-badge {
    flex: none;
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 20px;
    padding: 0 8px 0 6px;
    border-radius: 999px;
    background: rgba(148, 163, 184, 0.14);
    border: 1px solid rgba(148, 163, 184, 0.32);
    color: #cbd5e1;
    font: 540 11px/1 var(--mono);
    white-space: nowrap;
    animation: readoutIn 180ms var(--spring) both;
  }
  .ambient-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    flex: none;
    background: #94a3b8;
  }

  .pill-rule {
    flex: none;
    width: 1px;
    height: 16px;
    background: var(--hair-2);
  }

  .pill-controls {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    flex: none;
  }

  .hk-icon {
    width: 28px;
    height: 28px;
    border-radius: 50%;
    border: none;
    background: transparent;
    color: var(--fg-2);
    display: inline-grid;
    place-items: center;
    padding: 0;
    cursor: pointer;
    transition:
      background-color 120ms var(--ease),
      color 120ms var(--ease),
      transform 90ms var(--ease),
      box-shadow 120ms var(--ease);
  }
  .hk-icon:hover {
    background: rgba(255, 255, 255, 0.08);
    color: #ffffff;
  }
  .hk-icon:active {
    transform: scale(0.92);
  }
  .hk-icon.active {
    background: rgba(59, 130, 246, 0.2);
    color: #cfe0ff;
    box-shadow: inset 0 0 0 1px rgba(59, 130, 246, 0.45);
  }
  .hk-icon.mic-live {
    background: linear-gradient(135deg, #2563eb 0%, #0ea5e9 100%);
    color: #ffffff;
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.3),
      0 0 0 2.5px rgba(56, 189, 248, 0.34),
      0 2px 8px rgba(14, 165, 233, 0.42);
  }
  .hk-icon.mic-live:hover {
    background: linear-gradient(135deg, #3b82f6 0%, #38bdf8 100%);
    color: #ffffff;
  }
  .hk-icon.stop {
    color: #fda4af;
  }
  .hk-icon.stop:hover {
    background: var(--coral);
    color: #ffffff;
  }
  .minimize-inline-btn {
    color: var(--fg-3);
  }
  .minimize-inline-btn:hover {
    background: rgba(255, 255, 255, 0.08);
    color: var(--fg);
  }

  /* One card grammar for everything below the pill */
  .hk-card,
  .hk-gate,
  .composer-bar {
    pointer-events: auto;
    position: relative;
    width: var(--card-w);
    max-width: 100%;
    box-sizing: border-box;
    border-radius: 16px;
    background: var(--glass-solid);
    border: 1px solid var(--hair);
    box-shadow: var(--specular), var(--lift);
    -webkit-backdrop-filter: blur(24px) saturate(180%);
    backdrop-filter: blur(24px) saturate(180%);
    animation: hkIn 220ms var(--spring) both;
  }
  .hud-viewport.native .hud-stack,
  .hud-viewport.native .hud-pill,
  .hud-viewport.native .hk-card,
  .hud-viewport.native .hk-gate,
  .hud-viewport.native .composer-bar {
    max-width: none;
  }
  /* Transparent native WKWebView cannot blur apps behind it; skip GPU backdrop readback. */
  .hud-viewport.native .hud-minimized,
  .hud-viewport.native .hud-pill,
  .hud-viewport.native .hk-card,
  .hud-viewport.native .hk-gate,
  .hud-viewport.native .composer-bar {
    -webkit-backdrop-filter: none;
    backdrop-filter: none;
  }

  .hk-card {
    --tone: var(--sapphire);
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: center;
    gap: 10px;
    padding: 9px 9px 9px 10px;
    color: #e9ecf2;
    overflow: hidden;
  }
  .hk-card.tone-ok {
    --tone: var(--emerald);
  }
  .hk-card.tone-warn {
    --tone: var(--amber);
  }
  .hk-card.tone-danger {
    --tone: var(--coral);
    border-color: rgba(244, 63, 94, 0.28);
  }

  .hk-chip {
    width: 26px;
    height: 26px;
    border-radius: 8px;
    display: inline-grid;
    place-items: center;
    color: var(--tone);
    background: color-mix(in srgb, var(--tone) 16%, transparent);
    box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--tone) 28%, transparent);
  }
  .hk-copy {
    min-width: 0;
    font-size: 13px;
    font-weight: 500;
    line-height: 1.4;
    letter-spacing: -0.005em;
    overflow: hidden;
    text-overflow: ellipsis;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    line-clamp: 2;
    -webkit-box-orient: vertical;
  }
  .mono {
    font-family: var(--mono);
    font-size: 12px;
    color: var(--fg);
  }
  .hk-actions {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    flex: none;
  }
  .hk-act {
    height: 28px;
    padding: 0 11px;
    border-radius: 8px;
    border: 1px solid var(--hair-2);
    background: rgba(255, 255, 255, 0.06);
    color: var(--fg);
    font-size: 12.5px;
    font-weight: 560;
    white-space: nowrap;
    cursor: pointer;
    transition:
      transform 120ms var(--ease),
      background-color 120ms var(--ease),
      border-color 120ms var(--ease);
  }
  .hk-act:hover {
    transform: translateY(-1px);
    background: rgba(255, 255, 255, 0.11);
    border-color: rgba(255, 255, 255, 0.18);
  }
  .hk-act:active {
    transform: scale(0.98);
  }
  .hk-act.primary {
    background: #2563ff;
    border-color: transparent;
    color: #ffffff;
    box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.16);
  }
  .hk-act.primary:hover {
    background: #3b74ff;
  }

  .hk-dismiss {
    width: 24px;
    height: 24px;
    flex: none;
    border-radius: 50%;
    border: none;
    background: transparent;
    color: var(--fg-3);
    display: inline-grid;
    place-items: center;
    padding: 0;
    cursor: pointer;
    transition:
      background-color 120ms var(--ease),
      color 120ms var(--ease),
      transform 90ms var(--ease);
  }
  .hk-dismiss:hover {
    background: rgba(255, 255, 255, 0.1);
    color: #ffffff;
  }
  .hk-dismiss:active {
    transform: scale(0.92);
  }

  .clip-drain {
    position: absolute;
    left: 0;
    right: 0;
    bottom: 0;
    height: 2px;
    background: var(--emerald);
    opacity: 0.7;
    transform-origin: left center;
    animation: drain linear forwards;
  }

  .starter-card {
    display: flex;
    flex-direction: column;
    align-items: stretch;
    gap: 8px;
    padding: 12px;
    width: min(320px, var(--card-w));
  }

  .starter-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .starter-title {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    font-weight: 600;
    color: var(--fg);
  }

  .starter-list {
    display: flex;
    flex-direction: column;
    gap: 5px;
  }

  .starter-item {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 2px;
    width: 100%;
    padding: 7px 10px;
    border: 1px solid var(--hair);
    border-radius: 9px;
    background: rgba(255, 255, 255, 0.04);
    color: var(--fg);
    text-align: left;
    cursor: pointer;
    transition: background 120ms var(--ease), border-color 120ms var(--ease);
  }

  .starter-item:hover {
    background: rgba(27, 137, 228, 0.16);
    border-color: rgba(27, 137, 228, 0.45);
  }

  .starter-item-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--fg);
  }

  .starter-item-sub {
    font-size: 11px;
    color: var(--fg-3);
  }

  .starter-foot {
    display: flex;
    justify-content: flex-end;
    padding-top: 2px;
  }

  .starter-settings-btn {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 4px 8px;
    border: none;
    border-radius: 6px;
    background: transparent;
    color: var(--fg-2);
    font-size: 11px;
    cursor: pointer;
  }

  .starter-settings-btn:hover {
    background: var(--bg-elevated);
    color: var(--fg);
  }

  /* Live caption: compact single-row pill for short lines, stacked full-width reader card for long replies */
  .hk-card.live-caption {
    grid-template-columns: auto minmax(0, 1fr);
    align-items: baseline;
    padding: 9px 14px;
    gap: 8px;
  }
  .hk-card.live-caption.has-dismiss {
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: center;
    padding: 8px 10px 8px 14px;
    pointer-events: auto;
  }
  .hk-card.live-caption.is-long {
    display: flex;
    flex-direction: column;
    align-items: stretch;
    gap: 0;
    width: min(440px, calc(100vw - 32px));
    padding: 0;
    border-radius: 16px;
    border-color: rgba(255, 255, 255, 0.13);
    pointer-events: auto;
  }
  /* Fixed native widths break ResizeObserver <-> HudPanel shrink feedback loops. */
  .hud-viewport.native .hk-card.live-caption.is-long {
    width: 440px;
  }
  .caption-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 8px 8px 7px 14px;
    border-bottom: 1px solid rgba(255, 255, 255, 0.07);
    background: rgba(255, 255, 255, 0.02);
  }
  .caption-actions {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    flex-shrink: 0;
  }
  .caption-dot {
    width: 6px;
    height: 6px;
    border-radius: 999px;
    background: var(--sapphire);
    box-shadow: 0 0 8px rgba(27, 137, 228, 0.55);
    flex-shrink: 0;
  }
  .caption-role {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
    font-size: 11.5px;
    font-weight: 600;
    letter-spacing: 0.005em;
    color: #93c5fd;
  }
  .caption-role.is-user {
    color: rgba(255, 255, 255, 0.62);
  }
  .caption-body {
    padding: 11px 6px 13px 14px;
  }
  .caption-text {
    min-width: 0;
    font-size: 13px;
    line-height: 1.5;
    color: var(--fg);
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    text-wrap: pretty;
    max-height: 240px;
    overflow-y: auto;
    user-select: text;
    -webkit-user-select: text;
  }
  .hk-card.live-caption.is-long .caption-text {
    display: block;
    font-size: 13.5px;
    line-height: 1.56;
    letter-spacing: -0.005em;
    color: #f1f3f7;
    max-height: 260px;
    padding-right: 10px;
  }
  .caption-action-btn,
  .caption-dismiss {
    color: var(--fg-3);
  }
  .caption-action-btn:hover,
  .caption-dismiss:hover {
    color: var(--fg);
  }

  /* Unified Window Mode: the exact same floating pill extended into a resizable top-right panel */
  .hud-viewport.window-mode {
    padding: 0;
    align-items: stretch;
    justify-content: stretch;
    pointer-events: auto;
  }
  .hud-stack.window-shell {
    box-sizing: border-box;
    display: flex;
    flex-direction: column;
    align-items: stretch;
    gap: 0;
    width: 100%;
    height: 100%;
    pointer-events: auto;
    background: var(--bg-ground);
    border: 1px solid var(--hair);
    border-radius: 13px;
    overflow: hidden;
    box-shadow: var(--specular);
  }
  .hud-stack.window-shell .hud-pill {
    box-sizing: border-box;
    width: 100%;
    height: 44px;
    border-radius: 0;
    border: none;
    border-bottom: 1px solid var(--hair);
    background: var(--bg-surface);
    box-shadow: var(--specular);
    flex: none;
    padding: 0 8px 0 10px;
    animation: none;
  }
  .hud-stack.window-shell .hud-pill::after {
    display: none;
  }
  .hud-stack.window-shell .readout,
  .hud-stack.window-shell .readout.is-streaming {
    flex: 1 1 auto;
    width: auto;
    min-width: 68px;
    max-width: none;
  }
  .hud-stack.window-shell .funnel-badge {
    flex: 0 1 auto;
    min-width: 0;
    max-width: 140px;
  }
  .hud-stack.window-shell .hk-card,
  .hud-stack.window-shell .hk-gate {
    width: auto;
    margin: 8px 12px 0;
    flex: none;
  }
  .window-transcript {
    flex: 1 1 auto;
    min-height: 0;
    overflow-y: auto;
    padding: 14px 14px 12px;
    display: flex;
    flex-direction: column;
    gap: 11px;
    user-select: text;
    -webkit-user-select: text;
    scrollbar-width: thin;
    scrollbar-color: rgba(255, 255, 255, 0.16) transparent;
  }
  .window-transcript::-webkit-scrollbar,
  .caption-text::-webkit-scrollbar,
  .toast-text::-webkit-scrollbar {
    width: 4px;
  }
  .window-transcript::-webkit-scrollbar-track,
  .caption-text::-webkit-scrollbar-track,
  .toast-text::-webkit-scrollbar-track {
    background: transparent;
  }
  .window-transcript::-webkit-scrollbar-thumb,
  .caption-text::-webkit-scrollbar-thumb,
  .toast-text::-webkit-scrollbar-thumb {
    background: rgba(255, 255, 255, 0.16);
    border-radius: 999px;
  }
  .window-transcript::-webkit-scrollbar-thumb:hover,
  .caption-text::-webkit-scrollbar-thumb:hover,
  .toast-text::-webkit-scrollbar-thumb:hover {
    background: rgba(255, 255, 255, 0.3);
  }
  .window-empty {
    margin: auto;
    padding: 12px 16px;
    font-size: 12.5px;
    line-height: 1.5;
    color: var(--fg-3);
    text-align: center;
    user-select: none;
  }
  .empty-kbd {
    display: inline-flex;
    align-items: center;
    padding: 1px 5px;
    margin: 0 2px;
    border-radius: 5px;
    border: 1px solid var(--hair-2);
    background: var(--bg-elevated);
    font: 540 11px/1.3 var(--mono);
    color: var(--fg-2);
  }
  .wt-row {
    display: flex;
    position: relative;
  }
  .wt-user {
    justify-content: flex-end;
  }
  .wt-user-bubble {
    max-width: 82%;
    padding: 7px 11px;
    border-radius: 13px 13px 4px 13px;
    background: var(--bg-elevated);
    border: 1px solid rgba(255, 255, 255, 0.08);
    color: var(--fg);
    font-size: 12.75px;
    line-height: 1.46;
    letter-spacing: -0.005em;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  .wt-assistant {
    align-items: flex-start;
    padding-right: 26px;
  }
  .wt-assistant-text {
    max-width: 62ch;
    font-size: 13px;
    line-height: 1.54;
    letter-spacing: -0.006em;
    color: rgba(243, 245, 249, 0.93);
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    min-width: 0;
    flex: 1 1 auto;
  }
  .wt-copy {
    position: absolute;
    top: 1px;
    right: 0;
    width: 24px;
    height: 24px;
    border: 1px solid transparent;
    border-radius: 6px;
    background: transparent;
    color: var(--fg-3);
    display: inline-grid;
    place-items: center;
    cursor: pointer;
    opacity: 0;
    transform: scale(0.94);
    transition: opacity 120ms var(--ease), transform 120ms var(--ease), background-color 120ms var(--ease), color 120ms var(--ease);
  }
  .wt-assistant:hover .wt-copy,
  .wt-copy:focus-visible {
    opacity: 1;
    transform: scale(1);
  }
  .wt-copy:hover {
    background: var(--bg-elevated);
    border-color: var(--hair);
    color: var(--fg);
  }
  .wt-ambient {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    align-self: flex-start;
    max-width: 100%;
    padding: 4px 9px;
    border-radius: 999px;
    background: rgba(148, 163, 184, 0.09);
    border: 1px solid var(--hair);
    color: var(--fg-3);
    font-size: 11px;
    line-height: 1.35;
    overflow-wrap: anywhere;
  }
  .wt-thinking {
    display: inline-flex;
    align-items: center;
    gap: 7px;
    font-size: 13px;
    color: var(--fg-3);
  }
  .wt-thinking-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--sapphire);
    animation: hkFade 900ms ease-in-out infinite alternate;
  }
  .composer-bar.window-composer {
    width: auto;
    flex: none;
    margin: 4px 10px 10px;
    height: 38px;
    border-radius: 11px;
    border: 1px solid var(--hair);
    background: var(--bg-surface);
    padding: 0 5px 0 11px;
    box-shadow: none;
    animation: none;
  }
  .composer-bar.window-composer:focus-within {
    border-color: rgba(59, 130, 246, 0.5);
  }
  .composer-bar.window-composer .composer-input {
    font-size: 13px;
  }
  .composer-bar.window-composer .composer-send {
    width: 28px;
    height: 28px;
  }

  /* Response toast */
  .response-toast {
    width: min(468px, 100%);
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: start;
    padding: 12px 10px 12px 14px;
  }
  .hud-viewport.native .response-toast {
    width: 468px;
  }
  .response-toast.is-fading {
    animation: toastFadeOut 350ms ease-out forwards;
    pointer-events: none;
  }
  @keyframes toastFadeOut {
    from {
      opacity: 1;
    }
    to {
      opacity: 0;
    }
  }
  .toast-text {
    margin: 0;
    font-size: 14px;
    line-height: 1.45;
    font-weight: 500;
    letter-spacing: -0.008em;
    color: inherit;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    text-wrap: pretty;
    max-height: 220px;
    overflow-y: auto;
    user-select: text;
    -webkit-user-select: text;
  }
  .response-toast .hk-dismiss {
    color: inherit;
    opacity: 0.6;
  }
  .response-toast .hk-dismiss:hover {
    opacity: 1;
  }

  /* Command bar */
  .composer-bar {
    display: flex;
    align-items: center;
    gap: 4px;
    height: 46px;
    padding: 0 6px 0 16px;
    border-radius: 23px;
  }
  .composer-bar:focus-within {
    border-color: rgba(59, 130, 246, 0.45);
  }
  .composer-input {
    flex: 1 1 auto;
    min-width: 0;
    height: 100%;
    border: none;
    outline: none;
    background: transparent;
    color: var(--fg);
    font-size: 14px;
    font-family: inherit;
    letter-spacing: -0.008em;
    caret-color: var(--sapphire);
  }
  .composer-input:focus-visible {
    box-shadow: none;
  }
  .composer-input::placeholder {
    color: var(--fg-3);
  }
  .composer-icon,
  .composer-send {
    flex: none;
    width: 34px;
    height: 34px;
    border-radius: 50%;
    border: none;
    display: inline-grid;
    place-items: center;
    padding: 0;
    cursor: pointer;
    transition:
      background-color 120ms var(--ease),
      color 120ms var(--ease),
      transform 90ms var(--ease),
      opacity 120ms var(--ease);
  }
  .composer-icon {
    background: transparent;
    color: var(--fg-3);
  }
  .composer-icon:hover {
    background: rgba(255, 255, 255, 0.08);
    color: var(--fg);
  }
  .composer-icon.active {
    color: #cfe0ff;
    background: rgba(59, 130, 246, 0.2);
  }
  .composer-send {
    background: #2563ff;
    color: #ffffff;
  }
  .composer-send:hover:not(:disabled) {
    background: #3b74ff;
  }
  .composer-send:active:not(:disabled),
  .composer-icon:active {
    transform: scale(0.92);
  }
  .composer-send:disabled {
    background: rgba(255, 255, 255, 0.08);
    color: var(--fg-3);
    cursor: default;
  }

  /* Safety gates */
  .hk-gate {
    display: flex;
    flex-direction: column;
    gap: 10px;
    padding: 14px;
    overflow: hidden;
  }
  .gate-title {
    font-size: 15px;
    font-weight: 620;
    line-height: 1.3;
    letter-spacing: -0.015em;
    color: #ffffff;
    overflow-wrap: anywhere;
  }
  .gate-reason {
    margin: 0;
    font-size: 13px;
    line-height: 1.45;
    color: var(--fg-2);
  }
  .gate-actions {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 8px;
    margin-top: 2px;
  }
  .gate-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 8px;
    height: 36px;
    padding: 0 14px;
    border-radius: 10px;
    border: 1px solid transparent;
    font-size: 13.5px;
    font-weight: 620;
    letter-spacing: -0.008em;
    cursor: pointer;
    transition:
      transform 120ms var(--ease),
      background-color 120ms var(--ease),
      border-color 120ms var(--ease),
      color 120ms var(--ease);
  }
  .gate-btn:active {
    transform: scale(0.98);
  }
  .gate-btn.ghost {
    background: rgba(255, 255, 255, 0.07);
    border-color: var(--hair-2);
    color: var(--fg);
  }
  .gate-btn.ghost:hover {
    transform: translateY(-1px);
    background: rgba(255, 255, 255, 0.12);
    border-color: rgba(255, 255, 255, 0.2);
  }
  .gate-btn.ghost:active {
    transform: scale(0.98);
  }
  .prob-badge {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 20px;
    padding: 0 7px;
    border-radius: 6px;
    background: rgba(255, 255, 255, 0.06);
    border: 1px solid var(--hair);
    color: var(--fg-2);
    font: 500 11px/1 var(--mono);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  .prob-badge b {
    font-weight: 600;
    color: #ffffff;
  }

  /* Review pause: coral glass */
  .review-pause {
    background: linear-gradient(180deg, rgba(56, 13, 24, 0.97), rgba(24, 10, 15, 0.97));
    border-color: rgba(251, 113, 133, 0.3);
    padding-bottom: 16px;
  }
  .rp-row {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr);
    gap: 12px;
    align-items: start;
  }
  .rp-ring {
    position: relative;
    width: 40px;
    height: 40px;
    flex: none;
  }
  .rp-ring svg {
    display: block;
  }
  .rp-secs {
    position: absolute;
    inset: 0;
    display: grid;
    place-items: center;
    font: 600 15px/1 var(--mono);
    font-variant-numeric: tabular-nums;
    color: #ffe4e8;
  }
  .rp-copy {
    display: flex;
    flex-direction: column;
    gap: 3px;
    min-width: 0;
  }
  .rp-kicker {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    font-size: 12px;
    font-weight: 560;
    color: #fda4af;
  }
  .tabular {
    font-family: var(--mono);
    font-variant-numeric: tabular-nums;
  }
  .prob-badge.coral {
    border-color: rgba(251, 113, 133, 0.22);
    background: rgba(244, 63, 94, 0.1);
  }
  .gate-btn.cancel {
    background: #fff5f6;
    color: #111318;
  }
  .gate-btn.cancel:hover {
    transform: translateY(-1px);
    background: #ffffff;
  }
  .gate-btn.cancel:active {
    transform: scale(0.98);
  }
  .rp-bar {
    position: absolute;
    left: 0;
    right: 0;
    bottom: 0;
    height: 3px;
    background: linear-gradient(90deg, #f43f5e, #fb7185);
    transform-origin: left center;
    transition: transform 60ms linear;
  }

  /* Confirm shield: amber glass, opacity-only entrance so the reported Allow rect is exact. */
  .confirm-card {
    background: linear-gradient(180deg, rgba(50, 30, 9, 0.97), rgba(23, 14, 8, 0.97));
    border-color: rgba(245, 158, 11, 0.36);
    animation-name: hkFade;
  }
  .confirm-card::before {
    content: '';
    position: absolute;
    inset: 0 0 auto 0;
    height: 2px;
    background: linear-gradient(90deg, #f59e0b, #f97316 55%, #f43f5e);
  }
  .shield-head {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .shield-mark {
    width: 24px;
    height: 24px;
    border-radius: 7px;
    display: inline-grid;
    place-items: center;
    background: rgba(245, 158, 11, 0.18);
    box-shadow: inset 0 0 0 1px rgba(245, 158, 11, 0.4);
    color: #fbbf24;
    flex: none;
  }
  .shield-label {
    flex: 1 1 auto;
    font-size: 12.5px;
    font-weight: 620;
    color: #fcd34d;
    letter-spacing: -0.005em;
  }
  .gate-btn.allow {
    background: var(--amber);
    color: #1f1300;
    box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.3);
  }
  /* No hover translate on Allow: the native layer validates clicks against its resting rect. */
  .gate-btn.allow:hover {
    background: #fbbf24;
  }
  .shield-foot {
    margin: 0;
    font-size: 12px;
    color: var(--fg-3);
  }
  .target-preview {
    display: flex;
    justify-content: flex-start;
  }
  .target-preview-frame {
    position: relative;
    display: inline-block;
    line-height: 0;
    max-width: 100%;
    border-radius: 8px;
    overflow: hidden;
    border: 1px solid rgba(255, 255, 255, 0.14);
    background: rgba(0, 0, 0, 0.35);
    box-shadow: 0 2px 10px rgba(0, 0, 0, 0.35);
  }
  .target-preview-img {
    display: block;
    width: auto;
    max-width: 100%;
    max-height: 120px;
    height: auto;
    user-select: none;
    -webkit-user-select: none;
    pointer-events: none;
  }
  .target-crosshair {
    position: absolute;
    width: 18px;
    height: 18px;
    border-radius: 50%;
    transform: translate(-50%, -50%);
    pointer-events: none;
    border: 2.5px solid #145aff;
    box-shadow:
      0 0 0 1.5px #ffffff,
      inset 0 0 0 1.5px #ffffff,
      0 1px 4px rgba(0, 0, 0, 0.65);
  }
  .target-crosshair::after {
    content: '';
    position: absolute;
    top: 50%;
    left: 50%;
    width: 4px;
    height: 4px;
    border-radius: 50%;
    background: #145aff;
    box-shadow: 0 0 0 1px #ffffff;
    transform: translate(-50%, -50%);
  }

  @keyframes hkIn {
    from {
      opacity: 0;
      transform: translateY(-6px) scale(0.98);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }

  @keyframes hkFade {
    from {
      opacity: 0;
    }
    to {
      opacity: 1;
    }
  }

  @keyframes readoutIn {
    from {
      opacity: 0;
      transform: translateY(3px);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }

  @keyframes drain {
    from {
      transform: scaleX(1);
    }
    to {
      transform: scaleX(0);
    }
  }

  @keyframes liveDotPulse {
    0%,
    100% {
      transform: scale(0.92);
      opacity: 0.8;
    }
    50% {
      transform: scale(1.16);
      opacity: 1;
    }
  }

  @keyframes eqIdleRipple {
    0%,
    100% {
      transform: scaleY(0.84);
      opacity: 0.85;
    }
    50% {
      transform: scaleY(1.24);
      opacity: 1;
    }
  }

  @keyframes minSonar {
    0% {
      transform: scale(0.98);
      opacity: 0.78;
    }
    100% {
      transform: scale(1.18);
      opacity: 0;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .hud-pill,
    .hud-minimized,
    .hud-minimized.mic-listening::after,
    .hud-minimized.mic-listening .min-live,
    .min-eq-bar,
    .listen-live-dot,
    .listen-eq-bar,
    .hk-card,
    .hk-gate,
    .composer-bar,
    .readout-line,
    .step-chip,
    .acc-word-in,
    .funnel-badge,
    .ambient-badge,
    .readout.is-barge-in .barge-in-text,
    .interim-caret,
    .funnel-hairline-shimmer.active,
    .wt-thinking-dot,
    .clip-drain,
    .response-toast.is-fading {
      animation: none;
    }
    .funnel-hairline-shimmer.active {
      width: 100%;
      transform: none;
      background: rgba(27, 137, 228, 0.45);
    }
    .hud-stack,
    .pill-stretch-bar,
    .min-eq-bar,
    .listen-eq-bar,
    .wt-copy,
    .rp-bar,
    .funnel-hairline-shimmer,
    .funnel-hairline-fill {
      transition: none;
    }
  }
</style>
