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

"""The deployed `TrajectoryReader`: BigQuery, agent-scoped.

**"Clustered" is a join, never a stored flag.** Two of the four reads
(`count_daily_outcomes`, `list_investigation_trajectories`) derive the outcome
by left-joining the insight occurrences on ``(run_id, trajectory_id)``, so both
tables stay append-only and nothing has to be updated after correlation runs.

**A stored trajectory is reconciled on the way out, not on the way in.**
`BigQueryTrajectoryStore.record_trajectory_bundles` appends, because BigQuery
has no cheap ``UPDATE``, so one trajectory can have several copies;
`PAYLOAD_PREFERENCE` is where one of them is chosen. That constant is the contract's rule rather than
this implementation's: `standalone.InMemoryTrajectoryStore` applies it when it
writes and keeps one copy, and the two answer `get_trajectory_bundles` alike.
"""

from __future__ import annotations

import json
import logging
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.core.labels import build_request_labels
from ambient_quality_agent.tools.insights.models import FindingExample
from ambient_quality_agent.tools.trajectories.bundles import TrajectoryBundle
from ambient_quality_agent.tools.trajectories.models import (
    DailyOutcome,
    IngestStatus,
    InvestigationTrajectory,
    InvestigationTrajectoryView,
    TrajectoryAttachment,
    TrajectoryFinding,
    TrajectoryManifest,
    TrajectoryProcessingState,
    TrajectoryStatus,
    TrajectoryStep,
)
from ambient_quality_agent.tools.trajectories.reader import (
    build_trajectory_findings,
)
from google.cloud import bigquery
from pydantic import ValidationError

if TYPE_CHECKING:
    from collections.abc import Sequence

logger = logging.getLogger(__name__)

_INVESTIGATION_TRAJECTORIES_TABLE = "trajectories"
_OCCURRENCES_TABLE = "insight_occurrences"
_INSIGHTS_TABLE = "insights"
_MANIFESTS_TABLE = "trajectory_payloads"
_STEPS_TABLE = "trajectory_payload_turns"

_OUTCOME_SQL = f"""CASE
    WHEN t.ingest_status = '{IngestStatus.NOT_INGESTED}'
      THEN '{TrajectoryProcessingState.NOT_INGESTED}'
    WHEN o.trajectory_id IS NULL
      THEN '{TrajectoryProcessingState.NO_INSIGHT}'
    ELSE '{TrajectoryProcessingState.IN_AN_INSIGHT}'
  END"""
"""The outcome, as SQL over ``t`` (a trajectory) and ``o`` (the joined
occurrence). Written once and used by both queries so a bar on the chart and a
dot in its drill-down can never disagree about what a trajectory was.

``not_ingested`` is checked first: a trajectory nothing could be made of never
reached an analysis, so it cannot be in an insight, and reporting it as
``no_insight`` would file a broken sample under "evaluated and clean"."""


PAYLOAD_PREFERENCE = (
    "source_updated_at DESC NULLS LAST, "
    "CASE WHEN JSON_QUERY_ARRAY(attachments) IS NULL THEN 0 "
    "ELSE ARRAY_LENGTH(JSON_QUERY_ARRAY(attachments)) END DESC, "
    "(status = 'ingested') DESC, created_at ASC"
)
"""How a reader picks between the stored copies of one trajectory.

`BigQueryTrajectoryStore.record_trajectory_bundles` appends and compares
nothing, so ``(agent_name, trajectory_id)`` can hold more than one copy,
distinguished by ``created_at`` -- which a manifest shares with its own steps,
so choosing a copy also chooses which steps belong to it.

As the ``ORDER BY`` of a ``QUALIFY ROW_NUMBER() OVER (...) = 1`` it says
**prefer the latest version of the file, then more copied attachments, then a
whole copy, then the earliest**.

An ATIF file can gain steps after a sweep stored it, so the copy read from the
file with the latest ``source_updated_at`` wins, whatever its status. Copies
from every other source have a null ``source_updated_at``, so for them the
order is the rest of the rule:

* a sweep copy that stored copied attachments over an earlier preview copy
  that omitted attachments (`store_trajectory_files=False`), even when the
  sweep copy is `partial` for another reason;
* a `partial` copy from Monday and a whole one from Friday -> Friday's, so a
  later sweep repairs what an earlier one could not assemble;
* a whole copy from Monday and a `partial` one from Friday -> Monday's, which
  is the likelier direction: a conversation re-sampled later is reassembled
  from telemetry that has had longer to age out, so a plain "latest wins" would
  downgrade more often than it repaired;
* two of a kind -> the earlier, the one nearest the conversation.

`store.compute_manifest_rank` is the same rule in Python, for the
implementation that applies it when it writes. Two spellings because SQL cannot
call the function and Python cannot be an ``ORDER BY`` -- but one rule, for the reason
`_OUTCOME_SQL` is written once: a second rule, picking differently, would
disagree with this one about what a conversation was, and neither would be wrong
on its own terms.
"""


class BigQueryTrajectoryReader:
    """Reads one agent's sampled trajectories back out of BigQuery."""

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
            dataset: BigQuery dataset holding the trajectories table; the same
                one the insight tables live in, which is what lets the outcome
                be a join rather than a second round trip.
            observed_agent_key: The observed agent this reader is scoped to; every
                statement filters on it.
        """
        self._client = client
        self._project_id = project_id
        self._dataset = dataset
        self._observed_agent_key = observed_agent_key

    def count_daily_outcomes(
        self, *, window_start: str | None = None, window_end: str | None = None
    ) -> list[DailyOutcome]:
        """Counts sampled trajectories per UTC day and processing outcome.

        Groups by the UTC date of `InvestigationTrajectory.created_at` (the
        table's partition column) so windowed queries prune partitions. Days
        with no sampled trajectories are omitted.

        Args:
            window_start: Optional ISO timestamp lower bound on `created_at`.
            window_end: Optional ISO timestamp upper bound on `created_at`.

        Returns:
            List of `DailyOutcome` records ordered chronologically by day and
            outcome.
        """
        where, params = self._build_filters(
            window_start=window_start, window_end=window_end
        )
        sql = f"""
SELECT
  DATE(t.created_at) AS day,
  {_OUTCOME_SQL} AS outcome,
  COUNT(*) AS trajectories,
  IF(
    COUNTIF(t.inclusion_probability IS NULL) > 0,
    NULL,
    SUM(1 / t.inclusion_probability)
  ) AS estimated_trajectories
FROM {self._build_investigation_trajectories_join()}
WHERE {where}
GROUP BY day, outcome
ORDER BY day, outcome
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        return [
            DailyOutcome(
                day=row["day"],
                outcome=TrajectoryProcessingState(row["outcome"]),
                trajectories=int(row["trajectories"] or 0),
                estimated_trajectories=row.get("estimated_trajectories"),
            )
            for row in self._run(sql, params)
        ]

    def list_investigation_trajectories(
        self,
        *,
        investigation_id: str | None = None,
        outcome: TrajectoryProcessingState | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
        limit: int,
        offset: int,
    ) -> tuple[list[InvestigationTrajectoryView], int]:
        """Queries sampled trajectories with pagination and derived outcomes.

        Args:
            investigation_id: Optional investigation ID filter.
            outcome: Optional derived outcome state filter.
            window_start: Optional ISO timestamp lower bound on creation time.
            window_end: Optional ISO timestamp upper bound on creation time.
            limit: Maximum number of records to return.
            offset: Number of matching records to skip.

        Returns:
            Tuple of (list of InvestigationTrajectoryView records, total
            matching count).
        """
        where, params = self._build_filters(
            investigation_id=investigation_id,
            outcome=outcome,
            window_start=window_start,
            window_end=window_end,
        )
        join = self._build_investigation_trajectories_join()
        count_rows = list(
            self._run(
                f"SELECT COUNT(*) AS total FROM {join} "  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
                f"WHERE {where}",
                params,
            )
        )
        total = int(count_rows[0]["total"]) if count_rows else 0
        page_params = [
            *params,
            bigquery.ScalarQueryParameter("limit", "INT64", limit),
            bigquery.ScalarQueryParameter("offset", "INT64", offset),
        ]
        sql = f"""
SELECT
  t.run_id, t.agent_name, t.trajectory_id, t.created_at, t.source,
  t.source_session_id, t.source_trace_ids, t.ingest_status,
  t.sampling_weight, t.inclusion_probability, t.sampling_signals,
  t.ingest_reason,
  {_OUTCOME_SQL} AS outcome
FROM {self._build_investigation_trajectories_join()}
WHERE {where}
ORDER BY t.created_at DESC, t.trajectory_id
LIMIT @limit OFFSET @offset
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        return [_row_to_view(row) for row in self._run(sql, page_params)], total

    def get_investigation_trajectories(
        self, keys: Sequence[tuple[str, str]]
    ) -> dict[tuple[str, str], InvestigationTrajectory]:
        """Queries stored trajectory records for (investigation_id, trajectory_id) pairs.

        Args:
            keys: Sequence of (investigation_id, trajectory_id) tuples to query.

        Returns:
            Mapping of (investigation_id, trajectory_id) pairs to InvestigationTrajectory records.
        """
        if not keys:
            return {}
        wanted = set(keys)
        sql = f"""
SELECT t.run_id, t.agent_name, t.trajectory_id, t.created_at, t.source,
       t.source_session_id, t.source_trace_ids, t.ingest_status,
       t.sampling_weight, t.inclusion_probability, t.sampling_signals,
       t.ingest_reason
FROM `{self._build_table_ref(_INVESTIGATION_TRAJECTORIES_TABLE)}` AS t
WHERE t.agent_name = @agent_name
  AND t.run_id IN UNNEST(@investigation_ids)
  AND t.trajectory_id IN UNNEST(@trajectory_ids)
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        params = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
            bigquery.ArrayQueryParameter(
                "investigation_ids",
                "STRING",
                sorted({investigation_id for investigation_id, _ in wanted}),
            ),
            bigquery.ArrayQueryParameter(
                "trajectory_ids",
                "STRING",
                sorted({trajectory_id for _, trajectory_id in wanted}),
            ),
        ]
        found: dict[tuple[str, str], InvestigationTrajectory] = {}
        for row in self._run(sql, params):
            record = _row_to_investigation_trajectory(row)
            key = (record.investigation_id, record.trajectory_id)
            if key in wanted:
                found[key] = record
        return found

    def get_trajectory_bundles(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, TrajectoryBundle]:
        """Queries the trajectory bundles of trajectory IDs.

        Args:
            trajectory_ids: Sequence of trajectory IDs to query.

        Returns:
            Mapping of trajectory ID to reassembled TrajectoryBundle instances.
        """
        if not trajectory_ids:
            return {}
        sql = f"""
WITH chosen AS (
  SELECT agent_name, trajectory_id, created_at, status, turn_count, agents,
         agent_revision, trajectory_format, header, source_uri,
         source_updated_at, attachments
  FROM `{self._build_table_ref(_MANIFESTS_TABLE)}`
  WHERE agent_name = @agent_name
    AND trajectory_id IN UNNEST(@trajectory_ids)
  QUALIFY ROW_NUMBER() OVER (
    PARTITION BY agent_name, trajectory_id
    ORDER BY {PAYLOAD_PREFERENCE}
  ) = 1
),
picked_turns AS (
  SELECT agent_name, trajectory_id, created_at, subagent_path,
         TO_JSON_STRING(subagent_path) AS subagent_key, turn_index, turn
  FROM `{self._build_table_ref(_STEPS_TABLE)}`
  WHERE agent_name = @agent_name
    AND trajectory_id IN UNNEST(@trajectory_ids)
  QUALIFY ROW_NUMBER() OVER (
    PARTITION BY agent_name, trajectory_id, created_at, turn_index,
                 TO_JSON_STRING(subagent_path)
    ORDER BY turn_index
  ) = 1
)
SELECT c.agent_name, c.trajectory_id, c.created_at, c.status, c.turn_count,
       c.agents, c.agent_revision, c.trajectory_format, c.header, c.source_uri,
       c.source_updated_at, c.attachments,
       t.subagent_path, t.turn_index, t.turn
FROM chosen AS c
LEFT JOIN picked_turns AS t
  USING (agent_name, trajectory_id, created_at)
ORDER BY c.trajectory_id, t.subagent_key, t.turn_index
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        params = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
            bigquery.ArrayQueryParameter(
                "trajectory_ids", "STRING", sorted(set(trajectory_ids))
            ),
        ]
        manifests: dict[str, TrajectoryManifest] = {}
        steps: dict[str, list[TrajectoryStep]] = {}
        for row in self._run(sql, params):
            trajectory_id = row["trajectory_id"]
            if trajectory_id not in manifests:
                manifests[trajectory_id] = _row_to_manifest(row)
                steps[trajectory_id] = []
            # A LEFT JOIN, so a manifest whose steps are gone still arrives --
            # with one row whose step columns are null.
            if row["turn_index"] is not None:
                steps[trajectory_id].append(_row_to_step(row))
        return {
            trajectory_id: TrajectoryBundle(
                manifest=manifest,
                steps=tuple(steps[trajectory_id]),
            )
            for trajectory_id, manifest in manifests.items()
        }

    def get_trajectory_attachments(
        self, trajectory_ids: Sequence[str]
    ) -> dict[str, list[TrajectoryAttachment]]:
        """Queries the manifest `attachments` of trajectory IDs.

        Picks the copy `get_trajectory_bundles` picks, by the same
        `PAYLOAD_PREFERENCE`, and reads no step row.

        Args:
            trajectory_ids: Sequence of trajectory IDs to query.

        Returns:
            Mapping of trajectory ID to the attachments of its preferred copy.
        """
        if not trajectory_ids:
            return {}
        sql = f"""
SELECT trajectory_id, attachments
FROM `{self._build_table_ref(_MANIFESTS_TABLE)}`
WHERE agent_name = @agent_name
  AND trajectory_id IN UNNEST(@trajectory_ids)
QUALIFY ROW_NUMBER() OVER (
  PARTITION BY agent_name, trajectory_id
  ORDER BY {PAYLOAD_PREFERENCE}
) = 1
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        params = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
            bigquery.ArrayQueryParameter(
                "trajectory_ids", "STRING", sorted(set(trajectory_ids))
            ),
        ]
        return {
            row["trajectory_id"]: [
                TrajectoryAttachment.model_validate(attachment)
                for attachment in row.get("attachments") or []
            ]
            for row in self._run(sql, params)
        }

    def list_trajectory_findings(
        self, trajectory_id: str, *, limit: int
    ) -> list[TrajectoryFinding]:
        """Queries the stored findings about a trajectory, across investigations.

        Args:
            trajectory_id: The trajectory to look up.
            limit: Maximum occurrences to read, newest first.

        Returns:
            The findings of each occurrence of the agent that lists the
            trajectory and names an insight, newest occurrence first.
        """
        sql = f"""
SELECT
  occ.occurrence_id,
  occ.run_id,
  occ.created_at,
  occ.rubrics,
  COALESCE(m.merged_into_insight_id, occ.insight_id) AS insight_id,
  owner.label AS insight_label
FROM `{self._build_table_ref(_OCCURRENCES_TABLE)}` AS occ
LEFT JOIN `{self._build_table_ref(_INSIGHTS_TABLE)}` AS m
  ON m.insight_id = occ.insight_id AND m.agent_name = occ.agent_name
LEFT JOIN `{self._build_table_ref(_INSIGHTS_TABLE)}` AS owner
  ON owner.agent_name = occ.agent_name
  AND owner.insight_id = COALESCE(m.merged_into_insight_id, occ.insight_id)
WHERE occ.agent_name = @agent_name
  AND occ.insight_id IS NOT NULL
  AND @trajectory_id IN UNNEST(occ.trajectory_ids)
ORDER BY occ.created_at DESC, occ.occurrence_id
LIMIT @limit
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
        params = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            ),
            bigquery.ScalarQueryParameter(
                "trajectory_id", "STRING", trajectory_id
            ),
            bigquery.ScalarQueryParameter("limit", "INT64", limit),
        ]
        return [
            finding
            for row in self._run(sql, params)
            for finding in build_trajectory_findings(
                trajectory_id,
                insight_id=row["insight_id"],
                insight_label=row.get("insight_label") or "",
                occurrence_id=row["occurrence_id"],
                investigation_id=row["run_id"],
                created_at=row["created_at"],
                examples=_parse_examples(row.get("rubrics")),
            )
        ]

    def _build_investigation_trajectories_join(self) -> str:
        """Constructs SQL FROM clause joining trajectories with insight occurrences.

        Returns:
            SQL join fragment string.
        """
        return f"""`{self._build_table_ref(_INVESTIGATION_TRAJECTORIES_TABLE)}` AS t
LEFT JOIN (
  SELECT DISTINCT run_id, trajectory_id
  FROM `{self._build_table_ref(_OCCURRENCES_TABLE)}`, UNNEST(trajectory_ids) AS trajectory_id
  WHERE agent_name = @agent_name AND insight_id IS NOT NULL
) AS o USING (run_id, trajectory_id)"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

    def _build_filters(
        self,
        *,
        investigation_id: str | None = None,
        outcome: TrajectoryProcessingState | None = None,
        window_start: str | None = None,
        window_end: str | None = None,
    ) -> tuple[str, list[Any]]:
        """Constructs WHERE clause SQL conditions and query parameters.

        Args:
            investigation_id: Optional investigation ID filter.
            outcome: Optional outcome filter.
            window_start: Optional lower bound timestamp.
            window_end: Optional upper bound timestamp.

        Returns:
            Tuple of (AND-joined SQL condition string, list of query parameters).
        """
        clauses = ["t.agent_name = @agent_name"]
        params: list[Any] = [
            bigquery.ScalarQueryParameter(
                "agent_name", "STRING", self._observed_agent_key
            )
        ]
        if investigation_id:
            clauses.append("t.run_id = @investigation_id")
            params.append(
                bigquery.ScalarQueryParameter(
                    "investigation_id", "STRING", investigation_id
                )
            )
        if outcome:
            clauses.append(f"{_OUTCOME_SQL} = @outcome")
            params.append(
                bigquery.ScalarQueryParameter(
                    "outcome", "STRING", outcome.value
                )
            )
        if window_start:
            clauses.append("t.created_at >= @window_start")
            params.append(
                bigquery.ScalarQueryParameter(
                    "window_start", "TIMESTAMP", window_start
                )
            )
        if window_end:
            clauses.append("t.created_at <= @window_end")
            params.append(
                bigquery.ScalarQueryParameter(
                    "window_end", "TIMESTAMP", window_end
                )
            )
        return " AND ".join(clauses), params

    def _build_table_ref(self, table: str) -> str:
        """Constructs a fully qualified `project.dataset.table` reference.

        Args:
            table: Table name.

        Returns:
            Fully-qualified table reference string.
        """
        return f"{self._project_id}.{self._dataset}.{table}"

    def _run(self, sql: str, params: list[Any]) -> bigquery.table.RowIterator:
        """Executes a parameterized BigQuery SQL query.

        Args:
            sql: Query SQL statement.
            params: Sequence of query parameters.

        Returns:
            Query job RowIterator.
        """
        job_config = bigquery.QueryJobConfig(
            query_parameters=params, labels=build_request_labels()
        )
        return self._client.query(sql, job_config=job_config).result()


def _parse_examples(raw: Any) -> list[FindingExample]:
    """Rebuilds the finding examples of an occurrence from its ``rubrics`` column.

    The column reads back as JSON text or as an already-parsed value depending
    on the BigQuery client version. A payload or an entry that cannot be read
    is skipped: a finding without its words is still shown as evidence of its
    insight.

    Args:
        raw: Raw JSON string or parsed value from BigQuery.

    Returns:
        The examples that could be read.
    """
    if not raw:
        return []
    try:
        data = json.loads(raw) if isinstance(raw, str) else raw
    except (TypeError, ValueError) as exc:
        logger.warning(
            "trajectories: unparseable stored rubrics payload: %s", exc
        )
        return []
    if not isinstance(data, list):
        logger.warning(
            "trajectories: stored rubrics payload is a %s, not a list",
            type(data).__name__,
        )
        return []
    examples: list[FindingExample] = []
    for item in data:
        try:
            examples.append(FindingExample.model_validate(item))
        except ValidationError as exc:
            logger.warning(
                "trajectories: skipping a malformed stored rubric example: %s",
                exc,
            )
    return examples


def _row_to_investigation_trajectory(row: Any) -> InvestigationTrajectory:
    """Converts a BigQuery row into an InvestigationTrajectory model.

    Args:
        row: Row mapping from BigQuery.

    Returns:
        Validated InvestigationTrajectory instance.
    """
    return InvestigationTrajectory(
        investigation_id=row["run_id"],
        observed_agent_key=row["agent_name"],
        trajectory_id=row["trajectory_id"],
        created_at=row["created_at"],
        ingestion_source=row["source"],
        source_session_id=row["source_session_id"],
        # BigQuery returns a REPEATED column as an empty array, never null; the
        # guard is for a row a caller built by hand.
        source_trace_ids=list(row["source_trace_ids"] or []),
        ingest_status=IngestStatus(row["ingest_status"]),
        sampling_weight=row.get("sampling_weight"),
        inclusion_probability=row.get("inclusion_probability"),
        sampling_signals=row.get("sampling_signals"),
        ingest_reason=row.get("ingest_reason"),
    )


def _row_to_view(row: Any) -> InvestigationTrajectoryView:
    """Converts a joined BigQuery row into an InvestigationTrajectoryView model.

    Args:
        row: Joined BigQuery row containing trajectory and outcome columns.

    Returns:
        InvestigationTrajectoryView instance.
    """
    return InvestigationTrajectoryView(
        **_row_to_investigation_trajectory(row).model_dump(),
        outcome=TrajectoryProcessingState(row["outcome"]),
    )


def _row_to_manifest(row: Any) -> TrajectoryManifest:
    """Converts BigQuery manifest columns into a TrajectoryManifest model.

    Args:
        row: Row mapping containing manifest columns.

    Returns:
        TrajectoryManifest instance.
    """
    return TrajectoryManifest(
        observed_agent_key=row["agent_name"],
        trajectory_id=row["trajectory_id"],
        created_at=row["created_at"],
        status=TrajectoryStatus(row["status"]),
        step_count=row["turn_count"],
        agents=row["agents"],
        # Absent on an unversioned source that reports no named revision.
        agent_revision=row.get("agent_revision"),
        trajectory_format=row.get("trajectory_format"),
        header=row.get("header"),
        source_uri=row.get("source_uri"),
        source_updated_at=row.get("source_updated_at"),
        attachments=row.get("attachments"),
    )


def _row_to_step(row: Any) -> TrajectoryStep:
    """Converts BigQuery step columns into a TrajectoryStep model.

    Args:
        row: Row mapping containing step columns.

    Returns:
        TrajectoryStep instance.
    """
    return TrajectoryStep(
        observed_agent_key=row["agent_name"],
        trajectory_id=row["trajectory_id"],
        subagent_path=row.get("subagent_path"),
        step_index=row["turn_index"],
        created_at=row["created_at"],
        step=row["turn"],
    )
