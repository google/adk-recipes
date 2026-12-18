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

"""Formats OpenTelemetry SDK spans as rows of the Cloud Trace BigQuery view `_AllSpans`.

The converter's `SpanRow.from_dict` decodes recorded spans, so the rows match
the column names, types, and encodings of `_AllSpans`. The mapping follows two
sources: the rows that BigQuery stored for the recorder's scenarios (compared
value by value), and counts of empty values and NULLs across an `_AllSpans`
view.

The rows use these encodings:

- `JSON` columns are JSON objects, and `INT64` columns are integers.
- Unset values are NULL (None): the view stores no empty strings, no empty
  JSON objects, and no status code 0. The `apphub` record is never NULL; for
  the recorder's spans, every leaf field is NULL.
- Event, link, and resource `attributes` (`{}` when empty) and link
  `trace_state` (`""` when empty) keep the SDK's empty values, because the
  measured view contains no links, no events without attributes, and no rows
  with empty resource attributes.
- `TIMESTAMP` columns are RFC 3339 UTC strings because JSON has no timestamp
  type (`SpanRow.from_dict` reads only the `*_unix_nano` columns).
- Cloud Trace stores attributes via the OTLP JSON mapping, which encodes
  64-bit integers as decimal strings. Integer attribute values are therefore
  converted to strings, including inside arrays.
- Exception stack traces keep only their machine-independent parts so
  recordings are byte-identical across environments; see
  `build_stable_stacktrace`.

The formatters read only public SDK span properties that exist in both the
pinned recorder packages and AQuA's test environment.
"""

from __future__ import annotations

import datetime
import re
from collections.abc import Mapping
from pathlib import Path
from typing import Any

from opentelemetry.sdk.trace import Event, ReadableSpan
from opentelemetry.trace import (
    Link,
    SpanKind,
    StatusCode,
    format_span_id,
    format_trace_id,
)

from adk_otel_recorder.recordings import SCENARIOS_DIR

_OTLP_STATUS_CODES = {
    StatusCode.UNSET: 0,
    StatusCode.OK: 1,
    StatusCode.ERROR: 2,
}
_EPOCH = datetime.datetime(1970, 1, 1, tzinfo=datetime.UTC)
_STACKTRACE_ATTRIBUTE = "exception.stacktrace"
_FRAME_LINE = re.compile(r'^  File "(?P<path>[^"]+)", line \d+')
# Source and caret lines of a frame are indented deeper than its File line.
_FRAME_DETAIL_INDENT = "    "
_OMITTED_FRAMES = "  ..."


def format_span_row(span: ReadableSpan) -> dict[str, Any]:
    """Formats a finished span as an `_AllSpans` row.

    Args:
        span: The finished span to format.

    Returns:
        A dict containing every column of the `_AllSpans` view.

    Raises:
        ValueError: The span has no start or end timestamp.
    """
    start = _require_time(span.start_time)
    end = _require_time(span.end_time)
    context = span.context
    parent = span.parent
    scope = span.instrumentation_scope
    return {
        "trace_id": format_trace_id(context.trace_id),
        "span_id": format_span_id(context.span_id),
        "trace_state": context.trace_state.to_header() or None,
        "parent_span_id": format_span_id(parent.span_id) if parent else None,
        "name": span.name,
        "kind": _format_kind(span.kind),
        "start_time": format_timestamp(start),
        "start_time_unix_nano": start,
        "end_time": format_timestamp(end),
        "end_time_unix_nano": end,
        # `_AllSpans` records when Cloud Trace received the span; an in-memory
        # exporter receives it when the span ends.
        "receive_time": format_timestamp(end),
        "receive_time_unix_nano": end,
        "duration_nano": end - start,
        "attributes": format_attributes(span.attributes) or None,
        "dropped_attributes_count": span.dropped_attributes,
        "events": [_format_event(event) for event in span.events],
        "dropped_events_count": span.dropped_events,
        "links": [_format_link(link) for link in span.links],
        "dropped_links_count": span.dropped_links,
        "status": {
            "code": _OTLP_STATUS_CODES[span.status.status_code] or None,
            "message": span.status.description or None,
        },
        "resource": {
            "attributes": format_attributes(span.resource.attributes),
            "dropped_attributes_count": 0,
        },
        "resource_schema_url": span.resource.schema_url or None,
        "instrumentation_scope": {
            "name": (scope.name or None) if scope else None,
            "version": (scope.version or None) if scope else None,
            "attributes": (
                format_attributes(getattr(scope, "attributes", None)) or None
            ),
            "dropped_attributes_count": 0,
        },
        "scope_schema_url": (scope.schema_url or None) if scope else None,
        "apphub": {
            "application": {"container": None, "location": None, "id": None},
            "service": {
                "id": None,
                "environment_type": None,
                "criticality_type": None,
            },
            "workload": {
                "id": None,
                "environment_type": None,
                "criticality_type": None,
            },
        },
    }


def format_attributes(attributes: Mapping[str, Any] | None) -> dict[str, Any]:
    """Formats an attribute mapping as Cloud Trace stores it in `_AllSpans`.

    Args:
        attributes: Attributes from a span, event, link, resource, or scope,
            or None if unset.

    Returns:
        A dict where integers (including inside sequences) are converted to
        decimal strings, sequences to lists, and strings, booleans, and floats
        are preserved.
    """
    if not attributes:
        return {}
    return {
        key: format_attribute_value(value) for key, value in attributes.items()
    }


def format_attribute_value(value: Any) -> Any:
    """Formats one attribute value using OTLP JSON int64 encoding.

    Args:
        value: A scalar attribute value or a sequence of scalars.

    Returns:
        The value with integers converted to decimal strings and sequences to
        lists.
    """
    if isinstance(value, bool):
        return value
    if isinstance(value, int):
        return str(value)
    if isinstance(value, (list, tuple)):
        return [format_attribute_value(item) for item in value]
    return value


def format_timestamp(unix_nano: int) -> str:
    """Formats a nanosecond timestamp as a BigQuery `TIMESTAMP` string.

    Args:
        unix_nano: Timestamp in nanoseconds since the Unix epoch.

    Returns:
        An RFC 3339 UTC string with microsecond precision (for example,
        `2026-01-01T00:00:00.001000Z`).
    """
    moment = _EPOCH + datetime.timedelta(microseconds=unix_nano // 1_000)
    return moment.strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def build_stable_stacktrace(stacktrace: str, kept_dir: Path) -> str:
    """Strips environment-specific frames from a Python stack trace.

    Frame paths and line numbers outside the scenario scripts vary across
    machines, virtual environments, and Python versions, which would break
    byte-identical recordings. Only the exception lines and frames under
    `kept_dir` are retained.

    Each input line is handled by kind:

    1. Frame header (`  File "...", line N`): kept with its path made relative
       to `kept_dir.parent` if the file is inside `kept_dir`; otherwise
       collapsed into a single `  ...` line per run of omitted frames.
    2. Frame detail (indented by 4+ spaces, such as source and caret lines):
       kept only when its enclosing frame is kept.
    3. Any other line (`Traceback` header, exception type and message, or
       chained-exception separator): kept as is.

    Args:
        stacktrace: A stack trace formatted by `traceback.format_exception`.
        kept_dir: Directory whose frames are kept (for example, `scenarios/`).

    Returns:
        The normalized stack trace ending with a newline.
    """
    kept_prefix = f"{kept_dir}/"
    lines: list[str] = []
    keep_frame = True
    for line in stacktrace.splitlines():
        frame = _FRAME_LINE.match(line)
        if frame:
            path = frame.group("path")
            keep_frame = path.startswith(kept_prefix)
            if keep_frame:
                relative = f"{kept_dir.name}/{path.removeprefix(kept_prefix)}"
                lines.append(line.replace(f'"{path}"', f'"{relative}"', 1))
            elif lines[-1:] != [_OMITTED_FRAMES]:
                lines.append(_OMITTED_FRAMES)
        elif line.startswith(_FRAME_DETAIL_INDENT):
            if keep_frame:
                lines.append(line)
        else:
            keep_frame = True
            lines.append(line)
    return "\n".join(lines) + "\n"


def _require_time(unix_nano: int | None) -> int:
    """Validates that a span timestamp is present.

    Args:
        unix_nano: Timestamp in nanoseconds since the Unix epoch, or None if
            the span is unfinished.

    Returns:
        The validated timestamp.

    Raises:
        ValueError: `unix_nano` is None.
    """
    if unix_nano is None:
        raise ValueError("A finished span must have start and end times")
    return unix_nano


def _format_kind(kind: SpanKind) -> int:
    """Converts an OpenTelemetry Python SDK `SpanKind` to its OTLP enum number.

    Args:
        kind: The SDK span kind (`INTERNAL` is 0 in the Python SDK).

    Returns:
        The OTLP `SpanKind` integer, where 0 is `SPAN_KIND_UNSPECIFIED` and
        `INTERNAL` is 1.
    """
    return kind.value + 1


def _format_event(event: Event) -> dict[str, Any]:
    """Formats one span event for the `_AllSpans` `events` column.

    Args:
        event: The span event to format.

    Returns:
        The event record, with `exception.stacktrace` normalized via
        `build_stable_stacktrace` when present.
    """
    time = event.timestamp
    attributes = format_attributes(event.attributes)
    stacktrace = attributes.get(_STACKTRACE_ATTRIBUTE)
    if isinstance(stacktrace, str):
        attributes[_STACKTRACE_ATTRIBUTE] = build_stable_stacktrace(
            stacktrace, SCENARIOS_DIR
        )
    return {
        "time": format_timestamp(time),
        "time_unix_nano": time,
        "name": event.name,
        "attributes": attributes,
        "dropped_attributes_count": event.dropped_attributes,
    }


def _format_link(link: Link) -> dict[str, Any]:
    """Formats one span link for the `_AllSpans` `links` column.

    Args:
        link: The span link to format.

    Returns:
        The link record.
    """
    return {
        "trace_id": format_trace_id(link.context.trace_id),
        "span_id": format_span_id(link.context.span_id),
        "trace_state": link.context.trace_state.to_header(),
        "attributes": format_attributes(link.attributes),
        "dropped_attributes_count": link.dropped_attributes,
    }
