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

"""Live check on real data: bigquery-public-data.iowa_liquor_sales.sales.

Runs the deterministic pipeline behind the agent on the public Iowa liquor
sales table: the BigQuery dry run and capped query, the weekly panel, the
quality check, and the backtest of TimesFM against seasonal naive, moving
average and ARIMA. Excluded from CI (it bills a query, downloads the TimesFM
weights and needs PyTorch, which uv.lock leaves out); run it before a PR:

    uv pip install --torch-backend cpu torch==2.15.0
    GOOGLE_CLOUD_PROJECT=<billing project> \\
    uv run pytest tests/integration/test_live_iowa.py -s

The query scans about 1.3 GB (under $0.01 on demand) and is billed to
GOOGLE_CLOUD_PROJECT. The test skips when that value is missing or TimesFM
is not installed.
"""

import math

import pytest

from app import intake, settings
from app.core import backtest, bigquery, data, quality, snapshot, timesfm_model
from app.core import spec as spec_lib

TABLE = intake.IOWA_TABLE

# The setup the agent's try-out option runs.
SPEC = intake.TRY_OUT_SPEC
METHODS = ("timesfm", "seasonal_naive", "moving_average", "arima")


@pytest.fixture(scope="module")
def cfg():
    settings.reset()
    s = settings.get()
    if not s.project:
        pytest.skip("GOOGLE_CLOUD_PROJECT is not set (billing project).")
    problem = timesfm_model.install_problem()
    if problem:
        pytest.skip(f"TimesFM not usable: {problem}")
    return s


def test_iowa_liquor_end_to_end(cfg):
    spec = spec_lib.checked(SPEC, cfg.spec_defaults())
    client = bigquery.bq_client(cfg.project)

    # A table (not a view): the source key can be computed from metadata.
    marker = bigquery.change_marker(client, TABLE)
    assert marker
    assert snapshot.source_key(spec, marker)

    # Dry run first; the scan must fit under the deployment cap.
    plan = bigquery.plan_bigquery(spec, client)
    cap = cfg.scan_cap_bytes(spec)
    print(f"\ndry run: {plan['gb']:.2f} GB (cap {cap / 1e9:.0f} GB)")
    assert 0 < plan["bytes"] <= cap

    long_df, stats = bigquery.run_bigquery(spec, client, plan)
    panel = data.to_panel(long_df, spec, stats)
    report = quality.run_checks(panel, spec, stats)
    meta = snapshot.build_meta(panel, spec)
    print(
        f"panel: {meta['n_series']} series x {meta['n_periods']} weeks, "
        f"{meta['first_ds']} to {meta['last_ds']}; quality {report['verdict']}"
    )
    assert meta["n_series"] == 20
    assert report["verdict"] in ("GO", "WARN")

    opts = backtest.options(spec, meta, int(meta["n_periods"]))
    forecaster = timesfm_model.load_forecaster(
        spec["timesfm"]["version"],
        {
            **cfg.timesfm_settings(),
            "max_context": opts["max_context"],
            "max_horizon": int(spec["horizon"]),
            "batch_size": opts["batch_size"],
            "allow_negative": spec["evaluation"]["allow_negative"],
            "xreg_mode": spec["timesfm"]["xreg_mode"],
        },
    )
    out = backtest.run(panel, meta, spec, forecaster, log=lambda *a, **k: None)
    final = out["scores"]["final_test"]
    metric = spec["evaluation"]["metric"]
    print(f"final test {final['start']} to {final['end']} ({metric}):")
    for method in METHODS:
        value = final["summary"][method][metric]
        print(f"  {method:15s} {value:.3f}")
        assert value is not None and math.isfinite(value)
    print(f"winner: {final['winner']}, best baseline: {final['best_baseline']}")
