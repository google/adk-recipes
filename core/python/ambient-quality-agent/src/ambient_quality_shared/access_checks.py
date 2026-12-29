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

"""Which results of the attach access check refuse an attach.

One rule for the deployment, which returns the plan without storing when it
refuses; the CLI, which stops before storing; and the dashboard, which will not
save a refused table.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

PASSED = "passed"
"""The read worked."""

EMPTY = "empty"
"""The table is readable but holds no sessions for the agent in the window. A
new agent may have had no traffic yet, so the attach goes ahead."""

MISSING = "missing"
"""The dataset or table does not exist. Nothing could be investigated, so the
attach does not go ahead."""

MISMATCH = "mismatch"
"""The table lacks a required column or holds one in an incompatible type or
mode, so the attach does not go ahead."""

DENIED = "denied"
"""AQuA's service account may not read it, and needs a grant."""

ERROR = "error"
"""The read failed for a reason that is neither of the above."""

SKIPPED = "skipped"
"""The check did not run; its detail says why."""

PAYLOAD_CHECK_NAME = "payload"
"""Name of the access check that validates GCS payload object reads."""

PAYLOAD_LOOKUP_ERROR_PREFIX = "Could not look up a payload reference:"
"""Detail prefix emitted when sampling a GCS payload reference raises an error."""

ATIF_READS = frozenset({"prefix", "document"})
"""The reads checked for an ``atif_files`` source, in place of a table's."""

REFUSING_ERROR_READS = frozenset({"table", "rows", "prefix"})
"""Reads whose `error` refuses the attach: every investigation makes the same
read and would fail the same way."""

REFUSING_STATUSES = frozenset({MISSING, MISMATCH})
"""Statuses that refuse the attach whatever the read: there is nothing to
investigate, or it is not in the source's format."""


def is_refusing_check(check: Mapping[str, Any]) -> bool:
    """Checks whether one access check result refuses the attach.

    An empty window or a denied read does not: a new agent may have had no
    traffic yet, and a grant can follow.

    Args:
        check: One result, as a dictionary with `name` and `status`.

    Returns:
        True if the result refuses the attach.
    """
    status = check.get("status")
    return status in REFUSING_STATUSES or (
        status == ERROR and check.get("name") in REFUSING_ERROR_READS
    )
