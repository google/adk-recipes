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

// Pure ADK Computer Use state reducer, overlay updates, and strict SVG data-URI sanitizer.
// No DOM/Svelte reactivity dependencies except DOMPurify for SVG sanitization.

import DOMPurify from "dompurify";
import {
  DEFAULT_SETTINGS,
  MAX_CARD_HEIGHT,
  MAX_CARD_WIDTH,
  type ActionCommand,
  type Annotation,
  type BackendInfo,
  type CardPatch,
  type ComputerUseMode,
  type ComputerUseOrbState,
  type ComputerUseSettings,
  type OverlayCard,
  type OverlayEvent,
  type OverlaySnapshot,
  type SafetyResolution,
  type SafetyVerdict,
  type VoiceActivationMode,
  type WsServerFrame,
} from "./protocol.ts";

export interface PendingSafety {
  verdict: SafetyVerdict;
  action: ActionCommand | null;
  receivedAt: number;
}

export interface SafetyTargetPreview {
  src: string;
  xPct: number;
  yPct: number;
}

const BASE64_RE = /^[A-Za-z0-9+/]+=*$/;

export function safetyTargetPreview(
  verdict: SafetyVerdict | null | undefined,
): SafetyTargetPreview | null {
  if (!verdict || typeof verdict.target_crop_b64 !== "string") return null;
  const clean = verdict.target_crop_b64.replace(/\s+/g, "");
  if (!clean || !BASE64_RE.test(clean)) return null;
  const clampPct = (v: unknown): number => {
    if (typeof v !== "number" || !Number.isFinite(v)) return 0;
    return Math.max(0, Math.min(100, v));
  };
  return {
    src: `data:image/jpeg;base64,${clean}`,
    xPct: clampPct(verdict.target_crop_x),
    yPct: clampPct(verdict.target_crop_y),
  };
}

export interface SafetyHistoryItem {
  verdict: SafetyVerdict;
  action: ActionCommand | null;
  resolution?: SafetyResolution;
  ts: number;
}

export interface TranscriptEntry {
  id: string;
  role: "user" | "computer_use";
  text: string;
  final: boolean;
  ts: number;
  optimistic?: boolean;
}

export type HostNoticeKind =
  | "capture_error"
  | "audio_error"
  | "injection_denied"
  | "connection_state"
  | "permissions";

export interface HostNotice {
  id: string;
  kind: HostNoticeKind;
  message: string;
  severity: "warn" | "error" | "info";
  actionLabel?: string;
  action?: "openPermissions" | "openPairing";
  ts: number;
}

export interface SessionNotice {
  kind: "idle_pause" | "long_session";
  message: string;
  elapsedS: number;
  idleS: number;
  muted: boolean;
  ts: number;
}

export interface MemoryProposal {
  id: string;
  fact: string;
  receivedAt: number;
}

export interface ClipToast {
  clipPath: string;
  filename: string;
  mode: string;
  ts: number;
}

export interface FunnelBadge {
  label: string;
  goal: string;
  source: string;
  kind: string;
  stepIndex: number;
  totalSteps: number;
  proactive: boolean;
  arbitrated: boolean;
  summary: string;
  ts: number;
}

export interface AmbientBadge {
  label: string;
  reason: string;
  text: string;
  ts: number;
}

export const IDLE_PAUSE_THRESHOLD_S = 180;
export const LONG_SESSION_THRESHOLD_S = 3600;
export const AMBIENT_BADGE_TTL_MS = 4_000;
export const BARGE_IN_FLASH_MS = 2_400;
export const OPTIMISTIC_PLANNING_MS = 900;
export const OPTIMISTIC_STATE_GRACE_MS = 1_500;
export const OPTIMISTIC_TIMEOUT_MS = 10_000;
export const LIVE_ACTION_TTL_MS = 4_000;
export const PROGRESS_PULSE_TTL_MS = 12_000;
export const OVERLAY_EDGE_MARGIN = 8;

/** Splits streaming text into word+trailing-space chunks for ACC v2 `.acc-word-in` fades. */
export function splitStreamWords(text: string): string[] {
  if (!text) return [];
  return text.match(/\S+\s*|\s+/g) ?? [text];
}

const ACTION_TICKER_MAP: Record<string, string> = {
  click: "Clicking…",
  left_click: "Clicking…",
  double_click: "Clicking…",
  triple_click: "Clicking…",
  right_click: "Clicking…",
  middle_click: "Clicking…",
  ax_press: "Clicking…",
  press: "Clicking…",
  click_element: "Clicking…",
  type_text: "Typing…",
  type: "Typing…",
  press_key: "Typing…",
  key: "Typing…",
  hotkey: "Typing…",
  shortcut: "Typing…",
  fill: "Typing…",
  paste: "Typing…",
  scroll: "Scrolling…",
  scroll_up: "Scrolling…",
  scroll_down: "Scrolling…",
  scroll_left: "Scrolling…",
  scroll_right: "Scrolling…",
  wheel: "Scrolling…",
  drag: "Dragging…",
  drag_drop: "Dragging…",
  drag_and_drop: "Dragging…",
  drag_path: "Dragging…",
  open_url: "Navigating…",
  open_app: "Navigating…",
  navigate: "Navigating…",
  goto: "Navigating…",
  browser_act: "Navigating…",
  switch_tab: "Navigating…",
  new_tab: "Navigating…",
  close_tab: "Navigating…",
  back: "Navigating…",
  forward: "Navigating…",
  check: "Checking…",
  checking: "Checking…",
  verify: "Checking…",
  verifying: "Checking…",
  inspect: "Checking…",
  inspect_dom: "Checking…",
  locate: "Checking…",
  precision_locate: "Checking…",
};

/** Translates structured action/cursor/fastpath enums into calm live HUD status micro-labels. */
export function formatActionTickerLabel(
  rawKind: string | null | undefined,
): string {
  if (typeof rawKind !== "string") return "";
  const norm = rawKind
    .trim()
    .toLowerCase()
    .replace(/[\s-]+/g, "_");
  if (
    !norm ||
    norm === "safety_blocked" ||
    norm === "point_control" ||
    norm === "point" ||
    norm === "move" ||
    norm === "wait" ||
    norm === "capture_clip"
  ) {
    return "";
  }
  const exact = ACTION_TICKER_MAP[norm];
  if (exact) return exact;
  if (norm.includes("click") || norm.includes("press")) return "Clicking…";
  if (norm.includes("type") || norm.includes("key") || norm.includes("hotkey"))
    return "Typing…";
  if (norm.includes("scroll") || norm.includes("wheel")) return "Scrolling…";
  if (norm.includes("drag")) return "Dragging…";
  if (
    norm.includes("nav") ||
    norm.includes("open_") ||
    norm.includes("tab") ||
    norm.includes("url")
  ) {
    return "Navigating…";
  }
  if (
    norm.includes("check") ||
    norm.includes("verif") ||
    norm.includes("inspect") ||
    norm.includes("locate")
  ) {
    return "Checking…";
  }
  return "";
}

function normalizeTranscriptText(text: string): string {
  return text.trim().replace(/\s+/g, " ");
}

export interface ClampedLabelLayout {
  alignRight: boolean;
  placeAbove: boolean;
  below: boolean;
  leftPx: number | null;
  rightPx: number | null;
  topPx: number | null;
  bottomPx: number | null;
  maxWidthPx: number;
}

export function clampViewportMargin(
  value: number,
  maxExclusive: number,
  margin = OVERLAY_EDGE_MARGIN,
): number {
  const hi = Math.max(margin, maxExclusive - margin);
  return Math.max(margin, Math.min(value, hi));
}

/**
 * Edge-aware overlay label placement:
 * - Flips pointer/callout labels below target when near top viewport edge
 *   (`y < labelH + offset + 8 && y < viewportH / 2`).
 * - Clamps all annotation labels within 8px viewport margins so they never clip.
 */
export function computeAnnotationLabelLayout(
  a: Pick<Annotation, "kind" | "x" | "y" | "w" | "h" | "label">,
  bounds: { x: number; y: number; w: number; h: number },
  viewportW: number,
  viewportH: number,
  estLabelW?: number,
  estLabelH = 34,
): ClampedLabelLayout {
  const margin = OVERLAY_EDGE_MARGIN;
  const safeW = Math.max(160, viewportW);
  const safeH = Math.max(120, viewportH);
  const maxWidthPx = Math.max(
    120,
    Math.min(a.kind === "note" ? 360 : 260, safeW - margin * 2),
  );
  const textLen = (a.label ?? "").length;
  const labelW = Math.max(
    64,
    Math.min(
      maxWidthPx,
      estLabelW ?? Math.round(Math.max(84, textLen * 7.5 + 34)),
    ),
  );
  const labelH = Math.max(24, estLabelH);

  if (a.kind === "pointer" || a.kind === "callout") {
    const offset = a.kind === "pointer" ? 32 : 16;
    const x = bounds.x;
    const y = bounds.y;
    const below = y < labelH + offset + margin && y < safeH / 2;
    const desiredLeft = x - labelW / 2;
    const clampedLeft = clampViewportMargin(
      desiredLeft,
      safeW - labelW,
      margin,
    );
    const desiredTop = below ? y + offset : y - offset - labelH;
    const clampedTop = clampViewportMargin(desiredTop, safeH - labelH, margin);
    const alignRight =
      clampedLeft + labelW >= safeW - margin - 2 && x > safeW / 2;
    return {
      alignRight,
      placeAbove: !below,
      below,
      leftPx: Math.round(clampedLeft - bounds.x),
      rightPx: null,
      topPx: Math.round(clampedTop - bounds.y),
      bottomPx: null,
      maxWidthPx,
    };
  }

  if (a.kind === "note") {
    const clampedLeft = clampViewportMargin(bounds.x, safeW - labelW, margin);
    const clampedTop = clampViewportMargin(bounds.y, safeH - labelH, margin);
    const alignRight =
      clampedLeft + labelW >= safeW - margin - 2 && bounds.x > safeW / 2;
    return {
      alignRight,
      placeAbove: false,
      below: false,
      leftPx: Math.round(clampedLeft - bounds.x),
      rightPx: null,
      topPx: Math.round(clampedTop - bounds.y),
      bottomPx: null,
      maxWidthPx,
    };
  }

  const gap = 8;
  const spaceBelow = safeH - margin - (bounds.y + bounds.h + gap);
  const spaceAbove = bounds.y - gap - margin;
  const placeAbove = spaceBelow < labelH && spaceAbove >= labelH;
  const below = !placeAbove;
  const desiredLeft = bounds.x + 4;
  const clampedLeft = clampViewportMargin(desiredLeft, safeW - labelW, margin);
  const desiredTop = placeAbove
    ? bounds.y - gap - labelH
    : bounds.y + bounds.h + gap;
  const clampedTop = clampViewportMargin(desiredTop, safeH - labelH, margin);
  const alignRight =
    clampedLeft + labelW >= safeW - margin - 2 && bounds.x > safeW / 2;
  return {
    alignRight,
    placeAbove,
    below,
    leftPx: Math.round(clampedLeft - bounds.x),
    rightPx: null,
    topPx: Math.round(clampedTop - bounds.y),
    bottomPx: null,
    maxWidthPx,
  };
}

export interface HostCapabilities {
  displayName: string;
  displayCount: number;
  screenReady: boolean;
  canAct: boolean;
  micReady: boolean;
}

export interface ComputerUseState {
  phase: "disconnected" | "connecting" | "ready";
  settings: ComputerUseSettings;
  backendInfo: BackendInfo | null;
  sessionActive: boolean;
  hostConnected: boolean;
  hostName: string;
  hostPlatform: string;
  hostCapabilities: HostCapabilities | null;
  nodeReady: boolean;
  nodeError: string;
  mode: ComputerUseMode;
  micActive: boolean;
  micStarting: boolean;
  reconnecting: boolean;
  wakeAwake: boolean;
  audioLevel: number;
  yielded: boolean;
  checkingSafety: boolean;
  thinking: boolean;
  optimisticPendingAt: number | null;
  turnStartedAt: number | null;
  liveActionKind: string;
  liveActionLabel: string;
  liveActionAt: number;
  progressStep: number;
  progressLabel: string;
  progressAt: number;
  statusText: string;
  startedAt: number | null;
  sessionElapsedS: number;
  sessionIdleS: number;
  sessionNotice: SessionNotice | null;
  longSessionDismissed: boolean;
  hostNotices: HostNotice[];
  memoryProposals: MemoryProposal[];
  clipToast: ClipToast | null;
  funnelBadge: FunnelBadge | null;
  ambientBadge: AmbientBadge | null;
  bargeInFlashTs: number;
  overlays: OverlaySnapshot;
  pendingSafety: PendingSafety | null;
  safetyHistory: SafetyHistoryItem[];
  transcript: TranscriptEntry[];
  error: string;
}

export const EMPTY_OVERLAYS: OverlaySnapshot = {
  annotations: [],
  cards: [],
  banner: null,
  cursor: null,
  version: 0,
};

export function normalizeBackendMode(raw: unknown): "auto" | "aistudio" | "vertex" {
  if (raw === "aistudio" || raw === "vertex") return raw;
  return "auto";
}

export function normalizeBackendInfo(raw: unknown): BackendInfo | null {
  if (!raw || typeof raw !== "object") return null;
  const obj = raw as Record<string, unknown>;
  const backend = obj.backend;
  if (
    backend !== "aistudio" &&
    backend !== "vertex" &&
    backend !== "unconfigured"
  )
    return null;
  const info: BackendInfo = {
    backend,
    configured: Boolean(obj.configured),
  };
  if (obj.mode === "auto" || obj.mode === "aistudio" || obj.mode === "vertex") {
    info.mode = obj.mode;
  }
  if (typeof obj.project === "string" && obj.project.trim())
    info.project = obj.project.trim();
  if (typeof obj.env_project === "string" && obj.env_project.trim())
    info.env_project = obj.env_project.trim();
  if (typeof obj.live_location === "string" && obj.live_location.trim())
    info.live_location = obj.live_location.trim();
  if (typeof obj.planner_location === "string" && obj.planner_location.trim()) {
    info.planner_location = obj.planner_location.trim();
  }
  if (typeof obj.has_api_key === "boolean") info.has_api_key = obj.has_api_key;
  if (obj.api_key_source === "file" || obj.api_key_source === "env") {
    info.api_key_source = obj.api_key_source;
  }
  if (typeof obj.has_adc === "boolean") info.has_adc = obj.has_adc;
  return info;
}

export function createInitialState(): ComputerUseState {
  return {
    phase: "disconnected",
    settings: { ...DEFAULT_SETTINGS },
    backendInfo: null,
    sessionActive: false,
    hostConnected: false,
    hostName: "",
    hostPlatform: "",
    hostCapabilities: null,
    nodeReady: true,
    nodeError: "",
    mode: "idle",
    micActive: false,
    micStarting: false,
    reconnecting: false,
    wakeAwake: false,
    audioLevel: 0,
    yielded: false,
    checkingSafety: false,
    thinking: false,
    optimisticPendingAt: null,
    turnStartedAt: null,
    liveActionKind: "",
    liveActionLabel: "",
    liveActionAt: 0,
    progressStep: 0,
    progressLabel: "",
    progressAt: 0,
    statusText: "",
    startedAt: null,
    sessionElapsedS: 0,
    sessionIdleS: 0,
    sessionNotice: null,
    longSessionDismissed: false,
    hostNotices: [],
    memoryProposals: [],
    clipToast: null,
    funnelBadge: null,
    ambientBadge: null,
    bargeInFlashTs: 0,
    overlays: { ...EMPTY_OVERLAYS },
    pendingSafety: null,
    safetyHistory: [],
    transcript: [],
    error: "",
  };
}

export function deriveOrbState(s: ComputerUseState): ComputerUseOrbState {
  if (s.pendingSafety) {
    if (s.pendingSafety.verdict.tier === "confirm_required") return "confirm";
    if (s.pendingSafety.verdict.tier === "review_pause") return "review_pause";
  }
  if (s.yielded || s.mode === "paused") return "yielded";
  if (s.checkingSafety) return "checking";
  if (s.mode === "acting") return "acting";
  if (s.thinking || s.optimisticPendingAt !== null) return "thinking";
  if (s.micActive) return "listening";
  if (s.sessionActive && s.mode === "observing") return "listening";
  return "idle";
}

export function isActiveMicListening(
  state: ComputerUseState,
  orbState: ComputerUseOrbState = deriveOrbState(state),
): boolean {
  return (
    orbState === "listening" &&
    state.micActive &&
    !state.micStarting &&
    !state.reconnecting &&
    !(
      state.settings.voice_activation === "wake_word" &&
      !state.settings.push_to_talk &&
      !state.wakeAwake
    )
  );
}

export function deriveStatusLabel(
  s: ComputerUseState,
  now = Date.now(),
): string {
  if (s.pendingSafety) {
    if (s.pendingSafety.verdict.tier === "confirm_required") {
      return s.pendingSafety.verdict.summary || "Confirmation required";
    }
    if (s.pendingSafety.verdict.tier === "review_pause") {
      return s.pendingSafety.verdict.summary || "Review pause";
    }
  }
  if (s.yielded || s.mode === "paused") return "Your cursor — paused";
  if (s.checkingSafety) return "Checking safety…";
  if (s.reconnecting) return "Reconnecting...";
  if (s.statusText) return s.statusText;
  // Always enforce TTL so an action ticker never lingers across planning or subsequent turns.
  const actionFresh =
    Boolean(s.liveActionLabel) &&
    s.liveActionAt > 0 &&
    now - s.liveActionAt < LIVE_ACTION_TTL_MS;
  const progressActive =
    s.thinking || s.mode === "acting" || s.optimisticPendingAt !== null;
  const progressFresh =
    progressActive &&
    Boolean(s.progressLabel) &&
    s.progressAt > 0 &&
    now - s.progressAt < PROGRESS_PULSE_TTL_MS;
  if (actionFresh && (!progressFresh || s.liveActionAt >= s.progressAt)) {
    return s.liveActionLabel;
  }
  if (progressFresh) return s.progressLabel;
  if (s.mode === "acting") {
    if (s.funnelBadge?.arbitrated) return "Checking…";
    return "Acting…";
  }
  if (s.thinking || s.optimisticPendingAt !== null) {
    if (s.funnelBadge?.arbitrated) return "Checking…";
    if (
      s.funnelBadge &&
      (s.funnelBadge.totalSteps > 0 || s.funnelBadge.proactive)
    )
      return "Planning…";
    const phaseAnchor = s.turnStartedAt ?? s.optimisticPendingAt;
    if (phaseAnchor !== null && now - phaseAnchor >= OPTIMISTIC_PLANNING_MS) {
      return "Planning…";
    }
    return "Thinking…";
  }
  if (s.micStarting) return "Starting mic...";
  if (s.micActive) return "Listening";
  if (s.sessionActive) return "Watching (muted)";
  return "Ready";
}

/**
 * 0ms optimistic echo when the user submits a typed command: immediately shows
 * the user prompt in Activity/HUD and switches into live Thinking -> Planning
 * micro-phase before the server round-trip ack arrives.
 */
export function applyOptimisticUserMessage(
  state: ComputerUseState,
  text: string,
  now = Date.now(),
): ComputerUseState {
  const clean = text.trim();
  if (!clean) return state;
  const prev = state.transcript;
  const last = prev[prev.length - 1];
  const norm = normalizeTranscriptText(clean);
  const isDoubleSubmit =
    Boolean(last) &&
    last.role === "user" &&
    last.optimistic === true &&
    normalizeTranscriptText(last.text) === norm &&
    Math.abs(now - last.ts) <= 500;

  const nextTranscript = isDoubleSubmit
    ? [...prev.slice(0, -1), { ...last, text: clean, ts: now }]
    : [
        ...prev.slice(-99),
        {
          id: `t-${now}-${nextTranscriptSeq++}`,
          role: "user" as const,
          text: clean,
          final: true,
          ts: now,
          optimistic: true,
        },
      ];

  return {
    ...state,
    thinking: true,
    optimisticPendingAt: now,
    turnStartedAt: now,
    liveActionKind: "",
    liveActionLabel: "",
    liveActionAt: 0,
    progressStep: 0,
    progressLabel: "",
    progressAt: 0,
    statusText: "",
    ambientBadge: null,
    bargeInFlashTs: 0,
    error: "",
    transcript: nextTranscript,
  };
}

/** Clears an unacknowledged optimistic turn after the watchdog timeout so the UI never hangs. */
export function expireOptimisticPending(
  state: ComputerUseState,
  expectedPendingAt?: number,
): ComputerUseState {
  if (state.optimisticPendingAt === null) return state;
  if (
    expectedPendingAt !== undefined &&
    state.optimisticPendingAt !== expectedPendingAt
  ) {
    return state;
  }
  return {
    ...state,
    thinking: false,
    optimisticPendingAt: null,
    turnStartedAt: null,
  };
}

export function applyOverlaySnapshot(
  state: ComputerUseState,
  snapshot: OverlaySnapshot | null | undefined,
  now = Date.now(),
): ComputerUseState {
  if (!snapshot || typeof snapshot !== "object") return state;
  const cursor = snapshot.cursor ? { ...snapshot.cursor } : null;
  const cursorVisible = Boolean(cursor) && cursor?.visible !== false;
  const rawCursorKind = (cursor?.action_kind ?? "").trim();
  const isBlockedCursor =
    rawCursorKind.toLowerCase().replace(/[\s-]+/g, "_") === "safety_blocked";
  const cursorKind = cursorVisible ? rawCursorKind : "";
  const ticker = formatActionTickerLabel(cursorKind);
  // Keep liveActionLabel across cursor hide (~100ms after SendAction); it clears on safety_blocked, TTL, turn end, or new turn.
  const shouldClearTicker = isBlockedCursor;
  return {
    ...state,
    optimisticPendingAt: ticker ? null : state.optimisticPendingAt,
    liveActionKind: ticker
      ? cursorKind
      : shouldClearTicker
        ? ""
        : state.liveActionKind,
    liveActionLabel: ticker
      ? ticker
      : shouldClearTicker
        ? ""
        : state.liveActionLabel,
    liveActionAt: ticker ? now : shouldClearTicker ? 0 : state.liveActionAt,
    overlays: {
      annotations: [...(snapshot.annotations ?? [])],
      cards: [...(snapshot.cards ?? [])],
      banner: snapshot.banner ? { ...snapshot.banner } : null,
      cursor,
      version: snapshot.version ?? state.overlays.version + 1,
    },
  };
}

function clampCard(card: OverlayCard): OverlayCard {
  return {
    ...card,
    w: Math.max(40, Math.min(MAX_CARD_WIDTH, card.w)),
    h: Math.max(40, Math.min(MAX_CARD_HEIGHT, card.h)),
  };
}

function patchCard(existing: OverlayCard, patch: CardPatch): OverlayCard {
  const next: OverlayCard = { ...existing };
  if (patch.title !== undefined && patch.title !== null)
    next.title = patch.title;
  if (patch.subtitle !== undefined && patch.subtitle !== null)
    next.subtitle = patch.subtitle;
  if (patch.x !== undefined && patch.x !== null) next.x = patch.x;
  if (patch.y !== undefined && patch.y !== null) next.y = patch.y;
  if (patch.w !== undefined && patch.w !== null) next.w = patch.w;
  if (patch.h !== undefined && patch.h !== null) next.h = patch.h;
  if (patch.blocks !== undefined && patch.blocks !== null)
    next.blocks = [...patch.blocks];
  if (patch.bg_color !== undefined && patch.bg_color !== null)
    next.bg_color = patch.bg_color;
  if (patch.fg_color !== undefined && patch.fg_color !== null)
    next.fg_color = patch.fg_color;
  if (patch.accent_color !== undefined && patch.accent_color !== null)
    next.accent_color = patch.accent_color;
  if (patch.pinned !== undefined && patch.pinned !== null)
    next.pinned = patch.pinned;
  if (patch.ttl_s !== undefined && patch.ttl_s !== null)
    next.ttl_s = patch.ttl_s;
  next.updated_at = Date.now() / 1000;
  return clampCard(next);
}

export function applyOverlayEvent(
  state: ComputerUseState,
  event: OverlayEvent,
  now = Date.now(),
): ComputerUseState {
  const cur = state.overlays;
  const bump = cur.version + 1;
  switch (event.type) {
    case "snapshot":
      return applyOverlaySnapshot(state, event.snapshot, now);
    case "add_annotation": {
      const rest = cur.annotations.filter((a) => a.id !== event.annotation.id);
      return {
        ...state,
        overlays: {
          ...cur,
          annotations: [...rest, event.annotation],
          version: bump,
        },
      };
    }
    case "remove_annotation":
      return {
        ...state,
        overlays: {
          ...cur,
          annotations: cur.annotations.filter((a) => a.id !== event.id),
          version: bump,
        },
      };
    case "show_card": {
      const rest = cur.cards.filter((c) => c.id !== event.card.id);
      return {
        ...state,
        overlays: {
          ...cur,
          cards: [...rest, clampCard(event.card)],
          version: bump,
        },
      };
    }
    case "update_card": {
      const idx = cur.cards.findIndex((c) => c.id === event.id);
      if (idx < 0) return state;
      const updated = [...cur.cards];
      updated[idx] = patchCard(updated[idx], event.patch);
      return {
        ...state,
        overlays: { ...cur, cards: updated, version: bump },
      };
    }
    case "remove_card":
      return {
        ...state,
        overlays: {
          ...cur,
          cards: cur.cards.filter((c) => c.id !== event.id),
          version: bump,
        },
      };
    case "show_text":
      return {
        ...state,
        overlays: { ...cur, banner: { ...event.banner }, version: bump },
      };
    case "clear_text":
      return {
        ...state,
        overlays: { ...cur, banner: null, version: bump },
      };
    case "set_cursor": {
      const nextCursor = { ...event.cursor };
      const cursorVisible = nextCursor.visible !== false;
      const rawCursorKind = (nextCursor.action_kind ?? "").trim();
      const isBlockedCursor =
        rawCursorKind.toLowerCase().replace(/[\s-]+/g, "_") ===
        "safety_blocked";
      const cursorKind = cursorVisible ? rawCursorKind : "";
      const ticker = formatActionTickerLabel(cursorKind);
      const shouldClearTicker = isBlockedCursor;
      return {
        ...state,
        optimisticPendingAt: ticker ? null : state.optimisticPendingAt,
        liveActionKind: ticker
          ? cursorKind
          : shouldClearTicker
            ? ""
            : state.liveActionKind,
        liveActionLabel: ticker
          ? ticker
          : shouldClearTicker
            ? ""
            : state.liveActionLabel,
        liveActionAt: ticker ? now : shouldClearTicker ? 0 : state.liveActionAt,
        overlays: { ...cur, cursor: nextCursor, version: bump },
      };
    }
    case "hide_cursor":
      // Keep liveActionLabel visible after ghost cursor hides; TTL, turn end, or safety/new turn clears it.
      return {
        ...state,
        overlays: {
          ...cur,
          cursor: cur.cursor ? { ...cur.cursor, visible: false } : null,
          version: bump,
        },
      };
    case "clear": {
      if (event.ids && event.ids.length > 0) {
        return dismissOverlayLocally(state, event.ids);
      }
      const includePinned = !!event.include_pinned;
      return {
        ...state,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        overlays: {
          annotations: [],
          cards: includePinned ? [] : cur.cards.filter((c) => c.pinned),
          banner: null,
          cursor: null,
          version: bump,
        },
      };
    }
  }
}

export function dismissOverlayLocally(
  state: ComputerUseState,
  ids: string[],
): ComputerUseState {
  if (!ids.length) return state;
  const drop = new Set(ids);
  const cur = state.overlays;
  const annotations = cur.annotations.filter((a) => !drop.has(a.id));
  const cards = cur.cards.filter((c) => !drop.has(c.id));
  const banner = drop.has("banner") ? null : cur.banner;
  const cursor = drop.has("cursor") ? null : cur.cursor;
  if (
    annotations.length === cur.annotations.length &&
    cards.length === cur.cards.length &&
    banner === cur.banner &&
    cursor === cur.cursor
  ) {
    return state;
  }
  return {
    ...state,
    overlays: {
      annotations,
      cards,
      banner,
      cursor,
      version: cur.version + 1,
    },
  };
}

export function dismissHostNotice(
  state: ComputerUseState,
  id: string,
): ComputerUseState {
  const next = state.hostNotices.filter((n) => n.id !== id);
  if (next.length === state.hostNotices.length) return state;
  return { ...state, hostNotices: next };
}

export function dismissSessionNotice(
  state: ComputerUseState,
): ComputerUseState {
  if (!state.sessionNotice) return state;
  const wasLong = state.sessionNotice.kind === "long_session";
  return {
    ...state,
    sessionNotice: null,
    longSessionDismissed: wasLong ? true : state.longSessionDismissed,
  };
}

export function resolveMemoryProposal(
  state: ComputerUseState,
  id: string,
): ComputerUseState {
  const next = state.memoryProposals.filter((m) => m.id !== id);
  if (next.length === state.memoryProposals.length) return state;
  return { ...state, memoryProposals: next };
}

export function dismissClipToast(state: ComputerUseState): ComputerUseState {
  if (!state.clipToast) return state;
  return { ...state, clipToast: null };
}

function upsertHostNotice(
  notices: HostNotice[],
  item: HostNotice,
): HostNotice[] {
  const rest = notices.filter((n) => n.kind !== item.kind);
  return [...rest, item].slice(-4);
}

function removeHostNoticeByKind(
  notices: HostNotice[],
  kind: HostNoticeKind,
): HostNotice[] {
  const next = notices.filter((n) => n.kind !== kind);
  return next.length === notices.length ? notices : next;
}

function basename(path: string): string {
  const clean = path.trim();
  if (!clean) return "adk-computer-use-clip.png";
  const parts = clean.split(/[/\\]/);
  return parts[parts.length - 1] || "adk-computer-use-clip.png";
}

let nextTranscriptSeq = 0;

export const CONFIRM_LOCAL_DISMISS_MS = 27_000;
export const REVIEW_PAUSE_EXPIRY_GRACE_MS = 2_000;

export function isPendingSafetyLocallyExpired(
  pending: PendingSafety | null,
  reviewFallbackS: number,
  now: number,
): boolean {
  if (!pending) return false;
  const elapsedMs = now - pending.receivedAt;
  if (pending.verdict.tier === "confirm_required") {
    return elapsedMs >= CONFIRM_LOCAL_DISMISS_MS;
  }
  if (pending.verdict.tier === "review_pause") {
    const totalS = Math.max(
      0.5,
      pending.verdict.countdown_s || reviewFallbackS || 3.0,
    );
    return elapsedMs >= totalS * 1000 + REVIEW_PAUSE_EXPIRY_GRACE_MS;
  }
  return false;
}

export function dismissPendingSafetyLocally(
  state: ComputerUseState,
  actionId: string,
): ComputerUseState {
  if (state.pendingSafety?.verdict.action_id !== actionId) return state;
  return { ...state, pendingSafety: null };
}

export function shouldStopBrowserMicForFrame(frame: WsServerFrame): boolean {
  switch (frame.type) {
    case "emergency_stop":
    case "error":
    case "audio_error":
      return true;
    case "session_state":
      return !frame.active && !frame.reconnecting;
    case "mic_state":
      return Boolean(frame.muted) && !frame.starting;
    case "state":
      return !frame.session_active && !frame.reconnecting;
    case "session_timer": {
      if (frame.auto_muted) return true;
      const idleS =
        typeof frame.idle_s === "number" && Number.isFinite(frame.idle_s)
          ? Math.max(0, frame.idle_s)
          : 0;
      return Boolean(frame.muted) && idleS >= IDLE_PAUSE_THRESHOLD_S;
    }
    default:
      return false;
  }
}

// On error/audio_error, only force micActive off when this client owned the stopped browser mic;
// otherwise preserve the live host mic indicator during mid-session non-fatal errors.
export function shouldForceMicOffAfterFrame(
  frame: WsServerFrame,
  stoppedOwnedBrowserMic: boolean,
): boolean {
  if (!shouldStopBrowserMicForFrame(frame)) return false;
  if (frame.type === "error" || frame.type === "audio_error") {
    return stoppedOwnedBrowserMic;
  }
  return true;
}

function normalizeVoiceActivation(
  raw: unknown,
  fallback: VoiceActivationMode = DEFAULT_SETTINGS.voice_activation,
): VoiceActivationMode {
  if (raw === "smart" || raw === "wake_word") return raw;
  return fallback === "wake_word" ? "wake_word" : "smart";
}

function normalizeWakeWord(
  raw: unknown,
  fallback = DEFAULT_SETTINGS.wake_word,
): string {
  if (typeof raw === "string" && raw.trim()) return raw.trim();
  return typeof fallback === "string" && fallback.trim()
    ? fallback.trim()
    : DEFAULT_SETTINGS.wake_word;
}

export function reduceComputerUseFrame(
  state: ComputerUseState,
  frame: WsServerFrame,
  now = Date.now(),
): ComputerUseState {
  switch (frame.type) {
    case "ready":
    case "hud_ready": {
      const sessionActive =
        typeof frame.session_active === "boolean"
          ? frame.session_active
          : state.sessionActive;
      const hostConnected =
        typeof frame.host_connected === "boolean"
          ? frame.host_connected
          : state.hostConnected;
      const startedAt = sessionActive ? (state.startedAt ?? now) : null;
      const mode = frame.mode ?? state.mode;
      const mergedSettings: ComputerUseSettings = {
        ...DEFAULT_SETTINGS,
        ...state.settings,
        ...frame.settings,
        safety_mode:
          frame.settings?.safety_mode ||
          state.settings.safety_mode ||
          DEFAULT_SETTINGS.safety_mode,
        voice_activation: normalizeVoiceActivation(
          frame.settings?.voice_activation,
          normalizeVoiceActivation(state.settings.voice_activation),
        ),
        wake_word: normalizeWakeWord(
          frame.settings?.wake_word,
          state.settings.wake_word,
        ),
        backend: normalizeBackendMode(
          frame.settings?.backend ?? state.settings.backend,
        ),
        proactive_watch_act:
          typeof frame.settings?.proactive_watch_act === "boolean"
            ? frame.settings.proactive_watch_act
            : Boolean(state.settings.proactive_watch_act),
        demo_observe:
          typeof frame.settings?.demo_observe === "boolean"
            ? frame.settings.demo_observe
            : Boolean(state.settings.demo_observe),
      };
      const nextState: ComputerUseState = {
        ...state,
        phase: "ready",
        settings: mergedSettings,
        backendInfo:
          normalizeBackendInfo(frame.backend_info) ?? state.backendInfo,
        sessionActive,
        hostConnected,
        hostName:
          typeof frame.host_name === "string"
            ? frame.host_name
            : state.hostName,
        mode,
        yielded: mode === "paused",
        startedAt,
        micActive: sessionActive ? state.micActive : false,
        micStarting: sessionActive ? state.micStarting : false,
        reconnecting: Boolean(frame.reconnecting),
        wakeAwake: sessionActive ? state.wakeAwake : false,
        audioLevel: sessionActive ? state.audioLevel : 0,
        thinking: sessionActive ? state.thinking : false,
        optimisticPendingAt: sessionActive ? state.optimisticPendingAt : null,
        turnStartedAt: sessionActive ? state.turnStartedAt : null,
        liveActionKind: sessionActive ? state.liveActionKind : "",
        liveActionLabel: sessionActive ? state.liveActionLabel : "",
        liveActionAt: sessionActive ? state.liveActionAt : 0,
        progressStep: sessionActive ? state.progressStep : 0,
        progressLabel: sessionActive ? state.progressLabel : "",
        progressAt: sessionActive ? state.progressAt : 0,
        checkingSafety: sessionActive ? state.checkingSafety : false,
        funnelBadge: sessionActive ? state.funnelBadge : null,
        ambientBadge: sessionActive ? state.ambientBadge : null,
        error: "",
      };
      return frame.overlays
        ? applyOverlaySnapshot(nextState, frame.overlays, now)
        : nextState;
    }
    case "settings": {
      const raw =
        frame.settings && typeof frame.settings === "object"
          ? frame.settings
          : frame;
      const patch: Partial<ComputerUseSettings> = {};
      for (const key of Object.keys(
        DEFAULT_SETTINGS,
      ) as (keyof ComputerUseSettings)[]) {
        const val = (raw as Partial<ComputerUseSettings>)[key];
        if (val !== undefined) {
          if (key === "safety_mode" && !val) continue;
          (patch as Record<string, unknown>)[key] = val;
        }
      }
      const merged: ComputerUseSettings = {
        ...DEFAULT_SETTINGS,
        ...state.settings,
        ...patch,
      };
      merged.voice_activation = normalizeVoiceActivation(
        patch.voice_activation !== undefined
          ? patch.voice_activation
          : merged.voice_activation,
        DEFAULT_SETTINGS.voice_activation,
      );
      merged.wake_word = normalizeWakeWord(
        patch.wake_word !== undefined ? patch.wake_word : merged.wake_word,
        DEFAULT_SETTINGS.wake_word,
      );
      merged.backend = normalizeBackendMode(
        patch.backend !== undefined ? patch.backend : merged.backend,
      );
      merged.proactive_watch_act =
        typeof patch.proactive_watch_act === "boolean"
          ? patch.proactive_watch_act
          : Boolean(state.settings.proactive_watch_act);
      merged.demo_observe =
        typeof patch.demo_observe === "boolean"
          ? patch.demo_observe
          : Boolean(state.settings.demo_observe);
      return {
        ...state,
        settings: merged,
        backendInfo:
          normalizeBackendInfo(frame.backend_info) ?? state.backendInfo,
      };
    }
    case "state": {
      const startedAt = frame.session_active ? (state.startedAt ?? now) : null;
      const yielded = frame.mode === "paused";
      const wasActive = state.sessionActive;
      // Preserve a fresh cold-start optimistic submit across an in-flight pre-ack `session_active=false` frame.
      const keepColdOptimistic =
        !wasActive &&
        !frame.session_active &&
        state.optimisticPendingAt !== null &&
        now - state.optimisticPendingAt < OPTIMISTIC_STATE_GRACE_MS;
      const keepAction = frame.session_active && frame.mode === "acting";
      const keepProgress =
        frame.session_active && (frame.mode === "acting" || state.thinking);
      const nextOptimisticPendingAt = keepColdOptimistic
        ? state.optimisticPendingAt
        : frame.session_active &&
            frame.mode !== "acting" &&
            frame.mode !== "idle"
          ? state.optimisticPendingAt
          : null;
      const nextTurnStartedAt = keepColdOptimistic
        ? state.turnStartedAt
        : frame.session_active &&
            frame.mode !== "acting" &&
            frame.mode !== "idle"
          ? state.turnStartedAt
          : null;
      const nextWakeAwake = !frame.session_active
        ? false
        : typeof frame.wake_awake === "boolean"
          ? frame.wake_awake
          : state.wakeAwake;
      let nextSettings = state.settings;
      if (frame.wake_mode === "smart" || frame.wake_mode === "wake_word") {
        if (nextSettings.voice_activation !== frame.wake_mode) {
          nextSettings = { ...nextSettings, voice_activation: frame.wake_mode };
        }
      }
      if (typeof frame.wake_word === "string" && frame.wake_word.trim()) {
        const cleanWake = frame.wake_word.trim();
        if (nextSettings.wake_word !== cleanWake) {
          nextSettings = { ...nextSettings, wake_word: cleanWake };
        }
      }
      return {
        ...state,
        settings: nextSettings,
        sessionActive: frame.session_active,
        hostConnected: frame.host_connected,
        hostName: frame.host_name ?? state.hostName,
        mode: frame.mode,
        yielded,
        startedAt,
        sessionElapsedS: frame.session_active ? state.sessionElapsedS : 0,
        sessionIdleS: frame.session_active ? state.sessionIdleS : 0,
        sessionNotice: frame.session_active ? state.sessionNotice : null,
        longSessionDismissed: frame.session_active
          ? state.longSessionDismissed
          : false,
        // Only clear micActive when transitioning from an active session to idle,
        // not while an initial mic_on click is still connecting to Gemini Live.
        micActive: frame.session_active
          ? state.micActive
          : wasActive
            ? false
            : state.micActive,
        micStarting: frame.session_active
          ? state.micStarting
          : wasActive
            ? false
            : state.micStarting,
        reconnecting: Boolean(frame.reconnecting),
        wakeAwake: nextWakeAwake,
        audioLevel: frame.session_active ? state.audioLevel : 0,
        thinking: frame.session_active
          ? state.thinking
          : keepColdOptimistic
            ? state.thinking
            : false,
        optimisticPendingAt: nextOptimisticPendingAt,
        turnStartedAt: nextTurnStartedAt,
        liveActionKind: keepAction ? state.liveActionKind : "",
        liveActionLabel: keepAction ? state.liveActionLabel : "",
        liveActionAt: keepAction ? state.liveActionAt : 0,
        progressStep: keepProgress ? state.progressStep : 0,
        progressLabel: keepProgress ? state.progressLabel : "",
        progressAt: keepProgress ? state.progressAt : 0,
        checkingSafety: frame.session_active ? state.checkingSafety : false,
        statusText: frame.session_active ? state.statusText : "",
        // Preserve pendingSafety across idle state frames; safety gates are independent of Live
        // sessions and resolve via safety_resolved, emergency_stop, host disconnect, or local expiry.
        funnelBadge:
          frame.session_active && frame.mode !== "idle"
            ? state.funnelBadge
            : null,
        ambientBadge:
          frame.session_active && frame.mode !== "idle"
            ? state.ambientBadge
            : null,
      };
    }
    case "transcript": {
      const prev = state.transcript;
      const last = prev[prev.length - 1];
      const incomingNorm = normalizeTranscriptText(frame.text);
      let next: TranscriptEntry[];

      // Reconcile an optimistic user echo in-place ONLY on matching final user transcript
      // (so a voice partial never overwrites a typed bubble, and streaming assistant chunks
      // never clear the pending optimistic marker before the server echoes the user turn).
      let optimisticMatchIdx = -1;
      if (frame.role === "user" && frame.final && incomingNorm) {
        const startIdx = Math.max(0, prev.length - 4);
        for (let i = prev.length - 1; i >= startIdx; i--) {
          const item = prev[i];
          if (item.role !== "user" || !item.optimistic) continue;
          if (normalizeTranscriptText(item.text) === incomingNorm) {
            optimisticMatchIdx = i;
            break;
          }
        }
      }

      // If an assistant reply is still streaming when the user submits an optimistic follow-up,
      // update that unfinished assistant entry in-place instead of appending an orphaned bubble.
      let streamingAssistantIdx = -1;
      if (
        frame.role === "computer_use" &&
        last?.role === "user" &&
        last.optimistic
      ) {
        const prevEntry = prev[prev.length - 2];
        if (
          prevEntry &&
          prevEntry.role === "computer_use" &&
          !prevEntry.final
        ) {
          streamingAssistantIdx = prev.length - 2;
        }
      }

      // If an assistant reply arrives while the user is mid-speech, keep the streaming user
      // bubble at the tail so later partials update it instead of splitting with a stuck caret.
      const assistantBehindStreamingUser =
        frame.role === "computer_use" &&
        last?.role === "user" &&
        !last.final &&
        !last.optimistic;

      // Fallback: if an unfinished user bubble was stranded behind non-user entries, move and update it.
      let strandedUserIdx = -1;
      if (
        frame.role === "user" &&
        optimisticMatchIdx < 0 &&
        !(last && !last.final && last.role === "user")
      ) {
        const startIdx = Math.max(0, prev.length - 4);
        for (let i = prev.length - 1; i >= startIdx; i--) {
          const item = prev[i];
          if (item.role !== "user") continue;
          if (!item.final && !item.optimistic) {
            strandedUserIdx = i;
          }
          break;
        }
      }

      if (optimisticMatchIdx >= 0) {
        next = prev.map((item, idx) =>
          idx === optimisticMatchIdx
            ? {
                ...item,
                text: frame.text,
                final: true,
                ts: now,
                optimistic: false,
              }
            : item,
        );
      } else if (streamingAssistantIdx >= 0) {
        next = prev.map((item, idx) =>
          idx === streamingAssistantIdx
            ? { ...item, text: frame.text, final: frame.final, ts: now }
            : item,
        );
      } else if (assistantBehindStreamingUser) {
        const prevEntry = prev[prev.length - 2];
        const canUpdatePrev =
          prevEntry &&
          prevEntry.role === "computer_use" &&
          (!prevEntry.final ||
            (frame.final &&
              normalizeTranscriptText(prevEntry.text) === incomingNorm &&
              Math.abs(now - prevEntry.ts) <= 5_000));
        if (canUpdatePrev) {
          const idx = prev.length - 2;
          next = prev.map((item, i) =>
            i === idx
              ? { ...item, text: frame.text, final: frame.final, ts: now }
              : item,
          );
        } else {
          const entry: TranscriptEntry = {
            id: `t-${now}-${nextTranscriptSeq++}`,
            role: frame.role,
            text: frame.text,
            final: frame.final,
            ts: now,
          };
          const head = prev.slice(0, -1);
          next = [...head.slice(-98), entry, last];
        }
      } else if (strandedUserIdx >= 0) {
        const stranded = prev[strandedUserIdx];
        const without = prev.filter((_, idx) => idx !== strandedUserIdx);
        next = [
          ...without.slice(-99),
          {
            ...stranded,
            text: frame.text,
            final: frame.final,
            ts: now,
            optimistic: false,
          },
        ];
      } else if (last && !last.final && last.role === frame.role) {
        next = [
          ...prev.slice(0, -1),
          {
            ...last,
            text: frame.text,
            final: frame.final,
            ts: now,
            optimistic: false,
          },
        ];
      } else if (
        last?.final &&
        frame.final &&
        last.role === frame.role &&
        (frame.role === "user" || frame.role === "computer_use") &&
        normalizeTranscriptText(last.text) === incomingNorm &&
        Math.abs(now - last.ts) <= 5_000
      ) {
        next = [
          ...prev.slice(0, -1),
          { ...last, text: frame.text, ts: now, optimistic: false },
        ];
      } else {
        const entry: TranscriptEntry = {
          id: `t-${now}-${nextTranscriptSeq++}`,
          role: frame.role,
          text: frame.text,
          final: frame.final,
          ts: now,
        };
        next = [...prev.slice(-99), entry];
      }

      // Preserve the Thinking->Planning clock across the server's immediate echo of the user turn,
      // and preserve optimisticPendingAt when an earlier assistant reply streams behind a queued follow-up.
      const isQueuedBehindStreaming = streamingAssistantIdx >= 0;
      const nextThinking = isQueuedBehindStreaming
        ? true
        : frame.role === "user" && frame.final;
      const nextOptimisticPendingAt = isQueuedBehindStreaming
        ? state.optimisticPendingAt
        : null;
      const nextTurnStartedAt = isQueuedBehindStreaming
        ? state.turnStartedAt
        : frame.role === "user" && frame.final
          ? (state.turnStartedAt ?? now)
          : null;
      const clearAction =
        (frame.role === "computer_use" && frame.final) ||
        (frame.role === "user" && frame.final);
      return {
        ...state,
        thinking: nextThinking,
        optimisticPendingAt: nextOptimisticPendingAt,
        turnStartedAt: nextTurnStartedAt,
        liveActionKind: clearAction ? "" : state.liveActionKind,
        liveActionLabel: clearAction ? "" : state.liveActionLabel,
        liveActionAt: clearAction ? 0 : state.liveActionAt,
        progressStep: clearAction ? 0 : state.progressStep,
        progressLabel: clearAction ? "" : state.progressLabel,
        progressAt: clearAction ? 0 : state.progressAt,
        funnelBadge:
          frame.role === "computer_use" &&
          frame.final &&
          !isQueuedBehindStreaming
            ? null
            : state.funnelBadge,
        bargeInFlashTs: frame.final ? 0 : state.bargeInFlashTs,
        transcript: next,
      };
    }
    case "overlay": {
      if (frame.snapshot && typeof frame.snapshot === "object") {
        return applyOverlaySnapshot(state, frame.snapshot, now);
      }
      if (frame.payload && typeof frame.payload === "object") {
        return applyOverlayEvent(state, frame.payload, now);
      }
      if (frame.banner !== undefined) {
        return frame.banner
          ? applyOverlayEvent(
              state,
              { type: "show_text", banner: frame.banner },
              now,
            )
          : applyOverlayEvent(state, { type: "clear_text" }, now);
      }
      return state;
    }
    case "ghost_cursor": {
      if (frame.cursor === null || frame.visible === false) {
        return applyOverlayEvent(state, { type: "hide_cursor" }, now);
      }
      const src =
        frame.cursor && typeof frame.cursor === "object" ? frame.cursor : frame;
      const x =
        typeof src.x === "number" && Number.isFinite(src.x)
          ? src.x
          : (state.overlays.cursor?.x ?? 500);
      const y =
        typeof src.y === "number" && Number.isFinite(src.y)
          ? src.y
          : (state.overlays.cursor?.y ?? 500);
      return applyOverlayEvent(
        state,
        {
          type: "set_cursor",
          cursor: {
            x,
            y,
            visible: src.visible !== false,
            label: src.label,
            action_kind: src.action_kind,
            updated_at: src.updated_at ?? now / 1000,
          },
        },
        now,
      );
    }
    case "action": {
      const cmdObj = frame.command ?? frame.action;
      const rawKind =
        typeof frame.kind === "string" && frame.kind.trim()
          ? frame.kind.trim()
          : typeof cmdObj === "string"
            ? cmdObj.trim()
            : cmdObj &&
                typeof cmdObj === "object" &&
                typeof cmdObj.kind === "string"
              ? cmdObj.kind.trim()
              : "";
      const ticker = formatActionTickerLabel(rawKind);
      if (!ticker) {
        return state.optimisticPendingAt !== null
          ? { ...state, optimisticPendingAt: null }
          : state;
      }
      return {
        ...state,
        optimisticPendingAt: null,
        liveActionKind: rawKind,
        liveActionLabel: ticker,
        liveActionAt: now,
      };
    }
    case "safety": {
      const historyItem: SafetyHistoryItem = {
        verdict: frame.verdict,
        action: frame.action,
        ts: now,
      };
      const needsGate =
        frame.verdict.tier === "review_pause" ||
        frame.verdict.tier === "confirm_required";
      const clearsTicker = needsGate || frame.verdict.tier === "block";
      const actionId = frame.verdict.action_id;
      const restHistory = actionId
        ? state.safetyHistory.filter(
            (item) => item.verdict.action_id !== actionId,
          )
        : state.safetyHistory;
      const safeKind =
        frame.verdict.tier === "safe" && frame.action?.kind
          ? frame.action.kind
          : "";
      const safeTicker = formatActionTickerLabel(safeKind);
      return {
        ...state,
        optimisticPendingAt: null,
        checkingSafety: false,
        liveActionKind: clearsTicker
          ? ""
          : safeTicker
            ? safeKind
            : state.liveActionKind,
        liveActionLabel: clearsTicker
          ? ""
          : safeTicker
            ? safeTicker
            : state.liveActionLabel,
        liveActionAt: clearsTicker ? 0 : safeTicker ? now : state.liveActionAt,
        pendingSafety: needsGate
          ? { verdict: frame.verdict, action: frame.action, receivedAt: now }
          : state.pendingSafety,
        safetyHistory: [historyItem, ...restHistory].slice(0, 60),
      };
    }
    case "safety_resolved": {
      const clearPending =
        state.pendingSafety &&
        state.pendingSafety.verdict.action_id === frame.action_id
          ? null
          : state.pendingSafety;
      const history = state.safetyHistory.map((item) =>
        item.verdict.action_id === frame.action_id && !item.resolution
          ? { ...item, resolution: frame.decision }
          : item,
      );
      return {
        ...state,
        pendingSafety: clearPending,
        safetyHistory: history,
      };
    }
    case "interrupted":
      return {
        ...state,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        progressStep: 0,
        progressLabel: "",
        progressAt: 0,
        checkingSafety: false,
        statusText: "",
        funnelBadge: null,
        ambientBadge: null,
        bargeInFlashTs: now,
      };
    case "error":
      return {
        ...state,
        error: frame.message,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        progressStep: 0,
        progressLabel: "",
        progressAt: 0,
        checkingSafety: false,
        micActive: state.sessionActive ? state.micActive : false,
        micStarting: false,
        audioLevel: state.sessionActive ? state.audioLevel : 0,
      };
    case "audio_error": {
      const msg =
        frame.error?.trim() ||
        frame.message?.trim() ||
        "Microphone audio error. Check Microphone permission.";
      return {
        ...state,
        hostNotices: upsertHostNotice(state.hostNotices, {
          id: "notice-audio_error",
          kind: "audio_error",
          message: msg,
          severity: "error",
          actionLabel: "Permissions",
          action: "openPermissions",
          ts: now,
        }),
      };
    }
    case "emergency_stop":
      return {
        ...state,
        sessionActive: false,
        micActive: false,
        micStarting: false,
        reconnecting: false,
        wakeAwake: false,
        audioLevel: 0,
        yielded: false,
        checkingSafety: false,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        progressStep: 0,
        progressLabel: "",
        progressAt: 0,
        pendingSafety: null,
        mode: "idle",
        statusText: "",
        startedAt: null,
        sessionElapsedS: 0,
        sessionIdleS: 0,
        sessionNotice: null,
        longSessionDismissed: false,
        funnelBadge: null,
        ambientBadge: null,
        bargeInFlashTs: 0,
      };
    case "session_timer": {
      const elapsedS =
        typeof frame.elapsed_s === "number" && Number.isFinite(frame.elapsed_s)
          ? Math.max(0, frame.elapsed_s)
          : state.sessionElapsedS;
      const idleS =
        typeof frame.idle_s === "number" && Number.isFinite(frame.idle_s)
          ? Math.max(0, frame.idle_s)
          : state.sessionIdleS;
      const muted = Boolean(frame.muted ?? frame.auto_muted);

      let sessionNotice = state.sessionNotice;
      let micActive = state.micActive;
      let micStarting = state.micStarting;

      if (muted && idleS >= IDLE_PAUSE_THRESHOLD_S) {
        sessionNotice = {
          kind: "idle_pause",
          message: "Listening paused after idle",
          elapsedS,
          idleS,
          muted: true,
          ts: now,
        };
        micActive = false;
        micStarting = false;
      } else if (
        elapsedS >= LONG_SESSION_THRESHOLD_S &&
        !state.longSessionDismissed
      ) {
        const totalMins = Math.max(60, Math.floor(elapsedS / 60));
        const hours = Math.floor(totalMins / 60);
        const remMins = totalMins % 60;
        const duration =
          remMins > 0 ? `${hours} hr ${remMins} min` : `${hours} hr`;
        sessionNotice = {
          kind: "long_session",
          message: `Session running for ${duration}`,
          elapsedS,
          idleS,
          muted,
          ts: now,
        };
      } else if (state.sessionNotice?.kind === "idle_pause" && !muted) {
        sessionNotice = null;
      }

      return {
        ...state,
        sessionElapsedS: elapsedS,
        sessionIdleS: idleS,
        sessionNotice,
        micActive,
        micStarting,
      };
    }
    case "capture_error":
    case "capture_stopped": {
      const msg =
        frame.error?.trim() ||
        frame.message?.trim() ||
        "Screen capture stopped. Check Screen Recording permission.";
      return {
        ...state,
        hostNotices: upsertHostNotice(state.hostNotices, {
          id: "notice-capture_error",
          kind: "capture_error",
          message: msg,
          severity: "error",
          actionLabel: "Permissions",
          action: "openPermissions",
          ts: now,
        }),
      };
    }
    case "injection_denied": {
      const target = (frame.app_name || frame.bundle_id || "").trim();
      const msg =
        frame.message?.trim() ||
        (target
          ? `macOS blocked control of ${target}. Allow it in Privacy & Security.`
          : "macOS blocked control of this app. Allow it in Privacy & Security.");
      return {
        ...state,
        hostNotices: upsertHostNotice(state.hostNotices, {
          id: "notice-injection_denied",
          kind: "injection_denied",
          message: msg,
          severity: "warn",
          actionLabel: "Privacy & Security",
          action: "openPermissions",
          ts: now,
        }),
      };
    }
    case "connection_state": {
      const st = (frame.state || "").trim().toLowerCase();
      const statusStr = (frame.status || "").trim();
      const statusLower = statusStr.toLowerCase();
      const isConnected = st === "connected" || statusLower === "connected";
      const isReconnecting =
        Boolean(frame.reconnecting) ||
        st === "reconnecting" ||
        statusLower.includes("reconnect") ||
        (st === "disconnected" && statusLower.length > 0);
      const isDisconnected = st === "disconnected";

      if (isConnected) {
        return {
          ...state,
          hostConnected: true,
          reconnecting: false,
          hostNotices: removeHostNoticeByKind(
            state.hostNotices,
            "connection_state",
          ),
        };
      }
      if (isReconnecting) {
        return {
          ...state,
          hostConnected: false,
          reconnecting: true,
          pendingSafety: null,
          hostNotices: upsertHostNotice(state.hostNotices, {
            id: "notice-connection_state",
            kind: "connection_state",
            message: statusStr
              ? statusStr
              : "Reconnecting to the ADK Computer Use host…",
            severity: "warn",
            ts: now,
          }),
        };
      }
      if (isDisconnected) {
        return {
          ...state,
          hostConnected: false,
          reconnecting: false,
          pendingSafety: null,
        };
      }
      return state;
    }
    case "permissions": {
      const missing: string[] = [];
      const needs = (v?: string) =>
        typeof v === "string" &&
        v.length > 0 &&
        v !== "granted" &&
        v !== "not_required";
      if (needs(frame.screen_recording)) missing.push("Screen Recording");
      if (needs(frame.accessibility)) missing.push("Accessibility");
      if (frame.microphone === "denied") missing.push("Microphone");

      let notices = state.hostNotices;
      if (frame.screen_recording === "granted") {
        notices = removeHostNoticeByKind(notices, "capture_error");
      }
      if (missing.length === 0) {
        notices = removeHostNoticeByKind(notices, "permissions");
      } else {
        notices = upsertHostNotice(notices, {
          id: "notice-permissions",
          kind: "permissions",
          message: `Grant ${missing.join(", ")} in Privacy & Security`,
          severity: "warn",
          actionLabel: "Open",
          action: "openPermissions",
          ts: now,
        });
      }
      return {
        ...state,
        hostNotices: notices,
      };
    }
    case "memory_proposal": {
      const id = typeof frame.id === "string" ? frame.id.trim() : "";
      const fact = typeof frame.fact === "string" ? frame.fact.trim() : "";
      if (!id || !fact) return state;
      const rest = state.memoryProposals.filter((m) => m.id !== id);
      return {
        ...state,
        memoryProposals: [...rest, { id, fact, receivedAt: now }].slice(-5),
      };
    }
    case "clip_saved": {
      const clipPath =
        typeof frame.clip_path === "string" ? frame.clip_path.trim() : "";
      const filename =
        (typeof frame.filename === "string" && frame.filename.trim()) ||
        basename(clipPath);
      if (!clipPath && !filename) return state;
      return {
        ...state,
        clipToast: {
          clipPath,
          filename,
          mode:
            (typeof frame.mode === "string" && frame.mode.trim()) ||
            "screenshot",
          ts: now,
        },
      };
    }
    case "safety_state": {
      const st =
        typeof frame.state === "string" ? frame.state.trim().toLowerCase() : "";
      if (st === "yielded") {
        return { ...state, yielded: true };
      }
      if (st === "active" || st === "resumed" || st === "observing") {
        return {
          ...state,
          yielded: false,
          mode: state.mode === "paused" ? "observing" : state.mode,
        };
      }
      return { ...state, yielded: false };
    }
    case "mic_state": {
      const starting = Boolean(frame.starting);
      const muted = Boolean(frame.muted);
      if (starting) {
        return {
          ...state,
          micStarting: true,
          micActive: false,
          audioLevel: 0,
        };
      }
      return {
        ...state,
        micStarting: false,
        micActive: !muted,
        audioLevel: muted ? 0 : state.audioLevel,
      };
    }
    case "session_state": {
      const active = Boolean(frame.active);
      const reconnecting = Boolean(frame.reconnecting);
      if (active || reconnecting) {
        return {
          ...state,
          sessionActive: active || state.sessionActive,
          reconnecting,
          startedAt: active ? (state.startedAt ?? now) : state.startedAt,
        };
      }
      return {
        ...state,
        sessionActive: false,
        reconnecting: false,
        micStarting: false,
        startedAt: null,
        micActive: false,
        wakeAwake: false,
        audioLevel: 0,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        progressStep: 0,
        progressLabel: "",
        progressAt: 0,
        checkingSafety: false,
        statusText: "",
        funnelBadge: null,
        bargeInFlashTs: 0,
      };
    }
    case "status_pulse": {
      const rawStep =
        typeof frame.step === "number" &&
        Number.isFinite(frame.step) &&
        frame.step > 0
          ? Math.floor(frame.step)
          : state.progressStep;
      const rawText = (
        (typeof frame.status === "string" && frame.status.trim()) ||
        (typeof frame.text === "string" && frame.text.trim()) ||
        ""
      ).trim();
      const cleanLabel =
        rawText ||
        (rawStep >= 2 ? "Planning next move…" : "Looking at screen…");
      return {
        ...state,
        thinking: state.mode === "acting" ? state.thinking : true,
        optimisticPendingAt: null,
        progressStep: rawStep,
        progressLabel: cleanLabel,
        progressAt: now,
        ambientBadge: null,
      };
    }
    case "reactive_funnel": {
      const stepIndex =
        typeof frame.step_index === "number" &&
        Number.isFinite(frame.step_index) &&
        frame.step_index > 0
          ? Math.floor(frame.step_index)
          : 0;
      const totalSteps =
        typeof frame.total_steps === "number" &&
        Number.isFinite(frame.total_steps) &&
        frame.total_steps > 0
          ? Math.floor(frame.total_steps)
          : 0;
      const proactive = Boolean(frame.proactive);
      const arbitrated = Boolean(frame.arbitrated);
      let label = "Planning";
      if (stepIndex > 0 && totalSteps > 0) {
        label = `Step ${stepIndex}/${totalSteps}`;
      } else if (arbitrated) {
        label = "Verifying";
      } else if (proactive) {
        label = "Auto-stepping";
      } else if (stepIndex > 0) {
        label = `Step ${stepIndex}`;
      }
      return {
        ...state,
        optimisticPendingAt: null,
        liveActionKind: arbitrated ? "verify" : state.liveActionKind,
        liveActionLabel: arbitrated ? "Checking…" : state.liveActionLabel,
        liveActionAt: arbitrated ? now : state.liveActionAt,
        funnelBadge: {
          label,
          goal: typeof frame.goal === "string" ? frame.goal.trim() : "",
          source: typeof frame.source === "string" ? frame.source.trim() : "",
          kind: typeof frame.kind === "string" ? frame.kind.trim() : "",
          stepIndex,
          totalSteps,
          proactive,
          arbitrated,
          summary:
            typeof frame.summary === "string" ? frame.summary.trim() : "",
          ts: now,
        },
        ambientBadge: null,
      };
    }
    case "fastpath": {
      // Fastpath frames arrive after local/quick-action completion, so clear thinking/pending
      // cleanly without lingering stale action verbs (and never mislabel point_control as Clicking).
      return {
        ...state,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        progressStep: 0,
        progressLabel: "",
        progressAt: 0,
        ambientBadge: null,
      };
    }
    case "ambient_ignored": {
      const reason =
        typeof frame.reason === "string" ? frame.reason.trim() : "";
      const text = typeof frame.text === "string" ? frame.text.trim() : "";
      return {
        ...state,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        liveActionKind: "",
        liveActionLabel: "",
        liveActionAt: 0,
        progressStep: 0,
        progressLabel: "",
        progressAt: 0,
        ambientBadge: {
          label: "Ambient noise",
          reason,
          text,
          ts: now,
        },
      };
    }
    case "ping":
    case "pong":
      return state;
    default:
      return state;
  }
}

// --- Strict SVG sanitization for `<img src="data:image/svg+xml,...">` ---

type Purifier = {
  sanitize: (dirty: string, cfg?: Record<string, unknown>) => string;
};

function getPurifier(): Purifier | null {
  const mod = DOMPurify as unknown as Purifier & ((win: Window) => Purifier);
  if (mod && typeof mod.sanitize === "function") return mod;
  if (typeof mod === "function" && typeof globalThis.window !== "undefined") {
    return mod(globalThis.window);
  }
  return null;
}

const FORBIDDEN_DECL_RE = /<!\s*(doctype|entity)\b/i;
const UNSAFE_URI_RE =
  /(javascript|vbscript)\s*:|data\s*:\s*(text\/html|application\/)/i;
const EXTERNAL_URL_FUNC_RE = /url\(\s*['"]?\s*(?!#)[^)'"]+/i;
const EXTERNAL_HREF_RE =
  /\b(?:xlink:)?href\s*=\s*(['"])\s*(?!#|data:image\/(?:png|jpeg|webp|gif);base64,)[^'"]*\1/gi;
const EVENT_ATTR_RE = /\s+on[a-z]+\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)/gi;
const FORBIDDEN_TAG_BLOCK_RE =
  /<(script|foreignObject|iframe|object|embed|style|animate|set|use)\b[^>]*>[\s\S]*?<\/\1\s*>/gi;
const FORBIDDEN_SELF_TAG_RE =
  /<(script|foreignObject|iframe|object|embed|style|animate|set|use)\b[^>]*\/?>/gi;

export function sanitizeSvg(rawSvg: string): string {
  if (typeof rawSvg !== "string") return "";
  const trimmed = rawSvg.trim();
  if (!trimmed || FORBIDDEN_DECL_RE.test(trimmed)) return "";

  const purifier = getPurifier();
  let clean = "";
  if (purifier) {
    clean = purifier.sanitize(trimmed, {
      USE_PROFILES: { svg: true },
      FORBID_TAGS: [
        "script",
        "foreignObject",
        "iframe",
        "object",
        "embed",
        "style",
        "animate",
        "set",
        "use",
      ],
      FORBID_ATTR: [
        "onload",
        "onerror",
        "onclick",
        "onmouseover",
        "onmouseout",
        "onfocus",
        "onblur",
        "onbegin",
        "onend",
        "onrepeat",
      ],
    });
  } else {
    // Fallback strip if invoked in a DOM-less environment.
    clean = trimmed
      .replace(FORBIDDEN_TAG_BLOCK_RE, "")
      .replace(FORBIDDEN_SELF_TAG_RE, "")
      .replace(EVENT_ATTR_RE, "");
  }

  clean = clean
    .replace(FORBIDDEN_TAG_BLOCK_RE, "")
    .replace(FORBIDDEN_SELF_TAG_RE, "")
    .replace(EVENT_ATTR_RE, "")
    .replace(EXTERNAL_HREF_RE, "")
    .trim();

  if (
    !/^<svg\b/i.test(clean) ||
    UNSAFE_URI_RE.test(clean) ||
    EXTERNAL_URL_FUNC_RE.test(clean)
  ) {
    return "";
  }

  // Standalone SVG inside `<img src="data:image/svg+xml,...">` requires xmlns.
  if (!/\bxmlns\s*=/i.test(clean.slice(0, clean.indexOf(">") + 1))) {
    clean = clean.replace(
      /^<svg\b/i,
      '<svg xmlns="http://www.w3.org/2000/svg"',
    );
  }
  return clean;
}

const SVG_DATA_URI_CACHE_MAX = 32;
const svgDataUriCache = new Map<string, string>();

export function sanitizeSvgDataUri(rawSvg: string): string {
  if (typeof rawSvg !== "string") return "";
  const cached = svgDataUriCache.get(rawSvg);
  if (cached !== undefined) {
    svgDataUriCache.delete(rawSvg);
    svgDataUriCache.set(rawSvg, cached);
    return cached;
  }
  const clean = sanitizeSvg(rawSvg);
  const uri = clean
    ? `data:image/svg+xml;charset=utf-8,${encodeURIComponent(clean)}`
    : "";
  if (svgDataUriCache.size >= SVG_DATA_URI_CACHE_MAX) {
    const oldest = svgDataUriCache.keys().next().value;
    if (oldest !== undefined) svgDataUriCache.delete(oldest);
  }
  svgDataUriCache.set(rawSvg, uri);
  return uri;
}
