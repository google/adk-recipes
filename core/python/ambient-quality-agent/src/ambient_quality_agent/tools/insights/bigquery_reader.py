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

"""Read-only queries over the durable insight tables, agent-scoped.

The deployed implementation of `reader.InsightReader`, which is where the
behavior a reader owes its callers is written down.

The counterpart to `InsightStore`: `InsightStore` owns the sweep's write path
(cleanup, matching, persistence, auto-resolve); `InsightReader` owns the
harness's read path (list, detail, occurrence history). They are deliberately
separate classes -- the reader needs no match model, and keeping the paths apart
means a read can never reach the write machinery. The two share the same two
tables but nothing else.

The reader also reads `ROOT_CAUSES_TABLE`, which the sweep never writes: a
diagnosis is recorded by a chat turn through `BigQueryRootCauseStore`, and surfaces here
as a per-insight marker and as the records themselves. And it reads the
investigations table, for the estimated conversations each investigation
evaluated, which an insight's estimated share is divided by.
"""

from __future__ import annotations

import datetime as dt
import json
import logging
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.insights.bigquery_root_cause_store import (
    ROOT_CAUSES_TABLE,
)
from ambient_quality_agent.tools.insights.models import (
    ClusterVerification,
    DailyShareTotal,
    FindingExample,
    InsightDay,
    InsightOccurrence,
    InsightStatus,
    InsightView,
    InvestigationSighting,
    OccurrenceState,
    ProposedEdit,
    RootCause,
    list_root_cause_columns,
)
from ambient_quality_agent.tools.insights.reader import InsightOrder
from ambient_quality_agent.tools.investigations.models import (
    NON_AMBIENT_TRIGGER_TYPES,
    counter_to_key,
)
from google.api_core.exceptions import NotFound
from google.cloud import bigquery
from pydantic import ValidationError

if TYPE_CHECKING:
    from collections.abc import Sequence

logger = logging.getLogger(__name__)

_INSIGHTS_TABLE = "insights"
_OCCURRENCES_TABLE = "insight_occurrences"
_INVESTIGATIONS_TABLE = "investigations"

_OWNER_ID = "COALESCE(m.merged_into_insight_id, o.insight_id)"
"""The insight an occurrence's evidence rolls up into, under the aliases
`_build_owner_join` introduces.

Deduplication moves no occurrence -- the source keeps every sighting it was
found under and gains a pointer -- so the fold happens here, on read. One
``COALESCE`` is the whole resolution, and that is only correct because
`InsightStore.merge_insight` flattens chains as it writes them: a pointer always
names a row whose own pointer is NULL. The two are one design, not two.
"""

_ROOT_CAUSE_OWNER_ID = "COALESCE(rm.merged_into_insight_id, rc.insight_id)"
"""The insight a diagnosis counts for, under the aliases
`_build_root_cause_owner_join` introduces.

`_OWNER_ID`'s rule applied to the other kind of evidence an insight carries.
Deduplication is a claim that two insights are one defect, so a diagnosis of the
duplicate is a diagnosis of the target, and a target that absorbed a diagnosed
insight's sightings has to absorb its diagnosis with them -- otherwise the
counts say one thing and the badge says another. The single ``COALESCE`` is
correct here for the same reason it is there.
"""


_IMPACT_SQL = (
    "SUM(COALESCE(owned.estimated_trajectory_count, owned.trace_count))"
)
"""`reader.compute_impact` over an insight's owned occurrences; NULL for an
insight without any."""


_FIRST_SIGHTING_SQL = """\
ARRAY_AGG(owned.run_id IGNORE NULLS
    ORDER BY owned.created_at, owned.occurrence_id LIMIT 1)[
    SAFE_OFFSET(0)] AS first_investigation_id,
  ARRAY_AGG(COALESCE(latest_runs.window_end, owned.created_at) IGNORE NULLS
    ORDER BY owned.created_at, owned.occurrence_id LIMIT 1)[
    SAFE_OFFSET(0)] AS first_seen_at"""
"""`InsightView.first_investigation_id` and `InsightView.first_seen_at` over
an insight's owned occurrences joined to ``latest_runs``, which holds one row
per investigation, so the join adds none. Both aggregates order alike, so they
describe one occurrence, the oldest."""


_SHARE_RULE_SQL = """\
IF(
      latest_runs.custom_selector != '' OR latest_runs.custom_focus != '',
      latest_runs.custom_selector,
      latest_runs.stored_selector
    ) = ''
    AND latest_runs.window_end IS NOT NULL
    AND 0 < latest_runs.estimated_judged
    AND 0 < latest_runs.scanned"""
"""`reader.is_share_investigation` over a row of ``latest_runs``: a custom
investigation ran its own selector or none, and any other the attachment's
stored one."""


_ORDER_CLAUSES: dict[InsightOrder, str] = {
    InsightOrder.RECENT: "i.updated_at DESC, i.insight_id",
    # BigQuery sorts NULL below every value, so DESC puts the insights with no
    # occurrence to sum last -- where an impact ranking wants them.
    InsightOrder.IMPACT: "impact DESC, i.insight_id",
}
"""``ORDER BY`` body per order, each ending in ``insight_id`` so that equal rows
keep one arrangement across pages and no insight is skipped or repeated."""


class BigQueryInsightReader:
    """Reads one agent's insights and occurrences from BigQuery.

    The list view aggregates occurrence stats but omits the heavy `examples`
    payload; the detail view carries it. Every query is scoped to
    ``agent_name`` -- insights are never read across agents.
    """

    def __init__(
        self,
        *,
        client: bigquery.Client,
        project_id: str,
        dataset: str,
        observed_agent_key: str,
    ) -> None:
        """Bind the reader to one agent's dataset.

        Args:
            client: Shared BigQuery client (its location fixes the job region).
            project_id: GCP project owning the dataset, for table references.
            dataset: BigQuery dataset holding the two insight tables.
            observed_agent_key: The observed agent this reader is scoped to; every query
                filters on it.
        """
        self._client = client
        self._project_id = project_id
        self._dataset = dataset
        self._observed_agent_key = observed_agent_key
        self._root_causes_present: bool | None = None
        self._root_cause_columns: frozenset[str] | None = None

    def _build_table_ref(self, table: str) -> str:
        """Fully-qualified ``project.dataset.table`` reference.

        Args:
            table: Target table name.

        Returns:
            Fully-qualified table identifier.
        """
        return f"{self._project_id}.{self._dataset}.{table}"

    def _run(self, sql: str, params: list[Any]) -> bigquery.table.RowIterator:
        """Run a parameterized statement to completion and return its rows.

        Args:
            sql: Query statement to execute.
            params: Parameters to bind to the query.

        Returns:
            Row iterator of query results.
        """
        job_config = bigquery.QueryJobConfig(query_parameters=params)
        return self._client.query(sql, job_config=job_config).result()

    def _probe_root_causes_table(self) -> None:
        """Reads `ROOT_CAUSES_TABLE` metadata once and caches presence and columns."""
        if self._root_causes_present is not None:
            return
        try:
            table = self._client.get_table(
                self._build_table_ref(ROOT_CAUSES_TABLE)
            )
            self._root_causes_present = True
            schema = getattr(table, "schema", None) or ()
            names = frozenset(
                field.name
                for field in schema
                if isinstance(getattr(field, "name", None), str)
            )
            # Mock clients in offline tests expose an empty schema; default to
            # the declared columns while real tables report their live schema.
            self._root_cause_columns = (
                names if names else frozenset(list_root_cause_columns())
            )
        except NotFound:
            self._root_causes_present = False
            self._root_cause_columns = frozenset()

    def _has_root_causes_table(self) -> bool:
        """Checks if `ROOT_CAUSES_TABLE` exists, caching the result.

        Prevents query failures against datasets that lack the root causes table
        by degrading root-cause fields to defaults.

        Returns:
            True if `ROOT_CAUSES_TABLE` exists, False otherwise.
        """
        self._probe_root_causes_table()
        return bool(self._root_causes_present)

    def _has_root_cause_column(self, column: str) -> bool:
        """Checks if `ROOT_CAUSES_TABLE` exists and declares `column`.

        Args:
            column: BigQuery column name on `ROOT_CAUSES_TABLE`.

        Returns:
            True if `ROOT_CAUSES_TABLE` exists and includes `column`.
        """
        self._probe_root_causes_table()
        return bool(
            self._root_causes_present
            and self._root_cause_columns is not None
            and column in self._root_cause_columns
        )

    def _build_root_cause_marker(self) -> str:
        """Builds a SELECT expression yielding ``has_root_cause`` for each insight.

        Uses a correlated scalar subquery, resolved through
        `_ROOT_CAUSE_OWNER_ID` so a diagnosis of a deduplicated insight marks
        the target that absorbed it, to avoid altering occurrence count
        aggregations in the outer GROUP BY.

        Returns:
            SQL expression evaluating to a boolean column.
        """
        if not self._has_root_causes_table():
            # Debug level because callers build a reader per request, so a
            # polling dashboard would otherwise repeat this on every poll.
            logger.debug(
                "insights: %s is absent; reading insights without root causes",
                ROOT_CAUSES_TABLE,
            )
            return "FALSE AS has_root_cause"
        return (
            "(SELECT COUNT(*) > 0 FROM "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
            f"`{self._build_table_ref(ROOT_CAUSES_TABLE)}` rc "
            f"{self._build_root_cause_owner_join()} "
            f"WHERE {_ROOT_CAUSE_OWNER_ID} = i.insight_id) AS has_root_cause"
        )

    def _build_root_cause_context_ids(self) -> str:
        """Builds a SELECT expression yielding ``root_cause_context_ids`` per insight.

        Degrades to an empty string array when `ROOT_CAUSES_TABLE` or its
        ``context_id`` column is absent.

        Returns:
            SQL expression evaluating to an ``ARRAY<STRING>`` column.
        """
        if not self._has_root_cause_column("context_id"):
            return "CAST([] AS ARRAY<STRING>) AS root_cause_context_ids"
        return (
            "(SELECT ARRAY_AGG(DISTINCT rc.context_id IGNORE NULLS) FROM "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
            f"`{self._build_table_ref(ROOT_CAUSES_TABLE)}` rc "
            f"{self._build_root_cause_owner_join()} "
            f"WHERE {_ROOT_CAUSE_OWNER_ID} = i.insight_id "
            "AND rc.context_id != '') AS root_cause_context_ids"
        )

    def _build_root_cause_owner_join(self) -> str:
        """Join that puts `_ROOT_CAUSE_OWNER_ID` in reach of a query aliased ``rc``.

        `ROOT_CAUSES_TABLE` carries no ``agent_name``, so this matches on the id
        alone -- a uuid4 hex, and every read of it is already scoped to one
        agent by the query around it.

        Returns:
            LEFT JOIN SQL clause string.
        """
        return (
            f"LEFT JOIN `{self._build_table_ref(_INSIGHTS_TABLE)}` rm "
            "ON rm.insight_id = rc.insight_id"
        )

    def _build_owner_join(self) -> str:
        """Join that puts `_OWNER_ID` in reach of an occurrences query aliased ``o``.

        The small side of the join is three STRING columns off `insights`, which
        holds one row per distinct defect, so BigQuery broadcasts it.

        Returns:
            LEFT JOIN SQL clause string.
        """
        return (
            f"LEFT JOIN `{self._build_table_ref(_INSIGHTS_TABLE)}` m\n"
            "  ON m.insight_id = o.insight_id AND m.agent_name = o.agent_name"
        )

    def _build_owned_occurrences_cte(self) -> str:
        """``WITH`` clause naming every occurrence beside the insight it counts for.

        The aggregating reads join this rather than the occurrences table, so a
        target's totals include the sightings of everything deduplicated into
        it. Scoped to the agent here, so the joins above it need not repeat it.

        Returns:
            SQL common table expression defining ``owned``.
        """
        return f"""
WITH owned AS (
  SELECT o.occurrence_id, o.agent_name, o.run_id, o.created_at, o.trace_count,
         o.item_count, o.trajectory_ids, o.estimated_trajectory_count,
         {_OWNER_ID} AS owner_id
  FROM `{self._build_table_ref(_OCCURRENCES_TABLE)}` o
  {self._build_owner_join()}
  WHERE o.agent_name = @agent_name
)"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

    def _build_share_ctes(self, *, per_investigation: bool) -> str:
        """Common table expressions holding each insight's estimated share.

        The rule of `reader.compute_estimated_share`: ``runs`` are the
        investigations `reader.is_share_investigation` accepts, ``sighted``
        each insight's estimated conversations and the window ends of the
        first and latest run that saw it, and ``shares`` divides the first by
        the estimated conversations every run between those ends evaluated.
        A custom investigation ran its own selector or none, and any other
        the attachment's stored one.

        Args:
            per_investigation: Whether to estimate the share in the
                investigation ``@investigation_id`` alone.

        Returns:
            SQL continuing `_build_owned_occurrences_cte` with
            ``latest_runs``, ``runs``, ``sighted`` and ``shares``; ``shares``
            projects ``owner_id`` and ``estimated_share``.
        """
        only_run = (
            " AND runs.run_id = @investigation_id" if per_investigation else ""
        )
        return f""",
{self._build_latest_runs_cte()},
runs AS (
  SELECT latest_runs.run_id, latest_runs.window_end, latest_runs.scanned
  FROM latest_runs
  WHERE {_SHARE_RULE_SQL}
),
sighted AS (
  SELECT
    owned.owner_id,
    SUM(owned.estimated_trajectory_count) AS estimated,
    MIN(runs.window_end) AS first_end,
    MAX(runs.window_end) AS last_end
  FROM owned
  JOIN runs ON runs.run_id = owned.run_id{only_run}
  WHERE owned.estimated_trajectory_count IS NOT NULL
  GROUP BY owned.owner_id
),
shares AS (
  SELECT
    sighted.owner_id,
    SAFE_DIVIDE(sighted.estimated, SUM(runs.scanned)) AS estimated_share
  FROM sighted
  JOIN runs
    ON runs.window_end BETWEEN sighted.first_end AND sighted.last_end{only_run}
  GROUP BY sighted.owner_id, sighted.estimated
)"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

    def _build_latest_runs_cte(self) -> str:
        """Common table expression holding the latest record of each investigation.

        Returns:
            SQL defining ``latest_runs``: one row per investigation of the
            agent, of any trigger and status, with its window end, its
            trigger type, the counters and the selectors the share and the
            per-day figures test.
        """
        # A JSON column may hold JSON text rather than an object, as the
        # investigation store writes it, so one level is unwrapped first.
        counters = (
            "COALESCE(SAFE.PARSE_JSON(JSON_VALUE(inv.counters)), inv.counters)"
        )
        overrides = (
            "COALESCE(SAFE.PARSE_JSON(JSON_VALUE(inv.custom_overrides)),"
            " inv.custom_overrides)"
        )
        stored = (
            "COALESCE(SAFE.PARSE_JSON(JSON_VALUE(inv.effective_config)),"
            " inv.effective_config)"
        )
        scanned = counter_to_key("trajectories_scanned")
        estimated_passed = counter_to_key("estimated_trajectories_eval_passed")
        estimated_failed = counter_to_key("estimated_trajectories_eval_failed")
        passed = counter_to_key("trajectories_eval_passed")
        failed = counter_to_key("trajectories_eval_failed")
        return f"""latest_runs AS (
  SELECT
    inv.run_id,
    inv.window_end,
    inv.trigger_type,
    COALESCE(SAFE_CAST(JSON_VALUE({counters}, '$.{scanned}') AS INT64), 0)
      AS scanned,
    COALESCE(SAFE_CAST(JSON_VALUE({counters}, '$.{passed}') AS INT64), 0)
      + COALESCE(SAFE_CAST(JSON_VALUE({counters}, '$.{failed}') AS INT64), 0)
      AS judged,
    COALESCE(SAFE_CAST(JSON_VALUE({counters}, '$.{estimated_passed}') AS INT64), 0)
      + COALESCE(SAFE_CAST(JSON_VALUE({counters}, '$.{estimated_failed}') AS INT64), 0)
      AS estimated_judged,
    COALESCE(JSON_VALUE({overrides}, '$.selector_sql'), '') AS custom_selector,
    COALESCE(JSON_VALUE({overrides}, '$.session_review_focus'), '') AS custom_focus,
    COALESCE(JSON_VALUE({stored}, '$.investigation_selector_sql'), '')
      AS stored_selector
  FROM `{self._build_table_ref(_INVESTIGATIONS_TABLE)}` inv
  WHERE inv.observed_agent_name = @agent_name
  QUALIFY ROW_NUMBER() OVER (PARTITION BY inv.run_id ORDER BY inv.updated_at DESC) = 1
)"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

    def _build_counted_cte(self, ambient: bool | None) -> str:
        """Common table expression holding the investigations the per-day figures count.

        The rule of `reader.is_counted_investigation`, with the UTC day of
        each investigation's window end and whether a share can be estimated
        from it (`reader.is_share_investigation`). A NULL trigger type fails
        both ``IN`` and ``NOT IN``, so it is read as an empty string, which
        is ambient.

        Args:
            ambient: True to count ambient investigations only, False to
                count those of ``@non_ambient`` only, None to count both.

        Returns:
            SQL defining ``counted`` over ``latest_runs``.
        """
        trigger = (
            ""
            if ambient is None
            else (
                "\n    AND COALESCE(latest_runs.trigger_type, '') "
                f"{'NOT ' if ambient else ''}IN UNNEST(@non_ambient)"
            )
        )
        return f"""counted AS (
  SELECT
    latest_runs.run_id,
    DATE(latest_runs.window_end) AS day,
    latest_runs.scanned,
    ({_SHARE_RULE_SQL}) AS is_share
  FROM latest_runs
  WHERE latest_runs.window_end IS NOT NULL
    AND 0 < latest_runs.judged{trigger}
)"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

    def _build_daily_params(
        self, start_day: dt.date, end_day: dt.date, ambient: bool | None
    ) -> list[Any]:
        """Builds the query parameters the per-day reads share.

        Args:
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `_build_counted_cte` filters on.

        Returns:
            The agent, the two days, and the non-ambient trigger types when a
            class is asked for.
        """
        params: list[Any] = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
            bigquery.ScalarQueryParameter("start_day", "DATE", start_day),
            bigquery.ScalarQueryParameter("end_day", "DATE", end_day),
        ]
        if ambient is not None:
            params.append(
                bigquery.ArrayQueryParameter(
                    "non_ambient", "STRING", sorted(NON_AMBIENT_TRIGGER_TYPES)
                )
            )
        return params

    def list_daily_totals(
        self, *, start_day: dt.date, end_day: dt.date, ambient: bool | None
    ) -> list[DailyShareTotal]:
        """Queries the counted investigations of each UTC day in a range.

        Args:
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `reader.is_counted_investigation`
                counts.

        Returns:
            One entry per day with at least one counted investigation, oldest
            first.
        """
        sql = f"""
WITH {self._build_latest_runs_cte()},
{self._build_counted_cte(ambient)}
SELECT
  counted.day,
  COUNT(*) AS investigations,
  COUNTIF(counted.is_share) AS share_investigations,
  SUM(IF(counted.is_share, counted.scanned, 0)) AS trajectories_scanned
FROM counted
WHERE counted.day BETWEEN @start_day AND @end_day
GROUP BY counted.day
ORDER BY counted.day
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        return [
            DailyShareTotal(
                day=row["day"],
                investigations=int(row["investigations"] or 0),
                share_investigations=int(row["share_investigations"] or 0),
                trajectories_scanned=int(row["trajectories_scanned"] or 0),
            )
            for row in self._run(
                sql, self._build_daily_params(start_day, end_day, ambient)
            )
        ]

    def get_insight_daily(
        self,
        insight_ids: Sequence[str],
        *,
        start_day: dt.date,
        end_day: dt.date,
        ambient: bool | None,
    ) -> dict[str, list[InsightDay]]:
        """Queries what the counted investigations of each UTC day saw of each insight.

        Args:
            insight_ids: Insights to look up; empty costs no query.
            start_day: First UTC day of the range.
            end_day: Last UTC day of the range, included.
            ambient: The trigger class `reader.is_counted_investigation`
                counts.

        Returns:
            For each named insight seen in the range, its days oldest first,
            keyed by insight ID.
        """
        if not insight_ids:
            return {}
        sql = f"""{self._build_owned_occurrences_cte()},
{self._build_latest_runs_cte()},
{self._build_counted_cte(ambient)}
SELECT
  owned.owner_id AS insight_id,
  counted.day,
  SUM(owned.trace_count) AS trajectory_count,
  SUM(IF(counted.is_share, owned.estimated_trajectory_count, NULL))
    AS estimated_trajectory_count,
  COUNT(DISTINCT owned.run_id) AS investigations
FROM owned
JOIN counted ON counted.run_id = owned.run_id
WHERE owned.owner_id IN UNNEST(@insight_ids)
  AND counted.day BETWEEN @start_day AND @end_day
GROUP BY owned.owner_id, counted.day
ORDER BY owned.owner_id, counted.day
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        params = [
            *self._build_daily_params(start_day, end_day, ambient),
            bigquery.ArrayQueryParameter(
                "insight_ids", "STRING", list(insight_ids)
            ),
        ]
        days: dict[str, list[InsightDay]] = {}
        for row in self._run(sql, params):
            days.setdefault(row["insight_id"], []).append(
                InsightDay(
                    day=row["day"],
                    trajectory_count=int(row["trajectory_count"] or 0),
                    estimated_trajectory_count=row[
                        "estimated_trajectory_count"
                    ],
                    investigations=int(row["investigations"] or 0),
                )
            )
        return days

    def _build_in_run_ctes(self) -> str:
        """Common table expressions holding what one investigation saw of each insight.

        ``in_run`` sums the occurrences each insight owns in the investigation
        ``@investigation_id``, and ``in_run_ids`` counts the distinct
        trajectories they list. An occurrence can count trajectories and list
        no ID for them; ``in_run.has_unlisted`` marks an insight with one, for
        which the distinct count would miss them.

        Returns:
            SQL continuing `_build_share_ctes` with ``in_run`` and
            ``in_run_ids``, each keyed by ``owner_id``.
        """
        return """,
in_run AS (
  SELECT
    owned.owner_id,
    COUNT(owned.occurrence_id) AS occurrence_count,
    SUM(owned.item_count) AS finding_count,
    SUM(owned.trace_count) AS summed,
    SUM(owned.estimated_trajectory_count) AS estimated,
    LOGICAL_OR(
      IFNULL(ARRAY_LENGTH(owned.trajectory_ids), 0) = 0 AND owned.trace_count > 0
    ) AS has_unlisted
  FROM owned
  WHERE owned.run_id = @investigation_id
  GROUP BY owned.owner_id
),
in_run_ids AS (
  SELECT owned.owner_id, COUNT(DISTINCT listed) AS distinct_ids
  FROM owned
  CROSS JOIN UNNEST(owned.trajectory_ids) AS listed
  WHERE owned.run_id = @investigation_id
  GROUP BY owned.owner_id
)"""

    def list_insights(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        limit: int,
        offset: int,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        order_by: InsightOrder = InsightOrder.RECENT,
        day: str | None = None,
        query: str | None = None,
    ) -> tuple[list[InsightView], int]:
        """Pages through this agent's insights in the order ``order_by`` names.

        Args:
            statuses: Optional lifecycle statuses to include (defaults to all).
            investigation_id: Optional sweep ID filter.
            limit: Maximum number of insights to return.
            offset: Number of insights to skip.
            window_start: Optional ISO timestamp lower bound on ``updated_at``.
            window_end: Optional ISO timestamp upper bound on ``updated_at``.
            has_root_cause: Optional filter for diagnosed (True) or undiagnosed
                (False) insights. Defaults to None (no filter).
            order_by: How to rank the insights before paging (defaults to last
                seen first).
            day: Optional UTC day, ``YYYY-MM-DD``: keep only the insights found
                or resolved on it, as `InsightReader.list_insights` defines.
            query: Optional text: keep only insights whose label contains it
                or whose id starts with it, ignoring case.

        Returns:
            Tuple of (insights_list, total_matching_count).

        Raises:
            NotFound: If ``has_root_cause`` is specified but the root-causes
                table does not exist in the dataset.
        """
        if has_root_cause is not None and not self._has_root_causes_table():
            raise NotFound(
                f"{self._build_table_ref(ROOT_CAUSES_TABLE)} does not exist, so insights "
                "cannot be filtered on whether they have a root cause"
            )
        where, params = self._build_insight_filters(
            statuses,
            investigation_id,
            window_start,
            window_end,
            has_root_cause,
            day=day,
            query=query,
        )
        count_rows = list(
            self._run(
                f"SELECT COUNT(*) AS total "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
                f"FROM `{self._build_table_ref(_INSIGHTS_TABLE)}` i WHERE {where}",
                params,
            )
        )
        total = int(count_rows[0]["total"]) if count_rows else 0
        # A page that can hold no row is not asked for, so an offset past the
        # last match never reaches `LIMIT ... OFFSET`.
        if limit <= 0 or offset >= total:
            return [], total
        page_params = [
            *params,
            bigquery.ScalarQueryParameter("limit", "INT64", limit),
            bigquery.ScalarQueryParameter("offset", "INT64", offset),
        ]
        in_run_ctes = self._build_in_run_ctes() if investigation_id else ""
        in_run_columns = (
            """
  ANY_VALUE(in_run.occurrence_count) AS in_run_occurrence_count,
  ANY_VALUE(in_run.finding_count) AS in_run_finding_count,
  ANY_VALUE(IF(
    in_run.has_unlisted, in_run.summed, COALESCE(in_run_ids.distinct_ids, 0)
  )) AS in_run_trajectory_count,
  ANY_VALUE(in_run.estimated) AS in_run_estimated_trajectory_count,"""
            if investigation_id
            else ""
        )
        in_run_joins = (
            """
LEFT JOIN in_run ON in_run.owner_id = i.insight_id
LEFT JOIN in_run_ids ON in_run_ids.owner_id = i.insight_id"""
            if investigation_id
            else ""
        )
        # ARRAY_AGG(... LIMIT 1)[SAFE_OFFSET(0)] pulls the most recent
        # occurrence's investigation_id inside the GROUP BY; IGNORE NULLS copes with the
        # LEFT JOIN's unmatched (occurrence-less) insights.
        sql = f"""{self._build_owned_occurrences_cte()}{self._build_share_ctes(per_investigation=bool(investigation_id))}{in_run_ctes}
SELECT
  i.insight_id, i.agent_name, i.agent_id, i.label, i.status, i.created_at,
  i.updated_at, i.resolved_at, i.dismissed_at, i.merged_into_insight_id,
  i.merged_at,
  COUNT(owned.occurrence_id) AS occurrence_count,
  SUM(owned.trace_count) AS trajectory_count,
  SUM(owned.estimated_trajectory_count) AS estimated_trajectory_count,
  {_IMPACT_SQL} AS impact,
  ANY_VALUE(shares.estimated_share) AS estimated_share,
  MAX(owned.created_at) AS last_investigation_at,
  ARRAY_AGG(owned.run_id IGNORE NULLS ORDER BY owned.created_at DESC LIMIT 1)[
    SAFE_OFFSET(0)] AS last_investigation_id,
  {_FIRST_SIGHTING_SQL},{in_run_columns}
  {self._build_root_cause_marker()},
  {self._build_root_cause_context_ids()}
FROM `{self._build_table_ref(_INSIGHTS_TABLE)}` i
LEFT JOIN owned
  ON owned.owner_id = i.insight_id AND owned.agent_name = i.agent_name
LEFT JOIN latest_runs ON latest_runs.run_id = owned.run_id
LEFT JOIN shares ON shares.owner_id = i.insight_id{in_run_joins}
WHERE {where}
GROUP BY i.insight_id, i.agent_name, i.agent_id, i.label, i.status,
  i.created_at, i.updated_at, i.resolved_at, i.dismissed_at,
  i.merged_into_insight_id, i.merged_at
ORDER BY {_ORDER_CLAUSES[order_by]}
LIMIT @limit OFFSET @offset
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        rows = self._run(sql, page_params)
        return [_row_to_view(row) for row in rows], total

    def count_unseen_insights(
        self, pairs: Sequence[tuple[str, str]]
    ) -> dict[str, int]:
        """Counts no pair: the warehouse reader has no query for this count.

        A caller without an entry for a pair has no exact count for it, as
        the contract of the reader says.

        Args:
            pairs: Tuples of ``(investigation_id, earlier_investigation_id)``.

        Returns:
            An empty dictionary.
        """
        del pairs
        return {}

    def count_affected_conversations(
        self,
        *,
        statuses: Sequence[InsightStatus] | None = None,
        investigation_id: str | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        day: str | None = None,
        query: str | None = None,
    ) -> int:
        """Distinct conversations behind every insight the filters match.

        The filters `list_insights` takes, over the whole matching set rather
        than one page: a header that sums a page states a fraction of the
        deployment as its total. `InvestigationStore.sum_counters` is the
        equivalent on the investigations side.

        Distinct matters because `trajectory_count` counts a conversation again for
        every sweep that saw it and every insight it matches. The join is INNER,
        unlike the list's, so an insight no sweep has seen brings no NULL array
        to unnest.

        Args:
            statuses: Optional lifecycle statuses to filter on.
            investigation_id: Optional sweep ID filter.
            window_start: Optional ISO timestamp lower bound on ``updated_at``.
            window_end: Optional ISO timestamp upper bound on ``updated_at``.
            has_root_cause: Optional filter for diagnosed (True) or undiagnosed
                (False) insights.
            day: Optional UTC day string (YYYY-MM-DD).
            query: Optional text to match against the label or id prefix.

        Returns:
            Number of distinct conversations matching the filter criteria.

        Raises:
            NotFound: If ``has_root_cause`` is specified but the root-causes
                table does not exist in the dataset.
        """
        if has_root_cause is not None and not self._has_root_causes_table():
            raise NotFound(
                f"{self._build_table_ref(ROOT_CAUSES_TABLE)} does not exist, so insights "
                "cannot be filtered on whether they have a root cause"
            )
        where, params = self._build_insight_filters(
            statuses,
            investigation_id,
            window_start,
            window_end,
            has_root_cause,
            day=day,
            query=query,
        )
        sql = f"""{self._build_owned_occurrences_cte()}
SELECT COUNT(DISTINCT trajectory_id) AS conversations
FROM `{self._build_table_ref(_INSIGHTS_TABLE)}` i
JOIN owned
  ON owned.owner_id = i.insight_id AND owned.agent_name = i.agent_name
CROSS JOIN UNNEST(owned.trajectory_ids) AS trajectory_id
WHERE {where}
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        # Always one row, and COUNT of nothing is 0 rather than NULL.
        return int(next(iter(self._run(sql, params)))["conversations"])

    def get_insight(self, insight_id: str) -> InsightView | None:
        """Return one insight with its occurrence stats, or ``None`` if absent.

        Same aggregation as `list_insights` narrowed to a single id, so the
        detail view leads with the same summary the list showed.

        Deliberately without the list's hiding filter: a dismissed or
        deduplicated insight still resolves here, because a bookmarked link
        should not start returning 404 the moment somebody tidies the list. A
        deduplicated one reads as zero sightings -- its evidence now counts for
        the target -- with `merged_into_insight_id` saying where it went.

        Args:
            insight_id: Unique insight identifier.

        Returns:
            Insight view with occurrence statistics, or None if absent.
        """
        params = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
            bigquery.ScalarQueryParameter("insight_id", "STRING", insight_id),
        ]
        sql = f"""{self._build_owned_occurrences_cte()}{self._build_share_ctes(per_investigation=False)}
SELECT
  i.insight_id, i.agent_name, i.agent_id, i.label, i.status, i.created_at,
  i.updated_at, i.resolved_at, i.dismissed_at, i.merged_into_insight_id,
  i.merged_at,
  COUNT(owned.occurrence_id) AS occurrence_count,
  SUM(owned.trace_count) AS trajectory_count,
  SUM(owned.estimated_trajectory_count) AS estimated_trajectory_count,
  {_IMPACT_SQL} AS impact,
  ANY_VALUE(shares.estimated_share) AS estimated_share,
  MAX(owned.created_at) AS last_investigation_at,
  ARRAY_AGG(owned.run_id IGNORE NULLS ORDER BY owned.created_at DESC LIMIT 1)[
    SAFE_OFFSET(0)] AS last_investigation_id,
  {_FIRST_SIGHTING_SQL},
  {self._build_root_cause_marker()},
  {self._build_root_cause_context_ids()}
FROM `{self._build_table_ref(_INSIGHTS_TABLE)}` i
LEFT JOIN owned
  ON owned.owner_id = i.insight_id AND owned.agent_name = i.agent_name
LEFT JOIN latest_runs ON latest_runs.run_id = owned.run_id
LEFT JOIN shares ON shares.owner_id = i.insight_id
WHERE i.agent_name = @agent_name AND i.insight_id = @insight_id
GROUP BY i.insight_id, i.agent_name, i.agent_id, i.label, i.status,
  i.created_at, i.updated_at, i.resolved_at, i.dismissed_at,
  i.merged_into_insight_id, i.merged_at
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        rows = list(self._run(sql, params))
        return _row_to_view(rows[0]) if rows else None

    def get_insight_with_occurrences(
        self,
        *,
        insight_id: str,
        investigation_id: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[InsightView, list[InsightOccurrence], int] | None:
        """Return one insight merged with a page of its occurrence evidence.

        The detail read the harness consumes: the insight summary together with
        its occurrences (latest first). Returns
        ``(view, occurrences, total)``, or ``None`` when ``insight_id`` is
        unknown. ``investigation_id`` narrows the occurrences to a single sweep; otherwise
        they paginate by ``limit``/``offset``.

        Args:
            insight_id: Unique insight identifier.
            investigation_id: Optional sweep ID filter for occurrences.
            limit: Maximum occurrences to return.
            offset: Number of occurrences to skip.

        Returns:
            Tuple of (view, occurrences, total) or None if insight_id is unknown.
        """
        view = self.get_insight(insight_id)
        if view is None:
            return None
        occurrences, total = self.list_occurrences(
            insight_id=insight_id,
            investigation_id=investigation_id,
            limit=limit,
            offset=offset,
        )
        return view, occurrences, total

    def list_occurrences(
        self,
        *,
        insight_id: str | None = None,
        investigation_id: str | None = None,
        occurrence_id: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[list[InsightOccurrence], int]:
        """Pages an insight's occurrences newest first, with finding examples.

        Ordered by ``created_at`` descending (most recent sweep first).

        ``insight_id`` selects by *owner*, the same resolution `get_insight`
        aggregates over, so a target's detail page shows the evidence its counts
        claim -- including the sightings of everything deduplicated into it. The
        other way round holds too, and is the point of doing it here rather than
        only in the aggregation: a deduplicated insight shows no evidence,
        because it has none of its own any more, rather than listing sightings
        its own header counts as zero.

        Args:
            insight_id: Insight identifier to list occurrences for. Optional when
                globally unique ``occurrence_id`` is provided.
            investigation_id: Optional sweep ID filter.
            occurrence_id: Optional sighting ID filter.
            limit: Maximum occurrences to return.
            offset: Number of occurrences to skip.

        Returns:
            Tuple of ``(occurrences, total_count)``.

        Raises:
            ValueError: If neither ``insight_id`` nor ``occurrence_id`` is provided
                to bound the query.
        """
        if not insight_id and not occurrence_id:
            raise ValueError(
                "list_occurrences needs an insight_id or an occurrence_id"
            )
        # An occurrence naming no insight records a candidate the verification
        # pass did not confirm -- rejected, or never judged at all -- so it is
        # evidence about the sweep, not a sighting of a tracked issue. An
        # `insight_id` excludes those rows on its own, since no id compares
        # equal to NULL, but a lookup by `occurrence_id` alone would hand one
        # back; the explicit clause is what makes the rule hold either way.
        clauses = ["o.agent_name = @agent_name", "o.insight_id IS NOT NULL"]
        params = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
        ]
        if insight_id:
            clauses.append(f"{_OWNER_ID} = @insight_id")
            params.append(
                bigquery.ScalarQueryParameter(
                    "insight_id", "STRING", insight_id
                )
            )
        if investigation_id:
            clauses.append("o.run_id = @investigation_id")
            params.append(
                bigquery.ScalarQueryParameter(
                    "investigation_id", "STRING", investigation_id
                )
            )
        if occurrence_id:
            clauses.append("o.occurrence_id = @occurrence_id")
            params.append(
                bigquery.ScalarQueryParameter(
                    "occurrence_id", "STRING", occurrence_id
                )
            )
        source = f"FROM `{self._build_table_ref(_OCCURRENCES_TABLE)}` o\n{self._build_owner_join()}"
        where = " AND ".join(clauses)
        count_rows = list(
            self._run(
                f"SELECT COUNT(*) AS total\n{source}\nWHERE {where}", params
            )
        )
        total = int(count_rows[0]["total"]) if count_rows else 0
        page_params = [
            *params,
            bigquery.ScalarQueryParameter("limit", "INT64", limit),
            bigquery.ScalarQueryParameter("offset", "INT64", offset),
        ]
        sql = f"""
SELECT o.occurrence_id, o.insight_id, o.occurrence_state, o.run_id, o.created_at,
       o.agent_name, o.agent_revision, o.analysis_mode, o.label, o.item_count,
       o.trace_count, o.trajectory_ids, o.estimated_trajectory_count,
       o.analyses, o.rubrics
{source}
WHERE {where}
ORDER BY o.created_at DESC, o.occurrence_id
LIMIT @limit OFFSET @offset
"""
        rows = self._run(sql, page_params)
        return [_row_to_occurrence(row) for row in rows], total

    def list_root_causes(
        self, insight_id: str, *, history: bool = False
    ) -> list[RootCause]:
        """Retrieves root-cause records for one insight, ordered newest first.

        Resolved through `_ROOT_CAUSE_OWNER_ID`, so this answers with the
        diagnoses of everything deduplicated into ``insight_id`` as well as its
        own -- and a deduplicated insight answers with none, its diagnoses now
        counting for the target. The same fold `get_insight` applies to
        sightings, so a card's records and its counts describe one defect.
        Each record still carries the ``insight_id`` it was written against.

        Args:
            insight_id: Unique insight identifier.
            history: If True, returns all historical revisions rather than only
                the latest record per occurrence.

        Returns:
            List of `RootCause` records, or an empty list if the table is absent.
        """
        if not self._has_root_causes_table():
            return []
        params = [
            bigquery.ScalarQueryParameter("insight_id", "STRING", insight_id),
        ]
        # Deduplicate to latest record per occurrence; root_cause_id breaks timestamp ties.
        newest_per_occurrence = (
            ""
            if history
            else (
                "QUALIFY ROW_NUMBER() OVER (\n"
                "  PARTITION BY rc.occurrence_id "
                "ORDER BY rc.created_at DESC, rc.root_cause_id) = 1\n"
            )
        )
        context_column = (
            "rc.context_id"
            if self._has_root_cause_column("context_id")
            else "CAST(NULL AS STRING) AS context_id"
        )
        sql = f"""
SELECT rc.root_cause_id, rc.insight_id, rc.occurrence_id, rc.agent_revision,
       {context_column}, rc.summary, rc.edits, rc.created_at
FROM `{self._build_table_ref(ROOT_CAUSES_TABLE)}` rc
{self._build_root_cause_owner_join()}
WHERE {_ROOT_CAUSE_OWNER_ID} = @insight_id
{newest_per_occurrence}ORDER BY rc.created_at DESC, rc.root_cause_id
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        return [_row_to_root_cause(row) for row in self._run(sql, params)]

    def _build_insight_filters(
        self,
        statuses: Sequence[InsightStatus] | None,
        investigation_id: str | None,
        window_start: str | None = None,
        window_end: str | None = None,
        has_root_cause: bool | None = None,
        *,
        day: str | None = None,
        query: str | None = None,
    ) -> tuple[str, list[Any]]:
        """Build the shared ``WHERE`` clause + params for the insight list/count.

        Aliases the insights table ``i`` so the fragment drops into both the
        count query and the aggregating page query unchanged.

        The window filters on ``updated_at`` -- the *last sighting*. "Insights
        in the last week" means the issues live that week, which is what a
        reader scanning the list is asking; filtering on ``created_at`` would
        instead answer "issues first found that week" and hide a defect that has
        recurred daily for a month. Resolved insights therefore leave the list
        once their final sighting falls out of the period, which is also what
        makes the per-day resolved series line up with it.

        The two operator judgements are filtered unconditionally rather than
        offered as a filter: the dashboard's Dismiss and Merge buttons only read
        as working if the row they acted on stops coming back, and the client
        re-reads this list rather than hiding anything itself.

        Args:
            statuses: Optional lifecycle statuses to filter on.
            investigation_id: Optional sweep ID filter.
            window_start: Optional ISO timestamp lower bound on ``updated_at``.
            window_end: Optional ISO timestamp upper bound on ``updated_at``.
            has_root_cause: Optional filter for root-cause presence.
            day: Optional UTC day string (YYYY-MM-DD).
            query: Optional text to match against the label or id prefix.

        Returns:
            Tuple of (where_clause_sql, query_parameters).
        """
        clauses = [
            "i.agent_name = @agent_name",
            "i.dismissed_at IS NULL",
            "i.merged_into_insight_id IS NULL",
        ]
        params: list[Any] = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            )
        ]
        if day:
            # With a day the statuses name changes rather than states, so they
            # are consumed here and not also applied as a status filter.
            clauses.append(_build_changed_on_day_clause(statuses))
            params.append(
                bigquery.ScalarQueryParameter(
                    "day", "DATE", dt.date.fromisoformat(day)
                )
            )
        elif statuses:
            clauses.append("i.status IN UNNEST(@statuses)")
            params.append(
                bigquery.ArrayQueryParameter(
                    "statuses", "STRING", [s.value for s in statuses]
                )
            )
        if investigation_id:
            # By owner, like the counts are: a sweep that found a defect under a
            # label an operator has since called a duplicate still found it, and
            # this view would otherwise list neither of the two insights.
            clauses.append(
                "EXISTS (SELECT 1 FROM "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
                f"`{self._build_table_ref(_OCCURRENCES_TABLE)}` o "
                f"{self._build_owner_join()} "
                f"WHERE {_OWNER_ID} = i.insight_id "
                "AND o.agent_name = @agent_name AND o.run_id = @investigation_id)"
            )
            params.append(
                bigquery.ScalarQueryParameter(
                    "investigation_id", "STRING", investigation_id
                )
            )
        if has_root_cause is not None:
            # No agent predicate: `insight_id` is a uuid4 hex, globally unique,
            # and the outer query is already scoped to this agent.
            existence = "EXISTS" if has_root_cause else "NOT EXISTS"
            clauses.append(
                f"{existence} (SELECT 1 FROM "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
                f"`{self._build_table_ref(ROOT_CAUSES_TABLE)}` rc "
                f"{self._build_root_cause_owner_join()} "
                f"WHERE {_ROOT_CAUSE_OWNER_ID} = i.insight_id)"
            )
        if query:
            # STRPOS and STARTS_WITH rather than LIKE, so a `%` or `_` in what
            # the user typed is matched literally instead of as a wildcard.
            clauses.append(
                "(STRPOS(LOWER(i.label), @query) > 0 "
                "OR STARTS_WITH(LOWER(i.insight_id), @query))"
            )
            params.append(
                bigquery.ScalarQueryParameter("query", "STRING", query.lower())
            )
        if window_start:
            clauses.append("i.updated_at >= @window_start")
            params.append(
                bigquery.ScalarQueryParameter(
                    "window_start", "TIMESTAMP", window_start
                )
            )
        if window_end:
            clauses.append("i.updated_at <= @window_end")
            params.append(
                bigquery.ScalarQueryParameter(
                    "window_end", "TIMESTAMP", window_end
                )
            )
        return " AND ".join(clauses), params


_CHANGE_ON_DAY: dict[InsightStatus, str] = {
    # Not quite the Home chart's day: the chart counts a new insight on its
    # creating investigation's window_end day, while this uses the insight's
    # created_at wall clock. An investigation that correlates after midnight UTC, a retry
    # or a backfill can file it one day later here than in the chart; aligning
    # the two is a separate change.
    InsightStatus.NEW: "DATE(i.created_at) = @day",
    InsightStatus.RESOLVED: "DATE(i.resolved_at) = @day",
}
"""The change each status names once the list is narrowed to a day. RECURRING
has no entry: a re-sighting moves ``updated_at``, which every later sighting
moves again, so no day stays stamped with it. ``DATE`` of a ``TIMESTAMP`` is
its UTC day, the day the chart buckets by."""


def _build_changed_on_day_clause(
    statuses: Sequence[InsightStatus] | None,
) -> str:
    """``WHERE`` term keeping the insights that made one of ``statuses``' changes
    on ``@day``; every change when ``statuses`` is empty.

    Args:
        statuses: Sequence of statuses to check transitions for.

    Returns:
        SQL expression string to include in the WHERE clause.
    """
    wanted = statuses or list(_CHANGE_ON_DAY)
    changes = [_CHANGE_ON_DAY[s] for s in wanted if s in _CHANGE_ON_DAY]
    return f"({' OR '.join(changes) or 'FALSE'})"


def _row_to_view(row: Any) -> InsightView:
    """Map an aggregated insights row to an `InsightView`.

    Args:
        row: Row mapping returned by BigQuery.

    Returns:
        Constructed InsightView instance.
    """
    return InsightView(
        insight_id=row["insight_id"],
        observed_agent_key=row["agent_name"],
        # Unattributed rows store NULL in BigQuery; normalize to "" for the model.
        agent_id=row.get("agent_id") or "",
        label=row["label"],
        status=InsightStatus(row["status"]),
        created_at=row["created_at"],
        updated_at=row["updated_at"],
        resolved_at=row["resolved_at"],
        dismissed_at=row["dismissed_at"],
        merged_into_insight_id=row["merged_into_insight_id"],
        merged_at=row["merged_at"],
        occurrence_count=int(row["occurrence_count"] or 0),
        trajectory_count=int(row["trajectory_count"] or 0),
        estimated_trajectory_count=row.get("estimated_trajectory_count"),
        impact=float(row.get("impact") or 0),
        estimated_share=row.get("estimated_share"),
        last_investigation_id=row["last_investigation_id"],
        last_investigation_at=row["last_investigation_at"],
        first_seen_at=row.get("first_seen_at"),
        first_investigation_id=row.get("first_investigation_id"),
        in_investigation=_row_to_sighting(row),
        has_root_cause=bool(row["has_root_cause"]),
        root_cause_context_ids=list(row.get("root_cause_context_ids") or []),
    )


def _row_to_sighting(row: Any) -> InvestigationSighting | None:
    """Maps the ``in_run_*`` columns of an insights row to an `InvestigationSighting`.

    Args:
        row: Row mapping returned by BigQuery.

    Returns:
        The sighting, or None for a row read without an investigation filter,
        which has no such column.
    """
    if row.get("in_run_occurrence_count") is None:
        return None
    return InvestigationSighting(
        occurrence_count=int(row["in_run_occurrence_count"] or 0),
        trajectory_count=int(row["in_run_trajectory_count"] or 0),
        finding_count=int(row["in_run_finding_count"] or 0),
        estimated_trajectory_count=row["in_run_estimated_trajectory_count"],
    )


def _row_to_root_cause(row: Any) -> RootCause:
    """Maps a BigQuery row to a `RootCause` instance.

    Args:
        row: BigQuery row mapping containing root-cause fields.

    Returns:
        Instantiated `RootCause` model.
    """
    return RootCause(
        root_cause_id=row["root_cause_id"],
        insight_id=row["insight_id"],
        occurrence_id=row["occurrence_id"],
        # The column is nullable while the model field is not: a null and an
        # empty string both mean the single unnamed revision.
        agent_revision=row["agent_revision"] or "",
        context_id=row.get("context_id") or "",
        summary=row["summary"],
        edits=_parse_edits(row["edits"]),
        created_at=row["created_at"],
    )


def _parse_edits(raw: Any) -> list[ProposedEdit]:
    """Parses stored JSON edit definitions into `ProposedEdit` models.

    Handles both stringified JSON and pre-parsed objects from BigQuery. Malformed
    entries are omitted to preserve the root-cause record summary.

    Args:
        raw: JSON string or pre-parsed list of edit dictionaries.

    Returns:
        List of validated `ProposedEdit` objects.
    """
    if not raw:
        return []
    try:
        data = json.loads(raw) if isinstance(raw, str) else raw
    except (TypeError, ValueError) as exc:
        logger.warning("insights: unparseable stored edits payload: %s", exc)
        return []
    edits: list[ProposedEdit] = []
    for item in data or []:
        try:
            edits.append(ProposedEdit.model_validate(item))
        except ValidationError as exc:
            logger.warning(
                "insights: skipping a malformed proposed edit: %s", exc
            )
    return edits


def _row_to_occurrence(row: Any) -> InsightOccurrence:
    """Maps a BigQuery row to an `InsightOccurrence`.

    Args:
        row: Row mapping returned by BigQuery.

    Returns:
        Constructed `InsightOccurrence` instance.
    """
    return InsightOccurrence(
        occurrence_id=row["occurrence_id"],
        insight_id=row["insight_id"],
        # Rows without an occurrence state default to TRACKED since every
        # returned row names an insight.
        occurrence_state=OccurrenceState(
            row.get("occurrence_state") or OccurrenceState.TRACKED
        ),
        investigation_id=row["run_id"],
        created_at=row["created_at"],
        observed_agent_key=row["agent_name"],
        # A NULL column and an empty string both mean the single unnamed
        # revision, which the model represents as the empty string.
        agent_revision=row["agent_revision"] or "",
        analysis_mode=row.get("analysis_mode") or "",
        label=row["label"],
        finding_count=int(row["item_count"] or 0),
        trajectory_count=int(row["trace_count"] or 0),
        # Missing trajectory IDs default to an empty list, representing no
        # named trajectories.
        trajectory_ids=list(row["trajectory_ids"] or []),
        estimated_trajectory_count=row.get("estimated_trajectory_count"),
        analyses=_parse_analyses(row.get("analyses")),
        examples=_parse_rubrics(row["rubrics"]),
    )


def _parse_analyses(raw: Any) -> dict[str, ClusterVerification]:
    """Rebuilds the `analyses` map from its stored JSON column.

    Defensive in the same way as `_parse_rubrics`: the value reads back as a
    string or an already-parsed object depending on client version, and one
    malformed entry is skipped rather than failing the read, because a result a
    reader cannot parse is worth less than the occurrence carrying it.

    Args:
        raw: Raw JSON string or parsed object from BigQuery.

    Returns:
        Mapping of analysis step name to `ClusterVerification` objects.
    """
    if not raw:
        return {}
    try:
        data = json.loads(raw) if isinstance(raw, str) else raw
    except (TypeError, ValueError) as exc:
        logger.warning("insights: unparseable stored analyses payload: %s", exc)
        return {}
    results: dict[str, ClusterVerification] = {}
    for name, item in (data or {}).items():
        try:
            results[str(name)] = ClusterVerification.model_validate(item)
        except ValidationError as exc:
            logger.warning(
                "insights: skipping malformed analysis %r: %s", name, exc
            )
    return results


def _parse_rubrics(raw: Any) -> list[FindingExample]:
    """Rebuilds the `FindingExample` list from the stored ``rubrics`` JSON column.

    The value was written with ``json.dumps`` into a JSON column; depending on
    the BigQuery client version it reads back either as a raw string or as an
    already-parsed object, so handle both. A single malformed entry is skipped
    with a warning rather than failing the whole read.

    Args:
        raw: Raw JSON string or parsed object from BigQuery.

    Returns:
        List of parsed `FindingExample` objects.
    """
    if not raw:
        return []
    try:
        data = json.loads(raw) if isinstance(raw, str) else raw
    except (TypeError, ValueError) as exc:
        logger.warning("insights: unparseable stored rubrics payload: %s", exc)
        return []
    examples: list[FindingExample] = []
    for item in data or []:
        try:
            examples.append(FindingExample.model_validate(item))
        except Exception as exc:
            logger.warning(
                "insights: skipping a malformed stored rubric example: %s", exc
            )
    return examples
