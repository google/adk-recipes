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

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const HEADER = `// Copyright 2026 Google LLC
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
// Generated from ui/openapi.json via \`npm run generate:openapi-types\`. Do not edit by hand.

`;

const checkOnly = process.argv.includes("--check");
const rootDir = path.resolve(import.meta.dirname, "..");
const openapiPath = path.resolve(rootDir, "..", "openapi.json");
const outPath = path.resolve(rootDir, "src/app/api/schema.d.ts");
const biomeBin = path.resolve(rootDir, "node_modules/.bin/biome");
const tmpOut = path.join(
  os.tmpdir(),
  `aqua-openapi-schema-${process.pid}.d.ts`,
);

/**
 * Formats TypeScript source using the local Biome binary.
 *
 * @param {string} source - Unformatted TypeScript source.
 * @param {string} filePath - Target path for Biome's language and config lookup.
 * @returns {string} Biome-formatted source.
 */
function formatWithBiome(source, filePath) {
  return execFileSync(biomeBin, ["format", `--stdin-file-path=${filePath}`], {
    cwd: rootDir,
    input: source,
    encoding: "utf8",
  });
}

try {
  execFileSync(
    path.resolve(rootDir, "node_modules/.bin/openapi-typescript"),
    [openapiPath, "-o", tmpOut],
    { cwd: rootDir, stdio: "inherit" },
  );
  const generated = formatWithBiome(
    HEADER + fs.readFileSync(tmpOut, "utf8"),
    outPath,
  );
  if (checkOnly) {
    const existing = fs.existsSync(outPath)
      ? fs.readFileSync(outPath, "utf8")
      : "";
    if (existing !== generated) {
      console.error(
        "src/app/api/schema.d.ts is out of date with ui/openapi.json. Run `npm run generate:openapi-types`.",
      );
      process.exit(1);
    }
    console.log("src/app/api/schema.d.ts is up to date.");
  } else {
    fs.writeFileSync(outPath, generated, "utf8");
    console.log("Wrote src/app/api/schema.d.ts.");
  }
} finally {
  fs.rmSync(tmpOut, { force: true });
}
