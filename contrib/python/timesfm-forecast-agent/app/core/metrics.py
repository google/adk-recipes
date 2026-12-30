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

"""Forecast accuracy and bias error metrics.

A = actuals, F = point forecast, u = under_penalty (running out counted u times). Pooled over every
series and period passed in. Lower is better.

  asym_wmape = (u * sum(max(A - F, 0)) + sum(max(F - A, 0))) / sum(|A|)
  wmape      = sum(|A - F|) / sum(|A|)
  bias       = (sum(F) - sum(A)) / sum(|A|)

Points with a missing actual (NaN) are left out. Zero actual volume: the denominator falls back to
sum(|F|), so forecasting volume where nothing happened scores 1.0 (100%) and an all-zero forecast
scores 0.
"""

from __future__ import annotations

import numpy as np

METRICS = ("asym_wmape", "wmape", "bias")


def _pairs(actual, forecast):
    a = np.asarray(actual, dtype=float).ravel()
    f = np.asarray(forecast, dtype=float).ravel()
    if a.shape != f.shape:
        raise ValueError(
            f"actual and forecast have different sizes ({a.size} vs {f.size})"
        )
    keep = np.isfinite(a)
    f = np.nan_to_num(f[keep], nan=0.0, posinf=0.0, neginf=0.0)
    return a[keep], f


def _denominator(a, f) -> float:
    d = float(np.abs(a).sum())
    if d > 0:
        return d
    return float(np.abs(f).sum())


def asym_wmape(actual, forecast, under_penalty: float = 1.0) -> float:
    a, f = _pairs(actual, forecast)
    d = _denominator(a, f)
    if d == 0:
        return 0.0
    under = np.clip(a - f, 0, None).sum()
    over = np.clip(f - a, 0, None).sum()
    return float((float(under_penalty) * under + over) / d)


def wmape(actual, forecast) -> float:
    a, f = _pairs(actual, forecast)
    d = _denominator(a, f)
    return 0.0 if d == 0 else float(np.abs(a - f).sum() / d)


def bias(actual, forecast) -> float:
    a, f = _pairs(actual, forecast)
    d = _denominator(a, f)
    return 0.0 if d == 0 else float((f.sum() - a.sum()) / d)


def scores(actual, forecast, under_penalty: float = 1.0) -> dict:
    """All three metrics pooled over everything passed in."""
    return {
        "asym_wmape": asym_wmape(actual, forecast, under_penalty),
        "wmape": wmape(actual, forecast),
        "bias": bias(actual, forecast),
    }


def mean_scores(score_list: list[dict]) -> dict:
    """Plain mean of several score dicts (used for the backtest summary over cutoffs)."""
    if not score_list:
        return dict.fromkeys(METRICS, 0.0)
    return {m: float(np.mean([s[m] for s in score_list])) for m in METRICS}


def rounded(s: dict, digits: int = 6) -> dict:
    return {k: round(float(v), digits) for k, v in s.items()}


# ---- shared wording (scores output, dashboard, PDF) -----------------------

TIE_PCT = 0.5  # |reduction| below this (in %) counts as a tie


def error_reduction_pct(timesfm_error, baseline_error) -> float | None:
    """Relative error reduction of TimesFM vs a baseline, in %, rounded to 0.1 (None if not comparable).
    41.0 means TimesFM's error was 41% lower; negative means higher."""
    try:
        t, b = float(timesfm_error), float(baseline_error)
    except (TypeError, ValueError):
        return None
    if not (np.isfinite(t) and np.isfinite(b)) or b <= 0:
        return None
    return round((b - t) / b * 100.0, 1)
