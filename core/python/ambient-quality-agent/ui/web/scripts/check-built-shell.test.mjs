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

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const SCRIPTS_DIR = path.dirname(fileURLToPath(import.meta.url));
const CHECK_SCRIPT = path.join(SCRIPTS_DIR, "check-built-shell.mjs");
const SOURCE_SHELL = path.join(SCRIPTS_DIR, "..", "src", "index.html");

const FONT_SUBSETS = [
  "google-sans-flex-latin-rond-normal",
  "google-sans-flex-latin-wdth-normal",
  "google-sans-code-latin-wght-normal",
];

/** Runs the check on a bundle made of the source shell and the given fonts. */
function runCheckOnBundle(fontNames) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "aqua-built-shell-"));
  try {
    fs.copyFileSync(SOURCE_SHELL, path.join(dir, "index.html"));
    fs.writeFileSync(
      path.join(dir, "styles.css"),
      fontNames
        .map((name) => `@font-face { src: url(${name}.woff2); }`)
        .join("\n"),
    );
    fs.mkdirSync(path.join(dir, "licenses"));
    for (const license of [
      "google-sans-flex-OFL.txt",
      "google-sans-code-OFL.txt",
    ]) {
      fs.writeFileSync(path.join(dir, "licenses", license), "OFL");
    }
    return spawnSync(
      process.execPath,
      [CHECK_SCRIPT, path.join(dir, "index.html")],
      { encoding: "utf8" },
    );
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

describe("check-built-shell font checks", () => {
  it("passes a bundle that loads the three font subsets", () => {
    const result = runCheckOnBundle(FONT_SUBSETS);
    assert.equal(result.status, 0, result.stderr);
  });

  it("fails a bundle without one of the font subsets", () => {
    const result = runCheckOnBundle(FONT_SUBSETS.slice(1));
    assert.equal(result.status, 1);
    assert.match(result.stderr, /google-sans-flex-latin-rond-normal/);
  });

  for (const wholeFile of [
    "google-sans-flex-latin-full-normal",
    "google-sans-flex-latin-wght-normal",
  ]) {
    it(`fails a bundle that loads ${wholeFile}`, () => {
      const result = runCheckOnBundle([...FONT_SUBSETS, wholeFile]);
      assert.equal(result.status, 1);
      assert.match(result.stderr, new RegExp(wholeFile));
    });
  }
});
