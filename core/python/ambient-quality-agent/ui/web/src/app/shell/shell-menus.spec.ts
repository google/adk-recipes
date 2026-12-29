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

import { TestbedHarnessEnvironment } from "@angular/cdk/testing/testbed";
import { provideHttpClient } from "@angular/common/http";
import {
  HttpTestingController,
  provideHttpClientTesting,
} from "@angular/common/http/testing";
import { Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatMenuHarness } from "@angular/material/menu/testing";
import { provideRouter } from "@angular/router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { AgentContext } from "../data/agent-context";
import { provideAquaIcons } from "../shared/icon-registry";
import { AgentSelectorComponent } from "./agent-selector.component";
import { AppShellComponent } from "./app-shell.component";

@Component({
  imports: [AgentSelectorComponent],
  template: `<aqua-agent-selector verdict="watching" healthReason="Loop healthy" />`,
})
class SelectorHostComponent {}

@Component({
  imports: [AgentSelectorComponent],
  template: `<aqua-agent-selector
    layout="profile"
    [collapsed]="collapsed()"
    verdict="overdue"
    healthReason="The last scheduled investigation is late"
  />`,
})
class ProfileHostComponent {
  readonly collapsed = signal(false);
}

describe("Shell Material menus (Agent picker, Appearance, Help)", () => {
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
    window.localStorage.clear();
  });

  it("AgentSelector renders mat-menu-item radios, disables errored agents, and switches agent", async () => {
    const ctx = TestBed.inject(AgentContext);
    ctx.setAgents(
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
        {
          agent_key: "broken",
          agent_name: "Broken Agent",
          project_id: null,
          default: false,
          error: "Unreachable",
        },
      ],
      "alpha",
    );
    const selectSpy = vi.spyOn(ctx, "selectAgent").mockResolvedValue(true);

    const fixture = TestBed.createComponent(SelectorHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);

    const menu = await loader.getHarness(MatMenuHarness);
    await menu.open();
    const items = await menu.getItems();
    expect(items.length).toBe(3);

    expect(await (await items[0]?.host())?.getAttribute("role")).toBe(
      "menuitemradio",
    );
    expect(await (await items[0]?.host())?.getAttribute("aria-checked")).toBe(
      "true",
    );
    // An agent that cannot be read does nothing and stays a keyboard stop.
    expect(await items[2]?.isDisabled()).toBe(true);
    const brokenHost = await items[2]?.host();
    expect(await brokenHost?.getAttribute("aria-disabled")).toBe("true");
    expect(await brokenHost?.getAttribute("disabled")).toBeNull();
    expect(await brokenHost?.getProperty<number>("tabIndex")).toBe(0);
    expect(await brokenHost?.text()).toContain("Cannot be read");
    await brokenHost?.click();
    expect(selectSpy).not.toHaveBeenCalled();

    await items[1]?.click();
    expect(selectSpy).toHaveBeenCalledWith("beta");
  });

  it("AgentSelector truncates an 80-character agent name and exposes health status without a dot tooltip", () => {
    const longName =
      "customer_support_escalation_and_refund_orchestrator_agent_v2_production_region01";
    expect(longName.length).toBe(80);
    const ctx = TestBed.inject(AgentContext);
    ctx.setAgents(
      [
        {
          agent_key: "long-agent",
          agent_name: longName,
          project_id: "proj-prod",
          default: true,
        },
        {
          agent_key: "other-agent",
          agent_name: "Other Agent",
          project_id: null,
          default: false,
        },
      ],
      "long-agent",
    );

    const fixture = TestBed.createComponent(SelectorHostComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement as HTMLElement;
    const btn = host.querySelector("button.picker-btn") as HTMLButtonElement;
    const nameEl = host.querySelector(".agent-name") as HTMLElement;
    const dot = host.querySelector(
      '[data-testid="agent-health-dot"]',
    ) as HTMLElement;

    expect(btn).not.toBeNull();
    expect(nameEl.textContent?.trim()).toBe(longName);
    // The accessible name holds the visible text: the agent, then the project.
    expect(btn.getAttribute("aria-label")).toContain(`${longName} proj-prod`);
    expect(btn.getAttribute("aria-label")).toContain("Loop healthy");
    expect(dot.getAttribute("aria-hidden")).toBe("true");
    expect(dot.getAttribute("mattooltip")).toBeNull();
  });

  it("AgentSelector profile layout shows an avatar, the name and the health: a menu button for several agents, plain text for one", async () => {
    const alpha = {
      agent_key: "alpha",
      agent_name: "Alpha Agent",
      project_id: "proj-a",
      default: true,
    };
    const beta = {
      agent_key: "beta",
      agent_name: "Beta Agent",
      project_id: "proj-b",
      default: false,
    };
    const ctx = TestBed.inject(AgentContext);
    ctx.setAgents([alpha, beta], "alpha");
    const fixture = TestBed.createComponent(ProfileHostComponent);
    fixture.detectChanges();
    const host = fixture.nativeElement as HTMLElement;

    // The button is named by its content, which starts with what it shows.
    const btn = host.querySelector(
      'button[data-testid="agent-identity"]',
    ) as HTMLButtonElement;
    expect(btn).not.toBeNull();
    expect(btn.hasAttribute("aria-label")).toBe(false);
    expect(btn.textContent).toContain("Switch agent");
    expect(btn.querySelector(".profile-avatar mat-icon")).not.toBeNull();
    expect(btn.querySelector(".profile-headline")?.textContent).toBe(
      "Alpha Agent",
    );
    expect(btn.querySelector(".profile-supporting")?.textContent).toContain(
      "Overdue",
    );
    const menu =
      await TestbedHarnessEnvironment.loader(fixture).getHarness(
        MatMenuHarness,
      );
    await menu.open();
    expect((await menu.getItems()).length).toBe(2);
    await menu.close();

    // Collapsed, the avatar stands alone and the text stays for assistive
    // technology.
    fixture.componentInstance.collapsed.set(true);
    fixture.detectChanges();
    expect(btn.classList.contains("profile-collapsed")).toBe(true);
    expect(
      btn.querySelector(".profile-body")?.classList.contains("aqua-sr-only"),
    ).toBe(true);
    expect(btn.querySelector(".profile-headline")?.textContent).toBe(
      "Alpha Agent",
    );

    // One agent: nothing to switch, so the identity is not a control. Its
    // health reason is text for assistive technology.
    ctx.setAgents([alpha], "alpha");
    fixture.detectChanges();
    expect(host.querySelector("button")).toBeNull();
    const identity = host.querySelector(
      '[data-testid="agent-identity"]',
    ) as HTMLElement;
    expect(identity.tagName).toBe("DIV");
    expect(identity.textContent).toContain("Alpha Agent");
    expect(identity.textContent).toContain(
      "The last scheduled investigation is late",
    );
  });

  it("Help menu exposes About AQuA and Send feedback link from /app-config.json", async () => {
    const fixture = TestBed.createComponent(AppShellComponent);
    fixture.detectChanges();
    await Promise.resolve();

    for (const req of httpMock.match(() => true)) {
      if (req.request.url === "/app-config.json") {
        req.flush({
          feedbackUrl: "https://github.com/google/adk-recipes/issues/new",
        });
      } else {
        req.flush({});
      }
    }
    await Promise.resolve();
    await Promise.resolve();
    fixture.detectChanges();

    const loader = TestbedHarnessEnvironment.loader(fixture);
    const helpMenu = await loader.getHarness(
      MatMenuHarness.with({ selector: '[aria-label="Help and feedback"]' }),
    );
    await helpMenu.open();
    const items = await helpMenu.getItems();
    const labels = await Promise.all(items.map((item) => item.getText()));
    expect(labels.some((l) => l.includes("About AQuA"))).toBe(true);
    expect(labels.some((l) => l.includes("Send feedback"))).toBe(true);
  });
});
