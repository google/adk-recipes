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

"""Task sub-agent: a hotel front desk that delegates guest check-in.

A task sub-agent changes how ADK 2.12 routes turns: while the root has one,
every turn starts at the root. The scenario therefore has its own agent tree,
so the other scenarios keep the routing of deployments without task agents.

Agent tree::

    front_desk (root, Gemini, chat)
    └── sub_agents:
        └── check_in (task)

Turn 1 ends inside the task, when `check_in` asks the guest a question. In
turn 2 the guest answers, `check_in` calls `finish_task`, and the root
answers with the task result.
"""

from __future__ import annotations

from adk_otel_recorder.scenario import (
    AgentModels,
    Scenario,
    ScenarioTurn,
    build_gemini_reply,
    build_gemini_usage,
)
from google.adk.agents import LlmAgent

ROOT_AGENT = "front_desk"
TASK_AGENT = "check_in"


def build_front_desk_agent(models: AgentModels) -> LlmAgent:
    """Builds the front desk agent and its check-in task agent.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        The root agent.
    """
    return LlmAgent(
        name=ROOT_AGENT,
        description="The front desk of Hotel Miramar.",
        model=models.build_gemini_model(ROOT_AGENT),
        instruction=(
            "You are the front desk of Hotel Miramar. Answer briefly, and"
            " hand guest check-in to the check-in agent."
        ),
        sub_agents=[
            LlmAgent(
                name=TASK_AGENT,
                description="Checks a guest in.",
                model=models.build_gemini_model(TASK_AGENT),
                mode="task",
                instruction=(
                    "Ask for the guest's name and booking reference, then"
                    " finish the task."
                ),
            )
        ],
    )


SCENARIO = Scenario(
    name="task_sub_agent",
    build_root=build_front_desk_agent,
    user_turns=(
        # Turn 1: the root delegates to the task agent, which asks a question.
        ScenarioTurn.from_text("Hi, I'd like to check in, please."),
        # Turn 2: the task agent finishes, and the root answers.
        ScenarioTurn.from_text("Maria Costa, booking reference HM-4471."),
    ),
    model_replies=(
        # Turn 1.
        build_gemini_reply(
            ROOT_AGENT,
            [
                {
                    "functionCall": {
                        "name": TASK_AGENT,
                        "args": {"request": "Check in the guest at the desk."},
                    }
                }
            ],
            build_gemini_usage(212, 14),
            "front-desk-turn-1",
        ),
        build_gemini_reply(
            TASK_AGENT,
            [
                {
                    "text": (
                        "Welcome to Hotel Miramar. May I have your name and"
                        " booking reference?"
                    )
                }
            ],
            build_gemini_usage(164, 15),
            "check-in-turn-1",
        ),
        # Turn 2.
        build_gemini_reply(
            TASK_AGENT,
            [
                {
                    "functionCall": {
                        "name": "finish_task",
                        "args": {
                            "result": (
                                "Checked in Maria Costa, booking HM-4471,"
                                " room 304."
                            )
                        },
                    }
                }
            ],
            build_gemini_usage(196, 18),
            "check-in-turn-2",
        ),
        build_gemini_reply(
            ROOT_AGENT,
            [
                {
                    "text": (
                        "You are checked in, Ms Costa. Your room is 304;"
                        " breakfast is from 7 to 10."
                    )
                }
            ],
            build_gemini_usage(268, 19),
            "front-desk-turn-2",
        ),
    ),
)
