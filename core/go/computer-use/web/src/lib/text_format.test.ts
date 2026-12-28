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
import {
  contrastRatio,
  ensureContrastingForeground,
  parseCssColorToRgb,
  parseSafeInlineTokens,
} from "./text_format.ts";

test("ensureContrastingForeground enforces WCAG AA >= 4.5:1 on low-contrast custom pairs", () => {
  // White on bright yellow fails WCAG AA (~1.07:1) -> flips to dark ink (#0f172a).
  const fixedYellow = ensureContrastingForeground("#fde047", "#ffffff");
  assert.equal(fixedYellow, "#0f172a");
  const yellowBg = parseCssColorToRgb("#fde047");
  const yellowFg = parseCssColorToRgb(fixedYellow);
  assert.ok(yellowBg && yellowFg);
  assert.ok(contrastRatio(yellowBg, yellowFg) >= 4.5);

  // Dark gray on deep navy fails WCAG AA -> flips to light ink (#f8fafc).
  const fixedNavy = ensureContrastingForeground("#0b1220", "#1e293b");
  assert.equal(fixedNavy, "#f8fafc");
  const navyBg = parseCssColorToRgb("#0b1220");
  const navyFg = parseCssColorToRgb(fixedNavy);
  assert.ok(navyBg && navyFg);
  assert.ok(contrastRatio(navyBg, navyFg) >= 4.5);

  // Black on deep navy fails WCAG AA -> flips to light ink.
  assert.equal(ensureContrastingForeground("#0f172a", "#000000"), "#f8fafc");

  // Already high-contrast custom colors are preserved verbatim.
  assert.equal(ensureContrastingForeground("#0f172a", "#93c5fd"), "#93c5fd");
  assert.equal(ensureContrastingForeground("#ffffff", "#1e3a8a"), "#1e3a8a");

  // Semi-transparent rgba dark glass composites accurately and keeps crisp white.
  assert.equal(
    ensureContrastingForeground("rgba(13, 15, 21, 0.97)", "#f2f4f8"),
    "#f2f4f8",
  );
  assert.equal(
    ensureContrastingForeground("rgba(255, 255, 255, 0.95)", "#f2f4f8"),
    "#0f172a",
  );

  // Unparseable background falls back safely without throwing.
  assert.equal(
    ensureContrastingForeground("var(--custom)", "#abcdef"),
    "#abcdef",
  );
  assert.equal(ensureContrastingForeground("", ""), "#f8fafc");
});

test("parseSafeInlineTokens parses bold, code, and bullets safely", () => {
  const tokens = parseSafeInlineTokens("Run **Save** via `Cmd+S` now.");
  assert.deepEqual(tokens, [
    { kind: "text", text: "Run " },
    { kind: "bold", text: "Save" },
    { kind: "text", text: " via " },
    { kind: "code", text: "Cmd+S" },
    { kind: "text", text: " now." },
  ]);

  const bulleted = parseSafeInlineTokens(
    "Steps:\n- Open **Settings**\n• Run `npm test`",
  );
  assert.deepEqual(bulleted, [
    { kind: "text", text: "Steps:\n" },
    { kind: "bullet", text: "•" },
    { kind: "text", text: " Open " },
    { kind: "bold", text: "Settings" },
    { kind: "text", text: "\n" },
    { kind: "bullet", text: "•" },
    { kind: "text", text: " Run " },
    { kind: "code", text: "npm test" },
  ]);
});

test("parseSafeInlineTokens keeps XSS payloads and unmatched markers as literal text", () => {
  const xss = '<script>alert("xss")</script> and <img src=x onerror=alert(1)>';
  const tokens = parseSafeInlineTokens(xss);
  assert.deepEqual(tokens, [{ kind: "text", text: xss }]);

  const unmatched = parseSafeInlineTokens(
    "Check **unclosed bold and `unclosed code",
  );
  assert.deepEqual(unmatched, [
    { kind: "text", text: "Check **unclosed bold and `unclosed code" },
  ]);

  assert.deepEqual(parseSafeInlineTokens(""), []);
});
