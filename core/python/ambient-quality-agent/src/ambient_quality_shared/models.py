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

"""Shared lifecycle enums, aggregate field lists, and pass-rate helpers.

Standard library only so the agent, CLI, and extension scripts without
third-party dependencies can share one definition.
"""

from __future__ import annotations

import enum
from collections.abc import Mapping
from typing import Any


class InvestigationStatus(enum.StrEnum):
    """Lifecycle states of an investigation.

    Subclasses ``StrEnum`` to serialize as the plain string stored in the
    ``status`` column.
    """

    SCHEDULED = "scheduled"
    """Waiting for a delayed trigger at ``due_at`` after an observed-agent
    update. Kept separate from ``PENDING`` because the trigger delay can exceed
    the pending lease, and no job is queued or running while waiting."""
    PENDING = "pending"
    """Durable job submitted to run in a separate long-running invocation."""
    RUNNING = "running"
    DONE = "done"
    FAILED = "failed"
    SKIPPED = "skipped"
    """Exited before running the workflow because its idempotency marker was
    already claimed (`job_execution.execute_investigation`), or because its
    delayed trigger fired while another investigation was already running."""
    CANCELLED = "cancelled"
    """A user asked to stop it. A running investigation stops at its next
    write; what it already stored stays."""


TERMINAL_STATUSES: frozenset[InvestigationStatus] = frozenset(
    {
        InvestigationStatus.DONE,
        InvestigationStatus.FAILED,
        InvestigationStatus.SKIPPED,
        InvestigationStatus.CANCELLED,
    }
)
"""Statuses that end an investigation and stamp ``finished_at``."""

IN_FLIGHT_STATUSES: frozenset[InvestigationStatus] = frozenset(
    {InvestigationStatus.PENDING, InvestigationStatus.RUNNING}
)
"""Statuses of an investigation with active or queued work. Excludes
``SCHEDULED`` because nothing runs until its delayed trigger fires."""

INVESTIGATION_STATUSES: frozenset[InvestigationStatus] = frozenset(
    InvestigationStatus
)
"""All valid investigation lifecycle statuses."""


class InsightStatus(enum.StrEnum):
    """Lifecycle states of a durable insight.

    Subclasses ``StrEnum`` to serialize as the plain string stored in the
    ``status`` column.
    """

    NEW = "NEW"
    RECURRING = "RECURRING"

    RESOLVED = "RESOLVED"
    """Terminal state. Matching queries skip resolved insights, so a later
    recurrence creates a new insight rather than reopening a resolved one."""


INSIGHT_STATUSES: tuple[InsightStatus, ...] = tuple(InsightStatus)
"""All insight lifecycle statuses in canonical display order."""

SUMMARY_INVESTIGATION_STATS_FIELDS: tuple[str, ...] = (
    "investigations",
    "trajectories_scanned",
    "trajectories_evaluated",
    "trajectories_eval_failed",
    "insights_created",
)
"""Headline aggregate counter fields summarized from `investigations/stats`."""


def _coerce_non_negative_int(value: Any) -> int:
    """Coerces a counter value to a non-negative integer.

    Args:
        value: Raw counter value from a mapping, or None.

    Returns:
        `0` when `value` is None or a bool, otherwise `max(0, int(value))`.
    """
    if value is None or isinstance(value, bool):
        return 0
    return max(0, int(value))


def has_counter_estimates(counters: Mapping[str, Any]) -> bool:
    """Checks whether investigation counters carry population estimates.

    Args:
        counters: Mapping of investigation counter field names to counts.

    Returns:
        True if the sum of estimated passed and estimated failed counts is
        greater than zero.
    """
    return (
        _coerce_non_negative_int(
            counters.get("estimated_trajectories_eval_passed")
        )
        + _coerce_non_negative_int(
            counters.get("estimated_trajectories_eval_failed")
        )
        > 0
    )


def compute_counter_pass_rate(
    counters: Mapping[str, Any], *, estimated: bool = False
) -> float | None:
    """Computes pass rate from measured or estimated investigation counters.

    Args:
        counters: Mapping of investigation counter field names to counts.
        estimated: When True, uses `estimated_trajectories_eval_*` counters;
            otherwise uses measured `trajectories_eval_*` counters.

    Returns:
        Ratio of passed to judged (passed + failed) trajectories in `[0, 1]`,
        or None when no trajectories were judged.
    """
    prefix = "estimated_" if estimated else ""
    passed = _coerce_non_negative_int(
        counters.get(f"{prefix}trajectories_eval_passed")
    )
    failed = _coerce_non_negative_int(
        counters.get(f"{prefix}trajectories_eval_failed")
    )
    judged = passed + failed
    return passed / judged if judged > 0 else None


def compute_investigation_pass_rate(
    investigation: Mapping[str, Any], *, ndigits: int | None = None
) -> float | None:
    """Computes a finished investigation's pass rate, preferring estimates.

    Reads normalized `trajectories_eval_*` and `estimated_trajectories_eval_*`
    counter keys from `investigation["counters"]`. Uses estimated counts when
    the investigation recorded estimates (`has_counter_estimates`), falling back
    to measured sample counts. A rate is defined only for a `DONE`
    investigation without an `error` and with judged trajectories.

    Args:
        investigation: Investigation record dictionary.
        ndigits: Optional decimal places to round the rate to.

    Returns:
        Pass rate in `[0, 1]`, optionally rounded, or None when undefined.
    """
    if investigation.get("status") != InvestigationStatus.DONE or bool(
        investigation.get("error")
    ):
        return None
    counters = investigation.get("counters")
    if not isinstance(counters, Mapping):
        return None
    rate = compute_counter_pass_rate(
        counters, estimated=has_counter_estimates(counters)
    )
    if rate is None:
        return None
    return round(rate, ndigits) if ndigits is not None else rate
