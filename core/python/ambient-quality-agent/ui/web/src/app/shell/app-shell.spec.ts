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
import { TestbedHarnessEnvironment } from "@angular/cdk/testing/testbed";
import { provideHttpClient } from "@angular/common/http";
import {
  HttpTestingController,
  provideHttpClientTesting,
} from "@angular/common/http/testing";
import { Component } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatDialog } from "@angular/material/dialog";
import { MatMenuHarness } from "@angular/material/menu/testing";
import { provideRouter, Router } from "@angular/router";
import { BehaviorSubject } from "rxjs";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { APP_ROUTES } from "../app.routes";
import { AgentContext } from "../data/agent-context";
import { QueryCache } from "../data/query-cache";
import { buildInvestigation } from "../lib/__fixtures__/investigations";
import { buildAgentScope } from "../lib/aqua-types";
import { IME_KEY_CODE } from "../lib/ime";
import { SETTLED_INVESTIGATION_KEYS } from "../lib/investigation-state";
import { provideAquaIcons } from "../shared/icon-registry";
import {
  AppShellComponent,
  resolveActiveDestination,
} from "./app-shell.component";
import { TourService } from "./tour.service";

@Component({ template: "<p>Stub</p>" })
class StubRouteComponent {}

describe("AppShellComponent", () => {
  let httpMock: HttpTestingController;

  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
      ],
    });
    httpMock = TestBed.inject(HttpTestingController);
  });

  afterEach(() => {
    for (const meta of document.querySelectorAll('meta[name="aqua-viewer"]')) {
      meta.remove();
    }
    window.localStorage.clear();
  });

  it("renders the rail with its brand, search, 4 destinations, chats section, and a footer with the observed agent, a skip link, and a radio theme menu", async () => {
    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();
    await Promise.resolve();

    for (const req of httpMock.match(() => true)) {
      if (req.request.url === "/api/agents") {
        req.flush({
          agents: [
            {
              agent_key: "demo-agent",
              agent_name: "Demo Agent",
              project_id: null,
              default: true,
            },
          ],
          default_agent_key: "demo-agent",
        });
      } else if (req.request.url === "/api/config") {
        req.flush({
          demo: true,
          config: { observed_agent_name: "Demo Agent" },
        });
      } else if (req.request.url === "/api/health") {
        req.flush({
          verdict: "watching",
          reason: "Loop healthy",
          schedule: "0 * * * *",
          max_age_hours: 2,
          last_scheduled_finish: null,
          last_investigation: null,
          open_findings: 0,
          worst_finding: null,
        });
      } else if (req.request.url.startsWith("/api/investigations")) {
        req.flush({ investigations: [] });
      } else if (req.request.url.startsWith("/api/insights")) {
        req.flush({ insights: [], total: 0 });
      } else if (req.request.url.startsWith("/api/stats")) {
        req.flush({ stats: {} });
      } else if (req.request.url.startsWith("/api/daily")) {
        req.flush({ days: [] });
      } else if (req.request.url.startsWith("/api/goal")) {
        req.flush({ goal: null, available: true });
      } else if (req.request.url.startsWith("/api/memories")) {
        req.flush({ memories: [], available: true });
      } else if (req.request.url.startsWith("/api/chats")) {
        req.flush({ contexts: [] });
      } else if (req.request.url === "/app-config.json") {
        req.flush({});
      }
    }

    await Promise.resolve();
    await Promise.resolve();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain("AQuA");

    // Skip link points to main#main-content.
    const skip = el.querySelector("a.skip-link") as HTMLAnchorElement;
    const main = el.querySelector("main#main-content") as HTMLElement;
    expect(skip?.getAttribute("href")).toBe("#main-content");
    expect(main?.getAttribute("tabindex")).toBe("-1");

    // In a wide window the rail starts expanded and holds the brand,
    // search, 4 destinations, the unified chats section, and the footer.
    // Nothing stands between the window's top edge and the page: the phone's
    // top bar is absent, and the run action belongs to the pages.
    expect(el.querySelector(".topbar")).toBeNull();
    expect(el.querySelector(".shell-column > header")).toBeNull();
    expect(el.querySelector("aqua-run-investigation-button")).toBeNull();
    const rail = el.querySelector('nav[aria-label="Primary navigation"]');
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(true);
    const navLinks = Array.from(
      el.querySelectorAll(
        'nav[aria-label="Primary navigation"] .rail-destinations a.aqua-rail-row',
      ),
    ).map((a) => a.textContent?.trim());
    expect(navLinks).toEqual([
      "Overview",
      "Insights",
      "Investigations",
      "Configuration",
    ]);
    expect(rail?.querySelector("aqua-rail-chats")).not.toBeNull();
    expect(rail?.textContent).toContain("New chat");
    expect(el.textContent).not.toContain("Recent investigations");
    expect(el.textContent).not.toContain("Top insights");
    // The brand is the mark and the name, as one link to the overview.
    const brand = el.querySelector(".rail-header a.rail-brand");
    expect(brand?.textContent?.trim()).toBe("AQuA");
    expect(
      brand?.querySelector("img.rail-brand-mark")?.getAttribute("src"),
    ).toBe("/favicon.svg");
    expect(rail?.querySelector('button[aria-label="Search"]')).not.toBeNull();
    expect(
      rail?.querySelector('button[aria-label="Help and feedback"]'),
    ).not.toBeNull();

    // The footer starts with the observed agent: its name over its health.
    // One agent is attached, so there is nothing to switch and the identity
    // is not a control. The note on the data has a line of its own above.
    const identity = rail?.querySelector(
      '.rail-footer [data-testid="agent-identity"]',
    );
    expect(identity?.tagName).toBe("DIV");
    expect(identity?.querySelector(".profile-headline")?.textContent).toBe(
      "Demo Agent",
    );
    expect(
      identity?.querySelector(".profile-supporting")?.textContent,
    ).toContain("Watching");
    expect(rail?.querySelector(".rail-note")?.textContent?.trim()).toBe(
      "Demo data",
    );

    // The toggle collapses the rail to icons and stores the choice.
    const toggleBtn = el.querySelector(
      'button[aria-label="Collapse navigation"]',
    ) as HTMLButtonElement;
    expect(toggleBtn).not.toBeNull();
    expect(toggleBtn.getAttribute("aria-expanded")).toBe("true");
    // The toggle has one panel glyph, the one of the collapsed rail and of
    // the chat list.
    expect(
      Array.from(toggleBtn.querySelectorAll("mat-icon")).map((icon) =>
        icon.getAttribute("data-mat-icon-name"),
      ),
    ).toEqual(["panel_left"]);
    toggleBtn.click();
    fixture.detectChanges();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(false);
    // Collapsed, it has the opening glyph.
    expect(
      el
        .querySelector('button[aria-label="Expand navigation"] mat-icon')
        ?.getAttribute("data-mat-icon-name"),
    ).toBe("panel_left");
    // Collapsed, the mark stands alone: no brand link and no name, and the
    // toggle stays in the header with it.
    expect(el.querySelector("a.rail-brand")).toBeNull();
    const collapsedHeader = el.querySelector(".rail-header-collapsed");
    expect(
      collapsedHeader?.querySelector("img.rail-brand-mark"),
    ).not.toBeNull();
    expect(
      collapsedHeader?.querySelector('button[aria-label="Expand navigation"]'),
    ).not.toBeNull();
    expect(window.localStorage.getItem("aqua.rail.expanded")).toBe("0");
    expect(
      el
        .querySelector('button[aria-label="Expand navigation"]')
        ?.getAttribute("aria-expanded"),
    ).toBe("false");
    // Collapsed rows keep their names for assistive technology, and so do
    // the agent and the note, which show an avatar and an icon.
    expect(rail?.querySelector('button[aria-label="Search"]')).not.toBeNull();
    expect(
      identity
        ?.querySelector(".profile-body")
        ?.classList.contains("aqua-sr-only"),
    ).toBe(true);
    expect(identity?.querySelector(".profile-headline")?.textContent).toBe(
      "Demo Agent",
    );
    expect(
      rail
        ?.querySelector(".rail-note-label")
        ?.classList.contains("aqua-sr-only"),
    ).toBe(true);
    expect(
      Array.from(
        rail?.querySelectorAll(".rail-destinations a.aqua-rail-row") ?? [],
      ).map((a) => a.textContent?.trim()),
    ).toEqual(navLinks);
    expect(
      rail
        ?.querySelector("aqua-rail-chats a.aqua-rail-row-collapsed")
        ?.textContent?.trim(),
    ).toBe("Chat");

    // Appearance menu uses radio menu items and announces theme selection.
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const appearanceMenu = await loader.getHarness(
      MatMenuHarness.with({ selector: '[aria-label="Appearance settings"]' }),
    );
    await appearanceMenu.open();
    const items = await appearanceMenu.getItems();
    expect(items.length).toBe(3);
    await items[1]?.click();
    fixture.detectChanges();
    expect(el.querySelector('[role="status"]')?.textContent?.trim()).toBe(
      "Dark theme selected",
    );
  });

  it("hides Chat and Configuration in viewer mode", () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);

    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const navLinks = Array.from(
      el.querySelectorAll(
        'nav[aria-label="Primary navigation"] a.aqua-rail-row',
      ),
    ).map((a) => a.textContent?.trim());
    expect(navLinks).toEqual(["Overview", "Insights", "Investigations"]);
    expect(el.querySelector("aqua-rail-chats")).toBeNull();
  });

  it("fetches the agent's numbers again when its last in-flight investigation settles", () => {
    const cache = TestBed.inject(QueryCache);
    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();

    const scope = buildAgentScope(TestBed.inject(AgentContext).agentKey());
    const startedAt = new Date().toISOString();
    const run = (status: string) => ({
      investigation_id: "inv-live",
      observed_agent_key: "demo-agent",
      created_at: startedAt,
      finished_at: status === "done" ? startedAt : null,
      status,
      elapsed_seconds: status === "done" ? 60 : null,
      metrics_passed: 10,
      metrics_failed: 0,
      metrics_errored: 0,
      error: null,
    });
    cache.setData([...scope, "investigations"], [run("running")]);
    fixture.detectChanges();
    const invalidateSpy = vi.spyOn(cache, "invalidatePrefix");

    cache.setData([...scope, "investigations"], [run("done")]);
    fixture.detectChanges();

    const prefixes = invalidateSpy.mock.calls.map((c) => c[0]);
    for (const suffix of ["stats", "daily", "insights", "health"]) {
      expect(prefixes).toContainEqual([...scope, suffix]);
    }
  });

  it("fetches the agent's numbers again when one of two in-flight investigations settles", () => {
    const cache = TestBed.inject(QueryCache);
    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();

    const scope = buildAgentScope(TestBed.inject(AgentContext).agentKey());
    const startedAt = new Date().toISOString();
    const running = (id: string) =>
      buildInvestigation({
        investigation_id: id,
        created_at: startedAt,
        finished_at: null,
        status: "running",
        elapsed_seconds: null,
      });
    cache.setData(
      [...scope, "investigations"],
      [running("inv-first"), running("inv-second")],
    );
    fixture.detectChanges();
    const invalidateSpy = vi.spyOn(cache, "invalidatePrefix");

    // A poll that changes nothing reads nothing again.
    cache.setData(
      [...scope, "investigations"],
      [running("inv-first"), running("inv-second")],
    );
    fixture.detectChanges();
    expect(invalidateSpy).not.toHaveBeenCalled();

    // The first one is done; the second one still runs.
    cache.setData(
      [...scope, "investigations"],
      [
        buildInvestigation({
          investigation_id: "inv-first",
          created_at: startedAt,
          finished_at: startedAt,
        }),
        running("inv-second"),
      ],
    );
    fixture.detectChanges();

    expect(SETTLED_INVESTIGATION_KEYS).toHaveLength(6);
    expect(invalidateSpy.mock.calls.map((call) => call[0])).toEqual(
      SETTLED_INVESTIGATION_KEYS.map((suffix) => [...scope, suffix]),
    );
  });

  it("defines distinct page titles and a real NotFound route in APP_ROUTES", () => {
    const shellChildren = APP_ROUTES[0]?.children ?? [];
    expect(shellChildren.length).toBeGreaterThan(5);
    for (const child of shellChildren) {
      expect(typeof child.title).toBe("string");
      expect(String(child.title)).toContain("AQuA");
    }
    const wildcard = shellChildren.find((r) => r.path === "**");
    expect(wildcard).toBeDefined();
    expect(wildcard?.redirectTo).toBeUndefined();
    expect(typeof wildcard?.loadComponent).toBe("function");
  });

  it("opens and closes the modal mobile drawer cleanly on Escape and backdrop click without throwing", async () => {
    const bpSubject = new BehaviorSubject({
      matches: true,
      breakpoints: { "(max-width: 599px)": true },
    });
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        {
          provide: BreakpointObserver,
          useValue: { observe: () => bpSubject.asObservable() },
        },
      ],
    });

    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const menuBtn = host.querySelector(
      'button[aria-label="Open navigation"]',
    ) as HTMLButtonElement;
    expect(menuBtn).not.toBeNull();
    // A phone has the top bar and no context row.
    expect(host.querySelector("header.context-header")).toBeNull();
    const focusSpy = vi.spyOn(menuBtn, "focus");

    menuBtn.click();
    fixture.detectChanges();

    const drawer = host.querySelector(
      '.mobile-drawer[role="dialog"]',
    ) as HTMLElement;
    expect(drawer).not.toBeNull();
    expect(drawer.getAttribute("aria-modal")).toBe("true");
    expect(host.querySelector(".topbar-header")?.hasAttribute("inert")).toBe(
      true,
    );
    expect(host.querySelector(".shell-body")?.hasAttribute("inert")).toBe(true);
    expect(document.body.style.overflow).toBe("hidden");

    // Closing via Escape must not throw and must restore focus to menu button.
    fixture.componentInstance.onWindowKeydown(
      new KeyboardEvent("keydown", { key: "Escape" }),
    );
    fixture.detectChanges();
    await Promise.resolve();

    expect(host.querySelector('.mobile-drawer[role="dialog"]')).toBeNull();
    expect(document.body.style.overflow).toBe("");
    expect(focusSpy).toHaveBeenCalled();
    const callsAfterEscape = focusSpy.mock.calls.length;

    // Reopen and close via backdrop click.
    menuBtn.click();
    fixture.detectChanges();
    const backdrop = host.querySelector(".drawer-backdrop") as HTMLElement;
    expect(backdrop.tagName).toBe("DIV");
    backdrop.click();
    fixture.detectChanges();
    await Promise.resolve();

    expect(host.querySelector('.mobile-drawer[role="dialog"]')).toBeNull();
    expect(focusSpy.mock.calls.length).toBeGreaterThan(callsAfterEscape);
  });

  it("keeps the rail an icon strip under 800px and opens the modal drawer from its toggle", async () => {
    window.localStorage.setItem("aqua.rail.expanded", "1");
    const bpSubject = new BehaviorSubject<{
      matches: boolean;
      breakpoints: Record<string, boolean>;
    }>({
      matches: true,
      breakpoints: { "(max-width: 599px)": false, "(max-width: 799px)": true },
    });
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        {
          provide: BreakpointObserver,
          useValue: { observe: () => bpSubject.asObservable() },
        },
      ],
    });

    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // The stored "expanded" choice does not widen the rail at this width.
    // The phone's top bar is absent: the strip holds the shell controls.
    const rail = host.querySelector('nav[aria-label="Primary navigation"]');
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(false);
    expect(host.querySelector(".topbar")).toBeNull();
    expect(host.querySelector(".shell-column > header")).toBeNull();
    expect(rail?.querySelector('button[aria-label="Search"]')).not.toBeNull();

    const toggle = host.querySelector(
      'button[aria-label="Expand navigation"]',
    ) as HTMLButtonElement;
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    const focusSpy = vi.spyOn(toggle, "focus");
    toggle.click();
    fixture.detectChanges();

    // The drawer is the expanded rail: brand, search, destinations, footer.
    const drawer = host.querySelector('.mobile-drawer[role="dialog"]');
    expect(drawer).not.toBeNull();
    expect(drawer?.querySelector("a.rail-brand")).not.toBeNull();
    expect(
      drawer?.querySelector('button[aria-label="Close navigation"]'),
    ).not.toBeNull();
    expect(drawer?.querySelector('button[aria-label="Search"]')).not.toBeNull();
    expect(
      drawer?.querySelectorAll(".rail-destinations a.aqua-rail-row").length,
    ).toBe(4);
    expect(drawer?.querySelector("aqua-rail-chats")).not.toBeNull();
    expect(
      drawer?.querySelector('button[aria-label="Appearance settings"]'),
    ).not.toBeNull();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(false);
    expect(rail?.hasAttribute("inert")).toBe(true);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(window.localStorage.getItem("aqua.rail.expanded")).toBe("1");

    // The Escape that cancels an IME composition in the drawer's search field
    // leaves the drawer open, on its way through the drawer and the window.
    document.body.appendChild(host);
    for (const init of [{ isComposing: true }, { keyCode: IME_KEY_CODE }]) {
      drawer?.dispatchEvent(
        new KeyboardEvent("keydown", {
          key: "Escape",
          bubbles: true,
          ...init,
        }),
      );
      fixture.detectChanges();
      expect(
        host.querySelector('.mobile-drawer[role="dialog"]'),
      ).not.toBeNull();
    }

    fixture.componentInstance.onWindowKeydown(
      new KeyboardEvent("keydown", { key: "Escape" }),
    );
    fixture.detectChanges();
    await Promise.resolve();
    expect(host.querySelector('.mobile-drawer[role="dialog"]')).toBeNull();
    expect(rail?.hasAttribute("inert")).toBe(false);
    expect(focusSpy).toHaveBeenCalled();

    // With several agents the drawer's footer has the agent menu. An agent
    // picked there changes the page under the drawer, so the drawer closes.
    const agentContext = TestBed.inject(AgentContext);
    agentContext.setAgents(
      [
        {
          agent_key: "alpha",
          agent_name: "Alpha Agent",
          project_id: "proj-a",
          default: true,
        },
        {
          agent_key: "beta",
          agent_name: "Beta Agent",
          project_id: "proj-b",
          default: false,
        },
      ],
      "alpha",
    );
    toggle.click();
    fixture.detectChanges();
    expect(
      host.querySelector('.mobile-drawer [data-testid="agent-identity"]')
        ?.tagName,
    ).toBe("BUTTON");
    await agentContext.selectAgent("beta");
    fixture.detectChanges();
    expect(agentContext.agentKey()).toBe("beta");
    expect(host.querySelector('.mobile-drawer[role="dialog"]')).toBeNull();

    // From 800px the stored choice applies and the rail expands in place.
    bpSubject.next({
      matches: true,
      breakpoints: {
        "(max-width: 599px)": false,
        "(max-width: 799px)": false,
        "(max-width: 1343px)": true,
      },
    });
    fixture.detectChanges();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(true);
    window.localStorage.removeItem("aqua.rail.expanded");
  });

  it("starts the rail as an icon strip under 1344px and expanded from 1344px, until the toggle is used", () => {
    const bpSubject = new BehaviorSubject<{
      matches: boolean;
      breakpoints: Record<string, boolean>;
    }>({
      matches: true,
      breakpoints: {
        "(max-width: 599px)": false,
        "(max-width: 799px)": false,
        "(max-width: 1343px)": true,
      },
    });
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        {
          provide: BreakpointObserver,
          useValue: { observe: () => bpSubject.asObservable() },
        },
      ],
    });

    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    const rail = host.querySelector('nav[aria-label="Primary navigation"]');
    expect(window.localStorage.getItem("aqua.rail.expanded")).toBeNull();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(false);

    bpSubject.next({
      matches: false,
      breakpoints: {
        "(max-width: 599px)": false,
        "(max-width: 799px)": false,
        "(max-width: 1343px)": false,
      },
    });
    fixture.detectChanges();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(true);

    // A choice made with the toggle holds at every width from 800px.
    (
      host.querySelector(
        'button[aria-label="Collapse navigation"]',
      ) as HTMLButtonElement
    ).click();
    fixture.detectChanges();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(false);
    expect(window.localStorage.getItem("aqua.rail.expanded")).toBe("0");
    bpSubject.next({
      matches: true,
      breakpoints: {
        "(max-width: 599px)": false,
        "(max-width: 799px)": false,
        "(max-width: 1343px)": true,
      },
    });
    fixture.detectChanges();
    expect(rail?.classList.contains("nav-rail-expanded")).toBe(false);
  });

  it("keeps aria-current='page' on Overview with query params and on detail sub-routes", async () => {
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          { path: "", component: StubRouteComponent },
          { path: "insights", component: StubRouteComponent },
          { path: "insights/:id", component: StubRouteComponent },
          { path: "investigations", component: StubRouteComponent },
          { path: "investigations/:id", component: StubRouteComponent },
          {
            path: "investigations/:id/trajectories/:trajectoryId",
            component: StubRouteComponent,
          },
        ]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
      ],
    });

    const router = TestBed.inject(Router);
    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();

    await router.navigateByUrl("/?agent=travel_desk_agent");
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;
    const activeAtHome = Array.from(
      host.querySelectorAll('nav a[aria-current="page"]'),
    ).map((a) => a.textContent?.trim());
    expect(activeAtHome).toEqual(["Overview"]);

    await router.navigateByUrl("/insights");
    fixture.detectChanges();
    await router.navigateByUrl("/insights/ins-123");
    fixture.detectChanges();
    const activeAtInsightDetail = Array.from(
      host.querySelectorAll('nav a[aria-current="page"]'),
    ).map((a) => a.textContent?.trim());
    expect(activeAtInsightDetail).toEqual(["Insights"]);

    await router.navigateByUrl("/investigations/inv-456");
    fixture.detectChanges();
    const activeAtInvDetail = Array.from(
      host.querySelectorAll('nav a[aria-current="page"]'),
    ).map((a) => a.textContent?.trim());
    expect(activeAtInvDetail).toEqual(["Investigations"]);

    // A trajectory belongs to Investigations, and to Insights when it was
    // opened from an insight: its back link leads there.
    const readActive = async (url: string) => {
      await router.navigateByUrl(url);
      fixture.detectChanges();
      return Array.from(
        host.querySelectorAll('nav a[aria-current="page"]'),
      ).map((a) => a.textContent?.trim());
    };
    expect(
      await readActive("/investigations/inv-456/trajectories/t-1"),
    ).toEqual(["Investigations"]);
    expect(
      await readActive(
        "/investigations/inv-456/trajectories/t-1?agent=a&insight=ins-123",
      ),
    ).toEqual(["Insights"]);
    expect(
      host.querySelector("nav a.aqua-rail-row-active")?.textContent?.trim(),
    ).toBe("Insights");
  });

  it("resolves the destination of a page from its address", () => {
    const routes = ["/", "/insights", "/c", "/investigations", "/config"];
    const resolve = (url: string) => resolveActiveDestination(url, routes);
    expect(resolve("/")).toBe("/");
    expect(resolve("/?days=14")).toBe("/");
    expect(resolve("/insights/ins-1?agent=a")).toBe("/insights");
    expect(resolve("/c?id=ctx")).toBe("/c");
    expect(resolve("/config#schedule")).toBe("/config");
    // A route that only starts with the letters of a destination is not
    // under it.
    expect(resolve("/configuration")).toBeNull();
    expect(resolve("/dev/gallery")).toBeNull();
    expect(resolve("/investigations/i/trajectories/t")).toBe("/investigations");
    expect(resolve("/investigations/i/trajectories/t?insight=ins-1")).toBe(
      "/insights",
    );
    // The ID of a trajectory can hold slashes.
    expect(resolve("/investigations/i/trajectories/a/b?insight=ins-1")).toBe(
      "/insights",
    );
    // The parameter means nothing on another page.
    expect(resolve("/investigations/i?insight=ins-1")).toBe("/investigations");
    // A viewer without the Insights destination keeps the investigations.
    expect(
      resolveActiveDestination("/investigations/i/trajectories/t?insight=x", [
        "/",
        "/investigations",
      ]),
    ).toBe("/investigations");
  });

  it("passes accessible dialog labels and mobile inset widths when opening dialogs", async () => {
    const fixture = TestBed.createComponent(AppShellComponent);
    const dialog = fixture.debugElement.injector.get(MatDialog);
    const openSpy = vi.spyOn(dialog, "open");
    fixture.detectChanges();

    fixture.componentInstance.openCommandPalette();
    expect(openSpy).toHaveBeenCalledWith(
      expect.anything(),
      expect.objectContaining({ ariaLabel: "Search" }),
    );

    fixture.componentInstance.openWelcome();
    expect(openSpy).toHaveBeenCalledWith(
      expect.anything(),
      expect.objectContaining({ maxWidth: "calc(100vw - 32px)" }),
    );

    dialog.closeAll();
    await vi.waitFor(() => {
      expect(dialog.openDialogs.length).toBe(0);
    });
  });

  it("restores focus off document.body when the search dialog closes after opening from body", async () => {
    const fixture = TestBed.createComponent(AppShellComponent);
    const dialog = fixture.debugElement.injector.get(MatDialog);
    fixture.detectChanges();

    // Ensure focus starts on document.body (e.g. right after navigation + Ctrl+K).
    if (document.activeElement instanceof HTMLElement) {
      document.activeElement.blur();
    }
    expect(document.activeElement).toBe(document.body);

    fixture.componentInstance.openCommandPalette();
    fixture.detectChanges();
    dialog.closeAll();
    fixture.detectChanges();

    await vi.waitFor(() => {
      expect(dialog.openDialogs.length).toBe(0);
      expect(document.activeElement).not.toBe(document.body);
      expect(
        (document.activeElement as HTMLElement | null)?.getAttribute(
          "aria-label",
        ),
      ).toBe("Search");
    });
  });

  it("starts the guided tour from the ?tour query param and leaves WelcomeDialogComponent closed", async () => {
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([{ path: "", component: StubRouteComponent }]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
      ],
    });

    const router = TestBed.inject(Router);
    const tour = TestBed.inject(TourService);
    const dialog = TestBed.inject(MatDialog);
    const openSpy = vi.spyOn(dialog, "open");

    await router.navigateByUrl("/?tour=1");
    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();
    await Promise.resolve();

    expect(tour.isOpen()).toBe(true);
    expect(tour.stepIndex()).toBe(0);
    expect(openSpy).not.toHaveBeenCalled();

    tour.end();
  });

  it("lists Take the tour above About AQuA in the help menu and starts the tour when clicked", async () => {
    const fixture = TestBed.createComponent(AppShellComponent);
    const tour = TestBed.inject(TourService);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const helpBtn = host.querySelector(
      'button[aria-label="Help and feedback"]',
    );
    expect(helpBtn?.getAttribute("data-tour")).toBe("tour-button");

    const loader = TestbedHarnessEnvironment.loader(fixture);
    const helpMenu = await loader.getHarness(
      MatMenuHarness.with({ selector: '[aria-label="Help and feedback"]' }),
    );
    await helpMenu.open();
    const items = await helpMenu.getItems();
    const labels = await Promise.all(items.map((item) => item.getText()));
    expect(labels[0]).toContain("Take the tour");
    expect(labels[1]).toContain("About AQuA");

    await items[0]?.click();
    fixture.detectChanges();
    expect(tour.isOpen()).toBe(true);
    expect(tour.stepIndex()).toBe(0);

    tour.end();
  });

  it("lists Take the tour above About AQuA in the mobile overflow menu and starts the tour when clicked", async () => {
    const bpSubject = new BehaviorSubject({
      matches: true,
      breakpoints: { "(max-width: 599px)": true },
    });
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        provideAquaIcons(),
        {
          provide: BreakpointObserver,
          useValue: { observe: () => bpSubject.asObservable() },
        },
      ],
    });

    const fixture = TestBed.createComponent(AppShellComponent);
    const tour = TestBed.inject(TourService);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const moreBtn = host.querySelector('button[aria-label="More actions"]');
    expect(moreBtn?.getAttribute("data-tour")).toBe("tour-button");

    const loader = TestbedHarnessEnvironment.loader(fixture);
    const overflowMenu = await loader.getHarness(
      MatMenuHarness.with({ selector: '[aria-label="More actions"]' }),
    );
    await overflowMenu.open();
    const items = await overflowMenu.getItems();
    const labels = await Promise.all(items.map((item) => item.getText()));
    const tourIdx = labels.findIndex((text) => text.includes("Take the tour"));
    const aboutIdx = labels.findIndex((text) => text.includes("About AQuA"));
    expect(tourIdx).toBeGreaterThan(-1);
    expect(aboutIdx).toBe(tourIdx + 1);

    await items[tourIdx]?.click();
    fixture.detectChanges();
    expect(tour.isOpen()).toBe(true);
    expect(tour.stepIndex()).toBe(0);

    tour.end();
  });
});
