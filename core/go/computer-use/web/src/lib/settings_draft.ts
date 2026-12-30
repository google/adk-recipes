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

import type {
  ActionSpeed,
  BackendMode,
  ComputerUseSettings,
  PointerTolerance,
  SafetyMode,
} from "./protocol.ts";

export type ListeningMode = "smart" | "wake_word" | "push_to_talk";

export interface SettingsDraft {
  backend: BackendMode;
  location: string;
  shortcut: string;
  listening_mode: ListeningMode;
  wake_word: string;
  overlay_fade_s: number;
  safety_probe: boolean;
  dry_run: boolean;
  safety_mode: SafetyMode;
  review_pause_s: number;
  action_speed: ActionSpeed;
  pointer_tolerance: PointerTolerance;
  background_ax: boolean;
  proactive_watch_act: boolean;
  demo_observe: boolean;
  project: string;
  live_model: string;
  planner_model: string;
  decisions_model: string;
}

export function deriveListeningMode(cfg: ComputerUseSettings): ListeningMode {
  if (cfg.push_to_talk) return "push_to_talk";
  if (cfg.voice_activation === "wake_word") return "wake_word";
  return "smart";
}

export function normalizeReviewPause(raw: number): number {
  const n = Number(raw);
  if (!Number.isFinite(n)) return 0;
  return Math.max(0, Math.min(30, n));
}

export function draftFromSettings(cfg: ComputerUseSettings): SettingsDraft {
  const backend: BackendMode =
    cfg.backend === "aistudio" || cfg.backend === "vertex" ? cfg.backend : "auto";
  return {
    backend,
    location: (cfg.location ?? "").trim().toLowerCase(),
    shortcut: cfg.shortcut || "Ctrl+Space",
    listening_mode: deriveListeningMode(cfg),
    wake_word: cfg.wake_word || "Hey ADK",
    overlay_fade_s: cfg.overlay_fade_s,
    safety_probe: Boolean(cfg.safety_probe),
    dry_run: Boolean(cfg.dry_run),
    safety_mode: cfg.safety_mode === "minimal" ? "minimal" : "standard",
    review_pause_s: normalizeReviewPause(cfg.review_pause_s),
    action_speed: cfg.action_speed,
    pointer_tolerance: cfg.pointer_tolerance ?? "standard",
    background_ax: Boolean(cfg.background_ax),
    proactive_watch_act: Boolean(cfg.proactive_watch_act),
    demo_observe: Boolean(cfg.demo_observe),
    project: cfg.project ?? "",
    live_model: cfg.live_model ?? "",
    planner_model: cfg.planner_model ?? "",
    decisions_model: cfg.decisions_model ?? "",
  };
}

/**
 * Updates untouched draft fields when new server settings arrive while
 * preserving any field the user has already staged locally.
 */
export function mergeServerSettingsIntoDraft(
  draft: SettingsDraft,
  prevServer: SettingsDraft,
  nextServer: SettingsDraft,
): SettingsDraft {
  return {
    backend: draft.backend === prevServer.backend ? nextServer.backend : draft.backend,
    location: draft.location === prevServer.location ? nextServer.location : draft.location,
    shortcut: draft.shortcut === prevServer.shortcut ? nextServer.shortcut : draft.shortcut,
    listening_mode:
      draft.listening_mode === prevServer.listening_mode
        ? nextServer.listening_mode
        : draft.listening_mode,
    wake_word: draft.wake_word === prevServer.wake_word ? nextServer.wake_word : draft.wake_word,
    overlay_fade_s:
      draft.overlay_fade_s === prevServer.overlay_fade_s
        ? nextServer.overlay_fade_s
        : draft.overlay_fade_s,
    safety_probe:
      draft.safety_probe === prevServer.safety_probe ? nextServer.safety_probe : draft.safety_probe,
    dry_run: draft.dry_run === prevServer.dry_run ? nextServer.dry_run : draft.dry_run,
    safety_mode:
      draft.safety_mode === prevServer.safety_mode ? nextServer.safety_mode : draft.safety_mode,
    review_pause_s:
      draft.review_pause_s === prevServer.review_pause_s
        ? nextServer.review_pause_s
        : draft.review_pause_s,
    action_speed:
      draft.action_speed === prevServer.action_speed ? nextServer.action_speed : draft.action_speed,
    pointer_tolerance:
      draft.pointer_tolerance === prevServer.pointer_tolerance
        ? nextServer.pointer_tolerance
        : draft.pointer_tolerance,
    background_ax:
      draft.background_ax === prevServer.background_ax
        ? nextServer.background_ax
        : draft.background_ax,
    proactive_watch_act:
      draft.proactive_watch_act === prevServer.proactive_watch_act
        ? nextServer.proactive_watch_act
        : draft.proactive_watch_act,
    demo_observe:
      draft.demo_observe === prevServer.demo_observe
        ? nextServer.demo_observe
        : draft.demo_observe,
    project: draft.project === prevServer.project ? nextServer.project : draft.project,
    live_model: draft.live_model === prevServer.live_model ? nextServer.live_model : draft.live_model,
    planner_model:
      draft.planner_model === prevServer.planner_model
        ? nextServer.planner_model
        : draft.planner_model,
    decisions_model:
      draft.decisions_model === prevServer.decisions_model
        ? nextServer.decisions_model
        : draft.decisions_model,
  };
}

export function buildStagedSettingsPatch(
  draft: SettingsDraft,
  committed: ComputerUseSettings,
): Partial<ComputerUseSettings> {
  const patch: Partial<ComputerUseSettings> = {};
  const committedDraft = draftFromSettings(committed);

  if (draft.backend !== committedDraft.backend) {
    patch.backend = draft.backend;
  }

  const cleanLocation = draft.location.trim().toLowerCase();
  if (cleanLocation !== committedDraft.location) {
    patch.location = cleanLocation;
  }

  const cleanShortcut = draft.shortcut.trim() || "Ctrl+Space";
  if (cleanShortcut !== (committed.shortcut || "Ctrl+Space")) {
    patch.shortcut = cleanShortcut;
  }

  if (draft.listening_mode !== committedDraft.listening_mode) {
    if (draft.listening_mode === "push_to_talk") {
      patch.push_to_talk = true;
    } else if (draft.listening_mode === "wake_word") {
      patch.voice_activation = "wake_word";
      patch.push_to_talk = false;
    } else {
      patch.voice_activation = "smart";
      patch.push_to_talk = false;
    }
  }

  const cleanWakeWord = draft.wake_word.trim().slice(0, 40) || "Hey ADK";
  if (cleanWakeWord !== committedDraft.wake_word) {
    patch.wake_word = cleanWakeWord;
  }

  if (draft.overlay_fade_s !== committedDraft.overlay_fade_s) {
    patch.overlay_fade_s = draft.overlay_fade_s;
  }

  if (draft.safety_probe !== committedDraft.safety_probe) {
    patch.safety_probe = draft.safety_probe;
  }

  if (draft.dry_run !== committedDraft.dry_run) {
    patch.dry_run = draft.dry_run;
  }

  if (draft.safety_mode !== committedDraft.safety_mode) {
    patch.safety_mode = draft.safety_mode;
  }

  const clampedPause = normalizeReviewPause(draft.review_pause_s);
  if (clampedPause !== committedDraft.review_pause_s) {
    patch.review_pause_s = clampedPause;
  }

  if (draft.action_speed !== committedDraft.action_speed) {
    patch.action_speed = draft.action_speed;
  }

  if (draft.pointer_tolerance !== committedDraft.pointer_tolerance) {
    patch.pointer_tolerance = draft.pointer_tolerance;
  }

  if (draft.background_ax !== committedDraft.background_ax) {
    patch.background_ax = draft.background_ax;
  }

  if (draft.proactive_watch_act !== committedDraft.proactive_watch_act) {
    patch.proactive_watch_act = draft.proactive_watch_act;
  }

  if (draft.demo_observe !== committedDraft.demo_observe) {
    patch.demo_observe = draft.demo_observe;
  }

  const cleanProject = draft.project.trim();
  if (cleanProject !== committedDraft.project) {
    patch.project = cleanProject;
  }

  const cleanLive = draft.live_model.trim();
  if (cleanLive !== committedDraft.live_model) {
    patch.live_model = cleanLive;
  }

  const cleanPlanner = draft.planner_model.trim();
  if (cleanPlanner !== committedDraft.planner_model) {
    patch.planner_model = cleanPlanner;
  }

  const cleanDecisions = draft.decisions_model.trim();
  if (cleanDecisions !== committedDraft.decisions_model) {
    patch.decisions_model = cleanDecisions;
  }

  return patch;
}

export function countStagedChanges(
  patch: Partial<ComputerUseSettings>,
  memoryDirty: boolean,
  externalApiKeyDirty: boolean,
): number {
  const keys = Object.keys(patch);
  let count = keys.length;
  // Switching listening mode may touch both push_to_talk and voice_activation; count as 1 logical change.
  if ("push_to_talk" in patch && "voice_activation" in patch) {
    count -= 1;
  }
  if (memoryDirty) count += 1;
  if (externalApiKeyDirty) count += 1;
  return count;
}
