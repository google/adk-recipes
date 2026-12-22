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

"""Tests for decoding `_AllSpans` rows."""

from __future__ import annotations

import datetime
import json
from typing import Any

import pytest
from adk_otel_aqua import (
    InstrumentationScope,
    SpanEvent,
    SpanRow,
    SpanStatus,
    StatusCode,
)

_START = 1_767_225_600_123_456_789
_END = 1_767_225_601_987_654_321

_ATTRIBUTES: dict[str, Any] = {
    "gen_ai.operation.name": "generate_content",
    "gen_ai.request.model": "gemini-2.5-flash",
    "gen_ai.usage.input_tokens": "12",
    "gen_ai.response.finish_reasons": ["STOP"],
}
_EVENT_ATTRIBUTES: dict[str, Any] = {"gen_ai.system": "gcp.vertex.agent"}
_RESOURCE_ATTRIBUTES: dict[str, Any] = {"service.name": "it-support-agent"}


def _build_object_row() -> dict[str, Any]:
    """Builds an LLM span row as the BigQuery Python client returns it.

    Returns:
        The row, with JSON columns as objects and INT64 columns as ints.
    """
    return {
        "trace_id": "0af7651916cd43dd8448eb211c80319c",
        "span_id": "b7ad6b7169203331",
        "trace_state": None,
        "parent_span_id": "00f067aa0ba902b7",
        "name": "call_llm",
        "kind": 1,
        "start_time": "2026-01-01T00:00:00.123456Z",
        "start_time_unix_nano": _START,
        "end_time": "2026-01-01T00:00:01.987654Z",
        "end_time_unix_nano": _END,
        "receive_time": "2026-01-01T00:00:02Z",
        "receive_time_unix_nano": _END + 1,
        "duration_nano": _END - _START,
        "attributes": dict(_ATTRIBUTES),
        "dropped_attributes_count": 1,
        "events": [
            {
                "time": "2026-01-01T00:00:01Z",
                "time_unix_nano": _START + 5,
                "name": "gen_ai.choice",
                "attributes": dict(_EVENT_ATTRIBUTES),
                "dropped_attributes_count": 2,
            }
        ],
        "dropped_events_count": 3,
        "links": [],
        "dropped_links_count": 0,
        "status": {"code": 2, "message": "quota exceeded"},
        "resource": {
            "attributes": dict(_RESOURCE_ATTRIBUTES),
            "dropped_attributes_count": 0,
        },
        "resource_schema_url": None,
        "instrumentation_scope": {
            "name": "gcp.vertex.agent",
            "version": "2.12.0",
            "attributes": None,
            "dropped_attributes_count": 0,
        },
        "scope_schema_url": None,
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


def _build_text_row() -> dict[str, Any]:
    """Builds the same row as `bq --format=json` returns it.

    Returns:
        The row, with JSON columns as text and INT64 columns as strings.
    """
    row = _build_object_row()
    for column in (
        "kind",
        "start_time_unix_nano",
        "end_time_unix_nano",
        "receive_time_unix_nano",
        "duration_nano",
        "dropped_attributes_count",
        "dropped_events_count",
    ):
        row[column] = str(row[column])
    row["attributes"] = json.dumps(row["attributes"])
    event = row["events"][0]
    event["time_unix_nano"] = str(event["time_unix_nano"])
    event["dropped_attributes_count"] = str(event["dropped_attributes_count"])
    event["attributes"] = json.dumps(event["attributes"])
    row["status"]["code"] = "2"
    row["resource"]["attributes"] = json.dumps(row["resource"]["attributes"])
    return row


_EXPECTED_SPAN = SpanRow(
    trace_id="0af7651916cd43dd8448eb211c80319c",
    span_id="b7ad6b7169203331",
    parent_span_id="00f067aa0ba902b7",
    name="call_llm",
    kind=1,
    start_time_unix_nano=_START,
    end_time_unix_nano=_END,
    attributes=_ATTRIBUTES,
    events=(
        SpanEvent(
            name="gen_ai.choice",
            time_unix_nano=_START + 5,
            attributes=_EVENT_ATTRIBUTES,
            dropped_attributes_count=2,
        ),
    ),
    status=SpanStatus(code=StatusCode.ERROR, message="quota exceeded"),
    resource_attributes=_RESOURCE_ATTRIBUTES,
    scope=InstrumentationScope(name="gcp.vertex.agent", version="2.12.0"),
    dropped_attributes_count=1,
    dropped_events_count=3,
)


@pytest.mark.parametrize(
    "build_row",
    [_build_object_row, _build_text_row],
    ids=["objects-and-ints", "json-text-and-decimal-strings"],
)
def test_a_row_decodes_from_either_bigquery_encoding(build_row) -> None:
    """The Python client and `bq --format=json` encode the same row
    differently; both decode to the same span, and extra columns are
    ignored."""
    assert SpanRow.from_dict(build_row()) == _EXPECTED_SPAN


def test_attribute_values_are_kept_as_decoded() -> None:
    """Integer attributes arrive as strings and stay strings, because only
    the converter knows which keys hold integers."""
    span = SpanRow.from_dict(_build_text_row())

    assert span.attributes["gen_ai.usage.input_tokens"] == "12"
    assert span.attributes["gen_ai.response.finish_reasons"] == ["STOP"]


@pytest.mark.parametrize("parent", [None, ""])
def test_a_root_span_has_no_parent(parent) -> None:
    row = _build_object_row()
    row["parent_span_id"] = parent

    assert SpanRow.from_dict(row).parent_span_id is None


def test_a_missing_parent_column_means_a_root_span() -> None:
    row = _build_object_row()
    del row["parent_span_id"]

    assert SpanRow.from_dict(row).parent_span_id is None


def test_missing_optional_columns_take_defaults() -> None:
    row = {
        "trace_id": "t1",
        "span_id": "s1",
        "name": "invocation",
        "start_time_unix_nano": "10",
        "end_time_unix_nano": "20",
    }

    span = SpanRow.from_dict(row)

    assert span == SpanRow(
        trace_id="t1",
        span_id="s1",
        parent_span_id=None,
        name="invocation",
        kind=0,
        start_time_unix_nano=10,
        end_time_unix_nano=20,
        attributes={},
        events=(),
        status=SpanStatus(code=StatusCode.UNSET, message=""),
        resource_attributes={},
        scope=InstrumentationScope(name="", version=""),
        dropped_attributes_count=0,
        dropped_events_count=0,
    )


def test_null_optional_columns_take_defaults() -> None:
    row = _build_object_row()
    row.update(
        kind=None,
        attributes=None,
        status={"code": None, "message": None},
        resource={"attributes": None},
        instrumentation_scope={"name": None, "version": None},
        dropped_attributes_count=None,
        dropped_events_count=None,
    )
    row["events"] = [{"time_unix_nano": 7}]

    span = SpanRow.from_dict(row)

    assert span.kind == 0
    assert span.attributes == {}
    assert span.events == (
        SpanEvent(
            name="", time_unix_nano=7, attributes={}, dropped_attributes_count=0
        ),
    )
    assert span.status == SpanStatus(code=StatusCode.UNSET, message="")
    assert span.resource_attributes == {}
    assert span.scope == InstrumentationScope(name="", version="")
    assert span.dropped_attributes_count == 0
    assert span.dropped_events_count == 0


def test_python_client_values_in_ignored_columns_are_ignored() -> None:
    """The Python client returns TIMESTAMP columns as `datetime` objects and
    NULL as None; the decoder does not read these columns."""
    timestamp = datetime.datetime(2026, 1, 1, tzinfo=datetime.UTC)
    row = _build_object_row()
    row.update(
        trace_state=None,
        start_time=timestamp,
        end_time=timestamp,
        receive_time=timestamp,
        resource_schema_url=None,
        scope_schema_url=None,
    )
    row["events"][0]["time"] = timestamp
    row["instrumentation_scope"]["attributes"] = None

    assert SpanRow.from_dict(row) == _EXPECTED_SPAN


def test_a_span_that_google_infrastructure_writes_decodes() -> None:
    """Google infrastructure request spans omit `kind`, `status`, and the
    instrumentation scope."""
    row = _build_object_row()
    row.update(
        kind=None,
        status=None,
        instrumentation_scope={
            "name": None,
            "version": None,
            "attributes": None,
            "dropped_attributes_count": 0,
        },
    )

    span = SpanRow.from_dict(row)

    assert span.kind == 0
    assert span.status == SpanStatus(code=StatusCode.UNSET, message="")
    assert span.scope == InstrumentationScope(name="", version="")


@pytest.mark.parametrize(
    "column",
    [
        "trace_id",
        "span_id",
        "name",
        "start_time_unix_nano",
        "end_time_unix_nano",
    ],
)
def test_a_missing_required_column_is_rejected(column) -> None:
    row = _build_object_row()
    del row[column]

    with pytest.raises(ValueError, match=column):
        SpanRow.from_dict(row)


def test_the_error_names_the_span_when_known() -> None:
    row = _build_object_row()
    del row["name"]

    with pytest.raises(ValueError, match=r"span 'b7ad6b7169203331'.*'name'"):
        SpanRow.from_dict(row)


@pytest.mark.parametrize(
    ("column", "value"),
    [
        ("trace_id", ""),
        ("trace_id", 5),
        ("parent_span_id", 5),
        ("start_time_unix_nano", "12.5"),
        ("start_time_unix_nano", " 12"),
        ("start_time_unix_nano", 12.0),
        ("start_time_unix_nano", True),
        ("kind", "internal"),
        ("dropped_events_count", "many"),
    ],
)
def test_a_malformed_column_is_rejected(column, value) -> None:
    row = _build_object_row()
    row[column] = value

    with pytest.raises(ValueError, match=column):
        SpanRow.from_dict(row)


@pytest.mark.parametrize(
    ("value", "message"),
    [
        ("{not json", "not valid JSON"),
        ('["a", "b"]', "must be a JSON object"),
        (["a", "b"], "must be a JSON object"),
        ("12", "must be a JSON object"),
    ],
)
def test_attributes_that_are_not_a_json_object_are_rejected(
    value, message
) -> None:
    row = _build_object_row()
    row["attributes"] = value

    with pytest.raises(ValueError, match=message):
        SpanRow.from_dict(row)


def test_malformed_resource_attributes_are_rejected() -> None:
    row = _build_object_row()
    row["resource"] = {"attributes": "[1]"}

    with pytest.raises(ValueError, match=r"resource\.attributes"):
        SpanRow.from_dict(row)


@pytest.mark.parametrize(
    "column", ["status", "resource", "instrumentation_scope"]
)
def test_a_record_column_that_is_not_an_object_is_rejected(column) -> None:
    row = _build_object_row()
    row[column] = "oops"

    with pytest.raises(ValueError, match=column):
        SpanRow.from_dict(row)


def test_a_non_string_scope_name_is_rejected() -> None:
    row = _build_object_row()
    row["instrumentation_scope"] = {"name": 5}

    with pytest.raises(ValueError, match=r"instrumentation_scope\.name"):
        SpanRow.from_dict(row)


@pytest.mark.parametrize("code", [3, "7"])
def test_an_unknown_status_code_is_rejected(code) -> None:
    row = _build_object_row()
    row["status"] = {"code": code, "message": ""}

    with pytest.raises(ValueError, match="unknown status code"):
        SpanRow.from_dict(row)


@pytest.mark.parametrize(
    ("events", "column"),
    [
        ({"name": "x"}, "events"),
        (["x"], "events"),
        ([{"name": "x"}], "events.time_unix_nano"),
        ([{"time_unix_nano": 1, "attributes": "[]"}], "events.attributes"),
    ],
)
def test_malformed_events_are_rejected(events, column) -> None:
    row = _build_object_row()
    row["events"] = events

    with pytest.raises(ValueError, match=column):
        SpanRow.from_dict(row)
