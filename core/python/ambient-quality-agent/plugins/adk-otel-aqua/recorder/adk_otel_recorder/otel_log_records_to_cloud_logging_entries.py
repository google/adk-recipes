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

"""Formats OpenTelemetry SDK log records as Cloud Logging API `LogEntry` JSON.

In a deployment, ADK sends log records over OTLP to the Telemetry API
(`telemetry.googleapis.com`), which builds each `LogEntry` on the server.
This module emulates that server-side mapping so `LogRow.from_log_entry` can
decode recorded logs the same way it decodes logs fetched from Cloud Logging.

The mapping follows these sources:

- Google's "OTLP log record to log entry mapping" specification.
- Sanitized entries from a deployed Agent Runtime agent
  (`tests/fixtures/real/`).
- Entries stored in Google Cloud for the recorder's scenarios (compared value
  by value) and for probe records covering cases outside the scenarios.

Where the sources disagree or the specification is silent, the code follows
the stored entries and notes the difference in a comment.

The output matches the JSON representation returned by the Cloud Logging API
(`entries.list` and `gcloud logging read --format=json`), except for
`insertId` and `receiveTimestamp`. Cloud Logging assigns those two fields at
ingestion time, and the converter does not read them.

Only the parts of the mapping exercised by ADK are implemented. Of the
attributes that move to `httpRequest`, only `server.address` is emulated,
because it is the only one present in ADK telemetry. Records that use other
unimplemented attribute mappings (such as the other `httpRequest` attributes
or `sourceLocation`) raise `ValueError` rather than producing an incomplete
entry.
"""

from __future__ import annotations

import base64
import datetime
import json
import urllib.parse
from collections.abc import Callable, Mapping, Sequence
from typing import Any

from opentelemetry.trace import format_span_id, format_trace_id

# Fallback attributes that name the log when `log_record.event_name` is unset,
# in the specification's order of precedence. The matched attribute stays a
# label, except for the attributes in `_UNLABELED_LOG_NAME_ATTRIBUTES`.
_LOG_NAME_ATTRIBUTES = (
    "log.name",
    "gcp.log.name",
    "log_name",
    "gcp.log_name",
    "logging.googleapis.com/logName",
    "service.name",
    "gcp.service.name",
    "service_name",
    "gcp.service_name",
    "event.name",
    "gcp.event.name",
    "event_name",
    "gcp.event_name",
)
# Log name attributes that the Telemetry API never stores as labels, whether
# or not they name the log.
_UNLABELED_LOG_NAME_ATTRIBUTES = ("gcp.log_name", "log_name")
# Attributes that the Telemetry API moves from `labels` to `httpRequest`,
# besides `server.address`. Not emulated because ADK telemetry never sets them.
_UNEMULATED_HTTP_REQUEST_ATTRIBUTES = frozenset(
    {
        "client.address",
        "http.request.method",
        "url.full",
        "http.response.status_code",
        "user_agent.original",
        "network.protocol.version",
        "http.request.body.size",
        "http.response.body.size",
    }
)
# Unemulated attribute prefixes that the Telemetry API maps to top-level
# `LogEntry` fields (`httpRequest`, `operation`, `sourceLocation`) rather than
# `labels`.
_UNEMULATED_ATTRIBUTE_PREFIXES = (
    "gcp.http_request",
    "http_request",
    "gcp.operation",
    "code.",
)
_RESOURCE_TYPE_ATTRIBUTE = "gcp.resource_type"
# Monitored-resource label keys for each `gcp.resource_type` hint. The
# specification does not document `gcp.resource_type`; these label keys come
# from real Agent Runtime entries, which copy them from resource attributes of
# the same name.
_HINTED_RESOURCE_LABELS = {
    "aiplatform.googleapis.com/ReasoningEngine": (
        "location",
        "reasoning_engine_id",
        "resource_container",
    ),
}
# Resource attributes that supply the `project_id` label, in order of
# precedence.
_PROJECT_ATTRIBUTES = (
    "project_id",
    "gcp.project.id",
    "gcp.project_id",
    "gcp.dest_project_id",
    "gcp.resource.container",
    "resource_container",
    "cloud.account.id",
    "cloud.account_id",
)
_LOCATION_ATTRIBUTES = ("location", "cloud.availability_zone", "cloud.region")
_NAMESPACE_ATTRIBUTES = ("namespace", "service.namespace")
# Inclusive upper bounds of OpenTelemetry severity numbers for each Cloud
# Logging `LogSeverity`.
_SEVERITY_RANGES = (
    (8, "DEBUG"),
    (10, "INFO"),
    (12, "NOTICE"),
    (16, "WARNING"),
    (20, "ERROR"),
    (22, "CRITICAL"),
    (23, "ALERT"),
    (24, "EMERGENCY"),
)
_NANOS_PER_SECOND = 1_000_000_000


def extract_log_time(record: Any) -> int:
    """Extracts the timestamp that the Telemetry API assigns to a log record.

    Args:
        record: A `ReadableLogRecord` from the in-memory log exporter.

    Returns:
        `log_record.timestamp` in nanoseconds since the Unix epoch, or
        `log_record.observed_timestamp` when `timestamp` is unset or 0.

    Raises:
        ValueError: Both `timestamp` and `observed_timestamp` are unset or 0.
    """
    log_record = record.log_record
    time = log_record.timestamp or log_record.observed_timestamp
    if not time:
        raise ValueError("A log record must have a timestamp")
    return time


def format_log_entry(
    record: Any, project_id: str, unix_nano: int
) -> dict[str, Any]:
    """Formats an exported log record as a Cloud Logging `LogEntry` dict.

    1. Rejects records with attributes whose mapping is not emulated: the
       prefixes in `_UNEMULATED_ATTRIBUTE_PREFIXES` and the attributes in
       `_UNEMULATED_HTTP_REQUEST_ATTRIBUTES`.
    2. Resolves the log ID from `log_record.event_name`, or else from the
       first matching attribute in `_LOG_NAME_ATTRIBUTES`.
    3. Removes the attributes that never become labels:
       `_UNLABELED_LOG_NAME_ATTRIBUTES`, and `server.address`, which becomes
       `httpRequest.serverIp`.
    4. Assembles `logName`, `resource`, `timestamp`, `labels`, `otel`,
       `httpRequest`, trace correlation fields, `severity`, and the payload
       field, then drops keys whose values are empty, except `jsonPayload`.

    Args:
        record: A `ReadableLogRecord` exported by ADK's log processor,
            carrying its `resource` and `instrumentation_scope`.
        project_id: Google Cloud project ID used in `logName` and as the
            fallback `project_id` resource label.
        unix_nano: Entry timestamp in nanoseconds since the Unix epoch (either
            the record's timestamp or a deterministic replacement).

    Returns:
        A JSON-serializable `LogEntry` dict with camelCase keys and empty
        fields omitted, except an empty `jsonPayload`.

    Raises:
        ValueError: The record contains an unemulated attribute, no event name
            or attribute names the log, the resource has an unknown
            `gcp.resource_type`, or the body type has no payload mapping.
    """
    log_record = record.log_record
    attributes = dict(log_record.attributes or {})
    unemulated = sorted(
        key
        for key in attributes
        if key.startswith(_UNEMULATED_ATTRIBUTE_PREFIXES)
        or key in _UNEMULATED_HTTP_REQUEST_ATTRIBUTES
    )
    if unemulated:
        raise ValueError(
            f"The Telemetry API mapping of attributes {unemulated} is not"
            " emulated"
        )
    log_id = log_record.event_name
    if not log_id:
        log_name_attribute = next(
            (key for key in _LOG_NAME_ATTRIBUTES if attributes.get(key)), None
        )
        if log_name_attribute is None:
            raise ValueError("No event name or attribute names the log")
        log_id = str(attributes[log_name_attribute])
    for key in _UNLABELED_LOG_NAME_ATTRIBUTES:
        attributes.pop(key, None)
    server_address = attributes.pop("server.address", None)
    entry: dict[str, Any] = {
        "logName": (
            f"projects/{project_id}/logs/{urllib.parse.quote(log_id, safe='')}"
        ),
        "resource": build_monitored_resource(record.resource, project_id),
        "timestamp": format_rfc3339_nanos(unix_nano),
        "labels": {
            key: format_label_value(value) for key, value in attributes.items()
        },
        "otel": _build_otel_field(record),
    }
    if server_address:
        entry["httpRequest"] = {"serverIp": str(server_address)}
    # Real Telemetry API entries store the bare 32-digit hex trace ID in
    # `trace`, without the `projects/<project>/traces/` prefix used by
    # entries written through the Cloud Logging API.
    if log_record.trace_id:
        entry["trace"] = format_trace_id(log_record.trace_id)
    if log_record.span_id:
        entry["spanId"] = format_span_id(log_record.span_id)
    if log_record.trace_flags is not None and log_record.trace_flags.sampled:
        entry["traceSampled"] = True
    severity = _resolve_severity(log_record.severity_number)
    if severity:
        entry["severity"] = severity
    entry.update(_build_payload(log_record.body))
    # Cloud Logging stores an empty map body as `"jsonPayload": {}`.
    return {
        key: value
        for key, value in entry.items()
        if value or key == "jsonPayload"
    }


def build_monitored_resource(resource: Any, project_id: str) -> dict[str, Any]:
    """Builds the `LogEntry.resource` object from an OpenTelemetry `Resource`.

    1. If `gcp.resource_type` is set, uses that monitored resource type and
       copies its declared labels from resource attributes of the same name.
    2. Otherwise, if both a service/function name and instance ID are present
       (`service.name` + `service.instance.id`, or `faas.name` +
       `faas.instance`), builds a `generic_task` resource.
    3. Otherwise, builds a `generic_node` resource.

    A hinted resource keeps an empty label as `""`; `generic_task` and
    `generic_node` resources omit empty labels, matching Cloud Logging.

    Args:
        resource: The record's OpenTelemetry `Resource` (after ADK's log
            processor merged in its resource hints), or None.
        project_id: Fallback Google Cloud project ID when no attribute in
            `_PROJECT_ATTRIBUTES` is set on `resource`.

    Returns:
        A monitored resource dict with `type` and `labels`.

    Raises:
        ValueError: `gcp.resource_type` is set to a type not in
            `_HINTED_RESOURCE_LABELS`.
    """
    attributes = dict(resource.attributes) if resource else {}
    hinted_type = attributes.get(_RESOURCE_TYPE_ATTRIBUTE)
    if hinted_type:
        if hinted_type not in _HINTED_RESOURCE_LABELS:
            raise ValueError(f"Unknown gcp.resource_type {hinted_type!r}")
        return {
            "type": hinted_type,
            "labels": {
                label: str(attributes.get(label, ""))
                for label in _HINTED_RESOURCE_LABELS[hinted_type]
            },
        }
    # Non-Kubernetes, non-VM fallback rows from the specification's resource
    # mapping table. `project_id` falls back to the destination project
    # because every Cloud Logging monitored resource requires a project.
    labels = {
        "project_id": (
            _resolve_attribute(attributes, _PROJECT_ATTRIBUTES) or project_id
        ),
        "location": _resolve_attribute(attributes, _LOCATION_ATTRIBUTES),
        "namespace": _resolve_attribute(attributes, _NAMESPACE_ATTRIBUTES),
    }
    if (
        attributes.get("service.name") and attributes.get("service.instance.id")
    ) or (attributes.get("faas.name") and attributes.get("faas.instance")):
        resource_type = "generic_task"
        labels["job"] = _resolve_attribute(
            attributes, ("job", "service.name", "faas.name")
        )
        labels["task_id"] = _resolve_attribute(
            attributes, ("task_id", "service.instance.id", "faas.instance")
        )
    else:
        resource_type = "generic_node"
        labels["node_id"] = _resolve_attribute(
            attributes, ("node_id", "host.id", "host_name")
        )
    return {
        "type": resource_type,
        "labels": {label: value for label, value in labels.items() if value},
    }


def format_label_value(value: Any) -> str:
    """Formats an OpenTelemetry attribute value as a Cloud Logging label string.

    Args:
        value: An OpenTelemetry log record attribute value.

    Returns:
        Strings unchanged; booleans as `"true"` or `"false"`; ints as decimal
        strings; floats in C `%g` form (6 significant digits); `bytes` as
        decoded text when valid UTF-8, or standard padded base64; sequences
        and mappings as compact JSON with sorted keys.
    """
    if isinstance(value, str):
        return value
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, float):
        return f"{value:g}"
    if isinstance(value, bytes):
        return _format_label_scalar(value)
    if isinstance(value, (list, tuple, Mapping)):
        # Real Telemetry API entries serialize map keys in sorted order rather
        # than the insertion order from instrumentation.
        return json.dumps(
            _format_json_value(value, _format_label_scalar),
            separators=(",", ":"),
            sort_keys=True,
            ensure_ascii=False,
        )
    return str(value)


def format_rfc3339_nanos(unix_nano: int) -> str:
    """Formats a nanosecond timestamp using protobuf JSON `Timestamp` precision.

    Args:
        unix_nano: Timestamp in nanoseconds since the Unix epoch.

    Returns:
        An RFC 3339 UTC string with 0, 3, 6, or 9 fractional digits (for
        example, `2026-10-28T12:04:07.312420873Z`), matching the Cloud Logging
        API output.
    """
    seconds, nanos = divmod(unix_nano, _NANOS_PER_SECOND)
    moment = datetime.datetime.fromtimestamp(seconds, tz=datetime.UTC)
    text = moment.strftime("%Y-%m-%dT%H:%M:%S")
    if nanos % 1_000_000 == 0:
        fraction = f".{nanos // 1_000_000:03d}" if nanos else ""
    elif nanos % 1_000 == 0:
        fraction = f".{nanos // 1_000:06d}"
    else:
        fraction = f".{nanos:09d}"
    return f"{text}{fraction}Z"


def _format_json_value(value: Any, format_scalar: Callable[[Any], Any]) -> Any:
    """Recursively converts an attribute or body value into JSON-compatible data.

    Args:
        value: A scalar, `bytes`, sequence, or mapping.
        format_scalar: Converter applied to every scalar, `bytes` included,
            because labels, payloads and `otel` encode them differently.

    Returns:
        A JSON-serializable value with mappings converted to `str`-keyed dicts,
        sequences converted to lists, and scalars converted by
        `format_scalar`.
    """
    if isinstance(value, Mapping):
        return {
            str(key): _format_json_value(item, format_scalar)
            for key, item in value.items()
        }
    if isinstance(value, (list, tuple)):
        return [_format_json_value(item, format_scalar) for item in value]
    return format_scalar(value)


def _format_label_scalar(value: Any) -> Any:
    """Formats a `bytes` label value, or a scalar inside a structured label value.

    Args:
        value: A top-level `bytes` attribute value, or a scalar element inside
            a list or mapping attribute.

    Returns:
        - `""` when `value` is None (matching real entries, where an empty
          OTLP `AnyValue` such as `parameters: None` in tool definitions
          becomes `""`).
        - For `bytes`, the decoded text when valid UTF-8, or standard padded
          base64, matching Cloud Logging.
        - Any other value unchanged.
    """
    if value is None:
        return ""
    if isinstance(value, bytes):
        try:
            return value.decode("utf-8")
        except UnicodeDecodeError:
            return base64.b64encode(value).decode("ascii")
    return value


def _format_payload_scalar(value: Any) -> Any:
    """Formats a scalar inside a `jsonPayload` as Cloud Logging stores it.

    Cloud Logging stores payload numbers as doubles: whole doubles come back
    as integers (`1200.0` as `1200`), and integers above 2^53 lose precision
    (`9007199254740993` as `9007199254740992`). The stored form of values in
    [1e15, 1e16) is not measured.

    Args:
        value: A scalar element of a map body.

    Returns:
        - For `bytes`, URL-safe base64 without padding.
        - For an int or float (excluding bool), the value formatted as a
          double at `%.15g` precision (or `%.17g` when `%.15g` does not
          round-trip): returned as an `int` if that text contains only digits
          and an optional sign, or as a `float` otherwise.
        - Any other value unchanged.
    """
    if isinstance(value, bytes):
        return base64.urlsafe_b64encode(value).rstrip(b"=").decode("ascii")
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return value
    double = float(value)
    text = f"{double:.15g}"
    if float(text) != double:
        text = f"{double:.17g}"
    return int(text) if text.lstrip("+-").isdigit() else double


def _format_otel_scalar(value: Any) -> Any:
    """Formats a scalar attribute value for `LogEntry.otel`.

    Args:
        value: A scalar resource or instrumentation-scope attribute value.

    Returns:
        Integers converted to `float` (as specified for `otel` attributes,
        though real entries contain only string attributes here), `bytes` as
        standard base64 with padding, and all other scalars unchanged.
    """
    if isinstance(value, bytes):
        return base64.b64encode(value).decode("ascii")
    if isinstance(value, int) and not isinstance(value, bool):
        return float(value)
    return value


def _build_payload(body: Any) -> dict[str, Any]:
    """Builds the `LogEntry` payload field from `log_record.body`.

    Args:
        body: The log record body.

    Returns:
        - `{}` when `body` is None.
        - `{"jsonPayload": ...}` when `body` is a mapping.
        - `{"textPayload": ...}` when `body` is a string or a non-`bytes`
          sequence (elements joined with `"\\n"`).

    Raises:
        ValueError: `body` is of any other type (such as `int`, `float`,
            `bool`, or `bytes`), for which the specification defines no
            payload mapping.
    """
    if body is None:
        return {}
    if isinstance(body, Mapping):
        return {"jsonPayload": _format_json_value(body, _format_payload_scalar)}
    if isinstance(body, str):
        return {"textPayload": body}
    if isinstance(body, Sequence) and not isinstance(body, bytes):
        return {"textPayload": "\n".join(str(item) for item in body)}
    raise ValueError(f"No payload mapping for a body of type {type(body)}")


def _build_otel_field(record: Any) -> dict[str, Any]:
    """Builds the `otel` field containing the record's resource and scope.

    Args:
        record: The exported `ReadableLogRecord`.

    Returns:
        A dict with `resource` and `scope` sub-objects and any empty strings
        or empty dicts omitted (matching real entries, which omit empty fields
        such as `resource.schema_url`).
    """
    resource = record.resource
    scope = record.instrumentation_scope
    otel = {
        "resource": _drop_empty(
            {
                "attributes": _format_json_value(
                    dict(resource.attributes) if resource else {},
                    _format_otel_scalar,
                ),
                "schema_url": resource.schema_url if resource else "",
            }
        ),
        "scope": _drop_empty(
            {
                "name": scope.name if scope else "",
                "version": (scope.version or "") if scope else "",
                "attributes": _format_json_value(
                    dict(getattr(scope, "attributes", None) or {}),
                    _format_otel_scalar,
                ),
                "schema_url": (scope.schema_url or "") if scope else "",
            }
        ),
    }
    return _drop_empty(otel)


def _drop_empty(fields: dict[str, Any]) -> dict[str, Any]:
    """Filters out keys whose values are empty strings or empty dicts.

    Args:
        fields: Mapping of field names to values.

    Returns:
        A new dict without `""` or `{}` values.
    """
    return {
        key: value for key, value in fields.items() if value not in ("", {})
    }


def _resolve_attribute(
    attributes: Mapping[str, Any], keys: Sequence[str]
) -> str:
    """Returns the first truthy attribute value from `keys` as a string.

    Args:
        attributes: Resource attribute mapping.
        keys: Candidate attribute keys in order of precedence.

    Returns:
        `str(attributes[key])` for the first key with a truthy value, or `""`
        if none match.
    """
    return next(
        (str(attributes[key]) for key in keys if attributes.get(key)), ""
    )


def _resolve_severity(severity_number: Any) -> str:
    """Maps an OpenTelemetry `SeverityNumber` to a Cloud Logging severity name.

    Args:
        severity_number: The record's `SeverityNumber` enum, or None.

    Returns:
        The Cloud Logging `LogSeverity` name, or `""` when the severity is
        unset or `UNSPECIFIED` (0), which the API omits.
    """
    number = getattr(severity_number, "value", 0) or 0
    if number <= 0:
        return ""
    return next(
        (name for upper, name in _SEVERITY_RANGES if number <= upper), ""
    )
