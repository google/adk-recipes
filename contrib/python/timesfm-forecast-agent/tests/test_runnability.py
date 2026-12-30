# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Runnability tests for the recipe."""

import sys

import pytest


def _import_afresh(monkeypatch, name: str) -> None:
    """Makes the next import of module `name` run it again.

    A module another test imported first would otherwise come from
    sys.modules, untouched by the environment this test sets. The module the
    other tests hold is put back when the test ends.
    """
    package, _, attribute = name.rpartition(".")
    parent = sys.modules.get(package)
    if parent is not None and hasattr(parent, attribute):
        monkeypatch.setattr(parent, attribute, getattr(parent, attribute))
    monkeypatch.delitem(sys.modules, name, raising=False)


def test_agent_runnability(monkeypatch) -> None:
    """Verify agent.py imports and defines the expected globals."""
    # set INTEGRATION_TEST so helpers imported by agent.py take their mock path —
    # the setup must happen before the import.
    monkeypatch.setenv("INTEGRATION_TEST", "TRUE")
    before = sys.modules.get("app.agent")
    _import_afresh(monkeypatch, "app.agent")

    import app.agent

    assert app.agent is not before
    assert app.agent.root_agent is not None
    assert app.agent.app is not None


def test_web_server_runnability(monkeypatch) -> None:
    """The FastAPI app boots and serves /list-apps and the A2A agent card."""
    # Same reason as above: no Cloud telemetry exporters in tests.
    monkeypatch.setenv("INTEGRATION_TEST", "TRUE")
    _import_afresh(monkeypatch, "app.fast_api_app")
    from fastapi.testclient import TestClient

    from app.fast_api_app import app as server

    # Entering the client runs the lifespan, which attaches the A2A routes.
    with TestClient(server) as client:
        apps = client.get("/list-apps")
        card = client.get("/a2a/app/.well-known/agent-card.json")

    assert apps.status_code == 200
    assert "app" in apps.json()
    assert card.status_code == 200
    assert card.json()["name"]


@pytest.fixture
def services(monkeypatch):
    """app_utils.services with no service configured and nothing cached."""
    from app.app_utils import services as module

    for name in ("SESSION_SERVICE_URI", "GOOGLE_CLOUD_AGENT_ENGINE_ID"):
        monkeypatch.delenv(name, raising=False)
    cached = (module.get_session_service, module.get_memory_service)
    for service in cached:
        service.cache_clear()
    yield module
    for service in cached:
        service.cache_clear()


def test_the_shared_session_uri_is_not_resolved_through_itself(
    services, monkeypatch
) -> None:
    """shared://session is the recipe's own registration: resolving it in
    get_session_service would call get_session_service again, without end."""
    from google.adk.sessions.in_memory_session_service import (
        InMemorySessionService,
    )

    monkeypatch.setenv("SESSION_SERVICE_URI", services.SESSION_SERVICE_URI)
    assert isinstance(services.get_session_service(), InMemorySessionService)


@pytest.mark.parametrize("engine_id", ["", "   "])
def test_a_blank_agent_engine_id_selects_no_agent_engine_service(
    services, monkeypatch, engine_id
) -> None:
    """.env.example declares GOOGLE_CLOUD_AGENT_ENGINE_ID empty."""
    from google.adk.memory.in_memory_memory_service import InMemoryMemoryService
    from google.adk.sessions.in_memory_session_service import (
        InMemorySessionService,
    )

    monkeypatch.setenv("GOOGLE_CLOUD_AGENT_ENGINE_ID", engine_id)
    assert isinstance(services.get_memory_service(), InMemoryMemoryService)
    assert isinstance(services.get_session_service(), InMemorySessionService)


def test_an_agent_engine_id_selects_its_memory_bank(
    services, monkeypatch
) -> None:
    from google.adk.memory.vertex_ai_memory_bank_service import (
        VertexAiMemoryBankService,
    )

    monkeypatch.setenv("GOOGLE_CLOUD_AGENT_ENGINE_ID", "456")
    assert isinstance(services.get_memory_service(), VertexAiMemoryBankService)


def test_the_reasoning_engine_routes_use_the_recipes_services(
    monkeypatch,
) -> None:
    """AdkApp picks Memory Bank whenever GOOGLE_CLOUD_AGENT_ENGINE_ID is
    present, even empty, unless it is given a memory service builder."""
    from fastapi import FastAPI
    from fastapi.testclient import TestClient

    from app.app_utils import reasoning_engine_adapter
    from app.app_utils import services as module

    built = {}

    class FakeAdkApp:
        def __init__(self, **kwargs):
            built.update(kwargs)

        def set_up(self):
            pass

        def register_operations(self):
            return {"": ["ping"]}

        def ping(self):
            return "pong"

    monkeypatch.setattr(reasoning_engine_adapter, "AdkApp", FakeAdkApp)
    server = FastAPI()
    reasoning_engine_adapter.attach_reasoning_engine_routes(server)
    answer = TestClient(server).post(
        "/api/reasoning_engine", json={"class_method": "ping"}
    )
    assert answer.json() == {"output": "pong"}
    assert built["memory_service_builder"] is module.get_memory_service
    assert built["session_service_builder"] is module.get_session_service
    assert built["artifact_service_builder"] is module.get_artifact_service
