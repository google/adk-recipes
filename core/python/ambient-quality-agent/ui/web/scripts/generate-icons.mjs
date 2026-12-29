#!/usr/bin/env node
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

// Generates `src/app/shared/icons.generated.ts` from `@material-symbols/svg-300`
// (Material Symbols Rounded, weight 300) plus clean-room geometric stroke SVGs
// for the names in `CUSTOM_STROKE_ICONS` and per-glyph optical balance factors.
//
// Usage:
//   node scripts/generate-icons.mjs          # regenerate icons.generated.ts
//   node scripts/generate-icons.mjs --check  # fail if icons.generated.ts drifted

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = path.resolve(__dirname, "..");
const BIOME_BIN = path.resolve(WEB_ROOT, "node_modules/.bin/biome");
const SVG_DIR = path.join(
  WEB_ROOT,
  "node_modules",
  "@material-symbols",
  "svg-300",
  "rounded",
);
const OUTPUT_PATH = path.join(
  WEB_ROOT,
  "src",
  "app",
  "shared",
  "icons.generated.ts",
);

/**
 * Icon names registered with `AquaIconRegistry`.
 * Keys are the app icon names (`svgIcon="..."`); values are the source SVG
 * filenames (without `.svg`) in `@material-symbols/svg-300/rounded/`.
 */
const ICON_MAP = {
  add: "add",
  arrow_back: "arrow_back",
  arrow_downward: "arrow_downward",
  arrow_forward: "arrow_forward",
  arrow_upward: "arrow_upward",
  attach_file: "attach_file",
  audio_file: "audio_file",
  auto_awesome: "star_shine",
  bar_chart: "bar_chart",
  bug_report: "bug_report",
  build: "build",
  cancel: "cancel",
  chat: "chat",
  check: "check",
  check_circle: "check_circle",
  close: "close",
  code: "code",
  content_copy: "content_copy",
  dark_mode: "dark_mode",
  database: "database",
  delete: "delete",
  description: "description",
  download: "download",
  edit: "edit",
  error: "error",
  expand_more: "keyboard_arrow_down",
  explore: "explore",
  feedback: "feedback",
  flag: "flag",
  help: "help",
  home: "home",
  image: "image",
  info: "info",
  keyboard_arrow_down: "keyboard_arrow_down",
  keyboard_arrow_up: "keyboard_arrow_up",
  light_mode: "light_mode",
  lightbulb: "lightbulb",
  memory: "memory",
  menu: "menu",
  merge: "merge",
  more_vert: "more_vert",
  open_in_new: "open_in_new",
  panel_left: "left_panel_open",
  person: "person",
  play_arrow: "play_arrow",
  refresh: "refresh",
  remove: "remove",
  schedule: "schedule",
  science: "science",
  search: "search",
  settings: "settings",
  smart_toy: "smart_toy",
  sort: "sort",
  stop: "stop",
  table_chart: "table_chart",
  tune: "tune",
  undo: "undo",
  upload: "upload",
  video_file: "video_file",
  visibility_off: "visibility_off",
  warning: "warning",
};

function parseSvg(name, glyphName) {
  const svgPath = path.join(SVG_DIR, `${glyphName}.svg`);
  if (!fs.existsSync(svgPath)) {
    throw new Error(
      `Missing Material Symbols SVG for "${name}" (glyph "${glyphName}") at ${svgPath}`,
    );
  }
  const raw = fs.readFileSync(svgPath, "utf8");
  const viewBoxMatch = /viewBox="([^"]+)"/.exec(raw);
  if (!viewBoxMatch) {
    throw new Error(`Missing viewBox in ${svgPath}`);
  }
  const paths = [];
  for (const match of raw.matchAll(/<path\b[^>]*\bd="([^"]+)"/g)) {
    paths.push(match[1]);
  }
  if (paths.length === 0) {
    throw new Error(`No <path d="..."> found in ${svgPath}`);
  }
  return { viewBox: viewBoxMatch[1], paths };
}

/**
 * Optical scale multipliers for glyphs whose Material Symbols Rounded bounding
 * box reads slightly smaller than neighboring glyphs at 16–20px. Applied inside
 * the SVG about the glyph center so layout boxes stay unchanged.
 */
const OPTICAL_SCALE = {
  arrow_back: 1.06,
  check: 1.12,
  close: 1.14,
};

/** Returns the count of the icon names by family, for the console. */
function describeIconCount() {
  const total = Object.keys(ICON_MAP).length;
  const drawn = Object.keys(ICON_MAP).filter(
    (name) => CUSTOM_STROKE_ICONS[name],
  ).length;
  return `${total} icons: ${total - drawn} Material Symbols Rounded, ${drawn} hand-drawn`;
}

function fmtNum(v) {
  return String(Math.round(v * 100) / 100);
}

/**
 * Generates a closed C2-smooth periodic 8-lobe gear contour in a 0–100 box
 * with exact 8-fold rotational symmetry.
 */
function buildPrecisionGearPath() {
  const cx = 50;
  const cy = 50;
  const teeth = 8;
  const rOut = 35.4;
  const rIn = 27.0;
  const shaping = 1.8;
  const samplesPerTooth = 6;
  const rMid = 0.5 * (rOut + rIn);
  const amp = 0.5 * (rOut - rIn);
  const norm = Math.tanh(shaping);
  const total = teeth * samplesPerTooth;
  const pts = [];
  for (let i = 0; i < total; i++) {
    const rad = -Math.PI / 2 + (2 * Math.PI * i) / total;
    const wave = Math.cos(teeth * (rad + Math.PI / 2));
    const shaped = Math.tanh(shaping * wave) / norm;
    const r = rMid + amp * shaped;
    pts.push([cx + r * Math.cos(rad), cy + r * Math.sin(rad)]);
  }
  const cmds = [`M${fmtNum(pts[0][0])} ${fmtNum(pts[0][1])}`];
  for (let i = 0; i < total; i++) {
    const p0 = pts[(i - 1 + total) % total];
    const p1 = pts[i];
    const p2 = pts[(i + 1) % total];
    const p3 = pts[(i + 2) % total];
    const c1x = p1[0] + (p2[0] - p0[0]) / 6;
    const c1y = p1[1] + (p2[1] - p0[1]) / 6;
    const c2x = p2[0] - (p3[0] - p1[0]) / 6;
    const c2y = p2[1] - (p3[1] - p1[1]) / 6;
    cmds.push(
      `C${fmtNum(c1x)} ${fmtNum(c1y)} ${fmtNum(c2x)} ${fmtNum(c2y)} ${fmtNum(p2[0])} ${fmtNum(p2[1])}`,
    );
  }
  cmds.push("Z");
  return cmds.join("");
}

/**
 * Clean-room Apache-2.0 geometric stroke SVGs in a 0–100 box matching the
 * weight-300 Material Symbols Rounded stroke optical target (~1.25px at 20px).
 * The icons a reader sees on every page are drawn here, from plain shapes
 * (lines, arcs of one radius family, round caps and joins): the destinations
 * of the navigation, the spark of the assistant, the panel toggle, search,
 * edit and settings. The others come from the Material Symbols package.
 */
const CUSTOM_STROKE_ICONS = {
  edit: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M46.8 30.2H29.8A9 9 0 0 0 20.8 39.2V70.2A9 9 0 0 0 29.8 79.2H60.8A9 9 0 0 0 69.8 70.2V53.2",
      "M68.2 22.5A6.58 6.58 0 0 1 77.5 31.8L53 56.3L38.7 61.3L43.7 47Z",
    ],
  },
  search: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M16 44.2A28.2 28.2 0 1 0 72.4 44.2A28.2 28.2 0 1 0 16 44.2Z",
      `M${fmtNum(44.2 + 28.2 * Math.SQRT1_2)} ${fmtNum(44.2 + 28.2 * Math.SQRT1_2)}L83.8 83.8`,
    ],
  },
  settings: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      buildPrecisionGearPath(),
      "M38.6 50A11.4 11.4 0 1 0 61.4 50A11.4 11.4 0 1 0 38.6 50Z",
    ],
  },
  // A house: one outline with a round ridge and round feet, and a door.
  home: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M19 46.5L45.8 21.9A6.2 6.2 0 0 1 54.2 21.9L81 46.5V72A9 9 0 0 1 72 81H28A9 9 0 0 1 19 72Z",
      "M41 81V63.5A9 9 0 0 1 59 63.5V81",
    ],
  },
  // A bulb: a circle that narrows into its neck, over two base lines.
  lightbulb: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M39 66V63.8C39 60.2 36.6 57.9 33.4 55.6A23.5 23.5 0 1 1 66.6 55.6C63.4 57.9 61 60.2 61 63.8V66Z",
      "M39.5 76H60.5",
      "M44.5 85H55.5",
    ],
  },
  // A speech bubble with its tail at the lower left and two lines of text.
  chat: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M29 20H71A10 10 0 0 1 81 30V58A10 10 0 0 1 71 68H44L33.4 79.6A2 2 0 0 1 30 78.2V68H29A10 10 0 0 1 19 58V30A10 10 0 0 1 29 20Z",
      "M34.5 37.5H65.5",
      "M34.5 50.5H54",
    ],
  },
  // A flask: a rim, a neck that widens to a round-footed base, and the level
  // of what it holds.
  science: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M37.5 18.5H62.5",
      "M43 18.5V40.5L23.4 70.6A7.4 7.4 0 0 0 29.6 82H70.4A7.4 7.4 0 0 0 76.6 70.6L57 40.5V18.5",
      "M33 62.5H67",
    ],
  },
  // Two four-point sparks: a large one and a small one above its right arm.
  auto_awesome: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M43 26Q49.6 49.4 73 56Q49.6 62.6 43 86Q36.4 62.6 13 56Q36.4 49.4 43 26Z",
      "M76 14Q78.4 23.6 88 26Q78.4 28.4 76 38Q73.6 28.4 64 26Q73.6 23.6 76 14Z",
    ],
  },
  // A window with its side panel marked off.
  panel_left: {
    viewBox: "0 0 100 100",
    strokeWidth: 4.8,
    paths: [
      "M27 21H73A9 9 0 0 1 82 30V70A9 9 0 0 1 73 79H27A9 9 0 0 1 18 70V30A9 9 0 0 1 27 21Z",
      "M39 21V79",
    ],
  },
};

function buildSource() {
  const sortedNames = Object.keys(ICON_MAP).sort();
  const entries = [];
  const customEntries = [];
  let commonViewBox = null;

  for (const name of sortedNames) {
    const custom = CUSTOM_STROKE_ICONS[name];
    if (custom) {
      const serializedPaths = custom.paths
        .map((d) => JSON.stringify(d))
        .join(", ");
      entries.push(`  ${name}: [${serializedPaths}],`);
      customEntries.push(
        `  ${name}: { viewBox: ${JSON.stringify(custom.viewBox)}, strokeWidth: ${custom.strokeWidth} },`,
      );
      continue;
    }
    const { viewBox, paths } = parseSvg(name, ICON_MAP[name]);
    if (commonViewBox === null) {
      commonViewBox = viewBox;
    } else if (commonViewBox !== viewBox) {
      throw new Error(
        `Inconsistent viewBox for "${name}": expected "${commonViewBox}", got "${viewBox}"`,
      );
    }
    const serializedPaths = paths.map((d) => JSON.stringify(d)).join(", ");
    entries.push(`  ${name}: [${serializedPaths}],`);
  }

  const opticalEntries = Object.keys(OPTICAL_SCALE)
    .sort()
    .map((name) => `  ${name}: ${OPTICAL_SCALE[name]},`);

  return [
    "// Copyright 2026 Google LLC",
    "//",
    '// Licensed under the Apache License, Version 2.0 (the "License");',
    "// you may not use this file except in compliance with the License.",
    "// You may obtain a copy of the License at",
    "//",
    "//     https://www.apache.org/licenses/LICENSE-2.0",
    "//",
    "// Unless required by applicable law or agreed to in writing, software",
    '// distributed under the License is distributed on an "AS IS" BASIS,',
    "// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.",
    "// See the License for the specific language governing permissions and",
    "// limitations under the License.",
    "",
    "// Generated by scripts/generate-icons.mjs from @material-symbols/svg-300 (rounded)",
    "// plus clean-room geometric stroke SVGs for the names in CUSTOM_STROKE_ICONS.",
    "// Do not edit by hand; run `npm run generate:icons` to update.",
    "",
    `export const AQUA_ICON_VIEWBOX = ${JSON.stringify(commonViewBox ?? "0 -960 960 960")};`,
    "",
    "export interface AquaCustomStrokeIcon {",
    "  readonly viewBox: string;",
    "  readonly strokeWidth: number;",
    "}",
    "",
    "export const AQUA_CUSTOM_STROKE_ICONS: Readonly<Record<string, AquaCustomStrokeIcon>> = {",
    ...customEntries,
    "};",
    "",
    "export const AQUA_ICON_OPTICAL_SCALE: Readonly<Record<string, number>> = {",
    ...opticalEntries,
    "};",
    "",
    "export const AQUA_ICON_PATHS: Readonly<Record<string, readonly string[]>> = {",
    ...entries,
    "};",
    "",
    "export const AQUA_ICON_NAMES: readonly string[] = Object.keys(AQUA_ICON_PATHS);",
    "",
  ].join("\n");
}

/**
 * Formats TypeScript source using the local Biome binary.
 *
 * @param {string} source - Unformatted TypeScript source.
 * @param {string} filePath - Target path for Biome's language and config lookup.
 * @returns {string} Biome-formatted source.
 */
function formatWithBiome(source, filePath) {
  return execFileSync(BIOME_BIN, ["format", `--stdin-file-path=${filePath}`], {
    cwd: WEB_ROOT,
    input: source,
    encoding: "utf8",
  });
}

function main(argv) {
  const checkMode = argv.includes("--check");
  const expected = formatWithBiome(buildSource(), OUTPUT_PATH);

  if (checkMode) {
    if (!fs.existsSync(OUTPUT_PATH)) {
      console.error(
        `${path.relative(WEB_ROOT, OUTPUT_PATH)} is missing. Run \`npm run generate:icons\`.`,
      );
      return 1;
    }
    const actual = fs.readFileSync(OUTPUT_PATH, "utf8");
    if (actual !== expected) {
      console.error(
        `${path.relative(WEB_ROOT, OUTPUT_PATH)} is out of date. Run \`npm run generate:icons\`.`,
      );
      return 1;
    }
    console.log(
      `${path.relative(WEB_ROOT, OUTPUT_PATH)} is up to date (${describeIconCount()}).`,
    );
    return 0;
  }

  fs.writeFileSync(OUTPUT_PATH, expected, "utf8");
  console.log(
    `Generated ${path.relative(WEB_ROOT, OUTPUT_PATH)} (${describeIconCount()}).`,
  );
  return 0;
}

process.exitCode = main(process.argv.slice(2));
