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

"""Gemini models whose HTTP layer replays the scripted replies of one agent.

The fake replaces only the HTTP request method of the client, below
`generate_content`. ADK and the GenAI instrumentation therefore run their real
code paths and record the same telemetry as for a real model call. Each agent
gets its own model and client, because the request does not name the agent
that sends it.

Wiring::

    ADK Gemini model of one agent
        │ client.aio.models.generate_content()   (instrumented)
        ▼
    google-genai request building and response parsing
        │ client._api_client.async_request()
        ▼
    answer_generate_content_request()
        │ AgentReplyQueues.take_next_reply(agent)
        ▼
    the agent's next scripted reply: a response body, or an exception
    that the request raises
"""

from __future__ import annotations

import functools
import json
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any

from google.adk.models.google_llm import Gemini
from google.genai import Client
from google.genai.types import HttpResponse

if TYPE_CHECKING:
    from adk_otel_recorder.scenario import AgentReplyQueues

_GENERATE_CONTENT_SUFFIX = ":generateContent"


async def answer_generate_content_request(
    replies: AgentReplyQueues,
    agent: str,
    http_method: str,
    path: str,
    request_dict: dict[str, object],
    http_options: Any = None,
) -> HttpResponse:
    """Replaces `BaseApiClient.async_request` of one agent's google-genai client.

    Args:
        replies: The scripted replies of every agent.
        agent: The name of the agent that owns the client.
        http_method: The HTTP method of the request.
        path: The request path, such as `models/NAME:generateContent`.
        request_dict: The request body; unused, since replies do not depend
            on it.
        http_options: Per-request HTTP options; unused.

    Returns:
        The agent's next scripted reply as an HTTP response.

    Raises:
        Exception: The agent's next scripted reply is an exception, such as a
            `google.genai.errors.APIError` or an `httpx.ConnectError`.
        RuntimeError: The request is not a `generateContent` call, or the
            agent has no reply left.
        TypeError: The agent's next scripted reply is not a Gemini response
            body or an exception.
    """
    del request_dict, http_options
    if http_method.lower() != "post" or not path.endswith(
        _GENERATE_CONTENT_SUFFIX
    ):
        raise RuntimeError(
            f"Unexpected Gemini request {http_method.upper()} {path}: the"
            " fake answers only generateContent calls"
        )
    reply = replies.take_next_reply(agent)
    if isinstance(reply, Exception):
        raise reply
    if not isinstance(reply, Mapping):
        raise TypeError(
            f"Agent {agent!r} has a Gemini model, but its next reply is a"
            f" {type(reply).__name__}"
        )
    return HttpResponse(headers={}, body=json.dumps(reply))


def build_scripted_gemini(
    model_name: str, agent: str, replies: AgentReplyQueues
) -> Gemini:
    """Builds an ADK Gemini model whose client replays one agent's replies.

    Args:
        model_name: The model name that requests and spans carry.
        agent: The name of the agent that uses the model.
        replies: The scripted replies of every agent.

    Returns:
        The model, to hand to the agent.
    """
    # The API key only satisfies client construction; no request leaves the
    # process.
    client = Client(api_key="fake-api-key")
    # No public hook sits below generate_content, and replacing the HTTP
    # method keeps the instrumented SDK methods above it intact.
    client._api_client.async_request = functools.partial(  # ty: ignore[invalid-assignment]
        answer_generate_content_request, replies, agent
    )
    if "client" in getattr(Gemini, "model_fields", {}):
        return Gemini(model=model_name, client=client)
    # ADK < 2.8 resolves `api_client` via `@cached_property` without a `client`
    # field; binding it in `__dict__` intercepts all client calls cleanly.
    model = Gemini(model=model_name)
    model.__dict__["api_client"] = client
    return model
