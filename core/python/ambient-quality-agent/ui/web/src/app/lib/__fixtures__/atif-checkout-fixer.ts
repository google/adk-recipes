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

// The design's sample run as the agent stores and sends it: the JSON is built
// from its producer files by the real ingestion path
// (`tools/mock_atif_fixture.py`), checked by `tools/test_mock_aqa.py`, and
// served by `make demo`'s mock. Synthetic content.

import type { TrajectoryBundle } from "../aqua-types";
import fixture from "./atif-checkout-fixer.json";

export const CHECKOUT_FIXER_BUNDLE: TrajectoryBundle =
  fixture.trajectory_bundle;

export const CHECKOUT_FIXER_ATIF: Record<string, unknown> =
  fixture.trajectory_bundle.atif;

function findSha(location: string): string {
  const entry = fixture.trajectory_bundle.attachments.find(
    (a) => a.location === location,
  );
  if (!entry) throw new Error(`no attachment at ${location}`);
  return entry.sha256;
}

/** The stored screenshot, listed for the step's `message` part. */
export const IMAGE_SHA = findSha("steps[1].message[1]");
