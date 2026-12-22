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

import type { ActivatedRouteSnapshot, Route } from "@angular/router";
import { describe, expect, it } from "vitest";
import { AgentRouteReuseStrategy } from "./agent-route-reuse.strategy";

function makeSnapshot(
  routeConfig: Route,
  queryParams: Record<string, string>,
  data: Record<string, unknown> = {},
): ActivatedRouteSnapshot {
  return {
    routeConfig,
    queryParams,
    data,
  } as unknown as ActivatedRouteSnapshot;
}

describe("AgentRouteReuseStrategy", () => {
  const strategy = new AgentRouteReuseStrategy();

  it("keeps shell route (not agentScoped) reused when ?agent= changes", () => {
    const shellRoute: Route = { path: "" };
    const a = makeSnapshot(shellRoute, { agent: "alpha" });
    const b = makeSnapshot(shellRoute, { agent: "beta" });

    expect(strategy.shouldReuseRoute(b, a)).toBe(true);
  });

  it("recreates agentScoped child routes when ?agent= changes", () => {
    const childRoute: Route = { path: "insights" };
    const a = makeSnapshot(
      childRoute,
      { agent: "alpha" },
      { agentScoped: true },
    );
    const b = makeSnapshot(
      childRoute,
      { agent: "beta" },
      { agentScoped: true },
    );

    expect(strategy.shouldReuseRoute(b, a)).toBe(false);
  });

  it("reuses agentScoped child route when ?agent= stays identical", () => {
    const childRoute: Route = { path: "insights" };
    const a = makeSnapshot(
      childRoute,
      { agent: "alpha", page: "1" },
      { agentScoped: true },
    );
    const b = makeSnapshot(
      childRoute,
      { agent: "alpha", page: "2" },
      { agentScoped: true },
    );

    expect(strategy.shouldReuseRoute(b, a)).toBe(true);
  });
});
