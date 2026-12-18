# Real telemetry

Telemetry read back from deployed agents. The tests use it to check that the
recorder's emulation and the decoders match what Google Cloud stores.

| File | Origin |
| --- | --- |
| `adk2.12-genai0.7/cloud_logging_entries.json` | Two Cloud Logging entries (`gcloud logging read --format=json`, the Cloud Logging API shape) of one conversation with an ADK 2.12 agent with `opentelemetry-instrumentation-google-genai` 0.7b1 on Agent Runtime: schema 2, experimental GenAI semantic conventions, `NO_CONTENT` and the upload hook. ADK sent them over OTLP to the Telemetry API. |

Values that identify the project or the conversation are replaced: the
project id and number, the reasoning engine id, the bucket, the service name
and instance id, the conversation, invocation, event and insert ids. Every
key, value type and format is kept: the bare hex trace id, labels as strings,
and timestamps with nanoseconds.
