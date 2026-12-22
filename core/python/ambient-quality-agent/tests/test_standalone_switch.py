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

"""`AQA_STANDALONE=1`: the switch, and a whole sweep behind it.

The test that carries the weight is the sweep. It runs the deployed graph over
the deployed nodes with `google.cloud.bigquery.Client` rigged to raise, then
reads the insight back through the provider the dashboard reads through. That is the
only check that the write adapters and the read adapters agree about one store.

The rest covers the switch itself:

- what `standalone` implies for the rest of the configuration,
- that the in-memory bindings share one store,
- that a trajectory written by the recorder is found by the reader,
- that the goal, the memories and the agent configuration are files under
  `.aqua/job/` rather than objects in a bucket.
"""

from __future__ import annotations

import asyncio
import dataclasses
import json
from pathlib import Path
from typing import Any
from unittest import mock

import pytest
from ambient_quality_agent import backends
from ambient_quality_agent import config as config_module
from ambient_quality_agent.core import memory_chat_tools
from ambient_quality_agent.core.investigation import job_execution as execute
from ambient_quality_agent.core.investigation import model as runs
from ambient_quality_agent.core.nodes import _common
from ambient_quality_agent.core.state import WorkflowState
from ambient_quality_agent.standalone import bindings as standalone_bindings
from ambient_quality_agent.standalone.files import FileObjectStore
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.tools import gcs
from ambient_quality_agent.tools.documents import memories as memories_doc
from ambient_quality_agent.tools.objects import store as objects
from ambient_quality_agent.tools.observed_agent_config import (
    commands,
    effective_config,
)
from ambient_quality_agent.tools.observed_agent_config import (
    store as agent_store,
)
from ambient_quality_agent.tools.orchestrator import (
    document_tools,
    health_tools,
    insight_tools,
    trajectory_tools,
)
from ambient_quality_agent.tools.trajectories.models import IngestStatus

from .conftest import (
    CallbackContext,
    FakeFetcher,
    FakeInsightModelCall,
    FakeReviewCall,
    StateContext,
    ToolContext,
    create_investigation,
    get_stored_investigation,
    make_agent_case,
    make_config,
    make_page,
)

# A name ADK accepts, which an agent key requires.
_AGENT = "root_agent"

_WINDOW = {
    "window_start": "2026-01-01T00:00:00+00:00",
    "window_end": "2026-01-08T00:00:00+00:00",
    "budget_per_metric": 50,
}


@pytest.fixture(autouse=True)
def clear_ignored_setting_log() -> None:
    """Each test sees the once-per-process warnings as a new process would."""
    config_module._log_ignored_setting.cache_clear()


def _attach_agent_file(jobs: Path, **fields: Any) -> None:
    """Stores the attachment `aqua attach` writes, as a file under `jobs`.

    Args:
        jobs: The standalone jobs directory.
        **fields: `ObservedAgentConfig` fields to set.
    """
    agent_store.save_agent_record(
        FileObjectStore(jobs),
        agent_store.AgentRecord(
            config=config_module.ObservedAgentConfig(
                observed_agent_name=_AGENT, agent_key=_AGENT, **fields
            )
        ),
    )
    effective_config.clear_cache()


# --- what the configuration implies ------------------------------------------ #


def test_standalone_implies_running_the_sweep_inline() -> None:
    """There is no Agent Runtime to submit to, so the sweep runs inline."""
    assert make_config(standalone=True).sync_investigation is True


def test_standalone_survives_the_dict_round_trip() -> None:
    """A Config rebuilt from `asdict` is still standalone.

    The durable boundary and `effective_config.load` both rebuild one that way,
    so the implication lives in `__post_init__` rather than in `load()`.
    """
    rebuilt = config_module.Config(
        **dataclasses.asdict(make_config(standalone=True))
    )

    assert rebuilt.standalone is True
    assert rebuilt.sync_investigation is True


def test_a_workflow_state_seeded_from_config_is_still_standalone() -> None:
    """The sweep reads `standalone` off the investigation's state to decide whether an
    empty window fails. `local_run.py` and the preview seed that state through
    `from_config`, so it has to carry the flag the durable seed already does."""
    assert (
        WorkflowState.from_config(make_config(standalone=True)).standalone
        is True
    )
    assert WorkflowState.from_config(make_config()).standalone is False


def test_standalone_drops_the_delayed_update_wiring_and_says_so(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A stray environment variable must not leave an investigation half-deployed.

    Dropping configuration is fine; dropping it silently is not.
    """
    with caplog.at_level("WARNING"):
        cfg = make_config(
            standalone=True,
            delay_task_queue="projects/p/locations/l/queues/q",
            ambient_caller_sa="caller@example.iam.gserviceaccount.com",
        )

    assert cfg.delay_task_queue == ""
    assert cfg.ambient_caller_sa == ""
    assert "delay_task_queue" in caplog.text
    assert "ambient_caller_sa" in caplog.text


def test_standalone_drops_aquas_own_buckets_and_says_so(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Verifies that standalone mode resets cloud bucket settings to prevent writes.

    Because `.env.example` defines a placeholder jobs bucket, running standalone
    without clearing them would direct chat transcripts, spans, goals, and
    memories to external GCS buckets.
    """
    with caplog.at_level("WARNING"):
        cfg = make_config(
            standalone=True,
            jobs_gcs_bucket="a-project-aqua-jobs",
            traces_gcs_bucket="a-project-aqua-traces",
        )

    assert cfg.jobs_gcs_bucket == ""
    assert cfg.traces_gcs_bucket == ""
    assert "jobs_gcs_bucket" in caplog.text
    assert "traces_gcs_bucket" in caplog.text


def test_an_ignored_setting_is_logged_once(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A `Config` is rebuilt several times at start-up and once per investigation. The
    correction applies every time; the warning is logged once."""
    with caplog.at_level("WARNING"):
        for _ in range(3):
            make_config(standalone=True, jobs_gcs_bucket="a-project-aqua-jobs")

    assert caplog.text.count("ignores jobs_gcs_bucket") == 1


def test_a_deployment_keeps_its_buckets() -> None:
    cfg = make_config(jobs_gcs_bucket="a-project-aqua-jobs")

    assert cfg.jobs_gcs_bucket == "a-project-aqua-jobs"


def test_a_deployment_is_unaffected() -> None:
    """The switch is off unless asked for, and changes nothing when it is off."""
    cfg = make_config()

    assert cfg.standalone is False
    assert cfg.sync_investigation is False


def test_the_switch_reads_its_environment_variable(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("GOOGLE_CLOUD_PROJECT", "a-project")
    monkeypatch.setenv("AQA_STANDALONE", "1")

    assert config_module.load().standalone is True


# --- the wiring ------------------------------------------------------------- #


def test_standalone_binds_every_provider_to_one_store() -> None:
    """The read and write adapters close over the same store.

    The sweep writes on its own thread and the routes read on theirs, so they
    have to be looking at one object. A factory that built its own store per
    call would satisfy every type and lose every write.
    """
    with backends.override_providers(standalone=True) as store:
        state = {"observed_agent_name": "root_agent"}
        reader = insight_tools.reader_factory(state)
        writer = insight_tools.store_factory(state)

    assert isinstance(store, InMemoryStore)
    assert reader._store is store
    assert writer._store is store


def test_standalone_health_does_not_blame_a_scheduler(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Before the first sweep, health tells a standalone user to start one."""
    monkeypatch.setenv("GOOGLE_CLOUD_PROJECT", "a-project")
    monkeypatch.setenv("AQA_STANDALONE", "1")

    with backends.override_providers(standalone=True):
        verdict = asyncio.run(health_tools.get_ambient_health(ToolContext()))

    assert verdict["verdict"] == "never"
    assert "Run investigation" in verdict["reason"]


# --- the sweep ---------------------------------------------------------------- #


@pytest.fixture
def no_bigquery(monkeypatch: pytest.MonkeyPatch) -> None:
    """Make constructing a BigQuery client an error.

    Standalone's claim is not "it writes somewhere else" but "it reaches no
    dataset at all". Without this, a provider left bound to the deployed factory
    would pass every assertion below by writing to a client nobody looked at.
    """
    from google.cloud import bigquery

    def explode(*args: Any, **kwargs: Any) -> Any:
        raise AssertionError("standalone reached BigQuery")

    monkeypatch.setattr(bigquery, "Client", explode)


def _finds_one_defect(holder: dict[str, Any]) -> None:
    """Configures faked models to report a defect for the sweep to store.

    The default test fakes return empty findings and clusters. Faking a defect
    ensures the sweep exercises the full store-and-read path.

    Args:
        holder: Dictionary of test factory instances to update.
    """
    holder["fetcher"] = FakeFetcher(pages=[make_page([make_agent_case("s1")])])
    holder["reviewer"] = FakeReviewCall(
        json.dumps(
            {
                "findings": [
                    {
                        "agent_id": "root_agent",
                        "expected_behavior": "calls the tool the prompt requires",
                        "actual_behavior": "answered without calling it",
                    }
                ]
            }
        )
    )
    holder["model_call"] = FakeInsightModelCall(
        json.dumps(
            {"clusters": [{"label": "made no tool call", "finding_ids": ["0"]}]}
        )
    )


def _standalone_config() -> Any:
    """Builds the effective configuration a standalone run executes under.

    Read through `effective_config` rather than built with make_config, so the
    agent name matches between the sweep's investigation config and dashboard reads.

    Returns:
        Config instance with standalone mode enabled, correlating in batch,
        which `patched_factories` scripts.
    """
    return dataclasses.replace(
        effective_config.load({}),
        standalone=True,
        insights_correlation_mode="batch",
    )


def _standalone_run(state: dict[str, Any]) -> Any:
    """Creates a PENDING standalone run ready for `execute_investigation`.

    Args:
        state: Shared state dictionary for the investigation.

    Returns:
        Created investigation record.
    """
    cfg = _standalone_config()
    return create_investigation(
        state,
        runs.Investigation(
            status=runs.InvestigationStatus.PENDING,
            observed_agent_key=cfg.observed_agent_name,
            effective_config=dataclasses.asdict(cfg),
            **_WINDOW,
        ),
    )


def test_a_sweep_runs_and_its_insights_read_back(
    patched_factories: dict[str, Any], no_bigquery: None, tmp_path: Path
) -> None:
    """A sweep completes with no dataset, and its insight reads back.

    The graph runs to `done`, and the insight it wrote comes back through
    `insight_tools.reader_factory` -- the provider the dashboard's `insights/list`
    route reads through. Two separate adapters over one store.

    `patched_factories` supplies the fetcher, the evaluator, the reviewer and
    the model calls. Telemetry and Gemini platform stay real in standalone, so faking
    them is this test's business rather than the switch's. It also sets two
    storage providers; `override_providers` overrides those and gives them back after.
    """
    _finds_one_defect(patched_factories)
    jobs = tmp_path / "job"
    _attach_agent_file(jobs)
    state: dict[str, Any] = {}

    with backends.override_providers(standalone=True, jobs_dir=jobs) as store:
        record = _standalone_run(state)
        result = asyncio.run(
            execute.execute_investigation(
                record.investigation_id, StateContext(state)
            )
        )

        assert result["status"] == "done", result.get("error")

        insights, total = insight_tools.reader_factory(state).list_insights(
            limit=10, offset=0
        )

    assert total >= 1
    assert insights[0].label
    # And the store really is where they went, not a fake the graph was handed.
    assert len(store.insights) == total


def test_a_sweep_in_the_default_mode_reads_back_its_loop_insight(
    patched_factories: dict[str, Any],
    no_bigquery: None,
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The sweep above pins batch, because `patched_factories` scripts the
    batch calls. A deployment correlates with the loop, so the same
    store-and-read path is checked in that mode too."""
    _finds_one_defect(patched_factories)
    answer = json.dumps(
        {
            "reason": "one finding",
            "finding_ids": [0],
            "new_label": "made no tool call",
        }
    )
    monkeypatch.setattr(
        _common, "correlation_call_factory", lambda ctx: lambda prompt: answer
    )
    monkeypatch.setattr(
        _common,
        "embedding_call_factory",
        lambda ctx: lambda batch: [[1.0] for _ in batch],
    )
    jobs = tmp_path / "job"
    _attach_agent_file(jobs)
    state: dict[str, Any] = {}

    with backends.override_providers(standalone=True, jobs_dir=jobs) as store:
        record = create_investigation(
            state,
            runs.Investigation(
                status=runs.InvestigationStatus.PENDING,
                observed_agent_key=_standalone_config().observed_agent_name,
                effective_config=dataclasses.asdict(
                    dataclasses.replace(
                        _standalone_config(),
                        insights_correlation_mode=(
                            config_module.CORRELATION_MODE_LOOP
                        ),
                    )
                ),
                **_WINDOW,
            ),
        )
        result = asyncio.run(
            execute.execute_investigation(
                record.investigation_id, StateContext(state)
            )
        )

        assert result["status"] == "done", result.get("error")
        insights, total = insight_tools.reader_factory(state).list_insights(
            limit=10, offset=0
        )

    assert patched_factories["model_call"].prompts == []
    assert total == 1
    assert insights[0].label == "made no tool call"
    assert len(store.insights) == total


def test_a_sweeps_events_reach_the_run_registry(
    patched_factories: dict[str, Any], no_bigquery: None, tmp_path: Path
) -> None:
    """The nodes' events and the investigation record meet in one store.

    They travel through two providers, `core_state.event_writer` and
    `investigation_model.store_factory`. A backend that bound one and not the
    other would leave the investigation detail page empty while the sweep reported
    success.
    """
    jobs = tmp_path / "job"
    _attach_agent_file(jobs)
    state: dict[str, Any] = {}

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        record = _standalone_run(state)
        asyncio.run(
            execute.execute_investigation(
                record.investigation_id, StateContext(state)
            )
        )
        stored = get_stored_investigation(state, record.investigation_id)

    assert stored is not None
    assert stored.status is runs.InvestigationStatus.DONE
    assert stored.events


def test_the_trajectory_halves_meet_over_one_store(
    patched_factories: dict[str, Any], no_bigquery: None, tmp_path: Path
) -> None:
    """The recorder writes and the reader reads, through two separate providers.

    The sweep above does not cover this: `FakeFetcher` serves pages without
    reporting to a recorder, so an investigation over it ingests nothing. Driving the two
    factories directly is the narrower check, and the one that fails if either
    provider is bound to a store of its own.
    """
    agent = _AGENT
    # The reader resolves the agent it reads for from its attachment.
    jobs = tmp_path / "job"
    _attach_agent_file(jobs)
    ctx = StateContext(
        {
            "observed_agent_name": agent,
            "investigation_id": "run-1",
            "telemetry_source": "cloud_ops",
        }
    )

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        recorder = _common.trajectory_recorder_factory(ctx)
        recorder.add(
            trajectory_id="chat-1",
            session_id="chat-1",
            trace_ids=["trace-1"],
            status=IngestStatus.INGESTED,
        )
        recorder.flush()

        found = trajectory_tools.reader_factory(
            {"observed_agent_name": agent}
        ).get_investigation_trajectories([("run-1", "chat-1")])

    assert found["run-1", "chat-1"].source_trace_ids == ["trace-1"]


def test_rows_are_stored_and_read_under_the_agent_key(
    patched_factories: dict[str, Any],
    no_bigquery: None,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The same agent in another project shares its name, so its rows are
    found by its key and not by the name."""
    agent = _AGENT
    keyed = make_config(
        observed_agent_name=agent, agent_key=f"acme-staging__{agent}"
    )
    ctx = StateContext(
        {
            "observed_agent_name": agent,
            "agent_key": keyed.agent_key,
            "investigation_id": "run-1",
            "telemetry_source": "cloud_ops",
        }
    )

    with backends.override_providers(standalone=True):
        recorder = _common.trajectory_recorder_factory(ctx)
        recorder.add(
            trajectory_id="chat-1",
            session_id="chat-1",
            trace_ids=["trace-1"],
            status=IngestStatus.INGESTED,
        )
        recorder.flush()

        monkeypatch.setattr(effective_config, "load", lambda state: keyed)
        by_key = trajectory_tools.reader_factory(
            {}
        ).get_investigation_trajectories([("run-1", "chat-1")])
        unkeyed = dataclasses.replace(keyed, agent_key="")
        monkeypatch.setattr(effective_config, "load", lambda state: unkeyed)
        by_name = trajectory_tools.reader_factory(
            {}
        ).get_investigation_trajectories([("run-1", "chat-1")])

    assert ("run-1", "chat-1") in by_key
    assert by_name == {}


# --- the jobs store ----------------------------------------------------------- #


@pytest.fixture
def no_gcs(monkeypatch: pytest.MonkeyPatch) -> None:
    """Make constructing a Cloud Storage client an error, as `no_bigquery` does
    for the dataset."""

    def explode() -> Any:
        raise AssertionError("standalone reached Cloud Storage")

    monkeypatch.setattr(gcs, "create_storage_client", explode)


def test_standalone_keeps_its_files_under_the_working_directory(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """`.aqua/` is gitignored, here and in a project agents-cli scaffolds."""
    monkeypatch.chdir(tmp_path)

    assert standalone_bindings.resolve_jobs_dir() == tmp_path / ".aqua" / "job"


def test_standalone_binds_the_jobs_store_to_its_directory(
    tmp_path: Path,
) -> None:
    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / "job"
    ):
        store = objects.jobs_store_factory()

    assert isinstance(store, FileObjectStore)
    assert store.uri("goal.md") == str(tmp_path / "job" / "goal.md")


def test_the_goal_and_the_memories_are_files_in_standalone(
    tmp_path: Path, no_gcs: None
) -> None:
    """The panes are available, and what they save is a file a person can read."""
    jobs = tmp_path / "job"
    _attach_agent_file(jobs)
    agent_dir = jobs / "agents" / _AGENT

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        saved = asyncio.run(
            document_tools.set_goal(ToolContext(), goal="Refunds first.")
        )
        goal = asyncio.run(document_tools.get_goal(ToolContext()))
        memories_doc.record_memory(
            document_tools.resolve_selected_document_store(ToolContext()),
            "Tickets need a priority.",
            source="chat-1",
        )
        listed = asyncio.run(document_tools.list_memories(ToolContext()))
        versions = asyncio.run(document_tools.list_goal_versions(ToolContext()))

    assert saved["goal"] == "Refunds first."
    assert goal["available"] is True
    assert goal["uri"] == str(agent_dir / "goal.md")
    assert (agent_dir / "goal.md").read_text(
        encoding="utf-8"
    ) == "Refunds first."
    assert [v["text"] for v in versions["versions"]] == ["Refunds first."]
    assert listed["available"] is True
    assert [x["text"] for x in listed["memories"]] == [
        "Tickets need a priority."
    ]


def test_a_memory_is_a_file_that_outlives_the_standalone_run(
    tmp_path: Path, no_gcs: None
) -> None:
    """What the chat remembers lands in `.aqua/job/agents/<agent>/memories/`,
    is read back by `get_memories` in a later investigation, and the card's delete removes
    the file."""
    jobs = tmp_path / "job"
    _attach_agent_file(jobs)
    agent_dir = jobs / "agents" / _AGENT
    text = "The agent's system prompt is in app/prompts/system.md."

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        saved = asyncio.run(
            memory_chat_tools.remember(
                text=text,
                tool_context=CallbackContext(
                    "Remember where the prompt is.", session_id="chat-1"
                ),
            )
        )
    path = agent_dir / "memories" / f"{saved['id']}.json"
    on_disk = json.loads(path.read_text(encoding="utf-8"))

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        read_back = asyncio.run(
            memory_chat_tools.get_memories(tool_context=ToolContext())
        )
        deleted = asyncio.run(
            document_tools.delete_memory(ToolContext(), memory_id=saved["id"])
        )

    assert saved["saved"] is True
    assert on_disk["text"] == text
    assert on_disk["source"] == "chat-1"
    assert [m["text"] for m in read_back["memories"]] == [text]
    assert deleted == {"deleted": True}
    assert not path.exists()


def test_a_metric_library_published_in_standalone_is_what_a_run_scores_with(
    tmp_path: Path, no_gcs: None
) -> None:
    """`aqua metrics publish` against a standalone run lands in
    `.aqua/metrics/`, with no bucket, and the next sweep loads it."""
    import base64

    from ambient_quality_agent.tools.metrics import publishing

    jobs = tmp_path / "job"
    library = {
        "eval_config.yaml": b"metrics_to_run: [m]\ncustom_metrics:\n"
        b"  - name: m\n    custom_function_file: m.py\n",
        "m.py": b"def evaluate(instance):\n    return 1.0\n",
    }
    files = [
        {"path": path, "content": base64.b64encode(data).decode()}
        for path, data in library.items()
    ]

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        published = publishing.publish(files, agent_key="", dry_run=False)
        loaded, warning = _common.metric_library_factory(
            mock.MagicMock(state={})
        )

    assert published["published"] is True
    assert (tmp_path / "metrics" / "current" / "metrics" / "m.py").exists()
    assert set(loaded) == {"m"}
    assert warning == ""


def test_a_standalone_run_reads_the_attached_agents_configuration_from_a_file(
    tmp_path: Path, no_gcs: None
) -> None:
    """An `agents/<name>.json` beside the goal configures the agent, as the
    object `attach` writes does in a deployment."""
    jobs = tmp_path / "job"
    (jobs / "agents").mkdir(parents=True)
    (jobs / agent_store.build_object_name(_AGENT)).write_text(
        json.dumps(
            {"schema_version": 1, "agent": {"data_lookback_window": 21}}
        ),
        encoding="utf-8",
    )

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        effective_config.clear_cache()
        assert effective_config.load({}).data_lookback_window == 21


def test_aqua_attach_stores_a_file_in_standalone(
    tmp_path: Path, no_gcs: None, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The attach routes write through the same jobs store, so an attach is a
    file, and the next request runs under it."""
    agent = _AGENT
    cfg = make_config(observed_agent_name=agent, standalone=True)
    monkeypatch.setattr(commands, "env_config", cfg)
    monkeypatch.setattr(effective_config, "env_config", cfg)
    # In AQuA's own project and not re-keyed: the bare name.
    key = agent
    jobs = tmp_path / "job"

    with backends.override_providers(standalone=True, jobs_dir=jobs):
        result = asyncio.run(
            commands.attach_agent(
                agent_name=agent,
                fields={"data_lookback_window": 21},
                dry_run=False,
            )
        )
        loaded = effective_config.load({})

    assert result["written"] is True, result
    assert result["object"] == str(jobs / agent_store.build_object_name(key))
    assert (jobs / agent_store.build_object_name(key)).is_file()
    assert loaded.data_lookback_window == 21
