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

"""Checks that the committed recorded telemetry is complete and decodes."""

from __future__ import annotations

import dataclasses
import json
from pathlib import Path
from typing import Any

import pytest
from adk_otel_aqua import LogRow, SpanRow
from adk_otel_recorder.record import list_declared_keys
from adk_otel_recorder.recordings import (
    RECORDINGS,
    SCENARIOS_DIR,
    get_recording,
)

_REF_SUFFIX = "_ref"
_RECORDED_PATHS = sorted(SCENARIOS_DIR.glob("*/recorded/**/*.json"))


def _list_payload_refs(attributes: dict[str, Any]) -> list[str]:
    """Lists the attribute values that name an uploaded payload.

    Args:
        attributes: Span or log attributes.

    Returns:
        The value of every `*_ref` attribute.
    """
    return [
        value for key, value in attributes.items() if key.endswith(_REF_SUFFIX)
    ]


def test_the_recorded_files_equal_the_declared_recordings() -> None:
    recorded = {
        path.relative_to(SCENARIOS_DIR).as_posix() for path in _RECORDED_PATHS
    }

    assert recorded == list_declared_keys(RECORDINGS)


@pytest.mark.parametrize(
    "path",
    _RECORDED_PATHS,
    ids=lambda path: path.relative_to(SCENARIOS_DIR).as_posix(),
)
def test_a_recorded_file_decodes_and_is_consistent(path: Path) -> None:
    document = json.loads(path.read_text(encoding="utf-8"))
    scenario = path.relative_to(SCENARIOS_DIR).parts[0]
    recorded_dir = SCENARIOS_DIR / scenario / "recorded"
    recording_name = path.relative_to(recorded_dir).with_suffix("").as_posix()
    recording = get_recording(recording_name)
    assert recording is not None

    meta = document["meta"]
    assert meta["recording"] == recording.name
    assert meta["pair"] == recording.pair
    assert meta["scenario"] == scenario
    assert meta["env"] == dict(recording.env)

    spans = [SpanRow.from_dict(row) for row in document["spans"]]
    logs = [LogRow.from_log_entry(entry) for entry in document["logs"]]
    assert spans
    assert [(s.start_time_unix_nano, s.span_id) for s in spans] == sorted(
        (s.start_time_unix_nano, s.span_id) for s in spans
    )

    span_keys = {(span.trace_id, span.span_id) for span in spans}
    assert all((log.trace_id, log.span_id) in span_keys for log in logs)

    refs = [
        ref
        for span in spans
        for ref in _list_payload_refs(dict(span.attributes))
    ]
    refs += [
        ref for log in logs for ref in _list_payload_refs(dict(log.attributes))
    ]
    assert set(refs) <= set(document["payloads"])


_INSTRUMENTATION_SCOPE = "opentelemetry.instrumentation.google_genai"
_ADK_SCOPE = "gcp.vertex.agent"
_USER_TEXT = "Paris"


@dataclasses.dataclass(frozen=True)
class _ExpectedRecording:
    """What one smoke recording must show, as observed when it was recorded.

    Attributes:
        has_payloads: The upload hook wrote payloads.
        has_user_text: The user text appears somewhere in the telemetry.
        has_call_llm: ADK wrote `call_llm` spans.
        generate_content_scope: The scope of the `generate_content` spans.
    """

    has_payloads: bool
    has_user_text: bool
    has_call_llm: bool
    generate_content_scope: str


_EXPECTED_SMOKE = {
    "adk2.16-genai1.3/schema2_upload-hook": _ExpectedRecording(
        has_payloads=True,
        has_user_text=True,
        has_call_llm=False,
        generate_content_scope=_INSTRUMENTATION_SCOPE,
    ),
    "adk2.16-genai1.3/schema2_span-and-event": _ExpectedRecording(
        has_payloads=False,
        has_user_text=True,
        has_call_llm=False,
        generate_content_scope=_INSTRUMENTATION_SCOPE,
    ),
    "adk2.16-genai1.3/schema1_event-only_legacy-content": _ExpectedRecording(
        has_payloads=False,
        has_user_text=True,
        has_call_llm=True,
        generate_content_scope=_ADK_SCOPE,
    ),
    "adk2.13-genai1.3/schema2_upload-hook": _ExpectedRecording(
        has_payloads=True,
        has_user_text=True,
        has_call_llm=False,
        generate_content_scope=_INSTRUMENTATION_SCOPE,
    ),
    "adk2.13-genai1.3/schema2_span-and-event": _ExpectedRecording(
        has_payloads=False,
        has_user_text=True,
        has_call_llm=False,
        generate_content_scope=_INSTRUMENTATION_SCOPE,
    ),
    "adk2.13-genai1.3/schema1_event-only_legacy-content": _ExpectedRecording(
        has_payloads=False,
        has_user_text=True,
        has_call_llm=True,
        generate_content_scope=_ADK_SCOPE,
    ),
    "adk2.12-genai0.7/schema2_semconv-experimental_upload-hook": (
        _ExpectedRecording(
            has_payloads=True,
            has_user_text=True,
            has_call_llm=True,
            generate_content_scope=_INSTRUMENTATION_SCOPE,
        )
    ),
    "adk2.12-genai0.7/schema2_semconv-stable_no-content": _ExpectedRecording(
        has_payloads=False,
        has_user_text=False,
        has_call_llm=True,
        generate_content_scope=_INSTRUMENTATION_SCOPE,
    ),
    "adk2.12-genai0.7/schema1_semconv-stable_content-capture_legacy-content": (
        _ExpectedRecording(
            has_payloads=False,
            has_user_text=True,
            has_call_llm=True,
            generate_content_scope=_INSTRUMENTATION_SCOPE,
        )
    ),
    "adk2.9-genai0.7/schema2_semconv-experimental_upload-hook": (
        _ExpectedRecording(
            has_payloads=True,
            has_user_text=True,
            has_call_llm=True,
            generate_content_scope=_INSTRUMENTATION_SCOPE,
        )
    ),
    "adk2.6-genai0.7/schema2_semconv-experimental_upload-hook": (
        _ExpectedRecording(
            has_payloads=True,
            has_user_text=True,
            has_call_llm=True,
            generate_content_scope=_INSTRUMENTATION_SCOPE,
        )
    ),
    "adk2.6-genai0.7/schema1_semconv-stable_content-capture_legacy-content": (
        _ExpectedRecording(
            has_payloads=False,
            has_user_text=True,
            has_call_llm=True,
            generate_content_scope=_INSTRUMENTATION_SCOPE,
        )
    ),
    # ADK writes the model call span itself and bypasses the instrumentation,
    # so the configured upload hook never runs.
    "adk2.13-genai0.7/schema2_semconv-stable_upload-hook": _ExpectedRecording(
        has_payloads=False,
        has_user_text=False,
        has_call_llm=False,
        generate_content_scope=_ADK_SCOPE,
    ),
    "adk2.13-genai0.7/schema2_semconv-experimental_upload-hook": (
        _ExpectedRecording(
            has_payloads=True,
            has_user_text=True,
            has_call_llm=False,
            generate_content_scope=_INSTRUMENTATION_SCOPE,
        )
    ),
}


def test_every_smoke_recording_has_an_expectation() -> None:
    declared = {r.name for r in RECORDINGS if "smoke" in r.scenarios}

    assert set(_EXPECTED_SMOKE) == declared


@pytest.mark.parametrize("recording_name", sorted(_EXPECTED_SMOKE))
def test_a_smoke_recording_shows_what_its_settings_produce(
    recording_name: str,
) -> None:
    expected = _EXPECTED_SMOKE[recording_name]
    path = SCENARIOS_DIR / "smoke" / "recorded" / f"{recording_name}.json"
    document = json.loads(path.read_text(encoding="utf-8"))
    spans = document["spans"]
    telemetry_text = json.dumps(
        [spans, document["logs"], document["payloads"]], ensure_ascii=False
    )

    assert bool(document["payloads"]) is expected.has_payloads
    assert (_USER_TEXT in telemetry_text) is expected.has_user_text
    assert any(s["name"] == "call_llm" for s in spans) is expected.has_call_llm
    scopes = {
        s["instrumentation_scope"]["name"]
        for s in spans
        if s["name"].startswith("generate_content")
    }
    assert scopes == {expected.generate_content_scope}


@pytest.mark.parametrize(
    "path",
    _RECORDED_PATHS,
    ids=lambda path: path.relative_to(SCENARIOS_DIR).as_posix(),
)
def test_every_parent_span_is_in_the_same_file(path: Path) -> None:
    spans = json.loads(path.read_text(encoding="utf-8"))["spans"]
    span_ids = {span["span_id"] for span in spans}

    parents = {s["parent_span_id"] for s in spans if s["parent_span_id"]}

    assert parents <= span_ids
