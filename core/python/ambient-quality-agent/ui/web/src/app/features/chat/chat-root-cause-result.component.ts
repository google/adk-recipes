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
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { RouterLink } from "@angular/router";
import { AgentContext } from "../../data/agent-context";
import { StatusDisplayComponent } from "../../design/status-display.component";
import { formatNounCount } from "../../lib/formatters";
import type { StatusDisplay } from "../../lib/status-display";
import { RootCauseRecordComponent } from "../../shared/root-cause-record.component";
import type { RecordRootCausePayload } from "./chat-models";

/** The state of a stored diagnosis: the mark of a diagnosed insight. */
const RECORDED_STATUS: StatusDisplay = {
  key: "diagnosed",
  label: "Diagnosis recorded",
  icon: "check",
  presentation: "positive",
};

/**
 * Renders structured output from the `record_root_cause` tool inside chat
 * transcripts; a recorded diagnosis reads as on the page of its insight
 * (`<aqua-root-cause-record>`).
 */
@Component({
  selector: "aqua-chat-root-cause-result",
  imports: [
    MatExpansionModule,
    MatIconModule,
    RootCauseRecordComponent,
    RouterLink,
    StatusDisplayComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (!hasResult()) {
      <p class="rc-meta">Recording the diagnosis…</p>
    } @else if (errorText(); as err) {
      <div class="aqua-alert-line aqua-alert-line-error" role="alert">
        <span class="aqua-icon-slot" aria-hidden="true">
          <mat-icon
            class="aqua-alert-line-icon"
            svgIcon="error"
            aria-hidden="true"
          />
        </span>
        <span>{{ err }}</span>
      </div>
    } @else if (payload().recorded) {
      <section class="rc-record" data-testid="root-cause-record">
        <!-- The result first, with the mark of a diagnosed insight and the
             way to its page. -->
        <p class="rc-head aqua-status-lead">
          <aqua-status-display [status]="recordedStatus" />&ngsp;
          @if (payload().record?.insight_id; as insightId) {
            <a
              class="aqua-link rc-insight-link"
              [routerLink]="['/insights', insightId]"
              [queryParams]="agentQueryParams()"
              >Open the insight</a
            >
          }
        </p>
        @if (payload().record; as record) {
          <!-- As on the page of the insight: the cause, then the fix. -->
          <aqua-root-cause-record [record]="record" />
        }

        @if (warningText(); as warning) {
          <div class="aqua-alert-line aqua-alert-line-warning">
            <span class="aqua-icon-slot" aria-hidden="true">
              <mat-icon
                class="aqua-alert-line-icon"
                svgIcon="warning"
                aria-hidden="true"
              />
            </span>
            <span>{{ warning }}</span>
          </div>
        }
      </section>
    } @else {
      <div class="rc-record" data-testid="root-cause-rejected">
        <div class="aqua-alert-line aqua-alert-line-error" role="alert">
          <span class="aqua-icon-slot" aria-hidden="true">
            <mat-icon
              class="aqua-alert-line-icon"
              svgIcon="error"
              aria-hidden="true"
            />
          </span>
          <span>{{ notRecordedText() }}</span>
        </div>

        @if (rejected().length > 0) {
          <ul class="rejected-list">
            @for (edit of rejected(); track $index) {
              <li class="rejected-item">
                <span class="edit-path aqua-mono">
                  {{ edit.path }}:{{ edit.start_line }}-{{ edit.end_line }}
                </span>
              </li>
            }
          </ul>
        }

        @if (anchoredCount() > 0) {
          <p class="rc-meta">{{ anchoredText() }}</p>
        }
      </div>
    }

    <!-- The tool words its errors, reasons and warnings for the model: they
         stand under a fold, after the sentence of the page. -->
    @if (technicalDetails().length > 0) {
      <mat-expansion-panel class="details-panel">
        <mat-expansion-panel-header>
          <mat-panel-title>Technical details</mat-panel-title>
        </mat-expansion-panel-header>
        <ul class="detail-list">
          @for (detail of technicalDetails(); track $index) {
            <li class="detail-text">{{ detail }}</li>
          }
        </ul>
      </mat-expansion-panel>
    }
  `,
  styles: `
    :host {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .rc-record {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      width: 100%;
    }

    /* The state and, after it, the link to the insight, on one line. */
    .rc-head {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: var(--app-space-xs) var(--app-space-m);
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .rc-insight-link {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
    }

    .rc-meta {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .edit-path {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .detail-list,
    .rejected-list {
      margin: 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .details-panel {
      box-shadow: none;
      border: 1px solid var(--mat-sys-outline-variant);
    }

    .detail-text {
      font-family: var(--app-font-mono);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }
  `,
})
export class ChatRootCauseResultComponent {
  private readonly agentContext = inject(AgentContext);

  readonly recordedStatus = RECORDED_STATUS;
  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly result = input<unknown>(undefined);
  readonly hasResult = input.required<boolean>();

  readonly payload = computed<RecordRootCausePayload>(() => {
    const raw = this.result();
    return raw && typeof raw === "object"
      ? (raw as RecordRootCausePayload)
      : {};
  });

  readonly warnings = computed(() => this.payload().warnings ?? []);
  readonly rejected = computed(() => this.payload().rejected ?? []);
  readonly anchoredCount = computed(() => this.payload().anchored?.length ?? 0);

  /** An error of the tool is a diagnosis that was not recorded. The text
   *  of the tool is written for the model, so it stands in the details. */
  readonly errorText = computed(() =>
    this.payload().error?.trim() ? "No diagnosis was recorded." : null,
  );

  /** A proposed change of the code is a "code change" in every text. */
  readonly notRecordedText = computed(() => {
    const count = this.rejected().length;
    return count > 0
      ? `No diagnosis was recorded: ${formatNounCount(count, "code change")} did not match the source.`
      : "No diagnosis was recorded.";
  });

  readonly anchoredText = computed(
    () =>
      `${formatNounCount(this.anchoredCount(), "code change")} matched the source.`,
  );

  /** A recorded diagnosis that came with warnings says how many. */
  readonly warningText = computed(() => {
    const count = this.warnings().length;
    return count > 0
      ? `The diagnosis was recorded with ${formatNounCount(count, "warning")}.`
      : null;
  });

  /** What the tool said in its own words: its error, the reason of each
   *  code change that did not match, and its warnings. */
  readonly technicalDetails = computed<string[]>(() => {
    const error = this.payload().error?.trim();
    if (error) return [error];
    const reasons = this.rejected()
      .filter((edit) => edit.reason?.trim())
      .map(
        (edit) =>
          `${edit.path}:${edit.start_line}-${edit.end_line}: ${edit.reason.trim()}`,
      );
    return [...reasons, ...this.warnings()];
  });
}
