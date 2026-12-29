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
  effect,
  inject,
} from "@angular/core";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import type { DatatipModel } from "../../design/datatip.directive";
import { PageFrameComponent } from "../../design/page-frame.component";
import { SectionSheetComponent } from "../../design/section-sheet.component";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
} from "../../lib/aqua-types";
import { readString } from "../../lib/config-fields";
import { ConfigAlertsCardComponent } from "./config-alerts-card.component";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import { ConfigEffectiveCardComponent } from "./config-effective-card.component";
import { ConfigGoalCardComponent } from "./config-goal-card.component";
import { ConfigMemoryCardComponent } from "./config-memory-card.component";
import { ConfigScheduleCardComponent } from "./config-schedule-card.component";
import { ConfigSelectorCardComponent } from "./config-selector-card.component";
import { ConfigSourceCardComponent } from "./config-source-card.component";
import { ConfigSummaryComponent } from "./config-summary.component";
import { ConfigTelemetryCardComponent } from "./config-telemetry-card.component";

const CONFIG_QUERY_SUFFIXES = [
  "goal",
  "goal-versions",
  "schedule",
  "investigations",
  "source",
  "memories",
  "effective-config",
] as const;

@Component({
  selector: "aqua-config-page",
  providers: [ConfigDirtyRegistryService],
  imports: [
    ConfigEffectiveCardComponent,
    ConfigGoalCardComponent,
    ConfigMemoryCardComponent,
    ConfigAlertsCardComponent,
    ConfigScheduleCardComponent,
    ConfigSelectorCardComponent,
    ConfigSourceCardComponent,
    ConfigTelemetryCardComponent,
    ConfigSummaryComponent,
    PageFrameComponent,
    SectionSheetComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    "(window:beforeunload)": "onBeforeUnload($event)",
  },
  template: `
    <aqua-page-frame
      heading="Configuration"
      [refreshable]="true"
      [refreshing]="dirtyRegistry.isRefreshing()"
      refreshTooltip="Refresh configuration"
      (refresh)="refreshAll()"
    >
      <div class="groups">
        <aqua-section-sheet>
          <aqua-config-summary />
        </aqua-section-sheet>

        <aqua-section-sheet
          id="reads"
          heading="What AQuA reads"
          [headingTip]="readsTip()"
          [bare]="true"
        >
          <div class="cards">
            <aqua-config-telemetry-card />
            <aqua-config-selector-card />
          </div>
        </aqua-section-sheet>

        <aqua-section-sheet
          id="checks"
          heading="What AQuA looks for"
          [headingTip]="looksForTip"
          [bare]="true"
        >
          <aqua-config-goal-card />
        </aqua-section-sheet>

        <aqua-section-sheet id="runs" heading="When AQuA runs" [bare]="true">
          <div class="cards">
            <aqua-config-schedule-card />
            <aqua-config-alerts-card />
          </div>
        </aqua-section-sheet>

        <aqua-section-sheet
          id="knows"
          heading="What AQuA knows"
          [headingTip]="knowsTip"
          [bare]="true"
        >
          <div class="cards">
            <aqua-config-source-card />
            <aqua-config-memory-card />
          </div>
        </aqua-section-sheet>

        <aqua-config-effective-card />
      </div>
    </aqua-page-frame>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* The groups stand further apart than the cards of one group, so each
       group reads as one block. */
    .groups {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxxxl);
    }

    /* A closed panel stands 24px under the block above it, as on every
       page. */
    .groups > aqua-config-effective-card {
      margin-top: calc(var(--app-space-xxl) - var(--app-space-xxxxl));
    }

    .cards {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
    }
  `,
})
export class ConfigPageComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly hostEl = inject<ElementRef<HTMLElement>>(ElementRef);
  readonly dirtyRegistry = inject(ConfigDirtyRegistryService);

  /** The cache entry of the cards that read the configuration. */
  private readonly configRef = this.cache.watch<EffectiveConfigResponse>(
    () => [
      ...buildAgentScope(this.agentContext.agentKey()),
      "effective-config",
    ],
    () => this.api.getConfig(this.agentContext.agentKey()),
    { staleTime: 5 * 60_000 },
  );
  private readonly agentName = computed(() =>
    readString(this.configRef.data()?.config ?? {}, "observed_agent_name"),
  );

  readonly readsTip = computed<DatatipModel>(() => {
    const name = this.agentName();
    return {
      title: "What AQuA reads",
      summary: name
        ? `The trajectories of ${name} that investigations read and sample.`
        : "The trajectories that investigations read and sample.",
    };
  });
  readonly looksForTip: DatatipModel = {
    title: "What AQuA looks for",
    summary:
      "The goal: what AQuA looks hardest at when it evaluates this agent.",
  };
  readonly knowsTip: DatatipModel = {
    title: "What AQuA knows",
    summary:
      "The source snapshot and the memories that chat and diagnosis use.",
  };

  private refreshPending = false;
  private sawRefreshing = false;

  constructor() {
    effect(() => {
      const refreshing = this.dirtyRegistry.isRefreshing();
      if (!this.refreshPending) return;
      if (refreshing) {
        this.sawRefreshing = true;
        return;
      }
      if (this.sawRefreshing) {
        this.refreshPending = false;
        this.sawRefreshing = false;
        queueMicrotask(() => {
          const active =
            typeof document !== "undefined" ? document.activeElement : null;
          if (!active || active === document.body) {
            const refreshBtn =
              this.hostEl.nativeElement.querySelector<HTMLButtonElement>(
                'button[aria-label="Refresh configuration"], button[aria-label="Refresh"]',
              );
            refreshBtn?.focus();
          }
        });
      }
    });
  }

  hasUnsavedChanges(): boolean {
    return this.dirtyRegistry.hasUnsavedChanges();
  }

  unsavedSectionNames(): readonly string[] {
    return this.dirtyRegistry.dirtySectionNames();
  }

  focusFirstDirtySection(): void {
    this.dirtyRegistry.focusFirstDirtySection();
  }

  onBeforeUnload(event: BeforeUnloadEvent): void {
    if (!this.hasUnsavedChanges()) return;
    event.preventDefault();
  }

  refreshAll(): void {
    this.refreshPending = true;
    this.sawRefreshing = false;
    const scope = buildAgentScope(this.agentContext.agentKey());
    for (const suffix of CONFIG_QUERY_SUFFIXES) {
      this.cache.invalidateKey([...scope, suffix]);
    }
  }
}
