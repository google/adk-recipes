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

from collections.abc import Iterator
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
