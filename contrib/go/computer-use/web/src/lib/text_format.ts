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

// Pure WCAG AA contrast guard and typed safe inline caption tokenizer.
// ZERO HTML string construction — tokens render strictly via Svelte {#each}.

export type RgbTuple = readonly [number, number, number];

export type SafeInlineTokenKind = "text" | "bold" | "code" | "bullet";

export interface SafeInlineToken {
  kind: SafeInlineTokenKind;
  text: string;
}

const DEFAULT_DARK_BACKDROP: RgbTuple = [14, 16, 22];
const LIGHT_FALLBACK_HEX = "#f8fafc";
const DARK_FALLBACK_HEX = "#0f172a";
const LIGHT_FALLBACK_RGB: RgbTuple = [248, 250, 252];
const DARK_FALLBACK_RGB: RgbTuple = [15, 23, 42];

function clampByte(n: number): number {
  if (!Number.isFinite(n)) return 0;
  return Math.max(0, Math.min(255, Math.round(n)));
}

function compositeOverBackdrop(
  r: number,
  g: number,
  b: number,
  alpha: number,
  backdrop: RgbTuple,
): RgbTuple {
  const a = Math.max(0, Math.min(1, alpha));
  if (a >= 0.999) return [clampByte(r), clampByte(g), clampByte(b)];
  return [
    clampByte(r * a + backdrop[0] * (1 - a)),
    clampByte(g * a + backdrop[1] * (1 - a)),
    clampByte(b * a + backdrop[2] * (1 - a)),
  ];
}

/**
 * Parses #RGB, #RGBA, #RRGGBB, #RRGGBBAA, rgb(...), and rgba(...) into an sRGB tuple.
 * Semi-transparent colors are composited against the dark glass backdrop for accurate contrast.
 */
export function parseCssColorToRgb(
  raw: string | null | undefined,
  backdrop: RgbTuple = DEFAULT_DARK_BACKDROP,
): RgbTuple | null {
  if (typeof raw !== "string") return null;
  const s = raw.trim().toLowerCase();
  if (!s) return null;

  if (s.startsWith("#")) {
    const hex = s.slice(1);
    if (/^[0-9a-f]{3}$/.test(hex)) {
      const r = parseInt(hex[0] + hex[0], 16);
      const g = parseInt(hex[1] + hex[1], 16);
      const b = parseInt(hex[2] + hex[2], 16);
      return [r, g, b];
    }
    if (/^[0-9a-f]{4}$/.test(hex)) {
      const r = parseInt(hex[0] + hex[0], 16);
      const g = parseInt(hex[1] + hex[1], 16);
      const b = parseInt(hex[2] + hex[2], 16);
      const a = parseInt(hex[3] + hex[3], 16) / 255;
      return compositeOverBackdrop(r, g, b, a, backdrop);
    }
    if (/^[0-9a-f]{6}$/.test(hex)) {
      const r = parseInt(hex.slice(0, 2), 16);
      const g = parseInt(hex.slice(2, 4), 16);
      const b = parseInt(hex.slice(4, 6), 16);
      return [r, g, b];
    }
    if (/^[0-9a-f]{8}$/.test(hex)) {
      const r = parseInt(hex.slice(0, 2), 16);
      const g = parseInt(hex.slice(2, 4), 16);
      const b = parseInt(hex.slice(4, 6), 16);
      const a = parseInt(hex.slice(6, 8), 16) / 255;
      return compositeOverBackdrop(r, g, b, a, backdrop);
    }
    return null;
  }

  const rgbaMatch = s.match(
    /^rgba?\(\s*([0-9.]+)\s*,\s*([0-9.]+)\s*,\s*([0-9.]+)(?:\s*,\s*([0-9.]+%?))?\s*\)$/,
  );
  if (rgbaMatch) {
    const r = Number(rgbaMatch[1]);
    const g = Number(rgbaMatch[2]);
    const b = Number(rgbaMatch[3]);
    if (!Number.isFinite(r) || !Number.isFinite(g) || !Number.isFinite(b))
      return null;
    let a = 1;
    if (rgbaMatch[4] !== undefined) {
      a = rgbaMatch[4].endsWith("%")
        ? Number(rgbaMatch[4].slice(0, -1)) / 100
        : Number(rgbaMatch[4]);
      if (!Number.isFinite(a)) a = 1;
    }
    return compositeOverBackdrop(r, g, b, a, backdrop);
  }

  return null;
}

function linearizeChannel(channelByte: number): number {
  const c = Math.max(0, Math.min(255, channelByte)) / 255;
  return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
}

/** WCAG 2.1 relative luminance in [0, 1]. */
export function relativeLuminance(rgb: RgbTuple): number {
  return (
    0.2126 * linearizeChannel(rgb[0]) +
    0.7152 * linearizeChannel(rgb[1]) +
    0.0722 * linearizeChannel(rgb[2])
  );
}

/** WCAG 2.1 contrast ratio in [1, 21]. */
export function contrastRatio(a: RgbTuple, b: RgbTuple): number {
  const l1 = relativeLuminance(a);
  const l2 = relativeLuminance(b);
  const lighter = Math.max(l1, l2);
  const darker = Math.min(l1, l2);
  return (lighter + 0.05) / (darker + 0.05);
}

/**
 * Enforces WCAG AA contrast (>= 4.5:1 by default) for custom banner/card/note
 * foreground colors. Returns `preferredFgHex` unchanged when it already meets
 * `minRatio` against `bgHex`; otherwise picks the higher-contrast near-white or
 * near-black foreground.
 */
export function ensureContrastingForeground(
  bgColor: string | null | undefined,
  preferredFgColor: string | null | undefined,
  minRatio = 4.5,
): string {
  const preferred = (preferredFgColor ?? "").trim();
  const bgRgb = parseCssColorToRgb(bgColor);
  if (!bgRgb) {
    return preferred || LIGHT_FALLBACK_HEX;
  }
  const fgRgb = parseCssColorToRgb(preferred, bgRgb);
  if (fgRgb && contrastRatio(bgRgb, fgRgb) >= minRatio) {
    return preferred;
  }
  const lightRatio = contrastRatio(bgRgb, LIGHT_FALLBACK_RGB);
  const darkRatio = contrastRatio(bgRgb, DARK_FALLBACK_RGB);
  return darkRatio >= lightRatio ? DARK_FALLBACK_HEX : LIGHT_FALLBACK_HEX;
}

function pushTextToken(out: SafeInlineToken[], chunk: string) {
  if (!chunk) return;
  const prev = out[out.length - 1];
  if (prev && prev.kind === "text") {
    prev.text += chunk;
  } else {
    out.push({ kind: "text", text: chunk });
  }
}

function tokenizeInlineLine(line: string, out: SafeInlineToken[]) {
  let i = 0;
  const n = line.length;
  while (i < n) {
    // Inline code span: `code` (non-empty, single line).
    if (line[i] === "`") {
      const close = line.indexOf("`", i + 1);
      if (close > i + 1) {
        out.push({ kind: "code", text: line.slice(i + 1, close) });
        i = close + 1;
        continue;
      }
      pushTextToken(out, "`");
      i += 1;
      continue;
    }

    // Inline bold span: **bold** (non-empty).
    if (line[i] === "*" && i + 1 < n && line[i + 1] === "*") {
      const close = line.indexOf("**", i + 2);
      if (close > i + 2) {
        out.push({ kind: "bold", text: line.slice(i + 2, close) });
        i = close + 2;
        continue;
      }
      pushTextToken(out, "**");
      i += 2;
      continue;
    }

    // Consume plain text until the next potential delimiter.
    let next = i + 1;
    while (
      next < n &&
      line[next] !== "`" &&
      !(line[next] === "*" && next + 1 < n && line[next + 1] === "*")
    ) {
      next += 1;
    }
    pushTextToken(out, line.slice(i, next));
    i = next;
  }
}

/**
 * Parses safe inline formatting (`**bold**`, `` `code` ``, and leading `- ` / `• ` bullets)
 * into typed tokens for pure Svelte `{#each}` rendering. Any HTML tags or scripts remain
 * literal `{ kind: 'text' }` tokens and are automatically escaped by Svelte text nodes.
 */
export function parseSafeInlineTokens(
  raw: string | null | undefined,
): SafeInlineToken[] {
  if (typeof raw !== "string" || raw.length === 0) return [];
  const normalized = raw.replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");
  const out: SafeInlineToken[] = [];

  for (let idx = 0; idx < lines.length; idx++) {
    if (idx > 0) {
      pushTextToken(out, "\n");
    }
    const line = lines[idx];
    const bulletMatch = line.match(/^(\s*)(?:[-•])\s+(.*)$/);
    if (bulletMatch) {
      if (bulletMatch[1]) {
        pushTextToken(out, bulletMatch[1]);
      }
      out.push({ kind: "bullet", text: "•" });
      pushTextToken(out, " ");
      tokenizeInlineLine(bulletMatch[2], out);
    } else {
      tokenizeInlineLine(line, out);
    }
  }
  return out;
}
