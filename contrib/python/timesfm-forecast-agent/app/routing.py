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

"""Stage routing, approval gates and reply buffer for the workflow graph.

`route_turn` enforces the fixed stage order and validates approval gates.
Every route has an edge in `app/agent.py`.
"""

from __future__ import annotations

import enum
import hashlib
import json
import re
from typing import Any, Literal

import google.auth.exceptions
from google.adk import Context, Event
from google.api_core import exceptions as api_exceptions
from pydantic import BaseModel, Field

from . import settings
from .core import data as data_lib
from .core import spec as spec_lib
from .core import timesfm_model

REPLY_KEY = "reply"
GATE_KEY = "pending_gate"
APPROVED_KEY = "approved_gate"
# Set by read_turn when Gemini could not be reached for this message.
MODEL_FAILED_KEY = "read_turn_failed"
# The steps that ask for an approval; a gate counts only while at one.
GATE_STAGES = ("data", "quality_warn")


class Route(enum.StrEnum):
    """Named routes used by conditional edges in `app/agent.py`."""

    SETUP = "setup"
    SETUPS = "setups"
    LOAD = "load"
    INTAKE = "intake"
    APPROVE = "approve"
    DECLINE = "decline"
    STATUS = "status"
    SAVE = "save"
    RETRY = "retry"
    HELP = "help"
    OK = "ok"
    ASK = "ask"
    DONE = "done"
    GO = "go"
    RUNNING = "running"
    DATA = "data"
    FORECAST = "forecast"


class Turn(BaseModel):
    """Structured classification of one user message."""

    intent: Literal[
        "answer",
        "approve",
        "decline",
        "new_forecast",
        "rerun_setup",
        "status",
        "save_setup",
        "help",
        "other",
    ] = "other"
    answer: str = Field(
        default="",
        description="One of the offered options, or the typed value.",
    )
    setup_name: str = Field(
        default="",
        description="Name of a saved setup to load or save.",
    )


# Intents each stage accepts, besides new_forecast, rerun_setup, status, help.
ACCEPTS: dict[str, set[str]] = {
    "setup": {"answer"},
    "setup_choice": {"answer", "new_forecast", "rerun_setup"},
    "intake": {"answer"},
    "data": {"approve", "decline", "answer"},
    "quality_warn": {"approve", "decline", "answer"},
    "forecast_running": {"status"},
    "forecast_done": {
        "approve",
        "decline",
        "save_setup",
        "answer",
    },
    "report_done": {
        "save_setup",
        "approve",
        "decline",
        "answer",
    },
}

STAGE_DESCRIPTIONS: dict[str, str] = {
    "setup": "checking deployment setup",
    "setup_choice": "choosing a saved setup or starting a new forecast",
    "intake": "answering forecast setup questions",
    "data": "preparing and checking the data source",
    "quality_warn": "reviewing data quality warnings",
    "forecast_running": "running the TimesFM forecast and baselines",
    "forecast_done": "forecast complete (ready for the report)",
    "report_done": "report delivered (you can save the setup or start a new forecast)",
}

TRANSIENT_RUN_KEYS = (
    "pending_question",
    "pending_gate",
    "approved_gate",
    "intake_answers",
    "intake_preview",
    "spec",
    "scan",
    "snapshot",
    "quality",
    "warn_reframes",
    "ask_test_window",
    "run_id",
    "run_outputs",
    "execution",
    "exec_facts",
    "reading",
    "reading_attempts",
    "reading_feedback",
    "report",
    "parse_attempts",
    "parse_feedback",
    # Set by a loaded setup or a previous command; a new forecast must not
    # inherit them.
    "previous_run",
    "saved_setup",
    "save_setup_name",
    "load_setup_name",
    "status_target",
)
SAVE_NAME_RE = re.compile(r"\b(?:as|named|called)\s+(.+)$", re.IGNORECASE)

# Errors whose text this recipe wrote for the user. The text of any other
# error may name hosts, paths or resources: it goes to the log, never to the
# chat (see error_text).
USER_ERRORS = (
    data_lib.DataError,
    spec_lib.SpecError,
    timesfm_model.TimesFMMissing,
)
ERROR_IN_LOG = "the details are in the service log"


def error_text(error: BaseException) -> str:
    """What the chat says about a failure. The caller logs the error."""
    if isinstance(error, USER_ERRORS):
        return str(error)
    if isinstance(error, google.auth.exceptions.RefreshError):
        return (
            "the Google sign-in has expired; sign in again with `gcloud auth "
            "application-default login`"
        )
    if isinstance(error, google.auth.exceptions.DefaultCredentialsError):
        return "no Google sign-in was found"
    if isinstance(error, api_exceptions.Forbidden):
        return f"permission was denied; {ERROR_IN_LOG}"
    if isinstance(error, api_exceptions.NotFound):
        return f"a Google Cloud resource was not found; {ERROR_IN_LOG}"
    return ERROR_IN_LOG


def parse_retry_limit() -> int:
    """Maximum retries when `read_turn` produces an invalid answer
    (PARSE_RETRY_LIMIT; no retry while it is not set)."""
    return settings.get().parse_retry_limit or 0


def reply(state: Any, text: str) -> None:
    """Appends one paragraph to this turn's reply buffer."""
    if not text:
        return
    state[REPLY_KEY] = [*(state.get(REPLY_KEY) or []), text]


def take_reply(state: Any) -> str:
    """Returns and clears this turn's reply buffer."""
    lines = state.get(REPLY_KEY) or []
    state[REPLY_KEY] = []
    return "\n\n".join(str(line) for line in lines if line) or "Done."


def spec_hash(spec: dict[str, Any] | None) -> str:
    """Canonical sha256 prefix for matching an approval gate to its spec."""
    if not spec:
        return ""
    payload = json.dumps(spec, sort_keys=True, default=str).encode("utf-8")
    return hashlib.sha256(payload).hexdigest()[:16]


def ask_approval(
    state: Any,
    gate: str,
    card: str,
    spec: dict[str, Any] | None = None,
    **details: Any,
) -> None:
    """Records a pending approval gate and adds its card to the reply.

    `details` are kept on the gate record (the scan's estimated bytes).
    """
    target_spec = spec if spec is not None else state.get("spec")
    state[GATE_KEY] = {
        **details,
        "gate": gate,
        "card": card,
        "spec_hash": spec_hash(target_spec),
        "turn": int(state.get("turn_count") or 0),
    }
    state[APPROVED_KEY] = None
    reply(state, card)


def _same_spec(record: dict[str, Any], spec: dict[str, Any] | None) -> bool:
    """True when a gate record was made for `spec`. A record without a hash,
    or no setup to compare it with, matches nothing."""
    expected = record.get("spec_hash") or ""
    return bool(expected and spec) and spec_hash(spec) == expected


def pending_gate_matches(
    state: Any, spec: dict[str, Any] | None = None
) -> bool:
    """True when a gate is pending for the active spec and the conversation
    is still at the step that asked for it."""
    gate = state.get(GATE_KEY)
    if not isinstance(gate, dict) or not gate.get("gate"):
        return False
    if state.get("stage") not in GATE_STAGES:
        return False
    return _same_spec(gate, spec if spec is not None else state.get("spec"))


def take_approval(
    state: Any, gate_name: str, spec: dict[str, Any] | None = None
) -> bool:
    """Consumes an approved gate for `gate_name` if it matches `spec`."""
    approved = state.get(APPROVED_KEY)
    if not isinstance(approved, dict):
        return False
    if approved.get("gate") != gate_name:
        return False
    if not _same_spec(
        approved, spec if spec is not None else state.get("spec")
    ):
        return False
    state[APPROVED_KEY] = None
    return True


def to_setup_choice(state: Any) -> None:
    """Leaves the current setup for the list of setups. An approval that was
    waiting is withdrawn, so a later "1" or "yes" cannot answer it."""
    state["stage"] = "setup_choice"
    state[GATE_KEY] = None
    state[APPROVED_KEY] = None
    state["warn_reframes"] = None


def reset_for_new_forecast(state: Any) -> None:
    """Clears per-run keys when starting a fresh forecast."""
    for key in TRANSIENT_RUN_KEYS:
        state[key] = None


def help_text(state: Any) -> str:
    """Builds a stage-aware help message."""
    stage = state.get("stage") or "setup"
    desc = STAGE_DESCRIPTIONS.get(stage, stage)
    gate = state.get(GATE_KEY)
    question = state.get("pending_question")
    lines = [f"Current step: **{stage}** ({desc})."]
    if isinstance(gate, dict) and gate.get("card"):
        lines.append(
            "An approval is waiting for your **yes** (approve) or **no** "
            "(decline):\n" + str(gate["card"])
        )
    elif isinstance(question, dict) and question.get("text"):
        lines.append(str(question["text"]))
        opts = question.get("options") or []
        if opts:
            lines.extend(f"  {i + 1}. {opt}" for i, opt in enumerate(opts))
    else:
        lines.append(
            "You can say:\n"
            "- **new forecast** to configure a new forecast\n"
            "- **saved setups** or **rerun <name>** to use a saved setup\n"
            "- **status** to check the current forecast run\n"
            "- **save setup as <name>** (after a report) to save the setup"
        )
    return "\n".join(lines)


def matches_option(answer: str, options: list[str]) -> str | None:
    """Maps a number ('1', '2') or case-insensitive prefix/substring to an option."""
    cleaned = answer.strip()
    if not cleaned or not options:
        return None
    if cleaned.isdigit():
        idx = int(cleaned) - 1
        # A number is an option number only, never part of an option's text
        # ("0" must not match "Balanced (1.0 - equal weight)").
        return options[idx] if 0 <= idx < len(options) else None
    low = cleaned.lower()
    for opt in options:
        if opt.lower() == low:
            return opt
    for opt in options:
        if low in opt.lower() or opt.lower().startswith(low):
            return opt
    return None


def numbered(options: list[str]) -> str:
    """Options as a numbered list, one per line."""
    return "\n".join(f"  {i + 1}. {opt}" for i, opt in enumerate(options))


def out_of_range_number(answer: str, question: dict[str, Any]) -> bool:
    """True for an option number that the pending question doesn't have.

    Questions that take a typed number (the horizon) set `free_number`.
    """
    opts = question.get("options") or []
    cleaned = answer.strip()
    return (
        bool(opts)
        and cleaned.isdigit()
        and not question.get("free_number")
        and not 1 <= int(cleaned) <= len(opts)
    )


def ask_again_for_option(state: Any, answer: str, question: dict) -> Event:
    """Re-asks the pending question after an option number it doesn't have."""
    opts = question.get("options") or []
    reply(
        state,
        f"{answer.strip()} is not one of the options. Pick a number from 1 to "
        f"{len(opts)}:\n{numbered(opts)}",
    )
    return Event(route=Route.HELP, output={"invalid_option": answer.strip()})


def setup_name_from_text(text: str) -> str:
    """The name in 'save setup as <name>'; empty when no name was given."""
    m = SAVE_NAME_RE.search(text or "")
    return m.group(1).strip(" .!\"'`") if m else ""


def route_turn(node_input: Any, ctx: Context) -> Event:
    """Picks the next node from the parsed `Turn` and `ctx.state['stage']`."""
    state = ctx.state
    # When Gemini could not be reached for this message, asking it to read
    # the message again would only fail again.
    model_failed = bool(state.get(MODEL_FAILED_KEY))
    state[MODEL_FAILED_KEY] = None
    event = _route(node_input, state, retry_allowed=not model_failed)
    if event.actions.route != Route.RETRY:
        # The message is dealt with: nothing of how it was read carries over
        # to the next one.
        state["parse_attempts"] = 0
        state["parse_feedback"] = None
    return event


def _route(node_input: Any, state: Any, retry_allowed: bool) -> Event:
    state["turn_count"] = int(state.get("turn_count") or 0) + 1

    try:
        if isinstance(node_input, Turn):
            turn = node_input
        elif isinstance(node_input, dict):
            turn = Turn.model_validate(node_input)
        elif isinstance(node_input, str) and node_input.strip().startswith("{"):
            turn = Turn.model_validate_json(node_input)
        else:
            turn = Turn(intent="other", answer=str(node_input or ""))
    except Exception as exc:
        attempts = int(state.get("parse_attempts") or 0)
        if retry_allowed and attempts < parse_retry_limit():
            state["parse_attempts"] = attempts + 1
            state["parse_feedback"] = f"Invalid Turn schema: {exc}"
            # read_turn reads the user's own words again; the problem goes in
            # parse_feedback, never in its input.
            return Event(
                route=Route.RETRY,
                output=str(state.get("last_user_text") or ""),
            )
        reply(state, help_text(state))
        return Event(route=Route.HELP, output={"intent": "help"})

    # Always run check_setup first until setup_ok is True.
    if not state.get("setup_ok"):
        state["stage"] = "setup"
        return Event(route=Route.SETUP, output=turn.model_dump())

    stage = state.get("stage") or "setup_choice"

    # Global intents accepted in any stage after setup.
    if turn.intent == "help":
        reply(state, help_text(state))
        return Event(route=Route.HELP, output=turn.model_dump())

    if turn.intent == "new_forecast":
        reset_for_new_forecast(state)
        state["stage"] = "intake"
        return Event(route=Route.INTAKE, output=turn.model_dump())

    if turn.intent == "rerun_setup":
        name = turn.setup_name.strip()
        if not name:
            # The answer names a setup only when it is one; anything else
            # ("what are my saved forecasts?") lists them.
            known = {n.lower(): n for n in state.get("setup_names") or []}
            name = known.get(turn.answer.strip().lower(), "")
        if name and name.lower() not in ("saved setups", "list", "setups"):
            reset_for_new_forecast(state)
            state["load_setup_name"] = name
            return Event(route=Route.LOAD, output=turn.model_dump())
        to_setup_choice(state)
        return Event(route=Route.SETUPS, output=turn.model_dump())

    if turn.intent == "status":
        if turn.setup_name:
            state["status_target"] = turn.setup_name
        return Event(route=Route.STATUS, output=turn.model_dump())

    # Approval gates: approve and decline require a matching pending gate.
    if turn.intent in ("approve", "decline"):
        if not pending_gate_matches(state):
            state[GATE_KEY] = None
            reply(
                state,
                "There is nothing waiting for a yes or no right now.\n\n"
                + help_text(state),
            )
            return Event(route=Route.HELP, output=turn.model_dump())
        return Event(
            route=Route.APPROVE if turn.intent == "approve" else Route.DECLINE,
            output=turn.model_dump(),
        )

    # A gate stays open until it is answered; only a gate that no longer
    # matches the active spec is dropped.
    if state.get(GATE_KEY) and not pending_gate_matches(state):
        state[GATE_KEY] = None

    accepted = ACCEPTS.get(stage, set())
    if turn.intent not in accepted:
        if stage in ("setup", "setup_choice"):
            to_setup_choice(state)
            return Event(route=Route.SETUPS, output=turn.model_dump())
        if stage == "intake" and turn.intent == "save_setup":
            # A command, not an answer to the question: say why it can't run
            # yet instead of retrying it as an answer.
            reply(
                state,
                "There is no forecast setup to save yet; finish this setup "
                "first, or say **saved setups** to rerun one.\n\n"
                f"{help_text(state)}",
            )
            return Event(route=Route.HELP, output=turn.model_dump())
        if stage == "intake" and (turn.answer or state.get("last_user_text")):
            turn = Turn(
                intent="answer",
                answer=turn.answer or str(state.get("last_user_text") or ""),
                setup_name=turn.setup_name,
            )
        else:
            reply(state, help_text(state))
            return Event(route=Route.HELP, output=turn.model_dump())

    # Stage-specific routing.
    if stage == "setup":
        to_setup_choice(state)
        return Event(route=Route.SETUPS, output=turn.model_dump())

    if stage == "setup_choice":
        ans = (turn.setup_name or turn.answer).strip()
        question = state.get("pending_question") or {}
        opts = question.get("options") or []
        if out_of_range_number(ans, question):
            return ask_again_for_option(state, ans, question)
        # A listed choice comes first (its number, its text or part of it):
        # a setup named "new-york-sales" is a setup, not a new forecast.
        chosen = matches_option(ans, opts) or ans
        if chosen.lower().startswith("run saved setup:"):
            name = chosen.split(":", 1)[1].strip()
        elif chosen in opts or not ans or "new" in ans.lower():
            name = ""  # "Start a new forecast", or words that ask for one
        else:
            name = ans  # a setup named in the user's own words
        reset_for_new_forecast(state)
        if not name:
            state["stage"] = "intake"
            return Event(route=Route.INTAKE, output=turn.model_dump())
        state["load_setup_name"] = name
        return Event(route=Route.LOAD, output=turn.model_dump())

    if stage == "intake":
        question = state.get("pending_question") or {}
        opts = question.get("options") or []
        strict = bool(question.get("strict_options"))
        ans = turn.answer.strip()
        if out_of_range_number(ans, question):
            return ask_again_for_option(state, ans, question)
        if strict and opts:
            matched = matches_option(ans, opts)
            if matched is None:
                attempts = int(state.get("parse_attempts") or 0)
                if retry_allowed and attempts < parse_retry_limit():
                    state["parse_attempts"] = attempts + 1
                    state["parse_feedback"] = (
                        f"Answer {ans!r} is not one of the options: {opts}"
                    )
                    # read_turn reads the user's own words again, with the
                    # problem in parse_feedback.
                    return Event(
                        route=Route.RETRY,
                        output=str(state.get("last_user_text") or ans),
                    )
                reply(
                    state,
                    "Please pick one of the listed options:\n" + numbered(opts),
                )
                return Event(route=Route.HELP, output=turn.model_dump())
            turn = Turn(
                intent="answer",
                answer=matched,
                setup_name=turn.setup_name,
            )
        state["last_turn_answer"] = turn.answer
        return Event(route=Route.INTAKE, output=turn.model_dump())

    if stage in ("data", "quality_warn") and turn.intent == "answer":
        # User selected a reframe option after a scan cap refusal or STOP.
        question = state.get("pending_question") or {}
        if out_of_range_number(turn.answer, question):
            return ask_again_for_option(state, turn.answer, question)
        state["last_turn_answer"] = turn.answer
        return Event(route=Route.INTAKE, output=turn.model_dump())

    if turn.intent == "save_setup":
        state["save_setup_name"] = turn.setup_name.strip() or (
            setup_name_from_text(turn.answer)
        )
        return Event(route=Route.SAVE, output=turn.model_dump())

    if stage in ("forecast_done", "report_done"):
        low = (turn.answer or "").lower()
        if "save" in low or turn.setup_name:
            state["save_setup_name"] = turn.setup_name.strip() or (
                setup_name_from_text(turn.answer)
            )
            return Event(route=Route.SAVE, output=turn.model_dump())
        if "new" in low:
            reset_for_new_forecast(state)
            state["stage"] = "intake"
            return Event(route=Route.INTAKE, output=turn.model_dump())

    reply(state, help_text(state))
    return Event(route=Route.HELP, output=turn.model_dump())
