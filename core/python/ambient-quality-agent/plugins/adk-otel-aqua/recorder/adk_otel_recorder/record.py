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

"""Records scenarios under every recording, or checks the committed files.

Run from the repository root, with the recorder on the module path:

    PYTHONPATH=plugins/adk-otel-aqua/recorder \\
        python3 -m adk_otel_recorder.record [--recording NAME ...] \\
        [--scenario NAME ...] [--check]

The host needs only Python and `uv`. Each pair gets a cached venv, and each
(recording, scenario) runs in its own child process with a clean environment,
because the OpenTelemetry providers and the GenAI instrumentation settings
bind once per process.

Wiring::

    main()
        ├── select_jobs()                    recordings.RECORDINGS
        ├── ensure_pair_venv()  per pair ──► uv venv, uv pip install
        ├── per (recording, scenario):
        │     build_child_command(), build_child_env()
        │         └──► <venv>/bin/python -m adk_otel_recorder.run_recording
        ├── read_recorded_files(), list_declared_keys()   (stray files)
        └── --check: build_check_report()
"""

from __future__ import annotations

import argparse
import hashlib
import os
import shutil
import subprocess
import sys
import tempfile
from collections.abc import Callable, Mapping, Sequence
from pathlib import Path

from adk_otel_recorder.recordings import (
    PAIRS_DIR,
    RECORDER_DIR,
    RECORDINGS,
    SCENARIOS_DIR,
    Recording,
)

PYTHON_VERSION = "3.12"
PYPI_INDEX_URL = "https://pypi.org/simple"
# The child sees only these host variables, so the host's OTEL_*, ADK_* and
# GOOGLE_* settings cannot change what a recording emits.
_INHERITED_HOST_VARIABLES = ("PATH", "HOME")
_FIXED_CHILD_ENV = {
    "PYTHONHASHSEED": "0",
    "GOOGLE_API_USE_CLIENT_CERTIFICATE": "false",
    "GOOGLE_GENAI_USE_VERTEXAI": "false",
    "GOOGLE_API_KEY": "fake-api-key",
}
_VENV_COMPLETE_MARKER = ".adk-otel-recorder-complete"
_HASH_LENGTH = 12

CommandRunner = Callable[[Sequence[str], Mapping[str, str]], None]


def build_venv_path(
    pair: str, requirements: bytes, python_version: str, cache_root: Path
) -> Path:
    """Builds the path of the cached venv of a pair.

    Args:
        pair: The pair name, such as `adk2.13-genai1.3`.
        requirements: The content of the pair's `requirements.txt`.
        python_version: The Python version that `uv venv` gets.
        cache_root: The cache directory of the user.

    Returns:
        `<cache_root>/adk-otel-recorder/venvs/<pair>-<short hash>`, where a
        change of the requirements or the Python version changes the hash.
    """
    digest = hashlib.sha256(
        python_version.encode("utf-8") + b"\0" + requirements
    ).hexdigest()[:_HASH_LENGTH]
    return cache_root / "adk-otel-recorder" / "venvs" / f"{pair}-{digest}"


def resolve_cache_root(host_env: Mapping[str, str]) -> Path:
    """Chooses the user cache directory.

    Args:
        host_env: The environment of the host process.

    Returns:
        `$XDG_CACHE_HOME` when set, else `~/.cache`.
    """
    xdg_cache_home = host_env.get("XDG_CACHE_HOME")
    if xdg_cache_home:
        return Path(xdg_cache_home)
    return Path(host_env.get("HOME", str(Path.home()))) / ".cache"


def build_uv_env(host_env: Mapping[str, str]) -> dict[str, str]:
    """Builds the environment of the `uv` commands.

    Args:
        host_env: The environment of the host process.

    Returns:
        The host environment with PyPI as the only package index, so that a
        configured mirror cannot change what gets installed.
    """
    return {
        **host_env,
        "UV_INDEX_URL": PYPI_INDEX_URL,
        "UV_DEFAULT_INDEX": PYPI_INDEX_URL,
    }


def build_child_env(
    recording: Recording, host_env: Mapping[str, str]
) -> dict[str, str]:
    """Builds the clean environment of one recording process.

    Args:
        recording: The recording to run.
        host_env: The environment of the host process.

    Returns:
        PATH and HOME from the host, the recorder on PYTHONPATH, fixed
        settings that keep the run offline and repeatable, and the
        recording's telemetry variables. No other host variable is passed.
    """
    return {
        **{
            name: host_env[name]
            for name in _INHERITED_HOST_VARIABLES
            if name in host_env
        },
        "PYTHONPATH": str(RECORDER_DIR),
        **_FIXED_CHILD_ENV,
        **recording.env,
    }


def build_child_command(
    venv: Path, recording: Recording, scenario: str, output: Path
) -> list[str]:
    """Builds the command that records one scenario under one recording.

    Args:
        venv: The venv of the recording's pair.
        recording: The recording to run.
        scenario: The scenario name.
        output: Where the child writes the recorded JSON file.

    Returns:
        The command as an argument list.
    """
    return [
        str(venv / "bin" / "python"),
        "-m",
        "adk_otel_recorder.run_recording",
        "--recording",
        recording.name,
        "--scenario",
        scenario,
        "--output",
        str(output),
    ]


def build_recorded_key(scenario: str, recording_name: str) -> str:
    """Builds the key of a recorded file, relative to `scenarios/`.

    Args:
        scenario: The scenario name.
        recording_name: The recording name.

    Returns:
        `<scenario>/recorded/<recording name>.json`.
    """
    return f"{scenario}/recorded/{recording_name}.json"


def list_declared_keys(recordings: Sequence[Recording]) -> set[str]:
    """Lists the recorded files that the recordings declare.

    Args:
        recordings: The recordings.

    Returns:
        One key per (recording, scenario) pair.
    """
    return {
        build_recorded_key(scenario, recording.name)
        for recording in recordings
        for scenario in recording.scenarios
    }


def select_jobs(
    recordings: Sequence[Recording],
    recording_names: Sequence[str],
    scenario_names: Sequence[str],
) -> list[tuple[Recording, str]]:
    """Selects the (recording, scenario) pairs to run.

    Args:
        recordings: All declared recordings.
        recording_names: Recordings to keep; empty keeps all.
        scenario_names: Scenarios to keep; empty keeps all.

    Returns:
        The selected pairs, in declaration order.

    Raises:
        ValueError: A name matches no declared recording or scenario, or the
            filters together select no pair.
    """
    known_recordings = {recording.name for recording in recordings}
    known_scenarios = {
        s for recording in recordings for s in recording.scenarios
    }
    unknown = sorted(set(recording_names) - known_recordings) + sorted(
        set(scenario_names) - known_scenarios
    )
    if unknown:
        raise ValueError(f"Unknown recording or scenario: {', '.join(unknown)}")
    jobs = [
        (recording, scenario)
        for recording in recordings
        if not recording_names or recording.name in recording_names
        for scenario in recording.scenarios
        if not scenario_names or scenario in scenario_names
    ]
    if not jobs:
        raise ValueError(
            "The --recording and --scenario filters select no (recording,"
            " scenario) pair: no selected recording declares a selected"
            " scenario"
        )
    return jobs


def read_recorded_files(scenarios_dir: Path) -> dict[str, bytes]:
    """Reads every recorded file below a scenarios directory.

    Args:
        scenarios_dir: A directory laid out like `scenarios/`.

    Returns:
        The content of each `<scenario>/recorded/**/*.json` file, keyed
        by its path relative to `scenarios_dir`.
    """
    return {
        path.relative_to(scenarios_dir).as_posix(): path.read_bytes()
        for path in sorted(scenarios_dir.glob("*/recorded/**/*.json"))
    }


def build_check_report(
    fresh: Mapping[str, bytes],
    committed: Mapping[str, bytes],
    declared: set[str],
) -> list[str]:
    """Compares fresh recordings with the committed files.

    Args:
        fresh: The files that this run recorded, by key.
        committed: Every recorded file in the repository, by key.
        declared: The keys of all files that the recordings declare.

    Returns:
        One line per problem, sorted by key: a fresh file that is missing or
        differs from the committed one, or a committed file that no
        recording declares. Empty when everything matches.
    """
    problems: dict[str, str] = {}
    for key, content in fresh.items():
        if key not in committed:
            problems[key] = f"missing: {key}"
        elif committed[key] != content:
            problems[key] = f"differs: {key}"
    for key in committed.keys() - declared:
        problems[key] = f"stray: {key}"
    return [problems[key] for key in sorted(problems)]


def ensure_pair_venv(
    pair: str,
    cache_root: Path,
    run_command: CommandRunner,
    host_env: Mapping[str, str],
) -> Path:
    """Creates the venv of a pair, or reuses a complete cached one.

    Args:
        pair: The pair name.
        cache_root: The user cache directory.
        run_command: Runs one command with an environment; raises on failure.
        host_env: The environment of the host process.

    Returns:
        The venv path.
    """
    requirements = PAIRS_DIR / pair / "requirements.txt"
    venv = build_venv_path(
        pair, requirements.read_bytes(), PYTHON_VERSION, cache_root
    )
    if (venv / _VENV_COMPLETE_MARKER).is_file():
        return venv
    # A venv without the marker comes from an interrupted install.
    shutil.rmtree(venv, ignore_errors=True)
    uv_env = build_uv_env(host_env)
    # --no-config keeps the uv settings of the enclosing project, such as
    # dependency overrides, out of the pinned pair.
    run_command(
        [
            "uv",
            "venv",
            "--no-config",
            "--quiet",
            "--python",
            PYTHON_VERSION,
            str(venv),
        ],
        uv_env,
    )
    run_command(
        [
            "uv",
            "pip",
            "install",
            "--no-config",
            "--quiet",
            "--python",
            str(venv / "bin" / "python"),
            "-r",
            str(requirements),
        ],
        uv_env,
    )
    (venv / _VENV_COMPLETE_MARKER).touch()
    return venv


def run_checked_command(command: Sequence[str], env: Mapping[str, str]) -> None:
    """Runs a command and stops the recorder when it fails.

    Args:
        command: The argument list.
        env: The complete environment of the command.

    Returns:
        None.

    Raises:
        SystemExit: The command exited with a non-zero code.
    """
    # The commands are fixed argument lists without a shell.
    result = subprocess.run(command, env=dict(env), check=False)  # noqa: S603
    if result.returncode != 0:
        raise SystemExit(
            f"Command failed with exit code {result.returncode}:"
            f" {' '.join(command)}"
        )


def main(argv: Sequence[str] | None = None) -> int:
    """Records the selected scenarios, or checks the committed files.

    Args:
        argv: The command-line arguments without the program name; None reads
            `sys.argv`.

    Returns:
        The process exit code: 0 on success, 1 when `--check` finds a
        difference.

    Raises:
        SystemExit: A name is unknown, the filters select no (recording,
            scenario) pair, `uv` is missing, or a command fails.
    """
    args = _parse_args(argv)
    try:
        jobs = select_jobs(RECORDINGS, args.recording, args.scenario)
    except ValueError as error:
        raise SystemExit(str(error)) from None
    if shutil.which("uv") is None:
        raise SystemExit(
            "The recorder needs uv to build the venvs of the pairs; install"
            " it from https://docs.astral.sh/uv/"
        )

    host_env = dict(os.environ)
    cache_root = resolve_cache_root(host_env)
    venvs = {
        pair: ensure_pair_venv(pair, cache_root, run_checked_command, host_env)
        for pair in dict.fromkeys(recording.pair for recording, _ in jobs)
    }
    with tempfile.TemporaryDirectory(prefix="adk-otel-recorder-") as temp:
        output_root = Path(temp) if args.check else SCENARIOS_DIR
        for recording, scenario in jobs:
            print(f"Recording {scenario} under {recording.name}", flush=True)
            output = output_root / build_recorded_key(scenario, recording.name)
            run_checked_command(
                build_child_command(
                    venvs[recording.pair], recording, scenario, output
                ),
                build_child_env(recording, host_env),
            )
        committed = read_recorded_files(SCENARIOS_DIR)
        declared = list_declared_keys(RECORDINGS)
        if args.check:
            report = build_check_report(
                read_recorded_files(output_root), committed, declared
            )
        else:
            report = [
                f"stray: {key}" for key in sorted(committed.keys() - declared)
            ]
    if not report:
        print(
            "Recorded files match." if args.check else "Recorded files written."
        )
        return 0
    for line in report:
        print(line, file=sys.stderr)
    if args.check:
        print(
            "Recorded files are out of date. Run the recorder without --check"
            " and commit the result.",
            file=sys.stderr,
        )
        return 1
    print(
        "Delete the stray files, or declare them in recordings.py.",
        file=sys.stderr,
    )
    return 0


def _parse_args(argv: Sequence[str] | None) -> argparse.Namespace:
    """Parses the command-line arguments.

    Args:
        argv: The arguments without the program name; None reads `sys.argv`.

    Returns:
        The parsed `recording` and `scenario` lists, and the `check` flag.
    """
    parser = argparse.ArgumentParser(
        prog="python -m adk_otel_recorder.record",
        description="Records ADK telemetry for the converter tests.",
    )
    parser.add_argument(
        "--recording",
        action="append",
        default=[],
        metavar="NAME",
        help="Record only this recording; repeatable. Default: all.",
    )
    parser.add_argument(
        "--scenario",
        action="append",
        default=[],
        metavar="NAME",
        help="Record only this scenario; repeatable. Default: all.",
    )
    parser.add_argument(
        "--check",
        action="store_true",
        help=(
            "Record into a temporary directory and fail when the result"
            " differs from the committed files."
        ),
    )
    return parser.parse_args(argv)


if __name__ == "__main__":
    sys.exit(main())
