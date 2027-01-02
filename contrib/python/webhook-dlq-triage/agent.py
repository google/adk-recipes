# Copyright 2027 Google LLC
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

"""Read-only ADK recipe for triaging dead-letter queue webhook failures."""

import os
from typing import Literal

from google.adk.agents import LlmAgent
from pydantic import BaseModel, Field

TriageAction = Literal[
    "RETRY_BACKOFF",
    "ROTATE_AUTH_OR_ESCALATE",
    "QUARANTINE_SCHEMA_MISMATCH",
    "DROP_DUPLICATE",
]


class TriageProposal(BaseModel):
    """Structured propose-only recommendation for a single DLQ event."""

    event_id: str = Field(description="Unique webhook delivery identifier.")
    action: TriageAction = Field(description="Recommended non-mutating action.")
    confidence: float = Field(ge=0.0, le=1.0)
    rationale: str = Field(description="Short evidence-based explanation.")


def classify_dlq_gate(
    status_code: int,
    retry_count: int,
    schema_valid: bool,
    is_duplicate: bool,
    max_retries: int = 5,
) -> TriageAction:
    """Deterministic pre-check before asking the LLM to summarize."""
    if is_duplicate:
        return "DROP_DUPLICATE"
    if not schema_valid:
        return "QUARANTINE_SCHEMA_MISMATCH"
    if status_code in (401, 403):
        return "ROTATE_AUTH_OR_ESCALATE"
    if status_code in (429, 502, 503, 504) and retry_count < max_retries:
        return "RETRY_BACKOFF"
    return "ROTATE_AUTH_OR_ESCALATE"


root_agent = LlmAgent(
    name="webhook_dlq_triage_agent",
    model=os.getenv("MODEL_NAME") or "gemini-3.5-flash",
    description=(
        "Investigates webhook dead-letter queue failures and returns a "
        "propose-only TriageProposal without mutating live queues."
    ),
    instruction=(
        "Always call classify_dlq_gate first using the event metadata. "
        "Never claim to replay, delete, or modify any live queue. "
        "Return a concise TriageProposal matching the deterministic gate result."
    ),
    tools=[classify_dlq_gate],
    output_schema=TriageProposal,
)
