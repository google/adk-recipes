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
  computed,
  inject,
  input,
} from "@angular/core";
import { Router } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { loadInvestigationInsights } from "../../data/open-insights";
import { QueryCache } from "../../data/query-cache";
import { buildInvestigationInsightsKey } from "../../data/query-keys";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import { buildAgentScope, type InsightView } from "../../lib/aqua-types";
import { InsightsTableComponent } from "../../shared/insights-table.component";
import { buildInvestigationInsightsModel } from "../../shared/insights-table-model";

/**
 * The insights one investigation saw, in the table of the Insights page. The
 * numbers are those of this investigation only, and "New" marks an insight
 * it saw first. The insight page holds the actions on an insight.
 */
@Component({
  selector: "aqua-investigation-insights-section",
  imports: [
    ErrorStateComponent,
    InsightsTableComponent,
    LoadingStateComponent,
    SectionSheetComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (isShown()) {
      <aqua-section-sheet
        heading="Insights seen in this investigation"
        [padding]="hasRows() ? 'flush' : 'default'"
      >
        @if (hasRows()) {
          <aqua-insights-table
            [model]="model()"
            [listHref]="currentInvestigationHref()"
            ariaLabel="Insights seen in this investigation"
          />
        } @else if (insightsQuery.error(); as err) {
          <aqua-error-state
            leadIn="Couldn't load the insights of this investigation"
            [error]="err"
            (retry)="refresh()"
          />
        } @else if (insightsQuery.data()) {
          <p class="aqua-empty-line">{{ emptyText() }}</p>
        } @else {
          <aqua-loading-state
            label="Loading the insights of this investigation…"
            variant="inline"
            [rows]="3"
            [columns]="tableSkeletonColumns"
          />
        }
      </aqua-section-sheet>
    }
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* A block that is absent takes no room in the page's column. */
    :host:empty {
      display: none;
    }
  `,
})
export class InvestigationInsightsSectionComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly router = inject(Router);

  readonly investigationId = input.required<string>();
  /** The window of the investigation as the page prints it; null when it
   *  has none. */
  readonly windowRange = input<string | null>(null);
  /** The trajectories the window held; 0 when it is not known. */
  readonly trajectories = input(0);
  /** The UTC day of the investigation: the ages of its insights end there. */
  readonly day = input<string | null>(null);
  /** The sentence of the block when the investigation saw no insight. Null
   *  leaves the block out of the page until it has a row. */
  readonly emptyText = input<string | null>(null);

  readonly tableSkeletonColumns = [
    "minmax(0, 1fr)",
    "5.5rem",
    "6.5rem",
  ] as const;

  /** Where the page of an insight leads back to. Built from the id of the
   *  investigation, so it follows the page from one investigation to the
   *  next. */
  readonly currentInvestigationHref = computed(() =>
    this.router.serializeUrl(
      this.router.createUrlTree(["/investigations", this.investigationId()], {
        queryParams: this.agentContext.agentQueryParams() ?? undefined,
      }),
    ),
  );

  readonly insightsQuery = this.cache.watch<{ insights: InsightView[] }>(
    () =>
      buildInvestigationInsightsKey(
        buildAgentScope(this.agentContext.agentKey()),
        this.investigationId(),
      ),
    () =>
      loadInvestigationInsights(
        this.api,
        this.agentContext.agentKey(),
        this.investigationId(),
      ),
  );

  /** The rows in the columns of the Insights page. */
  readonly model = computed(() =>
    buildInvestigationInsightsModel(
      this.insightsQuery.data()?.insights ?? [],
      {
        id: this.investigationId(),
        windowRange: this.windowRange(),
        trajectories: this.trajectories(),
      },
      this.agentContext.shownName(),
      this.day(),
    ),
  );

  readonly hasRows = computed(() => this.model().rows.length > 0);

  readonly isShown = computed(
    () => this.emptyText() !== null || this.hasRows(),
  );

  refresh(): void {
    void this.insightsQuery.refresh();
  }
}
