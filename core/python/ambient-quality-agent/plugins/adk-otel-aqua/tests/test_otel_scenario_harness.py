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

"""Tests for the scenario harness: placeholders, paths and comparison."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest
from adk_otel_aqua import SpanRow
from otel_scenario_harness import (
    MISSING,
    FieldDifference,
    ScenarioHarnessError,
    Wildcard,
    apply_expectation,
    compare_values,
    extract_field,
    list_field_paths,
    list_generalized_paths,
    load_recorded_telemetry,
    parse_path,
    render_differences,
    resolve_placeholders,
)

# 2026-01-01T00:00:00Z.
_EPOCH_2026 = 1_767_225_600_000_000_000


def _build_span(
    span_id: str,
    start_offset_ms: int,
    attributes: dict[str, Any],
    events: list[dict[str, Any]] | None = None,
    name: str = "span",
) -> SpanRow:
    """Builds a span row from a small inline dict.

    Args:
        span_id: The span id.
        start_offset_ms: The start time, in milliseconds after 2026-01-01.
        attributes: The span attributes.
        events: The span events, if any.
        name: The span name.

    Returns:
        The decoded span row.
    """
    start = _EPOCH_2026 + start_offset_ms * 1_000_000
    return SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": span_id,
            "name": name,
            "start_time_unix_nano": start,
            "end_time_unix_nano": start + 1,
            "attributes": attributes,
            "events": events or [],
        }
    )


_SPANS = [
    # Listed out of start-time order, as rows arrive in any order.
    _build_span(
        "tool-2",
        5,
        {
            "gen_ai.operation.name": "execute_tool",
            "gen_ai.tool.name": "lookup",
            "gen_ai.tool.call.id": "call-2",
        },
        [
            {
                "name": "exception",
                "time_unix_nano": _EPOCH_2026,
                "attributes": {"exception.stacktrace": "first trace"},
            },
            {
                "name": "exception",
                "time_unix_nano": _EPOCH_2026 + 1,
                "attributes": {"exception.stacktrace": "second trace"},
            },
        ],
    ),
    _build_span(
        "agent-1",
        0,
        {
            "gen_ai.operation.name": "invoke_agent",
            "gen_ai.agent.name": "root",
            "gen_ai.conversation.id": "session-7",
        },
    ),
    _build_span(
        "tool-1",
        2,
        {
            "gen_ai.operation.name": "execute_tool",
            "gen_ai.tool.name": "search",
            "gen_ai.agent.name": "root",
            "gen_ai.tool.call.id": "call-1",
        },
    ),
]


def test_a_span_id_placeholder_resolves() -> None:
    assert resolve_placeholders("${invoke_agent#1.span_id}", _SPANS) == (
        "agent-1"
    )


def test_a_start_time_placeholder_resolves_to_an_atif_timestamp() -> None:
    assert resolve_placeholders("${execute_tool#1.start_time}", _SPANS) == (
        "2026-01-01T00:00:00.002000Z"
    )


def test_an_attribute_placeholder_resolves() -> None:
    placeholder = "${invoke_agent[root]#1.attr:gen_ai.conversation.id}"

    assert resolve_placeholders(placeholder, _SPANS) == "session-7"


def test_an_event_placeholder_resolves_to_the_first_matching_event() -> None:
    placeholder = "${execute_tool#2.event:exception:exception.stacktrace}"

    assert resolve_placeholders(placeholder, _SPANS) == "first trace"


def test_the_index_counts_matching_spans_in_start_time_order() -> None:
    assert resolve_placeholders("${execute_tool#2.span_id}", _SPANS) == (
        "tool-2"
    )


def test_a_tool_name_filters_execute_tool_spans_by_tool_name() -> None:
    placeholder = "${execute_tool[lookup]#1.attr:gen_ai.tool.call.id}"

    assert resolve_placeholders(placeholder, _SPANS) == "call-2"


def test_placeholders_resolve_inside_nested_values() -> None:
    document = {
        "ids": ["${execute_tool[search]#1.span_id}", "literal"],
        "count": 3,
    }

    assert resolve_placeholders(document, _SPANS) == {
        "ids": ["tool-1", "literal"],
        "count": 3,
    }


# A workflow run with two function nodes and a nested workflow. ADK records a
# node's name only in the span name. The spans are listed out of start-time
# order on purpose, so the tests check that selection sorts by start time.
_WORKFLOW_SPANS = [
    _build_span(
        "node-notify",
        4,
        {"gen_ai.operation.name": "invoke_node"},
        name="invoke_node notify",
    ),
    _build_span(
        "workflow-1",
        0,
        {
            "gen_ai.operation.name": "invoke_workflow",
            "gen_ai.workflow.name": "trip",
        },
        name="invoke_workflow trip",
    ),
    _build_span(
        "node-parse",
        1,
        {"gen_ai.operation.name": "invoke_node"},
        name="invoke_node parse",
    ),
    _build_span(
        "workflow-2",
        2,
        {
            "gen_ai.operation.name": "invoke_workflow",
            "gen_ai.workflow.name": "booking",
        },
        name="invoke_workflow booking",
    ),
]


def test_a_workflow_name_filters_invoke_workflow_spans() -> None:
    placeholder = "${invoke_workflow[booking]#1.span_id}"

    assert resolve_placeholders(placeholder, _WORKFLOW_SPANS) == "workflow-2"


def test_a_workflow_placeholder_without_a_name_counts_every_workflow() -> None:
    placeholder = "${invoke_workflow#1.span_id}"

    assert resolve_placeholders(placeholder, _WORKFLOW_SPANS) == "workflow-1"


@pytest.mark.parametrize(
    ("placeholder", "span_id"),
    [
        ("call-${invoke_node[parse]#1.span_id}", "call-node-parse"),
        ("call-${invoke_node[notify]#1.span_id}", "call-node-notify"),
    ],
    ids=["first-node", "second-node"],
)
def test_a_node_name_filters_invoke_node_spans_by_span_name(
    placeholder: str, span_id: str
) -> None:
    assert resolve_placeholders(placeholder, _WORKFLOW_SPANS) == span_id


@pytest.mark.parametrize(
    "placeholder",
    [
        "${invoke_node[parse]#2.span_id}",
        "${invoke_node[invoke_node parse]#1.span_id}",
        "${invoke_workflow[invoke_workflow trip]#1.span_id}",
    ],
    ids=["one-run-per-node", "full-span-name", "workflow-span-name"],
)
def test_a_workflow_placeholder_that_matches_no_span_is_an_error(
    placeholder: str,
) -> None:
    with pytest.raises(ScenarioHarnessError, match="spans match"):
        resolve_placeholders(placeholder, _WORKFLOW_SPANS)


@pytest.mark.parametrize(
    "placeholder",
    [
        "${invoke_agent#2.span_id}",
        "${invoke_agent[other]#1.span_id}",
        "${generate_content#1.span_id}",
    ],
    ids=["index-past-the-end", "unknown-name", "unknown-operation"],
)
def test_a_placeholder_that_matches_no_span_is_an_error(
    placeholder: str,
) -> None:
    with pytest.raises(ScenarioHarnessError, match="spans match"):
        resolve_placeholders(placeholder, _SPANS)


@pytest.mark.parametrize(
    ("placeholder", "message"),
    [
        ("${invoke_agent#1.attr:missing.key}", "no attribute"),
        ("${execute_tool#1.event:exception:exception.type}", "no 'exception'"),
        ("${invoke_agent#1.end_time}", "unknown field"),
        ("${invoke_agent.span_id}", "Malformed placeholder"),
        ("${invoke_agent#0.span_id}", "Malformed placeholder"),
    ],
    ids=[
        "missing-attribute",
        "missing-event",
        "unknown-field",
        "no-index",
        "zero-index",
    ],
)
def test_an_invalid_placeholder_is_an_error(
    placeholder: str, message: str
) -> None:
    with pytest.raises(ScenarioHarnessError, match=message):
        resolve_placeholders(placeholder, _SPANS)


_COUNTED_SPANS = [
    _build_span(
        "agent-1",
        0,
        {
            "gen_ai.operation.name": "invoke_agent",
            "gen_ai.agent.name": "root",
            "gen_ai.usage.input_tokens": 42,
        },
    ),
]


def test_an_embedded_placeholder_resolves_inside_the_text() -> None:
    placeholder = "call-${execute_tool[search]#1.span_id}"

    assert resolve_placeholders(placeholder, _SPANS) == "call-tool-1"


def test_every_placeholder_in_one_string_resolves() -> None:
    text = "${execute_tool#1.span_id} then ${execute_tool#2.span_id}!"

    assert resolve_placeholders(text, _SPANS) == "tool-1 then tool-2!"


def test_an_exact_placeholder_keeps_the_type_of_its_value() -> None:
    placeholder = "${invoke_agent#1.attr:gen_ai.usage.input_tokens}"

    assert resolve_placeholders(placeholder, _COUNTED_SPANS) == 42
    assert resolve_placeholders(f"tokens={placeholder}", _COUNTED_SPANS) == (
        "tokens=42"
    )


@pytest.mark.parametrize(
    "text",
    [
        "call-${invoke_agent.span_id}",
        "call-${invoke_agent#1.span_id",
        "${invoke_agent#1.span_id}-${invoke_agent#0.span_id}",
    ],
    ids=["no-index", "unclosed", "second-of-two"],
)
def test_a_malformed_embedded_placeholder_is_an_error(text: str) -> None:
    with pytest.raises(ScenarioHarnessError, match="Malformed placeholder"):
        resolve_placeholders(text, _SPANS)


def test_a_path_parses_into_keys_indexes_and_wildcards() -> None:
    assert parse_path("steps[*].observation.results[0].content") == [
        "steps",
        Wildcard.ANY,
        "observation",
        "results",
        0,
        "content",
    ]


@pytest.mark.parametrize(
    "path", ["", ".steps", "steps.", "steps..x", "steps[x]", "steps[0"]
)
def test_a_malformed_path_is_an_error(path: str) -> None:
    with pytest.raises(ScenarioHarnessError):
        parse_path(path)


def _build_document() -> dict[str, Any]:
    """Builds a small ATIF-like document.

    Returns:
        A document with a user step and two agent steps.
    """
    return {
        "session_id": "s",
        "agent": {"name": "root", "version": ""},
        "steps": [
            {"source": "user", "message": "hi"},
            {
                "source": "agent",
                "message": "a",
                "reasoning_content": "r",
                "metrics": {"prompt_tokens": 1, "extra": {"by_modality": 1}},
                "extra": {"span_id": "llm-1"},
            },
            {
                "source": "agent",
                "message": "b",
                "metrics": {"prompt_tokens": 2},
                "extra": {"span_id": "llm-2"},
            },
        ],
    }


def test_not_recorded_paths_remove_fields_at_every_wildcard_match() -> None:
    document = apply_expectation(
        _build_document(),
        {"not_recorded": ["steps[*].reasoning_content"], "overrides": {}},
    )

    assert [sorted(step) for step in document["steps"]] == [
        ["message", "source"],
        ["extra", "message", "metrics", "source"],
        ["extra", "message", "metrics", "source"],
    ]


def test_a_removal_also_removes_the_dicts_it_leaves_empty() -> None:
    document = apply_expectation(
        _build_document(),
        {"not_recorded": ["steps[*].metrics.extra.by_modality"]},
    )

    assert document["steps"][1]["metrics"] == {"prompt_tokens": 1}


def test_overrides_replace_existing_values_only() -> None:
    document = apply_expectation(
        _build_document(),
        {
            "overrides": {
                "steps[*].reasoning_content": "x",
                "steps[2].message": "c",
            }
        },
    )

    assert "reasoning_content" not in document["steps"][0]
    assert document["steps"][1]["reasoning_content"] == "x"
    assert document["steps"][2]["message"] == "c"


def test_applying_an_expectation_leaves_the_scenario_document_unchanged() -> (
    None
):
    original = _build_document()

    apply_expectation(original, {"not_recorded": ["session_id"]})

    assert original == _build_document()


@pytest.mark.parametrize(
    "expectation",
    [
        {"not_recorded": ["steps[*].cost_usd"]},
        {"overrides": {"steps[9].message": "x"}},
        {"fails_with": "no content"},
    ],
    ids=["stale-not-recorded", "stale-override", "unknown-key"],
)
def test_an_expectation_that_matches_nothing_is_an_error(
    expectation: dict[str, Any],
) -> None:
    with pytest.raises(ScenarioHarnessError):
        apply_expectation(_build_document(), expectation)


def test_extract_field_reads_a_value_or_reports_it_missing() -> None:
    document = _build_document()

    assert extract_field(document, "steps[1].extra.span_id") == "llm-1"
    assert extract_field(document, "steps[0].extra") is MISSING


def test_field_paths_expand_the_agent_and_each_step() -> None:
    assert list_field_paths(_build_document()) == [
        "session_id",
        "agent.name",
        "agent.version",
        "steps[0].source",
        "steps[0].message",
        "steps[1].source",
        "steps[1].message",
        "steps[1].reasoning_content",
        "steps[1].metrics",
        "steps[1].extra",
        "steps[2].source",
        "steps[2].message",
        "steps[2].metrics",
        "steps[2].extra",
    ]


def _build_nested_document() -> dict[str, Any]:
    """Builds an ATIF-like document with embedded trajectories two deep.

    Returns:
        A root with one step and one embedded trajectory, which embeds one
        more trajectory.
    """
    return {
        "session_id": "s",
        "agent": {"name": "root"},
        "steps": [{"source": "user", "message": "hi"}],
        "subagent_trajectories": [
            {
                "trajectory_id": "pipeline:p-1",
                "agent": {"name": "pipeline"},
                "steps": [
                    {
                        "source": "agent",
                        "message": "",
                        "extra": {"span_id": "p-1"},
                    }
                ],
                "subagent_trajectories": [
                    {
                        "trajectory_id": "writer:w-1",
                        "agent": {"name": "writer", "model_name": "m"},
                        "steps": [
                            {"source": "system", "message": "Write."},
                            {
                                "source": "agent",
                                "message": "draft",
                                "model_name": "m-001",
                                "extra": {"span_id": "llm-w"},
                            },
                        ],
                        "final_metrics": {"total_steps": 2},
                    }
                ],
                "final_metrics": {"total_steps": 1},
            }
        ],
        "final_metrics": {"total_steps": 1},
    }


def test_field_paths_expand_embedded_trajectories_at_every_depth() -> None:
    assert list_field_paths(_build_nested_document()) == [
        "session_id",
        "agent.name",
        "steps[0].source",
        "steps[0].message",
        "subagent_trajectories[0].trajectory_id",
        "subagent_trajectories[0].agent.name",
        "subagent_trajectories[0].steps[0].source",
        "subagent_trajectories[0].steps[0].message",
        "subagent_trajectories[0].steps[0].extra",
        "subagent_trajectories[0].subagent_trajectories[0].trajectory_id",
        "subagent_trajectories[0].subagent_trajectories[0].agent.name",
        "subagent_trajectories[0].subagent_trajectories[0].agent.model_name",
        "subagent_trajectories[0].subagent_trajectories[0].steps[0].source",
        "subagent_trajectories[0].subagent_trajectories[0].steps[0].message",
        "subagent_trajectories[0].subagent_trajectories[0].steps[1].source",
        "subagent_trajectories[0].subagent_trajectories[0].steps[1].message",
        "subagent_trajectories[0].subagent_trajectories[0].steps[1].model_name",
        "subagent_trajectories[0].subagent_trajectories[0].steps[1].extra",
        "subagent_trajectories[0].subagent_trajectories[0].final_metrics",
        "subagent_trajectories[0].final_metrics",
        "final_metrics",
    ]


def test_a_root_step_wildcard_does_not_match_embedded_steps() -> None:
    with pytest.raises(ScenarioHarnessError, match="matches nothing"):
        apply_expectation(
            _build_nested_document(),
            {"overrides": {"steps[*].model_name": "m"}},
        )


def test_a_specific_override_after_a_broad_one_replaces_its_matches() -> None:
    writer = "subagent_trajectories[0].subagent_trajectories[0]"

    document = apply_expectation(
        _build_nested_document(),
        {
            "overrides": {
                "subagent_trajectories[*].subagent_trajectories[*].steps[*]"
                ".message": "x",
                f"{writer}.steps[1].message": "y",
            }
        },
    )

    assert extract_field(document, f"{writer}.steps[0].message") == "x"
    assert extract_field(document, f"{writer}.steps[1].message") == "y"


def test_an_index_after_a_removed_step_counts_the_remaining_steps() -> None:
    writer = "subagent_trajectories[0].subagent_trajectories[0]"

    document = apply_expectation(
        _build_nested_document(),
        {
            "not_recorded": [f"{writer}.steps[0]"],
            "overrides": {f"{writer}.steps[0].message": "y"},
        },
    )

    assert extract_field(document, f"{writer}.steps") == [
        {
            "source": "agent",
            "message": "y",
            "model_name": "m-001",
            "extra": {"span_id": "llm-w"},
        }
    ]


def test_the_rendered_differences_name_a_step_of_an_embedded_trajectory() -> (
    None
):
    expected = _build_nested_document()
    actual = _build_nested_document()
    writer = actual["subagent_trajectories"][0]["subagent_trajectories"][0]
    writer["steps"][1]["message"] = "final"
    actual["final_metrics"]["total_steps"] = 3

    rendered = render_differences(expected, compare_values(expected, actual))

    path = "subagent_trajectories[0].subagent_trajectories[0].steps[1]"
    assert rendered.splitlines() == [
        f"First differing step: {path} (span_id 'llm-w')",
        f"{path}.message: expected 'draft', got 'final'",
        "final_metrics.total_steps: expected 1, got 3",
    ]


def test_generalized_paths_do_not_enter_opaque_values() -> None:
    document = {"steps": [{"tool_calls": [{"arguments": {"notes": "x"}}]}]}

    paths = list_generalized_paths(
        document, opaque_keys=frozenset({"arguments"})
    )

    assert paths == {
        "steps",
        "steps[]",
        "steps[].tool_calls",
        "steps[].tool_calls[]",
        "steps[].tool_calls[].arguments",
    }


def test_strings_that_hold_json_compare_by_their_parsed_value() -> None:
    expected = {"content": '{"city": "Lisbon", "rate": 1.0}'}
    actual = {"content": '{"rate":1,"city":"Lisbon"}'}

    assert compare_values(expected, actual) == []


def test_differences_name_each_differing_field_path() -> None:
    expected = {"a": [1, {"b": "x"}], "c": True, "content": '{"k": 1}'}
    actual = {"a": [1, {"b": "y"}, 3], "c": 1, "d": None, "content": '{"k": 2}'}

    assert compare_values(expected, actual) == [
        FieldDifference("a[1].b", "x", "y"),
        FieldDifference("a[2]", MISSING, 3),
        FieldDifference("c", True, 1),
        FieldDifference("content.k", 1, 2),
        FieldDifference("d", MISSING, None),
    ]


@pytest.mark.parametrize(
    ("expected", "actual"),
    [
        ({"city": "Lisbon"}, '{"city": "Lisbon"}'),
        ('{"city": "Lisbon"}', {"city": "Lisbon"}),
        (["a"], '["a"]'),
    ],
    ids=["object-vs-text", "text-vs-object", "array-vs-text"],
)
def test_json_text_never_equals_an_object_or_array(
    expected: Any, actual: Any
) -> None:
    assert compare_values(expected, actual, "content") == [
        FieldDifference("content", expected, actual)
    ]


def test_text_that_is_not_a_json_container_compares_as_text() -> None:
    assert compare_values("[draft", "[draft") == []
    assert compare_values("1", 1) == [FieldDifference("", "1", 1)]


def test_the_rendered_differences_name_the_first_differing_step() -> None:
    expected = _build_document()
    actual = _build_document()
    actual["steps"][2]["message"] = "B"
    actual["steps"][1]["metrics"]["prompt_tokens"] = 5

    rendered = render_differences(expected, compare_values(expected, actual))

    assert rendered.splitlines() == [
        "First differing step: steps[1] (span_id 'llm-1')",
        "steps[1].metrics.prompt_tokens: expected 1, got 5",
        "steps[2].message: expected 'b', got 'B'",
    ]


def test_a_recorded_file_loads_as_telemetry(tmp_path: Path) -> None:
    path = tmp_path / "recorded.json"
    path.write_text(
        json.dumps(
            {
                "spans": [
                    {
                        "trace_id": "t1",
                        "span_id": "s1",
                        "name": "invoke_agent root",
                        "start_time_unix_nano": 1,
                        "end_time_unix_nano": 2,
                    }
                ],
                "logs": [],
                "payloads": {"memory:///p.jsonl": '{"role": "user"}'},
            }
        ),
        encoding="utf-8",
    )

    telemetry = load_recorded_telemetry(path)

    assert [span.span_id for span in telemetry.spans] == ["s1"]
    assert telemetry.read_payload("memory:///p.jsonl") == b'{"role": "user"}'
    assert telemetry.read_payload("memory:///other.jsonl") is None
