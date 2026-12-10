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

"""Unit tests for .github/scripts/check_model_freshness.py."""

from __future__ import annotations

import sys
from pathlib import Path

import pytest

SCRIPTS_DIR = Path(__file__).resolve().parents[1]
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import check_model_freshness as cmf  # noqa: E402


@pytest.mark.parametrize(
    ("model_id", "expected"),
    [
        ("gemini-3.8-flash", (3, 8)),
        ("gemini-3.8-flash-lite", (3, 8)),
        ("gemini-4-flash", (4, 0)),
        ("gemini-4.1-flash-lite", (4, 1)),
        ("gemini-3.1-pro-preview", None),
        ("gemini-3.1-flash-image", None),
        ("hydrogen-l-tf", None),
    ],
)
def test_parse_gemini_version(model_id: str, expected: tuple[int, int] | None):
    assert cmf.parse_gemini_version(model_id) == expected


def test_select_latest_models_picks_newest_stable_flash_and_lite():
    models = [
        "publishers/google/models/gemini-3.5-flash",
        "publishers/google/models/gemini-3.8-flash",
        "publishers/google/models/gemini-4.0-flash",
        "publishers/google/models/gemini-3.5-flash-lite",
        "publishers/google/models/gemini-3.9-flash-lite",
        "publishers/google/models/gemini-4.5-flash-image",
        "publishers/google/models/gemini-4.5-flash-tts",
        "publishers/google/models/gemini-4.5-flash-preview",
    ]
    latest = cmf.select_latest_models(
        models,
        exclude_suffixes=("-image", "-tts", "-live", "-transcribe"),
    )
    assert latest == {
        "flash": "gemini-4.0-flash",
        "lite": "gemini-3.9-flash-lite",
    }


def test_is_newer_model():
    assert cmf.is_newer_model("gemini-4.0-flash", "gemini-3.8-flash") is True
    assert cmf.is_newer_model("gemini-3.8-flash", "gemini-3.8-flash") is False
    assert cmf.is_newer_model("gemini-3.7-flash", "gemini-3.8-flash") is False
    assert cmf.is_newer_model("hydrogen-l-tf", "gemini-3.8-flash") is False


def test_update_recipes_updates_env_example_and_preserves_specialized(
    tmp_path: Path,
):
    recipe = tmp_path / "contrib" / "python" / "demo-agent"
    recipe.mkdir(parents=True)
    env_file = recipe / ".env.example"
    env_file.write_text(
        "MODEL_NAME=gemini-3.7-flash\nIMAGE_MODEL=gemini-3.1-flash-image\n",
        encoding="utf-8",
    )

    changed = cmf.update_recipes(
        repo_root=tmp_path,
        scan_roots=("core", "contrib"),
        target_model="gemini-4.0-flash",
        fallback_model="gemini-3.8-flash",
        dry_run=False,
    )
    assert changed == ["contrib/python/demo-agent/.env.example"]
    content = env_file.read_text(encoding="utf-8")
    assert (
        "MODEL_NAME=gemini-4.0-flash  # fallback: gemini-3.8-flash" in content
    )
    assert "IMAGE_MODEL=gemini-3.1-flash-image" in content


def test_update_recipes_dry_run_does_not_modify_files(tmp_path: Path):
    recipe = tmp_path / "core" / "python" / "demo-agent"
    recipe.mkdir(parents=True)
    env_file = recipe / ".env.example"
    original = "MODEL_NAME=gemini-3.7-flash\n"
    env_file.write_text(original, encoding="utf-8")

    changed = cmf.update_recipes(
        repo_root=tmp_path,
        scan_roots=("core", "contrib"),
        target_model="gemini-4.0-flash",
        fallback_model="gemini-3.8-flash",
        dry_run=True,
    )
    assert changed == ["core/python/demo-agent/.env.example"]
    assert env_file.read_text(encoding="utf-8") == original


def test_load_policy_from_repo():
    policy = cmf.load_policy()
    assert policy.primary_model == "hydrogen-l-tf"
    assert policy.fallback_model == "gemini-3.8-flash"
    assert "flash" in policy.tracked_families
    assert "lite" in policy.tracked_families
