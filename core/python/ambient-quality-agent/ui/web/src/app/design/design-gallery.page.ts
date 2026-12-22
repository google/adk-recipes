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

import {
  ChangeDetectionStrategy,
  Component,
  inject,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatButtonToggleModule } from "@angular/material/button-toggle";
import { MatTableModule } from "@angular/material/table";
import { HttpError, ReadTimeoutError } from "../lib/aqua-types";
import {
  buildDayBuckets,
  buildWeekBuckets,
  type ChartAxis,
  computeBucketRate,
  resolveCountAxis,
  resolveShareAxis,
} from "../lib/chart-buckets";
import {
  computeWindowPassRates,
  resolveComparisonWindows,
} from "../lib/comparison-windows";
import { DASHBOARD_DAYS, dayKey } from "../lib/day-buckets";
import { formatShare } from "../lib/estimates";
import { formatAquaNumber } from "../lib/formatters";
import {
  deriveAmbientVerdict,
  deriveInvestigationStatus,
  type StatusDisplay,
} from "../lib/status-display";
import { BarListComponent, type BarListRow } from "./bar-list.component";
import {
  type BarBucket,
  BarsPerDayChartComponent,
} from "./bars-per-day-chart.component";
import type { ChartLegendItem, ReadoutFact } from "./chart-types";
import { CodeComponent } from "./code.component";
import { ConfirmDialogService } from "./confirm-dialog.component";
import type { DatatipModel } from "./datatip.directive";
import { DiffComponent } from "./diff.component";
import { EmptyStateComponent } from "./empty-state.component";
import { ErrorStateComponent } from "./error-state.component";
import { type KpiItem, KpiStripComponent } from "./kpi-strip.component";
import { LoadingStateComponent } from "./loading-state.component";
import { MarkdownComponent } from "./markdown.component";
import { PageFrameComponent } from "./page-frame.component";
import { AquaDatePipe, AquaNumberPipe } from "./pipes";
import {
  type RateBucket,
  RateLineChartComponent,
} from "./rate-line-chart.component";
import { ScrollRegionComponent } from "./scroll-region.component";
import { SectionSheetComponent } from "./section-sheet.component";
import { ShareBarComponent } from "./share-bar.component";
import { SparklineComponent } from "./sparkline.component";
import { StatusDisplayComponent } from "./status-display.component";
import { TipLabelComponent } from "./tip-label.component";
import { UndoSnackbarService } from "./undo-snackbar.service";

/**
 * Local development gallery: samples of shared design components for visual
 * verification and for the end-to-end checks of the charts and the theme.
 */
@Component({
  selector: "aqua-design-gallery",
  imports: [
    BarListComponent,
    AquaDatePipe,
    AquaNumberPipe,
    BarsPerDayChartComponent,
    CodeComponent,
    DiffComponent,
    EmptyStateComponent,
    ErrorStateComponent,
    KpiStripComponent,
    LoadingStateComponent,
    MarkdownComponent,
    MatButtonModule,
    MatButtonToggleModule,
    MatTableModule,
    PageFrameComponent,
    RateLineChartComponent,
    ScrollRegionComponent,
    SectionSheetComponent,
    ShareBarComponent,
    SparklineComponent,
    StatusDisplayComponent,
    TipLabelComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="gallery-wrap">
      <aqua-page-frame
        heading="Design kit gallery"
        subtitle="Shared components rendered in all contract states"
        [refreshable]="true"
        refreshTooltip="Refresh gallery"
      >
        <aqua-kpi-strip [items]="kpis" ariaLabel="Sample KPI metrics" />

        <aqua-section-sheet
          heading="Status display"
          subtitle="Low-noise status grammar on a flat sheet"
        >
          <div class="row">
            @for (st of statuses; track st.key) {
              <aqua-status-display [status]="st" />
            }
          </div>
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Formatters"
          subtitle="Dates and tabular figures"
        >
          <div class="row aqua-tabular">
            <span>{{ sampleIso | aquaDate: "short" }}</span>
            <span>{{ 21721 | aquaNumber }}</span>
            <span>{{ 0.74 | aquaNumber: "percent" }}</span>
          </div>
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Pass rate per day"
          subtitle="One line at the measured width, with a readout line and a table view"
        >
          <aqua-rate-line-chart
            [buckets]="sampleRateBuckets"
            chartName="Pass rate per day"
            [restReadout]="sampleRateReadout"
            [tableColumns]="['Pass rate', 'Evaluated', 'All trajectories']"
          />
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Pass rate per week"
          subtitle="Week buckets on an axis from 0%, with a week alone and a week without a result"
        >
          <aqua-rate-line-chart
            [buckets]="sampleWeekBuckets"
            chartName="Pass rate per week"
            bucketNoun="Week"
            [tableColumns]="['Pass rate']"
          />
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Investigations per day"
          subtitle="One bar per day in two parts: done and failed. A day can be selected"
        >
          <aqua-bars-per-day-chart
            [buckets]="sampleInvestigationBuckets"
            chartName="Investigations per day"
            tone="positive"
            [ticks]="sampleInvestigationAxis.ticks"
            [legend]="sampleInvestigationLegend"
            [restReadout]="sampleInvestigationReadout"
            [tableColumns]="['Done', 'Failed']"
            [selectable]="true"
            [selectedKey]="sampleSelectedDay()"
            (bucketSelected)="toggleSampleDay($event)"
          />
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Impact per day"
          subtitle="Share of trajectories per day that show one insight"
        >
          <aqua-bars-per-day-chart
            [buckets]="sampleShareBuckets"
            chartName="Impact per day"
            [ticks]="sampleShareAxis.ticks"
            [tableColumns]="['Share']"
          />
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Share failed"
          subtitle="One bar per table row, between the numbers it shows"
        >
          <aqua-scroll-region class="aqua-chart-table-scroll" label="Share failed as a table">
            <table
              mat-table
              [dataSource]="sampleMetricRows"
              class="aqua-chart-table aqua-tabular"
              aria-label="Sample metrics"
            >
              <ng-container matColumnDef="metric">
                <th mat-header-cell *matHeaderCellDef>Metric</th>
                <td mat-cell *matCellDef="let row">{{ row.metric }}</td>
              </ng-container>
              <ng-container matColumnDef="failed">
                <th mat-header-cell *matHeaderCellDef>Failed</th>
                <td mat-cell *matCellDef="let row">
                  {{ row.failed }} of {{ row.evaluated }}
                </td>
              </ng-container>
              <ng-container matColumnDef="bar">
                <th mat-header-cell *matHeaderCellDef class="bar-cell">
                  <span class="aqua-sr-only">Share failed, as a bar</span>
                </th>
                <td mat-cell *matCellDef="let row" class="bar-cell">
                  <aqua-share-bar
                    [share]="row.failed / row.evaluated"
                    [label]="row.failed + ' of ' + row.evaluated + ' failed'"
                  />
                </td>
              </ng-container>
              <ng-container matColumnDef="share">
                <th mat-header-cell *matHeaderCellDef>Share</th>
                <td mat-cell *matCellDef="let row">
                  {{ row.failed / row.evaluated | aquaNumber: "percent" }}
                </td>
              </ng-container>
              <tr
                mat-header-row
                *matHeaderRowDef="sampleMetricColumns"
                class="aqua-chart-table-head"
              ></tr>
              <tr mat-row *matRowDef="let row; columns: sampleMetricColumns"></tr>
            </table>
          </aqua-scroll-region>
        </aqua-section-sheet>

        <aqua-section-sheet heading="Bar list">
          <aqua-bar-list
            ariaLabel="Open insights by sub-agent"
            [rows]="sampleBarRows"
            [monoLabels]="true"
          />
        </aqua-section-sheet>

        <aqua-section-sheet heading="Line in a row">
          <aqua-sparkline
            [values]="sampleSparkValues"
            label="Last 14 days: highest 4.5% on Dec 7, latest 4.3% on Dec 10"
          />
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Status in a table"
          subtitle="Warning and error status text on a table row"
          padding="flush"
        >
          <table
            mat-table
            [dataSource]="sampleStatusRows"
            aria-label="Sample investigations"
          >
            <ng-container matColumnDef="investigation">
              <th mat-header-cell *matHeaderCellDef>Investigation</th>
              <td mat-cell *matCellDef="let row">{{ row.investigation }}</td>
            </ng-container>
            <ng-container matColumnDef="status">
              <th mat-header-cell *matHeaderCellDef>Status</th>
              <td mat-cell *matCellDef="let row">
                <aqua-status-display [status]="row.status" />
              </td>
            </ng-container>
            <tr mat-header-row *matHeaderRowDef="sampleStatusColumns"></tr>
            <tr mat-row *matRowDef="let row; columns: sampleStatusColumns"></tr>
          </table>
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Markdown, code and diff"
          subtitle="Shared parser, Prism tokens and semantic diff colors"
        >
          <div class="stack">
            <aqua-markdown [markdown]="sampleMarkdown" size="condensed" />
            <aqua-code [code]="sampleCode" language="sql" />
            <aqua-diff [oldString]="sampleDiffOld" [newString]="sampleDiffNew" />
            <aqua-diff
              caption="app/config.py:12-13"
              [oldString]="sampleDiffOld"
              [newString]="sampleDiffNew"
            />
          </div>
        </aqua-section-sheet>

        <aqua-section-sheet
          heading="Dialogs, snackbars, segmented controls and hover tips"
          subtitle="Shared feedback and control patterns"
        >
          <div class="row">
            <mat-button-toggle-group
              aria-label="Sample view mode"
              [value]="sampleMode()"
              (change)="sampleMode.set($event.value)"
            >
              <mat-button-toggle value="all">All</mat-button-toggle>
              <mat-button-toggle value="scheduled">Scheduled</mat-button-toggle>
              <mat-button-toggle value="manual"
                >Manual</mat-button-toggle
              >
            </mat-button-toggle-group>
            <button type="button" matButton="filled">Primary action</button>
            <button type="button" matButton="outlined" (click)="openConfirm()">
              Open destructive confirm
            </button>
            <button type="button" matButton="tonal" (click)="openUndo()">
              Show undo snackbar
            </button>
            <aqua-tip-label label="Pass rate" [tip]="samplePassRateTip" />
          </div>
        </aqua-section-sheet>

        <aqua-section-sheet heading="Empty, error and loading states">
          <div class="stack">
            <aqua-empty-state
              heading="No insight matches"
              description="Clear the filters to see every open insight."
              icon="lightbulb"
              [compact]="true"
            >
              <button type="button" matButton="tonal" aquaEmptyActions>
                Clear filters
              </button>
            </aqua-empty-state>

            <aqua-error-state
              [error]="timeoutError"
              leadIn="Couldn't load the totals"
            />
            <aqua-error-state [error]="noDataError" />
            <aqua-loading-state label="Loading the overview…" variant="inline" [rows]="2" />
          </div>
        </aqua-section-sheet>
      </aqua-page-frame>
    </div>
  `,
  styles: `
    .gallery-wrap {
      padding: var(--app-space-xxl);
    }

    .row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-l);
    }

    .stack {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
    }

    /* The bar column keeps a readable width and stands in the middle of its
       row; a narrow window drops it, the numbers beside it stay. */
    .bar-cell {
      min-width: calc(3 * var(--app-space-xxxxl));
    }

    td.bar-cell {
      vertical-align: middle;
    }

    @media (max-width: 799px) {
      .bar-cell {
        display: none;
      }
    }
  `,
})
export class DesignGalleryPageComponent {
  private readonly confirmDialog = inject(ConfirmDialogService);
  private readonly undoSnackbar = inject(UndoSnackbarService);

  readonly galleryNow = Date.parse("2026-12-04T12:00:00Z");
  readonly sampleIso = "2026-12-03T19:00:00Z";
  readonly sampleMarkdown =
    "Investigate [recurring failures](/insights) without remote image tracking.";
  readonly sampleCode =
    "SELECT trace_id, status\nFROM `project.dataset.traces`\nWHERE status = 'ERROR';";
  readonly sampleDiffOld = "retry_limit = 1\ntimeout_s = 5\n";
  readonly sampleDiffNew = "retry_limit = 3\ntimeout_s = 15\n";
  readonly sampleDailyRows: readonly SampleDay[] = buildSampleDays();
  readonly sampleRateBuckets: readonly RateBucket[] = buildDayBuckets(
    this.sampleDailyRows,
    { span: SAMPLE_SPAN_DAYS, now: new Date(this.galleryNow) },
  ).map(({ key, label, row }) => {
    const judged = row
      ? row.trajectories_eval_passed + row.trajectories_eval_failed
      : 0;
    if (!row || judged === 0) {
      return {
        key,
        label,
        rate: null,
        description: "no investigation",
        cells: ["—", "—", "—"],
      };
    }
    const rate = row.trajectories_eval_passed / judged;
    const percent = formatAquaNumber(rate, "percent");
    const evaluated = formatAquaNumber(judged);
    const scanned = formatAquaNumber(row.trajectories_scanned);
    return {
      key,
      label,
      rate,
      description: `${percent} · ${evaluated} evaluated of ${scanned} trajectories`,
      cells: [percent, evaluated, scanned],
    };
  });
  readonly sampleRateReadout: readonly ReadoutFact[] = buildRateReadout(
    this.sampleDailyRows,
    dayKey(new Date(this.galleryNow)) as string,
  );
  readonly sampleInvestigationBuckets: readonly BarBucket[] = buildDayBuckets(
    this.sampleDailyRows,
    { span: DASHBOARD_DAYS, now: new Date(this.galleryNow) },
  ).map(({ key, label, row }) => {
    if (!row) {
      return {
        key,
        label,
        value: null,
        description: "no investigation",
        cells: ["—", "—"],
      };
    }
    const finished = `${row.investigations_done} done`;
    return {
      key,
      label,
      value: row.investigations_done,
      failed: row.investigations_failed,
      description:
        row.investigations_failed > 0
          ? `${finished}, ${row.investigations_failed} failed`
          : finished,
      cells: [
        String(row.investigations_done),
        String(row.investigations_failed),
      ],
    };
  });
  readonly sampleInvestigationAxis: ChartAxis = resolveCountAxis(
    Math.max(
      ...this.sampleInvestigationBuckets.map(
        (bucket) => (bucket.value ?? 0) + (bucket.failed ?? 0),
      ),
    ),
  );
  readonly sampleInvestigationLegend: readonly ChartLegendItem[] = [
    { label: "Done", tone: "positive" },
    { label: "Failed", tone: "failed" },
  ];
  readonly sampleInvestigationReadout: readonly ReadoutFact[] = [
    {
      label: "Done",
      value: formatAquaNumber(
        this.sampleInvestigationBuckets.reduce(
          (sum, bucket) => sum + (bucket.value ?? 0),
          0,
        ),
      ),
    },
    {
      label: "Failed",
      value: formatAquaNumber(
        this.sampleInvestigationBuckets.reduce(
          (sum, bucket) => sum + (bucket.failed ?? 0),
          0,
        ),
      ),
    },
  ];
  readonly sampleShareBuckets: readonly BarBucket[] = buildDayBuckets(
    this.sampleDailyRows,
    { span: SAMPLE_SPAN_DAYS, now: new Date(this.galleryNow) },
  ).map(({ key, label, row }, index) => {
    if (!row) {
      return {
        key,
        label,
        value: null,
        description: "no investigation",
        cells: ["—"],
      };
    }
    // The sample insight is first seen on the twelfth day and grows.
    const share = index < 11 ? 0 : (((index * 5) % 7) + index - 8) / 1000;
    return {
      key,
      label,
      value: share,
      description: `${formatShare(share)} of trajectories`,
      cells: [formatShare(share)],
    };
  });
  readonly sampleShareAxis: ChartAxis = resolveShareAxis(
    Math.max(...this.sampleShareBuckets.map((bucket) => bucket.value ?? 0)),
  );
  readonly sampleWeekBuckets: readonly RateBucket[] = buildWeekBuckets(
    buildSampleWeekRows(),
    { span: SAMPLE_WEEK_SPAN_DAYS, now: new Date(this.galleryNow) },
  ).map(({ key, label, rows }) => {
    const rate = computeBucketRate(rows);
    const percent = formatAquaNumber(rate, "percent");
    return {
      key,
      label,
      rate,
      description: rate === null ? "no investigation" : percent,
      cells: [percent],
    };
  });
  /** A gap on the days without a result, and one day at zero. */
  readonly sampleSparkValues: readonly (number | null)[] = [
    0.01,
    0.012,
    null,
    null,
    0.011,
    0.014,
    0,
    0.02,
    0.031,
    0.045,
    0.04,
    0.038,
    0.041,
    0.043,
  ];

  readonly sampleBarRows: readonly BarListRow[] = [
    {
      key: "travel_desk_agent",
      label: "travel_desk_agent",
      value: "9",
      share: 9 / 14,
      trackLabel: "9 of 14 open insights",
      detail: "Highest impact 4.0%",
    },
    {
      key: "expense_agent",
      label: "expense_agent",
      value: "3",
      share: 3 / 14,
      trackLabel: "3 of 14 open insights",
      detail: "Highest impact 4.3%",
    },
    {
      key: "policy_agent",
      label: "policy_agent",
      value: "2",
      share: 2 / 14,
      trackLabel: "2 of 14 open insights",
      detail: "Highest impact 2.7%",
    },
  ];

  readonly sampleMetricColumns = ["metric", "failed", "bar", "share"] as const;
  readonly sampleMetricRows = [
    { metric: "Answers within the travel policy", failed: 12, evaluated: 320 },
    { metric: "Confirms before booking", failed: 96, evaluated: 320 },
    { metric: "Keeps the destination", failed: 0, evaluated: 320 },
  ];
  readonly sampleStatusColumns = ["investigation", "status"] as const;
  readonly sampleStatusRows = [
    {
      investigation: "Dec 4, 6 AM – 12 PM · 9e66e898",
      status: deriveInvestigationStatus(
        { status: "running", created_at: "2026-12-04T08:00:00Z" },
        this.galleryNow,
      ),
    },
    {
      investigation: "Dec 3, 6 PM – Dec 4, 12 AM · 401f742e",
      status: deriveInvestigationStatus({ status: "failed" }),
    },
  ];
  readonly sampleMode = signal<"all" | "scheduled" | "manual">("all");
  readonly sampleSelectedDay = signal<string | null>(null);
  readonly timeoutError = new ReadTimeoutError("GET /api/overview");
  readonly noDataError = new HttpError("Not found: Table proj:ds.traces", 404);

  readonly kpis: readonly KpiItem[] = [
    {
      id: "pass-rate",
      label: "Pass rate",
      value: "74%",
      detail: "vs 71% in Nov 20 – Dec 3",
    },
    {
      id: "open-insights",
      label: "Open insights",
      value: "6",
      status: { key: "new", label: "New", presentation: "new-badge" },
      routerLink: "/insights",
    },
    {
      id: "monitoring",
      label: "Monitoring",
      value: "Watching",
      status: deriveAmbientVerdict("watching"),
    },
  ];

  readonly samplePassRateTip: DatatipModel = {
    title: "Pass rate",
    summary: "Share of the evaluated trajectories that pass their evaluation.",
  };

  readonly statuses: readonly StatusDisplay[] = [
    deriveAmbientVerdict("watching"),
    deriveInvestigationStatus({ status: "done" }),
    deriveInvestigationStatus(
      { status: "running", created_at: "2026-12-04T11:55:00Z" },
      this.galleryNow,
    ),
    deriveInvestigationStatus(
      { status: "running", created_at: "2026-12-04T08:00:00Z" },
      this.galleryNow,
    ),
    deriveInvestigationStatus({ status: "failed" }),
    { key: "new", label: "New", presentation: "new-badge" },
    { key: "recurring", label: "Recurring", presentation: "plain" },
  ];

  /** Selects a day of the sample chart; the same day again clears it. */
  toggleSampleDay(day: string): void {
    this.sampleSelectedDay.update((selected) =>
      selected === day ? null : day,
    );
  }

  openConfirm(): void {
    void this.confirmDialog.confirm({
      heading: "Delete this sample item?",
      message: "This demonstrates the destructive confirmation dialog.",
      confirmLabel: "Delete item",
      cancelLabel: "Keep item",
      destructive: true,
    });
  }

  openUndo(): void {
    this.undoSnackbar.showUndo("Sample item dismissed", {
      onUndo: () => {
        this.undoSnackbar.notify("Action undone");
      },
    });
  }
}

const SAMPLE_SPAN_DAYS = 31;

const SAMPLE_WEEK_SPAN_DAYS = 68;

/**
 * Ten sample weeks that end in the week of Dec 4: a week at 0% that stands
 * alone between two weeks without a result, and a last week at 100%, so the
 * line chart shows a dot on each edge of its plot.
 */
function buildSampleWeekRows(): Array<{
  day: string;
  passed: number;
  failed: number;
}> {
  const rates = [1, 0.9, null, 0, null, 0.3, 0.6, 0.8, 0.9, 1];
  const rows: Array<{ day: string; passed: number; failed: number }> = [];
  rates.forEach((rate, week) => {
    if (rate === null) return;
    // Mondays, from Sep 28 to Nov 30.
    const day = new Date(Date.UTC(2026, 8, 28 + week * 7))
      .toISOString()
      .slice(0, 10);
    rows.push({
      day,
      passed: Math.round(200 * rate),
      failed: 200 - Math.round(200 * rate),
    });
  });
  return rows;
}

/** One day of sample data, with the fields `/api/daily` returns. */
interface SampleDay {
  readonly day: string;
  readonly trajectories_scanned: number;
  readonly trajectories_eval_passed: number;
  readonly trajectories_eval_failed: number;
  readonly investigations_done: number;
  readonly investigations_failed: number;
}

/**
 * A month of sample days that ends on Dec 4: a steady pass rate that drops on
 * the last three days, one day without an investigation, and one failed
 * investigation.
 */
function buildSampleDays(): SampleDay[] {
  const days: SampleDay[] = [];
  for (let index = 0; index < SAMPLE_SPAN_DAYS; index++) {
    if (index === 9) continue;
    const day = new Date(Date.UTC(2026, 10, 4 + index))
      .toISOString()
      .slice(0, 10);
    const recent = index - (SAMPLE_SPAN_DAYS - 3);
    const rate =
      recent >= 0 ? 0.86 - recent * 0.04 : 0.92 + ((index * 7) % 5) / 100;
    const judged = 300 + ((index * 53) % 60);
    const passed = Math.round(judged * rate);
    days.push({
      day,
      trajectories_scanned: 600 + ((index * 137) % 400),
      trajectories_eval_passed: passed,
      trajectories_eval_failed: judged - passed,
      investigations_done: index === 20 ? 3 : 4,
      investigations_failed: index === 20 ? 1 : 0,
    });
  }
  return days;
}

/** The rest readout of the pass rate: the two windows and their rates. */
function buildRateReadout(
  days: readonly SampleDay[],
  today: string,
): ReadoutFact[] {
  const windows = resolveComparisonWindows(days, today);
  if (!windows) return [];
  const rates = computeWindowPassRates(windows);
  const facts = [
    {
      label: windows.now.range,
      value: formatAquaNumber(rates.now, "percent"),
    },
  ];
  if (windows.before) {
    facts.push({
      label: windows.before.range,
      value: formatAquaNumber(rates.before, "percent"),
    });
  }
  return facts;
}
