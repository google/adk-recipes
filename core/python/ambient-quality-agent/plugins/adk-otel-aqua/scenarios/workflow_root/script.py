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

"""Workflow root: a business-trip request that pauses for budget approval.

Workflow graph::

    trip_request (root Workflow)
    START ─► parse_request ─► planner ─► booking ─► notify_traveler
             (function node,  (LLM node)  (nested    (function node)
              retried once)                Workflow)

    booking (nested Workflow)
    START ─► reserve_seats ─► write_confirmation
             (function node)  (LLM node)

Turns:

1. `parse_request` fails once and succeeds on its retry. `planner` calls
   `list_flight_options`, then the long-running `request_budget_approval`,
   and the invocation pauses.
2. The user answers the approval call, and the workflow resumes. `booking`
   runs, and `notify_traveler` confirms the trip.
3. A new user message starts a new invocation, and the workflow runs again
   from the start without a pause.
4. `reserve_seats` fails. It has no retry policy, so `booking` and the
   invocation end with its error.
"""

from __future__ import annotations

import itertools
from typing import Any

from adk_otel_recorder.scenario import (
    AgentModels,
    Scenario,
    ScenarioTurn,
    build_gemini_reply,
    build_gemini_usage,
)
from google.adk.agents import LlmAgent
from google.adk.tools.long_running_tool import LongRunningFunctionTool
from google.adk.workflow import START, RetryConfig, Workflow, node

ROOT_WORKFLOW = "trip_request"
BOOKING_WORKFLOW = "booking"
PLANNER_AGENT = "planner"
CONFIRMATION_AGENT = "write_confirmation"

# Each recording runs in a new process, so its first parse attempt fails.
_PARSE_ATTEMPT_NUMBERS = itertools.count(1)


@node(retry_config=RetryConfig(max_attempts=2, initial_delay=0, jitter=0))
def parse_request(node_input: str) -> dict[str, Any]:
    """Parses the user's trip request into structured fields.

    Args:
        node_input: The user message text.

    Returns:
        The origin, destination, date, travelers and budget of the trip.

    Raises:
        TimeoutError: On the first attempt, so the retry policy runs the
            node again.
    """
    if next(_PARSE_ATTEMPT_NUMBERS) == 1:
        raise TimeoutError("The trip parser timed out")
    return {
        "origin": "BER",
        "destination": "LIS",
        "date": "2027-03-13" if "13 March" in node_input else "2027-03-12",
        "travelers": 3 if "third traveler" in node_input else 2,
        "budget_eur": 900,
    }


def list_flight_options(origin: str, destination: str, date: str) -> dict:
    """Lists the direct flights between two airports on one day.

    Args:
        origin: The IATA code of the departure airport.
        destination: The IATA code of the arrival airport.
        date: The departure date, as YYYY-MM-DD.

    Returns:
        The flights, with departure time and price per seat.
    """
    return {
        "flights": [
            {"flight": "TP 535", "departs": "06:10", "price_eur": 380},
            {"flight": "LH 1166", "departs": "09:45", "price_eur": 455},
        ]
    }


def request_budget_approval(amount_eur: int, reason: str) -> dict:
    """Asks the travel manager to approve a trip budget.

    Args:
        amount_eur: The amount to approve, in euros.
        reason: What the money pays for.

    Returns:
        The pending status of the approval ticket; the manager answers later.
    """
    return {"status": "pending", "ticket": "APR-1182"}


@node
def reserve_seats(node_input: str) -> dict[str, Any]:
    """Reserves the seats of the approved itinerary.

    Args:
        node_input: The planner's itinerary text.

    Returns:
        The booking reference and the seat numbers.

    Raises:
        RuntimeError: The itinerary asks for three seats, and the flight has
            only two seats left.
    """
    if "three seats" in node_input:
        raise RuntimeError("TP 535 on 13 March 2027 has only two seats left")
    return {"booking_ref": "TP-7Q2K9", "seats": ["14A", "14B"]}


@node
def notify_traveler(node_input: str) -> dict[str, Any]:
    """Sends the booking confirmation to the traveler.

    Args:
        node_input: The confirmation text.

    Returns:
        Where the confirmation was sent. No model reads this output.
    """
    return {"sent_to": "maria.costa@example.com"}


def build_trip_request_workflow(models: AgentModels) -> Workflow:
    """Builds the trip request workflow and its nested booking workflow.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        The root workflow.
    """
    planner = LlmAgent(
        name=PLANNER_AGENT,
        description="Plans a business trip within its budget.",
        model=models.build_gemini_model(PLANNER_AGENT),
        instruction=(
            "Find a flight for the trip request, and ask for budget approval"
            " before you propose an itinerary."
        ),
        tools=[
            list_flight_options,
            LongRunningFunctionTool(request_budget_approval),
        ],
    )
    write_confirmation = LlmAgent(
        name=CONFIRMATION_AGENT,
        description="Writes the booking confirmation for the traveler.",
        model=models.build_gemini_model(CONFIRMATION_AGENT),
        instruction="Write a short booking confirmation for the traveler.",
    )
    booking = Workflow(
        name=BOOKING_WORKFLOW,
        edges=[(START, reserve_seats, write_confirmation)],
    )
    return Workflow(
        name=ROOT_WORKFLOW,
        edges=[(START, parse_request, planner, booking, notify_traveler)],
    )


SCENARIO = Scenario(
    name="workflow_root",
    build_root=build_trip_request_workflow,
    # The root workflow pauses at the long-running approval call, and resumes
    # in turn 2 only in a resumable app.
    resumable=True,
    user_turns=(
        # Turn 1: the parser fails once, so the turn's first error is its
        # timeout although the turn succeeds. The planner pauses for approval.
        ScenarioTurn.from_text(
            "Book a trip from Berlin to Lisbon on 12 March 2027 for two"
            " people, budget 900 EUR.",
            expected_error="The trip parser timed out",
        ),
        # Turn 2: the manager approves, and the workflow resumes.
        ScenarioTurn.from_function_response(
            "request_budget_approval",
            lambda args: {"status": "approved", "approver": "Dana Weiss"},
        ),
        # Turn 3: a new invocation, in which no model sees the user's text.
        ScenarioTurn.from_text("Move the trip to 13 March, same flight."),
        # Turn 4: the seat reservation fails, and nothing retries it.
        ScenarioTurn.from_text(
            "Add a third traveler to the trip on 13 March.",
            expected_error="has only two seats left",
        ),
    ),
    model_replies=(
        # Turn 1.
        build_gemini_reply(
            PLANNER_AGENT,
            [
                {
                    "functionCall": {
                        "name": "list_flight_options",
                        "args": {
                            "origin": "BER",
                            "destination": "LIS",
                            "date": "2027-03-12",
                        },
                    }
                }
            ],
            build_gemini_usage(286, 21),
            "planner-1",
        ),
        build_gemini_reply(
            PLANNER_AGENT,
            [
                {
                    "functionCall": {
                        "name": "request_budget_approval",
                        "args": {
                            "amount_eur": 760,
                            "reason": "Two seats on TP 535, BER to LIS.",
                        },
                    }
                }
            ],
            build_gemini_usage(352, 24),
            "planner-2",
        ),
        build_gemini_reply(
            PLANNER_AGENT,
            [
                {
                    "text": (
                        "I asked the travel manager to approve 760 EUR"
                        " (ticket APR-1182)."
                    )
                }
            ],
            build_gemini_usage(398, 18),
            "planner-3",
        ),
        # Turn 2.
        build_gemini_reply(
            PLANNER_AGENT,
            [
                {
                    "text": (
                        "Approved: two seats on TP 535, BER 06:10 to LIS,"
                        " 12 March 2027, 760 EUR."
                    )
                }
            ],
            build_gemini_usage(431, 26),
            "planner-4",
        ),
        build_gemini_reply(
            CONFIRMATION_AGENT,
            [
                {
                    "text": (
                        "Your trip is booked: TP 535 on 12 March 2027, seats"
                        " 14A and 14B, booking reference TP-7Q2K9."
                    )
                }
            ],
            build_gemini_usage(158, 27),
            "write-confirmation-1",
        ),
        # Turn 3.
        build_gemini_reply(
            PLANNER_AGENT,
            [
                {
                    "text": (
                        "TP 535 also flies on 13 March 2027 at 06:10 for 380"
                        " EUR a seat, within the approved 760 EUR."
                    )
                }
            ],
            build_gemini_usage(204, 29),
            "planner-5",
        ),
        build_gemini_reply(
            CONFIRMATION_AGENT,
            [
                {
                    "text": (
                        "Your trip is moved: TP 535 on 13 March 2027, seats"
                        " 14A and 14B, booking reference TP-7Q2K9."
                    )
                }
            ],
            build_gemini_usage(161, 27),
            "write-confirmation-2",
        ),
        # Turn 4.
        build_gemini_reply(
            PLANNER_AGENT,
            [
                {
                    "text": (
                        "Book three seats on TP 535, BER 06:10 to LIS, 13"
                        " March 2027."
                    )
                }
            ],
            build_gemini_usage(206, 17),
            "planner-6",
        ),
    ),
)
