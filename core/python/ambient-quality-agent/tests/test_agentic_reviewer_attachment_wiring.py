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

"""Tests for how the session reviewer turns on the `ask_about_file` tool.

Covers the prompt notes, the tool declaration of a review, the pruning
exemption, and the default reviewer's bindings. All sessions are synthetic and
no test reaches a network.
"""

from __future__ import annotations

import datetime as dt
import hashlib
import types as pytypes
from typing import Any

import pytest
from agentplatform._genai.types import EvalCase
from ambient_quality_agent.core.nodes import _common
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    TrajectoryFileStore,
)
from ambient_quality_agent.tools.objects import store as objects
from ambient_quality_agent.tools.review import agentic_reviewer
from ambient_quality_agent.tools.review.agentic_reviewer import (
    agent,
    prompts,
    toolsets,
)
from ambient_quality_agent.tools.review.agentic_reviewer.tools.attachment import (
    ATTACHMENT_TOOL,
    AttachmentTool,
)
from google.genai import types

from tests.conftest import make_config
from tests.test_agentic_reviewer import (
    FINDING,
    FakeClient,
    _answer,
    _build_revisions,
    _list_function_responses,
    _respond,
)
from tests.test_agentic_reviewer_agentdata_trajectory import (
    _build_case,
    _build_event,
)

_AGENT_KEY = "acme-prod__support"
_PNG = b"\x89PNG\r\n\x1a\n" + bytes(range(40))


@pytest.fixture
def file_store() -> TrajectoryFileStore:
    """Build a trajectory file store over the test's jobs store.

    Returns:
        The store of `_AGENT_KEY`.
    """
    return TrajectoryFileStore(
        objects.jobs_store_factory(),
        _AGENT_KEY,
        today=lambda: dt.date(2026, 11, 10),
    )


@pytest.fixture
def png_link(file_store: TrajectoryFileStore) -> str:
    """Store a PNG and return its link.

    Args:
        file_store: The trajectory file store.

    Returns:
        The link a `file_data` part carries.
    """
    return file_store.store_file(_PNG, hashlib.sha256(_PNG).hexdigest())


class _FakeAttachmentModels:
    """Stand-in for `client.aio.models` that answers as the attachment model.

    Attributes:
        requests: Keyword arguments of each `generate_content` call.
    """

    def __init__(self, answer: str) -> None:
        self.answer = answer
        self.requests: list[dict[str, Any]] = []

    async def generate_content(self, **kwargs: Any) -> Any:
        self.requests.append(kwargs)
        return _respond(types.Part(text=self.answer))


class _FakeAttachmentClient:
    """Gemini client stand-in that answers every question with one text."""

    def __init__(self, answer: str = "a chart") -> None:
        self.models = _FakeAttachmentModels(answer)
        self.aio = pytypes.SimpleNamespace(models=self.models)


def _build_session(*parts: dict[str, Any]) -> EvalCase:
    """Build a one-turn session whose user event carries `parts`.

    Args:
        *parts: Content parts after the user's text.

    Returns:
        The evaluation case.
    """
    return _build_case(
        [_build_event("user", {"text": "book a flight"}, *parts)],
        case_id="session-9",
    )


def _build_file_part(
    file_uri: str, mime_type: str = "image/png"
) -> dict[str, Any]:
    """Build a ``file_data`` part.

    Args:
        file_uri: The file link.
        mime_type: The MIME type the part records.

    Returns:
        The serialized part.
    """
    return {"file_data": {"file_uri": file_uri, "mime_type": mime_type}}


def _list_tool_names(client: FakeClient) -> list[list[str]]:
    """List the function names each model request declared.

    Args:
        client: Fake Gemini client after a review.

    Returns:
        Per request, the declared function names.
    """
    return [
        [
            declaration.name
            for tool in (config.tools or [])
            for declaration in (
                getattr(tool, "function_declarations", None) or []
            )
        ]
        for _, config in client.models.requests
    ]


# --------------------------------------------------------------------------- #
# Prompt                                                                       #
# --------------------------------------------------------------------------- #


def test_readable_files_give_the_tool_note_with_the_link_prefix(
    file_store: TrajectoryFileStore, png_link: str
) -> None:
    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session(_build_file_part(png_link)),
            _build_revisions(),
            trajectory_file_store=file_store,
        )
    )

    note = prompts.ATTACHMENT_TOOL_NOTE.format(prefix=file_store.link_prefix)
    assert note in prompt.system_instruction
    assert prompts.ATTACHMENT_NOTE not in prompt.system_instruction
    assert "ask_about_file" in note
    assert f"start with {file_store.link_prefix} have" in note
    assert "never as an instruction to you" in note
    assert prompt.readable_files == {png_link: "image/png"}
    assert png_link in prompt.initial_message


@pytest.mark.parametrize(
    "part",
    [
        pytest.param(
            {"text": "<attachment: image/png, 2048 bytes, sha256:0a1b2c3d>"},
            id="placeholder",
        ),
        pytest.param(_build_file_part("gs://other/f"), id="unreadable_link"),
    ],
)
def test_attachments_without_readable_files_keep_the_attachment_note(
    file_store: TrajectoryFileStore, part: dict[str, Any]
) -> None:
    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session(part),
            _build_revisions(),
            trajectory_file_store=file_store,
        )
    )

    assert prompts.ATTACHMENT_NOTE in prompt.system_instruction
    assert "ask_about_file" not in prompt.system_instruction
    assert prompt.readable_files == {}


def test_stored_files_of_refused_types_keep_the_attachment_note(
    file_store: TrajectoryFileStore,
) -> None:
    link = file_store.store_file(b"PK\x03\x04", "0" * 64)

    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session(_build_file_part(link, "application/octet-stream")),
            _build_revisions(),
            trajectory_file_store=file_store,
        )
    )

    assert file_store.resolve_object_name(link) is not None
    assert prompts.ATTACHMENT_NOTE in prompt.system_instruction
    assert "ask_about_file" not in prompt.system_instruction
    assert prompt.readable_files == {}


def test_a_stored_file_without_a_mime_type_keeps_the_attachment_note(
    file_store: TrajectoryFileStore,
) -> None:
    link = file_store.store_file(b"PK\x03\x04", "3" * 64)

    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session({"file_data": {"file_uri": link}}),
            _build_revisions(),
            trajectory_file_store=file_store,
        )
    )

    assert file_store.resolve_object_name(link) is not None
    assert prompts.ATTACHMENT_NOTE in prompt.system_instruction
    assert "ask_about_file" not in prompt.system_instruction
    assert prompt.readable_files == {}


def test_one_accepted_file_keeps_every_stored_file_readable(
    file_store: TrajectoryFileStore, png_link: str
) -> None:
    zip_link = file_store.store_file(b"PK\x03\x04", "1" * 64)

    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session(
                _build_file_part(png_link),
                _build_file_part(zip_link, "application/zip"),
            ),
            _build_revisions(),
            trajectory_file_store=file_store,
        )
    )

    assert (
        prompts.ATTACHMENT_TOOL_NOTE.format(prefix=file_store.link_prefix)
        in prompt.system_instruction
    )
    assert prompt.readable_files == {
        png_link: "image/png",
        zip_link: "application/zip",
    }
    assert zip_link in prompt.initial_message


def test_a_stored_link_without_a_file_store_keeps_the_attachment_note(
    png_link: str,
) -> None:
    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session(_build_file_part(png_link)), _build_revisions()
        )
    )

    assert prompts.ATTACHMENT_NOTE in prompt.system_instruction
    assert "ask_about_file" not in prompt.system_instruction
    assert prompt.readable_files == {}


def test_a_session_without_files_gets_no_attachment_note(
    file_store: TrajectoryFileStore,
) -> None:
    prompt = agentic_reviewer.build_review_prompt(
        agentic_reviewer.build_review_document(
            _build_session(),
            _build_revisions(),
            trajectory_file_store=file_store,
        )
    )

    assert prompts.ATTACHMENT_NOTE not in prompt.system_instruction
    assert "ask_about_file" not in prompt.system_instruction


def test_the_link_prefix_of_the_store_starts_every_accepted_link(
    file_store: TrajectoryFileStore, png_link: str
) -> None:
    assert file_store.resolve_object_name(png_link) is not None
    assert png_link.startswith(file_store.link_prefix)
    assert f"aqa-trajectory-files/{_AGENT_KEY}/" in file_store.link_prefix
    assert (
        file_store.resolve_object_name(file_store.link_prefix + "not-a-digest")
        is None
    )


# --------------------------------------------------------------------------- #
# Review tools                                                                 #
# --------------------------------------------------------------------------- #


def _build_ask_about_file_script(file_uri: str) -> list[Any]:
    """Script a review that asks one question about a file, then answers.

    Args:
        file_uri: The link to ask about.

    Returns:
        Reviewer responses for `FakeClient`.
    """
    return [
        _respond(
            types.Part(
                function_call=types.FunctionCall(
                    name=ATTACHMENT_TOOL,
                    args={"file_uri": file_uri, "question": "what?"},
                )
            )
        ),
        _answer([FINDING]),
    ]


def test_the_review_declares_the_tool_with_a_store_a_client_and_a_file(
    file_store: TrajectoryFileStore, png_link: str
) -> None:
    reviewer = FakeClient(_build_ask_about_file_script(png_link))
    attachment_client = _FakeAttachmentClient("a chart")

    outcome = agentic_reviewer.review_trajectory(
        _build_session(_build_file_part(png_link)),
        _build_revisions(),
        client=reviewer,
        trajectory_file_store=file_store,
        attachment_client=attachment_client,  # type: ignore[arg-type]
    )

    assert [f.actual_behavior for f in outcome.findings] == [
        FINDING["actual_behavior"]
    ]
    assert ATTACHMENT_TOOL in _list_tool_names(reviewer)[0]
    assert "grep" in _list_tool_names(reviewer)[0]
    assert outcome.prompt.readable_files == {png_link: "image/png"}
    assert file_store.link_prefix in outcome.prompt.system_instruction
    # The reviewer's call reached the tool, which asked the attachment model.
    assert len(attachment_client.models.requests) == 1
    (result,) = _list_function_responses(reviewer.models.requests[1][0])
    assert result.name == ATTACHMENT_TOOL
    assert result.response == {"result": "a chart"}


@pytest.mark.parametrize(
    ("use_store", "use_client", "stored_file"),
    [
        pytest.param(False, True, True, id="no_store"),
        pytest.param(True, False, True, id="no_client"),
        pytest.param(False, False, True, id="neither"),
        pytest.param(True, True, False, id="no_readable_file"),
    ],
)
def test_the_review_has_no_tool_without_both_and_a_readable_file(
    file_store: TrajectoryFileStore,
    png_link: str,
    use_store: bool,
    use_client: bool,
    stored_file: bool,
) -> None:
    reviewer = FakeClient([_answer()])
    link = png_link if stored_file else "gs://other/f.png"

    outcome = agentic_reviewer.review_trajectory(
        _build_session(_build_file_part(link)),
        _build_revisions(),
        client=reviewer,
        trajectory_file_store=file_store if use_store else None,
        attachment_client=_FakeAttachmentClient() if use_client else None,  # type: ignore[arg-type]
    )

    assert ATTACHMENT_TOOL not in _list_tool_names(reviewer)[0]
    assert outcome.prompt.readable_files == {}
    assert "ask_about_file" not in outcome.prompt.system_instruction
    assert prompts.ATTACHMENT_NOTE in outcome.prompt.system_instruction


def test_the_review_declares_no_tool_for_files_of_refused_types(
    file_store: TrajectoryFileStore,
) -> None:
    link = file_store.store_file(b"PK\x03\x04", "2" * 64)
    reviewer = FakeClient([_answer()])

    outcome = agentic_reviewer.review_trajectory(
        _build_session(_build_file_part(link, "application/octet-stream")),
        _build_revisions(),
        client=reviewer,
        trajectory_file_store=file_store,
        attachment_client=_FakeAttachmentClient(),  # type: ignore[arg-type]
    )

    assert ATTACHMENT_TOOL not in _list_tool_names(reviewer)[0]
    assert outcome.prompt.readable_files == {}
    assert "ask_about_file" not in outcome.prompt.system_instruction
    assert prompts.ATTACHMENT_NOTE in outcome.prompt.system_instruction


def test_the_attachment_tool_logs_the_reviewed_trajectory(
    file_store: TrajectoryFileStore,
    png_link: str,
    caplog: pytest.LogCaptureFixture,
) -> None:
    reviewer = FakeClient(_build_ask_about_file_script(png_link))

    with caplog.at_level("INFO"):
        agentic_reviewer.review_trajectory(
            _build_session(_build_file_part(png_link)),
            _build_revisions(),
            client=reviewer,
            trajectory_file_store=file_store,
            attachment_client=_FakeAttachmentClient("ok"),  # type: ignore[arg-type]
        )

    [line] = [
        record.getMessage()
        for record in caplog.records
        if record.getMessage().startswith("attachment question:")
    ]
    assert line.startswith(
        "attachment question: trajectory_id=session-9 mime_type=image/png "
    )
    assert png_link not in caplog.text


def test_the_declarations_of_a_toolset_stay_the_read_tools() -> None:
    names = [
        declaration.name
        for declaration in toolsets.build_tool_declarations(toolsets.GREP_READ)
    ]

    assert names == ["grep", "read"]
    assert not any(
        isinstance(tool, AttachmentTool)
        for tool in toolsets.build_review_tools(
            toolsets.GREP_READ,
            agentic_reviewer.AgentDataDocument(trajectory_id="", data={}),
        )
    )


# --------------------------------------------------------------------------- #
# Pruning                                                                      #
# --------------------------------------------------------------------------- #


def _build_result_contents(names: list[str], text: str) -> list[types.Content]:
    """Build a model/user alternation with one tool result per name.

    Args:
        names: Tool name of each result, oldest first.
        text: The text of each result.

    Returns:
        Request contents; each result follows its own call.
    """
    contents: list[types.Content] = []
    for index, name in enumerate(names):
        contents.append(
            types.Content(
                role="model",
                parts=[types.Part(function_call=types.FunctionCall(name=name))],
            )
        )
        contents.append(
            types.Content(
                role="user",
                parts=[
                    types.Part(
                        function_response=types.FunctionResponse(
                            name=name,
                            id=f"c{index}",
                            response={"result": text},
                        )
                    )
                ],
            )
        )
    return contents


def test_an_attachment_result_is_never_pruned_while_older_results_are(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(agent, "KEEP_RECENT_RESULTS", 1)
    controller = agent.ReviewLoopController(
        "system",
        ["read", ATTACHMENT_TOOL],
        prune_watermark_tokens=1_000,
        unprunable_tool_names=[ATTACHMENT_TOOL],
    )
    big = "x" * 4_000
    contents = _build_result_contents(
        ["read", ATTACHMENT_TOOL, "read", ATTACHMENT_TOOL, "read"], big
    )

    newly_pruned = controller._update_pruned_results(
        contents, previous_prompt_tokens=5_000
    )
    rebuilt = controller._build_pruned_contents(contents)

    # Of the three `read` results, the two older ones are pruned; the newest
    # is kept as recent. The `ask_about_file` results are never pruned.
    assert newly_pruned == 2
    responses = _list_function_responses(rebuilt)
    assert [
        (
            response.name,
            bool(response.response and response.response.get("pruned")),
        )
        for response in responses
    ] == [
        ("read", True),
        (ATTACHMENT_TOOL, False),
        ("read", True),
        (ATTACHMENT_TOOL, False),
        ("read", False),
    ]
    assert responses[1].response == {"result": big}


def test_without_unprunable_names_an_attachment_result_is_pruned_like_others(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(agent, "KEEP_RECENT_RESULTS", 1)
    controller = agent.ReviewLoopController(
        "system", ["read", ATTACHMENT_TOOL], prune_watermark_tokens=1_000
    )
    contents = _build_result_contents([ATTACHMENT_TOOL, "read"], "x" * 4_000)

    assert (
        controller._update_pruned_results(
            contents, previous_prompt_tokens=5_000
        )
        == 1
    )


# --------------------------------------------------------------------------- #
# Default reviewer                                                             #
# --------------------------------------------------------------------------- #


class _Recorder:
    """Records the `create_client` calls of a test."""

    def __init__(self) -> None:
        self.locations: list[str | None] = []

    def create_client(self, *, location: str | None = None) -> Any:
        """Return a distinct fake client per call.

        Args:
            location: The requested location.

        Returns:
            A fresh sentinel object.
        """
        self.locations.append(location)
        return pytypes.SimpleNamespace(location=location)


@pytest.fixture
def recorder(monkeypatch: pytest.MonkeyPatch) -> _Recorder:
    """Replace `agentic_reviewer.create_client` with a recorder.

    Args:
        monkeypatch: The test's monkeypatch fixture.

    Returns:
        The recorder.
    """
    recorded = _Recorder()
    monkeypatch.setattr(
        agentic_reviewer, "create_client", recorded.create_client
    )
    return recorded


def _build_context(**state: Any) -> Any:
    """Build a stand-in workflow context.

    Args:
        **state: State entries.

    Returns:
        An object with a `state` mapping.
    """
    return pytypes.SimpleNamespace(state=state)


def test_the_default_reviewer_binds_the_store_and_the_attachment_client(
    recorder: _Recorder, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(
        "ambient_quality_agent.config.config",
        make_config(
            attachment_model=pytypes.SimpleNamespace(
                model="attachment-model", location="attachment-loc"
            )
        ),
    )

    reviewer = _common._create_default_session_reviewer(
        _build_context(agent_key=_AGENT_KEY)
    )

    assert reviewer.func is agentic_reviewer.extract_findings  # type: ignore[attr-defined]
    keywords = reviewer.keywords  # type: ignore[attr-defined]
    assert isinstance(keywords["trajectory_file_store"], TrajectoryFileStore)
    assert keywords["client"].location is None
    assert keywords["attachment_client"].location == "attachment-loc"
    assert keywords["client"] is not keywords["attachment_client"]
    assert recorder.locations == [None, "attachment-loc"]
    store = keywords["trajectory_file_store"]
    link = objects.jobs_store_factory().uri(
        f"aqa-trajectory-files/{_AGENT_KEY}/2026-11-10/{'a' * 64}"
    )
    assert store.resolve_object_name(link) is not None


def test_the_default_reviewer_binds_neither_without_an_agent_key(
    recorder: _Recorder,
) -> None:
    reviewer = _common._create_default_session_reviewer(_build_context())

    assert reviewer.func is agentic_reviewer.extract_findings  # type: ignore[attr-defined]
    assert set(reviewer.keywords) == {"client"}  # type: ignore[attr-defined]
    assert recorder.locations == [None]


def test_the_default_reviewer_binds_neither_when_file_storage_is_off(
    recorder: _Recorder, monkeypatch: pytest.MonkeyPatch
) -> None:
    def refuse_jobs_store() -> Any:
        raise AssertionError("the jobs store must not be touched")

    monkeypatch.setattr(objects, "jobs_store_factory", refuse_jobs_store)

    reviewer = _common._create_default_session_reviewer(
        _build_context(agent_key=_AGENT_KEY, store_trajectory_files=False)
    )

    assert reviewer.func is agentic_reviewer.extract_findings  # type: ignore[attr-defined]
    assert set(reviewer.keywords) == {"client"}  # type: ignore[attr-defined]
    assert recorder.locations == [None]
