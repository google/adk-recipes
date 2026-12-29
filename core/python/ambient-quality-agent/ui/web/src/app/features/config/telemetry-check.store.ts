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
  computed,
  DestroyRef,
  effect,
  Injectable,
  inject,
  signal,
} from "@angular/core";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import {
  buildAgentScope,
  type EffectiveConfigResponse,
  type GrantCommand,
  type TelemetryCheck,
  type TelemetryTable,
} from "../../lib/aqua-types";
import { describeActionCause, formatActionFailure } from "../../lib/failure";
import {
  applyConfigChanges,
  findGranted,
  isSameTelemetryTable,
} from "./config-helpers";

/** Backoff delays (seconds) between automatic re-checks while grants propagate. */
const TELEMETRY_RECHECK_DELAYS_SECONDS = [15, 45, 60, 60] as const;

interface CheckedTable {
  readonly table: TelemetryTable;
  readonly result: TelemetryCheck;
}

/**
 * Component-scoped state store for Telemetry table verification, automatic
 * grant-propagation backoff polling, grant recording, and persistence.
 */
@Injectable()
export class TelemetryCheckStore {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly destroyRef = inject(DestroyRef);

  readonly editing = signal(false);
  readonly checked = signal<CheckedTable | null>(null);
  readonly recheckIndex = signal(0);
  readonly checking = signal(false);
  /** True while a check that the reader started runs: the fields of the
   *  form are read-only for that time. A check that AQuA repeats by itself
   *  leaves them open, so that no typed character is lost. */
  readonly checkingByReader = signal(false);
  readonly checkError = signal<string | null>(null);
  readonly saving = signal(false);
  readonly saveError = signal<string | null>(null);
  readonly savedNotice = signal(false);
  readonly recordedGrants = signal<string[]>([]);
  readonly recordError = signal<string | null>(null);

  private readonly activeDraft = signal<TelemetryTable | null>(null);
  private savedTimer: ReturnType<typeof setTimeout> | null = null;
  private destroyed = false;
  /** The numbers of the newest check, save and record of grants. A change
   *  of the agent raises them too, so a request writes to this state only
   *  while its number is the newest of its kind. */
  private checkToken = 0;
  private saveToken = 0;
  private recordToken = 0;

  readonly currentChecked = computed<CheckedTable | null>(() => {
    const c = this.checked();
    const draft = this.activeDraft();
    return c && draft && isSameTelemetryTable(c.table, draft) ? c : null;
  });

  readonly activeResult = computed(() => this.currentChecked()?.result ?? null);

  readonly saveable = computed(() => {
    const res = this.activeResult();
    return Boolean(res && !res.refusal && res.changes.length > 0);
  });

  readonly recheckDelay = computed<number | undefined>(() => {
    const cur = this.currentChecked();
    const idx = this.recheckIndex();
    if (
      cur &&
      cur.result.grants.length > 0 &&
      !this.checking() &&
      idx < TELEMETRY_RECHECK_DELAYS_SECONDS.length
    ) {
      return TELEMETRY_RECHECK_DELAYS_SECONDS[idx];
    }
    return undefined;
  });

  constructor() {
    effect((onCleanup) => {
      const cur = this.currentChecked();
      const delaySec = this.recheckDelay();
      if (!cur || delaySec === undefined) return;
      const timer = setTimeout(() => {
        void this.executeCheck(cur.table, cur.result, true);
      }, delaySec * 1000);
      onCleanup(() => clearTimeout(timer));
    });

    this.destroyRef.onDestroy(() => {
      this.destroyed = true;
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
    });
  }

  syncDraft(table: TelemetryTable): void {
    const previous = this.activeDraft();
    this.activeDraft.set(table);
    // A failed check, save or record of grants is about the draft it was
    // sent with.
    if (previous && !isSameTelemetryTable(previous, table)) {
      this.checkError.set(null);
      this.saveError.set(null);
      this.recordError.set(null);
    }
  }

  startEdit(): void {
    this.editing.set(true);
    this.checkError.set(null);
    this.saveError.set(null);
    this.recordError.set(null);
  }

  cancelEdit(): void {
    if (this.saving()) return;
    this.editing.set(false);
    this.checkError.set(null);
    this.saveError.set(null);
  }

  /** Closes the editor and drops the check, its messages, the grants that
   *  were recorded and the count of the repeated checks: the selected agent
   *  changed, and all of them are about the one before. */
  dropEdits(): void {
    this.editing.set(false);
    this.checked.set(null);
    this.recheckIndex.set(0);
    this.recordedGrants.set([]);
    // A check or a save that is in flight belongs to the agent before: its
    // end does not touch this state, so nothing runs for the agent shown.
    this.checkToken++;
    this.saveToken++;
    this.recordToken++;
    this.checking.set(false);
    this.checkingByReader.set(false);
    this.saving.set(false);
    this.checkError.set(null);
    this.saveError.set(null);
    this.recordError.set(null);
    this.savedNotice.set(false);
  }

  runManualCheck(table: TelemetryTable): void {
    if (!table.dataset || !table.table || this.checking()) return;
    this.activeDraft.set(table);
    this.recheckIndex.set(0);
    this.recordError.set(null);
    void this.executeCheck(table, this.currentChecked()?.result, false);
  }

  async save(): Promise<boolean> {
    const cur = this.currentChecked();
    if (!cur || !this.saveable() || this.checking() || this.saving()) {
      return false;
    }
    const selectedKey = this.agentContext.agentKey();
    const token = ++this.saveToken;
    const isCurrent = (): boolean =>
      token === this.saveToken && this.agentContext.agentKey() === selectedKey;
    this.saving.set(true);
    this.saveError.set(null);
    try {
      const reply = await this.api.saveTelemetry(cur.table, cur.result.filled);
      if (this.destroyed) return false;
      const key = [...buildAgentScope(selectedKey), "effective-config"];
      const existing = this.cache.getData<EffectiveConfigResponse>(key);
      if (existing?.config) {
        this.cache.setData<EffectiveConfigResponse>(key, {
          ...existing,
          config: applyConfigChanges(existing.config, reply.changes),
        });
      }
      // The agent changed since, or a later save started: the save is
      // done, and its result is not for this card.
      if (!isCurrent()) return false;
      this.checked.update((prev) =>
        prev && isSameTelemetryTable(prev.table, cur.table)
          ? {
              table: { ...prev.table, payloadBucket: "" },
              result: { ...prev.result, changes: [] },
            }
          : prev,
      );
      this.editing.set(false);
      this.savedNotice.set(true);
      if (this.savedTimer !== null) clearTimeout(this.savedTimer);
      this.savedTimer = setTimeout(() => this.savedNotice.set(false), 3500);
      return true;
    } catch (err) {
      if (isCurrent()) {
        this.saveError.set(formatActionFailure("Couldn't save the table", err));
      }
      return false;
    } finally {
      // The counter alone owns the flag: every reset and every newer
      // request raises it, so this request clears only its own flag.
      if (token === this.saveToken) this.saving.set(false);
    }
  }

  private async executeCheck(
    table: TelemetryTable,
    previous: TelemetryCheck | undefined,
    auto: boolean,
  ): Promise<void> {
    const selectedKey = this.agentContext.agentKey();
    const token = ++this.checkToken;
    const isCurrent = (): boolean =>
      token === this.checkToken && this.agentContext.agentKey() === selectedKey;
    this.checking.set(true);
    this.checkingByReader.set(!auto);
    this.checkError.set(null);
    try {
      const result = await this.api.checkTelemetry(table);
      // A check that answers after the agent changed or after a later
      // check started is out of date: neither its result nor its failure
      // is shown.
      if (this.destroyed || !isCurrent()) return;
      this.checked.set({ table, result });
      const newlyGranted = previous ? findGranted(previous, result) : [];
      if (newlyGranted.length > 0) {
        void this.recordSatisfiedGrants(table.agentKey, newlyGranted);
      }
      if (auto) {
        this.recheckIndex.update((n) => (newlyGranted.length > 0 ? 0 : n + 1));
      }
    } catch (err) {
      if (this.destroyed || !isCurrent()) return;
      // A failed check is about the table it was sent with: a draft that
      // changed since has no failure line.
      const draft = this.activeDraft();
      if (!draft || isSameTelemetryTable(draft, table)) {
        this.checkError.set(
          formatActionFailure("Couldn't check the table", err),
        );
      }
      if (auto) {
        this.recheckIndex.update((n) => n + 1);
      }
    } finally {
      // The counter alone owns the flag: every reset and every newer
      // request raises it, so this request clears only its own flag.
      if (!this.destroyed && token === this.checkToken) {
        this.checking.set(false);
        this.checkingByReader.set(false);
      }
    }
  }

  private async recordSatisfiedGrants(
    agentKey: string,
    grants: GrantCommand[],
  ): Promise<void> {
    const selectedKey = this.agentContext.agentKey();
    const token = ++this.recordToken;
    const isCurrent = (): boolean =>
      token === this.recordToken &&
      this.agentContext.agentKey() === selectedKey;
    this.recordError.set(null);
    try {
      await this.api.recordGrants(agentKey, grants);
      if (!this.destroyed && isCurrent()) {
        this.recordedGrants.set(grants.map((g) => g.resource));
      }
    } catch (err) {
      if (!this.destroyed && isCurrent()) {
        this.recordError.set(describeActionCause(err));
      }
    }
  }
}
