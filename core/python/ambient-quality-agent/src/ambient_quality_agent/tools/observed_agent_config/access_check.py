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

"""Checks that AQuA can read what an attachment points it at.

`aqua attach` runs this in its dry run, on the fields it is about to store. The
reads run in the engine with the engine's own credentials, so a check that
passes is a read an investigation can make: dataset ACLs, IAM conditions and
organization policy are all applied by the service that answers, and none of
them has to be modeled here.

Each read goes through the telemetry fetcher an investigation would build, so
the table, the filter and the columns are the ones ingestion uses:

1. `table`: read the table's metadata, which proves it exists.
2. `schema`: compare the table's columns, from that metadata, with the
   source's schema in `ambient_quality_shared.schemas`. Ingestion's queries
   fail on a column the table lacks, and can fail on or misread one of another
   type, so a mismatch skips `rows`.
3. `rows`: count the agent's sessions in the lookback window. When there are
   none, name the agents the window does hold, in case the name is wrong.
4. `payload`: read one ``gs://`` payload object the agent's telemetry points
   at, for the sources whose ingestion follows those references
   (`cloud_logging` and `cloud_ops`). With no reference to sample, as for an
   agent with no traffic yet, test object reads on the bucket the attachment
   names instead, so the grant is not left until the first rows arrive.
5. `log_view`: for `cloud_ops`, read an entry through the log view the fetcher
   reads message content from.

An ``atif_files`` source has no table. Its reads go through the
`TrajectorySource` an investigation would build, in place of the five above:

1. `prefix`: list the prefix (`atif_uri`), at most `MAX_LISTED_OBJECTS`
   objects, and count the root documents in the lookback window. A prefix
   that cannot be listed raises the error ingestion would.
2. `document`: load the window's root documents in key order, at most
   `MAX_CHECKED_DOCUMENTS`, and validate them as ingestion does until one
   passes, so a prefix or `atif_glob` that picks files that are not ATIF
   documents shows before the first sweep. Rejected documents are reported,
   not refused: ingestion skips them and reads the others.

A check that cannot run because an earlier one failed is reported as skipped,
with the reason, rather than left out.

`read_table_settings` reads, from the same metadata, the location and source
the table decides, which a dry run of `aqua attach` fills in before checking.
It reads nothing for ``atif_files``, which has no table, so a fill cannot move
the agent to a table source.

`precheck_selector` runs the attachment's stored selector through the precheck
each sweep runs it through, on the same fetcher with the selector set. The
reads above use a fetcher without it: their row count would run the selector
before anything had prechecked it.
"""

from __future__ import annotations

import dataclasses
import datetime as dt
import functools
import logging
from collections.abc import Callable, Mapping, Sequence
from typing import Any
from urllib.parse import urlparse

import google.auth
import google.auth.transport.requests
from ambient_quality_agent import clients
from ambient_quality_agent.config import ObservedAgentConfig
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import selector
from ambient_quality_agent.tools.ingestion.atif_files import ObjectReadError
from ambient_quality_agent.tools.ingestion.atif_source import (
    ATIF_ROOT_RULE,
    AtifFileSource,
)
from ambient_quality_agent.tools.ingestion.base import (
    AGENT_COUNT_LIMIT,
    BigQueryJobFetcher,
    GcsClientReader,
)
from ambient_quality_agent.tools.ingestion.bigquery_fetcher import (
    BigQueryFetcher,
)
from ambient_quality_agent.tools.ingestion.cloud_logging_fetcher import (
    CloudLoggingFetcher,
)
from ambient_quality_agent.tools.ingestion.cloud_ops_fetcher import (
    CloudOpsFetcher,
)
from ambient_quality_agent.tools.ingestion.log_fetcher import LogFetcher
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    LOAD_ERROR,
    READ_ERROR,
    FailedDocument,
    LoadedDocument,
    TrajectorySource,
    bound_text,
)
from ambient_quality_agent.tools.telemetry.schema import (
    list_schema_mismatches,
    load_required_schema,
)
from aqua_atif import (
    MAX_REASON_LENGTH,
    DocumentRejectedError,
    validate_document,
)
from google.api_core import exceptions as api_exceptions
from google.cloud import bigquery, storage

logger = logging.getLogger(__name__)

PASSED = "passed"
"""The read worked."""

EMPTY = "empty"
"""The table is readable but holds no sessions for the agent in the window. A
new agent may have had no traffic yet, so the attach goes ahead."""

MISSING = "missing"
"""The dataset or table does not exist. Nothing could be investigated, so the
attach does not go ahead."""

MISMATCH = "mismatch"
"""The table lacks a required column or holds one in an incompatible type or
mode, so the attach does not go ahead."""

DENIED = "denied"
"""AQuA's service account may not read it, and needs a grant."""

ERROR = "error"
"""The read failed for a reason that is neither of the above."""

SKIPPED = "skipped"
"""The check did not run; its detail says why."""

MAX_LISTED_OBJECTS = 10_000
"""Most objects the ``atif_files`` check lists under a prefix, so the attach
request answers in bounded time; at 1,000 objects per Cloud Storage page, ten
pages."""

MAX_CHECKED_DOCUMENTS = 5
"""Most root documents the ``atif_files`` check loads and validates, so one
bad file that sorts first does not decide the result while the check stays
bounded."""

MAX_REJECTION_CHARS = MAX_REASON_LENGTH
"""Most characters of a rejection reason the check shows."""

_SCOPES = ("https://www.googleapis.com/auth/cloud-platform",)

_OBJECT_READ = "storage.objects.get"
"""The permission ingestion needs on the payload bucket."""

_FOLLOWS_PAYLOAD_REFS = {
    fetcher.TELEMETRY_SOURCE: fetcher.FOLLOWS_PAYLOAD_REFS
    for fetcher in (BigQueryFetcher, CloudLoggingFetcher, CloudOpsFetcher)
}
"""Whether each source's ingestion follows payload references, for when the
check has no fetcher to ask."""

_SCHEMA_FILES = {
    fetcher.TELEMETRY_SOURCE: fetcher.SCHEMA_FILE
    for fetcher in (BigQueryFetcher, CloudLoggingFetcher, CloudOpsFetcher)
}

_DENYLISTABLE_COLUMNS = frozenset({"content", "attributes"})
"""Columns `big_query` ingestion requires that the BigQuery Agent Analytics
plugin omits when listed in `payload_column_denylist`."""


@dataclasses.dataclass(frozen=True)
class CheckResult:
    """The outcome of one read."""

    name: str
    """Which check: `table`, `schema`, `rows`, `payload` or `log_view`; for
    ``atif_files``, `prefix` or `document`."""

    status: str
    """One of the status constants in this module."""

    target: str
    """What was read: a table reference, a ``gs://`` URI, a local directory or
    file, or a project."""

    detail: str
    """What happened, for the operator."""

    matching_sources: tuple[str, ...] = ()
    """For a failed `schema` check, the other telemetry sources whose schema
    the table satisfies, sorted; empty otherwise."""


@dataclasses.dataclass(frozen=True)
class TableSetting:
    """A setting of the agent that its telemetry table decides otherwise."""

    field: str
    """The `ObservedAgentConfig` field."""

    value: str
    """The value the table decides."""

    reason: str
    """How the table decides it, for the operator."""


FetcherFactory = Callable[[ObservedAgentConfig, str], BigQueryJobFetcher]
StorageClientFactory = Callable[[str], storage.Client]
LogFetcherFactory = Callable[[str], LogFetcher]
SourceFactory = Callable[[ObservedAgentConfig], TrajectorySource]


def check_access(
    agent: ObservedAgentConfig,
    *,
    project_id: str,
    payload_bucket: str = "",
    fetcher_factory: FetcherFactory | None = None,
    storage_client_factory: StorageClientFactory | None = None,
    log_fetcher_factory: LogFetcherFactory | None = None,
    source_factory: SourceFactory | None = None,
    now: dt.datetime | None = None,
) -> dict[str, Any]:
    """Tries every read an investigation of `agent` makes, as this process.

    Args:
        agent: How the agent would be observed once the attachment is stored.
        project_id: AQuA's project, which runs the query jobs. The telemetry
            is in the observed agent's project, `agent.observed_project_id`,
            when that is set.
        payload_bucket: Bucket the agent uploads message content to, checked
            when the telemetry has no payload reference to sample; empty to
            skip that.
        fetcher_factory: Builds the telemetry fetcher from `agent` and
            `project_id`.
        storage_client_factory: Builds the GCS client for `project_id`.
        log_fetcher_factory: Builds the Cloud Logging reader for the project
            the telemetry is in.
        source_factory: Builds the `TrajectorySource` of an ``atif_files``
            agent.
        now: End of the lookback window; the current time when None.

    Returns:
        `service_account`, the identity the reads ran as (empty when it cannot
        be determined), and `checks`, one `CheckResult` as a
        dictionary per check, in order.
    """
    end = now or dt.datetime.now(dt.UTC)
    start = end - dt.timedelta(days=agent.data_lookback_window)

    checks: list[CheckResult] = []
    if agent.telemetry_ingestion_source == selector.ATIF_FILES_SOURCE:
        checks.extend(
            _check_atif_files(
                agent,
                build_source=source_factory or _create_default_source,
                start=start,
                end=end,
            )
        )
        return {
            "service_account": resolve_service_account(),
            "checks": [dataclasses.asdict(check) for check in checks],
        }
    fetcher = _check_telemetry(
        agent,
        project_id=project_id,
        build_fetcher=fetcher_factory or _create_default_fetcher,
        start=start,
        end=end,
        checks=checks,
    )
    checks.append(
        _check_payload(
            fetcher,
            agent.observed_agent_name,
            source=agent.telemetry_ingestion_source,
            payload_bucket=payload_bucket,
            start=start,
            end=end,
            project_id=project_id,
            storage_client_factory=storage_client_factory
            or _create_default_storage_client,
        )
    )
    if agent.telemetry_ingestion_source == "cloud_ops":
        checks.append(
            _check_log_view(
                agent.observed_project_id or project_id,
                start,
                log_fetcher_factory or _create_default_log_fetcher,
            )
        )
    return {
        "service_account": resolve_service_account(),
        "checks": [dataclasses.asdict(check) for check in checks],
    }


def precheck_selector(
    agent: ObservedAgentConfig,
    *,
    project_id: str,
    ai_model: str = "",
    fetcher_factory: FetcherFactory | None = None,
    now: dt.datetime | None = None,
) -> selector.PrecheckResult:
    """Prechecks the stored selector of `agent` the way each sweep does.

    Lexical checks, then BigQuery dry runs, through the fetcher
    `check_access` reads with but with the selector set, over the lookback
    window.

    Args:
        agent: How the agent would be observed, with a non-empty
            `investigation_selector_sql`.
        project_id: AQuA's project, which runs the dry runs.
        ai_model: Model the selector's `AI.IF` calls name, as an
            investigation substitutes it.
        fetcher_factory: Builds the telemetry fetcher, with the selector set,
            from `agent` and `project_id`.
        now: End of the lookback window; the current time when None.

    Returns:
        The precheck's verdict, whose `rejection` is None when the selector
        may run. A source with no selector table refuses it without a read.
    """
    if rejection := selector.find_source_violation(
        agent.telemetry_ingestion_source
    ):
        return selector.PrecheckResult(rejection=rejection)
    end = now or dt.datetime.now(dt.UTC)
    start = end - dt.timedelta(days=agent.data_lookback_window)
    build = fetcher_factory or functools.partial(
        _create_default_fetcher,
        selector_sql=agent.investigation_selector_sql,
        selector_ai_model=ai_model,
    )
    return build(agent, project_id).precheck_selector(
        agent.observed_agent_name, start, end
    )


def read_table_settings(
    agent: ObservedAgentConfig,
    *,
    project_id: str,
    fetcher_factory: FetcherFactory | None = None,
) -> list[TableSetting]:
    """Reads the settings of `agent` that its telemetry table decides otherwise.

    Args:
        agent: How the agent would be observed, which names the table.
        project_id: AQuA's project, which owns the table unless
            `agent.observed_project_id` names another.
        fetcher_factory: Builds the telemetry fetcher from `agent` and
            `project_id`.

    Returns:
        In field order: `telemetry_ingestion_source` when the table is not in
        the agent's source's format but is in exactly one other source's, and
        `telemetry_location` when the table is in another location, compared
        without regard to case. Empty for ``atif_files``, which reads no table
        even when an earlier source's dataset and table are still stored, and
        when no table is named or its metadata cannot be read.
    """
    if agent.telemetry_ingestion_source == selector.ATIF_FILES_SOURCE:
        return []
    if not agent.telemetry_dataset or not agent.telemetry_table:
        return []
    try:
        table = (fetcher_factory or _create_default_fetcher)(
            agent, project_id
        ).load_table()
    except Exception:
        # The `table` check reads it again, and reports why it cannot.
        return []
    owner = agent.observed_project_id or project_id
    table_ref = f"{owner}.{agent.telemetry_dataset}.{agent.telemetry_table}"
    settings: list[TableSetting] = []
    sources = _list_matching_sources(table.schema)
    if agent.telemetry_ingestion_source not in sources and len(sources) == 1:
        settings.append(
            TableSetting(
                "telemetry_ingestion_source",
                sources[0],
                f"the only source whose columns {table_ref} has",
            )
        )
    location = table.location or ""
    if location and location.lower() != agent.telemetry_location.lower():
        settings.append(
            TableSetting(
                "telemetry_location", location, f"the location of {table_ref}"
            )
        )
    return settings


def _check_telemetry(
    agent: ObservedAgentConfig,
    *,
    project_id: str,
    build_fetcher: FetcherFactory,
    start: dt.datetime,
    end: dt.datetime,
    checks: list[CheckResult],
) -> BigQueryJobFetcher | None:
    """Runs the `table`, `schema` and `rows` checks, appending their results.

    Args:
        agent: How the agent would be observed.
        project_id: AQuA's project, which owns the table unless
            `agent.observed_project_id` names another.
        build_fetcher: Builds the telemetry fetcher.
        start: Start of the lookback window.
        end: End of the lookback window.
        checks: Results so far; this function appends three.

    Returns:
        The fetcher when `table`, `schema`, and `rows` all pass, for the
        payload check to sample; None otherwise.
    """
    # The grant for a denied read is built from this reference, so it names
    # the project that owns the dataset.
    owner = agent.observed_project_id or project_id
    table_ref = f"{owner}.{agent.telemetry_dataset}.{agent.telemetry_table}"
    needs_table = [
        CheckResult(name, SKIPPED, table_ref, "Needs the table.")
        for name in ("schema", "rows")
    ]
    if not agent.telemetry_dataset or not agent.telemetry_table:
        checks.append(
            CheckResult(
                "table",
                MISSING,
                table_ref,
                "No telemetry dataset or table is set.",
            )
        )
        checks.extend(needs_table)
        return None

    try:
        fetcher = build_fetcher(agent, project_id)
        table = fetcher.load_table()
    except Exception as exc:
        checks.append(_classify_failure("table", table_ref, exc))
        checks.extend(needs_table)
        return None
    checks.append(CheckResult("table", PASSED, table_ref, "The table exists."))

    source = agent.telemetry_ingestion_source
    schema_check = _check_schema(
        table.schema, source=source, table_ref=table_ref
    )
    checks.append(schema_check)
    if schema_check.status != PASSED:
        checks.append(
            CheckResult(
                "rows",
                SKIPPED,
                table_ref,
                f"Needs a table in the {source} format.",
            )
        )
        return None

    name = agent.observed_agent_name
    try:
        sessions = fetcher.count_scanned(
            name, MetricType.MULTI_TURN, start, end
        )
    except Exception as exc:
        checks.append(_classify_failure("rows", table_ref, exc))
        return None
    days = agent.data_lookback_window
    if sessions == 0:
        detail = _render_empty_window_detail(
            name, days, _count_agents(fetcher, start, end)
        )
        checks.append(CheckResult("rows", EMPTY, table_ref, detail))
        return None
    checks.append(
        CheckResult(
            "rows",
            PASSED,
            table_ref,
            f"{sessions} session(s) for {name} in the last {days} day(s).",
        )
    )
    return fetcher


def _check_atif_files(
    agent: ObservedAgentConfig,
    *,
    build_source: SourceFactory,
    start: dt.datetime,
    end: dt.datetime,
) -> list[CheckResult]:
    """Runs the `prefix` and `document` checks of an ``atif_files`` agent.

    Only a prefix that does not exist or cannot be listed refuses the attach.
    An empty window and a rejected document are reported without refusing,
    in words the operator can act on: a mistyped prefix or glob shows as an
    empty window, and ingestion records a rejected document as not ingested
    without stopping the sweep.

    Args:
        agent: How the agent would be observed.
        build_source: Builds the source an investigation would read, listing
            at most `MAX_LISTED_OBJECTS` objects.
        start: Start of the lookback window.
        end: End of the lookback window.

    Returns:
        The two results, in order.
    """
    target = agent.atif_uri
    days = agent.data_lookback_window
    try:
        source = build_source(agent)
        window_count = source.count_trajectories(start, end)
    except Exception as exc:
        return [
            _classify_atif_failure("prefix", target, exc),
            CheckResult(
                "document", SKIPPED, target, "Needs the prefix listed."
            ),
        ]
    count = window_count.count
    truncated = window_count.truncated
    if count == 0:
        among = (
            f" among the first {MAX_LISTED_OBJECTS} objects listed"
            if truncated
            else ""
        )
        picked = (
            f"atif_glob {agent.atif_glob!r}"
            if agent.atif_glob
            else f"the default rule ({ATIF_ROOT_RULE})"
        )
        return [
            CheckResult(
                "prefix",
                EMPTY,
                target,
                f"No ATIF documents found under {target} in the last {days} "
                f"day(s){among}; check the prefix and --atif-glob. Roots are "
                f"picked by {picked}",
            ),
            CheckResult(
                "document",
                SKIPPED,
                target,
                "Needs a root document in the window.",
            ),
        ]
    counted = (
        f"{count} root ATIF document(s) in the last {days} day(s) among the "
        f"first {MAX_LISTED_OBJECTS} objects listed; the prefix holds more "
        f"than {MAX_LISTED_OBJECTS} objects, which this check does not list."
        if truncated
        else f"{count} root ATIF document(s) in the last {days} day(s)."
    )
    prefix = CheckResult("prefix", PASSED, target, counted)
    return [prefix, _check_atif_document(source, start, end, count)]


def _check_atif_document(
    source: TrajectorySource,
    start: dt.datetime,
    end: dt.datetime,
    count: int,
) -> CheckResult:
    """Validates the window's root documents until one passes.

    Documents are loaded one at a time in key order, so that the same prefix
    gives the same answer on every attach, and at most
    `MAX_CHECKED_DOCUMENTS` of them. Validation is ingestion's. A document
    that cannot be read ends the check, because the read is what the check
    is for.

    Args:
        source: The source whose prefix was just listed.
        start: Start of the lookback window.
        end: End of the lookback window.
        count: How many root documents the listing found.

    Returns:
        `passed` for the first document ingestion would read; `denied` when
        reading one was refused; or `error` when one could not be read or
        ingestion would reject every checked document. None of them refuses
        the attach.
    """
    rejected: list[tuple[str, str]] = []
    try:
        keys = sorted(
            item.key for item in source.list_trajectory_keys(start, end, count)
        )
        for key in keys[:MAX_CHECKED_DOCUMENTS]:
            for document in source.load_trajectories([key]):
                result = _validate_root_document(document)
                if isinstance(result, CheckResult):
                    return _note_earlier_rejections(result, len(rejected))
                rejected.append(result)
    except Exception as exc:
        return _classify_atif_failure("document", "", exc)
    if not rejected:
        return CheckResult(
            "document",
            SKIPPED,
            "",
            "The window's root documents were gone when one was read.",
        )
    return _render_rejected_documents(rejected)


def _validate_root_document(
    document: LoadedDocument | FailedDocument,
) -> CheckResult | tuple[str, str]:
    """Validates one loaded root document as ingestion would.

    Args:
        document: The document, as the source loaded it.

    Returns:
        A `passed`, `denied` or read `error` result; or, for a document
        ingestion would reject, its target and the reason.
    """
    # A path under the prefix, which only its owner names; bounded because it
    # is file text.
    target = bound_text(document.source_uri or document.key)
    if isinstance(document, FailedDocument):
        reason = document.reason or LOAD_ERROR
        if reason == f"{READ_ERROR} 403":
            return CheckResult(
                "document", DENIED, target, "Reading the document was refused."
            )
        if reason.startswith(READ_ERROR):
            return CheckResult(
                "document",
                ERROR,
                target,
                f"Reading the document failed ({bound_text(reason)}).",
            )
        return target, reason
    try:
        validate_document(document.document)
    except DocumentRejectedError as exc:
        return target, exc.reason
    return CheckResult(
        "document",
        PASSED,
        target,
        "The document is an ATIF document AQuA reads.",
    )


def _note_earlier_rejections(result: CheckResult, rejected: int) -> CheckResult:
    """Adds to a passed result how many documents before it were rejected.

    Args:
        result: The result for the first document that was not rejected.
        rejected: How many documents checked before it were rejected.

    Returns:
        `result`, with a sentence on the rejected documents when it passed
        and there were any.
    """
    if result.status != PASSED or not rejected:
        return result
    return dataclasses.replace(
        result,
        detail=(
            f"{result.detail} {rejected} document(s) checked before it were "
            "rejected; investigations record them as not ingested."
        ),
    )


def _render_rejected_documents(
    rejected: Sequence[tuple[str, str]],
) -> CheckResult:
    """Explains checked root documents that ingestion would all reject.

    Args:
        rejected: Each checked document's target and the reason ingestion
            rejects it, as ingestion stores it, in the order checked.

    Returns:
        The `document` check's `error` result, which does not refuse the
        attach, naming the first document and its reason.
    """
    target, reason = rejected[0]
    return CheckResult(
        "document",
        ERROR,
        target,
        f"{len(rejected)} of {len(rejected)} checked documents were rejected; "
        f"the first because {bound_text(reason, MAX_REJECTION_CHARS)}. "
        "Investigations record such a document as not ingested and read the "
        "others. If the prefix holds other files named like roots, pick the "
        "roots with --atif-glob.",
    )


def _classify_atif_failure(
    name: str, target: str, exc: Exception
) -> CheckResult:
    """Turns a failed read of ATIF files into a check result.

    Args:
        name: Which check failed.
        target: What it read.
        exc: What the read raised: an `ObjectReadError` from the source, or a
            `ValueError` for an `atif_uri` or `atif_glob` the source refuses.

    Returns:
        `missing` for a prefix that does not exist, `denied` for a refused
        read, and `error` for anything else.
    """
    if isinstance(exc, ObjectReadError):
        if exc.status == "404":
            return CheckResult(name, MISSING, target, str(exc))
        if exc.status == "403":
            return CheckResult(name, DENIED, target, str(exc))
    if isinstance(exc, ValueError):
        return CheckResult(name, ERROR, target, str(exc))
    return _classify_failure(name, target, exc)


def _check_schema(
    columns: Sequence[bigquery.SchemaField], *, source: str, table_ref: str
) -> CheckResult:
    """Checks that the table's columns satisfy the source's required schema.

    Args:
        columns: The table's columns, from its metadata.
        source: The agent's telemetry source.
        table_ref: Target table reference for the result.

    Returns:
        `passed` when `columns` satisfies the source's schema; `mismatch`
        naming the mismatches and any other matching sources otherwise.
    """
    mismatches = list_schema_mismatches(
        columns, load_required_schema(_SCHEMA_FILES[source])
    )
    if not mismatches:
        return CheckResult(
            "schema",
            PASSED,
            table_ref,
            f"The table has the columns {source} ingestion reads.",
        )
    matching = _list_matching_sources(columns)
    listed = "; ".join(
        f"{path} is {mismatch}" for path, mismatch in mismatches.items()
    )
    detail = f"The table is not in the {source} format: {listed}."
    if matching:
        detail += f" It has the {' and '.join(matching)} columns."
    missing = {
        path for path, mismatch in mismatches.items() if mismatch == "missing"
    }
    # The plugin cannot leave out any other column, so a table with any other
    # problem is not one it wrote with a denylist.
    if (
        source == BigQueryFetcher.TELEMETRY_SOURCE
        and missing == mismatches.keys()
        and missing <= _DENYLISTABLE_COLUMNS
    ):
        detail += (
            f" Remove {' and '.join(sorted(missing))} from the BigQuery Agent "
            "Analytics plugin's payload_column_denylist, and the plugin adds "
            f"{'it' if len(missing) == 1 else 'them'} back to its table."
        )
    return CheckResult(
        "schema", MISMATCH, table_ref, detail, matching_sources=matching
    )


def _list_matching_sources(
    columns: Sequence[bigquery.SchemaField],
) -> tuple[str, ...]:
    """Lists the telemetry sources whose required schema `columns` satisfies.

    Args:
        columns: A table's columns, from its metadata.

    Returns:
        The sources, sorted.
    """
    return tuple(
        source
        for source, file_name in sorted(_SCHEMA_FILES.items())
        if not list_schema_mismatches(columns, load_required_schema(file_name))
    )


def _count_agents(
    fetcher: BigQueryJobFetcher, start: dt.datetime, end: dt.datetime
) -> dict[str, int] | None:
    """Counts the sessions in the window per agent name, to explain an empty one.

    Args:
        fetcher: Telemetry fetcher whose table was just read.
        start: Start of the lookback window.
        end: End of the lookback window.

    Returns:
        Session counts keyed by agent name, or None when they could not be
        taken. The `rows` check already has its answer, so a failure here only
        loses detail.
    """
    try:
        return fetcher.count_by_agent(MetricType.MULTI_TURN, start, end)
    except Exception:
        logger.warning(
            "access check: counting sessions per agent failed", exc_info=True
        )
        return None


def _render_empty_window_detail(
    agent_name: str, days: int, present: Mapping[str, int] | None
) -> str:
    """Explains a window with no sessions for the agent, naming what the table holds.

    Args:
        agent_name: Agent the attach names.
        days: Length of the lookback window.
        present: Session counts per agent name the window does hold, from
            `BaseFetcher.count_by_agent`, or None when they could not be taken.

    Returns:
        The `rows` check's detail.
    """
    head = f"No sessions for {agent_name} in the last {days} day(s)."
    if present is None:
        return (
            f"{head} A new agent may have had no traffic yet; if it has, check the "
            "agent name."
        )
    if not present:
        return (
            f"{head} No agent recorded any there: either the agent served no "
            "traffic, or it does not export to this table."
        )
    names = ", ".join(f"'{name}' ({count})" for name, count in present.items())
    busiest = (
        f" (the {len(present)} busiest)"
        if len(present) >= AGENT_COUNT_LIMIT
        else ""
    )
    return (
        f"{head} Agents with sessions there{busiest}: {names}. If one of them is "
        "this agent, attach it under that name."
    )


def _check_payload(
    fetcher: BigQueryJobFetcher | None,
    agent_name: str,
    *,
    source: str,
    payload_bucket: str,
    start: dt.datetime,
    end: dt.datetime,
    project_id: str,
    storage_client_factory: StorageClientFactory,
) -> CheckResult:
    """Reads one payload object the agent's telemetry points at.

    Reads the object's metadata, which takes the same `storage.objects.get`
    permission as its content, without downloading a payload of any size. With
    no reference to read, tests that permission on `payload_bucket` instead.

    Args:
        fetcher: Telemetry fetcher, when the agent has rows in the window.
        agent_name: Agent the attach names.
        source: The agent's telemetry source.
        payload_bucket: Bucket the agent uploads to; empty if unknown.
        start: Start of the lookback window.
        end: End of the lookback window.
        project_id: AQuA's project, for the GCS client.
        storage_client_factory: Builds the GCS client.

    Returns:
        The `payload` check's result.
    """
    # The fetcher is built for `source`, so the source alone says whether its
    # ingestion follows references, rows or not.
    if not _FOLLOWS_PAYLOAD_REFS.get(source, False):
        return CheckResult(
            "payload",
            SKIPPED,
            "",
            "Ingestion reads this source's content from the table itself, so no "
            "payload bucket needs to be readable.",
        )
    sample_ref, reason = None, "Needs the agent's rows."
    if fetcher is not None:
        try:
            sample_ref = fetcher.get_payload_ref(agent_name, start, end)
            reason = "The agent's telemetry in the window carries no payload reference to read."
        except Exception as exc:
            # The rows were just read, so a failure here is not the table's. The
            # `log_view` check reports a denied log read on its own.
            logger.warning(
                "access check: sampling a payload reference failed",
                exc_info=True,
            )
            reason = f"Could not look up a payload reference: {_extract_message(exc)}"
    if not sample_ref:
        if not payload_bucket:
            return CheckResult("payload", SKIPPED, "", reason)
        return _check_payload_bucket(
            payload_bucket,
            reason,
            project_id=project_id,
            storage_client_factory=storage_client_factory,
        )
    parsed = urlparse(sample_ref)
    if parsed.scheme != "gs" or not parsed.netloc:
        return CheckResult(
            "payload",
            ERROR,
            sample_ref,
            "The payload reference is not a gs:// URI.",
        )
    try:
        client = storage_client_factory(project_id)
        client.bucket(parsed.netloc).blob(parsed.path.lstrip("/")).reload()
    except api_exceptions.NotFound:
        return CheckResult(
            "payload",
            ERROR,
            sample_ref,
            "The object the agent's telemetry points at does not exist.",
        )
    except Exception as exc:
        return _classify_failure("payload", sample_ref, exc)
    return CheckResult(
        "payload", PASSED, sample_ref, "The payload object is readable."
    )


def _check_payload_bucket(
    bucket: str,
    reason: str,
    *,
    project_id: str,
    storage_client_factory: StorageClientFactory,
) -> CheckResult:
    """Tests whether this process may read objects in the payload bucket.

    `testIamPermissions` needs no permission of its own, so it answers for a
    bucket this process cannot otherwise touch, and it reads no object. It
    answers whether the bucket's IAM policy allows the read, not whether a read
    succeeds: object ACLs, VPC Service Controls and requester-pays settings are
    not reflected.

    Args:
        bucket: The bucket's name.
        reason: Why no payload object was read instead.
        project_id: AQuA's project, for the GCS client.
        storage_client_factory: Builds the GCS client.

    Returns:
        `passed`, `denied` or `error` on ``gs://<bucket>``, which a denied
        result's grant names. A bucket that does not exist is an `error`
        rather than `missing`, so it does not refuse the attach.
    """
    target = f"gs://{bucket}"
    try:
        client = storage_client_factory(project_id)
        held = client.bucket(bucket).test_iam_permissions([_OBJECT_READ])
    except api_exceptions.NotFound:
        return CheckResult(
            "payload",
            ERROR,
            target,
            f"{reason} The bucket the agent uploads to does not exist.",
        )
    except Exception as exc:
        return _classify_failure("payload", target, exc)
    if _OBJECT_READ in held:
        return CheckResult(
            "payload",
            PASSED,
            target,
            f"{reason} Objects in the bucket the agent uploads to are readable.",
        )
    return CheckResult(
        "payload",
        DENIED,
        target,
        f"{reason} Objects in the bucket the agent uploads to are not readable.",
    )


def _check_log_view(
    project_id: str, start: dt.datetime, log_fetcher_factory: LogFetcherFactory
) -> CheckResult:
    """Reads an entry through the log view `cloud_ops` ingestion reads.

    Args:
        project_id: Project whose logs hold the agent's message content.
        start: Start of the lookback window.
        log_fetcher_factory: Builds the Cloud Logging reader.

    Returns:
        The `log_view` check's result.
    """
    target = f"projects/{project_id}"
    try:
        found = log_fetcher_factory(project_id).has_entries(start)
    except Exception as exc:
        return _classify_failure("log_view", target, exc)
    if not found:
        return CheckResult(
            "log_view",
            EMPTY,
            target,
            "The log view is readable, but holds no entries.",
        )
    return CheckResult("log_view", PASSED, target, "The log view is readable.")


def _classify_failure(name: str, target: str, exc: Exception) -> CheckResult:
    """Turns a failed read into a check result.

    Args:
        name: Which check failed.
        target: What it read.
        exc: What the read raised.

    Returns:
        `missing` for a resource that does not exist, `denied` for a refused
        read, and `error` for anything else.
    """
    message = getattr(exc, "message", "") or str(exc)
    if isinstance(exc, api_exceptions.NotFound):
        return CheckResult(name, MISSING, target, message)
    if isinstance(exc, api_exceptions.Forbidden):
        return CheckResult(name, DENIED, target, message)
    logger.warning("access check: %s on %s failed", name, target, exc_info=True)
    return CheckResult(name, ERROR, target, _extract_message(exc))


def _extract_message(exc: Exception) -> str:
    """Extracts a one-line description of a failure for the operator.

    Args:
        exc: What a read raised.

    Returns:
        The exception's type and message.
    """
    return f"{type(exc).__name__}: {getattr(exc, 'message', '') or exc}"


def resolve_service_account() -> str:
    """Resolves the service account this process runs as.

    On Agent Runtime the credentials come from the metadata server, which names
    the account only once they are refreshed.

    Returns:
        The account's email, or an empty string for credentials that are not a
        service account's (a user's, in a standalone run) or cannot be read.
    """
    try:
        credentials, _ = google.auth.default(scopes=_SCOPES)
        email = getattr(credentials, "service_account_email", "")
        if email == "default":
            credentials.refresh(google.auth.transport.requests.Request())
            email = getattr(credentials, "service_account_email", "")
    except Exception:
        logger.warning(
            "access check: resolving the service account failed", exc_info=True
        )
        return ""
    return "" if email in (None, "default") else str(email)


def _create_default_fetcher(
    agent: ObservedAgentConfig,
    project_id: str,
    *,
    selector_sql: str = "",
    selector_ai_model: str = "",
) -> BigQueryJobFetcher:
    """Builds the fetcher an investigation of `agent` would use.

    Args:
        agent: How the agent would be observed.
        project_id: AQuA's project, which runs the query jobs.
        selector_sql: Selector to set, for `precheck_selector`; empty for the
            reads of `check_access`, whose row count would otherwise run a
            selector nothing has prechecked.
        selector_ai_model: Model substituted into the selector's `AI.IF`
            calls.

    Returns:
        The fetcher for the agent's telemetry source, with no trajectory
        recorder: the check samples nothing.

    Raises:
        ValueError: If the source has no telemetry table (``atif_files``).
    """
    dataset, table = agent.telemetry_dataset, agent.telemetry_table
    location = agent.telemetry_location
    source = agent.telemetry_ingestion_source
    owner = agent.observed_project_id
    if source == "big_query":
        return BigQueryFetcher(
            project_id=project_id,
            dataset=dataset,
            table=table,
            location=location,
            observed_project_id=owner,
            selector_sql=selector_sql,
            selector_ai_model=selector_ai_model,
        )
    reader = GcsClientReader(_create_default_storage_client(project_id))
    if source == "cloud_ops":
        return CloudOpsFetcher(
            project_id=project_id,
            dataset=dataset,
            table=table,
            location=location,
            observed_project_id=owner,
            gcs_reader=reader,
            selector_sql=selector_sql,
            selector_ai_model=selector_ai_model,
        )
    if source == "cloud_logging":
        return CloudLoggingFetcher(
            project_id=project_id,
            dataset=dataset,
            table=table,
            location=location,
            observed_project_id=owner,
            gcs_reader=reader,
            selector_sql=selector_sql,
            selector_ai_model=selector_ai_model,
        )
    raise ValueError(
        f"{source} has no telemetry table; its reads go through "
        "_create_default_source."
    )


def _create_default_source(agent: ObservedAgentConfig) -> TrajectorySource:
    """Builds the `TrajectorySource` an investigation of `agent` would read.

    Args:
        agent: How the agent would be observed, with an ``atif_files`` source.

    Returns:
        An `AtifFileSource` over `agent.atif_uri`, on this process's
        credentials, that lists at most `MAX_LISTED_OBJECTS` objects.

    Raises:
        ValueError: If `atif_uri` or `atif_glob` is not valid.
    """
    return AtifFileSource(
        agent.atif_uri,
        atif_glob=agent.atif_glob or None,
        max_listed_objects=MAX_LISTED_OBJECTS,
    )


def _create_default_storage_client(project_id: str) -> storage.Client:
    """Builds the GCS client the payload check reads with.

    Args:
        project_id: AQuA's project.

    Returns:
        A storage client on this process's credentials.
    """
    return clients.create_storage_client(project_id)


def _create_default_log_fetcher(project_id: str) -> LogFetcher:
    """Builds the Cloud Logging reader the log view check reads with.

    Args:
        project_id: Project whose logs `cloud_ops` ingestion reads.

    Returns:
        A log fetcher on this process's credentials.
    """
    return LogFetcher(project_id)
