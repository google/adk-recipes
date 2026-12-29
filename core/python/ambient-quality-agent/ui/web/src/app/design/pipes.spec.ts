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
import { AquaDatePipe, AquaNumberPipe } from "./pipes";

describe("design pipes", () => {
  it("transforms dates via AquaDatePipe", () => {
    const pipe = new AquaDatePipe();
    expect(pipe.transform(null)).toBe("—");
    expect(pipe.transform("2025-12-03T19:00:00Z", "short")).toContain("2025");
  });

  it("transforms numbers via AquaNumberPipe", () => {
    const pipe = new AquaNumberPipe();
    expect(pipe.transform(12425)).toBe("12,425");
    expect(pipe.transform(0.86, "percent")).toBe("86%");
    expect(pipe.transform(null)).toBe("—");
  });
});
