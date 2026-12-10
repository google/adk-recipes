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

"""Data snapshots in GCS: canonical panel, fingerprint, meta.json, source key.

Layout under gs://<bucket>/timesfm-agent/:
  snapshots/<fingerprint>/panel.parquet  series_id (str), ds (datetime64,
      period start), y (float; NaN on the `horizon` future rows per series),
      then the covariates under their spec names (sorted).
  snapshots/<fingerprint>/meta.json      descriptive metadata (build_meta).
  snapshots/by-source/<source_key>.json  {"fingerprint": ...}: which snapshot
      a source query produced, so an unchanged source is reused without
      reading it again.

The fingerprint is a hash of the panel's content, known only after the data
has been read. The source key is a hash of the source query plus a change
marker (for a BigQuery table, its last-modified time), known before reading
anything.

Storage test hook: when TFA_LOCAL_GCS_ROOT is set, gs://<bucket>/<key> maps to
<root>/<bucket>/<key>, so the same code paths run against a local folder
(unit tests and local container runs).
"""

from __future__ import annotations

import contextlib
import hashlib
import io
import json
import logging
import os
import tempfile
import threading
from collections.abc import Callable
from typing import Any

import numpy as np
import pandas as pd

from . import backtest as splits_lib
from . import spec as spec_lib

logger = logging.getLogger(__name__)

PANDAS_FREQ = spec_lib.PANDAS_FREQ
FILES = ("panel.parquet", "meta.json")

# Spec sections that decide the panel's content (source, columns,
# aggregation, and the horizon, which sets the number of future rows).
PANEL_FIELDS = ("data_source", "columns", "aggregation", "horizon")

_client = None
_GCS_LOCK = threading.Lock()
_LOCAL_IO_LOCK = threading.Lock()


# ---------------------------------------------------------------------------
# Storage
# ---------------------------------------------------------------------------


def _gcs():
    global _client
    if _client is not None:
        return _client
    with _GCS_LOCK:
        if _client is None:
            from google.cloud import storage

            _client = storage.Client()
        return _client


def _is_not_found(exc: BaseException) -> bool:
    if isinstance(exc, FileNotFoundError):
        return True
    try:
        from google.api_core import exceptions as api_exceptions

        if isinstance(exc, api_exceptions.NotFound):
            return True
    except ImportError:
        pass
    return type(exc).__name__ == "NotFound"


def _is_precondition_failed(exc: BaseException) -> bool:
    try:
        from google.api_core import exceptions as api_exceptions

        if isinstance(exc, api_exceptions.PreconditionFailed):
            return True
    except ImportError:
        pass
    return type(exc).__name__ == "PreconditionFailed"


def _validate_gs_key(key: str, uri: str) -> str:
    if "\\" in key or "\x00" in key or key.startswith("/"):
        raise ValueError(f"Unsafe storage URI: {uri!r}")
    parts = key.split("/")
    if any(p in ("", ".", "..") for p in parts):
        raise ValueError(f"Unsafe storage URI: {uri!r}")
    return key


def _split(uri: str) -> tuple[str, str]:
    if not uri.startswith("gs://"):
        raise ValueError(f"Expected a gs:// URI, got {uri!r}")
    rest = uri[len("gs://") :]
    raw_bucket, sep, key = rest.partition("/")
    if not raw_bucket or raw_bucket != spec_lib.normalize_bucket(raw_bucket):
        raise ValueError(f"Unsafe storage bucket in URI: {uri!r}")
    if sep and key:
        _validate_gs_key(key, uri)
    elif sep and not key:
        raise ValueError(f"Unsafe storage URI: {uri!r}")
    return raw_bucket, key


def local_path(uri: str) -> str | None:
    """Local filesystem path for a URI, or None when it must go to real GCS."""
    if uri.startswith("gs://"):
        bucket, key = _split(uri)
        root = os.getenv("TFA_LOCAL_GCS_ROOT")
        if not root:
            return None
        target = (
            os.path.join(root, bucket, key)
            if key
            else os.path.join(root, bucket)
        )
        root_real = os.path.realpath(root)
        target_real = os.path.realpath(target)
        try:
            contained = (
                os.path.commonpath([root_real, target_real]) == root_real
            )
        except ValueError:
            contained = False
        if not contained:
            raise ValueError(
                f"Storage path escapes TFA_LOCAL_GCS_ROOT: {uri!r}"
            )
        return os.path.normpath(target)
    if uri.startswith("file://"):
        raw = uri[len("file://") :]
        if "\x00" in raw or ".." in raw.replace("\\", "/").split("/"):
            raise ValueError(f"Unsafe local URI: {uri!r}")
        return raw
    if "\x00" in uri or ".." in uri.replace("\\", "/").split("/"):
        raise ValueError(f"Unsafe local path: {uri!r}")
    return uri


def _write_local_atomic(path: str, data: bytes) -> None:
    parent = os.path.dirname(path) or "."
    os.makedirs(parent, exist_ok=True)
    fd, tmp_path = tempfile.mkstemp(prefix=".tmp-", dir=parent)
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
        os.replace(tmp_path, path)
    except BaseException:
        with contextlib.suppress(OSError):
            os.unlink(tmp_path)
        raise


def join(base: str, *parts: str) -> str:
    out = base.rstrip("/")
    for p in parts:
        out += "/" + str(p).strip("/")
    return out


def exists(uri: str) -> bool:
    lp = local_path(uri)
    if lp is not None:
        return os.path.exists(lp)
    b, k = _split(uri)
    return _gcs().bucket(b).blob(k).exists()


def read_bytes(uri: str) -> bytes:
    lp = local_path(uri)
    if lp is not None:
        with open(lp, "rb") as f:
            return f.read()
    b, k = _split(uri)
    return _gcs().bucket(b).blob(k).download_as_bytes()


def read_bytes_or_none(uri: str) -> bytes | None:
    """Read bytes from local root or GCS; returns None only if missing."""
    try:
        return read_bytes(uri)
    except Exception as exc:  # pylint: disable=broad-except
        if _is_not_found(exc):
            return None
        raise


def write_bytes(
    uri: str, data: bytes, content_type: str = "application/octet-stream"
) -> str:
    lp = local_path(uri)
    if lp is not None:
        _write_local_atomic(lp, data)
        return uri
    b, k = _split(uri)
    _gcs().bucket(b).blob(k).upload_from_string(data, content_type=content_type)
    return uri


def read_text(uri: str) -> str:
    return read_bytes(uri).decode("utf-8")


def write_text(
    uri: str, text: str, content_type: str = "text/plain; charset=utf-8"
) -> str:
    return write_bytes(uri, text.encode("utf-8"), content_type)


def read_json(uri: str):
    """Read and parse JSON, raising ValueError on unreadable or corrupt JSON."""
    raw = read_bytes(uri)
    try:
        return json.loads(raw.decode("utf-8"))
    except (json.JSONDecodeError, UnicodeDecodeError) as exc:
        logger.warning("Corrupt JSON in %s: %s", uri, exc)
        raise ValueError(f"Corrupt JSON in {uri}") from exc


def read_json_or_none(uri: str) -> Any:
    """Read and parse JSON, returning None when missing or unreadable."""
    raw = read_bytes_or_none(uri)
    if raw is None:
        return None
    try:
        return json.loads(raw.decode("utf-8"))
    except (json.JSONDecodeError, UnicodeDecodeError) as exc:
        logger.warning("Ignoring corrupt JSON in %s: %s", uri, exc)
        return None


def write_json(uri: str, obj) -> str:
    return write_text(
        uri,
        json.dumps(obj, indent=2, sort_keys=True, default=_json_default),
        "application/json",
    )


def update_json(
    uri: str,
    updater: Callable[[dict[str, Any] | None], dict[str, Any]],
    *,
    default: Callable[[Any], Any] | None = None,
    max_retries: int = 3,
) -> dict[str, Any]:
    """Read-modify-write one JSON object atomically (locked locally, generation-matched on GCS)."""
    encoder = default or _json_default
    lp = local_path(uri)
    if lp is not None:
        with _LOCAL_IO_LOCK:
            existing: dict[str, Any] | None = None
            try:
                with open(lp, "rb") as f:
                    loaded = json.loads(f.read().decode("utf-8"))
                    if isinstance(loaded, dict):
                        existing = loaded
                    else:
                        logger.warning(
                            "Ignoring non-object JSON in %s (got %s)",
                            uri,
                            type(loaded).__name__,
                        )
            except FileNotFoundError:
                existing = None
            except (json.JSONDecodeError, UnicodeDecodeError) as exc:
                logger.warning("Overwriting corrupt JSON in %s: %s", uri, exc)
                existing = None
            doc = updater(existing)
            encoded = json.dumps(
                doc, indent=2, sort_keys=True, default=encoder
            ).encode("utf-8")
            _write_local_atomic(lp, encoded)
            return doc

    b, k = _split(uri)
    for attempt in range(max_retries):
        blob = _gcs().bucket(b).blob(k)
        existing = None
        gen: int | None = 0
        try:
            raw = blob.download_as_bytes()
            gen = getattr(blob, "generation", None)
            try:
                loaded = json.loads(raw.decode("utf-8"))
            except (json.JSONDecodeError, UnicodeDecodeError) as exc:
                logger.warning("Overwriting corrupt JSON in %s: %s", uri, exc)
                loaded = None
            if isinstance(loaded, dict):
                existing = loaded
            elif loaded is not None:
                logger.warning(
                    "Ignoring non-object JSON in %s (got %s)",
                    uri,
                    type(loaded).__name__,
                )
        except Exception as exc:  # pylint: disable=broad-except
            if not _is_not_found(exc):
                raise
            gen = 0
        doc = updater(existing)
        encoded = json.dumps(
            doc, indent=2, sort_keys=True, default=encoder
        ).encode("utf-8")
        try:
            kwargs: dict[str, Any] = {"content_type": "application/json"}
            if gen is not None:
                kwargs["if_generation_match"] = gen
            blob.upload_from_string(encoded, **kwargs)
            return doc
        except Exception as exc:  # pylint: disable=broad-except
            if _is_precondition_failed(exc) and attempt + 1 < max_retries:
                continue
            raise
    raise RuntimeError(f"Failed to update {uri} after {max_retries} attempts")


def list_json_uris(prefix_uri: str) -> list[str]:
    """Immediate child `.json` URIs under `prefix_uri`, sorted by name."""
    lp = local_path(prefix_uri)
    if lp is not None:
        if not os.path.isdir(lp):
            return []
        return [
            join(prefix_uri, fn)
            for fn in sorted(os.listdir(lp))
            if fn.endswith(".json") and os.path.isfile(os.path.join(lp, fn))
        ]
    b, key = _split(prefix_uri)
    key_prefix = f"{key.rstrip('/')}/" if key else ""
    uris: list[str] = []
    for blob in _gcs().list_blobs(b, prefix=key_prefix):
        rel = blob.name[len(key_prefix) :]
        if not rel.endswith(".json") or "/" in rel:
            continue
        uris.append(f"gs://{b}/{blob.name}")
    return sorted(uris)


def delete(uri: str) -> None:
    """Delete one object (gs:// or local). Missing objects are ignored."""
    lp = local_path(uri)
    if lp is not None:
        with contextlib.suppress(FileNotFoundError):
            os.remove(lp)
        return
    b, k = _split(uri)
    blob = _gcs().bucket(b).blob(k)
    try:
        blob.delete()
    except Exception as exc:  # pylint: disable=broad-except
        if not _is_not_found(exc):
            raise


# ---------------------------------------------------------------------------
# Panel, fingerprint and meta
# ---------------------------------------------------------------------------


def canonical_panel(panel: pd.DataFrame) -> pd.DataFrame:
    df = panel.copy()
    df["series_id"] = df["series_id"].astype(str)
    df["ds"] = pd.to_datetime(df["ds"]).astype("datetime64[ns]")
    df["y"] = pd.to_numeric(df["y"], errors="coerce").astype(float)
    cols = [
        "series_id",
        "ds",
        "y",
        *sorted(c for c in df.columns if c not in ("series_id", "ds", "y")),
    ]
    return (
        df[cols]
        .sort_values(["series_id", "ds"], kind="mergesort")
        .reset_index(drop=True)
    )


def fingerprint(panel: pd.DataFrame) -> str:
    """16 hex chars of sha256 over the canonical CSV of the panel.

    Stable across runs and machines. The future rows are included, so a
    change in planned covariate values or in the horizon gives a new
    fingerprint (and so a new run ID and snapshot folder).
    """
    canon = canonical_panel(panel)
    canon["ds"] = canon["ds"].dt.strftime("%Y-%m-%d")
    for c in canon.columns:
        if canon[c].dtype == object or pd.api.types.is_string_dtype(canon[c]):
            canon[c] = canon[c].astype(object).where(canon[c].notna(), "")
    blob = canon.to_csv(index=False, float_format="%.6g", na_rep="").encode(
        "utf-8"
    )
    return hashlib.sha256(blob).hexdigest()[:16]


def _iso(d) -> str:
    return str(pd.Timestamp(d).date())


def build_meta(panel: pd.DataFrame, spec: dict) -> dict:
    """meta.json content.

    The splits recorded here are descriptive: they follow the spec that wrote
    the snapshot. Specs that share a panel but differ in their evaluation
    settings share the folder, so callers recompute splits from their own
    spec instead of reading them from here.
    """
    panel = canonical_panel(panel)
    freq = spec["aggregation"]["frequency"]
    horizon = int(spec["horizon"])
    ev = spec["evaluation"]
    all_ds = sorted(panel["ds"].unique())
    future = all_ds[-horizon:] if horizon and len(all_ds) > horizon else []
    periods = all_ds[: len(all_ds) - len(future)]
    past = panel[panel["ds"].isin(periods)]
    vol = past.groupby("series_id")["y"].sum(min_count=1).fillna(0.0)
    order = sorted(vol.index, key=lambda k: (-float(vol[k]), k))
    n_cutoffs = int(ev.get("n_cutoffs") or 6)
    step = int(ev.get("cutoff_step") or horizon)
    final = int(
        ev.get("final_test_periods")
        or spec_lib.default_final_test_periods(freq, horizon)
    )
    splits = splits_lib.compute_splits(
        len(periods), horizon, n_cutoffs, step, final
    )

    def cutoff_dates(idx):
        return [_iso(periods[i]) for i in idx if 0 <= i < len(periods)]

    splits = dict(
        splits,
        scoring_cutoff_dates=cutoff_dates(splits["scoring_cutoffs"]),
        final_test_cutoff_dates=cutoff_dates(splits["final_test_cutoffs"]),
    )
    cols = spec["columns"]
    return {
        "fingerprint": fingerprint(panel),
        "frequency": freq,
        "pandas_freq": PANDAS_FREQ.get(freq),
        "horizon": horizon,
        "season_length": int(
            ev.get("season_length") or splits_lib.season_length(freq)
        ),
        "series_ids": order,
        "series_volume": {k: round(float(vol[k]), 6) for k in order},
        "n_series": len(order),
        "n_periods": len(periods),
        "first_ds": _iso(periods[0]) if periods else None,
        "last_ds": _iso(periods[-1]) if periods else None,
        "future_ds": [_iso(d) for d in future],
        "known_covariates": list(spec_lib.known_covariates(spec)),
        "past_only_covariates": list(spec_lib.past_only_covariates(spec)),
        "categorical_covariates": list(spec_lib.categorical_covariates(spec)),
        "agg": spec["aggregation"]["agg"],
        "splits": splits,
        "source_columns": {
            "series_ids": list(cols.get("series_ids") or []),
            "date": cols["date"],
            "target": cols["target"],
        },
    }


def _json_default(o):
    if isinstance(o, np.integer):
        return int(o)
    if isinstance(o, np.floating):
        return float(o)
    return str(o)


# ---------------------------------------------------------------------------
# Source key and snapshot read/write in GCS
# ---------------------------------------------------------------------------


def source_key(spec: dict, change_marker: str | None) -> str | None:
    """16 hex chars identifying a source query and the state of its source.

    `change_marker` changes whenever the source's data may have changed (a
    BigQuery table's last-modified time). None means the source has no
    reliable marker (views, external tables): the result is None and the
    source is always read again.
    """
    if not change_marker:
        return None
    norm = spec_lib.normalised(spec)
    query = {k: norm.get(k) for k in PANEL_FIELDS}
    blob = json.dumps(query, sort_keys=True) + "|" + str(change_marker)
    return hashlib.sha256(blob.encode("utf-8")).hexdigest()[:16]


def _root(bucket: str) -> str:
    return f"gs://{spec_lib.normalize_bucket(bucket)}/{spec_lib.PREFIX}"


def pointer_uri(bucket: str, key: str) -> str:
    clean_key = str(key or "")
    if (
        not clean_key
        or ".." in clean_key
        or not spec_lib.SEGMENT_RE.fullmatch(clean_key)
    ):
        raise ValueError(f"Invalid source key: {key!r}")
    return join(_root(bucket), "snapshots", "by-source", f"{clean_key}.json")


def find_by_source(bucket: str, key: str | None) -> str | None:
    """Snapshot URI recorded for a source key, if the snapshot still exists."""
    if not key:
        return None
    pointer = pointer_uri(bucket, key)
    doc = read_json_or_none(pointer)
    if not isinstance(doc, dict):
        return None
    fp = str(doc.get("fingerprint") or "")
    if not fp:
        return None
    uri = spec_lib.snapshot_uri(bucket, fp)
    if all(exists(join(uri, name)) for name in FILES):
        return uri
    return None


def write(
    bucket: str,
    panel: pd.DataFrame,
    meta: dict,
    key: str | None = None,
) -> str:
    """Write panel.parquet + meta.json (and the source pointer). Returns URI."""
    uri = spec_lib.snapshot_uri(bucket, meta["fingerprint"])
    buf = io.BytesIO()
    canonical_panel(panel).to_parquet(buf, index=False)
    write_bytes(join(uri, "panel.parquet"), buf.getvalue())
    write_json(join(uri, "meta.json"), meta)
    if key:
        write_json(
            pointer_uri(bucket, key), {"fingerprint": meta["fingerprint"]}
        )
    return uri


def load(uri: str) -> tuple[pd.DataFrame, dict]:
    """(panel, meta) from a gs:// snapshot URI or a local snapshot folder."""
    meta = read_json(join(uri, "meta.json"))
    if not isinstance(meta, dict):
        raise ValueError(
            f"Corrupt snapshot metadata in {uri}: expected JSON object"
        )
    panel = pd.read_parquet(io.BytesIO(read_bytes(join(uri, "panel.parquet"))))
    panel["series_id"] = panel["series_id"].astype(str)
    panel["ds"] = pd.to_datetime(panel["ds"]).astype("datetime64[ns]")
    return panel, meta
