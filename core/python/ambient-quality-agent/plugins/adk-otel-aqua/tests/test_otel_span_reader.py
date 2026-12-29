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

"""Tests for reading `_AllSpans` rows through an injected query runner."""

from __future__ import annotations

import datetime
from collections.abc import Iterator, Mapping, Sequence
from typing import Any

import pytest
from adk_otel_aqua import SPAN_COLUMNS, SpanReader, SpanRow, decode_spans

_TABLE = "my-project.trace_spans._AllSpans"
_TRACE_ID = "6203e23ba56f0205dc1e040ad4db75ac"
_START = datetime.datetime(2026, 10, 28, tzinfo=datetime.UTC)
_END = datetime.datetime(2026, 10, 29, tzinfo=datetime.UTC)
_EXPECTED_SQL = (
    "SELECT trace_id, span_id, parent_span_id, name, kind,"
    " start_time_unix_nano, end_time_unix_nano,"
    " attributes, dropped_attributes_count, events, dropped_events_count,"
    " status, resource, instrumentation_scope\n"
    "FROM `my-project.trace_spans._AllSpans`\n"
    "WHERE start_time BETWEEN @read_start AND @read_end\n"
    "  AND trace_id IN UNNEST(@trace_ids)\n"
    "ORDER BY start_time_unix_nano, span_id"
)
_EXPECTED_SESSION_SQL = (
    "SELECT DISTINCT JSON_VALUE(attributes, '$.\"gen_ai.conversation.id\"')"
    " AS session_id, trace_id\n"
    "FROM `my-project.trace_spans._AllSpans`\n"
    "WHERE start_time BETWEEN @read_start AND @read_end\n"
    "  AND JSON_VALUE(attributes, '$.\"gen_ai.conversation.id\"')"
    " IN UNNEST(@session_ids)\n"
    "ORDER BY session_id, trace_id"
)


class _RecordingQueryRunner:
    """Yields fixed rows and records each query it is given."""

    def __init__(self, rows: Sequence[Mapping[str, Any]]) -> None:
        """Initializes the runner.

        Args:
            rows: The rows that each query returns.
        """
        self.rows = rows
        self.calls: list[tuple[str, Mapping[str, Any]]] = []

    def __call__(
        self, sql: str, parameters: Mapping[str, Any]
    ) -> Iterator[Mapping[str, Any]]:
        """Records the query and returns a single-use iterator over `self.rows`.

        Returns an iterator (like a real BigQuery result) so a second pass over
        the rows would come back empty.

        Args:
            sql: The SQL text.
            parameters: The query parameters by name.

        Returns:
            A generator over the fixed rows.
        """
        self.calls.append((sql, parameters))
        return (row for row in self.rows)


class _KeyRecordingRow(Mapping[str, Any]):
    """A row that records every key looked up in it, present or not."""

    def __init__(self, row: Mapping[str, Any]) -> None:
        """Initializes the row.

        Args:
            row: The underlying column mapping.
        """
        self.row = row
        self.looked_up: set[str] = set()

    def __getitem__(self, key: str) -> Any:
        """Records `key` and returns its value.

        Records `key` before indexing `self.row`, so `get()` on a missing key
        is recorded too.

        Args:
            key: The column name.

        Returns:
            The column value.

        Raises:
            KeyError: `key` is not in `self.row`.
        """
        self.looked_up.add(key)
        return self.row[key]

    def __iter__(self) -> Iterator[str]:
        """Iterates over the column names.

        Returns:
            An iterator over the column names in `self.row`.
        """
        return iter(self.row)

    def __len__(self) -> int:
        """Counts the columns.

        Returns:
            The number of columns in `self.row`.
        """
        return len(self.row)


def _build_row(span_id: str, **overrides: Any) -> dict[str, Any]:
    """Builds a minimal `_AllSpans` row.

    Args:
        span_id: The span id of the row.
        **overrides: Columns to add or replace.

    Returns:
        The row, with only the columns that the decoder requires.
    """
    row = {
        "trace_id": _TRACE_ID,
        "span_id": span_id,
        "name": "invocation",
        "start_time_unix_nano": 10,
        "end_time_unix_nano": 20,
    }
    row.update(overrides)
    return row


@pytest.mark.parametrize("trace_ids", [[], ()])
def test_no_trace_ids_run_no_query(trace_ids) -> None:
    runner = _RecordingQueryRunner([_build_row("s1")])

    spans = SpanReader(runner, _TABLE).fetch_spans(trace_ids, _START, _END)

    assert spans == []
    assert runner.calls == []


def test_one_query_is_run_with_the_sql_text_and_the_parameters() -> None:
    runner = _RecordingQueryRunner([])

    SpanReader(runner, _TABLE).fetch_spans(("a" * 32, "b" * 32), _START, _END)

    assert runner.calls == [
        (
            _EXPECTED_SQL,
            {
                "trace_ids": ["a" * 32, "b" * 32],
                "read_start": _START,
                "read_end": _END,
            },
        )
    ]


def test_the_query_selects_exactly_the_columns_that_the_decoder_reads() -> None:
    runner = _RecordingQueryRunner([])
    SpanReader(runner, _TABLE).fetch_spans([_TRACE_ID], _START, _END)
    sql = runner.calls[0][0]
    select_list = sql[len("SELECT") : sql.index("FROM")]
    selected = {column.strip() for column in select_list.split(",")}
    row = _KeyRecordingRow(_build_row("s1"))

    SpanRow.from_dict(row)

    assert row.looked_up == selected
    assert set(SPAN_COLUMNS) == selected


def test_decode_spans_deduplicates_by_trace_and_span_id() -> None:
    first = _build_row("s1", name="first")
    duplicate = _build_row("s1", name="duplicate")
    other_trace = _build_row("s1", trace_id="c" * 32, name="other")

    spans = decode_spans([first, duplicate, other_trace])

    assert spans == [SpanRow.from_dict(first), SpanRow.from_dict(other_trace)]


def test_each_row_is_decoded_in_query_order() -> None:
    rows = [
        _build_row("s2", start_time_unix_nano=5),
        _build_row("s1", start_time_unix_nano=7),
    ]

    spans = SpanReader(_RecordingQueryRunner(rows), _TABLE).fetch_spans(
        [_TRACE_ID], _START, _END
    )

    assert spans == [SpanRow.from_dict(row) for row in rows]


def test_a_second_row_of_the_same_span_is_dropped() -> None:
    first = _build_row("s1", receive_time_unix_nano=30)
    copy = _build_row("s1", receive_time_unix_nano=40, name="copy")

    spans = SpanReader(
        _RecordingQueryRunner([first, _build_row("s2"), copy]), _TABLE
    ).fetch_spans([_TRACE_ID], _START, _END)

    assert spans == [
        SpanRow.from_dict(first),
        SpanRow.from_dict(_build_row("s2")),
    ]


def test_the_same_span_id_in_two_traces_is_kept_twice() -> None:
    rows = [_build_row("s1"), _build_row("s1", trace_id="c" * 32)]

    spans = SpanReader(_RecordingQueryRunner(rows), _TABLE).fetch_spans(
        [_TRACE_ID, "c" * 32], _START, _END
    )

    assert [(span.trace_id, span.span_id) for span in spans] == [
        (_TRACE_ID, "s1"),
        ("c" * 32, "s1"),
    ]


@pytest.mark.parametrize(
    "table",
    ["example.com:my-project.trace_spans._AllSpans", "p.d._AllSpans"],
)
def test_a_valid_table_name_is_accepted(table: str) -> None:
    runner = _RecordingQueryRunner([])

    SpanReader(runner, table).fetch_spans([_TRACE_ID], _START, _END)

    assert f"FROM `{table}`\n" in runner.calls[0][0]


@pytest.mark.parametrize(
    "table",
    ["", "project.dataset.spans`; DROP TABLE x; --", "project.data set.t"],
)
def test_an_invalid_table_name_raises(table: str) -> None:
    with pytest.raises(ValueError, match="invalid table name"):
        SpanReader(_RecordingQueryRunner([]), table)


@pytest.mark.parametrize("trace_ids", [[], [_TRACE_ID]])
@pytest.mark.parametrize(
    ("read_start", "read_end"),
    [(_START.replace(tzinfo=None), _END), (_START, _END.replace(tzinfo=None))],
    ids=["naive-start", "naive-end"],
)
def test_a_naive_read_bound_raises_and_runs_no_query(
    trace_ids, read_start, read_end
) -> None:
    runner = _RecordingQueryRunner([_build_row("s1")])

    with pytest.raises(ValueError, match="UTC offset"):
        SpanReader(runner, _TABLE).fetch_spans(trace_ids, read_start, read_end)
    assert runner.calls == []


def test_a_malformed_row_raises() -> None:
    row = _build_row("s1", start_time_unix_nano="not a number")

    with pytest.raises(ValueError, match="start_time_unix_nano"):
        SpanReader(_RecordingQueryRunner([row]), _TABLE).fetch_spans(
            [_TRACE_ID], _START, _END
        )


@pytest.mark.parametrize("session_ids", [[], ()])
def test_no_session_ids_run_no_session_query(session_ids) -> None:
    runner = _RecordingQueryRunner([{"session_id": "s", "trace_id": _TRACE_ID}])

    trace_ids = SpanReader(runner, _TABLE).fetch_session_trace_ids(
        session_ids, _START, _END
    )

    assert trace_ids == {}
    assert runner.calls == []


def test_one_session_query_is_run_with_the_sql_text_and_the_parameters() -> (
    None
):
    runner = _RecordingQueryRunner([])

    SpanReader(runner, _TABLE).fetch_session_trace_ids(
        ("session-a", "session-b"), _START, _END
    )

    assert runner.calls == [
        (
            _EXPECTED_SESSION_SQL,
            {
                "session_ids": ["session-a", "session-b"],
                "read_start": _START,
                "read_end": _END,
            },
        )
    ]


def test_the_trace_ids_are_grouped_by_session_in_row_order() -> None:
    rows = [
        {"session_id": "session-a", "trace_id": "a" * 32},
        {"session_id": "session-a", "trace_id": "b" * 32},
        {"session_id": "session-b", "trace_id": "c" * 32},
    ]

    trace_ids = SpanReader(
        _RecordingQueryRunner(rows), _TABLE
    ).fetch_session_trace_ids(
        ["session-a", "session-b", "session-c"], _START, _END
    )

    assert trace_ids == {
        "session-a": ["a" * 32, "b" * 32],
        "session-b": ["c" * 32],
    }
    assert list(trace_ids) == ["session-a", "session-b"]


@pytest.mark.parametrize("session_ids", [[], ["session-a"]])
@pytest.mark.parametrize(
    ("read_start", "read_end"),
    [(_START.replace(tzinfo=None), _END), (_START, _END.replace(tzinfo=None))],
    ids=["naive-start", "naive-end"],
)
def test_a_naive_read_bound_of_the_session_query_raises_and_runs_no_query(
    session_ids, read_start, read_end
) -> None:
    runner = _RecordingQueryRunner([])

    with pytest.raises(ValueError, match="UTC offset"):
        SpanReader(runner, _TABLE).fetch_session_trace_ids(
            session_ids, read_start, read_end
        )
    assert runner.calls == []
