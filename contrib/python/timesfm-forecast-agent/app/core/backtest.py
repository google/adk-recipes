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

"""Rolling backtest, final test and future forecast.

Split arithmetic (shared by the quality check, the snapshot meta and the
forecast stage):

Index convention: a cutoff `c` is the number of observed periods used as
context. The forecast made at cutoff `c` covers the periods with indices
c .. c+horizon-1 (0-based, on the common period grid).

- Final test window: the last `final` observed periods, never seen by the
  backtest. It is scored once, with rolling cutoffs inside the window every
  `horizon` periods (the last forecast may be shorter than the horizon when
  `final` is not a multiple of it).
- Backtest (scoring) cutoffs: `n_cutoffs` cutoffs, `step` apart, the last one
  ending exactly where the final test window starts.

Backtest, final test and future forecast (TimesFM vs the baselines: seasonal
naive, moving average and, unless evaluation.arima_baseline is false,
ARIMA - see arima.py):

A cutoff `c` uses observed periods [0, c) as history and forecasts
[c, c + horizon). Every window is built from that slice only, so no target
value at or after the cutoff reaches the model, and past-only covariates stop
at the cutoff. Known-in-advance covariates also carry the values of the
forecast periods (that is what "known in advance" means).

All series of one cutoff go into one forecaster call (the forecaster chunks
them by batch_size). ARIMA is fitted for every (round, series) pair up front,
in parallel, under one time budget; a pair that was not fitted (budget,
failure) is NaN in the arrays, blank in the CSVs and has no score. A pooled
score (per round, backtest mean, final test) is only given when ARIMA has a
value for every series in it, so a partly fitted ARIMA is never compared with
the other methods on different data.
"""

from __future__ import annotations

import time

import numpy as np
import pandas as pd

from . import arima as arima_lib
from . import baselines, metrics
from . import spec as spec_lib

SEASON_LENGTH = {k: v[1] for k, v in spec_lib.FREQUENCIES.items()}


# ---------------------------------------------------------------------------
# Splits
# ---------------------------------------------------------------------------


def season_length(freq: str) -> int:
    return SEASON_LENGTH.get(str(freq).upper(), 1)


def min_context(horizon: int) -> int:
    """Fewest context periods a cutoff may have.

    Moving average window 8, at least 2 horizons.
    """
    return max(8, 2 * int(horizon))


def required_periods(
    horizon: int, n_cutoffs: int, step: int, final: int
) -> int:
    """Smallest number of observed periods for which compute_splits is ok."""
    horizon, n_cutoffs, step, final = (
        int(horizon),
        int(n_cutoffs),
        int(step),
        int(final),
    )
    return min_context(horizon) + horizon + max(n_cutoffs - 1, 0) * step + final


def compute_splits(
    n_obs: int, horizon: int, n_cutoffs: int, step: int, final: int
) -> dict:
    """Return the cutoffs for the rolling backtest and the final test window.

    Keys: ok, reason, n_obs, horizon, step, n_cutoffs, final_test_periods,
    min_context, required_periods, scoring_cutoffs (ascending ints),
    final_test_cutoffs (ascending ints), final_test_start (index of the first
    final-test period).
    """
    n_obs, horizon, n_cutoffs, step, final = (
        int(n_obs),
        int(horizon),
        int(n_cutoffs),
        int(step),
        int(final),
    )
    need = required_periods(horizon, n_cutoffs, step, final)
    out = {
        "ok": False,
        "reason": "",
        "n_obs": n_obs,
        "horizon": horizon,
        "step": step,
        "n_cutoffs": n_cutoffs,
        "final_test_periods": final,
        "min_context": min_context(horizon),
        "required_periods": need,
        "scoring_cutoffs": [],
        "final_test_cutoffs": [],
        "final_test_start": n_obs - final,
    }
    if horizon < 1 or n_cutoffs < 1 or step < 1 or final < 1:
        out["reason"] = (
            "horizon, cutoffs, cutoff step and final test window must all be "
            "at least 1"
        )
        return out
    start = n_obs - final
    out["final_test_cutoffs"] = (
        list(range(start, n_obs, horizon)) if start > 0 else []
    )
    last = start - horizon
    out["scoring_cutoffs"] = sorted(last - k * step for k in range(n_cutoffs))
    if n_obs < need:
        out["reason"] = (
            f"{n_obs} periods of history, but {need} are needed "
            f"({out['min_context']} context + {horizon} horizon + "
            f"{max(n_cutoffs - 1, 0)} x {step} between cutoffs + {final} final "
            "test)"
        )
        return out
    out["ok"] = True
    return out


def splits_for_spec(n_obs: int, spec: dict, horizon: int | None = None) -> dict:
    """Compute backtest and final-test splits directly from `spec["evaluation"]`."""
    ev = spec.get("evaluation") or {}
    h = int(horizon if horizon is not None else spec["horizon"])
    freq = str((spec.get("aggregation") or {}).get("frequency") or "W").upper()
    n_cutoffs = int(ev.get("n_cutoffs") or 6)
    step = int(ev.get("cutoff_step") or h)
    final = int(
        ev.get("final_test_periods")
        or spec_lib.default_final_test_periods(freq, h)
    )
    return compute_splits(n_obs, h, n_cutoffs, step, final)


# ---------------------------------------------------------------------------
# Backtest
# ---------------------------------------------------------------------------


QUANTILE_LEVELS = (0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9)
QUANTILE_COLS = tuple(f"p{round(q * 100)}" for q in QUANTILE_LEVELS)
METHODS = ("timesfm", "seasonal_naive", "moving_average", "arima")
BASE_METHODS = ("timesfm", "seasonal_naive", "moving_average")


def methods_for(opts: dict) -> tuple:
    """The methods of this run: ARIMA only when evaluation.arima_baseline is on."""
    return METHODS if opts.get("arima", False) else BASE_METHODS


def pred_cols(methods) -> list[str]:
    return [
        "series_id",
        "period",
        "cutoff",
        "actual",
        *methods,
        "timesfm_p10",
        "timesfm_p90",
    ]


PRED_COLS = pred_cols(BASE_METHODS)
FORECAST_COLS = ["series_id", "period", "point", *QUANTILE_COLS]


# ---------------------------------------------------------------------------
# Point forecast from quantiles
# ---------------------------------------------------------------------------


def resolve_point_quantile(
    under_penalty: float, override=None
) -> tuple[float, str]:
    """(quantile level, source): override if set, else u/(u+1) when u != 1, else the median."""
    if override is not None:
        q = float(override)
        if not 0.05 <= q <= 0.95:
            raise ValueError(
                f"evaluation.point_quantile must be between 0.05 and 0.95 (got {q})."
            )
        return q, "override"
    u = float(under_penalty)
    if u <= 0:
        raise ValueError(f"business.under_penalty must be above 0 (got {u}).")
    if abs(u - 1.0) < 1e-12:
        return 0.5, "median"
    return u / (u + 1.0), "auto"


def quantile_at(quantiles, q: float) -> np.ndarray:
    """Linear interpolation between the P10..P90 columns (last axis); clamped to [0.1, 0.9]."""
    arr = np.asarray(quantiles, dtype=float)
    pos = (min(max(float(q), 0.1), 0.9) - 0.1) * 10.0
    if abs(pos - round(pos)) < 1e-9:
        return arr[..., round(pos)].copy()
    lo = int(np.floor(pos))
    w = pos - lo
    return (1.0 - w) * arr[..., lo] + w * arr[..., lo + 1]


# ---------------------------------------------------------------------------
# Data shaping
# ---------------------------------------------------------------------------


def clean_rows(block) -> np.ndarray:
    """Fill gaps and non-finite values in each row of a history slice: interior
    gaps linearly, edges with the nearest value, all-missing rows with 0.
    Works on the slice only (no values from after the slice are used)."""
    arr = np.asarray(block, dtype=float)
    if arr.size == 0 or np.isfinite(arr).all():
        return arr.copy()
    arr = np.where(np.isfinite(arr), arr, np.nan)
    df = pd.DataFrame(arr.T)
    df = df.interpolate(axis=0, limit_area="inside").ffill().bfill().fillna(0.0)
    return df.to_numpy(dtype=float).T


def _fill_cov(values, categorical: bool):
    s = pd.Series(list(values), dtype=object)
    s = s.where(pd.notna(s), None).ffill().bfill()
    if categorical:
        return np.array(
            ["missing" if v is None else str(v) for v in s], dtype=object
        )
    return pd.to_numeric(s, errors="coerce").fillna(0.0).to_numpy(dtype=float)


def _wide(panel, col, series_ids, ds_all):
    w = panel.pivot_table(
        index="series_id",
        columns="ds",
        values=col,
        aggfunc="first",
        dropna=False,
    )
    return w.reindex(index=series_ids, columns=ds_all)


def _iso(ts) -> str:
    return pd.Timestamp(ts).strftime("%Y-%m-%d")


def prepare(
    panel: pd.DataFrame,
    meta: dict,
    spec: dict,
    version: str,
    xreg_ok: tuple[bool, str] = (True, ""),
) -> dict:
    """Wide arrays for the target and the covariates, plus which covariates are used and why."""
    horizon = int(spec.get("horizon") or meta["horizon"])
    series_ids = [str(s) for s in meta["series_ids"]]
    p = panel.copy()
    p["series_id"] = p["series_id"].astype(str)
    p["ds"] = pd.to_datetime(p["ds"])
    last = pd.Timestamp(meta["last_ds"])
    ds_obs = sorted(d for d in p["ds"].unique() if pd.Timestamp(d) <= last)
    ds_fut = sorted(d for d in p["ds"].unique() if pd.Timestamp(d) > last)[
        :horizon
    ]
    n_obs = len(ds_obs)
    if int(meta.get("n_periods", n_obs)) != n_obs:
        raise ValueError(
            f"the snapshot has {n_obs} observed periods but meta.json says {meta['n_periods']}"
        )
    ds_all = ds_obs + ds_fut
    y = _wide(p, "y", series_ids, ds_obs).to_numpy(dtype=float)
    future_dates = [str(d)[:10] for d in meta.get("future_ds") or []][:horizon]
    if len(future_dates) < horizon:
        future_dates = [_iso(d) for d in ds_fut]
    if len(future_dates) < horizon:
        raise ValueError(
            "the snapshot has no future periods to forecast (meta.future_ds is empty)"
        )

    tf = spec.get("timesfm") or {}
    cats = set(meta.get("categorical_covariates") or [])
    known = [c for c in meta.get("known_covariates") or [] if c in p.columns]
    past = [c for c in meta.get("past_only_covariates") or [] if c in p.columns]
    notes, known_used, past_used = [], [], []
    if known and not tf.get("use_covariates", True):
        notes.append(
            f"Known-in-advance columns ({', '.join(known)}) are switched off "
            "(timesfm.use_covariates = false)."
        )
    elif known:
        no_future = []
        for c in known:
            fut = _wide(p, c, series_ids, ds_fut) if ds_fut else None
            if fut is None or len(ds_fut) < horizon or fut.isna().any().any():
                no_future.append(c)
            else:
                known_used.append(c)
        if no_future:
            notes.append(
                f"Known-in-advance columns without future values were left out: "
                f"{', '.join(no_future)}."
            )
        if known_used and version == "2.5" and not xreg_ok[0]:
            notes.append(
                f"{xreg_ok[1]}; known-in-advance columns ({', '.join(known_used)}) were left out."
            )
            known_used = []
    if past:
        if version == "2.5":
            notes.append(
                f"Past-only columns ({', '.join(past)}) are not used by TimesFM 2.5 (it has no input "
                "for values that are only known after the fact); they are never used as future inputs."
            )
        elif not tf.get("use_past_only_covariates", True):
            notes.append(
                f"Past-only columns ({', '.join(past)}) are switched off "
                "(timesfm.use_past_only_covariates = false)."
            )
        else:
            past_used = list(past)
    if known_used:
        how = (
            f"XReg, mode '{tf.get('xreg_mode', 'xreg + timesfm')}'"
            if version == "2.5"
            else "past_future_covariates"
        )
        notes.insert(
            0,
            f"Known-in-advance columns used for history and forecast periods ({how}): "
            f"{', '.join(known_used)}.",
        )
    if past_used:
        notes.insert(
            len(known_used) > 0,
            f"Past-only columns used for history only "
            f"(past_only_covariates): {', '.join(past_used)}.",
        )
    known_arr = {
        c: _wide(p, c, series_ids, ds_all).to_numpy(dtype=object)
        for c in sorted(known_used)
    }
    past_arr = {
        c: _wide(p, c, series_ids, ds_obs).to_numpy(dtype=object)
        for c in sorted(past_used)
    }
    return {
        "series_ids": series_ids,
        "y": y,
        "n_obs": n_obs,
        "horizon": horizon,
        "frequency": str(
            meta.get("frequency")
            or (spec.get("aggregation") or {}).get("frequency")
            or ""
        ).upper(),
        "dates": [_iso(d) for d in ds_obs],
        "future_dates": future_dates,
        "known": known_arr,
        "past": past_arr,
        "categorical": cats,
        "known_covariates": known,
        "past_only_covariates": past,
        "covariates_used": sorted(known_used + past_used),
        "covariate_note": " ".join(notes) if notes else "No covariates.",
    }


def window_inputs(data: dict, cutoff: int, horizon: int, max_context: int):
    """Inputs for a forecast made at `cutoff` for `horizon` periods.

    Returns (contexts, history, known, past_only): contexts = last max_context values before the
    cutoff (TimesFM), history = all values before the cutoff (simple methods), known[i][col] =
    context + horizon values, past_only[i][col] = context values (None when there are no such columns).
    """
    start = max(0, cutoff - int(max_context))
    history = clean_rows(data["y"][:, :cutoff])
    contexts = history[:, start:]
    n = len(data["series_ids"])
    known = None
    if data["known"]:
        known = [
            {
                c: _fill_cov(
                    arr[i, start : cutoff + horizon], c in data["categorical"]
                )
                for c, arr in data["known"].items()
            }
            for i in range(n)
        ]
    past = None
    if data["past"]:
        past = [
            {
                c: _fill_cov(arr[i, start:cutoff], c in data["categorical"])
                for c, arr in data["past"].items()
            }
            for i in range(n)
        ]
    return contexts, history, known, past


def predict_window(
    data: dict,
    forecaster,
    cutoff: int,
    horizon: int,
    opts: dict,
    arima_pred=None,
) -> dict:
    contexts, history, known, past = window_inputs(
        data, cutoff, horizon, opts["max_context"]
    )
    out = forecaster.forecast(
        [row.copy() for row in contexts],
        int(horizon),
        known=known,
        past_only=past,
    )
    q = np.asarray(out["quantiles"], dtype=float)
    if q.shape != (len(data["series_ids"]), horizon, 9):
        raise ValueError(
            f"TimesFM returned quantiles shaped {q.shape}; expected "
            f"{(len(data['series_ids']), horizon, 9)}"
        )
    q = np.sort(q, axis=-1)
    if not np.isfinite(q).all():
        raise ValueError("TimesFM returned missing or infinite values")
    preds = {
        "timesfm": quantile_at(q, opts["point_quantile"]),
        "seasonal_naive": baselines.seasonal_naive(
            history, horizon, opts["season_length"]
        ),
        "moving_average": baselines.moving_average(
            history, horizon, opts["moving_average_window"]
        ),
        "quantiles": q,
    }
    if arima_pred is not None:
        preds["arima"] = np.asarray(arima_pred, dtype=float)[:, :horizon]
    elif opts.get("arima"):
        # ARIMA on but not fitted for this round (skipped): no values
        preds["arima"] = np.full((len(data["series_ids"]), horizon), np.nan)
    if not opts["allow_negative"]:
        preds = {k: np.clip(v, 0, None) for k, v in preds.items()}
    return preds


# ---------------------------------------------------------------------------
# Orchestration
# ---------------------------------------------------------------------------


def options(spec: dict, meta: dict, n_obs: int | None = None) -> dict:
    ev = spec.get("evaluation") or {}
    tf = spec.get("timesfm") or {}
    u = float((spec.get("business") or {}).get("under_penalty", 1.0))
    pq, src = resolve_point_quantile(u, ev.get("point_quantile"))
    requested = int(tf.get("max_context") or 512)
    max_context = requested
    if n_obs:  # never longer than the history (rounded up to a multiple of 32)
        max_context = min(max_context, int(np.ceil(n_obs / 32.0) * 32))
    return {
        "metric": ev.get("metric") or "asym_wmape",
        "under_penalty": u,
        "point_quantile": pq,
        "point_quantile_source": src,
        "season_length": int(
            ev.get("season_length") or meta.get("season_length") or 1
        ),
        "moving_average_window": int(ev.get("moving_average_window") or 8),
        "allow_negative": bool(ev.get("allow_negative", False)),
        "max_context": max_context,
        "max_context_requested": requested,
        "seed": int(ev.get("seed", 42)),
        "batch_size": int(tf.get("batch_size") or 64),
        "xreg_mode": tf.get("xreg_mode") or "xreg + timesfm",
        "arima": bool(ev.get("arima_baseline", True)),
        "arima_time_budget_s": float(
            ev.get("arima_time_budget_s") or arima_lib.DEFAULT_BUDGET_S
        ),
        "arima_max_history": int(
            ev.get("arima_max_history") or arima_lib.DEFAULT_MAX_HISTORY
        ),
    }


NO_SCORE = dict.fromkeys(metrics.METRICS)


def _scored(actual, pred, u) -> dict:
    """Rounded scores, or all None when the method has no finite value for a point that has an actual."""
    a, f = np.asarray(actual, dtype=float), np.asarray(pred, dtype=float)
    if not np.isfinite(f[np.isfinite(a)]).all():
        return dict(NO_SCORE)
    return metrics.rounded(metrics.scores(a, f, u))


def _score_all(actual, preds, u, methods=BASE_METHODS) -> dict:
    return {m: _scored(actual, preds[m], u) for m in methods}


def _mean(score_list: list[dict]) -> dict:
    if any(s.get(metrics.METRICS[0]) is None for s in score_list):
        return dict(NO_SCORE)
    return metrics.rounded(metrics.mean_scores(score_list))


def _f(v):
    return None if v is None or not np.isfinite(v) else float(v)


def _pred_rows(data, cutoff, horizon, preds, cutoff_label) -> list[dict]:
    rows = []
    actual = data["y"][:, cutoff : cutoff + horizon]
    for i, sid in enumerate(data["series_ids"]):
        for k in range(horizon):
            a = actual[i, k]
            rows.append(
                {
                    "series_id": sid,
                    "period": data["dates"][cutoff + k],
                    "cutoff": cutoff_label,
                    "actual": None if np.isnan(a) else float(a),
                    "timesfm": float(preds["timesfm"][i, k]),
                    "seasonal_naive": float(preds["seasonal_naive"][i, k]),
                    "moving_average": float(preds["moving_average"][i, k]),
                    **(
                        {"arima": _f(preds["arima"][i, k])}
                        if "arima" in preds
                        else {}
                    ),
                    "timesfm_p10": float(preds["quantiles"][i, k, 0]),
                    "timesfm_p90": float(preds["quantiles"][i, k, 8]),
                }
            )
    return rows


def _pick(summary: dict, metric: str, names) -> str | None:
    """Lowest error among the methods that have a score (ties: the earlier method in METHODS)."""
    have = [m for m in names if (summary.get(m) or {}).get(metric) is not None]
    return (
        min(have, key=lambda m: (summary[m][metric], list(METHODS).index(m)))
        if have
        else None
    )


def run(
    panel: pd.DataFrame,
    meta: dict,
    spec: dict,
    forecaster,
    log=print,
    xreg_ok: tuple[bool, str] = (True, ""),
) -> dict:
    """Backtest + final test + future forecast. Returns {"scores": {...}, "frames": {...}}.

    `scores` holds every backtest_scores.json key except run_id, created, model
    and the forecast output paths (the caller adds those).
    """
    version = str(
        getattr(
            forecaster,
            "version",
            (spec.get("timesfm") or {}).get("version", "2.5"),
        )
    )
    data = prepare(panel, meta, spec, version, xreg_ok)
    opts = options(spec, meta, data["n_obs"])
    sp = splits_for_spec(data["n_obs"], spec, data["horizon"])
    if not sp.get("ok", True):
        raise ValueError(
            f"not enough history for the test setup: {sp.get('reason', '')}"
        )
    h, n_obs, u, metric = (
        data["horizon"],
        data["n_obs"],
        opts["under_penalty"],
        opts["metric"],
    )
    methods = methods_for(opts)
    bases = tuple(m for m in methods if m != "timesfm")
    timing = {}
    scoring = [int(c) for c in sp["scoring_cutoffs"]]
    final_cuts = [int(x) for x in sp["final_test_cutoffs"]]

    # ARIMA for every round up front (parallel, one time budget): final test first, then the latest cutoffs.
    arima_pred, arima_fits = {}, None
    if opts.get("arima"):
        t0 = time.perf_counter()
        arima_pred, arima_fits = run_arima(data, opts, scoring, final_cuts, log)
        timing["arima_s"] = round(time.perf_counter() - t0, 2)
        timing["arima_workers"] = arima_fits.get("workers", 0)

    # Rolling backtest.
    t0 = time.perf_counter()
    bt_pred: dict[str, list[np.ndarray]]
    cutoffs, bt_actual, bt_pred, bt_rows = [], [], {m: [] for m in methods}, []
    for k, c in enumerate(scoring):
        t = time.perf_counter()
        preds = predict_window(data, forecaster, c, h, opts, arima_pred.get(c))
        actual = data["y"][:, c : c + h]
        date = data["dates"][c]
        cutoffs.append(
            {
                "index": k,
                "date": date,
                "scores": _score_all(actual, preds, u, methods),
            }
        )
        bt_actual.append(actual)
        for m in methods:
            bt_pred[m].append(preds[m])
        bt_rows += _pred_rows(data, c, h, preds, date)
        log(
            f"  backtest cutoff {k + 1}/{len(scoring)} ({date}): {time.perf_counter() - t:.1f}s"
        )
    timing["backtest_s"] = round(time.perf_counter() - t0, 2)
    bt_summary = {m: _mean([c["scores"][m] for c in cutoffs]) for m in methods}

    # Final test window, scored once.
    t0 = time.perf_counter()
    ft_pred: dict[str, list[np.ndarray]]
    ft_actual, ft_pred, ft_rows, ft_cut = [], {m: [] for m in methods}, [], []
    for k, c in enumerate(final_cuts):
        t = time.perf_counter()
        he = min(h, n_obs - c)
        preds = predict_window(data, forecaster, c, he, opts, arima_pred.get(c))
        ft_actual.append(data["y"][:, c : c + he])
        for m in methods:
            ft_pred[m].append(preds[m])
        ft_rows += _pred_rows(data, c, he, preds, data["dates"][c])
        ft_cut.append(c)
        log(
            f"  final test cutoff {k + 1}/{len(sp['final_test_cutoffs'])} ({data['dates'][c]}): "
            f"{time.perf_counter() - t:.1f}s"
        )
    timing["final_test_s"] = round(time.perf_counter() - t0, 2)
    fa = np.concatenate(ft_actual, axis=1)
    fp = {m: np.concatenate(ft_pred[m], axis=1) for m in methods}
    ft_summary = _score_all(fa, fp, u, methods)
    winner = _pick(ft_summary, metric, methods)
    best_base = _pick(ft_summary, metric, bases)
    t_err = (ft_summary.get("timesfm") or {}).get(metric)
    b = (
        (ft_summary.get(best_base) or {}).get(metric)
        if best_base is not None
        else None
    )
    # Same metric the executive report headline uses; stays None when b == 0 and
    # TimesFM lost (t_err > 0) so a loss is never coerced to a 0% tie.
    improvement = (
        metrics.error_reduction_pct(t_err, b)
        if t_err is not None and b is not None
        else None
    )
    if (
        improvement is None
        and t_err is not None
        and b is not None
        and b == 0.0
        and t_err == 0.0
    ):
        improvement = 0.0
    start = int(sp.get("final_test_start", n_obs - fa.shape[1]))

    # Future forecast from the full history.
    t0 = time.perf_counter()
    fut = predict_window(data, forecaster, n_obs, h, opts)
    timing["forecast_s"] = round(time.perf_counter() - t0, 2)
    log(
        f"  future forecast ({h} periods from {data['future_dates'][0]}): {timing['forecast_s']:.1f}s"
    )
    fc_rows = []
    for i, sid in enumerate(data["series_ids"]):
        for k in range(h):
            row = {
                "series_id": sid,
                "period": data["future_dates"][k],
                "point": float(fut["timesfm"][i, k]),
            }
            row.update(
                {
                    col: float(fut["quantiles"][i, k, j])
                    for j, col in enumerate(QUANTILE_COLS)
                }
            )
            fc_rows.append(row)

    # Per-series errors (largest series first, as in meta.series_ids).
    ba = np.concatenate(bt_actual, axis=1)
    bp = {m: np.concatenate(bt_pred[m], axis=1) for m in methods}
    volume = meta.get("series_volume") or {}
    per_series = []
    for i, sid in enumerate(data["series_ids"]):
        per_series.append(
            {
                "series_id": sid,
                "volume": round(
                    float(volume.get(sid, np.nansum(data["y"][i]))), 6
                ),
                "final_test": {m: _scored(fa[i], fp[m][i], u) for m in methods},
                "backtest": {m: _scored(ba[i], bp[m][i], u) for m in methods},
            }
        )

    labels = {
        "timesfm": getattr(forecaster, "name", f"TimesFM {version}"),
        "seasonal_naive": "Seasonal naive",
        "moving_average": f"Moving average ({opts['moving_average_window']} periods)",
    }
    if "arima" in methods:
        labels["arima"] = "ARIMA"
    settings = {
        "horizon": h,
        "frequency": meta.get("frequency")
        or (spec.get("aggregation") or {}).get("frequency"),
        "n_cutoffs": len(scoring),
        "cutoff_step": int(sp.get("step", h)),
        "final_test_periods": int(fa.shape[1]),
        "season_length": opts["season_length"],
        "moving_average_window": opts["moving_average_window"],
        "max_context": opts["max_context"],
        "max_context_requested": opts.get(
            "max_context_requested", opts["max_context"]
        ),
        "metric": metric,
        "under_penalty": u,
        "point_quantile": round(opts["point_quantile"], 6),
        "point_quantile_source": opts["point_quantile_source"],
        "use_covariates": bool(
            (spec.get("timesfm") or {}).get("use_covariates", True)
        ),
        "known_covariates": data["known_covariates"],
        "past_only_covariates": data["past_only_covariates"],
        "covariates_used": data["covariates_used"],
        "covariate_note": data["covariate_note"],
        "xreg_mode": opts["xreg_mode"] if version == "2.5" else None,
        "seed": opts["seed"],
        "batch_size": opts["batch_size"],
        "arima_baseline": bool(opts.get("arima")),
    }
    if opts.get("arima"):
        settings.update(
            arima_time_budget_s=opts["arima_time_budget_s"],
            arima_max_history=opts["arima_max_history"],
        )
    scores = {
        "settings": settings,
        "methods": list(methods),
        "method_labels": labels,
        "backtest": {"cutoffs": cutoffs, "summary": bt_summary},
        "final_test": {
            "start": data["dates"][start],
            "end": data["dates"][n_obs - 1],
            "periods": int(fa.shape[1]),
            "cutoffs": ft_cut,
            "summary": ft_summary,
            "winner": winner,
            "best_baseline": best_base,
            "improvement_vs_best_baseline_pct": improvement,
        },
        "per_series": per_series,
        "forecast": {
            "start": data["future_dates"][0],
            "end": data["future_dates"][h - 1],
            "n_series": len(data["series_ids"]),
        },
        "timing": dict(
            timing,
            n_series=len(data["series_ids"]),
            batch_size=opts["batch_size"],
        ),
    }
    if arima_fits is not None:
        scores["arima"] = arima_status(arima_fits, cutoffs, ft_summary, metric)
    frames = {
        "forecast": pd.DataFrame(fc_rows, columns=FORECAST_COLS)
        .sort_values(["series_id", "period"], kind="mergesort")
        .reset_index(drop=True),
        "backtest_predictions": pd.DataFrame(
            bt_rows, columns=pred_cols(methods)
        )
        .sort_values(["cutoff", "series_id", "period"], kind="mergesort")
        .reset_index(drop=True),
        "final_test_predictions": pd.DataFrame(
            ft_rows, columns=pred_cols(methods)
        )
        .sort_values(["cutoff", "series_id", "period"], kind="mergesort")
        .reset_index(drop=True),
    }
    return {
        "scores": scores,
        "frames": frames,
        "options": opts,
        "arima_fits": arima_fits,
    }


def run_arima(
    data: dict, opts: dict, scoring: list[int], final_cuts: list[int], log=print
):
    """({cutoff: [n_series, horizon] array with NaN where not fitted}, arima_fits dict)."""
    h, n_obs = data["horizon"], data["n_obs"]
    rounds = [
        {
            "label": data["dates"][c],
            "kind": "final",
            "cutoff": c,
            "horizon": min(h, n_obs - c),
        }
        for c in final_cuts
    ]
    rounds += [
        {
            "label": data["dates"][c],
            "kind": "rolling",
            "cutoff": c,
            "horizon": h,
        }
        for c in reversed(scoring)
    ]
    ok, why = arima_lib.available()
    if not ok:
        res = {
            (r["label"], i): {
                "status": "not_fitted",
                "reason": f"{why}; install dependencies with: uv sync",
            }
            for r in rounds
            for i in range(len(data["series_ids"]))
        }
        p = arima_lib.plan(opts["season_length"], data.get("frequency") or "")
        fits = arima_lib.fits_report(
            res,
            rounds,
            data["series_ids"],
            p,
            opts["arima_time_budget_s"],
            opts["arima_max_history"],
            {"elapsed_s": 0.0, "workers": 0},
        )
        fits["skipped_reason"] = why
        return {}, fits
    out = arima_lib.forecast_rounds(
        lambda c: clean_rows(data["y"][:, :c]),
        rounds,
        data["series_ids"],
        opts["season_length"],
        data.get("frequency") or "",
        opts["arima_time_budget_s"],
        opts["arima_max_history"],
    )
    by_cut = {r["cutoff"]: out["pred"][r["label"]] for r in rounds}
    return by_cut, out["fits"]


def arima_status(
    fits: dict, cutoffs: list[dict], ft_summary: dict, metric: str
) -> dict:
    """The ARIMA block of backtest_scores.json: what was fitted and which comparisons it can take part in."""
    ft_ok = (ft_summary.get("arima") or {}).get(metric) is not None
    bt_scored = sum(
        1
        for c in cutoffs
        if (c["scores"].get("arima") or {}).get(metric) is not None
    )
    return {
        "enabled": True,
        "family": fits["family"],
        "fourier_terms": fits["fourier_terms"],
        "period": fits["period"],
        "seasonal_order": fits["seasonal_order"],
        "candidates": fits["candidates"],
        "max_history": fits["max_history"],
        "orders": fits["orders"],
        "orders_mostly": fits["orders_mostly"],
        "main_model": fits["main_model"],
        "budget_s": fits["budget_s"],
        "budget_exceeded": fits["budget_exceeded"],
        "skipped_reason": fits.get("skipped_reason"),
        "series_total": fits["series_total"],
        "series_complete": fits["series_complete"],
        "fits_total": fits["fits_total"],
        "fits_fitted": fits["fits_fitted"],
        "fits_failed": fits["fits_failed"],
        "fits_not_fitted": fits["fits_not_fitted"],
        "complete": fits["fits_fitted"] == fits["fits_total"],
        "final_test_scored": ft_ok,
        "backtest_cutoffs_scored": bt_scored,
        "backtest_cutoffs": len(cutoffs),
    }
