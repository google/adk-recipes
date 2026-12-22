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

import fs from "node:fs";
import path from "node:path";
import * as sass from "sass";
import { describe, expect, it } from "vitest";

const WEB_ROOT = path.resolve(process.cwd());
const ROOT_STYLES = path.join(WEB_ROOT, "src", "styles.scss");
const LICENSES_DIR = path.join(WEB_ROOT, "public", "licenses");

describe("Self-hosted variable fonts and OFL licenses", () => {
  it("compiles Google Sans Flex rond + wdth subsets and Google Sans Code without the 1.4MB full file", () => {
    const { css } = sass.compile(ROOT_STYLES, {
      loadPaths: [path.join(WEB_ROOT, "node_modules")],
    });

    expect(css).toContain("Google Sans Flex Display");
    expect(css).toContain("google-sans-flex-latin-rond-normal.woff2");
    expect(css).toContain("google-sans-flex-latin-wdth-normal.woff2");
    expect(css).toContain("google-sans-code-latin-wght-normal.woff2");
    expect(css).not.toContain("google-sans-flex-latin-full-normal.woff2");
    expect(css).not.toContain("google-sans-flex-latin-wght-normal.woff2");
  }, 15_000);

  it("ships OFL 1.1 license texts for every bundled font family under public/licenses/", () => {
    const flexLicense = path.join(LICENSES_DIR, "google-sans-flex-OFL.txt");
    const codeLicense = path.join(LICENSES_DIR, "google-sans-code-OFL.txt");

    expect(fs.existsSync(flexLicense), "google-sans-flex-OFL.txt exists").toBe(
      true,
    );
    expect(fs.existsSync(codeLicense), "google-sans-code-OFL.txt exists").toBe(
      true,
    );
    expect(fs.readFileSync(flexLicense, "utf8")).toContain(
      "SIL OPEN FONT LICENSE Version 1.1",
    );
    expect(fs.readFileSync(codeLicense, "utf8")).toContain(
      "SIL OPEN FONT LICENSE Version 1.1",
    );
  });
});
