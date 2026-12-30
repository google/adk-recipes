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

// ADK Computer Use reactive client: Svelte 5 $state singleton managing the standalone
// `/ws` WebSocket, `/api/*` REST endpoints, and native macOS WKWebView bridge
// helpers (`adkcuHud` and `adkcuOverlay`).

import {
  BRAND_NAME,
  DEFAULT_SETTINGS,
  ADK_CU_API_PATH,
  computerUseWsUrl,
  type AuditItem,
  type BackendInfo,
  type ComputerUseOrbState,
  type ComputerUseSettings,
  type ComputerUseStatus,
  type MemoryFile,
  type OverlayEvent,
  type PairedHost,
  type PairSession,
  type SafetyDecisionValue,
  type SessionDetail,
  type SessionSummary,
  type WsClientFrame,
  type WsServerFrame,
} from "./protocol.ts";
import {
  applyOptimisticUserMessage,
  applyOverlayEvent,
  createInitialState,
  deriveOrbState,
  deriveStatusLabel,
  dismissClipToast,
  dismissHostNotice,
  dismissOverlayLocally,
  dismissPendingSafetyLocally,
  dismissSessionNotice,
  expireOptimisticPending,
  normalizeBackendInfo,
  normalizeBackendMode,
  OPTIMISTIC_TIMEOUT_MS,
  reduceComputerUseFrame,
  shouldForceMicOffAfterFrame,
  shouldStopBrowserMicForFrame,
  type ComputerUseState,
} from "./state.ts";
import { BrowserMicController } from "./browserMic.ts";

export interface HitRect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface HoverRect extends HitRect {
  id: string;
}

export interface ConfirmRectPayload {
  clear?: boolean;
  confirmId?: string;
  x?: number;
  y?: number;
  width?: number;
  height?: number;
}

export interface HudDragPayload {
  phase: "start" | "move" | "end";
}

export interface PillStretchPayload {
  phase: "start" | "move" | "end";
  direction?: "up" | "down";
}

export interface BridgePayload {
  hitRects?: HitRect[];
  hoverRects?: HoverRect[];
  ready?: boolean;
  heartbeat?: number | boolean;
  dismissOverlay?: string[];
  composerFocused?: boolean;
  composerText?: string;
  confirmRect?: ConfirmRectPayload;
  confirmApprove?: string;
  confirmReject?: string;
  review_cancel?: string;
  review_skip?: string;
  hudDrag?: HudDragPayload;
  pillStretch?: PillStretchPayload;
  resize?: { width: number; height: number };
  action?: string;
}

type WebKitWindow = Window & {
  webkit?: {
    messageHandlers?: {
      adkcuHud?: { postMessage: (msg: Record<string, unknown>) => void };
      adkcuOverlay?: { postMessage: (msg: Record<string, unknown>) => void };
    };
  };
  __adkcuOnHudEvent?: (data: unknown) => void;
  __adkcuOnOverlayEvent?: (data: unknown) => void;
  __adkcuSetAudioLevel?: (level: number) => void;
};

const MAX_HIT_RECTS = 64;
const PING_INTERVAL_MS = 15_000;
const RECONNECT_MIN_MS = 1_000;
const RECONNECT_MAX_MS = 15_000;

/**
 * Applies 0.8x..1.2x multiplicative jitter to a reconnect backoff delay so
 * clients do not synchronize reconnect storms after a server restart.
 */
export function computeReconnectJitterDelay(
  baseMs: number,
  rand = Math.random(),
): number {
  const safeBase =
    Number.isFinite(baseMs) && baseMs > 0 ? baseMs : RECONNECT_MIN_MS;
  const r = Number.isFinite(rand) ? Math.max(0, Math.min(1, rand)) : 0.5;
  return Math.max(100, Math.round(safeBase * (0.8 + r * 0.4)));
}

function finiteNum(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}

function sanitizeRects(rects: HitRect[]): HitRect[] {
  const out: HitRect[] = [];
  for (const r of rects) {
    if (out.length >= MAX_HIT_RECTS) break;
    const x = finiteNum(r.x);
    const y = finiteNum(r.y);
    const width = finiteNum(r.width);
    const height = finiteNum(r.height);
    if (x === null || y === null || width === null || height === null) continue;
    if (width <= 0 || height <= 0) continue;
    out.push({ x, y, width, height });
  }
  return out;
}

function sanitizeHoverRects(rects: HoverRect[]): HoverRect[] {
  const out: HoverRect[] = [];
  for (const r of rects) {
    if (out.length >= MAX_HIT_RECTS) break;
    const id = typeof r.id === "string" ? r.id.trim() : "";
    const x = finiteNum(r.x);
    const y = finiteNum(r.y);
    const width = finiteNum(r.width);
    const height = finiteNum(r.height);
    if (!id || x === null || y === null || width === null || height === null)
      continue;
    if (width <= 0 || height <= 0) continue;
    out.push({ id, x, y, width, height });
  }
  return out;
}

export function isNativeBridge(channel: "hud" | "overlay"): boolean {
  if (typeof window === "undefined") return false;
  const handlers = (window as WebKitWindow).webkit?.messageHandlers;
  if (!handlers) return false;
  return channel === "hud" ? !!handlers.adkcuHud : !!handlers.adkcuOverlay;
}

/**
 * Posts strictly validated primitive payloads to the native macOS WKWebView
 * script message handlers (`adkcuHud` / `adkcuOverlay`).
 */
export function postBridgeMessage(
  channel: "hud" | "overlay",
  payload: BridgePayload,
): boolean {
  if (typeof window === "undefined") return false;
  const handlers = (window as WebKitWindow).webkit?.messageHandlers;
  const target =
    channel === "hud" ? handlers?.adkcuHud : handlers?.adkcuOverlay;
  if (!target || typeof target.postMessage !== "function") return false;

  const msg: Record<string, unknown> = {};

  if (typeof payload.ready === "boolean") {
    msg.ready = payload.ready;
  }
  if (typeof payload.heartbeat === "boolean") {
    msg.heartbeat = payload.heartbeat;
  } else {
    const hb = finiteNum(payload.heartbeat);
    if (hb !== null && hb >= 0) msg.heartbeat = hb;
  }
  if (Array.isArray(payload.hitRects)) {
    msg.hitRects = sanitizeRects(payload.hitRects);
  }
  if (Array.isArray(payload.hoverRects)) {
    msg.hoverRects = sanitizeHoverRects(payload.hoverRects);
  }
  if (Array.isArray(payload.dismissOverlay)) {
    const clean = payload.dismissOverlay
      .filter(
        (id): id is string => typeof id === "string" && id.trim().length > 0,
      )
      .map((id) => id.trim());
    if (clean.length > 0) {
      msg.dismissOverlay = clean;
    }
  }

  // `adkcuOverlay` only accepts {hitRects, hoverRects, ready, heartbeat, dismissOverlay}; keep extra keys on `adkcuHud`.
  if (channel === "hud") {
    if (typeof payload.composerFocused === "boolean") {
      msg.composerFocused = payload.composerFocused;
    }
    if (
      typeof payload.composerText === "string" &&
      payload.composerText.trim()
    ) {
      msg.composerText = payload.composerText.trim();
    }
    if (payload.confirmRect) {
      if (payload.confirmRect.clear) {
        msg.confirmRect = { clear: true };
      } else {
        const x = finiteNum(payload.confirmRect.x);
        const y = finiteNum(payload.confirmRect.y);
        const width = finiteNum(payload.confirmRect.width);
        const height = finiteNum(payload.confirmRect.height);
        if (
          payload.confirmRect.confirmId &&
          x !== null &&
          y !== null &&
          width !== null &&
          height !== null &&
          width > 0 &&
          height > 0
        ) {
          msg.confirmRect = {
            confirmId: String(payload.confirmRect.confirmId),
            x,
            y,
            width,
            height,
          };
        }
      }
    }
    if (typeof payload.confirmApprove === "string" && payload.confirmApprove) {
      msg.confirmApprove = payload.confirmApprove;
    }
    if (typeof payload.confirmReject === "string" && payload.confirmReject) {
      msg.confirmReject = payload.confirmReject;
    }
    if (typeof payload.review_cancel === "string" && payload.review_cancel) {
      msg.review_cancel = payload.review_cancel;
    }
    if (typeof payload.review_skip === "string" && payload.review_skip) {
      msg.review_skip = payload.review_skip;
    }
    if (
      payload.hudDrag &&
      (payload.hudDrag.phase === "start" ||
        payload.hudDrag.phase === "move" ||
        payload.hudDrag.phase === "end")
    ) {
      msg.drag = { phase: payload.hudDrag.phase };
    }
    if (
      payload.pillStretch &&
      (payload.pillStretch.phase === "start" ||
        payload.pillStretch.phase === "move" ||
        payload.pillStretch.phase === "end")
    ) {
      const stretch: Record<string, string> = {
        phase: payload.pillStretch.phase,
      };
      if (
        payload.pillStretch.direction === "up" ||
        payload.pillStretch.direction === "down"
      ) {
        stretch.direction = payload.pillStretch.direction;
      }
      msg.pillStretch = stretch;
    }
    if (payload.resize) {
      const width = finiteNum(payload.resize.width);
      const height = finiteNum(payload.resize.height);
      if (width !== null && height !== null && width >= 64 && height >= 40) {
        msg.resize = { width, height };
      }
    }
    if (typeof payload.action === "string" && payload.action) {
      msg.action = payload.action;
    }
  }

  if (Object.keys(msg).length === 0) return false;
  try {
    target.postMessage(msg);
    return true;
  } catch {
    return false;
  }
}

export function collectHitRects(
  root: ParentNode | null | undefined,
): HitRect[] {
  if (!root || typeof root.querySelectorAll !== "function") return [];
  const nodes = root.querySelectorAll<HTMLElement>('[data-adkcu-hit="true"]');
  const rects: HitRect[] = [];
  for (const el of nodes) {
    if (rects.length >= MAX_HIT_RECTS) break;
    const r = el.getBoundingClientRect();
    if (
      r.width > 0 &&
      r.height > 0 &&
      Number.isFinite(r.x) &&
      Number.isFinite(r.y)
    ) {
      rects.push({ x: r.x, y: r.y, width: r.width, height: r.height });
    }
  }
  return rects;
}

export function collectHoverRects(
  root: ParentNode | null | undefined,
): HoverRect[] {
  if (!root || typeof root.querySelectorAll !== "function") return [];
  const nodes = root.querySelectorAll<HTMLElement>("[data-adkcu-hover-id]");
  const rects: HoverRect[] = [];
  for (const el of nodes) {
    if (rects.length >= MAX_HIT_RECTS) break;
    const id = (el.getAttribute("data-adkcu-hover-id") ?? "").trim();
    if (!id) continue;
    const r = el.getBoundingClientRect();
    if (
      r.width > 0 &&
      r.height > 0 &&
      Number.isFinite(r.x) &&
      Number.isFinite(r.y)
    ) {
      rects.push({ id, x: r.x, y: r.y, width: r.width, height: r.height });
    }
  }
  return rects;
}

async function reqJson<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...(init?.headers ?? {}) },
    ...init,
  });
  if (!res.ok) {
    let detail = `${res.status} ${res.statusText}`;
    try {
      const body = (await res.json()) as {
        detail?: string;
        error?: string;
        message?: string;
      };
      detail = body.detail || body.error || body.message || detail;
    } catch {
      // ignore non-JSON body
    }
    throw new Error(detail);
  }
  if (res.status === 204) return undefined as T;
  return (await res.json()) as T;
}

export type DemoPreset =
  | "live"
  | "annotate"
  | "scoreboard"
  | "review_pause"
  | "confirm"
  | "clear";

class ComputerUseClient {
  state = $state<ComputerUseState>(createInitialState());
  audioLevel = $state(0);
  audit = $state<AuditItem[]>([]);
  hosts = $state<PairedHost[]>([]);
  pendingPairs = $state<PairSession[]>([]);
  settingsError = $state("");
  statusError = $state("");
  hudMinimized = $state(isNativeBridge("hud"));
  hudDockEdge = $state<"bottom" | "top">("top");
  hudDockAlign = $state<"left" | "center" | "right">("right");
  hudDisplayMode = $state<"pill" | "window">("pill");
  hoveredOverlayIds = $state<string[]>([]);
  demoMode = $state<DemoPreset>("live");
  private savedLiveState: ComputerUseState | null = null;

  private started = false;
  private standalone = false;
  private ws: WebSocket | null = null;
  private pingTimer: ReturnType<typeof setInterval> | undefined;
  private reconnectTimer: ReturnType<typeof setTimeout> | undefined;
  private optimisticWatchdog: ReturnType<typeof setTimeout> | undefined;
  private lastSentNorm = "";
  private lastSentAt = 0;
  private reconnectDelay = RECONNECT_MIN_MS;
  private lastInbound = 0;
  private unansweredPings = 0;
  private disposed = false;
  private hasConnectedWs = false;
  private micStartSeq = 0;
  private browserMicStarting = false;
  private browserMic = new BrowserMicController();

  get enabled(): boolean {
    return this.state.settings.enabled;
  }

  get orbState(): ComputerUseOrbState {
    return deriveOrbState(this.state);
  }

  get statusLabel(): string {
    return deriveStatusLabel(this.state);
  }

  get nodeReady(): boolean {
    return this.state.nodeReady;
  }

  private usesNativeBridgeTransport(): boolean {
    return (
      this.standalone && (isNativeBridge("overlay") || isNativeBridge("hud"))
    );
  }

  start(opts?: { standalone?: boolean }) {
    if (opts?.standalone) this.standalone = true;
    if (this.started) {
      if (this.standalone && !this.ws && !this.usesNativeBridgeTransport())
        this.connectWs();
      return;
    }
    this.started = true;
    this.disposed = false;
    this.installBridgeReceivers();
    void this.bootstrap();
  }

  dispose() {
    this.disposed = true;
    this.started = false;
    this.clearOptimisticWatchdog();
    this.disconnectWs();
    if (typeof window !== "undefined") {
      const w = window as WebKitWindow;
      delete w.__adkcuOnHudEvent;
      delete w.__adkcuOnOverlayEvent;
      delete w.__adkcuSetAudioLevel;
    }
  }

  private async bootstrap() {
    if (this.standalone) {
      if (this.usesNativeBridgeTransport()) {
        return;
      }
      this.connectWs();
      return;
    }
    await this.getSettings({ silent: true });
    this.connectWs();
  }

  private installBridgeReceivers() {
    if (typeof window === "undefined") return;
    const w = window as WebKitWindow;
    w.__adkcuOnHudEvent = (data: unknown) =>
      this.handleBridgeEvent("hud", data);
    w.__adkcuOnOverlayEvent = (data: unknown) =>
      this.handleBridgeEvent("overlay", data);
    w.__adkcuSetAudioLevel = (n: number) => this.setAudioLevel(n);
  }

  setAudioLevel(raw: number) {
    const level =
      typeof raw === "number" && Number.isFinite(raw)
        ? Math.max(0, Math.min(1, raw))
        : 0;
    this.audioLevel = this.state.micActive ? level : 0;
  }

  handleBridgeEvent(_channel: "hud" | "overlay", raw: unknown) {
    if (!raw || typeof raw !== "object") return;
    const obj = raw as Record<string, unknown>;
    if (typeof obj.audioLevel === "number" && Number.isFinite(obj.audioLevel)) {
      this.audioLevel = Math.max(0, Math.min(1, obj.audioLevel));
    }
    const type = obj.type;
    if (typeof type !== "string") return;

    if (type === "hover_ids") {
      const ids = Array.isArray(obj.ids)
        ? obj.ids
            .filter(
              (v): v is string => typeof v === "string" && v.trim().length > 0,
            )
            .map((v) => v.trim())
        : [];
      this.hoveredOverlayIds = ids;
      return;
    }

    if (type === "safety_state") {
      this.state = reduceComputerUseFrame(
        this.state,
        obj as unknown as WsServerFrame,
      );
      return;
    }

    if (type === "session_shortcut") {
      this.toggleMic();
      return;
    }

    if (type === "hud_anchor") {
      if (obj.edge === "bottom" || obj.edge === "top") {
        this.hudDockEdge = obj.edge;
      }
      if (
        obj.align === "left" ||
        obj.align === "center" ||
        obj.align === "right"
      ) {
        this.hudDockAlign = obj.align;
      }
      return;
    }

    if (type === "hud_display_mode") {
      if (obj.mode === "pill" || obj.mode === "window") {
        const prev = this.hudDisplayMode;
        this.hudDisplayMode = obj.mode;
        if (obj.mode === "window") {
          this.hudMinimized = false;
        } else if (prev === "window" && isNativeBridge("hud")) {
          this.hudMinimized = true;
        }
      }
      return;
    }

    if (type === "host_capabilities") {
      this.state = {
        ...this.state,
        hostCapabilities: {
          displayName:
            typeof obj.display_name === "string" && obj.display_name
              ? obj.display_name
              : "Display",
          displayCount:
            typeof obj.display_count === "number" ? obj.display_count : 1,
          screenReady: Boolean(obj.screen_ready),
          canAct: Boolean(obj.can_act),
          micReady: Boolean(obj.mic_ready),
        },
      };
      return;
    }

    if (type === "mic_state") {
      const starting = Boolean(obj.starting);
      const muted = Boolean(obj.muted);
      if (muted && !starting) {
        this.micStartSeq++;
        this.browserMic.stop();
        this.audioLevel = 0;
      }
      const next = reduceComputerUseFrame(
        this.state,
        obj as unknown as WsServerFrame,
      );
      if (next !== this.state) {
        this.state = next;
      }
      if (!this.state.micActive) {
        this.audioLevel = 0;
      }
      return;
    }

    if (type === "audio_level") {
      this.setAudioLevel(typeof obj.level === "number" ? obj.level : 0);
      return;
    }

    if (type === "review_cancel") {
      const actionId =
        typeof obj.action_id === "string"
          ? obj.action_id
          : this.state.pendingSafety?.verdict.action_id;
      if (actionId) {
        this.state = reduceComputerUseFrame(this.state, {
          type: "safety_resolved",
          action_id: actionId,
          decision: "cancelled",
        });
      }
      return;
    }

    if (type === "overlay") {
      if (obj.payload && typeof obj.payload === "object") {
        this.handleBridgeEvent(_channel, obj.payload);
        return;
      }
      const next = reduceComputerUseFrame(
        this.state,
        obj as unknown as WsServerFrame,
      );
      if (next) this.state = next;
      return;
    }

    if (
      type === "ready" ||
      type === "hud_ready" ||
      type === "settings" ||
      type === "state" ||
      type === "status_pulse" ||
      type === "transcript" ||
      type === "safety" ||
      type === "safety_resolved" ||
      type === "interrupted" ||
      type === "error" ||
      type === "audio_error" ||
      type === "emergency_stop" ||
      type === "ping" ||
      type === "pong" ||
      type === "session_state" ||
      type === "fastpath" ||
      type === "action" ||
      type === "ghost_cursor" ||
      type === "reactive_funnel" ||
      type === "ambient_ignored" ||
      type === "session_timer" ||
      type === "memory_proposal" ||
      type === "clip_saved" ||
      type === "capture_error" ||
      type === "capture_stopped" ||
      type === "injection_denied" ||
      type === "connection_state" ||
      type === "permissions"
    ) {
      const frame = obj as unknown as WsServerFrame;
      if (shouldStopBrowserMicForFrame(frame)) {
        this.stopBrowserMic();
      }
      const next = reduceComputerUseFrame(this.state, frame);
      if (next) {
        if (next.optimisticPendingAt === null) this.clearOptimisticWatchdog();
        if (next !== this.state) {
          this.state = next;
        }
        if (!next.micActive) this.audioLevel = 0;
      }
      return;
    }

    if (
      type === "snapshot" ||
      type === "add_annotation" ||
      type === "remove_annotation" ||
      type === "show_card" ||
      type === "update_card" ||
      type === "remove_card" ||
      type === "show_text" ||
      type === "clear_text" ||
      type === "set_cursor" ||
      type === "hide_cursor" ||
      type === "clear"
    ) {
      this.state = applyOverlayEvent(
        this.state,
        obj as unknown as OverlayEvent,
      );
    }
  }

  connectWs() {
    if (this.usesNativeBridgeTransport()) return;
    if (
      this.disposed ||
      typeof window === "undefined" ||
      typeof WebSocket === "undefined"
    )
      return;
    if (
      this.ws &&
      (this.ws.readyState === WebSocket.OPEN ||
        this.ws.readyState === WebSocket.CONNECTING)
    ) {
      return;
    }
    clearTimeout(this.reconnectTimer);
    this.reconnectTimer = undefined;

    this.state = { ...this.state, phase: "connecting" };
    let sock: WebSocket;
    try {
      sock = new WebSocket(computerUseWsUrl(window.location));
    } catch {
      this.scheduleReconnect();
      return;
    }
    this.ws = sock;

    sock.onopen = () => {
      if (this.ws !== sock) return;
      this.hasConnectedWs = true;
      this.lastInbound = Date.now();
      this.unansweredPings = 0;
      this.reconnectDelay = RECONNECT_MIN_MS;
      if (this.state.reconnecting) {
        this.state = { ...this.state, reconnecting: false };
      }
      this.startPing();
    };

    sock.onmessage = (ev) => {
      if (this.ws !== sock) return;
      this.lastInbound = Date.now();
      this.unansweredPings = 0;
      if (typeof ev.data !== "string") return;
      try {
        const frame = JSON.parse(ev.data) as WsServerFrame;
        const stopMic = shouldStopBrowserMicForFrame(frame);
        const stoppedOwnedMic = stopMic ? this.stopBrowserMic() : false;
        const forceMicOff = shouldForceMicOffAfterFrame(frame, stoppedOwnedMic);
        if (forceMicOff) {
          this.audioLevel = 0;
        }
        if (this.demoMode !== "live") {
          const next = reduceComputerUseFrame(
            this.savedLiveState ?? createInitialState(),
            frame,
          );
          if (next) this.savedLiveState = next;
          return;
        }
        const next = reduceComputerUseFrame(this.state, frame);
        if (next) {
          if (next.optimisticPendingAt === null) this.clearOptimisticWatchdog();
          const resolved =
            forceMicOff && (next.micActive || next.micStarting)
              ? { ...next, micActive: false, micStarting: false, audioLevel: 0 }
              : next;
          if (resolved !== this.state) {
            this.state = resolved;
          }
          if (!this.state.micActive)
            this.audioLevel = 0;
        }
      } catch {
        // ignore malformed frame
      }
    };

    sock.onclose = () => {
      if (this.ws !== sock) return;
      this.ws = null;
      this.micStartSeq++;
      this.browserMicStarting = false;
      this.browserMic.stop();
      this.audioLevel = 0;
      this.stopPing();
      const willReconnect =
        !this.disposed && (this.standalone || this.state.settings.enabled);
      this.state = {
        ...this.state,
        phase: "disconnected",
        reconnecting: willReconnect && this.hasConnectedWs,
        micActive: false,
        micStarting: false,
        wakeAwake: false,
        audioLevel: 0,
        pendingSafety: null,
      };
      if (willReconnect) {
        this.scheduleReconnect();
      }
    };

    sock.onerror = () => {
      // onclose handles reconnect
    };
  }

  disconnectWs() {
    this.micStartSeq++;
    this.browserMicStarting = false;
    this.browserMic.stop();
    this.audioLevel = 0;
    clearTimeout(this.reconnectTimer);
    this.reconnectTimer = undefined;
    this.stopPing();
    const sock = this.ws;
    this.ws = null;
    if (sock) {
      try {
        sock.close();
      } catch {
        // ignore
      }
    }
    this.state = {
      ...this.state,
      phase: "disconnected",
      reconnecting: false,
      micActive: false,
      micStarting: false,
      wakeAwake: false,
      audioLevel: 0,
      pendingSafety: null,
    };
  }

  private startPing() {
    this.stopPing();
    this.pingTimer = setInterval(() => {
      // Require at least 2 unanswered pings in addition to elapsed time so
      // background-tab timer throttling or Mac sleep never kills a healthy socket.
      if (
        this.ws &&
        this.lastInbound > 0 &&
        this.unansweredPings >= 2 &&
        Date.now() - this.lastInbound > 3 * PING_INTERVAL_MS
      ) {
        const stale = this.ws;
        try {
          stale.close();
        } catch {
          // ignore
        }
        return;
      }
      if (this.sendFrame({ type: "ping" })) {
        this.unansweredPings++;
      }
    }, PING_INTERVAL_MS);
  }

  private clearOptimisticWatchdog() {
    clearTimeout(this.optimisticWatchdog);
    this.optimisticWatchdog = undefined;
  }

  private armOptimisticWatchdog(pendingAt: number) {
    this.clearOptimisticWatchdog();
    this.optimisticWatchdog = setTimeout(() => {
      this.optimisticWatchdog = undefined;
      this.state = expireOptimisticPending(this.state, pendingAt);
    }, OPTIMISTIC_TIMEOUT_MS);
  }

  private stopPing() {
    clearInterval(this.pingTimer);
    this.pingTimer = undefined;
  }

  private scheduleReconnect() {
    if (this.disposed || this.reconnectTimer !== undefined) return;
    const wait = computeReconnectJitterDelay(this.reconnectDelay);
    this.reconnectDelay = Math.min(RECONNECT_MAX_MS, this.reconnectDelay * 1.6);
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = undefined;
      this.connectWs();
    }, wait);
  }

  sendFrame(frame: WsClientFrame): boolean {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return false;
    try {
      this.ws.send(JSON.stringify(frame));
      return true;
    } catch {
      return false;
    }
  }

  sendBinary(frame: Uint8Array<ArrayBuffer>): boolean {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return false;
    try {
      this.ws.send(frame);
      return true;
    } catch {
      return false;
    }
  }

  // --- REST API (`/api/*`) ---

  async getSettings(opts?: {
    silent?: boolean;
  }): Promise<ComputerUseSettings | null> {
    if (!opts?.silent) this.settingsError = "";
    try {
      const raw = await reqJson<
        | (ComputerUseSettings & { backend_info?: BackendInfo })
        | { settings: ComputerUseSettings; backend_info?: BackendInfo }
      >(`${ADK_CU_API_PATH}/settings`);
      const settings =
        "settings" in raw && raw.settings
          ? raw.settings
          : (raw as ComputerUseSettings);
      const merged: ComputerUseSettings = {
        ...DEFAULT_SETTINGS,
        ...settings,
        backend: normalizeBackendMode(settings.backend),
        voice_activation:
          settings.voice_activation === "wake_word" ? "wake_word" : "smart",
        wake_word:
          typeof settings.wake_word === "string" && settings.wake_word.trim()
            ? settings.wake_word.trim()
            : DEFAULT_SETTINGS.wake_word,
        proactive_watch_act: settings.proactive_watch_act === true,
        demo_observe: settings.demo_observe === true,
      };
      const backendInfo = normalizeBackendInfo(
        "backend_info" in raw ? raw.backend_info : undefined,
      );
      this.state = {
        ...this.state,
        settings: merged,
        backendInfo: backendInfo ?? this.state.backendInfo,
      };
      return merged;
    } catch (e) {
      if (!opts?.silent) {
        this.settingsError = e instanceof Error ? e.message : String(e);
      }
      return null;
    }
  }

  async updateSettings(
    patch: Partial<ComputerUseSettings>,
  ): Promise<ComputerUseSettings | null> {
    this.settingsError = "";
    const prev = this.state.settings;
    const optimistic = { ...prev, ...patch };
    this.state = { ...this.state, settings: optimistic };
    try {
      const raw = await reqJson<
        | (ComputerUseSettings & { backend_info?: BackendInfo })
        | { settings: ComputerUseSettings; backend_info?: BackendInfo }
      >(`${ADK_CU_API_PATH}/settings`, {
        method: "PATCH",
        body: JSON.stringify(patch),
      });
      const settings =
        "settings" in raw && raw.settings
          ? raw.settings
          : (raw as ComputerUseSettings);
      const merged: ComputerUseSettings = {
        ...DEFAULT_SETTINGS,
        ...settings,
        backend: normalizeBackendMode(settings.backend),
        voice_activation:
          settings.voice_activation === "wake_word" ? "wake_word" : "smart",
        wake_word:
          typeof settings.wake_word === "string" && settings.wake_word.trim()
            ? settings.wake_word.trim()
            : DEFAULT_SETTINGS.wake_word,
        proactive_watch_act: settings.proactive_watch_act === true,
        demo_observe: settings.demo_observe === true,
      };
      const backendInfo = normalizeBackendInfo(
        "backend_info" in raw ? raw.backend_info : undefined,
      );
      this.state = {
        ...this.state,
        settings: merged,
        backendInfo: backendInfo ?? this.state.backendInfo,
      };
      if (merged.enabled) this.connectWs();
      else if (!this.standalone) this.disconnectWs();
      return merged;
    } catch (e) {
      this.settingsError = e instanceof Error ? e.message : String(e);
      this.state = { ...this.state, settings: prev };
      return null;
    }
  }

  async saveAPIKey(apiKey: string): Promise<BackendInfo | null> {
    const raw = await reqJson<
      | (ComputerUseSettings & { backend_info?: BackendInfo })
      | { settings: ComputerUseSettings; backend_info?: BackendInfo }
    >(`${ADK_CU_API_PATH}/settings/api-key`, {
      method: "PUT",
      body: JSON.stringify({ api_key: apiKey }),
    });
    const backendInfo = normalizeBackendInfo(
      "backend_info" in raw ? raw.backend_info : undefined,
    );
    if (backendInfo) {
      this.state = { ...this.state, backendInfo };
    }
    return backendInfo;
  }

  async clearAPIKey(): Promise<BackendInfo | null> {
    const raw = await reqJson<
      | (ComputerUseSettings & { backend_info?: BackendInfo })
      | { settings: ComputerUseSettings; backend_info?: BackendInfo }
    >(`${ADK_CU_API_PATH}/settings/api-key`, {
      method: "DELETE",
      body: JSON.stringify({}),
    });
    const backendInfo = normalizeBackendInfo(
      "backend_info" in raw ? raw.backend_info : undefined,
    );
    if (backendInfo) {
      this.state = { ...this.state, backendInfo };
    }
    return backendInfo;
  }

  async getStatus(): Promise<ComputerUseStatus | null> {
    this.statusError = "";
    try {
      const status = await reqJson<ComputerUseStatus>(
        `${ADK_CU_API_PATH}/status`,
      );
      const nodeReady =
        typeof status.node_ready === "boolean"
          ? status.node_ready
          : this.state.nodeReady;
      const nodeError =
        typeof status.node_error === "string"
          ? status.node_error.trim()
          : status.node_ready === true
            ? ""
            : this.state.nodeError;
      this.state = {
        ...this.state,
        sessionActive: status.session_active,
        hostConnected: status.host_connected,
        hostName: status.host_name ?? "",
        hostPlatform: status.host_platform ?? this.state.hostPlatform,
        mode: status.mode ?? this.state.mode,
        nodeReady,
        nodeError,
      };
      if (Array.isArray(status.pending_pairs))
        this.pendingPairs = status.pending_pairs;
      if (Array.isArray(status.hosts)) this.hosts = status.hosts;
      return status;
    } catch (e) {
      this.statusError = e instanceof Error ? e.message : String(e);
      return null;
    }
  }

  async getMemoryFile(): Promise<MemoryFile> {
    return reqJson<MemoryFile>(`${ADK_CU_API_PATH}/memory/file`);
  }

  async saveMemoryFile(content: string): Promise<MemoryFile> {
    return reqJson<MemoryFile>(`${ADK_CU_API_PATH}/memory/file`, {
      method: "PUT",
      body: JSON.stringify({ content }),
    });
  }

  async resetMemory(): Promise<{
    memory_deleted: number;
    audit_deleted: number;
  } | null> {
    try {
      const res = await reqJson<{
        memory_deleted: number;
        audit_deleted: number;
      }>(`${ADK_CU_API_PATH}/memory/reset`, {
        method: "POST",
        body: JSON.stringify({}),
      });
      this.audit = [];
      this.state = { ...this.state, safetyHistory: [], transcript: [] };
      return res;
    } catch (e) {
      this.settingsError = e instanceof Error ? e.message : String(e);
      return null;
    }
  }

  async getAudit(limit = 50): Promise<AuditItem[]> {
    try {
      const raw = await reqJson<
        AuditItem[] | { items?: AuditItem[]; audit?: AuditItem[] }
      >(`${ADK_CU_API_PATH}/audit?limit=${encodeURIComponent(String(limit))}`);
      const items = Array.isArray(raw) ? raw : (raw.items ?? raw.audit ?? []);
      this.audit = items;
      return items;
    } catch {
      return this.audit;
    }
  }

  async fetchSessions(limit = 30): Promise<SessionSummary[]> {
    const raw = await reqJson<SessionSummary[] | { items?: SessionSummary[] }>(
      `${ADK_CU_API_PATH}/sessions?limit=${encodeURIComponent(String(limit))}`,
    );
    return Array.isArray(raw) ? raw : (raw.items ?? []);
  }

  async fetchSessionDetail(id: string): Promise<SessionDetail | null> {
    if (!id.trim()) return null;
    return await reqJson<SessionDetail>(
      `${ADK_CU_API_PATH}/sessions/${encodeURIComponent(id.trim())}`,
    );
  }

  async stop(reason = "user_stop"): Promise<void> {
    this.stopBrowserMic();
    this.clearOptimisticWatchdog();
    const viaBridge = isNativeBridge("hud");
    if (viaBridge) {
      postBridgeMessage("hud", { action: "stop" });
    } else {
      this.sendFrame({ type: "stop", reason });
    }
    this.audioLevel = 0;
    this.state = {
      ...this.state,
      sessionActive: false,
      mode: "idle",
      micActive: false,
      micStarting: false,
      reconnecting: false,
      wakeAwake: false,
      audioLevel: 0,
      thinking: false,
      optimisticPendingAt: null,
      turnStartedAt: null,
      liveActionKind: "",
      liveActionLabel: "",
      liveActionAt: 0,
      checkingSafety: false,
      pendingSafety: null,
      statusText: "",
      startedAt: null,
    };
    if (!viaBridge) {
      try {
        await reqJson(`${ADK_CU_API_PATH}/stop`, {
          method: "POST",
          body: JSON.stringify({ reason }),
        });
      } catch {
        // WS stop already sent
      }
    }
  }

  startSession(voiceOnly = false) {
    if (isNativeBridge("hud")) {
      postBridgeMessage("hud", { action: "start" });
      return;
    }
    const sent = this.sendFrame({ type: "start", voice_only: voiceOnly });
    if (!sent) {
      this.state = {
        ...this.state,
        sessionActive: true,
        mode: "observing",
        micActive: true,
        startedAt: this.state.startedAt ?? Date.now(),
      };
    }
  }

  sendMessage(text: string): boolean {
    const clean = text.trim();
    if (!clean) return false;
    const now = Date.now();
    const norm = clean.replace(/\s+/g, " ");
    // Block rapid duplicate submits before dispatching a second network turn.
    if (this.lastSentNorm === norm && now - this.lastSentAt <= 500) {
      return false;
    }
    const sent = isNativeBridge("hud")
      ? postBridgeMessage("hud", { composerText: clean })
      : this.sendFrame({ type: "message", text: clean });
    if (!sent && this.demoMode === "live") {
      this.clearOptimisticWatchdog();
      this.state = {
        ...this.state,
        thinking: false,
        optimisticPendingAt: null,
        turnStartedAt: null,
        error: "Not connected to the ADK Computer Use server.",
      };
      return false;
    }
    this.lastSentNorm = norm;
    this.lastSentAt = now;
    this.state = applyOptimisticUserMessage(this.state, clean, now);
    if (sent) {
      this.armOptimisticWatchdog(now);
    }
    if (!sent && this.demoMode !== "live") {
      this.state = applyOverlayEvent(this.state, {
        type: "show_text",
        banner: {
          text: `Follow-up queued: "${clean}"`,
          fg_color: this.state.settings.text_fg,
          bg_color: this.state.settings.text_bg,
          ttl_s: 6,
          updated_at: now / 1000,
        },
      });
    }
    return true;
  }

  clearError() {
    this.state = { ...this.state, error: "" };
  }

  private stopBrowserMic(): boolean {
    const owned = this.browserMic.isActive() || this.browserMicStarting;
    this.micStartSeq++;
    this.browserMicStarting = false;
    this.browserMic.stop();
    return owned;
  }

  private startBrowserMic() {
    const seq = ++this.micStartSeq;
    this.browserMicStarting = true;
    void this.browserMic
      .start({
        onFrame: (packet) => {
          if (!this.sendBinary(packet)) {
            this.stopBrowserMic();
            this.audioLevel = 0;
            this.state = {
              ...this.state,
              micActive: false,
              micStarting: false,
              audioLevel: 0,
            };
          }
        },
        onLevel: (level) => {
          this.setAudioLevel(level);
        },
        onError: (msg) => {
          if (seq !== this.micStartSeq) return;
          this.browserMicStarting = false;
          this.audioLevel = 0;
          this.state = {
            ...this.state,
            micActive: false,
            micStarting: false,
            audioLevel: 0,
            error: msg,
          };
        },
      })
      .then((ok) => {
        if (seq !== this.micStartSeq) return;
        this.browserMicStarting = false;
        if (ok && this.browserMic.isActive()) {
          if (!this.sendFrame({ type: "activity", phase: "start" })) {
            this.stopBrowserMic();
            this.audioLevel = 0;
            this.state = {
              ...this.state,
              micActive: false,
              micStarting: false,
              audioLevel: 0,
              error: "Not connected to the ADK Computer Use server.",
            };
            return;
          }
          this.state = { ...this.state, micActive: true, micStarting: false };
        } else {
          this.audioLevel = 0;
          this.state = {
            ...this.state,
            micActive: false,
            micStarting: false,
            audioLevel: 0,
          };
        }
      });
  }

  toggleMic() {
    const next = !(
      this.state.micActive ||
      this.state.micStarting ||
      this.browserMic.isActive() ||
      this.browserMicStarting
    );
    if (!next) {
      this.audioLevel = 0;
      this.state = {
        ...this.state,
        micActive: false,
        micStarting: false,
        audioLevel: 0,
      };
    } else {
      this.audioLevel = 0;
      this.state = {
        ...this.state,
        micActive: false,
        micStarting: true,
        audioLevel: 0,
        sessionNotice:
          this.state.sessionNotice?.kind === "idle_pause"
            ? null
            : this.state.sessionNotice,
      };
    }
    if (isNativeBridge("hud")) {
      postBridgeMessage("hud", { action: next ? "mic_on" : "mic_off" });
    } else {
      if (next) {
        this.startBrowserMic();
      } else {
        this.stopBrowserMic();
        this.sendFrame({ type: "activity", phase: "audio_end" });
      }
    }
  }

  resumeFromYield() {
    this.state = {
      ...this.state,
      yielded: false,
      mode: this.state.mode === "paused" ? "observing" : this.state.mode,
    };
    if (isNativeBridge("hud")) {
      postBridgeMessage("hud", { action: "resume" });
    } else {
      this.sendFrame({ type: "activity", phase: "start" });
    }
  }

  continueSession(opts?: { resumeMic?: boolean }) {
    const nextState = dismissSessionNotice(this.state);
    if (opts?.resumeMic) {
      this.audioLevel = 0;
      this.state = {
        ...nextState,
        micActive: false,
        micStarting: true,
        audioLevel: 0,
      };
      if (isNativeBridge("hud")) {
        postBridgeMessage("hud", { action: "mic_on" });
      } else {
        this.startBrowserMic();
      }
      return;
    }
    this.state = nextState;
    if (isNativeBridge("hud")) {
      postBridgeMessage("hud", { action: "resume" });
    } else {
      this.sendFrame({ type: "ping" });
    }
  }

  dismissHostNotice(id: string) {
    this.state = dismissHostNotice(this.state, id);
  }

  triggerHostAction(
    action: "openPermissions" | "openPairing" | "openSettings",
  ) {
    postBridgeMessage("hud", { action });
  }

  dismissClipToast() {
    this.state = dismissClipToast(this.state);
  }

  dismissOverlay(ids: string[]) {
    const cleanIds = ids.map((id) => id.trim()).filter(Boolean);
    if (!cleanIds.length) return;
    this.state = dismissOverlayLocally(this.state, cleanIds);
    if (isNativeBridge("overlay")) {
      postBridgeMessage("overlay", { dismissOverlay: cleanIds });
      return;
    }
    if (isNativeBridge("hud")) {
      postBridgeMessage("hud", { dismissOverlay: cleanIds });
      return;
    }
    this.sendFrame({ type: "dismiss_overlay", ids: cleanIds });
  }

  decideSafety(
    actionId: string,
    decision: SafetyDecisionValue,
    _physical = true,
  ) {
    // Observer /ws forbids safety_decision; only the native host HUD bridge can submit
    // decisions, and UI state always awaits the server's authoritative safety_resolved frame.
    if (!isNativeBridge("hud")) return;
    if (decision === "confirm") {
      postBridgeMessage("hud", { confirmApprove: actionId });
      return;
    }
    if (decision === "deny") {
      postBridgeMessage("hud", { confirmReject: actionId });
      return;
    }
    if (decision === "cancel") {
      postBridgeMessage("hud", { review_cancel: actionId });
      return;
    }
    if (decision === "proceed") {
      postBridgeMessage("hud", { review_skip: actionId });
      return;
    }
  }

  expirePendingConfirm(actionId: string) {
    if (isNativeBridge("hud")) {
      postBridgeMessage("hud", { confirmReject: actionId });
    }
    this.state = dismissPendingSafetyLocally(this.state, actionId);
  }

  expirePendingReviewPause(actionId: string) {
    this.state = dismissPendingSafetyLocally(this.state, actionId);
  }

  async approvePair(input: {
    pair_id?: string;
    code?: string;
  }): Promise<PairedHost | null> {
    try {
      const res = await reqJson<PairedHost | { host?: PairedHost }>(
        `${ADK_CU_API_PATH}/pair/approve`,
        {
          method: "POST",
          body: JSON.stringify(input),
        },
      );
      if (input.pair_id) {
        this.pendingPairs = this.pendingPairs.filter(
          (p) => p.pair_id !== input.pair_id,
        );
      } else if (input.code) {
        this.pendingPairs = this.pendingPairs.filter(
          (p) => p.code !== input.code,
        );
      }
      await this.listHosts();
      return "host" in res && res.host ? res.host : (res as PairedHost);
    } catch (e) {
      this.statusError = e instanceof Error ? e.message : String(e);
      return null;
    }
  }

  async listHosts(): Promise<PairedHost[]> {
    try {
      const raw = await reqJson<
        PairedHost[] | { hosts?: PairedHost[]; items?: PairedHost[] }
      >(`${ADK_CU_API_PATH}/hosts`);
      const list = Array.isArray(raw) ? raw : (raw.hosts ?? raw.items ?? []);
      this.hosts = list;
      return list;
    } catch {
      return this.hosts;
    }
  }

  async deleteHost(hostId: string): Promise<boolean> {
    try {
      await reqJson(`${ADK_CU_API_PATH}/hosts/${encodeURIComponent(hostId)}`, {
        method: "DELETE",
      });
      this.hosts = this.hosts.filter((h) => h.host_id !== hostId);
      return true;
    } catch (e) {
      this.statusError = e instanceof Error ? e.message : String(e);
      return false;
    }
  }

  // --- Interactive Stage Preview ---

  setDemoPreset(preset: DemoPreset) {
    if (preset === "live") {
      if (this.savedLiveState) {
        this.state = this.savedLiveState;
        this.savedLiveState = null;
      }
      this.audioLevel = this.state.micActive ? this.state.audioLevel : 0;
      this.demoMode = "live";
      return;
    }
    if (this.demoMode === "live") {
      this.savedLiveState = this.state;
    }
    this.demoMode = preset;
    const base: ComputerUseState = {
      ...(this.savedLiveState ?? this.state),
      sessionActive: true,
      startedAt: Date.now() - 42_000,
      micStarting: false,
      reconnecting: false,
      wakeAwake: false,
      pendingSafety: null,
      yielded: false,
      checkingSafety: false,
      thinking: false,
      optimisticPendingAt: null,
      turnStartedAt: null,
      liveActionKind: "",
      liveActionLabel: "",
      liveActionAt: 0,
    };
    const nowSec = Date.now() / 1000;

    if (preset === "clear") {
      this.audioLevel = 0.35;
      this.state = {
        ...base,
        mode: "observing",
        micActive: true,
        audioLevel: 0.35,
        statusText: "Listening",
        overlays: {
          annotations: [],
          cards: [],
          banner: null,
          cursor: null,
          version: base.overlays.version + 1,
        },
      };
      return;
    }

    if (preset === "annotate") {
      this.audioLevel = 0.42;
      this.state = {
        ...base,
        mode: "acting",
        micActive: true,
        audioLevel: 0.42,
        statusText: "Pointing to Compose…",
        overlays: {
          version: base.overlays.version + 1,
          annotations: [
            {
              id: "demo-circle",
              kind: "circle",
              x: 105,
              y: 232,
              w: 132,
              h: 66,
              color: "#1b89e4",
              ttl_s: 0,
              created_at: nowSec,
            },
            {
              id: "demo-arrow",
              kind: "arrow",
              x: 78,
              y: 505,
              x2: 106,
              y2: 274,
              label: "Starts a new draft",
              color: "#1b89e4",
              ttl_s: 0,
              created_at: nowSec,
            },
          ],
          cards: [],
          banner: {
            text: "Compose is at the top of the sidebar. I circled it for you.",
            fg_color: base.settings.text_fg,
            bg_color: base.settings.text_bg,
            updated_at: nowSec,
            ttl_s: 0,
          },
          cursor: {
            x: 142,
            y: 244,
            visible: true,
            action_kind: "click",
            updated_at: nowSec,
          },
        },
      };
      return;
    }

    if (preset === "scoreboard") {
      this.audioLevel = 0.58;
      this.state = {
        ...base,
        mode: "observing",
        micActive: true,
        audioLevel: 0.58,
        statusText: "Rock, paper, scissors · round 4",
        overlays: {
          version: base.overlays.version + 1,
          annotations: [
            {
              id: "demo-pointer",
              kind: "pointer",
              x: 300,
              y: 440,
              label: "Scissors",
              color: "#3b82f6",
              ttl_s: 0,
              created_at: nowSec,
            },
          ],
          cards: [
            {
              id: "demo-rps",
              title: "Rock, paper, scissors",
              subtitle: "Photo Booth · first to 3",
              x: 560,
              y: 190,
              w: 340,
              h: 280,
              accent_color: "#3b82f6",
              pinned: true,
              updated_at: nowSec,
              blocks: [
                {
                  kind: "scoreboard",
                  players: ["You", BRAND_NAME],
                  scores: { You: 2, [BRAND_NAME]: 1 },
                  round: 4,
                  status: "Your scissors beat paper. Point to you.",
                },
                {
                  kind: "progress",
                  label: "First to 3 wins",
                  value: 2,
                  max: 3,
                },
              ],
            },
          ],
          banner: {
            text: "Scissors beats paper. You lead 2 to 1.",
            fg_color: base.settings.text_fg,
            bg_color: base.settings.text_bg,
            updated_at: nowSec,
            ttl_s: 0,
          },
          cursor: null,
        },
      };
      return;
    }

    if (preset === "review_pause") {
      this.audioLevel = 0;
      const verdict = {
        tier: "review_pause" as const,
        reason: "Sends email to an address outside your contacts",
        source: "decisions_api" as const,
        probabilities: {
          safe: 0.21,
          review_pause: 0.72,
          confirm_required: 0.06,
          block: 0.01,
        },
        latency_ms: 48,
        action_id: "demo-send-1",
        countdown_s: base.settings.review_pause_s || 3.0,
        summary: "Sending email to team@example.com",
      };
      this.state = {
        ...base,
        mode: "acting",
        micActive: false,
        audioLevel: 0,
        statusText: "Review pause",
        pendingSafety: { verdict, action: null, receivedAt: Date.now() },
        safetyHistory: [
          { verdict, action: null, ts: Date.now() },
          ...base.safetyHistory,
        ].slice(0, 60),
        overlays: {
          version: base.overlays.version + 1,
          annotations: [
            {
              id: "demo-callout",
              kind: "callout",
              x: 620,
              y: 584,
              label: "Sending in 3s",
              color: "#f43f5e",
              ttl_s: 0,
              created_at: nowSec,
            },
            {
              id: "demo-box",
              kind: "box",
              x: 620,
              y: 635,
              w: 140,
              h: 70,
              color: "#f43f5e",
              ttl_s: 0,
              created_at: nowSec,
            },
          ],
          cards: [],
          banner: null,
          cursor: {
            x: 690,
            y: 670,
            visible: true,
            label: "Send",
            updated_at: nowSec,
          },
        },
      };
      return;
    }

    if (preset === "confirm") {
      this.audioLevel = 0;
      const verdict = {
        tier: "confirm_required" as const,
        reason: "Company-wide send to 2,140 people. It cannot be recalled.",
        source: "decisions_api" as const,
        probabilities: {
          safe: 0.03,
          review_pause: 0.11,
          confirm_required: 0.84,
          block: 0.02,
        },
        latency_ms: 61,
        action_id: "demo-confirm-1",
        countdown_s: 0,
        summary: "Send to all-staff@example.com",
      };
      this.state = {
        ...base,
        mode: "paused",
        micActive: false,
        audioLevel: 0,
        statusText: "Confirmation required",
        pendingSafety: { verdict, action: null, receivedAt: Date.now() },
        safetyHistory: [
          { verdict, action: null, ts: Date.now() },
          ...base.safetyHistory,
        ].slice(0, 60),
        overlays: {
          version: base.overlays.version + 1,
          annotations: [
            {
              id: "demo-confirm-box",
              kind: "highlight",
              x: 620,
              y: 635,
              w: 140,
              h: 70,
              label: "Protected target",
              color: "#f59e0b",
              ttl_s: 0,
              created_at: nowSec,
            },
          ],
          cards: [],
          banner: null,
          cursor: null,
        },
      };
    }
  }
}

export const computerUse = new ComputerUseClient();
