# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Rapid Human-Loop latency SLA metric for live Chrome CDP + Hub eval traces.

Passes 1.0 in offline deterministic contract mode and scores 0.0..1.0 in live
mode against the Rapid Human-Loop SLAs:
  - Quick action turn wall time <= 1500 ms
  - First action latency        <= 1500 ms
  - Inter-action median gap P50 <= 350 ms
  - Dead stalls (> 3000 ms)     == 0
"""

from __future__ import annotations

from typing import Any

_QUICK_TARGET_MS = 1500.0
_FIRST_ACTION_TARGET_MS = 1500.0
_GAP_P50_TARGET_MS = 350.0


def _last_turn_events(instance: dict[str, Any]) -> list[dict[str, Any]]:
    turns = ((instance.get("agent_data") or {}).get("turns")) or []
    if not turns:
        return []
    return list(turns[-1].get("events") or [])


def _find_humanloop_eval(events: list[dict[str, Any]]) -> dict[str, Any] | None:
    for ev in reversed(events):
        parts = ((ev.get("content") or {}).get("parts")) or []
        for p in reversed(parts):
            fr = p.get("function_response") or p.get("functionResponse")
            if isinstance(fr, dict) and fr.get("name") == "humanloop_evaluate":
                resp = fr.get("response")
                if isinstance(resp, dict):
                    return resp
    return None


def _sla_ratio(
    actual_ms: float, target_ms: float, decay_span_ms: float
) -> float:
    if actual_ms <= target_ms:
        return 1.0
    return max(0.0, 1.0 - (actual_ms - target_ms) / decay_span_ms)


def evaluate(instance: dict[str, Any]) -> dict[str, Any]:
    """Score Rapid Human-Loop latency against Quick/First/GapP50/DeadStall SLAs."""
    hl = _find_humanloop_eval(_last_turn_events(instance))
    if hl is None:
        return {
            "score": 0.0,
            "explanation": "missing humanloop_evaluate tool response",
        }
    if hl.get("error"):
        return {
            "score": 0.0,
            "explanation": f"humanloop_live error: {hl['error']}",
        }
    if hl.get("mode") == "offline_contract":
        return {
            "score": 1.0,
            "explanation": "offline contract mode (live latency SLAs pass 1.0)",
        }

    turn_kind = str(
        hl.get("turn_kind")
        or (instance.get("expected") or {}).get("turn_kind")
        or ""
    )
    turn_wall_ms = float(hl.get("turn_wall_ms") or 0.0)
    raw_first_action_ms = hl.get("first_action_ms")
    first_action_ms = (
        float(raw_first_action_ms) if raw_first_action_ms is not None else -1.0
    )
    gap_p50_ms = float(hl.get("inter_action_p50_ms") or 0.0)
    dead_stalls = int(hl.get("dead_stalls") or 0)

    components: list[float] = []
    notes: list[str] = []

    # 1. Quick-action total wall budget <= 1500ms.
    if turn_kind == "quick_action":
        s_quick = _sla_ratio(turn_wall_ms, _QUICK_TARGET_MS, 3000.0)
        components.append(s_quick)
        notes.append(
            f"quick_wall={turn_wall_ms:.0f}ms/{_QUICK_TARGET_MS:.0f}ms({s_quick:.2f})"
        )
    elif turn_kind == "ambient":
        s_amb = _sla_ratio(turn_wall_ms, 3000.0, 3000.0)
        components.append(s_amb)
        notes.append(f"ambient_wall={turn_wall_ms:.0f}ms/3000ms({s_amb:.2f})")
    elif turn_kind == "question":
        s_q = _sla_ratio(turn_wall_ms, 6000.0, 12000.0)
        components.append(s_q)
        notes.append(f"question_wall={turn_wall_ms:.0f}ms/6000ms({s_q:.2f})")

    # 2. First action latency <= 1500ms (when at least 1 action occurred).
    if first_action_ms >= 0.0:
        s_first = _sla_ratio(first_action_ms, _FIRST_ACTION_TARGET_MS, 3000.0)
        components.append(s_first)
        notes.append(
            f"first={first_action_ms:.0f}ms/{_FIRST_ACTION_TARGET_MS:.0f}ms({s_first:.2f})"
        )

    # 3. Inter-action gap P50 <= 350ms (when >= 2 actions occurred).
    if gap_p50_ms > 0.0:
        s_gap = _sla_ratio(gap_p50_ms, _GAP_P50_TARGET_MS, 1000.0)
        components.append(s_gap)
        notes.append(
            f"gap_p50={gap_p50_ms:.0f}ms/{_GAP_P50_TARGET_MS:.0f}ms({s_gap:.2f})"
        )

    # 4. Zero >3000ms dead stalls.
    s_stalls = 1.0 if dead_stalls == 0 else max(0.0, 1.0 - 0.35 * dead_stalls)
    components.append(s_stalls)
    notes.append(f"dead_stalls={dead_stalls}({s_stalls:.2f})")

    score = round(sum(components) / len(components), 4) if components else 1.0
    return {
        "score": score,
        "explanation": f"live latency [{turn_kind or 'turn'}]: "
        + ", ".join(notes),
    }
