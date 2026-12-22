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

import { ChangeDetectionStrategy, Component, input } from "@angular/core";
import { MatIconModule } from "@angular/material/icon";
import { MarkdownComponent } from "../design/markdown.component";

/**
 * What a finding says, as a pair: what the agent did and what was expected
 * of it. Each side is a status pair, the icon in the color of its mark and
 * the word in its status text color, before a text in the on-surface ink.
 * The two icons differ by shape, so the pair reads without color too.
 *
 * One form for an evidence row of an insight and for a finding of a
 * trajectory. A side without a text is left out.
 */
@Component({
  selector: "aqua-finding-pair",
  imports: [MarkdownComponent, MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <dl class="pair">
      @if (actual(); as text) {
        <div class="pair-row" data-side="actual">
          <dt class="pair-label">
            <mat-icon class="pair-icon" svgIcon="cancel" aria-hidden="true" />
            <span>Actual</span>
          </dt>
          <dd class="pair-text">
            <aqua-markdown [markdown]="text" [inline]="true" />
          </dd>
        </div>
      }
      @if (expected(); as text) {
        <div class="pair-row" data-side="expected">
          <dt class="pair-label">
            <mat-icon
              class="pair-icon"
              svgIcon="check_circle"
              aria-hidden="true"
            />
            <span>Expected</span>
          </dt>
          <dd class="pair-text">
            <aqua-markdown [markdown]="text" [inline]="true" />
          </dd>
        </div>
      }
    </dl>
  `,
  styles: `
    /* No containment on the host: a row aligns other things with the
       baseline of the first line of the pair. */
    :host {
      display: block;
      min-width: 0;
    }

    /* One column for the two labels, so both texts start on one edge. */
    .pair {
      display: grid;
      grid-template-columns: max-content minmax(0, 1fr);
      gap: var(--app-space-s) var(--app-space-m);
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .pair-row {
      display: contents;
    }

    /* The label is as high as one line, so its icon stands on the first
       line of the text beside it. */
    .pair-label {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      white-space: nowrap;
    }

    .pair-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      flex-shrink: 0;
    }

    .pair-row[data-side="actual"] .pair-label {
      color: var(--app-status-error-text);
    }

    .pair-row[data-side="actual"] .pair-icon {
      color: var(--mat-sys-error);
    }

    .pair-row[data-side="expected"] .pair-label {
      color: var(--app-status-positive-text);
    }

    .pair-row[data-side="expected"] .pair-icon {
      color: var(--app-positive);
    }

    .pair-text {
      margin: 0;
      min-width: 0;
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }

    /* On a phone each label stands over its text. */
    @media (max-width: 599px) {
      .pair {
        grid-template-columns: minmax(0, 1fr);
        row-gap: var(--app-space-xxs);
      }

      .pair-row[data-side="expected"] .pair-label {
        margin-top: var(--app-space-s);
      }
    }
  `,
})
export class FindingPairComponent {
  /** What the agent did, as Markdown; empty for a finding without it. */
  readonly actual = input<string | null | undefined>(null);
  /** What was expected of the agent, as Markdown; empty when not recorded. */
  readonly expected = input<string | null | undefined>(null);
}
