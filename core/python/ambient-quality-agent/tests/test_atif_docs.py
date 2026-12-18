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

"""Tests for the ATIF reference doc examples and offline validator script."""

from __future__ import annotations

import copy
import importlib.util
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Any

from aqua_atif import (
    IngestStatus,
    annotate_document,
    list_disabled_checks,
    parse_document,
    validate_document,
)

REPO_ROOT = Path(__file__).resolve().parent.parent
SKILL_DIR = REPO_ROOT / "skills" / "agents-cli-aqua"
SKILL_MD = SKILL_DIR / "SKILL.md"
ATIF_DOC = SKILL_DIR / "references" / "atif.md"
VALIDATOR_SCRIPT = SKILL_DIR / "scripts" / "validate_atif.py"

_JSON_BLOCK_RE = re.compile(r"```json\n(.*?)\n```", re.DOTALL)


def _load_validator_module() -> Any:
    """Load `skills/agents-cli-aqua/scripts/validate_atif.py` as a Python module.

    Returns:
        The loaded module object.
    """
    spec = importlib.util.spec_from_file_location(
        "validate_atif", VALIDATOR_SCRIPT
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _extract_json_blocks(markdown: str) -> list[str]:
    """Extract fenced `json` code blocks from a markdown document.

    Args:
        markdown: Raw markdown content.

    Returns:
        List of JSON block bodies in document order.
    """
    return _JSON_BLOCK_RE.findall(markdown)


def test_atif_reference_doc_stays_under_100_lines_and_is_linked():
    text = ATIF_DOC.read_text(encoding="utf-8")
    assert not text.startswith("---"), (
        "references/atif.md is a reference doc, not a standalone SKILL.md"
    )
    assert len(text.splitlines()) < 100
    assert "references/atif.md" in SKILL_MD.read_text(encoding="utf-8")


def test_atif_reference_doc_json_examples_ingest_cleanly():
    blocks = _extract_json_blocks(ATIF_DOC.read_text(encoding="utf-8"))
    assert blocks, "expected at least one ```json example in references/atif.md"
    for raw in blocks:
        parsed = parse_document(raw)
        validated = validate_document(parsed.value)
        status = annotate_document(
            parsed.value, markers=[*parsed.markers, *validated.markers]
        )
        assert status == IngestStatus.INGESTED
        assert list_disabled_checks(parsed.value) == []


def test_documented_file_part_and_error_patterns_ingest_cleanly():
    blocks = _extract_json_blocks(ATIF_DOC.read_text(encoding="utf-8"))
    base = json.loads(blocks[0])

    # FilePart bridge documented for unsupported media types (PDF, video, ...).
    with_pdf = copy.deepcopy(base)
    with_pdf["steps"][1]["message"] = ""
    with_pdf["steps"][1]["extra"] = {
        "aqua": {
            "message": [
                {"type": "text", "text": "See my invoice."},
                {
                    "type": "file",
                    "source": {
                        "media_type": "application/pdf",
                        "path": "docs/invoice.pdf",
                    },
                },
            ]
        }
    }
    parsed_pdf = parse_document(json.dumps(with_pdf))
    validated_pdf = validate_document(parsed_pdf.value)
    assert (
        annotate_document(
            parsed_pdf.value,
            markers=[*parsed_pdf.markers, *validated_pdf.markers],
        )
        == IngestStatus.INGESTED
    )
    assert list_disabled_checks(parsed_pdf.value) == []

    # Failure-only extra.error + root records_tool_errors on a clean 0-error run.
    with_root_flag = copy.deepcopy(base)
    with_root_flag["extra"] = {"aqua": {"records_tool_errors": True}}
    del with_root_flag["steps"][2]["observation"]["results"][0]["extra"]
    parsed_flag = parse_document(json.dumps(with_root_flag))
    validated_flag = validate_document(parsed_flag.value)
    assert (
        annotate_document(
            parsed_flag.value,
            markers=[*parsed_flag.markers, *validated_flag.markers],
        )
        == IngestStatus.INGESTED
    )
    assert list_disabled_checks(parsed_flag.value) == []

    # Empty agent.version (required field) + extra.finish_reason under strict v1.8.
    with_empty_version = copy.deepcopy(base)
    with_empty_version["agent"]["version"] = ""
    with_empty_version["steps"][2]["extra"] = {"finish_reason": "MAX_TOKENS"}
    parsed_ver = parse_document(json.dumps(with_empty_version))
    validated_ver = validate_document(parsed_ver.value)
    assert (
        annotate_document(
            parsed_ver.value,
            markers=[*parsed_ver.markers, *validated_ver.markers],
        )
        == IngestStatus.INGESTED
    )
    assert {
        c.check.check_id for c in list_disabled_checks(parsed_ver.value)
    } == {"agent_revision"}


def test_validate_atif_script_reports_ingested_partial_and_rejected(
    tmp_path, capsys
):
    validator = _load_validator_module()
    blocks = _extract_json_blocks(ATIF_DOC.read_text(encoding="utf-8"))

    clean_file = tmp_path / "clean.atif.json"
    clean_file.write_text(blocks[0], encoding="utf-8")

    # Omitting optional fields ingests cleanly and lists disabled checks.
    minimal = {
        "schema_version": "ATIF-v1.8",
        "agent": {"name": "a", "version": "1"},
        "steps": [{"step_id": 1, "source": "user", "message": "hi"}],
    }
    minimal_file = tmp_path / "minimal.atif.json"
    minimal_file.write_text(json.dumps(minimal), encoding="utf-8")

    # A lone surrogate is replaced with U+FFFD and yields partial.
    surrogate_file = tmp_path / "partial.atif.json"
    surrogate_file.write_text(
        '{"schema_version": "ATIF-v1.8", "agent": {"name": "a", "version": "1"}, '
        '"steps": [{"step_id": 1, "source": "user", "message": "bad\\ud83d"}]}',
        encoding="utf-8",
    )

    assert validator.main(["--json", str(clean_file), str(minimal_file)]) == 0
    payload = json.loads(capsys.readouterr().out)["results"]
    assert payload[0]["status"] == "ingested"
    assert payload[0]["disabled_checks"] == []
    assert payload[1]["status"] == "ingested"
    disabled_ids = {c["check_id"] for c in payload[1]["disabled_checks"]}
    assert {"unlisted_tool", "instructions", "totals"} <= disabled_ids

    assert validator.main([str(surrogate_file)]) == 0
    assert "partial (ATIF-v1.8)" in capsys.readouterr().out

    # Rejected documents exit 1 with the reason.
    v2_file = tmp_path / "v2.atif.json"
    v2_file.write_text(
        json.dumps(
            {
                "schema_version": "ATIF-v2.0",
                "agent": {"name": "a", "version": "1"},
                "steps": [{"step_id": 1, "source": "user", "message": "hi"}],
            }
        ),
        encoding="utf-8",
    )
    bad_aqua_file = tmp_path / "bad_aqua.atif.json"
    bad_aqua_file.write_text(
        json.dumps(
            {
                "schema_version": "ATIF-v1.8",
                "agent": {
                    "name": "a",
                    "version": "1",
                    "extra": {"aqua": {"x": 1}},
                },
                "steps": [{"step_id": 1, "source": "user", "message": "hi"}],
            }
        ),
        encoding="utf-8",
    )

    assert validator.main([str(v2_file), str(bad_aqua_file)]) == 1
    out = capsys.readouterr().out
    assert "not_ingested" in out
    assert "upgrade AQuA" in out
    assert "only AQuA writes extra.aqua" in out

    # Missing file exits 1 with an error status.
    assert validator.main([str(tmp_path / "missing.atif.json")]) == 1
    assert "error" in capsys.readouterr().out


def test_validate_atif_resolves_vendored_host_layout(tmp_path):
    validator = _load_validator_module()
    host = tmp_path / "host_project"
    vendored_pkg = host / "extensions" / "aqua" / "src" / "aqua_atif"
    vendored_pkg.mkdir(parents=True)
    (vendored_pkg / "__init__.py").write_text("", encoding="utf-8")
    copied_script = (
        host
        / ".agents"
        / "skills"
        / "agents-cli-aqua"
        / "scripts"
        / "validate_atif.py"
    )
    copied_script.parent.mkdir(parents=True)
    copied_script.write_text("", encoding="utf-8")

    found = validator.resolve_aqua_atif_src(copied_script, cwd=host)
    assert found == host / "extensions" / "aqua" / "src"


def test_validate_atif_resolves_cwd_before_cwd_parents(tmp_path):
    validator = _load_validator_module()
    parent_pkg = tmp_path / "parent" / "src" / "aqua_atif"
    parent_pkg.mkdir(parents=True)
    (parent_pkg / "__init__.py").write_text("", encoding="utf-8")

    child = tmp_path / "parent" / "project"
    child_pkg = child / "src" / "aqua_atif"
    child_pkg.mkdir(parents=True)
    (child_pkg / "__init__.py").write_text("", encoding="utf-8")

    external_script = tmp_path / "external" / "validate_atif.py"
    external_script.parent.mkdir(parents=True)
    external_script.write_text("", encoding="utf-8")

    found = validator.resolve_aqua_atif_src(external_script, cwd=child)
    assert found == child / "src"


def test_validate_atif_resolves_repo_src_without_preloaded_package(tmp_path):
    validator = _load_validator_module()
    assert (
        validator.resolve_aqua_atif_src(VALIDATOR_SCRIPT, cwd=tmp_path)
        == REPO_ROOT / "src"
    )

    blocks = _extract_json_blocks(ATIF_DOC.read_text(encoding="utf-8"))
    sample = tmp_path / "run.atif.json"
    sample.write_text(blocks[0], encoding="utf-8")

    # Strip the editable repo src entry before running the script as __main__
    # so `ensure_aqua_atif_importable` must discover `aqua_atif` itself.
    bootstrap = (
        "import importlib.util, pathlib, runpy, sys\n"
        f"repo_src = pathlib.Path({str(REPO_ROOT / 'src')!r}).resolve()\n"
        "sys.path[:] = [\n"
        "    p for p in sys.path\n"
        "    if not p or pathlib.Path(p).resolve() != repo_src\n"
        "]\n"
        "assert importlib.util.find_spec('aqua_atif') is None, "
        "'aqua_atif must not be pre-importable'\n"
        f"sys.argv = [{str(VALIDATOR_SCRIPT)!r}, {str(sample)!r}]\n"
        f"runpy.run_path({str(VALIDATOR_SCRIPT)!r}, run_name='__main__')\n"
    )
    env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
    res = subprocess.run(
        [sys.executable, "-c", bootstrap],
        cwd=tmp_path,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    assert res.returncode == 0, res.stderr
    assert "ingested (ATIF-v1.8)" in res.stdout
