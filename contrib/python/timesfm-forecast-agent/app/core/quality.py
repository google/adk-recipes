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

"""Data quality check: GO / WARN / STOP with plain-language reasons and
REFRAME suggestions.

run_checks(panel, spec, raw_stats) works on the completed panel from
data.to_panel() plus the raw-data statistics from the loader
(data.load_stats) and to_panel(..., stats).

Every REFRAME suggestion is {action, spec_field, value, why, changes}:
`changes` maps each spec field to its suggested value (one entry, or several
for a combined change); `spec_field`/`value` repeat the first entry. Advice
without a spec field (add history, clean the source) stays in the check
message.
"""

from __future__ import annotations

import copy
import json

import numpy as np
import pandas as pd

from . import backtest as splits_lib
from . import spec as spec_lib

GO, WARN, STOP = "GO", "WARN", "STOP"
LEVEL_ORDER = {GO: 0, WARN: 1, STOP: 2}

# ---- thresholds ------------------------------------------------------------
MIN_SERIES = 1  # fewer -> STOP
MAX_SERIES_WARN = 200  # more -> WARN (slow CPU backtests)
# fewer full seasonal cycles of history -> WARN
RECOMMENDED_SEASON_CYCLES = 2
# share of series shorter than the test setup needs: > 0 WARN, >= STOP
SHORT_SERIES_STOP_SHARE = 0.5
# share of missing periods (before filling): > WARN, > STOP
GAP_WARN = 0.10
GAP_STOP = 0.50
# share of zero target values: > WARN, > STOP
ZERO_WARN = 0.30
ZERO_STOP = 0.80
# mean aggregation: share of identical duplicate raw rows > WARN, > STOP;
# sum aggregation: info only (repeats are separate sales and are summed)
DUP_WARN = 0.0
DUP_STOP = 0.20
# share of raw rows with a negative target: > WARN, > STOP
# (GO when aggregation.drop_negative_rows or evaluation.allow_negative)
NEG_WARN = 0.0
NEG_STOP = 0.20
# known-in-advance covariate filled for every future row, else WARN
FUTURE_COVERAGE_MIN = 1.0
REFRAME_TOP_N = 20  # "keep only the top N series" suggestion

UNITS = {"W": ("week", "weeks"), "D": ("day", "days"), "M": ("month", "months")}

THRESHOLDS = {
    "min_series": MIN_SERIES,
    "max_series_warn": MAX_SERIES_WARN,
    "recommended_season_cycles": RECOMMENDED_SEASON_CYCLES,
    "short_series_stop_share": SHORT_SERIES_STOP_SHARE,
    "gap_warn": GAP_WARN,
    "gap_stop": GAP_STOP,
    "zero_warn": ZERO_WARN,
    "zero_stop": ZERO_STOP,
    "dup_warn_mean": DUP_WARN,
    "dup_stop_mean": DUP_STOP,
    "dup_sum": "info only",
    "neg_warn": NEG_WARN,
    "neg_stop": NEG_STOP,
    "future_coverage_min": FUTURE_COVERAGE_MIN,
    "data_end": "WARN when the series end before the source's latest data "
    "or a series stopped more than one horizon ago; STOP when more than one "
    "horizon before the source's latest data",
}

CHECK_TITLES = {
    "target_values": "Numbers to forecast",
    "series_count": "Number of series",
    "history_length": "Length of history",
    "season_coverage": "One full yearly/weekly cycle",
    "short_series": "Series that started recently",
    "data_end": "Latest data",
    "gap_share": "Missing periods",
    "zero_share": "Zero values",
    "duplicate_rows": "Repeated rows",
    "negative_values": "Negative values",
}
# Period start aliases (owned by spec.py).
PERIOD_FREQ = spec_lib.PANDAS_FREQ


def _units(spec: dict, n: float) -> str:
    one, many = UNITS.get(
        spec["aggregation"]["frequency"], ("period", "periods")
    )
    return f"{n:g} {one if n == 1 else many}"


def _pct(x: float) -> str:
    return f"{100 * x:.1f}%"


def _check(name, value, threshold, level, message) -> dict:
    return {
        "name": name,
        "value": value,
        "threshold": threshold,
        "level": level,
        "message": message,
    }


def _reframe(action: str, changes: dict | None, why: str, fixes=()) -> dict:
    """A suggested change. ``fixes`` lists the check names it resolves (on its
    own) so a STOP only lists changes that would clear it."""
    changes = dict(changes or {})
    first = next(iter(changes.items()), (None, None))
    return {
        "action": action,
        "spec_field": first[0],
        "value": first[1],
        "why": why,
        "changes": changes,
        "fixes": list(fixes),
    }


def check_title(name: str) -> str:
    if name.startswith("future_covariate:"):
        return f"Future values of {name.split(':', 1)[1]}"
    return CHECK_TITLES.get(name, name)


def worst(levels) -> str:
    levels = list(levels) or [GO]
    return max(levels, key=lambda lv: LEVEL_ORDER[lv])


# ---- split helpers ---------------------------------------------------------


default_final_test_periods = spec_lib.default_final_test_periods


def eval_settings(spec: dict) -> dict:
    ev = spec["evaluation"]
    h = int(spec["horizon"])
    freq = spec["aggregation"]["frequency"]
    return {
        "h": h,
        "n_cutoffs": int(ev.get("n_cutoffs") or 6),
        "step": int(ev.get("cutoff_step") or h),
        "final": int(
            ev.get("final_test_periods") or default_final_test_periods(freq, h)
        ),
        "season": int(
            ev.get("season_length") or splits_lib.season_length(freq)
        ),
        "freq": freq,
    }


def _fits(n_obs: int, h: int, k: int, step: int, final: int) -> bool:
    return bool(splits_lib.compute_splits(n_obs, h, k, step, final)["ok"])


def _smallest_setup(
    n_obs: int,
    h: int,
    n_cutoffs: int,
    step: int,
    final: int,
    step_follows_h: bool,
    min_cutoffs: int = 1,
):
    """Largest test setup that fits n_obs: keep the horizon as long as
    possible, then as many test points as possible, then the largest final
    window (never below the horizon). None if nothing fits."""
    for h2 in range(h, 0, -1):
        step2 = h2 if step_follows_h else min(step, h2)
        for k in range(n_cutoffs, min_cutoffs - 1, -1):
            for f in range(max(final, h2), h2 - 1, -1):
                if _fits(n_obs, h2, k, step2, f):
                    return h2, step2, k, f
    return None


def _history_reframes(n_obs: int, spec: dict) -> list[dict]:
    s = eval_settings(spec)
    out = []
    step_follows_h = s["step"] == s["h"]
    final_follows_h = s["final"] == default_final_test_periods(
        s["freq"], s["h"]
    )
    for h2 in range(s["h"] - 1, 0, -1):
        step2 = h2 if step_follows_h else min(s["step"], h2)
        final2 = (
            default_final_test_periods(s["freq"], h2)
            if final_follows_h
            else max(s["final"], h2)
        )
        if _fits(n_obs, h2, s["n_cutoffs"], step2, final2):
            changes = {"horizon": h2}
            if step2 != s["step"]:
                changes["evaluation.cutoff_step"] = step2
            if final2 != s["final"]:
                changes["evaluation.final_test_periods"] = final2
            out.append(
                _reframe(
                    f"Shorten the forecast horizon to {_units(spec, h2)}",
                    changes,
                    "A shorter horizon needs less history for a fair test.",
                    fixes=["history_length"],
                )
            )
            break
    for k in range(s["n_cutoffs"] - 1, 0, -1):
        if _fits(n_obs, s["h"], k, s["step"], s["final"]):
            out.append(
                _reframe(
                    f"Use fewer test points in time ({k} instead of {s['n_cutoffs']})",
                    {"evaluation.n_cutoffs": k},
                    "Each extra test point needs more history.",
                    fixes=["history_length"],
                )
            )
            break
    for f in range(s["final"] - 1, s["h"] - 1, -1):
        if _fits(n_obs, s["h"], s["n_cutoffs"], s["step"], f):
            out.append(
                _reframe(
                    f"Keep a smaller final test window ({_units(spec, f)})",
                    {"evaluation.final_test_periods": f},
                    "The final test window is held back from the tests on past periods.",
                    fixes=["history_length"],
                )
            )
            break
    if not out:
        # No single change is enough: suggest combined changes that fit,
        # first keeping the horizon, then (if that leaves fewer than 3 test
        # points) a shorter horizon with at least 3 test points.
        found = [
            _smallest_setup(
                n_obs,
                s["h"],
                s["n_cutoffs"],
                s["step"],
                s["final"],
                step_follows_h,
            )
        ]
        if found[0] and found[0][2] < 3 and s["n_cutoffs"] >= 3:
            found.append(
                _smallest_setup(
                    n_obs,
                    s["h"] - 1,
                    s["n_cutoffs"],
                    s["step"],
                    s["final"],
                    step_follows_h,
                    min_cutoffs=3,
                )
                if s["h"] > 1
                else None
            )
        for setup in found:
            if not setup:
                continue
            h2, step2, k, f = setup
            changes = {}
            if h2 != s["h"]:
                changes["horizon"] = h2
            if step2 != s["step"]:
                changes["evaluation.cutoff_step"] = step2
            changes["evaluation.n_cutoffs"] = k
            changes["evaluation.final_test_periods"] = f
            out.append(
                _reframe(
                    f"Use a smaller test setup: {_units(spec, h2)} ahead, {k} test point{'s' if k != 1 else ''} "
                    f"and a final test window of {_units(spec, f)}",
                    changes,
                    "Together these fit the history you have, but the results will be much less certain.",
                    fixes=["history_length"],
                )
            )
    if spec["data_source"].get("start_date"):
        out.append(
            _reframe(
                "Remove the start date filter to use all available history",
                {"data_source.start_date": None},
                "Older data adds history (it may not be enough).",
                fixes=["history_length"],
            )
        )
    return out


COARSER = {
    "D": ("W", 7.0, "weekly instead of daily"),
    "W": ("M", 52.0 / 12.0, "monthly instead of weekly"),
}


SAME_PERIOD = spec_lib.SAME_PERIOD


def _coarser_reframe(spec: dict, n_obs: int, why: str, fixes=()) -> list[dict]:
    """Suggest weekly instead of daily (or monthly instead of weekly) only
    when the shorter series that results can still be tested; the horizon is
    converted to the new unit. The new season length is only restated when
    the shorter history covers it; otherwise it is left out and the reason
    says that the seasonal comparison falls back to the last value. The test
    setup always fits the history, so it also fixes a too-short history."""
    s = eval_settings(spec)
    if s["freq"] not in COARSER:
        return []
    new_freq, ratio, words = COARSER[s["freq"]]
    n_new = int(n_obs // ratio)
    h_new = max(1, int(np.ceil(s["h"] / ratio)))
    unit = UNITS[new_freq]
    final_new = default_final_test_periods(new_freq, h_new)
    # The period length changes, so the horizon and the period-based settings
    # are restated in the new unit.
    changes = {
        "aggregation.frequency": new_freq,
        "horizon": h_new,
        "evaluation.cutoff_step": h_new,
        "evaluation.final_test_periods": final_new,
    }
    fixes = list(dict.fromkeys([*fixes, "history_length"]))

    def season_part(h: int) -> tuple[dict, str]:
        season = splits_lib.season_length(new_freq)
        if n_new >= season + h:
            return {"evaluation.season_length": season}, ""
        return {}, (
            f" With about {n_new} {unit[0] if n_new == 1 else unit[1]} of history there is no full "
            f"cycle of {season} {unit[1]}, so the '{SAME_PERIOD[new_freq]}' comparison falls back to the "
            "last value."
        )

    if _fits(n_new, h_new, s["n_cutoffs"], h_new, final_new):
        extra, note = season_part(h_new)
        return [
            _reframe(
                f"Aggregate to {words} ({h_new} {unit[0] if h_new == 1 else unit[1]} ahead)",
                dict(changes, **extra),
                why + note,
                fixes=fixes,
            )
        ]
    found = _smallest_setup(
        n_new, h_new, s["n_cutoffs"], h_new, final_new, True
    )
    if not found:
        return []
    h2, _, k, f = found
    changes.update(
        {
            "horizon": h2,
            "evaluation.cutoff_step": h2,
            "evaluation.n_cutoffs": k,
            "evaluation.final_test_periods": f,
        }
    )
    extra, note = season_part(h2)
    changes.update(extra)
    return [
        _reframe(
            f"Aggregate to {words} with a smaller test setup ({h2} {unit[0] if h2 == 1 else unit[1]} "
            f"ahead, {k} test point{'s' if k != 1 else ''}, final test window of {f} "
            f"{unit[0] if f == 1 else unit[1]})",
            changes,
            why
            + " The test setup has to shrink to fit the shorter history."
            + note,
            fixes=fixes,
        )
    ]


def _level_reframes(
    spec: dict, n_series: int, n_obs: int, fixes: str, coarser_ok: bool = True
) -> list[dict]:
    out = []
    ids = list(spec["columns"].get("series_ids") or [])
    if coarser_ok:
        out += _coarser_reframe(
            spec,
            n_obs,
            "Longer periods have far fewer empty or zero periods.",
            fixes=[fixes],
        )
    if len(ids) > 1:
        out.append(
            _reframe(
                f"Forecast at {' x '.join(ids[:-1])} level instead of {' x '.join(ids)}",
                {"columns.series_ids": ids[:-1]},
                "Fewer, bigger series are steadier and easier to forecast.",
                fixes=[fixes],
            )
        )
    top_n = int((spec.get("aggregation") or {}).get("top_n_series") or 0)
    if n_series > REFRAME_TOP_N or (
        top_n and n_series > 5 and n_series >= top_n
    ):
        fewer = min(REFRAME_TOP_N, max(5, n_series // 2))
        out.append(
            _reframe(
                f"Keep only the top {fewer} series",
                {"aggregation.top_n_series": fewer},
                "The busiest series usually have complete, regular data.",
                fixes=[fixes],
            )
        )
    return out


def _zero_share(obs: pd.DataFrame) -> float:
    return float((obs["y"] == 0).mean()) if len(obs) else 0.0


def _top_ids(obs: pd.DataFrame, n: int) -> set:
    """The n series top_n_series keeps: last year's volume first, then total
    volume (the ranking of data.aggregate_frame and bigquery.build_sql)."""
    last = obs["ds"].max()
    recent = (
        obs[obs["ds"] > last - pd.DateOffset(years=1)]
        .groupby("series_id")["y"]
        .sum()
    )
    tot = obs.groupby("series_id")["y"].sum().reset_index()
    tot["_recent"] = tot["series_id"].map(recent).fillna(0.0)
    tot = tot.sort_values(
        ["_recent", "y", "series_id"],
        ascending=[False, False, True],
        kind="mergesort",
    )
    return set(tot["series_id"].head(n))


def _periods_between(start, end, freq: str) -> int:
    """Whole periods from `start` to `end` (0 when end is not later)."""
    start, end = pd.Timestamp(start), pd.Timestamp(end)
    if end <= start:
        return 0
    return len(pd.date_range(start, end, freq=PERIOD_FREQ.get(freq, "D"))) - 1


def _verified(
    reframes: list[dict],
    checks: list[dict],
    own_obs: pd.DataFrame,
    hist: dict,
    need: int,
    n_obs: int,
    freq: str,
) -> list[dict]:
    """Keep a suggestion under a STOP only when it would clear that STOP.
    Checked from the data where that is cheap: zero values (fewer series,
    longer periods) and recently started series (fewer series). A suggestion
    that no longer fixes any problem is dropped."""
    level = {c["name"]: c["level"] for c in checks}
    out = []
    for r in reframes:
        fixes = []
        for name in r["fixes"]:
            ok = True
            if level.get(name) == STOP and len(own_obs):
                top = r["changes"].get("aggregation.top_n_series")
                new_freq = r["changes"].get("aggregation.frequency")
                if name == "zero_share" and top:
                    ok = (
                        _zero_share(
                            own_obs[
                                own_obs["series_id"].isin(
                                    _top_ids(own_obs, int(top))
                                )
                            ]
                        )
                        <= ZERO_STOP
                    )
                elif name == "zero_share" and new_freq and new_freq != freq:
                    pfreq = {"W": "W-SUN", "M": "M"}.get(new_freq, "D")
                    coarse = own_obs.groupby(
                        ["series_id", own_obs["ds"].dt.to_period(pfreq)]
                    )["y"].sum()
                    ok = float((coarse == 0).mean()) <= ZERO_STOP
                elif name == "short_series" and top and hist:
                    keep = _top_ids(own_obs, int(top))
                    sub = [sid for sid in keep if sid in hist]
                    short = [
                        sid
                        for sid in sub
                        if hist[sid]["periods"] < min(need, n_obs)
                    ]
                    ok = (
                        bool(sub)
                        and len(short) / len(sub) < SHORT_SERIES_STOP_SHARE
                    )
            if ok and name in level and level[name] != GO:
                fixes.append(name)
        if fixes:
            out.append(dict(r, fixes=fixes))
    return out


def grouped_reframes(report: dict) -> list[tuple[str, str, list[dict]]]:
    """(check name, level, suggestions) per problem, STOP problems first.

    Each suggestion is listed once, under the first problem it fixes; on a
    STOP verdict a suggestion that fixes no STOP is listed under its warning,
    never under a STOP."""
    problems = sorted(
        [c for c in report.get("checks") or [] if c["level"] != GO],
        key=lambda c: -LEVEL_ORDER[c["level"]],
    )
    groups, used = [], set()
    for c in problems:
        items = []
        for i, r in enumerate(report.get("reframe") or []):
            if i not in used and c["name"] in (r.get("fixes") or []):
                used.add(i)
                items.append(r)
        covered = any(
            c["name"] in (r.get("fixes") or [])
            for r in report.get("reframe") or []
        )
        if items or (c["level"] == STOP and not covered):
            groups.append((c["name"], c["level"], items))
    rest = [
        r for i, r in enumerate(report.get("reframe") or []) if i not in used
    ]
    if rest:
        groups.append(("other", WARN, rest))
    return groups


def also_fixes(r: dict, name: str, report: dict) -> str:
    """' (also fixes: ...)' for the other problems a suggestion clears, else ''."""
    level = {c["name"]: c["level"] for c in report.get("checks") or []}
    others = [
        f"'{check_title(n)}'" + (" (STOP)" if level.get(n) == STOP else "")
        for n in r.get("fixes") or []
        if n != name
    ]
    return f" (also fixes: {', '.join(others)})" if others else ""


NO_FIX = (
    "no single change in the setup clears this; the data itself has to change."
)


def group_label(name: str, level: str, verdict: str) -> str:
    if name == "other":
        return "Other changes"
    title = check_title(name)
    if level == STOP:
        return f"To fix the STOP '{title}'"
    if verdict == STOP:
        return f"For the warning '{title}' (this does not fix the STOP)"
    return f"For the warning '{title}'"


# ---- main ------------------------------------------------------------------


def run_checks(panel: pd.DataFrame, spec: dict, raw_stats: dict | None) -> dict:
    raw = dict(raw_stats or {})
    s = eval_settings(spec)
    freq = s["freq"]
    checks, reframes = [], []
    panel = panel.copy()
    if len(panel):
        panel["ds"] = pd.to_datetime(panel["ds"])
    future_set = {pd.Timestamp(d) for d in raw.get("future_ds") or []}
    if len(panel) and future_set:
        past = panel[~panel["ds"].isin(future_set)]
    else:
        past = panel[panel["y"].notna()] if len(panel) else panel
    periods = sorted(past["ds"].unique()) if len(past) else []
    n_obs = len(periods)
    n_series = int(past["series_id"].nunique()) if len(past) else 0
    last_obs = periods[-1] if periods else None
    # Values inside each series' own range (periods before a series started
    # are padding, not data).
    starts = {
        k: pd.Timestamp(v) for k, v in (raw.get("series_start") or {}).items()
    }
    if len(past) and starts:
        own = past[
            past["ds"] >= past["series_id"].map(starts).fillna(pd.Timestamp.min)
        ]
    else:
        own = past
    own_obs = own[own["y"].notna()] if len(own) else own

    # 1. target values
    n_target = raw.get("n_target_rows")
    has_target = len(own_obs) > 0 and (n_target is None or n_target > 0)
    checks.append(
        _check(
            "target_values",
            int(n_target if n_target is not None else len(own_obs)),
            "> 0",
            GO if has_target else STOP,
            "The column to forecast has values."
            if has_target
            else f"The column to forecast ({spec['columns']['target']}) has no usable numbers. Check that you picked "
            "the right column and that it holds numbers.",
        )
    )

    # 2. series count
    total = raw.get("n_series_total")
    if n_series < MIN_SERIES:
        lv, msg = (
            STOP,
            "No series with data were found, so there is nothing to forecast.",
        )
    elif n_series > MAX_SERIES_WARN:
        lv, msg = (
            WARN,
            (
                f"There are {n_series} series. Testing that many on this computer takes a long time; "
                "the busiest ones matter most."
            ),
        )
        reframes.append(
            _reframe(
                f"Keep only the top {REFRAME_TOP_N} series",
                {"aggregation.top_n_series": REFRAME_TOP_N},
                "Faster tests on the series that matter most.",
                fixes=["series_count"],
            )
        )
    else:
        extra = (
            f" (the busiest {n_series} of {total})"
            if total and total > n_series
            else ""
        )
        lv, msg = GO, f"{n_series} series will be forecast{extra}."
        asked = int((spec.get("aggregation") or {}).get("top_n_series") or 0)
        if asked and n_series < asked and (not total or total <= n_series):
            msg += f" You asked for the top {asked}, but the data only has {n_series}, so all of them are used."
    checks.append(
        _check(
            "series_count",
            n_series,
            f"{MIN_SERIES}..{MAX_SERIES_WARN}",
            lv,
            msg,
        )
    )

    # 3. history length vs the test setup (hard minimum) and seasonality
    # (recommended)
    splits = splits_lib.compute_splits(
        n_obs, s["h"], s["n_cutoffs"], s["step"], s["final"]
    )
    need = splits_lib.required_periods(
        s["h"], s["n_cutoffs"], s["step"], s["final"]
    )
    recommended = max(RECOMMENDED_SEASON_CYCLES * s["season"], need)
    if has_target and not splits["ok"]:
        lv = STOP
        msg = (
            f"There are {_units(spec, n_obs)} of history, but this test setup needs at least "
            f"{_units(spec, need)}: {_units(spec, splits['min_context'])} to start from, a forecast "
            f"{_units(spec, s['h'])} ahead, {max(s['n_cutoffs'] - 1, 0)} x {_units(spec, s['step'])} "
            f"between the {s['n_cutoffs']} test points, and {_units(spec, s['final'])} kept back for the "
            "final test. Add more history to the data, or use a smaller setup."
        )
        reframes.extend(_history_reframes(n_obs, spec))
    elif n_obs < recommended:
        lv = WARN
        msg = (
            f"There are {_units(spec, n_obs)} of history. That is enough to run, but fewer than "
            f"{RECOMMENDED_SEASON_CYCLES} full seasonal cycles ({_units(spec, recommended)}), so seasonal "
            "patterns are hard to learn and results may be less reliable."
        )
    else:
        lv, msg = (
            GO,
            f"{_units(spec, n_obs)} of history is enough for this test setup.",
        )
    checks.append(
        _check(
            "history_length",
            n_obs,
            {"hard_minimum": need, "recommended": recommended},
            lv if has_target else STOP,
            msg if has_target else "No history to check.",
        )
    )

    # 4. one full season plus the horizon (for the seasonal naive comparison)
    same_period = SAME_PERIOD.get(freq, "same period last season")
    season_need = s["season"] + s["h"]
    if n_obs < season_need:
        lv = WARN
        msg = (
            f"The data covers less than one full cycle ({_units(spec, s['season'])}) plus the horizon, so "
            f"the '{same_period}' comparison falls back to the last value."
        )
    else:
        lv, msg = GO, "The data covers at least one full seasonal cycle."
    checks.append(_check("season_coverage", n_obs, season_need, lv, msg))

    # 5. per-series history (series that start late)
    hist = raw.get("series_history") or {}
    if not hist and len(own_obs):
        hist = {
            sid: {"periods": int(g["ds"].nunique())}
            for sid, g in own_obs.groupby("series_id")
        }
    # Only series that started later than the data as a whole (a short
    # history overall is check 3).
    short = sorted(
        sid for sid, h in hist.items() if h["periods"] < min(need, n_obs)
    )
    share_short = len(short) / max(len(hist), 1)
    fill = "zero" if spec["aggregation"]["agg"] == "sum" else "empty"
    if not hist:
        lv, msg = GO, "No series to check."
    elif share_short >= SHORT_SERIES_STOP_SHARE:
        lv = STOP
        msg = (
            f"{len(short)} of {len(hist)} series ({_pct(share_short)}) started too recently to be tested "
            f"fairly (each needs {_units(spec, need)})."
        )
    elif short:
        lv = WARN
        msg = (
            f"{len(short)} of {len(hist)} series started recently (for example {short[0]}); their early "
            f"periods count as {fill} in the test, which can make their scores look worse."
        )
    else:
        lv, msg = GO, "Every series has enough history of its own."
    if lv != GO:
        reframes.extend(
            _level_reframes(
                spec, n_series, n_obs, "short_series", coarser_ok=False
            )
        )
    checks.append(
        _check(
            "short_series",
            round(share_short, 4),
            {"warn": "> 0", "stop": SHORT_SERIES_STOP_SHARE},
            lv,
            msg,
        )
    )

    # 5b. latest data: the series should reach the source's latest data, or
    # the forecast covers periods the source already has actual values for
    # (series that were renamed or discontinued).
    source_last = raw.get("source_last_ds")
    ends = {
        k: pd.Timestamp(v) for k, v in (raw.get("series_end") or {}).items()
    }
    lag = (
        _periods_between(last_obs, source_last, freq)
        if source_last and last_obs is not None
        else 0
    )
    # The incomplete-last-period rule may have dropped the source's own last
    # period; that is not a lag.
    dropped_p = (raw.get("dropped_incomplete_period") or {}).get("ds")
    if lag and dropped_p and str(dropped_p) == str(source_last):
        lag -= 1
    stopped = (
        sorted(
            sid
            for sid, end in ends.items()
            if _periods_between(end, last_obs, freq) > s["h"]
        )
        if last_obs is not None
        else []
    )
    last_txt = (
        str(pd.Timestamp(last_obs).date()) if last_obs is not None else ""
    )
    if lag > s["h"]:
        lv = STOP
        msg = (
            f"The series end on {last_txt}, but the source has data up to {source_last} "
            f"({_units(spec, lag)} later), so the forecast would cover periods that already "
            "have actual values. The series may have been renamed or discontinued."
        )
    elif lag:
        lv = WARN
        msg = (
            f"The series end on {last_txt}, {_units(spec, lag)} before the source's latest "
            f"data ({source_last}), so the start of the forecast covers periods that already "
            "have actual values."
        )
    elif stopped:
        lv = WARN
        msg = (
            f"{len(stopped)} of {len(ends)} series have no data in the last "
            f"{_units(spec, s['h'])} (for example {stopped[0]}); they may have been renamed or "
            f"discontinued, and their forecasts start from {fill} values."
        )
        active = sorted(set(ends) - set(stopped))
        if (
            active
            and len(own_obs)
            and _top_ids(own_obs, len(active)) == set(active)
        ):
            reframes.append(
                _reframe(
                    f"Keep only the top {len(active)} series",
                    {"aggregation.top_n_series": len(active)},
                    "Leaves out the series with no recent data.",
                    fixes=["data_end"],
                )
            )
    else:
        lv, msg = GO, "Every series has recent data."
    checks.append(
        _check(
            "data_end",
            lag,
            {"warn": "> 0 periods behind the source", "stop": f"> {s['h']}"},
            lv,
            msg,
        )
    )

    # 6. gaps (missing periods inside each series' own range, before filling)
    grid = raw.get("grid_cells")
    missing = raw.get("missing_cells")
    if grid is None:
        grid, missing = len(own), int(own["y"].isna().sum()) if len(own) else 0
    # grid_cells and missing_cells are always written together (data.py), so
    # `missing` is a number whenever `grid` is one.
    gap_share = (missing / grid) if grid else 0.0  # type: ignore[operator]
    fill_word = (
        "counted as zero"
        if spec["aggregation"]["agg"] == "sum"
        else "left empty"
    )
    lv = STOP if gap_share > GAP_STOP else WARN if gap_share > GAP_WARN else GO
    msg = (
        f"{_pct(gap_share)} of the periods have no data at all and were {fill_word}."
        if gap_share > 0
        else "No missing periods."
    )
    if lv == STOP:
        msg += (
            " With this many holes the forecast would mostly learn the holes."
        )
    if lv != GO:
        reframes.extend(_level_reframes(spec, n_series, n_obs, "gap_share"))
    checks.append(
        _check(
            "gap_share",
            round(gap_share, 4),
            {"warn": GAP_WARN, "stop": GAP_STOP},
            lv,
            msg,
        )
    )

    # 7. zeros
    zero_share = float((own_obs["y"] == 0).mean()) if len(own_obs) else 0.0
    lv = (
        STOP
        if zero_share > ZERO_STOP
        else WARN
        if zero_share > ZERO_WARN
        else GO
    )
    msg = f"{_pct(zero_share)} of the values are zero."
    if lv != GO:
        msg += (
            " Many zeros (sales only now and then) make percentage errors unstable; bigger groups or longer "
            "periods help."
        )
        reframes.extend(_level_reframes(spec, n_series, n_obs, "zero_share"))
    checks.append(
        _check(
            "zero_share",
            round(zero_share, 4),
            {"warn": ZERO_WARN, "stop": ZERO_STOP},
            lv,
            msg,
        )
    )

    # 8. identical duplicate raw rows
    rows_used = raw.get("n_rows_used") or 0
    dups = raw.get("n_duplicate_rows") or 0
    dup_share = dups / rows_used if rows_used else 0.0
    is_sum = (spec.get("aggregation") or {}).get("agg", "sum") == "sum"
    if is_sum:
        # Sum aggregation of transaction-level data: separate sales often
        # share the same date, IDs and amount (only the used columns are
        # compared), so repeats are expected and are summed. Info only.
        lv = GO
    elif dup_share > DUP_STOP:
        lv = STOP
    elif dup_share > DUP_WARN:
        lv = WARN
    else:
        lv = GO
    msg = (
        "No repeated rows."
        if dups == 0
        else f"{dups} rows ({_pct(dup_share)}) are exact copies of another row (same date, IDs and values)."
    )
    if dups and is_sum:
        msg += (
            " With sum aggregation this is normal (separate sales with the same date and amount); they are "
            "added up. Only remove them if the source really holds copies."
        )
    elif dups:
        msg += (
            " With average aggregation, copies pull the averages towards the repeated values; remove them "
            "in the source data if they are not real separate records."
        )
    checks.append(
        _check(
            "duplicate_rows",
            int(dups),
            "info only (sum)"
            if is_sum
            else {"warn": DUP_WARN, "stop": DUP_STOP},
            lv,
            msg,
        )
    )

    # 9. negative values (found in the raw rows; with
    # aggregation.drop_negative_rows they were removed)
    negs = raw.get("n_negative_rows") or 0
    dropped = raw.get("n_negative_rows_dropped") or 0
    # rows_used counts only the rows that were kept
    neg_rows_base = rows_used + dropped
    neg_share = negs / neg_rows_base if neg_rows_base else 0.0
    allow_neg = bool(spec["evaluation"].get("allow_negative"))
    drop_neg = (spec.get("aggregation") or {}).get("drop_negative_rows") is True
    lv = (
        GO
        if (drop_neg or allow_neg or negs == 0)
        else STOP
        if neg_share > NEG_STOP
        else WARN
    )
    if negs == 0:
        msg = "No negative values."
    elif drop_neg:
        msg = (
            f"{dropped} rows ({_pct(dropped / neg_rows_base if neg_rows_base else 0.0)}) with a negative value "
            "were dropped before aggregating; totals are gross of returns."
        )
    else:
        msg = (
            f"{negs} rows ({_pct(neg_share)}) have a negative value (for example returns)."
            + (
                " Negative forecasts are allowed in this setup."
                if allow_neg
                else " Forecasts are kept at zero or above, so these rows lower the totals."
            )
        )
    # two different choices: ignore the returns (drop) or model them (allow
    # negative)
    if lv != GO:
        reframes.append(
            _reframe(
                "Drop the negative rows before aggregating (totals become gross of returns)",
                {"aggregation.drop_negative_rows": True},
                "Ignores returns: only sales are added up and forecast.",
                fixes=["negative_values"],
            )
        )
        reframes.append(
            _reframe(
                "Allow negative forecasts (if returns are real and should be forecast)",
                {"evaluation.allow_negative": True},
                "Models returns: they stay in the totals and forecasts may go below zero.",
                fixes=["negative_values"],
            )
        )
    checks.append(
        _check(
            "negative_values",
            int(negs),
            {"warn": NEG_WARN, "stop": NEG_STOP},
            lv,
            msg,
        )
    )

    # 10. future values for every known-in-advance covariate (WARN: the
    # backtest then leaves the column out)
    known = [
        c["name"]
        for c in spec["columns"].get("covariates") or []
        if c.get("known_in_advance") is True
    ]
    if len(panel) and future_set:
        fut = panel[panel["ds"].isin(future_set)]
    elif last_obs is not None:
        fut = panel[panel["y"].isna() & (panel["ds"] > last_obs)]
    else:
        fut = panel.iloc[0:0]
    fut = fut.sort_values(["series_id", "ds"])
    expected = n_series * s["h"]
    for cov in known:
        filled = int(fut[cov].notna().sum()) if cov in fut.columns else 0
        coverage = filled / expected if expected else 0.0
        if coverage >= FUTURE_COVERAGE_MIN:
            lv, msg = (
                GO,
                f"Future values of {cov} are there for all {_units(spec, s['h'])} ahead.",
            )
        else:
            lv = WARN
            covered = 0
            if len(fut) and cov in fut.columns:
                ok_by_step = (
                    fut.assign(_ok=fut[cov].notna())
                    .groupby("ds")["_ok"]
                    .all()
                    .sort_index()
                )
                for v in ok_by_step.tolist():
                    if not v:
                        break
                    covered += 1
            msg = (
                f"'{cov}' is marked as known in advance, but its future values are missing ({_pct(coverage)} "
                f"filled for the next {_units(spec, s['h'])}). If you continue, the forecast will not use "
                f"{cov} as a future input. Add the planned values to the data, or mark it as not known in "
                "advance."
            )
            reframes.append(
                _reframe(
                    f"Mark {cov} as not known in advance",
                    {f"columns.covariates[{cov}].known_in_advance": False},
                    "It will then only be used as history, never as a future input.",
                    fixes=[f"future_covariate:{cov}"],
                )
            )
            if covered >= 1:
                reframes.append(
                    _reframe(
                        f"Shorten the forecast horizon to {_units(spec, covered)}",
                        {"horizon": covered},
                        f"Future values of {cov} exist for that many periods.",
                        fixes=[f"future_covariate:{cov}"],
                    )
                )
        checks.append(
            _check(
                f"future_covariate:{cov}",
                round(coverage, 4),
                FUTURE_COVERAGE_MIN,
                lv,
                msg,
            )
        )

    verdict = worst(c["level"] for c in checks)
    by_key: dict[tuple[str, str], dict]
    uniq, by_key = [], {}
    # one entry per suggestion; the problems it fixes are merged
    for r in reframes:
        key = (
            r["action"],
            json.dumps(r["changes"], sort_keys=True, default=str),
        )
        if key in by_key:
            by_key[key]["fixes"] = list(
                dict.fromkeys(by_key[key]["fixes"] + r["fixes"])
            )
        else:
            by_key[key] = dict(r, fixes=list(r["fixes"]))
            uniq.append(by_key[key])
    uniq = _verified(uniq, checks, own_obs, hist, need, n_obs, freq)
    problems = [c for c in checks if c["level"] != GO]
    if verdict == GO:
        headline = "GO: the data looks good for forecasting."
    elif verdict == WARN:
        headline = (
            f"WARN: the data can be used, but there {'is' if len(problems) == 1 else 'are'} "
            f"{len(problems)} thing{'s' if len(problems) != 1 else ''} you should know first."
        )
    else:
        n_stop = sum(c["level"] == STOP for c in checks)
        headline = (
            f"STOP: the data cannot support this forecast as set up. {n_stop} problem"
            f"{'s' if n_stop != 1 else ''} must be fixed first."
        )
    facts = {
        "n_series": n_series,
        "n_series_total": total,
        "n_observed_periods": n_obs,
        "first_ds": str(pd.Timestamp(periods[0]).date()) if periods else None,
        "last_observed_ds": str(pd.Timestamp(last_obs).date())
        if last_obs is not None
        else None,
        "future_ds": sorted(
            {str(pd.Timestamp(d).date()) for d in fut["ds"].unique()}
        )
        if len(fut)
        else [],
        "dropped_incomplete_period": raw.get("dropped_incomplete_period"),
        "gb_scanned": raw.get("gb_scanned"),
        "source": raw.get("source"),
        "n_raw_rows": raw.get("n_raw_rows"),
        "n_rows_used": raw.get("n_rows_used"),
        "n_negative_rows": int(negs),
        "n_negative_rows_dropped": int(dropped),
        "leading_cells": raw.get("leading_cells"),
        "splits": splits,
    }
    return {
        "verdict": verdict,
        "headline": headline,
        "summary": [c["message"] for c in problems]
        or [c["message"] for c in checks[:3]],
        "checks": checks,
        "reframe": uniq if verdict != GO else [],
        "facts": facts,
        "thresholds": THRESHOLDS,
        "spec_name": spec.get("name"),
        "title": spec.get("title"),
    }


# Final-test windows (how far back the forecast is tested) offered during
# intake, per frequency: (periods, description).
TEST_WINDOWS = {
    "W": (
        (13, "a quarter"),
        (26, "half a year"),
        (52, "a year"),
        (104, "two years"),
    ),
    "M": (
        (6, "half a year"),
        (12, "a year"),
        (13, "a year and a month"),
        (24, "two years"),
    ),
    "D": (
        (28, "four weeks"),
        (91, "a quarter"),
        (182, "half a year"),
        (365, "a year"),
    ),
}


def check_test_windows(
    panel: pd.DataFrame,
    spec: dict,
    raw_stats: dict | None,
    windows: list[int] | None = None,
) -> list[dict]:
    """Runs the quality check once per final-test window on the same panel.

    The panel does not depend on the evaluation settings, so one data load
    serves every choice. Without `windows`, the TEST_WINDOWS for the spec's
    frequency are checked, plus the spec's default, all at least one horizon
    long. Each result: periods, hint, default, verdict, problems ((check name,
    level) pairs that are not GO), needs (periods of history the test setup
    needs) and history (periods the data has).
    """
    s = eval_settings(spec)
    default = default_final_test_periods(s["freq"], s["h"])
    hints = dict(TEST_WINDOWS.get(s["freq"], ()))
    if windows is None:
        windows = sorted(n for n in hints if n >= s["h"])
        # The default is listed unless a window within 10% of it already is.
        if not any(abs(n - default) <= 0.1 * default for n in windows):
            windows = sorted([*windows, default])
    out = []
    for n in windows:
        variant = copy.deepcopy(spec)
        variant.setdefault("evaluation", {})["final_test_periods"] = int(n)
        report = run_checks(panel, variant, raw_stats)
        hist: dict = next(
            (c for c in report["checks"] if c["name"] == "history_length"), {}
        )
        threshold = hist.get("threshold")
        out.append(
            {
                "periods": int(n),
                "hint": hints.get(int(n), ""),
                "default": int(n) == default,
                "verdict": report["verdict"],
                "problems": [
                    (c["name"], c["level"])
                    for c in report["checks"]
                    if c["level"] != GO
                ],
                "needs": threshold.get("hard_minimum")
                if isinstance(threshold, dict)
                else None,
                "history": hist.get("value"),
            }
        )
    return out


def _jsonable(obj):
    if isinstance(obj, dict):
        return {str(k): _jsonable(v) for k, v in obj.items()}
    if isinstance(obj, (list, tuple)):
        return [_jsonable(v) for v in obj]
    if isinstance(obj, np.integer):
        return int(obj)
    if isinstance(obj, np.floating):
        return None if np.isnan(obj) else float(obj)
    if isinstance(obj, float) and np.isnan(obj):
        return None
    return obj


def to_markdown(report: dict) -> str:
    """Plain-language markdown summary of a data quality report."""
    title = report.get("title") or report.get("spec_name") or "forecast"
    f = report["facts"]
    lines = [f"# Data check: {title}", "", f"**{report['headline']}**", ""]
    lines.append(
        f"{f['n_series']} series, {f['n_observed_periods']} periods of history "
        f"({f['first_ds']} to {f['last_observed_ds']})."
        if f.get("first_ds")
        else "No usable history."
    )
    if f.get("dropped_incomplete_period"):
        lines.append(
            f"The last period ({f['dropped_incomplete_period']['ds']}) looked incomplete and was left out; "
            "it is forecast instead."
        )
    if f.get("gb_scanned") is not None:
        lines.append(f"BigQuery scanned {f['gb_scanned']:.2f} GB.")
    lines.append("")
    if report["verdict"] != GO:
        lines += (
            ["## What needs attention", ""]
            + [f"- {m}" for m in report["summary"]]
            + [""]
        )
    if report.get("reframe"):
        lines += ["## What you can change", ""]
        for name, level, items in grouped_reframes(report):
            lines.append(
                f"**{group_label(name, level, report['verdict'])}:**"
                + ("" if items else f" {NO_FIX}")
            )
            for r in items:
                also = also_fixes(r, name, report)
                lines.append(f"- {r['action']}{also}: {r['why']}")
            lines.append("")
    lines += [
        "## All checks",
        "",
        "| Check | Result | What it means |",
        "|---|---|---|",
    ]
    for c in report["checks"]:
        name = CHECK_TITLES.get(c["name"]) or c["name"].replace(
            "future_covariate:", "Future values of "
        )
        lines.append(
            f"| {name} | {c['level']} | {str(c['message']).replace('|', '/')} |"
        )
    sp = f.get("splits") or {}
    if sp:
        lines += [
            "",
            f"Test setup: {sp.get('n_cutoffs')} cutoffs every {sp.get('step')} periods, horizon "
            f"{sp.get('horizon')}, final test {sp.get('final_test_periods')} periods; needs "
            f"{sp.get('required_periods')} periods, has {sp.get('n_obs')}.",
        ]
    lines.append("")
    return "\n".join(lines)


def render_report(report: dict) -> tuple[dict, str]:
    """Render the quality report as ``(jsonable_dict, markdown_text)``.

    The first item is ready for ``quality_report.json`` (NaN as null,
    non-JSON values stringified); the second is ``quality_report.md``.
    """
    saved = json.loads(
        json.dumps(_jsonable(report), sort_keys=True, default=str)
    )
    return saved, to_markdown(report)
