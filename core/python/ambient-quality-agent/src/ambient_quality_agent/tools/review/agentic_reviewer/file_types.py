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

"""MIME types of session files that the attachment model accepts.

Both `prompts` (which decides whether a review declares `ask_about_file`) and
`tools.attachment` (which refuses unsupported files) use this module. It imports
nothing from the reviewer package, because `tools.attachment` imports `agent`,
which imports `prompts`.
"""

from __future__ import annotations

import re
from collections.abc import Iterable

ACCEPTED_MIME_TYPES = frozenset(
    {
        "image/png",
        "image/jpeg",
        "image/webp",
        "image/heic",
        "image/heif",
        "application/pdf",
        "text/plain",
    }
)
"""MIME types accepted by exact match, in addition to `ACCEPTED_MIME_PREFIXES`.

Gemini refuses other types with a 400 error, such as
``application/octet-stream`` (the type ingestion gives a file with no known
type) and ``application/zip``."""

ACCEPTED_MIME_PREFIXES = ("audio/", "video/")
"""MIME type prefixes accepted for any subtype."""

_MIME_TYPE = re.compile(r"[a-z0-9][a-z0-9.+-]*/[a-z0-9][a-z0-9.+-]*", re.ASCII)


def normalize_mime_type(mime_type: str | None) -> str:
    """Reduce a MIME type from telemetry to its comparable form.

    Args:
        mime_type: A MIME type, possibly with parameters (``text/plain;
            charset=utf-8``), or None.

    Returns:
        The type in lowercase without parameters or surrounding whitespace, or
        an empty string for None.
    """
    return (mime_type or "").split(";")[0].strip().lower()


def is_well_formed_mime_type(mime_type: str) -> bool:
    """Whether a normalized MIME type is of the form ``type/subtype``.

    A type of this form is safe to log and to echo to the reviewer.

    Args:
        mime_type: A MIME type in lowercase, without parameters.

    Returns:
        True if the type has only the characters of a plain MIME type.
    """
    return _MIME_TYPE.fullmatch(mime_type) is not None


def is_accepted_mime_type(mime_type: str) -> bool:
    """Whether Gemini accepts a file of this MIME type.

    Args:
        mime_type: A MIME type in lowercase, without parameters.

    Returns:
        True for a well-formed type in `ACCEPTED_MIME_TYPES` or under one of
        `ACCEPTED_MIME_PREFIXES`.
    """
    return is_well_formed_mime_type(mime_type) and (
        mime_type in ACCEPTED_MIME_TYPES
        or mime_type.startswith(ACCEPTED_MIME_PREFIXES)
    )


def has_accepted_mime_type(mime_types: Iterable[str | None]) -> bool:
    """Whether at least one of the MIME types is accepted by Gemini.

    Args:
        mime_types: MIME types as telemetry recorded them. Each is normalized
            before the check.

    Returns:
        True if any type passes `is_accepted_mime_type`.
    """
    return any(
        is_accepted_mime_type(normalize_mime_type(mime_type))
        for mime_type in mime_types
    )
