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
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { HoldHeightDirective } from "./hold-height.directive";

@Component({
  imports: [HoldHeightDirective],
  template: `<div class="table" [aquaHoldHeight]="pages()">Rows</div>`,
})
class HoldHeightHostComponent {
  readonly pages = signal<string | null>("50:20");
}

describe("HoldHeightDirective", () => {
  // The test runner has no layout, so the test reports the heights.
  let report: ((height: number) => void) | undefined;

  beforeEach(() => {
    report = undefined;
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(
          callback: (
            entries: { borderBoxSize: { blockSize: number }[] }[],
          ) => void,
        ) {
          report = (height) =>
            callback([{ borderBoxSize: [{ blockSize: height }] }]);
        }
        observe(): void {}
        disconnect(): void {}
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("keeps the tallest height until the key changes or the window is resized", async () => {
    const fixture = TestBed.createComponent(HoldHeightHostComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const table = fixture.nativeElement.querySelector(".table") as HTMLElement;
    expect(table.style.minHeight).toBe("");

    // A full page of rows, then the shorter last page: the height stays.
    report?.(1200);
    expect(table.style.minHeight).toBe("1200px");
    report?.(1200);
    expect(table.style.minHeight).toBe("1200px");

    // Other rows or another page size: the table takes its own height again.
    fixture.componentInstance.pages.set("3:20");
    fixture.detectChanges();
    expect(table.style.minHeight).toBe("");
    report?.(240);
    expect(table.style.minHeight).toBe("240px");

    // Another window width wraps the rows differently.
    window.dispatchEvent(new Event("resize"));
    expect(table.style.minHeight).toBe("");
  });

  it("holds no height for a host without a key", async () => {
    const fixture = TestBed.createComponent(HoldHeightHostComponent);
    fixture.componentInstance.pages.set(null);
    fixture.detectChanges();
    await fixture.whenStable();
    const table = fixture.nativeElement.querySelector(".table") as HTMLElement;

    // A table without pages that gets shorter leaves no gap under its rows.
    report?.(1200);
    expect(table.style.minHeight).toBe("");
  });
});
