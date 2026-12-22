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
import { InsightDetailComponent } from "./insight-detail.component";
import { InsightsListComponent } from "./insights-list.component";

/**
 * Entry page for both `/insights` and `/insights/:insightId`.
 * Dispatches between the list view and detail view using the router-bound
 * `insightId` route parameter (`withComponentInputBinding()`).
 */
@Component({
  selector: "aqua-insights-page",
  imports: [InsightsListComponent, InsightDetailComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (insightId(); as id) {
      <aqua-insight-detail [insightId]="id" />
    } @else {
      <aqua-insights-list />
    }
  `,
})
export class InsightsPageComponent {
  readonly insightId = input<string | undefined>(undefined);
}
