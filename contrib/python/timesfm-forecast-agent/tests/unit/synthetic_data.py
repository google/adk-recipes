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

"""Deterministic synthetic datasets for unit tests.

Replaces large static CSV fixtures with reproducible in-memory DataFrames
(string-formatted with ``""`` for empty cells, matching ``pd.read_csv(...,
dtype=str, keep_default_na=False)``) and optional CSV writers.
"""

from pathlib import Path

import numpy as np
import pandas as pd

STORE_IDS = ("S100", "S101", "S102", "S103", "S104")
STORE_OBS_WEEKS = 170
STORE_FUTURE_WEEKS = 6
STORE_START_DATE = "2022-01-03"

POOR_NUM_SKUS = 40
POOR_NUM_DAYS = 70
POOR_START_DATE = "2026-06-01"


def store_sales_df() -> pd.DataFrame:
    """Weekly store sales: 5 stores x (170 observed + 6 future weeks).

    Columns: ``week``, ``store``, ``units``, ``promo_planned``, ``temperature``.
    Future weeks have ``""`` for ``units`` and ``temperature`` and ``"0"``/``"1"``
    for ``promo_planned``.
    """
    rng = np.random.default_rng(202601)
    total_weeks = STORE_OBS_WEEKS + STORE_FUTURE_WEEKS
    weeks = pd.date_range(STORE_START_DATE, periods=total_weeks, freq="W-MON")
    week_strs = [w.strftime("%Y-%m-%d") for w in weeks]
    idx = np.arange(total_weeks, dtype=float)
    seasonal = 1.0 + 0.15 * np.sin(2.0 * np.pi * idx / 52.0)
    base_temp = 12.0 + 10.0 * np.sin(2.0 * np.pi * (idx - 13.0) / 52.0)

    rows: list[dict[str, str]] = []
    for store_idx, store in enumerate(STORE_IDS):
        level = 95.0 + 42.0 * store_idx
        trend = 0.12 * idx
        promos = (rng.random(total_weeks) < 0.22).astype(int)
        temps = base_temp + rng.normal(0.0, 1.8, total_weeks)
        noise = rng.normal(1.0, 0.06, STORE_OBS_WEEKS)
        raw_units = (
            (level + trend[:STORE_OBS_WEEKS])
            * seasonal[:STORE_OBS_WEEKS]
            * (1.0 + 0.25 * promos[:STORE_OBS_WEEKS])
            * noise
        )
        units = np.maximum(20, np.rint(raw_units).astype(int))

        for t in range(total_weeks):
            if t < STORE_OBS_WEEKS:
                rows.append(
                    {
                        "week": week_strs[t],
                        "store": store,
                        "units": str(int(units[t])),
                        "promo_planned": str(int(promos[t])),
                        "temperature": f"{temps[t]:.1f}",
                    }
                )
            else:
                rows.append(
                    {
                        "week": week_strs[t],
                        "store": store,
                        "units": "",
                        "promo_planned": str(int(promos[t])),
                        "temperature": "",
                    }
                )

    return pd.DataFrame(rows, dtype=str)


def poor_daily_sales_df() -> pd.DataFrame:
    """Sparse daily SKU sales: 40 SKUs x 70 days with ~12% gaps and >80% zeros.

    Columns: ``day``, ``sku``, ``qty``, ``on_promo``.
    The final day is kept complete with normal volume so it is not dropped as
    an incomplete trailing period.
    """
    rng = np.random.default_rng(202602)
    days = pd.date_range(POOR_START_DATE, periods=POOR_NUM_DAYS, freq="D")
    day_strs = [d.strftime("%Y-%m-%d") for d in days]
    last_day_idx = POOR_NUM_DAYS - 1

    rows: list[dict[str, str]] = []
    for sku_idx in range(POOR_NUM_SKUS):
        sku = f"SKU-{sku_idx:03d}"
        keep_mask = rng.random(POOR_NUM_DAYS) >= 0.12
        # Keep the last day populated across all SKUs so it looks complete.
        keep_mask[last_day_idx] = True
        promos = (rng.random(POOR_NUM_DAYS) < 0.10).astype(int)
        # ~84% zeros; non-zero counts in 1..4.
        non_zero = rng.random(POOR_NUM_DAYS) < 0.16
        counts = np.where(
            non_zero,
            rng.integers(1, 5, size=POOR_NUM_DAYS),
            0,
        )
        # Ensure normal trailing-day volume so incomplete-last-period stays off.
        if sku_idx < 8:
            counts[last_day_idx] = 1

        for t in range(POOR_NUM_DAYS):
            if not keep_mask[t]:
                continue
            rows.append(
                {
                    "day": day_strs[t],
                    "sku": sku,
                    "qty": str(int(counts[t])),
                    "on_promo": str(int(promos[t])),
                }
            )

    return pd.DataFrame(rows, dtype=str)


def write_store_sales_csv(path: Path) -> Path:
    """Write ``store_sales_df()`` to ``path`` as CSV and return ``path``."""
    out = Path(path)
    out.parent.mkdir(parents=True, exist_ok=True)
    store_sales_df().to_csv(out, index=False)
    return out


def write_poor_daily_sales_csv(path: Path) -> Path:
    """Write ``poor_daily_sales_df()`` to ``path`` as CSV and return ``path``."""
    out = Path(path)
    out.parent.mkdir(parents=True, exist_ok=True)
    poor_daily_sales_df().to_csv(out, index=False)
    return out
