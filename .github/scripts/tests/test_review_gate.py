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
"""Unit tests for review_gate.py.

The two failure modes that matter most:
  - bouncing a PR whose checks are merely still running, which would hit
    nearly every PR since reviews are requested seconds after a push;
  - losing track of whom to re-request, which strands the PR.
"""

import pytest
import review_gate as g

CFG = g.Config(
    label="status/not-ready-for-review",
    ignored_workflows=("Review Gate", "*AI PR Review — Security"),
)


def run(name, workflow="CI", status="COMPLETED", conclusion="SUCCESS", at="1"):
    return {
        "__typename": "CheckRun",
        "name": name,
        "status": status,
        "conclusion": conclusion if status == "COMPLETED" else None,
        "detailsUrl": f"https://ci/{name}",
        "startedAt": at,
        "checkSuite": {"workflowRun": {"workflow": {"name": workflow}}},
    }


def status(context, state="SUCCESS"):
    return {
        "__typename": "StatusContext",
        "context": context,
        "state": state,
        "targetUrl": None,
        "createdAt": "1",
    }


def pr(contexts=(), requests=1, labels=(), number=7, draft=False, oid=None):
    commit = {
        "statusCheckRollup": {"contexts": {"nodes": list(contexts)}},
    }
    if oid is not None:
        commit["oid"] = oid
    return {
        "number": number,
        "state": "OPEN",
        "isDraft": draft,
        "labels": {"nodes": [{"name": n} for n in labels]},
        "reviewRequests": {"totalCount": requests},
        "commits": {"nodes": [{"commit": commit}]},
    }


def workflow_run(
    name="🟦 TypeScript Tests",
    *,
    workflow_id=101,
    run_id=1001,
    event="pull_request",
    status="completed",
    conclusion="action_required",
    created_at="2026-12-21T00:00:00Z",
    updated_at="2026-12-21T00:00:01Z",
    run_attempt=1,
):
    return {
        "id": run_id,
        "workflow_id": workflow_id,
        "name": name,
        "event": event,
        "status": status,
        "conclusion": conclusion,
        "created_at": created_at,
        "updated_at": updated_at,
        "run_attempt": run_attempt,
        "html_url": f"https://github.com/o/r/actions/runs/{run_id}",
    }


def blocked_gate(users=("alice",), teams=()):
    stored = g.Reviewers(users=list(users), teams=list(teams))
    body = g.marker("blocked", stored)
    return g.GateComment(1, body, "blocked", stored)


# --- checks ----------------------------------------------------------------


def test_failed_and_errored_contexts_are_failing():
    failing, pending = g.evaluate_checks(
        [run("a", conclusion="FAILURE"), status("cla/google", "ERROR")], CFG
    )
    assert [c.name for c in failing] == ["CI / a", "cla/google"]
    assert pending is False


def test_skipped_neutral_and_cancelled_do_not_fail():
    failing, _ = g.evaluate_checks(
        [
            run("a", conclusion="SKIPPED"),
            run("b", conclusion="NEUTRAL"),
            run("c", conclusion="CANCELLED"),
        ],
        CFG,
    )
    assert failing == []


def test_running_checks_are_pending_not_failing():
    failing, pending = g.evaluate_checks(
        [run("a", status="IN_PROGRESS"), status("cla/google", "PENDING")], CFG
    )
    assert failing == []
    assert pending is True


def test_a_rerun_that_passed_supersedes_the_failed_attempt():
    failing, _ = g.evaluate_checks(
        [
            run("a", conclusion="FAILURE", at="2026-01-01T00:00:00Z"),
            run("a", conclusion="SUCCESS", at="2026-01-01T01:00:00Z"),
        ],
        CFG,
    )
    assert failing == []


def test_a_queued_rerun_supersedes_the_failed_attempt_it_retries():
    failing, pending = g.evaluate_checks(
        [
            run("a", conclusion="FAILURE", at="2026-01-01T00:00:00Z"),
            run("a", status="QUEUED", at=None),
        ],
        CFG,
    )
    assert failing == []
    assert pending is True


def test_ignored_workflows_are_skipped_including_by_glob():
    failing, pending = g.evaluate_checks(
        [
            run("x", workflow="Review Gate", status="IN_PROGRESS"),
            run(
                "y", workflow="🔒 AI PR Review — Security", conclusion="FAILURE"
            ),
        ],
        CFG,
    )
    assert failing == []
    assert pending is False


def test_house_rules_is_not_ignored_by_the_real_config():
    cfg = g.load_config()
    failing, _ = g.evaluate_checks(
        [
            run(
                "Check the house rules",
                workflow="📐 AI PR Review — House Rules",
                conclusion="FAILURE",
            ),
            run(
                "trigger / review",
                workflow="🔍 AI PR Review — Correctness",
                conclusion="FAILURE",
            ),
        ],
        cfg,
    )
    assert [c.name for c in failing] == [
        "📐 AI PR Review — House Rules / Check the house rules"
    ]


# --- the scenarios, plus the in-flight case --------------------------------


def red(n):
    return [run(f"job{i}", conclusion="FAILURE") for i in range(n)]


@pytest.mark.parametrize(
    ("contexts", "failing", "action"),
    [
        pytest.param(red(2), 2, "bounce", id="broken"),
        pytest.param([run("ok")], 0, "none", id="clean"),
    ],
)
def test_scenarios(contexts, failing, action):
    ready = g.readiness(pr(contexts), CFG)
    assert len(ready.failing) == failing
    assert g.decide(ready, has_requests=True, gate=None).action == action


def test_unresolved_review_threads_never_hold_a_review():
    # GitHub still returns review threads; the gate must ignore them.
    unresolved = {
        "isResolved": False,
        "path": "a.py",
        "comments": {
            "nodes": [{"author": {"login": "github-actions"}, "url": "u"}]
        },
    }
    ready = g.readiness(
        {**pr([run("ok")]), "reviewThreads": {"nodes": [unresolved]}}, CFG
    )
    assert not ready.blocked
    assert g.decide(ready, has_requests=True, gate=None).action == "none"


def test_checks_still_running_hold_rather_than_bounce():
    ready = g.readiness(pr([run("a", status="QUEUED")]), CFG)
    assert g.decide(ready, has_requests=True, gate=None).action == "none"


def test_a_definite_failure_bounces_even_while_others_run():
    ready = g.readiness(
        pr([run("a", status="QUEUED"), run("b", conclusion="FAILURE")]), CFG
    )
    assert g.decide(ready, has_requests=True, gate=None).action == "bounce"


def test_a_bounced_pr_stays_bounced_while_the_fix_is_checked():
    ready = g.readiness(pr([run("a", status="IN_PROGRESS")], requests=0), CFG)
    assert g.decide(ready, False, blocked_gate()).action == "none"


def test_a_bounced_pr_is_released_once_green():
    ready = g.readiness(pr([run("a")], requests=0), CFG)
    assert g.decide(ready, False, blocked_gate()).action == "release"


def test_a_still_red_bounced_pr_only_updates_its_comment():
    ready = g.readiness(pr(red(1), requests=0), CFG)
    assert g.decide(ready, False, blocked_gate()).action == "update"


def test_red_pr_nobody_asked_about_is_left_alone():
    ready = g.readiness(pr(red(1), requests=0), CFG)
    assert g.decide(ready, False, None).action == "none"


# --- comment ---------------------------------------------------------------


def test_marker_round_trips():
    stored = g.Reviewers(users=["alice", "bob"], teams=["devex"])
    body = g.blocked_body(
        g.Readiness([g.Check("CI / a", None)], False), stored, CFG.label
    )
    assert g.parse_marker(body) == ("blocked", stored, g.Reviewers())


def test_the_comment_never_mentions_the_removed_reviewers():
    stored = g.Reviewers(users=["alice"], teams=["devex"])
    body = g.blocked_body(
        g.Readiness([g.Check("CI / a", "u")], False), stored, CFG.label
    )
    assert "@alice" not in body and "@devex" not in body
    assert "`alice`" in body


# --- orchestration, with the API faked ------------------------------------


@pytest.fixture
def api(monkeypatch):
    calls = []

    def rest_json(method, path, payload=None):
        calls.append((method, path.split("/", 3)[-1], payload))

    monkeypatch.setattr(g, "rest_json", rest_json)
    monkeypatch.setattr(g, "REPO", "o/r")
    return calls


def test_bounce_removes_reviewers_comments_and_labels(api, monkeypatch):
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: None)
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["alice"])
    )
    g.process(pr(red(1)), CFG, dry_run=False)

    methods = [(m, p) for m, p, _ in api]
    assert ("DELETE", "pulls/7/requested_reviewers") in methods
    assert ("POST", "issues/7/comments") in methods
    assert ("POST", "issues/7/labels") in methods
    body = next(p["body"] for m, path, p in api if path == "issues/7/comments")
    assert g.parse_marker(body) == (
        "blocked",
        g.Reviewers(users=["alice"]),
        g.Reviewers(),
    )


def test_bounce_labels_before_it_removes_anyone(api, monkeypatch):
    # The label is how the sweep finds a bounced PR again once its reviewers
    # are gone, so it must land before they are removed.
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: None)
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["alice"])
    )
    g.process(pr(red(1)), CFG, dry_run=False)

    order = [(m, p) for m, p, _ in api]
    assert order.index(("POST", "issues/7/labels")) < order.index(
        ("DELETE", "pulls/7/requested_reviewers")
    )
    assert order.index(("POST", "issues/7/comments")) < order.index(
        ("DELETE", "pulls/7/requested_reviewers")
    )


def test_a_second_bounce_remembers_the_first_reviewers(api, monkeypatch):
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: blocked_gate())
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["bob"])
    )
    g.process(pr(red(1), labels=[CFG.label]), CFG, dry_run=False)

    body = next(p["body"] for m, path, p in api if m == "PATCH")
    assert g.parse_marker(body)[1].users == ["alice", "bob"]
    assert not any(path == "issues/7/labels" for _, path, _ in api)


def test_release_re_requests_and_drops_the_label(api, monkeypatch):
    monkeypatch.setattr(
        g, "fetch_gate_comment", lambda n: blocked_gate(teams=["devex"])
    )
    g.process(
        pr([run("ok")], requests=0, labels=[CFG.label]), CFG, dry_run=False
    )

    assert (
        "POST",
        "pulls/7/requested_reviewers",
        {"reviewers": ["alice"], "team_reviewers": ["devex"]},
    ) in api
    assert any(
        m == "DELETE" and path.startswith("issues/7/labels/")
        for m, path, _ in api
    )
    body = next(p["body"] for m, path, p in api if m == "PATCH")
    assert g.parse_marker(body)[0] == "released"


def test_dry_run_changes_nothing(api, monkeypatch):
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: None)
    g.process(pr(red(1)), CFG, dry_run=True)
    assert api == []


def test_drafts_are_skipped(api):
    assert "skipped" in g.process(pr(red(1), draft=True), CFG, dry_run=False)
    assert api == []


@pytest.mark.parametrize("value", [None, "", "not-a-repo"])
def test_refuses_to_run_without_a_target_repository(monkeypatch, value):
    if value is None:
        monkeypatch.delenv("GITHUB_REPOSITORY", raising=False)
    else:
        monkeypatch.setenv("GITHUB_REPOSITORY", value)
    monkeypatch.setattr("sys.argv", ["review_gate.py", "--sweep", "--dry-run"])
    with pytest.raises(SystemExit) as exc:
        g.main()
    assert exc.value.code == 2


def test_one_bad_reviewer_does_not_strand_the_rest(monkeypatch):
    monkeypatch.setattr(g, "REPO", "o/r")
    posted = []

    def rest_json(method, path, payload=None):
        if len(payload["reviewers"]) + len(payload["team_reviewers"]) > 1:
            raise g.GhError("batch rejected")
        if payload["reviewers"] == ["gone"]:
            raise g.GhError("not a collaborator")
        posted.append(payload)

    monkeypatch.setattr(g, "rest_json", rest_json)
    failed = g.request_reviewers(
        7, g.Reviewers(users=["alice", "gone"], teams=["devex"])
    )
    assert failed == g.Reviewers(users=["gone"])
    assert {"reviewers": ["alice"], "team_reviewers": []} in posted
    assert {"reviewers": [], "team_reviewers": ["devex"]} in posted


def test_protected_codeowner_stops_rebouncing_on_next_sweep(monkeypatch):
    """GitHub silently leaves CODEOWNER review requests in place on DELETE.

    Without tracking them as pinned, every 15-minute sweep re-runs DELETE
    against the same unremovable reviewers forever.
    """
    calls = []
    saved_comments: dict[int, str] = {}

    def rest_json(method, path, payload=None):
        short = path.split("/", 3)[-1]
        calls.append((method, short, payload))
        if method == "POST" and short == "issues/7/comments":
            saved_comments[42] = payload["body"]
            return {"id": 42}
        if method == "PATCH" and short == "issues/comments/42":
            saved_comments[42] = payload["body"]
            return {"id": 42}
        if method == "DELETE" and short == "pulls/7/requested_reviewers":
            # GitHub removes alice but refuses to remove CODEOWNER owner1.
            return {
                "requested_reviewers": [{"login": "owner1"}],
                "requested_teams": [],
            }
        return None

    monkeypatch.setattr(g, "rest_json", rest_json)
    monkeypatch.setattr(g, "REPO", "o/r")
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: None)
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["alice", "owner1"])
    )

    # First sweep removes alice and records owner1 as pinned.
    g.process(pr(red(1), requests=2), CFG, dry_run=False)
    body = saved_comments[42]
    assert g.parse_marker(body) == (
        "blocked",
        g.Reviewers(users=["alice"]),
        g.Reviewers(users=["owner1"]),
    )
    assert sum(1 for m, p, _ in calls if m == "DELETE") == 1

    # Second sweep sees only pinned owner1 still requested: zero DELETE calls.
    calls.clear()
    gate_after = g.GateComment(
        42,
        body,
        "blocked",
        g.Reviewers(users=["alice"]),
        g.Reviewers(users=["owner1"]),
    )
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: gate_after)
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["owner1"])
    )
    summary = g.process(
        pr(red(1), requests=1, labels=[CFG.label]), CFG, dry_run=False
    )
    assert "protected" in summary
    assert calls == []


def test_new_reviewer_added_alongside_pinned_codeowner_is_still_removed(
    monkeypatch,
):
    calls = []

    def rest_json(method, path, payload=None):
        calls.append((method, path.split("/", 3)[-1], payload))
        if method == "DELETE":
            return {
                "requested_reviewers": [{"login": "owner1"}],
                "requested_teams": [],
            }
        return None

    monkeypatch.setattr(g, "rest_json", rest_json)
    monkeypatch.setattr(g, "REPO", "o/r")
    pinned = g.Reviewers(users=["owner1"])
    body = g.blocked_body(
        g.Readiness([g.Check("CI / job0", "https://ci/job0")], False),
        g.Reviewers(),
        CFG.label,
        pinned,
    )
    gate = g.GateComment(99, body, "blocked", g.Reviewers(), pinned)
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: gate)
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["bob", "owner1"])
    )

    g.process(pr(red(1), requests=2, labels=[CFG.label]), CFG, dry_run=False)
    delete_payloads = [
        p
        for m, path, p in calls
        if m == "DELETE" and "requested_reviewers" in path
    ]
    assert delete_payloads == [{"reviewers": ["bob"], "team_reviewers": []}]
    patch_bodies = [
        p["body"]
        for m, path, p in calls
        if m == "PATCH" and path == "issues/comments/99"
    ]
    assert patch_bodies
    assert g.parse_marker(patch_bodies[-1]) == (
        "blocked",
        g.Reviewers(users=["bob"]),
        g.Reviewers(users=["owner1"]),
    )


def test_release_with_only_pinned_codeowner_drops_label_without_rerequest(
    api, monkeypatch
):
    pinned = g.Reviewers(users=["owner1"])
    body = g.blocked_body(
        g.Readiness([g.Check("CI / job0", "https://ci/job0")], False),
        g.Reviewers(),
        CFG.label,
        pinned,
    )
    gate = g.GateComment(55, body, "blocked", g.Reviewers(), pinned)
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: gate)
    g.process(
        pr([run("ok")], requests=1, labels=[CFG.label]), CFG, dry_run=False
    )

    assert not any(
        m == "POST" and "requested_reviewers" in path for m, path, _ in api
    )
    assert any(
        m == "DELETE" and path.startswith("issues/7/labels/")
        for m, path, _ in api
    )
    patch_body = next(p["body"] for m, _, p in api if m == "PATCH")
    assert g.parse_marker(patch_body) == (
        "released",
        g.Reviewers(),
        g.Reviewers(),
    )


def test_disappeared_review_request_before_first_bounce_is_noop(
    api, monkeypatch
):
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: None)
    monkeypatch.setattr(g, "fetch_requested", lambda n: g.Reviewers())
    summary = g.process(pr(red(1), requests=1), CFG, dry_run=False)
    assert "disappeared" in summary
    assert api == []


def test_transient_empty_json_on_delete_retries_and_succeeds(monkeypatch):
    attempts = {"count": 0}

    def fake_gh(*args, stdin=None):
        attempts["count"] += 1
        if attempts["count"] == 1:
            raise g.GhError(
                "gh api -X DELETE repos/o/r/pulls/7/requested_reviewers "
                "--input - failed (1): unexpected end of JSON input"
            )
        return '{"requested_reviewers": [], "requested_teams": []}'

    monkeypatch.setattr(g, "gh", fake_gh)
    monkeypatch.setattr(g, "_RETRY_DELAY_SECONDS", 0.0)
    resp = g.rest_json(
        "DELETE",
        "repos/o/r/pulls/7/requested_reviewers",
        {"reviewers": ["alice"], "team_reviewers": []},
    )
    assert attempts["count"] == 2
    assert resp == {"requested_reviewers": [], "requested_teams": []}


def test_truncated_stdout_json_retries_and_wraps_into_gh_error(monkeypatch):
    attempts = {"count": 0}

    def fake_gh(*args, stdin=None):
        attempts["count"] += 1
        return "{truncated"

    monkeypatch.setattr(g, "gh", fake_gh)
    monkeypatch.setattr(g, "_RETRY_DELAY_SECONDS", 0.0)
    with pytest.raises(g.GhError, match="invalid JSON"):
        g.rest_json("GET", "repos/o/r/pulls/7/requested_reviewers")
    assert attempts["count"] == g._RETRY_ATTEMPTS


def test_post_and_non_transient_errors_do_not_retry(monkeypatch):
    attempts = {"count": 0}

    def fake_gh(*args, stdin=None):
        attempts["count"] += 1
        raise g.GhError("HTTP 502 Bad Gateway")

    monkeypatch.setattr(g, "gh", fake_gh)
    monkeypatch.setattr(g, "_RETRY_DELAY_SECONDS", 0.0)
    with pytest.raises(g.GhError):
        g.rest_json("POST", "repos/o/r/issues/7/comments", {"body": "hi"})
    assert attempts["count"] == 1

    attempts["count"] = 0

    def fake_422(*args, stdin=None):
        attempts["count"] += 1
        raise g.GhError("HTTP 422 Unprocessable Entity")

    monkeypatch.setattr(g, "gh", fake_422)
    with pytest.raises(g.GhError):
        g.rest_json(
            "DELETE",
            "repos/o/r/pulls/7/requested_reviewers",
            {"reviewers": ["alice"], "team_reviewers": []},
        )
    assert attempts["count"] == 1


# --- REST actions/runs action_required detection ---------------------------


def test_action_required_workflow_runs_block_even_when_rollup_is_green():
    ready = g.readiness(
        pr([run("House Rules", workflow="📐 AI PR Review — House Rules")]),
        CFG,
        workflow_runs=[
            workflow_run(
                "🟦 TypeScript Format PR Checks", workflow_id=1, run_id=10
            ),
            workflow_run("🟦 TypeScript Tests", workflow_id=2, run_id=11),
        ],
    )
    assert ready.failing == []
    assert [c.name for c in ready.awaiting_approval] == [
        "🟦 TypeScript Format PR Checks",
        "🟦 TypeScript Tests",
    ]
    assert ready.blocked is True
    assert g.decide(ready, has_requests=True, gate=None).action == "bounce"


def test_status_action_required_without_completed_also_blocks():
    awaiting, pending = g.evaluate_workflow_runs(
        [
            workflow_run(
                "Global Checks", status="action_required", conclusion=None
            )
        ],
        CFG,
    )
    assert [c.name for c in awaiting] == ["Global Checks"]
    assert pending is False


def test_approved_workflow_run_in_progress_holds_and_then_releases():
    # Newer run for the same workflow_id is in_progress: no longer awaiting
    # approval, but still pending so a bounced PR stays held.
    ready = g.readiness(
        pr([run("ok")], requests=0),
        CFG,
        workflow_runs=[
            workflow_run(
                "🟦 TypeScript Tests",
                workflow_id=2,
                run_id=11,
                status="completed",
                conclusion="action_required",
                created_at="2026-12-21T00:00:00Z",
            ),
            workflow_run(
                "🟦 TypeScript Tests",
                workflow_id=2,
                run_id=12,
                status="in_progress",
                conclusion=None,
                created_at="2026-12-21T00:05:00Z",
            ),
        ],
    )
    assert ready.awaiting_approval == []
    assert ready.pending is True
    assert (
        g.decide(ready, has_requests=False, gate=blocked_gate()).action
        == "none"
    )

    # Once the newer run finishes green, the PR is released.
    ready_green = g.readiness(
        pr([run("ok")], requests=0),
        CFG,
        workflow_runs=[
            workflow_run(
                "🟦 TypeScript Tests",
                workflow_id=2,
                run_id=11,
                status="completed",
                conclusion="action_required",
                created_at="2026-12-21T00:00:00Z",
            ),
            workflow_run(
                "🟦 TypeScript Tests",
                workflow_id=2,
                run_id=12,
                status="completed",
                conclusion="success",
                created_at="2026-12-21T00:05:00Z",
            ),
        ],
    )
    assert ready_green.awaiting_approval == []
    assert ready_green.pending is False
    assert (
        g.decide(ready_green, has_requests=False, gate=blocked_gate()).action
        == "release"
    )


def test_ignored_workflows_and_non_pr_events_are_skipped_in_workflow_runs():
    awaiting, pending = g.evaluate_workflow_runs(
        [
            workflow_run(
                "Review Gate",
                workflow_id=1,
                status="in_progress",
                conclusion=None,
            ),
            workflow_run(
                "🔒 AI PR Review — Security",
                workflow_id=2,
                status="completed",
                conclusion="action_required",
            ),
            workflow_run(
                "Canary",
                workflow_id=3,
                event="workflow_dispatch",
                status="completed",
                conclusion="action_required",
            ),
            workflow_run(
                "Main Push",
                workflow_id=4,
                event="push",
                status="in_progress",
                conclusion=None,
            ),
        ],
        CFG,
    )
    assert awaiting == []
    assert pending is False


def test_deduplicates_workflow_already_present_in_failing_checks():
    ready = g.readiness(
        pr(
            [
                run(
                    "Biome",
                    workflow="🟦 TypeScript Format PR Checks",
                    conclusion="ACTION_REQUIRED",
                )
            ]
        ),
        CFG,
        workflow_runs=[
            workflow_run(
                "🟦 TypeScript Format PR Checks", workflow_id=1, run_id=10
            )
        ],
    )
    assert len(ready.failing) == 1
    assert ready.awaiting_approval == []


def test_blocked_body_renders_awaiting_approval_section():
    stored = g.Reviewers(users=["eliasecchig"])
    body = g.blocked_body(
        g.Readiness(
            failing=[],
            pending=False,
            awaiting_approval=[
                g.Check(
                    "🟦 TypeScript Tests",
                    "https://github.com/o/r/actions/runs/1",
                )
            ],
        ),
        stored,
        CFG.label,
    )
    assert "**Workflows awaiting maintainer approval (1)**" in body
    assert "**Failing checks" not in body
    assert "A maintainer needs to approve the waiting workflow runs" in body
    assert "Fix the failing checks" not in body


def test_process_fetches_workflow_runs_for_head_sha_and_bounces(
    api, monkeypatch
):
    monkeypatch.setattr(g, "fetch_gate_comment", lambda n: None)
    monkeypatch.setattr(
        g, "fetch_requested", lambda n: g.Reviewers(users=["eliasecchig"])
    )
    seen_shas = []

    def fake_fetch_runs(sha):
        seen_shas.append(sha)
        return [workflow_run("🟦 TypeScript Tests", workflow_id=2, run_id=99)]

    monkeypatch.setattr(g, "fetch_workflow_runs", fake_fetch_runs)

    summary = g.process(
        pr([run("ok")], requests=1, oid="37b6476dd803e6d5"), CFG, dry_run=False
    )
    assert seen_shas == ["37b6476dd803e6d5"]
    assert "bounce" in summary
    assert "1 awaiting approval" in summary
    methods = [(m, p) for m, p, _ in api]
    assert ("POST", "issues/7/labels") in methods
    assert ("DELETE", "pulls/7/requested_reviewers") in methods


def test_fetch_workflow_runs_paginates_until_total_count(monkeypatch):
    monkeypatch.setattr(g, "REPO", "o/r")
    pages = {
        1: {
            "total_count": 101,
            "workflow_runs": [workflow_run(run_id=i) for i in range(100)],
        },
        2: {
            "total_count": 101,
            "workflow_runs": [workflow_run(run_id=100)],
        },
    }
    requested_paths = []

    def fake_rest_json(method, path, payload=None):
        assert method == "GET"
        requested_paths.append(path)
        page = int(path.rsplit("page=", 1)[1])
        return pages[page]

    monkeypatch.setattr(g, "rest_json", fake_rest_json)
    runs = g.fetch_workflow_runs("deadbeef")
    assert len(runs) == 101
    assert len(requested_paths) == 2
    assert "head_sha=deadbeef" in requested_paths[0]
