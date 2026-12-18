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

"""Records one scenario under one recording, inside the venv of its pair.

`record.py` starts this module in a fresh process per (recording, scenario),
with the recording's telemetry environment already set:

    python -m adk_otel_recorder.run_recording \\
        --recording NAME --scenario NAME --output PATH

Wiring::

    main()
        1. determinism.install_seeded_uuid4()      (before any ADK import)
        2. capture.install_telemetry_capture()     (imports ADK)
        3. load scenarios/<name>/script.py ──► Scenario
        4. AgentReplyQueues(Scenario.model_replies)
           scenario.run_scenario_turns(Scenario, scripted_llm.ScriptedAgentModels)
               Scenario.build_root(ScriptedAgentModels)
                   build_gemini_model(agent)          (per Gemini agent)
                       ──► fake_gemini.build_scripted_gemini()
                   build_non_gemini_model(agent, model id)
                       ──► scripted_llm.ScriptedLlm
           AgentReplyQueues.check_all_replies_used()
        5. TelemetryCapture.collect_telemetry()
        6. build_interpreter_path_replacements()
               determinism.build_machine_path_replacements()
        7. build_recorded_document()
               format_span_row(), determinism.rewrite_recorded_times()
               format_log_entry()
               determinism.replace_machine_paths_and_addresses()
                   ──► recorded JSON file
"""

from __future__ import annotations

import argparse
import asyncio
import importlib.metadata
import importlib.util
import json
import site
import sys
import sysconfig
from collections.abc import Sequence
from pathlib import Path
from typing import TYPE_CHECKING, Any

from adk_otel_recorder import determinism
from adk_otel_recorder.otel_spans_to_all_spans_bq_rows import format_span_row
from adk_otel_recorder.recordings import (
    REPO_DIR,
    SCENARIOS_DIR,
    Recording,
    get_recording,
)

if TYPE_CHECKING:
    from adk_otel_recorder.capture import CapturedTelemetry
    from adk_otel_recorder.scenario import Scenario

UUID_SEED = 0
SERVICE_NAME = "adk-otel-recorder"
GEMINI_MODEL_NAME = "gemini-2.5-flash"
RECORDED_PACKAGES = (
    "google-adk",
    "opentelemetry-instrumentation-google-genai",
    "opentelemetry-util-genai",
    "opentelemetry-sdk",
)


def main(argv: Sequence[str] | None = None) -> int:
    """Records one scenario and writes the recorded JSON file.

    Args:
        argv: The command-line arguments without the program name; None reads
            `sys.argv`.

    Returns:
        The process exit code: 0 on success.

    Raises:
        SystemExit: The arguments name an unknown recording, or a scenario
            that the recording does not declare.
    """
    args = _parse_args(argv)
    recording = get_recording(args.recording)
    if recording is None:
        raise SystemExit(f"Unknown recording {args.recording!r}")
    if args.scenario not in recording.scenarios:
        raise SystemExit(
            f"Recording {recording.name!r} does not declare scenario"
            f" {args.scenario!r}"
        )

    determinism.install_seeded_uuid4(UUID_SEED)
    # Imported only now: the instrumentation and the upload hook must bind the
    # seeded uuid4.
    from adk_otel_recorder.capture import install_telemetry_capture

    capture = install_telemetry_capture(
        SERVICE_NAME, determinism.SequentialIdGenerator()
    )
    # Imported only after the capture is set up, which sets the tracer
    # provider before the first ADK import.
    from adk_otel_recorder.scenario import AgentReplyQueues, run_scenario_turns
    from adk_otel_recorder.scripted_llm import ScriptedAgentModels

    scenario = load_scenario(args.scenario)
    replies = AgentReplyQueues(scenario.model_replies)
    asyncio.run(
        run_scenario_turns(
            scenario, ScriptedAgentModels(GEMINI_MODEL_NAME, replies)
        )
    )
    replies.check_all_replies_used()

    document = build_recorded_document(
        recording,
        args.scenario,
        capture.collect_telemetry(),
        build_interpreter_path_replacements(),
    )
    output = Path(args.output)
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(render_recorded_json(document), encoding="utf-8")
    return 0


def load_scenario(name: str) -> Scenario:
    """Loads the `SCENARIO` that `scenarios/<name>/script.py` defines.

    Args:
        name: The scenario name.

    Returns:
        The scenario.

    Raises:
        ValueError: The script is missing, does not define a `Scenario`
            named `SCENARIO`, or its name differs from its directory.
    """
    from adk_otel_recorder.scenario import Scenario

    path = SCENARIOS_DIR / name / "script.py"
    spec = importlib.util.spec_from_file_location(
        f"adk_otel_scenarios.{name}", path
    )
    if spec is None or spec.loader is None or not path.is_file():
        raise ValueError(f"No scenario script at {path}")
    module = importlib.util.module_from_spec(spec)
    # Dataclasses and pydantic models resolve postponed annotations through
    # `sys.modules`, so the script is registered before it runs.
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    scenario = getattr(module, "SCENARIO", None)
    if not isinstance(scenario, Scenario):
        raise ValueError(f"{path} must define SCENARIO as a Scenario")
    if scenario.name != name:
        raise ValueError(
            f"{path} defines scenario {scenario.name!r}; expected {name!r}"
        )
    return scenario


def build_interpreter_path_replacements() -> (
    determinism.MachinePathReplacements
):
    """Builds the replacements of the paths of this interpreter and checkout.

    Returns:
        The replacements of the venv's site-packages, the venv, the Python
        installation and the repository checkout.
    """
    paths = sysconfig.get_paths()
    site_packages_dirs = {
        *site.getsitepackages(),
        paths["purelib"],
        paths["platlib"],
    }
    return determinism.build_machine_path_replacements(
        {
            **dict.fromkeys(
                site_packages_dirs, determinism.SITE_PACKAGES_PLACEHOLDER
            ),
            sys.prefix: determinism.VENV_PLACEHOLDER,
            sys.base_prefix: determinism.PYTHON_PLACEHOLDER,
            str(REPO_DIR): determinism.REPO_PLACEHOLDER,
        }
    )


def build_recorded_document(
    recording: Recording,
    scenario: str,
    telemetry: CapturedTelemetry,
    path_replacements: determinism.MachinePathReplacements,
) -> dict[str, Any]:
    """Assembles the recorded JSON document of one scenario run.

    1. Formats spans as `_AllSpans` rows with their real times.
    2. Replaces every span, event and log timestamp with a fixed one.
    3. Sorts spans by start time, then span id, and formats log records as
       Cloud Logging entries with their fixed times.
    4. Replaces machine paths and memory addresses in every string of the
       spans, logs and payloads.

    Args:
        recording: The recording the scenario ran under.
        scenario: The scenario name.
        telemetry: What the run emitted.
        path_replacements: The replacements of the machine's paths.

    Returns:
        The document with `meta`, `spans` (sorted by start time, then span
        id), `logs` (Cloud Logging entries, in export order) and `payloads`.
    """
    from adk_otel_recorder.capture import RECORDER_PROJECT_ID
    from adk_otel_recorder.otel_log_records_to_cloud_logging_entries import (
        extract_log_time,
        format_log_entry,
    )

    spans = [format_span_row(span) for span in telemetry.spans]
    fixed_log_times = determinism.rewrite_recorded_times(
        spans, [extract_log_time(record) for record in telemetry.logs]
    )
    spans.sort(key=lambda row: (row["start_time_unix_nano"], row["span_id"]))
    return {
        "meta": {
            "recording": recording.name,
            "pair": recording.pair,
            "scenario": scenario,
            "env": dict(recording.env),
            "packages": {
                package: importlib.metadata.version(package)
                for package in RECORDED_PACKAGES
            },
        },
        **determinism.replace_machine_paths_and_addresses(
            {
                "spans": spans,
                "logs": [
                    format_log_entry(record, RECORDER_PROJECT_ID, fixed_time)
                    for record, fixed_time in zip(
                        telemetry.logs, fixed_log_times, strict=True
                    )
                ],
                "payloads": telemetry.payloads,
            },
            path_replacements,
        ),
    }


def render_recorded_json(document: dict[str, Any]) -> str:
    """Renders a recorded document as stable JSON text.

    Args:
        document: The recorded document.

    Returns:
        Indented JSON with sorted keys and a trailing newline.
    """
    return (
        json.dumps(document, indent=2, sort_keys=True, ensure_ascii=False)
        + "\n"
    )


def _parse_args(argv: Sequence[str] | None) -> argparse.Namespace:
    """Parses the command-line arguments.

    Args:
        argv: The arguments without the program name; None reads `sys.argv`.

    Returns:
        The parsed `recording`, `scenario` and `output`.
    """
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--recording", required=True)
    parser.add_argument("--scenario", required=True)
    parser.add_argument("--output", required=True)
    return parser.parse_args(argv)


if __name__ == "__main__":
    sys.exit(main())
