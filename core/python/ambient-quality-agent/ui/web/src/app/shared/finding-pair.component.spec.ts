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
import { provideRouter } from "@angular/router";
import { describe, expect, it } from "vitest";
import { provideAquaIcons } from "./icon-registry";
import { FindingPairComponent } from "./finding-pair.component";

@Component({
  imports: [FindingPairComponent],
  template: `<aqua-finding-pair [actual]="actual()" [expected]="expected()" />`,
})
class HostComponent {
  readonly actual = signal<string | null>(
    "Called `find_entitlements` without a product.",
  );
  readonly expected = signal<string | null>(
    "Verify the **active** plan first.",
  );
}

describe("FindingPairComponent", () => {
  const render = () => {
    TestBed.configureTestingModule({
      providers: [provideRouter([]), provideAquaIcons()],
    });
    const fixture = TestBed.createComponent(HostComponent);
    fixture.detectChanges();
    return fixture;
  };
  const readRows = (el: HTMLElement): string[][] =>
    [...el.querySelectorAll(".pair-row")].map((row) => [
      row.getAttribute("data-side") ?? "",
      row.querySelector("mat-icon")?.getAttribute("data-mat-icon-name") ?? "",
      row.querySelector("dt")?.textContent?.trim() ?? "",
      row.querySelector("dd")?.textContent?.trim() ?? "",
    ]);

  it("shows what the agent did and what was expected, each behind its mark", () => {
    const el = render().nativeElement as HTMLElement;

    // The texts are rendered Markdown: no mark is printed.
    expect(readRows(el)).toEqual([
      [
        "actual",
        "cancel",
        "Actual",
        "Called find_entitlements without a product.",
      ],
      ["expected", "check_circle", "Expected", "Verify the active plan first."],
    ]);
    expect(el.querySelector("dd code")?.textContent).toBe("find_entitlements");
    // The icons are decoration: the words name the sides.
    expect(
      [...el.querySelectorAll("mat-icon")].every(
        (icon) => icon.getAttribute("aria-hidden") === "true",
      ),
    ).toBe(true);
  });

  it("leaves out a side without a text", () => {
    const fixture = render();
    fixture.componentInstance.expected.set(null);
    fixture.detectChanges();
    expect(
      readRows(fixture.nativeElement as HTMLElement).map((row) => row[0]),
    ).toEqual(["actual"]);

    fixture.componentInstance.actual.set("");
    fixture.componentInstance.expected.set("Ask before booking.");
    fixture.detectChanges();
    expect(
      readRows(fixture.nativeElement as HTMLElement).map((row) => row[0]),
    ).toEqual(["expected"]);
  });
});
