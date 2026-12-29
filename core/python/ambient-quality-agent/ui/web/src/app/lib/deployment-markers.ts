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

/** Pure geometry and formatting helpers for agent deployment markers on line charts.
 *
 * Keeps top-lane revision labels collision-free across arbitrary plot widths
 * and deployment cadences:
 * 1. When at most 25% of buckets (and at most 6 buckets) carry deployments,
 *    resting vertical drop-lines and top-lane labels are shown.
 * 2. Neighboring deployed columns closer than `CLUSTER_GAP_PX` merge into one
 *    connected span (`r13–15` over a 1px horizontal bar joining their dots) so
 *    no dot is left orphaned beside a crowded label.
 * 3. Above that density threshold (e.g. daily CI or dense 90-day weeks),
 *    resting drop-lines and inline labels step back to clean dots and reveal
 *    a single drop-line plus exact timestamps on hover or keyboard focus.
 */

import { roundTenth } from "./chart-buckets";
import { dayKey } from "./day-buckets";
import { formatUtcClockTime, formatUtcDay } from "./formatters";

/** Minimum center-to-center distance in pixels between separate inline labels. */
const CLUSTER_GAP_PX = 56;

/** Most deployed buckets allowed before resting vertical lines step back. */
const MAX_RESTING_LINES = 6;

/** Maximum share of buckets carrying resting vertical lines. */
const MAX_RESTING_SHARE = 0.25;

/** Minimum plot width to attempt inline `r14 · 5:12 PM` timestamps at rest. */
const WIDE_PLOT_MIN_PX = 700;

/** Maximum characters kept verbatim for a non-numeric inline revision tag. */
const MAX_SHORT_REVISION_LEN = 7;

const DIGITS_RE = /^\d+$/;

/** One observed deployment marker attached to a chart bucket. */
export interface ChartDeployment {
  readonly deployed_at: string;
  readonly revision?: string | null;
}

/** Inline badge appended to the readout line for the active bucket. */
export interface ChartBadge {
  readonly label: string;
  readonly detail?: string;
}

export interface DeploymentCluster {
  /** Column indices belonging to this cluster, oldest first. */
  readonly indices: readonly number[];
  /** All deployments in the cluster, oldest first. */
  readonly deployments: readonly ChartDeployment[];
  /** Center position of the cluster in pixels inside the plot. */
  readonly centerX: number;
  /** Center position of the label: the center of the cluster, moved so
   *  that the label stays inside the plot. */
  readonly labelX: number;
  /** Leftmost dot center in pixels (for multi-column connector bars). */
  readonly leftX: number;
  /** Rightmost dot center in pixels (for multi-column connector bars). */
  readonly rightX: number;
  /** Inline top-lane label, or empty when suppressed. */
  readonly label: string;
  /** Whether to draw the 1px horizontal connector bar across the cluster's dots. */
  readonly hasBar: boolean;
}

export interface DeploymentTopLaneLayout {
  /** Whether resting vertical drop-lines and inline labels are shown. */
  readonly showRestingLines: boolean;
  /** Whether any cluster renders an inline top-lane text label. */
  readonly hasInlineLabels: boolean;
  /** Ordered clusters covering all deployed columns. */
  readonly clusters: readonly DeploymentCluster[];
  /** Deployed column indices in chronological order. */
  readonly deployedIndices: readonly number[];
}

/** Formats an ISO timestamp as `5:12 PM` in UTC, or empty when unparseable. */
export function formatDeploymentShortTimeUtc(iso: string): string {
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return "";
  const date = new Date(ms);
  return formatUtcClockTime(date.getUTCHours(), date.getUTCMinutes());
}

/**
 * Formats an ISO timestamp in UTC as `5:12 PM UTC` (daily chart) or
 * `Dec 4, 5:12 PM UTC` (weekly chart).
 */
export function formatDeploymentTimeUtc(
  iso: string,
  includeDay: boolean,
): string {
  const shortTime = formatDeploymentShortTimeUtc(iso);
  if (!shortTime) return "";
  const time = `${shortTime} UTC`;
  if (!includeDay) return time;
  const day = formatUtcDay(
    new Date(Date.parse(iso)).toISOString().slice(0, 10),
  );
  return `${day}, ${time}`;
}

/** Short inline revision label: `r14` for numeric revisions, clamped to 7 chars otherwise. */
export function formatRevisionShort(
  revision: string | null | undefined,
): string {
  const trimmed = (revision ?? "").trim();
  if (!trimmed) return "";
  if (DIGITS_RE.test(trimmed)) return `r${trimmed}`;
  if (trimmed.length <= MAX_SHORT_REVISION_LEN) return trimmed;
  return `${trimmed.slice(0, MAX_SHORT_REVISION_LEN)}…`;
}

/** Full revision label for readouts, popovers, and tables. */
export function formatRevisionFull(
  revision: string | null | undefined,
): string {
  const trimmed = (revision ?? "").trim();
  if (!trimmed) return "Agent deployed";
  return DIGITS_RE.test(trimmed) ? `revision ${trimmed}` : trimmed;
}

/** Formats 1..N deployments as one concise range or count label (never `+1`). */
export function formatClusterLabel(
  deployments: readonly ChartDeployment[],
  allowTime: boolean,
): string {
  if (deployments.length === 0) return "";
  if (deployments.length === 1) {
    const only = deployments[0];
    const rev = formatRevisionShort(only.revision);
    const hhmm = allowTime
      ? formatDeploymentShortTimeUtc(only.deployed_at)
      : "";
    if (rev && hhmm) return `${rev} · ${hhmm}`;
    return rev || hhmm;
  }
  const revisions = deployments.map((d) => (d.revision ?? "").trim());
  if (revisions.every((rev) => DIGITS_RE.test(rev))) {
    const first = revisions[0];
    const last = revisions[revisions.length - 1];
    return first === last ? `r${first}` : `r${first}–${last}`;
  }
  return `${deployments.length} deployments`;
}

/**
 * Computes the top-lane layout (clusters, optional connector bars, and
 * collision-free inline labels) for a rate chart at its measured plot width.
 */
export function buildDeploymentTopLane(
  buckets: readonly { readonly deployments?: readonly ChartDeployment[] }[],
  plotWidthPx: number,
  isWeekly: boolean,
): DeploymentTopLaneLayout {
  const n = buckets.length;
  const deployedIndices: number[] = [];
  for (let i = 0; i < n; i += 1) {
    if ((buckets[i]?.deployments?.length ?? 0) > 0) deployedIndices.push(i);
  }
  if (n === 0 || plotWidthPx <= 0 || deployedIndices.length === 0) {
    return {
      showRestingLines: false,
      hasInlineLabels: false,
      clusters: [],
      deployedIndices,
    };
  }

  const colW = plotWidthPx / n;
  const maxLines = Math.min(
    MAX_RESTING_LINES,
    Math.floor(n * MAX_RESTING_SHARE),
  );
  const showRestingLines = deployedIndices.length <= maxLines;

  // Group neighboring deployed columns closer than CLUSTER_GAP_PX.
  const rawClusters: Array<{
    indices: number[];
    deployments: ChartDeployment[];
  }> = [];
  for (const idx of deployedIndices) {
    const deps = buckets[idx]?.deployments ?? [];
    const prev = rawClusters.at(-1);
    const prevLast = prev?.indices.at(-1);
    if (
      prev !== undefined &&
      prevLast !== undefined &&
      (idx - prevLast) * colW < CLUSTER_GAP_PX
    ) {
      prev.indices.push(idx);
      prev.deployments.push(...deps);
    } else {
      rawClusters.push({ indices: [idx], deployments: [...deps] });
    }
  }

  const hasAnyTightCluster = rawClusters.some((c) => c.indices.length > 1);
  // The smallest distance between two neighboring labels: a label with a
  // time is drawn only when it is narrower than that, so two never overlap.
  const centers = rawClusters.map((c) => {
    const first = c.indices[0] ?? 0;
    const last = c.indices.at(-1) ?? first;
    return ((first + last) / 2 + 0.5) * colW;
  });
  let minCenterGap = Number.POSITIVE_INFINITY;
  for (let i = 1; i < centers.length; i += 1) {
    minCenterGap = Math.min(minCenterGap, centers[i] - centers[i - 1]);
  }
  // Show inline `r14 · 5:12 PM` at rest only on spacious daily charts with <= 3
  // well-separated deployments so timestamps never crowd neighboring marks.
  const canTryTime =
    showRestingLines &&
    !isWeekly &&
    plotWidthPx >= WIDE_PLOT_MIN_PX &&
    deployedIndices.length <= 3 &&
    !hasAnyTightCluster;

  const clusters: DeploymentCluster[] = rawClusters.map((c) => {
    const firstIdx = c.indices[0];
    const lastIdx = c.indices[c.indices.length - 1];
    const leftX = roundTenth((firstIdx + 0.5) * colW);
    const rightX = roundTenth((lastIdx + 0.5) * colW);
    const centerX = roundTenth((leftX + rightX) / 2);
    let label = "";
    if (showRestingLines) {
      if (canTryTime && c.deployments.length === 1) {
        const candidate = formatClusterLabel(c.deployments, true);
        const estHalfW = (candidate.length * 7.2 + 12) / 2;
        if (
          centerX - estHalfW >= 2 &&
          centerX + estHalfW <= plotWidthPx - 2 &&
          minCenterGap >= estHalfW * 2
        ) {
          label = candidate;
        }
      }
      if (!label) {
        label = formatClusterLabel(c.deployments, false);
      }
    }
    return {
      indices: c.indices,
      deployments: c.deployments,
      centerX,
      labelX: centerX,
      rightX,
      leftX,
      label,
      hasBar: showRestingLines && c.indices.length > 1,
    };
  });
  const placed = fitLabels(clusters, plotWidthPx);

  return {
    showRestingLines,
    hasInlineLabels: placed.some((c) => c.label.length > 0),
    clusters: placed,
    deployedIndices,
  };
}

/** The estimated width in pixels of a lane label, which is drawn in the
 *  small label size with tabular figures. */
function estimateLabelWidth(label: string): number {
  return label.length * 7.6 + 2;
}

/** The least distance in pixels between two lane labels. */
const LABEL_GAP_PX = 4;

/**
 * Keeps the labels of the lane inside the plot and apart from each other.
 *
 * 1. A label is centered on its cluster; near an edge of the plot its
 *    center moves inward until the whole label is inside.
 * 2. From the newest cluster to the oldest, a label that would reach the
 *    label after it is left out. The card of the column then names its
 *    deployments.
 *
 * @param clusters - The clusters, oldest first, each with its label.
 * @param plotWidthPx - The width of the plot.
 * @returns The clusters with `labelX` set, and an empty label where one
 *   had no room.
 */
function fitLabels(
  clusters: readonly DeploymentCluster[],
  plotWidthPx: number,
): DeploymentCluster[] {
  const fitted: DeploymentCluster[] = [];
  let nextLeft = Number.POSITIVE_INFINITY;
  for (const cluster of [...clusters].reverse()) {
    if (!cluster.label) {
      fitted.unshift(cluster);
      continue;
    }
    const half = estimateLabelWidth(cluster.label) / 2;
    const labelX = roundTenth(
      Math.min(Math.max(cluster.centerX, half), plotWidthPx - half),
    );
    const fits =
      half * 2 <= plotWidthPx && labelX + half + LABEL_GAP_PX <= nextLeft;
    if (fits) nextLeft = labelX - half;
    fitted.unshift(fits ? { ...cluster, labelX } : { ...cluster, label: "" });
  }
  return fitted;
}

/**
 * Names the revisions of several deployments in words, for every place with
 * room for more than the lane badge.
 *
 * @param deployments - The deployments of one bucket, oldest first.
 * @returns "revision 14", "revisions 14–15", or "" when a revision is not a
 *   number.
 */
function formatRevisionRange(deployments: readonly ChartDeployment[]): string {
  const revisions = deployments.map((d) => (d.revision ?? "").trim());
  if (!revisions.every((rev) => DIGITS_RE.test(rev))) return "";
  const first = revisions[0];
  const last = revisions[revisions.length - 1];
  return first === last ? `revision ${first}` : `revisions ${first}–${last}`;
}

/** Builds the readout pill shown beside a hovered or focused deployed bucket. */
export function buildDeploymentReadoutBadge(
  deployments: readonly ChartDeployment[],
  isWeekly: boolean,
): ChartBadge | null {
  // `isWeekly` adds the day to the time of the one deployment of a bucket.
  if (deployments.length === 0) return null;
  if (deployments.length === 1) {
    const only = deployments[0];
    const detail = formatDeploymentTimeUtc(only.deployed_at, isWeekly);
    return {
      label: formatRevisionFull(only.revision),
      ...(detail ? { detail } : {}),
    };
  }
  const range = formatRevisionRange(deployments);
  const label = range
    ? `${deployments.length} deployments (${range})`
    : `${deployments.length} deployments`;
  // The card of the column lists each deployment with its time, so the
  // pill of several deployments stays short and fits the readout line.
  return { label };
}

/** Builds accessible plain text describing a bucket's deployments. */
export function describeBucketDeployments(
  deployments: readonly ChartDeployment[],
  isWeekly: boolean,
): string {
  if (deployments.length === 0) return "";
  if (deployments.length === 1) {
    const only = deployments[0];
    const time = formatDeploymentTimeUtc(only.deployed_at, isWeekly);
    // A deployment without a revision is "Agent deployed", a sentence of
    // its own, not a name after "Deployed".
    const what = (only.revision ?? "").trim()
      ? `Deployed ${formatRevisionFull(only.revision)}`
      : formatRevisionFull(only.revision);
    return time ? `${what} at ${time}` : what;
  }
  const items = [...deployments]
    .reverse()
    .map((d) => formatDeploymentItem(d, isWeekly))
    .join(", ");
  return `${deployments.length} deployments: ${items}`;
}

/** Formats the `Deployments` column cell in the chart's table view. */
export function formatDeploymentTableCell(
  deployments: readonly ChartDeployment[],
  isWeekly: boolean,
): string {
  if (deployments.length === 0) return "—";
  return [...deployments]
    .reverse()
    .map((d) => formatDeploymentItem(d, isWeekly))
    .join(", ");
}

/** One deployment in a list: `revision 16 (5:12 PM UTC)`, or the time alone
 *  for a deployment without a revision. */
function formatDeploymentItem(
  deployment: ChartDeployment,
  isWeekly: boolean,
): string {
  const time = formatDeploymentTimeUtc(deployment.deployed_at, isWeekly);
  if (!(deployment.revision ?? "").trim()) return time || "Agent deployed";
  const rev = formatRevisionFull(deployment.revision);
  return time ? `${rev} (${time})` : rev;
}

/**
 * Groups the deployments of a span of days by their UTC day.
 *
 * @param deployments - The observed deployments, in any order.
 * @param firstDay - The first UTC day of the span, as `YYYY-MM-DD`.
 * @param lastDay - The last UTC day of the span, as `YYYY-MM-DD`.
 * @returns The deployments of each day that has one, oldest first. A
 *   deployment outside the span, or one whose time names no day, is left
 *   out.
 */
export function groupDeploymentsByDay<T extends ChartDeployment>(
  deployments: readonly T[],
  firstDay: string,
  lastDay: string,
): Map<string, T[]> {
  const byDay = new Map<string, T[]>();
  for (const deployment of deployments) {
    const key = dayKey(deployment.deployed_at);
    if (!key || key < firstDay || key > lastDay) continue;
    const list = byDay.get(key) ?? [];
    list.push(deployment);
    byDay.set(key, list);
  }
  for (const list of byDay.values()) {
    list.sort((a, b) => a.deployed_at.localeCompare(b.deployed_at));
  }
  return byDay;
}

/** The fields a chart bucket with deployments carries for its marker. */
export interface BucketDeploymentFields<T extends ChartDeployment> {
  readonly deployments: readonly T[];
  readonly badge: ChartBadge | null;
  readonly ariaDetail: string;
  readonly hasMarker: true;
}

/** The same fields of a bucket without a deployment: none is set. */
type NoDeploymentFields = {
  readonly [K in keyof BucketDeploymentFields<ChartDeployment>]?: never;
};

/**
 * Builds the fields of a chart bucket that mark its deployments, to spread
 * into the bucket.
 *
 * @param deployments - The deployments of the bucket, oldest first.
 * @param isWeekly - Whether the bucket is a week: the time of a deployment
 *   then names its day.
 * @returns The deployments, the pill of the readout line, the text for
 *   screen readers and the marker flag; an object without fields for a
 *   bucket without a deployment.
 */
export function buildBucketDeploymentFields<T extends ChartDeployment>(
  deployments: readonly T[],
  isWeekly: boolean,
): BucketDeploymentFields<T> | NoDeploymentFields {
  if (deployments.length === 0) return {};
  return {
    deployments,
    badge: buildDeploymentReadoutBadge(deployments, isWeekly),
    ariaDetail: describeBucketDeployments(deployments, isWeekly),
    hasMarker: true,
  };
}
