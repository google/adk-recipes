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

"""Read tools over the trajectory store, for the dashboard and the harness.

Four tools driven either by the LLM or over the ``investigation_trajectories/*``
and ``trajectories/*`` routes in `core.command_routes` for the UI or CLI:

* ``count_investigation_trajectory_outcomes`` -- per-day counts of what became
  of what a sweep sampled. The chart behind "how much of the window did we
  actually look at".
* ``list_investigation_trajectories`` -- the investigation trajectories behind
  one bar, paginated, each with the ids it was built from and a console link to
  the conversation.
* ``get_trajectory_bundle`` -- one stored trajectory in full, for the
  dashboard's trajectory view.
* ``get_trajectory_attachment`` -- one copy an ATIF trajectory's manifest
  lists, for the dashboard's attachment route: the manifest entry, and in a
  standalone run the bytes, since the dashboard cannot read `.aqua/` itself.

All four build an agent-scoped `TrajectoryReader` from the effective config, so the
observed-agent name, dataset and region come from deploy config and the caller
never names them. The console URL is attached here rather than in the reader,
because it needs the project id and because deriving links at serialization
time is what keeps the stored rows free of URLs.
"""

from __future__ import annotations

import asyncio
import base64
import logging
import re
from typing import TYPE_CHECKING, Any

from ambient_quality_agent import providers
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    extract_trajectory_file_name,
    read_trajectory_file,
)
from ambient_quality_agent.tools.objects import store as objects_store
from ambient_quality_agent.tools.observed_agent_config import effective_config
from ambient_quality_agent.tools.orchestrator.paging import (
    decode_page_token,
    encode_page_token,
)
from ambient_quality_agent.tools.trajectories import bundles
from ambient_quality_agent.tools.trajectories.models import (
    TrajectoryAttachment,
    TrajectoryProcessingState,
)
from ambient_quality_agent.tools.trajectories.reader import (
    build_trace_console_url,
)
from ambient_quality_shared.protocol import (
    ATTACHMENT_NOT_FOUND,
    ATTACHMENT_TOO_LARGE,
)

if TYPE_CHECKING:
    from collections.abc import Callable

    from ambient_quality_agent.core.session_state import (
        ADKStateLike,
        LaunchContext,
    )
    from ambient_quality_agent.tools.trajectories.models import (
        InvestigationTrajectory,
    )
    from ambient_quality_agent.tools.trajectories.reader import TrajectoryReader

logger = logging.getLogger(__name__)

TRAJECTORY_FINDINGS_OCCURRENCES = 50
"""Most insight occurrences `get_trajectory_bundle` reads the findings of one
trajectory from, newest first."""

TRAJECTORIES_PAGE_SIZE = 100
"""Number of trajectories returned per `list_investigation_trajectories` page.

Set to 100 to reduce round trips when plotting hundreds of daily trajectories.
Investigation trajectories contain lightweight IDs rather than full evaluation
rubrics, making larger pages efficient.
"""


MAX_ENGINE_ATTACHMENT_BYTES = 16 * 1024 * 1024
"""The largest attachment `get_trajectory_attachment` returns as bytes.

The bytes travel base64-encoded in one JSON response, which a request holds
several times over in the engine and the dashboard. Encoded, 16 MiB is about
21 MiB, under the 32 MiB a non-streamed response may have on Cloud Run. A
larger copy is read only by a dashboard that streams it from the jobs bucket.
"""

_SHA256_RE = re.compile(r"[0-9a-f]{64}")


# Initialized by `backends.configure_providers`. Unbound providers raise to catch missing backend setup early.
reader_factory: Callable[[ADKStateLike], TrajectoryReader] = (
    providers.build_unbound_provider("trajectory reader_factory")
)


def _parse_outcome(
    outcome: str,
) -> tuple[TrajectoryProcessingState | None, str | None]:
    """Parses an outcome filter string into a TrajectoryProcessingState.

    Args:
        outcome: Outcome filter string (e.g. "not_ingested", "no_insight",
            "in_an_insight", or "all"). An empty string or "all" matches any
            outcome.

    Returns:
        A tuple of (state, error_message). On success, error_message is None;
        on failure, state is None and error_message details the invalid value.
    """
    normalized = (outcome or "").strip()
    if normalized.lower() in ("", "all"):
        return None, None
    try:
        return TrajectoryProcessingState(normalized.lower()), None
    except ValueError:
        allowed = ", ".join(o.value for o in TrajectoryProcessingState)
        return None, f"invalid outcome {outcome!r}; expected one of: {allowed}."


async def count_investigation_trajectory_outcomes(
    tool_context: LaunchContext,
    *,
    window_start: str = "",
    window_end: str = "",
) -> dict[str, Any]:
    """Aggregates daily counts of sampled trajectories by processing outcome.

    Args:
        tool_context: Launch context providing access to session state.
        window_start: ISO instant lower bound for recorded trajectories; empty
            for no lower bound.
        window_end: ISO instant upper bound for recorded trajectories; empty
            for no upper bound.

    Returns:
        Dictionary mapping "days" to a list of daily outcome counts sorted
        oldest first ({"days": [{"day": ..., "outcome": ...,
        "trajectories": N, "estimated_trajectories": X}]}), or {"error": ...}
        on failure. Outcomes are "not_ingested", "no_insight", or
        "in_an_insight". Days without trajectories are omitted. "trajectories"
        counts the sampled trajectories. Investigations sample some
        trajectories more often than others, so "estimated_trajectories" is
        how many trajectories of all traffic they stand for, the sum of
        1 / p: use it for daily figures about all traffic. It is not scaled
        to the trajectories each window held, as an investigation's own
        estimates are, so the two need not agree. It is null when a
        trajectory was recorded without its sampling probability; use
        "trajectories" then. Note that "no_insight" includes both passing
        trajectories and unclustered failures because the store retains only
        cluster-level results rather than per-trajectory evaluations.
    """
    state = tool_context.state
    try:
        # Offload synchronous BigQuery I/O to avoid blocking the ADK event loop.
        days = await asyncio.to_thread(
            lambda: reader_factory(state).count_daily_outcomes(
                window_start=window_start or None,
                window_end=window_end or None,
            )
        )
    except Exception as exc:
        logger.warning(
            "trajectories: count_investigation_trajectory_outcomes failed: %s",
            exc,
        )
        return {"error": f"failed to read trajectory outcomes: {exc}"}
    return {"days": [d.model_dump(mode="json") for d in days]}


async def list_investigation_trajectories(
    tool_context: LaunchContext,
    *,
    investigation_id: str = "",
    outcome: str = "",
    window_start: str = "",
    window_end: str = "",
    page_token: str = "",
) -> dict[str, Any]:
    """Lists investigation trajectories newest first, with pagination.

    Enables drill-down inspection for `count_investigation_trajectory_outcomes`
    by passing the same time window and outcome segment.

    Args:
        tool_context: Launch context providing access to session state.
        investigation_id: Sweep investigation ID to filter by; empty returns all sweeps.
        outcome: Outcome category filter ("not_ingested", "no_insight", or
            "in_an_insight"); empty returns all outcomes.
        window_start: ISO instant lower bound for recorded trajectories.
        window_end: ISO instant upper bound for recorded trajectories.
        page_token: Pagination token from a previous call's `next_page_token`;
            omit for the first page.

    Returns:
        Dictionary with "investigation_trajectories", "total" count, and "next_page_token"
        (or None if on the final page), or {"error": ...} on failure. Each
        trajectory includes conversation ID, ingestion status, source trace IDs,
        and a Cloud Trace console URL (or empty string if no trace IDs exist).
    """
    parsed, error = _parse_outcome(outcome)
    if error:
        return {"error": error}
    offset = decode_page_token(page_token)
    state = tool_context.state
    try:
        reader = reader_factory(state)
        rows, total = await asyncio.to_thread(
            lambda: reader.list_investigation_trajectories(
                investigation_id=investigation_id or None,
                outcome=parsed,
                window_start=window_start or None,
                window_end=window_end or None,
                limit=TRAJECTORIES_PAGE_SIZE,
                offset=offset,
            )
        )
    except Exception as exc:
        logger.warning(
            "trajectories: list_investigation_trajectories failed: %s", exc
        )
        return {"error": f"failed to list trajectories: {exc}"}
    # Traces are kept in the observed agent's project, not AQuA's.
    project_id = effective_config.load(state).resolve_observed_project_id()
    next_offset = offset + len(rows)
    return {
        "investigation_trajectories": [
            format_linked_trajectory(row, project_id) for row in rows
        ],
        "total": total,
        "next_page_token": (
            encode_page_token(next_offset) if next_offset < total else None
        ),
    }


def format_linked_trajectory(
    trajectory: InvestigationTrajectory, project_id: str
) -> dict[str, Any]:
    """Serializes a trajectory and attaches a Cloud Trace console link.

    Generates the same schema used by `insight_tools` for occurrences to ensure
    consistent representations across chart items and insight conversation lists.

    Args:
        trajectory: InvestigationTrajectory record to serialize.
        project_id: GCP project ID used to build trace console URLs.

    Returns:
        Serialized trajectory dictionary containing all trajectory fields plus
        a "console_url" key.
    """
    return {
        **trajectory.model_dump(mode="json"),
        "console_url": build_trace_console_url(
            project_id, trajectory.source_trace_ids
        ),
    }


async def get_trajectory_bundle(
    tool_context: LaunchContext,
    *,
    trajectory_id: str = "",
    investigation_id: str = "",
    include_findings: bool = False,
) -> dict[str, Any]:
    """Retrieves a trajectory bundle for the dashboard's trajectory view.

    Args:
        tool_context: Launch context providing access to session state.
        trajectory_id: Target trajectory ID (matches the trajectory ID in the
            URL, projected from occurrence trajectory IDs).
        investigation_id: Optional investigation ID used to attach trace links and
            investigation metadata. Omitted from the bundle lookup because
            trajectory bundles are stored independently of investigations.
        include_findings: Whether to read the stored findings about the
            trajectory, of every investigation, into the bundle's
            "findings", at the cost of one more query.

    Returns:
        Dictionary mapping "trajectory_bundle" to the bundle, or
        {"error": ...} on failure. The bundle includes "status", "step_count", and
        "steps_returned" to distinguish unarchived, expired, and empty
        conversations. With `include_findings` it includes "findings": a
        list, or None when that read failed; an empty list does not mean the
        conversation passed, since findings are kept only where they were
        clustered into an insight.
    """
    if not trajectory_id:
        return {"error": "trajectory_id is required"}
    state = tool_context.state
    try:
        # Offload synchronous BigQuery I/O to avoid blocking the ADK event loop.
        found = await asyncio.to_thread(
            lambda: reader_factory(state).get_trajectory_bundles(
                [trajectory_id]
            )
        )
    except Exception as exc:
        logger.warning("trajectories: get_trajectory_bundle failed: %s", exc)
        return {"error": f"failed to read the conversation: {exc}"}

    bundle = bundles.format_bundle(trajectory_id, found.get(trajectory_id))
    if include_findings:
        trajectory, bundle["findings"] = await asyncio.gather(
            _get_linked_trajectory(state, investigation_id, trajectory_id),
            _list_trajectory_findings(state, trajectory_id),
        )
    else:
        trajectory = await _get_linked_trajectory(
            state, investigation_id, trajectory_id
        )
    if trajectory is not None:
        bundle["trajectory"] = trajectory
    return {"trajectory_bundle": bundle}


async def _list_trajectory_findings(
    state: ADKStateLike, trajectory_id: str
) -> list[dict[str, Any]] | None:
    """Reads the stored findings about a conversation.

    Best-effort and non-fatal, as `_get_linked_trajectory` is: the
    conversation remains readable without its findings.

    Args:
        state: Session state used to initialize the trajectory reader.
        trajectory_id: Target trajectory ID.

    Returns:
        The findings as JSON-safe dictionaries, newest occurrence first, or
        None if the read fails.
    """
    try:
        findings = await asyncio.to_thread(
            lambda: reader_factory(state).list_trajectory_findings(
                trajectory_id, limit=TRAJECTORY_FINDINGS_OCCURRENCES
            )
        )
    except Exception as exc:
        logger.warning(
            "trajectories: reading the findings of %s failed: %s",
            trajectory_id,
            exc,
        )
        return None
    return [finding.model_dump(mode="json") for finding in findings]


async def _get_linked_trajectory(
    state: ADKStateLike, investigation_id: str, trajectory_id: str
) -> dict[str, Any] | None:
    """Fetches sweep index metadata and console link for a conversation.

    Lookup is best-effort and non-fatal: it provides the console link and
    ingestion status for the trajectory view, but the conversation remains useful
    without them. Missing rows occur when the investigation/trajectory pair does not exist
    or when a URL is manually modified.

    Args:
        state: Session state used to initialize the trajectory reader and config.
        investigation_id: Sweep investigation ID to look up.
        trajectory_id: Target trajectory ID.

    Returns:
        Serialized trajectory dictionary with console link, or None if investigation_id
        is empty, the row is not found, or lookup fails.
    """
    if not investigation_id:
        return None
    try:
        rows = await asyncio.to_thread(
            lambda: reader_factory(state).get_investigation_trajectories(
                [(investigation_id, trajectory_id)]
            )
        )
    except Exception as exc:
        logger.warning(
            "trajectories: resolving %s failed: %s", trajectory_id, exc
        )
        return None
    row = rows.get((investigation_id, trajectory_id))
    if row is None:
        return None
    return format_linked_trajectory(
        row, effective_config.load(state).resolve_observed_project_id()
    )


async def get_trajectory_attachment(
    tool_context: LaunchContext,
    *,
    trajectory_id: str = "",
    sha256: str = "",
    investigation_id: str = "",
    location: str = "",
    include_bytes: bool = False,
) -> dict[str, Any]:
    """Retrieves one attachment an ATIF trajectory's manifest lists.

    1. Picks the entries of the selected agent's stored copy of the
       trajectory (the copy `get_trajectory_bundle` returns) whose digest is
       `sha256`, and whose `location` is `location` when one is given. A
       caller cannot name an arbitrary object, the copy of another
       trajectory, or the producer's file, which the manifest does not list.
    2. Trusts the entry's `uri` only when it is the name the trajectory file
       store (`TrajectoryFileStore`) gives these bytes for this agent
       (`_resolve_copy_name`), so a manifest row cannot point at another
       agent's copy or at other objects.
    3. Reads the bytes only when asked, and only up to
       `MAX_ENGINE_ATTACHMENT_BYTES`.

    Error messages are fixed: the exception, which can name the bucket, the
    object, the table or the principal, is logged here instead.

    Args:
        tool_context: Launch context providing access to session state.
        trajectory_id: Trajectory the attachment belongs to.
        sha256: Lowercase hexadecimal digest of the attachment.
        investigation_id: Investigation the dashboard page is opened from.
            Not used for the lookup, as in `get_trajectory_bundle`; carried so
            a read-only viewer's host backend can refuse attachments of
            investigations it does not show.
        location: The entry's `location`, to pick one entry when the same
            bytes are listed for several parts with different media types;
            empty for any entry with the digest.
        include_bytes: Whether to read the copy and return its bytes, for a
            dashboard that cannot read the jobs bucket itself: a standalone
            run, a read-only viewer, or a local dashboard without
            `AQA_JOBS_GCS_BUCKET`.

    Returns:
        ``{"attachment": {sha256, media_type, size_bytes, uri}}``, with
        ``data_base64`` when `include_bytes` is set. When the selected entries
        disagree on the media type, `media_type` is
        ``application/octet-stream``, so the bytes are served as a download.
        Otherwise ``{"error": ...}``, with `ATTACHMENT_NOT_FOUND` true when
        nothing is listed or the copy is gone, and `ATTACHMENT_TOO_LARGE`
        true when the bytes are over the cap.
    """
    del investigation_id
    if not trajectory_id:
        return {"error": "trajectory_id is required"}
    if not _SHA256_RE.fullmatch(sha256):
        return {
            "error": "sha256 must be 64 lowercase hexadecimal digits",
            ATTACHMENT_NOT_FOUND: True,
        }
    state = tool_context.state
    try:
        agent_key = effective_config.load(state).resolve_agent_key()
        found = await asyncio.to_thread(
            lambda: reader_factory(state).get_trajectory_attachments(
                [trajectory_id]
            )
        )
    except Exception as exc:
        logger.warning(
            "trajectories: reading an attachment's manifest failed: %s: %s",
            type(exc).__name__,
            exc,
        )
        return {"error": "could not read the trajectory's manifest"}
    entries = [
        a
        for a in found.get(trajectory_id, [])
        if a.sha256 == sha256 and (not location or a.location == location)
    ]
    if not entries:
        return {
            "error": "the trajectory lists no such attachment",
            ATTACHMENT_NOT_FOUND: True,
        }
    attachment = entries[0]
    jobs_store = objects_store.jobs_store_factory()
    uri = _resolve_copy_name(attachment, agent_key, jobs_store)
    if uri is None:
        logger.warning(
            "trajectories: a manifest entry names an object that is not this "
            "agent's copy of its digest"
        )
        return {
            "error": "the manifest names no attachment copy",
            ATTACHMENT_NOT_FOUND: True,
        }
    media_types = {_extract_base_media_type(a.media_type) for a in entries}
    entry: dict[str, Any] = {
        "sha256": attachment.sha256,
        "media_type": attachment.media_type
        if len(media_types) == 1
        else "application/octet-stream",
        "size_bytes": attachment.size_bytes,
        "uri": uri,
    }
    if not include_bytes:
        return {"attachment": entry}
    if attachment.size_bytes > MAX_ENGINE_ATTACHMENT_BYTES:
        return _build_too_large_error(attachment.size_bytes)
    try:
        data = await asyncio.to_thread(
            lambda: read_trajectory_file(jobs_store, uri)
        )
    except Exception as exc:
        logger.warning(
            "trajectories: reading an attachment failed: %s: %s",
            type(exc).__name__,
            exc,
        )
        return {"error": "could not read the attachment"}
    if data is None:
        return {
            "error": "the attachment's copy is gone",
            ATTACHMENT_NOT_FOUND: True,
        }
    # The manifest's size is checked before the read; this catches a copy
    # that does not match it.
    if len(data) > MAX_ENGINE_ATTACHMENT_BYTES:
        return _build_too_large_error(len(data))
    entry["data_base64"] = base64.b64encode(data).decode("ascii")
    return {"attachment": entry}


def _resolve_copy_name(
    attachment: TrajectoryAttachment,
    agent_key: str,
    jobs_store: objects_store.ObjectStore,
) -> str | None:
    """Checks that an entry's `uri` is the selected agent's copy in the jobs store.

    Extracts the 4-segment relative name
    ``aqa-trajectory-files/<agent key>/<YYYY-MM-DD>/<sha256>`` and verifies
    that `jobs_store.uri(name)` reproduces `attachment.uri`, so a manifest row
    cannot point at another bucket, another directory, or another agent's copy.

    Args:
        attachment: The manifest entry.
        agent_key: The agent the request selected.
        jobs_store: The deployment's jobs object store.

    Returns:
        The relative object name under ``aqa-trajectory-files/`` when valid,
        else None.
    """
    name = extract_trajectory_file_name(
        attachment.uri, agent_key=agent_key, sha256=attachment.sha256
    )
    if name is None:
        return None
    return name if attachment.uri == jobs_store.uri(name) else None


def _extract_base_media_type(media_type: str) -> str:
    """Extracts a media type without parameters, lowercased.

    Args:
        media_type: A media type such as ``image/PNG; x=1``.

    Returns:
        The type and subtype, such as ``image/png``.
    """
    return media_type.split(";", 1)[0].strip().lower()


def _build_too_large_error(size_bytes: int) -> dict[str, Any]:
    """Builds the error for bytes over `MAX_ENGINE_ATTACHMENT_BYTES`.

    Args:
        size_bytes: Size of the attachment.

    Returns:
        The error, with `ATTACHMENT_TOO_LARGE` true.
    """
    return {
        "error": (
            f"the attachment is {size_bytes} bytes, too large to serve this "
            f"way (the limit is {MAX_ENGINE_ATTACHMENT_BYTES} bytes); a "
            "dashboard that can read the jobs bucket streams it"
        ),
        ATTACHMENT_TOO_LARGE: True,
    }
