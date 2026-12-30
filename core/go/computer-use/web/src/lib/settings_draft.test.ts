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
import test from "node:test";
import { DEFAULT_SETTINGS, type ComputerUseSettings } from "./protocol.ts";
import {
  buildStagedSettingsPatch,
  countStagedChanges,
  draftFromSettings,
  mergeServerSettingsIntoDraft,
} from "./settings_draft.ts";

test("buildStagedSettingsPatch emits empty patch when draft matches committed settings", () => {
  const draft = draftFromSettings(DEFAULT_SETTINGS);
  assert.deepEqual(buildStagedSettingsPatch(draft, DEFAULT_SETTINGS), {});
  assert.equal(countStagedChanges({}, false, false), 0);
});

test("buildStagedSettingsPatch batches primary, safety, and advanced model override edits into one patch", () => {
  const committed: ComputerUseSettings = { ...DEFAULT_SETTINGS };
  const draft = {
    ...draftFromSettings(committed),
    shortcut: "  Alt+Space ",
    listening_mode: "wake_word" as const,
    wake_word: "  Hey Studio ",
    dry_run: true,
    safety_probe: true,
    review_pause_s: 45,
    action_speed: "deliberate" as const,
    backend: "vertex" as const,
    location: "eu",
    project: " my-gcp-proj ",
    planner_model: " gemini-4-neon ",
  };

  const patch = buildStagedSettingsPatch(draft, committed);
  assert.deepEqual(patch, {
    backend: "vertex",
    location: "eu",
    shortcut: "Alt+Space",
    voice_activation: "wake_word",
    push_to_talk: false,
    wake_word: "Hey Studio",
    dry_run: true,
    safety_probe: true,
    review_pause_s: 30,
    action_speed: "deliberate",
    project: "my-gcp-proj",
    planner_model: "gemini-4-neon",
  });
  // push_to_talk + voice_activation count as 1 logical change (listening_mode), plus memory + api key.
  assert.equal(countStagedChanges(patch, true, true), 13);
});

test("mergeServerSettingsIntoDraft updates untouched fields without clobbering staged user edits", () => {
  const prevServer = draftFromSettings(DEFAULT_SETTINGS);
  const userDraft = {
    ...prevServer,
    project: "user-staged-proj",
    dry_run: true,
  };
  const nextServer = draftFromSettings({
    ...DEFAULT_SETTINGS,
    overlay_fade_s: 60,
    action_speed: "balanced",
  });

  const merged = mergeServerSettingsIntoDraft(userDraft, prevServer, nextServer);
  assert.equal(merged.project, "user-staged-proj");
  assert.equal(merged.dry_run, true);
  assert.equal(merged.overlay_fade_s, 60);
  assert.equal(merged.action_speed, "balanced");
});

test("optimistic PATCH rollback preserves staged edits when lastSyncedServer stays on committed state", () => {
  // Simulates H1: user edits safety_probe & dry_run, PATCH fails after optimistic write and rolls back.
  const committed = { ...DEFAULT_SETTINGS, safety_probe: false, dry_run: false };
  const lastSyncedServer = draftFromSettings(committed);
  const userDraft = {
    ...lastSyncedServer,
    safety_probe: true,
    dry_run: true,
  };

  // Server state rolls back to `committed`; merging against unchanged `lastSyncedServer` keeps staged edits intact.
  const afterRollback = mergeServerSettingsIntoDraft(
    userDraft,
    lastSyncedServer,
    draftFromSettings(committed),
  );
  assert.equal(afterRollback.safety_probe, true);
  assert.equal(afterRollback.dry_run, true);
  assert.deepEqual(buildStagedSettingsPatch(afterRollback, committed), {
    safety_probe: true,
    dry_run: true,
  });
});

test("proactive_watch_act and demo_observe default false and stage cleanly", () => {
  assert.equal(DEFAULT_SETTINGS.proactive_watch_act, false);
  assert.equal(DEFAULT_SETTINGS.demo_observe, false);

  const committed: ComputerUseSettings = { ...DEFAULT_SETTINGS };
  const draft = {
    ...draftFromSettings(committed),
    proactive_watch_act: true,
    demo_observe: true,
  };
  assert.deepEqual(buildStagedSettingsPatch(draft, committed), {
    proactive_watch_act: true,
    demo_observe: true,
  });
});
