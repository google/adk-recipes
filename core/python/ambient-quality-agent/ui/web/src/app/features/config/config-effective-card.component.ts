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
import { MatExpansionModule } from "@angular/material/expansion";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { ErrorStateComponent } from "../../design/error-state.component";
import { LoadingStateComponent } from "../../design/loading-state.component";
import { RawJsonComponent } from "../../design/raw-json.component";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
} from "../../lib/aqua-types";
import { configLabel, configValue, groupConfig } from "../../lib/config-fields";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import { describeTelemetrySource } from "./config-helpers";
import {
  ConfigKvListComponent,
  type ConfigKvRow,
} from "./config-kv-list.component";

interface RenderedConfigGroup {
  readonly title: string;
  readonly rows: readonly ConfigKvRow[];
}

const LABEL_ACRONYMS: Readonly<Record<string, string>> = {
  aqa: "AQuA",
  aqua: "AQuA",
  gcs: "GCS",
  bq: "BQ",
  ai: "AI",
  sql: "SQL",
  id: "ID",
  ids: "IDs",
  sa: "SA",
  atif: "ATIF",
  utc: "UTC",
  uri: "URI",
  url: "URL",
  llm: "LLM",
  api: "API",
  iam: "IAM",
  gcp: "GCP",
  http: "HTTP",
  json: "JSON",
  ttl: "TTL",
};

const LABEL_OVERRIDES: Readonly<Record<string, string>> = {
  observed_agent_name: "Name",
  aqa_engine_id: "AQuA engine ID",
};

const PLAIN_WORDS = new Set([
  "—",
  "none",
  "yes",
  "no",
  "weighted",
  "loop",
  "auto",
  "default",
  "enabled",
  "disabled",
  "random",
  "stratified",
  "recent",
  "chronological",
  "newest",
  "oldest",
  "all",
  "daily",
  "weekly",
  "hourly",
  "global",
]);

const TECHNICAL_KEY_PATTERN =
  /(?:_model|_id|_dataset|_table|_bucket|_uri|_url|_glob|_sa|_queue|_topic|_sql|_selector|_dir|_directory|_project|_key)$|^project_id$|^observed_agent_name$/;

const TECHNICAL_VALUE_PATTERN = /:\/\/|[/\\@.:{[\]]|^[a-z0-9]+-[a-z0-9-]+$/i;

/**
 * Formats an effective-configuration key into a sentence-case label while
 * preserving known uppercase acronyms (AQuA, GCS, AI, SQL, ID, etc.).
 */
function formatEffectiveLabel(key: string): string {
  const override = LABEL_OVERRIDES[key];
  if (override) return override;
  const fallback = key.replace(/_/g, " ");
  const curated = configLabel(key);
  if (curated !== fallback) return curated;
  return key
    .split("_")
    .filter(Boolean)
    .map((part, index) => {
      const lower = part.toLowerCase();
      const acronym = LABEL_ACRONYMS[lower];
      if (acronym) return acronym;
      if (index === 0) {
        return lower.charAt(0).toUpperCase() + lower.slice(1);
      }
      return lower;
    })
    .join(" ");
}

/**
 * Distinguishes real technical identifiers, paths, models, and buckets (which
 * use monospace) from plain English words and numeric settings (body sans /
 * tabular numerals).
 */
function classifyEffectiveValue(
  key: string,
  raw: unknown,
  text: string,
): { mono: boolean; tabular: boolean } {
  if (raw === null || raw === undefined || raw === "" || text === "—") {
    return { mono: false, tabular: false };
  }
  if (typeof raw === "boolean") {
    return { mono: false, tabular: false };
  }
  if (typeof raw === "number") {
    return { mono: false, tabular: true };
  }
  if (PLAIN_WORDS.has(text.trim().toLowerCase())) {
    return { mono: false, tabular: false };
  }
  if (TECHNICAL_KEY_PATTERN.test(key) || TECHNICAL_VALUE_PATTERN.test(text)) {
    return { mono: true, tabular: false };
  }
  return { mono: false, tabular: false };
}

/** The Telemetry table card shows these keys, so this panel leaves them out. */
const TELEMETRY_CARD_KEYS: ReadonlySet<string> = new Set([
  "telemetry_dataset",
  "telemetry_table",
  "telemetry_location",
]);

/** Reports whether a setting holds no value: empty text, null or an empty list. */
function isUnset(value: unknown): boolean {
  return (
    value === "" ||
    value === null ||
    value === undefined ||
    (Array.isArray(value) && value.length === 0)
  );
}

/**
 * The settings fixed at deployment, read-only, in one closed panel: the
 * groups of settings that hold a value, one line that names the settings
 * without a value, and the raw configuration.
 */
@Component({
  selector: "aqua-config-effective-card",
  imports: [
    RawJsonComponent,
    ConfigKvListComponent,
    ErrorStateComponent,
    LoadingStateComponent,
    MatExpansionModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <mat-expansion-panel>
      <mat-expansion-panel-header>
        <mat-panel-title>Installation settings&ngsp;</mat-panel-title>
        <mat-panel-description>{{ description() }}</mat-panel-description>
      </mat-expansion-panel-header>

      <div class="settings-body">
        @if (configRef.loading()) {
          <aqua-loading-state
            label="Loading the configuration…"
            variant="inline"
            [rows]="3"
          />
        } @else if (configRef.error(); as err) {
          <aqua-error-state
            leadIn="Couldn't load the configuration"
            [error]="err"
            (retry)="refresh()"
          />
        } @else if (groups().length === 0 && unsetKeys().length === 0) {
          <p class="aqua-empty-line">AQuA returned no configuration.</p>
        } @else {
          @for (group of groups(); track group.title) {
            <div class="group-block">
              <h3 class="group-title">{{ group.title }}</h3>
              <aqua-config-kv-list [rows]="group.rows" />
            </div>
          }

          @if (unsetKeys(); as keys) {
            @if (keys.length > 0) {
              <p class="unset">
                {{
                  keys.length === 1
                    ? "1 setting is not set:"
                    : keys.length + " settings are not set:"
                }}
                @for (key of keys; track key) {
                  <span class="aqua-mono">{{ key }}</span
                  >{{ $last ? "" : ", " }}
                }
              </p>
            }
          }

          <mat-expansion-panel class="raw-panel">
            <mat-expansion-panel-header>
              <mat-panel-title>Raw configuration&ngsp;</mat-panel-title>
              <mat-panel-description>{{ rawNote() }}</mat-panel-description>
            </mat-expansion-panel-header>
            <ng-template matExpansionPanelContent>
              <aqua-raw-json
                [code]="rawJson()"
                label="Raw configuration JSON"
              />
            </ng-template>
          </mat-expansion-panel>
        }
      </div>
    </mat-expansion-panel>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    /* The groups of settings stand in one column inside the open panel. */
    .settings-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xl);
      min-width: 0;
    }

    /* The first row keeps its own padding under the label, as the rows of
       "Counters by stage" do: the list takes that padding back, so the gap
       gives it again. */
    .group-block {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .group-title {
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .unset {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

  `,
})
export class ConfigEffectiveCardComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);

  /** The note of the raw panel names whose configuration the JSON is. */
  readonly rawNote = computed(() => {
    const agent = this.agentContext.shownKey();
    return agent ? `full JSON payload for ${agent}` : "full JSON payload";
  });

  readonly configRef = this.cache.watch<EffectiveConfigResponse>(
    () => [
      ...buildAgentScope(this.agentContext.agentKey()),
      "effective-config",
    ],
    () => this.api.getConfig(this.agentContext.agentKey()),
    { staleTime: 5 * 60_000 },
  );

  readonly configMap = computed(() => this.configRef.data()?.config ?? {});

  readonly groups = computed<readonly RenderedConfigGroup[]>(() => {
    const config = this.configMap();
    const rawGroups = groupConfig(config).map((g) => ({
      title: g.title,
      entries: g.entries.filter(
        ([key, value]) => !TELEMETRY_CARD_KEYS.has(key) && !isUnset(value),
      ),
    }));

    const otherIdx = rawGroups.findIndex((g) => g.title === "Other");
    const otherGroup = otherIdx >= 0 ? rawGroups[otherIdx] : undefined;
    if (otherGroup) {
      const extraModels: Array<[string, unknown]> = [];
      const extraObserved: Array<[string, unknown]> = [];
      const remainingOther: Array<[string, unknown]> = [];
      const observedName =
        typeof config["observed_agent_name"] === "string"
          ? config["observed_agent_name"]
          : null;

      for (const entry of otherGroup.entries) {
        const [key, value] = entry;
        if (key.endsWith("_model")) {
          extraModels.push(entry);
        } else if (key === "agent_key") {
          if (observedName !== null && String(value ?? "") === observedName) {
            continue;
          }
          extraObserved.push(entry);
        } else {
          remainingOther.push(entry);
        }
      }

      if (extraObserved.length > 0) {
        const obsGroup = rawGroups.find((g) => g.title === "Observed agent");
        if (obsGroup) {
          obsGroup.entries.push(...extraObserved);
        } else {
          rawGroups.unshift({
            title: "Observed agent",
            entries: extraObserved,
          });
        }
      }

      if (extraModels.length > 0) {
        const modelsGroup = rawGroups.find((g) => g.title === "Models");
        if (modelsGroup) {
          modelsGroup.entries.push(...extraModels);
        } else {
          const insertAt = rawGroups.findIndex((g) => g.title === "Other");
          rawGroups.splice(insertAt >= 0 ? insertAt : rawGroups.length, 0, {
            title: "Models",
            entries: extraModels,
          });
        }
      }

      const updatedOtherIdx = rawGroups.findIndex((g) => g.title === "Other");
      if (updatedOtherIdx >= 0) {
        if (remainingOther.length > 0) {
          rawGroups[updatedOtherIdx] = {
            title: "Other",
            entries: remainingOther,
          };
        } else {
          rawGroups.splice(updatedOtherIdx, 1);
        }
      }
    }

    return rawGroups
      .filter((group) => group.entries.length > 0)
      .map((group) => ({
        title: group.title,
        rows: group.entries.map(([key, value]): ConfigKvRow => {
          const formatted = configValue(value);
          const label = formatEffectiveLabel(key);
          if (formatted.kind === "pills") {
            return {
              key,
              label,
              pills: formatted.items,
            };
          }
          const style = classifyEffectiveValue(key, value, formatted.text);
          return {
            key,
            label,
            // The source has the name the Telemetry table card gives it.
            value:
              key === "telemetry_ingestion_source"
                ? describeTelemetrySource(formatted.text)
                : formatted.text,
            mono: style.mono,
            tabular: style.tabular,
          };
        }),
      }));
  });

  readonly unsetKeys = computed<readonly string[]>(() =>
    Object.entries(this.configMap())
      .filter(([key, value]) => !TELEMETRY_CARD_KEYS.has(key) && isUnset(value))
      .map(([key]) => key),
  );

  readonly description = computed(() => {
    if (this.configRef.loading()) return "Loading…";
    if (this.configRef.error()) return "Couldn't load";
    const models =
      this.groups().find((group) => group.title === "Models")?.rows.length ?? 0;
    const counted =
      models > 0 ? `${models} ${models === 1 ? "model" : "models"}, ` : "";
    return `read-only · fixed when AQuA was installed · ${counted}storage and limits`;
  });

  readonly rawJson = computed(() => JSON.stringify(this.configMap(), null, 2));

  constructor() {
    this.dirtyRegistry.registerFetching("effective", () =>
      this.configRef.isFetching(),
    );
  }

  refresh(): void {
    void this.configRef.refresh();
  }
}
