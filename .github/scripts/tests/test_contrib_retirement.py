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
"""Unit, adversarial, and end-to-end git stress tests for contrib_retirement.py."""

from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

import pytest
import yaml

SCRIPTS_DIR = Path(__file__).resolve().parents[1]
REPO_ROOT = Path(__file__).resolve().parents[3]
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import contrib_retirement as cr  # noqa: E402
import sync_recipe_telemetry_sheet as telemetry  # noqa: E402


def _make_row(
    recipe_path: str,
    *,
    root: str = "contrib",
    language: str = "python",
    pulls_agent_engine: int = 0,
    pulls_cloud_run: int = 0,
    pulls_external: int = 0,
    has_dockerfile: bool = True,
) -> telemetry.RecipeTelemetryRow:
    parts = recipe_path.split("/")
    return telemetry.RecipeTelemetryRow(
        snapshot_utc="2026-11-27T00:00:00Z",
        recipe_path=recipe_path,
        root=root,
        category=parts[1] if len(parts) >= 3 else root,
        name=parts[-1],
        language=language,
        deployable=True,
        has_dockerfile=has_dockerfile,
        has_gccl_telemetry=True,
        gccl_token_pattern=f"gccl/<ver>-{parts[-1]}-<surface>-<channel>",
        published_tags_count=2,
        latest_build_tag="20261120-abc1234",
        pulls_window_total=pulls_agent_engine
        + pulls_cloud_run
        + pulls_external,
        pulls_latest_tag=pulls_agent_engine,
        pulls_pinned_tag=pulls_cloud_run + pulls_external,
        pulls_agent_engine=pulls_agent_engine,
        pulls_cloud_run=pulls_cloud_run,
        pulls_external=pulls_external,
    )


# ---------------------------------------------------------------------------
# Policy & filtering
# ---------------------------------------------------------------------------


def test_real_policy_declares_contrib_retirement_for_katherine():
    policy = cr.load_retirement_policy(REPO_ROOT / ".github" / "policy.yml")
    assert policy.assignee == "kgu-here"
    assert "kgu-here" in policy.approvers
    assert policy.label == "contrib-retirement"
    assert policy.min_monthly_deployments == 5
    assert policy.lookback_days == 30


def test_policy_fallback_when_missing_or_corrupt(tmp_path: Path):
    missing = cr.load_retirement_policy(tmp_path / "nope.yml")
    assert missing.assignee == "kgu-here"
    assert missing.min_monthly_deployments == 5

    corrupt = tmp_path / "bad.yml"
    corrupt.write_text(":::not valid yaml:::\n\t[", encoding="utf-8")
    loaded = cr.load_retirement_policy(corrupt)
    assert loaded.assignee == "kgu-here"
    assert loaded.approvers == ("kgu-here",)


def test_find_underused_contrib_recipes_filters_strictly_by_root_and_agent_engine():
    rows = [
        # core/ with 0 deployments must NEVER be flagged.
        _make_row("core/python/deep-search", root="core", pulls_agent_engine=0),
        # plugins/ with 0 deployments must NEVER be flagged.
        _make_row(
            "plugins/retail/store-ops", root="plugins", pulls_agent_engine=0
        ),
        # contrib/ at boundary 5 -> NOT flagged.
        _make_row("contrib/python/at-threshold", pulls_agent_engine=5),
        # contrib/ above threshold -> NOT flagged.
        _make_row("contrib/python/popular", pulls_agent_engine=42),
        # contrib/ at 4 -> flagged.
        _make_row("contrib/python/borderline", pulls_agent_engine=4),
        # contrib/ at 0 Agent Garden deployments despite high Cloud Run/external pulls -> flagged!
        _make_row(
            "contrib/go/no-agent-garden",
            language="go",
            pulls_agent_engine=0,
            pulls_cloud_run=100,
            pulls_external=50,
        ),
    ]
    found = cr.find_underused_contrib_recipes(rows, min_deployments=5)
    assert [r.recipe_path for r in found] == [
        "contrib/go/no-agent-garden",
        "contrib/python/borderline",
    ]


# ---------------------------------------------------------------------------
# Issue rendering & marker extraction
# ---------------------------------------------------------------------------


def test_render_issue_and_roundtrip_extraction():
    candidates = [
        _make_row("contrib/python/alpha", pulls_agent_engine=0),
        _make_row("contrib/go/beta", language="go", pulls_agent_engine=3),
    ]
    title, body = cr.render_retirement_issue(
        candidates,
        assignee="kgu-here",
        min_deployments=5,
        lookback_days=30,
        snapshot_date="2026-11-27",
    )
    assert "[CONTRIB RETIREMENT]" in title
    assert "2 contrib recipes" in title
    assert "@kgu-here" in body
    assert cr.extract_recipes_from_issue_body(body) == [
        "contrib/python/alpha",
        "contrib/go/beta",
    ]

    # Fallback table parsing if HTML marker is stripped.
    no_marker = "\n".join(body.splitlines()[1:])
    assert cr.extract_recipes_from_issue_body(no_marker) == [
        "contrib/python/alpha",
        "contrib/go/beta",
    ]


# ---------------------------------------------------------------------------
# Approval parser — stress & adversarial cases
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    "comment",
    [
        "Yes, let's retire them.",
        "Approved!",
        "LGTM, go ahead and retire.",
        "Sounds good, please remove these.",
        "+1",
        "Agreed, please proceed.",
        "Ok to retire these.",
        "Confirmed, retire all.",
        "Yep, ship it!",
    ],
)
def test_parser_accepts_blanket_approvals_from_katherine(comment: str):
    candidates = ["contrib/python/alpha", "contrib/python/beta"]
    decision = cr.parse_retirement_decision(
        comment, candidates, comment_author="kgu-here"
    )
    assert decision.status == "approved", f"Failed on {comment!r}: {decision}"
    assert list(decision.approved_recipes) == candidates


@pytest.mark.parametrize(
    "comment",
    [
        "No, keep them for now.",
        "Hold off on retiring these.",
        "Don't retire yet, we have a campaign next month.",
        "Do not remove these recipes.",
        "Declined.",
        "I don't think we should approve this right now.",
        "Wait until Q1.",
        "Not yet.",
        "Should we retire these?",
        "Can you double check the Cloud Run numbers first?",
        "",
        "   \n  ",
        "> Reply `Yes, approve retiring these` to retire\nNo, please hold off.",
        "```\nYes, approve retiring these\n```\nNot yet.",
    ],
)
def test_parser_rejects_declines_questions_and_quoted_prompts(comment: str):
    candidates = ["contrib/python/alpha", "contrib/python/beta"]
    decision = cr.parse_retirement_decision(
        comment, candidates, comment_author="kgu-here"
    )
    assert decision.status in ("declined", "ignored"), (
        f"Unexpected approval for {comment!r}: {decision}"
    )
    assert decision.approved_recipes == ()


def test_parser_ignores_unauthorized_authors_and_bots():
    candidates = ["contrib/python/alpha"]
    for author in ("random-contributor", "github-actions[bot]", "kgu-here-2"):
        decision = cr.parse_retirement_decision(
            "Yes, approve retiring all!",
            candidates,
            comment_author=author,
        )
        assert decision.status == "ignored"
        assert decision.approved_recipes == ()

    # Case-insensitive match for authorized approver.
    ok = cr.parse_retirement_decision(
        "Approved", candidates, comment_author="KGU-HERE"
    )
    assert ok.status == "approved"


def test_parser_handles_selective_approval_and_exclusions():
    candidates = [
        "contrib/python/alpha",
        "contrib/python/beta",
        "contrib/python/gamma",
    ]

    d1 = cr.parse_retirement_decision(
        "Retire contrib/python/alpha, keep contrib/python/beta",
        candidates,
        comment_author="kgu-here",
    )
    assert d1.status == "approved"
    assert d1.approved_recipes == ("contrib/python/alpha",)
    assert d1.excluded_recipes == ("contrib/python/beta",)

    d2 = cr.parse_retirement_decision(
        "Approve all except contrib/python/beta",
        candidates,
        comment_author="kgu-here",
    )
    assert d2.status == "approved"
    assert d2.approved_recipes == (
        "contrib/python/alpha",
        "contrib/python/gamma",
    )
    assert d2.excluded_recipes == ("contrib/python/beta",)

    d3 = cr.parse_retirement_decision(
        "Yes, remove alpha and gamma, don't touch beta.",
        candidates,
        comment_author="kgu-here",
    )
    assert d3.status == "approved"
    assert d3.approved_recipes == (
        "contrib/python/alpha",
        "contrib/python/gamma",
    )
    assert d3.excluded_recipes == ("contrib/python/beta",)

    # Tricky multi-clause wording: "keep X and retire Y" in one sentence.
    d4 = cr.parse_retirement_decision(
        "I agree we should keep contrib/python/alpha and retire contrib/python/beta.",
        candidates,
        comment_author="kgu-here",
    )
    assert d4.status == "approved"
    assert d4.approved_recipes == ("contrib/python/beta",)
    assert d4.excluded_recipes == ("contrib/python/alpha",)


def test_parser_flags_ambiguous_leaf_name_across_languages():
    candidates = [
        "contrib/python/financial-advisor",
        "contrib/go/financial-advisor",
    ]
    d = cr.parse_retirement_decision(
        "Yes, retire financial-advisor",
        candidates,
        comment_author="kgu-here",
    )
    assert d.status == "ambiguous"
    assert d.ambiguous_names == ("financial-advisor",)
    assert d.approved_recipes == ()

    # Specifying the full path resolves the ambiguity cleanly.
    d_full = cr.parse_retirement_decision(
        "Yes, retire contrib/go/financial-advisor",
        candidates,
        comment_author="kgu-here",
    )
    assert d_full.status == "approved"
    assert d_full.approved_recipes == ("contrib/go/financial-advisor",)


# ---------------------------------------------------------------------------
# Security: path validation
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    "bad_path",
    [
        "",
        "/",
        "contrib",
        "contrib/python",
        "core/python/deep-search",
        "plugins/retail/store-ops",
        "../core/python/deep-search",
        "contrib/python/../../core/python/deep-search",
        "/etc/passwd",
        "/contrib/python/foo",
        r"contrib\python\foo",
    ],
)
def test_validate_contrib_recipe_path_rejects_unsafe_paths(
    tmp_path: Path, bad_path: str
):
    (tmp_path / "contrib" / "python").mkdir(parents=True)
    with pytest.raises(ValueError):
        cr.validate_contrib_recipe_path(bad_path, tmp_path)


def test_validate_contrib_recipe_path_rejects_escaping_symlink(tmp_path: Path):
    outside = tmp_path / "core" / "python" / "precious"
    outside.mkdir(parents=True)
    contrib_lang = tmp_path / "contrib" / "python"
    contrib_lang.mkdir(parents=True)
    link = contrib_lang / "evil-link"
    link.symlink_to(outside)
    with pytest.raises(ValueError, match="Symlink"):
        cr.validate_contrib_recipe_path("contrib/python/evil-link", tmp_path)


# ---------------------------------------------------------------------------
# Scan fail-safety & deduplication
# ---------------------------------------------------------------------------


def test_scan_refuses_to_open_issue_when_cloud_logging_fails(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
):
    monkeypatch.setattr(
        telemetry,
        "fetch_pull_counts_with_status",
        lambda *a, **kw: ({}, False),
    )
    rc = cr.main(["--repo-root", str(tmp_path), "scan", "--dry-run"])
    assert rc == 1


def test_scan_deduplicates_against_open_issues_and_prs(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
):
    snap = tmp_path / "telemetry.json"
    rows = [
        _make_row("contrib/python/already-in-issue", pulls_agent_engine=0),
        _make_row("contrib/python/already-has-pr", pulls_agent_engine=1),
        _make_row("contrib/python/brand-new-unused", pulls_agent_engine=2),
        _make_row("contrib/python/healthy-agent", pulls_agent_engine=12),
    ]
    snap.write_text(json.dumps([r.__dict__ for r in rows]), encoding="utf-8")

    monkeypatch.setattr(
        cr,
        "list_open_retirement_issues",
        lambda *a, **kw: [
            {
                "number": 101,
                "body": '<!-- contrib-retirement:recipes=["contrib/python/already-in-issue"] -->',
            }
        ],
    )
    monkeypatch.setattr(
        cr,
        "list_open_retirement_pr_branches",
        lambda *a, **kw: {"retire/contrib/python/already-has-pr"},
    )

    created_cmds: list[list[str]] = []

    def fake_run_cmd(
        args: list[str], *, cwd: Path = REPO_ROOT, check: bool = False
    ):
        created_cmds.append(args)
        return subprocess.CompletedProcess(
            args,
            0,
            stdout="https://github.com/google/adk-recipes/issues/999\n",
            stderr="",
        )

    monkeypatch.setattr(cr, "_run_cmd", fake_run_cmd)

    rc = cr.main(
        [
            "--repo-root",
            str(tmp_path),
            "scan",
            "--telemetry-json",
            str(snap),
        ]
    )
    assert rc == 0
    issue_creates = [
        c for c in created_cmds if c[:3] == ["gh", "issue", "create"]
    ]
    assert len(issue_creates) == 1
    body_idx = issue_creates[0].index("--body") + 1
    body = issue_creates[0][body_idx]
    assert "contrib/python/brand-new-unused" in body
    assert "contrib/python/already-in-issue" not in body
    assert "contrib/python/already-has-pr" not in body
    assert "contrib/python/healthy-agent" not in body
    assert "--assignee" in issue_creates[0]
    assert "kgu-here" in issue_creates[0]


# ---------------------------------------------------------------------------
# End-to-end real Git stress test: multi-recipe retirement + idempotency
# ---------------------------------------------------------------------------


def _git(cwd: Path, *args: str) -> str:
    res = subprocess.run(
        ["git", *args],
        cwd=cwd,
        capture_output=True,
        text=True,
        check=True,
    )
    return res.stdout.strip()


def test_end_to_end_real_git_multi_recipe_retirement_and_idempotency(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
):
    """Stress-test real git branch/rm/commit/push for 2 approved recipes."""
    bare = tmp_path / "origin.git"
    bare.mkdir()
    _git(bare, "init", "--bare", "-b", "main")

    work = tmp_path / "work"
    _git(tmp_path, "clone", str(bare), str(work))
    _git(work, "config", "user.name", "Test User")
    _git(work, "config", "user.email", "test@example.com")

    for rel in (
        "contrib/python/unused-one/agent.py",
        "contrib/python/unused-two/agent.py",
        "contrib/python/keep-me/agent.py",
        "core/python/core-agent/agent.py",
    ):
        p = work / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text("# recipe\n", encoding="utf-8")

    _git(work, "add", ".")
    _git(work, "commit", "-m", "initial commit")
    _git(work, "push", "-u", "origin", "main")

    open_prs: set[str] = set()
    pr_calls: list[list[str]] = []
    comment_calls: list[str] = []

    real_run_cmd = cr._run_cmd

    def hybrid_run_cmd(
        args: list[str], *, cwd: Path = REPO_ROOT, check: bool = False
    ) -> subprocess.CompletedProcess[str]:
        if args[0] == "git":
            return real_run_cmd(args, cwd=cwd, check=check)
        if args[:3] == ["gh", "pr", "list"]:
            payload = [{"headRefName": b} for b in sorted(open_prs)]
            return subprocess.CompletedProcess(
                args, 0, stdout=json.dumps(payload), stderr=""
            )
        if args[:3] == ["gh", "pr", "create"]:
            pr_calls.append(args)
            head = args[args.index("--head") + 1]
            open_prs.add(head)
            return subprocess.CompletedProcess(
                args,
                0,
                stdout=f"https://github.com/google/adk-recipes/pull/{len(pr_calls)}\n",
                stderr="",
            )
        if args[:3] == ["gh", "issue", "comment"]:
            comment_calls.append(args[args.index("--body") + 1])
            return subprocess.CompletedProcess(args, 0, stdout="", stderr="")
        raise AssertionError(f"Unexpected command: {args}")

    monkeypatch.setattr(cr, "_run_cmd", hybrid_run_cmd)

    issue_body = (
        '<!-- contrib-retirement:recipes=["contrib/python/unused-one",'
        '"contrib/python/unused-two","contrib/python/keep-me"] -->\n'
    )

    rc = cr.main(
        [
            "--repo-root",
            str(work),
            "handle-comment",
            "--issue-number",
            "42",
            "--issue-body",
            issue_body,
            "--comment-author",
            "kgu-here",
            "--comment-body",
            "Yes, retire unused-one and unused-two, keep keep-me.",
        ]
    )
    assert rc == 0
    assert len(pr_calls) == 2
    assert open_prs == {
        "retire/contrib/python/unused-one",
        "retire/contrib/python/unused-two",
    }

    # Verify each remote branch deleted ONLY its own recipe and left others intact!
    files_b1 = _git(
        tmp_path,
        f"--git-dir={bare}",
        "ls-tree",
        "-r",
        "--name-only",
        "retire/contrib/python/unused-one",
    ).splitlines()
    assert "contrib/python/unused-one/agent.py" not in files_b1
    assert "contrib/python/unused-two/agent.py" in files_b1
    assert "contrib/python/keep-me/agent.py" in files_b1
    assert "core/python/core-agent/agent.py" in files_b1

    files_b2 = _git(
        tmp_path,
        f"--git-dir={bare}",
        "ls-tree",
        "-r",
        "--name-only",
        "retire/contrib/python/unused-two",
    ).splitlines()
    assert "contrib/python/unused-two/agent.py" not in files_b2
    assert "contrib/python/unused-one/agent.py" in files_b2
    assert "contrib/python/keep-me/agent.py" in files_b2
    assert "core/python/core-agent/agent.py" in files_b2

    # Working tree restored cleanly to main.
    assert _git(work, "rev-parse", "--abbrev-ref", "HEAD") == "main"
    assert len(comment_calls) == 1
    assert "contrib/python/keep-me" in comment_calls[0]

    # Idempotency: re-running with the same approval creates 0 duplicate PRs.
    rc2 = cr.main(
        [
            "--repo-root",
            str(work),
            "handle-comment",
            "--issue-number",
            "42",
            "--issue-body",
            issue_body,
            "--comment-author",
            "kgu-here",
            "--comment-body",
            "Yes, retire unused-one and unused-two, keep keep-me.",
        ]
    )
    assert rc2 == 0
    assert len(pr_calls) == 2  # still 2!
    assert "already_open" in comment_calls[-1]


# ---------------------------------------------------------------------------
# Workflow YAML security invariants
# ---------------------------------------------------------------------------


def test_contrib_retirement_workflow_security_invariants():
    wf_path = REPO_ROOT / ".github" / "workflows" / "contrib-retirement.yml"
    wf = yaml.safe_load(wf_path.read_text(encoding="utf-8"))
    assert wf["permissions"] == {}

    jobs = wf["jobs"]
    detect = jobs["detect-unused-contrib"]
    handle = jobs["handle-retirement-approval"]

    # Detection job holds WIF id-token but CANNOT write contents or PRs.
    assert detect["permissions"].get("id-token") == "write"
    assert detect["permissions"].get("contents") == "read"
    assert "write" not in str(detect["permissions"].get("pull-requests", ""))

    # PR-creation job holds NO cloud credentials and gates on kgu-here.
    assert "id-token" not in handle["permissions"]
    assert handle["permissions"].get("contents") == "write"
    assert handle["permissions"].get("pull-requests") == "write"
    assert "kgu-here" in handle["if"]
    assert "contrib-retirement" in handle["if"]
