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
import { createInitialState } from "./state.ts";
import { shouldShowStarterCard, STARTER_SCENARIOS } from "./starters.ts";

test("STARTER_SCENARIOS exposes 4 fresh-install onboarding prompts", () => {
  assert.equal(STARTER_SCENARIOS.length, 4);
  for (const sc of STARTER_SCENARIOS) {
    assert.ok(sc.id.length > 0);
    assert.ok(sc.title.length > 0);
    assert.ok(sc.prompt.length > 10);
  }
});

test("shouldShowStarterCard appears only on ready, idle, fresh standalone HUDs", () => {
  const readyNative = {
    ...createInitialState(),
    phase: "ready" as const,
    hostCapabilities: {
      displayName: "Built-in Display",
      displayCount: 1,
      screenReady: true,
      canAct: true,
      micReady: true,
    },
  };

  assert.equal(shouldShowStarterCard(readyNative, false, true, false, true), true);
  assert.equal(
    shouldShowStarterCard({ ...readyNative, phase: "connecting" }, false, true, false, true),
    false,
  );
  assert.equal(shouldShowStarterCard(readyNative, true, true, false, true), false);
  assert.equal(
    shouldShowStarterCard(
      { ...readyNative, settings: { ...readyNative.settings, starters_dismissed: true } },
      false,
      true,
      false,
      true,
    ),
    false,
  );
  assert.equal(shouldShowStarterCard(readyNative, false, false, false, true), false);
  assert.equal(shouldShowStarterCard(readyNative, false, true, true, true), false);
  // Observer browser HUD on /ws cannot send user_text, so starters must never appear when nativeHud is false.
  assert.equal(
    shouldShowStarterCard({ ...readyNative, hostConnected: true }, false, true, false, false),
    false,
  );
  // Hide when credentials are not configured.
  assert.equal(
    shouldShowStarterCard(
      { ...readyNative, backendInfo: { backend: "unconfigured", configured: false } },
      false,
      true,
      false,
      true,
    ),
    false,
  );

  // Hide once permissions are missing, an error is shown, or user has started a session/transcript.
  assert.equal(
    shouldShowStarterCard(
      { ...readyNative, hostCapabilities: { ...readyNative.hostCapabilities, canAct: false } },
      false,
      true,
      false,
      true,
    ),
    false,
  );
  assert.equal(
    shouldShowStarterCard({ ...readyNative, error: "bad key" }, false, true, false, true),
    false,
  );
  assert.equal(
    shouldShowStarterCard({ ...readyNative, sessionActive: true }, false, true, false, true),
    false,
  );
  assert.equal(
    shouldShowStarterCard(
      { ...readyNative, transcript: [{ id: "1", role: "user", text: "hi", final: true, ts: 1 }] },
      false,
      true,
      false,
      true,
    ),
    false,
  );
});
