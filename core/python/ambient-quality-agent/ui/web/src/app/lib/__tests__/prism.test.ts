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
import { PRISM_CHAR_LIMIT, Prism, resolvePrismLanguage } from "../prism";

describe("resolvePrismLanguage", () => {
  it("resolves an alias to the name Prism knows, in any case", () => {
    expect(resolvePrismLanguage("py")).toBe("python");
    expect(resolvePrismLanguage("TSX")).toBe("typescript");
    expect(resolvePrismLanguage(" sh ")).toBe("bash");
    expect(resolvePrismLanguage("jsonc")).toBe("json");
    expect(resolvePrismLanguage("html")).toBe("markup");
  });

  it("reads the first word of the info string of a fence", () => {
    expect(resolvePrismLanguage("ts title=example.ts")).toBe("typescript");
  });

  it("keeps a language without an alias, and names no language text", () => {
    expect(resolvePrismLanguage("Rust")).toBe("rust");
    expect(resolvePrismLanguage("")).toBe("text");
    expect(resolvePrismLanguage("   ")).toBe("text");
    expect(resolvePrismLanguage(undefined)).toBe("text");
    expect(resolvePrismLanguage(null)).toBe("text");
  });

  it("resolves the languages this build loads to a grammar", () => {
    for (const alias of ["py", "ts", "js", "sh", "json", "yml", "sql", "md"]) {
      expect(Prism.languages[resolvePrismLanguage(alias)], alias).toBeDefined();
    }
    expect(PRISM_CHAR_LIMIT).toBe(150_000);
  });
});
