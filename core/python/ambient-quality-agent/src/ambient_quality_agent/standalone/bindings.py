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

"""Storage provider bindings for standalone execution mode.

Maps storage providers to in-memory adapters backed by a shared `InMemoryStore`,
and the jobs store to files under `.aqua/job/`.
`backends.configure_providers` registers these factories.

## Shared Store Instance

Investigation sweeps run on background threads while API handlers serve requests
concurrently. All provider bindings close over a single `InMemoryStore` instance
so mutations written by a sweep are immediately visible to API routes.

`InMemoryStore` supports this through a single write lock per mutation and lock-free
reads.

## Unaffected Subsystems

- **Telemetry**: Fetches telemetry directly from the deployed target agent
  under Application Default Credentials.
- **Model calls**: Clustering, merging, verification, and review continue to call
  Gemini platform. Standalone mode eliminates persisted cloud storage rather than API calls.
- **Goal, memories and attached agent configuration**: Files under
  `files.JOBS_DIR` in place of the jobs bucket, laid out as the bucket is. They
  outlive the process, unlike the in-memory store.
- **Source snapshots and the metric library**: Files under `.aqua/source/` and
  `.aqua/metrics/`, beside `files.JOBS_DIR`, in place of the source and metrics
  buckets.
"""

from __future__ import annotations

from pathlib import Path
from typing import TYPE_CHECKING, Any

from ambient_quality_agent import config as config_module
from ambient_quality_agent.core.investigation import (
    model as investigation_model,
)
from ambient_quality_agent.standalone.feedback import (
    InMemoryFeedbackSnapshotStore,
    InMemoryFeedbackSourceReader,
)
from ambient_quality_agent.standalone.files import (
    JOBS_DIR,
    METRICS_DIR_NAME,
    SOURCE_DIR_NAME,
    FileObjectStore,
)
from ambient_quality_agent.standalone.insight_reader import (
    InMemoryInsightReader,
)
from ambient_quality_agent.standalone.insights import InMemoryInsightStore
from ambient_quality_agent.standalone.investigations import (
    InMemoryInvestigationStore,
)
from ambient_quality_agent.standalone.root_causes import InMemoryRootCauseStore
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.standalone.trajectories import (
    InMemoryTrajectoryReader,
    InMemoryTrajectoryStore,
)
from ambient_quality_agent.tools import conversations
from ambient_quality_agent.tools.documents import agent_scope
from ambient_quality_agent.tools.documents import goal as goal_doc
from ambient_quality_agent.tools.documents import memories as memories_doc
from ambient_quality_agent.tools.insights import matching
from ambient_quality_agent.tools.objects import store as objects_store
from ambient_quality_agent.tools.observed_agent_config import effective_config
from ambient_quality_agent.tools.observed_agent_config import (
    store as agent_config_store_module,
)
from ambient_quality_agent.tools.trajectories.recorder import TrajectoryRecorder

if TYPE_CHECKING:
    from collections.abc import Callable, Sequence


def create_store() -> InMemoryStore:
    """Creates an empty in-memory store for a standalone session.

    Returns:
        A new `InMemoryStore` instance with no prior history.
    """
    return InMemoryStore()


def resolve_jobs_dir() -> Path:
    """Returns the directory a standalone run keeps its files in.

    Returns:
        `files.JOBS_DIR` under the current working directory.
    """
    return Path.cwd() / JOBS_DIR


def build_bindings(
    store: InMemoryStore, *, jobs_dir: Path
) -> dict[str, Callable[..., Any]]:
    """Builds storage provider factories keyed by provider name.

    Args:
        store: Shared in-memory store backing the dataset's adapters.
        jobs_dir: Directory holding the goal, the memories and the attached
            agents' configurations.

    Returns:
        Mapping of provider names matching `backends.PROVIDERS` to provider factory
        callables.
    """

    def resolve_agent_key(state: Any) -> str:
        """Resolves the key the agent's rows are stored under.

        Args:
            state: Request or execution state containing configuration.

        Returns:
            The agent's key (`Config.resolve_agent_key`).
        """
        return effective_config.load(state).resolve_agent_key()

    jobs = FileObjectStore(jobs_dir)
    source = FileObjectStore(jobs_dir.parent / SOURCE_DIR_NAME)
    metrics = FileObjectStore(jobs_dir.parent / METRICS_DIR_NAME)
    return {
        # Investigation lifecycle tracking and metadata.
        "investigation_store": lambda state: InMemoryInvestigationStore(
            store, observed_agent_key=resolve_agent_key(state)
        ),
        # Appends workflow progress events to the investigation store.
        "event_writer": lambda state, text, source: (
            investigation_model.append_investigation_event(
                InMemoryInvestigationStore(store),
                state["investigation_id"],
                text,
                source=source,
            )
        ),
        # Writes sweep insights to memory while preserving model-based matching.
        "insight_writer": lambda ctx: InMemoryInsightStore(
            store,
            observed_agent_key=config_module.extract_agent_key(ctx.state),
            matcher=_build_matcher(ctx),
        ),
        "trajectory_recorder": lambda ctx: TrajectoryRecorder(
            store=InMemoryTrajectoryStore(
                store,
                observed_agent_key=config_module.extract_agent_key(ctx.state),
            ),
            investigation_id=ctx.state.get("investigation_id", ""),
            observed_agent_key=config_module.extract_agent_key(ctx.state),
            source=ctx.state.get("telemetry_ingestion_source", ""),
        ),
        "feedback_source_reader": lambda _ctx: InMemoryFeedbackSourceReader(
            store
        ),
        "feedback_snapshot_store": lambda ctx: InMemoryFeedbackSnapshotStore(
            store,
            observed_agent_key=config_module.extract_agent_key(ctx.state),
        ),
        "root_cause_writer": lambda state: InMemoryRootCauseStore(store),
        # Read-only and interactive interfaces for dashboard and chat tools.
        "insight_reader": lambda state: InMemoryInsightReader(
            store, observed_agent_key=resolve_agent_key(state)
        ),
        "insight_store": lambda state: InMemoryInsightStore(
            store, observed_agent_key=resolve_agent_key(state)
        ),
        "trajectory_reader": lambda state: InMemoryTrajectoryReader(
            store, observed_agent_key=resolve_agent_key(state)
        ),
        # A preview's trajectory bundles share the store with investigations,
        # matching BigQuery's `trajectory_payloads`.
        "preview_trajectory_store": lambda config: InMemoryTrajectoryStore(
            store, observed_agent_key=config.resolve_agent_key()
        ),
        # The goal, the memories and the attached agents' configurations.
        "jobs_store": lambda: jobs,
        # The observed agents' source snapshots, beside the jobs directory.
        "source_store": lambda: source,
        # The published code-metric library, beside the jobs directory.
        "metrics_store": lambda: metrics,
        "agent_config_store": lambda: (
            agent_config_store_module.ObjectAgentConfigStore(
                objects_store.jobs_store_factory()
            )
        ),
        "goal_store": lambda agent_key: goal_doc.ObjectGoalStore(
            agent_scope.resolve_document_store(agent_key)
        ),
        "memory_store": lambda agent_key: memories_doc.ObjectMemoryStore(
            agent_scope.resolve_document_store(agent_key)
        ),
        "conversation_store": lambda: conversations.ObjectConversationStore(
            objects_store.jobs_store_factory()
        ),
    }


def _build_matcher(ctx: Any) -> matching.Matcher:
    """Builds a candidate matcher using the model call configured in the context.

    Imports `_common` locally to prevent circular dependencies between the
    adapters and provider setup.

    Args:
        ctx: Workflow execution context containing model provider bindings.

    Returns:
        A callable matching candidate issue clusters against existing insights.
    """
    from ambient_quality_agent.core.nodes import _common

    model_call = _common.match_call_factory(ctx)

    def match_candidates(
        candidates: Sequence[str], existing: Sequence[str]
    ) -> dict[int, int | None]:
        return matching.match_all_candidates(
            candidates, existing, model_call=model_call
        )

    return match_candidates
