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

// ADK Computer Use standalone wire protocol types.
// All UI overlays are typed JSON models; screen coordinates use a normalized
// 0..1000 grid so any display maps them cleanly.

/** User-visible product name. */
export const BRAND_NAME = "ADK Computer Use";

export const DEFAULT_SERVER_URL = "http://127.0.0.1:4848";
export const ADK_CU_API_PATH = "/api";
export const COMPUTER_USE_WS_PATH = "/ws";

export const MAX_CARD_WIDTH = 420;
export const MAX_CARD_HEIGHT = 420;

export type ModelSpeed = "default" | "fastest";
export type ActionSpeed = "deliberate" | "balanced" | "fast";
export type KeepFocus = "automatic" | "always" | "never";
export type PointerTolerance = "sensitive" | "standard" | "controller";
export type VoiceActivationMode = "smart" | "wake_word";

export type AnnotationKind =
  | "circle"
  | "box"
  | "arrow"
  | "pointer"
  | "highlight"
  | "note"
  | "freehand"
  | "callout"
  | "svg"
  | "drag_path"
  | "step"
  | "spotlight"
  | "sticker"
  | "shape"
  | "textfield";

export type TextFieldFontSize = "sm" | "md" | "lg" | "xl";

export type ActionKind =
  | "click"
  | "double_click"
  | "right_click"
  | "move"
  | "drag"
  | "scroll"
  | "type_text"
  | "press_key"
  | "hotkey"
  | "open_app"
  | "open_url"
  | "capture_clip"
  | "wait";

export type SafetyTier = "safe" | "review_pause" | "confirm_required" | "block";
export type SafetyMode = "standard" | "strict" | "minimal";
export type SafetySource =
  | "local_rule"
  | "decisions_api"
  | "tier2_verifier"
  | "fail_closed";
export type ComputerUseMode = "idle" | "observing" | "acting" | "paused";
export type SafetyDecisionValue = "proceed" | "cancel" | "confirm" | "deny";
export type SafetyResolution =
  | "proceed"
  | "cancelled"
  | "confirmed"
  | "denied"
  | "timeout";

export type ComputerUseOrbState =
  | "idle"
  | "listening"
  | "thinking"
  | "acting"
  | "checking"
  | "yielded"
  | "review_pause"
  | "confirm";

export type BackendMode = "auto" | "aistudio" | "vertex";
export type APIKeySource = "file" | "env" | "";

export interface ComputerUseSettings {
  enabled: boolean;
  shortcut: string;
  custom_instructions: string;
  model_speed: ModelSpeed;
  action_speed: ActionSpeed;
  keep_focus: KeepFocus;
  pointer_tolerance?: PointerTolerance;
  safety_probe: boolean;
  dry_run?: boolean;
  safety_mode: SafetyMode;
  review_pause_s: number;
  voice: string;
  voice_output: boolean;
  voice_activation: VoiceActivationMode;
  wake_word: string;
  push_to_talk: boolean;
  background_ax: boolean;
  proactive_watch_act: boolean;
  demo_observe: boolean;
  starters_dismissed?: boolean;
  overlay_fade_s: number;
  text_fg: string;
  text_bg: string;
  backend: BackendMode;
  live_model: string;
  planner_model: string;
  decisions_model: string;
  project: string;
  location: string;
}

export type BackendKind = "aistudio" | "vertex" | "unconfigured";

export interface BackendInfo {
  backend: BackendKind;
  configured: boolean;
  mode?: BackendMode;
  project?: string;
  env_project?: string;
  live_location?: string;
  planner_location?: string;
  has_api_key?: boolean;
  api_key_source?: APIKeySource;
  has_adc?: boolean;
}

export const DEFAULT_SETTINGS: ComputerUseSettings = {
  enabled: true,
  shortcut: "Ctrl+Space",
  custom_instructions: "",
  model_speed: "default",
  action_speed: "fast",
  keep_focus: "automatic",
  pointer_tolerance: "standard",
  safety_probe: false,
  dry_run: false,
  safety_mode: "standard",
  review_pause_s: 3.0,
  voice: "Aoede",
  voice_output: false,
  voice_activation: "smart",
  wake_word: "Hey ADK",
  push_to_talk: false,
  background_ax: false,
  proactive_watch_act: false,
  demo_observe: false,
  starters_dismissed: false,
  overlay_fade_s: 30.0,
  text_fg: "#ffffff",
  text_bg: "rgba(15, 23, 42, 0.88)",
  backend: "auto",
  live_model: "",
  planner_model: "",
  decisions_model: "",
  project: "",
  location: "",
};

// --- Typed Card Blocks (zero model-authored HTML) ---

export interface TextBlock {
  kind: "text";
  text: string;
  emphasis?: "normal" | "muted" | "strong" | "accent";
}

export interface KvItem {
  key: string;
  value: string;
}

export interface KvBlock {
  kind: "kv";
  items: KvItem[];
}

export interface ListBlock {
  kind: "list";
  items: string[];
  ordered?: boolean;
}

export interface TableBlock {
  kind: "table";
  headers: string[];
  rows: string[][];
}

export interface ScoreboardBlock {
  kind: "scoreboard";
  players: string[];
  scores: Record<string, number>;
  round?: number;
  status?: string;
}

export interface ProgressBlock {
  kind: "progress";
  label?: string;
  value: number;
  max?: number;
}

export interface StepItem {
  label: string;
  status?: "pending" | "active" | "done" | "error";
  detail?: string;
}

export interface StepsBlock {
  kind: "steps";
  steps: StepItem[];
}

export interface DiagramSvgBlock {
  kind: "diagram_svg";
  svg: string;
  alt?: string;
  width?: number | null;
  height?: number | null;
}

export type CardBlock =
  | TextBlock
  | KvBlock
  | ListBlock
  | TableBlock
  | ScoreboardBlock
  | ProgressBlock
  | StepsBlock
  | DiagramSvgBlock;

export interface OverlayCard {
  id: string;
  title: string;
  subtitle?: string;
  x: number;
  y: number;
  w: number;
  h: number;
  blocks: CardBlock[];
  bg_color?: string;
  fg_color?: string;
  accent_color?: string;
  pinned?: boolean;
  ttl_s?: number;
  updated_at?: number;
}

export interface CardPatch {
  title?: string | null;
  subtitle?: string | null;
  x?: number | null;
  y?: number | null;
  w?: number | null;
  h?: number | null;
  blocks?: CardBlock[] | null;
  bg_color?: string | null;
  fg_color?: string | null;
  accent_color?: string | null;
  pinned?: boolean | null;
  ttl_s?: number | null;
}

export interface Annotation {
  id: string;
  kind: AnnotationKind;
  x: number;
  y: number;
  w?: number;
  h?: number;
  x2?: number | null;
  y2?: number | null;
  points?: [number, number][];
  svg?: string;
  sticker?: string;
  shape?: string;
  variant?: string;
  title?: string;
  text?: string;
  fill?: string;
  rotation?: number;
  font_size?: TextFieldFontSize | "";
  label?: string;
  color?: string;
  bg_color?: string;
  step_number?: number;
  checked?: boolean;
  ttl_s?: number;
  created_at?: number;
}

export interface OverlayTextBanner {
  text: string;
  fg_color?: string;
  bg_color?: string;
  updated_at?: number;
  ttl_s?: number;
}

export interface GhostCursor {
  x: number;
  y: number;
  visible?: boolean;
  label?: string;
  action_kind?: string;
  updated_at?: number;
}

export interface OverlaySnapshot {
  annotations: Annotation[];
  cards: OverlayCard[];
  banner: OverlayTextBanner | null;
  cursor: GhostCursor | null;
  version: number;
}

export interface ActionCommand {
  id: string;
  frame_id: number;
  deadline_ms: number;
  kind: ActionKind;
  args: Record<string, unknown>;
  speed?: ActionSpeed;
  verify_crop_phash?: string | null;
}

export interface SafetyVerdict {
  tier: SafetyTier;
  reason: string;
  source: SafetySource;
  probabilities: Record<string, number>;
  latency_ms: number;
  action_id: string;
  countdown_s: number;
  summary: string;
  target_crop_b64?: string;
  target_crop_x?: number;
  target_crop_y?: number;
}

export interface PairSession {
  pair_id: string;
  code?: string;
  host_name: string;
  platform: string;
  expires_at: number;
}

export interface PairedHost {
  host_id: string;
  name: string;
  platform: string;
  created_at: number;
  last_seen: number;
  connected?: boolean;
  local?: boolean;
}

export interface MemoryFile {
  path: string;
  content: string;
  used_tokens: number;
  max_tokens: number;
}

export interface AuditItem {
  seq: number;
  ts: number;
  kind: string;
  summary: string;
  detail: Record<string, unknown>;
}

export interface SessionSummary {
  id: string;
  started_at: string;
  duration_s: number;
  prompt: string;
  outcome: string;
  step_count: number;
  safety_blocks: number;
  total_events: number;
}

export interface SessionTimelineEvent {
  timestamp: string;
  t_ms: number;
  kind: string;
  summary: string;
  action_kind?: string;
  safety_tier?: string;
  ok?: boolean;
  detail?: Record<string, unknown>;
}

export interface SessionDetail {
  summary: SessionSummary;
  events: SessionTimelineEvent[];
  scrubbed_markdown: string;
}

export interface ComputerUseStatus {
  enabled: boolean;
  backend?: BackendKind;
  session_active: boolean;
  host_connected: boolean;
  host_name: string;
  host_platform?: string;
  mode: ComputerUseMode;
  pending_pairs?: PairSession[];
  hosts?: PairedHost[];
  node_ready?: boolean;
  node_error?: string;
}

// --- `/ws` server frames ---

export interface WsReadyFrame {
  type: "ready" | "hud_ready";
  settings?: Partial<ComputerUseSettings>;
  backend_info?: BackendInfo;
  session_active?: boolean;
  host_connected?: boolean;
  host_name?: string;
  mode?: ComputerUseMode;
  reconnecting?: boolean;
  overlays?: OverlaySnapshot;
}

export interface WsStateFrame {
  type: "state";
  session_active: boolean;
  host_connected: boolean;
  host_name: string;
  mode: ComputerUseMode;
  soft_yield_active?: boolean;
  reconnecting?: boolean;
  wake_mode?: VoiceActivationMode;
  wake_word?: string;
  wake_awake?: boolean;
}

export interface WsTranscriptFrame {
  type: "transcript";
  role: "user" | "computer_use";
  text: string;
  final: boolean;
}

export interface WsOverlayFrame {
  type: "overlay";
  snapshot?: OverlaySnapshot;
  payload?: OverlayEvent;
  banner?: OverlayTextBanner | null;
}

export interface WsSafetyFrame {
  type: "safety";
  verdict: SafetyVerdict;
  action: ActionCommand | null;
}

export interface WsSafetyResolvedFrame {
  type: "safety_resolved";
  action_id: string;
  decision: SafetyResolution;
}

export interface WsInterruptedFrame {
  type: "interrupted";
}

export interface WsErrorFrame {
  type: "error";
  message: string;
}

export interface WsPingFrame {
  type: "ping";
}

export interface WsPongFrame {
  type: "pong";
}

export interface WsMicStateFrame {
  type: "mic_state";
  muted: boolean;
  starting?: boolean;
}

export interface WsSessionStateFrame {
  type: "session_state";
  active: boolean;
  reconnecting?: boolean;
}

export interface WsFastpathFrame {
  type: "fastpath";
  command?: string;
  action?: string;
  quick_action?: string;
  kind?: string;
  label?: string;
  text?: string;
  ok?: boolean;
  status?: string;
}

export interface WsActionFrame {
  type: "action";
  action?: ActionCommand | string;
  command?: ActionCommand | string;
  kind?: ActionKind | string;
  label?: string;
  summary?: string;
}

export interface WsGhostCursorFrame {
  type: "ghost_cursor";
  x?: number;
  y?: number;
  visible?: boolean;
  label?: string;
  action_kind?: string;
  updated_at?: number;
  cursor?: GhostCursor | null;
}

export interface WsAmbientIgnoredFrame {
  type: "ambient_ignored";
  source?: string;
  reason?: string;
  text?: string;
}

export interface WsSessionTimerFrame {
  type: "session_timer";
  elapsed_s: number;
  idle_s: number;
  muted?: boolean;
  auto_muted?: boolean;
}

export interface WsMemoryProposalFrame {
  type: "memory_proposal";
  id: string;
  fact: string;
}

export interface WsClipSavedFrame {
  type: "clip_saved";
  clip_path: string;
  filename?: string;
  mode?: string;
}

export interface WsCaptureErrorFrame {
  type: "capture_error" | "capture_stopped";
  error?: string;
  message?: string;
  reason?: string;
}

export interface WsInjectionDeniedFrame {
  type: "injection_denied";
  bundle_id?: string;
  app_name?: string;
  message?: string;
}

export interface WsConnectionStateFrame {
  type: "connection_state";
  state?: string;
  status?: string;
  reconnecting?: boolean;
}

export interface WsSettingsFrame extends Partial<ComputerUseSettings> {
  type: "settings";
  settings?: Partial<ComputerUseSettings>;
  backend_info?: BackendInfo;
}

export interface WsAudioErrorFrame {
  type: "audio_error";
  error?: string;
  message?: string;
}

export interface WsEmergencyStopFrame {
  type: "emergency_stop";
  reason?: string;
}

export interface WsPermissionsFrame {
  type: "permissions";
  screen_recording?: string;
  accessibility?: string;
  microphone?: string;
  shortcut_configured?: boolean;
  current_step?: number | string;
}

export interface WsSafetyStateFrame {
  type: "safety_state";
  state: "active" | "yielded" | "stopped" | string;
  secure_input_enabled?: boolean;
  screen_locked?: boolean;
}

export interface WsReactiveFunnelFrame {
  type: "reactive_funnel";
  goal?: string;
  source?: string;
  kind?: string;
  step_index?: number;
  total_steps?: number;
  summary?: string;
  proactive?: boolean;
  arbitrated?: boolean;
  turn_seq?: number;
  frame_id?: number;
}

export interface WsStatusPulseFrame {
  type: "status_pulse";
  step?: number;
  status?: string;
  text?: string;
}

export type WsServerFrame =
  | WsReadyFrame
  | WsSettingsFrame
  | WsStateFrame
  | WsTranscriptFrame
  | WsOverlayFrame
  | WsSafetyFrame
  | WsSafetyResolvedFrame
  | WsInterruptedFrame
  | WsErrorFrame
  | WsAudioErrorFrame
  | WsEmergencyStopFrame
  | WsPingFrame
  | WsPongFrame
  | WsMicStateFrame
  | WsSessionStateFrame
  | WsFastpathFrame
  | WsActionFrame
  | WsGhostCursorFrame
  | WsAmbientIgnoredFrame
  | WsSessionTimerFrame
  | WsMemoryProposalFrame
  | WsClipSavedFrame
  | WsCaptureErrorFrame
  | WsInjectionDeniedFrame
  | WsConnectionStateFrame
  | WsPermissionsFrame
  | WsSafetyStateFrame
  | WsReactiveFunnelFrame
  | WsStatusPulseFrame;

// --- `/ws` client frames ---

export interface WsStartFrame {
  type: "start";
  voice_only?: boolean;
}

export interface WsStopFrame {
  type: "stop";
  reason?: string;
}

export interface WsMessageFrame {
  type: "message";
  text: string;
}

export interface WsDismissOverlayFrame {
  type: "dismiss_overlay";
  ids: string[];
}

export interface WsSafetyDecisionFrame {
  type: "safety_decision";
  action_id: string;
  decision: SafetyDecisionValue;
  physical?: boolean;
}

export interface WsActivityFrame {
  type: "activity";
  phase: "start" | "end" | "audio_end";
}

export type WsClientFrame =
  | WsStartFrame
  | WsStopFrame
  | WsMessageFrame
  | WsDismissOverlayFrame
  | WsSafetyDecisionFrame
  | WsActivityFrame
  | WsPingFrame;

// --- Incremental overlay events (pushed via native bridge or local demo) ---

export type OverlayEvent =
  | { type: "snapshot"; snapshot: OverlaySnapshot }
  | { type: "add_annotation"; annotation: Annotation }
  | { type: "remove_annotation"; id: string }
  | { type: "show_card"; card: OverlayCard }
  | { type: "update_card"; id: string; patch: CardPatch }
  | { type: "remove_card"; id: string }
  | { type: "show_text"; banner: OverlayTextBanner }
  | { type: "clear_text" }
  | { type: "set_cursor"; cursor: GhostCursor }
  | { type: "hide_cursor" }
  | { type: "clear"; ids?: string[]; include_pinned?: boolean };

export function computerUseWsUrl(
  loc: Pick<Location, "protocol" | "host">,
): string {
  const proto = loc.protocol === "https:" ? "wss:" : "ws:";
  return `${proto}//${loc.host}${COMPUTER_USE_WS_PATH}`;
}
