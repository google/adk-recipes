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

import { LiveAnnouncer } from "@angular/cdk/a11y";
import { Clipboard } from "@angular/cdk/clipboard";
import { NgTemplateOutlet } from "@angular/common";
import {
  ApplicationRef,
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  Injector,
  inject,
  input,
  linkedSignal,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatCardModule } from "@angular/material/card";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatMenuModule } from "@angular/material/menu";
import { MatTooltipModule } from "@angular/material/tooltip";
import { type Params, Router, RouterLink } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { ChatContextsService } from "../../data/chat-contexts.service";
import { ConversationsStore } from "../../data/conversations-store";
import { type OpenInsights, pruneOpenInsights } from "../../data/open-insights";
import {
  clearInsightPendingDismiss,
  markInsightPendingDismiss,
} from "../../data/pending-dismissals";
import { DEFAULT_STALE_TIME_MS, QueryCache } from "../../data/query-cache";
import { buildInsightKey, buildOpenInsightsKey } from "../../data/query-keys";
import { BarsPerDayChartComponent } from "../../design/bars-per-day-chart.component";
import type { DatatipModel } from "../../design/datatip.directive";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import { KpiStripComponent } from "../../design/kpi-strip.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { MarkdownComponent } from "../../design/markdown.component";
import { PageFrameComponent } from "../../design/page-frame.component";
import { AquaDatePipe } from "../../design/pipes";
import { RawJsonComponent } from "../../design/raw-json.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import { StatusDisplayComponent } from "../../design/status-display.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import { stripMarkdownForSummary } from "../../lib/aqa-markdown";
import {
  buildAgentHref,
  buildAgentScope,
  buildCounterQueryKey,
  type DailyTrends,
  type InsightDetail,
  type RootCause,
} from "../../lib/aqua-types";
import { resolveInsightFirstDay } from "../../lib/comparison-windows";
import { dayKey } from "../../lib/day-buckets";
import { formatPickedSignal } from "../../lib/estimates";
import {
  formatActionFailureSnackbar,
  isNotFoundError,
} from "../../lib/failure";
import {
  formatAquaDate,
  formatAquaNumber,
  formatNounCount,
  formatUtcDay,
} from "../../lib/formatters";
import { resolveSubAgent } from "../../lib/insight-agent";
import {
  type InsightChatThread,
  isChatContextLive,
  resolveInsightChats,
} from "../../lib/insight-chats";
import {
  DIAGNOSIS_READ_ONLY_SENTENCE,
  DIAGNOSIS_SENTENCE,
} from "../../lib/insight-helpers";
import { isAuthoritativeContextList } from "../../lib/lha-contexts";
import type { StatusDisplay } from "../../lib/status-display";
import { compareNewestFirst, formatShortTrajectoryId } from "../../lib/utils";
import { FindingPairComponent } from "../../shared/finding-pair.component";
import { InvestigationNameComponent } from "../../shared/investigation-name.component";
import { RootCauseRecordComponent } from "../../shared/root-cause-record.component";
import { anchorElementOnCollapse } from "../../shared/scroll-anchor";
import { DeploymentEffectsComponent } from "./deployment-effects.component";
import { DiagnoseInChatButtonComponent } from "./diagnose-in-chat-button.component";
import {
  buildEvidenceRows,
  buildImpactTiles,
  buildPerDayChart,
  type EvidenceGroup,
  type EvidenceRow,
  formatImpactReportLine,
  formatLifetimeCounts,
  groupEvidenceRows,
  resolveInsightImpact,
  resolveInsightState,
} from "./insight-detail-model";
import {
  DIAGNOSIS_NOT_LOADED_SENTENCE,
  findNewestRootCause,
  formatBugReport,
  isInsightDiagnosed,
  NOT_DIAGNOSED_SENTENCE,
} from "./insight-helpers";

/** UTC days of per-day figures: the chart per day shows 31 days. */
const DAILY_DAYS = 31;

const DEPLOYMENT_OPTIONS = { days: DAILY_DAYS, trigger: "ambient" } as const;

/** Example trajectories shown in "Evidence" before "Show all". */
const EVIDENCE_ROW_LIMIT = 5;

interface BackTarget {
  readonly path: readonly string[];
  readonly queryParams: Params;
  readonly label: string;
}

/**
 * Moves the focus to the link of an insight in the table that is on the
 * page, and brings it into view.
 *
 * @param insightId - The insight of the row.
 */
function focusInsightRow(insightId: string): void {
  const links = document.querySelectorAll<HTMLElement>("a[data-insight-id]");
  for (const link of links) {
    if (link.dataset["insightId"] === insightId) {
      link.focus();
      link.scrollIntoView?.({ block: "nearest" });
      return;
    }
  }
}

/** The state of an insight with a recorded diagnosis: the mark of a
 *  diagnosed row in the tables of insights. */
const DIAGNOSED_STATUS: StatusDisplay = {
  key: "diagnosed",
  label: "Diagnosed",
  icon: "check",
  presentation: "positive",
};

/**
 * The page of one insight (`/insights/:insightId`), all time: its impact
 * (two tiles), what the investigations saw ("What went wrong"), why it
 * happens ("Diagnosis"), one bar per UTC day and what it looks like
 * ("Evidence", one row per example trajectory), with a
 * filter-preserving back link, a not-found state, archived banners and
 * undoable dismiss.
 */
@Component({
  selector: "aqua-insight-detail",
  imports: [
    DeploymentEffectsComponent,
    KpiStripComponent,
    InvestigationNameComponent,
    AquaDatePipe,
    BarsPerDayChartComponent,
    DiagnoseInChatButtonComponent,
    EmptyStateComponent,
    ErrorStateComponent,
    FindingPairComponent,
    LoadingStateComponent,
    MarkdownComponent,
    MatButtonModule,
    MatCardModule,
    MatExpansionModule,
    MatIconModule,
    MatMenuModule,
    MatTooltipModule,
    NgTemplateOutlet,
    PageFrameComponent,
    RawJsonComponent,
    RootCauseRecordComponent,
    RouterLink,
    SectionSheetComponent,
    StatusDisplayComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-page-frame
      [heading]="pageHeading()"
      [subtitle]="pageSubtitle()"
      [backLink]="backTarget().path"
      [backQueryParams]="backTarget().queryParams"
      [backLabel]="backTarget().label"
      [refreshable]="true"
      [refreshing]="isRefreshing()"
      refreshTooltip="Refresh insight"
      (refresh)="refresh()"
    >
      <div aquaPageActions class="detail-actions">
        @if (detail(); as d) {
          @if (!viewerMode()) {
            <button
              type="button"
              matButton="outlined"
              matTooltip="Copy the bug report as Markdown"
              (click)="copyBugReport()"
            >
              <mat-icon
                matButtonIcon
                [svgIcon]="copiedReport() ? 'check' : 'bug_report'"
                aria-hidden="true"
              />
              <span>{{
                copiedReport() ? "Copied" : "Copy as bug report"
              }}</span>
            </button>

            <button
              type="button"
              mat-icon-button
              [matMenuTriggerFor]="moreActionsMenu"
              matTooltip="More actions"
              aria-label="More actions"
            >
              <mat-icon svgIcon="more_vert" aria-hidden="true" />
            </button>

            <mat-menu #moreActionsMenu="matMenu" xPosition="before">
              <button type="button" mat-menu-item (click)="copyPermalink()">
                <mat-icon svgIcon="content_copy" aria-hidden="true" />
                <span>Copy link</span>
              </button>
              @if (!isArchivedInsight()) {
                <button
                  type="button"
                  mat-menu-item
                  [disabled]="dismissing()"
                  [attr.aria-label]="'Dismiss insight: ' + pageHeading()"
                  (click)="dismiss()"
                >
                  <mat-icon svgIcon="visibility_off" aria-hidden="true" />
                  <span>{{
                    dismissing() ? "Dismissing…" : "Dismiss insight"
                  }}</span>
                </button>
              }
            </mat-menu>
          }
        }
      </div>

      @if (isInitialLoading()) {
        <aqua-section-sheet>
          <aqua-loading-state
            label="Loading the insight…"
            variant="inline"
            [rows]="4"
          />
        </aqua-section-sheet>
      } @else if (isNotFound()) {
        <aqua-section-sheet>
          <aqua-empty-state
            heading="Insight not found"
            [description]="
              'No insight with ID ' +
              insightId() +
              ' exists for this agent.'
            "
            icon="lightbulb"
          />
        </aqua-section-sheet>
      } @else if (queryError(); as err) {
        <aqua-error-state
          leadIn="Couldn't load the insight"
          placement="page"
          [error]="err"
          (retry)="refresh()"
        />
      } @else if (detail(); as d) {
        @if (mergedIntoId(); as targetId) {
          <div class="aqua-notice aqua-notice-neutral" role="status">
            <mat-icon svgIcon="merge" class="aqua-notice-icon" aria-hidden="true" />
            <div class="aqua-notice-copy">
              <p class="aqua-notice-title">This insight was merged</p>
              <p class="aqua-notice-body">
                Merged into
                <a
                  class="aqua-link"
                  [routerLink]="['/insights', targetId]"
                  [queryParams]="agentQueryParams()"
                  >insight {{ targetId }}</a
                >
                as a duplicate.
              </p>
            </div>
          </div>
        } @else if (isDismissedInsight()) {
          <div class="aqua-notice aqua-notice-neutral" role="status">
            <mat-icon
              svgIcon="visibility_off"
              class="aqua-notice-icon"
              aria-hidden="true"
            />
            <div class="aqua-notice-copy">
              <p class="aqua-notice-title">This insight was dismissed</p>
              <p class="aqua-notice-body">
                @if (dismissedAt(); as dismissedDate) {
                  Dismissed on {{ dismissedDate | aquaDate: "short" }}. It is no
                  longer in the list of open insights.
                } @else {
                  This insight is no longer in the list of open insights.
                }
              </p>
            </div>
          </div>
        }

        @if (impactTiles(); as tiles) {
          <aqua-kpi-strip [items]="tiles" ariaLabel="Impact of this insight" />
        }

        @if (explanationText(); as text) {
          <!-- What the investigations saw stands apart from the diagnosis,
               so the page never calls a description a cause. -->
          <aqua-section-sheet heading="What went wrong">
            <aqua-markdown [markdown]="text" size="condensed" />
          </aqua-section-sheet>
        }

        <aqua-section-sheet
          heading="Diagnosis"
          [bare]="!hasRootCause()"
          data-tour="insight-actions"
        >
          @if (hasRootCause() && !viewerMode()) {
            <div aquaSectionActions>
              <aqua-diagnose-in-chat-button
                [insightId]="d.insight.insight_id"
                [label]="d.insight.label"
                [ariaLabel]="'Diagnose again: ' + pageHeading()"
                [startsNewChat]="true"
                buttonText="Diagnose again"
              />
            </div>
          }

          @if (!hasRootCause()) {
            <div class="aqua-notice aqua-notice-neutral" role="note">
              <mat-icon
                svgIcon="info"
                class="aqua-notice-icon"
                aria-hidden="true"
              />
              <div class="aqua-notice-copy">
                <p class="aqua-notice-title">Not diagnosed yet</p>
                <p class="aqua-notice-body">
                  {{ notDiagnosedSentence }}
                  @if (!viewerMode()) {
                    {{ diagnosisHint }}
                  }
                </p>
              </div>
              @if (!viewerMode()) {
                <div class="aqua-notice-action">
                  <aqua-diagnose-in-chat-button
                    [insightId]="d.insight.insight_id"
                    [label]="d.insight.label"
                    [ariaLabel]="'Diagnose in chat: ' + pageHeading()"
                    [rootCauseContextIds]="rootCauseContextIds()"
                    [rootCauseTimestamps]="rootCauseTimestamps()"
                    emphasis="primary"
                    buttonText="Diagnose in chat"
                  />
                </div>
              }
            </div>
          } @else {
            <div class="diagnosis">
              <!-- The state stands first, with the mark a diagnosed row
                   has in the tables of insights. -->
              <p
                class="diagnosis-state aqua-status-lead"
                data-testid="diagnosis-record"
              >
                <aqua-status-display [status]="diagnosedStatus" />&ngsp;
                @if (currentRecord(); as record) {
                  <span class="diagnosis-meta">
                    <time [attr.datetime]="record.created_at">{{
                      record.created_at | aquaDate
                    }}</time>
                    @if (record.agent_revision) {
                      <span>
                        for revision
                        <span class="aqua-mono">{{ record.agent_revision }}</span>
                      </span>
                    }
                    @if (!viewerMode() && isRecordChatLive(record)) {
                      <span> · </span>
                      <a
                        class="aqua-link"
                        [routerLink]="['/c']"
                        [queryParams]="buildChatQueryParams(record.context_id!)"
                        >Open the chat</a
                      >
                    }
                  </span>
                }
              </p>
              @if (currentRecord(); as record) {
                <aqua-root-cause-record [record]="record" />
              } @else {
                <p class="aqua-empty-line" data-testid="diagnosis-not-loaded">
                  {{ diagnosisNotLoadedSentence }}
                </p>
              }
            </div>
          }
        </aqua-section-sheet>

        @if (hasRootCause() && hasDiagnosisPanels()) {
          <div class="diagnosis-panels">
            @if (olderRootCauses().length > 0) {
              <mat-expansion-panel>
                <mat-expansion-panel-header>
                  <mat-panel-title>Earlier diagnoses&ngsp;</mat-panel-title>
                  <mat-panel-description>
                    {{ olderRootCauses().length }}
                    {{ olderRootCauses().length === 1 ? "diagnosis" : "diagnoses" }}
                  </mat-panel-description>
                </mat-expansion-panel-header>
                <ng-template matExpansionPanelContent>
                  <div class="older-rc-list">
                    @for (older of olderRootCauses(); track older.root_cause_id) {
                      <div class="older-rc-item">
                        <div class="rc-meta">
                          <time [attr.datetime]="older.created_at">{{
                            older.created_at | aquaDate
                          }}</time>
                          @if (older.agent_revision) {
                            <span class="aqua-mono">{{
                              older.agent_revision
                            }}</span>
                          }
                        </div>
                        <aqua-root-cause-record [record]="older" />
                      </div>
                    }
                  </div>
                </ng-template>
              </mat-expansion-panel>
            }

            @if (!viewerMode() && liveChats().length > 0) {
              <mat-expansion-panel>
                <mat-expansion-panel-header>
                  <mat-panel-title>Chats about this insight&ngsp;</mat-panel-title>
                  <mat-panel-description>
                    {{ liveChats().length }}
                    {{ liveChats().length === 1 ? "chat" : "chats" }}
                  </mat-panel-description>
                </mat-expansion-panel-header>
                <ul class="chat-thread-list">
                  @for (chat of liveChats(); track chat.id) {
                    <li class="chat-thread-item">
                      <a
                        class="chat-thread-link aqua-link"
                        [routerLink]="['/c']"
                        [queryParams]="buildChatQueryParams(chat.id)"
                        >{{ chat.title }}</a
                      >
                      @if (chat.lastUpdated > 0) {
                        <span class="thread-time">{{
                          formatUpdated(chat.lastUpdated)
                        }}</span>
                      }
                    </li>
                  }
                </ul>
              </mat-expansion-panel>
            }
          </div>
        }

        @if (perDayChart(); as chart) {
          <aqua-section-sheet
            [heading]="chart.heading"
            [headingTip]="chart.headingTip"
          >
            @if (chart.emptyText; as emptyText) {
              <p class="aqua-empty-line">{{ emptyText }}</p>
            } @else {
              <aqua-bars-per-day-chart
                [chartName]="chart.heading"
                [buckets]="chart.buckets"
                [ticks]="chart.ticks"
                [restReadout]="chart.restReadout"
                [tableColumns]="chart.tableColumns"
                [tableColumnTips]="chart.tableColumnTips"
                [legend]="chart.legend"
              />
            }
          </aqua-section-sheet>

          @if (chart.deploymentEffects.length > 0) {
            <aqua-section-sheet
              heading="Before and after a deployment"
              [headingTip]="deploymentEffectsTip"
              padding="flush"
            >
              <aqua-deployment-effects [rows]="chart.deploymentEffects" />
            </aqua-section-sheet>
          }
        }

        <aqua-section-sheet
          heading="Evidence"
          [headingTip]="evidenceTip"
          [bare]="evidenceGroups().length > 0"
          [padding]="evidenceRows().length > 0 ? 'flush' : 'default'"
          data-tour="insight-evidence"
        >
          @if (evidenceRows().length === 0) {
            <p class="aqua-empty-line">
              No trajectory was kept as evidence for this insight.
            </p>
          } @else {
            @if (evidenceGroups().length > 0) {
              <div class="evidence-stream" role="region" aria-label="Evidence">
                @for (group of evidenceGroups(); track group.key) {
                  <section class="evidence-group">
                    <div class="evidence-group-head">
                      <!-- The kind icon of a heading that is a link stands
                           inside the link, so the link answers the pointer
                           over the icon and the icon opens what it names. -->
                      <ng-template #groupIcon>
                        @if (resolveEvidenceIcon(group); as iconName) {
                          <span class="aqua-icon-slot" aria-hidden="true">
                            <mat-icon
                              class="aqua-kind-icon"
                              [svgIcon]="iconName"
                              aria-hidden="true"
                            />
                          </span>
                        }
                      </ng-template>
                      <h3 class="aqua-card-heading aqua-kind-line">
                        @if (group.investigationId) {
                          <a
                            class="evidence-group-link aqua-kind-line"
                            [routerLink]="[
                              '/investigations',
                              group.investigationId,
                            ]"
                            [queryParams]="agentQueryParams()"
                          >
                            <ng-container [ngTemplateOutlet]="groupIcon" />
                            <span class="aqua-link"
                              ><span class="aqua-sr-only">Investigation </span
                              ><aqua-investigation-name
                                [investigationId]="group.investigationId"
                                [recordedAt]="group.createdAt"
                            /></span>
                          </a>
                        } @else if (group.chatContextId && !viewerMode()) {
                          <a
                            class="evidence-group-link aqua-kind-line"
                            [routerLink]="['/c']"
                            [queryParams]="buildChatQueryParams(group.chatContextId)"
                          >
                            <ng-container [ngTemplateOutlet]="groupIcon" />
                            <span class="aqua-link">Recorded in chat</span>
                          </a>
                        } @else {
                          <ng-container [ngTemplateOutlet]="groupIcon" />
                          @if (group.recordedInChat) {
                            Recorded in chat
                          } @else {
                            {{ formatDay(group.createdAt) }}
                          }
                        }
                      </h3>
                      <span class="aqua-pill evidence-group-count aqua-tabular">{{
                        formatNumber(group.totalCount)
                      }}</span>
                    </div>
                    <mat-card appearance="raised" class="evidence-card">
                      <ul class="evidence-list">
                        @for (
                          row of group.rows;
                          track row.trajectoryId ?? $index
                        ) {
                          <li
                            class="evidence-item"
                            animate.enter="aqua-enter-fade"
                          >
                            <aqua-finding-pair
                              class="evidence-body"
                              [actual]="row.actual"
                              [expected]="row.expected"
                            />
                            <div class="evidence-meta">
                              @if (row.trajectoryId && row.investigationId) {
                                <a
                                  class="aqua-link aqua-mono evidence-conv"
                                  [routerLink]="[
                                    '/investigations',
                                    row.investigationId,
                                    'trajectories',
                                    row.trajectoryId,
                                  ]"
                                  [queryParams]="trajectoryQueryParams()"
                                  [matTooltip]="row.trajectoryId"
                                  [matTooltipDisabled]="
                                    !isShortenedTrajectoryId(row.trajectoryId)
                                  "
                                  >{{ formatTrajectoryId(row.trajectoryId) }}</a
                                >
                              } @else if (row.trajectoryId) {
                                <span
                                  class="aqua-mono evidence-conv"
                                  [matTooltip]="row.trajectoryId"
                                  [matTooltipDisabled]="
                                    !isShortenedTrajectoryId(row.trajectoryId)
                                  "
                                  >{{ formatTrajectoryId(row.trajectoryId) }}</span
                                >
                              } @else {
                                <span class="aqua-mono evidence-conv">—</span>
                              }
                              @if (row.signals.length > 0) {
                                <ul
                                  class="evidence-signals"
                                  aria-label="Sampling signals"
                                >
                                  @for (
                                    signal of row.signals;
                                    track signal.key
                                  ) {
                                    <li
                                      class="aqua-pill signal-pill"
                                      tabindex="0"
                                      [matTooltip]="signal.description"
                                    >
                                      {{ formatSignal(signal) }}
                                    </li>
                                  }
                                </ul>
                              }
                            </div>
                          </li>
                        }
                      </ul>
                    </mat-card>
                  </section>
                }
              </div>
            } @else if (bareEvidence().length > 0) {
              <!-- Only trajectories without a finding text exist: keep them
                   in the sheet so the Evidence sheet itself is never empty. -->
              <div class="evidence-bare">
                <div class="fold-line">
                  <span class="fold-summary">{{ bareSummary() }}</span>
                  <button
                    type="button"
                    matButton="text"
                    [attr.aria-expanded]="bareOpen()"
                    [attr.aria-label]="
                      (bareOpen() ? 'Hide' : 'Show') +
                      ' the trajectories without finding text'
                    "
                    (click)="bareOpen.set(!bareOpen())"
                  >
                    {{ bareOpen() ? "Hide" : "Show" }}
                  </button>
                </div>
                @if (bareOpen()) {
                  <ng-container [ngTemplateOutlet]="bareTrajectoryList" />
                }
              </div>
            }
            <div
              class="evidence-foot"
              [class.evidence-foot-bare]="evidenceGroups().length > 0"
            >
              <p class="evidence-note">{{ evidenceNote() }}</p>
              @if (textEvidence().length > shownEvidence().length) {
                <button
                  type="button"
                  matButton="text"
                  (click)="showAllEvidence.set(true)"
                >
                  Show all {{ formatNumber(textEvidence().length) }}
                </button>
              } @else if (canCollapseEvidence()) {
                <button
                  type="button"
                  matButton="text"
                  (click)="collapseEvidence($event)"
                >
                  Show less
                </button>
              }
            </div>
          }
        </aqua-section-sheet>

        <ng-template #bareTrajectoryList>
          <ul
            class="bare-list"
            aria-label="Trajectories without finding text"
          >
            @for (row of bareEvidence(); track $index) {
              <li>
                @if (row.trajectoryId && row.investigationId) {
                  <a
                    class="aqua-link aqua-mono"
                    [routerLink]="[
                      '/investigations',
                      row.investigationId,
                      'trajectories',
                      row.trajectoryId,
                    ]"
                    [queryParams]="trajectoryQueryParams()"
                    [matTooltip]="row.trajectoryId"
                    [matTooltipDisabled]="
                      !isShortenedTrajectoryId(row.trajectoryId)
                    "
                    >{{ formatTrajectoryId(row.trajectoryId) }}</a
                  >
                } @else if (row.trajectoryId) {
                  <span
                    class="aqua-mono"
                    [matTooltip]="row.trajectoryId"
                    [matTooltipDisabled]="
                      !isShortenedTrajectoryId(row.trajectoryId)
                    "
                    >{{ formatTrajectoryId(row.trajectoryId) }}</span
                  >
                } @else {
                  <span class="aqua-mono">—</span>
                }
                @if (row.investigationId) {
                  <span aria-hidden="true"> · </span>
                  <a
                    class="bare-investigation aqua-kind-line"
                    [routerLink]="['/investigations', row.investigationId]"
                    [queryParams]="agentQueryParams()"
                  >
                    <span class="aqua-icon-slot" aria-hidden="true">
                      <mat-icon
                        class="aqua-kind-icon"
                        svgIcon="science"
                        aria-hidden="true"
                      />
                    </span>
                    <span class="aqua-link"
                      ><span class="aqua-sr-only">Investigation </span
                      ><aqua-investigation-name
                        [investigationId]="row.investigationId"
                        [recordedAt]="row.createdAt"
                    /></span>
                  </a>
                } @else if (row.chatContextId && !viewerMode()) {
                  <span aria-hidden="true"> · </span>
                  <a
                    class="aqua-link bare-investigation"
                    [routerLink]="['/c']"
                    [queryParams]="buildChatQueryParams(row.chatContextId)"
                    >Recorded in chat</a
                  >
                } @else if (row.recordedInChat) {
                  <span aria-hidden="true"> · </span>Recorded in chat
                }
              </li>
            }
          </ul>
        </ng-template>

        <div class="detail-panels">
          @if (textEvidence().length > 0 && bareEvidence().length > 0) {
            <mat-expansion-panel class="bare-panel">
              <mat-expansion-panel-header>
                <mat-panel-title>
                  Trajectories without finding text
                </mat-panel-title>
                <mat-panel-description>
                  {{ barePanelDescription() }}
                </mat-panel-description>
              </mat-expansion-panel-header>
              <ng-template matExpansionPanelContent>
                <ng-container [ngTemplateOutlet]="bareTrajectoryList" />
              </ng-template>
            </mat-expansion-panel>
          }

          <mat-expansion-panel (opened)="rawExpanded.set(true)">
            <mat-expansion-panel-header>
              <mat-panel-title>Raw insight&ngsp;</mat-panel-title>
              <mat-panel-description>
                full JSON payload for {{ insightId() }}
              </mat-panel-description>
            </mat-expansion-panel-header>
            @if (rawExpanded()) {
              <aqua-raw-json [code]="rawJson()" label="Raw insight JSON" />
            }
          </mat-expansion-panel>
        </div>
      }
    </aqua-page-frame>
  `,
  styles: `
    /* Its children are items of the row of page actions, so they wrap one
       by one with Refresh. */
    .detail-actions {
      display: contents;
    }

    .detail-actions:empty {
      display: none;
    }

    .diagnosis {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
      color: var(--mat-sys-on-surface);
    }

    /* The state of the diagnosis and what is known of it, on one line that
       wraps: the word in the size of the text under it. */
    .diagnosis-state {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: var(--app-space-xs) var(--app-space-s);
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .diagnosis-meta {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* Standalone panels stand 24px under the block above them, as on every
       page, and 12px apart. */
    .diagnosis-panels,
    .detail-panels {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      min-width: 0;
      margin-top: calc(var(--app-space-xxl) - var(--app-space-l));
    }

    .chat-thread-list {
      margin: 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .chat-thread-item {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: var(--app-space-xs) var(--app-space-m);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .chat-thread-link {
      min-width: 0;
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }

    .thread-time {
      font-size: var(--mat-sys-body-small-size);
      color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .rc-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-m);
      margin-bottom: var(--app-space-m);
      font-size: var(--mat-sys-body-small-size);
      color: var(--mat-sys-on-surface-variant);
    }

    .older-rc-list {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .older-rc-item {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      padding-top: var(--app-space-m);
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);

      &:first-child {
        padding-top: 0;
        border-top: 0;
      }
    }

    .evidence-stream {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
    }

    .evidence-group {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      min-width: 0;
    }

    /* Group heading above its own flat card, matching the Insights table. */
    .evidence-group-head {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-xs) var(--app-space-s);
      min-height: var(--app-button-height-small);
    }

    /* The underline is on the name, after the icon of what opens. */
    .evidence-group-link {
      color: var(--mat-sys-on-surface);
      text-decoration: none;
    }


    .evidence-card {
      padding: 0;
      overflow: hidden;
      min-width: 0;
    }

    .evidence-list {
      margin: 0;
      padding: 0;
      list-style: none;
    }

    /* Full-width balanced row: finding prose takes the remaining width on
       the left; trajectory link and signal badges anchor the right edge,
       with the link on the baseline of the first line of the prose. */
    .evidence-item {
      display: grid;
      grid-template-columns: minmax(0, 1fr) auto;
      align-items: baseline;
      column-gap: var(--app-space-xl);
      row-gap: var(--app-space-s);
      padding: var(--app-space-m) var(--app-space-l);
      border-bottom: var(--app-border-width) solid
        var(--mat-sys-outline-variant);
    }

    .evidence-item:last-child {
      border-bottom: 0;
    }

    .evidence-body {
      min-width: 0;
    }

    .evidence-meta {
      display: flex;
      flex-direction: column;
      align-items: flex-end;
      gap: var(--app-space-xs);
      max-width: 22rem;
      min-width: 0;
    }

    .evidence-conv {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
      white-space: nowrap;
    }

    .evidence-signals {
      display: flex;
      flex-wrap: wrap;
      justify-content: flex-end;
      align-items: center;
      gap: var(--app-space-xs);
      margin: 0;
      padding: 0;
      list-style: none;
    }

    .evidence-foot {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s) var(--app-space-l);
      min-height: var(--app-button-height-small);
      padding: var(--app-space-s) var(--app-space-l);
      /* The footer starts one button padding before the text and the
         sentence one after, so "Show all" starts flush with the sentence
         when it wraps under it. */
      padding-inline-start: calc(var(--app-space-l) - var(--app-space-m));
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    /* Under the card: the sentence starts where the text of the card
       starts, and the button ends at the edge of the card. */
    .evidence-foot-bare {
      margin-top: var(--app-space-m);
      padding: 0;
      margin-inline-start: calc(var(--app-space-l) - var(--app-space-m));
      border-top: 0;
    }

    .evidence-foot > .evidence-note {
      margin: 0;
      margin-inline-start: var(--app-space-m);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .evidence-foot > button {
      padding-inline: var(--app-space-m);
    }

    /* Fallback inside the sheet when every occurrence lacks finding text. */
    .evidence-bare {
      padding: var(--app-space-m) var(--app-space-l);
      color: var(--mat-sys-on-surface-variant);
    }

    .fold-line {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0 var(--app-space-xs);
      min-width: 0;
      margin-inline-start: calc(-1 * var(--app-space-m));
    }

    /* No least width: the label of a short button would be centered in it
       and stand off the text above. */
    .fold-line > button {
      min-width: 0;
      padding-inline: var(--app-space-m);
    }

    .fold-summary {
      min-width: 0;
      margin-inline-start: var(--app-space-m);
    }

    .bare-list {
      display: flex;
      flex-wrap: wrap;
      gap: var(--app-space-s) var(--app-space-xxl);
      margin: var(--app-space-s) 0 0;
      padding: 0;
      list-style: none;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .bare-panel .bare-list {
      margin-top: 0;
    }

    .bare-list li {
      white-space: nowrap;
    }

    .bare-investigation {
      color: var(--mat-sys-on-surface-variant);
    }

    /* The underline is on the name, after the icon of what opens. */
    .bare-investigation.aqua-kind-line {
      text-decoration: none;
    }

    @media (max-width: 799px) {
      .evidence-item {
        grid-template-columns: minmax(0, 1fr);
      }

      .evidence-meta {
        flex-direction: row;
        flex-wrap: wrap;
        align-items: center;
        gap: var(--app-space-xs) var(--app-space-m);
        max-width: none;
      }

      .evidence-signals {
        justify-content: flex-start;
      }
    }

    @media (max-width: 599px) {
      .evidence-item,
      .evidence-bare {
        padding-inline: var(--app-space-l);
      }

      .evidence-foot:not(.evidence-foot-bare) {
        padding-inline: calc(var(--app-space-l) - var(--app-space-m))
          var(--app-space-l);
      }
    }
  `,
})
export class InsightDetailComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly conversationsStore = inject(ConversationsStore);
  private readonly clipboard = inject(Clipboard);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly router = inject(Router);
  private readonly destroyRef = inject(DestroyRef);
  private readonly injector = inject(Injector);
  private readonly appInjector = inject(ApplicationRef).injector;

  readonly insightId = input.required<string>();

  readonly evidenceTip: DatatipModel = {
    title: "Evidence",
    summary:
      "Trajectories that show the insight, grouped by investigation, newest first. Each investigation keeps up to 10 trajectories with finding text.",
  };

  readonly viewerMode = this.agentContext.viewerMode;
  readonly copiedReport = signal(false);
  readonly dismissing = signal(false);
  readonly rawExpanded = signal(false);
  /** Every row of "Evidence" is shown; a new insight folds the table again. */
  readonly showAllEvidence = linkedSignal<string, boolean>({
    source: () => this.insightId(),
    computation: () => false,
  });
  /** The trajectories without a finding text are listed. */
  readonly bareOpen = linkedSignal<string, boolean>({
    source: () => this.insightId(),
    computation: () => false,
  });
  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  private reportTimer: ReturnType<typeof setTimeout> | null = null;
  private readonly capturedListState = this.readListStateFromNav();

  private readonly detailRef = this.cache.watch<InsightDetail>(
    () =>
      buildInsightKey(
        buildAgentScope(this.agentContext.agentKey()),
        this.insightId(),
      ),
    () =>
      this.api.getInsight(this.agentContext.agentKey(), this.insightId(), {
        dailyDays: DAILY_DAYS,
        dailyTrigger: "ambient",
      }),
  );

  /** The deployments of the agent, for the marks above the chart per day:
   *  the read of the Overview, so both pages share one entry of the cache.
   *  Without an answer the chart has no marks. */
  private readonly dailyRef = this.cache.watch<DailyTrends>(
    () =>
      buildCounterQueryKey(
        this.agentContext.agentKey(),
        "daily",
        DEPLOYMENT_OPTIONS,
      ),
    () =>
      this.api.getDailyTrends(this.agentContext.agentKey(), DEPLOYMENT_OPTIONS),
    { staleTime: DEFAULT_STALE_TIME_MS },
  );

  private readonly chatContexts = inject(ChatContextsService);
  private readonly serverContexts = this.chatContexts.serverChats;

  readonly detail = this.detailRef.data;

  readonly queryError = computed(() => {
    const state = this.detailRef.state();
    return state.status === "error" ? state.error : undefined;
  });

  /** Treats HTTP 404 and backend not-found error payloads as a quiet empty state. */
  readonly isNotFound = computed(() => {
    const err = this.queryError();
    if (!err) return false;
    return isNotFoundError(err, "insight");
  });

  readonly isInitialLoading = computed(() => {
    const state = this.detailRef.state();
    return (
      (state.status === "idle" || state.status === "loading") &&
      state.data === undefined
    );
  });

  /** Restores the filtered/paginated list or investigation URL when navigating back. */
  readonly backTarget = computed<BackTarget>(() => {
    const raw = this.capturedListState.href;
    if (raw?.startsWith("/insights")) {
      const parsed = this.router.parseUrl(raw);
      return {
        path: ["/insights"],
        queryParams: parsed.queryParams,
        label: "Insights",
      };
    }
    if (raw?.startsWith("/investigations/")) {
      const parsed = this.router.parseUrl(raw);
      const segments =
        parsed.root.children["primary"]?.segments.map((s) => s.path) ?? [];
      if (segments.length >= 2) {
        return {
          path: ["/", ...segments],
          queryParams: parsed.queryParams,
          label: "Investigation",
        };
      }
    }
    return {
      path: ["/insights"],
      queryParams: this.agentContext.agentQueryParams(),
      label: "Insights",
    };
  });

  readonly dismissedAt = computed<string | null>(() => {
    const ins = this.detail()?.insight;
    return typeof ins?.dismissed_at === "string" && ins.dismissed_at.trim()
      ? ins.dismissed_at
      : null;
  });

  readonly mergedIntoId = computed<string | null>(() => {
    const ins = this.detail()?.insight;
    return typeof ins?.merged_into_insight_id === "string" &&
      ins.merged_into_insight_id.trim()
      ? ins.merged_into_insight_id
      : null;
  });

  readonly isDismissedInsight = computed(() => {
    const status = String(this.detail()?.insight.status ?? "").toUpperCase();
    return Boolean(this.dismissedAt() || status === "DISMISSED");
  });

  readonly isArchivedInsight = computed(() =>
    Boolean(this.mergedIntoId() || this.isDismissedInsight()),
  );

  /** The newest occurrence, by the order of "Evidence" and of the bug
   *  report: the server may send an older one first. */
  private readonly latestOccurrence = computed(
    () =>
      [...(this.detail()?.occurrences ?? [])].sort((a, b) =>
        compareNewestFirst(a.created_at, b.created_at),
      )[0],
  );

  readonly allRootCauses = computed<readonly RootCause[]>(() => {
    const d = this.detail();
    if (!d) return [];
    if (d.root_causes.length > 0) return d.root_causes;
    return d.occurrences.flatMap((o) => o.root_causes ?? []);
  });

  readonly currentRecord = computed<RootCause | undefined>(() =>
    findNewestRootCause(this.allRootCauses()),
  );

  readonly olderRootCauses = computed<readonly RootCause[]>(() => {
    const newest = this.currentRecord();
    if (!newest) return [];
    return this.allRootCauses()
      .filter((r) => r.root_cause_id !== newest.root_cause_id)
      .sort((a, b) => b.created_at.localeCompare(a.created_at));
  });

  readonly rootCauseTimestamps = computed<ReadonlyMap<string, number>>(() => {
    const map = new Map<string, number>();
    for (const r of this.allRootCauses()) {
      const cid = r.context_id?.trim();
      if (!cid) continue;
      const stamp = Date.parse(r.created_at) || 0;
      const prev = map.get(cid) ?? 0;
      if (stamp > prev) map.set(cid, stamp);
    }
    return map;
  });

  readonly rootCauseContextIds = computed<readonly string[]>(() => {
    const insight = this.detail()?.insight;
    return [
      ...new Set([
        ...(insight?.root_cause_context_ids ?? []),
        ...this.rootCauseTimestamps().keys(),
      ]),
    ];
  });

  /** Diagnosed as the tables of insights and the bug report count it. */
  readonly hasRootCause = computed(() => {
    const insight = this.detail()?.insight;
    return insight ? isInsightDiagnosed(insight) : false;
  });

  /** The label as the heading, so the diagnosis is not repeated in it. */
  readonly pageHeading = computed(() => {
    const insight = this.detail()?.insight;
    if (!insight) return "Insight";
    const shortTitle = insight.refined_label || insight.label;
    // A label is one line, as its row renders it; a diagnosis is a text.
    return shortTitle
      ? stripMarkdownForSummary(shortTitle, { inline: true })
      : stripMarkdownForSummary(insight.diagnosis);
  });

  /** The scope of the page, said once: one insight. */
  readonly pageSubtitle = computed<string | null>(() => {
    const insight = this.detail()?.insight;
    if (!insight) return null;
    const state = resolveInsightState(insight, this.detail()?.daily_totals);
    const firstDay = resolveInsightFirstDay(insight);
    const lastDay = dayKey(insight.last_investigation_at);
    return [
      state,
      resolveSubAgent(insight) ?? insight.observed_agent_key,
      firstDay ? `first seen ${formatUtcDay(firstDay)}` : null,
      lastDay ? `last seen ${formatUtcDay(lastDay)}` : null,
      // The strip says the counts of the days of its impact; without it
      // the line keeps the counts over the lifetime.
      this.impact() ? null : formatLifetimeCounts(insight),
    ]
      .filter(Boolean)
      .join(" · ");
  });

  /** What the investigations saw the agent do wrong: the text of the
   *  insight, or of its latest occurrence. It is not the cause. */
  readonly explanationText = computed(() => {
    const d = this.detail();
    if (!d) return "";
    return d.insight.diagnosis || this.latestOccurrence()?.diagnosis || "";
  });

  readonly diagnosedStatus = DIAGNOSED_STATUS;
  readonly notDiagnosedSentence = NOT_DIAGNOSED_SENTENCE;
  readonly diagnosisNotLoadedSentence = DIAGNOSIS_NOT_LOADED_SENTENCE;
  /** What "Diagnose in chat" does, beside the action. */
  readonly diagnosisHint =
    `${DIAGNOSIS_SENTENCE} ${DIAGNOSIS_READ_ONLY_SENTENCE}`;

  /** True when a panel stands under the Diagnosis sheet. */
  readonly hasDiagnosisPanels = computed(
    () =>
      this.olderRootCauses().length > 0 ||
      (!this.viewerMode() && this.liveChats().length > 0),
  );

  /** The impact of the insight: the strip of two tiles is shown for it. */
  readonly impact = computed(() => {
    const d = this.detail();
    return d ? resolveInsightImpact(d.insight, d.daily_totals) : null;
  });

  readonly impactTiles = computed(() => {
    const impact = this.impact();
    return impact ? buildImpactTiles(impact) : null;
  });

  readonly deploymentEffectsTip: DatatipModel = {
    title: "Before and after a deployment",
    summary:
      "The share of this insight between the deployments of the agent, for the days of the chart above. When a fix worked, the share drops after its deployment and stays down.",
  };

  readonly perDayChart = computed(() => {
    const d = this.detail();
    return d
      ? buildPerDayChart(
          d.insight,
          d.daily_totals,
          this.dailyRef.data()?.deployments ?? [],
        )
      : null;
  });

  readonly evidenceRows = computed<readonly EvidenceRow[]>(() =>
    buildEvidenceRows(this.detail()?.occurrences ?? []),
  );

  /** The examples of the stream: trajectories whose finding text was kept. */
  readonly textEvidence = computed<readonly EvidenceRow[]>(() =>
    this.evidenceRows().filter((row) => row.hasFindingText),
  );

  /** The trajectories without a finding text. */
  readonly bareEvidence = computed<readonly EvidenceRow[]>(() =>
    this.evidenceRows().filter((row) => !row.hasFindingText),
  );

  readonly shownEvidence = computed<readonly EvidenceRow[]>(() =>
    this.showAllEvidence()
      ? this.textEvidence()
      : this.textEvidence().slice(0, EVIDENCE_ROW_LIMIT),
  );

  readonly canCollapseEvidence = computed(
    () =>
      this.showAllEvidence() && this.textEvidence().length > EVIDENCE_ROW_LIMIT,
  );

  collapseEvidence(event?: Event): void {
    const anchor = (event?.currentTarget as HTMLElement | null)?.closest(
      ".evidence-foot",
    ) as HTMLElement | null;
    anchorElementOnCollapse(
      anchor,
      () => this.showAllEvidence.set(false),
      this.injector,
    );
  }

  readonly evidenceGroups = computed<readonly EvidenceGroup[]>(() =>
    groupEvidenceRows(this.shownEvidence(), this.textEvidence()),
  );

  readonly bareSummary = computed(() => {
    const bare = this.bareEvidence().length;
    return bare === 1
      ? "1 trajectory shows this insight; no finding text was kept for it."
      : `${formatAquaNumber(bare)} trajectories show this insight; no finding text was kept for them.`;
  });

  readonly barePanelDescription = computed(() => {
    const bare = this.bareEvidence().length;
    return `${formatAquaNumber(bare)} additional ${bare === 1 ? "trajectory" : "trajectories"}`;
  });

  /** How many trajectories are shown and where their cap comes from, in
   *  two or three sentences. */
  readonly evidenceNote = computed(() => {
    if (!this.detail()) return "";
    const shown = this.shownEvidence().length;
    const total = this.textEvidence().length;
    return (
      (total > 0
        ? `${formatAquaNumber(shown)} of ${formatNounCount(total, "trajectory")} shown. `
        : "") +
      "Each investigation keeps up to 10 trajectories." +
      (this.detail()?.next_page_token
        ? " Older trajectories are not loaded."
        : "")
    );
  });

  readonly formatSignal = formatPickedSignal;

  readonly formatNumber = formatAquaNumber;

  /** The icon of the object a group of evidence comes from: an
   *  investigation or a chat. A group that only has its day has none. */
  resolveEvidenceIcon(group: EvidenceGroup): string | null {
    if (group.investigationId) return "science";
    return group.chatContextId || group.recordedInChat ? "chat" : null;
  }

  /** A trajectory opened from here carries the insight, so its page can
   *  show the finding. */
  readonly trajectoryQueryParams = computed(() =>
    this.agentContext.agentQueryParams({ insight: this.insightId() }),
  );

  readonly liveChats = computed<InsightChatThread[]>(() => {
    const d = this.detail();
    if (!d || this.viewerMode()) return [];
    const serverContexts = this.serverContexts();
    return resolveInsightChats({
      insightId: d.insight.insight_id,
      rootCauseContextIds: this.rootCauseContextIds(),
      rootCauseTimestamps: this.rootCauseTimestamps(),
      conversations: [...this.conversationsStore.conversations()],
      serverContexts,
      authoritativeServer: isAuthoritativeContextList(serverContexts),
      selection: this.agentContext.selection(),
    });
  });

  /** The UTC day of a record, as every day of the page; a dash without a
   *  time. */
  formatDay(iso: string | null): string {
    const key = dayKey(iso);
    return key ? formatUtcDay(key) : "—";
  }

  formatTrajectoryId(id: string): string {
    return formatShortTrajectoryId(id);
  }

  isShortenedTrajectoryId(id: string): boolean {
    return formatShortTrajectoryId(id) !== id.trim();
  }

  readonly rawJson = computed(() => {
    if (!this.rawExpanded()) return "";
    const d = this.detail();
    return d ? JSON.stringify(d, null, 2) : "";
  });

  constructor() {
    this.chatContexts.refreshStaleServerChats();
    this.destroyRef.onDestroy(() => {
      if (this.reportTimer !== null) clearTimeout(this.reportTimer);
    });
  }

  readonly isRefreshing = computed(
    () => this.detailRef.isFetching() || this.dailyRef.isFetching(),
  );

  refresh(): void {
    void this.detailRef.refresh();
    void this.dailyRef.refresh();
  }

  isRecordChatLive(record: RootCause): boolean {
    if (!record.context_id) return false;
    const serverContexts = this.serverContexts();
    return isChatContextLive(
      record.context_id,
      [...this.conversationsStore.conversations()],
      serverContexts,
      isAuthoritativeContextList(serverContexts),
    );
  }

  buildChatQueryParams(contextId: string) {
    return this.agentContext.agentQueryParams({ id: contextId });
  }

  formatUpdated(epochMs: number): string {
    return formatAquaDate(epochMs);
  }

  async copyBugReport(): Promise<void> {
    const d = this.detail();
    if (!d) return;
    const origin = typeof window !== "undefined" ? window.location.origin : "";
    const text = formatBugReport({
      insight: d.insight,
      state: resolveInsightState(d.insight, d.daily_totals),
      impactLine: formatImpactReportLine(d.insight, d.daily_totals),
      occurrences: d.occurrences,
      rootCause: this.currentRecord(),
      origin,
      agentKey: this.agentContext.agentKey(),
    });
    const ok = await this.copyText(text);
    if (!ok) {
      this.notifications.notifyFailure("Couldn't copy the bug report");
      return;
    }
    this.copiedReport.set(true);
    void this.liveAnnouncer.announce("Bug report copied");
    if (this.reportTimer !== null) clearTimeout(this.reportTimer);
    this.reportTimer = setTimeout(() => {
      this.copiedReport.set(false);
    }, 2500);
  }

  async copyPermalink(): Promise<void> {
    const d = this.detail();
    if (!d) return;
    const origin = typeof window !== "undefined" ? window.location.origin : "";
    const href = `${origin}${buildAgentHref(
      `/insights/${encodeURIComponent(d.insight.insight_id)}`,
      this.agentContext.agentKey(),
    )}`;
    const ok = await this.copyText(href);
    if (!ok) {
      this.notifications.notifyFailure("Couldn't copy the link");
      return;
    }
    this.notifications.notify("Link copied");
  }

  dismiss(): void {
    const d = this.detail();
    if (!d || this.dismissing()) return;
    const id = d.insight.insight_id;
    const agentKey = this.agentContext.agentKey();
    const target = this.backTarget();
    const api = this.api;
    const cache = this.cache;
    const notifications = this.notifications;
    const liveAnnouncer = this.liveAnnouncer;

    this.dismissing.set(true);
    markInsightPendingDismiss(id);

    // The page leaves with the dismissal, so what follows an Undo runs on
    // the injector of the application.
    const appInjector = this.appInjector;
    const { dismissed } = notifications.showUndo("Insight dismissed", {
      onUndo: () => {
        clearInsightPendingDismiss(id);
        void liveAnnouncer.announce("Insight restored").catch(() => {});
        // The focus goes to the row that is back, as after an Undo in the
        // list.
        afterNextRender(() => focusInsightRow(id), { injector: appInjector });
      },
    });

    void dismissed.then(async (outcome) => {
      if (outcome !== "timeout") return;
      try {
        await api.dismissInsight(agentKey, id);
        const scope = buildAgentScope(agentKey);
        // The cached list loses the insight before the mark that hides it
        // is cleared, so it does not come back while the list is read again.
        const openKey = buildOpenInsightsKey(scope);
        const open = cache.getData<OpenInsights>(openKey);
        if (open) {
          cache.setData<OpenInsights>(
            openKey,
            pruneOpenInsights(open, new Set([id])),
          );
        }
        cache.invalidatePrefix([...scope, "insights"]);
        cache.invalidatePrefix([...scope, "health"]);
        cache.invalidatePrefix([...scope, "stats"]);
        cache.invalidateKey([...scope, "insight", id]);
      } catch (err: unknown) {
        notifications.notifyFailure(
          formatActionFailureSnackbar("Couldn't dismiss the insight", err),
        );
      } finally {
        clearInsightPendingDismiss(id);
      }
    });

    void this.router.navigate([...target.path], {
      queryParams: target.queryParams,
    });
  }

  /** The page the reader came from, as the link that opened this one
   *  recorded it. */
  private readListStateFromNav(): { href: string | null } {
    const navState = this.router.currentNavigation()?.extras.state as
      | { listHref?: unknown }
      | undefined;
    if (typeof navState?.listHref === "string") {
      return { href: navState.listHref };
    }
    if (typeof history !== "undefined") {
      const histState = history.state as { listHref?: unknown } | undefined;
      if (typeof histState?.listHref === "string") {
        return { href: histState.listHref };
      }
    }
    return { href: null };
  }

  private async copyText(text: string): Promise<boolean> {
    try {
      if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(text);
        return true;
      }
    } catch {
      // Fall back to CDK clipboard when async Clipboard API is unavailable.
    }
    return this.clipboard.copy(text);
  }
}
