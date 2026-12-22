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

"""BigQuery ingestion for the Ambient Quality Agent.

`BigQueryFetcher` pulls agent telemetry from the BigQuery Agent
Analytics table (populated by the ADK ``BigQueryAgentAnalyticsPlugin``)
and shapes it into evaluation dataset form.

The two query shapes mirror the two evaluation scopes in Gemini platform:

* ``MetricType.MULTI_TURN`` — one row per session, with the ordered event
  trajectory aggregated into an ``events`` array (session-level).
* ``MetricType.SINGLE_TURN`` — one row per invocation/turn, with that
  turn's ordered events aggregated into an ``events`` array
  (invocation-level).

Both read a selected session's or invocation's events only within
`JOIN_BACK_MARGIN_DAYS` of the window (see `build_join_back_window`). Weighted
sampling scores a session or invocation on the events it recorded in the
window (`_build_measures_sql`).
"""

from __future__ import annotations

import json
import logging
import re
from collections import deque
from collections.abc import Mapping
from typing import Any, NamedTuple

from agentplatform._genai.types import EvalCase
from agentplatform._genai.types.evals import (
    AgentConfig,
    AgentData,
    AgentEvent,
    ConversationTurn,
)
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import sampling, selector
from ambient_quality_agent.tools.ingestion.base import (
    BigQueryEvalCaseFetcher,
    build_join_back_window,
)
from ambient_quality_agent.tools.ingestion.instruction_changes import (
    TurnInstructionTracker,
)
from ambient_quality_agent.tools.ingestion.message_parts import (
    AGENT_ERROR_RESPONSE,
    INVOCATION_ERROR_RESPONSE,
    LLM_ERROR_RESPONSE,
)
from ambient_quality_agent.tools.ingestion.models import MappedRow
from ambient_quality_agent.tools.ingestion.trace_converter import (
    is_equivalent_toolset,
    parse_tools_list,
)
from google.genai.types import (
    Content,
    FunctionCall,
    FunctionResponse,
    Part,
    Tool,
)

logger = logging.getLogger(__name__)

# BigQuery event_type values emitted by the ADK analytics plugin.
_EVENT_USER_MESSAGE = "USER_MESSAGE_RECEIVED"
_EVENT_AGENT_STARTING = "AGENT_STARTING"
_EVENT_LLM_REQUEST = "LLM_REQUEST"
_EVENT_LLM_RESPONSE = "LLM_RESPONSE"
_EVENT_AGENT_RESPONSE = "AGENT_RESPONSE"
_EVENT_TOOL_STARTING = "TOOL_STARTING"
_EVENT_TOOL_COMPLETED = "TOOL_COMPLETED"
_EVENT_TOOL_ERROR = "TOOL_ERROR"
_EVENT_TOOL_PAUSED = "TOOL_PAUSED"
_EVENT_LLM_ERROR = "LLM_ERROR"
_EVENT_AGENT_ERROR = "AGENT_ERROR"
_EVENT_INVOCATION_ERROR = "INVOCATION_ERROR"
_EVENT_HITL_CREDENTIAL_REQUEST = "HITL_CREDENTIAL_REQUEST"
_EVENT_HITL_CONFIRMATION_REQUEST = "HITL_CONFIRMATION_REQUEST"
_EVENT_HITL_INPUT_REQUEST = "HITL_INPUT_REQUEST"
_EVENT_HITL_CREDENTIAL_REQUEST_COMPLETED = "HITL_CREDENTIAL_REQUEST_COMPLETED"
_EVENT_HITL_CONFIRMATION_REQUEST_COMPLETED = (
    "HITL_CONFIRMATION_REQUEST_COMPLETED"
)
_EVENT_HITL_INPUT_REQUEST_COMPLETED = "HITL_INPUT_REQUEST_COMPLETED"
_EVENT_A2A_INTERACTION = "A2A_INTERACTION"

# Placeholders the ADK analytics plugin writes in place of values it dropped.
# The budget marker means entries after it were cut, so a toolset carrying it is
# incomplete.
_PLUGIN_BUDGET_MARKER = "[SANITIZE_BUDGET_EXCEEDED]"
_PLUGIN_PLACEHOLDERS = frozenset(
    {_PLUGIN_BUDGET_MARKER, "[MAX_DEPTH_EXCEEDED]", "[UNSUPPORTED_OBJECT]"}
)


# The plugin's `_format_content` output, matched as the plugin's own evaluation
# views match it.
_FORMATTED_TEXT = re.compile(r"(?s)text: '(.*)'")
_FORMATTED_OTHER_PART = re.compile(
    r" \| (?:call: |resp: |Executable code |Code execution result |other(?: \| |\Z))"
)
# Anchored header patterns for scanning multi-part `_format_content` strings
# left to right. None can scan past the next `" | "` separator, keeping total
# header checks O(n) amortized across the response.
_TEXT_SEGMENT_PREFIX = "text: '"
_TEXT_SEGMENT_PREFIX_LEN = len(_TEXT_SEGMENT_PREFIX)
_SEGMENT_SEPARATOR = " | "
_SEGMENT_SEPARATOR_LEN = len(_SEGMENT_SEPARATOR)
# Opening `text: '` and closing `'` (an empty `text: ''` closes cleanly and is
# skipped when collecting visible narration).
_MIN_CLOSED_TEXT_SEGMENT_LEN = _TEXT_SEGMENT_PREFIX_LEN + 1
_OTHER_SEGMENT = "other"
_TOOL_NAME_PART_RE = re.compile(r"(?:call|resp): [^\s|']+(?: \| |\Z)")
_EXEC_CODE_PART_RE = re.compile(r"Executable code \([^\s|()]{1,64}\): ")
_CODE_RESULT_PART_RE = re.compile(r"Code execution result \([^\s|()]{1,64}\): ")


class _PairedEvent(NamedTuple):
    """One conversational event and the agent configuration in force for it."""

    event: Mapping[str, Any]
    """The conversational event."""

    instruction: str | None
    """System prompt of the event's agent when the event was emitted."""

    active_tools: list[Tool] | None
    """Toolset of the event's agent when it differs from the agent's baseline;
    None when it matches or no toolset was logged."""


_HITL_REQUEST_EVENTS = frozenset(
    {
        _EVENT_HITL_CREDENTIAL_REQUEST,
        _EVENT_HITL_CONFIRMATION_REQUEST,
        _EVENT_HITL_INPUT_REQUEST,
    }
)
_HITL_COMPLETED_EVENTS = frozenset(
    {
        _EVENT_HITL_CREDENTIAL_REQUEST_COMPLETED,
        _EVENT_HITL_CONFIRMATION_REQUEST_COMPLETED,
        _EVENT_HITL_INPUT_REQUEST_COMPLETED,
    }
)
# Synthetic HITL tool names logged alongside HITL_*_REQUEST rows; their
# TOOL_PAUSED copies are excluded so each HITL prompt appears once.
_HITL_TOOLS = frozenset(
    {
        "adk_request_credential",
        "adk_request_confirmation",
        "adk_request_input",
    }
)
# Pause kind emitted by the analytics plugin for regular tool pauses (vs HITL).
_PAUSE_KIND_TOOL = "tool"
_RUNTIME_ERROR_EVENTS = {
    _EVENT_LLM_ERROR: LLM_ERROR_RESPONSE,
    _EVENT_AGENT_ERROR: AGENT_ERROR_RESPONSE,
    _EVENT_INVOCATION_ERROR: INVOCATION_ERROR_RESPONSE,
}
"""Maps each runtime failure event type to its ``function_response`` name."""
_ERROR_EVENTS = frozenset({_EVENT_TOOL_ERROR, *_RUNTIME_ERROR_EVENTS})
# Rows that carry agent configuration, not conversation.
_CONFIGURATION_EVENTS = frozenset({_EVENT_LLM_REQUEST, _EVENT_AGENT_STARTING})
# Runner-callback events logged under the invocation's starting agent rather
# than the active sub-agent; any of these ends the active model step for every
# agent in the invocation.
_INVOCATION_STEP_BOUNDARY_EVENTS = frozenset(
    {
        _EVENT_USER_MESSAGE,
        _EVENT_TOOL_PAUSED,
        *_HITL_REQUEST_EVENTS,
        *_HITL_COMPLETED_EVENTS,
        _EVENT_A2A_INTERACTION,
        _EVENT_INVOCATION_ERROR,
    }
)
# Per-agent model and tool events that begin a subsequent step for the same
# agent, bounding the lookahead for a matching `AGENT_RESPONSE`. Excludes
# `LLM_RESPONSE` so consecutive responses preceding one `AGENT_RESPONSE` all
# see that reply.
_AGENT_STEP_BOUNDARY_EVENTS = frozenset(
    {
        _EVENT_LLM_REQUEST,
        _EVENT_TOOL_STARTING,
        _EVENT_TOOL_COMPLETED,
        _EVENT_TOOL_ERROR,
        _EVENT_LLM_ERROR,
        _EVENT_AGENT_ERROR,
    }
)


# Default target definitions for multi-turn and single-turn queries.
# The counting and sampling queries share the same targets CTE so both measure
# the exact same population. `session_id IS NOT NULL` prevents grouping unrelated
# events into an invalid NULL session case.
#
# The observed agent is the root of the ADK agent tree. The plugin records it
# on every row as `attributes.root_agent_name`, even when the Runner starts at
# a sub-agent and no row names the root in `agent`. An app does that when it
# already knows which sub-agent must answer, to skip a root that only transfers.
# Invocations without an agent have no root name and fall back to `agent`.
_OBSERVED_AGENT_NAME_SQL = (
    "COALESCE(JSON_VALUE(attributes, '$.root_agent_name'), agent)"
)

# The agent that authored each event. The plugin logs AGENT_RESPONSE from the
# Runner's event callback, whose context holds the agent the invocation started
# at, so `agent` names that agent even when a sub-agent wrote the reply. The
# real author is in `attributes.source_event_author`. An AGENT_RESPONSE logged
# when a final response tool completes has no such key, and its `agent` already
# names the tool's agent. TOOL_PAUSED, HITL request, and A2A_INTERACTION rows
# come from the same callback without an author attribute, so they keep `agent`.
_EVENT_AUTHOR_SQL = """COALESCE(
        IF(
          e.event_type = 'AGENT_RESPONSE',
          JSON_VALUE(e.attributes, '$.source_event_author'),
          NULL
        ),
        e.agent
      )"""

_JOIN_BACK_WINDOW = build_join_back_window("e.timestamp")

# Exclude synthetic HITL pauses in SQL because HITL_*_REQUEST rows already
# carry those prompts.
_TOOL_PAUSED_FILTER_SQL = (
    "(\n"
    f"    e.event_type != '{_EVENT_TOOL_PAUSED}'\n"
    "    OR COALESCE(JSON_VALUE(e.attributes, '$.adk.pause_kind'), "
    f"'{_PAUSE_KIND_TOOL}') = '{_PAUSE_KIND_TOOL}'\n"
    "  )"
)


def _build_multi_turn_targets(projection: str) -> str:
    """Builds the multi-turn targets subquery projecting `projection`.

    Args:
        projection: The select list: ``session_id``, optionally aliased.

    Returns:
        SQL subquery template containing a ``{table_ref}`` placeholder.
    """
    return f"""
  SELECT {projection}
  FROM `{{table_ref}}`
  WHERE timestamp BETWEEN @window_start AND @window_end
    AND {_OBSERVED_AGENT_NAME_SQL} = @agent_name
    AND session_id IS NOT NULL
  GROUP BY session_id
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


_MULTI_TURN_TARGETS = _build_multi_turn_targets("session_id")

_SINGLE_TURN_TARGETS = f"""
  SELECT invocation_id
  FROM `{{table_ref}}`
  WHERE timestamp BETWEEN @window_start AND @window_end
    AND {_OBSERVED_AGENT_NAME_SQL} = @agent_name
    AND event_type = 'USER_MESSAGE_RECEIVED'
  GROUP BY invocation_id
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

# Targets population grouped by the observed-agent expression, returned by
# `count_by_agent` when the configured agent name matches nothing.
_MULTI_TURN_COUNT_BY_AGENT_SQL = f"""
  SELECT {_OBSERVED_AGENT_NAME_SQL} AS agent_name, COUNT(DISTINCT session_id) AS scanned
  FROM `{{table_ref}}`
  WHERE timestamp BETWEEN @window_start AND @window_end
    AND {_OBSERVED_AGENT_NAME_SQL} IS NOT NULL
    AND session_id IS NOT NULL
  GROUP BY agent_name
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

_SINGLE_TURN_COUNT_BY_AGENT_SQL = f"""
  SELECT {_OBSERVED_AGENT_NAME_SQL} AS agent_name, COUNT(DISTINCT invocation_id) AS scanned
  FROM `{{table_ref}}`
  WHERE timestamp BETWEEN @window_start AND @window_end
    AND {_OBSERVED_AGENT_NAME_SQL} IS NOT NULL
    AND event_type = 'USER_MESSAGE_RECEIVED'
  GROUP BY agent_name
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


# Event types that record a failure. Ingestion does not read NODE_ERROR rows,
# but a failed workflow node still marks the trajectory for weighting.
_WEIGHTED_ERROR_EVENTS_SQL = (
    "'TOOL_ERROR', 'LLM_ERROR', 'AGENT_ERROR', 'INVOCATION_ERROR', 'NODE_ERROR'"
)


def _build_finish_reason_sql(alias: str = "") -> str:
    """Build the SQL expression for a non-empty model finish reason.

    Args:
        alias: Optional trailing-dot table alias (for example ``"e."``).

    Returns:
        SQL expression evaluating to the finish reason, or NULL when empty.
    """
    return f"NULLIF(JSON_VALUE({alias}attributes, '$.finish_reason'), '')"


def _build_terminal_response_sql(alias: str = "") -> str:
    """Build the SQL predicate identifying a terminal ``LLM_RESPONSE`` row.

    The plugin sets ``cache_type`` on every final model response and
    ``finish_reason`` when the model reported one; streamed partial chunks
    carry neither, so a turn with a final response uses only those. Plugin
    versions that set neither, such as ADK 1.35's, mark no response final, and
    a turn without one uses every response, as the plugin's own views do.

    Args:
        alias: Optional trailing-dot table alias (for example ``"e."``).

    Returns:
        Boolean SQL predicate over one event row.
    """
    return (
        f"{alias}event_type = 'LLM_RESPONSE' AND ("
        f"{_build_finish_reason_sql(alias)} IS NOT NULL"
        f" OR JSON_VALUE({alias}attributes, '$.cache_type') IS NOT NULL)"
    )


# An empty string records no reason.
_FINISH_REASON_SQL = _build_finish_reason_sql()
_TERMINAL_RESPONSE_SQL = _build_terminal_response_sql()

_USAGE_COUNT_SQL = (
    "SAFE_CAST(JSON_VALUE(attributes, '$.usage_metadata.total_token_count')"
    " AS INT64)"
)

# ADK's built-in tool that hands a turn to another agent: it routes the turn
# rather than doing its work, and the plugin's own views leave it out of tool
# calls.
_TRANSFER_TOOL = "transfer_to_agent"

# Fields of a tool result that report a failure when they hold anything.
_TOOL_ERROR_FIELDS = ("error", "errors", "error_code", "errorCode")

# Fields of a tool result that report a failure when they are this boolean.
_TOOL_ERROR_FLAGS = (
    ("is_error", "true"),
    ("isError", "true"),
    ("success", "false"),
)

# The same flags one level down. A tool framework that wraps the answer of
# a tool (`{"success": true, "result": {"content": [...], "isError": true}}`)
# reports the failure in the `result` of the result.
_NESTED_TOOL_ERROR_FLAGS = (
    ("result.is_error", "true"),
    ("result.isError", "true"),
)


def _build_non_empty_json_sql(value: str) -> str:
    """Builds the test for a JSON value that holds something.

    Args:
        value: A JSON expression, possibly NULL.

    Returns:
        A BOOL expression: true for a non-empty string, array or object, a
        non-zero number, or ``true``; false for anything else, including NULL
        and JSON ``null``.
    """
    return f"""CASE JSON_TYPE({value})
            WHEN 'string' THEN JSON_VALUE({value}) != ''
            WHEN 'number' THEN SAFE_CAST(JSON_VALUE({value}) AS FLOAT64) != 0
            WHEN 'boolean' THEN JSON_VALUE({value}) = 'true'
            WHEN 'array' THEN ARRAY_LENGTH(JSON_QUERY_ARRAY({value})) > 0
            WHEN 'object' THEN ARRAY_LENGTH(JSON_KEYS({value}, 1)) > 0
            ELSE FALSE END"""


def _build_tool_reported_error_sql() -> str:
    """Builds the test for a ``TOOL_COMPLETED`` row whose result reports a failure.

    ADK 1.35's plugin records a tool that returns a failure, rather than
    raising one, as completed, so no error event marks it. Later versions
    record a result with ``is_error`` or ``isError`` true as an error, which
    ``has_error`` counts.

    Returns:
        A BOOL expression over one row: true for a result with a non-empty
        `_TOOL_ERROR_FIELDS` field, or a `_TOOL_ERROR_FLAGS` or
        `_NESTED_TOOL_ERROR_FLAGS` field holding its boolean; false otherwise.
    """
    tests = [
        _build_non_empty_json_sql(f"JSON_QUERY(content, '$.result.{field}')")
        for field in _TOOL_ERROR_FIELDS
    ] + [
        f"(JSON_TYPE(JSON_QUERY(content, '$.result.{field}')) = 'boolean'"
        f" AND JSON_VALUE(content, '$.result.{field}') = '{value}')"
        for field, value in (*_TOOL_ERROR_FLAGS, *_NESTED_TOOL_ERROR_FLAGS)
    ]
    # A flag test on a missing field is NULL, which would make the whole test
    # NULL for a result that reports no failure.
    return "event_type = 'TOOL_COMPLETED' AND COALESCE(\n          " + (
        "\n          OR ".join(tests) + ", FALSE)"
    )


def _build_measures_sql(id_column: str, table_ref: str) -> str:
    """Builds the risk measures of each session or invocation in the window.

    A turn is an invocation. The properties, per `sampling.MEASURE_COLUMNS`:

    - ``has_error``: an error event, from a tool, the model, an agent, the run
      or a workflow node.
    - ``has_abnormal_finish``: a model response whose finish reason is not
      in `sampling.NORMAL_FINISH_REASONS`, such as ``MAX_TOKENS``, ``SAFETY``
      or ``MALFORMED_FUNCTION_CALL``. Such a response has status ``OK`` and
      no error event.
    - ``has_tool_reported_error``: a ``TOOL_COMPLETED`` row whose result
      reports a failure (`_build_tool_reported_error_sql`).
    - ``busy_turn_calls``: the most ``TOOL_STARTING`` rows for one tool other
      than ``transfer_to_agent`` in one invocation.
    - ``total_tokens``: ``usage_metadata.total_token_count`` over the final
      model responses, or over every response of a turn that has none. On
      ADK 1.x with streaming, such a turn also counts the partial chunks.
    - ``slowest_turn_ms``: the longest time from an invocation's first event in
      the window to its last.

    Args:
        id_column: The unit measured: ``session_id`` or ``invocation_id``.
        table_ref: Fully-qualified agent events table.

    Returns:
        SQL subquery projecting `id_column` and `sampling.MEASURE_COLUMNS`.
    """
    if id_column == "invocation_id":
        turn_keys = "invocation_id"
        same_turn = "tools.invocation_id = turns.invocation_id"
    else:
        turn_keys = f"{id_column}, invocation_id"
        # A row without an invocation is still one turn of its session.
        same_turn = (
            f"tools.{id_column} = turns.{id_column}"
            " AND tools.invocation_id IS NOT DISTINCT FROM turns.invocation_id"
        )
    window = f"""timestamp BETWEEN @window_start AND @window_end
      AND {_OBSERVED_AGENT_NAME_SQL} = @agent_name
      AND {id_column} IS NOT NULL"""
    return f"""
  SELECT
    turns.{id_column},
    LOGICAL_OR(turns.has_error) AS has_error,
    LOGICAL_OR(turns.has_abnormal_finish) AS has_abnormal_finish,
    LOGICAL_OR(tools.has_tool_reported_error) AS has_tool_reported_error,
    MAX(tools.busy_turn_calls) AS busy_turn_calls,
    SUM(turns.total_tokens) AS total_tokens,
    MAX(turns.turn_ms) AS slowest_turn_ms
  FROM (
    SELECT
      {turn_keys},
      LOGICAL_OR(event_type IN ({_WEIGHTED_ERROR_EVENTS_SQL})) AS has_error,
      LOGICAL_OR(
        event_type = 'LLM_RESPONSE'
          AND {sampling.build_abnormal_finish_sql(_FINISH_REASON_SQL)}
      ) AS has_abnormal_finish,
      IF(
        LOGICAL_OR({_TERMINAL_RESPONSE_SQL}),
        SUM(IF({_TERMINAL_RESPONSE_SQL}, {_USAGE_COUNT_SQL}, NULL)),
        SUM(IF(event_type = 'LLM_RESPONSE', {_USAGE_COUNT_SQL}, NULL))
      ) AS total_tokens,
      TIMESTAMP_DIFF(MAX(timestamp), MIN(timestamp), MILLISECOND) AS turn_ms
    FROM `{table_ref}`
    WHERE {window}
    GROUP BY {turn_keys}
  ) AS turns
  LEFT JOIN (
    SELECT
      {turn_keys},
      LOGICAL_OR(has_tool_reported_error) AS has_tool_reported_error,
      MAX(calls) AS busy_turn_calls
    FROM (
      SELECT
        {turn_keys},
        JSON_VALUE(content, '$.tool') AS tool,
        LOGICAL_OR({_build_tool_reported_error_sql()}) AS has_tool_reported_error,
        -- A tool whose calls started before the window has no calls in it.
        NULLIF(COUNTIF(event_type = 'TOOL_STARTING'), 0) AS calls
      FROM `{table_ref}`
      WHERE {window}
        AND event_type IN ('TOOL_STARTING', 'TOOL_COMPLETED')
        AND JSON_VALUE(content, '$.tool') IS DISTINCT FROM '{_TRANSFER_TOOL}'
      GROUP BY {turn_keys}, tool
    )
    GROUP BY {turn_keys}
  ) AS tools ON {same_turn}
  GROUP BY turns.{id_column}
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


# Text-only, call-only, and single-part partial SSE rows carry no paired
# tool-call narration; filtering inside `ARRAY_AGG` omits them from `events`
# while letting `LOGICAL_OR` observe terminal `LLM_RESPONSE` markers across
# every row in the group.
_LLM_RESPONSE_FILTER_SQL = r"""(
    e.event_type != 'LLM_RESPONSE'
    OR (
      STRPOS(JSON_VALUE(e.content, '$.response'), "text: '") > 0
      AND REGEXP_CONTAINS(
        JSON_VALUE(e.content, '$.response'),
        r'(?:^| \| )call: '
      )
    )
  )"""


def _build_multi_turn_sql(target_ctes: str, table_ref: str) -> str:
    """Build the session-level ingestion query over the sampled sessions.

    Args:
        target_ctes: Common table expressions ending in ``TargetSessions``,
            which projects ``session_id`` and ``sampling``.
        table_ref: Fully-qualified table containing raw event telemetry.

    Returns:
        Complete multi-turn SQL query.
    """
    return f"""
WITH {target_ctes}
SELECT
  e.session_id,
  ANY_VALUE(t.{sampling.SAMPLING_COLUMN}) AS {sampling.SAMPLING_COLUMN},
  LOGICAL_OR({_build_terminal_response_sql("e.")}) AS has_terminal_llm_response,
  ARRAY_AGG(
    IF(
      {_LLM_RESPONSE_FILTER_SQL},
      STRUCT(
        e.invocation_id,
        e.event_type,
        {_EVENT_AUTHOR_SQL} AS agent,
        IF(e.event_type = 'LLM_REQUEST', NULL, e.content) AS content,
        e.error_message,
        IF(
          e.event_type = 'LLM_REQUEST',
          JSON_VALUE(e.content.system_prompt),
          NULL
        ) AS system_prompt,
        IF(
          e.event_type = 'LLM_REQUEST',
          JSON_QUERY(e.attributes, '$.tools'),
          NULL
        ) AS tools,
        IF(
          e.event_type = 'LLM_RESPONSE',
          {_build_terminal_response_sql("e.")},
          NULL
        ) AS is_final_response
      ),
      NULL
    )
    IGNORE NULLS
    ORDER BY e.timestamp ASC
  ) AS events
FROM `{table_ref}` AS e
JOIN TargetSessions AS t USING (session_id)
WHERE {_JOIN_BACK_WINDOW}
  AND e.event_type IN (
    'USER_MESSAGE_RECEIVED',
    'AGENT_STARTING',
    'LLM_REQUEST',
    'LLM_RESPONSE',
    'LLM_ERROR',
    'AGENT_RESPONSE',
    'AGENT_ERROR',
    'TOOL_STARTING',
    'TOOL_COMPLETED',
    'TOOL_ERROR',
    'TOOL_PAUSED',
    'INVOCATION_ERROR',
    'HITL_CREDENTIAL_REQUEST',
    'HITL_CONFIRMATION_REQUEST',
    'HITL_INPUT_REQUEST',
    'HITL_CREDENTIAL_REQUEST_COMPLETED',
    'HITL_CONFIRMATION_REQUEST_COMPLETED',
    'HITL_INPUT_REQUEST_COMPLETED',
    'A2A_INTERACTION'
)
  AND {_TOOL_PAUSED_FILTER_SQL}
GROUP BY e.session_id
"""  # noqa: S608 - may embed agent selector SQL, gated by precheck_selector's table guard and dry-run allowlist


def _build_single_turn_sql(target_ctes: str, table_ref: str) -> str:
    """Build the invocation-level ingestion query over the sampled invocations.

    Args:
        target_ctes: Common table expressions ending in ``TargetInvocations``,
            which projects ``invocation_id`` and ``sampling``.
        table_ref: Fully-qualified table containing raw event telemetry.

    Returns:
        Complete single-turn SQL query.
    """
    return f"""
WITH {target_ctes}
SELECT
  e.invocation_id,
  ANY_VALUE(t.{sampling.SAMPLING_COLUMN}) AS {sampling.SAMPLING_COLUMN},
  -- The conversation this turn was part of, so a reader can walk from one to
  -- the other. Not used to build the case, whose id is the invocation.
  ANY_VALUE(e.session_id) AS session_id,
  LOGICAL_OR({_build_terminal_response_sql("e.")}) AS has_terminal_llm_response,
  ARRAY_AGG(
    IF(
      {_LLM_RESPONSE_FILTER_SQL},
      STRUCT(
        e.event_type,
        {_EVENT_AUTHOR_SQL} AS agent,
        IF(e.event_type = 'LLM_REQUEST', NULL, e.content) AS content,
        e.error_message,
        IF(
          e.event_type = 'LLM_REQUEST',
          JSON_VALUE(e.content.system_prompt),
          NULL
        ) AS system_prompt,
        IF(
          e.event_type = 'LLM_REQUEST',
          JSON_QUERY(e.attributes, '$.tools'),
          NULL
        ) AS tools,
        IF(
          e.event_type = 'LLM_RESPONSE',
          {_build_terminal_response_sql("e.")},
          NULL
        ) AS is_final_response
      ),
      NULL
    )
    IGNORE NULLS
    ORDER BY e.timestamp ASC
  ) AS events
FROM `{table_ref}` AS e
JOIN TargetInvocations AS t USING (invocation_id)
WHERE {_JOIN_BACK_WINDOW}
  AND e.event_type IN (
    'USER_MESSAGE_RECEIVED',
    'AGENT_STARTING',
    'LLM_REQUEST',
    'LLM_RESPONSE',
    'LLM_ERROR',
    'AGENT_RESPONSE',
    'AGENT_ERROR',
    'TOOL_STARTING',
    'TOOL_COMPLETED',
    'TOOL_ERROR',
    'TOOL_PAUSED',
    'INVOCATION_ERROR',
    'HITL_CREDENTIAL_REQUEST',
    'HITL_CONFIRMATION_REQUEST',
    'HITL_INPUT_REQUEST',
    'HITL_CREDENTIAL_REQUEST_COMPLETED',
    'HITL_CONFIRMATION_REQUEST_COMPLETED',
    'HITL_INPUT_REQUEST_COMPLETED',
    'A2A_INTERACTION'
)
  AND {_TOOL_PAUSED_FILTER_SQL}
GROUP BY e.invocation_id
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


class BigQueryFetcher(BigQueryEvalCaseFetcher):
    """Fetches and shapes agent telemetry from BigQuery.

    Inherits all BigQuery job/paging plumbing from `BigQueryEvalCaseFetcher`;
    only the SQL templates and the (never-dropping, inline) row mapping
    are specific to the flat analytics-events schema.
    """

    TELEMETRY_SOURCE = selector.BIG_QUERY_SOURCE
    SELECTOR_TIME_COLUMN = "timestamp"
    STARTER_SELECTOR = _build_multi_turn_targets(
        f"session_id AS {selector.TARGET_COLUMN}"
    )
    SCHEMA_FILE = "agent_events.schema.json"

    def _resolve_candidates(self, metric_type: MetricType) -> tuple[str, str]:
        if metric_type is MetricType.MULTI_TURN:
            return self._resolve_multi_turn_targets(), "session_id"
        return self._substitute_table_ref(_SINGLE_TURN_TARGETS), "invocation_id"

    def _build_ingestion_sql(self, metric_type: MetricType) -> str:
        if metric_type is MetricType.MULTI_TURN:
            return _build_multi_turn_sql(
                self._build_target_ctes(metric_type, "TargetSessions"),
                self.table_ref,
            )
        return _build_single_turn_sql(
            self._build_target_ctes(metric_type, "TargetInvocations"),
            self.table_ref,
        )

    def _build_measures_sql(self, metric_type: MetricType) -> str:
        return _build_measures_sql(
            "session_id"
            if metric_type is MetricType.MULTI_TURN
            else "invocation_id",
            self.table_ref,
        )

    def _build_count_by_agent_sql(self, metric_type: MetricType) -> str:
        if metric_type is MetricType.MULTI_TURN:
            return self._substitute_table_ref(_MULTI_TURN_COUNT_BY_AGENT_SQL)
        return self._substitute_table_ref(_SINGLE_TURN_COUNT_BY_AGENT_SQL)

    def _resolve_multi_turn_targets(self) -> str:
        """Resolve the target session IDs for multi-turn ingestion.

        Returns:
            SQL fragment producing distinct ``session_id`` values.
        """
        return self._resolve_targets(_MULTI_TURN_TARGETS, "session_id")

    def _map_row(
        self, row: Mapping[str, Any], metric_type: MetricType
    ) -> MappedRow:
        """Build one `EvalCase` for ``metric_type``.

        Never drops or degrades a row: the analytics schema carries its content
        inline, so there is no payload to fail to resolve and nothing to parse
        that could come back short, so `_map_page` always classifies its rows
        as ingested.

        The ADK events table records no deployment revision, so
        `MappedRow.agent_revision` stays empty and this source's findings are
        attributed to a single unnamed revision. It records no OTel trace ids
        either, so `MappedRow.trace_ids` stays empty and this source's cases
        get no trace-console link -- a property of the telemetry, not of the
        trajectory store.

        Args:
            row: Query result row mapping.
            metric_type: Evaluation metric scope (single-turn or multi-turn).

        Returns:
            Mapped row carrying the evaluation case and metadata.
        """
        case = self.build_case(row, metric_type)
        return MappedRow(
            case=case,
            trajectory_id=str(case.eval_case_id or ""),
            session_id=row.get("session_id"),
        )

    @staticmethod
    def build_case(row: Mapping[str, Any], metric_type: MetricType) -> EvalCase:
        """Build one `EvalCase` for ``metric_type``.

        Each agent's `AgentConfig` carries its baseline instruction (see
        `_collect_agent_instructions`) and the first complete, non-empty
        toolset its ``LLM_REQUEST`` events logged. A later toolset that
        differs is attached to the events it governs, and a changed
        instruction is shown per `TurnInstructionTracker`, matching the Cloud
        Trace path.

        Args:
            row: Query result row mapping.
            metric_type: Ingestion scope (single-turn or multi-turn).

        Returns:
            Constructed evaluation case. An agent whose events logged no tools
            has `AgentConfig.tools` set to None.
        """
        is_multi_turn = metric_type is MetricType.MULTI_TURN
        events = _drop_started_tool_pauses(
            list(row.get("events") or []), is_multi_turn=is_multi_turn
        )
        events = _filter_conversational_llm_responses(
            events,
            is_multi_turn=is_multi_turn,
            has_terminal_llm_response=row.get("has_terminal_llm_response"),
        )
        events = _drop_propagated_errors(events)
        instructions = _collect_agent_instructions(events)
        tool_baselines = _collect_agent_tools(events)
        turn_events = _pair_with_active_config(events, tool_baselines)
        if metric_type is MetricType.MULTI_TURN:
            eval_case_id = row.get("session_id")
            turn_specs = _group_by_invocation(turn_events)
        else:
            eval_case_id = row.get("invocation_id")
            turn_specs = [(0, eval_case_id, turn_events)]

        agents = {
            name: AgentConfig(
                agent_id=name,
                instruction=instruction,
                tools=tool_baselines.get(name),
            )
            for name, instruction in instructions.items()
        }
        return EvalCase(
            eval_case_id=eval_case_id,
            agent_data=AgentData(
                agents=agents,
                turns=_build_turns(turn_specs, instructions),
            ),
        )


def _extract_event_type(event: Mapping[str, Any]) -> str | None:
    return event.get("event_type")


def _extract_content(event: Mapping[str, Any]) -> Mapping[str, Any]:
    """Return the event's ``content`` as a mapping (empty if absent).

    Args:
        event: Event mapping.

    Returns:
        Content mapping or empty dict if absent or invalid.
    """
    content = event.get("content")
    return content if isinstance(content, Mapping) else {}


def _drop_propagated_errors(
    events: list[Mapping[str, Any]],
) -> list[Mapping[str, Any]]:
    """Keep one error row for each failure.

    ADK logs one unhandled exception once per level it escapes: the failed
    step, an ``AGENT_ERROR`` for each enclosing agent, and an
    ``INVOCATION_ERROR``, all with the same ``error_message``. Keep only the
    row that started the failure, matching the Cloud Trace path, which keeps
    only the span that started an error. Any other row between two errors, such
    as an ``LLM_REQUEST`` after a callback handled the first one, ends the
    chain, so the next error is a new failure. Rows that concurrent work writes
    into the chain, such as a parallel tool call's result, end it as well, so
    that failure appears more than once.

    Args:
        events: Chronological sequence of event mappings.

    Returns:
        The events without each ``AGENT_ERROR`` or ``INVOCATION_ERROR`` whose
        previous row in the same invocation is an error row with the same
        ``error_message``.
    """
    previous: dict[Any, Mapping[str, Any]] = {}
    kept: list[Mapping[str, Any]] = []
    for event in events:
        invocation_id = event.get("invocation_id")
        before = previous.get(invocation_id)
        previous[invocation_id] = event
        if (
            _extract_event_type(event)
            in (_EVENT_AGENT_ERROR, _EVENT_INVOCATION_ERROR)
            and before is not None
            and _extract_event_type(before) in _ERROR_EVENTS
            and (before.get("error_message") or "")
            == (event.get("error_message") or "")
        ):
            continue
        kept.append(event)
    return kept


def _extract_pause_kind(event: Mapping[str, Any]) -> str | None:
    """Extract ``attributes.adk.pause_kind`` from a ``TOOL_PAUSED`` row.

    Args:
        event: Event mapping.

    Returns:
        The ``pause_kind`` string when present, or None when absent or invalid.
    """
    attributes = event.get("attributes")
    if isinstance(attributes, str):
        try:
            attributes = json.loads(attributes)
        except (json.JSONDecodeError, RecursionError):
            return None
    if not isinstance(attributes, Mapping):
        return None
    adk = attributes.get("adk")
    if not isinstance(adk, Mapping):
        return None
    pause_kind = adk.get("pause_kind")
    return pause_kind if isinstance(pause_kind, str) else None


def _extract_tool_args(content: Mapping[str, Any]) -> dict[str, Any] | None:
    """Extract tool call arguments safe for `FunctionCall.args`.

    The analytics plugin replaces oversized payloads with placeholder strings
    such as ``[SANITIZE_BUDGET_EXCEEDED]``. Passing a non-mapping value to
    `FunctionCall.args` fails Pydantic validation, so non-mapping values coerce
    to an empty dict while ``None`` is preserved.

    Args:
        content: Event ``content`` mapping.

    Returns:
        Argument dictionary, ``None`` when absent or null, or ``{}`` when
        ``args`` is a non-mapping value.
    """
    raw_args = content.get("args")
    if raw_args is None:
        return None
    if isinstance(raw_args, Mapping):
        return dict(raw_args)
    return {}


def _build_tool_call_key(
    event: Mapping[str, Any], *, is_multi_turn: bool
) -> tuple[Any, str, str] | None:
    """Build a matching key for pairing ``TOOL_PAUSED`` with ``TOOL_STARTING``.

    The key intentionally omits ``agent`` because ADK logs ``TOOL_PAUSED`` from
    the Runner's event callback under the invocation's starting agent while
    ``TOOL_STARTING`` logs under the active sub-agent executing the tool.

    Args:
        event: Event mapping for a tool pause or start row.
        is_multi_turn: Whether events span multiple invocations in one session.

    Returns:
        ``(invocation_scope, tool, canonical_args)`` when the row names a
        non-empty tool, or None for orphan or malformed rows.
    """
    content = _extract_content(event)
    tool = content.get("tool")
    if not isinstance(tool, str) or not tool:
        return None
    normalized_args = _extract_tool_args(content) or {}
    try:
        canonical_args = json.dumps(
            normalized_args,
            sort_keys=True,
            separators=(",", ":"),
            default=str,
        )
    except (TypeError, ValueError, RecursionError):
        canonical_args = repr(normalized_args)
    invocation_scope = event.get("invocation_id") if is_multi_turn else None
    return (invocation_scope, tool, canonical_args)


def _drop_started_tool_pauses(
    events: list[Mapping[str, Any]], *, is_multi_turn: bool
) -> list[Mapping[str, Any]]:
    """Drop HITL, orphan, and already-started ``TOOL_PAUSED`` rows.

    ADK logs ``TOOL_PAUSED`` when a long-running tool call appears on an event,
    before tool execution starts. Server-executed tools continue immediately to
    ``TOOL_STARTING`` in the same invocation, whereas client-handled pauses stop
    before ``before_tool_callback`` and never log ``TOOL_STARTING``. Matching
    each pending pause one-for-one against a later ``TOOL_STARTING`` in FIFO
    order keeps unstarted pauses without duplicating server-executed calls or
    canceling a later pause that reuses earlier arguments.

    Args:
        events: Chronological sequence of event mappings.
        is_multi_turn: Whether events belong to a multi-turn session row.

    Returns:
        Events with duplicate, HITL, and orphan ``TOOL_PAUSED`` rows omitted.
    """
    kept: list[Mapping[str, Any] | None] = []
    pending_pauses: dict[tuple[Any, str, str], deque[int]] = {}
    for event in events:
        event_type = _extract_event_type(event)
        if event_type == _EVENT_TOOL_PAUSED:
            pause_kind = _extract_pause_kind(event)
            if pause_kind is not None and pause_kind != _PAUSE_KIND_TOOL:
                continue
            key = _build_tool_call_key(event, is_multi_turn=is_multi_turn)
            if key is None or key[1] in _HITL_TOOLS:
                continue
            pending_pauses.setdefault(key, deque()).append(len(kept))
            kept.append(event)
            continue
        if event_type == _EVENT_TOOL_STARTING:
            key = _build_tool_call_key(event, is_multi_turn=is_multi_turn)
            if key is not None:
                queue = pending_pauses.get(key)
                if queue:
                    kept[queue.popleft()] = None
        kept.append(event)
    return [event for event in kept if event is not None]


def _collect_agent_instructions(
    events: list[Mapping[str, Any]],
) -> dict[str, str | None]:
    """Map every distinct agent in a session to its instruction text.

    Prefers the system prompt of the agent's first ``LLM_REQUEST``.

    Args:
        events: Chronological sequence of event mappings.

    Returns:
        An ordered ``{agent_name: instruction_text}`` mapping (first-seen
        order) covering every distinct agent that emitted at least one
        event in ``events``. Instruction text is ``None`` for agents whose
        events carry neither instruction.
    """
    agents: dict[str, str | None] = {}
    authored: dict[str, str | None] = {}
    for event in events:
        agent = event.get("agent")
        if not agent:
            continue
        agents.setdefault(agent, None)
        event_type = _extract_event_type(event)
        if event_type == _EVENT_LLM_REQUEST and agents[agent] is None:
            agents[agent] = _extract_llm_request_instruction(event)
        elif (
            event_type == _EVENT_AGENT_STARTING and authored.get(agent) is None
        ):
            authored[agent] = _extract_agent_starting_instruction(event)
    return {
        agent: instruction if instruction is not None else authored.get(agent)
        for agent, instruction in agents.items()
    }


def _extract_llm_request_instruction(event: Mapping[str, Any]) -> str | None:
    """Resolved system prompt from an ``LLM_REQUEST`` event.

    Args:
        event: Event mapping.

    Returns:
        System prompt string, or None if absent or empty.
    """
    system_prompt = event.get("system_prompt")
    return (
        system_prompt
        if isinstance(system_prompt, str) and system_prompt
        else None
    )


def _extract_agent_starting_instruction(event: Mapping[str, Any]) -> str | None:
    """Instruction text from an ``AGENT_STARTING`` event's content.

    Args:
        event: Event mapping.

    Returns:
        Instruction text string, or None if absent.
    """
    content = event.get("content")
    if isinstance(content, str):
        return content
    return _extract_content(event).get("text")


def _extract_llm_request_tools(event: Mapping[str, Any]) -> list[Tool]:
    """Extract the toolset an ``LLM_REQUEST`` event offered to the model.

    The plugin logs either bare tool names or declaration dicts with ``name``,
    ``description``, and ``parameters``. The value arrives as a list from a
    JSON column, or as JSON text from a STRING column.

    Args:
        event: Event mapping.

    Returns:
        A single-element list holding one `Tool` with the parsed declarations.
        Empty when the event logged no tools, a non-list value, or a list the
        plugin cut short (an incomplete toolset would make every dropped tool
        look like one the agent was not given).
    """
    value = event.get("tools")
    if isinstance(value, str):
        try:
            value = json.loads(value)
        except json.JSONDecodeError:
            return []
    if not isinstance(value, list) or _has_budget_marker(value):
        return []
    return parse_tools_list(
        [
            item
            for item in value
            if not (isinstance(item, str) and item in _PLUGIN_PLACEHOLDERS)
        ]
    )


def _has_budget_marker(value: Any) -> bool:
    """Check whether the plugin cut entries from ``value`` to fit its budget.

    Args:
        value: Decoded JSON value. The marker can stand in for a list item, a
            mapping key or a value at any depth.

    Returns:
        True if the budget marker appears anywhere in ``value``.
    """
    if isinstance(value, str):
        return value == _PLUGIN_BUDGET_MARKER
    if isinstance(value, Mapping):
        return any(
            key == _PLUGIN_BUDGET_MARKER or _has_budget_marker(item)
            for key, item in value.items()
        )
    if isinstance(value, list):
        return any(_has_budget_marker(item) for item in value)
    return False


def _collect_agent_tools(
    events: list[Mapping[str, Any]],
) -> dict[str, list[Tool]]:
    """Map each agent to the first non-empty toolset its ``LLM_REQUEST``s logged.

    Args:
        events: Chronological sequence of event mappings.

    Returns:
        A ``{agent_name: tools}`` mapping. Agents that logged no tools are
        absent.
    """
    baselines: dict[str, list[Tool]] = {}
    for event in events:
        agent = event.get("agent")
        if (
            not agent
            or agent in baselines
            or _extract_event_type(event) != _EVENT_LLM_REQUEST
        ):
            continue
        tools = _extract_llm_request_tools(event)
        if tools:
            baselines[agent] = tools
    return baselines


def _pair_with_active_config(
    events: list[Mapping[str, Any]],
    tool_baselines: Mapping[str, list[Tool]],
) -> list[_PairedEvent]:
    """Drop configuration rows, pairing each remaining event with its active config.

    ``LLM_REQUEST`` and ``AGENT_STARTING`` rows carry configuration, not
    conversation, and an unmapped event would reach the reviewer as an empty
    message. An ``LLM_REQUEST`` without a system prompt or usable tools preserves the
    agent's previous value for that field. Toolsets are compared against the
    baseline once per ``LLM_REQUEST`` rather than per event, because the
    comparison serializes every declaration on both sides.

    Args:
        events: Chronological sequence of event mappings.
        tool_baselines: First non-empty toolset of each agent, keyed by agent
            name.

    Returns:
        Each conversational event paired with its agent's active instruction and
        any active toolset that differs from the baseline.
    """
    active_instructions: dict[str, str] = {}
    changed_tools: dict[str, list[Tool] | None] = {}
    paired: list[_PairedEvent] = []
    for event in events:
        agent = event.get("agent")
        event_type = _extract_event_type(event)
        if event_type == _EVENT_LLM_REQUEST and agent:
            instruction = _extract_llm_request_instruction(event)
            if instruction:
                active_instructions[agent] = instruction
            tools = _extract_llm_request_tools(event)
            if tools:
                changed_tools[agent] = (
                    None
                    if is_equivalent_toolset(
                        tools, tool_baselines.get(agent, [])
                    )
                    else tools
                )
        if event_type in _CONFIGURATION_EVENTS:
            continue
        paired.append(
            _PairedEvent(
                event=event,
                instruction=active_instructions.get(agent) if agent else None,
                active_tools=changed_tools.get(agent) if agent else None,
            )
        )
    return paired


def _group_by_invocation(
    events: list[_PairedEvent],
) -> list[tuple[int, str | None, list[_PairedEvent]]]:
    """Group events by ``invocation_id`` into ``(turn_index, turn_id, events)`` tuples.

    Args:
        events: List of paired events.

    Returns:
        List of tuples containing turn index, invocation ID, and associated paired events.
    """
    order: list[str | None] = []
    grouped: dict[str | None, list[_PairedEvent]] = {}
    for paired in events:
        invocation_id = paired.event.get("invocation_id")
        if invocation_id not in grouped:
            grouped[invocation_id] = []
            order.append(invocation_id)
        grouped[invocation_id].append(paired)
    return [
        (index, invocation_id, grouped[invocation_id])
        for index, invocation_id in enumerate(order)
    ]


def _build_turns(
    turn_specs: list[tuple[int, str | None, list[_PairedEvent]]],
    baselines: Mapping[str, str | None],
) -> list[ConversationTurn]:
    """Build `ConversationTurn`s from ``(turn_index, turn_id, events)`` tuples.

    Each turn uses a fresh `TurnInstructionTracker` so the turn reads on its
    own: a changed system instruction appears in ``state_delta`` on the first
    event the agent authors under it in the turn, and again whenever it changes
    within the turn.

    Args:
        turn_specs: List of (turn_index, turn_id, paired_events) specifications.
        baselines: Baseline instructions keyed by agent name, from the case's
            `AgentConfig`s.

    Returns:
        List of assembled conversation turns.
    """
    return [
        ConversationTurn(
            turn_index=index,
            turn_id=turn_id,
            events=_build_turn_events(events, baselines),
        )
        for index, turn_id, events in turn_specs
    ]


def _build_turn_events(
    events: list[_PairedEvent], baselines: Mapping[str, str | None]
) -> list[AgentEvent]:
    """Build the `AgentEvent`s of one turn.

    Args:
        events: Ordered paired events for the turn.
        baselines: Baseline instructions keyed by agent name.

    Returns:
        Turn events with changed instructions in `state_delta` per
        `TurnInstructionTracker`, and a toolset that differs from the agent's
        baseline in `active_tools`.
    """
    tracker = TurnInstructionTracker(baselines)
    agent_events: list[AgentEvent] = []
    for paired in events:
        author = _resolve_event_author(paired.event)
        agent_events.append(
            AgentEvent(
                author=author,
                content=_build_event_content(paired.event),
                state_delta=tracker.build_state_delta(
                    paired.event.get("agent"), author, paired.instruction
                ),
                active_tools=paired.active_tools,
            )
        )
    return agent_events


def _build_event_part(event: Mapping[str, Any]) -> Part:
    """Build the `Part` for one event based on its type.

    Args:
        event: Event mapping.

    Returns:
        SDK Part representing the event payload.
    """
    event_type = _extract_event_type(event)
    content = _extract_content(event)
    if event_type == _EVENT_USER_MESSAGE:
        return Part(text=content.get("text_summary"))
    if event_type == _EVENT_AGENT_RESPONSE:
        return Part(text=_unwrap_formatted_text(content.get("response")))
    if event_type == _EVENT_LLM_RESPONSE:
        return Part(
            text=_extract_tool_call_response_text(content.get("response"))
        )
    if (
        event_type in (_EVENT_TOOL_STARTING, _EVENT_TOOL_PAUSED)
        or event_type in _HITL_REQUEST_EVENTS
    ):
        return Part(
            function_call=FunctionCall(
                name=content.get("tool"), args=_extract_tool_args(content)
            )
        )
    if (
        event_type == _EVENT_TOOL_COMPLETED
        or event_type in _HITL_COMPLETED_EVENTS
    ):
        return Part(
            function_response=FunctionResponse(
                name=content.get("tool"),
                response=_to_response_dict(content.get("result")),
            )
        )
    if event_type == _EVENT_TOOL_ERROR:
        return Part(
            function_response=FunctionResponse(
                name=content.get("tool"),
                response={"error": _resolve_error_message(event, content)},
            )
        )
    if event_type in _RUNTIME_ERROR_EVENTS:
        return Part(
            function_response=FunctionResponse(
                name=_RUNTIME_ERROR_EVENTS[event_type],
                response={"error": _resolve_error_message(event, content)},
            )
        )
    if event_type == _EVENT_A2A_INTERACTION:
        return Part(
            function_response=FunctionResponse(
                name="a2a_response",
                response=_build_a2a_response_payload(content),
            )
        )
    return Part()


def _unwrap_formatted_text(value: Any) -> Any:
    """Recovers the model's text from a reply the plugin formatted.

    A reply made only of text parts loses its `text: '...'` wrappers, its parts
    joined by newlines.

    Args:
        value: The ``response`` the plugin logged.

    Returns:
        The reply's text, or ``value`` unchanged when it holds another kind of
        part or is not in the plugin's format.
    """
    if not isinstance(value, str):
        return value
    text = _FORMATTED_TEXT.fullmatch(value)
    if text is None or _FORMATTED_OTHER_PART.search(value):
        return value
    return text.group(1).replace("' | text: '", "\n")


def _is_formatted_part_start(value: str, index: int) -> bool:
    """Check whether ``value[index:]`` begins a ``_format_content`` part header.

    Uses anchored prefix matches bounded by the next delimiter (or 64-character
    label cap) so checking every separator stays O(n) amortized across
    ``value``.

    Args:
        value: Formatted ``content.response`` string.
        index: Character offset to inspect.

    Returns:
        True if ``value[index:]`` starts a ``_format_content`` segment header.
    """
    if value.startswith(_TEXT_SEGMENT_PREFIX, index):
        return True
    if value.startswith(("call: ", "resp: "), index):
        return _TOOL_NAME_PART_RE.match(value, index) is not None
    if value.startswith("Executable code (", index):
        return _EXEC_CODE_PART_RE.match(value, index) is not None
    if value.startswith("Code execution result (", index):
        return _CODE_RESULT_PART_RE.match(value, index) is not None
    if value.startswith(_OTHER_SEGMENT, index):
        end = index + len(_OTHER_SEGMENT)
        return end == len(value) or value.startswith(_SEGMENT_SEPARATOR, end)
    return False


def _extract_tool_call_response_text(value: Any) -> str | None:
    """Extract text parts from a formatted ``LLM_RESPONSE`` carrying a tool call.

    The analytics plugin skips ``AGENT_RESPONSE`` whenever a model event
    includes a function call, leaving any accompanying narration only inside
    ``LLM_RESPONSE.content.response`` formatted by ``_format_content``
    (``text: '...'`` and ``call: <tool>`` segments joined by ``" | "``).

    Note: ``_format_content`` renders ``thought=True`` parts and visible text
    parts identically as ``text: '...'``, and ``LLM_RESPONSE`` rows record an
    empty ``content_parts`` array, so thought text emitted when
    ``include_thoughts=True`` is indistinguishable from visible narration in
    this payload.

    Args:
        value: The ``content.response`` value logged on ``LLM_RESPONSE``.

    Returns:
        Non-whitespace text segments joined by ``"\\n"`` in part order when
        ``value`` contains at least one valid ``call: <tool>`` segment and at
        least one ``text: '...'`` segment with non-whitespace content;
        ``None`` otherwise.
    """
    if not isinstance(value, str) or not _is_formatted_part_start(value, 0):
        return None

    texts: list[str] = []
    has_call = False
    seg_start = 0
    in_text = value.startswith(_TEXT_SEGMENT_PREFIX, 0)
    is_atomic = value.startswith(("call: ", "resp: ", _OTHER_SEGMENT), 0)
    cursor = _TEXT_SEGMENT_PREFIX_LEN if in_text else 0

    while True:
        sep = value.find(_SEGMENT_SEPARATOR, cursor)
        if sep == -1:
            seg = value[seg_start:]
            if in_text:
                if len(seg) < _MIN_CLOSED_TEXT_SEGMENT_LEN or not seg.endswith(
                    "'"
                ):
                    return None
                segment_text = seg[_TEXT_SEGMENT_PREFIX_LEN:-1]
                if segment_text.strip():
                    texts.append(segment_text)
            elif seg.startswith("call: "):
                if _TOOL_NAME_PART_RE.fullmatch(seg) is None:
                    return None
                has_call = True
            break

        next_start = sep + _SEGMENT_SEPARATOR_LEN
        if is_atomic:
            # Atomic segments (`call: <name>`, `resp: <name>`, `other`) cannot
            # contain `" | "`, so the next offset must begin a valid part.
            if not _is_formatted_part_start(value, next_start):
                return None
            if value.startswith("call: ", seg_start):
                has_call = True
        elif in_text:
            # A `text: '...'` segment closes only where `'` precedes `" | "`
            # and the next offset begins another formatted part.
            if (
                sep < seg_start + _MIN_CLOSED_TEXT_SEGMENT_LEN
                or value[sep - 1] != "'"
                or not _is_formatted_part_start(value, next_start)
            ):
                cursor = next_start
                continue
            segment_text = value[seg_start + _TEXT_SEGMENT_PREFIX_LEN : sep - 1]
            if segment_text.strip():
                texts.append(segment_text)
        elif not _is_formatted_part_start(value, next_start):
            cursor = next_start
            continue

        seg_start = next_start
        in_text = value.startswith(_TEXT_SEGMENT_PREFIX, seg_start)
        is_atomic = value.startswith(
            ("call: ", "resp: ", _OTHER_SEGMENT), seg_start
        )
        cursor = seg_start + (_TEXT_SEGMENT_PREFIX_LEN if in_text else 0)

    if not has_call or not texts:
        return None
    return "\n".join(texts)


def _is_terminal_llm_response(event: Mapping[str, Any]) -> bool | None:
    """Determine whether an ``LLM_RESPONSE`` row represents a final response.

    Args:
        event: Projected or raw ``LLM_RESPONSE`` event mapping.

    Returns:
        ``True`` when marked terminal (projected flag, ``finish_reason``, or
        ``cache_type``), ``False`` when marked partial or lacking terminal
        attributes on a row with attributes, or ``None`` when neither signal is
        present on the mapping.
    """
    flag = event.get("is_final_response")
    if isinstance(flag, bool):
        return flag
    raw_attrs = event.get("attributes")
    if isinstance(raw_attrs, str):
        try:
            parsed_attrs: Any = json.loads(raw_attrs)
        except json.JSONDecodeError:
            parsed_attrs = None
    else:
        parsed_attrs = raw_attrs
    if isinstance(parsed_attrs, Mapping):
        finish_reason = parsed_attrs.get("finish_reason")
        cache_type = parsed_attrs.get("cache_type")
        if (isinstance(finish_reason, str) and bool(finish_reason)) or (
            isinstance(cache_type, str) and bool(cache_type)
        ):
            return True
        return False
    return None


def _filter_conversational_llm_responses(
    events: list[Mapping[str, Any]],
    *,
    is_multi_turn: bool,
    has_terminal_llm_response: bool | None = None,
) -> list[Mapping[str, Any]]:
    """Keep only terminal ``LLM_RESPONSE`` rows that narrate a tool call.

    1. When the query observed a terminal ``LLM_RESPONSE`` in the group
       (``has_terminal_llm_response=True``) or an invocation in ``events``
       carries one, drop non-terminal SSE partial chunks; when none are marked
       (such as ADK 1.35 tables), keep unmarked rows.
    2. Require ``_extract_tool_call_response_text`` to find both non-whitespace
       text and a tool call so empty, whitespace-only, text-only, call-only,
       and malformed rows never become turn events or consume
       ``TurnInstructionTracker`` state deltas.
    3. Drop an ``LLM_RESPONSE`` followed before the next invocation-wide or
       same-agent step boundary by an ``AGENT_RESPONSE`` from the same agent,
       preventing duplicate replies when plain-text prose mimics
       ``' | call: <name>``.

    Args:
        events: Chronological sequence of event mappings.
        is_multi_turn: True when events span a multi-turn session keyed by
            ``invocation_id``; False for a single-turn invocation.
        has_terminal_llm_response: Optional group-level ``LOGICAL_OR`` result
            computed across all ``LLM_RESPONSE`` rows before ``ARRAY_AGG``
            filtering; ``None`` falls back to inspecting ``events``.

    Returns:
        Event list with non-conversational or duplicate ``LLM_RESPONSE`` rows
        removed.
    """
    has_terminal_by_inv: dict[Any, bool] = {}
    for event in events:
        if _extract_event_type(event) != _EVENT_LLM_RESPONSE:
            continue
        inv_id = event.get("invocation_id") if is_multi_turn else None
        if _is_terminal_llm_response(event) is True:
            has_terminal_by_inv[inv_id] = True

    kept: list[Mapping[str, Any]] = []
    total = len(events)
    for index, event in enumerate(events):
        if _extract_event_type(event) != _EVENT_LLM_RESPONSE:
            kept.append(event)
            continue

        inv_id = event.get("invocation_id") if is_multi_turn else None
        if (
            has_terminal_llm_response is True
            or has_terminal_by_inv.get(inv_id, False)
        ) and _is_terminal_llm_response(event) is False:
            continue

        content = _extract_content(event)
        if _extract_tool_call_response_text(content.get("response")) is None:
            continue

        agent = event.get("agent")
        followed_by_agent_response = False
        for later_index in range(index + 1, total):
            later = events[later_index]
            later_inv = later.get("invocation_id") if is_multi_turn else None
            if later_inv != inv_id:
                continue
            later_type = _extract_event_type(later)
            if later_type in _INVOCATION_STEP_BOUNDARY_EVENTS:
                break
            if later.get("agent") != agent:
                continue
            if later_type == _EVENT_AGENT_RESPONSE:
                followed_by_agent_response = True
                break
            if later_type in _AGENT_STEP_BOUNDARY_EVENTS:
                break
        if followed_by_agent_response:
            continue

        kept.append(event)
    return kept


def _resolve_error_message(
    event: Mapping[str, Any], content: Mapping[str, Any]
) -> str:
    """Choose the text that describes an error event.

    The plugin writes the error text to ``error_message``, which can be empty
    (for example, on a timeout with no message). From a traceback, only the
    last line is used because it names the exception type and message, whereas
    the full traceback is long and contains file paths.

    Args:
        event: Error event mapping.
        content: The event's ``content`` mapping.

    Returns:
        The first non-empty string among ``error_message``, ``content["error"]``,
        and the last non-empty line of ``content["error_traceback"]``, or
        ``"error"``.
    """
    message = event.get("error_message")
    if isinstance(message, str) and message:
        return message
    error = content.get("error")
    if isinstance(error, str) and error:
        return error
    error_traceback = content.get("error_traceback")
    if isinstance(error_traceback, str):
        for line in reversed(error_traceback.splitlines()):
            if line.strip():
                return line.strip()
    return "error"


def _to_response_dict(value: Any) -> dict[str, Any]:
    """Coerce a tool result into a `FunctionResponse.response` dict.

    Args:
        value: Raw tool result value.

    Returns:
        Dictionary payload suitable for FunctionResponse.
    """
    if value is None:
        return {}
    if isinstance(value, dict):
        return value
    return {"output": value}


def _build_a2a_response_payload(content: Mapping[str, Any]) -> dict[str, Any]:
    """Distil an A2A_INTERACTION ``content`` into a function-response payload.

    Args:
        content: Event content mapping.

    Returns:
        Dictionary payload representing the agent-to-agent interaction response.
    """
    if not content:
        return {"error": "no_response"}
    texts = [
        part.get("text")
        for artifact in content.get("artifacts") or []
        for part in artifact.get("parts") or []
        if part.get("kind") == "text" and part.get("text")
    ]
    payload: dict[str, Any] = {}
    if texts:
        payload["text"] = "\n".join(texts)
    status_state = (content.get("status") or {}).get("state")
    if status_state:
        payload["status"] = status_state
    return payload or {"error": "no_artifact"}


def _build_event_content(event: Mapping[str, Any]) -> Content:
    """Build a `Content` (single part) for one event.

    Args:
        event: Event mapping.

    Returns:
        SDK Content object.
    """
    return Content(
        parts=[_build_event_part(event)], role=_resolve_event_role(event)
    )


def _resolve_event_role(event: Mapping[str, Any]) -> str:
    """Resolve the role of an event: ``user`` for input and runtime failures, else ``model``.

    The agent runtime, not the model, records runtime failures, so they take
    the ``user`` role to match the Cloud Trace path.

    Args:
        event: Event mapping.

    Returns:
        Role string ('user' or 'model').
    """
    event_type = _extract_event_type(event)
    if (
        event_type == _EVENT_USER_MESSAGE
        or event_type in _HITL_COMPLETED_EVENTS
        or event_type in _RUNTIME_ERROR_EVENTS
    ):
        return "user"
    return "model"


def _resolve_event_author(event: Mapping[str, Any]) -> str | None:
    """Author of an event: ``user`` for user messages, else its agent.

    Args:
        event: Event mapping.

    Returns:
        Author identifier or 'user'.
    """
    event_type = _extract_event_type(event)
    if (
        event_type == _EVENT_USER_MESSAGE
        or event_type in _HITL_COMPLETED_EVENTS
    ):
        return "user"
    return event.get("agent")
