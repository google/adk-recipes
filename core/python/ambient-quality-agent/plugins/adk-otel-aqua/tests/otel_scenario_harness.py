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

"""Compares converted scenario recordings with the expected ATIF documents.

Each scenario directory holds:

- `expected.atif.json`: one ATIF v1.8 document with every field that at
  least one recording supplies;
- `expected_by_recording.json`: for each recording name, either
  `{"fails_with": "<message substring>"}`, or
  `{"not_recorded": [<path>, ...], "overrides": {<path>: <value>}}`, which
  turns the scenario document into the document of that recording.

A path is dotted keys with `[n]` list indexes and `[*]` for every list item,
such as `steps[*].reasoning_effort` or `steps[4].observation.results[0]`.
Every path must match at least one field, so a stale entry fails the test.
Paths start at the root trajectory: `steps[*]` matches only the root's steps,
and an embedded trajectory needs its own prefix, such as
`subagent_trajectories[*].steps[*].model_name` or
`subagent_trajectories[5].subagent_trajectories[2].steps[0]`. The
`not_recorded` paths apply first, in file order, then the `overrides`, in file
order. So an index after a removed list item counts the items that remain, and
a specific override can follow a broad one to replace part of its matches.

The per-field tests compare each top-level key of a trajectory, each
`agent.<key>` and each `steps[i].<key>`, in the root trajectory and in every
embedded trajectory at any depth. A field of an embedded trajectory has the
path of that trajectory as prefix, such as
`subagent_trajectories[0].steps[1].message`.

Values that only the telemetry knows are placeholders of the form
`${<operation>[<name>]#<n>.<field>}`, resolved against the spans of the
recording. A string that is exactly one placeholder takes the resolved value
with its type. A string may also hold placeholders inside other text, such as
`call-${execute_tool#1.span_id}`; each one becomes the string form of its
value.

- `operation` is the span attribute `gen_ai.operation.name`, such as
  `invoke_agent`, `generate_content`, `execute_tool`, `invoke_workflow` or
  `invoke_node`.
- `[<name>]` is optional. It matches:
  - `gen_ai.tool.name` for `execute_tool`;
  - `gen_ai.workflow.name` for `invoke_workflow`;
  - for `invoke_node`, the span name after `invoke_node `, because ADK
    records a node's name only in the span name;
  - `gen_ai.agent.name` for every other operation.
- `n` counts the matching spans from 1, in start-time order.
- `field` is `span_id`, `start_time` (the ATIF timestamp form,
  `2026-01-01T00:00:00.002000Z`), `attr:<key>`, or
  `event:<event name>:<attribute key>` (the first event with that name).

For example, `${execute_tool[lookup_flight]#1.attr:gen_ai.tool.call.id}`.

A `message` that is one string holds the texts of every text part of the
message, joined with a blank line (`"\\n\\n"`). For example, a recording that
does not mark thought parts expects the thought text and the answer text of
one model reply as one message string.

The converter writes text parts, JPEG, PNG, GIF and WebP images, and audio of
the ATIF v1.8 audio types (such as WAV and MP3) as ATIF content parts. When a
message has any other part, such as a PDF, video or HEIC part, its `message`
is `""` and its `extra.aqua.message` lists every part in order: text, image
and audio parts as ATIF content parts, the other parts as
`{"type": "file", "source": {"media_type": ..., "path": ...}}`. A tool result
with such a part has no `content`, and its `extra.aqua.content` lists its parts
the same way. A content part has no field for video settings, so when the
recording keeps the `video_metadata` of a part, the step or result that holds
the part has it in `extra.video_metadata`, keyed by the 0-based index of the
part as a string, such as `{"4": {"fps": 2}}`.

A `tool_call_id`, and the `source_call_id` of its observation result, is the
`gen_ai.tool.call.id` of the tool's `execute_tool` span, or
`call-${execute_tool[<tool>]#<n>.span_id}` when that attribute is
`"<not specified>"`. ADK writes `"<not specified>"` when the tool raises, and
for a long-running call whose function returns None: these paths have no
function response event, so ADK does not record the call id. A call of a task
sub-agent tool has no `execute_tool` span, because the sub-agent run executes
the call; its id is `call-${invoke_agent[<sub-agent>]#<n>.span_id}`, the span
of that run. A function node run of a workflow is a step with one tool call,
whose id is `call-${invoke_node[<node>]#<n>.span_id}`, because ADK records no
call id for a node run. A server-side tool part, such as code execution,
keeps its own id when it has one. A call that has no `execute_tool` span and
no id of its own, such as a server-side tool part without an id, or a call
that never ran because the client stopped reading, has the id
`call-${generate_content[<agent>]#<n>.span_id}-<i>`, where `<i>` is the
0-based index of the part in the model's output message.
"""

from __future__ import annotations

import copy
import dataclasses
import enum
import json
import re
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any, Final, TypeAlias

from adk_otel_aqua import LogRow, SpanRow, TrajectoryTelemetry
from adk_otel_recorder.otel_spans_to_all_spans_bq_rows import format_timestamp

EXPECTED_DOCUMENT_NAME = "expected.atif.json"
EXPECTATIONS_NAME = "expected_by_recording.json"

_PLACEHOLDER_PATTERN = re.compile(
    r"\$\{(?P<operation>[a-z_]+)(?:\[(?P<name>[^\]]+)\])?"
    r"#(?P<index>[1-9][0-9]*)\.(?P<field>[^}]+)\}"
)
# One `${...}` token, or an unclosed `${` up to the end of the string, so
# that a malformed placeholder is reported rather than kept as text.
_PLACEHOLDER_TOKEN_PATTERN = re.compile(r"\$\{[^}]*(?:\}|\Z)")
_PATH_TOKEN_PATTERN = re.compile(r"\.?([^.\[\]]+)|\[([0-9]+|\*)\]")
_STEP_PATH_PATTERN = re.compile(
    r"(?:subagent_trajectories\[[0-9]+\]\.)*steps\[[0-9]+\]"
)
_MAX_RENDERED_VALUE_LENGTH = 200


class ScenarioHarnessError(Exception):
    """An expected document, expectation or placeholder is invalid."""


class Wildcard(enum.Enum):
    """The `[*]` path segment, which matches every item of a list."""

    ANY = "*"


PathSegment: TypeAlias = str | int | Wildcard


class _Missing:
    """The value of a field that a document does not have."""

    def __repr__(self) -> str:
        """Names the marker in difference reports.

        Returns:
            `<missing>`.
        """
        return "<missing>"


MISSING: Final = _Missing()


@dataclasses.dataclass(frozen=True)
class FieldDifference:
    """One field whose expected and actual values differ.

    Attributes:
        path: The concrete path of the field, such as `steps[2].message`.
        expected: The expected value, or `MISSING`.
        actual: The actual value, or `MISSING`.
    """

    path: str
    expected: Any
    actual: Any


def load_recorded_telemetry(path: Path) -> TrajectoryTelemetry:
    """Loads a recorded file as the converter input.

    Args:
        path: A file below `scenarios/<scenario>/recorded/`.

    Returns:
        The decoded spans and log rows, and a payload reader over the
        recorded payloads.
    """
    document = json.loads(path.read_text(encoding="utf-8"))
    payloads: dict[str, str] = document["payloads"]

    def read_payload(uri: str) -> bytes | None:
        """Reads one recorded payload.

        Args:
            uri: The URI that a `*_ref` attribute names.

        Returns:
            The payload as UTF-8 bytes, or None when it was not recorded.
        """
        payload = payloads.get(uri)
        return None if payload is None else payload.encode("utf-8")

    return TrajectoryTelemetry(
        spans=[SpanRow.from_dict(row) for row in document["spans"]],
        read_payload=read_payload,
        logs=[LogRow.from_log_entry(entry) for entry in document["logs"]],
    )


def load_scenario_json(scenario_dir: Path, name: str) -> dict[str, Any]:
    """Loads a JSON file of a scenario directory.

    Args:
        scenario_dir: The scenario directory.
        name: The file name, such as `EXPECTED_DOCUMENT_NAME` or
            `EXPECTATIONS_NAME`.

    Returns:
        The decoded JSON object.
    """
    return json.loads((scenario_dir / name).read_text(encoding="utf-8"))


def resolve_placeholders(value: Any, spans: Sequence[SpanRow]) -> Any:
    """Replaces every placeholder in a JSON value with its recorded value.

    Args:
        value: A JSON value, such as an expected document.
        spans: The spans of the recording.

    Returns:
        A copy of the value with every placeholder replaced. A string that
        is exactly one placeholder becomes the resolved value with its type;
        a placeholder inside other text becomes the value's string form.

    Raises:
        ScenarioHarnessError: A placeholder is malformed, matches no span,
            or names a field that the span does not have.
    """
    if isinstance(value, dict):
        return {k: resolve_placeholders(v, spans) for k, v in value.items()}
    if isinstance(value, list):
        return [resolve_placeholders(item, spans) for item in value]
    if not isinstance(value, str) or "${" not in value:
        return value
    if _PLACEHOLDER_TOKEN_PATTERN.fullmatch(value):
        return _resolve_placeholder(value, spans)
    return _PLACEHOLDER_TOKEN_PATTERN.sub(
        lambda match: str(_resolve_placeholder(match[0], spans)), value
    )


def _resolve_placeholder(placeholder: str, spans: Sequence[SpanRow]) -> Any:
    """Resolves one placeholder.

    Args:
        placeholder: The placeholder string.
        spans: The spans of the recording.

    Returns:
        The recorded value.

    Raises:
        ScenarioHarnessError: The placeholder is malformed, matches no span,
            or names a field that the span does not have.
    """
    match = _PLACEHOLDER_PATTERN.fullmatch(placeholder)
    if match is None:
        raise ScenarioHarnessError(f"Malformed placeholder {placeholder!r}")
    span = _select_span(
        match["operation"], match["name"], int(match["index"]), spans
    )
    field = match["field"]
    if field == "span_id":
        return span.span_id
    if field == "start_time":
        # ATIF timestamps use the form of the `_AllSpans` TIMESTAMP columns.
        return format_timestamp(span.start_time_unix_nano)
    kind, _, key = field.partition(":")
    if kind == "attr" and key:
        if key not in span.attributes:
            raise ScenarioHarnessError(
                f"{placeholder}: span {span.span_id} has no attribute {key!r}"
            )
        return span.attributes[key]
    if kind == "event" and ":" in key:
        event_name, _, attribute_key = key.partition(":")
        for event in span.events:
            if event.name == event_name and attribute_key in event.attributes:
                return event.attributes[attribute_key]
        raise ScenarioHarnessError(
            f"{placeholder}: span {span.span_id} has no {event_name!r} event"
            f" with attribute {attribute_key!r}"
        )
    raise ScenarioHarnessError(f"{placeholder}: unknown field {field!r}")


def _select_span(
    operation: str, name: str | None, index: int, spans: Sequence[SpanRow]
) -> SpanRow:
    """Selects the n-th span of an operation, optionally of one name.

    Args:
        operation: The `gen_ai.operation.name` to match.
        name: The agent, tool, workflow or node name to match, or None for
            any name.
        index: The 1-based position among the matching spans.
        spans: The spans of the recording.

    Returns:
        The selected span.

    Raises:
        ScenarioHarnessError: Fewer than `index` spans match.
    """
    matching = sorted(
        (
            span
            for span in spans
            if span.attributes.get("gen_ai.operation.name") == operation
            and (
                name is None
                or _extract_placeholder_name(span, operation) == name
            )
        ),
        key=lambda span: (span.start_time_unix_nano, span.span_id),
    )
    if index > len(matching):
        selector = operation + (f"[{name}]" if name else "")
        raise ScenarioHarnessError(
            f"{selector}#{index}: only {len(matching)} spans match"
        )
    return matching[index - 1]


def _extract_placeholder_name(span: SpanRow, operation: str) -> object:
    """Extracts the name that a placeholder's `[<name>]` matches.

    Args:
        span: A span of the operation.
        operation: The span's `gen_ai.operation.name`.

    Returns:
        The tool name of an `execute_tool` span, the workflow name of an
        `invoke_workflow` span, the node name of an `invoke_node` span, and
        the agent name of any other span. ADK records a node's name only in
        the span name, `invoke_node <name>`.
    """
    if operation == "execute_tool":
        return span.attributes.get("gen_ai.tool.name")
    if operation == "invoke_workflow":
        return span.attributes.get("gen_ai.workflow.name")
    if operation == "invoke_node":
        return span.name.removeprefix("invoke_node ")
    return span.attributes.get("gen_ai.agent.name")


def parse_path(path: str) -> list[PathSegment]:
    """Parses a field path.

    Args:
        path: Dotted keys with `[n]` and `[*]` list segments, such as
            `steps[*].metrics.extra`.

    Returns:
        One segment per key, index or wildcard.

    Raises:
        ScenarioHarnessError: The path is empty or malformed.
    """
    segments: list[PathSegment] = []
    position = 0
    while position < len(path):
        match = _PATH_TOKEN_PATTERN.match(path, position)
        if match is None:
            raise ScenarioHarnessError(f"Malformed path {path!r}")
        key, index = match.groups()
        # A key needs a leading dot, except as the first segment.
        if key is not None and match[0].startswith(".") == (position == 0):
            raise ScenarioHarnessError(f"Malformed path {path!r}")
        if key is not None:
            segments.append(key)
        elif index == Wildcard.ANY.value:
            segments.append(Wildcard.ANY)
        else:
            segments.append(int(index))
        position = match.end()
    if not segments:
        raise ScenarioHarnessError("Empty path")
    return segments


def _list_matching_chains(
    document: Any, segments: Sequence[PathSegment]
) -> list[list[tuple[Any, str | int]]]:
    """Lists the existing fields that a parsed path matches.

    Args:
        document: The JSON value to search.
        segments: The parsed path.

    Returns:
        For each matching field, the chain of `(container, key)` pairs from
        the document root down to the field.
    """
    chains: list[list[tuple[Any, str | int]]] = [[]]
    nodes: list[Any] = [document]
    for segment in segments:
        next_chains: list[list[tuple[Any, str | int]]] = []
        next_nodes: list[Any] = []
        for chain, node in zip(chains, nodes, strict=True):
            keys: list[str | int] = []
            if isinstance(segment, str) and isinstance(node, dict):
                keys = [segment] if segment in node else []
            elif isinstance(segment, int) and isinstance(node, list):
                keys = [segment] if 0 <= segment < len(node) else []
            elif segment is Wildcard.ANY and isinstance(node, list):
                keys = list(range(len(node)))
            for key in keys:
                next_chains.append([*chain, (node, key)])
                next_nodes.append(node[key])
        chains, nodes = next_chains, next_nodes
    return chains


def apply_expectation(
    document: Mapping[str, Any], expectation: Mapping[str, Any]
) -> dict[str, Any]:
    """Turns the scenario document into the document of one recording.

    A dict that a removal leaves empty is removed too, because the
    converter omits an empty object rather than writing `{}`.

    Args:
        document: The expected scenario document.
        expectation: The recording's `not_recorded` paths and `overrides`.

    Returns:
        A copy of the document without the fields that the recording does
        not record, and with the overridden values.

    Raises:
        ScenarioHarnessError: The expectation has an unknown key, or a path
            matches no field.
    """
    unknown = set(expectation) - {"not_recorded", "overrides"}
    if unknown:
        raise ScenarioHarnessError(f"Unknown expectation keys {unknown}")
    result = copy.deepcopy(dict(document))
    for path in expectation.get("not_recorded", []):
        chains = _list_matching_chains(result, parse_path(path))
        if not chains:
            raise ScenarioHarnessError(
                f"not_recorded path {path!r} matches nothing"
            )
        # Reverse order keeps the earlier list indexes valid.
        for chain in reversed(chains):
            _remove_field(chain)
    for path, value in expectation.get("overrides", {}).items():
        chains = _list_matching_chains(result, parse_path(path))
        if not chains:
            raise ScenarioHarnessError(
                f"override path {path!r} matches nothing"
            )
        for chain in chains:
            container, key = chain[-1]
            container[key] = copy.deepcopy(value)
    return result


def _remove_field(chain: Sequence[tuple[Any, str | int]]) -> None:
    """Removes a field, then every dict that the removal leaves empty.

    Args:
        chain: The `(container, key)` pairs from the root down to the field.

    Returns:
        None.
    """
    for depth in range(len(chain) - 1, -1, -1):
        container, key = chain[depth]
        del container[key]
        if container or depth == 0 or not isinstance(container, dict):
            return


def extract_field(document: Any, path: str) -> Any:
    """Reads the value at a concrete path.

    Args:
        document: The JSON value to read.
        path: A path without wildcards.

    Returns:
        The value, or `MISSING` when the document has no such field.

    Raises:
        ScenarioHarnessError: The path has a wildcard.
    """
    segments = parse_path(path)
    if Wildcard.ANY in segments:
        raise ScenarioHarnessError(f"Path {path!r} must not have a wildcard")
    chains = _list_matching_chains(document, segments)
    if not chains:
        return MISSING
    container, key = chains[0][-1]
    return container[key]


def list_field_paths(
    document: Mapping[str, Any], prefix: str = ""
) -> list[str]:
    """Lists the fields that the per-field tests compare.

    Args:
        document: An ATIF trajectory.
        prefix: The path of `document` with a trailing dot, such as
            `subagent_trajectories[0].`; empty for the root trajectory.

    Returns:
        Each trajectory key except `agent`, `steps` and
        `subagent_trajectories`, each `agent.<key>`, and each
        `steps[i].<key>`, in document order, all with `prefix`. The fields of
        each embedded trajectory follow at the position of
        `subagent_trajectories`, with the trajectory's path as prefix.
    """
    paths: list[str] = []
    for key, value in document.items():
        if key == "agent":
            paths.extend(f"{prefix}agent.{agent_key}" for agent_key in value)
        elif key == "steps":
            paths.extend(
                f"{prefix}steps[{index}].{step_key}"
                for index, step in enumerate(value)
                for step_key in step
            )
        elif key == "subagent_trajectories":
            for index, trajectory in enumerate(value):
                paths.extend(
                    list_field_paths(
                        trajectory, f"{prefix}subagent_trajectories[{index}]."
                    )
                )
        else:
            paths.append(f"{prefix}{key}")
    return paths


def list_generalized_paths(
    value: Any, prefix: str = "", opaque_keys: frozenset[str] = frozenset()
) -> set[str]:
    """Lists every field path of a JSON value, with `[]` for list items.

    Args:
        value: The JSON value, such as an expected document.
        prefix: The path of `value` itself.
        opaque_keys: Keys whose values are listed but not entered, such as
            free-form tool arguments.

    Returns:
        The paths, such as `steps[].tool_calls[].function_name`.
    """
    paths: set[str] = set()
    if isinstance(value, dict):
        for key, child in value.items():
            path = f"{prefix}.{key}" if prefix else key
            paths.add(path)
            if key not in opaque_keys:
                paths |= list_generalized_paths(child, path, opaque_keys)
    elif isinstance(value, list):
        path = f"{prefix}[]"
        paths.add(path)
        for item in value:
            paths |= list_generalized_paths(item, path, opaque_keys)
    return paths


def compare_values(
    expected: Any, actual: Any, path: str = ""
) -> list[FieldDifference]:
    """Lists the field-level differences between two JSON values.

    When both values are strings that hold a JSON object or array, such as
    tool arguments or a tool result, they compare by their parsed values, so
    key order and spacing do not matter. A string never equals an object or
    array, so a converter that writes JSON text where the expected document
    has an object fails. Integers and floats compare by numeric value, as
    JSON does not tell them apart.

    Args:
        expected: The expected value, or `MISSING`.
        actual: The actual value, or `MISSING`.
        path: The path of the values, used in the differences.

    Returns:
        The differences, in document order; empty when the values are equal.
    """
    differences: list[FieldDifference] = []
    _collect_differences(expected, actual, path, differences)
    return differences


def _collect_differences(
    expected: Any, actual: Any, path: str, differences: list[FieldDifference]
) -> None:
    """Appends the differences between two JSON values.

    Args:
        expected: The expected value, or `MISSING`.
        actual: The actual value, or `MISSING`.
        path: The path of the values.
        differences: The list to append to.

    Returns:
        None.
    """
    decoded_expected = _decode_json_text(expected)
    decoded_actual = _decode_json_text(actual)
    if decoded_expected is not None and decoded_actual is not None:
        expected, actual = decoded_expected, decoded_actual
    if isinstance(expected, dict) and isinstance(actual, dict):
        for key in [*expected, *(k for k in actual if k not in expected)]:
            _collect_differences(
                expected.get(key, MISSING),
                actual.get(key, MISSING),
                f"{path}.{key}" if path else key,
                differences,
            )
    elif isinstance(expected, list) and isinstance(actual, list):
        for index in range(max(len(expected), len(actual))):
            _collect_differences(
                expected[index] if index < len(expected) else MISSING,
                actual[index] if index < len(actual) else MISSING,
                f"{path}[{index}]",
                differences,
            )
    elif not _are_equal_scalars(expected, actual):
        differences.append(FieldDifference(path, expected, actual))


def _decode_json_text(value: Any) -> dict[str, Any] | list[Any] | None:
    """Parses a string that holds a JSON object or array.

    Args:
        value: Any JSON value.

    Returns:
        The parsed object or array, or None when the value is not a string
        that holds one.
    """
    if not isinstance(value, str) or value[:1] not in ("{", "["):
        return None
    try:
        parsed = json.loads(value)
    except json.JSONDecodeError:
        return None
    return parsed if isinstance(parsed, dict | list) else None


def _are_equal_scalars(expected: Any, actual: Any) -> bool:
    """Checks whether two non-container JSON values are equal.

    Args:
        expected: The expected value.
        actual: The actual value.

    Returns:
        True when both are equal and of the same JSON type.
    """
    if isinstance(expected, bool) or isinstance(actual, bool):
        return type(expected) is type(actual) and expected == actual
    if isinstance(expected, int | float) and isinstance(actual, int | float):
        return expected == actual
    return type(expected) is type(actual) and expected == actual


def render_differences(
    expected_document: Mapping[str, Any],
    differences: Sequence[FieldDifference],
) -> str:
    """Renders differences for a test failure message.

    Args:
        expected_document: The expected document, which names the span of
            each agent step in `extra.span_id`.
        differences: The differences, in document order.

    Returns:
        The first differing step in document order, in the root or in an
        embedded trajectory, with the span id of that step; then one line
        per path.
    """
    lines: list[str] = []
    first_step = next(
        (
            match
            for difference in differences
            if (match := _STEP_PATH_PATTERN.match(difference.path))
        ),
        None,
    )
    if first_step is not None:
        step_path = first_step[0]
        span_id = extract_field(expected_document, f"{step_path}.extra.span_id")
        lines.append(f"First differing step: {step_path} (span_id {span_id!r})")
    lines.extend(
        f"{d.path}: expected {_render_value(d.expected)},"
        f" got {_render_value(d.actual)}"
        for d in differences
    )
    return "\n".join(lines)


def _render_value(value: Any) -> str:
    """Renders a value for a difference line.

    Args:
        value: The value.

    Returns:
        Its `repr`, cut to a readable length.
    """
    text = repr(value)
    if len(text) <= _MAX_RENDERED_VALUE_LENGTH:
        return text
    return text[:_MAX_RENDERED_VALUE_LENGTH] + "..."
