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
  DestroyRef,
  ElementRef,
  effect,
  inject,
  signal,
  viewChild,
} from "@angular/core";
import { FormControl, FormGroup, Validators } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { AlertLineComponent } from "../../design/alert-line.component";
import type { DatatipModel } from "../../design/datatip.directive";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
  type TelemetryTable,
} from "../../lib/aqua-types";
import { readString } from "../../lib/config-fields";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import { describeTelemetrySource, watchAgentChange } from "./config-helpers";
import {
  ConfigKvListComponent,
  type ConfigKvRow,
} from "./config-kv-list.component";
import { ConfigSectionComponent } from "./config-section.component";
import { TelemetryCheckStore } from "./telemetry-check.store";
import { TelemetryCheckResultComponent } from "./telemetry-check-result.component";
import {
  TELEMETRY_FORM_ID,
  type TelemetryFormControls,
  TelemetryTableFormComponent,
} from "./telemetry-table-form.component";

const ATIF_FILES_SOURCE = "atif_files";
const PAYLOAD_SOURCES = new Set(["cloud_logging", "cloud_ops"]);

const TELEMETRY_HELP =
  "The test uses AQuA's service account to try each read an investigation " +
  "makes. It also detects the table's location and its telemetry format. " +
  "Nothing changes until you save.";

@Component({
  selector: "aqua-config-telemetry-card",
  providers: [TelemetryCheckStore],
  imports: [
    AlertLineComponent,
    ConfigKvListComponent,
    ConfigSectionComponent,
    MatButtonModule,
    MatIconModule,
    MatProgressSpinnerModule,
    TelemetryCheckResultComponent,
    TelemetryTableFormComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section
      heading="Telemetry table"
      [headingTip]="sectionTip()"
      [subtitle]="sectionSubtitle()"
      [loading]="configRef.loading()"
      loadingLabel="Loading the telemetry table…"
      [error]="configRef.error()"
      errorLead="Couldn't load the telemetry table"
      [unavailableReason]="noAgentReason()"
      (retry)="refresh()"
    >
      @if (isAtifFiles()) {
        <aqua-config-kv-list [rows]="atifRows()" />
      } @else {
        @if (store.editing()) {
          <aqua-telemetry-table-form
            [form]="form"
            [project]="project()"
            [showPayloadBucket]="showPayloadBucket()"
            [readonly]="store.saving() || store.checkingByReader()"
            (submitted)="runManualCheck()"
          />
        } @else {
          <aqua-config-kv-list [rows]="tableRows()" />
        }

        @if (store.activeResult(); as result) {
          <aqua-telemetry-check-result
            [result]="result"
            [agentName]="agentName()"
            [fullTableTarget]="fullTableTarget()"
            [saveable]="store.saveable()"
            [checking]="store.checking()"
            [recheckDelay]="store.recheckDelay()"
            [recordedGrants]="store.recordedGrants()"
            [recordError]="store.recordError()"
          />
        }

        <div class="actions">
          @if (store.editing()) {
            @if (store.checkError(); as cErr) {
              <aqua-alert-line [message]="cErr" />
            }
            @if (store.saveError(); as sErr) {
              <aqua-alert-line [message]="sErr" />
            }
            @if (saveHint(); as hint) {
              <span class="meta">{{ hint }}</span>
            }
            <button
              type="button"
              matButton="text"
              [aria-disabled]="store.saving()"
              (click)="cancelEdit()"
            >
              Cancel
            </button>
            <button
              type="submit"
              [attr.form]="formId"
              matButton="outlined"
              [aria-disabled]="store.checking() || store.saving()"
            >
              @if (store.checking()) {
                <mat-spinner
                matButtonIcon
                class="aqua-button-spinner"
                diameter="16"
                strokeWidth="2"
                aria-hidden="true"
              />
              }
              @if (store.checking()) {
                <span>Checking…</span>
              } @else {
                <span>{{
                  store.activeResult() ? "Check again" : "Check table"
                }}</span>
              }
            </button>
            <button
              type="button"
              matButton="filled"
              [disabled]="!store.saveable()"
              [aria-disabled]="store.checking() || store.saving()"
              (click)="save()"
            >
              @if (store.saving()) {
                <mat-spinner
                matButtonIcon
                class="aqua-button-spinner"
                diameter="16"
                strokeWidth="2"
                aria-hidden="true"
              />
              }
              @if (store.saving()) {
                <span>Saving…</span>
              } @else {
                <span>Save table</span>
              }
            </button>
          } @else {
            @if (store.checkError(); as cErr) {
              <aqua-alert-line [message]="cErr" />
            }
            <span class="saved-badge" role="status" aria-live="polite">
              @if (store.savedNotice()) {
                <mat-icon
                  svgIcon="check_circle"
                  class="saved-icon"
                  aria-hidden="true"
                />
                <span>Saved</span>
              }
            </span>
            <button
              type="button"
              matButton="outlined"
              [aria-disabled]="store.checking()"
              (click)="runManualCheck()"
            >
              @if (store.checking()) {
                <mat-spinner
                matButtonIcon
                class="aqua-button-spinner"
                diameter="16"
                strokeWidth="2"
                aria-hidden="true"
              />
              }
              @if (store.checking()) {
                <span>Checking…</span>
              } @else {
                <span>{{
                  store.activeResult() ? "Check again" : "Check table"
                }}</span>
              }
            </button>
            <button
              #changeTableBtn
              type="button"
              matButton="outlined"
              (click)="startEdit()"
            >
              Change table
            </button>
          }
        </div>
      }
    </aqua-config-section>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
    }

    /* On a phone the note of the button row has a line of its own over the
       buttons, so the row of each editor breaks at the same place. */
    @media (max-width: 599px) {
      .actions > .meta {
        flex: 1 1 100%;
        text-align: end;
      }
    }

    .meta {
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .saved-badge {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--app-status-positive-text);
    }

    .saved-icon {
      width: var(--app-icon-s-size);
      height: var(--app-icon-s-size);
      color: var(--app-positive);
    }

    /* A failed save or check has a line of its own over the buttons, so a
       long cause wraps and the buttons stay together. */
    .actions > aqua-alert-line {
      flex: 1 1 100%;
    }
  `,
})
export class ConfigTelemetryCardComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  protected readonly formId = TELEMETRY_FORM_ID;
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);
  private readonly destroyRef = inject(DestroyRef);
  readonly store = inject(TelemetryCheckStore);

  private readonly changeTableBtn = viewChild("changeTableBtn", {
    read: ElementRef,
  });
  private readonly tableForm = viewChild(TelemetryTableFormComponent);
  private readonly pendingFocus = signal<"changeTable" | "firstField" | null>(
    null,
  );

  readonly form = new FormGroup<TelemetryFormControls>({
    dataset: new FormControl("", {
      nonNullable: true,
      validators: [Validators.required],
    }),
    table: new FormControl("", {
      nonNullable: true,
      validators: [Validators.required],
    }),
    payloadBucket: new FormControl("", { nonNullable: true }),
  });

  private readonly formValues = signal({
    dataset: "",
    table: "",
    payloadBucket: "",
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
  readonly agentKey = computed(() => readString(this.configMap(), "agent_key"));
  readonly noAgentAttached = computed(
    () => Boolean(this.configRef.data()) && !this.agentKey(),
  );
  readonly noAgentReason = computed(() =>
    this.noAgentAttached()
      ? "No agent is attached. Attach one with agents-cli aqua attach to set its table."
      : null,
  );
  readonly agentName = computed(() =>
    readString(this.configMap(), "observed_agent_name"),
  );
  readonly project = computed(
    () =>
      readString(this.configMap(), "observed_project_id") ||
      readString(this.configMap(), "project_id"),
  );
  readonly storedDataset = computed(() =>
    readString(this.configMap(), "telemetry_dataset"),
  );
  readonly storedTable = computed(() =>
    readString(this.configMap(), "telemetry_table"),
  );
  readonly storedLocation = computed(() =>
    readString(this.configMap(), "telemetry_location"),
  );
  readonly storedSource = computed(() =>
    readString(this.configMap(), "telemetry_ingestion_source"),
  );
  readonly isAtifFiles = computed(
    () => this.storedSource() === ATIF_FILES_SOURCE,
  );

  readonly sectionTip = computed<DatatipModel>(() => {
    const name = this.agentName();
    // Without an attached agent the sentence has no name to put in it.
    const whose = name
      ? `${name}'s trajectories`
      : "the trajectories of the agent";
    const summary = this.isAtifFiles()
      ? `AQuA reads ${whose} from ATIF files under this prefix.`
      : `AQuA reads ${whose} from this BigQuery table. An investigation selector can pick which of them investigations evaluate.`;
    // The check is explained where the card has one: a files source and a
    // card without an agent have no table to check.
    const hasCheck = !this.isAtifFiles() && !this.noAgentAttached();
    return {
      title: "Telemetry table",
      summary,
      ...(hasCheck
        ? {
            sections: [
              {
                layout: "definitions" as const,
                rows: [{ label: "Checking access", value: TELEMETRY_HELP }],
              },
            ],
          }
        : {}),
    };
  });

  /** Keep only the actionable CLI command visible for ATIF file sources. */
  readonly sectionSubtitle = computed<string | null>(() => {
    if (
      this.configRef.loading() ||
      this.configRef.error() ||
      this.noAgentAttached() ||
      !this.isAtifFiles()
    ) {
      return null;
    }
    return "Change it with agents-cli aqua attach --atif-uri.";
  });

  readonly atifRows = computed<readonly ConfigKvRow[]>(() => [
    {
      key: "prefix",
      label: "ATIF prefix",
      value: readString(this.configMap(), "atif_uri") || "—",
      mono: true,
      wide: true,
    },
    {
      key: "glob",
      label: "ATIF root files",
      value: readString(this.configMap(), "atif_glob") || "Default rule",
      mono: true,
      wide: true,
    },
    {
      key: "source",
      label: "Telemetry format",
      value: describeTelemetrySource(this.storedSource()) || "—",
    },
  ]);

  readonly tableRows = computed<readonly ConfigKvRow[]>(() => [
    {
      key: "project",
      label: "Project",
      value: this.project() || "—",
      mono: true,
      wide: true,
    },
    {
      key: "dataset",
      label: "Dataset",
      value: this.storedDataset() || "—",
      mono: true,
      wide: true,
    },
    {
      key: "table",
      label: "Table",
      value: this.storedTable() || "—",
      mono: true,
      wide: true,
    },
    {
      key: "location",
      label: "Location",
      value: this.storedLocation() || "—",
      mono: true,
    },
    {
      key: "source",
      label: "Telemetry format",
      value: describeTelemetrySource(this.storedSource()) || "—",
    },
  ]);

  readonly draftTable = computed<TelemetryTable>(() => {
    const vals = this.formValues();
    if (!this.store.editing()) {
      return {
        agentKey: this.agentKey(),
        dataset: this.storedDataset().trim(),
        table: this.storedTable().trim(),
        payloadBucket: "",
      };
    }
    return {
      agentKey: this.agentKey(),
      dataset: vals.dataset.trim(),
      table: vals.table.trim(),
      payloadBucket: vals.payloadBucket.trim(),
    };
  });

  readonly effectiveSource = computed(() => {
    const filled = this.store
      .checked()
      ?.result.filled.find(
        (s) => s.field === "telemetry_ingestion_source",
      )?.value;
    return filled ?? this.storedSource();
  });

  readonly showPayloadBucket = computed(
    () =>
      PAYLOAD_SOURCES.has(this.effectiveSource()) ||
      this.formValues().payloadBucket.trim().length > 0,
  );

  readonly saveHint = computed(() => {
    const res = this.store.activeResult();
    if (!res) return "Check the table to save.";
    if (!res.refusal && res.changes.length === 0) {
      return "This table is already saved.";
    }
    return "";
  });

  readonly fullTableTarget = computed(() => {
    const d = this.draftTable();
    return `${this.project()}.${d.dataset}.${d.table}`;
  });

  readonly hasUnsavedEdits = computed(() => {
    if (!this.store.editing()) return false;
    const d = this.draftTable();
    return (
      d.dataset !== this.storedDataset().trim() ||
      d.table !== this.storedTable().trim() ||
      d.payloadBucket.length > 0
    );
  });

  constructor() {
    const sub = this.form.valueChanges.subscribe(() => {
      this.formValues.set(this.form.getRawValue());
    });

    effect(() => {
      this.store.syncDraft(this.draftTable());
    });

    effect(() => {
      const target = this.pendingFocus();
      if (!target) return;
      if (target === "firstField" && this.store.editing()) {
        const formComp = this.tableForm();
        if (formComp) {
          this.pendingFocus.set(null);
          formComp.focusFirstField();
        }
      } else if (target === "changeTable" && !this.store.editing()) {
        const btn = this.changeTableBtn()?.nativeElement as
          | HTMLElement
          | undefined;
        if (btn) {
          this.pendingFocus.set(null);
          btn.focus();
        }
      }
    });

    watchAgentChange(this.agentContext.agentKey, () => this.store.dropEdits());

    this.dirtyRegistry.registerDirty(
      "telemetry",
      () => this.hasUnsavedEdits(),
      {
        label: "Telemetry table",
        focus: () => this.tableForm()?.focusFirstField(),
      },
    );
    this.dirtyRegistry.registerFetching("telemetry", () =>
      this.configRef.isFetching(),
    );

    this.destroyRef.onDestroy(() => {
      sub.unsubscribe();
    });
  }

  refresh(): void {
    void this.configRef.refresh();
  }

  startEdit(): void {
    this.form.setValue({
      dataset: this.storedDataset(),
      table: this.storedTable(),
      payloadBucket: "",
    });
    this.form.markAsUntouched();
    this.formValues.set(this.form.getRawValue());
    this.store.startEdit();
    this.pendingFocus.set("firstField");
  }

  cancelEdit(): void {
    if (this.store.saving()) return;
    this.store.cancelEdit();
    this.pendingFocus.set("changeTable");
  }

  runManualCheck(): void {
    if (this.store.editing()) {
      this.form.markAllAsTouched();
      if (this.form.invalid) return;
    }
    this.store.runManualCheck(this.draftTable());
  }

  async save(): Promise<void> {
    if (this.store.checking() || this.store.saving()) return;
    const saved = await this.store.save();
    if (saved) {
      this.pendingFocus.set("changeTable");
    }
  }
}
