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

import type { ChartBadge } from "../lib/deployment-markers";

export type { ChartBadge, ChartDeployment } from "../lib/deployment-markers";

/** One column of a chart: a UTC day, or a UTC week. */
export interface ChartBucket {
  /** The UTC day, or the first day of the week, as `YYYY-MM-DD`. */
  readonly key: string;
  /** The bucket as text, such as "Dec 4". */
  readonly label: string;
  /** The facts of the bucket for the readout line, without its label. */
  readonly description: string;
  /** The bucket's row in the table view, after the first column. */
  readonly cells: readonly string[];
  /** Optional inline readout pill shown beside the active bucket's text. */
  readonly badge?: ChartBadge | null;
  /** Optional accessible text appended after the description for screen readers. */
  readonly ariaDetail?: string;
  /** True when the bucket carries an event marker and should appear in table view even without a rate. */
  readonly hasMarker?: boolean;
}

/** One fact of the readout line at rest, such as "Finished" and "51". */
export interface ReadoutFact {
  readonly label: string;
  readonly value: string;
}

/**
 * The color of a mark. A part with a verdict has the tone of its status
 * (`positive` for passed or finished, `partial`, `failed` for failed or
 * lost); `first` is a series without a verdict; `event` is something that
 * happened beside the data, such as a deployment.
 */
export type ChartTone = "first" | "positive" | "partial" | "failed" | "event";

/** The class that paints a mark or a legend swatch in its tone. */
export const CHART_MARK_CLASS: Readonly<Record<ChartTone, string>> = {
  first: "aqua-chart-mark",
  positive: "aqua-chart-mark-positive",
  partial: "aqua-chart-mark-partial",
  failed: "aqua-chart-mark-failed",
  event: "aqua-chart-mark-event",
};

/** One entry of a legend. Without a tone the entry has no swatch. */
export interface ChartLegendItem {
  readonly label: string;
  readonly tone?: ChartTone;
}
