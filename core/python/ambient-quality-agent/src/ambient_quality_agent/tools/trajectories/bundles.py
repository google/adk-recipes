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

"""Builds and formats `TrajectoryBundle` objects from ingested trajectories.

Each trajectory becomes one `TrajectoryManifest` and one `TrajectoryStep` per
step, paired in a `TrajectoryBundle` so `manifest.step_count` matches
`len(steps)`. Two formats are stored:

* `AgentData` evaluation cases (`build_bundle`): one step per turn. Any step
  or agent configuration over `MAX_JSON_BYTES` is omitted and marks the
  manifest `TrajectoryStatus.TRUNCATED`.
* ATIF documents (`build_atif_bundle`): one step row per step of the root and
  every embedded subagent in document order, plus the document without steps
  in `TrajectoryManifest.header`, so one manifest read and one steps read
  rebuild the document. Any step or header over `MAX_JSON_BYTES` is omitted
  and marks the manifest `TrajectoryStatus.TRUNCATED`.

`format_bundle` produces the wire structure read by the dashboard.
`format_model_bundle` produces the one a model reads (the root-cause tools):
an ATIF document in it is in the session reviewer's form, so marker reasons
and details never reach a model.
"""

from __future__ import annotations

import dataclasses
import json
import logging
from collections.abc import Iterator, Mapping, Sequence
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.ingestion.trajectory_source import bound_text
from ambient_quality_agent.tools.trajectories.models import (
    ATIF_TRAJECTORY_FORMAT,
    TrajectoryAttachment,
    TrajectoryManifest,
    TrajectoryStatus,
    TrajectoryStep,
)
from aqua_atif import (
    JsonPath,
    build_reviewer_document,
    format_json_path,
    format_location,
    list_disabled_checks,
)

if TYPE_CHECKING:
    import datetime as dt

    from agentplatform._genai.types import EvalCase

__all__ = [
    "MAX_JSON_BYTES",
    "NOT_ARCHIVED",
    "TrajectoryBundle",
    "build_atif_bundle",
    "build_bundle",
    "format_bundle",
    "format_model_bundle",
]

logger = logging.getLogger(__name__)

MAX_JSON_BYTES = 10 * 1024 * 1024
"""Maximum size in bytes of a JSON value stored in one column.

Guards against BigQuery's 100 MB per-row load-job limit
(https://docs.cloud.google.com/bigquery/quotas#load_job_limits), leaving
headroom for the rest of the row and JSON escaping.
"""


@dataclasses.dataclass(frozen=True)
class TrajectoryBundle:
    """A stored trajectory's manifest and its ordered steps.

    Pairs `manifest` with `steps` so `manifest.step_count` is guaranteed to
    equal `len(steps)` at write time, allowing readers to distinguish short
    trajectories from ones with missing or expired steps.
    """

    manifest: TrajectoryManifest
    """Metadata header for the stored trajectory."""

    steps: tuple[TrajectoryStep, ...]
    """Conversation steps in `step_index` order."""


def build_bundle(
    case: EvalCase,
    *,
    observed_agent_key: str,
    trajectory_id: str,
    created_at: dt.datetime,
    partial: bool,
    agent_revision: str = "",
) -> TrajectoryBundle:
    """Builds a `TrajectoryBundle` from an ingested `EvalCase`.

    Args:
        case: Ingested evaluation case whose ``agent_data`` holds the agent
            configurations and conversation turns.
        observed_agent_key: Key of the observed agent.
        trajectory_id: Trajectory identifier, shared with the corresponding
            `InvestigationTrajectory`.
        created_at: Timestamp stamped on both the manifest and every step so
            they share a partition and expire together.
        partial: Whether the case was assembled from incomplete telemetry,
            which sets the manifest status to `TrajectoryStatus.PARTIAL`.
        agent_revision: Deployment revision that served the trajectory; empty
            string is stored as ``None``.

    Returns:
        The assembled `TrajectoryBundle`. A case with no turns produces a
        manifest with ``step_count=0`` and an empty `steps` tuple.
    """
    agent_data = case.agent_data
    logged_id = bound_text(trajectory_id)
    agents, agents_truncated = _apply_write_cap(
        _dump_to_json_dict(agent_data.agents)
        if agent_data and agent_data.agents
        else None,
        what=f"agents of {logged_id}",
    )

    turns: list[TrajectoryStep] = []
    steps_truncated = False
    for index, turn in enumerate(agent_data.turns or [] if agent_data else []):
        # Use the turn's position in `agent_data.turns` as `step_index` because
        # `ConversationTurn.turn_index` is optional in the SDK.
        dumped, truncated = _apply_write_cap(
            _dump_to_json_dict(turn), what=f"turn {index} of {logged_id}"
        )
        steps_truncated = steps_truncated or truncated
        if dumped is None:
            continue
        turns.append(
            TrajectoryStep(
                observed_agent_key=observed_agent_key,
                trajectory_id=trajectory_id,
                step_index=index,
                created_at=created_at,
                step=dumped,
            )
        )

    return TrajectoryBundle(
        manifest=TrajectoryManifest(
            observed_agent_key=observed_agent_key,
            trajectory_id=trajectory_id,
            created_at=created_at,
            status=_resolve_trajectory_status(
                partial=partial, truncated=agents_truncated or steps_truncated
            ),
            step_count=len(turns),
            agents=agents,
            agent_revision=agent_revision or None,
        ),
        steps=tuple(turns),
    )


def build_atif_bundle(
    document: Mapping[str, Any],
    *,
    observed_agent_key: str,
    trajectory_id: str,
    created_at: dt.datetime,
    partial: bool,
    agent_revision: str = "",
    source_uri: str | None = None,
    source_updated_at: dt.datetime | None = None,
    attachments: Sequence[TrajectoryAttachment] = (),
) -> TrajectoryBundle:
    """Builds a `TrajectoryBundle` from an annotated ATIF document.

    Stores the root and every embedded subagent in one bundle: one
    `TrajectoryStep` per step (with `subagent_path` identifying the owning
    trajectory) and the document without `steps` arrays in `manifest.header`.
    A step or header exceeding `MAX_JSON_BYTES` is omitted and marks the
    manifest `TrajectoryStatus.TRUNCATED`.

    Args:
        document: Validated ATIF document (producer JSON plus `extra.aqua`),
            with a string `trajectory_id` on every embedded subagent. Not
            modified.
        observed_agent_key: Key of the observed agent.
        trajectory_id: Trajectory identifier shared with the corresponding
            `InvestigationTrajectory`.
        created_at: Timestamp stamped on both the manifest and every step so
            they share a partition and expire together.
        partial: Whether ingestion set the document's status to `partial`,
            setting the manifest status to `TrajectoryStatus.PARTIAL`.
        agent_revision: Deployment revision that served the trajectory; empty
            string is stored as ``None``.
        source_uri: Location where the producer's file was read.
        source_updated_at: Object time of the producer's file.
        attachments: Copied attachment entries.

    Returns:
        The assembled bundle with ``trajectory_format="atif"``.

    Raises:
        ValueError: If an embedded subagent lacks a string `trajectory_id`.
    """
    logged_id = bound_text(trajectory_id)
    header, truncated = _apply_write_cap(
        _build_atif_header(document), what=f"header of {logged_id}"
    )
    rows: list[TrajectoryStep] = []
    for subagent_path, trajectory in _list_atif_trajectories(document):
        raw_steps = trajectory.get("steps")
        for position, raw_step in enumerate(
            raw_steps if isinstance(raw_steps, list) else []
        ):
            if not isinstance(raw_step, dict):
                continue
            step, step_truncated = _apply_write_cap(
                raw_step,
                what=f"step {position} of {logged_id}",
            )
            truncated = truncated or step_truncated
            if step is None:
                continue
            rows.append(
                TrajectoryStep(
                    observed_agent_key=observed_agent_key,
                    trajectory_id=trajectory_id,
                    subagent_path=subagent_path,
                    # Validated ATIF steps have sequential step_ids from 1, so
                    # position equals `step_id - 1`.
                    step_index=position,
                    created_at=created_at,
                    step=_copy_json(step),
                )
            )
    return TrajectoryBundle(
        manifest=TrajectoryManifest(
            observed_agent_key=observed_agent_key,
            trajectory_id=trajectory_id,
            created_at=created_at,
            status=_resolve_trajectory_status(
                partial=partial, truncated=truncated
            ),
            step_count=len(rows),
            agents=None,
            agent_revision=agent_revision or None,
            trajectory_format=ATIF_TRAJECTORY_FORMAT,
            header=header,
            source_uri=source_uri or None,
            source_updated_at=source_updated_at,
            attachments=list(attachments),
        ),
        steps=tuple(rows),
    )


def _rebuild_atif_document(
    bundle: TrajectoryBundle,
) -> tuple[dict[str, Any] | None, int]:
    """Puts a bundle's steps back into a copy of its header.

    Args:
        bundle: An ATIF bundle.

    Returns:
        The stored document, or None without a header, and how many step rows
        found their trajectory.
    """
    header = bundle.manifest.header
    if header is None:
        return None, 0
    grouped: dict[tuple[str, ...], list[TrajectoryStep]] = {}
    for row in bundle.steps:
        grouped.setdefault(tuple(row.subagent_path or ()), []).append(row)
    document = _copy_json(header)
    placed = 0
    for subagent_path, trajectory in _list_atif_trajectories(document):
        rows = grouped.get(tuple(subagent_path), [])
        trajectory["steps"] = [
            _copy_json(row.step)
            for row in sorted(rows, key=lambda row: row.step_index)
        ]
        placed += len(rows)
    if placed != len(bundle.steps):
        logger.warning(
            "%d stored step(s) of %s belong to no trajectory in the header.",
            len(bundle.steps) - placed,
            bound_text(bundle.manifest.trajectory_id),
        )
    return document, placed


def _list_atif_trajectories(
    document: Mapping[str, Any],
) -> Iterator[tuple[list[str], dict[str, Any]]]:
    """Yields the root and every embedded subagent in document order.

    Args:
        document: Root trajectory, or a header built from one.

    Yields:
        `(subagent_path, trajectory)` for each trajectory: the chain of
        `trajectory_id` values that names it (``[]`` for the root), and the
        trajectory object itself.

    Raises:
        ValueError: If an embedded subagent has no string `trajectory_id`.
    """

    def _walk(
        trajectory: Any, path: JsonPath, chain: list[str]
    ) -> Iterator[tuple[list[str], dict[str, Any]]]:
        """Recursively yields a trajectory and its embedded subagents.

        Args:
            trajectory: Current root or subagent mapping.
            path: JSON path from the document root for error reporting.
            chain: Subagent `trajectory_id` path leading to `trajectory`.

        Yields:
            `(subagent_path, trajectory)` for `trajectory` and each descendant.

        Raises:
            ValueError: If an embedded subagent lacks a string `trajectory_id`.
        """
        if not isinstance(trajectory, dict):
            return
        yield chain, trajectory
        subagents = trajectory.get("subagent_trajectories")
        if not isinstance(subagents, list):
            return
        for index, subagent in enumerate(subagents):
            if not isinstance(subagent, dict):
                continue
            subagent_id = subagent.get("trajectory_id")
            if not isinstance(subagent_id, str):
                raise ValueError(
                    f"{format_location((*path, 'subagent_trajectories', index))} "
                    "has no trajectory_id"
                )
            yield from _walk(
                subagent,
                (*path, "subagent_trajectories", index),
                [*chain, subagent_id],
            )

    yield from _walk(document, (), [])


def _build_atif_header(trajectory: Mapping[str, Any]) -> dict[str, Any]:
    """Copies a trajectory without the `steps` arrays at any level.

    Args:
        trajectory: Root or embedded trajectory.

    Returns:
        A deep copy without `steps` on the trajectory and on each entry of its
        `subagent_trajectories`, recursively.
    """
    header: dict[str, Any] = {}
    for key, value in trajectory.items():
        if key == "steps":
            continue
        if key == "subagent_trajectories" and isinstance(value, list):
            header[key] = [
                _build_atif_header(subagent)
                if isinstance(subagent, Mapping)
                else _copy_json(subagent)
                for subagent in value
            ]
        else:
            header[key] = _copy_json(value)
    return header


def _copy_json(value: Any) -> Any:
    """Copies parsed JSON: new arrays and objects, shared scalars.

    Args:
        value: A parsed JSON value.

    Returns:
        The copy.
    """
    if isinstance(value, dict):
        return {key: _copy_json(item) for key, item in value.items()}
    if isinstance(value, list):
        return [_copy_json(item) for item in value]
    return value


def _resolve_trajectory_status(
    *, partial: bool, truncated: bool
) -> TrajectoryStatus:
    """Resolves `TrajectoryStatus`, prioritizing lossy telemetry over write-cap truncation.

    Partial telemetry can be repaired by a later investigation, whereas
    write-cap truncation cannot be repaired by re-ingesting.

    Args:
        partial: Whether source telemetry was incomplete.
        truncated: Whether any step or agent configuration exceeded the write cap.

    Returns:
        Resolved `TrajectoryStatus`.
    """
    if partial:
        return TrajectoryStatus.PARTIAL
    return (
        TrajectoryStatus.TRUNCATED if truncated else TrajectoryStatus.INGESTED
    )


def _dump_to_json_dict(value: Any) -> dict[str, Any]:
    """Converts a Pydantic model or mapping to a JSON-compatible dictionary.

    Omits unset fields to minimize storage size.

    Args:
        value: Model instance or dictionary to serialize.

    Returns:
        JSON-compatible dictionary.
    """
    if isinstance(value, dict):
        return {key: _dump_to_json_dict(item) for key, item in value.items()}
    return value.model_dump(mode="json", exclude_none=True)


def _apply_write_cap(
    value: dict[str, Any] | None, *, what: str
) -> tuple[dict[str, Any] | None, bool]:
    """Drops JSON objects exceeding the per-column write cap MAX_JSON_BYTES.

    Oversized objects are dropped completely rather than trimmed to avoid
    corrupting structured turn events.

    Args:
        value: JSON dictionary to check.
        what: Context description for logging when the cap is exceeded.

    Returns:
        Tuple of (retained dictionary or None, whether value was dropped).
    """
    if value is None:
        return None, False
    size = len(json.dumps(value, ensure_ascii=False).encode("utf-8"))
    if size <= MAX_JSON_BYTES:
        return value, False
    logger.warning(
        "Dropping %s from the trajectory bundle: %d bytes exceeds the %d-byte write cap.",
        what,
        size,
        MAX_JSON_BYTES,
    )
    return None, True


NOT_ARCHIVED = "not_archived"
"""Status for a conversation id with no manifest at all.

Deliberately outside `TrajectoryStatus`: that enum describes a copy that exists
and how complete it is, and "there is no copy" is a different kind of answer.
Reported rather than omitted so a caller can tell it apart from a conversation
that was archived and turned out to be empty.
"""


def format_bundle(
    trajectory_id: str, bundle: TrajectoryBundle | None
) -> dict[str, Any]:
    """Formats a trajectory bundle into the wire structure shared by readers.

    A bundle with `trajectory_format=None` formats as `AgentData`. An ATIF
    bundle sends its steps once inside `atif`: `steps` is empty, and
    `steps_returned` counts the step rows placed in `atif` so
    `step_count > steps_returned` still signals a partial archive. It adds:

    * ``format``: ``"atif"``, used by the trajectory page to select rendering.
    * ``atif``: the rebuilt ATIF document, or None when the header was omitted.
    * ``disabled_checks``: the review checks that the document's markers switch
      off, as ``{check_id, name, summary, holders}`` in the order their first
      marker appears, so the dashboard can name them without a copy of the
      marker table. ``holders`` lists the path of each object whose markers
      switch the check off, written by `aqua_atif.format_json_path` (``""``
      for the root).
    * ``attachments``: the manifest's entries, ``{location, uri, media_type,
      sha256, size_bytes}``, which the attachment route checks a requested
      sha256 against.
    * ``source_uri``, ``source_updated_at``: the producer's file and its object
      time (ISO 8601).

    Args:
        trajectory_id: Trajectory identifier.
        bundle: The stored trajectory bundle, or None if none is stored.

    Returns:
        Dictionary containing trajectory status, step counts, steps, and metadata.
    """
    if bundle is None:
        return {
            "trajectory_id": trajectory_id,
            "status": NOT_ARCHIVED,
            "step_count": 0,
            "steps_returned": 0,
            "steps": [],
            "agents": None,
            "recorded_at": None,
        }
    manifest = bundle.manifest
    formatted: dict[str, Any] = {
        "trajectory_id": trajectory_id,
        "status": manifest.status.value,
        "step_count": manifest.step_count,
        "steps_returned": len(bundle.steps),
        "steps": [step.step for step in bundle.steps],
        "agents": manifest.agents,
        "recorded_at": manifest.created_at.isoformat(),
    }
    if manifest.trajectory_format == ATIF_TRAJECTORY_FORMAT:
        document, placed = _rebuild_atif_document(bundle)
        formatted["steps_returned"] = placed
        formatted["steps"] = []
        formatted["format"] = ATIF_TRAJECTORY_FORMAT
        formatted["atif"] = document
        formatted["disabled_checks"] = [
            {
                "check_id": use.check.check_id,
                "name": use.check.name,
                "summary": use.check.summary,
                "holders": [format_json_path(path) for path in use.holders],
            }
            for use in (list_disabled_checks(document) if document else [])
        ]
        formatted["attachments"] = [
            attachment.model_dump(mode="json")
            for attachment in manifest.attachments or []
        ]
        formatted["source_uri"] = manifest.source_uri
        formatted["source_updated_at"] = (
            manifest.source_updated_at.isoformat()
            if manifest.source_updated_at
            else None
        )
    return formatted


ATIF_MODEL_STATUS = "stored"
"""The `status` a model reads for an `ingested` or `partial` ATIF trajectory.
`ingested` and `partial` differ by the kind of reason behind the markers, which
no model reads; what is missing is in the document's `extra.aqua.missing`.
A `truncated` bundle keeps `"truncated"`, because write-cap drops leave no
marker in the document."""

_ATIF_MODEL_KEYS = (
    "trajectory_id",
    "status",
    "step_count",
    "steps_returned",
    "steps",
    "agents",
    "recorded_at",
    "format",
    "atif",
)
"""The keys of an ATIF bundle a model reads, in order."""


def format_model_bundle(
    trajectory_id: str, bundle: TrajectoryBundle | None
) -> dict[str, Any]:
    """Formats a trajectory bundle for a model to read.

    An `AgentData` bundle, or none, formats as in `format_bundle`. An ATIF
    bundle keeps only `_ATIF_MODEL_KEYS`: ``atif`` is
    `aqua_atif.build_reviewer_document` of the stored document, in which each
    marker is its path, and ``status`` is `ATIF_MODEL_STATUS` unless the
    bundle is `truncated` (which stays ``"truncated"`` so the model sees that
    steps or the header were dropped at the write cap). Left out: the
    attachment entries, ``source_uri``, ``source_updated_at``, and
    ``disabled_checks``, whose checks follow from the markers.

    Args:
        trajectory_id: Trajectory identifier.
        bundle: The stored trajectory bundle, or None if none is stored.

    Returns:
        The dictionary a model reads.
    """
    formatted = format_bundle(trajectory_id, bundle)
    if formatted.get("format") != ATIF_TRAJECTORY_FORMAT:
        return formatted
    document = formatted["atif"]
    formatted["atif"] = (
        build_reviewer_document(document) if document is not None else None
    )
    if formatted.get("status") != TrajectoryStatus.TRUNCATED.value:
        formatted["status"] = ATIF_MODEL_STATUS
    return {key: formatted[key] for key in _ATIF_MODEL_KEYS}
