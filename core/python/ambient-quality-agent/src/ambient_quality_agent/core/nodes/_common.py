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

"""Shared logic for workflow nodes."""

from __future__ import annotations

import datetime as dt
import functools
import logging
from collections.abc import Callable, Sequence

from ambient_quality_agent import clients, providers
from ambient_quality_agent import config as config_module
from ambient_quality_agent.config import DEFAULT_DATA_SAMPLING
from ambient_quality_agent.core._memory import MemoryGuard
from ambient_quality_agent.core.session_state import ADKStateLike, LaunchContext
from ambient_quality_agent.core.state import add_counts
from ambient_quality_agent.tools.documents import goal as goal_doc
from ambient_quality_agent.tools.evaluation.agent_platform_eval import (
    AgentPlatformEvalService,
)
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.feedback.store import (
    FeedbackSnapshotWriter,
    FeedbackSourceReader,
)
from ambient_quality_agent.tools.ingestion import selector
from ambient_quality_agent.tools.ingestion.atif_fetcher import AtifFetcher
from ambient_quality_agent.tools.ingestion.atif_source import AtifFileSource
from ambient_quality_agent.tools.ingestion.base import (
    DEFAULT_JOB_TIMEOUT_MS,
    BaseFetcher,
    CachingGcsReader,
    GcsClientReader,
)
from ambient_quality_agent.tools.ingestion.bigquery_fetcher import (
    BigQueryFetcher,
)
from ambient_quality_agent.tools.ingestion.cloud_logging_fetcher import (
    CloudLoggingFetcher,
)
from ambient_quality_agent.tools.ingestion.cloud_ops_atif_fetcher import (
    CloudOpsAtifFetcher,
    should_ingest_as_atif,
)
from ambient_quality_agent.tools.ingestion.cloud_ops_fetcher import (
    CloudOpsFetcher,
)
from ambient_quality_agent.tools.ingestion.sampling import SamplingMethod
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    TrajectoryFileStore,
)
from ambient_quality_agent.tools.insights import (
    clustering,
    correlation_loop,
    embeddings,
    matching,
    merge,
    verification,
)
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.store import InsightWriter
from ambient_quality_agent.tools.metrics import publishing
from ambient_quality_agent.tools.metrics.library import MetricLibrary
from ambient_quality_agent.tools.objects import store as objects
from ambient_quality_agent.tools.review import agentic_reviewer
from ambient_quality_agent.tools.telemetry import schema as telemetry_schema
from ambient_quality_agent.tools.trajectories.recorder import (
    NullTrajectoryRecorder,
    TrajectoryRecorder,
)
from ambient_quality_shared.atif_uri import LocalPath, parse_atif_uri
from google.adk.agents.context import Context
from google.cloud import bigquery

logger = logging.getLogger(__name__)

SessionReviewFn = Callable[..., list[Finding]]
"""Reviews one session and returns its findings.

Called as ``(eval_case, revisions, *, session_review_focus, goal)``, where
``eval_case`` is an evaluation case or, for an ATIF document, an
`agentic_reviewer.AtifTrajectory`, ``revisions`` are the agent definitions active
during the session, an empty ``session_review_focus`` reviews for all defects,
and an empty ``goal`` reviews without the developer's goal."""


def _build_gcs_reader() -> CachingGcsReader:
    """Assemble the GCS ref reader: storage client wrapped with caching.

    Returns:
        CachingGcsReader instance.
    """
    return CachingGcsReader(GcsClientReader(clients.create_storage_client()))


def _build_memory_guard(ctx: LaunchContext) -> Callable[[], bool]:
    """Build the memory guard for this scope's fetcher.

    Seeded with the investigation's start-of-investigation memory baseline (`state`
    key ``memory_baseline_mb``) so multi-turn and single-turn scopes measure
    growth from the same baseline.

    Args:
        ctx: Launch context containing workflow state.

    Returns:
        Callable returning True when memory limits are reached.
    """
    baseline_mb = ctx.state.get("memory_baseline_mb")
    return MemoryGuard(baseline_mb=baseline_mb).should_stop


def _create_default_trajectory_file_store(
    ctx: LaunchContext,
) -> TrajectoryFileStore | None:
    """Build the trajectory file store for ingested conversations.

    Args:
        ctx: Launch context containing workflow state.

    Returns:
        A `TrajectoryFileStore` over the jobs store scoped to the observed
        agent, or None if the state names no agent.
    """
    agent_key = config_module.extract_agent_key(ctx.state)
    if not agent_key:
        return None
    return TrajectoryFileStore(objects.jobs_store_factory(), agent_key)


_SCHEMA_CHECK_TIMEOUT_SECONDS = 10.0


def _has_cloud_ops_atif_schema(state: ADKStateLike) -> bool:
    """Checks whether the configured `cloud_ops` table satisfies the ATIF schema.

    Reads BigQuery table metadata once (no query, zero bytes billed). Returns
    False when table coordinates are incomplete, when table metadata cannot be
    read (falling back to `CloudOpsFetcher`, which still surfaces genuine
    403/404 errors on its query while keeping narrow `_AllSpans` tables
    resilient to transient metadata timeouts), or when the table does not match
    `CloudOpsAtifFetcher.SCHEMA_FILE` (missing columns, wrong column types, or
    wrong modes such as a table conforming only to `all_spans.schema.json`).

    Args:
        state: Investigation or preview state carrying table coordinates.

    Returns:
        True when the table matches `CloudOpsAtifFetcher.SCHEMA_FILE`; False
        when table coordinates are incomplete, metadata could not be read, or
        the table schema has missing columns or type/mode mismatches.
    """
    project_id = state.get("project_id") or ""
    dataset = state.get("telemetry_dataset") or ""
    table = state.get("telemetry_table") or ""
    if not (project_id and dataset and table):
        return False
    observed_project_id = state.get("observed_project_id") or project_id
    location = state.get("telemetry_location", "us-central1")
    table_ref = f"{observed_project_id}.{dataset}.{table}"
    client: bigquery.Client | None = None
    try:
        client = clients.create_bigquery_client(project_id, location)
        bq_table = client.get_table(
            table_ref,
            retry=bigquery.DEFAULT_RETRY.with_timeout(
                _SCHEMA_CHECK_TIMEOUT_SECONDS
            ),
            timeout=_SCHEMA_CHECK_TIMEOUT_SECONDS,
        )
    except Exception as exc:
        logger.warning(
            "Could not read schema for %s (%s); falling back to CloudOpsFetcher.",
            table_ref,
            type(exc).__name__,
        )
        return False
    finally:
        if client is not None:
            client.close()
    columns = getattr(bq_table, "schema", None)
    if not isinstance(columns, Sequence) or not all(
        isinstance(field, bigquery.SchemaField) for field in columns
    ):
        return True
    mismatches = telemetry_schema.list_schema_mismatches(
        columns,
        telemetry_schema.load_required_schema(CloudOpsAtifFetcher.SCHEMA_FILE),
    )
    if mismatches:
        logger.info(
            "Table %s does not match ATIF span schema (%s); using CloudOpsFetcher.",
            table_ref,
            ", ".join(sorted(mismatches)),
        )
        return False
    return True


def should_use_cloud_ops_atif(state: ADKStateLike) -> bool:
    """Resolves whether a `cloud_ops` run ingests directly as ATIF.

    Combines the pure predicate `should_ingest_as_atif` with a one-time
    BigQuery metadata check cached on `state` so a narrower `_AllSpans` table
    (conforming only to `all_spans.schema.json`) falls back to
    `CloudOpsFetcher` instead of failing sweeps.

    Args:
        state: Workflow or preview state mapping.

    Returns:
        True when `cloud_ops` ingestion should use `CloudOpsAtifFetcher`.
    """
    if not should_ingest_as_atif(state):
        return False
    cached = state.get("cloud_ops_atif_schema_supported")
    if cached is None:
        cached = _has_cloud_ops_atif_schema(state)
        state["cloud_ops_atif_schema_supported"] = cached
    return bool(cached)


def _create_default_fetcher(ctx: Context) -> BaseFetcher:
    """Build the default telemetry fetcher for an investigation.

    Args:
        ctx: Workflow context supplying configuration state.

    Returns:
        The configured BaseFetcher instance.
    """
    return build_fetcher(ctx)


def build_fetcher(
    ctx: LaunchContext,
    *,
    recorder: TrajectoryRecorder | NullTrajectoryRecorder | None = None,
    job_timeout_ms: int = DEFAULT_JOB_TIMEOUT_MS,
    store_trajectory_files: bool = True,
) -> BaseFetcher:
    """Build the telemetry fetcher configured in `telemetry_ingestion_source`.

    Supports ``big_query`` (ADK analytics), ``cloud_ops`` (Cloud Trace linked
    dataset), ``cloud_logging`` (Cloud Logging GenAI export table), and
    ``atif_files`` (ATIF trajectory files under `atif_uri`), which reads no
    BigQuery table. Every fetcher uses ``data_sampling`` from state.

    Args:
        ctx: Workflow context supplying configuration state.
        recorder: Optional custom recorder for sampled trajectories. When
            omitted, instantiates a default recorder from context.
        job_timeout_ms: Server-side execution timeout in milliseconds for
            BigQuery query jobs.
        store_trajectory_files: Whether to store conversation files in the jobs
            store. Applies only when `state["store_trajectory_files"]` is also
            True. When either is False, top-level files become text
            placeholders, and files in tool results remain inline.

    Returns:
        The configured BaseFetcher instance.

    Raises:
        ValueError: If the ingestion source is unsupported, the telemetry
            dataset is not configured, or ``atif_files`` has no `atif_uri`.
    """
    state = ctx.state
    source = state.get("telemetry_ingestion_source", "big_query")
    if source not in (
        "big_query",
        "cloud_ops",
        "cloud_logging",
        AtifFetcher.TELEMETRY_SOURCE,
    ):
        raise ValueError(
            f"Unsupported telemetry_ingestion_source: {source!r}. "
            "Expected 'big_query', 'cloud_ops', or 'cloud_logging' for a "
            "BigQuery table, or 'atif_files' for ATIF trajectory files."
        )
    sampling_method = SamplingMethod(
        state.get("data_sampling") or DEFAULT_DATA_SAMPLING
    )
    if source == AtifFetcher.TELEMETRY_SOURCE:
        return _build_atif_fetcher(
            ctx,
            trajectory_recorder_factory(ctx) if recorder is None else recorder,
            store_trajectory_files=store_trajectory_files,
            sampling_method=sampling_method,
        )
    dataset = state.get("telemetry_dataset", "")
    if not dataset:
        raise ValueError(
            f"telemetry_ingestion_source {source!r} requires "
            "telemetry_dataset to be set; set it with `agents-cli aqua attach "
            "--telemetry-dataset`."
        )
    table = state.get("telemetry_table", "")
    location = state.get("telemetry_location", "us-central1")
    # Empty or absent means the telemetry is in AQuA's own project.
    observed_project_id = state.get("observed_project_id") or ""
    # Fetchers default to random sampling across the time window when selector_sql is empty.
    selector_sql = state.get("selector_sql", "")
    selector_ai_model = state.get("selector_ai_model", "")
    reporting_to = (
        trajectory_recorder_factory(ctx) if recorder is None else recorder
    )
    copy_attachments = store_trajectory_files and bool(
        state.get("store_trajectory_files", True)
    )
    trajectory_file_store = (
        _create_default_trajectory_file_store(ctx) if copy_attachments else None
    )
    if source == "big_query":
        return BigQueryFetcher(
            project_id=state["project_id"],
            dataset=dataset,
            table=table,
            location=location,
            observed_project_id=observed_project_id,
            memory_guard=_build_memory_guard(ctx),
            recorder=reporting_to,
            trajectory_file_store=trajectory_file_store,
            selector_sql=selector_sql,
            selector_ai_model=selector_ai_model,
            job_timeout_ms=job_timeout_ms,
            sampling_method=sampling_method,
        )
    if source == "cloud_ops":
        if should_use_cloud_ops_atif(state):
            return CloudOpsAtifFetcher(
                project_id=state["project_id"],
                dataset=dataset,
                table=table,
                location=location,
                observed_project_id=observed_project_id,
                gcs_reader=_build_gcs_reader(),
                memory_guard=_build_memory_guard(ctx),
                recorder=reporting_to,
                trajectory_file_store=trajectory_file_store,
                selector_sql=selector_sql,
                selector_ai_model=selector_ai_model,
                job_timeout_ms=job_timeout_ms,
                sampling_method=sampling_method,
                copy_attachments=copy_attachments,
            )
        return CloudOpsFetcher(
            project_id=state["project_id"],
            dataset=dataset,
            table=table,
            location=location,
            observed_project_id=observed_project_id,
            gcs_reader=_build_gcs_reader(),
            memory_guard=_build_memory_guard(ctx),
            recorder=reporting_to,
            trajectory_file_store=trajectory_file_store,
            selector_sql=selector_sql,
            selector_ai_model=selector_ai_model,
            job_timeout_ms=job_timeout_ms,
            sampling_method=sampling_method,
        )
    return CloudLoggingFetcher(
        project_id=state["project_id"],
        dataset=dataset,
        table=table,
        location=location,
        observed_project_id=observed_project_id,
        gcs_reader=_build_gcs_reader(),
        memory_guard=_build_memory_guard(ctx),
        recorder=reporting_to,
        trajectory_file_store=trajectory_file_store,
        selector_sql=selector_sql,
        selector_ai_model=selector_ai_model,
        job_timeout_ms=job_timeout_ms,
        sampling_method=sampling_method,
    )


def _build_atif_fetcher(
    ctx: LaunchContext,
    recorder: TrajectoryRecorder | NullTrajectoryRecorder,
    *,
    store_trajectory_files: bool,
    sampling_method: SamplingMethod,
) -> AtifFetcher:
    """Builds an `AtifFetcher` for ATIF trajectory files under `atif_uri`.

    Args:
        ctx: Workflow context supplying configuration state.
        recorder: Recorder that receives each attempted document.
        store_trajectory_files: Whether to copy attachments to the jobs store
            (also requires `state["store_trajectory_files"]` to be true).
        sampling_method: How the source picks trajectories in the window.

    Returns:
        An `AtifFetcher` backed by an `AtifFileSource`.

    Raises:
        ValueError: If `atif_uri` is empty, or `atif_uri` or `atif_glob` is
            invalid.
    """
    state = ctx.state
    atif_uri = state.get("atif_uri", "")
    if not atif_uri:
        raise ValueError(
            "telemetry_ingestion_source 'atif_files' requires atif_uri to be "
            "set to a gs:// prefix or, in a standalone run, a local directory."
        )
    if isinstance(parse_atif_uri(atif_uri), LocalPath) and not state.get(
        "standalone"
    ):
        raise ValueError(
            f"atif_uri {atif_uri!r} is a local directory, which only a "
            "standalone AQuA on the machine holding it can read. Copy the "
            "files under a gs:// prefix, or run AQuA standalone."
        )
    source = AtifFileSource(
        atif_uri,
        atif_glob=state.get("atif_glob") or None,
        sampling_method=sampling_method,
    )
    copy_attachments = store_trajectory_files and bool(
        state.get("store_trajectory_files", True)
    )
    trajectory_file_store = (
        _create_default_trajectory_file_store(ctx) if copy_attachments else None
    )
    return AtifFetcher(
        source,
        trajectory_file_store=trajectory_file_store,
        investigation_id=state.get("investigation_id", ""),
        memory_guard=_build_memory_guard(ctx),
        recorder=recorder,
        selector_sql=state.get("selector_sql", ""),
        copy_attachments=copy_attachments,
    )


def _create_default_evaluator(ctx: Context) -> AgentPlatformEvalService:
    """Build an `AgentPlatformEvalService` from the workflow context.

    Args:
        ctx: Workflow context supplying project and location.

    Returns:
        Configured AgentPlatformEvalService instance.
    """
    state = ctx.state
    return AgentPlatformEvalService(
        project_id=state["project_id"],
        location=state.get("location", "us-central1"),
    )


def _resolve_reviewer_file_store(
    ctx: LaunchContext,
) -> TrajectoryFileStore | None:
    """Resolve the file store the session reviewer reads stored files from.

    Args:
        ctx: Launch context containing workflow state.

    Returns:
        The agent's `TrajectoryFileStore`, or None when the state turns file
        storage off or names no agent.
    """
    if not ctx.state.get("store_trajectory_files", True):
        return None
    # Check the state first: building the store resolves the jobs store, which
    # an offline run does not bind.
    return _create_default_trajectory_file_store(ctx)


def _create_default_session_reviewer(ctx: Context) -> SessionReviewFn:
    """Build the session reviewer the review node runs for every session.

    Serves as the review producer counterpart to `evaluator_factory`, so test
    fakes can replace the reviewer during graph execution.

    Args:
        ctx: Workflow context.

    Returns:
        `agentic_reviewer.extract_findings` bound to one Gemini client, which
        the node's concurrent session reviews share. Each review runs its own
        event loop, and genai's aiohttp transport opens one session per loop.
        Claude review models ignore the client.

        When the state names the observed agent, the reviewer is also bound to
        that agent's trajectory file store and to one client for
        `config.attachment_model`, so it can ask about the stored files of a
        session. Without an agent key, or when the state turns file storage
        off, it gets neither and has no `ask_about_file` tool.
    """
    reviewer = functools.partial(
        agentic_reviewer.extract_findings,
        client=agentic_reviewer.create_client(),
    )
    file_store = _resolve_reviewer_file_store(ctx)
    if file_store is None:
        return reviewer
    return functools.partial(
        reviewer,
        trajectory_file_store=file_store,
        attachment_client=agentic_reviewer.create_client(
            location=config_module.config.attachment_model.location
        ),
    )


def _load_default_goal(ctx: Context) -> goal_doc.InvestigationGoal:
    """Loads the developer's goal for the investigation's agent from the goal store.

    Args:
        ctx: Workflow context.

    Returns:
        The goal the session review uses. Never raises: a goal that cannot be
        read gives no goal.
    """
    try:
        store = goal_doc.goal_store_factory(
            config_module.extract_agent_key(ctx.state)
        )
    except Exception:
        # Read as the default agent's or not, the goal could be the wrong one.
        logger.exception(
            "goal: could not tell whether the run's agent is the default "
            "agent; reviewing without a goal."
        )
        return goal_doc.InvestigationGoal(source="unreadable")
    return store.load_investigation_goal()


def _create_default_model_call(ctx: Context) -> Callable[[str], str]:
    """Build the clustering LLM call callable (`prompt -> raw JSON`).

    Args:
        ctx: Workflow context.

    Returns:
        Callable taking prompt string and returning raw model response JSON string.
    """
    return clustering.call_clustering_model


def _create_default_merge_call(ctx: Context) -> Callable[[str], str]:
    """Build the candidate-merging LLM call callable.

    Separate from the clustering call because it answers a different schema; a
    seam of its own so a test can fake it without reaching the network.

    Args:
        ctx: Workflow context.

    Returns:
        Callable taking prompt string and returning raw model response JSON string.
    """
    return merge.call_merge_model


def _create_default_match_call(ctx: Context) -> Callable[[str], str]:
    """Build the recurrence-matching LLM call callable.

    Its own seam, like the merging and verification calls. It answers a schema
    of its own on a model of its own, so a test fakes it without a network.

    Args:
        ctx: Workflow context.

    Returns:
        Callable taking prompt string and returning raw model response JSON string.
    """
    return matching.call_all_match_model


def _create_default_verification_call(ctx: Context) -> Callable[[str], str]:
    """Build the cluster-verification LLM call callable.

    Its own seam, like the merging call: the pass answers a third schema and
    runs on a model of its own, so a test fakes it without reaching the network.

    Args:
        ctx: Workflow context.

    Returns:
        Callable taking prompt string and returning raw model response JSON string.
    """
    return verification.call_verification_model


def _create_default_correlation_call(
    ctx: Context,
) -> correlation_loop.ModelCall:
    """Build the model call the correlation loop runs each turn on.

    A seam of its own because the call carries its own system instruction and
    response schema, so a test scripts its answers without a network.

    Args:
        ctx: Workflow context.

    Returns:
        `correlation_loop.create_model_call`, bound to one client.
    """
    return correlation_loop.create_model_call()


def _create_default_embedding_call(ctx: Context) -> embeddings.EmbedCall:
    """Build the embedding request the loop embeds findings and labels with.

    Args:
        ctx: Workflow context.

    Returns:
        `embeddings.create_embed_call`, bound to one client.
    """
    return embeddings.create_embed_call()


def add_ingestion_counts(state: ADKStateLike, fetcher: BaseFetcher) -> None:
    """Adds fetcher ingestion tallies into workflow investigation counters.

    Args:
        state: Workflow state dictionary.
        fetcher: Telemetry fetcher providing ingestion counters.
    """
    counts = fetcher.counts
    add_counts(
        state,
        trajectories_scanned=counts.scanned,
        trajectories_ingested=counts.ingested,
        trajectories_ingested_partial=counts.partial,
        trajectories_ingested_failed=counts.failed,
        trajectories_unread=counts.unread,
    )


def refuse_unvalidated_selector(
    fetcher: BaseFetcher,
    *,
    node_name: str,
    agent_name: str,
    start: dt.datetime,
    end: dt.datetime,
    limit: int,
) -> None:
    """Validates selector SQL before query execution.

    Durable investigations reconstruct state from database records across
    execution boundaries without prior validation proofs. Performing a dry run
    ensures agent-authored SQL cannot execute unauthorized queries under the
    engine service account's credentials. Investigations without a selector skip
    this check.

    Args:
        fetcher: Telemetry fetcher configured for the current investigation.
        node_name: Workflow node name for error reporting.
        agent_name: Watched agent name bound as `@agent_name`.
        start: Window start timestamp bound as `@window_start`.
        end: Window end timestamp bound as `@window_end`.
        limit: Sampling budget limit bound as `@limit`.

    Raises:
        selector.SelectorRefused: If the selector fails lexical or dry-run
            validation.
    """
    if not fetcher.has_selector:
        return
    rejection = fetcher.precheck_selector(
        agent_name, start, end, limit=limit
    ).rejection
    if rejection is None:
        return
    logger.error(
        "%s: refusing this run's selector (%s).",
        node_name,
        rejection.reason.value,
    )
    raise selector.SelectorRefused(rejection)


def count_scanned(
    fetcher: BaseFetcher,
    *,
    node_name: str,
    agent_name: str,
    metric_type: MetricType,
    start: dt.datetime,
    end: dt.datetime,
) -> int | None:
    """Count candidate traces in the window before budget sampling.

    Args:
        fetcher: Telemetry fetcher for the target source.
        node_name: Current node name for logging.
        agent_name: Target agent name.
        metric_type: Metric scope (single-turn or multi-turn).
        start: Window start timestamp.
        end: Window end timestamp.

    Returns:
        How many traces the window holds, or `None` when the count could not be
        taken. The two are different facts -- ``0`` says the window held
        nothing, `None` says nothing is known -- and a caller that reports an
        empty window must not report one it failed to measure.
    """
    try:
        return fetcher.count_scanned(agent_name, metric_type, start, end)
    except Exception as exc:
        logger.warning(
            "%s: could not count the traces in the window: %s", node_name, exc
        )
        return None


def count_by_agent(
    fetcher: BaseFetcher,
    *,
    node_name: str,
    metric_type: MetricType,
    start: dt.datetime,
    end: dt.datetime,
) -> dict[str, int] | None:
    """Count the traces in the window per agent name, for an error message.

    Args:
        fetcher: Telemetry fetcher for the target source.
        node_name: Current node name for logging.
        metric_type: Metric scope (single-turn or multi-turn).
        start: Window start timestamp.
        end: Window end timestamp.

    Returns:
        Trace counts keyed by agent name, or `None` when they could not be
        taken. The caller is already reporting a failure, and this only adds
        detail to it, so a failed count must not replace that failure.
    """
    try:
        return fetcher.count_by_agent(metric_type, start, end)
    except Exception as exc:
        logger.warning(
            "%s: could not count the traces per agent: %s", node_name, exc
        )
        return None


fetcher_factory: Callable[[Context], BaseFetcher] = _create_default_fetcher
evaluator_factory: Callable[[Context], AgentPlatformEvalService] = (
    _create_default_evaluator
)
session_reviewer_factory: Callable[[Context], SessionReviewFn] = (
    _create_default_session_reviewer
)
goal_loader: Callable[[Context], goal_doc.InvestigationGoal] = (
    _load_default_goal
)
model_call_factory: Callable[[Context], Callable[[str], str]] = (
    _create_default_model_call
)
merge_call_factory: Callable[[Context], Callable[[str], str]] = (
    _create_default_merge_call
)
match_call_factory: Callable[[Context], Callable[[str], str]] = (
    _create_default_match_call
)
verification_call_factory: Callable[[Context], Callable[[str], str]] = (
    _create_default_verification_call
)
correlation_call_factory: Callable[[Context], correlation_loop.ModelCall] = (
    _create_default_correlation_call
)
embedding_call_factory: Callable[[Context], embeddings.EmbedCall] = (
    _create_default_embedding_call
)
insight_store_factory: Callable[[Context], InsightWriter] = (
    providers.build_unbound_provider("insight_store_factory")
)
trajectory_recorder_factory: Callable[[LaunchContext], TrajectoryRecorder] = (
    providers.build_unbound_provider("trajectory_recorder_factory")
)
feedback_source_reader_factory: Callable[
    [LaunchContext], FeedbackSourceReader
] = providers.build_unbound_provider("feedback_source_reader_factory")
feedback_snapshot_store_factory: Callable[
    [LaunchContext], FeedbackSnapshotWriter
] = providers.build_unbound_provider("feedback_snapshot_store_factory")


def _create_default_metric_library(ctx: Context) -> tuple[MetricLibrary, str]:
    """Load the investigation's agent's metric library, returning `(library, warning)`.

    Read errors return a markdown warning instead of raising. Because the
    window only advances on completion, raising would wedge future sweeps on
    user upload errors.

    Args:
        ctx: Workflow context, whose state names the investigation's agent.

    Returns:
        Tuple of (loaded `MetricLibrary`, markdown warning string if errors occurred).
    """
    store = objects.metrics_store_factory()
    if store is None:
        return MetricLibrary(), ""
    agent_key = config_module.extract_agent_key(ctx.state)
    try:
        library = publishing.load_published_library(store, agent_key)
        # Report load failures in warning text so surviving metrics proceed without appearing
        # as a complete library execution.
        if library.failures:
            named = ", ".join(
                f"`{name}` ({why})" for name, why in library.failures
            )
            return library, (
                f" **{len(library.failures)} metric(s) did not load** and scored "
                f"nothing: {named}."
            )
        return library, ""
    # Catch SystemExit to isolate scripts calling sys.exit or argparse at module import scope.
    except (Exception, SystemExit) as exc:
        # Either the agent's own library or the instance's it inherits may be
        # the one that failed, so the warning names the agent.
        logger.exception(
            "Could not read the metric library of %s from %s.",
            agent_key or "the instance",
            store.uri(""),
        )
        return MetricLibrary(), (
            f" **The metric library of `{agent_key or 'the instance'}` could "
            f"not be read** ({type(exc).__name__}); no session was scored."
        )


metric_library_factory: Callable[[Context], tuple[MetricLibrary, str]] = (
    _create_default_metric_library
)
