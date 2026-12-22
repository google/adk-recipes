# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""In-memory capture of the spans, logs and uploaded payloads of one process.

The GenAI instrumentation reads its settings (semconv mode, content capture,
completion hook) from the environment once, at `instrument()`, and the global
OpenTelemetry providers can be set only once per process. A capture therefore
covers exactly one recording.

Logs pass through ADK's real `GCPBatchLogRecordProcessor` when present, which
sets the Cloud Logging log name, labels and resource hints as in a deployment,
and fall back to `SimpleLogRecordProcessor` on older ADK releases (such as 2.6)
that do not define it. An in-memory exporter then keeps the processed records
with their resource and instrumentation scope, which
`otel_log_records_to_cloud_logging_entries` turns into the entries that the
Telemetry API would store.

Wiring::

    install_telemetry_capture()
        ├── TracerProvider ──► SimpleSpanProcessor ──► InMemorySpanExporter
        ├── LoggerProvider ──► GCPBatchLogRecordProcessor (or SimpleLogRecordProcessor)
        │                          ──► InMemoryLogRecordExporter
        └── GoogleGenAiSdkInstrumentor().instrument(completion_hook=...)
                                       upload hook ──► fsspec memory://

    TelemetryCapture.collect_telemetry()
        1. completion hook shutdown()   (waits for pending uploads)
        2. provider shutdown()          (flushes spans and the log batch)
        3. read exporters and memory:// ──► CapturedTelemetry
"""

from __future__ import annotations

import dataclasses
import os
from typing import Any

import fsspec
from opentelemetry import _logs, trace
from opentelemetry.instrumentation.google_genai import (
    GoogleGenAiSdkInstrumentor,
)
from opentelemetry.sdk._logs import LoggerProvider
from opentelemetry.sdk._logs.export import (
    InMemoryLogRecordExporter,
    SimpleLogRecordProcessor,
)
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
    InMemorySpanExporter,
)
from opentelemetry.sdk.trace.id_generator import IdGenerator
from opentelemetry.util.genai.completion_hook import load_completion_hook

_UPLOAD_MAX_QUEUE_SIZE = "OTEL_INSTRUMENTATION_GENAI_UPLOAD_MAX_QUEUE_SIZE"
# The upload hook drops uploads while its queue is full; a scenario must never
# reach this many pending uploads.
_RECORDER_UPLOAD_QUEUE_SIZE = "1000"
_UPLOAD_SHUTDOWN_TIMEOUT_SEC = 30.0
_MEMORY_PROTOCOL = "memory://"
# The project of the emulated log entries and of the Agent Runtime resource
# hints that ADK's log processor adds; nothing is sent to it.
RECORDER_PROJECT_ID = "recorder-project"


@dataclasses.dataclass(frozen=True)
class CapturedTelemetry:
    """Everything one recording emitted.

    Attributes:
        spans: The finished spans, in export order.
        logs: The `ReadableLogRecord`s that `GCPBatchLogRecordProcessor` (or
            `SimpleLogRecordProcessor` when absent) exported, in export order,
            with the resource and scope they carried.
        payloads: The text of each uploaded object, keyed by its URI as the
            `*_ref` attributes name it.
    """

    spans: tuple[ReadableSpan, ...]
    logs: tuple[Any, ...]
    payloads: dict[str, str]


class TelemetryCapture:
    """The providers and exporters of one capture, and its completion hook."""

    def __init__(
        self,
        tracer_provider: TracerProvider,
        span_exporter: InMemorySpanExporter,
        logger_provider: LoggerProvider,
        log_exporter: InMemoryLogRecordExporter,
        completion_hook: Any,
    ) -> None:
        """Stores the parts that `install_telemetry_capture` wired together.

        Args:
            tracer_provider: The global tracer provider.
            span_exporter: The exporter that holds the finished spans.
            logger_provider: The global logger provider.
            log_exporter: The exporter that holds the processed log records.
            completion_hook: The completion hook given to the instrumentation;
                a no-op hook when the recording uploads no payloads.
        """
        self._tracer_provider = tracer_provider
        self._span_exporter = span_exporter
        self._logger_provider = logger_provider
        self._log_exporter = log_exporter
        self._completion_hook = completion_hook

    def collect_telemetry(self) -> CapturedTelemetry:
        """Finishes pending work and returns everything the process emitted.

        Call it once, after the scenario has run; it shuts the capture down.

        Returns:
            The spans, log records and uploaded payloads.
        """
        _shut_down_completion_hook(self._completion_hook)
        self._tracer_provider.shutdown()
        self._logger_provider.shutdown()
        return CapturedTelemetry(
            spans=tuple(self._span_exporter.get_finished_spans()),
            logs=tuple(self._log_exporter.get_finished_logs()),
            payloads=_read_memory_payloads(),
        )


def install_telemetry_capture(
    service_name: str, id_generator: IdGenerator
) -> TelemetryCapture:
    """Sets the global providers and instruments the google-genai SDK.

    Call it once per process, before the agent is built, with the
    recording's environment already set. It sets the tracer provider before
    it imports ADK, so the tracer that ADK creates at import is the
    recorder's.

    Args:
        service_name: The `service.name` resource attribute of every span and
            log record.
        id_generator: The source of trace and span ids.

    Returns:
        The capture, to collect the telemetry from after the scenario.
    """
    resource = Resource.create({"service.name": service_name})
    span_exporter = InMemorySpanExporter()
    tracer_provider = TracerProvider(
        id_generator=id_generator, resource=resource
    )
    tracer_provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    trace.set_tracer_provider(tracer_provider)

    from google.adk.telemetry import google_cloud

    log_exporter = InMemoryLogRecordExporter()
    logger_provider = LoggerProvider(resource=resource)
    gcp_log_processor = getattr(
        google_cloud, "GCPBatchLogRecordProcessor", None
    )
    logger_provider.add_log_record_processor(
        gcp_log_processor(log_exporter, RECORDER_PROJECT_ID)
        if gcp_log_processor is not None
        else SimpleLogRecordProcessor(log_exporter)
    )
    _logs.set_logger_provider(logger_provider)

    os.environ[_UPLOAD_MAX_QUEUE_SIZE] = _RECORDER_UPLOAD_QUEUE_SIZE
    # The recorder loads the hook itself and passes it to instrument(), so it
    # keeps a handle that collect_telemetry() can shut down to flush uploads.
    completion_hook = load_completion_hook()
    # Deployments always instrument the SDK; ADK then decides whether the
    # instrumentation or ADK itself writes the model call span.
    GoogleGenAiSdkInstrumentor().instrument(completion_hook=completion_hook)
    return TelemetryCapture(
        tracer_provider=tracer_provider,
        span_exporter=span_exporter,
        logger_provider=logger_provider,
        log_exporter=log_exporter,
        completion_hook=completion_hook,
    )


def _shut_down_completion_hook(completion_hook: Any) -> None:
    """Waits until the completion hook has written every pending upload.

    Args:
        completion_hook: The hook given to the instrumentation. Newer
            versions of `opentelemetry-util-genai` wrap the upload hook in an
            object that does not forward `shutdown`, so the wrapped hook is
            shut down directly.

    Returns:
        None.
    """
    hook = getattr(completion_hook, "_wrapped", completion_hook)
    shutdown = getattr(hook, "shutdown", None)
    if shutdown is not None:
        shutdown(timeout_sec=_UPLOAD_SHUTDOWN_TIMEOUT_SEC)


def _read_memory_payloads() -> dict[str, str]:
    """Reads every object that the upload hook wrote to `memory://`.

    Returns:
        The text of each object, keyed by `memory://` plus its path, which is
        the URI that the `*_ref` attributes hold.
    """
    filesystem = fsspec.filesystem("memory")
    return {
        f"{_MEMORY_PROTOCOL}{path}": filesystem.cat_file(path).decode("utf-8")
        for path in sorted(filesystem.find("/"))
    }
