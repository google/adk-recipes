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
import { IME_COMPOSING_KEY_CODE, isImeComposing } from "@/lib/ime";

describe("isImeComposing", () => {
  it("is true while composing or for keyCode 229", () => {
    expect(
      isImeComposing(
        new KeyboardEvent("keydown", { key: "Enter", isComposing: true }),
      ),
    ).toBe(true);
    expect(
      isImeComposing(
        new KeyboardEvent("keydown", {
          key: "Enter",
          keyCode: IME_COMPOSING_KEY_CODE,
        }),
      ),
    ).toBe(true);
  });

  it("is false for a plain key press", () => {
    expect(isImeComposing(new KeyboardEvent("keydown", { key: "Enter" }))).toBe(
      false,
    );
    expect(
      isImeComposing(
        new KeyboardEvent("keydown", { key: "Escape", keyCode: 27 }),
      ),
    ).toBe(false);
  });
});
