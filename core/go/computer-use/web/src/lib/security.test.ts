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
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { JSDOM } from "jsdom";

const dom = new JSDOM("<!doctype html><body></body>", {
  url: "http://127.0.0.1:4848/",
});
const g = globalThis as Record<string, unknown>;
for (const k of [
  "window",
  "document",
  "location",
  "Node",
  "NodeFilter",
  "HTMLElement",
  "Element",
  "DocumentFragment",
]) {
  g[k] = (dom.window as unknown as Record<string, unknown>)[k];
}

const { sanitizeSvg, sanitizeSvgDataUri } = await import("./state.ts");

const srcRoot = fileURLToPath(new URL("..", import.meta.url));
const webRoot = fileURLToPath(new URL("../..", import.meta.url));

function walkSourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const full = join(dir, name);
    const st = statSync(full);
    if (st.isDirectory()) {
      out.push(...walkSourceFiles(full));
    } else if (
      name.endsWith(".svelte") ||
      name.endsWith(".ts") ||
      name.endsWith(".js")
    ) {
      out.push(full);
    }
  }
  return out;
}

test("ZERO raw HTML injection primitives across ALL of web/src/", () => {
  // Build tokens dynamically so this security scanner itself never embeds them.
  const forbidden = ["{" + "@html", "inner" + "HTML"];
  const files = walkSourceFiles(srcRoot);
  assert.ok(
    files.length >= 10,
    `expected ADK Computer Use source files, found ${files.length}`,
  );

  for (const file of files) {
    const src = readFileSync(file, "utf8");
    for (const token of forbidden) {
      assert.equal(
        src.includes(token),
        false,
        `Forbidden HTML sink "${token}" found in ${file}`,
      );
    }
  }
});

test("ZERO internal or non-standalone references across web/src/ and HTML shells", () => {
  // Construct forbidden strings dynamically so this test file does not trigger itself.
  const forbidden = ["corp" + ".goog", "google" + "plex", "google" + "3"];
  const files = [
    ...walkSourceFiles(srcRoot),
    join(webRoot, "index.html"),
    join(webRoot, "computer-use.html"),
    join(webRoot, "vite.config.ts"),
  ];
  for (const file of files) {
    const src = readFileSync(file, "utf8").toLowerCase();
    for (const token of forbidden) {
      assert.equal(
        src.includes(token),
        false,
        `Forbidden non-standalone marker "${token}" found in ${file}`,
      );
    }
  }
});

test("sanitizeSvgDataUri strips script, foreignObject, event handlers, and unsafe URIs", () => {
  const malicious = `
    <svg viewBox="0 0 120 80" onload="alert(1)">
      <script>alert('xss')</script>
      <foreignObject width="100" height="50">
        <body xmlns="http://www.w3.org/1999/xhtml"><img src="x" onerror="alert(2)"/></body>
      </foreignObject>
      <rect x="4" y="4" width="112" height="72" rx="8" fill="#1d6ef5" onclick="alert(3)" />
      <a href="javascript:alert(4)"><text x="16" y="42" fill="#fff">Safe label</text></a>
      <image href="https://evil.example/tracker.png" width="10" height="10" />
    </svg>
  `;
  const clean = sanitizeSvg(malicious);
  assert.ok(clean.startsWith("<svg"), `expected <svg root, got: ${clean}`);
  assert.ok(clean.includes('xmlns="http://www.w3.org/2000/svg"'), clean);
  assert.ok(clean.includes("<rect"), clean);
  assert.ok(clean.includes("Safe label"), clean);
  assert.equal(/<script\b/i.test(clean), false, clean);
  assert.equal(/<foreignObject\b/i.test(clean), false, clean);
  assert.equal(/\bonload\b/i.test(clean), false, clean);
  assert.equal(/\bonclick\b/i.test(clean), false, clean);
  assert.equal(/\bonerror\b/i.test(clean), false, clean);
  assert.equal(/javascript:/i.test(clean), false, clean);
  assert.equal(/evil\.example/i.test(clean), false, clean);

  const uri = sanitizeSvgDataUri(malicious);
  assert.ok(uri.startsWith("data:image/svg+xml;charset=utf-8,"), uri);
  const decoded = decodeURIComponent(
    uri.slice("data:image/svg+xml;charset=utf-8,".length),
  );
  assert.equal(/<script\b/i.test(decoded), false);
  assert.equal(/<foreignObject\b/i.test(decoded), false);
});

test("sanitizeSvgDataUri rejects DTD/ENTITY and non-SVG documents", () => {
  assert.equal(
    sanitizeSvgDataUri('<!DOCTYPE svg [<!ENTITY xxe "bad">]><svg></svg>'),
    "",
  );
  assert.equal(sanitizeSvgDataUri("<div>not an svg</div>"), "");
  assert.equal(sanitizeSvgDataUri(""), "");
});

test("computer-use.html enforces strict CSP and mounts only ComputerUseStandalone", () => {
  const html = readFileSync(join(webRoot, "computer-use.html"), "utf8");
  const expectedCsp =
    "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; connect-src 'self' ws://127.0.0.1:* ws://localhost:*; object-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'";
  assert.ok(
    html.includes(expectedCsp),
    "computer-use.html missing exact strict CSP meta tag",
  );
  assert.ok(
    html.includes("/src/computer-use-main.ts"),
    "computer-use.html must point to /src/computer-use-main.ts",
  );

  const entry = readFileSync(join(webRoot, "src/computer-use-main.ts"), "utf8");
  assert.ok(
    entry.includes("ComputerUseStandalone"),
    "computer-use-main.ts must mount ComputerUseStandalone",
  );
  assert.equal(
    entry.includes("startPlugins"),
    false,
    "computer-use-main.ts must not load plugins",
  );
});

test("Control Center views never render secret pairing codes and enforce numeric 6-digit input", () => {
  const svelteFiles = walkSourceFiles(srcRoot).filter((f) =>
    f.endsWith(".svelte"),
  );
  for (const file of svelteFiles) {
    const src = readFileSync(file, "utf8");
    assert.equal(
      src.includes("req.code"),
      false,
      `${file} must not render secret pairing code req.code`,
    );
    assert.equal(
      src.includes("pair-code-display"),
      false,
      `${file} must not render pair-code-display`,
    );
  }
  const setupSrc = readFileSync(
    join(srcRoot, "views/SetupView.svelte"),
    "utf8",
  );
  assert.ok(
    setupSrc.includes('inputmode="numeric"'),
    "SetupView.svelte must render numeric pairing code input",
  );
  assert.ok(
    setupSrc.includes('maxlength="6"'),
    "SetupView.svelte must cap pairing code input to 6 digits",
  );
});

test("native macOS HUD bridge routing covers start, stop, mic, composerText, review_cancel, review_skip, and confirm", () => {
  const clientSrc = readFileSync(join(srcRoot, "lib/client.svelte.ts"), "utf8");
  for (const required of [
    /isNativeBridge\(["']hud["']\)/,
    /type === ["']status_pulse["']/,
    /action:\s*["']start["']/,
    /action:\s*["']stop["']/,
    /action:\s*next \? ["']mic_on["'] : ["']mic_off["']/,
    /composerText:\s*clean/,
    /review_cancel:\s*actionId/,
    /review_skip:\s*actionId/,
    /confirmApprove:\s*actionId/,
    /confirmReject:\s*actionId/,
    /msg\.pillStretch\s*=\s*stretch/,
  ]) {
    assert.match(
      clientSrc,
      required,
      `client.svelte.ts missing native bridge route: ${required}`,
    );
  }

  const hudSrc = readFileSync(
    join(srcRoot, "lib/ComputerUseHud.svelte"),
    "utf8",
  );
  assert.ok(
    hudSrc.includes("handleReviewCancel"),
    "ComputerUseHud.svelte must handle review_cancel",
  );
  assert.ok(
    hudSrc.includes("handleReviewSkip"),
    "ComputerUseHud.svelte must handle review_skip",
  );
});

test("listening state lives in HUD pill/orb/waveform without screen-edge glow and settles RAF at silence", () => {
  const overlaySrc = readFileSync(
    join(srcRoot, "lib/ComputerUseOverlay.svelte"),
    "utf8",
  );
  for (const forbidden of [
    "peripheral-edge-glow",
    "adkcu-edge-glow",
    "listening-horizon",
    "adkcu-listening-horizon",
    "edgeGlowPulse",
  ]) {
    assert.equal(
      overlaySrc.includes(forbidden),
      false,
      `ComputerUseOverlay.svelte must not contain: ${forbidden}`,
    );
  }
  assert.ok(
    overlaySrc.includes("guide-mode-badge"),
    "ComputerUseOverlay.svelte must keep guide-mode-badge",
  );

  const hudSrc = readFileSync(
    join(srcRoot, "lib/ComputerUseHud.svelte"),
    "utf8",
  );
  for (const required of [
    "isActiveMicListening(s, orbState)",
    "orbDisplayState",
    "class:mic-listening={isActiveListening}",
    "style:--mic-energy={micEnergy.toFixed(3)}",
    'data-testid="adkcu-listen-eq"',
    'data-testid="adkcu-min-listen-eq"',
    'class="listen-live-dot"',
    "class:mic-live={isActiveListening}",
    ".hud-pill.mic-listening",
    ".hud-minimized.mic-listening",
  ]) {
    assert.ok(
      hudSrc.includes(required),
      `ComputerUseHud.svelte missing: ${required}`,
    );
  }
  assert.equal(
    hudSrc.includes(".state-listening:not(.wake-standby)"),
    false,
    "ComputerUseHud.svelte must gate luminous listening styles on .mic-listening, never .state-listening:not(.wake-standby)",
  );

  const orbSrc = readFileSync(
    join(srcRoot, "lib/ComputerUseOrb.svelte"),
    "utf8",
  );
  for (const required of [
    "const hasSignal = $derived(level > NOISE_FLOOR)",
    "if (!activeSignal && untrack(() => energy) < 0.005)",
    "if (level <= NOISE_FLOOR && curEnergy < 0.005)",
    "prefers-reduced-motion: reduce",
    'class="listen-ring-outer"',
    'stroke="#38bdf8"',
    'stroke="#7dd3fc"',
  ]) {
    assert.ok(
      orbSrc.includes(required),
      `ComputerUseOrb.svelte missing: ${required}`,
    );
  }
});
