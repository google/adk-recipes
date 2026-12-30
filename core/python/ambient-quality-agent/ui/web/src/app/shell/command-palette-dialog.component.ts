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

import { BreakpointObserver } from "@angular/cdk/layout";
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  effect,
  HostListener,
  inject,
  signal,
} from "@angular/core";
import { toSignal } from "@angular/core/rxjs-interop";
import { FormsModule } from "@angular/forms";
import { MatButtonModule } from "@angular/material/button";
import { MatDialogModule, MatDialogRef } from "@angular/material/dialog";
import { MatIconModule } from "@angular/material/icon";
import { Router } from "@angular/router";
import { map } from "rxjs";
import { AquaHttpService } from "../api/aqua-http";
import { AgentContext } from "../data/agent-context";
import { QueryCache } from "../data/query-cache";
import { buildMetricTrendPrefix } from "../data/query-keys";
import { stripMarkdownForSummary } from "../lib/aqa-markdown";
import {
  buildAgentScope,
  HttpError,
  type InsightsPage,
  type InsightView,
  type InvestigationListItem,
  type InvestigationsPage,
} from "../lib/aqua-types";
import { formatWindow } from "../lib/formatters";
import { isImeComposing } from "../lib/ime";
import {
  isIdQuery,
  listMatchingInsights,
  listMatchingInvestigations,
  mergeInsightMatches,
} from "../lib/palette-search";
import { deriveInvestigationStatus } from "../lib/status-display";
import { shortenId } from "../lib/utils";

/** What a window without a label prints. */
const ABSENT_WINDOW = "—";

/** The width under which the dialog is as wide as a phone. */
const PHONE_QUERY = "(max-width: 599px)";

/** The order of the kinds: what a search finds stands before the pages. */
const GROUP_ORDER: readonly PaletteGroupName[] = [
  "Insights",
  "Investigations",
  "Pages",
];
const MATCH_LIMIT = 5;
const MIN_SEARCH_LEN = 2;
const DEBOUNCE_MS = 220;

type PaletteGroupName = "Insights" | "Investigations" | "Pages";

interface PaletteItem {
  readonly id: string;
  readonly group: PaletteGroupName;
  readonly label: string;
  /** An ID after the label, in the code font. */
  readonly code?: string;
  readonly detail?: string;
  readonly icon: string;
  readonly run: () => void;
}

/** A result with its place in the list: the arrow keys walk the places. */
interface PaletteEntry {
  readonly item: PaletteItem;
  readonly index: number;
  /** The label in three parts; the middle one is what the search matched. */
  readonly parts: readonly [string, string, string];
}

interface PaletteGroup {
  readonly name: PaletteGroupName;
  readonly entries: readonly PaletteEntry[];
}

/** Splits a label around the first place the search matches it. */
function splitMatch(label: string, query: string): [string, string, string] {
  const at = query ? label.toLowerCase().indexOf(query.toLowerCase()) : -1;
  return at < 0
    ? [label, "", ""]
    : [
        label.slice(0, at),
        label.slice(at, at + query.length),
        label.slice(at + query.length),
      ];
}

/**
 * Names the state of an insight as its page does: a merged or dismissed
 * insight reaches the dialog by its ID and is not open.
 *
 * @param insight - The insight of a row.
 * @returns `Merged`, `Dismissed`, `Resolved` or `Open`.
 */
function describeInsightState(insight: InsightView): string {
  const status = String(insight.status ?? "").toUpperCase();
  if (insight.merged_into_insight_id?.trim()) return "Merged";
  if (insight.dismissed_at?.trim() || status === "DISMISSED") {
    return "Dismissed";
  }
  return status === "RESOLVED" ? "Resolved" : "Open";
}

@Component({
  selector: "aqua-command-palette-dialog",
  imports: [FormsModule, MatButtonModule, MatDialogModule, MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="palette">
      <div class="search-row">
        <mat-icon svgIcon="search" class="search-icon" aria-hidden="true" />
        <input
          #searchInput
          type="text"
          class="search-input"
          role="combobox"
          aria-autocomplete="list"
          [attr.aria-controls]="items().length > 0 ? 'aqua-palette-listbox' : null"
          [attr.aria-expanded]="items().length > 0"
          [attr.aria-activedescendant]="activeOptionId()"
          [placeholder]="placeholder()"
          aria-label="Search pages, insights and investigations"
          [ngModel]="query()"
          (ngModelChange)="onQueryChange($event)"
        />
      </div>

      @if (items().length > 0) {
        <div
          id="aqua-palette-listbox"
          class="results"
          role="listbox"
          aria-label="Search results"
        >
          @for (group of groups(); track group.name) {
            <div
              class="group"
              role="group"
              [attr.aria-labelledby]="buildGroupDomId(group.name)"
            >
              <div class="group-label" [id]="buildGroupDomId(group.name)">
                {{ group.name }}
              </div>
              @for (entry of group.entries; track entry.item.id) {
                <button
                  type="button"
                  matButton="text"
                  role="option"
                  tabindex="-1"
                  [id]="buildOptionDomId(entry.index)"
                  [attr.aria-selected]="entry.index === clampedActiveIndex()"
                  class="result-item"
                  [class.active]="entry.index === clampedActiveIndex()"
                  (click)="selectItem($event, entry.item)"
                  (mouseenter)="activeIndex.set(entry.index)"
                >
                  <span class="result-inner">
                    <mat-icon
                      [svgIcon]="entry.item.icon"
                      class="item-icon"
                      aria-hidden="true"
                    />
                    <span class="item-label"
                      >{{ entry.parts[0]
                      }}<span class="match">{{ entry.parts[1] }}</span
                      >{{ entry.parts[2] }}</span
                    >
                    @if (entry.item.code; as code) {
                      <span class="item-code aqua-mono">{{ code }}</span>
                    }
                    @if (entry.item.detail) {
                      <span class="detail">{{ entry.item.detail }}</span>
                    }
                  </span>
                </button>
              }
            </div>
          }
        </div>
      } @else {
        <div class="empty">
          @if (searching()) {
            Searching…
          } @else {
            {{ emptyText() }}
          }
        </div>
      }

      <!-- The keys of the list, for a keyboard: a phone has none. -->
      <div class="footer" aria-hidden="true">
        <span class="key-hint">
          <kbd class="key aqua-mono">↑</kbd><kbd class="key aqua-mono">↓</kbd>
          Move
        </span>
        <span class="key-hint"><kbd class="key aqua-mono">Enter</kbd> Open</span>
        <span class="key-hint"><kbd class="key aqua-mono">Esc</kbd> Close</span>
        <span class="footer-note">{{ footerNote() }}</span>
      </div>

      <span class="aqua-sr-only" role="status" aria-live="polite">
        {{ liveStatus() }}
      </span>
    </div>
  `,
  styles: `
    .palette {
      width: min(560px, 92vw);
      display: flex;
      flex-direction: column;
      overflow: hidden;
    }

    .search-row {
      display: flex;
      align-items: center;
      gap: var(--app-space-m);
      padding: var(--app-space-l) var(--app-space-xl);
      border-bottom: var(--app-border-width) solid
        var(--mat-sys-outline-variant);
    }

    .search-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .search-input {
      flex: 1;
      min-width: 0;
      border: 0;
      outline: 0;
      background: transparent;
      color: var(--mat-sys-on-surface);
      font-family: var(--app-font-sans);
      font-size: var(--mat-sys-body-medium-size);
      line-height: var(--mat-sys-body-medium-line-height);
    }

    .search-input::placeholder {
      color: var(--mat-sys-on-surface-variant);
    }

    /* The results are a listbox of the design system's menu rows: 8px panel
       inset, 2px between rows, 36px rows with an 8px radius, one flat 8%
       highlight for the active row and 12% while pressed. */
    /* In a short window (a small window, a page zoomed in) the list takes
       what the window leaves under the top offset of the dialog (12vh), its
       field and its footer, so the dialog ends inside the window. */
    .results {
      max-height: min(360px, max(120px, calc(88vh - 112px)));
      overflow-y: auto;
      padding: var(--app-space-s);
      /* A row the arrow keys bring into view keeps the inset of the list. */
      scroll-padding-block: var(--app-space-s);
      display: flex;
      flex-direction: column;
      gap: var(--app-space-s);
    }

    /* The results of one kind under its name, as a group of a menu. */
    .group {
      display: flex;
      flex-direction: column;
      gap: var(--app-space-xxs);
    }

    .group-label {
      padding: var(--app-space-xs) var(--app-space-s);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-title-small-weight);
      color: var(--mat-sys-on-surface-variant);
    }

    button.result-item {
      --mat-button-text-state-layer-color: transparent;
      box-sizing: border-box;
      display: flex;
      flex-direction: column;
      align-items: stretch;
      justify-content: center;
      flex-shrink: 0;
      width: 100%;
      min-width: 0;
      height: auto;
      min-height: 36px;
      padding: var(--app-space-xs) var(--app-space-s);
      border-radius: var(--mat-sys-corner-small);
      color: var(--mat-sys-on-surface);
      text-align: start;
    }

    .result-item.active {
      background-color: var(--app-state-hover);
    }

    .result-item:active {
      background-color: var(--app-state-pressed);
    }

    /* A long label wraps, as a long option of a select does: two results
       that start with the same words stay apart. The icon and the detail
       stand on its first line. */
    .result-inner {
      display: flex;
      align-items: flex-start;
      gap: var(--app-space-m);
      width: 100%;
      min-width: 0;
    }

    .item-icon {
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
      margin-block: calc(
        (var(--mat-sys-body-small-line-height) - var(--app-icon-m-size)) / 2
      );
      color: var(--mat-sys-on-surface-variant);
      flex-shrink: 0;
    }

    .item-label {
      flex: 1 1 0;
      min-width: 0;
      white-space: normal;
      overflow-wrap: anywhere;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface);
    }

    /* What the search matched stands out by its weight. */
    .match {
      font-weight: var(--mat-sys-title-small-weight);
    }

    /* A label with an ID after it is as wide as its text, so the ID stands
       beside it. */
    .item-label:has(+ .item-code) {
      flex: 0 1 auto;
    }

    .item-code {
      flex-shrink: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .detail {
      margin-left: auto;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      color: var(--mat-sys-on-surface-variant);
      white-space: nowrap;
      flex-shrink: 0;
    }

    .empty {
      padding: var(--app-space-xxl) var(--app-space-l);
      text-align: center;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    /* The keys of the list at its start and the count of the results at its
       end, under a hairline as the field has over the list. */
    .footer {
      display: flex;
      align-items: center;
      gap: var(--app-space-l);
      padding: var(--app-space-s) var(--app-space-xl);
      border-top: var(--app-border-width) solid var(--mat-sys-outline-variant);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      color: var(--mat-sys-on-surface-variant);
    }

    .key-hint {
      display: inline-flex;
      align-items: center;
      gap: var(--app-space-xs);
      white-space: nowrap;
    }

    .key {
      min-width: var(--app-space-l);
      padding: var(--app-space-xxs) var(--app-space-xs);
      border-radius: var(--mat-sys-corner-extra-small);
      background-color: var(--mat-sys-surface-dim);
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      text-align: center;
    }

    /* A fill alone marks a key, so forced colors give it an edge. */
    @media (forced-colors: active) {
      .key {
        border: var(--app-border-width) solid CanvasText;
      }
    }

    .footer-note {
      margin-inline-start: auto;
      white-space: nowrap;
    }

    @media (max-width: 599px) {
      .footer {
        display: none;
      }
    }
  `,
})
export class CommandPaletteDialogComponent {
  private readonly dialogRef = inject(
    MatDialogRef<CommandPaletteDialogComponent>,
  );
  private readonly router = inject(Router);
  private readonly cache = inject(QueryCache);
  private readonly api = inject(AquaHttpService);
  private readonly agentContext = inject(AgentContext);
  private readonly destroyRef = inject(DestroyRef);
  private readonly hostRef = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly breakpoints = inject(BreakpointObserver);

  private readonly isPhone = toSignal(
    this.breakpoints.observe(PHONE_QUERY).pipe(map(({ matches }) => matches)),
    { initialValue: false },
  );

  /** The placeholder names the two kinds of ID the dialog opens. A phone
   *  has no room for them in one line, so it has the short form. */
  readonly placeholder = computed(() =>
    this.isPhone()
      ? "Search, or paste an ID"
      : "Search, or paste an insight or investigation ID",
  );

  readonly query = signal("");
  readonly activeIndex = signal(0);
  readonly searching = signal(false);
  private readonly remoteInsights = signal<InsightView[]>([]);
  private readonly lookedUpInsight = signal<InsightView | null>(null);
  private readonly lookedUpInvestigation = signal<InvestigationListItem | null>(
    null,
  );
  private readonly insightLookupNotFound = signal(false);
  private readonly investigationLookupNotFound = signal(false);
  private debounceTimer: ReturnType<typeof setTimeout> | null = null;
  private searchToken = 0;

  constructor() {
    this.destroyRef.onDestroy(() => {
      if (this.debounceTimer !== null) clearTimeout(this.debounceTimer);
      // A request still in flight belongs to a dialog that is gone.
      this.searchToken++;
    });

    effect(() => {
      const q = this.query().trim();
      if (this.debounceTimer !== null) {
        clearTimeout(this.debounceTimer);
        this.debounceTimer = null;
      }
      this.remoteInsights.set([]);
      this.lookedUpInsight.set(null);
      this.lookedUpInvestigation.set(null);
      this.insightLookupNotFound.set(false);
      this.investigationLookupNotFound.set(false);
      // Every change of the text retires the requests in flight, also a
      // text too short to search: their results belong to the text before.
      const token = ++this.searchToken;
      if (q.length < MIN_SEARCH_LEN) {
        this.searching.set(false);
        return;
      }
      this.searching.set(true);
      this.debounceTimer = setTimeout(() => {
        void this.runRemoteSearch(q, token);
      }, DEBOUNCE_MS);
    });
  }

  readonly items = computed<PaletteItem[]>(() => {
    const q = this.query().trim();
    const lowerQ = q.toLowerCase();
    const agentKey = this.agentContext.agentKey();
    const scope = buildAgentScope(agentKey);
    const viewer = this.agentContext.viewerMode();

    const cachedInsights = this.collectCachedInsights([...scope, "insights"]);
    const cachedInvestigations = this.collectCachedInvestigations(
      [...scope, "investigations"],
      buildMetricTrendPrefix(scope),
    );

    const insightMatches = q
      ? mergeInsightMatches(
          listMatchingInsights(cachedInsights, q, MATCH_LIMIT),
          this.remoteInsights(),
          MATCH_LIMIT,
        )
      : [];
    const investigationMatches = q
      ? listMatchingInvestigations(cachedInvestigations, q, MATCH_LIMIT)
      : [];

    const navItems: PaletteItem[] = [
      {
        id: "nav:overview",
        group: "Pages" as const,
        label: "Overview",
        detail: "Pass rate, open insights and monitoring",
        icon: "home",
        run: () => this.go("/"),
      },
      {
        id: "nav:insights",
        group: "Pages" as const,
        label: "Insights",
        detail: "All insights",
        icon: "lightbulb",
        run: () => this.go("/insights"),
      },
      ...(viewer
        ? []
        : [
            {
              id: "nav:chat",
              group: "Pages" as const,
              label: "Chat",
              detail: "Ask AQuA",
              icon: "chat",
              run: () => this.go("/c"),
            },
          ]),
      {
        id: "nav:investigations",
        group: "Pages" as const,
        label: "Investigations",
        detail: "All investigations",
        icon: "science",
        run: () => this.go("/investigations"),
      },
      ...(viewer
        ? []
        : [
            {
              id: "nav:config",
              group: "Pages" as const,
              label: "Configuration",
              detail: "Goal, schedule and telemetry",
              icon: "settings",
              run: () => this.go("/config"),
            },
          ]),
    ].filter((item) =>
      !lowerQ
        ? true
        : item.label.toLowerCase().includes(lowerQ) ||
          (item.detail?.toLowerCase().includes(lowerQ) ?? false),
    );

    const buildInsightItem = (insight: InsightView): PaletteItem => ({
      id: `insight:${insight.insight_id}`,
      group: "Insights",
      // Plain text, as the names of the row actions: the dialog does not
      // render Markdown, so its marks would be printed.
      label:
        stripMarkdownForSummary(insight.refined_label || insight.label || "", {
          inline: true,
        }) || insight.insight_id,
      detail: describeInsightState(insight),
      icon: "lightbulb",
      run: () => this.go(["/insights", insight.insight_id]),
    });
    // An investigation has the name the tables give it: its window and its
    // short ID. One without a window has its ID alone.
    const buildInvestigationItem = (
      inv: InvestigationListItem,
    ): PaletteItem => {
      const window = formatWindow(inv.window_start, inv.window_end, {
        dueAt: inv.due_at,
      });
      const short = shortenId(inv.investigation_id);
      return {
        id: `investigation:${inv.investigation_id}`,
        group: "Investigations",
        ...(window === ABSENT_WINDOW
          ? { label: `Investigation ${short}` }
          : { label: window, code: short }),
        detail: deriveInvestigationStatus(inv).label,
        icon: "science",
        run: () => this.go(["/investigations", inv.investigation_id]),
      };
    };

    const results: PaletteItem[] = [
      ...insightMatches.map(buildInsightItem),
      ...investigationMatches.map(buildInvestigationItem),
    ];

    const foundInsight = this.lookedUpInsight();
    if (
      foundInsight &&
      !results.some((r) => r.id === `insight:${foundInsight.insight_id}`)
    ) {
      results.push(buildInsightItem(foundInsight));
    }

    const foundInv = this.lookedUpInvestigation();
    if (
      foundInv &&
      !results.some(
        (r) => r.id === `investigation:${foundInv.investigation_id}`,
      )
    ) {
      results.push(buildInvestigationItem(foundInv));
    }

    // Offer direct "Open by ID" jump actions for ID-like queries unless the ID
    // has already resolved to an insight or investigation or returned 404.
    if (isIdQuery(q)) {
      const matchedInsightById =
        foundInsight !== null ||
        insightMatches.some(
          (ins) =>
            ins.insight_id.toLowerCase() === lowerQ ||
            ins.insight_id.toLowerCase().startsWith(lowerQ),
        );
      const matchedInvestigationById =
        foundInv !== null ||
        investigationMatches.some(
          (inv) =>
            inv.investigation_id.toLowerCase() === lowerQ ||
            inv.investigation_id.toLowerCase().startsWith(lowerQ),
        );

      if (
        !matchedInsightById &&
        !matchedInvestigationById &&
        !this.insightLookupNotFound()
      ) {
        results.push({
          id: `open-id:insight:${q}`,
          group: "Insights",
          label: `Open insight ${q}`,
          detail: "Open by ID",
          icon: "arrow_forward",
          run: () => this.go(["/insights", q]),
        });
      }
      if (
        !matchedInvestigationById &&
        !matchedInsightById &&
        !this.investigationLookupNotFound()
      ) {
        results.push({
          id: `open-id:investigation:${q}`,
          group: "Investigations",
          label: `Open investigation ${q}`,
          detail: "Open by ID",
          icon: "arrow_forward",
          run: () => this.go(["/investigations", q]),
        });
      }
    }

    // One kind after the other, in the order of the groups: the places of
    // the arrow keys are the places on the screen.
    const all = [...results, ...navItems];
    return GROUP_ORDER.flatMap((name) =>
      all.filter((item) => item.group === name),
    );
  });

  /** The results under the name of their kind. */
  readonly groups = computed<readonly PaletteGroup[]>(() => {
    const query = this.query().trim();
    const entries = this.items().map(
      (item, index): PaletteEntry => ({
        item,
        index,
        parts: splitMatch(item.label, query),
      }),
    );
    return GROUP_ORDER.map((name) => ({
      name,
      entries: entries.filter((entry) => entry.item.group === name),
    })).filter((group) => group.entries.length > 0);
  });

  /** The sentence of a search without a result names the search. */
  readonly emptyText = computed(() => {
    const query = this.query().trim();
    return query
      ? `No page, insight or investigation matches "${query}".`
      : "No page, insight or investigation matches.";
  });

  /** The end of the footer: the search that runs, or the count. A dialog
   *  without a row says both in its body, so the footer is silent. */
  readonly footerNote = computed(() => {
    const count = this.items().length;
    if (count === 0) return "";
    if (this.searching()) return "Searching…";
    return `${count} ${count === 1 ? "result" : "results"}`;
  });

  readonly clampedActiveIndex = computed(() => {
    const len = this.items().length;
    if (len === 0) return -1;
    const raw = this.activeIndex();
    return Math.min(Math.max(0, raw), len - 1);
  });

  readonly activeOptionId = computed(() => {
    const idx = this.clampedActiveIndex();
    return idx >= 0 ? this.buildOptionDomId(idx) : null;
  });

  readonly liveStatus = computed(() => {
    if (this.searching()) return "Searching…";
    const list = this.items();
    if (list.length === 0) return this.emptyText();
    const active = list[this.clampedActiveIndex()];
    const countLabel = `${list.length} ${list.length === 1 ? "result" : "results"}`;
    return active ? `${countLabel}. ${active.label}` : countLabel;
  });

  buildOptionDomId(index: number): string {
    return `aqua-palette-option-${index}`;
  }

  buildGroupDomId(name: PaletteGroupName): string {
    return `aqua-palette-group-${name.toLowerCase()}`;
  }

  onQueryChange(next: string): void {
    this.query.set(next);
    this.activeIndex.set(0);
  }

  @HostListener("keydown", ["$event"])
  onKeydown(event: KeyboardEvent): void {
    // The arrows pick a candidate of the IME, and Enter commits it.
    if (isImeComposing(event)) return;
    const list = this.items();
    if (event.key === "ArrowDown") {
      event.preventDefault();
      if (list.length > 0) {
        this.activeIndex.set((this.clampedActiveIndex() + 1) % list.length);
        this.scrollActiveIntoView();
      }
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      if (list.length > 0) {
        this.activeIndex.set(
          (this.clampedActiveIndex() - 1 + list.length) % list.length,
        );
        this.scrollActiveIntoView();
      }
    } else if (event.key === "Enter") {
      const target = list[this.clampedActiveIndex()];
      if (target) {
        event.preventDefault();
        target.run();
      }
    }
  }

  selectItem(event: Event, item: PaletteItem): void {
    event.preventDefault();
    item.run();
  }

  private scrollActiveIntoView(): void {
    queueMicrotask(() => {
      const id = this.activeOptionId();
      if (!id) return;
      const option = this.hostRef.nativeElement.querySelector<HTMLElement>(
        `#${id}`,
      );
      if (!option) return;
      // The first row brings the name of its group with it, so a list that
      // wraps to its start shows that start whole.
      if (this.clampedActiveIndex() === 0) {
        option.closest<HTMLElement>(".results")?.scrollTo?.({ top: 0 });
        return;
      }
      option.scrollIntoView?.({ block: "nearest" });
    });
  }

  private go(target: string | readonly string[]): void {
    const commands = typeof target === "string" ? [target] : [...target];
    this.dialogRef.close();
    void this.router.navigateByUrl(
      this.router
        .createUrlTree(commands, {
          queryParams: this.agentContext.agentQueryParams(),
        })
        .toString(),
    );
  }

  private collectCachedInsights(prefix: readonly unknown[]): InsightView[] {
    const byId = new Map<string, InsightView>();
    for (const page of this.cache.listByPrefix<InsightsPage>(prefix)) {
      for (const insight of page?.insights ?? []) {
        if (!byId.has(insight.insight_id)) {
          byId.set(insight.insight_id, insight);
        }
      }
    }
    return [...byId.values()];
  }

  private collectCachedInvestigations(
    ...prefixes: readonly (readonly unknown[])[]
  ): InvestigationListItem[] {
    const byId = new Map<string, InvestigationListItem>();
    // The newest investigations are stored as a list; a page of the table
    // and a metric trend as an object that holds its rows.
    for (const prefix of prefixes) {
      for (const entry of this.cache.listByPrefix<
        InvestigationListItem[] | InvestigationsPage
      >(prefix)) {
        const list = Array.isArray(entry) ? entry : entry?.investigations;
        if (!Array.isArray(list)) continue;
        for (const inv of list) {
          if (!byId.has(inv.investigation_id)) {
            byId.set(inv.investigation_id, inv);
          }
        }
      }
    }
    return [...byId.values()];
  }

  private async runRemoteSearch(q: string, token: number): Promise<void> {
    const agentKey = this.agentContext.agentKey();
    try {
      const page = await this.api.getInsights(agentKey, {
        query: q,
        pageSize: MATCH_LIMIT,
        orderBy: "impact",
      });
      if (token !== this.searchToken) return;
      this.remoteInsights.set(page.insights ?? []);
    } catch {
      // Ignore remote search error; cached & nav results stay available.
    }

    if (isIdQuery(q) && token === this.searchToken) {
      const [insResult, invResult] = await Promise.allSettled([
        this.api.getInsight(agentKey, q),
        this.api.getInvestigation(agentKey, q),
      ]);
      if (token !== this.searchToken) return;
      if (insResult.status === "fulfilled" && insResult.value?.insight) {
        this.lookedUpInsight.set(insResult.value.insight);
      } else if (
        insResult.status === "rejected" &&
        insResult.reason instanceof HttpError &&
        insResult.reason.status === 404
      ) {
        this.insightLookupNotFound.set(true);
      }
      if (invResult.status === "fulfilled" && invResult.value?.investigation) {
        const inv = invResult.value.investigation;
        this.lookedUpInvestigation.set({
          investigation_id: inv.investigation_id,
          observed_agent_key: inv.observed_agent_key,
          created_at: inv.created_at,
          window_start: inv.window_start ?? null,
          window_end: inv.window_end ?? null,
          due_at: inv.due_at ?? null,
          finished_at: inv.finished_at ?? null,
          status: inv.status,
          elapsed_seconds: inv.elapsed_seconds ?? null,
          metrics_passed: inv.metrics_passed ?? 0,
          metrics_failed: inv.metrics_failed ?? 0,
          metrics_errored: inv.metrics_errored ?? 0,
          counters: inv.counters,
          progress: inv.progress,
          error: inv.error ?? null,
        });
      } else if (
        invResult.status === "rejected" &&
        invResult.reason instanceof HttpError &&
        invResult.reason.status === 404
      ) {
        this.investigationLookupNotFound.set(true);
      }
    }

    if (token === this.searchToken) {
      this.searching.set(false);
    }
  }
}
