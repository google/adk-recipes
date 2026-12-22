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
  input,
  output,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import type { DatatipModel } from "../../design/datatip.directive";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import { ConfigNoticeComponent } from "./config-notice.component";

/**
 * Shared Configuration card wrapper built on `<aqua-section-sheet>`: renders
 * the heading, optional heading datatip, optional Storage link, loading/error/
 * unavailable states, and section body consistently across the cards.
 */
@Component({
  selector: "aqua-config-section",
  imports: [
    ConfigNoticeComponent,
    ErrorStateComponent,
    LoadingStateComponent,
    MatButtonModule,
    MatIconModule,
    SectionSheetComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-section-sheet
      [heading]="heading()"
      [headingTip]="headingTip()"
      [subtitle]="subtitle()"
      [headingLevel]="3"
    >
      @if (storageUrl(); as url) {
        <div aquaSectionActions>
          <a
            matButton="text"
            class="storage-link"
            [attr.aria-label]="'Storage: ' + heading()"
            [href]="url"
            target="_blank"
            rel="noopener noreferrer"
          >
            <span>Storage</span>
            <mat-icon
              svgIcon="open_in_new"
              iconPositionEnd
              aria-hidden="true"
            />
          </a>
        </div>
      }

      <div class="section-body">
        <ng-content select="[aquaConfigMeta]" />

        @if (loading()) {
          <aqua-loading-state
            [label]="loadingLabel()"
            variant="inline"
            [rows]="3"
          />
        } @else if (error(); as err) {
          <aqua-error-state
            [leadIn]="errorLead()"
            [error]="err"
            (retry)="retry.emit()"
          />
        } @else if (unavailableReason(); as reason) {
          <aqua-config-notice tone="warning">
            <div class="unavailable-row">
              <span class="unavailable-copy">{{ reason }}</span>
              <button
                type="button"
                matButton="outlined"
                class="unavailable-retry"
                (click)="retry.emit()"
              >
                Try again
              </button>
            </div>
          </aqua-config-notice>
        } @else {
          <ng-content />
        }
      </div>
    </aqua-section-sheet>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .section-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
      min-width: 0;
    }

    .unavailable-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-m);
    }

    .unavailable-copy {
      flex: 1 1 auto;
      min-width: 0;
    }

    .unavailable-retry {
      flex-shrink: 0;
    }
  `,
})
export class ConfigSectionComponent {
  readonly heading = input.required<string>();
  readonly headingTip = input<DatatipModel | null>(null);
  readonly subtitle = input<string | null>(null);
  readonly storageUrl = input<string | null>(null);
  readonly loading = input(false);
  readonly loadingLabel = input("Loading the section…");
  readonly error = input<unknown>(undefined);
  readonly errorLead = input("Couldn't load the section");
  readonly unavailableReason = input<string | null>(null);

  readonly retry = output<void>();
}
