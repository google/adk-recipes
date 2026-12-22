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

import { renderMarkdownText } from "./markdown-renderer";

const BOLD_PREFIX = /^\*\*([^*]+)\*\*(?::\s*|\s*)(.*)$/s;

export function extractHeading(
  text: string,
): { heading: string; rest: string } | null {
  const m = BOLD_PREFIX.exec(text.trim());
  if (!m) return null;
  return { heading: m[1], rest: m[2] };
}

/**
 * Reduces markdown to one line of plain text, for text that cannot hold
 * markup: a tooltip, an accessible name, a caption, the text of a dialog.
 * The words are those that the rendered markdown shows; fenced code blocks
 * are dropped, since one line has no room for them.
 *
 * @param text - The markdown.
 * @param opts - `inline` for a text that the page renders inline (a label
 *   of an insight), where block marks stay text.
 * @returns The plain text on one line.
 */
export function stripMarkdownForSummary(
  text: string,
  opts?: { inline?: boolean },
): string {
  return renderMarkdownText(text, opts);
}
