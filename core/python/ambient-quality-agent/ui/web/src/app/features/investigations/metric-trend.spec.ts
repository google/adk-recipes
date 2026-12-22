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
import { buildInvestigation as buildInvestigationItem } from "../../lib/__fixtures__/investigations";
import type { InvestigationListItem } from "../../lib/aqua-types";
import {
  buildMetricTrends,
  buildMetricTrendWindow,
  METRIC_TREND_DAYS,
} from "./metric-trend";

function buildInvestigation(
  windowEnd: string,
  metrics: Record<string, [passed: number, failed: number, errored?: number]>,
  builtIn: [passed: number, failed: number, errored: number] = [0, 0, 0],
): InvestigationListItem {
  return buildInvestigationItem({
    investigation_id: `inv-${windowEnd}`,
    observed_agent_key: "agent",
    created_at: windowEnd,
    finished_at: windowEnd,
    window_start: undefined,
    window_end: windowEnd,
    elapsed_seconds: 60,
    metrics_passed: builtIn[0],
    metrics_failed: builtIn[1],
    metrics_errored: builtIn[2],
    summary: {
      metrics_by_name: Object.fromEntries(
        Object.entries(metrics).map(([name, [passed, failed, errored]]) => [
          name,
          { passed, failed, errored: errored ?? 0 },
        ]),
      ),
    },
  });
}

describe("The line of a metric over the last days", () => {
  it("reads the 14 UTC days that end on the day of the investigation", () => {
    expect(METRIC_TREND_DAYS).toBe(14);
    expect(buildMetricTrendWindow("2026-12-10")).toEqual({
      start: "2026-11-27T00:00:00.000Z",
      end: "2026-12-10T23:59:59.999999Z",
    });
    expect(buildMetricTrendWindow("not a day")).toBeNull();
  });

  it("sums the investigations of a day, and has the fail rate of the metrics table", () => {
    const trends = buildMetricTrends(
      [
        // Two investigations on Dec 9: 2 of 10 and 6 of 10 fail, with one
        // error among them, so 8 of 20.
        buildInvestigation("2026-12-09T06:00:00Z", { cites: [8, 2] }),
        buildInvestigation("2026-12-09T18:00:00Z", { cites: [3, 6, 1] }),
        buildInvestigation("2026-12-10T06:00:00Z", { cites: [9, 1] }),
        // A day before the line starts is not part of it.
        buildInvestigation("2026-11-26T06:00:00Z", { cites: [0, 10] }),
      ],
      "2026-12-10",
    );

    const cites = trends.byName.get("cites");
    expect(cites?.values).toEqual([
      ...Array.from({ length: 12 }, () => null),
      0.4,
      0.1,
    ]);
    expect(cites?.label).toBe(
      "Last 14 days: highest 40% on Dec 9, latest 10% on Dec 10",
    );
    expect(cites?.datatip.sections?.[0]?.rows).toEqual([
      { label: "Highest", value: "40% on Dec 9" },
      { label: "Latest", value: "10% on Dec 10" },
    ]);
  });

  it("has no line for a metric measured on one day, and one for the built-in evaluation from its tallies", () => {
    const trends = buildMetricTrends(
      [
        buildInvestigation(
          "2026-12-08T06:00:00Z",
          { polite: [5, 5] },
          [30, 10, 0],
        ),
        buildInvestigation("2026-12-10T06:00:00Z", {}, [36, 4, 0]),
        // An investigation without evaluations adds no day.
        buildInvestigation("2026-12-09T06:00:00Z", {}),
      ],
      "2026-12-10",
    );

    expect(trends.byName.has("polite")).toBe(false);
    expect(trends.builtIn?.values.slice(-3)).toEqual([0.25, null, 0.1]);
    expect(buildMetricTrends([], "not a day")).toEqual({
      byName: new Map(),
      builtIn: null,
    });
  });
});
