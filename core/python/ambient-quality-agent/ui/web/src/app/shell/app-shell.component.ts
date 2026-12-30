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

import { A11yModule } from "@angular/cdk/a11y";
import { BreakpointObserver } from "@angular/cdk/layout";
import { DOCUMENT, NgTemplateOutlet } from "@angular/common";
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  ElementRef,
  effect,
  HostListener,
  Injector,
  inject,
  signal,
  untracked,
  viewChild,
} from "@angular/core";
import { takeUntilDestroyed, toSignal } from "@angular/core/rxjs-interop";
import { MatButtonModule } from "@angular/material/button";
import { MatDialog, MatDialogModule } from "@angular/material/dialog";
import { MatDividerModule } from "@angular/material/divider";
import { MatIconModule } from "@angular/material/icon";
import { MatMenuModule } from "@angular/material/menu";
import { MatToolbarModule } from "@angular/material/toolbar";
import { MatTooltipModule } from "@angular/material/tooltip";
import {
  ActivatedRoute,
  NavigationEnd,
  Router,
  RouterLink,
  RouterOutlet,
} from "@angular/router";
import { filter, map } from "rxjs";
import { type AppConfig, AquaHttpService } from "../api/aqua-http";
import { AgentContext, type ThemeChoice } from "../data/agent-context";
import { ChatContextsService } from "../data/chat-contexts.service";
import { QueryCache } from "../data/query-cache";
import {
  type AgentsResponse,
  type AmbientHealth,
  buildAgentScope,
  type EffectiveConfigResponse,
  type InvestigationListItem,
} from "../lib/aqua-types";
import { isImeComposing } from "../lib/ime";
import {
  hasSettledInvestigation,
  listInFlightInvestigations,
  SETTLED_INVESTIGATION_KEYS,
} from "../lib/investigation-state";
import { forgetLastChat } from "../lib/last-chat";
import { RunInvestigationButtonComponent } from "../shared/run-investigation-button.component";
import { ScrollHoldDirective } from "../shared/scroll-hold.directive";
import { AgentSelectorComponent } from "./agent-selector.component";
import { CommandPaletteDialogComponent } from "./command-palette-dialog.component";
import { RailChatsComponent } from "./rail-chats.component";
import { TourService } from "./tour.service";
import { TourOverlayComponent } from "./tour-overlay.component";
import { WelcomeDialogComponent } from "./welcome-dialog.component";

interface NavDestination {
  readonly label: string;
  readonly route: string;
  readonly icon: string;
  readonly hideInViewer?: boolean;
}

const RAIL_STORAGE_KEY = "aqua.rail.expanded";

/**
 * Reads the rail state the user last chose with the toggle.
 *
 * @returns True for expanded, false for collapsed, null when nothing is
 *     stored or storage is unavailable.
 */
function readStoredRailChoice(): boolean | null {
  try {
    const stored = window.localStorage.getItem(RAIL_STORAGE_KEY);
    return stored === "1" ? true : stored === "0" ? false : null;
  } catch {
    return null;
  }
}

/**
 * The destination of the rail a page belongs to. A page under a destination
 * belongs to it ("/insights/ins-1" to "/insights"), with one exception: a
 * trajectory that was opened from an insight (`?insight=` in its address)
 * belongs to Insights, where its back link leads, although its address is
 * under an investigation.
 *
 * @param url - The address of the page, with its query.
 * @param routes - The routes of the destinations.
 * @returns The route of the destination, or null when the page is under
 *   none.
 */
export function resolveActiveDestination(
  url: string,
  routes: readonly string[],
): string | null {
  const [rawPath = "", query = ""] = (url.split("#")[0] ?? "").split("?");
  const path = rawPath.replace(/\/+$/, "") || "/";
  if (
    /^\/investigations\/[^/]+\/trajectories\/.+$/.test(path) &&
    new URLSearchParams(query).get("insight") &&
    routes.includes("/insights")
  ) {
    return "/insights";
  }
  return (
    routes.find((route) =>
      route === "/"
        ? path === "/"
        : path === route || path.startsWith(`${route}/`),
    ) ?? null
  );
}

const NAV_ITEMS: readonly NavDestination[] = [
  { label: "Overview", route: "/", icon: "home" },
  { label: "Insights", route: "/insights", icon: "lightbulb" },
  { label: "Investigations", route: "/investigations", icon: "science" },
  {
    label: "Configuration",
    route: "/config",
    icon: "settings",
    hideInViewer: true,
  },
];

function extractUrlPath(url: string): string {
  const [rawPath = ""] = (url.split("#")[0] ?? "").split("?");
  return rawPath.replace(/\/+$/, "") || "/";
}

function extractChatIdFromUrl(url: string): string | null {
  const [, query = ""] = (url.split("#")[0] ?? "").split("?");
  const id = new URLSearchParams(query).get("id")?.trim();
  return id || null;
}

@Component({
  selector: "aqua-shell",
  imports: [
    A11yModule,
    AgentSelectorComponent,
    MatButtonModule,
    MatDialogModule,
    MatDividerModule,
    MatIconModule,
    MatMenuModule,
    MatToolbarModule,
    MatTooltipModule,
    NgTemplateOutlet,
    RailChatsComponent,
    RouterLink,
    RouterOutlet,
    RunInvestigationButtonComponent,
    ScrollHoldDirective,
    TourOverlayComponent,
  ],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="shell-root">
      <a
        class="skip-link"
        href="#main-content"
        (click)="focusMain($event)"
      >
        Skip to main content
      </a>

      @if (!isMobile()) {
        <nav
          class="nav-rail"
          [class.nav-rail-expanded]="railShown()"
          [attr.inert]="drawerOpen() ? '' : null"
          aria-label="Primary navigation"
        >
          <ng-container
            [ngTemplateOutlet]="railContent"
            [ngTemplateOutletContext]="{
              expanded: railShown(),
              drawer: false,
            }"
          />
        </nav>
      }

      <div class="shell-column">
        @if (isMobile()) {
          <header
            class="topbar-header"
            [attr.inert]="drawerOpen() ? '' : null"
          >
            <mat-toolbar class="topbar">
              <div class="topbar-left">
                <button
                  #menuBtn
                  type="button"
                  mat-icon-button
                  aria-label="Open navigation"
                  matTooltip="Open navigation"
                  [attr.aria-expanded]="drawerOpen()"
                  (click)="toggleDrawer()"
                >
                  <mat-icon svgIcon="menu" aria-hidden="true" />
                </button>

                <a
                  class="wordmark"
                  [routerLink]="['/']"
                  [queryParams]="agentQueryParams()"
                >
                  AQuA
                </a>

                <aqua-agent-selector
                  class="agent-picker"
                  [fallbackName]="fallbackAgentName()"
                  [verdict]="health()?.verdict"
                  [healthReason]="health()?.reason"
                />
              </div>

              <div class="topbar-right">
                <aqua-run-investigation-button [compact]="true" />

                <button
                  #moreTrigger
                  type="button"
                  mat-icon-button
                  aria-label="More actions"
                  matTooltip="More actions"
                  data-tour="tour-button"
                  [matMenuTriggerFor]="mobileOverflowMenu"
                >
                  <mat-icon svgIcon="more_vert" aria-hidden="true" />
                </button>

                <mat-menu #mobileOverflowMenu="matMenu">
                  @if (isDemoData()) {
                    <button type="button" mat-menu-item disabled>
                      <mat-icon svgIcon="info" aria-hidden="true" />
                      <span>Demo data</span>
                    </button>
                    <mat-divider />
                  }
                  <button
                    type="button"
                    mat-menu-item
                    (click)="openCommandPalette()"
                  >
                    <mat-icon svgIcon="search" aria-hidden="true" />
                    <span>Search</span>
                  </button>
                  <button
                    type="button"
                    mat-menu-item
                    [matMenuTriggerFor]="appearanceMenu"
                  >
                    <mat-icon
                      [svgIcon]="
                        resolvedTheme() === 'dark' ? 'dark_mode' : 'light_mode'
                      "
                      aria-hidden="true"
                    />
                    <span>Appearance</span>
                  </button>
                  <button type="button" mat-menu-item (click)="startTour()">
                    <mat-icon svgIcon="explore" aria-hidden="true" />
                    <span>Take the tour</span>
                  </button>
                  <button type="button" mat-menu-item (click)="openWelcome()">
                    <mat-icon svgIcon="help" aria-hidden="true" />
                    <span>About AQuA</span>
                  </button>
                  @if (feedbackUrl(); as url) {
                    <a
                      mat-menu-item
                      [href]="url"
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      <mat-icon svgIcon="feedback" aria-hidden="true" />
                      <span>Send feedback</span>
                    </a>
                  }
                </mat-menu>
              </div>
            </mat-toolbar>
          </header>
        }

        <div
          class="shell-body"
          [attr.inert]="drawerOpen() ? '' : null"
        >
          <main
            #mainEl
            id="main-content"
            class="shell-main"
            tabindex="-1"
          >
            <!-- The page. When it gets shorter, the document keeps the
                 height the scroll position needs (aquaScrollHold). -->
            <div aquaScrollHold>
              <router-outlet />
            </div>
          </main>
        </div>
      </div>

      @if (drawerOpen()) {
        <div
          class="drawer-backdrop"
          animate.leave="drawer-backdrop-leave"
          aria-hidden="true"
          (click)="closeDrawer()"
        ></div>
        <div
          class="mobile-drawer"
          animate.leave="mobile-drawer-leave"
          role="dialog"
          aria-modal="true"
          aria-label="Navigation"
          cdkTrapFocus
          [cdkTrapFocusAutoCapture]="true"
          (keydown.escape)="onDrawerEscape($event)"
        >
          <nav class="drawer-rail" aria-label="Primary navigation">
            <ng-container
              [ngTemplateOutlet]="railContent"
              [ngTemplateOutletContext]="{ expanded: true, drawer: true }"
            />
          </nav>
        </div>
      }

      <mat-menu #helpMenu="matMenu">
        <button type="button" mat-menu-item (click)="startTour()">
          <mat-icon svgIcon="explore" aria-hidden="true" />
          <span>Take the tour</span>
        </button>
        <button type="button" mat-menu-item (click)="openWelcome()">
          <mat-icon svgIcon="help" aria-hidden="true" />
          <span>About AQuA</span>
        </button>
        @if (feedbackUrl(); as url) {
          <a
            mat-menu-item
            [href]="url"
            target="_blank"
            rel="noopener noreferrer"
          >
            <mat-icon svgIcon="feedback" aria-hidden="true" />
            <span>Send feedback</span>
          </a>
        }
      </mat-menu>

      <mat-menu #appearanceMenu="matMenu">
        <button
          type="button"
          mat-menu-item
          role="menuitemradio"
          [attr.aria-checked]="themeChoice() === 'light'"
          (click)="setTheme('light')"
        >
          <mat-icon
            [svgIcon]="themeChoice() === 'light' ? 'check' : 'light_mode'"
            aria-hidden="true"
          />
          <span>Light theme</span>
        </button>
        <button
          type="button"
          mat-menu-item
          role="menuitemradio"
          [attr.aria-checked]="themeChoice() === 'dark'"
          (click)="setTheme('dark')"
        >
          <mat-icon
            [svgIcon]="themeChoice() === 'dark' ? 'check' : 'dark_mode'"
            aria-hidden="true"
          />
          <span>Dark theme</span>
        </button>
        <button
          type="button"
          mat-menu-item
          role="menuitemradio"
          [attr.aria-checked]="themeChoice() === 'system'"
          (click)="setTheme('system')"
        >
          <mat-icon
            [svgIcon]="themeChoice() === 'system' ? 'check' : 'tune'"
            aria-hidden="true"
          />
          <span>System theme</span>
        </button>
      </mat-menu>

      <span class="aqua-sr-only" role="status" aria-live="polite">
        {{ liveAnnouncement() }}
      </span>
      <aqua-tour-overlay />
    </div>

    <!-- The rail's content, drawn in the rail and in the modal drawer. On a
         phone the top bar holds the agent, the search and the secondary
         actions, so the drawer there lists the destinations only. -->
    <ng-template #railContent let-expanded="expanded" let-drawer="drawer">
      <div class="rail-header" [class.rail-header-collapsed]="!expanded">
        @if (expanded) {
          <a
            class="rail-brand"
            [routerLink]="['/']"
            [queryParams]="agentQueryParams()"
            (click)="closeDrawer()"
          >
            <span class="rail-brand-icon">
              <img
                class="rail-brand-mark"
                src="/favicon.svg"
                alt=""
                width="24"
                height="24"
              />
            </span>
            <span class="rail-brand-name">AQuA</span>
          </a>
        } @else {
          <span class="rail-brand-icon" aria-hidden="true">
            <img
              class="rail-brand-mark"
              src="/favicon.svg"
              alt=""
              width="24"
              height="24"
            />
          </span>
        }
        @if (drawer) {
          <button
            type="button"
            mat-icon-button
            aria-label="Close navigation"
            matTooltip="Close navigation"
            (click)="closeDrawer()"
          >
            <mat-icon svgIcon="close" aria-hidden="true" />
          </button>
        } @else {
          <button
            #railToggle
            type="button"
            mat-icon-button
            class="rail-toggle"
            [attr.aria-label]="
              expanded ? 'Collapse navigation' : 'Expand navigation'
            "
            [attr.aria-expanded]="isNarrow() ? drawerOpen() : expanded"
            [matTooltip]="
              expanded ? 'Collapse navigation' : 'Expand navigation'
            "
            [matTooltipPosition]="expanded ? 'below' : 'right'"
            (click)="toggleRail()"
          >
            <!-- One panel glyph, expanded and collapsed: the tooltip and
                 the accessible name say what the button does. -->
            <mat-icon svgIcon="panel_left" aria-hidden="true" />
          </button>
        }
      </div>

      <div class="rail-list" [class.rail-list-collapsed]="!expanded">
        @if (!(drawer && isMobile())) {
          <div class="rail-block">
            <button
              #searchBtn
              type="button"
              matButton
              class="aqua-rail-row"
              [class.aqua-rail-row-collapsed]="!expanded"
              aria-label="Search"
              aria-keyshortcuts="Control+K Meta+K"
              matTooltip="Search (Ctrl+K)"
              [matTooltipDisabled]="expanded"
              matTooltipPosition="right"
              (click)="openCommandPalette()"
            >
              <span class="aqua-rail-row-inner">
                <mat-icon
                  class="aqua-rail-row-icon"
                  svgIcon="search"
                  aria-hidden="true"
                />
                <span
                  class="aqua-rail-row-label"
                  [class.aqua-sr-only]="!expanded"
                >
                  Search
                </span>
                @if (expanded) {
                  <span class="aqua-rail-row-hint" aria-hidden="true">
                    Ctrl+K
                  </span>
                }
              </span>
            </button>
          </div>
        }
        <div class="rail-destinations">
          @for (item of navItems(); track item.route) {
            <a
              class="aqua-rail-row"
              [class.aqua-rail-row-collapsed]="!expanded"
              [routerLink]="[item.route]"
              [queryParams]="agentQueryParams()"
              [class.aqua-rail-row-active]="item.route === activeRoute()"
              [attr.aria-current]="item.route === activeRoute() ? 'page' : null"
              [matTooltip]="item.label"
              [matTooltipDisabled]="expanded"
              matTooltipPosition="right"
              (click)="closeDrawer()"
            >
              <span class="aqua-rail-row-inner">
                <mat-icon
                  class="aqua-rail-row-icon"
                  [svgIcon]="item.icon"
                  aria-hidden="true"
                />
                <span
                  class="aqua-rail-row-label"
                  [class.aqua-sr-only]="!expanded"
                >
                  {{ item.label }}
                </span>
              </span>
            </a>
          }
        </div>
        @if (!viewerMode()) {
          <aqua-rail-chats
            [expanded]="expanded"
            [chats]="chatContexts.agentChats()"
            [onChatRoute]="onChatRoute()"
            [activeContextId]="activeChatContextId()"
            [agentKey]="agentContext.agentKey()"
            [loading]="chatContexts.chatsQuery.loading()"
            [error]="chatContexts.chatsQuery.error()"
            (newChat)="startNewChatFromRail()"
            (chatSelected)="closeDrawer()"
            (retry)="chatContexts.refresh()"
          />
        }
      </div>

      @if (!(drawer && isMobile())) {
        @if (isDemoData()) {
          <div
            class="rail-note"
            [class.rail-note-collapsed]="!expanded"
            matTooltip="Demo data"
            [matTooltipDisabled]="expanded"
            matTooltipPosition="right"
          >
            <mat-icon
              class="rail-note-icon"
              svgIcon="info"
              aria-hidden="true"
            />
            <span class="rail-note-label" [class.aqua-sr-only]="!expanded">
              Demo data
            </span>
          </div>
        }
        <div class="rail-footer" [class.rail-footer-collapsed]="!expanded">
          <aqua-agent-selector
            class="rail-identity"
            layout="profile"
            [collapsed]="!expanded"
            [fallbackName]="fallbackAgentName()"
            [verdict]="health()?.verdict"
            [healthReason]="health()?.reason"
          />
          <div class="rail-footer-actions">
            <button
              type="button"
              mat-icon-button
              aria-label="Appearance settings"
              matTooltip="Appearance settings"
              [matTooltipPosition]="expanded ? 'above' : 'right'"
              [matMenuTriggerFor]="appearanceMenu"
            >
              <mat-icon
                [svgIcon]="
                  resolvedTheme() === 'dark' ? 'dark_mode' : 'light_mode'
                "
                aria-hidden="true"
              />
            </button>
            <button
              #helpTrigger
              type="button"
              mat-icon-button
              aria-label="Help and feedback"
              matTooltip="Help and feedback"
              data-tour="tour-button"
              [matTooltipPosition]="expanded ? 'above' : 'right'"
              [matMenuTriggerFor]="helpMenu"
            >
              <mat-icon svgIcon="help" aria-hidden="true" />
            </button>
          </div>
        </div>
      }
    </ng-template>
  `,
  styles: `
    .shell-root {
      display: flex;
      min-height: 100dvh;
      background-color: var(--app-canvas-surface);
      color: var(--mat-sys-on-surface);
    }

    .skip-link {
      position: fixed;
      top: var(--app-space-s);
      left: var(--app-space-s);
      z-index: 1000;
      padding: var(--app-space-s) var(--app-space-l);
      border-radius: var(--mat-sys-corner-full);
      background-color: var(--mat-sys-surface-bright);
      color: var(--mat-sys-on-surface);
      box-shadow: var(--mat-sys-level2);
      text-decoration: none;
      font-size: var(--mat-sys-body-medium-size);
      font-weight: var(--mat-sys-title-small-weight);
      transform: translateY(-200%);
    }

    .skip-link:focus-visible {
      transform: translateY(0);
    }

    /* Phone top bar: it stays in view and holds the menu button, the brand,
       the agent, the run action and an overflow menu. */
    .topbar-header {
      position: sticky;
      top: 0;
      z-index: 20;
    }

    .topbar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: var(--app-space-xs);
      padding: 0 var(--app-space-s);
      background-color: var(--app-canvas-surface);
    }

    .topbar-left,
    .topbar-right {
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
      min-width: 0;
    }

    /* Clips a long agent name. The padding, cancelled by the margin, keeps
       room inside the clip for a focus ring around the wordmark or picker. */
    .topbar-left {
      flex: 1 1 auto;
      overflow: hidden;
      padding: var(--app-space-xs);
      margin: calc(var(--app-space-xs) * -1);
    }

    .topbar-right {
      flex-shrink: 0;
    }

    .wordmark {
      flex-shrink: 0;
      font-family: var(--app-font-display);
      font-size: var(--mat-sys-headline-small-size);
      line-height: var(--mat-sys-headline-small-line-height);
      font-weight: var(--mat-sys-headline-small-weight);
      font-variation-settings: var(--app-axes-headline-s);
      color: var(--mat-sys-on-surface);
      text-decoration: none;
      padding-right: var(--app-space-xs);
      border-radius: var(--mat-sys-corner-extra-small);
    }

    .agent-picker {
      min-width: 0;
      max-width: 100%;
    }

    .shell-column {
      display: flex;
      flex-direction: column;
      flex: 1 1 auto;
      min-width: 0;
    }

    .shell-body {
      display: flex;
      flex: 1 1 auto;
      min-width: 0;
    }

    /* Navigation rail. Sizes, surfaces and parts are the design system's
       navigation rail: full viewport height, 8px padding, transparent while
       collapsed, on the bright surface while expanded, no border and no
       shadow in either state. From the top it holds the header (brand and
       toggle), the list (search, destinations) and the footer (observed
       agent, secondary actions). */
    .nav-rail {
      position: sticky;
      top: 0;
      align-self: flex-start;
      box-sizing: border-box;
      width: 52px;
      height: 100dvh;
      flex-shrink: 0;
      padding: var(--app-space-s);
      display: flex;
      flex-direction: column;
      align-items: stretch;
      gap: 0;
      background-color: transparent;
    }

    /* The rail changes width in one step under reduced motion. */
    @media (prefers-reduced-motion: no-preference) {
      .nav-rail {
        transition:
          width var(--app-duration-standard) var(--app-easing-standard),
          background-color var(--app-duration-standard)
            var(--app-easing-standard);
      }
    }

    .nav-rail-expanded {
      width: 288px;
      background-color: var(--mat-sys-surface-bright);
    }

    /* Header: the brand (mark and name) and the toggle. Collapsed, the mark
       stands alone and the toggle is stacked over it; the toggle shows when
       the header is hovered or the toggle has keyboard focus. It is hidden
       with opacity, so it stays in the tab order. */
    .rail-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-shrink: 0;
      height: 40px;
    }

    .rail-brand {
      display: flex;
      align-items: center;
      min-width: 0;
      overflow: hidden;
      border-radius: var(--mat-sys-corner-extra-small);
      color: var(--mat-sys-on-surface);
      text-decoration: none;
    }

    /* The mark sits in a box as wide as the toggle, so it is centered on the
       column of the row icons under it. */
    .rail-brand-icon {
      display: flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
      width: var(--app-icon-button-small-size);
      height: var(--app-icon-button-small-size);
    }

    .rail-brand-mark {
      display: block;
      width: var(--app-icon-l-size);
      height: var(--app-icon-l-size);
    }

    .rail-brand-name {
      min-width: 0;
      margin-inline-start: var(--app-space-s);
      padding-inline-end: var(--app-space-xs);
      font-size: var(--mat-sys-body-large-size);
      line-height: var(--mat-sys-body-large-line-height);
      font-weight: var(--mat-sys-body-large-weight);
      font-variation-settings: var(--app-axes-body-l);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .rail-toggle {
      flex-shrink: 0;
    }

    .rail-header-collapsed {
      position: relative;
      width: var(--app-icon-button-small-size);
    }

    .rail-header-collapsed .rail-toggle {
      position: absolute;
      inset-inline-start: 0;
      top: 50%;
      transform: translateY(-50%);
      opacity: 0;
    }

    .rail-header-collapsed:hover .rail-brand-icon,
    .rail-header-collapsed:has(:focus-visible) .rail-brand-icon {
      opacity: 0;
    }

    .rail-header-collapsed:hover .rail-toggle,
    .rail-header-collapsed:has(:focus-visible) .rail-toggle {
      opacity: 1;
    }

    /* A collapse by click can leave the pointer over the header for a frame.
       The swap waits 100ms under the pointer, so the toggle does not flash;
       keyboard focus swaps at once. */
    .rail-header-collapsed:hover:not(:has(:focus-visible)) .rail-toggle {
      animation: shell-hold-hidden 100ms step-end;
    }

    .rail-header-collapsed:hover:not(:has(:focus-visible)) .rail-brand-icon {
      animation: shell-hold-shown 100ms step-end;
    }

    @keyframes shell-hold-hidden {
      from {
        opacity: 0;
      }
    }

    @keyframes shell-hold-shown {
      from {
        opacity: 1;
      }
    }

    /* The list starts 12px under the header. */
    .rail-list {
      display: flex;
      flex-direction: column;
      flex: 1 1 auto;
      min-height: 0;
      padding-top: var(--app-space-m);
      padding-bottom: var(--app-space-m);
      overflow: hidden auto;
    }

    /* Centers the 32px collapsed rows under the 36px toggle. */
    .rail-list-collapsed {
      padding-inline-start: var(--app-space-xxs);
    }

    /* The search stands apart from the destinations after it. */
    .rail-block {
      flex-shrink: 0;
      padding-bottom: var(--app-space-m);
    }

    /* Destinations stay pinned above the scrollable chat list. */
    .rail-destinations {
      display: flex;
      flex-direction: column;
      flex-shrink: 0;
    }

    /* A note on the data, on a line of its own above the footer. It has a
       row's parts (8px padding, 20px icon, 8px gap, label), so it lines up
       with the list above it. It is not a control. */
    .rail-note {
      position: relative;
      box-sizing: border-box;
      display: flex;
      align-items: center;
      gap: var(--app-space-s);
      flex-shrink: 0;
      min-width: 0;
      height: 32px;
      margin-bottom: var(--app-space-xs);
      padding: 0 var(--app-space-s);
      color: var(--mat-sys-on-surface-variant);
    }

    /* Centers the 32px box under the collapsed rows. */
    .rail-note-collapsed {
      justify-content: center;
      width: 32px;
      margin-inline-start: var(--app-space-xxs);
      padding: 0;
    }

    .rail-note-icon {
      flex-shrink: 0;
      width: var(--app-icon-m-size);
      height: var(--app-icon-m-size);
    }

    .rail-note-label {
      min-width: 0;
      font-size: var(--mat-sys-body-small-size);
      line-height: var(--mat-sys-body-small-line-height);
      font-weight: var(--mat-sys-body-small-weight);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* Footer: the observed agent at the start, the secondary actions at the
       end. Collapsed, the actions stack above the agent's avatar. */
    .rail-footer {
      display: flex;
      align-items: center;
      flex-shrink: 0;
      width: 100%;
      min-width: 0;
      height: 40px;
    }

    .rail-footer-actions {
      display: flex;
      align-items: center;
      gap: var(--app-space-xxs);
      flex-shrink: 0;
      margin-inline-start: auto;
    }

    /* Start-aligned, so the stack stays under the rows while the rail
       changes width. */
    .rail-footer-collapsed {
      flex-direction: column-reverse;
      align-items: flex-start;
      gap: var(--app-space-xs);
      height: auto;
    }

    /* Centers the 40px avatar circle on the 36px buttons above it. */
    .rail-footer-collapsed .rail-identity {
      margin-inline-start: calc(var(--app-space-xxs) * -1);
    }

    .rail-footer-collapsed .rail-footer-actions {
      flex-direction: column;
      gap: var(--app-space-xs);
      margin-inline-start: 0;
    }

    .shell-main {
      flex: 1 1 auto;
      min-width: 0;
      padding: var(--app-space-l) var(--app-space-xxl) var(--app-space-xxxl);
      background-color: var(--app-canvas-surface);
      outline: none;
    }

    .drawer-backdrop {
      position: fixed;
      inset: 0;
      z-index: 90;
      width: 100%;
      height: 100%;
      border-radius: var(--mat-sys-corner-none);
      background-color: var(--mat-sys-scrim);
      opacity: 0.32;
      animation: aqua-motion-backdrop-in var(--app-motion-duration-fast)
        var(--app-motion-easing-standard) both;
    }

    /* The modal drawer is the expanded rail shown as an overlay. */
    .mobile-drawer {
      position: fixed;
      top: 0;
      left: 0;
      bottom: 0;
      z-index: 100;
      box-sizing: border-box;
      width: min(288px, 84vw);
      background-color: var(--mat-sys-surface-bright);
      box-shadow: var(--mat-sys-level2);
      padding: var(--app-space-s);
      display: flex;
      flex-direction: column;
      gap: 0;
    }

    .drawer-rail {
      display: flex;
      flex-direction: column;
      flex: 1 1 auto;
      min-height: 0;
    }

    /* The drawer slides in, and slides back out while the scrim fades. Under
       reduced motion it does not slide: it fades with the scrim, as a dialog
       does. While they leave, both ignore the pointer so the page under
       them is usable at once. */
    .mobile-drawer-leave {
      pointer-events: none;
    }

    @media (prefers-reduced-motion: no-preference) {
      .mobile-drawer {
        animation: aqua-motion-drawer-in var(--app-duration-standard)
          var(--app-easing-standard) both;
      }

      .mobile-drawer-leave {
        animation: aqua-motion-drawer-out var(--app-duration-standard)
          var(--app-easing-standard) both;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .mobile-drawer {
        animation: aqua-motion-fade-in var(--app-motion-duration-fast)
          var(--app-motion-easing-standard) both;
      }

      .mobile-drawer-leave {
        animation: aqua-motion-fade-out var(--app-motion-duration-fast)
          var(--app-motion-easing-exit) both;
      }
    }

    .drawer-backdrop-leave {
      pointer-events: none;
      animation: aqua-motion-backdrop-out var(--app-motion-duration-fast)
        var(--app-motion-easing-exit) both;
    }

    @media (max-width: 599px) {
      .shell-main {
        padding: var(--app-space-l);
      }
    }
  `,
})
export class AppShellComponent {
  private readonly breakpoints = inject(BreakpointObserver);
  private readonly dialog = inject(MatDialog);
  private readonly tour = inject(TourService);
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  readonly agentContext = inject(AgentContext);
  readonly chatContexts = inject(ChatContextsService);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly destroyRef = inject(DestroyRef);
  private readonly doc = inject(DOCUMENT);
  private readonly injector = inject(Injector);

  private readonly mainEl = viewChild<ElementRef<HTMLElement>>("mainEl");
  private readonly menuBtn = viewChild<unknown, ElementRef<HTMLButtonElement>>(
    "menuBtn",
    { read: ElementRef },
  );
  private readonly railToggle = viewChild<
    unknown,
    ElementRef<HTMLButtonElement>
  >("railToggle", { read: ElementRef });
  private readonly searchBtn = viewChild<
    unknown,
    ElementRef<HTMLButtonElement>
  >("searchBtn", { read: ElementRef });
  private readonly helpTrigger = viewChild<
    unknown,
    ElementRef<HTMLButtonElement>
  >("helpTrigger", { read: ElementRef });
  private readonly moreTrigger = viewChild<
    unknown,
    ElementRef<HTMLButtonElement>
  >("moreTrigger", { read: ElementRef });

  /** The address after the last navigation. */
  private readonly currentUrl = toSignal(
    this.router.events.pipe(
      filter((e): e is NavigationEnd => e instanceof NavigationEnd),
      map((event) => event.urlAfterRedirects),
    ),
    { initialValue: this.router.url },
  );

  /** The route of the destination the rail marks as the current page. */
  readonly activeRoute = computed(() =>
    resolveActiveDestination(
      this.currentUrl(),
      NAV_ITEMS.map((item) => item.route),
    ),
  );

  /** True while the reader is on the chat page (`/c` or `/c/:id`). */
  readonly onChatRoute = computed(() => {
    const path = extractUrlPath(this.currentUrl());
    return path === "/c" || path.startsWith("/c/");
  });

  /** Context ID highlighted in the rail's chat list while on `/c`. */
  readonly activeChatContextId = computed<string | null>(() => {
    if (!this.onChatRoute()) return null;
    const url = this.currentUrl();
    const fromQuery = extractChatIdFromUrl(url);
    if (fromQuery) return fromQuery;
    const path = extractUrlPath(url);
    if (path.startsWith("/c/")) {
      return decodeURIComponent(path.slice(3)) || null;
    }
    return this.chatContexts.liveContextId();
  });

  readonly isMobile = signal(false);
  // Under 800px the expanded rail would leave too little room for the page,
  // so the rail stays an icon strip and its toggle opens the modal drawer.
  readonly isNarrow = signal(false);
  // The rail starts expanded in a window of 1344px or more and as an icon
  // strip in a smaller one. A choice made with the toggle replaces that.
  private readonly isCompactWindow = signal(false);
  private readonly railChoice = signal(readStoredRailChoice());
  readonly railExpanded = computed(
    () => this.railChoice() ?? !this.isCompactWindow(),
  );
  readonly railShown = computed(() => this.railExpanded() && !this.isNarrow());
  readonly drawerOpen = signal(false);
  readonly liveAnnouncement = signal("");
  readonly viewerMode = this.agentContext.viewerMode;
  readonly themeChoice = this.agentContext.theme;
  readonly resolvedTheme = this.agentContext.resolvedTheme;

  private readonly agentsQuery = this.cache.watch<AgentsResponse>(
    () => ["aqua", "agents"],
    () => this.api.getAgents(),
    { staleTime: 5 * 60_000 },
  );

  private readonly appConfigQuery = this.cache.watch<AppConfig>(
    () => ["aqua", "app-config"],
    () => this.api.getAppConfig(),
    { staleTime: 60 * 60_000 },
  );

  readonly feedbackUrl = computed<string | null>(() => {
    const raw = this.appConfigQuery.data()?.feedbackUrl?.trim();
    if (!raw) return null;
    return /^https?:\/\//i.test(raw) ? raw : null;
  });

  readonly navItems = computed(() =>
    this.agentContext.viewerMode()
      ? NAV_ITEMS.filter((item) => !item.hideInViewer)
      : NAV_ITEMS,
  );

  readonly agentQueryParams = computed(() =>
    this.agentContext.agentQueryParams(),
  );

  private readonly healthRef = this.cache.watch<AmbientHealth>(
    () => [...buildAgentScope(this.agentContext.agentKey()), "health"],
    () => this.api.getHealth(this.agentContext.agentKey()),
    { staleTime: 15_000 },
  );

  private readonly investigationsRef = this.cache.watch<
    InvestigationListItem[]
  >(
    () => [...buildAgentScope(this.agentContext.agentKey()), "investigations"],
    () => this.api.getInvestigations(this.agentContext.agentKey()),
  );

  private readonly configRef = this.cache.watch<EffectiveConfigResponse>(
    () => [
      ...buildAgentScope(this.agentContext.agentKey()),
      "effective-config",
    ],
    () => this.api.getConfig(this.agentContext.agentKey()),
    {
      staleTime: 5 * 60_000,
      enabled: () => !this.agentContext.viewerMode(),
    },
  );

  readonly health = this.healthRef.data;
  readonly investigations = this.investigationsRef.data;
  readonly isDemoData = computed(() => this.configRef.data()?.demo === true);

  readonly fallbackAgentName = computed(() => {
    const inv = this.investigations()?.[0];
    if (inv?.observed_agent_key) return inv.observed_agent_key;
    const configured = this.configRef.data()?.config?.["observed_agent_name"];
    return typeof configured === "string" ? configured : "";
  });

  private tourHandled = false;
  private lastRoutePath: string | null = null;
  private previousInFlight: ReadonlySet<string> = new Set();
  private trackedAgent: string | undefined;

  constructor() {
    this.breakpoints
      .observe([
        "(max-width: 599px)",
        "(max-width: 799px)",
        "(max-width: 1343px)",
      ])
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe((state) => {
        const mobile = state.breakpoints["(max-width: 599px)"] ?? false;
        const narrow =
          mobile || (state.breakpoints["(max-width: 799px)"] ?? false);
        const wasDrawerOpen = this.drawerOpen();
        this.isMobile.set(mobile);
        this.isNarrow.set(narrow);
        this.isCompactWindow.set(
          narrow || (state.breakpoints["(max-width: 1343px)"] ?? false),
        );
        if (!narrow && wasDrawerOpen) {
          this.drawerOpen.set(false);
          queueMicrotask(() => {
            this.mainEl()?.nativeElement.focus({ preventScroll: true });
          });
        }
      });

    // Lock body scrolling while the modal drawer is open.
    effect((onCleanup) => {
      if (!this.drawerOpen()) return;
      const body = this.doc.body;
      const prevOverflow = body.style.overflow;
      body.style.overflow = "hidden";
      onCleanup(() => {
        body.style.overflow = prevOverflow;
      });
    });

    // Move keyboard focus to `<main>` when navigating to a new route path.
    this.router.events
      .pipe(
        filter((e): e is NavigationEnd => e instanceof NavigationEnd),
        takeUntilDestroyed(this.destroyRef),
      )
      .subscribe((event) => {
        const nextPath = event.urlAfterRedirects.split("?")[0] ?? "/";
        if (this.lastRoutePath !== null && this.lastRoutePath !== nextPath) {
          this.drawerOpen.set(false);
          queueMicrotask(() => {
            this.mainEl()?.nativeElement.focus({ preventScroll: true });
          });
        }
        this.lastRoutePath = nextPath;
      });

    effect(() => {
      const data = this.agentsQuery.data();
      if (data?.agents) {
        this.agentContext.setAgents(data.agents, data.default_agent_key);
      }
    });

    // An agent picked in the drawer changes the page under it, so the drawer
    // closes to show the result.
    effect(() => {
      this.agentContext.agentKey();
      untracked(() => this.closeDrawer());
    });

    // When an in-flight investigation of the agent settles, the numbers it
    // feeds are stale on every page, so they are fetched again. Any
    // investigation that leaves the running set counts, also while another
    // one is still in flight.
    effect(() => {
      const agent = this.agentContext.agentKey();
      const inFlight = new Set(
        listInFlightInvestigations(this.investigations()).map(
          (item) => item.investigation_id,
        ),
      );
      const previous = this.previousInFlight;
      this.previousInFlight = inFlight;
      if (agent !== this.trackedAgent) {
        this.trackedAgent = agent;
        return;
      }
      if (hasSettledInvestigation(previous, inFlight)) {
        const scope = buildAgentScope(agent);
        for (const suffix of SETTLED_INVESTIGATION_KEYS) {
          this.cache.invalidatePrefix([...scope, suffix]);
        }
      }
    });

    effect((onCleanup) => {
      const key = this.agentContext.agentKey();
      this.cache.prefetchForAgent(key);
      const stopPolling = this.cache.watchActiveInvestigations(key);
      onCleanup(() => stopPolling());
    });

    this.route.queryParamMap
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe((params) => {
        if (!this.tourHandled && params.has("tour")) {
          this.tourHandled = true;
          this.tour.start();
          void this.router.navigate([], {
            queryParams: { tour: null },
            queryParamsHandling: "merge",
            replaceUrl: true,
            scroll: "manual",
          });
        }
      });
  }

  @HostListener("window:keydown", ["$event"])
  onWindowKeydown(event: KeyboardEvent): void {
    if (event.key === "Escape" && this.drawerOpen() && !isImeComposing(event)) {
      event.preventDefault();
      this.closeDrawer();
      return;
    }
    if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
      event.preventDefault();
      this.openCommandPalette();
    }
  }

  onDrawerEscape(event: Event): void {
    if (!isImeComposing(event)) this.closeDrawer();
  }

  focusMain(event: Event): void {
    event.preventDefault();
    this.mainEl()?.nativeElement.focus();
  }

  toggleRail(): void {
    if (this.isNarrow()) {
      this.toggleDrawer();
      return;
    }
    const next = !this.railExpanded();
    this.railChoice.set(next);
    try {
      window.localStorage.setItem(RAIL_STORAGE_KEY, next ? "1" : "0");
    } catch {
      // Ignore unavailable storage (e.g. sandboxed viewer frames).
    }
  }

  toggleDrawer(): void {
    if (this.drawerOpen()) {
      this.closeDrawer();
    } else {
      this.drawerOpen.set(true);
    }
  }

  closeDrawer(): void {
    const wasOpen = this.drawerOpen();
    this.drawerOpen.set(false);
    if (wasOpen) {
      // The control that opened the drawer is inert until the next render.
      afterNextRender(
        () =>
          (
            this.menuBtn()?.nativeElement ?? this.railToggle()?.nativeElement
          )?.focus(),
        { injector: this.injector },
      );
    }
  }

  setTheme(choice: ThemeChoice): void {
    this.agentContext.setTheme(choice);
    const label =
      choice === "light"
        ? "Light theme selected"
        : choice === "dark"
          ? "Dark theme selected"
          : "System theme selected";
    this.liveAnnouncement.set(label);
  }

  startNewChatFromRail(): void {
    this.closeDrawer();
    forgetLastChat(this.agentContext.agentKey());
    this.chatContexts.requestNewChat();
    void this.router.navigate(["/c"], {
      queryParams: this.agentContext.agentQueryParams({ new: "1" }),
    });
  }

  openCommandPalette(): void {
    const existing = this.dialog.openDialogs.find(
      (d) => d.componentInstance instanceof CommandPaletteDialogComponent,
    );
    if (existing) {
      existing.close();
      return;
    }
    // A control inside the drawer is gone once the drawer closes, so focus
    // returns to the fallback target.
    const fromDrawer = this.drawerOpen();
    this.drawerOpen.set(false);
    const priorFocus =
      !fromDrawer &&
      this.doc.activeElement instanceof HTMLElement &&
      this.doc.activeElement !== this.doc.body
        ? this.doc.activeElement
        : null;
    const fallbackTarget =
      this.searchBtn()?.nativeElement ??
      this.moreTrigger()?.nativeElement ??
      this.mainEl()?.nativeElement;
    const ref = this.dialog.open(CommandPaletteDialogComponent, {
      ariaLabel: "Search",
      panelClass: "aqua-palette-dialog",
      position: { top: "12vh" },
      maxWidth: "95vw",
      autoFocus: "first-tabbable",
      restoreFocus: priorFocus ?? fallbackTarget ?? true,
    });
    ref
      .afterClosed()
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe(() => {
        queueMicrotask(() => {
          const active = this.doc.activeElement;
          if (active && active !== this.doc.body) return;
          if (priorFocus?.isConnected) {
            priorFocus.focus();
            return;
          }
          const fallback =
            this.searchBtn()?.nativeElement ??
            this.moreTrigger()?.nativeElement ??
            this.mainEl()?.nativeElement;
          fallback?.focus();
        });
      });
  }

  startTour(): void {
    this.drawerOpen.set(false);
    this.tour.start();
  }

  openWelcome(): void {
    if (
      this.dialog.openDialogs.some(
        (d) => d.componentInstance instanceof WelcomeDialogComponent,
      )
    ) {
      return;
    }
    this.drawerOpen.set(false);
    const ref = this.dialog.open(WelcomeDialogComponent, {
      width: "min(620px, calc(100vw - 32px))",
      maxWidth: "calc(100vw - 32px)",
      autoFocus: "dialog",
      restoreFocus: true,
    });
    ref
      .afterClosed()
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe(() => {
        queueMicrotask(() => {
          if (this.doc.activeElement !== this.doc.body) return;
          const trigger = this.isMobile()
            ? this.moreTrigger()?.nativeElement
            : this.helpTrigger()?.nativeElement;
          trigger?.focus();
        });
      });
  }
}
