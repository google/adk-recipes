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

"""Storage protocol and ObjectStore implementation for conversation titles.

A conversation title is a user-given name for a chat context, displayed
in the dashboard sidebar.
"""

from __future__ import annotations

import json
import logging
from typing import TYPE_CHECKING, Protocol, runtime_checkable

from ambient_quality_agent import providers

if TYPE_CHECKING:
    from collections.abc import Callable, Iterable

    from ambient_quality_agent.tools.objects.store import ObjectStore

logger = logging.getLogger(__name__)

TITLES_PREFIX = "chat-titles/"
"""Prefix under which context title objects are stored in the jobs bucket."""

MAX_TITLE_CHARS = 200
"""Maximum allowed length for a conversation title."""


def build_title_object_name(context_id: str) -> str:
    """Build the object name under TITLES_PREFIX for a conversation context.

    Args:
        context_id: Conversation context identifier.

    Returns:
        Object name under ``chat-titles/``.
    """
    return f"{TITLES_PREFIX}{context_id.replace('/', '_')}.json"


@runtime_checkable
class ConversationStore(Protocol):
    """Storage interface for agent conversations and their display titles."""

    def get_title(self, context_id: str) -> str | None:
        """Read the saved title for a conversation context.

        Args:
            context_id: Conversation context identifier.

        Returns:
            The saved title, or None if not set.
        """
        ...

    def get_titles(self, context_ids: Iterable[str]) -> dict[str, str]:
        """Read the saved titles for the given conversation contexts.

        Args:
            context_ids: Conversation context identifiers to look up.

        Returns:
            Mapping of context_id to its saved title.
        """
        ...

    def save_title(self, context_id: str, title: str) -> None:
        """Save the title for a conversation context.

        Leading and trailing whitespace is trimmed from both arguments.

        Args:
            context_id: Conversation context identifier.
            title: Display name for the conversation.

        Raises:
            ValueError: If ``context_id`` or ``title`` is blank, or the
                trimmed title exceeds `MAX_TITLE_CHARS`.
        """
        ...

    def delete_title(self, context_id: str) -> bool:
        """Delete the saved title for a conversation context.

        Args:
            context_id: Conversation context identifier.

        Returns:
            True if a title was deleted, False if none existed.
        """
        ...


class ObjectConversationStore:
    """ObjectStore-backed implementation of ConversationStore."""

    def __init__(self, store: ObjectStore) -> None:
        self._store = store

    def get_title(self, context_id: str) -> str | None:
        cid = (context_id or "").strip()
        if not cid:
            return None
        raw = self._store.read_text(build_title_object_name(cid))
        if raw is None:
            return None
        try:
            payload = json.loads(raw)
        except ValueError:
            logger.warning(
                "conversations: skipping unreadable title for %s", cid
            )
            return None
        title = payload.get("title") if isinstance(payload, dict) else None
        if not isinstance(title, str):
            return None
        cleaned = title.strip()
        return cleaned or None

    def get_titles(self, context_ids: Iterable[str]) -> dict[str, str]:
        wanted: dict[str, str] = {}
        for context_id in context_ids:
            cid = (context_id or "").strip()
            if cid:
                wanted[build_title_object_name(cid)] = cid
        if not wanted:
            return {}
        if len(wanted) == 1:
            cid = next(iter(wanted.values()))
            title = self.get_title(cid)
            return {cid: title} if title is not None else {}

        # List existing title objects once so untitled contexts do not trigger
        # per-id 404 reads on GCS.
        existing = set(self._store.list_names(TITLES_PREFIX))
        titles: dict[str, str] = {}
        for obj_name, cid in wanted.items():
            if obj_name not in existing:
                continue
            title = self.get_title(cid)
            if title is not None:
                titles[cid] = title
        return titles

    def save_title(self, context_id: str, title: str) -> None:
        cid = (context_id or "").strip()
        if not cid:
            raise ValueError("context_id cannot be empty.")
        cleaned = (title or "").strip()
        if not cleaned:
            raise ValueError("title cannot be empty.")
        if len(cleaned) > MAX_TITLE_CHARS:
            raise ValueError(
                f"title is at most {MAX_TITLE_CHARS} characters; shorten it."
            )
        self._store.write_text(
            build_title_object_name(cid),
            json.dumps({"title": cleaned}) + "\n",
        )

    def delete_title(self, context_id: str) -> bool:
        cid = (context_id or "").strip()
        if not cid:
            return False
        return self._store.delete(build_title_object_name(cid))


conversation_store_factory: Callable[[], ConversationStore] = (
    providers.build_unbound_provider("conversation_store_factory")
)
"""Provider factory returning the active `ConversationStore`; bound by `backends`."""
