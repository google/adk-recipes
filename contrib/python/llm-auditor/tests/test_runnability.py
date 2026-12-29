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

from unittest.mock import MagicMock, patch

import pytest


def test_agent_runnability(monkeypatch: pytest.MonkeyPatch) -> None:
    """Verify agent.py imports and defines the expected globals."""
    # Provide a dummy GCP project and patch google.auth.default() so import-time
    # credential lookups don't need ADC — the setup must happen before the import.
    monkeypatch.setenv("GOOGLE_CLOUD_PROJECT", "test-project")

    with patch(
        "google.auth.default", return_value=(MagicMock(), "test-project")
    ):
        import app.agent

    assert app.agent.root_agent is not None
    assert app.agent.app is not None


def test_fast_api_app_runnability(monkeypatch: pytest.MonkeyPatch) -> None:
    """Verify fast_api_app boots and exposes ADK, A2A, and Agent Engine routes."""
    monkeypatch.setenv("INTEGRATION_TEST", "1")
    monkeypatch.setenv("GOOGLE_CLOUD_PROJECT", "test-project")

    with patch(
        "google.auth.default", return_value=(MagicMock(), "test-project")
    ):
        from fastapi.testclient import TestClient

        from app.fast_api_app import app

    with TestClient(app) as client:
        resp = client.get("/list-apps")
        assert resp.status_code == 200
        assert "app" in resp.json()

        card_resp = client.get("/a2a/app/.well-known/agent-card.json")
        assert card_resp.status_code == 200

        route_paths = {getattr(route, "path", None) for route in app.routes}
        assert "/api/reasoning_engine" in route_paths
        assert "/api/stream_reasoning_engine" in route_paths
