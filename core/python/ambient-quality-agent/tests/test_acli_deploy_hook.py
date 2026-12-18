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

"""Tests for Agents CLI 2.0 post-deploy hook (`extension/deploy_hook.py`)."""

from __future__ import annotations

import io
import json
import os
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

import _acli
import acli_aqua
import deploy_hook
import pytest

AQUA_ENGINE = "projects/p/locations/us-east1/reasoningEngines/42"
OBSERVED_RESOURCE = "projects/p/locations/us-east1/reasoningEngines/99"
REVISION = "rev-20261214-01"


class _Recorder:
    """Stand-in for `_acli.run` recording executed command vectors and options."""

    def __init__(self, returncode: int = 0) -> None:
        self.calls: list[dict[str, Any]] = []
        self.returncode = returncode

    def __call__(
        self,
        argv: list[str],
        *,
        cwd: Path | None = None,
        env: dict[str, str] | None = None,
        capture: bool = False,
        capture_stdout: bool = False,
        timeout: float | None = None,
    ) -> subprocess.CompletedProcess[str]:
        self.calls.append(
            {
                "argv": list(argv),
                "cwd": cwd,
                "env": env,
                "capture_stdout": capture_stdout,
                "timeout": timeout,
            }
        )
        return subprocess.CompletedProcess(list(argv), self.returncode, "", "")


def _build_event(source_dir: Path, **overrides: Any) -> dict[str, Any]:
    event: dict[str, Any] = {
        "schema": deploy_hook.HOOK_EVENT_SCHEMA,
        "phase": deploy_hook.HOOK_EVENT_PHASE,
        "target": "agent_runtime",
        "resource": OBSERVED_RESOURCE,
        "revision": REVISION,
        "commit": "abc1234",
        "source_dir": str(source_dir),
        "agent": "it-support-agent",
        "environment": "prod",
        "tier": "prod",
        "project": "p",
        "region": "us-east1",
    }
    event.update(overrides)
    return event


def _attach_project(
    project_dir: Path, *, aqua_resource: str = AQUA_ENGINE
) -> None:
    state_dir = project_dir / _acli.STATE_DIR_NAME
    state_dir.mkdir(parents=True, exist_ok=True)
    (state_dir / acli_aqua.ATTACHED_AQUA_FILE).write_text(
        json.dumps({"aqua_resource": aqua_resource}),
        encoding="utf-8",
    )


@pytest.fixture
def hook_env(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> tuple[Path, _Recorder]:
    """Create a 2.0 observed project detached from cwd and stub `run`."""
    project_dir = tmp_path / "observed-agent"
    (project_dir / _acli.V2_CONFIG_DIR).mkdir(parents=True)
    (project_dir / _acli.V2_MANIFEST_FILE).write_text(
        "name: it-support-agent\n", encoding="utf-8"
    )
    other_dir = tmp_path / "elsewhere"
    other_dir.mkdir()
    monkeypatch.chdir(other_dir)
    monkeypatch.delenv(deploy_hook.HOOK_EVENT_FILE_ENV, raising=False)
    monkeypatch.delenv("AGENT_ENGINE_RESOURCE_ID", raising=False)

    recorder = _Recorder()
    monkeypatch.setattr(deploy_hook, "run", recorder)
    monkeypatch.setattr(deploy_hook, "has_cli_dependencies", lambda: False)
    return project_dir, recorder


def test_attached_project_publishes_via_stdin_from_different_cwd(
    hook_env: tuple[Path, _Recorder],
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    stdin = io.StringIO(
        json.dumps(_build_event(project_dir, resource=f"{OBSERVED_RESOURCE}/"))
    )

    assert deploy_hook.main(stdin=stdin) == 0

    assert recorder.calls == [
        {
            "argv": [
                *_acli.AQUA_CLI_COMMAND,
                "publish-source",
                f"--aqua-resource={AQUA_ENGINE}",
                f"--source-root={project_dir.resolve()}",
                f"--observed-agent-resource={OBSERVED_RESOURCE}",
                f"--revision={REVISION}",
            ],
            "cwd": project_dir.resolve(),
            "env": None,
            "capture_stdout": True,
            "timeout": deploy_hook.PUBLISH_TIMEOUT_SECONDS,
        }
    ]


def test_subfolder_source_dir_uses_project_root_for_state_and_scopes_upload(
    hook_env: tuple[Path, _Recorder],
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    sub_dir = project_dir / "app"
    sub_dir.mkdir()
    stdin = io.StringIO(json.dumps(_build_event(sub_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    assert len(recorder.calls) == 1
    assert recorder.calls[0]["cwd"] == project_dir.resolve()
    assert f"--source-root={sub_dir.resolve()}" in recorder.calls[0]["argv"]


def test_full_revision_resource_name_is_normalized_to_short_id(
    hook_env: tuple[Path, _Recorder],
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    full_revision = f"{OBSERVED_RESOURCE}/runtimeRevisions/778899/"
    stdin = io.StringIO(
        json.dumps(_build_event(project_dir, revision=full_revision))
    )

    assert deploy_hook.main(stdin=stdin) == 0
    assert "--revision=778899" in recorder.calls[0]["argv"]


def test_event_file_env_takes_precedence_over_stdin(
    hook_env: tuple[Path, _Recorder],
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    event_file = tmp_path / "event.json"
    event_file.write_text(
        json.dumps(_build_event(project_dir, revision="rev-from-file")),
        encoding="utf-8",
    )
    monkeypatch.setenv(deploy_hook.HOOK_EVENT_FILE_ENV, str(event_file))

    assert deploy_hook.main(stdin=io.StringIO("not valid json")) == 0
    assert len(recorder.calls) == 1
    assert "--revision=rev-from-file" in recorder.calls[0]["argv"]


def test_attached_via_deployment_metadata_publishes(
    hook_env: tuple[Path, _Recorder],
) -> None:
    project_dir, recorder = hook_env
    state_dir = project_dir / _acli.STATE_DIR_NAME
    state_dir.mkdir(parents=True, exist_ok=True)
    (state_dir / _acli.METADATA_FILE).write_text(
        json.dumps({"remote_agent_runtime_id": AQUA_ENGINE}),
        encoding="utf-8",
    )
    stdin = io.StringIO(json.dumps(_build_event(project_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    assert len(recorder.calls) == 1


def test_ambient_env_var_does_not_publish_for_unattached_project(
    hook_env: tuple[Path, _Recorder],
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
) -> None:
    project_dir, recorder = hook_env
    monkeypatch.setenv("AGENT_ENGINE_RESOURCE_ID", AQUA_ENGINE)
    stdin = io.StringIO(json.dumps(_build_event(project_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    assert recorder.calls == []
    assert capsys.readouterr().err == ""


def test_attached_project_overrides_ambient_target_env_vars(
    hook_env: tuple[Path, _Recorder],
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    project_dir, _ = hook_env
    _attach_project(project_dir, aqua_resource=f"{AQUA_ENGINE}/")
    monkeypatch.setenv(
        "AGENT_ENGINE_RESOURCE_ID",
        "projects/other/locations/us-central1/reasoningEngines/999",
    )
    monkeypatch.setenv("AGENT_ADK_BASE_URL", "http://127.0.0.1:8000")
    monkeypatch.setenv("AQA_BACKEND", "adk")
    monkeypatch.setenv(
        "AGENT_ENGINE_URL",
        "https://us-central1-aiplatform.googleapis.com/v1/projects/other/locations/us-central1/reasoningEngines/999",
    )
    monkeypatch.setenv("AGENT_A2A_BASE_URL", "http://127.0.0.1:9000")
    out_file = tmp_path / "child_argv.json"
    probe_script = tmp_path / "probe.py"
    probe_script.write_text(
        "import json, pathlib, sys; "
        f"pathlib.Path({str(out_file)!r}).write_text("
        "json.dumps(sys.argv[1:]), encoding='utf-8')\n",
        encoding="utf-8",
    )
    monkeypatch.setattr(deploy_hook, "run", _acli.run)
    monkeypatch.setattr(
        deploy_hook,
        "resolve_aqua_cli_command",
        lambda: (sys.executable, str(probe_script)),
    )
    stdin = io.StringIO(json.dumps(_build_event(project_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    child_argv = json.loads(out_file.read_text(encoding="utf-8"))
    assert f"--aqua-resource={AQUA_ENGINE}" in child_argv

    from ambient_quality_cli import aqua_cli
    from ambient_quality_shared.agent_client import AgentRuntimeClient

    client = aqua_cli._build_client(url=None, resource=AQUA_ENGINE)
    assert isinstance(client, AgentRuntimeClient)
    assert client.resource_id == AQUA_ENGINE


def test_unsupported_target_without_resource_or_revision_warns_and_exits_zero(
    hook_env: tuple[Path, _Recorder], capsys: pytest.CaptureFixture[str]
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    payload = {
        "schema": deploy_hook.HOOK_EVENT_SCHEMA,
        "phase": deploy_hook.HOOK_EVENT_PHASE,
        "source_dir": str(project_dir),
        "target": "local",
        "resource": "",
        "revision": None,
    }

    assert deploy_hook.main(stdin=io.StringIO(json.dumps(payload))) == 0
    assert recorder.calls == []
    err = capsys.readouterr().err
    assert "local" in err
    assert "agents-cli aqua publish-source" in err


def test_unattached_project_is_quiet_even_when_revision_or_resource_missing(
    hook_env: tuple[Path, _Recorder], capsys: pytest.CaptureFixture[str]
) -> None:
    project_dir, recorder = hook_env
    payload = {
        "schema": deploy_hook.HOOK_EVENT_SCHEMA,
        "phase": deploy_hook.HOOK_EVENT_PHASE,
        "source_dir": str(project_dir),
        "target": "local",
        "resource": "",
        "revision": None,
    }

    assert deploy_hook.main(stdin=io.StringIO(json.dumps(payload))) == 0
    assert recorder.calls == []
    assert capsys.readouterr().err == ""


def test_unsupported_target_is_quiet_when_unattached_and_notes_when_attached(
    hook_env: tuple[Path, _Recorder], capsys: pytest.CaptureFixture[str]
) -> None:
    project_dir, recorder = hook_env
    payload = json.dumps(
        _build_event(
            project_dir,
            target="cloud_run",
            resource="projects/p/locations/us-central1/services/my-agent",
        )
    )

    assert deploy_hook.main(stdin=io.StringIO(payload)) == 0
    assert recorder.calls == []
    assert capsys.readouterr().err == ""

    _attach_project(project_dir)
    assert deploy_hook.main(stdin=io.StringIO(payload)) == 0
    assert recorder.calls == []
    err = capsys.readouterr().err
    assert "cloud_run" in err
    assert "agents-cli aqua publish-source" in err


def test_aqua_own_checkout_is_quiet_no_op(
    hook_env: tuple[Path, _Recorder],
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    monkeypatch.setattr(_acli, "resolve_extension_root", project_dir.resolve)
    stdin = io.StringIO(json.dumps(_build_event(project_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    assert recorder.calls == []
    assert capsys.readouterr().err == ""


def test_missing_source_dir_warns_and_exits_zero(
    hook_env: tuple[Path, _Recorder],
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _, recorder = hook_env
    missing = tmp_path / "does-not-exist"
    stdin = io.StringIO(json.dumps(_build_event(missing)))

    assert deploy_hook.main(stdin=stdin) == 0
    assert recorder.calls == []
    assert "source_dir does not exist" in capsys.readouterr().err


def test_failed_publish_warns_and_never_fails_deploy(
    hook_env: tuple[Path, _Recorder], capsys: pytest.CaptureFixture[str]
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    recorder.returncode = 1
    stdin = io.StringIO(json.dumps(_build_event(project_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    err = capsys.readouterr().err
    assert "could not publish" in err
    assert "agents-cli aqua publish-source" in err


@pytest.mark.parametrize(
    ("exc", "expected_fragment"),
    [
        (OSError("uv is not installed"), "uv is not installed"),
        (
            subprocess.TimeoutExpired(cmd=["uv"], timeout=25),
            "timed out",
        ),
    ],
)
def test_subprocess_failure_warns_and_exits_zero(
    hook_env: tuple[Path, _Recorder],
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    exc: Exception,
    expected_fragment: str,
) -> None:
    project_dir, _ = hook_env
    _attach_project(project_dir)

    def raise_error(*_: Any, **__: Any) -> None:
        """Simulate a subprocess startup or timeout failure.

        Raises:
            Exception: Always raises ``exc``.
        """
        raise exc

    monkeypatch.setattr(deploy_hook, "run", raise_error)
    stdin = io.StringIO(json.dumps(_build_event(project_dir)))

    assert deploy_hook.main(stdin=stdin) == 0
    assert expected_fragment in capsys.readouterr().err


def test_resolve_aqua_cli_command_reuses_current_python_when_deps_present(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(deploy_hook, "has_cli_dependencies", lambda: True)
    assert deploy_hook.resolve_aqua_cli_command() == (
        sys.executable,
        str(deploy_hook._ACLI_AQUA_SCRIPT),
    )

    monkeypatch.setattr(deploy_hook, "has_cli_dependencies", lambda: False)
    assert deploy_hook.resolve_aqua_cli_command() == _acli.AQUA_CLI_COMMAND


def test_has_cli_dependencies_probes_real_modules(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(
        deploy_hook,
        "AQUA_CLI_DEPENDENCIES",
        (("json", "json"),),
    )
    assert deploy_hook.has_cli_dependencies() is True

    for missing in ("_aqua_missing_pkg_xyz", "_aqua_missing_pkg_xyz.submod"):
        monkeypatch.setattr(
            deploy_hook,
            "AQUA_CLI_DEPENDENCIES",
            (("missing-pkg", missing),),
        )
        assert deploy_hook.has_cli_dependencies() is False


def test_unsupported_schema_or_future_phase_are_quiet_no_ops(
    hook_env: tuple[Path, _Recorder], capsys: pytest.CaptureFixture[str]
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)

    future_phase = json.dumps(_build_event(project_dir, phase="pre"))
    assert deploy_hook.main(stdin=io.StringIO(future_phase)) == 0
    assert recorder.calls == []
    assert capsys.readouterr().err == ""

    future_schema = json.dumps(
        _build_event(project_dir, schema="deploy-hook-event/v2")
    )
    assert deploy_hook.main(stdin=io.StringIO(future_schema)) == 0
    assert recorder.calls == []
    assert capsys.readouterr().err == ""


def test_tty_stdin_fails_fast_without_reading(
    hook_env: tuple[Path, _Recorder], capsys: pytest.CaptureFixture[str]
) -> None:
    class _TtyStream(io.StringIO):
        def isatty(self) -> bool:
            return True

        def read(self, size: int | None = -1) -> str:
            raise AssertionError("read() must not block on a TTY")

    _, recorder = hook_env
    assert deploy_hook.main(stdin=_TtyStream()) == 1
    assert recorder.calls == []
    assert "stdin is a terminal" in capsys.readouterr().err


@pytest.mark.parametrize(
    ("raw_text", "expected_fragment"),
    [
        ("", "empty deploy hook event payload"),
        ("{not json", "invalid deploy hook JSON"),
        ("[]", "must be a JSON object"),
    ],
)
def test_invalid_hook_envelope_returns_nonzero_with_warning(
    hook_env: tuple[Path, _Recorder],
    raw_text: str,
    expected_fragment: str,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _, recorder = hook_env

    assert deploy_hook.main(stdin=io.StringIO(raw_text)) == 1
    assert recorder.calls == []
    assert expected_fragment in capsys.readouterr().err


@pytest.mark.parametrize(
    ("overrides", "expected_fragment"),
    [
        ({"resource": "/"}, "resource"),
        ({"revision": "/"}, "revision"),
        ({"revision": ""}, "revision"),
    ],
)
def test_attached_project_rejects_malformed_resource_or_revision(
    hook_env: tuple[Path, _Recorder],
    overrides: dict[str, Any],
    expected_fragment: str,
    capsys: pytest.CaptureFixture[str],
) -> None:
    project_dir, recorder = hook_env
    _attach_project(project_dir)
    raw = json.dumps(_build_event(project_dir, **overrides))

    assert deploy_hook.main(stdin=io.StringIO(raw)) == 1
    assert recorder.calls == []
    assert expected_fragment in capsys.readouterr().err


def test_unreadable_event_file_returns_nonzero(
    hook_env: tuple[Path, _Recorder],
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _, recorder = hook_env
    monkeypatch.setenv(
        deploy_hook.HOOK_EVENT_FILE_ENV, str(tmp_path / "missing.json")
    )

    assert deploy_hook.main(stdin=io.StringIO("")) == 1
    assert recorder.calls == []
    assert deploy_hook.HOOK_EVENT_FILE_ENV in capsys.readouterr().err


@pytest.mark.skipif(os.name != "posix", reason="POSIX process groups only")
def test_run_timeout_terminates_child_process_group(tmp_path: Path) -> None:
    pid_file = tmp_path / "grandchild.pid"
    script = (
        "import pathlib, subprocess, sys, time; "
        "child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(30)']); "
        f"pathlib.Path({str(pid_file)!r}).write_text(str(child.pid), encoding='utf-8'); "
        "time.sleep(30)"
    )

    with pytest.raises(subprocess.TimeoutExpired):
        _acli.run([sys.executable, "-c", script], timeout=0.4)

    assert pid_file.is_file()
    grandchild_pid = int(pid_file.read_text(encoding="utf-8"))
    # Reap window for the OS after SIGKILL on the process group.
    deadline = time.monotonic() + 2.0
    alive = True
    while time.monotonic() < deadline:
        try:
            os.kill(grandchild_pid, 0)
        except ProcessLookupError:
            alive = False
            break
        time.sleep(0.05)
    assert not alive, f"grandchild pid {grandchild_pid} survived timeout"


@pytest.mark.skipif(os.name != "posix", reason="POSIX process groups only")
def test_run_interrupt_terminates_child_process_group(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    pid_file = tmp_path / "grandchild.pid"
    script = (
        "import pathlib, subprocess, sys, time; "
        "child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(30)']); "
        f"pathlib.Path({str(pid_file)!r}).write_text(str(child.pid), encoding='utf-8'); "
        "time.sleep(30)"
    )

    real_popen = subprocess.Popen

    class _InterruptingPopen(real_popen):  # type: ignore[misc,valid-type]
        def communicate(
            self, input: str | None = None, timeout: float | None = None
        ) -> tuple[str, str]:
            """Wait for the grandchild PID file, then raise KeyboardInterrupt.

            Args:
                input: Unused stdin payload.
                timeout: Unused timeout in seconds.

            Returns:
                Never returns.

            Raises:
                KeyboardInterrupt: Always raised once grandchild starts.
            """
            wait_until = time.monotonic() + 5.0
            while not pid_file.is_file() and time.monotonic() < wait_until:
                time.sleep(0.02)
            raise KeyboardInterrupt

    monkeypatch.setattr(_acli.subprocess, "Popen", _InterruptingPopen)

    with pytest.raises(KeyboardInterrupt):
        _acli.run([sys.executable, "-c", script], timeout=30.0)

    assert pid_file.is_file()
    grandchild_pid = int(pid_file.read_text(encoding="utf-8"))
    deadline = time.monotonic() + 2.0
    alive = True
    while time.monotonic() < deadline:
        try:
            os.kill(grandchild_pid, 0)
        except ProcessLookupError:
            alive = False
            break
        time.sleep(0.05)
    assert not alive, f"grandchild pid {grandchild_pid} survived interrupt"
