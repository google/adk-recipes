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
"""
Hold review requests until a pull request is ready for review.

"Ready" means no failing checks. Unresolved review threads, from bots or
humans, never hold a review. Configured in .github/review-gate-config.yml.
Invoked by
.github/workflows/review-gate.yml, either for one PR (a review was just
requested) or as a sweep over every open PR (on a schedule).

What it does
------------
For each PR it decides one of:

  bounce   A reviewer is requested but the PR is not ready. Remove the
           requested reviewers, remember who they were, label the PR, and
           post (or update) one comment listing what is wrong.
  release  The PR was bounced and is now ready. Re-request the remembered
           reviewers, drop the label, and update the comment.
  update   Still bounced, but the list of problems changed. Edit the comment.
  none     Anything else, including checks that are still running.

Running checks never cause a bounce. People request a review seconds after
pushing; bouncing on "not finished yet" would bounce nearly everyone.

State
-----
The gate's own PR comment is the source of truth. A hidden marker at the top
carries the reviewers it removed, so a release knows whom to put back. The
label only exists so humans can filter on it. Only a marker written by the
gate's own account (`GATE_LOGIN`) is trusted; anyone can paste
a marker into a comment.

Usage
-----
GITHUB_REPOSITORY must name the repository (Actions sets it; set it by hand
for a local run).

  python .github/scripts/review_gate.py --pr 123
  python .github/scripts/review_gate.py --sweep
  python .github/scripts/review_gate.py --sweep --dry-run

Requires: `gh` on PATH, GITHUB_TOKEN in the environment, PyYAML.
"""

from __future__ import annotations

import argparse
import fnmatch
import json
import os
import re
import subprocess
import sys
import time
from dataclasses import dataclass, field
from pathlib import Path
from urllib.parse import quote

import yaml

CONFIG_PATH = Path(__file__).resolve().parents[1] / "review-gate-config.yml"

# Assigned by main() from GITHUB_REPOSITORY, which is required: this script
# writes to pull requests, so a run must name its target rather than fall
# back to one.
REPO = ""

# The account GITHUB_TOKEN posts as. Only markers written by it are trusted,
# since anyone can paste a marker into a comment. A constant rather than
# config: GitHub fixes this identity, and the check that decides whose state
# the gate trusts should not be something a config edit can change.
GATE_LOGIN = "github-actions[bot]"

MARKER_RE = re.compile(r"<!-- review-gate (\{.*?\}) -->")

FAILED_CONCLUSIONS = {
    "FAILURE",
    "TIMED_OUT",
    "STARTUP_FAILURE",
    "ACTION_REQUIRED",
}
FAILED_STATES = {"FAILURE", "ERROR"}
PENDING_STATES = {"PENDING", "EXPECTED"}
PR_WORKFLOW_EVENTS = {"pull_request", "pull_request_target"}
_MAX_WORKFLOW_RUN_PAGES = 5

# Sorts after every ISO-8601 timestamp.
NOT_STARTED = "~"

# Team reviewers are deliberately absent: the GraphQL `Team.slug` field needs
# `read:org`, which GITHUB_TOKEN never has, and asking for it fails the whole
# query. Requested reviewers are read over REST instead, which returns team
# slugs without that scope. Only the count is needed here.
#
# `first: 100` on contexts is the connection maximum. A PR past that limit is
# evaluated on what fits, which can only let a review through that should
# have been held — the harmless direction.
PR_FIELDS = """
  number
  state
  isDraft
  labels(first: 50) { nodes { name } }
  reviewRequests { totalCount }
  commits(last: 1) {
    nodes {
      commit {
        oid
        statusCheckRollup {
          contexts(first: 100) {
            nodes {
              __typename
              ... on CheckRun {
                name
                status
                conclusion
                detailsUrl
                startedAt
                checkSuite { workflowRun { workflow { name } } }
              }
              ... on StatusContext {
                context
                state
                targetUrl
                createdAt
              }
            }
          }
        }
      }
    }
  }
"""

ONE_PR_QUERY = (
    """
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {"""
    + PR_FIELDS
    + """
    }
  }
}
"""
)

# Pagination is done by hand rather than with `gh api graphql --paginate`,
# which follows the FIRST pageInfo it finds. The nested connections above
# would make that ambiguous.
OPEN_PRS_QUERY = (
    """
query($owner: String!, $name: String!, $cursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: OPEN, first: 20, after: $cursor) {
      pageInfo { hasNextPage endCursor }
      nodes {"""
    + PR_FIELDS
    + """
      }
    }
  }
}
"""
)


class GhError(RuntimeError):
    """A `gh` invocation failed."""


@dataclass(frozen=True)
class Config:
    label: str
    ignored_workflows: tuple[str, ...]


@dataclass(frozen=True)
class Check:
    name: str
    url: str | None


@dataclass
class Reviewers:
    users: list[str] = field(default_factory=list)
    teams: list[str] = field(default_factory=list)

    def __bool__(self) -> bool:
        return bool(self.users or self.teams)

    def merged(self, other: Reviewers) -> Reviewers:
        return Reviewers(
            users=sorted(set(self.users) | set(other.users)),
            teams=sorted(set(self.teams) | set(other.teams)),
        )

    def without(self, other: Reviewers) -> Reviewers:
        excluded_users = set(other.users)
        excluded_teams = set(other.teams)
        return Reviewers(
            users=[u for u in self.users if u not in excluded_users],
            teams=[t for t in self.teams if t not in excluded_teams],
        )


@dataclass(frozen=True)
class Readiness:
    failing: list[Check]
    pending: bool
    awaiting_approval: list[Check] = field(default_factory=list)

    @property
    def blocked(self) -> bool:
        return bool(self.failing or self.awaiting_approval)


@dataclass
class GateComment:
    comment_id: int
    body: str
    state: str
    stored: Reviewers
    pinned: Reviewers = field(default_factory=Reviewers)


@dataclass(frozen=True)
class Decision:
    action: str  # bounce | release | update | none
    reason: str


# ---------------------------------------------------------------------------
# Pure logic. Everything below up to the API section is unit-tested.
# ---------------------------------------------------------------------------


def load_config(path: Path = CONFIG_PATH) -> Config:
    with open(path, "rb") as f:
        section = yaml.safe_load(f)
    return Config(
        label=section["label"],
        ignored_workflows=tuple(section.get("ignored_workflows") or ()),
    )


def evaluate_checks(
    contexts: list[dict], cfg: Config
) -> tuple[list[Check], bool]:
    """Return (failing checks, whether any check is still running).

    A re-run leaves the earlier attempt in the rollup, so each check is
    reduced to its most recent run first. Otherwise a failure that was fixed
    by re-running would keep the PR bounced forever.
    """
    latest: dict[tuple[str, str], dict] = {}
    for ctx in contexts:
        if ctx.get("__typename") == "CheckRun":
            workflow = (
                ((ctx.get("checkSuite") or {}).get("workflowRun") or {}).get(
                    "workflow"
                )
                or {}
            ).get("name") or ""
            if any(fnmatch.fnmatch(workflow, p) for p in cfg.ignored_workflows):
                continue
            key = (workflow, ctx.get("name") or "")
            # A queued re-run has not started yet, so it has no timestamp. It
            # is still the newest attempt and must supersede the one it
            # re-runs, or a failure already being retried would bounce.
            stamp = ctx.get("startedAt") or NOT_STARTED
        elif ctx.get("__typename") == "StatusContext":
            key = ("", ctx.get("context") or "")
            stamp = ctx.get("createdAt") or ""
        else:
            continue
        previous = latest.get(key)
        if previous is None or stamp >= previous["_stamp"]:
            latest[key] = {**ctx, "_stamp": stamp}

    failing: list[Check] = []
    pending = False
    for (workflow, name), ctx in sorted(latest.items()):
        label = f"{workflow} / {name}" if workflow else name
        if ctx["__typename"] == "CheckRun":
            if ctx.get("status") != "COMPLETED":
                pending = True
            elif ctx.get("conclusion") in FAILED_CONCLUSIONS:
                failing.append(Check(label, ctx.get("detailsUrl")))
        elif ctx.get("state") in PENDING_STATES:
            pending = True
        elif ctx.get("state") in FAILED_STATES:
            failing.append(Check(label, ctx.get("targetUrl")))
    failing.sort(key=lambda c: c.name)
    return failing, pending


def head_sha(pr: dict) -> str | None:
    commits = (pr.get("commits") or {}).get("nodes") or []
    if not commits:
        return None
    oid = (commits[0].get("commit") or {}).get("oid")
    return oid if isinstance(oid, str) and oid else None


def evaluate_workflow_runs(
    workflow_runs: list[dict], cfg: Config
) -> tuple[list[Check], bool]:
    """Return (runs awaiting approval, whether any PR workflow is running).

    GitHub omits unapproved fork-PR workflow runs (`action_required`) from
    GraphQL `statusCheckRollup`, so `evaluate_checks` alone never sees them.
    Inspecting REST `actions/runs?head_sha=<sha>` closes that gap.

    Each workflow is reduced to its latest run on this commit first, so an
    earlier `action_required` run that was later approved or re-run does not
    keep the PR blocked forever.
    """
    latest: dict[tuple[str, str], dict] = {}
    for run in workflow_runs:
        event = (run.get("event") or "").lower()
        if event not in PR_WORKFLOW_EVENTS:
            continue
        name = run.get("name") or ""
        if any(fnmatch.fnmatch(name, p) for p in cfg.ignored_workflows):
            continue
        workflow_id = run.get("workflow_id")
        key = (
            event,
            str(workflow_id) if workflow_id is not None else name,
        )
        order = (
            run.get("created_at") or "",
            int(run.get("run_attempt") or 0),
            run.get("updated_at") or "",
            int(run.get("id") or 0),
        )
        previous = latest.get(key)
        if previous is None or order >= previous["_order"]:
            latest[key] = {**run, "_order": order}

    awaiting_approval: list[Check] = []
    pending = False
    for run in latest.values():
        status = (run.get("status") or "").lower()
        conclusion = (run.get("conclusion") or "").lower()
        if status == "action_required" or (
            status == "completed" and conclusion == "action_required"
        ):
            name = run.get("name") or str(run.get("workflow_id") or "workflow")
            awaiting_approval.append(Check(name, run.get("html_url")))
        elif status != "completed":
            pending = True
    awaiting_approval.sort(key=lambda c: c.name)
    return awaiting_approval, pending


def readiness(
    pr: dict, cfg: Config, workflow_runs: list[dict] | None = None
) -> Readiness:
    commits = (pr.get("commits") or {}).get("nodes") or []
    rollup = (
        commits[0]["commit"].get("statusCheckRollup") if commits else None
    ) or {}
    contexts = (rollup.get("contexts") or {}).get("nodes") or []
    failing, checks_pending = evaluate_checks(contexts, cfg)
    awaiting_approval, runs_pending = evaluate_workflow_runs(
        workflow_runs or [], cfg
    )
    if failing and awaiting_approval:
        failing_names = {c.name for c in failing}
        awaiting_approval = [
            c
            for c in awaiting_approval
            if c.name not in failing_names
            and not any(n.startswith(f"{c.name} / ") for n in failing_names)
        ]
    return Readiness(
        failing,
        checks_pending or runs_pending,
        awaiting_approval,
    )


def decide(
    ready: Readiness,
    has_requests: bool,
    gate: GateComment | None,
) -> Decision:
    bounced = gate is not None and gate.state == "blocked"
    if ready.blocked:
        if has_requests:
            return Decision(
                "bounce", "review requested on a PR that is not ready"
            )
        if bounced:
            return Decision("update", "still not ready")
        return Decision("none", "not ready, but nobody is requested")
    if ready.pending:
        # A bounced PR stays bounced while its fix is still being checked.
        return Decision("none", "checks still running")
    if bounced:
        return Decision("release", "ready for review")
    return Decision("none", "ready, nothing to do")


def parse_marker(body: str) -> tuple[str, Reviewers, Reviewers] | None:
    match = MARKER_RE.search(body)
    if not match:
        return None
    try:
        data = json.loads(match.group(1))
    except json.JSONDecodeError:
        return None
    stored = Reviewers(
        users=list(data.get("users") or []),
        teams=list(data.get("teams") or []),
    )
    pinned = Reviewers(
        users=list(data.get("pinned_users") or []),
        teams=list(data.get("pinned_teams") or []),
    )
    return data.get("state", ""), stored, pinned


def marker(
    state: str, reviewers: Reviewers, pinned: Reviewers | None = None
) -> str:
    data: dict[str, object] = {
        "state": state,
        "users": reviewers.users,
        "teams": reviewers.teams,
    }
    if pinned:
        data["pinned_users"] = pinned.users
        data["pinned_teams"] = pinned.teams
    return f"<!-- review-gate {json.dumps(data, sort_keys=True)} -->"


def _names(reviewers: Reviewers) -> str:
    # Backticks, not @-mentions: mentioning the reviewers here would notify
    # them about the very PR they were just taken off.
    names = [f"`{u}`" for u in reviewers.users]
    names += [f"`{t}` (team)" for t in reviewers.teams]
    return ", ".join(names)


def blocked_body(
    ready: Readiness,
    stored: Reviewers,
    label: str,
    pinned: Reviewers | None = None,
) -> str:
    lines = [
        marker("blocked", stored, pinned),
        "**This pull request isn't ready for review yet.**",
        "",
    ]
    if stored:
        lines += [
            f"I removed the review request for {_names(stored)} until the "
            "items below are resolved.",
            "",
        ]
    if pinned:
        lines += [
            f"Protected/CODEOWNER review requests ({_names(pinned)}) stay "
            f"attached on GitHub, so the `{label}` label is holding this PR "
            "until the items below are resolved.",
            "",
        ]
    if ready.failing:
        lines.append(f"**Failing checks ({len(ready.failing)})**")
        for check in ready.failing:
            lines.append(
                f"- [{check.name}]({check.url})"
                if check.url
                else f"- {check.name}"
            )
        lines.append("")
    if ready.awaiting_approval:
        lines.append(
            f"**Workflows awaiting maintainer approval "
            f"({len(ready.awaiting_approval)})**"
        )
        for check in ready.awaiting_approval:
            lines.append(
                f"- [{check.name}]({check.url})"
                if check.url
                else f"- {check.name}"
            )
        lines.append("")
    if stored:
        footer_action = (
            "Once everything is green I will re-request the review "
            "automatically"
        )
    else:
        footer_action = (
            f"Once everything is green I will remove the `{label}` label "
            "automatically"
        )
    if ready.failing and ready.awaiting_approval:
        lead = (
            "Fix the failing checks and wait for a maintainer to approve the "
            "pending workflow runs."
        )
    elif ready.awaiting_approval:
        lead = (
            "A maintainer needs to approve the waiting workflow runs before "
            "CI can finish."
        )
    else:
        lead = "Fix the failing checks."
    no_ping = (
        ", so there is no need to ping anyone"
        if not ready.awaiting_approval
        else ""
    )
    lines += [
        f"{lead} {footer_action}{no_ping}. This is re-checked every 15 minutes.",
        "",
        f"<sub>Applied by the review gate "
        f"(`.github/review-gate-config.yml`); the `{label}` label is removed "
        "on release."
        "</sub>",
    ]
    return "\n".join(lines)


def released_body(requested: Reviewers, failed: Reviewers) -> str:
    lines = [
        marker("released", Reviewers()),
        "**Ready for review.** All checks pass.",
    ]
    if requested:
        lines += ["", f"Re-requested review from {_names(requested)}."]
    if failed:
        lines += [
            "",
            f"Could not re-request {_names(failed)}; please add them back by "
            "hand.",
        ]
    return "\n".join(lines)


# ---------------------------------------------------------------------------
# API.
# ---------------------------------------------------------------------------


def gh(*args: str, stdin: str | None = None) -> str:
    result = subprocess.run(
        ["gh", *args],
        input=stdin,
        capture_output=True,
        text=True,
        check=False,
    )
    if result.returncode != 0:
        raise GhError(
            f"gh {' '.join(args)} failed ({result.returncode}): "
            f"{result.stderr.strip()}"
        )
    return result.stdout


def graphql(query: str, **variables: str | int | None) -> dict:
    args = ["api", "graphql", "-f", f"query={query}"]
    for key, value in variables.items():
        if value is None:
            continue
        flag = "-F" if isinstance(value, int) else "-f"
        args += [flag, f"{key}={value}"]
    return json.loads(gh(*args))["data"]


_TRANSIENT_MARKERS = (
    "unexpected end of JSON input",
    "HTTP 502",
    "HTTP 503",
    "HTTP 504",
    "TLS handshake timeout",
    "connection reset",
)
_RETRY_ATTEMPTS = 3
_RETRY_DELAY_SECONDS = 2.0


def rest_json(method: str, path: str, payload: dict | None = None) -> object:
    args = ["api", "-X", method, path]
    if payload is not None:
        args += ["--input", "-"]
    body = json.dumps(payload) if payload is not None else None
    max_attempts = (
        _RETRY_ATTEMPTS if method in ("GET", "DELETE", "PATCH") else 1
    )
    attempt = 0
    while True:
        attempt += 1
        try:
            out = gh(*args, stdin=body)
            return json.loads(out) if out.strip() else None
        except json.JSONDecodeError as exc:
            if attempt >= max_attempts:
                raise GhError(
                    f"invalid JSON from gh {' '.join(args)}: {exc}"
                ) from exc
            time.sleep(_RETRY_DELAY_SECONDS)
        except GhError as exc:
            is_transient = any(m in str(exc) for m in _TRANSIENT_MARKERS)
            if not is_transient or attempt >= max_attempts:
                raise
            time.sleep(_RETRY_DELAY_SECONDS)


def fetch_pr(number: int) -> dict:
    owner, name = REPO.split("/")
    data = graphql(ONE_PR_QUERY, owner=owner, name=name, number=number)
    return data["repository"]["pullRequest"]


def fetch_open_prs() -> list[dict]:
    owner, name = REPO.split("/")
    prs: list[dict] = []
    cursor: str | None = None
    while True:
        data = graphql(OPEN_PRS_QUERY, owner=owner, name=name, cursor=cursor)
        page = data["repository"]["pullRequests"]
        prs.extend(page["nodes"])
        if not page["pageInfo"]["hasNextPage"]:
            return prs
        cursor = page["pageInfo"]["endCursor"]


def reviewers_path(number: int) -> str:
    return f"repos/{REPO}/pulls/{number}/requested_reviewers"


def fetch_requested(number: int) -> Reviewers:
    data = rest_json("GET", reviewers_path(number))
    if not isinstance(data, dict):
        raise GhError(f"unexpected requested_reviewers response: {data!r}")
    return Reviewers(
        users=sorted(u["login"] for u in data.get("users", [])),
        teams=sorted(t["slug"] for t in data.get("teams", [])),
    )


def fetch_workflow_runs(sha: str) -> list[dict]:
    """Fetch Actions workflow runs for `sha` via REST.

    GitHub omits unapproved fork-PR `action_required` runs from GraphQL
    `statusCheckRollup`, so REST is the only place the gate can observe them.
    """
    runs: list[dict] = []
    for page in range(1, _MAX_WORKFLOW_RUN_PAGES + 1):
        data = rest_json(
            "GET",
            f"repos/{REPO}/actions/runs?head_sha={quote(sha, safe='')}"
            f"&per_page=100&page={page}",
        )
        if not isinstance(data, dict):
            raise GhError(f"unexpected actions/runs response: {data!r}")
        batch = data.get("workflow_runs")
        if not isinstance(batch, list):
            raise GhError(f"unexpected actions/runs payload: {data!r}")
        runs.extend(r for r in batch if isinstance(r, dict))
        total = data.get("total_count")
        if len(batch) < 100 or (isinstance(total, int) and len(runs) >= total):
            break
    return runs


def fetch_gate_comment(number: int) -> GateComment | None:
    out = gh(
        "api",
        "--paginate",
        f"repos/{REPO}/issues/{number}/comments",
        "--jq",
        ".[] | {id, body, login: .user.login}",
    )
    found: GateComment | None = None
    for line in out.splitlines():
        if not line.strip():
            continue
        comment = json.loads(line)
        if comment["login"] != GATE_LOGIN:
            continue
        parsed = parse_marker(comment["body"] or "")
        if parsed:
            state, stored, pinned = parsed
            found = GateComment(
                comment["id"], comment["body"], state, stored, pinned
            )
    return found


def write_comment(
    number: int, gate: GateComment | None, body: str
) -> GateComment | None:
    if gate is None:
        resp = rest_json(
            "POST", f"repos/{REPO}/issues/{number}/comments", {"body": body}
        )
        if not (isinstance(resp, dict) and isinstance(resp.get("id"), int)):
            return None
        comment_id = resp["id"]
        fallback = ("", Reviewers(), Reviewers())
    elif gate.body != body:
        rest_json(
            "PATCH",
            f"repos/{REPO}/issues/comments/{gate.comment_id}",
            {"body": body},
        )
        comment_id = gate.comment_id
        fallback = (gate.state, gate.stored, gate.pinned)
    else:
        return gate
    state, stored, pinned = parse_marker(body) or fallback
    return GateComment(comment_id, body, state, stored, pinned)


def reviewers_payload(reviewers: Reviewers) -> dict:
    return {"reviewers": reviewers.users, "team_reviewers": reviewers.teams}


def request_reviewers(number: int, reviewers: Reviewers) -> Reviewers:
    """Re-request everyone; return those that could not be re-requested.

    One call first. If it fails (typically one login lost access), retry one
    at a time so a single bad entry does not strand everyone else.
    """
    path = reviewers_path(number)
    try:
        rest_json("POST", path, reviewers_payload(reviewers))
        return Reviewers()
    except GhError:
        pass
    failed = Reviewers()
    singles = [(Reviewers(users=[u]), failed.users, u) for u in reviewers.users]
    singles += [
        (Reviewers(teams=[t]), failed.teams, t) for t in reviewers.teams
    ]
    for single, failures, name in singles:
        try:
            rest_json("POST", path, reviewers_payload(single))
        except GhError as exc:
            print(f"  ! could not re-request {name}: {exc}", file=sys.stderr)
            failures.append(name)
    return failed


# ---------------------------------------------------------------------------
# Orchestration.
# ---------------------------------------------------------------------------


def process(pr: dict, cfg: Config, dry_run: bool) -> str:
    number = pr["number"]
    if pr.get("state") != "OPEN" or pr.get("isDraft"):
        return f"#{number}: skipped (draft or not open)"

    labels = {n["name"] for n in (pr.get("labels") or {}).get("nodes") or []}
    has_requests = (pr.get("reviewRequests") or {}).get("totalCount", 0) > 0
    # Only fetch comments when the PR could possibly be ours to act on.
    if not has_requests and cfg.label not in labels:
        return f"#{number}: none (no review requested)"

    sha = head_sha(pr)
    workflow_runs = fetch_workflow_runs(sha) if sha else []
    ready = readiness(pr, cfg, workflow_runs)
    gate = fetch_gate_comment(number)
    decision = decide(ready, has_requests, gate)
    approval_note = (
        f", {len(ready.awaiting_approval)} awaiting approval"
        if ready.awaiting_approval
        else ""
    )
    summary = (
        f"#{number}: {decision.action} ({decision.reason}; "
        f"{len(ready.failing)} failing{approval_note}, pending={ready.pending})"
    )
    if dry_run or decision.action == "none":
        return summary

    if decision.action == "bounce":
        requested = fetch_requested(number)
        already_stored = (
            gate.stored if gate and gate.state == "blocked" else Reviewers()
        )
        already_pinned = (
            gate.pinned if gate and gate.state == "blocked" else Reviewers()
        )
        if not requested:
            if gate and gate.state == "blocked":
                write_comment(
                    number,
                    gate,
                    blocked_body(
                        ready, already_stored, cfg.label, already_pinned
                    ),
                )
                return (
                    f"#{number}: update (still not ready; "
                    f"{len(ready.failing)} failing, pending={ready.pending})"
                )
            return f"#{number}: none (review request disappeared before bounce)"

        removable = requested.without(already_pinned)
        if not removable:
            # Every remaining requested reviewer was already left in place by
            # GitHub on an earlier bounce (protected CODEOWNERS). Skip DELETE
            # so scheduled sweeps do not hammer the API every 15 minutes.
            write_comment(
                number,
                gate,
                blocked_body(ready, already_stored, cfg.label, already_pinned),
            )
            return (
                f"#{number}: update (still not ready; remaining reviewers are "
                f"protected; {len(ready.failing)} failing, "
                f"pending={ready.pending})"
            )

        stored = already_stored.merged(removable)
        # Label first, and record who is removed before removing them. The
        # sweep only revisits PRs with a review request or the label, so
        # once the reviewers are gone the label is the only way back. If a
        # later step fails, the next sweep finds the PR again and retries.
        if cfg.label not in labels:
            rest_json(
                "POST",
                f"repos/{REPO}/issues/{number}/labels",
                {"labels": [cfg.label]},
            )
        updated_gate = write_comment(
            number,
            gate,
            blocked_body(ready, stored, cfg.label, already_pinned),
        )
        resp = rest_json(
            "DELETE", reviewers_path(number), reviewers_payload(removable)
        )
        if isinstance(resp, dict) and (
            "requested_reviewers" in resp or "requested_teams" in resp
        ):
            still_users = {
                u["login"]
                for u in (resp.get("requested_reviewers") or [])
                if isinstance(u, dict) and u.get("login")
            }
            still_teams = {
                t["slug"]
                for t in (resp.get("requested_teams") or [])
                if isinstance(t, dict) and t.get("slug")
            }
            newly_pinned = Reviewers(
                users=[u for u in removable.users if u in still_users],
                teams=[t for t in removable.teams if t in still_teams],
            )
            if newly_pinned:
                pinned = already_pinned.merged(newly_pinned)
                stored = stored.without(newly_pinned)
                if updated_gate is not None:
                    write_comment(
                        number,
                        updated_gate,
                        blocked_body(ready, stored, cfg.label, pinned),
                    )
    elif decision.action == "update" and gate is not None:
        write_comment(
            number,
            gate,
            blocked_body(ready, gate.stored, cfg.label, gate.pinned),
        )
    elif decision.action == "release" and gate is not None:
        failed = (
            request_reviewers(number, gate.stored)
            if gate.stored
            else Reviewers()
        )
        requested = Reviewers(
            users=[u for u in gate.stored.users if u not in failed.users],
            teams=[t for t in gate.stored.teams if t not in failed.teams],
        )
        write_comment(number, gate, released_body(requested, failed))
        if cfg.label in labels:
            try:
                rest_json(
                    "DELETE",
                    f"repos/{REPO}/issues/{number}/labels/{quote(cfg.label, safe='')}",
                )
            except GhError as exc:
                print(f"  ! could not remove label: {exc}", file=sys.stderr)
    return summary


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--pr", type=int, help="evaluate one pull request")
    target.add_argument("--sweep", action="store_true", help="every open PR")
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()

    global REPO
    if not re.fullmatch(
        r"[\w.-]+/[\w.-]+", os.environ.get("GITHUB_REPOSITORY") or ""
    ):
        parser.error("set GITHUB_REPOSITORY to the owner/name to act on")
    REPO = os.environ["GITHUB_REPOSITORY"]

    cfg = load_config()
    prs = [fetch_pr(args.pr)] if args.pr else fetch_open_prs()

    errors = 0
    lines: list[str] = []
    for pr in prs:
        try:
            line = process(pr, cfg, args.dry_run)
        except GhError as exc:
            errors += 1
            line = f"#{pr['number']}: ERROR {exc}"
        print(line)
        lines.append(line)

    summary_path = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary_path:
        with open(summary_path, "a", encoding="utf-8") as f:
            mode = " (dry run)" if args.dry_run else ""
            f.write(f"## Review gate{mode}\n\n")
            f.writelines(
                f"- {line}\n" for line in lines if "none (no review" not in line
            )
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
