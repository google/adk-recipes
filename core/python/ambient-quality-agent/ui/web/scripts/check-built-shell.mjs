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

// Checks the built shell after `npm run build`:
// 1. Its first <script> must be src/index.html's viewer storage script,
//    classic and unchanged, so it still runs before anything else the build
//    put in the page.
// 2. It keeps `<meta name="aqua-trusted-types" content="1">` so `ui/app.py`
//    enables strict Trusted Types headers.
// 3. No external CDN font links remain in the built shell.
// 4. The built CSS loads the self-hosted font subsets and not the whole
//    Google Sans Flex file.
// 5. The font licenses are in the bundle.
//
// Usage: node scripts/check-built-shell.mjs [built index.html]

import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const WEB = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const SCRIPT = /<script\b([^>]*)>([\s\S]*?)<\/script>/;

const builtPath =
  process.argv[2] ?? path.resolve(WEB, "../static_v2/index.html");
const source = readFileSync(path.resolve(WEB, "src/index.html"), "utf8");
const built = readFileSync(builtPath, "utf8");

const sourceMatch = source.match(SCRIPT);
if (!sourceMatch) {
  console.error("src/index.html is missing the viewer storage <script>.");
  process.exit(1);
}
const [, , storageScript] = sourceMatch;
const [, attributes = "", firstBuilt] = built.match(SCRIPT) ?? [];

if (
  !storageScript.includes('meta[name="aqua-viewer"]') ||
  firstBuilt !== storageScript ||
  /\b(type|src)\s*=/.test(attributes)
) {
  console.error(
    `${builtPath}: the first <script> is not src/index.html's viewer storage ` +
      "script as a classic inline script; in viewer mode something could " +
      "read the browser's real storage before it runs.",
  );
  process.exit(1);
}

if (!/<meta\s+name="aqua-trusted-types"\s+content="1"\s*\/?>/i.test(built)) {
  console.error(
    `${builtPath}: missing <meta name="aqua-trusted-types" content="1"> tag.`,
  );
  process.exit(1);
}

if (/https:\/\/fonts\.(?:googleapis|gstatic)\.com/i.test(built)) {
  console.error(
    `${builtPath}: external font CDN links are forbidden; fonts must be self-hosted.`,
  );
  process.exit(1);
}

const builtDir = path.dirname(builtPath);
const cssFiles = readdirSync(builtDir).filter((f) => f.endsWith(".css"));
const cssBundle = cssFiles
  .map((f) => readFileSync(path.join(builtDir, f), "utf8"))
  .join("\n");

for (const fontFragment of [
  "google-sans-flex-latin-rond-normal",
  "google-sans-flex-latin-wdth-normal",
  "google-sans-code-latin-wght-normal",
]) {
  if (!cssBundle.includes(fontFragment)) {
    console.error(
      `${builtDir}: built CSS is missing expected self-hosted font subset "${fontFragment}".`,
    );
    process.exit(1);
  }
}

// The whole Flex file holds every axis and is about 1.4 MB; the app loads the
// two subsets above.
for (const fontFragment of [
  "google-sans-flex-latin-full-normal",
  "google-sans-flex-latin-wght-normal",
]) {
  if (cssBundle.includes(fontFragment)) {
    console.error(
      `${builtDir}: built CSS loads the font file "${fontFragment}", which the app must not ship.`,
    );
    process.exit(1);
  }
}

for (const licenseFile of [
  "licenses/google-sans-flex-OFL.txt",
  "licenses/google-sans-code-OFL.txt",
]) {
  if (!existsSync(path.join(builtDir, licenseFile))) {
    console.error(
      `${builtDir}: missing bundled font license "${licenseFile}".`,
    );
    process.exit(1);
  }
}

console.log(
  `${builtPath}: viewer storage script runs first, Trusted Types meta preserved, self-hosted fonts and OFL licenses verified.`,
);
