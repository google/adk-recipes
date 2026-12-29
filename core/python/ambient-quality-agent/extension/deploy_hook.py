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

"""Post-deploy hook (`hooks.deploy.post`) for Agents CLI 2.0 (`deploy-hook-event/v1`).

Agents CLI 2.0 delivers a `deploy-hook-event/v1` JSON payload via
`AGENTS_CLI_HOOK_EVENT_FILE` or `stdin` after a deployment succeeds. When the
deployed project at `source_dir` is attached to AQuA (recorded in `.aqua/`),
this hook uploads a best-effort source snapshot of `source_dir` keyed by the
event's `revision` for root-cause analysis.

Unattached projects, AQuA's own repository checkout, and unrecognized schemas or
non-`post` lifecycle phases are quiet no-ops so a user-scope (`--global`)
install does not affect unrelated deployments. Snapshot upload failures log a
warning to stderr without failing `agents-cli deploy`.

Standard library only so the hook can run with or without pre-installed CLI
dependencies.
"""

from __future__ import annotations

import importlib.util
import json
import os
import subprocess
import sys
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any, TextIO

import acli_aqua
from _acli import (
    AQUA_CLI_COMMAND,
    AQUA_CLI_DEPENDENCIES,
    echo,
    find_project_root,
    is_aqua_own_checkout,
    run,
)

HOOK_EVENT_FILE_ENV = "AGENTS_CLI_HOOK_EVENT_FILE"
HOOK_EVENT_SCHEMA = "deploy-hook-event/v1"
HOOK_EVENT_PHASE = "post"

# Deploy targets whose resource and revision format `publish-source` supports.
SUPPORTED_TARGETS = frozenset({"agent_runtime"})

# Bounded below Agents CLI 2.0's default 30s deploy-hook timeout so a slow
# upload logs a warning and terminates its process group cleanly.
PUBLISH_TIMEOUT_SECONDS = 25

_ACLI_AQUA_SCRIPT = Path(__file__).resolve().parent / "acli_aqua.py"


class HookEventError(ValueError):
    """Raised when a deploy hook payload is missing or malformed."""


@dataclass(frozen=True)
class DeployHookEvent:
    """Validated target fields from a `deploy-hook-event/v1` payload."""

    target: str
    resource: str
    revision: str


def read_hook_event_payload(stdin: TextIO | None = None) -> dict[str, Any]:
    """Read and decode the raw JSON object delivered to the deploy hook.

    Reads from `AGENTS_CLI_HOOK_EVENT_FILE` when set, falling back to ``stdin``.

    Args:
        stdin: Input stream used when `AGENTS_CLI_HOOK_EVENT_FILE` is unset
            (defaults to `sys.stdin`).

    Returns:
        Decoded JSON mapping.

    Raises:
        HookEventError: If the payload cannot be read, stdin is an interactive
            TTY, the payload is empty, is not valid JSON, or is not a JSON
            object.
    """
    event_file = os.environ.get(HOOK_EVENT_FILE_ENV, "").strip()
    if event_file:
        try:
            raw = Path(event_file).read_text(encoding="utf-8")
        except (OSError, UnicodeDecodeError) as error:
            raise HookEventError(
                f"could not read {HOOK_EVENT_FILE_ENV} ({event_file}): {error}"
            ) from error
    else:
        stream = stdin if stdin is not None else sys.stdin
        if stream.isatty():
            raise HookEventError(
                "stdin is a terminal; pipe deploy-hook-event/v1 JSON or set "
                f"{HOOK_EVENT_FILE_ENV}"
            )
        try:
            raw = stream.read()
        except (OSError, UnicodeDecodeError) as error:
            raise HookEventError(
                f"could not read deploy hook stdin: {error}"
            ) from error

    if not raw.strip():
        raise HookEventError("empty deploy hook event payload")

    try:
        data = json.loads(raw)
    except json.JSONDecodeError as error:
        raise HookEventError(f"invalid deploy hook JSON: {error}") from error

    if not isinstance(data, dict):
        raise HookEventError("deploy hook event payload must be a JSON object")
    return data


def _extract_required_string(payload: Mapping[str, Any], field: str) -> str:
    """Extract a required non-empty string field from ``payload``.

    Args:
        payload: Raw decoded hook event mapping.
        field: Field name to read.

    Returns:
        The validated string value.

    Raises:
        HookEventError: If the field is missing, not a string, or blank.
    """
    value = payload.get(field)
    if not isinstance(value, str) or not value.strip():
        raise HookEventError(
            f"deploy hook event requires a non-empty string {field!r}"
        )
    return value


def parse_deploy_hook_event(payload: Mapping[str, Any]) -> DeployHookEvent:
    """Validate and parse target fields from a `deploy-hook-event/v1` mapping.

    Args:
        payload: Decoded JSON object from `AGENTS_CLI_HOOK_EVENT_FILE` or stdin.

    Returns:
        Typed :class:`DeployHookEvent` with normalized `resource` and
        `revision`.

    Raises:
        HookEventError: If required target fields are missing or invalid.
    """
    resource = _extract_required_string(payload, "resource").rstrip("/")
    if not resource:
        raise HookEventError(
            "deploy hook event requires a non-empty string 'resource'"
        )

    # Normalize full revision resource names to the short revision ID that
    # `publish-source` and root-cause analysis key snapshots by.
    revision = (
        _extract_required_string(payload, "revision")
        .rstrip("/")
        .rsplit("/", 1)[-1]
    )
    if not revision:
        raise HookEventError(
            "deploy hook event requires a non-empty string 'revision'"
        )

    return DeployHookEvent(
        target=_extract_required_string(payload, "target"),
        resource=resource,
        revision=revision,
    )


def has_cli_dependencies() -> bool:
    """Return True when all third-party AQuA CLI imports are available here.

    Checks module presence only (not package versions).

    Returns:
        True if every dependency in :data:`AQUA_CLI_DEPENDENCIES` has an import
        spec in the current interpreter.
    """
    for _, import_name in AQUA_CLI_DEPENDENCIES:
        try:
            if importlib.util.find_spec(import_name) is None:
                return False
        except (ModuleNotFoundError, ValueError):
            return False
    return True


def resolve_aqua_cli_command() -> tuple[str, ...]:
    """Return the command prefix that runs `extension/acli_aqua.py`.

    Reuses `sys.executable` when the current interpreter already provides the
    CLI imports (such as under Agents CLI 2.0's pinned `execution` runner),
    avoiding a nested `uv` invocation. Presence only is checked; any runtime
    incompatibility falls back to the hook's best-effort warning. Falls back to
    :data:`AQUA_CLI_COMMAND` in a stdlib-only interpreter.

    Returns:
        Command prefix tokens ending with `extension/acli_aqua.py`.
    """
    if has_cli_dependencies():
        return (sys.executable, str(_ACLI_AQUA_SCRIPT))
    return AQUA_CLI_COMMAND


def _warn_unsupported_target(target: str) -> None:
    """Log a best-effort warning for a deploy target without auto-upload.

    Args:
        target: Deploy target identifier from the hook event.
    """
    echo(
        f"AQuA: automatic source upload is not yet supported for target "
        f"'{target}'. Upload manually with: "
        "agents-cli aqua publish-source"
    )


def publish_deployed_source(
    event: DeployHookEvent,
    *,
    source_dir: Path,
    state_root: Path,
    aqua_engine: str,
) -> None:
    """Upload the deployed agent's source snapshot to AQuA best-effort.

    Runs `publish-source` with `cwd=state_root` and passes `--aqua-resource`
    explicitly so ambient backend environment variables cannot redirect or
    break uploads away from the project's local `.aqua/` target. Logs a
    warning to stderr without raising if the target is unsupported or the
    upload fails.

    Args:
        event: Validated `deploy-hook-event/v1` target fields.
        source_dir: Resolved local path to the deployed agent source directory.
        state_root: Project root holding `.aqua/` state.
        aqua_engine: AQuA engine resource ID recorded in ``state_root/.aqua/``.
    """
    if event.target not in SUPPORTED_TARGETS:
        _warn_unsupported_target(event.target)
        return

    command = [
        *resolve_aqua_cli_command(),
        "publish-source",
        f"--aqua-resource={aqua_engine.rstrip('/')}",
        f"--source-root={source_dir}",
        f"--observed-agent-resource={event.resource}",
        f"--revision={event.revision}",
    ]
    echo("\n📦 Publishing the observed agent's source for root-cause analysis")
    try:
        result = run(
            command,
            cwd=state_root,
            capture_stdout=True,
            timeout=PUBLISH_TIMEOUT_SECONDS,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        echo(f"AQuA: source snapshot skipped ({error}).")
        return
    if result.returncode != 0:
        echo(
            "AQuA: could not publish the source snapshot; root-cause analysis "
            "will have no code for this revision. Retry with: "
            "agents-cli aqua publish-source"
        )


def main(stdin: TextIO | None = None) -> int:
    """Run the `hooks.deploy.post` handler for a `deploy-hook-event/v1` event.

    Checks schema, phase, local `.aqua/` attachment, and target support before
    validating target-specific fields (`resource`, `revision`) so unattached
    projects stay silent and unsupported targets warn cleanly even when they
    omit optional metadata.

    Args:
        stdin: Optional input stream for testing when
            `AGENTS_CLI_HOOK_EVENT_FILE` is unset.

    Returns:
        `0` on success, quiet no-op, unsupported schema/phase/target, or
        best-effort upload warning; `1` if the hook payload is unreadable or
        malformed for an attached supported deploy.
    """
    try:
        payload = read_hook_event_payload(stdin)
        schema = _extract_required_string(payload, "schema")
        if schema != HOOK_EVENT_SCHEMA:
            return 0
        phase = _extract_required_string(payload, "phase")
        if phase != HOOK_EVENT_PHASE:
            return 0
        raw_source_dir = _extract_required_string(payload, "source_dir")
    except HookEventError as error:
        echo(f"AQuA: deploy hook skipped ({error}).")
        return 1

    source_dir = Path(raw_source_dir).resolve()
    if not source_dir.is_dir():
        echo(
            "AQuA: deploy hook skipped because source_dir does not exist: "
            f"{source_dir}"
        )
        return 0

    state_root = find_project_root(source_dir) or source_dir
    if is_aqua_own_checkout(state_root):
        return 0
    aqua_engine = (
        (acli_aqua.read_recorded_engine_id(state_root) or "")
        .strip()
        .rstrip("/")
    )
    if not aqua_engine:
        return 0

    try:
        target = _extract_required_string(payload, "target")
    except HookEventError as error:
        echo(f"AQuA: deploy hook skipped ({error}).")
        return 1

    if target not in SUPPORTED_TARGETS:
        _warn_unsupported_target(target)
        return 0

    try:
        event = parse_deploy_hook_event(payload)
    except HookEventError as error:
        echo(f"AQuA: deploy hook skipped ({error}).")
        return 1

    publish_deployed_source(
        event,
        source_dir=source_dir,
        state_root=state_root,
        aqua_engine=aqua_engine,
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
