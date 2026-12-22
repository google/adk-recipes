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
import { Component, inject, signal } from "@angular/core";
import { TestBed } from "@angular/core/testing";
import { MatButtonHarness } from "@angular/material/button/testing";
import { MatDialogHarness } from "@angular/material/dialog/testing";
import { MatSnackBar } from "@angular/material/snack-bar";
import { MatSnackBarHarness } from "@angular/material/snack-bar/testing";
import { describe, expect, it, vi } from "vitest";
import { provideAquaIcons } from "../shared/icon-registry";
import { ConfirmDialogService } from "./confirm-dialog.component";
import { UndoSnackbarService } from "./undo-snackbar.service";

@Component({
  template: ``,
})
class FeedbackHostComponent {
  readonly confirmSvc = inject(ConfirmDialogService);
  readonly undoSvc = inject(UndoSnackbarService);
  readonly lastResult = signal<boolean | null>(null);
}

describe("ConfirmDialog and UndoSnackbar", () => {
  it("opens destructive ConfirmDialog via Material harness and resolves true/false", async () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(FeedbackHostComponent);
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);

    const pending = fixture.componentInstance.confirmSvc.confirm({
      heading: "Delete memory?",
      message: "This removes the saved note for this agent.",
      confirmLabel: "Delete",
      destructive: true,
    });
    fixture.detectChanges();

    const dialog = await rootLoader.getHarness(MatDialogHarness);
    expect(await dialog.getTitleText()).toBe("Delete memory?");
    const confirmBtn = await dialog.getHarness(
      MatButtonHarness.with({ text: "Delete" }),
    );
    expect(
      await (await confirmBtn.host()).getAttribute("data-destructive"),
    ).toBe("true");
    await confirmBtn.click();
    expect(await pending).toBe(true);

    // Cancel resolves false.
    const second = fixture.componentInstance.confirmSvc.confirm({
      heading: "Cancel run?",
      message: "Stop the in-flight sweep.",
    });
    fixture.detectChanges();
    const dialog2 = await rootLoader.getHarness(MatDialogHarness);
    const cancelBtn = await dialog2.getHarness(
      MatButtonHarness.with({ text: "Cancel" }),
    );
    await cancelBtn.click();
    expect(await second).toBe(false);
  });

  it("keeps ConfirmDialog open with inline error on async onConfirm failure and closes on retry", async () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(FeedbackHostComponent);
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);

    let attempt = 0;
    const onConfirm = vi.fn(async () => {
      attempt += 1;
      if (attempt === 1) throw new Error("Investigation already finished");
    });

    const pending = fixture.componentInstance.confirmSvc.confirm({
      heading: "Cancel investigation?",
      message: "Stops the in-flight run.",
      confirmLabel: "Cancel run",
      destructive: true,
      onConfirm,
    });
    fixture.detectChanges();

    const dialog = await rootLoader.getHarness(MatDialogHarness);
    const confirmBtn = await dialog.getHarness(
      MatButtonHarness.with({ text: "Cancel run" }),
    );
    await confirmBtn.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(onConfirm).toHaveBeenCalledTimes(1);
    const alert = document.querySelector('mat-dialog-content [role="alert"]');
    expect(alert?.textContent).toContain("Investigation already finished");

    // Second click succeeds and resolves true.
    await confirmBtn.click();
    expect(await pending).toBe(true);
    expect(onConfirm).toHaveBeenCalledTimes(2);
  });

  it("opens UndoSnackbar and runs onUndo when the action button is clicked", async () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(FeedbackHostComponent);
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);

    const onUndo = vi.fn();
    const { dismissed } = fixture.componentInstance.undoSvc.showUndo(
      "Insight dismissed",
      { onUndo },
    );
    fixture.detectChanges();

    const snackbar = await rootLoader.getHarness(MatSnackBarHarness);
    expect(await snackbar.getMessage()).toBe("Insight dismissed");
    expect(await snackbar.getActionDescription()).toBe("Undo");
    await snackbar.dismissWithAction();

    expect(await dismissed).toBe("undo");
    expect(onUndo).toHaveBeenCalledOnce();
  });

  it("gives a success no button and a failure the Close button with an assertive announcement", async () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(FeedbackHostComponent);
    fixture.detectChanges();
    const rootLoader = TestbedHarnessEnvironment.documentRootLoader(fixture);
    const snackbars = fixture.componentInstance.undoSvc;

    snackbars.notify("Chat renamed");
    fixture.detectChanges();
    const success = await rootLoader.getHarness(MatSnackBarHarness);
    expect(await success.getMessage()).toBe("Chat renamed");
    expect(await success.hasAction()).toBe(false);
    expect(await success.getAriaLive()).toBe("polite");

    snackbars.notifyFailure("Couldn't copy the link");
    fixture.detectChanges();
    const failure = await rootLoader.getHarness(
      MatSnackBarHarness.with({ selector: ":last-of-type" }),
    );
    expect(await failure.getMessage()).toBe("Couldn't copy the link");
    expect(await failure.getActionDescription()).toBe("Close");
    expect(await failure.getAriaLive()).toBe("assertive");
  });

  it("lifts a snackbar over the box a page keeps clear at its window bottom", () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(FeedbackHostComponent);
    fixture.detectChanges();
    const snackbars = fixture.componentInstance.undoSvc;
    const root = document.documentElement;
    const box = document.createElement("div");
    const top = vi.spyOn(box, "getBoundingClientRect").mockReturnValue({
      top: window.innerHeight - 128,
    } as DOMRect);

    const release = snackbars.keepClearOf(box);
    expect(root.style.getPropertyValue("--app-snackbar-lift")).toBe("128px");

    // The box grew: the next snackbar stands over its new top.
    top.mockReturnValue({ top: window.innerHeight - 188 } as DOMRect);
    snackbars.notify("Chat renamed");
    expect(root.style.getPropertyValue("--app-snackbar-lift")).toBe("188px");

    // The page left: a snackbar that is still open comes down with it.
    release();
    expect(root.style.getPropertyValue("--app-snackbar-lift")).toBe("0px");
  });

  it("adds room at the page end while a failure stays, and takes it away after", async () => {
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(FeedbackHostComponent);
    fixture.detectChanges();
    const snackbars = fixture.componentInstance.undoSvc;
    const root = document.documentElement;
    const height = vi
      .spyOn(Element.prototype, "getBoundingClientRect")
      .mockReturnValue({ height: 80, top: 0 } as DOMRect);

    snackbars.notifyFailure("Couldn't copy the link");
    fixture.detectChanges();
    await vi.waitFor(() =>
      expect(root.style.getPropertyValue("--app-snackbar-room")).toBe("96px"),
    );

    TestBed.inject(MatSnackBar).dismiss();
    fixture.detectChanges();
    await vi.waitFor(() =>
      expect(root.style.getPropertyValue("--app-snackbar-room")).toBe("0px"),
    );
    height.mockRestore();
  });
});
