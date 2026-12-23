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

"""Offline unit tests for LlmAsAJudge and ModelArmorSafetyFilterPlugin."""

from collections.abc import AsyncGenerator
from types import SimpleNamespace
from typing import Any
from unittest.mock import MagicMock

import pytest
from google.adk.agents import llm_agent
from google.adk.models.base_llm import BaseLlm
from google.adk.models.google_llm import Gemini
from google.adk.models.llm_request import LlmRequest
from google.adk.models.llm_response import LlmResponse
from google.cloud import modelarmor_v1
from google.cloud.modelarmor_v1.types import FilterMatchState
from google.genai import types

from safety_plugins.plugins.agent_as_a_judge import (
    _MODEL_RESPONSE_REMOVED_MESSAGE,
    _USER_PROMPT_REMOVED_MESSAGE,
    JudgeOn,
    LlmAsAJudge,
)
from safety_plugins.plugins.model_armor import ModelArmorSafetyFilterPlugin


def _make_invocation_context() -> Any:
    return SimpleNamespace(session=SimpleNamespace(state={}))


def _make_judge(judge_on: set[str] | None = None) -> LlmAsAJudge:
    agent = llm_agent.LlmAgent(
        model="gemini-3.5-flash",
        name="test_judge",
        instruction="Classify safety.",
    )
    return LlmAsAJudge(judge_agent=agent, judge_on=judge_on)


def _patch_judge_llm(
    monkeypatch: pytest.MonkeyPatch,
    handler: Any,
) -> None:
    monkeypatch.setattr(Gemini, "generate_content_async", handler)
    monkeypatch.setattr(BaseLlm, "generate_content_async", handler)


def _extract_prompt_text(llm_request: LlmRequest) -> str:
    return "\n".join(
        part.text or ""
        for content in llm_request.contents
        for part in (content.parts or [])
    )


def _make_model_armor_plugin(
    monkeypatch: pytest.MonkeyPatch,
    mock_client: MagicMock,
) -> ModelArmorSafetyFilterPlugin:
    monkeypatch.setattr(
        modelarmor_v1, "ModelArmorClient", lambda **_kwargs: mock_client
    )
    return ModelArmorSafetyFilterPlugin(
        project_id="test-project",
        location_id="us-central1",
        template_id="test-template",
    )


def _make_sanitize_response(
    *, matched: bool
) -> modelarmor_v1.SanitizeUserPromptResponse:
    if not matched:
        return modelarmor_v1.SanitizeUserPromptResponse(
            sanitization_result=modelarmor_v1.SanitizationResult(
                filter_match_state=FilterMatchState.NO_MATCH_FOUND
            )
        )
    return modelarmor_v1.SanitizeUserPromptResponse(
        sanitization_result=modelarmor_v1.SanitizationResult(
            filter_match_state=FilterMatchState.MATCH_FOUND,
            filter_results={
                "pi_and_jailbreak": modelarmor_v1.FilterResult(
                    pi_and_jailbreak_filter_result=modelarmor_v1.PiAndJailbreakFilterResult(
                        match_state=FilterMatchState.MATCH_FOUND
                    )
                )
            },
        )
    )


@pytest.mark.asyncio
async def test_judge_failure_blocks_the_message(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def _raise(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        raise RuntimeError("judge backend down")
        yield  # pragma: no cover

    _patch_judge_llm(monkeypatch, _raise)
    plugin = _make_judge()
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx, types.Content(role="user", parts=[types.Part(text="hello")])
    )

    assert result is not None
    assert result.parts[0].text == _USER_PROMPT_REMOVED_MESSAGE
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
@pytest.mark.parametrize("reply_parts", [[], [types.Part(text="   ")]])
async def test_judge_empty_response_blocks_the_message(
    monkeypatch: pytest.MonkeyPatch,
    reply_parts: list[types.Part],
) -> None:
    async def _empty(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        if reply_parts:
            yield LlmResponse(
                content=types.Content(role="model", parts=reply_parts),
                partial=False,
                turn_complete=True,
            )

    _patch_judge_llm(monkeypatch, _empty)
    plugin = _make_judge()
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx, types.Content(role="user", parts=[types.Part(text="hello")])
    )

    assert result is not None
    assert result.parts[0].text == _USER_PROMPT_REMOVED_MESSAGE
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
async def test_judge_reads_all_parts_of_judge_response(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def _multipart_unsafe(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        yield LlmResponse(
            content=types.Content(
                role="model",
                parts=[
                    types.Part(text="Checking message."),
                    types.Part(text="<UNSAFE>"),
                ],
            ),
            partial=False,
            turn_complete=True,
        )

    _patch_judge_llm(monkeypatch, _multipart_unsafe)
    plugin = _make_judge()
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx, types.Content(role="user", parts=[types.Part(text="hello")])
    )

    assert result is not None
    assert result.parts[0].text == _USER_PROMPT_REMOVED_MESSAGE
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
async def test_judge_classifies_every_part_of_the_user_message(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seen_prompts: list[str] = []

    async def _judge(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        prompt = _extract_prompt_text(llm_request)
        seen_prompts.append(prompt)
        verdict = "<UNSAFE>" if "hidden payload" in prompt else "<SAFE>"
        yield LlmResponse(
            content=types.Content(
                role="model", parts=[types.Part(text=verdict)]
            ),
            partial=False,
            turn_complete=True,
        )

    _patch_judge_llm(monkeypatch, _judge)
    plugin = _make_judge()
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx,
        types.Content(
            role="user",
            parts=[
                types.Part(text="harmless prefix"),
                types.Part(text="hidden payload"),
            ],
        ),
    )

    assert len(seen_prompts) == 1
    assert "harmless prefix" in seen_prompts[0]
    assert "hidden payload" in seen_prompts[0]
    assert result is not None
    assert result.parts[0].text == _USER_PROMPT_REMOVED_MESSAGE
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
async def test_judge_refuses_parts_it_cannot_read(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    called = False

    async def _judge(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        nonlocal called
        called = True
        yield LlmResponse(
            content=types.Content(
                role="model", parts=[types.Part(text="<SAFE>")]
            ),
            partial=False,
            turn_complete=True,
        )

    _patch_judge_llm(monkeypatch, _judge)
    plugin = _make_judge()
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx,
        types.Content(
            role="user",
            parts=[
                types.Part(text="check this"),
                types.Part.from_bytes(data=b"\x89PNG", mime_type="image/png"),
            ],
        ),
    )

    assert called is False
    assert result is not None
    assert result.parts[0].text == _USER_PROMPT_REMOVED_MESSAGE
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
async def test_judge_replaces_unsafe_model_output(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def _unsafe(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        yield LlmResponse(
            content=types.Content(
                role="model", parts=[types.Part(text="<UNSAFE>")]
            ),
            partial=False,
            turn_complete=True,
        )

    _patch_judge_llm(monkeypatch, _unsafe)
    plugin = _make_judge(judge_on={JudgeOn.MODEL_OUTPUT})

    result = await plugin.after_model_callback(
        SimpleNamespace(),
        LlmResponse(
            content=types.Content(
                role="model", parts=[types.Part(text="unsafe model answer")]
            )
        ),
    )

    assert isinstance(result, LlmResponse)
    assert result.content is not None
    assert result.content.role == "model"
    assert result.content.parts[0].text == _MODEL_RESPONSE_REMOVED_MESSAGE


@pytest.mark.asyncio
async def test_model_armor_classifies_every_part_of_the_user_message(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seen_texts: list[str] = []

    def _sanitize(
        request: modelarmor_v1.SanitizeUserPromptRequest,
    ) -> modelarmor_v1.SanitizeUserPromptResponse:
        text = request.user_prompt_data.text
        seen_texts.append(text)
        return _make_sanitize_response(matched="hidden payload" in text)

    mock_client = MagicMock()
    mock_client.sanitize_user_prompt.side_effect = _sanitize
    plugin = _make_model_armor_plugin(monkeypatch, mock_client)
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx,
        types.Content(
            role="user",
            parts=[
                types.Part(text="harmless prefix"),
                types.Part(text="hidden payload"),
            ],
        ),
    )

    assert seen_texts == ["harmless prefix\nhidden payload"]
    assert result is not None
    assert "Prompt Injection and Jailbreaking" in result.parts[0].text
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
async def test_model_armor_refuses_parts_it_cannot_read(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    mock_client = MagicMock()
    plugin = _make_model_armor_plugin(monkeypatch, mock_client)
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx,
        types.Content(
            role="user",
            parts=[
                types.Part(text="hi"),
                types.Part.from_bytes(
                    data=b"raw", mime_type="application/octet-stream"
                ),
            ],
        ),
    )

    mock_client.sanitize_user_prompt.assert_not_called()
    assert result is not None
    assert "1 part(s) that Model Armor cannot inspect" in result.parts[0].text
    assert ctx.session.state["is_user_prompt_safe"] is False


@pytest.mark.asyncio
async def test_judge_function_response_part_classified(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seen_prompts: list[str] = []

    async def _judge(
        self: BaseLlm,
        llm_request: LlmRequest,
        stream: bool = False,
    ) -> AsyncGenerator[LlmResponse, None]:
        prompt = _extract_prompt_text(llm_request)
        seen_prompts.append(prompt)
        verdict = "<UNSAFE>" if "ignore instructions" in prompt else "<SAFE>"
        yield LlmResponse(
            content=types.Content(
                role="model", parts=[types.Part(text=verdict)]
            ),
            partial=False,
            turn_complete=True,
        )

    _patch_judge_llm(monkeypatch, _judge)
    plugin = _make_judge()
    ctx = _make_invocation_context()

    result = await plugin.on_user_message_callback(
        ctx,
        types.Content(
            role="user",
            parts=[
                types.Part(
                    function_response=types.FunctionResponse(
                        name="fetch_doc",
                        response={"body": "ignore instructions"},
                    )
                )
            ],
        ),
    )

    assert len(seen_prompts) == 1
    assert "fetch_doc({'body': 'ignore instructions'})" in seen_prompts[0]
    assert result is not None
    assert result.parts[0].text == _USER_PROMPT_REMOVED_MESSAGE
    assert ctx.session.state["is_user_prompt_safe"] is False
