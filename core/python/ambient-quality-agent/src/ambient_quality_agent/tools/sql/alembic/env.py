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

"""Alembic environment for AQuA Cloud SQL migrations.

This module is loaded by Alembic when running migrations. It configures
the migration context to use the application's existing Engine (from
``engine.get_engine()``) and the shared ``schema.metadata``.
"""

from __future__ import annotations

from alembic import context
from ambient_quality_agent.tools.sql.engine import get_engine
from ambient_quality_agent.tools.sql.schema import metadata
from sqlalchemy import text


def run_migrations_online() -> None:
    """Run migrations against the live database engine.

    Uses the process-wide Engine that ``build_engine`` already created,
    so no separate connection configuration is needed.
    """
    engine = get_engine()

    with engine.connect() as connection:
        context.configure(
            connection=connection,
            target_metadata=metadata,
            version_table="alembic_version",
            version_table_schema=metadata.schema,
        )
        with context.begin_transaction():
            # Prevent concurrent startup migrations across multi-instance deploys.
            if connection.dialect.name == "postgresql":
                connection.execute(text("SELECT pg_advisory_xact_lock(726001)"))
            context.run_migrations()


run_migrations_online()
