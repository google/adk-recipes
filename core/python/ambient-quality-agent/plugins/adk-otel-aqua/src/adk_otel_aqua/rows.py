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

"""Typed rows of OpenTelemetry spans and logs, and their JSON decoders.

`SpanRow` mirrors one row of the Cloud Trace BigQuery view `_AllSpans`. Its
decoder accepts each column in the encodings that BigQuery clients return, so
the caller can pass rows through as is. `LogRow` is decoded from a Cloud
Logging entry, as the Cloud Logging API returns it.

Wiring::

    _AllSpans row ─── SpanRow.from_dict() ───► SpanRow
    (JSON object)                                ├── events: SpanEvent
                                                 ├── status: SpanStatus
                                                 │     └── code: StatusCode
                                                 └── scope: InstrumentationScope
    Cloud Logging entry ── LogRow.from_log_entry() ──► LogRow
    (entries.list JSON)                                └── scope: InstrumentationScope

    SpanRow.from_dict(), LogRow.from_log_entry()
        │ parse_int(), parse_json_object(), parse_record(),
        │ parse_required_str(), parse_optional_str(), parse_rfc3339_nanos()
        ▼
    data_type_parsers

    SpanRow, LogRow ──► telemetry.TrajectoryTelemetry ──► telemetry_to_atif()
"""

from __future__ import annotations

import dataclasses
import enum
import re
import urllib.parse
from collections.abc import Mapping
from typing import Any

from adk_otel_aqua.data_type_parsers import (
    parse_int,
    parse_json_object,
    parse_optional_str,
    parse_record,
    parse_required_str,
    parse_rfc3339_nanos,
)

# Entries that the Telemetry API stores hold the bare trace id; entries
# written through the Cloud Logging API usually hold the resource name.
_TRACE_PATTERN = re.compile(
    r"(?:projects/[^/]+/traces/)?(?P<trace_id>[0-9a-fA-F]{32})"
)
_EVENT_NAME_LABEL = "event.name"


class StatusCode(enum.IntEnum):
    """Span status code, in OTLP numbering.

    The status describes the operation that the span measures, never the
    telemetry pipeline. Lost telemetry shows as missing spans, dropped counts
    or cut values instead.

    - UNSET (0): no status was set. ADK and the GenAI instrumentation leave a
      successful operation UNSET; neither sets OK.
    - OK (1): an instrumentation explicitly marked the operation as
      successful. ADK does not use it.
    - ERROR (2): the operation failed. ADK sets it when the agent run, the
      model call or the tool raises an exception, and then also records an
      `exception` event. It also sets it for a workflow node that returned an
      error, and for a tool whose error-detection hook flags its response:
      for a `FunctionTool`, a dict with a non-empty `"error"` key (error type
      `TOOL_ERROR`). A tool that reports a failure in any other shape stays
      UNSET; the failure is only in the tool result.
    """

    UNSET = 0
    OK = 1
    ERROR = 2


@dataclasses.dataclass(frozen=True)
class SpanStatus:
    """Final status of a span.

    Attributes:
        code: The OTLP status code.
        message: The error description that the instrumentation set; for ADK,
            the exception type and message, or the error type. Empty unless
            the code is ERROR.
    """

    code: StatusCode
    message: str


@dataclasses.dataclass(frozen=True)
class InstrumentationScope:
    """The instrumentation library that wrote a span.

    Each library names and encodes its attributes differently, so the scope
    identifies which attribute format a span uses.

    Attributes:
        name: The library name; empty when the row has no scope.
        version: The library version; empty when unknown.
    """

    name: str
    version: str


@dataclasses.dataclass(frozen=True)
class SpanEvent:
    """A timestamped event recorded on a span.

    Attributes:
        name: The event name.
        time_unix_nano: When the event occurred, in nanoseconds since the epoch.
        attributes: The event attributes, with values exactly as decoded.
        dropped_attributes_count: Attributes dropped from the event before
            storage.
    """

    name: str
    time_unix_nano: int
    attributes: Mapping[str, Any]
    dropped_attributes_count: int


@dataclasses.dataclass(frozen=True)
class SpanRow:
    """One span, as stored in the Cloud Trace view `_AllSpans`.

    Attribute values are kept exactly as decoded. Cloud Trace stores integer
    attributes as JSON strings, and only the converter knows which keys hold
    integers, so the decoder does not guess.

    Attributes:
        trace_id: The trace that holds the span.
        span_id: The span identifier.
        parent_span_id: The parent span identifier; None for a root span.
        name: The span name.
        kind: The span kind, in OTLP numbering (1 = INTERNAL, 2 = SERVER,
            3 = CLIENT, ...); 0 when the row has no kind.
        start_time_unix_nano: Span start, in nanoseconds since the epoch.
        end_time_unix_nano: Span end, in nanoseconds since the epoch.
        attributes: The span attributes.
        events: The span events, in row order.
        status: The final span status.
        resource_attributes: Attributes of the process that emitted the span.
        scope: The instrumentation library that wrote the span.
        dropped_attributes_count: Attributes dropped from the span before
            storage.
        dropped_events_count: Events dropped from the span before storage.
    """

    trace_id: str
    span_id: str
    parent_span_id: str | None
    name: str
    kind: int
    start_time_unix_nano: int
    end_time_unix_nano: int
    attributes: Mapping[str, Any]
    events: tuple[SpanEvent, ...]
    status: SpanStatus
    resource_attributes: Mapping[str, Any]
    scope: InstrumentationScope
    dropped_attributes_count: int
    dropped_events_count: int

    @classmethod
    def from_dict(cls, row: Mapping[str, Any]) -> SpanRow:
        """Decodes one `_AllSpans` row, given as a JSON object.

        Times come only from the `*_unix_nano` columns: they keep full
        nanosecond precision and need no time-zone parsing. Columns that the
        type does not hold, such as `trace_state` or `links`, are ignored.

        Args:
            row: The row, keyed by column name. JSON columns may be decoded
                objects or JSON text; INT64 columns may be ints or decimal
                strings.

        Returns:
            The decoded span.

        Raises:
            ValueError: A required column is missing or malformed, a JSON
                column does not hold an object, or the status code is unknown.
                The message names the column and, when known, the span id.
        """
        span_id = row.get("span_id")
        row_label = (
            f"span {span_id!r}"
            if isinstance(span_id, str) and span_id
            else "span"
        )
        status = parse_record(row.get("status"), "status", row_label)
        resource = parse_record(row.get("resource"), "resource", row_label)
        scope = parse_record(
            row.get("instrumentation_scope"), "instrumentation_scope", row_label
        )
        return cls(
            trace_id=parse_required_str(
                row.get("trace_id"), "trace_id", row_label
            ),
            span_id=parse_required_str(span_id, "span_id", row_label),
            parent_span_id=parse_optional_str(
                row.get("parent_span_id"), "parent_span_id", row_label
            )
            or None,
            name=parse_required_str(row.get("name"), "name", row_label),
            kind=parse_int(row.get("kind"), "kind", row_label, default=0),
            start_time_unix_nano=parse_int(
                row.get("start_time_unix_nano"),
                "start_time_unix_nano",
                row_label,
            ),
            end_time_unix_nano=parse_int(
                row.get("end_time_unix_nano"), "end_time_unix_nano", row_label
            ),
            attributes=parse_json_object(
                row.get("attributes"), "attributes", row_label
            ),
            events=_parse_events(row.get("events"), row_label),
            status=_parse_status(status, row_label),
            resource_attributes=parse_json_object(
                resource.get("attributes"), "resource.attributes", row_label
            ),
            scope=InstrumentationScope(
                name=parse_optional_str(
                    scope.get("name"), "instrumentation_scope.name", row_label
                ),
                version=parse_optional_str(
                    scope.get("version"),
                    "instrumentation_scope.version",
                    row_label,
                ),
            ),
            dropped_attributes_count=parse_int(
                row.get("dropped_attributes_count"),
                "dropped_attributes_count",
                row_label,
                default=0,
            ),
            dropped_events_count=parse_int(
                row.get("dropped_events_count"),
                "dropped_events_count",
                row_label,
                default=0,
            ),
        )


@dataclasses.dataclass(frozen=True)
class LogRow:
    """One OpenTelemetry log record, correlated to a span.

    Built from a Cloud Logging entry, as the Cloud Logging API returns it. A
    row of a BigQuery log view, such as `_AllLogs`, has other columns and
    would need its own decoder.

    Attributes:
        trace_id: The trace that was active when the log was emitted.
        span_id: The span that was active when the log was emitted; None when
            the entry carries a trace but no span id.
        event_name: The OpenTelemetry event name of the record.
        time_unix_nano: When the record was emitted, in nanoseconds since the
            epoch.
        attributes: The record attributes: the entry labels, whose values are
            strings, exactly as decoded. They include the labels that the
            export added, such as `event.name` and `service.version`.
        body: The record body: the decoded JSON payload, or the text payload;
            None when the entry has neither.
        scope: The instrumentation library that wrote the record, from the
            entry's `otel.scope`; empty when the entry has none.
    """

    trace_id: str
    span_id: str | None
    event_name: str
    time_unix_nano: int
    attributes: Mapping[str, Any]
    body: Any
    scope: InstrumentationScope

    @classmethod
    def from_log_entry(cls, entry: Mapping[str, Any]) -> LogRow:
        """Decodes one entry in the JSON shape of the Cloud Logging API.

        The event name comes from:

        1. The `event.name` label, when non-empty.
        2. Otherwise, the URL-decoded log id at the end of `logName`.

        Args:
            entry: The entry as `entries.list` returns it, keyed by camelCase
                field name: `trace`, `spanId`, `logName`, `timestamp`,
                `labels`, `otel`, and `jsonPayload` or `textPayload`.

        Returns:
            The decoded log record.

        Raises:
            ValueError: `trace` is missing or not a trace id, `timestamp` is
                missing or not RFC 3339, `labels`, `otel`, `otel.scope` or
                `jsonPayload` is not an object, a string field is not a
                string, or no event name can be found. The message names the
                field and, when known, the span id.
        """
        span_id = parse_optional_str(entry.get("spanId"), "spanId", "log entry")
        row_label = f"log entry of span {span_id!r}" if span_id else "log entry"
        trace = parse_required_str(entry.get("trace"), "trace", row_label)
        trace_match = _TRACE_PATTERN.fullmatch(trace)
        if trace_match is None:
            raise ValueError(
                f"{row_label}: field 'trace' must be 32 hex digits, optionally"
                f" after 'projects/<project>/traces/', got {trace!r}"
            )
        labels = parse_json_object(entry.get("labels"), "labels", row_label)
        otel = parse_record(entry.get("otel"), "otel", row_label)
        scope = parse_record(otel.get("scope"), "otel.scope", row_label)
        return cls(
            trace_id=trace_match.group("trace_id").lower(),
            span_id=span_id or None,
            event_name=_resolve_event_name(entry, labels, row_label),
            time_unix_nano=parse_rfc3339_nanos(
                entry.get("timestamp"), "timestamp", row_label
            ),
            attributes=labels,
            body=_parse_log_entry_body(entry, row_label),
            scope=InstrumentationScope(
                name=parse_optional_str(
                    scope.get("name"), "otel.scope.name", row_label
                ),
                version=parse_optional_str(
                    scope.get("version"), "otel.scope.version", row_label
                ),
            ),
        )


def _parse_status(status: Mapping[str, Any], row_label: str) -> SpanStatus:
    """Decodes the `status` record of a span.

    Args:
        status: The record; empty when the row has no status.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The span status; UNSET with an empty message for an empty record.

    Raises:
        ValueError: The code is malformed or not an OTLP status code.
    """
    code = parse_int(status.get("code"), "status.code", row_label, default=0)
    try:
        status_code = StatusCode(code)
    except ValueError:
        raise ValueError(
            f"{row_label}: column 'status.code' holds unknown status code {code}"
        ) from None
    return SpanStatus(
        code=status_code,
        message=parse_optional_str(
            status.get("message"), "status.message", row_label
        ),
    )


def _parse_events(value: Any, row_label: str) -> tuple[SpanEvent, ...]:
    """Decodes the repeated `events` column of a span.

    Args:
        value: The column value: a list of event records, or None.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The events, in row order; empty when the value is None.

    Raises:
        ValueError: The value is not a list, or an event is malformed.
    """
    if value is None:
        return ()
    if not isinstance(value, list):
        raise ValueError(
            f"{row_label}: column 'events' must be a list, got {value!r}"
        )
    events: list[SpanEvent] = []
    for event in value:
        record = parse_record(event, "events", row_label)
        events.append(
            SpanEvent(
                name=parse_optional_str(
                    record.get("name"), "events.name", row_label
                ),
                time_unix_nano=parse_int(
                    record.get("time_unix_nano"),
                    "events.time_unix_nano",
                    row_label,
                ),
                attributes=parse_json_object(
                    record.get("attributes"), "events.attributes", row_label
                ),
                dropped_attributes_count=parse_int(
                    record.get("dropped_attributes_count"),
                    "events.dropped_attributes_count",
                    row_label,
                    default=0,
                ),
            )
        )
    return tuple(events)


def _resolve_event_name(
    entry: Mapping[str, Any], labels: Mapping[str, Any], row_label: str
) -> str:
    """Chooses the event name of a log entry.

    Args:
        entry: The log entry.
        labels: The decoded entry labels.
        row_label: The entry, such as "log entry of span 'ID'", for the error
            message.

    Returns:
        The `event.name` label when it is a non-empty string; otherwise the
        URL-decoded log id at the end of `logName`.

    Raises:
        ValueError: `logName` is not a string, or neither source names an
            event.
    """
    label = labels.get(_EVENT_NAME_LABEL)
    if isinstance(label, str) and label:
        return label
    log_name = parse_optional_str(entry.get("logName"), "logName", row_label)
    event_name = urllib.parse.unquote(log_name.rsplit("/", 1)[-1])
    if not event_name:
        raise ValueError(
            f"{row_label}: no event name in label {_EVENT_NAME_LABEL!r} or"
            f" field 'logName'"
        )
    return event_name


def _parse_log_entry_body(entry: Mapping[str, Any], row_label: str) -> Any:
    """Decodes the payload of a log entry.

    Args:
        entry: The log entry.
        row_label: The entry, such as "log entry of span 'ID'", for the error
            message.

    Returns:
        The JSON payload as an object, or else the text payload; None when
        the entry has neither.

    Raises:
        ValueError: `jsonPayload` is not an object, or `textPayload` is not a
            string.
    """
    if entry.get("jsonPayload") is not None:
        return parse_json_object(entry["jsonPayload"], "jsonPayload", row_label)
    if entry.get("textPayload") is not None:
        return parse_optional_str(
            entry["textPayload"], "textPayload", row_label
        )
    return None
