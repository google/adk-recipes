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

"""Input of the conversion from ADK telemetry to ATIF v1.8, and its error."""

from __future__ import annotations

import dataclasses
from collections.abc import Callable, Sequence
from typing import TypeAlias

from adk_otel_aqua.rows import LogRow, SpanRow

PayloadReader: TypeAlias = Callable[[str], bytes | None]
"""Reads the object at a `gs://` URI that a span references.

Spans can offload large message content to Cloud Storage. The caller injects
the reader, so the package needs no storage client. It returns None when the
object cannot be read.
"""


class TrajectoryNotConvertible(Exception):
    """The telemetry of a trajectory cannot become an ATIF document.

    This is a failed ingestion: for example, no model call recorded any
    content, or the start of the session is missing because its spans
    expired. The message states the reason.
    """


@dataclasses.dataclass(frozen=True)
class TrajectoryTelemetry:
    """All telemetry of one trajectory: one ADK session, possibly many traces.

    Attributes:
        spans: The spans of the trajectory, in any order.
        read_payload: Reads offloaded message content that spans reference.
        logs: The log records of the trajectory, in any order.
    """

    spans: Sequence[SpanRow]
    read_payload: PayloadReader
    logs: Sequence[LogRow] = ()
