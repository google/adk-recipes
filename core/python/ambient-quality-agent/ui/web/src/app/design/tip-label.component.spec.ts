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

import { Component, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { DatatipModel } from "./datatip.directive";
import { TipLabelComponent } from "./tip-label.component";

@Component({
  imports: [TipLabelComponent],
  template: `
    <h2 class="first">
      <aqua-tip-label label="Pass rate" [tip]="firstTip()" />
    </h2>
    <h2 class="second">
      <aqua-tip-label label="Coverage" [tip]="secondTip()" />
    </h2>
    <button type="button" class="outside">Outside</button>
  `,
})
class TipLabelHostComponent {
  readonly firstTip = signal<DatatipModel | null>({
    title: "Pass rate",
    summary: "Estimated share of trajectories that pass their evaluation.",
    sections: [
      {
        layout: "definitions",
        rows: [
          {
            label: "Weighted sampling",
            value: "Risky trajectories do not skew the overall rate.",
          },
        ],
      },
    ],
  });
  readonly secondTip = signal<DatatipModel | null>({
    title: "Coverage",
    summary: "Evaluated share of trajectories in scheduled windows.",
  });
}

describe("TipLabelComponent", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("renders plain text without interactive attributes when tip is null", () => {
    const fixture = TestBed.createComponent(TipLabelHostComponent);
    fixture.componentInstance.firstTip.set(null);
    fixture.detectChanges();

    const first = fixture.nativeElement.querySelector(".first") as HTMLElement;
    expect(first.textContent?.trim()).toBe("Pass rate");
    expect(first.querySelector('[role="button"]')).toBeNull();
    expect(first.querySelector(".aqua-tip-trigger")).toBeNull();
  });

  it("opens on hover after delay and closes on mouseleave when unpinned", () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(TipLabelHostComponent);
    fixture.detectChanges();

    const trigger = fixture.nativeElement.querySelector(
      ".first .aqua-tip-trigger",
    ) as HTMLElement;
    expect(trigger.getAttribute("role")).toBe("button");
    expect(trigger.getAttribute("tabindex")).toBe("0");
    expect(trigger.getAttribute("aria-expanded")).toBe("false");

    trigger.dispatchEvent(new MouseEvent("mouseenter"));
    vi.advanceTimersByTime(150);
    fixture.detectChanges();

    const card = document.querySelector(
      '[role="tooltip"].aqua-datatip-card',
    ) as HTMLElement | null;
    expect(card).not.toBeNull();
    expect(card?.textContent).toContain("Weighted sampling");
    expect(trigger.getAttribute("aria-expanded")).toBe("true");
    expect(trigger.getAttribute("aria-describedby")).toBe(card?.id);

    trigger.dispatchEvent(new MouseEvent("mouseleave"));
    vi.advanceTimersByTime(80);
    fixture.detectChanges();

    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).toBeNull();
    expect(trigger.getAttribute("aria-expanded")).toBe("false");
    expect(trigger.getAttribute("aria-describedby")).toBeNull();
  });

  it("keeps the card of a label that pins open under the pointer when the page scrolls", () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(TipLabelHostComponent);
    fixture.detectChanges();

    const trigger = fixture.nativeElement.querySelector(
      ".first .aqua-tip-trigger",
    ) as HTMLElement;
    trigger.dispatchEvent(new MouseEvent("mouseenter"));
    vi.advanceTimersByTime(150);
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();

    // The scroll dispatcher of the CDK listens on the document.
    document.dispatchEvent(new Event("scroll"));
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();
    expect(trigger.getAttribute("aria-expanded")).toBe("true");
  });

  it("pins open on click/tap, survives mouseleave, and closes on outside pointerdown, Escape, or second click", () => {
    vi.useFakeTimers();
    const fixture = TestBed.createComponent(TipLabelHostComponent);
    fixture.detectChanges();

    const trigger = fixture.nativeElement.querySelector(
      ".first .aqua-tip-trigger",
    ) as HTMLElement;
    const outside = fixture.nativeElement.querySelector(
      ".outside",
    ) as HTMLElement;

    // Click pins the card open immediately and survives mouseleave and scroll.
    trigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();
    expect(trigger.getAttribute("aria-expanded")).toBe("true");

    document.dispatchEvent(new Event("scroll"));
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();

    trigger.dispatchEvent(new MouseEvent("mouseleave"));
    vi.advanceTimersByTime(200);
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();

    // Clicking outside dismisses the pinned card.
    outside.dispatchEvent(new Event("pointerdown", { bubbles: true }));
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).toBeNull();

    // Keyboard Enter toggles pin open, Escape closes and restores focus.
    const focusSpy = vi.spyOn(trigger, "focus");
    trigger.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter" }));
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();

    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).toBeNull();
    expect(focusSpy).toHaveBeenCalled();

    // Second click on the same trigger toggles closed.
    trigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).not.toBeNull();
    trigger.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card'),
    ).toBeNull();
  });

  it("closes a previously pinned datatip when a second datatip opens", () => {
    const fixture = TestBed.createComponent(TipLabelHostComponent);
    fixture.detectChanges();

    const first = fixture.nativeElement.querySelector(
      ".first .aqua-tip-trigger",
    ) as HTMLElement;
    const second = fixture.nativeElement.querySelector(
      ".second .aqua-tip-trigger",
    ) as HTMLElement;

    first.click();
    fixture.detectChanges();
    expect(
      document.querySelector('[role="tooltip"].aqua-datatip-card')?.textContent,
    ).toContain("Pass rate");

    second.click();
    fixture.detectChanges();
    const cards = document.querySelectorAll(
      '[role="tooltip"].aqua-datatip-card',
    );
    expect(cards.length).toBe(1);
    expect(cards[0]?.textContent).toContain("Coverage");
    expect(first.getAttribute("aria-expanded")).toBe("false");
    expect(second.getAttribute("aria-expanded")).toBe("true");
  });
});
