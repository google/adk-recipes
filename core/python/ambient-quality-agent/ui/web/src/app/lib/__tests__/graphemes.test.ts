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
import {
  buildConversationTitle,
  listConversations,
  rememberConversation,
  resetConversationsForTest,
} from "../aqua-conversations";
import { sliceGraphemes } from "../graphemes";

const FAMILY = "👨‍👩‍👧‍👦"; // one grapheme, 11 UTF-16 units

describe("sliceGraphemes", () => {
  it("returns short text unchanged", () => {
    expect(sliceGraphemes("hello", 80)).toBe("hello");
  });

  it("cuts plain text at the limit", () => {
    expect(sliceGraphemes("abcdef", 3)).toBe("abc");
  });

  it("drops a surrogate pair that would straddle the limit", () => {
    expect(sliceGraphemes("ab😀", 3)).toBe("ab");
  });

  it("drops a whole ZWJ sequence rather than part of it", () => {
    expect(sliceGraphemes(`${FAMILY}${FAMILY}`, 15)).toBe(FAMILY);
  });

  it("keeps a base letter together with its combining marks", () => {
    expect(sliceGraphemes("ae\u0301", 2)).toBe("a");
  });
});

describe("conversation titles from the first message", () => {
  it("does not end on half an emoji", () => {
    resetConversationsForTest();
    rememberConversation("c1", `${"a".repeat(56)}${FAMILY}`);
    expect(listConversations()[0].title).toBe(`${"a".repeat(56)}…`);
  });

  it("puts the message on one line", () => {
    expect(buildConversationTitle("  why did\n  it\tfail?  ")).toBe(
      "why did it fail?",
    );
  });

  it("keeps a message of 60 units whole and shortens a longer one", () => {
    expect(buildConversationTitle("a".repeat(60))).toBe("a".repeat(60));
    expect(buildConversationTitle("a".repeat(61))).toBe(`${"a".repeat(57)}…`);
  });

  it("builds nothing from a missing or blank message", () => {
    expect(buildConversationTitle(undefined)).toBe("");
    expect(buildConversationTitle(null)).toBe("");
    expect(buildConversationTitle("   ")).toBe("");
  });
});
