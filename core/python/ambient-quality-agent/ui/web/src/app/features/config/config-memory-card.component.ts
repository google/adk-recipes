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
  signal,
  viewChild,
  viewChildren,
} from "@angular/core";
import { MatButtonModule } from "@angular/material/button";
import { MatIconModule } from "@angular/material/icon";
import { MatTooltipModule } from "@angular/material/tooltip";
import { AquaHttpService } from "../../api/aqua-http";
import { AgentContext } from "../../data/agent-context";
import { QueryCache } from "../../data/query-cache";
import { ConfirmDialogService } from "../../design/confirm-dialog.component";
import type { DatatipModel } from "../../design/datatip.directive";
import { MarkdownComponent } from "../../design/markdown.component";
import { UndoSnackbarService } from "../../design/undo-snackbar.service";
import { stripMarkdownForSummary } from "../../lib/aqa-markdown";
import {
  buildAgentScope,
  type MemoriesResponse,
  type MemoryRow,
} from "../../lib/aqua-types";
import { formatInstant } from "../../lib/investigation-summary";
import { ConfigDirtyRegistryService } from "./config-dirty-registry.service";
import {
  buildGcsConsoleUrl,
  describeMemorySource,
  isUnreachable,
  resolveSectionError,
} from "./config-helpers";
import { ConfigSectionComponent } from "./config-section.component";

const MEMORY_HELP =
  "A memory is something AQuA should know when it works on your agent, " +
  "such as which file holds its prompt or a telemetry query that worked. " +
  "The chat saves a memory when you ask it to remember something, and uses " +
  "it from then on. You can delete a memory here.";

@Component({
  selector: "aqua-config-memory-card",
  imports: [
    ConfigSectionComponent,
    MarkdownComponent,
    MatButtonModule,
    MatIconModule,
    MatTooltipModule,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aqua-config-section
      heading="Memory"
      [headingTip]="memoryTip"
      [storageUrl]="gcsUrl()"
      [loading]="memoriesRef.loading()"
      loadingLabel="Loading the memories…"
      [error]="sectionError()"
      errorLead="Couldn't load the memories"
      [unavailableReason]="unavailableReason()"
      (retry)="refresh()"
    >
      @if (entries().length === 0) {
        <div #emptyFocus tabindex="-1" class="empty-focus-wrap">
          <p class="aqua-empty-line">
            No memories yet. Ask the chat to remember something about your
            agent.
          </p>
        </div>
      } @else {
        <ul class="memory-list">
          @for (entry of entries(); track entry.id; let idx = $index) {
            <li class="memory-row">
              <div class="memory-body">
                <aqua-markdown
                  class="memory-text"
                  size="condensed"
                  [markdown]="entry.text"
                />
                <p class="meta">
                  Remembered {{ formatInstant(entry.created_at) }}
                  @if (entry.source) {
                    · from {{ describeSource(entry.source) }}
                  }
                </p>
              </div>
              <button
                #deleteBtn
                type="button"
                mat-icon-button
                class="delete-btn"
                [disabled]="deletingId() !== null"
                [attr.aria-label]="'Delete memory: ' + plainText(entry.text)"
                matTooltip="Delete memory"
                (click)="confirmDelete(entry, idx)"
              >
                <mat-icon svgIcon="delete" aria-hidden="true" />
              </button>
            </li>
          }
        </ul>
      }
    </aqua-config-section>
  `,
  styles: `
    :host {
      display: block;
      min-width: 0;
    }

    .memory-list {
      margin: 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
    }

    .memory-row {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: var(--app-space-m);
      padding: var(--app-space-m) 0;
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
    }

    .memory-row:first-child {
      border-top: 0;
      padding-top: 0;
    }

    .memory-row:last-child {
      padding-bottom: 0;
    }

    .memory-body {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xs);
      min-width: 0;
      flex: 1 1 auto;
    }

    /* The chat writes memories as markdown; identifiers come in backticks. */
    .memory-text {
      color: var(--mat-sys-on-surface);
      word-break: break-word;
    }

    .meta {
      margin: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .delete-btn {
      flex-shrink: 0;
    }
  `,
})
export class ConfigMemoryCardComponent {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly confirmDialog = inject(ConfirmDialogService);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly dirtyRegistry = inject(ConfigDirtyRegistryService);

  private readonly deleteButtons = viewChildren("deleteBtn", {
    read: ElementRef,
  });
  private readonly emptyFocus =
    viewChild<ElementRef<HTMLDivElement>>("emptyFocus");

  readonly memoryTip: DatatipModel = {
    title: "Memory",
    summary: "What AQuA remembers about your agent.",
    sections: [
      {
        layout: "definitions",
        rows: [{ label: "How memory works", value: MEMORY_HELP }],
      },
    ],
  };
  readonly formatInstant = formatInstant;
  readonly describeSource = describeMemorySource;
  readonly plainText = stripMarkdownForSummary;
  readonly deletingId = signal<string | null>(null);
  private readonly pendingDeleteFocus = signal<{
    index: number;
    deletedId: string;
  } | null>(null);

  readonly memoriesRef = this.cache.watch<MemoriesResponse>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "memories"],
    () => this.api.getMemories(this.agentContext.agentKey()),
  );

  readonly memoriesData = computed(() => this.memoriesRef.data());
  readonly sectionError = computed<unknown>(() =>
    resolveSectionError(this.memoriesRef.error(), this.memoriesData()),
  );
  readonly unavailableReason = computed(() => {
    const data = this.memoriesData();
    if (!data || data.available || isUnreachable(data)) return null;
    return data.reason
      ? `Memories unavailable: ${data.reason}`
      : "Memories unavailable.";
  });
  readonly entries = computed(() => this.memoriesData()?.memories ?? []);
  readonly gcsUrl = computed(() =>
    buildGcsConsoleUrl(this.memoriesData()?.uri),
  );

  constructor() {
    effect(() => {
      const pending = this.pendingDeleteFocus();
      if (!pending) return;
      const list = this.entries();
      if (list.some((e) => e.id === pending.deletedId)) return;
      const btns = this.deleteButtons();
      const emptyEl = this.emptyFocus()?.nativeElement;
      this.pendingDeleteFocus.set(null);
      queueMicrotask(() => {
        const target = btns[Math.min(pending.index, btns.length - 1)]
          ?.nativeElement as HTMLElement | undefined;
        if (target && typeof target.focus === "function") {
          target.focus();
        } else {
          emptyEl?.focus();
        }
      });
    });

    this.dirtyRegistry.registerFetching("memories", () =>
      this.memoriesRef.isFetching(),
    );
  }

  refresh(): void {
    void this.memoriesRef.refresh();
  }

  async confirmDelete(entry: MemoryRow, index: number): Promise<void> {
    if (this.deletingId() !== null) return;
    const key = this.agentContext.agentKey();
    // Plain text, as the name of the button: the dialog does not render
    // Markdown, so its marks would be printed.
    const text = this.plainText(entry.text);
    const preview = text.length > 140 ? `${text.slice(0, 140)}…` : text;
    const confirmed = await this.confirmDialog.confirm({
      heading: "Delete this memory?",
      message: `This deletes "${preview}" from the memory of AQuA.`,
      confirmLabel: "Delete memory",
      busyLabel: "Deleting…",
      cancelLabel: "Keep memory",
      destructive: true,
      failureLeadIn: "Couldn't delete the memory",
      onConfirm: async () => {
        this.deletingId.set(entry.id);
        try {
          await this.api.deleteMemory(key, entry.id);
        } finally {
          this.deletingId.set(null);
          this.cache.invalidateKey([...buildAgentScope(key), "memories"]);
        }
      },
    });
    if (confirmed) {
      this.notifications.notify("Memory deleted");
      this.pendingDeleteFocus.set({ index, deletedId: entry.id });
    }
  }
}
