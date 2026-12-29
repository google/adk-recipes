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

"""Tests for the typed reads of span attribute values."""

from __future__ import annotations

from typing import Any

import pytest
from adk_otel_aqua import SpanRow, TrajectoryNotConvertible
from adk_otel_aqua.span_attributes import (
    extract_error_type,
    extract_int_attribute,
    extract_json_attribute,
    extract_required_str_attribute,
    extract_str_attribute,
)


def _build_span(
    attributes: dict[str, Any],
    events: list[dict[str, Any]] | None = None,
    status_code: int = 0,
) -> SpanRow:
    """Builds a span with the given attributes.

    Args:
        attributes: The span attributes.
        events: The span events.
        status_code: The OpenTelemetry status code; 2 is ERROR.

    Returns:
        The span, with id `s1`.
    """
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "s1",
            "name": "generate_content gemini-2.5-flash",
            "start_time_unix_nano": 10,
            "end_time_unix_nano": 20,
            "attributes": attributes,
            "events": events or [],
            "status": {"code": status_code},
        }
    )


def _build_exception_event(exception_type: Any) -> dict[str, Any]:
    """Builds an `exception` span event.

    Args:
        exception_type: The value of `exception.type`.

    Returns:
        The event.
    """
    return {
        "name": "exception",
        "time_unix_nano": 15,
        "attributes": {"exception.type": exception_type},
    }


@pytest.mark.parametrize(
    "get_attribute",
    [extract_str_attribute, extract_int_attribute, extract_json_attribute],
)
def test_an_absent_attribute_reads_as_none(get_attribute) -> None:
    assert get_attribute(_build_span({}), "gen_ai.request.model") is None


def test_a_string_attribute_reads_as_its_value() -> None:
    span = _build_span({"gen_ai.request.model": "gemini-2.5-flash"})

    assert (
        extract_str_attribute(span, "gen_ai.request.model")
        == "gemini-2.5-flash"
    )


def test_a_string_attribute_that_holds_another_type_fails_the_conversion() -> (
    None
):
    span = _build_span({"gen_ai.request.model": 5})

    with pytest.raises(
        TrajectoryNotConvertible, match=r"span 's1'.*'gen_ai\.request\.model'"
    ):
        extract_str_attribute(span, "gen_ai.request.model")


def test_a_required_string_attribute_reads_as_its_value() -> None:
    span = _build_span({"gen_ai.agent.name": "weather_agent"})

    assert extract_required_str_attribute(span, "gen_ai.agent.name") == (
        "weather_agent"
    )


def test_an_absent_required_string_attribute_fails_the_conversion() -> None:
    with pytest.raises(
        TrajectoryNotConvertible, match=r"span 's1'.*'gen_ai\.agent\.name'"
    ):
        extract_required_str_attribute(_build_span({}), "gen_ai.agent.name")


@pytest.mark.parametrize("value", ["52", 52], ids=["decimal-string", "int"])
def test_an_integer_attribute_reads_from_either_encoding(value: Any) -> None:
    span = _build_span({"gen_ai.usage.input_tokens": value})

    assert extract_int_attribute(span, "gen_ai.usage.input_tokens") == 52


def test_a_malformed_integer_attribute_fails_the_conversion() -> None:
    span = _build_span({"gen_ai.usage.input_tokens": "52.5"})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"span 's1': attribute 'gen_ai\.usage\.input_tokens' must be an"
        r" integer or a decimal string, got '52\.5'",
    ):
        extract_int_attribute(span, "gen_ai.usage.input_tokens")


@pytest.mark.parametrize(
    "value",
    [
        '[{"type": "text", "content": "Hi"}]',
        [{"type": "text", "content": "Hi"}],
    ],
    ids=["json-text", "decoded"],
)
def test_a_json_attribute_reads_from_either_encoding(value: Any) -> None:
    span = _build_span({"gen_ai.system_instructions": value})

    assert extract_json_attribute(span, "gen_ai.system_instructions") == [
        {"type": "text", "content": "Hi"}
    ]


def test_a_decoded_json_object_attribute_reads_as_is() -> None:
    span = _build_span({"gen_ai.tool.call.arguments": {"city": "Paris"}})

    assert extract_json_attribute(span, "gen_ai.tool.call.arguments") == {
        "city": "Paris"
    }


@pytest.mark.parametrize(
    "value",
    ['[{"type": "text", "content": "Hel', 5],
    ids=["cut-json-text", "number"],
)
def test_a_malformed_json_attribute_fails_the_conversion(value: Any) -> None:
    span = _build_span({"gen_ai.input.messages": value})

    with pytest.raises(
        TrajectoryNotConvertible, match=r"span 's1'.*'gen_ai\.input\.messages'"
    ):
        extract_json_attribute(span, "gen_ai.input.messages")


def test_the_error_type_is_the_error_type_attribute() -> None:
    span = _build_span(
        {"error.type": "TOOL_ERROR"},
        events=[_build_exception_event("RuntimeError")],
        status_code=2,
    )

    assert extract_error_type(span) == "TOOL_ERROR"


def test_the_error_type_falls_back_to_the_first_exception_event() -> None:
    span = _build_span(
        {},
        events=[
            _build_exception_event("RuntimeError"),
            _build_exception_event("ValueError"),
        ],
        status_code=2,
    )

    assert extract_error_type(span) == "RuntimeError"


def test_a_span_without_an_error_has_no_error_type() -> None:
    assert extract_error_type(_build_span({})) is None


def test_an_error_status_without_an_error_type_fails_the_conversion() -> None:
    span = _build_span({}, status_code=2)

    with pytest.raises(
        TrajectoryNotConvertible, match=r"span 's1'.*status ERROR"
    ):
        extract_error_type(span)


def test_an_exception_event_without_a_string_type_fails_the_conversion() -> (
    None
):
    span = _build_span({}, events=[_build_exception_event(None)])

    with pytest.raises(
        TrajectoryNotConvertible, match=r"span 's1'.*'exception\.type'"
    ):
        extract_error_type(span)


@pytest.mark.parametrize(
    "exception_type", ["RuntimeError", None], ids=["with-type", "type-dropped"]
)
def test_an_exception_event_that_dropped_attributes_fails_the_conversion(
    exception_type: Any,
) -> None:
    event = _build_exception_event(exception_type) | {
        "dropped_attributes_count": 1
    }
    span = _build_span({}, events=[event], status_code=2)

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"span 's1'.*'exception' event dropped attributes",
    ):
        extract_error_type(span)


def test_the_error_type_attribute_wins_over_an_event_that_dropped_attributes() -> (
    None
):
    event = _build_exception_event(None) | {"dropped_attributes_count": 1}
    span = _build_span({"error.type": "TOOL_ERROR"}, events=[event])

    assert extract_error_type(span) == "TOOL_ERROR"
