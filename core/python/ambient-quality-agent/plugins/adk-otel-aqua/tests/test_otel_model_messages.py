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

"""Tests for reading the content of a model call from its span."""

from __future__ import annotations

import json
import re
from typing import Any

import pytest
from adk_otel_aqua import (
    InstrumentationScope,
    LogRow,
    SpanRow,
    TrajectoryNotConvertible,
)
from adk_otel_aqua.agent_calls import (
    BlobPart,
    Message,
    ReasoningPart,
    Role,
    ServerToolCallPart,
    ServerToolResponsePart,
    TextPart,
    ToolCallPart,
    ToolDefinition,
    ToolResponsePart,
    UriPart,
)
from adk_otel_aqua.model_messages import (
    extract_input_messages,
    extract_output_message,
    extract_system_instructions,
    extract_tool_definitions,
    has_messages,
    parse_genai_contents,
    parse_otel_messages,
)

_USER_MESSAGE = {
    "role": "user",
    "parts": [{"content": "What is the weather in Paris?", "type": "text"}],
    "name": None,
}
_TOOL_DEFINITION = {
    "name": "get_weather",
    "description": "Returns the current weather for a city.",
    "parameters": {"properties": {"city": {"type": "string"}}},
    "type": "function",
}


def _build_span(attributes: dict[str, Any]) -> SpanRow:
    """Builds a `generate_content` span with the given attributes.

    Args:
        attributes: The span attributes.

    Returns:
        The span, with id `0000000000000003`.
    """
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "0000000000000003",
            "name": "generate_content gemini-2.5-flash",
            "start_time_unix_nano": 10,
            "end_time_unix_nano": 20,
            "attributes": {"gen_ai.operation.name": "generate_content"}
            | attributes,
        }
    )


def _build_genai_part(**fields: Any) -> dict[str, Any]:
    """Builds a Gemini SDK `Part` as the instrumentation logs it.

    Args:
        **fields: The fields to set.

    Returns:
        The part with every other field set to None, as in the log rows.
    """
    unset = dict.fromkeys(
        [
            "code_execution_result",
            "executable_code",
            "file_data",
            "function_call",
            "function_response",
            "inline_data",
            "part_metadata",
            "text",
            "thought",
            "thought_signature",
            "video_metadata",
        ]
    )
    return unset | fields


def _build_log_row(event_name: str, time_unix_nano: int, body: Any) -> LogRow:
    """Builds a log row of the span `0000000000000003`.

    Args:
        event_name: The event name.
        time_unix_nano: When the row was emitted.
        body: The row body.

    Returns:
        The log row.
    """
    return LogRow(
        trace_id="t1",
        span_id="0000000000000003",
        event_name=event_name,
        time_unix_nano=time_unix_nano,
        attributes={"event.name": event_name},
        body=body,
        scope=InstrumentationScope(name="gcp.vertex.agent", version=""),
    )


def _build_user_row(time_unix_nano: int, text: str) -> LogRow:
    """Builds a `gen_ai.user.message` row that holds one user text.

    Args:
        time_unix_nano: When the row was emitted.
        text: The text of the message.

    Returns:
        The log row.
    """
    content = {"role": "user", "parts": [_build_genai_part(text=text)]}
    return _build_log_row(
        "gen_ai.user.message", time_unix_nano, {"content": content}
    )


def _build_choice_row(time_unix_nano: int, index: Any, text: str) -> LogRow:
    """Builds a `gen_ai.choice` row that holds one model text.

    Args:
        time_unix_nano: When the row was emitted.
        index: The candidate index in the body.
        text: The text of the message.

    Returns:
        The log row.
    """
    content = {"role": "model", "parts": [_build_genai_part(text=text)]}
    return _build_log_row(
        "gen_ai.choice",
        time_unix_nano,
        {"content": content, "finish_reason": "STOP", "index": index},
    )


def _build_call_llm_span(llm_request: Any) -> SpanRow:
    """Builds ADK's `call_llm` span with legacy request content.

    Args:
        llm_request: The decoded `gcp.vertex.agent.llm_request` value, or the
            raw attribute text when it is a string.

    Returns:
        The span, with id `0000000000000002`.
    """
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "0000000000000002",
            "name": "call_llm",
            "start_time_unix_nano": 9,
            "end_time_unix_nano": 21,
            "attributes": {
                "gcp.vertex.agent.llm_request": llm_request
                if isinstance(llm_request, str)
                else json.dumps(llm_request)
            },
        }
    )


def _extract_span_content(extract, span: SpanRow, read_payload) -> Any:
    """Calls a content extractor for a span without log rows or `call_llm`.

    Args:
        extract: One of the four `extract_*` functions of `model_messages`.
        span: The `generate_content` span.
        read_payload: Reads the object that a link attribute names.

    Returns:
        The value that `extract` returns.
    """
    if extract is extract_tool_definitions:
        return extract(span, None, read_payload)
    return extract(span, (), read_payload)


def _fail_on_read(uri: str) -> bytes | None:
    """Reads no object: a span without a link must not trigger a read.

    Args:
        uri: The URI of an object.

    Raises:
        AssertionError: Always.
    """
    raise AssertionError(f"unexpected read of {uri}")


def _build_jsonl(entries: list[Any]) -> bytes:
    """Encodes entries in the upload hook's JSON Lines format.

    Args:
        entries: The JSON objects to encode.

    Returns:
        UTF-8 JSON Lines bytes, with a 0-based `index` key added to each object.
    """
    return "".join(
        json.dumps(entry | {"index": index}, ensure_ascii=False) + "\n"
        for index, entry in enumerate(entries)
    ).encode("utf-8")


def test_otel_messages_parse_into_messages_of_both_roles() -> None:
    value = [
        _USER_MESSAGE,
        {
            "role": "assistant",
            "parts": [
                {
                    "arguments": {"city": "Paris"},
                    "name": "get_weather",
                    "id": "get_weather_0",
                    "type": "tool_call",
                }
            ],
            "name": None,
        },
        {
            "role": "user",
            "parts": [
                {
                    "response": {"weather": "sunny"},
                    "id": "get_weather_0",
                    "type": "tool_call_response",
                }
            ],
            "name": None,
        },
    ]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (
        Message(Role.USER, (TextPart("What is the weather in Paris?"),)),
        Message(
            Role.MODEL,
            (ToolCallPart("get_weather", {"city": "Paris"}, "get_weather_0"),),
        ),
        Message(
            Role.USER,
            (ToolResponsePart("get_weather_0", {"weather": "sunny"}),),
        ),
    )


def test_a_call_of_a_function_without_parameters_has_empty_arguments() -> None:
    value = [
        {
            "role": "assistant",
            "parts": [
                {"arguments": None, "name": "exit_loop", "type": "tool_call"}
            ],
        }
    ]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (
        Message(Role.MODEL, (ToolCallPart("exit_loop", {}, None),)),
    )


def test_a_call_without_an_arguments_key_has_empty_arguments() -> None:
    value = [
        {
            "role": "assistant",
            "parts": [{"name": "exit_loop", "type": "tool_call"}],
        }
    ]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (
        Message(Role.MODEL, (ToolCallPart("exit_loop", {}, None),)),
    )


@pytest.mark.parametrize(
    "arguments", ["", [], 0, False], ids=["string", "list", "zero", "false"]
)
def test_arguments_that_are_not_an_object_fail_the_conversion(
    arguments: Any,
) -> None:
    value = [
        {
            "role": "assistant",
            "parts": [
                {
                    "arguments": arguments,
                    "name": "exit_loop",
                    "type": "tool_call",
                }
            ],
        }
    ]

    with pytest.raises(TrajectoryNotConvertible, match="0000000000000003"):
        parse_otel_messages(value, _build_span({}))


def test_an_unsupported_part_type_fails_the_conversion() -> None:
    value = [{"role": "user", "parts": [{"type": "file", "file_id": "f1"}]}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match="span '0000000000000003': message part type 'file' is not"
        " supported",
    ):
        parse_otel_messages(value, _build_span({}))


def test_otel_reasoning_and_image_parts_parse_into_their_records() -> None:
    value = [
        {
            "role": "user",
            "parts": [
                {"type": "text", "content": "Here is my view."},
                {
                    "type": "blob",
                    "mime_type": "image/png",
                    "modality": "image",
                    "content": "iVBORw0K",
                },
                {
                    "type": "uri",
                    "mime_type": "image/jpeg",
                    "modality": "image",
                    "uri": "gs://bucket/view.jpg",
                },
            ],
        },
        {
            "role": "assistant",
            "parts": [
                {"type": "reasoning", "content": "It is a city view."},
                {"type": "text", "content": "Nice view."},
            ],
        },
    ]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (
        Message(
            Role.USER,
            (
                TextPart("Here is my view."),
                BlobPart("image/png", "iVBORw0K"),
                UriPart("image/jpeg", "gs://bucket/view.jpg"),
            ),
        ),
        Message(
            Role.MODEL,
            (ReasoningPart("It is a city view."), TextPart("Nice view.")),
        ),
    )


@pytest.mark.parametrize(
    ("part", "expected_part"),
    [
        (
            {"type": "blob", "mime_type": "application/pdf", "content": "JVBE"},
            BlobPart("application/pdf", "JVBE"),
        ),
        (
            {"type": "blob", "mime_type": "application/pdf", "data": "JVBE"},
            BlobPart("application/pdf", "JVBE"),
        ),
        (
            {"type": "uri", "mime_type": "audio/wav", "uri": "gs://b/a.wav"},
            UriPart("audio/wav", "gs://b/a.wav"),
        ),
        (
            {
                "type": "file_data",
                "mime_type": "audio/wav",
                "uri": "gs://b/a.wav",
            },
            UriPart("audio/wav", "gs://b/a.wav"),
        ),
    ],
    ids=["blob-pdf", "blob-data-pdf", "uri-audio", "file-data-audio"],
)
def test_a_media_part_of_any_media_type_parses_into_its_record(
    part: dict[str, Any], expected_part: BlobPart | UriPart
) -> None:
    value = [{"role": "user", "parts": [part]}]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (Message(Role.USER, (expected_part,)),)


@pytest.mark.parametrize(
    "part",
    [
        {"type": "reasoning", "content": 1},
        {"type": "blob", "mime_type": "image/png"},
        {
            "type": "blob",
            "mime_type": "image/png",
            "content": "iVBORw0K",
            "data": "iVBORw0K",
        },
        {"type": "blob", "mime_type": "image/png", "data": None},
        {"type": "blob", "content": "iVBORw0K"},
        {"type": "uri", "mime_type": "image/png", "uri": None},
        {"type": "file_data", "mime_type": "image/png"},
    ],
    ids=[
        "reasoning-not-a-string",
        "blob-without-content",
        "blob-with-content-and-data",
        "blob-with-null-data",
        "blob-without-mime-type",
        "uri-without-uri",
        "file-data-without-uri",
    ],
)
def test_a_malformed_otel_part_fails_the_conversion(
    part: dict[str, Any],
) -> None:
    value = [{"role": "user", "parts": [part]}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"message part of type '{part['type']}' is malformed",
    ):
        parse_otel_messages(value, _build_span({}))


def test_an_unsupported_role_fails_the_conversion() -> None:
    value = [{"role": "system", "parts": []}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match="span '0000000000000003': message role 'system' is not supported",
    ):
        parse_otel_messages(value, _build_span({}))


def test_a_value_that_is_not_a_list_of_messages_fails_the_conversion() -> None:
    with pytest.raises(TrajectoryNotConvertible, match="0000000000000003"):
        parse_otel_messages({"role": "user"}, _build_span({}))


_CONTENT_CASES = [
    pytest.param(
        extract_input_messages,
        "gen_ai.input.messages",
        [_USER_MESSAGE],
        (Message(Role.USER, (TextPart("What is the weather in Paris?"),)),),
        id="input",
    ),
    pytest.param(
        extract_output_message,
        "gen_ai.output.messages",
        [
            {
                "role": "assistant",
                "parts": [{"content": "Sunny.", "type": "text"}],
                "finish_reason": "stop",
            }
        ],
        (Message(Role.MODEL, (TextPart("Sunny."),)), "stop"),
        id="output",
    ),
    pytest.param(
        extract_system_instructions,
        "gen_ai.system_instructions",
        [
            {"content": "Answer weather questions.", "type": "text"},
            {"content": "You are an agent.", "type": "text"},
        ],
        "Answer weather questions.\n\nYou are an agent.",
        id="system-instructions",
    ),
    pytest.param(
        extract_tool_definitions,
        "gen_ai.tool.definitions",
        [_TOOL_DEFINITION],
        (
            ToolDefinition(
                "get_weather",
                "function",
                "Returns the current weather for a city.",
                {"properties": {"city": {"type": "string"}}},
            ),
        ),
        id="tool-definitions",
    ),
]


@pytest.mark.parametrize(
    ("extract", "key", "value", "expected"),
    _CONTENT_CASES,
)
@pytest.mark.parametrize("encode", [json.dumps, lambda value: value])
def test_an_attribute_extracts_from_json_text_and_from_a_decoded_value(
    extract, key: str, value: Any, expected: Any, encode
) -> None:
    span = _build_span({key: encode(value)})

    assert _extract_span_content(extract, span, _fail_on_read) == expected


@pytest.mark.parametrize(
    ("extract", "key", "value", "expected"),
    _CONTENT_CASES,
)
def test_content_behind_a_link_extracts_as_the_same_content_on_the_attribute(
    extract, key: str, value: Any, expected: Any
) -> None:
    uri = "gs://bucket/content"
    span = _build_span({f"{key}_ref": uri})
    reader = {uri: _build_jsonl(value)}.get

    assert _extract_span_content(extract, span, reader) == expected
    assert (
        _extract_span_content(extract, _build_span({key: value}), _fail_on_read)
        == expected
    )


@pytest.mark.parametrize(
    "extract",
    [
        extract_input_messages,
        extract_output_message,
        extract_system_instructions,
        extract_tool_definitions,
    ],
)
def test_an_absent_attribute_extracts_as_none(extract) -> None:
    assert (
        _extract_span_content(extract, _build_span({}), _fail_on_read) is None
    )


@pytest.mark.parametrize(
    ("attributes", "expected"),
    [
        ({"gen_ai.input.messages": "not parsed"}, True),
        ({"gen_ai.output.messages": "not parsed"}, True),
        ({"gen_ai.input.messages_ref": "gs://bucket/input"}, True),
        ({"gen_ai.output.messages_ref": "gs://bucket/output"}, True),
        ({"gen_ai.system_instructions": "[]"}, False),
        ({"gen_ai.system_instructions_ref": "gs://bucket/system"}, False),
    ],
    ids=[
        "input",
        "output",
        "input-link",
        "output-link",
        "neither",
        "system-instructions-link",
    ],
)
def test_a_span_has_messages_when_it_has_either_message_attribute_or_link(
    attributes: dict[str, Any], expected: bool
) -> None:
    assert has_messages(_build_span(attributes), ()) is expected


def test_messages_cut_at_the_attribute_size_limit_fail_the_conversion() -> None:
    cut_text = json.dumps([_USER_MESSAGE])[:40]
    span = _build_span({"gen_ai.input.messages": cut_text})

    with pytest.raises(TrajectoryNotConvertible, match="not valid JSON"):
        extract_input_messages(span, (), _fail_on_read)


def test_the_output_message_is_the_first_candidate() -> None:
    span = _build_span(
        {
            "gen_ai.output.messages": [
                {
                    "role": "assistant",
                    "parts": [{"content": "A", "type": "text"}],
                },
                {
                    "role": "assistant",
                    "parts": [{"content": "B", "type": "text"}],
                },
            ]
        }
    )

    assert extract_output_message(span, (), _fail_on_read) == (
        Message(Role.MODEL, (TextPart("A"),)),
        None,
    )


def test_a_finish_reason_that_is_not_a_string_fails_the_conversion() -> None:
    span = _build_span(
        {
            "gen_ai.output.messages": [
                {
                    "role": "assistant",
                    "parts": [{"content": "A", "type": "text"}],
                    "finish_reason": 1,
                }
            ]
        }
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match="the finish reason of the first output message must be a string",
    ):
        extract_output_message(span, (), _fail_on_read)


def test_a_non_text_system_instruction_part_fails_the_conversion() -> None:
    span = _build_span(
        {"gen_ai.system_instructions": [{"type": "blob", "content": "AAAA"}]}
    )

    with pytest.raises(TrajectoryNotConvertible, match="'blob'"):
        extract_system_instructions(span, (), _fail_on_read)


def test_an_empty_system_instructions_list_extracts_as_none() -> None:
    assert (
        extract_system_instructions(
            _build_span({"gen_ai.system_instructions": "[]"}), (), _fail_on_read
        )
        is None
    )
    assert (
        extract_system_instructions(
            _build_span(
                {
                    "gen_ai.system_instructions": [
                        {"type": "text", "content": ""}
                    ]
                }
            ),
            (),
            _fail_on_read,
        )
        == ""
    )


def test_tool_parameters_of_json_null_extract_as_none() -> None:
    span = _build_span(
        {"gen_ai.tool.definitions": [_TOOL_DEFINITION | {"parameters": None}]}
    )

    definitions = extract_tool_definitions(span, None, _fail_on_read)

    assert definitions is not None
    assert definitions[0].parameters is None


def test_tool_parameters_in_the_genai_schema_format_extract_as_json_schema() -> (
    None
):
    parameters = {
        "properties": {
            "amount": {"description": "The amount.", "type": "NUMBER"},
            "codes": {"items": {"type": "STRING"}, "type": "ARRAY"},
        },
        "required": ["amount"],
        "type": "OBJECT",
    }
    span = _build_span(
        {
            "gen_ai.tool.definitions": [
                _TOOL_DEFINITION | {"parameters": parameters}
            ]
        }
    )

    definitions = extract_tool_definitions(span, None, _fail_on_read)

    assert definitions is not None
    assert definitions[0].parameters == {
        "properties": {
            "amount": {"description": "The amount.", "type": "number"},
            "codes": {"items": {"type": "string"}, "type": "array"},
        },
        "required": ["amount"],
        "type": "object",
    }


@pytest.mark.parametrize(
    ("parameters", "message"),
    [
        (
            {"type": "OBJECT", "nullable": True},
            r"with the keys \['nullable'\];",
        ),
        (
            {"type": "OBJECT", "properties": {"city": {"type": "string"}}},
            "with the type 'string';",
        ),
    ],
    ids=["unsupported-key", "nested-json-schema-type"],
)
def test_tool_parameters_in_the_genai_schema_format_that_do_not_convert_fail(
    parameters: dict[str, Any], message: str
) -> None:
    span = _build_span(
        {
            "gen_ai.tool.definitions": [
                _TOOL_DEFINITION | {"parameters": parameters}
            ]
        }
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'get_weather' are a genai Schema {message}",
    ):
        extract_tool_definitions(span, None, _fail_on_read)


def test_tool_parameters_with_a_list_type_stay_json_schema() -> None:
    parameters = {"type": ["object", "null"], "properties": {}}
    span = _build_span(
        {
            "gen_ai.tool.definitions": [
                _TOOL_DEFINITION | {"parameters": parameters}
            ]
        }
    )

    definitions = extract_tool_definitions(span, None, _fail_on_read)

    assert definitions is not None
    assert definitions[0].parameters == parameters


def test_a_tool_definition_without_a_type_fails_the_conversion() -> None:
    span = _build_span({"gen_ai.tool.definitions": [{"name": "google_search"}]})

    with pytest.raises(
        TrajectoryNotConvertible, match="tool definition type None"
    ):
        extract_tool_definitions(span, None, _fail_on_read)


def test_built_in_tool_definitions_extract_from_the_attribute() -> None:
    span = _build_span(
        {
            "gen_ai.tool.definitions": [
                {"name": "google_search", "type": "google_search"},
                {
                    "name": "code_execution",
                    "type": "code_execution",
                    "index": 1,
                },
            ]
        }
    )

    definitions = extract_tool_definitions(span, None, _fail_on_read)

    assert definitions == (
        ToolDefinition("google_search", "google_search", None, None),
        ToolDefinition("code_execution", "code_execution", None, None),
    )


@pytest.mark.parametrize(
    "setting",
    [{"description": "Searches."}, {"parameters": {"type": "object"}}],
    ids=["description", "parameters"],
)
def test_a_built_in_tool_definition_with_a_setting_fails(
    setting: dict[str, Any],
) -> None:
    span = _build_span(
        {
            "gen_ai.tool.definitions": [
                {"name": "google_search", "type": "google_search"} | setting
            ]
        }
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match="built-in tool definition 'google_search' sets a description or"
        " parameters",
    ):
        extract_tool_definitions(span, None, _fail_on_read)


@pytest.mark.parametrize(
    ("extract", "key", "value", "expected"),
    [case for case in _CONTENT_CASES if case.id != "tool-definitions"],
)
def test_content_on_both_the_attribute_and_its_link_fails_the_conversion(
    extract, key: str, value: Any, expected: Any
) -> None:
    span = _build_span({key: value, f"{key}_ref": "gs://bucket/content"})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000003'.*'{re.escape(key)}'.*'{re.escape(key)}_ref'",
    ):
        _extract_span_content(extract, span, {}.get)


def test_a_cut_attribute_next_to_its_link_fails_as_content_in_both_places() -> (
    None
):
    cut_text = json.dumps([_USER_MESSAGE])[:40]
    span = _build_span(
        {
            "gen_ai.input.messages": cut_text,
            "gen_ai.input.messages_ref": "gs://bucket/input",
        }
    )

    with pytest.raises(
        TrajectoryNotConvertible, match="content in both places"
    ):
        extract_input_messages(span, (), _fail_on_read)


@pytest.mark.parametrize(
    "attribute",
    [
        [_TOOL_DEFINITION | {"parameters": None}],
        [
            {
                "name": "get_time",
                "description": "Returns the time.",
                "type": "function",
            }
        ],
        '[{"name": "get_weather"',
    ],
    ids=["shortened-copy", "different-tools", "cut-text"],
)
def test_the_link_wins_over_the_tool_definitions_attribute(
    attribute: Any,
) -> None:
    uri = "gs://bucket/tools"
    reader = {uri: _build_jsonl([_TOOL_DEFINITION])}.get
    link_only = _build_span({"gen_ai.tool.definitions_ref": uri})
    span = _build_span(
        {
            "gen_ai.tool.definitions": attribute,
            "gen_ai.tool.definitions_ref": uri,
        }
    )

    definitions = extract_tool_definitions(span, None, reader)

    assert definitions is not None
    assert definitions == extract_tool_definitions(link_only, None, reader)
    assert definitions[0].parameters == _TOOL_DEFINITION["parameters"]


def test_an_unreadable_tool_definitions_object_fails_despite_the_attribute() -> (
    None
):
    span = _build_span(
        {
            "gen_ai.tool.definitions": [_TOOL_DEFINITION],
            "gen_ai.tool.definitions_ref": "gs://bucket/missing",
        }
    )

    with pytest.raises(TrajectoryNotConvertible, match="cannot be read"):
        extract_tool_definitions(span, None, lambda _uri: None)


def test_an_unreadable_object_fails_the_conversion_with_its_link_and_uri() -> (
    None
):
    span = _build_span({"gen_ai.input.messages_ref": "gs://bucket/missing"})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003'.*'gs://bucket/missing'.*"
        r"'gen_ai\.input\.messages_ref'",
    ):
        extract_input_messages(span, (), lambda _uri: None)


@pytest.mark.parametrize(
    ("payload", "message"),
    [
        (b"\xff\xfe", "not UTF-8"),
        (b'{"role": "user"\n', "line 1.*not valid JSON"),
        (
            b'{"role": "user", "parts": [], "index": 0}\n[1, 2]\n',
            "line 2.*not a JSON object",
        ),
        (
            json.dumps([_USER_MESSAGE]).encode("utf-8"),
            "line 1.*not a JSON object",
        ),
        (b"", "holds no line"),
        (b"\n", "holds no line"),
        (
            b'{"role": "user", "parts": [], "index": 1}\n'
            b'{"role": "user", "parts": [], "index": 0}\n',
            "line 1 has the index 1, but its index must be 0",
        ),
        (
            b'{"role": "user", "parts": []}\n',
            "line 1 has the index None, but its index must be 0",
        ),
    ],
    ids=[
        "not-utf8",
        "not-json",
        "json-list-line",
        "json-format-object",
        "empty",
        "one-newline",
        "index-out-of-order",
        "index-absent",
    ],
)
def test_an_object_that_is_not_json_lines_of_objects_fails_the_conversion(
    payload: bytes, message: str
) -> None:
    uri = "gs://bucket/input"
    span = _build_span({"gen_ai.input.messages_ref": uri})

    with pytest.raises(TrajectoryNotConvertible, match=message):
        extract_input_messages(span, (), {uri: payload}.get)


def test_an_unescaped_line_separator_in_a_json_string_stays_on_one_line() -> (
    None
):
    uri = "gs://bucket/system"
    line = '{"content": "a\u2028b", "type": "text", "index": 0}'
    span = _build_span({"gen_ai.system_instructions_ref": uri})
    reader = {uri: (line + "\n").encode("utf-8")}.get

    assert extract_system_instructions(span, (), reader) == "a\u2028b"


def test_an_object_without_a_trailing_newline_reads_every_line() -> None:
    uri = "gs://bucket/input"
    lines = (
        b'{"role": "user", "parts": [], "index": 0}\n'
        b'{"role": "user", "parts": [], "index": 1}'
    )
    span = _build_span({"gen_ai.input.messages_ref": uri})

    messages = extract_input_messages(span, (), {uri: lines}.get)

    assert messages is not None
    assert len(messages) == 2


def test_genai_contents_parse_into_messages_of_both_roles() -> None:
    value = [
        {
            "role": "user",
            "parts": [
                _build_genai_part(
                    text="What is the weather in Paris?",
                    part_metadata={"client": "web"},
                )
            ],
        },
        {
            "role": "model",
            "parts": [
                _build_genai_part(
                    function_call={
                        "args": {"city": "Paris"},
                        "id": None,
                        "name": "get_weather",
                        "partial_args": None,
                        "will_continue": None,
                    },
                    thought_signature="c2ln",
                )
            ],
        },
        {
            "role": "user",
            "parts": [
                _build_genai_part(
                    function_response={
                        "id": "fc-1",
                        "name": "get_weather",
                        "parts": None,
                        "response": {"weather": "sunny"},
                        "scheduling": None,
                        "will_continue": None,
                    }
                )
            ],
        },
        {
            "role": "model",
            "parts": [_build_genai_part(text="Sunny.", thought=False)],
        },
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(Role.USER, (TextPart("What is the weather in Paris?"),)),
        Message(
            Role.MODEL,
            (ToolCallPart("get_weather", {"city": "Paris"}, None),),
        ),
        Message(Role.USER, (ToolResponsePart("fc-1", {"weather": "sunny"}),)),
        Message(Role.MODEL, (TextPart("Sunny."),)),
    )


def test_a_genai_text_part_with_thought_set_is_reasoning() -> None:
    value = [
        {
            "role": "model",
            "parts": [
                _build_genai_part(text="Hmm.", thought=True),
                _build_genai_part(text="Sunny.", thought=False),
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(Role.MODEL, (ReasoningPart("Hmm."), TextPart("Sunny."))),
    )


@pytest.mark.parametrize("thought", ["yes", 1, {}], ids=["text", "one", "dict"])
def test_a_genai_thought_that_is_not_true_fails_the_conversion(
    thought: Any,
) -> None:
    value = [
        {
            "role": "model",
            "parts": [_build_genai_part(text="Hmm.", thought=thought)],
        }
    ]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003': message part field 'thought' is malformed",
    ):
        parse_genai_contents(value, _build_span({}))


def test_a_genai_part_with_thought_and_no_text_fails_the_conversion() -> None:
    part = _build_genai_part(
        thought=True, function_call={"name": "f", "args": {}}
    )
    value = [{"role": "model", "parts": [part]}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003': a message part sets 'thought' with"
        r" 'function_call'",
    ):
        parse_genai_contents(value, _build_span({}))


def test_a_genai_function_call_without_args_has_empty_arguments() -> None:
    value = [
        {
            "role": "model",
            "parts": [
                _build_genai_part(
                    function_call={"name": "exit_loop", "args": None}
                )
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(Role.MODEL, (ToolCallPart("exit_loop", {}, None),)),
    )


@pytest.mark.parametrize(
    ("part", "field"),
    [
        (
            _build_genai_part(
                inline_data={
                    "data": "AAAA",
                    "mime_type": "image/png",
                    "display_name": "map.png",
                }
            ),
            "inline_data.display_name",
        ),
        (
            _build_genai_part(
                file_data={
                    "file_uri": "gs://b/a.jpg",
                    "mime_type": "image/jpeg",
                    "display_name": "a.jpg",
                }
            ),
            "file_data.display_name",
        ),
        ({"text": "Hi", "speech_metadata": {}}, "speech_metadata"),
        (
            _build_genai_part(
                function_call={"name": "f", "will_continue": True}
            ),
            "function_call.will_continue",
        ),
        (
            _build_genai_part(function_call={"name": "f", "partial_args": []}),
            "function_call.partial_args",
        ),
        (
            _build_genai_part(
                function_response={"name": "f", "scheduling": "SILENT"}
            ),
            "function_response.scheduling",
        ),
        (
            _build_genai_part(
                function_response={
                    "name": "f",
                    "parts": [
                        {
                            "inline_data": {
                                "data": "AAAA",
                                "mime_type": "image/png",
                                "display_name": "map.png",
                            }
                        }
                    ],
                }
            ),
            "function_response.parts.inline_data.display_name",
        ),
    ],
    ids=[
        "inline-data-display-name",
        "file-data-display-name",
        "speech-metadata",
        "will-continue",
        "partial-args",
        "scheduling",
        "response-part-display-name",
    ],
)
def test_an_unsupported_genai_part_field_fails_with_its_name(
    part: dict[str, Any], field: str
) -> None:
    value = [{"role": "model", "parts": [part]}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000003': message part field '{re.escape(field)}'"
        r" is not supported",
    ):
        parse_genai_contents(value, _build_span({}))


@pytest.mark.parametrize(
    "part",
    [
        _build_genai_part(),
        _build_genai_part(thought_signature="c2ln"),
        _build_genai_part(text="Hi", function_call={"name": "f", "args": {}}),
    ],
    ids=["no-field", "only-ignored-field", "two-content-fields"],
)
def test_a_genai_part_without_exactly_one_content_field_fails(
    part: dict[str, Any],
) -> None:
    value = [{"role": "user", "parts": [part]}]

    with pytest.raises(TrajectoryNotConvertible, match="must set exactly one"):
        parse_genai_contents(value, _build_span({}))


@pytest.mark.parametrize(
    "part",
    [
        _build_genai_part(text=1),
        _build_genai_part(function_call={"args": {}}),
        _build_genai_part(function_call={"name": "f", "args": []}),
        _build_genai_part(function_response={"name": "f", "id": 1}),
        _build_genai_part(function_call="f"),
    ],
    ids=[
        "text-not-a-string",
        "call-without-name",
        "args-not-an-object",
        "id-not-a-string",
        "call-not-an-object",
    ],
)
def test_a_malformed_genai_part_fails_the_conversion(
    part: dict[str, Any],
) -> None:
    value = [{"role": "model", "parts": [part]}]

    with pytest.raises(TrajectoryNotConvertible, match="is malformed"):
        parse_genai_contents(value, _build_span({}))


# The Gemini SDK writes bytes as URL-safe base64, and the log rows drop the
# padding: these bytes are `PD8-` (`<?>`) followed by `_w` (one byte).
_URL_SAFE_DATA = "PD8-_w"
_STANDARD_DATA = "PD8+/w=="


def test_genai_media_parts_parse_into_media_records() -> None:
    value = [
        {
            "role": "user",
            "parts": [
                _build_genai_part(
                    inline_data={
                        "data": _URL_SAFE_DATA,
                        "display_name": None,
                        "mime_type": "image/png",
                    },
                    media_processing="STATIC",
                    media_resolution={"level": "MEDIA_RESOLUTION_HIGH"},
                ),
                _build_genai_part(
                    file_data={
                        "display_name": None,
                        "file_uri": "gs://bucket/walk.mp4",
                        "mime_type": "video/mp4",
                    },
                    video_metadata={
                        "end_offset": "12s",
                        "fps": 2,
                        "start_offset": "2s",
                        "end": None,
                    },
                ),
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(
            Role.USER,
            (
                BlobPart("image/png", _STANDARD_DATA),
                UriPart(
                    "video/mp4",
                    "gs://bucket/walk.mp4",
                    {"end_offset": "12s", "fps": 2, "start_offset": "2s"},
                ),
            ),
        ),
    )


def test_a_video_metadata_of_only_null_fields_is_no_video_metadata() -> None:
    value = [
        {
            "role": "user",
            "parts": [
                _build_genai_part(
                    file_data={
                        "file_uri": "gs://bucket/walk.mp4",
                        "mime_type": "video/mp4",
                    },
                    video_metadata={
                        "end_offset": None,
                        "fps": None,
                        "start_offset": None,
                    },
                )
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(Role.USER, (UriPart("video/mp4", "gs://bucket/walk.mp4"),)),
    )


def test_the_media_of_a_genai_function_response_parse_into_its_record() -> None:
    response_parts = [
        {
            "file_data": None,
            "inline_data": {
                "data": _URL_SAFE_DATA,
                "display_name": None,
                "mime_type": "image/png",
            },
            "media_processing": "STATIC",
        },
        {
            "file_data": {
                "file_uri": "gs://b/a.pdf",
                "mime_type": "application/pdf",
            },
            "inline_data": None,
        },
    ]
    value = [
        {
            "role": "user",
            "parts": [
                _build_genai_part(
                    function_response={
                        "id": None,
                        "name": "render_map",
                        "parts": response_parts,
                        "response": {"city": "Lisbon"},
                    }
                )
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(
            Role.USER,
            (
                ToolResponsePart(
                    None,
                    {"city": "Lisbon"},
                    (
                        BlobPart("image/png", _STANDARD_DATA),
                        UriPart("application/pdf", "gs://b/a.pdf"),
                    ),
                ),
            ),
        ),
    )


@pytest.mark.parametrize(
    ("part", "message"),
    [
        (
            _build_genai_part(
                inline_data={"data": "PD8-_w!", "mime_type": "image/png"}
            ),
            "message part field 'inline_data' is malformed: its data is not"
            " base64",
        ),
        (
            _build_genai_part(
                inline_data={"data": "AAAé", "mime_type": "image/png"}
            ),
            "message part field 'inline_data' is malformed: its data is not"
            " base64",
        ),
        (
            _build_genai_part(inline_data={"data": "AAAA"}),
            "message part field 'inline_data' is malformed",
        ),
        (
            _build_genai_part(file_data={"mime_type": "image/png"}),
            "message part field 'file_data' is malformed",
        ),
        (
            _build_genai_part(inline_data="AAAA"),
            "message part field 'inline_data' is malformed",
        ),
        (
            _build_genai_part(
                file_data={
                    "file_uri": "gs://b/a.mp4",
                    "mime_type": "video/mp4",
                },
                video_metadata="2s",
            ),
            "message part field 'video_metadata' is malformed",
        ),
        (
            _build_genai_part(text="Hi", video_metadata={"fps": 1}),
            "a message part sets 'video_metadata' with 'text'",
        ),
        (
            _build_genai_part(function_response={"name": "f", "parts": {}}),
            "message part field 'function_response.parts' is malformed",
        ),
        (
            _build_genai_part(
                function_response={
                    "name": "f",
                    "parts": [{"inline_data": None}],
                }
            ),
            "a part of 'function_response.parts' must set exactly one of"
            " ['file_data', 'inline_data'], got []",
        ),
        (
            _build_genai_part(
                function_response={
                    "name": "f",
                    "parts": [
                        {
                            "inline_data": {"data": "AAAA", "mime_type": "a/b"},
                            "video_metadata": {"fps": 1},
                        }
                    ],
                }
            ),
            "a part of 'function_response.parts' must set exactly one of"
            " ['file_data', 'inline_data'], got ['inline_data',"
            " 'video_metadata']",
        ),
        (
            _build_genai_part(
                function_response={
                    "name": "f",
                    "parts": [{"inline_data": {"data": "PD8-_w!"}}],
                }
            ),
            "message part field 'function_response.parts.inline_data' is"
            " malformed",
        ),
    ],
    ids=[
        "data-not-base64",
        "non-ascii-data",
        "no-media-type",
        "no-uri",
        "media-not-an-object",
        "video-metadata-not-an-object",
        "video-metadata-with-text",
        "response-parts-not-a-list",
        "response-part-without-media",
        "response-part-with-another-field",
        "malformed-response-part-media",
    ],
)
def test_a_malformed_genai_media_part_fails_the_conversion(
    part: dict[str, Any], message: str
) -> None:
    value = [{"role": "user", "parts": [part]}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000003': {re.escape(message)}",
    ):
        parse_genai_contents(value, _build_span({}))


def test_an_unsupported_genai_role_fails_the_conversion() -> None:
    value = [{"role": "assistant", "parts": []}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match="span '0000000000000003': message role 'assistant' is not"
        " supported",
    ):
        parse_genai_contents(value, _build_span({}))


def test_input_messages_come_from_the_user_message_rows_in_time_order() -> None:
    rows = [
        _build_user_row(30, "Third"),
        _build_user_row(10, "First"),
        _build_log_row(
            "gen_ai.client.inference.operation.details", 5, {"x": 1}
        ),
        _build_user_row(20, "Second"),
    ]

    messages = extract_input_messages(_build_span({}), rows, _fail_on_read)

    assert messages == tuple(
        Message(Role.USER, (TextPart(text),))
        for text in ("First", "Second", "Third")
    )


def test_two_user_message_rows_with_the_same_time_fail_the_conversion() -> None:
    rows = [_build_user_row(10, "A"), _build_user_row(10, "B")]

    with pytest.raises(TrajectoryNotConvertible, match=r"order .* is lost"):
        extract_input_messages(_build_span({}), rows, _fail_on_read)


def test_the_output_message_is_the_choice_row_with_index_0() -> None:
    rows = [
        _build_choice_row(10, 1, "Second candidate"),
        _build_choice_row(11, 0, "First candidate"),
    ]

    output = extract_output_message(_build_span({}), rows, _fail_on_read)

    assert output == (
        Message(Role.MODEL, (TextPart("First candidate"),)),
        "STOP",
    )


@pytest.mark.parametrize(
    "body",
    [
        {"finish_reason": "SAFETY", "index": 0},
        {"content": None, "finish_reason": "SAFETY", "index": 0},
    ],
    ids=["no-content-key", "null-content"],
)
def test_a_choice_row_without_content_gives_its_finish_reason_only(
    body: dict[str, Any],
) -> None:
    rows = [_build_log_row("gen_ai.choice", 10, body)]

    output = extract_output_message(_build_span({}), rows, _fail_on_read)

    assert output == (None, "SAFETY")


@pytest.mark.parametrize(
    ("indexes", "message"),
    [
        ([0, 0], "2 'gen_ai.choice' log rows have the index 0"),
        ([1], "0 'gen_ai.choice' log rows have the index 0"),
        ([None], "must have an integer index"),
        ([False], "must have an integer index"),
    ],
    ids=["two-first-candidates", "no-first-candidate", "no-index", "bool"],
)
def test_choice_rows_without_one_first_candidate_fail_the_conversion(
    indexes: list[Any], message: str
) -> None:
    rows = [
        _build_choice_row(10 + number, index, "A")
        for number, index in enumerate(indexes)
    ]

    with pytest.raises(TrajectoryNotConvertible, match=message):
        extract_output_message(_build_span({}), rows, _fail_on_read)


@pytest.mark.parametrize(
    ("content", "expected"),
    [("Be brief.", "Be brief."), (None, None)],
    ids=["text", "no-instruction"],
)
def test_the_system_instructions_come_from_the_system_message_row(
    content: str | None, expected: str | None
) -> None:
    rows = [_build_log_row("gen_ai.system.message", 10, {"content": content})]

    assert (
        extract_system_instructions(_build_span({}), rows, _fail_on_read)
        == expected
    )


@pytest.mark.parametrize(
    ("rows", "message"),
    [
        (
            [
                _build_log_row("gen_ai.system.message", 10, {"content": "A"}),
                _build_log_row("gen_ai.system.message", 11, {"content": "B"}),
            ],
            "2 'gen_ai.system.message' log rows",
        ),
        (
            [_build_log_row("gen_ai.system.message", 10, {"content": ["A"]})],
            "must be a string, got list",
        ),
        (
            [_build_log_row("gen_ai.system.message", 10, "A")],
            "must be a JSON object",
        ),
    ],
    ids=["two-rows", "list-content", "text-body"],
)
def test_unsupported_system_message_rows_fail_the_conversion(
    rows: list[LogRow], message: str
) -> None:
    with pytest.raises(TrajectoryNotConvertible, match=message):
        extract_system_instructions(_build_span({}), rows, _fail_on_read)


@pytest.mark.parametrize(
    ("extract", "event_name", "body"),
    [
        (
            extract_input_messages,
            "gen_ai.user.message",
            {"content": "<elided>"},
        ),
        (
            extract_output_message,
            "gen_ai.choice",
            {"content": "<elided>", "finish_reason": "STOP", "index": 0},
        ),
        (
            extract_input_messages,
            "gen_ai.user.message",
            {"content": None},
        ),
    ],
    ids=["elided-input", "elided-output", "null-input"],
)
def test_a_message_row_without_a_message_object_fails_the_conversion(
    extract, event_name: str, body: dict[str, Any]
) -> None:
    rows = [_build_log_row(event_name, 10, body)]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000003': the content of a '{event_name}' log row"
        r" must be a JSON object",
    ):
        extract(_build_span({}), rows, _fail_on_read)


@pytest.mark.parametrize(
    ("extract", "key", "row"),
    [
        (
            extract_input_messages,
            "gen_ai.input.messages",
            _build_user_row(10, "Hi"),
        ),
        (
            extract_output_message,
            "gen_ai.output.messages_ref",
            _build_choice_row(10, 0, "Hi"),
        ),
        (
            extract_system_instructions,
            "gen_ai.system_instructions",
            _build_log_row("gen_ai.system.message", 10, {"content": "A"}),
        ),
    ],
    ids=["input-attribute", "output-link", "system-attribute"],
)
def test_content_on_the_span_and_in_log_rows_fails_the_conversion(
    extract, key: str, row: LogRow
) -> None:
    span = _build_span({key: "[]"})

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000003'.*'{re.escape(key)}'.*content in both"
        r" places",
    ):
        extract(span, [row], _fail_on_read)


def test_log_rows_of_another_message_event_do_not_block_span_content() -> None:
    span = _build_span({"gen_ai.input.messages": [_USER_MESSAGE]})
    rows = [_build_choice_row(10, 0, "Sunny.")]

    messages = extract_input_messages(span, rows, _fail_on_read)

    assert messages == (
        Message(Role.USER, (TextPart("What is the weather in Paris?"),)),
    )


@pytest.mark.parametrize(
    ("rows", "expected"),
    [
        ([_build_user_row(10, "Hi")], True),
        ([_build_choice_row(10, 0, "Hi")], True),
        (
            [
                _build_log_row(
                    "gen_ai.user.message", 10, {"content": "<elided>"}
                ),
                _build_log_row(
                    "gen_ai.choice",
                    11,
                    {"content": "<elided>", "index": 0},
                ),
            ],
            False,
        ),
        (
            [_build_log_row("gen_ai.system.message", 10, {"content": "A"})],
            False,
        ),
        (
            [
                _build_log_row(
                    "gen_ai.client.inference.operation.details",
                    10,
                    {"content": {"role": "user"}},
                )
            ],
            False,
        ),
    ],
    ids=["user-row", "choice-row", "elided-rows", "system-row", "other-event"],
)
def test_a_span_has_messages_when_a_message_row_holds_a_message_object(
    rows: list[LogRow], expected: bool
) -> None:
    assert has_messages(_build_span({}), rows) is expected


_LLM_REQUEST_TOOL = {
    "function_declarations": [
        {
            "name": "get_weather",
            "description": "Returns the current weather for a city.",
            "parameters_json_schema": {
                "properties": {"city": {"type": "string"}}
            },
        },
        {"name": "get_time", "description": None},
    ]
}


def test_tool_definitions_come_from_the_llm_request_of_the_call_llm_span() -> (
    None
):
    call_llm_span = _build_call_llm_span(
        {"model": "gemini", "config": {"tools": [_LLM_REQUEST_TOOL]}}
    )

    definitions = extract_tool_definitions(
        _build_span({}), call_llm_span, _fail_on_read
    )

    assert definitions == (
        ToolDefinition(
            "get_weather",
            "function",
            "Returns the current weather for a city.",
            {"properties": {"city": {"type": "string"}}},
        ),
        ToolDefinition("get_time", "function", None, None),
    )


def test_genai_schema_parameters_of_the_llm_request_extract_as_json_schema() -> (
    None
):
    # The Gemini SDK dumps every unset `Schema` field as null.
    unset = {"default": None, "enum": None, "format": None, "nullable": None}
    call_llm_span = _build_call_llm_span(
        {
            "config": {
                "tools": [
                    {
                        "function_declarations": [
                            {
                                "name": "convert_currency",
                                "description": "Converts money.",
                                "parameters": unset
                                | {
                                    "properties": {
                                        "amount": unset
                                        | {
                                            "description": "The amount.",
                                            "type": "NUMBER",
                                        },
                                        "codes": unset
                                        | {
                                            "items": unset | {"type": "STRING"},
                                            "type": "ARRAY",
                                        },
                                    },
                                    "required": ["amount"],
                                    "type": "OBJECT",
                                },
                                "parameters_json_schema": None,
                                "response": None,
                            }
                        ]
                    }
                ]
            }
        }
    )

    definitions = extract_tool_definitions(
        _build_span({}), call_llm_span, _fail_on_read
    )

    assert definitions == (
        ToolDefinition(
            "convert_currency",
            "function",
            "Converts money.",
            {
                "properties": {
                    "amount": {"description": "The amount.", "type": "number"},
                    "codes": {"items": {"type": "string"}, "type": "array"},
                },
                "required": ["amount"],
                "type": "object",
            },
        ),
    )


def test_genai_schema_parameters_of_the_llm_request_that_do_not_convert_fail() -> (
    None
):
    call_llm_span = _build_call_llm_span(
        {
            "config": {
                "tools": [
                    {
                        "function_declarations": [
                            {
                                "name": "get_weather",
                                "parameters": {"type": "OBJECT", "default": {}},
                            }
                        ]
                    }
                ]
            }
        }
    )

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000002': the parameters of the tool 'get_weather'"
        r" are a genai Schema with the keys \['default'\]",
    ):
        extract_tool_definitions(_build_span({}), call_llm_span, _fail_on_read)


@pytest.mark.parametrize(
    "llm_request",
    ["{}", {"model": "gemini"}, {"config": {"system_instruction": "A"}}],
    ids=["empty-object", "no-config", "no-tools"],
)
def test_an_llm_request_without_tools_gives_no_tool_definitions(
    llm_request: Any,
) -> None:
    call_llm_span = _build_call_llm_span(llm_request)

    assert (
        extract_tool_definitions(_build_span({}), call_llm_span, _fail_on_read)
        is None
    )


def test_the_span_tool_definitions_win_over_the_llm_request() -> None:
    call_llm_span = _build_call_llm_span(
        {"config": {"tools": [{"google_search": {}}]}}
    )
    span = _build_span({"gen_ai.tool.definitions": [_TOOL_DEFINITION]})

    definitions = extract_tool_definitions(span, call_llm_span, _fail_on_read)

    assert definitions is not None
    assert [definition.name for definition in definitions] == ["get_weather"]


@pytest.mark.parametrize(
    ("llm_request", "message"),
    [
        (
            {
                "config": {
                    "tools": [{"google_search": {}, "code_execution": {}}]
                }
            },
            "a tool must set exactly one field, got ['google_search',"
            " 'code_execution']",
        ),
        (
            {"config": {"tools": [{"google_search": None}]}},
            "a tool must set exactly one field, got []",
        ),
        (
            {
                "config": {
                    "tools": [{"google_search": {"exclude_domains": ["a"]}}]
                }
            },
            "the built-in tool 'google_search' has a setting",
        ),
        (
            {"config": {"tools": [{"google_search": "on"}]}},
            "the built-in tool 'google_search' has a setting",
        ),
        (
            {
                "config": {
                    "tools": [
                        {
                            "function_declarations": [
                                {
                                    "name": "get_weather",
                                    "parameters": {"type": "OBJECT"},
                                    "parameters_json_schema": {
                                        "type": "object"
                                    },
                                }
                            ]
                        }
                    ]
                }
            },
            "function declaration 'get_weather' is malformed",
        ),
        (
            {
                "config": {
                    "tools": [
                        {
                            "function_declarations": [
                                {"name": "get_weather", "parameters": "OBJECT"}
                            ]
                        }
                    ]
                }
            },
            "function declaration 'get_weather' is malformed",
        ),
        (
            {
                "config": {
                    "tools": [
                        {
                            "function_declarations": [
                                {"name": "get_weather", "response": {}}
                            ]
                        }
                    ]
                }
            },
            "function declaration field 'response' is not supported",
        ),
        (
            {"config": {"tools": [{"function_declarations": [{"name": 1}]}]}},
            "function declaration 1 is malformed",
        ),
        ({"config": {"tools": {}}}, "'config.tools' must be a list"),
        ({"config": []}, "'config' must be an object"),
        ('{"config": {"tools": [', "not valid JSON"),
        ("[]", "must be a JSON object"),
    ],
    ids=[
        "two-fields",
        "no-field",
        "built-in-with-setting",
        "built-in-not-an-object",
        "both-parameter-fields",
        "parameters-not-an-object",
        "other-declaration-field",
        "name-not-a-string",
        "tools-not-a-list",
        "config-not-an-object",
        "cut-text",
        "not-an-object",
    ],
)
def test_an_unsupported_llm_request_tool_fails_the_conversion(
    llm_request: Any, message: str
) -> None:
    call_llm_span = _build_call_llm_span(llm_request)

    with pytest.raises(
        TrajectoryNotConvertible,
        match=rf"'0000000000000002'.*'gcp\.vertex\.agent\.llm_request'.*"
        rf"{re.escape(message)}",
    ):
        extract_tool_definitions(_build_span({}), call_llm_span, _fail_on_read)


def test_built_in_tools_come_from_the_llm_request_of_the_call_llm_span() -> (
    None
):
    call_llm_span = _build_call_llm_span(
        {
            "config": {
                "tools": [
                    {"code_execution": {}, "function_declarations": None},
                    {"google_search": {"exclude_domains": None}},
                ]
            }
        }
    )

    definitions = extract_tool_definitions(
        _build_span({}), call_llm_span, _fail_on_read
    )

    assert definitions == (
        ToolDefinition("code_execution", "code_execution", None, None),
        ToolDefinition("google_search", "google_search", None, None),
    )


def test_an_elided_system_message_row_fails_the_conversion() -> None:
    rows = [
        _build_log_row("gen_ai.system.message", 10, {"content": "<elided>"})
    ]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003'.*'<elided>'; the instrumentation captured"
        r" no content",
    ):
        extract_system_instructions(_build_span({}), rows, _fail_on_read)


def test_a_genai_function_call_with_an_id_that_is_not_a_string_fails() -> None:
    value = [
        {
            "role": "model",
            "parts": [
                _build_genai_part(
                    function_call={"name": "get_weather", "args": {}, "id": 7}
                )
            ],
        }
    ]

    with pytest.raises(
        TrajectoryNotConvertible,
        match=r"'0000000000000003': message part field 'function_call' is"
        r" malformed",
    ):
        parse_genai_contents(value, _build_span({}))


_SEARCH_ARGUMENTS = {"queries": ["Lisbon events May 2026"]}
_SEARCH_RESPONSE = {"results": ["IndieLisboa film festival"]}


def test_otel_server_tool_parts_with_wrapped_arguments_and_response_parse() -> (
    None
):
    value = [
        {
            "role": "assistant",
            "parts": [
                {
                    "name": "google_search_web",
                    "server_tool_call": {
                        "type": "google_search_web",
                        "arguments": _SEARCH_ARGUMENTS,
                    },
                    "id": "search-turn-12",
                    "type": "server_tool_call",
                },
                {
                    "server_tool_call_response": {
                        "type": "google_search_web",
                        "response": _SEARCH_RESPONSE,
                    },
                    "id": "search-turn-12",
                    "type": "server_tool_call_response",
                },
                {"content": "Two events.", "type": "text"},
            ],
        }
    ]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (
        Message(
            Role.MODEL,
            (
                ServerToolCallPart(
                    "google_search_web", _SEARCH_ARGUMENTS, "search-turn-12"
                ),
                ServerToolResponsePart(
                    "google_search_web", "search-turn-12", _SEARCH_RESPONSE
                ),
                TextPart("Two events."),
            ),
        ),
    )


def test_otel_server_tool_parts_without_wrapped_fields_take_every_key() -> None:
    value = [
        {
            "role": "assistant",
            "parts": [
                {
                    "name": "code_execution",
                    "server_tool_call": {
                        "type": "code_execution",
                        "code": "print(3 * 120 * 1.1)",
                        "language": "PYTHON",
                    },
                    "id": None,
                    "type": "server_tool_call",
                },
                {
                    "server_tool_call_response": {
                        "type": "code_execution",
                        "outcome": "OUTCOME_OK",
                        "output": "396.00000000000006\n",
                    },
                    "id": None,
                    "type": "server_tool_call_response",
                },
            ],
        }
    ]

    messages = parse_otel_messages(value, _build_span({}))

    assert messages == (
        Message(
            Role.MODEL,
            (
                ServerToolCallPart(
                    "code_execution",
                    {"code": "print(3 * 120 * 1.1)", "language": "PYTHON"},
                    None,
                ),
                ServerToolResponsePart(
                    "code_execution",
                    None,
                    {"outcome": "OUTCOME_OK", "output": "396.00000000000006\n"},
                ),
            ),
        ),
    )


_SERVER_TOOL_CALL = {
    "name": "google_search_web",
    "server_tool_call": {"type": "google_search_web", "arguments": {}},
    "id": "s1",
    "type": "server_tool_call",
}
_SERVER_TOOL_RESPONSE = {
    "server_tool_call_response": {"type": "google_search_web", "response": {}},
    "id": "s1",
    "type": "server_tool_call_response",
}


@pytest.mark.parametrize(
    "parts",
    [
        [_SERVER_TOOL_CALL],
        [_SERVER_TOOL_RESPONSE],
        [_SERVER_TOOL_RESPONSE, _SERVER_TOOL_CALL],
        [_SERVER_TOOL_CALL, {"content": "Hi", "type": "text"}],
        [_SERVER_TOOL_CALL, _SERVER_TOOL_CALL, _SERVER_TOOL_RESPONSE],
        [
            _SERVER_TOOL_CALL,
            _SERVER_TOOL_RESPONSE
            | {
                "server_tool_call_response": {
                    "type": "code_execution",
                    "response": {},
                }
            },
        ],
        [_SERVER_TOOL_CALL, _SERVER_TOOL_RESPONSE | {"id": "s2"}],
    ],
    ids=[
        "call-without-response",
        "response-without-call",
        "response-before-call",
        "text-between",
        "two-calls",
        "name-mismatch",
        "id-mismatch",
    ],
)
def test_unpaired_otel_server_tool_parts_fail_the_conversion(
    parts: list[dict[str, Any]],
) -> None:
    value = [{"role": "assistant", "parts": parts}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match="'0000000000000003': a server tool call part must be directly"
        " followed",
    ):
        parse_otel_messages(value, _build_span({}))


@pytest.mark.parametrize(
    "part",
    [
        _SERVER_TOOL_CALL | {"name": 1},
        _SERVER_TOOL_CALL | {"id": 1},
        _SERVER_TOOL_CALL | {"server_tool_call": "search"},
        _SERVER_TOOL_CALL | {"server_tool_call": {"arguments": {}}},
        _SERVER_TOOL_CALL
        | {"server_tool_call": {"type": "x", "arguments": [], "code": "c"}},
        _SERVER_TOOL_CALL
        | {"server_tool_call": {"type": "x", "arguments": {}, "code": "c"}},
        _SERVER_TOOL_RESPONSE | {"server_tool_call_response": {"response": {}}},
        _SERVER_TOOL_RESPONSE
        | {"server_tool_call_response": {"type": "x", "response": 1, "a": 2}},
    ],
    ids=[
        "name-not-a-string",
        "id-not-a-string",
        "call-not-an-object",
        "call-without-type",
        "arguments-not-an-object",
        "arguments-next-to-other-key",
        "response-without-type",
        "response-next-to-other-key",
    ],
)
def test_a_malformed_otel_server_tool_part_fails_the_conversion(
    part: dict[str, Any],
) -> None:
    value = [{"role": "assistant", "parts": [part]}]

    with pytest.raises(TrajectoryNotConvertible, match="is malformed"):
        parse_otel_messages(value, _build_span({}))


def test_genai_server_tool_parts_parse_into_their_records() -> None:
    value = [
        {
            "role": "model",
            "parts": [
                _build_genai_part(
                    executable_code={
                        "code": "print(3 * 120 * 1.1)",
                        "id": None,
                        "language": "PYTHON",
                    }
                ),
                _build_genai_part(
                    code_execution_result={
                        "id": None,
                        "outcome": "OUTCOME_OK",
                        "output": "396.00000000000006\n",
                    }
                ),
                _build_genai_part(
                    tool_call={
                        "args": _SEARCH_ARGUMENTS,
                        "id": "search-turn-12",
                        "tool_type": "GOOGLE_SEARCH_WEB",
                    }
                ),
                _build_genai_part(
                    tool_response={
                        "id": "search-turn-12",
                        "response": _SEARCH_RESPONSE,
                        "tool_type": "GOOGLE_SEARCH_WEB",
                    }
                ),
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(
            Role.MODEL,
            (
                ServerToolCallPart(
                    "code_execution",
                    {"code": "print(3 * 120 * 1.1)", "language": "PYTHON"},
                    None,
                ),
                ServerToolResponsePart(
                    "code_execution",
                    None,
                    {"outcome": "OUTCOME_OK", "output": "396.00000000000006\n"},
                ),
                ServerToolCallPart(
                    "google_search_web", _SEARCH_ARGUMENTS, "search-turn-12"
                ),
                ServerToolResponsePart(
                    "google_search_web", "search-turn-12", _SEARCH_RESPONSE
                ),
            ),
        ),
    )


def test_a_genai_tool_call_without_args_has_empty_arguments() -> None:
    value = [
        {
            "role": "model",
            "parts": [
                _build_genai_part(
                    tool_call={"args": None, "id": "s1", "tool_type": "X"}
                ),
                _build_genai_part(
                    tool_response={
                        "id": "s1",
                        "response": None,
                        "tool_type": "X",
                    }
                ),
            ],
        }
    ]

    messages = parse_genai_contents(value, _build_span({}))

    assert messages == (
        Message(
            Role.MODEL,
            (
                ServerToolCallPart("x", {}, "s1"),
                ServerToolResponsePart("x", "s1", None),
            ),
        ),
    )


@pytest.mark.parametrize(
    "parts",
    [
        [
            _build_genai_part(
                executable_code={"code": "1", "language": "PYTHON"}
            )
        ],
        [_build_genai_part(code_execution_result={"outcome": "OUTCOME_OK"})],
        [
            _build_genai_part(
                executable_code={"code": "1", "id": "a"},
            ),
            _build_genai_part(code_execution_result={"id": "b", "output": "1"}),
        ],
        [
            _build_genai_part(tool_call={"id": "a", "tool_type": "X"}),
            _build_genai_part(tool_response={"id": "a", "tool_type": "Y"}),
        ],
    ],
    ids=[
        "code-without-result",
        "result-without-code",
        "code-id-mismatch",
        "tool-type-mismatch",
    ],
)
def test_unpaired_genai_server_tool_parts_fail_the_conversion(
    parts: list[dict[str, Any]],
) -> None:
    value = [{"role": "model", "parts": parts}]

    with pytest.raises(
        TrajectoryNotConvertible,
        match="a server tool call part must be directly followed",
    ):
        parse_genai_contents(value, _build_span({}))


@pytest.mark.parametrize(
    ("part", "message"),
    [
        (
            _build_genai_part(
                executable_code={"code": "1", "language": "PYTHON", "x": 1}
            ),
            "'executable_code.x' is not supported",
        ),
        (
            _build_genai_part(
                tool_call={"id": "a", "tool_type": "X", "name": "n"}
            ),
            "'tool_call.name' is not supported",
        ),
        (
            _build_genai_part(tool_call={"id": "a", "args": {}}),
            "message part field 'tool_call' is malformed",
        ),
        (
            _build_genai_part(tool_response={"id": "a", "tool_type": 1}),
            "message part field 'tool_response' is malformed",
        ),
        (
            _build_genai_part(
                executable_code={"code": "1", "id": 1},
            ),
            "message part field 'executable_code' is malformed",
        ),
    ],
    ids=[
        "unsupported-code-field",
        "unsupported-tool-field",
        "tool-without-type",
        "tool-type-not-a-string",
        "id-not-a-string",
    ],
)
def test_a_malformed_genai_server_tool_part_fails_the_conversion(
    part: dict[str, Any], message: str
) -> None:
    value = [{"role": "model", "parts": [part]}]

    with pytest.raises(TrajectoryNotConvertible, match=re.escape(message)):
        parse_genai_contents(value, _build_span({}))
