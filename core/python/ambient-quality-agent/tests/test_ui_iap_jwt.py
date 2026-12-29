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

"""Tests for the IAP JWT verification middleware in ui/app.py."""

from __future__ import annotations

import logging
from collections.abc import Iterator
from typing import Any
from unittest.mock import patch

import pytest
from fastapi.testclient import TestClient

import app as ui_app


@pytest.fixture
def client_jwt_on() -> Iterator[TestClient]:
    """TestClient with IAP JWT verification enabled."""
    with patch.object(ui_app, "_IAP_VERIFY_JWT", True):
        yield TestClient(ui_app.app, raise_server_exceptions=False)


@pytest.fixture
def client_jwt_off() -> Iterator[TestClient]:
    """TestClient with IAP JWT verification disabled."""
    with patch.object(ui_app, "_IAP_VERIFY_JWT", False):
        yield TestClient(ui_app.app, raise_server_exceptions=False)


class TestIapJwtVerificationOn:
    """Tests with verification enabled."""

    def test_missing_jwt_returns_401(self, client_jwt_on: TestClient) -> None:
        response = client_jwt_on.get("/api/config")
        assert response.status_code == 401
        assert "Missing" in response.json()["error"]

    def test_garbage_jwt_returns_401(self, client_jwt_on: TestClient) -> None:
        with patch.object(
            ui_app, "verify_iap_jwt", side_effect=ValueError("bad token")
        ):
            response = client_jwt_on.get(
                "/api/config",
                headers={"x-goog-iap-jwt-assertion": "garbage"},
            )
        assert response.status_code == 401
        assert "Invalid" in response.json()["error"]

    def test_wrong_issuer_returns_401(self, client_jwt_on: TestClient) -> None:
        with patch.object(
            ui_app,
            "verify_iap_jwt",
            side_effect=ValueError("unexpected issuer"),
        ):
            response = client_jwt_on.get(
                "/api/config",
                headers={"x-goog-iap-jwt-assertion": "some.token"},
            )
        assert response.status_code == 401

    def test_expired_jwt_returns_401(self, client_jwt_on: TestClient) -> None:
        with patch.object(
            ui_app, "verify_iap_jwt", side_effect=ValueError("Token expired")
        ):
            response = client_jwt_on.get(
                "/api/config",
                headers={"x-goog-iap-jwt-assertion": "expired.token"},
            )
        assert response.status_code == 401

    def test_valid_jwt_passes_through(self, client_jwt_on: TestClient) -> None:
        with patch.object(
            ui_app, "verify_iap_jwt", return_value={"email": "user@google.com"}
        ):
            response = client_jwt_on.get(
                "/api/config",
                headers={"x-goog-iap-jwt-assertion": "valid.token"},
            )
        assert response.status_code != 401
        assert "IAP JWT" not in response.text

    def test_healthz_exempt(self, client_jwt_on: TestClient) -> None:
        response = client_jwt_on.get("/healthz")
        assert response.status_code == 200


class TestIapJwtVerificationOff:
    """Tests with verification disabled (local dev mode)."""

    def test_no_jwt_passes_through(self, client_jwt_off: TestClient) -> None:
        response = client_jwt_off.get("/api/config")
        assert response.status_code != 401


class _GoalBackend:
    """Stub agent client that stores any goal."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        return {"goal": (payload or {}).get("goal", "")}


def test_refusal_carries_the_security_headers(
    client_jwt_on: TestClient,
) -> None:
    response = client_jwt_on.get("/api/config")

    assert response.status_code == 401
    assert response.headers["x-content-type-options"] == "nosniff"
    assert response.headers["cache-control"] == "no-store"


def test_refused_write_is_audited(
    client_jwt_on: TestClient, caplog: pytest.LogCaptureFixture
) -> None:
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        response = client_jwt_on.put("/api/goal", json={"goal": "g"})

    assert response.status_code == 401
    assert (
        "ui_write_audit method=PUT path=/api/goal agent_key=default "
        "actor=local status=401" in caplog.text
    )


def test_verified_email_is_the_actor_of_the_write_audit(
    client_jwt_on: TestClient,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The deployment sets `AQA_IAP_VERIFY_JWT` and not `AQA_TRUST_IAP_HEADER`,
    so the signed claim is the only actor the audit can name."""
    monkeypatch.delenv("AQA_TRUST_IAP_HEADER", raising=False)
    monkeypatch.setattr(ui_app, "_get_backend_client", _GoalBackend)
    with (
        patch.object(
            ui_app,
            "verify_iap_jwt",
            return_value={"email": "alice@example.com"},
        ),
        caplog.at_level(logging.INFO, logger=ui_app.logger.name),
    ):
        response = client_jwt_on.put(
            "/api/goal",
            json={"goal": "g"},
            headers={
                "x-goog-iap-jwt-assertion": "valid.token",
                "x-goog-authenticated-user-email": "spoofed@evil.example",
            },
        )

    assert response.status_code == 200
    assert "actor=alice@example.com status=200" in caplog.text
    assert "spoofed" not in caplog.text


def test_refused_write_never_takes_its_actor_from_the_unsigned_header(
    client_jwt_on: TestClient,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A caller that got around IAP can send any email header. With JWT
    verification on, a refused request has no verified identity, also when
    `AQA_TRUST_IAP_HEADER` is set."""
    monkeypatch.setenv("AQA_TRUST_IAP_HEADER", "1")
    with caplog.at_level(logging.INFO, logger=ui_app.logger.name):
        response = client_jwt_on.put(
            "/api/goal",
            json={"goal": "g"},
            headers={"x-goog-authenticated-user-email": "spoofed@evil.example"},
        )

    assert response.status_code == 401
    assert "actor=local status=401" in caplog.text
    assert "spoofed" not in caplog.text
