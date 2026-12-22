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
  type ElementRef,
  effect,
  inject,
  signal,
  viewChild,
} from "@angular/core";
import {
  FormControl,
  FormGroup,
  ReactiveFormsModule,
  Validators,
} from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatFormFieldModule } from "@angular/material/form-field";
import { MatIconModule } from "@angular/material/icon";
import { MatInputModule } from "@angular/material/input";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MatSlideToggleModule } from "@angular/material/slide-toggle";
import { RouterLink } from "@angular/router";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { AlertLineComponent } from "../../design/alert-line.component";
import type { DatatipModel } from "../../design/datatip.directive";
import { ErrorStateComponent } from "../../design/error-state.component";
import {
  buildAgentScope,
  type InvestigationListItem,
  type ScheduleResponse,
} from "../../lib/aqua-types";
import {
  CRON_START_LIMIT_SENTENCE,
  exceedsCronStartLimit,
  formatCronWords,
  validateCronExpression,
} from "../../lib/cron";
import { formatActionFailure } from "../../lib/failure";
import { formatWindow } from "../../lib/formatters";
import { listOngoingInvestigations } from "../../lib/investigation-state";
import {
  describeProgress,
  extractCurrentProgress,
  formatInstant,
} from "../../lib/investigation-summary";
import { formatSentenceCase } from "../../lib/utils";
import { InvestigationNameComponent } from "../../shared/investigation-name.component";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import {
  fiveFieldCronValidator,
  isTransportFailureReason,
  resolveSectionError,
  watchAgentChange,
} from "./config-helpers";
import { ConfigNoticeComponent } from "./config-notice.component";
import { ConfigSectionComponent } from "./config-section.component";

const SCHEDULE_HELP =
  "AQuA looks at the schedule every 15 minutes and starts one investigation " +
  "when a time of the schedule passed since it last looked. An " +
  "investigation can start up to 15 minutes after the time of the schedule. " +
  "A schedule with times less than 15 minutes apart still starts at most " +
  "one investigation every 15 minutes. A change takes effect within 15 " +
  "minutes.";

@Component({
  selector: "aqua-config-schedule-card",
  imports: [
    AlertLineComponent,
    ConfigNoticeComponent,
    ConfigSectionComponent,
    ErrorStateComponent,
    InvestigationNameComponent,
    MatButtonModule,
    MatFormFieldModule,
    MatIconModule,
    MatInputModule,
    MatProgressSpinnerModule,
    MatSlideToggleModule,
    ReactiveFormsModule,
    RouterLink,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section
      heading="Investigation schedule"
      [headingTip]="scheduleTip()"
      [loading]="scheduleRef.loading()"
      loadingLabel="Loading the schedule…"
      [error]="sectionError()"
      errorLead="Couldn't load the schedule"
      [unavailableReason]="unavailableReason()"
      (retry)="refresh()"
    >
      @if (scheduleData()?.updated_at && !unavailableReason()) {
        <p aquaConfigMeta class="meta">
          Saved {{ formatInstant(scheduleData()?.updated_at) }}
        </p>
      }

      @if (scheduleData(); as data) {
        @if (investigationsRef.error(); as invErr) {
          <aqua-error-state
            leadIn="Couldn't load the running or waiting investigations"
            [error]="invErr"
            (retry)="investigationsRef.refresh()"
          />
        }

        @if (ongoing().length > 0) {
          <aqua-config-notice
            tone="success"
            [heading]="
              ongoing().length === 1
                ? '1 investigation is running or waiting'
                : ongoing().length +
                  ' investigations are running or waiting'
            "
          >
            <ul class="ongoing-list">
              @for (inv of ongoing(); track inv.investigation_id) {
                <li class="ongoing-row">
                  <!-- The short ID, as every page names an investigation;
                       the line after it says where it stands. -->
                  <a
                    class="aqua-link inv-link"
                    [routerLink]="['/investigations', inv.investigation_id]"
                    [queryParams]="agentQueryParams()"
                    ><aqua-investigation-name
                      [investigationId]="inv.investigation_id"
                  /></a>
                  <span class="meta">{{ formatOngoingStatus(inv) }}</span>
                </li>
              }
            </ul>
          </aqua-config-notice>
        }

        @if (data.observed_engine_id) {
          <p class="meta">
            @if (data.update_trigger_enabled) {
              After-deployment investigations are on: each deployment of the
              agent (Agent Engine
              <span class="aqua-mono">{{ data.observed_engine_id }}</span>)
              starts one.
            } @else {
              After-deployment investigations are off for this agent (Agent
              Engine
              <span class="aqua-mono">{{ data.observed_engine_id }}</span>). To
              turn them on, run
              <span class="aqua-mono">agents-cli aqua attach</span>.
            }
          </p>
        }

        <form class="schedule-form" [formGroup]="form" (ngSubmit)="save()">
          <div class="cron-row">
            <mat-form-field
              appearance="outline"
              subscriptSizing="dynamic"
              class="cron-field"
            >
              <mat-label>Cron schedule (UTC)</mat-label>
              <input
                #cronInput
                matInput
                aria-label="Cron schedule (UTC)"
                class="aqua-mono"
                placeholder="0 12 * * *"
                spellcheck="false"
                autocomplete="off"
                [readonly]="saving()"
                formControlName="cron"
              />
              @if (cronError(); as errMsg) {
                <mat-error>{{ errMsg }}</mat-error>
              } @else if (cronHint(); as hint) {
                <mat-hint>{{ hint }}</mat-hint>
              }
            </mat-form-field>

            <mat-slide-toggle
              class="schedule-toggle"
              formControlName="enabled"
            >
              <span class="toggle-label">Investigate on this schedule</span>
            </mat-slide-toggle>
          </div>

          @if (!enabledValue()) {
            <aqua-config-notice tone="info">
              @if (data.update_trigger_enabled) {
                Scheduled investigations are off. Run investigation still starts
                one, and so does each deployment of the agent.
              } @else {
                Scheduled investigations are off. Run investigation still starts
                one, and so does a deployment of the agent once
                after-deployment investigations are on.
              }
            </aqua-config-notice>
          }

          <div class="actions">
            @if (saveError(); as errMsg) {
              <aqua-alert-line [message]="errMsg" />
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
            @if (dirty()) {
              <button
                type="button"
                matButton="text"
                [aria-disabled]="saving()"
                (click)="discard()"
              >
                Discard changes
              </button>
            }
            <button
              type="submit"
              matButton="filled"
              [disabled]="!dirty() || cronError() !== null"
              [aria-disabled]="saving()"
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
                <span>Save schedule</span>
              }
            </button>
          </div>
        </form>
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
    }

    .ongoing-list {
      margin: var(--app-space-xs) 0 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
    }

    .ongoing-row {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      justify-content: space-between;
      gap: var(--app-space-s);
    }

    /* The link treatment itself comes from the shared link class. */
    .inv-link {
      color: var(--mat-sys-on-surface);
    }

    .schedule-form {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-l);
    }

    /* Top-aligned: the field's box includes the hint under it, so centering
       would put the toggle below the middle of the input. */
    .cron-row {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      gap: var(--app-space-l) var(--app-space-xxl);
    }

    .cron-field {
      width: 280px;
      max-width: 100%;
    }

    /* Half the difference between the input box and the switch, both read
       from the theme, so the two share a center line. */
    .schedule-toggle {
      flex-shrink: 0;
      margin-top: calc(
        (
            var(--mat-form-field-container-height, 56px) -
              var(--mat-slide-toggle-track-height, 32px)
          ) /
          2
      );
    }

    .toggle-label {
      margin-inline-start: var(--app-space-s);
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: flex-end;
      gap: var(--app-space-s);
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
export class ConfigScheduleCardComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);
  private readonly destroyRef = inject(DestroyRef);

  private readonly cronInput =
    viewChild<ElementRef<HTMLInputElement>>("cronInput");

  readonly formatInstant = formatInstant;

  readonly form = new FormGroup({
    cron: new FormControl("", {
      nonNullable: true,
      validators: [Validators.required, fiveFieldCronValidator()],
    }),
    enabled: new FormControl(true, { nonNullable: true }),
  });

  readonly cronDraft = signal<string | null>(null);
  readonly enabledDraft = signal<boolean | null>(null);
  readonly saving = signal(false);
  /** The number of the newest save. A change of the agent raises it too,
   *  so a save writes to the card only while its number is the newest. */
  private saveToken = 0;
  readonly saveError = signal<string | null>(null);
  readonly savedNotice = signal(false);
  private savedTimer: ReturnType<typeof setTimeout> | null = null;
  private destroyed = false;

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  readonly scheduleRef = this.cache.watch<ScheduleResponse>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "schedule"],
    () => this.api.getSchedule(this.agentContext.agentKey()),
  );

  readonly investigationsRef = this.cache.watch<InvestigationListItem[]>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "investigations"],
    () => this.api.getInvestigations(this.agentContext.agentKey()),
  );

  readonly scheduleData = computed(() => this.scheduleRef.data());
  readonly sectionError = computed<unknown>(() => {
    const data = this.scheduleData();
    return resolveSectionError(
      this.scheduleRef.error(),
      data,
      Boolean(data?.agent_key),
    );
  });
  readonly unavailableReason = computed(() => {
    const data = this.scheduleData();
    if (!data || (data.available && data.agent_key)) return null;
    if (isTransportFailureReason(data.reason)) return null;
    return data.reason
      ? `Investigation schedule unavailable: ${data.reason}`
      : "Investigation schedule unavailable.";
  });
  readonly scheduleTip = computed<DatatipModel>(() => {
    const data = this.scheduleData();
    const summary =
      data?.available && data.agent_key
        ? `When AQuA investigates ${data.agent_name}, as a five-field cron in UTC.`
        : "When AQuA runs scheduled investigations, as a five-field cron in UTC.";
    return {
      title: "Investigation schedule",
      summary,
      sections: [
        {
          layout: "definitions",
          rows: [{ label: "When investigations start", value: SCHEDULE_HELP }],
        },
      ],
    };
  });
  readonly ongoing = computed(() =>
    listOngoingInvestigations(this.investigationsRef.data()),
  );

  readonly currentCron = computed(
    () => this.scheduleData()?.investigation_schedule ?? "",
  );
  readonly currentEnabled = computed(
    () => this.scheduleData()?.scheduled_trigger_enabled ?? true,
  );
  readonly cronValue = computed(() => this.cronDraft() ?? this.currentCron());
  readonly enabledValue = computed(
    () => this.enabledDraft() ?? this.currentEnabled(),
  );
  readonly cronChanged = computed(
    () => this.cronValue().trim() !== this.currentCron(),
  );
  readonly enabledChanged = computed(
    () => this.enabledValue() !== this.currentEnabled(),
  );
  readonly dirty = computed(() => this.cronChanged() || this.enabledChanged());
  readonly cronError = computed(() => validateCronExpression(this.cronValue()));
  /** The schedule in words, and the limit of one start per 15 minutes
   *  when the schedule names times closer than that. */
  readonly cronHint = computed(() => {
    const cron = this.cronValue();
    if (!cron.trim()) return null;
    const words = formatCronWords(cron) ?? "custom UTC schedule";
    return exceedsCronStartLimit(cron)
      ? `${words}. ${CRON_START_LIMIT_SENTENCE}`
      : words;
  });

  constructor() {
    const cronSub = this.form.controls.cron.valueChanges.subscribe((value) => {
      this.cronDraft.set(value);
      this.saveError.set(null);
      this.savedNotice.set(false);
      if (this.form.controls.cron.invalid) {
        this.form.controls.cron.markAsTouched();
      }
    });
    const enabledSub = this.form.controls.enabled.valueChanges.subscribe(
      (checked) => {
        // While a save runs the switch keeps its look, as the field and
        // the buttons beside it, and a change of it does not hold.
        if (this.saving()) {
          this.form.controls.enabled.setValue(!checked, { emitEvent: false });
          return;
        }
        this.enabledDraft.set(checked);
        this.saveError.set(null);
        this.savedNotice.set(false);
      },
    );

    effect(() => {
      const serverCron = this.currentCron();
      if (
        this.cronDraft() === null &&
        this.form.controls.cron.value !== serverCron
      ) {
        this.form.controls.cron.setValue(serverCron, { emitEvent: false });
      }
    });

    effect(() => {
      const serverEnabled = this.currentEnabled();
      if (
        this.enabledDraft() === null &&
        this.form.controls.enabled.value !== serverEnabled
      ) {
        this.form.controls.enabled.setValue(serverEnabled, {
          emitEvent: false,
        });
      }
    });

    watchAgentChange(this.agentContext.agentKey, () => {
      this.cronDraft.set(null);
      this.enabledDraft.set(null);
      this.saveError.set(null);
      this.savedNotice.set(false);
      // A save that is in flight belongs to the agent before: its end
      // does not touch this card, so the card is not saving.
      this.saveToken++;
      this.saving.set(false);
      this.form.markAsPristine();
      this.form.markAsUntouched();
    });

    this.dirtyRegistry.registerDirty("schedule", () => this.dirty(), {
      label: "Investigation schedule",
      focus: () => {
        const el = this.cronInput()?.nativeElement;
        el?.scrollIntoView?.({ block: "center" });
        el?.focus();
      },
    });
    this.dirtyRegistry.registerFetching(
      "schedule",
      () =>
        this.scheduleRef.isFetching() || this.investigationsRef.isFetching(),
    );

    this.destroyRef.onDestroy(() => {
      this.destroyed = true;
      cronSub.unsubscribe();
      enabledSub.unsubscribe();
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
    });
  }

  discard(): void {
    if (this.saving()) return;
    this.cronDraft.set(null);
    this.enabledDraft.set(null);
    this.saveError.set(null);
    this.form.setValue(
      { cron: this.currentCron(), enabled: this.currentEnabled() },
      { emitEvent: false },
    );
    this.form.markAsPristine();
    this.form.markAsUntouched();
    queueMicrotask(() => this.cronInput()?.nativeElement.focus());
  }

  refresh(): void {
    void this.scheduleRef.refresh();
    void this.investigationsRef.refresh();
  }

  formatOngoingStatus(investigation: InvestigationListItem): string {
    const status = (investigation.status || "").toLowerCase();
    if (status === "scheduled") {
      // The moment as the tables print it (`Due Dec 10, 10:52 PM`, in UTC),
      // with its zone: the other times of this card are local.
      const due = formatWindow(null, null, { dueAt: investigation.due_at });
      return due.startsWith("Due ")
        ? `Waiting · due ${due.slice("Due ".length)} UTC`
        : "Waiting";
    }
    const progress = extractCurrentProgress(investigation);
    if (progress) {
      const counts = describeProgress(progress);
      return counts ? `Running · ${counts}` : "Running";
    }
    return formatSentenceCase(status || "running");
  }

  async save(): Promise<void> {
    const data = this.scheduleData();
    if (
      !data?.agent_key ||
      !this.dirty() ||
      this.cronError() !== null ||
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
      await this.api.saveSchedule({
        agentKey: data.agent_key,
        investigationSchedule: this.cronChanged()
          ? this.cronValue().trim().replace(/\s+/g, " ")
          : undefined,
        scheduledTriggerEnabled: this.enabledChanged()
          ? this.enabledValue()
          : undefined,
      });
      if (this.destroyed) return;
      const scope = buildAgentScope(selectedKey);
      this.cache.invalidateKey([...scope, "health"]);
      this.cache.invalidateKey([...scope, "schedule"]);
      // The deployment settings print the schedule of the effective
      // configuration, which is otherwise kept for five minutes.
      this.cache.invalidateKey([...scope, "effective-config"]);
      // The agent changed since, or a later save started: the save is
      // done, and its result is not for this card.
      if (!isCurrent()) return;
      await this.scheduleRef.refresh();
      if (this.destroyed || !isCurrent()) return;
      this.cronDraft.set(null);
      this.enabledDraft.set(null);
      this.form.setValue(
        { cron: this.currentCron(), enabled: this.currentEnabled() },
        { emitEvent: false },
      );
      this.form.markAsPristine();
      this.savedNotice.set(true);
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
      this.savedTimer = setTimeout(() => {
        if (!this.destroyed) {
          this.savedNotice.set(false);
        }
      }, 3500);
      // The save button is disabled without a draft, so the focus goes
      // back to the field. After a failure it stays on the button.
      queueMicrotask(() => this.cronInput()?.nativeElement.focus());
    } catch (err) {
      if (!this.destroyed && isCurrent()) {
        this.saveError.set(
          formatActionFailure("Couldn't save the schedule", err),
        );
      }
    } finally {
      // The counter alone owns the flag: every reset and every newer save
      // raises it, so this save clears only its own flag.
      if (!this.destroyed && token === this.saveToken) this.saving.set(false);
    }
  }
}
