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

"""Compact smoke tests for workflow nodes, intake, settings, and serving."""

import datetime
import json
import logging
from types import SimpleNamespace as NS

import synthetic_data
from fastapi import FastAPI
from fastapi.testclient import TestClient

from app import intake, llm_nodes, nodes, report_nodes, routing, settings
from app.app_utils import reasoning_engine_adapter as adapter
from app.app_utils import services
from app.core import data, report
from app.core import spec as spec_lib

R, GB, TABLE = routing.Route, 10**9, "my-proj.retail.store_sales"


def _ctx(state: dict, user_id: str = "u"):
    return NS(state=state, user_id=user_id)


def _env(mp, **vals):
    for k, v in vals.items():
        mp.delenv(k, raising=False) if v is None else mp.setenv(k, v)
    settings.reset()
    services.get_session_service.cache_clear()
    services.get_memory_service.cache_clear()


def test_settings_validation_and_stand_in_warning(monkeypatch, caplog):
    _env(monkeypatch, GOOGLE_CLOUD_PROJECT="<TODO: set>", MODEL_NAME=None)
    _env(monkeypatch, TFA_ARIMA_WORKERS="1.5", BQ_MAX_BYTES="inf")
    probs = " ".join(settings.load().problems)
    req = ("GOOGLE_CLOUD_PROJECT", "TFA_ARIMA_WORKERS", "BQ_MAX_BYTES")
    assert all(k in probs for k in req) and "MODEL_NAME" in probs
    _env(monkeypatch, TFA_FAKE_BACKENDS="true")
    with caplog.at_level(logging.WARNING):
        assert settings.stand_in_for("TimesFM") is True
    assert "TFA_FAKE_BACKENDS=true" in caplog.text
    caplog.clear()
    _env(monkeypatch, TFA_FAKE_BACKENDS="false")
    with caplog.at_level(logging.WARNING):
        assert not settings.stand_in_for("TimesFM") and caplog.text == ""


def test_intake_tryout_single_track_and_versions(monkeypatch):
    _env(monkeypatch, GOOGLE_CLOUD_PROJECT="proj", TFA_BUCKET="local")
    sc = {"name": "store", "type": "STRING", "is_series_candidate": True}
    cols = [
        {"name": "sales", "type": "FLOAT64", "role": "target"},
        {"name": "day", "type": "DATE", "role": "date"},
        {**sc, "series_rank": 0},
    ]
    monkeypatch.setattr(intake.bq_lib, "list_columns", lambda *_a, **_k: cols)
    st: dict = {"stage": "intake", "pending_question": {"id": "bq_table"}}
    ev = intake.intake_step({"answer": intake.TRY_OUT_OPTION}, _ctx(st))
    assert ev.actions.route == R.DONE and "user_track" not in st["spec"]
    assert st["spec"]["horizon"] == 4
    assert st["spec"]["columns"]["series_ids"] == ["item_description"]

    def _walk(vers: str):
        _env(monkeypatch, TIMESFM_VERSIONS=vers)
        s: dict = {"stage": "intake", "pending_question": {"id": "bq_table"}}
        out: list[str] = []
        for a in (TABLE, "sales", "day", "store", "W", "4", "1"):
            s[routing.REPLY_KEY] = []
            intake.intake_step({"answer": a}, _ctx(s))
            out.append("\n".join(s.get(routing.REPLY_KEY) or []))
        return s, out

    s1, r1 = _walk("2.5")
    assert "target value" in r1[0] and "track" not in r1[0].lower()
    assert "**Forecast setup summary:**" in r1[-1] and "Track" not in r1[-1]
    assert "timesfm_version" not in s1["intake_answers"]
    s2, r2 = _walk("2.5,3.0")
    assert s2["pending_question"]["id"] == "timesfm_version"
    assert "Which TimesFM model version" in r2[-1]


def test_nodes_setup_scan_approval_forecast_and_errors(monkeypatch, caplog):
    _env(monkeypatch, GOOGLE_CLOUD_PROJECT="proj", TFA_BUCKET="local")
    _env(monkeypatch, TFA_FAKE_BACKENDS="true", BQ_AUTO_APPROVE_BYTES="0")
    _env(monkeypatch, BQ_MAX_BYTES=str(5 * GB))
    chk: dict = {}
    nodes.check_setup(None, _ctx(chk))
    rep = chk["reply"][0]
    assert (
        chk["setup_ok"] and "not checked" in rep and "fake backend" not in rep
    )

    raw = {
        "name": "store-weekly",
        "data_source": {"type": "bigquery", "table": TABLE},
        "columns": {"target": "units", "date": "week", "series_ids": ["store"]},
        "aggregation": {"frequency": "W", "agg": "sum"},
        "horizon": 4,
        "evaluation": {"arima_baseline": False},
    }
    spec = spec_lib.with_defaults(raw, settings.get().spec_defaults())
    est, billed = [10 * GB], []
    sch = [
        NS(name=n, field_type=t, mode="NULLABLE")
        for n, t in (("week", "DATE"), ("store", "STRING"), ("units", "INT64"))
    ]
    mod = datetime.datetime(2026, 1, 5, tzinfo=datetime.UTC)

    def _query(_sql, job_config=None, **_k):
        if not getattr(job_config, "dry_run", False):
            billed.append(getattr(job_config, "maximum_bytes_billed", None))
        df = data.aggregate_frame(synthetic_data.store_sales_df(), spec)
        df["ds"] = df["ds"].dt.date
        res = NS(to_dataframe=lambda: df)
        return NS(total_bytes_processed=est[0], result=lambda timeout=None: res)

    tbl = NS(schema=sch, table_type="TABLE", modified=mod)
    cli = NS(get_table=lambda *_a, **_k: tbl, query=_query)
    monkeypatch.setattr(nodes.bq_lib, "bq_client", lambda _p: cli)
    st: dict = {"spec": spec, "stage": "data"}
    assert nodes.prepare_data(None, _ctx(st)).actions.route == R.ASK
    assert "BigQuery scan refused" in "\n".join(st["reply"]) and not billed
    est[0], st["reply"] = 2 * GB, []
    assert nodes.prepare_data(None, _ctx(st)).actions.route == R.ASK
    assert "BigQuery scan approval required" in "\n".join(st["reply"])
    nodes.decline_gate(None, _ctx(st))
    assert not billed and st.get(routing.GATE_KEY) is None
    assert nodes.prepare_data(None, _ctx(st)).actions.route == R.ASK
    nodes.resume_gate(None, _ctx(st))
    assert nodes.prepare_data(None, _ctx(st)).actions.route == R.GO
    assert billed == [5 * GB]
    nodes.start_forecast(None, _ctx(st))
    assert st["stage"] == "forecast_done" and st["last_run_id"]

    st["save_setup_name"] = "alice-weekly"
    nodes.save_setup(None, _ctx(st, user_id="alice"))
    bob, alice = {}, {}
    nodes.show_setups(None, _ctx(bob, user_id="bob"))
    nodes.show_setups(None, _ctx(alice, user_id="alice"))
    assert "alice-weekly" in alice["setup_names"] and (
        "alice-weekly" not in bob["setup_names"]
    )
    secret = "gs://ops-secret/10.0.0.1"
    assert routing.error_text(RuntimeError(secret)) == routing.ERROR_IN_LOG
    monkeypatch.setattr(
        nodes.setups,
        "save_setup",
        lambda *_a, **_k: (_ for _ in ()).throw(RuntimeError(secret)),
    )
    err: dict = {"spec": spec}
    with caplog.at_level(logging.WARNING):
        nodes.save_setup(None, _ctx(err))
    assert secret not in "\n".join(err["reply"]) and secret in caplog.text


def test_llm_nodes_and_app_utils(monkeypatch):
    for node in (llm_nodes.read_turn, llm_nodes.write_reading):
        opts = node.model.client_kwargs["http_options"]
        assert opts.timeout == llm_nodes.MODEL_TIMEOUT_S * 1000 == 60_000
    facts: dict = {"title": "Demo", "horizon": 4, "forecast_total": 500.0}
    facts |= {"run_id": "demo-999999", "quality_summary": {"thresholds": {}}}
    prompt = llm_nodes._reading_instruction(_ctx({"exec_facts": facts}))
    assert "demo-999999" not in prompt and "thresholds" not in prompt
    assert json.loads(prompt.split("\n", 1)[1]) == report.reading_facts(facts)
    _env(monkeypatch, READING_RETRY_LIMIT="1")
    st: dict = {"exec_facts": facts}
    bad = {"text": "Forecast is 888888.", "numbers_used": ["888888"]}
    assert report_nodes.check_reading(bad, _ctx(st)).actions.route == R.RETRY
    assert report_nodes.check_reading(bad, _ctx(st)).actions.route == R.OK
    assert st["reading"]["author"] == "template"

    sess, mem = services.get_session_service, services.get_memory_service
    _env(monkeypatch, SESSION_SERVICE_URI=services.SESSION_SERVICE_URI)
    _env(monkeypatch, GOOGLE_CLOUD_AGENT_ENGINE_ID="   ")
    assert type(sess()).__name__ == "InMemorySessionService"
    assert type(mem()).__name__ == "InMemoryMemoryService"
    _env(monkeypatch, GOOGLE_CLOUD_AGENT_ENGINE_ID="456")
    assert type(mem()).__name__ == "VertexAiMemoryBankService"
    _env(monkeypatch, GOOGLE_CLOUD_AGENT_ENGINE_ID="")
    built: dict = {}
    ops = {"": ["ping"]}
    fake = NS(
        set_up=lambda: None, register_operations=lambda: ops, ping=lambda: "ok"
    )
    monkeypatch.setattr(
        adapter, "AdkApp", lambda **kw: built.update(kw) or fake
    )
    app = FastAPI()
    adapter.attach_reasoning_engine_routes(app)
    tc = TestClient(app)
    res = tc.post("/api/reasoning_engine", json={"class_method": "ping"}).json()
    assert res == {"output": "ok"}
    assert built["memory_service_builder"] is services.get_memory_service
