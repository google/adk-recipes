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

"""Typed reads of span attribute values.

`SpanRow.attributes` keeps values as stored: Cloud Trace stores integer
attributes as decimal strings, and the GenAI instrumentation writes message
attributes as JSON text. Each function raises `TrajectoryNotConvertible` for a
malformed value. For an absent key, `extract_required_str_attribute` raises
and the other functions return None. `extract_adk_content_attribute` also
returns None for ADK's empty object. `extract_error_type` reads the error type
of a span from its `error.type` attribute or its first `exception` event, and
raises when that event dropped attributes or when the span has the status
ERROR but records no error type.
`extract_exception_event` returns the first `exception` event of a span.
"""

from __future__ import annotations

import json
from collections.abc import Mapping
from typing import Any

from adk_otel_aqua.data_type_parsers import parse_int
from adk_otel_aqua.rows import SpanEvent, SpanRow, StatusCode
from adk_otel_aqua.telemetry import TrajectoryNotConvertible

# ADK writes the empty object to its legacy content attributes when its legacy
# content setting is off.
ADK_EMPTY_CONTENT = "{}"
ERROR_TYPE_KEY = "error.type"
EXCEPTION_TYPE_KEY = "exception.type"
EXCEPTION_MESSAGE_KEY = "exception.message"
EXCEPTION_STACKTRACE_KEY = "exception.stacktrace"
_EXCEPTION_EVENT = "exception"


def extract_str_attribute(span: SpanRow, key: str) -> str | None:
    """Reads a string attribute of a span.

    Args:
        span: The span.
        key: The attribute key.

    Returns:
        The value; None when the span has no such attribute.

    Raises:
        TrajectoryNotConvertible: The value is not a string.
    """
    value = span.attributes.get(key)
    if value is None or isinstance(value, str):
        return value
    raise TrajectoryNotConvertible(
        f"span {span.span_id!r}: attribute {key!r} must be a string,"
        f" got {value!r}"
    )


def extract_required_str_attribute(span: SpanRow, key: str) -> str:
    """Reads a string attribute that a span must have.

    Args:
        span: The span.
        key: The attribute key.

    Returns:
        The value.

    Raises:
        TrajectoryNotConvertible: The span has no such attribute, or the
            value is not a string.
    """
    value = extract_str_attribute(span, key)
    if value is None:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the span has no attribute {key!r}"
        )
    return value


def extract_int_attribute(span: SpanRow, key: str) -> int | None:
    """Reads an integer attribute of a span.

    Args:
        span: The span.
        key: The attribute key.

    Returns:
        The value, from an int or a decimal string; None when the span has no
        such attribute.

    Raises:
        TrajectoryNotConvertible: The value is neither an int nor a decimal
            string.
    """
    value = span.attributes.get(key)
    if value is None:
        return None
    try:
        return parse_int(value, key, f"span {span.span_id!r}")
    except ValueError as exc:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {key!r} must be an integer or"
            f" a decimal string, got {value!r}"
        ) from exc


def extract_json_attribute(span: SpanRow, key: str) -> Any | None:
    """Reads a JSON attribute from text or an already decoded collection.

    Values truncated at the attribute size limit are invalid JSON and fail the
    conversion because their content is lost.

    Args:
        span: The span.
        key: The attribute key.

    Returns:
        The decoded value (lists and dicts are returned as is); None when the
        attribute is absent or holds JSON `null`.

    Raises:
        TrajectoryNotConvertible: The text is not valid JSON, or the value is
            neither text, a list, nor a dict.
    """
    value = span.attributes.get(key)
    if value is None or isinstance(value, list | dict):
        return value
    if not isinstance(value, str):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {key!r} must be JSON text,"
            f" got {value!r}"
        )
    try:
        return json.loads(value)
    except json.JSONDecodeError as exc:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {key!r} is not valid JSON,"
            f" possibly cut at the attribute size limit: {exc}"
        ) from exc


def extract_adk_content_attribute(
    span: SpanRow, key: str
) -> Mapping[str, Any] | None:
    """Reads a legacy content attribute of ADK's `call_llm` span.

    Args:
        span: The `call_llm` span.
        key: The attribute key, `gcp.vertex.agent.llm_request` or
            `gcp.vertex.agent.llm_response`.

    Returns:
        The decoded JSON object; None when the attribute is absent or holds
        the empty object, which ADK writes when its legacy content setting is
        off.

    Raises:
        TrajectoryNotConvertible: The value is not valid JSON (for example,
            cut at the attribute size limit) or not a JSON object.
    """
    if span.attributes.get(key, ADK_EMPTY_CONTENT) == ADK_EMPTY_CONTENT:
        return None
    value = extract_json_attribute(span, key)
    if not isinstance(value, dict):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {key!r} must be a JSON object"
        )
    return value


def extract_error_type(span: SpanRow) -> str | None:
    """Extracts the type of the error that a span records.

    Args:
        span: The span.

    Returns:
        The `error.type` attribute; otherwise the `exception.type` of the first
        `exception` event; None when the span records neither.

    Raises:
        TrajectoryNotConvertible: A value is not a string; the span has no
            `error.type` and its first `exception` event dropped attributes,
            so the error type may be lost; or the span has the status ERROR
            but records no error type, so the error is lost.
    """
    error_type = extract_str_attribute(span, ERROR_TYPE_KEY)
    if error_type is not None:
        return error_type
    exception = extract_exception_event(span)
    if exception is not None:
        if exception.dropped_attributes_count > 0:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the {_EXCEPTION_EVENT!r} event dropped"
                f" attributes, so the error type may be lost"
            )
        exception_type = exception.attributes.get(EXCEPTION_TYPE_KEY)
        if not isinstance(exception_type, str):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the {_EXCEPTION_EVENT!r} event has no"
                f" string {EXCEPTION_TYPE_KEY!r}"
            )
        return exception_type
    if span.status.code is StatusCode.ERROR:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the span has the status ERROR but records"
            f" no error type ({ERROR_TYPE_KEY!r} or an {_EXCEPTION_EVENT!r}"
            f" event)"
        )
    return None


def extract_exception_event(span: SpanRow) -> SpanEvent | None:
    """Extracts the first `exception` event of a span.

    ADK records a raised tool exception as an `exception` event; subsequent
    events for the same exception are duplicates.

    Args:
        span: The span.

    Returns:
        The first `exception` event in row order; None when the span has none.
    """
    return next(
        (event for event in span.events if event.name == _EXCEPTION_EVENT), None
    )
