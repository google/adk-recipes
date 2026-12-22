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

"""Exports the AQuA dashboard FastAPI OpenAPI schema to deterministic JSON.

Usage:
    python tools/export_ui_openapi.py
    python tools/export_ui_openapi.py --check
"""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
from typing import Any

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
DEFAULT_OUTPUT = REPO_ROOT / "ui" / "openapi.json"


def _add_import_paths() -> None:
    """Prepends `src/` and `ui/` to `sys.path` for direct script execution."""
    for directory in (REPO_ROOT / "src", REPO_ROOT / "ui"):
        resolved = str(directory)
        if resolved not in sys.path:
            sys.path.insert(0, resolved)


def _list_schema_refs(node: Any) -> list[str]:
    """Collects every `$ref` target string nested within an OpenAPI structure.

    Args:
        node: Arbitrary JSON-compatible OpenAPI node.

    Returns:
        List of `$ref` target strings discovered recursively.
    """
    refs: list[str] = []
    if isinstance(node, dict):
        ref = node.get("$ref")
        if isinstance(ref, str):
            refs.append(ref)
        for value in node.values():
            refs.extend(_list_schema_refs(value))
    elif isinstance(node, list):
        for item in node:
            refs.extend(_list_schema_refs(item))
    return refs


def validate_openapi_refs(spec: dict[str, Any]) -> None:
    """Verifies that every local component schema `$ref` resolves cleanly.

    Args:
        spec: Generated OpenAPI specification dictionary.

    Raises:
        ValueError: If any `#/components/schemas/...` reference is missing.
    """
    schemas = (spec.get("components") or {}).get("schemas") or {}
    prefix = "#/components/schemas/"
    missing = sorted(
        {
            ref[len(prefix) :]
            for ref in _list_schema_refs(spec)
            if ref.startswith(prefix) and ref[len(prefix) :] not in schemas
        }
    )
    if missing:
        raise ValueError(
            f"OpenAPI schema contains unresolved $ref targets: {', '.join(missing)}"
        )


def build_ui_openapi_json() -> str:
    """Imports `ui/app.py` and serializes its OpenAPI spec deterministically.

    Returns:
        Sorted, 2-space-indented OpenAPI JSON string with a trailing newline.
    """
    _add_import_paths()
    import app as ui_app

    spec = ui_app.app.openapi()
    validate_openapi_refs(spec)
    return json.dumps(spec, indent=2, sort_keys=True) + "\n"


def check_openapi_file(output_path: pathlib.Path, expected: str) -> bool:
    """Checks whether `output_path` matches the exported OpenAPI JSON.

    Args:
        output_path: Target OpenAPI JSON file path.
        expected: Freshly rendered OpenAPI JSON string.

    Returns:
        True if the file exists and matches `expected` exactly.
    """
    if not output_path.is_file():
        print(
            f"{output_path} is missing. Run `python tools/export_ui_openapi.py`.",
            file=sys.stderr,
        )
        return False
    actual = output_path.read_text(encoding="utf-8")
    if actual != expected:
        print(
            f"{output_path} is out of date. Run `python tools/export_ui_openapi.py`.",
            file=sys.stderr,
        )
        return False
    print(f"{output_path} is up to date.")
    return True


def write_openapi_file(output_path: pathlib.Path, content: str) -> None:
    """Writes the rendered OpenAPI JSON document to disk.

    Args:
        output_path: Destination file path.
        content: Deterministic OpenAPI JSON string.
    """
    output_path.parent.mkdir(parents=True, exist_ok=True)
    output_path.write_text(content, encoding="utf-8")
    print(f"Wrote {output_path}.")


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    """Parses command-line arguments for the OpenAPI exporter.

    Args:
        argv: Optional argument list; defaults to `sys.argv[1:]`.

    Returns:
        Parsed argument namespace with `output` and `check`.
    """
    parser = argparse.ArgumentParser(
        description="Export the AQuA dashboard OpenAPI specification."
    )
    parser.add_argument(
        "--output",
        type=pathlib.Path,
        default=DEFAULT_OUTPUT,
        help="Destination path for openapi.json (default: ui/openapi.json).",
    )
    parser.add_argument(
        "--check",
        action="store_true",
        help="Exit non-zero if the existing OpenAPI file is missing or stale.",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    """Runs the OpenAPI export or staleness check CLI.

    Args:
        argv: Optional command-line arguments.

    Returns:
        Exit status code (0 on success, 1 when `--check` detects drift).
    """
    args = parse_args(argv)
    rendered = build_ui_openapi_json()
    if args.check:
        return 0 if check_openapi_file(args.output, rendered) else 1
    write_openapi_file(args.output, rendered)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
