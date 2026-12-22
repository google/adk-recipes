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

import { ChangeDetectionStrategy, Component } from "@angular/core";
import type { DatatipModel } from "../../design/datatip.directive";
import { ALERT_RULES } from "../../lib/alerts";
import { ConfigSectionComponent } from "./config-section.component";

/**
 * When an investigation raises an alert. The rule is the one of the server
 * and has no setting: the card says what to expect in the inbox, and the
 * page of an investigation says which alert it raised.
 */
@Component({
  selector: "aqua-config-alerts-card",
  imports: [ConfigSectionComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section heading="Alerts" [headingTip]="alertsTip">
      <div class="alerts">
        <p class="alerts-lead">
          An investigation raises one alert when it ends, for the first of
          these that holds:
        </p>
        <ol class="alert-rules">
          @for (rule of rules; track rule.reason) {
            <li class="alert-rule">{{ rule.sentence }}</li>
          }
        </ol>
        <p class="alerts-note">
          A Custom investigation raises none, and neither does a skipped or a
          canceled one. An alert goes by email to the addresses set when AQuA
          was installed; without an address it is recorded and not sent. The page of an investigation names the alert it raised.
        </p>
      </div>
    </aqua-config-section>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .alerts {
      display: flex;
      flex-direction: column;
      min-width: 0;
    }

    .alerts-lead {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    /* The row form of a list of texts on this page: body-medium, 12px over
       and under a row, a hairline between rows. The numbers say the order
       the rules are tried in. */
    .alert-rules {
      margin: 0;
      padding: 0 0 0 var(--app-space-xl);
    }

    .alert-rule {
      padding-block: var(--app-space-m);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    .alert-rule + .alert-rule {
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .alerts-note {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }
  `,
})
export class ConfigAlertsCardComponent {
  readonly rules = ALERT_RULES;

  readonly alertsTip: DatatipModel = {
    title: "Alerts",
    summary:
      "What makes an investigation raise an alert. The rule is part of AQuA and has no setting here.",
  };
}
