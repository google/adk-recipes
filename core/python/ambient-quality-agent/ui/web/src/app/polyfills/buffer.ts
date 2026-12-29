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

import { Buffer } from "buffer/";

// @a2a-js/sdk encodes and decodes inline file bytes with the Node `Buffer`
// global. Installing it in a side-effect module imported first in `main.ts`
// guarantees it exists before any SDK import executes.
const host = globalThis as unknown as { Buffer?: typeof Buffer };
if (typeof host.Buffer === "undefined") {
  host.Buffer = Buffer;
}
