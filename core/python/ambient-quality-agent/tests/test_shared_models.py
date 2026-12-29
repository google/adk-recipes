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

"""Unit tests for stdlib-only shared models and engine resource helpers."""

from __future__ import annotations

import os
import subprocess
import sys
from pathlib import Path

import pytest
from ambient_quality_agent.tools.ingestion import selector
from ambient_quality_shared import (
    access_checks,
    engine_resource,
    models,
    telemetry,
)


def test_shared_modules_import_in_isolated_stdlib_python():
    src_dir = str(Path(__file__).resolve().parents[1] / "src")
    script = (
        "import sys; "
        f"sys.path.insert(0, {src_dir!r}); "
        "import ambient_quality_shared.models, "
        "ambient_quality_shared.engine_resource, "
        "ambient_quality_shared.access_checks, "
        "ambient_quality_shared.protocol, "
        "ambient_quality_shared.telemetry"
    )
    clean_env = {
        key: value
        for key in ("LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH")
        if (value := os.environ.get(key)) is not None
    }
    result = subprocess.run(
        [sys.executable, "-I", "-S", "-c", script],
        env=clean_env,
        capture_output=True,
        text=True,
        check=False,
    )
    assert result.returncode == 0, result.stderr


def test_selector_source_constants_are_plain_str():
    expected = (
        (selector.BIG_QUERY_SOURCE, "big_query"),
        (selector.CLOUD_OPS_SOURCE, "cloud_ops"),
        (selector.CLOUD_LOGGING_SOURCE, "cloud_logging"),
        (selector.ATIF_FILES_SOURCE, "atif_files"),
    )
    for constant, raw in expected:
        assert type(constant) is str
        assert repr(constant) == repr(raw)


def test_telemetry_source_enum_and_allowed_set():
    assert telemetry.ALLOWED_TELEMETRY_INGESTION_SOURCES == frozenset(
        telemetry.TelemetrySource
    )
    assert telemetry.ALLOWED_TELEMETRY_INGESTION_SOURCES == frozenset(
        {"big_query", "cloud_ops", "cloud_logging", "atif_files"}
    )
    assert telemetry.SPAN_OBJECT_PREFIX == "aqa-telemetry/spans"


def test_access_checks_constants_and_is_refusing_check():
    assert access_checks.PAYLOAD_CHECK_NAME == "payload"
    assert access_checks.REFUSING_STATUSES == frozenset(
        {access_checks.MISSING, access_checks.MISMATCH}
    )
    assert access_checks.is_refusing_check(
        {"name": "table", "status": access_checks.MISSING}
    )
    assert access_checks.is_refusing_check(
        {"name": "payload", "status": access_checks.MISMATCH}
    )
    assert access_checks.is_refusing_check(
        {"name": "table", "status": access_checks.ERROR}
    )
    assert access_checks.is_refusing_check(
        {"name": "prefix", "status": access_checks.ERROR}
    )
    assert not access_checks.is_refusing_check(
        {"name": "payload", "status": access_checks.ERROR}
    )
    assert not access_checks.is_refusing_check(
        {"name": "table", "status": access_checks.DENIED}
    )
    assert not access_checks.is_refusing_check(
        {"name": "table", "status": access_checks.EMPTY}
    )
    assert not access_checks.is_refusing_check(
        {"name": "table", "status": access_checks.PASSED}
    )


def test_investigation_status_sets_cover_enum():
    assert models.INVESTIGATION_STATUSES == frozenset(
        models.InvestigationStatus
    )
    assert models.TERMINAL_STATUSES == frozenset(
        {
            models.InvestigationStatus.DONE,
            models.InvestigationStatus.FAILED,
            models.InvestigationStatus.SKIPPED,
            models.InvestigationStatus.CANCELLED,
        }
    )
    assert models.IN_FLIGHT_STATUSES == frozenset(
        {
            models.InvestigationStatus.PENDING,
            models.InvestigationStatus.RUNNING,
        }
    )
    assert models.INSIGHT_STATUSES == (
        models.InsightStatus.NEW,
        models.InsightStatus.RECURRING,
        models.InsightStatus.RESOLVED,
    )
    assert models.SUMMARY_INVESTIGATION_STATS_FIELDS == (
        "investigations",
        "trajectories_scanned",
        "trajectories_evaluated",
        "trajectories_eval_failed",
        "insights_created",
    )


def test_has_counter_estimates():
    assert not models.has_counter_estimates({})
    assert not models.has_counter_estimates(
        {
            "estimated_trajectories_eval_passed": 0,
            "estimated_trajectories_eval_failed": 0,
        }
    )
    assert not models.has_counter_estimates(
        {
            "estimated_trajectories_eval_passed": -5,
            "estimated_trajectories_eval_failed": -2,
        }
    )
    assert not models.has_counter_estimates(
        {
            "estimated_trajectories_eval_passed": True,
            "estimated_trajectories_eval_failed": False,
        }
    )
    assert models.has_counter_estimates(
        {
            "estimated_trajectories_eval_passed": 10,
            "estimated_trajectories_eval_failed": 0,
        }
    )
    assert models.has_counter_estimates(
        {
            "estimated_trajectories_eval_passed": 0,
            "estimated_trajectories_eval_failed": 3,
        }
    )


def test_compute_counter_pass_rate():
    counters = {
        "trajectories_eval_passed": 3,
        "trajectories_eval_failed": 1,
        "estimated_trajectories_eval_passed": 80,
        "estimated_trajectories_eval_failed": 20,
    }
    assert models.compute_counter_pass_rate(counters) == pytest.approx(0.75)
    assert models.compute_counter_pass_rate(
        counters, estimated=True
    ) == pytest.approx(0.8)
    assert models.compute_counter_pass_rate({}) is None
    assert models.compute_counter_pass_rate({}, estimated=True) is None
    assert (
        models.compute_counter_pass_rate(
            {"trajectories_eval_passed": -3, "trajectories_eval_failed": -1}
        )
        is None
    )
    assert (
        models.compute_counter_pass_rate(
            {"trajectories_eval_passed": True, "trajectories_eval_failed": True}
        )
        is None
    )
    assert models.compute_counter_pass_rate(
        {"trajectories_eval_passed": 4, "trajectories_eval_failed": -2}
    ) == pytest.approx(1.0)


def test_compute_investigation_pass_rate_falls_back_on_zero_estimates():
    inv = {
        "status": models.InvestigationStatus.DONE,
        "counters": {
            "trajectories_eval_passed": 3,
            "trajectories_eval_failed": 1,
            "estimated_trajectories_eval_passed": 0,
            "estimated_trajectories_eval_failed": 0,
        },
    }
    assert models.compute_investigation_pass_rate(inv) == pytest.approx(0.75)
    assert models.compute_investigation_pass_rate(
        inv, ndigits=3
    ) == pytest.approx(0.75)


def test_compute_investigation_pass_rate_prefers_estimates_and_rounds():
    inv = {
        "status": models.InvestigationStatus.DONE,
        "counters": {
            "trajectories_eval_passed": 1,
            "trajectories_eval_failed": 1,
            "estimated_trajectories_eval_passed": 2,
            "estimated_trajectories_eval_failed": 1,
        },
    }
    assert models.compute_investigation_pass_rate(inv, ndigits=3) == 0.667
    assert (
        models.compute_investigation_pass_rate(
            {**inv, "status": models.InvestigationStatus.RUNNING}
        )
        is None
    )
    assert (
        models.compute_investigation_pass_rate({**inv, "error": "boom"}) is None
    )
    assert (
        models.compute_investigation_pass_rate(
            {"status": models.InvestigationStatus.DONE, "counters": "not-a-map"}
        )
        is None
    )
    assert (
        models.compute_investigation_pass_rate(
            {"status": models.InvestigationStatus.DONE, "counters": {}}
        )
        is None
    )


def test_parse_engine_resource_normalizes_trailing_slash():
    resource, location = engine_resource.parse_engine_resource(
        "projects/example.com:my-proj/locations/us-central1/reasoningEngines/42/"
    )
    assert (
        resource
        == "projects/example.com:my-proj/locations/us-central1/reasoningEngines/42"
    )
    assert location == "us-central1"


@pytest.mark.parametrize(
    "bad_resource",
    [
        "",
        "projects/../locations/us-central1/reasoningEngines/1",
        "projects/bad_project/locations/us-central1/reasoningEngines/1",
        "projects/p/locations/us-central1.evil.com/reasoningEngines/1",
        "projects/p/locations/US-CENTRAL1/reasoningEngines/1",
        "projects/p/locations/-/reasoningEngines/1",
        "projects/p/locations/-us/reasoningEngines/1",
        "projects/p/locations/us-/reasoningEngines/1",
        "projects/p/locations/us-central1/reasoningEngines/",
        "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/reasoningEngines/1",
    ],
)
def test_parse_engine_resource_rejects_invalid(bad_resource):
    with pytest.raises(ValueError, match="Expected an engine resource like"):
        engine_resource.parse_engine_resource(bad_resource)


def test_extract_engine_resource_from_path():
    assert (
        engine_resource.extract_engine_resource_from_path(
            "/v1/projects/p/locations/us-central1/reasoningEngines/9:streamQuery"
        )
        == "projects/p/locations/us-central1/reasoningEngines/9"
    )
    assert (
        engine_resource.extract_engine_resource_from_path(
            "/reasoningEngines/v1/projects/p/locations/europe-west4/reasoningEngines/7/api"
        )
        == "projects/p/locations/europe-west4/reasoningEngines/7"
    )
    assert (
        engine_resource.extract_engine_resource_from_path(
            "/v1/projects/p/locations/us-central1/reasoningEngines/9.bad/api"
        )
        is None
    )
    assert (
        engine_resource.extract_engine_resource_from_path(
            "/v1/subprojects/p/locations/us-central1/reasoningEngines/9"
        )
        is None
    )
    assert (
        engine_resource.extract_engine_resource_from_path("/v1/other") is None
    )


@pytest.mark.parametrize(
    "bad_location",
    ["", "-", "-foo", "foo-", "a.b.c", "US-CENTRAL1", "us-central1@evil.com"],
)
def test_build_engine_origin_rejects_invalid_location(bad_location):
    with pytest.raises(ValueError, match="Refusing an engine host"):
        engine_resource.build_engine_origin(bad_location)


def test_build_engine_origin_and_urls():
    origin = engine_resource.build_engine_origin("us-central1")
    assert origin == "https://us-central1-aiplatform.googleapis.com"
    base = engine_resource.build_container_base(
        f"{origin}/", "/projects/p/locations/us-central1/reasoningEngines/9/"
    )
    assert (
        base
        == "https://us-central1-aiplatform.googleapis.com/reasoningEngines/v1/"
        "projects/p/locations/us-central1/reasoningEngines/9"
    )
    normalized, route_base = engine_resource.build_command_route_base(
        "projects/p/locations/us-central1/reasoningEngines/9/"
    )
    assert normalized == "projects/p/locations/us-central1/reasoningEngines/9"
    assert route_base == f"{base}/api"
