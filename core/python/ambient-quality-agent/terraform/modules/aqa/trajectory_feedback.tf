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

# Canonical customer and SME feedback table in the AQuA dataset. Its schema also
# defines the SQL view contract for external `--feedback-table` sources.

locals {
  trajectory_feedback_table           = jsondecode(file("${path.module}/schemas/trajectory_feedback.json"))
  trajectory_feedback_snapshots_table = jsondecode(file("${path.module}/schemas/trajectory_feedback_snapshots.json"))
}

resource "google_bigquery_table" "trajectory_feedback" {
  project             = var.project_id
  dataset_id          = google_bigquery_dataset.insights.dataset_id
  table_id            = "trajectory_feedback"
  deletion_protection = !var.force_destroy

  time_partitioning {
    type          = local.trajectory_feedback_table.partitioning.type
    field         = local.trajectory_feedback_table.partitioning.field
    expiration_ms = local.trajectory_payload_expiration_ms
  }

  clustering = local.trajectory_feedback_table.clustering
  labels     = local.common_labels

  schema = jsonencode(local.trajectory_feedback_table.schema)
}

resource "google_bigquery_table" "trajectory_feedback_snapshots" {
  project             = var.project_id
  dataset_id          = google_bigquery_dataset.insights.dataset_id
  table_id            = "trajectory_feedback_snapshots"
  deletion_protection = !var.force_destroy

  # Hydrated feedback holds user comments and author identifiers, so its
  # partitions expire on the same retention schedule as `trajectory_payloads`.
  time_partitioning {
    type          = local.trajectory_feedback_snapshots_table.partitioning.type
    field         = local.trajectory_feedback_snapshots_table.partitioning.field
    expiration_ms = local.trajectory_payload_expiration_ms
  }

  clustering = local.trajectory_feedback_snapshots_table.clustering
  labels     = local.common_labels

  schema = jsonencode(local.trajectory_feedback_snapshots_table.schema)
}
