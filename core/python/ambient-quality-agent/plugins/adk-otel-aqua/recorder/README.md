# Telemetry recorder

The recorder runs a real ADK agent through a scripted session and saves the
OpenTelemetry spans, logs and uploaded message payloads that the run emits. It
saves spans in the row shape of the Cloud Trace BigQuery view `_AllSpans`, and
logs as Cloud Logging entries in the JSON shape of the Cloud Logging API.

The converter tests read these files. They do not import ADK, so they stay fast
and do not depend on the ADK version installed for AQuA. The recorder makes the
test input real: every file comes from the actual ADK and GenAI instrumentation
code of a pinned version, not from hand-written spans.

## How it works

```
1. Record (on demand)
   scenario script ─► real ADK Runner + real GenAI instrumentation
   (agent, user turns,      │ fake Gemini HTTP and scripted non-Gemini models
    scripted model replies) │ return the scripted replies
                            ▼
                       in-memory spans, log entries, payloads ─► recorded JSON
                                         (_AllSpans rows, Cloud Logging entries)

2. Test (every pytest run, no ADK import)
   recorded JSON ─► telemetry_to_atif() ─► compare ◄── expected ATIF (written by hand from the script)
```

1. `record.py` runs on the host. For each pair of package versions, it creates
   a cached venv. Then it starts one child process per (recording, scenario),
   with a clean environment that holds only the recording's telemetry
   variables.
2. `run_recording.py` runs in the child. It makes ids and timestamps
   repeatable, sets in-memory OpenTelemetry providers, instruments the
   google-genai SDK, and runs the scenario through an ADK `Runner`. The Gemini
   client sends no request: its HTTP method returns the scripted replies, so
   ADK and the instrumentation run their real code above it. A scripted
   non-Gemini model (`scripted_llm.py`) yields ADK `LlmResponse` objects, as
   ADK's Anthropic and LiteLLM wrappers do.
3. Logs pass through ADK's real `GCPBatchLogRecordProcessor` (falling back to
   `SimpleLogRecordProcessor` on ADK < 2.9, before that processor existed),
   which sets the `gcp.log_name` and `event.name` attributes and, on Agent
   Runtime, the monitored resource hints, as in a deployment. In a deployment,
   ADK then
   sends the records over OTLP to the Telemetry API
   (`telemetry.googleapis.com`), which builds the Cloud Logging entries on the
   server. The recorder keeps the processed records in memory and emulates
   that server-side mapping (`otel_log_records_to_cloud_logging_entries.py`).
   The mapping follows Google's "OTLP log record to log entry mapping"
   document, sanitized real entries of a deployed agent
   (`tests/fixtures/real/`), and the entries that Google Cloud stored for the
   recorder's own scenarios and for hand-built probe records that cover cases
   no scenario holds. A conformance test
   (`tests/test_otel_cloud_logging_conformance.py`) compares the shape, log
   name, resource and label keys of the entries in one recording with the
   real entries in `tests/fixtures/real/`, which come from a deployed agent
   with the same telemetry setting.
4. The child formats the spans as `_AllSpans` rows and the log records as
   Cloud Logging API JSON, and writes them with the uploaded payloads to the
   recorded file. The row mapping (`otel_spans_to_all_spans_bq_rows.py`)
   follows the rows that BigQuery stored for the recorder's own scenarios.

The Cloud Logging API adds `insertId` and `receiveTimestamp` when it stores an
entry. They do not exist before ingestion, so the recorded entries lack them;
the converter does not use them.

The same recording always gives a byte-identical file. Trace and span ids
count from 1, and `uuid.uuid4` is seeded. Each timestamp occurrence is replaced
with 2026-01-01T00:00:00Z plus 1 ms per rank, which keeps the real order.
Exception stack traces keep only the exception and the frames of the scenario
scripts, because other frame paths and line numbers differ per machine.
Every other string in the spans, logs and payloads gets placeholders for the
machine's absolute paths (`<site-packages>`, `<venv>`, `<python>` for the
Python installation, `<repo>` for the checkout) and for memory addresses in
reprs (`0x<address>`).

## Scenario layout

```
scenarios/<scenario>/
├── script.py                    agents, user turns and scripted replies per agent
├── expected.atif.json           the expected conversion, written by hand
└── recorded/<pair>/<settings>.json
                                 written only by the recorder
```

`script.py` defines `SCENARIO`, a `Scenario` from
`adk_otel_recorder/scenario.py`. Its `build_root` function builds the root
agent or workflow; set `resumable=True` for a workflow root that pauses at a
long-running tool call and resumes on a later turn. `build_root` gets an
`AgentModels` factory: `build_gemini_model(agent)` returns a Gemini model
whose HTTP layer is faked, and `build_non_gemini_model(agent, model_id)`
returns a scripted non-Gemini model with that model id. Each scripted reply
in `model_replies` is an `AgentReply`: the agent name and a body. For a
Gemini agent, the body is the Gemini REST JSON response, or an exception that
the HTTP layer raises in place of the response, such as
`google.genai.errors.ClientError` or `httpx.ConnectError`. For a non-Gemini
agent, the body is the ADK `LlmResponse` that the model yields. The model
calls of one agent consume that agent's replies in order, so agents that run
at the same time, such as the branches of a `ParallelAgent`, can call their
models in any order. The recorder fails when a scripted reply of either kind
is never used. `build_gemini_reply` and `build_gemini_usage` in `scenario.py`
build the Gemini response bodies.

Each user turn is a `ScenarioTurn`:

- `message`: the user message as a `types.Content`
  (`ScenarioTurn.from_text` builds a plain-text one), or a function that
  builds it from the session events before the turn.
  `ScenarioTurn.from_function_response` answers the latest call of a
  client-side function, such as `adk_request_confirmation` or
  `adk_request_credential`, whose id ADK generates.
- `expected_error`: a substring of the invocation's first error. The error is
  the first event with an `error_code` (its code and message), or else the
  exception from `Runner.run_async` (its type name and message). The
  invocation can still succeed after it, as a workflow node does when its
  retry policy runs it again after a failed attempt. For a tool that raises,
  the pinned ADK versions first yield an error event, then raise.
- `stop_after_events`: the client reads that many events, then closes the
  event stream, as a client that disconnects does. The turn succeeds unless
  an error event came first.

The recorder stops when a turn fails unexpectedly, fails with an error that
does not contain `expected_error`, or does not fail although it must. Never
edit a recorded file by hand; record it again.

## Scenarios

| Scenario | What it covers |
| --- | --- |
| `smoke` | One turn, one tool call, one final answer. |
| `llm_agent_root` | Scenario A: a travel concierge with an `LlmAgent` root and the full agent tree of every turn, so later turns do not change the root request of earlier ones. Turns 1 to 10: thinking and detailed usage (1), images in and out with parallel tools (2), a tool that raises (3), tool and model callbacks (4), an `AgentTool` around an agent with a scripted non-Gemini model (5), an `AgentTool` around an agent with `output_schema` and tools (6), a transfer to a chat sub-agent (7), that sub-agent as the active agent (8), a transfer to sequential, parallel and loop agents (9), and a single-turn sub-agent (10). Turns 11 to 21: skill tools, a skill's additional tool, and skill scripts that succeed and fail, with an instruction and tool filter change mid-turn (11), search grounding, code execution and server-side tool parts behind agent tools (12), a model callback that answers (13), model errors, blocked answers and prompts, other finish reasons, several candidates with different finish reasons, and Anthropic and LiteLLM-style model ids (14a to 14h), an agent callback that raises (15), tool and model error callbacks that recover (16), an ADK tool error type that no callback recovers from (16b), a tool confirmation (17a, 17b), a credential request (18a, 18b), media that ATIF v1.8 content cannot hold, next to audio that it can (19), a client that stops reading (20), and a pending long-running call (21). |
| `task_sub_agent` | A chat root with a task sub-agent that asks the user a question (1) and finishes with `finish_task` (2). It records ADK 2.12's routing for a chat root with a task sub-agent, where every turn starts at the root. Covered by the reference upload-hook recordings (`adk2.9`–`adk2.16`, excluding `adk2.13-genai0.7`) and both `adk2.6-genai0.7` recordings; see `recordings.py`. |
| `workflow_root` | Scenario B: a business-trip request with a `Workflow` root in a resumable app. A function node fails once and succeeds on its retry. An LLM node calls a tool and then a long-running tool, so the invocation pauses (1). The user answers the long-running call, and the workflow resumes through a nested workflow and a last function node (2). A new user message starts a new invocation, which runs the workflow again from the start (3). A function node without a retry policy fails, so the nested workflow and the invocation end with its error (4). Covered by the reference upload-hook recordings (`adk2.9`–`adk2.16`, excluding `adk2.13-genai0.7`); omitted on `adk2.6-genai0.7`. See `recordings.py`. |
| `sequential_agent_root` | A `SequentialAgent` root with two `LlmAgent` children, one turn. A root that is a `BaseAgent` but not an `LlmAgent` runs through the runner's agent path, not the node runner that `LlmAgent` and `Workflow` roots use. Covered by the reference upload-hook recordings (`adk2.9`–`adk2.16`, excluding `adk2.13-genai0.7`) and both `adk2.6-genai0.7` recordings; see `recordings.py`. |
| `task_agent_root` | A root `LlmAgent` with `mode="task"` that calls a tool and then `finish_task`, one turn. It runs through the node runner without the legacy sub-agent picker, and telemetry records the task result only as the `result` argument of the `finish_task` call. Covered by the reference upload-hook recordings (`adk2.9`–`adk2.16`, excluding `adk2.13-genai0.7`); omitted on `adk2.6-genai0.7`. See `recordings.py`. |

## Recording names

A recording name is `<pair>/<settings>`. The pair names the pinned ADK and
GenAI instrumentation versions, such as `adk2.13-genai1.3`. The settings part
lists the telemetry settings, joined with `_`:

| Part | Meaning |
| --- | --- |
| `schema1`, `schema2` | `ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN`: ADK's legacy span layout (with `invocation` and `call_llm` spans), or the layout aligned with the OpenTelemetry GenAI conventions (with an `invoke_workflow` span). |
| `upload-hook` | The GenAI completion hook uploads message content as objects, and spans hold only `*_ref` attributes that name them. The objects use the JSON Lines format (`OTEL_INSTRUMENTATION_GENAI_UPLOAD_FORMAT=jsonl`), as agents-cli deploys them. The recorder writes the objects to an in-memory file system and saves them under `payloads`. |
| `span-and-event` | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=SPAN_AND_EVENT`: content inline in span attributes and in log events. |
| `event-only` | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=EVENT_ONLY`: content only in log events. |
| `semconv-experimental` | `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental`: instrumentation 0.x emits the experimental GenAI conventions. |
| `semconv-stable` | No opt-in: instrumentation 0.x emits the older, stable GenAI conventions. |
| `content-capture` | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true`: the boolean form that the stable conventions read. |
| `legacy-content` | `ADK_CAPTURE_MESSAGE_CONTENT_IN_SPANS=true`: ADK also writes content into its own `gcp.vertex.agent.*` span attributes. |
| `no-content` | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=NO_CONTENT` and no upload hook: no content is recorded anywhere. |

Every recording also sets `ADK_EXPERIMENTAL_TELEMETRY=true`, which only adds
attributes. The schema-2 recordings also set `GOOGLE_CLOUD_AGENT_ENGINE_ID` and
`GOOGLE_CLOUD_AGENT_ENGINE_LOCATION` to fake values, to mirror Agent Runtime,
the default deployment target of agents-cli: ADK's log processor then writes
every entry to the `aiplatform.googleapis.com/reasoning_engine_stdout` log and
keeps the event name only in the `event.name` label (except on
`adk2.6-genai0.7`, which lacks `GCPBatchLogRecordProcessor` and falls back to
`SimpleLogRecordProcessor`, writing to the event-named log without `event.name`). The schema-1 recordings
mirror Cloud Run or a local run, which set neither variable; their entries go
to the log named after the event. No entry keeps `gcp.log_name` as a label.
`recordings.py` lists the exact variables and the purpose of each recording.

### Why not every combination

The settings form 128 combinations per pair (2 schemas × 4 capture modes × 2
semconv modes × upload hook on or off × legacy content on or off ×
experimental telemetry on or off), and most of them produce the same
telemetry shapes. Each setting changes either the span layout or where the
message content goes: span attributes, log events, uploaded payloads, or
nowhere. The recordings cover each layout and each content location at least
once, plus the setting of current agents-cli deployments, a recording with no
content, and both possible writers of the model call span under ADK 2.13 with
instrumentation 0.7 (ADK itself, or the instrumentation).

## Commands

Run from the repository root. The host needs Python 3.11 or later, `uv`, and
access to PyPI. The first run builds one venv per pair below
`${XDG_CACHE_HOME:-~/.cache}/adk-otel-recorder/venvs/`.

Record every scenario under every recording:

```bash
PYTHONPATH=plugins/adk-otel-aqua/recorder python3 -m adk_otel_recorder.record
```

Record one recording, or one scenario (both options are repeatable):

```bash
PYTHONPATH=plugins/adk-otel-aqua/recorder python3 -m adk_otel_recorder.record \
    --recording adk2.13-genai1.3/schema2_upload-hook
PYTHONPATH=plugins/adk-otel-aqua/recorder python3 -m adk_otel_recorder.record \
    --scenario smoke
```

Check that the committed files are up to date. This records into a temporary
directory and exits with code 1 when a file differs, is missing, or is not
declared by any recording:

```bash
PYTHONPATH=plugins/adk-otel-aqua/recorder python3 -m adk_otel_recorder.record --check
```

## Extend the recorder

### Add a pair

1. Create `pairs/<pair>/requirements.in` with the top-level pins:
   `google-adk`, `opentelemetry-instrumentation-google-genai` and `fsspec`.
2. Compile it in that directory:

   ```bash
   UV_INDEX_URL=https://pypi.org/simple uv pip compile --no-config \
       --python-version 3.12 requirements.in -o requirements.txt
   ```

   `--no-config` keeps the repository's uv settings, such as dependency
   overrides, out of the pins. The file must hold no package mirror URLs.
3. Add recordings that use the pair.
4. Run the scenarios under `coverage.py`, and cover each reported gap with a
   scenario turn or a recording before the converter supports the new version.

### Add a recording

Add a `Recording` to `RECORDINGS` in `recordings.py`, then record it. Check the
variable names against the installed ADK and `opentelemetry-util-genai`
sources of the pair: an unknown variable is silently ignored.

### Add a scenario

1. Create `scenarios/<scenario>/script.py` that defines `SCENARIO`.
2. Add the scenario name to the `scenarios` of the recordings that must cover
   it.
3. Record it, and write `expected.atif.json` from the script.
4. Run the scenarios under `coverage.py` to confirm that the turns reach the
   target producer code.

## Check scenario coverage

Running the scenarios under `coverage.py` lists the ADK and GenAI
instrumentation telemetry code that no scenario exercises, so you can map each
uncovered function to a scenario turn, a setting, an out-of-scope reason, or a
gap that needs a new turn. Run it when you add a pair or bump its pins, when
you add or change a scenario, or to check whether the scenarios cover all ADK
telemetry.

## Why one process per recording

The global OpenTelemetry providers can be set only once per process. The GenAI
instrumentation reads its settings, such as the semantic convention mode and
the completion hook, once, when it instruments the SDK. A process therefore
cannot switch to another telemetry setting, so each (recording, scenario) runs
in a fresh process.

## Why the pins are old

The pairs mirror the ADK and instrumentation versions that deployed agents run,
because the converter must read the telemetry those agents emit. Do not
upgrade a pair to the latest release; add a new pair when deployments move to
a new version or when a release changes telemetry shape (the checked-in pairs
cover telemetry boundaries: `2.6` floor, `2.9` last nested-tool minor, `2.12`
and `2.13` baselines, and `2.16` latest).
