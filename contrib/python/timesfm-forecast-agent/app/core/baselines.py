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

"""Simple reference methods TimesFM is compared with.

Both take a 2-D history array [n_series, n_periods] (no NaN; see backtest.clean_rows) and return
[n_series, horizon].
"""

from __future__ import annotations

import numpy as np


def seasonal_naive(history, horizon: int, season_length: int) -> np.ndarray:
    """Value one season earlier; falls back to the last value when history is shorter than a season."""
    h = np.atleast_2d(np.asarray(history, dtype=float))
    n_series, n = h.shape
    horizon, season = int(horizon), max(int(season_length), 1)
    if n == 0:
        return np.zeros((n_series, horizon))
    if n < season:
        return np.repeat(h[:, -1:], horizon, axis=1)
    idx = [n - season + (k % season) for k in range(horizon)]
    return h[:, idx].copy()


def moving_average(history, horizon: int, window: int) -> np.ndarray:
    """Mean of the last `window` periods (or of all history if shorter), flat over the horizon."""
    h = np.atleast_2d(np.asarray(history, dtype=float))
    n_series, n = h.shape
    if n == 0:
        return np.zeros((n_series, int(horizon)))
    w = max(1, min(int(window), n))
    return np.repeat(
        h[:, -w:].mean(axis=1, keepdims=True), int(horizon), axis=1
    )
