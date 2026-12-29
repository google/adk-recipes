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

"""Task agent root: an expense filer that ends its run with `finish_task`.

A root `LlmAgent` with `mode="task"` runs through the node runner without the
legacy sub-agent picker, in both ADK versions. No other scenario has a
task-mode root, so this is the only root that ends its run with
`finish_task`. ADK puts the `finish_task` result on the final event's
`output`, which telemetry does not record. The task result is therefore
recorded only as the `result` argument of the `finish_task` call, and no model
call follows that call.

Agent tree::

    expense_filer (root, Gemini, task)
    └── tools: file_expense, finish_task

The scenario has one turn. `expense_filer` files the claim with
`file_expense`, then calls `finish_task` with the result.
"""

from __future__ import annotations

from typing import Any

from adk_otel_recorder.scenario import (
    AgentModels,
    Scenario,
    ScenarioTurn,
    build_gemini_reply,
    build_gemini_usage,
)
from google.adk.agents import LlmAgent

ROOT_AGENT = "expense_filer"


def file_expense(
    amount: float, currency: str, date: str, purpose: str
) -> dict[str, Any]:
    """Files one expense claim.

    Args:
        amount: The amount, in `currency`.
        currency: The ISO currency code.
        date: The date of the expense, as YYYY-MM-DD.
        purpose: Why the expense was made.

    Returns:
        The id and the status of the filed claim.
    """
    return {"expense_id": "EXP-1093", "status": "submitted"}


def build_expense_filer_agent(models: AgentModels) -> LlmAgent:
    """Builds the expense filer, a task agent that is the root.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        The root agent.
    """
    return LlmAgent(
        name=ROOT_AGENT,
        description="Files expense claims.",
        model=models.build_gemini_model(ROOT_AGENT),
        mode="task",
        instruction="File the user's expense claim, then finish the task.",
        tools=[file_expense],
    )


SCENARIO = Scenario(
    name="task_agent_root",
    build_root=build_expense_filer_agent,
    user_turns=(
        ScenarioTurn.from_text(
            "File my taxi receipt: 42 EUR on 3 March, for a client visit."
        ),
    ),
    model_replies=(
        build_gemini_reply(
            ROOT_AGENT,
            [
                {
                    "functionCall": {
                        "name": "file_expense",
                        "args": {
                            "amount": 42,
                            "currency": "EUR",
                            "date": "2026-03-03",
                            "purpose": "Taxi to a client visit",
                        },
                    }
                }
            ],
            build_gemini_usage(301, 31),
            "expense-filer-call-1",
        ),
        build_gemini_reply(
            ROOT_AGENT,
            [
                {
                    "functionCall": {
                        "name": "finish_task",
                        "args": {
                            "result": (
                                "Filed expense EXP-1093: 42 EUR taxi on 3"
                                " March."
                            )
                        },
                    }
                }
            ],
            build_gemini_usage(352, 22),
            "expense-filer-call-2",
        ),
    ),
)
