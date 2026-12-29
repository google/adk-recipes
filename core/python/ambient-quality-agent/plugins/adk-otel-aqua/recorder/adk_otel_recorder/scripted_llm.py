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

"""Scripted models of the scenario agents, Gemini and non-Gemini.

A scripted non-Gemini model stands in for a model that ADK reaches through a
wrapper such as its Anthropic or LiteLLM model: ADK's telemetry derives the
provider name from the model id, so the id alone selects the provider that the
spans report.

Wiring::

    Scenario.build_root(ScriptedAgentModels)
        ├── build_gemini_model(agent)
        │       ──► fake_gemini.build_scripted_gemini()
        └── build_non_gemini_model(agent, model id)
                ──► ScriptedLlm.generate_content_async()
                        │ AgentReplyQueues.take_next_reply(agent)
                        ▼
                    the agent's next scripted LlmResponse
"""

from __future__ import annotations

import dataclasses
from collections.abc import AsyncGenerator

from google.adk.models import BaseLlm, LlmRequest, LlmResponse

from adk_otel_recorder.fake_gemini import build_scripted_gemini
from adk_otel_recorder.scenario import AgentReplyQueues


class ScriptedLlm(BaseLlm):
    """A non-Gemini model that yields one agent's scripted replies.

    Attributes:
        agent: The name of the agent that uses the model.
        replies: The scripted replies of every agent.
    """

    agent: str
    replies: AgentReplyQueues

    async def generate_content_async(
        self, llm_request: LlmRequest, stream: bool = False
    ) -> AsyncGenerator[LlmResponse, None]:
        """Yields the agent's next scripted reply.

        Args:
            llm_request: The request; unused, since replies do not depend on
                it.
            stream: Whether ADK asked for a stream; unused.

        Yields:
            The agent's next scripted response.

        Raises:
            RuntimeError: The agent has no reply left.
            TypeError: The agent's next reply is not an `LlmResponse`.
        """
        del llm_request, stream
        reply = self.replies.take_next_reply(self.agent)
        if not isinstance(reply, LlmResponse):
            raise TypeError(
                f"Agent {self.agent!r} has a scripted non-Gemini model, but"
                f" its next reply is a {type(reply).__name__}"
            )
        yield reply


@dataclasses.dataclass(frozen=True)
class ScriptedAgentModels:
    """Builds the scripted models of a scenario's agents.

    Attributes:
        gemini_model_name: The model name of every Gemini model.
        replies: The scripted replies of every agent.
    """

    gemini_model_name: str
    replies: AgentReplyQueues

    def build_gemini_model(self, agent: str) -> BaseLlm:
        """Builds a Gemini model whose HTTP layer replays the agent's replies.

        Args:
            agent: The name of the agent that uses the model.

        Returns:
            The model.
        """
        return build_scripted_gemini(
            self.gemini_model_name, agent, self.replies
        )

    def build_non_gemini_model(self, agent: str, model_id: str) -> BaseLlm:
        """Builds a non-Gemini model that yields the agent's replies.

        Args:
            agent: The name of the agent that uses the model.
            model_id: The model id that requests and spans carry.

        Returns:
            The model.
        """
        return ScriptedLlm(model=model_id, agent=agent, replies=self.replies)
