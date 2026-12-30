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
"""Skips the live tests when there are no Vertex AI credentials."""

import os

import pytest


def _has_vertex_credentials() -> bool:
    try:
        import google.auth

        _, project = google.auth.default()
    except Exception:
        return False
    return bool(os.getenv("GOOGLE_CLOUD_PROJECT") or project)


def pytest_collection_modifyitems(config, items) -> None:
    if _has_vertex_credentials():
        return
    skip = pytest.mark.skip(
        reason="needs Application Default Credentials and GOOGLE_CLOUD_PROJECT"
    )
    for item in items:
        item.add_marker(skip)
