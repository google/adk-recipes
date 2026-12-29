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

import { ChangeDetectionStrategy, Component, inject } from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { RouterLink } from "@angular/router";
import { AgentContext } from "../data/agent-context";
import { EmptyStateComponent } from "../design/empty-state.component";
import { PageFrameComponent } from "../design/page-frame.component";
import { SectionSheetComponent } from "../design/section-sheet.component";

/**
 * Fallback route rendered when a URL matches no known view.
 */
@Component({
  selector: "aqua-not-found-page",
  imports: [
    EmptyStateComponent,
    MatButtonModule,
    PageFrameComponent,
    RouterLink,
    SectionSheetComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-page-frame heading="Page not found">
      <aqua-section-sheet>
        <aqua-empty-state
          heading="Page not found"
          description="Check the URL or return to Overview to inspect this agent's investigations and insights."
          icon="explore"
        >
          <a
            matButton="tonal"
            aquaEmptyActions
            [routerLink]="['/']"
            [queryParams]="agentContext.agentQueryParams()"
          >
            Overview
          </a>
        </aqua-empty-state>
      </aqua-section-sheet>
    </aqua-page-frame>
  `,
})
export class NotFoundPageComponent {
  readonly agentContext = inject(AgentContext);
}
