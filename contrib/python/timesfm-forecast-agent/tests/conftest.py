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

"""Load the documented values so tests run without a local .env, and keep
every test to itself.

Values already in the environment (or in .env, loaded by app/__init__.py)
take precedence; .env.example fills in anything missing. The recipe keeps its
defaults in .env.example only (house rule H26).
"""

from pathlib import Path

import pytest
from dotenv import load_dotenv

load_dotenv(
    Path(__file__).resolve().parents[1] / ".env.example", override=False
)


@pytest.fixture(autouse=True)
def isolated(monkeypatch, tmp_path):
    """Storage in the test's own temporary folder, settings read afresh and
    no panel left in memory by another test.

    The recipe has no storage fallback: without TFA_LOCAL_GCS_ROOT a bucket
    is a real Cloud Storage bucket. A test that needs it unset removes it.
    """
    from app import nodes, settings

    monkeypatch.setenv("TFA_LOCAL_GCS_ROOT", str(tmp_path))
    settings.reset()
    nodes._PANEL_CACHE.clear()
    yield
    settings.reset()
    nodes._PANEL_CACHE.clear()
