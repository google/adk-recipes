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
import { MAT_DIALOG_DATA, MatDialogRef } from "@angular/material/dialog";
import { afterEach, describe, expect, it, vi } from "vitest";
import { provideAquaIcons } from "./icon-registry";
import {
  type FilePreviewData,
  FilePreviewDialogComponent,
} from "./file-preview-dialog.component";

function renderDialog(data: FilePreviewData): HTMLElement {
  TestBed.configureTestingModule({
    providers: [
      provideAquaIcons(),
      { provide: MAT_DIALOG_DATA, useValue: data },
      { provide: MatDialogRef, useValue: { close: vi.fn() } },
    ],
  });
  const fixture = TestBed.createComponent(FilePreviewDialogComponent);
  fixture.detectChanges();
  return fixture.nativeElement as HTMLElement;
}

function findAction(el: HTMLElement): HTMLButtonElement {
  return el.querySelector(
    "mat-dialog-actions button:not([matButton='filled'])",
  ) as HTMLButtonElement;
}

describe("FilePreviewDialogComponent", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    TestBed.resetTestingModule();
  });

  it("labels the button by what it does: a file with only an address opens in a new tab, a file with bytes is downloaded", () => {
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    const image = renderDialog({
      name: "chart.png",
      alt: "Image from the trajectory: out/chart.png",
      imageSrc: "/api/attachments/abc",
      rawFile: { uri: "/api/attachments/abc", name: "chart.png" },
    });
    // The title is the name of the file; the sentence is the text of the
    // image for a screen reader.
    expect(image.querySelector("h2")?.textContent?.trim()).toBe("chart.png");
    expect(image.querySelector("img")?.getAttribute("alt")).toBe(
      "Image from the trajectory: out/chart.png",
    );
    const openInTab = findAction(image);
    expect(openInTab.textContent?.trim()).toBe("Open in new tab");
    openInTab.click();
    expect(open).toHaveBeenCalledWith(
      "/api/attachments/abc",
      "_blank",
      "noopener,noreferrer",
    );

    TestBed.resetTestingModule();
    const click = vi
      .spyOn(HTMLAnchorElement.prototype, "click")
      .mockImplementation(() => {});
    const text = renderDialog({
      name: "notes.txt",
      textContent: "Hello.",
      rawFile: { bytes: btoa("Hello."), name: "notes.txt" },
    });
    const download = findAction(text);
    expect(download.textContent?.trim()).toBe("Download");
    download.click();
    expect(click).toHaveBeenCalledTimes(1);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("names the button in the sentence of a file without a preview", () => {
    const linked = renderDialog({
      name: "clip.mp4",
      mimeType: "video/mp4",
      rawFile: { uri: "https://example.com/clip.mp4" },
    });
    expect(linked.querySelector(".fallback")?.textContent).toContain(
      "Use Open in new tab to see it.",
    );

    TestBed.resetTestingModule();
    const held = renderDialog({
      name: "clip.mp4",
      mimeType: "video/mp4",
      rawFile: { bytes: "AAAA" },
    });
    expect(held.querySelector(".fallback")?.textContent).toContain(
      "Use Download to open it locally.",
    );
  });
});
