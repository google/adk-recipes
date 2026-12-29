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

"""Create the initial AQuA Cloud SQL schema.

Creates all 14 tables, their indexes, and the ``insight_stats`` view
in the ``aqa`` schema. Explicit DDL is used (rather than live metadata)
so this migration remains a frozen v1 snapshot.

Revision ID: 001
Revises: None
Create Date: 2026-12-11
"""

from __future__ import annotations

from collections.abc import Sequence

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

# revision identifiers, used by Alembic.
revision: str = "001"
down_revision: str | None = None
branch_labels: str | Sequence[str] | None = None
depends_on: str | Sequence[str] | None = None

SCHEMA = "aqa"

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


def upgrade() -> None:
    """Create all tables, indexes, and the insight_stats view."""
    # 1. observed_agents
    op.create_table(
        "observed_agents",
        sa.Column("observed_agent_key", sa.Text(), primary_key=True),
        sa.Column("observed_agent_name", sa.Text(), nullable=False),
        sa.Column("observed_project_id", sa.Text(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("detached_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("config", postgresql.JSONB(), nullable=False),
        schema=SCHEMA,
    )

    # 2. investigations
    op.create_table(
        "investigations",
        sa.Column("investigation_id", sa.Text(), primary_key=True),
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            nullable=False,
        ),
        sa.Column("status", sa.Text(), nullable=False),
        sa.Column("trigger_type", sa.Text(), nullable=False),
        sa.Column(
            "dry_run",
            sa.Boolean(),
            nullable=False,
            server_default=sa.text("false"),
        ),
        sa.Column("window_start", sa.DateTime(timezone=True), nullable=True),
        sa.Column("window_end", sa.DateTime(timezone=True), nullable=True),
        sa.Column("due_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("finished_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("budget_per_metric", sa.Integer(), nullable=True),
        sa.Column("job_name", sa.Text(), nullable=True),
        sa.Column("idempotency_key", sa.Text(), nullable=True),
        sa.Column("error", sa.Text(), nullable=True),
        sa.Column("metrics", postgresql.JSONB(), nullable=True),
        sa.Column("custom_overrides", postgresql.JSONB(), nullable=True),
        sa.Column("effective_config", postgresql.JSONB(), nullable=True),
        sa.Column("summary", postgresql.JSONB(), nullable=True),
        sa.Column(
            "counters",
            postgresql.JSONB(),
            nullable=False,
            server_default=sa.text("'{}'::jsonb"),
        ),
        sa.Column("progress", postgresql.JSONB(), nullable=True),
        sa.Column("warnings", postgresql.JSONB(), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_investigations_agent_created",
        "investigations",
        ["observed_agent_key", sa.text("created_at DESC")],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_investigations_agent_window_end",
        "investigations",
        ["observed_agent_key", "window_end"],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_investigations_agent_status_window_end",
        "investigations",
        ["observed_agent_key", "status", sa.text("window_end DESC")],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_investigations_scheduled_due",
        "investigations",
        ["due_at"],
        schema=SCHEMA,
        postgresql_where=sa.text("status = 'scheduled'"),
    )
    op.create_index(
        "ix_investigations_pending_updated",
        "investigations",
        ["updated_at"],
        schema=SCHEMA,
        postgresql_where=sa.text("status = 'pending'"),
    )
    op.create_index(
        "uq_investigations_idempotency_key",
        "investigations",
        ["idempotency_key"],
        unique=True,
        schema=SCHEMA,
        postgresql_where=sa.text(
            "idempotency_key IS NOT NULL AND status != 'skipped'"
        ),
    )

    # 3. insights
    op.create_table(
        "insights",
        sa.Column("insight_id", sa.Text(), primary_key=True),
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            nullable=False,
        ),
        sa.Column(
            "attributed_agent_id",
            sa.Text(),
            nullable=False,
            server_default=sa.text("''"),
        ),
        sa.Column("label", sa.Text(), nullable=False),
        sa.Column("status", sa.Text(), nullable=False),
        sa.Column("first_seen_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_seen_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("resolved_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("dismissed_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column(
            "merged_into_insight_id",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.insights.insight_id"),
            nullable=True,
        ),
        sa.Column("merged_at", sa.DateTime(timezone=True), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_insights_active_agent_last_seen",
        "insights",
        ["observed_agent_key", sa.text("last_seen_at DESC"), "insight_id"],
        schema=SCHEMA,
        postgresql_where=sa.text("merged_into_insight_id IS NULL"),
    )
    op.create_index(
        "ix_insights_merged_into",
        "insights",
        ["merged_into_insight_id"],
        schema=SCHEMA,
        postgresql_where=sa.text("merged_into_insight_id IS NOT NULL"),
    )

    # 4. insight_occurrences
    op.create_table(
        "insight_occurrences",
        sa.Column("occurrence_id", sa.Text(), primary_key=True),
        sa.Column(
            "insight_id",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.insights.insight_id"),
            nullable=True,
        ),
        sa.Column("occurrence_state", sa.Text(), nullable=False),
        sa.Column("investigation_id", sa.Text(), nullable=False),
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            nullable=False,
        ),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("agent_revision", sa.Text(), nullable=True),
        sa.Column("analysis_mode", sa.Text(), nullable=True),
        sa.Column("label", sa.Text(), nullable=True),
        sa.Column("finding_count", sa.Integer(), nullable=False),
        sa.Column(
            "trajectory_ids", postgresql.ARRAY(sa.Text()), nullable=False
        ),
        sa.Column("estimated_trajectory_count", sa.Double(), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_insight_occurrences_tracked",
        "insight_occurrences",
        ["insight_id", sa.text("created_at DESC"), "occurrence_id"],
        schema=SCHEMA,
        postgresql_where=sa.text("occurrence_state = 'TRACKED'"),
    )
    op.create_index(
        "ix_insight_occurrences_agent_inv",
        "insight_occurrences",
        ["observed_agent_key", "investigation_id"],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_insight_occurrences_trajectory_ids",
        "insight_occurrences",
        ["trajectory_ids"],
        schema=SCHEMA,
        postgresql_using="gin",
    )

    # 5. root_causes
    op.create_table(
        "root_causes",
        sa.Column("root_cause_id", sa.Text(), primary_key=True),
        sa.Column(
            "insight_id",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.insights.insight_id", ondelete="CASCADE"),
            nullable=False,
        ),
        sa.Column("occurrence_id", sa.Text(), nullable=False),
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            nullable=False,
        ),
        sa.Column("agent_revision", sa.Text(), nullable=True),
        sa.Column("conversation_id", sa.Text(), nullable=True),
        sa.Column("summary", sa.Text(), nullable=False),
        sa.Column("edits", postgresql.JSONB(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_root_causes_insight_created",
        "root_causes",
        ["insight_id", sa.text("created_at DESC")],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_root_causes_occurrence_created",
        "root_causes",
        ["occurrence_id", sa.text("created_at DESC"), "root_cause_id"],
        schema=SCHEMA,
    )

    # 6. findings
    op.create_table(
        "findings",
        sa.Column("finding_id", sa.Text(), primary_key=True),
        sa.Column(
            "occurrence_id",
            sa.Text(),
            sa.ForeignKey(
                f"{SCHEMA}.insight_occurrences.occurrence_id",
                ondelete="CASCADE",
            ),
            nullable=False,
        ),
        sa.Column("trajectory_id", sa.Text(), nullable=False),
        sa.Column("expected_behavior", sa.Text(), nullable=False),
        sa.Column("actual_behavior", sa.Text(), nullable=False),
        sa.Column(
            "attributed_agent_id",
            sa.Text(),
            nullable=False,
            server_default=sa.text("''"),
        ),
        sa.Column("agent_revision", sa.Text(), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_findings_occurrence_id",
        "findings",
        ["occurrence_id"],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_findings_trajectory_id",
        "findings",
        ["trajectory_id"],
        schema=SCHEMA,
    )

    # 7. investigation_trajectories
    op.create_table(
        "investigation_trajectories",
        sa.Column(
            "investigation_id",
            sa.Text(),
            sa.ForeignKey(
                f"{SCHEMA}.investigations.investigation_id", ondelete="CASCADE"
            ),
            primary_key=True,
        ),
        sa.Column("trajectory_id", sa.Text(), primary_key=True),
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            nullable=False,
        ),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("ingest_status", sa.Text(), nullable=False),
        sa.Column("ingestion_source", sa.Text(), nullable=True),
        sa.Column("source_session_id", sa.Text(), nullable=True),
        sa.Column(
            "source_trace_ids", postgresql.ARRAY(sa.Text()), nullable=False
        ),
        sa.Column("sampling_weight", sa.Double(), nullable=True),
        sa.Column("inclusion_probability", sa.Double(), nullable=True),
        sa.Column("sampling_signals", postgresql.JSONB(), nullable=True),
        sa.Column("not_ingested_reason", sa.Text(), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_investigation_trajectories_agent_created",
        "investigation_trajectories",
        ["observed_agent_key", sa.text("created_at DESC"), "trajectory_id"],
        schema=SCHEMA,
    )

    # 8. trajectories
    op.create_table(
        "trajectories",
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            primary_key=True,
        ),
        sa.Column("trajectory_id", sa.Text(), primary_key=True),
        sa.Column("status", sa.Text(), nullable=False),
        sa.Column("step_count", sa.Integer(), nullable=False),
        sa.Column("agent_revision", sa.Text(), nullable=True),
        sa.Column("agents", postgresql.JSONB(), nullable=True),
        sa.Column("trajectory_format", sa.Text(), nullable=True),
        sa.Column("header", postgresql.JSONB(), nullable=True),
        sa.Column("source_uri", sa.Text(), nullable=True),
        sa.Column(
            "source_updated_at", sa.DateTime(timezone=True), nullable=True
        ),
        sa.Column("attachments", postgresql.JSONB(), nullable=True),
        sa.Column("steps", postgresql.JSONB(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("expire_at", sa.DateTime(timezone=True), nullable=False),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_trajectories_expire_at",
        "trajectories",
        ["expire_at"],
        schema=SCHEMA,
    )

    # 9. trajectory_feedback
    op.create_table(
        "trajectory_feedback",
        sa.Column("feedback_id", sa.Text(), primary_key=True),
        sa.Column("trajectory_id", sa.Text(), nullable=False),
        sa.Column("agent_name", sa.Text(), nullable=True),
        sa.Column("step_id", sa.Integer(), nullable=True),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("expire_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("score", sa.Double(), nullable=False),
        sa.Column("tags", postgresql.ARRAY(sa.Text()), nullable=False),
        sa.Column("comment", sa.Text(), nullable=True),
        sa.Column("producer_type", sa.Text(), nullable=False),
        sa.Column("producer_id", sa.Text(), nullable=True),
        sa.Column("provider", sa.Text(), nullable=False),
        sa.Column("provider_ref", sa.Text(), nullable=True),
        sa.Column("runtime_metadata", postgresql.JSONB(), nullable=True),
        sa.Column("metadata", postgresql.JSONB(), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_trajectory_feedback_agent_traj_created",
        "trajectory_feedback",
        ["agent_name", "trajectory_id", "created_at"],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_trajectory_feedback_expire_at",
        "trajectory_feedback",
        ["expire_at"],
        schema=SCHEMA,
    )

    # 10. trajectory_feedback_snapshots
    op.create_table(
        "trajectory_feedback_snapshots",
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            primary_key=True,
        ),
        sa.Column("trajectory_id", sa.Text(), primary_key=True),
        sa.Column("feedback_id", sa.Text(), primary_key=True),
        sa.Column("step_id", sa.Integer(), nullable=True),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("snapshot_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("expire_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("score", sa.Double(), nullable=False),
        sa.Column("tags", postgresql.ARRAY(sa.Text()), nullable=False),
        sa.Column("comment", sa.Text(), nullable=True),
        sa.Column("producer_type", sa.Text(), nullable=False),
        sa.Column("producer_id", sa.Text(), nullable=True),
        sa.Column("provider", sa.Text(), nullable=False),
        sa.Column("provider_ref", sa.Text(), nullable=True),
        sa.Column("is_hydrated", sa.Boolean(), nullable=True),
        sa.Column("runtime_metadata", postgresql.JSONB(), nullable=True),
        sa.Column("metadata", postgresql.JSONB(), nullable=True),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_trajectory_feedback_snapshots_expire_at",
        "trajectory_feedback_snapshots",
        ["expire_at"],
        schema=SCHEMA,
    )

    # 11. agent_memories
    op.create_table(
        "agent_memories",
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            primary_key=True,
        ),
        sa.Column("memory_id", sa.Text(), primary_key=True),
        sa.Column("text", sa.Text(), nullable=False),
        sa.Column("conversation_id", sa.Text(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        schema=SCHEMA,
    )

    # 12. investigation_goals
    op.create_table(
        "investigation_goals",
        sa.Column(
            "observed_agent_key",
            sa.Text(),
            sa.ForeignKey(f"{SCHEMA}.observed_agents.observed_agent_key"),
            primary_key=True,
        ),
        sa.Column("goal_version_id", sa.Text(), primary_key=True),
        sa.Column("text", sa.Text(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column(
            "last_activated_at", sa.DateTime(timezone=True), nullable=True
        ),
        sa.Column(
            "is_active",
            sa.Boolean(),
            nullable=False,
            server_default=sa.text("false"),
        ),
        schema=SCHEMA,
    )
    op.create_index(
        "uq_investigation_goals_single_active",
        "investigation_goals",
        ["observed_agent_key"],
        unique=True,
        schema=SCHEMA,
        postgresql_where=sa.text("is_active IS TRUE"),
    )

    # 13. agent_conversation_tasks
    op.create_table(
        "agent_conversation_tasks",
        sa.Column("task_id", sa.Text(), primary_key=True),
        sa.Column("conversation_id", sa.Text(), nullable=False),
        sa.Column("state", sa.Text(), nullable=False),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("task", postgresql.JSONB(), nullable=False),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_agent_conversation_tasks_conv_updated",
        "agent_conversation_tasks",
        ["conversation_id", sa.text("updated_at DESC")],
        schema=SCHEMA,
    )
    op.create_index(
        "ix_agent_conversation_tasks_updated_at",
        "agent_conversation_tasks",
        ["updated_at"],
        schema=SCHEMA,
    )

    # 14. agent_conversations
    op.create_table(
        "agent_conversations",
        sa.Column("conversation_id", sa.Text(), primary_key=True),
        sa.Column("title", sa.Text(), nullable=False),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        schema=SCHEMA,
    )
    op.create_index(
        "ix_agent_conversations_updated_at",
        "agent_conversations",
        ["updated_at"],
        schema=SCHEMA,
    )

    # 15. View: insight_stats
    op.execute(INSIGHT_STATS_VIEW_SQL)


def downgrade() -> None:
    """Drop the insight_stats view and all tables."""
    op.execute("DROP VIEW IF EXISTS aqa.insight_stats")
    op.drop_table("agent_conversations", schema=SCHEMA)
    op.drop_table("agent_conversation_tasks", schema=SCHEMA)
    op.drop_table("investigation_goals", schema=SCHEMA)
    op.drop_table("agent_memories", schema=SCHEMA)
    op.drop_table("trajectory_feedback_snapshots", schema=SCHEMA)
    op.drop_table("trajectory_feedback", schema=SCHEMA)
    op.drop_table("trajectories", schema=SCHEMA)
    op.drop_table("investigation_trajectories", schema=SCHEMA)
    op.drop_table("findings", schema=SCHEMA)
    op.drop_table("root_causes", schema=SCHEMA)
    op.drop_table("insight_occurrences", schema=SCHEMA)
    op.drop_table("insights", schema=SCHEMA)
    op.drop_table("investigations", schema=SCHEMA)
    op.drop_table("observed_agents", schema=SCHEMA)
