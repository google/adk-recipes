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

"""ARIMA baseline: a univariate statistical forecast on the target only (no covariates).

How a series is modelled:
- long seasonal period (weekly data, season ~52): Fourier terms (K = FOURIER_K sine/cosine pairs, period
  365.25/7 weeks) as regressors + ARIMA errors, i.e. SARIMAX(order, exog=fourier);
- small seasonal period (daily m=7, monthly m=12): ordinary seasonal ARIMA, seasonal order (0,1,1,m);
- no usable seasonality (season length 1) or fewer than 2 full seasons of history: plain ARIMA.
The order is picked by AIC from a small fixed candidate set (no search, no random starts), so the same
history always gives the same forecast. Each series is fitted on its own history before the cutoff only:
leading zeros (a series that did not exist yet) are dropped and at most `max_history` periods are used.

Fits run in parallel processes (one core left free) under one time budget for the whole run. When the
budget runs out, finished fits are kept and the rest are marked "not fitted"; a fit that fails (numerical
error, no candidate converged, explosive forecast) is caught and marked "failed". Missing values stay NaN.
"""

from __future__ import annotations

import contextlib
import multiprocessing
import os
import threading
import time
import warnings
from concurrent.futures import FIRST_COMPLETED, ProcessPoolExecutor, wait

import numpy as np

_RUN_LOCK = threading.Lock()

FOURIER_K = 3
WEEKLY_PERIOD = 365.25 / 7.0  # 52.18 weeks per year
# seasonal ARIMA up to this period; Fourier terms above it
MAX_SMALL_SEASON = 24
MIN_SEASONS = 2  # fewer full seasons than this: plain ARIMA
# fewer non-zero-start periods than this: not fitted (too short)
MIN_PERIODS = 12
DEFAULT_BUDGET_S = 120
DEFAULT_MAX_HISTORY = 260
MAXITER = 50
# a forecast above 10x the largest past value is rejected
EXPLOSION_FACTOR = 10.0
PLAIN = (
    ((1, 1, 1), False),
    ((2, 1, 2), False),
    ((0, 1, 1), True),
)  # (order, drift)
SEASONAL_ORDER = (0, 1, 1)
THREAD_VARS = (
    "OMP_NUM_THREADS",
    "OPENBLAS_NUM_THREADS",
    "MKL_NUM_THREADS",
    "VECLIB_MAXIMUM_THREADS",
    "NUMEXPR_NUM_THREADS",
)
MODEL_WORDS = {
    "fourier": "yearly seasonal terms",
    "seasonal": "seasonal ARIMA",
    "plain": "no seasonal terms",
    "constant": "all-zero history",
}


def available() -> tuple[bool, str]:
    try:
        import statsmodels  # noqa: F401  pylint: disable=g-import-not-at-top,unused-import

        return True, ""
    except Exception as e:  # pylint: disable=broad-except
        return False, f"statsmodels is not installed ({type(e).__name__})"


def order_text(order, drift: bool | None = False) -> str:
    return (
        "("
        + ",".join(str(int(x)) for x in order)
        + ")"
        + (" + drift" if drift else "")
    )


def plan(season_length: int, freq: str) -> dict:
    """Which model family the data's seasonality calls for (before checking each series' length)."""
    m = int(season_length or 1)
    if m <= 1:
        return {"mode": "plain", "season_length": m, "period": None}
    if m > MAX_SMALL_SEASON:
        period = (
            WEEKLY_PERIOD if str(freq).upper() == "W" and m == 52 else float(m)
        )
        return {"mode": "fourier", "season_length": m, "period": period}
    return {"mode": "seasonal", "season_length": m, "period": float(m)}


def candidates_text(mode: str, m: int) -> list[str]:
    if mode == "seasonal":
        return [
            f"{order_text(o)}x{order_text(SEASONAL_ORDER)}[{m}]"
            for o, _ in PLAIN
            if not _
        ]
    return [order_text(o, d) for o, d in PLAIN]


def fourier(t, period: float, k: int) -> np.ndarray:
    t = np.asarray(t, dtype=float)
    return np.column_stack(
        [
            f(2.0 * np.pi * j * t / period)
            for j in range(1, k + 1)
            for f in (np.sin, np.cos)
        ]
    )


# ---------------------------------------------------------------------------
# One fit (runs in a worker process; must stay importable and picklable)
# ---------------------------------------------------------------------------


def fit_one(job: dict) -> dict:
    """Fit one series at one cutoff and forecast `horizon` periods. Never raises."""
    t0 = time.perf_counter()
    out = {
        "key": job["key"],
        "status": "failed",
        "forecast": None,
        "model": None,
        "order": None,
        "drift": False,
        "fourier_terms": 0,
        "seasonal_order": None,
        "aic": None,
        "converged": None,
        "history_used": 0,
        "reason": None,
        "fit_s": 0.0,
    }
    try:
        _fit(job, out)
    except Exception as e:  # pylint: disable=broad-except
        out.update(
            status="failed",
            forecast=None,
            reason=f"{type(e).__name__}: {str(e)[:160]}",
        )
    out["fit_s"] = round(time.perf_counter() - t0, 3)
    return out


def _fit(job: dict, out: dict) -> None:
    h = np.asarray(job["history"], dtype=float)
    horizon = int(job["horizon"])
    if horizon < 1:
        out.update(status="failed", reason="horizon must be at least 1")
        return
    if h.size == 0 or not np.isfinite(h).all():
        out.update(
            status="failed",
            reason="history contains missing or non-finite values",
        )
        return
    t = np.arange(h.size)
    nz = np.flatnonzero(np.abs(h) > 0)
    if nz.size == 0:
        out.update(
            status="fitted",
            model="constant",
            forecast=[0.0] * horizon,
            history_used=int(h.size),
            reason="no non-zero values before the cutoff: forecast 0",
        )
        return
    h, t = h[nz[0] :], t[nz[0] :]
    cap = int(job.get("max_history") or 0)
    if cap > 0 and h.size > cap:
        h, t = h[-cap:], t[-cap:]
    out["history_used"] = int(h.size)
    if not np.any(np.abs(h) > 0):
        out.update(
            status="fitted",
            model="constant",
            forecast=[0.0] * horizon,
            reason=f"the last {h.size} periods before the cutoff are all zero: forecast 0",
        )
        return
    if h.size < MIN_PERIODS:
        out.update(
            status="failed",
            reason=f"history too short ({h.size} periods since the series started; "
            f"at least {MIN_PERIODS} needed)",
        )
        return
    mode, m, period = (
        job["mode"],
        int(job.get("season_length") or 1),
        job.get("period"),
    )
    if mode in ("fourier", "seasonal") and h.size < MIN_SEASONS * m:
        mode = "plain"
        out["reason"] = (
            f"fewer than {MIN_SEASONS} seasons of history ({h.size} periods): no seasonal terms"
        )
    scale = float(np.mean(np.abs(h))) or 1.0
    tf = np.arange(t[-1] + 1, t[-1] + 1 + horizon)
    best = _best(h / scale, t, tf, mode, m, period, horizon)
    if best is None and mode != "plain":
        first = mode
        mode = "plain"
        best = _best(h / scale, t, tf, mode, m, period, horizon)
        if best is not None:
            out["reason"] = (
                f"no {MODEL_WORDS[first]} candidate converged: plain ARIMA used"
            )
    if best is None:
        out.update(
            status="failed",
            reason="no candidate model converged to a usable forecast",
        )
        return
    out.update(
        status="fitted",
        model=mode,
        order=list(best["order"]),
        drift=best["drift"],
        fourier_terms=FOURIER_K if mode == "fourier" else 0,
        seasonal_order=[*SEASONAL_ORDER, m] if mode == "seasonal" else None,
        aic=round(float(best["aic"]), 4),
        converged=True,
        forecast=[float(v) * scale for v in best["forecast"]],
    )


def _best(y, t, tf, mode, m, period, horizon):
    from statsmodels.tsa.statespace.sarimax import SARIMAX

    limit = EXPLOSION_FACTOR * max(float(np.max(np.abs(y))), 1e-9)
    best = None
    for order, drift in PLAIN:
        if mode == "seasonal" and drift:
            continue
        cols, cols_f = [], []
        if mode == "fourier":
            cols.append(fourier(t, period, FOURIER_K))
            cols_f.append(fourier(tf, period, FOURIER_K))
        if drift:
            cols.append(((t - t[0]) / 52.0)[:, None])
            cols_f.append(((tf - t[0]) / 52.0)[:, None])
        exog = np.column_stack(cols) if cols else None
        exog_f = np.column_stack(cols_f) if cols_f else None
        kw = {
            "order": order,
            "exog": exog,
            "enforce_stationarity": False,
            "enforce_invertibility": False,
        }
        if mode == "seasonal":
            kw["seasonal_order"] = (*SEASONAL_ORDER, m)
        try:
            with warnings.catch_warnings():
                warnings.simplefilter("ignore")
                res = SARIMAX(y, **kw).fit(disp=False, maxiter=MAXITER)
                fc = np.asarray(res.forecast(horizon, exog=exog_f), dtype=float)
        except Exception:  # noqa: S112 - a candidate that fails is skipped
            continue
        aic = float(res.aic)
        if (
            not (np.isfinite(aic) and np.isfinite(fc).all())
            or np.max(np.abs(fc)) > limit
        ):
            continue
        if not bool(
            (getattr(res, "mle_retvals", None) or {}).get("converged", True)
        ):
            continue
        if best is None or aic < best["aic"] - 1e-9:
            best = {"order": order, "drift": drift, "aic": aic, "forecast": fc}
    return best


# ---------------------------------------------------------------------------
# Many fits under one budget
# ---------------------------------------------------------------------------


def default_workers() -> int:
    env = os.environ.get("TFA_ARIMA_WORKERS")
    if env and env.strip().isdigit() and int(env) > 0:
        return int(env)
    return max(1, (os.cpu_count() or 2) - 1)


def run_jobs(
    jobs: list[dict], budget_s: float, workers: int | None = None
) -> tuple[dict, dict]:
    """Run the fits in the given order (most important first). Returns ({key: result}, info).

    Jobs that did not finish inside the budget get status 'not_fitted'."""
    workers = default_workers() if workers is None else max(1, int(workers))
    workers = min(workers, max(1, len(jobs)))
    results: dict = {}
    if not jobs:
        return results, {
            "elapsed_s": 0.0,
            "workers": 0,
            "budget_exceeded": False,
        }
    if workers == 1:
        t0 = time.perf_counter()
        deadline = t0 + float(budget_s)
        for job in jobs:
            if time.perf_counter() >= deadline:
                break
            results[job["key"]] = fit_one(job)
        elapsed = time.perf_counter() - t0
    else:
        with _RUN_LOCK:
            t0 = time.perf_counter()
            deadline = t0 + float(budget_s)
            saved = {v: os.environ.get(v) for v in THREAD_VARS}
            for v in THREAD_VARS:
                # one BLAS thread per worker: no oversubscription, identical results
                os.environ[v] = "1"
            ex = ProcessPoolExecutor(
                workers, mp_context=multiprocessing.get_context("spawn")
            )
            try:
                pending = {ex.submit(fit_one, job): job["key"] for job in jobs}
                while pending:
                    left = deadline - time.perf_counter()
                    if left <= 0:
                        break
                    done, _ = wait(
                        list(pending), timeout=left, return_when=FIRST_COMPLETED
                    )
                    for f in done:
                        key = pending.pop(f)
                        try:
                            results[key] = f.result()
                        except Exception as e:  # pylint: disable=broad-except  (a worker died)
                            results[key] = {
                                "key": key,
                                "status": "failed",
                                "forecast": None,
                                "reason": f"worker error: {type(e).__name__}: {str(e)[:120]}",
                                "fit_s": 0.0,
                            }
            finally:
                for v, val in saved.items():
                    if val is None:
                        os.environ.pop(v, None)
                    else:
                        os.environ[v] = val
                _stop(ex)
            elapsed = time.perf_counter() - t0
    missing = 0
    for job in jobs:
        if job["key"] not in results:
            missing += 1
            results[job["key"]] = {
                "key": job["key"],
                "status": "not_fitted",
                "forecast": None,
                "reason": f"time budget of {budget_s:g} s used up before this fit ran",
                "fit_s": 0.0,
            }
    return results, {
        "elapsed_s": round(elapsed, 2),
        "workers": workers,
        "budget_exceeded": missing > 0,
    }


def _stop(ex: ProcessPoolExecutor, grace_s: float = 5.0) -> None:
    """Shut the pool down without waiting for fits still running (they are past the budget)."""
    procs = list((getattr(ex, "_processes", None) or {}).values())
    ex.shutdown(wait=False, cancel_futures=True)
    for p in procs:
        with contextlib.suppress(Exception):
            if p.is_alive():
                p.terminate()
    deadline = time.monotonic() + max(0.0, float(grace_s))
    for p in procs:
        with contextlib.suppress(Exception):
            if p.is_alive():
                p.join(timeout=max(0.0, deadline - time.monotonic()))
    for p in procs:
        with contextlib.suppress(Exception):
            if p.is_alive():
                p.kill()
    for p in procs:
        with contextlib.suppress(Exception):
            if p.is_alive():
                p.join(timeout=1.0)


# ---------------------------------------------------------------------------
# Backtest integration
# ---------------------------------------------------------------------------


def forecast_rounds(
    y_clean_by_cutoff,
    rounds: list[dict],
    series_ids: list[str],
    season_length: int,
    freq: str,
    budget_s: float,
    max_history: int,
    workers: int | None = None,
) -> dict:
    """Fit every (round, series) pair. `rounds` = [{label, kind, cutoff, horizon}] in priority order;
    `y_clean_by_cutoff(cutoff)` returns the cleaned history array [n_series, cutoff].

    Returns {"pred": {label: array [n_series, horizon] with NaN where not fitted}, "fits": arima_fits dict}."""
    p = plan(season_length, freq)
    jobs = []
    for r in rounds:
        hist = y_clean_by_cutoff(int(r["cutoff"]))
        for i, _sid in enumerate(series_ids):
            jobs.append(
                {
                    "key": (r["label"], i),
                    "history": hist[i].tolist(),
                    "horizon": int(r["horizon"]),
                    "mode": p["mode"],
                    "season_length": p["season_length"],
                    "period": p["period"],
                    "max_history": int(max_history),
                }
            )
    results, info = run_jobs(jobs, budget_s, workers)
    pred = {}
    for r in rounds:
        arr = np.full((len(series_ids), int(r["horizon"])), np.nan)
        for i in range(len(series_ids)):
            res = results.get((r["label"], i)) or {}
            if (
                res.get("status") == "fitted"
                and res.get("forecast") is not None
            ):
                arr[i] = np.asarray(res["forecast"], dtype=float)
        pred[r["label"]] = arr
    return {
        "pred": pred,
        "fits": fits_report(
            results, rounds, series_ids, p, budget_s, max_history, info
        ),
    }


def fits_report(
    results: dict,
    rounds: list[dict],
    series_ids: list[str],
    p: dict,
    budget_s: float,
    max_history: int,
    info: dict,
) -> dict:
    """arima_fits.json: per series and round the model, order, fit time and the reason when not fitted."""
    orders: dict[str, int]
    models: dict[str | None, int]
    series, orders, models = [], {}, {}
    counts = {"fitted": 0, "failed": 0, "not_fitted": 0}
    rounds_out = []
    for r in rounds:
        rc = {
            "label": r["label"],
            "kind": r["kind"],
            "fitted": 0,
            "failed": 0,
            "not_fitted": 0,
        }
        for i in range(len(series_ids)):
            st = (results.get((r["label"], i)) or {}).get(
                "status", "not_fitted"
            )
            rc[st] = rc.get(st, 0) + 1
        rounds_out.append(rc)
    complete = 0
    for i, sid in enumerate(series_ids):
        fits = []
        for r in rounds:
            res = results.get((r["label"], i)) or {"status": "not_fitted"}
            st = res.get("status", "not_fitted")
            counts[st] = counts.get(st, 0) + 1
            if st == "fitted" and res.get("model") not in (None, "constant"):
                txt = order_text(res["order"], res.get("drift"))
                orders[txt] = orders.get(txt, 0) + 1
            if st == "fitted":
                models[res.get("model")] = models.get(res.get("model"), 0) + 1
            fits.append(
                {
                    "round": r["label"],
                    "kind": r["kind"],
                    "status": st,
                    "model": res.get("model"),
                    "order": res.get("order"),
                    "drift": bool(res.get("drift")),
                    "fourier_terms": res.get("fourier_terms", 0),
                    "seasonal_order": res.get("seasonal_order"),
                    "aic": res.get("aic"),
                    "history_used": res.get("history_used"),
                    "fit_s": res.get("fit_s", 0.0),
                    "reason": res.get("reason"),
                }
            )
        ok = all(f["status"] == "fitted" for f in fits)
        complete += ok
        chosen: dict[str, int] = {}
        for f in fits:
            if f["status"] == "fitted" and f["order"] is not None:
                txt = order_text(f["order"], f["drift"])
                chosen[txt] = chosen.get(txt, 0) + 1
        series.append(
            {
                "series_id": sid,
                "complete": ok,
                "fourier_terms_used": any(
                    f["model"] == "fourier" for f in fits
                ),
                "orders": dict(
                    sorted(chosen.items(), key=lambda kv: (-kv[1], kv[0]))
                ),
                "fit_s": round(sum(float(f["fit_s"] or 0) for f in fits), 3),
                "fits": fits,
            }
        )
    mostly = max(sorted(orders), key=lambda k: orders[k]) if orders else None
    main_model = (
        max(sorted(models, key=str), key=lambda k: models[k])
        if models
        else p["mode"]
    )
    return {
        "family": p["mode"],
        "season_length": p["season_length"],
        "period": round(p["period"], 4) if p["period"] else None,
        "fourier_terms": FOURIER_K if p["mode"] == "fourier" else 0,
        "seasonal_order": [*SEASONAL_ORDER, p["season_length"]]
        if p["mode"] == "seasonal"
        else None,
        "candidates": candidates_text(p["mode"], p["season_length"]),
        "selection": "lowest AIC",
        "max_history": int(max_history),
        "budget_s": float(budget_s),
        "elapsed_s": info.get("elapsed_s", 0.0),
        "workers": info.get("workers", 0),
        "budget_exceeded": bool(info.get("budget_exceeded")),
        "fits_total": len(rounds) * len(series_ids),
        "fits_fitted": counts.get("fitted", 0),
        "fits_failed": counts.get("failed", 0),
        "fits_not_fitted": counts.get("not_fitted", 0),
        "series_total": len(series_ids),
        "series_complete": complete,
        "orders": dict(sorted(orders.items(), key=lambda kv: (-kv[1], kv[0]))),
        "orders_mostly": mostly,
        "main_model": main_model,
        "rounds": rounds_out,
        "series": series,
    }
