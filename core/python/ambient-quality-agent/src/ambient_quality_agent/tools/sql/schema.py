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

"""SQLAlchemy Core table definitions for the Cloud SQL (PostgreSQL) backend.

Every table lives in the ``aqa`` schema (`SCHEMA`) and shares a single
`MetaData` instance (`metadata`). All timestamps use ``TIMESTAMPTZ``
(paired with UTC session pinning in `engine.build_engine`).
"""

from __future__ import annotations

from ambient_quality_agent.tools.sql.engine import SCHEMA
from sqlalchemy import (
    Boolean,
    Column,
    DateTime,
    Double,
    ForeignKey,
    Index,
    Integer,
    MetaData,
    Table,
    Text,
    text,
)
from sqlalchemy.dialects.postgresql import ARRAY, JSONB

metadata = MetaData(schema=SCHEMA)
"""Shared SQLAlchemy metadata registry for all ``aqa`` tables."""


def _qualify_fk(target: str) -> str:
    """Qualify a foreign-key target with the ``aqa`` schema name.

    Args:
        target: Unqualified ``table.column`` reference.

    Returns:
        Schema-qualified ``aqa.table.column`` string.
    """
    return f"{SCHEMA}.{target}"


observed_agents = Table(
    "observed_agents",
    metadata,
    Column("observed_agent_key", Text, primary_key=True),
    Column("observed_agent_name", Text, nullable=False),
    Column("observed_project_id", Text, nullable=False),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("updated_at", DateTime(timezone=True), nullable=False),
    # When the agent was detached, or NULL while attached. A detached agent
    # keeps its row because memories, investigations and insights reference
    # it, and attaching it again under the same key brings them back.
    Column("detached_at", DateTime(timezone=True)),
    Column("config", JSONB, nullable=False),
)

investigations = Table(
    "investigations",
    metadata,
    Column("investigation_id", Text, primary_key=True),
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        nullable=False,
    ),
    Column("status", Text, nullable=False),
    Column("trigger_type", Text, nullable=False),
    Column(
        "dry_run",
        Boolean,
        nullable=False,
        server_default=text("false"),
    ),
    Column("window_start", DateTime(timezone=True)),
    Column("window_end", DateTime(timezone=True)),
    Column("due_at", DateTime(timezone=True)),
    Column("finished_at", DateTime(timezone=True)),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("updated_at", DateTime(timezone=True), nullable=False),
    Column("budget_per_metric", Integer),
    Column("job_name", Text),
    Column("idempotency_key", Text),
    Column("error", Text),
    Column("metrics", JSONB),
    # Keys are CustomOverrides Python field names (selector_sql, review_focus,
    # sampling), not BigQuery serialization aliases.
    Column("custom_overrides", JSONB),
    Column("effective_config", JSONB),
    Column("summary", JSONB),
    # Keys are InvestigationCounters Python field names (trajectories_scanned,
    # findings_errored, ...), not BigQuery serialization aliases.
    Column(
        "counters",
        JSONB,
        nullable=False,
        server_default=text("'{}'::jsonb"),
    ),
    # Live stage progress and user-facing ingestion/evaluation warnings stay on
    # the investigation row so dashboard polling reads one row per sweep.
    Column("progress", JSONB),
    Column("warnings", JSONB),
)

Index(
    "ix_investigations_agent_created",
    investigations.c.observed_agent_key,
    investigations.c.created_at.desc(),
)
Index(
    "ix_investigations_agent_window_end",
    investigations.c.observed_agent_key,
    investigations.c.window_end,
)
Index(
    "ix_investigations_agent_status_window_end",
    investigations.c.observed_agent_key,
    investigations.c.status,
    investigations.c.window_end.desc(),
)
Index(
    "ix_investigations_scheduled_due",
    investigations.c.due_at,
    postgresql_where=text("status = 'scheduled'"),
)
Index(
    "ix_investigations_pending_updated",
    investigations.c.updated_at,
    postgresql_where=text("status = 'pending'"),
)
# Partial unique index: one investigation per trigger key, ignoring manual sweeps
# (NULL key) and skipped audit rows. Deliveries are deduplicated by the
# investigation ID they share (`SqlInvestigationStore.create_if_new`), so this
# index is a safety net rather than the mechanism.
Index(
    "uq_investigations_idempotency_key",
    investigations.c.idempotency_key,
    unique=True,
    postgresql_where=text(
        "idempotency_key IS NOT NULL AND status != 'skipped'"
    ),
)

insights = Table(
    "insights",
    metadata,
    Column("insight_id", Text, primary_key=True),
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        nullable=False,
    ),
    Column(
        "attributed_agent_id",
        Text,
        nullable=False,
        server_default=text("''"),
    ),
    Column("label", Text, nullable=False),
    Column("status", Text, nullable=False),
    # Sighting timestamps (not row timestamps): a merge widens first_seen_at /
    # last_seen_at, and dismiss/resolve leave last_seen_at untouched.
    Column("first_seen_at", DateTime(timezone=True), nullable=False),
    Column("last_seen_at", DateTime(timezone=True), nullable=False),
    Column("resolved_at", DateTime(timezone=True)),
    Column("dismissed_at", DateTime(timezone=True)),
    Column(
        "merged_into_insight_id",
        Text,
        ForeignKey(_qualify_fk("insights.insight_id")),
    ),
    Column("merged_at", DateTime(timezone=True)),
)

Index(
    "ix_insights_active_agent_last_seen",
    insights.c.observed_agent_key,
    insights.c.last_seen_at.desc(),
    insights.c.insight_id,
    postgresql_where=text("merged_into_insight_id IS NULL"),
)
Index(
    "ix_insights_merged_into",
    insights.c.merged_into_insight_id,
    postgresql_where=text("merged_into_insight_id IS NOT NULL"),
)

insight_occurrences = Table(
    "insight_occurrences",
    metadata,
    Column("occurrence_id", Text, primary_key=True),
    Column(
        "insight_id",
        Text,
        ForeignKey(_qualify_fk("insights.insight_id")),
    ),
    Column("occurrence_state", Text, nullable=False),
    Column("investigation_id", Text, nullable=False),
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        nullable=False,
    ),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("agent_revision", Text),
    Column("analysis_mode", Text),
    Column("label", Text),
    Column("finding_count", Integer, nullable=False),
    Column("trajectory_ids", ARRAY(Text), nullable=False),
    Column("estimated_trajectory_count", Double),
)

Index(
    "ix_insight_occurrences_tracked",
    insight_occurrences.c.insight_id,
    insight_occurrences.c.created_at.desc(),
    insight_occurrences.c.occurrence_id,
    postgresql_where=text("occurrence_state = 'TRACKED'"),
)
Index(
    "ix_insight_occurrences_agent_inv",
    insight_occurrences.c.observed_agent_key,
    insight_occurrences.c.investigation_id,
)
# GIN supports array containment (@>) for trajectory outcome lookups.
Index(
    "ix_insight_occurrences_trajectory_ids",
    insight_occurrences.c.trajectory_ids,
    postgresql_using="gin",
)

root_causes = Table(
    "root_causes",
    metadata,
    Column("root_cause_id", Text, primary_key=True),
    Column(
        "insight_id",
        Text,
        ForeignKey(_qualify_fk("insights.insight_id"), ondelete="CASCADE"),
        nullable=False,
    ),
    Column("occurrence_id", Text, nullable=False),
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        nullable=False,
    ),
    Column("agent_revision", Text),
    Column("conversation_id", Text),
    Column("summary", Text, nullable=False),
    Column("edits", JSONB, nullable=False),
    Column("created_at", DateTime(timezone=True), nullable=False),
)

Index(
    "ix_root_causes_insight_created",
    root_causes.c.insight_id,
    root_causes.c.created_at.desc(),
)
Index(
    "ix_root_causes_occurrence_created",
    root_causes.c.occurrence_id,
    root_causes.c.created_at.desc(),
    root_causes.c.root_cause_id,
)

findings = Table(
    "findings",
    metadata,
    Column("finding_id", Text, primary_key=True),
    Column(
        "occurrence_id",
        Text,
        ForeignKey(
            _qualify_fk("insight_occurrences.occurrence_id"),
            ondelete="CASCADE",
        ),
        nullable=False,
    ),
    Column("trajectory_id", Text, nullable=False),
    Column("expected_behavior", Text, nullable=False),
    Column("actual_behavior", Text, nullable=False),
    # Both are judged per finding and cannot be recovered from the trajectory:
    # the reviewer attributes each finding to one subagent, and trajectories
    # holding the revision expire while findings do not.
    Column(
        "attributed_agent_id",
        Text,
        nullable=False,
        server_default=text("''"),
    ),
    Column("agent_revision", Text),
)

Index("ix_findings_occurrence_id", findings.c.occurrence_id)
Index("ix_findings_trajectory_id", findings.c.trajectory_id)

investigation_trajectories = Table(
    "investigation_trajectories",
    metadata,
    Column(
        "investigation_id",
        Text,
        ForeignKey(
            _qualify_fk("investigations.investigation_id"),
            ondelete="CASCADE",
        ),
        primary_key=True,
    ),
    Column("trajectory_id", Text, primary_key=True),
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        nullable=False,
    ),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("ingest_status", Text, nullable=False),
    Column("ingestion_source", Text),
    Column("source_session_id", Text),
    Column("source_trace_ids", ARRAY(Text), nullable=False),
    Column("sampling_weight", Double),
    Column("inclusion_probability", Double),
    Column("sampling_signals", JSONB),
    Column("not_ingested_reason", Text),
)

Index(
    "ix_investigation_trajectories_agent_created",
    investigation_trajectories.c.observed_agent_key,
    investigation_trajectories.c.created_at.desc(),
    investigation_trajectories.c.trajectory_id,
)

trajectories = Table(
    "trajectories",
    metadata,
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        primary_key=True,
    ),
    Column("trajectory_id", Text, primary_key=True),
    Column("status", Text, nullable=False),
    Column("step_count", Integer, nullable=False),
    Column("agent_revision", Text),
    Column("agents", JSONB),
    Column("trajectory_format", Text),
    Column("header", JSONB),
    Column("source_uri", Text),
    Column("source_updated_at", DateTime(timezone=True)),
    Column("attachments", JSONB),
    # Steps are always loaded with their trajectory, so keeping them inline
    # avoids a separate join table.
    Column("steps", JSONB, nullable=False),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("expire_at", DateTime(timezone=True), nullable=False),
)

Index("ix_trajectories_expire_at", trajectories.c.expire_at)

trajectory_feedback = Table(
    "trajectory_feedback",
    metadata,
    Column("feedback_id", Text, primary_key=True),
    Column("trajectory_id", Text, nullable=False),
    # Nullable because single-agent feedback sources may omit agent_name.
    Column("agent_name", Text),
    Column("step_id", Integer),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("expire_at", DateTime(timezone=True), nullable=False),
    Column("score", Double, nullable=False),
    Column("tags", ARRAY(Text), nullable=False),
    Column("comment", Text),
    Column("producer_type", Text, nullable=False),
    Column("producer_id", Text),
    Column("provider", Text, nullable=False),
    Column("provider_ref", Text),
    Column("runtime_metadata", JSONB),
    Column("metadata", JSONB),
)

Index(
    "ix_trajectory_feedback_agent_traj_created",
    trajectory_feedback.c.agent_name,
    trajectory_feedback.c.trajectory_id,
    trajectory_feedback.c.created_at,
)
Index("ix_trajectory_feedback_expire_at", trajectory_feedback.c.expire_at)

trajectory_feedback_snapshots = Table(
    "trajectory_feedback_snapshots",
    metadata,
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        primary_key=True,
    ),
    Column("trajectory_id", Text, primary_key=True),
    Column("feedback_id", Text, primary_key=True),
    Column("step_id", Integer),
    Column("created_at", DateTime(timezone=True), nullable=False),
    Column("snapshot_at", DateTime(timezone=True), nullable=False),
    Column("expire_at", DateTime(timezone=True), nullable=False),
    Column("score", Double, nullable=False),
    Column("tags", ARRAY(Text), nullable=False),
    Column("comment", Text),
    Column("producer_type", Text, nullable=False),
    Column("producer_id", Text),
    Column("provider", Text, nullable=False),
    Column("provider_ref", Text),
    Column("is_hydrated", Boolean),
    Column("runtime_metadata", JSONB),
    Column("metadata", JSONB),
)

# Lookups by (observed_agent_key, trajectory_id) use the leading columns of the
# primary key; only retention needs a separate index.
Index(
    "ix_trajectory_feedback_snapshots_expire_at",
    trajectory_feedback_snapshots.c.expire_at,
)

# The memory id hashes the text alone, so two agents remembering the same text
# share an id; the agent key keeps their rows apart and leads the key so listing
# one agent's memories uses it.
agent_memories = Table(
    "agent_memories",
    metadata,
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        primary_key=True,
    ),
    Column("memory_id", Text, primary_key=True),
    Column("text", Text, nullable=False),
    Column("conversation_id", Text, nullable=False),
    Column("created_at", DateTime(timezone=True), nullable=False),
)

# Each agent has its own goal versions. The version id hashes the text alone, so
# the agent key is part of the primary key, as on `agent_memories`.
investigation_goals = Table(
    "investigation_goals",
    metadata,
    Column(
        "observed_agent_key",
        Text,
        ForeignKey(_qualify_fk("observed_agents.observed_agent_key")),
        primary_key=True,
    ),
    Column("goal_version_id", Text, primary_key=True),
    Column("text", Text, nullable=False),
    Column("created_at", DateTime(timezone=True), nullable=False),
    # Version listings sort by this, so restoring an older goal moves it back
    # to the top. NULL until the version is first made active.
    Column("last_activated_at", DateTime(timezone=True)),
    Column(
        "is_active",
        Boolean,
        nullable=False,
        server_default=text("false"),
    ),
)

# Partial unique index enforces at most one active goal per agent.
Index(
    "uq_investigation_goals_single_active",
    investigation_goals.c.observed_agent_key,
    unique=True,
    postgresql_where=text("is_active IS TRUE"),
)

agent_conversation_tasks = Table(
    "agent_conversation_tasks",
    metadata,
    Column("task_id", Text, primary_key=True),
    Column("conversation_id", Text, nullable=False),
    Column("state", Text, nullable=False),
    Column("updated_at", DateTime(timezone=True), nullable=False),
    # The whole A2A Task as saved (message history, artifacts, metadata, and
    # status message included), so a load returns it unchanged. The columns
    # above duplicate parts of it for indexed lookups.
    Column("task", JSONB, nullable=False),
)

Index(
    "ix_agent_conversation_tasks_conv_updated",
    agent_conversation_tasks.c.conversation_id,
    agent_conversation_tasks.c.updated_at.desc(),
)

# Conversation tasks and titles are deleted 90 days after their last write, as
# the jobs bucket lifecycle rule does for ``tasks/`` and ``chat-titles/``. The
# retention job selects on ``updated_at``, so each table indexes it.
Index(
    "ix_agent_conversation_tasks_updated_at",
    agent_conversation_tasks.c.updated_at,
)

agent_conversations = Table(
    "agent_conversations",
    metadata,
    Column("conversation_id", Text, primary_key=True),
    Column("title", Text, nullable=False),
    # A rename overwrites the row, so this records the last save.
    Column("updated_at", DateTime(timezone=True), nullable=False),
)

Index("ix_agent_conversations_updated_at", agent_conversations.c.updated_at)

INSIGHT_STATS_VIEW_SQL = """
CREATE OR REPLACE VIEW aqa.insight_stats AS
WITH occurrence_stats AS (
  SELECT
    COALESCE(m.merged_into_insight_id, o.insight_id) AS insight_id,
    o.observed_agent_key,
    COUNT(*) AS occurrence_count,
    COALESCE(SUM(array_length(o.trajectory_ids, 1)), 0) AS trajectory_count,
    SUM(o.estimated_trajectory_count) AS estimated_trajectory_count,
    COALESCE(
      SUM(COALESCE(
        o.estimated_trajectory_count,
        COALESCE(array_length(o.trajectory_ids, 1), 0)
      )),
      0
    ) AS impact,
    (ARRAY_AGG(o.investigation_id
      ORDER BY o.created_at DESC, o.occurrence_id ASC))[1]
      AS last_investigation_id,
    MAX(o.created_at) AS last_investigation_at
  FROM aqa.insight_occurrences o
  LEFT JOIN aqa.insights m
    ON m.insight_id = o.insight_id
   AND m.observed_agent_key = o.observed_agent_key
  WHERE o.insight_id IS NOT NULL
    AND o.occurrence_state = 'TRACKED'
  GROUP BY COALESCE(m.merged_into_insight_id, o.insight_id), o.observed_agent_key
),
root_cause_stats AS (
  SELECT
    COALESCE(rm.merged_into_insight_id, rc.insight_id) AS insight_id,
    rc.observed_agent_key,
    COALESCE(
      ARRAY_AGG(DISTINCT rc.conversation_id)
        FILTER (WHERE rc.conversation_id IS NOT NULL AND rc.conversation_id != ''),
      ARRAY[]::TEXT[]
    ) AS root_cause_conversation_ids
  FROM aqa.root_causes rc
  LEFT JOIN aqa.insights rm
    ON rm.insight_id = rc.insight_id
   AND rm.observed_agent_key = rc.observed_agent_key
  GROUP BY COALESCE(rm.merged_into_insight_id, rc.insight_id), rc.observed_agent_key
)
SELECT
  os.insight_id,
  os.observed_agent_key,
  os.occurrence_count,
  os.trajectory_count,
  os.estimated_trajectory_count,
  os.impact,
  os.last_investigation_id,
  os.last_investigation_at,
  (rcs.insight_id IS NOT NULL) AS has_root_cause,
  COALESCE(rcs.root_cause_conversation_ids, ARRAY[]::TEXT[])
    AS root_cause_conversation_ids
FROM occurrence_stats os
LEFT JOIN root_cause_stats rcs
  ON rcs.insight_id = os.insight_id
 AND rcs.observed_agent_key = os.observed_agent_key
""".strip()
"""DDL for the ``aqa.insight_stats`` view aggregating per-insight metrics.

Occurrences and root causes both count toward the insight they were merged
into (``COALESCE(merged_into_insight_id, insight_id)``), so a diagnosis recorded
before a merge still marks the target as diagnosed. ``impact`` is the figure
insights are ranked by: each occurrence's estimated trajectories, or its
trajectory count where it has no estimate.
"""
