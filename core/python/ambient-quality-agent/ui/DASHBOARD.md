# The AQuA dashboard service

`app.py` — a FastAPI service that serves the dashboard's front end and the
`/api/*` routes behind it. It reuses the web stack `adk web` already ships
(FastAPI + Starlette + uvicorn) and the shared wire client, so on top of
`google-adk` it adds essentially no backend dependencies.

**This file is the service.** What the dashboard *shows* — the views, the
charts, the state machines — is the Angular app in `web/`, documented in
[`web/README.md`](web/README.md). What this directory is as a deployable is
[`README.md`](README.md).

```
ui/
├── app.py                  FastAPI: the /api/* routes, and the bundle at /
├── routers/                modular FastAPI routers (dashboard, insights, investigations, config, chat) and their shared runtime
├── web/                    the front end: Angular 22 + Angular Material 22
├── openapi.json            exported OpenAPI 3.1 contract for /api/* routes
├── agents-cli-manifest.yaml
├── Dockerfile              a Node stage builds web/ into static_v2/
├── pyproject.toml
├── uv.lock
├── README.md               what this directory is, as an agents-cli project
└── DASHBOARD.md            this file

src/ambient_quality_shared/  the wire client, shared with src/ambient_quality_cli
├── agent_client.py          AgentRuntimeClient (deployed) + AdkHttpClient (local)
└── protocol.py              the command routes and their request bodies, shared with AQuA
```

This directory and the shared package are staged into one build context — by
`agents-cli deploy` via [`extension/acli_ui.py`](../extension/acli_ui.py), or by
[`deploy_ui_cloud_run.sh`](deploy_ui_cloud_run.sh) — and the Dockerfile fails the build if the
shared package is missing. Running by hand needs `PYTHONPATH` pointed at
`src/`, which `tools/local_ui.sh` sets.

## Serving the front end

`npm run build` writes the bundle to `ui/static_v2`, and that bundle is the
whole of what `/` serves:

- `/` returns the shell with `Cache-Control: no-cache`, strict Trusted Types
  CSP, COOP, and `ETag`/304 support; any unclaimed SPA path falls through to
  the shell so the Angular router can match it;
- root-level hashed JS/CSS chunks and `media/` font files are served with
  `Cache-Control: public, max-age=31536000, immutable`, `ETag`/304 support,
  and GZip compression; missing static asset files return 404 JSON rather than
  the HTML shell;
- `/v2/*` answers 308 to same-origin `/*` (preserving `root_path` and query
  strings), because insight permalinks already in circulation were built that
  way;
- with **no bundle**, `/` and deep links answer **503** with the command that
  builds one. The API keeps answering underneath, which is why a missing bundle
  is not an import error. An image without one is misbuilt; a checkout has none
  until the build has run once.

Everything to do with the bundle is registered *last* in `app.py`, on purpose:
FastAPI matches in registration order and the catch-all matches every path
there is, so declared any earlier it would shadow `/api/*`. `_API_DATA_PREFIXES` and
`_NOT_IMPLEMENTED_501` are the backstop against the failure that costs the most
to debug — a data request answered with a page of HTML, which `fetch` reads as
success and which then fails somewhere unrelated.

## Serving read-only

A host process that shows finished investigations serves
`build_read_only_dashboard_app(backend)`; its docstring in `app.py` is the
contract.

## How a click reaches AQuA

Each action POSTs one of AQuA's **command routes** over the shared client's
`post_command(path, payload)`, which calls the matching tool directly with **no LLM
roundtrip** and answers with the tool's result as JSON. The endpoints below
forward that JSON to the front end.

| action | route | tool |
| --- | --- | --- |
| list investigations | `POST /investigations/list` `{window}` | `list_investigations` |
| total them, over a period | `POST /investigations/stats` `{window}` | `get_investigation_stats` |
| per-day figures | `POST /investigations/daily` `{window}` | `get_daily_trends` |
| start one | `POST /investigations/schedule` | `schedule_investigation` |
| open one | `POST /investigations/get` `{"investigation_id"}` | `get_investigation` |
| list insights | `POST /insights/list` `{filters}` | `list_insights` |
| open one | `POST /insights/get` `{"insight_id", …}` | `get_insight` |
| dismiss / merge one | `POST /insights/{dismiss,merge}` | `dismiss_insight` / `merge_insight` |
| is monitoring working | `POST /health` | `get_ambient_health` |
| show configuration | `POST /config` | `show_config` |

The routes are defined in `ambient_quality_agent.core.command_routes` and
mounted on the container's app, so they are **not** env-configurable. The
table lists the reads and the actions of the lists. The Configuration page
reads the configuration with one route and saves the goal, the schedule, the
selector and the telemetry table with their own routes (see "Dashboard
endpoints"). Every other setting is fixed when AQuA is installed or when an
agent is attached.

Requests go out in parallel — `QueryCache` (`data/query-cache.ts`) owns the
fetching and deduplication, and there is no shared session of AQuA for two of
them to interleave on. A route can be reading BigQuery behind a full table
scan, so the front end keeps a client-side timeout and a **Try again** button
on every list.

### Dashboard endpoints

| endpoint | returns |
| --- | --- |
| `GET /api/config` | `{"config": {...}, "starter_selector"}` — the effective configuration and the SQL a new investigation selector starts from, plus `"demo": true` when AQuA serves generated data, as `make demo`'s mock does |
| `GET /api/health` | `{"verdict", "reason", ...}` — is monitoring working |
| `GET /api/agents` | `{"agents": [...], "default_agent_key"}` — the attached agents, for the selector of the agent |
| `GET /api/investigations` | `{"investigations": [...], "total", "next_page_token"}` for the table — one page: pages run from the newest, rows inside a page are oldest first; optional `status` (one status or several separated by commas), `pageSize` (1 to 100, default 50), `pageToken` and `page` (1-based) |
| `POST /api/investigations` | `{"investigation": {...}}` if one comes back, else `{"ok": true}`, or `{"error": ...}` |
| `GET /api/investigations/{investigation_id}` | `{"investigation": {...}}` for one investigation, events included |
| `POST /api/investigations/{investigation_id}/cancel` | `{"investigation": {...}}` with status `cancelled`, or `{"error": ...}` (409 if refused, 502 if AQuA is unreachable) |
| `GET /api/trajectories` | `{"investigation_trajectories": [...], "total", "next_page_token"}` — one page of the sampled trajectories, newest first; optional `investigationId`, `outcome` (`not_ingested`, `no_insight` or `in_an_insight`) and `pageToken` |
| `GET /api/investigations/{investigation_id}/trajectories/{trajectory_id}` | `{"trajectory_bundle": {...}}` — one trajectory, with `findings`, the stored findings about it across investigations (empty when none is stored, which does not mean it passed; null when that read failed); `trajectory_id` is one encoded segment and may contain `/` |
| `GET /api/investigations/{investigation_id}/attachments/{sha256}?trajectory_id=` | the bytes of one attachment the trajectory's manifest lists, or 404; optional `location`; see below |
| `GET /api/stats` | `{"stats": {...}, "window": {...}}` — investigations' counters, summed; optional `trigger` (`ambient` or `non_ambient`) |
| `GET /api/daily` | `{"days": [...]}` — per-day figures for the charts, with `investigations_done` and `investigations_failed` on each day; optional `trigger` (`ambient` or `non_ambient`) |
| `GET /api/insights` | `{"insights": [...], "total", "next_page_token", "daily_totals"}`; optional `status`, `investigationId` (each insight then carries `in_investigation`, its counts inside that investigation), `hasRootCause`, `day` (a UTC day, `YYYY-MM-DD`), `pageSize`, `pageToken` or `page` (1-based), `orderBy`, `q` (text the label contains or the id starts with, over every insight), and `dailyDays` with `dailyTrigger` (per-day figures; see below) |
| `GET /api/insights/{insight_id}` | `{"insight": {...}, "occurrences": [...], "next_page_token", "daily_totals"}`; `includeTraces=1` keeps the turns of the trajectory a stored example carries; optional `dailyDays` and `dailyTrigger` |
| `GET /api/unseen-insights?pairs=` | `{"unseen_insights": {...}}` — for each pair `later:earlier` of investigation ids (separated by commas), the count of insights the earlier investigation saw and the later one did not, keyed by the first id of the pair |
| `POST /api/insights/{insight_id}/dismiss` | `{"dismissed": true}` |
| `POST /api/insights/{insight_id}/merge` | `{"merged": true}` |
| `GET /api/source` | `{"available", "reason", ...}` — can a diagnosis cite code |
| `GET /api/schedule`, `PUT /api/schedule` | read or update the schedule of the agent and its switch |
| `POST /api/telemetry/check`, `PUT /api/telemetry`, `POST /api/telemetry/grants` | precheck BigQuery/GCS access, save telemetry settings, or record IAM grants |
| `POST /api/selector/check`, `PUT /api/selector` | dry-run and save an investigation selector |
| `GET /api/goal`, `PUT /api/goal`, `GET /api/goal/versions` | read, update, and list saved versions of the goal |
| `GET /api/memories`, `DELETE /api/memories/{memory_id}` | list or delete memories of AQuA |
| `GET /api/chats`, `GET /api/chats/{context_id}/tasks`, `PUT /api/chats/{context_id}/title`, `DELETE /api/chats/{context_id}` | list, load, rename, or delete stored chats |
| `GET /healthz`, `HEAD /healthz` | liveness probe |

`windowStart` / `windowEnd` (ISO instants, both optional) scope `/api/stats`,
`/api/daily`, `/api/investigations` and `/api/insights` to a period; with
neither, each covers everything it can see. The front end sends `windowStart`
on the two that aggregate, day-aligned — `src/app/lib/day-buckets.ts` says why.
On `/api/investigations` it sends both bounds of one UTC day when the reader
picks a day on the Investigations page, both bounds of a 14-day window on the
page of an investigation for the trends of its metrics, and neither otherwise;
it sends none on `/api/insights`.

`trigger` names a class of investigations, resolved by AQuA: `ambient` is
every automatic investigation (Scheduled and After deployment), `non_ambient`
every investigation started by a user (Manual and Custom). An investigation
started by a user can read trajectories an automatic one already read, so
per-day trajectory figures count the `ambient` class.

`dailyDays` (1 to 92) adds per-day figures to the insight routes, for that many
UTC days counted back from today, today included; `dailyTrigger` is the
`trigger` class they count. Each insight then carries `daily`, one entry per
day an investigation with evaluated trajectories saw it, and the response
`daily_totals`, one entry per day with such an investigation. An insight's share over some
days is the sum of its `estimated_trajectory_count` over the sum of
`daily_totals.days[].trajectories_scanned` of the same days.

`agent_key` selects the agent every route but `/api/agents` answers for; with
none, AQuA answers for its default agent. The front end keeps the
selected agent in the `agent` search parameter of every page
(`src/app/data/agent-context.ts`), scopes its query keys and its persisted cache by
it, and names it in the chat's A2A request metadata, where the chat agent's
`before_agent` binds the chat to it.

Every route degrades to `{"error": ...}` rather than a raw 5xx, so a failed read
renders as a named failure instead of an empty page. The attachment route is
the exception: it answers bytes, or a JSON error with 400, 404, 413 or 502.

### ATIF attachments

`GET /api/investigations/{investigation_id}/attachments/{sha256}?trajectory_id=`
serves one copy an ATIF trajectory's manifest lists. It first asks the engine
(`trajectories/attachment`) for the manifest entry. The engine returns it only
when `sha256` is in the `attachments` of the trajectory's stored copy for the
selected agent, and only when the entry names that agent's copy of those bytes
(`aqa-trajectory-files/<agent key>/<YYYY-MM-DD>/<sha256>`). When the same bytes are
listed for several parts with different media types, `location` picks the
part's entry; without it they are served as a download. The investigation id is
passed on so a read-only viewer's host can refuse investigations it does not
show.

With `AQA_JOBS_GCS_BUCKET` set, the dashboard then streams the object from the
jobs bucket itself (`attachment_reader.py`). Without it (a standalone run, or a
local dashboard against a deployed engine that was not given the bucket) and in
a read-only viewer, the engine returns the bytes in its answer, up to 16 MiB;
a larger copy is answered 413. `tools/local_ui.sh` passes on the caller's
`AQA_JOBS_GCS_BUCKET` and never reads one from AQuA's `.env`, since on
BigQuery deployments the bucket also moves the `/lha/contexts` routes from the
local agent to Cloud Storage (on `AQA_STORAGE_BACKEND=cloudsql`, `/lha/contexts`
always proxies to the agent API).

PNG, JPEG, GIF and WebP images are sent inline with their type; anything else
is sent as `application/octet-stream` with `Content-Disposition: attachment`.
Every response carries `X-Content-Type-Options: nosniff` and a sandboxing
`Content-Security-Policy`, so an HTML or SVG attachment cannot run in the
dashboard. `http://` and `https://` image parts are links in the document and
are never fetched by the dashboard or the engine.

The trajectory page (`src/app/features/trajectories/`) shows a trajectory
that is not a trajectory file as one folding transcript, one panel per turn,
with "Findings" and "How it was picked" beside it; `?insight=` puts
the finding of that insight first and makes the insight the way back. It opens
an ATIF document on its step view, with "Raw JSON" one click away and the
same side panel. Document
content is rendered as text, never as HTML or markdown. A stored image loads
lazily through this route and opens in the chat's image lightbox; other stored
parts are downloads; `http(s)` parts are links that open on click. The banner
names the metrics switched off for the trajectory as a whole; metrics switched
off for one item or a sub-agent are named in one line and shown by their badges.

## Configuration (env vars)

| var | meaning |
| --- | --- |
| `AGENT_ENGINE_RESOURCE_ID` | `projects/…/locations/…/reasoningEngines/…` of the deployed AQuA (the default) |
| `AGENT_ADK_BASE_URL` + `AQA_BACKEND=adk` | point at a locally served copy of the container's app for a fast dev loop |
| `AQA_STORAGE_BACKEND` | `bigquery` (default) or `cloudsql`; on `cloudsql`, `/lha/contexts*` proxies to the agent API instead of reading GCS |
| `AQA_STATIC_V2_DIR` | where the built bundle is, when it is not beside `app.py` |
| `GOOGLE_API_USE_CLIENT_CERTIFICATE=false` | disables client-certificate (mTLS) lookup, which breaks ADC token minting on machines with a device certificate |
| `PORT` | listen port (default 8080) |

## Run locally

`tools/local_ui.sh` covers both backends; which one you get depends on whether
you name an engine. Either way, build the front end first — `npm --prefix
ui/web ci && npm --prefix ui/web run build` — or `/` will tell you to.

**Against a deployed AQuA** — the region is read out of the resource name, so
there is nothing else to set:

```bash
AGENT_ENGINE_RESOURCE_ID=projects/<project-number>/locations/<region>/reasoningEngines/<id> \
  tools/local_ui.sh                # http://localhost:8080
```

Note this runs the **deployed** code of AQuA: a change on its side (an added
command route, say) needs a redeploy before the dashboard can exercise it, while
every UI-side change is picked up from the checkout.

**Against a local AQuA** — a fast iteration loop with no cloud round-trip, via
the `AdkHttpClient` backend. The script serves the container's own app
(`uvicorn ambient_quality_agent.fast_api_app:app`), which carries the command
and A2A routes, and shuts it down on exit:

```bash
GOOGLE_CLOUD_PROJECT=<your-project> tools/local_ui.sh
# UI on http://localhost:8080 -> local AQuA on http://localhost:8000 (app: ambient_quality_agent)
```

If you serve that app yourself in another terminal, the script detects it at
`$ADK_URL` and just launches the UI.

Overrides: `ADK_URL` (default `http://localhost:8000`), `ADK_APP` (default
`ambient_quality_agent`), `UI_PORT` (default `8080`).

**Against generated data** — a month of investigations and insights, no cloud,
no credentials, no model. This is the loop for front-end work, and the only one
with enough history to develop a visualization against:

```bash
make demo                        # http://localhost:8080/?tour; builds the bundle too
tools/mock_ui.sh                 # the same thing, with the env knobs to hand

MOCK_FAILURE_RATE=0 tools/mock_ui.sh   # a deployment where nothing fails
MOCK_DROP_RATE=1    tools/mock_ui.sh   # one where nothing survives ingestion
```

The last two are worth running before touching anything that reads the counters.
A healthy customer's deployment looks like them and a generated month never
does, so they are the states a visualization breaks in unnoticed.

`tools/mock_aqa_data.py` writes the deployment to JSON and
`tools/mock_aqa_server.py` serves it over the same command and A2A routes a
locally served AQuA answers, so the UI runs its ordinary `AGENT_ADK_BASE_URL`
path and nothing in it is mock-aware. The trajectory `run-42`, listed by the
newest occurrence of an insight, is an ATIF document: the step view with a stored
image, an `https` image, each kind of marker, failed calls, a sub-agent and a
context boundary, built from producer files by the real ingestion path
(`tools/mock_atif_fixture.py`). The mock serves its attachments' bytes; with
`AQA_JOBS_GCS_BUCKET` exported, the dashboard looks for them in that bucket
instead, where they are not.

Running `app.py` by hand works too, but **from `ui/`** — it imports
`ambient_quality_shared` as a top-level package, so that directory has to be the
working directory and `src/` has to be on the path:

```bash
cd ui
export AGENT_ENGINE_RESOURCE_ID=projects/…/locations/…/reasoningEngines/…
PYTHONPATH=../src GOOGLE_API_USE_CLIENT_CERTIFICATE=false \
  ../.venv/bin/python app.py
```

## Using AQuA from coding harnesses

To use AQuA **as a tool** inside coding harnesses (Anthropic **Claude
Code**, Google **Antigravity**), drive the same command routes from the command
line with `src/ambient_quality_cli/aqua_cli.py`.

## Viewer mode

A shell whose `<head>` holds `<meta name="aqua-viewer" content="1">` is
read-only: the front end hides chat, configuration and every control that
writes, and the shell's first inline script keeps `localStorage` and
`sessionStorage` in memory and hides IndexedDB and the Cache API. A host that
sends a Content-Security-Policy must allow that inline script, for example by
its hash. The script reaches only the page's own storage; the browser still
keeps the history entries' URLs, which name insights, investigations and
trajectories, and their `history.state`, and a service worker already
registered on the origin still sees every request. For sensitive data, use a
fresh browser profile or an incognito window, on a port no other app has used.
