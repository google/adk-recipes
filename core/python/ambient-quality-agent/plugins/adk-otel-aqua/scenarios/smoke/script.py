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

"""Smoke scenario: one user turn, one tool call, one final answer."""

from __future__ import annotations

from adk_otel_recorder.scenario import (
    AgentModels,
    Scenario,
    ScenarioTurn,
    build_gemini_reply,
    build_gemini_usage,
)
from google.adk.agents import LlmAgent

AGENT_NAME = "weather_agent"


def get_weather(city: str) -> dict:
    """Returns the current weather for a city.

    Args:
        city: The city name.

    Returns:
        The city and its weather.
    """
    return {"city": city, "weather": "sunny", "temperature_celsius": 21}


def build_weather_agent(models: AgentModels) -> LlmAgent:
    """Builds the weather agent.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        A single agent with the `get_weather` tool.
    """
    return LlmAgent(
        name=AGENT_NAME,
        description="Answers questions about the weather.",
        model=models.build_gemini_model(AGENT_NAME),
        instruction="Answer weather questions with the get_weather tool.",
        tools=[get_weather],
    )


SCENARIO = Scenario(
    name="smoke",
    build_root=build_weather_agent,
    user_turns=(ScenarioTurn.from_text("What is the weather in Paris?"),),
    model_replies=(
        build_gemini_reply(
            AGENT_NAME,
            # The Gemini API sends function calls without an id; ADK assigns
            # one.
            [
                {
                    "functionCall": {
                        "name": "get_weather",
                        "args": {"city": "Paris"},
                    }
                }
            ],
            build_gemini_usage(52, 6),
            "smoke-response-1",
        ),
        build_gemini_reply(
            AGENT_NAME,
            [{"text": "It is sunny in Paris, at 21 °C."}],
            build_gemini_usage(
                75, 12, thoughtsTokenCount=8, cachedContentTokenCount=32
            ),
            "smoke-response-2",
        ),
    ),
)
