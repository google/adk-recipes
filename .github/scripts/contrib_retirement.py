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
"""Contrib Retirement: flag under-used contrib/ recipes and retire on approval.

Extends ``sync_recipe_telemetry_sheet.py`` with a two-stage retirement loop:

1. ``scan`` — Collects 30-day Agent Garden (Vertex AI Agent Engine) deployment
   telemetry for active recipes under ``contrib/`` (either live via Cloud
   Logging + Workload Identity Federation, or from a ``recipe-telemetry.json``
   snapshot). Any ``contrib/`` recipe with fewer than ``min_monthly_deployments``
   (default: 5) Agent Garden deployments that is not already tracked by an open
   ``contrib-retirement`` issue or an open ``retire/*`` PR is surfaced in an
   automated issue assigned to Katherine Gu (``@kgu-here``).

2. ``handle-comment`` — Triggered when ``@kgu-here`` replies on an open
   ``contrib-retirement`` issue. Parses whether she approved retiring all
   listed recipes, a specific subset, or declined/held off. For each approved
   ``contrib/`` recipe, creates a ``retire/<recipe_path>`` branch, removes the
   recipe directory, pushes, opens a PR targeting ``main``, and posts a reply
   on the issue linking the created PR(s).
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import sync_recipe_telemetry_sheet as telemetry
import yaml

REPO_ROOT = Path(__file__).resolve().parents[2]
POLICY_PATH = Path(__file__).resolve().parents[1] / "policy.yml"

DEFAULT_ASSIGNEE = "kgu-here"
DEFAULT_APPROVERS = ("kgu-here",)
DEFAULT_LABEL = "contrib-retirement"
DEFAULT_LABEL_COLOR = "d93f0b"
DEFAULT_LABEL_DESC = (
    "Automated contrib recipe retirement review based on Agent Garden usage"
)
DEFAULT_MIN_DEPLOYMENTS = 5
DEFAULT_LOOKBACK_DAYS = 30
BASE_BRANCH = "main"
ISSUE_TITLE_PREFIX = "[CONTRIB RETIREMENT]"
MARKER_RE = re.compile(r"<!--\s*contrib-retirement:recipes=(\[[^\n]*?\])\s*-->")
TABLE_RECIPE_RE = re.compile(r"\|\s*`(contrib/[a-zA-Z0-9._/-]+)`\s*\|")
BOT_NAME = "github-actions[bot]"
BOT_EMAIL = "41898282+github-actions[bot]@users.noreply.github.com"

# Natural-language approval & rejection patterns (applied after stripping
# quoted lines and fenced code blocks).
_REJECTION_RE = re.compile(
    r"\b(?:"
    r"no|nope|nah|decline[ds]?|reject(?:ed|ing)?|veto(?:ed)?|cancel(?:led|ed)?|"
    r"hold\s+off|not\s+yet|wait|pause|defer(?:red)?|"
    r"don['\u2019]?t\s+(?:retire|remove|delete|proceed|approve|do\s+it|touch)|"
    r"do\s+not\s+(?:retire|remove|delete|proceed|approve|touch)|"
    r"keep\s+(?:all|them|these|everything|for\s+now)"
    r")\b",
    re.IGNORECASE,
)
_NEGATED_APPROVAL_RE = re.compile(
    r"\b(?:not|don['\u2019]?t|do\s+not|cannot|can['\u2019]?t|shouldn['\u2019]?t|should\s+not|won['\u2019]?t)\b"
    r"[^.!?\n]{0,40}\b(?:approve|retire|remove|delete|proceed|agree|confirm)\b",
    re.IGNORECASE,
)
_APPROVAL_RE = re.compile(
    r"(?:^|\s)\+1(?:\s|$|[.,!])|"
    r"\b(?:"
    r"yes|yep|yeah|yup|approve[ds]?|lgtm|agreed?|confirm(?:ed)?|"
    r"go\s+ahead|sounds\s+good|looks\s+good|ship\s+it|"
    r"(?:please\s+)?proceed|"
    r"(?:please\s+)?retire(?:\s+(?:it|them|all|these))?|"
    r"(?:please\s+)?remove(?:\s+(?:it|them|all|these))?|"
    r"(?:please\s+)?delete(?:\s+(?:it|them|all|these))?|"
    r"let['\u2019]?s\s+(?:retire|remove|delete)|"
    r"(?:ok|okay|fine|good)\s+to\s+(?:retire|remove|delete)"
    r")\b",
    re.IGNORECASE,
)
_EXCEPT_RE = re.compile(
    r"\b(?:except(?:\s+for)?|but\s+keep|keep|skip|retain|hold|leave|"
    r"don['\u2019]?t\s+(?:retire|remove|delete|touch)|"
    r"do\s+not\s+(?:retire|remove|delete|touch)|not)\b",
    re.IGNORECASE,
)
_FENCED_CODE_RE = re.compile(r"```.*?```", re.DOTALL)


@dataclass(frozen=True)
class RetirementPolicy:
    """Policy settings loaded from ``.github/policy.yml``."""

    assignee: str = DEFAULT_ASSIGNEE
    approvers: tuple[str, ...] = DEFAULT_APPROVERS
    label: str = DEFAULT_LABEL
    min_monthly_deployments: int = DEFAULT_MIN_DEPLOYMENTS
    lookback_days: int = DEFAULT_LOOKBACK_DAYS


@dataclass(frozen=True)
class RetirementDecision:
    """Result of interpreting an approver's reply on a retirement issue."""

    status: str  # "approved" | "declined" | "ambiguous" | "ignored"
    approved_recipes: tuple[str, ...] = ()
    excluded_recipes: tuple[str, ...] = ()
    ambiguous_names: tuple[str, ...] = ()
    reason: str = ""


def load_retirement_policy(
    policy_path: Path = POLICY_PATH,
) -> RetirementPolicy:
    """Load the ``contrib_retirement`` section of ``.github/policy.yml``."""
    raw: dict[str, Any] = {}
    if policy_path.is_file():
        try:
            loaded = yaml.safe_load(policy_path.read_text(encoding="utf-8"))
            if isinstance(loaded, dict):
                section = loaded.get("contrib_retirement")
                if isinstance(section, dict):
                    raw = section
        except Exception as exc:
            print(
                f"warning: failed to read {policy_path}: {exc}",
                file=sys.stderr,
            )

    assignee = str(raw.get("assignee") or DEFAULT_ASSIGNEE).strip()
    raw_approvers = raw.get("approvers")
    if isinstance(raw_approvers, list):
        approvers = tuple(
            str(a).strip() for a in raw_approvers if str(a).strip()
        )
    else:
        approvers = ()
    if not approvers:
        approvers = (assignee,) if assignee else DEFAULT_APPROVERS

    label = str(raw.get("label") or DEFAULT_LABEL).strip()
    try:
        min_dep = int(
            raw.get("min_monthly_deployments", DEFAULT_MIN_DEPLOYMENTS)
        )
    except (TypeError, ValueError):
        min_dep = DEFAULT_MIN_DEPLOYMENTS
    try:
        lookback = int(raw.get("lookback_days", DEFAULT_LOOKBACK_DAYS))
    except (TypeError, ValueError):
        lookback = DEFAULT_LOOKBACK_DAYS

    return RetirementPolicy(
        assignee=assignee or DEFAULT_ASSIGNEE,
        approvers=approvers,
        label=label or DEFAULT_LABEL,
        min_monthly_deployments=max(1, min_dep),
        lookback_days=max(1, lookback),
    )


def validate_contrib_recipe_path(
    rel_path: str, repo_root: Path = REPO_ROOT
) -> Path:
    """Validate that ``rel_path`` is a real recipe directory strictly under ``contrib/``.

    Rejects path traversal, symlinks escaping ``contrib/``, ``core/`` or
    ``plugins/`` paths, and top-level language directories such as
    ``contrib/python``.
    """
    cleaned = rel_path.strip().rstrip("/")
    if not cleaned or cleaned.startswith("/") or "\\" in cleaned:
        raise ValueError(f"Invalid contrib recipe path: {rel_path!r}")

    parts = Path(cleaned).parts
    if len(parts) < 3 or parts[0] != "contrib":
        raise ValueError(
            f"Recipe path must be under contrib/<lang>/<name>, got {rel_path!r}"
        )
    if any(p in ("", ".", "..") for p in parts):
        raise ValueError(f"Path traversal rejected: {rel_path!r}")

    contrib_root = (repo_root / "contrib").resolve()
    candidate = repo_root / cleaned
    if candidate.is_symlink():
        raise ValueError(f"Symlink recipe path rejected: {rel_path!r}")
    resolved = candidate.resolve()
    try:
        resolved.relative_to(contrib_root)
    except ValueError as exc:
        raise ValueError(f"Recipe path escapes contrib/: {rel_path!r}") from exc
    if contrib_root in {resolved, resolved.parent}:
        raise ValueError(
            f"Refusing to target contrib root or language folder: {rel_path!r}"
        )
    return resolved


def find_underused_contrib_recipes(
    rows: list[telemetry.RecipeTelemetryRow],
    *,
    min_deployments: int = DEFAULT_MIN_DEPLOYMENTS,
) -> list[telemetry.RecipeTelemetryRow]:
    """Return active ``contrib/`` recipes with ``pulls_agent_engine < min_deployments``."""
    return sorted(
        [
            r
            for r in rows
            if r.root == "contrib" and r.pulls_agent_engine < min_deployments
        ],
        key=lambda r: (r.pulls_agent_engine, r.recipe_path),
    )


def load_telemetry_rows_from_json(
    path: Path,
) -> list[telemetry.RecipeTelemetryRow]:
    """Load ``RecipeTelemetryRow`` entries from a ``recipe-telemetry.json`` file."""
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, list):
        raise ValueError(f"Expected JSON list in {path}")
    rows: list[telemetry.RecipeTelemetryRow] = []
    for item in data:
        if not isinstance(item, dict):
            continue
        rows.append(
            telemetry.RecipeTelemetryRow(
                snapshot_utc=str(item.get("snapshot_utc") or ""),
                recipe_path=str(item.get("recipe_path") or ""),
                root=str(item.get("root") or ""),
                category=str(item.get("category") or ""),
                name=str(item.get("name") or ""),
                language=str(item.get("language") or ""),
                deployable=bool(item.get("deployable", False)),
                has_dockerfile=bool(item.get("has_dockerfile", False)),
                has_gccl_telemetry=bool(item.get("has_gccl_telemetry", False)),
                gccl_token_pattern=str(item.get("gccl_token_pattern") or ""),
                published_tags_count=int(item.get("published_tags_count", 0)),
                latest_build_tag=str(item.get("latest_build_tag") or ""),
                pulls_window_total=int(item.get("pulls_window_total", 0)),
                pulls_latest_tag=int(item.get("pulls_latest_tag", 0)),
                pulls_pinned_tag=int(item.get("pulls_pinned_tag", 0)),
                pulls_agent_engine=int(item.get("pulls_agent_engine", 0)),
                pulls_cloud_run=int(item.get("pulls_cloud_run", 0)),
                pulls_external=int(item.get("pulls_external", 0)),
            )
        )
    return rows


def collect_live_contrib_telemetry(
    repo_root: Path,
    *,
    project_id: str,
    lookback_days: int,
    token: str | None,
    service_account: str = telemetry.DEFAULT_SERVICE_ACCOUNT,
) -> tuple[list[telemetry.RecipeTelemetryRow], bool]:
    """Collect telemetry rows and verify Cloud Logging succeeded.

    Returns ``(rows, telemetry_ok)``. When ``telemetry_ok`` is False, callers
    must NOT open retirement issues because 0 counts could be caused by an
    auth/logging outage rather than real zero usage.
    """
    pull_map, logging_ok = telemetry.fetch_pull_counts_with_status(
        project_id,
        lookback_days,
        token,
        service_account=service_account,
    )
    if not logging_ok:
        return [], False

    timestamp = dt.datetime.now(dt.UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    recipes = telemetry.discover_recipes(repo_root)
    rows: list[telemetry.RecipeTelemetryRow] = []
    for r in recipes:
        image_key = f"{r['category']}/{r['name']}".lower()
        pulls = pull_map.get(image_key, {})
        rows.append(
            telemetry.RecipeTelemetryRow(
                snapshot_utc=timestamp,
                recipe_path=r["path"],
                root=r["root"],
                category=r["category"],
                name=r["name"],
                language=r["language"],
                deployable=r["deployable"],
                has_dockerfile=r["has_dockerfile"],
                has_gccl_telemetry=r["has_gccl_telemetry"],
                gccl_token_pattern=f"gccl/<ver>-{r['name']}-<surface>-<channel>",
                published_tags_count=0,
                latest_build_tag="",
                pulls_window_total=pulls.get("total", 0),
                pulls_latest_tag=pulls.get("latest", 0),
                pulls_pinned_tag=pulls.get("pinned", 0),
                pulls_agent_engine=pulls.get("agent_engine", 0),
                pulls_cloud_run=pulls.get("cloud_run", 0),
                pulls_external=pulls.get("external", 0),
            )
        )
    return rows, True


def render_retirement_issue(
    candidates: list[telemetry.RecipeTelemetryRow],
    *,
    assignee: str,
    min_deployments: int,
    lookback_days: int,
    snapshot_date: str | None = None,
) -> tuple[str, str]:
    """Build the ``(title, body)`` for a contrib retirement issue."""
    date_str = snapshot_date or dt.datetime.now(dt.UTC).strftime("%Y-%m-%d")
    count = len(candidates)
    noun = "recipe" if count == 1 else "recipes"
    title = (
        f"{ISSUE_TITLE_PREFIX} {count} contrib {noun} with "
        f"<{min_deployments} Agent Garden deployments ({date_str})"
    )

    recipe_paths = [r.recipe_path for r in candidates]
    marker = f"<!-- contrib-retirement:recipes={json.dumps(recipe_paths)} -->"

    lines = [
        marker,
        f"Hi @{assignee},",
        "",
        (
            f"The **contrib retirement** telemetry check found **{count}** "
            f"active `contrib/` {noun} with fewer than **{min_deployments}** "
            f"Agent Garden deployments over the last **{lookback_days} days**."
        ),
        "",
        f"| Recipe Path | Language | Agent Garden Deployments ({lookback_days}d) | Total Registry Pulls ({lookback_days}d) | Dockerfile |",
        "|---|---|---:|---:|---|",
    ]
    for r in candidates:
        lines.append(
            f"| `{r.recipe_path}` | {r.language} | "
            f"{r.pulls_agent_engine} | {r.pulls_window_total} | "
            f"{'yes' if r.has_dockerfile else 'no'} |"
        )

    lines.extend(
        [
            "",
            "### Next steps",
            (f"Reply on this issue as @{assignee} to decide how to proceed:"),
            "- **Retire all listed recipes:** reply e.g. `Yes, approve retiring these` or `LGTM, go ahead and retire`.",
            "- **Retire a subset:** name the specific recipe path(s) to retire or keep, e.g. `Retire contrib/python/foo, keep contrib/python/bar`.",
            "- **Keep all for now:** reply e.g. `No, hold off for now` (no PR will be opened).",
            "",
            (
                "Once you accept retirement, the **Contrib Retirement** "
                "workflow will automatically open a PR removing the approved "
                "recipe(s) from `contrib/`."
            ),
        ]
    )
    return title, "\n".join(lines) + "\n"


def extract_recipes_from_issue_body(body: str) -> list[str]:
    """Extract canonical ``contrib/...`` recipe paths from a retirement issue body."""
    found: list[str] = []
    match = MARKER_RE.search(body or "")
    if match:
        try:
            parsed = json.loads(match.group(1))
            if isinstance(parsed, list):
                for item in parsed:
                    if isinstance(item, str) and item.strip().startswith(
                        "contrib/"
                    ):
                        val = item.strip().strip("/")
                        if val not in found:
                            found.append(val)
        except json.JSONDecodeError:
            pass
    if found:
        return found

    # Fallback: parse Markdown table rows if the HTML marker was edited out.
    for m in TABLE_RECIPE_RE.finditer(body or ""):
        val = m.group(1).strip().strip("/")
        if val not in found:
            found.append(val)
    return found


def _strip_quoted_and_code(text: str) -> str:
    """Remove fenced code blocks and blockquote lines so quoted prompts don't trigger."""
    no_code = _FENCED_CODE_RE.sub(" ", text or "")
    lines = [
        line
        for line in no_code.splitlines()
        if not line.lstrip().startswith(">")
    ]
    return "\n".join(lines).strip()


def _find_mentioned_recipes(
    text: str, candidates: list[str]
) -> tuple[list[tuple[int, str]], list[str]]:
    """Find candidate recipes mentioned by full path or leaf name in ``text``.

    Returns ``(matches, ambiguous_leaf_names)`` where ``matches`` is a list of
    ``(char_offset, full_recipe_path)``.
    """
    lower = text.lower()
    matches: list[tuple[int, str]] = []
    matched_paths: set[str] = set()

    # 1. Exact full-path mentions first (unambiguous).
    full_spans: list[tuple[int, int]] = []
    for path in candidates:
        pat = re.compile(
            rf"(?<![a-zA-Z0-9_/-]){re.escape(path.lower())}(?![a-zA-Z0-9_/-])"
        )
        m = pat.search(lower)
        if m:
            matches.append((m.start(), path))
            full_spans.append((m.start(), m.end()))
            matched_paths.add(path)

    # 2. Leaf-name mentions (e.g. "financial-advisor"). Detect collisions!
    leaf_to_paths: dict[str, list[str]] = {}
    for path in candidates:
        leaf = path.rsplit("/", 1)[-1].lower()
        leaf_to_paths.setdefault(leaf, []).append(path)

    ambiguous: list[str] = []
    for leaf, paths in leaf_to_paths.items():
        if all(p in matched_paths for p in paths):
            continue
        pat = re.compile(
            rf"(?<![a-zA-Z0-9_/-]){re.escape(leaf)}(?![a-zA-Z0-9_/-])"
        )
        m = pat.search(lower)
        if not m:
            continue
        # Ignore if this match falls inside an already-matched full path span.
        if any(start <= m.start() < end for start, end in full_spans):
            continue
        if len(paths) > 1:
            ambiguous.append(leaf)
        else:
            only = paths[0]
            if only not in matched_paths:
                matches.append((m.start(), only))
                matched_paths.add(only)

    matches.sort(key=lambda item: item[0])
    return matches, sorted(set(ambiguous))


def parse_retirement_decision(
    comment_body: str,
    candidate_recipes: list[str],
    *,
    comment_author: str,
    approvers: tuple[str, ...] = DEFAULT_APPROVERS,
) -> RetirementDecision:
    """Interpret an issue comment from an authorized approver.

    Returns a ``RetirementDecision`` with ``status`` in
    ``{"approved", "declined", "ambiguous", "ignored"}``.
    """
    allowed = {a.strip().lower() for a in approvers if a.strip()}
    if comment_author.strip().lower() not in allowed:
        return RetirementDecision(
            status="ignored",
            reason=f"Comment author @{comment_author} is not in approvers {sorted(allowed)}.",
        )

    if not candidate_recipes:
        return RetirementDecision(
            status="ignored",
            reason="Issue contains no candidate contrib/ recipes.",
        )

    cleaned = _strip_quoted_and_code(comment_body)
    if not cleaned:
        return RetirementDecision(
            status="ignored",
            reason="Comment body is empty after stripping quotes.",
        )

    # Pure question with no declarative approval (e.g., "Should we retire these?")
    if cleaned.endswith("?") and not re.search(
        r"\b(?:yes|approve[ds]?|lgtm|agreed?|confirm(?:ed)?|go\s+ahead)\b",
        cleaned,
        re.IGNORECASE,
    ):
        return RetirementDecision(
            status="declined",
            reason="Comment is a question without an affirmative retirement decision.",
        )

    mentions, ambiguous_names = _find_mentioned_recipes(
        cleaned, candidate_recipes
    )
    if ambiguous_names:
        return RetirementDecision(
            status="ambiguous",
            ambiguous_names=tuple(ambiguous_names),
            reason=(
                "Short recipe name(s) match multiple contrib/ recipes: "
                + ", ".join(ambiguous_names)
            ),
        )

    has_approval = bool(_APPROVAL_RE.search(cleaned))
    has_negated_approval = bool(_NEGATED_APPROVAL_RE.search(cleaned))
    has_rejection = bool(_REJECTION_RE.search(cleaned))

    # Case 1: Specific recipes mentioned — classify each by nearby clause.
    if mentions:
        approved: list[str] = []
        excluded: list[str] = []
        # Split into clauses on sentence boundaries, commas, semicolons, newlines, or "but".
        clauses = re.split(r"[\n.;,]+|\bbut\b", cleaned, flags=re.IGNORECASE)
        for clause in clauses:
            c_mentions, _ = _find_mentioned_recipes(clause, candidate_recipes)
            if not c_mentions:
                continue
            c_excl = bool(
                _EXCEPT_RE.search(clause) or _NEGATED_APPROVAL_RE.search(clause)
            )
            c_appr = bool(_APPROVAL_RE.search(clause)) and not bool(
                _NEGATED_APPROVAL_RE.search(clause)
            )
            # If a single clause has both an approval verb and an exclusion verb
            # (e.g. "approve all except contrib/python/foo"), check whether the
            # exclusion keyword precedes the recipe mention.
            for pos, recipe in c_mentions:
                before = clause[:pos]
                last_excl = None
                for em in _EXCEPT_RE.finditer(before):
                    last_excl = em.start()
                last_appr = None
                for am in _APPROVAL_RE.finditer(before):
                    last_appr = am.start()
                if last_excl is not None and (
                    last_appr is None or last_excl > last_appr
                ):
                    if recipe not in excluded:
                        excluded.append(recipe)
                elif c_appr or (has_approval and not c_excl):
                    if recipe not in approved:
                        approved.append(recipe)
                elif c_excl:
                    if recipe not in excluded:
                        excluded.append(recipe)

        # Handle "approve all except X" / "yes, keep X" pattern:
        # blanket approval + only exclusions named -> retire everything else.
        if (
            not approved
            and excluded
            and has_approval
            and not has_negated_approval
            and re.search(
                r"\b(?:all|others?|rest|except|everything\s+else)\b",
                cleaned,
                re.IGNORECASE,
            )
        ):
            approved = [r for r in candidate_recipes if r not in excluded]

        approved = [r for r in approved if r not in excluded]
        if approved:
            return RetirementDecision(
                status="approved",
                approved_recipes=tuple(approved),
                excluded_recipes=tuple(excluded),
                reason="Approver accepted retirement for specific contrib/ recipe(s).",
            )
        return RetirementDecision(
            status="declined",
            excluded_recipes=tuple(excluded),
            reason="Approver did not accept retiring any mentioned recipe.",
        )

    # Case 2: No specific recipe named -> blanket decision.
    if has_negated_approval or has_rejection:
        return RetirementDecision(
            status="declined",
            reason="Approver declined or deferred retirement.",
        )
    if has_approval:
        return RetirementDecision(
            status="approved",
            approved_recipes=tuple(candidate_recipes),
            reason="Approver accepted retiring all listed contrib/ recipes.",
        )
    return RetirementDecision(
        status="declined",
        reason="Comment did not contain a clear retirement approval.",
    )


def _run_cmd(
    args: list[str],
    *,
    cwd: Path = REPO_ROOT,
    check: bool = False,
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        args,
        cwd=cwd,
        capture_output=True,
        text=True,
        check=check,
    )


def list_open_retirement_issues(
    label: str, *, cwd: Path = REPO_ROOT
) -> list[dict[str, Any]]:
    """Return open GitHub issues carrying ``label``."""
    proc = _run_cmd(
        [
            "gh",
            "issue",
            "list",
            "--state",
            "open",
            "--label",
            label,
            "--limit",
            "100",
            "--json",
            "number,title,body,url",
        ],
        cwd=cwd,
    )
    if proc.returncode != 0:
        print(
            f"warning: gh issue list failed (exit {proc.returncode}): {proc.stderr.strip()}",
            file=sys.stderr,
        )
        return []
    try:
        data = json.loads(proc.stdout or "[]")
        return data if isinstance(data, list) else []
    except json.JSONDecodeError:
        return []


def list_open_retirement_pr_branches(*, cwd: Path = REPO_ROOT) -> set[str]:
    """Return head branch names of open ``retire/*`` pull requests."""
    proc = _run_cmd(
        [
            "gh",
            "pr",
            "list",
            "--state",
            "open",
            "--limit",
            "200",
            "--json",
            "headRefName",
        ],
        cwd=cwd,
    )
    if proc.returncode != 0:
        return set()
    try:
        data = json.loads(proc.stdout or "[]")
    except json.JSONDecodeError:
        return set()
    return {
        str(item.get("headRefName") or "")
        for item in data
        if isinstance(item, dict)
        and str(item.get("headRefName") or "").startswith("retire/")
    }


def ensure_label_exists(label: str, *, cwd: Path = REPO_ROOT) -> None:
    """Create ``label`` on the repository if it does not exist yet."""
    _run_cmd(
        [
            "gh",
            "label",
            "create",
            label,
            "--color",
            DEFAULT_LABEL_COLOR,
            "--description",
            DEFAULT_LABEL_DESC,
            "--force",
        ],
        cwd=cwd,
    )


def retirement_branch_name(recipe_rel_path: str) -> str:
    return f"retire/{recipe_rel_path.strip('/')}"


def create_retirement_pr(
    recipe_rel_path: str,
    *,
    issue_number: int,
    approver: str,
    close_issue: bool,
    assignee: str,
    repo_root: Path = REPO_ROOT,
    dry_run: bool = False,
) -> tuple[str, str]:
    """Delete ``recipe_rel_path`` on a new branch and open a PR targeting ``main``.

    Returns ``(status, detail)`` where ``status`` is one of
    ``"created"``, ``"dry_run"``, ``"already_open"``, ``"missing"``, or ``"error"``.
    """
    resolved = validate_contrib_recipe_path(recipe_rel_path, repo_root)
    if not resolved.is_dir():
        return (
            "missing",
            f"{recipe_rel_path} no longer exists on {BASE_BRANCH}.",
        )

    branch = retirement_branch_name(recipe_rel_path)
    open_branches = list_open_retirement_pr_branches(cwd=repo_root)
    if branch in open_branches:
        return "already_open", f"Open PR already exists for branch {branch}."

    pr_title = f"Retire contrib recipe: {recipe_rel_path}"
    link_kw = "Closes" if close_issue else "Refs"
    pr_body = (
        f"## Contrib Recipe Retirement\n\n"
        f"Removes `{recipe_rel_path}` from `contrib/` following low Agent Garden "
        f"deployment usage and retirement approval by @{approver}.\n\n"
        f"{link_kw} #{issue_number}\n"
    )

    if dry_run:
        return (
            "dry_run",
            f"Would create branch {branch} and open PR: {pr_title}",
        )

    # Remember current ref so we can restore cleanly between multiple recipes.
    orig_ref = _run_cmd(
        ["git", "rev-parse", "--abbrev-ref", "HEAD"], cwd=repo_root
    ).stdout.strip()

    try:
        # Ensure we branch cleanly from the latest base branch.
        fetch_res = _run_cmd(
            ["git", "fetch", "origin", BASE_BRANCH], cwd=repo_root
        )
        base_ref = (
            f"origin/{BASE_BRANCH}"
            if fetch_res.returncode == 0
            else BASE_BRANCH
        )
        co_res = _run_cmd(
            ["git", "checkout", "-B", branch, base_ref], cwd=repo_root
        )
        if co_res.returncode != 0:
            return "error", f"git checkout failed: {co_res.stderr.strip()}"

        rm_res = _run_cmd(
            ["git", "rm", "-rf", "--", recipe_rel_path], cwd=repo_root
        )
        if rm_res.returncode != 0:
            return "error", f"git rm failed: {rm_res.stderr.strip()}"

        commit_res = _run_cmd(
            [
                "git",
                "-c",
                f"user.name={BOT_NAME}",
                "-c",
                f"user.email={BOT_EMAIL}",
                "commit",
                "-m",
                f"chore(contrib): retire unused recipe {recipe_rel_path}",
            ],
            cwd=repo_root,
        )
        if commit_res.returncode != 0:
            return "error", f"git commit failed: {commit_res.stderr.strip()}"

        push_res = _run_cmd(
            ["git", "push", "--force-with-lease", "-u", "origin", branch],
            cwd=repo_root,
        )
        if push_res.returncode != 0:
            return "error", f"git push failed: {push_res.stderr.strip()}"

        pr_cmd = [
            "gh",
            "pr",
            "create",
            "--base",
            BASE_BRANCH,
            "--head",
            branch,
            "--title",
            pr_title,
            "--body",
            pr_body,
        ]
        if assignee:
            pr_cmd.extend(["--assignee", assignee])
        pr_res = _run_cmd(pr_cmd, cwd=repo_root)
        if pr_res.returncode != 0:
            return "error", f"gh pr create failed: {pr_res.stderr.strip()}"
        return "created", pr_res.stdout.strip() or branch
    finally:
        if orig_ref and orig_ref != "HEAD":
            _run_cmd(["git", "checkout", orig_ref], cwd=repo_root)


def post_issue_comment(
    issue_number: int, body: str, *, cwd: Path = REPO_ROOT
) -> bool:
    """Post a status comment on ``issue_number``."""
    proc = _run_cmd(
        ["gh", "issue", "comment", str(issue_number), "--body", body],
        cwd=cwd,
    )
    if proc.returncode != 0:
        print(
            f"warning: failed to comment on issue #{issue_number}: {proc.stderr.strip()}",
            file=sys.stderr,
        )
        return False
    return True


def run_scan(args: argparse.Namespace) -> int:
    """Execute the ``scan`` subcommand."""
    policy = load_retirement_policy(Path(args.policy_path))
    min_dep = (
        args.min_deployments
        if args.min_deployments is not None
        else policy.min_monthly_deployments
    )
    lookback = (
        args.lookback_days
        if args.lookback_days is not None
        else policy.lookback_days
    )
    assignee = args.assignee or policy.assignee
    label = args.label or policy.label
    repo_root = Path(args.repo_root)

    if args.telemetry_json:
        rows = load_telemetry_rows_from_json(Path(args.telemetry_json))
        telemetry_ok = True
    else:
        token = (args.access_token or "").strip() or None
        rows, telemetry_ok = collect_live_contrib_telemetry(
            repo_root,
            project_id=args.project_id,
            lookback_days=lookback,
            token=token,
            service_account=args.service_account,
        )

    if not telemetry_ok:
        print(
            "error: Agent Garden telemetry could not be queried from Cloud Logging; "
            "refusing to open contrib retirement issues on incomplete data.",
            file=sys.stderr,
        )
        return 1

    underused = find_underused_contrib_recipes(rows, min_deployments=min_dep)
    if not underused:
        print(
            f"All active contrib/ recipes have >= {min_dep} Agent Garden "
            f"deployments in the last {lookback} days."
        )
        return 0

    open_issues = list_open_retirement_issues(label, cwd=repo_root)
    already_tracked: set[str] = set()
    for issue in open_issues:
        already_tracked.update(
            extract_recipes_from_issue_body(str(issue.get("body") or ""))
        )

    open_pr_branches = list_open_retirement_pr_branches(cwd=repo_root)
    new_candidates = [
        r
        for r in underused
        if r.recipe_path not in already_tracked
        and retirement_branch_name(r.recipe_path) not in open_pr_branches
    ]

    if not new_candidates:
        print(
            f"Found {len(underused)} under-used contrib/ recipe(s), all "
            "already tracked by an open retirement issue or PR."
        )
        return 0

    title, body = render_retirement_issue(
        new_candidates,
        assignee=assignee,
        min_deployments=min_dep,
        lookback_days=lookback,
    )

    if args.out_md:
        Path(args.out_md).write_text(f"# {title}\n\n{body}", encoding="utf-8")

    if args.dry_run:
        print(f"[DRY RUN] Would create issue assigned to @{assignee}: {title}")
        print(body)
        return 0

    ensure_label_exists(label, cwd=repo_root)
    create_cmd = [
        "gh",
        "issue",
        "create",
        "--title",
        title,
        "--body",
        body,
        "--label",
        label,
    ]
    if assignee:
        create_cmd.extend(["--assignee", assignee])
    proc = _run_cmd(create_cmd, cwd=repo_root)
    if proc.returncode != 0:
        print(
            f"error: gh issue create failed: {proc.stderr.strip()}",
            file=sys.stderr,
        )
        return 1
    print(f"Created contrib retirement issue: {proc.stdout.strip()}")
    return 0


def _fetch_issue_and_comment(
    issue_number: int,
    comment_id: int | None,
    *,
    cwd: Path = REPO_ROOT,
) -> tuple[dict[str, Any], dict[str, Any] | None]:
    """Fetch issue details and target comment via ``gh``."""
    issue_proc = _run_cmd(
        [
            "gh",
            "issue",
            "view",
            str(issue_number),
            "--json",
            "number,state,title,body,labels,comments",
        ],
        cwd=cwd,
    )
    if issue_proc.returncode != 0:
        raise RuntimeError(
            f"gh issue view #{issue_number} failed: {issue_proc.stderr.strip()}"
        )
    issue = json.loads(issue_proc.stdout)

    if comment_id is not None:
        c_proc = _run_cmd(
            [
                "gh",
                "api",
                f"repos/{{owner}}/{{repo}}/issues/comments/{comment_id}",
            ],
            cwd=cwd,
        )
        if c_proc.returncode != 0:
            raise RuntimeError(
                f"gh api comment {comment_id} failed: {c_proc.stderr.strip()}"
            )
        raw_c = json.loads(c_proc.stdout)
        return issue, {
            "author": str((raw_c.get("user") or {}).get("login") or ""),
            "body": str(raw_c.get("body") or ""),
        }

    comments = issue.get("comments") or []
    if not comments:
        return issue, None
    last = comments[-1]
    return issue, {
        "author": str((last.get("author") or {}).get("login") or ""),
        "body": str(last.get("body") or ""),
    }


def run_handle_comment(args: argparse.Namespace) -> int:
    """Execute the ``handle-comment`` subcommand."""
    policy = load_retirement_policy(Path(args.policy_path))
    label = args.label or policy.label
    assignee = args.assignee or policy.assignee
    repo_root = Path(args.repo_root)

    if args.issue_body is not None and args.comment_body is not None:
        issue = {
            "number": args.issue_number,
            "state": "OPEN",
            "title": ISSUE_TITLE_PREFIX,
            "body": args.issue_body,
            "labels": [{"name": label}],
        }
        comment = {
            "author": args.comment_author or "",
            "body": args.comment_body,
        }
    else:
        issue, comment = _fetch_issue_and_comment(
            args.issue_number, args.comment_id, cwd=repo_root
        )

    if str(issue.get("state") or "").upper() != "OPEN":
        print(f"Issue #{args.issue_number} is not open; skipping.")
        return 0

    issue_labels = {
        str(lbl.get("name") or "").lower()
        for lbl in (issue.get("labels") or [])
        if isinstance(lbl, dict)
    }
    if label.lower() not in issue_labels and ISSUE_TITLE_PREFIX not in str(
        issue.get("title") or ""
    ):
        print(
            f"Issue #{args.issue_number} is not a contrib retirement issue; skipping."
        )
        return 0

    if not comment:
        print(f"Issue #{args.issue_number} has no comments to process.")
        return 0

    candidates = extract_recipes_from_issue_body(str(issue.get("body") or ""))
    decision = parse_retirement_decision(
        comment["body"],
        candidates,
        comment_author=comment["author"],
        approvers=policy.approvers,
    )
    print(
        f"Decision for issue #{args.issue_number}: {decision.status} — {decision.reason}"
    )

    if decision.status in ("ignored", "declined"):
        return 0

    if decision.status == "ambiguous":
        msg = (
            f"@{comment['author']} The recipe name(s) "
            f"{', '.join(f'`{n}`' for n in decision.ambiguous_names)} match "
            "multiple `contrib/` recipes on this issue. Please reply with the "
            "full `contrib/<language>/<name>` path(s) you want to retire."
        )
        if args.dry_run:
            print(f"[DRY RUN] Would post clarification: {msg}")
        else:
            post_issue_comment(args.issue_number, msg, cwd=repo_root)
        return 0

    results: list[tuple[str, str, str]] = []
    close_on_single = (
        len(decision.approved_recipes) == 1
        and len(candidates) == 1
        and decision.approved_recipes[0] == candidates[0]
    )
    had_error = False
    for recipe in decision.approved_recipes:
        try:
            status, detail = create_retirement_pr(
                recipe,
                issue_number=args.issue_number,
                approver=comment["author"],
                close_issue=close_on_single,
                assignee=assignee,
                repo_root=repo_root,
                dry_run=args.dry_run,
            )
        except ValueError as exc:
            status, detail = "error", str(exc)
        if status == "error":
            had_error = True
        results.append((recipe, status, detail))

    summary_lines = ["### Contrib Retirement PR Summary", ""]
    for recipe, status, detail in results:
        summary_lines.append(f"- `{recipe}`: **{status}** — {detail}")
    if decision.excluded_recipes:
        summary_lines.append("")
        summary_lines.append(
            "Kept (not retired): "
            + ", ".join(f"`{r}`" for r in decision.excluded_recipes)
        )
    summary_text = "\n".join(summary_lines)
    print(summary_text)

    if not args.dry_run and results:
        post_issue_comment(args.issue_number, summary_text, cwd=repo_root)

    return 1 if had_error else 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--policy-path",
        default=str(POLICY_PATH),
        help="Path to .github/policy.yml.",
    )
    parser.add_argument(
        "--repo-root",
        default=str(REPO_ROOT),
        help="Repository root directory.",
    )
    sub = parser.add_subparsers(dest="command", required=True)

    scan_p = sub.add_parser(
        "scan",
        help="Find contrib/ recipes with <N Agent Garden deployments and open an issue.",
    )
    scan_p.add_argument(
        "--telemetry-json",
        help="Path to pre-collected recipe-telemetry.json snapshot.",
    )
    scan_p.add_argument(
        "--project-id",
        default=telemetry.DEFAULT_GCP_PROJECT,
        help="GCP project hosting Artifact Registry Cloud Logging.",
    )
    scan_p.add_argument(
        "--service-account",
        default=telemetry.DEFAULT_SERVICE_ACCOUNT,
        help="CI service account excluded from pull counts.",
    )
    scan_p.add_argument(
        "--access-token",
        default=os.environ.get("GCP_ACCESS_TOKEN", ""),
        help="OAuth2 access token with cloud-platform.read-only scope.",
    )
    scan_p.add_argument(
        "--min-deployments",
        type=int,
        default=None,
        help="Minimum monthly Agent Garden deployments (defaults to policy.yml).",
    )
    scan_p.add_argument(
        "--lookback-days",
        type=int,
        default=None,
        help="Lookback window in days (defaults to policy.yml).",
    )
    scan_p.add_argument(
        "--assignee", default="", help="Override issue assignee."
    )
    scan_p.add_argument("--label", default="", help="Override issue label.")
    scan_p.add_argument(
        "--out-md", help="Optional path to write Markdown summary."
    )
    scan_p.add_argument("--dry-run", action="store_true")

    hc_p = sub.add_parser(
        "handle-comment",
        help="Parse an approver's reply on a retirement issue and open removal PR(s).",
    )
    hc_p.add_argument("--issue-number", type=int, required=True)
    hc_p.add_argument("--comment-id", type=int, default=None)
    hc_p.add_argument("--comment-author", default=None)
    hc_p.add_argument("--comment-body", default=None)
    hc_p.add_argument("--issue-body", default=None)
    hc_p.add_argument("--assignee", default="", help="Override PR assignee.")
    hc_p.add_argument("--label", default="", help="Override retirement label.")
    hc_p.add_argument("--dry-run", action="store_true")

    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    if args.command == "scan":
        return run_scan(args)
    if args.command == "handle-comment":
        return run_handle_comment(args)
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
