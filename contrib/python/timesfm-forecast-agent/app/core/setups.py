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

"""Saved forecast setups (named, reusable configurations + run history).

Stores per-user setups at:
  gs://<bucket>/timesfm-agent/setups/<user_id>/<name>.json
(delegated through snapshot.py, which maps gs:// URIs to TFA_LOCAL_GCS_ROOT
when that env var is set).
"""

from __future__ import annotations

import copy
import datetime
import hashlib
import logging
import math
import os
import re
from typing import Any

from . import snapshot as snapshot_lib
from . import spec as spec_lib

logger = logging.getLogger(__name__)

SCHEMA_VERSION = 1
MAX_HISTORY = 50
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,39}$")


def _now() -> str:
    return (
        datetime.datetime.now(datetime.UTC)
        .replace(microsecond=0)
        .isoformat()
        .replace("+00:00", "Z")
    )


def slugify_name(name: str | None, spec: dict | None = None) -> str:
    """Turn a free-text setup name into a safe slug (`a-z0-9-`, max 40 chars)."""
    raw = str(name or "").strip()
    if not raw and spec:
        raw = spec_lib.default_name(spec)
    slug = spec_lib.slugify(raw or "forecast", max_len=40)
    if not NAME_RE.match(slug):
        slug = "forecast"
    return slug


def _slugify_user(user_id: str | None) -> str:
    raw = str(user_id or "default").strip() or "default"
    digest = hashlib.sha256(raw.encode("utf-8")).hexdigest()[:8]
    base = spec_lib.slugify(raw, max_len=31)
    return f"{base}-{digest}"


def source_summary(spec: dict) -> str:
    """Short human-readable summary of a spec's data source."""
    ds = (spec or {}).get("data_source") or {}
    stype = str(ds.get("type") or "bigquery").lower()
    if stype == "bigquery":
        table = ds.get("table") or "(unset table)"
        return f"BigQuery: {table}"
    return f"{stype} (not supported)"


def unsupported_source(setup: dict) -> str | None:
    """The source type of a saved setup that cannot be read, else None.

    A setup saved by an earlier version can name a source type that no longer
    exists; build_spec() would refuse it with a SpecError.
    """
    ds = (
        setup.get("data_source")
        or (setup.get("spec") or {}).get("data_source")
        or {}
    )
    stype = str(ds.get("type") or "bigquery").lower()
    return None if stype in spec_lib.SOURCE_TYPES else stype


# ---------------------------------------------------------------------------
# Storage (delegated through snapshot.py)
# ---------------------------------------------------------------------------


def _check_bucket(bucket: str) -> str:
    raw = str(bucket or "").strip()
    if raw.startswith("local://") and not os.getenv("TFA_LOCAL_GCS_ROOT"):
        raise ValueError(
            "TFA_LOCAL_GCS_ROOT must be set when using a local:// bucket."
        )
    return spec_lib.normalize_bucket(bucket)


def _gcs_user_prefix(bucket: str, user_id: str) -> str:
    uid = _slugify_user(user_id)
    return f"gs://{_check_bucket(bucket)}/{spec_lib.PREFIX}/setups/{uid}"


def _gcs_setup_uri(bucket: str, user_id: str, name: str) -> str:
    slug = slugify_name(name)
    return f"{_gcs_user_prefix(bucket, user_id)}/{slug}.json"


def _read_setup_doc(
    bucket: str, user_id: str, slug: str
) -> dict[str, Any] | None:
    uri = _gcs_setup_uri(bucket, user_id, slug)
    try:
        doc = snapshot_lib.read_json_or_none(uri)
    except ValueError as exc:
        logger.warning("Ignoring corrupt setup %s: %s", uri, exc)
        return None
    if doc is not None and not isinstance(doc, dict):
        logger.warning(
            "Ignoring non-object setup %s (got %s)", uri, type(doc).__name__
        )
        return None
    return doc


# ---------------------------------------------------------------------------
# Public setup API
# ---------------------------------------------------------------------------


def _to_metadata(doc: dict[str, Any]) -> dict[str, Any]:
    """Extract standard setup metadata fields while retaining full setup info."""
    spec = doc.get("spec") or {}
    cols = spec.get("columns") or {}
    agg = spec.get("aggregation") or {}
    last_run = doc.get("last_run") or {}
    target = doc.get("target") or cols.get("target") or ""
    frequency = doc.get("frequency") or agg.get("frequency") or "W"
    raw_h = doc.get("horizon")
    if raw_h is None or raw_h == "":
        raw_h = spec.get("horizon")
    horizon = 4
    if not isinstance(raw_h, bool) and raw_h is not None:
        try:
            f_h = float(raw_h)
            if math.isfinite(f_h) and f_h.is_integer() and int(f_h) >= 1:
                horizon = int(f_h)
        except (TypeError, ValueError):
            pass
    src_summary = doc.get("source_summary") or source_summary(spec)
    last_run_id = str(doc.get("last_run_id") or last_run.get("run_id") or "")
    last_data_end = str(
        doc.get("last_data_end") or last_run.get("data_end") or ""
    )
    updated_at = str(doc.get("updated_at") or doc.get("created_at") or "")
    return {
        **doc,
        "name": str(doc.get("name") or ""),
        "target": str(target),
        "frequency": str(frequency),
        "horizon": horizon,
        "source_summary": str(src_summary),
        "last_run_id": last_run_id,
        "last_data_end": last_data_end,
        "updated_at": updated_at,
    }


def load_setup(
    bucket: str, name: str, user_id: str = "default"
) -> dict[str, Any] | None:
    """Load a saved setup by name, or return None if it does not exist."""
    if not name or not str(name).strip():
        return None
    slug = slugify_name(name)
    doc = _read_setup_doc(bucket, user_id, slug)
    if not isinstance(doc, dict):
        return None
    return _to_metadata(doc)


def save_setup(
    bucket: str,
    name: str,
    spec: dict,
    run_id: str = "",
    data_end: str = "",
    forecast_uri: str = "",
    user_id: str = "default",
) -> dict[str, Any]:
    """Create or update a saved setup and append to its run history."""
    full = spec_lib.with_defaults(spec or {})
    slug = slugify_name(name or full.get("profile") or full.get("name"), full)
    uid = _slugify_user(user_id)
    uri = _gcs_setup_uri(bucket, user_id, slug)

    saved_spec = copy.deepcopy(full)
    saved_spec["name"] = slug
    saved_spec["profile"] = slug

    def _build(existing_doc: dict[str, Any] | None) -> dict[str, Any]:
        existing = existing_doc or {}
        now = _now()
        history: list[dict[str, Any]] = list(existing.get("history") or [])
        prev_last = existing.get("last_run") or {}

        resolved_run_id = str(
            run_id
            or prev_last.get("run_id")
            or existing.get("last_run_id")
            or ""
        )
        resolved_data_end = str(
            data_end
            or prev_last.get("data_end")
            or existing.get("last_data_end")
            or ""
        )
        resolved_forecast_uri = str(
            forecast_uri
            or prev_last.get("forecast_uri")
            or existing.get("last_forecast_uri")
            or ""
        )
        if run_id or data_end or forecast_uri:
            entry = {
                "run_id": resolved_run_id,
                "ran_at": now,
                "data_end": resolved_data_end,
                "forecast_uri": resolved_forecast_uri,
            }
            if (
                history
                and history[-1].get("run_id") == entry["run_id"]
                and history[-1].get("data_end") == entry["data_end"]
            ):
                history[-1] = entry
            else:
                history.append(entry)
            history = history[-MAX_HISTORY:]
            last_run = entry
        else:
            last_run = prev_last

        return {
            "schema_version": SCHEMA_VERSION,
            "name": slug,
            "user_id": uid,
            "title": full.get("title") or slug,
            "created_at": existing.get("created_at") or now,
            "updated_at": now,
            "target": full["columns"]["target"],
            "frequency": full["aggregation"]["frequency"],
            "horizon": int(full["horizon"]),
            "source_summary": source_summary(full),
            "data_source": copy.deepcopy(full["data_source"]),
            "spec": saved_spec,
            "last_run_id": resolved_run_id,
            "last_data_end": resolved_data_end,
            "last_forecast_uri": resolved_forecast_uri,
            "last_run": last_run,
            "history": history,
        }

    doc = snapshot_lib.update_json(uri, _build, default=str)
    return _to_metadata(doc)


def list_setups(bucket: str, user_id: str = "default") -> list[dict[str, Any]]:
    """List saved setups for `user_id` sorted by name."""
    prefix_uri = _gcs_user_prefix(bucket, user_id)
    found: dict[str, dict[str, Any]] = {}
    for uri in snapshot_lib.list_json_uris(prefix_uri):
        try:
            doc = snapshot_lib.read_json_or_none(uri)
        except ValueError as exc:
            logger.warning("Skipping corrupt setup %s: %s", uri, exc)
            continue
        if isinstance(doc, dict) and doc.get("name"):
            found[str(doc["name"])] = _to_metadata(doc)
        elif doc is not None:
            logger.warning(
                "Skipping invalid setup %s (expected JSON object with name)",
                uri,
            )
    return [found[k] for k in sorted(found)]


def build_spec(
    setup: dict,
    defaults: dict | None = None,
    *,
    overrides: dict | None = None,
) -> dict:
    """Build a complete spec from a saved setup with optional overrides."""
    base = copy.deepcopy(setup.get("spec") or {})
    if setup.get("data_source"):
        base["data_source"] = copy.deepcopy(setup["data_source"])
    base["name"] = setup["name"]
    base["profile"] = setup["name"]
    merged = spec_lib.deep_merge(base, overrides) if overrides else base
    return spec_lib.checked(merged, defaults=defaults)
