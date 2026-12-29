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

"""Sources of repeatable ids and timestamps for recordings.

Recording the same scenario twice must give byte-identical files, so every
value that differs between runs is replaced:

- trace and span ids come from a counter;
- `uuid.uuid4` returns UUIDs from a seeded generator. ADK draws invocation,
  event and function call ids from it, and the upload hook draws object
  names from it;
- real span and log timestamps are replaced with a fixed base time plus one
  step per rank;
- absolute paths of the machine (the venv, the Python installation and the
  repository checkout) and memory addresses in reprs are replaced with fixed
  placeholders in every recorded string.
"""

from __future__ import annotations

import dataclasses
import random
import re
import threading
import uuid
from collections.abc import Mapping, Sequence
from typing import Any

from opentelemetry.sdk.trace.id_generator import IdGenerator

from adk_otel_recorder.otel_spans_to_all_spans_bq_rows import format_timestamp

# 2026-01-01T00:00:00Z.
BASE_TIME_UNIX_NANO = 1_767_225_600_000_000_000
TIMESTAMP_STEP_NANO = 1_000_000
SITE_PACKAGES_PLACEHOLDER = "<site-packages>"
VENV_PLACEHOLDER = "<venv>"
PYTHON_PLACEHOLDER = "<python>"
REPO_PLACEHOLDER = "<repo>"
ADDRESS_PLACEHOLDER = "0x<address>"
# Python reprs write an address after a space, as in `<object at 0x7f...>`, or
# after `(` or `=`. Base64 data holds no space or `(`, and `=` only as final
# padding, so inline images stay intact.
_MEMORY_ADDRESS = re.compile(r"(?<=[\s(=])0x[0-9a-fA-F]{6,16}(?![0-9A-Za-z])")


class SequentialIdGenerator(IdGenerator):
    """Returns trace ids and span ids 1, 2, 3, ... in call order."""

    def __init__(self) -> None:
        """Starts both counters at zero."""
        self._lock = threading.Lock()
        self._last_trace_id = 0
        self._last_span_id = 0

    def generate_span_id(self) -> int:
        """Returns the next span id.

        Returns:
            The previous span id plus one; the first call returns 1.
        """
        with self._lock:
            self._last_span_id += 1
            return self._last_span_id

    def generate_trace_id(self) -> int:
        """Returns the next trace id.

        Returns:
            The previous trace id plus one; the first call returns 1.
        """
        with self._lock:
            self._last_trace_id += 1
            return self._last_trace_id


def install_seeded_uuid4(seed: int) -> None:
    """Replaces `uuid.uuid4` with a seeded generator of version-4 UUIDs.

    Call it before importing any module that runs `from uuid import uuid4`;
    such a module keeps the function it bound at import time.

    Args:
        seed: The seed of the generator.

    Returns:
        None.
    """
    # Repeatable values are the point here; these ids carry no security.
    generator = random.Random(seed)  # noqa: S311
    lock = threading.Lock()

    def build_seeded_uuid4() -> uuid.UUID:
        """Returns the next UUID of the seeded sequence.

        Returns:
            A valid version-4 UUID.
        """
        with lock:
            return uuid.UUID(int=generator.getrandbits(128), version=4)

    uuid.uuid4 = build_seeded_uuid4  # ty: ignore[invalid-assignment]


def build_timestamp_rewrite(timestamps: Sequence[int]) -> list[int]:
    """Maps real timestamp occurrences to fixed ones that keep their order.

    Occurrences are ranked by real time, and equal real times by their
    position in `timestamps`. Each occurrence gets its own rank, so whether
    two real times happen to be equal in one run does not shift the ranks of
    later occurrences.

    Args:
        timestamps: Every timestamp occurrence of one recording, in
            nanoseconds since the epoch, in a visit order that is the same in
            every run.

    Returns:
        For each occurrence, in the same order: `BASE_TIME_UNIX_NANO` plus one
        `TIMESTAMP_STEP_NANO` per rank.
    """
    order = sorted(range(len(timestamps)), key=lambda i: (timestamps[i], i))
    fixed = [0] * len(timestamps)
    for rank, index in enumerate(order):
        fixed[index] = BASE_TIME_UNIX_NANO + rank * TIMESTAMP_STEP_NANO
    return fixed


def rewrite_recorded_times(
    span_rows: Sequence[dict[str, Any]], log_times: Sequence[int]
) -> list[int]:
    """Replaces every real span timestamp with a fixed one, and maps log times.

    Spans and logs share one ranking, so their fixed times keep the real order
    between them. The visit order is:

    1. Spans sorted by span id, which the sequential id generator assigns in
       start order; for each span, its start time, event times and end time.
    2. Log times in `log_times` order.

    Args:
        span_rows: `_AllSpans` rows; their time columns, `receive_time` and
            `duration_nano` are updated in place, so each `*_time` column
            agrees with its `*_unix_nano` column.
        log_times: The real time of each log entry, in nanoseconds since the
            epoch, in write order.

    Returns:
        The fixed time of each log entry, in the order of `log_times`.
    """
    spans = sorted(span_rows, key=lambda row: row["span_id"])
    timestamps: list[int] = []
    for row in spans:
        timestamps.append(row["start_time_unix_nano"])
        timestamps.extend(event["time_unix_nano"] for event in row["events"])
        timestamps.append(row["end_time_unix_nano"])
    timestamps.extend(log_times)
    fixed = iter(build_timestamp_rewrite(timestamps))
    for row in spans:
        start = next(fixed)
        _set_time(row, "start_time", start)
        for event in row["events"]:
            _set_time(event, "time", next(fixed))
        end = next(fixed)
        _set_time(row, "end_time", end)
        _set_time(row, "receive_time", end)
        row["duration_nano"] = end - start
    return list(fixed)


def _set_time(record: dict[str, Any], column: str, unix_nano: int) -> None:
    """Writes a time into a TIMESTAMP column and its `_unix_nano` column.

    Args:
        record: The row or event record.
        column: The TIMESTAMP column name, such as `start_time`.
        unix_nano: The time in nanoseconds since the epoch.

    Returns:
        None.
    """
    record[column] = format_timestamp(unix_nano)
    record[f"{column}_unix_nano"] = unix_nano


@dataclasses.dataclass(frozen=True)
class MachinePathReplacements:
    """The machine paths to replace in recorded strings, and their placeholders.

    Attributes:
        pattern: Matches any of the paths, longest first, when the next
            character ends a path component.
        placeholders: The placeholder of each path.
    """

    pattern: re.Pattern[str]
    placeholders: Mapping[str, str]


def build_machine_path_replacements(
    placeholders: Mapping[str, str],
) -> MachinePathReplacements:
    """Builds the replacements of the machine's absolute paths.

    Args:
        placeholders: The placeholder of each path, such as
            `{sys.prefix: VENV_PLACEHOLDER}`.

    Returns:
        The replacements. Longer paths are tried first, so a path inside
        another one, such as site-packages inside the venv, gets its own
        placeholder. A path matches only before `/`, a quote, whitespace,
        `:` or the end of the string, so `/usr` does not match in `/users`.
    """
    paths = sorted(placeholders, key=len, reverse=True)
    # `(?!)` never matches, so no paths means no replacements.
    alternatives = "|".join(re.escape(path) for path in paths) or "(?!)"
    return MachinePathReplacements(
        pattern=re.compile(f"(?:{alternatives})(?=[/\"'\\s:]|\\Z)"),
        placeholders=dict(placeholders),
    )


def replace_machine_paths_and_addresses(
    value: Any, path_replacements: MachinePathReplacements
) -> Any:
    """Replaces machine paths and memory addresses in every string of a value.

    Args:
        value: A JSON-like value: a string, a number, a bool, None, or a list
            or dict of such values.
        path_replacements: The paths and placeholders from
            `build_machine_path_replacements`.

    Returns:
        A copy of the value whose strings, at any depth, hold placeholders
        instead of the paths and of memory addresses. Dict keys stay as they
        are.
    """
    if isinstance(value, str):
        value = path_replacements.pattern.sub(
            lambda match: path_replacements.placeholders[match[0]], value
        )
        return _MEMORY_ADDRESS.sub(ADDRESS_PLACEHOLDER, value)
    if isinstance(value, dict):
        return {
            key: replace_machine_paths_and_addresses(item, path_replacements)
            for key, item in value.items()
        }
    if isinstance(value, list):
        return [
            replace_machine_paths_and_addresses(item, path_replacements)
            for item in value
        ]
    return value
