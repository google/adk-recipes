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

"""Tests for the emulated Telemetry API mapping of log records to entries."""

from __future__ import annotations

import json
import re
import types
from typing import Any

import pytest
from adk_otel_aqua import InstrumentationScope, LogRow
from adk_otel_recorder.determinism import SequentialIdGenerator
from adk_otel_recorder.otel_log_records_to_cloud_logging_entries import (
    build_monitored_resource,
    extract_log_time,
    format_label_value,
    format_log_entry,
    format_rfc3339_nanos,
)
from opentelemetry import trace
from opentelemetry._logs import LogRecord, SeverityNumber
from opentelemetry.sdk._logs import LoggerProvider
from opentelemetry.sdk._logs.export import (
    InMemoryLogRecordExporter,
    SimpleLogRecordProcessor,
)
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider

_PROJECT = "recorder-project"
_AGENT_RUNTIME_RESOURCE = {
    "service.name": "agent",
    "gcp.resource_type": "aiplatform.googleapis.com/ReasoningEngine",
    "location": "us-central1",
    "reasoning_engine_id": "123",
    "resource_container": "projects/recorder-project",
}
# 2026-01-01T00:00:00.123456789Z.
_TIME = 1_767_225_600_123_456_789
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
_ALL_BYTES_BASE64 = (
    "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1"
    "Njc4OTo7PD0+P0BBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWltcXV5fYGFiY2RlZmdoaWpr"
    "bG1ub3BxcnN0dXZ3eHl6e3x9fn+AgYKDhIWGh4iJiouMjY6PkJGSk5SVlpeYmZqbnJ2en6Ch"
    "oqOkpaanqKmqq6ytrq+wsbKztLW2t7i5uru8vb6/wMHCw8TFxsfIycrLzM3Oz9DR0tPU1dbX"
    "2Nna29zd3t/g4eLj5OXm5+jp6uvs7e7v8PHy8/T19vf4+fr7/P3+/w=="
)
_ALL_BYTES_URLSAFE_BASE64 = (
    "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1"
    "Njc4OTo7PD0-P0BBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWltcXV5fYGFiY2RlZmdoaWpr"
    "bG1ub3BxcnN0dXZ3eHl6e3x9fn-AgYKDhIWGh4iJiouMjY6PkJGSk5SVlpeYmZqbnJ2en6Ch"
    "oqOkpaanqKmqq6ytrq-wsbKztLW2t7i5uru8vb6_wMHCw8TFxsfIycrLzM3Oz9DR0tPU1dbX"
    "2Nna29zd3t_g4eLj5OXm5-jp6uvs7e7v8PHy8_T19vf4-fr7_P3-_w"
)


def _emit_record(
    resource_attributes: dict[str, Any] | None = None, **record: Any
) -> Any:
    """Emits one log record inside a span and returns the exported record.

    Args:
        resource_attributes: The resource of the logger provider; the Agent
            Runtime resource after ADK's log processor when None.
        **record: Keyword arguments of the API `LogRecord`, without context.

    Returns:
        The `ReadableLogRecord` that the in-memory exporter holds.
    """
    exporter = InMemoryLogRecordExporter()
    provider = LoggerProvider(
        resource=Resource(
            resource_attributes
            if resource_attributes is not None
            else _AGENT_RUNTIME_RESOURCE
        )
    )
    provider.add_log_record_processor(SimpleLogRecordProcessor(exporter))
    logger = provider.get_logger(
        "opentelemetry.instrumentation.google_genai",
        "0.7b2",
        "https://opentelemetry.io/schemas/1.30.0",
        {"gcp.client.name": "google.genai"},
    )
    tracer = TracerProvider(id_generator=SequentialIdGenerator()).get_tracer(
        "test"
    )
    with tracer.start_as_current_span("span") as span:
        logger.emit(
            LogRecord(
                context=trace.set_span_in_context(span),
                timestamp=record.pop("timestamp", _TIME),
                **record,
            )
        )
    (exported,) = exporter.get_finished_logs()
    return exported


def test_an_agent_runtime_record_matches_the_real_entry_shape() -> None:
    record = _emit_record(
        attributes={
            "event.name": "gen_ai.client.inference.operation.details",
            "gcp.log_name": "aiplatform.googleapis.com/reasoning_engine_stdout",
            "gen_ai.usage.input_tokens": 14041,
            "gen_ai.response.finish_reasons": ("stop",),
        }
    )

    assert format_log_entry(record, _PROJECT, _TIME) == {
        "logName": (
            "projects/recorder-project/logs/"
            "aiplatform.googleapis.com%2Freasoning_engine_stdout"
        ),
        "resource": {
            "type": "aiplatform.googleapis.com/ReasoningEngine",
            "labels": {
                "location": "us-central1",
                "reasoning_engine_id": "123",
                "resource_container": "projects/recorder-project",
            },
        },
        "timestamp": "2026-01-01T00:00:00.123456789Z",
        "labels": {
            "event.name": "gen_ai.client.inference.operation.details",
            "gen_ai.usage.input_tokens": "14041",
            "gen_ai.response.finish_reasons": '["stop"]',
        },
        "otel": {
            "resource": {"attributes": _AGENT_RUNTIME_RESOURCE},
            "scope": {
                "name": "opentelemetry.instrumentation.google_genai",
                "version": "0.7b2",
                "attributes": {"gcp.client.name": "google.genai"},
                "schema_url": "https://opentelemetry.io/schemas/1.30.0",
            },
        },
        "trace": "00000000000000000000000000000001",
        "spanId": "0000000000000001",
        "traceSampled": True,
    }


def test_server_side_fields_are_absent() -> None:
    record = _emit_record(event_name="e")

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert "insertId" not in entry
    assert "receiveTimestamp" not in entry


def test_the_event_name_names_the_log_and_gcp_log_name_is_no_label() -> None:
    record = _emit_record(
        event_name="gen_ai.choice",
        attributes={"gcp.log_name": "adk-otel", "event.name": "gen_ai.choice"},
    )

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["logName"] == "projects/recorder-project/logs/gen_ai.choice"
    assert entry["labels"] == {"event.name": "gen_ai.choice"}


def test_only_gcp_log_name_and_log_name_are_dropped_from_the_labels() -> None:
    attributes = {key: f"value-{key}" for key in _LOG_NAME_ATTRIBUTES}
    record = _emit_record(event_name="custom.event", attributes=attributes)

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["logName"] == "projects/recorder-project/logs/custom.event"
    assert set(entry["labels"]) == set(_LOG_NAME_ATTRIBUTES) - {
        "gcp.log_name",
        "log_name",
    }


def test_gcp_log_name_names_the_log_without_an_event_name() -> None:
    record = _emit_record(
        attributes={"gcp.log_name": "custom-log", "event.name": "gen_ai.choice"}
    )

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["logName"] == "projects/recorder-project/logs/custom-log"
    assert entry["labels"] == {"event.name": "gen_ai.choice"}


def test_another_attribute_that_names_the_log_stays_a_label() -> None:
    record = _emit_record(
        attributes={
            "log.name": "custom-log",
            "gcp.log_name": "other-log",
            "service.name": "custom-service",
        }
    )

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["logName"] == "projects/recorder-project/logs/custom-log"
    assert entry["labels"] == {
        "log.name": "custom-log",
        "service.name": "custom-service",
    }


def test_server_address_moves_to_the_http_request() -> None:
    record = _emit_record(
        event_name="e",
        attributes={
            "server.address": "generativelanguage.googleapis.com",
            "server.port": 443,
        },
    )

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["httpRequest"] == {
        "serverIp": "generativelanguage.googleapis.com"
    }
    assert entry["labels"] == {"server.port": "443"}


def test_a_record_without_server_address_has_no_http_request() -> None:
    record = _emit_record(event_name="e", attributes={"server.port": 443})

    assert "httpRequest" not in format_log_entry(record, _PROJECT, _TIME)


@pytest.mark.parametrize(
    "attribute",
    [
        "client.address",
        "http.request.method",
        "url.full",
        "http.response.status_code",
        "user_agent.original",
        "network.protocol.version",
        "http.request.body.size",
        "http.response.body.size",
    ],
)
def test_an_unemulated_http_request_attribute_is_rejected(
    attribute: str,
) -> None:
    record = _emit_record(event_name="e", attributes={attribute: "x"})

    with pytest.raises(ValueError, match=re.escape(attribute)):
        format_log_entry(record, _PROJECT, _TIME)


def test_http_attributes_that_stay_labels_are_accepted() -> None:
    attributes = {
        "server.port": 443,
        "client.port": 5555,
        "http.route": "/v1/x",
        "url.path": "/v1/x",
        "url.scheme": "https",
        "url.query": "y=1",
        "network.protocol.name": "http",
        "network.peer.address": "10.0.0.2",
        "http.request.header.referer": "https://ref.example",
    }
    record = _emit_record(event_name="e", attributes=attributes)

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["labels"] == {
        "server.port": "443",
        "client.port": "5555",
        "http.route": "/v1/x",
        "url.path": "/v1/x",
        "url.scheme": "https",
        "url.query": "y=1",
        "network.protocol.name": "http",
        "network.peer.address": "10.0.0.2",
        "http.request.header.referer": "https://ref.example",
    }


def test_a_record_without_a_log_name_is_rejected() -> None:
    record = _emit_record(attributes={"other": "x"})

    with pytest.raises(ValueError, match="names the log"):
        format_log_entry(record, _PROJECT, _TIME)


def test_an_unemulated_attribute_is_rejected() -> None:
    record = _emit_record(event_name="e", attributes={"code.file.path": "a.py"})

    with pytest.raises(ValueError, match=r"code\.file\.path"):
        format_log_entry(record, _PROJECT, _TIME)


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        ("text", "text"),
        (12, "12"),
        (0.5, "0.5"),
        (True, "true"),
        (False, "false"),
        ((1, "a"), '[1,"a"]'),
        (
            [{"name": "t", "description": "d °C", "parameters": None}],
            '[{"description":"d °C","name":"t","parameters":""}]',
        ),
        ([0.5, 2.0], "[0.5,2.0]"),
        ([True, False], "[true,false]"),
        ([], "[]"),
        (9007199254740993, "9007199254740993"),
        ([9007199254740993], "[9007199254740993]"),
        ({"n": 9007199254740993}, '{"n":9007199254740993}'),
    ],
)
def test_label_values_follow_the_real_entries(
    value: Any, expected: str
) -> None:
    assert format_label_value(value) == expected


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        (b"plain", "plain"),
        ("café ✓".encode(), "café ✓"),
        (b"\x00\x00\x00\x18ftypheic", "\x00\x00\x00\x18ftypheic"),
        (b"", ""),
        (b"caf\xe9", "Y2Fm6Q=="),
        (b"\xff\xfe", "//4="),
        (bytes(range(256)), _ALL_BYTES_BASE64),
    ],
)
def test_utf8_bytes_label_as_text_and_other_bytes_as_base64(
    value: bytes, expected: str
) -> None:
    assert format_label_value(value) == expected


def test_bytes_inside_a_structured_label_follow_the_same_rule() -> None:
    assert format_label_value(
        {
            "ascii": b"plain",
            "bad": b"caf\xe9",
            "empty": b"",
            "nul": b"a\x00b",
            "utf8": "café ✓".encode(),
            "nested": [{"b": b"\xff\xfe", "n": None}],
        }
    ) == (
        '{"ascii":"plain","bad":"Y2Fm6Q==","empty":"",'
        '"nested":[{"b":"//4=","n":""}],"nul":"a\\u0000b","utf8":"café ✓"}'
    )
    assert format_label_value([b"\x80\x81", b"ab"]) == '["gIE=","ab"]'


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        (1.0, "1"),
        (-2.0, "-2"),
        (100.0, "100"),
        (0.0, "0"),
        (0.25, "0.25"),
        (0.1, "0.1"),
        (1e15, "1e+15"),
        (1e16, "1e+16"),
        (1e21, "1e+21"),
        (1.5e-07, "1.5e-07"),
        (123456789.125, "1.23457e+08"),
    ],
)
def test_a_float_label_uses_the_c_g_form(value: float, expected: str) -> None:
    assert format_label_value(value) == expected


def test_floats_inside_a_structured_label_keep_the_json_form() -> None:
    assert (
        format_label_value(
            {
                "e16": 1e16,
                "e21": 1e21,
                "one": 1.0,
                "small": 1.5e-07,
                "tenth": 0.1,
            }
        )
        == '{"e16":1e+16,"e21":1e+21,"one":1.0,"small":1.5e-07,"tenth":0.1}'
    )


@pytest.mark.parametrize(
    ("body", "payload"),
    [
        (
            {"a": b"\x01", "b": [None, 1]},
            {"jsonPayload": {"a": "AQ", "b": [None, 1]}},
        ),
        ({}, {"jsonPayload": {}}),
        ("plain", {"textPayload": "plain"}),
        (["one", "two"], {"textPayload": "one\ntwo"}),
    ],
)
def test_the_body_becomes_the_payload(
    body: Any, payload: dict[str, Any]
) -> None:
    record = _emit_record(event_name="e", body=body)

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert {k: v for k, v in entry.items() if k.endswith("Payload")} == payload


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        (b"plain", "cGxhaW4"),
        (b"\xff\xfe", "__4"),
        (b"", ""),
        (b"caf\xe9", "Y2Fm6Q"),
        ("café ✓".encode(), "Y2Fmw6kg4pyT"),
        (bytes(range(256)), _ALL_BYTES_URLSAFE_BASE64),
    ],
)
def test_payload_bytes_are_urlsafe_base64_without_padding(
    value: bytes, expected: str
) -> None:
    record = _emit_record(event_name="e", body={"blob": value})

    entry = format_log_entry(record, _PROJECT, _TIME)

    assert entry["jsonPayload"] == {"blob": expected}


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        (1.0, "1"),
        (-2.0, "-2"),
        (2.0, "2"),
        (1200.0, "1200"),
        (7, "7"),
        (1.5, "1.5"),
        (0.1, "0.1"),
        (1.5e-07, "1.5e-07"),
        (1e16, "1e+16"),
        (1e21, "1e+21"),
        (9007199254740993, "9007199254740992"),
        (True, "true"),
    ],
)
def test_payload_numbers_are_doubles_in_their_shortest_form(
    value: Any, expected: str
) -> None:
    record = _emit_record(event_name="e", body={"n": [value]})

    payload = format_log_entry(record, _PROJECT, _TIME)["jsonPayload"]

    assert json.dumps(payload) == f'{{"n": [{expected}]}}'


def test_payload_empty_values_and_null_are_kept() -> None:
    body: dict[str, Any] = {
        "none": None,
        "empty_str": "",
        "empty_list": [],
        "empty_map": {},
    }
    record = _emit_record(event_name="e", body=body)

    assert format_log_entry(record, _PROJECT, _TIME)["jsonPayload"] == body


def test_a_body_without_a_payload_mapping_is_rejected() -> None:
    record = _emit_record(event_name="e", body=3)

    with pytest.raises(ValueError, match="payload"):
        format_log_entry(record, _PROJECT, _TIME)


@pytest.mark.parametrize(
    ("severity", "expected"),
    [
        (SeverityNumber.UNSPECIFIED, None),
        (SeverityNumber.DEBUG, "DEBUG"),
        (SeverityNumber.INFO, "INFO"),
        (SeverityNumber.INFO3, "NOTICE"),
        (SeverityNumber.WARN, "WARNING"),
        (SeverityNumber.ERROR, "ERROR"),
        (SeverityNumber.FATAL, "CRITICAL"),
        (SeverityNumber.FATAL3, "ALERT"),
        (SeverityNumber.FATAL4, "EMERGENCY"),
    ],
)
def test_the_severity_follows_the_document(
    severity: SeverityNumber, expected: str | None
) -> None:
    record = _emit_record(event_name="e", severity_number=severity)

    assert format_log_entry(record, _PROJECT, _TIME).get("severity") == expected


def test_a_resource_with_a_service_instance_is_a_generic_task() -> None:
    resource = Resource(
        {
            "service.name": "job",
            "service.instance.id": "i-1",
            "cloud.region": "eu",
        }
    )

    assert build_monitored_resource(resource, _PROJECT) == {
        "type": "generic_task",
        "labels": {
            "project_id": _PROJECT,
            "location": "eu",
            "job": "job",
            "task_id": "i-1",
        },
    }


def test_a_resource_with_a_function_instance_is_a_generic_task() -> None:
    resource = Resource(
        {"faas.name": "f", "faas.instance": "i-2", "gcp.project_id": "p"}
    )

    labels = build_monitored_resource(resource, _PROJECT)["labels"]

    assert (labels["project_id"], labels["job"], labels["task_id"]) == (
        "p",
        "f",
        "i-2",
    )


def test_any_other_resource_is_a_generic_node() -> None:
    resource = Resource({"service.name": "job", "host.id": "h"})

    assert build_monitored_resource(resource, _PROJECT) == {
        "type": "generic_node",
        "labels": {"project_id": _PROJECT, "node_id": "h"},
    }


def test_a_generic_node_with_every_value_keeps_every_label() -> None:
    resource = Resource(
        {
            "host.id": "host-1",
            "service.name": "custom-service",
            "cloud.region": "us-central1",
            "gcp.project_id": "resource-project",
            "service.namespace": "custom-namespace",
        }
    )

    assert build_monitored_resource(resource, _PROJECT)["labels"] == {
        "project_id": "resource-project",
        "location": "us-central1",
        "namespace": "custom-namespace",
        "node_id": "host-1",
    }


def test_no_resource_is_a_generic_node_with_only_the_project() -> None:
    assert build_monitored_resource(None, _PROJECT) == {
        "type": "generic_node",
        "labels": {"project_id": _PROJECT},
    }


def test_a_hinted_resource_keeps_a_label_without_a_value() -> None:
    resource = Resource({**_AGENT_RUNTIME_RESOURCE, "location": ""})

    assert build_monitored_resource(resource, _PROJECT)["labels"] == {
        "location": "",
        "reasoning_engine_id": "123",
        "resource_container": "projects/recorder-project",
    }


def test_an_unknown_resource_type_hint_is_rejected() -> None:
    with pytest.raises(ValueError, match=r"gcp\.resource_type"):
        build_monitored_resource(
            Resource({"gcp.resource_type": "unknown"}), _PROJECT
        )


def test_otel_resource_integers_become_doubles() -> None:
    record = _emit_record(
        {"service.name": "a", "replicas": 3, "flags": [1, 2]},
        event_name="e",
    )

    otel = format_log_entry(record, _PROJECT, _TIME)["otel"]

    assert otel["resource"]["attributes"] == {
        "service.name": "a",
        "replicas": 3.0,
        "flags": [1.0, 2.0],
    }


@pytest.mark.parametrize(
    ("unix_nano", "expected"),
    [
        (_TIME - 123_456_789, "2026-01-01T00:00:00Z"),
        (_TIME - 123_456_789 + 3_000_000, "2026-01-01T00:00:00.003Z"),
        (_TIME - 123_456_789 + 3_000, "2026-01-01T00:00:00.000003Z"),
        (_TIME, "2026-01-01T00:00:00.123456789Z"),
    ],
)
def test_timestamps_use_the_protobuf_json_precision(
    unix_nano: int, expected: str
) -> None:
    assert format_rfc3339_nanos(unix_nano) == expected


def test_the_log_time_falls_back_to_the_observed_time() -> None:
    record = _emit_record(event_name="e", timestamp=None, observed_timestamp=9)

    assert extract_log_time(record) == 9


def test_a_record_without_any_time_is_rejected() -> None:
    record = types.SimpleNamespace(
        log_record=types.SimpleNamespace(timestamp=None, observed_timestamp=0)
    )

    with pytest.raises(ValueError, match="timestamp"):
        extract_log_time(record)


def test_an_emulated_entry_decodes_as_a_log_row() -> None:
    record = _emit_record(
        attributes={"gcp.log_name": "stdout", "event.name": "gen_ai.choice"},
        body={"message": "hi"},
    )
    entry = json.loads(json.dumps(format_log_entry(record, _PROJECT, _TIME)))

    row = LogRow.from_log_entry(entry)

    assert row.trace_id == "00000000000000000000000000000001"
    assert row.event_name == "gen_ai.choice"
    assert row.time_unix_nano == _TIME
    assert row.body == {"message": "hi"}
    assert row.scope == InstrumentationScope(
        name="opentelemetry.instrumentation.google_genai", version="0.7b2"
    )
