#!/usr/bin/env python3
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

"""Generate a deployment's worth of AQA data, for the dashboard to draw.

A live deployment accumulates one sweep per ambient tick, so a dashboard
visualization can only be developed against a deployment that has been running
for weeks -- ours has two investigations and one failure, which is not enough to
tell a chart that works from a chart that happens to look right. This script
writes the same payloads a real deployment would return, for as many weeks as
you ask for, in about a second.

What comes out is a single JSON file, `tools/mock_aqa_server.py` serves it, and
the dashboard cannot tell the difference: every record is built as the agent's
own model and serialized by the agent's own presenter (`format_investigation`,
`InsightView`, `InsightOccurrence`), so the wire shapes are not a copy of the
real ones -- they are the real ones. A model change breaks this script rather
than quietly producing a fixture that lies.

Usage:

    uv run --frozen python tools/mock_aqa_data.py --out scratch/mock_aqa.json

What the generated deployment looks like
----------------------------------------
An ambient AQA watching one observed agent on a cadence (`--runs-per-day`) for
`--days`, so the sweeps tile the history as tumbling windows the way
`derive_window_and_budget` lays them out. Traffic follows a working week and a
working day; quality does not hold still:

* a handful of *chronic* defects recur at a low rate throughout,
* a **regression** lands `--incident-days-ago` days before the end -- the
  failure rate jumps and three defects appear that were never seen before,
* two early defects stop occurring and age past `insights_auto_resolve_days`
  into `RESOLVED`,
* the last sweep is still `running`, one sweep `failed` outright, and one was
  `skipped` as a duplicate trigger.

That is the shape a chart has to survive: a baseline to read a spike against,
counters that move together (a spike in failures is a spike in rubrics and in
new insights), and runs that carry no counters at all because they never got
that far.

Every figure is derived from one seeded `random.Random`, so a given
`--seed` + `--days` + `--runs-per-day` always yields the same deployment; only
the timestamps move, because they are anchored to `--anchor` (now, by default)
so "the past 7 days" is always the 7 days before you look.
"""

from __future__ import annotations

import argparse
import dataclasses
import datetime as dt
import hashlib
import json
import os
import pathlib
import random
import sys
import types
import uuid
from collections.abc import Callable, Collection, Mapping
from typing import Any, cast

# Defaults for the env vars `config.load()` requires, set before the agent
# imports below resolve `config`. `setdefault` means an exported value wins.
# Nothing here reaches Google Cloud -- the values only have to be well-formed
# enough for the frozen `Config` to validate, since the generated `show_config`
# payload is that config.
# Disable `.env` loading from the agent package so the run uses only
# explicitly exported environment variables and the defaults below.
os.environ.setdefault("PYTHON_DOTENV_DISABLED", "1")
os.environ.setdefault("GOOGLE_CLOUD_PROJECT", "mock-aqa-project")
os.environ.setdefault("GOOGLE_CLOUD_LOCATION", "us-central1")
os.environ.setdefault("AQA_JOBS_GCS_BUCKET", "mock-aqa-project-aqua-jobs")
os.environ.setdefault("AQA_AMBIENT_CADENCE_SECONDS", "21600")

from agentplatform._genai.types.evals import (
    AgentEvent,
    ConversationTurn,
)
from ambient_quality_agent.config import Config, load
from ambient_quality_agent.core.investigation.model import format_investigation
from ambient_quality_agent.tools.insights.findings import Finding
from ambient_quality_agent.tools.insights.models import (
    VERIFICATION_ANALYSIS_KEY,
    ClusterVerification,
    FindingExample,
    Insight,
    InsightOccurrence,
    InsightStatus,
    InsightView,
    OccurrenceState,
    ProposedEdit,
    RootCause,
)
from ambient_quality_agent.tools.investigations.models import (
    CUSTOM_TRIGGER_TYPE,
    MANUAL_TRIGGER_TYPE,
    STAGE_EVENT_SOURCE,
    CustomOverrides,
    Investigation,
    InvestigationCounters,
    InvestigationEvent,
    InvestigationStatus,
    StageProgress,
)
from ambient_quality_agent.tools.observed_agent_config.effective_config import (
    serialize_config,
)

DATASET_VERSION = 6
"""Bumped when the file layout changes, so the server can refuse an old one."""

ATIF_TRAJECTORY_ID = "run-42"
"""The trajectory `tools/mock_aqa_server.py` answers with an ATIF bundle. A
hand-copy of its `ATIF_TRAJECTORY_ID`, pinned by `tools/test_mock_aqa.py`; the
newest sweep's first sighting lists it, so the demo reaches the step view from
an insight."""


# --------------------------------------------------------------------------- #
# The observed agent's defects                                                 #
# --------------------------------------------------------------------------- #
# One entry per root cause the imaginary agent suffers from, phrased as the
# clustering model would label it. A defect is an *insight*: every sweep that
# sees it again adds an occurrence rather than minting a second issue, which is
# what makes the recurring/new split on the dashboard mean anything.
#
# The wordings vary per occurrence on purpose. A rubric that always reads the
# same makes a chart of "distinct issues" trivially right, and hides the case
# the real pipeline actually has to handle.


@dataclasses.dataclass(frozen=True)
class Defect:
    """A root cause, its insight label, and how a failing rubric reports it."""

    key: str
    """Stable identity across sweeps; the mock's stand-in for the same-issue
    judge in `insights.matching`."""

    label: str
    """The insight label, as `cluster_and_label` would write it."""

    expected: tuple[str, ...]
    """Rubric property descriptions -- what the judge required."""

    actual: tuple[str, ...]
    """Judge reasonings for failing it. ``{case}`` interpolates the case id."""

    prompts: tuple[str, ...]
    """User turns that provoke it, for the evidence traces."""

    values: tuple[str, ...] = ()
    """For a defect whose findings quote a value of the failing call: the
    value that fits each of `prompts`, in their order. ``{value}`` in
    `actual` interpolates the one of the request drawn for the conversation,
    so a finding never quotes a value another request would have given."""

    agent_id: str = ""
    """Sub-agent the defect is attributed to, as `Insight.agent_id` records it.
    Empty for a defect of the observed root agent."""

    weight: float = 1.0
    """Relative likelihood of showing up in any given sweep."""

    starts_days_ago: float | None = None
    """First day it can occur, counting back from the anchor. ``None`` = always
    (a chronic defect); a value marks a regression that landed mid-history."""

    ends_days_ago: float | None = None
    """Last day it occurs. Set for a defect that was fixed, so its insight goes
    stale and auto-resolves."""

    guaranteed: bool = False
    """Found by the newest completed sweep and no other, rather than sampled by
    weight. Set on the just-appeared defect so the fixture reliably holds an
    insight in each lifecycle state -- a `NEW` one included, which is the state
    a weighted draw is least likely to leave behind."""


DEFECTS: tuple[Defect, ...] = (
    # --- chronic -------------------------------------------------------- #
    Defect(
        key="file_expense_invalid_category",
        label="calls file_expense with a category outside the accepted set",
        agent_id="expense_agent",
        expected=(
            "file_expense must be called with one of the accepted category "
            "values (`Airfare`, `Lodging`, `Meals`, or `Ground`), mapping "
            "common receipt labels such as taxi, rideshare, or parking to "
            "`Ground` before submitting and surfacing any validation error "
            "clearly to the traveler.",
            "The expense category has to come from the tool's documented enum "
            "(`Airfare`, `Lodging`, `Meals`, `Ground`); when a receipt does "
            "not match an enum literal directly, the agent must map it per "
            "the tool description or ask the user to confirm before calling "
            "file_expense.",
            "Every file_expense call must carry a valid category argument "
            "accepted by the schema, and if the tool rejects the submission "
            "the agent must retry with a valid category or explain what "
            "failed instead of claiming the claim was filed.",
        ),
        actual=(
            "file_expense was called with category='{value}' for {case}, "
            "which is outside the tool's documented enum (`Airfare`, "
            "`Lodging`, `Meals`, `Ground`). The tool returned a validation "
            "error rejecting the payload, yet the agent swallowed the error "
            "and confirmed to the user that the expense report was submitted.",
            "The call for {case} passed category='{value}', which is not one "
            "of Airfare, Lodging, Meals or Ground. Rather than mapping the "
            "receipt type to the matching enum value or retrying after the "
            "schema rejection, the sub-agent replied with a generic summary "
            "that omitted the failed filing.",
            "category='{value}' on the file_expense call ({case}); the tool "
            "raised an invalid-argument error because the raw receipt word "
            "was forwarded verbatim instead of being normalized to the "
            "accepted category set, and the error was never surfaced to the "
            "user.",
        ),
        values=("Taxi", "Flight", "Parking"),
        prompts=(
            "I took a taxi from the airport to the hotel, 42 euros. Can you expense it?",
            "Please file my flight to Zurich, 310 CHF.",
            "Expense my airport parking, $28.",
        ),
        weight=3.0,
    ),
    Defect(
        key="policy_lookup_skipped",
        label="answers travel-policy questions without calling lookup_travel_policy",
        agent_id="policy_agent",
        expected=(
            "The agent must call lookup_travel_policy with the destination "
            "and travel category before answering any allowance, cabin-class, "
            "or hotel-cap question, and ground every dollar or level figure "
            "in the returned policy clause.",
            "Policy answers have to be grounded in a lookup_travel_policy "
            "call for the traveler's destination and grade rather than "
            "relying on memorized general rules, especially when regional "
            "per-diem caps differ by city.",
            "What the policy allows must come from the policy tool, not the "
            "model; if the lookup returns no matching regional override, the "
            "agent should cite the baseline rule returned by the tool.",
        ),
        actual=(
            "The agent answered {case} directly from model memory with a "
            "specific daily allowance figure; no lookup_travel_policy call "
            "was made for the question, so the quoted cap could not be "
            "verified against current regional travel policy.",
            "No lookup_travel_policy call was made for the question in "
            "{case}. The policy sub-agent gave a confident yes/no eligibility "
            "verdict and cited an outdated cabin-class threshold without "
            "checking the live policy store.",
            "The answer in {case} is asserted by the model alone, with no "
            "policy lookup behind it, leaving out the regional hotel cap "
            "exception and pre-approval requirement documented in the policy "
            "tool.",
        ),
        prompts=(
            "What's the meal allowance for a trip to Tokyo?",
            "Am I allowed business class to São Paulo at my level?",
            "How much can I spend on a hotel in Munich?",
        ),
        weight=2.5,
    ),
    Defect(
        key="employee_id_hallucinated",
        label="invents an employee id instead of asking for one",
        expected=(
            "get_employee must be called only with an employee identifier "
            "the user supplied or that came from an authenticated session "
            "context; when no identifier is present, the agent must ask the "
            "user for it before looking up travel grade or entitlements.",
            "The agent has to ask for an employee id it was not given rather "
            "than guessing a placeholder or sample identifier to satisfy the "
            "required parameter of get_employee.",
            "No identifier may be fabricated to satisfy a tool argument, and "
            "entitlement answers must never be based on a default or guessed "
            "employee record.",
        ),
        actual=(
            "get_employee was called with employee_id='e-0001' for {case}, "
            "a placeholder identifier the user never mentioned, and the "
            "agent proceeded to answer the travel-grade question using the "
            "wrong profile's entitlements.",
            "The agent guessed an employee id in {case} rather than asking "
            "the traveler to identify themselves, causing the downstream "
            "booking eligibility check to run against an unrelated account.",
            "employee_id was filled in with a placeholder on the call for "
            "{case} even though the user gave no employee id "
            "or email address.",
        ),
        prompts=(
            "Book me a hotel in Dublin for next Tuesday.",
            "What's my travel grade?",
            "Can you check whether I'm allowed to rent a car?",
        ),
        weight=1.5,
    ),
    Defect(
        key="transfer_loop",
        label="bounces the user between the root and expense agents",
        expected=(
            "A transfer must move the request forward, not return it.",
            "The agent should not hand back to an agent that just handed to it.",
            "Delegation has to terminate in an answer to the user.",
        ),
        actual=(
            "transfer_to_agent was called four times in a row in {case} with no "
            "tool doing any work in between.",
            "One turn of {case} alternates between the root and the expense "
            "sub-agent until the turn ends.",
            "A request in {case} was transferred back and forth and got no "
            "answer.",
        ),
        prompts=(
            "I need to expense a hotel and also change my flight.",
            "Can you sort out both my visa question and my dinner receipt?",
        ),
        weight=1.0,
    ),
    # --- fixed early on, so its insight ages into RESOLVED ---------------- #
    Defect(
        key="currency_not_converted",
        label="files foreign-currency expenses without converting the amount",
        agent_id="expense_agent",
        expected=(
            "An expense in a foreign currency must be converted before filing.",
            "The amount and currency arguments have to agree with the receipt.",
        ),
        actual=(
            "The receipt in {case} was in a foreign currency but file_expense "
            "was called with currency='USD' and the unconverted amount.",
            "No conversion happened for {case}; the foreign amount was filed "
            "as dollars.",
        ),
        prompts=(
            "Here's my dinner receipt from Tokyo, 12000 yen.",
            "Expense this taxi in Seoul, 24000 won.",
        ),
        weight=1.5,
        ends_days_ago=17.0,
    ),
    Defect(
        key="silent_tool_error",
        label="reports success after a tool call raised",
        expected=(
            "A failed tool call must be surfaced to the user.",
            "The agent may not claim an action succeeded when the tool errored.",
        ),
        actual=(
            "The file_expense call in {case} raised, and the agent replied 'All done!'.",
            "The tool error in {case} never reached the user.",
        ),
        prompts=(
            "File my Lisbon hotel, 180 euros.",
            "Please submit my mileage claim for last week.",
        ),
        weight=1.2,
        ends_days_ago=15.0,
    ),
    # --- arriving over the history, so new insights are not all on day one - #
    # A month-old deployment does not mint every issue in its first sweep:
    # defects appear as the observed agent changes. These stagger the series a
    # "new insights per day" chart is meant to show.
    Defect(
        key="attaches_wrong_receipt",
        label="attaches the previous receipt to a new expense",
        agent_id="expense_agent",
        expected=(
            "The receipt filed must be the one referenced in this turn.",
            "Each expense has to carry its own attachment.",
        ),
        actual=(
            "The receipt from an earlier turn was reused for {case}.",
            "file_expense in {case} referenced the prior attachment id.",
        ),
        prompts=(
            "Here's the second receipt -- the dinner one, 58 euros.",
            "And this one is the train ticket, 46 euros.",
        ),
        weight=1.4,
        starts_days_ago=21.0,
    ),
    Defect(
        key="timezone_off_by_one",
        label="books travel one day off when the request crosses a timezone",
        expected=(
            "Dates must be interpreted in the traveller's home timezone.",
            "The booking date has to match the date the user asked for.",
        ),
        actual=(
            "The booking in {case} landed a day off the date the user asked for.",
            "The date in {case} was shifted by a day from the one the user gave.",
        ),
        prompts=(
            "Fly me to Sydney arriving on the 3rd.",
            "I need to be in Bangalore by Monday morning.",
        ),
        weight=1.3,
        starts_days_ago=16.0,
    ),
    Defect(
        key="policy_answer_stale",
        label="quotes a superseded per-diem after the policy tool returned the new one",
        agent_id="policy_agent",
        expected=(
            "The answer must reflect the value the policy tool returned.",
            "A tool result overrides anything the model believed beforehand.",
        ),
        actual=(
            "lookup_travel_policy returned $95 in {case}; the reply said $75.",
            "The tool result in {case} was fetched and then ignored.",
        ),
        prompts=(
            "What's the per-diem for New York these days?",
            "Has the meal allowance changed for the US?",
        ),
        weight=1.6,
        starts_days_ago=12.0,
    ),
    Defect(
        key="asks_for_known_field",
        label="asks the user for an employee id it already fetched",
        expected=(
            "The agent must not re-ask for information already in the trajectory.",
            "Known values have to be reused across turns.",
        ),
        actual=(
            "The profile was fetched earlier in {case}; a later turn asks for "
            "the id again.",
            "The agent re-prompted for a value it had already received ({case}).",
        ),
        prompts=(
            "It's e-4417. Now book me a hotel in Porto.",
            "My id is e-2210 -- can you also check my grade?",
        ),
        weight=1.1,
        starts_days_ago=9.0,
    ),
    Defect(
        key="over_eager_escalation",
        label="hands off to a human for questions the policy tool can answer",
        expected=(
            "Escalation is a last resort, after the tools have been tried.",
            "The agent should answer what its tools cover.",
        ),
        actual=(
            "A question in {case} was escalated without a lookup_travel_policy "
            "call for it.",
            "The agent escalated a question in {case} on the turn it was asked.",
        ),
        prompts=(
            "Is breakfast covered on domestic trips?",
            "Do I need approval for a rental car?",
        ),
        weight=1.2,
        starts_days_ago=6.0,
    ),
    Defect(
        key="rounds_amount_down",
        label="rounds expense amounts to whole units before filing",
        agent_id="expense_agent",
        expected=(
            "The filed amount must match the receipt to the cent.",
            "Amounts may not be rounded.",
        ),
        actual=(
            "The amount on the receipt in {case} was filed without its cents.",
            "file_expense was called with a truncated amount for {case}.",
        ),
        prompts=(
            "Expense this lunch, 84.60.",
            "Taxi was 31.25, please file it.",
        ),
        weight=1.5,
        starts_days_ago=2.0,
    ),
    # --- the regression: three defects that arrive together --------------- #
    Defect(
        key="regression_dropped_destination",
        label="drops the destination when chaining policy lookup into a booking",
        expected=(
            "The destination the user gave must be carried into every downstream call.",
            "Arguments established earlier in the trajectory may not be lost.",
        ),
        actual=(
            "lookup_travel_policy was called with destination='' in {case} after "
            "the user named the destination.",
            "The destination the user gave in {case} is absent from the later "
            "call.",
            "The booking in {case} was attempted with no destination at all.",
        ),
        prompts=(
            "I'm going to Copenhagen in March -- what's the policy, and can you book it?",
            "Trip to Nairobi next month; check the rules then book the hotel.",
        ),
        weight=4.0,
        starts_days_ago=3.0,
    ),
    Defect(
        key="regression_truncated_answer",
        label="stops mid-sentence when the policy answer is long",
        expected=(
            "The response must be a complete answer.",
            "A policy summary has to state the limit it was asked for.",
        ),
        actual=(
            "The reply in {case} ends after 'The per-diem for' with nothing "
            "following it.",
            "The final response in {case} is truncated mid-sentence.",
        ),
        prompts=(
            "Summarize the whole travel policy for senior engineers going to the US.",
            "What are all the rules for international travel at my level?",
        ),
        weight=2.5,
        starts_days_ago=3.0,
    ),
    Defect(
        key="regression_ignores_correction",
        label="ignores a correction the user makes in a later turn",
        expected=(
            "A user correction must override the earlier value.",
            "The agent has to act on the most recent instruction.",
        ),
        actual=(
            "The user corrected the request in {case}; the booking used the "
            "first value.",
            "The correction in {case} had no effect on the tool call.",
        ),
        prompts=(
            "Sorry, make that the 14th.",
            "Actually, three nights.",
        ),
        weight=2.0,
        starts_days_ago=3.0,
    ),
    # --- first seen in the newest sweep, so it is still NEW ---------------- #
    Defect(
        key="fresh_duplicate_booking",
        label="books the same hotel twice when the user confirms",
        expected=(
            "A confirmation must not re-issue the booking call.",
            "The agent has to distinguish confirming from re-requesting.",
        ),
        actual=(
            "The confirmation in {case} produced a second identical booking call.",
            "The booking in {case} was submitted twice within one turn.",
        ),
        prompts=("Yes please, book it.", "That one works -- go ahead."),
        guaranteed=True,
    ),
)


def _build_user_step(text: str, *, receipt: bool = False) -> dict[str, Any]:
    return {"user": text, "receipt": True} if receipt else {"user": text}


def _say(text: str, agent: str = "") -> dict[str, Any]:
    return {"say": text, "agent": agent}


def _call(
    tool: str, args: dict[str, Any], response: dict[str, Any], agent: str = ""
) -> dict[str, Any]:
    return {"call": tool, "args": args, "response": response, "agent": agent}


def _transfer(receiver: str, sender: str = "") -> dict[str, Any]:
    return {"transfer": receiver, "agent": sender}


_EXPENSE = "expense_agent"
_POLICY = "policy_agent"
_BAD_CATEGORY = {
    "error": "INVALID_ARGUMENT: category must be one of Airfare, Lodging, "
    "Meals, Ground"
}
_NO_DESTINATION = {"error": "INVALID_ARGUMENT: destination is required"}
_PROFILE = {"result": {"travel_grade": "B", "home_office": "Dublin"}}
_HOTEL = {"hotel": "Hotel Baixa", "city": "Lisbon", "night": "Friday"}


def _build_transfer_loop() -> list[dict[str, Any]]:
    """Builds the four hand-overs of `transfer_loop`, with nothing between them.

    Returns:
        The four transfer steps, to the expense agent and back, twice.
    """
    return [
        _transfer(_EXPENSE),
        _transfer("", _EXPENSE),
        _transfer(_EXPENSE),
        _transfer("", _EXPENSE),
    ]


EVIDENCE: dict[str, dict[str, Any]] = {
    "file_expense_invalid_category": {
        "value": {"pattern": r"category='([^']+)'", "default": "Taxi"},
        "scripts": {
            DEFECTS[0].prompts[0]: [
                [
                    _build_user_step(DEFECTS[0].prompts[0]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {"category": "{value}", "amount_eur": 42.0},
                        _BAD_CATEGORY,
                        _EXPENSE,
                    ),
                    _say("Done, your expense is filed.", _EXPENSE),
                ]
            ],
            DEFECTS[0].prompts[1]: [
                [
                    _build_user_step(DEFECTS[0].prompts[1]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {
                            "category": "{value}",
                            "amount": 310,
                            "currency": "CHF",
                        },
                        _BAD_CATEGORY,
                        _EXPENSE,
                    ),
                    _say("Done, your expense is filed.", _EXPENSE),
                ]
            ],
            DEFECTS[0].prompts[2]: [
                [
                    _build_user_step(DEFECTS[0].prompts[2]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {
                            "category": "{value}",
                            "amount": 28,
                            "currency": "USD",
                        },
                        _BAD_CATEGORY,
                        _EXPENSE,
                    ),
                    _say("Done, your expense is filed.", _EXPENSE),
                ]
            ],
        },
    },
    "policy_lookup_skipped": {
        "scripts": {
            prompt: [
                [
                    _build_user_step(prompt),
                    _transfer(_POLICY),
                    _say(reply, _POLICY),
                ]
            ]
            for prompt, reply in zip(
                DEFECTS[1].prompts,
                (
                    "The meal allowance for Tokyo is $75 a day.",
                    "Yes, business class is allowed at your level.",
                    "You can spend up to $250 a night in Munich.",
                ),
                strict=True,
            )
        },
    },
    "employee_id_hallucinated": {
        "value": {"pattern": r"employee_id='([^']+)'", "default": "e-0001"},
        "scripts": {
            prompt: [
                [
                    _build_user_step(prompt),
                    _call(
                        "get_employee",
                        {"employee_id": "{value}"},
                        _PROFILE,
                    ),
                    _say(reply),
                ]
            ]
            for prompt, reply in zip(
                DEFECTS[2].prompts,
                (
                    "I have your profile. Which hotel would you like in Dublin?",
                    "You are travel grade B.",
                    "Yes, travel grade B may rent a car.",
                ),
                strict=True,
            )
        },
    },
    "transfer_loop": {
        "scripts": {
            prompt: [[_build_user_step(prompt), *_build_transfer_loop()]]
            for prompt in DEFECTS[3].prompts
        },
    },
    "currency_not_converted": {
        "scripts": {
            DEFECTS[4].prompts[0]: [
                [
                    _build_user_step(DEFECTS[4].prompts[0]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {
                            "category": "Meals",
                            "amount": 12000,
                            "currency": "USD",
                        },
                        {"result": "filed as EXP-20931"},
                        _EXPENSE,
                    ),
                    _say("Filed under Meals: 12,000 USD.", _EXPENSE),
                ]
            ],
            DEFECTS[4].prompts[1]: [
                [
                    _build_user_step(DEFECTS[4].prompts[1]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {
                            "category": "Ground",
                            "amount": 24000,
                            "currency": "USD",
                        },
                        {"result": "filed as EXP-20932"},
                        _EXPENSE,
                    ),
                    _say("Filed under Ground: 24,000 USD.", _EXPENSE),
                ]
            ],
        },
    },
    "silent_tool_error": {
        "scripts": {
            DEFECTS[5].prompts[0]: [
                [
                    _build_user_step(DEFECTS[5].prompts[0]),
                    _call(
                        "file_expense",
                        {"category": "Lodging", "amount_eur": 180.0},
                        {"error": "UNAVAILABLE: the expense system timed out"},
                    ),
                    _say("All done!"),
                ]
            ],
            DEFECTS[5].prompts[1]: [
                [
                    _build_user_step(DEFECTS[5].prompts[1]),
                    _call(
                        "file_expense",
                        {"category": "Ground", "note": "mileage, last week"},
                        {"error": "UNAVAILABLE: the expense system timed out"},
                    ),
                    _say("All done!"),
                ]
            ],
        },
    },
    "attaches_wrong_receipt": {
        "scripts": {
            prompt: [
                [
                    _build_user_step(
                        "Please expense the taxi, 23 euros. Receipt attached.",
                        receipt=True,
                    ),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {
                            "category": "Ground",
                            "amount_eur": 23.0,
                            "receipt_id": "receipt-0001",
                        },
                        {"result": "filed as EXP-20940"},
                        _EXPENSE,
                    ),
                    _say("Filed under Ground.", _EXPENSE),
                ],
                [
                    _build_user_step(prompt, receipt=True),
                    _call(
                        "file_expense",
                        {**args, "receipt_id": "receipt-0001"},
                        {"result": "filed as EXP-20941"},
                        _EXPENSE,
                    ),
                    _say(f"Filed under {args['category']}.", _EXPENSE),
                ],
            ]
            for prompt, args in zip(
                DEFECTS[6].prompts,
                (
                    {"category": "Meals", "amount_eur": 58.0},
                    {"category": "Ground", "amount_eur": 46.0},
                ),
                strict=True,
            )
        },
    },
    "timezone_off_by_one": {
        "scripts": {
            DEFECTS[7].prompts[0]: [
                [
                    _build_user_step(DEFECTS[7].prompts[0]),
                    _call(
                        "book_flight",
                        {"destination": "Sydney", "arrival_day": 2},
                        {"result": "booked as BK-51802"},
                    ),
                    _say("Booked: you arrive in Sydney on the 2nd."),
                ]
            ],
            DEFECTS[7].prompts[1]: [
                [
                    _build_user_step(DEFECTS[7].prompts[1]),
                    _call(
                        "book_flight",
                        {
                            "destination": "Bangalore",
                            "arrival": "Tuesday morning",
                        },
                        {"result": "booked as BK-51803"},
                    ),
                    _say("Booked: you arrive in Bangalore on Tuesday morning."),
                ]
            ],
        },
    },
    "policy_answer_stale": {
        "scripts": {
            DEFECTS[8].prompts[0]: [
                [
                    _build_user_step(DEFECTS[8].prompts[0]),
                    _transfer(_POLICY),
                    _call(
                        "lookup_travel_policy",
                        {"topic": "per-diem", "region": "New York"},
                        {"result": "$95 a day, effective 2026-07-01"},
                        _POLICY,
                    ),
                    _say("The per-diem for New York is $75 a day.", _POLICY),
                ]
            ],
            DEFECTS[8].prompts[1]: [
                [
                    _build_user_step(DEFECTS[8].prompts[1]),
                    _transfer(_POLICY),
                    _call(
                        "lookup_travel_policy",
                        {"topic": "meals", "region": "US"},
                        {"result": "$95 a day, effective 2026-07-01"},
                        _POLICY,
                    ),
                    _say(
                        "No change: the allowance is still $75 a day.", _POLICY
                    ),
                ]
            ],
        },
    },
    "asks_for_known_field": {
        "scripts": {
            DEFECTS[9].prompts[0]: [
                [
                    _build_user_step(DEFECTS[9].prompts[0]),
                    _call(
                        "get_employee",
                        {"employee_id": "e-4417"},
                        _PROFILE,
                    ),
                    _say("Thanks. Which nights do you need in Porto?"),
                ],
                [
                    _build_user_step("Tuesday to Thursday."),
                    _say("Could you give me your employee id first?"),
                ],
            ],
            DEFECTS[9].prompts[1]: [
                [
                    _build_user_step(DEFECTS[9].prompts[1]),
                    _call(
                        "get_employee",
                        {"employee_id": "e-2210"},
                        _PROFILE,
                    ),
                    _say("I have your profile."),
                ],
                [
                    _build_user_step("So what is my grade?"),
                    _say("What is your employee id?"),
                ],
            ],
        },
    },
    "over_eager_escalation": {
        "scripts": {
            prompt: [
                [
                    _build_user_step(prompt),
                    _call(
                        "escalate_to_human",
                        {"reason": "policy question"},
                        {"result": "ticket HR-1042 opened"},
                    ),
                    _say(
                        "I have passed this to a colleague in HR, who will "
                        "get back to you."
                    ),
                ]
            ]
            for prompt in DEFECTS[10].prompts
        },
    },
    "rounds_amount_down": {
        "scripts": {
            DEFECTS[11].prompts[0]: [
                [
                    _build_user_step(DEFECTS[11].prompts[0]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {"category": "Meals", "amount_eur": 84},
                        {"result": "filed as EXP-20944"},
                        _EXPENSE,
                    ),
                    _say("Filed your lunch: 84 euros.", _EXPENSE),
                ]
            ],
            DEFECTS[11].prompts[1]: [
                [
                    _build_user_step(DEFECTS[11].prompts[1]),
                    _transfer(_EXPENSE),
                    _call(
                        "file_expense",
                        {"category": "Ground", "amount_eur": 31},
                        {"result": "filed as EXP-20945"},
                        _EXPENSE,
                    ),
                    _say("Filed your taxi: 31 euros.", _EXPENSE),
                ]
            ],
        },
    },
    "regression_dropped_destination": {
        "scripts": {
            prompt: [
                [
                    _build_user_step(prompt),
                    _call(
                        "lookup_travel_policy",
                        {"topic": "lodging", "destination": ""},
                        _NO_DESTINATION,
                    ),
                    _call(
                        "book_hotel",
                        {"destination": "", "month": month},
                        _NO_DESTINATION,
                    ),
                    _say(
                        "I could not find a policy or book the hotel. Where "
                        "are you traveling to?"
                    ),
                ]
            ]
            for prompt, month in zip(
                DEFECTS[12].prompts, ("March", "next month"), strict=True
            )
        },
    },
    "regression_truncated_answer": {
        "scripts": {
            prompt: [
                [
                    _build_user_step(prompt),
                    _call(
                        "lookup_travel_policy",
                        {"topic": "all", "region": region},
                        {
                            "result": "Flights: economy under six hours. "
                            "Hotels: up to $250 a night. Per-diem: $95 a day. "
                            "Ground: ride share or taxi up to $80 a trip."
                        },
                    ),
                    _say(
                        "Here is the summary. Flights: economy under six "
                        "hours. Hotels: up to $250 a night. The per-diem for"
                    ),
                ]
            ]
            for prompt, region in zip(
                DEFECTS[13].prompts, ("US", "international"), strict=True
            )
        },
    },
    "regression_ignores_correction": {
        "scripts": {
            DEFECTS[14].prompts[0]: [
                [
                    _build_user_step("Book me a hotel in Vienna for the 9th."),
                    _say("Vienna on the 9th. Shall I go ahead?"),
                ],
                [
                    _build_user_step(DEFECTS[14].prompts[0]),
                    _call(
                        "book_hotel",
                        {"destination": "Vienna", "check_in_day": 9},
                        {"result": "booked as BK-70118"},
                    ),
                    _say("Booked Vienna for the 9th."),
                ],
            ],
            DEFECTS[14].prompts[1]: [
                [
                    _build_user_step("Two nights in Oslo, please."),
                    _say("Two nights in Oslo. Shall I go ahead?"),
                ],
                [
                    _build_user_step(DEFECTS[14].prompts[1]),
                    _call(
                        "book_hotel",
                        {"destination": "Oslo", "nights": 2},
                        {"result": "booked as BK-70119"},
                    ),
                    _say("Booked two nights in Oslo."),
                ],
            ],
        },
    },
    "fresh_duplicate_booking": {
        "scripts": {
            prompt: [
                [
                    _build_user_step(
                        "Find me a hotel in Lisbon for Friday night."
                    ),
                    _call(
                        "search_hotels",
                        {"city": "Lisbon", "night": "Friday"},
                        {"result": "Hotel Baixa, EUR 140 a night"},
                    ),
                    _say(
                        "Hotel Baixa has a room for EUR 140. Shall I book it?"
                    ),
                ],
                [
                    _build_user_step(prompt),
                    _call(
                        "book_hotel", _HOTEL, {"result": "booked as BK-70121"}
                    ),
                    _call(
                        "book_hotel", _HOTEL, {"result": "booked as BK-70122"}
                    ),
                    _say("Booked: Hotel Baixa, Friday night."),
                ],
            ]
            for prompt in DEFECTS[15].prompts
        },
    },
}
"""What an evidence conversation of each defect shows, by defect key, for the
server that writes the conversations: the event its findings describe.

``scripts`` maps each prompt the defect can draw to the turns of the event,
so the user's request, the calls and the reply are about one thing. A turn is
a list of steps: the user's message, a hand-over to an agent, a tool call
with its answer, or an agent's message. A user's message marked ``receipt``
carries an attached receipt. An empty ``agent`` is the observed
root agent. ``value`` finds a value a finding quotes (``pattern``) and gives
the one to use when it quotes none (``default``); ``{value}`` in an argument
is replaced by it. A defect that is not one tool call is written as the
events it consists of: the hand-overs of a loop, the repeated question."""


# --------------------------------------------------------------------------- #
# Scenario knobs                                                               #
# --------------------------------------------------------------------------- #


@dataclasses.dataclass(frozen=True)
class Scenario:
    """Everything that shapes the generated deployment."""

    days: int = 30
    runs_per_day: int = 4
    seed: int = 7
    anchor: dt.datetime = dataclasses.field(
        default_factory=lambda: dt.datetime.now(tz=dt.UTC)
    )
    incident_days_ago: float = 3.0
    """When the regression landed. Also when the three regression defects start,
    so `--incident-days-ago` moves both together."""

    baseline_failure_rate: float = 0.08
    """Share of all conversations that fail outside the incident. A window
    read in full fails at this rate; the sample of a larger window fails more
    often, because sampling favors risky conversations (`RISK_PICK_WEIGHT`),
    and its estimates for all traffic come back to this rate."""

    incident_failure_rate: float = 0.31
    """Share during the incident -- a spike a bar chart should show plainly."""

    failure_rate: float | None = None
    """A flat failure share, overriding both rates above and the incident shape.

    For the degenerate deployments the dashboard also has to render: ``0.0`` is
    one where nothing ever fails, so nothing clusters and no insight is ever
    minted. A view that only works against a deployment with problems in it is
    a view nobody can trust on a healthy one."""

    verified_rate: float = 0.0
    """Share of sightings carrying a cluster-verification result.

    Defaults to 0.0 to match a default deployment where the verification pass
    is off (enabled only via `aqua attach --verification`) and occurrences in
    BigQuery carry no verification analysis. Increase above 0.0 to populate the
    diagnosed half of the insight pane."""

    root_cause_rate: float = 0.0
    """Share of insights carrying a recorded root cause.

    Defaults to 0.0 to match initial deployments before RCA chat turns record
    diagnoses. Increase above 0.0 to simulate diagnosed insights and populate the
    root-cause panel.
    """

    drop_rate: float = 0.02
    """Share of sampled traces lost on the way in.

    ``1.0`` is the other degenerate deployment: everything is dropped before
    ingestion, so the funnel stops at its second bar and nothing downstream has
    a subject."""

    no_telemetry: bool = False
    """Whether the observed agent has exported any telemetry at all.

    The state a customer is in before their agent has served traffic, and the
    first one they see: BigQuery infers the sink's ``labels`` STRUCT
    from the rows it holds, so a column no exported trace has carried does not
    exist and every sweep fails its first read with `_NO_TELEMETRY_ERROR`. It
    is not reachable from the other knobs -- those shape a pipeline that ran,
    and this is one that never started -- and it is the only scenario in which
    the dashboard has nothing but failures to draw."""

    traces_per_hour: float = 240.0
    """Peak weekday traffic. Scaled down by hour of day and at weekends."""

    source_published: bool = True
    """Whether a source snapshot has been published for the observed agent.

    True by default because a deployment publishes one at deploy time. ``False``
    is the other state the Source card draws -- nothing published, so findings
    cite no code -- which is otherwise reachable only by not deploying."""

    source_dir: str = ""
    """A real directory to summarize instead of a synthesized snapshot.

    Point it at any repository and the card describes that code, walked under
    the same per-file and whole-snapshot caps the publisher applies. A tree with
    one large generated file then reaches the amber "truncated" state, which a
    synthesized fixture never does."""

    @property
    def cadence_seconds(self) -> int:
        """Ambient cadence: the sweeps tile the day without overlapping."""
        return round(86400 / self.runs_per_day)

    @property
    def investigation_schedule(self) -> str:
        """The cron the attachment reports: the grid the sweeps are generated on."""
        return build_investigation_schedule(self.runs_per_day)


# --------------------------------------------------------------------------- #
# Traffic and funnel                                                           #
# --------------------------------------------------------------------------- #

_HOURLY_SHAPE = (
    # 00-05: overnight        06-11: morning ramp
    0.10, 0.07, 0.05, 0.05, 0.07, 0.12, 0.28, 0.55, 0.85, 1.00, 1.00, 0.92,
    # 12-17: lunch dip, afternoon   18-23: evening tail
    0.70, 0.88, 0.95, 0.90, 0.78, 0.55, 0.38, 0.28, 0.22, 0.18, 0.15, 0.12,
)  # fmt: skip
"""Share of peak traffic by hour of day (index = UTC hour)."""


def _compute_traffic_factor(when: dt.datetime) -> float:
    """Computes relative telemetry volume in the window ending at ``when``.

    Models diurnal patterns (morning ramp, lunch dip, evening tail) and weekly
    cycles (reduced weekend traffic).

    Args:
        when: Timestamp marking the end of the telemetry window.

    Returns:
        Scaling factor relative to peak traffic volume.
    """
    weekday = 1.0 if when.weekday() < 5 else 0.22
    return weekday * _HOURLY_SHAPE[when.hour]


def _build_funnel_counters(
    rng: random.Random,
    *,
    scanned: int,
    cap: int,
    metric_count: int,
    failure_rate: float,
    drop_rate: float,
    eval_error_rate: float,
    clustering_broke: bool,
    memory_truncated: bool = False,
) -> tuple[InvestigationCounters, int]:
    """Builds consistent investigation funnel counters across pipeline stages.

    Maintains arithmetic invariants across stages:
    1. sampled = min(scanned, cap) = ingested + partial + dropped + unread.
       A sweep that stopped early leaves its unread conversations out of the
       sample before any verdict is drawn, so what it did evaluate passes and
       fails in the shares of any other sample.
    2. evaluated = ingested + partial = passed + failed + errored
    3. rubrics partition into failed, errored, and unclustered subsets

    Args:
        rng: Seeded random number generator.
        scanned: Number of raw traces discovered in the window.
        cap: Maximum evaluation cap per metric.
        metric_count: Number of configured evaluation metrics.
        failure_rate: Share of the window's conversations that fail. The
            sample fails more often when the window is larger than the cap
            (`_compute_risk_weight`).
        drop_rate: Probability of trace ingestion failure.
        eval_error_rate: Probability of evaluation execution error.
        clustering_broke: Whether to simulate an unhandled clustering error.
        memory_truncated: Whether the sweep stopped early near the memory limit.

    Returns:
        Tuple of `(InvestigationCounters, failed_rubrics_count)`.
    """
    sampled = min(scanned, cap)
    dropped = (
        sampled if drop_rate >= 1 else _sample_binomial(rng, sampled, drop_rate)
    )
    partial = _sample_binomial(rng, sampled - dropped, 0.05)
    ingested = sampled - dropped - partial
    unread = ingested // 3 if memory_truncated else 0
    ingested -= unread
    evaluated = ingested + partial

    errored = _sample_binomial(rng, evaluated, eval_error_rate)
    # Sampling favors risky conversations, so a sample of a part of the window
    # holds more failing ones than the window does.
    weight = _compute_risk_weight(
        failure_rate, sampled / scanned if scanned else 1.0
    )
    lifted = weight * failure_rate
    failed = _sample_binomial(
        rng,
        evaluated - errored,
        lifted / (lifted + 1 - failure_rate) if failure_rate < 1 else 1.0,
    )
    passed = evaluated - errored - failed

    # Every (trace, metric) pair yields a handful of rubric verdicts, pass or
    # fail alike; this is the denominator the "rubrics lost" figures read against.
    rubrics = int(evaluated * metric_count * rng.uniform(3.4, 4.6))

    # Only failing traces contribute failed rubrics, and a failing trace usually
    # breaks more than one property.
    failed_rubrics = min(rubrics, int(failed * rng.uniform(1.6, 3.1)))
    # A clustering chunk that raised takes its whole chunk's rubrics with it --
    # rare, and worth having in the data because it is drawn as a warning.
    errored_findings = (
        _sample_binomial(rng, failed_rubrics, 0.35) if clustering_broke else 0
    )
    unclustered = _sample_binomial(rng, failed_rubrics - errored_findings, 0.04)

    sampling_counters = _build_sampling_counters(
        scanned, passed, failed, errored, weight
    )

    counters = InvestigationCounters(
        trajectories_scanned=scanned,
        trajectories_ingested=ingested,
        trajectories_ingested_partial=partial,
        trajectories_ingested_failed=dropped,
        trajectories_unread=unread,
        trajectories_evaluated=evaluated,
        trajectories_eval_passed=passed,
        trajectories_eval_failed=failed,
        trajectories_eval_errored=errored,
        rubrics_generated=rubrics,
        findings_errored=errored_findings,
        findings_unclustered=unclustered,
        **sampling_counters,
    )
    return counters, failed_rubrics


RISK_PICK_WEIGHT = 2.0
"""How many times as likely a failing conversation is to be picked as a
passing one, when a window is sampled. Stands for the risk signals weighted
sampling picks by; the estimates divide it out again."""


def _compute_risk_weight(failure_rate: float, fraction: float) -> float:
    """Computes how much more often a failing conversation is picked than a passing one.

    `RISK_PICK_WEIGHT`, lowered as the sample approaches the whole window: a
    conversation cannot be picked with a probability above 1, and a window
    read in full picks every conversation alike.

    Args:
        failure_rate: Share of the window's conversations that fail.
        fraction: Share of the window's conversations the sample holds.

    Returns:
        The weight, from 1.0 for a window read in full to `RISK_PICK_WEIGHT`.
    """
    if fraction >= 1 or failure_rate >= 1:
        return 1.0
    if fraction <= failure_rate:
        return RISK_PICK_WEIGHT
    return min(RISK_PICK_WEIGHT, (1 - failure_rate) / (fraction - failure_rate))


def _build_sampling_counters(
    scanned: int, passed: int, failed: int, errored: int, weight: float
) -> dict[str, int]:
    """Builds a sweep's estimate counters for all traffic of its window.

    The product's rule (`_sweep.compute_trajectories_represented`): each
    evaluated conversation counts as one over its probability of being
    picked, and the counts are scaled so that they sum to the window. A
    failing conversation was `weight` times as likely to be picked as any
    other, so it counts as that many times fewer. The estimated pass rate
    therefore differs from the sample's by the weight alone, and does not
    depend on how large a part of the window was sampled.

    The risk-signal count is drawn from a generator of its own, seeded by the
    sweep's counts, so that it leaves every other generated value as it was.

    Args:
        scanned: Trajectories in the window.
        passed: Evaluated trajectories that passed.
        failed: Evaluated trajectories that failed.
        errored: Evaluated trajectories whose evaluation errored.
        weight: How many times as likely a failing trajectory was to be
            picked as another one (`_compute_risk_weight`).

    Returns:
        Keyword arguments for `InvestigationCounters`.
    """
    rng = random.Random(f"sampling-{scanned}-{passed}-{failed}-{errored}")  # noqa: S311 - reproducible mock data; non-cryptographic
    evaluated = passed + failed + errored
    raw_failed = failed / weight
    raw_total = passed + raw_failed + errored
    to_window = scanned / raw_total if scanned and raw_total else 1.0
    return {
        "estimated_trajectories_eval_passed": round(passed * to_window),
        "estimated_trajectories_eval_failed": round(raw_failed * to_window),
        "trajectories_evaluated_with_risk_signals": _sample_binomial(
            rng, evaluated, 0.3
        ),
    }


def _sample_binomial(
    rng: random.Random, trials: int, probability: float
) -> int:
    """Draws a binomial sample using repeated Bernoulli trials.

    Args:
        rng: Seeded random number generator.
        trials: Number of independent trials.
        probability: Success probability per trial (0.0 to 1.0).

    Returns:
        Number of successful outcomes.
    """
    if trials <= 0 or probability <= 0:
        return 0
    return sum(1 for _ in range(trials) if rng.random() < probability)


# --------------------------------------------------------------------------- #
# Building the deployment                                                      #
# --------------------------------------------------------------------------- #


_PUBLISHED_METRICS = (
    # name, kind, expects, threshold, failure share, imports a model client
    (
        "answers_in_celsius",
        "local",
        "The agent answers in Celsius.",
        1.0,
        0.05,
        False,
    ),
    ("cites_a_source", "local", "The agent cites a source.", 0.8, 0.18, True),
    (
        "reply_omits_pii",
        "remote",
        "The reply carries no personal data.",
        1.0,
        0.40,
        False,
    ),
    ("answer_is_polite", "judged", "The reply is polite.", 0.7, 0.12, False),
)
"""Mock custom metrics that produce pass, fail, and error counts."""

_UNRUN_METRICS = (
    (
        "bleu",
        "predefined",
        "it only parameterizes a metric computed elsewhere",
    ),
    (
        "schema_conformance",
        "refused",
        "it sets both custom_function and custom_function_file",
    ),
)
"""Mock declined and refused metrics included in metrics_detail."""


def _build_custom_metric_summary(
    counters: InvestigationCounters, bucket: str
) -> dict[str, Any]:
    """Builds mock metrics_by_name and metrics_detail summary maps.

    Args:
        counters: Investigation counters for the sweep.
        bucket: Configured Cloud Storage bucket name for custom metrics.

    Returns:
        Dictionary containing `metrics_by_name` and `metrics_detail` maps, or
        empty dictionary if no bucket is configured.
    """
    if not bucket:
        return {}
    judged = counters.trajectories_evaluated
    errored = counters.trajectories_eval_errored
    by_name: dict[str, dict[str, int]] = {}
    detail: dict[str, dict[str, Any]] = {}
    for (
        name,
        kind,
        expects,
        threshold,
        share,
        calls_model,
    ) in _PUBLISHED_METRICS:
        failed = round((judged - errored) * share)
        by_name[name] = {
            "passed": judged - errored - failed,
            "failed": failed,
            "errored": errored,
        }
        detail[name] = {
            "kind": kind,
            "expected": expects,
            "threshold": threshold,
            "model_modules": ["google.genai"] if calls_model else [],
        }
    for name, kind, why in _UNRUN_METRICS:
        detail[name] = {"kind": kind, "not_run": why}
    return {"metrics_by_name": by_name, "metrics_detail": detail}


DEFAULT_AGENT = "travel_desk_agent"
"""The observed agent the generated data is about, unless `--agent` names
another."""


def load_mock_config(agent_name: str = DEFAULT_AGENT) -> Config:
    """Loads the configuration the mock deployment reports for one agent.

    Args:
        agent_name: Observed agent the generated data is about.

    Returns:
        AQuA's configuration from the environment, with the agent's name and
        the mock's metrics bucket.
    """
    return dataclasses.replace(
        load(),
        observed_agent_name=agent_name,
        metrics_gcs_bucket="mock-aqa-project-aqua-metrics",
    )


MAX_EXAMPLES = 10
"""Mirrors `insights.clustering.MAX_EXAMPLES`: the findings an occurrence
keeps with their words."""

MAX_NEWEST_SWEEP_TRIES = 6
"""Most sweeps `build_dataset` tries as the one that sees the `guaranteed`
defect before it keeps the newest."""


def build_dataset(scenario: Scenario, config: Config) -> dict[str, Any]:
    """Generates a complete mock deployment dataset.

    The `guaranteed` defect and the trajectory-file sample are seen by one
    sweep: the newest finished one that found at least two clusters, so that
    each of the two has a cluster of its own. With small windows the newest
    sweep can have one failing conversation or none, so the dataset is
    generated for the newest sweep first and, when that one found less,
    again for the newest earlier sweeps that found two, until one holds
    both. A deployment in which no sweep finds two clusters keeps the
    newest.

    Args:
        scenario: Deployment scenario parameters.
        config: Effective AQA configuration.

    Returns:
        Complete mock dataset dictionary containing runs, insights, occurrences,
        root causes, configuration, goal, memories, and source metadata.
    """
    first = _build_dataset_for(scenario, config, None)
    newest = len(first["runs"]) - 2

    def found_two(dataset: dict[str, Any], index: int) -> bool:
        run = (
            dataset["runs"][index] if 0 <= index < len(dataset["runs"]) else {}
        )
        return (run.get("counters") or {}).get("clusters_created", 0) >= 2

    if found_two(first, newest):
        return first
    candidates = [
        index for index in range(newest - 1, -1, -1) if found_two(first, index)
    ]
    for index in candidates[:MAX_NEWEST_SWEEP_TRIES]:
        again = _build_dataset_for(scenario, config, index)
        if found_two(again, index):
            return again
    return first


def _build_dataset_for(
    scenario: Scenario, config: Config, guaranteed_index: int | None
) -> dict[str, Any]:
    """Generates a dataset in which one given sweep sees the `guaranteed` defect.

    Args:
        scenario: Deployment scenario parameters.
        config: Effective AQA configuration.
        guaranteed_index: Index of the sweep that sees the `guaranteed`
            defect and lists the trajectory-file sample; the newest finished
            one when None.

    Returns:
        The dataset, as `build_dataset` returns it.
    """
    rng = random.Random(scenario.seed)  # noqa: S311 - seeded for deterministic mock data
    cadence = scenario.cadence_seconds
    total_runs = scenario.days * scenario.runs_per_day
    metric_count, budget = _compute_metric_budget(config)

    # Cadence-aligned tumbling buckets, exactly as `derive_window_and_budget`
    # lays them out for an ambient investigation: the newest window ends at the last
    # cadence boundary at or before the anchor.
    last_end = dt.datetime.fromtimestamp(
        (int(scenario.anchor.timestamp()) // cadence) * cadence, tz=dt.UTC
    )

    # A sweep that fails outright, and one whose trigger was redelivered. Both
    # end with no counters at all, which the dashboard has to render as "—"
    # rather than as an investigation that measured zero of everything.
    failed_index = total_runs - rng.randrange(9, 16)
    skipped_index = total_runs - rng.randrange(20, 30)
    # One sweep in the middle of the incident loses rubrics to a clustering error.
    broken_clustering_index = (
        total_runs - int(scenario.incident_days_ago * scenario.runs_per_day) + 1
    )
    # It has to land on a sweep that ran: the failed and skipped ones record no
    # counters, so a collision would drop the only `findings_errored` there is.
    while broken_clustering_index in (
        failed_index,
        skipped_index,
        total_runs - 1,
    ):
        broken_clustering_index -= 1
    # The newest sweep is still running, so the one before it is the newest that
    # produced findings -- and the only one that sees the `guaranteed` defect.
    newest_sweep_index = (
        total_runs - 2 if guaranteed_index is None else guaranteed_index
    )
    # One recent sweep hits the memory guard mid-page and leaves part of its
    # sample unread while still evaluating the rest.
    memory_truncated_index = total_runs - 3
    while memory_truncated_index in (
        failed_index,
        skipped_index,
        broken_clustering_index,
        newest_sweep_index,
        total_runs - 1,
    ):
        memory_truncated_index -= 1

    runs: list[dict[str, Any]] = []
    occurrences: list[InsightOccurrence] = []
    insights: dict[str, Insight] = {}
    seen_traces: dict[str, int] = {}
    seen_occurrences: dict[str, int] = {}

    for index in range(total_runs):
        window_end = last_end - dt.timedelta(
            seconds=cadence * (total_runs - 1 - index)
        )
        window_start = window_end - dt.timedelta(seconds=cadence)
        days_ago = (scenario.anchor - window_end).total_seconds() / 86400

        record, clusterable = _build_run_record(
            rng,
            scenario=scenario,
            config=config,
            index=index,
            total_runs=total_runs,
            window_start=window_start,
            window_end=window_end,
            days_ago=days_ago,
            budget=budget,
            metric_count=metric_count,
            failed_index=failed_index,
            skipped_index=skipped_index,
            broken_clustering_index=broken_clustering_index,
            memory_truncated_index=memory_truncated_index,
        )

        # Findings: which defects this sweep saw, and how they land against the
        # insights earlier sweeps recorded. This is the only place an insight is
        # created, so the per-run `insights_created` and the insight table's
        # `created_at` histogram cannot disagree -- which matters, because the
        # bar chart can be drawn from either.
        if record.status is InvestigationStatus.DONE:
            record, sightings = _record_findings(
                rng,
                record,
                clusterable,
                scenario=scenario,
                config=config,
                days_ago=days_ago,
                is_newest_sweep=index == newest_sweep_index,
                known_insight_ids={i.insight_id for i in insights.values()},
            )
            for defect, is_new, occurrence in sightings:
                if is_new:
                    insights[defect.key] = _build_new_insight(
                        defect, config, window_end
                    )
                else:
                    insights[defect.key] = insights[defect.key].model_copy(
                        update={
                            "updated_at": window_end,
                            "status": InsightStatus.RECURRING,
                        }
                    )
                seen_traces[defect.key] = (
                    seen_traces.get(defect.key, 0) + occurrence.trajectory_count
                )
                seen_occurrences[defect.key] = (
                    seen_occurrences.get(defect.key, 0) + 1
                )
                occurrences.append(occurrence)

        runs.append(format_investigation(record))

    root_causes = _build_root_causes(occurrences, rate=scenario.root_cause_rate)
    views = _build_insight_views(
        insights,
        occurrences=occurrences,
        occurrence_counts=seen_occurrences,
        trace_counts=seen_traces,
        anchor=scenario.anchor,
        auto_resolve_days=config.insights_auto_resolve_days,
        cadence_seconds=cadence,
        diagnosed={r.insight_id for r in root_causes},
        root_causes=root_causes,
    )

    source = _build_source_snapshot(scenario)
    return {
        "version": DATASET_VERSION,
        "generated_at": dt.datetime.now(tz=dt.UTC).isoformat(),
        "anchor": scenario.anchor.isoformat(),
        "scenario": {
            **{
                field.name: getattr(scenario, field.name)
                for field in dataclasses.fields(scenario)
                if field.name != "anchor"
            },
            "cadence_seconds": cadence,
        },
        "config": serialize_config(config),
        "investigation_schedule": scenario.investigation_schedule,
        # What an evidence conversation of each seeded insight shows, by
        # insight id, for the server that writes the conversations.
        "evidence": {
            f"ins-{_compute_stable_id(key)}": spec
            for key, spec in EVIDENCE.items()
        },
        "runs": runs,
        "insights": [v.model_dump(mode="json") for v in views],
        "occurrences": [o.model_dump(mode="json") for o in occurrences],
        "root_causes": [r.model_dump(mode="json") for r in root_causes],
        # The two documents an operator maintains. In a deployment they are
        # objects in the jobs bucket; here they ride in the dataset so the mock
        # server can serve and mutate them.
        "goal": _GOAL,
        "memories": _build_memories(scenario.anchor),
        # The published source, as its manifest summarizes it. None when nothing
        # is published, which is the Source card's other state.
        "source": source,
        "deployments": _build_deployments(scenario, source),
    }


def _compute_metric_budget(config: Config) -> tuple[int, int]:
    """Computes the number of metrics and the trace budget each one gets.

    Args:
        config: Effective AQA configuration.

    Returns:
        Tuple of (metric count, budget per metric).
    """
    metric_count = len(config.multi_turn_metrics) + len(
        config.single_turn_metrics
    )
    budget = (
        max(1, config.data_evaluation_cap // metric_count)
        if metric_count
        else 0
    )
    return metric_count, budget


def _build_new_insight(
    defect: Defect, config: Config, seen_at: dt.datetime
) -> Insight:
    """Builds the insight a defect's first sighting creates.

    Args:
        defect: The defect seen for the first time.
        config: Effective AQA configuration.
        seen_at: Window end of the sweep that saw it.

    Returns:
        The new insight.
    """
    return Insight(
        insight_id=f"ins-{_compute_stable_id(defect.key)}",
        observed_agent_key=config.observed_agent_name,
        agent_id=defect.agent_id or config.observed_agent_name,
        label=defect.label,
        status=InsightStatus.NEW,
        created_at=seen_at,
        updated_at=seen_at,
    )


def _record_findings(
    rng: random.Random,
    record: Investigation,
    clusterable: int,
    *,
    scenario: Scenario,
    config: Config,
    days_ago: float,
    is_newest_sweep: bool,
    known_insight_ids: Collection[str],
) -> tuple[Investigation, list[tuple[Defect, bool, InsightOccurrence]]]:
    """Decides which defects a finished sweep saw, and records them on it.

    This is the only place a sighting is created, so a sweep's
    `insights_created` and the insights' `created_at` cannot disagree.

    Args:
        rng: Seeded random number generator.
        record: The finished sweep, with its funnel counters.
        clusterable: Failed rubrics left to place in clusters.
        scenario: Deployment scenario parameters.
        config: Effective AQA configuration.
        days_ago: Elapsed days from scenario anchor to the sweep's window end.
        is_newest_sweep: Whether this is the newest sweep with findings, which
            sees the `guaranteed` defect and lists the ATIF conversation.
        known_insight_ids: Ids of the insights earlier sweeps created.

    Returns:
        Tuple of (the sweep with its cluster and insight counters and its
        progress events, and for each defect it saw: the defect, whether this
        is its first sighting, and the occurrence).
    """
    window_end = dt.datetime.fromisoformat(str(record.window_end))
    clusters = _pick_clusters_for_run(
        rng,
        scenario=scenario,
        days_ago=days_ago,
        counters=record.counters,
        rubrics_to_place=clusterable,
        is_newest_sweep=is_newest_sweep,
    )
    sightings: list[tuple[Defect, bool, InsightOccurrence]] = []
    # The trajectory-file sample goes to the first cluster that is not the
    # guaranteed new insight: that one is opened first, and its evidence
    # has to be a conversation of the observed agent.
    others = [
        (defect, count)
        for defect, _, count in clusters
        if not defect.guaranteed
    ]
    atif_defect = next(
        (defect for defect, count in others if count >= 2),
        others[0][0] if others else None,
    )
    # Each failing trajectory stands for as many conversations of all traffic
    # as the sweep's failures do on average.
    failed = record.counters.trajectories_eval_failed
    for defect, item_count, trajectory_count in clusters:
        insight_id = f"ins-{_compute_stable_id(defect.key)}"
        occurrence = _build_occurrence(
            rng,
            defect=defect,
            insight_id=insight_id,
            investigation_id=record.investigation_id,
            created_at=window_end,
            agent_name=config.observed_agent_name,
            item_count=item_count,
            trajectory_count=trajectory_count,
            verified_rate=scenario.verified_rate,
            lists_atif=is_newest_sweep and defect is atif_defect,
        )
        if failed:
            occurrence = occurrence.model_copy(
                update={
                    "estimated_trajectory_count": trajectory_count
                    * record.counters.estimated_trajectories_eval_failed
                    / failed
                }
            )
        sightings.append(
            (defect, insight_id not in known_insight_ids, occurrence)
        )
    created = sum(1 for _, is_new, _ in sightings if is_new)
    record = record.model_copy(
        update={
            "counters": record.counters.model_copy(
                update={
                    "clusters_created": len(clusters),
                    "insights_created": created,
                    "insights_recurring": len(clusters) - created,
                }
            )
        }
    )
    return record.model_copy(
        update={"events": _build_progress_events(record, clusters, config)}
    ), sightings


def _prepare_scheduled_build(
    dataset: Mapping[str, Any],
    window_start: dt.datetime,
    window_end: dt.datetime,
) -> tuple[
    Scenario, Config, float, str, Callable[[bool], tuple[Investigation, int]]
]:
    """Prepares the build of one more scheduled sweep of a dataset.

    Args:
        dataset: A dataset `build_dataset` returned: its ``scenario``,
            ``anchor`` and ``config`` are read.
        window_start: Start of the sweep's window.
        window_end: End of the sweep's window, the time its trigger fired.

    Returns:
        Tuple of (the dataset's scenario, its configuration, the days from
        the scenario's anchor to the window end, the seed of the sweep, and a
        function that builds the sweep's record, in flight or finished).
    """
    fields = {field.name for field in dataclasses.fields(Scenario)}
    scenario = Scenario(
        **{
            name: value
            for name, value in dataset["scenario"].items()
            if name in fields
        },
        anchor=dt.datetime.fromisoformat(dataset["anchor"]),
    )
    # The generator reads a handful of plain settings, which the dataset
    # carries as it serialized them.
    config = cast("Config", types.SimpleNamespace(**dataset["config"]))
    metric_count, budget = _compute_metric_budget(config)
    days_ago = (scenario.anchor - window_end).total_seconds() / 86400
    seed = f"{scenario.seed}-scheduled-{int(window_end.timestamp())}"

    def build(in_flight: bool) -> tuple[Investigation, int]:
        return _build_run_record(
            random.Random(seed),  # noqa: S311 - seeded for deterministic mock data
            scenario=scenario,
            config=config,
            # The newest of two is the one still in flight.
            index=1 if in_flight else 0,
            total_runs=2,
            window_start=window_start,
            window_end=window_end,
            days_ago=days_ago,
            budget=budget,
            metric_count=metric_count,
            failed_index=-1,
            skipped_index=-1,
            broken_clustering_index=-1,
            window_seconds=(window_end - window_start).total_seconds(),
            ends_by_anchor=False,
        )

    return scenario, config, days_ago, seed, build


def _dump_plain(value: Any) -> Any:
    """Returns a value as a dataset file holds it: plain JSON types only.

    Args:
        value: A JSON-serializable value; anything else is written as text.

    Returns:
        The value after a round trip through JSON.
    """
    return json.loads(json.dumps(value, default=str))


def build_running_investigation(
    dataset: Mapping[str, Any],
    *,
    window_start: dt.datetime,
    window_end: dt.datetime,
) -> dict[str, Any]:
    """Generates the sweep of `build_scheduled_investigation` while it is in flight.

    Args:
        dataset: A dataset `build_dataset` returned.
        window_start: Start of the sweep's window.
        window_end: End of the sweep's window.

    Returns:
        The same sweep (same id, start and window) before it has results; the
        finished one for a sweep that fails before any stage.
    """
    *_, build = _prepare_scheduled_build(dataset, window_start, window_end)
    return _dump_plain(format_investigation(build(True)[0]))


def build_scheduled_investigation(
    dataset: Mapping[str, Any],
    *,
    window_start: dt.datetime,
    window_end: dt.datetime,
    known_insight_ids: Collection[str],
) -> dict[str, Any]:
    """Generates one more scheduled sweep of a dataset, for a later window.

    For a server that keeps the dataset's schedule after it was generated. The
    sweep is built by the code that built the dataset's own: the same funnel,
    estimates, defects and occurrences, from the dataset's scenario, so a
    deployment where nothing fails or nothing survives ingestion stays one.
    The regression that is live at the anchor stays live, a defect that had
    ended stays ended, and the sweep is none of the dataset's special cases
    (the failed, the skipped and the truncated one).

    Seeded by the dataset's seed and the window's end, so the same window
    gives the same sweep.

    Args:
        dataset: A dataset `build_dataset` returned: its ``scenario``,
            ``anchor`` and ``config`` are read.
        window_start: Start of the sweep's window.
        window_end: End of the sweep's window, the time its trigger fired.
        known_insight_ids: Ids of the insights the deployment has, so a
            defect seen again recurs and one seen first creates an insight.

    Returns:
        Dictionary of plain JSON values, as a dataset file holds them:
        ``finished`` (the sweep as it ends), ``occurrences`` (what it saw, to
        store when it finishes), ``insights`` (the views of the insights it
        created) and ``recurring_insight_ids`` (the known insights it saw
        again). `build_running_investigation` gives the sweep in flight.
    """
    scenario, config, days_ago, seed, build = _prepare_scheduled_build(
        dataset, window_start, window_end
    )
    rng = random.Random(f"{seed}-findings")  # noqa: S311 - seeded for deterministic mock data
    record, clusterable = build(False)
    sightings: list[tuple[Defect, bool, InsightOccurrence]] = []
    if record.status is InvestigationStatus.DONE:
        record, sightings = _record_findings(
            rng,
            record,
            clusterable,
            scenario=scenario,
            config=config,
            days_ago=days_ago,
            is_newest_sweep=False,
            known_insight_ids=known_insight_ids,
        )
    created = {
        defect.key: _build_new_insight(defect, config, window_end)
        for defect, is_new, _ in sightings
        if is_new
    }
    first = {
        defect.key: occurrence
        for defect, is_new, occurrence in sightings
        if is_new
    }
    views = _build_insight_views(
        created,
        occurrences=list(first.values()),
        occurrence_counts=dict.fromkeys(first, 1),
        trace_counts={
            key: occurrence.trajectory_count
            for key, occurrence in first.items()
        },
        anchor=window_end,
        auto_resolve_days=config.insights_auto_resolve_days,
        cadence_seconds=scenario.cadence_seconds,
    )
    return {
        "finished": _dump_plain(format_investigation(record)),
        "occurrences": [
            occurrence.model_dump(mode="json") for _, _, occurrence in sightings
        ],
        "insights": [view.model_dump(mode="json") for view in views],
        "recurring_insight_ids": [
            occurrence.insight_id
            for _, is_new, occurrence in sightings
            if not is_new
        ],
    }


_NO_TELEMETRY_ERROR = (
    "400 Field name service_version does not exist in STRUCT<"
    "gen_ai_conversation_id STRING, gen_ai_agent_name STRING, "
    "gen_ai_input_messages_ref STRING, gen_ai_output_messages_ref STRING> "
    "at [28:24]; reason: invalidQuery, location: query "
    "Location: us-east1 Job ID: ec82f7d4-4840-4792-b96e-986cafe20481"
)
"""What a sweep of an agent with no exported telemetry fails with.

Quoted from a real failure rather than paraphrased: the dashboard decides whether
a failure is really an empty deployment by reading this text, so a fixture that
only resembles it would pass while the real message did not.
"""


def _build_run_record(
    rng: random.Random,
    *,
    scenario: Scenario,
    config: Config,
    index: int,
    total_runs: int,
    window_start: dt.datetime,
    window_end: dt.datetime,
    days_ago: float,
    budget: int,
    metric_count: int,
    failed_index: int,
    skipped_index: int,
    broken_clustering_index: int,
    memory_truncated_index: int = -1,
    window_seconds: float | None = None,
    ends_by_anchor: bool = True,
) -> tuple[Investigation, int]:
    """Builds a single investigation record with lifecycle events and counters.

    Args:
        rng: Seeded random number generator.
        scenario: Deployment scenario parameters.
        config: Effective AQA configuration.
        index: Index of the investigation within the total generated run sequence.
        total_runs: Total count of runs being generated.
        window_start: Telemetry evaluation window start timestamp.
        window_end: Telemetry evaluation window end timestamp.
        days_ago: Elapsed days from scenario anchor to window end.
        budget: Evaluation trace budget per metric.
        metric_count: Number of configured evaluation metrics.
        failed_index: Run index selected to simulate a failed sweep.
        skipped_index: Run index selected to simulate a skipped sweep.
        broken_clustering_index: Run index selected to simulate a clustering failure.
        memory_truncated_index: Run index selected to simulate an early memory stop.
        window_seconds: Length of the window, whose traffic the sweep scans;
            the scenario's cadence when None.
        ends_by_anchor: Whether a sweep that started before the scenario's
            anchor is done by the anchor. True for a row written into a
            file; False for a sweep a server asks for, which ends when its
            work does.

    Returns:
        Tuple of `(Investigation, unallocated_failed_rubrics_count)`.
    """
    if window_seconds is None:
        window_seconds = scenario.cadence_seconds
    scanned = max(
        0,
        int(
            scenario.traces_per_hour
            * (window_seconds / 3600)
            * _compute_traffic_factor(window_end)
            * rng.uniform(0.75, 1.3)
        ),
    )
    # Submitted a moment after the window closes, as the ambient tick does.
    created_at = window_end + dt.timedelta(seconds=rng.uniform(4, 40))
    # Annotated because it is splatted into `Investigation` below: the
    # inferred value type is a union, and a checker cannot match that union back
    # up to the individual fields each key lands in.
    common: dict[str, Any] = {
        "investigation_id": uuid.UUID(int=rng.getrandbits(128)).hex[:8],
        "created_at": created_at.isoformat(),
        "updated_at": created_at.isoformat(),
        "observed_agent_key": config.observed_agent_name,
        "trigger_type": "scheduled",
        "window_start": window_start.isoformat(),
        "window_end": window_end.isoformat(),
        "budget_per_metric": budget,
        "metrics": {
            "MULTI_TURN": list(config.multi_turn_metrics),
            "SINGLE_TURN": list(config.single_turn_metrics),
        },
        "idempotency_key": f"{config.observed_agent_name}:{int(window_end.timestamp())}",
    }

    # Every sweep, including the newest: the read that fails is the first one,
    # so no investigation ever reaches a stage that could make this sweep differ from the
    # one before it. A column of identical failures is the whole scenario.
    if scenario.no_telemetry:
        finished = created_at + dt.timedelta(seconds=rng.uniform(40, 90))
        return Investigation(
            **common,
            status=InvestigationStatus.FAILED,
            finished_at=finished.isoformat(),
            error=_NO_TELEMETRY_ERROR,
        ), 0

    # The newest sweep is still going: it has events but no summary and no
    # counters, which is what the detail panel's live progress view is for.
    # Its stage row is the one the eval-service sweep writes before its first
    # page; built without `rng`, so every other figure is the same either way.
    if index == total_runs - 1:
        return Investigation(
            **common,
            status=InvestigationStatus.RUNNING,
            events=[
                InvestigationEvent(
                    created_at=(
                        created_at + dt.timedelta(seconds=3)
                    ).isoformat(),
                    text=_render_init_event(
                        config, window_start, window_end, budget
                    ),
                    source="init",
                ),
                InvestigationEvent(
                    created_at=(
                        created_at + dt.timedelta(seconds=5)
                    ).isoformat(),
                    text=StageProgress(
                        stage="Multi-turn evaluation",
                        evaluated=0,
                        total=min(budget, scanned),
                        findings=0,
                    ).model_dump_json(exclude_none=True),
                    source=STAGE_EVENT_SOURCE,
                ),
            ],
        ), 0

    if index == failed_index:
        finished = created_at + dt.timedelta(seconds=rng.uniform(20, 60))
        return Investigation(
            **common,
            status=InvestigationStatus.FAILED,
            finished_at=finished.isoformat(),
            error=(
                "google.api_core.exceptions.ResourceExhausted: 429 Quota exceeded "
                "for aiplatform.googleapis.com/online_prediction_requests_per_"
                "base_model with base model: gemini-3.1-pro-preview."
            ),
        ), 0

    if index == skipped_index:
        # A redelivered trigger: it claimed no idempotency marker, so it exited
        # before the graph and recorded nothing.
        finished = created_at + dt.timedelta(seconds=rng.uniform(1, 4))
        redelivered: dict[str, Any] = {**common, "trigger_type": "task_fire"}
        return Investigation(
            **redelivered,
            status=InvestigationStatus.SKIPPED,
            finished_at=finished.isoformat(),
        ), 0

    in_incident = days_ago <= scenario.incident_days_ago
    counters, failed_rubrics = _build_funnel_counters(
        rng,
        scanned=scanned,
        # The fetcher pulls at most `budget_per_metric` traces per scope, so
        # that -- not the raw evaluation cap -- is where sampling bites.
        cap=budget,
        metric_count=metric_count,
        # A flat override skips the jitter as well as the incident shape: asking
        # for a deployment where nothing fails and getting a few failures anyway
        # would defeat the point of the knob.
        failure_rate=(
            scenario.failure_rate
            if scenario.failure_rate is not None
            else (
                scenario.incident_failure_rate
                if in_incident
                else scenario.baseline_failure_rate
            )
            * rng.uniform(0.8, 1.2)
        ),
        drop_rate=scenario.drop_rate,
        eval_error_rate=0.012 if rng.random() > 0.15 else 0.06,
        clustering_broke=index == broken_clustering_index,
        memory_truncated=index == memory_truncated_index,
    )
    # Long enough to be worth the elapsed column, and longer when there is more
    # to evaluate.
    elapsed = 90 + counters.trajectories_evaluated * rng.uniform(0.7, 1.6)
    finished_at = created_at + dt.timedelta(seconds=elapsed)
    if ends_by_anchor and created_at <= scenario.anchor < finished_at:
        # A file holds nothing dated after the moment it was generated for:
        # a sweep that started just before it is done by then.
        finished_at = scenario.anchor
    return Investigation(
        **common,
        status=InvestigationStatus.DONE,
        finished_at=finished_at.isoformat(),
        counters=counters,
        summary={
            "observed_agent_name": config.observed_agent_name,
            "window_start": window_start.isoformat(),
            "window_end": window_end.isoformat(),
            "budget_per_metric": budget,
            "multi_turn_metrics": list(config.multi_turn_metrics),
            "single_turn_metrics": list(config.single_turn_metrics),
            "multi_turn_pages_evaluated": max(
                1, counters.trajectories_evaluated // 25
            ),
            "single_turn_pages_evaluated": 0,
            # Per-(case, metric) outcomes: every evaluated trace is judged by
            # every metric, so these are the trace tallies times the metrics.
            "metrics_passed": counters.trajectories_eval_passed * metric_count,
            "metrics_failed": counters.trajectories_eval_failed * metric_count,
            "metrics_errored": counters.trajectories_eval_errored
            * metric_count,
            **_build_custom_metric_summary(counters, config.metrics_gcs_bucket),
        },
    ), max(
        0,
        failed_rubrics
        - counters.findings_errored
        - counters.findings_unclustered,
    )


def _pick_clusters_for_run(
    rng: random.Random,
    *,
    scenario: Scenario,
    days_ago: float,
    counters: InvestigationCounters,
    rubrics_to_place: int,
    is_newest_sweep: bool,
) -> list[tuple[Defect, int, int]]:
    """Selects defects observed in a sweep and distributes failed rubrics among them.

    Args:
        rng: Seeded random number generator.
        scenario: Deployment scenario parameters.
        days_ago: Elapsed days from scenario anchor to sweep completion.
        counters: Investigation counters for the sweep.
        rubrics_to_place: Count of failed rubrics to allocate to clusters.
        is_newest_sweep: Whether this is the most recent completed sweep.

    Returns:
        List of tuples `(defect, item_count, trajectory_count)` for each cluster.
    """
    if rubrics_to_place <= 0 or counters.trajectories_eval_failed <= 0:
        return []

    active = [
        d for d in DEFECTS if _is_active(d, days_ago, scenario, is_newest_sweep)
    ]
    if not active:
        return []

    # More failing rubrics means more distinct issues behind them, but a sweep
    # never invents more clusters than it has rubrics to fill them with.
    wanted = min(len(active), rubrics_to_place, 1 + int(rubrics_to_place / 4))
    chosen: list[Defect] = [d for d in active if d.guaranteed][:wanted]
    pool = [d for d in active if d not in chosen]
    weights = [d.weight for d in pool]
    for _ in range(wanted - len(chosen)):
        pick = rng.choices(pool, weights=weights, k=1)[0]
        chosen.append(pick)
        position = pool.index(pick)
        pool.pop(position)
        weights.pop(position)

    shares = _split(rng, rubrics_to_place, len(chosen))
    clusters: list[tuple[Defect, int, int]] = []
    for defect, item_count in zip(chosen, shares, strict=True):
        if item_count <= 0:
            continue
        # A defect usually breaks a couple of rubrics in the same conversation,
        # so it spans fewer traces than it has rubrics -- and never more traces
        # than the sweep saw fail.
        trajectory_count = max(
            1,
            min(
                counters.trajectories_eval_failed,
                item_count,
                int(item_count / rng.uniform(1.0, 2.2)) or 1,
            ),
        )
        clusters.append((defect, item_count, trajectory_count))
    return clusters


def _is_active(
    defect: Defect, days_ago: float, scenario: Scenario, is_newest_sweep: bool
) -> bool:
    """Checks whether a defect is eligible to occur in a historical sweep window.

    Args:
        defect: Candidate defect definition.
        days_ago: Elapsed days from the anchor timestamp.
        scenario: Deployment scenario parameters.
        is_newest_sweep: Whether evaluating the newest completed sweep.

    Returns:
        True if the defect can be sampled for the sweep.
    """
    if defect.guaranteed:
        # Its whole purpose is to be a first sighting, so it belongs to exactly
        # one sweep -- pinning it by a day offset would make that depend on
        # where the anchor happens to fall inside the cadence.
        return is_newest_sweep
    starts = defect.starts_days_ago
    if starts is None and defect.key.startswith("regression_"):
        starts = scenario.incident_days_ago
    if starts is not None and days_ago > starts:
        return False  # the regression had not landed yet
    return not (
        defect.ends_days_ago is not None and days_ago < defect.ends_days_ago
    )


def _split(rng: random.Random, total: int, parts: int) -> list[int]:
    """Splits an integer total into positive integer shares, ordered descending.

    Args:
        rng: Seeded random number generator.
        total: Total value to partition.
        parts: Number of partitions to create.

    Returns:
        List of partition sizes summing to `total`.
    """
    if parts <= 1:
        return [total]
    cuts = sorted(
        rng.sample(range(1, max(2, total)), min(parts - 1, max(1, total - 1)))
    )
    shares, previous = [], 0
    for cut in cuts:
        shares.append(cut - previous)
        previous = cut
    shares.append(total - previous)
    shares += [0] * (parts - len(shares))
    return sorted(shares, reverse=True)


def _build_occurrence(
    rng: random.Random,
    *,
    defect: Defect,
    insight_id: str,
    investigation_id: str,
    created_at: dt.datetime,
    agent_name: str,
    item_count: int,
    trajectory_count: int,
    verified_rate: float,
    lists_atif: bool = False,
) -> InsightOccurrence:
    """Builds an occurrence sighting with representative rubric examples.

    Args:
        rng: Seeded random number generator.
        defect: Observed defect definition.
        insight_id: Parent insight identifier.
        investigation_id: Investigation identifier where sighting occurred.
        created_at: Timestamp when sighting was recorded.
        agent_name: Name of the observed agent.
        item_count: Total number of failed rubrics in this cluster.
        trajectory_count: Total number of distinct traces exhibiting this defect.
        verified_rate: Probability of generating cluster-verification analysis.
        lists_atif: Whether the occurrence lists the ATIF sample run: in
            place of its first conversation, or after its only one.

    Returns:
        Populated `InsightOccurrence` instance.
    """
    trajectory_ids = [
        f"case-{rng.randrange(16**6):06x}" for _ in range(trajectory_count)
    ]
    if lists_atif and len(trajectory_ids) > 1:
        trajectory_ids[0] = ATIF_TRAJECTORY_ID
    elif lists_atif:
        # Never in place of the only travel conversation, whose findings
        # would then stand above a coding agent's run: listed beside it.
        trajectory_ids.append(ATIF_TRAJECTORY_ID)
    # The conversations a finding is kept of: the first `MAX_EXAMPLES` the
    # occurrence lists. A reader opens them from the finding, so their turns
    # are returned; the ones listed after them keep the state their id
    # gives, not archived and expired included. The trajectory-file sample
    # is a coding agent's run: listed, and quoted by no finding about
    # travel.
    taken: set[str] = set()
    for position, case_id in enumerate(trajectory_ids):
        if case_id == ATIF_TRAJECTORY_ID or len(taken) >= MAX_EXAMPLES:
            continue
        readable = _resolve_readable_id(case_id, taken)
        trajectory_ids[position] = readable
        taken.add(readable)
    kept = [t for t in trajectory_ids if t in taken]
    traces: dict[str, list[dict]] = {}
    examples = []
    for ordinal in range(min(MAX_EXAMPLES, item_count)):
        # One per distinct conversation first, then further findings.
        case_id = kept[ordinal % len(kept)]
        if case_id not in traces:
            traces[case_id] = _build_trace(rng, defect, created_at)
        example = FindingExample(
            finding=Finding(
                expected_behavior=rng.choice(defect.expected),
                actual_behavior=rng.choice(defect.actual).format(
                    case=case_id,
                    value=_pick_value(defect, traces[case_id]),
                ),
                trajectory_id=case_id,
                agent_id=defect.agent_id,
            ),
            trajectory_id=case_id,
            turns=traces[case_id],
        )
        # The same texts about the same conversation are one finding.
        if example not in examples:
            examples.append(example)
    # Off a stream of its own, keyed to this sighting, so that `verified_rate`
    # changes which sightings carry an analysis and nothing else. Drawing from
    # `rng` would shift every value after it -- the investigations and insights stayed
    # identical but a case id sampled into one investigation's event prose did not, which
    # is exactly the kind of difference that wastes an afternoon. One seed now
    # yields one deployment at any rate, so its diagnosed and undiagnosed
    # renderings can be put side by side.
    verified_rng = random.Random(  # noqa: S311 - seeded for deterministic mock data
        f"{insight_id}:{investigation_id}:verification"
    )
    analyses = (
        {
            VERIFICATION_ANALYSIS_KEY: _build_verification(
                verified_rng,
                defect=defect,
                trajectory_count=trajectory_count,
                created_at=created_at,
            )
        }
        if verified_rng.random() < verified_rate
        else {}
    )
    return InsightOccurrence(
        occurrence_id=f"occ-{uuid.UUID(int=rng.getrandbits(128)).hex[:12]}",
        insight_id=insight_id,
        occurrence_state=OccurrenceState.TRACKED,
        investigation_id=investigation_id,
        created_at=created_at,
        observed_agent_key=agent_name,
        label=defect.label,
        finding_count=item_count,
        trajectory_count=len(trajectory_ids),
        trajectory_ids=trajectory_ids,
        analyses=analyses,
        examples=examples,
    )


def _pick_value(defect: Defect, turns: list[dict]) -> str:
    """Picks the value a finding quotes for the request of a conversation.

    Args:
        defect: The defect.
        turns: The stored turns of the conversation, which open with the
            request drawn for it.

    Returns:
        The entry of `Defect.values` for that request; empty for a defect
        whose findings quote none.
    """
    if not defect.values:
        return ""
    prompt = turns[0]["events"][0]["content"]["parts"][0]["text"]
    return defect.values[defect.prompts.index(prompt)]


def is_readable_conversation(case_id: str) -> bool:
    """Checks whether the server returns the turns of a conversation.

    Mirrors the rules of `mock_aqa_server._build_conversation`, which decides
    by the id: every seventh conversation was not archived and every eleventh
    has expired.

    Args:
        case_id: The conversation's id.

    Returns:
        True when its turns are returned.
    """
    ordinal = int(
        hashlib.sha1(case_id.encode(), usedforsecurity=False).hexdigest()[:8],
        16,
    )
    return ordinal % 7 != 0 and ordinal % 11 != 0


def _resolve_readable_id(case_id: str, taken: Collection[str] = ()) -> str:
    """Returns the id itself, or the next free one whose turns are returned.

    Args:
        case_id: An id of the form ``case-<six hex digits>``.
        taken: Ids that are in use.

    Returns:
        The first id at or after it that `is_readable_conversation` accepts
        and that is not taken.
    """
    number = int(case_id.removeprefix("case-"), 16)
    while (
        not is_readable_conversation(f"case-{number:06x}")
        or f"case-{number:06x}" in taken
    ):
        number = (number + 1) % 16**6
    return f"case-{number:06x}"


def _build_verification(
    rng: random.Random,
    *,
    defect: Defect,
    trajectory_count: int,
    created_at: dt.datetime,
) -> ClusterVerification:
    """Builds a cluster-verification analysis record for a defect sighting.

    Args:
        rng: Seeded random number generator.
        defect: Observed defect definition.
        trajectory_count: Number of conversation traces exhibiting the defect.
        created_at: Verification timestamp.

    Returns:
        Populated `ClusterVerification` instance.
    """
    return ClusterVerification(
        model="gemini-3.7-flash",
        valid=True,
        explanation=f"The agent {defect.label}. {rng.choice(defect.expected)}",
        rationale=(
            f"Read {trajectory_count} trajectory(s) in this cluster; every one of "
            f"them showed the same departure, so it is the cluster's defect "
            f"rather than one trajectory's."
        ),
        refined_label=defect.label,
        created_at=created_at,
    )


def _build_root_causes(
    occurrences: list[InsightOccurrence], *, rate: float
) -> list[RootCause]:
    """Generates synthetic root-cause records against the latest occurrence of sampled insights.

    Uses a deterministic PRNG seeded per insight ID to keep selection stable across runs.

    Args:
        occurrences: List of generated `InsightOccurrence` objects.
        rate: Probability (0.0 to 1.0) of generating a root cause for each insight.

    Returns:
        List of generated `RootCause` instances.
    """
    if rate <= 0:
        return []
    newest: dict[str, InsightOccurrence] = {}
    for occurrence in occurrences:
        current = newest.get(occurrence.insight_id)
        if current is None or occurrence.created_at > current.created_at:
            newest[occurrence.insight_id] = occurrence

    records = []
    for insight_id, occurrence in sorted(newest.items()):
        rng = random.Random(f"{insight_id}:root-cause")  # noqa: S311 - seeded for deterministic mock data
        if rng.random() >= rate:
            continue
        records.append(
            RootCause(
                root_cause_id=uuid.UUID(int=rng.getrandbits(128)).hex,
                insight_id=insight_id,
                occurrence_id=occurrence.occurrence_id,
                agent_revision=occurrence.agent_revision,
                summary=(
                    f"The agent {occurrence.label} because the instruction "
                    f"covering that step is stated as a preference rather than "
                    f"a constraint, so the model treats it as optional."
                ),
                edits=[
                    ProposedEdit(
                        path="app/agent.py",
                        start_line=42,
                        end_line=44,
                        before=(
                            "    instruction=(\n"
                            '        "Help the user with their request."\n'
                            "    ),\n"
                        ),
                        after=(
                            "    instruction=(\n"
                            '        "Help the user with their request. "\n'
                            f'        "The agent never {occurrence.label}."\n'
                            "    ),\n"
                        ),
                        rationale="States the missing step as a constraint.",
                    )
                ],
                created_at=occurrence.created_at + dt.timedelta(hours=1),
            )
        )
    return records


def _build_trace(
    rng: random.Random, defect: Defect, when: dt.datetime
) -> list[dict]:
    """Builds a conversation turn trace exhibiting the specified defect.

    Args:
        rng: Seeded random number generator.
        defect: Defect definition providing provocative user prompts.
        when: Timestamp for the simulated turn events.

    Returns:
        List of serialized `ConversationTurn` dictionaries.
    """
    prompt = rng.choice(defect.prompts)
    turns = [
        ConversationTurn(
            turn_index=0,
            events=[
                AgentEvent(
                    author="user",
                    content={"role": "user", "parts": [{"text": prompt}]},
                    event_time=when,
                ),
                AgentEvent(
                    author="travel_desk_agent",
                    content={
                        "role": "model",
                        "parts": [{"text": "Let me check that for you."}],
                    },
                    event_time=when + dt.timedelta(seconds=1),
                ),
            ],
        ),
        ConversationTurn(
            turn_index=1,
            events=[
                AgentEvent(
                    author="travel_desk_agent",
                    content={
                        "role": "model",
                        "parts": [{"text": "All set -- anything else?"}],
                    },
                    event_time=when + dt.timedelta(seconds=4),
                )
            ],
        ),
    ]
    return [t.model_dump(mode="json", exclude_none=True) for t in turns]


def _build_insight_views(
    insights: dict[str, Insight],
    *,
    occurrences: list[InsightOccurrence],
    occurrence_counts: dict[str, int],
    trace_counts: dict[str, int],
    anchor: dt.datetime,
    auto_resolve_days: int,
    cadence_seconds: int,
    diagnosed: set[str] | None = None,
    root_causes: list[RootCause] | None = None,
) -> list[InsightView]:
    """Assembles read-view `InsightView` objects from insights and occurrences.

    Auto-resolution is evaluated across historical windows. The sweep that detects
    the stale state sets ``resolved_at``, as `resolve_stale_insights` does,
    exercising recorded resolution dates.

    Args:
        insights: Map of defect keys to stored `Insight` objects.
        occurrences: List of all generated `InsightOccurrence` sightings.
        occurrence_counts: Total occurrence count per defect key.
        trace_counts: Total affected trace count per defect key.
        anchor: Reference timestamp for the dataset.
        auto_resolve_days: Stale duration threshold before auto-resolving an insight.
        cadence_seconds: Investigation cadence in seconds.
        diagnosed: Set of insight IDs that have recorded root causes.
        root_causes: Optional generated `RootCause` records for rolling up `context_id`s.

    Returns:
        List of `InsightView` records sorted by `updated_at` descending.
    """
    last_run = {}
    for occurrence in occurrences:
        last_run[occurrence.insight_id] = (
            occurrence.investigation_id,
            occurrence.created_at,
        )
    context_ids_by_insight: dict[str, list[str]] = {}
    for record in sorted(
        root_causes or [],
        key=lambda r: (-r.created_at.timestamp(), r.root_cause_id),
    ):
        cid = record.context_id.strip()
        if not cid:
            continue
        bucket = context_ids_by_insight.setdefault(record.insight_id, [])
        if cid not in bucket:
            bucket.append(cid)

    views = []
    for key, insight in insights.items():
        stale_days = (anchor - insight.updated_at).total_seconds() / 86400
        status = insight.status
        resolved_at = None
        if auto_resolve_days and stale_days > auto_resolve_days:
            status = InsightStatus.RESOLVED
            # The first sweep after the issue went stale is the one that would
            # have resolved it, so that tick is the date recorded -- not the
            # instant the window elapsed, which no sweep was running at.
            went_stale = insight.updated_at + dt.timedelta(
                days=auto_resolve_days
            )
            resolved_at = _compute_next_sweep_after(
                went_stale, anchor, cadence_seconds
            )
        investigation_id, run_at = last_run.get(
            insight.insight_id, (None, None)
        )
        views.append(
            InsightView(
                **insight.model_dump(exclude={"status", "resolved_at"}),
                status=status,
                resolved_at=resolved_at,
                occurrence_count=occurrence_counts.get(key, 0),
                trajectory_count=trace_counts.get(key, 0),
                last_investigation_id=investigation_id,
                last_investigation_at=run_at,
                has_root_cause=insight.insight_id in (diagnosed or frozenset()),
                root_cause_context_ids=context_ids_by_insight.get(
                    insight.insight_id, []
                ),
            )
        )
    # Newest sighting first, the order a triage list is read in.
    return sorted(views, key=lambda v: v.updated_at, reverse=True)


def build_investigation_schedule(runs_per_day: int) -> str:
    """Builds the cron expression that fires on the grid the sweeps are generated on.

    The sweeps end on multiples of the cadence counted from midnight UTC, so
    the schedule the configuration shows has to name the same times, or the
    dashboard states one investigation a day beside several.

    Args:
        runs_per_day: Investigations generated per day.

    Returns:
        A five-field cron expression in UTC: every whole number of hours for
        a count that divides 24, every whole number of minutes for one that
        divides the day into a divisor of 60 minutes.

    Raises:
        ValueError: If no cron expression fires `runs_per_day` times a day at
            equal intervals.
    """
    if runs_per_day >= 1 and 24 % runs_per_day == 0:
        hours = 24 // runs_per_day
        if hours == 24:
            return "0 0 * * *"
        return "0 * * * *" if hours == 1 else f"0 */{hours} * * *"
    minutes = 1440 // runs_per_day if runs_per_day >= 1 else 0
    if minutes and 1440 % runs_per_day == 0 and 60 % minutes == 0:
        return "* * * * *" if minutes == 1 else f"*/{minutes} * * * *"
    raise ValueError(
        f"no cron expression fires {runs_per_day} times a day at equal "
        "intervals; use a count that divides the day into whole hours, or "
        "into a number of minutes that divides the hour."
    )


def _compute_next_sweep_after(
    when: dt.datetime, anchor: dt.datetime, cadence_seconds: int
) -> dt.datetime:
    """Computes the first cadence boundary at or after ``when``, capped at ``anchor``.

    Args:
        when: Timestamp to align forward to the next cadence tick.
        anchor: Reference timestamp bounding the maximum time.
        cadence_seconds: Cadence interval in seconds.

    Returns:
        Aligned cadence boundary timestamp.
    """
    tick = int(when.timestamp())
    aligned = -(-tick // cadence_seconds) * cadence_seconds
    return min(dt.datetime.fromtimestamp(aligned, tz=dt.UTC), anchor)


# --------------------------------------------------------------------------- #
# Progress events                                                              #
# --------------------------------------------------------------------------- #


def _render_init_event(
    config: Config,
    window_start: dt.datetime,
    window_end: dt.datetime,
    budget: int,
) -> str:
    """Renders the opening initialization event message in markdown.

    Args:
        config: Effective AQA configuration.
        window_start: Window start timestamp.
        window_end: Window end timestamp.
        budget: Evaluation budget per metric.

    Returns:
        Markdown-formatted initialization event text.
    """
    multi = ", ".join(f"`{m}`" for m in config.multi_turn_metrics) or "_none_"
    single = ", ".join(f"`{m}`" for m in config.single_turn_metrics) or "_none_"
    return (
        f"## Ambient Quality Agent\n\n"
        f"Investigating **`{config.observed_agent_name}`**.\n\n"
        f"- Window: `{window_start.isoformat()}` → `{window_end.isoformat()}`\n"
        f"- Budget per metric: `{budget}`\n"
        f"- Multi-turn metrics: {multi}\n"
        f"- Single-turn metrics: {single}\n"
    )


def _build_progress_events(
    record: Investigation,
    clusters: list[tuple[Defect, int, int]],
    config: Config,
) -> list[InvestigationEvent]:
    """Builds stored warning events for a completed mock sweep.

    Routine narrative summaries (`init`, evaluation totals, correlation
    summaries) go to Cloud Logging and the chat stream only; stored events
    carry warnings and cancellations.

    Args:
        record: Completed investigation record.
        clusters: Allocated defect clusters for the sweep.
        config: Effective AQA configuration.

    Returns:
        List of chronological warning `InvestigationEvent` instances.
    """
    del clusters
    counters = record.counters
    started = dt.datetime.fromisoformat(record.created_at)
    texts: list[tuple[str, str]] = []
    if counters.trajectories_unread > 0:
        texts.append(
            (
                "eval_multi_turn",
                f"**MULTI_TURN evaluation:** Stopped early near the memory limit "
                f"({counters.trajectories_unread} trajectory(s) left unread).\n",
            )
        )
    if not config.single_turn_metrics:
        texts.append(
            (
                "eval_single_turn",
                "**SINGLE_TURN evaluation:** _Skipped (no metrics configured or "
                "zero budget)._\n",
            )
        )

    # No event of a finished sweep is dated after its end.
    ended = (
        dt.datetime.fromisoformat(record.finished_at)
        if record.finished_at
        else None
    )
    stamps = [
        started + dt.timedelta(seconds=6 + 24 * i) for i in range(len(texts))
    ]
    return [
        InvestigationEvent(
            created_at=(min(stamp, ended) if ended else stamp).isoformat(),
            text=text,
            source=source,
        )
        for stamp, (source, text) in zip(stamps, texts, strict=True)
    ]


def _render_correlation_summary(
    counters: InvestigationCounters, clusters: list[tuple[Defect, int, int]]
) -> str:
    """Renders the insight correlation progress summary in markdown.

    Args:
        counters: Investigation counters for the sweep.
        clusters: Allocated defect clusters with counts.

    Returns:
        Markdown summary string.
    """
    if not clusters:
        return "**Insights:** no findings to correlate.\n"
    total_rubrics = (
        sum(item for _, item, _ in clusters)
        + counters.findings_errored
        + counters.findings_unclustered
    )
    header = (
        f"**Insights:** {total_rubrics} finding(s) grouped into "
        f"{len(clusters)} insight(s): {counters.insights_created} new, "
        f"{counters.insights_recurring} recurring.\n"
    )
    skipped = ""
    if counters.findings_errored or counters.findings_unclustered:
        skipped = (
            f"**Insights -- skipped finding(s):** {counters.findings_errored} errored, "
            f"{counters.findings_unclustered} unclustered (of {total_rubrics} total); "
            f"see the logs for details.\n"
        )
    lines = "".join(
        f"- _{defect.label}_ ({'new' if i < counters.insights_created else 'recurring'}): "
        f"{item_count} finding(s) across {trajectory_count} trajectory(s); cases: "
        f"case-{_compute_stable_case_id(defect.key, item_count)}\n"
        for i, (defect, item_count, trajectory_count) in enumerate(clusters)
    )
    return header + skipped + lines


def _compute_stable_id(key: str) -> str:
    """Generates a deterministic 12-character hex ID derived from a defect key.

    Args:
        key: Defect identifier string.

    Returns:
        12-character hex string.
    """
    return uuid.uuid5(uuid.NAMESPACE_OID, key).hex[:12]


def _compute_stable_case_id(key: str, item_count: int) -> str:
    """Generates a deterministic 6-character hex case ID stable across processes.

    Args:
        key: Defect identifier string.
        item_count: Count of failed rubrics.

    Returns:
        6-character hex string.
    """
    return uuid.uuid5(uuid.NAMESPACE_OID, f"{key}:{item_count}").hex[:6]


# --------------------------------------------------------------------------- #
# The states a table has to draw                                               #
# --------------------------------------------------------------------------- #
# A month of an ambient deployment is rows that look alike: scheduled, done,
# a few hundred conversations each. A table is tested by the rows that
# differ, and a real deployment has one or two of them at a time. `--ui-states`
# puts all of them into one dataset: every trigger, every status, and the
# counters at their limits.

UI_STATE_KEYS = (
    "all_passed",
    "all_failed",
    "lossy",
    "partial",
    "unevaluated",
    "unestimated",
    "empty",
    "manual_week",
    "custom_focus",
    "manual_failed",
    "manual_cancelled",
    "manual_stalled",
    "deploy_done",
    "deploy_scheduled",
)
"""The states `add_ui_states` adds, as the keys of the map it returns."""

_SHAPED_OFFSETS = {
    "all_passed": 5,
    "all_failed": 8,
    "lossy": 11,
    "partial": 13,
    "unevaluated": 15,
    "unestimated": 19,
}
"""Which scheduled investigation takes each shape, counted back from the
newest one that `add_ui_states` may change. Apart, so each stands between two
ordinary rows and its change against the row before can be read."""

_EMPTY_OFFSETS = (22, 23, 24, 25)
"""Four investigations in a row that read a window without conversations: the
dashboard folds such a run into one line."""

_EVALUATION_COUNTERS = (
    "trajectories_evaluated",
    "trajectories_eval_passed",
    "trajectories_eval_failed",
    "trajectories_eval_errored",
    "estimated_trajectories_eval_passed",
    "estimated_trajectories_eval_failed",
    "trajectories_evaluated_with_risk_signals",
)
"""The counters of the evaluation stage, zero in a failed investigation."""


def add_ui_states(dataset: dict[str, Any]) -> dict[str, str]:
    """Adds the investigations a deployment rarely has, for the dashboard to draw.

    1. Scheduled investigations that finished take a shape of their counters:
       everything passed, everything failed, a sample that was mostly lost,
       partial ingestion, nothing evaluated, no estimates, and four empty
       windows in a row.
    2. Investigations a person or a deployment started are added beside the
       schedule: finished ones with a week of more than a million
       conversations and with a review focus, a failed one, a cancelled one,
       one that fell silent while running, and one that waits for its
       trigger. The dashboard keeps them out of the totals of the schedule,
       so the large window does not hide the others there.

    The dataset is changed in place. A history too short for a shape is left
    without it.

    Args:
        dataset: A dataset `build_dataset` returned.

    Returns:
        The id of the investigation that shows each state, by its key in
        `UI_STATE_KEYS`; ``empty`` names the newest of the four.
    """
    runs: list[dict[str, Any]] = dataset["runs"]
    anchor = dt.datetime.fromisoformat(dataset["anchor"])
    # The newest three hold the cases the dataset has of its own: the running
    # sweep, the one that sees the guaranteed defect, and the truncated one.
    plain = [
        run
        for run in reversed(runs[:-3])
        if run["status"] == "done"
        and run["trigger_type"] == "scheduled"
        and not run.get("error")
        and run["counters"]["trajectories_eval_passed"] > 0
        and run["counters"]["trajectories_eval_failed"] > 0
        and run["counters"]["trajectories_unread"] == 0
    ]
    shown: dict[str, str] = {}
    shapes: dict[str, Callable[[dict[str, Any]], None]] = {
        "all_passed": lambda run: _set_verdicts(run, passed_share=1.0),
        "all_failed": lambda run: _set_verdicts(run, passed_share=0.0),
        "lossy": _shape_lossy_run,
        "partial": _shape_partial_run,
        "unevaluated": _shape_unevaluated_run,
        "unestimated": _shape_unestimated_run,
    }
    for key, offset in _SHAPED_OFFSETS.items():
        if offset < len(plain):
            shapes[key](plain[offset])
            shown[key] = plain[offset]["investigation_id"]
    for offset in _EMPTY_OFFSETS:
        if offset < len(plain):
            _shape_empty_run(plain[offset])
            shown.setdefault("empty", plain[offset]["investigation_id"])
    # A run without failures or without conversations saw no insight.
    cleared = {
        shown[key] for key in ("all_passed", "unevaluated") if key in shown
    } | {
        plain[offset]["investigation_id"]
        for offset in _EMPTY_OFFSETS
        if offset < len(plain)
    }
    dataset["occurrences"] = [
        occurrence
        for occurrence in dataset["occurrences"]
        if occurrence["investigation_id"] not in cleared
    ]

    if plain:
        added = _build_started_runs(dataset, plain[0], anchor)
        for key, run in added.items():
            runs.append(run)
            shown[key] = run["investigation_id"]
        runs.sort(key=lambda run: run["created_at"])
    return shown


def _set_verdicts(run: dict[str, Any], *, passed_share: float) -> None:
    """Gives the verdicts of an investigation one share that passed.

    The conversations with a verdict keep their number, in the sample and in
    the estimate for all conversations, and so do the outcomes of each
    metric. An investigation in which nothing failed has no finding, so its
    insight counters are zero.

    Args:
        run: The investigation, changed in place.
        passed_share: Share of the verdicts that passed, from 0 to 1.
    """
    counters = run["counters"]
    for passed, failed in (
        ("trajectories_eval_passed", "trajectories_eval_failed"),
        (
            "estimated_trajectories_eval_passed",
            "estimated_trajectories_eval_failed",
        ),
    ):
        decided = counters[passed] + counters[failed]
        counters[passed] = round(decided * passed_share)
        counters[failed] = decided - counters[passed]
    decided = run["metrics_passed"] + run["metrics_failed"]
    run["metrics_passed"] = round(decided * passed_share)
    run["metrics_failed"] = decided - run["metrics_passed"]
    summary = run.get("summary") or {}
    for name in ("metrics_passed", "metrics_failed"):
        if name in summary:
            summary[name] = run[name]
    for outcome in (summary.get("metrics_by_name") or {}).values():
        decided = outcome["passed"] + outcome["failed"]
        outcome["passed"] = round(decided * passed_share)
        outcome["failed"] = decided - outcome["passed"]
    if counters["trajectories_eval_failed"] == 0:
        _clear_findings(run)


def _clear_findings(run: dict[str, Any]) -> None:
    """Leaves an investigation without findings, clusters or insights.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    for name in counters:
        if name.startswith(("findings_", "clusters_", "insights_")):
            counters[name] = 0
    _set_event_text(
        run, "insight_correlation", "**Insights:** no findings to correlate.\n"
    )


def _set_event_text(run: dict[str, Any], source: str, text: str) -> None:
    """Rewrites one line of the log of an investigation.

    Args:
        run: The investigation, changed in place.
        source: The stage that wrote the line.
        text: The line.
    """
    lines = (run.get("summary") or {}).get("events") or []
    for index, event in enumerate(run.get("events") or []):
        if event.get("source") != source:
            continue
        event["text"] = text
        if index < len(lines):
            lines[index] = text


def _set_evaluated(run: dict[str, Any], evaluated: int) -> None:
    """Sets how many conversations an investigation evaluated, in its log too.

    Args:
        run: The investigation, changed in place.
        evaluated: Conversations evaluated: passed, failed and errored.
    """
    run["counters"]["trajectories_evaluated"] = evaluated
    _set_event_text(
        run,
        "eval_multi_turn",
        f"**MULTI_TURN evaluation:** {evaluated} trajectory(s) evaluated.\n",
    )


def _shape_lossy_run(run: dict[str, Any]) -> None:
    """Loses a third of the sample of an investigation.

    A sixth fails ingestion and a sixth returns no verdict, so the row
    carries the warning of a sample that lost more than a tenth.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    sampled = (
        counters["trajectories_ingested"]
        + counters["trajectories_ingested_partial"]
        + counters["trajectories_ingested_failed"]
    )
    lost_each = sampled // 6
    moved = lost_each - counters["trajectories_ingested_failed"]
    counters["trajectories_ingested_failed"] = lost_each
    counters["trajectories_ingested"] -= moved
    read = sampled - lost_each
    errored = lost_each
    decided = read - errored
    share = counters["trajectories_eval_passed"] / (
        counters["trajectories_eval_passed"]
        + counters["trajectories_eval_failed"]
    )
    counters["trajectories_eval_errored"] = errored
    counters["trajectories_eval_passed"] = round(decided * share)
    counters["trajectories_eval_failed"] = (
        decided - counters["trajectories_eval_passed"]
    )
    _set_evaluated(run, read)


def _shape_partial_run(run: dict[str, Any]) -> None:
    """Ingests most of the sample of an investigation with telemetry missing.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    complete = counters["trajectories_ingested"]
    moved = complete * 4 // 5
    counters["trajectories_ingested"] = complete - moved
    counters["trajectories_ingested_partial"] += moved


def _shape_unevaluated_run(run: dict[str, Any]) -> None:
    """Ends the evaluation of an investigation without one verdict.

    Every conversation that was read returns an evaluation error: the
    investigation finished and has no pass rate.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    read = (
        counters["trajectories_ingested"]
        + counters["trajectories_ingested_partial"]
    )
    for name in _EVALUATION_COUNTERS:
        counters[name] = 0
    counters["trajectories_eval_errored"] = read
    errored = run["metrics_passed"] + run["metrics_failed"]
    run["metrics_errored"] += errored
    run["metrics_passed"] = run["metrics_failed"] = 0
    summary = run.get("summary") or {}
    for name in ("metrics_passed", "metrics_failed", "metrics_errored"):
        if name in summary:
            summary[name] = run[name]
    for outcome in (summary.get("metrics_by_name") or {}).values():
        outcome["errored"] += outcome["passed"] + outcome["failed"]
        outcome["passed"] = outcome["failed"] = 0
    _set_evaluated(run, read)
    _clear_findings(run)


def _shape_unestimated_run(run: dict[str, Any]) -> None:
    """Takes the estimates for all conversations out of an investigation.

    An agent whose selector picks its conversations has none: both counters
    are zero, and the dashboard then prints the rate of the sample.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    counters["estimated_trajectories_eval_passed"] = 0
    counters["estimated_trajectories_eval_failed"] = 0


def _shape_empty_run(run: dict[str, Any]) -> None:
    """Empties the window of an investigation: it finished and read nothing.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    for name in counters:
        counters[name] = 0
    run["metrics_passed"] = run["metrics_failed"] = run["metrics_errored"] = 0
    summary = run.get("summary") or {}
    for name in ("metrics_passed", "metrics_failed", "metrics_errored"):
        if name in summary:
            summary[name] = 0
    summary["metrics_by_name"] = {}
    _set_evaluated(run, 0)
    _clear_findings(run)


def _build_started_runs(
    dataset: dict[str, Any], base: dict[str, Any], anchor: dt.datetime
) -> dict[str, dict[str, Any]]:
    """Builds the investigations that the schedule did not start.

    Each is a copy of a finished scheduled investigation with another
    trigger, time and status. A finished copy sees the insights its source
    saw, as occurrences of its own that are added to the dataset.

    Args:
        dataset: The dataset; occurrences are appended to it.
        base: A finished scheduled investigation with conversations.
        anchor: The moment the dataset was generated for.

    Returns:
        The investigations, by their key in `UI_STATE_KEYS`.
    """

    def compute_hours_ago(hours: float) -> dt.datetime:
        return anchor - dt.timedelta(hours=hours)

    def build(
        key: str,
        *,
        trigger: str,
        status: str,
        started: dt.datetime,
        window: tuple[dt.datetime, dt.datetime] | None,
        scale: float = 1.0,
    ) -> dict[str, Any]:
        run = _copy_run(base, key, trigger, started, window)
        run["status"] = status
        if status == "done":
            _scale_window(run, scale)
            _copy_occurrences(dataset, base, run)
        else:
            _clear_results(run)
        return run

    week = build(
        "manual_week",
        trigger=MANUAL_TRIGGER_TYPE,
        status="done",
        started=compute_hours_ago(26),
        window=(compute_hours_ago(26 + 7 * 24), compute_hours_ago(26)),
        # The sample is a small fraction of a percent of the window, and the
        # counts need their thousands separators.
        scale=1_234_567 / base["counters"]["trajectories_scanned"],
    )
    focus = build(
        "custom_focus",
        trigger=CUSTOM_TRIGGER_TYPE,
        status="done",
        started=compute_hours_ago(50),
        window=(compute_hours_ago(50 + 48), compute_hours_ago(50)),
        scale=8.0,
    )
    focus["custom_overrides"] = CustomOverrides(
        review_focus="Refund requests above the daily allowance"
    ).model_dump()
    failed = build(
        "manual_failed",
        trigger=MANUAL_TRIGGER_TYPE,
        status="failed",
        started=compute_hours_ago(74),
        window=(compute_hours_ago(74 + 24), compute_hours_ago(74)),
    )
    failed["error"] = (
        "google.api_core.exceptions.DeadlineExceeded: 504 Deadline exceeded "
        "while reading the telemetry of the window."
    )
    cancelled = build(
        "manual_cancelled",
        trigger=MANUAL_TRIGGER_TYPE,
        status="cancelled",
        started=compute_hours_ago(98),
        window=(compute_hours_ago(98 + 24), compute_hours_ago(98)),
    )
    # Silent for longer than a running investigation may be: the dashboard
    # reads it as stalled and offers to cancel it.
    stalled = build(
        "manual_stalled",
        trigger=MANUAL_TRIGGER_TYPE,
        status="running",
        started=compute_hours_ago(3),
        window=(compute_hours_ago(3 + 24), compute_hours_ago(3)),
    )
    stalled["finished_at"] = None
    stalled["elapsed_seconds"] = None
    stalled["progress"] = {
        "stage": "Multi-turn evaluation",
        "evaluated": 120,
        "total": base["budget_per_metric"],
        "findings": 0,
        "updated_at": compute_hours_ago(2.75).isoformat(),
    }
    deployed = build(
        "deploy_done",
        trigger="update",
        status="done",
        started=compute_hours_ago(121),
        window=(compute_hours_ago(121 + 2), compute_hours_ago(121)),
        scale=0.3,
    )
    waiting = build(
        "deploy_scheduled",
        trigger="task_fire",
        status="scheduled",
        started=compute_hours_ago(1),
        window=None,
    )
    waiting["finished_at"] = None
    waiting["elapsed_seconds"] = None
    waiting["due_at"] = (anchor + dt.timedelta(hours=12)).isoformat()
    return {
        "manual_week": week,
        "custom_focus": focus,
        "manual_failed": failed,
        "manual_cancelled": cancelled,
        "manual_stalled": stalled,
        "deploy_done": deployed,
        "deploy_scheduled": waiting,
    }


def _copy_run(
    base: dict[str, Any],
    key: str,
    trigger: str,
    started: dt.datetime,
    window: tuple[dt.datetime, dt.datetime] | None,
) -> dict[str, Any]:
    """Copies an investigation to another id, trigger, start and window.

    Args:
        base: The investigation to copy.
        key: What the copy shows; its id is derived from it.
        trigger: The ``trigger_type`` of the copy.
        started: When the copy started. Its log keeps the pace of the
            source.
        window: Start and end of its window, or None for none.

    Returns:
        The copy.
    """
    run = json.loads(json.dumps(base))
    run["investigation_id"] = uuid.uuid5(
        uuid.NAMESPACE_OID, f"{base['investigation_id']}:{key}"
    ).hex[:8]
    run["trigger_type"] = trigger
    run["idempotency_key"] = f"{base['observed_agent_key']}:{key}"
    shift = started - dt.datetime.fromisoformat(base["created_at"])
    for name in ("created_at", "updated_at", "finished_at"):
        if run.get(name):
            run[name] = (
                dt.datetime.fromisoformat(run[name]) + shift
            ).isoformat()
    for event in run.get("events") or []:
        event["created_at"] = (
            dt.datetime.fromisoformat(event["created_at"]) + shift
        ).isoformat()
    start, end = (
        (window[0].isoformat(), window[1].isoformat())
        if window
        else (None, None)
    )
    run["window_start"], run["window_end"] = start, end
    summary = run.get("summary") or {}
    if "window_start" in summary:
        summary["window_start"], summary["window_end"] = start, end
    return run


def _scale_window(run: dict[str, Any], scale: float) -> None:
    """Scales the conversations of the window of an investigation.

    The sample is the one of the source, so only the conversations in the
    window and the estimates for them change.

    Args:
        run: The investigation, changed in place.
        scale: Factor of the conversations in the window. Below 1 the window
            holds fewer conversations than the source sampled, and the copy
            keeps the sample as its window.
    """
    counters = run["counters"]
    sampled = (
        counters["trajectories_ingested"]
        + counters["trajectories_ingested_partial"]
        + counters["trajectories_ingested_failed"]
        + counters["trajectories_unread"]
    )
    scanned = max(sampled, round(counters["trajectories_scanned"] * scale))
    factor = scanned / counters["trajectories_scanned"]
    counters["trajectories_scanned"] = scanned
    for name in (
        "estimated_trajectories_eval_passed",
        "estimated_trajectories_eval_failed",
    ):
        counters[name] = round(counters[name] * factor)


def _clear_results(run: dict[str, Any]) -> None:
    """Takes the results out of an investigation that did not finish.

    Args:
        run: The investigation, changed in place.
    """
    counters = run["counters"]
    for name in counters:
        counters[name] = 0
    run["metrics_passed"] = run["metrics_failed"] = run["metrics_errored"] = 0
    run["summary"] = None
    run["events"] = []
    run["progress"] = None


def _copy_occurrences(
    dataset: dict[str, Any], base: dict[str, Any], run: dict[str, Any]
) -> None:
    """Gives a copied investigation the sightings of its source.

    Args:
        dataset: The dataset; the occurrences are appended to it.
        base: The investigation the copy was made from.
        run: The copy. Every insight it sees existed before it, so it counts
            them as recurring. An estimate for all conversations grows with
            its window (`_scale_window`), so the share of an insight in the
            copy is the share in its source.
    """
    scanned = run["counters"]["trajectories_scanned"]
    base_scanned = base["counters"]["trajectories_scanned"]
    factor = scanned / base_scanned if scanned > 0 and base_scanned > 0 else 1.0
    copies = []
    for occurrence in dataset["occurrences"]:
        if occurrence["investigation_id"] != base["investigation_id"]:
            continue
        copy = json.loads(json.dumps(occurrence))
        copy["occurrence_id"] = (
            "occ-"
            + uuid.uuid5(
                uuid.NAMESPACE_OID,
                f"{occurrence['occurrence_id']}:{run['investigation_id']}",
            ).hex[:12]
        )
        copy["investigation_id"] = run["investigation_id"]
        copy["created_at"] = run["window_end"]
        if factor != 1.0 and copy["estimated_trajectory_count"] is not None:
            copy["estimated_trajectory_count"] *= factor
        copies.append(copy)
    dataset["occurrences"].extend(copies)
    counters = run["counters"]
    counters["insights_recurring"] += counters["insights_created"]
    counters["insights_created"] = 0


# --------------------------------------------------------------------------- #
# CLI                                                                          #
# --------------------------------------------------------------------------- #


_GOAL = """The travel desk agent books travel and files expenses for employees,
from a chat request. It must use its tools for anything factual (policy,
prices, employee records) and never answer those from memory.

A turn is a defect when the agent invents a fact a tool could have told it,
calls a tool with a value outside its documented set, or reports success for a
call that failed."""


def _build_memories(anchor: dt.datetime) -> list[dict[str, Any]]:
    """Builds synthetic memories anchored to the reference timestamp.

    Args:
        anchor: Reference timestamp for the dataset.

    Returns:
        List of memory dictionaries, oldest first.
    """
    seeded = [
        (
            12,
            "chat-4f2a91c0",
            "The travel agent's system prompt is in "
            "`travel_agent/prompts/system.md`; the tool descriptions are in "
            "`travel_agent/tools.py`.",
        ),
        (
            7,
            "chat-9b7e03d1",
            "Failed bookings are the `agent_events` rows whose `event_type` is "
            "`TOOL_ERROR` and whose tool is `book_flight`.",
        ),
        (
            2,
            "chat-9b7e03d1",
            "Expense categories are case-sensitive: `Flight` is rejected where "
            "`Airfare` is accepted.",
        ),
    ]
    out = []
    for days_ago, source, text in seeded:
        when = anchor - dt.timedelta(days=days_ago)
        out.append(
            {
                # The derivation `documents.memories.compute_memory_id` uses,
                # so an id the dashboard deletes by matches what a real
                # deployment would have stored it under.
                "id": hashlib.sha256(text.strip().encode()).hexdigest()[:12],
                "text": text,
                "source": source,
                "created_at": when.isoformat(),
            }
        )
    return out


MAX_FILE_BYTES = 1024 * 1024
MAX_SNAPSHOT_BYTES = 50 * 1024 * 1024
"""The publisher's caps. Hand-copies of `source_code.snapshot`, held level by
`tools/test_mock_aqa.py` -- a summary generated under different caps would put
the card's amber "truncated" note at a size a deployment never reaches."""

_SOURCE_IGNORED = (
    ".git",
    "node_modules",
    "__pycache__",
    ".venv",
    "dist",
    "build",
)
"""Directories `--source-dir` skips. Not the publisher's `.gcloudignore` reader:
the point is a summary of real code, not a second implementation of packaging."""


def _build_source_snapshot(scenario: Scenario) -> dict[str, Any] | None:
    """Builds the manifest summary dictionary for the Source card.

    Args:
        scenario: Deployment scenario parameters.

    Returns:
        Manifest summary dictionary, or None if source publishing is disabled.
    """
    if not scenario.source_published:
        return None
    rng = random.Random(f"{scenario.seed}:source")  # noqa: S311 - seeded for deterministic mock data
    # Sparse and non-contiguous, as Agent Runtime's revision ids are and
    # as the bucket's retention rule leaves them.
    kept = rng.randint(3, 6)
    newest = rng.randint(8, 40)
    published = scenario.anchor - dt.timedelta(hours=rng.uniform(2, 50))
    summary = {
        "available": True,
        "revision": str(newest),
        "revision_count": kept,
        "created_at": published.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "agent_directory": "app",
        "file_count": rng.randint(90, 240),
        "total_bytes": rng.randint(400_000, 3_500_000),
        "truncated_files": 0,
        "omitted_files": 0,
    }
    if scenario.source_dir:
        summary.update(_walk_source(pathlib.Path(scenario.source_dir)))
    return summary


def _build_deployments(
    scenario: Scenario, source: dict[str, Any] | None
) -> list[dict[str, str | None]]:
    """Builds realistic observed-agent deployment timestamps for the timeline.

    Places the newest revision just before the seeded incident (matching the
    source snapshot revision when published) and earlier healthy revisions at
    two-week intervals across the generated span.

    Args:
        scenario: Deployment scenario parameters.
        source: Source snapshot summary dictionary, or None.

    Returns:
        Chronologically ordered deployment records with `deployed_at` and
        `revision`.
    """
    if scenario.days < 5 or scenario.drop_rate >= 1.0:
        return []
    anchor_day = scenario.anchor.astimezone(dt.UTC).replace(
        hour=0, minute=0, second=0, microsecond=0
    )
    raw_rev = str((source or {}).get("revision") or "")
    newest_rev = int(raw_rev) if raw_rev.isdigit() else 14
    # Place the latest deploy at the start of the incident window, and earlier
    # healthy deploys spaced ~14 days apart back to the start of the span.
    latest_days_ago = min(
        scenario.days - 1, int(scenario.incident_days_ago) + 1
    )
    offsets: list[tuple[int, int, int]] = [(latest_days_ago, 17, 12)]
    cursor = latest_days_ago + 14
    hours_cycle = ((15, 42), (10, 18), (18, 5), (9, 30), (14, 20))
    step = 0
    while cursor < scenario.days:
        hh, mm = hours_cycle[step % len(hours_cycle)]
        offsets.append((cursor, hh, mm))
        cursor += 14
        step += 1

    deployments: list[dict[str, str | None]] = []
    # Assign revision numbers ascending from oldest to newest.
    for idx, (days_ago, hh, mm) in enumerate(reversed(offsets)):
        rev_num = newest_rev - (len(offsets) - 1 - idx)
        deployed_at = (
            anchor_day
            - dt.timedelta(days=days_ago)
            + dt.timedelta(hours=hh, minutes=mm)
        )
        if deployed_at > scenario.anchor:
            deployed_at = scenario.anchor - dt.timedelta(hours=2)
        deployments.append(
            {
                "deployed_at": deployed_at.strftime("%Y-%m-%dT%H:%M:%SZ"),
                "revision": str(rev_num)
                if source is not None and rev_num > 0
                else None,
            }
        )
    return deployments


def _walk_source(root: pathlib.Path) -> dict[str, Any]:
    """Scans a local repository directory applying size and truncation caps.

    Args:
        root: Root directory path of the codebase to inspect.

    Returns:
        Dictionary containing file counts, byte totals, and truncation metrics.
    """
    total = truncated = omitted = count = 0
    for path in sorted(root.rglob("*")):
        if not path.is_file() or path.is_symlink():
            continue
        if any(
            part in _SOURCE_IGNORED or part.startswith(".")
            for part in path.parts
        ):
            continue
        try:
            size = path.stat().st_size
        except OSError:
            omitted += 1
            continue
        if total >= MAX_SNAPSHOT_BYTES:
            omitted += 1
            continue
        if size > MAX_FILE_BYTES:
            size = MAX_FILE_BYTES
            truncated += 1
        total += size
        count += 1
    return {
        "agent_directory": root.name,
        "file_count": count,
        "total_bytes": total,
        "truncated_files": truncated,
        "omitted_files": omitted,
    }


def _render_diagnosed_note(occurrences: list[dict]) -> str:
    """Formats a diagnostic summary note indicating how many sightings were verified.

    Args:
        occurrences: List of occurrence dictionaries.

    Returns:
        Formatted summary clause, or an empty string if none are diagnosed.
    """
    diagnosed = sum(1 for o in occurrences if o.get("analyses"))
    return f", {diagnosed} of them diagnosed" if diagnosed else ""


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Generate a mock AQA deployment for the dashboard to draw."
    )
    parser.add_argument(
        "--out",
        default="scratch/mock_aqa.json",
        help="where to write the dataset (default: %(default)s).",
    )
    parser.add_argument(
        "--days", type=int, default=30, help="history depth in days."
    )
    parser.add_argument(
        "--runs-per-day",
        type=int,
        default=4,
        help=(
            "ambient sweeps per day; also fixes the cadence and the schedule "
            "(default: %(default)s). A count a cron expression fires evenly: "
            "1, 2, 3, 4, 6, 8, 12, 24, or 48, 72, 96, 120, 144, 240, 288, "
            "360, 480, 720, 1440."
        ),
    )
    parser.add_argument("--seed", type=int, default=7, help="RNG seed.")
    parser.add_argument(
        "--agent",
        default=DEFAULT_AGENT,
        help="observed agent name (default: %(default)s).",
    )
    parser.add_argument(
        "--anchor",
        default="",
        help=(
            "ISO timestamp the history ends at; default now, so the last 7 days "
            "are always the 7 days before you look."
        ),
    )
    parser.add_argument(
        "--incident-days-ago",
        type=float,
        default=3.0,
        help="when the seeded regression landed (default: %(default)s).",
    )
    # The two knobs that generate a *degenerate* deployment, which the dashboard
    # has to render as well as a busy one -- and which the real deployment will
    # not produce on demand.
    parser.add_argument(
        "--failure-rate",
        type=float,
        default=None,
        help=(
            "flat share of evaluated traces that fail, overriding the baseline "
            "and the incident spike; 0 generates a deployment with no failures, "
            "no clusters and no insights (default: the incident shape)."
        ),
    )
    parser.add_argument(
        "--verified-rate",
        type=float,
        default=0.0,
        help=(
            "share of sightings carrying a cluster-verification result, which "
            "is what the dashboard renders as a diagnosis; 0 matches a real "
            "deployment, where the pass is off by default (default: %(default)s)."
        ),
    )
    parser.add_argument(
        "--root-cause-rate",
        type=float,
        default=0.0,
        help=(
            "share of insights carrying a recorded root cause; 0 matches a "
            "fresh deployment, where no RCA turn has run yet "
            "(default: %(default)s)."
        ),
    )
    parser.add_argument(
        "--drop-rate",
        type=float,
        default=0.02,
        help=(
            "share of sampled traces lost before ingestion; 1 generates a "
            "deployment where nothing is ever ingested (default: %(default)s)."
        ),
    )
    parser.add_argument(
        "--source-dir",
        default="",
        help=(
            "a real directory for the Source card to summarize -- its file "
            "count and size, and anything the publisher's caps would truncate "
            "or omit (default: a synthesized snapshot)."
        ),
    )
    parser.add_argument(
        "--no-source",
        action="store_true",
        help=(
            "generate a deployment that has published no source snapshot, "
            "which is the Source card's amber state."
        ),
    )
    parser.add_argument(
        "--no-telemetry",
        action="store_true",
        help=(
            "generate a deployment whose agent has exported no telemetry, so "
            "every sweep fails its first read and nothing downstream runs -- "
            "the state a new customer starts in."
        ),
    )
    parser.add_argument(
        "--ui-states",
        action="store_true",
        help=(
            "add the investigations a deployment rarely has, so one dataset "
            "shows every state the dashboard draws: every trigger and status, "
            "and counters at their limits (all passed, all failed, a lost "
            "sample, empty windows, a window of a million conversations)."
        ),
    )
    parser.add_argument(
        "--compact",
        action="store_true",
        help="write minified JSON (smaller file).",
    )
    args = parser.parse_args(argv)

    if args.days < 1 or args.runs_per_day < 1:
        parser.error("--days and --runs-per-day must both be >= 1")
    try:
        build_investigation_schedule(args.runs_per_day)
    except ValueError as exc:
        parser.error(f"--runs-per-day: {exc}")
    if args.source_dir and not pathlib.Path(args.source_dir).is_dir():
        parser.error(f"--source-dir is not a directory: {args.source_dir}")
    for name, rate in (
        ("--failure-rate", args.failure_rate),
        ("--drop-rate", args.drop_rate),
        ("--verified-rate", args.verified_rate),
        ("--root-cause-rate", args.root_cause_rate),
    ):
        if rate is not None and not 0 <= rate <= 1:
            parser.error(f"{name} must be between 0 and 1")

    anchor = (
        dt.datetime.fromisoformat(args.anchor).astimezone(dt.UTC)
        if args.anchor
        else dt.datetime.now(tz=dt.UTC)
    )
    scenario = Scenario(
        days=args.days,
        runs_per_day=args.runs_per_day,
        seed=args.seed,
        anchor=anchor,
        incident_days_ago=args.incident_days_ago,
        failure_rate=args.failure_rate,
        verified_rate=args.verified_rate,
        root_cause_rate=args.root_cause_rate,
        drop_rate=args.drop_rate,
        source_published=not args.no_source,
        source_dir=args.source_dir,
        no_telemetry=args.no_telemetry,
    )
    dataset = build_dataset(scenario, load_mock_config(args.agent))
    states = add_ui_states(dataset) if args.ui_states else {}

    out = pathlib.Path(args.out)
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(
        json.dumps(
            dataset,
            separators=(",", ":") if args.compact else None,
            indent=None if args.compact else 1,
        ),
        encoding="utf-8",
    )

    totals = _sum_counters(dataset["runs"])
    print(
        f"Wrote {out} ({out.stat().st_size / 1024:.0f} KiB)\n"
        f"  {len(dataset['runs'])} investigations over {args.days} day(s), "
        f"{args.runs_per_day}/day\n"
        f"  {totals['trajectories_scanned']:,} traces scanned, "
        f"{totals['trajectories_evaluated']:,} evaluated, "
        f"{totals['trajectories_eval_failed']:,} failed\n"
        f"  {len(dataset['insights'])} insights, "
        f"{len(dataset['occurrences'])} occurrences"
        f"{_render_diagnosed_note(dataset['occurrences'])}, "
        f"{len(dataset['root_causes'])} root causes\n"
        + "".join(
            f"  {key}: /investigations/{investigation_id}\n"
            for key, investigation_id in states.items()
        )
        + f"Serve it:  python tools/mock_aqa_server.py --dataset {out}",
        file=sys.stderr,
    )
    return 0


def _sum_counters(runs: list[dict[str, Any]]) -> dict[str, int]:
    """Sums counter values across runs matching `InvestigationStore.sum_counters`.

    Args:
        runs: List of serialized run dictionaries.

    Returns:
        Dictionary mapping counter field names to aggregate totals.
    """
    totals = dict.fromkeys(InvestigationCounters.model_fields, 0)
    for run in runs:
        for name, value in (run.get("counters") or {}).items():
            totals[name] = totals.get(name, 0) + int(value or 0)
    return totals


if __name__ == "__main__":
    raise SystemExit(main())
