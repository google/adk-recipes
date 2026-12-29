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

import { signal } from "@angular/core";

const pendingDismissedIds = signal<ReadonlySet<string>>(new Set());

/**
 * The insights whose dismissal waits for its undo. Every page that lists
 * open insights leaves them out of its rows and its counts, so a dismissed
 * insight is gone from the Overview as from the Insights list.
 */
export const pendingDismissedInsightIds = pendingDismissedIds.asReadonly();

export function markInsightPendingDismiss(insightId: string): void {
  pendingDismissedIds.update((prev) => new Set([...prev, insightId]));
}

export function clearInsightPendingDismiss(insightId: string): void {
  pendingDismissedIds.update((prev) => {
    if (!prev.has(insightId)) return prev;
    const next = new Set(prev);
    next.delete(insightId);
    return next;
  });
}

/** Empties the set between tests. */
export function resetPendingDismissedInsights(): void {
  pendingDismissedIds.set(new Set());
}
