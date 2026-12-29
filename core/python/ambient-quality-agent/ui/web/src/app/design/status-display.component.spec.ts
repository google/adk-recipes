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
import { TestBed } from "@angular/core/testing";
import { MatProgressSpinnerHarness } from "@angular/material/progress-spinner/testing";
import { beforeEach, describe, expect, it } from "vitest";
import { provideAquaIcons } from "../shared/icon-registry";
import { StatusDisplayComponent } from "./status-display.component";

describe("StatusDisplayComponent", () => {
  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [provideAquaIcons()],
    });
  });

  it("renders a plain word for Done without badges or icons", () => {
    const fixture = TestBed.createComponent(StatusDisplayComponent);
    fixture.componentRef.setInput("status", {
      key: "done",
      label: "Done",
      presentation: "plain",
    });
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent?.trim()).toBe("Done");
    expect(el.querySelector("mat-icon")).toBeNull();
    expect(el.querySelector("mat-progress-spinner")).toBeNull();
  });

  it("renders a Material progress spinner for working status", async () => {
    const fixture = TestBed.createComponent(StatusDisplayComponent);
    fixture.componentRef.setInput("status", {
      key: "running",
      label: "Running",
      presentation: "working",
    });
    fixture.detectChanges();

    const loader = TestbedHarnessEnvironment.loader(fixture);
    const spinner = await loader.getHarness(MatProgressSpinnerHarness);
    expect(await spinner.getMode()).toBe("indeterminate");
    expect((fixture.nativeElement as HTMLElement).textContent).toContain(
      "Running",
    );
  });

  it("pairs warning and error labels with an icon so color is never sole cue", () => {
    const fixture = TestBed.createComponent(StatusDisplayComponent);
    fixture.componentRef.setInput("status", {
      key: "stalled",
      label: "Stalled",
      presentation: "warning",
      icon: "warning",
    });
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("[data-presentation='warning']")).not.toBeNull();
    expect(el.querySelector("mat-icon")).not.toBeNull();
    expect(el.textContent?.trim()).toBe("Stalled");
  });

  it("renders the New label badge presentation", () => {
    const fixture = TestBed.createComponent(StatusDisplayComponent);
    fixture.componentRef.setInput("status", {
      key: "new",
      label: "New",
      presentation: "new-badge",
    });
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("[data-presentation='new-badge']")).not.toBeNull();
    expect(el.textContent?.trim()).toBe("New");
  });
});
