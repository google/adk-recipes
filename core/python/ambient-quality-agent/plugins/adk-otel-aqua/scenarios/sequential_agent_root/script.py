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

"""Sequential agent root: a trip brief that two agents write in turn.

A root that is a `BaseAgent` but not an `LlmAgent` runs through the runner's
agent path (`_run_with_trace`), not the node runner (`_run_node_async`) that
`LlmAgent` and `Workflow` roots use. The scenario covers that path, which no
other scenario reaches: the other scenarios use `LlmAgent` or `Workflow`
roots, and the `SequentialAgent` of scenario A runs below an `LlmAgent` root.

Agent tree::

    trip_brief (root, SequentialAgent)
    └── sub_agents:
        ├── drafter (Gemini, chat)
        └── editor (Gemini, chat)

The scenario has one turn. `drafter` writes the brief, and `editor` shortens
it.
"""

from __future__ import annotations

from adk_otel_recorder.scenario import (
    AgentModels,
    Scenario,
    ScenarioTurn,
    build_gemini_reply,
    build_gemini_usage,
)
from google.adk.agents import (
    BaseAgent,
    LlmAgent,
    SequentialAgent,  # ty: ignore[deprecated]
)

ROOT_AGENT = "trip_brief"
DRAFTER_AGENT = "drafter"
EDITOR_AGENT = "editor"


def build_trip_brief_pipeline(models: AgentModels) -> BaseAgent:
    """Builds the trip brief pipeline of a drafter and an editor.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        The root agent.
    """
    return SequentialAgent(  # ty: ignore[deprecated]
        name=ROOT_AGENT,
        description="Writes a short trip brief.",
        sub_agents=[
            LlmAgent(
                name=DRAFTER_AGENT,
                description="Drafts the trip brief.",
                model=models.build_gemini_model(DRAFTER_AGENT),
                instruction=(
                    "Draft a two-line trip brief for the user's request."
                ),
            ),
            LlmAgent(
                name=EDITOR_AGENT,
                description="Edits the trip brief.",
                model=models.build_gemini_model(EDITOR_AGENT),
                instruction="Shorten the draft trip brief and fix its style.",
            ),
        ],
    )


SCENARIO = Scenario(
    name="sequential_agent_root",
    build_root=build_trip_brief_pipeline,
    user_turns=(
        ScenarioTurn.from_text("Brief me on a two-day trip to Lisbon in May."),
    ),
    model_replies=(
        build_gemini_reply(
            DRAFTER_AGENT,
            [
                {
                    "text": (
                        "Day 1: Alfama and the castle. Day 2: Belem and the"
                        " river front; May is warm and dry."
                    )
                }
            ],
            build_gemini_usage(58, 24),
            "drafter-turn-1",
        ),
        build_gemini_reply(
            EDITOR_AGENT,
            [
                {
                    "text": (
                        "Day 1: Alfama, castle. Day 2: Belem, river. May:"
                        " warm, dry."
                    )
                }
            ],
            build_gemini_usage(97, 19),
            "editor-turn-1",
        ),
    ),
)
