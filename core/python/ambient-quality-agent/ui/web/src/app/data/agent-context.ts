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

import { DOCUMENT } from "@angular/common";
import {
  computed,
  DestroyRef,
  Injectable,
  inject,
  signal,
} from "@angular/core";
import { takeUntilDestroyed } from "@angular/core/rxjs-interop";
import {
  ActivatedRoute,
  NavigationEnd,
  type Params,
  Router,
} from "@angular/router";
import { filter } from "rxjs";
import {
  AGENT_SEARCH_PARAM,
  type AgentKey,
  type AgentSelection,
  type AttachedAgent,
  parseAgentSearch,
} from "../lib/aqua-types";
import { isViewerMode } from "../lib/viewer-mode";

export type ThemeChoice = "light" | "dark" | "system";
export type ResolvedTheme = "light" | "dark";

const THEME_STORAGE_KEY = "aqua.theme";
const LEGACY_THEME_STORAGE_KEY = "lha.theme";
const DARK_QUERY = "(prefers-color-scheme: dark)";

/**
 * Resolves the destination path when switching agents from `pathname`.
 *
 * List pages stay on their list (clearing filters); detail pages return to
 * their list; chat starts a new chat.
 */
export function resolveAgentSwitchPath(
  pathname: string,
): "/" | "/insights" | "/investigations" | "/config" | "/c" {
  if (pathname.startsWith("/insights")) return "/insights";
  if (pathname.startsWith("/investigations")) return "/investigations";
  if (pathname.startsWith("/config")) return "/config";
  if (pathname === "/c" || pathname.startsWith("/c/")) return "/c";
  return "/";
}

function readStoredTheme(): ThemeChoice {
  try {
    const saved =
      window.localStorage.getItem(THEME_STORAGE_KEY) ??
      window.localStorage.getItem(LEGACY_THEME_STORAGE_KEY);
    if (saved === "light" || saved === "dark" || saved === "system") {
      return saved;
    }
  } catch {
    // Private mode or restricted storage.
  }
  return "system";
}

function readSystemDark(): boolean {
  try {
    return Boolean(window.matchMedia?.(DARK_QUERY).matches);
  } catch {
    return false;
  }
}

/**
 * Root signal store for the selected `?agent=`, viewer mode, and theme.
 */
@Injectable({ providedIn: "root" })
export class AgentContext {
  private readonly router = inject(Router, { optional: true });
  private readonly route = inject(ActivatedRoute, { optional: true });
  private readonly doc = inject(DOCUMENT);
  private readonly destroyRef = inject(DestroyRef);

  private readonly _agentKey = signal<AgentKey>(this.readInitialAgentKey());
  private readonly _agents = signal<AttachedAgent[]>([]);
  private readonly _defaultAgentKey = signal<AgentKey>(undefined);
  private readonly _viewerMode = signal<boolean>(isViewerMode());
  private readonly _theme = signal<ThemeChoice>(readStoredTheme());
  private readonly _systemDark = signal<boolean>(readSystemDark());

  readonly agentKey = this._agentKey.asReadonly();
  readonly agents = this._agents.asReadonly();
  readonly viewerMode = this._viewerMode.asReadonly();
  readonly theme = this._theme.asReadonly();

  readonly shownKey = computed<AgentKey>(
    () => this._agentKey() ?? this._defaultAgentKey(),
  );

  /** The name of the shown agent as the pages print it: the name of the
   *  attached agent, its key while the list of agents has no name for it,
   *  and an empty text before any agent is known. */
  readonly shownName = computed<string>(() => {
    const shownKey = this.shownKey();
    const active = this._agents().find((agent) => agent.agent_key === shownKey);
    return active?.agent_name || shownKey || "";
  });

  readonly selection = computed<AgentSelection>(() => ({
    selectedKey: this._agentKey(),
    shownKey: this.shownKey(),
    defaultKey: this._defaultAgentKey(),
    agents: this._agents(),
  }));

  readonly resolvedTheme = computed<ResolvedTheme>(() => {
    const choice = this._theme();
    if (choice === "dark") return "dark";
    if (choice === "light") return "light";
    return this._systemDark() ? "dark" : "light";
  });

  constructor() {
    this.syncAgentFromRouter();
    this.applyThemeToDocument(this._theme(), this.resolvedTheme());
    this.listenToSystemTheme();
  }

  /** Updates the attached agent roster from `/api/agents`. */
  setAgents(agents: AttachedAgent[], defaultKey?: string | null): void {
    this._agents.set(agents);
    this._defaultAgentKey.set(defaultKey ?? undefined);
  }

  /** Re-reads the `<meta name="aqua-viewer">` tag (primarily for tests). */
  refreshViewerMode(): void {
    this._viewerMode.set(isViewerMode());
  }

  /** Returns query params preserving the selected `?agent=` parameter. */
  agentQueryParams(extra?: Params): Params {
    const key = this._agentKey();
    const base: Params = key ? { [AGENT_SEARCH_PARAM]: key } : {};
    return extra ? { ...base, ...extra } : base;
  }

  /** Navigates to the agent-appropriate route for `nextAgentKey`. */
  selectAgent(nextAgentKey: string): Promise<boolean> {
    if (!this.router) return Promise.resolve(false);
    const currentPath = this.router.url.split("?")[0] ?? "/";
    const targetPath = resolveAgentSwitchPath(currentPath);
    const isDefault = nextAgentKey === this._defaultAgentKey();
    return this.router.navigate([targetPath], {
      queryParams: isDefault ? {} : { [AGENT_SEARCH_PARAM]: nextAgentKey },
    });
  }

  /** Sets and persists the appearance preference (`light` | `dark` | `system`). */
  setTheme(choice: ThemeChoice): void {
    this._theme.set(choice);
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, choice);
      window.localStorage.removeItem(LEGACY_THEME_STORAGE_KEY);
    } catch {
      // Storage unavailable.
    }
    this.applyThemeToDocument(choice, this.resolvedTheme());
  }

  private readInitialAgentKey(): AgentKey {
    try {
      const params = new URLSearchParams(window.location.search);
      const val = params.get(AGENT_SEARCH_PARAM);
      return val?.trim() ? val.trim() : undefined;
    } catch {
      return undefined;
    }
  }

  private syncAgentFromRouter(): void {
    this.route?.queryParams
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe((params) => {
        this._agentKey.set(parseAgentSearch(params));
      });

    this.router?.events
      .pipe(
        filter((e): e is NavigationEnd => e instanceof NavigationEnd),
        takeUntilDestroyed(this.destroyRef),
      )
      .subscribe((e) => {
        const tree = this.router?.parseUrl(e.urlAfterRedirects);
        if (tree) this._agentKey.set(parseAgentSearch(tree.queryParams));
      });
  }

  private listenToSystemTheme(): void {
    try {
      const mql = window.matchMedia?.(DARK_QUERY);
      if (!mql) return;
      const listener = (event: MediaQueryListEvent) => {
        this._systemDark.set(event.matches);
        this.applyThemeToDocument(this._theme(), this.resolvedTheme());
      };
      mql.addEventListener("change", listener);
      this.destroyRef.onDestroy(() =>
        mql.removeEventListener("change", listener),
      );
    } catch {
      // No matchMedia support.
    }
  }

  private applyThemeToDocument(
    choice: ThemeChoice,
    resolved: ResolvedTheme,
  ): void {
    const root = this.doc.documentElement;
    if (!root) return;
    if (choice === "light" || choice === "dark") {
      root.dataset["theme"] = choice;
    } else {
      delete root.dataset["theme"];
    }
    const isDark = resolved === "dark";
    root.classList.toggle("dark", isDark);
    const meta = this.doc.getElementById("aqua-theme-color");
    if (meta) {
      meta.setAttribute("content", isDark ? "#111111" : "#fcfbfa");
    }
  }
}
