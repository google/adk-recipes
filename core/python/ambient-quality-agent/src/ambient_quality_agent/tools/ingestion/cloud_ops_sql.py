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

"""Shared BigQuery SQL builders for Cloud Trace `_AllSpans` fetchers.

Neutral with respect to downstream trajectory format (`AgentData` or ATIF):
both `CloudOpsFetcher` and `CloudOpsAtifFetcher` build their candidate queries,
weighted sampling measures, per-agent counts, and payload ref checks from this
module.
"""

from __future__ import annotations

from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import sampling

# OpenTelemetry GenAI span attribute keys queried in BigQuery SQL.
ATTR_AGENT_NAME = "gen_ai.agent.name"
ATTR_WORKFLOW_NAME = "gen_ai.workflow.name"
ATTR_SESSION_ID = "gen_ai.conversation.id"
ATTR_INPUT_MESSAGES = "gen_ai.input.messages"
ATTR_OUTPUT_MESSAGES = "gen_ai.output.messages"
ATTR_SYSTEM_INSTRUCTIONS = "gen_ai.system_instructions"
ATTR_TOOL_DEFINITIONS = "gen_ai.tool.definitions"

# Root spans for ADK `Workflow` roots set `gen_ai.workflow.name` without
# `gen_ai.agent.name`; `LlmAgent` spans set `gen_ai.agent.name` (and schema 2
# `invoke_workflow` spans mirror it on `gen_ai.workflow.name`).
SPAN_ENTITY_NAME_SQL = (
    f"""COALESCE(JSON_VALUE(attributes, '$."{ATTR_AGENT_NAME}"'), """
    f"""JSON_VALUE(attributes, '$."{ATTR_WORKFLOW_NAME}"'))"""
)

_ATTR_OPERATION_NAME = "gen_ai.operation.name"
_ATTR_FINISH_REASONS = "gen_ai.response.finish_reasons"
_ATTR_INPUT_TOKENS = "gen_ai.usage.input_tokens"
_ATTR_OUTPUT_TOKENS = "gen_ai.usage.output_tokens"
_ATTR_TOOL_NAME = "gen_ai.tool.name"


def build_multi_turn_targets(id_column: str) -> str:
    """Builds the multi-turn targets subquery projecting the session as `id_column`.

    Args:
        id_column: Column name the session ID is projected and grouped as.

    Returns:
        SQL subquery template containing a ``{table_ref}`` placeholder.
    """
    return f"""
  SELECT JSON_VALUE(attributes, '$."{ATTR_SESSION_ID}"') AS {id_column}
  FROM `{{table_ref}}`
  WHERE start_time BETWEEN @window_start AND @window_end
    AND {SPAN_ENTITY_NAME_SQL} = @agent_name
    AND JSON_VALUE(attributes, '$."{ATTR_SESSION_ID}"') IS NOT NULL
  GROUP BY {id_column}
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


MULTI_TURN_TARGETS = build_multi_turn_targets("session_id")

SINGLE_TURN_TARGETS = f"""
  SELECT trace_id
  FROM `{{table_ref}}`
  WHERE start_time BETWEEN @window_start AND @window_end
    AND {SPAN_ENTITY_NAME_SQL} = @agent_name
  GROUP BY trace_id
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

# The two targets above without their agent filter, counted per agent: what
# `count_by_agent` reports when the configured name matched nothing.
MULTI_TURN_COUNT_BY_AGENT_SQL = f"""
  SELECT
    {SPAN_ENTITY_NAME_SQL} AS agent_name,
    COUNT(DISTINCT JSON_VALUE(attributes, '$."{ATTR_SESSION_ID}"')) AS scanned
  FROM `{{table_ref}}`
  WHERE start_time BETWEEN @window_start AND @window_end
    AND {SPAN_ENTITY_NAME_SQL} IS NOT NULL
    AND JSON_VALUE(attributes, '$."{ATTR_SESSION_ID}"') IS NOT NULL
  GROUP BY agent_name
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized

SINGLE_TURN_COUNT_BY_AGENT_SQL = f"""
  SELECT
    {SPAN_ENTITY_NAME_SQL} AS agent_name,
    COUNT(DISTINCT trace_id) AS scanned
  FROM `{{table_ref}}`
  WHERE start_time BETWEEN @window_start AND @window_end
    AND {SPAN_ENTITY_NAME_SQL} IS NOT NULL
  GROUP BY agent_name
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


# The attribute keys, on a span or on its log entries' labels, under which
# ingestion finds a ``gs://`` pointer to offloaded content.
PAYLOAD_REF_KEYS = tuple(
    f"{key}_ref"
    for key in (
        ATTR_INPUT_MESSAGES,
        ATTR_OUTPUT_MESSAGES,
        ATTR_SYSTEM_INSTRUCTIONS,
        ATTR_TOOL_DEFINITIONS,
    )
)

_SPAN_PAYLOAD_REF = "COALESCE({})".format(
    ", ".join(
        f"""JSON_VALUE(attributes, '$."{key}"')""" for key in PAYLOAD_REF_KEYS
    )
)

# One payload reference among the spans of the agent's traces. The agent name is
# on the agent's own spans, not necessarily on the model-call spans that carry
# the reference, so the traces are selected first, as ingestion does.
PAYLOAD_REF_SQL = f"""
SELECT {_SPAN_PAYLOAD_REF} AS ref
FROM `{{table_ref}}`
WHERE start_time BETWEEN @window_start AND @window_end
  AND trace_id IN ({SINGLE_TURN_TARGETS})
  AND {_SPAN_PAYLOAD_REF} IS NOT NULL
LIMIT 1
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


def _build_attribute_sql(key: str) -> str:
    """Builds a span attribute read as a string, from the spans table ``s``.

    Args:
        key: OpenTelemetry attribute key.

    Returns:
        A STRING expression, NULL where the span lacks the attribute.
    """
    return f"""JSON_VALUE(s.attributes, '$."{key}"')"""


def _build_token_sql(key: str) -> str:
    """Builds a span's token count attribute read as an integer.

    Args:
        key: OpenTelemetry attribute key of the count.

    Returns:
        An INT64 expression, NULL where the span lacks the attribute.
    """
    return f"SAFE_CAST({_build_attribute_sql(key)} AS INT64)"


_FINISH_REASON_TEXT_SQL = (
    f"NULLIF({_build_attribute_sql(_ATTR_FINISH_REASONS)}, '')"
)

# The span's finish reasons. OpenTelemetry defines the attribute as a string
# array; the second read accepts an exporter that wrote the array as JSON text,
# and the third one that wrote a single reason as a plain string. An empty
# string records no reason.
_FINISH_REASONS_SQL = f"""COALESCE(
          JSON_VALUE_ARRAY(s.attributes, '$."{_ATTR_FINISH_REASONS}"'),
          JSON_VALUE_ARRAY({_FINISH_REASON_TEXT_SQL}),
          IF({_FINISH_REASON_TEXT_SQL} IS NULL, NULL, [{_FINISH_REASON_TEXT_SQL}])
        )"""


def _build_trace_measures_sql(table_ref: str) -> str:
    """Builds the risk measures of every trace in the window, one turn each.

    Reads every span, not only the agent's: execution spans such as
    ``execute_tool`` may carry neither the agent name nor the session id, so
    they are tied to a trajectory by ``trace_id`` alone.

    Args:
        table_ref: Fully-qualified spans table.

    Returns:
        SQL subquery projecting ``trace_id``, `sampling.MEASURE_COLUMNS` with
        ``turn_ms`` for ``slowest_turn_ms``, and one row per trace.
    """
    operation = _build_attribute_sql(_ATTR_OPERATION_NAME)
    input_tokens = _build_token_sql(_ATTR_INPUT_TOKENS)
    output_tokens = _build_token_sql(_ATTR_OUTPUT_TOKENS)
    # ADK fails an `execute_tool` span both when the tool raises, which also
    # records an `exception` event, and when the tool's result reports a
    # failure, which records none.
    tool_reported_error = f"""COALESCE(
          {operation} = 'execute_tool'
            AND s.status.code = 2
            AND NOT EXISTS(
              SELECT 1 FROM UNNEST(s.events) AS event
              WHERE event.name = 'exception'
            ),
          FALSE
        )"""  # noqa: S608 - trusted identifiers and fixed SQL
    return f"""
    SELECT
      spans.trace_id,
      spans.has_error,
      spans.has_abnormal_finish,
      spans.has_tool_reported_error,
      tools.busy_turn_calls,
      spans.total_tokens,
      spans.turn_ms
    FROM (
      SELECT
        s.trace_id,
        -- Only GenAI spans count: other instrumentation also sets an error
        -- status, such as an HTTP client span for a request that was retried
        -- successfully.
        LOGICAL_OR(
          {operation} IS NOT NULL
            AND s.status.code = 2
            AND NOT {tool_reported_error}
        ) AS has_error,
        LOGICAL_OR({tool_reported_error}) AS has_tool_reported_error,
        LOGICAL_OR(EXISTS(
          SELECT 1 FROM UNNEST({_FINISH_REASONS_SQL}) AS reason
          WHERE {sampling.build_abnormal_finish_sql("reason")}
        )) AS has_abnormal_finish,
        SUM(IF(
          {operation} = 'generate_content'
            AND ({input_tokens} IS NOT NULL OR {output_tokens} IS NOT NULL),
          COALESCE({input_tokens}, 0) + COALESCE({output_tokens}, 0),
          NULL
        )) AS total_tokens,
        TIMESTAMP_DIFF(MAX(s.end_time), MIN(s.start_time), MILLISECOND) AS turn_ms
      FROM `{table_ref}` AS s
      WHERE s.start_time BETWEEN @window_start AND @window_end
      GROUP BY s.trace_id
    ) AS spans
    LEFT JOIN (
      SELECT trace_id, MAX(calls) AS busy_turn_calls
      FROM (
        SELECT s.trace_id, {_build_attribute_sql(_ATTR_TOOL_NAME)} AS tool, COUNT(*) AS calls
        FROM `{table_ref}` AS s
        WHERE s.start_time BETWEEN @window_start AND @window_end
          AND {operation} = 'execute_tool'
          -- ADK's hand-off to another agent routes the turn rather than doing
          -- its work.
          AND {_build_attribute_sql(_ATTR_TOOL_NAME)} IS DISTINCT FROM 'transfer_to_agent'
        GROUP BY s.trace_id, tool
      )
      GROUP BY trace_id
    ) AS tools USING (trace_id)
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized


def build_measures_sql(metric_type: MetricType, table_ref: str) -> str:
    """Builds the risk measures of each session or trace in the window.

    A turn is a trace. The properties, per `sampling.MEASURE_COLUMNS`:

    - ``has_error``: a GenAI span (one with ``gen_ai.operation.name``) whose
      status code is 2, an error, other than one ``has_tool_reported_error``
      counts.
    - ``has_abnormal_finish``: ``gen_ai.response.finish_reasons`` holds a value
      outside `sampling.NORMAL_FINISH_REASONS`, such as ``length``,
      ``safety`` or ``error``, which ADK writes for Gemini's ``OTHER``. The
      span's status is not an error.
    - ``has_tool_reported_error``: an ``execute_tool`` span whose status code
      is 2 without an ``exception`` event, which ADK 2.13 writes when the
      tool's result reports a failure rather than the tool raising one (a
      function tool flags a non-empty ``error``, an MCP tool ``isError``), and
      for a call to a tool the agent does not have.
    - ``busy_turn_calls``: the most ``execute_tool`` spans for one
      ``gen_ai.tool.name`` other than ``transfer_to_agent`` in one trace.
    - ``total_tokens``: ``gen_ai.usage.input_tokens`` plus
      ``gen_ai.usage.output_tokens`` over the ``generate_content`` spans.
    - ``slowest_turn_ms``: the longest trace, from its first span's start in
      the window to its last span's end.

    Args:
        metric_type: The unit measured: sessions for ``MULTI_TURN``, traces
            for ``SINGLE_TURN``.
        table_ref: Fully-qualified spans table.

    Returns:
        SQL subquery projecting the unit's id column and
        `sampling.MEASURE_COLUMNS`.
    """
    traces = _build_trace_measures_sql(table_ref)
    if metric_type is MetricType.SINGLE_TURN:
        return f"""
  SELECT
    trace_id, has_error, has_abnormal_finish, has_tool_reported_error, busy_turn_calls, total_tokens,
    turn_ms AS slowest_turn_ms
  FROM ({traces})
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
    return f"""
  SELECT
    sessions.session_id,
    LOGICAL_OR(traces.has_error) AS has_error,
    LOGICAL_OR(traces.has_abnormal_finish) AS has_abnormal_finish,
    LOGICAL_OR(traces.has_tool_reported_error) AS has_tool_reported_error,
    MAX(traces.busy_turn_calls) AS busy_turn_calls,
    SUM(traces.total_tokens) AS total_tokens,
    MAX(traces.turn_ms) AS slowest_turn_ms
  FROM (
    SELECT JSON_VALUE(attributes, '$."{ATTR_SESSION_ID}"') AS session_id, trace_id
    FROM `{table_ref}`
    WHERE start_time BETWEEN @window_start AND @window_end
      AND {SPAN_ENTITY_NAME_SQL} = @agent_name
      AND JSON_VALUE(attributes, '$."{ATTR_SESSION_ID}"') IS NOT NULL
    GROUP BY session_id, trace_id
  ) AS sessions
  JOIN ({traces}) AS traces USING (trace_id)
  GROUP BY sessions.session_id
"""  # noqa: S608 - trusted identifiers and fixed SQL; values are parameterized
