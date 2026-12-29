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

"""Ingests one ATIF document from a `TrajectorySource` or `BigQueryAtifFetcher`.

`ingest_atif_document` runs six stages for every source, in order:

1. Check for a source load failure and validate the JSON with `aqua_atif`. A
   document that fails validation, or has invalid `extra.aqua` keys, is
   `not_ingested`, and its reason is stored on its row.
2. Resolve the trajectory id and reject duplicates.
3. Copy each attachment to the trajectory file store and strip inline `data:`
   URL payloads from `source.path` in the stored document.
4. Record tool errors in `extra.aqua.error`.
5. Add markers for missing data to `extra.aqua.missing`.
6. Compute the ingest status: `partial` when any marker has reason
   `read_error`, `invalid_content`, `path_traversal`, or `too_large`; otherwise
   `ingested`.

Stages 4 to 6 run in `aqua_atif.annotate_document`. The file's location and
object time are stored on the manifest rather than in the document.

Wiring::

    atif_fetcher.AtifFetcher, bigquery_atif_fetcher.BigQueryAtifFetcher
        │ load_and_ingest(), record()
        ▼
    AtifDocumentIngestor ──► TrajectoryRecorder.add(), IngestionCounts
        │
        ▼
    ingest_atif_document ──► aqua_atif: validate_document(),
        │                    annotate_document()
        ├─► AttachmentReader.read_attachment(), hash_attachment(),
        │                    decode_inline_attachment()
        └─► TrajectoryFileStore.store_file(), copy_gcs_file()
"""

from __future__ import annotations

import collections
import dataclasses
import hashlib
import logging
from typing import TYPE_CHECKING, Any, Protocol

from ambient_quality_agent.tools.ingestion.atif_references import (
    EMPTY_PATH,
    AtifLimits,
    PathForm,
    resolve_path_form,
)
from ambient_quality_agent.tools.ingestion.models import (
    IngestedTrajectory,
    IngestionCounts,
    SamplingRecord,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    MAX_ATTACHMENT_BYTES,
    AttachmentUnreadableError,
    ExternalAttachment,
    FailedDocument,
    InlineAttachment,
    LoadedDocument,
    ResolvedAttachment,
    bound_text,
    check_data_url,
    decode_inline_attachment,
)
from ambient_quality_agent.tools.trajectories.models import (
    AtifProvenance,
    IngestStatus,
    TrajectoryAttachment,
)
from aqua_atif import (
    AQUA_KEY,
    MAX_REASON_LENGTH,
    DocumentRejectedError,
    HolderKind,
    JsonPath,
    MissingMarker,
    PendingMissingMarker,
    Reason,
    annotate_document,
    format_json_path,
    format_location,
    format_path,
    get_aqua,
    get_value,
    list_holders,
    list_placed_markers,
    resolve_agent_revision,
    split_holder_path,
    validate_document,
)

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator, Mapping, Sequence

    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )
    from ambient_quality_agent.tools.trajectories.recorder import (
        NullTrajectoryRecorder,
        TrajectoryRecorder,
    )


class AttachmentReader(Protocol):
    """Reads bytes of an external attachment resolved during loading."""

    def read_attachment(self, attachment: ExternalAttachment) -> bytes:
        """Reads the bytes of `attachment`.

        Args:
            attachment: External attachment resolved from a document.

        Returns:
            Attachment bytes within the attachment cap.
        """
        ...


logger = logging.getLogger(__name__)

DUPLICATE_TRAJECTORY_ID = "duplicate trajectory_id"
"""Rejection reason when another root in the sweep already holds the id."""

INGEST_ERROR = "could not ingest the document"
"""Rejection reason when ingestion fails unexpectedly; the exception type is
logged."""

MAX_SESSION_ID_CHARS = 1024
"""Maximum characters in a root `session_id` stored on a row."""

MAX_TRAJECTORY_ID_CHARS = 1024
"""Maximum characters in a trajectory id stored on a row."""

_DEFAULT_MEDIA_TYPE = "application/octet-stream"
"""Fallback media type for an attachment part that specifies none."""

_MAX_PLACEHOLDER_MEDIA_TYPE_CHARS = 100
"""Maximum characters of a part's `media_type` echoed in a stripped `data:` placeholder."""

_MEDIA_PART_TYPES = ("image", "audio")
_BRIDGE_MEDIA_PART_TYPES = ("image", "audio", "file")


@dataclasses.dataclass(frozen=True)
class IngestedDocument:
    """Ingestion result for one loaded document.

    Attributes:
        trajectory_id: Row and bundle id: the resolved trajectory id, or a row
            id assigned by `reject_loaded_document` when rejected.
        status: Ingestion status (`ingested`, `partial`, or `not_ingested`).
        reason: Why the document is `not_ingested`, or None otherwise.
        document: Stored document (the producer's JSON plus `extra.aqua`), or
            None when `not_ingested`.
        session_id: Root `session_id` for `source_session_id`, or None when
            absent or longer than `MAX_SESSION_ID_CHARS`.
        agent_revision: Root `agent.version` from `resolve_agent_revision`, or
            empty string when absent.
        provenance: Original ATIF trajectory file metadata and copied
            attachment records.
        size_bytes: Total raw JSON bytes reported by the source for this
            document, or 0 when unreported.
    """

    trajectory_id: str
    status: IngestStatus
    reason: str | None = None
    document: dict[str, Any] | None = None
    session_id: str | None = None
    agent_revision: str = ""
    provenance: AtifProvenance = dataclasses.field(
        default_factory=AtifProvenance
    )
    size_bytes: int = 0


class AtifDocumentIngestor:
    """Shared per-sweep ATIF ingestion, recording, and counting engine.

    Used by both `AtifFetcher` (file/object-store transport) and
    `BigQueryAtifFetcher` (BigQuery transport) so duplicate-id ledgers,
    attachment copying, error isolation, outcome recording, and count tracking
    share one code path.
    """

    def __init__(
        self,
        *,
        recorder: TrajectoryRecorder | NullTrajectoryRecorder,
        counts: IngestionCounts,
        trajectory_file_store: TrajectoryFileStore | None,
        source: AttachmentReader | None = None,
        copy_attachments: bool = True,
    ) -> None:
        """Initializes the sweep-scoped ingestor.

        Args:
            recorder: Recorder receiving each attempted trajectory.
            counts: Shared ingestion counters mutated as trajectories complete.
            trajectory_file_store: Store for copied attachments, or None
                (treated as a failing store when `copy_attachments` is True).
            source: Reader for external attachments, or None when only inline
                `data:` attachments may be copied.
            copy_attachments: Whether attachment copying is enabled. When False
                (such as selector previews or `AQA_STORE_TRAJECTORY_FILES=false`),
                attachments are marked `out_of_scope` without warnings instead
                of `read_error`.
        """
        self._recorder = recorder
        self._counts = counts
        self._trajectory_file_store = trajectory_file_store
        self._source = source
        self._copy_attachments = copy_attachments
        self._ledger: dict[str, str] = {}

    def load_and_ingest(
        self,
        key: str,
        load: Callable[[], LoadedDocument | FailedDocument],
        *,
        propagate: tuple[type[BaseException], ...] = (),
    ) -> IngestedDocument:
        """Loads and ingests one document, isolating unexpected errors to `key`.

        Args:
            key: Document identifier used as fallback trajectory id on failure.
            load: Zero-argument callable producing a `LoadedDocument` or
                `FailedDocument`.
            propagate: Exception types re-raised unchanged instead of turning
                into `INGEST_ERROR` (for example `GoogleAPIError` on outages).

        Returns:
            The `IngestedDocument` outcome for `key`.
        """
        loaded: LoadedDocument | FailedDocument | None = None
        try:
            loaded = load()
            return ingest_atif_document(
                loaded,
                source=self._source,
                ledger=self._ledger,
                trajectory_file_store=self._trajectory_file_store,
                copy_attachments=self._copy_attachments,
            )
        except Exception as exc:
            if propagate and isinstance(exc, propagate):
                raise
            logger.warning(
                "Ingesting ATIF document %r failed: %s",
                bound_text(key),
                type(exc).__name__,
            )
            return reject_loaded_document(
                FailedDocument(
                    key=key,
                    reason=INGEST_ERROR,
                    source_uri=(
                        loaded.source_uri if loaded is not None else None
                    ),
                    source_updated_at=(
                        loaded.source_updated_at if loaded is not None else None
                    ),
                ),
                INGEST_ERROR,
                ledger=self._ledger,
            )

    def record(
        self,
        ingested: IngestedDocument,
        *,
        session_id: str | None = None,
        trace_ids: Sequence[str] = (),
        sampling: SamplingRecord | None = None,
    ) -> IngestedTrajectory | None:
        """Records `ingested`, updates `counts`, and builds `IngestedTrajectory`.

        Args:
            ingested: Ingestion outcome from `load_and_ingest`.
            session_id: Caller-supplied session id taking precedence over
                `ingested.session_id` when truthy and within
                `MAX_SESSION_ID_CHARS` (preserves session ids on failed
                BigQuery rows while dropping oversized values).
            trace_ids: Cloud Trace ids belonging to the trajectory.
            sampling: Sampling record for the trajectory, or None.

        Returns:
            An `IngestedTrajectory` ready for `Page.trajectories`, or None
            when the document was not ingested.
        """
        status = ingested.status
        resolved_session_id = (
            _bound_session_id(session_id) or ingested.session_id
        )
        self._recorder.add(
            trajectory_id=ingested.trajectory_id,
            session_id=resolved_session_id,
            trace_ids=trace_ids,
            status=status,
            agent_revision=ingested.agent_revision,
            trajectory=ingested.document,
            provenance=ingested.provenance,
            reason=ingested.reason,
            sampling=sampling,
        )
        if ingested.document is None or status is IngestStatus.NOT_INGESTED:
            self._counts.failed += 1
            return None
        if status is IngestStatus.PARTIAL:
            self._counts.partial += 1
        else:
            self._counts.ingested += 1
        return IngestedTrajectory(
            trajectory_id=ingested.trajectory_id,
            document=ingested.document,
            partial=status is IngestStatus.PARTIAL,
            attachments=ingested.provenance.attachments,
        )


def resolve_trajectory_id(document: Mapping[str, Any], key: str) -> str:
    """Resolves the trajectory id of a root document.

    Uses `trajectory_id` when it is a non-blank string with at most
    `MAX_TRAJECTORY_ID_CHARS` characters; otherwise falls back to `key` (for a
    file source, the path relative to the prefix) so oversized ids cannot break
    row loading. Both stay stable across sweeps. `session_id` is skipped
    because a root shares it with its continuations and subagents.

    Args:
        document: Root trajectory document.
        key: Document key in its source.

    Returns:
        The resolved trajectory id.
    """
    trajectory_id = document.get("trajectory_id")
    if (
        isinstance(trajectory_id, str)
        and trajectory_id.strip()
        and len(trajectory_id) <= MAX_TRAJECTORY_ID_CHARS
    ):
        return trajectory_id
    return key


def ingest_atif_document(
    loaded: LoadedDocument | FailedDocument,
    *,
    source: AttachmentReader | None = None,
    ledger: dict[str, str],
    trajectory_file_store: TrajectoryFileStore | None,
    copy_attachments: bool = True,
) -> IngestedDocument:
    """Validates, copies attachments for, and annotates one loaded document.

    Never raises for document errors: rejections return `not_ingested` with a
    reason, and unreadable or uncopyable attachments add markers that make the
    document `partial`.

    Args:
        loaded: Result returned for the document's key.
        source: Reader for external attachments, or None when only inline
            `data:` attachments may be copied.
        ledger: Mapping of trajectory ids claimed so far in this sweep to
            their origins (`source_uri`, or `key` when the source has no URIs).
        trajectory_file_store: Store for attachment copies, or None (treated as
            a failing store when `copy_attachments` is True).
        copy_attachments: Whether attachment copying is enabled. When False,
            attachments are omitted with `Reason.OUT_OF_SCOPE` instead of
            `Reason.READ_ERROR`.

    Returns:
        The ingestion result, including the annotated document when ingested.
    """
    # 1. Check for a source load failure and validate.
    if isinstance(loaded, FailedDocument):
        return reject_loaded_document(loaded, loaded.reason, ledger=ledger)
    document = loaded.document
    try:
        validated = validate_document(document)
    except DocumentRejectedError as err:
        return reject_loaded_document(loaded, err.reason, ledger=ledger)
    oversized_subagent_id = _find_oversized_subagent_id(document)
    if oversized_subagent_id is not None:
        return reject_loaded_document(
            loaded,
            f"{format_location(oversized_subagent_id)}: exceeds "
            f"{MAX_TRAJECTORY_ID_CHARS} characters",
            ledger=ledger,
        )
    # 2. Check that another file has not already claimed the trajectory id.
    origin = resolve_origin(loaded)
    trajectory_id = resolve_trajectory_id(document, loaded.key)
    if trajectory_id in ledger and ledger[trajectory_id] != origin:
        return reject_loaded_document(
            loaded, DUPLICATE_TRAJECTORY_ID, ledger=ledger
        )
    # 3. Copy attachments and strip inline `data:` URL blobs from the document.
    attachments, copy_markers, copied_inline_digests = _copy_attachments(
        document,
        loaded.locations,
        trajectory_id=trajectory_id,
        source=source,
        store=trajectory_file_store,
        copy_attachments=copy_attachments,
    )
    _strip_inline_data_urls(document, copied_inline_digests)
    # 4-6. Annotate errors, markers, and ingest status.
    status = IngestStatus(
        annotate_document(
            document,
            markers=[*loaded.markers, *validated.markers, *copy_markers],
        ).value
    )
    _log_marker_reasons(document, trajectory_id, status)
    ledger[trajectory_id] = origin
    return IngestedDocument(
        trajectory_id=trajectory_id,
        status=status,
        document=document,
        session_id=extract_session_id(document),
        agent_revision=resolve_agent_revision(document) or "",
        provenance=AtifProvenance(
            source_uri=loaded.source_uri,
            source_updated_at=loaded.source_updated_at,
            attachments=tuple(attachments),
        ),
        size_bytes=loaded.size_bytes or 0,
    )


def resolve_origin(loaded: LoadedDocument | FailedDocument) -> str:
    """Resolves the ledger origin for a loaded trajectory.

    Args:
        loaded: Result returned by the source for the document's key.

    Returns:
        `source_uri` when present, or `key` when the source has no URIs.
    """
    return loaded.source_uri or loaded.key


def _bound_session_id(session_id: Any) -> str | None:
    """Validates and length-bounds a session id for `source_session_id`.

    Args:
        session_id: Candidate session id value.

    Returns:
        Non-empty string up to `MAX_SESSION_ID_CHARS`, or None otherwise.
    """
    if (
        isinstance(session_id, str)
        and session_id
        and len(session_id) <= MAX_SESSION_ID_CHARS
    ):
        return session_id
    return None


def extract_session_id(document: Any) -> str | None:
    """Extracts the root `session_id` for `source_session_id`.

    Args:
        document: Parsed root document, validated or not.

    Returns:
        The `session_id` when it is a string with a maximum of
        `MAX_SESSION_ID_CHARS` characters, or None otherwise so oversized values
        cannot break row loading.
    """
    session_id = (
        document.get("session_id") if isinstance(document, dict) else None
    )
    if isinstance(session_id, str) and len(session_id) <= MAX_SESSION_ID_CHARS:
        return session_id
    return None


def reject_loaded_document(
    loaded: LoadedDocument | FailedDocument,
    reason: str,
    *,
    ledger: dict[str, str],
) -> IngestedDocument:
    """Builds a `not_ingested` result for a rejected document and logs why.

    Claims `loaded.key` in `ledger` so no two rows in a sweep share an id. If
    another document already holds that key, appends `#2`, `#3`, and so on.
    Truncates `reason` to `MAX_REASON_LENGTH` printable ASCII characters.

    Args:
        loaded: Result returned by the source for the document's key.
        reason: Rejection reason stored on the row.
        ledger: Mapping of trajectory ids claimed so far in this sweep to
            their origins.

    Returns:
        A `not_ingested` result, preserving the root `session_id` when
        available.
    """
    origin = resolve_origin(loaded)
    row_id = loaded.key
    suffix = 1
    while ledger.setdefault(row_id, origin) != origin:
        suffix += 1
        row_id = f"{loaded.key}#{suffix}"
    reason = bound_text(reason, MAX_REASON_LENGTH)
    logger.warning(
        "ATIF document %r not ingested: %s", bound_text(loaded.key), reason
    )
    return IngestedDocument(
        trajectory_id=row_id,
        status=IngestStatus.NOT_INGESTED,
        reason=reason,
        session_id=extract_session_id(loaded.document)
        if isinstance(loaded, LoadedDocument)
        else None,
        provenance=AtifProvenance(
            source_uri=loaded.source_uri,
            source_updated_at=loaded.source_updated_at,
        ),
    )


def _copy_attachments(
    document: dict[str, Any],
    locations: Mapping[JsonPath, ResolvedAttachment],
    *,
    trajectory_id: str,
    source: AttachmentReader | None,
    store: TrajectoryFileStore | None,
    copy_attachments: bool = True,
) -> tuple[
    list[TrajectoryAttachment],
    list[PendingMissingMarker],
    dict[JsonPath, str],
]:
    """Copies every readable attachment to the trajectory file store.

    Leaves external `source.path` values (relative paths, `gs://`, `http://`,
    and `https://`) unchanged in `document` to preserve what the producer
    recorded and keep internal, TTL-expiring jobs-store URIs out of untrusted
    document JSON; downstream readers resolve copies strictly by `location`
    through `TrajectoryManifest.attachments`. Inline `data:` URL digests are
    returned so `_strip_inline_data_urls` can replace raw inline payloads with
    compact placeholders in the stored document. A file or `data:` URL
    referenced by multiple parts is copied once. When both `source` and `store`
    support GCS-to-GCS copy, external GCS attachments are stream-hashed and
    copied server-side without buffering the full payload in memory. `data:`
    URLs are decoded directly without calling `source`.

    Args:
        document: Validated ATIF document.
        locations: Resolved attachments keyed by content part path.
        trajectory_id: Trajectory id for logging.
        source: Source that reads or hashes external attachments.
        store: Trajectory file store for copies, or None.
        copy_attachments: Whether attachment copying is enabled. When False,
            attachments are omitted with `out_of_scope` markers without
            emitting warnings.

    Returns:
        Tuple of manifest attachment entries, missing markers for parts that
        could not be read (using the source's reason), could not be copied
        (`read_error`), or were skipped because `copy_attachments` is False
        (`out_of_scope`), and a mapping of copied inline `data:` part paths to
        their SHA-256 hex digests.
    """
    attachments: list[TrajectoryAttachment] = []
    markers: list[PendingMissingMarker] = []
    copied: dict[ResolvedAttachment, TrajectoryAttachment] = {}
    copied_inline_digests: dict[JsonPath, str] = {}
    hash_attachment = getattr(source, "hash_attachment", None)
    can_gcs_copy = (
        store is not None
        and store.can_copy_from_gcs()
        and callable(hash_attachment)
        and bool(getattr(source, "can_copy_from_gcs", lambda: False)())
    )
    for part_path, location in locations.items():
        part = get_value(document, part_path)
        if not isinstance(part, dict) or not isinstance(
            part.get("source"), dict
        ):
            continue
        part_source = part["source"]
        media_type = _resolve_part_media_type(part_source)
        entry_location = format_json_path(part_path)
        earlier = copied.get(location)
        if earlier is not None:
            attachments.append(
                earlier.model_copy(
                    update={
                        "location": entry_location,
                        "media_type": media_type,
                    }
                )
            )
            if isinstance(location, InlineAttachment):
                copied_inline_digests[part_path] = earlier.sha256
            continue
        if not copy_attachments:
            markers.append(_build_part_marker(part_path, Reason.OUT_OF_SCOPE))
            continue
        if store is None:
            markers.append(_build_part_marker(part_path, Reason.READ_ERROR))
            logger.warning(
                "Could not copy the attachment at %s of trajectory %r to the "
                "trajectory file store.",
                format_path(part_path),
                bound_text(trajectory_id),
            )
            continue
        use_gcs_copy = (
            can_gcs_copy
            and callable(hash_attachment)
            and isinstance(location, ExternalAttachment)
            and location.uri.startswith("gs://")
        )
        data: bytes | None = None
        generation: int | None = None
        try:
            if (
                use_gcs_copy
                and callable(hash_attachment)
                and isinstance(location, ExternalAttachment)
            ):
                sha256, size_bytes, generation = hash_attachment(location)
            else:
                if isinstance(location, ExternalAttachment):
                    if source is None:
                        raise AttachmentUnreadableError(Reason.OUT_OF_SCOPE)
                    data = source.read_attachment(location)
                else:
                    data = decode_inline_attachment(
                        location, MAX_ATTACHMENT_BYTES
                    )
                sha256 = hashlib.sha256(data).hexdigest()
                size_bytes = len(data)
        except AttachmentUnreadableError as err:
            markers.append(
                _build_part_marker(part_path, err.reason, err.detail)
            )
            logger.warning(
                "Could not read the attachment at %s of trajectory %r: %s",
                format_path(part_path),
                bound_text(trajectory_id),
                err,
            )
            continue
        try:
            if use_gcs_copy and isinstance(location, ExternalAttachment):
                uri = store.copy_gcs_file(
                    location.uri, sha256, source_generation=generation
                )
            elif data is not None:
                uri = store.store_file(data, sha256)
            else:
                continue
        except Exception:
            markers.append(_build_part_marker(part_path, Reason.READ_ERROR))
            logger.warning(
                "Could not copy the attachment at %s of trajectory %r to the "
                "trajectory file store.",
                format_path(part_path),
                bound_text(trajectory_id),
                exc_info=True,
            )
            continue
        entry = TrajectoryAttachment(
            location=entry_location,
            uri=uri,
            media_type=media_type,
            sha256=sha256,
            size_bytes=size_bytes,
        )
        copied[location] = entry
        attachments.append(entry)
        if isinstance(location, InlineAttachment):
            copied_inline_digests[part_path] = sha256
    return attachments, markers, copied_inline_digests


def _resolve_part_media_type(part_source: Mapping[str, Any]) -> str:
    """Resolves a content part's MIME type, falling back to `_DEFAULT_MEDIA_TYPE`.

    Args:
        part_source: The `source` mapping on an ATIF media part.

    Returns:
        Non-empty MIME type string.
    """
    media_type = part_source.get("media_type")
    if isinstance(media_type, str) and media_type:
        return media_type
    return _DEFAULT_MEDIA_TYPE


def _format_inline_data_placeholder(
    media_type: str, *, sha256: str | None
) -> str:
    """Formats the compact `source.path` placeholder replacing a `data:` URL.

    Replaces raw inline payloads so the stored JSON neither duplicates bytes
    already in the trajectory file store nor trips `bundles.MAX_JSON_BYTES`,
    while keeping internal, TTL-expiring jobs-store URIs out of the document.

    Args:
        media_type: Media type declared on the part's `source`.
        sha256: Hex SHA-256 digest when the bytes were copied to the store, or
            None when they were not copied.

    Returns:
        `data:<media_type>;sha256=<digest>` when copied, or
        `data:<media_type>;omitted` otherwise.
    """
    safe_media_type = bound_text(media_type, _MAX_PLACEHOLDER_MEDIA_TYPE_CHARS)
    if sha256 is not None:
        return f"data:{safe_media_type};sha256={sha256}"
    return f"data:{safe_media_type};omitted"


def resolve_inline_attachments(
    document: Mapping[str, Any],
    *,
    max_references: int = AtifLimits().references,
) -> tuple[dict[JsonPath, InlineAttachment], tuple[PendingMissingMarker, ...]]:
    """Resolves inline `data:` attachments and unread-part markers in `document`.

    Walks `message`, `content`, `extra.aqua.message`, and `extra.aqua.content`
    across the root and embedded subagents using the same path classification
    rules as `AtifFileSource`:

    - `http://` and `https://` links are kept untouched with no marker.
    - `data:` URLs up to `max_references` (default `AtifLimits.references`,
      1,000) are validated into `InlineAttachment` entries; malformed,
      oversized, or excess `data:` URLs produce missing markers.
    - Empty paths produce `invalid_content` (`empty_path`).
    - All other paths (`gs://`, other schemes, local paths) are never read and
      produce `out_of_scope` markers so the trajectory stays `ingested` while
      the reviewer knows those parts were not fetched.

    Args:
        document: ATIF document to inspect.
        max_references: Maximum inline `data:` references resolved per
            document.

    Returns:
        Tuple of resolved `InlineAttachment` values keyed by content part path,
        and missing markers for malformed, oversized, excess, or out-of-scope
        media parts.
    """
    locations: dict[JsonPath, InlineAttachment] = {}
    markers: list[PendingMissingMarker] = []
    data_references = 0
    for part_path, _part_source, path in _iter_media_part_sources(document):
        if not path:
            markers.append(
                _build_part_marker(
                    part_path, Reason.INVALID_CONTENT, EMPTY_PATH
                )
            )
            continue
        form = resolve_path_form(path)
        if form is PathForm.LINK:
            continue
        if form is PathForm.DATA:
            if data_references >= max_references:
                markers.append(
                    _build_part_marker(
                        part_path, Reason.TOO_LARGE, str(max_references)
                    )
                )
                continue
            data_references += 1
            try:
                locations[part_path] = check_data_url(
                    path, MAX_ATTACHMENT_BYTES
                )
            except AttachmentUnreadableError as err:
                markers.append(
                    _build_part_marker(part_path, err.reason, err.detail)
                )
            continue
        markers.append(_build_part_marker(part_path, Reason.OUT_OF_SCOPE))
    return locations, tuple(markers)


def _strip_inline_data_urls(
    document: dict[str, Any], copied_inline_digests: Mapping[JsonPath, str]
) -> None:
    """Replaces inline `data:` URLs in `document` with compact placeholders.

    Copied `InlineAttachment` parts get `data:<media_type>;sha256=<digest>`.
    Any other media part carrying a `data:` URL (such as one that could not be
    copied or was rejected as too large or malformed) gets
    `data:<media_type>;omitted` so multi-megabyte inline payloads cannot
    inflate stored JSON or truncate steps in `build_atif_bundle`. Non-`data:`
    paths are left untouched.

    Args:
        document: Validated ATIF document to update in place.
        copied_inline_digests: Copied inline part paths mapped to their
            SHA-256 hex digests.
    """
    for part_path, sha256 in copied_inline_digests.items():
        part = get_value(document, part_path)
        if not isinstance(part, dict) or not isinstance(
            part.get("source"), dict
        ):
            continue
        part_source = part["source"]
        part_source["path"] = _format_inline_data_placeholder(
            _resolve_part_media_type(part_source), sha256=sha256
        )
    for part_path, part_source, path in _iter_media_part_sources(document):
        if part_path in copied_inline_digests:
            continue
        if path[:5].lower() == "data:":
            part_source["path"] = _format_inline_data_placeholder(
                _resolve_part_media_type(part_source), sha256=None
            )


def _iter_media_part_sources(
    document: Mapping[str, Any],
) -> Iterator[tuple[JsonPath, dict[str, Any], str]]:
    """Yields `(part_path, source_dict, path)` for media parts in `document`.

    Args:
        document: ATIF document to walk across root and embedded subagents.

    Yields:
        Tuple of the content part's JSON path, its `source` dict, and its
        string `source.path`.
    """
    for holder in list_holders(document):
        if holder.kind is HolderKind.STEP:
            field = "message"
        elif holder.kind is HolderKind.RESULT:
            field = "content"
        else:
            continue
        yield from _iter_part_list_sources(
            holder.path, holder.value.get(field), (field,), _MEDIA_PART_TYPES
        )
        aqua = get_aqua(holder.value)
        if aqua is not None:
            yield from _iter_part_list_sources(
                holder.path,
                aqua.get(field),
                ("extra", AQUA_KEY, field),
                _BRIDGE_MEDIA_PART_TYPES,
            )


def _iter_part_list_sources(
    holder_path: JsonPath,
    parts: Any,
    field_prefix: JsonPath,
    media_types: tuple[str, ...],
) -> Iterator[tuple[JsonPath, dict[str, Any], str]]:
    """Yields `(part_path, source_dict, path)` for media parts in one list.

    Args:
        holder_path: Path of the step or observation result from the root.
        parts: Candidate list of ATIF content part dicts.
        field_prefix: Relative path from `holder_path` to `parts`.
        media_types: Part `type` values whose `source.path` is inspected.

    Yields:
        Tuple of the content part's JSON path, its `source` dict, and its
        string `source.path`.
    """
    if not isinstance(parts, list):
        return
    for index, part in enumerate(parts):
        if not isinstance(part, dict) or part.get("type") not in media_types:
            continue
        part_source = part.get("source")
        if not isinstance(part_source, dict):
            continue
        path = part_source.get("path")
        if isinstance(path, str):
            yield (*holder_path, *field_prefix, index), part_source, path


def _build_part_marker(
    part_path: JsonPath, reason: Reason, detail: str | None = None
) -> PendingMissingMarker:
    """Builds the marker for a part whose bytes were not copied.

    The marker sits on the step or result holding the part, with the path
    `message[i]`, `content[i]`, `extra.aqua.message[i]`, or
    `extra.aqua.content[i]`.

    Args:
        part_path: Path of the part from the document root.
        reason: The marker reason.
        detail: The marker detail.

    Returns:
        The placed marker.
    """
    holder_path, _, relative = split_holder_path(part_path)
    return PendingMissingMarker(
        holder_path, MissingMarker(format_path(relative), reason, detail)
    )


def _log_marker_reasons(
    document: dict[str, Any], trajectory_id: str, status: IngestStatus
) -> None:
    """Logs how many markers of each reason a document has.

    Args:
        document: The annotated document.
        trajectory_id: Its id.
        status: Its ingest status.
    """
    reasons = collections.Counter(
        str(placed.marker.reason) for placed in list_placed_markers(document)
    )
    logger.info(
        "ATIF trajectory %r is %s; markers by reason: %s",
        bound_text(trajectory_id),
        status,
        dict(sorted(reasons.items())) or "none",
    )


def _find_oversized_subagent_id(document: Mapping[str, Any]) -> JsonPath | None:
    """Finds the first embedded subagent whose `trajectory_id` exceeds the cap.

    Embedded subagent ids become `TrajectoryStep.subagent_path` on every step
    row of the subagent and its descendants, outside the per-step JSON cap.

    Args:
        document: Validated ATIF document.

    Returns:
        Path to the first oversized `trajectory_id`, or None when all fit.
    """
    for holder in list_holders(document):
        if holder.kind is not HolderKind.TRAJECTORY or not holder.path:
            continue
        subagent_id = holder.value.get("trajectory_id")
        if (
            isinstance(subagent_id, str)
            and len(subagent_id) > MAX_TRAJECTORY_ID_CHARS
        ):
            return (*holder.path, "trajectory_id")
    return None
