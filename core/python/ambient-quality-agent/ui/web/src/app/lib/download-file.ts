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

import { isSafeSameOriginPath } from "./markdown-renderer";

/**
 * Saves a blob as a file of the reader, through a link that exists only for
 * the click.
 *
 * @param blob - The content of the file.
 * @param name - The name of the file, with its extension.
 */
export function downloadBlob(blob: Blob, name: string): void {
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  document.body.appendChild(link);
  link.click();
  link.remove();
  URL.revokeObjectURL(url);
}

/** Downloads a file that carries its bytes, or opens a file that carries a
 *  same-origin or https address in a new tab. */
export function downloadFileSegment(file: {
  bytes?: string;
  uri?: string;
  mimeType?: string;
  name?: string;
}): void {
  if (file.bytes) {
    const bin = atob(file.bytes);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) {
      bytes[i] = bin.charCodeAt(i);
    }
    downloadBlob(
      new Blob([bytes], { type: file.mimeType || "application/octet-stream" }),
      file.name || "attachment",
    );
    return;
  }
  // A path such as `/\host` or `//host` leaves the origin, so only a path
  // that stays on it opens.
  if (
    file.uri &&
    (isSafeSameOriginPath(file.uri) || file.uri.startsWith("https://"))
  ) {
    window.open(file.uri, "_blank", "noopener,noreferrer");
  }
}
