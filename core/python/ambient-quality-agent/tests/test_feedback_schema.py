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

"""Verifies parity between feedback models, Terraform schemas, and `bq` docs."""

from __future__ import annotations

import datetime as dt
import json
import pathlib
from typing import Any

import pytest
from ambient_quality_agent.tools.feedback.models import (
    TrajectoryFeedback,
    TrajectoryFeedbackSnapshot,
)
from ambient_quality_agent.tools.feedback.store import (
    FEEDBACK_SNAPSHOTS_TABLE,
    FEEDBACK_TABLE,
    compute_snapshot_rank,
    is_valid_feedback_table_ref,
    parse_feedback_table_ref,
)
from pydantic import BaseModel, ValidationError

_REPO_ROOT = pathlib.Path(__file__).resolve().parents[1]
_SCHEMA_DIR = _REPO_ROOT / "terraform" / "modules" / "aqa" / "schemas"
_FEEDBACK_TF = (
    _REPO_ROOT / "terraform" / "modules" / "aqa" / "trajectory_feedback.tf"
)
_SECONDS_PER_DAY = 24 * 60 * 60
_NOW = dt.datetime(2026, 6, 1, 12, 0, tzinfo=dt.UTC)
_SNAPSHOT_AT = dt.datetime(2026, 6, 1, 13, 0, tzinfo=dt.UTC)

_FIELD_TO_COLUMN = {
    "observed_agent_key": "agent_name",
}
_COLUMN_TO_FIELD = {column: field for field, column in _FIELD_TO_COLUMN.items()}

_PYTHON_TYPE: dict[str, type] = {
    "STRING": str,
    "TIMESTAMP": dt.datetime,
    "INT64": int,
    "FLOAT": float,
    "JSON": dict,
    "BOOLEAN": bool,
}

_SAMPLE_FEEDBACK = TrajectoryFeedback(
    feedback_id="fb-1",
    trajectory_id="session-123",
    agent_name="customer_agent",
    step_id=2,
    created_at=_NOW,
    score=0.25,
    producer_type="sme",
    provider="static",
    provider_ref="tickets/42",
    tags=["hallucination", "wrong_tool"],
    comment="Agent called the wrong billing endpoint.",
    producer_id="auditor-7",
    runtime_metadata={"event_id": "evt-9", "span_id": "span-4"},
    metadata={"rubric_version": "v2"},
)

_SAMPLE_SNAPSHOT = TrajectoryFeedbackSnapshot.from_feedback(
    _SAMPLE_FEEDBACK,
    observed_agent_key="root_agent",
    snapshot_at=_SNAPSHOT_AT,
)

_TABLES: dict[str, tuple[type[BaseModel], BaseModel, frozenset[str]]] = {
    FEEDBACK_TABLE: (
        TrajectoryFeedback,
        _SAMPLE_FEEDBACK,
        frozenset({"hydrated"}),
    ),
    FEEDBACK_SNAPSHOTS_TABLE: (
        TrajectoryFeedbackSnapshot,
        _SAMPLE_SNAPSHOT,
        frozenset(),
    ),
}


def _load_declaration(table_id: str) -> dict[str, Any]:
    """Loads the JSON schema declaration for `table_id`.

    Args:
        table_id: BigQuery table identifier under ``schemas/``.

    Returns:
        Parsed JSON dictionary for the table declaration.
    """
    return json.loads(
        (_SCHEMA_DIR / f"{table_id}.json").read_text(encoding="utf-8")
    )


def _extract_columns(table_id: str) -> dict[str, tuple[str, str]]:
    """Extracts column ``(type, mode)`` tuples declared for `table_id`.

    Args:
        table_id: BigQuery table identifier.

    Returns:
        Mapping of column names to ``(type, mode)`` pairs.
    """
    return {
        column["name"]: (column["type"], column.get("mode", "NULLABLE"))
        for column in _load_declaration(table_id)["schema"]
    }


def _extract_bq_command(table_id: str) -> str:
    """Finds the manual `bq mk` block for `table_id` in `extension/README.md`.

    Args:
        table_id: BigQuery table identifier.

    Returns:
        Matching `bq mk` command block string.
    """
    guide = (_REPO_ROOT / "extension" / "README.md").read_text(encoding="utf-8")
    command = next(
        (
            block.split("\n\n", 1)[0].split("```", 1)[0]
            for block in guide.split("bq mk ")
            if f'.{table_id}"' in block
        ),
        None,
    )
    assert command is not None, f"extension/README.md never creates {table_id}"
    return command


@pytest.mark.parametrize("table_id", list(_TABLES))
def test_model_and_schema_hold_the_same_columns(table_id: str) -> None:
    model, _, transient = _TABLES[table_id]
    declared = set(_extract_columns(table_id))
    fields = {
        _FIELD_TO_COLUMN.get(name, name)
        for name in model.model_fields
        if name not in transient
    }

    assert fields == declared, (
        f"{model.__name__} and {table_id} disagree: "
        f"model only {sorted(fields - declared)}, "
        f"table only {sorted(declared - fields)}"
    )


@pytest.mark.parametrize("table_id", list(_TABLES))
def test_model_holds_declared_column_types_and_modes(table_id: str) -> None:
    model, record, transient = _TABLES[table_id]
    columns = _extract_columns(table_id)

    for field_name, value in record.__dict__.items():
        if field_name in transient:
            continue
        column_name = _FIELD_TO_COLUMN.get(field_name, field_name)
        column_type, mode = columns[column_name]
        if mode == "REPEATED":
            assert isinstance(value, list)
            assert all(
                isinstance(item, _PYTHON_TYPE[column_type]) for item in value
            )
        elif value is None:
            assert mode == "NULLABLE"
        else:
            assert isinstance(value, _PYTHON_TYPE[column_type])

    required = {
        name for name, (_, mode) in columns.items() if mode == "REQUIRED"
    }
    defaulted = {
        name
        for name in required
        if not model.model_fields[
            _COLUMN_TO_FIELD.get(name, name)
        ].is_required()
    }
    assert not defaulted, (
        f"{table_id} declares {sorted(defaulted)} REQUIRED, the model defaults them"
    )


@pytest.mark.parametrize("table_id", list(_TABLES))
def test_json_columns_hold_objects_not_strings(table_id: str) -> None:
    _, record, _ = _TABLES[table_id]
    for name, (column_type, _) in _extract_columns(table_id).items():
        if column_type != "JSON":
            continue
        value = getattr(record, _COLUMN_TO_FIELD.get(name, name))
        assert isinstance(value, dict)


def test_feedback_and_snapshots_co_expire_with_payloads() -> None:
    payload_days = _load_declaration("trajectory_payloads")["partitioning"][
        "expiration_days"
    ]
    feedback_part = _load_declaration(FEEDBACK_TABLE)["partitioning"]
    assert feedback_part == {
        "type": "DAY",
        "field": "created_at",
        "expiration_days": payload_days,
    }
    snapshot_part = _load_declaration(FEEDBACK_SNAPSHOTS_TABLE)["partitioning"]
    assert snapshot_part == {
        "type": "DAY",
        "field": "snapshot_at",
        "expiration_days": payload_days,
    }


def test_terraform_module_uses_declared_layout_and_expiration() -> None:
    hcl = _FEEDBACK_TF.read_text(encoding="utf-8")
    for table_id in _TABLES:
        local = f"local.{table_id}_table"
        assert f"{local}.partitioning.type" in hcl
        assert f"{local}.partitioning.field" in hcl
        assert f"{local}.clustering" in hcl
        assert f"{local}.schema" in hcl
    assert (
        hcl.count("expiration_ms = local.trajectory_payload_expiration_ms") == 2
    )


@pytest.mark.parametrize("table_id", list(_TABLES))
def test_deploy_guide_matches_declared_layout(table_id: str) -> None:
    command = _extract_bq_command(table_id)
    declared = _load_declaration(table_id)

    clustering = ",".join(declared["clustering"])
    assert f"--clustering_fields {clustering}" in command
    assert (
        f"--time_partitioning_type {declared['partitioning']['type']}"
        in command
    )
    assert (
        f"--time_partitioning_field {declared['partitioning']['field']}"
        in command
    )
    expiration = declared["partitioning"]["expiration_days"] * _SECONDS_PER_DAY
    assert f"--time_partitioning_expiration {expiration}" in command


@pytest.mark.parametrize("bad_score", [-0.01, 1.01])
def test_score_bounds_are_enforced(bad_score: float) -> None:
    with pytest.raises(ValidationError):
        TrajectoryFeedback(
            **{**_SAMPLE_FEEDBACK.model_dump(), "score": bad_score}
        )
    with pytest.raises(ValidationError):
        TrajectoryFeedbackSnapshot(
            **{**_SAMPLE_SNAPSHOT.model_dump(), "score": bad_score}
        )


def test_step_id_must_be_one_based_when_present() -> None:
    with pytest.raises(ValidationError):
        TrajectoryFeedback(**{**_SAMPLE_FEEDBACK.model_dump(), "step_id": 0})
    with pytest.raises(ValidationError):
        TrajectoryFeedbackSnapshot(
            **{**_SAMPLE_SNAPSHOT.model_dump(), "step_id": 0}
        )


def test_parse_feedback_table_ref_accepts_three_part_identifiers() -> None:
    assert is_valid_feedback_table_ref("my-proj.analytics_ds.feedback_v1")
    assert parse_feedback_table_ref("my-proj.analytics_ds.feedback_v1") == (
        "my-proj",
        "analytics_ds",
        "feedback_v1",
    )


def test_parse_feedback_table_ref_accepts_domain_scoped_project() -> None:
    assert parse_feedback_table_ref("google.com:my-proj.ds_1.tbl_2") == (
        "google.com:my-proj",
        "ds_1",
        "tbl_2",
    )


@pytest.mark.parametrize(
    "invalid_ref",
    [
        "",
        "dataset.table",
        "proj.dataset.table.extra",
        "proj.dataset.table`; DROP TABLE x; --",
        "proj.dataset.table WHERE 1=1",
        "proj..table",
        "proj.dataset.táble",
    ],
)
def test_parse_feedback_table_ref_rejects_unsafe_identifiers(
    invalid_ref: str,
) -> None:
    assert not is_valid_feedback_table_ref(invalid_ref)
    with pytest.raises(ValueError, match="feedback_table"):
        parse_feedback_table_ref(invalid_ref)


def test_resolve_hydration_state_and_dump_exclusion() -> None:
    base = _SAMPLE_FEEDBACK.model_dump()

    static_with_ref = TrajectoryFeedback(
        **{**base, "provider": "static", "provider_ref": "tickets/42"}
    )
    assert static_with_ref.hydrated is True

    external_without_ref = TrajectoryFeedback(
        **{**base, "provider": "geap_feedback_service", "provider_ref": None}
    )
    assert external_without_ref.hydrated is True

    external_with_ref_and_empty_comment = TrajectoryFeedback(
        **{
            **base,
            "provider": "geap_feedback_service",
            "provider_ref": "entries/1",
            "comment": "",
        }
    )
    assert external_with_ref_and_empty_comment.hydrated is False

    explicit_hydrated = TrajectoryFeedback(
        **{
            **base,
            "provider": "geap_feedback_service",
            "provider_ref": "entries/1",
        },
        hydrated=True,
    )
    assert explicit_hydrated.hydrated is True

    explicit_unhydrated_static = TrajectoryFeedback(
        **{**base, "provider": "static", "provider_ref": None},
        hydrated=False,
    )
    assert explicit_unhydrated_static.hydrated is False

    assert "hydrated" not in static_with_ref.model_dump()
    assert "hydrated" not in static_with_ref.model_dump(mode="json")


def test_snapshot_to_feedback_preserves_hydration_and_copies_mutables() -> None:
    unhydrated = TrajectoryFeedbackSnapshot(
        **{
            **_SAMPLE_SNAPSHOT.model_dump(),
            "provider": "static",
            "provider_ref": None,
            "is_hydrated": False,
        }
    )
    converted = unhydrated.to_feedback(agent_name="customer_agent")
    assert converted.hydrated is False
    assert converted.agent_name == "customer_agent"
    assert converted.tags == unhydrated.tags
    assert converted.runtime_metadata == unhydrated.runtime_metadata
    assert converted.metadata == unhydrated.metadata

    converted.tags.append("mutated")
    assert converted.runtime_metadata is not None
    converted.runtime_metadata["extra"] = "x"
    assert converted.metadata is not None
    converted.metadata["extra"] = "y"
    assert "mutated" not in unhydrated.tags
    assert unhydrated.runtime_metadata is not None
    assert "extra" not in unhydrated.runtime_metadata
    assert unhydrated.metadata is not None
    assert "extra" not in unhydrated.metadata

    null_hydration = TrajectoryFeedbackSnapshot(
        **{
            **_SAMPLE_SNAPSHOT.model_dump(),
            "provider": "geap_feedback_service",
            "provider_ref": "entries/1",
            "is_hydrated": None,
        }
    )
    defaulted = null_hydration.to_feedback()
    assert defaulted.hydrated is True
    assert defaulted.agent_name is None


def test_compute_snapshot_rank_orders_by_created_at_then_snapshot_at() -> None:
    earlier = _SAMPLE_SNAPSHOT
    later_snapshot = TrajectoryFeedbackSnapshot(
        **{
            **_SAMPLE_SNAPSHOT.model_dump(),
            "snapshot_at": _SNAPSHOT_AT + dt.timedelta(minutes=5),
        }
    )
    newer_vote_earlier_snapshot = TrajectoryFeedbackSnapshot(
        **{
            **_SAMPLE_SNAPSHOT.model_dump(),
            "created_at": _NOW + dt.timedelta(minutes=1),
            "snapshot_at": _SNAPSHOT_AT - dt.timedelta(minutes=5),
        }
    )

    assert compute_snapshot_rank(later_snapshot) > compute_snapshot_rank(
        earlier
    )
    assert compute_snapshot_rank(
        newer_vote_earlier_snapshot
    ) > compute_snapshot_rank(later_snapshot)
