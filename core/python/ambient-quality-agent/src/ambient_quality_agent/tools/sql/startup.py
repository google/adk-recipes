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

"""Cloud SQL startup checks — run once before serving traffic.

1. Test the database connection.
2. Create the ``aqa`` schema if it does not exist.
3. Run Alembic migrations to create or update tables and views.
"""

from __future__ import annotations

import logging

from ambient_quality_agent.tools.sql.engine import SCHEMA, get_engine
from sqlalchemy import text

logger = logging.getLogger(__name__)


def run_startup_checks() -> None:
    """Verify the Cloud SQL connection, create the schema, and run migrations.

    Called once at startup from ``configure_providers`` when
    ``storage_backend`` is ``cloudsql``.

    Raises:
        RuntimeError: If called before ``engine.build_engine()``.
        sqlalchemy.exc.SQLAlchemyError: If the database is unreachable or a
            schema/migration SQL statement fails.
        alembic.util.exc.CommandError: If Alembic configuration or revision
            resolution fails.
    """
    engine = get_engine()

    with engine.connect() as conn:
        # 1. Verify the connection works.
        result = conn.execute(text("SELECT 1"))
        result.close()
        logger.info("Cloud SQL startup: connection verified.")

        # 2. Create the schema if it does not exist.
        conn.execute(text(f"CREATE SCHEMA IF NOT EXISTS {SCHEMA}"))
        conn.commit()
        logger.info("Cloud SQL startup: schema '%s' ready.", SCHEMA)

    # 3. Run Alembic migrations (creates tables on first run, applies
    #    updates on subsequent runs).
    from ambient_quality_agent.tools.sql.migrations import run_migrations

    run_migrations()
