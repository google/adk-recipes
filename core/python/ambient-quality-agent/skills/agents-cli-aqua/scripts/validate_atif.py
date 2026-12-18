#!/usr/bin/env python3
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

"""Validate local ATIF trajectory JSON files with AQuA's `aqua_atif` package.

Run offline with `uv run --no-project --with pydantic`:

    uv run --no-project --with pydantic \
      skills/agents-cli-aqua/scripts/validate_atif.py run.atif.json

Checks document parsing, ATIF schema validation, error normalization, missing
markers, and disabled session-review checks. For GCS prefix access, glob
matching, and root-file checks in the window, run
`agents-cli aqua attach --dry-run`.
"""

from __future__ import annotations

import argparse
import importlib.util
import json
import sys
from collections.abc import Sequence
from pathlib import Path
from typing import Any


def resolve_aqua_atif_src(
    script_path: Path, cwd: Path | None = None
) -> Path | None:
    """Locate the directory containing `aqua_atif` if not already importable.

    Searches an AQuA checkout (`<repo>/src`) and any ancestor host project's
    vendored extension (`extensions/aqua/src`).

    Args:
        script_path: Path to this script.
        cwd: Current working directory; defaults to `Path.cwd()`.

    Returns:
        The directory to add to `sys.path`, or None if not found.
    """
    resolved_script = script_path.resolve()
    resolved_cwd = (cwd if cwd is not None else Path.cwd()).resolve()
    roots = [*resolved_script.parents, resolved_cwd, *resolved_cwd.parents]
    seen: set[Path] = set()
    for root in roots:
        if root in seen:
            continue
        seen.add(root)
        for rel in ("src", "extensions/aqua/src"):
            candidate = root / rel
            if (candidate / "aqua_atif" / "__init__.py").is_file():
                return candidate
    return None


def ensure_aqua_atif_importable(
    script_path: Path, cwd: Path | None = None
) -> bool:
    """Ensure `aqua_atif` can be imported, adding its source directory if found.

    Args:
        script_path: Path to this script.
        cwd: Current working directory; defaults to `Path.cwd()`.

    Returns:
        True when `aqua_atif` is importable, False otherwise.
    """
    if importlib.util.find_spec("aqua_atif") is not None:
        return True
    src_dir = resolve_aqua_atif_src(script_path, cwd=cwd)
    if src_dir is None:
        return False
    sys.path.insert(0, str(src_dir))
    return importlib.util.find_spec("aqua_atif") is not None


def validate_file(path: Path) -> dict[str, Any]:
    """Validate one ATIF file with `aqua_atif` and collect disabled checks.

    Args:
        path: Local path to an ATIF JSON file.

    Returns:
        Result dict with `path`, `status`, and either `reason` (on failure) or
        `schema_version` and `disabled_checks`.
    """
    from aqua_atif import (
        DocumentRejectedError,
        annotate_document,
        list_disabled_checks,
        parse_document,
        validate_document,
    )

    try:
        raw = path.read_bytes()
    except OSError as err:
        return {
            "path": str(path),
            "status": "error",
            "reason": f"could not read file: {err.strerror or err}",
        }
    try:
        parsed = parse_document(raw)
        validated = validate_document(parsed.value)
    except DocumentRejectedError as err:
        return {
            "path": str(path),
            "status": "not_ingested",
            "reason": err.reason,
        }
    status = annotate_document(
        parsed.value, markers=[*parsed.markers, *validated.markers]
    )
    disabled = list_disabled_checks(parsed.value)
    return {
        "path": str(path),
        "status": str(status),
        "schema_version": str(validated.schema_version),
        "disabled_checks": [
            {
                "check_id": use.check.check_id,
                "name": use.check.name,
                "summary": use.check.summary,
            }
            for use in disabled
        ],
    }


def render_report(results: Sequence[dict[str, Any]]) -> str:
    """Render validation results as concise human-readable text.

    Args:
        results: Per-file dicts returned by `validate_file`.

    Returns:
        Multi-line summary report.
    """
    lines: list[str] = []
    for item in results:
        status = item["status"]
        if status in ("not_ingested", "error"):
            lines.append(f"{item['path']}: {status} ({item['reason']})")
            continue
        lines.append(f"{item['path']}: {status} ({item['schema_version']})")
        for check in item["disabled_checks"]:
            lines.append(f"  not checked: {check['name']} ({check['summary']})")
    return "\n".join(lines)


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    """Parse CLI arguments for `validate_atif.py`.

    Args:
        argv: Optional argument list; defaults to `sys.argv[1:]`.

    Returns:
        Parsed namespace with `files` and `json`.
    """
    parser = argparse.ArgumentParser(
        description="Validate local ATIF trajectory files against AQuA."
    )
    parser.add_argument(
        "files",
        nargs="+",
        type=Path,
        help="One or more ATIF JSON files to validate.",
    )
    parser.add_argument(
        "--json",
        action="store_true",
        help="Print structured JSON output.",
    )
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    """Validate ATIF files from the CLI and return a status exit code.

    Args:
        argv: Optional argument list; defaults to `sys.argv[1:]`.

    Returns:
        0 if every file is `ingested` or `partial`, 1 if any is rejected or
        unreadable, and 2 if `aqua_atif` or `pydantic` cannot be imported.
    """
    args = parse_args(argv)
    if importlib.util.find_spec("pydantic") is None:
        print(
            "pydantic is required. Run with: "
            "uv run --no-project --with pydantic ...",
            file=sys.stderr,
        )
        return 2
    if not ensure_aqua_atif_importable(Path(__file__)):
        print(
            "Could not find aqua_atif. Run from an AQuA checkout or a project "
            "with extensions/aqua/, or set PYTHONPATH=<aqua>/src.",
            file=sys.stderr,
        )
        return 2
    results = [validate_file(path) for path in args.files]
    if args.json:
        print(json.dumps({"results": results}, indent=2))
    else:
        print(render_report(results))
    failed = any(
        item["status"] in ("not_ingested", "error") for item in results
    )
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
