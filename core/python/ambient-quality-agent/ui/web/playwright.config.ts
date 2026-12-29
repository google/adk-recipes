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
import os from "node:os";
import path from "node:path";
import { defineConfig, devices } from "@playwright/test";
import {
  buildProcessEnv,
  DEFAULT_MOCK_PORT,
  DEFAULT_UI_PORT,
  getDatasetDir,
  PYTHON_BIN,
  SRC_DIR,
  TOOLS_DIR,
  UI_DIR,
} from "./e2e/helpers/mock-stack";

const EXTERNAL_BASE_URL = process.env["AQUA_BASE_URL"]?.trim();
const BASE_URL = EXTERNAL_BASE_URL || `http://127.0.0.1:${DEFAULT_UI_PORT}`;
const MOCK_URL = `http://127.0.0.1:${DEFAULT_MOCK_PORT}`;
const DATASET_DIR = getDatasetDir();

const SYSTEM_CHROME = "/usr/bin/google-chrome";
const CHROME_EXECUTABLE =
  process.env["PLAYWRIGHT_CHROME_EXECUTABLE"] ??
  (fs.existsSync(SYSTEM_CHROME) ? SYSTEM_CHROME : undefined);

const MOCK_BOOT_SCRIPT = [
  "import os, pathlib, sys",
  "sys.path.insert(0, os.environ['AQUA_TOOLS_DIR'])",
  "import mock_aqa_data as d, mock_aqa_server as s",
  "out = pathlib.Path(os.environ['AQUA_E2E_DATASET_DIR'])",
  "out.mkdir(parents=True, exist_ok=True)",
  "d.main(['--out', str(out / 'default.json'), '--days', '30', '--runs-per-day', '4', '--seed', '7'])",
  "d.main(['--out', str(out / 'failure-zero.json'), '--days', '7', '--runs-per-day', '2', '--seed', '7', '--failure-rate', '0'])",
  "d.main(['--out', str(out / 'drop-all.json'), '--days', '7', '--runs-per-day', '2', '--seed', '7', '--drop-rate', '1'])",
  "raise SystemExit(s.main(['--dataset', str(out / 'default.json'), '--host', '127.0.0.1', '--port', os.environ['AQUA_E2E_MOCK_PORT'], '--settle-seconds', '2', '--no-schedule', '--latency-ms', '20']))",
].join("; ");

export default defineConfig({
  testDir: "./e2e",
  outputDir: path.join(os.tmpdir(), `aqua-e2e-results-${DEFAULT_UI_PORT}`),
  timeout: 45_000,
  expect: { timeout: 10_000 },
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env["CI"],
  retries: 0,
  reporter: [["list"]],
  globalTeardown: "./e2e/helpers/global-teardown.ts",
  use: {
    baseURL: BASE_URL,
    actionTimeout: 10_000,
    launchOptions: CHROME_EXECUTABLE
      ? { executablePath: CHROME_EXECUTABLE }
      : undefined,
  },
  projects: [
    {
      name: "chromium",
      use: {
        ...devices["Desktop Chrome"],
        viewport: { width: 1440, height: 900 },
      },
    },
  ],
  webServer: EXTERNAL_BASE_URL
    ? undefined
    : [
        {
          command: `exec "${PYTHON_BIN}" -c "${MOCK_BOOT_SCRIPT}"`,
          url: `${MOCK_URL}/healthz`,
          reuseExistingServer: false,
          timeout: 120_000,
          env: buildProcessEnv({
            AQUA_TOOLS_DIR: TOOLS_DIR,
            AQUA_E2E_DATASET_DIR: DATASET_DIR,
            AQUA_E2E_MOCK_PORT: String(DEFAULT_MOCK_PORT),
          }),
        },
        {
          command: `exec "${PYTHON_BIN}" app.py`,
          cwd: UI_DIR,
          url: `${BASE_URL}/healthz`,
          reuseExistingServer: false,
          timeout: 60_000,
          env: buildProcessEnv({
            PYTHONPATH: `${SRC_DIR}${path.delimiter}${UI_DIR}`,
            AGENT_ADK_BASE_URL: MOCK_URL,
            AQA_BACKEND: "adk",
            PORT: String(DEFAULT_UI_PORT),
          }),
        },
      ],
});
