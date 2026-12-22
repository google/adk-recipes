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

"""Checks that the package does not import AQuA code.

The package must not depend on the code base it is developed in, so that it
can be released on its own.
"""

from __future__ import annotations

import ast
from pathlib import Path

import pytest

_PLUGIN_DIR = Path(__file__).resolve().parent.parent
_SOURCE_DIR = _PLUGIN_DIR / "src" / "adk_otel_aqua"
_TESTS_DIR = _PLUGIN_DIR / "tests"
_RECORDER_DIR = _PLUGIN_DIR / "recorder"
_SCENARIOS_DIR = _PLUGIN_DIR / "scenarios"

_AQUA_MODULE_PREFIX = "ambient_quality"


def _list_aqua_imports(directory: Path) -> list[str]:
    """Lists absolute imports of AQuA modules.

    Args:
        directory: The directory whose `.py` files are checked, recursively.

    Returns:
        One `file:line module` entry per import of a top-level module whose
        name starts with `ambient_quality`.
    """
    offenders: list[str] = []
    for path in sorted(directory.rglob("*.py")):
        tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                modules = [alias.name for alias in node.names]
            elif isinstance(node, ast.ImportFrom) and node.level == 0:
                modules = [node.module or ""]
            else:
                continue
            offenders.extend(
                f"{path.relative_to(_PLUGIN_DIR)}:{node.lineno} {module}"
                for module in modules
                if module.split(".")[0].startswith(_AQUA_MODULE_PREFIX)
            )
    return offenders


@pytest.mark.parametrize(
    "directory", [_SOURCE_DIR, _RECORDER_DIR, _SCENARIOS_DIR], ids=str
)
def test_the_checked_directory_holds_python_files(directory: Path) -> None:
    """Guards the import checks against passing on an empty directory."""
    assert list(directory.rglob("*.py"))


def test_the_source_does_not_import_aqua() -> None:
    assert _list_aqua_imports(_SOURCE_DIR) == []


def test_the_tests_do_not_import_aqua() -> None:
    assert _list_aqua_imports(_TESTS_DIR) == []


def test_the_recorder_does_not_import_aqua() -> None:
    assert _list_aqua_imports(_RECORDER_DIR) == []


def test_the_scenarios_do_not_import_aqua() -> None:
    assert _list_aqua_imports(_SCENARIOS_DIR) == []
