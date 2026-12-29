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

import { NgTemplateOutlet } from "@angular/common";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  type OnChanges,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import type {
  AtifDisabledCheck,
  TrajectoryAttachment,
} from "../../lib/aqua-types";
import {
  formatAquaDate,
  formatAquaNumber,
  formatNounCount,
} from "../../lib/formatters";
import type {
  AtifResult,
  AtifStep,
  AtifSubagentRef,
  AtifToolCall,
  AtifTrajectory,
  AtifTrajectoryDoc,
} from "../../lib/trajectory/atifTypes";
import { formatSentenceCase } from "../../lib/utils";
import {
  AtifStateService,
  type BuildAttachmentUrl,
  STEP_PAGE_SIZE,
} from "./atif-state.service";
import {
  AtifClippedTextComponent,
  AtifFailedBadgeComponent,
  AtifLongTextComponent,
  AtifMarkerBadgesComponent,
  AtifPartsComponent,
  formatAtifJson,
} from "./atif-ui.components";

let nextUid = 0;

function listTrajectoryHolders(path: string): string[] {
  return [
    path,
    path ? `${path}.agent` : "agent",
    path ? `${path}.final_metrics` : "final_metrics",
  ];
}

/** Display names for the metric keys agents commonly record. */
const METRIC_LABELS: Readonly<Record<string, string>> = {
  total_prompt_tokens: "Prompt tokens",
  total_completion_tokens: "Completion tokens",
  total_cached_tokens: "Cached tokens",
  total_cost_usd: "Cost (USD)",
  total_steps: "Steps",
  prompt_tokens: "Prompt tokens",
  completion_tokens: "Completion tokens",
  cached_tokens: "Cached tokens",
  cost_usd: "Cost (USD)",
};

/**
 * Label for a metric key. Unknown keys read as words: "tool_calls_made"
 * becomes "Tool calls made". The raw key stays available as a tooltip.
 */
function formatMetricLabel(key: string): string {
  const known = METRIC_LABELS[key];
  if (known) return known;
  return formatSentenceCase(key.replace(/[_\s]+/g, " ").trim());
}

/**
 * Prints a number of the document with its digits grouped. A count is a
 * whole number; a cost or a share keeps the decimals the document has, so
 * `0.0421` does not read as `0`.
 */
function formatMetricNumber(value: number): string {
  if (!Number.isFinite(value)) return formatAquaNumber(value);
  return new Intl.NumberFormat("en-US", { maximumFractionDigits: 20 }).format(
    value,
  );
}

interface MetricEntry {
  readonly key: string;
  readonly display: string;
  readonly clip: boolean;
}

function formatMetricsEntries(
  metrics: Record<string, unknown> | null,
): MetricEntry[] {
  if (!metrics) return [];
  const entries: MetricEntry[] = [];
  for (const [key, value] of Object.entries(metrics)) {
    if (value === null || value === undefined) continue;
    if (Array.isArray(value)) {
      entries.push({
        key,
        display: formatNounCount(value.length, "value"),
        clip: false,
      });
    } else if (typeof value === "number") {
      entries.push({
        key,
        display: formatMetricNumber(value),
        clip: false,
      });
    } else {
      entries.push({
        key,
        display:
          typeof value === "object" ? JSON.stringify(value) : String(value),
        clip: true,
      });
    }
  }
  return entries;
}

/**
 * Recursive ATIF trajectory block (root or nested subagent).
 * Uses bounded pagination (`STEP_PAGE_SIZE = 200`), depth-bounded open state
 * (`OPEN_DEPTH = 2`), shared result/subagent templates, and Material expansion
 * panels for disclosures.
 */
@Component({
  selector: "aqua-atif-trajectory-block",
  imports: [
    AtifClippedTextComponent,
    AtifFailedBadgeComponent,
    AtifLongTextComponent,
    AtifMarkerBadgesComponent,
    AtifPartsComponent,
    MatButtonModule,
    MatExpansionModule,
    MatIconModule,
    MatTooltipModule,
    NgTemplateOutlet,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @let traj = trajectory();
    <div class="traj-block">
      <!-- Reusable tool result + subagent template (shared by paired & unpaired results) -->
      <ng-template #resultBlock let-res>
        <div
          class="result-card"
          [class.result-card-error]="!!res.error"
          data-testid="atif-result"
        >
          <div class="result-head">
            <span class="field-label">Response</span>
            @if (res.error; as rErr) {
              <aqua-atif-failed-badge [error]="rErr" what="Tool call" />
            }
            <aqua-atif-marker-badges [markers]="res.markers" />
          </div>
          <aqua-atif-parts [parts]="res.content" [mono]="true" />

          @for (ref of res.subagents; track ref.path) {
            <div class="subagent-shell" data-testid="atif-subagent">
              <div class="subagent-head">
                <span class="field-label">Sub-agent</span>
                @if (resolveSubagentRefName(ref); as refName) {
                  <aqua-atif-clipped-text
                    [text]="refName"
                    [mono]="true"
                    class="meta-val"
                  />
                }
                <aqua-atif-marker-badges [markers]="ref.markers" />
              </div>
              @if (ref.trajectory; as subTraj) {
                <mat-expansion-panel
                  class="disclosure-panel disclosure-panel-plain"
                  [expanded]="isSubagentOpen(subTraj.path)"
                  (opened)="setSubagentOpen(subTraj.path, true)"
                  (closed)="setSubagentOpen(subTraj.path, false)"
                  data-testid="subagent-disclosure"
                >
                  <mat-expansion-panel-header>
                    <mat-panel-title>
                      {{ formatStepCount(subTraj.steps.length) }}
                    </mat-panel-title>
                  </mat-expansion-panel-header>
                  @if (isSubagentOpen(subTraj.path)) {
                    <div class="subagent-body">
                      <aqua-atif-trajectory-block
                        [trajectory]="subTraj"
                        [isRoot]="false"
                      />
                    </div>
                  }
                </mat-expansion-panel>
              } @else if (ref.shownElsewhere !== null) {
                <p class="aqua-empty-line">
                  Shown above@if (ref.shownElsewhere) {, where
                    <aqua-atif-clipped-text
                      [text]="ref.shownElsewhere"
                      [mono]="true"
                    />
                    was first called}.
                </p>
              } @else {
                <p class="aqua-empty-line">The sub-agent is not in this trajectory file.</p>
              }
            </div>
          }
        </div>
      </ng-template>

      <!-- Checks / missing data banner -->
      @if (ownChecks().length > 0 || traj.markers.length > 0) {
        <section
          [attr.aria-labelledby]="bannerTitleId"
          class="checks-banner"
          [class.aqua-notice]="isRoot()"
          [class.aqua-notice-warning]="isRoot()"
          data-testid="checks-banner"
        >
          <mat-icon svgIcon="warning" class="checks-icon" aria-hidden="true" />
          <div class="checks-copy">
          <h3 [id]="bannerTitleId" class="checks-title">
            {{ bannerHeading() }}
          </h3>

          @if (ownChecks().length > 0) {
            <ul class="checks-list">
              @for (check of ownChecks(); track check.check_id) {
                <li>
                  <strong class="check-name"
                    ><aqua-atif-clipped-text
                      [text]="capitalizeText(check.name)"
                  /></strong>
                  not run:
                  <aqua-atif-clipped-text [text]="check.summary" />.
                </li>
              }
            </ul>
          }

          @if (traj.markers.length > 0) {
            <div class="missing-group">
              <span class="field-label"
                >Missing from the {{ whatLabel() }}</span
              >
              <aqua-atif-marker-badges [markers]="traj.markers" />
            </div>
          }

          @if (otherChecks().length > 0) {
            <p class="item-checks" data-testid="item-checks">
              Not run on some steps or sub-agents:
              @for (
                check of otherChecks();
                track check.check_id;
                let i = $index
              ) {
                @if (i > 0) {, }<aqua-atif-clipped-text [text]="check.name" />
              }. A warning on each one says which.
            </p>
          }
          </div>
        </section>
      } @else if (otherChecks().length > 0) {
        <p class="item-checks" data-testid="item-checks">
          Not run on some steps or sub-agents:
          @for (check of otherChecks(); track check.check_id; let i = $index) {
            @if (i > 0) {, }<aqua-atif-clipped-text [text]="check.name" />
          }. A warning on each one says which.
        </p>
      }

      <!-- Trajectory metadata header -->
      <div class="traj-meta">
        <aqua-atif-clipped-text
          [text]="agentTitle()"
          [mono]="true"
          class="agent-title"
        />
        @if (traj.trajectoryId) {
          <aqua-atif-clipped-text
            [text]="traj.trajectoryId"
            [mono]="true"
            class="meta-val"
          />
        }
        @if (traj.agentModel) {
          <aqua-atif-clipped-text
            [text]="traj.agentModel"
            [mono]="true"
            class="meta-val"
          />
        }
        @if (traj.schemaVersion) {
          <aqua-atif-clipped-text
            [text]="traj.schemaVersion"
            class="meta-val"
          />
        }
        @if (traj.error; as tErr) {
          <aqua-atif-failed-badge [error]="tErr" what="Trajectory" />
        }
      </div>

      @if (finalMetricEntries().length > 0) {
        <dl
          class="metrics-dl"
          [attr.aria-label]="'Usage of the ' + whatLabel()"
        >
          @for (m of finalMetricEntries(); track m.key) {
            <div class="metric-pair">
              <dt [matTooltip]="m.key">
                <aqua-atif-clipped-text [text]="formatMetricLabel(m.key)" />
              </dt>
              <dd class="metric-dd aqua-tabular">
                @if (m.clip) {
                  <aqua-atif-clipped-text [text]="m.display" />
                } @else {
                  {{ m.display }}
                }
              </dd>
            </div>
          }
        </dl>
      }

      <!-- Steps list -->
      @if (traj.steps.length === 0) {
        <p class="aqua-empty-line">No step was recorded.</p>
      } @else {
        <div class="steps-list">
          @for (step of visibleSteps(); track step.path; let idx = $index) {
            @if (step.isContextBoundary) {
              <div class="context-boundary" data-testid="context-boundary">
                <span class="boundary-line" aria-hidden="true"></span>
                <span class="boundary-label">
                  Context boundary: the agent's context starts again here
                </span>
                <span class="boundary-line" aria-hidden="true"></span>
              </div>
            }

            <article
              class="step-card"
              [class.step-card-nested]="!isRoot()"
              [class.step-card-error]="!!step.error"
              [class.step-card-copied]="step.isCopiedContext"
              [attr.aria-labelledby]="buildStepTitleId(idx)"
              data-testid="atif-step"
            >
              <header class="step-header">
                <span [id]="buildStepTitleId(idx)" class="step-title">
                  Step <aqua-atif-clipped-text [text]="step.stepId || '?'" />
                </span>
                <span
                  class="source-badge"
                  [attr.data-source]="resolveSourceKind(step.source)"
                >
                  <aqua-atif-clipped-text
                    [text]="capitalizeText(step.source || 'unknown source')"
                  />
                </span>
                @if (step.isCopiedContext) {
                  <span
                    class="copied-badge"
                    tabindex="0"
                    matTooltip="Copied from an earlier trajectory as context, not a new action."
                  >
                    <mat-icon
                      svgIcon="content_copy"
                      class="mini-icon"
                      aria-hidden="true"
                    />
                    <span>Copied context</span>
                  </span>
                }
                @if (step.modelName) {
                  <aqua-atif-clipped-text
                    [text]="step.modelName"
                    [mono]="true"
                    class="meta-val"
                  />
                }
                @if (step.timestamp; as ts) {
                  <time class="meta-val aqua-tabular" [attr.datetime]="ts">
                    {{ formatStepTime(ts) }}
                  </time>
                }
                @if (step.error; as sErr) {
                  <aqua-atif-failed-badge [error]="sErr" what="Step" />
                }
              </header>

              <aqua-atif-marker-badges [markers]="step.markers" />
              <aqua-atif-parts [parts]="step.message" />

              @if (step.reasoning) {
                <mat-expansion-panel class="disclosure-panel">
                  <mat-expansion-panel-header>
                    <mat-panel-title>Reasoning</mat-panel-title>
                  </mat-expansion-panel-header>
                  <div class="reasoning-body">
                    <aqua-atif-long-text
                      [text]="step.reasoning"
                      [muted]="true"
                    />
                  </div>
                </mat-expansion-panel>
              }

              @for (call of step.toolCalls; track call.path) {
                <div
                  class="tool-call-card"
                  [class.tool-call-failed]="hasCallError(call)"
                  data-testid="atif-tool-call"
                >
                  <div class="tool-call-head">
                    <aqua-atif-clipped-text
                      [text]="nameToolCall(call.functionName)"
                      [mono]="true"
                      class="tool-fn-name"
                    />
                    @if (call.toolCallId) {
                      <aqua-atif-clipped-text
                        [text]="call.toolCallId"
                        [mono]="true"
                        class="meta-val"
                      />
                    }
                    <aqua-atif-marker-badges [markers]="call.markers" />
                  </div>

                  @if (formatJson(call.arguments); as argsText) {
                    <div
                      class="json-box"
                      tabindex="0"
                      role="region"
                      [attr.aria-label]="
                        nameToolCall(call.functionName) + ' arguments'
                      "
                    >
                      <aqua-atif-long-text [text]="argsText" [mono]="true" />
                    </div>
                  }

                  @if (call.results.length === 0) {
                    <p class="aqua-empty-line">No response was recorded.</p>
                  }

                  @for (res of call.results; track res.path) {
                    <ng-container
                      *ngTemplateOutlet="resultBlock; context: { $implicit: res }"
                    />
                  }
                </div>
              }

              @if (step.unpairedResults.length > 0) {
                <div class="unpaired-group">
                  <span class="field-label">Responses with no tool call</span>
                  @for (res of step.unpairedResults; track res.path) {
                    <ng-container
                      *ngTemplateOutlet="resultBlock; context: { $implicit: res }"
                    />
                  }
                </div>
              }

              @if (listStepMetricEntries(step); as sMetrics) {
                @if (sMetrics.length > 0) {
                  <dl class="metrics-dl" aria-label="Usage of this step">
                    @for (m of sMetrics; track m.key) {
                      <div class="metric-pair">
                        <dt [matTooltip]="m.key">
                          <aqua-atif-clipped-text [text]="formatMetricLabel(m.key)" />
                        </dt>
                        <dd class="metric-dd aqua-tabular">
                          @if (m.clip) {
                            <aqua-atif-clipped-text [text]="m.display" />
                          } @else {
                            {{ m.display }}
                          }
                        </dd>
                      </div>
                    }
                  </dl>
                }
              }
            </article>
          }

          @if (showMoreInfo(); as more) {
            <button
              type="button"
              matButton="text"
              class="show-more-btn"
              (click)="showMore()"
            >
              {{ more.label }}
            </button>
          }
        </div>
      }

      <!-- Unreferenced subagents -->
      @if (traj.unreferencedSubagents.length > 0) {
        <div class="unref-group">
          <span class="field-label">Sub-agents that no step called</span>
          @for (sub of traj.unreferencedSubagents; track sub.path) {
            <div class="subagent-shell" data-testid="atif-subagent">
              <div class="subagent-head">
                <span class="field-label">Sub-agent</span>
                @if (sub.trajectoryId) {
                  <aqua-atif-clipped-text
                    [text]="sub.trajectoryId"
                    [mono]="true"
                    class="meta-val"
                  />
                }
              </div>
              <mat-expansion-panel
                class="disclosure-panel disclosure-panel-plain"
                [expanded]="isSubagentOpen(sub.path)"
                (opened)="setSubagentOpen(sub.path, true)"
                (closed)="setSubagentOpen(sub.path, false)"
                data-testid="subagent-disclosure"
              >
                <mat-expansion-panel-header>
                  <mat-panel-title>
                    {{ formatStepCount(sub.steps.length) }}
                  </mat-panel-title>
                </mat-expansion-panel-header>
                @if (isSubagentOpen(sub.path)) {
                  <div class="subagent-body">
                    <aqua-atif-trajectory-block
                      [trajectory]="sub"
                      [isRoot]="false"
                    />
                  </div>
                }
              </mat-expansion-panel>
            </div>
          }
        </div>
      }
    </div>
  `,
  styles: `
    .traj-block {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    /* Over the steps of the trajectory the block is the warning notice of a
       page (the shared notice classes give it the fill and the inset).
       Inside a subagent it belongs to its parent's card: the same icon,
       title and body without a box of its own. */
    .checks-banner {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-m);
    }

    .checks-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      flex-shrink: 0;
      color: var(--app-warning);
    }

    /* The body lines up under the title, past the icon column. */
    .checks-copy {
      display: flex;
      flex: 1 1 0;
      flex-direction: column;
      gap: var(--app-space-s);
      min-width: 0;
    }

    .checks-title {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--app-status-warning-text);
    }

    .checks-list {
      margin-block: 0;
      padding-left: var(--app-space-xl);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .check-name {
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .missing-group {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .item-checks {
      margin-block: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .traj-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s);
    }

    .agent-title {
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .meta-val {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .metrics-dl {
      display: flex;
      flex-wrap: wrap;
      gap: var(--app-space-xs) var(--app-space-l);
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .metric-pair {
      display: inline-flex;
      gap: var(--app-space-xs);
    }

    .metric-dd {
      margin: 0;
      color: var(--mat-sys-on-surface);
      font-weight: var(--mat-sys-title-small-weight);
    }

    .steps-list {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .context-boundary {
      display: flex;
      align-items: center;
      gap: var(--app-space-m);
      margin: var(--app-space-xs) 0;
    }

    .boundary-line {
      flex: 1 1 auto;
      height: var(--app-border-width);
      background-color: var(--mat-sys-outline-variant);
    }

    .boundary-label {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .step-card {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      padding: var(--app-space-m) var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-surface-bright);
      box-shadow: var(--app-card-ring);
    }

    /* Forced colors remove the fills and the ring: an edge marks a step
       that is a card, its badges and the wells of a tool call. */
    @media (forced-colors: active) {
      .step-card:not(.step-card-nested),
      .source-badge,
      .copied-badge,
      .json-box,
      .result-card {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    /* Steps of a subagent are listed inside their parent's result: flat rows
       with a divider, not cards within a card. */
    .step-card-nested {
      padding: var(--app-space-m) 0 0;
      border-radius: 0;
      background-color: transparent;
      box-shadow: none;
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .step-card-error {
      border: var(--app-border-width) solid var(--mat-sys-error);
    }

    .step-card-nested.step-card-error,
    .step-card-nested.step-card-copied {
      padding: var(--app-space-m);
      border-radius: var(--mat-sys-corner-small);
    }

    .step-card-copied {
      box-shadow: none;
      border: var(--app-border-width) dashed var(--mat-sys-on-surface-variant);
    }

    .step-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s);
    }

    .step-title {
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    /* Badges: small type on a 12px-cornered tint, 2px by 6px inside. */
    .source-badge,
    .copied-badge {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: var(--app-space-xs);
      padding: 2px 6px;
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--app-badge-grey);
      color: var(--app-badge-on-grey);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: 500;
      white-space: nowrap;
    }

    .source-badge[data-source="user"] {
      background-color: var(--app-badge-blue);
      color: var(--app-badge-on-blue);
    }

    .source-badge[data-source="agent"] {
      background-color: var(--app-badge-green);
      color: var(--app-badge-on-green);
    }

    .mini-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
    }

    /* A subagent already hangs off the rule on its left: no second frame. */
    mat-expansion-panel.disclosure-panel-plain {
      border: 0;
      border-radius: 0;
      background-color: transparent;
    }

    /* Reasoning hangs off a hairline rule, in the quiet text colour. */
    .reasoning-body {
      padding-inline-start: var(--app-space-l);
      border-inline-start: var(--app-border-width) solid
        var(--app-on-surface-low);
      color: var(--mat-sys-on-surface-variant);
    }

    .tool-call-card {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      padding: var(--app-space-m);
      border-radius: var(--mat-sys-corner-medium);
      background-color: var(--mat-sys-surface-dim);
    }

    @media (forced-colors: active) {
      .tool-call-card {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    /* A call is a dim well in its step card; only a failed one is framed. */
    .tool-call-failed {
      border: var(--app-border-width) solid var(--mat-sys-error);
    }

    .tool-call-head,
    .result-head,
    .subagent-head {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s);
    }

    .tool-fn-name {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .json-box {
      padding: var(--app-space-s) var(--app-space-m);
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-surface-bright);
      overflow-x: auto;
    }

    .result-card {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      padding: var(--app-space-m);
      border-radius: var(--mat-sys-corner-small);
      background-color: var(--mat-sys-surface-bright);
    }

    .result-card-error {
      border: var(--app-border-width) solid var(--mat-sys-error);
    }

    /* A failed call is already framed in the error color: one frame is enough. */
    .tool-call-failed .result-card-error {
      border: 0;
    }

    .field-label {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .subagent-shell {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
      padding-inline-start: var(--app-space-l);
      border-inline-start: var(--app-border-width) solid
        var(--app-on-surface-low);
    }

    .subagent-body {
      padding-top: var(--app-space-s);
    }

    .unpaired-group,
    .unref-group {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .show-more-btn {
      align-self: flex-start;
    }
  `,
})
class AtifTrajectoryBlockComponent {
  readonly formatMetricLabel = formatMetricLabel;
  private readonly state = inject(AtifStateService);
  private readonly uid = `atif-blk-${++nextUid}`;

  readonly trajectory = input.required<AtifTrajectory>();
  readonly isRoot = input(false);

  readonly bannerTitleId = `${this.uid}-banner`;

  readonly ownChecks = computed<AtifDisabledCheck[]>(() => {
    const holders = new Set(listTrajectoryHolders(this.trajectory().path));
    return this.state
      .disabledChecks()
      .filter((check) => check.holders.some((p) => holders.has(p)));
  });

  readonly otherChecks = computed<AtifDisabledCheck[]>(() => {
    if (!this.isRoot()) return [];
    const ownSet = new Set(this.ownChecks());
    return this.state.disabledChecks().filter((c) => !ownSet.has(c));
  });

  readonly whatLabel = computed(() =>
    this.isRoot() ? "trajectory" : "sub-agent",
  );

  readonly bannerHeading = computed(() =>
    this.ownChecks().length === 1
      ? `Part of the review was not run on this ${this.whatLabel()}`
      : this.ownChecks().length > 1
        ? `Parts of the review were not run on this ${this.whatLabel()}`
        : `Some data is missing from this ${this.whatLabel()}`,
  );

  readonly agentTitle = computed(() => {
    const t = this.trajectory();
    return (
      [t.agentName, t.agentVersion].filter(Boolean).join(" ") || "Unnamed agent"
    );
  });

  readonly finalMetricEntries = computed(() =>
    formatMetricsEntries(this.trajectory().finalMetrics),
  );

  readonly visibleSteps = computed(() => {
    const t = this.trajectory();
    const shown = this.state.plan().shown.get(t.path) ?? 0;
    return t.steps.slice(0, shown);
  });

  readonly showMoreInfo = computed(() => {
    const plan = this.state.plan();
    if (plan.cutAt !== this.trajectory().path || plan.hidden <= 0) return null;
    // The last batch is the rest, in the words of the plain transcript.
    if (plan.hidden <= STEP_PAGE_SIZE) {
      return {
        label: `Show the ${formatAquaNumber(plan.hidden)} other ${plan.hidden === 1 ? "step" : "steps"}`,
      };
    }
    return {
      label: `Show ${formatAquaNumber(STEP_PAGE_SIZE)} more steps (${formatAquaNumber(plan.hidden)} not shown)`,
    };
  });

  buildStepTitleId(index: number): string {
    return `${this.uid}-step-${index}`;
  }

  resolveSourceKind(source: string): string {
    if (source === "user" || source === "agent") return source;
    return "system";
  }

  capitalizeText(value: string): string {
    return formatSentenceCase(value);
  }

  formatStepCount(n: number): string {
    return `${formatAquaNumber(n)} ${n === 1 ? "step" : "steps"}`;
  }

  formatStepTime(iso: string): string {
    if (Number.isNaN(new Date(iso).getTime())) return iso;
    // Steps follow each other within seconds, so their times name them.
    return formatAquaDate(iso, "seconds");
  }

  formatJson(value: unknown): string {
    return formatAtifJson(value);
  }

  hasCallError(call: AtifToolCall): boolean {
    return call.results.some((r: AtifResult) => Boolean(r.error));
  }

  resolveSubagentRefName(ref: AtifSubagentRef): string | null {
    return ref.trajectoryId ?? ref.trajectoryPath ?? ref.sessionId;
  }

  isSubagentOpen(path: string): boolean {
    return this.state.isOpen(path);
  }

  setSubagentOpen(path: string, open: boolean): void {
    this.state.setOpen(path, open);
  }

  /** Names a tool call; one without a name, or with a name of spaces, is
   *  `unnamed tool` in every view. */
  nameToolCall(name: string | null | undefined): string {
    return name?.trim() || "unnamed tool";
  }

  listStepMetricEntries(step: AtifStep): MetricEntry[] {
    return formatMetricsEntries(step.metrics);
  }

  showMore(): void {
    this.state.showMore();
  }
}

/**
 * Top-level ATIF step view providing a scoped `AtifStateService`.
 */
@Component({
  selector: "aqua-atif-step-view",
  imports: [AtifTrajectoryBlockComponent],
  providers: [AtifStateService],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="atif-step-view" data-testid="atif-step-view">
      <aqua-atif-trajectory-block [trajectory]="doc().root" [isRoot]="true" />
    </div>
  `,
  styles: `
    .atif-step-view {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }
  `,
})
export class AtifStepViewComponent implements OnChanges {
  private readonly state = inject(AtifStateService);

  readonly doc = input.required<AtifTrajectoryDoc>();
  readonly disabledChecks = input<readonly AtifDisabledCheck[]>([]);
  readonly attachments = input<readonly TrajectoryAttachment[]>([]);
  readonly buildAttachmentUrl = input<BuildAttachmentUrl | null>(null);

  ngOnChanges(): void {
    this.state.configure({
      root: this.doc().root,
      disabledChecks: this.disabledChecks(),
      attachments: this.attachments(),
      buildAttachmentUrl: this.buildAttachmentUrl(),
    });
  }
}
