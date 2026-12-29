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

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = path.resolve(__dirname, "..");

export const METRICS = [
  "colorLiterals",
  "fontSizes",
  "radii",
  "shadows",
  "important",
  "materialInternals",
  "ngDeep",
  "legacyAquaTokens",
  "unknownAppTokens",
  "nativeTables",
  "nativeDetails",
  "nativeCheckboxes",
  "titleAttributes",
  "nonMaterialButtons",
  "uppercaseLabels",
];

const MATERIAL_BUTTON_DIRECTIVE_RE =
  /\b(?:mat(?:-(?:flat|raised|stroked|icon|mini-fab|fab))?-button|mat-(?:mini-)?fab|matButton|matIconButton|mat(?:Mini)?Fab|mat-menu-item|mat-tab-link|mat-chip|matChipRemove|mat-button-toggle|matStepper(?:Previous|Next))\b/;

const SKIP_BASENAMES = new Set([
  "schema.d.ts",
  "icons.generated.ts",
  "_tokens.generated.scss",
]);

// Theme partials intentionally own documented token definitions, Material
// global bridge rules, and OS accessibility overrides. Every other metric
// (including `ngDeep`, `legacyAquaTokens`, `unknownAppTokens`, `fontSizes`,
// `radii`, `shadows`, `uppercaseLabels`) remains strictly zero there too.
const STYLE_METRIC_ALLOWLIST = new Map([
  ["src/styles/_tokens.scss", new Set(["colorLiterals"])],
  [
    "src/styles/_material-overrides.scss",
    new Set(["colorLiterals", "materialInternals"]),
  ],
  [
    "src/styles/_accessibility.scss",
    new Set(["important", "materialInternals"]),
  ],
  ["src/styles/_motion.scss", new Set(["materialInternals"])],
]);

let cachedDefaultAppTokens = null;

function emptyCounts() {
  const counts = {};
  for (const metric of METRICS) {
    counts[metric] = 0;
  }
  return counts;
}

function stripCssComments(css) {
  return css
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/(^|\s)\/\/[^\n]*/gm, "$1");
}

function stripHtmlComments(html) {
  return html.replace(/<!--[\s\S]*?-->/g, "");
}

function readTemplateLiteral(source, startTickIndex) {
  let out = "";
  let i = startTickIndex + 1;
  while (i < source.length) {
    const ch = source[i];
    if (ch === "\\" && i + 1 < source.length) {
      out += source[i + 1];
      i += 2;
      continue;
    }
    if (ch === "`") {
      return { text: out, endIndex: i };
    }
    out += ch;
    i += 1;
  }
  return { text: out, endIndex: source.length };
}

function extractInlineBlocks(tsSource) {
  const templates = [];
  const styles = [];
  const propRe = /\b(template|styles)\s*:/g;
  let match = propRe.exec(tsSource);
  while (match !== null) {
    const kind = match[1];
    let i = match.index + match[0].length;
    while (i < tsSource.length && /\s/.test(tsSource[i])) i += 1;

    if (tsSource[i] === "`") {
      const lit = readTemplateLiteral(tsSource, i);
      if (kind === "template") templates.push(lit.text);
      else styles.push(lit.text);
      propRe.lastIndex = lit.endIndex + 1;
    } else if (kind === "styles" && tsSource[i] === "[") {
      i += 1;
      while (i < tsSource.length && tsSource[i] !== "]") {
        if (tsSource[i] === "`") {
          const lit = readTemplateLiteral(tsSource, i);
          styles.push(lit.text);
          i = lit.endIndex + 1;
        } else {
          i += 1;
        }
      }
      propRe.lastIndex = i + 1;
    }
    match = propRe.exec(tsSource);
  }
  return { templates, styles };
}

function countMatches(text, regex) {
  const matches = text.match(regex);
  return matches ? matches.length : 0;
}

export function loadDefinedAppTokens(webRoot = WEB_ROOT) {
  const tokensPath = path.join(webRoot, "src", "styles", "_tokens.scss");
  if (!fs.existsSync(tokensPath)) {
    return new Set();
  }
  const css = stripCssComments(fs.readFileSync(tokensPath, "utf8"));
  const defined = new Set();
  for (const match of css.matchAll(/(--app-[a-z0-9-]+)\s*:/g)) {
    defined.add(match[1]);
  }
  return defined;
}

function getDefaultAppTokens() {
  if (cachedDefaultAppTokens === null) {
    cachedDefaultAppTokens = loadDefinedAppTokens(WEB_ROOT);
  }
  return cachedDefaultAppTokens;
}

function countUnknownAppTokens(text, knownAppTokens) {
  if (!knownAppTokens || knownAppTokens.size === 0) return 0;
  let unknown = 0;
  for (const match of text.matchAll(/var\(\s*(--app-[a-z0-9-]+)\b/g)) {
    if (!knownAppTokens.has(match[1])) {
      unknown += 1;
    }
  }
  return unknown;
}

function scanCss(rawCss, counts, knownAppTokens) {
  const css = stripCssComments(rawCss);

  counts.colorLiterals += countMatches(
    css,
    /#[0-9a-fA-F]{3,8}\b|\b(?:rgba?|hsla?|oklch|oklab)\s*\(/g,
  );

  for (const match of css.matchAll(/\bfont-size\s*:\s*([^;\n}]+)/gi)) {
    const val = match[1].replace(/!important/gi, "").trim();
    if (/\b\d+(?:\.\d+)?(?:px|rem|em|pt)\b/i.test(val)) {
      counts.fontSizes += 1;
    }
  }

  for (const match of css.matchAll(
    /\bborder(?:-(?:top|bottom)-(?:left|right))?-radius\s*:\s*([^;\n}]+)/gi,
  )) {
    const val = match[1].replace(/!important/gi, "").trim();
    if (/\b(?:[1-9]\d*|0?\.\d+)(?:px|rem|em)\b/i.test(val)) {
      counts.radii += 1;
    }
  }

  for (const match of css.matchAll(/\bbox-shadow\s*:\s*([^;\n}]+)/gi)) {
    const val = match[1].replace(/!important/gi, "").trim();
    if (!/^(?:none|inherit|initial|unset|var\(--[a-z0-9-]+\))$/i.test(val)) {
      counts.shadows += 1;
    }
  }

  counts.important += countMatches(css, /!important\b/gi);
  counts.ngDeep += countMatches(css, /::ng-deep\b/g);
  counts.materialInternals += countMatches(
    css,
    /::ng-deep\b|\.(?:mat-mdc-|mdc-)[a-z0-9_-]+/g,
  );
  counts.legacyAquaTokens += countMatches(css, /--aqua-[a-z0-9-]+/g);
  counts.unknownAppTokens += countUnknownAppTokens(css, knownAppTokens);
  counts.uppercaseLabels += countMatches(
    css,
    /\btext-transform\s*:\s*uppercase\b/gi,
  );
}

function scanHtml(rawHtml, counts, knownAppTokens) {
  const html = stripHtmlComments(rawHtml);

  for (const match of html.matchAll(/<table\b[\s\S]*?>/gi)) {
    if (!/\bmat-table\b/.test(match[0])) {
      counts.nativeTables += 1;
    }
  }

  counts.nativeDetails += countMatches(html, /<details\b/gi);
  counts.nativeCheckboxes += countMatches(
    html,
    /<input\b[^>]*\btype\s*=\s*["']checkbox["']/gi,
  );

  for (const match of html.matchAll(/<[a-z][a-z0-9-]*\b[\s\S]*?>/gi)) {
    const tag = match[0];
    if (/^<title\b/i.test(tag)) continue;
    counts.titleAttributes += countMatches(
      tag,
      /(?:\s|^)(?:title|\[attr\.title\]|\[title\])\s*=/gi,
    );
  }

  for (const match of html.matchAll(/<button\b[\s\S]*?>/gi)) {
    if (!MATERIAL_BUTTON_DIRECTIVE_RE.test(match[0])) {
      counts.nonMaterialButtons += 1;
    }
  }

  counts.legacyAquaTokens += countMatches(html, /--aqua-[a-z0-9-]+/g);
  counts.unknownAppTokens += countUnknownAppTokens(html, knownAppTokens);
}

/**
 * Counts design contract violations in a single source file.
 */
export function scanFileContent(relPath, content, options = {}) {
  const normalizedPath = relPath.split(path.sep).join("/");
  const counts = emptyCounts();
  const ext = path.extname(normalizedPath).toLowerCase();
  const knownAppTokens = options.knownAppTokens ?? getDefaultAppTokens();

  if (ext === ".scss" || ext === ".css") {
    scanCss(content, counts, knownAppTokens);
  } else if (ext === ".html") {
    scanHtml(content, counts, knownAppTokens);
  } else if (ext === ".ts") {
    const { templates, styles } = extractInlineBlocks(content);
    for (const tpl of templates) {
      scanHtml(tpl, counts, knownAppTokens);
    }
    for (const css of styles) {
      scanCss(css, counts, knownAppTokens);
    }
    // Count legacy `--aqua-*` references in TS outside extracted style/template blocks
    // (e.g. inline SVG fill or canvas styles) only if not already counted above.
    const totalAqua = countMatches(content, /--aqua-[a-z0-9-]+/g);
    if (totalAqua > counts.legacyAquaTokens) {
      counts.legacyAquaTokens = totalAqua;
    }
    const totalUnknown = countUnknownAppTokens(content, knownAppTokens);
    if (totalUnknown > counts.unknownAppTokens) {
      counts.unknownAppTokens = totalUnknown;
    }
  }

  const allowlist = STYLE_METRIC_ALLOWLIST.get(normalizedPath);
  if (allowlist) {
    for (const metric of allowlist) {
      counts[metric] = 0;
    }
  }

  return counts;
}

function compactCounts(counts) {
  const compact = {};
  for (const metric of METRICS) {
    if ((counts[metric] ?? 0) > 0) {
      compact[metric] = counts[metric];
    }
  }
  return compact;
}

function collectTargetFiles(webRoot) {
  const files = [];

  function walk(dir) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const fullPath = path.join(dir, entry.name);
      if (entry.isDirectory()) {
        if (entry.name === "__tests__" || entry.name === "__fixtures__") {
          continue;
        }
        walk(fullPath);
        continue;
      }
      if (SKIP_BASENAMES.has(entry.name)) continue;
      if (entry.name.endsWith(".spec.ts") || entry.name.endsWith(".test.ts")) {
        continue;
      }
      const ext = path.extname(entry.name).toLowerCase();
      if (
        ext === ".ts" ||
        ext === ".html" ||
        ext === ".scss" ||
        ext === ".css"
      ) {
        files.push(path.relative(webRoot, fullPath).split(path.sep).join("/"));
      }
    }
  }

  for (const subDir of [
    path.join(webRoot, "src", "app"),
    path.join(webRoot, "src", "styles"),
  ]) {
    if (fs.existsSync(subDir)) {
      walk(subDir);
    }
  }
  const rootStyles = path.join(webRoot, "src", "styles.scss");
  if (fs.existsSync(rootStyles)) {
    files.push("src/styles.scss");
  }

  return files.sort();
}

export function scanWorkspace(webRoot = WEB_ROOT) {
  const scanned = {};
  const totals = emptyCounts();
  const knownAppTokens = loadDefinedAppTokens(webRoot);
  const targetFiles = collectTargetFiles(webRoot);
  for (const relPath of targetFiles) {
    const content = fs.readFileSync(path.join(webRoot, relPath), "utf8");
    const counts = scanFileContent(relPath, content, { knownAppTokens });
    for (const metric of METRICS) {
      totals[metric] += counts[metric];
    }
    const compact = compactCounts(counts);
    if (Object.keys(compact).length > 0) {
      scanned[relPath] = compact;
    }
  }
  return { files: scanned, totals, fileCount: targetFiles.length };
}

function main() {
  const { files: scanned, totals, fileCount } = scanWorkspace(WEB_ROOT);
  const violatingFiles = Object.keys(scanned).sort();

  if (violatingFiles.length > 0) {
    console.error("Design contract guard failed — violations found:");
    for (const file of violatingFiles) {
      for (const [metric, count] of Object.entries(scanned[file])) {
        console.error(`  ${file}: ${metric} = ${count}`);
      }
    }
    return 1;
  }

  const totalCount = Object.values(totals).reduce((a, b) => a + b, 0);
  console.log(
    `Design guard passed (${fileCount} files scanned, ${totalCount} total violations).`,
  );
  return 0;
}

if (
  process.argv[1] &&
  path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)
) {
  process.exitCode = main();
}
