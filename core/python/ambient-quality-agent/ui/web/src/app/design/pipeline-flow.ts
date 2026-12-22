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

/** The pipeline as a flow: where the trajectories of a period go.
 *
 * Pure geometry over the counters and the width of the plot, so every state
 * of the diagram can be tested from data.
 */

import type { InvestigationCounters } from "../lib/aqua-types";
import { formatShare } from "../lib/estimates";
import { formatAquaNumber, formatNounCount } from "../lib/formatters";
import { computeTrajectoryCounts } from "../lib/trajectory-counts";
import type { ChartLegendItem } from "./chart-types";

/** Narrowest plot that holds the columns with their labels; a narrower
 *  one draws the bars. */
export const FLOW_MIN_WIDTH_PX = 480;

/** Smallest sampled share for which the flow starts at all trajectories.
 *  Below it the sample would be a hairline and every stage after it too, so
 *  the flow starts at the sample and the label of the sample says its
 *  share. */
export const FLOW_MIN_SAMPLED_SHARE = 0.2;

const NODE_WIDTH_PX = 8;
const NODE_GAP_PX = 12;
const NODE_MIN_PX = 2;
const PLOT_HEIGHT_PX = 120;
/** Two lines of body-small above the first node of a column. */
const HEAD_HEIGHT_PX = 40;
/** Room after the last column for the labels of its nodes. */
const SIDE_WIDTH_PX = 128;
const LABEL_GAP_PX = 8;
const LABEL_LINE_PX = 18;

export type FlowTone = "first" | "positive" | "failed" | "rest";

export interface FlowNode {
  readonly key: string;
  readonly tone: FlowTone;
  readonly x: number;
  readonly y: number;
  readonly height: number;
}

export interface FlowRibbon {
  readonly key: string;
  readonly tone: FlowTone;
  readonly d: string;
}

export interface FlowLabel {
  readonly key: string;
  /** `head` stands above the first node of a column, in two lines; `side`
   *  stands after its node, in one. */
  readonly place: "head" | "side";
  readonly label: string;
  /** The share with its base, "50% of all" trajectories; null where the
   *  label has none. */
  readonly share: string | null;
  readonly total: string;
  readonly left: number;
  readonly top: number;
}

export interface PipelineFlow {
  readonly widthPx: number;
  readonly heightPx: number;
  /** Where the nodes start under the head labels. */
  readonly plotTopPx: number;
  readonly nodeWidthPx: number;
  readonly nodes: readonly FlowNode[];
  readonly ribbons: readonly FlowRibbon[];
  readonly labels: readonly FlowLabel[];
  /** The flow as one sentence, for a reader who does not see it. */
  readonly summary: string;
  /** Counts the flow does not draw as nodes of their own. */
  readonly notes: readonly ChartLegendItem[];
}

interface Span {
  readonly y: number;
  readonly height: number;
}

/** Whole pixels: an edge on a part of a pixel is drawn soft, and a node and
 *  the ribbon that joins it would show a seam. */
function round(value: number): number {
  return Math.round(value);
}

/** A band from a span at the end of one node to the start of another. */
function drawRibbon(fromX: number, from: Span, toX: number, to: Span): string {
  const mid = round((fromX + toX) / 2);
  const [x0, x1] = [round(fromX), round(toX)];
  const [a0, a1] = [round(from.y), round(from.y + from.height)];
  const [b0, b1] = [round(to.y), round(to.y + to.height)];
  return `M${x0} ${a0} C${mid} ${a0} ${mid} ${b0} ${x1} ${b0} L${x1} ${b1} C${mid} ${b1} ${mid} ${a1} ${x0} ${a1} Z`;
}

/**
 * Builds the flow of the pipeline: all trajectories, the sample and what
 * was not sampled, the evaluated trajectories and the lost ones (the sample
 * without the evaluated trajectories), and the two verdicts. The height of a node is its count on one scale, so a ribbon
 * is as thick as the trajectories it carries.
 *
 * @param counters - The counters of a period or of one investigation; a
 *   missing counter counts as zero.
 * @param widthPx - The width of the plot; null before it is measured.
 * @returns The geometry; null without trajectories, without a sample, and
 *   for a plot narrower than `FLOW_MIN_WIDTH_PX`.
 */
export function buildPipelineFlow(
  counters: Partial<InvestigationCounters> | null | undefined,
  widthPx: number | null,
): PipelineFlow | null {
  if (widthPx === null || widthPx < FLOW_MIN_WIDTH_PX) return null;
  // The counts every page prints, so the node "Lost" is the number of the
  // readout, of the tile and of the warning of a row.
  const counts = computeTrajectoryCounts(counters);
  const {
    trajectories,
    partial,
    passed,
    failed,
    evaluated,
    sample: sampled,
    lostTotal: lost,
  } = counts;
  const ingestionFailed = counts.lost.ingestionFailed;
  const unread = counts.lost.unread;
  const evaluationErrors = counts.lost.evaluationError;
  // Counters that disagree never draw more than the whole.
  const all = Math.max(trajectories, sampled);
  if (trajectories <= 0 || sampled <= 0) return null;
  const notSampled = all - sampled;
  const fromAll = sampled / all >= FLOW_MIN_SAMPLED_SHARE;

  const base = fromAll ? all : sampled;
  const scale = PLOT_HEIGHT_PX / base;
  const computeNodeHeight = (value: number): number =>
    value > 0 ? Math.max(NODE_MIN_PX, round(value * scale)) : 0;
  const columnCount = fromAll ? 4 : 3;
  const lastX = widthPx - SIDE_WIDTH_PX - NODE_WIDTH_PX;
  const computeColumnX = (index: number): number =>
    round((lastX * index) / (columnCount - 1));
  const offset = fromAll ? 1 : 0;
  const [sampledX, evaluatedX, verdictX] = [
    computeColumnX(offset),
    computeColumnX(offset + 1),
    computeColumnX(offset + 2),
  ];

  const nodes: FlowNode[] = [];
  const ribbons: FlowRibbon[] = [];
  const labels: FlowLabel[] = [];
  const formatShareOfAll = (value: number): string =>
    `${formatShare(Math.min(value, all) / all)} of all`;
  /** Places a node under the one before it in its column. */
  const stack = (first: number, second: number): [Span, Span] => {
    const top = { y: 0, height: computeNodeHeight(first) };
    return [
      top,
      {
        y: top.height + (first > 0 ? NODE_GAP_PX : 0),
        height: computeNodeHeight(second),
      },
    ];
  };
  /** Splits the end of a node between the two nodes it feeds. */
  const split = (node: Span, first: number, second: number): [Span, Span] => {
    const total = first + second;
    // Whole pixels, and at least one for a part that is not zero, so a thin
    // ribbon is a line and not a shade.
    const least = first > 0 ? 1 : 0;
    const most = node.height - (second > 0 ? 1 : 0);
    const cut =
      total > 0
        ? Math.max(least, Math.min(most, round((node.height * first) / total)))
        : 0;
    return [
      { y: node.y, height: cut },
      { y: node.y + cut, height: node.height - cut },
    ];
  };
  const connect = (
    key: string,
    tone: FlowTone,
    fromX: number,
    from: Span,
    toX: number,
    to: Span,
  ): void => {
    if (from.height <= 0 || to.height <= 0) return;
    ribbons.push({
      key,
      tone,
      d: drawRibbon(fromX + NODE_WIDTH_PX, from, toX, to),
    });
  };
  const addNode = (key: string, tone: FlowTone, x: number, span: Span) => {
    if (span.height <= 0) return;
    nodes.push({ key, tone, x, y: round(span.y), height: round(span.height) });
  };
  let lowestSideLabel = -LABEL_LINE_PX;
  const addSideLabel = (
    key: string,
    label: string,
    value: number,
    x: number,
    span: Span,
  ): void => {
    if (span.height <= 0) return;
    labels.push({
      key,
      place: "side",
      label,
      share: null,
      total: formatAquaNumber(value),
      left: x + NODE_WIDTH_PX + LABEL_GAP_PX,
      top: round(HEAD_HEIGHT_PX + span.y),
    });
  };
  const addHeadLabel = (
    key: string,
    label: string,
    value: number,
    share: string | null,
    x: number,
  ): void => {
    labels.push({
      key,
      place: "head",
      label,
      share,
      total: formatAquaNumber(value),
      left: x,
      top: 0,
    });
  };

  const [sampledSpan, notSampledSpan] = stack(
    sampled,
    fromAll ? notSampled : 0,
  );
  if (fromAll) {
    const allSpan = { y: 0, height: computeNodeHeight(all) };
    addNode("trajectories", "first", computeColumnX(0), allSpan);
    addHeadLabel(
      "trajectories",
      "All trajectories",
      trajectories,
      null,
      computeColumnX(0),
    );
    const [toSampled, toRest] = split(allSpan, sampled, notSampled);
    connect(
      "sampled",
      "first",
      computeColumnX(0),
      toSampled,
      sampledX,
      sampledSpan,
    );
    connect(
      "not-sampled",
      "rest",
      computeColumnX(0),
      toRest,
      sampledX,
      notSampledSpan,
    );
  }
  addNode("sampled", "first", sampledX, sampledSpan);
  addHeadLabel(
    "sampled",
    "Sampled",
    sampled,
    formatShareOfAll(sampled),
    sampledX,
  );
  addNode("not-sampled", "rest", sampledX, notSampledSpan);
  addSideLabel(
    "not-sampled",
    "Not sampled",
    notSampled,
    sampledX,
    notSampledSpan,
  );

  const [evaluatedSpan, lostSpan] = stack(evaluated, lost);
  const [toEvaluated, toLost] = split(sampledSpan, evaluated, lost);
  connect(
    "evaluated",
    "first",
    sampledX,
    toEvaluated,
    evaluatedX,
    evaluatedSpan,
  );
  connect("lost", "failed", sampledX, toLost, evaluatedX, lostSpan);
  addNode("evaluated", "first", evaluatedX, evaluatedSpan);
  addHeadLabel(
    "evaluated",
    "Evaluated",
    evaluated,
    formatShareOfAll(evaluated),
    evaluatedX,
  );
  addNode("lost", "failed", evaluatedX, lostSpan);
  addSideLabel("lost", "Lost", lost, evaluatedX, lostSpan);

  const [passedSpan, failedSpan] = stack(passed, failed);
  const [toPassed, toFailed] = split(evaluatedSpan, passed, failed);
  connect("passed", "positive", evaluatedX, toPassed, verdictX, passedSpan);
  connect("failed", "failed", evaluatedX, toFailed, verdictX, failedSpan);
  addNode("passed", "positive", verdictX, passedSpan);
  addNode("failed", "failed", verdictX, failedSpan);
  // The labels of the two verdicts keep a line each, also beside thin nodes.
  for (const [key, label, value, span] of [
    ["passed", "Passed", passed, passedSpan],
    ["failed", "Failed", failed, failedSpan],
  ] as const) {
    if (span.height <= 0) continue;
    const top = Math.max(span.y, lowestSideLabel + LABEL_LINE_PX);
    lowestSideLabel = top;
    addSideLabel(key, label, value, verdictX, { y: top, height: span.height });
  }

  const lowest = Math.max(
    ...nodes.map((node) => node.y + node.height),
    ...labels
      .filter((label) => label.place === "side")
      .map((label) => label.top - HEAD_HEIGHT_PX + LABEL_LINE_PX),
  );
  const notes: ChartLegendItem[] = [
    { label: "Ingestion failed", value: ingestionFailed },
    { label: "Evaluation errors", value: evaluationErrors },
    { label: "Left unread", value: unread },
    { label: "Partially ingested", value: partial },
  ]
    .filter((entry) => entry.value > 0)
    .map((entry) => ({
      label: `${entry.label} ${formatAquaNumber(entry.value)}`,
    }));

  return {
    widthPx,
    heightPx: Math.ceil(HEAD_HEIGHT_PX + lowest),
    plotTopPx: HEAD_HEIGHT_PX,
    nodeWidthPx: NODE_WIDTH_PX,
    nodes,
    ribbons,
    labels,
    summary: `${formatNounCount(trajectories, "trajectory")}: ${formatAquaNumber(sampled)} sampled, ${formatAquaNumber(evaluated)} evaluated, ${formatAquaNumber(passed)} passed their evaluation, ${formatAquaNumber(failed)} failed their evaluation, ${formatAquaNumber(lost)} lost`,
    notes,
  };
}
