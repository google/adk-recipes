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

"""The one rule for the alert of a finished investigation."""

from typing import Any

import pytest
from ambient_quality_agent.core.investigation import job_execution, model
from ambient_quality_shared import alerts


@pytest.mark.parametrize(
    ("status", "counters", "trigger_type", "expected"),
    [
        ("failed", {}, "scheduled", (alerts.ALERT_INVESTIGATION_FAILED, 0)),
        (
            "done",
            {"insights_created": 3, "trajectories_eval_errored": 2},
            "scheduled",
            (alerts.ALERT_NEW_INSIGHTS, 3),
        ),
        (
            "done",
            {"trajectories_eval_errored": 2, "insights_recurring": 4},
            "scheduled",
            (alerts.ALERT_EVALUATION_ERRORS, 2),
        ),
        (
            "done",
            {"trajectories_eval_failed": 5},
            "scheduled",
            (alerts.ALERT_UNGROUPED_FAILURES, 0),
        ),
        # Insights that are already tracked raise no alert.
        (
            "done",
            {"trajectories_eval_failed": 5, "insights_recurring": 2},
            "scheduled",
            ("", 0),
        ),
        ("done", {"insights_created": 3}, "custom", ("", 0)),
        ("skipped", {}, "scheduled", ("", 0)),
        ("cancelled", {"insights_created": 1}, "scheduled", ("", 0)),
        # An investigation that has not finished has raised nothing yet.
        ("running", {"insights_created": 1}, "scheduled", ("", 0)),
        ("pending", {}, "scheduled", ("", 0)),
        ("scheduled", {}, "task_fire", ("", 0)),
    ],
)
def test_the_rule_names_a_reason_and_its_count(
    status: str,
    counters: dict[str, Any],
    trigger_type: str,
    expected: tuple[str, int],
) -> None:
    assert alerts.resolve_alert(status, counters, trigger_type) == expected


def test_the_rule_reads_an_enum_as_its_stored_string() -> None:
    assert alerts.resolve_alert(model.InvestigationStatus.DONE, {}) == ("", 0)
    assert alerts.resolve_alert(model.InvestigationStatus.FAILED, {}) == (
        alerts.ALERT_INVESTIGATION_FAILED,
        0,
    )


def test_the_log_and_the_record_follow_the_one_rule() -> None:
    record = model.Investigation(
        investigation_id="abc123",
        observed_agent_key="flight_booker",
        status=model.InvestigationStatus.DONE,
        counters={"insights_created": 2},
    )

    assert model.format_investigation(record)["alert"] == {
        "reason": alerts.ALERT_NEW_INSIGHTS,
        "count": 2,
    }
    assert job_execution._should_notify(
        record.status, {"insights_created": 2}
    ) == (True, "2 newly found problem(s)")

    quiet = record.model_copy(update={"counters": {"insights_recurring": 2}})
    assert model.format_investigation(quiet)["alert"] is None
    assert job_execution._should_notify(
        quiet.status, {"insights_recurring": 2}
    ) == (False, "")
