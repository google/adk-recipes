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
import { buildTaskList, isTerminalTaskStatus } from "../horizon-tasks";

describe("horizon-tasks", () => {
  it("identifies terminal task statuses", () => {
    expect(isTerminalTaskStatus("completed")).toBe(true);
    expect(isTerminalTaskStatus("failed")).toBe(true);
    expect(isTerminalTaskStatus("canceled")).toBe(true);
    expect(isTerminalTaskStatus("rejected")).toBe(true);
    expect(isTerminalTaskStatus("working")).toBe(false);
    expect(isTerminalTaskStatus("input-required")).toBe(false);
  });

  it("merges stored server task ids with locally recorded tasks", () => {
    const merged = buildTaskList(
      "ctx-1",
      [{ id: "t-local", status: "working", isActive: true }],
      [{ context_id: "ctx-1", task_ids: ["t-1", "t-2"], updated_at: "" }],
    );
    expect(merged.map((t) => t.id)).toEqual(["t-1", "t-2", "t-local"]);
  });
});
