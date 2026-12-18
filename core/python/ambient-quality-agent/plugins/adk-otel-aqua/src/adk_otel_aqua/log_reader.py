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

"""Reads the log entries of given traces from Cloud Logging.

`LogReader` builds a Logging query filter for each group of trace ids and
passes it to an injected `LogEntryLister`, so the package needs no Cloud
Logging client.

Wiring::

    caller ── LogReader.fetch_logs() ── LogEntryLister ──► Cloud Logging
                      │                (one call per       entries.list
                      │                 group of ids)
                      │ each entry
                      ▼
            LogRow.from_log_entry() ───► list[LogRow]
"""

from __future__ import annotations

import datetime
import re
from collections.abc import Callable, Iterable, Mapping, Sequence
from typing import Any, TypeAlias

from adk_otel_aqua.rows import LogRow

LogEntryLister: TypeAlias = Callable[[str], Iterable[Mapping[str, Any]]]
"""Lists every Cloud Logging entry that matches a filter, across all pages.

Argument: the filter, in the Logging query language. Each entry has the JSON
shape of the REST method `entries.list` (camelCase keys). That method returns
the `otel` field, which holds the instrumentation scope of the entry. The
`LogEntry` type of the `google-cloud-logging` 3.16 gRPC client has no such
field, so an entry from that client decodes with an empty scope. The reader
calls the lister once for each group of 100 trace ids and does not retry a
failed call.
"""

_TRACE_ID_PATTERN = re.compile(r"[0-9a-f]{32}")
_PROJECT_ID_PATTERN = re.compile(r"[a-z0-9.:-]+")
# Cloud Logging rejects a filter longer than 20,000 characters. One trace id
# adds 93 characters plus the project id, which has at most 30 characters, so
# 100 ids keep the filter under 12,500 characters.
_TRACE_IDS_PER_FILTER = 100


class LogReader:
    """Reads the log entries of given traces from Cloud Logging."""

    def __init__(self, list_entries: LogEntryLister, project_id: str) -> None:
        """Initializes the reader.

        Args:
            list_entries: Lists the entries that match a filter.
            project_id: The project that holds the traces.

        Raises:
            ValueError: `project_id` is empty or holds a character outside
                `[a-z0-9.:-]`, because it is written into the filter text.
        """
        if not _PROJECT_ID_PATTERN.fullmatch(project_id):
            raise ValueError(f"invalid project id: {project_id!r}")
        self._list_entries = list_entries
        self._project_id = project_id

    def fetch_logs(
        self,
        trace_ids: Sequence[str],
        read_start: datetime.datetime,
        read_end: datetime.datetime,
    ) -> list[LogRow]:
        """Reads the log entries of the given traces.

        The filter requires a non-empty `spanId` and matches each id in two
        forms: an entry stored by the Telemetry API holds the bare trace id,
        while an entry written through the Cloud Logging API holds
        `projects/<project>/traces/<id>`. Duplicate trace ids are removed so an
        id repeated across groups is not queried twice.

        Args:
            trace_ids: The traces to read, in request order.
            read_start: Timezone-aware lower bound of each entry's timestamp.
            read_end: Timezone-aware upper bound of each entry's timestamp.

        Returns:
            The log rows across all given traces, in lister order. Empty
            (without making a request) when `trace_ids` is empty.

        Raises:
            ValueError: `read_start` or `read_end` has no UTC offset (Cloud
                Logging interprets a timestamp without an offset as UTC and
                rejects it when it has microseconds); a trace id is not 32
                lowercase hex digits (ids are interpolated into the filter
                text); or an entry is malformed (from `LogRow.from_log_entry`).
        """
        if read_start.utcoffset() is None or read_end.utcoffset() is None:
            raise ValueError("read_start and read_end must have a UTC offset")
        unique_trace_ids = list(dict.fromkeys(trace_ids))
        for trace_id in unique_trace_ids:
            if not _TRACE_ID_PATTERN.fullmatch(trace_id):
                raise ValueError(f"invalid trace id: {trace_id!r}")
        logs: list[LogRow] = []
        for offset in range(0, len(unique_trace_ids), _TRACE_IDS_PER_FILTER):
            trace_values = " OR ".join(
                f'"{trace_id}" OR "projects/{self._project_id}/traces/{trace_id}"'
                for trace_id in unique_trace_ids[
                    offset : offset + _TRACE_IDS_PER_FILTER
                ]
            )
            log_filter = (
                'spanId!=""'
                f" AND trace=({trace_values})"
                f' AND timestamp>="{read_start.isoformat()}"'
                f' AND timestamp<="{read_end.isoformat()}"'
            )
            logs.extend(
                LogRow.from_log_entry(entry)
                for entry in self._list_entries(log_filter)
            )
        return logs
