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
  inject,
} from "@angular/core";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import type { DatatipModel } from "../../design/datatip.directive";
import { buildAgentScope, type SourceResponse } from "../../lib/aqua-types";
import { formatAquaNumber, formatNounCount } from "../../lib/formatters";
import { formatBytes } from "../../lib/utils";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import {
  buildGcsConsoleUrl,
  formatPublishedAt,
  isUnreachable,
  resolveSectionError,
} from "./config-helpers";
import {
  ConfigKvListComponent,
  type ConfigKvRow,
} from "./config-kv-list.component";
import { ConfigNoticeComponent } from "./config-notice.component";
import { ConfigSectionComponent } from "./config-section.component";

@Component({
  selector: "aqua-config-source-card",
  imports: [
    ConfigKvListComponent,
    ConfigNoticeComponent,
    ConfigSectionComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section
      heading="Source snapshot"
      [headingTip]="sourceTip"
      [storageUrl]="gcsUrl()"
      [loading]="sourceRef.loading()"
      loadingLabel="Loading the source snapshot…"
      [error]="sectionError()"
      errorLead="Couldn't load the source snapshot"
      [unavailableReason]="missingReason()"
      (retry)="refresh()"
    >
      <aqua-config-kv-list [rows]="rows()" />

      @if (incomplete()) {
        <aqua-config-notice tone="warning">
          {{ incompleteSummary() }} at the publishing size cap, so no diagnosis
          can cite the lines that were left out.
        </aqua-config-notice>
      }
    </aqua-config-section>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }
  `,
})
export class ConfigSourceCardComponent {
  readonly sourceTip: DatatipModel = {
    title: "Source snapshot",
    summary:
      "Your agent's repository, published when the agent is deployed so chat and diagnosis can cite its code.",
  };

  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);

  readonly sourceRef = this.cache.watch<SourceResponse>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "source"],
    () => this.api.getSource(this.agentContext.agentKey()),
  );

  readonly sourceData = computed(() => this.sourceRef.data());
  readonly gcsUrl = computed(() => buildGcsConsoleUrl(this.sourceData()?.uri));
  readonly sectionError = computed<unknown>(() =>
    resolveSectionError(this.sourceRef.error(), this.sourceData()),
  );
  readonly missingReason = computed(() => {
    const data = this.sourceData();
    if (!data || data.available || isUnreachable(data)) return null;
    return data.reason ?? "No source snapshot published yet.";
  });
  readonly truncated = computed(() => this.sourceData()?.truncated_files ?? 0);
  readonly omitted = computed(() => this.sourceData()?.omitted_files ?? 0);
  readonly incomplete = computed(
    () => !this.missingReason() && (this.truncated() > 0 || this.omitted() > 0),
  );
  readonly published = computed(() =>
    formatPublishedAt(this.sourceData()?.created_at),
  );
  readonly revisionCount = computed(
    () => this.sourceData()?.revision_count ?? 0,
  );
  readonly incompleteSummary = computed(() => {
    const parts: string[] = [];
    const t = this.truncated();
    const o = this.omitted();
    if (t > 0) parts.push(`${formatNounCount(t, "file")} truncated`);
    if (o > 0) parts.push(`${formatNounCount(o, "file")} omitted`);
    return parts.join(" and ");
  });

  readonly rows = computed<readonly ConfigKvRow[]>(() => {
    const data = this.sourceData();
    const list: ConfigKvRow[] = [
      {
        key: "revision",
        label: "Agent revision",
        value: data?.revision || "—",
        note:
          this.revisionCount() > 1
            ? `(${formatAquaNumber(this.revisionCount())} snapshots kept)`
            : undefined,
        mono: true,
      },
      {
        key: "published",
        label: "Published",
        value: this.published() ?? "—",
      },
      {
        key: "files",
        label: "Files",
        value: formatAquaNumber(data?.file_count ?? 0),
        tabular: true,
      },
      {
        key: "size",
        label: "Size",
        value: formatBytes(data?.total_bytes ?? 0),
        tabular: true,
      },
    ];
    if (data?.agent_directory) {
      list.push({
        key: "agent_directory",
        label: "Agent directory",
        value: data.agent_directory,
        mono: true,
        wide: true,
      });
    }
    return list;
  });

  constructor() {
    this.dirtyRegistry.registerFetching("source", () =>
      this.sourceRef.isFetching(),
    );
  }

  refresh(): void {
    void this.sourceRef.refresh();
  }
}
