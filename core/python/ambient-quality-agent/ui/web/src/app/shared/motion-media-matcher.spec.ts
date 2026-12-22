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

import { MediaMatcher } from "@angular/cdk/layout";
import { TestBed } from "@angular/core/testing";
import { afterEach, describe, expect, it, vi } from "vitest";
import { provideReducedMotionFades } from "./motion-media-matcher";

describe("provideReducedMotionFades", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("answers no to Material's reduced-motion query and passes every other query through", () => {
    const asked: string[] = [];
    vi.spyOn(window, "matchMedia").mockImplementation((query: string) => {
      asked.push(query);
      // The system prefers reduced motion, and every real query matches.
      return { matches: query !== "not all", media: query } as MediaQueryList;
    });
    TestBed.configureTestingModule({
      providers: [provideReducedMotionFades()],
    });
    const matcher = TestBed.inject(MediaMatcher);

    expect(matcher.matchMedia("(prefers-reduced-motion)").matches).toBe(false);
    expect(matcher.matchMedia("(max-width: 599px)").matches).toBe(true);
    expect(matcher.matchMedia("(prefers-reduced-motion: reduce)").matches).toBe(
      true,
    );
    expect(asked).toEqual([
      "not all",
      "(max-width: 599px)",
      "(prefers-reduced-motion: reduce)",
    ]);
  });
});
