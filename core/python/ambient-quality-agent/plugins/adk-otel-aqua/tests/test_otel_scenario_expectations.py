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

"""Checks the converter output for each recording against the expected ATIF.

Test ids:

- `<scenario>/<recording>::<field path>`: one field of the converted
  document, such as
  `llm_agent_root/adk2.13-genai1.3/schema2_upload-hook::steps[3].tool_calls`;
- `<scenario>/<recording>::document`: the whole document, which also catches
  fields that the converter writes but the expected document does not have;
- `<scenario>/<recording>::fails_with`: a recording whose conversion must
  fail;
- `<scenario>/<recording>::expected`: the expected document of the recording
  builds: its expectation applies and every placeholder resolves;
- `C1::<path>`: an ATIF path that the converter maps from ADK telemetry
  occurs in an expected document (check C1).

`_STRICT_XFAIL_PATTERNS` lists the tests that must fail, with the exception
that each one must fail with. A listed test that passes, or fails with
another exception, fails the run, so the list shrinks as the converter grows.
"""

from __future__ import annotations

import dataclasses
import functools
import json
import re
from typing import Any

import pytest
from adk_otel_aqua import TrajectoryNotConvertible, telemetry_to_atif
from adk_otel_recorder.recordings import RECORDINGS, SCENARIOS_DIR
from otel_scenario_harness import (
    EXPECTATIONS_NAME,
    EXPECTED_DOCUMENT_NAME,
    ScenarioHarnessError,
    apply_expectation,
    compare_values,
    extract_field,
    list_field_paths,
    list_generalized_paths,
    load_recorded_telemetry,
    load_scenario_json,
    render_differences,
    resolve_placeholders,
)

# Each reason names the error that the conversion of a recording raises
# first. `*` matches any run of characters; no other character is special.
# The first matching pattern applies.
_STRICT_XFAIL_PATTERNS: dict[str, tuple[str, type[Exception]]] = {}

# ATIF paths that the converter maps from ADK telemetry. Image parts appear
# as the `source` of a content part. `agent.version` is an empty string when
# the telemetry records no `service.version`; AQuA's ingestion pipeline marks
# an empty version for every trajectory source, so the converter does not.
_C1_MAPPED_PATHS = (
    "schema_version",
    "session_id",
    "trajectory_id",
    "agent.name",
    "agent.version",
    "agent.model_name",
    "agent.tool_definitions",
    "steps[].timestamp",
    "steps[].model_name",
    "steps[].reasoning_effort",
    "steps[].message",
    "steps[].message[].source",
    "steps[].reasoning_content",
    "steps[].tool_calls[].tool_call_id",
    "steps[].tool_calls[].function_name",
    "steps[].tool_calls[].arguments",
    "steps[].observation.results[].source_call_id",
    "steps[].observation.results[].content",
    "steps[].observation.results[].content[].source",
    "steps[].observation.results[].extra.error",
    "steps[].observation.results[].subagent_trajectory_ref",
    "steps[].metrics.prompt_tokens",
    "steps[].metrics.completion_tokens",
    "steps[].metrics.cached_tokens",
    "steps[].metrics.extra",
    "steps[].llm_call_count",
    "steps[].extra",
    "steps[].extra.aqua.message[].source",
    "steps[].extra.video_metadata",
    "final_metrics.total_prompt_tokens",
    "final_metrics.total_completion_tokens",
    "final_metrics.total_cached_tokens",
    "final_metrics.total_steps",
    "subagent_trajectories",
)
# The step sources that the converter maps from ADK telemetry.
_C1_MAPPED_STEP_SOURCES = ("system", "user", "agent")
# ATIF paths that the converter never writes, mostly because ADK telemetry has
# no data for them.
_C1_NOT_APPLICABLE_PATHS = (
    # The converter does not map `gen_ai.agent.description`: the description
    # is already in the document wherever a model saw it, in a system step or
    # a tool definition.
    "agent.extra",
    "steps[].is_copied_context",
    "continued_trajectory_ref",
    "notes",
    "steps[].observation.results[].subagent_trajectory_ref[].trajectory_path",
    "steps[].metrics.cost_usd",
    "final_metrics.total_cost_usd",
    "steps[].metrics.logprobs",
    "steps[].metrics.prompt_token_ids",
    "steps[].metrics.completion_token_ids",
)
# Free-form values whose keys are not ATIF fields.
_OPAQUE_KEYS = frozenset({"arguments", "tool_definitions"})
_SUBAGENT_PREFIX = "subagent_trajectories[]."

_SCENARIO_DIRS = sorted(
    path.parent for path in SCENARIOS_DIR.glob(f"*/{EXPECTATIONS_NAME}")
)


@dataclasses.dataclass(frozen=True)
class _RecordingCase:
    """One recording of one scenario.

    Attributes:
        scenario: The scenario name.
        recording: The recording name.
        path: The field path that the test compares, if any.
    """

    scenario: str
    recording: str
    path: str = ""


def _matches_test_id_pattern(pattern: str, test_id: str) -> bool:
    """Checks a test id against a strict xfail pattern.

    Args:
        pattern: The pattern, where `*` matches any run of characters.
        test_id: The test id.

    Returns:
        True when the whole id matches.
    """
    regex = ".*".join(re.escape(part) for part in pattern.split("*"))
    return re.fullmatch(regex, test_id) is not None


def _build_param(value: Any, test_id: str) -> Any:
    """Builds a pytest parameter, marked strict xfail when listed.

    Args:
        value: The parameter value.
        test_id: The test id.

    Returns:
        The parameter. A listed test must fail with the listed exception.
    """
    xfail = next(
        (
            xfail
            for pattern, xfail in _STRICT_XFAIL_PATTERNS.items()
            if _matches_test_id_pattern(pattern, test_id)
        ),
        None,
    )
    marks = []
    if xfail is not None:
        reason, raises = xfail
        marks.append(
            pytest.mark.xfail(strict=True, reason=reason, raises=raises)
        )
    return pytest.param(value, id=test_id, marks=marks)


@functools.cache
def _load_scenario_expectation(scenario: str, recording: str) -> Any:
    """Loads the expectation of one recording.

    Args:
        scenario: The scenario name.
        recording: The recording name.

    Returns:
        The expectation entry.
    """
    return load_scenario_json(SCENARIOS_DIR / scenario, EXPECTATIONS_NAME)[
        recording
    ]


@functools.cache
def _build_unresolved_document(scenario: str, recording: str) -> Any:
    """Builds the expected document of a recording, with placeholders.

    Args:
        scenario: The scenario name.
        recording: The recording name.

    Returns:
        The scenario document with the recording's expectation applied.
    """
    return apply_expectation(
        load_scenario_json(SCENARIOS_DIR / scenario, EXPECTED_DOCUMENT_NAME),
        _load_scenario_expectation(scenario, recording),
    )


@functools.cache
def _build_expected_document(scenario: str, recording: str) -> Any:
    """Builds the expected document of a recording, with values resolved.

    Args:
        scenario: The scenario name.
        recording: The recording name.

    Returns:
        The expected document.
    """
    telemetry = load_recorded_telemetry(
        SCENARIOS_DIR / scenario / "recorded" / f"{recording}.json"
    )
    return resolve_placeholders(
        _build_unresolved_document(scenario, recording), telemetry.spans
    )


@functools.cache
def _convert_recording(
    scenario: str, recording: str
) -> dict[str, Any] | TrajectoryNotConvertible:
    """Converts a recording once for all of its tests.

    Args:
        scenario: The scenario name.
        recording: The recording name.

    Returns:
        The ATIF document, or the error that the converter raised.
    """
    telemetry = load_recorded_telemetry(
        SCENARIOS_DIR / scenario / "recorded" / f"{recording}.json"
    )
    try:
        return telemetry_to_atif(telemetry)
    except TrajectoryNotConvertible as error:
        # The frames of the traceback hold the telemetry, and pytest writes it
        # into the report of every expected failure of the recording.
        return error.with_traceback(None)


def _load_converted_document(scenario: str, recording: str) -> dict[str, Any]:
    """Reads the cached conversion of a recording.

    Args:
        scenario: The scenario name.
        recording: The recording name.

    Returns:
        The ATIF document.

    Raises:
        TrajectoryNotConvertible: The converter raised it.
    """
    result = _convert_recording(scenario, recording)
    if isinstance(result, TrajectoryNotConvertible):
        raise TrajectoryNotConvertible(*result.args) from result
    return result


def _list_cases() -> tuple[list[Any], list[Any], list[Any], list[Any]]:
    """Lists the test cases of every scenario with expectations.

    Returns:
        The per-field cases, the whole-document cases, the failure cases and
        the expected-document cases, as pytest parameters. The
        expected-document cases are never marked xfail.
    """
    field_cases: list[Any] = []
    document_cases: list[Any] = []
    failure_cases: list[Any] = []
    expected_cases: list[Any] = []
    for scenario_dir in _SCENARIO_DIRS:
        scenario = scenario_dir.name
        expectations = load_scenario_json(scenario_dir, EXPECTATIONS_NAME)
        for recording, expectation in expectations.items():
            case = _RecordingCase(scenario, recording)
            # Scenarios share recording names, so the id names both.
            test_id = f"{scenario}/{recording}"
            if "fails_with" in expectation:
                failure_cases.append(
                    _build_param(case, f"{test_id}::fails_with")
                )
                continue
            # Building the unresolved document here would fail collection on
            # an invalid expectation, so the expected-document test lists the
            # fields only after it has passed.
            expected_cases.append(pytest.param(case, id=f"{test_id}::expected"))
            try:
                document = _build_unresolved_document(scenario, recording)
            except ScenarioHarnessError:
                continue
            document_cases.append(_build_param(case, f"{test_id}::document"))
            field_cases.extend(
                _build_param(
                    dataclasses.replace(case, path=path),
                    f"{test_id}::{path}",
                )
                for path in list_field_paths(document)
            )
    return field_cases, document_cases, failure_cases, expected_cases


_FIELD_CASES, _DOCUMENT_CASES, _FAILURE_CASES, _EXPECTED_CASES = _list_cases()


def _list_expected_paths() -> set[str]:
    """Lists the field paths of every expected scenario document.

    Paths inside embedded sub-agent trajectories count as root paths.

    Returns:
        The generalized paths, such as `steps[].tool_calls[].arguments`.
    """
    paths: set[str] = set()
    for scenario_dir in _SCENARIO_DIRS:
        document = load_scenario_json(scenario_dir, EXPECTED_DOCUMENT_NAME)
        for path in list_generalized_paths(document, opaque_keys=_OPAQUE_KEYS):
            root_path = path
            while root_path.startswith(_SUBAGENT_PREFIX):
                root_path = root_path.removeprefix(_SUBAGENT_PREFIX)
            paths.add(root_path)
    return paths


def _list_expected_step_sources() -> set[str]:
    """Lists the step sources of every expected scenario document.

    Returns:
        The `source` values of the steps.
    """
    return {
        step["source"]
        for scenario_dir in _SCENARIO_DIRS
        for step in load_scenario_json(scenario_dir, EXPECTED_DOCUMENT_NAME)[
            "steps"
        ]
    }


_C1_PATH_CASES = [
    _build_param(path, f"C1::{path}") for path in _C1_MAPPED_PATHS
]
_C1_SOURCE_CASES = [
    _build_param(source, f"C1::steps[].source={source}")
    for source in _C1_MAPPED_STEP_SOURCES
]


def test_every_recording_of_a_scenario_has_an_expectation() -> None:
    assert _SCENARIO_DIRS
    for scenario_dir in _SCENARIO_DIRS:
        declared = {
            r.name for r in RECORDINGS if scenario_dir.name in r.scenarios
        }

        expectations = load_scenario_json(scenario_dir, EXPECTATIONS_NAME)

        assert set(expectations) == declared


def test_every_strict_xfail_pattern_matches_a_test() -> None:
    test_ids = [
        param.id
        for param in [
            *_FIELD_CASES,
            *_DOCUMENT_CASES,
            *_FAILURE_CASES,
            *_EXPECTED_CASES,
            *_C1_PATH_CASES,
            *_C1_SOURCE_CASES,
        ]
    ]

    unused = [
        pattern
        for pattern in _STRICT_XFAIL_PATTERNS
        if not any(_matches_test_id_pattern(pattern, i) for i in test_ids)
    ]

    assert unused == []


@pytest.mark.parametrize("case", _EXPECTED_CASES)
def test_the_expected_document_of_a_recording_builds(
    case: _RecordingCase,
) -> None:
    # Any ScenarioHarnessError fails this test: a stale path, an unknown
    # expectation key, or a placeholder that matches no span.
    document = _build_expected_document(case.scenario, case.recording)

    assert "${" not in json.dumps(document)


@pytest.mark.parametrize("case", _FIELD_CASES)
def test_a_converted_field_equals_the_expected_field(
    case: _RecordingCase,
) -> None:
    expected = _build_expected_document(case.scenario, case.recording)

    actual = _load_converted_document(case.scenario, case.recording)

    differences = compare_values(
        extract_field(expected, case.path),
        extract_field(actual, case.path),
        case.path,
    )
    assert not differences, render_differences(expected, differences)


@pytest.mark.parametrize("case", _DOCUMENT_CASES)
def test_the_converted_document_equals_the_expected_document(
    case: _RecordingCase,
) -> None:
    expected = _build_expected_document(case.scenario, case.recording)

    actual = _load_converted_document(case.scenario, case.recording)

    differences = compare_values(expected, actual)
    assert not differences, render_differences(expected, differences)


@pytest.mark.parametrize("case", _FAILURE_CASES)
def test_a_recording_without_content_fails_the_conversion(
    case: _RecordingCase,
) -> None:
    substring = _load_scenario_expectation(case.scenario, case.recording)[
        "fails_with"
    ]

    with pytest.raises(TrajectoryNotConvertible, match=re.escape(substring)):
        _load_converted_document(case.scenario, case.recording)


@pytest.mark.parametrize("path", _C1_PATH_CASES)
def test_c1_a_mapped_atif_path_occurs_in_an_expected_document(
    path: str,
) -> None:
    assert path in _list_expected_paths()


@pytest.mark.parametrize("source", _C1_SOURCE_CASES)
def test_c1_a_mapped_step_source_occurs_in_an_expected_document(
    source: str,
) -> None:
    assert source in _list_expected_step_sources()


def test_c1_no_not_applicable_atif_path_occurs() -> None:
    assert _list_expected_paths() & set(_C1_NOT_APPLICABLE_PATHS) == set()
