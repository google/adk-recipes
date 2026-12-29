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
import { MatTooltipModule } from "@angular/material/tooltip";
import { describe, expect, it } from "vitest";
import type { DatatipModel } from "./datatip.directive";
import { TipLabelComponent } from "./tip-label.component";

@Component({
  imports: [MatTooltipModule, TipLabelComponent],
  template: `
    <aqua-tip-label class="tip" label="Impact" [tip]="tipModel" />
    <button
      type="button"
      class="tooltip-btn"
      matTooltip="Diagnose in chat"
    >
      Chat
    </button>
  `,
})
class HoverSlotHostComponent {
  readonly tipModel: DatatipModel = {
    title: "Impact",
    summary: "Estimated share of all trajectories.",
  };
}

describe("HoverSurfaceCoordinator", () => {
  it("dismisses an open datatip when pointer or focus enters a matTooltip trigger", () => {
    const fixture = TestBed.createComponent(HoverSlotHostComponent);
    fixture.detectChanges();

    const tipTrigger = fixture.nativeElement.querySelector(
      ".tip .aqua-tip-trigger",
    ) as HTMLElement;
    const tooltipBtn = fixture.nativeElement.querySelector(
      ".tooltip-btn",
    ) as HTMLButtonElement;

    tipTrigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();

    tooltipBtn.dispatchEvent(new Event("pointerover", { bubbles: true }));
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).toBeNull();
    expect(tipTrigger.getAttribute("aria-expanded")).toBe("false");
  });
});
