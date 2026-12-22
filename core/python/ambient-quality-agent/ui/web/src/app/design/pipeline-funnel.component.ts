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

import { NgTemplateOutlet, ViewportScroller } from "@angular/common";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import { RouterLink } from "@angular/router";
import type { InvestigationCounters } from "../lib/aqua-types";
import {
  count,
  RECURRING_OCCURRENCES_HELP,
  RECURRING_OCCURRENCES_LABEL,
} from "../lib/counters";
import { formatShare } from "../lib/estimates";
import { formatAquaNumber, formatNounCount } from "../lib/formatters";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../lib/table-sort";
import { computeTrajectoryCounts } from "../lib/trajectory-counts";
import {
  CHART_MARK_CLASS,
  type ChartLegendItem,
  type ChartTone,
  type ReadoutFact,
} from "./chart-types";
import { DatatipDirective, type DatatipModel } from "./datatip.directive";
import { observeElementWidth } from "./element-width";
import { buildPipelineFlow, type PipelineFlow } from "./pipeline-flow";
import { ScrollRegionComponent } from "./scroll-region.component";
import { TipLabelComponent } from "./tip-label.component";

/** One part of a stage's bar, in one of the mark colors of the charts. */
interface PipelinePart {
  readonly value: number;
  readonly tone: ChartTone;
}

/** The entries of the pipeline a page can link: the nodes of the flow and
 *  the stages of the bars. */
export type PipelineEntryKey =
  | "trajectories"
  | "sampled"
  | "not-sampled"
  | "evaluated"
  | "lost"
  | "passed"
  | "failed"
  | "insights";

/** Where the count of an entry leads: another page, or a block of the page
 *  the pipeline stands on (a fragment). */
export interface PipelineEntryLink {
  readonly routerLink: string | readonly unknown[];
  readonly queryParams?: Record<
    string,
    string | number | null | undefined
  > | null;
  readonly fragment?: string;
  /** Keeps the query of the page for a link to one of its own blocks. */
  readonly keepQuery?: boolean;
  /** What the link opens, for its accessible name: "Metrics". */
  readonly opens: string;
}

export interface PipelineStage {
  readonly key: "trajectories" | "sampled" | "evaluated" | "insights";
  readonly label: string;
  readonly total: string;
  /** The share of all trajectories, with its base; null for the first
   *  stage and for insights, which are not trajectories. */
  readonly share: string | null;
  readonly tip: DatatipModel;
  /** The parts of the bar; null for a stage that draws none. */
  readonly parts: readonly PipelinePart[] | null;
  /** The part of the track that stays empty. */
  readonly rest: number;
  /** The count of each part that is above zero. */
  readonly legend: readonly ChartLegendItem[];
  readonly trackLabel: string;
}

interface PipelineTableRow {
  readonly part: string;
  readonly count: string;
  readonly share: string;
  /** What the columns sort by; the share is null for a row of insights. */
  readonly sortValues: {
    readonly count: number;
    readonly share: number | null;
  };
}

/** A column of the table view of the pipeline. */
type PipelineColumn = "part" | "count" | "share";

export interface PipelineModel {
  /** False without trajectories: there is no base to draw on. */
  readonly hasData: boolean;
  readonly readout: readonly ReadoutFact[];
  readonly stages: readonly PipelineStage[];
  readonly tableRows: readonly PipelineTableRow[];
}

/**
 * Checks whether a stage has a legend.
 *
 * @param stage - The stage.
 * @returns True for a bar with more than one entry or with an entry for
 *   something it does not draw, and for a stage without a bar that has an
 *   entry.
 */
function hasLegend(stage: PipelineStage): boolean {
  if (!stage.parts) return stage.legend.length > 0;
  return stage.legend.length > 1 || stage.legend.some((item) => !item.tone);
}

/**
 * Derives the stages of the pipeline from the counters of a period or
 * of one investigation. Every bar is drawn on the base of all trajectories;
 * the counts are those of `computeTrajectoryCounts`, as in the flow.
 *
 * @param counters - The counters; a missing counter counts as zero.
 * @param showInsights - Whether the pipeline ends in the stage of the new
 *   insights of a period.
 * @returns The readout, the stages and the rows of the table view.
 */
export function buildPipelineModel(
  counters: Partial<InvestigationCounters> | null | undefined,
  showInsights = true,
): PipelineModel {
  const counts = computeTrajectoryCounts(counters);
  const { trajectories, ingested, partial, passed, failed, evaluated } = counts;
  const sampled = counts.sample;
  const lost = counts.lostTotal;
  const ingestionFailed = counts.lost.ingestionFailed;
  const unread = counts.lost.unread;
  const evaluationErrors = counts.lost.evaluationError;
  const created = count(counters?.insights_created);
  const recurring = count(counters?.insights_recurring);

  const formatTrajectoryShare = (value: number): string =>
    formatShare(trajectories > 0 ? value / trajectories : 0);
  /** A share beside the count of a stage, with its base. */
  const formatStageShare = (value: number): string =>
    `${formatTrajectoryShare(Math.min(value, trajectories))} of all trajectories`;
  const buildLegend = (
    entries: ReadonlyArray<ChartLegendItem & { readonly count: number }>,
  ): ChartLegendItem[] =>
    entries
      .filter((entry) => entry.count > 0)
      .map(({ label, tone, count: value }) => ({
        label: `${label} ${formatAquaNumber(value)}`,
        tone,
      }));

  const stages: PipelineStage[] = [
    {
      key: "trajectories",
      label: "All trajectories",
      total: formatAquaNumber(trajectories),
      share: null,
      tip: {
        title: "All trajectories",
        summary:
          "Every trajectory in the windows, before sampling: the base of the other bars.",
      },
      parts: [{ value: trajectories, tone: "first" }],
      rest: 0,
      legend: [],
      trackLabel: formatNounCount(trajectories, "trajectory"),
    },
    {
      key: "sampled",
      label: "Sampled",
      total: formatAquaNumber(sampled),
      share: formatStageShare(sampled),
      tip: {
        title: "Sampled",
        summary:
          "Trajectories picked from all trajectories, by how they came in: completely, with part of their telemetry missing, not at all, or left unread.",
      },
      // A trajectory that did not come in and one left unread have no
      // verdict: both are drawn in the tone of a loss.
      parts: [
        { value: ingested, tone: "first" },
        { value: partial, tone: "partial" },
        { value: ingestionFailed, tone: "failed" },
        { value: unread, tone: "failed" },
      ],
      rest: Math.max(0, trajectories - sampled),
      legend: buildLegend([
        { label: "Completely ingested", tone: "first", count: ingested },
        { label: "Partially ingested", tone: "partial", count: partial },
        { label: "Ingestion failed", tone: "failed", count: ingestionFailed },
        { label: "Left unread", tone: "failed", count: unread },
      ]),
      trackLabel: `Completely ingested ${formatAquaNumber(ingested)}, partially ingested ${formatAquaNumber(partial)}, ingestion failed ${formatAquaNumber(ingestionFailed)}, left unread ${formatAquaNumber(unread)}`,
    },
    {
      key: "evaluated",
      label: "Evaluated",
      total: formatAquaNumber(evaluated),
      share: formatStageShare(evaluated),
      tip: {
        title: "Evaluated",
        summary:
          "Sampled trajectories that got a verdict: they passed or failed their evaluation. Lost are the sampled trajectories without a verdict.",
      },
      parts: [
        { value: passed, tone: "positive" },
        { value: failed, tone: "failed" },
      ],
      rest: Math.max(0, trajectories - evaluated),
      legend: buildLegend([
        { label: "Passed", tone: "positive", count: passed },
        { label: "Failed", tone: "failed", count: failed },
        // Without a verdict, so without a mark on the bar: the loss, and
        // the one cause of a loss that is no part of the bar above.
        { label: "Lost", count: lost },
        { label: "Evaluation errors", count: evaluationErrors },
      ]),
      trackLabel: `Passed ${formatAquaNumber(passed)}, failed ${formatAquaNumber(failed)}, lost ${formatAquaNumber(lost)}, of them evaluation errors ${formatAquaNumber(evaluationErrors)}`,
    },
  ];
  // The stage counts the insights first seen in the period: each is new
  // once. An insight seen again counts in every investigation that saw it,
  // so that number is occurrences and stands apart from the count.
  if (showInsights) {
    stages.push({
      key: "insights",
      label: "New insights",
      total: formatAquaNumber(created),
      share: null,
      tip: {
        title: "New insights",
        summary: `Insights that the investigations of this period saw for the first time. ${RECURRING_OCCURRENCES_LABEL}: ${RECURRING_OCCURRENCES_HELP}`,
      },
      parts: null,
      rest: 0,
      legend: buildLegend([
        { label: RECURRING_OCCURRENCES_LABEL, count: recurring },
      ]),
      trackLabel: "",
    });
  }

  // The rows the heading card of the pipeline names: every stage, the parts
  // of the sample and the causes of a loss that have a counter.
  const trajectoryRows: ReadonlyArray<readonly [string, number]> = [
    ["All trajectories", trajectories],
    ["Sampled", sampled],
    ["Completely ingested", ingested],
    ["Partially ingested", partial],
    ["Ingestion failed", ingestionFailed],
    ["Left unread", unread],
    ["Evaluated", evaluated],
    ["Passed", passed],
    ["Failed", failed],
    ["Lost", lost],
    ["Evaluation errors", evaluationErrors],
  ];
  const insightRows: ReadonlyArray<readonly [string, number]> = showInsights
    ? [
        ["New insights", created],
        [RECURRING_OCCURRENCES_LABEL, recurring],
      ]
    : [];

  return {
    hasData: trajectories > 0,
    readout: [
      {
        label: "Evaluated",
        // Capped: counters that disagree never print more than the whole.
        value: `${formatTrajectoryShare(Math.min(evaluated, trajectories))} of ${formatNounCount(trajectories, "trajectory")} · lost ${formatShare(sampled > 0 ? lost / sampled : 0)} of the sample`,
      },
    ],
    stages,
    tableRows: [
      ...trajectoryRows.map(([part, value]) => ({
        part,
        count: formatAquaNumber(value),
        share: formatTrajectoryShare(value),
        sortValues: {
          count: value,
          share: trajectories > 0 ? value / trajectories : 0,
        },
      })),
      ...insightRows.map(([part, value]) => ({
        part,
        count: formatAquaNumber(value),
        share: "—",
        sortValues: { count: value, share: null },
      })),
    ],
  };
}

/**
 * The pipeline of a period or of one investigation as four stages:
 * all trajectories, sampled, evaluated and insights. A stage of trajectories
 * is one 8px bar on the base of all trajectories, in the mark colors of
 * the charts, with the counts of its parts in a legend under it. The table
 * toggle stands beside the readout; without a readout it stands on the last
 * line, after the legend of the last stage. From a plot of 480px the
 * trajectories are drawn as a flow, with the stage of the insights under
 * it; a narrower plot draws every stage as a bar.
 */
@Component({
  selector: "aqua-pipeline-funnel",
  imports: [
    DatatipDirective,
    TipLabelComponent,
    MatButtonModule,
    MatIconModule,
    MatSortModule,
    MatTableModule,
    MatTooltipModule,
    NgTemplateOutlet,
    RouterLink,
    ScrollRegionComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (emptySentence(); as sentence) {
      <p class="aqua-empty-line">{{ sentence }}</p>
    } @else {
      <ng-template #toggle>
        <button
          type="button"
          mat-icon-button
          class="aqua-chart-toggle"
          [matTooltip]="showTable() ? 'View as chart' : 'View as table'"
          [attr.aria-label]="toggleLabel()"
          [attr.aria-pressed]="showTable()"
          (click)="toggleView()"
        >
          <mat-icon
            [svgIcon]="showTable() ? 'bar_chart' : 'table_chart'"
            aria-hidden="true"
          />
        </button>
      </ng-template>

      <!-- The count of an entry: a link where the page gives the entry a
           destination, as the value of a tile. -->
      <ng-template #entryCount let-key="key" let-name="name" let-total="total">
        @if (resolveLink(key); as link) {
          <a
            class="aqua-link"
            [routerLink]="link.routerLink"
            [queryParams]="link.queryParams"
            [queryParamsHandling]="link.keepQuery ? 'preserve' : null"
            [fragment]="link.fragment"
            [attr.aria-label]="name + ' ' + total + ': ' + link.opens"
            (click)="revealBlock(link)"
            >{{ total }}</a
          >
        } @else {
          <span>{{ total }}</span>
        }
      </ng-template>

      <ng-template #legendItems let-legend>
        @for (item of legend; track item.label) {
          <span class="aqua-chart-legend-item">
            @if (item.tone; as tone) {
              <span
                class="aqua-chart-swatch"
                [class]="resolveMarkClass(tone)"
              ></span>
            }
            {{ item.label }}
          </span>
        }
      </ng-template>

      @if (showReadout()) {
        <div class="aqua-chart-head">
          <p class="aqua-chart-readout aqua-tabular">
            @for (fact of model().readout; track $index) {
              <span>
                <span class="aqua-chart-fact-label">{{ fact.label }}</span>
                {{ fact.value }}
              </span>
            }
          </p>
          <ng-container [ngTemplateOutlet]="toggle" />
        </div>
      }

      @if (showTable()) {
        <aqua-scroll-region class="aqua-chart-table-scroll" [label]="chartName() + ' as a table'">
          <!-- The rows stand in the order of the pipeline, which is no
               column: a third click on a header returns to it. -->
          <table
            mat-table
            matSort
            [dataSource]="sortedTableRows()"
            class="aqua-chart-table aqua-tabular"
            (matSortChange)="onTableSortChange($event)"
            [attr.aria-label]="chartName()"
          >
            <ng-container matColumnDef="part">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="part"
                start="asc"
                sortActionDescription="Sort by category"
                [aquaDatatip]="tableHeaderTips().part"
                [aquaDatatipAnchor]="partHead"
              >
                <span #partHead class="aqua-tip-trigger">Category</span>
              </th>
              <td mat-cell *matCellDef="let row">{{ row.part }}</td>
            </ng-container>
            <ng-container matColumnDef="count">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="count"
                start="desc"
                arrowPosition="before"
                sortActionDescription="Sort by count"
                class="num-col"
                [aquaDatatip]="tableHeaderTips().count"
                [aquaDatatipAnchor]="countHead"
                aquaDatatipAlign="end"
              >
                <span #countHead class="aqua-tip-trigger">Count</span>
              </th>
              <td mat-cell *matCellDef="let row">{{ row.count }}</td>
            </ng-container>
            <ng-container matColumnDef="share">
              <th
                mat-header-cell
                *matHeaderCellDef
                mat-sort-header="share"
                start="desc"
                arrowPosition="before"
                sortActionDescription="Sort by share"
                class="num-col"
                [aquaDatatip]="tableHeaderTips().share"
                [aquaDatatipAnchor]="shareHead"
                aquaDatatipAlign="end"
              >
                <span #shareHead class="aqua-tip-trigger">Share</span>
              </th>
              <td mat-cell *matCellDef="let row">{{ row.share }}</td>
            </ng-container>
            <tr
              mat-header-row
              *matHeaderRowDef="tableColumns"
              class="aqua-chart-table-head"
            ></tr>
            <tr mat-row *matRowDef="let row; columns: tableColumns"></tr>
          </table>
        </aqua-scroll-region>
      } @else {
        @if (flow(); as drawn) {
          <div class="flow" [style.height.px]="drawn.heightPx">
            <svg
              class="flow-marks"
              role="img"
              [attr.aria-label]="chartName() + ': ' + drawn.summary"
              [attr.width]="drawn.widthPx"
              [attr.height]="drawn.heightPx"
              [attr.viewBox]="'0 0 ' + drawn.widthPx + ' ' + drawn.heightPx"
            >
              <g [attr.transform]="'translate(0 ' + drawn.plotTopPx + ')'">
                @for (ribbon of drawn.ribbons; track ribbon.key) {
                  <path
                    class="ribbon"
                    [attr.data-tone]="ribbon.tone"
                    [attr.d]="ribbon.d"
                  />
                }
                @for (node of drawn.nodes; track node.key) {
                  <rect
                    class="node"
                    [attr.data-tone]="node.tone"
                    [attr.x]="node.x"
                    [attr.y]="node.y"
                    [attr.width]="drawn.nodeWidthPx"
                    [attr.height]="node.height"
                  />
                }
              </g>
            </svg>
            @for (label of drawn.labels; track label.key) {
              <p
                class="flow-label aqua-tabular"
                [class.flow-label-head]="label.place === 'head'"
                [style.left.px]="label.left"
                [style.top.px]="label.top"
                [attr.aria-hidden]="resolveLink(label.key) ? null : 'true'"
              >
                <span class="aqua-chart-fact-label">{{ label.label }}</span
                >&ngsp;<span class="flow-figures">
                  <!-- The count stands before its share, so that the base
                       "of all" ends the line and no number follows it. -->
                  <ng-container
                    [ngTemplateOutlet]="entryCount"
                    [ngTemplateOutletContext]="{
                      key: label.key,
                      name: label.label,
                      total: label.total,
                    }"
                  />
                  @if (label.share; as share) {
                    &ngsp;<span class="aqua-chart-fact-label">{{ share }}</span>
                  }
                </span>
              </p>
            }
          </div>
          @if (showReadout() && drawn.notes.length > 0) {
            <div class="aqua-chart-legend aqua-tabular flow-notes">
              <ng-container
                [ngTemplateOutlet]="legendItems"
                [ngTemplateOutletContext]="{ $implicit: drawn.notes }"
              />
            </div>
          }
        }
        @if (shownStages().length > 0) {
          <div
            class="stages"
            [class.stages-after-flow]="flow() !== null"
            role="list"
            [attr.aria-label]="chartName()"
          >
            @for (stage of shownStages(); track stage.key) {
              <div class="stage" role="listitem">
                <p class="stage-head aqua-tabular">
                  <!-- The share with its base stands beside the name, so
                       that the count at the end reads as the count of the
                       stage and not as the base of the share. -->
                  <span class="stage-name">
                    <aqua-tip-label
                      class="aqua-chart-fact-label"
                      [label]="stage.label"
                      [tip]="stage.tip"
                    />
                    @if (stage.share; as share) {
                      &ngsp;<span class="aqua-chart-fact-label">{{ share }}</span>
                    }
                  </span>
                  &ngsp;<span class="stage-figures">
                    <ng-container
                      [ngTemplateOutlet]="entryCount"
                      [ngTemplateOutletContext]="{
                        key: stage.key,
                        name: stage.label,
                        total: stage.total,
                      }"
                    />
                  </span>
                </p>

                @if (stage.parts; as parts) {
                  <div
                    class="aqua-chart-track"
                    role="img"
                    [attr.aria-label]="stage.trackLabel"
                  >
                    @for (part of parts; track $index) {
                      @if (part.value > 0) {
                        <span
                          class="part"
                          [class]="resolveMarkClass(part.tone)"
                          [style.flex-grow]="part.value"
                        ></span>
                      }
                    }
                    @if (stage.rest > 0) {
                      <span class="rest" [style.flex-grow]="stage.rest"></span>
                    }
                  </div>
                }

                @if (showsLegend(stage)) {
                  <div class="aqua-chart-legend aqua-tabular" aria-hidden="true">
                    <ng-container
                      [ngTemplateOutlet]="legendItems"
                      [ngTemplateOutletContext]="{ $implicit: stage.legend }"
                    />
                  </div>
                }
              </div>
            }
          </div>
        }
      }

      <!-- One line under both views, so the toggle of a pipeline without a
           readout is the same element in both and keeps the keyboard focus
           when it is pressed. -->
      @if (!showReadout()) {
        <div class="aqua-chart-legend-row">
          @if (!showTable()) {
            <div class="aqua-chart-legend aqua-tabular" aria-hidden="true">
              <ng-container
                [ngTemplateOutlet]="legendItems"
                [ngTemplateOutletContext]="{ $implicit: bottomLegend() }"
              />
            </div>
          }
          <ng-container [ngTemplateOutlet]="toggle" />
        </div>
      }
    }
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .stages {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    /* Under a head row the stages keep the distance the table keeps. */
    .aqua-chart-head + .stages {
      margin-top: var(--app-space-s);
    }

    .stage {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    /* The name at the start and the count at the end, in the type of a
       readout. */
    .stage-head {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-m);
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    .stage-name {
      display: inline-flex;
      align-items: baseline;
      flex-wrap: wrap;
      column-gap: var(--app-space-s);
      min-width: 0;
    }

    .stage-figures {
      display: inline-flex;
      align-items: baseline;
      gap: var(--app-space-s);
      white-space: nowrap;
    }

    /* The flow is drawn at the width of the sheet; its labels stand over
       it at the places the geometry gives them. */
    .flow {
      position: relative;
      margin-top: var(--app-space-s);
    }

    .flow-marks {
      display: block;
    }

    .node[data-tone="first"],
    .ribbon[data-tone="first"] {
      fill: var(--app-dataviz-3);
    }

    .node[data-tone="positive"],
    .ribbon[data-tone="positive"] {
      fill: var(--app-positive);
    }

    .node[data-tone="failed"],
    .ribbon[data-tone="failed"] {
      fill: var(--mat-sys-error);
    }

    .node[data-tone="rest"],
    .ribbon[data-tone="rest"] {
      fill: var(--mat-sys-on-surface-variant);
    }

    /* A ribbon is the tint of the node it leads to: the nodes carry the
       color, the ribbons the connection. */
    .ribbon {
      opacity: 0.24;
    }

    .node[data-tone="rest"] {
      opacity: 0.38;
    }

    .ribbon[data-tone="rest"] {
      opacity: 0.12;
    }

    .flow-label {
      position: absolute;
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
      white-space: nowrap;
    }

    .flow-label-head {
      display: flex;
      flex-direction: column;
    }

    .flow-figures {
      display: inline-flex;
      align-items: baseline;
      gap: var(--app-space-xs);
    }

    .flow-notes {
      margin-top: var(--app-space-s);
    }

    .stages-after-flow {
      margin-top: var(--app-space-m);
    }

    @media (forced-colors: active) {
      .flow-marks {
        forced-color-adjust: none;
      }

      .node,
      .ribbon {
        fill: CanvasText;
      }

      .node[data-tone="failed"],
      .ribbon[data-tone="failed"] {
        fill: Highlight;
      }

      .node[data-tone="rest"],
      .ribbon[data-tone="rest"] {
        fill: GrayText;
      }
    }

    /* The parts share the track by their counts. A part above zero keeps a
       visible width; the other parts give way, so nothing is cut off. */
    .part,
    .rest {
      flex: 0 1 0;
    }

    .part {
      min-width: var(--app-space-s);
    }
  `,
})
export class PipelineFunnelComponent {
  /** The counters of a period or of one investigation. */
  readonly counters = input.required<
    Partial<InvestigationCounters> | null | undefined
  >();
  readonly chartName = input("Pipeline");
  readonly showReadout = input(true);
  /** A sentence to show in place of the stages, whatever the counts: a page
   *  passes it when the pipeline does not apply to what it shows. */
  readonly emptyText = input<string | null>(null);
  /** Whether the pipeline ends in the new insights of the period. One
   *  investigation lists its insights in a table of their own. */
  readonly showInsights = input(true);
  /** Where the count of an entry leads; an entry without a link is text. */
  readonly entryLinks = input<
    Readonly<Partial<Record<PipelineEntryKey, PipelineEntryLink>>>
  >({});

  private readonly scroller = inject(ViewportScroller);

  /**
   * Brings the block of the page a link names into view. The router scrolls
   * to a fragment only when the address changes, so a second click on the
   * same count would do nothing.
   */
  revealBlock(link: PipelineEntryLink): void {
    const fragment = link.fragment;
    if (!fragment) return;
    setTimeout(() => this.scroller.scrollToAnchor(fragment));
  }

  /** Finds the link of an entry by the key of its label or of its stage. */
  resolveLink(key: string): PipelineEntryLink | null {
    return this.entryLinks()[key as PipelineEntryKey] ?? null;
  }

  readonly showTable = signal(false);
  readonly tableColumns: readonly PipelineColumn[] = ["part", "count", "share"];

  /** The sorted column; null for the order of the pipeline. */
  private readonly tableSort = signal<TableSort<PipelineColumn> | null>(null);

  /** The rows of the table view in the chosen order. */
  readonly sortedTableRows = computed(() => {
    const rows = this.model().tableRows;
    const sort = this.tableSort();
    if (sort === null) return rows;
    return sortRowsStable(rows, sort.direction, (a, b, dir) =>
      sort.active === "part"
        ? compareText(a.part, b.part, dir)
        : compareNullableNumber(
            a.sortValues[sort.active],
            b.sortValues[sort.active],
            dir,
          ),
    );
  });

  onTableSortChange(sort: Sort): void {
    this.tableSort.set(
      sort.direction
        ? { active: sort.active as PipelineColumn, direction: sort.direction }
        : null,
    );
  }

  /** The cards of the table headers. The table of a period ends in rows of
   *  insights and sums many windows; the table of one investigation has
   *  trajectories of one window only. */
  readonly tableHeaderTips = computed<
    Readonly<Record<"part" | "count" | "share", DatatipModel>>
  >(() =>
    this.showInsights()
      ? {
          part: {
            title: "Category",
            summary:
              "A stage of the pipeline, a part of a stage or what the investigations found.",
          },
          count: {
            title: "Count",
            summary: "The trajectories or insights in the category.",
          },
          share: {
            title: "Share",
            summary:
              "The trajectories of the category as a share of all trajectories of the period.",
          },
        }
      : {
          part: {
            title: "Category",
            summary: "A stage of the pipeline or a part of a stage.",
          },
          count: {
            title: "Count",
            summary: "The trajectories in the category.",
          },
          share: {
            title: "Share",
            summary:
              "The trajectories of the category as a share of all trajectories in the window.",
          },
        },
  );

  readonly model = computed<PipelineModel>(() =>
    buildPipelineModel(this.counters(), this.showInsights()),
  );

  private readonly widthPx = observeElementWidth();

  /** The pipeline as a flow, where the sheet has the room for it; null
   *  where the bars of the stages are drawn. */
  readonly flow = computed<PipelineFlow | null>(() =>
    buildPipelineFlow(this.counters(), this.widthPx()),
  );

  /** The stages drawn as lines: all of them without the flow, and under the
   *  flow the insights, which are not trajectories. */
  readonly shownStages = computed<readonly PipelineStage[]>(() => {
    const stages = this.model().stages;
    return this.flow()
      ? stages.filter((stage) => stage.key === "insights")
      : stages;
  });

  /** The sentence shown in place of the stages, or null to draw them. */
  readonly emptySentence = computed<string | null>(() => {
    const text = this.emptyText();
    if (text) return text;
    return this.model().hasData ? null : "No trajectories in this period.";
  });

  /** The legend of the last stage: without a readout it stands on the line
   *  of the toggle. */
  readonly lastLegend = computed(() => {
    const last = this.model().stages.at(-1);
    return last && hasLegend(last) ? last.legend : [];
  });

  /** The legend on the line of the toggle of a pipeline without a readout. */
  readonly bottomLegend = computed<readonly ChartLegendItem[]>(
    () => this.flow()?.notes ?? this.lastLegend(),
  );

  readonly toggleLabel = computed(() => {
    return `View as ${this.showTable() ? "chart" : "table"}: ${this.chartName()}`;
  });

  /**
   * Checks whether a stage draws its legend under it.
   *
   * @param stage - The stage.
   * @returns True for a stage that has a legend, unless it is the last
   *   stage of a pipeline without a readout: the line of the toggle holds
   *   that one.
   */
  showsLegend(stage: PipelineStage): boolean {
    if (
      !this.showReadout() &&
      !this.flow() &&
      stage === this.model().stages.at(-1)
    ) {
      return false;
    }
    return hasLegend(stage);
  }

  /** A method, because the legend template gets its entries untyped. */
  resolveMarkClass(tone: ChartTone): string {
    return CHART_MARK_CLASS[tone];
  }

  toggleView(): void {
    this.showTable.update((shown) => !shown);
  }
}
