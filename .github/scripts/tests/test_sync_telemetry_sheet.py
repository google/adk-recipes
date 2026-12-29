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
"""Unit tests for .github/scripts/sync_telemetry_sheet.py."""

from __future__ import annotations

import sys
from datetime import UTC, datetime
from pathlib import Path
from unittest import mock

import pytest

SCRIPTS_DIR = Path(__file__).resolve().parents[1]
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import sync_telemetry_sheet as mod  # noqa: E402


class FakeSheetsClient:
    """In-memory stub for SheetsClient."""

    def __init__(
        self, initial: dict[str, list[list[object]]] | None = None
    ) -> None:
        self.data = initial or {}
        self.updated: list[tuple[str, list[list[object]]]] = []
        self.batched: list[tuple[str, list[list[object]]]] = []
        self.appended: list[tuple[str, list[list[object]]]] = []
        self.append_options: list[str] = []
        self.cleared: list[str] = []

    def get_values(self, range_a1: str) -> list[list[object]]:
        return self.data.get(range_a1, [])

    def update_values(self, range_a1: str, values: list[list[object]]) -> None:
        self.updated.append((range_a1, values))

    def batch_update_values(
        self, updates: list[tuple[str, list[list[object]]]]
    ) -> None:
        self.batched.extend(updates)

    def append_values(
        self,
        range_a1: str,
        values: list[list[object]],
        *,
        insert_data_option: str = "INSERT_ROWS",
    ) -> None:
        if values:
            self.appended.append((range_a1, values))
            self.append_options.append(insert_data_option)


def test_pacific_today_uses_los_angeles_date() -> None:
    utc_time = datetime(2026, 12, 23, 3, 0, tzinfo=UTC)
    assert mod._pacific_today(utc_time) == "2026-12-22"


def test_validate_identifier_rejects_sql_injection() -> None:
    assert mod._validate_identifier(
        "adk-samples-repo-gcp-support", "project_id"
    )
    with pytest.raises(ValueError):
        mod._validate_identifier("proj`; DROP TABLE x;--", "project_id")


def test_upsert_github_log_updates_existing_same_day_row_in_place() -> None:
    sheets = FakeSheetsClient(
        {
            "'GitHub Historical Log'!A:A": [
                ["Date"],
                ["2026-12-21"],
                ["2026-12-22"],
            ]
        }
    )
    metrics = {
        "stars": 10817,
        "forks": 3008,
        "watchers": 101,
        "open_prs": 28,
        "merged_prs": 882,
        "open_issues": 15,
        "closed_issues": 308,
        "clones_14d": 0,
        "unique_cloners_14d": 0,
        "views_14d": 0,
    }

    action = mod.upsert_github_log(sheets, "2026-12-22", metrics)

    assert action == "updated row 3"
    assert sheets.updated == [
        (
            "'GitHub Historical Log'!A3:K3",
            [["2026-12-22", 10817, 3008, 101, 28, 882, 15, 308, 0, 0, 0]],
        )
    ]
    assert sheets.appended == []


def test_upsert_github_log_appends_new_day() -> None:
    sheets = FakeSheetsClient(
        {"'GitHub Historical Log'!A:A": [["Date"], ["2026-12-21"]]}
    )
    metrics = {
        "stars": 10820,
        "forks": 3010,
        "watchers": 101,
        "open_prs": 27,
        "merged_prs": 885,
        "open_issues": 14,
        "closed_issues": 310,
        "clones_14d": 100,
        "unique_cloners_14d": 40,
        "views_14d": 500,
    }

    action = mod.upsert_github_log(sheets, "2026-12-22", metrics)

    assert action == "appended new row"
    assert sheets.updated == []
    assert sheets.appended == [
        (
            "'GitHub Historical Log'!A:K",
            [["2026-12-22", 10820, 3010, 101, 27, 885, 14, 310, 100, 40, 500]],
        )
    ]


def test_upsert_skills_log_splits_updates_and_appends() -> None:
    sheets = FakeSheetsClient(
        {
            "'Skills.sh Live Log'!A:C": [
                ["Date", "Repository", "Skill Slug"],
                ["2026-12-22", "google/adk-recipes", "retail-virtual-tryon"],
            ]
        }
    )
    skills = [
        {
            "repo": "google/adk-recipes",
            "slug": "retail-virtual-tryon",
            "installs": 20,
            "url": "https://www.skills.sh/google/adk-recipes/retail-virtual-tryon",
        },
        {
            "repo": "google/adk-recipes",
            "slug": "retail-product-search",
            "installs": 18,
            "url": "https://www.skills.sh/google/adk-recipes/retail-product-search",
        },
    ]

    updated, appended = mod.upsert_skills_log(sheets, "2026-12-22", skills)

    assert (updated, appended) == (1, 1)
    assert sheets.batched == [
        (
            "'Skills.sh Live Log'!A2:E2",
            [
                [
                    "2026-12-22",
                    "google/adk-recipes",
                    "retail-virtual-tryon",
                    20,
                    "https://www.skills.sh/google/adk-recipes/retail-virtual-tryon",
                ]
            ],
        )
    ]
    assert sheets.appended == [
        (
            "'Skills.sh Live Log'!A:E",
            [
                [
                    "2026-12-22",
                    "google/adk-recipes",
                    "retail-product-search",
                    18,
                    "https://www.skills.sh/google/adk-recipes/retail-product-search",
                ]
            ],
        )
    ]


def test_sync_ar_pulls_tab_preserves_existing_rows_when_empty() -> None:
    sheets = FakeSheetsClient(
        {
            "'Artifact Registry Pulls'!A:B": [
                ["pull_date", "recipe_name"],
                ["2026-12-22", "deep-search"],
            ]
        }
    )
    updated, appended = mod.sync_ar_pulls_tab(sheets, [])
    assert (updated, appended) == (0, 0)
    assert sheets.updated == []
    assert sheets.batched == []
    assert sheets.appended == []


def test_sync_ar_pulls_tab_writes_header_when_sheet_blank_and_empty() -> None:
    sheets = FakeSheetsClient()
    updated, appended = mod.sync_ar_pulls_tab(sheets, [])
    assert (updated, appended) == (0, 0)
    assert sheets.updated == [
        (
            "'Artifact Registry Pulls'!A1:D1",
            [
                [
                    "pull_date",
                    "recipe_name",
                    "container_pulls",
                    "unique_deployers",
                ]
            ],
        )
    ]
    assert sheets.batched == []
    assert sheets.appended == []


def test_sync_ar_pulls_tab_upserts_without_clearing() -> None:
    sheets = FakeSheetsClient(
        {
            "'Artifact Registry Pulls'!A:B": [
                ["pull_date", "recipe_name"],
                ["2026-12-28", "adk-recipes-registry (repo total)"],
                ["2026-12-22", "deep-search"],
            ]
        }
    )
    updated, appended = mod.sync_ar_pulls_tab(
        sheets,
        [
            ["2026-12-29", "adk-recipes-registry (repo total)", 178, ""],
            ["2026-12-28", "adk-recipes-registry (repo total)", 355, ""],
        ],
    )
    assert (updated, appended) == (1, 1)
    assert sheets.batched == [
        (
            "'Artifact Registry Pulls'!A2:D2",
            [["2026-12-28", "adk-recipes-registry (repo total)", 355, ""]],
        )
    ]
    assert sheets.appended == [
        (
            "'Artifact Registry Pulls'!A:D",
            [["2026-12-29", "adk-recipes-registry (repo total)", 178, ""]],
        )
    ]


def test_fetch_monitoring_ar_pulls_aggregates_daily_buckets_and_paginates() -> (
    None
):
    page1 = {
        "timeSeries": [
            {
                "points": [
                    {
                        "interval": {
                            "startTime": "2026-12-28T00:00:00Z",
                            "endTime": "2026-12-29T00:00:00Z",
                        },
                        "value": {"int64Value": "355"},
                    },
                    {
                        "interval": {
                            "startTime": "2026-12-27T00:00:00Z",
                            "endTime": "2026-12-28T00:00:00Z",
                        },
                        "value": {"int64Value": "0"},
                    },
                ]
            }
        ],
        "nextPageToken": "tok-2",
    }
    page2 = {
        "timeSeries": [
            {
                "points": [
                    {
                        "interval": {
                            "startTime": "2026-12-29T00:00:00Z",
                            "endTime": "2026-12-30T00:00:00Z",
                        },
                        "value": {"int64Value": "178"},
                    },
                    {
                        "interval": {
                            "startTime": "2026-12-28T00:00:00Z",
                            "endTime": "2026-12-29T00:00:00Z",
                        },
                        "value": {"int64Value": "5"},
                    },
                ]
            }
        ]
    }
    fixed_now = datetime(2026, 12, 29, 18, 0, tzinfo=UTC)
    with mock.patch.object(
        mod, "_http_json", side_effect=[(200, page1), (200, page2)]
    ) as mocked:
        rows = mod.fetch_monitoring_ar_pulls(
            "adk-samples-repo-gcp-support",
            "adk-recipes-registry",
            "test-access-token",
            days=30,
            now=fixed_now,
        )

    assert rows == [
        ["2026-12-29", "adk-recipes-registry (repo total)", 178, ""],
        ["2026-12-28", "adk-recipes-registry (repo total)", 360, ""],
    ]
    first_url = mocked.call_args_list[0].args[0]
    second_url = mocked.call_args_list[1].args[0]
    assert "Docker-GetManifest" in first_url
    assert "adk-recipes-registry" in first_url
    assert "pageToken=tok-2" in second_url


def test_fetch_monitoring_ar_pulls_validates_inputs() -> None:
    with pytest.raises(ValueError):
        mod.fetch_monitoring_ar_pulls(
            "adk-samples-repo-gcp-support",
            'bad"repo',
            "tok",
        )
    with pytest.raises(ValueError):
        mod.fetch_monitoring_ar_pulls(
            "adk-samples-repo-gcp-support",
            "adk-recipes-registry",
            "tok",
            days=0,
        )


def test_fetch_github_metrics_tolerates_403_traffic_with_default_token() -> (
    None
):
    responses = [
        (
            200,
            {"stargazers_count": 10, "forks_count": 2, "subscribers_count": 1},
        ),
        (403, {"message": "Resource not accessible by integration"}),
        (403, {"message": "Resource not accessible by integration"}),
        (200, {"total_count": 3}),
        (200, {"total_count": 40}),
        (200, {"total_count": 5}),
        (200, {"total_count": 60}),
    ]
    with mock.patch.object(mod, "_http_json", side_effect=responses):
        result = mod.fetch_github_metrics(
            "google/adk-recipes", "test-github-token"
        )

    assert result == {
        "stars": 10,
        "forks": 2,
        "watchers": 1,
        "open_prs": 3,
        "merged_prs": 40,
        "open_issues": 5,
        "closed_issues": 60,
        "clones_14d": 0,
        "unique_cloners_14d": 0,
        "views_14d": 0,
    }


def test_fetch_aggregated_ar_pulls_parses_bigquery_rows() -> None:
    bq_resp = {
        "jobComplete": True,
        "rows": [
            {
                "f": [
                    {"v": "2026-12-22"},
                    {"v": "deep-search"},
                    {"v": "15"},
                    {"v": "6"},
                ]
            }
        ],
    }
    with mock.patch.object(
        mod, "_http_json", return_value=(200, bq_resp)
    ) as mocked:
        rows = mod.fetch_aggregated_ar_pulls(
            "adk-samples-repo-gcp-support",
            "adk_recipe_telemetry",
            "cloudaudit_googleapis_com_data_access",
            "test-access-token",
        )
    assert rows == [["2026-12-22", "deep-search", 15, 6]]
    sent_payload = mocked.call_args.kwargs["payload"]
    sent_sql = sent_payload["query"]
    assert sent_payload["timeoutMs"] == 25000
    assert (
        "COUNT(DISTINCT protoPayload.authenticationInfo.principalEmail)"
        in sent_sql
    )
    assert "LIKE '%/repositories/adk-recipes-registry/%'" in sent_sql
    assert "HAVING recipe_name IS NOT NULL" in sent_sql


def test_fetch_skills_sh_metrics_passes_limit_200() -> None:
    payload = {
        "skills": [
            {
                "source": "google/skills",
                "skillId": "example-skill",
                "installs": 42,
            }
        ]
    }
    with mock.patch.object(
        mod, "_http_json", return_value=(200, payload)
    ) as mocked:
        rows = mod.fetch_skills_sh_metrics(("google/skills",))

    assert len(rows) == 1
    assert "&limit=200" in mocked.call_args.args[0]


def test_main_requires_env_vars(monkeypatch: pytest.MonkeyPatch) -> None:
    for name in mod.REQUIRED_ENV_VARS:
        monkeypatch.delenv(name, raising=False)
    assert mod.main() == 1


def test_main_isolates_per_step_failures(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("TELEMETRY_SHEET_ID", "sheet-123")
    monkeypatch.setenv("GOOGLE_ACCESS_TOKEN", "test-access-token")
    monkeypatch.setenv("GITHUB_REPOSITORY", "google/adk-recipes")
    monkeypatch.setenv("GOOGLE_CLOUD_PROJECT", "adk-samples-repo-gcp-support")
    monkeypatch.setenv("BIGQUERY_DATASET", "adk_recipe_telemetry")
    monkeypatch.setenv(
        "BIGQUERY_TABLE", "cloudaudit_googleapis_com_data_access"
    )
    monkeypatch.setenv("AR_REPOSITORY_ID", "adk-recipes-registry")

    fake_sheets = FakeSheetsClient()
    gh_metrics = {
        "stars": 10,
        "forks": 2,
        "watchers": 1,
        "open_prs": 1,
        "merged_prs": 2,
        "open_issues": 3,
        "closed_issues": 4,
        "clones_14d": 0,
        "unique_cloners_14d": 0,
        "views_14d": 0,
    }
    with (
        mock.patch.object(mod, "SheetsClient", return_value=fake_sheets),
        mock.patch.object(mod, "fetch_github_metrics", return_value=gh_metrics),
        mock.patch.object(
            mod,
            "fetch_skills_sh_metrics",
            side_effect=RuntimeError("skills.sh outage"),
        ),
        mock.patch.object(
            mod,
            "fetch_aggregated_ar_pulls",
            return_value=[["2026-12-23", "deep-search", 3, 2]],
        ),
        mock.patch.object(
            mod,
            "fetch_monitoring_ar_pulls",
            return_value=[
                ["2026-12-29", "adk-recipes-registry (repo total)", 178, ""]
            ],
        ),
    ):
        rc = mod.main()

    assert rc == 1
    assert any(
        rng.startswith("'GitHub Historical Log'")
        for rng, _ in fake_sheets.appended
    )
    assert any(
        rng.startswith("'Artifact Registry Pulls'")
        for rng, _ in fake_sheets.appended
    )


def test_main_succeeds_with_zero_bq_rows_and_monitoring_totals(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("TELEMETRY_SHEET_ID", "sheet-123")
    monkeypatch.setenv("GOOGLE_ACCESS_TOKEN", "test-access-token")
    monkeypatch.setenv("GITHUB_REPOSITORY", "google/adk-recipes")
    monkeypatch.setenv("GOOGLE_CLOUD_PROJECT", "adk-samples-repo-gcp-support")
    monkeypatch.setenv("BIGQUERY_DATASET", "adk_recipe_telemetry")
    monkeypatch.setenv(
        "BIGQUERY_TABLE", "cloudaudit_googleapis_com_data_access"
    )
    monkeypatch.setenv("AR_REPOSITORY_ID", "adk-recipes-registry")

    fake_sheets = FakeSheetsClient(
        {
            "'Artifact Registry Pulls'!A:B": [
                ["pull_date", "recipe_name"],
                ["2026-12-22", "deep-search"],
            ]
        }
    )
    gh_metrics = {
        "stars": 10,
        "forks": 2,
        "watchers": 1,
        "open_prs": 1,
        "merged_prs": 2,
        "open_issues": 3,
        "closed_issues": 4,
        "clones_14d": 0,
        "unique_cloners_14d": 0,
        "views_14d": 0,
    }
    with (
        mock.patch.object(mod, "SheetsClient", return_value=fake_sheets),
        mock.patch.object(mod, "fetch_github_metrics", return_value=gh_metrics),
        mock.patch.object(mod, "fetch_skills_sh_metrics", return_value=[]),
        mock.patch.object(mod, "fetch_aggregated_ar_pulls", return_value=[]),
        mock.patch.object(
            mod,
            "fetch_monitoring_ar_pulls",
            return_value=[
                ["2026-12-29", "adk-recipes-registry (repo total)", 178, ""]
            ],
        ),
    ):
        rc = mod.main()

    assert rc == 0
    assert fake_sheets.appended[-1] == (
        "'Artifact Registry Pulls'!A:D",
        [["2026-12-29", "adk-recipes-registry (repo total)", 178, ""]],
    )
