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

import { TestBed } from "@angular/core/testing";
import { provideRouter, Router } from "@angular/router";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import type { AttachedAgent } from "../lib/aqua-types";
import { AgentContext, resolveAgentSwitchPath } from "./agent-context";

describe("AgentContext", () => {
  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [provideRouter([])],
    });
  });

  afterEach(() => {
    window.localStorage.clear();
    delete document.documentElement.dataset["theme"];
  });

  it("syncs agentKey with ?agent= query param and builds query params", async () => {
    const router = TestBed.inject(Router);
    const ctx = TestBed.inject(AgentContext);

    expect(ctx.agentKey()).toBeUndefined();
    expect(ctx.agentQueryParams()).toEqual({});

    await router.navigate([], { queryParams: { agent: "agent-b" } });
    expect(ctx.agentKey()).toBe("agent-b");
    expect(ctx.agentQueryParams({ page: 2 })).toEqual({
      agent: "agent-b",
      page: 2,
    });
  });

  it("persists theme under aqua.theme and migrates legacy lha.theme", () => {
    window.localStorage.setItem("lha.theme", "dark");
    const ctx = TestBed.inject(AgentContext);

    expect(ctx.theme()).toBe("dark");
    expect(ctx.resolvedTheme()).toBe("dark");
    expect(document.documentElement.dataset["theme"]).toBe("dark");

    ctx.setTheme("light");
    expect(ctx.theme()).toBe("light");
    expect(window.localStorage.getItem("aqua.theme")).toBe("light");
    expect(window.localStorage.getItem("lha.theme")).toBeNull();
    expect(document.documentElement.dataset["theme"]).toBe("light");
  });

  it("names the shown agent by its name, then by its key, then by nothing", async () => {
    const router = TestBed.inject(Router);
    const ctx = TestBed.inject(AgentContext);

    // No agent is known before `/api/agents` answers.
    expect(ctx.shownName()).toBe("");

    ctx.setAgents(
      [
        { agent_key: "agent-a", agent_name: "Travel desk" },
        { agent_key: "agent-b", agent_name: "" },
      ] as AttachedAgent[],
      "agent-a",
    );
    // Without `?agent=` the default agent is the shown one.
    expect(ctx.shownName()).toBe("Travel desk");

    // An agent without a name, and one the list does not hold, show the key.
    await router.navigate([], { queryParams: { agent: "agent-b" } });
    expect(ctx.shownName()).toBe("agent-b");
    await router.navigate([], { queryParams: { agent: "agent-z" } });
    expect(ctx.shownName()).toBe("agent-z");
  });

  it("resolves agent switch paths cleanly", () => {
    expect(resolveAgentSwitchPath("/insights/abc")).toBe("/insights");
    expect(
      resolveAgentSwitchPath("/investigations/inv-1/trajectories/t1"),
    ).toBe("/investigations");
    expect(resolveAgentSwitchPath("/config")).toBe("/config");
    expect(resolveAgentSwitchPath("/c/ctx-1")).toBe("/c");
    expect(resolveAgentSwitchPath("/")).toBe("/");
  });
});
