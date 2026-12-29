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

"""Finds session traces and reads their spans from the Cloud Trace BigQuery view.

`SpanReader` builds GoogleSQL queries over `_AllSpans` and passes them to an
injected `QueryRunner`, so the package needs no BigQuery client. A caller first
finds the traces of each session, then reads the spans of those traces.

Wiring::

    caller ─┬─ SpanReader.fetch_session_trace_ids() ─┬─ QueryRunner ──► BigQuery
            │            │                           │                `_AllSpans`
            │            ▼                           │
            │   dict[session id, list[trace id]]     │
            │                                        │
            └─ SpanReader.fetch_spans() ─────────────┘
                         │
                         ▼
                  decode_spans() ──► SpanRow.from_dict() ───► list[SpanRow]
"""

from __future__ import annotations

import datetime
import re
from collections.abc import Callable, Iterable, Mapping, Sequence
from typing import Any, TypeAlias

from adk_otel_aqua.rows import SpanRow

QueryRunner: TypeAlias = Callable[
    [str, Mapping[str, Any]], Iterable[Mapping[str, Any]]
]
"""Runs a GoogleSQL query and returns its rows, keyed by column name.

Arguments: the SQL text with named parameters (`@name`), and the parameter
values by name. The runner binds them as BigQuery query parameters: a list of
str as ARRAY<STRING>, a datetime as TIMESTAMP.
"""

# Project ids hold hyphens, and a domain-scoped project id holds a colon and
# dots (for example `example.com:my-project`).
_TABLE_PATTERN = re.compile(r"[A-Za-z0-9_.:-]+")

_SESSION_ID_SQL = "JSON_VALUE(attributes, '$.\"gen_ai.conversation.id\"')"

# The 14 `_AllSpans` columns (out of 25) that `SpanRow.from_dict` reads.
# Selecting only these columns makes BigQuery read 5% fewer bytes and return
# 21% less data than `SELECT *` on a one-day slice. A test keeps this tuple
# equal to the columns that `SpanRow.from_dict` reads.
SPAN_COLUMNS: tuple[str, ...] = (
    "trace_id",
    "span_id",
    "parent_span_id",
    "name",
    "kind",
    "start_time_unix_nano",
    "end_time_unix_nano",
    "attributes",
    "dropped_attributes_count",
    "events",
    "dropped_events_count",
    "status",
    "resource",
    "instrumentation_scope",
)


def decode_spans(rows: Iterable[Mapping[str, Any]]) -> list[SpanRow]:
    """Decodes `_AllSpans` rows into `SpanRow` records, deduplicating spans.

    Cloud Trace can store a span in multiple rows with identical content and
    different `receive_time` values. Keeping the first row for each
    `(trace_id, span_id)` deduplicates them while preserving row order.

    Args:
        rows: Raw `_AllSpans` row mappings to decode.

    Returns:
        Decoded `SpanRow` instances in first-seen order.

    Raises:
        ValueError: A row is malformed (from `SpanRow.from_dict`).
    """
    spans: dict[tuple[str, str], SpanRow] = {}
    for row in rows:
        span = SpanRow.from_dict(row)
        spans.setdefault((span.trace_id, span.span_id), span)
    return list(spans.values())


class SpanReader:
    """Reads session traces and their spans from the `_AllSpans` view."""

    def __init__(self, run_query: QueryRunner, table: str) -> None:
        """Initializes the reader.

        Args:
            run_query: Runs the query and returns its rows.
            table: The `_AllSpans` view, as `project.dataset._AllSpans`.

        Raises:
            ValueError: `table` is empty or holds a character outside
                `[A-Za-z0-9_.:-]`. The table is formatted into the SQL text,
                because an identifier cannot be a query parameter.
        """
        if not _TABLE_PATTERN.fullmatch(table):
            raise ValueError(f"invalid table name: {table!r}")
        self._run_query = run_query
        # `_AllSpans` holds every span in the project. The `start_time` bound
        # reduces the bytes BigQuery reads (1.16 MB for a one-day bound vs.
        # 2.32 MB unbounded); the trace id filter does not.
        # `ORDER BY` makes the row order deterministic.
        self._query = (
            f"SELECT {', '.join(SPAN_COLUMNS)}\n"
            f"FROM `{table}`\n"
            "WHERE start_time BETWEEN @read_start AND @read_end\n"
            "  AND trace_id IN UNNEST(@trace_ids)\n"
            "ORDER BY start_time_unix_nano, span_id"
        )
        # `DISTINCT` collapses the many spans of a trace, and the duplicate
        # rows that Cloud Trace can store for one span, into one pair.
        self._session_query = (
            f"SELECT DISTINCT {_SESSION_ID_SQL} AS session_id, trace_id\n"
            f"FROM `{table}`\n"
            "WHERE start_time BETWEEN @read_start AND @read_end\n"
            f"  AND {_SESSION_ID_SQL} IN UNNEST(@session_ids)\n"
            "ORDER BY session_id, trace_id"
        )

    def fetch_session_trace_ids(
        self,
        session_ids: Sequence[str],
        read_start: datetime.datetime,
        read_end: datetime.datetime,
    ) -> dict[str, list[str]]:
        """Finds the traces of the given sessions with one query.

        ADK sets `gen_ai.conversation.id` only on some spans of a trace: the
        `execute_tool`, `call_llm` and `invocation` spans do not hold it. A
        filter on the session id therefore misses spans, so a caller finds the
        traces here and then reads all their spans with `fetch_spans`. The
        window bounds span start times, so a window that does not cover a
        whole trace gives `fetch_spans` only part of that trace.

        Args:
            session_ids: The sessions to look up.
            read_start: Timezone-aware lower bound of each span's start time.
            read_end: Timezone-aware upper bound of each span's start time.

        Returns:
            The trace ids of each session, keyed by session id, in query
            order: by session id, then by trace id. A session with no span in
            the window has no key. Empty (without running a query) when
            `session_ids` is empty.

        Raises:
            ValueError: `read_start` or `read_end` has no UTC offset.
        """
        _check_read_bounds_are_aware(read_start, read_end)
        if not session_ids:
            return {}
        parameters = {
            "session_ids": list(session_ids),
            "read_start": read_start,
            "read_end": read_end,
        }
        trace_ids: dict[str, list[str]] = {}
        for row in self._run_query(self._session_query, parameters):
            trace_ids.setdefault(row["session_id"], []).append(row["trace_id"])
        return trace_ids

    def fetch_spans(
        self,
        trace_ids: Sequence[str],
        read_start: datetime.datetime,
        read_end: datetime.datetime,
    ) -> list[SpanRow]:
        """Reads the spans of the given traces with one query.

        Cloud Trace can store a span in multiple rows with identical content
        and different `receive_time` values. Keeping the first row for each
        `(trace_id, span_id)` deduplicates them.

        Args:
            trace_ids: The traces to read.
            read_start: Timezone-aware lower bound of each span's start time.
            read_end: Timezone-aware upper bound of each span's start time.

        Returns:
            The spans across all given traces, ordered by start time then span
            id. Empty (without running a query) when `trace_ids` is empty.

        Raises:
            ValueError: `read_start` or `read_end` has no UTC offset, or a row
                is malformed (from `SpanRow.from_dict`).
        """
        _check_read_bounds_are_aware(read_start, read_end)
        if not trace_ids:
            return []
        parameters = {
            "trace_ids": list(trace_ids),
            "read_start": read_start,
            "read_end": read_end,
        }
        return decode_spans(self._run_query(self._query, parameters))


def _check_read_bounds_are_aware(
    read_start: datetime.datetime, read_end: datetime.datetime
) -> None:
    """Rejects a read window bound without a UTC offset.

    BigQuery interprets a naive datetime as UTC, which would silently shift a
    local time window.

    Args:
        read_start: The lower bound of the read window.
        read_end: The upper bound of the read window.

    Raises:
        ValueError: `read_start` or `read_end` has no UTC offset.
    """
    if read_start.utcoffset() is None or read_end.utcoffset() is None:
        raise ValueError("read_start and read_end must have a UTC offset")
