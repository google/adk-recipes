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

"""ATIF bundles: one bundle per document, the write cap, and the wire format.

* **Round trip.** A document goes into `build_atif_bundle` and the same
  document comes out of `format_bundle(...)["atif"]`, subagents included.
* **The write cap.** A step or header over the cap is left out and the
  manifest is `truncated`.
* **`format_bundle`** adds `format`, `atif`, `disabled_checks`, `attachments`,
  and source metadata; an `AgentData` bundle omits ATIF fields.

The cap is patched small so tests need kilobytes rather than tens of megabytes.
"""

from __future__ import annotations

import copy
import datetime as dt
import json
import logging
import pathlib
from typing import Any

import pytest
from ambient_quality_agent.tools.trajectories import bundles
from ambient_quality_agent.tools.trajectories.bundles import (
    TrajectoryBundle,
    build_atif_bundle,
    format_bundle,
)
from ambient_quality_agent.tools.trajectories.models import (
    TrajectoryAttachment,
    TrajectoryManifest,
    TrajectoryStatus,
    TrajectoryStep,
)
from aqua_atif import (
    annotate_document,
    format_json_path,
    list_disabled_checks,
    parse_document,
    validate_document,
)

_FIXTURES = pathlib.Path(__file__).parent / "fixtures" / "atif"
_AGENT = "watched-agent"
_NOW = dt.datetime(2026, 6, 1, tzinfo=dt.UTC)
_LINK = f"gs://jobs/aqa-trajectory-files/{_AGENT}/{_NOW.date().isoformat()}"
"""Where the store keeps this agent's copies of the day, before the digest."""
_CAP = 4096


@pytest.fixture
def small_cap(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(bundles, "MAX_JSON_BYTES", _CAP)


def _load_stored(path: pathlib.Path) -> dict[str, Any]:
    """Runs a fixture through the shared package, matching ingestion.

    Args:
        path: Fixture file path.

    Returns:
        Annotated ATIF document.
    """
    parsed = parse_document(path.read_bytes())
    validated = validate_document(parsed.value)
    document = parsed.value
    annotate_document(document, markers=[*parsed.markers, *validated.markers])
    return document


def _build_document(**fields: Any) -> dict[str, Any]:
    """A small stored document with a nested subagent whose id holds `/`.

    Args:
        **fields: Root fields to set or replace.

    Returns:
        The document.
    """
    inner = {
        "schema_version": "ATIF-v1.7",
        "trajectory_id": "qa/inner",
        "agent": {"name": "inner", "version": "1"},
        "steps": [
            {"step_id": 1, "source": "user", "message": "inner question"},
            {"step_id": 2, "source": "agent", "message": "inner answer"},
        ],
    }
    qa = {
        "schema_version": "ATIF-v1.7",
        "trajectory_id": "qa",
        "agent": {"name": "qa", "version": "1"},
        "steps": [{"step_id": 1, "source": "agent", "message": "qa answer"}],
        "subagent_trajectories": [inner],
    }
    document = {
        "schema_version": "ATIF-v1.7",
        "trajectory_id": "root-1",
        "agent": {
            "name": "checkout-fixer",
            "version": "2.3",
            "tool_definitions": [
                {"type": "function", "function": {"name": "f"}}
            ],
        },
        "steps": [
            {"step_id": 1, "source": "user", "message": "fix checkout"},
            {
                "step_id": 2,
                "source": "agent",
                "message": "reading",
                "tool_calls": [
                    {
                        "tool_call_id": "call_7",
                        "function_name": "f",
                        "arguments": {"path": "build.log"},
                    }
                ],
                "observation": {
                    "results": [{"source_call_id": "call_7", "content": "ok"}]
                },
            },
            {"step_id": 3, "source": "agent", "message": "done"},
        ],
        "subagent_trajectories": [qa],
        "extra": {
            "aqua": {
                "missing": [
                    {"path": "agent.tool_definitions", "reason": "not_recorded"}
                ]
            }
        },
    }
    document.update(fields)
    return document


def _build_bundle(
    document: dict[str, Any],
    *,
    partial: bool = False,
    **fields: Any,
) -> TrajectoryBundle:
    """Builds an ATIF `TrajectoryBundle` with standard test defaults.

    Args:
        document: Root ATIF document to bundle.
        partial: Whether to mark the bundle partial.
        **fields: Extra keyword arguments forwarded to `build_atif_bundle`.

    Returns:
        The built `TrajectoryBundle`.
    """
    return build_atif_bundle(
        document,
        observed_agent_key=_AGENT,
        trajectory_id="root-1",
        created_at=_NOW,
        partial=partial,
        **fields,
    )


# --- one bundle per document ------------------------------------------------ #


def test_a_document_round_trips_with_its_subagents() -> None:
    document = _build_document()

    bundle = _build_bundle(copy.deepcopy(document))

    assert format_bundle("root-1", bundle)["atif"] == document


@pytest.mark.parametrize(
    "name", ["complete_v1_7.atif.json", "sample_run.atif.json"]
)
def test_a_fixture_round_trips(name: str) -> None:
    document = _load_stored(_FIXTURES / name)

    bundle = _build_bundle(copy.deepcopy(document))

    assert format_bundle("root-1", bundle)["atif"] == document
    assert bundle.manifest.step_count == len(bundle.steps)


def test_every_step_of_every_trajectory_is_a_row_keyed_by_its_chain() -> None:
    """`subagent_path` is the chain of ids, a list, so an id holding `/` is
    still one segment."""
    bundle = _build_bundle(_build_document())

    keys = [(step.subagent_path, step.step_index) for step in bundle.steps]
    assert keys == [
        ([], 0),
        ([], 1),
        ([], 2),
        (["qa"], 0),
        (["qa", "qa/inner"], 0),
        (["qa", "qa/inner"], 1),
    ]
    assert bundle.manifest.step_count == 6


def test_the_step_index_is_the_step_id_less_one() -> None:
    bundle = _build_bundle(_build_document())

    for step in bundle.steps:
        assert step.step_index == step.step["step_id"] - 1


def test_the_header_is_the_document_without_its_steps() -> None:
    header = _build_bundle(_build_document()).manifest.header

    assert header is not None
    assert "steps" not in header
    qa = header["subagent_trajectories"][0]
    assert "steps" not in qa
    assert "steps" not in qa["subagent_trajectories"][0]
    assert header["agent"]["tool_definitions"]


def test_the_manifest_carries_the_atif_fields() -> None:
    copied = TrajectoryAttachment(
        location="steps[0].message[1]",
        uri=f"{_LINK}/ab",
        media_type="image/png",
        sha256="ab",
        size_bytes=3,
    )
    manifest = _build_bundle(
        _build_document(),
        agent_revision="2.3",
        source_uri="gs://bucket/runs/1/agent/trajectory.json",
        source_updated_at=_NOW,
        attachments=[copied],
    ).manifest

    assert manifest.trajectory_format == "atif"
    assert manifest.agents is None
    assert manifest.agent_revision == "2.3"
    assert manifest.source_uri == "gs://bucket/runs/1/agent/trajectory.json"
    assert manifest.source_updated_at == _NOW
    assert manifest.attachments == [copied]
    assert manifest.status is TrajectoryStatus.INGESTED


def test_the_document_given_is_not_changed(small_cap: None) -> None:
    document = _build_document(notes="n" * (_CAP * 2))
    before = copy.deepcopy(document)

    _build_bundle(document)

    assert document == before


def test_a_subagent_without_an_id_is_refused() -> None:
    document = _build_document()
    del document["subagent_trajectories"][0]["trajectory_id"]

    with pytest.raises(ValueError, match=r"subagent_trajectories\.0"):
        _build_bundle(document)


def test_a_broken_reference_makes_the_bundle_partial() -> None:
    assert (
        _build_bundle(_build_document(), partial=True).manifest.status
        is TrajectoryStatus.PARTIAL
    )


# --- the write cap ---------------------------------------------------------- #


def test_a_step_over_the_cap_is_left_out_and_the_copy_says_so(
    small_cap: None,
) -> None:
    document = _build_document()
    document["steps"][0]["message"] = "m" * (_CAP * 2)

    bundle = _build_bundle(document)

    assert bundle.manifest.status is TrajectoryStatus.TRUNCATED
    assert [
        step.step_index for step in bundle.steps if not step.subagent_path
    ] == [
        1,
        2,
    ]


def test_a_header_over_the_cap_is_left_out_and_the_copy_says_so(
    small_cap: None,
) -> None:
    bundle = _build_bundle(_build_document(notes="n" * (_CAP * 2)))

    assert bundle.manifest.header is None
    assert bundle.manifest.status is TrajectoryStatus.TRUNCATED
    assert bundle.manifest.step_count == len(bundle.steps) == 6
    assert format_bundle("root-1", bundle)["atif"] is None


def test_partial_outranks_the_write_cap(small_cap: None) -> None:
    document = _build_document()
    document["steps"][0]["message"] = "m" * (_CAP * 2)

    bundle = _build_bundle(document, partial=True)

    assert bundle.manifest.status is TrajectoryStatus.PARTIAL


# --- format_bundle ---------------------------------------------------------- #


def test_an_atif_bundle_formats_with_its_document() -> None:
    document = _load_stored(_FIXTURES / "sample_run.atif.json")
    attachment = TrajectoryAttachment(
        location="steps[0].message[1]",
        uri=f"{_LINK}/{'a' * 64}",
        media_type="image/png",
        sha256="a" * 64,
        size_bytes=42,
    )
    bundle = build_atif_bundle(
        copy.deepcopy(document),
        observed_agent_key=_AGENT,
        trajectory_id="root-1",
        created_at=_NOW,
        partial=False,
        source_uri="gs://prod/runs/sample_run.atif.json",
        source_updated_at=_NOW,
        attachments=[attachment],
    )

    formatted = format_bundle("root-1", bundle)

    assert formatted["format"] == "atif"
    assert formatted["atif"] == document
    assert formatted["step_count"] == len(document["steps"])
    assert formatted["attachments"] == [attachment.model_dump(mode="json")]
    assert formatted["source_uri"] == "gs://prod/runs/sample_run.atif.json"
    assert formatted["source_updated_at"] == _NOW.isoformat()
    expected_checks = [
        {
            "check_id": use.check.check_id,
            "name": use.check.name,
            "summary": use.check.summary,
            "holders": [format_json_path(path) for path in use.holders],
        }
        for use in list_disabled_checks(document)
    ]
    assert formatted["disabled_checks"] == expected_checks
    assert formatted["disabled_checks"]


def test_an_agentdata_bundle_formats_as_before() -> None:
    """Bundles without `trajectory_format` format as `AgentData`."""
    bundle = TrajectoryBundle(
        manifest=TrajectoryManifest(
            observed_agent_key=_AGENT,
            trajectory_id="s1",
            created_at=_NOW,
            status=TrajectoryStatus.INGESTED,
            step_count=1,
            agents={"a": {}},
        ),
        steps=(
            TrajectoryStep(
                observed_agent_key=_AGENT,
                trajectory_id="s1",
                step_index=0,
                created_at=_NOW,
                step={"turn_index": 0},
            ),
        ),
    )

    assert set(format_bundle("s1", bundle)) == {
        "trajectory_id",
        "status",
        "step_count",
        "steps_returned",
        "steps",
        "agents",
        "recorded_at",
    }


def test_an_atif_bundle_sends_its_steps_once() -> None:
    """Steps live inside `atif` while `steps_returned` counts them for
    partial-archive detection."""
    document = _build_document()
    document["steps"][2]["message"] = "only-once-marker"

    formatted = format_bundle("root-1", _build_bundle(document))

    assert formatted["steps"] == []
    assert formatted["steps_returned"] == formatted["step_count"] == 6
    assert json.dumps(formatted).count("only-once-marker") == 1


def test_steps_outside_the_header_are_left_out_and_count_as_missing() -> None:
    bundle = _build_bundle(_build_document())
    stray = bundle.steps[0].model_copy(update={"subagent_path": ["gone"]})
    damaged = TrajectoryBundle(
        manifest=bundle.manifest, steps=(stray, *bundle.steps[1:])
    )

    formatted = format_bundle("root-1", damaged)

    assert formatted["atif"] is not None
    assert [step["step_id"] for step in formatted["atif"]["steps"]] == [2, 3]
    assert formatted["steps_returned"] == formatted["step_count"] - 1


def test_bundle_warnings_bound_and_sanitize_trajectory_id(
    small_cap: None, caplog: pytest.LogCaptureFixture
) -> None:
    long_id = "r" * 500 + "\nforged"
    document = _build_document(notes="n" * (_CAP * 2))
    document["steps"][0]["message"] = "m" * (_CAP * 2)

    with caplog.at_level(logging.WARNING):
        build_atif_bundle(
            document,
            observed_agent_key=_AGENT,
            trajectory_id=long_id,
            created_at=_NOW,
            partial=False,
        )
        ok = build_atif_bundle(
            _build_document(),
            observed_agent_key=_AGENT,
            trajectory_id=long_id,
            created_at=_NOW,
            partial=False,
        )
        stray = ok.steps[0].model_copy(update={"subagent_path": ["gone"]})
        format_bundle(
            long_id,
            TrajectoryBundle(manifest=ok.manifest, steps=(stray,)),
        )

    assert len(caplog.records) == 3
    assert max(len(r.getMessage()) for r in caplog.records) < 400
    assert "\n" not in "".join(r.getMessage() for r in caplog.records)
