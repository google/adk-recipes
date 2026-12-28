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

import type { computerUse } from "../lib/client.svelte";

export type TabId = "overview" | "sessions" | "safety" | "settings" | "setup";
export type ThemePreference = "system" | "light" | "dark";
export type ResolvedTheme = "light" | "dark";

export const NAV_GROUPS: {
  id: string;
  label: string;
  items: { id: TabId; label: string }[];
}[] = [
  {
    id: "operate",
    label: "Workspace",
    items: [
      { id: "overview", label: "Stage" },
      { id: "sessions", label: "Sessions" },
    ],
  },
  {
    id: "manage",
    label: "Control",
    items: [
      { id: "safety", label: "Safety" },
      { id: "settings", label: "Settings" },
      { id: "setup", label: "Setup" },
    ],
  },
];

export const FLAT_TABS: TabId[] = NAV_GROUPS.flatMap((g) =>
  g.items.map((it) => it.id),
);

export function parseTabFromHash(hash: string): TabId {
  if (hash === "#/settings" || hash === "#settings") return "settings";
  if (hash === "#/safety" || hash === "#safety") return "safety";
  if (hash === "#/sessions" || hash === "#sessions") return "sessions";
  if (hash === "#/setup" || hash === "#setup") return "setup";
  if (
    hash === "#/stage" ||
    hash === "#stage" ||
    hash === "#/overview" ||
    hash === "#overview"
  )
    return "overview";
  return "overview";
}

export function initialThemePref(): ThemePreference {
  if (typeof window === "undefined") return "system";
  const stored = window.localStorage?.getItem("adk-cu-theme");
  if (stored === "light" || stored === "dark" || stored === "system")
    return stored;
  return "system";
}

export function detectSystemTheme(): ResolvedTheme {
  if (typeof window === "undefined" || !window.matchMedia) return "light";
  return window.matchMedia("(prefers-color-scheme: dark)").matches
    ? "dark"
    : "light";
}

export function applyThemeToDom(resolved: ResolvedTheme): void {
  if (typeof document === "undefined") return;
  document.documentElement.dataset.theme = resolved;
  document.documentElement.classList.toggle("dark", resolved === "dark");
}

export type SavePatchFn = (
  patch: Parameters<typeof computerUse.updateSettings>[0],
  label?: string,
) => Promise<boolean>;

export function formatKeys(raw: string | undefined): string {
  const glyphs: Record<string, string> = {
    ctrl: "⌃",
    control: "⌃",
    alt: "⌥",
    option: "⌥",
    opt: "⌥",
    cmd: "⌘",
    command: "⌘",
    meta: "⌘",
    super: "⌘",
    shift: "⇧",
  };
  return (raw ?? "")
    .split("+")
    .map((p) => p.trim())
    .filter(Boolean)
    .map(
      (p) => glyphs[p.toLowerCase()] ?? (p.length === 1 ? p.toUpperCase() : p),
    )
    .join("");
}

export function copyText(text: string): void {
  if (typeof navigator !== "undefined" && navigator.clipboard) {
    void navigator.clipboard.writeText(text);
  }
}
