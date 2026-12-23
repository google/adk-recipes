# claims-triage-decisions

**Triage motor insurance claims with calibrated probabilities, and let code,
not a prompt, decide when a human looks.**

Most claims an insurer receives are routine: a scraped bumper, a cracked
windscreen, reported on time, clearly covered. A few need an adjuster: a
policy exclusion, a late report, a photo that does not match the story, a
total loss. A handful need the special investigations unit (SIU). The hard
part of automating triage is not reading the claim; it is knowing **how sure
you are** and drawing the line in a place you can defend to an auditor.

This recipe is an ADK 2.0 graph workflow built on the **Decisions API on
Vertex AI** (`gemini-decision-2`, Preview). One API call reads the whole
claim, the **policy PDF, the damage photo and the first notice of loss
(FNOL)**, and answers nine typed questions with a calibrated probability for
every option and a confidence score, with zero output tokens. A
deterministic gate applies per-question thresholds from config:

- **Straight-through:** covered, on time, consistent, minor, no fraud
  signals, every answer above its threshold. Approved by rule with a payout
  band.
- **Adjuster:** anything uncertain or high-stakes. A Gemini agent drafts a
  brief from the same evidence, citing policy clauses, what the photo shows
  and the probabilities behind each failing answer. An ADK 2.0
  `RequestInput` then pauses the workflow until a human adjuster decides.
- **SIU:** fraud indicators and a high fraud-risk score together.

Every claim gets an audit record: each answer's probabilities and
confidence, the threshold applied, the route and who made the final call.

The recipe ships 20 labelled synthetic claims (generated damage photos,
templated policy PDFs, no real data) and an eval that measures
straight-through rate, routing accuracy and escalation rate at several
threshold settings.

## Architecture

```mermaid
flowchart LR
    S((START)) --> L[load_claim<br/>function]
    L -- help --> H[list_claims<br/>function]
    L -- found --> D[decide<br/>function: ONE Decisions API call<br/>policy PDF + photo + FNOL]
    D --> G{gate<br/>function: thresholds<br/>from app/config.py}
    G -- straight_through --> T[straight_through<br/>function: approve + payout band]
    G -- adjuster --> B[adjuster_brief<br/>single_turn Agent, Gemini]
    B --> Q[request_adjuster<br/>function: RequestInput]
    Q --> C{check_adjuster<br/>function}
    C -- invalid --> Q
    C -- valid --> R[record<br/>function: audit record]
    G -- siu --> I[siu_referral<br/>function]
    T --> R
    I --> R
```

| Node | Type | What it does |
| --- | --- | --- |
| `load_claim` | function | Finds a bundled claim id (`CLM-001` … `CLM-020`) in the message. Otherwise routes to `list_claims`. |
| `decide` | function | Sends the policy PDF (`document` part), the photo (`image` part) and the FNOL record (`text` part) with the question policy in **one** Decisions API call. If the call fails it records the error and never invents probabilities. |
| `gate` | function | Applies the active gate profile and returns `Event(route=...)`. Shows every answer, its probability, the threshold and pass or fail. |
| `straight_through` | function | Approves with a payout band (claimed amount less the excess). |
| `adjuster_brief` | `Agent(mode="single_turn")` | Gemini on Vertex AI. A `before_model_callback` attaches the same policy PDF and photo to its request, so the brief can cite clause numbers and photo evidence. It does not decide the claim. |
| `request_adjuster` | function | Yields `RequestInput` with the brief and the reply schema, and pauses. |
| `check_adjuster` | function | Accepts only an explicit decision (`approve`, `deny`, `refer_siu`, `request_info`). Free text such as "do not approve" is rejected and the adjuster is asked again. |
| `siu_referral` | function | Refers the claim to the SIU by rule. |
| `record` | function | Writes the audit record to session state and the log and reports the outcome. |

The workflow is the `root_agent`, wrapped in `App(root_agent=..., name="app")`,
so `adk run app`, `adk web`, the FastAPI server, the A2A endpoints and the
Agent Engine adapter all serve the same graph.

### The question policy

One request asks all nine questions (`app/decisions.py`):

| Key | Type | Question |
| --- | --- | --- |
| `covered` | yes/no (`noul`) | Is the loss covered by the sections in this product, with no exclusion applying? |
| `within_reporting_window` | yes/no | Was it reported within 30 days (condition G1)? |
| `damage_consistent` | yes/no | Does the damage in the photo match the described incident? |
| `fraud_indicators` | yes/no | Does the claim show any of eight listed fraud indicators? |
| `damage_category` | choice | cosmetic, repairable or total loss |
| `coverage_section` | choice | fire and theft, accidental damage, glass or none |
| `route` | choice | straight-through, desk adjuster, field adjuster or SIU (the model's suggestion; the gate decides) |
| `severity` | score 0-4 | none, minor, moderate, major, severe |
| `fraud_risk` | score 0-3 | none, low, elevated, high |

### The gate

`app/gate.py` is a pure function of the answers, the claim and a
`GateConfig`. For each yes/no and choice question it compares the
**probability of the straight-through answer** with that question's
threshold: P(yes) for `covered`, P(no) for `fraud_indicators`,
1 − P(total loss) for `damage_category`, 1 − P(none) for
`coverage_section`, P(straight_through) for `route`. For the rubric scores it
checks the API's confidence and a limit on the expected score. A claimed
amount limit applies too. Three profiles live in `app/config.py`:

| Profile | Evidence threshold | Route | Score confidence | Max severity | Max fraud risk | Max amount | SIU when P(fraud indicators) and fraud-risk score reach |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `strict` | 0.95 | 0.9 | 0.8 | 2.0 | 0.5 | 1,000 | 0.5 and 1.5 |
| `balanced` (default) | 0.8 | 0.8 | 0.6 | 2.5 | 1.0 | 2,500 | 0.7 and 2.0 |
| `lenient` | 0.7 | 0.6 | 0.5 | 3.0 | 1.5 | 5,000 | 0.85 and 2.5 |

## Requirements

- Python 3.11+ and [uv](https://docs.astral.sh/uv/)
- A Google Cloud project with the Vertex AI API enabled, and Application
  Default Credentials (`gcloud auth application-default login`). No API keys
  are used.

## Setup

> **Note**: Run every command from the recipe root
> (`contrib/python/claims-triage-decisions/`).

1. Install the dependencies:

   ```bash
   uv sync
   ```

2. Copy `.env.example` to `.env` and set your project:

   ```bash
   cp .env.example .env
   gcloud auth application-default login
   ```

   | Variable | Default | Purpose |
   | --- | --- | --- |
   | `GOOGLE_CLOUD_PROJECT` | empty | Project billed for Vertex AI |
   | `GOOGLE_CLOUD_LOCATION` | `global` | The Decisions API is served only from `global` |
   | `GOOGLE_GENAI_USE_VERTEXAI` | `True` | Gemini on Vertex AI for the brief |
   | `MODEL_NAME` | `gemini-3.8-flash` | Model behind `adjuster_brief` |
   | `DECISION_MODEL` | `gemini-decision-2` | Decisions API model |
   | `GATE_PROFILE` | `balanced` | `strict`, `balanced` or `lenient` |

## Run

Start the API server, open the ADK dev UI at http://127.0.0.1:8000 and send
`Triage CLM-001`:

```bash
uv run uvicorn app.fast_api_app:app --reload
```

Or run it in the terminal:

```bash
uv run adk run app
```

Try one claim per route: `Triage CLM-001` (straight-through),
`Triage CLM-013` (late report, adjuster), `Triage CLM-019` (total loss,
field adjuster) and `Triage CLM-017` (SIU). Send anything else to list the
bundled claims.

An escalated claim stops at `request_adjuster` with the brief. Answer its
`adk_request_input` function call with JSON:

```json
{"decision": "deny", "notes": "Reported 85 days late (G1).", "adjuster_id": "adj-007"}
```

### Example: a straight-through claim (live run)

```text
Triaging CLM-001: Comprehensive Motor Policy, incident 2026-12-02, reported 2026-12-03, claimed 640 USD.

Gate (balanced profile): straight_through
| Question                | Answer                   | Confidence | P(straight-through answer) | Threshold | Gate |
| covered                 | yes (P(yes) 1.00)        | 1.00       | 1.00                       | 0.8       | pass |
| damage_consistent       | yes (P(yes) 0.99)        | 0.99       | 0.99                       | 0.8       | pass |
| fraud_indicators        | no (P(yes) 0.01)         | 0.99       | 0.99                       | 0.8       | pass |
| damage_category         | cosmetic (0.89)          | 0.89       | 1.00                       | 0.8       | pass |
| severity                | 1.77                     | 0.82       | 0.82                       | 0.6       | pass |
...
CLM-001: approved. Route straight_through, final call by rule.
Estimated payout band: 294 to 390 USD (claimed amount less the excess).
```

### Example: an escalated claim (live run)

`CLM-013` was reported 85 days after the incident. The gate escalates it
(`within_reporting_window: P(yes) 0.00`, `covered: P(yes) 0.63`) and the
brief agent writes, in part:

```text
### Adjuster brief
The insured claims $700 under policy POL-COMP-013 for driver-door dent damage
sustained in an office car park on 2026-09-20 but reported late on 2026-12-14.
...
* Within reporting window: General condition G1 mandates reporting within 30
  days; probability = 0.00, confidence = 1.00.
...
Suggested next step: Contact the policyholder to assess whether it was
reasonably possible to report sooner under condition G1, then decide whether
to admit the claim under Section 3 or decline it.
```

The adjuster replies `{"decision": "deny", ...}` and `record` writes an audit
record with `"decided_by": "adjuster"`.

## Results

Measured on 2026-12-18 with `gemini-decision-2` on the 20 bundled claims,
one Decisions API call per claim, then the gate replayed at each setting
(`uv run python tests/eval/run_eval.py`). Repeated live runs on the same
photos returned identical probabilities.

| Setting | Straight-through rate | Clean claims auto-paid | Routing accuracy | Escalation rate | Fraud cases sent to SIU | Wrongly auto-paid |
| --- | --- | --- | --- | --- | --- | --- |
| `strict` | 5% | 12% | 60% | 95% | 2/2 | none |
| `balanced` | 30% | 75% | 85% | 70% | 2/2 | none |
| `lenient` | 35% | 88% | 95% | 65% | 2/2 | none |

Sweeping only the evidence threshold (the six coverage and evidence
questions), with the other `balanced` limits fixed:

| Evidence threshold | 0.5 | 0.7 | 0.8 | 0.9 | 0.95 | 0.99 |
| --- | --- | --- | --- | --- | --- | --- |
| Straight-through rate | 35% | 35% | 30% | 20% | 15% | 0% |
| Routing accuracy | 90% | 90% | 85% | 75% | 70% | 55% |
| Wrongly auto-paid | none | none | none | none | none | none |

Eight of the 20 claims are clean, so 40% is the most a correct gate can
send straight through. At `balanced`, the three routing misses are all on
the safe side:

- `CLM-002` (a windscreen chip) went to an adjuster because
  `damage_consistent` was 0.71.
- `CLM-004` (a small dent from a wind-blown trolley) went to an adjuster.
  The decision model judged the small, sharp dent in the photo unlikely to
  match the story (`damage_consistent` 0.14, fraud-risk score 1.38), and no
  setting sends it straight through. Arguably that is what a cautious
  adjuster would say too.
- `CLM-015` (front damage photographed for a described rear impact) went to
  SIU rather than a desk adjuster, because the model also found fraud
  indicators (0.94) and a fraud-risk score of 2.28.

The yes/no answers against the labels:

| Question | Labelled claims | Accuracy | Mean confidence | Brier score |
| --- | --- | --- | --- | --- |
| `covered` | 19 | 89% | 0.92 | 0.078 |
| `within_reporting_window` | 20 | 100% | 1.00 | 0.000 |
| `damage_consistent` | 19 | 89% | 0.92 | 0.086 |
| `fraud_indicators` | 20 | 95% | 0.93 | 0.058 |

> **Caveat.** 20 synthetic claims are a demonstration, not a benchmark. The
> thresholds were chosen by looking at these same claims, so the numbers are
> optimistic. Calibrate on a held-out, labelled set of your own claims before
> trusting any threshold with money.

## Picking thresholds from a calibration curve

A threshold is only meaningful if the probability means what it says: of
the claims where the model says P(covered) = 0.9, about 90% should really be
covered. To choose thresholds for production:

1. Label a few hundred historical claims with the true answer to each
   yes/no question and the route an experienced adjuster chose.
2. Run them through `decide` once and keep the responses (the eval script
   does this with `--live`).
3. For each question, bucket the probabilities (0.0-0.1, …, 0.9-1.0) and plot
   the observed rate of "yes" in each bucket against the bucket's mean
   probability. Points on the diagonal mean the scores are calibrated; the
   Brier score above summarizes the same thing in one number.
4. Pick each threshold where the cost of a wrong auto-payment, times the
   error rate above that threshold, falls below the cost of an adjuster's
   time. Replay the gate offline at every candidate setting (thresholds do
   not change the model's answers, so this costs nothing) and check the
   wrongly-auto-paid count first, then the straight-through rate.
5. Re-check after any change to the question wording, the input (photo
   resolution, PDF layout) or the model version.

## When to use a decision model instead of generating JSON

Asking a generative model to "return JSON with `covered: true` and a
confidence" gives you a number the model wrote, not a probability: it is not
calibrated, it changes with the wording, and it costs output tokens. The
Decisions API scores every option of every question in one pass over the
input and returns the probabilities themselves. Use it when:

- the output is a fixed set of options or a rubric, and you need to know how
  sure the model is;
- a threshold, not a person, will act on the answer;
- you ask many questions about the same evidence (one call, one bill for the
  input);
- you need an audit trail of the evidence behind each decision.

Use a generative model for open-ended text: here, the adjuster brief. The
recipe keeps the two separate: the brief is never parsed for a decision, and
an adjuster's reply only counts if it is an explicit value.

## Cost per claim

Measured on the live runs above:

| Call | When | Tokens per claim |
| --- | --- | --- |
| Decisions API (`gemini-decision-2`) | Every claim | about 3,640 input tokens (about 2,050 text, 1,596 image: the photo plus the one-page policy PDF), 0 output tokens |
| Gemini brief (`MODEL_NAME`) | Escalated claims only | about 3,300 input tokens (JSON plus the same photo and PDF) and 350 output tokens; with the thinking level set to low, no thinking tokens were reported |

Multiply by the current rates on the
[Vertex AI pricing page](https://cloud.google.com/vertex-ai/generative-ai/pricing).
The Decisions API bills input tokens only. A straight-through claim costs one
Decisions API call and nothing else. Image tokens grow with the number and
resolution of photos, so send the photos an adjuster would look at, not
every frame.

## Preview status

The Decisions API and `gemini-decision-2` are in **Preview** on Vertex AI:

- Pre-GA terms apply (see the "Pre-GA Offerings Terms" in the
  [Service Specific Terms](https://cloud.google.com/terms/service-terms)).
  The API and response format can change, and there is no SLA.
- It is served only from the `global` endpoint, with no data-residency
  commitment yet. Do not send claims that must stay in a region.
- The `google-genai` releases that add `client.decisions` (3.x) cannot be
  installed alongside the Agent Engine SDK this recipe deploys with, so
  `app/decisions.py` calls the REST endpoint with Application Default
  Credentials (`google.auth` and `AuthorizedSession`). Swap in the SDK when
  the dependency constraint is lifted.

Docs: [Decisions API on Vertex AI](https://docs.cloud.google.com/gemini/platform/models/capabilities/decisions).

## Use it in the Gemini agent, Gemini Enterprise and Agent Engine

The server exposes the workflow over A2A at `/a2a/app` (JSON-RPC 0.3 and
1.0, and HTTP+JSON, all advertised in the card at
`/a2a/app/.well-known/agent-card.json`), and serves the Agent Engine
`/api/reasoning_engine` and `/api/stream_reasoning_engine` routes on port
8080 from the root `Dockerfile`.

Deploy to Cloud Run:

```bash
gcloud run deploy claims-triage-decisions --source . --region us-central1 \
  --set-env-vars GOOGLE_GENAI_USE_VERTEXAI=True,GOOGLE_CLOUD_LOCATION=global,GOOGLE_CLOUD_PROJECT=<your-project>
```

Then set `APP_URL` to the service URL so the agent card advertises it, and
register the agent following
[Register and manage A2A agents](https://cloud.google.com/gemini/enterprise/docs/register-and-manage-an-a2a-agent).
Give the service account the Vertex AI User role. Keep
`GOOGLE_CLOUD_LOCATION=global` wherever you deploy: the Decisions API has no
regional endpoint.

**Verified locally:** the agent card, the HTTP+JSON `GET /v1/card` and
`POST /v1/message:send` (an SIU claim), a JSON-RPC 0.3 `message/send` for a
straight-through claim (task `completed`) and for an escalated claim (task
`input-required`, with the brief and the `adk_request_input` call), and the
Agent Engine adapter creating a session
(`tests/integration/test_server_e2e.py`). Deployment to Cloud Run or Agent
Engine and registration in Gemini Enterprise were not run.

## Use it for other decisions

Everything insurance-specific is in three files: the questions in
`app/decisions.py`, the thresholds in `app/config.py` and the straight-through
conditions in `app/gate.py`. The same shape (multimodal evidence in, one
Decisions API call, a deterministic gate, a generative brief and a
`RequestInput` for the uncertain cases, an audit record) fits underwriting,
KYC and compliance review.

## Safety

- Code picks the route. No prompt text can approve a claim: the gate reads
  only the Decisions API's probabilities, and the adjuster's reply must be
  an explicit decision value.
- If the Decisions API fails, the claim goes to a human; the recipe never
  falls back to generated probabilities.
- The eval labels (`expected_route`, `labels`, `scenario`) are stripped
  before a claim reaches any model.
- The audit record is kept in session state and written to the log. In
  production, write it to an append-only store.
- All bundled data is synthetic; see [`app/data/README.md`](app/data/README.md)
  for provenance and licence.

## Running Tests

The unit tests replay one recorded `gemini-decision-2` response per claim
(`tests/data/recorded_decisions.json`), so they need no network. They cover
the gate on every claim and profile, threshold edge cases, the strict
adjuster-reply parsing, and the whole graph (straight-through, SIU, a
`RequestInput` pause and resume, a rejected "do not approve" reply, a
Decisions API outage) with a stub brief node:

```bash
uv run pytest
```

The integration tests call Vertex AI (the Decisions API and Gemini) and
start a local server for the A2A and Agent Engine checks:

```bash
uv run pytest tests/integration
```

Re-run the eval live (20 Decisions API calls) or replay the recording:

```bash
uv run python tests/eval/run_eval.py --live
uv run python tests/eval/run_eval.py
```

## Commands

| Command | Description |
| ------- | ----------- |
| `uv run uvicorn app.fast_api_app:app --reload` | API server: ADK dev UI, A2A, Agent Engine adapter |
| `uv run adk run app` | Interactive CLI |
| `uv run pytest` | Unit and runnability tests (no network) |
| `uv run pytest tests/integration` | Live Vertex AI tests |
| `uv run python tests/eval/run_eval.py` | Eval report |
| `uv run --group data python scripts/generate_claims.py` | Regenerate the synthetic claims |
