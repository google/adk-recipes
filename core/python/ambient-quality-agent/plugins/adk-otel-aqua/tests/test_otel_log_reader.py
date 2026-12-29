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

"""Tests for reading Cloud Logging entries through an injected lister."""

from __future__ import annotations

import datetime
from collections.abc import Iterator, Mapping, Sequence
from typing import Any

import pytest
from adk_otel_aqua import LogReader, LogRow

_PROJECT = "my-project"
_START = datetime.datetime(2026, 10, 28, tzinfo=datetime.UTC)
_END = datetime.datetime(2026, 10, 29, tzinfo=datetime.UTC)
_TIMESTAMP_CLAUSES = (
    ' AND timestamp>="2026-10-28T00:00:00+00:00"'
    ' AND timestamp<="2026-10-29T00:00:00+00:00"'
)


class _RecordingLister:
    """Yields entries for each filter and records each filter it is given."""

    def __init__(
        self, entries_per_call: Sequence[Sequence[Mapping[str, Any]]]
    ) -> None:
        """Initializes the lister.

        Args:
            entries_per_call: The entries that each call returns, in call
                order. Calls past the end return no entries.
        """
        self.entries_per_call = entries_per_call
        self.filters: list[str] = []

    def __call__(self, log_filter: str) -> Iterator[Mapping[str, Any]]:
        """Records the filter and returns a single-use iterator over this call's entries.

        Returns an iterator (like a real paged listing) so a second pass over
        the entries would come back empty.

        Args:
            log_filter: The Logging query filter.

        Returns:
            A generator over the entries of this call.
        """
        self.filters.append(log_filter)
        index = len(self.filters) - 1
        entries = self.entries_per_call[index : index + 1]
        return (entry for call_entries in entries for entry in call_entries)


def _build_entry(trace_id: str, **overrides: Any) -> dict[str, Any]:
    """Builds a Cloud Logging entry as `entries.list` returns it.

    Args:
        trace_id: The trace id of the entry.
        **overrides: Fields to add or replace.

    Returns:
        The entry, keyed by camelCase field name.
    """
    entry = {
        "logName": "projects/my-project/logs/gen_ai.choice",
        "timestamp": "2026-10-28T12:00:00.123456789Z",
        "labels": {"event.name": "gen_ai.choice"},
        "trace": trace_id,
        "spanId": "b7ad6b7169203331",
    }
    entry.update(overrides)
    return entry


@pytest.mark.parametrize("trace_ids", [[], ()])
def test_no_trace_ids_make_no_request(trace_ids) -> None:
    lister = _RecordingLister([[_build_entry("a" * 32)]])

    logs = LogReader(lister, _PROJECT).fetch_logs(trace_ids, _START, _END)

    assert logs == []
    assert lister.filters == []


def test_the_filter_names_both_forms_of_each_trace_id() -> None:
    lister = _RecordingLister([])

    LogReader(lister, _PROJECT).fetch_logs(["a" * 32, "b" * 32], _START, _END)

    assert lister.filters == [
        'spanId!=""'
        f' AND trace=("{"a" * 32}" OR "projects/my-project/traces/{"a" * 32}"'
        f' OR "{"b" * 32}" OR "projects/my-project/traces/{"b" * 32}")'
        ' AND timestamp>="2026-10-28T00:00:00+00:00"'
        ' AND timestamp<="2026-10-29T00:00:00+00:00"'
    ]


def test_each_entry_is_decoded_in_lister_order() -> None:
    entries = [
        _build_entry("b" * 32, spanId="0000000000000002"),
        _build_entry("a" * 32, spanId="0000000000000001"),
    ]

    logs = LogReader(_RecordingLister([entries]), _PROJECT).fetch_logs(
        ["a" * 32, "b" * 32], _START, _END
    )

    assert logs == [LogRow.from_log_entry(entry) for entry in entries]


@pytest.mark.parametrize(
    ("id_count", "group_sizes"),
    [
        (100, [100]),
        (101, [100, 1]),
        (200, [100, 100]),
        (201, [100, 100, 1]),
        (250, [100, 100, 50]),
    ],
)
def test_trace_ids_are_requested_in_groups_of_100(
    id_count: int, group_sizes: list[int]
) -> None:
    project_id = "p" * 30
    trace_ids = [f"{number:032x}" for number in range(1, id_count + 1)]
    starts = [sum(group_sizes[:index]) for index in range(len(group_sizes))]
    lister = _RecordingLister(
        [[_build_entry(trace_ids[start])] for start in starts]
    )

    logs = LogReader(lister, project_id).fetch_logs(trace_ids, _START, _END)

    assert len(lister.filters) == len(group_sizes)
    for log_filter, start, size in zip(
        lister.filters, starts, group_sizes, strict=True
    ):
        assert len(log_filter) <= 20_000
        assert log_filter.endswith(_TIMESTAMP_CLAUSES)
        assert log_filter.count(f"projects/{project_id}/traces/") == size
        assert f'"{trace_ids[start]}"' in log_filter
        assert f'"{trace_ids[start + size - 1]}"' in log_filter
    assert [log.trace_id for log in logs] == [trace_ids[s] for s in starts]


def test_an_id_repeated_across_groups_returns_each_entry_once() -> None:
    trace_ids = [f"{number:032x}" for number in range(1, 101)]
    lister = _RecordingLister([[_build_entry(trace_ids[0])]])

    logs = LogReader(lister, _PROJECT).fetch_logs(
        [*trace_ids, trace_ids[0]], _START, _END
    )

    assert len(lister.filters) == 1
    assert [log.trace_id for log in logs] == [trace_ids[0]]


@pytest.mark.parametrize(
    "trace_id",
    [
        "A" * 32,
        "a" * 31,
        "a" * 33,
        "g" * 32,
        f'{"a" * 30}" OR "',
        f"projects/my-project/traces/{'a' * 32}",
    ],
)
def test_an_invalid_trace_id_raises_before_any_request(trace_id: str) -> None:
    lister = _RecordingLister([])

    with pytest.raises(ValueError, match="invalid trace id"):
        LogReader(lister, _PROJECT).fetch_logs(
            ["b" * 32, trace_id], _START, _END
        )
    assert lister.filters == []


def test_an_invalid_trace_id_in_a_later_group_makes_no_request() -> None:
    trace_ids = [f"{number:032x}" for number in range(1, 150)]
    lister = _RecordingLister([])

    with pytest.raises(ValueError, match="invalid trace id"):
        LogReader(lister, _PROJECT).fetch_logs(
            [*trace_ids, "not-a-trace-id"], _START, _END
        )
    assert lister.filters == []


@pytest.mark.parametrize(
    "project_id", ["", 'p" OR "x', "My-Project", "my project"]
)
def test_an_invalid_project_id_raises(project_id: str) -> None:
    with pytest.raises(ValueError, match="invalid project id"):
        LogReader(_RecordingLister([]), project_id)


def test_a_domain_scoped_project_id_is_accepted() -> None:
    lister = _RecordingLister([])

    LogReader(lister, "example.com:my-project").fetch_logs(
        ["a" * 32], _START, _END
    )

    assert "projects/example.com:my-project/traces/" in lister.filters[0]


@pytest.mark.parametrize("trace_ids", [[], ["a" * 32]])
@pytest.mark.parametrize(
    ("read_start", "read_end"),
    [(_START.replace(tzinfo=None), _END), (_START, _END.replace(tzinfo=None))],
    ids=["naive-start", "naive-end"],
)
def test_a_naive_read_bound_raises_and_makes_no_request(
    trace_ids, read_start, read_end
) -> None:
    lister = _RecordingLister([])

    with pytest.raises(ValueError, match="UTC offset"):
        LogReader(lister, _PROJECT).fetch_logs(trace_ids, read_start, read_end)
    assert lister.filters == []


def test_a_malformed_entry_raises() -> None:
    entry = _build_entry("a" * 32, timestamp="yesterday")

    with pytest.raises(ValueError, match="timestamp"):
        LogReader(_RecordingLister([[entry]]), _PROJECT).fetch_logs(
            ["a" * 32], _START, _END
        )
