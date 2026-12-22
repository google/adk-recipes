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

"""Process-wide configuration loaded once at startup.

All AQA runtime parameters live here. The module exports a single frozen
`config` object that the rest of the codebase imports, loaded from the
environment (set by Terraform at deploy time, or by the developer for local
runs).

A field belongs either to AQuA's own deployment or to the agent being observed;
the latter are also named by `ObservedAgentConfig`, and a test fails until a new
field lands on one side. Only AQuA's own fields come from the environment. An
observed agent's fields keep their defaults here, and `effective_config` layers
on the ones `agents-cli aqua attach` stored for the agent a request is about.
"""

from __future__ import annotations

import dataclasses
import functools
import logging
import os
from collections.abc import Collection
from dataclasses import dataclass, field
from typing import Any

from ambient_quality_agent.tools.evaluation.models import (
    MULTI_TURN_METRICS,
    SINGLE_TURN_METRICS,
)
from ambient_quality_agent.tools.feedback.store import parse_feedback_table_ref
from ambient_quality_agent.tools.ingestion.selector import ATIF_FILES_SOURCE
from ambient_quality_shared.atif_uri import LocalPath, parse_atif_uri
from ambient_quality_shared.telemetry import (
    ALLOWED_TELEMETRY_INGESTION_SOURCES,
)

logger = logging.getLogger(__name__)

# Allowed values / limits. These are deploy-time constraints: config is
# loaded once at process startup (see `config` at the bottom of this
# module) and stays fixed until the agent is redeployed.
ALLOWED_STORAGE_BACKENDS = frozenset({"bigquery", "cloudsql"})
"""Supported storage backends: BigQuery (the default) or Cloud SQL for
PostgreSQL (``cloudsql``)."""

ALLOWED_QUALITY_ANALYSIS_MODES = frozenset({"session_review", "eval_service"})
"""Supported quality analysis modes: LLM review of each session
(``session_review``) or eval metrics in Gemini platform (``eval_service``).

Code metrics are not a mode. Publishing one to `metrics_gcs_bucket` adds it to
the session-review sweep, and publishing none leaves that sweep unchanged."""

DEFAULT_QUALITY_ANALYSIS_MODE = "session_review"
"""Default quality analysis mode."""

ALLOWED_DATA_SAMPLING = frozenset({"weighted", "uniform"})
"""How an investigation picks the trajectories it reviews: ``weighted`` picks
those with risk signals more often and records each one's chance of being
picked, ``uniform`` gives every trajectory the same chance. The values of
`tools.ingestion.sampling.SamplingMethod`."""

DEFAULT_DATA_SAMPLING = "weighted"
"""Default `data_sampling`."""

DEFAULT_BQ_LOGGING_TABLE = "gen_ai_client_inference_operation_details"
"""Default table name for the Cloud Logging GenAI export sink (the
``gen_ai.client.inference.operation.details`` log routed to BigQuery)."""

DEFAULT_TELEMETRY_DATASETS = {
    "big_query": "agent_analytics",
    "cloud_ops": "",
    "cloud_logging": "",
    "atif_files": "",
}
"""Default `telemetry_dataset` per source."""

DEFAULT_TELEMETRY_TABLES = {
    "big_query": "agent_events",
    "cloud_ops": "_AllSpans",
    "cloud_logging": DEFAULT_BQ_LOGGING_TABLE,
    "atif_files": "",
}
"""Default `telemetry_table` per source."""

MAX_DATA_EVALUATION_CAP = 1000
"""Upper bound (and default) for `data_evaluation_cap`."""

MAX_DATA_LOOKBACK_WINDOW = 36500
"""Upper bound for `data_lookback_window`, in days (100 years). Prevents
`datetime` overflow when computing the window start while covering any
historical telemetry."""

DEFAULT_AGENT_REVISION_TRIGGER_DELAY_SECONDS = 900
"""Default wait after an observed-agent update before investigating, so the
new revision's traces have time to accumulate."""

DEFAULT_BIGQUERY_LOCATION = "us-central1"
"""Fallback BigQuery location used when the agent's region is not
available from the environment (e.g. local runs)."""

DEFAULT_LLM_LOCATION = "global"
"""Default serving location for LLM roles, independent of
``GOOGLE_CLOUD_LOCATION``."""

DEFAULT_ENGINE_LOCATION = "us-central1"
"""Fallback region for the agent's own engine. An engine is regional and its
query-job API answers 501 outside a region, so ``global`` is never usable
here."""

DEFAULT_BASE_MODEL = "gemini-3.8-flash"
"""Default model for the orchestrator and the dashboard chat agent."""

DEFAULT_INSIGHTS_MODEL = "gemini-3.1-pro-preview"
"""Default model for clustering findings."""

DEFAULT_INSIGHTS_MATCH_MODEL = "gemini-4-argon"
"""Default model for the same-issue judge in insight matching. One call reads
every candidate beside up to `matching.MATCH_WINDOW` existing labels, which
needs a model that keeps thousands of options apart."""

DEFAULT_VERIFICATION_MODEL = "gemini-3.7-flash"
"""Default model for the cluster verification pass. Held apart from
`DEFAULT_INSIGHTS_MODEL`, which clustering and candidate merging are tuned
against."""

DEFAULT_REVIEW_MODEL = "gemini-helium"
"""Default model for the session reviewer, validated with its HIGH thinking
level. Separate from `DEFAULT_INSIGHTS_MODEL` so each role can change
independently."""

DEFAULT_ATTACHMENT_MODEL = "gemini-helium"
"""Default model that answers the session reviewer's questions about one file
of the reviewed session, at LOW thinking level. Separate from
`DEFAULT_REVIEW_MODEL` so each role can change independently."""

DEFAULT_REVIEW_PRUNE_WATERMARK_TOKENS = 400_000
"""Default for `Config.review_prune_watermark_tokens`."""

DEFAULT_SELECTOR_AI_MODEL = "gemini-3.5-flash-lite"
"""Default model for the `AI.IF` predicate in conversation selectors. Uses a
lightweight model to optimize cost and latency across row scans."""

DEFAULT_INSIGHTS_CORRELATION_MODEL = "gemini-3.8-flash"
"""Default model for each call of the correlation loop. A call makes
one small decision, so a flash model keeps a sweep of many calls fast."""

CORRELATION_MODE_BATCH = "batch"
"""`Config.insights_correlation_mode` value for batch clustering, merging and
matching."""

CORRELATION_MODE_LOOP = "loop"
"""`Config.insights_correlation_mode` value for the correlation loop. The default."""

ALLOWED_CORRELATION_MODES = frozenset(
    {CORRELATION_MODE_LOOP, CORRELATION_MODE_BATCH}
)
"""Supported `Config.insights_correlation_mode` values. Anything else is
refused rather than mapped to one, since the two differ several times over in
cost."""


@dataclass(frozen=True)
class Model:
    """A Gemini model bound to its own serving location."""

    model: str = DEFAULT_BASE_MODEL
    location: str = DEFAULT_LLM_LOCATION


@dataclass(frozen=True)
class Config:
    """Resolved AQA configuration."""

    observed_agent_name: str
    """Name of the watched agent — matches `Agent(name=...)` in the
    observed agent's code. Empty in the environment's configuration;
    `effective_config` takes it from the attached agent a request is about."""

    project_id: str
    """Google Cloud project that hosts the watched agent. Set via
    the standard `GOOGLE_CLOUD_PROJECT` env var."""

    location: str
    """Google Cloud region for the evaluation client and the Agent Runtime agent
    (set via `GOOGLE_CLOUD_LOCATION`). Also the BigQuery-location fallback."""

    agent_key: str = ""
    """What the agent's attachment, triggers and AQuA's own rows are stored
    under: its key, `<project id>__<agent name>`
    (`ambient_quality_shared.agent_key`), or the bare agent name an agent in
    AQuA's own project keeps (`observed_agent_config.keys`).
    `observed_agent_name` stays the telemetry filter. Set by
    `effective_config`, never by the environment; empty when no agent is
    attached. Read it through `resolve_agent_key`."""

    base_model: Model = field(default_factory=Model)
    """Base model."""

    insights_model: Model = field(
        default_factory=lambda: Model(model=DEFAULT_INSIGHTS_MODEL)
    )
    """Model for clustering findings. Set via `AQA_INSIGHTS_MODEL` /
    `AQA_INSIGHTS_LOCATION`."""

    verification_model: Model = field(
        default_factory=lambda: Model(model=DEFAULT_VERIFICATION_MODEL)
    )
    """Cluster verification model. Set via `AQA_VERIFICATION_MODEL` /
    `AQA_VERIFICATION_LOCATION`."""

    insights_correlation_model: Model = field(
        default_factory=lambda: Model(model=DEFAULT_INSIGHTS_CORRELATION_MODEL)
    )
    """Model for each call of the correlation loop
    (`insights_correlation_mode`). Set via `AQA_INSIGHTS_CORRELATION_MODEL` /
    `AQA_INSIGHTS_CORRELATION_LOCATION`."""

    review_model: Model = field(
        default_factory=lambda: Model(model=DEFAULT_REVIEW_MODEL)
    )
    """Session reviewer model. Set via `AQA_REVIEW_MODEL` /
    `AQA_REVIEW_LOCATION`. Gemini models must support `thinking_level` (Gemini 3
    or later). Model names starting with ``claude-`` (e.g.,
    ``claude-opus-5-5`` at location ``global``) run Claude on Vertex AI in
    `project_id` with adaptive thinking."""

    attachment_model: Model = field(
        default_factory=lambda: Model(model=DEFAULT_ATTACHMENT_MODEL)
    )
    """Model that reads one file of the reviewed session (an image, a PDF, a
    text, an audio or a video file) for the session reviewer's `ask_about_file`
    tool.
    Set via `AQA_ATTACHMENT_MODEL` / `AQA_ATTACHMENT_LOCATION`. Also used when
    the reviewer runs on Claude, so it must be a Gemini model that supports
    `thinking_level`."""

    review_prune_watermark_tokens: int = DEFAULT_REVIEW_PRUNE_WATERMARK_TOKENS
    """Estimated next prompt size in tokens (the previous prompt plus the tool
    results added after the last model turn) above which the session reviewer
    stubs its oldest tool results until the estimate is at half this value.
    Applies to Gemini and Claude review models. Set via
    `AQA_REVIEW_PRUNE_WATERMARK_TOKENS`; must be positive."""

    insights_match_model: str = DEFAULT_INSIGHTS_MATCH_MODEL
    """Model name for the same-issue judge in insight matching. Serves from
    `DEFAULT_LLM_LOCATION`, so only the name is configurable, via
    `AQA_INSIGHTS_MATCH_MODEL`."""

    selector_ai_model: str = DEFAULT_SELECTOR_AI_MODEL
    """Model invoked by `AI.IF` in conversation selectors. Model calls execute
    under the query executor's credentials (`roles/aiplatform.user`). Set via
    `AQA_SELECTOR_AI_MODEL`."""

    aqa_dataset: str = "aqua_insights"
    """BigQuery dataset the agent owns for its own tables. Set via
    `AQA_DATASET`; its location is `aqa_dataset_location`."""

    aqa_dataset_location: str = DEFAULT_BIGQUERY_LOCATION
    """BigQuery location of `aqa_dataset`. Set via `AQA_DATASET_LOCATION`,
    resolved with the same region precedence as `telemetry_location`."""

    insights_auto_resolve_days: int = 14
    """Resolve an insight after this many days without a sighting; `0` disables
    auto-resolution. Set by `aqua attach`."""

    insights_verification_enabled: bool | None = None
    """Whether to check each candidate issue against its own traces before it
    becomes an insight -- one model call per candidate, and the sweep's most
    expensive step. ``None``, the default, means off, and is preserved as-is
    through every override and round trip so an explicit ``False`` or ``True``
    remains distinct from unset. Set by `aqua attach`."""

    insights_verification_enforced: bool | None = None
    """Whether a negative verdict withholds the candidate rather than being
    recorded against it. Applies only when `insights_verification_enabled` is
    true. ``None``, the default, means off, and is preserved as-is on the same
    terms as `insights_verification_enabled`. Set by `aqua attach`."""

    insights_correlation_mode: str = CORRELATION_MODE_LOOP
    """How `insight_correlation` turns findings into insights:
    `CORRELATION_MODE_LOOP` runs `correlation_loop`, which builds one
    cluster per model call and matches it to a stored insight in the same
    call, from embeddings (`embeddings.DEFAULT_EMBEDDING_MODEL`) of the
    findings and the stored labels; `CORRELATION_MODE_BATCH` clusters, merges
    and matches in batch calls. Any other value fails at load. Both run
    `insights_verification_enabled`'s verifier when it is on. Set via
    `AQA_INSIGHTS_CORRELATION_MODE`."""

    aqa_engine_id: str = ""
    """AQA's *own* reasoning-engine id, used to submit the durable self-query.
    Auto-injected by Agent Runtime via `GOOGLE_CLOUD_AGENT_ENGINE_ID`; empty
    when running locally."""

    jobs_gcs_bucket: str = ""
    """GCS bucket for durable long-running query job I/O. Set via
    `AQA_JOBS_GCS_BUCKET`."""

    source_gcs_bucket: str = ""
    """GCS bucket holding the observed agents' source snapshots, keyed by agent
    name and deployment revision. Set via `AQA_SOURCE_GCS_BUCKET`."""

    traces_gcs_bucket: str = ""
    """GCS bucket AQA writes its own OTLP spans to. Set via
    `AQA_TRACES_GCS_BUCKET`, defaulting to `jobs_gcs_bucket` to avoid engine
    recreation."""

    content_capture_mode: str = ""
    """OpenTelemetry GenAI content capture mode from
    `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` (resolves to
    `NO_CONTENT` when unset).

    Reported in config metadata so tools like `dump-traces` can determine
    whether exported spans contain conversation turns. AQuA does not evaluate
    this setting directly; it is consumed by OpenTelemetry instrumentation."""

    quality_analysis_mode: str = DEFAULT_QUALITY_ANALYSIS_MODE
    """Quality analysis strategy: ``session_review`` reviews each session with
    an LLM agent that reads a shortened copy of the session and queries the
    full session with a tool, and ``eval_service`` scores it against eval
    metrics in Gemini platform. Set by `aqua attach`."""

    metrics_gcs_bucket: str = ""
    """GCS bucket holding the code-metric library. Set via
    `AQA_METRICS_GCS_BUCKET`.

    Each published metric joins the session-review sweep. An unset bucket, or
    one holding no metric, leaves that sweep running on its own.

    Bucket contents execute in-process with the agent's credentials.
    Write access is equivalent to deploying AQuA."""

    telemetry_ingestion_source: str = "big_query"
    """Where to pull telemetry from (``big_query``, ``cloud_ops``,
    ``cloud_logging`` or ``atif_files``). Set by `aqua attach`."""

    observed_project_id: str = ""
    """Project the observed agent runs in: on Agent Runtime, Cloud Run or GKE.
    It owns `telemetry_dataset` and, for ``cloud_ops``, the logs message
    content is read from, and `aqua attach` puts the audit sink on the
    agent's updates there. Empty means `project_id`. Set by `aqua attach` only;
    read it through `resolve_observed_project_id`.

    Ingestion jobs still run in `project_id`, on AQuA's own quota and
    credentials: BigQuery reads a table in another project, but only in the
    job's location, which is `telemetry_location`."""

    telemetry_dataset: str = DEFAULT_TELEMETRY_DATASETS["big_query"]
    """BigQuery dataset holding the telemetry `telemetry_ingestion_source`
    reads. Set by `aqua attach`; defaults per source from
    `DEFAULT_TELEMETRY_DATASETS`."""

    telemetry_table: str = DEFAULT_TELEMETRY_TABLES["big_query"]
    """BigQuery table or view within `telemetry_dataset`. Set by `aqua attach`;
    defaults per source from `DEFAULT_TELEMETRY_TABLES`."""

    telemetry_location: str = DEFAULT_BIGQUERY_LOCATION
    """BigQuery location of `telemetry_dataset`, and the location ingestion
    jobs run in (e.g. ``"us-central1"``). Set by `aqua attach`."""

    atif_uri: str = ""
    """Where ``atif_files`` reads ATIF trajectory files: ``gs://<bucket>[/<prefix>]``,
    or a local directory in a standalone run. One prefix holds one agent's
    trajectories."""

    atif_glob: str = ""
    """Glob over paths relative to `atif_uri` that selects root trajectory
    files; empty uses the default rule."""

    feedback_table: str = ""
    """Fully-qualified ``project.dataset.table`` BigQuery table or view holding
    canonical `trajectory_feedback` rows for the observed agent; empty disables
    feedback ingestion. Set by `aqua attach`."""

    feedback_location: str = ""
    """BigQuery location of `feedback_table`, which may differ from
    `telemetry_location`. Empty means `aqa_dataset_location`. Set by
    `aqua attach`."""
    data_evaluation_cap: int = 1000
    """Maximum number of trajectories to sample in a single investigation.
    Set by `aqua attach`."""

    data_sampling: str = DEFAULT_DATA_SAMPLING
    """How investigations pick their trajectories, one of
    `ALLOWED_DATA_SAMPLING`. A custom investigation can choose its own. Set by
    `aqua attach`."""

    multi_turn_metrics: list[str] = field(
        default_factory=lambda: [
            "task_success",
            "tool_use_quality",
            "trajectory_quality",
        ]
    )
    """Metrics evaluated over a multi-turn conversation. Set by
    `aqua attach`."""

    single_turn_metrics: list[str] = field(default_factory=list)
    """Metrics evaluated over a single turn (none by default). Set by
    `aqua attach`."""

    data_lookback_window: int = 7
    """How many days of telemetry to consider. Set by `aqua attach`."""

    investigation_selector_sql: str = ""
    """The selector investigations without a selector or focus of their own
    run with, in place of the random sample: scheduled, update-triggered and
    manual ones. Empty means the random sample. Set by `aqua attach`; each
    sweep prechecks it before its queries run, as it does a custom
    investigation's."""

    sync_investigation: bool = False
    """Whether to run the investigation synchronously inline (for local dev).
    Set via `AQA_SYNC_INVESTIGATION`, and implied by `standalone`."""

    storage_backend: str = "bigquery"
    """Where AQuA keeps its application state (investigations, insights,
    trajectories). ``bigquery`` (the default) or ``cloudsql``. Set via
    ``AQA_STORAGE_BACKEND``."""

    cloudsql_instance: str = ""
    """Cloud SQL instance connection name (``project:region:instance``),
    read by the Cloud SQL Connector. Set via ``AQA_CLOUDSQL_INSTANCE``.
    Required when ``storage_backend`` is ``cloudsql`` unless ``database_url``
    is set; ignored otherwise."""

    cloudsql_database: str = ""
    """Cloud SQL database name. Set via ``AQA_CLOUDSQL_DATABASE``.
    Used when ``storage_backend`` is ``cloudsql``; ignored otherwise."""

    cloudsql_user: str = ""
    """Cloud SQL IAM database username (``<sa>@<project>.iam``). Set via
    ``AQA_CLOUDSQL_USER``. Optional: when empty, the connector resolves the
    running service account email from Application Default Credentials and
    strips the ``.gserviceaccount.com`` suffix."""

    database_url: str = ""
    """Direct PostgreSQL SQLAlchemy URL (``postgresql+pg8000://...``) for
    local development and CI, bypassing the Cloud SQL Connector. Set via
    ``AQA_DATABASE_URL``."""

    standalone: bool = False
    """Whether AQA runs on its own: no dataset, no engine, no scheduler. Set via
    `AQA_STANDALONE`.

    Storage becomes one in-process `standalone.InMemoryStore` in place of the
    dataset, and files under `.aqua/job/` in place of the jobs bucket, which
    `backends.configure_providers` binds to every provider. Telemetry and the
    model calls are unchanged: the observed agent is deployed and exporting
    either way, and clustering, merging and verification still reach Gemini platform.
    The constraint is no stored state in a Cloud project, not no cloud.

    Named `standalone` rather than `local`, because "local" already means the
    dashboard on your laptop against a deployed engine, which needs a finished
    `terraform apply`.
    """

    pending_investigation_lease_minutes: int = 0
    """How long an investigation may sit `pending` before the next submission fails it.
    Off by default; 30 is the value to set, matching the dashboard's
    `STALE_AFTER_MS` and leaving a job still queued alone. Set via
    `AQA_PENDING_RUN_LEASE_MINUTES`."""

    agent_revision_trigger_delay_seconds: int = (
        DEFAULT_AGENT_REVISION_TRIGGER_DELAY_SECONDS
    )
    """Seconds to wait after an observed-agent update before investigating
    (0 = investigate immediately). The delay lets traces for the new revision
    accumulate before the investigation runs. Set by `aqua attach`."""

    delay_task_queue: str = ""
    """Full Cloud Tasks queue path
    (`projects/{p}/locations/{loc}/queues/{q}`) the update path enqueues the
    delayed trigger task into. Set via `AQA_DELAY_TASK_QUEUE`."""

    ambient_caller_sa: str = ""
    """Service-account email whose OAuth token the delayed Cloud Task presents
    when it POSTs to the engine's trigger route. Set via
    `AQA_AMBIENT_CALLER_SA`."""

    store_trajectory_files: bool = True
    """Whether ingestion copies files from sampled conversations (images, PDFs,
    audio) into the jobs bucket and links them from the stored conversation.
    Because end users sent these files to the observed agent, they can hold
    personal data. When False, top-level files become text placeholders, and
    files in tool results remain inline. Set via `AQA_STORE_TRAJECTORY_FILES`
    (see `_parse_bool`)."""

    ambient_topic: str = ""
    """Pub/Sub topic (`projects/{p}/topics/{t}`) an attached agent's update
    sink publishes to. Reported to `aqua attach`, which wires the agent's
    update trigger to it; empty in a local run. Set via `AQA_AMBIENT_TOPIC`."""

    def _apply_standalone_overrides(self) -> None:
        """Make the rest of the configuration agree with `standalone`.

        Corrections, not defaults. A stray environment variable must not leave a
        standalone run half-deployed:

        - **The sweep runs inline.** There is no Agent Runtime to submit to.
        - **The delayed update path is off.** It needs a queue, a caller service
          account and an engine id. Without all three it logs a warning and
          no-ops on every investigation.
        - **AQuA's own buckets are off.** Standalone writes nothing to a Cloud
          project. Without them, chat transcripts stay in memory and AQuA's
          spans are not exported. The goal, the memories and the attached
          agent's configuration are files under `.aqua/job/` instead, and the
          code-metric library is under `.aqua/metrics/`.

        Anything overridden is logged by name. Nothing here raises: a standalone
        run is what somebody asked for, and it should start.
        """
        if not self.sync_investigation:
            object.__setattr__(self, "sync_investigation", True)
        ignored = {
            "delay_task_queue": "there is no engine for the delayed update path",
            "ambient_caller_sa": "there is no engine for the delayed update path",
            "jobs_gcs_bucket": "standalone writes nothing to a Cloud project",
            "traces_gcs_bucket": "standalone writes nothing to a Cloud project",
            "metrics_gcs_bucket": "the metric library is kept under .aqua/metrics/",
        }
        for name, reason in ignored.items():
            if getattr(self, name):
                _log_ignored_setting(name, reason)
                object.__setattr__(self, name, "")

    def _validate_atif_files(self) -> None:
        """Check the settings an ``atif_files`` source cannot run without.

        Checked here, so they hold for a configuration rebuilt at run time as
        well as for one `aqua attach` is about to store:

        1. `atif_uri` is set, to a well-formed ``gs://`` prefix or a local
           path (`parse_atif_uri`).
        2. Sessions are scored by ``session_review``: ``eval_service`` scores
           evaluation cases, which ATIF documents are not converted to.
        3. Cluster verification is off: its prompt reads AgentData turns.
        4. An `atif_uri` that is not ``gs://`` names a local directory, which
           only a standalone run, on the machine holding it, can read.

        Raises:
            ValueError: If any rule is broken.
        """
        source = f"telemetry_ingestion_source {ATIF_FILES_SOURCE!r}"
        if not self.atif_uri:
            raise ValueError(
                f"{source} requires atif_uri: a gs:// prefix or, in a "
                "standalone run, a local directory. Set it with --atif-uri."
            )
        parsed = parse_atif_uri(self.atif_uri)
        if self.quality_analysis_mode != "session_review":
            raise ValueError(
                f"{source} requires quality_analysis_mode 'session_review', got "
                f"{self.quality_analysis_mode!r}: eval_service scores "
                "evaluation cases, which ATIF trajectories are not converted "
                "to. Set --quality-analysis-mode session_review."
            )
        if self.insights_verification_enabled:
            raise ValueError(
                f"{source} refuses insights_verification_enabled: cluster "
                "verification reads AgentData turns, not ATIF steps. Turn it "
                "off with --no-verification."
            )
        if isinstance(parsed, LocalPath) and not self.standalone:
            raise ValueError(
                f"atif_uri {self.atif_uri!r} is a local directory, which only "
                "a standalone AQuA on the machine holding it can read. Copy the "
                "files under a gs:// prefix, or run AQuA standalone."
            )

    def __post_init__(self) -> None:
        """Validate and normalize fields.

        Invalid enum-like values, a non-positive review prune watermark,
        broken ambient wiring and an ``atif_files`` source without what it
        needs (`_validate_atif_files`) raise; out-of-range non-ambient numbers
        are clamped and unknown metrics dropped (logged). The dataclass is
        frozen, so normalized values are written back via
        `object.__setattr__`.
        """
        # Coerce plain dicts back into `Model` for asdict()/JSON round-trips
        # (`effective_config.load` and the durable-investigation boundary rebuild
        # Config via `Config(**dataclasses.asdict(config))`, where nested Models
        # have been flattened to dicts).
        for model_field in (
            "base_model",
            "insights_model",
            "verification_model",
            "insights_correlation_model",
            "review_model",
            "attachment_model",
        ):
            value = getattr(self, model_field)
            if isinstance(value, dict):
                object.__setattr__(self, model_field, Model(**value))

        # Deferred import so reviewer modules can import classes and constants
        # from `config` at top level without a circular import.
        from ambient_quality_agent.tools.review.agentic_reviewer.agent import (
            CLAUDE_MODEL_PREFIX,
        )

        if self.attachment_model.model.startswith(CLAUDE_MODEL_PREFIX):
            raise ValueError(
                "attachment_model (AQA_ATTACHMENT_MODEL) must be a Gemini "
                f"model, got {self.attachment_model.model!r}."
            )

        if (
            self.telemetry_ingestion_source
            not in ALLOWED_TELEMETRY_INGESTION_SOURCES
        ):
            allowed = ", ".join(sorted(ALLOWED_TELEMETRY_INGESTION_SOURCES))
            raise ValueError(
                "telemetry_ingestion_source must be one of "
                f"{{{allowed}}}, got {self.telemetry_ingestion_source!r}."
            )

        if self.quality_analysis_mode not in ALLOWED_QUALITY_ANALYSIS_MODES:
            allowed = ", ".join(sorted(ALLOWED_QUALITY_ANALYSIS_MODES))
            raise ValueError(
                "quality_analysis_mode must be one of "
                f"{{{allowed}}}, got {self.quality_analysis_mode!r}."
            )

        if self.storage_backend not in ALLOWED_STORAGE_BACKENDS:
            allowed = ", ".join(sorted(ALLOWED_STORAGE_BACKENDS))
            raise ValueError(
                "storage_backend (AQA_STORAGE_BACKEND) must be one of "
                f"{{{allowed}}}, got {self.storage_backend!r}."
            )

        if (
            self.storage_backend == "cloudsql"
            and not self.cloudsql_instance
            and not self.database_url
        ):
            raise ValueError(
                "storage_backend is 'cloudsql' but neither "
                "AQA_CLOUDSQL_INSTANCE nor AQA_DATABASE_URL is set. Set "
                "AQA_CLOUDSQL_INSTANCE (project:region:instance) for deployed "
                "mode or AQA_DATABASE_URL for local development and CI."
            )

        if self.data_sampling not in ALLOWED_DATA_SAMPLING:
            allowed = ", ".join(sorted(ALLOWED_DATA_SAMPLING))
            raise ValueError(
                f"data_sampling must be one of {{{allowed}}}, got "
                f"{self.data_sampling!r}."
            )

        if self.feedback_table:
            parse_feedback_table_ref(self.feedback_table)
            if self.quality_analysis_mode != "session_review":
                raise ValueError(
                    "feedback_table requires quality_analysis_mode "
                    "'session_review', got "
                    f"{self.quality_analysis_mode!r}."
                )
        object.__setattr__(
            self,
            "insights_correlation_mode",
            self.insights_correlation_mode.strip().lower(),
        )
        if self.insights_correlation_mode not in ALLOWED_CORRELATION_MODES:
            allowed = ", ".join(sorted(ALLOWED_CORRELATION_MODES))
            raise ValueError(
                "insights_correlation_mode (AQA_INSIGHTS_CORRELATION_MODE) "
                f"must be one of {{{allowed}}}, got "
                f"{self.insights_correlation_mode!r}."
            )

        object.__setattr__(
            self,
            "data_evaluation_cap",
            _clamp(
                "data_evaluation_cap",
                self.data_evaluation_cap,
                MAX_DATA_EVALUATION_CAP,
            ),
        )
        object.__setattr__(
            self,
            "data_lookback_window",
            _clamp(
                "data_lookback_window",
                self.data_lookback_window,
                MAX_DATA_LOOKBACK_WINDOW,
            ),
        )
        if self.review_prune_watermark_tokens < 1:
            raise ValueError(
                "review_prune_watermark_tokens "
                "(AQA_REVIEW_PRUNE_WATERMARK_TOKENS) must be a positive "
                f"integer, got {self.review_prune_watermark_tokens}."
            )
        _require_non_negative(
            "agent_revision_trigger_delay_seconds",
            self.agent_revision_trigger_delay_seconds,
        )
        # Standalone implies the rest of its own mode, here rather than in
        # `load()`, so a Config rebuilt from a dict -- which is how the durable
        # boundary and `effective_config.load` reconstruct one -- cannot come
        # back as standalone with the wiring of a deployment.
        if self.standalone:
            self._apply_standalone_overrides()
        if self.telemetry_ingestion_source == ATIF_FILES_SOURCE:
            self._validate_atif_files()
        # The delayed update path needs BOTH the Cloud Tasks queue and the caller
        # SA; exactly one set is broken wiring that fails only later, when an
        # update fires.
        if bool(self.delay_task_queue) != bool(self.ambient_caller_sa):
            raise ValueError(
                "partial ambient update-path config: set both delay_task_queue "
                "and ambient_caller_sa, or neither"
            )
        object.__setattr__(
            self,
            "insights_auto_resolve_days",
            _clamp_min0(
                "insights_auto_resolve_days", self.insights_auto_resolve_days
            ),
        )
        object.__setattr__(
            self,
            "multi_turn_metrics",
            _filter_metrics(
                "multi_turn_metrics",
                self.multi_turn_metrics,
                MULTI_TURN_METRICS.keys(),
            ),
        )
        object.__setattr__(
            self,
            "single_turn_metrics",
            _filter_metrics(
                "single_turn_metrics",
                self.single_turn_metrics,
                SINGLE_TURN_METRICS.keys(),
            ),
        )

    def resolve_observed_project_id(self) -> str:
        """Resolves the project the observed agent and its telemetry are in.

        Returns:
            `observed_project_id`, or `project_id` when it is empty.
        """
        return self.observed_project_id or self.project_id

    def resolve_aqua_project_id(self) -> str:
        """Resolves AQuA's own project by id, which agent keys are built from.

        On Agent Runtime, `GOOGLE_CLOUD_PROJECT` is the project number. The
        Terraform that provisions the engine names its topic and its queue by
        project id, so a number is replaced with the id they carry.

        Returns:
            `project_id` when it is an id; otherwise the project of
            `ambient_topic` or `delay_task_queue` when one names it by id;
            otherwise `project_id`, the number.
        """
        if not self.project_id.isdigit():
            return self.project_id
        for path in (self.ambient_topic, self.delay_task_queue):
            parts = path.split("/")
            if (
                len(parts) > 1
                and parts[0] == "projects"
                and parts[1]
                and not parts[1].isdigit()
            ):
                return parts[1]
        return self.project_id

    def resolve_agent_key(self) -> str:
        """Resolves the key AQuA's own rows for the agent are written under.

        Returns:
            `agent_key`, or `observed_agent_name` when it is empty, as in an
            investigation snapshot taken without a key.
        """
        return self.agent_key or self.observed_agent_name

    def copy_with_agent(self, agent: ObservedAgentConfig) -> Config:
        """Returns a copy with observed-agent fields updated from `agent`.

        `dataclasses.replace` re-runs `__post_init__` to validate the combined
        values.

        Args:
            agent: Configuration containing the new observed-agent fields.

        Returns:
            New Config instance with updated observed-agent settings.
        """
        return dataclasses.replace(
            self,
            **{
                f.name: getattr(agent, f.name)
                for f in dataclasses.fields(agent)
            },
        )


@dataclass(frozen=True)
class ObservedAgentConfig:
    """The settings that change when AQuA is pointed at a different agent.

    A projection of `Config` rather than a member of it: `Config` is flattened
    with `dataclasses.asdict` at boundaries that outlive the process (an investigation's
    stored `effective_config`, the `/config` route), so nesting would change
    the shape of rows already written. Names, types and defaults mirror
    `Config`; `tests/test_observed_agent_config.py` pins that, and pins the two
    sides partitioning `Config` exactly.

    Validation stays in `Config.__post_init__`, so `copy_with_agent` is where a
    value is checked -- one gate rather than two that can disagree.

    `observed_deployment_name`, `default`, `investigation_schedule`,
    `scheduled_trigger_enabled` and `observed_engine_id` belong here too, and
    arrive with the GCS object that carries this config. They are not `Config`
    fields today, and a projection cannot hold what it has nothing to project.
    """

    observed_agent_name: str
    """Name of the watched agent."""

    agent_key: str = ""
    """What its attachment is stored under."""

    telemetry_ingestion_source: str = "big_query"
    """Where its telemetry is pulled from."""

    observed_project_id: str = ""
    """Project it runs in, which owns its telemetry; empty means AQuA's own."""

    telemetry_dataset: str = DEFAULT_TELEMETRY_DATASETS["big_query"]
    """BigQuery dataset holding that telemetry."""

    telemetry_table: str = DEFAULT_TELEMETRY_TABLES["big_query"]
    """Table or view within `telemetry_dataset`."""

    telemetry_location: str = DEFAULT_BIGQUERY_LOCATION
    """BigQuery location of `telemetry_dataset`."""

    atif_uri: str = ""
    """Where ``atif_files`` reads its ATIF trajectory files."""

    atif_glob: str = ""
    """Glob selecting root trajectory files under `atif_uri`; empty uses the
    default rule."""

    feedback_table: str = ""
    """Fully-qualified BigQuery table or view holding feedback for this agent;
    empty disables feedback ingestion."""

    feedback_location: str = ""
    """BigQuery location of `feedback_table`; empty means AQuA's dataset
    location."""
    quality_analysis_mode: str = DEFAULT_QUALITY_ANALYSIS_MODE
    """How its sessions are scored."""

    multi_turn_metrics: list[str] = field(
        default_factory=lambda: [
            "task_success",
            "tool_use_quality",
            "trajectory_quality",
        ]
    )
    """Metrics evaluated over one of its conversations."""

    single_turn_metrics: list[str] = field(default_factory=list)
    """Metrics evaluated over one of its turns."""

    data_lookback_window: int = 7
    """How many days of its telemetry an investigation considers."""

    data_evaluation_cap: int = 1000
    """Most records one of its investigations pulls in."""

    data_sampling: str = DEFAULT_DATA_SAMPLING
    """How its investigations pick their trajectories."""

    investigation_selector_sql: str = ""
    """The selector its investigations without a selector or focus of their
    own run with, in place of the random sample; empty means the random
    sample."""

    insights_auto_resolve_days: int = 14
    """Triage policy: resolve one of its insights after this long unseen."""

    insights_verification_enabled: bool | None = None
    """Triage policy: whether its candidate issues are checked against their
    own traces."""

    insights_verification_enforced: bool | None = None
    """Triage policy: whether a negative verdict withholds one of its
    candidates."""

    agent_revision_trigger_delay_seconds: int = (
        DEFAULT_AGENT_REVISION_TRIGGER_DELAY_SECONDS
    )
    """How long to wait after it is updated before investigating."""


def extract_agent_config(config: Config) -> ObservedAgentConfig:
    """Projects observed-agent settings out of a full `Config`.

    Args:
        config: Full configuration to project.

    Returns:
        ObservedAgentConfig containing only observed-agent settings.
    """
    return ObservedAgentConfig(
        **{
            f.name: getattr(config, f.name)
            for f in dataclasses.fields(ObservedAgentConfig)
        }
    )


def extract_agent_key(state: Any) -> str:
    """Extracts the key AQuA's rows are written under from an investigation's flat state.

    The workflow runs on `dataclasses.asdict(Config)` rather than on a
    `Config`, so this is `Config.resolve_agent_key` for that shape.

    Args:
        state: Workflow state, or any mapping holding an investigation's configuration.

    Returns:
        `agent_key`, or `observed_agent_name` for an investigation snapshot without a key.
    """
    return str(state.get("agent_key") or state.get("observed_agent_name") or "")


def is_verification_enabled(setting: bool | None) -> bool:
    """Determines whether the cluster verification pass should run.

    Off unless the flag is explicitly true. The pass puts each cluster's
    example trajectories (up to `verification.MAX_EVIDENCE_TRAJECTORIES`) into
    one prompt, and recorded turns are not shortened, so a long session can
    push the prompt past the model's context window. With the pass off, an
    insight keeps its clustering label and its occurrences carry no
    `analyses.verification`.

    Resolved on demand rather than into a field of `Config`, because the flag
    can be overridden after the config was read.

    Args:
        setting: Explicit boolean flag override, or None for default.

    Returns:
        True if verification should run, False otherwise.
    """
    return bool(setting)


def is_verification_enforced(setting: bool | None) -> bool:
    """Determines whether a negative verdict withholds the candidate insight.

    Off unless the flag is explicitly true; applies only when
    `insights_verification_enabled` is true. A trace that omits the tool error
    the defect turns on reads to the judge as no defect, so an enforced pass
    drops real issues; unenforced, the pass still writes the label and
    description, and the verdict is recorded for triage. Turn it on where the
    traces carry full tool errors and a wrong insight costs more than a missed
    one.

    Resolved on demand rather than into a field of `Config`, because the flag
    can be overridden after the config was read.

    Args:
        setting: Explicit boolean flag override, or None for default.

    Returns:
        True if negative verdicts should withhold candidates, False otherwise.
    """
    return bool(setting)


def is_loop_correlation(setting: str | None) -> bool:
    """Determines whether `insight_correlation` runs the correlation loop.

    Unset means the default, the correlation loop. `Config` refuses an unknown
    value at load; this refuses one that reaches workflow state another way.

    Args:
        setting: The ``insights_correlation_mode`` value.

    Returns:
        True for the correlation loop, False for the batch path.

    Raises:
        ValueError: If `setting` is neither empty nor one of
            `ALLOWED_CORRELATION_MODES`.
    """
    mode = (setting or CORRELATION_MODE_LOOP).strip().lower()
    if mode not in ALLOWED_CORRELATION_MODES:
        allowed = ", ".join(sorted(ALLOWED_CORRELATION_MODES))
        raise ValueError(
            f"insights_correlation_mode must be one of {{{allowed}}}, "
            f"got {setting!r}."
        )
    return mode == CORRELATION_MODE_LOOP


def _clamp(field_name: str, value: int, maximum: int) -> int:
    """Clamps `value` into the inclusive range [1, maximum].

    Out-of-range values are adjusted with a logged warning rather than
    raising, so a misconfigured deploy degrades gracefully.

    Args:
        field_name: Name of the configuration field (for warning logs).
        value: Integer value to clamp.
        maximum: Upper bound.

    Returns:
        Clamped integer value.
    """
    if value < 1:
        logger.warning(
            "%s=%d is below the minimum of 1; clamping to 1.", field_name, value
        )
        return 1
    if value > maximum:
        logger.warning(
            "%s=%d exceeds the maximum of %d; clamping to %d.",
            field_name,
            value,
            maximum,
            maximum,
        )
        return maximum
    return value


@functools.cache
def _log_ignored_setting(name: str, reason: str) -> None:
    """Logs, once per process, that standalone mode ignores a setting.

    A `Config` is rebuilt several times at start-up and once per investigation, and each
    rebuild applies the same correction. Logging it every time would bury it.

    Args:
        name: Name of the ignored configuration field.
        reason: Why standalone mode ignores the field.
    """
    logger.warning("standalone mode ignores %s; %s.", name, reason)


def _clamp_min0(field_name: str, value: int) -> int:
    """Clamps `value` to a minimum of 0.

    A negative value degrades to 0 with a warning. Separate from `_clamp`
    because 0 is a meaningful "disabled" value here.

    Args:
        field_name: Name of the configuration field (for warning logs).
        value: Integer value to clamp.

    Returns:
        Non-negative integer value.
    """
    if value < 0:
        logger.warning(
            "%s=%d is below the minimum of 0; clamping to 0.", field_name, value
        )
        return 0
    return value


def _require_non_negative(field_name: str, value: int) -> None:
    """Validates that `value` is non-negative.

    0 is an allowed sentinel representing immediate execution or disabled delay.

    Args:
        field_name: Name of the configuration field.
        value: Value to validate.

    Raises:
        ValueError: If `value` is negative.
    """
    if value < 0:
        raise ValueError(f"{field_name} must be >= 0")


def _filter_metrics(
    field_name: str, values: list[str], allowed: Collection[str]
) -> list[str]:
    """Filters metrics to those in `allowed`, preserving order and uniqueness.

    Unknown metrics are removed with a logged warning rather than
    raising.

    Args:
        field_name: Name of the metric field (for warning logs).
        values: List of metric names to filter.
        allowed: Collection of supported metric names.

    Returns:
        Filtered list of unique, allowed metric names.
    """
    kept: list[str] = []
    dropped: list[str] = []
    for metric in values:
        if metric not in allowed:
            dropped.append(metric)
        elif metric not in kept:
            kept.append(metric)
    if dropped:
        logger.warning(
            "%s contained unsupported metrics %s; dropping them. Allowed: %s.",
            field_name,
            dropped,
            sorted(allowed),
        )
    return kept


def _read_required_env(env_var: str) -> str:
    """Reads a required environment variable.

    Args:
        env_var: Environment variable name.

    Returns:
        The string value of the environment variable.

    Raises:
        RuntimeError: If the environment variable is not set or empty.
    """
    value = os.environ.get(env_var)
    if not value:
        raise RuntimeError(f"{env_var} is not set.")
    return value


def _parse_int(env_var: str, default: int) -> int:
    """Parses an integer environment variable.

    Args:
        env_var: Environment variable name.
        default: Fallback integer value when unset.

    Returns:
        Parsed integer value or `default`.

    Raises:
        RuntimeError: If the value cannot be parsed as an integer.
    """
    raw = os.environ.get(env_var)
    if raw is None or not raw.strip():
        return default
    try:
        return int(raw)
    except ValueError as exc:
        raise RuntimeError(
            f"{env_var} must be an integer, got {raw!r}."
        ) from exc


_TRUE_VALUES = frozenset({"true", "1", "yes", "on"})
_FALSE_VALUES = frozenset({"false", "0", "no", "off"})


def _parse_bool(env_var: str, default: bool) -> bool:
    """Parses a boolean environment variable.

    Case and surrounding whitespace are ignored.

    Args:
        env_var: Environment variable name.
        default: Fallback value when unset or blank.

    Returns:
        True for ``true``, ``1``, ``yes`` or ``on``; False for ``false``,
        ``0``, ``no`` or ``off``; `default` when unset or blank.

    Raises:
        RuntimeError: If the value is none of those.
    """
    raw = os.environ.get(env_var)
    if raw is None or not raw.strip():
        return default
    value = raw.strip().lower()
    if value in _TRUE_VALUES:
        return True
    if value in _FALSE_VALUES:
        return False
    raise RuntimeError(
        f"{env_var} must be one of true, 1, yes, on, false, 0, no or off, "
        f"got {raw!r}."
    )


def _resolve_bigquery_location(env_var: str) -> str:
    """Resolves a BigQuery location for ingestion jobs.

    The telemetry the agent reads and the tables it owns can live in
    different regions, so each has its own env var (`env_var`) but shares
    this precedence:
      1. An explicit `env_var` value (always wins; how local runs and
         overrides pin a region).
      2. The agent's region when deployed: ``GOOGLE_CLOUD_LOCATION`` (set
         for Gemini platform and Agent Runtime). The ``"global"``
         pseudo-location is ignored because BigQuery has no ``global``
         location.
      3. `DEFAULT_BIGQUERY_LOCATION` as a local fallback.

    Args:
        env_var: Environment variable specifying the explicit location override.

    Returns:
        Resolved BigQuery location string.
    """
    explicit = os.environ.get(env_var)
    if explicit and explicit.strip():
        return explicit.strip()

    agent_location = os.environ.get("GOOGLE_CLOUD_LOCATION", "").strip()
    if agent_location and agent_location.lower() != "global":
        return agent_location

    return DEFAULT_BIGQUERY_LOCATION


def _resolve_engine_location() -> str:
    """Resolves the region the agent's own engine lives in.

    `GOOGLE_CLOUD_LOCATION` says where models are served and is legitimately
    `global`, which agents-cli sets. An engine is regional and its query-job API
    answers 501 outside a region, so `AQA_ENGINE_LOCATION` overrides it and
    `DEFAULT_ENGINE_LOCATION` is the last resort.

    Returns:
        Resolved engine region string.
    """
    explicit = os.environ.get("AQA_ENGINE_LOCATION", "").strip()
    if explicit:
        return explicit

    agent_location = os.environ.get("GOOGLE_CLOUD_LOCATION", "").strip()
    if agent_location and agent_location.lower() != "global":
        return agent_location

    return DEFAULT_ENGINE_LOCATION


def _resolve_model(env_prefix: str, default_model: str) -> Model:
    """Builds a `Model` from ``{env_prefix}_MODEL`` / ``{env_prefix}_LOCATION``.

    Model falls back to ``default_model``; location falls back to
    `DEFAULT_LLM_LOCATION` (`global`), independent of `GOOGLE_CLOUD_LOCATION`.

    Args:
        env_prefix: Prefix for environment variables (e.g. "AQA_BASE").
        default_model: Fallback model name when unset.

    Returns:
        Configured Model instance.
    """
    return Model(
        model=os.environ.get(f"{env_prefix}_MODEL") or default_model,
        location=os.environ.get(f"{env_prefix}_LOCATION")
        or DEFAULT_LLM_LOCATION,
    )


def load() -> Config:
    """Reads AQuA's own settings from the environment into a `Config`.

    The observed agent's fields keep their defaults: an agent is configured by
    its attachment, which `effective_config` layers on.

    Returns:
        Populated Config object.
    """
    jobs_gcs_bucket = os.environ.get("AQA_JOBS_GCS_BUCKET", "")
    return Config(
        observed_agent_name="",
        project_id=_read_required_env("GOOGLE_CLOUD_PROJECT"),
        location=_resolve_engine_location(),
        base_model=_resolve_model("AQA_BASE", DEFAULT_BASE_MODEL),
        insights_model=_resolve_model("AQA_INSIGHTS", DEFAULT_INSIGHTS_MODEL),
        verification_model=_resolve_model(
            "AQA_VERIFICATION", DEFAULT_VERIFICATION_MODEL
        ),
        insights_correlation_model=_resolve_model(
            "AQA_INSIGHTS_CORRELATION", DEFAULT_INSIGHTS_CORRELATION_MODEL
        ),
        review_model=_resolve_model("AQA_REVIEW", DEFAULT_REVIEW_MODEL),
        attachment_model=_resolve_model(
            "AQA_ATTACHMENT", DEFAULT_ATTACHMENT_MODEL
        ),
        review_prune_watermark_tokens=_parse_int(
            "AQA_REVIEW_PRUNE_WATERMARK_TOKENS",
            DEFAULT_REVIEW_PRUNE_WATERMARK_TOKENS,
        ),
        insights_match_model=os.environ.get(
            "AQA_INSIGHTS_MATCH_MODEL", DEFAULT_INSIGHTS_MATCH_MODEL
        ),
        insights_correlation_mode=os.environ.get(
            "AQA_INSIGHTS_CORRELATION_MODE", CORRELATION_MODE_LOOP
        ),
        selector_ai_model=os.environ.get(
            "AQA_SELECTOR_AI_MODEL", DEFAULT_SELECTOR_AI_MODEL
        ),
        aqa_dataset=os.environ.get("AQA_DATASET", "aqua_insights"),
        aqa_engine_id=os.environ.get("GOOGLE_CLOUD_AGENT_ENGINE_ID", ""),
        jobs_gcs_bucket=jobs_gcs_bucket,
        source_gcs_bucket=os.environ.get("AQA_SOURCE_GCS_BUCKET", ""),
        traces_gcs_bucket=os.environ.get("AQA_TRACES_GCS_BUCKET")
        or jobs_gcs_bucket,
        content_capture_mode=os.environ.get(
            "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT", ""
        ),
        metrics_gcs_bucket=os.environ.get("AQA_METRICS_GCS_BUCKET", ""),
        aqa_dataset_location=_resolve_bigquery_location("AQA_DATASET_LOCATION"),
        sync_investigation=os.environ.get("AQA_SYNC_INVESTIGATION", "").lower()
        in ("true", "1"),
        storage_backend=os.environ.get("AQA_STORAGE_BACKEND", "bigquery"),
        cloudsql_instance=os.environ.get("AQA_CLOUDSQL_INSTANCE", ""),
        cloudsql_database=os.environ.get("AQA_CLOUDSQL_DATABASE", "aqa"),
        cloudsql_user=os.environ.get("AQA_CLOUDSQL_USER", ""),
        database_url=os.environ.get("AQA_DATABASE_URL", ""),
        standalone=os.environ.get("AQA_STANDALONE", "").lower()
        in ("true", "1"),
        pending_investigation_lease_minutes=_parse_int(
            "AQA_PENDING_RUN_LEASE_MINUTES", 0
        ),
        delay_task_queue=os.environ.get("AQA_DELAY_TASK_QUEUE", ""),
        ambient_caller_sa=os.environ.get("AQA_AMBIENT_CALLER_SA", ""),
        ambient_topic=os.environ.get("AQA_AMBIENT_TOPIC", ""),
        store_trajectory_files=_parse_bool("AQA_STORE_TRAJECTORY_FILES", True),
    )


# Loaded once at module import. Re-import the module (or call `load()`)
# in tests that need to override env vars.
config: Config = load()
