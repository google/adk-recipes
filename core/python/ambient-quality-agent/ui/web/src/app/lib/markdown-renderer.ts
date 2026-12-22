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

import { Marked, Renderer } from "marked";
import {
  type HtmlSanitizer,
  HtmlSanitizerBuilder,
  type SafeHtml,
} from "safevalues";
import { setElementInnerHtml } from "safevalues/dom";
import { PRISM_CHAR_LIMIT, Prism, resolvePrismLanguage } from "./prism";

const ALLOWED_EXTERNAL_SCHEMES = new Set(["http", "https", "mailto", "tel"]);

const SAFE_DATA_IMAGE_RE =
  /^data:image\/(?:png|jpeg|jpg|webp|gif|avif);base64,[a-z0-9+/=\s]+$/i;
const SAFE_BLOB_IMAGE_RE = /^blob:(?:https?:\/\/|null\/)\S+$/i;
const SAFE_IMAGE_API_PATH_RE =
  /^\/api\/(?:artifacts\/|investigations\/[^/]+\/attachments\/|trajectories\/[^/]+\/attachments\/)/i;
const SAFE_STATIC_IMAGE_EXT_RE = /\.(?:png|jpe?g|webp|gif|avif)$/i;

/**
 * True when `raw` is a same-origin root-relative path that browsers cannot
 * normalize into a cross-origin URL (rejects `//host`, `/\host`, backslashes,
 * and collapsed `//` path segments such as `/v2//evil.example/x`).
 */
export function isSafeSameOriginPath(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed.startsWith("/")) return false;
  if (/^\/[/\\]/.test(trimmed)) return false;
  const pathPart = trimmed.split(/[?#]/, 1)[0] ?? "";
  if (pathPart.includes("\\") || pathPart.includes("//")) return false;
  try {
    const parsed = new URL(trimmed, "https://aqua.invalid");
    return (
      parsed.origin === "https://aqua.invalid" &&
      !parsed.pathname.includes("//")
    );
  } catch {
    return false;
  }
}

function escapeHtml(value: string): string {
  return value
    .replace(/&/g, "&amp;")
    .replace(/"/g, "&quot;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

function classifySafeImageSrc(href: string | null | undefined): string | null {
  if (!href) return null;
  const trimmed = href.trim();
  if (!trimmed) return null;
  if (isSafeSameOriginPath(trimmed)) {
    const pathPart = trimmed.split(/[?#]/, 1)[0] ?? "";
    if (SAFE_IMAGE_API_PATH_RE.test(pathPart)) {
      return trimmed;
    }
    if (
      !pathPart.startsWith("/api/") &&
      !pathPart.startsWith("/v2/") &&
      !pathPart.startsWith("/a2a/") &&
      SAFE_STATIC_IMAGE_EXT_RE.test(pathPart)
    ) {
      return trimmed;
    }
    return null;
  }
  if (SAFE_DATA_IMAGE_RE.test(trimmed)) {
    return trimmed;
  }
  if (SAFE_BLOB_IMAGE_RE.test(trimmed)) {
    return trimmed;
  }
  return null;
}

function classifyHref(
  href: string | null | undefined,
): { kind: "internal" | "external"; href: string } | null {
  if (!href) return null;
  const trimmed = href.trim();
  if (!trimmed) return null;
  const schemeMatch = /^([a-z][a-z0-9+.-]*):/i.exec(trimmed);
  if (schemeMatch) {
    const scheme = schemeMatch[1]?.toLowerCase() ?? "";
    if (!ALLOWED_EXTERNAL_SCHEMES.has(scheme)) return null;
    return { kind: "external", href: trimmed };
  }
  if (isSafeSameOriginPath(trimmed)) {
    return { kind: "internal", href: trimmed };
  }
  if (trimmed.startsWith("#") || trimmed.startsWith("?")) {
    return { kind: "internal", href: trimmed };
  }
  return null;
}

let sharedParser: Marked | null = null;
let sharedSanitizer: HtmlSanitizer | null = null;

function getMarkdownSanitizer(): HtmlSanitizer {
  if (!sharedSanitizer) {
    sharedSanitizer = new HtmlSanitizerBuilder()
      .allowClassAttributes()
      .allowDataAttributes(["data-aqua-route", "data-aqua-code-lang"])
      .build();
  }
  return sharedSanitizer;
}

/**
 * Returns the process-wide singleton `Marked` instance.
 *
 * Security invariants enforced here:
 * - Remote images (`http:`, `https:`, protocol-relative) and SVG data URLs are
 *   dropped to `[alt]` text so untrusted markdown never triggers third-party
 *   fetches or violates CSP `img-src 'self' data: blob:`.
 * - Same-origin relative paths (`/`), safe raster `data:image/*;base64` URLs,
 *   and `blob:` URLs render as `<img>` tags with `loading="lazy"`.
 * - Fenced code blocks are syntax-highlighted with PrismJS and wrapped in
 *   `<pre class="aqua-code aqua-mono"><code>...</code></pre>`.
 * - Same-origin app links (`/insights/...`) are marked with `data-aqua-route`
 *   so the Angular component intercepts them with `Router`.
 * - External links receive `target="_blank" rel="noopener noreferrer"`.
 * - Disallowed schemes (`javascript:`, `data:`, etc.) degrade to plain text.
 * - Raw HTML blocks are stripped completely.
 */
export function getSharedMarkdownParser(): Marked {
  if (sharedParser) return sharedParser;

  const renderer = new Renderer();

  renderer.link = function ({ href, tokens }) {
    const label = this.parser.parseInline(tokens);
    const resolved = classifyHref(href);
    if (!resolved) return label;
    if (resolved.kind === "internal") {
      return `<a href="${escapeHtml(resolved.href)}" data-aqua-route="true">${label}</a>`;
    }
    return `<a href="${escapeHtml(resolved.href)}" target="_blank" rel="noopener noreferrer">${label}</a>`;
  };

  renderer.image = ({ href, text, title }) => {
    const alt = text?.trim() ?? "";
    const safeSrc = classifySafeImageSrc(href);
    if (!safeSrc) {
      return alt ? escapeHtml(`[${alt}]`) : "";
    }
    const titleAttr = title?.trim()
      ? ` title="${escapeHtml(title.trim())}"`
      : "";
    return `<img src="${escapeHtml(safeSrc)}" alt="${escapeHtml(alt)}"${titleAttr} loading="lazy" />`;
  };

  renderer.code = ({ text, lang }) => {
    const resolvedLang = resolvePrismLanguage(lang);
    const grammar =
      text.length <= PRISM_CHAR_LIMIT
        ? Prism.languages[resolvedLang]
        : undefined;
    const body = grammar
      ? Prism.highlight(text, grammar, resolvedLang)
      : escapeHtml(text);
    const safeLang = escapeHtml(resolvedLang);
    return `<pre class="aqua-code aqua-mono" tabindex="0" role="region" aria-label="${safeLang} code" data-aqua-code-lang="${safeLang}"><code class="language-${safeLang}">${body}</code></pre>\n`;
  };

  renderer.checkbox = ({ checked }) =>
    checked
      ? '<span class="aqua-task-check" aria-label="Completed">[x]</span> '
      : '<span class="aqua-task-check" aria-label="Incomplete">[ ]</span> ';

  // Strip raw HTML blocks (including literal `<img src="https://...">` tags).
  renderer.html = () => "";

  sharedParser = new Marked({
    gfm: true,
    breaks: false,
    renderer,
  });
  return sharedParser;
}

let sharedTextParser: Marked | null = null;

/**
 * Returns the parser for the plain text of Markdown: the same grammar as
 * the shared parser, with the parts that a line of text has no place for
 * left out (fenced code, raw HTML) or reduced to their text (a link to its
 * text, an image to its alternative text).
 */
function getTextMarkdownParser(): Marked {
  if (sharedTextParser) return sharedTextParser;

  const renderer = new Renderer();
  renderer.link = function ({ tokens }) {
    return this.parser.parseInline(tokens);
  };
  renderer.image = ({ text }) => escapeHtml(text?.trim() ?? "");
  // Kept apart from the prose, which is read without it.
  renderer.code = ({ text }) => `<pre>${escapeHtml(text)}</pre>\n`;
  renderer.html = () => "";
  // A line break parts two words.
  renderer.br = () => " ";
  renderer.checkbox = ({ checked }) => (checked ? "[x] " : "[ ] ");

  sharedTextParser = new Marked({ gfm: true, breaks: false, renderer });
  return sharedTextParser;
}

const plainTextMemo = new Map<string, string>();
const PLAIN_TEXT_MEMO_MAX = 2_000;
/** The most characters the memo holds, keys and texts together: a key is a
 *  whole source, and a diagnosis is thousands of characters. */
const PLAIN_TEXT_MEMO_MAX_CHARS = 2_000_000;
let plainTextMemoChars = 0;

/**
 * Reduces untrusted Markdown to one line of plain text: the words that the
 * rendered Markdown shows, without marks, addresses, tags or code blocks.
 * A text that is only a code block is its code, and a source that renders
 * no text (a lone rule or bullet) is returned as it is, so a name made from
 * it is never empty.
 *
 * @param source - The Markdown.
 * @param opts - `inline` reads the source as one line, as an inline
 *   `<aqua-markdown>` does: block marks (`#`, `-`, `1.`) then stay text.
 * @returns The plain text on one line.
 */
export function renderMarkdownText(
  source: string,
  opts?: { inline?: boolean },
): string {
  const text = source ?? "";
  const key = `${opts?.inline ? "i" : "b"}:${text}`;
  const known = plainTextMemo.get(key);
  if (known !== undefined) return known;

  const parser = getTextMarkdownParser();
  const rawHtml = opts?.inline
    ? parser.parseInline(text, { async: false })
    : parser.parse(text, { async: false });
  // A template is inert: its content loads and runs nothing.
  const holder = document.createElement("template");
  setElementInnerHtml(
    holder,
    getMarkdownSanitizer().sanitize(typeof rawHtml === "string" ? rawHtml : ""),
  );
  const collapse = (value: string): string => value.replace(/\s+/g, " ").trim();
  // The prose without its code blocks; a text that is only code is its
  // code; a source that renders nothing is kept.
  const content = holder.content;
  const withCode = collapse(content.textContent ?? "");
  for (const block of content.querySelectorAll("pre")) block.remove();
  const plain =
    collapse(content.textContent ?? "") || withCode || collapse(text);

  plainTextMemoChars += key.length + plain.length;
  if (
    plainTextMemo.size >= PLAIN_TEXT_MEMO_MAX ||
    plainTextMemoChars > PLAIN_TEXT_MEMO_MAX_CHARS
  ) {
    plainTextMemo.clear();
    plainTextMemoChars = key.length + plain.length;
  }
  plainTextMemo.set(key, plain);
  return plain;
}

/** Parses and sanitizes untrusted Markdown to a `SafeHtml` value. */
export function renderSafeMarkdown(
  source: string,
  opts?: { inline?: boolean },
): SafeHtml {
  const parser = getSharedMarkdownParser();
  const text = source ?? "";
  const rawHtml = opts?.inline
    ? parser.parseInline(text, { async: false })
    : parser.parse(text, { async: false });
  return getMarkdownSanitizer().sanitize(
    typeof rawHtml === "string" ? rawHtml : "",
  );
}
