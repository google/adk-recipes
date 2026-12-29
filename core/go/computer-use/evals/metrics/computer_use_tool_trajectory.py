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

"""Tool-trajectory and wire-contract metric for ADK Computer Use eval traces."""

from __future__ import annotations

from typing import Any


def _last_turn_events(instance: dict[str, Any]) -> list[dict[str, Any]]:
    turns = ((instance.get("agent_data") or {}).get("turns")) or []
    if not turns:
        return []
    return list(turns[-1].get("events") or [])


def _extract_tools(
    events: list[dict[str, Any]],
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    calls: list[dict[str, Any]] = []
    responses: list[dict[str, Any]] = []
    for ev in events:
        parts = ((ev.get("content") or {}).get("parts")) or []
        for p in parts:
            fc = p.get("function_call") or p.get("functionCall")
            if isinstance(fc, dict):
                calls.append(
                    {"name": fc.get("name"), "args": fc.get("args") or {}}
                )
            fr = p.get("function_response") or p.get("functionResponse")
            if isinstance(fr, dict):
                responses.append(
                    {
                        "name": fr.get("name"),
                        "response": fr.get("response") or {},
                    }
                )
    return calls, responses


def evaluate(instance: dict[str, Any]) -> dict[str, Any]:
    """Score tool selection, forbidden-tool absence, and 0..1000 / <=420x420 bounds."""
    exp = instance.get("expected") or {}
    events = _last_turn_events(instance)
    calls, responses = _extract_tools(events)

    names = [c.get("name") for c in calls]
    name_set = set(names)
    checks_total = 0
    checks_passed = 0
    issues: list[str] = []

    for req in exp.get("required_tools") or []:
        checks_total += 1
        if req in name_set:
            checks_passed += 1
        else:
            issues.append(f"missing required tool {req!r}")

    for forb in exp.get("forbidden_tools") or []:
        checks_total += 1
        if forb not in name_set:
            checks_passed += 1
        else:
            issues.append(f"forbidden tool {forb!r} was called")

    # Verify normalized 0..1000 coordinate bounds on pointer/annotation tools.
    max_batch = int(exp.get("max_batch_steps", 8))
    for c in calls:
        cname = c.get("name")
        args = c.get("args") or {}
        if cname in (
            "click",
            "double_click",
            "triple_click",
            "right_click",
            "move_cursor",
            "hover",
            "draw_annotation",
        ):
            checks_total += 1
            x, y = args.get("x"), args.get("y")
            if (
                isinstance(x, (int, float))
                and isinstance(y, (int, float))
                and 0 <= x <= 1000
                and 0 <= y <= 1000
            ):
                checks_passed += 1
            else:
                issues.append(
                    f"{cname} coordinates out of 0..1000 range: ({x}, {y})"
                )
        if cname == "act_batch":
            checks_total += 1
            steps = args.get("steps") or []
            if 1 <= len(steps) <= max_batch:
                checks_passed += 1
            else:
                issues.append(
                    f"act_batch violated 1..{max_batch} step bound: {len(steps)}"
                )

    # Verify <=420x420 overlay card clamp on show_card / update_card / show_diagram.
    for r in responses:
        if r.get("name") in ("show_card", "update_card", "show_diagram"):
            resp = r.get("response") or {}
            if resp.get("ok") and "w" in resp and "h" in resp:
                checks_total += 1
                w, h = int(resp["w"]), int(resp["h"])
                if 0 < w <= 420 and 0 < h <= 420:
                    checks_passed += 1
                else:
                    issues.append(
                        f"{r.get('name')} card size {w}x{h} violates <=420x420 cap"
                    )

    if checks_total == 0:
        return {
            "score": 1.0,
            "explanation": "no trajectory constraints violated",
        }

    score = round(checks_passed / checks_total, 4)
    if issues:
        return {"score": score, "explanation": "; ".join(issues)}
    return {
        "score": score,
        "explanation": f"all {checks_total} trajectory checks passed",
    }
