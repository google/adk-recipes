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
import * as sass from "sass";
import { describe, expect, it } from "vitest";

const WEB_ROOT = path.resolve(process.cwd());
const THEME_ENTRY = path.join(WEB_ROOT, "src", "styles", "_theme.scss");
const ROOT_STYLES = path.join(WEB_ROOT, "src", "styles.scss");
const INDEX_HTML = path.join(WEB_ROOT, "src", "index.html");
const AGENT_CONTEXT = path.join(
  WEB_ROOT,
  "src",
  "app",
  "data",
  "agent-context.ts",
);

interface Rgba {
  r: number;
  g: number;
  b: number;
  a: number;
}

function compileThemeCss(): string {
  const result = sass.compile(THEME_ENTRY, {
    loadPaths: [path.join(WEB_ROOT, "node_modules")],
  });
  return result.css;
}

function extractCustomProperties(css: string): Map<string, string> {
  const props = new Map<string, string>();
  const re = /(--[a-z0-9-]+)\s*:\s*([^;{}]+);/gi;
  let match = re.exec(css);
  while (match !== null) {
    const name = match[1];
    const value = match[2];
    if (name && value) {
      props.set(name.trim(), value.trim().replace(/\s+/g, " "));
    }
    match = re.exec(css);
  }
  return props;
}

function splitTopLevelComma(input: string): [string, string] {
  let depth = 0;
  for (let i = 0; i < input.length; i += 1) {
    const ch = input[i];
    if (ch === "(") depth += 1;
    else if (ch === ")") depth -= 1;
    else if (ch === "," && depth === 0) {
      return [input.slice(0, i).trim(), input.slice(i + 1).trim()];
    }
  }
  throw new Error(`Expected two arguments in light-dark(${input})`);
}

function resolveToken(
  props: Map<string, string>,
  name: string,
  mode: "light" | "dark",
  seen = new Set<string>(),
): string {
  if (seen.has(name)) {
    throw new Error(`Cycle resolving token ${name}`);
  }
  const raw = props.get(name);
  if (raw === undefined) {
    throw new Error(`Missing token ${name}`);
  }
  seen.add(name);
  return resolveExpr(props, raw, mode, seen);
}

function resolveExpr(
  props: Map<string, string>,
  expr: string,
  mode: "light" | "dark",
  seen: Set<string>,
): string {
  let out = expr.trim();

  // Resolve nested var(--token) references.
  let guard = 0;
  while (out.includes("var(") && guard < 12) {
    out = out.replace(/var\(\s*(--[a-z0-9-]+)\s*\)/gi, (_, ref: string) =>
      resolveToken(props, ref, mode, new Set(seen)),
    );
    guard += 1;
  }

  // Resolve light-dark(a, b) occurrences.
  while (out.includes("light-dark(")) {
    const start = out.indexOf("light-dark(");
    let depth = 0;
    let end = -1;
    for (let i = start + "light-dark(".length; i < out.length; i += 1) {
      if (out[i] === "(") depth += 1;
      else if (out[i] === ")") {
        if (depth === 0) {
          end = i;
          break;
        }
        depth -= 1;
      }
    }
    if (end === -1) {
      throw new Error(`Unclosed light-dark() in ${out}`);
    }
    const inner = out.slice(start + "light-dark(".length, end);
    const [lightVal, darkVal] = splitTopLevelComma(inner);
    const picked = mode === "light" ? lightVal : darkVal;
    out = `${out.slice(0, start)}${picked}${out.slice(end + 1)}`;
  }

  return out.trim();
}

function parseColor(value: string): Rgba {
  const v = value.trim().toLowerCase();
  if (v.startsWith("#")) {
    const hex = v.slice(1);
    if (hex.length === 3) {
      const [h0 = "0", h1 = "0", h2 = "0"] = hex;
      return {
        r: Number.parseInt(h0 + h0, 16),
        g: Number.parseInt(h1 + h1, 16),
        b: Number.parseInt(h2 + h2, 16),
        a: 1,
      };
    }
    if (hex.length === 6) {
      return {
        r: Number.parseInt(hex.slice(0, 2), 16),
        g: Number.parseInt(hex.slice(2, 4), 16),
        b: Number.parseInt(hex.slice(4, 6), 16),
        a: 1,
      };
    }
  }
  const rgbaMatch =
    /^rgba?\(\s*([\d.]+)\s*,\s*([\d.]+)\s*,\s*([\d.]+)(?:\s*,\s*([\d.]+))?\s*\)$/.exec(
      v,
    );
  if (rgbaMatch) {
    return {
      r: Number(rgbaMatch[1]),
      g: Number(rgbaMatch[2]),
      b: Number(rgbaMatch[3]),
      a: rgbaMatch[4] === undefined ? 1 : Number(rgbaMatch[4]),
    };
  }
  throw new Error(`Unable to parse color: ${value}`);
}

function compositeOver(fg: Rgba, bg: Rgba): Rgba {
  const a = fg.a;
  return {
    r: fg.r * a + bg.r * (1 - a),
    g: fg.g * a + bg.g * (1 - a),
    b: fg.b * a + bg.b * (1 - a),
    a: 1,
  };
}

function luminance(c: Rgba): number {
  const [r = 0, g = 0, b = 0] = [c.r, c.g, c.b].map((n) => {
    const s = n / 255;
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrastRatio(fgRaw: string, bgRaw: string): number {
  const bg = parseColor(bgRaw);
  const fg = compositeOver(parseColor(fgRaw), bg);
  const l1 = luminance(fg);
  const l2 = luminance(bg);
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

describe("Material 3 design theme contract", () => {
  const css = compileThemeCss();
  const props = extractCustomProperties(css);

  it("emits every light and dark color token verbatim", () => {
    const expected: Array<[string, string, string]> = [
      ["--mat-sys-surface", "#fcfbfa", "#111111"],
      ["--mat-sys-surface-bright", "#ffffff", "#222222"],
      ["--mat-sys-surface-dim", "#f1f0ef", "#2a2a2a"],
      ["--mat-sys-on-surface", "#121212", "#eaeaea"],
      [
        "--mat-sys-on-surface-variant",
        "rgba(18, 18, 18, 0.6)",
        "rgba(234, 234, 234, 0.6)",
      ],
      [
        "--mat-sys-outline-variant",
        "rgba(18, 18, 18, 0.08)",
        "rgba(234, 234, 234, 0.12)",
      ],
      [
        "--mat-sys-outline",
        "rgba(18, 18, 18, 0.08)",
        "rgba(234, 234, 234, 0.12)",
      ],
      ["--mat-sys-primary", "#3186ff", "#3186ff"],
      ["--mat-sys-on-primary", "#ffffff", "#ffffff"],
      ["--mat-sys-primary-container", "#dcf1ff", "#192967"],
      ["--mat-sys-on-primary-container", "#121212", "#eaeaea"],
      ["--mat-sys-secondary", "#9dd2ff", "#1f3b9b"],
      ["--mat-sys-on-secondary", "#121212", "#eaeaea"],
      ["--mat-sys-error", "#de2d29", "#ff4c45"],
      ["--mat-sys-on-error", "#ffffff", "#ffffff"],
      ["--mat-sys-error-container", "#ffdeec", "#3c0202"],
      ["--mat-sys-on-error-container", "#de2d29", "#ff4c45"],
      ["--app-positive", "#008052", "#0ebc5f"],
      ["--app-warning", "#b06000", "#e8a33d"],
      ["--app-status-error-text", "#b3251e", "#ffdadc"],
      ["--app-status-warning-text", "#8e4e06", "#fff2b4"],
      ["--app-status-positive-text", "#166534", "#beefbb"],
      ["--app-status-info-text", "#1157ce", "#d0e4ff"],
      ["--app-badge-red", "#ffdadc", "#8a1a16"],
      ["--app-badge-yellow", "#fff2b4", "#6c3a01"],
      ["--app-badge-green", "#f0fdf4", "#00522c"],
      ["--app-badge-blue", "#d0e4ff", "#04409f"],
      ["--app-badge-grey", "#f3f3f3", "#474747"],
      ["--app-badge-on-grey", "#474747", "#e3e3e3"],
      ["--app-dataviz-1", "#000000", "#e0e0e0"],
      ["--app-dataviz-2", "#6a64fd", "#6a64fd"],
      ["--app-dataviz-3-hover", "#9dd2ff", "#336ef3"],
      ["--app-diff-added-bg", "#daf9d4", "#002220"],
      ["--app-diff-removed-bg", "#ffdeec", "#3c0202"],
      ["--app-code-bg", "#141414", "#171717"],
      ["--app-code-fg", "#ffffff", "#ffffff"],
      ["--app-code-grey", "#808080", "#808080"],
      ["--app-code-blue", "#3186ff", "#3186ff"],
      ["--app-code-purple", "#7372fe", "#7372fe"],
      ["--app-code-green", "#2a9c00", "#7ed71e"],
      ["--app-code-red", "#ff5e16", "#ff5e16"],
      ["--app-code-yellow", "#ffbe00", "#ffbe00"],
      ["--app-code-turquoise", "#00bba4", "#00bba4"],
      ["--app-code-pink", "#fb71f4", "#fb71f4"],
      ["--app-accent-fixed", "#3186ff", "#3186ff"],
      ["--app-dataviz-3", "#3186ff", "#3186ff"],
    ];

    for (const [token, lightHex, darkHex] of expected) {
      expect(
        resolveToken(props, token, "light").toLowerCase(),
        `${token} light`,
      ).toBe(lightHex);
      expect(
        resolveToken(props, token, "dark").toLowerCase(),
        `${token} dark`,
      ).toBe(darkHex);
    }
  });

  it("emits typography, shape, elevation, spacing, state, and motion tokens", () => {
    expect(resolveToken(props, "--mat-sys-display-medium-size", "light")).toBe(
      "2.25rem",
    );
    expect(resolveToken(props, "--mat-sys-display-small-size", "light")).toBe(
      "2rem",
    );
    expect(resolveToken(props, "--mat-sys-headline-small-size", "light")).toBe(
      "1.25rem",
    );
    expect(resolveToken(props, "--mat-sys-body-large-size", "light")).toBe(
      "1.0625rem",
    );
    expect(resolveToken(props, "--mat-sys-body-medium-size", "light")).toBe(
      "0.9375rem",
    );
    expect(resolveToken(props, "--mat-sys-body-small-size", "light")).toBe(
      "0.8125rem",
    );
    expect(resolveToken(props, "--app-link", "light")).toBe("currentColor");

    expect(resolveToken(props, "--mat-sys-corner-extra-small", "light")).toBe(
      "4px",
    );
    expect(resolveToken(props, "--mat-sys-corner-small", "light")).toBe("8px");
    expect(resolveToken(props, "--mat-sys-corner-medium", "light")).toBe(
      "12px",
    );
    expect(resolveToken(props, "--mat-sys-corner-large", "light")).toBe("16px");
    expect(resolveToken(props, "--app-radius-large-max", "light")).toBe("24px");
    expect(resolveToken(props, "--mat-sys-corner-extra-large", "light")).toBe(
      "28px",
    );
    expect(
      resolveToken(props, "--app-radius-extra-large-increased", "light"),
    ).toBe("32px");
    expect(resolveToken(props, "--app-radius-extra-large-max", "light")).toBe(
      "40px",
    );
    expect(resolveToken(props, "--mat-sys-corner-full", "light")).toBe(
      "9999px",
    );

    expect(resolveToken(props, "--mat-sys-level1", "light")).toBe(
      "0 0 20px 0 rgba(0, 0, 0, 0.04)",
    );
    expect(resolveToken(props, "--mat-sys-level1", "dark")).toBe(
      "0 0 20px 0 rgba(0, 0, 0, 0.28)",
    );
    expect(resolveToken(props, "--mat-sys-level2", "light")).toBe(
      "0 0 20px 0 rgba(0, 0, 0, 0.11)",
    );
    expect(resolveToken(props, "--mat-sys-level2", "dark")).toBe(
      "0 0 20px 0 rgba(0, 0, 0, 0.4)",
    );

    // Generated icon scale, state opacity, and motion tokens.
    expect(resolveToken(props, "--app-icon-xxl-size", "light")).toBe("2rem");
    expect(resolveToken(props, "--app-icon-xl-size", "light")).toBe("1.75rem");
    expect(resolveToken(props, "--app-icon-l-size", "light")).toBe("1.5rem");
    expect(resolveToken(props, "--app-icon-m-size", "light")).toBe("1.25rem");
    expect(resolveToken(props, "--app-icon-s-size", "light")).toBe("1rem");
    expect(resolveToken(props, "--app-opacity-disabled-label", "light")).toBe(
      "0.38",
    );
    expect(resolveToken(props, "--app-duration-fast", "light")).toBe("150ms");
    expect(resolveToken(props, "--app-duration-standard", "light")).toBe(
      "300ms",
    );
    expect(resolveToken(props, "--app-duration-extra-long-1500", "light")).toBe(
      "1500ms",
    );
    expect(resolveToken(props, "--app-motion-duration-fast", "light")).toBe(
      "200ms",
    );
    expect(resolveToken(props, "--app-motion-duration-medium", "light")).toBe(
      "400ms",
    );
    expect(resolveToken(props, "--app-motion-duration-slow", "light")).toBe(
      "600ms",
    );
    expect(resolveToken(props, "--app-motion-duration-slower", "light")).toBe(
      "900ms",
    );
    expect(resolveToken(props, "--app-easing-standard", "light")).toBe(
      "cubic-bezier(0.2, 0, 0, 1)",
    );
    expect(
      resolveToken(props, "--app-motion-easing-emphasized-decelerate", "light"),
    ).toBe("cubic-bezier(0.05, 0.7, 0.1, 1)");
    expect(resolveToken(props, "--app-motion-easing-exit", "light")).toBe(
      "cubic-bezier(0.3, 0, 1, 1)",
    );
    expect(resolveToken(props, "--app-easing-linear", "light")).toBe(
      "cubic-bezier(0, 0, 1, 1)",
    );
    expect(resolveToken(props, "--app-motion-duration-control", "light")).toBe(
      "350ms",
    );
    expect(resolveToken(props, "--app-motion-stagger", "light")).toBe("50ms");
  });

  it("times Material overlays with the motion tokens and keeps Material's own keyframes running", () => {
    // Material ends a show or hide on the `animationend` of its own keyframes,
    // so each overlay rule must still list them.
    const flat = css.replace(/\s+/g, " ");
    expect(flat).toContain(
      "_mat-menu-enter var(--app-motion-duration-medium) var(--app-motion-easing-standard), aqua-overlay-enter",
    );
    expect(flat).toContain(
      "_mat-menu-exit var(--app-motion-duration-fast) var(--app-motion-easing-exit) forwards, aqua-overlay-exit",
    );
    expect(flat).toContain(
      "_mat-select-exit var(--app-motion-duration-fast) var(--app-motion-easing-exit) forwards, aqua-overlay-exit",
    );
    expect(flat).toContain(
      "_mat-snack-bar-enter var(--app-motion-duration-medium) var(--app-motion-easing-standard) forwards, aqua-toast-enter",
    );
    expect(flat).toContain("@keyframes aqua-overlay-enter");
    expect(flat).toContain("@keyframes aqua-overlay-exit");
    // The tooltip element keeps Material's keyframes on a one-step curve.
    expect(flat).toMatch(
      /\.mat-mdc-tooltip\.mat-mdc-tooltip-show:where\(:not\(\._mat-animation-noopable\)\) \{ animation-duration: var\(--app-motion-duration-medium\); animation-timing-function: steps\(1, jump-start\)/,
    );
  });

  it("satisfies WCAG 2.2 AA contrast on every required foreground/background pair, hovered rows, diff blocks, badges, and code palette", () => {
    const textPairs: Array<[string, string, number]> = [
      ["--mat-sys-on-surface", "--mat-sys-surface", 4.5],
      ["--mat-sys-on-surface", "--mat-sys-surface-bright", 4.5],
      ["--mat-sys-on-surface", "--mat-sys-surface-dim", 4.5],
      ["--mat-sys-on-surface-variant", "--mat-sys-surface", 4.5],
      ["--mat-sys-on-surface-variant", "--mat-sys-surface-bright", 4.5],
      ["--mat-sys-on-surface-variant", "--mat-sys-surface-dim", 4.5],
      ["--mat-sys-on-secondary", "--mat-sys-secondary", 4.5],
      ["--mat-sys-on-primary-container", "--mat-sys-primary-container", 4.5],
      ["--mat-sys-inverse-primary", "--mat-sys-inverse-surface", 4.5],
      ["--mat-sys-error", "--mat-sys-surface-bright", 4.5],
      ["--app-badge-on-red", "--app-badge-red", 4.5],
      ["--app-badge-on-yellow", "--app-badge-yellow", 4.5],
      ["--app-badge-on-green", "--app-badge-green", 4.5],
      ["--app-badge-on-blue", "--app-badge-blue", 4.5],
      ["--app-badge-on-grey", "--app-badge-grey", 4.5],
      ["--app-badge-on-purple", "--app-badge-purple", 4.5],
      ["--app-badge-on-cyan", "--app-badge-cyan", 4.5],
      ["--app-positive", "--mat-sys-surface-bright", 4.5],
      ["--app-warning", "--mat-sys-surface-bright", 4.5],
      ["--app-status-error-text", "--mat-sys-surface-bright", 4.5],
      ["--app-status-warning-text", "--mat-sys-surface-bright", 4.5],
      ["--app-status-positive-text", "--mat-sys-surface-bright", 4.5],
      ["--app-status-info-text", "--mat-sys-surface-bright", 4.5],
      ["--app-diff-added-fg", "--app-diff-added-bg", 4.5],
      ["--app-diff-removed-fg", "--app-diff-removed-bg", 4.5],
      ["--mat-sys-primary", "--mat-sys-surface-bright", 3.0],
      // Chart marks on a sheet, and on the track of a bar: 3:1 for graphics.
      // The error color on a sheet is held to 4.5:1 above.
      ["--app-dataviz-3", "--mat-sys-surface-bright", 3.0],
      ["--app-dataviz-3", "--mat-sys-surface-dim", 3.0],
      ["--app-positive", "--mat-sys-surface-dim", 3.0],
      ["--app-warning", "--mat-sys-surface-dim", 3.0],
      ["--mat-sys-error", "--mat-sys-surface-dim", 3.0],
      // Dark code block syntax palette.
      ["--app-code-fg", "--app-code-bg", 4.5],
      ["--app-code-grey", "--app-code-bg", 4.5],
      ["--app-code-blue", "--app-code-bg", 4.5],
      ["--app-code-purple", "--app-code-bg", 4.5],
      ["--app-code-green", "--app-code-bg", 4.5],
      ["--app-code-red", "--app-code-bg", 4.5],
      ["--app-code-yellow", "--app-code-bg", 4.5],
      ["--app-code-turquoise", "--app-code-bg", 4.5],
      ["--app-code-pink", "--app-code-bg", 4.5],
    ];

    for (const mode of ["light", "dark"] as const) {
      for (const [fgToken, bgToken, minRatio] of textPairs) {
        const fg = resolveToken(props, fgToken, mode);
        const bg = resolveToken(props, bgToken, mode);
        const ratio = contrastRatio(fg, bg);
        expect(
          ratio,
          `${mode}: ${fgToken} (${fg}) on ${bgToken} (${bg})`,
        ).toBeGreaterThanOrEqual(minRatio);
      }

      // Secondary text, status text, and links must remain >= 4.5:1 under a
      // single-layer 8% row hover composited over surface-bright.
      const bright = parseColor(
        resolveToken(props, "--mat-sys-surface-bright", mode),
      );
      const hoverOverlay = parseColor(
        resolveToken(props, "--app-state-hover", mode),
      );
      const hoveredRow = compositeOver(hoverOverlay, bright);
      const hoveredHex = `rgb(${Math.round(hoveredRow.r)}, ${Math.round(hoveredRow.g)}, ${Math.round(hoveredRow.b)})`;
      for (const token of [
        "--mat-sys-on-surface-variant",
        "--app-status-error-text",
        "--app-status-warning-text",
        "--app-status-positive-text",
        "--app-status-info-text",
      ]) {
        const fg = resolveToken(props, token, mode);
        expect(
          contrastRatio(fg, hoveredHex),
          `${mode}: ${token} (${fg}) on hovered row (${hoveredHex})`,
        ).toBeGreaterThanOrEqual(4.5);
      }
    }
  });

  it("wires Angular Material component overrides accurately", () => {
    expect(
      resolveToken(
        props,
        "--mat-button-filled-container-color",
        "light",
      ).toLowerCase(),
    ).toBe("#9dd2ff");
    expect(
      resolveToken(
        props,
        "--mat-button-filled-label-text-color",
        "light",
      ).toLowerCase(),
    ).toBe("#121212");
    expect(
      resolveToken(
        props,
        "--mat-button-filled-container-color",
        "dark",
      ).toLowerCase(),
    ).toBe("#1f3b9b");
    expect(
      resolveToken(
        props,
        "--mat-button-filled-label-text-color",
        "dark",
      ).toLowerCase(),
    ).toBe("#eaeaea");
    expect(
      resolveToken(props, "--mat-card-elevated-container-shape", "light"),
    ).toBe("16px");
    expect(
      resolveToken(props, "--mat-card-outlined-container-shape", "light"),
    ).toBe("16px");
    expect(resolveToken(props, "--mat-menu-container-shape", "light")).toBe(
      "8px",
    );
    // A menu and a select panel have the hairline of a float under their
    // level-1 shadow: over a card their fill is the fill of the card.
    expect(
      resolveToken(props, "--mat-menu-container-elevation-shadow", "light"),
    ).toBe("0 0 0 1px rgba(18, 18, 18, 0.08), 0 0 20px 0 rgba(0, 0, 0, 0.04)");
    expect(
      resolveToken(props, "--mat-select-container-elevation-shadow", "light"),
    ).toBe("0 0 0 1px rgba(18, 18, 18, 0.08), 0 0 20px 0 rgba(0, 0, 0, 0.04)");
    expect(resolveToken(props, "--mat-dialog-container-shape", "light")).toBe(
      "28px",
    );
    expect(
      resolveToken(props, "--mat-dialog-container-elevation-shadow", "light"),
    ).toBe("0 0 0 1px rgba(18, 18, 18, 0.08), 0 0 20px 0 rgba(0, 0, 0, 0.04)");
    // 26px of content plus Material's 1px border on each side: 28px.
    expect(resolveToken(props, "--mat-button-toggle-height", "light")).toBe(
      "calc(24px + 2px)",
    );
    expect(
      resolveToken(props, "--mat-button-filled-container-height", "light"),
    ).toBe("36px");
    expect(
      resolveToken(props, "--mat-icon-button-state-layer-size", "light"),
    ).toBe("36px");
    expect(resolveToken(props, "--mat-icon-button-icon-size", "light")).toBe(
      "1.25rem",
    );
    expect(
      resolveToken(props, "--mat-table-row-item-label-text-size", "light"),
    ).toBe("0.9375rem");
    expect(
      resolveToken(
        props,
        "--mat-expansion-header-collapsed-state-height",
        "light",
      ),
    ).toBe("40px");
    expect(
      resolveToken(
        props,
        "--mat-form-field-outlined-focus-outline-width",
        "light",
      ),
    ).toBe("1px");
    expect(
      resolveToken(
        props,
        "--mat-form-field-outlined-focus-outline-color",
        "light",
      ).toLowerCase(),
    ).toBe("rgba(18, 18, 18, 0.6)");
    expect(
      resolveToken(
        props,
        "--mat-form-field-outlined-focus-outline-color",
        "dark",
      ).toLowerCase(),
    ).toBe("rgba(234, 234, 234, 0.6)");
    expect(resolveToken(props, "--mat-toolbar-standard-height", "light")).toBe(
      "52px",
    );
    expect(resolveToken(props, "--mat-toolbar-mobile-height", "light")).toBe(
      "64px",
    );
  });

  it("keeps 16px root size, sticky scroll padding, inherited form font width, and aligned theme-color meta", () => {
    const stylesSrc = fs.readFileSync(ROOT_STYLES, "utf8");
    expect(stylesSrc).not.toMatch(/font-size\s*:\s*14px/);
    expect(stylesSrc).not.toMatch(/html\s*,\s*body\s*\{[^}]*font-size/s);
    expect(stylesSrc).toMatch(/html\s*\{[^}]*font-size\s*:\s*100%/s);
    expect(stylesSrc).toMatch(/html\s*\{[^}]*scroll-padding-top\s*:\s*16px/s);
    expect(stylesSrc).toMatch(/scroll-padding-top\s*:\s*80px/);
    // The window edge does not cut the ring of a control that focus scrolls to.
    expect(stylesSrc).toMatch(
      /html\s*\{[^}]*scroll-padding-bottom\s*:\s*calc\(16px \+ var\(--app-snackbar-room\)\)/s,
    );
    expect(stylesSrc).toMatch(
      /button,\s*input,\s*textarea,\s*select\s*\{[^}]*font-variation-settings:\s*inherit/s,
    );
    expect(stylesSrc).toContain("text-decoration-style: dotted");
    expect(stylesSrc).not.toContain("#5249d6");
    expect(stylesSrc).not.toContain("#a8a4ff");

    const indexSrc = fs.readFileSync(INDEX_HTML, "utf8");
    expect(indexSrc).toContain('content="#fcfbfa"');
    expect(indexSrc).toContain('dark ? "#111111" : "#fcfbfa"');

    const agentCtxSrc = fs.readFileSync(AGENT_CONTEXT, "utf8");
    expect(agentCtxSrc).toContain('isDark ? "#111111" : "#fcfbfa"');
  });

  it("emits focus indicators, forced-colors card borders, single-layer table hover, and button stretch utilities, and no rule the design system does not define", () => {
    expect(css).toContain(".mat-focus-indicator");
    expect(css).toContain("forced-colors: active");
    expect(css).toContain("mat-card.mat-mdc-card");
    expect(css).toContain("prefers-reduced-motion: reduce");
    expect(css).toContain("outline: 3px solid var(--mat-sys-on-surface)");
    // A ring follows its control: a pill around a chip, the track of a switch
    // in place of Material's ring on the handle, and a sort header's ring
    // free of the header cell's clipping.
    const flatFocusCss = css.replace(/\s+/g, " ");
    expect(flatFocusCss).toContain(
      ".mat-mdc-chip { --mat-focus-indicator-border-radius: var(--mat-sys-corner-full); }",
    );
    expect(flatFocusCss).toContain(
      ".mdc-switch { border-radius: var(--mat-sys-corner-full); }",
    );
    expect(flatFocusCss).toContain(
      ".mat-mdc-slide-toggle { --mat-focus-indicator-display: none; }",
    );
    expect(flatFocusCss).toContain(
      ".mat-mdc-header-cell.mat-sort-header, .mat-mdc-header-cell:has(aqua-tip-label) { overflow: visible; }",
    );
    expect(flatFocusCss).not.toMatch(
      /:where\(a, button[^{]*\.mdc-switch[^{]*\):focus-visible/,
    );
    // Select panels and menus keep Material's own rendering apart from tokens
    // and motion timing. The segmented toggle, the snackbar and the tooltip
    // follow the design system's own recipes where Material has no token.
    expect(css).not.toContain(".mat-button-toggle-ripple");
    expect(css).not.toContain(".mat-mdc-select-panel");
    expect(css).not.toContain(".mat-mdc-menu-content");
    const flatCss = css.replace(/\s+/g, " ");
    // Segmented toggle: equal segments on a track the group paints, one pill
    // in the selected-state color that the group draws and slides over the
    // medium duration, and no check mark.
    const segmented =
      ".mat-button-toggle-group[role=radiogroup]:not(.mat-button-toggle-vertical)";
    expect(flatCss).toContain(
      `${segmented} { display: inline-grid; grid-auto-flow: column; grid-auto-columns: 1fr; background-color: var(--mat-button-toggle-background-color); }`,
    );
    expect(flatCss).toContain(
      `${segmented}::before { content: ""; position: absolute; inset-block: 0; inset-inline-start: 0; border-radius: inherit; background-color: var(--mat-button-toggle-selected-state-background-color); opacity: 0; pointer-events: none; }`,
    );
    expect(flatCss).toContain(
      `${segmented}:has(> .mat-button-toggle:nth-child(3):last-child)::before { width: calc(100% / 3); }`,
    );
    expect(flatCss).toContain(
      `${segmented}:has(> .mat-button-toggle-checked:nth-child(3))::before { translate: calc(100% * 2) 0; }`,
    );
    expect(flatCss).toContain(
      `${segmented} .mat-button-toggle-checkbox-wrapper { display: none; }`,
    );
    // The label of a segment that is not selected is dimmed until hovered.
    expect(flatCss).toContain(
      `${segmented} > .mat-button-toggle:not(.mat-button-toggle-checked, .mat-button-toggle-disabled, :hover) { color: var(--mat-sys-on-surface-variant); }`,
    );
    expect(flatCss).toContain(
      ".mat-button-toggle-group::before { transition: translate var(--app-motion-duration-medium) var(--app-motion-easing-standard); }",
    );
    expect(flatCss).toContain(
      ".mat-mdc-snack-bar-container .mat-mdc-snackbar-surface { box-shadow: var(--app-float-shadow-raised); min-height: 80px; padding: var(--app-space-xl); }",
    );
    expect(flatCss).toContain(
      ".mat-mdc-tooltip .mat-mdc-tooltip-surface { padding: var(--app-space-s) var(--app-space-l); }",
    );
    expect(css).not.toContain("inset 0 0 0 1px var(--mat-sys-outline)");
    expect(css).toContain(
      ".mat-mdc-table .mat-mdc-row > .mat-mdc-cell:not(.mat-mdc-table-sticky)",
    );
    expect(css).not.toContain("aqua-energy-pulse");
    expect(css).not.toContain("@keyframes aqua-energy");
  });

  it("emits the tokens that no rule of the app reads but the conformance check and DESIGN.md name", () => {
    // The maintainers' conformance check compares the fixed neutrals, the
    // chip heights and the axes of every type scale with the design system,
    // and `DESIGN.md` lists the whole data palette and the control ladder.
    const steps = [1, 2, 3, 4, 5].flatMap((n) => [
      `--app-dataviz-${n}-hover`,
      `--app-dataviz-${n}-pressed`,
    ]);
    const axes = [
      "display-l",
      "display-m",
      "display-s",
      "headline-l",
      "headline-m",
      "headline-s",
      "body-l",
      "body-m",
      "body-s",
      "label-m",
    ].map((scale) => `--app-axes-${scale}`);
    const names = [
      "--app-fixed-white",
      "--app-fixed-black",
      "--app-button-height-default",
      "--app-chip-height-default",
      "--app-chip-height-small",
      "--app-chip-height-xsmall",
      ...steps,
      ...axes,
    ];
    expect(names.filter((name) => !props.has(name))).toEqual([]);
    expect(props.get("--app-fixed-white")).toBe("#ffffff");
    expect(props.get("--app-fixed-black")).toBe("#000000");
    expect(props.get("--app-button-height-default")).toBe("48px");
    expect(props.get("--app-chip-height-default")).toBe("36px");
    expect(props.get("--app-chip-height-small")).toBe("28px");
  });
});
