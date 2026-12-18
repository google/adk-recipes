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

"""Process-wide Cloud SQL connection, created once at startup.

Two ways to connect, chosen by configuration:

- **Deployed** (``AQA_CLOUDSQL_INSTANCE`` is set): the Cloud SQL Python
  Connector negotiates a private-IP connection with IAM database auth.
  No passwords, no sidecar proxy.
- **Local dev / CI** (``AQA_DATABASE_URL`` is set): a direct
  ``postgresql+pg8000://`` URL that bypasses the Connector, pointing at
  a local PostgreSQL (typically Docker).

Both produce one SQLAlchemy ``Engine`` with a small connection pool.
Every SQL store receives this Engine — nobody creates their own.
"""

from __future__ import annotations

import logging
import threading
from typing import TYPE_CHECKING

import sqlalchemy
from sqlalchemy import event

if TYPE_CHECKING:
    from typing import Protocol

    from ambient_quality_agent.config import Config
    from sqlalchemy import Engine

    class _Closable(Protocol):
        def close(self) -> None: ...

    class _DBAPICursor(Protocol):
        def execute(self, statement: str) -> object: ...
        def close(self) -> None: ...

    class _DBAPIConnection(Protocol):
        def cursor(self) -> _DBAPICursor: ...
        def commit(self) -> None: ...


logger = logging.getLogger(__name__)

# Module-level singleton. ``build_engine`` sets it once; ``get_engine``
# returns it.  A process that never calls ``build_engine`` gets a clear
# error from ``get_engine`` instead of a silent None.
_engine: Engine | None = None
_connector: _Closable | None = None
_lock = threading.Lock()

# Schema name for all AQuA tables.
SCHEMA = "aqa"


def _resolve_iam_user(cfg: Config) -> str:
    """Resolve the PostgreSQL IAM username for Cloud SQL connections.

    Uses ``cfg.cloudsql_user`` when set; otherwise resolves the running
    service account from Application Default Credentials. Trims the
    ``.gserviceaccount.com`` suffix to match the Cloud SQL IAM role format.

    Args:
        cfg: Application configuration with optional ``cloudsql_user``.

    Returns:
        The PostgreSQL IAM username (for example ``sa@project.iam``).

    Raises:
        RuntimeError: If no IAM database username can be determined.
    """
    if cfg.cloudsql_user:
        return cfg.cloudsql_user.removesuffix(".gserviceaccount.com")

    import google.auth
    import google.auth.transport.requests

    credentials, _ = google.auth.default()
    email = getattr(credentials, "service_account_email", "")
    if email == "default":
        credentials.refresh(google.auth.transport.requests.Request())
        email = getattr(credentials, "service_account_email", "")
    if not email or email == "default":
        raise RuntimeError(
            "Could not resolve a Cloud SQL IAM user from Application Default "
            "Credentials. Set AQA_CLOUDSQL_USER explicitly."
        )
    return str(email).removesuffix(".gserviceaccount.com")


def build_engine(cfg: Config) -> Engine:
    """Create the process-wide SQLAlchemy Engine from configuration.

    Call this once at startup (from ``configure_providers``). Every SQL
    store shares the returned Engine.

    Args:
        cfg: Application configuration. Reads ``database_url`` for direct
            local/CI connections, or ``cloudsql_instance``,
            ``cloudsql_database``, and ``cloudsql_user`` for Cloud SQL
            Connector connections.

    Returns:
        The singleton Engine.

    Raises:
        RuntimeError: If called more than once, or if deployed mode cannot
            resolve an IAM database user.
    """
    global _engine, _connector

    with _lock:
        if _engine is not None:
            raise RuntimeError(
                "build_engine() was already called. The Engine is a "
                "process-wide singleton — call get_engine() instead."
            )

        if cfg.database_url:
            # Local dev / CI: direct URL to a local PostgreSQL.
            engine = sqlalchemy.create_engine(
                cfg.database_url,
                pool_size=3,
                max_overflow=2,
                pool_pre_ping=True,
                pool_recycle=1800,
            )
            logger.info(
                "Cloud SQL engine: direct connection via AQA_DATABASE_URL."
            )
        else:
            # Deployed: use the Cloud SQL Python Connector.
            from google.cloud.sql.connector import Connector, IPTypes

            iam_user = _resolve_iam_user(cfg)
            connector = Connector(refresh_strategy="LAZY")

            def _connect() -> object:
                return connector.connect(
                    cfg.cloudsql_instance,
                    "pg8000",
                    user=iam_user,
                    db=cfg.cloudsql_database,
                    ip_type=IPTypes.PRIVATE,
                    enable_iam_auth=True,
                )

            try:
                engine = sqlalchemy.create_engine(
                    "postgresql+pg8000://",
                    creator=_connect,
                    pool_size=3,
                    max_overflow=2,
                    pool_pre_ping=True,
                    pool_recycle=1800,
                )
            except Exception:
                connector.close()
                raise
            _connector = connector
            logger.info(
                "Cloud SQL engine: connector to %s, database %s, user %s.",
                cfg.cloudsql_instance,
                cfg.cloudsql_database,
                iam_user,
            )

        # Pin every connection to UTC so DATE() casts match BigQuery, and
        # commit so SQLAlchemy's reset-on-return ROLLBACK does not revert
        # these session settings.
        @event.listens_for(engine, "connect")
        def _configure_connection(
            dbapi_conn: _DBAPIConnection, _rec: object
        ) -> None:
            cursor = dbapi_conn.cursor()
            try:
                cursor.execute("SET TimeZone = 'UTC'")
                cursor.execute("SET statement_timeout = '60s'")
            finally:
                cursor.close()
            dbapi_conn.commit()

        _engine = engine
        return engine


def get_engine() -> Engine:
    """Return the singleton Engine, or raise if startup hasn't run.

    Returns:
        The process-wide Engine.

    Raises:
        RuntimeError: If ``build_engine`` has not been called yet.
    """
    if _engine is None:
        raise RuntimeError(
            "get_engine() called before build_engine(). "
            "backends.configure_providers() must run first."
        )
    return _engine


def dispose() -> None:
    """Shut down the Engine and Connector.

    Called once during process shutdown (FastAPI lifespan teardown).
    """
    global _engine, _connector

    with _lock:
        engine = _engine
        connector = _connector
        _engine = None
        _connector = None
        try:
            if engine is not None:
                engine.dispose()
                logger.info("Cloud SQL engine disposed.")
        finally:
            if connector is not None:
                connector.close()
                logger.info("Cloud SQL connector closed.")
