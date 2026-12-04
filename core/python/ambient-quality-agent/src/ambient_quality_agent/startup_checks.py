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

"""What AQA checks once, at boot.

The schema tests hold the models to the Terraform declarations; these check
whether a deployment's tables caught up with them, which otherwise surfaces as
a load job failing per write. The investigation and insight checks only log;
the trajectory check stops startup because Terraform must add missing columns
on the trajectory tables before the engine runs. Kept out of `fast_api_app` so
a test can drive a check without building the ADK app.
"""

from __future__ import annotations

import asyncio
import logging
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from ambient_quality_agent.config import Config
    from ambient_quality_agent.tools.insights.bigquery_store import (
        BigQueryInsightStore,
    )
    from ambient_quality_agent.tools.trajectories.bigquery_store import (
        BigQueryTrajectoryStore,
    )

logger = logging.getLogger(__package__)


async def check_investigations_schema() -> None:
    """Name any investigation-record column AQA writes that the live table lacks.

    Never blocks startup; an unreachable table logs at info, not error.
    """
    try:
        from ambient_quality_agent import config as config_module
        from ambient_quality_agent.tools.investigations.bigquery_store import (
            BigQueryInvestigationStore,
        )

        cfg = config_module.config or config_module.load()
        store = BigQueryInvestigationStore.from_config(cfg)
        missing = await asyncio.to_thread(store.list_missing_columns)
    except Exception:
        logger.exception("could not check the investigations table's schema")
        return
    if missing is None:
        logger.info(
            "investigations table not reachable yet; skipping the schema check"
        )
    elif missing:
        logger.error(
            "investigations table is missing column(s) %s that AQA writes; every "
            "write touching them will fail until the schema is updated "
            "(terraform/modules/aqa/schemas/investigations.json).",
            missing,
        )


async def check_insights_schema() -> None:
    """Name any insight column AQA writes that the live tables lack.

    Per table, so one unreachable table does not hide drift in the other.
    """
    try:
        from ambient_quality_agent import config as config_module

        cfg = config_module.config or config_module.load()
        store = _build_insight_store(cfg)
        missing = await asyncio.to_thread(store.list_missing_columns)
    except Exception:
        logger.exception("could not check the insight tables' schema")
        return
    for table, columns in missing.items():
        if columns is None:
            logger.info(
                "%s table not reachable yet; skipping the schema check", table
            )
        elif columns:
            logger.error(
                "%s table is missing column(s) %s that AQA writes; every write "
                "touching them will fail until the schema is updated "
                "(terraform/modules/aqa/schemas/%s.json).",
                table,
                columns,
                table,
            )


async def check_trajectory_payloads_schema() -> None:
    """Stops startup when any trajectory table lacks a declared column.

    Checks ``trajectories`` (including nested ``sampling_signals`` fields),
    ``trajectory_payloads``, and ``trajectory_payload_turns``. Load jobs never
    add columns, so writes that populate a missing column fail. An unreachable
    table or a store setup failure is logged and does not block startup.

    Raises:
        RuntimeError: If a reachable table lacks a declared column, naming each
            table and its missing columns.
    """
    try:
        from ambient_quality_agent import config as config_module

        cfg = config_module.config or config_module.load()
        store = _build_trajectory_store(cfg)
        missing = await asyncio.to_thread(store.list_missing_columns)
    except Exception:
        logger.exception("could not check the trajectory tables' schema")
        return
    drifted = {}
    for table, columns in missing.items():
        if columns is None:
            logger.info(
                "%s table not reachable yet; skipping the schema check", table
            )
        elif columns:
            drifted[table] = columns
    if not drifted:
        return
    message = "; ".join(
        f"{table} is missing column(s) {', '.join(columns)}"
        for table, columns in drifted.items()
    ) + (
        ". Apply the Terraform module, or run the `bq update --schema` lines "
        "in extension/README.md, before deploying this engine "
        "(terraform/modules/aqa/schemas/)."
    )
    logger.error(message)
    raise RuntimeError(message)


def _build_trajectory_store(cfg: Config) -> BigQueryTrajectoryStore:
    """Builds a `BigQueryTrajectoryStore` over the configured dataset.

    Its agent scope goes unused: a schema read runs no query.

    Args:
        cfg: Configuration specifying dataset coordinates.

    Returns:
        BigQueryTrajectoryStore instance for schema inspection.
    """
    from ambient_quality_agent import clients
    from ambient_quality_agent.tools.trajectories.bigquery_store import (
        BigQueryTrajectoryStore,
    )

    return BigQueryTrajectoryStore(
        client=clients.create_bigquery_client(
            cfg.project_id, cfg.aqa_dataset_location
        ),
        project_id=cfg.project_id,
        dataset=cfg.aqa_dataset,
        observed_agent_key=cfg.resolve_agent_key(),
    )


def _build_insight_store(cfg: Config) -> BigQueryInsightStore:
    """Builds a `BigQueryInsightStore` over the configured dataset.

    The store's own factories bind it to a session or to workflow state, and a
    schema read has neither. Its agent scope goes unused: no query is run.

    Args:
        cfg: Configuration specifying dataset coordinates.

    Returns:
        BigQueryInsightStore instance for schema inspection.
    """
    from ambient_quality_agent import clients
    from ambient_quality_agent.tools.insights.bigquery_store import (
        BigQueryInsightStore,
    )

    return BigQueryInsightStore(
        client=clients.create_bigquery_client(
            cfg.project_id, cfg.aqa_dataset_location
        ),
        project_id=cfg.project_id,
        dataset=cfg.aqa_dataset,
        observed_agent_key=cfg.resolve_agent_key(),
    )
