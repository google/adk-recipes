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

"""Checks recorded log entries against real ones of the same setting.

The real entries come from a deployed ADK 2.12 agent with the same telemetry
setting as the compared recording; see `fixtures/real/README.md`. Values that
depend on the deployment, such as project ids, resource attributes from the
platform or the instrumentation patch version, are not compared.
"""

from __future__ import annotations

import json
import re
from pathlib import Path
from typing import Any

import pytest
from adk_otel_aqua import LogRow
from adk_otel_recorder.recordings import SCENARIOS_DIR

_REAL_ENTRIES_PATH = (
    Path(__file__).resolve().parent
    / "fixtures"
    / "real"
    / "adk2.12-genai0.7"
    / "cloud_logging_entries.json"
)
_RECORDED_PATH = (
    SCENARIOS_DIR
    / "smoke"
    / "recorded"
    / "adk2.12-genai0.7"
    / "schema2_semconv-experimental_upload-hook.json"
)
# The Cloud Logging API adds these when it stores an entry.
_SERVER_FIELDS = {"insertId", "receiveTimestamp"}
_TRACE_ID_PATTERN = re.compile(r"[0-9a-f]{32}")


_REAL_ENTRIES: list[dict[str, Any]] = json.loads(
    _REAL_ENTRIES_PATH.read_text(encoding="utf-8")
)
_RECORDED_ENTRIES: list[dict[str, Any]] = json.loads(
    _RECORDED_PATH.read_text(encoding="utf-8")
)["logs"]


def test_both_sources_hold_entries() -> None:
    assert _REAL_ENTRIES
    assert _RECORDED_ENTRIES


@pytest.mark.parametrize("entry", _REAL_ENTRIES, ids=lambda e: e["insertId"])
def test_every_real_entry_decodes(entry: dict[str, Any]) -> None:
    row = LogRow.from_log_entry(entry)

    assert row.event_name == "gen_ai.client.inference.operation.details"
    assert row.span_id == entry["spanId"]
    assert row.scope.name == "opentelemetry.instrumentation.google_genai"


@pytest.mark.parametrize(
    "recorded", _RECORDED_ENTRIES, ids=lambda e: e["spanId"]
)
def test_a_recorded_entry_has_the_shape_of_the_real_ones(
    recorded: dict[str, Any],
) -> None:
    real = _REAL_ENTRIES[0]

    assert set(recorded) == set(real) - _SERVER_FIELDS
    for key, value in recorded.items():
        assert type(value) is type(real[key]), key
    assert all(isinstance(value, str) for value in recorded["labels"].values())
    assert _TRACE_ID_PATTERN.fullmatch(recorded["trace"])
    log_id = recorded["logName"].split("/logs/", 1)[1]
    assert log_id == real["logName"].split("/logs/", 1)[1]
    assert recorded["otel"]["scope"]["name"] == real["otel"]["scope"]["name"]
    assert set(recorded["otel"]["scope"]) == set(real["otel"]["scope"])
    assert recorded["resource"]["type"] == real["resource"]["type"]
    assert set(recorded["resource"]["labels"]) == set(
        real["resource"]["labels"]
    )


def test_recorded_labels_are_a_subset_of_the_real_ones() -> None:
    """The real labels add `service.version`, which needs a revision id."""
    real_keys = {key for entry in _REAL_ENTRIES for key in entry["labels"]}
    recorded_keys = {
        key for entry in _RECORDED_ENTRIES for key in entry["labels"]
    }

    assert recorded_keys <= real_keys
    assert real_keys - recorded_keys == {"service.version"}
