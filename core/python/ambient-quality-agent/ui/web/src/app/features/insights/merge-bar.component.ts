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
  ElementRef,
  input,
  output,
  signal,
  viewChild,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MarkdownComponent } from "../../design/markdown.component";
import { stripMarkdownForSummary } from "../../lib/aqa-markdown";
import type { InsightView } from "../../lib/aqua-types";

/**
 * Shown while the insights list is in merge-picking mode. Selecting a survivor
 * is an explicit step after picking duplicates so a real diagnosis is never
 * accidentally folded into an unverified guess.
 */
@Component({
  selector: "aqua-merge-bar",
  imports: [
    MarkdownComponent,
    MatButtonModule,
    MatIconModule,
    MatProgressSpinnerModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section
      class="merge-bar"
      role="region"
      aria-label="Merge duplicate insights"
    >
      <div class="header">
        <div class="lead">
          <mat-icon svgIcon="merge" class="lead-icon" aria-hidden="true" />
          <p class="instructions">
            Select two or more insights that show the same defect, then choose
            the insight to keep. The others are merged into it.
          </p>
        </div>
        <button
          #cancelBtn
          type="button"
          matButton="outlined"
          class="cancel-btn"
          [aria-disabled]="merging()"
          (click)="requestCancel()"
        >
          Cancel
        </button>
      </div>

      @if (selectedInsights().length > 0) {
        <div class="choices">
          <span class="choices-label">
            @if (canMerge()) {
              Choose the insight to keep:
            } @else {
              Select at least one more to merge:
            }
          </span>
          <ul class="choice-list">
            @for (insight of selectedInsights(); track insight.insight_id) {
              <li>
                <button
                  type="button"
                  matButton="outlined"
                  class="keep-btn"
                  [disabled]="!canMerge()"
                  [aria-disabled]="merging()"
                  [attr.aria-label]="
                    isMergingInto(insight.insight_id)
                      ? null
                      : describeKeep(insight)
                  "
                  (click)="requestMerge(insight.insight_id)"
                >
                  @if (isMergingInto(insight.insight_id)) {
                    <mat-spinner
                      matButtonIcon
                      class="aqua-button-spinner"
                      diameter="16"
                      strokeWidth="2"
                      aria-hidden="true"
                    />
                  }
                  @if (isMergingInto(insight.insight_id)) {
                    <span class="keep-prefix">Merging…</span>
                  } @else {
                    <span class="keep-prefix">Keep:</span>
                    <span class="keep-title">
                      <aqua-markdown
                        [markdown]="insight.refined_label || insight.label"
                        [inline]="true"
                      />
                    </span>
                  }
                </button>
              </li>
            }
          </ul>
        </div>
      }
    </section>
  `,
  styles: `
    /* A notice with choices: the fill, the hairline, the corners and the
       inset of a sheet. As in a notice, the icon stands on the first line of
       the text, Cancel on the center line of the text, and under the text on
       a phone. */
    .merge-bar {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
      padding: var(--app-space-m) var(--app-space-l);
      border-radius: var(--mat-sys-corner-large);
      background-color: var(--mat-sys-surface-bright);
      box-shadow: var(--app-card-ring);
    }

    /* Forced colors remove the fill and the ring that mark the bar: an
       edge does, as on a notice. */
    @media (forced-colors: active) {
      .merge-bar {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .header {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-m);
    }

    .lead {
      display: flex;
      flex: 1 1 0;
      align-items: flex-start;
      align-self: center;
      gap: var(--app-space-m);
      min-width: 0;
    }

    .cancel-btn {
      flex-shrink: 0;
      align-self: center;
    }

    @media (max-width: 599px) {
      .header {
        flex-wrap: wrap;
      }

      .lead {
        flex-basis: 100%;
      }

      .cancel-btn {
        margin-inline-start: calc(var(--app-icon-m-size) + var(--app-space-m));
      }
    }

    /* The muted 20px icon of a neutral notice. */
    .lead-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .instructions {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-body-medium-weight);
      color: var(--mat-sys-on-surface);
    }

    .choices {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .choices-label {
      font-size: var(--mat-sys-label-medium-size);
      line-height: var(--mat-sys-label-medium-line-height);
      font-weight: var(--mat-sys-label-medium-weight);
      color: var(--mat-sys-on-surface);
    }

    .choice-list {
      margin: 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    /* A full-width choice can wrap, and a pill shape does not hold two lines:
       it takes the corners and insets of an answer row instead. */
    .keep-btn {
      --mat-button-outlined-container-shape: var(--mat-sys-corner-medium);
      border-radius: var(--mat-sys-corner-medium);
      width: 100%;
      height: auto;
      padding: var(--app-space-m) var(--app-space-l);
      justify-content: flex-start;
      text-align: left;
      white-space: normal;
    }

    /* The spinner starts where the words of the other rows start. */
    .keep-btn .aqua-button-spinner {
      margin-inline-start: 0;
    }

    .keep-prefix {
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface);
      margin-inline-end: var(--app-space-xs);
    }

    .keep-title {
      color: var(--mat-sys-on-surface);
      overflow-wrap: anywhere;
    }

    /* With one row chosen the button cannot act: its words have the
       disabled ink of the button, as every disabled button. */
    .keep-btn:disabled .keep-prefix,
    .keep-btn:disabled .keep-title {
      color: inherit;
    }
  `,
})
export class MergeBarComponent {
  readonly insights = input.required<readonly InsightView[]>();
  readonly selected = input.required<ReadonlySet<string>>();
  readonly merging = input<boolean>(false);

  readonly cancelMerge = output<void>();
  readonly confirmMerge = output<string>();

  private readonly cancelBtn = viewChild("cancelBtn", { read: ElementRef });

  readonly selectedInsights = computed(() => {
    const sel = this.selected();
    return this.insights().filter((i) => sel.has(i.insight_id));
  });

  readonly canMerge = computed(() => this.selectedInsights().length >= 2);

  /** The insight whose "Keep" button started the merge that runs. */
  private readonly mergeTarget = signal<string | null>(null);

  /**
   * Starts the merge into one insight. While a merge runs the buttons keep
   * their look and the focus, and do nothing.
   *
   * Args:
   *   insightId: The insight that survives.
   */
  requestMerge(insightId: string): void {
    if (this.merging()) return;
    this.mergeTarget.set(insightId);
    this.confirmMerge.emit(insightId);
  }

  requestCancel(): void {
    if (this.merging()) return;
    this.cancelMerge.emit();
  }

  isMergingInto(insightId: string): boolean {
    return this.merging() && this.mergeTarget() === insightId;
  }

  /** Names a "Keep" button, as the row actions are named: the two parts
   *  of the button have a gap on the screen and no space between them. */
  describeKeep(insight: InsightView): string {
    // One line, as the button renders the text.
    return `Keep: ${stripMarkdownForSummary(insight.refined_label || insight.label, { inline: true })}`;
  }

  focusCancel(): void {
    (this.cancelBtn()?.nativeElement as HTMLElement | undefined)?.focus();
  }
}
