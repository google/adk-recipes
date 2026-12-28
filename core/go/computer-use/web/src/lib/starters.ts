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

import type { ComputerUseState } from "./state.ts";

export interface StarterScenario {
  id: string;
  title: string;
  subtitle: string;
  prompt: string;
}

export const STARTERS_DISMISSED_STORAGE_KEY = "adk-cu-starters-dismissed-v1";

export const STARTER_SCENARIOS: ReadonlyArray<StarterScenario> = [
  {
    id: "star-adk",
    title: "Star the ADK repo",
    subtitle: "Open github.com/google/adk-go and star it",
    prompt: "Open github.com/google/adk-go in my browser and star the repository",
  },
  {
    id: "tile-ram",
    title: "Tile apps by RAM",
    subtitle: "Find top memory apps and arrange their windows",
    prompt: "Check which open applications use the most RAM and tile their windows on screen",
  },
  {
    id: "guess-job",
    title: "Guess my job",
    subtitle: "Look at my open workspace and take a guess",
    prompt: "Review my open windows and recent activity on screen and guess what my job is",
  },
  {
    id: "mini-game",
    title: "3-min browser game",
    subtitle: "Open 2048 and score as high as possible",
    prompt: "Open a 2048 game in my browser and score as high as possible for up to 3 minutes",
  },
];

export function loadStartersDismissed(): boolean {
  if (typeof window === "undefined") return true;
  try {
    return window.localStorage?.getItem(STARTERS_DISMISSED_STORAGE_KEY) === "1";
  } catch {
    return false;
  }
}

export function saveStartersDismissed(): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage?.setItem(STARTERS_DISMISSED_STORAGE_KEY, "1");
  } catch {
    // ignore storage errors
  }
}

export function shouldShowStarterCard(
  state: ComputerUseState,
  dismissed: boolean,
  standalone: boolean,
  embedded: boolean,
  nativeHud: boolean,
): boolean {
  if (!standalone || embedded || dismissed || state.settings.starters_dismissed) return false;
  // Wait for server `ready`/`hud_ready` hydration so returning users never see a flash before `starters_dismissed` arrives.
  if (state.phase !== "ready") return false;
  // Require a connected desktop/host (or native macOS HUD with screen/action capabilities ready).
  const readyForDemo = nativeHud
    ? Boolean(state.hostCapabilities?.screenReady && state.hostCapabilities?.canAct)
    : state.hostConnected;
  if (!readyForDemo) return false;
  if (state.sessionActive || state.micActive || state.micStarting || state.reconnecting) {
    return false;
  }
  if (state.transcript.length > 0 || state.thinking || state.optimisticPendingAt !== null) {
    return false;
  }
  if (state.pendingSafety || state.error) return false;
  if (state.hostNotices.some((n) => n.severity === "error" || n.kind === "permissions")) {
    return false;
  }
  return true;
}
