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
  signal,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AquaHttpService } from "../api/aqua-http";
import { AgentContext } from "../data/agent-context";
import { QueryCache } from "../data/query-cache";
import { UndoSnackbarService } from "../design/undo-snackbar.service";
import { buildAgentScope, HttpError } from "../lib/aqua-types";
import {
  describeFailure,
  formatActionFailureSnackbar,
  formatFailureSnackbar,
} from "../lib/failure";

const BACKEND_TRANSPORT_ERROR_RE =
  /^(?:ConnectError|ConnectTimeout|ReadTimeout|RemoteProtocolError|ConnectionError|ConnectionRefusedError|OSError)\b|All connection attempts failed|ECONNREFUSED/i;

/**
 * Primary action that starts a manual investigation: a filled button
 * in a page header, or a filled icon button in the phone's top bar
 * (`compact`). It is available while other investigations run, shows an
 * indeterminate trackless spinner while its own request is on its way, and
 * surfaces lasting error notifications on failure.
 *
 * A page header instance carries the `page-action` class and is not drawn
 * on a phone, where the top bar holds the action.
 */
@Component({
  selector: "aqua-run-investigation-button",
  imports: [
    MatButtonModule,
    MatIconModule,
    MatProgressSpinnerModule,
    MatTooltipModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { "[class.is-absent]": "viewerMode()" },
  template: `
    @if (!viewerMode()) {
      @if (compact()) {
        <button
          type="button"
          mat-icon-button
          class="compact-cta"
          [aria-disabled]="busy()"
          [attr.aria-busy]="busy() ? 'true' : null"
          [matTooltip]="label()"
          [attr.aria-label]="label()"
          (click)="run()"
        >
          @if (busy()) {
            <mat-progress-spinner
              class="compact-spinner"
              mode="indeterminate"
              [diameter]="16"
              [strokeWidth]="2"
              [attr.tabindex]="null"
              aria-label="Starting the investigation"
            />
          } @else {
            <mat-icon svgIcon="play_arrow" aria-hidden="true" />
          }
        </button>
      } @else {
        <button
          type="button"
          matButton="filled"
          class="run-btn"
          [aria-disabled]="busy()"
          [attr.aria-busy]="busy() ? 'true' : null"
          [attr.aria-label]="label()"
          (click)="run()"
        >
          @if (busy()) {
            <mat-progress-spinner
              matButtonIcon
              class="aqua-button-spinner"
              mode="indeterminate"
              [diameter]="16"
              [strokeWidth]="2"
              [attr.tabindex]="null"
              aria-label="Starting the investigation"
            />
          } @else {
            <mat-icon matButtonIcon svgIcon="play_arrow" aria-hidden="true" />
          }
          {{ label() }}
        </button>
      }
    }
  `,
  styles: `
    /* A viewer has no button, and the host then takes no room and no gap
       among the actions of a header. */
    :host(.is-absent) {
      display: none;
    }

    @media (max-width: 599px) {
      :host(.page-action) {
        display: none;
      }
    }

    .run-btn {
      flex-shrink: 0;
    }

    .compact-cta {
      background-color: var(--mat-sys-secondary);
      color: var(--mat-sys-on-secondary);
      flex-shrink: 0;
    }

    /* The 16px spinner stands in the center of the 20px place of the icon. */
    .compact-spinner {
      margin: var(--app-space-xxs);
    }
  `,
})
export class RunInvestigationButtonComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly snackbar = inject(UndoSnackbarService);

  readonly compact = input(false);

  readonly viewerMode = this.agentContext.viewerMode;
  readonly starting = signal(false);

  /** Busy while the request to start is on its way, and no longer: the
   *  investigations that run are listed on the page, and the server refuses
   *  a start above the number it keeps in flight. */
  readonly busy = this.starting.asReadonly();

  readonly label = computed<string>(() =>
    this.starting() ? "Starting…" : "Run investigation",
  );

  async run(): Promise<void> {
    if (this.busy()) return;
    const agentKey = this.agentContext.agentKey();
    this.starting.set(true);
    try {
      const body = await this.api.startInvestigation(agentKey);
      if (body.error) {
        const message = this.formatStartError(body.error);
        this.snackbar.notifyFailure(
          formatFailureSnackbar("Couldn't run the investigation", message),
        );
      } else {
        this.snackbar.notify("Investigation started");
      }
    } catch (err) {
      this.snackbar.notifyFailure(
        formatActionFailureSnackbar("Couldn't run the investigation", err),
      );
    } finally {
      this.starting.set(false);
      this.cache.invalidatePrefix([
        ...buildAgentScope(agentKey),
        "investigations",
      ]);
    }
  }

  private formatStartError(rawError: string): string {
    if (BACKEND_TRANSPORT_ERROR_RE.test(rawError)) {
      return describeFailure(new HttpError(rawError, 503)).cause;
    }
    return describeFailure(new Error(rawError)).cause;
  }
}
