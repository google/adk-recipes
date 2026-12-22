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

"""Run Alembic migrations programmatically at startup.

Called from ``startup.run_startup_checks`` after verifying the database
connection. The migration uses the process-wide Engine already created
by ``engine.build_engine``.
"""

from __future__ import annotations

import logging
from pathlib import Path

from alembic import command
from alembic.config import Config as AlembicConfig

logger = logging.getLogger(__name__)

_SQL_DIR = Path(__file__).resolve().parent
"""Directory containing ``alembic.ini`` and the ``alembic/`` folder."""


def build_alembic_config() -> AlembicConfig:
    """Build an Alembic config pointing at this package's migration scripts.

    Returns:
        Configured `AlembicConfig` with ``script_location`` resolved relative
        to this package regardless of the working directory.
    """
    alembic_cfg = AlembicConfig(str(_SQL_DIR / "alembic.ini"))
    alembic_cfg.set_main_option("script_location", str(_SQL_DIR / "alembic"))
    return alembic_cfg


def run_migrations() -> None:
    """Apply all pending Alembic migrations.

    Reads ``alembic.ini`` from the ``tools/sql/`` package directory and
    runs ``alembic upgrade head``. The migration environment
    (``alembic/env.py``) uses ``engine.get_engine()`` for the
    connection, so no URL is configured in the ini file.

    Raises:
        RuntimeError: If called before ``engine.build_engine()``.
        sqlalchemy.exc.SQLAlchemyError: If a migration SQL or DDL statement fails.
        alembic.util.exc.CommandError: If Alembic configuration or revision
            resolution fails.
    """
    alembic_cfg = build_alembic_config()

    logger.info("Running Alembic migrations (upgrade head)...")
    command.upgrade(alembic_cfg, "head")
    logger.info("Alembic migrations complete.")
