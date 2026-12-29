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

"""Pure builders that map AQuA view data into ACC panel contract documents.

Standard library only with no network I/O or CLI parsing. Every builder
enforces the bounds of ACC's `panels-hook.schema.json` and
`actions-hook.schema.json` contracts so panel bodies, item pages, and choice
labels always validate.
"""

from __future__ import annotations

import datetime as dt
import re
import sys
import textwrap
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any

_SRC_DIR = str(Path(__file__).resolve().parent.parent / "src")
if _SRC_DIR not in sys.path:
    sys.path.insert(0, _SRC_DIR)

from ambient_quality_shared.models import (  # noqa: E402
    InsightStatus,
    InvestigationStatus,
)

# ACC panel contract bounds (panels-hook.schema.json).
MAX_SHORT_TEXT = 80
MAX_ITEM_TITLE = 200
MAX_LONG_TEXT = 500
MAX_ROWS = 50
MAX_BLOCKS = 20
MAX_NOTES = 5
MAX_KV_ITEMS = 24
MAX_SPARKLINE_POINTS = 48
CHART_DAYS = 14

_PANEL_SPECS: tuple[dict[str, str], ...] = (
    {"id": "insights", "title": "Insights", "icon": "insights"},
    {
        "id": "investigations",
        "title": "Investigations",
        "icon": "search_insights",
    },
    {"id": "quality-settings", "title": "Settings", "icon": "tune"},
)
PANEL_IDS: frozenset[str] = frozenset(spec["id"] for spec in _PANEL_SPECS)
_STATUS_RANK = {
    InsightStatus.NEW: 0,
    InsightStatus.RECURRING: 1,
    InsightStatus.RESOLVED: 2,
}
_INSIGHT_TONE = {
    InsightStatus.NEW: "warning",
    InsightStatus.RECURRING: "error",
    InsightStatus.RESOLVED: "positive",
}
_RUN_TONE = {
    InvestigationStatus.DONE: "positive",
    InvestigationStatus.FAILED: "error",
    InvestigationStatus.SKIPPED: "warning",
    InvestigationStatus.CANCELLED: "warning",
}
_KEY_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.:~@+=-]{0,255}")

# C0, DEL, C1, line/paragraph separators, zero-width, bidi controls, BOM,
# and lone surrogates forbidden by ACC text fields and choice labels.
FORBIDDEN_TEXT_CHARS = re.compile(
    r"[\x00-\x1f\x7f-\x9f\u2028\u2029\u200b-\u200f\u2060"
    r"\u061c\u202a-\u202e\u2066-\u2069\ufeff\ud800-\udfff]"
)


def is_valid_key(value: Any) -> bool:
    """Return whether a value satisfies the ACC key and id pattern.

    Args:
        value: Candidate key value.

    Returns:
        True when `value` is a string matching the ACC key regex with no `..`.
    """
    return (
        isinstance(value, str)
        and bool(_KEY_RE.fullmatch(value))
        and ".." not in value
    )


def format_text(value: Any, limit: int = MAX_LONG_TEXT) -> str:
    """Strip forbidden characters, normalize whitespace, and truncate text.

    Args:
        value: Value to format as single-line plain text.
        limit: Maximum character length.

    Returns:
        Cleaned text, ending in an ellipsis when truncated.
    """
    cleaned = FORBIDDEN_TEXT_CHARS.sub(
        " ", str(value if value is not None else "")
    )
    text = " ".join(cleaned.split())
    return text if len(text) <= limit else text[: limit - 1] + "\u2026"


def format_timestamp(value: Any) -> str:
    """Format an ISO timestamp as `YYYY-MM-DD HH:MM`, or `-` when absent.

    Args:
        value: ISO 8601 timestamp string, or a falsy value.

    Returns:
        Formatted minute-precision timestamp or `-`.
    """
    text = str(value or "")
    return text[:16].replace("T", " ") if text else "-"


def format_percent(value: Any, digits: int = 0) -> str:
    """Format a 0..1 ratio as a percentage string, or `-` when absent.

    Args:
        value: Ratio between 0 and 1, or None.
        digits: Number of decimal places to include.

    Returns:
        Percentage string or `-`.
    """
    return "-" if value is None else f"{value * 100:.{digits}f}%"


def format_duration(seconds: Any) -> str:
    """Format a duration in seconds as a short string such as `3m 41s`.

    Args:
        seconds: Duration in seconds, or None.

    Returns:
        Human-readable duration, or `-` when absent.
    """
    if seconds is None:
        return "-"
    total = int(seconds)
    if total < 60:
        return f"{total}s"
    if total < 3600:
        return f"{total // 60}m {total % 60}s"
    return f"{total // 3600}h {total % 3600 // 60}m"


def format_on_off(flag: Any) -> str:
    """Format a boolean flag as `On` or `Off`.

    Args:
        flag: Truthy or falsy value.

    Returns:
        `On` when truthy, else `Off`.
    """
    return "On" if flag else "Off"


def format_schedule_summary(schedule: Mapping[str, Any]) -> str:
    """Format an agent's investigation schedule as a plain-text summary.

    Args:
        schedule: Schedule dictionary from AQuA view data.

    Returns:
        Multi-sentence summary of the schedule and triggers.
    """
    return (
        f"Scheduled investigations are "
        f"{format_on_off(schedule.get('scheduled_trigger_enabled')).lower()}. "
        f"Schedule (cron): {schedule.get('investigation_schedule') or '-'}. "
        f"Trigger after a new revision: "
        f"{format_on_off(schedule.get('update_trigger_enabled')).lower()}."
    )


def format_run_status(run: Mapping[str, Any]) -> str:
    """Format an investigation's status cell, including live progress.

    Args:
        run: Investigation record from AQuA view data.

    Returns:
        Status text, showing `running: N of M` when progress is present.
    """
    progress = run.get("progress")
    if run.get("status") == InvestigationStatus.RUNNING and progress:
        return format_text(
            f"running: {progress.get('evaluated', 0)} "
            f"of {progress.get('total', 0)}",
            MAX_LONG_TEXT,
        )
    return format_text(run.get("status"), MAX_LONG_TEXT) or "-"


def sort_insights(
    insights: Sequence[Mapping[str, Any]],
) -> list[Mapping[str, Any]]:
    """Group insights by status priority (New, Recurring, Resolved).

    Preserves the input order within each status so the engine's impact
    ranking stays intact.

    Args:
        insights: Insight records, ordered by impact within each status.

    Returns:
        Insight records grouped by status priority.
    """
    return sorted(
        insights,
        key=lambda item: _STATUS_RANK.get(item.get("status"), 9),
    )


def fill_chart_days(
    days: Sequence[Mapping[str, Any]],
) -> tuple[list[int], list[str]]:
    """Fill a continuous `CHART_DAYS` series ending at the newest day with data.

    Days without occurrences get 0 so the sparkline always has `CHART_DAYS`
    points, satisfying ACC's minimum of two points even on single-day insights.

    Args:
        days: Daily `{day, trajectory_count}` entries.

    Returns:
        Tuple of `(counts, iso_dates)` ordered oldest to newest, or `([], [])`
        when `days` is empty.
    """
    if not days:
        return [], []
    counts = {day["day"]: day.get("trajectory_count") or 0 for day in days}
    last = dt.date.fromisoformat(max(counts))
    dates = [
        (last - dt.timedelta(days=offset)).isoformat()
        for offset in range(CHART_DAYS - 1, -1, -1)
    ]
    return [counts.get(day, 0) for day in dates], dates


def build_table_block(
    title: str,
    columns: Sequence[str],
    rows: Sequence[Sequence[Any]],
    **extra: Any,
) -> dict[str, Any]:
    """Build an ACC `table` block capped to contract limits.

    Args:
        title: Table heading, capped to `MAX_SHORT_TEXT`.
        columns: Column headers, each capped to `MAX_SHORT_TEXT`.
        rows: Table rows, capped to `MAX_ROWS`.
        **extra: Optional `row_keys`, `row_tones`, `row_links`, or `action`.

    Returns:
        Table block dictionary.
    """
    capped_rows = [
        [
            format_text(cell, MAX_LONG_TEXT) if isinstance(cell, str) else cell
            for cell in row
        ]
        for row in rows[:MAX_ROWS]
    ]
    block: dict[str, Any] = {
        "type": "table",
        "title": format_text(title, MAX_SHORT_TEXT) or "-",
        "columns": [format_text(col, MAX_SHORT_TEXT) or "-" for col in columns],
        "rows": capped_rows,
    }
    for key, value in extra.items():
        if not value:
            continue
        if key in ("row_keys", "row_tones", "row_links"):
            block[key] = list(value)[:MAX_ROWS]
        else:
            block[key] = value
    return block


def build_kv_block(
    title: str, items: Sequence[tuple[Any, ...]]
) -> dict[str, Any]:
    """Build an ACC `kv` block from `(label, value[, action_id])` tuples.

    Args:
        title: Section heading, capped to `MAX_SHORT_TEXT`.
        items: Sequence of `(label, value)` or `(label, value, action_id)`
            tuples, capped to `MAX_KV_ITEMS`.

    Returns:
        Key-value block dictionary.
    """
    out: list[dict[str, Any]] = []
    for label, value, *action in items[:MAX_KV_ITEMS]:
        entry: dict[str, Any] = {
            "label": format_text(label, MAX_SHORT_TEXT) or "-",
            "value": format_text(value, MAX_LONG_TEXT) or "-",
        }
        if action:
            entry["action"] = {"id": action[0]}
        out.append(entry)
    return {
        "type": "kv",
        "title": format_text(title, MAX_SHORT_TEXT) or "-",
        "items": out,
    }


def build_panel_list() -> list[dict[str, Any]]:
    """Build the list of ACC agent panels exposed by AQuA.

    Returns:
        Panel entries placed under the agent's `evaluate` navigation group.
    """
    return [
        {**spec, "placement": {"mode": "agent", "group": "evaluate"}}
        for spec in _PANEL_SPECS
    ]


def build_panel_body(
    panel_id: str,
    title: str,
    blocks: list[dict[str, Any]],
    notes: Sequence[str] = (),
    *,
    is_item: bool = False,
    updated: str | None = None,
) -> dict[str, Any]:
    """Assemble an ACC panel body document honoring all schema limits.

    Args:
        panel_id: Panel identifier requested with `--panel`.
        title: Page title, capped to `MAX_ITEM_TITLE` for item pages or
            `MAX_SHORT_TEXT` for panel pages.
        blocks: Ordered list of ACC content blocks, capped to `MAX_BLOCKS`.
        notes: Optional advisory notes, capped to `MAX_NOTES` entries of at
            most `MAX_LONG_TEXT` characters each.
        is_item: True when rendering an `--item` detail page.
        updated: Optional UTC ISO-8601 timestamp; defaults to current UTC time.

    Returns:
        Complete panel body dictionary.
    """
    title_limit = MAX_ITEM_TITLE if is_item else MAX_SHORT_TEXT
    clean_title = (
        format_text(title, title_limit)
        or format_text(panel_id, title_limit)
        or "Panel"
    )
    stamp = updated or dt.datetime.now(dt.UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    body: dict[str, Any] = {
        "id": panel_id,
        "title": clean_title,
        "updated": stamp,
        "blocks": list(blocks[:MAX_BLOCKS]),
    }
    clean_notes = [
        text for note in notes if (text := format_text(note, MAX_LONG_TEXT))
    ][:MAX_NOTES]
    if clean_notes:
        body["notes"] = clean_notes
    return body


def build_choice_labels(rows: Sequence[tuple[str, Any]]) -> dict[str, str]:
    """Map row identifiers to single-line ACC action choice labels.

    Strips ACC-forbidden control, zero-width, and bidi characters, normalizes
    whitespace, and truncates to `MAX_SHORT_TEXT`. Rows whose cleaned label is
    empty are omitted.

    Args:
        rows: Sequence of `(row_id, raw_text)` pairs.

    Returns:
        Mapping of `row_id` to cleaned label of 1..80 characters.
    """
    labels: dict[str, str] = {}
    for row_id, text in rows:
        label = format_text(text, MAX_SHORT_TEXT)
        if label:
            labels[row_id] = label
    return labels


def build_insights_panel(
    agent: str, data: Mapping[str, Any]
) -> tuple[list[dict[str, Any]], list[str]]:
    """Build the blocks and notes for the Insights panel.

    Args:
        agent: Observed agent name for row links.
        data: Insights view dictionary produced by `hub_aqua`.

    Returns:
        Tuple of `(blocks, notes)`.
    """
    notes = list(data.get("notes") or [])
    insights = sort_insights(data.get("insights") or [])
    shown = insights[:MAX_ROWS]
    counts = data.get("counts") or {}
    links = [
        {"agent": agent, "panel": "insights", "item": item["insight_id"]}
        if is_valid_key(agent) and is_valid_key(item.get("insight_id"))
        else None
        for item in shown
    ]
    blocks: list[dict[str, Any]] = [
        {
            "type": "scorecards",
            "items": [
                {
                    "label": "New",
                    "value": counts.get(InsightStatus.NEW, 0),
                    "tone": "warning",
                },
                {
                    "label": "Recurring",
                    "value": counts.get(InsightStatus.RECURRING, 0),
                    "tone": "error",
                },
                {
                    "label": "Resolved",
                    "value": counts.get(InsightStatus.RESOLVED, 0),
                    "tone": "positive",
                },
            ],
        },
        build_table_block(
            "Insights",
            [
                "Insight",
                "Status",
                "Subagent",
                "Trajectories",
                "Share",
                "Last seen",
            ],
            [
                [
                    format_text(item.get("title")),
                    format_text(item.get("status")) or "-",
                    format_text(item.get("subagent")) or "-",
                    item.get("trajectory_count") or 0,
                    format_percent(item.get("estimated_share"), 1),
                    format_timestamp(item.get("updated_at")),
                ]
                for item in shown
            ],
            row_tones=[
                _INSIGHT_TONE.get(item.get("status"), "neutral")
                for item in shown
            ],
            row_links=links if any(links) else None,
        ),
    ]
    return blocks, notes


def build_insight_item_panel(
    agent: str, data: Mapping[str, Any]
) -> tuple[str, list[dict[str, Any]], list[str]]:
    """Build the title, blocks, and notes for one insight detail page.

    Args:
        agent: Observed agent name for trace links.
        data: Insight detail dictionary produced by `hub_aqua`.

    Returns:
        Tuple of `(title, blocks, notes)`.
    """
    insight = data.get("insight") or {}
    notes = list(data.get("notes") or [])
    status = insight.get("status")
    series, dates = fill_chart_days(data.get("days") or [])

    tiles: list[dict[str, Any]] = [
        {
            "label": "Status",
            "value": format_text(status, MAX_SHORT_TEXT) or "-",
            "tone": _INSIGHT_TONE.get(status, "neutral"),
        },
        {
            "label": "Trajectories affected",
            "value": insight.get("trajectory_count") or 0,
        },
    ]
    if insight.get("estimated_share") is not None:
        tiles.append(
            {
                "label": "Share of trajectories",
                "value": format_percent(insight["estimated_share"], 1),
            }
        )
    if series:
        tiles.append(
            {
                "label": f"Last {CHART_DAYS} days",
                "value": sum(series),
                "unit": "trajectories",
                "sparkline": series[-MAX_SPARKLINE_POINTS:],
                "points": dates[-MAX_SPARKLINE_POINTS:],
            }
        )
    blocks: list[dict[str, Any]] = [{"type": "scorecards", "items": tiles}]

    facts = [
        ("Subagent", insight.get("subagent") or "The agent itself"),
        (
            "First seen",
            format_timestamp(insight.get("created_at"))
            if insight.get("created_at")
            else None,
        ),
        (
            "Last seen",
            format_timestamp(insight.get("updated_at"))
            if insight.get("updated_at")
            else None,
        ),
        ("Last seen in investigation", insight.get("last_investigation_id")),
        ("Insight id", insight.get("insight_id")),
    ]
    blocks.append(
        build_kv_block(
            "Details", [(label, value) for label, value in facts if value]
        )
    )

    examples = (data.get("examples") or [])[:MAX_ROWS]
    if examples:
        links = [
            {"agent": agent, "page": "traces", "trace": example["trace_id"]}
            if is_valid_key(agent) and is_valid_key(example.get("trace_id"))
            else None
            for example in examples
        ]
        blocks.append(
            build_table_block(
                "Affected trajectories",
                ["Trajectory", "Expected", "Actual"],
                [
                    [
                        format_text(example.get("trajectory_id")),
                        format_text(example.get("expected_behavior")),
                        format_text(example.get("actual_behavior")),
                    ]
                    for example in examples
                ],
                row_links=links if any(links) else None,
            )
        )
    title = format_text(insight.get("title"), MAX_ITEM_TITLE) or "Insight"
    return title, blocks, notes


def build_investigations_card(
    stats: Mapping[str, Any],
    days: Sequence[Mapping[str, Any]],
    labels: Sequence[str],
    label: str,
    stat_key: str,
    series_key: str | None = None,
    tone: str | None = None,
) -> dict[str, Any]:
    """Build one scorecard tile for the Investigations panel.

    Args:
        stats: Aggregate investigation statistics from AQuA view data.
        days: Daily trend entries, capped to `MAX_SPARKLINE_POINTS`.
        labels: Formatted ISO date labels matching `days`.
        label: Scorecard display label.
        stat_key: Key in `stats` for the headline count.
        series_key: Optional key in each `days` entry for the sparkline series.
        tone: Optional ACC tone (`warning`, `error`, `positive`, `neutral`).

    Returns:
        Scorecard item dictionary.
    """
    item: dict[str, Any] = {
        "label": format_text(label, MAX_SHORT_TEXT) or "-",
        "value": stats.get(stat_key) or 0,
    }
    if tone:
        item["tone"] = tone
    capped_days = days[:MAX_SPARKLINE_POINTS]
    capped_labels = list(labels[:MAX_SPARKLINE_POINTS])
    if series_key and len(capped_days) >= 2:
        item["sparkline"] = [day.get(series_key) or 0 for day in capped_days]
        item["points"] = capped_labels
    return item


def build_investigations_panel(
    agent: str, data: Mapping[str, Any]
) -> tuple[list[dict[str, Any]], list[str]]:
    """Build the blocks and notes for the Investigations panel.

    Args:
        agent: Observed agent name for investigation item links.
        data: Investigations view dictionary produced by `hub_aqua`.

    Returns:
        Tuple of `(blocks, notes)`.
    """
    notes = list(data.get("notes") or [])
    stats = data.get("stats") or {}
    days = (data.get("days") or [])[-MAX_SPARKLINE_POINTS:]
    labels = [
        format_text(day.get("day"), MAX_SHORT_TEXT) or "-" for day in days
    ]

    runs = sorted(
        data.get("investigations") or [],
        key=lambda row: row.get("created_at") or "",
        reverse=True,
    )[:MAX_ROWS]
    links = [
        {
            "agent": agent,
            "panel": "investigations",
            "item": run["investigation_id"],
        }
        if is_valid_key(agent) and is_valid_key(run.get("investigation_id"))
        else None
        for run in runs
    ]
    blocks: list[dict[str, Any]] = [
        {
            "type": "notice",
            "title": "Schedule",
            "tone": "neutral",
            "text": format_text(
                format_schedule_summary(data.get("schedule") or {})
            ),
            "action": {"id": "set-schedule"},
        },
        {
            "type": "scorecards",
            "items": [
                build_investigations_card(
                    stats, days, labels, "Investigations", "investigations"
                ),
                build_investigations_card(
                    stats,
                    days,
                    labels,
                    "Trajectories evaluated",
                    "trajectories_evaluated",
                    "trajectories_evaluated",
                ),
                build_investigations_card(
                    stats,
                    days,
                    labels,
                    "Did not pass",
                    "trajectories_eval_failed",
                    "trajectories_eval_failed",
                    "warning",
                ),
                build_investigations_card(
                    stats, days, labels, "New insights", "insights_created"
                ),
            ],
        },
        build_table_block(
            "Investigations",
            [
                "Started",
                "Status",
                "Trigger",
                "Evaluated",
                "Pass rate",
                "New insights",
                "Duration",
            ],
            [
                [
                    format_timestamp(run.get("created_at")),
                    format_run_status(run),
                    format_text(run.get("trigger_type")) or "-",
                    run.get("trajectories_evaluated") or 0,
                    format_percent(run.get("pass_rate"), 1),
                    run.get("insights_created") or 0,
                    format_duration(run.get("duration_seconds")),
                ]
                for run in runs
            ],
            row_tones=[
                _RUN_TONE.get(run.get("status"), "neutral") for run in runs
            ],
            row_links=links if any(links) else None,
        ),
    ]
    return blocks, notes


def build_investigation_item_panel(
    agent: str, data: Mapping[str, Any]
) -> tuple[str, list[dict[str, Any]], list[str]]:
    """Build the title, blocks, and notes for one investigation detail page.

    Args:
        agent: Observed agent name for insight item links.
        data: Investigation detail dictionary produced by `hub_aqua`.

    Returns:
        Tuple of `(title, blocks, notes)`.
    """
    inv = data.get("investigation") or {}
    notes = list(data.get("notes") or [])
    insights = list(data.get("insights") or [])
    metrics = list(data.get("metrics") or [])

    created_at = inv.get("created_at")
    title = (
        format_text(
            f"Investigation {format_timestamp(created_at)}", MAX_ITEM_TITLE
        )
        if created_at
        else "Investigation"
    )

    window_start = inv.get("window_start")
    window_end = inv.get("window_end")
    window_text = (
        f"{format_timestamp(window_start)} to {format_timestamp(window_end)}"
        if window_start or window_end
        else "-"
    )
    budget = inv.get("budget_per_metric")
    budget_text = f"{budget} per metric" if budget is not None else "-"

    blocks: list[dict[str, Any]] = [
        {
            "type": "scorecards",
            "items": [
                {
                    "label": "Trajectories scanned",
                    "value": inv.get("trajectories_scanned") or 0,
                },
                {
                    "label": "Evaluated",
                    "value": inv.get("trajectories_evaluated") or 0,
                },
                {
                    "label": "Did not pass",
                    "value": inv.get("trajectories_eval_failed") or 0,
                    "tone": "warning",
                },
                {
                    "label": "Insights",
                    "value": data.get("insights_total", len(insights)),
                },
            ],
        },
    ]
    if error_text := format_text(inv.get("error"), MAX_LONG_TEXT):
        is_failed = inv.get("status") == InvestigationStatus.FAILED
        blocks.append(
            {
                "type": "notice",
                "title": "Error" if is_failed else "Reason",
                "tone": "error" if is_failed else "warning",
                "text": error_text,
            }
        )
    blocks.append(
        build_kv_block(
            "Details",
            [
                ("Status", format_run_status(inv)),
                ("Trigger", format_text(inv.get("trigger_type")) or "-"),
                ("Telemetry window", window_text),
                ("Started", format_timestamp(created_at)),
                ("Duration", format_duration(inv.get("duration_seconds"))),
                ("Review limit", budget_text),
                ("Investigation id", inv.get("investigation_id") or "-"),
            ],
        )
    )

    if insights:
        shown_insights = insights[:MAX_ROWS]
        links = [
            {"agent": agent, "panel": "insights", "item": item["insight_id"]}
            if is_valid_key(agent) and is_valid_key(item.get("insight_id"))
            else None
            for item in shown_insights
        ]
        blocks.append(
            build_table_block(
                "Insights found",
                ["Insight", "Status", "Subagent", "Trajectories"],
                [
                    [
                        format_text(item.get("title")),
                        format_text(item.get("status")) or "-",
                        format_text(item.get("subagent")) or "-",
                        item.get("trajectory_count") or 0,
                    ]
                    for item in shown_insights
                ],
                row_tones=[
                    _INSIGHT_TONE.get(item.get("status"), "neutral")
                    for item in shown_insights
                ],
                row_links=links if any(links) else None,
            )
        )

    if metrics:
        shown_metrics = metrics[:MAX_ROWS]
        metric_rows: list[list[Any]] = []
        for metric in shown_metrics:
            passed = metric.get("passed") or 0
            failed = metric.get("failed") or 0
            errored = metric.get("errored") or 0
            judged = passed + failed
            rate = format_percent(passed / judged, 1) if judged else "-"
            metric_rows.append(
                [format_text(metric.get("name")), passed, failed, errored, rate]
            )
        blocks.append(
            build_table_block(
                "Metrics",
                ["Metric", "Passed", "Did not pass", "Errors", "Pass rate"],
                metric_rows,
            )
        )

    return title, blocks, notes


def build_settings_panel(
    data: Mapping[str, Any],
) -> tuple[list[dict[str, Any]], list[str]]:
    """Build the blocks and notes for the Settings panel.

    Args:
        data: Settings view dictionary produced by `hub_aqua`.

    Returns:
        Tuple of `(blocks, notes)`.
    """
    notes = list(data.get("notes") or [])
    blocks: list[dict[str, Any]] = []
    goal = data.get("goal") or {}
    goal_lines = [
        cleaned
        for line in str(goal.get("text") or "").splitlines()
        if (cleaned := " ".join(FORBIDDEN_TEXT_CHARS.sub(" ", line).split()))
    ]
    flat_goal = " / ".join(goal_lines)
    if flat_goal:
        pieces = textwrap.wrap(
            flat_goal,
            MAX_LONG_TEXT,
            break_long_words=True,
            replace_whitespace=False,
        )
        items: list[tuple[Any, ...]] = [
            (
                "Goal" if index == 0 else f"Goal ({index + 1})",
                piece,
                *(["set-goal"] if index == 0 else []),
            )
            for index, piece in enumerate(pieces[:20])
        ]
        if len(pieces) > 20:
            notes.append("The goal is cut after 20 pieces of 500 characters.")
        items += [
            ("Version", goal.get("version") or "-"),
            ("Set at", format_timestamp(goal.get("created_at"))),
        ]
        blocks.append(build_kv_block("Goal", items))
    else:
        blocks.append(
            {
                "type": "notice",
                "title": "Goal",
                "tone": "warning",
                "text": (
                    "AQuA has no goal for this agent. "
                    "Set one so that it knows what a defect is."
                ),
                "action": {"id": "set-goal"},
            }
        )
    schedule = data.get("schedule") or {}
    blocks.append(
        build_kv_block(
            "Schedule",
            [
                (
                    "Scheduled investigations",
                    format_on_off(schedule.get("scheduled_trigger_enabled")),
                    "set-schedule",
                ),
                (
                    "Schedule (cron)",
                    schedule.get("investigation_schedule") or "-",
                ),
                (
                    "Trigger after a new revision",
                    format_on_off(schedule.get("update_trigger_enabled")),
                ),
            ],
        )
    )
    memories = (data.get("memories") or [])[:MAX_ROWS]
    if memories:
        blocks.append(
            build_table_block(
                "Memory",
                ["Memory", "Added"],
                [
                    [
                        format_text(memory.get("text")),
                        format_timestamp(memory.get("created_at")),
                    ]
                    for memory in memories
                ],
                row_keys=[memory["id"] for memory in memories],
                action={"id": "delete-memory", "param": "memory_id"},
            )
        )
    else:
        blocks.append(
            {
                "type": "notice",
                "title": "Memory",
                "tone": "neutral",
                "text": "AQuA keeps no memories for this agent.",
            }
        )
    for section in data.get("sections") or []:
        section_items = [
            (item.get("label"), item.get("value"))
            for item in section.get("items") or []
        ]
        if section_items:
            blocks.append(
                build_kv_block(section.get("title") or "Details", section_items)
            )
    return blocks, notes
