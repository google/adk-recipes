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

import { TextFieldModule } from "@angular/cdk/text-field";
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
import { FormControl, ReactiveFormsModule } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatFormFieldModule } from "@angular/material/form-field";
import { MatIconModule } from "@angular/material/icon";
import { MatInputModule } from "@angular/material/input";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { AlertLineComponent } from "../../design/alert-line.component";
import { CodeComponent } from "../../design/code.component";
import { ConfirmDialogService } from "../../design/confirm-dialog.component";
import type { DatatipModel } from "../../design/datatip.directive";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
  type SelectorCheck,
} from "../../lib/aqua-types";
import { readString } from "../../lib/config-fields";
import { formatActionFailure } from "../../lib/failure";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import {
  describeSampling,
  nameSelectorTable,
  watchAgentChange,
} from "./config-helpers";
import { ConfigNoticeComponent } from "./config-notice.component";
import { ConfigSectionComponent } from "./config-section.component";

const SELECTOR_MODE = "session_review";
const ATIF_FILES_SOURCE = "atif_files";

const SELECTOR_HELP =
  "The test first finds out whether AQuA's service account can read the " +
  "telemetry table. Then it dry-runs the selector in BigQuery, which " +
  "validates it without reading rows. Every investigation runs the same " +
  "test before its queries. Nothing changes until you save.";

interface CheckedSelector {
  readonly sql: string;
  readonly result: SelectorCheck;
}

@Component({
  selector: "aqua-config-selector-card",
  imports: [
    AlertLineComponent,
    CodeComponent,
    ConfigNoticeComponent,
    ConfigSectionComponent,
    MatButtonModule,
    MatFormFieldModule,
    MatIconModule,
    MatInputModule,
    MatProgressSpinnerModule,
    ReactiveFormsModule,
    TextFieldModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section
      heading="Investigation selector"
      [headingTip]="selectorTip()"
      [subtitle]="sectionSubtitle()"
      [loading]="configRef.loading()"
      loadingLabel="Loading the investigation selector…"
      [error]="configRef.error()"
      errorLead="Couldn't load the investigation selector"
      [unavailableReason]="noAgentReason()"
      (retry)="refresh()"
    >
      @if (isAtifFiles()) {
        <p class="meta">
          AQuA reads this agent's trajectories from ATIF files, so there is no
          table to select from and no selector. Investigations evaluate
          {{ sampling() }} of the trajectories in their window.
        </p>
      } @else if (analysisMode() !== selectorMode) {
        <p class="meta">
          A selector works only in the analysis mode
          <span class="aqua-mono">{{ selectorMode }}</span>, in which AQuA
          reads each trajectory itself.
          @if (analysisMode()) {
            For this agent AQuA uses the analysis mode
            <span class="aqua-mono">{{ analysisMode() }}</span>.
          } @else {
            No analysis mode is set for this agent.
          }
          To change the mode, run
          <span class="aqua-mono">agents-cli aqua attach</span>.
        </p>
      } @else {
        @if (editing()) {
          <form
            id="aqua-selector-edit-form"
            class="editor-form"
            (submit)="onCheckSubmit($event)"
          >
            <div class="editor-toolbar">
              <span class="field-label">Selector SQL</span>
              @if (starterSql()) {
                <button
                  type="button"
                  matButton="text"
                  [aria-disabled]="checking() || saving()"
                  (click)="insertStarter()"
                >
                  Use the starter selector
                </button>
              }
            </div>

            <mat-form-field
              appearance="outline"
              subscriptSizing="dynamic"
              class="full-width"
            >
              <textarea
                #sqlTextarea
                matInput
                cdkTextareaAutosize
                cdkAutosizeMinRows="5"
                cdkAutosizeMaxRows="18"
                aria-label="Investigation selector SQL"
                class="aqua-mono"
                spellcheck="false"
                autocomplete="off"
                [readonly]="checking() || saving()"
                [formControl]="sqlControl"
              ></textarea>
            </mat-form-field>

            @if (!storedSql() && starterSql()) {
              <p class="meta field-help">
                This starter selects the same trajectories that AQuA samples
                from without a selector. Add conditions to narrow it.
              </p>
            }

            <p class="meta field-help">
              Write one <span class="aqua-mono">SELECT</span> that returns
              <span class="aqua-mono">target_id</span>. Use
              <span class="aqua-mono">&#64;window_start</span>,
              <span class="aqua-mono">&#64;window_end</span> and
              <span class="aqua-mono">&#64;agent_name</span>. Read no table
              other than <span class="aqua-mono">{{ selectorTable() }}</span>.
            </p>

            @if (activeCheckResult(); as result) {
              <aqua-config-notice
                [tone]="result.refusal ? 'error' : 'success'"
                [heading]="verdictHeading(result)"
              >
                @if (result.refusal) {
                  {{ result.refusal }}
                } @else if (result.changes.length > 0) {
                  Save to use this selector.
                } @else {
                  AQuA already uses this selector.
                }
              </aqua-config-notice>
            }

            <div class="actions">
              @if (checkError(); as cErr) {
                <aqua-alert-line [message]="cErr" />
              }
              @if (saveError(); as sErr) {
                <aqua-alert-line [message]="sErr" />
              }
              @if (saveHint(); as hint) {
                <span class="meta">{{ hint }}</span>
              }
              <button
                type="button"
                matButton="text"
                [aria-disabled]="saving()"
                (click)="cancelEdit()"
              >
                Cancel
              </button>
              <button
                type="submit"
                matButton="outlined"
                [disabled]="!(draft() ?? '').trim()"
                [aria-disabled]="checking() || saving()"
              >
                @if (checking()) {
                  <mat-spinner
                matButtonIcon
                class="aqua-button-spinner"
                diameter="16"
                strokeWidth="2"
                aria-hidden="true"
              />
                }
                @if (checking()) {
                  <span>Checking…</span>
                } @else {
                  <span>{{
                    activeCheckResult() ? "Check again" : "Check selector"
                  }}</span>
                }
              </button>
              <button
                type="button"
                matButton="filled"
                [disabled]="!saveable()"
                [aria-disabled]="checking() || saving()"
                (click)="save()"
              >
                @if (saving()) {
                  <mat-spinner
                matButtonIcon
                class="aqua-button-spinner"
                diameter="16"
                strokeWidth="2"
                aria-hidden="true"
              />
                }
                @if (saving()) {
                  <span>Saving…</span>
                } @else {
                  <span>Save selector</span>
                }
              </button>
            </div>
          </form>
        } @else {
          @if (storedSql()) {
            <aqua-code [code]="storedSql()" language="sql" size="condensed" />
          }

          <div class="actions">
            @if (!storedSql()) {
              <!-- Without a selector the sheet says what investigations
                   evaluate, so it is not an empty sheet with one button. -->
              <p class="empty-sentence">{{ noSelectorSentence() }}</p>
            }
            <span class="saved-badge" role="status" aria-live="polite">
              @if (savedNotice()) {
                <mat-icon
                  svgIcon="check_circle"
                  class="saved-icon"
                  aria-hidden="true"
                />
                <span>Saved</span>
              }
            </span>
            @if (storedSql()) {
              <button
                type="button"
                matButton="outlined"
                (click)="confirmRemoval()"
              >
                Remove selector
              </button>
            }
            <button
              #editBtn
              type="button"
              matButton="outlined"
              (click)="startEditing()"
            >
              {{ storedSql() ? "Change selector" : "Add selector" }}
            </button>
          </div>
        }
      }
    </aqua-config-section>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .meta {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
      overflow-wrap: anywhere;
    }

    .editor-form {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    .editor-toolbar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-s);
    }

    /* A field label above its box and the help text under it start where
       the text of the field and a hint start. */
    .field-help {
      padding-inline: var(--app-space-xl);
    }

    .field-label {
      padding-inline-start: var(--app-space-xl);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    .full-width {
      width: 100%;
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

    /* The one sentence of a sheet without content: body-medium, muted, at
       the start; the button stays at the end. */
    .empty-sentence {
      flex: 1 1 16rem;
      margin: 0;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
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
export class ConfigSelectorCardComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly confirmDialog = inject(ConfirmDialogService);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);
  private readonly destroyRef = inject(DestroyRef);

  private readonly editBtn = viewChild("editBtn", { read: ElementRef });
  private readonly sqlTextarea =
    viewChild<ElementRef<HTMLTextAreaElement>>("sqlTextarea");
  private readonly pendingFocus = signal<"editBtn" | "sqlTextarea" | null>(
    null,
  );
  private readonly initialEditSql = signal("");

  readonly selectorMode = SELECTOR_MODE;
  /** The reason of the Telemetry table card, for the same state. */
  readonly noAgentReason = computed(() =>
    this.configRef.data() && !this.agentKey()
      ? "No agent is attached. Attach one with agents-cli aqua attach to set its selector."
      : null,
  );

  readonly sqlControl = new FormControl("", { nonNullable: true });
  readonly draft = signal<string | null>(null);
  readonly checked = signal<CheckedSelector | null>(null);
  readonly checking = signal(false);
  readonly checkError = signal<string | null>(null);
  readonly saving = signal(false);
  readonly saveError = signal<string | null>(null);
  readonly savedNotice = signal(false);

  private savedTimer: ReturnType<typeof setTimeout> | null = null;
  private checkToken = 0;
  /** The number of the newest save. A change of the agent raises it too,
   *  so a save writes to the card only while its number is the newest. */
  private saveToken = 0;
  private destroyed = false;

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
  readonly agentName = computed(() =>
    readString(this.configMap(), "observed_agent_name"),
  );
  readonly analysisMode = computed(() =>
    readString(this.configMap(), "quality_analysis_mode"),
  );
  readonly isAtifFiles = computed(
    () =>
      readString(this.configMap(), "telemetry_ingestion_source") ===
      ATIF_FILES_SOURCE,
  );
  readonly canConfigure = computed(
    () =>
      Boolean(this.agentKey()) &&
      !this.isAtifFiles() &&
      this.analysisMode() === SELECTOR_MODE,
  );
  readonly storedSql = computed(() =>
    readString(this.configMap(), "investigation_selector_sql"),
  );
  readonly starterSql = computed(
    () => this.configRef.data()?.starter_selector ?? "",
  );
  readonly selectorTable = computed(() => nameSelectorTable(this.configMap()));

  /** The card of the heading. The check is explained where the card has
   *  one: trajectories read from files take no selector, and a card without
   *  an agent has none to write. */
  readonly selectorTip = computed<DatatipModel>(() => {
    if (this.isAtifFiles()) {
      return {
        title: "Investigation selector",
        summary: `AQuA reads this agent's trajectories from ATIF files, which take no selector: investigations evaluate ${this.sampling()} of the trajectories in their window.`,
      };
    }
    const summary =
      "Investigations evaluate only the trajectories this selector picks from the telemetry table.";
    if (this.noAgentReason()) {
      return { title: "Investigation selector", summary };
    }
    return {
      title: "Investigation selector",
      summary,
      sections: [
        {
          layout: "definitions",
          rows: [{ label: "Checking and dry run", value: SELECTOR_HELP }],
        },
      ],
    };
  });

  /** While writing the first selector, keep the default sampling sentence above the form. */
  readonly sectionSubtitle = computed<string | null>(() => {
    if (!this.canConfigure() || this.storedSql()) return null;
    return this.editing() ? this.noSelectorSentence() : null;
  });

  readonly noSelectorSentence = computed(
    () =>
      `Investigations evaluate ${this.sampling()} of ${this.agentName()}'s trajectories from the telemetry table.`,
  );

  /** How investigations pick trajectories without a selector, in the
   *  words of the summary: "a weighted sample"; "a sample" when the
   *  configuration does not say. */
  readonly sampling = computed(() => describeSampling(this.configMap()));

  readonly editing = computed(() => this.draft() !== null);
  readonly activeCheckResult = computed<SelectorCheck | null>(() => {
    const c = this.checked();
    const d = this.draft();
    return c && d !== null && c.sql === d ? c.result : null;
  });
  readonly saveable = computed(() => {
    const res = this.activeCheckResult();
    return Boolean(res && !res.refusal && res.changes.length > 0);
  });
  readonly saveHint = computed(() => {
    const res = this.activeCheckResult();
    if (!res) return "Check the selector to save.";
    if (!res.refusal && res.changes.length === 0) {
      return "This selector is already saved.";
    }
    return "";
  });

  readonly hasUnsavedEdits = computed(() => {
    const d = this.draft();
    if (d === null) return false;
    return d.trim() !== this.initialEditSql().trim();
  });

  constructor() {
    const sub = this.sqlControl.valueChanges.subscribe((value) => {
      this.draft.set(value);
      this.checkError.set(null);
      this.saveError.set(null);
    });

    effect(() => {
      const target = this.pendingFocus();
      if (!target) return;
      if (target === "sqlTextarea" && this.editing()) {
        const el = this.sqlTextarea()?.nativeElement;
        if (el) {
          this.pendingFocus.set(null);
          el.focus();
        }
      } else if (target === "editBtn" && !this.editing()) {
        const btn = this.editBtn()?.nativeElement as HTMLElement | undefined;
        if (btn) {
          this.pendingFocus.set(null);
          btn.focus();
        }
      }
    });

    watchAgentChange(this.agentContext.agentKey, () => {
      this.checkToken++;
      this.draft.set(null);
      this.checked.set(null);
      this.checkError.set(null);
      this.saveError.set(null);
      this.savedNotice.set(false);
      this.checking.set(false);
      // A save that is in flight belongs to the agent before: its end
      // does not touch this card, so the card is not saving.
      this.saveToken++;
      this.saving.set(false);
    });

    this.dirtyRegistry.registerDirty("selector", () => this.hasUnsavedEdits(), {
      label: "Investigation selector",
      focus: () => {
        const el = this.sqlTextarea()?.nativeElement;
        el?.scrollIntoView?.({ block: "center" });
        el?.focus();
      },
    });
    this.dirtyRegistry.registerFetching("selector", () =>
      this.configRef.isFetching(),
    );

    this.destroyRef.onDestroy(() => {
      this.destroyed = true;
      sub.unsubscribe();
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
    });
  }

  verdictHeading(result: SelectorCheck): string {
    return result.refusal
      ? "AQuA cannot use this selector"
      : "AQuA can use this selector";
  }

  refresh(): void {
    void this.configRef.refresh();
  }

  startEditing(): void {
    this.saveError.set(null);
    this.checkError.set(null);
    this.checked.set(null);
    this.savedNotice.set(false);
    const initial = this.storedSql() || this.starterSql();
    this.initialEditSql.set(initial);
    this.sqlControl.setValue(initial, { emitEvent: false });
    this.draft.set(initial);
    this.pendingFocus.set("sqlTextarea");
  }

  insertStarter(): void {
    const starter = this.starterSql();
    if (!starter || this.checking() || this.saving()) return;
    this.sqlControl.setValue(starter, { emitEvent: false });
    this.draft.set(starter);
    this.checkError.set(null);
    this.saveError.set(null);
  }

  cancelEdit(): void {
    if (this.saving()) return;
    this.checkToken++;
    this.draft.set(null);
    this.checked.set(null);
    this.checkError.set(null);
    this.saveError.set(null);
    this.checking.set(false);
    this.pendingFocus.set("editBtn");
  }

  onCheckSubmit(event: Event): void {
    event.preventDefault();
    void this.checkSelector();
  }

  async checkSelector(): Promise<void> {
    const sql = this.draft();
    const key = this.agentKey();
    if (
      !key ||
      sql === null ||
      !sql.trim() ||
      this.checking() ||
      this.saving()
    ) {
      return;
    }
    const token = ++this.checkToken;
    this.checking.set(true);
    this.checkError.set(null);
    try {
      const result = await this.api.checkSelector(key, sql);
      if (this.destroyed || token !== this.checkToken) return;
      this.checked.set({ sql, result });
    } catch (err) {
      if (this.destroyed || token !== this.checkToken) return;
      this.checkError.set(
        formatActionFailure("Couldn't check the selector", err),
      );
    } finally {
      if (!this.destroyed && token === this.checkToken) {
        this.checking.set(false);
      }
    }
  }

  async save(): Promise<void> {
    const sql = this.draft();
    const key = this.agentKey();
    if (
      !key ||
      sql === null ||
      !this.saveable() ||
      this.checking() ||
      this.saving()
    ) {
      return;
    }
    const selectedKey = this.agentContext.agentKey();
    const token = ++this.saveToken;
    const isCurrent = (): boolean =>
      token === this.saveToken && this.agentContext.agentKey() === selectedKey;
    this.saving.set(true);
    this.saveError.set(null);
    try {
      await this.persistSelector(key, sql, token);
      if (!this.destroyed && isCurrent()) {
        this.pendingFocus.set("editBtn");
      }
    } catch (err) {
      if (!this.destroyed && isCurrent()) {
        this.saveError.set(
          formatActionFailure("Couldn't save the selector", err),
        );
      }
    } finally {
      // The counter alone owns the flag: every reset and every newer
      // request raises it, so this request clears only its own flag.
      if (!this.destroyed && token === this.saveToken) {
        this.saving.set(false);
      }
    }
  }

  async confirmRemoval(): Promise<void> {
    const key = this.agentKey();
    if (!key || this.saving()) return;
    const confirmed = await this.confirmDialog.confirm({
      heading: "Remove this selector?",
      message: `Investigations will evaluate ${this.sampling()} of trajectories again.`,
      confirmLabel: "Remove selector",
      busyLabel: "Removing…",
      cancelLabel: "Keep selector",
      destructive: true,
      failureLeadIn: "Couldn't remove the selector",
      onConfirm: () => this.persistSelector(key, "", ++this.saveToken),
    });
    if (confirmed && !this.destroyed) {
      this.notifications.notify("Selector removed");
      this.pendingFocus.set("editBtn");
    }
  }

  private async persistSelector(
    agentKey: string,
    sql: string,
    token: number,
  ): Promise<void> {
    const selectedKey = this.agentContext.agentKey();
    const reply = await this.api.saveSelector(agentKey, sql);
    if (this.destroyed) return;
    const cacheKey = [...buildAgentScope(selectedKey), "effective-config"];
    const existing = this.cache.getData<EffectiveConfigResponse>(cacheKey);
    if (existing?.config) {
      this.cache.setData<EffectiveConfigResponse>(cacheKey, {
        ...existing,
        config: { ...existing.config, investigation_selector_sql: sql },
      });
    }
    // The agent changed since, or a later save started: the save is done,
    // and its result is not for this card.
    if (
      token !== this.saveToken ||
      this.agentContext.agentKey() !== selectedKey
    ) {
      return;
    }
    this.draft.set(null);
    this.checked.set(null);
    if (reply.written && sql.trim().length > 0) {
      this.savedNotice.set(true);
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
      this.savedTimer = setTimeout(() => {
        if (!this.destroyed) {
          this.savedNotice.set(false);
        }
      }, 3500);
    }
  }
}
