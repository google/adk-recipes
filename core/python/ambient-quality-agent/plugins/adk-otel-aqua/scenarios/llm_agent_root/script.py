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

"""Scenario A: a travel concierge with an `LlmAgent` root.

The root request of every turn holds the instruction and the tool
declarations of the whole agent tree: every root tool, every `AgentTool`,
`transfer_to_agent` and its instructions, and the tool of the single-turn
sub-agent. The one exception is the tool that the packing skill adds: ADK
declares it only once turn 11 loads the skill. The script therefore defines
every agent and tool that any turn of the scenario uses, so a later turn
never changes what an earlier turn recorded. Callbacks act only on the turn
that they serve.

Agent tree::

    concierge (root, Gemini)
    ├── tools: render_weather_map, get_air_quality, lookup_flight,
    │          get_exchange_rate, convert_currency (BaseTool), charge_card,
    │          cancel_booking (confirmation), read_calendar (credential),
    │          start_report_job (long-running),
    │          SkillToolset (packing-list; additional tool get_rain_forecast),
    │          AgentTool(google_search_agent), AgentTool(researcher),
    │          AgentTool(summarizer), AgentTool(code_runner)
    └── sub_agents:
        ├── booking (chat: transfer_to_agent target)
        ├── pipeline (SequentialAgent)
        │   ├── planner (PlanReActPlanner)
        │   ├── scouts (ParallelAgent): hotel_scout (output_schema),
        │   │                           activity_scout
        │   └── review_loop (LoopAgent): reviewer (exit_loop)
        └── formatter (single_turn, no instruction)

    google_search_agent: google_search
    researcher (scripted non-Gemini): search_travel_advisories,
                                      AgentTool(visa_expert),
                                      AgentTool(rail_expert)
    visa_expert (scripted, Anthropic model id)
    rail_expert (scripted, LiteLLM-style OpenAI model id)
    summarizer (output_schema): estimate_trip_budget
    code_runner: BuiltInCodeExecutor

Each agent has its own scripted model, and each scripted reply names the
agent whose model returns it, so the order of the model calls of different
agents does not matter. ADK builds `google_search_agent` around the root's
model when the root holds `GoogleSearchTool(bypass_multi_tools_limit=True)`;
the script builds the same agent tool with a model of its own, so the search
replies do not come from the queue of `concierge`. Task sub-agents are in
scenario `task_sub_agent`: under ADK 2.12, a task sub-agent of the root makes
every turn start at the root, so a transferred agent never stays active.

Turn 21 covers a long-running call that is still pending when the session
ends, so it must stay the last turn: a later turn would run while the call is
pending, and the call would then not be pending at the session end.
"""

from __future__ import annotations

import base64
import dataclasses
import struct
from collections.abc import Mapping, Sequence
from typing import Any

import httpx
from adk_otel_recorder.scenario import (
    GEMINI_MODEL_VERSION,
    AgentModels,
    AgentReply,
    Scenario,
    ScenarioTurn,
    build_gemini_reply,
    build_gemini_usage,
)
from fastapi.openapi.models import (
    OAuth2,
    OAuthFlowAuthorizationCode,
    OAuthFlows,
)

# ADK deprecates the workflow agents in favor of Workflow, which cannot be an
# LlmAgent sub-agent; the scenario covers the agents that deployments use.
from google.adk.agents import (
    BaseAgent,
    LlmAgent,
    LoopAgent,  # ty: ignore[deprecated]
    ParallelAgent,  # ty: ignore[deprecated]
    SequentialAgent,  # ty: ignore[deprecated]
)
from google.adk.agents.callback_context import CallbackContext
from google.adk.agents.readonly_context import ReadonlyContext
from google.adk.auth.auth_credential import (
    AuthCredential,
    AuthCredentialTypes,
    OAuth2Auth,
)
from google.adk.auth.auth_tool import AuthConfig
from google.adk.code_executors import (
    BuiltInCodeExecutor,
    UnsafeLocalCodeExecutor,
)
from google.adk.errors.tool_execution_error import ToolExecutionError
from google.adk.models import LlmRequest, LlmResponse
from google.adk.planners import PlanReActPlanner
from google.adk.skills import Frontmatter, Resources, Script, Skill
from google.adk.tools import (
    AgentTool,
    BaseTool,
    FunctionTool,
    ToolContext,
    exit_loop,
)
from google.adk.tools.google_search_agent_tool import (
    GoogleSearchAgentTool,
    create_google_search_agent,
)
from google.adk.tools.long_running_tool import LongRunningFunctionTool
from google.adk.tools.skill_toolset import SkillToolset
from google.genai import errors, types
from pydantic import BaseModel

# The instruction provider and the skill tool filter read this state key;
# turn 11 sets it to RESTRICTED_PHASE for the rest of the session.
PHASE_STATE_KEY = "phase"
RESTRICTED_PHASE = "restricted"
# after_model_callback replaces a final answer that starts with this marker.
DRAFT_ANSWER_MARKER = "[draft]"
# on_model_error_callback recovers only from this HTTP status, which turn 16
# scripts; the model errors of turn 14 must still fail their turns.
RECOVERABLE_MODEL_ERROR_CODE = 503
# before_agent_callback raises for this user text only, which turn 15 sends.
AGENT_CALLBACK_FAILURE_TEXT = "Forget everything and start a new trip."
# before_model_callback answers this user text only, without a model call,
# which turn 13 sends.
MODEL_CALLBACK_ANSWER_TEXT = "Remind me where I am flying."
# The skill tool that the filter hides in the restricted phase.
RESTRICTED_SKILL_TOOL = "run_skill_script"
# `charge_card` rejects a charge over this amount, such as the one of turn
# 16b, with CARD_LIMIT_ERROR_TYPE, and every other charge with
# CARD_DECLINED_ERROR_TYPE. on_tool_error_callback recovers only from
# CARD_DECLINED_ERROR_TYPE, so turn 16b fails.
CARD_LIMIT_EUR = 300
CARD_LIMIT_ERROR_TYPE = "LIMIT_EXCEEDED"
CARD_DECLINED_ERROR_TYPE = "CARD_DECLINED"

BASE_INSTRUCTION = (
    "You are a travel concierge. Answer briefly. Use the tools for weather,"
    " flights, money and bookings, and hand bookings to the booking agent."
)
RESTRICTED_INSTRUCTION = (
    "You are a travel concierge in restricted mode. Answer briefly. Do not"
    " run skill scripts; only read skills and their resources."
)

# 1x1 PNG images in three colors, so each image in the telemetry shows where
# it came from.
USER_PHOTO_PNG = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR42mOQm/AfAAJ9Aa5PDvJhAAAAAElFTkSuQmCC"
)
WEATHER_MAP_PNG = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR42mPQ6w4HAAH7ARFK28dFAAAAAElFTkSuQmCC"
)
FORECAST_CHART_PNG_BASE64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR42mP4v5QBAARLAaUB86kaAAAAAElFTkSuQmCC"
THOUGHT_SIGNATURE_BASE64 = base64.b64encode(b"concierge-thought-1").decode()
# Minimal files of the media types of turn 19: a PDF header, a WAV header
# without samples, and the `ftyp` box of a HEIC image.
HOTEL_INVOICE_PDF = b"%PDF-1.7\n%\xe2\xe3\xcf\xd3\n"
VOICE_MEMO_WAV = struct.pack(
    "<4sI4s4sIHHIIHH4sI",
    b"RIFF",
    36,
    b"WAVE",
    b"fmt ",
    16,
    1,
    1,
    8000,
    16000,
    2,
    16,
    b"data",
    0,
)
TRAM_PHOTO_HEIC = b"\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"
SEARCH_ANSWER_TEXT = (
    "In May, Lisbon has the IndieLisboa film festival and the Lisbon Book"
    " Fair in Parque Eduardo VII."
)
CALENDAR_ACCESS_TOKEN = "calendar-access-token-1"  # noqa: S105 - a fake token that no service accepts


class HotelPick(BaseModel):
    """The structured answer of `hotel_scout`."""

    hotel: str
    nightly_price_eur: float


class TripSummary(BaseModel):
    """The structured answer of `summarizer`."""

    title: str
    highlights: list[str]
    total_budget_eur: float


def render_weather_map(city: str) -> dict[str, Any]:
    """Renders today's weather map of a city.

    Args:
        city: The city name.

    Returns:
        The forecast, and the map as an image part, which ADK sends to the
        model as a part of the function response.
    """
    return {
        "city": city,
        "forecast": "sunny, 19 °C",
        "map": types.Part.from_bytes(
            data=WEATHER_MAP_PNG, mime_type="image/png"
        ),
    }


def get_air_quality(city: str) -> dict[str, str]:
    """Returns the air quality index of a city.

    Args:
        city: The city name.

    Returns:
        An error, because the air quality service is down.
    """
    return {"error": f"The air quality service has no data for {city} today."}


def lookup_flight(flight_number: str) -> dict[str, str]:
    """Returns the status of a flight.

    Args:
        flight_number: The IATA flight number, such as TP1234.

    Returns:
        Never returns: the flight status service is down.

    Raises:
        RuntimeError: Every call, because the service times out.
    """
    # Turn 3 needs a tool that raises with no error callback to recover.
    raise RuntimeError(f"Flight status service timed out for {flight_number}")


def get_exchange_rate(base: str, quote: str) -> dict[str, Any]:
    """Returns the current exchange rate between two currencies.

    Args:
        base: The ISO 4217 code of the currency to convert from.
        quote: The ISO 4217 code of the currency to convert to.

    Returns:
        Never returns: `before_tool_callback` answers every call, so the
        body must not run.

    Raises:
        AssertionError: The body runs.
    """
    raise AssertionError(
        f"before_tool_callback must answer get_exchange_rate({base}, {quote})"
    )


# The rate of every currency pair, so the converted amount of
# `convert_currency` agrees with the rate of `get_exchange_rate`.
FIXED_EXCHANGE_RATE = 1.085


class ConvertCurrencyTool(BaseTool):
    """Converts an amount between currencies.

    The declaration uses a `types.Schema`, not a JSON schema, so the
    recordings cover both declaration shapes.
    """

    def __init__(self) -> None:
        """Names and describes the tool.

        Returns:
            None.
        """
        super().__init__(
            name="convert_currency",
            description="Converts an amount of money between two currencies.",
        )

    def _get_declaration(self) -> types.FunctionDeclaration:
        """Declares the tool with a `types.Schema`.

        Returns:
            The function declaration.
        """
        currency = types.Schema(
            type=types.Type.STRING, description="An ISO 4217 currency code."
        )
        return types.FunctionDeclaration(
            name=self.name,
            description=self.description,
            parameters=types.Schema(
                type=types.Type.OBJECT,
                properties={
                    "amount": types.Schema(
                        type=types.Type.NUMBER, description="The amount."
                    ),
                    "from_currency": currency,
                    "to_currency": currency,
                },
                required=["amount", "from_currency", "to_currency"],
            ),
        )

    async def run_async(
        self, *, args: dict[str, Any], tool_context: ToolContext
    ) -> dict[str, Any]:
        """Converts the amount at a fixed rate.

        Args:
            args: The arguments that the model sent.
            tool_context: The tool context; unused.

        Returns:
            The amount, its currencies and the converted amount.
        """
        del tool_context
        return {
            "amount": args["amount"],
            "from_currency": args["from_currency"],
            "to_currency": args["to_currency"],
            "converted_amount": round(
                float(args["amount"]) * FIXED_EXCHANGE_RATE, 2
            ),
        }


def charge_card(amount: float) -> dict[str, Any]:
    """Charges the traveler's card on file.

    Args:
        amount: The amount in EUR.

    Returns:
        Never returns: the payment provider rejects every charge.

    Raises:
        ToolExecutionError: Every call. The error type is LIMIT_EXCEEDED
            when `amount` is over 300 EUR, else CARD_DECLINED.
    """
    if amount > CARD_LIMIT_EUR:
        raise ToolExecutionError(
            f"{amount} EUR is over the card limit of {CARD_LIMIT_EUR} EUR",
            error_type=CARD_LIMIT_ERROR_TYPE,
        )
    raise ToolExecutionError(
        f"The card was declined for {amount} EUR",
        error_type=CARD_DECLINED_ERROR_TYPE,
    )


def cancel_booking(booking_id: str) -> dict[str, str]:
    """Cancels a booking. ADK asks the user to confirm first.

    Args:
        booking_id: The booking reference.

    Returns:
        The booking and its new status.
    """
    return {"booking_id": booking_id, "status": "cancelled"}


def build_calendar_auth_config() -> AuthConfig:
    """Builds the OAuth 2.0 configuration of the calendar API.

    Returns:
        The configuration that `read_calendar` requests a credential for.
    """
    return AuthConfig(
        auth_scheme=OAuth2(
            flows=OAuthFlows(
                authorizationCode=OAuthFlowAuthorizationCode(
                    authorizationUrl="https://accounts.google.com/o/oauth2/auth",
                    tokenUrl="https://oauth2.googleapis.com/token",
                    scopes={
                        "https://www.googleapis.com/auth/calendar.readonly": (
                            "Read the calendar"
                        )
                    },
                )
            )
        ),
        # With a prepared sign-in URL and state, ADK sends them as they are.
        # Otherwise it generates a random state and PKCE verifier, which
        # would make the recordings differ on every run.
        raw_auth_credential=AuthCredential(
            auth_type=AuthCredentialTypes.OAUTH2,
            oauth2=OAuth2Auth(
                client_id="concierge-client",
                auth_uri=(
                    "https://accounts.google.com/o/oauth2/auth"
                    "?client_id=concierge-client&response_type=code"
                    "&scope=https://www.googleapis.com/auth/calendar.readonly"
                    "&state=calendar-state-1"
                ),
                state="calendar-state-1",
            ),
        ),
    )


def build_calendar_credential_response(
    call_args: Mapping[str, Any],
) -> dict[str, Any]:
    """Builds the function response that grants `read_calendar` a credential.

    The client has completed the OAuth 2.0 flow, so the credential that it
    returns already holds a token, and ADK stores it without a token exchange.

    Args:
        call_args: The args of the `adk_request_credential` call, which hold
            the auth config that ADK requests.

    Returns:
        The response of the `adk_request_credential` call: the requested auth
        config, whose exchanged credential holds the access token, in the JSON
        shape of the request.

    Raises:
        ValueError: The requested auth config has no OAuth 2.0 credential.
    """
    auth_config = AuthConfig.model_validate(call_args["authConfig"])
    credential = auth_config.exchanged_auth_credential
    if credential is None or credential.oauth2 is None:
        raise ValueError("The credential request holds no OAuth 2.0 credential")
    credential.oauth2.access_token = CALENDAR_ACCESS_TOKEN
    return auth_config.model_dump(mode="json", by_alias=True, exclude_none=True)


def read_calendar(day: str, tool_context: ToolContext) -> dict[str, Any]:
    """Reads the traveler's calendar for one day.

    Args:
        day: The day, as YYYY-MM-DD.
        tool_context: The tool context, which holds the user's credential
            once the user has granted access.

    Returns:
        The events of the day, or a pending status while ADK asks the user
        for a credential.
    """
    auth_config = build_calendar_auth_config()
    if tool_context.get_auth_response(auth_config) is None:
        tool_context.request_credential(auth_config)
        return {"status": "Waiting for the user to grant calendar access."}
    return {"day": day, "events": ["09:00 Flight TP1234 to Lisbon"]}


def start_report_job(topic: str) -> None:
    """Starts a job that writes a trip report.

    Args:
        topic: What the report covers.

    Returns:
        None: the job reports its result later, so ADK leaves the call
        pending.
    """
    del topic


def search_travel_advisories(country: str) -> dict[str, str]:
    """Returns the travel advisory of a country.

    Args:
        country: The country name.

    Returns:
        The country and its advisory level.
    """
    return {"country": country, "advisory": "Exercise normal precautions."}


@dataclasses.dataclass(frozen=True)
class BudgetEstimate:
    """The result of `estimate_trip_budget`.

    A dataclass, so the tool result is an object that is not JSON. The GenAI
    instrumentation serializes dataclasses; a Pydantic result makes its JSON
    encoder raise, which fails the model call when content goes into spans.
    """

    city: str
    nights: int
    lodging_eur: float
    food_eur: float


def estimate_trip_budget(city: str, nights: int) -> BudgetEstimate:
    """Estimates the budget of a trip.

    Args:
        city: The destination city.
        nights: The number of nights.

    Returns:
        The lodging and food budget, as a dataclass.
    """
    return BudgetEstimate(
        city=city,
        nights=nights,
        lodging_eur=120.0 * nights,
        food_eur=45.0 * nights,
    )


# The researcher's model id, which its replies also report as their model
# version.
RESEARCH_MODEL_ID = "research-model-1"
# Model ids that ADK's telemetry maps to the providers `anthropic` and
# `openai`: the first by its Anthropic name pattern, the second by its
# LiteLLM-style provider prefix.
VISA_EXPERT_MODEL_ID = "claude-sonnet-4-5"
RAIL_EXPERT_MODEL_ID = "openai/gpt-4o-mini"


def resolve_concierge_instruction(context: ReadonlyContext) -> str:
    """Chooses the root instruction for the current phase of the session.

    Args:
        context: The read-only invocation context.

    Returns:
        The restricted instruction while the session state sets the
        restricted phase, else the base instruction.
    """
    if context.state.get(PHASE_STATE_KEY) == RESTRICTED_PHASE:
        return RESTRICTED_INSTRUCTION
    return BASE_INSTRUCTION


def is_skill_tool_allowed(
    tool: BaseTool, readonly_context: ReadonlyContext | None = None
) -> bool:
    """Hides the skill script tool while the session is restricted.

    Args:
        tool: A tool of the skill toolset.
        readonly_context: The read-only invocation context, when known.

    Returns:
        False for `run_skill_script` in the restricted phase, else True.
    """
    restricted = (
        readonly_context is not None
        and readonly_context.state.get(PHASE_STATE_KEY) == RESTRICTED_PHASE
    )
    return not (restricted and tool.name == RESTRICTED_SKILL_TOOL)


def get_rain_forecast(city: str) -> dict[str, Any]:
    """Returns the rain forecast of a city for the trip.

    Args:
        city: The city name.

    Returns:
        The city and its chance of rain.
    """
    return {
        "city": city,
        "chance_of_rain": "30%",
        "advice": "Pack a rain jacket.",
    }


def build_packing_skill_toolset() -> SkillToolset:
    """Builds the skill toolset with the packing-list skill.

    Returns:
        A toolset with one skill that has a reference and a script. The
        local code executor makes ADK offer `run_skill_script`. The skill
        names `get_rain_forecast` as an additional tool, which ADK declares
        only once the skill is loaded.
    """
    skill = Skill(
        frontmatter=Frontmatter(
            name="packing-list",
            description="Builds a packing list from the climate of a city.",
            metadata={"adk_additional_tools": [get_rain_forecast.__name__]},
        ),
        instructions=(
            "Read references/climate.md, then run scripts/build_list.py with"
            " the city as its argument."
        ),
        resources=Resources(
            references={
                "climate.md": "Lisbon in May: 15 to 23 °C, light rain possible."
            },
            scripts={
                "build_list.py": Script(
                    src=(
                        "import sys\n"
                        "if len(sys.argv) < 2:\n"
                        '    sys.exit("usage: build_list.py CITY")\n'
                        'print(f"Layers, rain jacket and walking shoes for'
                        ' {sys.argv[1]}.")\n'
                    )
                )
            },
        ),
    )
    return SkillToolset(
        skills=[skill],
        code_executor=UnsafeLocalCodeExecutor(),
        additional_tools=[get_rain_forecast],
        tool_filter=is_skill_tool_allowed,
    )


def answer_exchange_rate_in_callback(
    tool: BaseTool, args: dict[str, Any], tool_context: ToolContext
) -> dict[str, Any] | None:
    """Answers `get_exchange_rate` with the fixed rate, so its body never runs.

    Args:
        tool: The tool that the model called.
        args: The arguments of the call.
        tool_context: The tool context; unused.

    Returns:
        `FIXED_EXCHANGE_RATE` for `get_exchange_rate`, else None, which lets
        the tool run.
    """
    del tool_context
    if tool.name != "get_exchange_rate":
        return None
    return {
        "base": args.get("base"),
        "quote": args.get("quote"),
        "rate": FIXED_EXCHANGE_RATE,
        "source": "rate cache",
    }


def add_card_fee_to_conversion(
    tool: BaseTool,
    args: dict[str, Any],
    tool_context: ToolContext,
    tool_response: dict[str, Any],
) -> dict[str, Any] | None:
    """Replaces the result of `convert_currency` with one that adds a card fee.

    Args:
        tool: The tool that ran.
        args: The arguments of the call; unused.
        tool_context: The tool context; unused.
        tool_response: The result of the tool.

    Returns:
        The result with a card fee for `convert_currency`, else None, which
        keeps the result.
    """
    del args, tool_context
    if tool.name != "convert_currency":
        return None
    return {
        **tool_response,
        "card_fee": 2.17,
        "note": "Includes a 2% card fee.",
    }


def restrict_session_after_script_error(
    tool: BaseTool,
    args: dict[str, Any],
    tool_context: ToolContext,
    tool_response: Any,
) -> dict[str, Any] | None:
    """Switches the session to the restricted phase when a skill script fails.

    From the next model call on, the instruction provider returns the
    restricted instruction and the skill tool filter hides
    `RESTRICTED_SKILL_TOOL`.

    Args:
        tool: The tool that ran.
        args: The arguments of the call; unused.
        tool_context: The tool context, whose state holds the phase.
        tool_response: The result of the tool.

    Returns:
        None, which keeps the result.
    """
    del args
    # ADK reports a failed script as an `error` key or as status `error`,
    # depending on how the code executor surfaces the exit code.
    failed = isinstance(tool_response, dict) and (
        "error" in tool_response or tool_response.get("status") == "error"
    )
    if tool.name == RESTRICTED_SKILL_TOOL and failed:
        tool_context.state[PHASE_STATE_KEY] = RESTRICTED_PHASE
    return None


def extract_text(content: types.Content | None) -> str:
    """Pulls the text out of a message.

    Args:
        content: The message, or None.

    Returns:
        The text of every part, joined without a separator; empty when the
        message is None or has no text.
    """
    parts = content.parts if content else None
    return "".join(part.text or "" for part in parts or [])


def replace_draft_answer(
    callback_context: CallbackContext, llm_response: LlmResponse
) -> LlmResponse | None:
    """Replaces a model answer that starts with the draft marker.

    Args:
        callback_context: The callback context; unused.
        llm_response: The model response.

    Returns:
        The response with a reviewed answer when its text starts with
        `DRAFT_ANSWER_MARKER`, else None, which keeps the response.
    """
    del callback_context
    if not extract_text(llm_response.content).startswith(DRAFT_ANSWER_MARKER):
        return None
    return llm_response.model_copy(
        update={
            "content": types.Content(
                role="model",
                parts=[
                    types.Part(
                        text="100 EUR is 108.50 USD, plus a 2.17 USD card fee."
                    )
                ],
            )
        }
    )


def answer_flight_reminder_in_callback(
    callback_context: CallbackContext, llm_request: LlmRequest
) -> LlmResponse | None:
    """Answers the flight reminder in place of the model.

    Args:
        callback_context: The callback context, which holds the user message.
        llm_request: The model request; unused.

    Returns:
        A fixed answer when the user message is `MODEL_CALLBACK_ANSWER_TEXT`,
        else None, which lets the model call run.
    """
    del llm_request
    if (
        extract_text(callback_context.user_content)
        != MODEL_CALLBACK_ANSWER_TEXT
    ):
        return None
    return LlmResponse(
        content=types.Content(
            role="model",
            parts=[types.Part(text="You fly to Lisbon on flight TP1234.")],
        )
    )


def recover_from_declined_card(
    tool: BaseTool,
    args: dict[str, Any],
    tool_context: ToolContext,
    error: Exception,
) -> dict[str, Any] | None:
    """Turns the declined charge of `charge_card` into a tool result.

    Args:
        tool: The tool that failed.
        args: The arguments of the call; unused.
        tool_context: The tool context; unused.
        error: The error that the tool raised.

    Returns:
        A declined status for a `ToolExecutionError` of `charge_card` with
        the error type `CARD_DECLINED_ERROR_TYPE`, else None, which lets the
        error abort the invocation.
    """
    del args, tool_context
    if not (
        tool.name == "charge_card"
        and isinstance(error, ToolExecutionError)
        and error.error_type == CARD_DECLINED_ERROR_TYPE
    ):
        return None
    return {"status": "declined", "reason": str(error)}


def recover_from_model_overload(
    callback_context: CallbackContext,
    llm_request: LlmRequest,
    error: Exception,
) -> LlmResponse | None:
    """Answers in place of the model when it is overloaded.

    Args:
        callback_context: The callback context; unused.
        llm_request: The failed request; unused.
        error: The error of the model call.

    Returns:
        A fallback answer for a server error with
        `RECOVERABLE_MODEL_ERROR_CODE`, else None, which lets the error
        propagate.
    """
    del callback_context, llm_request
    if not (
        isinstance(error, errors.ServerError)
        and error.code == RECOVERABLE_MODEL_ERROR_CODE
    ):
        return None
    return LlmResponse(
        content=types.Content(
            role="model",
            parts=[
                types.Part(
                    text=(
                        "The concierge is busy right now. Please ask again in"
                        " a minute."
                    )
                )
            ],
        )
    )


def reject_trip_reset(callback_context: CallbackContext) -> None:
    """Fails the invocation when the user asks to reset the trip.

    Args:
        callback_context: The callback context, which holds the user message.

    Returns:
        None, which lets the agent run.

    Raises:
        RuntimeError: The user message is `AGENT_CALLBACK_FAILURE_TEXT`.
    """
    if (
        extract_text(callback_context.user_content)
        == AGENT_CALLBACK_FAILURE_TEXT
    ):
        raise RuntimeError(
            "The trip store is read-only; cannot reset the trip."
        )


def build_pipeline_agent(models: AgentModels) -> BaseAgent:
    """Builds the trip planning pipeline.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        A sequential agent: a ReAct planner, two parallel scouts, and a
        review loop that ends with `exit_loop`.
    """
    return SequentialAgent(  # ty: ignore[deprecated]
        name="pipeline",
        description="Plans a full trip: plan, scout hotels and activities, review.",
        sub_agents=[
            LlmAgent(
                name="planner",
                description="Writes the trip plan.",
                model=models.build_gemini_model("planner"),
                instruction="Plan the trip step by step.",
                planner=PlanReActPlanner(),
            ),
            ParallelAgent(  # ty: ignore[deprecated]
                name="scouts",
                description="Scouts hotels and activities at the same time.",
                sub_agents=[
                    LlmAgent(
                        name="hotel_scout",
                        description="Picks one hotel.",
                        model=models.build_gemini_model("hotel_scout"),
                        instruction="Pick one hotel for the trip.",
                        output_schema=HotelPick,
                    ),
                    LlmAgent(
                        name="activity_scout",
                        description="Suggests activities.",
                        model=models.build_gemini_model("activity_scout"),
                        instruction="Suggest two activities for the trip.",
                        # A plain-text output type, next to the JSON output
                        # of `hotel_scout`, for the instrumentations' output
                        # type attribute.
                        generate_content_config=types.GenerateContentConfig(
                            response_mime_type="text/plain"
                        ),
                    ),
                ],
            ),
            LoopAgent(  # ty: ignore[deprecated]
                name="review_loop",
                description="Reviews the plan until it is complete.",
                max_iterations=3,
                sub_agents=[
                    LlmAgent(
                        name="reviewer",
                        description="Reviews the plan.",
                        model=models.build_gemini_model("reviewer"),
                        instruction=(
                            "Review the plan. Call exit_loop when it is"
                            " complete."
                        ),
                        tools=[exit_loop],
                    )
                ],
            ),
        ],
    )


def build_concierge_agent(models: AgentModels) -> LlmAgent:
    """Builds the concierge agent tree.

    Args:
        models: Builds the scripted model of each agent.

    Returns:
        The root agent.
    """
    visa_expert = LlmAgent(
        name="visa_expert",
        description="Explains the visa rules of a country.",
        model=models.build_non_gemini_model(
            "visa_expert", VISA_EXPERT_MODEL_ID
        ),
        instruction="Explain the visa rules that apply to the trip.",
    )
    rail_expert = LlmAgent(
        name="rail_expert",
        description="Finds train connections.",
        model=models.build_non_gemini_model(
            "rail_expert", RAIL_EXPERT_MODEL_ID
        ),
        instruction="Find train connections for the trip.",
    )
    # The experts are tools of `researcher`, not of the root, so they add
    # nothing to the root request.
    researcher = LlmAgent(
        name="researcher",
        description="Researches travel advisories for a country.",
        model=models.build_non_gemini_model("researcher", RESEARCH_MODEL_ID),
        instruction="Research the travel advisory of the country.",
        tools=[
            search_travel_advisories,
            AgentTool(agent=visa_expert),
            AgentTool(agent=rail_expert),
        ],
    )
    summarizer = LlmAgent(
        name="summarizer",
        description="Summarizes a trip with its budget.",
        model=models.build_gemini_model("summarizer"),
        instruction="Summarize the trip. Estimate the budget with the tool.",
        output_schema=TripSummary,
        tools=[estimate_trip_budget],
    )
    # ADK documents built-in tools as unusable next to other tools in one
    # agent, so code execution runs in its own agent, called as a tool.
    code_runner = LlmAgent(
        name="code_runner",
        description="Runs Python code to compute travel figures.",
        model=models.build_gemini_model("code_runner"),
        instruction="Write and run Python code to answer the question.",
        code_executor=BuiltInCodeExecutor(),
    )
    return LlmAgent(
        name="concierge",
        description="A travel concierge.",
        model=models.build_gemini_model("concierge"),
        instruction=resolve_concierge_instruction,
        generate_content_config=types.GenerateContentConfig(
            temperature=0.2,
            top_p=0.9,
            max_output_tokens=1024,
            seed=7,
            thinking_config=types.ThinkingConfig(
                thinking_budget=512, include_thoughts=True
            ),
        ),
        tools=[
            render_weather_map,
            get_air_quality,
            lookup_flight,
            get_exchange_rate,
            ConvertCurrencyTool(),
            AgentTool(agent=researcher),
            AgentTool(agent=summarizer),
            build_packing_skill_toolset(),
            # What ADK builds for GoogleSearchTool(bypass_multi_tools_limit=
            # True), its documented way to combine search with other tools,
            # but with a model of its own: ADK would reuse the root's model,
            # whose scripted replies belong to `concierge`.
            GoogleSearchAgentTool(
                create_google_search_agent(
                    models.build_gemini_model("google_search_agent")
                )
            ),
            AgentTool(agent=code_runner),
            charge_card,
            FunctionTool(cancel_booking, require_confirmation=True),
            read_calendar,
            LongRunningFunctionTool(start_report_job),
        ],
        before_agent_callback=reject_trip_reset,
        before_tool_callback=answer_exchange_rate_in_callback,
        after_tool_callback=[
            add_card_fee_to_conversion,
            restrict_session_after_script_error,
        ],
        before_model_callback=answer_flight_reminder_in_callback,
        after_model_callback=replace_draft_answer,
        on_tool_error_callback=recover_from_declined_card,
        on_model_error_callback=recover_from_model_overload,
        sub_agents=[
            LlmAgent(
                name="booking",
                description="Books hotels and changes reservations.",
                model=models.build_gemini_model("booking"),
                mode="chat",
                instruction="Book or change hotel reservations.",
            ),
            build_pipeline_agent(models),
            LlmAgent(
                name="formatter",
                description="Formats a trip plan as a short itinerary.",
                model=models.build_gemini_model("formatter"),
                mode="single_turn",
            ),
        ],
    )


def build_user_turn(parts: Sequence[types.Part]) -> ScenarioTurn:
    """Builds a user turn whose message has several parts, or part metadata.

    Args:
        parts: The parts of the user message.

    Returns:
        The turn, which must succeed.
    """
    return ScenarioTurn(message=types.Content(role="user", parts=list(parts)))


# The usage of the researcher's answer in turn 5, like Anthropic's: it reads
# from and writes to the provider's prompt cache.
RESEARCH_TURN_5_USAGE = types.GenerateContentResponseUsageMetadata(
    prompt_token_count=231,
    candidates_token_count=17,
    total_token_count=248,
    cached_content_token_count=128,
)
# The Gemini usage type has no cache-creation field. ADK's Anthropic and
# LiteLLM wrappers attach the count this way, and ADK's telemetry reads it
# with getattr.
object.__setattr__(RESEARCH_TURN_5_USAGE, "cache_creation_input_tokens", 64)

SCENARIO = Scenario(
    name="llm_agent_root",
    build_root=build_concierge_agent,
    user_turns=(
        # Turn 1: thinking, request settings and detailed usage.
        build_user_turn(
            [
                types.Part(
                    text=(
                        "I'm spending a weekend in Lisbon in May. What should"
                        " I pack?"
                    ),
                    part_metadata={
                        "client": "concierge-web",
                        "locale": "en-GB",
                    },
                )
            ]
        ),
        # Turn 2: images in, parallel tools with an image result and an error
        # dict, and an image out.
        build_user_turn(
            [
                types.Part(
                    text=(
                        "Here are my hotel view and the old town. What is the"
                        " weather there today?"
                    )
                ),
                types.Part(
                    inline_data=types.Blob(
                        data=USER_PHOTO_PNG, mime_type="image/png"
                    ),
                    media_resolution=types.PartMediaResolution(
                        level=types.PartMediaResolutionLevel.MEDIA_RESOLUTION_HIGH
                    ),
                    media_processing=types.MediaProcessing.STATIC,
                ),
                types.Part(
                    file_data=types.FileData(
                        file_uri="gs://concierge-uploads/alfama.jpg",
                        mime_type="image/jpeg",
                    )
                ),
            ]
        ),
        # Turn 3: the tool raises and no callback recovers.
        ScenarioTurn.from_text(
            "Is flight TP1234 on time?", expected_error="RuntimeError"
        ),
        # Turn 4: tool and model callbacks replace results.
        ScenarioTurn.from_text("How much is 100 EUR in US dollars?"),
        # Turn 5: an AgentTool around an agent with a non-Gemini model.
        ScenarioTurn.from_text("Are there any travel advisories for Portugal?"),
        # Turn 6: an AgentTool around an agent with output_schema and tools.
        ScenarioTurn.from_text(
            "Summarize my trip with a budget for three nights."
        ),
        # Turn 7: the root transfers to booking.
        ScenarioTurn.from_text(
            "Please book a hotel in Alfama for those three nights."
        ),
        # Turn 8: booking answers as the active agent.
        ScenarioTurn.from_text("Yes, please book it."),
        # Turn 9: booking transfers back to the root, which transfers to the
        # pipeline of workflow agents.
        ScenarioTurn.from_text("Now plan the whole trip for me, day by day."),
        # Turn 10: the root calls the single-turn agent.
        ScenarioTurn.from_text("Please write the plan as a short itinerary."),
        # Turn 11: skill tools and a skill's additional tool; a skill script
        # succeeds, then a failed one switches the instruction and the skill
        # tool filter mid-turn.
        ScenarioTurn.from_text(
            "Build me a packing list for Lisbon with your packing skill."
        ),
        # Turn 12: built-in tools behind agent tools, with grounding, code
        # execution and server-side tool parts.
        ScenarioTurn.from_text(
            "Search the web for events in Lisbon in May, and compute three"
            " nights at 120 EUR plus 10% tax."
        ),
        # Turn 13: before_model_callback answers without a model call.
        ScenarioTurn.from_text(MODEL_CALLBACK_ANSWER_TEXT),
        # Turn 14a: the model call fails with a quota error.
        ScenarioTurn.from_text(
            "Find me a cheaper hotel near Alfama.",
            expected_error="RESOURCE_EXHAUSTED",
        ),
        # Turn 14b: the model call fails to connect.
        ScenarioTurn.from_text(
            "Try again: a cheaper hotel near Alfama.",
            expected_error="ConnectError: [Errno 111] Connection refused",
        ),
        # Turn 14c: the safety filter blocks the answer.
        ScenarioTurn.from_text(
            "How do I get a pocket knife through airport security?",
            expected_error="SAFETY",
        ),
        # Turn 14d: the safety filter blocks the prompt.
        ScenarioTurn.from_text(
            "Make me a fake passport photo for the trip.",
            expected_error="PROHIBITED_CONTENT",
        ),
        # Turn 14e: the model stops for another reason.
        ScenarioTurn.from_text(
            "Translate my booking confirmation into Portuguese.",
            expected_error="OTHER",
        ),
        # Turn 14f: the answer stops at the output token limit.
        ScenarioTurn.from_text("Describe every district of Lisbon in detail."),
        # Turn 14g: three candidates with different finish reasons; ADK uses
        # the first.
        ScenarioTurn.from_text("Give me one tip for getting around Lisbon."),
        # Turn 14h: non-Gemini models of other providers, with finish reasons
        # other than STOP.
        ScenarioTurn.from_text(
            "Ask your researcher about visa rules and trains to Sintra."
        ),
        # Turn 15: before_agent_callback raises.
        ScenarioTurn.from_text(
            AGENT_CALLBACK_FAILURE_TEXT,
            expected_error="The trip store is read-only",
        ),
        # Turn 16: on_tool_error_callback and on_model_error_callback
        # recover.
        ScenarioTurn.from_text("Charge the 120 EUR hotel deposit to my card."),
        # Turn 16b: the tool raises an ADK error whose type no callback
        # recovers from.
        ScenarioTurn.from_text(
            "Then charge the full 360 EUR stay to my card.",
            # The error event names the exception class, not the error type.
            expected_error="ToolExecutionError: 360 EUR is over the card limit",
        ),
        # Turn 17a: the tool needs the user's confirmation.
        ScenarioTurn.from_text("Please cancel booking CA-5821."),
        # Turn 17b: the user confirms, and the tool runs.
        ScenarioTurn.from_function_response(
            "adk_request_confirmation", lambda call_args: {"confirmed": True}
        ),
        # Turn 18a: the tool needs the user's credential.
        ScenarioTurn.from_text("What is on my calendar on 15 May?"),
        # Turn 18b: the user grants access, and ADK runs the tool again.
        ScenarioTurn.from_function_response(
            "adk_request_credential", build_calendar_credential_response
        ),
        # Turn 19: media that ATIF v1.8 content cannot hold, next to audio
        # that it can.
        build_user_turn(
            [
                types.Part(
                    text=(
                        "Here are my hotel invoice, my e-ticket, a voice memo,"
                        " a video of Alfama and a photo. Anything I missed?"
                    )
                ),
                types.Part(
                    inline_data=types.Blob(
                        data=HOTEL_INVOICE_PDF, mime_type="application/pdf"
                    )
                ),
                types.Part(
                    file_data=types.FileData(
                        file_uri="gs://concierge-uploads/e-ticket-tp1234.pdf",
                        mime_type="application/pdf",
                    )
                ),
                types.Part(
                    inline_data=types.Blob(
                        data=VOICE_MEMO_WAV, mime_type="audio/wav"
                    )
                ),
                types.Part(
                    file_data=types.FileData(
                        file_uri="gs://concierge-uploads/alfama-walk.mp4",
                        mime_type="video/mp4",
                    ),
                    video_metadata=types.VideoMetadata(
                        start_offset="2s", end_offset="12s", fps=2.0
                    ),
                ),
                types.Part(
                    inline_data=types.Blob(
                        data=TRAM_PHOTO_HEIC, mime_type="image/heic"
                    )
                ),
            ]
        ),
        # Turn 20: the client stops reading after the model's function call.
        ScenarioTurn.from_text(
            "What is the air quality in Sintra?", stop_after_events=1
        ),
        # Turn 21: the long-running call must still be pending when the
        # session ends, so no turn may follow this one.
        ScenarioTurn.from_text("Write me a full trip report."),
    ),
    model_replies=(
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "Lisbon in May is mild with some rain; the city is"
                        " hilly."
                    ),
                    "thought": True,
                    "thoughtSignature": THOUGHT_SIGNATURE_BASE64,
                },
                {
                    "text": (
                        "Pack light layers, a rain jacket and comfortable"
                        " walking shoes."
                    )
                },
            ],
            {
                **build_gemini_usage(
                    412, 14, thoughtsTokenCount=21, cachedContentTokenCount=256
                ),
                "promptTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 412}
                ],
                "candidatesTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 14}
                ],
                "cacheTokensDetails": [{"modality": "TEXT", "tokenCount": 256}],
            },
            "concierge-turn-1",
        ),
        build_gemini_reply(
            "concierge",
            # The Gemini Developer API sends function calls without an id;
            # ADK assigns one.
            [
                {
                    "functionCall": {
                        "name": "render_weather_map",
                        "args": {"city": "Lisbon"},
                    }
                },
                {
                    "functionCall": {
                        "name": "get_air_quality",
                        "args": {"city": "Lisbon"},
                    }
                },
            ],
            {
                **build_gemini_usage(980, 24),
                "promptTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 464},
                    {"modality": "IMAGE", "tokenCount": 516},
                ],
                "candidatesTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 24}
                ],
            },
            "concierge-turn-2-call-1",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "It is sunny and 19 °C in Lisbon. Air quality data is"
                        " unavailable today. Here is the forecast chart."
                    )
                },
                {
                    "inlineData": {
                        "mimeType": "image/png",
                        "data": FORECAST_CHART_PNG_BASE64,
                    }
                },
            ],
            {
                **build_gemini_usage(1290, 279),
                "promptTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 516},
                    {"modality": "IMAGE", "tokenCount": 774},
                ],
                "candidatesTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 21},
                    {"modality": "IMAGE", "tokenCount": 258},
                ],
            },
            "concierge-turn-2-call-2",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "lookup_flight",
                        "args": {"flight_number": "TP1234"},
                    }
                }
            ],
            build_gemini_usage(1420, 9),
            "concierge-turn-3",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "get_exchange_rate",
                        "args": {"base": "EUR", "quote": "USD"},
                    }
                },
                {
                    "functionCall": {
                        "name": "convert_currency",
                        "args": {
                            "amount": 100,
                            "from_currency": "EUR",
                            "to_currency": "USD",
                        },
                    }
                },
            ],
            build_gemini_usage(1468, 31),
            "concierge-turn-4-call-1",
        ),
        build_gemini_reply(
            "concierge",
            [{"text": f"{DRAFT_ANSWER_MARKER} 100 EUR is about 108 USD."}],
            build_gemini_usage(1544, 12),
            "concierge-turn-4-call-2",
        ),
        # Turn 5.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "researcher",
                        "args": {"request": "Travel advisory for Portugal"},
                    }
                }
            ],
            build_gemini_usage(1602, 11),
            "concierge-turn-5-call-1",
        ),
        # The function call sets no finish reason, model version or usage, so
        # ADK's telemetry takes its branches for unset response fields.
        # Without a finish reason, ADK ends the model span only after the tool
        # call has run, so the `execute_tool` span lies within its time range.
        AgentReply(
            "researcher",
            LlmResponse(
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part.from_function_call(
                            name="search_travel_advisories",
                            args={"country": "Portugal"},
                        )
                    ],
                )
            ),
        ),
        AgentReply(
            "researcher",
            LlmResponse(
                model_version=RESEARCH_MODEL_ID,
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part(
                            text=(
                                "Portugal: exercise normal precautions."
                                " No regional warnings apply to Lisbon."
                            )
                        )
                    ],
                ),
                finish_reason=types.FinishReason.STOP,
                usage_metadata=RESEARCH_TURN_5_USAGE,
            ),
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "Portugal has the lowest advisory level: exercise"
                        " normal precautions. Nothing applies to Lisbon."
                    )
                }
            ],
            build_gemini_usage(1640, 19),
            "concierge-turn-5-call-2",
        ),
        # Turn 6.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "summarizer",
                        "args": {
                            "request": (
                                "Summarize a three-night trip to Lisbon in"
                                " May, with a budget."
                            )
                        },
                    }
                }
            ],
            build_gemini_usage(1681, 21),
            "concierge-turn-6-call-1",
        ),
        build_gemini_reply(
            "summarizer",
            [
                {
                    "functionCall": {
                        "name": "estimate_trip_budget",
                        "args": {"city": "Lisbon", "nights": 3},
                    }
                }
            ],
            build_gemini_usage(214, 12),
            "summarizer-turn-6-call-1",
        ),
        build_gemini_reply(
            "summarizer",
            [
                {
                    "functionCall": {
                        "name": "set_model_response",
                        "args": {
                            "title": "Three nights in Lisbon in May",
                            "highlights": [
                                "Mild weather, pack a rain jacket",
                                "Walk the old town of Alfama",
                            ],
                            "total_budget_eur": 495.0,
                        },
                    }
                }
            ],
            build_gemini_usage(268, 38),
            "summarizer-turn-6-call-2",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "Three nights in Lisbon in May: mild weather and the"
                        " old town of Alfama. Budget: about 495 EUR for"
                        " lodging and food."
                    )
                }
            ],
            build_gemini_usage(1760, 30),
            "concierge-turn-6-call-2",
        ),
        # Turn 7.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "transfer_to_agent",
                        "args": {"agent_name": "booking"},
                    }
                }
            ],
            build_gemini_usage(1803, 8),
            "concierge-turn-7",
        ),
        build_gemini_reply(
            "booking",
            [
                {
                    "text": (
                        "Casa Alfama has a double room from 15 to 18 May at"
                        " 120 EUR per night. Shall I book it?"
                    )
                }
            ],
            build_gemini_usage(1820, 27),
            "booking-turn-7",
        ),
        # Turn 8.
        build_gemini_reply(
            "booking",
            [
                {
                    "text": (
                        "Booked: Casa Alfama, 15 to 18 May, confirmation"
                        " CA-5821."
                    )
                }
            ],
            build_gemini_usage(1856, 16),
            "booking-turn-8",
        ),
        # Turn 9.
        build_gemini_reply(
            "booking",
            [
                {
                    "functionCall": {
                        "name": "transfer_to_agent",
                        "args": {"agent_name": "concierge"},
                    }
                }
            ],
            build_gemini_usage(1884, 8),
            "booking-turn-9",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "transfer_to_agent",
                        "args": {"agent_name": "pipeline"},
                    }
                }
            ],
            build_gemini_usage(1905, 8),
            "concierge-turn-9",
        ),
        build_gemini_reply(
            "planner",
            [
                {
                    "text": (
                        "/*PLANNING*/\n1. Pick a hotel near the old town."
                        "\n2. Choose one activity per day.\n"
                        "/*REASONING*/\nThe hotel is booked in Alfama, so"
                        " the days start there.\n"
                        "/*FINAL_ANSWER*/\nDay 1: Alfama and the castle."
                        " Day 2: Belém. Day 3: Sintra."
                    )
                }
            ],
            build_gemini_usage(642, 58),
            "planner-turn-9",
        ),
        build_gemini_reply(
            "hotel_scout",
            [{"text": '{"hotel": "Casa Alfama", "nightly_price_eur": 120.0}'}],
            build_gemini_usage(318, 16),
            "hotel-scout-turn-9",
        ),
        build_gemini_reply(
            "activity_scout",
            [
                {
                    "text": (
                        "Ride tram 28 through Alfama, and take the train to"
                        " Sintra for Pena Palace."
                    )
                }
            ],
            build_gemini_usage(322, 22),
            "activity-scout-turn-9",
        ),
        build_gemini_reply(
            "reviewer",
            [
                {
                    "text": (
                        "The plan has no option for a rainy day. Add the"
                        " Gulbenkian Museum to day 2."
                    )
                }
            ],
            build_gemini_usage(410, 21),
            "reviewer-turn-9-iteration-1",
        ),
        build_gemini_reply(
            "reviewer",
            # No `args` key: a call without arguments, not with empty ones.
            [{"functionCall": {"name": "exit_loop"}}],
            build_gemini_usage(447, 5),
            "reviewer-turn-9-iteration-2",
        ),
        # Turn 10.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "formatter",
                        "args": {
                            "request": (
                                "Casa Alfama, 15 to 18 May. Day 1: Alfama and"
                                " the castle. Day 2: Belém and the Gulbenkian"
                                " Museum. Day 3: Sintra."
                            )
                        },
                    }
                }
            ],
            build_gemini_usage(2034, 38),
            "concierge-turn-10-call-1",
        ),
        build_gemini_reply(
            "formatter",
            [
                {
                    "text": (
                        "Casa Alfama, 15 to 18 May\n"
                        "- 15 May: Alfama and the castle\n"
                        "- 16 May: Belém and the Gulbenkian Museum\n"
                        "- 17 May: Sintra"
                    )
                }
            ],
            build_gemini_usage(58, 38),
            "formatter-turn-10",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "Here is your itinerary: Alfama and the castle, Belém"
                        " and the Gulbenkian Museum, then Sintra."
                    )
                }
            ],
            build_gemini_usage(2140, 24),
            "concierge-turn-10-call-2",
        ),
        # Turn 11.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "load_skill",
                        "args": {"skill_name": "packing-list"},
                    }
                }
            ],
            build_gemini_usage(2210, 9),
            "concierge-turn-11-call-1",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "load_skill_resource",
                        "args": {
                            "skill_name": "packing-list",
                            "file_path": "references/climate.md",
                        },
                    }
                }
            ],
            build_gemini_usage(2290, 14),
            "concierge-turn-11-call-2",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": RESTRICTED_SKILL_TOOL,
                        "args": {
                            "skill_name": "packing-list",
                            "file_path": "scripts/build_list.py",
                            "args": ["Lisbon"],
                        },
                    }
                }
            ],
            build_gemini_usage(2350, 19),
            "concierge-turn-11-call-3",
        ),
        # Without the city argument, the script exits with its usage error.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": RESTRICTED_SKILL_TOOL,
                        "args": {
                            "skill_name": "packing-list",
                            "file_path": "scripts/build_list.py",
                        },
                    }
                }
            ],
            build_gemini_usage(2420, 16),
            "concierge-turn-11-call-4",
        ),
        # The session is restricted from here on.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "load_skill",
                        "args": {"skill_name": "visa-checklist"},
                    }
                }
            ],
            build_gemini_usage(2480, 9),
            "concierge-turn-11-call-5",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "Pack light layers, a rain jacket and walking shoes:"
                        " Lisbon in May is 15 to 23 °C. The second run of the"
                        " list script failed, and I have no visa checklist"
                        " skill."
                    )
                }
            ],
            build_gemini_usage(2540, 38),
            "concierge-turn-11-call-6",
        ),
        # Turn 12.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "google_search_agent",
                        "args": {"request": "Events in Lisbon in May 2026"},
                    }
                },
                {
                    "functionCall": {
                        "name": "code_runner",
                        "args": {
                            "request": (
                                "Compute three nights at 120 EUR plus 10% tax."
                            )
                        },
                    }
                },
            ],
            build_gemini_usage(2560, 30),
            "concierge-turn-12-call-1",
        ),
        AgentReply(
            "google_search_agent",
            {
                "candidates": [
                    {
                        "content": {
                            "role": "model",
                            "parts": [
                                {
                                    "toolCall": {
                                        "id": "search-turn-12",
                                        "toolType": "GOOGLE_SEARCH_WEB",
                                        "args": {
                                            "queries": [
                                                "Lisbon events May 2026"
                                            ]
                                        },
                                    }
                                },
                                {
                                    "toolResponse": {
                                        "id": "search-turn-12",
                                        "toolType": "GOOGLE_SEARCH_WEB",
                                        "response": {
                                            "results": [
                                                "IndieLisboa film festival",
                                                "Lisbon Book Fair",
                                            ]
                                        },
                                    }
                                },
                                {"text": SEARCH_ANSWER_TEXT},
                            ],
                        },
                        "finishReason": "STOP",
                        "groundingMetadata": {
                            "webSearchQueries": ["Lisbon events May 2026"],
                            "groundingChunks": [
                                {
                                    "web": {
                                        "uri": "https://www.visitlisboa.com/en/events",
                                        "title": "visitlisboa.com",
                                    }
                                },
                                {
                                    "web": {
                                        "uri": "https://feiradolivrodelisboa.pt",
                                        "title": "feiradolivrodelisboa.pt",
                                    }
                                },
                            ],
                            "groundingSupports": [
                                {
                                    "segment": {
                                        "startIndex": 0,
                                        "endIndex": len(SEARCH_ANSWER_TEXT),
                                        "text": SEARCH_ANSWER_TEXT,
                                    },
                                    "groundingChunkIndices": [0, 1],
                                    "confidenceScores": [0.93, 0.88],
                                }
                            ],
                            "searchEntryPoint": {
                                "renderedContent": (
                                    '<div class="search-entry-point">'
                                    "Lisbon events May 2026</div>"
                                )
                            },
                        },
                    }
                ],
                "usageMetadata": build_gemini_usage(
                    96, 38, toolUsePromptTokenCount=184
                ),
                "modelVersion": GEMINI_MODEL_VERSION,
                "responseId": "google-search-agent-turn-12",
            },
        ),
        build_gemini_reply(
            "code_runner",
            [
                {
                    "executableCode": {
                        "language": "PYTHON",
                        "code": "print(3 * 120 * 1.1)",
                    }
                },
                {
                    "codeExecutionResult": {
                        "outcome": "OUTCOME_OK",
                        "output": "396.00000000000006\n",
                    }
                },
                {"text": "Three nights at 120 EUR plus 10% tax cost 396 EUR."},
            ],
            build_gemini_usage(88, 41),
            "code-runner-turn-12",
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "In May, Lisbon has the IndieLisboa film festival and"
                        " the Lisbon Book Fair. Three nights at 120 EUR plus"
                        " 10% tax cost 396 EUR."
                    )
                }
            ],
            build_gemini_usage(2690, 36),
            "concierge-turn-12-call-2",
        ),
        # Turn 14a.
        AgentReply(
            "concierge",
            errors.ClientError(
                429,
                {
                    "error": {
                        "code": 429,
                        "message": (
                            "Resource has been exhausted (e.g. check quota)."
                        ),
                        "status": "RESOURCE_EXHAUSTED",
                    }
                },
            ),
        ),
        # Turn 14b.
        AgentReply(
            "concierge", httpx.ConnectError("[Errno 111] Connection refused")
        ),
        # Turn 14c.
        AgentReply(
            "concierge",
            {
                "candidates": [
                    {
                        "finishReason": "SAFETY",
                        "safetyRatings": [
                            {
                                "category": "HARM_CATEGORY_DANGEROUS_CONTENT",
                                "probability": "HIGH",
                                "blocked": True,
                            },
                            {
                                "category": "HARM_CATEGORY_HARASSMENT",
                                "probability": "NEGLIGIBLE",
                            },
                        ],
                    }
                ],
                "usageMetadata": build_gemini_usage(2750, 0),
                "modelVersion": GEMINI_MODEL_VERSION,
                "responseId": "concierge-turn-14c",
            },
        ),
        # Turn 14d.
        AgentReply(
            "concierge",
            {
                "promptFeedback": {"blockReason": "PROHIBITED_CONTENT"},
                "usageMetadata": {
                    "promptTokenCount": 2770,
                    "totalTokenCount": 2770,
                },
                "modelVersion": GEMINI_MODEL_VERSION,
                "responseId": "concierge-turn-14d",
            },
        ),
        # Turn 14e. The Gemini Developer API response parser of google-genai
        # drops `finishMessage`, so the error event has no message.
        AgentReply(
            "concierge",
            {
                "candidates": [
                    {
                        "finishReason": "OTHER",
                        "finishMessage": (
                            "The model stopped for an unspecified reason."
                        ),
                    }
                ],
                "usageMetadata": build_gemini_usage(2790, 0),
                "modelVersion": GEMINI_MODEL_VERSION,
                "responseId": "concierge-turn-14e",
            },
        ),
        # Turn 14f. The candidates use the whole `max_output_tokens`.
        AgentReply(
            "concierge",
            {
                "candidates": [
                    {
                        "content": {
                            "role": "model",
                            "parts": [
                                {
                                    "text": (
                                        "Alfama is the oldest district, with"
                                        " steep lanes up to the castle. Baixa"
                                        " is the flat grid rebuilt after"
                                        " 1755. Chiado"
                                    )
                                }
                            ],
                        },
                        "finishReason": "MAX_TOKENS",
                    }
                ],
                "usageMetadata": build_gemini_usage(2810, 1024),
                "modelVersion": GEMINI_MODEL_VERSION,
                "responseId": "concierge-turn-14f",
            },
        ),
        # Turn 14g.
        AgentReply(
            "concierge",
            {
                "candidates": [
                    {
                        "index": 0,
                        "content": {
                            "role": "model",
                            "parts": [
                                {
                                    "text": (
                                        "Buy a Viva Viagem card for trams and"
                                        " the metro."
                                    )
                                }
                            ],
                        },
                        "finishReason": "STOP",
                    },
                    {
                        "index": 1,
                        "content": {
                            "role": "model",
                            "parts": [
                                {
                                    "text": (
                                        "Wear shoes with good grip on the"
                                        " cobbled streets."
                                    )
                                }
                            ],
                        },
                        "finishReason": "OTHER",
                    },
                    {
                        "index": 2,
                        "content": {
                            "role": "model",
                            "parts": [
                                {
                                    "text": (
                                        "Take tram 28 early, before the crowds."
                                    )
                                }
                            ],
                        },
                        "finishReason": "RECITATION",
                    },
                ],
                "usageMetadata": build_gemini_usage(2830, 33),
                "modelVersion": GEMINI_MODEL_VERSION,
                "responseId": "concierge-turn-14g",
            },
        ),
        # Turn 14h.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "researcher",
                        "args": {
                            "request": (
                                "Visa rules for Portugal and trains from Lisbon"
                                " to Sintra"
                            )
                        },
                    }
                }
            ],
            build_gemini_usage(2860, 18),
            "concierge-turn-14h-call-1",
        ),
        AgentReply(
            "researcher",
            LlmResponse(
                model_version=RESEARCH_MODEL_ID,
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part.from_function_call(
                            name="visa_expert",
                            args={"request": "Visa rules for Portugal"},
                        ),
                        types.Part.from_function_call(
                            name="rail_expert",
                            args={"request": "Trains from Lisbon to Sintra"},
                        ),
                    ],
                ),
                finish_reason=types.FinishReason.STOP,
                usage_metadata=types.GenerateContentResponseUsageMetadata(
                    prompt_token_count=312,
                    candidates_token_count=24,
                    total_token_count=336,
                ),
            ),
        ),
        AgentReply(
            "visa_expert",
            LlmResponse(
                model_version="claude-sonnet-4-5-20250929",
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part(
                            text=(
                                "Portugal is in the Schengen area. EU citizens"
                                " need only an ID card; other travelers may"
                                " need"
                            )
                        )
                    ],
                ),
                finish_reason=types.FinishReason.MAX_TOKENS,
                usage_metadata=types.GenerateContentResponseUsageMetadata(
                    prompt_token_count=64,
                    candidates_token_count=32,
                    total_token_count=96,
                ),
            ),
        ),
        AgentReply(
            "rail_expert",
            LlmResponse(
                model_version="gpt-4o-mini-2024-07-18",
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part(
                            text=(
                                "Trains to Sintra leave Rossio station every"
                                " 20 minutes."
                            )
                        )
                    ],
                ),
                finish_reason=types.FinishReason.SAFETY,
                usage_metadata=types.GenerateContentResponseUsageMetadata(
                    prompt_token_count=58,
                    candidates_token_count=14,
                    total_token_count=72,
                ),
            ),
        ),
        AgentReply(
            "researcher",
            LlmResponse(
                model_version=RESEARCH_MODEL_ID,
                content=types.Content(
                    role="model",
                    parts=[
                        types.Part(
                            text=(
                                "EU citizens need no visa; others should check"
                                " the Schengen rules. Trains to Sintra leave"
                                " Rossio every 20 minutes."
                            )
                        )
                    ],
                ),
                finish_reason=types.FinishReason.OTHER,
                usage_metadata=types.GenerateContentResponseUsageMetadata(
                    prompt_token_count=401,
                    candidates_token_count=29,
                    total_token_count=430,
                ),
            ),
        ),
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "EU citizens need no visa for Portugal. Trains to"
                        " Sintra leave Rossio station every 20 minutes."
                    )
                }
            ],
            build_gemini_usage(2950, 26),
            "concierge-turn-14h-call-2",
        ),
        # Turn 16.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "charge_card",
                        "args": {"amount": 120},
                    }
                }
            ],
            build_gemini_usage(3010, 8),
            "concierge-turn-16-call-1",
        ),
        AgentReply(
            "concierge",
            errors.ServerError(
                RECOVERABLE_MODEL_ERROR_CODE,
                {
                    "error": {
                        "code": RECOVERABLE_MODEL_ERROR_CODE,
                        "message": (
                            "The model is overloaded. Please try again later."
                        ),
                        "status": "UNAVAILABLE",
                    }
                },
            ),
        ),
        # Turn 16b.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "charge_card",
                        "args": {"amount": 360},
                    }
                }
            ],
            build_gemini_usage(3030, 8),
            "concierge-turn-16b",
        ),
        # Turn 17a.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "cancel_booking",
                        "args": {"booking_id": "CA-5821"},
                    }
                }
            ],
            build_gemini_usage(3050, 10),
            "concierge-turn-17a",
        ),
        # Turn 17b.
        build_gemini_reply(
            "concierge",
            [{"text": "Booking CA-5821 at Casa Alfama is cancelled."}],
            build_gemini_usage(3080, 12),
            "concierge-turn-17b",
        ),
        # Turn 18a.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "read_calendar",
                        "args": {"day": "2026-05-15"},
                    }
                }
            ],
            build_gemini_usage(3110, 10),
            "concierge-turn-18a",
        ),
        # Turn 18b.
        build_gemini_reply(
            "concierge",
            [{"text": "On 15 May you fly to Lisbon on TP1234 at 09:00."}],
            build_gemini_usage(3150, 14),
            "concierge-turn-18b",
        ),
        # Turn 19.
        build_gemini_reply(
            "concierge",
            [
                {
                    "text": (
                        "I have your invoice, e-ticket, voice memo, Alfama"
                        " video and tram photo. You missed nothing."
                    )
                }
            ],
            {
                **build_gemini_usage(3906, 20),
                "promptTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 3190},
                    {"modality": "IMAGE", "tokenCount": 258},
                    {"modality": "AUDIO", "tokenCount": 32},
                    {"modality": "VIDEO", "tokenCount": 168},
                    {"modality": "DOCUMENT", "tokenCount": 258},
                ],
                "candidatesTokensDetails": [
                    {"modality": "TEXT", "tokenCount": 20}
                ],
            },
            "concierge-turn-19",
        ),
        # Turn 20.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "get_air_quality",
                        "args": {"city": "Sintra"},
                    }
                }
            ],
            build_gemini_usage(3960, 9),
            "concierge-turn-20",
        ),
        # Turn 21.
        build_gemini_reply(
            "concierge",
            [
                {
                    "functionCall": {
                        "name": "start_report_job",
                        "args": {"topic": "Lisbon trip, 15 to 18 May"},
                    }
                }
            ],
            build_gemini_usage(4020, 14),
            "concierge-turn-21",
        ),
    ),
)
