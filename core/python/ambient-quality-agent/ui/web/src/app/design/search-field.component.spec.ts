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
import { describe, expect, it } from "vitest";
import { IME_KEY_CODE } from "../lib/ime";
import { provideAquaIcons } from "../shared/icon-registry";
import { SearchFieldComponent } from "./search-field.component";

@Component({
  imports: [SearchFieldComponent],
  template: `<aqua-search-field label="Search things" [(value)]="query" />`,
})
class SearchFieldHostComponent {
  readonly query = signal("");
}

describe("SearchFieldComponent", () => {
  it("names the field, keeps the text as typed, and empties it with Escape or the clear button while the focus stays in the field", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(SearchFieldHostComponent);
    const host = fixture.nativeElement as HTMLElement;
    document.body.appendChild(host);
    fixture.detectChanges();
    const input = host.querySelector("input") as HTMLInputElement;
    const readClear = () =>
      host.querySelector<HTMLButtonElement>(
        'button[aria-label="Clear search"]',
      );
    const type = (text: string) => {
      input.value = text;
      input.dispatchEvent(new Event("input"));
      fixture.detectChanges();
    };

    expect(input.placeholder).toBe("Search things");
    expect(input.getAttribute("aria-label")).toBe("Search things");
    // An empty field has no clear button.
    expect(readClear()).toBeNull();

    type("late ");
    expect(fixture.componentInstance.query()).toBe("late ");

    readClear()?.click();
    fixture.detectChanges();
    expect(fixture.componentInstance.query()).toBe("");
    expect(input.value).toBe("");
    expect(readClear()).toBeNull();
    expect(document.activeElement).toBe(input);

    type("again");
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    fixture.detectChanges();
    expect(fixture.componentInstance.query()).toBe("");

    // The value of the page shows in the field.
    fixture.componentInstance.query.set("from the address");
    fixture.detectChanges();
    expect(input.value).toBe("from the address");
    host.remove();
  });

  it("keeps the text on the Escape that cancels an IME composition", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(SearchFieldHostComponent);
    fixture.componentInstance.query.set("검색");
    fixture.detectChanges();
    const input = (fixture.nativeElement as HTMLElement).querySelector(
      "input",
    ) as HTMLInputElement;

    for (const init of [{ isComposing: true }, { keyCode: IME_KEY_CODE }]) {
      input.dispatchEvent(
        new KeyboardEvent("keydown", { key: "Escape", ...init }),
      );
      expect(fixture.componentInstance.query()).toBe("검색");
    }
  });
});
