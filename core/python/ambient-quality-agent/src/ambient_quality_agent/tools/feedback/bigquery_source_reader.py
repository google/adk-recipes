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

"""BigQuery implementation of `FeedbackSourceReader`.

Reads canonical ``trajectory_feedback`` rows from a customer table or SQL view
in ``feedback_location``, independent of AQuA's internal storage backend.
"""

from __future__ import annotations

import collections
import datetime as dt
import json
import logging
from collections.abc import Mapping, Sequence
from typing import Any

from ambient_quality_agent.core.labels import build_request_labels
from ambient_quality_agent.tools.feedback.models import TrajectoryFeedback
from ambient_quality_agent.tools.feedback.store import parse_feedback_table_ref
from google.cloud import bigquery
from pydantic import ValidationError

logger = logging.getLogger(__name__)

__all__ = [
    "DEFAULT_FEEDBACK_JOB_TIMEOUT_MS",
    "MAX_FEEDBACK_BYTES_BILLED",
    "BigQueryFeedbackSourceReader",
    "parse_json_object",
    "row_to_feedback",
]

DEFAULT_FEEDBACK_JOB_TIMEOUT_MS = 30 * 60 * 1000
"""Server-side timeout of a feedback BigQuery job (matches `BigQueryJobFetcher`)."""

MAX_FEEDBACK_BYTES_BILLED = 1 << 40
"""Maximum bytes billed per feedback query (1 TiB, matching `BigQueryJobFetcher`)."""


def _build_page_feedback_sql(source_table_ref: str) -> str:
    """Builds the parameterized query fetching feedback for sampled trajectories.

    Args:
        source_table_ref: Validated ``project.dataset.table`` identifier.

    Returns:
        Parameterized BigQuery SQL string.
    """
    return f"""
SELECT
  feedback_id,
  trajectory_id,
  agent_name,
  step_id,
  created_at,
  score,
  tags,
  comment,
  producer_type,
  producer_id,
  provider,
  provider_ref,
  TO_JSON_STRING(runtime_metadata) AS runtime_metadata_json,
  TO_JSON_STRING(metadata) AS metadata_json
FROM `{source_table_ref}`
WHERE created_at >= @window_start
  AND (agent_name IS NULL OR agent_name = @agent_name)
  AND trajectory_id IN UNNEST(@trajectory_ids)
  AND feedback_id IS NOT NULL
  AND producer_type IS NOT NULL
  AND provider IS NOT NULL
  AND score IS NOT NULL
  AND NOT IS_NAN(score)
  AND score BETWEEN 0.0 AND 1.0
QUALIFY ROW_NUMBER() OVER (
  PARTITION BY trajectory_id, feedback_id
  ORDER BY created_at DESC
) = 1
ORDER BY trajectory_id ASC, created_at ASC, feedback_id ASC
"""  # noqa: S608 - source_table_ref is validated by parse_feedback_table_ref; values are parameterized


class BigQueryFeedbackSourceReader:
    """Reads canonical customer feedback from a BigQuery table or view."""

    def __init__(
        self,
        *,
        source_client: bigquery.Client,
        source_table_ref: str,
    ) -> None:
        """Initializes the source reader for one customer feedback table or view.

        Args:
            source_client: BigQuery client bound to ``feedback_location``.
            source_table_ref: Validated ``project.dataset.table`` identifier,
                or empty string to disable source queries.

        Raises:
            ValueError: If `source_table_ref` is non-empty and fails identifier
                validation.
        """
        if source_table_ref:
            parse_feedback_table_ref(source_table_ref)
        self._source_client = source_client
        self._source_table_ref = source_table_ref

    def list_trajectory_feedback(
        self,
        agent_name: str,
        trajectory_ids: Sequence[str],
        window_start: dt.datetime,
    ) -> dict[str, list[TrajectoryFeedback]]:
        """Lists deduplicated source feedback items for `trajectory_ids`.

        Args:
            agent_name: Observed agent's telemetry name.
            trajectory_ids: Sampled trajectory identifiers on the current page.
            window_start: Inclusive lower bound on ``created_at``.

        Returns:
            Mapping from ``trajectory_id`` to chronologically ordered
            `TrajectoryFeedback` records.
        """
        unique_ids = list(dict.fromkeys(trajectory_ids))
        if not unique_ids or not self._source_table_ref:
            return {}

        rows = self._run_query(
            _build_page_feedback_sql(self._source_table_ref),
            [
                bigquery.ScalarQueryParameter(
                    "window_start", "TIMESTAMP", window_start
                ),
                bigquery.ScalarQueryParameter(
                    "agent_name", "STRING", agent_name
                ),
                bigquery.ArrayQueryParameter(
                    "trajectory_ids", "STRING", unique_ids
                ),
            ],
        )

        grouped: dict[str, list[TrajectoryFeedback]] = collections.defaultdict(
            list
        )
        invalid_count = 0
        for row in rows:
            record = row_to_feedback(row)
            if record is None:
                invalid_count += 1
                continue
            grouped[record.trajectory_id].append(record)

        if invalid_count > 0:
            logger.warning(
                "Skipped %d malformed feedback row(s) from %s during page load.",
                invalid_count,
                self._source_table_ref,
            )
        return dict(grouped)

    def _run_query(
        self,
        sql: str,
        params: list[Any],
    ) -> bigquery.table.RowIterator:
        """Executes a parameterized query with AQuA billing labels and guardrails.

        Args:
            sql: Parameterized SQL statement.
            params: Query parameter list.

        Returns:
            Resulting `RowIterator`.
        """
        job_config = bigquery.QueryJobConfig(
            query_parameters=params,
            labels=build_request_labels(),
            maximum_bytes_billed=MAX_FEEDBACK_BYTES_BILLED,
            job_timeout_ms=DEFAULT_FEEDBACK_JOB_TIMEOUT_MS,
        )
        return self._source_client.query(sql, job_config=job_config).result()


def parse_json_object(raw: str | None) -> dict[str, Any] | None:
    """Parses a BigQuery ``TO_JSON_STRING`` value into a dictionary.

    BigQuery serializes SQL ``NULL`` as the string literal ``"null"``, which
    decodes to ``None``. Non-object JSON values and malformed strings return
    ``None`` so an unusable attribute payload does not drop the feedback row.

    Args:
        raw: JSON string returned by ``TO_JSON_STRING``, or ``None``.

    Returns:
        Parsed dictionary, or ``None`` if unset or not a JSON object.
    """
    if not raw:
        return None
    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError:
        logger.warning("Could not parse JSON object column value.")
        return None
    return parsed if isinstance(parsed, dict) else None


def row_to_feedback(
    row: bigquery.table.Row | Mapping[str, Any],
) -> TrajectoryFeedback | None:
    """Converts a BigQuery result row into a validated `TrajectoryFeedback`.

    Args:
        row: `bigquery.table.Row` or mapping containing the canonical feedback
            columns with ``TO_JSON_STRING``-encoded ``runtime_metadata_json``
            and ``metadata_json`` fields.

    Returns:
        Validated `TrajectoryFeedback`, or ``None`` if the row fails Pydantic
        validation.
    """
    try:
        return TrajectoryFeedback(
            feedback_id=row["feedback_id"],
            trajectory_id=row["trajectory_id"],
            agent_name=row["agent_name"],
            step_id=row["step_id"],
            created_at=row["created_at"],
            score=row["score"],
            tags=row["tags"],
            comment=row["comment"],
            producer_type=row["producer_type"],
            producer_id=row["producer_id"],
            provider=row["provider"],
            provider_ref=row["provider_ref"],
            runtime_metadata=parse_json_object(row["runtime_metadata_json"]),
            metadata=parse_json_object(row["metadata_json"]),
        )
    except ValidationError:
        return None
