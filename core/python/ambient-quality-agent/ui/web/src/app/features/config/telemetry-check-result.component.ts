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
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  inject,
  input,
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AlertLineComponent } from "../../design/alert-line.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import type { GrantCommand, TelemetryCheck } from "../../lib/aqua-types";
import { buildGrantKey } from "./config-helpers";
import { ConfigNoticeComponent } from "./config-notice.component";
import {
  describeCheckStatus,
  formatCheckName,
  formatTelemetryField,
  judgeTelemetryCheck,
  type TelemetryTone,
} from "./telemetry-verdict";

/**
 * Displays the telemetry verification verdict, IAM grant commands with copy
 * buttons, backoff polling status, pending field changes, and read details.
 */
@Component({
  selector: "aqua-telemetry-check-result",
  imports: [
    AlertLineComponent,
    ConfigNoticeComponent,
    MatButtonModule,
    MatExpansionModule,
    MatIconModule,
    MatTooltipModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="check-results">
      @if (verdict(); as v) {
        <aqua-config-notice [tone]="v.tone" [heading]="v.title">
          {{ v.body }}
        </aqua-config-notice>
      }

      @if (result().grants.length > 0) {
        <div class="block">
          <p class="block-label">Grant access</p>
          <p class="meta">
            Run with your own credentials (for example, in Cloud Shell):
          </p>
          @for (grant of result().grants; track grantKey(grant)) {
            <div class="grant-cmd-box">
              <pre class="grant-cmd aqua-mono">{{ grant.command }}</pre>
              <button
                type="button"
                mat-icon-button
                class="copy-cmd-btn"
                [matTooltip]="
                  copiedGrant() === grantKey(grant) ? 'Copied' : 'Copy command'
                "
                [attr.aria-label]="
                  copiedGrant() === grantKey(grant) ? 'Copied' : 'Copy command'
                "
                (click)="copyGrant(grant)"
              >
                <mat-icon
                  [svgIcon]="
                    copiedGrant() === grantKey(grant) ? 'check' : 'content_copy'
                  "
                  aria-hidden="true"
                />
              </button>
            </div>
          }
          <p class="meta" role="status">
            @if (checking()) {
              Checking again…
            } @else if (recheckDelay() !== undefined) {
              AQuA checks again by itself. A new grant can take several minutes
              to take effect.
            } @else {
              Still denied. A new grant can take several minutes to take effect;
              check again later.
            }
          </p>
        </div>
      }

      @if (saveable()) {
        <div class="block">
          <p class="block-label">Changes on save</p>
          <dl class="changes-list">
            @for (change of result().changes; track change.field) {
              <div class="change-row">
                <dt class="change-label">{{ fieldLabel(change.field) }}</dt>
                <dd class="change-values">
                  <span class="aqua-mono">{{ formatVal(change.before) }}</span>
                  <span aria-hidden="true">→</span>
                  <span class="aqua-sr-only">to</span>
                  <span class="aqua-mono after-val">{{
                    formatVal(change.after)
                  }}</span>
                  @if (filledReason(change.field); as reason) {
                    <span class="meta" tabindex="0" [matTooltip]="reason">
                      from the table
                    </span>
                  }
                </dd>
              </div>
            }
          </dl>
        </div>
      }

      <mat-expansion-panel
        class="reads-panel"
        [expanded]="hasNonPassingCheck()"
      >
        <mat-expansion-panel-header>
          <mat-panel-title>Reads as {{ serviceAccount() }}</mat-panel-title>
        </mat-expansion-panel-header>
        <ul class="reads-list">
          @for (c of result().checks; track c.name) {
            <li class="read-row">
              <mat-icon
                class="read-icon"
                [attr.data-tone]="statusInfo(c.status).tone"
                [svgIcon]="toneIcon(statusInfo(c.status).tone)"
                aria-hidden="true"
              />
              <div class="read-copy">
                <p class="read-title">
                  {{ checkName(c.name) }}
                  @if (c.status === "passed") {
                    <span class="aqua-sr-only"> ok</span>
                  } @else {
                    <span
                      class="read-word"
                      [attr.data-tone]="statusInfo(c.status).tone"
                    >
                      {{ statusInfo(c.status).word }}
                    </span>
                  }
                </p>
                @if (c.detail) {
                  <p class="meta">{{ c.detail }}</p>
                }
                @if (c.target && c.target !== fullTableTarget()) {
                  <p class="meta aqua-mono">{{ c.target }}</p>
                }
              </div>
            </li>
          }
        </ul>
      </mat-expansion-panel>

      @if (result().ungranted.length > 0) {
        <p class="meta">
          No grant command for
          <span class="aqua-mono">{{ result().ungranted.join(", ") }}</span>.
          Manually grant {{ serviceAccount() }} read access.
        </p>
      }

      @if (recordedGrants().length > 0) {
        <p class="meta" role="status">
          AQuA noted these grants for this agent, so detaching the agent
          revokes them:
          <span class="aqua-mono">{{ recordedGrants().join(", ") }}</span>.
        </p>
      }

      @if (recordFailure(); as failure) {
        <aqua-alert-line [message]="failure" />
      }
    </div>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .check-results {
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
      padding-top: var(--app-space-l);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
    }

    .block {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .block-label {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .meta {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

    /* An outlined code block: a bright card with a hairline border. */
    .grant-cmd-box {
      position: relative;
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-surface-bright);
      border: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    /* The end inset keeps the command clear of the copy button. */
    .grant-cmd {
      margin: 0;
      padding: var(--app-space-m) var(--app-space-xxxxl) var(--app-space-xl)
        var(--app-space-xl);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      white-space: pre-wrap;
      word-break: break-all;
      color: var(--mat-sys-on-surface);
    }

    .copy-cmd-btn {
      position: absolute;
      top: var(--app-space-xs);
      right: var(--app-space-xs);
    }

    .changes-list {
      margin: 0;
      display: flex;
      flex-direction: column;
    }

    .change-row {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: var(--app-space-m);
      padding: var(--app-space-s) 0;
      border-bottom: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .change-row:last-child {
      border-bottom: 0;
    }

    .change-label {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .change-values {
      margin: 0;
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .after-val {
      color: var(--mat-sys-on-surface);
      font-weight: var(--mat-sys-title-small-weight);
    }

    .reads-list {
      margin: 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .read-row {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-s);
    }

    /* The margin centers the icon on the first line of text. */
    .read-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      margin-block: calc(
        (var(--mat-sys-body-small-line-height) - var(--app-icon-s-size)) / 2
      );
      flex-shrink: 0;
    }

    .read-icon[data-tone="success"] {
      color: var(--app-positive);
    }

    .read-icon[data-tone="warning"] {
      color: var(--app-warning);
    }

    .read-icon[data-tone="error"] {
      color: var(--mat-sys-error);
    }

    .read-icon[data-tone="muted"] {
      color: var(--mat-sys-on-surface-variant);
    }

    .read-copy {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      min-width: 0;
      flex: 1 1 auto;
    }

    .read-title {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface);
    }

    .read-word {
      margin-left: var(--app-space-s);
      font-weight: var(--mat-sys-title-small-weight);
    }

    /* The word has the status text color; the icon alone has the color
       of the mark. */
    .read-word[data-tone="warning"] {
      color: var(--app-status-warning-text);
    }

    .read-word[data-tone="error"] {
      color: var(--app-status-error-text);
    }

    .read-word[data-tone="muted"] {
      color: var(--mat-sys-on-surface-variant);
    }
  `,
})
export class TelemetryCheckResultComponent {
  private readonly clipboard = inject(Clipboard);
  private readonly destroyRef = inject(DestroyRef);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly notifications = inject(UndoSnackbarService);

  readonly result = input.required<TelemetryCheck>();
  readonly agentName = input("");
  readonly fullTableTarget = input("");
  readonly saveable = input(false);
  readonly checking = input(false);
  readonly recheckDelay = input<number | undefined>(undefined);
  readonly recordedGrants = input<readonly string[]>([]);
  readonly recordError = input<string | null>(null);

  /** The failed record of the grants as a sentence, for its alert line. */
  readonly recordFailure = computed(() => {
    const cause = this.recordError();
    return cause ? `Couldn't note the grants for this agent: ${cause}` : null;
  });

  readonly copiedGrant = signal<string | null>(null);
  private copiedTimer: ReturnType<typeof setTimeout> | null = null;

  readonly verdict = computed(() =>
    judgeTelemetryCheck(this.result(), this.agentName()),
  );

  readonly serviceAccount = computed(
    () => this.result().service_account || "AQuA's service account",
  );

  readonly hasNonPassingCheck = computed(() =>
    this.result().checks.some((c) => c.status !== "passed"),
  );

  constructor() {
    this.destroyRef.onDestroy(() => {
      if (this.copiedTimer !== null) clearTimeout(this.copiedTimer);
    });
  }

  grantKey(grant: GrantCommand): string {
    return buildGrantKey(grant);
  }

  copyGrant(grant: GrantCommand): void {
    const ok = this.clipboard.copy(grant.command);
    if (!ok) {
      this.notifications.notifyFailure("Couldn't copy the command");
      return;
    }
    this.copiedGrant.set(buildGrantKey(grant));
    void this.liveAnnouncer.announce("Command copied");
    if (this.copiedTimer !== null) clearTimeout(this.copiedTimer);
    this.copiedTimer = setTimeout(() => this.copiedGrant.set(null), 2000);
  }

  statusInfo(status: string) {
    return describeCheckStatus(status);
  }

  checkName(name: string): string {
    return formatCheckName(name);
  }

  fieldLabel(field: string): string {
    return formatTelemetryField(field);
  }

  formatVal(value: unknown): string {
    return value === null || value === undefined || value === ""
      ? "—"
      : String(value);
  }

  filledReason(field: string): string | undefined {
    return this.result().filled.find((f) => f.field === field)?.reason;
  }

  toneIcon(tone: TelemetryTone): string {
    if (tone === "success") return "check_circle";
    if (tone === "warning") return "warning";
    if (tone === "error") return "error";
    return "remove";
  }
}
