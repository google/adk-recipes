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
import { By } from "@angular/platform-browser";
import { describe, expect, it } from "vitest";
import { provideAquaIcons } from "../shared/icon-registry";
import { TriggerBadgeComponent } from "./trigger-badge.component";

@Component({
  imports: [TriggerBadgeComponent],
  template: `<aqua-trigger-badge [investigation]="{ trigger_type: trigger() }" />`,
})
class TriggerBadgeHostComponent {
  readonly trigger = signal<string | null>("scheduled");
}

describe("TriggerBadgeComponent", () => {
  it("names a trigger Scheduled, After deployment, Manual or Custom, and gives the two automatic names one icon and one color", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(TriggerBadgeHostComponent);
    const host = fixture.nativeElement as HTMLElement;
    const read = (trigger: string | null) => {
      fixture.componentInstance.trigger.set(trigger);
      fixture.detectChanges();
      const pill = host.querySelector(".trigger");
      return [
        host.textContent?.trim(),
        host.querySelector("mat-icon")?.getAttribute("data-mat-icon-name"),
        pill?.getAttribute("data-tone"),
      ];
    };

    expect(read("scheduled")).toEqual(["Scheduled", "schedule", "info"]);
    expect(read(null)).toEqual(["Scheduled", "schedule", "info"]);
    expect(read("something_new")).toEqual(["Scheduled", "schedule", "info"]);
    expect(read("task_fire")).toEqual(["After deployment", "schedule", "info"]);
    expect(read("update")).toEqual(["After deployment", "schedule", "info"]);
    expect(read("manual")).toEqual(["Manual", "person", "purple"]);
    expect(read("custom")).toEqual(["Custom", "person", "purple"]);
  });

  it("says in its tooltip what the kind is, with no start that has not happened", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(TriggerBadgeHostComponent);
    const readTip = (trigger: string) => {
      fixture.componentInstance.trigger.set(trigger);
      fixture.detectChanges();
      return fixture.debugElement
        .query(By.directive(TriggerBadgeComponent))
        .componentInstance.tooltip();
    };

    expect(readTip("task_fire")).toBe("Follows a deployment of the agent.");
    expect(readTip("scheduled")).toBe("Started by the schedule.");
    expect(readTip("manual")).toBe(
      "Started by a user with Run investigation or the command line.",
    );
    expect(readTip("custom")).toBe(
      "Started in a chat, on trajectories a user chose or with an evaluation focus.",
    );
  });
});
