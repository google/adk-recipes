// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import { svelte } from "@sveltejs/vite-plugin-svelte";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vite";

const TARGET =
  process.env.ADK_COMPUTER_USE_SERVER_URL || "http://127.0.0.1:4848";

export default defineConfig({
  base: "./",
  plugins: [svelte()],
  build: {
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
    rollupOptions: {
      input: {
        main: fileURLToPath(new URL("./index.html", import.meta.url)),
        computerUse: fileURLToPath(
          new URL("./computer-use.html", import.meta.url),
        ),
      },
    },
  },
  server: {
    proxy: {
      "/api": { target: TARGET },
      "/ws": { target: TARGET, ws: true },
      "/host": { target: TARGET, ws: true },
      "/frames": { target: TARGET, ws: true },
    },
  },
});
