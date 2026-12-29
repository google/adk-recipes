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

"""Is the ambient loop turning? One verdict, and the reason for it.

The homepage's first answer, and the one surface whose whole job is to be true:
"your scheduler has never fired" is not a sentence to leave to a model's choice
of words. So this is a rule, written here in prose and in code, over data that
already exists -- the investigation records and the insight list. It reads no
new storage.

**The five verdicts, in the order they are decided.** Order is the design: a
loop that is turning and failing is worse news than one that is merely late, so
`failing` outranks `overdue`.

1. ``failing`` -- the most recent finished investigation ended in `FAILED`. The loop is
   turning and producing errors, which needs attention now whether or not the
   schedule is being kept.
2. ``disabled`` -- automatic triggers (scheduled cron and observed-agent updates)
   are turned off on the attached agent and nothing is ongoing.
3. ``never`` -- nothing has ever finished. Either the scheduler has not fired
   or every investigation so far is still ongoing; the reason says which. A
   standalone run has no scheduler, so there the reason says to start a sweep
   instead.
4. ``overdue`` -- the newest finished investigation is older than `OVERDUE_FACTOR` times
   the interval this deployment actually runs at, and nothing is ongoing.
5. ``watching`` -- none of the above.

**Where the expected interval comes from.** The median gap between recent
scheduled investigations, so an isolated outage does not skew the cadence. The
cron expression passed as `schedule` is displayed alongside the verdict without
affecting the threshold.

With fewer than `MIN_INTERVALS_FOR_OVERDUE` scheduled investigations, `overdue`
is unreachable and `max_age_hours` is null, avoiding false alarms on newly
attached agents.

**Ongoing work counts as active.** Non-stale `pending`/`running` investigations
and `scheduled` investigations within their grace window (`ongoing.py`) suppress
`overdue` regardless of when the previous sweep finished.

**Cancelled investigations do not count.** A user stopped them, so they are
neither a success nor a failure of the loop, and every verdict ignores them.
"""

from __future__ import annotations

import dataclasses
import datetime as dt
import itertools
import statistics
from typing import Any

from ambient_quality_agent.tools.investigations import ongoing
from ambient_quality_agent.tools.investigations.models import (
    IN_FLIGHT_STATUSES,
    NON_AMBIENT_TRIGGER_TYPES,
    InvestigationCounters,
    InvestigationStatus,
)
from ambient_quality_shared.models import compute_counter_pass_rate

WATCHING = "watching"
OVERDUE = "overdue"
NEVER = "never"
FAILING = "failing"
DISABLED = "disabled"

OVERDUE_FACTOR = 2.0
"""Multiplier on the median interval before the ambient loop is marked `overdue`.

Allows for execution duration and scheduler jitter so normal daily schedules do
not flap into `overdue`.
"""

MIN_INTERVALS_FOR_OVERDUE = 3
"""Minimum completed scheduled investigations required before judging `overdue`
(three investigations yield two intervals for a median)."""

IN_FLIGHT = IN_FLIGHT_STATUSES


@dataclasses.dataclass(frozen=True)
class Health:
    """The verdict and everything the badge renders beside it."""

    verdict: str
    reason: str
    schedule: str | None
    max_age_hours: float | None
    last_scheduled_finish: str | None
    last_investigation: dict[str, Any] | None
    ongoing_investigations: list[dict[str, Any]]
    open_findings: int
    worst_finding: dict[str, str] | None

    def to_payload(self) -> dict[str, Any]:
        return dataclasses.asdict(self)


def assess(
    investigations: list[dict[str, Any]],
    insights: list[dict[str, Any]],
    *,
    now: dt.datetime | None = None,
    schedule: str | None = None,
    standalone: bool = False,
    triggers_enabled: bool | None = None,
) -> Health:
    """Computes deployment health verdict from investigations and open insights.

    Evaluates finished investigations, ongoing sweeps, and open findings against
    expected intervals.

    Args:
        investigations: List of investigation dictionaries.
        insights: List of insight dictionaries.
        now: Optional reference timestamp (defaults to UTC now).
        schedule: Optional cron schedule expression string.
        standalone: Whether this is a standalone run, which has no scheduler
            and sweeps only when someone starts one.
        triggers_enabled: Whether automatic triggers (cron or update sink) are
            enabled for the attached agent; None when no agent is attached or
            its attachment could not be read.

    Returns:
        Health instance containing verdict, reason, ongoing investigations, and
        summary metrics.
    """
    now = now or dt.datetime.now(tz=dt.UTC)
    finished = _list_finished_investigations(investigations)
    scheduled = [
        r
        for r in finished
        if r.get("trigger_type") not in NON_AMBIENT_TRIGGER_TYPES
    ]
    ongoing_records = ongoing.list_ongoing_investigations(
        investigations, now=now
    )
    in_flight: list[dict[str, Any]] = []
    queued: list[dict[str, Any]] = []
    for record in ongoing_records:
        if str(record.get("status") or "").lower() in IN_FLIGHT:
            in_flight.append(record)
        else:
            queued.append(record)

    expected_hours = _compute_expected_interval_hours(scheduled)
    max_age = expected_hours * OVERDUE_FACTOR if expected_hours else None
    last_scheduled_finish = (
        _parse_finished_at(scheduled[-1]) if scheduled else None
    )
    open_findings, worst = _summarize_open_findings(insights)

    common: dict[str, Any] = {
        "schedule": schedule,
        "max_age_hours": round(max_age, 1) if max_age else None,
        "last_scheduled_finish": last_scheduled_finish.isoformat()
        if last_scheduled_finish
        else None,
        "last_investigation": _format_last_investigation(finished[-1])
        if finished
        else None,
        "ongoing_investigations": [
            ongoing.format_ongoing_investigation(r) for r in ongoing_records
        ],
        "open_findings": open_findings,
        "worst_finding": worst,
    }

    if (
        finished
        and str(finished[-1].get("status") or "") == InvestigationStatus.FAILED
    ):
        return Health(
            verdict=FAILING,
            reason="The most recent investigation failed.",
            **common,
        )

    if not standalone and triggers_enabled is False and not ongoing_records:
        return Health(
            verdict=DISABLED,
            reason="Automatic investigations are off.",
            **common,
        )

    if not finished:
        if in_flight:
            reason = (
                f"{_render_count(len(in_flight))} "
                f"{_render_verb(len(in_flight))} running, but none has "
                "finished yet."
            )
        elif queued:
            reason = (
                f"{_render_count(len(queued))} {_render_verb(len(queued))} "
                "scheduled, and none has finished yet."
            )
        elif standalone:
            reason = (
                "No investigation has ever finished. A standalone run has no "
                "scheduler: select Run investigation to start one."
            )
        else:
            reason = (
                "No investigation has ever finished. The scheduler may never "
                "have fired."
            )
        return Health(verdict=NEVER, reason=reason, **common)

    if ongoing_records:
        return Health(
            verdict=WATCHING,
            reason=_render_ongoing_reason(in_flight, queued),
            **common,
        )

    if expected_hours is None or max_age is None:
        return Health(
            verdict=WATCHING,
            reason=(
                "Investigations are finishing. Too few scheduled "
                "investigations so far to know how often to expect them, so "
                "lateness is not being judged yet."
            ),
            **common,
        )

    age_hours = (
        (now - last_scheduled_finish).total_seconds() / 3600
        if last_scheduled_finish
        else None
    )
    if age_hours is not None and age_hours > max_age:
        return Health(
            verdict=OVERDUE,
            reason=(
                "The last scheduled investigation finished "
                f"{_render_duration(age_hours)} ago, and they usually arrive "
                f"every {_render_duration(expected_hours)}."
            ),
            **common,
        )
    return Health(
        verdict=WATCHING,
        reason=(
            "Scheduled investigations are arriving about every "
            f"{_render_duration(expected_hours)}."
        ),
        **common,
    )


def _render_ongoing_reason(
    in_flight: list[dict[str, Any]], queued: list[dict[str, Any]]
) -> str:
    """Formats the reason sentence when ongoing sweeps are active or scheduled.

    Args:
        in_flight: Active `pending` or `running` investigations.
        queued: Active `scheduled` investigations waiting for `due_at`.

    Returns:
        Human-readable summary of ongoing sweeps.
    """
    if in_flight and queued:
        return (
            f"{_render_count(len(in_flight))} running now, and "
            f"{len(queued)} scheduled."
        )
    if in_flight:
        return f"{_render_count(len(in_flight))} running now."
    return f"{_render_count(len(queued))} scheduled to run."


def _render_count(count: int) -> str:
    """Renders a number of investigations with the noun in the right number.

    Args:
        count: How many investigations.

    Returns:
        ``1 investigation`` or ``N investigations``.
    """
    return f"{count} investigation{'' if count == 1 else 's'}"


def _render_duration(hours: float) -> str:
    """Renders a duration in whole hours, or in minutes under one hour.

    A schedule of every 15 minutes would otherwise read "every 0h". The
    minutes are rounded first, so 59.6 minutes read "1h" and not "60 min",
    and less than a minute reads "1 min" and not "0 min".

    Args:
        hours: The duration in hours.

    Returns:
        ``15 min`` under one hour, else ``6h``.
    """
    minutes = round(hours * 60)
    if minutes < 60:
        return f"{max(minutes, 1)} min"
    return f"{hours:.0f}h"


def _render_verb(count: int) -> str:
    """Renders the verb "to be" for a number of investigations.

    Args:
        count: How many investigations.

    Returns:
        ``is`` for one, else ``are``.
    """
    return "is" if count == 1 else "are"


def _list_finished_investigations(
    investigations: list[dict[str, Any]],
) -> list[dict[str, Any]]:
    """Filters and orders investigations that reached a terminal state.

    Orders investigations by parsed timestamps to ensure consistent sorting
    across timezone representations. Cancelled investigations are left out: a
    user stopped them, so they say nothing about whether the loop succeeds,
    and counting one would reset the overdue clock although nothing was
    evaluated.

    Args:
        investigations: List of investigation dictionaries.

    Returns:
        Terminal investigation dictionaries sorted oldest first by completion
        time.
    """
    stamped = [
        (_parse_finished_at(r), r)
        for r in investigations
        if str(r.get("status") or "") != InvestigationStatus.CANCELLED
    ]
    dated = [(when, r) for when, r in stamped if when is not None]
    return [r for _, r in sorted(dated, key=lambda pair: pair[0])]


def _parse_finished_at(investigation: dict[str, Any]) -> dt.datetime | None:
    return ongoing.parse_instant(investigation.get("finished_at"))


def _compute_expected_interval_hours(
    scheduled: list[dict[str, Any]],
) -> float | None:
    """Calculates median interval between scheduled investigations in hours.

    Uses median rather than mean to prevent isolated delays from redefining normal
    cadence.

    Args:
        scheduled: Chronologically sorted scheduled investigation dictionaries.

    Returns:
        Median interval in hours, or None if fewer than
        `MIN_INTERVALS_FOR_OVERDUE` investigations exist.
    """
    if len(scheduled) < MIN_INTERVALS_FOR_OVERDUE:
        return None
    stamps = [_parse_finished_at(r) for r in scheduled]
    gaps = [
        (b - a).total_seconds() / 3600
        for a, b in itertools.pairwise(stamps)
        if a and b
    ]
    positive = [g for g in gaps if g > 0]
    return statistics.median(positive) if positive else None


def _format_last_investigation(
    investigation: dict[str, Any],
) -> dict[str, Any]:
    """Formats the latest finished investigation for badge rendering.

    Returns None for the pass rate and its counts when no trajectory reached a
    verdict, avoiding an inaccurate 0% claim: a sweep whose every evaluation
    errored made no claim about quality at all.

    Investigations can pick risky trajectories more often than others, so the
    sample's own pass rate describes the sample, and `estimated_pass_rate`
    describes all traffic in the window (see `InvestigationCounters`).

    Args:
        investigation: Terminal investigation dictionary.

    Returns:
        Dictionary of formatted investigation metrics and status.
        ``pass_rate`` is the sample's, out of the trajectories that passed or
        failed, as the investigation lists compute it; an eval-service error
        is a failure of the eval service rather than of the agent, so
        ``trajectories_errored`` is reported beside the rate rather than
        counting against it. ``estimated_pass_rate`` is the estimate for all
        traffic over the same denominator, or None when the investigation
        recorded no estimate. ``trajectories_scanned`` is the window's
        trajectories, and ``trajectories_with_risk_signals`` the evaluated
        ones picked with a risk signal.
    """
    counters = InvestigationCounters.model_validate(
        investigation.get("counters") or {}
    )
    counter_map = {
        "trajectories_eval_passed": counters.trajectories_eval_passed,
        "trajectories_eval_failed": counters.trajectories_eval_failed,
        "estimated_trajectories_eval_passed": counters.estimated_trajectories_eval_passed,
        "estimated_trajectories_eval_failed": counters.estimated_trajectories_eval_failed,
    }
    evaluated = counters.trajectories_evaluated
    passed = counters.trajectories_eval_passed
    judged = passed + counters.trajectories_eval_failed
    return {
        "investigation_id": str(investigation.get("investigation_id") or ""),
        "finished_at": investigation.get("finished_at"),
        "status": str(investigation.get("status") or ""),
        "trigger_type": str(investigation.get("trigger_type") or ""),
        "trajectories": evaluated or None,
        "trajectories_judged": judged or None,
        "trajectories_passed": passed if judged else None,
        "trajectories_errored": (
            counters.trajectories_eval_errored if evaluated else None
        ),
        "pass_rate": compute_counter_pass_rate(counter_map),
        "estimated_pass_rate": compute_counter_pass_rate(
            counter_map, estimated=True
        ),
        "trajectories_scanned": (
            counters.trajectories_scanned if evaluated else None
        ),
        "trajectories_with_risk_signals": (
            counters.trajectories_evaluated_with_risk_signals
            if evaluated
            else None
        ),
    }


def _summarize_open_findings(
    insights: list[dict[str, Any]],
) -> tuple[int, dict[str, str] | None]:
    """Summarizes unresolved findings and identifies the highest-occurrence issue.

    Args:
        insights: List of insight dictionaries.

    Returns:
        Tuple of (unresolved count, worst finding summary dictionary or None).
    """
    open_ = [i for i in insights if str(i.get("status") or "") != "RESOLVED"]
    if not open_:
        return 0, None
    worst = max(open_, key=lambda i: int(i.get("trajectory_count") or 0))
    return len(open_), {
        "insight_id": str(worst.get("insight_id") or ""),
        "label": str(worst.get("label") or ""),
    }
