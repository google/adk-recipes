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

"""Compact smoke tests for app/core/* modules."""

from types import SimpleNamespace as NS

import numpy as np
import pytest
import synthetic_data
from google.api_core import exceptions as api_err

from app import nodes
from app.core import (
    backtest,
    baselines,
    bigquery,
    data,
    metrics,
    quality,
    report,
    runs,
    setups,
    snapshot,
    spec,
    timesfm_model,
)


def _spec(**over) -> dict:
    cols = {"target": "units", "date": "week", "series_ids": ["store"]}
    base = {
        "name": "store-weekly",
        "data_source": {"type": "bigquery", "table": "p.d.sales", "max_gb": 5},
        "columns": cols,
        "aggregation": {"frequency": "W", "agg": "sum"},
        "horizon": 4,
        "evaluation": {"arima_baseline": False},
    }
    return spec.with_defaults(spec.deep_merge(base, over))


def _panel(s: dict):
    df, st = data.load_long_from_frame(synthetic_data.store_sales_df(), s)
    return data.to_panel(df, s, st), st


def test_synthetic_and_spec_validation():
    d1, d2 = synthetic_data.store_sales_df(), synthetic_data.store_sales_df()
    assert d1.equals(d2) and d1.shape == (880, 5)
    assert list(d1) == [
        "week",
        "store",
        "units",
        "promo_planned",
        "temperature",
    ]
    poor = synthetic_data.poor_daily_sales_df()
    assert poor["sku"].nunique() == 40 and (poor["qty"] == "0").mean() > 0.8

    s = _spec(business={"under_penalty": 2.0})
    assert spec.validate(s) == [] and "user_track" not in s
    assert spec.point_quantile(s) == pytest.approx(2.0 / 3.0)
    probs = " ".join(
        spec.validate(_spec(horizon=0, business={"under_penalty": 0.0}))
    )
    assert "horizon" in probs and "under_penalty" in probs
    leg = _spec(user_track="technical")
    assert "user_track" not in spec.normalised(leg)
    fp = "0123456789abcdef"
    assert spec.run_id(leg, fp) == spec.run_id(_spec(), fp)


def test_bigquery_injection_cap_and_errors():
    cols = {"week": "DATE", "store": "STRING", "units": "INT64"}
    for bad in (
        _spec(data_source={"table": "p.d.t; DROP TABLE x"}),
        _spec(columns={"target": "units; --"}),
    ):
        with pytest.raises((data.DataError, ValueError)):
            bigquery.build_sql(bad, cols)
    sch = [NS(name=k, field_type=v, mode="NULLABLE") for k, v in cols.items()]
    cli = NS(
        get_table=lambda *_a, **_k: NS(schema=sch),
        query=lambda *_a, **_k: NS(total_bytes_processed=10**10),
    )
    plan = bigquery.plan_bigquery(_spec(), cli, location=None)
    assert plan["gb"] == pytest.approx(10.0)
    with pytest.raises(data.DataError, match="more than the cap"):
        bigquery.run_bigquery(_spec(), cli, plan, location=None)
    msg = bigquery._bq_error_text(RuntimeError("secret gs://ops/10.0.0.1"))
    assert msg == "the details are in the service log"
    assert "permission" in bigquery._bq_error_text(api_err.Forbidden("denied"))
    assert "not found" in bigquery._bq_error_text(api_err.NotFound("missing"))


def test_quality_gates_and_unified_markdown():
    s = _spec()
    panel, st = _panel(s)
    rep = quality.run_checks(panel, s, st)
    md = quality.to_markdown(rep)
    assert rep["verdict"] == "GO" and "user_track" not in rep
    assert "## All checks" in md and "| Check | Result | What it means |" in md
    ps = _spec(
        columns={"target": "qty", "date": "day", "series_ids": ["sku"]},
        aggregation={"frequency": "D", "agg": "sum"},
        horizon=14,
    )
    pl, pst = data.load_long_from_frame(
        synthetic_data.poor_daily_sales_df(), ps
    )
    pr = quality.run_checks(data.to_panel(pl, ps, pst), ps, pst)
    assert pr["verdict"] in ("WARN", "STOP") and pr["reframe"]
    assert "\n- " in quality.to_markdown(pr)


def test_metrics_baselines_backtest_and_report():
    act = np.array([100.0, 100.0])
    assert metrics.wmape(act, np.array([90.0, 110.0])) == pytest.approx(0.1)
    assert metrics.asym_wmape(act, np.array([90.0, 90.0]), 2.0) > (
        metrics.asym_wmape(act, np.array([110.0, 110.0]), 2.0)
    )
    sn = baselines.seasonal_naive(np.array([10.0, 20.0, 30.0, 40.0]), 2, 2)
    ma = baselines.moving_average(np.array([10.0, 20.0, 30.0]), 2, 2)
    np.testing.assert_allclose(sn, [[30.0, 40.0]])
    np.testing.assert_allclose(ma, [[25.0, 25.0]])
    s = _spec(title="Sales {{FOOTER}} <script>x</script>")
    panel, _ = _panel(s)
    meta = snapshot.build_meta(panel, s)
    fc_fn = nodes._fake_forecaster()
    res = backtest.run(panel, meta, s, fc_fn, log=lambda *_a, **_k: None)
    sc, fc = res["scores"], res["frames"]["forecast"]
    assert len(sc["backtest"]["cutoffs"]) >= 1 and len(fc) == 20
    assert sc["final_test"]["summary"]["timesfm"]["wmape"] >= 0.0
    facts = report.build_exec_facts(spec=s, scores=sc, forecast_df=fc)
    assert "999999" in report.unknown_numbers(
        {"text": "Total 999999.", "numbers_used": ["999999"]}, facts
    )
    tmpl = report.template_reading(facts)
    assert not report.unknown_numbers({"text": tmpl, "numbers_used": []}, facts)
    html = report.render_html(
        s, facts, {"text": tmpl, "author": "template"}, sc, fc
    )
    assert "{{FOOTER}}" in html and "&lt;script&gt;" in html
    assert "<script>x</script>" not in html and html.count("<footer>") == 1


def test_timesfm_model_cache_and_version_guard(monkeypatch):
    with pytest.raises(ValueError, match="not available"):
        timesfm_model.load_forecaster("3.0", {"versions": ("2.5",)})
    seen: list[tuple[str, str]] = []

    def _mk(v: str):
        def _ctor(_c):
            seen.append(("init", v))
            return NS(
                reconfigure=lambda _x: seen.append(("reconf", v)),
                forecast=lambda ctx, h, **_k: {
                    "mean": np.ones((len(ctx), h)),
                    "quantiles": np.ones((len(ctx), h, 9)),
                },
            )

        return _ctor

    monkeypatch.setattr(timesfm_model, "_MODELS", {})
    monkeypatch.setattr(timesfm_model, "TimesFM25", _mk("2.5"))
    monkeypatch.setattr(timesfm_model, "TimesFM30", _mk("3.0"))
    cfg, ctx = {"versions": ("2.5", "3.0")}, [np.ones(12)]
    f1 = timesfm_model.load_forecaster("2.5", cfg)
    assert seen == []
    f1.forecast(ctx, 4)
    timesfm_model.load_forecaster("2.5", cfg).forecast(ctx, 4)
    timesfm_model.load_forecaster("3.0", cfg).forecast(ctx, 4)
    assert seen == [("init", "2.5"), ("reconf", "2.5"), ("init", "3.0")]
    assert set(timesfm_model._MODELS) == {"2.5", "3.0"}


def test_storage_traversal_and_corrupt_json(tmp_path):
    for bad in ("gs://bucket/../x.json", str(tmp_path / ".." / "x.json")):
        with pytest.raises(ValueError):
            snapshot.read_bytes(bad)
    s = _spec()
    panel, _ = _panel(s)
    uri = snapshot.write("local", panel, snapshot.build_meta(panel, s))
    df, meta = snapshot.load(uri)
    assert len(df) == len(panel) and meta["n_series"] == 5
    snapshot.write_text("gs://local/corrupt.json", "{bad")
    with pytest.raises(ValueError):
        snapshot.read_json("gs://local/corrupt.json")
    runs.write_status("local", "r1", "done", "done", 100, "ok")
    snapshot.write_text(f"{runs.run_uri('local', 'r1')}/status.json", "{bad")
    assert runs.read_status("local", "r1") is None
    setups.save_setup("local", "mine", s, user_id="alice")
    assert [x["name"] for x in setups.list_setups("local", "alice")] == ["mine"]
    assert setups.list_setups("local", "bob") == []
    snapshot.write_text(setups._gcs_setup_uri("local", "alice", "mine"), "{bad")
    assert setups.load_setup("local", "mine", "alice") is None
