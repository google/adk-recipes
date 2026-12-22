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

"""The ambient-health verdict, at every boundary it has.

The rule is a pure function, so these are about the rule and not about
plumbing: which verdict wins when two could apply, when lateness can be judged
at all, and what the badge is told when a number would be a claim nobody made.
"""

from __future__ import annotations

import datetime as dt
from typing import Any

import pytest
from ambient_quality_agent.tools.investigations import health

NOW = dt.datetime(2026, 9, 11, 12, 0, tzinfo=dt.UTC)


def run(
    *,
    hours_ago: float | None,
    status: str = "done",
    trigger: str = "ambient",
    evaluated: int = 100,
    passed: int = 90,
    errored: int = 0,
    failed: int | None = None,
    investigation_id: str = "r",
) -> dict[str, Any]:
    finished = (
        (NOW - dt.timedelta(hours=hours_ago)).isoformat()
        if hours_ago is not None
        else None
    )
    return {
        "investigation_id": investigation_id,
        "status": status,
        "trigger_type": trigger,
        "finished_at": finished,
        "counters": {
            "trajectories_evaluated": evaluated,
            "trajectories_eval_passed": passed,
            # Every evaluated trajectory reaches a verdict unless a test says
            # otherwise, so a test that cares only about the rate can give the
            # two numbers it is about.
            "trajectories_eval_failed": (
                evaluated - passed - errored if failed is None else failed
            ),
            "trajectories_eval_errored": errored,
        },
    }


def daily(count: int, *, newest_hours_ago: float) -> list[dict[str, Any]]:
    """Builds a sequence of scheduled investigations spaced 24 hours apart.

    Args:
        count: Number of run records to generate.
        newest_hours_ago: Age in hours of the newest run.

    Returns:
        List of generated run dictionaries ordered newest to oldest.
    """
    return [
        run(hours_ago=newest_hours_ago + 24 * i, investigation_id=f"r{i}")
        for i in range(count)
    ]


def insight(label: str, *, traces: int, status: str = "NEW") -> dict[str, Any]:
    return {
        "insight_id": f"ins-{label}",
        "label": label,
        "trajectory_count": traces,
        "status": status,
    }


def assess(runs, insights=()) -> health.Health:
    return health.assess(list(runs), list(insights), now=NOW)


# --------------------------------------------------------------------------- #
# Which verdict wins                                                           #
# --------------------------------------------------------------------------- #


def test_nothing_finished_is_never() -> None:
    verdict = assess([])
    assert verdict.verdict == health.NEVER
    assert "never" in verdict.reason.lower() or "scheduler" in verdict.reason


def test_nothing_finished_in_standalone_says_to_start_a_sweep() -> None:
    """Standalone has no scheduler, so blaming one would send the reader after
    something that does not exist."""
    verdict = health.assess([], [], now=NOW, standalone=True)

    assert verdict.verdict == health.NEVER
    assert "scheduler may never have fired" not in verdict.reason
    assert "Run investigation" in verdict.reason


def test_a_first_run_still_going_is_never_but_says_so() -> None:
    """ "Nothing has finished" and "the scheduler never fired" are different
    things to tell someone who has just deployed."""
    verdict = assess([run(hours_ago=None, status="running")])
    assert verdict.verdict == health.NEVER
    assert "running" in verdict.reason


def test_a_failed_last_run_is_failing() -> None:
    verdict = assess(
        [*daily(4, newest_hours_ago=1)[1:], run(hours_ago=0.5, status="failed")]
    )
    assert verdict.verdict == health.FAILING


def test_failing_outranks_overdue() -> None:
    """A loop that is turning and erroring needs attention now; that it is also
    late is the less useful half of the sentence."""
    runs = daily(4, newest_hours_ago=200)
    runs[-1] = run(hours_ago=200, status="failed", investigation_id="last")

    assert assess(runs).verdict == health.FAILING


def test_a_run_in_flight_suppresses_overdue() -> None:
    """Something is happening right now, which is what the badge is asked."""
    runs = [
        *daily(4, newest_hours_ago=200),
        run(hours_ago=None, status="running"),
    ]

    verdict = assess(runs)

    assert verdict.verdict == health.WATCHING
    assert "running now" in verdict.reason
    assert len(verdict.ongoing_investigations) == 1


def test_a_stale_in_flight_run_does_not_suppress_overdue() -> None:
    """An abandoned pending row older than STALE_IN_FLIGHT_MINUTES must not
    mask an overdue schedule forever."""
    stale_created = (NOW - dt.timedelta(hours=3)).isoformat()
    runs = [
        *daily(4, newest_hours_ago=200),
        {
            **run(hours_ago=None, status="pending", investigation_id="wedged"),
            "created_at": stale_created,
        },
    ]

    verdict = assess(runs)

    assert verdict.verdict == health.OVERDUE
    assert verdict.ongoing_investigations == []


def test_a_scheduled_run_within_grace_suppresses_overdue() -> None:
    """A post-deploy scheduled sweep awaiting `due_at` counts as ongoing."""
    due = (NOW + dt.timedelta(minutes=15)).isoformat()
    runs = [
        *daily(4, newest_hours_ago=200),
        {
            **run(hours_ago=None, status="scheduled", investigation_id="q1"),
            "due_at": due,
        },
    ]

    verdict = assess(runs)

    assert verdict.verdict == health.WATCHING
    assert "scheduled" in verdict.reason
    assert [r["investigation_id"] for r in verdict.ongoing_investigations] == [
        "q1"
    ]


def test_paused_triggers_with_nothing_ongoing_is_disabled() -> None:
    verdict = health.assess(
        daily(4, newest_hours_ago=200), [], now=NOW, triggers_enabled=False
    )

    assert verdict.verdict == health.DISABLED
    assert "off" in verdict.reason.lower()


def test_paused_triggers_still_report_an_ongoing_manual_sweep() -> None:
    runs = [
        *daily(4, newest_hours_ago=200),
        run(hours_ago=None, status="running", trigger="manual"),
    ]

    verdict = health.assess(runs, [], now=NOW, triggers_enabled=False)

    assert verdict.verdict == health.WATCHING
    assert len(verdict.ongoing_investigations) == 1


def test_on_schedule_is_watching() -> None:
    verdict = assess(daily(5, newest_hours_ago=2))
    assert verdict.verdict == health.WATCHING
    assert verdict.max_age_hours == pytest.approx(48.0)


def test_late_by_more_than_the_factor_is_overdue() -> None:
    verdict = assess(daily(5, newest_hours_ago=49))
    assert verdict.verdict == health.OVERDUE
    assert "49h ago" in verdict.reason


def test_late_but_inside_the_factor_is_still_watching() -> None:
    """Two intervals, not one: an investigation that starts on time still takes time to
    finish. At one interval a healthy daily deployment is amber every day, and
    a badge that is always amber is one nobody reads."""
    assert assess(daily(5, newest_hours_ago=47)).verdict == health.WATCHING


# --------------------------------------------------------------------------- #
# When lateness can be judged at all                                           #
# --------------------------------------------------------------------------- #


def test_too_few_runs_to_know_the_rhythm_is_not_overdue() -> None:
    """A deployment that has run twice has no rhythm to be late against, and a
    red badge on a healthy new install is worse than no judgement."""
    verdict = assess(daily(2, newest_hours_ago=500))

    assert verdict.verdict == health.WATCHING
    assert verdict.max_age_hours is None
    assert "too few" in verdict.reason.lower()


def test_the_interval_is_the_median_not_the_mean() -> None:
    """One outage should not redefine normal, and the mean is exactly what an
    outage moves."""
    stamps = [0, 24, 48, 500, 524]  # one long gap in the middle
    runs = [run(hours_ago=h, investigation_id=f"r{h}") for h in stamps]

    # Newest finished 0h ago; gaps are 24, 24, 452, 24 -> median 24.
    assert assess(runs).max_age_hours == pytest.approx(48.0)


def test_manual_runs_do_not_set_the_rhythm() -> None:
    """Someone clicking the button twice is not a schedule, and counting it as
    one would make a genuinely stalled loop look healthy."""
    runs = [
        *daily(3, newest_hours_ago=200),
        run(hours_ago=1, trigger="manual", investigation_id="m1"),
        run(hours_ago=2, trigger="manual", investigation_id="m2"),
    ]

    verdict = assess(runs)

    assert verdict.verdict == health.OVERDUE
    # The badge still reports the newest run, manual or not.
    assert verdict.last_investigation["trigger_type"] == "manual"
    # But the lateness is measured against the scheduled one.
    assert verdict.last_scheduled_finish is not None


def test_custom_runs_do_not_set_the_rhythm() -> None:
    """Verify custom investigations do not update scheduled cadence intervals in health assessments."""
    runs = [
        *daily(3, newest_hours_ago=200),
        run(hours_ago=1, trigger="custom", investigation_id="c1"),
        run(hours_ago=2, trigger="custom", investigation_id="c2"),
    ]

    verdict = assess(runs)

    assert verdict.verdict == health.OVERDUE
    assert verdict.last_scheduled_finish is not None


# --------------------------------------------------------------------------- #
# What the badge is told                                                       #
# --------------------------------------------------------------------------- #


def test_a_run_that_evaluated_nothing_has_no_pass_rate() -> None:
    """Null, not zero: 0% is a claim about quality that the investigation did not make."""
    verdict = assess([run(hours_ago=1, evaluated=0, passed=0)])

    assert verdict.last_investigation["trajectories"] is None
    assert verdict.last_investigation["trajectories_judged"] is None
    assert verdict.last_investigation["trajectories_passed"] is None
    assert verdict.last_investigation["trajectories_errored"] is None
    assert verdict.last_investigation["pass_rate"] is None


def test_a_pass_rate_is_reported_as_a_fraction() -> None:
    verdict = assess([run(hours_ago=1, evaluated=200, passed=150)])
    assert verdict.last_investigation["pass_rate"] == pytest.approx(0.75)
    assert verdict.last_investigation["trajectories"] == 200
    assert verdict.last_investigation["trajectories_judged"] == 200


def test_errored_evaluations_are_left_out_of_the_pass_rate() -> None:
    """The rate the investigation lists show, so the home page and the list
    cannot disagree about one investigation. An eval-service error is a
    failure of the eval service, not of the watched agent."""
    verdict = assess(
        [run(hours_ago=1, evaluated=10, passed=6, failed=2, errored=2)]
    )

    assert verdict.last_investigation["pass_rate"] == pytest.approx(0.75)
    assert verdict.last_investigation["trajectories"] == 10
    assert verdict.last_investigation["trajectories_judged"] == 8
    assert verdict.last_investigation["trajectories_passed"] == 6
    assert verdict.last_investigation["trajectories_errored"] == 2


def test_a_run_whose_every_evaluation_errored_has_no_pass_rate() -> None:
    """A reviewer outage across a whole sweep judged nothing, so it made no
    claim about quality; 0% would report the outage as total failure of the
    watched agent."""
    verdict = assess(
        [run(hours_ago=1, evaluated=50, passed=0, failed=0, errored=50)]
    )

    assert verdict.last_investigation["pass_rate"] is None
    assert verdict.last_investigation["trajectories_judged"] is None
    assert verdict.last_investigation["trajectories_passed"] is None
    # The sweep still read 50 trajectories, and the badge says what became of
    # them rather than reporting nothing at all.
    assert verdict.last_investigation["trajectories"] == 50
    assert verdict.last_investigation["trajectories_errored"] == 50


def test_the_pass_rate_for_all_traffic_reads_the_estimates() -> None:
    """A weighted sample over-represents failures, so the sample's own pass
    rate understates the window's."""
    record = run(hours_ago=1, evaluated=100, passed=60)
    record["counters"].update(
        trajectories_scanned=5000,
        estimated_trajectories_eval_passed=4500,
        estimated_trajectories_eval_failed=500,
        trajectories_evaluated_with_risk_signals=35,
    )

    last = assess([record]).last_investigation

    assert last["pass_rate"] == pytest.approx(0.6)
    assert last["estimated_pass_rate"] == pytest.approx(0.9)
    assert last["trajectories_scanned"] == 5000
    assert last["trajectories_with_risk_signals"] == 35


def test_the_estimated_pass_rate_leaves_out_errored_evaluations() -> None:
    """As the investigation lists compute it, so both show one rate."""
    record = run(hours_ago=1, evaluated=100, passed=60)
    record["counters"].update(
        estimated_trajectories_eval_passed=19,
        estimated_trajectories_eval_failed=6,
    )

    last = assess([record]).last_investigation

    assert last["estimated_pass_rate"] == pytest.approx(19 / 25)


def test_an_investigation_recorded_without_estimates_has_no_estimated_rate() -> (
    None
):
    last = assess(
        [run(hours_ago=1, evaluated=100, passed=60)]
    ).last_investigation

    assert last["estimated_pass_rate"] is None
    assert last["pass_rate"] == pytest.approx(0.6)


def test_open_findings_exclude_resolved_ones() -> None:
    verdict = assess(
        daily(3, newest_hours_ago=1),
        [
            insight("small", traces=5),
            insight("big", traces=500),
            insight("gone", traces=900, status="RESOLVED"),
        ],
    )

    assert verdict.open_findings == 2
    assert verdict.worst_finding["label"] == "big"


def test_no_findings_is_zero_and_nothing_worst() -> None:
    verdict = assess(daily(3, newest_hours_ago=1))
    assert verdict.open_findings == 0
    assert verdict.worst_finding is None


def test_with_no_schedule_given_the_reason_still_describes_the_rhythm() -> None:
    """A paused schedule, or one the engine cannot read, reaches the card as
    null; the card falls back to `reason`, which is why the reason always says
    something about the rhythm."""
    verdict = assess(daily(4, newest_hours_ago=1))
    assert verdict.schedule is None
    assert verdict.reason


def test_the_payload_carries_every_field_the_badge_reads() -> None:
    payload = assess(
        daily(4, newest_hours_ago=1), [insight("x", traces=1)]
    ).to_payload()

    assert set(payload) == {
        "verdict",
        "reason",
        "schedule",
        "max_age_hours",
        "last_scheduled_finish",
        "last_investigation",
        "ongoing_investigations",
        "open_findings",
        "worst_finding",
    }


def test_an_unparseable_finish_time_does_not_crash_the_verdict() -> None:
    """A row written by an older engine should cost that row, not the badge."""
    runs = [
        *daily(4, newest_hours_ago=1),
        {
            "investigation_id": "bad",
            "status": "done",
            "finished_at": "not a date",
        },
    ]

    assert assess(runs).verdict == health.WATCHING


# --------------------------------------------------------------------------- #
# The words of the reason                                                      #
# --------------------------------------------------------------------------- #
# The dashboard prints the reason under the verdict word for word, so it uses
# the dashboard's word for the thing, "investigation", and real plurals.


def _build_ongoing_runs(status: str, count: int) -> list[dict[str, Any]]:
    """Builds investigations that are ongoing now.

    Args:
        status: ``running`` or ``scheduled``.
        count: How many to build.

    Returns:
        The investigations; a scheduled one is due in 15 minutes.
    """
    due = (NOW + dt.timedelta(minutes=15)).isoformat()
    return [
        {
            **run(
                hours_ago=None, status=status, investigation_id=f"{status}{n}"
            ),
            **({"due_at": due} if status == "scheduled" else {}),
        }
        for n in range(count)
    ]


_PAST = daily(4, newest_hours_ago=2)

_REASONS = [
    (
        [run(hours_ago=1, status="failed")],
        {},
        health.FAILING,
        "The most recent investigation failed.",
    ),
    (
        _PAST,
        {"triggers_enabled": False},
        health.DISABLED,
        "Automatic investigations are off.",
    ),
    (
        _build_ongoing_runs("running", 1),
        {},
        health.NEVER,
        "1 investigation is running, but none has finished yet.",
    ),
    (
        _build_ongoing_runs("running", 2),
        {},
        health.NEVER,
        "2 investigations are running, but none has finished yet.",
    ),
    (
        _build_ongoing_runs("scheduled", 1),
        {},
        health.NEVER,
        "1 investigation is scheduled, and none has finished yet.",
    ),
    (
        _build_ongoing_runs("scheduled", 3),
        {},
        health.NEVER,
        "3 investigations are scheduled, and none has finished yet.",
    ),
    (
        [],
        {"standalone": True},
        health.NEVER,
        "No investigation has ever finished. A standalone run has no "
        "scheduler: select Run investigation to start one.",
    ),
    (
        [],
        {},
        health.NEVER,
        "No investigation has ever finished. The scheduler may never have "
        "fired.",
    ),
    (
        [*_PAST, *_build_ongoing_runs("running", 1)],
        {},
        health.WATCHING,
        "1 investigation running now.",
    ),
    (
        [*_PAST, *_build_ongoing_runs("running", 2)],
        {},
        health.WATCHING,
        "2 investigations running now.",
    ),
    (
        [*_PAST, *_build_ongoing_runs("scheduled", 1)],
        {},
        health.WATCHING,
        "1 investigation scheduled to run.",
    ),
    (
        [*_PAST, *_build_ongoing_runs("scheduled", 2)],
        {},
        health.WATCHING,
        "2 investigations scheduled to run.",
    ),
    (
        [
            *_PAST,
            *_build_ongoing_runs("running", 1),
            *_build_ongoing_runs("scheduled", 2),
        ],
        {},
        health.WATCHING,
        "1 investigation running now, and 2 scheduled.",
    ),
    (
        [
            *_PAST,
            *_build_ongoing_runs("running", 2),
            *_build_ongoing_runs("scheduled", 1),
        ],
        {},
        health.WATCHING,
        "2 investigations running now, and 1 scheduled.",
    ),
    (
        daily(2, newest_hours_ago=500),
        {},
        health.WATCHING,
        "Investigations are finishing. Too few scheduled investigations so "
        "far to know how often to expect them, so lateness is not being "
        "judged yet.",
    ),
    (
        daily(5, newest_hours_ago=49),
        {},
        health.OVERDUE,
        "The last scheduled investigation finished 49h ago, and they usually "
        "arrive every 24h.",
    ),
    (
        daily(5, newest_hours_ago=2),
        {},
        health.WATCHING,
        "Scheduled investigations are arriving about every 24h.",
    ),
]


@pytest.mark.parametrize(
    ("runs", "options", "verdict", "reason"),
    _REASONS,
    ids=[reason for _, _, _, reason in _REASONS],
)
def test_every_reason_says_investigation_in_the_right_number(
    runs: list[dict[str, Any]],
    options: dict[str, Any],
    verdict: str,
    reason: str,
) -> None:
    assessed = health.assess(runs, [], now=NOW, **options)

    assert assessed.verdict == verdict
    assert assessed.reason == reason
    assert "sweep" not in assessed.reason.lower()
    assert "(s)" not in assessed.reason


def _build_spaced_runs(
    minutes: int, count: int, *, newest_minutes_ago: float
) -> list:
    """Builds scheduled investigations a fixed number of minutes apart.

    Args:
        minutes: The interval between them.
        count: How many to build.
        newest_minutes_ago: Age in minutes of the newest one.

    Returns:
        The investigations, newest first.
    """
    return [
        run(
            hours_ago=(newest_minutes_ago + minutes * n) / 60,
            investigation_id=f"r{n}",
        )
        for n in range(count)
    ]


@pytest.mark.parametrize(
    ("hours", "text"),
    [
        (59.6 / 60, "1h"),
        (59.4 / 60, "59 min"),
        (20 / 3600, "1 min"),
        (0.0, "1 min"),
        (89 / 60, "1h"),
        (0.25, "15 min"),
        (6.0, "6h"),
    ],
)
def test_a_duration_is_rounded_to_minutes_before_it_is_worded(
    hours: float, text: str
) -> None:
    """Not "60 min" a breath before "1h", and not "0 min"."""
    assert health._render_duration(hours) == text


@pytest.mark.parametrize(
    ("runs", "verdict", "reason"),
    [
        (
            _build_spaced_runs(15, 6, newest_minutes_ago=5),
            health.WATCHING,
            "Scheduled investigations are arriving about every 15 min.",
        ),
        (
            _build_spaced_runs(15, 6, newest_minutes_ago=40),
            health.OVERDUE,
            "The last scheduled investigation finished 40 min ago, and they "
            "usually arrive every 15 min.",
        ),
        (
            _build_spaced_runs(15, 6, newest_minutes_ago=200),
            health.OVERDUE,
            "The last scheduled investigation finished 3h ago, and they "
            "usually arrive every 15 min.",
        ),
        (
            _build_spaced_runs(1, 6, newest_minutes_ago=1),
            health.WATCHING,
            "Scheduled investigations are arriving about every 1 min.",
        ),
        (
            _build_spaced_runs(30, 6, newest_minutes_ago=59),
            health.WATCHING,
            "Scheduled investigations are arriving about every 30 min.",
        ),
        (
            _build_spaced_runs(60, 6, newest_minutes_ago=121),
            health.OVERDUE,
            "The last scheduled investigation finished 2h ago, and they "
            "usually arrive every 1h.",
        ),
    ],
)
def test_a_duration_under_one_hour_is_worded_in_minutes(
    runs: list[dict[str, Any]], verdict: str, reason: str
) -> None:
    """A schedule of every 15 minutes read "every 0h"."""
    assessed = assess(runs)

    assert (assessed.verdict, assessed.reason) == (verdict, reason)
