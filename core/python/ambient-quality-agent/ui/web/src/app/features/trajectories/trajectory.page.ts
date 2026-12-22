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
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  Injector,
  inject,
  input,
  linkedSignal,
  signal,
} from "@angular/core";
import { takeUntilDestroyed } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatButtonToggleModule } from "@angular/material/button-toggle";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatSortModule, type Sort } from "@angular/material/sort";
import { MatTableModule } from "@angular/material/table";
import { MatTooltipModule } from "@angular/material/tooltip";
import {
  ActivatedRoute,
  type Params,
  Router,
  RouterLink,
} from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { AlertLineComponent } from "../../design/alert-line.component";
import { CodeComponent } from "../../design/code.component";
import {
  DatatipDirective,
  type DatatipModel,
} from "../../design/datatip.directive";
import { EmptyStateComponent } from "../../design/empty-state.component";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { PageFrameComponent } from "../../design/page-frame.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import { TipLabelComponent } from "../../design/tip-label.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import {
  buildAgentScope,
  buildTrajectoryAttachmentUrl,
  HttpError,
  type TrajectoryBundle,
  type TrajectoryFinding,
} from "../../lib/aqua-types";
import { downloadBlob } from "../../lib/download-file";
import {
  formatPickedSignal,
  formatShare,
  formatWindowRank,
  listPickedFor,
  MOST_IN_WINDOW,
  SLOWEST_IN_WINDOW,
} from "../../lib/estimates";
import { isNotFoundError } from "../../lib/failure";
import {
  formatAquaDate,
  formatAquaDuration,
  formatAquaNumber,
  formatNounCount,
} from "../../lib/formatters";
import { insightRcaPrompt } from "../../lib/insight-helpers";
import {
  compareNullableNumber,
  compareText,
  sortRowsStable,
  type TableSort,
} from "../../lib/table-sort";
import {
  atifToTrajectoryDoc,
  readAttachments,
  readDisabledChecks,
} from "../../lib/trajectory/atifToTrajectoryDoc";
import { compareNewestFirst, formatShortTrajectoryId } from "../../lib/utils";
import { FindingPairComponent } from "../../shared/finding-pair.component";
import { InvestigationNameComponent } from "../../shared/investigation-name.component";
import type { BuildAttachmentUrl } from "./atif-state.service";
import { AtifStepViewComponent } from "./atif-step-view.component";
import { readHttpUrl } from "./atif-ui.components";
import { TrajectoryTranscriptComponent } from "./trajectory-transcript.component";
import { buildTranscript } from "./trajectory-transcript.model";

/** Investigation segment carried by chat preview links. */
const PREVIEW_INVESTIGATION_SEGMENT = "preview";

/** Maximum characters of a trajectory file rendered in the Raw JSON view. */
export const ATIF_JSON_RENDER_LIMIT = 1_000_000;

/** The findings listed before "Show all". */
const FINDINGS_SHOWN = 10;

type AtifView = "steps" | "raw";

/** One row of the sampling table: a measure, its value and its rank. */
interface SamplingRow {
  readonly measure: string;
  readonly value: string;
  /** The rank among the trajectories of the window, such as "top 5%": the
   *  form of the table of sampled trajectories. */
  readonly rank: string;
  /** The percentile from 0 to 1: what the rank column sorts by. */
  readonly percentile: number;
}

/** A column of the sampling measures that sorts. The values have three
 *  units (tokens, a duration, calls), so their column has no order. */
type SamplingSortColumn = "measure" | "rank";

/** One agent of the trajectory, as the closed panel lists it. */
interface AgentInfo {
  readonly name: string;
  readonly instruction: string | null;
  readonly tools: readonly string[];
}

/** Reports whether a value is a number that can be printed: not NaN, not infinite. */
function isNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

/**
 * Describes the findings that share a label and an investigation with
 * another finding of the trajectory by the text in which they differ:
 * what was expected, or what happened when the expectation is the same too.
 *
 * @param findings - The findings of the trajectory.
 * @returns The text for the panel of each such finding. A finding that is
 *   the only one of its label and investigation has no entry and keeps the
 *   name of its investigation, as one that kept no text does. Findings that
 *   are equal in all three keep the expectation.
 */
export function listFindingDescriptions(
  findings: readonly TrajectoryFinding[],
): ReadonlyMap<TrajectoryFinding, string> {
  const groups = new Map<string, TrajectoryFinding[]>();
  for (const finding of findings) {
    const key = JSON.stringify([
      finding.insight_label,
      finding.investigation_id,
    ]);
    groups.set(key, [...(groups.get(key) ?? []), finding]);
  }
  const read = (text: string | null | undefined) => text?.trim() ?? "";
  const descriptions = new Map<TrajectoryFinding, string>();
  for (const group of groups.values()) {
    if (group.length < 2) continue;
    for (const finding of group) {
      const expected = read(finding.expected_behavior);
      const actual = read(finding.actual_behavior);
      const twins = group.filter(
        (other) =>
          other !== finding && read(other.expected_behavior) === expected,
      );
      const differsInActual =
        twins.length > 0 &&
        actual !== "" &&
        twins.every((other) => read(other.actual_behavior) !== actual);
      const text = differsInActual ? actual : expected;
      if (text) descriptions.set(finding, text);
    }
  }
  return descriptions;
}

/**
 * Lists the tool names of an agent. The stored list holds names, or tool
 * objects with `function_declarations`; a tool object without declarations
 * is named by its own keys.
 *
 * @param tools - The stored list; anything else lists nothing.
 * @returns The names, in the order of the list.
 */
export function listToolNames(tools: unknown): string[] {
  if (!Array.isArray(tools)) return [];
  const names: string[] = [];
  for (const tool of tools) {
    if (typeof tool === "string") {
      names.push(tool);
    } else if (tool && typeof tool === "object") {
      const declarations = (tool as Record<string, unknown>)[
        "function_declarations"
      ];
      if (Array.isArray(declarations)) {
        for (const declaration of declarations) {
          const name = (declaration as { name?: unknown } | null)?.name;
          if (typeof name === "string") names.push(name);
        }
      } else {
        // A plain loop: a tool object can hold more keys than a call takes
        // arguments.
        for (const key of Object.keys(tool)) names.push(key);
      }
    }
  }
  return names;
}

/**
 * Orders the findings of a trajectory: those of the insight the reader
 * came from, then those of the investigation in the URL, then the newest.
 */
function orderFindings(
  findings: readonly TrajectoryFinding[],
  insightId: string | null,
  investigationId: string,
): TrajectoryFinding[] {
  const rank = (finding: TrajectoryFinding) =>
    finding.insight_id === insightId
      ? 0
      : finding.investigation_id === investigationId
        ? 1
        : 2;
  return [...findings].sort(
    (a, b) =>
      rank(a) - rank(b) || compareNewestFirst(a.created_at, b.created_at),
  );
}

/**
 * Explains why a stored trajectory is incomplete, or null when complete.
 * A trajectory file counts steps and a transcript counts turns, in each of
 * the 5 states.
 */
export function describeArchiveState(
  archived: TrajectoryBundle,
): string | null {
  const atif = archived.format === "atif";
  const [one, many] = atif ? ["step", "steps"] : ["turn", "turns"];
  if (archived.status === "not_archived") {
    return (
      "AQuA stored no copy of this trajectory: it was sampled before AQuA " +
      "kept copies, or the investigation could not read it."
    );
  }
  if (atif && !archived.atif) {
    return (
      "The start of the trajectory file, which describes the agent, was " +
      "over the size limit and was left out. The steps cannot be shown " +
      "without it."
    );
  }
  if (archived.step_count > archived.steps_returned) {
    if (archived.steps_returned === 0) {
      return (
        `The stored copy has expired: ${formatAquaNumber(archived.step_count)} ${archived.step_count === 1 ? `${one} was` : `${many} were`} ` +
        "recorded and none is still stored."
      );
    }
    return (
      `${formatAquaNumber(archived.steps_returned)} of ${formatAquaNumber(archived.step_count)} recorded ` +
      `${archived.step_count === 1 ? one : many} ${archived.steps_returned === 1 ? "is" : "are"} still stored.`
    );
  }
  if (archived.status === "partial") {
    return atif
      ? "Some of what the trajectory file refers to was not read or not stored. A warning on each step says what is missing."
      : "Some of what the agent recorded did not come in, so parts are missing.";
  }
  if (archived.status === "truncated") {
    return `A ${one} was over the size limit and was left out.`;
  }
  return null;
}

/**
 * Names the state that `describeArchiveState` explains, as the title of its notice.
 * A trajectory that came in with parts missing has the words of its row in
 * the table of sampled trajectories.
 *
 * @param archived - The stored trajectory.
 * @returns The title, or null for a complete trajectory.
 */
export function resolveArchiveTitle(archived: TrajectoryBundle): string | null {
  if (archived.status === "not_archived") {
    return "This trajectory is not stored";
  }
  const atif = archived.format === "atif";
  if (atif && !archived.atif) return "Part of this trajectory is not stored";
  if (archived.step_count > archived.steps_returned) {
    return archived.steps_returned === 0
      ? "This trajectory is not stored"
      : "Part of this trajectory is not stored";
  }
  if (archived.status === "partial") return "Partially ingested";
  if (archived.status === "truncated") {
    return "Part of this trajectory is not stored";
  }
  return null;
}

/** Formats the JSON of a trajectory file capped at `limit` characters, and says whether it was cut. */
export function formatAtifJsonView(
  atif: Record<string, unknown>,
  limit: number = ATIF_JSON_RENDER_LIMIT,
): { text: string; fullText: string; truncated: boolean } {
  const fullText = JSON.stringify(atif, null, 2);
  if (fullText.length <= limit) {
    return { text: fullText, fullText, truncated: false };
  }
  return { text: fullText.slice(0, limit), fullText, truncated: true };
}

/**
 * The page of one trajectory, routed via `matchTrajectoryRoute`
 * (`/investigations/:investigationId/trajectories/:trajectoryId`): the
 * findings and the sampling facts in a side panel, and the transcript, or
 * the step viewer for a trajectory in the trajectory-file format.
 */
@Component({
  selector: "aqua-trajectory-page",
  imports: [
    DatatipDirective,
    MatSortModule,
    AlertLineComponent,
    AtifStepViewComponent,
    CodeComponent,
    TrajectoryTranscriptComponent,
    EmptyStateComponent,
    ErrorStateComponent,
    FindingPairComponent,
    LoadingStateComponent,
    MatButtonModule,
    MatButtonToggleModule,
    MatExpansionModule,
    MatIconModule,
    MatTableModule,
    MatTooltipModule,
    InvestigationNameComponent,
    NgTemplateOutlet,
    PageFrameComponent,
    RouterLink,
    SectionSheetComponent,
    TipLabelComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-page-frame
      [heading]="pageHeading()"
      [subtitle]="subtitle()"
      [backLink]="backLink()"
      [backQueryParams]="agentQueryParams()"
      [backLabel]="backLabel()"
      [refreshable]="true"
      [refreshing]="queryRef.isFetching()"
      refreshTooltip="Refresh trajectory"
      (refresh)="refresh()"
    >
      <div aquaPageActions class="page-actions">
        @if (isTrajectoryIdShortened()) {
          <button
            type="button"
            matButton="outlined"
            [matTooltip]="'Copy full ID: ' + trajectoryId()"
            (click)="copyTrajectoryId()"
          >
            <mat-icon
              matButtonIcon
              [svgIcon]="idCopied() ? 'check' : 'content_copy'"
              aria-hidden="true"
            />
            <span>{{ idCopied() ? "Copied" : "Copy ID" }}</span>
          </button>
        }
        @if (safeConsoleUrl(); as traceUrl) {
          <a
            matButton="outlined"
            [href]="traceUrl"
            target="_blank"
            rel="noopener noreferrer"
          >
            <span>Open in Cloud Trace</span>
            <mat-icon svgIcon="open_in_new" iconPositionEnd aria-hidden="true" />
          </a>
        }
      </div>

      @if (queryRef.loading()) {
        <aqua-loading-state
          label="Loading the trajectory…"
          variant="inline"
          [rows]="5"
        />
      } @else if (isNotFound()) {
        <aqua-section-sheet>
          <aqua-empty-state
            heading="Trajectory not found"
            [description]="
              'No trajectory with ID ' +
              trajectoryId() +
              notFoundScope()
            "
            icon="description"
          />
        </aqua-section-sheet>
      } @else if (queryRef.error(); as err) {
        <aqua-error-state
          leadIn="Couldn't load the trajectory"
          placement="page"
          [error]="err"
          (retry)="refresh()"
        />
      }
      <!-- A read that fails keeps the trajectory the page holds: the
           failure stands above it. -->
      @if (bundle(); as b) {
        @if (archiveBanner(); as note) {
          <div class="aqua-notice aqua-notice-warning" role="status">
            <mat-icon
              svgIcon="warning"
              class="aqua-notice-icon"
              aria-hidden="true"
            />
            <div class="aqua-notice-copy">
              <p class="aqua-notice-title">{{ archiveTitle() }}</p>
              <p class="aqua-notice-body">{{ note }}</p>
            </div>
          </div>
        }

        <!-- In the document as on a narrow screen: the findings, the
             transcript, then how the trajectory was picked. -->
        <div class="layout" [class.layout-columns]="!isEmptyExpiredArchive()">
          <div class="side side-findings">
            @let found = findings();
            <!-- Several findings: no sheet, so the finding panels stand on
                 the page and a finding is not a box inside a box. -->
            <aqua-section-sheet
              heading="Findings"
              [count]="findingsCount()"
              [bare]="hasSeveralFindings()"
            >
              @if (found === null) {
                <aqua-error-state
                  leadIn="Couldn't load the findings"
                  [error]="findingsUnread"
                  (retry)="refresh()"
                />
              } @else if (found.length === 0) {
                <p class="aqua-empty-line">
                  No finding is stored for this trajectory.
                </p>
              } @else if (found.length === 1) {
                <ng-container
                  *ngTemplateOutlet="
                    findingView;
                    context: { finding: found[0] }
                  "
                />
              } @else {
                <div class="findings">
                  <mat-accordion multi>
                    @for (finding of shownFindings(); track findingKeys().get(finding)) {
                      <mat-expansion-panel [expanded]="$first">
                        <mat-expansion-panel-header class="finding-header">
                          <mat-panel-title
                            >{{ finding.insight_label }}&ngsp;</mat-panel-title
                          >
                          <!-- The investigation that found it tells two
                               findings of one insight apart; two findings
                               of one investigation differ in what was
                               expected, or in what happened. -->
                          <mat-panel-description
                            [class.finding-description-text]="
                              findingDescriptions().has(finding)
                            "
                          >
                            @if (findingDescriptions().get(finding); as text) {
                              <span class="finding-expectation">{{
                                text
                              }}</span>
                            } @else {
                              <aqua-investigation-name
                                [investigationId]="finding.investigation_id"
                                [recordedAt]="finding.created_at"
                              />
                            }
                          </mat-panel-description>
                        </mat-expansion-panel-header>
                        <ng-container
                          *ngTemplateOutlet="
                            findingView;
                            context: { finding }
                          "
                        />
                      </mat-expansion-panel>
                    }
                  </mat-accordion>
                  @if (found.length > shownFindings().length) {
                    <button
                      type="button"
                      matButton="text"
                      (click)="showAllFindings()"
                    >
                      Show all {{ found.length }}
                    </button>
                  }
                </div>
              }
            </aqua-section-sheet>

          </div>

          @if (!isEmptyExpiredArchive()) {
            <div class="main">
              @if (isAtif()) {
                <aqua-section-sheet heading="Trajectory" [bare]="true">
                  <div aquaSectionActions class="doc-actions">
                    @if (b.atif) {
                      <mat-button-toggle-group
                        aria-label="Trajectory view"
                        [value]="atifView()"
                        (change)="setAtifView($event.value)"
                      >
                        <mat-button-toggle value="steps"
                          >Steps</mat-button-toggle
                        >
                        <mat-button-toggle value="raw"
                          >Raw JSON</mat-button-toggle
                        >
                      </mat-button-toggle-group>
                    }
                  </div>

                  @if (b.atif) {
                    @if (atifDoc(); as doc) {
                      <div [hidden]="atifView() !== 'steps'">
                        <aqua-atif-step-view
                          [doc]="doc"
                          [disabledChecks]="disabledChecks()"
                          [attachments]="attachments()"
                          [buildAttachmentUrl]="attachmentUrlBuilder()"
                        />
                      </div>
                    }

                    @if (atifView() === "raw" || !atifDoc()) {
                      <div class="raw-wrap">
                        @if (atifView() === "steps" && !atifDoc()) {
                          <aqua-alert-line
                            tone="warning"
                            message="The trajectory file is not in a form that can be shown as steps. This is its raw JSON."
                          />
                        }
                        @if (formattedAtifJson(); as rawView) {
                          @if (rawView.truncated) {
                            <div class="truncation-row">
                              <aqua-alert-line
                                tone="warning"
                                [message]="
                                  'Truncated: showing the first ' +
                                  formatCount(rawView.text.length) +
                                  ' of ' +
                                  formatCount(rawView.fullText.length) +
                                  ' characters.'
                                "
                              />
                              <button
                                type="button"
                                matButton="outlined"
                                (click)="downloadRawJson(rawView.fullText)"
                              >
                                <mat-icon
                                  svgIcon="download"
                                  matButtonIcon
                                  aria-hidden="true"
                                />
                                <span>Download full JSON</span>
                              </button>
                            </div>
                          }
                          <aqua-code
                            [code]="rawView.text"
                            language="json"
                            [maxLines]="50000"
                          />
                        }
                      </div>
                    }
                  } @else {
                    <aqua-empty-state
                      heading="This trajectory cannot be shown"
                      icon="description"
                      [compact]="true"
                    />
                  }
                </aqua-section-sheet>
              } @else if (transcript(); as script) {
                @if (script.turns.length === 0) {
                  <aqua-section-sheet>
                    <p class="aqua-empty-line">
                      No turn was recorded.
                    </p>
                  </aqua-section-sheet>
                } @else {
                  <!-- No sheet: the turn panels stand on the page, so a turn
                       is not a box inside a box. -->
                  <aqua-trajectory-transcript
                    [transcript]="script"
                    [findings]="found ?? []"
                    [trajectoryId]="trajectoryId()"
                  />
                }
              }

              @if (agents().length > 0) {
                <mat-expansion-panel class="agents-panel">
                  <mat-expansion-panel-header>
                    <mat-panel-title
                      >Agent instruction and tools&ngsp;</mat-panel-title
                    >
                    <mat-panel-description>{{
                      agents().length === 1
                        ? "1 agent"
                        : agents().length + " agents"
                    }}</mat-panel-description>
                  </mat-expansion-panel-header>
                  <ng-template matExpansionPanelContent>
                    <div class="agents">
                      @for (agent of agents(); track agent.name) {
                        <div class="agent">
                          <p class="agent-name aqua-mono">{{ agent.name }}</p>
                          &ngsp;
                          @if (agent.instruction) {
                            <p class="agent-instruction"
                              >{{ agent.instruction }}</p
                            >
                            &ngsp;
                          }
                          @if (agent.tools.length > 0) {
                            <p class="agent-tools quiet">
                              Tools:
                              <span class="aqua-mono">{{
                                agent.tools.join(", ")
                              }}</span>
                            </p>
                          }
                        </div>
                      }
                    </div>
                  </ng-template>
                </mat-expansion-panel>
              }
            </div>
          }

          @if (samplingSentence(); as sentence) {
            <div class="side side-sampled">
              <aqua-section-sheet heading="How it was picked">
                <div class="sampled">
                  <p class="quiet">{{ sentence }}</p>
                  @if (samplingRows().length > 0) {
                    <div class="table-scroll">
                      <!-- The measures stand in the order the sampling
                           reads them, which is no column: a third click on
                           a header returns to it. -->
                      <table
                        mat-table
                        matSort
                        [dataSource]="sortedSamplingRows()"
                        (matSortChange)="onSamplingSortChange($event)"
                        aria-label="Sampling measures"
                        class="aqua-table aqua-table-inset sampled-table"
                      >
                        <ng-container matColumnDef="measure">
                          <th
                            mat-header-cell
                            *matHeaderCellDef
                            mat-sort-header="measure"
                            start="asc"
                            sortActionDescription="Sort by measure"
                            [aquaDatatip]="samplingHeaderTips.measure"
                            [aquaDatatipAnchor]="measureHead"
                          >
                            <span #measureHead class="aqua-tip-trigger"
                              >Measure</span
                            >
                          </th>
                          <td mat-cell *matCellDef="let row">
                            {{ row.measure }}
                          </td>
                        </ng-container>
                        <ng-container matColumnDef="value">
                          <th mat-header-cell *matHeaderCellDef class="num">
                            <aqua-tip-label
                              label="Value"
                              [tip]="samplingHeaderTips.value"
                              align="end"
                            />
                          </th>
                          <td mat-cell *matCellDef="let row" class="num aqua-tabular">
                            {{ row.value }}
                          </td>
                        </ng-container>
                        <ng-container matColumnDef="rank">
                          <th
                            mat-header-cell
                            *matHeaderCellDef
                            mat-sort-header="rank"
                            start="desc"
                            arrowPosition="before"
                            sortActionDescription="Sort by rank"
                            class="num"
                            [aquaDatatip]="samplingHeaderTips.rank"
                            [aquaDatatipAnchor]="rankHead"
                            aquaDatatipAlign="end"
                          >
                            <span #rankHead class="aqua-tip-trigger"
                              >Rank</span
                            >
                          </th>
                          <td mat-cell *matCellDef="let row" class="num quiet aqua-tabular">
                            {{ row.rank }}
                          </td>
                        </ng-container>
                        <tr
                          mat-header-row
                          *matHeaderRowDef="samplingColumns"
                        ></tr>
                        <tr
                          mat-row
                          *matRowDef="let row; columns: samplingColumns"
                        ></tr>
                      </table>
                    </div>
                    <p class="quiet small">
                      Against the trajectories of this investigation's window.
                    </p>
                  }
                </div>
              </aqua-section-sheet>
            </div>
          }
        </div>
      }
    </aqua-page-frame>

    <ng-template #findingView let-finding="finding">
      <div class="finding">
        @if (finding.expected_behavior || finding.actual_behavior) {
          <aqua-finding-pair
            [actual]="finding.actual_behavior"
            [expected]="finding.expected_behavior"
          />
        }
        <a
          class="finding-link aqua-kind-line"
          [routerLink]="['/insights', finding.insight_id]"
          [queryParams]="agentQueryParams()"
        >
          <span class="aqua-icon-slot" aria-hidden="true">
            <mat-icon
              class="aqua-kind-icon"
              svgIcon="lightbulb"
              aria-hidden="true"
            />
          </span>
          <!-- The icon says the kind to the eye; the word says it to a
               screen reader. -->
          <span class="aqua-link"
            ><span class="aqua-sr-only">Insight: </span
            >{{ finding.insight_label }}</span
          >
        </a>
        @if (finding.investigation_id !== investigationId()) {
          <a
            class="finding-link quiet small aqua-kind-line"
            [routerLink]="['/investigations', finding.investigation_id]"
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
                [investigationId]="finding.investigation_id"
                [recordedAt]="finding.created_at"
            /></span>
          </a>
        }
        @if (!viewerMode()) {
          <!-- Beside what happened and what was expected: the place where
               a reader asks why. -->
          <a
            matButton="outlined"
            class="finding-diagnose"
            [routerLink]="['/c']"
            [queryParams]="buildDiagnoseParams(finding)"
            [attr.aria-label]="'Diagnose in chat: ' + finding.insight_label"
          >
            <mat-icon matButtonIcon svgIcon="chat" aria-hidden="true" />
            <span>Diagnose in chat</span>
          </a>
        }
      </div>
    </ng-template>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* One column: the findings, the transcript, how it was picked. From
       1000px of page the findings and the sampling are the second column, beside
       the transcript; the second row takes what the transcript needs, so
       the two side blocks stay together. */
    .layout {
      display: grid;
      grid-template-columns: minmax(0, 1fr);
      gap: var(--app-space-l) var(--app-space-m);
    }

    .side,
    .main {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
    }

    /* A closed panel stands 24px under the block above it, as on every
       page. */
    .agents-panel {
      margin-top: calc(var(--app-space-xxl) - var(--app-space-l));
    }

    @container aqua-page (min-width: 1000px) {
      .layout-columns {
        grid-template-columns: minmax(0, 1.35fr) minmax(0, 1fr);
        grid-template-rows: auto 1fr;
        align-items: start;
      }

      .layout-columns > .side-findings {
        grid-column: 2;
        grid-row: 1;
      }

      .layout-columns > .side-sampled {
        grid-column: 2;
        grid-row: 2;
      }

      .layout-columns > .main {
        grid-column: 1;
        grid-row: 1 / span 2;
      }
    }

    .quiet {
      margin: 0;
      color: var(--mat-sys-on-surface-variant);
    }

    .small {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .findings,
    .finding,
    .sampled {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: var(--app-space-m);
      min-width: 0;
    }

    .findings > mat-accordion,
    .sampled > .table-scroll {
      align-self: stretch;
    }

    /* The start of what was expected, on one line: the description may
       shrink under its text, which is then cut with an ellipsis. */
    .finding-description-text {
      min-width: 0;
      max-width: 100%;
    }

    .finding-expectation {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* The underline is on the words, after the icon of what opens. */
    .finding-link {
      color: var(--mat-sys-on-surface);
      text-decoration: none;
      overflow-wrap: anywhere;
    }

    .finding-link.quiet {
      color: var(--mat-sys-on-surface-variant);
    }

    /* As wide as its words, under the links of the finding. */
    .finding-diagnose {
      align-self: flex-start;
    }

    .sampled-table .num {
      text-align: end;
      white-space: nowrap;
    }

    .agents,
    .agent {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .agents {
      gap: var(--app-space-l);
    }

    .agent {
      gap: var(--app-space-xs);
    }

    .agent-name,
    .agent-instruction,
    .agent-tools {
      margin: 0;
      overflow-wrap: anywhere;
    }

    .agent-name {
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .agent-instruction {
      color: var(--mat-sys-on-surface);
      white-space: pre-wrap;
    }

    .doc-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s);
    }

    .raw-wrap {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .truncation-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s);
    }

    /* Its children are items of the row of page actions, so they wrap one
       by one with Refresh. */
    .page-actions {
      display: contents;
    }

  `,
})
export class TrajectoryPageComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly destroyRef = inject(DestroyRef);
  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly injector = inject(Injector);
  private readonly clipboard = inject(Clipboard);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly notifications = inject(UndoSnackbarService);

  /** Route params bound via `matchTrajectoryRoute` + `withComponentInputBinding()`. */
  readonly investigationId = input("");
  readonly trajectoryId = input("");

  private readonly urlView = signal<AtifView>("steps");
  /** The insight the reader came from (`?insight=`). */
  private readonly urlInsight = signal<string | null>(null);
  readonly idCopied = signal(false);
  private copyTimer: ReturnType<typeof setTimeout> | null = null;

  readonly samplingColumns = ["measure", "value", "rank"];

  /** The sorted column; null for the order the sampling reads them in. */
  private readonly samplingSort = signal<TableSort<SamplingSortColumn> | null>(
    null,
  );

  readonly sortedSamplingRows = computed<readonly SamplingRow[]>(() => {
    const rows = this.samplingRows();
    const sort = this.samplingSort();
    if (sort === null) return rows;
    return sortRowsStable(rows, sort.direction, (a, b, dir) =>
      sort.active === "measure"
        ? compareText(a.measure, b.measure, dir)
        : compareNullableNumber(a.percentile, b.percentile, dir),
    );
  });

  onSamplingSortChange(sort: Sort): void {
    this.samplingSort.set(
      sort.direction
        ? {
            active: sort.active as SamplingSortColumn,
            direction: sort.direction,
          }
        : null,
    );
  }
  readonly samplingHeaderTips: Readonly<
    Record<"measure" | "value" | "rank", DatatipModel>
  > = {
    measure: {
      title: "Measure",
      summary:
        "A number the sampling reads from a trajectory: its tokens, its slowest turn and the most calls to one tool in one turn. A turn is one message of the user and all that the agent does until it replies.",
    },
    value: {
      title: "Value",
      summary: "The number for this trajectory.",
    },
    rank: {
      title: "Rank",
      summary:
        "Where the value stands among the trajectories of the window of this investigation: top 10% means that 90% of them have a lower value, bottom 10% that 90% have a higher one.",
    },
  };

  readonly viewerMode = this.agentContext.viewerMode;
  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly isTrajectoryIdShortened = computed(() => {
    const id = this.trajectoryId().trim();
    return Boolean(id) && formatShortTrajectoryId(id) !== id;
  });

  readonly pageHeading = computed(() => {
    const id = this.trajectoryId();
    return id ? `Trajectory ${formatShortTrajectoryId(id)}` : "Trajectory";
  });

  readonly backLink = computed<readonly string[] | null>(() => {
    const insightId = this.urlInsight();
    if (insightId) return ["/insights", insightId];
    const invId = this.investigationId();
    if (!invId) return null;
    if (invId === PREVIEW_INVESTIGATION_SEGMENT) {
      return this.viewerMode() ? null : ["/c"];
    }
    return ["/investigations", invId];
  });

  /** A link from a chat carries no chat ID, so its way back is the chat
   *  page and is named for the list of chats. */
  readonly backLabel = computed(() => {
    if (this.urlInsight()) return "Insight";
    const invId = this.investigationId();
    if (invId === PREVIEW_INVESTIGATION_SEGMENT) return "Chats";
    return "Investigation";
  });

  /** The end of the sentence of a trajectory that is not found. A link
   *  from a chat names no investigation. */
  readonly notFoundScope = computed(() =>
    this.investigationId() === PREVIEW_INVESTIGATION_SEGMENT
      ? " exists for this agent."
      : " exists in this investigation.",
  );

  readonly atifView = linkedSignal<string, AtifView>({
    source: () =>
      `${this.agentContext.agentKey() ?? ""}::${this.investigationId()}::${this.trajectoryId()}::${this.urlView()}`,
    computation: () => this.urlView(),
  });

  readonly queryRef = this.cache.watch<{ trajectory_bundle: TrajectoryBundle }>(
    () => [
      ...buildAgentScope(this.agentContext.agentKey()),
      "trajectory",
      this.investigationId(),
      this.trajectoryId(),
    ],
    () =>
      this.api.getTrajectoryBundle(
        this.agentContext.agentKey(),
        this.investigationId(),
        this.trajectoryId(),
      ),
    {
      enabled: () => Boolean(this.investigationId() && this.trajectoryId()),
    },
  );

  /** True for a "not found" answer. The error of the last read decides,
   *  whatever the cache holds: a record that is gone is "not found", not
   *  its stored copy. */
  readonly isNotFound = computed(() => {
    const err = this.queryRef.error();
    if (!err) return false;
    return isNotFoundError(err, "trajectory");
  });

  /** The trajectory the page draws. A read that fails keeps the one the
   *  page holds; a "not found" answer leaves none. */
  readonly bundle = computed<TrajectoryBundle | undefined>(() =>
    this.isNotFound() ? undefined : this.queryRef.data()?.trajectory_bundle,
  );

  readonly safeConsoleUrl = computed(() =>
    readHttpUrl(this.bundle()?.trajectory?.console_url),
  );

  readonly archiveBanner = computed(() => {
    const b = this.bundle();
    return b ? describeArchiveState(b) : null;
  });

  readonly archiveTitle = computed(() => {
    const b = this.bundle();
    return b ? resolveArchiveTitle(b) : null;
  });

  readonly isEmptyExpiredArchive = computed(() => {
    const b = this.bundle();
    if (!b) return false;
    if (b.status === "not_archived") return true;
    return b.step_count > 0 && b.steps_returned === 0 && !b.atif;
  });

  readonly isAtif = computed(() => this.bundle()?.format === "atif");

  readonly atifDoc = computed(() => {
    const atif = this.bundle()?.atif;
    return atif ? atifToTrajectoryDoc(atif) : null;
  });

  readonly disabledChecks = computed(() =>
    readDisabledChecks(this.bundle()?.disabled_checks),
  );

  readonly attachments = computed(() =>
    readAttachments(this.bundle()?.attachments),
  );

  readonly attachmentUrlBuilder = computed<BuildAttachmentUrl | null>(() => {
    const invId = this.investigationId();
    const b = this.bundle();
    if (!invId || !b) return null;
    const key = this.agentContext.agentKey();
    const trajId = b.trajectory_id;
    return (sha256: string, location: string) =>
      buildTrajectoryAttachmentUrl(key, invId, trajId, sha256, location);
  });

  readonly formattedAtifJson = computed(() => {
    const atif = this.bundle()?.atif;
    if (!atif) return null;
    if (this.atifView() !== "raw" && this.atifDoc() !== null) return null;
    return formatAtifJsonView(atif);
  });

  /** The transcript of a trajectory in the plain format. */
  readonly transcript = computed(() => {
    const b = this.bundle();
    if (!b || b.format === "atif") return null;
    return buildTranscript(b);
  });

  /** The one scope of the page; a part without data is left out. */
  readonly subtitle = computed<string | null>(() => {
    const b = this.bundle();
    if (!b || this.isEmptyExpiredArchive()) return null;
    const script = this.transcript();
    if (script) {
      const agents = Object.keys(b.agents ?? {});
      return (
        [
          script.firstTime ? formatAquaDate(script.firstTime, "short") : null,
          formatNounCount(b.steps.length, "turn"),
          (agents.length > 0 ? agents : script.agents).join(", "),
        ]
          .filter(Boolean)
          .join(" · ") || null
      );
    }
    const doc = this.atifDoc();
    if (!doc) return null;
    const first = doc.root.steps[0]?.timestamp;
    // The steps on the page; a trajectory that recorded more names both
    // counts, as its notice does.
    const shown = doc.root.steps.length;
    return [
      first ? formatAquaDate(first, "short") : null,
      b.step_count > shown
        ? `${formatAquaNumber(shown)} of ${formatNounCount(b.step_count, "step")}`
        : formatNounCount(shown, "step"),
      doc.root.agentName,
    ]
      .filter(Boolean)
      .join(" · ");
  });

  /** The failed read of the findings, which the answer for the
   *  trajectory reports by leaving them out. */
  readonly findingsUnread = new HttpError(
    "The answer for the trajectory holds no findings.",
    0,
  );

  /** Null when the findings could not be read; empty when none is stored. */
  readonly findings = computed<TrajectoryFinding[] | null>(() => {
    const found = this.bundle()?.findings;
    if (!found) return null;
    return orderFindings(found, this.urlInsight(), this.investigationId());
  });

  /** The count beside the heading; none while the findings are not known
   *  and none for an empty list, which its sentence says. */
  readonly findingsCount = computed(() => {
    const found = this.findings();
    return found && found.length > 0 ? formatAquaNumber(found.length) : null;
  });

  /** Several findings are a list of panels; one finding is a sheet. */
  readonly hasSeveralFindings = computed(
    () => (this.findings()?.length ?? 0) > 1,
  );

  readonly allFindingsShown = linkedSignal(() => {
    this.bundle();
    return false;
  });

  /** A stable key per finding: its occurrence, numbered when one repeats. */
  readonly findingKeys = computed(() => {
    const keys = new Map<TrajectoryFinding, string>();
    const seen = new Map<string, number>();
    for (const finding of this.findings() ?? []) {
      const count = seen.get(finding.occurrence_id) ?? 0;
      seen.set(finding.occurrence_id, count + 1);
      keys.set(finding, `${finding.occurrence_id}#${count}`);
    }
    return keys;
  });

  /** The text that tells a finding from another one with its label and
   *  investigation: their panels would read the same without it. */
  readonly findingDescriptions = computed(() =>
    listFindingDescriptions(this.findings() ?? []),
  );

  readonly shownFindings = computed(() => {
    const found = this.findings() ?? [];
    return this.allFindingsShown() ? found : found.slice(0, FINDINGS_SHOWN);
  });

  /** Why the trajectory was picked; null without a sampling record. The
   *  risk signals read as in the table of sampled trajectories. */
  readonly samplingSentence = computed<string | null>(() => {
    const sampled = this.bundle()?.trajectory;
    if (!sampled) return null;
    const picked = listPickedFor(sampled.sampling_signals);
    const lead =
      picked.length > 0
        ? `Picked for: ${picked.map(formatPickedSignal).join(", ")}.`
        : "Picked without a risk signal.";
    return isNumber(sampled.inclusion_probability)
      ? `${lead} Chance of being picked: ${formatShare(sampled.inclusion_probability)}.`
      : lead;
  });

  /** The measures that have both a value and a percentile, each with the
   *  phrase for the highest value of the window. */
  readonly samplingRows = computed<readonly SamplingRow[]>(() => {
    const signals = this.bundle()?.trajectory?.sampling_signals;
    if (!signals) return [];
    const rows: Array<
      [string, string | null, number | null | undefined, string]
    > = [
      [
        "Tokens",
        isNumber(signals.total_tokens)
          ? formatAquaNumber(signals.total_tokens)
          : null,
        signals.cost_percentile,
        MOST_IN_WINDOW,
      ],
      [
        "Slowest turn",
        isNumber(signals.slowest_turn_ms)
          ? formatAquaDuration(signals.slowest_turn_ms / 1000)
          : null,
        signals.latency_percentile,
        SLOWEST_IN_WINDOW,
      ],
      [
        "Most calls to one tool in one turn",
        isNumber(signals.busy_turn_calls)
          ? formatAquaNumber(signals.busy_turn_calls)
          : null,
        signals.busy_turn_percentile,
        MOST_IN_WINDOW,
      ],
    ];
    return rows.flatMap(([measure, value, percentile, highest]) =>
      value !== null && isNumber(percentile)
        ? [
            {
              measure,
              value,
              rank: formatWindowRank(percentile, highest),
              percentile,
            },
          ]
        : [],
    );
  });

  readonly agents = computed<readonly AgentInfo[]>(() =>
    Object.entries(this.bundle()?.agents ?? {}).map(([name, agent]) => {
      const record =
        agent && typeof agent === "object"
          ? (agent as Record<string, unknown>)
          : {};
      const instruction = record["instruction"];
      return {
        name,
        instruction:
          typeof instruction === "string" && instruction ? instruction : null,
        tools: listToolNames(record["tools"]),
      };
    }),
  );

  constructor() {
    this.route.queryParamMap
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe((params) => {
        this.urlView.set(params.get("view") === "raw" ? "raw" : "steps");
        this.urlInsight.set(params.get("insight") || null);
      });

    this.destroyRef.onDestroy(() => {
      if (this.copyTimer !== null) clearTimeout(this.copyTimer);
    });
  }

  async copyTrajectoryId(): Promise<void> {
    const id = this.trajectoryId().trim();
    if (!id) return;
    let copied = false;
    try {
      if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(id);
        copied = true;
      }
    } catch {
      copied = false;
    }
    if (!copied) copied = this.clipboard.copy(id);
    if (!copied) {
      this.notifications.notifyFailure("Couldn't copy the trajectory ID");
      return;
    }
    this.idCopied.set(true);
    void this.liveAnnouncer.announce("Trajectory ID copied");
    if (this.copyTimer !== null) clearTimeout(this.copyTimer);
    this.copyTimer = setTimeout(() => {
      this.idCopied.set(false);
      this.copyTimer = null;
    }, 2000);
  }

  setAtifView(view: AtifView): void {
    this.atifView.set(view);
    // The same page in another view: the scroll position stays.
    void this.router.navigate([], {
      relativeTo: this.route,
      queryParams: { view: view === "raw" ? "raw" : null },
      queryParamsHandling: "merge",
      replaceUrl: true,
      scroll: "manual",
    });
  }

  refresh(): void {
    void this.queryRef.refresh();
  }

  formatCount(value: number): string {
    return formatAquaNumber(value);
  }

  /** The address of a chat that diagnoses the insight of a finding. */
  buildDiagnoseParams(finding: TrajectoryFinding): Params {
    return this.agentContext.agentQueryParams({
      q: insightRcaPrompt(finding.insight_id, finding.insight_label),
      insight: finding.insight_id,
    });
  }

  showAllFindings(): void {
    this.allFindingsShown.set(true);
    // The button leaves the page: the focus goes to the first finding that
    // appeared.
    afterNextRender(
      () => {
        const headers =
          this.host.nativeElement.querySelectorAll<HTMLElement>(
            ".finding-header",
          );
        headers.item(FINDINGS_SHOWN)?.focus();
      },
      { injector: this.injector },
    );
  }

  downloadRawJson(content: string): void {
    downloadBlob(
      new Blob([content], { type: "application/json" }),
      `${this.trajectoryId().replace(/[^\w.-]+/g, "_") || "trajectory"}.json`,
    );
  }
}
