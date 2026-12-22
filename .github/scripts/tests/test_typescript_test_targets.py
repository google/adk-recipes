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
"""Unit tests for typescript_test_targets.py."""

from __future__ import annotations

import json
from pathlib import Path

import typescript_test_targets as t

REPO_ROOT = Path(__file__).resolve().parents[3]


def _write_manifest(recipe_dir: Path, language: str) -> None:
    recipe_dir.mkdir(parents=True, exist_ok=True)
    (recipe_dir / "manifest.yaml").write_text(
        f'language: "{language}"\n', encoding="utf-8"
    )


def _write_package_json(pkg_dir: Path, scripts: dict[str, str]) -> None:
    pkg_dir.mkdir(parents=True, exist_ok=True)
    (pkg_dir / "package.json").write_text(
        json.dumps({"name": pkg_dir.name, "scripts": scripts}),
        encoding="utf-8",
    )


def test_python_recipe_with_web_test_unit_is_detected(tmp_path):
    recipe = tmp_path / "core" / "python" / "long-horizon-harness"
    _write_manifest(recipe, "python")
    _write_package_json(
        recipe / "web",
        {"test:unit": "vitest run", "test:e2e": "playwright test"},
    )

    targets, skips = t.targets_for_changed_files(
        [
            "core/python/long-horizon-harness/web/lib/ime.ts",
            "core/python/long-horizon-harness/web/lib/__tests__/ime.test.ts",
        ],
        tmp_path,
    )
    assert targets == ["core/python/long-horizon-harness/web"]
    assert skips == []
    assert t.select_test_script(recipe / "web") == "test:unit"


def test_python_recipe_with_nested_ui_web_test_unit_is_detected(tmp_path):
    recipe = tmp_path / "core" / "python" / "ambient-quality-agent"
    _write_manifest(recipe, "python")
    _write_package_json(recipe / "ui" / "web", {"test:unit": "vitest run"})

    targets, skips = t.targets_for_changed_files(
        [
            "core/python/ambient-quality-agent/ui/web/components/chat/find-bar.tsx"
        ],
        tmp_path,
    )
    assert targets == ["core/python/ambient-quality-agent/ui/web"]
    assert skips == []


def test_python_recipe_with_frontend_test_script_is_detected(tmp_path):
    recipe = tmp_path / "core" / "python" / "genmedia-for-commerce"
    _write_manifest(recipe, "python")
    _write_package_json(recipe / "frontend", {"test": "vitest run"})

    targets, skips = t.targets_for_changed_files(
        ["core/python/genmedia-for-commerce/frontend/src/App.tsx"],
        tmp_path,
    )
    assert targets == ["core/python/genmedia-for-commerce/frontend"]
    assert skips == []
    assert t.select_test_script(recipe / "frontend") == "test"


def test_python_recipe_frontend_without_test_script_is_skipped(tmp_path):
    recipe = tmp_path / "core" / "python" / "deep-search"
    _write_manifest(recipe, "python")
    _write_package_json(
        recipe / "frontend", {"dev": "vite", "build": "vite build"}
    )

    targets, skips = t.targets_for_changed_files(
        ["core/python/deep-search/frontend/src/App.tsx"],
        tmp_path,
    )
    assert targets == []
    assert len(skips) == 1
    assert "deep-search/frontend" in skips[0]


def test_nested_server_subpackage_without_tests_does_not_trigger_parent_web(
    tmp_path,
):
    recipe = tmp_path / "core" / "python" / "long-horizon-harness"
    _write_manifest(recipe, "python")
    _write_package_json(recipe / "web", {"test:unit": "vitest run"})
    _write_package_json(recipe / "web" / "server", {"start": "node server.js"})

    targets, skips = t.targets_for_changed_files(
        ["core/python/long-horizon-harness/web/server/server.js"],
        tmp_path,
    )
    assert targets == []
    assert any("web/server" in s for s in skips)


def test_python_manifest_edit_does_not_trigger_untouched_web_suite(tmp_path):
    recipe = tmp_path / "core" / "python" / "long-horizon-harness"
    _write_manifest(recipe, "python")
    _write_package_json(recipe / "web", {"test:unit": "vitest run"})

    targets, _ = t.targets_for_changed_files(
        ["core/python/long-horizon-harness/manifest.yaml"],
        tmp_path,
    )
    assert targets == []


def test_typescript_recipe_is_always_included_even_without_test_script(
    tmp_path,
):
    recipe = tmp_path / "contrib" / "typescript" / "broken-ts"
    _write_manifest(recipe, "typescript")
    _write_package_json(recipe, {"build": "tsc"})

    targets, skips = t.targets_for_changed_files(
        ["contrib/typescript/broken-ts/app/agent.ts"],
        tmp_path,
    )
    assert targets == ["contrib/typescript/broken-ts"]
    assert skips == []


def test_typescript_recipe_without_package_json_is_still_included(tmp_path):
    recipe = tmp_path / "contrib" / "typescript" / "missing-pkg"
    _write_manifest(recipe, "typescript")

    targets, _ = t.targets_for_changed_files(
        ["contrib/typescript/missing-pkg/app/agent.ts"],
        tmp_path,
    )
    assert targets == ["contrib/typescript/missing-pkg"]


def test_invalid_package_json_is_included_so_ci_fails_loudly(tmp_path, capsys):
    recipe = tmp_path / "core" / "python" / "broken-web"
    _write_manifest(recipe, "python")
    (recipe / "web").mkdir(parents=True)
    (recipe / "web" / "package.json").write_text(
        "{not valid json", encoding="utf-8"
    )

    targets, _ = t.targets_for_changed_files(
        ["core/python/broken-web/web/package.json"],
        tmp_path,
    )
    assert targets == ["core/python/broken-web/web"]
    assert "could not be parsed" in capsys.readouterr().err


def test_all_targets_discovers_ts_recipes_and_nested_python_web_suites(
    tmp_path,
):
    _write_manifest(
        tmp_path / "contrib" / "typescript" / "ts-app", "typescript"
    )
    _write_package_json(
        tmp_path / "contrib" / "typescript" / "ts-app", {"test": "vitest run"}
    )
    _write_manifest(tmp_path / "core" / "python" / "py-with-web", "python")
    _write_package_json(
        tmp_path / "core" / "python" / "py-with-web" / "web",
        {"test:unit": "vitest run"},
    )
    _write_manifest(tmp_path / "core" / "python" / "py-no-tests", "python")
    _write_package_json(
        tmp_path / "core" / "python" / "py-no-tests" / "frontend",
        {"build": "vite build"},
    )
    # Vendored node_modules must never be scanned.
    _write_package_json(
        tmp_path
        / "core"
        / "python"
        / "py-with-web"
        / "web"
        / "node_modules"
        / "dep",
        {"test": "vitest run"},
    )

    assert t.all_targets(tmp_path) == [
        "contrib/typescript/ts-app",
        "core/python/py-with-web/web",
    ]


def test_real_repo_discovery_includes_known_web_suites():
    discovered = set(t.all_targets(REPO_ROOT))
    assert "contrib/typescript/financial-advisor" in discovered
    assert "core/python/long-horizon-harness/web" in discovered
    assert "core/python/ambient-quality-agent/ui/web" in discovered
    assert "core/python/adk-voice-agent/web" in discovered
    assert "core/python/genmedia-for-commerce/frontend" in discovered
    assert "core/python/deep-search/frontend" not in discovered
    assert "core/python/long-horizon-harness/web/server" not in discovered


def test_cli_github_output_and_script_for(tmp_path, capsys):
    recipe = tmp_path / "core" / "python" / "demo"
    _write_manifest(recipe, "python")
    _write_package_json(recipe / "web", {"test:unit": "vitest run"})

    gh_out = tmp_path / "github_output"
    rc = t.main(
        [
            "--all",
            "--repo-root",
            str(tmp_path),
            "--github-output",
            str(gh_out),
        ]
    )
    assert rc == 0
    assert json.loads(capsys.readouterr().out) == ["core/python/demo/web"]
    output_lines = gh_out.read_text(encoding="utf-8").splitlines()
    assert output_lines == [
        'recipes=["core/python/demo/web"]',
        "count=1",
    ]

    rc = t.main(
        [
            "--script-for",
            "core/python/demo/web",
            "--repo-root",
            str(tmp_path),
        ]
    )
    assert rc == 0
    assert capsys.readouterr().out.strip() == "test:unit"
