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
"""Unit tests for tools/check_github_dir_changes.py."""

from __future__ import annotations

import io
import json
import urllib.error
from pathlib import Path
from unittest.mock import MagicMock, patch

import check_github_dir_changes as m
import pytest
import yaml

TEST_REPO = "google/adk-recipes"
REPO_ROOT = Path(__file__).resolve().parents[2]

# ---------------------------------------------------------------------------
# find_github_files
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("changed", "expected"),
    [
        (
            [
                ".github/workflows/foo.yml",
                ".github/policy.yml",
                "core/python/rag/agent.py",
                "README.md",
            ],
            [".github/workflows/foo.yml", ".github/policy.yml"],
        ),
        (
            [
                "./.github/workflows/bar.yml",
                "/.github/scripts/test.py",
            ],
            [".github/workflows/bar.yml", ".github/scripts/test.py"],
        ),
        (
            [
                ".github-extra/file.txt",
                "github/workflow.yml",
                "core/python/app.py",
            ],
            [],
        ),
        (
            [
                "",
                "   ",
                ".github/workflows/a.yml",
                ".github/workflows/a.yml",
            ],
            [".github/workflows/a.yml"],
        ),
        # git C-quotes any path containing non-ASCII bytes. Left quoted, the
        # leading '"' becomes part of the first path component and the file
        # walks straight past the .github/ prefix match.
        (
            [r'".github/workflows/w\303\266rk.yml"'],
            [".github/workflows/wörk.yml"],
        ),
        (
            [r'"docs/w\303\266rk.md"'],
            [],
        ),
    ],
)
def test_find_github_files(changed, expected):
    assert m.find_github_files(changed) == expected


@pytest.mark.parametrize(
    ("changed", "expected"),
    [
        (
            [
                ".github/policy.yml",
                "tools/check_github_dir_changes.py",
                ".agents/skills/github-pr-review/scripts/check_house_rules.py",
                "pyproject.toml",
                "uv.lock",
                "biome.json",
                ".golangci.yml",
                "AGENTS.md",
            ],
            [
                ".github/policy.yml",
                "tools/check_github_dir_changes.py",
                ".agents/skills/github-pr-review/scripts/check_house_rules.py",
                "pyproject.toml",
                "uv.lock",
                "biome.json",
                ".golangci.yml",
                "AGENTS.md",
            ],
        ),
        # Recipe-level pyproject.toml, uv.lock, biome.json, AGENTS.md, and
        # nested tools/ directories must remain editable by recipe contributors.
        (
            [
                "core/python/rag-agent-search/pyproject.toml",
                "core/python/rag-agent-search/uv.lock",
                "core/python/rag-agent-search/AGENTS.md",
                "core/python/rag-agent-search/tools/helper.py",
                "contrib/typescript/financial-advisor/biome.json",
                "plugins/retail/skills/search/SKILL.md",
                "docs/README.md",
            ],
            [],
        ),
        (
            [
                "./tools/validate_structure.py",
                "/pyproject.toml",
                ".agents-other/file.md",
                "tools-extra/file.py",
            ],
            ["tools/validate_structure.py", "pyproject.toml"],
        ),
    ],
)
def test_find_protected_files(changed, expected):
    assert m.find_protected_files(changed) == expected


# ---------------------------------------------------------------------------
# check_is_admin
# ---------------------------------------------------------------------------


def test_is_admin_override():
    assert m.check_is_admin("user", is_admin_override=True) is True
    assert m.check_is_admin("user", is_admin_override=False) is False


def test_is_admin_owner_association():
    assert (
        m.check_is_admin("user", repo="owner/repo", author_association="OWNER")
        is True
    )


def test_is_admin_missing_author_or_repo():
    assert m.check_is_admin("", repo="owner/repo") is False
    assert m.check_is_admin("user", repo="") is False


def test_is_admin_api_permission_admin():
    response_data = json.dumps(
        {"permission": "admin", "permissions": {"admin": True}}
    ).encode("utf-8")
    mock_resp = MagicMock()
    mock_resp.read.return_value = response_data
    mock_resp.__enter__.return_value = mock_resp

    with patch("urllib.request.urlopen", return_value=mock_resp):
        assert (
            m.check_is_admin(
                "admin_user",
                repo=TEST_REPO,
                token="test_token",
            )
            is True
        )


def test_is_admin_api_role_name_admin():
    response_data = json.dumps(
        {"permission": "read", "role_name": "admin"}
    ).encode("utf-8")
    mock_resp = MagicMock()
    mock_resp.read.return_value = response_data
    mock_resp.__enter__.return_value = mock_resp

    with patch("urllib.request.urlopen", return_value=mock_resp):
        assert (
            m.check_is_admin(
                "admin_user",
                repo=TEST_REPO,
            )
            is True
        )


def test_is_admin_api_non_admin():
    response_data = json.dumps(
        {
            "permission": "write",
            "role_name": "write",
            "permissions": {"admin": False, "push": True},
        }
    ).encode("utf-8")
    mock_resp = MagicMock()
    mock_resp.read.return_value = response_data
    mock_resp.__enter__.return_value = mock_resp

    with (
        patch("urllib.request.urlopen", return_value=mock_resp),
        patch("shutil.which", return_value=None),
    ):
        assert (
            m.check_is_admin(
                "collaborator",
                repo=TEST_REPO,
            )
            is False
        )


@pytest.mark.parametrize(
    "association",
    [
        "CONTRIBUTOR",
        "FIRST_TIME_CONTRIBUTOR",
        "FIRST_TIMER",
        "MANNEQUIN",
        "NONE",
    ],
)
def test_non_admin_association_resolves_after_lookups_fail(association):
    """With nothing lookupable, the trusted payload still gives an answer."""
    with (
        patch(
            "urllib.request.urlopen",
            side_effect=urllib.error.URLError("no network"),
        ),
        patch("shutil.which", return_value=None),
    ):
        assert (
            m.check_is_admin(
                "outsider",
                repo=TEST_REPO,
                author_association=association,
            )
            is False
        )


def test_api_answer_overrules_the_association_inference():
    """A real 200 beats what CONTRIBUTOR would otherwise imply."""
    response_data = json.dumps({"permission": "admin"}).encode("utf-8")
    mock_resp = MagicMock()
    mock_resp.read.return_value = response_data
    mock_resp.__enter__.return_value = mock_resp

    with patch("urllib.request.urlopen", return_value=mock_resp):
        assert (
            m.check_is_admin(
                "concealed_admin",
                repo=TEST_REPO,
                author_association="CONTRIBUTOR",
            )
            is True
        )


@pytest.mark.parametrize("association", ["MEMBER", "COLLABORATOR"])
def test_member_and_collaborator_still_query_the_api(association):
    """Either may hold admin via a team or a direct grant."""
    response_data = json.dumps({"permission": "admin"}).encode("utf-8")
    mock_resp = MagicMock()
    mock_resp.read.return_value = response_data
    mock_resp.__enter__.return_value = mock_resp

    with patch("urllib.request.urlopen", return_value=mock_resp) as urlopen:
        assert (
            m.check_is_admin(
                "someone",
                repo=TEST_REPO,
                author_association=association,
            )
            is True
        )
    urlopen.assert_called_once()


@pytest.mark.parametrize("code", [401, 403, 429, 500, 502])
def test_is_admin_undetermined_on_non_404_http_error(code):
    """A token that cannot ask is not the same answer as 'not an admin'."""
    http_error = urllib.error.HTTPError(
        url="http://api.github.com",
        code=code,
        msg="nope",
        hdrs={},
        fp=io.BytesIO(b""),
    )
    with (
        patch("urllib.request.urlopen", side_effect=http_error),
        patch("shutil.which", return_value=None),
    ):
        assert m.check_is_admin("admin_user", repo=TEST_REPO) is None


def test_is_admin_undetermined_when_network_and_cli_both_fail():
    with (
        patch(
            "urllib.request.urlopen",
            side_effect=urllib.error.URLError("connection refused"),
        ),
        patch("shutil.which", return_value="/usr/bin/gh"),
        patch(
            "subprocess.run", return_value=MagicMock(returncode=1, stdout="")
        ),
    ):
        assert m.check_is_admin("admin_user", repo=TEST_REPO) is None


def test_is_admin_api_404_returns_false():
    http_error = urllib.error.HTTPError(
        url="http://api.github.com",
        code=404,
        msg="Not Found",
        hdrs={},
        fp=io.BytesIO(b""),
    )
    with (
        patch("urllib.request.urlopen", side_effect=http_error),
        patch("shutil.which", return_value=None),
    ):
        assert (
            m.check_is_admin(
                "outsider",
                repo=TEST_REPO,
            )
            is False
        )


def test_is_admin_gh_cli_fallback():
    http_error = urllib.error.URLError("connection refused")
    cli_output = json.dumps(
        {"permission": "admin", "permissions": {"admin": True}}
    )
    mock_process = MagicMock(returncode=0, stdout=cli_output)

    with (
        patch("urllib.request.urlopen", side_effect=http_error),
        patch("shutil.which", return_value="/usr/bin/gh"),
        patch("subprocess.run", return_value=mock_process),
    ):
        assert (
            m.check_is_admin(
                "admin_user",
                repo=TEST_REPO,
            )
            is True
        )


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


def test_main_passes_when_no_github_files_changed(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin", io.StringIO("core/python/foo/agent.py\nREADME.md\n")
    )
    code = m.main([])
    assert code == 0
    assert (
        "[PASS] No admin-only repository infrastructure files modified in this PR."
        in capsys.readouterr().out
    )


def test_main_passes_when_admin_modifies_github_files(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin", io.StringIO(".github/workflows/global-checks.yml\n")
    )
    code = m.main(["--author", "repo-admin", "--is-admin", "true"])
    assert code == 0
    out = capsys.readouterr().out
    assert "[PASS]" in out
    assert "repo-admin" in out
    assert "repository administrator" in out


def test_main_passes_for_owner_association(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin", io.StringIO(".github/workflows/global-checks.yml\n")
    )
    code = m.main(
        [
            "--author",
            "repo-owner",
            "--author-association",
            "OWNER",
            "--repo",
            TEST_REPO,
        ]
    )
    assert code == 0
    assert "[PASS]" in capsys.readouterr().out


def test_main_fails_when_non_admin_modifies_github_files(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin",
        io.StringIO(
            ".github/workflows/python-tests.yml\ncore/python/foo/agent.py\n"
        ),
    )
    code = m.main(
        [
            "--author",
            "contributor123",
            "--author-association",
            "CONTRIBUTOR",
            "--repo",
            TEST_REPO,
            "--is-admin",
            "false",
        ]
    )
    assert code == 1
    out = capsys.readouterr().out
    assert "::error file=.github/workflows/python-tests.yml::" in out
    assert "::error file=core/python/foo/agent.py::" not in out
    assert "contributor123" in out
    assert "ACTION REQUIRED" in out
    assert (
        "troubleshooting.md#only-repository-admins-may-modify-files-under-github"
        in (out)
    )


def test_main_fails_with_multiple_github_files(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin",
        io.StringIO(
            ".github/workflows/python-tests.yml\n.github/policy.yml\n.github/CODEOWNERS\n"
        ),
    )
    code = m.main(
        [
            "--author",
            "contributor123",
            "--is-admin",
            "false",
        ]
    )
    assert code == 1
    out = capsys.readouterr().out
    assert out.count("::error file=.github/") == 3
    assert "3 unauthorized admin-only files modified" in out


@pytest.mark.parametrize(
    "path",
    [
        "tools/check_github_dir_changes.py",
        ".agents/skills/github-pr-review/scripts/check_house_rules.py",
        "pyproject.toml",
        "uv.lock",
        "biome.json",
        ".golangci.yml",
        "AGENTS.md",
    ],
)
def test_main_fails_when_non_admin_modifies_other_protected_paths(
    monkeypatch, capsys, path
):
    monkeypatch.setattr("sys.stdin", io.StringIO(f"{path}\n"))
    code = m.main(
        [
            "--author",
            "contributor123",
            "--author-association",
            "FIRST_TIME_CONTRIBUTOR",
            "--repo",
            TEST_REPO,
            "--is-admin",
            "false",
        ]
    )
    assert code == 1
    out = capsys.readouterr().out
    assert f"::error file={path}::" in out


def test_main_passes_when_non_admin_modifies_recipe_pyproject_and_tools(
    monkeypatch, capsys
):
    monkeypatch.setattr(
        "sys.stdin",
        io.StringIO(
            "contrib/python/my-agent/pyproject.toml\n"
            "contrib/python/my-agent/uv.lock\n"
            "core/python/my-agent/AGENTS.md\n"
            "contrib/python/my-agent/tools/search.py\n"
        ),
    )
    code = m.main(
        [
            "--author",
            "contributor123",
            "--is-admin",
            "false",
        ]
    )
    assert code == 0
    assert "[PASS]" in capsys.readouterr().out


def test_main_passes_for_dependabot_workflow_only_changes(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin",
        io.StringIO(
            ".github/workflows/python-tests.yml\n"
            ".github/workflows/global-checks.yml\n"
        ),
    )
    with patch.object(m, "check_is_admin") as is_admin:
        code = m.main(["--author", "dependabot[bot]", "--repo", "google/x"])

    assert code == 0
    assert "[PASS]" in capsys.readouterr().out
    is_admin.assert_not_called()


@pytest.mark.parametrize(
    "path",
    [
        ".github/dependabot.yml",
        ".github/scripts/foo.py",
        ".github/CODEOWNERS",
        "tools/check_github_dir_changes.py",
        "pyproject.toml",
        "uv.lock",
    ],
)
def test_main_fails_for_dependabot_outside_workflows(monkeypatch, capsys, path):
    monkeypatch.setattr(
        "sys.stdin",
        io.StringIO(f".github/workflows/python-tests.yml\n{path}\n"),
    )
    code = m.main(["--author", "dependabot[bot]", "--is-admin", "false"])

    assert code == 1
    out = capsys.readouterr().out
    assert f"::error file={path}::" in out


def test_main_dependabot_exemption_requires_exact_login(monkeypatch, capsys):
    monkeypatch.setattr(
        "sys.stdin", io.StringIO(".github/workflows/python-tests.yml\n")
    )
    code = m.main(["--author", "dependabot", "--is-admin", "false"])

    assert code == 1


def test_main_reports_ci_fault_when_admin_status_undetermined(
    monkeypatch, capsys
):
    """Fail closed, but do not tell an administrator they are not one."""
    monkeypatch.setattr(
        "sys.stdin", io.StringIO(".github/workflows/global-checks.yml\n")
    )
    with patch.object(m, "check_is_admin", return_value=None):
        code = m.main(
            [
                "--author",
                "repo-admin",
                "--author-association",
                "MEMBER",
                "--repo",
                TEST_REPO,
            ]
        )

    assert code == 2
    out = capsys.readouterr().out
    assert "[CI FAULT]" in out
    assert "Could not determine" in out
    # Never an accusation, and never an annotation on a contributor's file.
    assert "does not have administrator permissions" not in out
    assert "::error file=" not in out


def test_main_reads_from_changed_files_flag(tmp_path, capsys):
    changed_file = tmp_path / "changed.txt"
    changed_file.write_text(".github/workflows/test.yml\n", encoding="utf-8")

    code = m.main(
        [
            "--changed-files",
            str(changed_file),
            "--author",
            "contributor123",
            "--is-admin",
            "false",
        ]
    )
    assert code == 1
    assert (
        "::error file=.github/workflows/test.yml::" in capsys.readouterr().out
    )


# ---------------------------------------------------------------------------
# global-checks.yml security invariants
# ---------------------------------------------------------------------------


def test_global_checks_workflow_enforces_from_trusted_base_branch():
    """global-checks.yml must run from `main` via pull_request_target without
    checking out PR code or holding write permissions."""
    wf_path = REPO_ROOT / ".github" / "workflows" / "global-checks.yml"
    doc = yaml.safe_load(wf_path.read_text(encoding="utf-8"))

    triggers = doc.get("on") or doc.get(True) or {}
    assert "pull_request_target" in triggers
    assert "pull_request" not in triggers

    # Top-level permissions empty; job holds only read scopes.
    assert doc.get("permissions") == {}
    job = doc["jobs"]["check-github-dir-permissions"]
    assert job["name"] == "Check .github/ directory permissions"
    perms = job.get("permissions") or {}
    assert set(perms.values()) <= {"read"}

    # Base checkout only: never check out the PR head ref.
    checkout_steps = [
        s
        for s in job["steps"]
        if "actions/checkout" in str(s.get("uses") or "")
    ]
    assert len(checkout_steps) == 1
    checkout_with = checkout_steps[0].get("with") or {}
    assert "ref" not in checkout_with
    assert "allow-unsafe-pr-checkout" not in checkout_with

    # Changed files fetched via REST API including previous_filename (renames).
    run_script = "\n".join(str(s.get("run") or "") for s in job["steps"])
    assert "pulls/${PR_NUMBER}/files" in run_script
    assert "previous_filename" in run_script
