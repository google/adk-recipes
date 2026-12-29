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
  type ElementRef,
  effect,
  inject,
  signal,
  viewChild,
} from "@angular/core";
import { FormControl, ReactiveFormsModule } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatExpansionModule } from "@angular/material/expansion";
import { MatFormFieldModule } from "@angular/material/form-field";
import { MatIconModule } from "@angular/material/icon";
import { MatInputModule } from "@angular/material/input";
import { MatProgressSpinnerModule } from "@angular/material/progress-spinner";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { AlertLineComponent } from "../../design/alert-line.component";
import type { DatatipModel } from "../../design/datatip.directive";
import { ErrorStateComponent } from "../../design/error-state.component";
import {
  buildAgentScope,
  type GoalResponse,
  type GoalVersionRow,
  type GoalVersionsResponse,
} from "../../lib/aqua-types";
import { formatActionFailure } from "../../lib/failure";
import { formatAquaNumber } from "../../lib/formatters";
import { formatInstant } from "../../lib/investigation-summary";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import {
  buildGcsConsoleUrl,
  countUtf8Bytes,
  isUnreachable,
  maxUtf8BytesValidator,
  resolveSectionError,
  watchAgentChange,
} from "./config-helpers";
import { ConfigNoticeComponent } from "./config-notice.component";
import { ConfigSectionComponent } from "./config-section.component";

/** UTF-8 byte ceiling enforced by AQuA when persisting `goal.md`. */
export const GOAL_MAX_BYTES = 8 * 1024;

const EXAMPLE_GOAL = [
  "Our agent answers billing questions for small-business customers.",
  "Every amount, date and plan name it states must come from a tool result, and refund requests over $500 go to a human.",
  "Look hardest at messages that ask more than one thing, where the agent answers one and ignores the rest.",
  "Tone, greetings and small talk do not matter.",
].join("\n");

const GOAL_HELP =
  "Each investigation looks hardest at what the goal names. A goal never " +
  "creates a finding on its own: findings are still judged against your " +
  "agent's instructions and tools. Every save is kept as a version you can " +
  "bring back.";

@Component({
  selector: "aqua-config-goal-card",
  imports: [
    AlertLineComponent,
    ConfigNoticeComponent,
    ConfigSectionComponent,
    ErrorStateComponent,
    MatButtonModule,
    MatExpansionModule,
    MatFormFieldModule,
    MatIconModule,
    MatInputModule,
    MatProgressSpinnerModule,
    MatTooltipModule,
    ReactiveFormsModule,
    TextFieldModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section
      heading="Developer goal"
      [headingTip]="goalTip"
      [storageUrl]="gcsUrl()"
      [loading]="goalRef.loading()"
      loadingLabel="Loading the goal…"
      [error]="sectionError()"
      errorLead="Couldn't load the goal"
      [unavailableReason]="unavailableReason()"
      (retry)="refresh()"
    >
      @if (currentGoal() && goalData()?.version) {
        <p aquaConfigMeta class="meta">
          @if (activeVersion()?.last_activated_at) {
            Saved {{ formatInstant(activeVersion()?.last_activated_at) }} ·
          }
          <span class="aqua-mono">version {{ goalData()?.version?.slice(0, 8) }}</span>
        </p>
      }

      @if (!currentGoal() && !dirty()) {
        <aqua-config-notice tone="info">
          No goal saved. Without a goal, AQuA judges each trajectory against
          your agent's instructions and tools only.
        </aqua-config-notice>
      }

      @if (restoredFrom(); as restored) {
        @if (dirty()) {
          <aqua-config-notice tone="info">
            Loaded the version saved
            {{ formatInstant(restored.last_activated_at || restored.created_at) }}.
            Save to make it the goal again.
          </aqua-config-notice>
        }
      }

      <form class="goal-form" (submit)="onSubmit($event)">
        <mat-form-field
          appearance="outline"
          subscriptSizing="dynamic"
          class="goal-field"
        >
          <mat-label>Developer goal</mat-label>
          <textarea
            #goalTextarea
            matInput
            cdkTextareaAutosize
            cdkAutosizeMinRows="4"
            cdkAutosizeMaxRows="18"
            aria-label="Developer goal"
            [readonly]="saving()"
            [placeholder]="exampleGoal"
            [formControl]="goalControl"
          ></textarea>
          <mat-hint class="aqua-tabular" [class.over-limit]="tooLong()">
            {{ formattedBytes() }} / {{ formattedMaxBytes }} bytes
          </mat-hint>
          @if (tooLong()) {
            <mat-error class="aqua-tabular">
              {{ formattedBytes() }} / {{ formattedMaxBytes }} bytes: too long
              to save.
            </mat-error>
          }
        </mat-form-field>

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
              <span>{{ savedWord() }}</span>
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
            [disabled]="!dirty() || tooLong()"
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
              <span>{{ removing() ? "Removing…" : "Saving…" }}</span>
            } @else if (removing()) {
              <span>Remove goal</span>
            } @else {
              <span>Save goal</span>
            }
          </button>
        </div>
      </form>

      @if (versionsRef.error(); as verErr) {
        <aqua-error-state
          leadIn="Couldn't load the previous goal versions"
          [error]="verErr"
          (retry)="versionsRef.refresh()"
        />
      } @else if (earlierVersions().length > 0) {
        <mat-expansion-panel class="versions-panel">
          <mat-expansion-panel-header>
            <mat-panel-title>Previous versions&ngsp;</mat-panel-title>
            <mat-panel-description>
              {{ earlierVersions().length }}
              {{ earlierVersions().length === 1 ? "version" : "versions" }}
            </mat-panel-description>
          </mat-expansion-panel-header>

          <ol class="versions-list">
            @for (v of earlierVersions(); track v.version) {
              <li class="version-row">
                <div class="version-body">
                  <p
                    class="version-text"
                    [class.clamped]="
                      isLongGoal(v.text) && !isExpanded(v.version)
                    "
                  >{{ v.text }}</p>
                  @if (isLongGoal(v.text)) {
                    <button
                      type="button"
                      matButton="text"
                      class="show-toggle"
                      [attr.aria-expanded]="isExpanded(v.version)"
                      (click)="toggleExpanded(v.version)"
                    >
                      {{ isExpanded(v.version) ? "Show less" : "Show all" }}
                    </button>
                  }
                  <p class="meta">
                    Saved
                    {{ formatInstant(v.last_activated_at || v.created_at) }} ·
                    <span class="aqua-mono">version {{ v.version.slice(0, 8) }}</span>
                  </p>
                </div>
                <button
                  type="button"
                  matButton="outlined"
                  class="restore-btn"
                  [attr.aria-label]="'Restore version ' + v.version.slice(0, 8)"
                  [matTooltip]="
                    dirty() ? 'Save or discard your changes first.' : ''
                  "
                  [matTooltipDisabled]="!dirty()"
                  [disabled]="dirty() || saving()"
                  disabledInteractive
                  (click)="restoreVersion(v)"
                >
                  Restore
                </button>
              </li>
            }
          </ol>
        </mat-expansion-panel>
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

    .goal-form {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-m);
    }

    .goal-field {
      width: 100%;
    }

    /* The element in the selector outranks the muted ink of a hint. */
    mat-hint.over-limit {
      color: var(--mat-sys-error);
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

    .versions-list {
      margin: 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
    }

    .version-row {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: var(--app-space-m);
      padding: var(--app-space-m) 0;
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .version-row:first-child {
      border-top: 0;
      padding-top: 0;
    }

    /* A row of stored text, as a row of the Memory card: the text first,
       the line of its date under it. */
    .version-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      min-width: 0;
      flex: 1 1 auto;
    }

    .version-text {
      margin: 0;
      white-space: pre-wrap;
      word-break: break-word;
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
      color: var(--mat-sys-on-surface);
    }

    .version-text.clamped {
      display: -webkit-box;
      -webkit-line-clamp: 2;
      -webkit-box-orient: vertical;
      overflow: hidden;
    }

    /* Pulled back by the button's own inset, so its label starts on the
       text above it. */
    .show-toggle {
      align-self: flex-start;
      margin-inline-start: calc(
        -1 * var(--mat-button-text-horizontal-padding, var(--app-space-l))
      );
    }

    .restore-btn {
      flex-shrink: 0;
    }
  `,
})
export class ConfigGoalCardComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);
  private readonly destroyRef = inject(DestroyRef);

  private readonly goalTextarea =
    viewChild<ElementRef<HTMLTextAreaElement>>("goalTextarea");

  readonly goalTip: DatatipModel = {
    title: "Developer goal",
    summary:
      "What AQuA should look hardest at when it evaluates your agent's trajectories.",
    sections: [
      {
        layout: "definitions",
        rows: [{ label: "How goals work", value: GOAL_HELP }],
      },
    ],
  };
  readonly exampleGoal = EXAMPLE_GOAL;
  readonly formattedMaxBytes = formatAquaNumber(GOAL_MAX_BYTES);
  readonly formatInstant = formatInstant;

  readonly goalControl = new FormControl("", {
    nonNullable: true,
    validators: [maxUtf8BytesValidator(GOAL_MAX_BYTES)],
  });

  readonly draft = signal<string | null>(null);
  readonly restoredFrom = signal<GoalVersionRow | null>(null);
  readonly saving = signal(false);
  /** The number of the newest save. A change of the agent raises it too,
   *  so a save writes to the card only while its number is the newest. */
  private saveToken = 0;
  readonly saveError = signal<string | null>(null);
  readonly savedNotice = signal(false);
  /** What the last save did: an emptied goal is removed, not saved. */
  readonly savedWord = signal<"Saved" | "Removed">("Saved");
  private readonly expandedVersions = signal<ReadonlySet<string>>(new Set());
  private savedTimer: ReturnType<typeof setTimeout> | null = null;
  private destroyed = false;

  readonly goalRef = this.cache.watch<GoalResponse>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "goal"],
    () => this.api.getGoal(this.agentContext.agentKey()),
  );

  readonly versionsRef = this.cache.watch<GoalVersionsResponse>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "goal-versions"],
    () => this.api.getGoalVersions(this.agentContext.agentKey()),
  );

  readonly goalData = computed(() => this.goalRef.data());
  readonly sectionError = computed<unknown>(() =>
    resolveSectionError(this.goalRef.error(), this.goalData()),
  );
  readonly unavailableReason = computed(() => {
    const data = this.goalData();
    if (!data || data.available || isUnreachable(data)) return null;
    return data.reason
      ? `Developer goal unavailable: ${data.reason}`
      : "Developer goal unavailable.";
  });
  readonly currentGoal = computed(() => this.goalData()?.goal ?? "");
  readonly editorValue = computed(() => this.draft() ?? this.currentGoal());
  readonly dirty = computed(
    () => this.editorValue().trim() !== this.currentGoal().trim(),
  );
  readonly removing = computed(
    () => this.dirty() && this.editorValue().trim().length === 0,
  );
  readonly byteCount = computed(() =>
    countUtf8Bytes(this.editorValue().trim()),
  );
  readonly formattedBytes = computed(() => formatAquaNumber(this.byteCount()));
  readonly tooLong = computed(() => this.byteCount() > GOAL_MAX_BYTES);
  readonly gcsUrl = computed(() => buildGcsConsoleUrl(this.goalData()?.uri));

  readonly versions = computed(() => {
    const data = this.versionsRef.data();
    return data?.available ? (data.versions ?? []) : [];
  });
  readonly activeVersion = computed(() =>
    this.versions().find((v) => v.active),
  );
  readonly earlierVersions = computed(() =>
    this.versions().filter((v) => !v.active),
  );

  constructor() {
    const sub = this.goalControl.valueChanges.subscribe((value) => {
      this.draft.set(value);
      this.saveError.set(null);
      this.savedNotice.set(false);
      if (this.goalControl.invalid) {
        this.goalControl.markAsTouched();
      }
    });

    effect(() => {
      const serverGoal = this.currentGoal();
      if (this.draft() === null && this.goalControl.value !== serverGoal) {
        this.goalControl.setValue(serverGoal, { emitEvent: false });
      }
    });

    watchAgentChange(this.agentContext.agentKey, () => {
      this.draft.set(null);
      this.restoredFrom.set(null);
      this.saveError.set(null);
      this.savedNotice.set(false);
      // A save that is in flight belongs to the agent before: its end
      // does not touch this card, so the card is not saving.
      this.saveToken++;
      this.saving.set(false);
      this.goalControl.markAsPristine();
      this.goalControl.markAsUntouched();
    });

    this.dirtyRegistry.registerDirty("goal", () => this.dirty(), {
      label: "Developer goal",
      focus: () => {
        const el = this.goalTextarea()?.nativeElement;
        el?.scrollIntoView?.({ block: "center" });
        el?.focus();
      },
    });
    this.dirtyRegistry.registerFetching(
      "goal",
      () => this.goalRef.isFetching() || this.versionsRef.isFetching(),
    );

    this.destroyRef.onDestroy(() => {
      this.destroyed = true;
      sub.unsubscribe();
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
    });
  }

  discard(): void {
    if (this.saving()) return;
    this.draft.set(null);
    this.restoredFrom.set(null);
    this.saveError.set(null);
    this.goalControl.setValue(this.currentGoal(), { emitEvent: false });
    this.goalControl.markAsPristine();
    this.goalControl.markAsUntouched();
    queueMicrotask(() => this.goalTextarea()?.nativeElement.focus());
  }

  /** Puts an earlier version into the field as a draft. With a draft open
   *  the button is drawn as disabled and stays a keyboard stop, so the
   *  press is refused here: a draft is replaced only when the reader saved
   *  or discarded it. */
  restoreVersion(version: GoalVersionRow): void {
    if (this.dirty() || this.saving()) return;
    this.draft.set(version.text);
    this.restoredFrom.set(version);
    this.saveError.set(null);
    this.savedNotice.set(false);
    this.goalControl.setValue(version.text, { emitEvent: false });
    this.goalControl.markAsDirty();
    queueMicrotask(() => this.goalTextarea()?.nativeElement.focus());
  }

  isLongGoal(text: string): boolean {
    return text.split("\n").length > 2 || text.length > 160;
  }

  isExpanded(version: string): boolean {
    return this.expandedVersions().has(version);
  }

  toggleExpanded(version: string): void {
    this.expandedVersions.update((prev) => {
      const next = new Set(prev);
      if (!next.delete(version)) next.add(version);
      return next;
    });
  }

  refresh(): void {
    void this.goalRef.refresh();
    void this.versionsRef.refresh();
  }

  onSubmit(event: Event): void {
    event.preventDefault();
    void this.save();
  }

  async save(): Promise<void> {
    if (!this.dirty() || this.tooLong() || this.saving()) return;
    const key = this.agentContext.agentKey();
    const token = ++this.saveToken;
    const isCurrent = (): boolean =>
      token === this.saveToken && this.agentContext.agentKey() === key;
    const text = this.editorValue();
    const removing = this.removing();
    this.saving.set(true);
    this.saveError.set(null);
    try {
      await this.api.saveGoal(key, text);
      if (this.destroyed) return;
      const scope = buildAgentScope(key);
      this.cache.invalidateKey([...scope, "goal"]);
      this.cache.invalidateKey([...scope, "goal-versions"]);
      // The agent changed since, or a later save started: the save is
      // done, and its result is not for this card.
      if (!isCurrent()) return;
      await this.goalRef.refresh();
      if (this.destroyed || !isCurrent()) return;
      this.draft.set(null);
      this.restoredFrom.set(null);
      this.goalControl.setValue(this.currentGoal(), { emitEvent: false });
      this.goalControl.markAsPristine();
      this.savedWord.set(removing ? "Removed" : "Saved");
      this.showSavedNotice();
      // The save button is disabled without a draft, so the focus goes
      // back to the field. After a failure it stays on the button.
      queueMicrotask(() => this.goalTextarea()?.nativeElement.focus());
    } catch (err) {
      if (!this.destroyed && isCurrent()) {
        this.saveError.set(
          formatActionFailure(
            removing ? "Couldn't remove the goal" : "Couldn't save the goal",
            err,
          ),
        );
      }
    } finally {
      // The counter alone owns the flag: every reset and every newer save
      // raises it, so this save clears only its own flag.
      if (!this.destroyed && token === this.saveToken) this.saving.set(false);
    }
  }

  private showSavedNotice(): void {
    this.savedNotice.set(true);
    if (this.savedTimer !== null) clearTimeout(this.savedTimer);
    this.savedTimer = setTimeout(() => {
      if (!this.destroyed) {
        this.savedNotice.set(false);
      }
    }, 3500);
  }
}
