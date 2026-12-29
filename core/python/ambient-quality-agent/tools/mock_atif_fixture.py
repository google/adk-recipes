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

"""Build the ATIF trajectory that `make demo` and the dashboard's unit tests show.

The design's sample run (`checkout-fixer`) is written as a producer would
write it, files included, and goes through the real ingestion path::

    producer files (a temporary directory)
          │  AtifFileSource.load_trajectories
          │  ingest_atif_document
          │  TrajectoryRecorder.add / flush   (in-memory store, dict objects)
          ▼
    format_bundle ─► FIXTURE_PATH (bundle + the copies' bytes)

`tools/mock_aqa_server.py` serves the file and `ui/web` tests import it, and
`tools/test_mock_aqa.py` rebuilds it and fails when the file differs, so
neither can show a bundle the agent would not send. Nothing here calls a cloud
service. Rewrite the file after changing the sample or the ingestion code::

    uv run python tools/mock_atif_fixture.py
"""

from __future__ import annotations

import base64
import datetime as dt
import json
import os
import pathlib
import struct
import sys
import tempfile
import zlib
from typing import Any

# Keeps a developer's `.env` out, and gives the configuration the package
# reads at import a placeholder project; nothing is called on it.
os.environ["PYTHON_DOTENV_DISABLED"] = "1"
os.environ.setdefault("GOOGLE_CLOUD_PROJECT", "mock-aqa-project")
os.environ.setdefault("GOOGLE_CLOUD_LOCATION", "us-central1")

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
FIXTURE_PATH = (
    REPO_ROOT / "ui/web/src/app/lib/__fixtures__/atif-checkout-fixer.json"
)

TRAJECTORY_ID = "run-42"
AGENT_KEY = "checkout-fixer"
INVESTIGATION_ID = "mock-investigation"
ROOT_KEY = "checkout-fixer/run-42/trajectory.atif.json"
SOURCE_URI_PLACEHOLDER = f"<prefix>/{ROOT_KEY}"
"""`source_uri` names the temporary directory the files were written to;
the fixture keeps a stable placeholder instead."""

RECORDED_AT = "2026-11-01T09:05:00+00:00"
"""The recorder stamps the time of the run; the fixture fixes it."""

FILE_TIME = dt.datetime(2026, 11, 1, 9, 2, tzinfo=dt.UTC)
STARTED = dt.datetime(2026, 11, 1, 9, 0, tzinfo=dt.UTC)

FINAL_ANSWER = (
    "The fix: set the checkout button's color in a.css to a value with enough "
    "contrast, and scope the selector to the checkout form."
)


def build_png(width: int, height: int, rgb: tuple[int, int, int]) -> bytes:
    """Encodes a solid-color RGB image as a PNG.

    Args:
        width: Width in pixels.
        height: Height in pixels.
        rgb: The color.

    Returns:
        The PNG file's bytes.
    """

    def build_chunk(kind: bytes, data: bytes) -> bytes:
        """Frames one PNG chunk with its length and CRC.

        Args:
            kind: Four-byte chunk type.
            data: Chunk payload.

        Returns:
            The framed chunk.
        """
        return (
            struct.pack(">I", len(data))
            + kind
            + data
            + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)
        )

    row = b"\x00" + bytes(rgb) * width
    header = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n"
        + build_chunk(b"IHDR", header)
        + build_chunk(b"IDAT", zlib.compress(row * height))
        + build_chunk(b"IEND", b"")
    )


def _format_step_time(seconds: int) -> str:
    """Formats a step time `seconds` after the run started.

    Args:
        seconds: Offset from the run's start.

    Returns:
        ISO 8601 time.
    """
    return (STARTED + dt.timedelta(seconds=seconds)).isoformat()


def build_producer_files() -> dict[str, Any]:
    """Builds the sample run as its producer writes it, without `extra.aqua`.

    It has one marker of each placement once ingested: the root (no tool
    definitions, and content parts dropped by the converter, from
    `extra.losses`), a step (a missing image), a call (no result), a result
    (an audio file outside the prefix) and a reference (a subagent file that
    is missing). It records the two tool-error conventions and a step error,
    a call with two results and a result with no call, a stored image and an
    https image, a subagent embedded from its file, a context boundary, and a
    copied-context step.

    Returns:
        Relative path to file content: a JSON-ready dict or bytes.
    """
    screenshot = {
        "type": "image",
        "source": {"media_type": "image/png", "path": "images/shot.png"},
    }
    mockup = {
        "type": "image",
        "source": {
            "media_type": "image/png",
            "path": "https://example.com/checkout-mockup.png",
        },
    }
    request = {"type": "text", "text": "Fix the checkout page."}
    receipt = {
        "type": "image",
        "source": {"media_type": "image/png", "path": "images/receipt.png"},
    }
    root = {
        "schema_version": "ATIF-v1.8",
        "trajectory_id": TRAJECTORY_ID,
        "session_id": "session-42",
        "agent": {
            "name": "checkout-fixer",
            "version": "2.3",
            "model_name": "model-a",
        },
        "steps": [
            {
                "step_id": 1,
                "timestamp": _format_step_time(0),
                "source": "system",
                "message": "You fix front-end bugs in the checkout service.",
            },
            {
                "step_id": 2,
                "timestamp": _format_step_time(5),
                "source": "user",
                "message": [request, screenshot, receipt, mockup],
            },
            {
                "step_id": 3,
                "timestamp": _format_step_time(9),
                "source": "agent",
                "model_name": "model-a",
                "message": "Reading the files.",
                "reasoning_content": (
                    "The button color comes from a.css; the build log may "
                    "show which stylesheet wins."
                ),
                "tool_calls": [
                    {
                        "tool_call_id": "call_1",
                        "function_name": "read_file",
                        "arguments": {"path": "a.css"},
                    },
                    {
                        "tool_call_id": "call_2",
                        "function_name": "read_file",
                        "arguments": {"path": "build.log"},
                    },
                    {
                        "tool_call_id": "call_3",
                        "function_name": "delegate",
                        "arguments": {"task": "Check the stylesheet."},
                    },
                    {
                        "tool_call_id": "call_4",
                        "function_name": "record_screen",
                        "arguments": {"seconds": 5},
                    },
                    {
                        "tool_call_id": "call_5",
                        "function_name": "lint_css",
                        "arguments": {"path": "a.css"},
                    },
                ],
                "observation": {
                    "results": [
                        {
                            "source_call_id": "call_1",
                            "content": ".checkout button { color: #777; }",
                        },
                        {
                            "source_call_id": "call_1",
                            "content": "(a.css: 1 line, read from the cache)",
                        },
                        {
                            "source_call_id": "call_3",
                            "content": "Delegated to css-checker and lint.",
                            "subagent_trajectory_ref": [
                                {
                                    "trajectory_path": "children/css-checker.atif.json"
                                },
                                {"trajectory_path": "children/lint.atif.json"},
                            ],
                        },
                        {
                            "source_call_id": "call_4",
                            "content": [
                                {"type": "text", "text": "Recording saved."},
                                {
                                    "type": "audio",
                                    "source": {
                                        "media_type": "audio/wav",
                                        "path": "../../../recordings/screen.wav",
                                    },
                                },
                            ],
                            "extra": {
                                "error": {
                                    "type": "tool_error",
                                    "message": "the recorder stopped early",
                                }
                            },
                        },
                        {
                            "source_call_id": "call_5",
                            "content": "3 problems found.",
                            "extra": {"is_error": True},
                        },
                        {"content": "Note: the workspace is read-only."},
                    ]
                },
                "metrics": {"prompt_tokens": 1840, "completion_tokens": 96},
            },
            {
                "step_id": 4,
                "timestamp": _format_step_time(30),
                "source": "agent",
                "model_name": "model-a",
                "message": "Running the tests.",
                "reasoning_content": "Confirm the failure before changing a.css.",
                "tool_calls": [
                    {
                        "tool_call_id": "call_6",
                        "function_name": "run_tests",
                        "arguments": {"suite": "checkout"},
                    }
                ],
                "observation": {
                    "results": [
                        {
                            "source_call_id": "call_6",
                            "content": "2 tests failed.",
                            "extra": {
                                "is_error": True,
                                "error_type": "tests_failed",
                            },
                        }
                    ]
                },
            },
            {
                "step_id": 5,
                "timestamp": _format_step_time(40),
                "source": "system",
                "message": (
                    "Context compacted. Summary: the user asked to fix the "
                    "checkout page; a.css sets the button color to #777."
                ),
                "extra": {"context_management": {"boundary": "replace"}},
            },
            {
                "step_id": 6,
                "timestamp": _format_step_time(41),
                "source": "user",
                "message": "Fix the checkout page.",
                "is_copied_context": True,
            },
            {
                "step_id": 7,
                "timestamp": _format_step_time(45),
                "source": "agent",
                "model_name": "model-a",
                "message": "Asking the model for the fix.",
                "extra": {
                    "error": {"type": "rate_limited", "message": "HTTP 429"}
                },
            },
            {
                "step_id": 8,
                "timestamp": _format_step_time(60),
                "source": "agent",
                "model_name": "model-a",
                "message": FINAL_ANSWER,
                "reasoning_content": "Contrast is the issue; scope the rule.",
                "metrics": {"prompt_tokens": 2310, "completion_tokens": 410},
            },
        ],
        "final_metrics": {"total_prompt_tokens": 4570, "total_steps": 8},
        "extra": {"losses": ["unsupported content parts dropped"]},
    }
    css_checker = {
        "schema_version": "ATIF-v1.8",
        "agent": {
            "name": "css-checker",
            "version": "1.0",
            "model_name": "model-b",
            "tool_definitions": [],
        },
        "steps": [
            {
                "step_id": 1,
                "timestamp": _format_step_time(12),
                "source": "system",
                "message": "You review stylesheets.",
            },
            {
                "step_id": 2,
                "timestamp": _format_step_time(15),
                "source": "agent",
                "message": (
                    "The selector `.checkout button` is too broad, and #777 on "
                    "white fails contrast."
                ),
                "reasoning_content": "Check contrast first.",
                "metrics": {"prompt_tokens": 420, "completion_tokens": 38},
            },
        ],
        "final_metrics": {"total_prompt_tokens": 420},
    }
    return {
        "trajectory.atif.json": root,
        "images/shot.png": build_png(160, 96, (66, 133, 244)),
        "children/css-checker.atif.json": css_checker,
    }


class _DictObjects:
    """An object store in memory, for `TrajectoryFileStore`."""

    def __init__(self) -> None:
        self.objects: dict[str, bytes] = {}

    def write_bytes(
        self, name: str, data: bytes, *, overwrite: bool = True
    ) -> None:
        """Stores an object.

        Args:
            name: Object name.
            data: Its bytes.
            overwrite: Whether to replace an existing object.
        """
        if overwrite or name not in self.objects:
            self.objects[name] = data

    def read_bytes(self, name: str) -> bytes | None:
        """Reads an object.

        Args:
            name: Object name.

        Returns:
            Its bytes, or None when there is none.
        """
        return self.objects.get(name)

    def uri(self, name: str) -> str:
        """Returns the object name as its stored URI.

        Args:
            name: Object name.

        Returns:
            The relative object name.
        """
        return name


def build_fixture() -> dict[str, Any]:
    """Ingests the sample run's files and formats the stored bundle.

    Returns:
        `{"trajectory_bundle": ..., "attachment_bytes": {sha256: base64}}`:
        the bundle as `format_bundle` returns it (with `recorded_at` and
        `source_uri` fixed), and the bytes of every copy it lists.
    """
    from ambient_quality_agent.standalone.store import InMemoryStore
    from ambient_quality_agent.standalone.trajectories import (
        InMemoryTrajectoryStore,
    )
    from ambient_quality_agent.tools.ingestion.atif_ingest import (
        ingest_atif_document,
    )
    from ambient_quality_agent.tools.ingestion.atif_source import AtifFileSource
    from ambient_quality_agent.tools.ingestion.trajectory_files import (
        TrajectoryFileStore,
    )
    from ambient_quality_agent.tools.trajectories.bundles import format_bundle
    from ambient_quality_agent.tools.trajectories.recorder import (
        TrajectoryRecorder,
    )

    with tempfile.TemporaryDirectory(prefix="mock-atif-") as tmp:
        run_dir = pathlib.Path(tmp) / pathlib.Path(ROOT_KEY).parent
        for relative, content in build_producer_files().items():
            path = run_dir / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(
                content
                if isinstance(content, bytes)
                else json.dumps(content, indent=1).encode()
            )
            os.utime(path, (FILE_TIME.timestamp(), FILE_TIME.timestamp()))
        source = AtifFileSource(tmp)
        (loaded,) = source.load_trajectories([ROOT_KEY])
        objects = _DictObjects()
        file_store = TrajectoryFileStore(
            objects, AGENT_KEY, today=FILE_TIME.date
        )
        ingested = ingest_atif_document(
            loaded,
            source=source,
            ledger={},
            trajectory_file_store=file_store,
        )
        memory = InMemoryStore()
        recorder = TrajectoryRecorder(
            store=InMemoryTrajectoryStore(memory, observed_agent_key=AGENT_KEY),
            investigation_id=INVESTIGATION_ID,
            observed_agent_key=AGENT_KEY,
            source="atif_files",
        )
        recorder.add(
            trajectory_id=ingested.trajectory_id,
            session_id=ingested.session_id,
            trace_ids=(),
            status=ingested.status,
            trajectory=ingested.document,
            provenance=ingested.provenance,
            reason=ingested.reason,
        )
        recorder.flush()
        stored = memory.trajectory_bundles[(AGENT_KEY, ingested.trajectory_id)]
        bundle = format_bundle(ingested.trajectory_id, stored)
    bundle["recorded_at"] = RECORDED_AT
    bundle["source_uri"] = SOURCE_URI_PLACEHOLDER
    attachment_bytes = {}
    for entry in bundle["attachments"]:
        data = objects.read_bytes(entry["uri"])
        if data is not None:
            attachment_bytes[entry["sha256"]] = base64.b64encode(data).decode(
                "ascii"
            )
    return {"trajectory_bundle": bundle, "attachment_bytes": attachment_bytes}


def format_fixture(fixture: dict[str, Any]) -> str:
    """Formats the fixture as the file holds it.

    Args:
        fixture: `build_fixture`'s result.

    Returns:
        Indented JSON with sorted keys and a final newline.
    """
    return json.dumps(fixture, indent=2, sort_keys=True) + "\n"


def main() -> int:
    """Rewrites `FIXTURE_PATH`.

    Returns:
        The process exit code.
    """
    FIXTURE_PATH.write_text(format_fixture(build_fixture()), encoding="utf-8")
    print(f"wrote {FIXTURE_PATH.relative_to(REPO_ROOT)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
