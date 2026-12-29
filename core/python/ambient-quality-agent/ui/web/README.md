# AQuA Dashboard Frontend (`ui/web`)

Angular 22 + Angular Material 22 single-page application for the Ambient Quality Agent (AQuA) dashboard.

## Stack & Architecture

- **Framework:** Angular 22 (standalone components, zoneless change detection, signals) + Angular Material 22 (Material 3 theming via `--mat-sys-*` and `--app-*` tokens; see [DESIGN.md](./DESIGN.md)).
- **Fonts & Icons:** Self-hosted Google Sans Flex, Google Sans Code (OFL-1.1 licenses in `public/licenses/`, served under `licenses/`), and the Material Symbols Rounded icons the app uses, bundled as SVG paths (`src/app/shared/icons.generated.ts`, generated from the list in `scripts/generate-icons.mjs`). Zero external font or icon CDN requests.
- **Security:** Strict Trusted Types (`<meta name="aqua-trusted-types" content="1">`, `safevalues` HTML sanitization for Markdown, PrismJS DOM token rendering without `innerHTML`, and same-origin attachment proxying).
- **Caching & Read-Only Viewer Mode:**
  - `QueryCache` (`src/app/data/query-cache.ts`) is a signal-based LRU cache with generation-guarded fetches, `localStorage` persistence (`aqua.query-cache.v2`), exponential retry backoff on transient errors, and hidden-tab polling pause for active investigations.
  - Read-only viewer mode activates when the server injects `<meta name="aqua-viewer" content="1">` into `index.html`, hiding chat, configuration, and mutation controls. The prefetch then reads only what the Overview opens with (the investigations and the open insights), and leaves out the goal, the memories and the configuration.
- **Layer architecture** (ESLint enforces downward-only import boundaries for `lib/`, `api/`, `data/`, `design/` + `shared/`, and per-feature isolation in `features/`):
  - `src/app/lib/`: pure TypeScript domain logic, formatters, ATIF/trajectory parsers, and A2A client helpers.
  - `src/app/api/`: HTTP client (`AquaHttpService`) and generated OpenAPI types (`schema.d.ts`).
  - `src/app/data/`: `AgentContext` (agent selection, theme, viewer mode), `QueryCache`, the dismissals that wait for their undo, and route reuse strategy.
  - `src/app/design/`: shared UI primitives (page frame, section sheets, summary tiles, the chart frame with the pass rate line and the bars per day, the pipeline and the share bar of a table row, status display, Markdown, code/diff blocks, confirm dialogs).
  - `src/app/shared/`: app-specific shared widgets and providers (icon registry, the media matcher that keeps fades under reduced motion, the run-investigation button, HITL cards, the table of insights and the line under an insight label).
  - `src/app/shell/`: collapsible navigation rail (52 px strip, 288 px expanded) with the search and the selector of the agent, phone top bar, the Search dialog, the welcome dialog, and the interactive guided tour (`TourService`, `TourOverlayComponent`).
  - `src/app/features/`: lazy-loaded feature routes: `home` (Overview), `investigations`, `trajectories`, `insights`, `chat`, and `config`.

## Routes

Agent-scoped views accept an optional `?agent=<agent_key>` query parameter to select an attached agent.

| Path | View |
| --- | --- |
| `/` | Overview: four tiles (pass rate, open insights, evaluated, monitoring), "Running now", the pass rate per day beside "Open insights by agent", the ask bar, the table "What is failing now" and "Latest investigations"; the period in the header is 14, 31 or 90 days (`?days=`) |
| `/investigations` | "Needs attention", "Investigations per day", "Pipeline", and the table of investigations with the "Failed or stalled" filter, a day filter and pages (`?attention=1`, `?day=`, `?page=`) |
| `/investigations/:investigationId` | One investigation: what it read as a sentence with its pipeline, the insights seen in it, the metrics, and closed panels "Trajectories", "Counters by stage", "Warnings" and "Raw investigation" |
| `/investigations/:investigationId/trajectories/:trajectoryId` | One trajectory: a folding transcript with "Findings" and "How it was picked" beside it (`?insight=` puts the findings of that insight first and marks Insights in the rail). A trajectory file (ATIF) keeps its step view and Raw JSON viewer |
| `/insights` | The open insights in a sortable single-line table with the `New` badge, the `Diagnosed` status, `Sub-agent`, compact `Age` (`Today`, `2d`, `31d`), and merged `Impact` (directional delta beside the share, with trajectory counts on hover) or 31-day impact (`?period=31d`), grouped by state or sub-agent (`?group=agent`), with search, the "Not diagnosed" filter and merge; the resolved ones in a closed panel (`?subagent=`, `?hasRootCause=false` for "Not diagnosed", `?q=`, `?investigationId=`) |
| `/insights/:insightId` | One insight: its impact with its change and the last 31 days in two tiles, "What went wrong", "Diagnosis" (the root cause and the proposed fix), "Impact per day", "Evidence", and "Copy as bug report" |
| `/c` | Chat: one chat with AQuA and the list of chats (`/api/chats*`) |
| `/c/:contextId` | One chat, by its link |
| `/config` | A summary row and four groups: what AQuA reads (telemetry table, selector), what it looks for (goal), when it runs (schedule, alerts) and what it knows (source snapshot, memory); "Installation settings" in a closed panel |
| `/dev/gallery` | Component showcase (available in dev mode or on localhost outside viewer mode) |
| `/**` | Not-found fallback page |

## Development

Requires Node 26 (see `.nvmrc`). Biome rules live in the repository root `biome.json`.

```bash
cd ui/web
npm ci
npm run dev       # ng serve on :3000, proxying /api, /lha, /a2a, /.well-known to :8080 (proxy.conf.json)
```

### Build & Quality Gates

```bash
npm run build      # Builds production bundle into ../static_v2 and runs scripts/check-built-shell.mjs
npm run test:unit  # Runs Vitest unit tests once (ng test --no-watch)
npm run check      # OpenAPI drift, icon sync, design guard, script tests, tsc, Vitest, ESLint, Biome, knip
npm run knip       # Unused files/exports/dependencies check (also the last step of check)
npm run test:e2e   # Playwright E2E + layout/WCAG 2.2 AA audit against mock BFF stack
```

#### E2E Prerequisites

`npm run test:e2e` boots the local mock agent and FastAPI BFF automatically. Before running it:

1. Install the Python environment at the repository root (`uv sync` so `.venv/bin/python` exists, or set `AQUA_E2E_PYTHON`).
2. Build the frontend bundle once (`npm run build`).
3. Ensure Chrome is installed at `/usr/bin/google-chrome`, set `PLAYWRIGHT_CHROME_EXECUTABLE`, or install Playwright's Chromium (`npx playwright install chromium`).

### Regenerating Derived Files

- **OpenAPI TypeScript schema:** Run `python tools/export_ui_openapi.py` from the repo root, then `npm run generate:openapi-types`.
- **Material Symbols icons:** `npm run generate:icons`.

### E2E Environment Overrides

- `AQUA_E2E_PYTHON`: Python interpreter path for the mock and BFF servers (defaults to `<repo>/.venv/bin/python`).
- `PLAYWRIGHT_CHROME_EXECUTABLE`: custom Chromium/Chrome binary path.
- `AQA_STATIC_V2_DIR`: alternate built bundle directory to test against.
- `AQUA_E2E_MOCK_PORT`, `AQUA_E2E_UI_PORT`: ports of the mock agent (default `18001`) and of the BFF (default `18081`); set both to run the suite from two checkouts on one machine.
- `AQUA_E2E_DATASET_DIR`: directory for the generated mock data sets (defaults to a directory under the system temp directory, removed after the run).
- `AQUA_BASE_URL`: run against a dashboard that is already up at this URL; the suite then starts no servers.

### Package Overrides

- **`openapi-typescript` (`typescript: "$typescript"`):** shares the workspace's TypeScript 6 compiler until `openapi-typescript` widens its declared peer range; `npm run check:openapi-types` verifies generated output as part of `npm run check`.
- **`parse5` (`^8.1.1`):** overrides the nested `parse5@7.3.0` transitive dependency under `jsdom@26.1.0` to resolve `GHSA-wp8c-jm64-5g84`. Remove once `jsdom` is upgraded to `>=31.3.0` (blocked on Vitest `jsdom` Blob compatibility).
