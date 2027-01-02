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
import { readFileSync } from "node:fs";
import test from "node:test";
import { fileURLToPath } from "node:url";
import {
  DEFAULT_SERVER_URL,
  DEFAULT_SETTINGS,
  ADK_CU_API_PATH,
  COMPUTER_USE_WS_PATH,
  computerUseWsUrl,
  type OverlayCard,
  type SafetyVerdict,
  type WsServerFrame,
} from "./protocol.ts";
import {
  applyOptimisticUserMessage,
  applyOverlayEvent,
  applyOverlaySnapshot,
  clampViewportMargin,
  computeAnnotationLabelLayout,
  CONFIRM_LOCAL_DISMISS_MS,
  createInitialState,
  deriveOrbState,
  deriveStatusLabel,
  dismissClipToast,
  dismissHostNotice,
  dismissOverlayLocally,
  dismissPendingSafetyLocally,
  normalizeBackendInfo,
  dismissSessionNotice,
  expireOptimisticPending,
  formatActionTickerLabel,
  isActiveMicListening,
  isPendingSafetyLocallyExpired,
  LIVE_ACTION_TTL_MS,
  OPTIMISTIC_PLANNING_MS,
  OPTIMISTIC_TIMEOUT_MS,
  OVERLAY_EDGE_MARGIN,
  reduceComputerUseFrame,
  resolveMemoryProposal,
  REVIEW_PAUSE_EXPIRY_GRACE_MS,
  safetyTargetPreview,
  shouldForceMicOffAfterFrame,
  shouldStopBrowserMicForFrame,
  splitStreamWords,
} from "./state.ts";

const sampleCard: OverlayCard = {
  id: "rps-1",
  title: "Rock · Paper · Scissors",
  x: 560,
  y: 180,
  w: 340,
  h: 260,
  pinned: true,
  blocks: [
    {
      kind: "scoreboard",
      players: ["You", "ADK Computer Use"],
      scores: { You: 1, "ADK Computer Use": 1 },
      round: 2,
      status: "Tie game",
    },
  ],
};

const reviewVerdict: SafetyVerdict = {
  tier: "review_pause",
  reason: "External send button detected",
  source: "decisions_api",
  probabilities: {
    safe: 0.2,
    review_pause: 0.74,
    confirm_required: 0.05,
    block: 0.01,
  },
  latency_ms: 44,
  action_id: "act-9",
  countdown_s: 3.0,
  summary: "Sending email in 3s",
};

test("standalone protocol defaults point to 127.0.0.1:4848 and /api + /ws", () => {
  assert.equal(DEFAULT_SERVER_URL, "http://127.0.0.1:4848");
  assert.equal(ADK_CU_API_PATH, "/api");
  assert.equal(COMPUTER_USE_WS_PATH, "/ws");
  assert.equal(
    computerUseWsUrl({ protocol: "http:", host: "127.0.0.1:4848" }),
    "ws://127.0.0.1:4848/ws",
  );
  assert.equal(
    computerUseWsUrl({ protocol: "https:", host: "computerUse.local" }),
    "wss://computerUse.local/ws",
  );
});

test("reduceComputerUseFrame handles ready, state, transcript, and error frames", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    {
      type: "ready",
      settings: { ...DEFAULT_SETTINGS, enabled: true, model_speed: "fastest" },
      session_active: true,
      host_connected: true,
      host_name: "Dev Workstation",
      overlays: {
        annotations: [],
        cards: [sampleCard],
        banner: null,
        cursor: null,
        version: 3,
      },
    },
    10_000,
  );
  assert.equal(s.phase, "ready");
  assert.equal(s.settings.enabled, true);
  assert.equal(s.settings.model_speed, "fastest");
  assert.equal(s.hostConnected, true);
  assert.equal(s.hostName, "Dev Workstation");
  assert.equal(s.startedAt, 10_000);
  assert.equal(s.overlays.cards.length, 1);

  // Streaming interim transcript updates in-place until final.
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Click", final: false },
    10_100,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Click Compose", final: true },
    10_200,
  );
  assert.equal(s.transcript.length, 1);
  assert.equal(s.transcript[0].text, "Click Compose");
  assert.equal(s.thinking, true);

  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Dev Workstation",
      mode: "acting",
    },
    10_300,
  );
  assert.equal(s.mode, "acting");
  assert.equal(deriveOrbState(s), "acting");

  s = reduceComputerUseFrame(
    s,
    { type: "error", message: "host timeout" },
    10_400,
  );
  assert.equal(s.error, "host timeout");
});

test("applyOverlayEvent updates card in-place and clamps dimensions to <=420", () => {
  let s = createInitialState();
  s = applyOverlayEvent(s, { type: "show_card", card: sampleCard });
  assert.equal(s.overlays.cards.length, 1);

  s = applyOverlayEvent(s, {
    type: "update_card",
    id: "rps-1",
    patch: {
      w: 999,
      blocks: [
        {
          kind: "scoreboard",
          players: ["You", "ADK Computer Use"],
          scores: { You: 2, "ADK Computer Use": 1 },
          round: 3,
          status: "You scored!",
        },
      ],
    },
  });
  assert.equal(s.overlays.cards[0].w, 420);
  const block = s.overlays.cards[0].blocks[0];
  assert.equal(block.kind, "scoreboard");
  if (block.kind === "scoreboard") {
    assert.equal(block.scores.You, 2);
    assert.equal(block.round, 3);
  }

  // Clear without include_pinned preserves pinned cards.
  s = applyOverlayEvent(s, {
    type: "add_annotation",
    annotation: { id: "a1", kind: "circle", x: 100, y: 100, w: 80, h: 60 },
  });
  assert.equal(s.overlays.annotations.length, 1);
  s = applyOverlayEvent(s, { type: "clear" });
  assert.equal(s.overlays.annotations.length, 0);
  assert.equal(s.overlays.cards.length, 1);

  s = applyOverlayEvent(s, { type: "clear", include_pinned: true });
  assert.equal(s.overlays.cards.length, 0);
});

test("dismissOverlayLocally removes targeted annotations, cards, banner, and cursor", () => {
  let s = applyOverlaySnapshot(createInitialState(), {
    version: 1,
    annotations: [
      { id: "ann-1", kind: "circle", x: 10, y: 20, w: 50, h: 50 },
      { id: "ann-2", kind: "note", x: 30, y: 40, label: "Keep me" },
    ],
    cards: [sampleCard],
    banner: { text: "Hello" },
    cursor: { x: 200, y: 300, visible: true },
  });

  s = dismissOverlayLocally(s, ["ann-1", "rps-1", "banner", "cursor"]);
  assert.deepEqual(
    s.overlays.annotations.map((a) => a.id),
    ["ann-2"],
  );
  assert.equal(s.overlays.cards.length, 0);
  assert.equal(s.overlays.banner, null);
  assert.equal(s.overlays.cursor, null);
});

test("safety review_pause countdown and confirm_required transitions and resolution", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    { type: "safety", verdict: reviewVerdict, action: null },
    50_000,
  );
  assert.equal(deriveOrbState(s), "review_pause");
  assert.equal(deriveStatusLabel(s), "Sending email in 3s");
  assert.equal(s.pendingSafety?.verdict.action_id, "act-9");
  assert.equal(s.pendingSafety?.verdict.countdown_s, 3.0);
  assert.equal(s.pendingSafety?.receivedAt, 50_000);
  assert.equal(s.safetyHistory.length, 1);

  s = reduceComputerUseFrame(
    s,
    { type: "safety_resolved", action_id: "act-9", decision: "cancelled" },
    51_000,
  );
  assert.equal(s.pendingSafety, null);
  assert.equal(s.safetyHistory[0].resolution, "cancelled");
  assert.equal(deriveOrbState(s), "idle");

  s = reduceComputerUseFrame(
    s,
    {
      type: "safety",
      verdict: {
        ...reviewVerdict,
        tier: "confirm_required",
        action_id: "act-10",
      },
      action: null,
    },
    52_000,
  );
  assert.equal(deriveOrbState(s), "confirm");
});

test("deriveOrbState covers all 8 states in priority order", () => {
  const base = createInitialState();
  assert.equal(deriveOrbState(base), "idle");
  assert.equal(deriveOrbState({ ...base, micActive: true }), "listening");
  assert.equal(deriveOrbState({ ...base, thinking: true }), "thinking");
  assert.equal(deriveOrbState({ ...base, mode: "acting" }), "acting");
  assert.equal(
    deriveOrbState({ ...base, checkingSafety: true, mode: "acting" }),
    "checking",
  );
  assert.equal(
    deriveOrbState({ ...base, yielded: true, checkingSafety: true }),
    "yielded",
  );
  assert.equal(
    deriveOrbState({
      ...base,
      yielded: true,
      pendingSafety: { verdict: reviewVerdict, action: null, receivedAt: 0 },
    }),
    "review_pause",
  );
  assert.equal(
    deriveOrbState({
      ...base,
      yielded: true,
      pendingSafety: {
        verdict: { ...reviewVerdict, tier: "confirm_required" },
        action: null,
        receivedAt: 0,
      },
    }),
    "confirm",
  );
});

test("pointer_tolerance defaults to standard and preserves server overrides", () => {
  assert.equal(DEFAULT_SETTINGS.pointer_tolerance, "standard");

  const initial = createInitialState();
  assert.equal(initial.settings.pointer_tolerance, "standard");

  const withController = reduceComputerUseFrame(
    initial,
    {
      type: "ready",
      settings: { ...DEFAULT_SETTINGS, pointer_tolerance: "controller" },
      session_active: false,
      host_connected: true,
      host_name: "Linux Host",
      overlays: {
        annotations: [],
        cards: [],
        banner: null,
        cursor: null,
        version: 1,
      },
    },
    20_000,
  );
  assert.equal(withController.settings.pointer_tolerance, "controller");

  const withSensitive = reduceComputerUseFrame(
    withController,
    {
      type: "ready",
      settings: { ...DEFAULT_SETTINGS, pointer_tolerance: "sensitive" },
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      overlays: {
        annotations: [],
        cards: [],
        banner: null,
        cursor: null,
        version: 2,
      },
    },
    21_000,
  );
  assert.equal(withSensitive.settings.pointer_tolerance, "sensitive");
});

test("session_timer triggers idle-pause notice (muted && idle_s >= 180) and 1h long-session notice", () => {
  let s = { ...createInitialState(), sessionActive: true, micActive: true };

  // Under idle threshold: no notice.
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 120, idle_s: 60, muted: true },
    1_000,
  );
  assert.equal(s.sessionNotice, null);

  // At 180s idle + muted: triggers idle_pause notice and mutes mic state.
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 300, idle_s: 180, muted: true },
    2_000,
  );
  assert.equal(s.sessionNotice?.kind, "idle_pause");
  assert.equal(s.sessionNotice?.message, "Listening paused after idle");
  assert.equal(s.micActive, false);

  // Also works with server's `auto_muted` field.
  s = dismissSessionNotice(s);
  assert.equal(s.sessionNotice, null);
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 320, idle_s: 200, auto_muted: true },
    3_000,
  );
  assert.equal(s.sessionNotice?.kind, "idle_pause");

  // Unmuting clears idle_pause notice.
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 330, idle_s: 0, muted: false },
    4_000,
  );
  assert.equal(s.sessionNotice, null);

  // Running < 1 hr (e.g. 16 min or 59 min) does not trigger a long_session notice.
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 960, idle_s: 10, muted: false },
    5_000,
  );
  assert.equal(s.sessionNotice, null);
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 3599, idle_s: 10, muted: false },
    5_500,
  );
  assert.equal(s.sessionNotice, null);

  // Running >= 1 hr (3600s) triggers long_session notice; dismissing suppresses repeat alerts.
  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 3600, idle_s: 10, muted: false },
    6_000,
  );
  assert.equal(s.sessionNotice?.kind, "long_session");
  assert.equal(s.sessionNotice?.message, "Session running for 1 hr");

  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 3900, idle_s: 10, muted: false },
    6_500,
  );
  assert.equal(s.sessionNotice?.message, "Session running for 1 hr 5 min");

  s = dismissSessionNotice(s);
  assert.equal(s.sessionNotice, null);
  assert.equal(s.longSessionDismissed, true);

  s = reduceComputerUseFrame(
    s,
    { type: "session_timer", elapsed_s: 4200, idle_s: 5, muted: false },
    7_000,
  );
  assert.equal(s.sessionNotice, null);
});

test("host notices handle injection_denied, capture_error, connection_state, and permissions", () => {
  let s = createInitialState();

  s = reduceComputerUseFrame(
    s,
    { type: "injection_denied", bundle_id: "com.apple.Terminal" },
    10_000,
  );
  assert.equal(s.hostNotices.length, 1);
  assert.equal(s.hostNotices[0].kind, "injection_denied");
  assert.ok(s.hostNotices[0].message.includes("com.apple.Terminal"));
  assert.ok(s.hostNotices[0].message.includes("Privacy & Security"));

  s = reduceComputerUseFrame(
    s,
    { type: "capture_error", error: "Screen Recording permission revoked" },
    11_000,
  );
  assert.equal(s.hostNotices.length, 2);
  assert.equal(
    s.hostNotices.find((n) => n.kind === "capture_error")?.severity,
    "error",
  );

  s = reduceComputerUseFrame(
    s,
    {
      type: "connection_state",
      state: "reconnecting",
      status: "Reconnecting (attempt 2)",
      reconnecting: true,
    },
    12_000,
  );
  assert.equal(s.hostConnected, false);
  assert.equal(
    s.hostNotices.find((n) => n.kind === "connection_state")?.message,
    "Reconnecting (attempt 2)",
  );

  // Reconnecting notice clears automatically once connected.
  s = reduceComputerUseFrame(
    s,
    {
      type: "connection_state",
      state: "connected",
      status: "Connected",
      reconnecting: false,
    },
    13_000,
  );
  assert.equal(s.hostConnected, true);
  assert.equal(
    s.hostNotices.find((n) => n.kind === "connection_state"),
    undefined,
  );

  // Missing permissions raise a permissions notice; granting clears both permissions & capture_error.
  s = reduceComputerUseFrame(
    s,
    {
      type: "permissions",
      screen_recording: "denied",
      accessibility: "granted",
      microphone: "granted",
    },
    14_000,
  );
  assert.ok(
    s.hostNotices
      .find((n) => n.kind === "permissions")
      ?.message.includes("Screen Recording"),
  );

  s = reduceComputerUseFrame(
    s,
    {
      type: "permissions",
      screen_recording: "granted",
      accessibility: "granted",
      microphone: "granted",
    },
    15_000,
  );
  assert.equal(
    s.hostNotices.find((n) => n.kind === "permissions"),
    undefined,
  );
  assert.equal(
    s.hostNotices.find((n) => n.kind === "capture_error"),
    undefined,
  );

  // Dismiss individual notice by id.
  const remainingId = s.hostNotices[0].id;
  s = dismissHostNotice(s, remainingId);
  assert.equal(s.hostNotices.length, 0);
});

test("memory_proposal, clip_saved toast, and safety_state yield/resume transitions", () => {
  let s = createInitialState();

  s = reduceComputerUseFrame(
    s,
    {
      type: "memory_proposal",
      id: "mem-1",
      fact: "Prefers dark mode in VS Code",
    },
    20_000,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "memory_proposal", id: "mem-2", fact: "Uses US keyboard layout" },
    20_100,
  );
  // Duplicate id replaces cleanly.
  s = reduceComputerUseFrame(
    s,
    {
      type: "memory_proposal",
      id: "mem-1",
      fact: "Prefers dark theme in VS Code",
    },
    20_200,
  );
  assert.equal(s.memoryProposals.length, 2);
  assert.equal(
    s.memoryProposals.find((m) => m.id === "mem-1")?.fact,
    "Prefers dark theme in VS Code",
  );

  s = resolveMemoryProposal(s, "mem-1");
  assert.deepEqual(
    s.memoryProposals.map((m) => m.id),
    ["mem-2"],
  );

  // clip_saved extracts filename from clip_path and dismissClipToast clears it.
  s = reduceComputerUseFrame(
    s,
    {
      type: "clip_saved",
      clip_path: "/Users/dev/Desktop/adk-computer-use-clip-20260416.png",
      mode: "screenshot",
    },
    21_000,
  );
  assert.equal(s.clipToast?.filename, "adk-computer-use-clip-20260416.png");
  s = dismissClipToast(s);
  assert.equal(s.clipToast, null);

  // safety_state yielded -> active transition.
  s = reduceComputerUseFrame(
    s,
    { type: "safety_state", state: "yielded" },
    22_000,
  );
  assert.equal(deriveOrbState(s), "yielded");
  assert.equal(deriveStatusLabel(s), "Your cursor — paused");
  s = reduceComputerUseFrame(
    s,
    { type: "safety_state", state: "active" },
    23_000,
  );
  assert.equal(s.yielded, false);
});

test("settings frame updates state.settings live for nested and flat payloads", () => {
  let s = createInitialState();
  assert.equal(s.settings.voice, "Aoede");
  assert.equal(s.settings.review_pause_s, 3.0);
  assert.equal(s.settings.safety_mode, "standard");

  // Nested `{ type: 'settings', settings: {...} }` payload.
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      settings: {
        voice: "Puck",
        review_pause_s: 5,
        action_speed: "fast",
        safety_mode: "strict",
      },
    },
    30_000,
  );
  assert.equal(s.settings.voice, "Puck");
  assert.equal(s.settings.review_pause_s, 5);
  assert.equal(s.settings.action_speed, "fast");
  assert.equal(s.settings.safety_mode, "strict");
  // Untouched settings remain intact.
  assert.equal(s.settings.shortcut, DEFAULT_SETTINGS.shortcut);

  // Flat `{ type: 'settings', ... }` payload.
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      shortcut: "Alt+Space",
      pointer_tolerance: "controller",
    },
    30_100,
  );
  assert.equal(s.settings.shortcut, "Alt+Space");
  assert.equal(s.settings.pointer_tolerance, "controller");
  assert.equal(s.settings.voice, "Puck");
  assert.equal("type" in s.settings, false);
});

test("audio_error frame upserts a dismissible host error notice", () => {
  let s = createInitialState();

  s = reduceComputerUseFrame(
    s,
    { type: "audio_error", error: "Microphone input device disconnected" },
    31_000,
  );
  assert.equal(s.hostNotices.length, 1);
  assert.equal(s.hostNotices[0].kind, "audio_error");
  assert.equal(s.hostNotices[0].severity, "error");
  assert.equal(
    s.hostNotices[0].message,
    "Microphone input device disconnected",
  );
  assert.equal(s.hostNotices[0].action, "openPermissions");

  // Subsequent audio_error replaces the existing notice instead of duplicating.
  s = reduceComputerUseFrame(
    s,
    { type: "audio_error", message: "Audio engine failed to start" },
    31_100,
  );
  assert.equal(s.hostNotices.length, 1);
  assert.equal(s.hostNotices[0].message, "Audio engine failed to start");

  // Dismissible via dismissHostNotice.
  s = dismissHostNotice(s, s.hostNotices[0].id);
  assert.equal(s.hostNotices.length, 0);
});

test("emergency_stop immediately resets session, mic, pendingSafety, and mode to idle", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook Pro",
      mode: "acting",
    },
    32_000,
  );
  s = {
    ...s,
    micActive: true,
    audioLevel: 0.75,
    thinking: true,
    checkingSafety: true,
  };
  s = reduceComputerUseFrame(
    s,
    {
      type: "safety",
      verdict: {
        ...reviewVerdict,
        tier: "confirm_required",
        action_id: "act-estop",
      },
      action: null,
    },
    32_100,
  );
  assert.equal(s.sessionActive, true);
  assert.equal(s.micActive, true);
  assert.equal(s.mode, "acting");
  assert.ok(s.pendingSafety !== null);
  assert.equal(deriveOrbState(s), "confirm");

  s = reduceComputerUseFrame(
    s,
    { type: "emergency_stop", reason: "Menu bar emergency stop" },
    32_200,
  );
  assert.equal(s.sessionActive, false);
  assert.equal(s.micActive, false);
  assert.equal(s.pendingSafety, null);
  assert.equal(s.mode, "idle");
  assert.equal(s.audioLevel, 0);
  assert.equal(s.startedAt, null);
  assert.equal(deriveOrbState(s), "idle");
});

test("permissions frame accepts numeric current_step", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    {
      type: "permissions",
      screen_recording: "granted",
      accessibility: "denied",
      microphone: "granted",
      current_step: 2,
    },
    33_000,
  );
  assert.equal(s.hostNotices.length, 1);
  assert.equal(s.hostNotices[0].kind, "permissions");
  assert.ok(s.hostNotices[0].message.includes("Accessibility"));
});

test("pong, mic_state, session_state, fastpath, ambient_ignored, and unknown frames are handled safely", () => {
  let s = {
    ...createInitialState(),
    audioLevel: 0.65,
    thinking: true,
    checkingSafety: true,
    statusText: "Working",
  };

  // pong is a safe no-op.
  const afterPong = reduceComputerUseFrame(s, { type: "pong" }, 40_000);
  assert.equal(afterPong, s);

  // ambient_ignored surfaces a calm "Ambient noise" badge and clears thinking.
  const afterAmbient = reduceComputerUseFrame(
    s,
    {
      type: "ambient_ignored",
      reason: "background speech",
      text: "unrelated chatter",
    },
    40_050,
  );
  assert.equal(afterAmbient.thinking, false);
  assert.equal(afterAmbient.ambientBadge?.label, "Ambient noise");
  assert.equal(afterAmbient.ambientBadge?.reason, "background speech");
  assert.equal(afterAmbient.ambientBadge?.text, "unrelated chatter");
  assert.equal(afterAmbient.ambientBadge?.ts, 40_050);
  // fastpath clears ambientBadge immediately.
  const afterFastpathClear = reduceComputerUseFrame(
    afterAmbient,
    { type: "fastpath", command: "scroll_down" },
    40_055,
  );
  assert.equal(afterFastpathClear.ambientBadge, null);

  // Unknown frames fall through default and never return undefined.
  const afterUnknown = reduceComputerUseFrame(
    s,
    { type: "future_unrecognized_frame" } as unknown as WsServerFrame,
    40_060,
  );
  assert.equal(afterUnknown, s);

  // mic_state unmutes and preserves audioLevel; muting clears micActive and audioLevel.
  s = reduceComputerUseFrame(s, { type: "mic_state", muted: false }, 40_100);
  assert.equal(s.micActive, true);
  assert.equal(s.audioLevel, 0.65);

  s = reduceComputerUseFrame(s, { type: "mic_state", muted: true }, 40_200);
  assert.equal(s.micActive, false);
  assert.equal(s.audioLevel, 0);

  // fastpath clears thinking.
  s = reduceComputerUseFrame(
    s,
    { type: "fastpath", command: "scroll_down" },
    40_250,
  );
  assert.equal(s.thinking, false);

  // session_state active sets sessionActive and startedAt; subsequent active preserves startedAt.
  s = reduceComputerUseFrame(
    s,
    { type: "session_state", active: true },
    40_300,
  );
  assert.equal(s.sessionActive, true);
  assert.equal(s.startedAt, 40_300);
  s = reduceComputerUseFrame(
    s,
    { type: "session_state", active: true },
    41_000,
  );
  assert.equal(s.startedAt, 40_300);

  // session_state inactive clears mic, audio, thinking, checkingSafety, statusText, startedAt.
  s = {
    ...s,
    micActive: true,
    audioLevel: 0.8,
    thinking: true,
    checkingSafety: true,
    statusText: "Acting",
  };
  s = reduceComputerUseFrame(
    s,
    { type: "session_state", active: false },
    41_500,
  );
  assert.equal(s.sessionActive, false);
  assert.equal(s.startedAt, null);
  assert.equal(s.micActive, false);
  assert.equal(s.audioLevel, 0);
  assert.equal(s.thinking, false);
  assert.equal(s.checkingSafety, false);
  assert.equal(s.statusText, "");
});

test("thinking and checkingSafety clear on error, idle state, and idle ready frames", () => {
  let s = {
    ...createInitialState(),
    sessionActive: true,
    micActive: true,
    audioLevel: 0.5,
    thinking: true,
    checkingSafety: true,
    statusText: "Waiting for response",
  };

  // error clears thinking and checkingSafety.
  s = reduceComputerUseFrame(
    s,
    { type: "error", message: "model error" },
    50_000,
  );
  assert.equal(s.error, "model error");
  assert.equal(s.thinking, false);
  assert.equal(s.checkingSafety, false);

  // state with session_active=false clears thinking, checkingSafety, statusText, audioLevel.
  s = {
    ...s,
    thinking: true,
    checkingSafety: true,
    statusText: "Busy",
    audioLevel: 0.7,
  };
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "Mac",
      mode: "idle",
    },
    50_100,
  );
  assert.equal(s.sessionActive, false);
  assert.equal(s.thinking, false);
  assert.equal(s.checkingSafety, false);
  assert.equal(s.statusText, "");
  assert.equal(s.audioLevel, 0);

  // ready with session_active=false clears micActive, audioLevel, thinking, checkingSafety.
  s = {
    ...s,
    micActive: true,
    audioLevel: 0.4,
    thinking: true,
    checkingSafety: true,
  };
  s = reduceComputerUseFrame(
    s,
    {
      type: "ready",
      settings: { ...DEFAULT_SETTINGS },
      session_active: false,
      host_connected: true,
      host_name: "Mac",
      overlays: {
        annotations: [],
        cards: [],
        banner: null,
        cursor: null,
        version: 1,
      },
    },
    50_200,
  );
  assert.equal(s.micActive, false);
  assert.equal(s.audioLevel, 0);
  assert.equal(s.thinking, false);
  assert.equal(s.checkingSafety, false);
});

test("safetyHistory deduplicates entries by verdict.action_id", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    { type: "safety", verdict: reviewVerdict, action: null },
    60_000,
  );
  s = reduceComputerUseFrame(
    s,
    {
      type: "safety",
      verdict: { ...reviewVerdict, summary: "Updated summary" },
      action: null,
    },
    60_500,
  );
  assert.equal(s.safetyHistory.length, 1);
  assert.equal(s.safetyHistory[0].verdict.action_id, "act-9");
  assert.equal(s.safetyHistory[0].verdict.summary, "Updated summary");

  s = reduceComputerUseFrame(
    s,
    {
      type: "safety",
      verdict: { ...reviewVerdict, action_id: "act-11" },
      action: null,
    },
    61_000,
  );
  assert.equal(s.safetyHistory.length, 2);
  assert.deepEqual(
    s.safetyHistory.map((h) => h.verdict.action_id),
    ["act-11", "act-9"],
  );
});

test("transcript coalesces duplicate consecutive final user entries within 5s and permissions skips not_determined mic", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Open Safari", final: true },
    70_000,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Open Safari", final: true },
    72_500,
  );
  assert.equal(s.transcript.length, 1);
  assert.equal(s.transcript[0].ts, 72_500);

  // Beyond 5s, repeated user prompt is kept as a new turn.
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Open Safari", final: true },
    78_000,
  );
  assert.equal(s.transcript.length, 2);

  // Microphone not_determined does not raise a permanent warning banner.
  s = reduceComputerUseFrame(
    s,
    {
      type: "permissions",
      screen_recording: "granted",
      accessibility: "granted",
      microphone: "not_determined",
    },
    80_000,
  );
  assert.equal(
    s.hostNotices.find((n) => n.kind === "permissions"),
    undefined,
  );

  // Microphone denied still warns.
  s = reduceComputerUseFrame(
    s,
    {
      type: "permissions",
      screen_recording: "granted",
      accessibility: "granted",
      microphone: "denied",
    },
    81_000,
  );
  assert.ok(
    s.hostNotices
      .find((n) => n.kind === "permissions")
      ?.message.includes("Microphone"),
  );
});

test("voice_output defaults to false, overlay_fade_s defaults to 30, and live settings updates preserve explicit false/0", () => {
  assert.equal(DEFAULT_SETTINGS.voice_output, false);
  assert.equal(DEFAULT_SETTINGS.overlay_fade_s, 30.0);

  let s = createInitialState();
  assert.equal(s.settings.voice_output, false);
  assert.equal(s.settings.overlay_fade_s, 30.0);

  // Live settings frame enables spoken replies and sets 10s fade.
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      settings: { voice_output: true, overlay_fade_s: 10 },
    },
    90_000,
  );
  assert.equal(s.settings.voice_output, true);
  assert.equal(s.settings.overlay_fade_s, 10);

  // Explicit false and explicit 0 must overwrite cleanly (not fall back to defaults).
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      settings: { voice_output: false, overlay_fade_s: 0 },
    },
    91_000,
  );
  assert.equal(s.settings.voice_output, false);
  assert.equal(s.settings.overlay_fade_s, 0);

  // Card patch supports ttl_s updates.
  s = applyOverlayEvent(s, {
    type: "show_card",
    card: { ...sampleCard, pinned: false, ttl_s: 5 },
  });
  assert.equal(s.overlays.cards[0].ttl_s, 5);
  s = applyOverlayEvent(s, {
    type: "update_card",
    id: "rps-1",
    patch: { ttl_s: 0 },
  });
  assert.equal(s.overlays.cards[0].ttl_s, 0);
});

test("confirm_required preserves target crop preview and computes safe crosshair coordinates", () => {
  let s = createInitialState();
  const verdict: SafetyVerdict = {
    ...reviewVerdict,
    tier: "confirm_required",
    action_id: "act-crop-1",
    summary: "Click Pay $49.00",
    target_crop_b64: "/9j/4AAQSkZJRg==",
    target_crop_x: 52,
    target_crop_y: 48,
  };
  s = reduceComputerUseFrame(
    s,
    { type: "safety", verdict, action: null },
    100_000,
  );
  assert.equal(s.pendingSafety?.verdict.target_crop_b64, "/9j/4AAQSkZJRg==");
  assert.equal(s.pendingSafety?.verdict.target_crop_x, 52);
  assert.equal(s.pendingSafety?.verdict.target_crop_y, 48);

  const preview = safetyTargetPreview(s.pendingSafety?.verdict);
  assert.deepEqual(preview, {
    src: "data:image/jpeg;base64,/9j/4AAQSkZJRg==",
    xPct: 52,
    yPct: 48,
  });

  // Omitted 0 coordinates (from Go omitempty) map cleanly to 0%, and out-of-range values clamp.
  assert.deepEqual(
    safetyTargetPreview({
      ...verdict,
      target_crop_x: undefined,
      target_crop_y: 145,
    }),
    { src: "data:image/jpeg;base64,/9j/4AAQSkZJRg==", xPct: 0, yPct: 100 },
  );

  // Missing or malformed base64 returns null.
  assert.equal(safetyTargetPreview({ ...verdict, target_crop_b64: "" }), null);
  assert.equal(
    safetyTargetPreview({ ...verdict, target_crop_b64: "javascript:alert(1)" }),
    null,
  );
});

test("safety_probe and dry_run default to false and toggle cleanly via settings frame", () => {
  assert.equal(DEFAULT_SETTINGS.safety_probe, false);
  assert.equal(DEFAULT_SETTINGS.dry_run, false);
  let s = createInitialState();
  assert.equal(s.settings.safety_probe, false);
  assert.equal(s.settings.dry_run, false);

  s = reduceComputerUseFrame(
    s,
    { type: "settings", settings: { safety_probe: true, dry_run: true } },
    110_000,
  );
  assert.equal(s.settings.safety_probe, true);
  assert.equal(s.settings.dry_run, true);

  s = reduceComputerUseFrame(
    s,
    { type: "settings", settings: { safety_probe: false, dry_run: false } },
    111_000,
  );
  assert.equal(s.settings.safety_probe, false);
  assert.equal(s.settings.dry_run, false);
});

test("reactive_funnel frame populates funnelBadge and clears on interrupted/stop/idle", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "acting",
    },
    120_000,
  );

  // Step progress badge (Step 2/4)
  s = reduceComputerUseFrame(
    s,
    {
      type: "reactive_funnel",
      goal: "Send quarterly report",
      source: "scout:screen_delta",
      kind: "ui_change",
      step_index: 2,
      total_steps: 4,
      summary: "Page settled; click Send",
      proactive: true,
      arbitrated: false,
    },
    121_000,
  );
  assert.equal(s.funnelBadge?.label, "Step 2/4");
  assert.equal(s.funnelBadge?.proactive, true);
  assert.equal(s.funnelBadge?.stepIndex, 2);
  assert.equal(s.funnelBadge?.totalSteps, 4);
  assert.equal(s.funnelBadge?.ts, 121_000);

  // Proactive wake without explicit step count falls back to Auto-stepping.
  s = reduceComputerUseFrame(
    s,
    {
      type: "reactive_funnel",
      source: "os:ax_observer",
      kind: "obstacle",
      proactive: true,
      summary: "Dismiss modal",
    },
    122_000,
  );
  assert.equal(s.funnelBadge?.label, "Auto-stepping");

  // Arbitrated verification label.
  s = reduceComputerUseFrame(
    s,
    {
      type: "reactive_funnel",
      source: "advisor:arbitration",
      kind: "grounding",
      arbitrated: true,
    },
    122_500,
  );
  assert.equal(s.funnelBadge?.label, "Verifying");

  // Interrupted / idle / emergency_stop clear funnelBadge immediately and trigger barge-in flash.
  s = reduceComputerUseFrame(s, { type: "interrupted" }, 123_000);
  assert.equal(s.funnelBadge, null);
  assert.equal(s.bargeInFlashTs, 123_000);

  // Finalized assistant transcript clears both bargeInFlashTs and active funnelBadge.
  s = reduceComputerUseFrame(
    s,
    { type: "reactive_funnel", step_index: 1, total_steps: 3, proactive: true },
    124_000,
  );
  assert.equal(s.funnelBadge?.label, "Step 1/3");
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "computer_use", text: "Done.", final: true },
    124_500,
  );
  assert.equal(s.funnelBadge, null);
  assert.equal(s.bargeInFlashTs, 0);

  s = reduceComputerUseFrame(
    s,
    { type: "reactive_funnel", step_index: 2, total_steps: 3, proactive: true },
    124_800,
  );
  assert.equal(s.funnelBadge?.label, "Step 2/3");
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "idle",
    },
    125_000,
  );
  assert.equal(s.funnelBadge, null);
});

test("edge-aware overlay label clamping flips below near top edge and respects 8px viewport margins", () => {
  const vw = 1000;
  const vh = 800;

  // Pointer near top edge (y=20 < labelH(34) + offset(32) + 8 = 74 && y < vh/2) flips BELOW.
  const topPtr = computeAnnotationLabelLayout(
    { kind: "pointer", x: 500, y: 25, label: "Search bar" },
    { x: 500, y: 20, w: 140, h: 40 },
    vw,
    vh,
    120,
    34,
  );
  assert.equal(topPtr.below, true);
  assert.equal(topPtr.placeAbove, false);
  assert.ok(topPtr.topPx !== null && 20 + topPtr.topPx >= 20 + 32);

  // Pointer in middle of screen stays ABOVE target.
  const midPtr = computeAnnotationLabelLayout(
    { kind: "pointer", x: 500, y: 500, label: "Submit" },
    { x: 500, y: 400, w: 140, h: 40 },
    vw,
    vh,
    120,
    34,
  );
  assert.equal(midPtr.below, false);
  assert.equal(midPtr.placeAbove, true);
  assert.ok(midPtr.topPx !== null && 400 + midPtr.topPx < 400);

  // Pointer near far-left and far-right edges clamps strictly within 8px margins.
  const leftPtr = computeAnnotationLabelLayout(
    { kind: "pointer", x: 2, y: 400, label: "Edge left label" },
    { x: 2, y: 400, w: 140, h: 40 },
    vw,
    vh,
    160,
    34,
  );
  assert.ok(
    leftPtr.leftPx !== null && 2 + leftPtr.leftPx >= OVERLAY_EDGE_MARGIN,
  );

  const rightPtr = computeAnnotationLabelLayout(
    { kind: "pointer", x: 998, y: 400, label: "Edge right label" },
    { x: 998, y: 400, w: 140, h: 40 },
    vw,
    vh,
    160,
    34,
  );
  assert.ok(
    rightPtr.leftPx !== null &&
      998 + rightPtr.leftPx + 160 <= vw - OVERLAY_EDGE_MARGIN,
  );

  // Circle near bottom edge flips label above and stays within 8px top/bottom margin.
  const botCircle = computeAnnotationLabelLayout(
    { kind: "circle", x: 500, y: 970, w: 80, h: 60, label: "Dock icon" },
    { x: 460, y: 740, w: 80, h: 48 },
    vw,
    vh,
    120,
    34,
  );
  assert.equal(botCircle.placeAbove, true);
  assert.ok(
    botCircle.topPx !== null &&
      740 + botCircle.topPx + 34 <= vh - OVERLAY_EDGE_MARGIN,
  );

  // clampViewportMargin helper enforces 8px bounds on small viewports.
  assert.equal(clampViewportMargin(-40, 800), 8);
  assert.equal(clampViewportMargin(900, 800), 792);
});

test("push_to_talk and background_ax default to false and update via settings and hud_ready frames", () => {
  assert.equal(DEFAULT_SETTINGS.push_to_talk, false);
  assert.equal(DEFAULT_SETTINGS.background_ax, false);

  let s = createInitialState();
  assert.equal(s.settings.push_to_talk, false);
  assert.equal(s.settings.background_ax, false);

  // hud_ready hydrates phase, settings, sessionActive, and preserves existing overlays if omitted.
  s = applyOverlayEvent(s, {
    type: "show_text",
    banner: { text: "Kept banner", ttl_s: 30 },
  });
  s = reduceComputerUseFrame(
    s,
    {
      type: "hud_ready",
      settings: { push_to_talk: true, background_ax: true, dry_run: true },
      session_active: true,
      host_connected: true,
      host_name: "MacBook Pro",
    },
    130_000,
  );
  assert.equal(s.phase, "ready");
  assert.equal(s.sessionActive, true);
  assert.equal(s.hostConnected, true);
  assert.equal(s.hostName, "MacBook Pro");
  assert.equal(s.settings.push_to_talk, true);
  assert.equal(s.settings.background_ax, true);
  assert.equal(s.settings.dry_run, true);
  assert.equal(s.overlays.banner?.text, "Kept banner");

  // Settings frame toggles push_to_talk and background_ax back off cleanly.
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      settings: { push_to_talk: false, background_ax: false },
    },
    131_000,
  );
  assert.equal(s.settings.push_to_talk, false);
  assert.equal(s.settings.background_ax, false);
  assert.equal(s.settings.dry_run, true);
});

test("overlay frames handle snapshot, /host payload, and banner forms cleanly", () => {
  let s = createInitialState();

  // /host wrapped snapshot payload
  s = reduceComputerUseFrame(
    s,
    {
      type: "overlay",
      payload: {
        type: "snapshot",
        snapshot: {
          annotations: [],
          cards: [],
          banner: { text: "Practice preview ready", ttl_s: 30 },
          cursor: null,
          version: 7,
        },
      },
    },
    140_000,
  );
  assert.equal(s.overlays.banner?.text, "Practice preview ready");
  assert.equal(s.overlays.version, 7);

  // /host incremental show_text payload
  s = reduceComputerUseFrame(
    s,
    {
      type: "overlay",
      payload: {
        type: "show_text",
        banner: { text: "Clicked Layer Mask", ttl_s: 15 },
      },
    },
    141_000,
  );
  assert.equal(s.overlays.banner?.text, "Clicked Layer Mask");

  // Direct banner clear
  s = reduceComputerUseFrame(s, { type: "overlay", banner: null }, 142_000);
  assert.equal(s.overlays.banner, null);
});

test("WebSocket client tracks lastInbound liveness and applies 0.8..1.2x reconnect backoff jitter", () => {
  const clientSrc = readFileSync(
    fileURLToPath(new URL("./client.svelte.ts", import.meta.url)),
    "utf8",
  );
  assert.match(
    clientSrc,
    /this\.lastInbound\s*=\s*Date\.now\(\)/,
    "client must stamp lastInbound on open/message",
  );
  assert.match(
    clientSrc,
    /Date\.now\(\)\s*-\s*this\.lastInbound\s*>\s*3\s*\*\s*PING_INTERVAL_MS/,
    "ping timer must close stale sockets after 3 * PING_INTERVAL_MS without inbound frames",
  );
  assert.match(
    clientSrc,
    /this\.unansweredPings\s*>=\s*2/,
    "ping timer must require unanswered pings so background-tab timer throttling never drops a healthy socket",
  );
  assert.match(
    clientSrc,
    /computeReconnectJitterDelay/,
    "reconnect backoff must apply multiplicative jitter",
  );
  assert.match(
    clientSrc,
    /0\.8\s*\+\s*r\s*\*\s*0\.4/,
    "reconnect backoff jitter must span 0.8..1.2x",
  );
});

test("transcript assigns unique monotonic ids even in the same millisecond after 100 entries", () => {
  let s = createInitialState();
  for (let i = 0; i < 105; i++) {
    // Use the exact same timestamp across the 100-entry rolling cap boundary.
    const role = i % 2 === 0 ? "user" : "computer_use";
    s = reduceComputerUseFrame(
      s,
      { type: "transcript", role, text: `msg-${i}`, final: true },
      200_000,
    );
  }
  assert.equal(s.transcript.length, 100);
  const ids = s.transcript.map((entry) => entry.id);
  assert.equal(
    new Set(ids).size,
    ids.length,
    "transcript entries must never have duplicate keys",
  );
});

test("shouldStopBrowserMicForFrame stops mic on stop/mute/idle/inactive frames only", () => {
  assert.equal(shouldStopBrowserMicForFrame({ type: "emergency_stop" }), true);
  assert.equal(
    shouldStopBrowserMicForFrame({ type: "session_state", active: false }),
    true,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({ type: "session_state", active: true }),
    false,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({ type: "mic_state", muted: true }),
    true,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({ type: "mic_state", muted: false }),
    false,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "Host",
      mode: "idle",
    }),
    true,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Host",
      mode: "observing",
    }),
    false,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "session_timer",
      elapsed_s: 300,
      idle_s: 180,
      muted: true,
    }),
    true,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "session_timer",
      elapsed_s: 120,
      idle_s: 20,
      auto_muted: true,
    }),
    true,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "session_timer",
      elapsed_s: 120,
      idle_s: 60,
      muted: true,
    }),
    false,
  );
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "session_timer",
      elapsed_s: 300,
      idle_s: 200,
      muted: false,
    }),
    false,
  );
  assert.equal(shouldStopBrowserMicForFrame({ type: "pong" }), false);
});

test("client.svelte.ts handles browserMic lifecycle, dispose(), and review_skip early return", () => {
  const clientSrc = readFileSync(
    fileURLToPath(new URL("./client.svelte.ts", import.meta.url)),
    "utf8",
  );
  assert.match(
    clientSrc,
    /shouldStopBrowserMicForFrame\(frame\)/,
    "client must check shouldStopBrowserMicForFrame",
  );
  assert.match(
    clientSrc,
    /sock\.onclose\s*=\s*\(\)\s*=>\s*\{[\s\S]*?this\.browserMic\.stop\(\)/,
    "sock.onclose must stop browserMic",
  );
  assert.match(
    clientSrc,
    /continueSession\([\s\S]*?this\.startBrowserMic\(\)/,
    "continueSession must start browserMic in browser mode",
  );
  assert.match(
    clientSrc,
    /dispose\(\)\s*\{[\s\S]*?delete w\.__adkcuOnHudEvent[\s\S]*?delete w\.__adkcuOnOverlayEvent[\s\S]*?delete w\.__adkcuSetAudioLevel/,
    "dispose() must clean up window.__adkcu* callbacks",
  );
  assert.match(
    clientSrc,
    /postBridgeMessage\(["']hud["'],\s*\{\s*review_skip:\s*actionId\s*\}\)[\s\S]*?return;?\s*\n\s*\}/,
    "decideSafety must return early on review_skip to await safety_resolved",
  );
});

test("applyOptimisticUserMessage echoes at 0ms, survives echo for Thinking -> Planning, and reconciles cleanly with zero duplicates", () => {
  let s = createInitialState();
  // Even with stale statusText from an earlier turn, optimistic submit immediately overrides it.
  s = { ...s, statusText: "Previous status" };

  const t0 = 500_000;
  s = applyOptimisticUserMessage(s, "  Open   Mail and draft a reply  ", t0);
  assert.equal(s.transcript.length, 1);
  assert.equal(s.transcript[0].role, "user");
  assert.equal(s.transcript[0].text, "Open   Mail and draft a reply");
  assert.equal(s.transcript[0].optimistic, true);
  assert.equal(s.thinking, true);
  assert.equal(s.optimisticPendingAt, t0);
  assert.equal(s.turnStartedAt, t0);
  assert.equal(s.statusText, "");
  assert.equal(deriveOrbState(s), "thinking");
  assert.equal(deriveStatusLabel(s, t0), "Thinking…");

  const originalId = s.transcript[0].id;

  // Identical double-submit within 500ms does not duplicate the entry.
  s = applyOptimisticUserMessage(s, "Open Mail and draft a reply", t0 + 120);
  assert.equal(s.transcript.length, 1);
  assert.equal(s.transcript[0].id, originalId);

  // In-flight cold-start pre-ack `state(session_active: false)` preserves optimistic phase during grace window.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "Mac",
      mode: "idle",
    },
    t0 + 250,
  );
  assert.equal(s.thinking, true);
  assert.notEqual(s.optimisticPendingAt, null);
  assert.equal(deriveStatusLabel(s, t0 + 300), "Thinking…");

  // Real server user echo arrives quickly (within 50ms): reconciles in-place with zero duplicates,
  // clears optimisticPendingAt, AND preserves turnStartedAt so Thinking -> Planning still progresses at 900ms!
  s = reduceComputerUseFrame(
    s,
    {
      type: "transcript",
      role: "user",
      text: "Open Mail and draft a reply",
      final: true,
    },
    t0 + 320,
  );
  assert.equal(s.transcript.length, 1);
  assert.equal(s.transcript[0].id, originalId);
  assert.equal(s.transcript[0].optimistic, false);
  assert.equal(s.optimisticPendingAt, null);
  assert.equal(s.thinking, true);
  assert.equal(deriveStatusLabel(s, t0 + 320), "Thinking…");
  assert.equal(
    deriveStatusLabel(s, t0 + 120 + OPTIMISTIC_PLANNING_MS),
    "Planning…",
  );

  // Assistant reply arrives and completes cleanly.
  s = reduceComputerUseFrame(
    s,
    {
      type: "transcript",
      role: "computer_use",
      text: "Opened Mail and started your draft.",
      final: true,
    },
    t0 + 7_200,
  );
  assert.equal(s.transcript.length, 2);
  assert.equal(s.thinking, false);
  assert.equal(s.optimisticPendingAt, null);
  assert.equal(s.turnStartedAt, null);
});

test("optimistic follow-up while assistant streams never duplicates user bubble or orphans assistant partial, and voice partial never overwrites typed bubble", () => {
  let s = createInitialState();
  const t0 = 600_000;

  // Earlier assistant reply is actively streaming.
  s = reduceComputerUseFrame(
    s,
    {
      type: "transcript",
      role: "computer_use",
      text: "Working on it...",
      final: false,
    },
    t0,
  );
  const assistantId = s.transcript[0].id;

  // User types a follow-up while the assistant is still streaming.
  s = applyOptimisticUserMessage(s, "go to chrome", t0 + 100);
  assert.equal(s.transcript.length, 2);
  const userId = s.transcript[1].id;
  assert.equal(s.transcript[1].optimistic, true);

  // Another chunk of the earlier assistant reply arrives before server echoes the user follow-up.
  s = reduceComputerUseFrame(
    s,
    {
      type: "transcript",
      role: "computer_use",
      text: "Working on it... almost done.",
      final: true,
    },
    t0 + 150,
  );
  // Earlier assistant entry updated in-place (no orphan) and optimistic user entry remains pending!
  assert.equal(s.transcript.length, 2);
  assert.equal(s.transcript[0].id, assistantId);
  assert.equal(s.transcript[0].final, true);
  assert.equal(s.transcript[1].id, userId);
  assert.equal(s.transcript[1].optimistic, true);
  assert.equal(s.thinking, true);

  // Server echoes the final user follow-up -> reconciles in-place with zero duplicates.
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "go to chrome", final: true },
    t0 + 220,
  );
  assert.equal(s.transcript.length, 2);
  assert.equal(s.transcript[1].id, userId);
  assert.equal(s.transcript[1].optimistic, false);

  // A voice partial ("go") must NEVER overwrite a separate typed optimistic bubble ("go to chrome").
  s = applyOptimisticUserMessage(s, "go to chrome", t0 + 1_000);
  assert.equal(s.transcript.length, 3);
  const typedId = s.transcript[2].id;
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "go", final: false },
    t0 + 1_100,
  );
  assert.equal(s.transcript.length, 4);
  assert.equal(s.transcript[2].id, typedId);
  assert.equal(s.transcript[2].text, "go to chrome");
  assert.equal(s.transcript[3].text, "go");
  assert.equal(s.transcript[3].final, false);

  // Watchdog helper expires stale unacknowledged optimistic turn but ignores newer turns.
  let w = applyOptimisticUserMessage(createInitialState(), "Hello", t0 + 2_000);
  assert.equal(OPTIMISTIC_TIMEOUT_MS, 10_000);
  assert.equal(
    expireOptimisticPending(w, t0 + 9_999).optimisticPendingAt,
    t0 + 2_000,
  );
  w = expireOptimisticPending(w, t0 + 2_000);
  assert.equal(w.optimisticPendingAt, null);
  assert.equal(w.thinking, false);
  assert.equal(w.turnStartedAt, null);
});

test("formatActionTickerLabel and live action-ticker TTL, clearing, and safety-block handling", () => {
  assert.equal(formatActionTickerLabel("click"), "Clicking…");
  assert.equal(formatActionTickerLabel("double_click"), "Clicking…");
  assert.equal(formatActionTickerLabel("right_click"), "Clicking…");
  assert.equal(formatActionTickerLabel("type_text"), "Typing…");
  assert.equal(formatActionTickerLabel("press_key"), "Typing…");
  assert.equal(formatActionTickerLabel("hotkey"), "Typing…");
  assert.equal(formatActionTickerLabel("scroll"), "Scrolling…");
  assert.equal(formatActionTickerLabel("scroll_down"), "Scrolling…");
  assert.equal(formatActionTickerLabel("drag"), "Dragging…");
  assert.equal(formatActionTickerLabel("open_url"), "Navigating…");
  assert.equal(formatActionTickerLabel("open_app"), "Navigating…");
  assert.equal(formatActionTickerLabel("browser_act"), "Navigating…");
  assert.equal(formatActionTickerLabel("verify"), "Checking…");
  assert.equal(formatActionTickerLabel("precision_locate"), "Checking…");
  assert.equal(formatActionTickerLabel("point_control"), "");
  assert.equal(formatActionTickerLabel("move"), "");
  assert.equal(formatActionTickerLabel("wait"), "");
  assert.equal(formatActionTickerLabel("capture_clip"), "");
  assert.equal(formatActionTickerLabel("safety_blocked"), "");
  assert.equal(formatActionTickerLabel("unknown_noop"), "");

  let s = createInitialState();
  const t0 = 700_000;
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "acting",
    },
    t0,
  );
  assert.equal(deriveStatusLabel(s, t0), "Acting…");

  // ghost_cursor{visible:false} ~100ms after click keeps "Clicking…" visible until turn idle/observing or TTL.
  s = reduceComputerUseFrame(
    s,
    {
      type: "ghost_cursor",
      x: 320,
      y: 410,
      visible: true,
      action_kind: "click",
      label: "Compose",
    },
    t0 + 50,
  );
  assert.equal(s.overlays.cursor?.action_kind, "click");
  assert.equal(deriveStatusLabel(s, t0 + 60), "Clicking…");
  s = reduceComputerUseFrame(
    s,
    { type: "ghost_cursor", visible: false },
    t0 + 150,
  );
  assert.equal(s.overlays.cursor?.visible, false);
  assert.equal(s.liveActionLabel, "Clicking…");
  assert.equal(deriveStatusLabel(s, t0 + 160), "Clicking…");

  // TTL is ALWAYS enforced even while mode === 'acting' so stale verbs never linger 20s later.
  assert.equal(
    deriveStatusLabel(s, t0 + 50 + LIVE_ACTION_TTL_MS + 100),
    "Acting…",
  );

  // Mode returning to observing or idle clears liveActionLabel cleanly.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "observing",
    },
    t0 + 170,
  );
  assert.equal(s.liveActionLabel, "");
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "acting",
    },
    t0 + 180,
  );

  // safety_blocked cursor and safety block frame both clear stale live action labels.
  s = reduceComputerUseFrame(
    s,
    {
      type: "overlay",
      payload: {
        type: "set_cursor",
        cursor: { x: 320, y: 410, visible: true, action_kind: "click" },
      },
    },
    t0 + 190,
  );
  assert.equal(deriveStatusLabel(s, t0 + 192), "Clicking…");
  s = reduceComputerUseFrame(
    s,
    {
      type: "overlay",
      payload: {
        type: "set_cursor",
        cursor: {
          x: 320,
          y: 410,
          visible: true,
          action_kind: "safety_blocked",
        },
      },
    },
    t0 + 195,
  );
  assert.equal(s.liveActionLabel, "");
  assert.equal(deriveStatusLabel(s, t0 + 198), "Acting…");

  // action frame supports both `kind`, `action`, and the server's `command` key.
  s = reduceComputerUseFrame(
    s,
    {
      type: "action",
      command: {
        id: "a1",
        frame_id: 1,
        deadline_ms: 5000,
        kind: "open_url",
        args: { url: "https://example.com" },
      },
    },
    t0 + 200,
  );
  assert.equal(deriveStatusLabel(s, t0 + 210), "Navigating…");

  // New user final transcript clears stale action label from the prior turn.
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Next step", final: true },
    t0 + 250,
  );
  assert.equal(s.liveActionLabel, "");

  // Snapshot with cursor visible:false preserves action label (actions.go defers hideGhostCursor ~100ms after SendAction),
  // until mode returns to idle/observing or TTL expires.
  s = reduceComputerUseFrame(s, { type: "action", kind: "drag" }, t0 + 300);
  assert.equal(deriveStatusLabel(s, t0 + 310), "Dragging…");
  s = reduceComputerUseFrame(
    s,
    {
      type: "overlay",
      snapshot: {
        annotations: [],
        cards: [],
        banner: null,
        cursor: { x: 0, y: 0, visible: false, action_kind: "drag" },
        version: 2,
      },
    },
    t0 + 320,
  );
  assert.equal(s.liveActionLabel, "Dragging…");
  assert.equal(deriveStatusLabel(s, t0 + 330), "Dragging…");
  assert.equal(
    deriveStatusLabel(s, t0 + 300 + LIVE_ACTION_TTL_MS + 100),
    "Acting…",
  );
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "Mac",
      mode: "idle",
    },
    t0 + 340,
  );
  assert.equal(s.liveActionLabel, "");
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "acting",
    },
    t0 + 345,
  );

  // Safety block verdict clears any active ticker.
  s = reduceComputerUseFrame(s, { type: "action", kind: "click" }, t0 + 350);
  assert.equal(s.liveActionLabel, "Clicking…");
  s = reduceComputerUseFrame(
    s,
    {
      type: "safety",
      verdict: { ...reviewVerdict, tier: "block", action_id: "blk-1" },
      action: null,
    },
    t0 + 360,
  );
  assert.equal(s.liveActionLabel, "");

  // Fastpath completion clears thinking and live action ticker cleanly.
  s = reduceComputerUseFrame(
    s,
    { type: "fastpath", kind: "point_control", label: "Pointed", ok: true },
    t0 + 400,
  );
  assert.equal(s.liveActionLabel, "");
  assert.equal(s.thinking, false);

  // Verify client.svelte.ts guards double-submit, disconnected send, and 10s watchdog.
  const clientSrc = readFileSync(
    fileURLToPath(new URL("./client.svelte.ts", import.meta.url)),
    "utf8",
  );
  assert.match(
    clientSrc,
    /this\.lastSentNorm === norm && now - this\.lastSentAt <= 500/,
    "client must block rapid double-submit before sending",
  );
  assert.match(
    clientSrc,
    /if \(!sent && this\.demoMode === ["']live["']\)/,
    "client must surface error instead of hanging when disconnected",
  );
  assert.match(
    clientSrc,
    /armOptimisticWatchdog/,
    "client must arm 10s watchdog for unacknowledged optimistic turns",
  );
});

test("splitStreamWords preserves whitespace boundaries for per-word ACC fade animations", () => {
  assert.deepEqual(splitStreamWords(""), []);
  assert.deepEqual(splitStreamWords("Click Compose now"), [
    "Click ",
    "Compose ",
    "now",
  ]);
  assert.deepEqual(splitStreamWords("Open   Mail"), ["Open   ", "Mail"]);
});

test("wake-word settings default cleanly and merge via ready and settings frames", () => {
  assert.equal(DEFAULT_SETTINGS.voice_activation, "smart");
  assert.equal(DEFAULT_SETTINGS.wake_word, "Hey ADK");

  let s = createInitialState();
  assert.equal(s.settings.voice_activation, "smart");
  assert.equal(s.settings.wake_word, "Hey ADK");
  assert.equal(s.wakeAwake, false);

  // Settings frame enables wake_word mode and custom wake phrase.
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      settings: {
        voice_activation: "wake_word",
        wake_word: "  Hey Computer  ",
        push_to_talk: false,
      },
    },
    100_000,
  );
  assert.equal(s.settings.voice_activation, "wake_word");
  assert.equal(s.settings.wake_word, "Hey Computer");
  assert.equal(s.settings.push_to_talk, false);

  // Partial settings update preserves wake_word and voice_activation.
  s = reduceComputerUseFrame(
    s,
    { type: "settings", settings: { overlay_fade_s: 10 } },
    101_000,
  );
  assert.equal(s.settings.voice_activation, "wake_word");
  assert.equal(s.settings.wake_word, "Hey Computer");
  assert.equal(s.settings.overlay_fade_s, 10);

  // Empty/blank wake_word or invalid voice_activation falls back cleanly to defaults.
  s = reduceComputerUseFrame(
    s,
    {
      type: "settings",
      settings: {
        voice_activation: "" as unknown as "smart",
        wake_word: "   ",
      },
    },
    102_000,
  );
  assert.equal(s.settings.voice_activation, "smart");
  assert.equal(s.settings.wake_word, "Hey ADK");

  // ready frame merges wake settings cleanly.
  s = reduceComputerUseFrame(
    s,
    {
      type: "ready",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      settings: { voice_activation: "wake_word", wake_word: "Ok Desk" },
    },
    103_000,
  );
  assert.equal(s.settings.voice_activation, "wake_word");
  assert.equal(s.settings.wake_word, "Ok Desk");
});

test("wake_awake transitions via state frames and resets on session inactive, session_state, and emergency_stop", () => {
  let s = createInitialState();

  // Active session wakes up via state frame.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      wake_mode: "wake_word",
      wake_word: "Hey ADK",
      wake_awake: true,
    },
    200_000,
  );
  assert.equal(s.wakeAwake, true);
  assert.equal(s.settings.voice_activation, "wake_word");
  assert.equal(s.settings.wake_word, "Hey ADK");

  // Omitting wake_awake on an active state frame preserves current awake state.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "acting",
    },
    201_000,
  );
  assert.equal(s.wakeAwake, true);

  // Explicit wake_awake: false puts assistant back into standby.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      wake_awake: false,
    },
    202_000,
  );
  assert.equal(s.wakeAwake, false);

  // Inactive state frame always resets wakeAwake to false (even if wake_awake: true).
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      wake_awake: true,
    },
    203_000,
  );
  assert.equal(s.wakeAwake, true);
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "MacBook",
      mode: "idle",
      wake_awake: true,
    },
    204_000,
  );
  assert.equal(s.wakeAwake, false);

  // session_state { active: false } resets wakeAwake.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      wake_awake: true,
    },
    205_000,
  );
  assert.equal(s.wakeAwake, true);
  s = reduceComputerUseFrame(
    s,
    { type: "session_state", active: false },
    206_000,
  );
  assert.equal(s.wakeAwake, false);

  // emergency_stop resets wakeAwake.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      wake_awake: true,
    },
    207_000,
  );
  assert.equal(s.wakeAwake, true);
  s = reduceComputerUseFrame(
    s,
    { type: "emergency_stop", reason: "user" },
    208_000,
  );
  assert.equal(s.wakeAwake, false);
});

test("status_pulse updates inline pill progress, falls back structurally when blank, and routes via native bridge", () => {
  let s = createInitialState();
  const t0 = 300_000;
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "Mac",
      mode: "acting",
    },
    t0,
  );

  // Step 1 phase pulse renders inline without touching overlays.banner.
  s = reduceComputerUseFrame(
    s,
    { type: "status_pulse", step: 1, status: "Opening Chrome…" },
    t0 + 100,
  );
  assert.equal(s.progressStep, 1);
  assert.equal(s.progressLabel, "Opening Chrome…");
  assert.equal(s.overlays.banner, null);
  assert.equal(deriveStatusLabel(s, t0 + 200), "Opening Chrome…");

  // Subsequent action frame overrides via recency, then step 2 pulse takes over.
  s = reduceComputerUseFrame(s, { type: "action", kind: "click" }, t0 + 300);
  assert.equal(deriveStatusLabel(s, t0 + 350), "Clicking…");

  s = reduceComputerUseFrame(
    s,
    { type: "status_pulse", step: 2, status: "Verifying…" },
    t0 + 400,
  );
  assert.equal(s.progressStep, 2);
  assert.equal(deriveStatusLabel(s, t0 + 450), "Verifying…");

  // Blank status falls back structurally by step index (zero hardcoded English regex filters).
  s = reduceComputerUseFrame(
    s,
    { type: "status_pulse", step: 1, status: "   " },
    t0 + 480,
  );
  assert.equal(s.progressStep, 1);
  assert.equal(s.progressLabel, "Looking at screen…");

  s = reduceComputerUseFrame(
    s,
    { type: "status_pulse", step: 3, status: "" },
    t0 + 500,
  );
  assert.equal(s.progressStep, 3);
  assert.equal(s.progressLabel, "Planning next move…");
  assert.equal(deriveStatusLabel(s, t0 + 550), "Planning next move…");

  // Non-empty status text passes through verbatim without hardcoded English phrase filtering.
  s = reduceComputerUseFrame(
    s,
    { type: "status_pulse", step: 3, status: "Checking layout…" },
    t0 + 560,
  );
  assert.equal(s.progressLabel, "Checking layout…");

  // Final assistant transcript clears progress step & label cleanly.
  s = reduceComputerUseFrame(
    s,
    {
      type: "transcript",
      role: "computer_use",
      text: "Opened Chrome.",
      final: true,
    },
    t0 + 600,
  );
  assert.equal(s.progressStep, 0);
  assert.equal(s.progressLabel, "");

  // Native macOS bridge handleBridgeEvent must accept and route status_pulse to reduceComputerUseFrame.
  const clientSrc = readFileSync(
    fileURLToPath(new URL("./client.svelte.ts", import.meta.url)),
    "utf8",
  );
  const bridgeIdx = clientSrc.indexOf("handleBridgeEvent(");
  assert.ok(bridgeIdx >= 0, "client.svelte.ts must define handleBridgeEvent");
  const bridgeEnd = clientSrc.indexOf("\n  connectWs()", bridgeIdx);
  const bridgeBody = clientSrc.slice(
    bridgeIdx,
    bridgeEnd > bridgeIdx ? bridgeEnd : undefined,
  );
  assert.match(
    bridgeBody,
    /type === ["']status_pulse["']\s*\|\|[\s\S]*?reduceComputerUseFrame\(this\.state, frame\)/,
    "handleBridgeEvent must allowlist and route status_pulse frames to reduceComputerUseFrame",
  );
});

test("mic_state starting_mic and state/session_state reconnecting frames update HUD status cleanly (S1-5, S5-7)", () => {
  let s = createInitialState();
  const t0 = 800_000;

  assert.equal(s.micStarting, false);
  assert.equal(s.reconnecting, false);

  // S5-7: mic_state { muted: true, starting: true } enters Starting mic... without stopping browserMic.
  const startingFrame: WsServerFrame = {
    type: "mic_state",
    muted: true,
    starting: true,
  };
  assert.equal(shouldStopBrowserMicForFrame(startingFrame), false);
  s = reduceComputerUseFrame(s, startingFrame, t0);
  assert.equal(s.micStarting, true);
  assert.equal(s.micActive, false);
  assert.equal(s.audioLevel, 0);
  assert.equal(deriveStatusLabel(s, t0), "Starting mic...");

  // Once mic starts, mic_state { muted: false } flips micStarting -> false and micActive -> true.
  s = reduceComputerUseFrame(s, { type: "mic_state", muted: false }, t0 + 250);
  assert.equal(s.micStarting, false);
  assert.equal(s.micActive, true);
  assert.equal(deriveStatusLabel(s, t0 + 250), "Listening");

  // Premature mute clears both micStarting and micActive.
  s = reduceComputerUseFrame(
    s,
    { type: "mic_state", muted: true, starting: true },
    t0 + 400,
  );
  assert.equal(s.micStarting, true);
  s = reduceComputerUseFrame(s, { type: "mic_state", muted: true }, t0 + 500);
  assert.equal(s.micStarting, false);
  assert.equal(s.micActive, false);

  // S1-5: state { reconnecting: true } shows Reconnecting... and clears once reconnecting becomes false/omitted.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      reconnecting: true,
    },
    t0 + 600,
  );
  assert.equal(s.reconnecting, true);
  assert.equal(deriveStatusLabel(s, t0 + 600), "Reconnecting...");
  assert.equal(
    shouldStopBrowserMicForFrame({
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "MacBook",
      mode: "idle",
      reconnecting: true,
    }),
    false,
  );

  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook",
      mode: "observing",
      reconnecting: false,
    },
    t0 + 900,
  );
  assert.equal(s.reconnecting, false);
  assert.equal(deriveStatusLabel(s, t0 + 900), "Watching (muted)");

  // S1-5: session_state { active: true, reconnecting: true } sets reconnecting; active: false clears it.
  const sessReconnect: WsServerFrame = {
    type: "session_state",
    active: true,
    reconnecting: true,
  };
  assert.equal(shouldStopBrowserMicForFrame(sessReconnect), false);
  s = reduceComputerUseFrame(s, sessReconnect, t0 + 1000);
  assert.equal(s.sessionActive, true);
  assert.equal(s.reconnecting, true);
  assert.equal(deriveStatusLabel(s, t0 + 1000), "Reconnecting...");

  s = reduceComputerUseFrame(
    s,
    { type: "session_state", active: true },
    t0 + 1200,
  );
  assert.equal(s.reconnecting, false);

  // session_state { active: false, reconnecting: true } keeps session reconnecting without stopping browserMic.
  const sessReconnectInactive: WsServerFrame = {
    type: "session_state",
    active: false,
    reconnecting: true,
  };
  assert.equal(shouldStopBrowserMicForFrame(sessReconnectInactive), false);
  s = reduceComputerUseFrame(s, sessReconnectInactive, t0 + 1300);
  assert.equal(s.reconnecting, true);
  assert.equal(deriveStatusLabel(s, t0 + 1300), "Reconnecting...");

  // emergency_stop clears both reconnecting and micStarting.
  s = { ...s, micStarting: true, reconnecting: true };
  s = reduceComputerUseFrame(
    s,
    { type: "emergency_stop", reason: "user" },
    t0 + 1500,
  );
  assert.equal(s.micStarting, false);
  assert.equal(s.reconnecting, false);

  // ready frame clears reconnecting cleanly.
  s = { ...s, reconnecting: true };
  s = reduceComputerUseFrame(
    s,
    { type: "ready", session_active: true, host_connected: true },
    t0 + 1600,
  );
  assert.equal(s.reconnecting, false);

  // Unknown frame still hits default: return state.
  const before = s;
  s = reduceComputerUseFrame(
    s,
    { type: "future_unknown_frame" } as unknown as WsServerFrame,
    t0 + 1700,
  );
  assert.equal(s, before);
});

test("Web UI invariants: S5-8 narrow keys, S5-9 live audioLevel + same-origin frame poll, S5-10 deferred micActive", () => {
  const hudSrc = readFileSync(
    fileURLToPath(new URL("./ComputerUseHud.svelte", import.meta.url)),
    "utf8",
  );
  assert.match(
    hudSrc,
    /const lastTranscriptKey = \$derived\.by[\s\S]*?showThinkingPhase/,
    "HUD lastTranscriptKey must track showThinkingPhase so mounting .wt-thinking does not break auto-scroll",
  );
  assert.match(
    hudSrc,
    /scrollHeight - el\.scrollTop - el\.clientHeight <= 40/,
    "HUD must auto-scroll only within 40px of bottom",
  );
  assert.match(
    hudSrc,
    /onscroll=\{handleTranscriptScroll\}/,
    "HUD transcript must track manual scroll via onscroll",
  );
  assert.match(
    hudSrc,
    /const hudHitRectKey = \$derived\.by/,
    "HUD must derive narrow hudHitRectKey",
  );

  const stageSrc = readFileSync(
    fileURLToPath(new URL("../views/StageView.svelte", import.meta.url)),
    "utf8",
  );
  assert.match(
    stageSrc,
    /level=\{computerUse\.audioLevel\}/,
    "StageView orb must use computerUse.audioLevel",
  );
  assert.match(
    stageSrc,
    /\/frame\/latest\?t=/,
    "StageView must poll same-origin /api/frame/latest",
  );
  assert.equal(
    stageSrc.includes("blob:"),
    false,
    "StageView must never use blob: URLs",
  );
  assert.match(
    stageSrc,
    /Illustration/,
    "StageView must label mock fallback as Illustration",
  );

  const appSrc = readFileSync(
    fileURLToPath(new URL("../App.svelte", import.meta.url)),
    "utf8",
  );
  assert.match(
    appSrc,
    /level=\{computerUse\.audioLevel\}/,
    "App header orb must use computerUse.audioLevel",
  );
});

test("backend_info normalizes Vertex vs AI Studio state across ready and settings frames", () => {
  assert.equal(normalizeBackendInfo(null), null);
  assert.equal(
    normalizeBackendInfo({ backend: "bogus", configured: true }),
    null,
  );

  let s = createInitialState();
  assert.equal(s.backendInfo, null);

  s = reduceComputerUseFrame(s, {
    type: "ready",
    backend_info: { backend: "aistudio", configured: true },
  });
  assert.deepEqual(s.backendInfo, { backend: "aistudio", configured: true });

  // Switching to Vertex via settings frame updates backendInfo with project, regions, and credential metadata.
  s = reduceComputerUseFrame(s, {
    type: "settings",
    settings: { backend: "vertex", project: "demo-gcp-project", location: "eu" },
    backend_info: {
      backend: "vertex",
      configured: true,
      mode: "vertex",
      project: "demo-gcp-project",
      env_project: "env-gcp-project",
      live_location: "eu",
      planner_location: "global",
      has_api_key: true,
      api_key_source: "file",
      has_adc: true,
    },
  });
  assert.equal(s.settings.backend, "vertex");
  assert.equal(s.settings.location, "eu");
  assert.deepEqual(s.backendInfo, {
    backend: "vertex",
    configured: true,
    mode: "vertex",
    project: "demo-gcp-project",
    env_project: "env-gcp-project",
    live_location: "eu",
    planner_location: "global",
    has_api_key: true,
    api_key_source: "file",
    has_adc: true,
  });

  // Settings frame without backend_info preserves existing backendInfo.
  s = reduceComputerUseFrame(s, {
    type: "settings",
    settings: { overlay_fade_s: 10 },
  });
  assert.equal(s.backendInfo?.backend, "vertex");
  assert.equal(s.backendInfo?.project, "demo-gcp-project");
  assert.equal(s.settings.backend, "vertex");
});

test("isActiveMicListening is true only when orb is listening and mic is actively live", () => {
  const base = {
    ...createInitialState(),
    sessionActive: true,
    mode: "observing" as const,
  };

  // Manual mute / 180s idle auto-mute / typed-only session: orbState is listening, mic is off -> false.
  const muted = { ...base, micActive: false };
  assert.equal(deriveOrbState(muted), "listening");
  assert.equal(isActiveMicListening(muted, deriveOrbState(muted)), false);

  // Reconnecting with micActive still set -> false.
  const reconnecting = { ...base, micActive: true, reconnecting: true };
  assert.equal(deriveOrbState(reconnecting), "listening");
  assert.equal(
    isActiveMicListening(reconnecting, deriveOrbState(reconnecting)),
    false,
  );

  // Mic still starting -> false.
  const starting = { ...base, micActive: true, micStarting: true };
  assert.equal(deriveOrbState(starting), "listening");
  assert.equal(isActiveMicListening(starting, deriveOrbState(starting)), false);

  // Wake-word standby (not awake) -> false.
  const wakeStandby = {
    ...base,
    micActive: true,
    wakeAwake: false,
    settings: {
      ...DEFAULT_SETTINGS,
      voice_activation: "wake_word" as const,
      push_to_talk: false,
    },
  };
  assert.equal(deriveOrbState(wakeStandby), "listening");
  assert.equal(
    isActiveMicListening(wakeStandby, deriveOrbState(wakeStandby)),
    false,
  );

  // Wake-word awake -> true.
  const wakeAwake = { ...wakeStandby, wakeAwake: true };
  assert.equal(deriveOrbState(wakeAwake), "listening");
  assert.equal(
    isActiveMicListening(wakeAwake, deriveOrbState(wakeAwake)),
    true,
  );

  // Always-on (smart voice activation) with live mic -> true.
  const alwaysOn = {
    ...base,
    micActive: true,
    settings: {
      ...DEFAULT_SETTINGS,
      voice_activation: "smart" as const,
      push_to_talk: false,
    },
  };
  assert.equal(deriveOrbState(alwaysOn), "listening");
  assert.equal(isActiveMicListening(alwaysOn, deriveOrbState(alwaysOn)), true);

  // Acting or thinking with mic hot -> false (orbState is not listening).
  const acting = { ...alwaysOn, mode: "acting" as const };
  assert.equal(deriveOrbState(acting), "acting");
  assert.equal(isActiveMicListening(acting, deriveOrbState(acting)), false);
});

test("pendingSafety survives idle state frames when no Live session is active and resolves on safety_resolved", () => {
  let s = createInitialState();
  const confirmVerdict: SafetyVerdict = {
    ...reviewVerdict,
    tier: "confirm_required",
    action_id: "act-typed-confirm-1",
    countdown_s: 0,
    summary: "Delete draft",
  };
  s = reduceComputerUseFrame(
    s,
    { type: "safety", verdict: confirmVerdict, action: null },
    80_000,
  );
  assert.equal(s.sessionActive, false);
  assert.equal(s.pendingSafety?.verdict.action_id, "act-typed-confirm-1");
  assert.equal(deriveOrbState(s), "confirm");

  // Typed-only / POST /api/run turn teardown broadcasts state { session_active: false, mode: "idle" }.
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: false,
      host_connected: true,
      host_name: "Host",
      mode: "idle",
    },
    80_100,
  );
  assert.equal(s.pendingSafety?.verdict.action_id, "act-typed-confirm-1");
  assert.equal(deriveOrbState(s), "confirm");

  // Authoritative server safety_resolved clears pendingSafety and records resolution.
  s = reduceComputerUseFrame(
    s,
    {
      type: "safety_resolved",
      action_id: "act-typed-confirm-1",
      decision: "confirmed",
    },
    82_000,
  );
  assert.equal(s.pendingSafety, null);
  assert.equal(s.safetyHistory[0].resolution, "confirmed");
  assert.equal(deriveOrbState(s), "idle");
});

test("safety_resolved preserves first authoritative server resolution against late duplicates", () => {
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    { type: "safety", verdict: reviewVerdict, action: null },
    90_000,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "safety_resolved", action_id: "act-9", decision: "timeout" },
    90_500,
  );
  assert.equal(s.safetyHistory[0].resolution, "timeout");

  // A late duplicate safety_resolved (e.g. late TTY deny) must not overwrite the authoritative timeout.
  s = reduceComputerUseFrame(
    s,
    { type: "safety_resolved", action_id: "act-9", decision: "cancelled" },
    91_000,
  );
  assert.equal(s.safetyHistory[0].resolution, "timeout");
});

test("review_pause clears on host disconnect and expires locally at countdown_s + 2s if safety_resolved is lost", () => {
  let s = createInitialState();
  const t0 = 100_000;
  s = reduceComputerUseFrame(
    s,
    { type: "safety", verdict: reviewVerdict, action: null },
    t0,
  );
  assert.equal(s.pendingSafety?.verdict.action_id, "act-9");

  // Not expired before countdown_s (3s) + 2s grace.
  assert.equal(
    isPendingSafetyLocallyExpired(
      s.pendingSafety,
      s.settings.review_pause_s,
      t0 + 4_999,
    ),
    false,
  );
  // Expired at countdown_s + REVIEW_PAUSE_EXPIRY_GRACE_MS (5s) -> clears pendingSafety cleanly without mutating history.
  assert.equal(
    isPendingSafetyLocallyExpired(
      s.pendingSafety,
      s.settings.review_pause_s,
      t0 + 3_000 + REVIEW_PAUSE_EXPIRY_GRACE_MS,
    ),
    true,
  );
  const expired = dismissPendingSafetyLocally(s, "act-9");
  assert.equal(expired.pendingSafety, null);
  assert.equal(expired.safetyHistory[0].resolution, undefined);

  // Confirm expires at CONFIRM_LOCAL_DISMISS_MS (27s).
  const confirmState = reduceComputerUseFrame(
    createInitialState(),
    {
      type: "safety",
      verdict: {
        ...reviewVerdict,
        tier: "confirm_required",
        action_id: "act-c1",
      },
      action: null,
    },
    t0,
  );
  assert.equal(
    isPendingSafetyLocallyExpired(
      confirmState.pendingSafety,
      confirmState.settings.review_pause_s,
      t0 + CONFIRM_LOCAL_DISMISS_MS - 1,
    ),
    false,
  );
  assert.equal(
    isPendingSafetyLocallyExpired(
      confirmState.pendingSafety,
      confirmState.settings.review_pause_s,
      t0 + CONFIRM_LOCAL_DISMISS_MS,
    ),
    true,
  );

  // Native host connection_state reconnecting or disconnected clears stale pendingSafety.
  const reconnecting = reduceComputerUseFrame(
    s,
    {
      type: "connection_state",
      state: "reconnecting",
      status: "Reconnecting…",
      reconnecting: true,
    },
    t0 + 1_000,
  );
  assert.equal(reconnecting.pendingSafety, null);

  const disconnected = reduceComputerUseFrame(
    s,
    {
      type: "connection_state",
      state: "disconnected",
      reconnecting: false,
    },
    t0 + 1_500,
  );
  assert.equal(disconnected.pendingSafety, null);
  assert.equal(disconnected.hostConnected, false);
});

test("error frame during active session preserves live host mic unless this client owned browserMic", () => {
  const errFrame: WsServerFrame = {
    type: "error",
    message: "transient tool error",
  };
  const audioErrFrame: WsServerFrame = {
    type: "audio_error",
    message: "Microphone permission denied",
  };

  assert.equal(shouldStopBrowserMicForFrame(errFrame), true);
  assert.equal(shouldStopBrowserMicForFrame(audioErrFrame), true);

  // Observer without an owned browser mic: do NOT force host mic off on error/audio_error.
  assert.equal(shouldForceMicOffAfterFrame(errFrame, false), false);
  assert.equal(shouldForceMicOffAfterFrame(audioErrFrame, false), false);
  // Client that owned a browser mic capture: DO force mic off on error/audio_error.
  assert.equal(shouldForceMicOffAfterFrame(errFrame, true), true);
  assert.equal(shouldForceMicOffAfterFrame(audioErrFrame, true), true);
  // Authoritative stop/mute frames still force mic off regardless of browser mic ownership.
  assert.equal(
    shouldForceMicOffAfterFrame({ type: "emergency_stop" }, false),
    true,
  );

  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    {
      type: "state",
      session_active: true,
      host_connected: true,
      host_name: "MacBook Pro",
      mode: "observing",
    },
    110_000,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "mic_state", muted: false },
    110_100,
  );
  s = { ...s, audioLevel: 0.45 };
  assert.equal(s.micActive, true);

  // Mid-session non-fatal error keeps host micActive=true on observers.
  s = reduceComputerUseFrame(s, errFrame, 110_200);
  assert.equal(s.error, "transient tool error");
  assert.equal(s.micActive, true);
  assert.equal(s.audioLevel, 0.45);
});

test("non-native HUD is read-only for safety gates and mic capture, and client awaits authoritative safety_resolved", () => {
  const clientSrc = readFileSync(
    fileURLToPath(new URL("./client.svelte.ts", import.meta.url)),
    "utf8",
  );
  const decideMatch = clientSrc.match(
    /decideSafety\([\s\S]*?\n  \}\n\n  expirePendingConfirm/,
  );
  assert.ok(decideMatch, "expected decideSafety method in client.svelte.ts");
  const decideBody = decideMatch[0];
  assert.match(
    decideBody,
    /if\s*\(!isNativeBridge\(["']hud["']\)\)\s*return;/,
    "decideSafety must only allow host-capable native HUD bridge",
  );
  assert.equal(
    decideBody.includes("sendFrame"),
    false,
    "decideSafety must never send frames over observer /ws",
  );
  assert.equal(
    /type:\s*["']safety_decision["']/.test(clientSrc),
    false,
    "client.svelte.ts must never send forbidden safety_decision frames over observer /ws",
  );
  assert.equal(
    decideBody.includes("reduceComputerUseFrame"),
    false,
    "decideSafety must not optimistically reduce local safety_resolved",
  );
  assert.match(
    clientSrc,
    /expirePendingReviewPause\(actionId:\s*string\)\s*\{\s*this\.state = dismissPendingSafetyLocally\(this\.state, actionId\);\s*\}/,
    "expirePendingReviewPause must clear pendingSafety without posting confirmReject",
  );
  assert.match(
    clientSrc,
    /shouldForceMicOffAfterFrame\(frame,\s*stoppedOwnedMic\)/,
    "sock.onmessage must gate error mic-off on owned browserMic capture",
  );

  // toggleMic must sync against browserMic.isActive() so a second click can always stop capture.
  assert.match(
    clientSrc,
    /toggleMic\(\)\s*\{[\s\S]*?this\.browserMic\.isActive\(\)/,
    "toggleMic must consult browserMic.isActive()",
  );

  const hudSrc = readFileSync(
    fileURLToPath(new URL("./ComputerUseHud.svelte", import.meta.url)),
    "utf8",
  );
  assert.match(
    hudSrc,
    /\{#if native\}[\s\S]*?data-testid="adkcu-confirm-deny"[\s\S]*?data-testid="adkcu-confirm-allow"[\s\S]*?\{:else\}[\s\S]*?data-testid="adkcu-confirm-readonly"[\s\S]*?\{\/if\}/,
    "non-native Confirm card must render host-neutral read-only indicator without clickable Deny/Allow buttons",
  );
  assert.match(
    hudSrc,
    /\{#if native\}[\s\S]*?data-testid="adkcu-rp-cancel"[\s\S]*?data-testid="adkcu-rp-proceed"[\s\S]*?\{:else\}[\s\S]*?data-testid="adkcu-rp-readonly"[\s\S]*?\{\/if\}/,
    "non-native Review Pause card must render host-neutral read-only indicator without clickable Cancel/Proceed buttons",
  );
  assert.match(
    hudSrc,
    /\{#if native\}\s*<button[\s\S]*?data-testid="adkcu-mic-toggle"/,
    "non-native HUD must hide the interactive pill mic button",
  );
  assert.match(
    hudSrc,
    /\{#if native\}\s*<button[\s\S]*?class="composer-icon"[\s\S]*?toggleMic\(\)/,
    "non-native HUD must hide the interactive composer mic button",
  );
  assert.match(
    hudSrc,
    /\{#if native\}\s*<button[\s\S]*?data-testid="adkcu-session-resume-mic"/,
    "non-native HUD must hide the Resume mic button",
  );
  assert.match(
    hudSrc,
    /expirePendingReviewPause\(actionId\)/,
    "HUD must auto-dismiss review_pause locally after countdown_s + 2s if safety_resolved is lost",
  );
  assert.match(
    hudSrc,
    /if \(windowMode\)[\s\S]*?isAssistantRole\(entry\.role\)/,
    "Window Mode must skip response-toast banners that duplicate recent assistant replies",
  );
});

test("streaming user bubble stays intact when an assistant reply finishes mid-speech", () => {
  const t0 = 900_000;
  let s = createInitialState();
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Let's reset the canvas.", final: true },
    t0,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "And I want you to", final: false },
    t0 + 100,
  );
  const streamId = s.transcript[1].id;

  // Previous turn's assistant reply finishes while the user is still speaking.
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "computer_use", text: "Reset the Excalidraw canvas.", final: true },
    t0 + 200,
  );
  assert.equal(s.transcript.length, 3);
  assert.equal(s.transcript[1].role, "computer_use");
  assert.equal(s.transcript[1].text, "Reset the Excalidraw canvas.");
  assert.equal(s.transcript[2].id, streamId);
  assert.equal(s.transcript[2].final, false);

  // Subsequent user partials and final update that single bubble in place (no split, no stuck caret).
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "And I want you to type something", final: false },
    t0 + 300,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "And I want you to type something.", final: true },
    t0 + 400,
  );
  assert.equal(s.transcript.length, 3);
  assert.equal(s.transcript[2].id, streamId);
  assert.equal(s.transcript[2].text, "And I want you to type something.");
  assert.equal(s.transcript[2].final, true);
  assert.equal(s.transcript.filter((e) => !e.final).length, 0);

  // Streaming assistant partial + final behind a trailing streaming user bubble coalesce cleanly.
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "user", text: "Next up", final: false },
    t0 + 500,
  );
  const nextId = s.transcript[3].id;
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "computer_use", text: "Working", final: false },
    t0 + 600,
  );
  s = reduceComputerUseFrame(
    s,
    { type: "transcript", role: "computer_use", text: "Working on it.", final: true },
    t0 + 700,
  );
  assert.equal(s.transcript.length, 5);
  assert.equal(s.transcript[3].role, "computer_use");
  assert.equal(s.transcript[3].text, "Working on it.");
  assert.equal(s.transcript[3].final, true);
  assert.equal(s.transcript[4].id, nextId);
  assert.equal(s.transcript[4].final, false);
});
