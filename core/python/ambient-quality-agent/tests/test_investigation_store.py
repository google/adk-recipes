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

"""Tests for `BigQueryInvestigationStore`'s plumbing (offline, no BigQuery).

Asserts on the rows it loads and the SQL it emits. The lifecycle driving it --
who may create an investigation, what a status transition implies -- belongs to the
registry and is covered by `test_investigation_run`, which drives the same store
over an in-memory row list.
"""

from __future__ import annotations

import datetime as dt
import json
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent.tools.investigations.bigquery_store import (
    EVENT_WRITE_TIMEOUT_SECONDS,
    EVENTS_TABLE,
    INVESTIGATIONS_TABLE,
    BigQueryInvestigationStore,
)
from ambient_quality_agent.tools.investigations.models import (
    NON_AMBIENT_TRIGGER_TYPES,
    Investigation,
    InvestigationCounters,
    InvestigationStatus,
    counter_to_key,
    list_snapshot_columns,
)
from ambient_quality_agent.tools.investigations.store import (
    IN_FLIGHT_HORIZON_HOURS,
)

from .conftest import make_config

_PROJECT = "test-project"
_DATASET = "aqua_insights"
_TABLE_REF = f"{_PROJECT}.{_DATASET}.{INVESTIGATIONS_TABLE}"
_EVENTS_REF = f"{_PROJECT}.{_DATASET}.{EVENTS_TABLE}"


def _store(client: mock.MagicMock) -> BigQueryInvestigationStore:
    return BigQueryInvestigationStore(
        client=client, project_id=_PROJECT, dataset=_DATASET
    )


def _loaded_rows(client: mock.MagicMock) -> list[dict[str, Any]]:
    """Collects all row dictionaries passed to load_table_from_json calls.

    Args:
        client: Mock BigQuery client.

    Returns:
        List of loaded row dictionaries in call order.
    """
    return [
        row
        for call in client.load_table_from_json.call_args_list
        for row in call.args[0]
    ]


def _loaded_table(client: mock.MagicMock) -> str:
    """Extracts destination table reference from the most recent load job.

    Args:
        client: Mock BigQuery client.

    Returns:
        Destination table reference string.
    """
    return client.load_table_from_json.call_args.args[1]


def _query_call(client: mock.MagicMock) -> tuple[str, dict[str, Any]]:
    """Extract SQL query string and bound parameters from the last client.query call.

    Args:
        client: Mock BigQuery client.

    Returns:
        Tuple of (sql_query, parameters_dict).
    """
    call = client.query.call_args
    params = {
        p.name: list(p.values) if hasattr(p, "values") else p.value
        for p in call.kwargs["job_config"].query_parameters
    }
    return call.args[0], params


def _row(**overrides: Any) -> dict[str, Any]:
    """Builds a mock BigQuery row with TIMESTAMP fields converted to datetimes.

    Args:
        **overrides: Field values to override defaults.

    Returns:
        Row dictionary matching BigQuery client output format.
    """
    row = {
        "investigation_id": "r1",
        "created_at": dt.datetime(2026, 6, 1, tzinfo=dt.UTC),
        "updated_at": dt.datetime(2026, 6, 1, tzinfo=dt.UTC),
    }
    row.update(overrides)
    return row


def test_append_writes_the_whole_record_as_one_row() -> None:
    client = mock.MagicMock()
    stored = _store(client).append(
        Investigation(
            investigation_id="r1",
            observed_agent_key="watched",
            metrics={"multi_turn": ["task_success"]},
            budget_per_metric=10,
            status=InvestigationStatus.RUNNING,
        )
    )

    assert _loaded_table(client) == _TABLE_REF
    (row,) = _loaded_rows(client)
    assert row["run_id"] == "r1"
    assert row["observed_agent_name"] == "watched"
    assert row["budget_per_metric"] == 10
    assert row["status"] == "running"
    # JSON columns go in as JSON text, the convention the insight tables use.
    assert json.loads(row["metrics"]) == {"multi_turn": ["task_success"]}
    # Restamped, which is what makes this snapshot the newest of its investigation.
    assert row["updated_at"] == stored.updated_at
    # Appending reads nothing: the caller brought the whole record.
    client.query.assert_not_called()


def test_append_keeps_the_events_out_of_the_snapshot() -> None:
    client = mock.MagicMock()
    _store(client).append(Investigation(investigation_id="r1"))

    (row,) = _loaded_rows(client)
    assert "events" not in row


def test_append_drops_the_events_from_the_stored_summary() -> None:
    client = mock.MagicMock()
    _store(client).append(
        Investigation(
            investigation_id="r1",
            summary={"metrics_passed": 1, "events": ["a\n"]},
        )
    )

    (row,) = _loaded_rows(client)
    assert json.loads(row["summary"]) == {"metrics_passed": 1}


def test_append_event_writes_one_row_to_the_events_table() -> None:
    client = mock.MagicMock()
    _store(client).append_event("r1", "**step**\n", source="init")

    assert _loaded_table(client) == _EVENTS_REF
    (row,) = _loaded_rows(client)
    assert row["run_id"] == "r1"
    assert row["text"] == "**step**\n"
    assert row["source"] == "init"
    assert row["created_at"]
    # An event is the event: no investigation columns ride along with it.
    assert "status" not in row and "observed_agent_name" not in row
    # And it reads nothing first, which is what makes it cheap in a node.
    client.query.assert_not_called()


def test_an_event_waits_a_bounded_time_for_its_load_job() -> None:
    """A node writes its events while it works, some under a lock: a stalled
    load job must cost the event, not wedge the node."""
    client = mock.MagicMock()
    _store(client).append_event("r1", "**step**\n", source="init")

    client.load_table_from_json.return_value.result.assert_called_once_with(
        timeout=EVENT_WRITE_TIMEOUT_SECONDS
    )


def test_a_snapshot_waits_for_its_load_job() -> None:
    """A snapshot is the investigation's record, so its write is not given
    up on."""
    client = mock.MagicMock()
    _store(client).append(Investigation(investigation_id="r1"))

    client.load_table_from_json.return_value.result.assert_called_once_with(
        timeout=None
    )


def test_get_asks_bigquery_for_the_newest_snapshot_and_the_events() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.side_effect = [
        [_row(status="running")],
        [
            {
                "investigation_id": "r1",
                "created_at": dt.datetime(2026, 6, 1, tzinfo=dt.UTC),
                "text": "step\n",
                "source": "init",
            }
        ],
    ]

    record = _store(client).get("r1")

    snapshot_sql = client.query.call_args_list[0].args[0]
    events_sql = client.query.call_args_list[1].args[0]
    assert f"FROM `{_TABLE_REF}`" in snapshot_sql
    assert "ORDER BY updated_at DESC LIMIT 1" in snapshot_sql
    assert "SELECT *" not in snapshot_sql
    assert f"FROM `{_EVENTS_REF}`" in events_sql
    assert "ORDER BY created_at" in events_sql
    assert record is not None
    assert record.status == InvestigationStatus.RUNNING
    assert [e.text for e in record.events] == ["step\n"]


def test_get_without_events_does_not_query_for_them() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [_row(status="running")]

    record = _store(client).get("r1", include_events=False)

    assert client.query.call_count == 1
    assert record is not None and record.events == []


def test_get_on_an_unknown_run_is_none() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []
    assert _store(client).get("nope") is None


def test_latest_stage_events_read_one_row_per_named_investigation() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {
            "investigation_id": "r1",
            "created_at": dt.datetime(2026, 6, 1, tzinfo=dt.UTC),
            "text": "Session review: 2/7 trajectories, 1 finding",
            "source": "stage",
        }
    ]

    events = _store(client).list_latest_stage_events(["r1", "r2"])

    sql, params = _query_call(client)
    assert f"FROM `{_EVENTS_REF}`" in sql
    assert "run_id IN UNNEST(@investigation_ids)" in sql
    assert "source = @source" in sql
    assert (
        "QUALIFY ROW_NUMBER() OVER (PARTITION BY run_id ORDER BY created_at DESC) = 1"
        in sql
    )
    assert params == {"investigation_ids": ["r1", "r2"], "source": "stage"}
    assert [(e.investigation_id, e.text) for e in events] == [
        ("r1", "Session review: 2/7 trajectories, 1 finding")
    ]


def test_latest_stage_events_of_no_investigation_cost_no_query() -> None:
    client = mock.MagicMock()

    assert _store(client).list_latest_stage_events([]) == []
    client.query.assert_not_called()


def test_list_recent_takes_one_snapshot_per_run_and_skips_the_config() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [_row(status="done")]

    _store(client).list_recent(limit=7)

    sql, params = _query_call(client)
    assert (
        "QUALIFY ROW_NUMBER() OVER (PARTITION BY run_id ORDER BY updated_at DESC) = 1"
        in sql
    )
    assert "ORDER BY created_at DESC" in sql
    assert params == {"limit": 7}
    # The heavy column stays out of the list read, and so does the other table.
    assert "effective_config" not in sql
    assert _EVENTS_REF not in sql


def test_list_recent_filters_status_after_picking_the_newest_snapshot() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).list_recent(status=InvestigationStatus.DONE)

    sql, params = _query_call(client)
    # The filter sits outside the QUALIFY subquery, so an investigation that has moved on
    # is absent rather than matched on a superseded snapshot.
    assert sql.index("QUALIFY") < sql.index("status = @status")
    assert params["status"] == "done"


def test_list_recent_returns_oldest_first() -> None:
    client = mock.MagicMock()
    # BigQuery orders newest first (the LIMIT needs it); the store flips them.
    client.query.return_value.result.return_value = [
        _row(
            investigation_id="new",
            created_at=dt.datetime(2026, 6, 2, tzinfo=dt.UTC),
        ),
        _row(
            investigation_id="old",
            created_at=dt.datetime(2026, 6, 1, tzinfo=dt.UTC),
        ),
    ]

    records = _store(client).list_recent()

    assert [r.investigation_id for r in records] == ["old", "new"]


def _extract_query_calls(
    client: mock.MagicMock,
) -> list[tuple[str, dict[str, Any]]]:
    """Extracts the SQL and the bound parameters of every statement issued.

    Args:
        client: Mock BigQuery client.

    Returns:
        One (sql, parameters) tuple per statement, in order.
    """
    return [
        (
            call.args[0],
            {
                p.name: list(p.values) if hasattr(p, "values") else p.value
                for p in call.kwargs["job_config"].query_parameters
            },
        )
        for call in client.query.call_args_list
    ]


def test_a_page_is_a_narrow_count_and_then_the_page() -> None:
    """The count reads three columns of each newest snapshot; the page reads
    the full rows of its own rows only, with no window over all of them."""
    client = mock.MagicMock()
    client.query.return_value.result.side_effect = [
        [{"total": 9}],
        [
            _row(
                investigation_id="new",
                created_at=dt.datetime(2026, 6, 2, tzinfo=dt.UTC),
            ),
            _row(
                investigation_id="old",
                created_at=dt.datetime(2026, 6, 1, tzinfo=dt.UTC),
            ),
        ],
    ]

    records, total = _store(client).list_recent_page(
        statuses=[InvestigationStatus.FAILED, InvestigationStatus.RUNNING],
        limit=2,
        offset=4,
        window_start="2026-08-01T00:00:00+00:00",
    )

    (count_sql, count_params), (sql, params) = _extract_query_calls(client)
    filters = {
        "statuses": ["failed", "running"],
        "window_start": dt.datetime(2026, 8, 1, tzinfo=dt.UTC),
    }
    where = "WHERE status IN UNNEST(@statuses) AND window_end >= @window_start"
    assert "SELECT COUNT(*) AS total FROM (" in count_sql
    assert "SELECT run_id, status, window_end\n" in count_sql
    assert "LIMIT" not in count_sql and "ORDER BY created_at" not in count_sql
    assert count_sql.index("QUALIFY") < count_sql.index(where)
    assert count_params == filters
    assert "COUNT(" not in sql and "OVER ()" not in sql
    assert "ORDER BY created_at DESC, investigation_id DESC" in sql
    assert "LIMIT @limit OFFSET @offset" in sql
    # The filters sit outside the QUALIFY and before the page, so they test
    # the newest snapshot, in the count and in the page alike.
    assert sql.index("QUALIFY") < sql.index(where) < sql.index("LIMIT @limit")
    assert params == {**filters, "limit": 2, "offset": 4}
    assert "effective_config" not in sql
    # BigQuery orders newest first; the store flips the page.
    assert [r.investigation_id for r in records] == ["old", "new"]
    assert total == 9


@pytest.mark.parametrize(
    ("limit", "offset"),
    [(3, 30), (3, 7), (0, 0), (0, 3), (-2, 0), (3, 2**63 - 1)],
    ids=[
        "past the end",
        "at the end",
        "no row asked for",
        "no row asked for, later page",
        "negative limit",
        "largest offset",
    ],
)
def test_a_page_that_can_hold_no_row_costs_one_statement(
    limit: int, offset: int
) -> None:
    """The count answers; the page statement is not issued, so an offset past
    the end never reaches `LIMIT ... OFFSET`."""
    client = mock.MagicMock()
    client.query.return_value.result.side_effect = [[{"total": 7}]]

    records, total = _store(client).list_recent_page(
        statuses=[InvestigationStatus.DONE], limit=limit, offset=offset
    )

    assert (records, total) == ([], 7)
    ((sql, params),) = _extract_query_calls(client)
    assert "SELECT COUNT(*) AS total FROM (" in sql
    assert params == {"statuses": ["done"]}


def test_a_page_of_no_match_costs_one_statement() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.side_effect = [[{"total": 0}]]

    assert _store(client).list_recent_page() == ([], 0)
    ((sql, params),) = _extract_query_calls(client)
    assert "WHERE" not in sql
    assert params == {}


def test_the_last_row_is_still_read() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.side_effect = [
        [{"total": 7}],
        [_row(investigation_id="oldest")],
    ]

    records, total = _store(client).list_recent_page(limit=3, offset=6)

    assert [r.investigation_id for r in records] == ["oldest"]
    assert total == 7
    assert client.query.call_count == 2


# --- counters ------------------------------------------------------------------


def test_append_writes_every_counter_as_json() -> None:
    client = mock.MagicMock()
    _store(client).append(
        Investigation(
            investigation_id="r1", counters={"trajectories_scanned": 12}
        )
    )

    (row,) = _loaded_rows(client)
    stored = json.loads(row["counters"])
    assert stored["traces_scanned"] == 12
    # Every counter is written, not just the one that was set, so the totals
    # query finds the same keys on every investigation.
    assert stored["clusters_created"] == 0


def test_counters_read_back_from_the_stored_json() -> None:
    """The column holds the eight trajectory counters under `traces_*` keys,
    and a stored row reads back into the `trajectories_*` fields."""
    record = Investigation.model_validate(
        {"investigation_id": "r1", "counters": '{"traces_ingested": 4}'}
    )
    assert record.counters.trajectories_ingested == 4


def test_the_api_and_the_store_name_a_counter_differently() -> None:
    """Only the BigQuery store dumps by alias; everything else, the API and the
    in-memory store included, sees the field names."""
    counters = InvestigationCounters(trajectories_scanned=3)

    assert counters.model_dump()["trajectories_scanned"] == 3
    assert counters.model_dump(by_alias=True)["traces_scanned"] == 3
    assert counter_to_key("trajectories_scanned") == "traces_scanned"
    assert counter_to_key("insights_created") == "insights_created"


def test_format_investigation_survives_counters_copied_on_as_a_plain_dict() -> (
    None
):
    """`model_copy(update=...)` does not coerce, and the alert logger copies the
    very changes `execute_investigation` writes -- a plain ``counters`` dict --
    onto the record before formatting it.

    Reaching for `.model_dump()` on that dict raised inside the one caller that
    wraps this in a try/except, so a finished investigation logged "could not log run for
    alerting" and its email was never sent. Silent by construction: the guard
    that keeps a logging fault from failing the investigation also hid this.
    """
    from ambient_quality_agent.core.investigation.model import (
        format_investigation,
    )

    record = Investigation(investigation_id="r1").model_copy(
        update={"counters": {"insights_created": 1}}
    )

    view = format_investigation(record)

    assert view["counters"]["insights_created"] == 1
    assert view["counters"]["trajectories_scanned"] == 0


def test_a_run_recorded_without_counters_reads_as_zero() -> None:
    """A snapshot predating the column, or one whose payload will not parse,
    counted nothing -- which is a zeroed model, not a validation error."""
    without = Investigation.model_validate({"investigation_id": "r1"})
    unparseable = Investigation.model_validate(
        {"investigation_id": "r1", "counters": "{not json"}
    )
    assert without.counters.trajectories_scanned == 0
    assert unparseable.counters.trajectories_scanned == 0


def test_totals_sums_every_counter_over_one_snapshot_per_run() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {
            "investigations": 2,
            "trajectories_scanned": 30,
            "trajectories_ingested": 9,
        }
    ]

    totals, _ = _store(client).sum_counters()

    sql, params = _query_call(client)
    assert params == {}
    # One row per investigation before summing, or an investigation updated five times would count
    # its counters five times over.
    assert (
        "QUALIFY ROW_NUMBER() OVER (PARTITION BY run_id ORDER BY updated_at DESC) = 1"
        in sql
    )
    assert (
        "SUM(COALESCE(SAFE_CAST(JSON_VALUE(counters, '$.traces_scanned')" in sql
    )
    # Every declared counter is summed, so adding one needs no change here.
    for name in InvestigationCounters.model_fields:
        assert f"AS {name}" in sql
    assert totals == {
        "investigations": 2,
        "trajectories_scanned": 30,
        "trajectories_ingested": 9,
    }


def test_totals_unwraps_a_counters_column_stored_as_json_text() -> None:
    """`_record_to_row` writes JSON columns as JSON *text*, so the column holds a JSON
    string and not an object -- and reading a field straight out of it returns
    NULL rather than failing, which sums to a plausible-looking zero.

    Measured against a deployed table on 2026-08-19: `JSON_TYPE(counters)` was
    `string`, `JSON_VALUE(counters, '$.traces_scanned')` was NULL, and the
    unwrapped read was `1`, while the investigation's own record showed the right counts
    all along -- the Python read path decodes the double encoding and this
    query is the only thing that reads a JSON column in SQL.
    """
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).sum_counters()

    sql, _ = _query_call(client)
    # One unwrap in the subquery, so the sums above can stay simple. The
    # COALESCE keeps it working on a column that holds a real object.
    assert (
        "COALESCE(SAFE.PARSE_JSON(JSON_VALUE(counters)), counters) AS counters"
        in sql
    )


def test_totals_on_an_empty_table_is_zero_everywhere() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    totals, _ = _store(client).sum_counters()

    assert totals["investigations"] == 0
    assert set(totals) == {
        "investigations",
        *InvestigationCounters.model_fields,
    }


def test_the_mark_excludes_every_run_that_covered_nothing() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {"mark": dt.datetime(2026, 6, 1, 4, tzinfo=dt.UTC)}
    ]

    mark = _store(client).get_last_finished_window_end("watched")

    sql, params = _query_call(client)
    # Filter outside the QUALIFY subquery to evaluate each run on its latest snapshot.
    assert sql.index("QUALIFY") < sql.index("WHERE status = @status")
    for clause in (
        "NOT dry_run",
        "trigger_type NOT IN UNNEST(@non_ambient)",
        "observed_agent_name = @agent",
    ):
        assert clause in sql
    assert params == {
        "status": "done",
        "agent": "watched",
        "non_ambient": ["custom", "manual"],
    }
    assert mark == "2026-06-01T04:00:00+00:00"


def test_the_mark_ignores_the_windows_a_person_named() -> None:
    """Verify get_last_finished_window_end ignores non-ambient trigger types."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"mark": None}]

    _store(client).get_last_finished_window_end("watched")

    _, params = _query_call(client)
    assert set(params["non_ambient"]) == set(NON_AMBIENT_TRIGGER_TYPES)


def test_counting_the_runs_in_flight_counts_only_pending_and_running() -> None:
    """Finished investigations are over, and a scheduled one has not been handed work."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"in_flight": 2}]

    assert _store(client).count_in_flight("watched") == 2

    sql, params = _query_call(client)
    # Deduplicate by run_id using QUALIFY to evaluate only the latest snapshot per investigation.
    assert sql.index("QUALIFY") < sql.index(
        "WHERE observed_agent_name = @agent"
    )
    assert "status IN UNNEST(@in_flight)" in sql
    assert set(params["in_flight"]) == {"pending", "running"}
    assert params["agent"] == "watched"


def test_overdue_scheduled_runs_are_read_off_the_newest_snapshot() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"run_id": "late"}]

    assert _store(client).list_overdue_scheduled(grace_minutes=60) == ["late"]

    sql, params = _query_call(client)
    # An investigation that left `scheduled` must not match on its older snapshot.
    assert sql.index("QUALIFY") < sql.index("WHERE status = @status")
    assert "due_at < @deadline" in sql
    assert params["status"] == InvestigationStatus.SCHEDULED.value
    age = dt.datetime.now(tz=dt.UTC) - params["deadline"]
    assert abs(age - dt.timedelta(minutes=60)) < dt.timedelta(seconds=5)


def test_a_run_stuck_running_stops_counting_after_a_day() -> None:
    """Verify abandoned in-flight runs older than IN_FLIGHT_HORIZON_HOURS are excluded from count."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"in_flight": 0}]

    _store(client).count_in_flight("watched")

    sql, params = _query_call(client)
    assert "updated_at >= @since" in sql
    # BigQuery TIMESTAMP query parameters store datetime objects.
    age = dt.datetime.now(tz=dt.UTC) - params["since"]
    assert abs(
        age - dt.timedelta(hours=IN_FLIGHT_HORIZON_HOURS)
    ) < dt.timedelta(seconds=5)


def test_nothing_in_flight_counts_as_zero() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"in_flight": None}]

    assert _store(client).count_in_flight("watched") == 0


def test_the_mark_is_none_when_no_run_has_finished() -> None:
    client = mock.MagicMock()
    # An aggregate query over empty results returns a single NULL row.
    client.query.return_value.result.return_value = [{"mark": None}]

    assert _store(client).get_last_finished_window_end("watched") is None


def test_the_mark_query_names_only_real_columns() -> None:
    # The query spells its columns out, so a rename in the schema has to fail
    # here rather than in a deployed query nothing runs until the next trigger.
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"mark": None}]

    _store(client).get_last_finished_window_end("watched")

    sql, _ = _query_call(client)
    for column in (
        "window_end",
        "status",
        "dry_run",
        "trigger_type",
        "observed_agent_name",
    ):
        assert column in list_snapshot_columns(), column
        assert column in sql, column


def test_totals_can_be_scoped_to_a_period() -> None:
    """Scoping in SQL is the whole point: summed off `list_recent` a period
    would stop at the fifty most recent sweeps, so on a busy deployment "the
    last week" would quietly be the last few hours."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [{"investigations": 3}]

    _store(client).sum_counters(
        window_start="2026-08-01T00:00:00+00:00",
        window_end="2026-08-08T00:00:00+00:00",
    )

    sql, params = _query_call(client)
    assert "window_end >= @window_start" in sql
    assert "window_end <= @window_end" in sql
    # Bound as TIMESTAMP, so the client parses the ISO text into an instant --
    # which is what makes the comparison a time comparison and not a string one.
    assert params == {
        "window_start": dt.datetime(2026, 8, 1, tzinfo=dt.UTC),
        "window_end": dt.datetime(2026, 8, 8, tzinfo=dt.UTC),
    }
    # Applied outside the QUALIFY, so the period selects runs by their window
    # instead of letting a superseded snapshot stand in for an investigation that has since
    # moved out of it.
    assert sql.index("WHERE window_end >=") > sql.index("QUALIFY ROW_NUMBER()")


def test_totals_report_the_span_the_counted_runs_cover() -> None:
    """Not the period that was asked for: a week's window over a three-day-old
    deployment covers three days, and figures labelled with the request would
    claim a quiet week where there was only an empty one."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {
            "investigations": 2,
            "covered_start": dt.datetime(2026, 8, 6, tzinfo=dt.UTC),
            "covered_end": dt.datetime(2026, 8, 7, tzinfo=dt.UTC),
            "trajectories_scanned": 30,
        }
    ]

    totals, covered = _store(client).sum_counters(
        window_start="2026-08-01T00:00:00+00:00"
    )

    assert covered == {
        "start": "2026-08-06T00:00:00+00:00",
        "end": "2026-08-07T00:00:00+00:00",
    }
    # They are aggregates, not counters, so they stay out of the summed mapping.
    assert "covered_start" not in totals
    assert totals["trajectories_scanned"] == 30


def test_totals_over_nothing_cover_nothing() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {"investigations": 0, "covered_start": None, "covered_end": None}
    ]

    totals, covered = _store(client).sum_counters()

    assert totals["investigations"] == 0
    assert covered == {"start": None, "end": None}


def test_totals_takes_either_bound_on_its_own() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).sum_counters(window_start="2026-08-01T00:00:00+00:00")

    sql, params = _query_call(client)
    assert "window_end >= @window_start" in sql
    assert "@window_end" not in sql
    assert set(params) == {"window_start"}

    _store(client).sum_counters(window_end="2026-08-08T00:00:00+00:00")

    sql, params = _query_call(client)
    assert "window_end <= @window_end" in sql
    assert "@window_start" not in sql
    assert set(params) == {"window_end"}


def test_unscoped_totals_filter_on_nothing() -> None:
    """No period means every investigation, the ones that never derived a window
    included -- a WHERE here would silently drop them."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).sum_counters()

    sql, params = _query_call(client)
    assert "WHERE" not in sql
    assert params == {}


def test_list_recent_can_be_scoped_to_a_period() -> None:
    """The list and the totals answer for the same span, so a dashboard with one
    period control cannot show rows from a wider window than its figures."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).list_recent(
        window_start="2026-08-01T00:00:00+00:00",
        window_end="2026-08-08T00:00:00+00:00",
    )

    sql, params = _query_call(client)
    assert "window_end >= @window_start" in sql
    assert "window_end <= @window_end" in sql
    assert params["window_start"] == dt.datetime(2026, 8, 1, tzinfo=dt.UTC)
    assert params["window_end"] == dt.datetime(2026, 8, 8, tzinfo=dt.UTC)
    # Outside the QUALIFY for the same reason `totals` puts it there: filtering
    # inside would let a superseded snapshot represent an investigation whose current one
    # has moved out of the period.
    assert sql.index("WHERE") > sql.index("QUALIFY ROW_NUMBER()")


def test_list_recent_applies_the_period_before_the_limit() -> None:
    """A period wide enough to hold more than one page yields its most recent
    page. Ordering LIMIT before the window would instead page the whole table
    and then filter, so a busy deployment could return nothing for a period it
    has plenty of runs in."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).list_recent(window_start="2026-08-01T00:00:00+00:00")

    sql, _ = _query_call(client)
    assert sql.index("WHERE") < sql.index("LIMIT @limit")


def test_list_recent_combines_a_status_with_a_period() -> None:
    """Verifies that status and window filters are combined in a single WHERE clause."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).list_recent(
        status=InvestigationStatus.DONE,
        window_start="2026-08-01T00:00:00+00:00",
    )

    sql, params = _query_call(client)
    assert "status = @status" in sql
    assert "window_end >= @window_start" in sql
    assert params["status"] == InvestigationStatus.DONE.value
    assert params["window_start"] == dt.datetime(2026, 8, 1, tzinfo=dt.UTC)


def test_list_recent_without_a_period_has_no_window_filter() -> None:
    """No period means every investigation, including those that never derived a window
    -- which a bounded comparison would silently drop."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).list_recent()

    sql, params = _query_call(client)
    # `window_end` is a selected column, so the absence worth asserting is the
    # comparison against it, and the WHERE that would carry it.
    assert "window_end >=" not in sql
    assert "window_end <=" not in sql
    assert "WHERE" not in sql
    assert set(params) == {"limit"}


def test_counters_by_day_groups_by_the_window_day() -> None:
    """Aggregated in SQL so a period longer than the list's cap still charts all
    of itself -- the same argument `totals` makes, one bucket at a time."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {
            "day": "2026-08-20",
            "investigations": 4,
            "unmeasured": 1,
            "investigations_done": 2,
            "investigations_failed": 1,
            **dict.fromkeys(InvestigationCounters.model_fields, 7),
        }
    ]

    days = _store(client).sum_counters_by_day(
        window_start="2026-08-01T00:00:00+00:00"
    )

    sql, params = _query_call(client)
    assert "GROUP BY day" in sql
    assert "DATE(window_end)" in sql
    assert "window_end >= @window_start" in sql
    assert params["window_start"] == dt.datetime(2026, 8, 1, tzinfo=dt.UTC)
    assert days == [
        {
            "day": "2026-08-20",
            "investigations": 4,
            "unmeasured": 1,
            "investigations_done": 2,
            "investigations_failed": 1,
            **dict.fromkeys(InvestigationCounters.model_fields, 7),
        }
    ]


def test_the_daily_query_counts_by_status() -> None:
    """Counted in the statement that sums the day, off the newest snapshot, so
    an investigation that failed after it ran is counted once, as failed."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = [
        {
            "day": "2026-08-20",
            "investigations": 3,
            "unmeasured": 1,
            "investigations_done": 2,
            "investigations_failed": 1,
            **dict.fromkeys(InvestigationCounters.model_fields, 0),
        }
    ]

    days = _store(client).sum_counters_by_day()

    sql, params = _query_call(client)
    assert "COUNTIF(status = @done) AS investigations_done" in sql
    assert "COUNTIF(status = @failed) AS investigations_failed" in sql
    assert "SELECT run_id, window_end, status," in sql
    assert sql.index("QUALIFY ROW_NUMBER()") < sql.index("GROUP BY day")
    assert params == {"done": "done", "failed": "failed"}
    assert days[0]["investigations_done"] == 2
    assert days[0]["investigations_failed"] == 1


@pytest.mark.parametrize(
    ("ambient", "condition"),
    [
        (True, "COALESCE(trigger_type, '') NOT IN UNNEST(@non_ambient)"),
        (False, "COALESCE(trigger_type, '') IN UNNEST(@non_ambient)"),
    ],
)
def test_the_trigger_class_binds_the_non_ambient_types(
    ambient: bool, condition: str
) -> None:
    """One home for the set of trigger names: the constant the watermark
    uses. A NULL trigger fails both tests, so it is read as empty, which is
    ambient."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []
    store = _store(client)

    store.sum_counters(ambient=ambient)
    totals_sql, totals_params = _query_call(client)
    store.sum_counters_by_day(
        ambient=ambient, window_start="2026-08-01T00:00:00+00:00"
    )
    daily_sql, daily_params = _query_call(client)

    for sql, params in (
        (totals_sql, totals_params),
        (daily_sql, daily_params),
    ):
        assert condition in sql
        assert params["non_ambient"] == sorted(NON_AMBIENT_TRIGGER_TYPES)
        # Outside the QUALIFY, so the class is that of the newest snapshot.
        assert sql.index("QUALIFY ROW_NUMBER()") < sql.index(condition)
        assert "trigger_type," in sql[: sql.index("QUALIFY")]
    assert "window_end >= @window_start AND COALESCE(" in daily_sql


def test_without_a_trigger_class_nothing_is_bound_for_it() -> None:
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []
    store = _store(client)

    store.sum_counters()
    totals_sql, totals_params = _query_call(client)
    store.sum_counters_by_day()
    daily_sql, daily_params = _query_call(client)

    assert "@non_ambient" not in totals_sql + daily_sql
    assert "non_ambient" not in {**totals_params, **daily_params}


def test_counters_by_day_excludes_runs_with_no_window() -> None:
    """An investigation that never derived a window cannot be filed under a day, so it is
    out of the read rather than bucketed under a guess."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).sum_counters_by_day()

    sql, _ = _query_call(client)
    assert "window_end IS NOT NULL" in sql


def test_counters_by_day_counts_zeroed_runs_as_unmeasured() -> None:
    """A failed, skipped or running sweep measured nothing; counting its zeros
    as data would draw an outage as a quiet day."""
    client = mock.MagicMock()
    client.query.return_value.result.return_value = []

    _store(client).sum_counters_by_day()

    sql, _ = _query_call(client)
    assert "unmeasured" in sql
    assert "CASE WHEN (" in sql
    # Every counter participates in the "measured nothing" test, so an investigation that
    # recorded only a counter added later still counts as measured.
    for name in InvestigationCounters.model_fields:
        assert f"'$.{counter_to_key(name)}'" in sql


# --- one agent's investigations --------------------------------------------------------- #

_KEY = "acme-prod__it_support_agent"


def _build_scoped_store(client: mock.MagicMock) -> BigQueryInvestigationStore:
    """Builds a store bound to `_KEY`.

    Args:
        client: Mock BigQuery client.

    Returns:
        The store.
    """
    return BigQueryInvestigationStore(
        client=client,
        project_id=_PROJECT,
        dataset=_DATASET,
        observed_agent_key=_KEY,
    )


@mock.patch.object(BigQueryInvestigationStore, "_run", return_value=[])
def test_the_run_list_and_totals_are_scoped_before_the_newest_snapshot(
    run: mock.MagicMock,
) -> None:
    """One agent's investigations must not show in another's list, totals or trends."""
    store = _build_scoped_store(mock.MagicMock())

    store.list_recent()
    store.sum_counters()
    store.sum_counters_by_day()

    assert run.call_count == 3
    for call in run.call_args_list:
        sql, params = call.args
        # Filtered inside the subquery, where the agent is the same on every
        # snapshot of an investigation, so the newest snapshot is picked among its own.
        assert (
            f"FROM `{_TABLE_REF}` WHERE observed_agent_name = @agent\n"
            "  QUALIFY" in sql
        )
        assert {p.name: p.value for p in params}["agent"] == _KEY


@mock.patch.object(BigQueryInvestigationStore, "_run", return_value=[])
def test_a_run_and_the_runs_to_fail_are_read_across_agents(
    run: mock.MagicMock,
) -> None:
    """An investigation id is unique across agents, so the durable job finds its investigation
    with no agent selected; every agent's investigations share one lease."""
    store = _build_scoped_store(mock.MagicMock())

    store.get("r1")
    store.list_stale_pending(lease_minutes=30)
    store.list_overdue_scheduled(grace_minutes=30)

    for call in run.call_args_list:
        sql, params = call.args
        assert "@agent" not in sql
        assert "agent" not in {p.name for p in params}


@mock.patch.object(BigQueryInvestigationStore, "_run", return_value=[])
def test_a_store_with_no_agent_lists_every_run(run: mock.MagicMock) -> None:
    _store(mock.MagicMock()).list_recent()

    sql, params = run.call_args.args
    assert "@agent" not in sql
    assert "agent" not in {p.name for p in params}


def test_a_store_from_a_config_is_scoped_to_its_key() -> None:
    store = BigQueryInvestigationStore.from_config(
        make_config(observed_agent_name="it_support_agent", agent_key=_KEY)
    )

    assert store._observed_agent_key == _KEY


def test_a_store_from_a_runs_state_is_scoped_to_its_key() -> None:
    store = BigQueryInvestigationStore.from_workflow_state(
        {
            "project_id": _PROJECT,
            "observed_agent_name": "it_support_agent",
            "agent_key": _KEY,
        }
    )

    assert store._observed_agent_key == _KEY


def test_new_run_ids_are_full_uuids() -> None:
    """Unique across agents, so an investigation is found by its id alone."""
    assert len(Investigation().investigation_id) == 32
