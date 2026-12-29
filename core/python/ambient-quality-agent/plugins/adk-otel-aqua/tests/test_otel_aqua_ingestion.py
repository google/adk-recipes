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

"""Checks that AQuA ingests the converter output of every recording.

Each convertible recording goes through AQuA's ATIF ingestion rules
(`aqua_atif`):

1. `validate_document` checks the document and raises `DocumentRejectedError`
   if AQuA rejects it.
2. `annotate_document` adds AQuA's markers and returns the ingest status.

Every document must get the status `ingested`: a `partial` status means the
document lost data that AQuA cannot check.
"""

from __future__ import annotations

import copy

import pytest
from adk_otel_aqua import telemetry_to_atif
from adk_otel_recorder.recordings import SCENARIOS_DIR
from aqua_atif import (
    IngestStatus,
    annotate_document,
    list_placed_markers,
    validate_document,
)
from otel_scenario_harness import (
    EXPECTATIONS_NAME,
    load_recorded_telemetry,
    load_scenario_json,
)

# The recordings whose conversion must succeed: every recording of a scenario
# with expectations, except those that expect `fails_with`.
_CONVERTIBLE_RECORDINGS = [
    pytest.param(
        scenario_dir.name, recording, id=f"{scenario_dir.name}/{recording}"
    )
    for scenario_dir in sorted(
        path.parent for path in SCENARIOS_DIR.glob(f"*/{EXPECTATIONS_NAME}")
    )
    for recording, expectation in load_scenario_json(
        scenario_dir, EXPECTATIONS_NAME
    ).items()
    if "fails_with" not in expectation
]


@pytest.mark.parametrize(("scenario", "recording"), _CONVERTIBLE_RECORDINGS)
def test_aqua_ingests_the_converted_document(
    scenario: str, recording: str
) -> None:
    telemetry = load_recorded_telemetry(
        SCENARIOS_DIR / scenario / "recorded" / f"{recording}.json"
    )
    document = telemetry_to_atif(telemetry)

    # `annotate_document` mutates the document in place.
    stored = copy.deepcopy(document)
    result = validate_document(stored)
    status = annotate_document(stored, markers=result.markers)

    assert status == IngestStatus.INGESTED, list_placed_markers(stored)


def test_aqua_keeps_the_media_parts_of_a_user_message_with_a_pdf() -> None:
    telemetry = load_recorded_telemetry(
        SCENARIOS_DIR
        / "llm_agent_root"
        / "recorded"
        / "adk2.13-genai1.3"
        / "schema2_upload-hook.json"
    )
    document = telemetry_to_atif(telemetry)
    # Turn 19: the user message with PDFs, audio, a video and a HEIC photo.
    (index,) = [
        index
        for index, step in enumerate(document["steps"])
        if step["source"] == "user"
        and any(
            part["type"] == "file"
            for part in step.get("extra", {}).get("aqua", {}).get("message", [])
        )
    ]
    message = document["steps"][index]["extra"]["aqua"]["message"]

    stored = copy.deepcopy(document)
    annotate_document(stored, markers=validate_document(stored).markers)

    assert stored["steps"][index]["extra"]["aqua"]["message"] == message
