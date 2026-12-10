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

"""Matplotlib chart builders for HTML (inline SVG) and PDF reports.

Provides two chart families:
1. Forecast fan chart (future forecast + P10-P90 band, aggregate and top
   series).
2. Final-test / backtest actual vs TimesFM vs baselines comparison chart.
"""

from __future__ import annotations

import io
import math
import re
import threading
from typing import Any

import matplotlib

matplotlib.use("Agg")
import pandas as pd
from matplotlib.backends.backend_agg import FigureCanvasAgg
from matplotlib.figure import Figure
from matplotlib.ticker import FuncFormatter

RENDER_LOCK = threading.Lock()

METHOD_COLORS: dict[str, str] = {
    "timesfm": "#1a73e8",
    "seasonal_naive": "#80868b",
    "moving_average": "#e37400",
    "arima": "#188038",
    "best": "#137333",
}
EXTRA_COLORS: tuple[str, ...] = ("#9334e6", "#d01884", "#007b83")
HISTORY_COLOR = "#3c4043"
BAND_COLOR = "#aecbfa"


def _num(value: Any) -> float | None:
    """Finite float or None."""
    try:
        v = float(value)
    except (TypeError, ValueError):
        return None
    return v if math.isfinite(v) else None


def fmt_compact(value: Any) -> str:
    """Compact axis tick label (e.g. 1.2M, 45k, 120)."""
    v = _num(value)
    if v is None:
        return ""
    a = abs(v)
    for div, suf in ((1e9, "B"), (1e6, "M"), (1e3, "k")):
        if a >= div:
            return f"{v / div:.3g}{suf}"
    return f"{v:.3g}" if a < 100 else f"{v:.0f}"


def method_color(method: str, idx: int = 0) -> str:
    """Consistent colour for a forecasting method."""
    if method in METHOD_COLORS:
        return METHOD_COLORS[method]
    return EXTRA_COLORS[idx % len(EXTRA_COLORS)]


def _x_tick_indices(n: int, max_ticks: int = 6) -> list[int]:
    if n <= 0:
        return []
    if n <= max_ticks:
        return list(range(n))
    return sorted(
        {round(i * (n - 1) / (max_ticks - 1)) for i in range(max_ticks)}
    )


def _make_figure(
    nrows: int = 1,
    ncols: int = 1,
    *,
    figsize: tuple[float, float],
    squeeze: bool = True,
) -> tuple[Figure, Any]:
    fig = Figure(figsize=figsize)
    FigureCanvasAgg(fig)
    axes = fig.subplots(nrows, ncols, squeeze=squeeze)
    return fig, axes


def _disable_legend_math(legend: Any) -> None:
    if legend is not None:
        for txt in legend.get_texts():
            txt.set_parse_math(False)


def fig_to_svg(fig: Figure) -> str:
    """Render a matplotlib Figure to an inline `<svg>...</svg>` string."""
    buf = io.BytesIO()
    try:
        with RENDER_LOCK:
            fig.savefig(buf, format="svg", bbox_inches="tight")
    finally:
        fig.clear()
    text = buf.getvalue().decode("utf-8")
    match = re.search(r"<svg\b.*</svg>", text, flags=re.DOTALL)
    return match.group(0) if match else text


def normalise_forecast_df(forecast_df: pd.DataFrame | None) -> pd.DataFrame:
    if forecast_df is None or forecast_df.empty:
        return pd.DataFrame(
            columns=["series_id", "period", "point", "p10", "p90"]
        )
    df = forecast_df.copy()
    if "period" not in df.columns and "ds" in df.columns:
        df["period"] = df["ds"]
    if "series_id" not in df.columns:
        df["series_id"] = "total"
    if "point" not in df.columns:
        for alt in ("forecast", "expected", "y"):
            if alt in df.columns:
                df["point"] = df[alt]
                break
        else:
            df["point"] = 0.0
    if "p10" not in df.columns:
        df["p10"] = df["point"]
    if "p90" not in df.columns:
        df["p90"] = df["point"]
    df["series_id"] = df["series_id"].astype(str)
    df["period"] = df["period"].astype(str).str[:10]
    for col in ("point", "p10", "p90"):
        df[col] = pd.to_numeric(df[col], errors="coerce").fillna(0.0)
    return df


def _draw_fan_panel(
    ax: Any,
    fc_agg: pd.DataFrame,
    panel_title: str,
) -> None:
    f_periods = list(fc_agg["period"])
    f_point = [float(v) for v in fc_agg["point"]]
    f_p10 = [float(v) for v in fc_agg["p10"]]
    f_p90 = [float(v) for v in fc_agg["p90"]]

    nf = len(f_periods)
    xs_f = list(range(nf))

    if nf:
        ax.fill_between(
            xs_f,
            f_p10,
            f_p90,
            color=BAND_COLOR,
            alpha=0.65,
            lw=0,
            label="P10-P90 range",
        )
        ax.plot(
            xs_f,
            f_point,
            color=METHOD_COLORS["timesfm"],
            lw=2.2,
            label="TimesFM forecast",
        )
    ticks = _x_tick_indices(nf, max_ticks=6)
    ax.set_xticks(ticks)
    ax.set_xticklabels([f_periods[t] for t in ticks], fontsize=8)
    for lbl in ax.get_xticklabels():
        lbl.set_parse_math(False)
    ax.yaxis.set_major_formatter(
        FuncFormatter(lambda val, _pos: fmt_compact(val))
    )
    ax.set_title(
        panel_title,
        fontsize=10,
        fontweight="bold",
        loc="left",
        parse_math=False,
    )
    ax.grid(color="#e8eaed", lw=0.8)
    ax.set_axisbelow(True)
    _disable_legend_math(ax.legend(fontsize=8, frameon=False, loc="upper left"))


def forecast_fan_figure(
    forecast_df: pd.DataFrame,
    title: str = "Forecast with P10-P90 Interval",
    top_n_series: int = 2,
) -> Figure:
    """Build a matplotlib Figure with aggregate and top-series fan charts."""
    fc = normalise_forecast_df(forecast_df)
    if fc.empty:
        fig, ax = _make_figure(figsize=(8.0, 3.2))
        ax.axis("off")
        ax.text(
            0.5,
            0.5,
            "No forecast rows available.",
            ha="center",
            va="center",
            parse_math=False,
        )
        return fig

    series_totals = (
        fc.groupby("series_id")["point"].sum().sort_values(ascending=False)
    )
    series_ids = list(series_totals.index)
    show_top = (
        series_ids[: max(0, int(top_n_series))] if len(series_ids) > 1 else []
    )
    n_panels = 1 + len(show_top)

    fig, axes = _make_figure(
        n_panels,
        1,
        figsize=(8.2, 3.0 * n_panels),
        squeeze=False,
    )
    fig.suptitle(
        title, fontsize=12, fontweight="bold", y=0.99, parse_math=False
    )

    fc_tot = (
        fc.groupby("period", sort=True)[["point", "p10", "p90"]]
        .sum()
        .reset_index()
    )
    agg_title = (
        f"All {len(series_ids)} series combined"
        if len(series_ids) > 1
        else f"Series: {series_ids[0]}"
    )
    _draw_fan_panel(axes[0, 0], fc_tot, agg_title)

    for idx, sid in enumerate(show_top, start=1):
        fc_s = (
            fc[fc["series_id"] == sid]
            .groupby("period", sort=True)[["point", "p10", "p90"]]
            .sum()
            .reset_index()
        )
        _draw_fan_panel(axes[idx, 0], fc_s, f"Top series #{idx}: {sid}")

    fig.tight_layout(rect=(0, 0, 1, 0.96))
    return fig


def forecast_fan_svg(
    forecast_df: pd.DataFrame,
    title: str = "Forecast with P10-P90 Interval",
    top_n_series: int = 2,
) -> str:
    """Render the forecast fan chart as an inline SVG string."""
    fig = forecast_fan_figure(
        forecast_df,
        title=title,
        top_n_series=top_n_series,
    )
    return fig_to_svg(fig)


def _extract_method_scores(
    scores: dict, metric: str
) -> tuple[list[str], dict[str, str], dict[str, float], dict[str, float]]:
    """Return (methods, labels, final_errors, backtest_errors)."""
    ft_raw = (scores or {}).get("final_test") or {}
    ft_sum = (
        ft_raw.get("summary")
        if isinstance(ft_raw.get("summary"), dict)
        else ft_raw
    )
    bt_raw = (scores or {}).get("backtest") or {}
    bt_sum = (
        bt_raw.get("summary")
        if isinstance(bt_raw.get("summary"), dict)
        else bt_raw
    )

    methods = list(
        (scores or {}).get("methods")
        or (ft_sum.keys() if isinstance(ft_sum, dict) else [])
        or ["timesfm", "seasonal_naive", "moving_average"]
    )
    raw_labels = dict((scores or {}).get("method_labels") or {})

    def _read_err(block: Any, m: str) -> float | None:
        if not isinstance(block, dict):
            return None
        entry = block.get(m)
        if isinstance(entry, dict):
            for key in (metric, "asym_wmape", "wmape", "mae", "error"):
                val = _num(entry.get(key))
                if val is not None:
                    return val
            return None
        return _num(entry)

    labels: dict[str, str] = {}
    final_errs: dict[str, float] = {}
    bt_errs: dict[str, float] = {}
    kept_methods: list[str] = []
    for m in methods:
        fe = _read_err(ft_sum, m)
        be = _read_err(bt_sum, m)
        if fe is None and be is None:
            continue
        kept_methods.append(m)
        labels[m] = raw_labels.get(
            m,
            "TimesFM" if m == "timesfm" else m.replace("_", " ").capitalize(),
        )
        if fe is not None:
            final_errs[m] = fe
        if be is not None:
            bt_errs[m] = be
    return kept_methods, labels, final_errs, bt_errs


def baseline_comparison_figure(
    scores: dict,
    final_test_df: pd.DataFrame | None = None,
    metric: str | None = None,
) -> Figure:
    """Build a matplotlib Figure comparing TimesFM against baselines."""
    settings = (scores or {}).get("settings") or {}
    metric_name = str(metric or settings.get("metric") or "asym_wmape")
    methods, labels, final_errs, bt_errs = _extract_method_scores(
        scores or {}, metric_name
    )

    has_ts = (
        final_test_df is not None
        and not final_test_df.empty
        and "actual" in final_test_df.columns
        and ("period" in final_test_df.columns or "ds" in final_test_df.columns)
    )
    if has_ts:
        fig, (ax_bar, ax_line) = _make_figure(1, 2, figsize=(10.0, 3.6))
    else:
        fig, ax_bar = _make_figure(1, 1, figsize=(7.2, 3.4))
        ax_line = None

    if methods and (final_errs or bt_errs):
        xs = list(range(len(methods)))
        has_both = bool(final_errs and bt_errs)
        width = 0.36 if has_both else 0.55
        added_final = False
        added_bt = False
        for idx, m in enumerate(methods):
            c = method_color(m, idx)
            fe = final_errs.get(m)
            be = bt_errs.get(m)
            if fe is not None:
                pos = idx - width / 2 if has_both else idx
                bar = ax_bar.bar(
                    pos,
                    fe * 100.0,
                    width=width,
                    color=c,
                    label="Final test" if not added_final else None,
                )
                added_final = True
                ax_bar.bar_label(bar, fmt="%.1f%%", fontsize=7.5, padding=2)
            if be is not None:
                pos_b = idx + width / 2 if has_both else idx
                bar_b = ax_bar.bar(
                    pos_b,
                    be * 100.0,
                    width=width,
                    color=c,
                    alpha=0.5 if has_both else 0.85,
                    hatch="//" if has_both else None,
                    label="Rolling backtest" if not added_bt else None,
                )
                added_bt = True
                ax_bar.bar_label(bar_b, fmt="%.1f%%", fontsize=7.5, padding=2)
        ax_bar.set_xticks(xs)
        ax_bar.set_xticklabels([labels[m] for m in methods], fontsize=8.5)
        for lbl in ax_bar.get_xticklabels():
            lbl.set_parse_math(False)
        ax_bar.set_ylabel(f"Error ({metric_name}, %)", parse_math=False)
        bar_title = (
            "Final Test vs Baselines (Lower is Better)"
            if final_errs
            else "Rolling Backtest vs Baselines (Lower is Better)"
        )
        ax_bar.set_title(
            bar_title,
            fontsize=10,
            fontweight="bold",
            loc="left",
            parse_math=False,
        )
        ax_bar.grid(axis="y", color="#e8eaed", lw=0.8)
        ax_bar.set_axisbelow(True)
        top_lim = ax_bar.get_ylim()[1]
        ax_bar.set_ylim(0, top_lim * 1.18 if top_lim > 0 else 10.0)
        if added_bt:
            _disable_legend_math(
                ax_bar.legend(fontsize=8, frameon=False, loc="upper right")
            )
    else:
        ax_bar.axis("off")
        ax_bar.text(
            0.5,
            0.5,
            "No baseline scores available.",
            ha="center",
            parse_math=False,
        )

    if ax_line is not None and final_test_df is not None:
        df = final_test_df.copy()
        p_col = "period" if "period" in df.columns else "ds"
        df[p_col] = df[p_col].astype(str).str[:10]
        avail = ["actual"] + [m for m in methods if m in df.columns]
        agg = df.groupby(p_col, sort=True)[avail].sum(min_count=1).reset_index()
        periods = list(agg[p_col])
        xs_t = list(range(len(periods)))
        ax_line.plot(
            xs_t,
            agg["actual"],
            color=HISTORY_COLOR,
            lw=2.2,
            label="Actual",
        )
        for idx, m in enumerate(methods):
            if m in agg.columns and agg[m].notna().any():
                ax_line.plot(
                    xs_t,
                    agg[m],
                    color=method_color(m, idx),
                    lw=2.0 if m == "timesfm" else 1.5,
                    ls="-" if m == "timesfm" else "--",
                    label=labels.get(m, m),
                )
        ticks = _x_tick_indices(len(periods), max_ticks=5)
        ax_line.set_xticks(ticks)
        ax_line.set_xticklabels([periods[t] for t in ticks], fontsize=8)
        for lbl in ax_line.get_xticklabels():
            lbl.set_parse_math(False)
        ax_line.yaxis.set_major_formatter(
            FuncFormatter(lambda val, _pos: fmt_compact(val))
        )
        ax_line.set_title(
            "Final Test Window: Actual vs Forecasts",
            fontsize=10,
            fontweight="bold",
            loc="left",
            parse_math=False,
        )
        ax_line.grid(color="#e8eaed", lw=0.8)
        ax_line.set_axisbelow(True)
        _disable_legend_math(
            ax_line.legend(fontsize=7.5, frameon=False, loc="upper left")
        )

    fig.tight_layout()
    return fig


def baseline_comparison_svg(
    scores: dict,
    final_test_df: pd.DataFrame | None = None,
    metric: str | None = None,
) -> str:
    """Render the baseline comparison chart as an inline SVG string."""
    fig = baseline_comparison_figure(
        scores, final_test_df=final_test_df, metric=metric
    )
    return fig_to_svg(fig)
