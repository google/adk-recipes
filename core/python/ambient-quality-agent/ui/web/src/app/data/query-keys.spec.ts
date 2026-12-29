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
import { buildAgentScope } from "../lib/aqua-types";
import {
  buildInFlightKey,
  buildInsightKey,
  buildInsightSearchKey,
  buildInvestigationInsightsDailyKey,
  buildInvestigationInsightsKey,
  buildInvestigationsPageKey,
  buildMetricTrendKey,
  buildMetricTrendPrefix,
  buildNewestDoneKey,
  buildOpenInsightsKey,
  buildResolvedCountKey,
  buildResolvedInsightsKey,
} from "./query-keys";

const SCOPE = buildAgentScope("alpha");

describe("query keys", () => {
  it("keys every read of investigations under the investigations prefix", () => {
    expect(buildInvestigationsPageKey(SCOPE)).toEqual([
      "aqua",
      "agent",
      "alpha",
      "investigations",
      "page",
      1,
      25,
      "all",
      null,
    ]);
    // Page, size, statuses and day each give a key of their own.
    expect(
      buildInvestigationsPageKey(SCOPE, {
        page: 3,
        pageSize: 50,
        status: ["failed", "cancelled"],
        day: "2026-12-04",
      }),
    ).toEqual([
      "aqua",
      "agent",
      "alpha",
      "investigations",
      "page",
      3,
      50,
      "failed,cancelled",
      "2026-12-04",
    ]);
    expect(buildInvestigationsPageKey(SCOPE, { status: [] }).at(-2)).toBe(
      "all",
    );
    expect(buildInFlightKey(SCOPE)).toEqual([
      "aqua",
      "agent",
      "alpha",
      "investigations",
      "in-flight",
    ]);
    expect(buildNewestDoneKey(buildAgentScope(undefined))).toEqual([
      "aqua",
      "agent",
      null,
      "investigations",
      "newest-done",
    ]);
  });

  it("keys every list of insights under the insights prefix, and one insight under its own", () => {
    const lists = [
      buildOpenInsightsKey(SCOPE),
      buildResolvedCountKey(SCOPE),
      buildInvestigationInsightsKey(SCOPE, "inv-1"),
      buildInvestigationInsightsDailyKey(SCOPE, "inv-1"),
      buildResolvedInsightsKey(SCOPE),
      buildInsightSearchKey(SCOPE, "timeout"),
      buildInsightSearchKey(SCOPE, "timeout", false),
    ];
    expect(lists.map((key) => key.slice(3))).toEqual([
      ["insights", "open"],
      ["insights", "resolved-count"],
      ["insights", "investigation", "inv-1"],
      ["insights", "investigation-daily", "inv-1"],
      ["insights", "resolved"],
      ["insights", "search", "timeout", null],
      ["insights", "search", "timeout", false],
    ]);
    // No two builders give the same key.
    expect(new Set(lists.map((key) => JSON.stringify(key))).size).toBe(
      lists.length,
    );
    expect(buildInsightKey(SCOPE, "ins-1")).toEqual([
      "aqua",
      "agent",
      "alpha",
      "insight",
      "ins-1",
    ]);
  });

  it("keys the metric trend outside the investigations prefix, by day", () => {
    // The poll of investigations in flight invalidates
    // [..., "investigations"]; this key does not start with it.
    expect(buildMetricTrendKey(SCOPE, "2026-12-04")).toEqual([
      "aqua",
      "agent",
      "alpha",
      "investigation",
      "metric-trend",
      "2026-12-04",
    ]);
    expect(buildMetricTrendKey(SCOPE, null).at(-1)).toBeNull();
    // The command palette collects the trends of every day by this prefix.
    expect(buildMetricTrendKey(SCOPE, "2026-12-04").slice(0, -1)).toEqual([
      ...buildMetricTrendPrefix(SCOPE),
    ]);
    expect(buildMetricTrendKey(SCOPE, "2026-12-04")).not.toContain(
      "investigations",
    );
  });
});
