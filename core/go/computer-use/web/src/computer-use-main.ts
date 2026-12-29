// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Dedicated entrypoint for `computer-use.html` (#/hud and #/overlay).
// Mounts only ADK Computer Use's standalone HUD/overlay shell with zero extra chrome.
import { mount } from "svelte";
import ComputerUseStandalone from "./lib/ComputerUseStandalone.svelte";

const target = document.getElementById("adkcu-app");
if (!target) {
  throw new Error("Missing #adkcu-app mount element");
}

const root = mount(ComputerUseStandalone, { target });

export default root;
