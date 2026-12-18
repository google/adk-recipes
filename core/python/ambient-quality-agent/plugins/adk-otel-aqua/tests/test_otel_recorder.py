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

"""Tests for the host logic of the recorder command, without running uv."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from pathlib import Path

import pytest
from adk_otel_recorder import record
from adk_otel_recorder.recordings import (
    PAIRS_DIR,
    RECORDER_DIR,
    RECORDINGS,
    SCENARIOS_DIR,
    Recording,
    get_recording,
)

_RECORDING = Recording(
    name="adk9-genai9/schema2_test",
    pair="adk9-genai9",
    env={"ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN": "2"},
    scenarios=("smoke", "multi"),
    purpose="Test recording.",
)
_OTHER = Recording(
    name="adk9-genai9/schema1_test",
    pair="adk9-genai9",
    env={},
    scenarios=("smoke",),
    purpose="Other test recording.",
)


def test_the_venv_path_depends_on_requirements_and_python() -> None:
    cache = Path("/cache")
    pair = "adk2.13-genai1.3"

    first = record.build_venv_path(pair, b"a==1\n", "3.12", cache)

    assert first.parent == cache / "adk-otel-recorder" / "venvs"
    assert first.name.startswith(f"{pair}-")
    assert len(first.name) == len(f"{pair}-") + 12
    assert first == record.build_venv_path(pair, b"a==1\n", "3.12", cache)
    assert first != record.build_venv_path(pair, b"a==2\n", "3.12", cache)
    assert first != record.build_venv_path(pair, b"a==1\n", "3.13", cache)


def test_the_cache_root_prefers_xdg_cache_home() -> None:
    assert record.resolve_cache_root(
        {"XDG_CACHE_HOME": "/xdg", "HOME": "/home/u"}
    ) == Path("/xdg")
    assert record.resolve_cache_root({"HOME": "/home/u"}) == Path(
        "/home/u/.cache"
    )


def test_the_child_env_is_clean() -> None:
    host_env = {
        "PATH": "/bin",
        "HOME": "/home/u",
        "OTEL_SEMCONV_STABILITY_OPT_IN": "gen_ai_latest_experimental",
        "ADK_CAPTURE_MESSAGE_CONTENT_IN_SPANS": "true",
        "GOOGLE_CLOUD_PROJECT": "host-project",
        "GOOGLE_API_KEY": "real-key",
        "VIRTUAL_ENV": "/venv",
    }

    env = record.build_child_env(_RECORDING, host_env)

    assert env == {
        "PATH": "/bin",
        "HOME": "/home/u",
        "PYTHONPATH": str(RECORDER_DIR),
        "PYTHONHASHSEED": "0",
        "GOOGLE_API_USE_CLIENT_CERTIFICATE": "false",
        "GOOGLE_GENAI_USE_VERTEXAI": "false",
        "GOOGLE_API_KEY": "fake-api-key",
        "ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN": "2",
    }


def test_the_uv_env_forces_pypi() -> None:
    env = record.build_uv_env({"PATH": "/bin", "UV_INDEX_URL": "https://m"})

    assert env["UV_INDEX_URL"] == "https://pypi.org/simple"
    assert env["UV_DEFAULT_INDEX"] == "https://pypi.org/simple"
    assert env["PATH"] == "/bin"


def test_the_child_command_runs_the_venv_python() -> None:
    command = record.build_child_command(
        Path("/venv"), _RECORDING, "smoke", Path("/out/x.json")
    )

    assert command == [
        "/venv/bin/python",
        "-m",
        "adk_otel_recorder.run_recording",
        "--recording",
        "adk9-genai9/schema2_test",
        "--scenario",
        "smoke",
        "--output",
        "/out/x.json",
    ]


def test_jobs_are_selected_by_recording_and_scenario() -> None:
    recordings = (_RECORDING, _OTHER)

    assert record.select_jobs(recordings, [], []) == [
        (_RECORDING, "smoke"),
        (_RECORDING, "multi"),
        (_OTHER, "smoke"),
    ]
    assert record.select_jobs(recordings, [_OTHER.name], []) == [
        (_OTHER, "smoke")
    ]
    assert record.select_jobs(recordings, [], ["multi"]) == [
        (_RECORDING, "multi")
    ]


def test_an_unknown_name_is_rejected() -> None:
    with pytest.raises(ValueError, match="nope"):
        record.select_jobs((_RECORDING,), ["nope"], [])


def test_filters_that_select_nothing_are_rejected() -> None:
    with pytest.raises(ValueError, match="select no"):
        record.select_jobs((_RECORDING, _OTHER), [_OTHER.name], ["multi"])


def test_main_fails_when_the_filters_select_nothing(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(record, "RECORDINGS", (_RECORDING, _OTHER))

    with pytest.raises(SystemExit, match="select no"):
        record.main(
            ["--check", "--recording", _OTHER.name, "--scenario", "multi"]
        )


def test_declared_keys_cover_every_recording_and_scenario() -> None:
    assert record.list_declared_keys((_RECORDING, _OTHER)) == {
        "smoke/recorded/adk9-genai9/schema2_test.json",
        "multi/recorded/adk9-genai9/schema2_test.json",
        "smoke/recorded/adk9-genai9/schema1_test.json",
    }


def test_the_check_report_names_each_problem() -> None:
    declared = {"a.json", "b.json", "c.json"}
    fresh = {"a.json": b"same", "b.json": b"new", "c.json": b"added"}
    committed = {"a.json": b"same", "b.json": b"old", "z.json": b"left over"}

    report = record.build_check_report(fresh, committed, declared)

    assert report == ["differs: b.json", "missing: c.json", "stray: z.json"]


def test_the_check_report_is_empty_when_everything_matches() -> None:
    files = {"a.json": b"same"}

    assert record.build_check_report(files, dict(files), {"a.json"}) == []


def test_recorded_files_are_read_by_key(tmp_path: Path) -> None:
    path = tmp_path / "smoke" / "recorded" / "adk9-genai9" / "schema2_test.json"
    path.parent.mkdir(parents=True)
    path.write_bytes(b"{}\n")
    (tmp_path / "smoke" / "script.py").write_text("")

    assert record.read_recorded_files(tmp_path) == {
        "smoke/recorded/adk9-genai9/schema2_test.json": b"{}\n"
    }


def test_a_new_venv_is_created_and_marked_complete(tmp_path: Path) -> None:
    commands: list[list[str]] = []

    def run_command(command: Sequence[str], env: Mapping[str, str]) -> None:
        commands.append(list(command))
        assert env["UV_INDEX_URL"] == "https://pypi.org/simple"
        if command[1] == "venv":
            Path(command[-1]).mkdir(parents=True)

    pair = "adk2.13-genai1.3"
    venv = record.ensure_pair_venv(pair, tmp_path, run_command, {"PATH": "/b"})

    assert [command[:3] for command in commands] == [
        ["uv", "venv", "--no-config"],
        ["uv", "pip", "install"],
    ]
    assert str(PAIRS_DIR / pair / "requirements.txt") in commands[1]
    commands.clear()
    assert record.ensure_pair_venv(pair, tmp_path, run_command, {}) == venv
    assert commands == []


def test_every_recording_is_well_formed() -> None:
    names = [recording.name for recording in RECORDINGS]
    assert len(names) == len(set(names))
    for recording in RECORDINGS:
        assert recording.name.startswith(f"{recording.pair}/")
        assert (PAIRS_DIR / recording.pair / "requirements.txt").is_file()
        assert recording.env["ADK_EXPERIMENTAL_TELEMETRY"] == "true"
        for scenario in recording.scenarios:
            assert (SCENARIOS_DIR / scenario / "script.py").is_file()
        assert get_recording(recording.name) is recording
    assert get_recording("missing") is None
