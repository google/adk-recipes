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

import { LiveAnnouncer } from "@angular/cdk/a11y";
import {
  afterNextRender,
  DestroyRef,
  Injectable,
  Injector,
  inject,
  signal,
} from "@angular/core";
import { Router } from "@angular/router";
import { AquaHttpService } from "../api/aqua-http";
import { AgentContext } from "../data/agent-context";
import { type OpenInsights, pruneOpenInsights } from "../data/open-insights";
import {
  clearInsightPendingDismiss,
  markInsightPendingDismiss,
  pendingDismissedInsightIds,
} from "../data/pending-dismissals";
import { QueryCache } from "../data/query-cache";
import { buildInsightKey, buildOpenInsightsKey } from "../data/query-keys";
import { UndoSnackbarService } from "../design/undo-snackbar.service";
import {
  type AgentKey,
  buildAgentScope,
  type InsightDetail,
  type InsightView,
} from "../lib/aqua-types";
import { formatActionFailureSnackbar } from "../lib/failure";
import { insightRcaPrompt } from "../lib/insight-helpers";
import type { InsightsTableComponent } from "./insights-table.component";

/** UTC days of per-day figures fetched when prefetching an insight detail. */
const PREFETCH_DAILY_DAYS = 31;

export interface DismissInsightOptions {
  /** Resolves the active table so focus moves cleanly on dismiss and undo. */
  readonly table?: () => InsightsTableComponent | undefined;
  /** Called when removing a row leaves no remaining table row to focus. */
  readonly focusFallback?: () => void;
  /** Called after the dismiss API call succeeds to prune page-specific caches. */
  readonly onCommitted?: (insightId: string) => void;
}

/**
 * Shared row-action handler for every page rendering `aqua-insights-table`:
 * opens diagnosis chat, prefetches insight detail on hover, and handles
 * undoable dismissal with cache pruning and invalidation. Provide at the page
 * component level so pending dismissals tie to that page's lifecycle.
 */
@Injectable()
export class InsightRowActionsService {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly router = inject(Router);
  private readonly notifications = inject(UndoSnackbarService);
  private readonly liveAnnouncer = inject(LiveAnnouncer);
  private readonly destroyRef = inject(DestroyRef);
  private readonly injector = inject(Injector);

  readonly dismissingId = signal<string | null>(null);

  private destroyed = false;
  private readonly pendingCommits = new Map<string, () => Promise<void>>();

  constructor() {
    this.destroyRef.onDestroy(() => {
      this.destroyed = true;
      for (const [id, commit] of [...this.pendingCommits.entries()]) {
        this.pendingCommits.delete(id);
        void commit();
      }
    });
  }

  /** Opens Chat pre-seeded with the diagnosis prompt for an insight. */
  openDiagnoseChat(insight: InsightView): void {
    void this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({
        q: insightRcaPrompt(insight.insight_id, insight.label),
        insight: insight.insight_id,
      }),
    });
  }

  /** Prefetches an insight's detail payload when the pointer enters its row. */
  prefetchInsight(insightId: string): void {
    const agentKey = this.agentContext.agentKey();
    void this.cache.prefetch<InsightDetail>(
      buildInsightKey(buildAgentScope(agentKey), insightId),
      () =>
        this.api.getInsight(agentKey, insightId, {
          dailyDays: PREFETCH_DAILY_DAYS,
          dailyTrigger: "ambient",
        }),
    );
  }

  /**
   * Optimistically hides an insight and offers an Undo snackbar; commits the
   * dismissal when the snackbar expires or the host page is destroyed.
   */
  dismissInsight(insight: InsightView, options?: DismissInsightOptions): void {
    const id = insight.insight_id;
    if (pendingDismissedInsightIds().has(id) || this.dismissingId() === id) {
      return;
    }
    const agentKey = this.agentContext.agentKey();
    const table = options?.table?.();
    const rowIndex = (table?.rows() ?? []).findIndex((row) => row.id === id);

    markInsightPendingDismiss(id);
    table?.focusAfterRemoval(Math.max(0, rowIndex), options?.focusFallback);

    const commit = async () => {
      this.dismissingId.set(id);
      try {
        await this.api.dismissInsight(agentKey, id);
        this.pruneOpenInsightsCache(agentKey, new Set([id]));
        options?.onCommitted?.(id);
        this.invalidateAfterMutation(agentKey, [id]);
      } catch (err: unknown) {
        this.notifications.notifyFailure(
          formatActionFailureSnackbar("Couldn't dismiss the insight", err),
        );
      } finally {
        clearInsightPendingDismiss(id);
        if (this.dismissingId() === id) {
          this.dismissingId.set(null);
        }
      }
    };

    this.pendingCommits.set(id, commit);

    const { dismissed } = this.notifications.showUndo("Insight dismissed", {
      onUndo: () => {
        this.pendingCommits.delete(id);
        clearInsightPendingDismiss(id);
        if (this.destroyed) return;
        void this.liveAnnouncer.announce("Insight restored").catch(() => {});
        afterNextRender(() => options?.table?.()?.focusRow(id), {
          injector: this.injector,
        });
      },
    });

    void dismissed.then((outcome) => {
      if (outcome !== "timeout") return;
      const pending = this.pendingCommits.get(id);
      if (!pending) return;
      this.pendingCommits.delete(id);
      void pending();
    });
  }

  /** Removes mutated insights from the cached open-insights list immediately. */
  pruneOpenInsightsCache(
    agentKey: AgentKey | undefined,
    idsToRemove: ReadonlySet<string>,
  ): void {
    const openKey = buildOpenInsightsKey(buildAgentScope(agentKey));
    const open = this.cache.getData<OpenInsights>(openKey);
    if (!open) return;
    const pruned = pruneOpenInsights(open, idsToRemove);
    if (pruned !== open) {
      this.cache.setData<OpenInsights>(openKey, pruned);
    }
  }

  /** Invalidates insights, health, stats, and specific insight detail caches. */
  invalidateAfterMutation(
    agentKey: AgentKey | undefined,
    insightIds: readonly string[],
  ): void {
    const scope = buildAgentScope(agentKey);
    this.cache.invalidatePrefix([...scope, "insights"]);
    this.cache.invalidatePrefix([...scope, "health"]);
    this.cache.invalidatePrefix([...scope, "stats"]);
    for (const id of insightIds) {
      this.cache.invalidateKey([...scope, "insight", id]);
    }
  }
}
