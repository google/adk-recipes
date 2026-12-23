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
import { MatIconRegistry } from "@angular/material/icon";
import { firstValueFrom } from "rxjs";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { IME_KEY_CODE } from "../lib/ime";
import { HitlCardComponent } from "./hitl-card.component";
import { AQUA_ICON_NAMES, provideAquaIcons } from "./icon-registry";

describe("Shared components & icons", () => {
  beforeEach(() => {
    window.localStorage.clear();
    TestBed.configureTestingModule({
      providers: [provideAquaIcons()],
    });
  });

  it("registers and builds SVG elements for every self-hosted icon without innerHTML", async () => {
    const registry = TestBed.inject(MatIconRegistry);
    expect(AQUA_ICON_NAMES.length).toBeGreaterThanOrEqual(45);
    for (const name of AQUA_ICON_NAMES) {
      const svg = await firstValueFrom(registry.getNamedSvgIcon(name));
      expect(svg.tagName.toLowerCase()).toBe("svg");
      expect(svg.querySelector("path")).not.toBeNull();
    }
  });

  it("handles HitlCard goal-confirmation, clarify choices, and resolved summary", () => {
    const fixture = TestBed.createComponent(HitlCardComponent);
    const onRespond = vi.fn();
    fixture.componentInstance.respond.subscribe(onRespond);

    fixture.componentRef.setInput("kind", "confirmation");
    fixture.componentRef.setInput("callId", "call-1");
    fixture.componentRef.setInput("prompt", "Save this goal?");
    fixture.componentRef.setInput("originalCall", {
      name: "set_goal",
      args: { goal: "Keep answers grounded." },
    });
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(
      el.querySelector('[aria-label="Goal to save"]')?.textContent,
    ).toContain("Keep answers grounded.");

    const buttons = [...el.querySelectorAll("button")];
    const approveBtn = buttons.find((b) => b.textContent?.includes("Approve"));
    approveBtn?.click();
    expect(onRespond).toHaveBeenCalledWith({
      callId: "call-1",
      confirmed: true,
      payload: null,
    });

    fixture.componentRef.setInput("answer", { confirmed: true, text: null });
    fixture.detectChanges();
    expect(el.textContent).toContain("Approved");
  });

  it("does not send the HitlCard answer on the Enter that commits an IME composition", () => {
    const fixture = TestBed.createComponent(HitlCardComponent);
    const submit = vi
      .spyOn(fixture.componentInstance, "submitFreeform")
      .mockImplementation(() => {});
    const press = (init: KeyboardEventInit) =>
      fixture.componentInstance.onTextareaKeydown(
        new KeyboardEvent("keydown", { key: "Enter", ...init }),
      );

    press({ isComposing: true });
    press({ keyCode: IME_KEY_CODE });
    expect(submit).not.toHaveBeenCalled();
    press({});
    expect(submit).toHaveBeenCalledOnce();
  });
});
