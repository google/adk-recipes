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

"""Messages, system instructions, and tool definitions of a model call.

Reads the content of a `generate_content` span from one of two places:

1. A span attribute, or the storage object that `<attribute>_ref` links,
   loaded with the payload reader. The content is in the OpenTelemetry GenAI
   JSON message format, such as
   `[{"role": "user", "parts": [{"type": "text", "content": "Hi"}]}]`.
2. The log rows of the span, when it records neither. Their bodies hold Gemini
   SDK `Content` objects, such as
   `{"role": "user", "parts": [{"text": "Hi", "thought": null}]}`.

A span without tool definitions takes them from the `config.tools` of ADK's
legacy request content on the enclosing `call_llm` span.
"""

from __future__ import annotations

import base64
import json
from collections.abc import Mapping, Sequence
from typing import Any

from adk_otel_aqua.agent_calls import (
    CODE_EXECUTION_TOOL_NAME,
    FUNCTION_TOOL_TYPE,
    BlobPart,
    MediaPart,
    Message,
    Part,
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
from adk_otel_aqua.rows import LogRow, SpanRow
from adk_otel_aqua.span_attributes import (
    extract_adk_content_attribute,
    extract_json_attribute,
    extract_str_attribute,
)
from adk_otel_aqua.telemetry import PayloadReader, TrajectoryNotConvertible

_INPUT_MESSAGES_KEY = "gen_ai.input.messages"
_OUTPUT_MESSAGES_KEY = "gen_ai.output.messages"
_SYSTEM_INSTRUCTIONS_KEY = "gen_ai.system_instructions"
_TOOL_DEFINITIONS_KEY = "gen_ai.tool.definitions"

_REF_SUFFIX = "_ref"

_ROLES = {"user": Role.USER, "assistant": Role.MODEL}
_GENAI_ROLES = {"user": Role.USER, "model": Role.MODEL}

_SYSTEM_MESSAGE_EVENT = "gen_ai.system.message"
# One row per request content, whatever its role.
_USER_MESSAGE_EVENT = "gen_ai.user.message"
# One row per response candidate.
_CHOICE_EVENT = "gen_ai.choice"
# The instrumentation writes this string as the content of a message log row
# when content capture is off. A message row needs a JSON object, so only the
# system message row checks for it.
_ELIDED_CONTENT = "<elided>"
# ATIF has no field for these `Part` fields. `media_resolution` and
# `media_processing` are request settings of a media part.
_IGNORED_PART_FIELDS = frozenset(
    {
        "thought_signature",
        "part_metadata",
        "media_resolution",
        "media_processing",
    }
)
# The `Part` fields that hold media: inline bytes and a URI.
_INLINE_DATA_FIELD = "inline_data"
_FILE_DATA_FIELD = "file_data"
_MEDIA_FIELDS = frozenset({_INLINE_DATA_FIELD, _FILE_DATA_FIELD})
# The supported keys of each `Part` content object, by `Part` field.
# `executable_code` and `code_execution_result` belong to Gemini's code
# execution; `tool_call` and `tool_response` belong to other built-in tools.
# A `display_name` of a media part is rejected because ATIF has no field for
# it.
_CONTENT_OBJECT_KEYS = {
    "function_call": frozenset({"name", "args", "id"}),
    "function_response": frozenset({"name", "response", "id", "parts"}),
    "executable_code": frozenset({"code", "language", "id"}),
    "code_execution_result": frozenset({"outcome", "output", "id"}),
    "tool_call": frozenset({"id", "tool_type", "args"}),
    "tool_response": frozenset({"id", "tool_type", "response"}),
    _INLINE_DATA_FIELD: frozenset({"data", "mime_type"}),
    _FILE_DATA_FIELD: frozenset({"file_uri", "mime_type"}),
}
_PART_CONTENT_FIELDS = frozenset({"text", *_CONTENT_OBJECT_KEYS})
# Marks a text part as the model's reasoning.
_THOUGHT_FIELD = "thought"
# The video settings of a media part, such as its start and end offsets.
_VIDEO_METADATA_FIELD = "video_metadata"
# A request setting of a media part of a function response.
_FUNCTION_RESPONSE_PART_IGNORED_FIELDS = frozenset({"media_processing"})

_LLM_REQUEST_KEY = "gcp.vertex.agent.llm_request"
_FUNCTION_DECLARATIONS_KEY = "function_declarations"
# A declaration sets its parameters as JSON Schema in
# `parameters_json_schema`, or as a genai `types.Schema` dump in
# `parameters`.
_GENAI_SCHEMA_PARAMETERS_KEY = "parameters"
_JSON_SCHEMA_PARAMETERS_KEY = "parameters_json_schema"
_FUNCTION_DECLARATION_FIELDS = frozenset(
    {
        "name",
        "description",
        _GENAI_SCHEMA_PARAMETERS_KEY,
        _JSON_SCHEMA_PARAMETERS_KEY,
    }
)
# The type names of a genai `types.Schema` dump. Instrumentation 1.3 and ADK's
# legacy request content write such a dump as the parameters of a function
# whose declaration sets `parameters`, not `parameters_json_schema`. JSON
# Schema type names are lower-case.
_GENAI_SCHEMA_TYPES = frozenset(
    {"STRING", "NUMBER", "INTEGER", "BOOLEAN", "ARRAY", "OBJECT", "NULL"}
)
# The keys of a genai `types.Schema` dump that have the same name and meaning
# in JSON Schema.
_GENAI_SCHEMA_KEYS = frozenset(
    {"type", "description", "properties", "required", "items", "enum", "format"}
)


def _load_span_content(
    span: SpanRow, key: str, read_payload: PayloadReader
) -> Any | None:
    """Loads the decoded JSON value of one content key of a span.

    Reads the span attribute `key` or loads the object linked by `<key>_ref`.
    The attribute is decoded only when the span has no link. For the tool
    definitions, the link wins when the span has both.

    Args:
        span: The `generate_content` span.
        key: The attribute key that holds the content.
        read_payload: Reads the object at a URI.

    Returns:
        The decoded value, or None when the span has no link and the attribute
        is absent or holds JSON `null`. For a linked JSON Lines object, returns
        the list of its line objects.

    Raises:
        TrajectoryNotConvertible: The span has no link and the attribute
            value is malformed; the link is not a string; the span has both
            the attribute and the link for a key other than the tool
            definitions; the object cannot be read; or the object is not
            non-empty UTF-8 JSON Lines of objects with 0-based `index` fields
            matching line order.
    """
    ref_key = f"{key}{_REF_SUFFIX}"
    uri = extract_str_attribute(span, ref_key)
    if uri is None:
        return extract_json_attribute(span, key)
    # A truncated attribute next to a link must report content in both places,
    # not invalid JSON, so the check runs before any decoding. The
    # instrumentation writes `gen_ai.tool.definitions` next to its link, and
    # omits function parameters unless span content capture is enabled. Use
    # the linked object, which always holds the full definitions.
    if key in span.attributes and key != _TOOL_DEFINITIONS_KEY:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the span has both the attribute {key!r}"
            f" and the link {ref_key!r}; the converter does not support"
            f" content in both places"
        )
    where = (
        f"span {span.span_id!r}: the object {uri!r} of the attribute"
        f" {ref_key!r}"
    )
    payload = read_payload(uri)
    if payload is None:
        raise TrajectoryNotConvertible(
            f"{where} cannot be read, so its content is lost"
        )
    try:
        text = payload.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise TrajectoryNotConvertible(
            f"{where} is not UTF-8 text: {exc}"
        ) from exc
    if not text.strip("\n"):
        raise TrajectoryNotConvertible(f"{where} holds no line")
    # `splitlines()` also splits at characters such as U+2028, which JSON text
    # can hold unescaped.
    lines = text.split("\n")
    if lines[-1] == "":
        lines.pop()
    objects: list[Any] = []
    for number, line in enumerate(lines, start=1):
        try:
            decoded = json.loads(line)
        except json.JSONDecodeError as exc:
            raise TrajectoryNotConvertible(
                f"{where}: line {number} is not valid JSON: {exc}"
            ) from exc
        # Reject the upload hook's `json` format, which writes a single JSON
        # list, not JSON Lines.
        if not isinstance(decoded, dict):
            raise TrajectoryNotConvertible(
                f"{where}: line {number} is not a JSON object"
            )
        # The upload hook numbers lines from 0; a mismatch indicates
        # out-of-order or missing lines.
        if decoded.get("index") != number - 1:
            raise TrajectoryNotConvertible(
                f"{where}: line {number} has the index"
                f" {decoded.get('index')!r}, but its index must be"
                f" {number - 1}"
            )
        objects.append(decoded)
    return objects


def _check_server_tool_parts_are_paired(
    parts: Sequence[Part], span: SpanRow
) -> None:
    """Checks that the server tool parts of a message come in pairs.

    Each call part must be directly followed by the response part with the
    same name and call id, and each response part must directly follow such a
    call part. Otherwise a call or a result would be lost or mismatched.

    Args:
        parts: The parts of one message, in order.
        span: The span that holds the message, for error messages.

    Raises:
        TrajectoryNotConvertible: A server tool part breaks the pairing.
    """
    unpaired = TrajectoryNotConvertible(
        f"span {span.span_id!r}: a server tool call part must be directly"
        f" followed by the response part with the same name and id, and a"
        f" server tool response part must directly follow its call part; the"
        f" converter does not support it"
    )
    unanswered_call: ServerToolCallPart | None = None
    for part in parts:
        if unanswered_call is not None:
            if not (
                isinstance(part, ServerToolResponsePart)
                and (part.name, part.call_id)
                == (unanswered_call.name, unanswered_call.call_id)
            ):
                raise unpaired
            unanswered_call = None
        elif isinstance(part, ServerToolResponsePart):
            raise unpaired
        elif isinstance(part, ServerToolCallPart):
            unanswered_call = part
    if unanswered_call is not None:
        raise unpaired


def _extract_server_tool_payload(
    details: Mapping[str, Any], payload_key: str, malformed_message: str
) -> Any:
    """Extracts the payload of an OpenTelemetry server tool part.

    The payload is the arguments of a call or the response of a response.

    Args:
        details: The `server_tool_call` or `server_tool_call_response` object.
        payload_key: `arguments` for a call, `response` for a response.
        malformed_message: The error message for a malformed part.

    Returns:
        The value of `payload_key` when `details` has that key, which then
        may hold only `type` next to it; otherwise every key of `details`
        except `type`.

    Raises:
        TrajectoryNotConvertible: `details` has `payload_key` and another key
            than `type`.
    """
    if payload_key not in details:
        return {key: value for key, value in details.items() if key != "type"}
    if set(details) - {"type", payload_key}:
        raise TrajectoryNotConvertible(malformed_message)
    return details[payload_key]


def parse_otel_messages(value: Any, span: SpanRow) -> tuple[Message, ...]:
    """Parses messages in the OpenTelemetry GenAI message format.

    Text, reasoning, function call and function response parts map to their
    records. A `blob` part and a `uri` part map to media records of any media
    type; the writer decides how ATIF holds each type. A `blob` part holds its
    base64 data in exactly one of `content` (instrumentation 1.3) and `data`
    (instrumentation 0.7). A `file_data` part, which instrumentation 0.7 writes
    for a URI, maps like a `uri` part.

    A `server_tool_call` part maps to a `ServerToolCallPart`: its `name` is
    the part name, and its arguments are the `arguments` of the
    `server_tool_call` object when it has that key (the object may then hold
    only `type` and `arguments`), otherwise every key except `type`. A
    `server_tool_call_response` part maps to a `ServerToolResponsePart`: its
    name is the `type` of the `server_tool_call_response` object, and its
    response is the `response` of that object when it has that key (the
    object may then hold only `type` and `response`), otherwise every key
    except `type`.

    Args:
        value: The decoded JSON list of messages.
        span: The span that holds the messages, for error messages.

    Returns:
        The messages, in order.

    Raises:
        TrajectoryNotConvertible: The value is not a list of messages; a
            message has a role or a part type that the converter does not
            support; a part is malformed; or the server tool parts of a
            message are not paired (see `_check_server_tool_parts_are_paired`).
    """
    if not isinstance(value, list):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: messages must be a JSON list,"
            f" got {type(value).__name__}"
        )
    messages: list[Message] = []
    for entry in value:
        if not isinstance(entry, Mapping) or not isinstance(
            entry.get("parts"), list
        ):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: a message must be a JSON object with"
                f" a list of parts"
            )
        raw_role = entry.get("role")
        role = _ROLES.get(raw_role) if isinstance(raw_role, str) else None
        if role is None:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: message role {entry.get('role')!r}"
                f" is not supported"
            )
        parts: list[Part] = []
        for part in entry["parts"]:
            if not isinstance(part, Mapping):
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: a message part must be a JSON"
                    f" object"
                )
            part_type = part.get("type")
            malformed_part_message = (
                f"span {span.span_id!r}: message part of type {part_type!r}"
                f" is malformed"
            )
            if part_type in ("text", "reasoning"):
                text = part.get("content")
                if not isinstance(text, str):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    TextPart(text=text)
                    if part_type == "text"
                    else ReasoningPart(text=text)
                )
            elif part_type in ("blob", "uri", "file_data"):
                # `mime_type` already identifies the modality, so ignore `modality`.
                mime_type = part.get("mime_type")
                if part_type != "blob":
                    media_value = part.get("uri")
                elif ("content" in part) == ("data" in part):
                    media_value = None
                else:
                    media_value = part[
                        "content" if "content" in part else "data"
                    ]
                if not isinstance(mime_type, str) or not isinstance(
                    media_value, str
                ):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    BlobPart(mime_type=mime_type, data=media_value)
                    if part_type == "blob"
                    else UriPart(mime_type=mime_type, uri=media_value)
                )
            elif part_type == "tool_call":
                name = part.get("name")
                call_id = part.get("id")
                # Parameterless function calls carry JSON null for arguments.
                arguments = part.get("arguments")
                if arguments is None:
                    arguments = {}
                if (
                    not isinstance(name, str)
                    or not isinstance(arguments, Mapping)
                    or not isinstance(call_id, str | None)
                ):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    ToolCallPart(
                        name=name, arguments=arguments, call_id=call_id
                    )
                )
            elif part_type == "tool_call_response":
                call_id = part.get("id")
                if not isinstance(call_id, str | None):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    ToolResponsePart(
                        call_id=call_id, response=part.get("response")
                    )
                )
            elif part_type == "server_tool_call":
                call_id = part.get("id")
                name = part.get("name")
                details = part.get("server_tool_call")
                if (
                    not isinstance(call_id, str | None)
                    or not isinstance(name, str)
                    or not isinstance(details, Mapping)
                    or not isinstance(details.get("type"), str)
                ):
                    raise TrajectoryNotConvertible(malformed_part_message)
                arguments = _extract_server_tool_payload(
                    details, "arguments", malformed_part_message
                )
                if not isinstance(arguments, Mapping):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    ServerToolCallPart(
                        name=name, arguments=arguments, call_id=call_id
                    )
                )
            elif part_type == "server_tool_call_response":
                call_id = part.get("id")
                details = part.get("server_tool_call_response")
                if (
                    not isinstance(call_id, str | None)
                    or not isinstance(details, Mapping)
                    or not isinstance(details.get("type"), str)
                ):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    ServerToolResponsePart(
                        name=details["type"],
                        call_id=call_id,
                        response=_extract_server_tool_payload(
                            details, "response", malformed_part_message
                        ),
                    )
                )
            else:
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: message part type {part_type!r}"
                    f" is not supported"
                )
        _check_server_tool_parts_are_paired(parts, span)
        messages.append(Message(role=role, parts=tuple(parts)))
    return tuple(messages)


def parse_genai_contents(value: Any, span: SpanRow) -> tuple[Message, ...]:
    """Parses messages in the Gemini SDK `Content` format.

    A part field set to null or false is unset; `thought` is the only boolean
    field of a `Part`, so it is set only when true. Each part must set one
    content field: `text`, `inline_data`, `file_data`, `function_call`,
    `function_response`, `executable_code`, `code_execution_result`,
    `tool_call`, or `tool_response`. A `text` part with `thought` set to true
    is the model's reasoning. `inline_data` and `file_data` map to media
    records (`_parse_genai_media`); a media part may also set
    `video_metadata`, whose set fields the media record keeps. The media
    parts of a `function_response`, in its `parts`, map to the `media` of
    the function response. The fields `thought_signature`, `part_metadata`,
    `media_resolution` and `media_processing` are ignored because ATIF has
    no field for them.

    The last four content fields hold server tool parts:

    - `executable_code` and `code_execution_result` map to the records of the
      tool `code_execution`, whose arguments and response are the set fields
      of the object except `id`.
    - `tool_call` and `tool_response` map to the records of the tool named
      by the lower-cased `tool_type`, with its `args` (empty when null) and
      its `response`.

    Args:
        value: The decoded JSON list of `Content` objects.
        span: The span that holds the messages, for error messages.

    Returns:
        The messages, in order.

    Raises:
        TrajectoryNotConvertible: The value is not a list of messages; a
            message has a role that the converter does not support; a
            part sets another field, sets no content field or more than one,
            sets `thought` to a value other than a boolean or with a content
            field other than `text`, sets `video_metadata` with a content
            field other than a media field, or holds a malformed content
            field (see also
            `_parse_genai_media` and `_parse_function_response_media`); or
            the server tool parts of a message are not paired (see
            `_check_server_tool_parts_are_paired`).
    """
    if not isinstance(value, list):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: messages must be a JSON list,"
            f" got {type(value).__name__}"
        )
    messages: list[Message] = []
    for entry in value:
        if not isinstance(entry, Mapping) or not isinstance(
            entry.get("parts"), list
        ):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: a message must be a JSON object with"
                f" a list of parts"
            )
        raw_role = entry.get("role")
        role = _GENAI_ROLES.get(raw_role) if isinstance(raw_role, str) else None
        if role is None:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: message role {entry.get('role')!r}"
                f" is not supported"
            )
        parts: list[Part] = []
        for part in entry["parts"]:
            if not isinstance(part, Mapping):
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: a message part must be a JSON"
                    f" object"
                )
            set_fields = [
                field
                for field, field_value in part.items()
                if field_value is not None
                and field_value is not False
                and field not in _IGNORED_PART_FIELDS
                and field != _VIDEO_METADATA_FIELD
            ]
            is_thought = _THOUGHT_FIELD in set_fields
            if is_thought:
                if part[_THOUGHT_FIELD] is not True:
                    raise TrajectoryNotConvertible(
                        f"span {span.span_id!r}: message part field"
                        f" {_THOUGHT_FIELD!r} is malformed: it must be a"
                        f" boolean, got {part[_THOUGHT_FIELD]!r}"
                    )
                set_fields.remove(_THOUGHT_FIELD)
            for field in set_fields:
                if field not in _PART_CONTENT_FIELDS:
                    raise TrajectoryNotConvertible(
                        f"span {span.span_id!r}: message part field"
                        f" {field!r} is not supported"
                    )
            if len(set_fields) != 1:
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: a message part must set exactly"
                    f" one of {sorted(_PART_CONTENT_FIELDS)}, got {set_fields}"
                )
            (field,) = set_fields
            content = part[field]
            malformed_part_message = (
                f"span {span.span_id!r}: message part field {field!r} is"
                f" malformed"
            )
            if is_thought and field != "text":
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: a message part sets"
                    f" {_THOUGHT_FIELD!r} with {field!r}; the converter supports"
                    f" {_THOUGHT_FIELD!r} only with 'text'"
                )
            video_metadata = part.get(_VIDEO_METADATA_FIELD)
            if video_metadata is not None and field not in _MEDIA_FIELDS:
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: a message part sets"
                    f" {_VIDEO_METADATA_FIELD!r} with {field!r}; the converter"
                    f" supports {_VIDEO_METADATA_FIELD!r} only with"
                    f" {sorted(_MEDIA_FIELDS)}"
                )
            if field == "text":
                if not isinstance(content, str):
                    raise TrajectoryNotConvertible(malformed_part_message)
                parts.append(
                    ReasoningPart(text=content)
                    if is_thought
                    else TextPart(text=content)
                )
                continue
            if field in _MEDIA_FIELDS:
                parts.append(
                    _parse_genai_media(field, content, video_metadata, span)
                )
                continue
            if not isinstance(content, Mapping):
                raise TrajectoryNotConvertible(malformed_part_message)
            for key, key_value in content.items():
                if (
                    key_value is not None
                    and key not in _CONTENT_OBJECT_KEYS[field]
                ):
                    raise TrajectoryNotConvertible(
                        f"span {span.span_id!r}: message part field"
                        f" '{field}.{key}' is not supported"
                    )
            call_id = content.get("id")
            name: Any
            payload: Any
            if field in ("executable_code", "code_execution_result"):
                name = CODE_EXECUTION_TOOL_NAME
                # The code and its result are the set fields except `id`.
                payload = {
                    key: key_value
                    for key, key_value in content.items()
                    if key_value is not None and key != "id"
                }
            else:
                name = content.get(
                    "tool_type" if field.startswith("tool_") else "name"
                )
                if field in ("function_call", "tool_call"):
                    # Parameterless calls carry JSON null for arguments.
                    payload = content.get("args")
                    if payload is None:
                        payload = {}
                else:
                    payload = content.get("response")
            is_call = field in ("function_call", "tool_call", "executable_code")
            if (
                not isinstance(call_id, str | None)
                or not isinstance(name, str)
                or (is_call and not isinstance(payload, Mapping))
            ):
                raise TrajectoryNotConvertible(malformed_part_message)
            if field.startswith("tool_"):
                name = name.lower()
            if field.startswith("function_"):
                parts.append(
                    ToolCallPart(name=name, arguments=payload, call_id=call_id)
                    if is_call
                    else ToolResponsePart(
                        call_id=call_id,
                        response=payload,
                        media=_parse_function_response_media(
                            content.get("parts"), span
                        ),
                    )
                )
            else:
                parts.append(
                    ServerToolCallPart(
                        name=name, arguments=payload, call_id=call_id
                    )
                    if is_call
                    else ServerToolResponsePart(
                        name=name, call_id=call_id, response=payload
                    )
                )
        _check_server_tool_parts_are_paired(parts, span)
        messages.append(Message(role=role, parts=tuple(parts)))
    return tuple(messages)


def _parse_genai_media(
    field: str,
    content: Any,
    video_metadata: Any,
    span: SpanRow,
    path: str | None = None,
) -> MediaPart:
    """Parses the media object of a Gemini SDK `Part` or `FunctionResponsePart`.

    The Gemini SDK serializes `inline_data` bytes as URL-safe base64, and the
    log rows drop the padding. Because `BlobPart.data` holds standard padded
    base64 for `data:` URLs, the bytes are re-encoded. `file_data` holds a
    URI.

    Args:
        field: `inline_data` or `file_data`.
        content: The value of the field.
        video_metadata: The `video_metadata` of the part, a Gemini SDK
            `VideoMetadata` object; None when the part sets none.
        span: The span that holds the message, for error messages.
        path: The path of the field, for error messages, such as
            `function_response.parts.inline_data`; None for `field` itself.

    Returns:
        A `BlobPart` for `inline_data`, a `UriPart` for `file_data`, with the
        set fields of `video_metadata`, or None as `video_metadata` when it
        sets no field.

    Raises:
        TrajectoryNotConvertible: The content or `video_metadata` is not an
            object; the content sets a key other than the media type and the
            data or URI, such as `display_name`, which ATIF has no field for;
            its media type, data or URI is not a string; or its data is not
            base64.
    """
    path = path or field
    malformed_message = (
        f"span {span.span_id!r}: message part field {path!r} is malformed"
    )
    if not isinstance(content, Mapping):
        raise TrajectoryNotConvertible(malformed_message)
    if not isinstance(video_metadata, Mapping | None):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: message part field"
            f" {_VIDEO_METADATA_FIELD!r} is malformed"
        )
    if video_metadata is not None:
        # The Gemini SDK dumps an empty `VideoMetadata` with every field null.
        video_metadata = {
            key: key_value
            for key, key_value in video_metadata.items()
            if key_value is not None
        } or None
    for key, key_value in content.items():
        if key_value is not None and key not in _CONTENT_OBJECT_KEYS[field]:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: message part field '{path}.{key}' is"
                f" not supported"
            )
    mime_type = content.get("mime_type")
    media_value = content.get(
        "data" if field == _INLINE_DATA_FIELD else "file_uri"
    )
    if not isinstance(mime_type, str) or not isinstance(media_value, str):
        raise TrajectoryNotConvertible(malformed_message)
    if field == _FILE_DATA_FIELD:
        return UriPart(
            mime_type=mime_type, uri=media_value, video_metadata=video_metadata
        )
    try:
        data = base64.b64decode(
            media_value + "=" * (-len(media_value) % 4),
            altchars=b"-_",
            validate=True,
        )
    # `binascii.Error` for bad base64, plain `ValueError` for non-ASCII text.
    except ValueError as exc:
        raise TrajectoryNotConvertible(
            f"{malformed_message}: its data is not base64: {exc}"
        ) from exc
    return BlobPart(
        mime_type=mime_type,
        data=base64.b64encode(data).decode("ascii"),
        video_metadata=video_metadata,
    )


def _parse_function_response_media(
    value: Any, span: SpanRow
) -> tuple[MediaPart, ...]:
    """Parses the `parts` of a Gemini SDK `FunctionResponse`.

    Each `FunctionResponsePart` holds media returned alongside the function
    response, such as an image. Its `media_processing` field is a request
    setting without an ATIF field, so it is ignored.

    Args:
        value: The `parts` value: null or a list of `FunctionResponsePart`
            objects.
        span: The span that holds the message, for error messages.

    Returns:
        The media parts, in order; empty when `value` is null.

    Raises:
        TrajectoryNotConvertible: The value is not a list of objects; a part
            does not set exactly one of `inline_data` and `file_data`, or
            sets another field; or a media object is malformed (see
            `_parse_genai_media`).
    """
    if value is None:
        return ()
    path = "function_response.parts"
    if not isinstance(value, list) or not all(
        isinstance(part, Mapping) for part in value
    ):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: message part field {path!r} is malformed"
        )
    media: list[MediaPart] = []
    for part in value:
        set_fields = [
            field
            for field, field_value in part.items()
            if field_value is not None
            and field not in _FUNCTION_RESPONSE_PART_IGNORED_FIELDS
        ]
        if len(set_fields) != 1 or set_fields[0] not in _MEDIA_FIELDS:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: a part of {path!r} must set exactly"
                f" one of {sorted(_MEDIA_FIELDS)}, got {set_fields}"
            )
        (field,) = set_fields
        media.append(
            _parse_genai_media(
                field, part[field], None, span, path=f"{path}.{field}"
            )
        )
    return tuple(media)


def has_messages(span: SpanRow, log_rows: Sequence[LogRow]) -> bool:
    """Checks whether a model call span records any of its messages.

    Args:
        span: The `generate_content` span.
        log_rows: The log rows of the span, in any order.

    Returns:
        True when the span has the input messages or the output messages, as
        an attribute or as a link, or when a `gen_ai.user.message` or
        `gen_ai.choice` log row holds a message object. A row whose content
        is `"<elided>"` holds no message. The messages are not parsed.
    """
    return any(
        key in span.attributes
        for key in (
            _INPUT_MESSAGES_KEY,
            _OUTPUT_MESSAGES_KEY,
            f"{_INPUT_MESSAGES_KEY}{_REF_SUFFIX}",
            f"{_OUTPUT_MESSAGES_KEY}{_REF_SUFFIX}",
        )
    ) or any(
        row.event_name in (_USER_MESSAGE_EVENT, _CHOICE_EVENT)
        and isinstance(row.body, Mapping)
        and isinstance(row.body.get("content"), Mapping)
        for row in log_rows
    )


def _list_message_rows(
    span: SpanRow, key: str, log_rows: Sequence[LogRow], event_name: str
) -> list[LogRow]:
    """Lists the log rows of one message event and checks their bodies.

    Args:
        span: The `generate_content` span.
        key: The attribute key that holds the same content on the span.
        log_rows: The log rows of the span, in any order.
        event_name: The event name of the rows to list.

    Returns:
        The rows with `event_name`, in the order of `log_rows`.

    Raises:
        TrajectoryNotConvertible: The span has rows with `event_name` and
            also the attribute `key` or its link; or the body of a listed row
            is not a JSON object.
    """
    rows = [row for row in log_rows if row.event_name == event_name]
    if not rows:
        return rows
    for span_key in (key, f"{key}{_REF_SUFFIX}"):
        if span_key in span.attributes:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the span has the attribute"
                f" {span_key!r} and {event_name!r} log rows; the converter"
                f" does not support content in both places"
            )
    for row in rows:
        if not isinstance(row.body, Mapping):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the body of a {event_name!r} log row"
                f" must be a JSON object"
            )
    return rows


def _extract_message_content(row: LogRow, span: SpanRow) -> Mapping[str, Any]:
    """Extracts the message object of a message log row.

    Args:
        row: A `gen_ai.user.message` or `gen_ai.choice` row whose body is a
            JSON object.
        span: The `generate_content` span, for error messages.

    Returns:
        The `content` of the body, a Gemini SDK `Content` object.

    Raises:
        TrajectoryNotConvertible: The content is not a JSON object, for
            example `"<elided>"` when content capture is off.
    """
    content = row.body.get("content")
    if not isinstance(content, Mapping):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the content of a {row.event_name!r} log"
            f" row must be a JSON object, got {type(content).__name__}"
        )
    return content


def extract_input_messages(
    span: SpanRow, log_rows: Sequence[LogRow], read_payload: PayloadReader
) -> tuple[Message, ...] | None:
    """Extracts the messages that a model call sent to the model.

    Reads the span attribute or its link; otherwise the `gen_ai.user.message`
    log rows of the span, one per message, in time order.

    Args:
        span: The `generate_content` span.
        log_rows: The log rows of the span, in any order.
        read_payload: Reads the object that a link attribute names.

    Returns:
        The input messages, in order; None when the span records them neither
        on the span nor in log rows.

    Raises:
        TrajectoryNotConvertible: The content cannot be loaded (see
            `_load_span_content`), is in both places, is malformed, or holds a
            role or part that the converter does not support; or two rows
            have the same time, so their order is lost.
    """
    rows = _list_message_rows(
        span, _INPUT_MESSAGES_KEY, log_rows, _USER_MESSAGE_EVENT
    )
    if not rows:
        value = _load_span_content(span, _INPUT_MESSAGES_KEY, read_payload)
        if value is None:
            return None
        return parse_otel_messages(value, span)
    times = [row.time_unix_nano for row in rows]
    if len(set(times)) != len(times):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: two {_USER_MESSAGE_EVENT!r} log rows have"
            f" the same time, so the order of the input messages is lost"
        )
    rows.sort(key=lambda row: row.time_unix_nano)
    return parse_genai_contents(
        [_extract_message_content(row, span) for row in rows], span
    )


def extract_output_message(
    span: SpanRow, log_rows: Sequence[LogRow], read_payload: PayloadReader
) -> tuple[Message | None, str | None] | None:
    """Extracts the model's output message and its finish reason from a span.

    The attribute holds one message per candidate, and the log rows hold one
    `gen_ai.choice` row per candidate. Only the first candidate is read
    because ADK ignores the rest. A blocked response, such as one with the
    finish reason `SAFETY`, has a first candidate without content: its
    `gen_ai.choice` row has no `content` key or a null `content`.

    Args:
        span: The `generate_content` span.
        log_rows: The log rows of the span, in any order.
        read_payload: Reads the object that a link attribute names.

    Returns:
        The first candidate's message and its raw `finish_reason`, or None as
        the finish reason when the candidate has none. The message is None
        when the first candidate's row has no content. None when the span
        records output messages neither on the span nor in log rows.

    Raises:
        TrajectoryNotConvertible: The content cannot be loaded (see
            `_load_span_content`); it is in both places; the attribute is not
            a non-empty list; a `gen_ai.choice` row has no integer index;
            not exactly one row has the index 0; the content of that row is
            neither absent, null nor a message object; or the first message
            is malformed, holds an unsupported role or part, or has a finish
            reason that is not a string.
    """
    rows = _list_message_rows(
        span, _OUTPUT_MESSAGES_KEY, log_rows, _CHOICE_EVENT
    )
    message: Message | None
    if not rows:
        value = _load_span_content(span, _OUTPUT_MESSAGES_KEY, read_payload)
        if value is None:
            return None
        if not isinstance(value, list) or not value:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: attribute {_OUTPUT_MESSAGES_KEY!r}"
                f" must be a non-empty JSON list"
            )
        message = parse_otel_messages(value[:1], span)[0]
        first_candidate = value[0]
    else:
        for row in rows:
            index = row.body.get("index")
            if not isinstance(index, int) or isinstance(index, bool):
                raise TrajectoryNotConvertible(
                    f"span {span.span_id!r}: a {_CHOICE_EVENT!r} log row must"
                    f" have an integer index, got {index!r}"
                )
        first_candidate_rows = [row for row in rows if row.body["index"] == 0]
        if len(first_candidate_rows) != 1:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: {len(first_candidate_rows)}"
                f" {_CHOICE_EVENT!r} log rows have the index 0; the converter"
                f" needs exactly one"
            )
        first_candidate = first_candidate_rows[0].body
        message = (
            None
            if first_candidate.get("content") is None
            else parse_genai_contents(
                [_extract_message_content(first_candidate_rows[0], span)], span
            )[0]
        )
    finish_reason = first_candidate.get("finish_reason")
    if not isinstance(finish_reason, str | None):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the finish reason of the first output"
            f" message must be a string"
        )
    return message, finish_reason


def extract_system_instructions(
    span: SpanRow, log_rows: Sequence[LogRow], read_payload: PayloadReader
) -> str | None:
    """Extracts the system instructions of a model call.

    Reads the span attribute or its link; otherwise the one
    `gen_ai.system.message` log row of the span.

    Args:
        span: The `generate_content` span.
        log_rows: The log rows of the span, in any order.
        read_payload: Reads the object that a link attribute names.

    Returns:
        The content of the text parts of the attribute, joined with a blank
        line, or the text of the log row; None when the span records no
        system instructions.

    Raises:
        TrajectoryNotConvertible: The content cannot be loaded (see
            `_load_span_content`); it is in both places; the attribute is not
            a list of text parts; the span has more than one system message
            row; or the content of the row is neither a string nor null, or
            is `"<elided>"`.
    """
    rows = _list_message_rows(
        span, _SYSTEM_INSTRUCTIONS_KEY, log_rows, _SYSTEM_MESSAGE_EVENT
    )
    if rows:
        if len(rows) > 1:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the span has {len(rows)}"
                f" {_SYSTEM_MESSAGE_EVENT!r} log rows; the converter supports"
                f" one"
            )
        content = rows[0].body.get("content")
        if content == _ELIDED_CONTENT:
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the content of a"
                f" {_SYSTEM_MESSAGE_EVENT!r} log row is {_ELIDED_CONTENT!r};"
                f" the instrumentation captured no content"
            )
        if not isinstance(content, str | None):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the content of a"
                f" {_SYSTEM_MESSAGE_EVENT!r} log row must be a string,"
                f" got {type(content).__name__}"
            )
        return content
    value = _load_span_content(span, _SYSTEM_INSTRUCTIONS_KEY, read_payload)
    if value is None:
        return None
    if not isinstance(value, list):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {_SYSTEM_INSTRUCTIONS_KEY!r}"
            f" must be a JSON list"
        )
    if not value:
        return None
    texts: list[str] = []
    for part in value:
        part_type = part.get("type") if isinstance(part, Mapping) else None
        if not isinstance(part, Mapping) or part_type != "text":
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: system instruction part type"
                f" {part_type!r} is not supported"
            )
        if not isinstance(part.get("content"), str):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: a system instruction text part has no"
                f" text content"
            )
        texts.append(part["content"])
    return "\n\n".join(texts)


def extract_tool_definitions(
    span: SpanRow, call_llm_span: SpanRow | None, read_payload: PayloadReader
) -> tuple[ToolDefinition, ...] | None:
    """Extracts the tools that a model call offered to the model.

    Reads the span attribute or its link; otherwise the `config.tools` of
    ADK's legacy request content on the enclosing `call_llm` span. An entry
    whose `type` is not `function` is a built-in tool, such as `google_search`.
    In the span attribute or its link, function parameters whose top-level
    `type` is a genai type name, such as `OBJECT`, are a genai `types.Schema`
    dump, which is converted to JSON Schema (`_genai_schema_to_json_schema`).
    The legacy request content marks such a dump by its declaration field
    (see `_extract_tool_definitions_of_llm_request`).

    Args:
        span: The `generate_content` span.
        call_llm_span: ADK's `call_llm` span that encloses `span`; None when
            the model call has none.
        read_payload: Reads the object that a link attribute names.

    Returns:
        The tool definitions, in order; None when neither span records them.

    Raises:
        TrajectoryNotConvertible: The content cannot be loaded (see
            `_load_span_content`); it is not a list of tool definitions; an
            entry has a type that is not a string or a malformed field, or is
            a built-in tool with a description or parameters; a genai
            `types.Schema` dump cannot be converted (see
            `_genai_schema_to_json_schema`); or the legacy request is invalid
            (see `_extract_tool_definitions_of_llm_request`).
    """
    value = _load_span_content(span, _TOOL_DEFINITIONS_KEY, read_payload)
    if value is None:
        if call_llm_span is None:
            return None
        return _extract_tool_definitions_of_llm_request(call_llm_span)
    if not isinstance(value, list):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: attribute {_TOOL_DEFINITIONS_KEY!r} must"
            f" be a JSON list"
        )
    definitions: list[ToolDefinition] = []
    for entry in value:
        entry_type = entry.get("type") if isinstance(entry, Mapping) else None
        if not isinstance(entry, Mapping) or not isinstance(entry_type, str):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: tool definition type {entry_type!r}"
                f" is not supported"
            )
        name = entry.get("name")
        description = entry.get("description")
        parameters = entry.get("parameters")
        if (
            not isinstance(name, str)
            or not isinstance(description, str | None)
            or not isinstance(parameters, Mapping | None)
        ):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: tool definition {name!r} is malformed"
            )
        if entry_type != FUNCTION_TOOL_TYPE and (
            description is not None or parameters is not None
        ):
            raise TrajectoryNotConvertible(
                f"span {span.span_id!r}: the built-in tool definition {name!r}"
                f" sets a description or parameters; the converter does not"
                f" support them"
            )
        if parameters is not None:
            parameters_type = parameters.get("type")
            if isinstance(parameters_type, str) and (
                parameters_type in _GENAI_SCHEMA_TYPES
            ):
                parameters = _genai_schema_to_json_schema(
                    parameters, span, name
                )
        definitions.append(
            ToolDefinition(
                name=name,
                tool_type=entry_type,
                description=description,
                parameters=parameters,
            )
        )
    return tuple(definitions)


def _genai_schema_to_json_schema(
    schema: Mapping[str, Any], span: SpanRow, tool_name: str
) -> dict[str, Any]:
    """Converts a genai `types.Schema` dump to JSON Schema.

    The type names become lower-case, in the schema and in the schemas of its
    properties and items. Every other supported key has the same meaning in
    JSON Schema and keeps its value.

    Args:
        schema: The genai `types.Schema` dump, or the dump of one of its
            properties or items.
        span: The span that holds the tool definition, for error messages.
        tool_name: The name of the tool, for error messages.

    Returns:
        The JSON Schema, with the keys in the order of `schema`.

    Raises:
        TrajectoryNotConvertible: The schema or a nested schema has a key
            outside `_GENAI_SCHEMA_KEYS`, which JSON Schema names or defines
            differently; its type is not a genai type name; or its properties
            or items are not schemas.
    """
    unsupported_keys = sorted(set(schema) - _GENAI_SCHEMA_KEYS)
    if unsupported_keys:
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the parameters of the tool"
            f" {tool_name!r} are a genai Schema with the keys"
            f" {unsupported_keys}; the converter supports the keys"
            f" {sorted(_GENAI_SCHEMA_KEYS)}"
        )
    schema_type = schema.get("type")
    if not isinstance(schema_type, str) or (
        schema_type not in _GENAI_SCHEMA_TYPES
    ):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the parameters of the tool"
            f" {tool_name!r} are a genai Schema with the type"
            f" {schema_type!r}; the converter supports the types"
            f" {sorted(_GENAI_SCHEMA_TYPES)}"
        )
    properties = schema.get("properties", {})
    items = schema.get("items", {})
    if not (
        isinstance(properties, Mapping)
        and all(isinstance(value, Mapping) for value in properties.values())
        and isinstance(items, Mapping)
    ):
        raise TrajectoryNotConvertible(
            f"span {span.span_id!r}: the parameters of the tool"
            f" {tool_name!r} are a genai Schema whose properties or items are"
            f" not schemas"
        )
    json_schema = {**schema, "type": schema_type.lower()}
    if "properties" in schema:
        json_schema["properties"] = {
            key: _genai_schema_to_json_schema(value, span, tool_name)
            for key, value in properties.items()
        }
    if "items" in schema:
        json_schema["items"] = _genai_schema_to_json_schema(
            items, span, tool_name
        )
    return json_schema


def _build_schema_without_null_fields(value: Any) -> Any:
    """Builds a copy of a genai `types.Schema` dump without its null fields.

    The Gemini SDK dumps every unset field of a `Schema` as null, at every
    level, and `_genai_schema_to_json_schema` rejects any key that JSON
    Schema does not share.

    Args:
        value: The dump, or a value inside it.

    Returns:
        The value with all null-valued object entries removed recursively.
    """
    if isinstance(value, Mapping):
        return {
            key: _build_schema_without_null_fields(key_value)
            for key, key_value in value.items()
            if key_value is not None
        }
    if isinstance(value, list):
        return [_build_schema_without_null_fields(item) for item in value]
    return value


def _extract_tool_definitions_of_llm_request(
    call_llm_span: SpanRow,
) -> tuple[ToolDefinition, ...] | None:
    """Extracts the tool definitions of ADK's legacy request content.

    The request holds Gemini SDK `Tool` objects. A tool sets one field, with
    null values for the others: either `function_declarations`, such as
    `{"function_declarations": [{"name": ..., "parameters_json_schema": ...}]}`,
    or a built-in tool whose value is an object without settings, such as
    `{"google_search": {}}`. The built-in tool's field name is its name and its
    type. A declaration sets its parameters in `parameters_json_schema` as
    JSON Schema, or in `parameters` as a genai `types.Schema` dump whose
    unset fields are null, such as
    `{"type": "OBJECT", "properties": {...}, "default": null}`. The dump
    without its null fields is converted to JSON Schema
    (`_genai_schema_to_json_schema`).

    Args:
        call_llm_span: ADK's `call_llm` span.

    Returns:
        The function declarations and built-in tools of all tools, in order;
        None when the span holds no request content or the request offers no
        tools.

    Raises:
        TrajectoryNotConvertible: The request is malformed (see
            `extract_adk_content_attribute`); `config` is not an object or
            `config.tools` is not a list; a tool does not set exactly one
            field; a built-in tool has a setting; a declaration is malformed,
            sets both `parameters` and `parameters_json_schema`, or sets
            another field; or its `parameters` cannot be converted (see
            `_genai_schema_to_json_schema`).
    """
    request = extract_adk_content_attribute(call_llm_span, _LLM_REQUEST_KEY)
    if request is None:
        return None
    where = f"span {call_llm_span.span_id!r}: attribute {_LLM_REQUEST_KEY!r}"
    config = request.get("config")
    if config is None:
        return None
    if not isinstance(config, Mapping):
        raise TrajectoryNotConvertible(f"{where}: 'config' must be an object")
    tools = config.get("tools")
    if tools is None:
        return None
    if not isinstance(tools, list):
        raise TrajectoryNotConvertible(
            f"{where}: 'config.tools' must be a list"
        )
    definitions: list[ToolDefinition] = []
    for tool in tools:
        if not isinstance(tool, Mapping):
            raise TrajectoryNotConvertible(
                f"{where}: a tool must be a JSON object"
            )
        set_fields = [key for key, value in tool.items() if value is not None]
        if len(set_fields) != 1:
            raise TrajectoryNotConvertible(
                f"{where}: a tool must set exactly one field, got"
                f" {set_fields}; the converter does not support it"
            )
        (tool_field,) = set_fields
        if tool_field != _FUNCTION_DECLARATIONS_KEY:
            setting = tool[tool_field]
            if not isinstance(setting, Mapping) or any(
                value is not None for value in setting.values()
            ):
                raise TrajectoryNotConvertible(
                    f"{where}: the built-in tool {tool_field!r} has a"
                    f" setting; the converter does not support it"
                )
            definitions.append(
                ToolDefinition(
                    name=tool_field,
                    tool_type=tool_field,
                    description=None,
                    parameters=None,
                )
            )
            continue
        declarations = tool[_FUNCTION_DECLARATIONS_KEY]
        if not isinstance(declarations, list):
            raise TrajectoryNotConvertible(
                f"{where}: a tool must have a list of function declarations"
            )
        for declaration in declarations:
            if not isinstance(declaration, Mapping):
                raise TrajectoryNotConvertible(
                    f"{where}: a function declaration must be a JSON object"
                )
            for key, key_value in declaration.items():
                if (
                    key_value is not None
                    and key not in _FUNCTION_DECLARATION_FIELDS
                ):
                    raise TrajectoryNotConvertible(
                        f"{where}: function declaration field {key!r} is not"
                        f" supported"
                    )
            name = declaration.get("name")
            description = declaration.get("description")
            parameters = declaration.get(_JSON_SCHEMA_PARAMETERS_KEY)
            genai_schema = declaration.get(_GENAI_SCHEMA_PARAMETERS_KEY)
            if (
                not isinstance(name, str)
                or not isinstance(description, str | None)
                or not isinstance(parameters, Mapping | None)
                or not isinstance(genai_schema, Mapping | None)
                or (parameters is not None and genai_schema is not None)
            ):
                raise TrajectoryNotConvertible(
                    f"{where}: function declaration {name!r} is malformed"
                )
            if genai_schema is not None:
                parameters = _genai_schema_to_json_schema(
                    _build_schema_without_null_fields(genai_schema),
                    call_llm_span,
                    name,
                )
            definitions.append(
                ToolDefinition(
                    name=name,
                    tool_type=FUNCTION_TOOL_TYPE,
                    description=description,
                    parameters=parameters,
                )
            )
    return tuple(definitions)
