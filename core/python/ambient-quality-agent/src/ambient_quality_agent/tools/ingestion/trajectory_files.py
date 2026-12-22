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

"""Store the files a conversation carries and link them from the eval case.

Every ingestion source maps its rows to `EvalCase` objects whose parts can hold
file bytes as ``inline_data`` (see `message_parts`). `store_trajectory_files`
writes those bytes to the jobs store and replaces each part with a
``file_data`` link, so the trajectory store and the reviewer receive the link
in place of the bytes. A top-level file that is not stored becomes a text
placeholder that names its MIME type, size and digest; one inside a function
response stays as it is.

The name "trajectory files" avoids a clash with ``aqua attach``, which attaches
an observed agent to AQuA.

ATIF ingestion keeps the copies of a document's attachments in the same
`TrajectoryFileStore` (see `ingestion.atif_ingest`), under the size limits
of the ATIF source rather than `MAX_TRAJECTORY_FILE_BYTES`.

The evaluation service forwards every ``file_data`` part to its judge model,
and the code metrics read a case's messages as text, so each of them gets a
copy of a case in which each trajectory-file link is placeholder text (see
`build_case_without_trajectory_files`).

The session reviewer's ``ask_about_file`` tool reads a linked file back through
`TrajectoryFileStore`, which accepts only links to its own objects.

Wiring::

    BigQueryEvalCaseFetcher._map_page
        │ store_trajectory_files()
        ▼
    store_trajectory_files ──► TrajectoryFileStore.store_file()
                                │ write_bytes(), uri()
                                ▼
                            ObjectStore (jobs store)

    reviewer.review_trajectory ──► prompts.build_review_prompt()
                                  ──► TrajectoryFileStore.resolve_object_name()
                                  ──► TrajectoryFileStore.link_prefix
    AttachmentTool.run_async ──► TrajectoryFileStore.resolve_object_name()
                             ──► TrajectoryFileStore.read_file()
                                  │ uri(), read_bytes()
                                  ▼
                              ObjectStore (jobs store)

    AgentPlatformEvalService.evaluate ─┐
    runner.build_instance ─────────────┼─► build_case_without_trajectory_files()
    remote.build_request_dataset ──────┘
"""

from __future__ import annotations

import dataclasses
import datetime as dt
import hashlib
import logging
import re
from collections.abc import Callable
from typing import TYPE_CHECKING

from ambient_quality_agent.tools.ingestion.message_parts import (
    DEFAULT_MIME_TYPE,
    build_attachment_placeholder,
    build_digest_placeholder_text,
)
from ambient_quality_agent.tools.objects.store import StorageNotConfiguredError
from google.genai.types import (
    FileData,
    FunctionResponseFileData,
    FunctionResponsePart,
    Part,
)

if TYPE_CHECKING:
    from agentplatform._genai.types import EvalCase
    from ambient_quality_agent.tools.objects.store import ObjectStore

logger = logging.getLogger(__name__)

TRAJECTORY_FILES_PREFIX = "aqa-trajectory-files/"
"""Top-level prefix for trajectory files in the jobs store. Placed at the root
because GCS lifecycle rules match only prefix starts, and the jobs bucket
deletes these objects by age."""

MAX_TRAJECTORY_FILE_BYTES = 20 * 1024 * 1024
"""Maximum file size stored (20 MiB). Bounds upload and stored object size;
bytes are already decoded in memory when checked. See
`TrajectoryFilesReport.not_stored` for other exclusions."""

_LOGGABLE_MIME_TYPE = re.compile(r"[\w.+-]+/[\w.+-]+", re.ASCII)
"""MIME type pattern safe to log, avoiding free-text telemetry values (such as
``data:`` URI headers with line breaks)."""

_DATED_DIGEST_PATTERN = r"[0-9]{4}-[0-9]{2}-[0-9]{2}/[0-9a-f]{64}"
"""Object name suffix after the agent segment: `<YYYY-MM-DD>/<sha256 hex>`."""

_DATED_DIGEST = re.compile(_DATED_DIGEST_PATTERN, re.ASCII)

_TRAJECTORY_FILE_LINK = re.compile(
    rf"(?:^|/){re.escape(TRAJECTORY_FILES_PREFIX)}[^/]+/{_DATED_DIGEST_PATTERN}\Z"
)
"""Suffix pattern matching a trajectory-file link in ``gs://`` or file-path
form."""

_DATE_SEGMENT_RE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")
"""ISO calendar date segment ``YYYY-MM-DD`` inside a trajectory-file name."""

_SCHEME_RE = re.compile(r"[A-Za-z][A-Za-z0-9+.-]*://")
"""URL scheme prefix."""


def is_trajectory_file_name(name: str) -> bool:
    """Checks whether an object name is under `TRAJECTORY_FILES_PREFIX`.

    Refuses empty, `.` and `..` segments so a stored record cannot address
    objects outside `aqa-trajectory-files/` in the jobs bucket.

    Args:
        name: Relative object name in the jobs store.

    Returns:
        True for a valid object name under `TRAJECTORY_FILES_PREFIX`.
    """
    return name.startswith(TRAJECTORY_FILES_PREFIX) and not any(
        segment in ("", ".", "..") for segment in name.split("/")
    )


def extract_trajectory_file_name(
    uri: str, *, agent_key: str, sha256: str
) -> str | None:
    """Extracts the relative object name from a stored trajectory-file URI.

    Accepts a relative object name, a ``gs://<bucket>/...`` URI, or a local
    path whose tail is
    ``aqa-trajectory-files/<agent key>/<YYYY-MM-DD>/<sha256>``, where
    `<agent key>` matches `agent_key` (with `/` replaced by `_`, as in
    `TrajectoryFileStore`). Rejects other URL schemes, control characters,
    empty segments and traversal segments.

    Args:
        uri: Stored `TrajectoryAttachment.uri` value.
        agent_key: Selected observed agent key.
        sha256: Expected 64-character lowercase hexadecimal SHA-256 digest.

    Returns:
        The 4-segment relative object name under `TRAJECTORY_FILES_PREFIX`,
        or None if `uri` does not match.
    """
    if not uri or any(ch < " " or ch == "\x7f" for ch in uri):
        return None
    if uri.startswith("gs://"):
        rest = uri[len("gs://") :]
        bucket, sep, tail = rest.partition("/")
        if not sep or not bucket or "?" in rest or "#" in rest:
            return None
        candidate = tail
    elif _SCHEME_RE.match(uri):
        return None
    else:
        marker = f"/{TRAJECTORY_FILES_PREFIX}"
        if uri.startswith(TRAJECTORY_FILES_PREFIX):
            prefix, candidate = "", uri
        elif (idx := uri.rfind(marker)) >= 0:
            prefix, candidate = uri[:idx], uri[idx + 1 :]
        else:
            return None
        # Reject traversal segments before the trajectory-files prefix too.
        prefix_parts = prefix.lstrip("/").split("/") if prefix else []
        if any(segment in ("", ".", "..") for segment in prefix_parts):
            return None
    if not is_trajectory_file_name(candidate):
        return None
    parts = candidate.split("/")
    safe_agent = agent_key.replace("/", "_")
    if (
        len(parts) != 4
        or parts[1] != safe_agent
        or _DATE_SEGMENT_RE.fullmatch(parts[2]) is None
        or parts[3] != sha256
    ):
        return None
    return candidate


def read_trajectory_file(store: ObjectStore, name: str) -> bytes | None:
    """Reads one trajectory file by its relative object name.

    Args:
        store: Jobs object store.
        name: Relative object name under `TRAJECTORY_FILES_PREFIX`.

    Returns:
        Raw bytes of the stored object, or None if it does not exist.

    Raises:
        ValueError: If `name` is not a valid name under
            `TRAJECTORY_FILES_PREFIX`.
    """
    if not is_trajectory_file_name(name):
        raise ValueError(
            f"trajectory file name must be under {TRAJECTORY_FILES_PREFIX!r}"
        )
    return store.read_bytes(name)


class TrajectoryFileStore:
    """Stores one agent's trajectory files in an `ObjectStore`.

    Objects are named
    ``aqa-trajectory-files/<agent key>/<YYYY-MM-DD>/<sha256 hex>`` using the UTC
    ingestion date. Because the jobs bucket deletes these objects by age and
    archived conversations are partitioned by ingestion day, objects and the
    rows linking to them expire together. A file ingested on N days produces N
    objects.

    The read side accepts only links and names of objects of this layout
    under this store's agent, so a link from a conversation cannot reach other
    objects in the jobs store.
    """

    def __init__(
        self,
        store: ObjectStore,
        agent_key: str,
        *,
        today: Callable[[], dt.date] = lambda: dt.datetime.now(dt.UTC).date(),
    ) -> None:
        """Initialize the store.

        Args:
            store: The jobs object store.
            agent_key: Key of the observed agent (`/` is replaced with `_` to
                form a single path segment).
            today: Callable returning the UTC ingestion date.
        """
        self._store = store
        self._agent_key = agent_key.replace("/", "_")
        self._today = today

    def _build_object_name(self, sha256_hex: str) -> str:
        """Builds the dated, content-addressed object name for `sha256_hex`.

        Args:
            sha256_hex: Lowercase hexadecimal SHA-256 digest of the file.

        Returns:
            Relative object name under `TRAJECTORY_FILES_PREFIX`.
        """
        return f"{self._agent_prefix}{self._today().isoformat()}/{sha256_hex}"

    def can_copy_from_gcs(self) -> bool:
        """Checks whether the backing object store supports GCS-to-GCS copy.

        Returns:
            True when the store exposes `copy_from_gcs`.
        """
        return callable(getattr(self._store, "copy_from_gcs", None))

    def store_file(self, data: bytes, sha256_hex: str) -> str:
        """Store a file's bytes and return its URI or path.

        Uses a create-if-absent write so an existing object succeeds without
        rewriting identical content. Single-turn and multi-turn ingestion in the
        same sweep read the same sessions, and GCS rate-limits repeated writes
        to the same object name.

        Args:
            data: Raw file bytes.
            sha256_hex: Hex SHA-256 digest of `data`.

        Returns:
            Object URI (`gs://...` when deployed) or local file path (in
            standalone mode).

        Raises:
            StorageNotConfiguredError: If the jobs store has no storage
                configured.
        """
        name = self._build_object_name(sha256_hex)
        self._store.write_bytes(name, data, overwrite=False)
        return self._store.uri(name)

    def copy_gcs_file(
        self,
        source_uri: str,
        sha256_hex: str,
        *,
        source_generation: int | None = None,
    ) -> str:
        """Copies a Cloud Storage object directly into the store and returns its URI.

        Uses create-if-absent semantics (`overwrite=False`) so identical content
        is deduplicated without rewriting existing objects.

        Args:
            source_uri: Source `gs://<bucket>/<object>` URI.
            sha256_hex: Hex SHA-256 digest of the object at `source_generation`.
            source_generation: Optional source object generation to pin during
                the server-side rewrite.

        Returns:
            Destination object URI in this store.

        Raises:
            ValueError: If `source_uri` is not a valid `gs://bucket/object` URI
                or the backing store does not support GCS-to-GCS copy.
            StorageNotConfiguredError: If the jobs store has no storage
                configured.
        """
        copy_from_gcs = getattr(self._store, "copy_from_gcs", None)
        if not callable(copy_from_gcs):
            raise ValueError(
                "Backing object store does not support GCS-to-GCS copy."
            )
        if not source_uri.startswith("gs://"):
            raise ValueError(f"Expected a gs:// URI, got {source_uri!r}.")
        source_bucket, _, source_name = source_uri[len("gs://") :].partition(
            "/"
        )
        if not source_bucket or not source_name:
            raise ValueError(
                f"Expected gs://<bucket>/<object>, got {source_uri!r}."
            )
        name = self._build_object_name(sha256_hex)
        copy_from_gcs(
            name,
            source_bucket,
            source_name,
            source_generation=source_generation,
            overwrite=False,
        )
        return self._store.uri(name)

    def resolve_object_name(self, file_uri: str) -> str | None:
        """Map a link returned by `store_file` back to its object name.

        An end user of the observed agent can send a ``file_data`` part with
        any link. Because AQuA reads the object with its own identity and
        passes what the file shows into findings, a crafted link must not reach
        other objects in the jobs store (such as chat transcripts, job files,
        or another agent's files). The link must match this store's URI for a
        trajectory file under this agent.

        Args:
            file_uri: The ``file_uri`` of a ``file_data`` part.

        Returns:
            The object name, or None if the link does not match a
            trajectory-file object under this store's agent.
        """
        prefix = self.link_prefix
        if not file_uri.startswith(prefix):
            return None
        remainder = file_uri[len(prefix) :]
        if not _DATED_DIGEST.fullmatch(remainder):
            return None
        name = f"{self._agent_prefix}{remainder}"
        # Verify the rebuilt name maps back to `file_uri` so a store with
        # non-identity URI mapping cannot alias another object.
        return name if self._store.uri(name) == file_uri else None

    def read_file(self, name: str) -> bytes | None:
        """Read the bytes of a stored trajectory file.

        Re-validates `name` so the store reads only this agent's trajectory
        files regardless of the caller.

        Args:
            name: Object name returned by `resolve_object_name`.

        Returns:
            The file bytes, or None if the object does not exist (for example,
            after the jobs bucket deletes it by age).

        Raises:
            ValueError: If `name` is not a trajectory-file object name for this
                store's agent.
            StorageNotConfiguredError: If the jobs store has no storage
                configured.
        """
        if not (
            name.startswith(self._agent_prefix)
            and _DATED_DIGEST.fullmatch(name[len(self._agent_prefix) :])
        ):
            raise ValueError("not a trajectory file of this agent")
        return self._store.read_bytes(name)

    @property
    def link_prefix(self) -> str:
        """The prefix of every link that `resolve_object_name` accepts.

        A link must also end in a dated digest, so a matching prefix alone does
        not make a link valid.
        """
        return self._store.uri(self._agent_prefix)

    @property
    def _agent_prefix(self) -> str:
        """Object name prefix of this agent's trajectory files."""
        return f"{TRAJECTORY_FILES_PREFIX}{self._agent_key}/"


@dataclasses.dataclass
class TrajectoryFilesReport:
    """What `store_trajectory_files` did with the files of one case."""

    stored: int = 0
    """Files written to the store, or found there, and linked."""

    not_stored: int = 0
    """Files kept out of the store by design: no store, empty, too large, or
    no storage configured."""

    failed: int = 0
    """Files whose write raised an error."""

    @property
    def total(self) -> int:
        """Number of files the case carried."""
        return self.stored + self.not_stored + self.failed

    def add(self, other: TrajectoryFilesReport) -> None:
        """Add another report's counts to this one.

        Args:
            other: The report to add.
        """
        self.stored += other.stored
        self.not_stored += other.not_stored
        self.failed += other.failed


def store_trajectory_files(
    case: EvalCase, store: TrajectoryFileStore | None
) -> TrajectoryFilesReport:
    """Store the bytes of every file in a case and link them in place.

    Walks every part of every event of every turn:

    1. A part with ``inline_data`` bytes becomes a ``file_data`` link when
       stored, and a digest placeholder text part otherwise.
    2. A ``function_response.parts`` entry with ``inline_data`` bytes becomes a
       ``file_data`` entry when stored, and stays unchanged otherwise, because
       a `FunctionResponsePart` has no text form.

    ``file_data`` parts the agent sent are left as they are.

    Args:
        case: The case to update in place.
        store: Where to store the files; None stores none.

    Returns:
        How many files were stored, not stored and failed.
    """
    report = TrajectoryFilesReport()
    for content_parts in _list_content_parts(case):
        content_parts[:] = [
            _replace_top_level_part(part, store, report)
            for part in content_parts
        ]
    return report


def _replace_top_level_part(
    part: Part, store: TrajectoryFileStore | None, report: TrajectoryFilesReport
) -> Part:
    """Replace a part's file bytes with a link or a placeholder.

    Args:
        part: One part of an event's content.
        store: Where to store the files; None stores none.
        report: Counts to update.

    Returns:
        The part to keep in place of `part`.
    """
    response = part.function_response
    if response is not None and response.parts:
        response.parts = [
            _replace_nested_part(nested, store, report)
            for nested in response.parts
        ]
    inline = part.inline_data
    if inline is None or inline.data is None:
        return part
    mime_type = inline.mime_type or DEFAULT_MIME_TYPE
    sha256_hex = hashlib.sha256(inline.data).hexdigest()
    link = _store_one_file(inline.data, sha256_hex, mime_type, store, report)
    if link is None:
        return Part(
            text=build_digest_placeholder_text(
                mime_type, inline.data, sha256_hex
            )
        )
    return Part(file_data=FileData(file_uri=link, mime_type=mime_type))


def _replace_nested_part(
    part: FunctionResponsePart,
    store: TrajectoryFileStore | None,
    report: TrajectoryFilesReport,
) -> FunctionResponsePart:
    """Replace a function response part's file bytes with a link.

    Args:
        part: One entry of ``function_response.parts``.
        store: Where to store the files; None stores none.
        report: Counts to update.

    Returns:
        A ``file_data`` entry when the file was stored, else `part` unchanged.
    """
    inline = part.inline_data
    if inline is None or inline.data is None:
        return part
    mime_type = inline.mime_type or DEFAULT_MIME_TYPE
    sha256_hex = hashlib.sha256(inline.data).hexdigest()
    link = _store_one_file(inline.data, sha256_hex, mime_type, store, report)
    if link is None:
        return part
    return FunctionResponsePart(
        file_data=FunctionResponseFileData(file_uri=link, mime_type=mime_type)
    )


def _store_one_file(
    data: bytes,
    sha256_hex: str,
    mime_type: str,
    store: TrajectoryFileStore | None,
    report: TrajectoryFilesReport,
) -> str | None:
    """Store one file and count the outcome.

    Args:
        data: The file's bytes.
        sha256_hex: The hex SHA-256 digest of `data`.
        mime_type: The file's MIME type, for the warning on failure; logged
            only when it has the form ``type/subtype``.
        store: Where to store the file; None stores none.
        report: Counts to update.

    Returns:
        The file's link, or None if it was not stored.
    """
    if store is None or not data or len(data) > MAX_TRAJECTORY_FILE_BYTES:
        report.not_stored += 1
        return None
    try:
        link = store.store_file(data, sha256_hex)
    except StorageNotConfiguredError:
        report.not_stored += 1
        return None
    except Exception as exc:
        # Avoid logging raw exception details or file links, which can contain
        # end-user data.
        logger.warning(
            "Failed to store a trajectory file (%s, %d bytes): %s.",
            mime_type
            if _LOGGABLE_MIME_TYPE.fullmatch(mime_type)
            else "invalid",
            len(data),
            type(exc).__name__,
        )
        report.failed += 1
        return None
    report.stored += 1
    return link


def build_case_without_trajectory_files(case: EvalCase) -> EvalCase:
    """Build a copy of a case whose trajectory-file links are placeholder text.

    1. A top-level ``file_data`` part that is a trajectory-file link becomes the
       bare attachment placeholder for its MIME type.
    2. A ``function_response.parts`` entry that is a trajectory-file link is
       removed, because a `FunctionResponsePart` has no text form; ``parts``
       becomes None when no entry remains.

    ``file_data`` links the agent sent are kept.

    Args:
        case: The case to read; it is not changed.

    Returns:
        `case` itself when it holds no trajectory-file link, else a deep copy
        with the links replaced.
    """
    if not any(
        any(_has_trajectory_file_link(part) for part in content_parts)
        for content_parts in _list_content_parts(case)
    ):
        return case
    copy = case.model_copy(deep=True)
    for content_parts in _list_content_parts(copy):
        content_parts[:] = [
            _replace_trajectory_file_link(part) for part in content_parts
        ]
    return copy


def _list_content_parts(case: EvalCase) -> list[list[Part]]:
    """List the part lists of every event of every turn.

    Args:
        case: The case to read.

    Returns:
        Each event content's ``parts`` list, in conversation order.
    """
    turns = (case.agent_data.turns if case.agent_data else None) or []
    part_lists: list[list[Part]] = []
    for turn in turns:
        for event in turn.events or []:
            if event.content is not None and event.content.parts:
                part_lists.append(event.content.parts)
    return part_lists


def _is_trajectory_file_link(file_uri: str | None) -> bool:
    """Whether a URI names an object `TrajectoryFileStore` wrote.

    Args:
        file_uri: The ``file_data`` URI.

    Returns:
        True for a ``gs://`` URI or a file path that ends with a trajectory-file
        object name.
    """
    return (
        file_uri is not None
        and _TRAJECTORY_FILE_LINK.search(file_uri) is not None
    )


def _has_trajectory_file_link(part: Part) -> bool:
    """Whether a part or one of its function response entries is a
    trajectory-file link.

    Args:
        part: One part of an event's content.

    Returns:
        True if any ``file_data`` it holds links to a trajectory file.
    """
    if part.file_data is not None and _is_trajectory_file_link(
        part.file_data.file_uri
    ):
        return True
    response = part.function_response
    return response is not None and any(
        nested.file_data is not None
        and _is_trajectory_file_link(nested.file_data.file_uri)
        for nested in response.parts or []
    )


def _replace_trajectory_file_link(part: Part) -> Part:
    """Replace the trajectory-file links a part holds.

    Args:
        part: One part of a copied event's content; its function response is
            updated in place.

    Returns:
        The bare attachment placeholder for a trajectory-file link, else `part`.
    """
    response = part.function_response
    if response is not None and response.parts:
        kept = [
            nested
            for nested in response.parts
            if nested.file_data is None
            or not _is_trajectory_file_link(nested.file_data.file_uri)
        ]
        response.parts = kept or None
    file_data = part.file_data
    if file_data is not None and _is_trajectory_file_link(file_data.file_uri):
        return build_attachment_placeholder(
            file_data.mime_type or DEFAULT_MIME_TYPE
        )
    return part
