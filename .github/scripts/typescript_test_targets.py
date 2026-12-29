#!/usr/bin/env python3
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
"""Discover TypeScript/JavaScript test targets for typescript-tests.yml.

Covers both standalone TypeScript recipes (`manifest.yaml` with
`language: typescript`) and nested JS/TS sub-packages (such as `web/`,
`ui/web/`, or `frontend/`) inside non-TypeScript recipes that define a unit
test script (`test` or `test:unit`) in `package.json`.

Zero third-party dependencies so the detect step can run with stdlib Python
directly on ubuntu-latest.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from collections.abc import Iterable
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent.parent

SCAN_ROOTS = ("core", "contrib", "plugins")

SKIP_DIRS = {
    ".venv",
    "node_modules",
    ".git",
    "__pycache__",
    ".tox",
    ".mypy_cache",
    "dist",
    "build",
    ".next",
    "out",
}

MANIFEST_FILENAME = "manifest.yaml"
PACKAGE_JSON_FILENAME = "package.json"
PREFERRED_TEST_SCRIPTS = ("test", "test:unit")

_TS_LANGUAGE_RE = re.compile(
    r"""^[ \t]*language:[ \t]*["']?typescript["']?[ \t]*(?:\#.*)?$""",
    re.IGNORECASE | re.MULTILINE,
)


def is_typescript_recipe(manifest_path: Path) -> bool:
    """Return True if `manifest_path` declares `language: typescript`."""
    try:
        text = manifest_path.read_text(encoding="utf-8")
    except OSError:
        return False
    return bool(_TS_LANGUAGE_RE.search(text))


def select_test_script(pkg_dir: Path) -> str | None:
    """Return the package.json unit test script to run (`test` or `test:unit`).

    Returns `None` if `package.json` does not exist or defines neither script.
    If `package.json` exists but cannot be parsed as JSON, warns on stderr and
    returns `"test"` so CI fails loudly instead of silently skipping a broken
    manifest.
    """
    pkg_json = pkg_dir / PACKAGE_JSON_FILENAME
    if not pkg_json.is_file():
        return None
    try:
        data = json.loads(pkg_json.read_text(encoding="utf-8"))
    except (json.JSONDecodeError, OSError) as exc:
        print(
            f"WARNING: {pkg_json} could not be parsed ({exc}); "
            "including directory so CI reports the error.",
            file=sys.stderr,
        )
        return "test"
    if not isinstance(data, dict):
        return None
    scripts = data.get("scripts")
    if not isinstance(scripts, dict):
        return None
    for name in PREFERRED_TEST_SCRIPTS:
        cmd = scripts.get(name)
        if isinstance(cmd, str) and cmd.strip():
            return name
    return None


def all_targets(repo_root: Path | None = None) -> list[str]:
    """Return all repo-relative directories that should run TS/JS tests."""
    root = REPO_ROOT if repo_root is None else repo_root
    targets: set[str] = set()

    for root_name in SCAN_ROOTS:
        root_path = root / root_name
        if not root_path.is_dir():
            continue
        for dirpath, dirnames, filenames in os.walk(root_path):
            dirnames[:] = sorted(d for d in dirnames if d not in SKIP_DIRS)
            directory = Path(dirpath)
            rel = directory.relative_to(root).as_posix()
            if MANIFEST_FILENAME in filenames and is_typescript_recipe(
                directory / MANIFEST_FILENAME
            ):
                targets.add(rel)
            if (
                PACKAGE_JSON_FILENAME in filenames
                and select_test_script(directory) is not None
            ):
                targets.add(rel)

    return sorted(targets)


def _nearest_markers(
    rel_file: Path, repo_root: Path
) -> tuple[Path | None, Path | None]:
    """Walk up from `rel_file` to find the nearest package.json and manifest.

    Stops at the nearest `manifest.yaml` (the owning recipe root) or before
    leaving the top-level scan root (`core/`, `contrib/`, `plugins/`).
    """
    pkg_dir: Path | None = None
    recipe_dir: Path | None = None
    current = rel_file.parent

    while len(current.parts) >= 2:
        full_dir = repo_root / current
        if pkg_dir is None and (full_dir / PACKAGE_JSON_FILENAME).is_file():
            pkg_dir = current
        if (full_dir / MANIFEST_FILENAME).is_file():
            recipe_dir = current
            break
        current = current.parent

    return pkg_dir, recipe_dir


def targets_for_changed_files(
    changed_files: Iterable[str], repo_root: Path | None = None
) -> tuple[list[str], list[str]]:
    """Map changed repo-relative file paths to TS/JS test target directories.

    Returns `(sorted_targets, skip_messages)`.
    """
    root = REPO_ROOT if repo_root is None else repo_root
    targets: set[str] = set()
    skips: list[str] = []
    seen_skips: set[str] = set()

    def note_skip(message: str) -> None:
        if message not in seen_skips:
            seen_skips.add(message)
            skips.append(message)

    for raw in changed_files:
        cleaned = raw.strip()
        if not cleaned:
            continue
        rel_path = Path(cleaned)
        if not rel_path.parts or rel_path.parts[0] not in SCAN_ROOTS:
            continue
        if any(part in SKIP_DIRS for part in rel_path.parts):
            continue

        pkg_dir, recipe_dir = _nearest_markers(rel_path, root)
        if pkg_dir is not None:
            pkg_rel = pkg_dir.as_posix()
            if select_test_script(root / pkg_dir) is not None:
                targets.add(pkg_rel)
            elif recipe_dir == pkg_dir and is_typescript_recipe(
                root / recipe_dir / MANIFEST_FILENAME
            ):
                # Preserve strict failure when a TypeScript recipe omits a test
                # script in package.json.
                targets.add(pkg_rel)
            else:
                note_skip(
                    f"[SKIP] {pkg_rel} - package.json has no test or "
                    "test:unit script."
                )
        elif recipe_dir is not None:
            recipe_rel = recipe_dir.as_posix()
            if is_typescript_recipe(root / recipe_dir / MANIFEST_FILENAME):
                # Preserve strict failure when a TypeScript recipe is missing
                # package.json altogether.
                targets.add(recipe_rel)
            else:
                note_skip(
                    f"[SKIP] {recipe_rel} - not a TypeScript recipe and no "
                    "package.json in changed path."
                )

    return sorted(targets), skips


def _write_github_output(output_path: Path, targets: list[str]) -> None:
    payload = json.dumps(targets)
    with output_path.open("a", encoding="utf-8") as handle:
        handle.write(f"recipes={payload}\n")
        handle.write(f"count={len(targets)}\n")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Detect TypeScript/JavaScript test targets."
    )
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument(
        "--all",
        action="store_true",
        help="Return all TypeScript recipes and nested JS/TS test packages.",
    )
    mode.add_argument(
        "--changed-files-stdin",
        action="store_true",
        help="Read newline-separated changed paths from stdin.",
    )
    mode.add_argument(
        "--script-for",
        help="Print the npm script (`test` or `test:unit`) for a target dir.",
    )
    parser.add_argument(
        "--repo-root",
        type=Path,
        default=REPO_ROOT,
        help="Repository root directory (defaults to checkout root).",
    )
    parser.add_argument(
        "--github-output",
        type=Path,
        help="Append `recipes` and `count` outputs to this GITHUB_OUTPUT file.",
    )
    args = parser.parse_args(argv)

    if args.script_for is not None:
        target_dir = Path(args.script_for)
        if not target_dir.is_absolute():
            target_dir = args.repo_root / target_dir
        script = select_test_script(target_dir) or "test"
        print(script)
        return 0

    if args.all:
        targets = all_targets(args.repo_root)
    else:
        changed = sys.stdin.read().splitlines()
        targets, skips = targets_for_changed_files(changed, args.repo_root)
        for msg in skips:
            print(msg, file=sys.stderr)

    if targets:
        print("TypeScript test targets:", file=sys.stderr)
        for target in targets:
            print(f"  - {target}", file=sys.stderr)
    else:
        print("No TypeScript targets to test.", file=sys.stderr)

    if args.github_output is not None:
        _write_github_output(args.github_output, targets)

    print(json.dumps(targets))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
