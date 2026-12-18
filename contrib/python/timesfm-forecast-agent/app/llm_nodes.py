# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Single-turn model nodes (`read_turn` and `write_reading`) for the workflow.

Only these two nodes call Gemini.
Unambiguous commands, numbered option selections, and unconfigured/offline test
runs use a fast deterministic callback so `check_setup` and unit tests never
block on network calls.
"""

from __future__ import annotations

import json
import logging
import re
from collections.abc import AsyncGenerator
from typing import Any

import google.auth.exceptions
from google.adk import Agent
from google.adk.agents.readonly_context import ReadonlyContext
from google.adk.models import Gemini
from google.adk.models.llm_request import LlmRequest
from google.adk.models.llm_response import LlmResponse
from google.genai import types
from pydantic import BaseModel, Field

from . import routing, settings
from .core import report
from .core import spec as spec_lib
from .routing import Turn

logger = logging.getLogger(__name__)

MODEL_RETRY_ATTEMPTS = 3
# How long one request to Gemini may take before it counts as failed. A
# request that times out is tried again, so a call ends after about
# MODEL_RETRY_ATTEMPTS times this at the latest.
MODEL_TIMEOUT_S = 60
YES_WORDS = frozenset(
    {
        "yes",
        "y",
        "yes please",
        "approve",
        "approved",
        "ok",
        "okay",
        "sure",
        "proceed",
        "continue",
        "go",
        "go ahead",
        "go on",
        "do it",
        "run it",
        "start it",
        "let's go",
        "lets go",
        "sounds good",
        "confirm",
        "accept",
    }
)
NO_WORDS = frozenset(
    {
        "no",
        "n",
        "nope",
        "no thanks",
        "not now",
        "skip",
        "decline",
        "cancel",
        "stop",
        "abort",
        "reject",
        "do not",
        "dont",
        "don't",
    }
)
SAVE_WORDS = frozenset(
    {"save", "save setup", "save the setup", "save this setup", "save it"}
)
SAVED_SETUPS_RE = re.compile(r"\b(?:saved|my)\s+(?:setups?|forecasts?)\b")
# What SaveFilesAsArtifactsPlugin leaves in the message for an attached file.
ATTACHMENT_RE = re.compile(
    r"^\[(?:Uploaded Artifact|Upload Error): .*\]$", re.S
)
ATTACHMENT_NOTE = (
    "I can't read attached files: this agent forecasts from BigQuery tables "
    "only, so the attachment was ignored."
)
# Where ADK caches a Gemini model's google-genai client (one per event loop).
CLIENT_CACHE_KEY = "_per_loop_api_client"


class Interpretation(BaseModel):
    """Structured reading of the forecast report."""

    text: str = Field(
        description="3 to 5 sentences for a business reader using only the provided facts."
    )
    numbers_used: list[str] = Field(
        default_factory=list,
        description="Every number in text, exactly as written.",
    )


class _ReloadingGemini(Gemini):
    """Gemini that reloads Application Default Credentials after a failed refresh.

    The google-genai client keeps the credentials it loaded first. Once their
    refresh token stops working (an expired sign-in, then `gcloud auth
    application-default login` again), every call fails until the process
    restarts. Dropping the cached client makes the next call read the
    credentials file again; the call is retried once that way.

    Every request goes to the model MODEL_NAME names now, which need not be
    the one it named when this module was imported.
    """

    async def generate_content_async(
        self, llm_request: LlmRequest, stream: bool = False
    ) -> AsyncGenerator[LlmResponse, None]:
        llm_request.model = settings.get().model_name or llm_request.model
        yielded = False
        try:
            async for response in super().generate_content_async(
                llm_request, stream
            ):
                yielded = True
                yield response
            return
        except google.auth.exceptions.RefreshError as exc:
            if yielded:
                raise
            logger.warning(
                "Gemini credentials could not be refreshed (%s); reloading "
                "them and retrying once.",
                exc,
            )
            self.__dict__.pop(CLIENT_CACHE_KEY, None)
        # The request preprocessing is idempotent, so the same request is sent.
        async for response in super().generate_content_async(
            llm_request, stream
        ):
            yield response


def _model() -> Gemini:
    # The name at import is a start value: each request names its model
    # itself (see _ReloadingGemini). load() reads it without caching.
    return _ReloadingGemini(
        model=settings.load().model_name or "",
        retry_options=types.HttpRetryOptions(attempts=MODEL_RETRY_ATTEMPTS),
        # google-genai counts HttpOptions.timeout in milliseconds.
        client_kwargs={
            "http_options": types.HttpOptions(timeout=MODEL_TIMEOUT_S * 1000)
        },
    )


def _gemini_off() -> bool:
    """True when Gemini is not called: the test stand-ins are on, or the
    settings are incomplete (MODEL_NAME is one of them)."""
    return settings.stand_in_for("Gemini") or not settings.get().ok


def _note_model_error(state: Any, node: str, error: Exception) -> None:
    """Logs a failed Gemini call and tells the user once per new reason."""
    logger.warning("%s: Gemini call failed: %r", node, error)
    reason = routing.error_text(error)
    if state.get("model_error_notice") == reason:
        return
    state["model_error_notice"] = reason
    routing.reply(
        state,
        f"Note: I can't reach Gemini right now ({reason}). Until it's back I "
        "only understand option numbers and exact commands such as **status** "
        "or **new forecast**.",
    )


def _extract_user_message(llm_request: Any) -> tuple[str, bool]:
    """The latest user text, and whether a file came with the message.

    Attached files are not read. The text is the user's own words, without
    the placeholder the upload plugin puts in for each file.
    """
    text_parts: list[str] = []
    attached = False
    contents = getattr(llm_request, "contents", None) or []
    for content in reversed(contents):
        if getattr(content, "role", None) == "user":
            for part in getattr(content, "parts", None) or []:
                part_text = getattr(part, "text", None)
                if part_text and ATTACHMENT_RE.match(part_text.strip()):
                    attached = True
                elif part_text:
                    text_parts.append(part_text)
                if getattr(part, "inline_data", None) or getattr(
                    part, "file_data", None
                ):
                    attached = True
            if text_parts or attached:
                break
    return "\n".join(text_parts).strip(), attached


def classify_turn_deterministic(text: str, state: Any) -> Turn | None:
    """Fast-path classifier for unambiguous commands, options, and gates.

    Returns a `Turn` when the user's message has a clear deterministic meaning,
    or `None` when free-text disambiguation should be delegated to Gemini.
    """
    cleaned = text.strip()
    low = cleaned.lower()

    # Before setup has succeeded, route straight to check_setup without an LLM call.
    if not state.get("setup_ok"):
        return Turn(intent="other", answer=cleaned)

    # No words (a message that was only an attached file): there is nothing
    # to read, with or without Gemini.
    if not cleaned:
        return Turn(intent="other", answer="")

    # Explicit global commands.
    if low in ("help", "?", "what can i do", "options", "menu"):
        return Turn(intent="help", answer=cleaned)
    if low in (
        "status",
        "check status",
        "run status",
        "progress",
        "how is it going",
    ) or low.startswith("status of "):
        target = cleaned[10:].strip() if low.startswith("status of ") else ""
        return Turn(intent="status", answer=cleaned, setup_name=target)
    if low in (
        "new forecast",
        "start a new forecast",
        "start new forecast",
        "reset",
        "start over",
    ):
        return Turn(intent="new_forecast", answer=cleaned)
    if low in ("saved setups", "setups", "list setups", "show setups") or (
        SAVED_SETUPS_RE.search(low)
        and not low.startswith(("save", "rerun ", "load setup ", "use setup "))
    ):
        # Lists the setups ("what are the saved forecasts?").
        return Turn(intent="rerun_setup", answer="saved setups")
    if low.startswith(("rerun ", "load setup ", "use setup ", "run setup ")):
        for prefix in ("rerun ", "load setup ", "use setup ", "run setup "):
            if low.startswith(prefix):
                name = cleaned[len(prefix) :].strip()
                return Turn(intent="rerun_setup", answer=name, setup_name=name)
    if low.rstrip(" .!") in SAVE_WORDS:
        # No name given: save_setup uses the forecast's own name.
        return Turn(intent="save_setup", answer="")
    if low.startswith(("save setup as ", "save as ", "save setup ")):
        for prefix in ("save setup as ", "save as ", "save setup "):
            if low.startswith(prefix):
                # "save setup named retail" is named "retail".
                name = (
                    routing.setup_name_from_text(cleaned)
                    or cleaned[len(prefix) :].strip()
                )
                return Turn(intent="save_setup", answer=name, setup_name=name)

    # Pending approval gate: unambiguous yes/no. The card's 1 and 2 count
    # too, unless a numbered list is on screen: its numbers are choices.
    numbered = bool((state.get("pending_question") or {}).get("options"))
    if routing.pending_gate_matches(state):
        if low in YES_WORDS or (low == "1" and not numbered):
            return Turn(intent="approve", answer="approve")
        if low in NO_WORDS or (low == "2" and not numbered):
            return Turn(intent="decline", answer="decline")
    elif not numbered:
        if low in YES_WORDS:
            return Turn(intent="approve", answer="approve")
        if low in NO_WORDS:
            return Turn(intent="decline", answer="decline")

    # Pending question with numbered options.
    question = state.get("pending_question") or {}
    options = question.get("options") or []
    if options:
        if cleaned.isdigit():
            idx = int(cleaned) - 1
            if 0 <= idx < len(options):
                return Turn(intent="answer", answer=str(options[idx]))
            if not question.get("free_number"):
                # Not an option number: route_turn asks again rather than
                # letting Gemini guess which option was meant.
                return Turn(intent="answer", answer=cleaned)
        for opt in options:
            if opt.lower() == low:
                return Turn(intent="answer", answer=str(opt))
        table = cleaned.strip("`")
        if question.get("id") == "bq_table" and spec_lib.TABLE_RE.fullmatch(
            table
        ):
            # A table name typed out is taken as typed: there is nothing to
            # interpret, so Gemini is not asked.
            return Turn(intent="answer", answer=table)
        if question.get("free_number") and re.search(r"\d", cleaned):
            # A typed amount ("20 weeks") stays as typed instead of being
            # mapped to the nearest listed option.
            return Turn(intent="answer", answer=cleaned)

    # In intake or setup_choice, when Gemini is off, return a deterministic
    # answer so tests never require live Vertex AI.
    if _gemini_off():
        if options:
            for opt in options:
                if low in opt.lower() or opt.lower().startswith(low):
                    return Turn(intent="answer", answer=str(opt))
        return Turn(intent="answer", answer=cleaned)

    return None


def _turn_response(turn: Turn) -> LlmResponse:
    return LlmResponse(
        content=types.Content(
            role="model",
            parts=[types.Part(text=turn.model_dump_json())],
        )
    )


def _before_read_turn(
    callback_context: Any, llm_request: Any
) -> LlmResponse | None:
    """Short-circuits `read_turn` when deterministic or before setup_ok."""
    state = callback_context.state
    text, attached = _extract_user_message(llm_request)
    state["last_user_text"] = text
    if attached and not state.get("parse_feedback"):  # once, not on a retry
        routing.reply(state, ATTACHMENT_NOTE)
    # Only use Gemini when free-text disambiguation is needed and no parse retry is forced.
    # With Gemini off a retry stays local.
    if not state.get("parse_feedback") or _gemini_off():
        fast = classify_turn_deterministic(text, state)
        if fast is not None:
            return _turn_response(fast)
    return None


def _on_read_turn_error(
    callback_context: Any, llm_request: Any, error: Exception
) -> LlmResponse:
    """Falls back to deterministic parsing if Vertex AI is unreachable.

    The failure is logged and reported to the user once, so a broken model
    connection never degrades the agent silently.
    """
    state = callback_context.state
    _note_model_error(state, "read_turn", error)
    # route_turn must not send this message back to a model that just failed.
    state[routing.MODEL_FAILED_KEY] = True
    text, _ = _extract_user_message(llm_request)
    question = state.get("pending_question") or {}
    options = question.get("options") or []
    matched = routing.matches_option(text, options) if options else None
    return _turn_response(
        Turn(
            intent="answer" if (matched or text) else "other",
            answer=matched or text,
        )
    )


def _turn_instruction(ctx: ReadonlyContext) -> str:
    """Builds the context-aware prompt for `read_turn`."""
    state = ctx.state
    question = state.get("pending_question") or {}
    gate = state.get("pending_gate") or {}
    feedback = state.get("parse_feedback")
    retry_line = (
        f"\nPrevious parse problem (fix this): {feedback}" if feedback else ""
    )
    return (
        "Classify one message from the user of a forecasting assistant. "
        "Do not answer it.\n"
        f"Current step: {state.get('stage', 'setup')}\n"
        f"Pending question: {question.get('text', 'none')}\n"
        f"Options: {question.get('options', [])}\n"
        f"Pending approval: {gate.get('card', 'none')}\n"
        f"Saved setups: {state.get('setup_names', [])}\n"
        "Map the answer onto one of the options when there are options. "
        'Use intent "approve" or "decline" only when an approval is pending. '
        "A requested change to the setup (for example 'drop the negatives' "
        "or 'weekly') is intent \"answer\" with the user's words, even while "
        "an approval is pending."
        f"{retry_line}"
    )


def _reading_instruction(ctx: ReadonlyContext) -> str:
    """Builds the facts-only prompt for `write_reading`."""
    state = ctx.state
    # The facts a reading may use, and nothing else: the same subset the
    # number check accepts (report.unknown_numbers).
    facts = report.reading_facts(state.get("exec_facts") or {})
    unknown = state.get("reading_feedback") or []
    retry = (
        f"\nThese numbers are not in the facts; do not use them: {unknown}"
        if unknown
        else ""
    )
    return (
        "Write 3 to 5 sentences from these facts only, formatting numbers as "
        "given. Say plainly if the model did not beat the baselines.\n"
        f"{json.dumps(facts, default=str)}{retry}"
    )


def _fallback_reading_response(state: Any) -> LlmResponse:
    facts = state.get("exec_facts") or {}
    text = report.template_reading(facts)
    numbers = re.findall(r"\$?\d+(?:,\d{3})*(?:\.\d+)?%?", text)
    interp = Interpretation(text=text, numbers_used=numbers)
    return LlmResponse(
        content=types.Content(
            role="model",
            parts=[types.Part(text=interp.model_dump_json())],
        )
    )


def _before_write_reading(
    callback_context: Any, llm_request: Any
) -> LlmResponse | None:
    """Uses the template reading when Gemini is off."""
    del llm_request
    if _gemini_off():
        return _fallback_reading_response(callback_context.state)
    return None


def _on_write_reading_error(
    callback_context: Any, llm_request: Any, error: Exception
) -> LlmResponse:
    """Falls back to the deterministic template reading if Vertex AI fails.

    The report shows the reading as "template", so only the log says why.
    """
    del llm_request
    logger.warning("write_reading: Gemini call failed: %r", error)
    return _fallback_reading_response(callback_context.state)


read_turn = Agent(
    name="read_turn",
    description="Classifies the user's message against the current stage, question, or approval gate.",
    model=_model(),
    mode="single_turn",
    instruction=_turn_instruction,
    output_schema=Turn,
    before_model_callback=_before_read_turn,
    on_model_error_callback=_on_read_turn_error,
)

write_reading = Agent(
    name="write_reading",
    description="Writes a 3 to 5 sentence executive reading using only numbers from exec_facts.",
    model=_model(),
    mode="single_turn",
    instruction=_reading_instruction,
    output_schema=Interpretation,
    before_model_callback=_before_write_reading,
    on_model_error_callback=_on_write_reading_error,
)
