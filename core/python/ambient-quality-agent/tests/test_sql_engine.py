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

"""Cloud SQL engine and startup tests.

The ``postgres`` tests need a running PostgreSQL instance. Run them with
``make test-postgres``, which starts a Docker container automatically.
"""

from __future__ import annotations

import os
import types
from typing import TYPE_CHECKING

import pytest
from ambient_quality_agent.tools.sql import engine as engine_module
from ambient_quality_agent.tools.sql.engine import SCHEMA
from sqlalchemy import text

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator


def test_get_engine_before_build_raises(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Calling get_engine before build_engine gives a clear error."""
    monkeypatch.setattr(engine_module, "_engine", None)
    with pytest.raises(RuntimeError, match="build_engine"):
        engine_module.get_engine()


def test_build_engine_twice_raises(monkeypatch: pytest.MonkeyPatch) -> None:
    """The Engine is a singleton — building it twice is a bug."""
    monkeypatch.setattr(engine_module, "_engine", object())
    fake_cfg = types.SimpleNamespace(
        cloudsql_instance="p:r:i",
        cloudsql_database="aqa",
        cloudsql_user="",
        database_url="",
    )
    with pytest.raises(RuntimeError, match="already called"):
        engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]


def test_build_engine_deployed_passes_iam_user_from_config(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Deployed mode passes the trimmed IAM username to connector.connect()."""
    from google.cloud.sql import connector as connector_module

    monkeypatch.setattr(engine_module, "_engine", None)
    monkeypatch.setattr(engine_module, "_connector", None)

    connect_calls: list[tuple[tuple[object, ...], dict[str, object]]] = []
    closed: list[bool] = []

    class _FakeConnector:
        def __init__(self, *, refresh_strategy: str) -> None:
            assert refresh_strategy == "LAZY"

        def connect(self, *args: object, **kwargs: object) -> object:
            connect_calls.append((args, kwargs))
            return object()

        def close(self) -> None:
            closed.append(True)

    monkeypatch.setattr(connector_module, "Connector", _FakeConnector)

    captured_creator: list[Callable[[], object]] = []

    def _fake_create_engine(
        url: str, *, creator: Callable[[], object], **kwargs: object
    ) -> object:
        assert url == "postgresql+pg8000://"
        captured_creator.append(creator)
        return types.SimpleNamespace(dispose=lambda: None)

    monkeypatch.setattr(
        engine_module.sqlalchemy, "create_engine", _fake_create_engine
    )
    monkeypatch.setattr(
        engine_module.event, "listens_for", lambda _eng, _ev: lambda fn: fn
    )

    fake_cfg = types.SimpleNamespace(
        cloudsql_instance="proj:us-central1:inst",
        cloudsql_database="aqa",
        cloudsql_user="aqa-engine@proj.iam.gserviceaccount.com",
        database_url="",
    )
    try:
        engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]
        assert len(captured_creator) == 1
        captured_creator[0]()
    finally:
        engine_module.dispose()

    assert len(connect_calls) == 1
    args, kwargs = connect_calls[0]
    assert args == ("proj:us-central1:inst", "pg8000")
    assert kwargs == {
        "user": "aqa-engine@proj.iam",
        "db": "aqa",
        "ip_type": connector_module.IPTypes.PRIVATE,
        "enable_iam_auth": True,
    }
    assert closed == [True]


def test_resolve_iam_user_falls_back_to_refreshed_adc(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """When cloudsql_user is empty, ADC credentials are refreshed and trimmed."""
    import google.auth

    class _FakeCreds:
        service_account_email = "default"

        def refresh(self, _request: object) -> None:
            self.service_account_email = (
                "engine-sa@proj.iam.gserviceaccount.com"
            )

    monkeypatch.setattr(google.auth, "default", lambda: (_FakeCreds(), "proj"))
    fake_cfg = types.SimpleNamespace(cloudsql_user="")

    assert (
        engine_module._resolve_iam_user(fake_cfg)  # type: ignore[arg-type]
        == "engine-sa@proj.iam"
    )


def test_resolve_iam_user_raises_without_sa_or_config(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A missing IAM user raises a clear error instead of KeyError later."""
    import google.auth

    monkeypatch.setattr(google.auth, "default", lambda: (object(), "proj"))
    fake_cfg = types.SimpleNamespace(cloudsql_user="")

    with pytest.raises(RuntimeError, match="AQA_CLOUDSQL_USER"):
        engine_module._resolve_iam_user(fake_cfg)  # type: ignore[arg-type]


def test_connect_listener_commits_session_settings(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The connect hook commits SET TimeZone and SET statement_timeout."""
    monkeypatch.setattr(engine_module, "_engine", None)
    monkeypatch.setattr(engine_module, "_connector", None)

    listeners: list[Callable[[object, object], None]] = []

    def _capture_listener(
        _eng: object, event_name: str
    ) -> Callable[
        [Callable[[object, object], None]], Callable[[object, object], None]
    ]:
        assert event_name == "connect"

        def _register(
            fn: Callable[[object, object], None],
        ) -> Callable[[object, object], None]:
            listeners.append(fn)
            return fn

        return _register

    monkeypatch.setattr(
        engine_module.sqlalchemy,
        "create_engine",
        lambda *_a, **_kw: types.SimpleNamespace(dispose=lambda: None),
    )
    monkeypatch.setattr(engine_module.event, "listens_for", _capture_listener)

    fake_cfg = types.SimpleNamespace(
        cloudsql_instance="",
        cloudsql_database="aqa",
        cloudsql_user="",
        database_url="postgresql+pg8000://aqa:aqa@localhost:5432/aqa",
    )
    try:
        engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]
        assert len(listeners) == 1
        hook = listeners[0]

        executed: list[str] = []
        cursor_closed: list[bool] = []
        committed: list[bool] = []

        class _FakeCursor:
            def execute(self, sql: str) -> None:
                executed.append(sql)

            def close(self) -> None:
                cursor_closed.append(True)

        class _FakeConn:
            def cursor(self) -> _FakeCursor:
                return _FakeCursor()

            def commit(self) -> None:
                committed.append(True)

        hook(_FakeConn(), None)
    finally:
        engine_module.dispose()

    assert executed == ["SET TimeZone = 'UTC'", "SET statement_timeout = '60s'"]
    assert cursor_closed == [True]
    assert committed == [True]


def test_dispose_closes_connector_even_if_engine_dispose_raises(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A failing engine.dispose() must still close the connector and reset."""
    connector_closed: list[bool] = []

    class _FailingEngine:
        def dispose(self) -> None:
            raise RuntimeError("pool error")

    class _FakeConnector:
        def close(self) -> None:
            connector_closed.append(True)

    monkeypatch.setattr(engine_module, "_engine", _FailingEngine())
    monkeypatch.setattr(engine_module, "_connector", _FakeConnector())

    with pytest.raises(RuntimeError, match="pool error"):
        engine_module.dispose()

    assert connector_closed == [True]
    assert engine_module._engine is None
    assert engine_module._connector is None


@pytest.mark.postgres
class TestWithPostgres:
    """Tests that run against a real PostgreSQL instance.

    ``make test-postgres`` sets ``AQA_DATABASE_URL`` and starts Docker.
    """

    @pytest.fixture(autouse=True)
    def _reset_engine(self) -> Iterator[None]:
        """Ensure each test gets a fresh engine."""
        original_engine = engine_module._engine
        original_connector = engine_module._connector
        engine_module._engine = None
        engine_module._connector = None
        yield
        if engine_module._engine is not None:
            engine_module._engine.dispose()
        engine_module._engine = original_engine
        engine_module._connector = original_connector

    def test_build_engine_from_database_url(self) -> None:
        """Engine connects via AQA_DATABASE_URL to a local PostgreSQL."""
        url = os.environ.get("AQA_DATABASE_URL")
        if not url:
            pytest.skip("AQA_DATABASE_URL not set")

        fake_cfg = types.SimpleNamespace(
            cloudsql_instance="",
            cloudsql_database="aqa",
            cloudsql_user="",
            database_url=url,
        )
        eng = engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]

        with eng.connect() as conn:
            result = conn.execute(text("SELECT 1 AS n"))
            assert result.scalar() == 1

    def test_startup_creates_schema(self) -> None:
        """run_startup_checks creates the aqa schema."""
        from ambient_quality_agent.tools.sql.startup import run_startup_checks

        url = os.environ.get("AQA_DATABASE_URL")
        if not url:
            pytest.skip("AQA_DATABASE_URL not set")

        fake_cfg = types.SimpleNamespace(
            cloudsql_instance="",
            cloudsql_database="aqa",
            cloudsql_user="",
            database_url=url,
        )
        engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]
        run_startup_checks()

        eng = engine_module.get_engine()
        with eng.connect() as conn:
            result = conn.execute(
                text(
                    "SELECT schema_name FROM information_schema.schemata "
                    "WHERE schema_name = :s"
                ),
                {"s": SCHEMA},
            )
            assert result.scalar() == SCHEMA

    def test_connections_use_utc(self) -> None:
        """Every connection keeps UTC timezone and timeout across pool reuse."""
        url = os.environ.get("AQA_DATABASE_URL")
        if not url:
            pytest.skip("AQA_DATABASE_URL not set")

        fake_cfg = types.SimpleNamespace(
            cloudsql_instance="",
            cloudsql_database="aqa",
            cloudsql_user="",
            database_url=url,
        )
        engine_module.build_engine(fake_cfg)  # type: ignore[arg-type]

        eng = engine_module.get_engine()
        # First read-only checkout triggers reset_on_return ROLLBACK.
        with eng.connect() as conn:
            assert conn.execute(text("SHOW timezone")).scalar() == "UTC"
        # Second checkout reuses the pooled connection and must keep settings.
        with eng.connect() as conn:
            assert conn.execute(text("SHOW timezone")).scalar() == "UTC"
            assert (
                conn.execute(text("SHOW statement_timeout")).scalar() == "1min"
            )
