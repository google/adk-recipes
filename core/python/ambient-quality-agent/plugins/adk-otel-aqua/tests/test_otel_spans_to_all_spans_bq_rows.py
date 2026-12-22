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

"""Tests for formatting SDK spans as `_AllSpans` rows, and for fixed times."""

from __future__ import annotations

import json
import uuid
from pathlib import Path
from typing import Any

import pytest
from adk_otel_aqua import SpanRow, StatusCode
from adk_otel_recorder.determinism import (
    BASE_TIME_UNIX_NANO,
    TIMESTAMP_STEP_NANO,
    SequentialIdGenerator,
    build_timestamp_rewrite,
    install_seeded_uuid4,
    rewrite_recorded_times,
)
from adk_otel_recorder.otel_spans_to_all_spans_bq_rows import (
    build_stable_stacktrace,
    format_attribute_value,
    format_span_row,
    format_timestamp,
)
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
    InMemorySpanExporter,
)
from opentelemetry.trace import Link, SpanKind, Status
from opentelemetry.trace import StatusCode as SdkStatusCode

_ALL_SPANS_VIEW_COLUMNS = {
    "trace_id",
    "span_id",
    "trace_state",
    "parent_span_id",
    "name",
    "kind",
    "start_time",
    "start_time_unix_nano",
    "end_time",
    "end_time_unix_nano",
    "receive_time",
    "receive_time_unix_nano",
    "duration_nano",
    "attributes",
    "dropped_attributes_count",
    "events",
    "dropped_events_count",
    "links",
    "dropped_links_count",
    "status",
    "resource",
    "resource_schema_url",
    "instrumentation_scope",
    "scope_schema_url",
    "apphub",
}


@pytest.fixture
def spans() -> dict[str, ReadableSpan]:
    exporter = InMemorySpanExporter()
    provider = TracerProvider(
        id_generator=SequentialIdGenerator(),
        resource=Resource.create({"service.name": "weather", "replicas": 3}),
    )
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    tracer = provider.get_tracer("test.scope", "1.2.3")
    with tracer.start_as_current_span(
        "root", kind=SpanKind.SERVER, start_time=1_000, end_on_exit=False
    ) as root:
        with tracer.start_as_current_span(
            "child",
            kind=SpanKind.CLIENT,
            start_time=2_000,
            links=[Link(root.get_span_context(), {"link.count": 2})],
            end_on_exit=False,
        ) as child:
            child.set_attributes(
                {
                    "tokens": 12,
                    "ratio": 0.5,
                    "cached": True,
                    "model": "gemini",
                    "counts": [1, 2],
                    "reasons": ["stop"],
                    "flags": [True, False],
                }
            )
            child.add_event("chunk", {"index": 7, "text": "hi"}, 2_500)
            child.set_status(Status(SdkStatusCode.ERROR, "quota exceeded"))
            child.end(end_time=3_000)
        root.set_status(Status(SdkStatusCode.OK))
        root.end(end_time=4_000)
    return {span.name: span for span in exporter.get_finished_spans()}


def test_a_root_row_has_no_parent_and_otlp_numbering(
    spans: dict[str, ReadableSpan],
) -> None:
    row = format_span_row(spans["root"])

    assert row["trace_id"] == "00000000000000000000000000000001"
    assert row["span_id"] == "0000000000000001"
    assert row["parent_span_id"] is None
    assert row["kind"] == 2
    assert row["status"] == {"code": 1, "message": None}


def test_a_row_has_every_view_column(spans: dict[str, ReadableSpan]) -> None:
    assert set(format_span_row(spans["child"])) == _ALL_SPANS_VIEW_COLUMNS


def test_an_empty_trace_state_and_resource_schema_url_are_null(
    spans: dict[str, ReadableSpan],
) -> None:
    row = format_span_row(spans["child"])

    assert row["trace_state"] is None
    assert row["resource_schema_url"] is None


def test_an_unset_status_has_a_null_code_and_message() -> None:
    exporter = InMemorySpanExporter()
    provider = TracerProvider(id_generator=SequentialIdGenerator())
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    with provider.get_tracer("test").start_as_current_span("unset"):
        pass
    (finished,) = exporter.get_finished_spans()

    assert format_span_row(finished)["status"] == {
        "code": None,
        "message": None,
    }


def test_a_span_without_attributes_has_null_attributes(
    spans: dict[str, ReadableSpan],
) -> None:
    assert format_span_row(spans["root"])["attributes"] is None


def test_a_scope_without_attributes_has_null_scope_attributes(
    spans: dict[str, ReadableSpan],
) -> None:
    scope = format_span_row(spans["child"])["instrumentation_scope"]

    assert scope["attributes"] is None


def test_a_scope_with_attributes_keeps_them() -> None:
    exporter = InMemorySpanExporter()
    provider = TracerProvider(id_generator=SequentialIdGenerator())
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    tracer = provider.get_tracer("test", attributes={"gcp.client.name": "x"})
    with tracer.start_as_current_span("span"):
        pass
    (finished,) = exporter.get_finished_spans()

    scope = format_span_row(finished)["instrumentation_scope"]

    assert scope["attributes"] == {"gcp.client.name": "x"}


def test_an_empty_scope_name_version_and_schema_url_are_null() -> None:
    exporter = InMemorySpanExporter()
    provider = TracerProvider(id_generator=SequentialIdGenerator())
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    with provider.get_tracer("").start_as_current_span("span"):
        pass
    (finished,) = exporter.get_finished_spans()

    row = format_span_row(finished)

    assert row["instrumentation_scope"]["name"] is None
    assert row["instrumentation_scope"]["version"] is None
    assert row["scope_schema_url"] is None


def test_apphub_is_a_record_of_null_leaves(
    spans: dict[str, ReadableSpan],
) -> None:
    assert format_span_row(spans["child"])["apphub"] == {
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
    }


def test_the_dropped_counts_are_zero_and_not_null(
    spans: dict[str, ReadableSpan],
) -> None:
    row = format_span_row(spans["child"])

    assert (
        row["dropped_attributes_count"],
        row["dropped_events_count"],
        row["dropped_links_count"],
        row["resource"]["dropped_attributes_count"],
        row["instrumentation_scope"]["dropped_attributes_count"],
    ) == (0, 0, 0, 0, 0)


def test_a_child_row_keeps_parent_kind_and_error_status(
    spans: dict[str, ReadableSpan],
) -> None:
    row = format_span_row(spans["child"])

    assert row["parent_span_id"] == "0000000000000001"
    assert row["kind"] == 3
    assert row["status"] == {"code": 2, "message": "quota exceeded"}


def test_int_attributes_become_strings_and_others_are_kept(
    spans: dict[str, ReadableSpan],
) -> None:
    attributes = format_span_row(spans["child"])["attributes"]

    assert attributes == {
        "tokens": "12",
        "ratio": 0.5,
        "cached": True,
        "model": "gemini",
        "counts": ["1", "2"],
        "reasons": ["stop"],
        "flags": [True, False],
    }


@pytest.mark.parametrize(
    ("value", "expected"),
    [(0, "0"), (False, False), (1.0, 1.0), ((3, True), ["3", True])],
)
def test_attribute_values_follow_the_otlp_json_mapping(
    value: Any, expected: Any
) -> None:
    assert format_attribute_value(value) == expected


def test_events_links_scope_and_resource_are_formatted(
    spans: dict[str, ReadableSpan],
) -> None:
    row = format_span_row(spans["child"])

    assert row["events"] == [
        {
            "time": "1970-01-01T00:00:00.000002Z",
            "time_unix_nano": 2_500,
            "name": "chunk",
            "attributes": {"index": "7", "text": "hi"},
            "dropped_attributes_count": 0,
        }
    ]
    assert row["links"] == [
        {
            "trace_id": "00000000000000000000000000000001",
            "span_id": "0000000000000001",
            "trace_state": "",
            "attributes": {"link.count": "2"},
            "dropped_attributes_count": 0,
        }
    ]
    assert row["instrumentation_scope"]["name"] == "test.scope"
    assert row["instrumentation_scope"]["version"] == "1.2.3"
    resource_attributes = row["resource"]["attributes"]
    assert resource_attributes["service.name"] == "weather"
    assert resource_attributes["replicas"] == "3"


def test_both_time_columns_agree(spans: dict[str, ReadableSpan]) -> None:
    row = format_span_row(spans["child"])

    assert row["start_time_unix_nano"] == 2_000
    assert row["end_time_unix_nano"] == 3_000
    assert row["duration_nano"] == 1_000
    assert row["start_time"] == "1970-01-01T00:00:00.000002Z"
    assert row["end_time"] == "1970-01-01T00:00:00.000003Z"
    assert row["receive_time_unix_nano"] == 3_000


def test_fixed_times_replace_every_timestamp_in_both_columns(
    spans: dict[str, ReadableSpan],
) -> None:
    rows = [format_span_row(spans["child"]), format_span_row(spans["root"])]

    log_times = rewrite_recorded_times(rows, [2_500])

    root, child = rows[1], rows[0]
    step = TIMESTAMP_STEP_NANO
    # Visit order: root start, root end, child start, child event, child end,
    # then the log; ranks follow real time, ties follow visit order.
    assert root["start_time_unix_nano"] == BASE_TIME_UNIX_NANO
    assert root["end_time_unix_nano"] == BASE_TIME_UNIX_NANO + 5 * step
    assert child["start_time_unix_nano"] == BASE_TIME_UNIX_NANO + step
    assert (
        child["events"][0]["time_unix_nano"] == BASE_TIME_UNIX_NANO + 2 * step
    )
    assert log_times == [BASE_TIME_UNIX_NANO + 3 * step]
    assert child["end_time_unix_nano"] == BASE_TIME_UNIX_NANO + 4 * step
    assert child["end_time"] == "2026-01-01T00:00:00.004000Z"
    assert child["receive_time_unix_nano"] == child["end_time_unix_nano"]
    assert child["receive_time"] == child["end_time"]
    assert child["events"][0]["time"] == "2026-01-01T00:00:00.002000Z"
    assert child["duration_nano"] == 3 * step


def test_every_row_decodes_as_a_span_row(
    spans: dict[str, ReadableSpan],
) -> None:
    for span in spans.values():
        row = format_span_row(span)
        decoded = SpanRow.from_dict(json.loads(json.dumps(row)))

        assert decoded.span_id == row["span_id"]
        assert decoded.start_time_unix_nano == row["start_time_unix_nano"]
    child = SpanRow.from_dict(format_span_row(spans["child"]))
    assert child.status.code is StatusCode.ERROR
    assert child.scope.name == "test.scope"
    assert child.events[0].attributes == {"index": "7", "text": "hi"}


def test_format_timestamp_writes_utc_microseconds() -> None:
    assert format_timestamp(BASE_TIME_UNIX_NANO + 1_234_567) == (
        "2026-01-01T00:00:00.001234Z"
    )


def test_timestamp_rewrite_ranks_each_occurrence() -> None:
    fixed = build_timestamp_rewrite([30, 10, 20, 10, 30])

    step = TIMESTAMP_STEP_NANO
    assert fixed == [
        BASE_TIME_UNIX_NANO + 3 * step,
        BASE_TIME_UNIX_NANO,
        BASE_TIME_UNIX_NANO + 2 * step,
        BASE_TIME_UNIX_NANO + step,
        BASE_TIME_UNIX_NANO + 4 * step,
    ]


def test_a_tie_does_not_shift_later_ranks() -> None:
    with_tie = build_timestamp_rewrite([10, 20, 20, 40])
    without_tie = build_timestamp_rewrite([10, 20, 21, 40])

    assert with_tie == without_tie


def test_timestamp_rewrite_of_nothing_is_empty() -> None:
    assert build_timestamp_rewrite([]) == []


def test_an_exception_event_gets_a_stable_stacktrace() -> None:
    exporter = InMemorySpanExporter()
    provider = TracerProvider(id_generator=SequentialIdGenerator())
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    with provider.get_tracer("test").start_as_current_span("tool") as span:
        try:
            json.loads("{")
        except ValueError as error:
            span.record_exception(error, timestamp=2_000)
    (finished,) = exporter.get_finished_spans()

    (event,) = format_span_row(finished)["events"]

    stacktrace = event["attributes"]["exception.stacktrace"]
    assert stacktrace.startswith("Traceback (most recent call last):\n  ...\n")
    assert stacktrace.endswith(
        "json.decoder.JSONDecodeError: Expecting property name enclosed in double quotes: line 1 column 2 (char 1)\n"
    )
    assert 'File "' not in stacktrace
    assert (
        event["attributes"]["exception.type"] == "json.decoder.JSONDecodeError"
    )


def test_scenario_frames_are_kept_with_relative_paths(tmp_path: Path) -> None:
    scenarios = tmp_path / "scenarios"
    stacktrace = (
        "Traceback (most recent call last):\n"
        '  File "/venv/lib/python3.12/site-packages/google/adk/x.py", line 9, in run\n'
        "    await tool()\n"
        "    ^^^^^^^^^^^^\n"
        '  File "/usr/lib/python3.12/asyncio/y.py", line 3, in call\n'
        "    return f()\n"
        f'  File "{scenarios}/smoke/script.py", line 30, in get_weather\n'
        '    raise ValueError("no city")\n'
        "ValueError: no city\n"
        "\n"
        "The above exception was the direct cause of the following exception:\n"
        "\n"
        "Traceback (most recent call last):\n"
        '  File "/venv/lib/python3.12/site-packages/google/adk/z.py", line 4, in w\n'
        "    raise RuntimeError('tool failed') from error\n"
        "RuntimeError: tool failed\n"
    )

    assert build_stable_stacktrace(stacktrace, scenarios) == (
        "Traceback (most recent call last):\n"
        "  ...\n"
        '  File "scenarios/smoke/script.py", line 30, in get_weather\n'
        '    raise ValueError("no city")\n'
        "ValueError: no city\n"
        "\n"
        "The above exception was the direct cause of the following exception:\n"
        "\n"
        "Traceback (most recent call last):\n"
        "  ...\n"
        "RuntimeError: tool failed\n"
    )


def test_seeded_uuid4_repeats_and_is_version_4(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(uuid, "uuid4", uuid.uuid4)

    install_seeded_uuid4(7)
    first = [uuid.uuid4() for _ in range(3)]
    install_seeded_uuid4(7)
    second = [uuid.uuid4() for _ in range(3)]

    assert first == second
    assert len(set(first)) == 3
    assert all(value.version == 4 for value in first)


def test_sequential_ids_count_from_one() -> None:
    generator = SequentialIdGenerator()

    assert [generator.generate_span_id() for _ in range(2)] == [1, 2]
    assert generator.generate_trace_id() == 1
