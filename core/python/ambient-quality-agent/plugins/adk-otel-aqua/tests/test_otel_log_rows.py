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

"""Tests for decoding Cloud Logging entries into log rows."""

from __future__ import annotations

from typing import Any

import pytest
from adk_otel_aqua import InstrumentationScope, LogRow

_TRACE_ID = "0af7651916cd43dd8448eb211c80319c"
# 2026-01-01T00:00:00.123456789Z.
_TIME = 1_767_225_600_123_456_789


def _build_entry() -> dict[str, Any]:
    """Builds a Cloud Logging entry as `entries.list` returns it.

    Returns:
        The entry, keyed by camelCase field name.
    """
    return {
        "insertId": "abc123",
        "logName": "projects/p/logs/gen_ai.choice",
        "timestamp": "2026-01-01T00:00:00.123456789Z",
        "receiveTimestamp": "2026-01-01T00:00:01Z",
        "resource": {"type": "generic_task", "labels": {"job": "agent"}},
        "labels": {
            "event.name": "gen_ai.choice",
            "gen_ai.usage.input_tokens": "12",
            "gen_ai.input.messages": '[{"role":"user"}]',
        },
        "jsonPayload": {"index": 0.0, "message": {"role": "model"}},
        "trace": _TRACE_ID,
        "spanId": "b7ad6b7169203331",
        "traceSampled": True,
        "otel": {
            "resource": {"attributes": {"service.name": "agent"}},
            "scope": {
                "name": "opentelemetry.instrumentation.google_genai",
                "version": "0.7b1",
                "attributes": {"gcp.client.name": "google.genai"},
            },
        },
    }


def test_an_entry_decodes() -> None:
    assert LogRow.from_log_entry(_build_entry()) == LogRow(
        trace_id=_TRACE_ID,
        span_id="b7ad6b7169203331",
        event_name="gen_ai.choice",
        time_unix_nano=_TIME,
        attributes={
            "event.name": "gen_ai.choice",
            "gen_ai.usage.input_tokens": "12",
            "gen_ai.input.messages": '[{"role":"user"}]',
        },
        body={"index": 0.0, "message": {"role": "model"}},
        scope=InstrumentationScope(
            name="opentelemetry.instrumentation.google_genai", version="0.7b1"
        ),
    )


def test_a_trace_resource_name_is_accepted() -> None:
    entry = _build_entry()
    entry["trace"] = f"projects/p/traces/{_TRACE_ID}"

    assert LogRow.from_log_entry(entry).trace_id == _TRACE_ID


def test_an_entry_without_otel_has_an_empty_scope() -> None:
    entry = _build_entry()
    del entry["otel"]

    assert LogRow.from_log_entry(entry).scope == InstrumentationScope(
        name="", version=""
    )


def test_the_event_name_falls_back_to_the_decoded_log_id() -> None:
    entry = _build_entry()
    del entry["labels"]
    entry["logName"] = "projects/p/logs/aiplatform.googleapis.com%2Fstdout"

    row = LogRow.from_log_entry(entry)

    assert row.event_name == "aiplatform.googleapis.com/stdout"
    assert row.attributes == {}


def test_an_empty_event_name_label_falls_back_to_the_log_id() -> None:
    entry = _build_entry()
    entry["labels"] = {"event.name": ""}

    assert LogRow.from_log_entry(entry).event_name == "gen_ai.choice"


def test_an_entry_outside_a_span_has_no_span_id() -> None:
    entry = _build_entry()
    del entry["spanId"]

    assert LogRow.from_log_entry(entry).span_id is None


def test_an_upper_case_trace_id_is_lowered() -> None:
    entry = _build_entry()
    entry["trace"] = f"projects/p/traces/{_TRACE_ID.upper()}"

    assert LogRow.from_log_entry(entry).trace_id == _TRACE_ID


def test_a_text_payload_is_the_body() -> None:
    entry = _build_entry()
    del entry["jsonPayload"]
    entry["textPayload"] = "plain text"

    assert LogRow.from_log_entry(entry).body == "plain text"


def test_an_entry_without_payload_has_no_body() -> None:
    entry = _build_entry()
    del entry["jsonPayload"]

    assert LogRow.from_log_entry(entry).body is None


@pytest.mark.parametrize(
    ("timestamp", "expected"),
    [
        ("2026-01-01T00:00:00Z", _TIME - 123_456_789),
        ("2026-01-01T00:00:00.1Z", _TIME - 23_456_789),
        ("2026-01-01T02:00:00.123456789+02:00", _TIME),
        ("2025-12-31T23:30:00.123456789-00:30", _TIME),
    ],
)
def test_timestamps_keep_nanoseconds_and_offsets(
    timestamp: str, expected: int
) -> None:
    entry = _build_entry()
    entry["timestamp"] = timestamp

    assert LogRow.from_log_entry(entry).time_unix_nano == expected


@pytest.mark.parametrize(
    ("field", "value", "match"),
    [
        ("trace", None, r"^log entry of span 'b7ad6b7169203331': .*'trace'"),
        ("trace", "projects/p/traces/xyz", "'trace' must be"),
        ("trace", f"traces/{_TRACE_ID}", "'trace' must be"),
        ("otel", "x", "'otel'"),
        ("otel", {"scope": {"name": 1}}, "'otel.scope.name'"),
        ("timestamp", None, "'timestamp'"),
        ("timestamp", "2026-01-01 00:00:00Z", "'timestamp'"),
        ("timestamp", "2026-13-01T00:00:00Z", "invalid date"),
        ("labels", ["a"], "'labels'"),
        ("jsonPayload", "[1]", "'jsonPayload'"),
        ("textPayload", 3, "'textPayload'"),
        ("spanId", 3, r"^log entry: .*'spanId'"),
    ],
)
def test_a_malformed_field_is_rejected(
    field: str, value: Any, match: str
) -> None:
    entry = _build_entry()
    if field == "textPayload":
        del entry["jsonPayload"]
    entry[field] = value

    with pytest.raises(ValueError, match=match):
        LogRow.from_log_entry(entry)


def test_an_entry_without_an_event_name_is_rejected() -> None:
    entry = _build_entry()
    del entry["labels"]
    del entry["logName"]

    with pytest.raises(ValueError, match="no event name"):
        LogRow.from_log_entry(entry)
