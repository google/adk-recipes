// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import fs from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { buildAttentionItems } from "./features/investigations/needs-attention";

const APP_ROOT = path.resolve(process.cwd(), "src", "app");

function walkTsFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === "__tests__" || entry.name === "__fixtures__") continue;
      out.push(...walkTsFiles(full));
    } else if (
      entry.name.endsWith(".ts") &&
      !entry.name.endsWith(".spec.ts") &&
      !entry.name.endsWith(".test.ts")
    ) {
      out.push(full);
    }
  }
  return out;
}

describe("UI copy-hygiene & surface contract guards", () => {
  const prodFiles = walkTsFiles(APP_ROOT);

  it("[no hover underlines] table row links rely on neutral container hover rather than hover underlines", () => {
    const tableFiles = [
      "shared/insights-table.component.ts",
      "features/insights/insights-list.component.ts",
      "features/investigations/investigation-insights-section.component.ts",
      "shared/investigation-rows-table.component.ts",
    ];
    for (const rel of tableFiles) {
      const src = fs.readFileSync(path.join(APP_ROOT, rel), "utf8");
      expect(src, `${rel} hover underline`).not.toMatch(
        /\.(?:row-link|resolved-link|live-link):hover[^{]*\{[^}]*text-decoration-line:\s*underline/s,
      );
    }
  });

  it("[empty attention hidden] needs-attention list is empty when no investigation needs attention", () => {
    const items = buildAttentionItems(
      [],
      [],
      Date.parse("2026-12-08T12:00:00Z"),
    );
    expect(items).toEqual([]);
  });

  it("[one word per thing] no production file holds a word that the vocabulary of DESIGN.md replaces", () => {
    // Each phrase has one name in the vocabulary: the kinds Manual and
    // Custom, occurrence, Installation settings, insight, finding, Original
    // label, AQuA, Picked for, Search, Share failed, Remove selector, Message
    // content bucket, About AQuA, the goal, Evaluation focus, Recurring
    // occurrences and Verdicts.
    const replaced = [
      "User-initiated",
      "user-initiated",
      "sighting",
      "Stop generating",
      "Deployment settings",
      "failure pattern",
      "Failed checks",
      "Triage signature",
      "backend agent",
      "Picked because",
      "Command palette",
      "Fail rate",
      "Clear selector",
      "Payload bucket",
      "Welcome and guide",
      "developer goal",
      "quality insights",
      "Review focus",
      "Stopped early",
      "Checks evaluated",
    ];
    const offenders: string[] = [];
    for (const file of prodFiles) {
      const rel = path.relative(APP_ROOT, file);
      // The generated types repeat the descriptions of the API.
      if (rel === path.join("api", "schema.d.ts")) continue;
      const src = fs.readFileSync(file, "utf8");
      for (const phrase of replaced) {
        if (src.includes(phrase)) offenders.push(`${rel}: ${phrase}`);
      }
    }
    expect(offenders).toEqual([]);
  });

  it("[no mat-table tbody selector] mat-table component stylesheets never scope rules through tbody", () => {
    const offenders: string[] = [];
    for (const file of prodFiles) {
      const src = fs.readFileSync(file, "utf8");
      if (!src.includes("mat-table")) continue;
      const stylesMatch = src.match(/styles:\s*`([\s\S]*?)`/);
      if (stylesMatch && /\btbody\b/.test(stylesMatch[1] ?? "")) {
        offenders.push(path.relative(APP_ROOT, file));
      }
    }
    expect(offenders).toEqual([]);
  });

  it("[no in-page shadows] ambient elevation shadows are reserved strictly for floating overlays", () => {
    // Only floating overlays (skip-link, modal drawer, hover datatip, chart
    // popover, floating find bar, scroll-to-bottom button) may use level1/level2.
    const allowedOverlays = new Set([
      "shell/app-shell.component.ts",
      "design/datatip.directive.ts",
      "design/deploy-lane.component.ts",
      "features/chat/chat-find-bar.component.ts",
      "features/chat/chat.page.ts",
    ]);
    const offenders: string[] = [];
    for (const file of prodFiles) {
      const rel = path.relative(APP_ROOT, file);
      if (allowedOverlays.has(rel)) continue;
      const src = fs.readFileSync(file, "utf8");
      if (/box-shadow:\s*var\(--mat-sys-level[1-5]\)/.test(src)) {
        offenders.push(rel);
      }
    }
    expect(offenders).toEqual([]);
  });
});
