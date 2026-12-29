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

"""When a finished investigation raises an alert, and why.

One rule for the two places that need it: the engine logs the decision when
an investigation finishes, which the alert policy of the deployment turns
into an email, and the dashboard shows the same decision on the
investigation.

Standard library only: the CLI and the dashboard image ship this package with
few dependencies.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

ALERT_INVESTIGATION_FAILED = "investigation_failed"
"""The investigation did not finish."""

ALERT_NEW_INSIGHTS = "new_insights"
"""The investigation found insights that were not tracked before."""

ALERT_EVALUATION_ERRORS = "evaluation_errors"
"""The evaluator could not judge some conversations."""

ALERT_UNGROUPED_FAILURES = "ungrouped_failures"
"""Conversations failed and no insight, new or tracked, accounts for them."""

_CUSTOM_TRIGGER_TYPE = "custom"
_IN_FLIGHT_STATUSES = frozenset({"scheduled", "pending", "running"})
_QUIET_STATUSES = frozenset({"skipped", "cancelled"})
_DONE_STATUS = "done"


def resolve_alert(
    status: object, counters: Mapping[str, Any], trigger_type: str = ""
) -> tuple[str, int]:
    """Decides whether an investigation raises an alert.

    An investigation that a user started in a chat raises none, since the
    user is there to see its result. A skipped or cancelled one raises none.
    Insights that are already tracked raise none either, so that every sweep
    does not repeat the same alert.

    Args:
        status: Status of the investigation, as its stored string or enum.
        counters: Counters the investigation recorded.
        trigger_type: What started the investigation (e.g. "custom").

    Returns:
        Tuple of (reason, count): one of the `ALERT_*` reasons with the
        number of insights or conversations it is about (0 for a failed
        investigation and for ungrouped failures), or ("", 0) when the
        investigation raises no alert or has not finished.
    """
    name = str(getattr(status, "value", status) or "").lower()
    if trigger_type == _CUSTOM_TRIGGER_TYPE:
        return "", 0
    if name in _IN_FLIGHT_STATUSES or name in _QUIET_STATUSES:
        return "", 0
    if name != _DONE_STATUS:
        return ALERT_INVESTIGATION_FAILED, 0
    created = int(counters.get("insights_created") or 0)
    recurring = int(counters.get("insights_recurring") or 0)
    errored = int(counters.get("trajectories_eval_errored") or 0)
    if created:
        return ALERT_NEW_INSIGHTS, created
    if errored:
        return ALERT_EVALUATION_ERRORS, errored
    if (counters.get("trajectories_eval_failed") or 0) and not recurring:
        return ALERT_UNGROUPED_FAILURES, 0
    return "", 0
