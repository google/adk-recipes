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

import { listTaskIds } from "./aqua-conversations";
import type { StoredContext } from "./lha-contexts";

export interface HorizonTaskSummary {
  id: string;
  status:
    | "submitted"
    | "working"
    | "input-required"
    | "completed"
    | "canceled"
    | "failed"
    | "rejected"
    | "auth-required"
    | "unknown";
  isActive: boolean;
}

const TERMINAL_STATES: ReadonlySet<HorizonTaskSummary["status"]> = new Set([
  "completed",
  "canceled",
  "failed",
  "rejected",
]);

export function isTerminalTaskStatus(
  status: HorizonTaskSummary["status"],
): boolean {
  return TERMINAL_STATES.has(status);
}

/** Returns the tasks recorded in browser storage for a chat, oldest first. */
export function listRecordedTasks(contextId: string): HorizonTaskSummary[] {
  return listTaskIds(contextId).map((id) => ({
    id,
    status: "completed" as const,
    isActive: false,
  }));
}

/**
 * Builds a chat's task list, oldest first, from the tasks this browser
 * recorded and the ids `/lha/contexts` reports for it.
 */
export function buildTaskList(
  contextId: string,
  recorded: HorizonTaskSummary[],
  contexts: readonly StoredContext[] | undefined,
): HorizonTaskSummary[] {
  const stored =
    contexts?.find((c) => c.context_id === contextId)?.task_ids ?? [];
  const recordedIds = new Set(recorded.map((t) => t.id));
  if (stored.every((id) => recordedIds.has(id))) return recorded;
  const storedIds = new Set(stored);
  return [
    ...stored.map((id) => ({
      id,
      status: "completed" as const,
      isActive: false,
    })),
    ...recorded.filter((t) => !storedIds.has(t.id)),
  ];
}
