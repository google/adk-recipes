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

"""Run records, status tracking, runtime estimation, and output storage.

Stores run inputs, live status, and forecast outputs under
gs://<bucket>/timesfm-agent/runs/<run_id>/ (delegated through snapshot.py,
which maps gs:// URIs to TFA_LOCAL_GCS_ROOT when that env var is set).
"""

from __future__ import annotations

import datetime
import io
import json
import logging
import os
import re
from dataclasses import dataclass
from typing import Any

import numpy as np
import pandas as pd

from . import snapshot as snapshot_lib
from . import spec as spec_lib

logger = logging.getLogger(__name__)

_FILENAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")


def _now() -> str:
    return (
        datetime.datetime.now(datetime.UTC)
        .replace(microsecond=0)
        .isoformat()
        .replace("+00:00", "Z")
    )


def _json_default(obj: Any) -> Any:
    if isinstance(obj, np.integer):
        return int(obj)
    if isinstance(obj, np.floating):
        return float(obj)
    if isinstance(obj, (pd.Timestamp, datetime.date, datetime.datetime)):
        return obj.isoformat()
    return str(obj)


# ---------------------------------------------------------------------------
# Storage (delegated through snapshot.py)
# ---------------------------------------------------------------------------


def _validate_filename(filename: str) -> str:
    fn = str(filename or "")
    if (
        not fn
        or "/" in fn
        or "\\" in fn
        or ".." in fn
        or fn in (".", "..")
        or not _FILENAME_RE.fullmatch(fn)
    ):
        raise ValueError(f"Invalid run filename: {filename!r}")
    return fn


def _check_bucket(bucket: str) -> str:
    raw = str(bucket or "").strip()
    if raw.startswith("local://") and not os.getenv("TFA_LOCAL_GCS_ROOT"):
        raise ValueError(
            "TFA_LOCAL_GCS_ROOT must be set when using a local:// bucket."
        )
    return spec_lib.normalize_bucket(bucket)


def run_uri(bucket: str, run_id_value: str) -> str:
    """Canonical URI for a run folder."""
    return spec_lib.run_uri(
        spec_lib.normalize_bucket(bucket),
        spec_lib.validate_run_id(run_id_value),
    )


def _gcs_blob_uri(bucket: str, run_id_value: str, filename: str) -> str:
    clean_bucket = _check_bucket(bucket)
    clean_run_id = spec_lib.validate_run_id(run_id_value)
    clean_file = _validate_filename(filename)
    return f"{spec_lib.run_uri(clean_bucket, clean_run_id)}/{clean_file}"


def _write_file_bytes(
    bucket: str,
    run_id_value: str,
    filename: str,
    data: bytes,
    content_type: str = "application/octet-stream",
) -> str:
    """Write bytes to GCS or TFA_LOCAL_GCS_ROOT via snapshot.py."""
    uri = _gcs_blob_uri(bucket, run_id_value, filename)
    return snapshot_lib.write_bytes(uri, data, content_type=content_type)


def _read_file_bytes(
    bucket: str, run_id_value: str, filename: str
) -> bytes | None:
    """Read bytes from GCS or TFA_LOCAL_GCS_ROOT; returns None if not found."""
    uri = _gcs_blob_uri(bucket, run_id_value, filename)
    return snapshot_lib.read_bytes_or_none(uri)


def _write_json_file(
    bucket: str, run_id_value: str, filename: str, payload: Any
) -> str:
    text = json.dumps(payload, indent=2, sort_keys=True, default=_json_default)
    return _write_file_bytes(
        bucket,
        run_id_value,
        filename,
        text.encode("utf-8"),
        content_type="application/json",
    )


def _read_json_file(bucket: str, run_id_value: str, filename: str) -> Any:
    raw = _read_file_bytes(bucket, run_id_value, filename)
    if raw is None:
        return None
    try:
        return json.loads(raw.decode("utf-8"))
    except (json.JSONDecodeError, UnicodeDecodeError) as exc:
        logger.warning(
            "Ignoring corrupt JSON in run %s file %s: %s",
            run_id_value,
            filename,
            exc,
        )
        return None


def write_file(
    bucket: str,
    run_id_value: str,
    filename: str,
    data: bytes,
    content_type: str = "application/octet-stream",
) -> str:
    """Writes a file to the run folder; returns where it was written.

    With TFA_LOCAL_GCS_ROOT set that is the local file, not the gs:// URI
    the storage hook maps to it.
    """
    written = _write_file_bytes(
        bucket, run_id_value, filename, data, content_type
    )
    if written.startswith("gs://"):
        hook_path = snapshot_lib.local_path(written)
        if hook_path is not None:
            return hook_path
    return written


def to_jsonable(obj: Any) -> Any:
    """`obj` with numpy and date values turned into plain JSON types."""
    return json.loads(json.dumps(obj, default=_json_default))


# ---------------------------------------------------------------------------
# Run ID and runtime estimation
# ---------------------------------------------------------------------------


def compute_run_id(spec: dict, fingerprint: str) -> str:
    """Deterministic run ID from canonical spec and data fingerprint."""
    fn = getattr(spec_lib, "compute_run_id", spec_lib.run_id)
    return fn(spec, fingerprint)


# ---------------------------------------------------------------------------
# Run inputs
# ---------------------------------------------------------------------------


@dataclass
class RunRecord:
    """The inputs of a forecast run, as saved to `inputs.json`."""

    bucket: str
    run_id: str
    spec: dict
    snapshot_uri: str
    fingerprint: str
    run_uri: str = ""
    created_at: str = ""

    def __post_init__(self) -> None:
        if not self.run_uri:
            self.run_uri = run_uri(self.bucket, self.run_id)
        if not self.created_at:
            self.created_at = _now()

    def to_dict(self) -> dict[str, Any]:
        return {
            "bucket": self.bucket,
            "run_id": self.run_id,
            "spec": self.spec,
            "snapshot_uri": self.snapshot_uri,
            "fingerprint": self.fingerprint,
            "run_uri": self.run_uri,
            "created_at": self.created_at,
        }


def save_run_inputs(
    bucket: str,
    run_id: str,
    spec: dict,
    snapshot_uri: str,
    fingerprint: str,
) -> RunRecord:
    """Save `spec.json` and `inputs.json` under the run directory and return a `RunRecord`."""
    record = RunRecord(
        bucket=bucket,
        run_id=run_id,
        spec=spec,
        snapshot_uri=snapshot_uri,
        fingerprint=fingerprint,
    )
    _write_json_file(bucket, run_id, "spec.json", spec)
    _write_json_file(bucket, run_id, "inputs.json", record.to_dict())
    return record


# ---------------------------------------------------------------------------
# Status read/write
# ---------------------------------------------------------------------------


def read_status(bucket: str, run_id: str) -> dict | None:
    """Read `status.json` for a run, or return None when absent."""
    data = _read_json_file(bucket, run_id, "status.json")
    return data if isinstance(data, dict) else None


def write_status(
    bucket: str,
    run_id: str,
    state: str,
    phase: str,
    percent: int,
    message: str,
    **extra: Any,
) -> dict:
    """Write `status.json` for a run, preserving `started_at` from any prior status."""
    uri = _gcs_blob_uri(bucket, run_id, "status.json")
    canonical_run_uri = run_uri(bucket, run_id)

    def _build(existing: dict[str, Any] | None) -> dict[str, Any]:
        prev = existing or {}
        now = _now()
        started_at = prev.get("started_at") or now
        doc: dict[str, Any] = {
            "run_id": run_id,
            "state": state,
            "phase": phase,
            "percent": int(percent),
            "message": str(message),
            "started_at": started_at,
            "updated_at": now,
            "run_uri": canonical_run_uri,
            **extra,
        }
        if state in ("done", "failed") and "finished_at" not in doc:
            doc["finished_at"] = now
        return doc

    return snapshot_lib.update_json(uri, _build, default=_json_default)


# ---------------------------------------------------------------------------
# Outputs read/write
# ---------------------------------------------------------------------------


def _extract_df(result: dict, *keys: str) -> pd.DataFrame | None:
    frames = result.get("frames")
    for k in keys:
        val = result.get(k)
        if isinstance(val, pd.DataFrame):
            return val
        if isinstance(frames, dict):
            fval = frames.get(k)
            if isinstance(fval, pd.DataFrame):
                return fval
    return None


def save_outputs(bucket: str, run_id: str, result: dict) -> dict:
    """Write `backtest_scores.json`, `forecast.csv`, `backtest_predictions.csv`,
    `final_test_predictions.csv`, and `quality_report.md` (if present)."""
    written: dict[str, str] = {"run_uri": run_uri(bucket, run_id)}

    scores = result.get("backtest_scores")
    if scores is None:
        scores = result.get("scores")
    if scores is not None:
        written["backtest_scores"] = _write_json_file(
            bucket, run_id, "backtest_scores.json", scores
        )

    forecast_df = _extract_df(result, "forecast_df", "forecast")
    if forecast_df is not None:
        csv_bytes = forecast_df.to_csv(index=False).encode("utf-8")
        written["forecast"] = _write_file_bytes(
            bucket, run_id, "forecast.csv", csv_bytes, content_type="text/csv"
        )

    backtest_df = _extract_df(
        result, "backtest_df", "backtest_predictions", "backtest"
    )
    if backtest_df is not None:
        csv_bytes = backtest_df.to_csv(index=False).encode("utf-8")
        written["backtest_predictions"] = _write_file_bytes(
            bucket,
            run_id,
            "backtest_predictions.csv",
            csv_bytes,
            content_type="text/csv",
        )

    final_test_df = _extract_df(
        result, "final_test_df", "final_test_predictions", "final_test"
    )
    if final_test_df is not None:
        csv_bytes = final_test_df.to_csv(index=False).encode("utf-8")
        written["final_test_predictions"] = _write_file_bytes(
            bucket,
            run_id,
            "final_test_predictions.csv",
            csv_bytes,
            content_type="text/csv",
        )

    quality_md = result.get("quality_report_md")
    if quality_md is None:
        qr = result.get("quality_report")
        if isinstance(qr, str):
            quality_md = qr
        elif isinstance(qr, dict):
            _write_json_file(bucket, run_id, "quality_report.json", qr)
            if isinstance(qr.get("markdown"), str):
                quality_md = qr["markdown"]
    if isinstance(quality_md, str) and quality_md:
        written["quality_report"] = _write_file_bytes(
            bucket,
            run_id,
            "quality_report.md",
            quality_md.encode("utf-8"),
            content_type="text/markdown; charset=utf-8",
        )

    return written


def _read_csv_df(bucket: str, run_id: str, filename: str) -> pd.DataFrame:
    raw = _read_file_bytes(bucket, run_id, filename)
    if raw is None or not raw.strip():
        return pd.DataFrame()
    # Series IDs stay text ("01" and "1011200" must not become numbers).
    try:
        return pd.read_csv(io.BytesIO(raw), dtype={"series_id": str})
    except pd.errors.EmptyDataError:
        return pd.DataFrame()


def load_outputs(bucket: str, run_id: str) -> dict:
    """Read `backtest_scores.json` and DataFrames `forecast_df`, `backtest_df`, `final_test_df`."""
    raw_scores = _read_json_file(bucket, run_id, "backtest_scores.json")
    if isinstance(raw_scores, dict):
        scores = raw_scores
    else:
        if raw_scores is not None:
            logger.warning(
                "Ignoring non-object backtest_scores.json in run %s (got %s)",
                run_id,
                type(raw_scores).__name__,
            )
        scores = {}
    forecast_df = _read_csv_df(bucket, run_id, "forecast.csv")
    backtest_df = _read_csv_df(bucket, run_id, "backtest_predictions.csv")
    final_test_df = _read_csv_df(bucket, run_id, "final_test_predictions.csv")
    raw_md = _read_file_bytes(bucket, run_id, "quality_report.md")
    quality_md = raw_md.decode("utf-8") if raw_md is not None else None

    return {
        "run_id": run_id,
        "run_uri": run_uri(bucket, run_id),
        "backtest_scores": scores,
        "scores": scores,
        "forecast_df": forecast_df,
        "backtest_df": backtest_df,
        "final_test_df": final_test_df,
        "frames": {
            "forecast": forecast_df,
            "backtest_predictions": backtest_df,
            "final_test_predictions": final_test_df,
        },
        "quality_report_md": quality_md,
    }
