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

import { Component } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import {
  provideRouter,
  RouteReuseStrategy,
  Router,
  RouterOutlet,
  UrlSegment,
} from "@angular/router";
import { describe, expect, it, vi } from "vitest";
import {
  APP_ROUTES,
  type ConfigDeactivateTarget,
  matchTrajectoryRoute,
  unsavedConfigGuard,
} from "./app.routes";
import { AgentRouteReuseStrategy } from "./data/agent-route-reuse.strategy";
import { ConfirmDialogService } from "./design/confirm-dialog.component";

@Component({
  selector: "aqua-test-host",
  imports: [RouterOutlet],
  template: `<router-outlet />`,
})
class TestHostComponent {}

@Component({
  selector: "aqua-test-config",
  template: `<p>config</p>`,
})
class FakeConfigComponent implements ConfigDeactivateTarget {
  static dirty = false;
  static dirtyNames: string[] = [];
  static focusCalls = 0;

  hasUnsavedChanges(): boolean {
    return FakeConfigComponent.dirty;
  }

  unsavedSectionNames(): readonly string[] {
    return FakeConfigComponent.dirtyNames;
  }

  focusFirstDirtySection(): void {
    FakeConfigComponent.focusCalls += 1;
  }
}

@Component({
  selector: "aqua-test-other",
  template: `<p>other</p>`,
})
class FakeOtherComponent {}

describe("matchTrajectoryRoute", () => {
  it('titles the page of a trajectory "Trajectory"', () => {
    const routes = APP_ROUTES.flatMap((route) => [
      route,
      ...(route.children ?? []),
    ]);
    const route = routes.find((r) => r.matcher === matchTrajectoryRoute);
    expect(route?.title).toBe("Trajectory · AQuA");
  });

  it("matches multi-segment trajectory paths without double-decoding percent sequences", () => {
    // Angular Router already decodes `%252F` in a URL segment to `%2F`.
    const result = matchTrajectoryRoute([
      new UrlSegment("investigations", {}),
      new UrlSegment("inv-1", {}),
      new UrlSegment("trajectories", {}),
      new UrlSegment("session%2F42", {}),
      new UrlSegment("turn 1", {}),
    ]);
    expect(result?.posParams?.["investigationId"]?.path).toBe("inv-1");
    expect(result?.posParams?.["trajectoryId"]?.path).toBe(
      "session%2F42/turn 1",
    );
  });

  it("rejects dot traversal segments", () => {
    expect(
      matchTrajectoryRoute([
        new UrlSegment("investigations", {}),
        new UrlSegment("inv-1", {}),
        new UrlSegment("trajectories", {}),
        new UrlSegment("..", {}),
        new UrlSegment("secret", {}),
      ]),
    ).toBeNull();
  });
});

describe("unsavedConfigGuard", () => {
  it("configures the /config route to re-run guards on query param changes", () => {
    const shellRoute = APP_ROUTES[0];
    const configRoute = shellRoute?.children?.find((r) => r.path === "config");
    expect(configRoute?.runGuardsAndResolvers).toBe(
      "paramsOrQueryParamsChange",
    );
    expect(configRoute?.canDeactivate).toContain(unsavedConfigGuard);
  });

  it("lets a link to a group of the same page pass without a prompt while edits are unsaved", async () => {
    FakeConfigComponent.dirty = true;
    FakeConfigComponent.dirtyNames = ["Developer goal"];
    const confirmSpy = vi.fn().mockResolvedValue(false);

    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          {
            path: "config",
            component: FakeConfigComponent,
            canDeactivate: [unsavedConfigGuard],
            runGuardsAndResolvers: "paramsOrQueryParamsChange",
            data: { agentScoped: true },
          },
        ]),
        { provide: RouteReuseStrategy, useClass: AgentRouteReuseStrategy },
        { provide: ConfirmDialogService, useValue: { confirm: confirmSpy } },
      ],
    });

    const fixture = TestBed.createComponent(TestHostComponent);
    const router = TestBed.inject(Router);
    await router.navigate(["/config"], { queryParams: { agent: "a1" } });
    fixture.detectChanges();

    // What a cell of the summary row does: same page, same agent, a fragment.
    const moved = await router.navigate([], {
      fragment: "knows",
      queryParamsHandling: "preserve",
    });
    expect(moved).toBe(true);
    expect(router.url).toBe("/config?agent=a1#knows");
    expect(confirmSpy).not.toHaveBeenCalled();
    FakeConfigComponent.dirty = false;
    FakeConfigComponent.dirtyNames = [];
  });

  it("prompts and blocks agent query-param switches when edits are unsaved", async () => {
    FakeConfigComponent.dirty = true;
    FakeConfigComponent.dirtyNames = [
      "Developer goal",
      "Investigation schedule",
    ];
    FakeConfigComponent.focusCalls = 0;

    const confirmSpy = vi.fn().mockResolvedValue(false);

    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          {
            path: "config",
            component: FakeConfigComponent,
            canDeactivate: [unsavedConfigGuard],
            runGuardsAndResolvers: "paramsOrQueryParamsChange",
            data: { agentScoped: true },
          },
          { path: "insights", component: FakeOtherComponent },
        ]),
        { provide: RouteReuseStrategy, useClass: AgentRouteReuseStrategy },
        { provide: ConfirmDialogService, useValue: { confirm: confirmSpy } },
      ],
    });

    const fixture = TestBed.createComponent(TestHostComponent);
    const router = TestBed.inject(Router);
    await router.navigate(["/config"]);
    fixture.detectChanges();

    // Switching ?agent= with unsaved edits must prompt and stay when cancelled.
    const stayed = await router.navigate(["/config"], {
      queryParams: { agent: "second_agent" },
    });
    expect(stayed).toBe(false);
    expect(router.url).toBe("/config");
    expect(confirmSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        heading: "Discard unsaved changes?",
        confirmLabel: "Switch agent",
        message: expect.stringContaining(
          "unsaved changes in Developer goal and Investigation schedule",
        ),
      }),
    );
    expect(FakeConfigComponent.focusCalls).toBe(1);

    // Confirming allows the agent switch to complete.
    confirmSpy.mockResolvedValueOnce(true);
    const switched = await router.navigate(["/config"], {
      queryParams: { agent: "second_agent" },
    });
    expect(switched).toBe(true);
    expect(router.url).toBe("/config?agent=second_agent");

    // Leaving /config for another route prompts with "Leave page".
    confirmSpy.mockResolvedValueOnce(false);
    const left = await router.navigate(["/insights"]);
    expect(left).toBe(false);
    expect(confirmSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        confirmLabel: "Leave page",
      }),
    );
  });
});
