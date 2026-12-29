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

"""Which jobs bucket `tools/local_ui.sh` hands the dashboard.

The bucket decides more than attachments: with one, the dashboard's
`/lha/contexts` routes read Cloud Storage instead of the local agent. So in
local-agent mode the script must pass on only what the caller's environment
holds, never the agent's `.env` value.

The script runs from a copy in a temporary repository layout: a fake
`.venv/bin/python` records the environment `app.py` would get, and a local
HTTP server answers the agent probe, so nothing real is started.
"""

from __future__ import annotations

import http.server
import json
import os
import pathlib
import shutil
import subprocess
import threading
from collections.abc import Iterator

import pytest

SCRIPT = pathlib.Path(__file__).resolve().parent / "local_ui.sh"


class _AgentProbe(http.server.BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        """Answers the agent probe with a synthetic app list."""
        body = json.dumps(["ambient_quality_agent"]).encode()
        self.send_response(200)
        self.send_header("content-type", "application/json")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format: str, *args: object) -> None:
        """Suppresses standard HTTP server stderr logging during tests.

        Args:
            format: printf-style log format string.
            *args: Format arguments.
        """
        del format, args


@pytest.fixture
def agent_url() -> Iterator[str]:
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _AgentProbe)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    yield f"http://127.0.0.1:{server.server_address[1]}"
    server.shutdown()


@pytest.fixture
def repo(tmp_path: pathlib.Path) -> pathlib.Path:
    (tmp_path / "tools").mkdir()
    shutil.copy(SCRIPT, tmp_path / "tools" / "local_ui.sh")
    (tmp_path / "ui").mkdir()
    venv = tmp_path / ".venv" / "bin"
    venv.mkdir(parents=True)
    fake_python = venv / "python"
    fake_python.write_text(
        "#!/usr/bin/env bash\n"
        'if [[ "${1:-}" == "app.py" ]]; then\n'
        '  printf "%s" "${AQA_JOBS_GCS_BUCKET-<unset>}" > "$RECORD"\n'
        "fi\n"
    )
    fake_python.chmod(0o755)
    # The script checks the lockfiles before it starts a server. With this
    # file present it runs the check through the fake Python, which passes.
    security = tmp_path / "tools_internal" / "security"
    security.mkdir(parents=True)
    (security / "check_security.py").write_text("")
    env_dir = tmp_path / "src" / "ambient_quality_agent"
    env_dir.mkdir(parents=True)
    (env_dir / ".env").write_text("AQA_JOBS_GCS_BUCKET=bucket-from-dotenv\n")
    return tmp_path


def _run_dashboard(repo: pathlib.Path, agent_url: str, **env: str) -> str:
    """Runs `local_ui.sh` against the temporary repo and returns the recorded bucket.

    Args:
        repo: Temporary repository root containing the fake Python binary.
        agent_url: Base URL of the local HTTP probe server.
        **env: Extra environment variables to pass to the script.

    Returns:
        The recorded `AQA_JOBS_GCS_BUCKET` value (or `<unset>`).
    """
    record = repo / "record.txt"
    base = {
        key: value
        for key, value in os.environ.items()
        if key
        not in {
            "AQA_JOBS_GCS_BUCKET",
            "AGENT_ENGINE_RESOURCE_ID",
            "AGENT_ENGINE_URL",
            "AQA_STANDALONE",
        }
    }
    subprocess.run(
        ["bash", str(repo / "tools" / "local_ui.sh")],
        env={**base, "ADK_URL": agent_url, "RECORD": str(record), **env},
        check=True,
        capture_output=True,
        timeout=60,
    )
    return record.read_text()


def test_local_agent_mode_does_not_take_the_bucket_from_dotenv(
    repo: pathlib.Path, agent_url: str
) -> None:
    assert _run_dashboard(repo, agent_url) == "<unset>"


def test_local_agent_mode_keeps_the_callers_bucket(
    repo: pathlib.Path, agent_url: str
) -> None:
    bucket = _run_dashboard(
        repo, agent_url, AQA_JOBS_GCS_BUCKET="bucket-from-shell"
    )

    assert bucket == "bucket-from-shell"


def test_engine_mode_passes_the_callers_bucket(
    repo: pathlib.Path, agent_url: str
) -> None:
    bucket = _run_dashboard(
        repo,
        agent_url,
        AGENT_ENGINE_URL="https://engine.invalid",
        AQA_JOBS_GCS_BUCKET="bucket-from-shell",
    )

    assert bucket == "bucket-from-shell"


def test_engine_mode_without_bucket_leaves_it_empty(
    repo: pathlib.Path, agent_url: str
) -> None:
    bucket = _run_dashboard(
        repo,
        agent_url,
        AGENT_ENGINE_URL="https://engine.invalid",
    )

    assert bucket == ""
