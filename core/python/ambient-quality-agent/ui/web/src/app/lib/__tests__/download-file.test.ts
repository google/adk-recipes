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

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { downloadBlob, downloadFileSegment } from "../download-file";

describe("download-file", () => {
  const createUrl = URL.createObjectURL;
  const revokeUrl = URL.revokeObjectURL;
  /** What the link held at the click: the link is gone after it. */
  let clicked: { href: string; download: string; attached: boolean }[];

  beforeEach(() => {
    clicked = [];
    URL.createObjectURL = vi.fn(() => "blob:saved");
    URL.revokeObjectURL = vi.fn();
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      clicked.push({
        href: this.href,
        download: this.download,
        attached: this.isConnected,
      });
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    URL.createObjectURL = createUrl;
    URL.revokeObjectURL = revokeUrl;
  });

  it("saves a blob under its name and leaves no link and no URL behind", () => {
    const blob = new Blob(["{}"], { type: "application/json" });

    downloadBlob(blob, "trajectory.json");

    expect(URL.createObjectURL).toHaveBeenCalledWith(blob);
    expect(clicked).toEqual([
      { href: "blob:saved", download: "trajectory.json", attached: true },
    ]);
    expect(document.querySelector("a[download]")).toBeNull();
    expect(URL.revokeObjectURL).toHaveBeenCalledWith("blob:saved");
  });

  it("saves a file that carries its bytes, with a name and a type when it has none", () => {
    downloadFileSegment({ bytes: btoa("hi"), name: "note.txt" });
    downloadFileSegment({ bytes: btoa("hi") });

    expect(clicked.map((link) => link.download)).toEqual([
      "note.txt",
      "attachment",
    ]);
    const blobs = vi
      .mocked(URL.createObjectURL)
      .mock.calls.map(([blob]) => blob as Blob);
    expect(blobs.map((blob) => blob.type)).toEqual([
      "application/octet-stream",
      "application/octet-stream",
    ]);
    expect(blobs[0]?.size).toBe(2);
  });

  it("opens an address on this origin or an https address, and no other", () => {
    const open = vi.spyOn(window, "open").mockImplementation(() => null);

    downloadFileSegment({ uri: "/api/artifacts/a.png" });
    downloadFileSegment({ uri: "https://example.com/a.png" });
    expect(open.mock.calls).toEqual([
      ["/api/artifacts/a.png", "_blank", "noopener,noreferrer"],
      ["https://example.com/a.png", "_blank", "noopener,noreferrer"],
    ]);

    open.mockClear();
    for (const uri of [
      // A browser reads each of these as an address on another host.
      "/\\evil.example/a.png",
      "//evil.example/a.png",
      "/v2//evil.example/a.png",
      "http://example.com/a.png",
      "javascript:alert(1)",
      "",
    ]) {
      downloadFileSegment({ uri });
    }
    expect(open).not.toHaveBeenCalled();
    expect(clicked).toEqual([]);
  });
});
