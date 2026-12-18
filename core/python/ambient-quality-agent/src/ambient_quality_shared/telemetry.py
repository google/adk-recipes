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

"""Shared telemetry source identifiers and GCS span layout constants.

This module is shared between the agent, the vendored CLI, and the agents-cli
extension, which run with minimal dependencies.
"""

from __future__ import annotations

import enum


class TelemetrySource(enum.StrEnum):
    """Supported telemetry ingestion source identifiers."""

    BIG_QUERY = "big_query"
    """ADK BigQuery analytics plugin table."""

    CLOUD_OPS = "cloud_ops"
    """Cloud Trace linked dataset."""

    CLOUD_LOGGING = "cloud_logging"
    """Cloud Logging GenAI export sink table."""

    ATIF_FILES = "atif_files"
    """ATIF trajectory files under a GCS prefix or local directory."""


ALLOWED_TELEMETRY_INGESTION_SOURCES: frozenset[str] = frozenset(TelemetrySource)
"""Supported telemetry sources: the ADK BigQuery analytics plugin
(``big_query``), the Cloud Trace linked dataset (``cloud_ops``), the
Cloud Logging GenAI export sink table (``cloud_logging``), and ATIF trajectory
files under a GCS prefix or a local directory (``atif_files``)."""

SPAN_OBJECT_PREFIX = "aqa-telemetry/spans"
"""GCS object prefix for exported spans, without a trailing slash."""
