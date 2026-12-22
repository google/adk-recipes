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
  input,
  output,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatIconModule } from "@angular/material/icon";
import { describeFailure } from "../lib/failure";

/**
 * Classifies read and action failures via `describeFailure()` and renders
 * them as a block. An empty deployment ("no-data") and an unready rollout
 * ("pending") are neutral: `--mat-sys-surface-dim`, the muted icon and the
 * on-surface summary. A real error is an alert: the
 * `--mat-sys-error-container` fill, the `--mat-sys-error` icon and the error
 * status text. The failed read of a whole page (`placement="page"`) stands
 * outside a sheet and has the corners and the inset of a notice.
 */
@Component({
  selector: "aqua-error-state",
  imports: [MatButtonModule, MatExpansionModule, MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div
      class="container"
      [class.page]="placement() === 'page'"
      [attr.data-kind]="failure().kind"
      [attr.role]="failure().kind === 'error' ? 'alert' : 'status'"
    >
      <div class="row">
        <mat-icon
          class="icon"
          [svgIcon]="iconName()"
          aria-hidden="true"
        />
        <div class="copy">
          <p class="summary">{{ summary() }}</p>
          @if (failure().hint; as hint) {
            <p class="hint">{{ hint }}</p>
          }
        </div>
      </div>

      @if (showRetry()) {
        <div class="actions">
          <button
            type="button"
            matButton="outlined"
            class="retry-btn"
            (click)="retry.emit()"
          >
            Try again
          </button>
        </div>
      }

      @if (failure().detail; as detail) {
        <mat-expansion-panel class="details-panel">
          <mat-expansion-panel-header>
            <mat-panel-title>Technical details</mat-panel-title>
          </mat-expansion-panel-header>
          <pre class="detail-text">{{ detail }}</pre>
        </mat-expansion-panel>
      }
    </div>
  `,
  styles: `
    /* The block asks its own width where its action stands. */
    :host {
      display: block;
      container-type: inline-size;
    }

    /* As in a notice, the action stands at the end of the text, on its
       center line, and the technical details take a line of their own. */
    .container {
      display: flex;
      flex-flow: row wrap;
      align-items: center;
      gap: var(--app-space-m);
      box-sizing: border-box;
      width: 100%;
      padding: var(--app-space-l);
      border-radius: var(--mat-sys-corner-extra-large);
      background-color: var(--mat-sys-surface-dim);
      color: var(--mat-sys-on-surface);
    }

    /* Forced colors remove the fill that marks the box: an edge does. */
    @media (forced-colors: active) {
      .container {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .container[data-kind="error"] {
      background-color: var(--mat-sys-error-container);
    }

    /* Outside a sheet the block is a notice: the corners and the inset of a
       card. A neutral one has the fill and the hairline of a sheet. */
    .container.page {
      padding: var(--app-space-m) var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
    }

    .container.page:not([data-kind="error"]) {
      background-color: var(--mat-sys-surface-bright);
      box-shadow: var(--app-card-ring);
    }

    .row {
      display: flex;
      flex: 1 1 240px;
      align-items: flex-start;
      gap: var(--app-space-m);
      min-width: 0;
    }

    .details-panel {
      flex: 1 1 100%;
    }

    /* As tall as the line of the summary, so the two stand on one line. */
    .icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      flex-shrink: 0;
      color: var(--mat-sys-on-surface-variant);
    }

    .container[data-kind="error"] .icon {
      color: var(--mat-sys-error);
    }

    .container[data-kind="error"] .summary {
      color: var(--app-status-error-text);
    }

    .copy {
      flex: 1 1 auto;
      min-width: 0;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .summary {
      margin: 0;
      min-width: 0;
      overflow-wrap: break-word;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
    }

    .hint {
      margin: 0;
      min-width: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-body-medium-weight);
      color: var(--mat-sys-on-surface);
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
    }

    /* In a narrow block the action stands under the text, at its start. */
    @container (max-width: 479px) {
      .row {
        flex-basis: 100%;
      }

      .actions {
        justify-content: flex-start;
        margin-inline-start: calc(var(--app-icon-m-size) + var(--app-space-m));
      }
    }

    /* Outside a sheet the block stacks where a notice does: on a phone. */
    @media (max-width: 599px) {
      .page .row {
        flex-basis: 100%;
      }

      .page .actions {
        justify-content: flex-start;
        margin-inline-start: calc(var(--app-icon-m-size) + var(--app-space-m));
      }
    }

    .detail-text {
      margin: 0;
      font-family: var(--app-font-mono);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }
  `,
})
export class ErrorStateComponent {
  readonly error = input.required<unknown>();
  readonly leadIn = input<string | null>(null);
  /** Where the block stands: inside a sheet, or as the notice of a page. */
  readonly placement = input<"block" | "page">("block");
  readonly retry = output<void>();

  readonly failure = computed(() => describeFailure(this.error()));

  readonly iconName = computed(() => {
    switch (this.failure().kind) {
      case "no-data":
        return "info";
      case "pending":
        return "schedule";
      case "error":
        return "error";
    }
  });

  readonly summary = computed(() => {
    const f = this.failure();
    const lead = this.leadIn()?.trim();
    if (f.kind === "error" && lead) {
      return `${lead}: ${f.cause}`;
    }
    return f.cause;
  });

  readonly showRetry = computed(() => this.failure().kind === "error");
}
