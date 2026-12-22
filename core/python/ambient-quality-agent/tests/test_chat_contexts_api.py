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

"""Tests for `/lha/contexts*` Cloud SQL API routes and UI proxy routing."""

from __future__ import annotations

import asyncio
import json
import sys
import types
from pathlib import Path
from typing import TYPE_CHECKING, Any

import httpx
from ambient_quality_agent import backends, fast_api_app

if TYPE_CHECKING:
    import pytest


class _FakeSqlTaskStore:
    """In-memory stand-in for `SqlConversationTaskStore` context methods."""

    def __init__(self) -> None:
        self.titles: dict[str, str] = {}
        self.tasks: dict[str, list[dict[str, Any]]] = {
            "ctx-1": [
                {
                    "id": "t-1",
                    "contextId": "ctx-1",
                    "status": {
                        "state": "TASK_STATE_COMPLETED",
                        "timestamp": "2026-12-01T10:00:00Z",
                    },
                }
            ]
        }

    async def list_contexts(self) -> list[dict[str, Any]]:
        return [
            {
                "context_id": cid,
                "task_ids": [t["id"] for t in items],
                "updated_at": "2026-12-01T10:00:00+00:00",
            }
            for cid, items in self.tasks.items()
        ]

    async def list_context_summaries(self) -> list[dict[str, Any]]:
        return [
            {
                "contextId": cid,
                "title": self.titles.get(cid, ""),
                "taskCount": len(items),
            }
            for cid, items in self.tasks.items()
        ]

    async def list_context_tasks(self, context_id: str) -> list[dict[str, Any]]:
        return list(self.tasks.get(context_id, []))

    async def delete_context(self, context_id: str) -> int:
        return len(self.tasks.pop(context_id, []))


class _FakeConversationStore:
    """In-memory stand-in for `ConversationStore`."""

    def __init__(self) -> None:
        self.titles: dict[str, str] = {}

    def get_title(self, context_id: str) -> str | None:
        return self.titles.get(context_id)

    def get_titles(self, context_ids: Any) -> dict[str, str]:
        return {
            cid: self.titles[cid] for cid in context_ids if cid in self.titles
        }

    def save_title(self, context_id: str, title: str) -> None:
        self.titles[context_id] = title

    def delete_title(self, context_id: str) -> bool:
        return self.titles.pop(context_id, None) is not None


class _FakeRequest:
    """Minimal Starlette Request double carrying a JSON body."""

    def __init__(self, payload: dict[str, Any]) -> None:
        self._payload = payload

    async def json(self) -> dict[str, Any]:
        return self._payload


def test_fast_api_contexts_routes_use_sql_stores(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """`/lha/contexts*` routes read/write through `_sql_task_store` and `ConversationStore`."""
    fake_tasks = _FakeSqlTaskStore()
    fake_titles = _FakeConversationStore()
    fake_tasks.titles = fake_titles.titles
    monkeypatch.setattr(fast_api_app, "_sql_task_store", fake_tasks)
    monkeypatch.setattr(fast_api_app, "_local_task_store", None)

    with backends.override_bindings(
        {"conversation_store": lambda: fake_titles}
    ):
        save_resp = asyncio.run(
            fast_api_app.save_local_context_title(
                "ctx-1",
                _FakeRequest({"title": "Checkout latency"}),  # type: ignore[arg-type]
            )
        )
        assert save_resp.status_code == 200
        assert json.loads(save_resp.body) == {"title": "Checkout latency"}

        list_resp = asyncio.run(fast_api_app.list_local_contexts())
        assert list_resp.status_code == 200
        assert json.loads(list_resp.body) == {
            "contexts": [
                {
                    "contextId": "ctx-1",
                    "title": "Checkout latency",
                    "taskCount": 1,
                }
            ]
        }

        tasks_resp = asyncio.run(fast_api_app.list_local_context_tasks("ctx-1"))
        assert tasks_resp.status_code == 200
        assert [t["id"] for t in json.loads(tasks_resp.body)["tasks"]] == [
            "t-1"
        ]

        del_resp = asyncio.run(fast_api_app.delete_local_context("ctx-1"))
        assert del_resp.status_code == 200
        assert json.loads(del_resp.body) == {"deleted": 1}
        assert fake_titles.get_title("ctx-1") is None


def test_ui_app_proxies_contexts_on_cloudsql_even_with_jobs_bucket(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """UI proxies `/lha/contexts*` to the agent API on Cloud SQL, never GCS."""
    ui_dir = str(Path(__file__).resolve().parents[1] / "ui")
    if ui_dir not in sys.path:
        sys.path.insert(0, ui_dir)
    import app as ui_app

    monkeypatch.setenv("AQA_STORAGE_BACKEND", "cloudsql")
    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "jobs-bucket")

    proxied: list[tuple[str, str, dict[str, str]]] = []

    async def _fake_forward(
        method: str, url: str, *, headers: dict[str, str], content: bytes | None
    ) -> Any:
        proxied.append((method, url, headers))
        return types.SimpleNamespace(
            content=b'{"contexts": []}',
            status_code=200,
            headers={"content-type": "application/json"},
        )

    def _fail_gcs(*_args: Any, **_kwargs: Any) -> Any:
        raise AssertionError("task_reader GCS path must not run on cloudsql")

    from routers import chat as chat_router

    monkeypatch.setattr(ui_app, "_create_default_backend_client", object)
    monkeypatch.setattr(
        chat_router,
        "resolve_a2a_base_url",
        lambda _client: ("https://engine.example.com", True),
    )
    monkeypatch.setattr(ui_app, "get_adc_token", lambda: "adc-tok")
    monkeypatch.setattr(ui_app, "_forward", _fake_forward)
    monkeypatch.setattr(chat_router.task_reader, "list_contexts", _fail_gcs)

    transport = httpx.ASGITransport(app=ui_app.app)

    async def _get_contexts() -> httpx.Response:
        async with httpx.AsyncClient(
            transport=transport, base_url="http://ui"
        ) as client:
            return await client.get("/lha/contexts")

    resp = asyncio.run(_get_contexts())
    assert resp.status_code == 200
    assert proxied == [
        (
            "GET",
            "https://engine.example.com/lha/contexts",
            {
                "content-type": "application/json",
                "authorization": "Bearer adc-tok",
            },
        )
    ]


def test_build_context_summaries_extracts_insight_id() -> None:
    """`build_context_summaries` extracts `insight_id` from metadata and prompt fallback."""
    from ambient_quality_agent.app_utils.task_store import (
        build_context_summaries,
    )

    tasks = [
        {
            "id": "t-meta",
            "contextId": "ctx-meta",
            "status": {"timestamp": "2026-12-01T10:00:00Z"},
            "history": [
                {
                    "role": "ROLE_USER",
                    "metadata": {"insight_id": "ins-from-meta"},
                    "parts": [{"text": "Look into this"}],
                }
            ],
        },
        {
            "id": "t-prompt",
            "contextId": "ctx-prompt",
            "status": {"timestamp": "2026-12-01T11:00:00Z"},
            "history": [
                {
                    "role": "ROLE_USER",
                    "parts": [
                        {"text": 'Diagnose insight ins-from-prompt ("Timeout")'}
                    ],
                }
            ],
        },
    ]
    summaries = {s["context_id"]: s for s in build_context_summaries(tasks, {})}
    assert summaries["ctx-meta"]["insight_id"] == "ins-from-meta"
    assert summaries["ctx-prompt"]["insight_id"] == "ins-from-prompt"


def test_build_task_store_uses_sql_on_cloudsql(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """`_build_task_store` returns `SqlConversationTaskStore` on Cloud SQL."""
    from ambient_quality_agent import config as config_module
    from ambient_quality_agent.tools.sql import engine as sql_engine
    from ambient_quality_agent.tools.sql.conversation_store import (
        SqlConversationTaskStore,
    )

    # `_build_task_store` assigns these module globals; registering them with
    # monkeypatch restores them, so later tests do not read the fake store.
    monkeypatch.setattr(fast_api_app, "_sql_task_store", None)
    monkeypatch.setattr(fast_api_app, "_local_task_store", None)
    fake_cfg = types.SimpleNamespace(
        standalone=False,
        storage_backend="cloudsql",
        jobs_gcs_bucket="jobs-bucket",
    )
    monkeypatch.setattr(config_module, "load", lambda: fake_cfg)
    monkeypatch.setattr(sql_engine, "get_engine", object)
    assert isinstance(
        fast_api_app._build_task_store(), SqlConversationTaskStore
    )
