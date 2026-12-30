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

"""TimesFM forecast agent as a full ADK 2.0 graph workflow.

Each user message starts a run from START -> read_turn -> route_turn, which
routes by session stage to setup, saved setups, conversational intake, data
preparation + approval gates, TimesFM + baseline forecasting, or report
generation with a number-checked reading.
"""

import asyncio
import functools
from collections.abc import Awaitable, Callable
from typing import Any

from google.adk import Context, Event, Workflow
from google.adk.apps import App
from google.adk.plugins.save_files_as_artifacts_plugin import (
    SaveFilesAsArtifactsPlugin,
)

from . import intake, nodes, report_nodes, routing
from .llm_nodes import read_turn, write_reading
from .routing import Route as R


def _in_thread(
    node: Callable[[Any, Context], Event],
) -> Callable[[Any, Context], Awaitable[Event]]:
    """`node` as a coroutine that runs in a worker thread.

    These nodes wait on BigQuery or Cloud Storage, or compute for a long time
    (the forecast, the report). Run inline they would hold the server's event
    loop, and with it every other request, until they are done. The functions
    themselves stay synchronous, so they can be called and tested directly.
    """

    @functools.wraps(node)
    async def off_loop(node_input: Any, ctx: Context) -> Event:
        return await asyncio.to_thread(node, node_input, ctx)

    return off_loop


check_setup = _in_thread(nodes.check_setup)
show_setups = _in_thread(nodes.show_setups)
load_setup = _in_thread(nodes.load_setup)
intake_step = _in_thread(intake.intake_step)
prepare_data = _in_thread(nodes.prepare_data)
start_forecast = _in_thread(nodes.start_forecast)
save_setup = _in_thread(nodes.save_setup)
run_status = _in_thread(nodes.run_status)
build_report = _in_thread(report_nodes.build_report)


def create_workflow() -> Workflow:
    """Builds the full forecasting workflow graph."""
    return Workflow(
        name="timesfm_forecast",
        description=(
            "Forecasts business time series with TimesFM and checks it "
            "against simple baselines."
        ),
        edges=[
            ("START", read_turn, routing.route_turn),
            (
                routing.route_turn,
                {
                    R.SETUP: check_setup,
                    R.SETUPS: show_setups,
                    R.LOAD: load_setup,
                    R.INTAKE: intake_step,
                    R.APPROVE: nodes.resume_gate,
                    R.DECLINE: nodes.decline_gate,
                    R.STATUS: run_status,
                    R.SAVE: save_setup,
                    R.RETRY: read_turn,
                    R.HELP: nodes.say,
                },
            ),
            (check_setup, nodes.say),
            (show_setups, nodes.say),
            (load_setup, {R.OK: prepare_data, R.ASK: nodes.say}),
            (
                intake_step,
                {R.ASK: nodes.say, R.DONE: prepare_data},
            ),
            (
                prepare_data,
                {R.GO: start_forecast, R.ASK: nodes.say},
            ),
            (
                nodes.resume_gate,
                {
                    R.DATA: prepare_data,
                    R.FORECAST: start_forecast,
                    R.ASK: nodes.say,
                },
            ),
            (nodes.decline_gate, nodes.say),
            (start_forecast, nodes.say),
            (save_setup, nodes.say),
            (
                run_status,
                {R.RUNNING: nodes.say, R.DONE: build_report},
            ),
            (
                build_report,
                write_reading,
                report_nodes.check_reading,
            ),
            (
                report_nodes.check_reading,
                {R.RETRY: write_reading, R.OK: report_nodes.publish_report},
            ),
            (report_nodes.publish_report, report_nodes.deliver),
        ],
    )


root_agent = create_workflow()

app = App(
    name="app",
    root_agent=root_agent,
    # Attached files are saved as artifacts and replaced by a placeholder in
    # the message. The agent reads BigQuery tables only, so no reference to
    # the file is passed on to Gemini.
    plugins=[SaveFilesAsArtifactsPlugin(attach_file_reference=False)],
)
