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
"""Daily zero-credential telemetry sync for the ADK Recipes Usage Tracker sheet.

Syncs three datasets into the tracker spreadsheet using a dedicated,
least-privilege GCP service account authenticated via GitHub Actions WIF
(no personal PATs, no human Apps Script triggers, no human Connected Sheets):

1. GitHub Historical Log: repo stars/forks/watchers, open/merged PRs,
   open/closed issues, and optional 14-day traffic metrics when the token
   has traffic read scope. Idempotently upserts today's row (America/Los_Angeles)
   while preserving manual notes in Column L.
2. Skills.sh Live Log: skill install counts across google/adk-recipes,
   google/agents-cli, and google/skills. Idempotently upserts (date, repo, slug).
3. Artifact Registry Pulls: idempotently upserts daily container pull counts
   by (pull_date, recipe_name) without clearing existing rows. Combines
   aggregated BigQuery DATA_READ rows (when present, with COUNT(DISTINCT
   principalEmail) computed inside BigQuery so raw emails never leave BigQuery)
   and repo-level daily Docker-GetManifest (HTTP 200) pull counts from Cloud
   Monitoring (since GCP suppresses DATA_READ audit logs on public allUsers
   Artifact Registry repositories).

Uses Python standard library only to keep the workflow dependency-free.
"""

from __future__ import annotations

import json
import os
import re
import sys
from datetime import UTC, datetime, timedelta
from typing import Any
from urllib import error, parse, request
from zoneinfo import ZoneInfo

PACIFIC_TZ = ZoneInfo("America/Los_Angeles")
HTTP_TIMEOUT_SECONDS = 30
BIGQUERY_TIMEOUT_MS = 25000
GITHUB_API_BASE = "https://api.github.com"
SKILLS_SH_API_BASE = "https://skills.sh/api/search"
SHEETS_API_BASE = "https://sheets.googleapis.com/v4/spreadsheets"
BIGQUERY_API_BASE = "https://bigquery.googleapis.com/bigquery/v2/projects"
MONITORING_API_BASE = "https://monitoring.googleapis.com/v3/projects"
DEFAULT_AR_REPOSITORY = "adk-recipes-registry"
DEFAULT_MONITORING_DAYS = 30

DEFAULT_SKILLS_REPOS = (
    "google/adk-recipes",
    "google/agents-cli",
    "google/skills",
)
IDENTIFIER_RE = re.compile(r"^[a-zA-Z0-9_-]+$")
ISO_DATE_PREFIX_RE = re.compile(r"^(\d{4}-\d{2}-\d{2})")

GITHUB_LOG_TAB = "GitHub Historical Log"
SKILLS_LOG_TAB = "Skills.sh Live Log"
AR_PULLS_TAB = "Artifact Registry Pulls"
AR_PULLS_HEADER = [
    "pull_date",
    "recipe_name",
    "container_pulls",
    "unique_deployers",
]
REQUIRED_ENV_VARS = (
    "TELEMETRY_SHEET_ID",
    "GOOGLE_ACCESS_TOKEN",
    "GITHUB_REPOSITORY",
    "GOOGLE_CLOUD_PROJECT",
    "BIGQUERY_DATASET",
    "BIGQUERY_TABLE",
)


def _validate_identifier(value: str, label: str) -> str:
    if not IDENTIFIER_RE.fullmatch(value):
        raise ValueError(f"Invalid {label}: {value!r}")
    return value


def _pacific_today(now: datetime | None = None) -> str:
    current = now if now is not None else datetime.now(tz=PACIFIC_TZ)
    return current.astimezone(PACIFIC_TZ).strftime("%Y-%m-%d")


def _normalize_sheet_date(value: Any) -> str:
    if value is None:
        return ""
    text = str(value).strip()
    match = ISO_DATE_PREFIX_RE.match(text)
    return match.group(1) if match else text


def _http_json(
    url: str,
    *,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    payload: dict[str, Any] | None = None,
    allow_http_errors: tuple[int, ...] = (),
) -> tuple[int, Any]:
    req_headers = {
        "Accept": "application/json",
        "User-Agent": "adk-recipes-telemetry-sync",
    }
    if headers:
        req_headers.update(headers)
    body = None
    if payload is not None:
        body = json.dumps(payload).encode("utf-8")
        req_headers["Content-Type"] = "application/json"

    req = request.Request(url, data=body, headers=req_headers, method=method)
    try:
        with request.urlopen(req, timeout=HTTP_TIMEOUT_SECONDS) as resp:
            raw = resp.read().decode("utf-8")
            return resp.status, json.loads(raw) if raw else {}
    except error.HTTPError as exc:
        if exc.code in allow_http_errors:
            raw = exc.read().decode("utf-8", errors="replace")
            try:
                parsed = json.loads(raw) if raw else {}
            except json.JSONDecodeError:
                parsed = {"raw": raw[:200]}
            return exc.code, parsed
        detail = exc.read().decode("utf-8", errors="replace")[:300]
        raise RuntimeError(
            f"HTTP {exc.code} from {method} {url}: {detail}"
        ) from exc


def fetch_github_metrics(repo: str, github_token: str | None) -> dict[str, int]:
    """Fetch public repo counters plus optional 14-day traffic counts."""
    headers = {"X-GitHub-Api-Version": "2022-11-28"}
    if github_token:
        headers["Authorization"] = f"Bearer {github_token}"

    _, repo_data = _http_json(
        f"{GITHUB_API_BASE}/repos/{repo}", headers=headers
    )

    def _search_count(query: str) -> int:
        encoded = parse.quote(query, safe="")
        _, result = _http_json(
            f"{GITHUB_API_BASE}/search/issues?q={encoded}&per_page=1",
            headers=headers,
        )
        return int(result.get("total_count", 0))

    clones_count = 0
    clones_uniques = 0
    views_count = 0

    if github_token:
        status_c, clones_data = _http_json(
            f"{GITHUB_API_BASE}/repos/{repo}/traffic/clones",
            headers=headers,
            allow_http_errors=(401, 403),
        )
        if status_c == 200:
            clones_count = int(clones_data.get("count", 0))
            clones_uniques = int(clones_data.get("uniques", 0))
        else:
            print(f"Note: /traffic/clones returned HTTP {status_c}; writing 0")

        status_v, views_data = _http_json(
            f"{GITHUB_API_BASE}/repos/{repo}/traffic/views",
            headers=headers,
            allow_http_errors=(401, 403),
        )
        if status_v == 200:
            views_count = int(views_data.get("count", 0))
        else:
            print(f"Note: /traffic/views returned HTTP {status_v}; writing 0")

    return {
        "stars": int(repo_data.get("stargazers_count", 0)),
        "forks": int(repo_data.get("forks_count", 0)),
        "watchers": int(repo_data.get("subscribers_count", 0)),
        "open_prs": _search_count(f"repo:{repo} is:pr is:open"),
        "merged_prs": _search_count(f"repo:{repo} is:pr is:merged"),
        "open_issues": _search_count(f"repo:{repo} is:issue is:open"),
        "closed_issues": _search_count(f"repo:{repo} is:issue is:closed"),
        "clones_14d": clones_count,
        "unique_cloners_14d": clones_uniques,
        "views_14d": views_count,
    }


def fetch_skills_sh_metrics(
    repos: tuple[str, ...] = DEFAULT_SKILLS_REPOS,
) -> list[dict[str, Any]]:
    """Fetch deduplicated skill install counts from skills.sh."""
    allowed = set(repos)
    deduped: dict[tuple[str, str], dict[str, Any]] = {}

    for repo in repos:
        encoded = parse.quote(repo, safe="")
        _, data = _http_json(f"{SKILLS_SH_API_BASE}?q={encoded}&limit=200")
        items = data.get("skills", []) if isinstance(data, dict) else []
        for item in items:
            source = str(item.get("source", "")).strip()
            slug = str(item.get("skillId") or item.get("name") or "").strip()
            if source not in allowed or not slug:
                continue
            installs = int(item.get("installs", 0))
            deduped[(source, slug)] = {
                "repo": source,
                "slug": slug,
                "installs": installs,
                "url": f"https://www.skills.sh/{source}/{slug}",
            }

    return sorted(
        deduped.values(),
        key=lambda row: (row["repo"], -row["installs"], row["slug"]),
    )


def fetch_aggregated_ar_pulls(
    project_id: str,
    dataset_id: str,
    table_id: str,
    google_access_token: str,
) -> list[list[Any]]:
    """Query BigQuery for aggregated Artifact Registry pulls (zero raw PII)."""
    proj = _validate_identifier(project_id, "project_id")
    dataset = _validate_identifier(dataset_id, "dataset_id")
    table = _validate_identifier(table_id, "table_id")

    # Table identifiers cannot be bound as BigQuery query parameters; each
    # component is strictly validated above against IDENTIFIER_RE.
    query = (
        "SELECT "  # noqa: S608
        "FORMAT_TIMESTAMP('%Y-%m-%d', timestamp) AS pull_date, "
        "REGEXP_EXTRACT(protoPayload.resourceName, "
        "r'repositories/adk-recipes-registry/(?:dockerImages|packages)/([^/@:]+)') AS recipe_name, "
        "COUNT(*) AS container_pulls, "
        "COUNT(DISTINCT protoPayload.authenticationInfo.principalEmail) AS unique_deployers "
        f"FROM `{proj}.{dataset}.{table}` "
        "WHERE protoPayload.serviceName = 'artifactregistry.googleapis.com' "
        "AND protoPayload.methodName IN ('Docker-GetManifest', 'GetDockerImage', 'DownloadFile') "
        "AND protoPayload.resourceName LIKE '%/repositories/adk-recipes-registry/%' "
        "GROUP BY pull_date, recipe_name "
        "HAVING recipe_name IS NOT NULL "
        "ORDER BY pull_date DESC, container_pulls DESC "
        "LIMIT 5000"
    )
    _, resp = _http_json(
        f"{BIGQUERY_API_BASE}/{parse.quote(proj, safe='')}/queries",
        method="POST",
        headers={"Authorization": f"Bearer {google_access_token}"},
        payload={
            "query": query,
            "useLegacySql": False,
            "timeoutMs": BIGQUERY_TIMEOUT_MS,
        },
    )
    if not resp.get("jobComplete", False):
        raise RuntimeError(
            f"BigQuery query did not complete within {BIGQUERY_TIMEOUT_MS}ms timeout"
        )

    rows: list[list[Any]] = []
    for entry in resp.get("rows", []) or []:
        fields = [cell.get("v") for cell in entry.get("f", [])]
        if len(fields) != 4:
            continue
        pull_date = str(fields[0] or "")
        recipe_name = str(fields[1] or "")
        container_pulls = int(fields[2] or 0)
        unique_deployers = int(fields[3] or 0)
        rows.append([pull_date, recipe_name, container_pulls, unique_deployers])
    return rows


def fetch_monitoring_ar_pulls(
    project_id: str,
    google_access_token: str,
    *,
    repository_id: str = DEFAULT_AR_REPOSITORY,
    days: int = DEFAULT_MONITORING_DAYS,
    now: datetime | None = None,
) -> list[list[Any]]:
    """Fetch daily repo-level Docker-GetManifest (200) pulls from Cloud Monitoring.

    GCP suppresses Cloud Audit Logs (DATA_READ) on public allUsers Artifact
    Registry repositories, leaving BigQuery audit tables empty. Cloud Monitoring
    `artifactregistry.googleapis.com/repository/request_count` stays active and
    contains zero PII, providing repo-level daily pull totals.
    """
    proj = _validate_identifier(project_id, "project_id")
    repo = _validate_identifier(repository_id, "repository_id")
    if days < 1:
        raise ValueError(f"days must be >= 1, got {days}")

    current = now.astimezone(UTC) if now is not None else datetime.now(tz=UTC)
    end_dt = current.replace(
        hour=0, minute=0, second=0, microsecond=0
    ) + timedelta(days=1)
    start_dt = end_dt - timedelta(days=days)

    metric_filter = (
        'metric.type = "artifactregistry.googleapis.com/repository/request_count" '
        f'AND resource.labels.repository_id = "{repo}" '
        'AND metric.labels.method = "Docker-GetManifest" '
        'AND metric.labels.response_code = "200"'
    )
    base_params: dict[str, str] = {
        "filter": metric_filter,
        "interval.startTime": start_dt.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "interval.endTime": end_dt.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "aggregation.alignmentPeriod": "86400s",
        "aggregation.perSeriesAligner": "ALIGN_SUM",
    }

    daily_totals: dict[str, int] = {}
    page_token = ""
    while True:
        params = dict(base_params)
        if page_token:
            params["pageToken"] = page_token
        query_str = parse.urlencode(params)
        _, resp = _http_json(
            f"{MONITORING_API_BASE}/{parse.quote(proj, safe='')}/timeSeries?{query_str}",
            headers={"Authorization": f"Bearer {google_access_token}"},
        )
        for series in resp.get("timeSeries", []) or []:
            for point in series.get("points", []) or []:
                interval = point.get("interval", {})
                start_ts = str(interval.get("startTime", ""))
                pull_date = _normalize_sheet_date(start_ts)
                if not pull_date:
                    continue
                value = point.get("value", {})
                raw_count = value.get("int64Value")
                if raw_count is None:
                    raw_count = value.get("doubleValue", 0)
                count = int(float(raw_count))
                if count > 0:
                    daily_totals[pull_date] = (
                        daily_totals.get(pull_date, 0) + count
                    )
        page_token = str(resp.get("nextPageToken", "")).strip()
        if not page_token:
            break

    label = f"{repo} (repo total)"
    return [
        [pull_date, label, total, ""]
        for pull_date, total in sorted(daily_totals.items(), reverse=True)
    ]


class SheetsClient:
    """Minimal Google Sheets v4 REST client using an OAuth2 access token."""

    def __init__(self, sheet_id: str, access_token: str) -> None:
        self._sheet_id = parse.quote(sheet_id, safe="")
        self._headers = {"Authorization": f"Bearer {access_token}"}

    def get_values(self, range_a1: str) -> list[list[Any]]:
        encoded = parse.quote(range_a1, safe="")
        _, data = _http_json(
            f"{SHEETS_API_BASE}/{self._sheet_id}/values/{encoded}",
            headers=self._headers,
        )
        return list(data.get("values", []))

    def update_values(self, range_a1: str, values: list[list[Any]]) -> None:
        encoded = parse.quote(range_a1, safe="")
        _http_json(
            f"{SHEETS_API_BASE}/{self._sheet_id}/values/{encoded}?valueInputOption=RAW",
            method="PUT",
            headers=self._headers,
            payload={
                "range": range_a1,
                "majorDimension": "ROWS",
                "values": values,
            },
        )

    def batch_update_values(
        self, updates: list[tuple[str, list[list[Any]]]]
    ) -> None:
        if not updates:
            return
        data = [
            {"range": rng, "majorDimension": "ROWS", "values": vals}
            for rng, vals in updates
        ]
        _http_json(
            f"{SHEETS_API_BASE}/{self._sheet_id}/values:batchUpdate",
            method="POST",
            headers=self._headers,
            payload={"valueInputOption": "RAW", "data": data},
        )

    def append_values(
        self,
        range_a1: str,
        values: list[list[Any]],
        *,
        insert_data_option: str = "INSERT_ROWS",
    ) -> None:
        if not values:
            return
        encoded = parse.quote(range_a1, safe="")
        option = parse.quote(insert_data_option, safe="")
        _http_json(
            f"{SHEETS_API_BASE}/{self._sheet_id}/values/{encoded}:append"
            f"?valueInputOption=RAW&insertDataOption={option}",
            method="POST",
            headers=self._headers,
            payload={"values": values},
        )


def upsert_github_log(
    sheets: SheetsClient, today: str, metrics: dict[str, int]
) -> str:
    """Upsert today's GitHub metrics into GitHub Historical Log (Cols A-K)."""
    row = [
        today,
        metrics["stars"],
        metrics["forks"],
        metrics["watchers"],
        metrics["open_prs"],
        metrics["merged_prs"],
        metrics["open_issues"],
        metrics["closed_issues"],
        metrics["clones_14d"],
        metrics["unique_cloners_14d"],
        metrics["views_14d"],
    ]
    existing_col_a = sheets.get_values(f"'{GITHUB_LOG_TAB}'!A:A")
    existing_row_num = None
    for idx in range(len(existing_col_a) - 1, 0, -1):
        cell = existing_col_a[idx][0] if existing_col_a[idx] else ""
        if _normalize_sheet_date(cell) == today:
            existing_row_num = idx + 1
            break

    if existing_row_num is not None:
        sheets.update_values(
            f"'{GITHUB_LOG_TAB}'!A{existing_row_num}:K{existing_row_num}", [row]
        )
        return f"updated row {existing_row_num}"

    sheets.append_values(f"'{GITHUB_LOG_TAB}'!A:K", [row])
    return "appended new row"


def upsert_skills_log(
    sheets: SheetsClient, today: str, skills: list[dict[str, Any]]
) -> tuple[int, int]:
    """Upsert today's (date, repo, slug) rows into Skills.sh Live Log."""
    existing = sheets.get_values(f"'{SKILLS_LOG_TAB}'!A:C")
    row_index: dict[tuple[str, str, str], int] = {}
    for idx in range(1, len(existing)):
        r = existing[idx]
        if len(r) < 3:
            continue
        key = (
            _normalize_sheet_date(r[0]),
            str(r[1]).strip(),
            str(r[2]).strip(),
        )
        row_index[key] = idx + 1

    updates: list[tuple[str, list[list[Any]]]] = []
    appends: list[list[Any]] = []
    for item in skills:
        row = [today, item["repo"], item["slug"], item["installs"], item["url"]]
        key = (today, item["repo"], item["slug"])
        existing_num = row_index.get(key)
        if existing_num is not None:
            updates.append(
                (f"'{SKILLS_LOG_TAB}'!A{existing_num}:E{existing_num}", [row])
            )
        else:
            appends.append(row)

    sheets.batch_update_values(updates)
    sheets.append_values(f"'{SKILLS_LOG_TAB}'!A:E", appends)
    return len(updates), len(appends)


def sync_ar_pulls_tab(
    sheets: SheetsClient, rows: list[list[Any]]
) -> tuple[int, int]:
    """Idempotently upsert Artifact Registry pulls by (pull_date, recipe_name).

    Never clears the tab so manual backfills, historical daily rows, and
    downstream SUMIF formulas stay intact even when BigQuery returns 0 rows.
    """
    existing = sheets.get_values(f"'{AR_PULLS_TAB}'!A:B")
    if not existing:
        sheets.update_values(f"'{AR_PULLS_TAB}'!A1:D1", [AR_PULLS_HEADER])
        existing = [AR_PULLS_HEADER[:2]]

    if not rows:
        return 0, 0

    row_index: dict[tuple[str, str], int] = {}
    for idx in range(1, len(existing)):
        r = existing[idx]
        if len(r) < 2:
            continue
        key = (_normalize_sheet_date(r[0]), str(r[1]).strip())
        row_index[key] = idx + 1

    updates: list[tuple[str, list[list[Any]]]] = []
    appends: list[list[Any]] = []
    for row in rows:
        if len(row) != 4:
            continue
        key = (_normalize_sheet_date(row[0]), str(row[1]).strip())
        existing_num = row_index.get(key)
        if existing_num is not None:
            updates.append(
                (f"'{AR_PULLS_TAB}'!A{existing_num}:D{existing_num}", [row])
            )
        else:
            appends.append(row)

    sheets.batch_update_values(updates)
    sheets.append_values(f"'{AR_PULLS_TAB}'!A:D", appends)
    return len(updates), len(appends)


def main() -> int:
    env_values = {
        name: os.environ.get(name, "").strip() for name in REQUIRED_ENV_VARS
    }
    missing = [name for name, value in env_values.items() if not value]
    if missing:
        print(
            "Error: missing required environment variables: "
            f"{', '.join(missing)}",
            file=sys.stderr,
        )
        return 1

    sheet_id = env_values["TELEMETRY_SHEET_ID"]
    access_token = env_values["GOOGLE_ACCESS_TOKEN"]
    repo = env_values["GITHUB_REPOSITORY"]
    project_id = env_values["GOOGLE_CLOUD_PROJECT"]
    dataset_id = env_values["BIGQUERY_DATASET"]
    table_id = env_values["BIGQUERY_TABLE"]
    github_token = (
        os.environ.get("TELEMETRY_TRAFFIC_TOKEN", "").strip()
        or os.environ.get("GITHUB_TOKEN", "").strip()
        or None
    )

    today = _pacific_today()
    sheets = SheetsClient(sheet_id, access_token)
    errors: list[str] = []

    try:
        gh_metrics = fetch_github_metrics(repo, github_token)
        gh_action = upsert_github_log(sheets, today, gh_metrics)
        print(
            f"GitHub Historical Log ({today}): {gh_action} "
            f"(stars={gh_metrics['stars']}, forks={gh_metrics['forks']}, "
            f"open_prs={gh_metrics['open_prs']}, open_issues={gh_metrics['open_issues']})"
        )
    except Exception as exc:
        msg = f"GitHub sync failed: {exc}"
        print(f"Error: {msg}", file=sys.stderr)
        errors.append(msg)

    try:
        skills = fetch_skills_sh_metrics()
        updated_skills, appended_skills = upsert_skills_log(
            sheets, today, skills
        )
        print(
            f"Skills.sh Live Log ({today}): updated={updated_skills}, "
            f"appended={appended_skills}, total={len(skills)}"
        )
    except Exception as exc:
        msg = f"Skills.sh sync failed: {exc}"
        print(f"Error: {msg}", file=sys.stderr)
        errors.append(msg)

    ar_rows: list[list[Any]] = []
    try:
        bq_rows = fetch_aggregated_ar_pulls(
            project_id, dataset_id, table_id, access_token
        )
        if not bq_rows:
            print(
                "Warning: Artifact Registry BigQuery audit query returned 0 rows "
                "(DATA_READ audit logs are suppressed on public allUsers repos)"
            )
        ar_rows.extend(bq_rows)
    except Exception as exc:
        msg = f"Artifact Registry BigQuery sync failed: {exc}"
        print(f"Error: {msg}", file=sys.stderr)
        errors.append(msg)

    ar_repo = (
        os.environ.get("AR_REPOSITORY_ID", DEFAULT_AR_REPOSITORY).strip()
        or DEFAULT_AR_REPOSITORY
    )
    try:
        monitoring_rows = fetch_monitoring_ar_pulls(
            project_id, access_token, repository_id=ar_repo
        )
        ar_rows.extend(monitoring_rows)
    except Exception as exc:
        msg = f"Artifact Registry Cloud Monitoring sync failed: {exc}"
        print(f"Error: {msg}", file=sys.stderr)
        errors.append(msg)

    try:
        updated_ar, appended_ar = sync_ar_pulls_tab(sheets, ar_rows)
        print(
            f"Artifact Registry Pulls: updated={updated_ar}, "
            f"appended={appended_ar}, total_input={len(ar_rows)}"
        )
    except Exception as exc:
        msg = f"Artifact Registry sheet upsert failed: {exc}"
        print(f"Error: {msg}", file=sys.stderr)
        errors.append(msg)

    return 1 if errors else 0


if __name__ == "__main__":
    raise SystemExit(main())
