# adk-otel-aqua

Converts the OpenTelemetry spans and logs that an ADK agent emits into
trajectories in the Agent Trajectory Interchange Format (ATIF) v1.8.

## Layout

| Path | Contents |
| --- | --- |
| `src/adk_otel_aqua/rows.py` | Typed span and log rows, with decoders for rows of the Cloud Trace BigQuery view `_AllSpans` and for Cloud Logging entries as the Cloud Logging API returns them. |
| `src/adk_otel_aqua/data_type_parsers.py` | Decoders for single column values, which BigQuery returns as objects or JSON text, and as ints or decimal strings, and for RFC 3339 timestamps with nanoseconds. |
| `src/adk_otel_aqua/span_reader.py` | `SPAN_COLUMNS`, `decode_spans`, and `SpanReader`, which builds the query for the `_AllSpans` rows of given traces, runs it through an injected `QueryRunner`, and decodes each row. |
| `src/adk_otel_aqua/log_reader.py` | `LogReader`, which builds the Cloud Logging filters for the entries of given traces, lists them through an injected `LogEntryLister`, and decodes each entry. |
| `src/adk_otel_aqua/telemetry.py` | The conversion input (`TrajectoryTelemetry`, `PayloadReader`) and `TrajectoryNotConvertible`, which the converter raises when ingestion fails. |
| `src/adk_otel_aqua/conversion.py` | `telemetry_to_atif`, which returns the ATIF document: it reads the telemetry into records, then writes ATIF from the records. |
| `src/adk_otel_aqua/telemetry_to_agent_calls.py` | Reads the spans of a trajectory into records. With `model_messages.py` and `tool_executions.py`, it is the reading half: the only code that knows span operations, attribute keys and the message format. |
| `src/adk_otel_aqua/model_messages.py` | Reads the messages, system instructions and tool definitions of a model call from its span, or from the objects that its span links. |
| `src/adk_otel_aqua/tool_executions.py` | Reads a tool span or a workflow function-node span into a tool execution record. |
| `src/adk_otel_aqua/workflow_runs.py` | Resolves root ADK `Workflow` runs: their invocations, node inputs read from LLM node model inputs, and user answers to long-running tool calls when a workflow resumes. |
| `src/adk_otel_aqua/span_attributes.py` | Typed reads of span attribute values: strings, integers and JSON. |
| `src/adk_otel_aqua/agent_calls.py` | The records (agent calls, workflow runs, model calls, tool executions, messages) that pass from the reading half to the writing half. Private to the package. |
| `src/adk_otel_aqua/agent_calls_to_atif.py` | Writes the ATIF document from the records; knows ATIF only. |
| `recorder/` | Records the telemetry of real ADK runs as test input; see `recorder/README.md`. |
| `scenarios/` | Scripted agent sessions, the telemetry recorded from them, and the expected ATIF document of each session with the fields that each recording does not record (`expected.atif.json`, `expected_by_recording.json`). |
| `tests/` | Unit tests, checks of the recorded telemetry, the converter checks against the expected documents (`otel_scenario_harness.py` describes the placeholder and path syntax, and how the expected tool call ids are written), and a check that the plugin does not import AQuA code. |

## Rules

- The package does not import AQuA code, so it can be released on its own.
- The caller injects all I/O. The package builds the telemetry queries; the
  caller passes the callables that run them, and a reader for the `gs://`
  objects that spans reference.

## How AQuA uses this package

`CloudOpsAtifFetcher` (subclass of `BigQueryAtifFetcher`) samples candidate
session IDs in BigQuery, then loads each page's traces and spans through
`SpanReader` (`fetch_session_trace_ids` and `fetch_spans`), reads correlated
Cloud Logging entries through `LogReader` when `needs_log_rows` indicates spans
need log-offloaded messages, and converts each session via `telemetry_to_atif`.
AQuA then validates, copies inline `data:` media, and annotates each document
through `atif_ingest.ingest_atif_document`.

```
AQuA
  _sweep.run_sweep() / preview_selector()
     ▼
  CloudOpsAtifFetcher(BigQueryAtifFetcher)   samples session IDs, ingests ATIF
     │
─────┼───────────────────────────────────── package boundary
adk_otel_aqua
     ├─► 1. SpanReader.fetch_session_trace_ids() ─► QueryRunner ──► BigQuery _AllSpans
     ├─► 2. SpanReader.fetch_spans()             ─► QueryRunner ──► BigQuery _AllSpans
     ├─► 3. LogReader.fetch_logs() (if needed)   ─► LogEntryLister ► Cloud Logging
     ▼
  4. telemetry_to_atif() ─► ATIF document (dict)
                            or raises TrajectoryNotConvertible
```

- `telemetry_to_atif` returns the complete ATIF document, which AQuA validates
  and stores.
- Inline media are `data:` URLs in `source.path`. `BigQueryAtifFetcher` uploads
  them to its attachment store in GCS via `atif_ingest.ingest_atif_document`,
  so the package uploads nothing.
- Text, images and audio of the ATIF v1.8 types are ATIF content parts. When a
  message or tool result also holds other media, such as a PDF or a video,
  every part goes to `extra.aqua.message` (on a step) or `extra.aqua.content`
  (on a tool result), with `file` parts for that media. AQuA stores the media
  of these lists and shows them to the reviewer.
- `TrajectoryNotConvertible` makes the trajectory a failed ingestion. Its
  message is the reason.

The directory is called a plugin because it is a self-contained package that
can leave the AQuA repository. AQuA has no plugin loader: it imports the
package directly.

## Run the tests

From the repository root:

```bash
python -m pytest plugins/adk-otel-aqua/tests
```

The tests check that AQuA ingests the converter output with `aqua_atif`, the
package in `src/aqua_atif/` that holds the ATIF rules of AQuA ingestion.

The tests are only as complete as the recorded scenarios. Run the scenarios
under `coverage.py` to find ADK and GenAI instrumentation telemetry code that
no scenario exercises.
