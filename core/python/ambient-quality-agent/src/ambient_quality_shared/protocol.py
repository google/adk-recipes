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

"""Wire names and request shapes shared by the agent and its front-ends.

The single definition of the HTTP command routes: the CLI, the dashboard, the
agent's own route module, and the local mock server all read them. The agent
can read this package because the container image ships it.

Each route is a `Route`: its path, typed with the `TypedDict` its request body
must match. `post_command` on the agent clients takes the route and a body of
that type, so a type checker rejects an unknown or misspelled argument, a wrong
value type, or a missing required argument. Build the body with the
`TypedDict`'s constructor (`GetInsightArgs(insight_id=...)`): its keys are then
checked where it is built, which still holds in the tests, where
`pyproject.toml` relaxes ty's check of call arguments; and mypy cannot infer
the route's body type from a bare dict literal.

The check is static only. The agent's handlers read the body without these
types and ignore keys they do not know; `tests/test_protocol.py` pins each
`TypedDict` to the keys its handler reads. pydantic's `TypeAdapter` accepts
these classes as they are, so they can serve runtime validation as well.

It also holds the chat agent's A2A app name, which the CLI and the dashboard
read. `tools/test_mock_aqa.py` pins it against the chat agent's own name.
"""

from __future__ import annotations

from typing import Any, Generic, NotRequired, TypedDict, TypeVar

ArgsT = TypeVar("ArgsT")


class Route(str, Generic[ArgsT]):
    """A command route path, typed with the request body the route takes.

    A `str`, so that it mounts and compares as the path itself: the agent's
    route decorators, the mock server and test fakes use it as a plain string.

    Attributes:
        args: The `TypedDict` the request body must match.
    """

    args: type[ArgsT]

    def __new__(cls, path: str, args: type[ArgsT]) -> Route[ArgsT]:
        """Creates a route.

        Args:
            path: Path under the agent's `/api/` prefix.
            args: The `TypedDict` the request body must match.

        Returns:
            The route.
        """
        route = super().__new__(cls, path)
        route.args = args
        return route


class NoArgs(TypedDict):
    """The body of a route that takes no arguments."""


class AgentKeyArgs(TypedDict, total=False):
    """Selects the agent a route reads or acts on.

    Every route that reads or acts on one agent's data takes it. Omitted or
    empty, it is the default agent.
    """

    agent_key: str


class WindowArgs(AgentKeyArgs, total=False):
    """A time window; an omitted bound takes the tool's default."""

    window_start: str
    window_end: str


class CounterArgs(WindowArgs, total=False):
    """A time window and a trigger class for counter totals."""

    # "ambient", "non_ambient", or "" for every investigation.
    trigger: str


class ListInvestigationsArgs(WindowArgs, total=False):
    """A time window, a status filter and a page of the investigation list."""

    # Status names separated by commas, "all", or "" for every status.
    status: str
    page_size: int
    page_token: str
    # 1-based; ignored when page_token is set.
    page: int


class GetInvestigationArgs(AgentKeyArgs):
    investigation_id: str


class CancelInvestigationArgs(AgentKeyArgs):
    investigation_id: str


class SetGoalArgs(AgentKeyArgs):
    goal: str


class DeleteMemoryArgs(AgentKeyArgs):
    memory_id: str


class ListInsightsArgs(WindowArgs, total=False):
    status: str
    investigation_id: str
    # "true", "false", or "" for both.
    has_root_cause: str
    page_token: str
    # 1-based; ignored when page_token is set.
    page: int
    order_by: str
    page_size: int
    day: str
    # Text matched against the label or an id prefix, ignoring case.
    query: str
    # UTC days of per-day figures, counted back from today; 0 for none.
    daily_days: int
    # "ambient", "non_ambient", or "" for every investigation.
    daily_trigger: str


class CountUnseenInsightsArgs(AgentKeyArgs):
    # Each pair names an investigation and the one it is compared with:
    # [investigation_id, earlier_investigation_id].
    pairs: list[list[str]]


class GetInsightArgs(AgentKeyArgs):
    insight_id: str
    investigation_id: NotRequired[str]
    include_traces: NotRequired[bool]
    include_trajectories: NotRequired[bool]
    include_edits: NotRequired[bool]
    page_token: NotRequired[str]
    daily_days: NotRequired[int]
    daily_trigger: NotRequired[str]


class DismissInsightArgs(AgentKeyArgs):
    insight_id: str


class MergeInsightArgs(AgentKeyArgs):
    insight_id: str
    target_insight_id: str


class ListInvestigationTrajectoriesArgs(WindowArgs, total=False):
    investigation_id: str
    outcome: str
    page_token: str


class GetTrajectoryBundleArgs(AgentKeyArgs):
    trajectory_id: str
    investigation_id: NotRequired[str]
    # True to also read the stored findings about the trajectory.
    include_findings: NotRequired[bool]


class GetTrajectoryAttachmentArgs(AgentKeyArgs):
    trajectory_id: str
    sha256: str
    investigation_id: NotRequired[str]
    location: NotRequired[str]
    include_bytes: NotRequired[bool]


class AgentSelector(TypedDict, total=False):
    """Names an agent: by `agent_key`, else by `agent_name`.

    The source snapshot routes read neither as the default agent. The detach
    and applied handlers require one of the two, which a `TypedDict` cannot
    express.
    """

    agent_key: str
    agent_name: str


class GetSourceSnapshotArgs(AgentSelector, total=False):
    """An omitted `revision` means the newest complete one."""

    revision: str


class SourceFile(TypedDict):
    path: str
    # Gzipped, then base64-encoded.
    content: str


class UploadSourceFilesArgs(AgentSelector):
    revision: str
    files: list[SourceFile]


class CommitSourceSnapshotArgs(AgentSelector):
    revision: str
    manifest: dict[str, Any]


class MetricFile(TypedDict):
    """One file of a code-metric library, by its path in the library."""

    path: str
    # Base64-encoded.
    content: str


class PublishMetricsArgs(AgentKeyArgs):
    files: list[MetricFile]
    # Validates and plans, writing nothing.
    dry_run: NotRequired[bool]


class DestroyMetricsArgs(AgentKeyArgs, total=False):
    # Lists what would be deleted, deleting nothing. Defaults to True: only
    # `dry_run: false` deletes.
    dry_run: bool


class AttachAgentArgs(AgentSelector, total=False):
    fields: dict[str, Any]
    dry_run: bool
    # Answered only by a dry run.
    check_access: bool
    # Answered only by a dry run with `check_access`: fills in what the
    # telemetry table decides and `fields` leaves out, named in the plan's
    # `filled`. An engine that predates it ignores it.
    fill_from_table: bool


class RecordAppliedArgs(AgentSelector, total=False):
    """Carries at least one of `applied`, `granted` and `revoked`."""

    applied: dict[str, Any]
    granted: list[dict[str, str]]
    revoked: list[dict[str, str]]


# The agent mounts these, the front-ends call them, and the mock server stands
# in for the agent locally. All three read them from here.

INVESTIGATIONS_LIST_ROUTE = Route("investigations/list", ListInvestigationsArgs)
INVESTIGATIONS_GET_ROUTE = Route("investigations/get", GetInvestigationArgs)
INVESTIGATIONS_STATS_ROUTE = Route("investigations/stats", CounterArgs)
INVESTIGATIONS_DAILY_ROUTE = Route("investigations/daily", CounterArgs)
INVESTIGATIONS_SCHEDULE_ROUTE = Route("investigations/schedule", AgentKeyArgs)
INVESTIGATIONS_CANCEL_ROUTE = Route(
    "investigations/cancel", CancelInvestigationArgs
)
INSIGHTS_LIST_ROUTE = Route("insights/list", ListInsightsArgs)
INSIGHTS_GET_ROUTE = Route("insights/get", GetInsightArgs)
INSIGHTS_UNSEEN_ROUTE = Route("insights/unseen", CountUnseenInsightsArgs)
INSIGHTS_DISMISS_ROUTE = Route("insights/dismiss", DismissInsightArgs)
INSIGHTS_MERGE_ROUTE = Route("insights/merge", MergeInsightArgs)
INVESTIGATION_TRAJECTORIES_OUTCOMES_ROUTE = Route(
    "investigation_trajectories/outcomes", WindowArgs
)
INVESTIGATION_TRAJECTORIES_LIST_ROUTE = Route(
    "investigation_trajectories/list", ListInvestigationTrajectoriesArgs
)
TRAJECTORY_BUNDLE_ROUTE = Route("trajectories/bundle", GetTrajectoryBundleArgs)
TRAJECTORY_ATTACHMENT_ROUTE = Route(
    "trajectories/attachment", GetTrajectoryAttachmentArgs
)
ATTACHMENT_NOT_FOUND = "not_found"
"""Error envelope key set true when an attachment is unlisted or gone (HTTP 404)."""
ATTACHMENT_TOO_LARGE = "too_large"
"""Error envelope key set true when inline attachment bytes exceed the cap (HTTP 413)."""
GOAL_GET_ROUTE = Route("documents/goal/get", AgentKeyArgs)
GOAL_SET_ROUTE = Route("documents/goal/set", SetGoalArgs)
GOAL_VERSIONS_ROUTE = Route("documents/goal/versions", AgentKeyArgs)
MEMORIES_LIST_ROUTE = Route("documents/memories/list", AgentKeyArgs)
MEMORIES_DELETE_ROUTE = Route("documents/memories/delete", DeleteMemoryArgs)
HEALTH_ROUTE = Route("health", AgentKeyArgs)
SOURCE_ROUTE = Route("source", GetSourceSnapshotArgs)
SOURCE_UPLOAD_ROUTE = Route("source/upload", UploadSourceFilesArgs)
SOURCE_COMMIT_ROUTE = Route("source/commit", CommitSourceSnapshotArgs)
CONFIG_ROUTE = Route("config", AgentKeyArgs)
AGENTS_LIST_ROUTE = Route("agents/list", NoArgs)
AGENTS_ATTACH_ROUTE = Route("agents/attach", AttachAgentArgs)
AGENTS_DETACH_ROUTE = Route("agents/detach", AgentSelector)
AGENTS_APPLIED_ROUTE = Route("agents/applied", RecordAppliedArgs)
METRICS_LIST_ROUTE = Route("metrics/list", AgentKeyArgs)
METRICS_PUBLISH_ROUTE = Route("metrics/publish", PublishMetricsArgs)
METRICS_DESTROY_ROUTE = Route("metrics/destroy", DestroyMetricsArgs)

MAX_BODY_BYTES = 1 << 20
"""The largest request body a command route accepts. A code-metric library is
sent in one body, so this also bounds a library's size."""

GOAL_MAX_BYTES = 8 * 1024
"""UTF-8 bytes a goal may hold; a longer one is refused on save, not cut."""

ERROR_GOAL_TOO_LONG_PREFIX = (
    f"The goal is longer than {GOAL_MAX_BYTES // 1024} KiB; shorten it"
)
"""Error prefix returned when a goal exceeds `GOAL_MAX_BYTES`."""

ERROR_GOAL_TOO_LONG = f"{ERROR_GOAL_TOO_LONG_PREFIX}."
"""Error message returned when a goal exceeds `GOAL_MAX_BYTES`."""

ERROR_NO_INSIGHT_FOUND_PREFIX = "No insight found"
"""Error prefix returned when an insight lookup misses."""

ERROR_NO_INVESTIGATION_FOUND_PREFIX = "No investigation found"
"""Error prefix returned when an investigation lookup misses."""

ERROR_NO_AGENT_ATTACHED_PREFIX = "No agent is attached"
"""Error prefix returned when an operation targets an unattached agent."""

ERROR_NO_MEMORY_PREFIX = "No memory with id"
"""Error prefix returned when deleting a memory id that does not exist."""

ERROR_MEMORY_ID_REQUIRED = "memory_id is required"
"""Error message returned when `documents/memories/delete` omits `memory_id`."""

ERROR_INVALID_SCHEDULE_FRAGMENT = (
    "investigation_schedule must be a five-field cron expression"
)
"""Error fragment emitted when an investigation schedule cron string is invalid."""

ERROR_REFUSING_TO_ATTACH_PREFIX = "Refusing to attach"
"""Error prefix emitted by attach merge, selector, and source-compatibility refusals."""

# The chat agent's A2A app name, the path segment under `/a2a/`. The CLI's `run`
# and the dashboard's chat both reach the chat agent through it.
CHAT_A2A_APP = "aqa_chat"
