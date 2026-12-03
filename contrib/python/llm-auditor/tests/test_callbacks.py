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
"""Unit tests for critic and reviser ADK 2.x after_model_callback handlers."""

from google.adk.models import LlmResponse
from google.genai import types

from app.sub_agents.critic.agent import _render_reference
from app.sub_agents.reviser.agent import _remove_end_of_edit_mark


def test_render_reference_appends_grounding_links() -> None:
    """Critic callback appends web and retrieved-context grounding references."""
    response = LlmResponse(
        content=types.Content(parts=[types.Part(text="Claim 1 is accurate.")]),
        grounding_metadata=types.GroundingMetadata(
            grounding_chunks=[
                types.GroundingChunk(
                    web=types.GroundingChunkWeb(
                        title="NASA", uri="https://nasa.gov"
                    )
                ),
                types.GroundingChunk(
                    retrieved_context=types.GroundingChunkRetrievedContext(
                        title="Reference Doc",
                        uri="https://example.com/doc",
                        text="Relevant snippet",
                    )
                ),
            ]
        ),
    )

    result = _render_reference(None, response)  # type: ignore[arg-type]

    assert result.content is not None
    assert result.content.parts is not None
    assert len(result.content.parts) == 1
    text = result.content.parts[0].text
    assert text is not None
    assert "Claim 1 is accurate." in text
    assert "* [NASA](https://nasa.gov)\n" in text
    assert (
        "* [Reference Doc](https://example.com/doc): Relevant snippet\n" in text
    )


def test_render_reference_without_grounding_metadata() -> None:
    """Critic callback is a no-op when grounding metadata is absent."""
    response = LlmResponse(
        content=types.Content(parts=[types.Part(text="No grounding here.")])
    )

    result = _render_reference(None, response)  # type: ignore[arg-type]

    assert result.content is not None
    assert result.content.parts is not None
    assert len(result.content.parts) == 1
    assert result.content.parts[0].text == "No grounding here."


def test_remove_end_of_edit_mark_strips_marker_and_trailing_parts() -> None:
    """Reviser callback strips the end-of-edit marker and handles non-text parts."""
    response = LlmResponse(
        content=types.Content(
            parts=[
                types.Part(
                    function_call=types.FunctionCall(name="noop", args={})
                ),
                types.Part(
                    text="Revised answer.\n---END-OF-EDIT---\nTrailing text"
                ),
                types.Part(text="Extra part to drop"),
            ]
        )
    )

    result = _remove_end_of_edit_mark(None, response)  # type: ignore[arg-type]

    assert result.content is not None
    assert result.content.parts is not None
    assert len(result.content.parts) == 2
    assert result.content.parts[1].text == "Revised answer.\n"
