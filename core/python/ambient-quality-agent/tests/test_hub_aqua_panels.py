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

"""Pure unit tests for `extension/hub_aqua_panels.py`.

Exercises panel list entries, all five panel/item builders, row link key
validation, ACC contract caps, and action choice label sanitization with no
network calls or `hub_aqua` imports.
"""

from __future__ import annotations

import datetime as dt

import hub_aqua_panels
import pytest

AGENT = "travel_desk_agent"


def test_build_panel_list_returns_three_evaluate_agent_panels():
    panels = hub_aqua_panels.build_panel_list()
    assert panels == [
        {
            "id": "insights",
            "title": "Insights",
            "icon": "insights",
            "placement": {"mode": "agent", "group": "evaluate"},
        },
        {
            "id": "investigations",
            "title": "Investigations",
            "icon": "search_insights",
            "placement": {"mode": "agent", "group": "evaluate"},
        },
        {
            "id": "quality-settings",
            "title": "Settings",
            "icon": "tune",
            "placement": {"mode": "agent", "group": "evaluate"},
        },
    ]


def test_build_insights_panel_sorts_rows_and_sets_tones_and_links():
    data = {
        "counts": {"NEW": 2, "RECURRING": 1, "RESOLVED": 1},
        "insights": [
            {
                "insight_id": "ins-res",
                "title": "Resolved issue",
                "status": "RESOLVED",
                "subagent": None,
                "trajectory_count": 90,
                "estimated_share": 0.5,
                "updated_at": "2026-12-01T10:00:00Z",
            },
            {
                "insight_id": "ins-rec",
                "title": "Recurring issue",
                "status": "RECURRING",
                "subagent": "expense_agent",
                "trajectory_count": 40,
                "estimated_share": 0.123,
                "updated_at": "2026-12-02T10:00:00Z",
            },
            {
                "insight_id": "ins-new-low",
                "title": "New low impact",
                "status": "NEW",
                "subagent": None,
                "trajectory_count": 5,
                "estimated_share": None,
                "updated_at": "2026-12-03T10:00:00Z",
            },
            {
                "insight_id": "ins-new-high",
                "title": "New high impact",
                "status": "NEW",
                "subagent": "flight_agent",
                "trajectory_count": 25,
                "estimated_share": 0.05,
                "updated_at": "2026-12-03T11:30:00Z",
            },
        ],
    }
    blocks, notes = hub_aqua_panels.build_insights_panel(AGENT, data)
    assert notes == []
    assert [block["type"] for block in blocks] == ["scorecards", "table"]

    scorecards = blocks[0]["items"]
    assert scorecards == [
        {"label": "New", "value": 2, "tone": "warning"},
        {"label": "Recurring", "value": 1, "tone": "error"},
        {"label": "Resolved", "value": 1, "tone": "positive"},
    ]

    table = blocks[1]
    assert "row_keys" not in table
    assert table["row_tones"] == ["warning", "warning", "error", "positive"]
    assert table["row_links"] == [
        {"agent": AGENT, "panel": "insights", "item": "ins-new-low"},
        {"agent": AGENT, "panel": "insights", "item": "ins-new-high"},
        {"agent": AGENT, "panel": "insights", "item": "ins-rec"},
        {"agent": AGENT, "panel": "insights", "item": "ins-res"},
    ]
    assert table["rows"][0][2] == "-"
    assert table["rows"][0][4] == "-"
    assert table["rows"][1] == [
        "New high impact",
        "NEW",
        "flight_agent",
        25,
        "5.0%",
        "2026-12-03 11:30",
    ]


def test_build_insight_item_panel_with_examples_and_long_title():
    long_title = "a" * 250
    data = {
        "insight": {
            "insight_id": "ins-1",
            "title": long_title,
            "status": "RECURRING",
            "subagent": "expense_agent",
            "trajectory_count": 42,
            "estimated_share": 0.0875,
            "created_at": "2026-11-20T09:15:00Z",
            "updated_at": "2026-12-03T14:45:00Z",
            "last_investigation_id": "inv-9",
        },
        "days": [
            {"day": "2026-12-01", "trajectory_count": 3},
            {"day": "2026-12-03", "trajectory_count": 7},
        ],
        "examples": [
            {
                "trajectory_id": "traj-1",
                "trace_id": "trace-abc",
                "expected_behavior": "Use valid category",
                "actual_behavior": "Used unknown category",
            },
            {
                "trajectory_id": "traj-2",
                "trace_id": None,
                "expected_behavior": "Verify currency",
                "actual_behavior": "Assumed USD",
            },
        ],
    }
    title, blocks, notes = hub_aqua_panels.build_insight_item_panel(AGENT, data)
    assert notes == []
    assert len(title) == hub_aqua_panels.MAX_ITEM_TITLE
    assert title.endswith("\u2026")
    assert [block["type"] for block in blocks] == ["scorecards", "kv", "table"]

    tiles = blocks[0]["items"]
    assert len(tiles) == 4
    assert tiles[0] == {
        "label": "Status",
        "value": "RECURRING",
        "tone": "error",
    }
    assert tiles[1] == {"label": "Trajectories affected", "value": 42}
    assert tiles[2] == {"label": "Share of trajectories", "value": "8.8%"}
    spark = tiles[3]
    assert spark["label"] == "Last 14 days"
    assert spark["value"] == 10
    assert spark["unit"] == "trajectories"
    assert len(spark["sparkline"]) == 14
    assert len(spark["points"]) == 14
    assert spark["points"][-1] == "2026-12-03"
    assert spark["sparkline"][-1] == 7
    assert spark["sparkline"][-3] == 3

    details = {item["label"]: item["value"] for item in blocks[1]["items"]}
    assert blocks[1]["title"] == "Details"
    assert details == {
        "Subagent": "expense_agent",
        "First seen": "2026-11-20 09:15",
        "Last seen": "2026-12-03 14:45",
        "Last seen in investigation": "inv-9",
        "Insight id": "ins-1",
    }

    table = blocks[2]
    assert table["title"] == "Affected trajectories"
    assert table["columns"] == ["Trajectory", "Expected", "Actual"]
    assert table["row_links"] == [
        {"agent": AGENT, "page": "traces", "trace": "trace-abc"},
        None,
    ]


def test_build_insight_item_panel_without_examples_omits_table():
    data = {
        "insight": {
            "insight_id": "ins-empty",
            "title": "No examples yet",
            "status": "NEW",
            "subagent": None,
            "trajectory_count": 1,
            "estimated_share": None,
        },
        "days": [],
        "examples": [],
    }
    title, blocks, notes = hub_aqua_panels.build_insight_item_panel(AGENT, data)
    assert title == "No examples yet"
    assert notes == []
    assert [block["type"] for block in blocks] == ["scorecards", "kv"]
    assert len(blocks[0]["items"]) == 2
    details = {item["label"]: item["value"] for item in blocks[1]["items"]}
    assert details["Subagent"] == "The agent itself"


def test_build_investigations_panel_blocks_and_sparkline_cap():
    start = dt.date(2026, 1, 1)
    days = [
        {
            "day": (start + dt.timedelta(days=offset)).isoformat(),
            "trajectories_evaluated": offset + 1,
            "trajectories_eval_failed": offset % 5,
        }
        for offset in range(60)
    ]
    data = {
        "schedule": {
            "scheduled_trigger_enabled": True,
            "investigation_schedule": "0 */6 * * *",
            "update_trigger_enabled": False,
        },
        "stats": {
            "investigations": 10,
            "trajectories_evaluated": 500,
            "trajectories_eval_failed": 25,
            "insights_created": 4,
        },
        "days": days,
        "investigations": [
            {
                "investigation_id": "inv-old",
                "status": "failed",
                "trigger_type": "manual",
                "created_at": "2026-11-01T08:00:00Z",
                "duration_seconds": 45,
                "trajectories_evaluated": 0,
                "pass_rate": None,
                "insights_created": 0,
            },
            {
                "investigation_id": "inv-new",
                "status": "done",
                "trigger_type": "scheduled",
                "created_at": "2026-12-01T12:00:00Z",
                "duration_seconds": 362,
                "trajectories_evaluated": 120,
                "pass_rate": 0.925,
                "insights_created": 2,
            },
        ],
    }
    blocks, notes = hub_aqua_panels.build_investigations_panel(AGENT, data)
    assert notes == []
    assert [block["type"] for block in blocks] == [
        "notice",
        "scorecards",
        "table",
    ]

    notice = blocks[0]
    assert notice["title"] == "Schedule"
    assert notice["tone"] == "neutral"
    assert notice["action"] == {"id": "set-schedule"}
    assert "0 */6 * * *" in notice["text"]

    cards = blocks[1]["items"]
    assert len(cards) == 4
    assert len(cards[1]["sparkline"]) == hub_aqua_panels.MAX_SPARKLINE_POINTS
    assert len(cards[1]["points"]) == hub_aqua_panels.MAX_SPARKLINE_POINTS
    assert cards[1]["points"][0] == days[-48]["day"]
    assert cards[1]["points"][-1] == days[-1]["day"]
    assert len(cards[2]["sparkline"]) == hub_aqua_panels.MAX_SPARKLINE_POINTS
    assert cards[2]["tone"] == "warning"
    assert "sparkline" not in cards[0]
    assert "sparkline" not in cards[3]

    table = blocks[2]
    assert table["title"] == "Investigations"
    assert table["row_tones"] == ["positive", "error"]
    assert table["row_links"] == [
        {"agent": AGENT, "panel": "investigations", "item": "inv-new"},
        {"agent": AGENT, "panel": "investigations", "item": "inv-old"},
    ]
    assert table["rows"][0][4] == "92.5%"
    assert table["rows"][0][6] == "6m 2s"


@pytest.mark.parametrize(
    ("status", "progress", "expected_status"),
    [
        ("done", None, "done"),
        (
            "running",
            {"stage": "Eval", "evaluated": 12, "total": 50},
            "running: 12 of 50",
        ),
        ("failed", None, "failed"),
        ("skipped", None, "skipped"),
    ],
)
def test_build_investigation_item_panel_states_and_block_order(
    status, progress, expected_status
):
    inv = {
        "investigation_id": "inv-42",
        "status": status,
        "trigger_type": "scheduled",
        "created_at": "2026-11-27T12:00:23Z",
        "window_start": "2026-11-27T06:00:00Z",
        "window_end": "2026-11-27T12:00:00Z",
        "duration_seconds": 95,
        "budget_per_metric": 300,
        "trajectories_scanned": 400,
        "trajectories_evaluated": 250,
        "trajectories_eval_failed": 15,
    }
    if progress is not None:
        inv["progress"] = progress
    data = {
        "investigation": inv,
        "insights": [
            {
                "insight_id": "ins-7",
                "title": "Hallucinated hotel code",
                "status": "NEW",
                "subagent": "booking_agent",
                "trajectory_count": 9,
            }
        ],
        "metrics": [
            {
                "name": "tool_use_quality",
                "passed": 180,
                "failed": 20,
                "errored": 2,
            },
            {
                "name": "empty_metric",
                "passed": 0,
                "failed": 0,
                "errored": 1,
            },
        ],
    }
    title, blocks, notes = hub_aqua_panels.build_investigation_item_panel(
        AGENT, data
    )
    assert title == "Investigation 2026-11-27 12:00"
    assert notes == []
    assert [block["type"] for block in blocks] == [
        "scorecards",
        "kv",
        "table",
        "table",
    ]
    assert blocks[1]["title"] == "Details"
    details = {item["label"]: item["value"] for item in blocks[1]["items"]}
    assert details["Status"] == expected_status
    assert details["Telemetry window"] == "2026-11-27 06:00 to 2026-11-27 12:00"
    assert details["Review limit"] == "300 per metric"

    insights_table = blocks[2]
    assert insights_table["title"] == "Insights found"
    assert insights_table["row_tones"] == ["warning"]
    assert insights_table["row_links"] == [
        {"agent": AGENT, "panel": "insights", "item": "ins-7"}
    ]

    metrics_table = blocks[3]
    assert metrics_table["title"] == "Metrics"
    assert metrics_table["columns"] == [
        "Metric",
        "Passed",
        "Did not pass",
        "Errors",
        "Pass rate",
    ]
    assert metrics_table["rows"] == [
        ["tool_use_quality", 180, 20, 2, "90.0%"],
        ["empty_metric", 0, 0, 1, "-"],
    ]


def test_build_investigation_item_panel_omits_empty_insights_and_metrics():
    data = {
        "investigation": {
            "investigation_id": "inv-empty",
            "status": "skipped",
            "trigger_type": "scheduled",
            "created_at": "2026-11-27T12:00:00Z",
        },
        "insights": [],
        "metrics": [],
    }
    title, blocks, notes = hub_aqua_panels.build_investigation_item_panel(
        AGENT, data
    )
    assert title == "Investigation 2026-11-27 12:00"
    assert notes == []
    assert [block["type"] for block in blocks] == ["scorecards", "kv"]


def test_build_settings_panel_with_wrapped_goal_memories_and_sections():
    long_goal = ("word " * 140).strip() + "\nSecond line"
    data = {
        "goal": {
            "text": long_goal,
            "version": "v3",
            "created_at": "2026-12-03T11:12:22Z",
        },
        "schedule": {
            "scheduled_trigger_enabled": True,
            "investigation_schedule": "0 12 * * *",
            "update_trigger_enabled": False,
        },
        "memories": [
            {
                "id": "mem-1",
                "text": "Categories are case-sensitive.",
                "created_at": "2026-12-01T10:00:00Z",
            }
        ],
        "sections": [
            {
                "title": "Telemetry",
                "items": [{"label": "Source", "value": "BigQuery"}],
            }
        ],
    }
    blocks, notes = hub_aqua_panels.build_settings_panel(data)
    assert notes == []
    assert [block["type"] for block in blocks] == ["kv", "kv", "table", "kv"]

    goal_block = blocks[0]
    assert goal_block["title"] == "Goal"
    goal_items = goal_block["items"]
    assert goal_items[0]["label"] == "Goal"
    assert goal_items[0]["action"] == {"id": "set-goal"}
    assert goal_items[1]["label"] == "Goal (2)"
    assert "action" not in goal_items[1]
    assert all(
        len(item["value"]) <= hub_aqua_panels.MAX_LONG_TEXT
        for item in goal_items
    )
    goal_map = {item["label"]: item["value"] for item in goal_items}
    assert goal_map["Version"] == "v3"
    assert goal_map["Set at"] == "2026-12-03 11:12"

    schedule_block = blocks[1]
    assert schedule_block["title"] == "Schedule"
    assert schedule_block["items"][0] == {
        "label": "Scheduled investigations",
        "value": "On",
        "action": {"id": "set-schedule"},
    }

    memory_block = blocks[2]
    assert memory_block["title"] == "Memory"
    assert memory_block["row_keys"] == ["mem-1"]
    assert memory_block["action"] == {
        "id": "delete-memory",
        "param": "memory_id",
    }

    telemetry_block = blocks[3]
    assert telemetry_block["title"] == "Telemetry"
    assert telemetry_block["items"] == [
        {"label": "Source", "value": "BigQuery"}
    ]


def test_build_settings_panel_without_goal_or_memories_renders_notices():
    data = {
        "goal": {"text": ""},
        "schedule": {
            "scheduled_trigger_enabled": False,
            "investigation_schedule": "0 12 * * *",
            "update_trigger_enabled": False,
        },
        "memories": [],
        "sections": [],
    }
    blocks, notes = hub_aqua_panels.build_settings_panel(data)
    assert notes == []
    assert [block["type"] for block in blocks] == ["notice", "kv", "notice"]
    assert blocks[0]["title"] == "Goal"
    assert blocks[0]["tone"] == "warning"
    assert blocks[0]["action"] == {"id": "set-goal"}
    assert blocks[2]["title"] == "Memory"
    assert blocks[2]["tone"] == "neutral"
    assert "action" not in blocks[2]


@pytest.mark.parametrize(
    "bad_key",
    ["../bad", "a/b", "-starts-with-dash", "", "a..b", "has space", None],
)
def test_is_valid_key_rejects_invalid_keys(bad_key):
    assert not hub_aqua_panels.is_valid_key(bad_key)


def test_row_links_skip_invalid_keys_and_omit_field_when_all_invalid():
    mixed_data = {
        "counts": {"NEW": 2},
        "insights": [
            {
                "insight_id": "ok-1",
                "title": "Valid",
                "status": "NEW",
                "trajectory_count": 5,
            },
            {
                "insight_id": "../bad",
                "title": "Invalid",
                "status": "NEW",
                "trajectory_count": 3,
            },
        ],
    }
    blocks, _ = hub_aqua_panels.build_insights_panel(AGENT, mixed_data)
    assert blocks[1]["row_links"] == [
        {"agent": AGENT, "panel": "insights", "item": "ok-1"},
        None,
    ]

    all_invalid_data = {
        "counts": {"NEW": 3},
        "insights": [
            {"insight_id": "../bad", "title": "A", "status": "NEW"},
            {"insight_id": "a/b", "title": "B", "status": "NEW"},
            {"insight_id": "-starts-with-dash", "title": "C", "status": "NEW"},
        ],
    }
    blocks, _ = hub_aqua_panels.build_insights_panel(AGENT, all_invalid_data)
    assert "row_links" not in blocks[1]

    # Invalid agent name also suppresses row_links.
    blocks, _ = hub_aqua_panels.build_insights_panel("../bad", mixed_data)
    assert "row_links" not in blocks[1]


def test_acc_limits_are_enforced_across_builders():
    # Table rows capped at 50, short text at 80.
    table = hub_aqua_panels.build_table_block(
        "t" * 120,
        ["c" * 120],
        [[f"row-{i}"] for i in range(65)],
        row_keys=[f"k-{i}" for i in range(65)],
        row_tones=["neutral"] * 65,
        row_links=[None] * 65,
    )
    assert len(table["title"]) == hub_aqua_panels.MAX_SHORT_TEXT
    assert len(table["columns"][0]) == hub_aqua_panels.MAX_SHORT_TEXT
    assert len(table["rows"]) == hub_aqua_panels.MAX_ROWS
    assert len(table["row_keys"]) == hub_aqua_panels.MAX_ROWS
    assert len(table["row_tones"]) == hub_aqua_panels.MAX_ROWS
    assert len(table["row_links"]) == hub_aqua_panels.MAX_ROWS

    # KV items capped at 24, label at 80, value at 500.
    kv = hub_aqua_panels.build_kv_block(
        "k" * 120,
        [(f"label-{'x' * 90}-{i}", "v" * 600) for i in range(30)],
    )
    assert len(kv["title"]) == hub_aqua_panels.MAX_SHORT_TEXT
    assert len(kv["items"]) == hub_aqua_panels.MAX_KV_ITEMS
    assert len(kv["items"][0]["label"]) == hub_aqua_panels.MAX_SHORT_TEXT
    assert len(kv["items"][0]["value"]) == hub_aqua_panels.MAX_LONG_TEXT

    # Panel body caps blocks at 20, notes at 5, note text at 500, title at 80/200.
    many_blocks = [
        {"type": "notice", "tone": "neutral", "text": f"n-{i}"}
        for i in range(25)
    ]
    many_notes = ["n" * 600 for _ in range(8)]
    panel_body = hub_aqua_panels.build_panel_body(
        "insights", "p" * 120, many_blocks, many_notes
    )
    assert len(panel_body["title"]) == hub_aqua_panels.MAX_SHORT_TEXT
    assert len(panel_body["blocks"]) == hub_aqua_panels.MAX_BLOCKS
    assert len(panel_body["notes"]) == hub_aqua_panels.MAX_NOTES
    assert all(
        len(note) == hub_aqua_panels.MAX_LONG_TEXT
        for note in panel_body["notes"]
    )

    item_body = hub_aqua_panels.build_panel_body(
        "insights", "i" * 250, many_blocks, is_item=True
    )
    assert len(item_body["title"]) == hub_aqua_panels.MAX_ITEM_TITLE

    # Insights panel enforces the 50-row cap without adding a duplicate note.
    many_insights = {
        "counts": {"NEW": 55},
        "insights": [
            {
                "insight_id": f"ins-{i}",
                "title": "x" * 600,
                "status": "NEW",
                "trajectory_count": i,
            }
            for i in range(55)
        ],
    }
    blocks, notes = hub_aqua_panels.build_insights_panel(AGENT, many_insights)
    assert len(blocks[1]["rows"]) == hub_aqua_panels.MAX_ROWS
    assert len(blocks[1]["rows"][0][0]) == hub_aqua_panels.MAX_LONG_TEXT
    assert notes == []


def test_build_choice_labels_sanitizes_truncates_and_skips_empty():
    rows = [
        ("m1", "Line 1\n\tLine 2\x00\u200b\u202e\ufeff end"),
        ("m2", "a" * 120),
        ("m3", "\x00\u200b\u202a   \n\t"),
        ("m4", None),
        ("m5", ""),
    ]
    labels = hub_aqua_panels.build_choice_labels(rows)
    assert set(labels) == {"m1", "m2"}
    assert labels["m1"] == "Line 1 Line 2 end"
    assert len(labels["m2"]) == hub_aqua_panels.MAX_SHORT_TEXT
    assert labels["m2"].endswith("\u2026")
    for label in labels.values():
        assert not hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(label)


# --- edge cases: row_keys, forbidden chars, lengths, error notice -----------


def test_build_insights_panel_omits_row_keys_and_handles_invalid_ids():
    data = {
        "counts": {"NEW": 4},
        "insights": [
            {
                "insight_id": "ok-1",
                "title": "Valid insight",
                "status": "NEW",
                "trajectory_count": 40,
            },
            {
                "insight_id": "",
                "title": "Empty id",
                "status": "NEW",
                "trajectory_count": 30,
            },
            {
                "insight_id": "a" * 300,
                "title": "Too long id",
                "status": "NEW",
                "trajectory_count": 20,
            },
            {
                "insight_id": 123,
                "title": "Numeric id",
                "status": "NEW",
                "trajectory_count": 10,
            },
        ],
    }
    blocks, _ = hub_aqua_panels.build_insights_panel(AGENT, data)
    table = blocks[1]
    assert "row_keys" not in table
    assert len(table["rows"]) == 4
    assert table["row_links"] == [
        {"agent": AGENT, "panel": "insights", "item": "ok-1"},
        None,
        None,
        None,
    ]


def test_format_text_strips_forbidden_control_zero_width_and_bidi_chars():
    raw = "ok\u202egnp.exe\u200b\x00"
    cleaned = hub_aqua_panels.format_text(raw)
    assert not hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(cleaned)
    assert "\u202e" not in cleaned
    assert "\u200b" not in cleaned
    assert "\x00" not in cleaned

    data = {
        "counts": {"NEW": 1},
        "insights": [
            {
                "insight_id": "ins-1",
                "title": raw,
                "status": "NEW",
                "trajectory_count": 1,
            }
        ],
    }
    blocks, _ = hub_aqua_panels.build_insights_panel(AGENT, data)
    cell = blocks[1]["rows"][0][0]
    assert not hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(cell)


def test_long_status_and_trigger_type_are_truncated_to_500_chars():
    long_status = "S" * 700
    long_trigger = "T" * 700

    # Insights panel status cell.
    ins_blocks, _ = hub_aqua_panels.build_insights_panel(
        AGENT,
        {
            "counts": {"NEW": 1},
            "insights": [
                {
                    "insight_id": "ins-1",
                    "title": "Title",
                    "status": long_status,
                    "trajectory_count": 1,
                }
            ],
        },
    )
    assert len(ins_blocks[1]["rows"][0][1]) <= hub_aqua_panels.MAX_LONG_TEXT

    # Investigations panel status and trigger_type cells.
    inv_blocks, _ = hub_aqua_panels.build_investigations_panel(
        AGENT,
        {
            "schedule": {},
            "stats": {"investigations": 1},
            "days": [],
            "investigations": [
                {
                    "investigation_id": "inv-1",
                    "status": long_status,
                    "trigger_type": long_trigger,
                    "created_at": "2026-12-01T12:00:00Z",
                }
            ],
        },
    )
    inv_row = inv_blocks[2]["rows"][0]
    assert len(inv_row[1]) <= hub_aqua_panels.MAX_LONG_TEXT
    assert len(inv_row[2]) <= hub_aqua_panels.MAX_LONG_TEXT

    # Investigation item panel kv values and Insights found status cell.
    _, item_blocks, _ = hub_aqua_panels.build_investigation_item_panel(
        AGENT,
        {
            "investigation": {
                "investigation_id": "inv-1",
                "status": long_status,
                "trigger_type": long_trigger,
                "created_at": "2026-12-01T12:00:00Z",
            },
            "insights": [
                {
                    "insight_id": "ins-1",
                    "title": "Title",
                    "status": long_status,
                    "trajectory_count": 2,
                }
            ],
            "metrics": [],
        },
    )
    kv_block = next(b for b in item_blocks if b["type"] == "kv")
    for item in kv_block["items"]:
        assert len(str(item["value"])) <= hub_aqua_panels.MAX_LONG_TEXT
    found_table = next(b for b in item_blocks if b["type"] == "table")
    assert len(found_table["rows"][0][1]) <= hub_aqua_panels.MAX_LONG_TEXT


@pytest.mark.parametrize(
    ("status", "raw_error", "expected_title", "expected_tone"),
    [
        ("failed", "Quota\u202e exceeded: " + "x" * 600, "Error", "error"),
        ("skipped", "duplicate trigger; skipped", "Reason", "warning"),
        ("cancelled", "cancelled by operator", "Reason", "warning"),
    ],
)
def test_build_investigation_item_panel_inserts_notice_by_status(
    status, raw_error, expected_title, expected_tone
):
    data = {
        "investigation": {
            "investigation_id": f"inv-{status}",
            "status": status,
            "trigger_type": "scheduled",
            "created_at": "2026-11-27T12:00:00Z",
            "error": raw_error,
        },
        "insights": [],
        "metrics": [],
    }
    _, blocks, _ = hub_aqua_panels.build_investigation_item_panel(AGENT, data)
    assert [block["type"] for block in blocks[:3]] == [
        "scorecards",
        "notice",
        "kv",
    ]
    notice = blocks[1]
    assert notice["title"] == expected_title
    assert notice["tone"] == expected_tone
    assert len(notice["text"]) <= hub_aqua_panels.MAX_LONG_TEXT
    assert not hub_aqua_panels.FORBIDDEN_TEXT_CHARS.search(notice["text"])


def test_build_investigation_item_panel_omits_notice_when_error_absent():
    data = {
        "investigation": {
            "investigation_id": "inv-skipped-clean",
            "status": "skipped",
            "trigger_type": "scheduled",
            "created_at": "2026-11-27T12:00:00Z",
        },
        "insights": [],
        "metrics": [],
    }
    _, blocks, _ = hub_aqua_panels.build_investigation_item_panel(AGENT, data)
    assert [block["type"] for block in blocks] == ["scorecards", "kv"]


@pytest.mark.parametrize("status", ["pending", "cancelled"])
def test_build_investigation_item_panel_pending_and_cancelled_states(status):
    data = {
        "investigation": {
            "investigation_id": f"inv-{status}",
            "status": status,
            "trigger_type": "manual",
            "created_at": "2026-11-27T12:00:00Z",
        },
        "insights": [],
        "metrics": [],
    }
    title, blocks, notes = hub_aqua_panels.build_investigation_item_panel(
        AGENT, data
    )
    assert title == "Investigation 2026-11-27 12:00"
    assert notes == []
    assert [block["type"] for block in blocks] == ["scorecards", "kv"]
    details = {item["label"]: item["value"] for item in blocks[1]["items"]}
    assert details["Status"] == status
