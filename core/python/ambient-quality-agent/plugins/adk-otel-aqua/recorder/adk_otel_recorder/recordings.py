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

"""The telemetry configurations that the recorder records scenarios under.

A recording is one package pair (an ADK version and a GenAI instrumentation
version) plus the telemetry environment variables of one deployment setting.
The host command, the child process and the tests all read this module, so it
uses only the standard library.
"""

from __future__ import annotations

import dataclasses
from collections.abc import Mapping
from pathlib import Path

PLUGIN_DIR = Path(__file__).resolve().parents[2]
REPO_DIR = PLUGIN_DIR.parents[1]
RECORDER_DIR = PLUGIN_DIR / "recorder"
PAIRS_DIR = RECORDER_DIR / "pairs"
SCENARIOS_DIR = PLUGIN_DIR / "scenarios"

UPLOAD_BASE_PATH = "memory://completions"


@dataclasses.dataclass(frozen=True)
class Recording:
    """One telemetry configuration that scenarios are recorded under.

    Attributes:
        name: `<pair>/<settings>`; also the path of the recorded file below
            `scenarios/<scenario>/recorded/`, without the `.json` suffix.
        pair: The directory below `recorder/pairs/` that pins the packages.
        env: The telemetry environment variables of the child process.
        scenarios: The names of the scenarios recorded under this
            configuration.
        purpose: What the recording shows, in one line.
    """

    name: str
    pair: str
    env: Mapping[str, str]
    scenarios: tuple[str, ...]
    purpose: str


_SCHEMA_1 = {"ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN": "1"}
_SCHEMA_2 = {"ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN": "2"}
# Agent Runtime, the default deployment target of agents-cli, sets these.
# The schema-2 recordings mirror it; the schema-1 recordings mirror Cloud Run
# or a local run, which set neither.
_AGENT_RUNTIME = {
    "GOOGLE_CLOUD_AGENT_ENGINE_ID": "1234567890123456789",
    "GOOGLE_CLOUD_AGENT_ENGINE_LOCATION": "us-central1",
}
# Experimental ADK telemetry only adds attributes, so every recording enables
# it to cover the widest attribute set.
_ADK_EXPERIMENTAL_TELEMETRY = {"ADK_EXPERIMENTAL_TELEMETRY": "true"}
_SEMCONV_EXPERIMENTAL = {
    "OTEL_SEMCONV_STABILITY_OPT_IN": "gen_ai_latest_experimental"
}
# agents-cli deploys the upload hook with the JSON Lines format, so the
# recordings use it too.
_UPLOAD_HOOK = {
    "OTEL_INSTRUMENTATION_GENAI_COMPLETION_HOOK": "upload",
    "OTEL_INSTRUMENTATION_GENAI_UPLOAD_BASE_PATH": UPLOAD_BASE_PATH,
    "OTEL_INSTRUMENTATION_GENAI_UPLOAD_FORMAT": "jsonl",
}
_CAPTURE_MODE = "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"
_LEGACY_CONTENT_OFF = {"ADK_CAPTURE_MESSAGE_CONTENT_IN_SPANS": "false"}
_LEGACY_CONTENT_ON = {"ADK_CAPTURE_MESSAGE_CONTENT_IN_SPANS": "true"}


_ALL_SCENARIOS = ("smoke", "llm_agent_root")
# The reference recording of each target pair also covers the scenarios that
# need one recording per ADK version only.
_REFERENCE_SCENARIOS = (
    *_ALL_SCENARIOS,
    "task_sub_agent",
    "workflow_root",
    "sequential_agent_root",
    "task_agent_root",
)
# Before ADK 2.12, `llm_agent_root` hits pre-2.12 ADK behaviors that the
# converter intentionally rejects (`_SingleTurnAgentTool` history reordering
# and unlabeled `before_model_callback` `call_llm` spans).
_PRE_212_SCENARIOS = (
    "smoke",
    "task_sub_agent",
    "workflow_root",
    "sequential_agent_root",
    "task_agent_root",
)
# ADK 2.6 rejects `LlmAgent(mode="task")` as a root agent, and before ADK 2.9
# `workflow_root` retries `write_confirmation` differently.
_ADK_26_SCENARIOS = (
    "smoke",
    "task_sub_agent",
    "sequential_agent_root",
)

_SCHEMA2_UPLOAD_HOOK_ENV = {
    **_SCHEMA_2,
    **_AGENT_RUNTIME,
    **_ADK_EXPERIMENTAL_TELEMETRY,
    _CAPTURE_MODE: "NO_CONTENT",
    **_UPLOAD_HOOK,
    **_LEGACY_CONTENT_OFF,
}
_SCHEMA2_SPAN_AND_EVENT_ENV = {
    **_SCHEMA_2,
    **_AGENT_RUNTIME,
    **_ADK_EXPERIMENTAL_TELEMETRY,
    _CAPTURE_MODE: "SPAN_AND_EVENT",
    **_LEGACY_CONTENT_OFF,
}
_SCHEMA1_EVENT_ONLY_LEGACY_ENV = {
    **_SCHEMA_1,
    **_ADK_EXPERIMENTAL_TELEMETRY,
    _CAPTURE_MODE: "EVENT_ONLY",
    **_LEGACY_CONTENT_ON,
}
_SCHEMA2_SEMCONV_EXP_UPLOAD_HOOK_ENV = {
    **_SCHEMA_2,
    **_AGENT_RUNTIME,
    **_ADK_EXPERIMENTAL_TELEMETRY,
    **_SEMCONV_EXPERIMENTAL,
    _CAPTURE_MODE: "NO_CONTENT",
    **_UPLOAD_HOOK,
    **_LEGACY_CONTENT_OFF,
}
_SCHEMA1_SEMCONV_STABLE_LEGACY_ENV = {
    **_SCHEMA_1,
    **_ADK_EXPERIMENTAL_TELEMETRY,
    _CAPTURE_MODE: "true",
    **_LEGACY_CONTENT_ON,
}

# Pairs cover telemetry-shape boundaries rather than every minor release:
# 2.6 (earliest supported floor: nested tools, unfenced context quotes, no
# GCPBatchLogRecordProcessor), 2.9 (last nested-tool minor, plus workflow_root
# and task_agent_root), existing 2.12/2.13 baselines, and 2.16 (latest release,
# subsuming 2.14 error.type, 2.15 response.model/load_skill resources, and
# 2.16 reasoning/inference span changes).
RECORDINGS: tuple[Recording, ...] = (
    Recording(
        name="adk2.16-genai1.3/schema2_upload-hook",
        pair="adk2.16-genai1.3",
        env=_SCHEMA2_UPLOAD_HOOK_ENV,
        scenarios=_REFERENCE_SCENARIOS,
        purpose="ADK 2.16 reference setting: content only in uploaded payloads.",
    ),
    Recording(
        name="adk2.16-genai1.3/schema2_span-and-event",
        pair="adk2.16-genai1.3",
        env=_SCHEMA2_SPAN_AND_EVENT_ENV,
        scenarios=_ALL_SCENARIOS,
        purpose=(
            "ADK 2.16 inline span/event capture, covering ADK-written"
            " generate_content spans with reasoning and response model."
        ),
    ),
    Recording(
        name="adk2.16-genai1.3/schema1_event-only_legacy-content",
        pair="adk2.16-genai1.3",
        env=_SCHEMA1_EVENT_ONLY_LEGACY_ENV,
        scenarios=("smoke",),
        purpose=(
            "ADK 2.16 legacy schema: ADK unwraps the instrumentor and writes"
            " native generate_content spans with content in log events."
        ),
    ),
    Recording(
        name="adk2.13-genai1.3/schema2_upload-hook",
        pair="adk2.13-genai1.3",
        env=_SCHEMA2_UPLOAD_HOOK_ENV,
        scenarios=_REFERENCE_SCENARIOS,
        purpose="Reference setting: content only in uploaded payloads.",
    ),
    Recording(
        name="adk2.13-genai1.3/schema2_span-and-event",
        pair="adk2.13-genai1.3",
        env=_SCHEMA2_SPAN_AND_EVENT_ENV,
        scenarios=_ALL_SCENARIOS,
        purpose="Content inline in span attributes and in log events.",
    ),
    Recording(
        name="adk2.13-genai1.3/schema1_event-only_legacy-content",
        pair="adk2.13-genai1.3",
        env=_SCHEMA1_EVENT_ONLY_LEGACY_ENV,
        scenarios=_ALL_SCENARIOS,
        purpose="Legacy schema: content in log events and ADK span attributes.",
    ),
    Recording(
        name="adk2.12-genai0.7/schema2_semconv-experimental_upload-hook",
        pair="adk2.12-genai0.7",
        env=_SCHEMA2_SEMCONV_EXP_UPLOAD_HOOK_ENV,
        scenarios=_REFERENCE_SCENARIOS,
        purpose="The setting of current agents-cli deployments.",
    ),
    Recording(
        name="adk2.12-genai0.7/schema2_semconv-stable_no-content",
        pair="adk2.12-genai0.7",
        env={
            **_SCHEMA_2,
            **_AGENT_RUNTIME,
            **_ADK_EXPERIMENTAL_TELEMETRY,
            _CAPTURE_MODE: "NO_CONTENT",
            **_LEGACY_CONTENT_OFF,
        },
        scenarios=_ALL_SCENARIOS,
        purpose="No content anywhere: the converter must report it.",
    ),
    Recording(
        name="adk2.12-genai0.7/schema1_semconv-stable_content-capture_legacy-content",
        pair="adk2.12-genai0.7",
        env=_SCHEMA1_SEMCONV_STABLE_LEGACY_ENV,
        scenarios=_ALL_SCENARIOS,
        purpose="Legacy schema with stable semconv content events.",
    ),
    Recording(
        name="adk2.9-genai0.7/schema2_semconv-experimental_upload-hook",
        pair="adk2.9-genai0.7",
        env=_SCHEMA2_SEMCONV_EXP_UPLOAD_HOOK_ENV,
        scenarios=_PRE_212_SCENARIOS,
        purpose=(
            "ADK 2.9 compatibility: last minor with execute_tool spans nested"
            " under call_llm, plus workflow_root and task_agent_root."
        ),
    ),
    Recording(
        name="adk2.6-genai0.7/schema2_semconv-experimental_upload-hook",
        pair="adk2.6-genai0.7",
        env=_SCHEMA2_SEMCONV_EXP_UPLOAD_HOOK_ENV,
        scenarios=_ADK_26_SCENARIOS,
        purpose=(
            "ADK 2.6 compatibility: earliest supported 2.x minor (nested tools,"
            " unfenced For context: quotes, no GCPBatchLogRecordProcessor)."
        ),
    ),
    Recording(
        name="adk2.6-genai0.7/schema1_semconv-stable_content-capture_legacy-content",
        pair="adk2.6-genai0.7",
        env=_SCHEMA1_SEMCONV_STABLE_LEGACY_ENV,
        scenarios=_ADK_26_SCENARIOS,
        purpose="ADK 2.6 legacy schema with stable semconv content events.",
    ),
    Recording(
        name="adk2.13-genai0.7/schema2_semconv-stable_upload-hook",
        pair="adk2.13-genai0.7",
        env={
            **_SCHEMA_2,
            **_AGENT_RUNTIME,
            **_ADK_EXPERIMENTAL_TELEMETRY,
            _CAPTURE_MODE: "NO_CONTENT",
            **_UPLOAD_HOOK,
            **_LEGACY_CONTENT_OFF,
        },
        scenarios=_ALL_SCENARIOS,
        purpose=(
            "ADK writes the LLM span itself, bypassing instrumentation 0.7,"
            " so the upload hook never runs and no content is recorded."
        ),
    ),
    Recording(
        name="adk2.13-genai0.7/schema2_semconv-experimental_upload-hook",
        pair="adk2.13-genai0.7",
        env=_SCHEMA2_SEMCONV_EXP_UPLOAD_HOOK_ENV,
        scenarios=_ALL_SCENARIOS,
        purpose="Instrumentation 0.7 writes the LLM span under ADK 2.13.",
    ),
)


def get_recording(name: str) -> Recording | None:
    """Finds a recording by name.

    Args:
        name: The recording name, such as
            `adk2.13-genai1.3/schema2_upload-hook`.

    Returns:
        The recording, or None when no recording has that name.
    """
    return next((r for r in RECORDINGS if r.name == name), None)
