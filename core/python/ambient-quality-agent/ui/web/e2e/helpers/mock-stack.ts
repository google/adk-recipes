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

import { type ChildProcess, spawn } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import type { ConsoleMessage, Page, Response } from "@playwright/test";

const REPO_ROOT = path.resolve(__dirname, "../../../..");
export const PYTHON_BIN =
  process.env["AQUA_E2E_PYTHON"] ?? path.join(REPO_ROOT, ".venv/bin/python");
const MAX_STDERR_CHUNKS = 100;

function pushBounded(buffer: string[], chunk: string): void {
  buffer.push(chunk);
  if (buffer.length > MAX_STDERR_CHUNKS) {
    buffer.splice(0, buffer.length - MAX_STDERR_CHUNKS);
  }
}
export const TOOLS_DIR = path.join(REPO_ROOT, "tools");
export const UI_DIR = path.join(REPO_ROOT, "ui");
export const SRC_DIR = path.join(REPO_ROOT, "src");

export const DEFAULT_MOCK_PORT = Number(
  process.env["AQUA_E2E_MOCK_PORT"] ?? "18001",
);
export const DEFAULT_UI_PORT = Number(
  process.env["AQUA_E2E_UI_PORT"] ?? "18081",
);

export type DatasetVariant = "default" | "failure-zero" | "drop-all";

const DATASET_ARGS: Record<DatasetVariant, string[]> = {
  default: ["--days", "30", "--runs-per-day", "4", "--seed", "7"],
  "failure-zero": [
    "--days",
    "7",
    "--runs-per-day",
    "2",
    "--seed",
    "7",
    "--failure-rate",
    "0",
  ],
  "drop-all": [
    "--days",
    "7",
    "--runs-per-day",
    "2",
    "--seed",
    "7",
    "--drop-rate",
    "1",
  ],
};

/** Returns the shared temporary directory where E2E mock datasets live. */
export function getDatasetDir(): string {
  return (
    process.env["AQUA_E2E_DATASET_DIR"] ??
    path.join(os.tmpdir(), `aqua-e2e-datasets-${DEFAULT_UI_PORT}`)
  );
}

/** Returns the full path to a generated mock dataset variant. */
function getDatasetPath(variant: DatasetVariant): string {
  return path.join(getDatasetDir(), `${variant}.json`);
}

/** Filters `process.env` to defined string values and overlays overrides. */
export function buildProcessEnv(
  overrides: Record<string, string>,
): Record<string, string> {
  const env: Record<string, string> = {};
  for (const [key, value] of Object.entries(process.env)) {
    if (value !== undefined) {
      env[key] = value;
    }
  }
  return { ...env, ...overrides };
}

/** Allocates an unused loopback TCP port on 127.0.0.1. */
async function allocatePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.unref();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      if (!address || typeof address === "string") {
        server.close(() => reject(new Error("Failed to allocate TCP port")));
        return;
      }
      const { port } = address;
      server.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

const activeChildren = new Set<ChildProcess>();

process.on("exit", () => {
  for (const child of activeChildren) {
    if (child.exitCode === null && !child.killed) {
      child.kill("SIGKILL");
    }
  }
});

function trackChild(child: ChildProcess): ChildProcess {
  activeChildren.add(child);
  child.once("exit", () => activeChildren.delete(child));
  return child;
}

async function stopChild(child: ChildProcess): Promise<void> {
  if (child.exitCode !== null || child.signalCode !== null) {
    activeChildren.delete(child);
    return;
  }
  await new Promise<void>((resolve) => {
    const forceKill = setTimeout(() => {
      if (child.exitCode === null) {
        child.kill("SIGKILL");
      }
    }, 3_000);
    child.once("exit", () => {
      clearTimeout(forceKill);
      activeChildren.delete(child);
      resolve();
    });
    child.kill("SIGTERM");
  });
}

async function waitForHealth(
  url: string,
  child: ChildProcess,
  stderrChunks: string[],
  timeoutMs = 30_000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (child.exitCode !== null) {
      throw new Error(
        `Process exited early with code ${child.exitCode} while waiting for ${url}.\n${stderrChunks.join("")}`,
      );
    }
    try {
      const res = await fetch(url);
      if (res.ok) return;
    } catch {
      // Server not listening yet.
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(
    `Timed out after ${timeoutMs}ms waiting for ${url}.\n${stderrChunks.join("")}`,
  );
}

/**
 * Generates any missing mock dataset variants in a single Python invocation.
 */
async function ensureDatasets(
  variants: readonly DatasetVariant[],
): Promise<void> {
  const dir = getDatasetDir();
  fs.mkdirSync(dir, { recursive: true });
  const missing = variants.filter((v) => !fs.existsSync(getDatasetPath(v)));
  if (missing.length === 0) return;

  const jobs = missing.map((variant) => ({
    out: getDatasetPath(variant),
    args: DATASET_ARGS[variant],
  }));

  const script = [
    "import json, os, sys",
    "sys.path.insert(0, os.environ['AQUA_TOOLS_DIR'])",
    "import mock_aqa_data as d",
    "for job in json.loads(os.environ['AQUA_DATASET_JOBS']):",
    "    d.main(['--out', job['out'], *job['args']])",
  ].join("\n");

  await new Promise<void>((resolve, reject) => {
    const stderr: string[] = [];
    const child = trackChild(
      spawn(PYTHON_BIN, ["-c", script], {
        cwd: REPO_ROOT,
        env: buildProcessEnv({
          AQUA_TOOLS_DIR: TOOLS_DIR,
          AQUA_DATASET_JOBS: JSON.stringify(jobs),
        }),
        stdio: ["ignore", "pipe", "pipe"],
      }),
    );
    child.stderr?.on("data", (chunk: Buffer) => stderr.push(chunk.toString()));
    child.once("error", reject);
    child.once("exit", (code) => {
      if (code === 0) resolve();
      else {
        reject(
          new Error(
            `Dataset generation exited with code ${code}:\n${stderr.join("")}`,
          ),
        );
      }
    });
  });
}

export interface RunningMockStack {
  baseUrl: string;
  mockUrl: string;
  stop: () => Promise<void>;
}

/**
 * Starts an isolated mock agent server and dashboard UI server (either full or
 * read-only viewer mode) on fresh loopback ports.
 */
export async function startMockStack(options: {
  dataset: DatasetVariant;
  mode?: "full" | "viewer";
}): Promise<RunningMockStack> {
  const { dataset, mode = "full" } = options;

  await ensureDatasets([dataset]);
  const datasetPath = getDatasetPath(dataset);
  const mockPort = await allocatePort();
  const uiPort = await allocatePort();
  const mockUrl = `http://127.0.0.1:${mockPort}`;
  const baseUrl = `http://127.0.0.1:${uiPort}`;

  const mockStderr: string[] = [];
  const mockChild = trackChild(
    spawn(
      PYTHON_BIN,
      [
        path.join(TOOLS_DIR, "mock_aqa_server.py"),
        "--dataset",
        datasetPath,
        "--host",
        "127.0.0.1",
        "--port",
        String(mockPort),
        "--settle-seconds",
        "1",
        // Hold the dataset still: no investigation is added while a test runs.
        "--no-schedule",
        "--latency-ms",
        "20",
      ],
      {
        cwd: REPO_ROOT,
        env: buildProcessEnv({}),
        stdio: ["ignore", "ignore", "pipe"],
      },
    ),
  );
  mockChild.stderr?.on("data", (chunk: Buffer) =>
    pushBounded(mockStderr, chunk.toString()),
  );

  try {
    await waitForHealth(`${mockUrl}/healthz`, mockChild, mockStderr, 30_000);
  } catch (err) {
    await stopChild(mockChild);
    throw err;
  }

  const uiStderr: string[] = [];
  const uiEnv = buildProcessEnv({
    PYTHONPATH: `${SRC_DIR}${path.delimiter}${UI_DIR}`,
    AGENT_ADK_BASE_URL: mockUrl,
    AQA_BACKEND: "adk",
    PORT: String(uiPort),
  });

  const viewerScript = [
    "import os, uvicorn",
    "import app as ui_app",
    "from ambient_quality_shared.agent_client import build_client_from_env",
    "viewer = ui_app.build_read_only_dashboard_app(build_client_from_env())",
    "uvicorn.run(viewer, host='127.0.0.1', port=int(os.environ['PORT']), log_level='warning')",
  ].join("\n");

  const uiArgs = mode === "viewer" ? ["-c", viewerScript] : ["app.py"];
  const uiChild = trackChild(
    spawn(PYTHON_BIN, uiArgs, {
      cwd: UI_DIR,
      env: uiEnv,
      stdio: ["ignore", "ignore", "pipe"],
    }),
  );
  uiChild.stderr?.on("data", (chunk: Buffer) =>
    pushBounded(uiStderr, chunk.toString()),
  );

  try {
    await waitForHealth(`${baseUrl}/healthz`, uiChild, uiStderr, 30_000);
  } catch (err) {
    await Promise.all([stopChild(uiChild), stopChild(mockChild)]);
    throw err;
  }

  return {
    baseUrl,
    mockUrl,
    stop: async () => {
      await Promise.all([stopChild(uiChild), stopChild(mockChild)]);
    },
  };
}

export interface PageErrorTracker {
  pageErrors: string[];
  httpErrors: string[];
  consoleErrors: string[];
  assertClean: () => void;
}

/**
 * Attaches listeners to capture uncaught page errors, HTTP 4xx/5xx responses,
 * and console error messages.
 */
export function trackPageErrors(page: Page): PageErrorTracker {
  const pageErrors: string[] = [];
  const httpErrors: string[] = [];
  const consoleErrors: string[] = [];

  page.on("pageerror", (error: Error) => {
    pageErrors.push(error.stack ?? error.message);
  });
  page.on("response", (response: Response) => {
    if (response.status() >= 400) {
      httpErrors.push(`${response.status()} ${response.url()}`);
    }
  });
  page.on("console", (msg: ConsoleMessage) => {
    if (msg.type() !== "error") return;
    const url = msg.location().url ?? "";
    consoleErrors.push(`${msg.text()}${url ? ` (${url})` : ""}`);
  });

  return {
    pageErrors,
    httpErrors,
    consoleErrors,
    assertClean() {
      if (pageErrors.length > 0) {
        throw new Error(`Uncaught page errors:\n${pageErrors.join("\n")}`);
      }
      if (httpErrors.length > 0) {
        throw new Error(`HTTP 4xx/5xx responses:\n${httpErrors.join("\n")}`);
      }
      if (consoleErrors.length > 0) {
        throw new Error(`Console errors:\n${consoleErrors.join("\n")}`);
      }
    },
  };
}
