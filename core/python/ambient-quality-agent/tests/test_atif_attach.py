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

"""Attaching an agent whose trajectories are ATIF files (`atif_files`).

Covers the four `Config` rules, the access check through a fake
`TrajectorySource` and a real one over a temporary directory, the bucket grant
for a denied read, the CLI flags, the selector refusals, and
`describe_telemetry`. No test reads Cloud Storage: GCS reads are faked at the
source.
"""

from __future__ import annotations

import asyncio
import dataclasses
import datetime as dt
import json
import os
import pathlib
import re
import shutil
import time
import types
from collections.abc import Iterator, Sequence
from typing import Any

import click
import pytest
from ambient_quality_agent.config import Config, ObservedAgentConfig
from ambient_quality_agent.core import chat_agent, skill_toolset
from ambient_quality_agent.core.investigation import preview
from ambient_quality_agent.tools.ingestion import selector, starter
from ambient_quality_agent.tools.ingestion.atif_files import ObjectReadError
from ambient_quality_agent.tools.ingestion.atif_source import (
    ATIF_ROOT_RULE,
    AtifFileSource,
    build_glob_pattern,
    is_root_trajectory_key,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    ExternalAttachment,
    FailedDocument,
    LoadedDocument,
    SampledKey,
    WindowCount,
)
from ambient_quality_agent.tools.objects import store as objects
from ambient_quality_agent.tools.objects.gcs_store import GcsObjectStore
from ambient_quality_agent.tools.observed_agent_config import (
    access_check,
    commands,
    effective_config,
)
from ambient_quality_agent.tools.telemetry import describe
from ambient_quality_cli import aqua_cli, discovery
from ambient_quality_cli import grants as grants_lib
from ambient_quality_shared import grant_commands
from ambient_quality_shared.access_checks import is_refusing_check
from ambient_quality_shared.atif_uri import parse_atif_uri

from .conftest import FakeGcsClient, StateContext, make_config

FIXTURES = pathlib.Path(__file__).parent / "fixtures" / "atif"
VALID_DOCUMENT = FIXTURES / "complete_v1_7.atif.json"
NOW = dt.datetime(2026, 9, 15, 12, tzinfo=dt.UTC)
SA = "aqua@aqua-host.iam.gserviceaccount.com"
PREFIX = "gs://acme-runs/billing"


def _atif_config(**overrides: Any) -> Config:
    fields: dict[str, Any] = {
        "telemetry_ingestion_source": "atif_files",
        "telemetry_dataset": "",
        "telemetry_table": "",
        "atif_uri": PREFIX,
    }
    fields.update(overrides)
    return make_config(**fields)


def _agent(**overrides: Any) -> ObservedAgentConfig:
    fields: dict[str, Any] = {
        "observed_agent_name": "billing",
        "telemetry_ingestion_source": "atif_files",
        "telemetry_dataset": "",
        "telemetry_table": "",
        "atif_uri": PREFIX,
    }
    fields.update(overrides)
    return ObservedAgentConfig(**fields)


# --- the four Config rules ---------------------------------------------------


def test_atif_files_requires_atif_uri() -> None:
    with pytest.raises(ValueError, match="requires atif_uri"):
        _atif_config(atif_uri="")


def test_atif_files_requires_session_review() -> None:
    with pytest.raises(ValueError, match="requires quality_analysis_mode"):
        _atif_config(quality_analysis_mode="eval_service")


def test_atif_files_refuses_verification() -> None:
    with pytest.raises(ValueError, match="insights_verification_enabled"):
        _atif_config(insights_verification_enabled=True)


@pytest.mark.parametrize("setting", [None, False])
def test_atif_files_accepts_verification_left_off(setting: bool | None) -> None:
    assert (
        _atif_config(insights_verification_enabled=setting).atif_uri == PREFIX
    )


def test_a_local_atif_uri_requires_a_standalone_run() -> None:
    with pytest.raises(ValueError, match="only a standalone AQuA"):
        _atif_config(atif_uri="/home/dev/runs")


def test_a_local_atif_uri_is_accepted_in_a_standalone_run() -> None:
    config = _atif_config(atif_uri="/home/dev/runs", standalone=True)

    assert config.atif_uri == "/home/dev/runs"


def test_the_rules_hold_when_a_config_is_rebuilt_at_run_time() -> None:
    """`effective_config` and the durable boundary rebuild with `replace`."""
    config = _atif_config()

    with pytest.raises(ValueError, match="requires quality_analysis_mode"):
        dataclasses.replace(config, quality_analysis_mode="eval_service")
    with pytest.raises(ValueError, match="requires atif_uri"):
        config.copy_with_agent(_agent(atif_uri=""))


def test_the_rules_leave_other_sources_alone() -> None:
    config = make_config(
        quality_analysis_mode="eval_service",
        insights_verification_enabled=True,
        atif_uri="/somewhere",
    )

    assert config.telemetry_ingestion_source == "big_query"


# --- the access check, through a fake source ---------------------------------


class _FakeSource:
    """A `TrajectorySource` holding canned answers."""

    def __init__(
        self,
        *,
        keys: Sequence[str] = ("t-001.atif.json",),
        loaded: Sequence[LoadedDocument | FailedDocument] = (),
        list_error: Exception | None = None,
        truncated: bool = False,
    ) -> None:
        self.keys = list(keys)
        self.loaded = list(loaded)
        self.list_error = list_error
        self.truncated = truncated
        self.windows: list[tuple[dt.datetime, dt.datetime]] = []

    def count_trajectories(
        self, start: dt.datetime, end: dt.datetime
    ) -> WindowCount:
        self.windows.append((start, end))
        if self.list_error is not None:
            raise self.list_error
        return WindowCount(len(self.keys), truncated=self.truncated)

    def list_trajectory_keys(
        self,
        start: dt.datetime,
        end: dt.datetime,
        limit: int,
        *,
        sampling_seed: str | None = None,
    ) -> list[SampledKey]:
        del start, end, sampling_seed
        return [SampledKey(key=key) for key in self.keys[:limit]]

    def load_trajectories(
        self, keys: Sequence[str]
    ) -> Iterator[LoadedDocument | FailedDocument]:
        return iter(loaded for loaded in self.loaded if loaded.key in keys)

    def read_attachment(self, location: ExternalAttachment) -> bytes:
        raise AssertionError("the check reads no attachment")


def _loaded(
    document: Any = None, *, error: str | None = None
) -> LoadedDocument | FailedDocument:
    if error is not None or document is None:
        return FailedDocument(
            key="t-001.atif.json",
            reason=error or "could not load the document",
            source_uri=f"{PREFIX}/t-001.atif.json",
        )
    return LoadedDocument(
        key="t-001.atif.json",
        document=document,
        source_uri=f"{PREFIX}/t-001.atif.json",
    )


def _check(
    source: _FakeSource,
    monkeypatch: pytest.MonkeyPatch,
    agent: ObservedAgentConfig | None = None,
) -> dict[str, dict[str, Any]]:
    monkeypatch.setattr(access_check, "resolve_service_account", lambda: SA)
    result = access_check.check_access(
        agent or _agent(),
        project_id="aqua-host",
        source_factory=lambda _agent: source,
        now=NOW,
    )
    assert result["service_account"] == SA
    return {check["name"]: check for check in result["checks"]}


def test_a_readable_prefix_with_a_valid_root_passes(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(
        loaded=[_loaded(json.loads(VALID_DOCUMENT.read_text()))]
    )

    checks = _check(source, monkeypatch)

    assert list(checks) == ["prefix", "document"]
    assert checks["prefix"]["status"] == access_check.PASSED
    assert checks["prefix"]["target"] == PREFIX
    assert checks["prefix"]["detail"] == (
        "1 root ATIF document(s) in the last 7 day(s)."
    )
    assert checks["document"]["status"] == access_check.PASSED
    assert checks["document"]["target"] == f"{PREFIX}/t-001.atif.json"
    # The lookback window ends now.
    assert source.windows == [(NOW - dt.timedelta(days=7), NOW)]


def test_a_denied_prefix_is_reported_for_a_grant(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(
        list_error=ObjectReadError(
            "403", "Could not read the prefix: Forbidden"
        )
    )

    checks = _check(source, monkeypatch)

    assert checks["prefix"]["status"] == access_check.DENIED
    assert checks["document"]["status"] == access_check.SKIPPED


def test_a_missing_prefix_refuses_the_attach(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(
        list_error=ObjectReadError("404", "Could not read the prefix: NotFound")
    )

    checks = _check(source, monkeypatch)

    assert checks["prefix"]["status"] == access_check.MISSING
    assert commands._refuses_table(list(checks.values()))


def test_a_prefix_that_fails_otherwise_refuses_the_attach(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(
        list_error=ObjectReadError(None, "Could not read the prefix: Timeout")
    )

    checks = _check(source, monkeypatch)

    assert checks["prefix"]["status"] == access_check.ERROR
    assert commands._refuses_table(list(checks.values()))


def test_an_empty_window_lets_the_attach_go_ahead(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    checks = _check(_FakeSource(keys=[]), monkeypatch)

    assert checks["prefix"]["status"] == access_check.EMPTY
    assert "default rule" in checks["prefix"]["detail"]
    assert checks["document"]["status"] == access_check.SKIPPED
    assert not commands._refuses_table(list(checks.values()))


def test_an_empty_window_names_the_glob(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    checks = _check(
        _FakeSource(keys=[]),
        monkeypatch,
        _agent(atif_glob="*/trajectory.atif.json"),
    )

    assert "'*/trajectory.atif.json'" in checks["prefix"]["detail"]


def test_an_invalid_root_is_reported_without_refusing_the_attach(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(loaded=[_loaded({"schema_version": "ATIF-v1.7"})])

    checks = _check(source, monkeypatch)

    assert checks["prefix"]["status"] == access_check.PASSED
    assert checks["document"]["status"] == access_check.ERROR
    assert checks["document"]["detail"].startswith(
        "1 of 1 checked documents were rejected; the first because "
    )
    assert "--atif-glob" in checks["document"]["detail"]
    assert not commands._refuses_table(list(checks.values()))
    assert aqua_cli._validate_access({"checks": list(checks.values())}) == ""


def test_a_root_that_is_not_json_is_reported(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(loaded=[_loaded(error="invalid JSON")])

    checks = _check(source, monkeypatch)

    assert checks["document"]["status"] == access_check.ERROR
    assert "invalid JSON" in checks["document"]["detail"]


def test_a_denied_root_document_is_reported_for_a_grant(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FakeSource(loaded=[_loaded(error="read_error 403")])

    checks = _check(source, monkeypatch)

    assert checks["document"]["status"] == access_check.DENIED
    assert not commands._refuses_table(list(checks.values()))


def test_an_atif_glob_the_source_refuses_is_an_error(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def refuse(_agent: ObservedAgentConfig) -> Any:
        raise ValueError("atif_glob '[z-a]' is not valid: bad range.")

    monkeypatch.setattr(access_check, "resolve_service_account", lambda: SA)
    result = access_check.check_access(
        _agent(atif_glob="[z-a]"),
        project_id="aqua-host",
        source_factory=refuse,
        now=NOW,
    )

    prefix = result["checks"][0]
    assert prefix["status"] == access_check.ERROR
    assert "[z-a]" in prefix["detail"]


def test_the_default_source_lists_a_local_directory(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """End to end over `AtifFileSource`, with no fake in between."""
    runs = tmp_path / "runs"
    (runs / "trajectories").mkdir(parents=True)
    root = runs / "trajectories" / "t-001.atif.json"
    shutil.copy(VALID_DOCUMENT, root)
    (runs / "notes.json").write_text("{}")
    stamp = (NOW - dt.timedelta(days=1)).timestamp()
    os.utime(root, (stamp, stamp))
    monkeypatch.setattr(access_check, "resolve_service_account", lambda: "")

    result = access_check.check_access(
        _agent(atif_uri=str(runs)), project_id="aqua-host", now=NOW
    )

    checks = {check["name"]: check for check in result["checks"]}
    assert checks["prefix"]["status"] == access_check.PASSED
    assert checks["prefix"]["detail"].startswith("1 root ATIF document(s)")
    assert checks["document"]["status"] == access_check.PASSED
    assert checks["document"]["target"] == str(root)


def test_the_default_source_reports_a_missing_directory(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(access_check, "resolve_service_account", lambda: "")

    result = access_check.check_access(
        _agent(atif_uri=str(tmp_path / "nowhere")),
        project_id="aqua-host",
        now=NOW,
    )

    assert result["checks"][0]["status"] == access_check.MISSING


def test_read_table_settings_reads_nothing_for_atif_files() -> None:
    """A table left over from an earlier source must not move the agent back."""

    def refuse(*_args: Any) -> Any:
        raise AssertionError("no table is read")

    settings = access_check.read_table_settings(
        _agent(telemetry_dataset="old_dataset", telemetry_table="events"),
        project_id="aqua-host",
        fetcher_factory=refuse,
    )

    assert settings == []


def test_precheck_selector_refuses_without_a_read() -> None:
    def refuse(*_args: Any) -> Any:
        raise AssertionError("no fetcher is built")

    result = access_check.precheck_selector(
        _agent(investigation_selector_sql="SELECT 1"),
        project_id="aqua-host",
        fetcher_factory=refuse,
    )

    assert result.rejection is not None
    assert (
        result.rejection.reason
        is selector.RejectionReason.SOURCE_TAKES_NO_SELECTOR
    )


def test_the_default_fetcher_is_not_built_for_atif_files() -> None:
    with pytest.raises(ValueError, match="no telemetry table"):
        access_check._create_default_fetcher(_agent(), "aqua-host")


# --- the grant for a denied read ---------------------------------------------


def _denied(name: str, target: str) -> dict[str, Any]:
    return {"name": name, "status": "denied", "target": target, "detail": ""}


def test_a_denied_prefix_maps_to_object_viewer_on_the_whole_bucket() -> None:
    grants, ungranted = grant_commands.build_grants(
        {"service_account": SA, "checks": [_denied("prefix", PREFIX)]}
    )

    (grant,) = grants
    assert ungranted == []
    assert grant.resource == "gs://acme-runs"
    assert grant.role == "roles/storage.objectViewer"
    assert grant.checks == ("prefix",)
    assert grant.argv == (
        "gcloud",
        "storage",
        "buckets",
        "add-iam-policy-binding",
        "gs://acme-runs",
        f"--member=serviceAccount:{SA}",
        "--role=roles/storage.objectViewer",
        "--format=none",
    )
    assert "every object in gs://acme-runs" in grant.scope_note


def test_a_denied_prefix_and_document_share_one_grant() -> None:
    grants, _ = grant_commands.build_grants(
        {
            "service_account": SA,
            "checks": [
                _denied("prefix", PREFIX),
                _denied("document", f"{PREFIX}/t-001.atif.json"),
            ],
        }
    )

    (grant,) = grants
    assert grant.checks == ("prefix", "document")


def test_a_prefix_that_is_the_whole_bucket_needs_no_note() -> None:
    (grant,), _ = grant_commands.build_grants(
        {
            "service_account": SA,
            "checks": [_denied("prefix", "gs://acme-runs/")],
        }
    )

    assert grant.scope_note == ""


def test_a_denied_local_directory_gets_no_command() -> None:
    grants, ungranted = grant_commands.build_grants(
        {"service_account": SA, "checks": [_denied("prefix", "/home/dev/runs")]}
    )

    assert grants == []
    assert ungranted == ["/home/dev/runs"]


def test_the_attach_plan_says_the_grant_covers_the_whole_bucket() -> None:
    grants, _ = grant_commands.build_grants(
        {"service_account": SA, "checks": [_denied("prefix", PREFIX)]}
    )

    lines = grants_lib.render_grant_lines(grants, [], account=SA)

    assert lines[1].startswith(
        "  gcloud storage buckets add-iam-policy-binding"
    )
    assert lines[2] == (
        "    This grants read on every object in gs://acme-runs, not only on "
        "those under the attached prefix."
    )


def test_detach_revokes_the_bucket_grant() -> None:
    (grant,), _ = grant_commands.build_grants(
        {"service_account": SA, "checks": [_denied("prefix", PREFIX)]}
    )

    (revocation,), _ = grant_commands.build_revocations([grant.to_record()])

    assert revocation.argv[3] == "remove-iam-policy-binding"
    assert revocation.resource == "gs://acme-runs"


# --- attach on the engine ----------------------------------------------------


@pytest.fixture
def jobs(monkeypatch: pytest.MonkeyPatch) -> Config:
    """A deployment with a jobs bucket and no agent attached."""
    cfg = make_config(observed_agent_name="")
    monkeypatch.setattr(commands, "env_config", cfg)
    monkeypatch.setattr(effective_config, "env_config", cfg)
    effective_config.clear_cache()
    client = FakeGcsClient()
    store = GcsObjectStore("jobs-bucket", client_factory=lambda: client)
    monkeypatch.setattr(objects, "jobs_store_factory", lambda: store)
    return cfg


def _attach(**fields: Any) -> dict[str, Any]:
    return asyncio.run(
        commands.attach_agent(
            agent_name="billing", fields=fields, dry_run=False
        )
    )


def test_attach_stores_an_atif_prefix(jobs: Config) -> None:
    result = _attach(
        telemetry_ingestion_source="atif_files",
        atif_uri=PREFIX,
        atif_glob="*/trajectory.atif.json",
    )

    assert result["written"] is True
    changed = {c["field"]: c["after"] for c in result["changes"]}
    assert changed["atif_uri"] == PREFIX
    assert changed["atif_glob"] == "*/trajectory.atif.json"


@pytest.mark.parametrize(
    ("fields", "reason"),
    [
        ({}, "requires atif_uri"),
        ({"atif_uri": "/home/dev/runs"}, "only a standalone AQuA"),
        (
            {"atif_uri": PREFIX, "quality_analysis_mode": "eval_service"},
            "requires quality_analysis_mode",
        ),
        (
            {"atif_uri": PREFIX, "insights_verification_enabled": True},
            "insights_verification_enabled",
        ),
        ({"atif_uri": PREFIX, "atif_glob": "[z-a]"}, "atif_glob '[z-a]'"),
        ({"atif_uri": "gs://acme-runs/a//b"}, "is not valid"),
        ({"atif_uri": "GS://acme-runs/b"}, "is not valid"),
        ({"atif_uri": "s3://acme-runs/b"}, "is not valid"),
        ({"atif_uri": "gs://acme-runs/b?x=1"}, "is not valid"),
        ({"atif_uri": "gs://Bad_Bucket:9/b"}, "is not valid"),
    ],
)
def test_attach_refuses_what_atif_files_cannot_run(
    jobs: Config, fields: dict[str, Any], reason: str
) -> None:
    result = _attach(telemetry_ingestion_source="atif_files", **fields)

    assert reason in result["error"]


def test_attach_refuses_a_selector_on_atif_files(jobs: Config) -> None:
    result = _attach(
        telemetry_ingestion_source="atif_files",
        atif_uri=PREFIX,
        investigation_selector_sql=(
            "SELECT session_id AS target_id FROM `p.d.t` WHERE timestamp "
            "BETWEEN @window_start AND @window_end AND agent = @agent_name"
        ),
    )

    assert "source_takes_no_selector" in result["error"]
    assert "Clear the selector" in result["error"]
    assert "--selector-file" not in result["error"]


def test_attach_refuses_a_stored_selector_when_moving_to_atif_files(
    jobs: Config,
) -> None:
    sql = (
        "SELECT session_id AS target_id FROM `test-project.agent_analytics."
        "agent_events` WHERE timestamp BETWEEN @window_start AND @window_end "
        "AND agent = @agent_name"
    )
    assert _attach(investigation_selector_sql=sql)["written"] is True

    result = _attach(telemetry_ingestion_source="atif_files", atif_uri=PREFIX)

    assert "source_takes_no_selector" in result["error"]


def test_a_dry_run_checks_the_prefix(
    jobs: Config, monkeypatch: pytest.MonkeyPatch
) -> None:
    source = _FakeSource(loaded=[_loaded({"schema_version": "ATIF-v1.7"})])
    monkeypatch.setattr(
        access_check, "_create_default_source", lambda _agent: source
    )
    monkeypatch.setattr(access_check, "resolve_service_account", lambda: SA)

    plan = asyncio.run(
        commands.attach_agent(
            agent_name="billing",
            fields={
                "telemetry_ingestion_source": "atif_files",
                "atif_uri": PREFIX,
            },
            dry_run=True,
            check_access=True,
            fill_from_table=True,
        )
    )

    assert plan["filled"] == []
    assert [c["name"] for c in plan["access"]["checks"]] == [
        "prefix",
        "document",
    ]
    assert plan["access"]["checks"][1]["status"] == access_check.ERROR
    assert "error" not in plan


# --- the CLI flags -----------------------------------------------------------


def _flags(**given: Any) -> dict[str, Any]:
    flags = dict.fromkeys(
        ("telemetry_source", "atif_uri", "atif_glob", "selector_file"), None
    )
    flags["multi_turn_metrics"] = ()
    flags.update(given)
    return flags


def test_a_relative_atif_uri_is_sent_absolute(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.chdir(tmp_path)

    fields = aqua_cli._extract_requested_fields(_flags(atif_uri="./runs"))

    assert fields["atif_uri"] == str(tmp_path / "runs")


def test_a_home_relative_atif_uri_is_expanded(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("HOME", str(tmp_path))

    fields = aqua_cli._extract_requested_fields(_flags(atif_uri="~/runs"))

    assert fields["atif_uri"] == str(tmp_path / "runs")


def test_a_gcs_atif_uri_is_sent_as_given() -> None:
    fields = aqua_cli._extract_requested_fields(_flags(atif_uri=PREFIX))

    assert fields["atif_uri"] == PREFIX


def test_atif_uri_never_selects_the_source() -> None:
    fields = aqua_cli._extract_requested_fields(_flags(atif_uri=PREFIX))
    given = aqua_cli._extract_requested_fields(
        _flags(atif_uri=PREFIX, telemetry_source="atif_files")
    )

    assert fields == {"atif_uri": PREFIX}
    assert given["telemetry_ingestion_source"] == "atif_files"


def _serve_plan(
    monkeypatch: pytest.MonkeyPatch, plan: dict[str, Any]
) -> list[dict[str, Any]]:
    """Answer every attach route call with `plan`, recording the requests."""
    requests: list[dict[str, Any]] = []

    def fetch(_route: Any, payload: Any, **_target: Any) -> dict[str, Any]:
        requests.append(dict(payload))
        return plan

    monkeypatch.setattr(aqua_cli, "_fetch_agents_result", fetch)
    return requests


@pytest.mark.parametrize(
    ("args", "named"),
    [
        (["--atif-uri", PREFIX], "--atif-uri needs"),
        (["--atif-glob", "*/trajectory.atif.json"], "--atif-glob needs"),
        (
            ["--atif-uri", PREFIX, "--atif-glob", ""],
            "--atif-uri and --atif-glob need",
        ),
    ],
)
def test_an_atif_flag_without_the_source_is_refused(
    monkeypatch: pytest.MonkeyPatch, args: list[str], named: str
) -> None:
    from click.testing import CliRunner

    requests = _serve_plan(
        monkeypatch, {"attached": False, "stored_source": "big_query"}
    )

    result = CliRunner().invoke(
        aqua_cli.cli,
        ["attach", "billing", *args, "--dry-run", "--url", "http://x"],
    )

    assert result.exit_code == 2
    assert f"{named} --telemetry-source atif_files" in " ".join(
        result.output.split()
    )
    assert len(requests) == 1
    assert requests[0]["dry_run"] is True
    assert "check_access" not in requests[0]


def test_an_atif_flag_on_an_agent_stored_with_another_source_is_refused(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    _serve_plan(
        monkeypatch, {"attached": True, "stored_source": "cloud_logging"}
    )

    with pytest.raises(click.UsageError, match="--telemetry-source atif_files"):
        aqua_cli._check_atif_source_given(
            "billing",
            {"atif_uri": PREFIX},
            _flags(atif_uri=PREFIX),
            {"url": None, "resource": None},
        )


def test_an_atif_flag_without_an_agent_name_is_refused_without_a_call(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    requests = _serve_plan(
        monkeypatch, {"attached": True, "stored_source": "atif_files"}
    )

    with pytest.raises(click.UsageError, match="--atif-uri needs"):
        aqua_cli._check_atif_source_given(
            "",
            {"atif_uri": PREFIX},
            _flags(atif_uri=PREFIX),
            {"url": None, "resource": None},
        )
    assert requests == []


def test_reattaching_an_atif_agent_needs_no_source_flag(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    requests = _serve_plan(
        monkeypatch, {"attached": True, "stored_source": "atif_files"}
    )

    aqua_cli._check_atif_source_given(
        "billing",
        {"atif_uri": PREFIX},
        _flags(
            atif_uri=PREFIX,
            observed_agent_resource=(
                "projects/acme/locations/us-central1/reasoningEngines/123"
            ),
        ),
        {"url": None, "resource": None},
    )

    (request,) = requests
    assert request["fields"] == {
        "atif_uri": PREFIX,
        "observed_project_id": "acme",
    }
    assert "telemetry_ingestion_source" not in request["fields"]


@pytest.mark.parametrize(
    "flags",
    [
        _flags(atif_uri=PREFIX, telemetry_source="atif_files"),
        _flags(atif_glob="*/x.json", telemetry_source="atif_files"),
        _flags(atif_uri=""),
        _flags(),
    ],
)
def test_the_source_check_asks_nothing_when_it_has_nothing_to_refuse(
    monkeypatch: pytest.MonkeyPatch, flags: dict[str, Any]
) -> None:
    requests = _serve_plan(monkeypatch, {})

    aqua_cli._check_atif_source_given(
        "billing", {}, flags, {"url": None, "resource": None}
    )

    assert requests == []


def test_an_empty_atif_glob_is_sent_to_restore_the_rule() -> None:
    assert aqua_cli._extract_requested_fields(_flags(atif_glob="")) == {
        "atif_glob": ""
    }


def test_attach_has_both_flags_in_its_help() -> None:
    from click.testing import CliRunner

    result = CliRunner().invoke(aqua_cli.cli, ["attach", "--help"])

    assert result.exit_code == 0
    assert "--atif-uri" in result.output
    assert "--atif-glob" in result.output
    assert "atif_files" in result.output


@pytest.mark.parametrize(
    ("check", "phrase"),
    [
        ({"name": "prefix", "status": "missing"}, "Pass --atif-uri"),
        ({"name": "prefix", "status": "error"}, "listing"),
    ],
)
def test_the_cli_refuses_an_unusable_prefix(
    check: dict[str, Any], phrase: str
) -> None:
    refusal = aqua_cli._validate_access(
        {"checks": [{**check, "target": PREFIX, "detail": ""}]}
    )

    assert phrase in refusal


@pytest.mark.parametrize("status", ["empty", "denied"])
def test_the_cli_lets_an_empty_or_denied_prefix_through(status: str) -> None:
    assert (
        aqua_cli._validate_access(
            {"checks": [{"name": "prefix", "status": status, "target": PREFIX}]}
        )
        == ""
    )


def test_discovery_fills_no_table_field_for_atif_files() -> None:
    found = {
        "telemetry_dataset": discovery.DiscoveredValue("ds", "a sink"),
        "telemetry_payload_bucket": discovery.DiscoveredValue("b", "env"),
        "observed_deployment_name": discovery.DiscoveredValue("d", "engine"),
    }
    hints = {"telemetry_table": discovery.DiscoveredValue("t", "agents-cli")}

    resolved = discovery.resolve_attach_fields(
        {"telemetry_ingestion_source": "atif_files"}, found, hints
    )

    assert [r.field for r in resolved] == ["observed_deployment_name"]


# --- selectors refused in custom investigations and the chat tools -----------


def test_find_source_violation_refuses_only_atif_files() -> None:
    rejection = selector.find_source_violation("atif_files")

    assert rejection is not None
    assert rejection.reason is selector.RejectionReason.SOURCE_TAKES_NO_SELECTOR
    assert all(
        selector.find_source_violation(source) is None
        for source in ("big_query", "cloud_ops", "cloud_logging")
    )


def test_atif_files_has_no_starter_selector() -> None:
    assert (
        starter.build_starter_selector(
            "atif_files", project_id="p", dataset="", telemetry_table=""
        )
        == ""
    )


@pytest.fixture
def atif_attached(monkeypatch: pytest.MonkeyPatch) -> Config:
    config = _atif_config(observed_agent_name="billing")
    monkeypatch.setattr(effective_config, "load", lambda _state: config)

    def refuse(*_args: Any, **_kwargs: Any) -> Any:
        raise AssertionError("no fetcher is built")

    monkeypatch.setattr(preview, "fetcher_factory", refuse)
    return config


_SELECTOR = (
    "SELECT session_id AS target_id FROM `p.d.t` WHERE timestamp BETWEEN "
    "@window_start AND @window_end AND agent = @agent_name"
)


def test_a_custom_investigation_preview_refuses_a_selector(
    atif_attached: Config,
) -> None:
    result = asyncio.run(
        preview.preview_selector(StateContext(), selector_sql=_SELECTOR)
    )

    assert result.rejection is not None
    assert (
        result.rejection.reason
        is selector.RejectionReason.SOURCE_TAKES_NO_SELECTOR
    )


def test_a_custom_investigation_start_refuses_a_selector(
    atif_attached: Config,
) -> None:
    result = asyncio.run(
        preview.validate_selector(StateContext(), selector_sql=_SELECTOR)
    )

    assert result.rejection is not None
    assert (
        result.rejection.reason
        is selector.RejectionReason.SOURCE_TAKES_NO_SELECTOR
    )


@pytest.mark.parametrize(
    "tool",
    [
        chat_agent.preview_custom_investigation,
        chat_agent.start_custom_investigation,
    ],
)
def test_the_chat_tools_refuse_custom_investigations(
    atif_attached: Config, tool: Any
) -> None:
    result = asyncio.run(
        tool(
            StateContext(),  # type: ignore[arg-type]
            selector_sql=_SELECTOR,
            window_start="",
            window_end="",
        )
    )

    assert result == {
        "error": chat_agent.CUSTOM_INVESTIGATIONS_TAKE_NO_SELECTOR.format(
            source="atif_files"
        )
    }


# --- describe_telemetry ------------------------------------------------------


def test_describe_telemetry_describes_the_prefix_and_root_rule(
    atif_attached: Config, monkeypatch: pytest.MonkeyPatch
) -> None:
    def refuse(_config: Config) -> Any:
        raise AssertionError("no table is read")

    monkeypatch.setattr(describe, "client_factory", refuse)

    described = asyncio.run(describe.describe_telemetry(StateContext()))  # type: ignore[arg-type]

    assert described["source"] == "atif_files"
    assert described["atif_uri"] == PREFIX
    assert describe.ATIF_ROOT_RULE in described["root_rule"]
    assert "takes no selector" in described["selector"]
    assert (
        described["selector_recipes"]["file_path"] == "references/atif_files.md"
    )
    assert "table" not in described
    assert "columns" not in described


def test_describe_telemetry_names_the_glob(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    config = _atif_config(atif_glob="*/trajectory.atif.json")
    monkeypatch.setattr(effective_config, "load", lambda _state: config)

    described = asyncio.run(describe.describe_telemetry(StateContext()))  # type: ignore[arg-type]

    assert "'*/trajectory.atif.json'" in described["root_rule"]


# --- documented examples, URI and glob rules, and bounded reads --------------

REPO = pathlib.Path(__file__).parent.parent
_EXAMPLE_RE = re.compile(r"--atif-uri (\./\S+) --atif-glob '([^']+)'")


@pytest.mark.parametrize("doc", ["README.md", "docs/attach.md"])
def test_the_documented_local_example_finds_the_files(
    doc: str, tmp_path: pathlib.Path
) -> None:
    """The examples' layout: one trajectory.atif.json per run under ./runs."""
    path = REPO / doc
    if doc != "README.md" and not path.is_file():
        pytest.skip(f"{doc} is not included in the exported tree")
    examples = _EXAMPLE_RE.findall(path.read_text())
    assert examples, f"{doc} has no local --atif-uri example"
    for run in ("r1", "r2"):
        (tmp_path / "runs" / run).mkdir(parents=True)
        shutil.copy(
            VALID_DOCUMENT, tmp_path / "runs" / run / "trajectory.atif.json"
        )
    for uri, glob in examples:
        source = AtifFileSource(str(tmp_path / uri), atif_glob=glob)
        sampled = source.list_trajectory_keys(
            NOW - dt.timedelta(days=36500),
            dt.datetime.now(dt.UTC) + dt.timedelta(days=1),
            10,
        )

        assert [item.key for item in sampled] == [
            "r1/trajectory.atif.json",
            "r2/trajectory.atif.json",
        ]


def test_the_cli_help_example_and_rule_are_right() -> None:
    from click.testing import CliRunner

    output = CliRunner().invoke(aqua_cli.cli, ["attach", "--help"]).output
    help_text = " ".join(output.split())

    assert (
        "'*/trajectory.atif.json' for <prefix>/<run>/trajectory.atif.json"
        in (help_text)
    )
    assert build_glob_pattern("*/trajectory.atif.json").fullmatch(
        "r1/trajectory.atif.json"
    )
    assert " ".join(ATIF_ROOT_RULE.split()) in help_text


@pytest.mark.parametrize(
    ("key", "root"),
    [
        ("trial-1/agent/trajectory.json", False),
        ("trial-1/user-agent/trajectory.json", False),
        ("t-001.atif.json", True),
        ("trajectories/t-001.atif.json", True),
        ("runs/trajectories/t-001.atif.json", False),
        ("subagents/t-001-qa.json", False),
    ],
)
def test_the_root_rule_in_words_matches_the_code(key: str, root: bool) -> None:
    """`ATIF_ROOT_RULE` says "directly under it"; the code agrees."""
    assert is_root_trajectory_key(key) is root
    assert "trajectories/ directory directly under it" in ATIF_ROOT_RULE


@pytest.mark.parametrize(
    "uri",
    [
        "GS://acme-runs/x",
        "gs:/acme-runs/x",
        "s3://acme-runs/x",
        "https://example.com/x",
        "gs://",
        "gs:///x",
        "gs://acme-runs/x?y=1",
        "gs://acme-runs/x#y",
        "gs://Bad_Bucket/x",
        "gs://u@acme-runs/x",
        "gs://acme-runs:9/x",
        "gs://acme-runs/a//b",
    ],
)
def test_a_malformed_atif_uri_is_refused_everywhere(uri: str) -> None:
    with pytest.raises(ValueError, match="is not valid"):
        parse_atif_uri(uri)
    with pytest.raises(ValueError, match="is not valid"):
        _atif_config(atif_uri=uri, standalone=True)
    with pytest.raises(click.BadParameter, match="is not valid"):
        aqua_cli._resolve_atif_uri(uri)


@pytest.mark.parametrize(
    "uri", ["gs://acme-runs", "gs://acme-runs/", "gs://acme.runs/a/b/", "/x/y"]
)
def test_a_well_formed_atif_uri_is_accepted(uri: str) -> None:
    assert parse_atif_uri(uri) is not None


def test_clearing_atif_uri_does_not_switch_the_source() -> None:
    assert aqua_cli._extract_requested_fields(_flags(atif_uri="")) == {
        "atif_uri": ""
    }


def test_a_glob_with_many_double_stars_is_refused() -> None:
    with pytest.raises(ValueError, match="more than 2"):
        build_glob_pattern("**/" * 10 + "a")


@pytest.mark.parametrize("glob", ["**/**/a", "**/a/**/a", "**a**a"])
def test_a_glob_matches_long_keys_in_bounded_time(glob: str) -> None:
    """Keys on which a backtracking translation of these globs takes seconds."""
    pattern = build_glob_pattern(glob)
    started = time.perf_counter()
    for key in ("b/" * 25 + "c", "a" * 1024 + "b", "a/" * 500 + "b"):
        pattern.fullmatch(key)

    assert time.perf_counter() - started < 1


def test_double_star_matches_zero_or_more_directories() -> None:
    pattern = build_glob_pattern("**/**/trajectory.json")

    assert pattern.fullmatch("trajectory.json")
    assert pattern.fullmatch("a/b/c/trajectory.json")
    assert not pattern.fullmatch("a/btrajectory.json")


def test_documents_are_checked_in_key_order(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    valid = json.loads(VALID_DOCUMENT.read_text())
    source = _FakeSource(
        keys=["b.atif.json", "a.atif.json"],
        loaded=[
            LoadedDocument(key="a.atif.json", document=valid),
            LoadedDocument(key="b.atif.json", document={"x": 1}),
        ],
    )

    for _ in range(3):
        checks = _check(source, monkeypatch)
        assert checks["document"]["status"] == access_check.PASSED
        assert checks["document"]["target"] == "a.atif.json"


class _CountingSource(_FakeSource):
    """A `_FakeSource` that records the keys it was asked to load."""

    def __init__(self, **kwargs: Any) -> None:
        super().__init__(**kwargs)
        self.requested: list[str] = []

    def load_trajectories(
        self, keys: Sequence[str]
    ) -> Iterator[LoadedDocument | FailedDocument]:
        self.requested.extend(keys)
        return super().load_trajectories(keys)


def test_a_bad_document_that_sorts_first_does_not_fail_the_check(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    valid = json.loads(VALID_DOCUMENT.read_text())
    source = _CountingSource(
        keys=["t-001.atif.json", "bad.atif.json", "v2.atif.json"],
        loaded=[
            LoadedDocument(key="bad.atif.json", document={"x": 1}),
            LoadedDocument(key="t-001.atif.json", document=valid),
            LoadedDocument(key="v2.atif.json", document={"x": 2}),
        ],
    )

    checks = _check(source, monkeypatch)

    assert checks["document"]["status"] == access_check.PASSED
    assert checks["document"]["target"] == "t-001.atif.json"
    assert checks["document"]["detail"] == (
        "The document is an ATIF document AQuA reads. 1 document(s) checked "
        "before it were rejected; investigations record them as not ingested."
    )
    assert source.requested == ["bad.atif.json", "t-001.atif.json"]


def test_a_bounded_number_of_rejected_documents_is_reported(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    keys = [f"t-{index:02}.atif.json" for index in range(8)]
    source = _CountingSource(
        keys=list(reversed(keys)),
        loaded=[
            LoadedDocument(key=key, document={"schema_version": "ATIF-v1.7"})
            for key in keys
        ],
    )

    checks = _check(source, monkeypatch)

    limit = access_check.MAX_CHECKED_DOCUMENTS
    assert source.requested == keys[:limit]
    assert checks["document"]["status"] == access_check.ERROR
    assert checks["document"]["target"] == "t-00.atif.json"
    assert checks["document"]["detail"].startswith(
        f"{limit} of {limit} checked documents were rejected; the first "
        "because "
    )
    assert not commands._refuses_table(list(checks.values()))


def test_a_refused_read_ends_the_document_check(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    valid = json.loads(VALID_DOCUMENT.read_text())
    source = _CountingSource(
        keys=["a.atif.json", "b.atif.json"],
        loaded=[
            FailedDocument(key="a.atif.json", reason="read_error 403"),
            LoadedDocument(key="b.atif.json", document=valid),
        ],
    )

    checks = _check(source, monkeypatch)

    assert checks["document"]["status"] == access_check.DENIED
    assert source.requested == ["a.atif.json"]


def test_an_empty_window_says_what_to_check(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    checks = _check(_FakeSource(keys=[]), monkeypatch)
    detail = checks["prefix"]["detail"]

    assert detail.startswith(
        f"No ATIF documents found under {PREFIX} in the last 7 day(s); check "
        "the prefix and --atif-glob."
    )
    assert ATIF_ROOT_RULE in detail
    lines = aqua_cli._render_access_lines(
        {"service_account": SA, "checks": list(checks.values())}
    )
    assert any(
        line.startswith("\nAttaching, but no ATIF document") for line in lines
    )


def test_a_rejected_document_is_stated_in_the_plan(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    document = {"schema_version": "ATIF-v1.7", "x" * 2000: 1}
    checks = _check(_FakeSource(loaded=[_loaded(document)]), monkeypatch)

    lines = aqua_cli._render_access_lines(
        {"service_account": SA, "checks": list(checks.values())}
    )

    note = next(line for line in lines if line.startswith("\nAttaching, but"))
    assert "1 of 1 checked documents were rejected" in note
    assert len(checks["document"]["detail"]) < 600


def test_the_check_lists_a_bounded_number_of_objects(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    runs = tmp_path / "runs"
    runs.mkdir()
    for index in range(12):
        shutil.copy(VALID_DOCUMENT, runs / f"t-{index:02}.atif.json")
    monkeypatch.setattr(access_check, "MAX_LISTED_OBJECTS", 5)
    monkeypatch.setattr(access_check, "resolve_service_account", lambda: "")

    result = access_check.check_access(
        _agent(atif_uri=str(runs), data_lookback_window=365),
        project_id="aqua-host",
        now=dt.datetime.now(dt.UTC),
    )

    prefix = result["checks"][0]
    assert prefix["status"] == access_check.PASSED
    assert prefix["detail"].startswith("5 root ATIF document(s)")
    assert "more than 5 objects" in prefix["detail"]


def test_a_document_denied_at_the_bucket_root_has_no_prefix_note() -> None:
    access = {
        "service_account": SA,
        "checks": [
            {"name": "prefix", "status": "passed", "target": "gs://acme-runs/"},
            _denied("document", "gs://acme-runs/t-001.atif.json"),
        ],
    }

    (grant,), _ = grant_commands.build_grants(access)

    assert grant.resource == "gs://acme-runs"
    assert grant.scope_note == ""


def test_a_document_denied_under_a_prefix_has_the_note() -> None:
    access = {
        "service_account": SA,
        "checks": [
            {"name": "prefix", "status": "passed", "target": PREFIX},
            _denied("document", f"{PREFIX}/t-001.atif.json"),
        ],
    }

    (grant,), _ = grant_commands.build_grants(access)

    assert "every object in gs://acme-runs" in grant.scope_note


def test_a_standalone_run_gets_no_grant() -> None:
    access = {
        "service_account": SA,
        "standalone": True,
        "checks": [_denied("prefix", PREFIX)],
    }

    grants, ungranted = grant_commands.build_grants(access)
    lines = grants_lib.render_grant_lines(
        grants, ungranted, account=SA, standalone=True
    )

    assert grants == []
    assert ungranted == [PREFIX]
    assert "runs standalone, as your own credentials" in lines[-1]
    access_lines = aqua_cli._render_access_lines(access)
    assert any(
        "file permissions for a local directory" in line
        for line in access_lines
    )


def test_a_standalone_attach_marks_its_access_check(
    jobs: Config, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(
        commands, "env_config", dataclasses.replace(jobs, standalone=True)
    )
    monkeypatch.setattr(
        access_check,
        "_create_default_source",
        lambda _agent: _FakeSource(list_error=ObjectReadError("403", "denied")),
    )
    monkeypatch.setattr(access_check, "resolve_service_account", lambda: SA)

    plan = asyncio.run(
        commands.attach_agent(
            agent_name="billing",
            fields={
                "telemetry_ingestion_source": "atif_files",
                "atif_uri": PREFIX,
            },
            dry_run=True,
            check_access=True,
        )
    )

    assert plan["access"]["standalone"] is True
    assert grant_commands.build_grants(plan["access"])[0] == []


def test_a_new_atif_agent_stores_no_table(jobs: Config) -> None:
    result = _attach(telemetry_ingestion_source="atif_files", atif_uri=PREFIX)

    changed = {c["field"]: c["after"] for c in result["changes"]}
    assert changed["telemetry_dataset"] == ""
    assert changed["telemetry_table"] == ""


def test_list_agents_names_the_atif_prefix(jobs: Config) -> None:
    _attach(telemetry_ingestion_source="atif_files", atif_uri=PREFIX)

    (entry,) = asyncio.run(commands.list_agents())["agents"]

    assert entry["atif_uri"] == PREFIX


def _revocation(bucket: str) -> grant_commands.Revocation:
    (revocation,), _ = grant_commands.build_revocations(
        [
            {
                "resource": bucket,
                "role": grant_commands.BUCKET_ROLE,
                "member": f"serviceAccount:{SA}",
            }
        ]
    )
    return revocation


def test_detach_keeps_a_bucket_grant_another_atif_agent_reads() -> None:
    shared, own = _revocation("gs://acme-runs"), _revocation("gs://other")
    entries = {
        "billing": {"atif_uri": PREFIX},
        "support": {"atif_uri": "gs://acme-runs/support/"},
        "orders": {"atif_uri": ""},
    }

    revoke, handed = aqua_cli._split_shared_bucket_grants(
        "billing", [shared, own], entries
    )

    assert revoke == [own]
    assert handed == [(shared, "support")]


def test_detach_revokes_a_bucket_grant_no_other_agent_reads() -> None:
    grant = _revocation("gs://acme-runs")

    revoke, handed = aqua_cli._split_shared_bucket_grants(
        "billing", [grant], {"billing": {"atif_uri": PREFIX}}
    )

    assert (revoke, handed) == ([grant], [])


def test_reattaching_an_atif_agent_discovers_no_table(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    hints = {
        "telemetry_ingestion_source": discovery.DiscoveredValue(
            "cloud_logging", "agents-cli"
        ),
        "telemetry_dataset": discovery.DiscoveredValue("ds", "agents-cli"),
        "observed_deployment_name": discovery.DiscoveredValue(
            "d", "agents-cli"
        ),
    }
    monkeypatch.setattr(
        aqua_cli,
        "_fetch_agents_result",
        lambda *_args, **_kwargs: {
            "attached": True,
            "stored_source": "atif_files",
            "changes": [],
        },
    )

    _, fields, lines, _ = aqua_cli._resolve_discovered_fields(
        "billing",
        {"investigation_schedule": "0 6 * * *"},
        observed_agent_resource=None,
        hints=hints,
        window_days=7,
        target={"url": None, "resource": None},
        keep_stored=True,
    )

    assert fields == {
        "investigation_schedule": "0 6 * * *",
        "observed_deployment_name": "d",
    }
    assert any("so no telemetry is discovered" in line for line in lines)


def test_rediscover_is_refused_on_an_atif_agent(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from click.testing import CliRunner

    monkeypatch.setattr(
        aqua_cli,
        "_fetch_agents_result",
        lambda *_args, **_kwargs: {
            "attached": True,
            "agent_key": "billing",
            "stored_source": "atif_files",
            "changes": [],
        },
    )

    result = CliRunner().invoke(
        aqua_cli.cli,
        ["attach", "billing", "--rediscover", "--dry-run", "--url", "http://x"],
    )

    assert result.exit_code != 0
    assert "have no telemetry to rediscover" in result.output


@pytest.mark.parametrize(
    ("name", "status", "refuses"),
    [
        ("table", "error", True),
        ("rows", "error", True),
        ("prefix", "error", True),
        ("document", "error", False),
        ("payload", "error", False),
        ("prefix", "missing", True),
        ("schema", "mismatch", True),
        ("prefix", "empty", False),
        ("prefix", "denied", False),
    ],
)
def test_engine_cli_and_dashboard_refuse_the_same_checks(
    name: str, status: str, refuses: bool
) -> None:
    from routers.config import find_refusal

    check = {"name": name, "status": status, "target": "t", "detail": "d"}

    assert is_refusing_check(check) is refuses
    assert commands._refuses_table([check]) is refuses
    assert bool(aqua_cli._validate_access({"checks": [check]})) is refuses
    assert bool(find_refusal([check])) is refuses


def test_rediscover_with_atif_uri_is_refused_on_an_atif_agent(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from click.testing import CliRunner

    monkeypatch.setattr(
        aqua_cli,
        "_fetch_agents_result",
        lambda *_args, **_kwargs: {
            "attached": True,
            "agent_key": "billing",
            "stored_source": "atif_files",
            "changes": [],
        },
    )

    result = CliRunner().invoke(
        aqua_cli.cli,
        [
            "attach",
            "billing",
            "--rediscover",
            "--atif-uri",
            f"{PREFIX}/next",
            "--dry-run",
            "--url",
            "http://x",
        ],
    )

    assert result.exit_code != 0
    assert "have no telemetry to rediscover" in result.output


@pytest.mark.parametrize(
    ("stored_source", "expect_ok"),
    [("atif_files", True), ("big_query", False)],
)
def test_atif_uri_uses_hinted_agent_name_for_source_check(
    monkeypatch: pytest.MonkeyPatch, stored_source: str, expect_ok: bool
) -> None:
    from click.testing import CliRunner

    requests = _serve_plan(
        monkeypatch,
        {
            "attached": True,
            "agent_key": "billing",
            "agent_name": "billing",
            "stored_source": stored_source,
            "watched": True,
            "triggers_name_agent": True,
            "changes": [],
            "triggers": {},
            "access": {},
        },
    )
    hints = json.dumps(
        {"observed_agent_name": {"value": "billing", "source": "agents-cli"}}
    )

    result = CliRunner().invoke(
        aqua_cli.cli,
        [
            "attach",
            "--atif-uri",
            f"{PREFIX}/next",
            f"--hints={hints}",
            "--dry-run",
            "--url",
            "http://x",
        ],
    )

    if expect_ok:
        assert result.exit_code == 0, result.output
        assert requests[0]["agent_name"] == "billing"
    else:
        assert result.exit_code == 2
        assert "--atif-uri needs --telemetry-source atif_files" in " ".join(
            result.output.split()
        )


def test_source_check_resolves_numeric_project_number(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    requests = _serve_plan(
        monkeypatch, {"attached": True, "stored_source": "atif_files"}
    )
    monkeypatch.setattr(
        discovery,
        "_resolve_project_id",
        lambda _api, project, _disc: (
            "acme-prod" if project == "123456789" else project
        ),
    )

    aqua_cli._check_atif_source_given(
        "billing",
        {"atif_uri": PREFIX},
        _flags(
            atif_uri=PREFIX,
            observed_agent_resource=(
                "projects/123456789/locations/us-central1/reasoningEngines/1"
            ),
        ),
        {"url": None, "resource": None},
    )

    (request,) = requests
    assert request["fields"]["observed_project_id"] == "acme-prod"


def test_source_check_handles_malformed_engine_and_skips_resolution_under_no_discover(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from click.testing import CliRunner

    with pytest.raises(click.ClickException, match="Not an engine resource"):
        aqua_cli._check_atif_source_given(
            "billing",
            {"atif_uri": PREFIX},
            _flags(atif_uri=PREFIX, observed_agent_resource="not-a-resource"),
            {"url": None, "resource": None},
        )

    requests = _serve_plan(
        monkeypatch,
        {
            "attached": True,
            "agent_key": "111111__billing",
            "agent_name": "billing",
            "stored_source": "atif_files",
            "watched": True,
            "triggers_name_agent": True,
            "changes": [],
            "triggers": {},
            "access": {},
        },
    )

    def fail_resolve(*_args: Any, **_kwargs: Any) -> str:
        raise AssertionError(
            "must not resolve project number under --no-discover"
        )

    monkeypatch.setattr(discovery, "_resolve_project_id", fail_resolve)

    ok = CliRunner().invoke(
        aqua_cli.cli,
        [
            "attach",
            "billing",
            "--atif-uri",
            PREFIX,
            "--observed-agent-resource",
            "projects/111111/locations/us-central1/reasoningEngines/1",
            "--no-discover",
            "--dry-run",
            "--url",
            "http://x",
        ],
    )
    assert ok.exit_code == 0, ok.output
    assert requests[0]["fields"]["observed_project_id"] == "111111"


def test_rediscover_with_engine_skips_bigquery_checks_on_atif_agent(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from click.testing import CliRunner

    requests = _serve_plan(
        monkeypatch,
        {
            "attached": True,
            "agent_key": "billing",
            "stored_source": "atif_files",
            "changes": [],
        },
    )

    def fake_discover(*_args: Any, **_kwargs: Any) -> discovery.Discovery:
        found = discovery.Discovery()
        found.values["observed_agent_name"] = discovery.DiscoveredValue(
            "billing", "list-apps"
        )
        found.values["telemetry_ingestion_source"] = discovery.DiscoveredValue(
            "big_query", "discovered"
        )
        found.values["telemetry_dataset"] = discovery.DiscoveredValue(
            "agent_analytics", "discovered"
        )
        return found

    monkeypatch.setattr(discovery, "discover_observed_agent", fake_discover)

    result = CliRunner().invoke(
        aqua_cli.cli,
        [
            "attach",
            "--observed-agent-resource",
            "projects/p/locations/us-central1/reasoningEngines/1",
            "--rediscover",
            "--dry-run",
            "--url",
            "http://x",
        ],
    )

    assert result.exit_code != 0
    assert "have no telemetry to rediscover" in result.output
    assert "agent_analytics" not in result.output
    assert not any(r.get("check_access") for r in requests)


def test_validate_command_allows_empty_table_when_restoring_atif_files() -> (
    None
):
    assert (
        commands._validate_command(
            "billing",
            {
                "telemetry_ingestion_source": "atif_files",
                "telemetry_dataset": "",
                "telemetry_table": "",
            },
        )
        == ""
    )
    assert commands._validate_command(
        "billing",
        {
            "telemetry_ingestion_source": "big_query",
            "telemetry_dataset": "",
            "telemetry_table": "",
        },
    )


def test_detach_cli_hands_off_shared_grant_and_keeps_grants_cleanly(
    monkeypatch: pytest.MonkeyPatch, tmp_path: pathlib.Path
) -> None:
    from click.testing import CliRunner

    monkeypatch.chdir(tmp_path)
    member = f"serviceAccount:{SA}"
    shared = {
        "resource": "gs://acme-runs",
        "role": grant_commands.BUCKET_ROLE,
        "member": member,
    }
    own = {
        "resource": "gs://other-runs",
        "role": grant_commands.BUCKET_ROLE,
        "member": member,
    }
    calls: list[tuple[str, Any]] = []

    def fake_fetch(path: Any, payload: Any, **_target: Any) -> dict[str, Any]:
        route = getattr(path, "path", str(path))
        calls.append((route, dict(payload) if payload else None))
        return {
            "prefix": "gs://jobs/agents/",
            "agents": [
                {
                    "agent_key": "billing",
                    "agent_name": "billing",
                    "atif_uri": PREFIX,
                    "grants": [shared, own],
                },
                {
                    "agent_key": "support",
                    "agent_name": "support",
                    "atif_uri": "gs://acme-runs/support",
                    "grants": [],
                },
            ],
            "detached": True,
        }

    monkeypatch.setattr(aqua_cli, "_fetch_agents_result", fake_fetch)
    monkeypatch.setattr(
        aqua_cli,
        "_revoke_grants",
        lambda _key, revocations, _target: calls.append(
            ("REVOKE", [r.resource for r in revocations])
        ),
    )

    normal = CliRunner().invoke(
        aqua_cli.cli, ["detach", "billing", "--yes", "--url", "http://x"]
    )
    assert normal.exit_code == 0, normal.output
    assert "Grants kept, because another attached agent" in normal.output
    routes = [name for name, _ in calls[1:]]
    assert routes == ["REVOKE", "agents/applied", "agents/detach"]
    assert calls[2][1]["agent_key"] == "support"
    assert calls[2][1]["granted"] == [shared]

    calls.clear()
    kept = CliRunner().invoke(
        aqua_cli.cli,
        ["detach", "billing", "--keep-grants", "--yes", "--url", "http://x"],
    )
    assert kept.exit_code == 0, kept.output
    assert "gs://acme-runs" in kept.output
    assert "gs://other-runs" in kept.output
    assert [name for name, _ in calls[1:]] == ["agents/detach"]


def test_access_check_handles_non_403_read_error_and_vanished_roots(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    err_checks = _check(
        _FakeSource(loaded=[_loaded(error="read_error 500")]), monkeypatch
    )
    assert err_checks["document"]["status"] == access_check.ERROR
    assert (
        "Reading the document failed (read_error 500)."
        in err_checks["document"]["detail"]
    )

    vanished_checks = _check(
        _FakeSource(keys=("t-001.atif.json",), loaded=()), monkeypatch
    )
    assert vanished_checks["document"]["status"] == access_check.SKIPPED
    assert "were gone" in vanished_checks["document"]["detail"]


def test_describe_telemetry_atif_reference_loads_through_skill_tool(
    atif_attached: Config,
) -> None:
    described = asyncio.run(describe.describe_telemetry(StateContext()))  # type: ignore[arg-type]
    toolset = skill_toolset.build_skill_toolset()
    tools = asyncio.run(toolset.get_tools())
    load_resource = next(t for t in tools if t.name == "load_skill_resource")
    context = types.SimpleNamespace(invocation_id="inv-1", state={})
    loaded = asyncio.run(
        load_resource.run_async(
            args=described["selector_recipes"],
            tool_context=context,  # type: ignore[arg-type]
        )
    )

    assert "error" not in loaded
    assert "## No selector on this source" in loaded["content"]
