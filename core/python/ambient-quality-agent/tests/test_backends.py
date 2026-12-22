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

"""Choosing where storage lives, once, at start-up.

Two properties, and they are what the rest of the design rests on:

- A provider is either bound deliberately or it fails.
- A backend is bound whole or not at all.

Together they rule out a process that writes to two places, and an entry point
that gets a backend by forgetting to ask for one.
"""

from __future__ import annotations

import types
from typing import Any

import pytest
from ambient_quality_agent import backends, providers


def test_an_unbound_provider_refuses_rather_than_guessing() -> None:
    """An entry point that installs nothing fails, and says what to call.

    A provider that defaulted to BigQuery would work in a deployment and be wrong
    in a standalone run, with nothing to say so.
    """
    refuse = providers.build_unbound_provider("insight_store_factory")

    with pytest.raises(providers.UnboundProviderError) as raised:
        refuse({"observed_agent_name": "root_agent"})

    assert "insight_store_factory" in str(raised.value)
    assert "backends.configure_providers()" in str(raised.value)


@pytest.mark.parametrize(
    "name", sorted(set(backends.PROVIDERS) - backends.PIPELINE_PROVIDERS)
)
def test_configuring_binds_every_provider(name: str) -> None:
    """Every provider in `PROVIDERS` a backend owns is bound.

    Parametrized over the list `bind_providers` walks, so a provider added to the tree and
    forgotten in the list is not also forgotten here.
    """
    target = backends.PROVIDERS[name]
    unbound = providers.build_unbound_provider(name)
    original = getattr(target.module, target.attribute)
    setattr(target.module, target.attribute, unbound)
    try:
        with backends.override_providers():
            assert getattr(target.module, target.attribute) is not unbound
    finally:
        setattr(target.module, target.attribute, original)


def test_a_backend_missing_a_provider_is_refused_whole() -> None:
    """A missing key is refused, rather than leaving that provider unbound.

    An unbound provider raises somewhere far from the cause.
    """
    partial = dict(backends.build_deployed_bindings())
    partial.pop("insight_reader")

    with pytest.raises(ValueError, match="insight_reader"):
        backends.bind_providers(partial)


def test_a_backend_with_an_unknown_provider_is_refused_too() -> None:
    """An unknown key is refused too.

    A binding nothing reads is a rename that half landed. Installing it would
    leave the real provider unbound and look like it had worked.
    """
    extra = dict(backends.build_deployed_bindings()) | {
        "insight_readr": lambda state: None
    }

    with pytest.raises(ValueError, match="insight_readr"):
        backends.bind_providers(extra)


def test_a_backend_binding_a_pipeline_provider_is_refused() -> None:
    """It would replace a test's fake fetcher or model call on every switch."""
    with_fetcher = dict(backends.build_deployed_bindings()) | {
        "telemetry_fetcher": lambda ctx: None
    }

    with pytest.raises(ValueError, match="telemetry_fetcher"):
        backends.bind_providers(with_fetcher)


def test_overriding_restores_what_was_there_rather_than_the_default() -> None:
    """Each provider gets back what it held on the way in, not the shipped default.

    Nested inside another swap -- `patched_factories`, the quality harness --
    this has to give that one back.
    """
    target = backends.PROVIDERS["insight_writer"]
    sentinel: Any = object()
    original = getattr(target.module, target.attribute)
    setattr(target.module, target.attribute, sentinel)
    try:
        with backends.override_providers():
            pass
        assert getattr(target.module, target.attribute) is sentinel
    finally:
        setattr(target.module, target.attribute, original)


@pytest.mark.parametrize("name", sorted(backends.PIPELINE_PROVIDERS))
def test_configuring_leaves_the_pipeline_providers_alone(name: str) -> None:
    """A test's fake fetcher or model call survives a backend switch.

    Telemetry and model calls are the same in both backends, so binding one
    would only replace whatever the caller had put there.
    """
    target = backends.PROVIDERS[name]
    fake: Any = object()
    original = getattr(target.module, target.attribute)
    setattr(target.module, target.attribute, fake)
    try:
        with backends.override_providers(standalone=True):
            assert getattr(target.module, target.attribute) is fake
    finally:
        setattr(target.module, target.attribute, original)


def test_overriding_bindings_swaps_only_the_named_providers_and_restores_them() -> (
    None
):
    """Given back on an exception too, so a failed offline run leaves nothing bound."""
    fetcher = backends.PROVIDERS["telemetry_fetcher"]
    writer = backends.PROVIDERS["insight_writer"]
    original_fetcher = getattr(fetcher.module, fetcher.attribute)
    original_writer = getattr(writer.module, writer.attribute)
    fake: Any = object()

    with (
        pytest.raises(RuntimeError, match="boom"),
        backends.override_bindings({"telemetry_fetcher": fake}),
    ):
        assert getattr(fetcher.module, fetcher.attribute) is fake
        assert getattr(writer.module, writer.attribute) is original_writer
        raise RuntimeError("boom")

    assert getattr(fetcher.module, fetcher.attribute) is original_fetcher


def test_overriding_an_unknown_binding_is_refused_before_binding_anything() -> (
    None
):
    fetcher = backends.PROVIDERS["telemetry_fetcher"]
    original = getattr(fetcher.module, fetcher.attribute)

    with (
        pytest.raises(ValueError, match="telemetry_fetchr"),
        backends.override_bindings(
            {"telemetry_fetcher": object(), "telemetry_fetchr": object()}
        ),
    ):
        pass

    assert getattr(fetcher.module, fetcher.attribute) is original


def test_nested_bindings_are_refused_and_leave_the_outer_ones_in_place() -> (
    None
):
    """The inner block would give the outer one's providers back early."""
    fetcher = backends.PROVIDERS["telemetry_fetcher"]
    original = getattr(fetcher.module, fetcher.attribute)
    outer: Any = object()

    with backends.override_bindings({"telemetry_fetcher": outer}):
        with (
            pytest.raises(RuntimeError, match="already"),
            backends.override_bindings({"telemetry_fetcher": object()}),
        ):
            pass
        assert getattr(fetcher.module, fetcher.attribute) is outer

    assert getattr(fetcher.module, fetcher.attribute) is original
    with backends.override_bindings({"telemetry_fetcher": outer}):
        pass


@pytest.mark.parametrize("name", sorted(backends.PROVIDERS))
def test_every_provider_declares_what_it_returns(name: str) -> None:
    """Each provider is annotated with the contract it returns.

    Unannotated, a type checker infers the unbound placeholder's
    `(...) -> NoReturn`, and every call on what the provider returns goes
    unchecked -- a typo in a method name passes `ty`.
    """
    target = backends.PROVIDERS[name]

    assert target.attribute in getattr(target.module, "__annotations__", {})


def test_a_deployment_keeps_its_documents_in_the_jobs_bucket(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Read from the environment when the backend is built, as a deployment's
    bucket does not change per request."""
    from ambient_quality_agent.tools.objects import store as objects
    from ambient_quality_agent.tools.objects.gcs_store import GcsObjectStore

    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "the-jobs-bucket")

    with backends.override_providers():
        store = objects.jobs_store_factory()

    assert isinstance(store, GcsObjectStore)
    assert store.uri("goal.md") == "gs://the-jobs-bucket/goal.md"


def test_a_deployment_keeps_source_snapshots_in_the_source_bucket(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from ambient_quality_agent.tools.objects import store as objects

    monkeypatch.setenv("AQA_SOURCE_GCS_BUCKET", "the-source-bucket")

    with backends.override_providers():
        store = objects.source_store_factory()

    assert store is not None
    assert store.uri("a/1/") == "gs://the-source-bucket/a/1/"


def test_a_deployment_without_a_source_bucket_has_no_source_store(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """None rather than a store that fails, so the reader can say why."""
    from ambient_quality_agent.tools.objects import store as objects

    monkeypatch.delenv("AQA_SOURCE_GCS_BUCKET", raising=False)

    with backends.override_providers():
        assert objects.source_store_factory() is None


def test_a_standalone_run_keeps_source_snapshots_beside_its_jobs(
    tmp_path: Any,
) -> None:
    from ambient_quality_agent.tools.objects import store as objects

    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / "job"
    ):
        store = objects.source_store_factory()

    assert store is not None
    assert store.uri("a/") == f"{tmp_path / 'source'}/a/"


def test_a_deployment_keeps_the_metric_library_in_the_metrics_bucket(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from ambient_quality_agent.tools.objects import store as objects

    monkeypatch.setenv("AQA_METRICS_GCS_BUCKET", "the-metrics-bucket")

    with backends.override_providers():
        store = objects.metrics_store_factory()

    assert store is not None
    assert store.uri("current/") == "gs://the-metrics-bucket/current/"


def test_a_deployment_without_a_metrics_bucket_has_no_metrics_store(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from ambient_quality_agent.tools.objects import store as objects

    monkeypatch.delenv("AQA_METRICS_GCS_BUCKET", raising=False)

    with backends.override_providers():
        assert objects.metrics_store_factory() is None


def test_a_standalone_run_keeps_the_metric_library_beside_its_jobs(
    tmp_path: Any,
) -> None:
    from ambient_quality_agent.tools.objects import store as objects

    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / "job"
    ):
        store = objects.metrics_store_factory()

    assert store is not None
    assert store.uri("current/") == f"{tmp_path / 'metrics'}/current/"


def test_cloudsql_backend_runs_startup_checks_and_binds_sql_stores(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """`cloudsql` builds the engine, runs startup checks, and binds SQL stores."""
    from ambient_quality_agent import config as config_module
    from ambient_quality_agent.core.nodes import _common
    from ambient_quality_agent.tools import conversations
    from ambient_quality_agent.tools.documents import goal as goal_doc
    from ambient_quality_agent.tools.documents import memories as memories_doc
    from ambient_quality_agent.tools.observed_agent_config import (
        store as agent_store_mod,
    )
    from ambient_quality_agent.tools.sql import engine as sql_engine
    from ambient_quality_agent.tools.sql import startup as sql_startup
    from ambient_quality_agent.tools.sql.agent_config_store import (
        SqlAgentConfigStore,
    )
    from ambient_quality_agent.tools.sql.conversation_store import (
        SqlConversationStore,
    )
    from ambient_quality_agent.tools.sql.feedback_store import (
        SqlFeedbackSnapshotStore,
    )
    from ambient_quality_agent.tools.sql.goal_store import SqlGoalStore
    from ambient_quality_agent.tools.sql.memory_store import SqlMemoryStore

    fake_cfg = types.SimpleNamespace(
        standalone=False,
        storage_backend="cloudsql",
        jobs_gcs_bucket="jobs-bucket",
        source_gcs_bucket="",
        metrics_gcs_bucket="",
    )
    fake_engine: Any = object()
    calls: list[str] = []

    def _build_fake_engine(_cfg: Any) -> Any:
        calls.append("build_engine")
        return fake_engine

    monkeypatch.setattr(config_module, "load", lambda: fake_cfg)
    monkeypatch.setattr(sql_engine, "build_engine", _build_fake_engine)
    monkeypatch.setattr(
        sql_startup,
        "run_startup_checks",
        lambda: calls.append("run_startup_checks"),
    )

    previous = {
        name: getattr(target.module, target.attribute)
        for name, target in backends.PROVIDERS.items()
    }
    try:
        assert backends.configure_providers() is None
        assert calls == ["build_engine", "run_startup_checks"]
        assert isinstance(
            agent_store_mod.agent_config_store_factory(), SqlAgentConfigStore
        )
        assert isinstance(goal_doc.goal_store_factory("a"), SqlGoalStore)
        assert isinstance(
            memories_doc.memory_store_factory("a"), SqlMemoryStore
        )
        assert isinstance(
            conversations.conversation_store_factory(), SqlConversationStore
        )
        ctx = types.SimpleNamespace(state={"agent_key": "proj/demo"})
        assert isinstance(
            _common.feedback_snapshot_store_factory(ctx),
            SqlFeedbackSnapshotStore,
        )
    finally:
        backends._restore_providers(previous)


@pytest.mark.parametrize(
    "due_at", [None, "2026-01-01T00:00:00+00:00"], ids=["new", "scheduled"]
)
def test_cloudsql_idempotency_skips_gcs_claim(
    monkeypatch: pytest.MonkeyPatch, due_at: str | None
) -> None:
    """Cloud SQL dedups at scheduling time, so no job claims a GCS marker."""
    import asyncio

    from ambient_quality_agent.core.investigation import (
        job_execution,
    )
    from ambient_quality_agent.core.investigation import (
        model as inv_model,
    )
    from ambient_quality_agent.tools import gcs
    from ambient_quality_agent.tools.investigations.models import (
        Investigation,
        InvestigationStatus,
    )

    # GCS claim_once must NOT be called when storage_backend == "cloudsql".
    def _fail_claim(*_args: Any, **_kwargs: Any) -> bool:
        raise AssertionError("gcs.claim_once should not run on cloudsql")

    monkeypatch.setattr(gcs, "claim_once", _fail_claim)

    async def _skip_update(*_args: Any, **_kwargs: Any) -> None:
        return None

    async def _run_fake_graph(*_args: Any, **_kwargs: Any) -> dict[str, Any]:
        return {"status": "done", "summary": {}}

    monkeypatch.setattr(inv_model, "update_investigation", _skip_update)
    monkeypatch.setattr(
        job_execution, "run_investigation_graph", _run_fake_graph
    )

    record = Investigation(
        investigation_id="inv-1",
        observed_agent_key="proj/demo",
        status=InvestigationStatus.PENDING,
        idempotency_key="dedup-1",
        due_at=due_at,
        effective_config={
            "jobs_gcs_bucket": "jobs-bucket",
            "storage_backend": "cloudsql",
        },
    )
    res = asyncio.run(
        job_execution._claim_marker_and_run({}, "inv-1", record, lambda _: None)
    )
    assert res["status"] == "done"


def test_the_bigquery_client_runs_its_jobs_where_the_dataset_lives(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A job outside the dataset's location fails, so the client takes it."""
    from ambient_quality_agent import clients

    client = object()
    calls: list[tuple[str, str]] = []

    def create(project: str, location: str) -> object:
        calls.append((project, location))
        return client

    monkeypatch.setattr(clients, "create_bigquery_client", create)
    cfg = types.SimpleNamespace(project_id="p", aqa_dataset_location="EU")

    assert backends._create_bigquery_client(cfg) is client
    assert calls == [("p", "EU")]


def test_store_protocol_providers_route_callers_without_touching_jobs_store() -> (
    None
):
    """Overriding the 4 new store providers routes callers through the protocols."""
    import asyncio

    from ambient_quality_agent.tools import conversations
    from ambient_quality_agent.tools.documents import goal as goal_doc
    from ambient_quality_agent.tools.documents import memories as memories_doc
    from ambient_quality_agent.tools.observed_agent_config import (
        effective_config,
    )
    from ambient_quality_agent.tools.orchestrator import document_tools

    class _FakeAgentConfigStore:
        def list_agents(self) -> list[str]:
            return ["proj/alpha"]

        def resolve_default(self, pending: Any = None) -> str | None:
            return "proj/alpha"

    class _FakeGoalStore:
        def read_goal(self) -> str | None:
            return "Keep p95 under 500ms."

    class _FakeMemoryStore:
        def load_memories(self) -> list[memories_doc.Memory]:
            return [
                memories_doc.Memory(
                    id="abc123def456",
                    text="Checkout runs on us-central1.",
                    source="conv-1",
                    created_at="2026-12-01T00:00:00+00:00",
                )
            ]

    class _FakeConversationStore:
        def get_title(self, context_id: str) -> str | None:
            return f"Title for {context_id}"

    def _boom() -> Any:
        raise AssertionError("jobs_store should not be called")

    ctx = types.SimpleNamespace(state={"agent_key": "proj/alpha"})
    with backends.override_bindings(
        {
            "jobs_store": _boom,
            "agent_config_store": _FakeAgentConfigStore,
            "goal_store": lambda _agent_key: _FakeGoalStore(),
            "memory_store": lambda _agent_key: _FakeMemoryStore(),
            "conversation_store": _FakeConversationStore,
        }
    ):
        assert effective_config.list_agent_keys() == ["proj/alpha"]
        goal_res = asyncio.run(document_tools.get_goal(ctx))  # type: ignore[arg-type]
        assert goal_res["goal"] == "Keep p95 under 500ms."
        assert goal_res["uri"] is None
        mem_res = asyncio.run(document_tools.list_memories(ctx))  # type: ignore[arg-type]
        assert [m["id"] for m in mem_res["memories"]] == ["abc123def456"]
        assert mem_res["uri"] is None
        assert (
            conversations.conversation_store_factory().get_title("c1")
            == "Title for c1"
        )
        assert isinstance(
            goal_doc.goal_store_factory("proj/alpha"), _FakeGoalStore
        )
