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

"""Executive facts, number verification, template reading, HTML and PDF reports.

Every figure in the executive summary and scoreboard is computed
deterministically in ``build_exec_facts``; ``unknown_numbers`` verifies that a
model-written reading uses only numbers grounded in ``exec_facts``.
"""

from __future__ import annotations

import html
import io
import math
import os
import re
import textwrap
from typing import Any

import matplotlib

matplotlib.use("Agg")
import pandas as pd
from matplotlib.backends.backend_agg import FigureCanvasAgg
from matplotlib.backends.backend_pdf import PdfPages
from matplotlib.figure import Figure

from . import charts
from . import metrics as metrics_lib
from . import spec as spec_lib

SCHEMA_VERSION = 1
VERDICT_MARGIN_PCT = 5.0
UNITS = {"W": "week", "D": "day", "M": "month"}
VERDICTS = {
    "earned": "the model earned its place",
    "level": (
        "the model is about level with the best comparison method, "
        "so that method may be enough"
    ),
    "simple_won": (
        "a comparison method beat TimesFM; treat this forecast with caution"
    ),
    "unknown": "the model could not be compared with the comparison methods",
}
VERDICT_CLASS = {
    "earned": "win",
    "level": "tie",
    "simple_won": "loss",
    "unknown": "tie",
}
TEMPLATE_PATH = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
    "assets",
    "dashboard_template.html",
)

# Regex matching numbers, scientific notation, percentages, and compact values.
_PROSE_NUM_RE = re.compile(
    r"(?<![A-Za-z0-9_])[$€£]?[+-]?\d(?:[\d,]*\d)?(?:\.\d+)?"
    r"(?:[eE][+-]?\d+|[kKmMbB])?(?:\s*%)?"
)
_TEMPLATE_TOKEN_RE = re.compile(r"\{\{([A-Z_]+)\}\}")
_ISO_DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
_COMPACT_MULT = {"k": 1e3, "m": 1e6, "b": 1e9}


def _num(value: Any) -> float | None:
    try:
        v = float(value)
    except (TypeError, ValueError):
        return None
    return v if math.isfinite(v) else None


def _r(value: Any, digits: int = 6) -> float | None:
    v = _num(value)
    return None if v is None else round(v, digits)


def fmt_pct(value: Any, decimals: int = 1, signed: bool = False) -> str:
    """Format a ratio (e.g. 0.195 -> '19.5%')."""
    v = _num(value)
    if v is None:
        return "n/a"
    pct = v * 100.0
    if abs(pct) < 0.5 * (10**-decimals):
        pct = 0.0
    return f"{pct:+.{decimals}f}%" if signed else f"{pct:.{decimals}f}%"


def fmt_num(value: Any, decimals: int = 0) -> str:
    """Format a number with thousands separators."""
    v = _num(value)
    return "n/a" if v is None else f"{v:,.{decimals}f}"


def period_unit(freq: str, n: int = 2) -> str:
    unit = UNITS.get(str(freq or "").upper()[:1], "period")
    return unit if int(n) == 1 else f"{unit}s"


def _esc(value: Any) -> str:
    return html.escape("" if value is None else str(value), quote=True)


def _extract_method_dict(block: Any, method: str) -> dict[str, float]:
    """Extract {metric_name: float} for `method` from a summary, scores, or flat dict."""
    if not isinstance(block, dict):
        return {}
    summary = (
        block.get("summary")
        if isinstance(block.get("summary"), dict)
        else (
            block.get("scores")
            if isinstance(block.get("scores"), dict)
            else block
        )
    )
    if not isinstance(summary, dict):
        return {}
    entry = summary.get(method)
    out: dict[str, float] = {}
    if isinstance(entry, dict):
        out = {
            str(k): v
            for k, raw in entry.items()
            if (v := _num(raw)) is not None
        }
    else:
        scalar = _num(entry)
        if scalar is not None:
            out = {"wmape": scalar, "asym_wmape": scalar}
    scores_mae = block.get("scores_mae")
    if isinstance(scores_mae, dict) and "mae" not in out:
        mae_val = _num(scores_mae.get(method))
        if mae_val is not None:
            out["mae"] = mae_val
    return out


def _primary_score(block: Any, method: str, metric: str) -> float | None:
    m_dict = _extract_method_dict(block, method)
    for key in (metric, "asym_wmape", "wmape", "mae", "error"):
        if key in m_dict:
            return m_dict[key]
    return None


def _verdict_code(
    final_pct: float | None,
    backtest_pct: float | None,
    wins: int,
    n_cutoffs: int,
    requires_majority: bool = False,
    series_wins: int = 0,
    series_scored: int = 0,
    *,
    tf_final_err: float | None = None,
    best_base_err: float | None = None,
) -> str:
    if (
        best_base_err is not None
        and best_base_err == 0.0
        and tf_final_err is not None
    ):
        if tf_final_err > 0.0:
            return "simple_won"
        if final_pct is None:
            final_pct = 0.0
    if final_pct is None:
        return "unknown"
    if final_pct <= -metrics_lib.TIE_PCT or (
        backtest_pct is not None and backtest_pct <= -VERDICT_MARGIN_PCT
    ):
        return "simple_won"
    majority_ok = True
    if requires_majority and series_scored > 0:
        majority_ok = (2 * series_wins) >= series_scored
    if (
        final_pct >= VERDICT_MARGIN_PCT
        and (backtest_pct is None or backtest_pct >= VERDICT_MARGIN_PCT)
        and (n_cutoffs == 0 or 2 * wins > n_cutoffs)
        and majority_ok
    ):
        return "earned"
    return "level"


def build_exec_facts(
    spec: dict,
    scores: dict,
    forecast_df: pd.DataFrame,
    quality_summary: dict | None = None,
    previous_run: dict | None = None,
) -> dict:
    """Extract deterministic headline metrics and formatted strings for reporting."""
    spec = spec or {}
    scores = scores or {}
    settings = scores.get("settings") or {}
    ev = spec.get("evaluation") or {}
    agg = spec.get("aggregation") or {}

    freq = str(
        settings.get("frequency") or agg.get("frequency") or "W"
    ).upper()[:1]
    horizon = int(
        _num(settings.get("horizon")) or _num(spec.get("horizon")) or 0
    )
    metric = str(settings.get("metric") or ev.get("metric") or "asym_wmape")
    u = float(
        _num(settings.get("under_penalty"))
        or _num((spec.get("business") or {}).get("under_penalty"))
        or 1.0
    )
    pq = _num(settings.get("point_quantile"))
    if pq is None:
        pq = spec_lib.point_quantile(spec)
    pq_src = str(
        settings.get("point_quantile_source")
        or spec_lib.point_quantile_source(spec)
    )

    fc = charts.normalise_forecast_df(forecast_df)
    periods = sorted(fc["period"].unique()) if not fc.empty else []
    series_ids = sorted(fc["series_id"].unique()) if not fc.empty else []
    if not horizon and periods:
        horizon = len(periods)
    n_series = (
        len(series_ids)
        or int(_num((scores.get("forecast") or {}).get("n_series")) or 0)
        or len(scores.get("per_series") or [])
    )

    total_point = float(fc["point"].sum()) if not fc.empty else 0.0
    total_p10 = float(fc["p10"].sum()) if not fc.empty else 0.0
    total_p90 = float(fc["p90"].sum()) if not fc.empty else 0.0

    period_rows: list[dict[str, Any]] = []
    if not fc.empty:
        per_df = fc.groupby("period", sort=True)[["p10", "point", "p90"]].sum()
        for p, row in per_df.iterrows():
            period_rows.append(
                {
                    "period": str(p),
                    "label": str(p),
                    "p10": _r(row["p10"], 2),
                    "point": _r(row["point"], 2),
                    "expected": _r(row["point"], 2),
                    "p90": _r(row["p90"], 2),
                }
            )

    ft_block = scores.get("final_test") or {}
    bt_block = scores.get("backtest") or {}
    ft_sum = (
        ft_block.get("summary")
        if isinstance(ft_block.get("summary"), dict)
        else (
            ft_block.get("scores")
            if isinstance(ft_block.get("scores"), dict)
            else ft_block
        )
    )
    methods = list(
        scores.get("methods")
        or (
            [
                k
                for k in ft_sum
                if k in ("timesfm", "seasonal_naive", "moving_average", "arima")
            ]
            if isinstance(ft_sum, dict)
            else []
        )
        or ["timesfm", "seasonal_naive", "moving_average"]
    )
    baselines = [m for m in methods if m != "timesfm"]
    raw_labels = dict(scores.get("method_labels") or {})
    labels = {
        m: raw_labels.get(
            m,
            "TimesFM" if m == "timesfm" else m.replace("_", " ").capitalize(),
        )
        for m in methods
    }

    ft_scores: dict[str, float] = {}
    ft_details: dict[str, dict[str, float]] = {}
    for m in methods:
        md = _extract_method_dict(ft_block, m)
        if md:
            ft_details[m] = {k: round(v, 6) for k, v in md.items()}
        sc = _primary_score(ft_block, m, metric)
        if sc is not None:
            ft_scores[m] = round(sc, 6)

    bt_scores: dict[str, float] = {}
    bt_details: dict[str, dict[str, float]] = {}
    for m in methods:
        md = _extract_method_dict(bt_block, m)
        if md:
            bt_details[m] = {k: round(v, 6) for k, v in md.items()}
        sc = _primary_score(bt_block, m, metric)
        if sc is not None:
            bt_scores[m] = round(sc, 6)

    tf_ft = ft_scores.get("timesfm")
    tf_ft_wmape = (ft_details.get("timesfm") or {}).get("wmape", tf_ft)
    tf_ft_mae = (ft_details.get("timesfm") or {}).get("mae")
    tf_bt = bt_scores.get("timesfm")
    tf_bt_wmape = (bt_details.get("timesfm") or {}).get("wmape", tf_bt)

    avail_bases = [b for b in baselines if b in ft_scores]
    best_base = ft_block.get("best_baseline")
    if best_base not in avail_bases:
        best_base = (
            min(avail_bases, key=lambda b: ft_scores[b])
            if avail_bases
            else None
        )
    best_base_err = ft_scores.get(best_base) if best_base else None

    avail_all = [m for m in methods if m in ft_scores]
    winner = ft_block.get("winner")
    if winner not in avail_all:
        winner = (
            min(avail_all, key=lambda m: ft_scores[m])
            if avail_all
            else "timesfm"
        )

    imp_pct = _num(ft_block.get("improvement_vs_best_baseline_pct"))
    if (
        best_base_err is not None
        and best_base_err == 0.0
        and tf_ft is not None
        and tf_ft > 0.0
    ):
        imp_pct = None
    elif imp_pct is None and tf_ft is not None and best_base_err is not None:
        imp_pct = metrics_lib.error_reduction_pct(tf_ft, best_base_err)
        if imp_pct is None and best_base_err == 0.0 and tf_ft == 0.0:
            imp_pct = 0.0

    beat_baselines = bool(
        tf_ft is not None
        and best_base_err is not None
        and tf_ft < best_base_err
    )

    avail_bt_bases = [b for b in baselines if b in bt_scores]
    bt_best_base = (
        min(avail_bt_bases, key=lambda b: bt_scores[b])
        if avail_bt_bases
        else None
    )
    bt_best_err = bt_scores.get(bt_best_base) if bt_best_base else None
    bt_imp_pct = (
        metrics_lib.error_reduction_pct(tf_bt, bt_best_err)
        if tf_bt is not None and bt_best_err is not None
        else None
    )

    cutoffs = (
        bt_block.get("cutoffs") or bt_block.get("per_window")
        if isinstance(bt_block, dict)
        else []
    )
    cutoffs = cutoffs if isinstance(cutoffs, list) else []
    bt_wins = 0
    for c in cutoffs:
        c_scores = (c or {}).get("scores") or c or {}
        c_vals = {
            m: s
            for m in methods
            if (s := _primary_score(c_scores, m, metric)) is not None
        }
        if c_vals and min(c_vals, key=lambda m: c_vals[m]) == "timesfm":
            bt_wins += 1

    per_series = scores.get("per_series") or []
    series_wins = 0
    series_scored = 0
    for ps in per_series:
        ps_ft = (ps or {}).get("final_test") or ps or {}
        ps_vals = {
            m: s
            for m in methods
            if (s := _primary_score(ps_ft, m, metric)) is not None
        }
        if ps_vals:
            series_scored += 1
            if min(ps_vals, key=lambda m: ps_vals[m]) == "timesfm":
                series_wins += 1

    requires_majority = bool(ev.get("verdict_requires_majority", False))
    v_code = _verdict_code(
        imp_pct,
        bt_imp_pct,
        bt_wins,
        len(cutoffs),
        requires_majority=requires_majority,
        series_wins=series_wins,
        series_scored=series_scored,
        tf_final_err=tf_ft,
        best_base_err=best_base_err,
    )
    v_text = VERDICTS[v_code]

    data_end_date = (
        str(ft_block.get("end") or scores.get("data_end_date") or "")[:10]
        or None
    )
    fc_meta = scores.get("forecast") or {}
    fc_start = (
        periods[0]
        if periods
        else (str(fc_meta.get("start") or "")[:10] or None)
    )
    fc_end = (
        periods[-1] if periods else (str(fc_meta.get("end") or "")[:10] or None)
    )

    formatted_set: set[str] = set()
    for val in (
        tf_ft,
        tf_ft_wmape,
        tf_bt,
        tf_bt_wmape,
        best_base_err,
        bt_best_err,
        *ft_scores.values(),
        *bt_scores.values(),
    ):
        if val is not None:
            formatted_set.add(f"{val:.4f}")
            formatted_set.add(f"{val:.3f}")
            formatted_set.add(fmt_pct(val, 1))
            formatted_set.add(fmt_pct(val, 0))
    if imp_pct is not None:
        formatted_set.add(f"{imp_pct:.1f}%")
        formatted_set.add(f"{abs(imp_pct):.1f}%")
        formatted_set.add(f"{abs(imp_pct):.0f}%")
    for tot in (total_point, total_p10, total_p90):
        formatted_set.add(fmt_num(tot, 0))
        formatted_set.add(fmt_num(tot, 2))
        compact = charts.fmt_compact(tot)
        if compact:
            formatted_set.add(compact)
            formatted_set.add(f"${compact}")
    for count_val in (
        horizon,
        n_series,
        len(cutoffs),
        bt_wins,
        series_wins,
        series_scored,
    ):
        formatted_set.add(str(count_val))

    run_id = str(scores.get("run_id") or spec.get("name") or "forecast")
    target = str((spec.get("columns") or {}).get("target") or "value")

    return {
        "schema_version": SCHEMA_VERSION,
        "run_id": run_id,
        "title": str(spec.get("title") or spec.get("name") or "Forecast"),
        "metric": metric,
        "under_penalty": _r(u, 4),
        "point_quantile": _r(pq, 6),
        "point_quantile_pct": round((pq or 0.5) * 100),
        "point_quantile_source": pq_src,
        "frequency": freq,
        "unit": period_unit(freq, 1),
        "units": period_unit(freq, 2),
        "horizon": horizon,
        "series_count": n_series,
        "target": target,
        "data_end_date": data_end_date,
        "forecast_start": fc_start,
        "forecast_end": fc_end,
        "forecast_total": _r(total_point, 2),
        "forecast_p10_total": _r(total_p10, 2),
        "forecast_p90_total": _r(total_p90, 2),
        "forecast_range": {
            "p10": _r(total_p10, 2),
            "expected": _r(total_point, 2),
            "p90": _r(total_p90, 2),
        },
        "forecast": {
            "start": fc_start,
            "end": fc_end,
            "total_expected": _r(total_point, 2),
            "total_p10": _r(total_p10, 2),
            "total_p90": _r(total_p90, 2),
        },
        "periods": period_rows,
        "methods": methods,
        "method_labels": labels,
        "winner_model": winner,
        "winner": winner,
        "beat_baselines": beat_baselines,
        "best_baseline": best_base,
        "best_baseline_label": labels.get(best_base, best_base)
        if best_base
        else None,
        "best_baseline_error": _r(best_base_err, 6),
        "improvement_pct": _r(imp_pct, 2),
        "timesfm_final_error": _r(tf_ft, 6),
        "timesfm_final_wmape": _r(tf_ft_wmape, 6),
        "timesfm_final_mae": _r(tf_ft_mae, 6),
        "rolling_backtest_wmape": _r(tf_bt_wmape, 6),
        "timesfm_backtest_error": _r(tf_bt, 6),
        "final_test": {
            "metric": metric,
            "start": str(ft_block.get("start") or "")[:10] or None,
            "end": data_end_date,
            "periods": int(_num(ft_block.get("periods")) or horizon or 0),
            "timesfm": _r(tf_ft, 6),
            "wmape": _r(tf_ft_wmape, 6),
            "mae": _r(tf_ft_mae, 6),
            "best_baseline": best_base,
            "best_baseline_error": _r(best_base_err, 6),
            "improvement_pct": _r(imp_pct, 2),
            "winner": winner,
            "beat_baselines": beat_baselines,
            "scores": ft_scores,
            "baselines": {b: ft_details.get(b, {}) for b in baselines},
            "details": ft_details,
            "series_wins": series_wins,
            "series_scored": series_scored,
        },
        "backtest": {
            "metric": metric,
            "timesfm": _r(tf_bt, 6),
            "wmape": _r(tf_bt_wmape, 6),
            "best_baseline": bt_best_base,
            "best_baseline_error": _r(bt_best_err, 6),
            "improvement_pct": _r(bt_imp_pct, 2),
            "timesfm_wins": bt_wins,
            "n_cutoffs": len(cutoffs),
            "scores": bt_scores,
            "details": bt_details,
        },
        "verdict": {
            "code": v_code,
            "text": v_text,
            "beat_baselines": beat_baselines,
        },
        "quality_summary": quality_summary,
        "previous_run": previous_run,
        "formatted_numbers": sorted(formatted_set),
        "allowed_numbers": sorted(formatted_set),
    }


_PLAIN_TOP_KEYS = (
    "horizon",
    "series_count",
    "forecast_total",
    "forecast_p10_total",
    "forecast_p90_total",
    "timesfm_final_mae",
)
_RATIO_TOP_KEYS = (
    "best_baseline_error",
    "timesfm_final_error",
    "timesfm_final_wmape",
    "rolling_backtest_wmape",
    "timesfm_backtest_error",
)
_PCT_TOP_KEYS = ("improvement_pct",)
_DATE_TOP_KEYS = ("data_end_date", "forecast_start", "forecast_end")


def _add_num(dest: list[float], value: Any) -> None:
    if isinstance(value, bool):
        return
    v = _num(value)
    if v is not None:
        dest.append(v)


def _add_date(dest: set[str], value: Any) -> None:
    if isinstance(value, str):
        s = value.strip()[:10]
        if _ISO_DATE_RE.fullmatch(s):
            dest.add(s.lower())


def _collect_metric_dict(
    entry: Any, plain_facts: list[float], ratio_facts: list[float]
) -> None:
    if not isinstance(entry, dict):
        return
    for k, raw in entry.items():
        if k == "mae":
            _add_num(plain_facts, raw)
        elif k in ("asym_wmape", "wmape", "bias", "error"):
            _add_num(ratio_facts, raw)


def _collect_facts(
    exec_facts: dict[str, Any],
) -> tuple[list[float], list[float], list[float], set[str], set[str]]:
    """Collect grounded numeric facts from an explicit allowlist of computed fields.

    Returns (plain_facts, ratio_facts, pct_facts, known_dates, known_labels).
    Dates, run_id, labels, quality_summary internals/thresholds, and non-ratio
    config scalars (under_penalty, point_quantile) are never turned into
    free-floating numeric facts.
    """
    f = exec_facts if isinstance(exec_facts, dict) else {}
    plain: list[float] = []
    ratios: list[float] = []
    pcts: list[float] = []
    dates: set[str] = set()
    labels: set[str] = set()

    for k in _PLAIN_TOP_KEYS:
        _add_num(plain, f.get(k))
    for k in _RATIO_TOP_KEYS:
        _add_num(ratios, f.get(k))
    for k in _PCT_TOP_KEYS:
        _add_num(pcts, f.get(k))
    for k in _DATE_TOP_KEYS:
        _add_date(dates, f.get(k))

    fc_range = f.get("forecast_range")
    if isinstance(fc_range, dict):
        for k in ("p10", "expected", "p90"):
            _add_num(plain, fc_range.get(k))

    fc_block = f.get("forecast")
    if isinstance(fc_block, dict):
        for k in ("total_expected", "total_p10", "total_p90"):
            _add_num(plain, fc_block.get(k))
        _add_date(dates, fc_block.get("start"))
        _add_date(dates, fc_block.get("end"))

    for row in f.get("periods") or []:
        if isinstance(row, dict):
            _add_date(dates, row.get("period"))
            _add_date(dates, row.get("label"))
            for k in ("p10", "point", "expected", "p90"):
                _add_num(plain, row.get(k))

    ft = f.get("final_test")
    if isinstance(ft, dict):
        _add_date(dates, ft.get("start"))
        _add_date(dates, ft.get("end"))
        for k in ("periods", "mae", "series_wins", "series_scored"):
            _add_num(plain, ft.get(k))
        for k in ("timesfm", "wmape", "best_baseline_error"):
            _add_num(ratios, ft.get(k))
        _add_num(pcts, ft.get("improvement_pct"))
        if isinstance(ft.get("scores"), dict):
            for val in ft["scores"].values():
                _add_num(ratios, val)
        for group_key in ("baselines", "details"):
            grp = ft.get(group_key)
            if isinstance(grp, dict):
                for entry in grp.values():
                    _collect_metric_dict(entry, plain, ratios)

    bt = f.get("backtest")
    if isinstance(bt, dict):
        for k in ("timesfm_wins", "n_cutoffs"):
            _add_num(plain, bt.get(k))
        for k in ("timesfm", "wmape", "best_baseline_error"):
            _add_num(ratios, bt.get(k))
        _add_num(pcts, bt.get("improvement_pct"))
        if isinstance(bt.get("scores"), dict):
            for val in bt["scores"].values():
                _add_num(ratios, val)
        if isinstance(bt.get("details"), dict):
            for entry in bt["details"].values():
                _collect_metric_dict(entry, plain, ratios)

    prev = f.get("previous_run")
    if isinstance(prev, dict):
        _add_date(dates, prev.get("data_end"))
        _add_date(dates, prev.get("previous_data_end"))
        _add_num(ratios, prev.get("error"))

    raw_labels = f.get("method_labels")
    if isinstance(raw_labels, dict):
        for lbl in raw_labels.values():
            if isinstance(lbl, str) and re.search(r"\d", lbl):
                labels.add(lbl.strip())
    best_lbl = f.get("best_baseline_label")
    if isinstance(best_lbl, str) and re.search(r"\d", best_lbl):
        labels.add(best_lbl.strip())

    return plain, ratios, pcts, dates, labels


def reading_facts(exec_facts: dict[str, Any]) -> dict[str, Any]:
    """Compact, JSON-able subset of `exec_facts` for the Gemini reading prompt.

    Excludes `run_id`, `quality_summary` internals/thresholds, config scalars
    (`under_penalty`, `point_quantile*`), and duplicate aliases so every number
    shown to Gemini is allowed by `unknown_numbers()`.
    """
    f = exec_facts if isinstance(exec_facts, dict) else {}
    out: dict[str, Any] = {}
    for key in (
        "title",
        "target",
        "metric",
        "frequency",
        "unit",
        "units",
        "horizon",
        "series_count",
        "data_end_date",
        "forecast_start",
        "forecast_end",
        "forecast_total",
        "forecast_p10_total",
        "forecast_p90_total",
        "methods",
        "method_labels",
        "winner_model",
        "beat_baselines",
        "best_baseline",
        "best_baseline_label",
        "best_baseline_error",
        "improvement_pct",
        "timesfm_final_error",
        "timesfm_final_wmape",
        "timesfm_final_mae",
        "rolling_backtest_wmape",
        "timesfm_backtest_error",
    ):
        if key in f and f[key] is not None:
            out[key] = f[key]

    periods = f.get("periods")
    if isinstance(periods, list):
        out["periods"] = [
            {
                k: row[k]
                for k in ("period", "p10", "point", "p90")
                if k in row and row[k] is not None
            }
            for row in periods
            if isinstance(row, dict)
        ]

    ft = f.get("final_test")
    if isinstance(ft, dict):
        out["final_test"] = {
            k: ft[k]
            for k in (
                "metric",
                "start",
                "end",
                "periods",
                "timesfm",
                "wmape",
                "mae",
                "best_baseline",
                "best_baseline_error",
                "improvement_pct",
                "winner",
                "beat_baselines",
                "scores",
                "series_wins",
                "series_scored",
            )
            if k in ft and ft[k] is not None
        }

    bt = f.get("backtest")
    if isinstance(bt, dict):
        out["backtest"] = {
            k: bt[k]
            for k in (
                "metric",
                "timesfm",
                "wmape",
                "best_baseline",
                "best_baseline_error",
                "improvement_pct",
                "timesfm_wins",
                "n_cutoffs",
                "scores",
            )
            if k in bt and bt[k] is not None
        }

    verdict = f.get("verdict")
    if isinstance(verdict, dict):
        out["verdict"] = {
            k: verdict[k]
            for k in ("code", "text", "beat_baselines")
            if k in verdict and verdict[k] is not None
        }

    q_sum = f.get("quality_summary")
    if isinstance(q_sum, dict) and q_sum.get("verdict"):
        out["quality_verdict"] = str(q_sum["verdict"])

    prev = f.get("previous_run")
    if isinstance(prev, dict) and prev:
        prev_clean = {
            k: prev[k]
            for k in ("data_end", "previous_data_end", "error")
            if k in prev and prev[k] is not None
        }
        if prev_clean:
            out["previous_run"] = prev_clean

    return out


def _parse_number_token(
    token: str,
) -> tuple[float, float, bool, int, str | None, bool] | None:
    """Parse a number string into (value, multiplier, is_pct, decimals, explicit_sign, is_sci)."""
    s = token.strip()
    if not s:
        return None
    s = s.lstrip("$€£").strip()
    explicit_sign: str | None = None
    if s.startswith(("+", "-")):
        explicit_sign = s[0]
    is_pct = s.endswith("%")
    if is_pct:
        s = s[:-1].strip()
    is_sci = bool(re.search(r"[eE][+-]?\d+$", s))
    mult = 1.0
    if not is_sci and s and s[-1].lower() in _COMPACT_MULT:
        mult = _COMPACT_MULT[s[-1].lower()]
        s = s[:-1].strip()
    s_clean = s.replace(",", "")
    try:
        val = float(s_clean)
    except ValueError:
        return None
    if not math.isfinite(val):
        return None
    mantissa = re.split(r"[eE]", s_clean, maxsplit=1)[0]
    dec = len(mantissa.split(".", 1)[1]) if "." in mantissa else 0
    return val, mult, is_pct, dec, explicit_sign, is_sci


def _targets_for_sign(f: float, explicit_sign: str | None) -> tuple[float, ...]:
    if explicit_sign is not None:
        return (f,)
    return (f, abs(f))


def _token_matches_facts(
    token: str,
    plain_facts: list[float],
    ratio_facts: list[float],
    pct_facts: list[float],
    known_dates: set[str],
) -> bool:
    s = token.strip()
    if not s:
        return True
    if s.lower() in known_dates:
        return True
    parsed = _parse_number_token(s)
    if parsed is None:
        return True
    val, mult, is_pct, dec, explicit_sign, is_sci = parsed
    tol = max(abs(val) * 1e-4, 1e-9) if is_sci else (0.5 * (10.0**-dec) + 1e-6)

    if is_pct:
        for r in ratio_facts:
            for target in _targets_for_sign(r * 100.0, explicit_sign):
                if abs(val - target) <= tol:
                    return True
        for p in pct_facts:
            for target in _targets_for_sign(p, explicit_sign):
                if abs(val - target) <= tol:
                    return True
        return False

    if mult > 1.0:
        for f in plain_facts:
            for target in _targets_for_sign(f, explicit_sign):
                if abs(val - (target / mult)) <= tol:
                    return True
                if abs((val * mult) - target) <= tol * mult:
                    return True
        return False

    for pool in (plain_facts, ratio_facts, pct_facts):
        for f in pool:
            for target in _targets_for_sign(f, explicit_sign):
                if abs(val - target) <= tol:
                    return True
    return False


def _strip_known_non_metrics(
    text: str, known_dates: set[str], known_labels: set[str]
) -> str:
    """Mask ISO dates, exact method labels, quantile labels (P10/P90), and model versions."""
    masked = text
    for dt in re.findall(r"\b\d{4}-\d{2}-\d{2}\b", masked):
        if dt.lower() in known_dates:
            masked = masked.replace(dt, " ")
    for lbl in sorted(known_labels, key=len, reverse=True):
        masked = re.sub(re.escape(lbl), " ", masked, flags=re.I)
    masked = re.sub(r"\bP(10|20|30|40|50|60|70|80|90|5|95)\b", " ", masked)
    masked = re.sub(r"\bTimesFM\s+(2\.5|3\.0)\b", "TimesFM", masked, flags=re.I)
    return masked


def unknown_numbers(node_input: dict, exec_facts: dict) -> list[str]:
    """Return every number in `numbers_used` or `text` that is not in `exec_facts`."""
    if hasattr(node_input, "model_dump"):
        data = node_input.model_dump()
    elif isinstance(node_input, dict):
        data = node_input
    else:
        data = {"text": str(node_input or ""), "numbers_used": []}

    plain_facts, ratio_facts, pct_facts, known_dates, known_labels = (
        _collect_facts(exec_facts or {})
    )

    raw_text = str(data.get("text") or "")
    # The digits of a quantile label in the text ("P10", "P90") are not
    # numbers of the reading, but a model asked for every number it wrote
    # lists them. A bare 10 or 90 in the prose is still checked below.
    q_labels = set(
        re.findall(r"\bP(10|20|30|40|50|60|70|80|90|5|95)\b", raw_text)
    )
    candidates: list[str] = []
    for item in data.get("numbers_used") or []:
        tok = str(item).strip()
        if tok and tok.upper().lstrip("P") not in q_labels:
            candidates.append(tok)

    cleaned_text = _strip_known_non_metrics(raw_text, known_dates, known_labels)
    for match in _PROSE_NUM_RE.finditer(cleaned_text):
        tok = match.group(0).strip()
        if tok:
            candidates.append(tok)

    unknown: list[str] = []
    seen: set[str] = set()
    for tok in candidates:
        if tok in seen:
            continue
        if not _token_matches_facts(
            tok, plain_facts, ratio_facts, pct_facts, known_dates
        ):
            seen.add(tok)
            unknown.append(tok)
    return unknown


def template_reading(exec_facts: dict) -> str:
    """Deterministic 3-4 sentence plain-English reading built solely from `exec_facts`."""
    f = exec_facts or {}
    n_series = f.get("series_count", 1)
    horizon = f.get("horizon", 1)
    units = f.get("units") or period_unit(
        str(f.get("frequency") or "W"), horizon
    )
    tot = f.get("forecast_total")
    p10 = f.get("forecast_p10_total")
    p90 = f.get("forecast_p90_total")

    sentences: list[str] = []
    if tot is not None and p10 is not None and p90 is not None:
        sentences.append(
            f"Across {n_series} series over the next {horizon} {units}, "
            f"the expected total forecast is {fmt_num(tot, 0)} "
            f"(with a P10 to P90 range of {fmt_num(p10, 0)} to {fmt_num(p90, 0)})."
        )
    else:
        sentences.append(
            f"The forecast covers {n_series} series over a horizon of {horizon} {units}."
        )

    ft = f.get("final_test") or {}
    tf_err = _num(ft.get("timesfm", f.get("timesfm_final_error")))
    base_err = _num(ft.get("best_baseline_error", f.get("best_baseline_error")))
    base_label = (
        f.get("best_baseline_label")
        or ft.get("best_baseline")
        or f.get("best_baseline")
        or "the best baseline"
    )
    beat = f.get("beat_baselines", ft.get("beat_baselines", False))
    if tf_err is not None and base_err is not None:
        if beat:
            sentences.append(
                f"On the held-out final test window, TimesFM beat {base_label} "
                f"with an error of {fmt_pct(tf_err, 1)} versus {fmt_pct(base_err, 1)}."
            )
        else:
            sentences.append(
                f"On the held-out final test window, TimesFM did not beat {base_label}, "
                f"recording an error of {fmt_pct(tf_err, 1)} versus {fmt_pct(base_err, 1)}."
            )
    elif tf_err is not None:
        sentences.append(
            f"On the held-out final test window, TimesFM recorded an error of {fmt_pct(tf_err, 1)}."
        )

    bt = f.get("backtest") or {}
    bt_err = _num(bt.get("timesfm", f.get("rolling_backtest_wmape")))
    n_cutoffs = int(_num(bt.get("n_cutoffs")) or 0)
    if bt_err is not None and n_cutoffs > 0:
        sentences.append(
            f"Across {n_cutoffs} rolling backtest cutoffs, TimesFM averaged {fmt_pct(bt_err, 1)} error."
        )
    elif bt_err is not None:
        sentences.append(
            f"On the rolling backtest, TimesFM averaged {fmt_pct(bt_err, 1)} error."
        )

    verdict_text = (f.get("verdict") or {}).get("text")
    if verdict_text:
        sentences.append(f"Overall verdict: {verdict_text}.")

    return " ".join(sentences)


def _author_label(reading: dict | None) -> str:
    author = str((reading or {}).get("author") or "template").strip()
    if author.lower() in ("gemini", "written by gemini"):
        return "written by Gemini"
    return (
        f"template ({author})" if author.lower() != "template" else "template"
    )


def render_html(
    spec: dict,
    exec_facts: dict,
    reading: dict,
    scores: dict,
    forecast_df: pd.DataFrame,
    final_test_df: pd.DataFrame | None = None,
    quality_summary: dict | None = None,
    previous_run: dict | None = None,
) -> str:
    """Render a self-contained HTML dashboard report."""
    spec = spec or {}
    f = exec_facts or build_exec_facts(
        spec,
        scores,
        forecast_df,
        quality_summary=quality_summary,
        previous_run=previous_run,
    )
    reading = reading or {"text": template_reading(f), "author": "template"}
    author_tag = _author_label(reading)
    reading_text = str(reading.get("text") or template_reading(f))

    title = str(
        f.get("title") or spec.get("title") or spec.get("name") or "Forecast"
    )
    run_id = str(f.get("run_id") or "forecast")
    data_end = str(f.get("data_end_date") or "n/a")
    model_version = spec_lib.timesfm_version(spec)

    header_html = (
        "<header>"
        f"<h1>Forecast results: {_esc(title)}</h1>"
        '<div class="meta-row">'
        f"<span><b>Run</b> {_esc(run_id)}</span>"
        f"<span><b>Model</b> TimesFM {_esc(model_version)}</span>"
        f"<span><b>Data end</b> {_esc(data_end)}</span>"
        f"<span><b>Horizon</b> {_esc(f.get('horizon'))} {_esc(f.get('units'))}</span>"
        f"<span><b>Series</b> {_esc(f.get('series_count'))}</span>"
        "</div></header>"
    )

    # Executive summary section
    v_info = f.get("verdict") or {}
    v_code = str(v_info.get("code") or "unknown")
    v_cls = VERDICT_CLASS.get(v_code, "tie")
    v_line = f"Verdict: {v_info.get('text') or VERDICTS.get(v_code, '')}."
    verdict_html = f'<p class="verdict {v_cls}" id="verdict">{_esc(v_line)}</p>'

    periods = f.get("periods") or []
    p_rows = "".join(
        f"<tr><td>{_esc(r.get('label') or r.get('period'))}</td>"
        f"<td>{_esc(fmt_num(r.get('p10'), 0))}</td>"
        f"<td>{_esc(fmt_num(r.get('point'), 0))}</td>"
        f"<td>{_esc(fmt_num(r.get('p90'), 0))}</td></tr>"
        for r in periods
    )
    p_total = (
        '<tr class="summary">'
        f"<td>Total ({_esc(f.get('horizon'))} {_esc(f.get('units'))})</td>"
        f"<td>{_esc(fmt_num(f.get('forecast_p10_total'), 0))}</td>"
        f"<td>{_esc(fmt_num(f.get('forecast_total'), 0))}</td>"
        f"<td>{_esc(fmt_num(f.get('forecast_p90_total'), 0))}</td></tr>"
    )
    exec_lead = (
        f"Expected total {f.get('target', 'value')} across "
        f"{f.get('series_count', 1)} series over the next "
        f"{f.get('horizon', 1)} {f.get('units', 'periods')}: "
        f"{fmt_num(f.get('forecast_total'), 0)} "
        f"(P10-P90 range: {fmt_num(f.get('forecast_p10_total'), 0)} to "
        f"{fmt_num(f.get('forecast_p90_total'), 0)})."
    )
    ft = f.get("final_test") or {}
    bt = f.get("backtest") or {}
    conf_bullets = [
        (
            fmt_pct(ft.get("timesfm", f.get("timesfm_final_error")), 1),
            f"TimesFM final-test error ({f.get('metric')}) vs "
            f"{fmt_pct(ft.get('best_baseline_error'), 1)} for "
            f"{f.get('best_baseline_label') or 'best baseline'}.",
        ),
        (
            fmt_pct(bt.get("timesfm", f.get("rolling_backtest_wmape")), 1),
            f"Rolling backtest mean error across {bt.get('n_cutoffs', 0)} cutoffs.",
        ),
        (
            str(f.get("winner_model") or "timesfm"),
            "Winning model on the held-out final test window.",
        ),
    ]
    facts_li = "".join(
        f"<li><b>{_esc(num)}</b> {_esc(desc)}</li>"
        for num, desc in conf_bullets
    )
    interp_paras = "".join(
        f"<p>{_esc(p.strip())}</p>"
        for p in re.split(r"\n\s*\n", reading_text)
        if p.strip()
    )
    executive_html = (
        '<section id="executive" class="exec"><h2>Executive summary</h2>'
        f'<p class="exec-lead">{_esc(exec_lead)}</p>'
        '<div class="exec-grid"><div>'
        '<table class="pct"><thead><tr><th>Period</th><th>Lower (P10)</th>'
        "<th>Expected</th><th>Upper (P90)</th></tr></thead>"
        f"<tbody>{p_rows}{p_total}</tbody></table>"
        "</div><div><h3>Confidence &amp; accuracy</h3>"
        f'<ul class="facts">{facts_li}</ul>{verdict_html}</div></div>'
        '<div class="interp" id="interpretation">'
        f"<h3>Reading of the numbers ({_esc(author_tag)})</h3>"
        f"{interp_paras}</div></section>"
    )

    # Track record section (optional)
    prev = previous_run or f.get("previous_run")
    track_html = ""
    if isinstance(prev, dict) and prev:
        prev_id = (
            prev.get("run_id") or prev.get("previous_run_id") or "previous"
        )
        prev_end = (
            prev.get("data_end") or prev.get("previous_data_end") or "n/a"
        )
        prev_err = prev.get("error")
        err_txt = (
            f" — error {fmt_pct(prev_err, 1)}" if prev_err is not None else ""
        )
        track_html = (
            '<section id="track-record"><h2>How the last forecast did</h2>'
            f"<p>Previous run <b>{_esc(prev_id)}</b> (data up to {_esc(prev_end)})"
            f"{_esc(err_txt)}.</p></section>"
        )

    # Scoreboard cards & baseline comparison chart
    methods = f.get("methods") or [
        "timesfm",
        "seasonal_naive",
        "moving_average",
    ]
    labels = f.get("method_labels") or {}
    ft_scores = ft.get("scores") or {}
    bt_scores = bt.get("scores") or {}
    winner = f.get("winner_model")
    score_rows = "".join(
        f'<tr class="{"summary" if m == winner else ""}">'
        f'<td class="text">{_esc(labels.get(m, m))}</td>'
        f'<td class="{"win" if m == winner else ""}">'
        f"{_esc(fmt_pct(ft_scores.get(m), 1))}</td>"
        f"<td>{_esc(fmt_pct(bt_scores.get(m), 1))}</td>"
        f'<td class="text">{"Winner" if m == winner else ""}</td></tr>'
        for m in methods
    )
    comp_svg = charts.baseline_comparison_svg(
        scores
        or {
            "final_test": {"summary": ft_scores},
            "backtest": {"summary": bt_scores},
        },
        final_test_df=final_test_df,
        metric=f.get("metric"),
    )
    cards_html = (
        '<section id="comparison"><h2>Baseline scoreboard</h2>'
        '<table><thead><tr><th class="text">Method</th>'
        "<th>Final Test Error</th><th>Rolling Backtest Error</th>"
        '<th class="text">Status</th></tr></thead>'
        f"<tbody>{score_rows}</tbody></table>"
        f'<div class="chart">{comp_svg}</div></section>'
    )

    # Per-series breakdown section
    per_series = (scores or {}).get("per_series") or []
    s_head = "".join(f"<th>{_esc(labels.get(m, m))}</th>" for m in methods)
    s_body_rows: list[str] = []
    metric_name = str(f.get("metric") or "asym_wmape")
    for ps in per_series:
        sid = str((ps or {}).get("series_id") or "")
        vol = _num((ps or {}).get("volume")) or 0.0
        ps_ft = (ps or {}).get("final_test") or {}
        errs = {m: _primary_score(ps_ft, m, metric_name) for m in methods}
        avail = {m: val for m, val in errs.items() if val is not None}
        row_win = min(avail, key=lambda m: avail[m]) if avail else None
        cells = "".join(
            f'<td class="{"win" if m == row_win else ""}">'
            f"{_esc(fmt_pct(errs.get(m), 1))}</td>"
            for m in methods
        )
        s_body_rows.append(
            f'<tr><td class="text">{_esc(sid)}</td>'
            f"<td>{_esc(fmt_num(vol, 0))}</td>{cells}"
            f'<td class="text">{_esc(labels.get(row_win, row_win or "n/a"))}</td></tr>'
        )
    series_html = (
        '<section id="series"><h2>Per-series breakdown</h2>'
        '<table><thead><tr><th class="text">Series</th><th>Volume</th>'
        f'{s_head}<th class="text">Winner</th></tr></thead>'
        f"<tbody>{''.join(s_body_rows)}</tbody></table></section>"
    )

    # Forecast fan chart and P10/P90 table
    fan_svg = charts.forecast_fan_svg(forecast_df)
    fc_norm = charts.normalise_forecast_df(forecast_df)
    max_rows = 100
    total_fc_rows = len(fc_norm)
    fc_table_rows = "".join(
        f'<tr><td class="text">{_esc(row["series_id"])}</td>'
        f"<td>{_esc(row['period'])}</td>"
        f"<td>{_esc(fmt_num(row['p10'], 2))}</td>"
        f"<td>{_esc(fmt_num(row['point'], 2))}</td>"
        f"<td>{_esc(fmt_num(row['p90'], 2))}</td></tr>"
        for _, row in fc_norm.head(max_rows).iterrows()
    )
    trunc_note = (
        f'<p class="muted small">Showing first {max_rows} of '
        f"{total_fc_rows:,} rows; see forecast.csv for all rows.</p>"
        if total_fc_rows > max_rows
        else ""
    )
    forecast_html = (
        '<section id="forecast"><h2>Future forecast (P10 / Point / P90)</h2>'
        f'<div class="chart">{fan_svg}</div>'
        f"{trunc_note}"
        '<table><thead><tr><th class="text">Series</th><th>Period</th>'
        "<th>P10</th><th>Point Forecast</th><th>P90</th></tr></thead>"
        f"<tbody>{fc_table_rows}</tbody></table></section>"
    )

    # Metadata & quality section
    q_verdict = (quality_summary or f.get("quality_summary") or {}).get(
        "verdict", "GO"
    )
    meta_html = (
        '<section id="metadata"><h2>Run details</h2><dl class="meta grid2">'
        f"<div><dt>Run ID</dt><dd>{_esc(run_id)}</dd></div>"
        f"<div><dt>Metric</dt><dd>{_esc(metric_name)} (u={_esc(f.get('under_penalty'))})</dd></div>"
        f"<div><dt>Data Quality</dt><dd>{_esc(q_verdict)}</dd></div>"
        f"<div><dt>Reading Author</dt><dd>{_esc(author_tag)}</dd></div>"
        "</dl></section>"
    )
    licence_html = (
        '<div class="licence">'
        f"TimesFM 3.0 weights are governed by {spec_lib.LICENCES['3.0']} "
        "(non-commercial use only)."
        "</div>"
        if model_version == "3.0"
        else ""
    )
    footer_html = (
        f"<div>TimesFM {_esc(model_version)} forecast report — "
        f"self-contained HTML dashboard.</div>{licence_html}"
    )

    if os.path.exists(TEMPLATE_PATH):
        with open(TEMPLATE_PATH, encoding="utf-8") as tmpl_f:
            page = tmpl_f.read()
    else:
        page = (
            "<!DOCTYPE html><html><head><meta charset='utf-8'>"
            "<title>{{PAGE_TITLE}}</title></head><body><main>"
            "{{HEADER}}{{EXECUTIVE}}{{TRACK_RECORD}}"
            "{{CARDS}}{{SERIES}}{{FORECAST}}{{METADATA}}"
            "<footer>{{FOOTER}}</footer></main></body></html>"
        )

    replacements = {
        "PAGE_TITLE": _esc(f"Forecast results: {title}"),
        "HEADER": header_html,
        "EXECUTIVE": executive_html,
        "TRACK_RECORD": track_html,
        "CARDS": cards_html,
        "SERIES": series_html,
        "FORECAST": forecast_html,
        "METADATA": meta_html,
        "FOOTER": footer_html,
    }
    return _TEMPLATE_TOKEN_RE.sub(
        lambda m: replacements.get(m.group(1), m.group(0)), page
    )


def render_pdf(
    spec: dict,
    exec_facts: dict,
    reading: dict,
    scores: dict,
    forecast_df: pd.DataFrame,
    final_test_df: pd.DataFrame | None = None,
    quality_summary: dict | None = None,
    previous_run: dict | None = None,
) -> bytes:
    """Render a multi-page PDF report using PdfPages into an io.BytesIO buffer."""
    spec = spec or {}
    f = exec_facts or build_exec_facts(
        spec,
        scores,
        forecast_df,
        quality_summary=quality_summary,
        previous_run=previous_run,
    )
    reading = reading or {"text": template_reading(f), "author": "template"}
    author_tag = _author_label(reading)
    reading_text = str(reading.get("text") or template_reading(f))

    title = str(
        f.get("title") or spec.get("title") or spec.get("name") or "Forecast"
    )
    run_id = str(f.get("run_id") or "forecast")
    a4 = (8.27, 11.69)

    def _new_page() -> Figure:
        fig = Figure(figsize=a4)
        FigureCanvasAgg(fig)
        return fig

    def _text_block(
        fig: Figure,
        y: float,
        text: str,
        size: float = 10,
        weight: str = "normal",
        width: int = 92,
        color: str = "#1d2430",
        x: float = 0.06,
    ) -> float:
        for line in textwrap.wrap(str(text), width) or [""]:
            fig.text(
                x,
                y,
                line,
                fontsize=size,
                fontweight=weight,
                color=color,
                va="top",
                parse_math=False,
            )
            y -= 0.0065 + size * 0.0016
        return y - 0.006

    buf = io.BytesIO()
    with charts.RENDER_LOCK:
        with PdfPages(
            buf,
            metadata={
                "CreationDate": None,
                "ModDate": None,
                "Title": f"Forecast results: {title}",
            },
        ) as pdf:
            # Page 1: Executive Summary, Reading, Track Record, and Scoreboard
            fig1 = _new_page()
            fig_tbl: Figure | None = None
            try:
                y = _text_block(
                    fig1, 0.95, f"Forecast results: {title}", 16, "bold", 65
                )
                y = _text_block(
                    fig1,
                    y,
                    f"Run {run_id} | Horizon: {f.get('horizon')} {f.get('units')} | "
                    f"Series: {f.get('series_count')} | Data end: {f.get('data_end_date') or 'n/a'}",
                    9,
                    color="#5b6575",
                )
                y = _text_block(fig1, y - 0.01, "Executive Summary", 13, "bold")
                lead = (
                    f"Expected total: {fmt_num(f.get('forecast_total'), 0)} "
                    f"(P10: {fmt_num(f.get('forecast_p10_total'), 0)}, "
                    f"P90: {fmt_num(f.get('forecast_p90_total'), 0)})."
                )
                y = _text_block(fig1, y, lead, 10.5, "bold")
                v_text = (f.get("verdict") or {}).get("text") or ""
                y = _text_block(
                    fig1, y, f"Verdict: {v_text}.", 10, "bold", color="#1a73e8"
                )

                y = _text_block(
                    fig1,
                    y - 0.01,
                    f"Reading of the numbers ({author_tag})",
                    11,
                    "bold",
                )
                y = _text_block(fig1, y, reading_text, 9.5, width=95)

                prev = previous_run or f.get("previous_run")
                if isinstance(prev, dict) and prev:
                    prev_id = (
                        prev.get("run_id")
                        or prev.get("previous_run_id")
                        or "previous"
                    )
                    prev_end = (
                        prev.get("data_end")
                        or prev.get("previous_data_end")
                        or "n/a"
                    )
                    prev_err = prev.get("error")
                    err_txt = (
                        f" — error {fmt_pct(prev_err, 1)}"
                        if prev_err is not None
                        else ""
                    )
                    y = _text_block(
                        fig1,
                        y - 0.01,
                        "How the last forecast did",
                        11,
                        "bold",
                    )
                    y = _text_block(
                        fig1,
                        y,
                        f"Previous run {prev_id} (data up to {prev_end}){err_txt}.",
                        9.5,
                        width=95,
                    )

                # Scoreboard table (spill to fresh page if Page 1 lacks room)
                methods = f.get("methods") or [
                    "timesfm",
                    "seasonal_naive",
                    "moving_average",
                ]
                labels = f.get("method_labels") or {}
                ft_scores = (f.get("final_test") or {}).get("scores") or {}
                bt_scores = (f.get("backtest") or {}).get("scores") or {}
                winner = f.get("winner_model")
                table_rows = [
                    [
                        labels.get(m, m),
                        fmt_pct(ft_scores.get(m), 1),
                        fmt_pct(bt_scores.get(m), 1),
                        "Winner" if m == winner else "",
                    ]
                    for m in methods
                ]
                th = min(0.035 * (len(table_rows) + 1), 0.25)
                if y - 0.045 - th < 0.08:
                    pdf.savefig(fig1)
                    fig_tbl = _new_page()
                    tbl_fig = fig_tbl
                    y_tbl = _text_block(
                        tbl_fig, 0.95, "Baseline Scoreboard", 12, "bold"
                    )
                else:
                    tbl_fig = fig1
                    y_tbl = _text_block(
                        tbl_fig, y - 0.015, "Baseline Scoreboard", 12, "bold"
                    )
                ax_t = tbl_fig.add_axes((0.06, max(0.08, y_tbl - th), 0.88, th))
                ax_t.axis("off")
                if table_rows:
                    tbl = ax_t.table(
                        cellText=table_rows,
                        colLabels=[
                            "Method",
                            "Final Test Error",
                            "Backtest Error",
                            "Status",
                        ],
                        loc="upper center",
                        cellLoc="center",
                    )
                    tbl.auto_set_font_size(False)
                    tbl.set_fontsize(8.5)
                    tbl.scale(1, 1.3)
                    for cell in tbl.get_celld().values():
                        cell.get_text().set_parse_math(False)
                pdf.savefig(tbl_fig)
            finally:
                fig1.clear()
                if fig_tbl is not None:
                    fig_tbl.clear()

            # Baseline comparison chart page
            fig_comp = charts.baseline_comparison_figure(
                scores
                or {
                    "final_test": {"summary": ft_scores},
                    "backtest": {"summary": bt_scores},
                },
                final_test_df=final_test_df,
                metric=f.get("metric"),
            )
            try:
                pdf.savefig(fig_comp)
            finally:
                fig_comp.clear()

            # Forecast fan chart page
            fig_fan = charts.forecast_fan_figure(forecast_df)
            try:
                pdf.savefig(fig_fan)
            finally:
                fig_fan.clear()

    return buf.getvalue()
