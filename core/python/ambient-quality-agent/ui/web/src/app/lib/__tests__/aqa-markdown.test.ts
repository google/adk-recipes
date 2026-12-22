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

import { describe, expect, it } from "vitest";
import { stripMarkdownForSummary } from "../aqa-markdown";

describe("stripMarkdownForSummary", () => {
  it.each([
    [
      "**Session review:** 3 sessions evaluated.\n\n1 failed.",
      "Session review: 3 sessions evaluated. 1 failed.",
    ],
    [
      "- **Running code:**\n```python\nimport pandas as pd\n```",
      "Running code:",
    ],
    ["Intro\n```python\nx = 1", "Intro"],
    ["Before\n```\ncode\n```\nAfter", "Before After"],
    ["*italic* start", "italic start"],
    ["**bold with *em* inside** rest", "bold with em inside rest"],
    ["_x_", "x"],
    [
      "**Session review:** _Skipped (zero budget)._",
      "Session review: Skipped (zero budget).",
    ],
    ["-5 sessions failed", "-5 sessions failed"],
    ["#3 ranked cluster", "#3 ranked cluster"],
    ["*", "*"],
    ["2 * 3 * 4", "2 * 3 * 4"],
    ["call list_sessions_by_id now", "call list_sessions_by_id now"],
    ["# Heading\n- item\n* star\n> quote", "Heading item star quote"],
    ["Intro\n\n---\n\nMore", "Intro More"],
    // A source that renders no text is kept, so a name is never empty.
    ["***", "***"],
    ["Run `pytest -q` again", "Run pytest -q again"],
    // A link is its text, an image its alternative text; the address of
    // neither is printed.
    [
      "see [the policy](https://example.com/policy) and <https://example.com/x>.",
      "see the policy and https://example.com/x.",
    ],
    ["![img](https://example.com/i.png) ~~old~~ new", "img old new"],
    ["1. first\n2. second", "first second"],
    ["3.5 pts lost", "3.5 pts lost"],
    ["a[0] and f(x)", "a[0] and f(x)"],
    // The words are those that the rendered text shows.
    [
      "Write \\*Airfare\\* and 2 \\* 3, not \\_Flight\\_ or \\[x\\].",
      "Write *Airfare* and 2 * 3, not _Flight_ or [x].",
    ],
    ["Use <b>Airfare</b>, not <i>Flight</i>.", "Use Airfare, not Flight."],
    ["__Never__ book twice; ___ever___.", "Never book twice; ever."],
    ["See [the policy][1].\n\n[1]: https://example.com/p", "See the policy."],
    [
      "See [the page](https://example.com/wiki/A_(b)) first.",
      "See the page first.",
    ],
    ["+ plus item", "plus item"],
    // A hard line break parts two words; a text that is only code is its
    // code, without the fences.
    ["Book once.  \nNever twice.", "Book once. Never twice."],
    ["```\nSELECT 1\n```", "SELECT 1"],
    ["Rules\n=====\nBook once.", "Rules Book once."],
    ["Tom &amp; Jerry &lt;3", "Tom & Jerry <3"],
    [
      "| Tool | Use |\n| :-- | --: |\n| book_hotel | once |",
      "Tool Use book_hotel once",
    ],
  ])("strips %j to %j", (input, expected) => {
    expect(stripMarkdownForSummary(input)).toBe(expected);
  });

  it("reads a label as one line, as an inline row renders it", () => {
    expect(
      stripMarkdownForSummary(
        "calls `book_hotel` **twice**, see [the policy](https://example.com/p) and ~~old~~ <b>new</b> \\*x\\* | a | b |",
        { inline: true },
      ),
    ).toBe("calls book_hotel twice, see the policy and old new *x* | a | b |");
    expect(stripMarkdownForSummary("# not a heading", { inline: true })).toBe(
      "# not a heading",
    );
  });
});
