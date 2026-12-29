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
import { Injectable, type Provider } from "@angular/core";

/** The query Angular Material reads to decide whether its animations run. */
const REDUCED_MOTION_QUERY = "(prefers-reduced-motion)";

/**
 * Media matcher that answers "no" when Angular Material asks whether the
 * system prefers reduced motion. Every other query passes through.
 *
 * With that preference set, Material switches its animations off in script:
 * an overlay then appears and disappears at once, so its fade goes with its
 * movement. The design system keeps fades under reduced motion and stops only
 * movement. The stylesheet does that (styles/_accessibility.scss), so Material
 * keeps its animations on and CSS decides what plays.
 */
@Injectable()
class FadePreservingMediaMatcher extends MediaMatcher {
  override matchMedia(query: string): MediaQueryList {
    return super.matchMedia(query === REDUCED_MOTION_QUERY ? "not all" : query);
  }
}

/**
 * Builds the provider that keeps Material's fades under reduced motion.
 *
 * @returns The provider for the application config.
 */
export function provideReducedMotionFades(): Provider {
  return { provide: MediaMatcher, useClass: FadePreservingMediaMatcher };
}
