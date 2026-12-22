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

"""Opaque page token utilities for read tools.

Centralized token definitions ensure consistent encoding across the
command-route contract and prevent callers from depending on internal
offset structures.
"""

from __future__ import annotations

import base64
import json
import logging

logger = logging.getLogger(__name__)

MAX_PAGE_OFFSET = 2**63 - 1
"""Largest offset a read tool asks a store for: the largest value a BigQuery
``INT64`` parameter holds. A page number or a page token past it reads the
same empty page, so every store answers it alike."""


def encode_page_token(offset: int) -> str:
    """Encodes a pagination offset as an opaque token.

    Args:
        offset: Zero-based item offset to encode.

    Returns:
        Opaque URL-safe base64-encoded token string.
    """
    return base64.urlsafe_b64encode(
        json.dumps({"offset": offset}).encode()
    ).decode()


def decode_page_token(token: str) -> int:
    """Decodes an opaque page token back to an item offset.

    Returns offset 0 when the token is missing or unparseable. Because tokens
    are opaque, callers cannot debug decoding failures directly, so defaulting
    to the first page provides a recoverable fallback.

    Args:
        token: Opaque base64-encoded token string.

    Returns:
        Non-negative item offset decoded from the token, at most
        `MAX_PAGE_OFFSET`, or 0 if invalid.
    """
    if not token:
        return 0
    try:
        offset = json.loads(base64.urlsafe_b64decode(token.encode()).decode())[
            "offset"
        ]
        return min(max(0, int(offset)), MAX_PAGE_OFFSET)
    except Exception:
        logger.warning("Ignoring unparseable page_token; starting at 0.")
        return 0


def resolve_page_offset(page_token: str, page: int, limit: int) -> int:
    """Resolves the item offset of a page named by a token or by a number.

    Args:
        page_token: Opaque token of the page, or an empty string.
        page: 1-based page number, read only without a token; 0 or less is
            the first page.
        limit: Items per page, which the page number counts in.

    Returns:
        Non-negative item offset, at most `MAX_PAGE_OFFSET`.
    """
    if page_token:
        return decode_page_token(page_token)
    return min(max(0, page - 1) * limit, MAX_PAGE_OFFSET)
