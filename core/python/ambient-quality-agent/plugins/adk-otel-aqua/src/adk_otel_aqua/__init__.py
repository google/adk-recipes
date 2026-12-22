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

"""Converts ADK OpenTelemetry span and log rows to ATIF v1.8 trajectories.

The package builds the telemetry queries. The caller injects the callables
that run them, and the reader of offloaded message content in Cloud Storage.
"""

from adk_otel_aqua.conversion import telemetry_to_atif
from adk_otel_aqua.log_reader import LogEntryLister, LogReader
from adk_otel_aqua.rows import (
    InstrumentationScope,
    LogRow,
    SpanEvent,
    SpanRow,
    SpanStatus,
    StatusCode,
)
from adk_otel_aqua.span_reader import (
    SPAN_COLUMNS,
    QueryRunner,
    SpanReader,
    decode_spans,
)
from adk_otel_aqua.telemetry import (
    PayloadReader,
    TrajectoryNotConvertible,
    TrajectoryTelemetry,
)
from adk_otel_aqua.telemetry_to_agent_calls import needs_log_rows

__all__ = [
    "SPAN_COLUMNS",
    "InstrumentationScope",
    "LogEntryLister",
    "LogReader",
    "LogRow",
    "PayloadReader",
    "QueryRunner",
    "SpanEvent",
    "SpanReader",
    "SpanRow",
    "SpanStatus",
    "StatusCode",
    "TrajectoryNotConvertible",
    "TrajectoryTelemetry",
    "decode_spans",
    "needs_log_rows",
    "telemetry_to_atif",
]
