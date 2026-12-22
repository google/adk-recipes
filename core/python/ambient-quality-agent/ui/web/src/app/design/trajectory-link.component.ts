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
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { RouterLink } from "@angular/router";
import { AGENT_SEARCH_PARAM, type AgentKey } from "../lib/aqua-types";
import type { InvestigationRecordLike } from "../lib/investigation-summary";

/**
 * The link from an investigation to the chat that started it. It is drawn
 * only when the investigation recorded a chat, and never in read-only viewer
 * mode.
 */
@Component({
  selector: "aqua-trajectory-link",
  imports: [MatButtonModule, MatIconModule, RouterLink],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (!viewerMode()) {
      @if (contextId(); as cid) {
        <a
          matButton="text"
          class="chat-link"
          [routerLink]="['/c']"
          [queryParams]="buildChatQueryParams(cid)"
        >
          <mat-icon matButtonIcon svgIcon="chat" aria-hidden="true" />
          <span>Open the chat that started this investigation</span>
        </a>
      }
    }
  `,
  host: { "[class.is-absent]": "viewerMode() || !contextId()" },
  styles: `
    :host {
      display: inline-flex;
      align-items: center;
    }

    /* Without a link the host leaves the layout, so it takes no gap of
       the row it stands in. */
    :host(.is-absent) {
      display: none;
    }
  `,
})
export class TrajectoryLinkComponent {
  readonly investigation = input.required<
    InvestigationRecordLike & { context_id?: string | null }
  >();
  readonly agentKey = input<AgentKey>(undefined);
  readonly viewerMode = input(false);

  readonly contextId = computed(
    () => this.investigation().context_id?.trim() || null,
  );

  buildChatQueryParams(contextId: string): Record<string, string> {
    const key = this.agentKey();
    return key
      ? { id: contextId, [AGENT_SEARCH_PARAM]: key }
      : { id: contextId };
  }
}
