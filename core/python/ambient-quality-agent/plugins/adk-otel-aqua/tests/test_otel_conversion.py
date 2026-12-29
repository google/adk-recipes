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

"""Tests for the conversion contract types and the converter entry point."""

from __future__ import annotations

import pytest
from adk_otel_aqua import (
    SpanRow,
    TrajectoryNotConvertible,
    TrajectoryTelemetry,
    telemetry_to_atif,
)


def _read_no_payload(uri: str) -> bytes | None:
    """Reads nothing, as no test span references a payload.

    Args:
        uri: The `gs://` URI of the payload.

    Returns:
        None, for every URI.
    """
    del uri
    return None


def _build_telemetry() -> TrajectoryTelemetry:
    """Builds the telemetry of a trajectory with one root span.

    Returns:
        The telemetry.
    """
    span = SpanRow.from_dict(
        {
            "trace_id": "t1",
            "span_id": "s1",
            "name": "invocation",
            "start_time_unix_nano": 10,
            "end_time_unix_nano": 20,
        }
    )
    return TrajectoryTelemetry(spans=[span], read_payload=_read_no_payload)


def test_telemetry_without_a_model_call_fails_the_conversion() -> None:
    with pytest.raises(TrajectoryNotConvertible, match="no content"):
        telemetry_to_atif(_build_telemetry())


def test_telemetry_defaults_to_no_logs() -> None:
    assert tuple(_build_telemetry().logs) == ()
