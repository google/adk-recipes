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

import type { InvestigationListItem } from "../aqua-types";

/**
 * Builds a row of the list of investigations for a unit test: a scheduled
 * investigation that finished on Dec 4, 2026 after two minutes, with the
 * window 6 AM to 12 PM UTC, no metric result and no counters.
 *
 * @param overrides - The fields a test sets; each replaces the default.
 * @returns A complete `InvestigationListItem`.
 */
export function buildInvestigation(
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return {
    investigation_id: "inv-1",
    observed_agent_key: "checkout-agent",
    trigger_type: "scheduled",
    created_at: "2026-12-04T12:00:00Z",
    finished_at: "2026-12-04T12:02:00Z",
    status: "done",
    window_start: "2026-12-04T06:00:00Z",
    window_end: "2026-12-04T12:00:00Z",
    elapsed_seconds: 120,
    metrics_passed: 0,
    metrics_failed: 0,
    metrics_errored: 0,
    error: null,
    ...overrides,
  };
}
