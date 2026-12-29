# <img src="assets/aqua_256px.png" alt="Ambient Quality Agent logo" title="Ambient Quality Agent (AQuA)" width="36" height="36" align="absmiddle" /> Ambient Quality Agent (AQuA)

Continuous observability and autonomous quality diagnosis for production ADK agents.

![Ambient Quality Agent Demo](assets/aqua-ui.gif)

---

## Table of Contents

* [Overview](#overview)
* [Features](#features)
* [Architecture overview](#architecture-overview)
* [Deployment options](#deployment-options)
* [Prerequisites](#prerequisites)
* [Quickstart](#quickstart)
  * [Option 1: AQuA standalone](#option-1-aqua-standalone)
  * [Option 2: AQuA deployed alongside your agent](#option-2-aqua-deployed-alongside-your-agent)
  * [Remove AQuA](#remove-aqua)
* [Usage](#usage)
  * [Via aqua CLI](#via-aqua-cli)
  * [Via Web UI](#via-web-ui)
* [ATIF trajectory files](#atif-trajectory-files)
* [Run locally](#run-locally)
* [Usage analytics](#usage-analytics)
* [Feedback](#feedback)

## Overview

AQuA is an ADK agent that runs beside your deployed agents and reads production
conversations from BigQuery telemetry or ATIF trajectory files without requiring
changes to your agent's code. On a schedule, after deployments, or on demand, it
evaluates those sessions with LLM session review, custom Python checks, or
Gemini platform metrics and groups recurring defects into deduplicated insights.
Through a web dashboard, the `agents-cli aqua` CLI, and a coding-agent skill,
you can explore failing traces, track quality trends, and diagnose root causes
against your agent's source snapshot.

## Features

- **Multiple telemetry sources:** Reads conversations from the ADK [BigQuery
  Agent Analytics plugin](https://adk.dev/integrations/bigquery-agent-analytics/)
  (`big_query`), Cloud Telemetry [linked BigQuery datasets
  (`_AllSpans`)](https://docs.cloud.google.com/trace/docs/analytics-query-linked-dataset)
  (`cloud_ops`), [`agents-cli` default
  telemetry](https://google.github.io/agents-cli/guide/observability/cloud-trace/)
  (`cloud_logging`), and ATIF (Agent Trajectory Interchange Format) trajectory
  files under a Cloud Storage prefix or, in a standalone run, a local directory
  (`atif_files`).
- **Scheduled, deployment-triggered, and on-demand trace evaluation:** Runs
  investigations on a schedule, after each deployment of the observed agent, or
  on demand (`agents-cli aqua schedule-investigation`), or over a custom
  conversation slice you describe in chat.
- **Session review and custom metrics:** Reviews each conversation with an LLM
  against the agent's configuration and your evaluation goal, runs deterministic
  Python checks you publish (`agents-cli aqua metrics publish`), or scores
  sessions with evaluation metrics in Gemini platform.
- **Deduplicated insights across runs:** Groups failures into insights with
  status (`NEW`, `RECURRING`, `RESOLVED`), occurrence history, and failing
  conversation traces, so a recurring problem appears once with its history
  instead of as a new finding on every run.
- **Web dashboard for insights and traces:** Explores insights, failing
  conversation traces and tool calls, investigation runs, daily trends, and
  evaluation settings, and includes a chat interface. Runs on Cloud Run behind
  Identity-Aware Proxy (IAP), or locally with `make standalone` and `make demo`.
- **Root-cause analysis and agent memory:** Diagnoses insights in chat or from
  the CLI against the observed agent's published source snapshot and proposes
  fixes, while retaining facts you ask AQuA to remember about your agent.
- **Flexible `agents-cli` integration and coding-agent skill:** Installs as an
  [agents-cli extension](https://google.github.io/agents-cli/guide/extensions/)
  without changing your agent's code. Deploy AQuA beside an `agents-cli` agent
  (`--apply-aqua`, `--deploy-aqua`), or attach an existing agent to an AQuA
  deployed on its own (`agents-cli aqua attach`). Includes the
  `agents-cli-aqua` skill so a coding agent can deploy AQuA, inspect insights,
  and fix defects.

## Architecture overview

AQuA deploys alongside your observed agent (Agent Runtime, Cloud Run, or GKE)
without requiring changes to its code. Triggered by Cloud Scheduler, deployment
updates, or on-demand requests, the AQuA engine on Agent Runtime reads
conversations from your agent's telemetry source (Cloud Trace, a Cloud Logging
BigQuery sink, BigQuery Agent Analytics, or ATIF files in Cloud Storage),
evaluates them with Gemini and the Vertex AI Eval API, and stores insights,
investigation runs, and archived traces in its own BigQuery dataset and Cloud
Storage buckets. Developers explore findings and run interactive root-cause
diagnosis through the Cloud Run web dashboard or the `agents-cli aqua` CLI.

![AQuA architecture overview](assets/aqua-architecture.png)

## Deployment options

AQuA can be deployed to Google Cloud in two ways depending on how you manage
your agents:

| Option | Best for | What gets deployed |
|---|---|---|
| **AQuA standalone** *(recommended)* | Observing one or many existing agents (including agents in other GCP projects, on Agent Runtime, Cloud Run, GKE, or emitting ATIF files) without touching their repos | One independent AQuA instance (`aqua-solo-aqua`) managed from an AQuA checkout; agents are connected with `agents-cli aqua attach` |
| **AQuA deployed alongside your agent** | Pairing AQuA's lifecycle directly with a single `agents-cli` agent project and its CI/CD pipeline | AQuA installed as an `agents-cli` extension (`extensions/aqua/`) inside your agent's repo, provisioned and deployed alongside the agent via `--apply-aqua` and `--deploy-aqua` |

- **AQuA standalone:** Deploy AQuA once on its own from a checkout of this
  repository, then attach any number of agents to it. A single standalone AQuA
  instance can observe agents across different projects and deployment targets
  and requires no changes to the observed agent's repository.
- **AQuA deployed alongside your agent:** Add AQuA as an
  [agents-cli extension](https://google.github.io/agents-cli/guide/extensions/)
  in your agent's repository. Your agent's `infra single-project` and `deploy`
  commands gain opt-in `--apply-aqua` and `--deploy-aqua` flags, the first
  deploy attaches your agent automatically, and later deploys publish source
  snapshots for root-cause analysis.

Includes the `agents-cli-aqua` skill so a coding agent can deploy AQuA, validate
ATIF trajectories, inspect insights, and fix defects.

To try AQuA against an existing agent or local ATIF files **without deploying
AQuA infrastructure**, see [Run locally](#run-locally).

## Prerequisites

- Python 3.11 to 3.13
- [`uv`](https://docs.astral.sh/uv/) and `npm`
- [agents-cli](https://google.github.io/agents-cli/) 1.10 or later
- Terraform
- Google Cloud CLI `gcloud` 586.0.0 or later
- A Google Cloud project that belongs to an organization, with
  `GOOGLE_CLOUD_PROJECT` set and Application Default Credentials configured
  (`gcloud auth application-default login`).
  - **Dashboard access:** The dashboard runs on Cloud Run behind Identity-Aware
    Proxy (IAP), which uses the organization's managed OAuth client. Nobody can
    open it until they are listed in `TF_VAR_ui_iap_members` or granted
    `roles/iap.httpsResourceAccessor`. Without an organization, set
    `TF_VAR_ui_iap_enabled=false` and open the dashboard through
    `agents-cli aqua ui-proxy`.
  - **Cloud Trace telemetry (`cloud_ops`):** The user running `attach` needs
    `roles/observability.editor` and `bigquery.datasets.get` (for example
    `roles/bigquery.metadataViewer`).

## Quickstart

### Option 1: AQuA standalone

Deploy AQuA on its own, then attach one or more observed agents.

#### 1. Get AQuA

Clone `google/adk-recipes` and move into the AQuA directory:

```sh
git clone --depth=1 --branch ambient-quality-agent/v0.6.1 \
  https://github.com/google/adk-recipes.git
cd adk-recipes/core/python/ambient-quality-agent
```

#### 2. Provision and deploy AQuA

Set who may open the web dashboard, apply AQuA's Terraform, and deploy the
engine and dashboard:

```sh
export GOOGLE_CLOUD_PROJECT="your-gcp-project"
export TF_VAR_ui_iap_members='["user:you@example.com"]'

agents-cli infra single-project --project="${GOOGLE_CLOUD_PROJECT}"          # plan
agents-cli infra single-project --project="${GOOGLE_CLOUD_PROJECT}" --apply  # apply
agents-cli deploy --project="${GOOGLE_CLOUD_PROJECT}"
agents-cli aqua info --ui-url                                                # dashboard URL
```

#### 3. Attach an observed agent

A standalone AQuA investigates nothing until you attach an agent. Pass
`--dry-run` first if you want to preview the attachment plan and IAM commands
before applying them.

- **Agent on Agent Runtime** (discovers the agent name and Cloud Trace telemetry
  automatically):

  ```sh
  agents-cli aqua attach \
    --observed-agent-resource projects/<project>/locations/<region>/reasoningEngines/<id>
  ```

- **Agent on Cloud Run or GKE** (name the agent and its telemetry table):

  ```sh
  agents-cli aqua attach <agent_name> \
    --telemetry-source cloud_logging \
    --telemetry-dataset <telemetry_dataset_id> \
    --telemetry-table gen_ai_client_inference_operation_details \
    --telemetry-location <region>
  ```

- **Agent writing ATIF files to Cloud Storage:**

  ```sh
  agents-cli aqua attach <agent_name> \
    --telemetry-source atif_files \
    --atif-uri gs://<bucket>/<prefix>/
  ```

#### 4. Publish source code for root-cause analysis *(optional)*

To let AQuA cite your agent's source code and propose fixes when diagnosing
insights, publish a snapshot of the observed agent's repository:

```sh
agents-cli aqua publish-source <agent_key> \
  --source-root /path/to/observed-agent-repo \
  --observed-agent-resource projects/<project>/locations/<region>/reasoningEngines/<id>
```

`<agent_key>` can be found by running `agents-cli aqua list-agents`

Pass `--dry-run` first to preview packed file and byte counts (`.gcloudignore`
is respected, falling back to `.gitignore` when absent), or pass
`--revision <revision>` to pin a specific revision of the engine. You can also
pass `--source-root` directly to `agents-cli aqua attach` in step 3.

*(If your observed agent is an `agents-cli` project with the AQuA extension
installed, attach it once from the agent's directory using
`agents-cli aqua attach --aqua-resource projects/<project>/locations/<region>/reasoningEngines/<aqua-id>`
— using the ID from `agents-cli aqua info --resource` in the AQuA checkout — and
every subsequent `agents-cli deploy` will publish the new revision's source
snapshot automatically.)*

#### 5. Check your agent observability settings

For AQuA to evaluate conversations from Cloud Trace (`cloud_ops`) or Cloud
Logging (`cloud_logging`), the observed agent must record message content.
Recommended environment variables on the observed agent:

| Variable | Recommended value | Why |
|---|---|---|
| `OTEL_SEMCONV_STABILITY_OPT_IN` | `gen_ai_latest_experimental` | Enables the experimental GenAI OpenTelemetry conventions required for `EVENT_ONLY` capture |
| `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` | `EVENT_ONLY` | Records prompts, model replies, and tool payloads as log events without bloating spans (under the experimental conventions, the legacy value `true` falls back to `NO_CONTENT`) |
| `OTEL_TRACES_SAMPLER` | `always_on` | Keeps traces for requests forwarded unsampled (such as A2A traffic on Agent Runtime) |

If your observed agent is deployed with `agents-cli`, set these from the
observed agent's repository and send new traffic (changes are not retroactive):

```sh
agents-cli deploy --update-env-vars \
  OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental,OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=EVENT_ONLY,OTEL_TRACES_SAMPLER=always_on
```

#### 6. Verify and run an investigation

```sh
agents-cli aqua list-agents
agents-cli aqua schedule-investigation --wait
```

### Option 2: AQuA deployed alongside your agent

Install AQuA as an extension inside an existing `agents-cli` agent project so
both deploy together.

#### 1. Add the AQuA extension

Run these commands from your agent's `agents-cli` project root:

```sh
agents-cli extension add google/adk-recipes#core/python/ambient-quality-agent \
  --ref ambient-quality-agent/v0.6.1
agents-cli install
```

The extension is vendored into `extensions/aqua/`. Commit `extensions/aqua/`,
`agents-cli-extensions.yaml`, and `.agents/skills/agents-cli-aqua/` so CI
deploys the pinned revision. The extension adds AQuA to three commands:

| Command | What AQuA adds |
|---|---|
| `agents-cli infra single-project --apply-aqua` | AQuA's Terraform, applied after your agent's infrastructure |
| `agents-cli deploy --deploy-aqua` | The AQuA engine and its dashboard, deployed after your agent |
| `agents-cli aqua` | The AQuA CLI, configured for this project's deployment |

Without `--apply-aqua` and `--deploy-aqua`, `infra single-project` and `deploy`
work on your agent alone.

#### 2. Provision and deploy alongside your agent

```sh
export GOOGLE_CLOUD_PROJECT="your-gcp-project"
export TF_VAR_ui_iap_members='["user:you@example.com"]'

agents-cli infra single-project --project="${GOOGLE_CLOUD_PROJECT}" --apply-aqua          # plan
agents-cli infra single-project --project="${GOOGLE_CLOUD_PROJECT}" --apply-aqua --apply  # apply
agents-cli deploy --project="${GOOGLE_CLOUD_PROJECT}" --deploy-aqua
agents-cli aqua info --ui-url                                                             # dashboard URL
```

#### 3. Verify and run an investigation

The first `agents-cli deploy --deploy-aqua` automatically attaches your agent
to AQuA using its Cloud Trace spans (`cloud_ops`), creating the `_Trace` bucket
and BigQuery link if they do not exist. To read the `agents-cli` logging sink
instead, run `agents-cli aqua attach --telemetry-source cloud_logging`.

```sh
agents-cli aqua show-config
agents-cli aqua schedule-investigation --wait
```

### Remove AQuA

- **Standalone:** Run `agents-cli infra single-project --project="${GOOGLE_CLOUD_PROJECT}" --destroy --apply` from the AQuA checkout.
- **AQuA deployed alongside your agent:** Run `agents-cli infra single-project --project="${GOOGLE_CLOUD_PROJECT}" --apply-aqua --destroy --apply` from your agent's project.

Your observed agent's own infrastructure is left in place, along with the
`_Trace` bucket and its BigQuery link, which other readers of the project's
spans may use.

## Usage

You can interact with AQuA either from the command line or through its web
dashboard.

### Via aqua CLI

The query subcommands of `agents-cli aqua` print JSON (pipe output into `jq` to
filter fields):

- **`agents-cli aqua show-config`** — Prints AQuA's effective configuration for
  the attached agent, including its telemetry source, dataset and table,
  schedule settings, and `usage_analytics.enabled`. Use this to verify an
  attachment before running an investigation.
- **`agents-cli aqua schedule-investigation --wait`** — Starts an on-demand
  investigation and prints the investigation record, including status, summary,
  and trace counters. Pass `--wait` to poll until the run reaches a terminal
  status; omit it to return immediately while the durable job runs in the
  background.
- **`agents-cli aqua list-insights --status NEW`** — Lists deduplicated defects
  found across investigations, ordered by most recently seen. Pass `--status`
  (`NEW`, `RECURRING`, or `RESOLVED`) to filter by lifecycle state, or omit it
  to return all insights.
- **`agents-cli aqua get-insight <insight_id>`** — Returns the full record for a
  single insight, including its occurrence history, example failing trajectories
  with Cloud Trace links, and any recorded root-cause diagnosis. Pass
  `--no-traces` for a shorter summary without per-trajectory entries.
- **`agents-cli aqua list-memories`** — Lists the reference notes you asked AQuA
  to remember about your agent in chat (such as prompt locations or telemetry
  details), newest first. This command is read-only; memories are added only
  through chat.
- **`agents-cli aqua dump-traces --since 36h`** — Downloads AQuA's own exported
  OpenTelemetry spans over the requested UTC window into a zip archive
  containing NDJSON spans, schema, and replay metadata. Because it resolves the
  traces bucket from `.aqua/` Terraform state, it still works when the AQuA
  engine is offline.

### Via Web UI

AQuA includes a web dashboard hosted on Cloud Run where you can browse top
insights, inspect failing conversation traces, review investigation history and
trends, edit schedule and telemetry settings, and chat with AQuA for root-cause
diagnosis.

To get the dashboard URL (with Identity-Aware Proxy enabled, the default), run:

```sh
agents-cli aqua info --ui-url
```

Open the printed `run.app` URL in your browser and sign in with a Google account
listed in `TF_VAR_ui_iap_members` (or granted
`roles/iap.httpsResourceAccessor`).

If you deployed without IAP (`TF_VAR_ui_iap_enabled=false`), open an
authenticated local tunnel instead and visit the printed localhost URL
(`http://localhost:8080` by default):

```sh
agents-cli aqua ui-proxy
```

![AQuA Web UI dashboard](assets/aqua-dashboard.png)
## ATIF trajectory files

AQuA reads native ATIF (Agent Trajectory Interchange Format) `v1.0` to `v1.8`
files (and keeps unknown fields from later `1.x` versions) from a Cloud Storage
prefix or, in a standalone run, a local directory. Attach one prefix per
observed agent:

```sh
agents-cli aqua attach <agent_name> --dry-run \
  --telemetry-source atif_files --atif-uri gs://<bucket>/<prefix>/
agents-cli aqua attach <agent_name> --yes \
  --telemetry-source atif_files --atif-uri gs://<bucket>/<prefix>/
```

Validate local ATIF files offline before uploading:

```sh
uv run --no-project --with pydantic \
  skills/agents-cli-aqua/scripts/validate_atif.py path/to/run.atif.json
```

See the [ATIF trajectory guide](skills/agents-cli-aqua/references/atif.md) for
the directory layout, a minimal valid `ATIF-v1.8` example, Harbor
compatibility, error reporting, attachments (including PDFs and video), limits,
and current limitations.

## Run locally

`make standalone` runs AQuA from a checkout of this directory against your own
deployed agent, with nothing of AQuA deployed. It uses the real models, keeps
its storage in the agent process, and serves the dashboard on
http://localhost:8080. Its Application Default Credentials need Gemini platform
model access and read access to the observed agent's telemetry dataset (and,
for the `cloud_ops` and `cloud_logging` sources, to the bucket the rows point
into). For the `atif_files` source, they need read access to the bucket
instead, or, for a local directory, the user running AQuA needs read permission
on its files.

```sh
make install
cp .env.example src/ambient_quality_agent/.env   # set GOOGLE_CLOUD_PROJECT
make standalone
```

Then attach your agent once from a second terminal, as the
[agents-cli-aqua skill](skills/agents-cli-aqua/SKILL.md#deploy-aqua-on-its-own-and-attach-the-agent)
shows, with `AGENT_ADK_BASE_URL=http://localhost:8000 uv run python src/ambient_quality_cli/aqua_cli.py attach`
in place of `agents-cli aqua attach`. For trajectory files in a local
directory, with one `trajectory.atif.json` per run in `./runs/<run>/`:

```sh
AGENT_ADK_BASE_URL=http://localhost:8000 uv run python src/ambient_quality_cli/aqua_cli.py \
    attach my_agent --telemetry-source atif_files \
    --atif-uri ./runs --atif-glob '*/trajectory.atif.json'
```

`--atif-glob` matches paths relative to `--atif-uri`.

`make demo` shows the dashboard on a generated month of data, with no Google
Cloud project needed, and prints a link that opens the guided tour on it.

## Usage analytics

AQuA adds a product token, `google-agents-cli-aqua/VERSION`, to the
`User-Agent` and `X-Goog-Api-Client` headers of the Google Cloud API requests it
already makes from its engine, CLI (`agents-cli aqua`), and dashboard, alongside
the Google Cloud client libraries' own tokens without replacing them. Engine
requests append `+agent_runtime` on Agent Runtime or `+local` elsewhere,
based only on whether Agent Runtime set its engine ID variable; the engine ID
itself is never sent:

```text
google-agents-cli-aqua/0.1.0                # CLI, dashboard
google-agents-cli-aqua/0.1.0+agent_runtime  # engine on Agent Runtime
google-agents-cli-aqua/0.1.0+local          # engine elsewhere
```

The token adds no requests, is identical for everyone on a given release, and
carries no user, project, or engine identifier, prompts, model output, other
content, command names, or anything you type. Google uses it to measure how much
AQuA is used by release and where the engine runs, the same way the Google Cloud
client libraries, ADK, and `agents-cli` identify themselves in these headers.
Like those tokens, it identifies the software making the request, not you, and
has no separate opt-out. `agents-cli aqua show-config` reports whether the
running release sends it as `usage_analytics.enabled` in its JSON output.

## Feedback

Report bugs and suggestions as issues in
[google/adk-recipes](https://github.com/google/adk-recipes/issues).
