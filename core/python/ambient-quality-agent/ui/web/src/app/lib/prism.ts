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

import Prism from "./prism-init";
import "prismjs/components/prism-clike";
import "prismjs/components/prism-javascript";
import "prismjs/components/prism-bash";
import "prismjs/components/prism-diff";
import "prismjs/components/prism-go";
import "prismjs/components/prism-json";
import "prismjs/components/prism-markdown";
import "prismjs/components/prism-python";
import "prismjs/components/prism-sql";
import "prismjs/components/prism-typescript";
import "prismjs/components/prism-yaml";

export { Prism };

/** The most characters Prism tokenizes: its patterns on a longer text
 *  block the page, so a longer text is shown without colors. */
export const PRISM_CHAR_LIMIT = 150_000;

const LANG_ALIASES: Readonly<Record<string, string>> = {
  py: "python",
  python: "python",
  ts: "typescript",
  tsx: "typescript",
  typescript: "typescript",
  js: "javascript",
  jsx: "javascript",
  javascript: "javascript",
  sh: "bash",
  shell: "bash",
  bash: "bash",
  zsh: "bash",
  json: "json",
  jsonc: "json",
  yml: "yaml",
  yaml: "yaml",
  sql: "sql",
  md: "markdown",
  markdown: "markdown",
  go: "go",
  golang: "go",
  diff: "diff",
  html: "markup",
  xml: "markup",
  svg: "markup",
  css: "css",
};

/**
 * Resolves the name of a language as an author wrote it to the name Prism
 * knows.
 *
 * @param rawLang - The language of a code block: the first word of the info
 *   string of a fence (`"ts title=x"` names `ts`), in any case.
 * @returns The Prism name of a known alias (`"py"` gives `"python"`), the
 *   word in lower case for any other language, and `"text"` for none.
 */
export function resolvePrismLanguage(
  rawLang: string | null | undefined,
): string {
  const token = (rawLang ?? "").trim().split(/\s+/)[0]?.toLowerCase() ?? "";
  if (!token) return "text";
  return LANG_ALIASES[token] ?? token;
}
