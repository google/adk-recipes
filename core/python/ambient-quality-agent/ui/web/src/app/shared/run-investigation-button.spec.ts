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
import { Component } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatProgressSpinnerHarness } from "@angular/material/progress-spinner/testing";
import { MatSnackBarHarness } from "@angular/material/snack-bar/testing";
import { provideRouter } from "@angular/router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { provideAquaIcons } from "./icon-registry";
import { RunInvestigationButtonComponent } from "./run-investigation-button.component";

@Component({
  imports: [RunInvestigationButtonComponent],
  template: `<aqua-run-investigation-button />`,
})
class RunButtonHostComponent {}

describe("RunInvestigationButtonComponent", () => {
  let httpMock: HttpTestingController;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-04T12:00:00Z"));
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
    vi.useRealTimers();
    window.localStorage.clear();
  });

  it("starts a manual investigation, and is busy only while its request is on its way", async () => {
    const fixture = TestBed.createComponent(RunButtonHostComponent);
    fixture.detectChanges();
    const loader = TestbedHarnessEnvironment.loader(fixture);
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);
    const btn = fixture.nativeElement.querySelector(
      "button",
    ) as HTMLButtonElement;

    // At rest the button names its action, whatever runs elsewhere.
    expect(btn.getAttribute("aria-label")).toBe("Run investigation");
    expect(btn.textContent).toContain("Run investigation");
    expect(btn.getAttribute("aria-busy")).toBeNull();
    expect(
      fixture.nativeElement.querySelector("mat-progress-spinner"),
    ).toBeNull();

    btn.click();
    fixture.detectChanges();
    const req = httpMock.expectOne("/api/investigations");
    expect(req.request.method).toBe("POST");

    // While the request is on its way: a labelled spinner that takes no
    // focus, and a button that stays focusable and starts nothing twice.
    const spinner = await loader.getHarness(MatProgressSpinnerHarness);
    expect(await spinner.getMode()).toBe("indeterminate");
    const spinnerEl = fixture.nativeElement.querySelector(
      "mat-progress-spinner",
    ) as HTMLElement;
    expect(spinnerEl.getAttribute("aria-label")).toBe(
      "Starting the investigation",
    );
    expect(spinnerEl.hasAttribute("tabindex")).toBe(false);
    expect(btn.disabled).toBe(false);
    expect(btn.getAttribute("aria-disabled")).toBe("true");
    expect(btn.getAttribute("aria-busy")).toBe("true");
    expect(btn.getAttribute("aria-label")).toBe("Starting…");
    btn.click();
    httpMock.expectNone("/api/investigations");

    req.flush({ ok: true });
    await Promise.resolve();
    await Promise.resolve();
    fixture.detectChanges();

    // The investigation runs now, and the button offers the next one.
    expect(btn.getAttribute("aria-label")).toBe("Run investigation");
    expect(btn.getAttribute("aria-busy")).toBeNull();
    const snackbar = await rootLoader.getHarness(MatSnackBarHarness);
    expect(await snackbar.getMessage()).toContain("Investigation started");
  });

  it("translates raw backend transport exceptions into plain user messaging", async () => {
    const fixture = TestBed.createComponent(RunButtonHostComponent);
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);

    const btn = fixture.nativeElement.querySelector(
      "button",
    ) as HTMLButtonElement;
    btn.click();
    fixture.detectChanges();

    const req = httpMock.expectOne("/api/investigations");
    req.flush(
      { error: "ConnectError: All connection attempts failed" },
      { status: 503, statusText: "Service Unavailable" },
    );
    await Promise.resolve();
    await Promise.resolve();
    fixture.detectChanges();

    const snackbar = await rootLoader.getHarness(MatSnackBarHarness);
    const message = await snackbar.getMessage();
    expect(message).toBe("Couldn't run the investigation: couldn't reach AQuA");
    expect(message).not.toContain("ConnectError");
    await snackbar.dismissWithAction();
  });

  it("shows a lasting error notification on failure that does not auto-dismiss", async () => {
    const fixture = TestBed.createComponent(RunButtonHostComponent);
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);

    const btn = fixture.nativeElement.querySelector(
      "button",
    ) as HTMLButtonElement;
    btn.click();
    fixture.detectChanges();

    const req = httpMock.expectOne("/api/investigations");
    req.flush(
      { error: "quota exhausted" },
      { status: 429, statusText: "Too Many Requests" },
    );
    await Promise.resolve();
    await Promise.resolve();
    fixture.detectChanges();

    // Advance fake clock well past standard toast timeout; error remains open.
    vi.advanceTimersByTime(60_000);
    fixture.detectChanges();

    const snackbar = await rootLoader.getHarness(MatSnackBarHarness);
    expect(await snackbar.getMessage()).toContain("quota exhausted");
    expect(await snackbar.getActionDescription()).toBe("Close");
    await snackbar.dismissWithAction();
  });

  it("draws nothing in viewer mode", () => {
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.appendChild(meta);
    try {
      const fixture = TestBed.createComponent(RunButtonHostComponent);
      fixture.detectChanges();
      expect(fixture.nativeElement.querySelector("button")).toBeNull();
    } finally {
      meta.remove();
    }
  });
});
