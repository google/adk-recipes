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

import Prism from "prismjs";

// Prism language grammars attach themselves to the global `Prism` namespace.
// Ensuring `globalThis.Prism` is populated in a dedicated module guarantees
// deterministic evaluation order before any grammar module loads in production
// esbuild chunks.
(globalThis as Record<string, unknown>)["Prism"] = Prism;

export default Prism;
