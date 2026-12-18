# TimesFM Forecast Agent

An ADK agent that forecasts business time series with
[TimesFM](https://github.com/google-research/timesfm) and tells you whether
the forecast is worth using. You point it at a BigQuery table, or try it out
on a public one. It asks a few questions (what to forecast, per what, how far
ahead, and whether running out costs more than overstock) and checks that the
data can support the forecast. You choose how far back to test it, and each
choice gets its own quality check. It then tests TimesFM against three simple
methods (seasonal naive, a moving average and ARIMA) on a rolling backtest and
on a final test window it never saw. You get the forecast with a P10 to P90
range, an HTML dashboard, a PDF report and a short written reading whose
numbers are checked against the computed facts.

Every number comes from code. Gemini reads your messages and writes the
summary from a fixed set of facts; the choices you are offered, the checks and
the forecasts come from code. Steps that cost money or need judgement (every
BigQuery scan and a data-quality warning) wait for your approval.

A finished setup can be saved and re-run on new data in a later session. The
report of a re-run names the previous run and the date its data ended, under
"How the last forecast did".

This differs from `contrib/java/time-series-forecasting`, which calls BigQuery
`AI.FORECAST` through MCP Toolbox: here TimesFM runs in the agent's process,
every forecast is backtested against baselines, and a quality gate can stop a
run.

## Architecture

![Architecture diagram: you reach one agent container through the ADK web UI or an A2A client. Inside it, five steps run in order (questions, scan approval, data and quality check, backtest and forecast, report) and call BigQuery, Cloud Storage and Gemini on Vertex AI.](agent_pattern.webp)

The recipe is one container (the dashed box), built from the root
[`Dockerfile`](Dockerfile). The dashed arrow is the free dry run that comes
before every scan. TimesFM is installed as its
[README](https://github.com/google-research/timesfm#from-pypi) describes
(`timesfm[torch]`), with CPU-only PyTorch, and runs inside the agent's own
process: the model is loaded once per container and reused for every later
forecast. The image build downloads the TimesFM 2.5 weights from Hugging Face
and keeps them in the image, so a running container never contacts Hugging
Face.

## How it works

The agent is an ADK 2.0 `Workflow` graph, built in
[`app/agent.py`](app/agent.py). Every message runs the graph once, and session
state (the current step, the pending question or approval, the setup) carries
the conversation from one message to the next.

- **Reading the message:** `read_turn` turns the message into a structured
  intent. Clear replies (an option number, yes or no, `status`) skip Gemini.
  `route_turn` then picks the next node from the intent and the current step.
- **Setup and data:** `intake_step` asks for the BigQuery table first, then
  the setup questions one at a time; the try-out option skips them.
  `prepare_data` loads the data (a dry run and a scan cap first) and runs the
  quality check; after the setup questions it also asks how far back to test.
  BigQuery is the only data source: a file attached in the chat is not read,
  and the agent says so.
- **Approval gates:** every BigQuery scan and a quality warning wait for a
  yes or no (`resume_gate`, `decline_gate`). Before a scan, a free dry run
  shows the table, the estimated size and the estimated cost; nothing is
  billed before the yes, and a no runs nothing. An estimate above the cap
  (`BQ_MAX_BYTES`, which a setup can lower but not raise) is refused
  outright, and the query runs with that cap as its hard limit. A setup that
  runs again on an unchanged table reuses its saved snapshot, with no scan
  and no question. To let small scans run without asking, set
  `BQ_AUTO_APPROVE_BYTES` above 0: scans estimated at or below it run
  unasked (0, the default, always asks). A quality stop offers fixes instead
  of a forecast.
- **Forecast:** `start_forecast` backtests TimesFM and the baselines and
  saves the results. TimesFM runs in the agent's process, on CPU.
- **Report:** `write_reading` asks Gemini for the summary, and
  `check_reading` sends it back (at most twice) if it uses a number that is
  not in the results, then falls back to a template. `publish_report` attaches
  the HTML and PDF to the chat.

## Real-world scenario

The try-out forecasts weekly liquor sales in dollars, 4 weeks ahead, for the
20 items with the largest sales, on data from 2021 on, in
`bigquery-public-data.iowa_liquor_sales.sales`, a table of the
[BigQuery public datasets](https://docs.cloud.google.com/bigquery/public-data).

### Example run

Recorded on 10 December 2026 in the recipe's container, with
`MODEL_NAME=gemini-4-neon` and `BQ_MAX_BYTES=5000000000`; the numbers depend
on the data in the table that day. After `hello` and
`Let's start a new forecast`, `1` at the table question picks the try-out.
Before any data is read, the agent shows the setup and what the scan would
cost, and waits:

```text
**Try-out setup** on `bigquery-public-data.iowa_liquor_sales.sales`: weekly `sale_dollars` per `item_description` (the largest 20 series), from 2021-01-01 on, 4 weeks ahead, tested on the last 13 weeks. Rows with negative values are left out.

**BigQuery scan approval required:**
- **Table:** `bigquery-public-data.iowa_liquor_sales.sales`
- **Estimated scan:** 1.33 GB (1,332,163,211 bytes)
- **Estimated on-demand cost:** ~$0.0083 USD

Reply **yes** (approve) to run this query or **no** (decline) to change filters.
```

Only the free dry run had happened by then: the project's job history showed
no job. After `yes`, one query ran under the cap (1,332,740,096 bytes
billed), the quality check passed (20 series, history through 2026-04-27),
and the backtest and the forecast finished in the same reply, 38.45 seconds
after the `yes`. `Please show me the forecast status and report` then built
the report: expected total 10,092,763 (P10 to P90 range 7,383,177 to
13,773,014), verdict "the model earned its place", a reading written by
Gemini, the HTML dashboard and the PDF report as attachments, and this
comparison:

| Method | Final Test Error | Rolling Backtest Error | Status |
|---|---:|---:|---|
| TimesFM 2.5 | 21.3% | 20.1% | Winner |
| Seasonal naive | 27.5% | 26.3% |  |
| Moving average (8 periods) | 29.3% | 28.8% |  |
| ARIMA | 26.9% | 26.8% |  |

In a separate run of the same setup, the optional TimesFM 3.0 scored 20.6%
(final test) and 19.0% (rolling backtest), 6.3 and 7.4 points below the best
baseline; it is opt-in, and its weights are under
`timesfm-non-commercial-license-v1.0` and not in the default image. When a
baseline wins instead, the verdict is "a comparison method beat TimesFM;
treat this forecast with caution". A `no` at the card runs no query and
offers changes to the setup instead.

## Requirements

Before you begin, ensure you have:
- **uv** 0.9.8 or later: Python package manager -
  [Install](https://docs.astral.sh/uv/getting-started/installation/)
- A Google Cloud project with billing and the Vertex AI and BigQuery APIs
  enabled: the data comes from BigQuery and Gemini runs on Vertex AI.
- The [gcloud CLI](https://cloud.google.com/sdk/docs/install) with
  Application Default Credentials (`gcloud auth application-default login`).

## Setup

> **Note**: All commands below must be run from the recipe root directory (`contrib/python/timesfm-forecast-agent/`).

1. Install required packages. `uv.lock` leaves PyTorch out: the second
   command adds its CPU-only build. Repeat it after a later `uv sync`.
   ```bash
   uv sync
   uv pip install --torch-backend cpu torch==2.15.0
   ```

2. Copy `.env.example` to `.env` and replace the two placeholder values:
   ```bash
   cp .env.example .env
   ```

   | Variable | Default | Purpose |
   | --- | --- | --- |
   | `GOOGLE_CLOUD_PROJECT` | placeholder | Project that runs Gemini and pays for BigQuery scans |
   | `TFA_BUCKET` | placeholder | Cloud Storage bucket for snapshots, runs, reports and saved setups |
   | `TFA_LOCAL_GCS_ROOT` | empty | A folder here keeps those files on local disk instead; `TFA_BUCKET` is then a folder name, such as `local` |
   | `MODEL_NAME` | `gemini-4-neon` | Gemini model that reads your messages and writes the reading |
   | `BQ_MAX_BYTES` | `50000000000` | Largest scan, in bytes, the agent will run |

## Run

Start the ADK web UI, then open `http://localhost:8000` and pick `app`:

```bash
uv run adk web .
```

On your first `adk web`, the ADK CLI asks "Enable telemetry? [Y/n]" before
it starts. The first forecast downloads the TimesFM 2.5 weights (about 900 MB).

Send any first message, for example `hello`. The agent answers with a setup
check (configuration, TimesFM, BigQuery) and, once all three pass, a menu
whose first choice is "Start a new forecast". Answer with the number of an
option or in your own words. The first question is the table, given as
`project.dataset.table`; its one option is the try-out of the
[example run](#example-run), which bills one scan of about 1.3 GB to your
project after your yes. `status` returns the report. After a report,
`save setup as <name>` saves the setup, `saved setups` or `rerun <name>` uses
a saved one, and `new forecast` starts again.

## Deploy

`deployment/deploy.sh` deploys the recipe to Cloud Run as one private
service (4 CPUs, 8 GiB, `--no-allow-unauthenticated`). It creates the bucket
and the agent's service account, builds the root `Dockerfile` with Cloud
Build and grants `roles/run.invoker` to `TFA_INVOKERS` (default: you):

```bash
GOOGLE_CLOUD_PROJECT=<project> \
TFA_INVOKERS=user:<you@your-domain>,group:<team@your-domain> \
deployment/deploy.sh
```

A2A clients send `Authorization: Bearer <Google ID token>`; the agent card is
at `/a2a/app/.well-known/agent-card.json`. For the ADK web UI, run the proxy
command the script prints and browse to `http://localhost:8080`:

```bash
gcloud run services proxy tfa-agent --project <project> --region <region> --port 8080
```

`deployment/deploy.sh delete` removes the service, its service account and
the images; the bucket is kept.

## Running Tests

The unit tests need no credentials and no PyTorch: stand-ins replace TimesFM,
BigQuery and Gemini, and `tests/unit/synthetic_data.py` generates the datasets.

```bash
uv run pytest
```

The integration test runs the try-out with real BigQuery and TimesFM. It
needs credentials and PyTorch, and bills one query of about 1.3 GB:

```bash
GOOGLE_CLOUD_PROJECT=<billing project> \
uv run pytest tests/integration/test_live_iowa.py -s
```

## Commands

| Command | Description |
| ------- | ----------- |
| `uv run adk web .` | Start the ADK web UI |
| `uv run uvicorn app.fast_api_app:app --port 8080` | Start the FastAPI server the container runs (ADK web UI, A2A) |
| `uv run pytest` | Run the unit and runnability tests |

## License

The recipe is Apache-2.0. TimesFM 2.5 weights (the default) are Apache-2.0.
TimesFM 3.0 weights are under `timesfm-non-commercial-license-v1.0`
(non-commercial, non-production use only) and are used only if you opt in.
