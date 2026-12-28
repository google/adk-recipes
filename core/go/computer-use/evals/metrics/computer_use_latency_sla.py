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

"""Per-tier latency SLA metric for ADK Computer Use evaluation traces."""

from __future__ import annotations

from typing import Any


def _last_turn_events(instance: dict[str, Any]) -> list[dict[str, Any]]:
    turns = ((instance.get("agent_data") or {}).get("turns")) or []
    if not turns:
        return []
    return list(turns[-1].get("events") or [])


def _default_budget_ms(exp: dict[str, Any]) -> float:
    if "max_latency_ms" in exp:
        return float(exp["max_latency_ms"])
    if exp.get("tier") == "tier0":
        return 5.0
    if exp.get("source") == "local_rule":
        return 5.0
    if exp.get("track") == "routing":
        return 500.0
    return 1500.0


def evaluate(instance: dict[str, Any]) -> dict[str, Any]:
    """Return 1.0 if recorded engine latency is within the case's SLA budget."""
    exp = instance.get("expected") or {}
    budget = _default_budget_ms(exp)

    latencies: list[float] = []
    for ev in _last_turn_events(instance):
        for p in ((ev.get("content") or {}).get("parts")) or []:
            fr = p.get("function_response") or p.get("functionResponse")
            if isinstance(fr, dict):
                resp = fr.get("response") or {}
                lat = resp.get("latency_ms")
                if isinstance(lat, (int, float)):
                    latencies.append(float(lat))

    if not latencies:
        if exp.get("track") and not exp.get("allow_missing_latency"):
            return {
                "score": 0.0,
                "explanation": f"missing required engine latency_ms field (budget {budget:.1f} ms)",
            }
        return {
            "score": 1.0,
            "explanation": f"no engine latency field emitted (budget {budget:.1f} ms)",
        }

    measured = max(latencies)
    if measured <= budget:
        return {
            "score": 1.0,
            "explanation": f"latency {measured:.3f} ms <= {budget:.1f} ms SLA",
        }
    return {
        "score": 0.0,
        "explanation": f"latency {measured:.3f} ms exceeded {budget:.1f} ms SLA",
    }
