# Contrib Retirement Workflow

The **contrib retirement** workflow ([`.github/workflows/contrib-retirement.yml`](../.github/workflows/contrib-retirement.yml)) extends the recipe telemetry pipeline ([`recipe-telemetry-sync.yml`](../.github/workflows/recipe-telemetry-sync.yml) and [`sync_recipe_telemetry_sheet.py`](../.github/scripts/sync_recipe_telemetry_sheet.py)) to identify under-used recipes under `contrib/` and automate their removal once approved by Katherine Gu (`@kgu-here`).

---

## How It Works

### Stage 1: Detect Unused `contrib/` Recipes (`detect-unused-contrib`)
- **Triggers:** Monthly on the 1st at `06:17 UTC` (`17 6 1 * *`), or manually via `workflow_dispatch` (`mode: scan`).
- **Telemetry source:** Reuses `sync_recipe_telemetry_sheet.fetch_pull_counts_with_status()` via Workload Identity Federation to query 30-day Artifact Registry pull audit logs in `adk-samples-repo-gcp-support`, counting **Agent Garden** deployments (`pulls_agent_engine`).
- **Filtering:** Evaluates active recipes under `contrib/` only (`core/` and `plugins/` are never flagged). Any `contrib/` recipe with **fewer than 5 Agent Garden deployments** in the last 30 days qualifies.
- **Deduplication:** Skips recipes already listed on an open `contrib-retirement` issue or already having an open `retire/<recipe_path>` pull request.
- **Issue creation:** Opens an issue titled `[CONTRIB RETIREMENT] ...` with label `contrib-retirement`, assigned to `@kgu-here`, listing each qualifying recipe's 30-day Agent Garden deployments and total pulls.

### Stage 2: Approval & Automated Removal PR (`handle-retirement-approval`)
- **Triggers:** `issue_comment` (`created`) on an open issue labeled `contrib-retirement` when the commenter is `@kgu-here` (or manually via `workflow_dispatch` with `mode: handle-comment`).
- **Reply interpretation:** [`.github/scripts/contrib_retirement.py`](../.github/scripts/contrib_retirement.py) strips quoted lines and code blocks, then classifies `@kgu-here`'s reply:
  - **Retire all listed recipes:** e.g. `Yes, approve retiring these`, `LGTM, go ahead and retire`, `Approved`, `+1`.
  - **Retire a subset:** e.g. `Retire contrib/python/foo, keep contrib/python/bar`, or `Approve all except contrib/python/bar`.
  - **Decline / hold off:** e.g. `No, hold off for now`, `Don't retire yet`, or a question (`Should we retire these?`) — no PR is opened.
  - **Ambiguous short name:** If a leaf name matches multiple languages (e.g. `financial-advisor` in both `contrib/python/` and `contrib/go/`), the bot does not guess and replies asking for the full `contrib/<lang>/<name>` path.
- **PR creation:** For each approved `contrib/` recipe, the workflow checks out `main`, creates branch `retire/<recipe_path>`, removes the recipe directory with `git rm -rf`, commits as `github-actions[bot]`, pushes, opens a PR targeting `main` assigned to `@kgu-here`, and posts a summary comment on the issue linking the PR(s).

---

## Configuration

Settings live in [`.github/policy.yml`](../.github/policy.yml) under `contrib_retirement`:

```yaml
contrib_retirement:
  assignee: kgu-here
  approvers:
    - kgu-here
  label: contrib-retirement
  min_monthly_deployments: 5
  lookback_days: 30
```

---

## Safety & Security Guards

- **Least-privilege job separation:** `detect-unused-contrib` holds `id-token: write` (for read-only GCP WIF) and `issues: write`, but cannot write repo contents or PRs. `handle-retirement-approval` holds `contents: write` / `pull-requests: write` and holds **no** cloud credentials.
- **Fail-safe on telemetry outages:** If Cloud Logging cannot be queried (missing token, HTTP 403/5xx), `scan` exits non-zero and refuses to open retirement issues rather than treating missing data as zero deployments.
- **Strict `contrib/` path validation:** Rejects any path outside `contrib/<lang>/<name>`, path traversal (`..`), top-level language directories, and symlinks escaping `contrib/`.
- **Approver authorization:** Both the workflow job condition and the Python parser enforce that only configured approvers (`@kgu-here`) can trigger PR creation.
- **Idempotency:** Existing open `contrib-retirement` issues and open `retire/*` PR branches are never duplicated.

---

## Running Manually or Dry-Run

Via GitHub Actions **Workflow Dispatch** on **🧹 Contrib Retirement**:
- **Dry-run scan:** `mode: scan`, `dry_run: true`
- **Dry-run comment handling:** `mode: handle-comment`, `issue_number: <N>`, `dry_run: true`

Or locally against a saved `recipe-telemetry.json` snapshot:

```bash
uv run --no-project --with pyyaml python3 .github/scripts/contrib_retirement.py \
  scan --telemetry-json /path/to/recipe-telemetry.json --dry-run
```
