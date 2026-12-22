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

/** The rows of `/api/daily` that the pass rate tile of Overview reads. */
export interface DailyApiResponse {
  days: Array<{
    day: string;
    trajectories_eval_passed: number;
    trajectories_eval_failed: number;
    estimated_trajectories_eval_passed?: number;
    estimated_trajectories_eval_failed?: number;
  }>;
}

/**
 * The pass rate the first tile prints: over the days with evaluated trajectories among the
 * last three UTC days, or the newest such day; from the estimates for all
 * trajectories when those days and the 14 days before them have some,
 * otherwise from the sample.
 */
export function resolvePassRateNow(
  days: DailyApiResponse["days"],
): number | null {
  const dayMs = 86_400_000;
  const key = (time: number) => new Date(time).toISOString().slice(0, 10);
  // One read of the clock: every day key is taken from the same instant.
  const nowMs = Date.now();
  const today = key(nowMs);
  const results = days
    .filter(
      (d) =>
        d.day <= today &&
        d.day >= key(nowMs - 30 * dayMs) &&
        d.trajectories_eval_passed + d.trajectories_eval_failed > 0,
    )
    .sort((a, b) => a.day.localeCompare(b.day));
  const newest = results.at(-1);
  if (!newest) return null;
  const recent = results.filter((d) => d.day >= key(nowMs - 2 * dayMs));
  const now = recent.length > 0 ? recent : [newest];
  const nowStart = Date.parse(
    `${recent.length > 0 ? key(nowMs - 2 * dayMs) : newest.day}T00:00:00Z`,
  );
  const before = results.filter(
    (d) => d.day >= key(nowStart - 14 * dayMs) && d.day < key(nowStart),
  );
  const estimatedOf = (d: DailyApiResponse["days"][number]) =>
    (d.estimated_trajectories_eval_passed ?? 0) +
    (d.estimated_trajectories_eval_failed ?? 0);
  const estimated =
    now.some((d) => estimatedOf(d) > 0) &&
    (before.length === 0 || before.some((d) => estimatedOf(d) > 0));
  let passed = 0;
  let total = 0;
  for (const d of estimated ? now.filter((x) => estimatedOf(x) > 0) : now) {
    passed += estimated
      ? (d.estimated_trajectories_eval_passed ?? 0)
      : d.trajectories_eval_passed;
    total += estimated
      ? estimatedOf(d)
      : d.trajectories_eval_passed + d.trajectories_eval_failed;
  }
  return total > 0 ? passed / total : null;
}
