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

"""ATIF trajectory wrapper, builder, and document predicates for review.

`build_atif_trajectory` derives the reviewer's document from a stored one with
`aqua_atif.build_reviewer_document` and collects the disabled checks and
newer-version fields from its markers. The `has_*` predicates and
`list_agent_names` inspect that reviewer document so `AtifDocument` can pick
conditional rules and allowed agent names.

Wiring::

    build_atif_trajectory()
        ──► aqua_atif.build_reviewer_document()
        ──► aqua_atif.list_disabled_checks()
        ──► aqua_atif.list_placed_markers()
"""

from __future__ import annotations

import dataclasses
from collections.abc import Mapping, Sequence
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.agent_revision import build_atif_revisions
from aqua_atif import (
    AQUA_KEY,
    DisabledCheck,
    Holder,
    HolderKind,
    Reason,
    build_reviewer_document,
    format_path,
    list_disabled_checks,
    list_holders,
    list_placed_markers,
)

if TYPE_CHECKING:
    from ambient_quality_agent.tools.trajectories.models import (
        TrajectoryAttachment,
    )

_REPLACE_BOUNDARY = "replace"
"""`extra.context_management.boundary` value of a system step that replaces
the agent's context."""

_TEXT_PART_TYPES = frozenset({"text"})

_PARTS_FIELDS = {HolderKind.STEP: "message", HolderKind.RESULT: "content"}


@dataclasses.dataclass(frozen=True)
class AtifTrajectory:
    """One ATIF document to review, in the form the session reviewer reads."""

    trajectory_id: str
    """The document's id, which its findings are attributed to."""

    document: dict[str, Any]
    """The reviewer's document (`aqua_atif.build_reviewer_document`), with every
    value in full."""

    disabled_checks: tuple[DisabledCheck, ...] = ()
    """The review checks that the document's markers switch off, each once."""

    newer_version_fields: tuple[str, ...] = ()
    """Fields from a newer ATIF version omitted from the reviewer's document,
    as root-relative paths such as `steps[1].new_field`. The completeness rule
    lists them because the reviewer's document keeps only marker paths."""

    attachments: tuple[TrajectoryAttachment, ...] = ()
    """Copied attachment entries from ingestion, mapping content part JSON
    paths to their stored copies."""


def build_atif_trajectory(
    trajectory_id: str,
    stored: Mapping[str, Any],
    *,
    attachments: Sequence[TrajectoryAttachment] = (),
) -> AtifTrajectory:
    """Builds the trajectory a review reads from a stored ATIF document.

    Args:
        trajectory_id: The document's id.
        stored: The stored document: the producer's JSON plus `extra.aqua`.
        attachments: Copied attachment entries from ingestion.

    Returns:
        The reviewer's document, the checks its markers switch off, the fields
        from a newer ATIF version it leaves out, and its stored attachments.
    """
    return AtifTrajectory(
        trajectory_id=trajectory_id,
        document=build_reviewer_document(stored),
        disabled_checks=tuple(
            use.check for use in list_disabled_checks(stored)
        ),
        newer_version_fields=tuple(
            dict.fromkeys(
                format_path(placed.holder)
                + (
                    "."
                    if placed.holder and placed.marker.path[:1] != "["
                    else ""
                )
                + placed.marker.path
                for placed in list_placed_markers(stored)
                if placed.marker.reason == Reason.UNSUPPORTED_VERSION
            )
        ),
        attachments=tuple(attachments),
    )


def has_recorded_schemas(document: Mapping[str, Any]) -> bool:
    """Checks whether any tool definition in the document has a schema.

    Args:
        document: The reviewer's document.

    Returns:
        True if some agent's tool, as `build_atif_revisions` reads it, has
        recorded parameters.
    """
    return any(
        tool.parameters is not None
        for revision in build_atif_revisions(document)
        for tool in revision.tools
    )


def has_attachment(document: Mapping[str, Any]) -> bool:
    """Checks whether a step or result holds a part that is not text.

    Args:
        document: The reviewer's document.

    Returns:
        True if a `message` or `content` list holds an image, audio or other
        non-text part.
    """
    for holder in list_holders(document):
        field = _PARTS_FIELDS.get(holder.kind, "")
        if not field:
            continue
        for parts in (holder.value.get(field), _get_bridge_parts(holder)):
            for part in parts if isinstance(parts, list) else ():
                if (
                    isinstance(part, Mapping)
                    and part.get("type") not in _TEXT_PART_TYPES
                ):
                    return True
    return False


def has_bridge_content(document: Mapping[str, Any]) -> bool:
    """Checks whether any step or result carries ATIF v1.8 bridge parts.

    Args:
        document: The reviewer's document.

    Returns:
        True if a step has `extra.aqua.message` or a result has
        `extra.aqua.content`.
    """
    return any(
        _get_bridge_parts(holder) is not None
        for holder in list_holders(document)
    )


def _get_bridge_parts(holder: Holder) -> list[Any] | None:
    """Returns `extra.aqua.message` on a step or `extra.aqua.content` on a result.

    Args:
        holder: A holder object from `list_holders`.

    Returns:
        The bridge part list, or None when absent.
    """
    field = _PARTS_FIELDS.get(holder.kind, "")
    if not field:
        return None
    extra = holder.value.get("extra")
    aqua = extra.get(AQUA_KEY) if isinstance(extra, Mapping) else None
    parts = aqua.get(field) if isinstance(aqua, Mapping) else None
    return parts if isinstance(parts, list) else None


def has_copied_context(document: Mapping[str, Any]) -> bool:
    """Checks whether a step is marked as copied context.

    Args:
        document: The reviewer's document.

    Returns:
        True if a step has `is_copied_context: true`.
    """
    return any(
        holder.value.get("is_copied_context") is True
        for holder in list_holders(document)
        if holder.kind == HolderKind.STEP
    )


def has_replace_boundary(document: Mapping[str, Any]) -> bool:
    """Checks whether a system step replaces the agent's context.

    Args:
        document: The reviewer's document.

    Returns:
        True if a system step has
        `extra.context_management.boundary: "replace"`.
    """
    for holder in list_holders(document):
        if holder.kind != HolderKind.STEP:
            continue
        extra = holder.value.get("extra")
        management = (
            extra.get("context_management")
            if isinstance(extra, Mapping)
            else None
        )
        if (
            holder.value.get("source") == "system"
            and isinstance(management, Mapping)
            and management.get("boundary") == _REPLACE_BOUNDARY
        ):
            return True
    return False


def has_missing_data(document: Mapping[str, Any]) -> bool:
    """Checks whether any object lists missing data.

    Args:
        document: The reviewer's document.

    Returns:
        True if any object has a non-empty `extra.aqua.missing`.
    """
    for holder in list_holders(document):
        extra = holder.value.get("extra")
        aqua = extra.get(AQUA_KEY) if isinstance(extra, Mapping) else None
        if isinstance(aqua, Mapping) and aqua.get("missing"):
            return True
    return False


def list_agent_names(document: Mapping[str, Any]) -> list[str]:
    """Lists the agent names of every trajectory in the document.

    Args:
        document: The reviewer's document.

    Returns:
        Each distinct `agent.name`, in document order.
    """
    names: dict[str, None] = {}
    for holder in list_holders(document):
        if holder.kind == HolderKind.AGENT:
            names.setdefault(str(holder.value.get("name") or ""), None)
    return list(names)
