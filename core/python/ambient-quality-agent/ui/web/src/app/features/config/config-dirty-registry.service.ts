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
  Injectable,
  inject,
  signal,
} from "@angular/core";

interface DirtyEntry {
  readonly label: string;
  readonly isDirty: () => boolean;
  readonly focus?: () => void;
}

/**
 * Tracks dirty/unsaved state and active fetch state across Configuration cards
 * so the page frame can reflect real refresh status and guard navigation away
 * from unsaved edits.
 */
@Injectable()
export class ConfigDirtyRegistryService {
  private readonly dirtyChecks = signal<ReadonlyMap<string, DirtyEntry>>(
    new Map(),
  );
  private readonly fetchingChecks = signal<ReadonlyMap<string, () => boolean>>(
    new Map(),
  );

  readonly isRefreshing = computed(() => {
    for (const check of this.fetchingChecks().values()) {
      if (check()) return true;
    }
    return false;
  });

  /**
   * Registers the unsaved-edits test of a card until the card is destroyed.
   * Call it in the constructor of the card: the entry leaves with the
   * `DestroyRef` of the caller.
   *
   * Args:
   *   id: The id of the card.
   *   isDirty: Returns true while the card holds unsaved edits.
   *   opts: The heading of the card, and how to focus its editor.
   */
  registerDirty(
    id: string,
    isDirty: () => boolean,
    opts: { label: string; focus?: () => void },
  ): void {
    this.dirtyChecks.update((prev) =>
      new Map(prev).set(id, { ...opts, isDirty }),
    );
    inject(DestroyRef).onDestroy(() => {
      this.dirtyChecks.update((prev) => {
        const next = new Map(prev);
        next.delete(id);
        return next;
      });
    });
  }

  /**
   * Registers the fetch state of a card until the card is destroyed. Call
   * it in the constructor of the card: the entry leaves with the
   * `DestroyRef` of the caller.
   *
   * Args:
   *   id: The id of the card.
   *   isFetching: Returns true while a read of the card runs.
   */
  registerFetching(id: string, isFetching: () => boolean): void {
    this.fetchingChecks.update((prev) => new Map(prev).set(id, isFetching));
    inject(DestroyRef).onDestroy(() => {
      this.fetchingChecks.update((prev) => {
        const next = new Map(prev);
        next.delete(id);
        return next;
      });
    });
  }

  hasUnsavedChanges(): boolean {
    for (const entry of this.dirtyChecks().values()) {
      if (entry.isDirty()) return true;
    }
    return false;
  }

  dirtySectionNames(): string[] {
    const names: string[] = [];
    for (const entry of this.dirtyChecks().values()) {
      if (entry.isDirty()) names.push(entry.label);
    }
    return names;
  }

  focusFirstDirtySection(): void {
    for (const entry of this.dirtyChecks().values()) {
      if (entry.isDirty()) {
        entry.focus?.();
        return;
      }
    }
  }
}
