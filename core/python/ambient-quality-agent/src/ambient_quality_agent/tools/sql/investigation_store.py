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

"""Cloud SQL implementation of `InvestigationStore`."""

from __future__ import annotations

import datetime as dt
import json
import logging
from typing import TYPE_CHECKING, Any

from ambient_quality_agent.tools.investigations.models import (
    DEPLOYMENT_TRIGGER_TYPES,
    EVENTS_FIELD,
    NON_AMBIENT_TRIGGER_TYPES,
    STAGE_EVENT_SOURCE,
    CustomOverrides,
    Investigation,
    InvestigationCounters,
    InvestigationEvent,
)
from ambient_quality_agent.tools.investigations.store import (
    DEFAULT_LIST_LIMIT,
    IN_FLIGHT_HORIZON_HOURS,
)
from ambient_quality_agent.tools.sql.schema import investigations
from ambient_quality_shared.models import (
    IN_FLIGHT_STATUSES,
    InvestigationStatus,
)
from sqlalchemy import (
    BigInteger,
    cast,
    func,
    literal,
    literal_column,
    select,
    update,
)
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.dialects.postgresql import insert as pg_insert

if TYPE_CHECKING:
    from collections.abc import Sequence

    from sqlalchemy import Engine

logger = logging.getLogger(__name__)

_TAKEOVER_STATUSES = (InvestigationStatus.SCHEDULED, InvestigationStatus.FAILED)
"""Statuses of an existing investigation a new delivery of its trigger may take over."""

_COUNTER_FIELDS = tuple(InvestigationCounters.model_fields.keys())

_LIST_COLUMNS = tuple(
    c for c in investigations.c if c.name != "effective_config"
)
"""Columns `list_recent` reads. The config snapshot is only read back for a
single investigation, by the job that runs it, so lists leave it out, as
`BigQueryInvestigationStore` does."""


def _build_counter_expr(name: str) -> Any:
    """Build a SQL expression reading one counter from `counters` as an integer.

    Args:
        name: `InvestigationCounters` field name, the key it is stored under.

    Returns:
        Expression that is 0 when the key is missing.
    """
    return func.coalesce(
        cast(investigations.c.counters[name].astext, BigInteger), 0
    )


def _parse_iso_datetime(value: str | None) -> dt.datetime | None:
    """Parse an ISO 8601 timestamp string into a UTC-aware datetime.

    Args:
        value: ISO 8601 string or `None`.

    Returns:
        UTC-aware `datetime`, or `None` if `value` is empty or `None`.
    """
    if not value:
        return None
    parsed = dt.datetime.fromisoformat(value)
    if parsed.tzinfo is None:
        return parsed.replace(tzinfo=dt.UTC)
    return parsed.astimezone(dt.UTC)


def _format_datetime(value: dt.datetime | None) -> str | None:
    """Format a datetime as an ISO 8601 string.

    Args:
        value: Datetime value or `None`.

    Returns:
        ISO 8601 string, or `None`.
    """
    return value.isoformat() if value is not None else None


def _strip_summary_events(
    summary: dict[str, Any] | None,
) -> dict[str, Any] | None:
    """Drop the `events` key from an investigation summary before it is stored.

    Events live in the `progress` and `warnings` columns; a copy in the summary
    would leak the full event log into `list_recent`, which reads no events.

    Args:
        summary: Summary as produced by the job.

    Returns:
        The summary without `events`, or None when there is no summary.
    """
    if summary is None:
        return None
    return {k: v for k, v in summary.items() if k != EVENTS_FIELD}


def _format_progress_text(progress: Any) -> str:
    """Format a stored `progress` payload for `InvestigationEvent.text`.

    Plain-text stage events are wrapped as `{"text": ..., "updated_at": ...}`
    on write; unwrap them so callers receive the original string back.

    Args:
        progress: Stored JSONB progress payload.

    Returns:
        Original plain-text message or JSON-serialized progress dict.
    """
    if (
        isinstance(progress, dict)
        and set(progress.keys()) <= {"text", "updated_at"}
        and isinstance(progress.get("text"), str)
    ):
        return progress["text"]
    return json.dumps(progress)


def _row_to_investigation(
    row: Any, *, include_events: bool = False
) -> Investigation:
    """Convert a SQLAlchemy row from `aqa.investigations` to an `Investigation`.

    Args:
        row: Result row from `aqa.investigations`.
        include_events: Whether to project stored `warnings` and in-flight
            `progress` into `Investigation.events`.

    Returns:
        Reconstructed `Investigation` model.
    """
    counters = (
        InvestigationCounters.model_validate(row.counters)
        if row.counters
        else InvestigationCounters()
    )
    overrides = (
        CustomOverrides.model_validate(row.custom_overrides)
        if row.custom_overrides
        else None
    )
    events: list[InvestigationEvent] = []
    if include_events:
        for entry in row.warnings or []:
            if isinstance(entry, dict):
                events.append(
                    InvestigationEvent(
                        investigation_id=row.investigation_id,
                        created_at=str(
                            entry.get("created_at")
                            or row.updated_at.isoformat()
                        ),
                        text=str(entry.get("text") or ""),
                        source=entry.get("source"),
                    )
                )
        if row.progress and row.status in {s.value for s in IN_FLIGHT_STATUSES}:
            events.append(
                InvestigationEvent(
                    investigation_id=row.investigation_id,
                    created_at=str(
                        row.progress.get("updated_at")
                        or row.updated_at.isoformat()
                    ),
                    text=_format_progress_text(row.progress),
                    source=STAGE_EVENT_SOURCE,
                )
            )
    return Investigation(
        investigation_id=row.investigation_id,
        observed_agent_key=row.observed_agent_key,
        status=InvestigationStatus(row.status),
        trigger_type=row.trigger_type,
        dry_run=bool(row.dry_run),
        window_start=_format_datetime(row.window_start),
        window_end=_format_datetime(row.window_end),
        due_at=_format_datetime(row.due_at),
        finished_at=_format_datetime(row.finished_at),
        created_at=row.created_at.isoformat(),
        updated_at=row.updated_at.isoformat(),
        budget_per_metric=row.budget_per_metric or 0,
        job_name=row.job_name,
        idempotency_key=row.idempotency_key,
        error=row.error,
        metrics=row.metrics or {},
        custom_overrides=overrides,
        effective_config=row._mapping.get("effective_config") or {},
        summary=row.summary,
        counters=counters,
        events=events,
    )


def _build_trigger_filters(ambient: bool | None) -> list[Any]:
    """Build the condition that keeps one class of trigger types.

    Mirrors `matches_trigger_class`: a missing `trigger_type` is ambient.

    Args:
        ambient: True to keep ambient investigations only, False to keep those
            of `NON_AMBIENT_TRIGGER_TYPES` only, None to keep all.

    Returns:
        Conditions to AND together; empty when `ambient` is None.
    """
    if ambient is None:
        return []
    on_demand = func.coalesce(investigations.c.trigger_type, "").in_(
        sorted(NON_AMBIENT_TRIGGER_TYPES)
    )
    return [~on_demand if ambient else on_demand]


class SqlInvestigationStore:
    """PostgreSQL-backed implementation of `InvestigationStore`.

    Stores one row per investigation (upserted in place), keeps live stage
    progress in `progress` JSONB and diagnostic messages in `warnings` JSONB,
    and deduplicates trigger deliveries by the investigation ID they share
    (`create_if_new`).
    """

    def __init__(self, engine: Engine, observed_agent_key: str = "") -> None:
        """Initialize the store, optionally scoped to one observed agent.

        Args:
            engine: Process-wide SQLAlchemy Engine.
            observed_agent_key: Agent key to scope agent-level queries, or
                empty string for cross-agent queries.
        """
        self._engine = engine
        self._agent_key = observed_agent_key

    def append(self, record: Investigation) -> Investigation:
        """Upsert an investigation row, restamping `updated_at`.

        Args:
            record: Investigation state to persist.

        Returns:
            The stored `Investigation` with its refreshed `updated_at`.
        """
        stamped, stmt, updates = self._build_upsert(record)
        with self._engine.begin() as conn:
            conn.execute(
                stmt.on_conflict_do_update(
                    index_elements=[investigations.c.investigation_id],
                    set_=updates,
                )
            )
        return stamped

    def create_if_new(self, record: Investigation) -> bool:
        """Stores a new investigation, unless its trigger already created it.

        One statement: insert the row, or update the existing row only while
        it is ``scheduled`` or ``failed``. Of several deliveries of a trigger,
        which share one ID, only the first gets a row back.

        Args:
            record: The new investigation, with its final ID.

        Returns:
            True when `record` was stored; False when an investigation with its
            ID exists and is neither ``scheduled`` nor ``failed``, so this is a
            repeated delivery of its trigger.
        """
        _, stmt, updates = self._build_upsert(record)
        stmt = stmt.on_conflict_do_update(
            index_elements=[investigations.c.investigation_id],
            set_=updates,
            where=investigations.c.status.in_(
                [s.value for s in _TAKEOVER_STATUSES]
            ),
        ).returning(investigations.c.investigation_id)
        with self._engine.begin() as conn:
            return conn.execute(stmt).first() is not None

    def _build_upsert(
        self, record: Investigation
    ) -> tuple[Investigation, Any, dict[str, Any]]:
        """Build the insert of a row and the columns an update of it rewrites.

        Args:
            record: Investigation state to persist.

        Returns:
            Tuple of (the record with its new `updated_at`, the insert
            statement, the columns to set when the row already exists).
        """
        now = dt.datetime.now(dt.UTC)
        stamped = record.model_copy(update={"updated_at": now.isoformat()})
        created_at = _parse_iso_datetime(stamped.created_at) or now
        counters_json = stamped.counters.model_dump(by_alias=False)
        overrides_json = (
            stamped.custom_overrides.model_dump(by_alias=False)
            if stamped.custom_overrides is not None
            else None
        )

        stmt = pg_insert(investigations).values(
            investigation_id=stamped.investigation_id,
            observed_agent_key=stamped.observed_agent_key or self._agent_key,
            status=str(stamped.status),
            trigger_type=stamped.trigger_type,
            dry_run=stamped.dry_run,
            window_start=_parse_iso_datetime(stamped.window_start),
            window_end=_parse_iso_datetime(stamped.window_end),
            due_at=_parse_iso_datetime(stamped.due_at),
            finished_at=_parse_iso_datetime(stamped.finished_at),
            created_at=created_at,
            updated_at=now,
            budget_per_metric=stamped.budget_per_metric,
            job_name=stamped.job_name,
            idempotency_key=stamped.idempotency_key,
            error=stamped.error,
            metrics=stamped.metrics or None,
            custom_overrides=overrides_json,
            effective_config=stamped.effective_config or None,
            summary=_strip_summary_events(stamped.summary),
            counters=counters_json,
        )
        updates = {
            name: stmt.excluded[name]
            for name in (
                "status",
                "trigger_type",
                "dry_run",
                "window_start",
                "window_end",
                "due_at",
                "finished_at",
                "updated_at",
                "budget_per_metric",
                "job_name",
                "idempotency_key",
                "error",
                "metrics",
                "custom_overrides",
                "effective_config",
                "summary",
                "counters",
            )
        }
        return stamped, stmt, updates

    def append_event(
        self, investigation_id: str, text: str, *, source: str = ""
    ) -> None:
        """Record an `InvestigationStore` event as progress or a warning.

        Stage events (`source == STAGE_EVENT_SOURCE`) update `progress`; every
        other event is logged to Cloud Logging and appended to `warnings`.

        Args:
            investigation_id: Investigation identifier.
            text: JSON stage payload or diagnostic message text.
            source: Emitting workflow node or `STAGE_EVENT_SOURCE`.
        """
        if source == STAGE_EVENT_SOURCE:
            try:
                payload = json.loads(text)
            except ValueError:
                payload = None
            self.save_progress(
                investigation_id,
                payload if isinstance(payload, dict) else {"text": text},
            )
            return
        logger.info(
            "[investigation_id=%s] [%s] %s",
            investigation_id,
            source or "event",
            text,
        )
        self.append_warning(investigation_id, text, source=source)

    def save_progress(
        self, investigation_id: str, progress: dict[str, Any]
    ) -> None:
        """Replace the investigation's live stage progress.

        Only the newest progress matters, so it overwrites the previous one.
        Ignored once the investigation is no longer `pending` or `running`, so
        a late keep-alive cannot revive a finished sweep's progress bar.

        Args:
            investigation_id: Investigation identifier.
            progress: Stage and counts so far; `updated_at` is stamped on it.
        """
        now = dt.datetime.now(dt.UTC)
        stmt = (
            update(investigations)
            .where(
                investigations.c.investigation_id == investigation_id,
                investigations.c.status.in_(
                    [s.value for s in IN_FLIGHT_STATUSES]
                ),
            )
            .values(
                progress={**progress, "updated_at": now.isoformat()},
                updated_at=now,
            )
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)

    def append_warning(
        self, investigation_id: str, text: str, *, source: str = ""
    ) -> None:
        """Append a user-facing warning to the investigation's `warnings`.

        One `UPDATE` appends the entry, so concurrent writers never overwrite
        each other's warnings. A missing investigation is ignored.

        Args:
            investigation_id: Investigation identifier.
            text: Warning text shown in the dashboard.
            source: Emitting workflow node or component.
        """
        now = dt.datetime.now(dt.UTC)
        entry = {
            "source": source or None,
            "text": text,
            "created_at": now.isoformat(),
        }
        stmt = (
            update(investigations)
            .where(investigations.c.investigation_id == investigation_id)
            .values(
                warnings=func.coalesce(
                    investigations.c.warnings, literal([], JSONB)
                ).op("||")(literal([entry], JSONB)),
                updated_at=now,
            )
        )
        with self._engine.begin() as conn:
            conn.execute(stmt)

    def get(
        self, investigation_id: str, *, include_events: bool = True
    ) -> Investigation | None:
        """Load an investigation by ID.

        Args:
            investigation_id: Investigation identifier.
            include_events: Whether to project `warnings` and in-flight
                `progress` into `Investigation.events`.

        Returns:
            The `Investigation`, or `None` if not found.
        """
        stmt = select(investigations).where(
            investigations.c.investigation_id == investigation_id
        )
        with self._engine.connect() as conn:
            row = conn.execute(stmt).first()
        if row is None:
            return None
        return _row_to_investigation(row, include_events=include_events)

    def list_recent(
        self,
        *,
        status: InvestigationStatus | None = None,
        limit: int = DEFAULT_LIST_LIMIT,
        window_start: str | None = None,
        window_end: str | None = None,
    ) -> list[Investigation]:
        """List the most recent investigations ordered oldest first, without events.

        Args:
            status: Optional investigation status filter.
            limit: Maximum number of investigations to return.
            window_start: Optional inclusive ISO lower bound on `window_end`.
            window_end: Optional inclusive ISO upper bound on `window_end`.

        Returns:
            List of `Investigation` records ordered oldest first.
        """
        stmt = select(*_LIST_COLUMNS)
        if self._agent_key:
            stmt = stmt.where(
                investigations.c.observed_agent_key == self._agent_key
            )
        if status is not None:
            stmt = stmt.where(investigations.c.status == str(status))
        if start_dt := _parse_iso_datetime(window_start):
            stmt = stmt.where(investigations.c.window_end >= start_dt)
        if end_dt := _parse_iso_datetime(window_end):
            stmt = stmt.where(investigations.c.window_end <= end_dt)
        stmt = stmt.order_by(investigations.c.created_at.desc()).limit(limit)
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [
            _row_to_investigation(row, include_events=False)
            for row in reversed(rows)
        ]

    def list_recent_page(
        self,
        *,
        statuses: Sequence[InvestigationStatus] | None = None,
        limit: int = DEFAULT_LIST_LIMIT,
        offset: int = 0,
        window_start: str | None = None,
        window_end: str | None = None,
    ) -> tuple[list[Investigation], int]:
        """List one page of investigations, without events, and count all that match.

        Pages run from the newest investigation to the oldest, by `created_at`
        and then by ID, so investigations created at one instant keep one order
        across pages. The count runs first and the page second, with a plain
        `LIMIT`, so PostgreSQL reads only the rows of the page; an empty page
        skips the second query.

        Args:
            statuses: Optional statuses to keep; None or empty keeps every status.
            limit: Maximum number of investigations to return; zero or less
                returns none.
            offset: Number of matching investigations to skip, newest first.
            window_start: Optional inclusive ISO lower bound on `window_end`.
            window_end: Optional inclusive ISO upper bound on `window_end`.

        Returns:
            Tuple of (the page ordered oldest first, the number of matching
            investigations across all pages).
        """
        filters = self._build_scope_filters(window_start, window_end)
        if statuses:
            filters.append(
                investigations.c.status.in_([str(s) for s in statuses])
            )
        offset = max(offset, 0)
        count_stmt = (
            select(func.count()).select_from(investigations).where(*filters)
        )
        page_stmt = (
            select(*_LIST_COLUMNS)
            .where(*filters)
            .order_by(
                investigations.c.created_at.desc(),
                investigations.c.investigation_id.desc(),
            )
            .limit(limit)
            .offset(offset)
        )
        with self._engine.connect() as conn:
            total = int(conn.execute(count_stmt).scalar_one())
            if limit <= 0 or offset >= total:
                return [], total
            rows = conn.execute(page_stmt).all()
        page = [
            _row_to_investigation(row, include_events=False)
            for row in reversed(rows)
        ]
        return page, total

    def list_latest_stage_events(
        self, investigation_ids: Sequence[str]
    ) -> list[InvestigationEvent]:
        """Read the latest stage progress for each requested investigation ID.

        Args:
            investigation_ids: Investigation identifiers to inspect.

        Returns:
            List of `InvestigationEvent` objects with `source=STAGE_EVENT_SOURCE`.
        """
        ids = [i for i in investigation_ids if i]
        if not ids:
            return []
        stmt = select(
            investigations.c.investigation_id,
            investigations.c.progress,
            investigations.c.updated_at,
        ).where(
            investigations.c.investigation_id.in_(ids),
            investigations.c.progress.is_not(None),
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [
            InvestigationEvent(
                investigation_id=row.investigation_id,
                created_at=str(
                    row.progress.get("updated_at") or row.updated_at.isoformat()
                ),
                text=_format_progress_text(row.progress),
                source=STAGE_EVENT_SOURCE,
            )
            for row in rows
        ]

    def sum_counters(
        self,
        *,
        window_start: str | None = None,
        window_end: str | None = None,
        ambient: bool | None = None,
    ) -> tuple[dict[str, int], dict[str, str | None]]:
        """Sum investigation counters across rows matching the window.

        Sums in the database, as `BigQueryInvestigationStore` does; a counter
        missing from a row's `counters` counts as 0.

        Args:
            window_start: Optional inclusive ISO lower bound on `window_end`.
            window_end: Optional inclusive ISO upper bound on `window_end`.
            ambient: True to sum ambient investigations only, False to sum
                those of `NON_AMBIENT_TRIGGER_TYPES` only, None to sum all.
                The covered span follows the same filter.

        Returns:
            Tuple of `(totals, span)` where `totals` contains `investigations`
            and every `InvestigationCounters` field, and `span` holds `start`
            and `end` timestamps.
        """
        stmt = select(
            func.count().label("investigations"),
            func.min(investigations.c.window_end).label("covered_start"),
            func.max(investigations.c.window_end).label("covered_end"),
            *(
                func.coalesce(func.sum(_build_counter_expr(name)), 0).label(
                    name
                )
                for name in _COUNTER_FIELDS
            ),
        ).where(
            *self._build_scope_filters(window_start, window_end),
            *_build_trigger_filters(ambient),
        )
        with self._engine.connect() as conn:
            row = conn.execute(stmt).one()
        totals = {
            name: int(row._mapping[name])
            for name in ("investigations", *_COUNTER_FIELDS)
        }
        return totals, {
            "start": _format_datetime(row.covered_start),
            "end": _format_datetime(row.covered_end),
        }

    def sum_counters_by_day(
        self,
        *,
        window_start: str | None = None,
        window_end: str | None = None,
        ambient: bool | None = None,
    ) -> list[dict[str, int | str]]:
        """Sum investigation counters grouped by UTC day of `window_end`.

        Groups in the database, as `BigQueryInvestigationStore` does. Rows
        without a `window_end` are left out rather than bucketed under an
        arbitrary day; `unmeasured` counts investigations whose counters are
        all zero, and `investigations_done` and `investigations_failed` count
        those whose status is ``done`` or ``failed``.

        Args:
            window_start: Optional inclusive ISO lower bound on `window_end`.
            window_end: Optional inclusive ISO upper bound on `window_end`.
            ambient: True to count ambient investigations only, False to count
                those of `NON_AMBIENT_TRIGGER_TYPES` only, None to count all.
                A day with no investigation of the class is absent.

        Returns:
            Chronological list of daily counter dictionaries.
        """
        # The time zone is inlined so SELECT and GROUP BY are one expression;
        # as bind parameters Postgres would see two different ones.
        day = func.date(
            func.timezone(literal_column("'UTC'"), investigations.c.window_end)
        )
        measured = sum(
            (_build_counter_expr(name) for name in _COUNTER_FIELDS),
            start=literal(0),
        )
        stmt = (
            select(
                day.label("day"),
                func.count().label("investigations"),
                func.count().filter(measured == 0).label("unmeasured"),
                func.count()
                .filter(
                    investigations.c.status == InvestigationStatus.DONE.value
                )
                .label("investigations_done"),
                func.count()
                .filter(
                    investigations.c.status == InvestigationStatus.FAILED.value
                )
                .label("investigations_failed"),
                *(
                    func.coalesce(func.sum(_build_counter_expr(name)), 0).label(
                        name
                    )
                    for name in _COUNTER_FIELDS
                ),
            )
            .where(
                investigations.c.window_end.is_not(None),
                *self._build_scope_filters(window_start, window_end),
                *_build_trigger_filters(ambient),
            )
            .group_by(day)
            .order_by(day)
        )
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [
            {
                "day": row.day.isoformat(),
                **{
                    name: int(row._mapping[name])
                    for name in (
                        "investigations",
                        "unmeasured",
                        "investigations_done",
                        "investigations_failed",
                        *_COUNTER_FIELDS,
                    )
                },
            }
            for row in rows
        ]

    def list_deployment_timestamps(
        self,
        *,
        window_start: str | None = None,
        window_end: str | None = None,
    ) -> list[str]:
        """List deployment timestamps recorded by update-triggered checks.

        Reads `created_at` rather than `window_end`, so a delayed or pending
        post-deployment check still lands on the day of the deployment.

        Args:
            window_start: Optional inclusive ISO lower bound on `created_at`.
            window_end: Optional inclusive ISO upper bound on `created_at`.

        Returns:
            Chronologically sorted UTC ISO 8601 deployment timestamps.
        """
        stmt = select(investigations.c.created_at).where(
            func.lower(investigations.c.trigger_type).in_(
                sorted(DEPLOYMENT_TRIGGER_TYPES)
            ),
            investigations.c.status != InvestigationStatus.SKIPPED.value,
        )
        if self._agent_key:
            stmt = stmt.where(
                investigations.c.observed_agent_key == self._agent_key
            )
        if start_dt := _parse_iso_datetime(window_start):
            stmt = stmt.where(investigations.c.created_at >= start_dt)
        if end_dt := _parse_iso_datetime(window_end):
            stmt = stmt.where(investigations.c.created_at <= end_dt)
        stmt = stmt.order_by(investigations.c.created_at.asc())
        with self._engine.connect() as conn:
            rows = conn.execute(stmt).all()
        return [row.created_at.astimezone(dt.UTC).isoformat() for row in rows]

    def _build_scope_filters(
        self, window_start: str | None, window_end: str | None
    ) -> list[Any]:
        """Build the agent and telemetry-window conditions for aggregates.

        Args:
            window_start: Optional inclusive ISO lower bound on `window_end`.
            window_end: Optional inclusive ISO upper bound on `window_end`.

        Returns:
            Conditions to AND together; empty when nothing is scoped.
        """
        filters: list[Any] = []
        if self._agent_key:
            filters.append(
                investigations.c.observed_agent_key == self._agent_key
            )
        if start_dt := _parse_iso_datetime(window_start):
            filters.append(investigations.c.window_end >= start_dt)
        if end_dt := _parse_iso_datetime(window_end):
            filters.append(investigations.c.window_end <= end_dt)
        return filters

    def get_last_finished_window_end(
        self, observed_agent_key: str
    ) -> str | None:
        """Return the latest `window_end` of a completed ambient non-dry-run sweep.

        Args:
            observed_agent_key: Key of the observed agent.

        Returns:
            ISO 8601 timestamp string, or `None` if no matching sweep exists.
        """
        stmt = select(func.max(investigations.c.window_end)).where(
            investigations.c.observed_agent_key == observed_agent_key,
            investigations.c.status == InvestigationStatus.DONE.value,
            investigations.c.dry_run.is_(False),
            investigations.c.trigger_type.not_in(
                list(NON_AMBIENT_TRIGGER_TYPES)
            ),
        )
        with self._engine.connect() as conn:
            latest = conn.execute(stmt).scalar_one_or_none()
        return _format_datetime(latest)

    def count_in_flight(self, observed_agent_key: str) -> int:
        """Count unfinished (`pending` or `running`) investigations within the horizon.

        Args:
            observed_agent_key: Key of the observed agent.

        Returns:
            Number of active in-flight investigations.
        """
        cutoff = dt.datetime.now(dt.UTC) - dt.timedelta(
            hours=IN_FLIGHT_HORIZON_HOURS
        )
        stmt = (
            select(func.count())
            .select_from(investigations)
            .where(
                investigations.c.observed_agent_key == observed_agent_key,
                investigations.c.status.in_(
                    [s.value for s in IN_FLIGHT_STATUSES]
                ),
                investigations.c.updated_at >= cutoff,
            )
        )
        with self._engine.connect() as conn:
            return int(conn.execute(stmt).scalar_one())

    def list_stale_pending(self, *, lease_minutes: int) -> list[str]:
        """List IDs of `pending` investigations older than `lease_minutes`.

        Args:
            lease_minutes: Staleness threshold in minutes.

        Returns:
            List of stale `investigation_id` strings.
        """
        cutoff = dt.datetime.now(dt.UTC) - dt.timedelta(minutes=lease_minutes)
        stmt = (
            select(investigations.c.investigation_id)
            .where(
                investigations.c.status == InvestigationStatus.PENDING.value,
                investigations.c.updated_at < cutoff,
            )
            .order_by(investigations.c.updated_at.asc())
        )
        with self._engine.connect() as conn:
            return [row[0] for row in conn.execute(stmt)]

    def list_overdue_scheduled(self, *, grace_minutes: int) -> list[str]:
        """List IDs of `scheduled` investigations past `due_at + grace_minutes`.

        Args:
            grace_minutes: Grace window past `due_at` in minutes.

        Returns:
            List of overdue `investigation_id` strings.
        """
        cutoff = dt.datetime.now(dt.UTC) - dt.timedelta(minutes=grace_minutes)
        stmt = (
            select(investigations.c.investigation_id)
            .where(
                investigations.c.status == InvestigationStatus.SCHEDULED.value,
                investigations.c.due_at.is_not(None),
                investigations.c.due_at < cutoff,
            )
            .order_by(investigations.c.due_at.asc())
        )
        with self._engine.connect() as conn:
            return [row[0] for row in conn.execute(stmt)]
