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

"""Streams the copies of ATIF attachments from the jobs bucket to the dashboard.

The engine copies each attachment of an ATIF document to
``gs://<jobs bucket>/aqa-trajectory-files/<agent key>/<YYYY-MM-DD>/<sha256>``
(`ambient_quality_agent.tools.ingestion.trajectory_files`). The dashboard asks
the engine which object a trajectory's manifest lists, then reads the object
here and streams it, so an attachment of up to 64 MiB never sits whole in the
dashboard's memory or in an engine response.

Like `task_reader`, a second implementation rather than an import: the UI image
ships neither the agent package nor its dependencies. The contract to keep is
the name rule of `trajectory_files.is_trajectory_file_name`, which
`is_attachment_name` repeats; `tests/test_ui_attachments.py` pins the two
together.
"""

from __future__ import annotations

import asyncio
import re
from collections.abc import AsyncIterator
from typing import Any

import anyio
import task_reader
from google.api_core.exceptions import NotFound

TRAJECTORY_FILES_PREFIX = "aqa-trajectory-files/"

_DATE_SEGMENT_RE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")

CHUNK_BYTES = 1 << 20
"""Bytes read from Cloud Storage per chunk of the response."""


class AttachmentMissingError(Exception):
    """The object a manifest lists is not in the bucket (expired or never
    written)."""


def is_attachment_name(uri: str) -> bool:
    """Checks that a name is under `TRAJECTORY_FILES_PREFIX`.

    So a stored record cannot have the dashboard read chat transcripts or
    investigation state from the same bucket.

    Args:
        uri: Relative object name the engine returned.

    Returns:
        True for a name under `TRAJECTORY_FILES_PREFIX` with no empty, `.` or
        `..` segment.
    """
    return uri.startswith(TRAJECTORY_FILES_PREFIX) and not any(
        segment in ("", ".", "..") for segment in uri.split("/")
    )


def is_copy_name(uri: str, sha256: str) -> bool:
    """Checks that a name is a copy of the bytes with this digest.

    The engine has already checked the whole name against the selected agent
    (`trajectory_tools._resolve_copy_name`); this repeats the part the
    dashboard can check without the agent key.

    Args:
        uri: Relative object name the engine returned.
        sha256: The requested digest.

    Returns:
        True for ``aqa-trajectory-files/<agent key>/<YYYY-MM-DD>/<sha256>``.
    """
    parts = uri.split("/")
    return (
        is_attachment_name(uri)
        and len(parts) == 4
        and _DATE_SEGMENT_RE.fullmatch(parts[2]) is not None
        and parts[3] == sha256
    )


async def stream_attachment(bucket: str, uri: str) -> AsyncIterator[bytes]:
    """Opens one copy and returns an iterator over its bytes.

    The first chunk is read before this returns, so a missing object raises
    here, while the caller can still answer 404, rather than in the middle
    of a response.

    Args:
        bucket: The jobs bucket.
        uri: An object name for which `is_attachment_name` is true; the
            caller checks it.

    Returns:
        An async iterator over the object's bytes, in chunks of at most
        `CHUNK_BYTES`.

    Raises:
        AttachmentMissingError: If the object does not exist.
    """
    reader = await asyncio.to_thread(_open_reader, bucket, uri)
    try:
        first = await asyncio.to_thread(reader.read, CHUNK_BYTES)
    except NotFound as exc:
        await _close_reader(reader)
        raise AttachmentMissingError(uri) from exc
    except BaseException:
        await _close_reader(reader)
        raise
    return _iterate_chunks(reader, first)


async def _close_reader(reader: Any) -> None:
    """Closes a storage reader even inside a cancelled scope.

    Starlette iterates `StreamingResponse` bodies inside an `anyio` cancel
    scope whose cancellation is level-triggered, so an unshielded `await`
    during cleanup aborts before `reader.close` finishes.

    Args:
        reader: The open reader to close.
    """
    with anyio.CancelScope(shield=True):
        await asyncio.to_thread(reader.close)


def _open_reader(bucket: str, uri: str) -> Any:
    """Opens a reader over one object, without a request yet.

    Args:
        bucket: Bucket name.
        uri: Object name.

    Returns:
        A file-like reader whose `read` downloads the object in chunks.
    """
    # `task_reader` is the UI's one factory for storage clients.
    blob = task_reader._create_storage_client().bucket(bucket).blob(uri)
    return blob.open("rb", chunk_size=CHUNK_BYTES)


async def _iterate_chunks(reader: Any, first: bytes) -> AsyncIterator[bytes]:
    """Yields an object's chunks, starting with one already read.

    Args:
        reader: The open reader.
        first: The chunk `stream_attachment` read to check the object exists.

    Yields:
        Chunks of the object's bytes.
    """
    try:
        chunk = first
        while chunk:
            yield chunk
            chunk = await asyncio.to_thread(reader.read, CHUNK_BYTES)
    finally:
        await _close_reader(reader)
