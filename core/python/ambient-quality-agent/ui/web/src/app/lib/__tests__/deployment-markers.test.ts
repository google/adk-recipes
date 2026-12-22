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
import {
  type ChartDeployment,
  buildBucketDeploymentFields,
  buildDeploymentReadoutBadge,
  buildDeploymentTopLane,
  describeBucketDeployments,
  formatClusterLabel,
  formatDeploymentTableCell,
  formatDeploymentTimeUtc,
  formatRevisionFull,
  formatRevisionShort,
  groupDeploymentsByDay,
} from "../deployment-markers";

function makeBuckets(
  count: number,
  deploysByIndex: Record<number, ChartDeployment[]>,
): Array<{ deployments?: ChartDeployment[] }> {
  return Array.from({ length: count }, (_, idx) => ({
    deployments: deploysByIndex[idx],
  }));
}

describe("deployment-markers", () => {
  it("formats UTC times for daily and weekly granularities", () => {
    expect(formatDeploymentTimeUtc("2026-12-04T17:12:00Z", false)).toBe(
      "5:12 PM UTC",
    );
    expect(formatDeploymentTimeUtc("2026-12-04T17:12:00Z", true)).toBe(
      "Dec 4, 5:12 PM UTC",
    );
    expect(formatDeploymentTimeUtc("not-a-date", false)).toBe("");
  });

  it("formats numeric, semver, SHA, and unnamed revisions cleanly", () => {
    expect(formatRevisionShort("14")).toBe("r14");
    expect(formatRevisionShort("v2.14.0")).toBe("v2.14.0");
    expect(formatRevisionShort("8f3c2a1b9e")).toBe("8f3c2a1…");
    expect(formatRevisionShort(null)).toBe("");

    expect(formatRevisionFull("14")).toBe("revision 14");
    expect(formatRevisionFull("v2.14.0")).toBe("v2.14.0");
    expect(formatRevisionFull(null)).toBe("Agent deployed");
  });

  it("formats multi-deploy clusters as clean ranges or deploy counts without +1", () => {
    expect(
      formatClusterLabel(
        [
          { deployed_at: "2026-12-03T18:10:00Z", revision: "13" },
          { deployed_at: "2026-12-04T11:20:00Z", revision: "14" },
          { deployed_at: "2026-12-04T17:45:00Z", revision: "15" },
        ],
        false,
      ),
    ).toBe("r13–15");
    expect(
      formatClusterLabel(
        [
          { deployed_at: "2026-12-03T18:10:00Z", revision: "a41b9e0" },
          { deployed_at: "2026-12-04T11:20:00Z", revision: "8f3c2a1" },
        ],
        false,
      ),
    ).toBe("2 deployments");
  });

  it("shows inline ID + time on spacious charts with up to 3 well-separated deploys", () => {
    const buckets = makeBuckets(31, {
      10: [{ deployed_at: "2026-11-17T15:42:00Z", revision: "13" }],
      27: [{ deployed_at: "2026-12-04T17:12:00Z", revision: "14" }],
    });
    const layout = buildDeploymentTopLane(buckets, 1080, false);
    expect(layout.showRestingLines).toBe(true);
    expect(layout.hasInlineLabels).toBe(true);
    expect(layout.clusters.map((c) => c.label)).toEqual([
      "r13 · 3:42 PM",
      "r14 · 5:12 PM",
    ]);
    expect(layout.clusters.every((c) => !c.hasBar)).toBe(true);
  });

  it("keeps a label inside the plot and leaves out one that would reach the next", () => {
    // The newest column: a label centered on it would leave the plot.
    const edge = makeBuckets(31, {
      30: [
        { deployed_at: "2026-12-07T10:00:00Z", revision: "116" },
        { deployed_at: "2026-12-07T15:00:00Z", revision: "118" },
      ],
    });
    const atEdge = buildDeploymentTopLane(edge, 286, false).clusters[0];
    expect(atEdge?.label).toBe("r116–118");
    expect(atEdge?.labelX ?? 0).toBeLessThan(atEdge?.centerX ?? 0);
    expect((atEdge?.labelX ?? 0) + (8 * 7.6 + 2) / 2).toBeLessThanOrEqual(286);

    // Two columns 77px apart whose labels are 101px wide: the older label
    // is left out, and the card of its column names its deployments.
    const pair = (revision: string) => [
      { deployed_at: "2026-12-01T10:00:00Z", revision: `${revision}a` },
      { deployed_at: "2026-12-01T15:00:00Z", revision: `${revision}b` },
    ];
    const near = makeBuckets(31, { 10: pair("x"), 12: pair("y") });
    const labels = buildDeploymentTopLane(near, 1200, false).clusters.map(
      (c) => c.label,
    );
    expect(labels).toEqual(["", "2 deployments"]);
  });

  it("drops the time from labels that would overlap their neighbor", () => {
    // 30 days in 1,080px: columns 36px wide. Two deployments two days apart
    // are 72px apart: no cluster, and less than a label with its time.
    const buckets = makeBuckets(30, {
      10: [{ deployed_at: "2026-11-17T15:42:00Z", revision: "13" }],
      12: [{ deployed_at: "2026-11-19T17:12:00Z", revision: "14" }],
    });
    const layout = buildDeploymentTopLane(buckets, 1080, false);
    expect(layout.clusters.map((c) => c.label)).toEqual(["r13", "r14"]);
  });

  it("merges adjacent deployed columns into one connected span label", () => {
    const buckets = makeBuckets(31, {
      10: [{ deployed_at: "2026-11-17T15:42:00Z", revision: "11" }],
      26: [{ deployed_at: "2026-12-03T18:10:00Z", revision: "13" }],
      27: [
        { deployed_at: "2026-12-04T11:20:00Z", revision: "14" },
        { deployed_at: "2026-12-04T17:45:00Z", revision: "15" },
      ],
    });
    const layout = buildDeploymentTopLane(buckets, 540, false);
    expect(layout.showRestingLines).toBe(true);
    expect(layout.clusters).toHaveLength(2);
    expect(layout.clusters[0]).toMatchObject({
      indices: [10],
      label: "r11",
      hasBar: false,
    });
    expect(layout.clusters[1]).toMatchObject({
      indices: [26, 27],
      label: "r13–15",
      hasBar: true,
    });
    expect(layout.clusters[1].rightX).toBeGreaterThan(layout.clusters[1].leftX);
  });

  it("suppresses resting drop-lines and inline labels above 25% marked buckets", () => {
    // 7 of 13 weekly buckets (> 25%): dots stay, resting lines and inline labels step back.
    const weeklyBuckets = makeBuckets(13, {
      0: [{ deployed_at: "2026-09-10T14:20:00Z", revision: "7" }],
      2: [{ deployed_at: "2026-09-22T16:05:00Z", revision: "8" }],
      4: [{ deployed_at: "2026-10-06T09:15:00Z", revision: "10" }],
      6: [{ deployed_at: "2026-10-20T18:10:00Z", revision: "11" }],
      7: [{ deployed_at: "2026-10-27T10:30:00Z", revision: "12" }],
      10: [{ deployed_at: "2026-11-17T15:42:00Z", revision: "13" }],
      12: [{ deployed_at: "2026-12-04T17:12:00Z", revision: "14" }],
    });
    const layout = buildDeploymentTopLane(weeklyBuckets, 1080, true);
    expect(layout.showRestingLines).toBe(false);
    expect(layout.hasInlineLabels).toBe(false);
    expect(layout.deployedIndices).toHaveLength(7);
  });

  it("builds readout badges, accessible descriptions, and table cells with exact UTC times", () => {
    const single: ChartDeployment[] = [
      { deployed_at: "2026-12-04T17:12:00Z", revision: "14" },
    ];
    expect(buildDeploymentReadoutBadge(single, false)).toEqual({
      label: "revision 14",
      detail: "5:12 PM UTC",
    });
    expect(describeBucketDeployments(single, false)).toBe(
      "Deployed revision 14 at 5:12 PM UTC",
    );
    expect(formatDeploymentTableCell(single, false)).toBe(
      "revision 14 (5:12 PM UTC)",
    );

    const multi: ChartDeployment[] = [
      { deployed_at: "2026-12-04T11:20:00Z", revision: "14" },
      { deployed_at: "2026-12-04T17:45:00Z", revision: "15" },
    ];
    expect(buildDeploymentReadoutBadge(multi, false)).toEqual({
      label: "2 deployments (revisions 14–15)",
    });
    expect(formatDeploymentTableCell(multi, false)).toBe(
      "revision 15 (5:45 PM UTC), revision 14 (11:20 AM UTC)",
    );
    expect(formatDeploymentTableCell(multi, true)).toBe(
      "revision 15 (Dec 4, 5:45 PM UTC), revision 14 (Dec 4, 11:20 AM UTC)",
    );
  });

  it("groups the deployments of a span by UTC day, oldest first", () => {
    const late = { deployed_at: "2026-12-04T17:12:00Z", revision: "15" };
    const early = { deployed_at: "2026-12-04T09:00:00Z", revision: "14" };
    const lastDay = { deployed_at: "2026-12-05T23:59:59Z", revision: "16" };
    const byDay = groupDeploymentsByDay(
      [
        late,
        early,
        lastDay,
        // Outside the span on either side, and a time that names no day.
        { deployed_at: "2026-12-02T23:59:59Z", revision: "12" },
        { deployed_at: "2026-12-06T00:00:00Z", revision: "17" },
        { deployed_at: "not-a-date", revision: "18" },
      ],
      "2026-12-03",
      "2026-12-05",
    );

    expect([...byDay.keys()]).toEqual(["2026-12-04", "2026-12-05"]);
    expect(byDay.get("2026-12-04")).toEqual([early, late]);
    expect(byDay.get("2026-12-05")).toEqual([lastDay]);
    expect(groupDeploymentsByDay([], "2026-12-03", "2026-12-05").size).toBe(0);
  });

  it("builds the marker fields of a bucket, and none without a deployment", () => {
    const deployments: ChartDeployment[] = [
      { deployed_at: "2026-12-04T17:12:00Z", revision: "14" },
    ];

    expect(buildBucketDeploymentFields([], false)).toEqual({});
    expect(buildBucketDeploymentFields(deployments, false)).toEqual({
      deployments,
      badge: buildDeploymentReadoutBadge(deployments, false),
      ariaDetail: describeBucketDeployments(deployments, false),
      hasMarker: true,
    });
    // A week names the day of its deployment.
    expect(buildBucketDeploymentFields(deployments, true)).toMatchObject({
      badge: { label: "revision 14", detail: "Dec 4, 5:12 PM UTC" },
      ariaDetail: "Deployed revision 14 at Dec 4, 5:12 PM UTC",
    });
    // The fields spread into a bucket without a key of their own.
    expect(
      Object.keys({
        key: "2026-12-04",
        ...buildBucketDeploymentFields([], true),
      }),
    ).toEqual(["key"]);
  });
});
