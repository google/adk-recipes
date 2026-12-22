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
import { ChangeDetectionStrategy, Component, input } from "@angular/core";
import { MatCardModule } from "@angular/material/card";
import type { DatatipModel } from "./datatip.directive";
import { TipLabelComponent } from "./tip-label.component";

/**
 * Section container with a section heading (`.aqua-section-heading`) above a
 * flat `mat-card` sheet (`surface-bright` + `--app-card-ring` 6% inset
 * hairline, 12px by 16px padding).
 *
 * The actions sit on the heading's line, with or without a subtitle under
 * it. `reserveSubtitle` keeps the subtitle's line while there is no subtitle,
 * for a section whose subtitle comes and goes with a filter: the sheet under
 * the header then stays where it is.
 */
@Component({
  selector: "aqua-section-sheet",
  imports: [MatCardModule, NgTemplateOutlet, TipLabelComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section class="section">
      @if (heading() || subtitle()) {
        <div class="section-header">
          <div class="heading-block">
            @if (heading(); as label) {
              <div class="heading-row">
                @if (headingLevel() === 3) {
                  <h3 class="aqua-card-heading">
                    <aqua-tip-label [label]="label" [tip]="headingTip()" />
                  </h3>
                } @else {
                  <h2 class="aqua-section-heading">
                    <aqua-tip-label [label]="label" [tip]="headingTip()" />
                  </h2>
                }
                @if (count(); as items) {
                  <span class="aqua-pill aqua-tabular heading-count">{{
                    items
                  }}</span>
                }
              </div>
            }
            @if (subtitle(); as sub) {
              <p class="subtitle">
                <span>{{ sub }}</span>
              </p>
            } @else if (reserveSubtitle()) {
              <p class="subtitle" aria-hidden="true">&nbsp;</p>
            }
          </div>
          <div class="actions">
            <ng-content select="[aquaSectionActions]" />
          </div>
        </div>
      }

      <ng-template #bodyContent>
        <ng-content />
      </ng-template>

      @if (bare()) {
        <div class="bare-content">
          <ng-container *ngTemplateOutlet="bodyContent" />
        </div>
      } @else {
        <mat-card
          appearance="raised"
          class="sheet"
          [class.sheet-flush]="padding() === 'flush'"
        >
          <ng-container *ngTemplateOutlet="bodyContent" />
        </mat-card>
      }
    </section>
  `,
  styles: `
    /* Host, section and sheet stretch, so sheets that share a grid row end at
       the same height. */
    :host {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .section {
      display: flex;
      flex: 1 1 auto;
      flex-direction: column;
      gap: var(--app-space-s);
      min-width: 0;
    }

    /* Start-aligned: the actions stay on the heading's line when a subtitle
       makes the heading block taller. */
    .section-header {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: var(--app-space-xs) var(--app-space-m);
      min-height: var(--app-button-height-small);
    }

    .heading-block {
      min-width: 0;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxs);
    }

    .heading-row {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      min-width: 0;
      min-height: var(--app-button-height-small);
    }

    /* As far from its heading as the count of a group heading. */
    .heading-count {
      margin-inline-start: var(--app-space-xs);
    }

    .subtitle {
      margin: 0;
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* As tall as the heading's line, so a control centers on that line. */
    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: var(--app-space-s);
      min-width: 0;
      max-width: 100%;
      min-height: var(--app-button-height-small);
    }

    .actions:empty {
      display: none;
    }

    .sheet {
      flex: 1 1 auto;
      padding: var(--app-space-m) var(--app-space-l);
      overflow: hidden;
      min-width: 0;
    }

    .sheet-flush {
      padding: 0;
    }

    .bare-content {
      min-width: 0;
    }
  `,
})
export class SectionSheetComponent {
  readonly heading = input<string | null>(null);
  readonly headingTip = input<DatatipModel | null>(null);
  /** How many items the section holds, in the neutral pill after the
   *  heading, as the count of a group heading. */
  readonly count = input<string | null>(null);
  readonly subtitle = input<string | null>(null);
  readonly reserveSubtitle = input(false);
  readonly headingLevel = input<2 | 3>(2);
  readonly padding = input<"default" | "flush">("default");
  readonly bare = input(false);
}
