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

"""AQuA hooks for the Agent Command Center: `bindings`, `panels` and `actions`.

ACC core runs this as `hub_aqua.py <hook> [flags] --json` and reads one JSON
document from stdout. The document is the answer of the ACC hook contract: the
`bindings` hook lists the agents AQuA investigates, the `panels` hook lists an
agent's panels and renders each panel (or item detail page) into ACC blocks via
`hub_aqua_panels`, and the `actions` hook lists and runs the five write/check
operations for an attached agent.

Wiring::

    ACC core: agents-cli hub bindings / panels / actions
        │ hub_aqua.py
        ▼
    hub_aqua.main
        │
        └──► build_bindings / build_panels / list_actions / run_action
                 │
                 ├──► resolve_engine
                 │        ├──► local engine URL
                 │        ├──► build_engine_from_resource
                 │        └──► resolve_engine_from_catalog
                 │
                 ├──► Transport.fetch_route / fetch_routes
                 │        │ POST route
                 │        ▼
                 │    AQuA engine command routes
                 │
                 └──► hub_aqua_panels.build_panel_list / build_*_panel /
                      build_panel_body / build_choice_labels / is_valid_key

Identity is the signed-in person: `ACC_ACCESS_TOKEN` on the ACC team instance,
the person's Application Default Credentials (through `gcloud`) on a local hub.
`ACC_ID_TOKEN` is ignored. A local agent server reached by `AGENT_ADK_BASE_URL`
needs no token. A request that carries the token goes only to
`storage.googleapis.com` (the catalog read) and to the engine's own
`<location>-aiplatform.googleapis.com` host, over an opener that refuses
redirects, so the token cannot be redirected to another host.

Two timers bound the hook, since ACC kills a read or list after 20 seconds and
an action run after 45 seconds with no reason. A socket timeout limits one
socket operation, not a whole request, so a slow or byte-at-a-time response can
outlast it; a hard watchdog in `main` therefore ends the whole process a little
before the kill, whatever a worker thread is blocked on. Each socket operation
still gets a timeout no larger than the time left, so an ordinary slow call
fails cleanly before the watchdog.

Standard library only (plus the stdlib-only modules in
`ambient_quality_shared`), so the manifest runs it under
`uv run --no-project python` with no installed environment -- a fast start that
runs on the ACC team image, which has no `uv`-installed packages, no `gcloud`
and no `google-auth`.
"""

from __future__ import annotations

import argparse
import copy
import datetime as dt
import json
import os
import re
import shutil
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from collections import Counter
from collections.abc import Mapping, Sequence
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from typing import Any, NamedTuple

# The shared modules are standard library only, so importing them keeps this
# hook in step with the agent and mock server with no third-party dependency.
_EXTENSION_DIR = str(Path(__file__).resolve().parent)
if _EXTENSION_DIR not in sys.path:
    sys.path.insert(0, _EXTENSION_DIR)
_SRC_DIR = str(Path(__file__).resolve().parent.parent / "src")
if _SRC_DIR not in sys.path:
    sys.path.insert(0, _SRC_DIR)

import hub_aqua_panels  # noqa: E402
from ambient_quality_shared.access_checks import (  # noqa: E402
    EMPTY,
    PASSED,
    PAYLOAD_CHECK_NAME,
    PAYLOAD_LOOKUP_ERROR_PREFIX,
    SKIPPED,
)
from ambient_quality_shared.engine_resource import (  # noqa: E402
    build_command_route_base,
)
from ambient_quality_shared.models import (  # noqa: E402
    INSIGHT_STATUSES,
    INVESTIGATION_STATUSES,
    SUMMARY_INVESTIGATION_STATS_FIELDS,
    InvestigationStatus,
    compute_investigation_pass_rate,
)
from ambient_quality_shared.protocol import (  # noqa: E402
    AGENTS_ATTACH_ROUTE,
    AGENTS_LIST_ROUTE,
    CONFIG_ROUTE,
    ERROR_GOAL_TOO_LONG_PREFIX,
    ERROR_INVALID_SCHEDULE_FRAGMENT,
    ERROR_MEMORY_ID_REQUIRED,
    ERROR_NO_AGENT_ATTACHED_PREFIX,
    ERROR_NO_INSIGHT_FOUND_PREFIX,
    ERROR_NO_INVESTIGATION_FOUND_PREFIX,
    ERROR_NO_MEMORY_PREFIX,
    ERROR_REFUSING_TO_ATTACH_PREFIX,
    GOAL_GET_ROUTE,
    GOAL_MAX_BYTES,
    GOAL_SET_ROUTE,
    GOAL_VERSIONS_ROUTE,
    INSIGHTS_GET_ROUTE,
    INSIGHTS_LIST_ROUTE,
    INVESTIGATIONS_DAILY_ROUTE,
    INVESTIGATIONS_GET_ROUTE,
    INVESTIGATIONS_LIST_ROUTE,
    INVESTIGATIONS_SCHEDULE_ROUTE,
    INVESTIGATIONS_STATS_ROUTE,
    MEMORIES_DELETE_ROUTE,
    MEMORIES_LIST_ROUTE,
    SOURCE_ROUTE,
)
from ambient_quality_shared.telemetry import TelemetrySource  # noqa: E402

# The fixed name and environment of the ACC catalog record of the shared AQuA
# engine, which `agents-cli hub add` writes. The deploy and `hub add` agree on
# it, so the hook finds the record by a fixed name.
CATALOG_AGENT = "ambient-quality-agent"
CATALOG_ENVIRONMENT = "prod"
CATALOG_HOST = "storage.googleapis.com"

# Per-call socket timeout, the soft budget each call draws its timeout from, and
# the extra time the hard watchdog waits beyond the soft budget before it ends
# the process. ACC kills a read or list after 20 seconds and an action run after
# 45 seconds (uv start included), so the watchdog fires first. Override the soft
# budget for a test with `HUB_AQUA_DEADLINE_SECONDS`.
REQUEST_TIMEOUT = 15.0
TOTAL_DEADLINE = 17.0
ACTION_RUN_REQUEST_TIMEOUT = 35.0
ACTION_RUN_DEADLINE = 40.0
HARD_MARGIN = 1.0

# Upper bound on route calls in flight at once. The widest view is one
# investigation, which issues one `insights/get` for each insight it found.
MAX_PARALLEL = 16

# Upper bound on a single HTTP response body read from the engine or catalog.
MAX_RESPONSE_BYTES = 10 * 1024 * 1024

# Panel and action bounds, aligned with ACC's panel and action contracts. A cut
# is reported in `notes`.
MAX_INSIGHTS = hub_aqua_panels.MAX_ROWS
MAX_EXAMPLES = hub_aqua_panels.MAX_ROWS
MAX_DAYS = hub_aqua_panels.MAX_SPARKLINE_POINTS
MAX_METRICS = hub_aqua_panels.MAX_ROWS
MAX_MEMORIES = hub_aqua_panels.MAX_ROWS
MAX_INVESTIGATIONS = hub_aqua_panels.MAX_ROWS
MAX_NOTES = hub_aqua_panels.MAX_NOTES
MAX_TEXT = 2000
MAX_LINE = hub_aqua_panels.MAX_ITEM_TITLE
MAX_GOAL_TEXT = GOAL_MAX_BYTES
MAX_GOAL_ACTION_LENGTH = 1024
MAX_SECTION_VALUE = hub_aqua_panels.MAX_LONG_TEXT
MAX_SUBAGENT = 128
MAX_COMMAND = 240

# Days the one-insight chart covers, ending at the insight's newest occurrence
# day. No AQuA route returns the per-day counts, so they are summed from the
# pages of `insights/get`, bounded by `MAX_CHART_PAGES` to stay inside the hook
# deadline on a very active insight.
CHART_DAYS = hub_aqua_panels.CHART_DAYS
MAX_CHART_PAGES = 5

# A valid ACC trace id for the Traces page; anything else is reported as no id.
_TRACE_ID = re.compile(r"[A-Za-z0-9_-]{1,64}")

# Safe identifier pattern for fields copied into panel details (such as goal
# version). A value that does not match is left out rather than rendered.
_ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}")

# Valid GCP project ID characters for catalog lookups (dot/colon allow legacy
# domain-scoped projects; `..` is rejected separately).
_PROJECT_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9.:-]*$")

# Whitespace, quotes, and shell metacharacters forbidden in `AGENT_ADK_BASE_URL`
# because the value is surfaced in a copyable CLI attach command.
_BASE_URL_FORBIDDEN_CHARS = re.compile(r"""[\s'"`;&|$<>\\()]""")

# Human-readable names for the telemetry source the Settings page shows.
_SOURCE_LABELS = {
    TelemetrySource.BIG_QUERY: "BigQuery",
    TelemetrySource.CLOUD_LOGGING: "Cloud Logging",
    TelemetrySource.CLOUD_OPS: "Cloud Observability",
    TelemetrySource.ATIF_FILES: "ATIF files",
}

# Patterns and limits for the `actions` hook parameters.
MAX_SCHEDULE_LEN = 100
_CRON_PATTERN = (
    "[0-9A-Za-z*/,-]+ [0-9A-Za-z*/,-]+ [0-9A-Za-z*/,-]+ "
    "[0-9A-Za-z*/,-]+ [0-9A-Za-z*/,-]+"
)
_CRON_RE = re.compile(_CRON_PATTERN)

# Well-known quality actions offered for every agent AQuA investigates.
# Marked `remote: true` for this proof of concept because AQuA has no
# per-person permission check (every caller who can query the engine can write).
QUALITY_ACTIONS: tuple[dict[str, Any], ...] = (
    {
        "id": "set-goal",
        "title": "Edit goal",
        "result": "state",
        "remote": True,
        "confirm": (
            "This replaces the current goal of the agent. "
            "A goal with more than one line becomes one line."
        ),
        "icon": "edit",
        "params": [
            {
                "name": "goal",
                "label": "Goal",
                "required": True,
                "text": True,
                "max_length": MAX_GOAL_ACTION_LENGTH,
                "hint": "one line of at most 1,024 characters",
            }
        ],
    },
    {
        "id": "delete-memory",
        "title": "Delete memory",
        "result": "state",
        "remote": True,
        "destructive": True,
        "confirm": (
            "Delete this memory? AQuA does not use it in later investigations."
        ),
        "icon": "end",
        "params": [
            {
                "name": "memory_id",
                "label": "Memory",
                "required": True,
            }
        ],
    },
    {
        "id": "set-schedule",
        "title": "Edit schedule",
        "result": "state",
        "remote": True,
        "icon": "edit",
        "params": [
            {
                "name": "investigation_schedule",
                "label": "Schedule (cron)",
                "required": True,
                "text": True,
                "max_length": MAX_SCHEDULE_LEN,
                "pattern": _CRON_PATTERN,
                "placeholder": "0 12 * * *",
                "hint": "a cron expression of five fields",
            },
            {
                "name": "scheduled_trigger_enabled",
                "label": "Scheduled investigations",
                "required": True,
                "choices": ["true", "false"],
                "labels": {"true": "On", "false": "Off"},
            },
        ],
    },
    {
        "id": "check-access",
        "title": "Check access",
        "result": "state",
        "remote": True,
    },
    {
        "id": "run-investigation",
        "title": "Run investigation",
        "result": "state",
        "remote": True,
        "primary": True,
        "icon": "start",
    },
)


class _BadParamsError(Exception):
    """An invalid action id or parameter value; maps to `bad_params`."""


class HookError(Exception):
    """A failure that ends the hook: a short reason on stderr and a non-zero exit.

    Attributes:
        status: The HTTP status that caused it, or 0 when it was not an HTTP
            failure. Read to tell a catalog 404 (try the next project) from a
            real failure.
    """

    def __init__(self, message: str, status: int = 0) -> None:
        super().__init__(message)
        self.status = status


class TimeoutHookError(HookError):
    """A deadline or socket timeout while contacting the engine."""


class TransportHookError(HookError):
    """A network, redirect, or HTTP framing failure contacting the engine."""


class AmbiguousAgentError(HookError):
    """Multiple attached agents share the requested agent name."""


class Deadline:
    """The wall-clock budget for the whole hook.

    Each call asks for `compute_timeout()`, which is the smaller of the
    per-call timeout and the time left, and raises once the budget is spent.
    """

    def __init__(
        self,
        seconds: float = TOTAL_DEADLINE,
        request_timeout: float = REQUEST_TIMEOUT,
    ) -> None:
        """Start the budget.

        Args:
            seconds: How long the hook may run in total.
            request_timeout: Upper bound for a single socket operation.
        """
        self._until = time.monotonic() + seconds
        self._request_timeout = request_timeout

    def compute_timeout(self) -> float:
        """Return the timeout for the next call.

        Returns:
            The smaller of the per-call timeout and the time left.

        Raises:
            TimeoutHookError: When the budget is spent.
        """
        left = self._until - time.monotonic()
        if left <= 0:
            raise TimeoutHookError(
                "the hook ran out of time before the engine answered"
            )
        return min(self._request_timeout, left)


class Engine(NamedTuple):
    """The resolved AQuA engine: where to post routes, and how to attach to it.

    Attributes:
        route_base: The prefix a route path is appended to, so a call goes to
            `<route_base>/<route>`.
        needs_auth: Whether a request carries the person's bearer token.
        attach_command: The full `agents-cli aqua attach` command for this
            engine.
    """

    route_base: str
    needs_auth: bool
    attach_command: str


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    """A redirect handler that refuses every redirect.

    `urllib` otherwise follows a 3xx and replays the `Authorization` header to
    the new host, which would leak the person's token. Used for any request that
    carries the token.
    """

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        # Overrides the stdlib hook to refuse rather than follow a redirect.
        host = urllib.parse.urlsplit(newurl).hostname or "host"
        raise TransportHookError(f"refused a redirect to {host}")


_AUTH_OPENER = urllib.request.build_opener(_NoRedirectHandler)


# --------------------------------------------------------------------------- #
# Engine address and identity                                                  #
# --------------------------------------------------------------------------- #
def resolve_engine(
    environ: Mapping[str, str], deadline: Deadline
) -> tuple[Engine, str | None]:
    """Resolve the AQuA engine from the environment, in priority order.

    1. `AGENT_ADK_BASE_URL`: a local agent server (or the mock), routes at the
       root, no authentication.
    2. `AGENT_ENGINE_RESOURCE_ID`: an Agent Runtime engine resource.
    3. The ACC catalog record of the shared engine, read from the first home
       project that has it.

    Args:
        environ: The process environment.
        deadline: The hook's time budget.

    Returns:
        The resolved engine and, when the catalog read already resolved the
        person's token, that token, so the transport reuses it rather than
        running `gcloud` a second time; otherwise None.

    Raises:
        HookError: If no engine can be resolved, or a resource is malformed.
    """
    base_url = environ.get("AGENT_ADK_BASE_URL", "").strip()
    if base_url:
        parsed = urllib.parse.urlsplit(base_url)
        if (
            parsed.scheme not in ("http", "https")
            or not parsed.hostname
            or parsed.username is not None
            or parsed.password is not None
            or parsed.query
            or parsed.fragment
            or "?" in base_url
            or "#" in base_url
            or _BASE_URL_FORBIDDEN_CHARS.search(base_url)
            or hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(base_url)
        ):
            raise HookError(
                "AGENT_ADK_BASE_URL must be an http(s) URL without "
                "credentials, query, fragment, or shell metacharacters"
            )
        root = base_url.rstrip("/")
        engine = Engine(
            root,
            needs_auth=False,
            attach_command=f"AGENT_ADK_BASE_URL={root} agents-cli aqua attach",
        )
        return engine, None

    resource = environ.get("AGENT_ENGINE_RESOURCE_ID", "").strip()
    if resource:
        return build_engine_from_resource(resource), None

    return resolve_engine_from_catalog(environ, deadline)


def build_engine_from_resource(resource: str) -> Engine:
    """Build an Agent Runtime engine from its resource name.

    The engine's command routes are custom container routes under
    `/reasoningEngines/v1/<resource>/api`, served from the regional aiplatform
    endpoint of the resource's location. The resource comes from untrusted data
    (a catalog record or an environment variable), so it is matched against a
    strict pattern and the host it yields is verified, to keep the token from
    reaching any other host.

    Args:
        resource: An engine resource, `projects/P/locations/L/reasoningEngines/ID`.

    Returns:
        The resolved engine, needing the person's token.

    Raises:
        HookError: If `resource` is not a full engine resource name, or does not
            yield the expected aiplatform host.
    """
    try:
        normalized, route_base = build_command_route_base(resource)
    except ValueError as error:
        raise HookError(str(error)) from error
    return Engine(
        route_base,
        needs_auth=True,
        attach_command=f"agents-cli aqua attach --aqua-resource {normalized}",
    )


def resolve_engine_from_catalog(
    environ: Mapping[str, str], deadline: Deadline
) -> tuple[Engine, str]:
    """Resolve the engine from the ACC catalog record in a home project.

    The record lives at
    `gs://<project>-agents-cli/registry/<agent>~<env>.json`; its `resource`
    field is the engine resource name. The home projects are searched in order,
    and the first record found wins.

    Args:
        environ: The process environment.
        deadline: The hook's time budget.

    Returns:
        The resolved engine and the token used to read the catalog, so the
        transport reuses it rather than running `gcloud` again.

    Raises:
        HookError: If no home project is configured, or none holds the record.
    """
    projects = resolve_home_projects(environ)
    if not projects:
        raise HookError(
            "no AQuA engine configured: set AGENT_ADK_BASE_URL (local server), "
            "AGENT_ENGINE_RESOURCE_ID (deployment), or a home project "
            "(ACC_HOME_PROJECTS, ACC_PROJECTS, GOOGLE_CLOUD_PROJECT or hub.yaml) "
            f"holding the catalog record of {CATALOG_AGENT}"
        )
    token = resolve_token(environ, deadline)
    reasons: list[str] = []
    for project in projects:
        try:
            resource = fetch_catalog_resource(project, token, deadline)
        except TimeoutHookError:
            raise
        except HookError as error:
            if error.status != 404:
                reasons.append(f"{project}: {error}")
            continue
        if resource:
            return build_engine_from_resource(resource), token
    detail = f" ({'; '.join(reasons)})" if reasons else ""
    raise HookError(
        f"no catalog record for {CATALOG_AGENT}~{CATALOG_ENVIRONMENT} in "
        f"{', '.join(projects)}{detail}"
    )


def resolve_home_projects(environ: Mapping[str, str]) -> list[str]:
    """Resolve the home projects whose catalog the hook reads, in order.

    `ACC_HOME_PROJECTS`, then `ACC_PROJECTS` (the team instance's home projects,
    set by `agents-cli hub deploy --projects`), then `GOOGLE_CLOUD_PROJECT`,
    then the `projects:` of the user `hub.yaml` (a local hub), de-duplicated.

    Args:
        environ: The process environment.

    Returns:
        The home project ids, in search order.
    """
    found: list[str] = []
    for source in ("ACC_HOME_PROJECTS", "ACC_PROJECTS"):
        found.extend(
            project
            for project in re.split(r"[,\s]+", environ.get(source, ""))
            if project
        )
    if env_project := environ.get("GOOGLE_CLOUD_PROJECT", "").strip():
        found.append(env_project)
    found.extend(load_hub_yaml_projects(environ))
    return [
        project
        for project in dict.fromkeys(found)
        if _PROJECT_ID_RE.fullmatch(project)
        and ".." not in project
        and not hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(project)
    ]


def load_hub_yaml_projects(environ: Mapping[str, str]) -> list[str]:
    """Read the top-level `projects:` list from the user `hub.yaml`.

    Parsed by hand with the standard library, since the team image installs no
    YAML package. Supports a block list and a one-line `[a, b]` flow list.

    Args:
        environ: The process environment, read for the config home.

    Returns:
        The configured project ids, or an empty list when none are set.
    """
    xdg = environ.get("XDG_CONFIG_HOME", "").strip()
    home = environ.get("HOME", "").strip()
    if xdg and Path(xdg).is_absolute():
        config_home = Path(xdg)
    elif home and Path(home).is_absolute():
        config_home = Path(home) / ".config"
    else:
        return []
    hub_yaml = config_home / "agents-cli" / "hub.yaml"
    try:
        raw = hub_yaml.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return []
    projects: list[str] = []
    in_projects = False
    for line in raw.splitlines():
        stripped = line.split("#", 1)[0].rstrip()
        if not stripped:
            continue
        if in_projects and stripped.lstrip().startswith("- "):
            if value := stripped.lstrip()[2:].strip().strip("'\""):
                projects.append(value)
            continue
        if not line[:1].isspace():
            in_projects = False
            if stripped.startswith("projects:"):
                rest = stripped.split(":", 1)[1].strip()
                if rest.startswith("[") and rest.endswith("]"):
                    projects.extend(
                        value
                        for item in rest[1:-1].split(",")
                        if (value := item.strip().strip("'\""))
                    )
                else:
                    in_projects = True
    return projects


def _validate_access_token(token: str) -> str:
    """Validate that a bearer token uses printable non-whitespace ASCII only.

    Args:
        token: Stripped bearer access token.

    Returns:
        The validated token.

    Raises:
        HookError: If the token contains whitespace, control characters, or
            non-ASCII characters.
    """
    if not all(0x21 <= ord(ch) <= 0x7E for ch in token):
        raise HookError("invalid access token")
    return token


def resolve_token(
    environ: Mapping[str, str], deadline: Deadline | None = None
) -> str:
    """Resolve the signed-in person's access token for Google API reads.

    `ACC_ACCESS_TOKEN` on the ACC team instance; otherwise the person's
    Application Default Credentials through `gcloud` on a local hub.

    Args:
        environ: The process environment.
        deadline: The hook's time budget, for the `gcloud` call.

    Returns:
        A bearer access token.

    Raises:
        HookError: If no token is available or the token is malformed.
        TimeoutHookError: If the `gcloud` token lookup times out.
    """
    if token := environ.get("ACC_ACCESS_TOKEN", "").strip():
        return _validate_access_token(token)
    if environ.get("ACC_HOST") == "remote":
        raise HookError(
            "the ACC team instance passed no sign-in token (ACC_ACCESS_TOKEN); "
            "sign in again"
        )
    gcloud = shutil.which("gcloud")
    if gcloud is None:
        raise HookError(
            "no Google sign-in: gcloud is not on PATH; run "
            "`gcloud auth application-default login`"
        )
    timeout = deadline.compute_timeout() if deadline else REQUEST_TIMEOUT
    try:
        done = subprocess.run(  # noqa: S603 - fixed argument list, no shell
            [gcloud, "auth", "application-default", "print-access-token"],
            capture_output=True,
            text=True,
            timeout=timeout,
            stdin=subprocess.DEVNULL,
            check=False,
        )
    except subprocess.TimeoutExpired as error:
        raise TimeoutHookError(
            "timed out running gcloud for a token"
        ) from error
    except OSError as error:
        raise TransportHookError(
            f"could not run gcloud for a token: {error}"
        ) from error
    token = (done.stdout or "").strip()
    if done.returncode != 0 or not token:
        raise HookError(
            "no Google sign-in: run `gcloud auth application-default login`"
        )
    return _validate_access_token(token)


def fetch_catalog_resource(
    project: str, token: str, deadline: Deadline
) -> str | None:
    """Read the engine resource from a project's ACC catalog record.

    Args:
        project: The home project whose bucket holds the record.
        token: The person's access token.
        deadline: The hook's time budget.

    Returns:
        The engine resource name, or None when the record names none.

    Raises:
        HookError: If the read fails; status 404 means the project has no record.
    """
    bucket = f"{project}-agents-cli"
    name = f"registry/{CATALOG_AGENT}~{CATALOG_ENVIRONMENT}.json"
    url = (
        f"https://{CATALOG_HOST}/storage/v1/b/"
        f"{urllib.parse.quote(bucket, safe='')}/o/"
        f"{urllib.parse.quote(name, safe='')}?alt=media"
    )
    record = fetch_json(
        "GET", url, token=token, timeout=deadline.compute_timeout()
    )
    resource = record.get("resource")
    return str(resource) if resource else None


# --------------------------------------------------------------------------- #
# HTTP transport                                                               #
# --------------------------------------------------------------------------- #
def fetch_json(
    method: str,
    url: str,
    body: Mapping[str, Any] | None = None,
    token: str | None = None,
    timeout: float = REQUEST_TIMEOUT,
) -> dict[str, Any]:
    """Send one JSON request and return the decoded object.

    A request that carries a token uses an opener that refuses redirects, so the
    token is never replayed to another host. An answer that is an AQuA error
    envelope -- an `error` field with no investigation status -- is raised as a
    failure here, so an empty-looking success is never printed.

    Args:
        method: HTTP method.
        url: Absolute request URL.
        body: JSON request body, or None for no body.
        token: Bearer token to send, or None for an unauthenticated request.
        timeout: Socket timeout in seconds.

    Returns:
        The decoded JSON object.

    Raises:
        TimeoutHookError: On a socket or request timeout.
        TransportHookError: On a network, redirect, header, or size-limit error.
        HookError: On an HTTP error, a non-object answer, or an AQuA error
            envelope.
    """
    data = json.dumps(body).encode() if body is not None else None
    headers = {}
    if data is not None:
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = f"Bearer {token}"
    request = urllib.request.Request(  # noqa: S310 - https URLs built here
        url, data=data, method=method, headers=headers
    )
    # A token-bearing request refuses redirects, so the token stays on its host.
    opener = _AUTH_OPENER.open if token else urllib.request.urlopen
    host = urllib.parse.urlsplit(url).hostname or "host"
    try:
        with opener(request, timeout=timeout) as response:
            raw = response.read(MAX_RESPONSE_BYTES + 1)
    except urllib.error.HTTPError as error:
        raise HookError(format_http_error(error), status=error.code) from error
    except TimeoutError as error:
        raise TimeoutHookError(
            hub_aqua_panels.format_text(
                f"timed out contacting {host}", MAX_LINE
            )
        ) from error
    except urllib.error.URLError as error:
        if isinstance(error.reason, TimeoutError):
            raise TimeoutHookError(
                hub_aqua_panels.format_text(
                    f"timed out contacting {host}", MAX_LINE
                )
            ) from error
        raise TransportHookError(
            hub_aqua_panels.format_text(
                f"could not reach {host}: {error.reason}", MAX_LINE
            )
        ) from error
    except OSError as error:
        raise TransportHookError(
            hub_aqua_panels.format_text(
                f"could not reach {host}: {error}", MAX_LINE
            )
        ) from error
    except ValueError as error:
        raise TransportHookError(
            "invalid HTTP request or response header"
        ) from error
    if len(raw) > MAX_RESPONSE_BYTES:
        raise TransportHookError("response exceeded size limit")
    try:
        answer = json.loads(raw or b"{}")
    except ValueError as error:
        raise HookError(
            "the engine answered something that is not JSON"
        ) from error
    if not isinstance(answer, dict):
        raise HookError(
            "the engine answered something that is not a JSON object"
        )
    # An error envelope reports a route failure as HTTP 200; a failed
    # investigation record also carries `error` but keeps its status.
    reason = answer.get("error")
    if reason and answer.get("status") not in INVESTIGATION_STATUSES:
        raise HookError(hub_aqua_panels.format_text(reason, MAX_LINE))
    return answer


def format_http_error(error: urllib.error.HTTPError) -> str:
    """Render an HTTP error with the API's own message when it has one.

    Args:
        error: The raised HTTP error.

    Returns:
        A short one-line reason with forbidden characters stripped.
    """
    try:
        doc = json.loads(error.read(MAX_RESPONSE_BYTES) or b"{}")
        err = doc.get("error")
        if isinstance(err, dict):
            message = str(err.get("message") or "")
        else:
            message = str(doc.get("detail") or "")
    except (OSError, ValueError, AttributeError):
        message = ""
    raw = f"HTTP {error.code}" + (f": {message[:200]}" if message else "")
    return hub_aqua_panels.format_text(raw, MAX_LINE)


class Transport:
    """Posts command routes to the resolved engine as the signed-in person.

    The token is resolved once, lazily, and reused for every call, including the
    parallel ones, so a sign-in failure is reported before any request runs.
    Every call draws its timeout from the shared deadline.
    """

    def __init__(
        self,
        engine: Engine,
        environ: Mapping[str, str],
        deadline: Deadline,
        token: str | None = None,
    ) -> None:
        """Initialize the transport.

        Args:
            engine: The resolved engine to post to.
            environ: The process environment, read for the token.
            deadline: The hook's time budget.
            token: A token already resolved while resolving the engine (the
                catalog read), reused so `gcloud` is not run twice.
        """
        self._engine = engine
        self._environ = environ
        self._deadline = deadline
        self._token: str | None = token

    def _resolve_token(self) -> str | None:
        """Resolve and cache the bearer token, or None when none is needed.

        Returns:
            The token, or None for an unauthenticated engine.

        Raises:
            HookError: If resolving the bearer token fails.
        """
        if not self._engine.needs_auth:
            return None
        if self._token is None:
            self._token = resolve_token(self._environ, self._deadline)
        return self._token

    def fetch_route(
        self, route: str, body: Mapping[str, Any]
    ) -> dict[str, Any]:
        """Post one command route and return its answer.

        Args:
            route: The route path, such as `insights/list`.
            body: The request body.

        Returns:
            The decoded JSON answer.

        Raises:
            HookError: If the request fails.
        """
        return self.fetch_routes([("result", route, body)])["result"]

    def fetch_routes(
        self, calls: Sequence[tuple[str, str, Mapping[str, Any]]]
    ) -> dict[str, dict[str, Any]]:
        """Post independent command routes in parallel, keyed by name.

        Args:
            calls: Tuples of `(key, route, body)`; the answer of each is
                returned under its key.

        Returns:
            A mapping of each key to its route's answer.

        Raises:
            HookError: If any request fails.
        """
        token = self._resolve_token()
        base = self._engine.route_base

        def fetch(call: tuple[str, str, Mapping[str, Any]]) -> dict[str, Any]:
            """Execute one route call against the resolved engine.

            Args:
                call: Tuple of `(key, route, body)`.

            Returns:
                The decoded JSON answer.

            Raises:
                HookError: If the request or deadline fails.
            """
            _, route, body = call
            return fetch_json(
                "POST",
                f"{base}/{route}",
                body,
                token=token,
                timeout=self._deadline.compute_timeout(),
            )

        workers = min(MAX_PARALLEL, len(calls)) or 1
        pool = ThreadPoolExecutor(max_workers=workers)
        try:
            futures = [pool.submit(fetch, call) for call in calls]
            answers = [future.result() for future in futures]
        finally:
            pool.shutdown(wait=True, cancel_futures=True)
        return {
            call[0]: answer for call, answer in zip(calls, answers, strict=True)
        }


# --------------------------------------------------------------------------- #
# Small value helpers                                                          #
# --------------------------------------------------------------------------- #
def format_utc(value: Any) -> str | None:
    """Format a timestamp as `YYYY-MM-DDTHH:MM:SSZ` in UTC.

    Args:
        value: An ISO 8601 timestamp, or a falsy value.

    Returns:
        The UTC timestamp, or None when `value` is empty or unparsable.
    """
    if not value:
        return None
    try:
        parsed = dt.datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=dt.UTC)
    stamp = parsed.astimezone(dt.UTC).replace(microsecond=0)
    return stamp.strftime("%Y-%m-%dT%H:%M:%SZ")


def format_text(value: Any, limit: int = MAX_TEXT) -> str:
    """Render a value as text clipped to a maximum length.

    Args:
        value: The value to render as text.
        limit: The maximum length.

    Returns:
        The text, cut to `limit` characters.
    """
    return str(value)[:limit]


def format_trace_id(value: Any) -> str | None:
    """Return a trace id ACC can open, or None when there is none.

    Args:
        value: A candidate trace id.

    Returns:
        The trace id, or None when it is missing or not a valid ACC id.
    """
    if value and _TRACE_ID.fullmatch(str(value)):
        return str(value)
    return None


def format_id(value: Any) -> str | None:
    """Return an id that fits `_ID`, or None otherwise.

    Args:
        value: A candidate id.

    Returns:
        The id as a string, or None when it is missing, not a string, or does
        not match `_ID`, so the caller can omit the field.
    """
    if isinstance(value, str) and _ID.fullmatch(value):
        return value
    return None


def append_note(notes: list[str], message: str) -> None:
    """Add a note, honoring the ACC panel contract limit of five.

    Args:
        notes: The accumulating notes list.
        message: The note to add.
    """
    if len(notes) < MAX_NOTES:
        notes.append(message)


# --------------------------------------------------------------------------- #
# Record shaping                                                               #
# --------------------------------------------------------------------------- #
def format_insight(
    row: Mapping[str, Any], agent_name: str | None = None
) -> dict[str, Any]:
    """Shape one AQuA insight for `hub_aqua_panels`.

    `subagent` is the AQuA `agent_id` of the failing sub-agent, null when that
    is the observed agent itself -- which is the agent's key or its name, since a
    deployment key is `<project>__<agent name>` and the id may be either.
    Optional time and id fields are included only when present.

    Args:
        row: An AQuA insight record.
        agent_name: The observed agent's name, treated as "the agent itself".

    Returns:
        The shaped insight dictionary.
    """
    subagent = row.get("agent_id") or None
    if subagent is not None and subagent in {
        row.get("observed_agent_key"),
        agent_name,
    }:
        subagent = None
    share = row.get("estimated_share")
    return {
        "insight_id": row["insight_id"],
        "title": format_text(row.get("label") or "", MAX_LINE)
        or "(untitled insight)",
        "status": row["status"],
        "subagent": None
        if subagent is None
        else format_text(subagent, MAX_SUBAGENT),
        "trajectory_count": int(row.get("trajectory_count") or 0),
        "estimated_share": None if share is None else round(float(share), 4),
        **{
            field: stamp
            for field in ("created_at", "updated_at")
            if (stamp := format_utc(row.get(field)))
        },
        **(
            {"last_investigation_id": row["last_investigation_id"]}
            if row.get("last_investigation_id")
            else {}
        ),
    }


def format_investigation(investigation: Mapping[str, Any]) -> dict[str, Any]:
    """Shape one AQuA investigation row for `hub_aqua_panels`.

    `duration_seconds` is the AQuA `elapsed_seconds`. `progress` is carried only
    for a running investigation.

    Args:
        investigation: An AQuA investigation record.

    Returns:
        The shaped investigation row.
    """
    counters = investigation.get("counters") or {}
    elapsed = investigation.get("elapsed_seconds")
    row: dict[str, Any] = {
        "investigation_id": investigation["investigation_id"],
        "status": investigation["status"],
        "trigger_type": investigation["trigger_type"],
        "created_at": format_utc(investigation.get("created_at")),
        "duration_seconds": None if elapsed is None else round(elapsed),
        "trajectories_evaluated": int(
            counters.get("trajectories_evaluated") or 0
        ),
        "pass_rate": compute_investigation_pass_rate(investigation, ndigits=3),
        "insights_created": int(counters.get("insights_created") or 0),
    }
    progress = investigation.get("progress")
    if progress and investigation.get("status") == InvestigationStatus.RUNNING:
        row["progress"] = {
            "stage": format_text(
                progress.get("stage") or "In progress", MAX_LINE
            ),
            "evaluated": int(progress.get("evaluated") or 0),
            "total": int(progress.get("total") or 0),
        }
    return row


def format_investigation_detail(
    investigation: Mapping[str, Any],
) -> dict[str, Any]:
    """Shape one investigation with the fields only its own page shows.

    Args:
        investigation: An AQuA investigation record.

    Returns:
        The shaped investigation row, plus its window, budget, error, and scan
        counts.
    """
    counters = investigation.get("counters") or {}
    row = format_investigation(investigation)
    for field in ("window_start", "window_end"):
        if stamp := format_utc(investigation.get(field)):
            row[field] = stamp
    if investigation.get("budget_per_metric") is not None:
        row["budget_per_metric"] = int(investigation["budget_per_metric"])
    for field in ("trajectories_scanned", "trajectories_eval_failed"):
        if field in counters:
            row[field] = int(counters.get(field) or 0)
    if investigation.get("error"):
        row["error"] = str(investigation["error"])
    return row


def format_schedule(agent: Mapping[str, Any]) -> dict[str, Any]:
    """Shape an agent's schedule for `hub_aqua_panels`.

    Args:
        agent: An agent record from `agents/list`.

    Returns:
        The shaped schedule dictionary.
    """
    schedule = {
        "scheduled_trigger_enabled": bool(
            agent.get("scheduled_trigger_enabled")
        ),
        "investigation_schedule": agent.get("investigation_schedule")
        or "unknown",
    }
    if "update_trigger_enabled" in agent:
        schedule["update_trigger_enabled"] = bool(
            agent.get("update_trigger_enabled")
        )
    return schedule


def resolve_agent_attachment(
    agents: Sequence[Mapping[str, Any]],
    agent_name: str,
    *,
    target: str = "",
    fleet: str = "",
) -> Mapping[str, Any] | None:
    """Resolve one attached agent record by name, disambiguating collisions.

    Args:
        agents: Attached agent records from `agents/list`.
        agent_name: Requested ACC agent name.
        target: Optional ACC `--target` selector matching `observed_engine_id`
            or `agent_key`.
        fleet: Optional ACC `--fleet` selector matching `observed_project_id`.

    Returns:
        The matching agent record, or None when no attached agent matches.

    Raises:
        AmbiguousAgentError: When multiple attached agents share `agent_name`
            even after applying `target` and `fleet`.
    """
    matches = [a for a in agents if a.get("agent_name") == agent_name]
    if not matches:
        return None
    if len(matches) == 1:
        return matches[0]
    filtered = matches
    if target:
        filtered = [
            a
            for a in filtered
            if target in (a.get("observed_engine_id"), a.get("agent_key"))
        ]
    if fleet:
        filtered = [
            a for a in filtered if a.get("observed_project_id") == fleet
        ]
    if not filtered:
        return None
    if len(filtered) > 1:
        raise AmbiguousAgentError(
            "Multiple agents share this name; select a specific target or "
            "project."
        )
    return filtered[0]


def extract_valid_memories(
    memories: Sequence[Mapping[str, Any]],
) -> list[Mapping[str, Any]]:
    """Filter and deduplicate memories with valid ACC keys, preserving order.

    Args:
        memories: Raw memory records from `documents/memories/list`.

    Returns:
        Deduplicated memory records whose `id` satisfies
        `hub_aqua_panels.is_valid_key`.
    """
    valid: list[Mapping[str, Any]] = []
    seen_ids: set[str] = set()
    for memory in memories:
        memory_id = memory.get("id")
        if (
            isinstance(memory_id, str)
            and hub_aqua_panels.is_valid_key(memory_id)
            and memory_id not in seen_ids
        ):
            seen_ids.add(memory_id)
            valid.append(memory)
    return valid


# --------------------------------------------------------------------------- #
# bindings hook                                                                #
# --------------------------------------------------------------------------- #
def build_bindings(
    environ: Mapping[str, str], deadline: Deadline
) -> dict[str, Any]:
    """Build the `extension-bindings/v1` answer: the agents AQuA investigates.

    Args:
        environ: The process environment.
        deadline: The hook's time budget.

    Returns:
        The bindings document.

    Raises:
        HookError: If the engine cannot be resolved or read.
    """
    engine, token = resolve_engine(environ, deadline)
    transport = Transport(engine, environ, deadline, token=token)
    agents = transport.fetch_route(AGENTS_LIST_ROUTE, {}).get("agents") or []
    bindings: list[dict[str, str]] = []
    seen_names: set[str] = set()
    for agent in agents:
        name = agent.get("agent_name")
        if (
            isinstance(name, str)
            and hub_aqua_panels.is_valid_key(name)
            and name not in seen_names
        ):
            seen_names.add(name)
            bindings.append({"agent": name, "summary": "Investigated by AQuA"})
    bind: dict[str, Any] = {
        "title": "Attach an agent",
        "ready": "Ready to attach",
        "bound": "Attached agents",
    }
    notes: list[str] = []
    command = engine.attach_command
    if len(command) <= MAX_COMMAND:
        bind["command"] = command
    else:
        append_note(notes, "The attach command is too long for ACC to show.")
    return {
        "schema": "extension-bindings/v1",
        "extension": "aqua",
        "applies_to": "binds",
        "bindings": bindings,
        "bind": bind,
        "notes": notes,
    }


# --------------------------------------------------------------------------- #
# panels hook                                                                  #
# --------------------------------------------------------------------------- #
def build_panels(
    options: argparse.Namespace,
    environ: Mapping[str, str],
    deadline: Deadline,
) -> list[dict[str, Any]] | dict[str, Any]:
    """List an agent's panels or build one panel (or item) body.

    Args:
        options: The parsed command line (`agent`, `panel`, `item`, `scope`).
        environ: The process environment.
        deadline: The hook's time budget.

    Returns:
        A list of panel entries when `--panel` is omitted, a panel body when
        `--panel` is given, or `{}`/`[]` when the agent, panel, or item is not
        owned by AQuA.

    Raises:
        HookError: If the engine cannot be resolved or read.
    """
    if options.scope == "extension":
        return {} if options.panel else []
    if options.panel and options.panel not in hub_aqua_panels.PANEL_IDS:
        return {}
    if options.panel == "quality-settings" and options.item:
        return {}
    if options.item and not hub_aqua_panels.is_valid_key(options.item):
        return {}

    engine, token = resolve_engine(environ, deadline)
    transport = Transport(engine, environ, deadline, token=token)
    agents = transport.fetch_route(AGENTS_LIST_ROUTE, {}).get("agents") or []
    agent = resolve_agent_attachment(
        agents,
        options.agent,
        target=getattr(options, "target", "") or "",
        fleet=getattr(options, "fleet", "") or "",
    )
    if agent is None:
        return {} if options.panel else []
    if not options.panel:
        return hub_aqua_panels.build_panel_list()

    key = {"agent_key": agent["agent_key"]}
    if options.panel == "insights":
        if options.item:
            try:
                data = build_insight_detail(
                    transport, key, options.item, agent.get("agent_name")
                )
            except HookError as error:
                if error.status == 404 or str(error).startswith(
                    ERROR_NO_INSIGHT_FOUND_PREFIX
                ):
                    return {}
                raise
            title, blocks, notes = hub_aqua_panels.build_insight_item_panel(
                options.agent, data
            )
            return hub_aqua_panels.build_panel_body(
                "insights", title, blocks, notes, is_item=True
            )
        data = build_insights_view(transport, agent)
        blocks, notes = hub_aqua_panels.build_insights_panel(
            options.agent, data
        )
        return hub_aqua_panels.build_panel_body(
            "insights", "Insights", blocks, notes
        )

    if options.panel == "investigations":
        if options.item:
            try:
                data = build_investigation_detail(
                    transport, key, options.item, agent.get("agent_name")
                )
            except HookError as error:
                if error.status == 404 or str(error).startswith(
                    ERROR_NO_INVESTIGATION_FOUND_PREFIX
                ):
                    return {}
                raise
            title, blocks, notes = (
                hub_aqua_panels.build_investigation_item_panel(
                    options.agent, data
                )
            )
            return hub_aqua_panels.build_panel_body(
                "investigations", title, blocks, notes, is_item=True
            )
        data = build_investigations_view(transport, agent)
        blocks, notes = hub_aqua_panels.build_investigations_panel(
            options.agent, data
        )
        return hub_aqua_panels.build_panel_body(
            "investigations", "Investigations", blocks, notes
        )

    data = build_settings_view(transport, agent)
    blocks, notes = hub_aqua_panels.build_settings_panel(data)
    return hub_aqua_panels.build_panel_body(
        "quality-settings", "Settings", blocks, notes
    )


def build_insights_view(
    transport: Transport, agent: Mapping[str, Any]
) -> dict[str, Any]:
    """Build the Insights view data for an agent.

    Args:
        transport: The engine transport.
        agent: The resolved agent record.

    Returns:
        The insights-list view dictionary.
    """
    key = {"agent_key": agent["agent_key"]}
    calls = [
        (
            status,
            INSIGHTS_LIST_ROUTE,
            {
                **key,
                "status": status,
                "page_size": MAX_INSIGHTS,
                "order_by": "impact",
            },
        )
        for status in INSIGHT_STATUSES
    ]
    answers = transport.fetch_routes(calls)
    combined: list[dict[str, Any]] = []
    counts: dict[str, int] = {}
    seen_ids: set[str] = set()
    agent_name = agent.get("agent_name")
    for status in INSIGHT_STATUSES:
        raw_rows = answers[status].get("insights") or []
        matching_for_status: list[dict[str, Any]] = []
        for row in raw_rows:
            if row.get("status") != status:
                continue
            insight_id = row["insight_id"]
            if insight_id in seen_ids:
                continue
            seen_ids.add(insight_id)
            matching_for_status.append(format_insight(row, agent_name))
        dropped = len(raw_rows) - len(matching_for_status)
        raw_total = int(answers[status].get("total") or 0)
        counts[status] = max(raw_total - dropped, len(matching_for_status))
        combined.extend(matching_for_status)
    insights = combined[:MAX_INSIGHTS]
    total = max(sum(counts.values()), len(combined))
    notes: list[str] = []
    if total > len(insights):
        append_note(
            notes, f"Showing the first {len(insights)} of {total} insights."
        )
    document: dict[str, Any] = {
        "counts": counts,
        "insights": insights,
    }
    if notes:
        document["notes"] = notes
    return document


def build_insight_detail(
    transport: Transport,
    key: Mapping[str, Any],
    insight_id: str,
    agent_name: str | None,
) -> dict[str, Any]:
    """Build the one-insight answer: the insight, its daily chart and examples.

    Args:
        transport: The engine transport.
        key: The agent selector.
        insight_id: The insight to read.
        agent_name: The observed agent's name, for `subagent` attribution.

    Returns:
        The insight-detail answer.
    """
    first = transport.fetch_route(
        INSIGHTS_GET_ROUTE, {**key, "insight_id": insight_id}
    )
    notes: list[str] = []
    days = build_daily_chart(transport, key, insight_id, first, notes)
    examples = build_examples(first, notes)
    document: dict[str, Any] = {
        "insight": format_insight(first["insight"], agent_name),
        "days": days,
        "examples": examples,
    }
    if notes:
        document["notes"] = notes
    return document


def parse_occurrence_day(occurrence: Mapping[str, Any]) -> str | None:
    """Extract a valid `YYYY-MM-DD` date from an occurrence's `created_at`.

    Args:
        occurrence: An occurrence record from `insights/get`.

    Returns:
        The ISO date string `YYYY-MM-DD`, or None when missing or unparsable.
    """
    raw = occurrence.get("created_at")
    if not isinstance(raw, str) or len(raw) < 10:
        return None
    day = raw[:10]
    try:
        parsed = dt.date.fromisoformat(day)
    except (ValueError, TypeError):
        return None
    return day if parsed.isoformat() == day else None


def build_daily_chart(
    transport: Transport,
    key: Mapping[str, Any],
    insight_id: str,
    first_page: Mapping[str, Any],
    notes: list[str],
) -> list[dict[str, Any]]:
    """Sum an insight's trajectory counts per day over the chart window.

    The window is the last `CHART_DAYS` days ending at the newest occurrence
    day. No AQuA route returns this, so the occurrences are paged (counts only)
    back until a page falls before the window, or `MAX_CHART_PAGES` pages have
    been read, so one very active insight cannot exhaust the hook's time.

    Args:
        transport: The engine transport.
        key: The agent selector.
        insight_id: The insight being charted.
        first_page: The first `insights/get` page, already fetched.
        notes: The accumulating notes list.

    Returns:
        One `{day, trajectory_count}` per day in the window, oldest first.
    """
    occurrences = first_page.get("occurrences") or []
    first_days = [
        occ_day
        for o in occurrences
        if (occ_day := parse_occurrence_day(o)) is not None
    ]
    if not first_days:
        return []
    latest = max(first_days)
    start_day = (
        dt.date.fromisoformat(latest) - dt.timedelta(days=CHART_DAYS - 1)
    ).isoformat()
    pages = [first_page]
    page = first_page
    oldest_day: str | None = min(first_days)
    while (
        len(pages) < MAX_CHART_PAGES
        and page.get("next_page_token")
        and oldest_day is not None
        and oldest_day >= start_day
    ):
        page = transport.fetch_route(
            INSIGHTS_GET_ROUTE,
            {
                **key,
                "insight_id": insight_id,
                "page_token": page["next_page_token"],
                "include_traces": False,
                "include_edits": False,
            },
        )
        pages.append(page)
        page_days = [
            occ_day
            for o in (page.get("occurrences") or [])
            if (occ_day := parse_occurrence_day(o)) is not None
        ]
        oldest_day = min(page_days) if page_days else None
    if (
        len(pages) == MAX_CHART_PAGES
        and page.get("next_page_token")
        and oldest_day is not None
        and oldest_day >= start_day
    ):
        append_note(notes, "The chart may omit the oldest of very many days.")
    by_day: Counter[str] = Counter()
    for page in pages:
        for occurrence in page.get("occurrences") or []:
            parsed_day = parse_occurrence_day(occurrence)
            if parsed_day is not None:
                by_day[parsed_day] += int(
                    occurrence.get("trajectory_count") or 0
                )
    return [
        {"day": chart_day, "trajectory_count": count}
        for chart_day, count in sorted(by_day.items())
        if chart_day >= start_day
    ]


def build_examples(
    first_page: Mapping[str, Any], notes: list[str]
) -> list[dict[str, Any]]:
    """Collect the example trajectories of one insight's first page.

    Each example carries the expected and actual behavior and, where AQuA has
    one, the trace id that opens it on the ACC Traces page.

    Args:
        first_page: The first `insights/get` page.
        notes: The accumulating notes list.

    Returns:
        Up to `MAX_EXAMPLES` example trajectories.
    """
    occurrences = first_page.get("occurrences") or []
    trace_of: dict[str, Any] = {}
    for occurrence in occurrences:
        for trajectory in occurrence.get("investigation_trajectories") or []:
            trace_of.setdefault(
                trajectory["trajectory_id"],
                (trajectory.get("source_trace_ids") or [None])[0],
            )
    # The same finding of one trajectory comes back from every occurrence it
    # appears in. Keep each (trajectory_id, expected, actual) once, in its first
    # position, so the limit and its note count distinct findings; two different
    # findings of one trajectory stay as two rows.
    examples: list[dict[str, Any]] = []
    seen: set[tuple[str, str, str]] = set()
    for occurrence in occurrences:
        for example in occurrence.get("examples") or []:
            finding = example.get("finding") or {}
            trajectory_id = example["trajectory_id"]
            expected = format_text(finding.get("expected_behavior", ""))
            actual = format_text(finding.get("actual_behavior", ""))
            key = (trajectory_id, expected, actual)
            if key in seen:
                continue
            seen.add(key)
            examples.append(
                {
                    "trajectory_id": trajectory_id,
                    "trace_id": format_trace_id(trace_of.get(trajectory_id)),
                    "expected_behavior": expected,
                    "actual_behavior": actual,
                }
            )
    if len(examples) > MAX_EXAMPLES:
        append_note(
            notes,
            f"Showing {MAX_EXAMPLES} of {len(examples)} example trajectories.",
        )
    return examples[:MAX_EXAMPLES]


def build_investigations_view(
    transport: Transport, agent: Mapping[str, Any]
) -> dict[str, Any]:
    """Build the Investigations view data for an agent.

    Args:
        transport: The engine transport.
        agent: The resolved agent record.

    Returns:
        The investigations-list view dictionary.
    """
    key = {"agent_key": agent["agent_key"]}
    window = {**key, "window_start": "", "window_end": ""}
    answers = transport.fetch_routes(
        [
            ("stats", INVESTIGATIONS_STATS_ROUTE, window),
            ("daily", INVESTIGATIONS_DAILY_ROUTE, window),
            ("list", INVESTIGATIONS_LIST_ROUTE, window),
        ]
    )
    stats = answers["stats"].get("stats") or {}
    daily = answers["daily"].get("days") or []
    rows = answers["list"].get("investigations") or []
    notes: list[str] = []
    days: list[dict[str, Any]] = []
    for day in daily:
        raw_day = day.get("day") if isinstance(day, Mapping) else None
        if not isinstance(raw_day, str):
            continue
        clean_day = hub_aqua_panels.format_text(
            raw_day, hub_aqua_panels.MAX_SHORT_TEXT
        )
        if not clean_day:
            continue
        days.append(
            {
                "day": clean_day,
                "trajectories_evaluated": int(
                    day.get("trajectories_evaluated") or 0
                ),
                "trajectories_eval_failed": int(
                    day.get("trajectories_eval_failed") or 0
                ),
            }
        )
    if len(days) > MAX_DAYS:
        append_note(notes, f"Showing the last {MAX_DAYS} days of the chart.")
        days = days[-MAX_DAYS:]
    ordered = sorted(
        rows, key=lambda r: r.get("created_at") or "", reverse=True
    )[:MAX_INVESTIGATIONS]
    # `investigations/list` returns one capped page; the full count is in stats.
    total = max(int(stats.get("investigations") or 0), len(rows))
    if total > len(ordered):
        append_note(
            notes,
            f"Showing the newest {len(ordered)} of {total} investigations.",
        )
    document: dict[str, Any] = {
        "schedule": format_schedule(agent),
        "stats": {
            field: int(stats.get(field) or 0)
            for field in SUMMARY_INVESTIGATION_STATS_FIELDS
        },
        "days": days,
        "investigations": [format_investigation(row) for row in ordered],
    }
    if notes:
        document["notes"] = notes
    return document


def build_investigation_detail(
    transport: Transport,
    key: Mapping[str, Any],
    investigation_id: str,
    agent_name: str | None,
) -> dict[str, Any]:
    """Build the one-investigation answer: the row, its metrics and its insights.

    The insights list route counts an insight over all investigations, so each
    insight needs one `insights/get` to count it in this investigation alone;
    those calls run in parallel. A failed investigation carries an `error` with
    its status, so its page opens like any other.

    Args:
        transport: The engine transport.
        key: The agent selector.
        investigation_id: The investigation to read.
        agent_name: The observed agent's name, for `subagent` attribution.

    Returns:
        The investigation-detail answer.

    Raises:
        HookError: If the investigation is unknown (an error envelope).
    """
    answers = transport.fetch_routes(
        [
            (
                "investigation",
                INVESTIGATIONS_GET_ROUTE,
                {**key, "investigation_id": investigation_id},
            ),
            (
                "insights",
                INSIGHTS_LIST_ROUTE,
                {
                    **key,
                    "investigation_id": investigation_id,
                    "page_size": MAX_INSIGHTS,
                },
            ),
        ]
    )
    investigation = answers["investigation"]
    insight_rows = answers["insights"].get("insights") or []
    total = max(int(answers["insights"].get("total") or 0), len(insight_rows))
    insight_rows = insight_rows[:MAX_INSIGHTS]
    per_insight = (
        transport.fetch_routes(
            [
                (
                    row["insight_id"],
                    INSIGHTS_GET_ROUTE,
                    {
                        **key,
                        "insight_id": row["insight_id"],
                        "investigation_id": investigation_id,
                        "include_traces": False,
                        "include_edits": False,
                    },
                )
                for row in insight_rows
            ]
        )
        if insight_rows
        else {}
    )
    counts = {
        insight_id: sum(
            int(o.get("trajectory_count") or 0)
            for o in answer.get("occurrences") or []
        )
        for insight_id, answer in per_insight.items()
    }
    insights = []
    for row in insight_rows:
        shaped = format_insight(row, agent_name)
        insights.append(
            {
                "insight_id": shaped["insight_id"],
                "title": shaped["title"],
                "status": shaped["status"],
                "subagent": shaped["subagent"],
                "trajectory_count": counts.get(row["insight_id"], 0),
            }
        )
    insights.sort(key=lambda item: -item["trajectory_count"])
    notes: list[str] = []
    if total > len(insights):
        append_note(notes, f"Showing {len(insights)} of {total} insights.")
    metrics = build_metrics(investigation, notes)
    document: dict[str, Any] = {
        "investigation": format_investigation_detail(investigation),
        "metrics": metrics,
        "insights": insights,
        "insights_total": total,
    }
    if notes:
        document["notes"] = notes
    return document


def build_metrics(
    investigation: Mapping[str, Any], notes: list[str]
) -> list[dict[str, Any]]:
    """Shape an investigation's per-metric pass/fail/error counts.

    Args:
        investigation: An AQuA investigation record.
        notes: The accumulating notes list.

    Returns:
        Up to `MAX_METRICS` metric rows.
    """
    by_name = (investigation.get("summary") or {}).get("metrics_by_name") or {}
    metrics = [
        {
            "name": name,
            "passed": int(counts.get("passed") or 0),
            "failed": int(counts.get("failed") or 0),
            "errored": int(counts.get("errored") or 0),
        }
        for name, counts in by_name.items()
    ]
    if len(metrics) > MAX_METRICS:
        append_note(notes, f"Showing {MAX_METRICS} of {len(metrics)} metrics.")
    return metrics[:MAX_METRICS]


def build_settings_view(
    transport: Transport, agent: Mapping[str, Any]
) -> dict[str, Any]:
    """Build the Settings answer: goal, schedule, memories and shown values.

    Args:
        transport: The engine transport.
        agent: The resolved agent record.

    Returns:
        The settings answer.
    """
    key = {"agent_key": agent["agent_key"]}
    answers = transport.fetch_routes(
        [
            ("goal", GOAL_GET_ROUTE, key),
            ("versions", GOAL_VERSIONS_ROUTE, key),
            ("memories", MEMORIES_LIST_ROUTE, key),
            ("config", CONFIG_ROUTE, key),
            ("source", SOURCE_ROUTE, key),
        ]
    )
    for key_name in ("goal", "versions", "memories"):
        if answers[key_name].get("available") is False:
            raise HookError("AQuA document storage is unavailable")
    versions = answers["versions"].get("versions") or []
    memories = answers["memories"].get("memories") or []
    notes: list[str] = []
    goal = answers["goal"]
    # Only `text` is required; it is empty, and `version`/`created_at` are
    # omitted, when the agent has no goal (AQuA answers both as null).
    goal_out: dict[str, Any] = {
        "text": format_text(goal.get("goal") or "", MAX_GOAL_TEXT),
    }
    # `version` is an id-typed field; drop it rather than emit a bad value.
    if goal_version := format_id(goal.get("version")):
        goal_out["version"] = goal_version
    active_created = next(
        (v.get("created_at") for v in versions if v.get("active")), None
    )
    if stamp := format_utc(active_created):
        goal_out["created_at"] = stamp
    # Only memories with a valid ACC key can be shown and deleted; deduplicate
    # while preserving order so Settings rows match `delete-memory` choices.
    valid_memories = extract_valid_memories(memories)
    total = len(valid_memories)
    memories_out: list[dict[str, Any]] = []
    for memory in valid_memories[:MAX_MEMORIES]:
        item: dict[str, Any] = {
            "id": memory["id"],
            "text": format_text(memory.get("text") or ""),
        }
        if stamp := format_utc(memory.get("created_at")):
            item["created_at"] = stamp
        memories_out.append(item)
    if total > len(memories_out):
        append_note(notes, f"Showing {len(memories_out)} of {total} memories.")
    document: dict[str, Any] = {
        "goal": goal_out,
        "schedule": format_schedule(agent),
        "memories": memories_out,
        "sections": build_sections(
            answers["config"].get("config") or {}, answers["source"]
        ),
    }
    if notes:
        document["notes"] = notes
    return document


def build_sections(
    config: Mapping[str, Any], source: Mapping[str, Any]
) -> list[dict[str, Any]]:
    """Build the shown label/value sections of the Settings page.

    Only data AQuA returns is shown: an item is left out when its value is
    absent, rather than filled with a placeholder, and a section with no items is
    dropped, since each rendered kv section must hold at least one item. An
    empty `investigation_selector_sql` stays as "None", a true statement.

    Args:
        config: The agent's configuration from the `config` route.
        source: The source snapshot summary from the `source` route.

    Returns:
        The non-empty sections, Telemetry then Deployment.
    """
    telemetry = _build_telemetry_items(config)
    deployment = _build_deployment_items(config, source)
    return [
        {"title": title, "items": items}
        for title, items in (
            ("Telemetry", telemetry),
            ("Deployment", deployment),
        )
        if items
    ]


def _build_telemetry_items(config: Mapping[str, Any]) -> list[dict[str, Any]]:
    """Build the Telemetry items AQuA has a value for.

    Args:
        config: The agent's configuration from the `config` route.

    Returns:
        The Telemetry items present in the config.
    """
    items: list[dict[str, Any]] = []
    raw_source = config.get("telemetry_ingestion_source")
    if raw_source:
        items.append(
            {
                "label": "Source",
                "value": format_text(
                    _SOURCE_LABELS.get(raw_source, raw_source),
                    MAX_SECTION_VALUE,
                ),
            }
        )
    table = ".".join(
        part
        for part in (
            config.get("observed_project_id") or config.get("project_id") or "",
            config.get("telemetry_dataset") or "",
            config.get("telemetry_table") or "",
        )
        if part
    )
    if config.get("telemetry_table"):
        items.append(
            {"label": "Table", "value": format_text(table, MAX_SECTION_VALUE)}
        )
    if location := config.get("telemetry_location"):
        items.append(
            {
                "label": "Location",
                "value": format_text(location, MAX_SECTION_VALUE),
            }
        )
    # An empty selector is reported as "None"; a missing key is left out.
    selector = config.get("investigation_selector_sql")
    if selector is not None:
        items.append(
            {
                "label": "Selector",
                "value": format_text(selector or "None", MAX_SECTION_VALUE),
            }
        )
    return items


def _build_deployment_items(
    config: Mapping[str, Any], source: Mapping[str, Any]
) -> list[dict[str, Any]]:
    """Build the Deployment items AQuA has a value for.

    Args:
        config: The agent's configuration from the `config` route.
        source: The source snapshot summary from the `source` route.

    Returns:
        The Deployment items present in the config and source.
    """
    items: list[dict[str, Any]] = []
    metrics = list(config.get("multi_turn_metrics") or []) + list(
        config.get("single_turn_metrics") or []
    )
    if metrics:
        items.append(
            {
                "label": "Metrics",
                "value": format_text(", ".join(metrics), MAX_SECTION_VALUE),
            }
        )
    if (lookback := config.get("data_lookback_window")) is not None:
        items.append({"label": "Lookback window", "value": f"{lookback} days"})
    if (cap := config.get("data_evaluation_cap")) is not None:
        items.append(
            {
                "label": "Review limit",
                "value": f"{int(cap):,} trajectories for each investigation",
            }
        )
    if sampling := config.get("data_sampling"):
        items.append({"label": "Sampling", "value": str(sampling).capitalize()})
    models = [
        f"{model} for {role}"
        for role, model in (
            ("review", (config.get("review_model") or {}).get("model")),
            ("insights", (config.get("insights_model") or {}).get("model")),
        )
        if model
    ]
    if models:
        items.append(
            {
                "label": "Models",
                "value": format_text(", ".join(models), MAX_SECTION_VALUE),
            }
        )
    if source.get("available") and source.get("revision") is not None:
        published = str(source.get("created_at") or "")[:10]
        items.append(
            {
                "label": "Source code",
                "value": format_text(
                    f"Revision {source['revision']}, published {published}. "
                    f"{source.get('file_count', 0)} files, "
                    f"{(source.get('total_bytes') or 0) / 1e6:.1f} MB.",
                    MAX_SECTION_VALUE,
                ),
            }
        )
    return items


# --------------------------------------------------------------------------- #
# actions hook                                                                 #
# --------------------------------------------------------------------------- #
def format_outcome(outcome: str, message: str) -> dict[str, str]:
    """Build one action run result object.

    Args:
        outcome: One of `ok`, `refused`, `not_found`, `conflict`, `bad_params`,
            `failed`.
        message: One plain sentence for the person, with no token or parameter
            value.

    Returns:
        The outcome dictionary.
    """
    return {
        "outcome": outcome,
        "message": hub_aqua_panels.format_text(message, MAX_LINE),
    }


def has_forbidden_control_chars(value: str) -> bool:
    """Check whether a text parameter contains a disallowed control character.

    Rejects C0, DEL, C1 (including line breaks and tabs), line and paragraph
    separators, zero-width characters, bidi controls, BOM, and lone surrogates.

    Args:
        value: Candidate text parameter value.

    Returns:
        True if any forbidden character is present.
    """
    return bool(hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(value))


def parse_action_params(raw_params: Sequence[str]) -> dict[str, str]:
    """Parse `--param=NAME=VALUE` arguments, splitting at the first `=` only.

    Args:
        raw_params: Raw `NAME=VALUE` strings from `--param`.

    Returns:
        Mapping of parameter name to value.

    Raises:
        _BadParamsError: If any entry lacks `=`, has an empty name, or repeats
            a parameter name.
    """
    parsed: dict[str, str] = {}
    for item in raw_params:
        name, sep, value = item.partition("=")
        if not sep or not name:
            raise _BadParamsError("Each parameter must be NAME=VALUE.")
        if name in parsed:
            raise _BadParamsError(f"Duplicate parameter: {name}.")
        parsed[name] = value
    return parsed


def format_timeout_message(action_id: str | None, *, action_sent: bool) -> str:
    """Return a timeout message that matches whether the action request started.

    Args:
        action_id: The action id that timed out.
        action_sent: Whether the action's own route call had been sent when the
            timeout fired.

    Returns:
        One plain sentence for the person.
    """
    if not action_sent:
        return "AQuA did not answer in time; nothing was changed."
    if action_id == "check-access":
        return "AQuA did not answer in time."
    return "AQuA did not answer in time; the change may still apply."


_ACTION_ALLOWED_PARAMS: Mapping[str, frozenset[str]] = {
    "set-goal": frozenset({"goal"}),
    "delete-memory": frozenset({"memory_id"}),
    "set-schedule": frozenset(
        {"investigation_schedule", "scheduled_trigger_enabled"}
    ),
    "check-access": frozenset(),
    "run-investigation": frozenset(),
}


def build_action_request(
    action_id: str, params: Mapping[str, str]
) -> tuple[str, dict[str, Any]]:
    """Validate one action and its parameters, and build its AQuA route body.

    Error messages never include parameter values, because a goal or other
    parameter may hold private text.

    Args:
        action_id: The action id to run.
        params: Parsed parameter values.

    Returns:
        Tuple of `(route, body)` without `agent_key`.

    Raises:
        _BadParamsError: If the action id is unknown or any parameter is
            missing, unknown, or invalid.
    """
    allowed = _ACTION_ALLOWED_PARAMS.get(action_id)
    if allowed is None:
        raise _BadParamsError("Unknown action.")
    extra = sorted(set(params) - allowed)
    if extra:
        raise _BadParamsError(f"Unknown parameter: {extra[0]}.")

    if action_id == "set-goal":
        if "goal" not in params:
            raise _BadParamsError("goal is required.")
        goal = params["goal"]
        if has_forbidden_control_chars(goal):
            raise _BadParamsError(
                "goal contains unsupported control characters."
            )
        cleaned = goal.strip()
        if not cleaned:
            raise _BadParamsError("The goal must contain text.")
        if len(goal) > MAX_GOAL_ACTION_LENGTH:
            raise _BadParamsError("The goal must be at most 1,024 characters.")
        return GOAL_SET_ROUTE, {"goal": goal}

    if action_id == "delete-memory":
        memory_id = params.get("memory_id", "")
        if not memory_id:
            raise _BadParamsError(f"{ERROR_MEMORY_ID_REQUIRED}.")
        if not hub_aqua_panels.is_valid_key(memory_id):
            raise _BadParamsError("memory_id is not a valid identifier.")
        return MEMORIES_DELETE_ROUTE, {"memory_id": memory_id}

    if action_id == "set-schedule":
        cron = params.get("investigation_schedule", "")
        if not cron:
            raise _BadParamsError("investigation_schedule is required.")
        if len(cron) > MAX_SCHEDULE_LEN or not _CRON_RE.fullmatch(cron):
            raise _BadParamsError(f"{ERROR_INVALID_SCHEDULE_FRAGMENT}.")
        enabled_raw = params.get("scheduled_trigger_enabled", "")
        if enabled_raw not in ("true", "false"):
            raise _BadParamsError(
                "scheduled_trigger_enabled must be true or false."
            )
        return AGENTS_ATTACH_ROUTE, {
            "fields": {
                "investigation_schedule": cron,
                "scheduled_trigger_enabled": enabled_raw == "true",
            },
            "dry_run": False,
        }

    if action_id == "check-access":
        return AGENTS_ATTACH_ROUTE, {"dry_run": True, "check_access": True}

    return INVESTIGATIONS_SCHEDULE_ROUTE, {}


def format_access_summary(answer: Mapping[str, Any]) -> str:
    """Summarize the `access.checks` list of a `check-access` dry run.

    Names every check that did not pass, grouped by status (`Empty`, `Skipped`,
    `Failed`), without copying engine `detail` text. A `payload` check that was
    marked `skipped` because looking up a payload reference raised an error is
    reported under `Failed`.

    Args:
        answer: Decoded `agents/attach` dry-run answer.

    Returns:
        One sentence group of at most `MAX_LINE` characters.
    """
    access = answer.get("access")
    checks = access.get("checks") if isinstance(access, Mapping) else None
    if not isinstance(checks, list) or not checks:
        return "Access check completed with no checks reported."
    total = len(checks)
    passed = 0
    empty: list[str] = []
    skipped: list[str] = []
    failed: list[str] = []
    for check in checks:
        if not isinstance(check, Mapping):
            failed.append("check")
            continue
        name = str(check.get("name") or "check")
        status = check.get("status")
        detail = str(check.get("detail") or "")
        if status == PASSED:
            passed += 1
        elif status == EMPTY:
            empty.append(name)
        elif status == SKIPPED:
            # `access_check._check_payload` marks a lookup exception `skipped`
            # with this prefix when no payload bucket is configured.
            if name == PAYLOAD_CHECK_NAME and detail.startswith(
                PAYLOAD_LOOKUP_ERROR_PREFIX
            ):
                failed.append(name)
            else:
                skipped.append(name)
        else:
            failed.append(name)
    if passed == total:
        return f"All {total} access checks passed."
    parts = [f"{passed} of {total} access checks passed."]
    if empty:
        parts.append(f"Empty: {', '.join(empty)}.")
    if skipped:
        parts.append(f"Skipped: {', '.join(skipped)}.")
    if failed:
        parts.append(f"Failed: {', '.join(failed)}.")
    return hub_aqua_panels.format_text(" ".join(parts), MAX_LINE)


def format_action_result(
    action_id: str, answer: Mapping[str, Any]
) -> dict[str, str]:
    """Map a successful AQuA route answer to an action outcome.

    Args:
        action_id: The action that ran.
        answer: The decoded JSON answer from AQuA.

    Returns:
        The outcome dictionary.
    """
    if action_id == "set-goal":
        return format_outcome("ok", "Goal saved.")
    if action_id == "delete-memory":
        return format_outcome("ok", "Memory deleted.")
    if action_id == "set-schedule":
        return format_outcome("ok", "Schedule saved.")
    if action_id == "check-access":
        return format_outcome("ok", format_access_summary(answer))
    if action_id == "run-investigation":
        # On a deployed engine (`sync_investigation=False`), the unguarded lock
        # grants every claim, so a second click starts a second investigation
        # (`pending`). In sync mode (local standalone),
        # `InProcessInvestigationLock` returns the active holder (`running`)
        # when one is already in flight, and otherwise waits for the whole
        # investigation to finish (`done` or `failed`).
        status = answer.get("status")
        if status == InvestigationStatus.RUNNING:
            return format_outcome(
                "conflict",
                "An investigation is already running for this agent.",
            )
        if status == InvestigationStatus.FAILED:
            return format_outcome("failed", "The investigation failed.")
        return format_outcome("ok", "Investigation started.")
    return format_outcome("bad_params", "Unknown action.")


def map_action_error(
    action_id: str, error: HookError, *, action_sent: bool = True
) -> dict[str, str]:
    """Map a `HookError` from an action route to an outcome without leaking values.

    Args:
        action_id: The action that ran.
        error: The raised `HookError` (HTTP failure, transport failure, or
            AQuA error envelope).
        action_sent: Whether the action's own route call had been sent.

    Returns:
        The outcome dictionary.
    """
    if isinstance(error, TimeoutHookError):
        return format_outcome(
            "failed",
            format_timeout_message(action_id, action_sent=action_sent),
        )
    if isinstance(error, AmbiguousAgentError):
        return format_outcome(
            "conflict",
            "Multiple agents share this name; select a specific target or "
            "project.",
        )
    if isinstance(error, TransportHookError):
        return format_outcome(
            "failed", hub_aqua_panels.format_text(str(error), MAX_LINE)
        )
    text = str(error)
    lower = text.lower()
    if error.status == 400:
        detail = text.removeprefix("HTTP 400: ")
        if detail.startswith(ERROR_NO_AGENT_ATTACHED_PREFIX):
            return format_outcome(
                "not_found", "The agent is not attached to AQuA."
            )
        return format_outcome("failed", "AQuA rejected the request.")
    if error.status:
        return format_outcome("failed", f"AQuA returned HTTP {error.status}.")
    if ERROR_NO_AGENT_ATTACHED_PREFIX.lower() in lower:
        return format_outcome("not_found", "The agent is not attached to AQuA.")

    if action_id == "set-goal":
        if ERROR_GOAL_TOO_LONG_PREFIX.lower() in lower:
            return format_outcome(
                "bad_params", f"{ERROR_GOAL_TOO_LONG_PREFIX}."
            )
        return format_outcome("failed", "Could not save the goal.")

    if action_id == "delete-memory":
        if ERROR_NO_MEMORY_PREFIX.lower() in lower:
            return format_outcome("not_found", "That memory was not found.")
        if ERROR_MEMORY_ID_REQUIRED.lower() in lower:
            return format_outcome("bad_params", f"{ERROR_MEMORY_ID_REQUIRED}.")
        return format_outcome("failed", "Could not delete the memory.")

    if action_id == "set-schedule":
        # Match only the real cron refusal from `commands._validate_command`.
        if ERROR_INVALID_SCHEDULE_FRAGMENT.lower() in lower:
            return format_outcome(
                "bad_params",
                f"{ERROR_INVALID_SCHEDULE_FRAGMENT} "
                "in UTC that names a real date.",
            )
        return format_outcome("failed", "Could not save the schedule.")

    if action_id == "check-access":
        if ERROR_REFUSING_TO_ATTACH_PREFIX.lower() in lower:
            return format_outcome(
                "refused",
                "AQuA refuses the stored investigation selector of this agent.",
            )
        return format_outcome("failed", "Could not check access.")

    if action_id == "run-investigation":
        return format_outcome("failed", "Could not start the investigation.")

    return format_outcome("failed", "The action failed.")


def list_actions(
    options: argparse.Namespace,
    environ: Mapping[str, str],
    deadline: Deadline,
) -> list[dict[str, Any]]:
    """List the quality actions for an agent, or `[]` when not investigated.

    Populates `delete-memory` choices from the agent's current memories using
    the same transport; omits `delete-memory` when there are no valid memories
    or when reading memories fails.

    Args:
        options: The parsed command line (`agent`, `target`, `fleet`).
        environ: The process environment.
        deadline: The hook's time budget.

    Returns:
        The applicable quality action entries, or `[]`.

    Raises:
        HookError: If the engine cannot be resolved, document storage is
            unavailable, or multiple agents share the requested name.
    """
    engine, token = resolve_engine(environ, deadline)
    transport = Transport(engine, environ, deadline, token=token)
    agents = transport.fetch_route(AGENTS_LIST_ROUTE, {}).get("agents") or []
    agent = resolve_agent_attachment(
        agents,
        options.agent,
        target=getattr(options, "target", "") or "",
        fleet=getattr(options, "fleet", "") or "",
    )
    if agent is None:
        return []

    memories_answer: dict[str, Any] | None = None
    memory_rows: list[tuple[str, Any]] = []
    try:
        memories_answer = transport.fetch_route(
            MEMORIES_LIST_ROUTE, {"agent_key": agent["agent_key"]}
        )
        if memories_answer.get("available") is not False:
            valid_memories = extract_valid_memories(
                memories_answer.get("memories") or []
            )
            memory_rows = [
                (memory["id"], memory.get("text"))
                for memory in valid_memories[:MAX_MEMORIES]
            ]
    except (
        HookError,
        LookupError,
        TypeError,
        ValueError,
        AttributeError,
    ) as error:
        print(
            f"hub_aqua: no row choices for delete-memory: "
            f"{hub_aqua_panels.format_text(str(error), MAX_LINE)}",
            file=sys.stderr,
        )
        memory_rows = []
    if (
        isinstance(memories_answer, Mapping)
        and memories_answer.get("available") is False
    ):
        raise HookError("AQuA document storage is unavailable")

    memory_choices = [row_id for row_id, _ in memory_rows]
    memory_labels = (
        hub_aqua_panels.build_choice_labels(memory_rows) if memory_rows else {}
    )

    actions: list[dict[str, Any]] = []
    for template in QUALITY_ACTIONS:
        action = copy.deepcopy(template)
        if action["id"] == "delete-memory":
            if not memory_choices:
                continue
            for param in action.get("params", []):
                if param.get("name") == "memory_id":
                    param["choices"] = memory_choices
                    if memory_labels:
                        param["labels"] = memory_labels
        actions.append(action)
    return actions


def run_action(
    options: argparse.Namespace,
    environ: Mapping[str, str],
    deadline: Deadline,
    action_sent: threading.Event | None = None,
) -> dict[str, str]:
    """Run one quality action against AQuA and return `{outcome, message}`.

    Args:
        options: The parsed command line (`agent`, `target`, `fleet`,
            `action_id`, `param`).
        environ: The process environment.
        deadline: The hook's time budget.
        action_sent: Event set immediately before the action's route request is
            sent, so both timeout paths know whether a write may have reached
            AQuA.

    Returns:
        An outcome dictionary (`outcome` and `message`).
    """
    if not options.action_id:
        return format_outcome("bad_params", "An action id is required.")
    if not options.agent:
        return format_outcome("bad_params", "--agent is required.")
    try:
        params = parse_action_params(options.param)
        route, body = build_action_request(options.action_id, params)
    except _BadParamsError as error:
        return format_outcome("bad_params", str(error))

    engine, token = resolve_engine(environ, deadline)
    transport = Transport(engine, environ, deadline, token=token)
    agents = transport.fetch_route(AGENTS_LIST_ROUTE, {}).get("agents") or []
    agent = resolve_agent_attachment(
        agents,
        options.agent,
        target=getattr(options, "target", "") or "",
        fleet=getattr(options, "fleet", "") or "",
    )
    if agent is None:
        return format_outcome("not_found", "The agent is not attached to AQuA.")
    if action_sent is not None:
        action_sent.set()
    try:
        answer = transport.fetch_route(
            route, {**body, "agent_key": agent["agent_key"]}
        )
    except HookError as error:
        return map_action_error(options.action_id, error, action_sent=True)
    return format_action_result(options.action_id, answer)


# --------------------------------------------------------------------------- #
# Entry point                                                                  #
# --------------------------------------------------------------------------- #
def parse_options(argv: Sequence[str]) -> argparse.Namespace:
    """Parse the hook command line, ignoring flags the hook does not use.

    Unknown flags are dropped rather than rejected, so a future ACC passes them
    harmlessly. `--target` and `--fleet` are retained to disambiguate duplicate
    agent names across projects. For `actions`, `run ID` is extracted before
    flag parsing so an unknown flag's value cannot be mistaken for a positional
    subcommand. A missing action id or missing `--agent` on `actions run` is
    left for `run_action` to answer as `bad_params` JSON with exit 0.

    Args:
        argv: The arguments after the program name.

    Returns:
        The parsed options.
    """
    args = list(argv)
    parser = argparse.ArgumentParser(prog="hub_aqua.py")
    parser.add_argument("hook", choices=["bindings", "panels", "actions"])
    parser.add_argument("--agent")
    parser.add_argument("--target")
    parser.add_argument("--fleet")
    parser.add_argument("--panel")
    parser.add_argument("--item")
    parser.add_argument("--scope")
    parser.add_argument("--param", action="append", default=[])
    parser.add_argument("--json", action="store_true")

    action_verb: str | None = None
    action_id: str | None = None
    if args[:1] == ["actions"]:
        rest = args[1:]
        if rest[:1] == ["run"]:
            action_verb = "run"
            if len(rest) >= 2 and not rest[1].startswith("-"):
                action_id = rest[1]
                args = ["actions", *rest[2:]]
            else:
                args = ["actions", *rest[1:]]
        elif rest and not rest[0].startswith("-"):
            parser.error(f"unknown actions subcommand: {rest[0]!r}")

    options, _unknown = parser.parse_known_args(args)
    options.action_verb = action_verb
    options.action_id = action_id
    if options.hook == "panels":
        if not options.agent and options.scope != "extension":
            parser.error("panels needs --agent")
    elif (
        options.hook == "actions" and action_verb != "run" and not options.agent
    ):
        parser.error("actions needs --agent")
    return options


def resolve_soft_deadline(
    environ: Mapping[str, str], default: float = TOTAL_DEADLINE
) -> float:
    """Resolve the soft time budget, overridable for a test.

    Args:
        environ: The process environment.
        default: The default soft budget in seconds.

    Returns:
        The soft budget in seconds (`HUB_AQUA_DEADLINE_SECONDS`, else
        `default`).
    """
    raw = environ.get("HUB_AQUA_DEADLINE_SECONDS", "").strip()
    try:
        return float(raw) if raw else default
    except ValueError:
        return default


def abort_over_deadline(
    limit: float,
    for_action_run: bool = False,
    action_id: str | None = None,
    action_sent: threading.Event | None = None,
    emit_lock: threading.Lock | None = None,
    emitted: list[bool] | None = None,
) -> None:
    """End the whole process when the hard deadline passes.

    A socket timeout bounds one read, not a whole request, so a worker thread can
    stay blocked past the budget; this runs on a daemon timer, writes the
    failure message, and exits without waiting for it, so ACC never has to kill
    the hook itself. For `actions run`, the contract requires one JSON outcome
    on stdout rather than a stderr line.

    Args:
        limit: The hard deadline in seconds, for the message.
        for_action_run: Whether this invocation is `actions run`.
        action_id: The action id when `for_action_run` is true.
        action_sent: Event set once the action's own route call has started.
        emit_lock: Optional lock shared with `main` to prevent concurrent
            stdout/stderr writes.
        emitted: Optional single-element boolean flag tracking whether output
            has already been written.
    """
    lock = emit_lock if emit_lock is not None else threading.Lock()
    with lock:
        if emitted is not None:
            if emitted[0]:
                return
            emitted[0] = True
        if for_action_run:
            sent = action_sent.is_set() if action_sent is not None else False
            sys.stdout.write(
                json.dumps(
                    format_outcome(
                        "failed",
                        format_timeout_message(action_id, action_sent=sent),
                    )
                )
                + "\n"
            )
            sys.stdout.flush()
            os._exit(0)
        sys.stderr.write(
            f"hub_aqua: the hook ran out of time (over {limit:.0f}s)\n"
        )
        sys.stderr.flush()
        os._exit(2)


def main(
    argv: Sequence[str] | None = None,
    *,
    environ: Mapping[str, str] | None = None,
) -> int:
    """Run one hook and print its JSON document, or fail with a reason.

    A hard watchdog ends the process before ACC's kill (20 seconds for reads
    and action listing, 45 seconds for an action run). It is canceled and
    synchronized with output emission before anything is written to stdout, so
    stdout is either empty or the whole document, never a document beside a
    failure line.

    Args:
        argv: The arguments after the program name (defaults to `sys.argv[1:]`).
        environ: The process environment (defaults to `os.environ`).

    Returns:
        0 on success (and on an `actions run` JSON outcome), 1 on a hook
        failure.
    """
    argv = sys.argv[1:] if argv is None else list(argv)
    environ = os.environ if environ is None else environ
    options = parse_options(argv)
    is_action_run = options.hook == "actions" and options.action_verb == "run"
    soft = resolve_soft_deadline(
        environ,
        default=ACTION_RUN_DEADLINE if is_action_run else TOTAL_DEADLINE,
    )
    request_timeout = (
        ACTION_RUN_REQUEST_TIMEOUT if is_action_run else REQUEST_TIMEOUT
    )
    hard = soft + HARD_MARGIN
    action_sent = threading.Event()
    emit_lock = threading.Lock()
    emitted = [False]
    watchdog = threading.Timer(
        hard,
        abort_over_deadline,
        args=(
            hard,
            is_action_run,
            options.action_id,
            action_sent,
            emit_lock,
            emitted,
        ),
    )
    watchdog.daemon = True
    watchdog.start()
    try:
        try:
            deadline = Deadline(soft, request_timeout=request_timeout)
            if options.hook == "bindings":
                document: Any = build_bindings(environ, deadline)
            elif options.hook == "panels":
                document = build_panels(options, environ, deadline)
            elif is_action_run:
                document = run_action(options, environ, deadline, action_sent)
            else:
                document = list_actions(options, environ, deadline)
        except HookError as error:
            watchdog.cancel()
            with emit_lock:
                if emitted[0]:
                    return 0 if is_action_run else 1
                emitted[0] = True
                if is_action_run:
                    print(
                        json.dumps(
                            map_action_error(
                                options.action_id or "",
                                error,
                                action_sent=action_sent.is_set(),
                            )
                        )
                    )
                    return 0
                clean_err = hub_aqua_panels.format_text(str(error), MAX_LINE)
                print(f"hub_aqua: {clean_err}", file=sys.stderr)
                return 1
        except (LookupError, TypeError, ValueError, AttributeError) as error:
            # A malformed answer (a missing key, a wrong shape, a string where an
            # object was expected) ends here with one line, not a traceback.
            watchdog.cancel()
            with emit_lock:
                if emitted[0]:
                    return 0 if is_action_run else 1
                emitted[0] = True
                if is_action_run:
                    print(
                        json.dumps(
                            format_outcome(
                                "failed", "Unexpected answer from the engine."
                            )
                        )
                    )
                    return 0
                clean_err = hub_aqua_panels.format_text(str(error), MAX_LINE)
                print(
                    f"hub_aqua: unexpected answer from the engine ({clean_err})",
                    file=sys.stderr,
                )
                return 1
        watchdog.cancel()
        with emit_lock:
            if emitted[0]:
                return 0
            emitted[0] = True
            print(json.dumps(document))
        return 0
    finally:
        watchdog.cancel()


if __name__ == "__main__":
    sys.exit(main())
