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

"""Unit tests for the session reviewer's `ask_about_file` tool.

Runs the tool over a real `TrajectoryFileStore` on the GCS store with an
in-memory GCS client, and a fake Gemini client that records each request.
"""

from __future__ import annotations

import asyncio
import datetime as dt
import hashlib
import logging
from collections.abc import Callable, Mapping
from typing import Any

import pytest
from ambient_quality_agent.core.labels import build_request_labels
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    TrajectoryFileStore,
)
from ambient_quality_agent.tools.objects.gcs_store import GcsObjectStore
from ambient_quality_agent.tools.review.agentic_reviewer.tools import (
    attachment,
)
from ambient_quality_agent.tools.review.agentic_reviewer.tools.attachment import (
    ATTACHMENT_MAX_OUTPUT_TOKENS,
    ATTACHMENT_SYSTEM_INSTRUCTION,
    ATTACHMENT_TOOL,
    MAX_ATTACHMENT_CALLS,
    MAX_QUESTION_CHARS,
    AttachmentTool,
)
from google.adk.models import anthropic_llm
from google.genai import errors, types

from tests.conftest import FakeGcsClient

_AGENT_KEY = "acme-prod__support"
_BUCKET = "jobs-bucket"
_PNG = b"\x89PNG\r\n\x1a\n" + bytes(range(40))
_TRAJECTORY_ID = "session-7"
_QUESTION = "What does the screenshot show?"
_DIGEST = hashlib.sha256(_PNG).hexdigest()
_PNG_LINK = (
    f"gs://{_BUCKET}/aqa-trajectory-files/{_AGENT_KEY}/2026-11-10/{_DIGEST}"
)


class _FakeModels:
    """`client.aio.models` stand-in that records each request.

    Attributes:
        requests: Keyword arguments of each `generate_content` call.
        reply: What the next call returns, or an exception it raises, or a
            callable that builds either or a coroutine that returns the
            response.
        active: Calls awaiting a coroutine reply now.
        max_active: The most calls that awaited a coroutine reply at once.
    """

    def __init__(self) -> None:
        self.requests: list[dict[str, Any]] = []
        self.reply: Any = _build_response("an answer")
        self.active = 0
        self.max_active = 0

    async def generate_content(self, **kwargs: Any) -> Any:
        self.requests.append(kwargs)
        reply = self.reply() if callable(self.reply) else self.reply
        if isinstance(reply, BaseException):
            raise reply
        if asyncio.iscoroutine(reply):
            self.active += 1
            self.max_active = max(self.max_active, self.active)
            try:
                return await reply
            finally:
                self.active -= 1
        return reply


class _FakeAio:
    def __init__(self, models: _FakeModels) -> None:
        self.models = models


class _FakeClient:
    def __init__(self) -> None:
        self.models = _FakeModels()
        self.aio = _FakeAio(self.models)


def _build_response(
    text: str | None,
    *,
    finish_reason: types.FinishReason = types.FinishReason.STOP,
    block_reason: types.BlockedReason | None = None,
) -> types.GenerateContentResponse:
    """Build a model response with one candidate, or none when blocked.

    Args:
        text: Answer text; None produces a candidate with no parts.
        finish_reason: Candidate finish reason.
        block_reason: Prompt block reason; when set, omits candidates.

    Returns:
        Configured `GenerateContentResponse`.
    """
    if block_reason is not None:
        return types.GenerateContentResponse(
            prompt_feedback=types.GenerateContentResponsePromptFeedback(
                block_reason=block_reason
            )
        )
    parts = [types.Part(text=text)] if text is not None else None
    return types.GenerateContentResponse(
        candidates=[
            types.Candidate(
                content=types.Content(role="model", parts=parts),
                finish_reason=finish_reason,
            )
        ]
    )


@pytest.fixture
def gcs() -> FakeGcsClient:
    return FakeGcsClient()


@pytest.fixture
def file_store(gcs: FakeGcsClient) -> TrajectoryFileStore:
    objects = GcsObjectStore(_BUCKET, client_factory=lambda: gcs)
    return TrajectoryFileStore(
        objects, _AGENT_KEY, today=lambda: dt.date(2026, 11, 10)
    )


@pytest.fixture
def client() -> _FakeClient:
    return _FakeClient()


@pytest.fixture
def png_link(file_store: TrajectoryFileStore) -> str:
    link = file_store.store_file(_PNG, _DIGEST)
    assert link == _PNG_LINK
    return link


@pytest.fixture
def build_tool(
    file_store: TrajectoryFileStore, client: _FakeClient, png_link: str
) -> Callable[..., AttachmentTool]:
    """Build a tool for a session whose only file is the stored PNG.

    Args:
        file_store: The trajectory file store.
        client: The fake Gemini client.
        png_link: The stored PNG's link.

    Returns:
        A builder that takes the session's ``file_uri`` to MIME type map; it
        defaults to the stored PNG as ``image/png``.
    """

    def build(files: Mapping[str, str | None] | None = None) -> AttachmentTool:
        return AttachmentTool(
            {png_link: "image/png"} if files is None else files,
            file_store=file_store,
            client=client,  # type: ignore[arg-type]
            model="attachment-model",
            trajectory_id=_TRAJECTORY_ID,
        )

    return build


def _ask(
    tool: AttachmentTool,
    question: Any = _QUESTION,
    file_uri: Any = _PNG_LINK,
) -> dict[str, str]:
    return asyncio.run(
        tool.run_async(
            args={"file_uri": file_uri, "question": question},
            tool_context=None,  # type: ignore[arg-type]
        )
    )


def _build_link(path: str, bucket: str = _BUCKET) -> str:
    return f"gs://{bucket}/{path}"


def test_the_declaration_names_both_required_parameters(
    build_tool: Callable[..., AttachmentTool],
) -> None:
    declaration = build_tool()._get_declaration()

    assert declaration.name == ATTACHMENT_TOOL == "ask_about_file"
    assert declaration.parameters is not None
    assert declaration.parameters.required == ["file_uri", "question"]
    assert declaration.parameters.properties is not None
    assert set(declaration.parameters.properties) == {"file_uri", "question"}
    assert declaration.description is not None
    assert declaration.description.startswith(
        "Read one stored file of the session"
    )


def test_an_answer_returns_the_result_and_the_request_carries_the_file(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    with caplog.at_level(logging.DEBUG, logger=attachment.__name__):
        reply = _ask(build_tool())

    assert reply == {"result": "an answer"}
    [request] = client.models.requests
    assert request["model"] == "attachment-model"
    file_part, question = request["contents"]
    assert file_part.inline_data.data == _PNG
    assert file_part.inline_data.mime_type == "image/png"
    assert question == _QUESTION
    config = request["config"]
    assert config.system_instruction == ATTACHMENT_SYSTEM_INSTRUCTION
    assert config.thinking_config.thinking_level == types.ThinkingLevel.LOW
    assert config.max_output_tokens == ATTACHMENT_MAX_OUTPUT_TOKENS
    assert config.labels == build_request_labels()
    assert _PNG_LINK not in caplog.text


def test_an_answer_cut_at_the_token_limit_carries_a_note(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = _build_response(
        "partial", finish_reason=types.FinishReason.MAX_TOKENS
    )

    reply = _ask(build_tool())

    assert reply == {
        "result": "partial\n[the answer was cut at the output token limit]"
    }


@pytest.mark.parametrize(
    "file_uri",
    [
        pytest.param(_build_link("tasks/x"), id="other-object"),
        pytest.param(
            _build_link(
                f"aqa-trajectory-files/other-agent/2026-11-10/{_DIGEST}"
            ),
            id="other-agent",
        ),
    ],
)
def test_a_session_link_outside_the_agents_files_is_refused_without_a_read(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    gcs: FakeGcsClient,
    file_uri: str,
    caplog: pytest.LogCaptureFixture,
) -> None:
    # The decoy objects exist, so only the link check keeps them unread.
    gcs.contents[(_BUCKET, "tasks/x")] = b"chat transcript"
    gcs.contents[
        (_BUCKET, f"aqa-trajectory-files/other-agent/2026-11-10/{_DIGEST}")
    ] = _PNG
    tool = build_tool({file_uri: "image/png"})

    with caplog.at_level(logging.DEBUG, logger=attachment.__name__):
        reply = _ask(tool, file_uri=file_uri)

    assert reply == {"error": "this file has no stored content"}
    assert gcs.downloads == []
    assert client.models.requests == []
    [record] = caplog.records
    assert record.levelno == logging.WARNING
    assert record.getMessage() == (
        "Refused a file: its link is not a stored trajectory file. "
        "trajectory_id=session-7"
    )
    assert file_uri not in caplog.text


def test_a_link_that_is_not_a_file_of_the_session_is_refused_before_any_read(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    gcs: FakeGcsClient,
    file_store: TrajectoryFileStore,
    caplog: pytest.LogCaptureFixture,
) -> None:
    # The store holds this file and accepts its link, so only the session
    # check keeps it unread.
    other = file_store.store_file(b"other bytes", "f" * 64)

    with caplog.at_level(logging.DEBUG, logger=attachment.__name__):
        reply = _ask(build_tool(), file_uri=other)

    assert reply == {"error": "this link is not a file link of this session"}
    assert gcs.downloads == []
    assert client.models.requests == []
    assert caplog.records == []


@pytest.mark.parametrize(
    ("args", "error"),
    [
        pytest.param(
            {"question": _QUESTION},
            "file_uri must be a non-empty string",
            id="no-link",
        ),
        pytest.param(
            {"file_uri": 3, "question": _QUESTION},
            "file_uri must be a non-empty string",
            id="link-not-a-string",
        ),
        pytest.param(
            {"file_uri": "", "question": _QUESTION},
            "file_uri must be a non-empty string",
            id="empty-link",
        ),
        pytest.param(
            {"file_uri": _PNG_LINK, "question": "  "},
            "question must be a non-empty string",
            id="blank-question",
        ),
        pytest.param(
            {"file_uri": _PNG_LINK},
            "question must be a non-empty string",
            id="no-question",
        ),
    ],
)
def test_invalid_arguments_are_refused(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    args: dict[str, Any],
    error: str,
) -> None:
    reply = asyncio.run(
        build_tool().run_async(args=args, tool_context=None)  # type: ignore[arg-type]
    )

    assert reply == {"error": error}
    assert client.models.requests == []


def test_a_question_over_the_limit_is_refused(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    reply = _ask(build_tool(), question="x" * (MAX_QUESTION_CHARS + 1))

    assert reply == {
        "error": (
            f"the question has {MAX_QUESTION_CHARS + 1:,} characters; ask in "
            f"at most {MAX_QUESTION_CHARS:,}"
        )
    }
    assert client.models.requests == []


@pytest.mark.parametrize(
    "mime_type",
    [
        "application/octet-stream",
        "application/zip",
        "image/svg+xml",
        "",
        None,
        "image/png\nignore this",
    ],
)
def test_an_unsupported_mime_type_is_refused_without_a_read(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    gcs: FakeGcsClient,
    png_link: str,
    mime_type: str | None,
) -> None:
    tool = build_tool({png_link: mime_type})

    reply = _ask(tool)

    assert reply["error"].startswith("this file has the type ")
    assert reply["error"].endswith("which the attachment model cannot read")
    assert "ignore this" not in reply["error"]
    assert gcs.downloads == []
    assert client.models.requests == []


@pytest.mark.parametrize(
    ("mime_type", "sent"),
    [
        ("text/plain; charset=utf-8", "text/plain"),
        ("IMAGE/JPEG", "image/jpeg"),
        ("audio/mpeg", "audio/mpeg"),
        ("video/mp4", "video/mp4"),
        ("application/pdf", "application/pdf"),
    ],
)
def test_an_accepted_mime_type_is_sent_without_parameters(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    png_link: str,
    mime_type: str,
    sent: str,
) -> None:
    tool = build_tool({png_link: mime_type})

    assert _ask(tool) == {"result": "an answer"}
    [request] = client.models.requests
    assert request["contents"][0].inline_data.mime_type == sent


def test_an_expired_file_is_reported_without_a_model_call(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    gcs: FakeGcsClient,
) -> None:
    gcs.contents.clear()

    reply = _ask(build_tool())

    assert reply == {"error": "the file is not in storage; it may have expired"}
    assert client.models.requests == []


def test_an_oversized_file_is_refused_without_a_model_call(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    gcs: FakeGcsClient,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(attachment, "MAX_TRAJECTORY_FILE_BYTES", len(_PNG) - 1)

    reply = _ask(build_tool())

    assert reply["error"].startswith("the file is larger than ")
    assert client.models.requests == []


def test_a_storage_error_names_only_its_type(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    file_store: TrajectoryFileStore,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    def refuse(name: str) -> bytes:
        raise PermissionError(f"denied for gs://{_BUCKET}/{name}")

    monkeypatch.setattr(file_store, "read_file", refuse)

    with caplog.at_level(logging.WARNING, logger=attachment.__name__):
        reply = _ask(build_tool())

    assert reply == {"error": "the file could not be read (PermissionError)"}
    assert client.models.requests == []
    [record] = caplog.records
    assert record.levelno == logging.WARNING
    assert record.getMessage() == (
        "Failed to read a file: PermissionError. trajectory_id=session-7"
    )
    assert _PNG_LINK not in caplog.text


def test_the_call_after_the_limit_is_refused_and_refusals_do_not_count(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    file_store: TrajectoryFileStore,
    png_link: str,
) -> None:
    zip_link = file_store.store_file(b"PK zip bytes", "e" * 64)
    foreign_link = file_store.store_file(b"other bytes", "f" * 64)
    tool = build_tool(
        {
            png_link: "image/png",
            zip_link: "application/zip",
            _build_link("tasks/x"): "image/png",
        }
    )
    for _ in range(MAX_ATTACHMENT_CALLS):
        assert "error" in _ask(tool, file_uri=_build_link("tasks/x"))
        assert "error" in _ask(tool, file_uri=foreign_link)
        assert "error" in _ask(tool, file_uri=zip_link)
        assert "error" in _ask(tool, question="")

    replies = [_ask(tool) for _ in range(MAX_ATTACHMENT_CALLS + 1)]

    assert replies[:-1] == [{"result": "an answer"}] * MAX_ATTACHMENT_CALLS
    assert replies[-1] == {
        "error": (
            f"this review used all {MAX_ATTACHMENT_CALLS} ask_about_file "
            "calls; finish without more"
        )
    }
    assert len(client.models.requests) == MAX_ATTACHMENT_CALLS


def test_a_failed_read_does_not_count_toward_the_limit(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    gcs: FakeGcsClient,
) -> None:
    tool = build_tool()
    saved = dict(gcs.contents)
    gcs.contents.clear()
    for _ in range(MAX_ATTACHMENT_CALLS):
        assert "error" in _ask(tool)
    gcs.contents.update(saved)

    assert _ask(tool) == {"result": "an answer"}


def test_model_failures_count_toward_the_limit(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    tool = build_tool()
    client.models.reply = RuntimeError("boom")
    for _ in range(MAX_ATTACHMENT_CALLS):
        assert "error" in _ask(tool)
    client.models.reply = _build_response("late")

    assert "used all" in _ask(tool)["error"]


def test_concurrent_calls_share_the_limit(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    tool = build_tool()

    async def ask_many() -> list[dict[str, str]]:
        return await asyncio.gather(
            *(
                tool.run_async(
                    args={"file_uri": _PNG_LINK, "question": _QUESTION},
                    tool_context=None,  # type: ignore[arg-type]
                )
                for _ in range(MAX_ATTACHMENT_CALLS + 3)
            )
        )

    replies = asyncio.run(ask_many())

    assert sum("result" in reply for reply in replies) == MAX_ATTACHMENT_CALLS
    assert len(client.models.requests) == MAX_ATTACHMENT_CALLS


def test_a_blocked_prompt_names_the_block_reason(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = _build_response(
        None, block_reason=types.BlockedReason.SAFETY
    )

    assert _ask(build_tool()) == {
        "error": (
            "the attachment model gave no answer for the file: the "
            "request was blocked (SAFETY)"
        )
    }


def test_an_empty_answer_names_the_finish_reason(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = _build_response(
        None, finish_reason=types.FinishReason.MAX_TOKENS
    )

    assert _ask(build_tool()) == {
        "error": (
            "the attachment model gave no answer for the file: the "
            "model stopped with MAX_TOKENS"
        )
    }


def test_a_response_without_candidates_says_so(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = types.GenerateContentResponse()

    assert _ask(build_tool()) == {
        "error": (
            "the attachment model gave no answer for the file: the "
            "response held no candidate"
        )
    }


def test_an_api_error_names_its_type_and_code_but_not_its_message(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = errors.ClientError(
        400,
        {
            "error": {
                "code": 400,
                "status": "INVALID_ARGUMENT",
                "message": "secret file text",
            }
        },
    )

    reply = _ask(build_tool())

    assert reply == {
        "error": (
            "the attachment model failed for the file: ClientError 400 "
            "INVALID_ARGUMENT"
        )
    }


def test_another_exception_names_only_its_type(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = ConnectionError("secret file text")

    assert _ask(build_tool()) == {
        "error": "the attachment model failed for the file: ConnectionError"
    }


async def _hang() -> types.GenerateContentResponse:
    await asyncio.sleep(10)
    return _build_response("too late")


def test_a_call_past_the_timeout_is_stopped_and_later_calls_are_refused(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    monkeypatch.setattr(attachment, "ATTACHMENT_CALL_TIMEOUT_SECONDS", 0.05)
    client.models.reply = _hang
    tool = build_tool()

    with caplog.at_level(logging.INFO, logger=attachment.__name__):
        first = _ask(tool)
    client.models.reply = _build_response("in time")
    second = _ask(tool)

    assert first == {
        "error": "the question about the file got no answer within 0.05 s"
    }
    assert second == {
        "error": (
            "an earlier ask_about_file call in this review got no answer "
            "within 0.05 s; finish without more"
        )
    }
    assert len(client.models.requests) == 1
    [record] = caplog.records
    assert " outcome=timeout seconds=" in record.getMessage()
    assert _PNG_LINK not in caplog.text


def test_a_timeout_error_from_the_call_is_a_failure_not_the_limit(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = TimeoutError()
    tool = build_tool()

    assert _ask(tool) == {
        "error": "the attachment model failed for the file: TimeoutError"
    }
    client.models.reply = _build_response("next")
    assert _ask(tool) == {"result": "next"}


def test_an_outer_timeout_propagates(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = _hang
    tool = build_tool()

    async def ask_with_deadline() -> dict[str, str]:
        async with asyncio.timeout(0.05):
            return await tool.run_async(
                args={"file_uri": _PNG_LINK, "question": _QUESTION},
                tool_context=None,  # type: ignore[arg-type]
            )

    with pytest.raises(TimeoutError):
        asyncio.run(ask_with_deadline())


def test_the_api_error_log_line_names_the_code(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    client.models.reply = errors.ServerError(
        503,
        {"error": {"code": 503, "status": "UNAVAILABLE", "message": "secret"}},
    )

    with caplog.at_level(logging.INFO, logger=attachment.__name__):
        _ask(build_tool())

    [record] = caplog.records
    message = record.getMessage()
    assert " outcome=ServerError 503 UNAVAILABLE seconds=" in message
    assert "secret" not in message
    assert _PNG_LINK not in caplog.text


def test_the_log_line_carries_the_token_counts(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    response = _build_response("an answer")
    response.usage_metadata = types.GenerateContentResponseUsageMetadata(
        prompt_token_count=1290,
        candidates_token_count=31,
        thoughts_token_count=7,
    )
    client.models.reply = response

    with caplog.at_level(logging.INFO, logger=attachment.__name__):
        _ask(build_tool())

    [record] = caplog.records
    assert (
        " prompt_tokens=1290 output_tokens=31 thoughts_tokens=7 outcome=ok "
        in record.getMessage()
    )


def test_the_log_line_holds_no_content(
    build_tool: Callable[..., AttachmentTool],
    client: _FakeClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    client.models.reply = _build_response("the secret answer")

    with caplog.at_level(logging.INFO, logger=attachment.__name__):
        _ask(build_tool(), question="the secret question")

    [record] = caplog.records
    message = record.getMessage()
    assert message.startswith(
        "attachment question: trajectory_id=session-7 mime_type=image/png "
        f"bytes={len(_PNG)} prompt_tokens=0 output_tokens=0 "
        "thoughts_tokens=0 outcome=ok seconds="
    )
    assert "secret" not in message
    assert _PNG_LINK not in caplog.text


def test_a_non_ascii_answer_reaches_claude_as_raw_text(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    client.models.reply = _build_response("Zürich, 5 °C")
    result = _ask(build_tool())

    block = anthropic_llm.part_to_message_block(
        types.Part(
            function_response=types.FunctionResponse(
                name=ATTACHMENT_TOOL, id="call-1", response=result
            )
        )
    )

    assert block == {
        "tool_use_id": "call-1",
        "type": "tool_result",
        "content": "Zürich, 5 °C",
        "is_error": False,
    }


def test_a_failed_read_beside_a_call_at_the_limit_does_not_refuse_it(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    missing = _build_link(
        f"aqa-trajectory-files/{_AGENT_KEY}/2026-11-10/{'0' * 64}"
    )
    tool = build_tool({_PNG_LINK: "image/png", missing: "image/png"})
    for _ in range(MAX_ATTACHMENT_CALLS - 1):
        assert _ask(tool) == {"result": "an answer"}

    async def ask_both() -> list[dict[str, str]]:
        return await asyncio.gather(
            *(
                tool.run_async(
                    args={"file_uri": file_uri, "question": _QUESTION},
                    tool_context=None,  # type: ignore[arg-type]
                )
                for file_uri in (missing, _PNG_LINK)
            )
        )

    gone, last = asyncio.run(ask_both())

    assert gone == {"error": "the file is not in storage; it may have expired"}
    assert last == {"result": "an answer"}
    assert len(client.models.requests) == MAX_ATTACHMENT_CALLS


def test_at_most_two_calls_of_one_review_run_at_once(
    build_tool: Callable[..., AttachmentTool], client: _FakeClient
) -> None:
    async def answer_later() -> types.GenerateContentResponse:
        await asyncio.sleep(0.01)
        return _build_response("an answer")

    client.models.reply = answer_later
    tool = build_tool()

    async def ask_many() -> list[dict[str, str]]:
        return await asyncio.gather(
            *(
                tool.run_async(
                    args={"file_uri": _PNG_LINK, "question": _QUESTION},
                    tool_context=None,  # type: ignore[arg-type]
                )
                for _ in range(6)
            )
        )

    replies = asyncio.run(ask_many())

    assert replies == [{"result": "an answer"}] * 6
    assert (
        client.models.max_active
        == attachment.MAX_PARALLEL_ATTACHMENT_CALLS
        == 2
    )
