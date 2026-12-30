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

"""FastAPI entry point for the ambient expense agent backend.

This file configures the ADK web server with Pub/Sub trigger endpoints
enabled, allowing the agent to process expense reports autonomously
when deployed to Cloud Run.

The frontend service queries the ADK's built-in session APIs
(``GET /apps/{app}/users/{user}/sessions``) to find pending approvals.

Includes middleware to normalize Pub/Sub subscription names from their
fully-qualified resource paths (``projects/.../subscriptions/NAME``)
to short names, keeping user IDs clean and readable in session records.
"""

import json
import os
from collections import OrderedDict
from collections.abc import Awaitable, Callable
from typing import Literal

import uvicorn
from google.adk.cli.fast_api import get_fast_api_app
from starlette import status as http_status
from starlette.requests import Request
from starlette.responses import JSONResponse, Response

# The ADK needs the project root as agents_dir so it discovers
# expense_agent/ as an agent package (contains agent.py + __init__.py).
AGENTS_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

app = get_fast_api_app(
    agents_dir=AGENTS_DIR,
    web=False,
    trigger_sources=["pubsub"],
)

# Pub/Sub push delivery is at-least-once: a push whose 2xx ack is lost, or
# that outlives the ack deadline, is redelivered with the same ``messageId``.
# ADK's trigger handler starts a fresh session per delivery, so redeliveries
# would auto-approve an expense twice or open duplicate pending approvals.
#
# Bounded per-instance tracking matches the recipe's in-memory session setup
# (see AGENTS.md); multi-instance deployments should back this with a shared
# store such as Firestore or Memorystore.
_PROCESSED_MESSAGE_IDS_MAX = 10_000
_DedupKey = tuple[str, str, str]


class _MessageDeduplicator:
    """Tracks in-flight and completed Pub/Sub message deliveries in memory."""

    def __init__(self, max_size: int = _PROCESSED_MESSAGE_IDS_MAX) -> None:
        if max_size < 1:
            raise ValueError("max_size must be at least 1")
        self._max_size = max_size
        self._processed: OrderedDict[_DedupKey, None] = OrderedDict()
        self._in_flight: set[_DedupKey] = set()

    def try_acquire(
        self, key: _DedupKey
    ) -> Literal["acquired", "processed", "in_flight"]:
        """Claim ``key`` for processing, or report why it should not run."""
        if key in self._processed:
            self._processed.move_to_end(key)
            return "processed"
        if key in self._in_flight:
            return "in_flight"
        self._in_flight.add(key)
        return "acquired"

    def mark_processed(self, key: _DedupKey) -> None:
        """Record ``key`` as successfully processed and release its claim."""
        self._in_flight.discard(key)
        self._processed[key] = None
        self._processed.move_to_end(key)
        while len(self._processed) > self._max_size:
            self._processed.popitem(last=False)

    def release(self, key: _DedupKey) -> None:
        """Release an in-flight claim after a failed delivery so retries run."""
        self._in_flight.discard(key)

    def clear(self) -> None:
        """Reset all tracked state."""
        self._processed.clear()
        self._in_flight.clear()


_message_deduplicator = _MessageDeduplicator()


def _extract_message_id(data: dict[str, object]) -> str | None:
    """Extract a non-empty Pub/Sub message ID from a push body, or None."""
    message = data.get("message")
    if not isinstance(message, dict):
        return None
    raw_id = message.get("messageId")
    if raw_id is None:
        raw_id = message.get("message_id")
    if not isinstance(raw_id, str):
        return None
    message_id = raw_id.strip()
    return message_id or None


def _normalize_subscription_body(
    request: Request,
    data: dict[str, object] | None,
    raw_sub: object,
    normalized_sub: str,
) -> None:
    """Rewrite a full Pub/Sub subscription path in the cached request body."""
    if data is not None and isinstance(raw_sub, str) and "/" in raw_sub:
        data["subscription"] = normalized_sub
        request._body = json.dumps(data).encode()


@app.middleware("http")
async def normalize_pubsub_subscription(
    request: Request,
    call_next: Callable[[Request], Awaitable[Response]],
) -> Response:
    """Normalize ``projects/.../subscriptions/NAME`` to just ``NAME``.

    Pub/Sub push deliveries include the fully-qualified subscription
    resource path. The ADK trigger handler uses this value as the
    session ``user_id``. Normalizing to the short name keeps session
    records clean and consistent with the subscription name used by
    the frontend when querying for pending approvals.

    Also deduplicates at-least-once Pub/Sub redeliveries by
    ``message.messageId``: completed deliveries are acknowledged with HTTP 200
    without re-running the workflow, concurrent in-flight duplicates receive
    HTTP 409 so Pub/Sub retries later, and failed deliveries are released so
    retries proceed normally.
    """
    dedup_key: _DedupKey | None = None
    data: dict[str, object] | None = None
    raw_sub: object = None
    normalized_sub = ""

    if (
        request.url.path.endswith("/trigger/pubsub")
        and request.method == "POST"
    ):
        body = await request.body()
        try:
            parsed = json.loads(body)
        except (json.JSONDecodeError, UnicodeDecodeError):
            parsed = None

        if isinstance(parsed, dict):
            data = parsed
            raw_sub = data.get("subscription")
            if isinstance(raw_sub, str):
                normalized_sub = raw_sub.rsplit("/", 1)[-1]
            message_id = _extract_message_id(data)
            if message_id is not None:
                dedup_key = (request.url.path, normalized_sub, message_id)
                state = _message_deduplicator.try_acquire(dedup_key)
                if state == "processed":
                    return JSONResponse(
                        {
                            "status": "success",
                            "detail": "duplicate delivery ignored",
                        }
                    )
                if state == "in_flight":
                    return JSONResponse(
                        {
                            "status": "error",
                            "detail": "message delivery already in progress",
                        },
                        status_code=http_status.HTTP_409_CONFLICT,
                    )

    if dedup_key is None:
        _normalize_subscription_body(request, data, raw_sub, normalized_sub)
        return await call_next(request)

    try:
        _normalize_subscription_body(request, data, raw_sub, normalized_sub)
        response = await call_next(request)
    except BaseException:
        _message_deduplicator.release(dedup_key)
        raise

    if 200 <= response.status_code < 300:
        _message_deduplicator.mark_processed(dedup_key)
    else:
        _message_deduplicator.release(dedup_key)
    return response


if __name__ == "__main__":
    uvicorn.run(
        app,
        host="0.0.0.0",  # noqa: S104 -- container entrypoint
        port=int(os.environ.get("PORT", "8080")),
    )
