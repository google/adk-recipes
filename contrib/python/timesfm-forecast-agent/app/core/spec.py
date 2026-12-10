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

"""Forecast spec: schema, defaults, validation, normalisation and run IDs.

The spec lives in session state and in GCS as JSON, BigQuery is the sole data
source, and caller-supplied defaults are passed explicitly to
``with_defaults()``. The same normalised spec on the same data fingerprint
produces the same deterministic run ID.
"""

from __future__ import annotations

import copy
import datetime
import hashlib
import json
import math
import numbers
import re
from typing import Any

SCHEMA_VERSION = 1
SOURCE_TYPES = ("bigquery",)
FREQUENCIES = {
    "W": ("W-MON", 52, "w"),
    "D": ("D", 7, "d"),
    "M": ("MS", 12, "m"),
}
PANDAS_FREQ = {k: v[0] for k, v in FREQUENCIES.items()}
SAME_PERIOD = {
    "W": "same week last year",
    "D": "same weekday last week",
    "M": "same month last year",
}
_TABLE_PATTERN = (
    r"(?:[A-Za-z0-9](?:[A-Za-z0-9.\-]*[A-Za-z0-9])?:)?"
    r"[A-Za-z0-9_\-]+\.[A-Za-z0-9_]+\.[A-Za-z0-9_\-$]+"
)
TABLE_RE = re.compile(_TABLE_PATTERN)
TABLE_SEARCH_RE = re.compile(
    rf"(?<![A-Za-z0-9_.\-:@/])({_TABLE_PATTERN})(?![A-Za-z0-9_\-$/]|\.[A-Za-z0-9_])"
)
BUCKET_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,221}$")
RUN_ID_RE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
SEGMENT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
METRICS = ("asym_wmape", "wmape")
AGGS = ("sum", "mean")
COVARIATE_TYPES = ("numeric", "categorical")
XREG_MODES = ("xreg + timesfm", "timesfm + xreg")  # TimesFM 2.5 only
TIMESFM_VERSIONS = ("2.5", "3.0")
DEFAULT_TIMESFM_VERSION = "2.5"
MAX_CONTEXT = {"2.5": 16384, "3.0": 15360}
CHECKPOINTS = {
    "2.5": "google/timesfm-2.5-200m-pytorch",
    "3.0": "google/timesfm-3.0-pytorch",
}
LICENCES = {"2.5": "Apache-2.0", "3.0": "timesfm-non-commercial-license-v1.0"}
DEFAULT_TOP_N = 20
ARIMA_KEYS = ("arima_baseline", "arima_time_budget_s", "arima_max_history")

# GCS layout: gs://<bucket>/<PREFIX>/{snapshots,runs,setups}/...
PREFIX = "timesfm-agent"

DEFAULTS = {
    "schema_version": SCHEMA_VERSION,
    "name": "",
    "title": "",
    "data_source": {
        "type": "bigquery",
        "table": None,
        "max_gb": 20,
        "start_date": None,
    },
    "columns": {"series_ids": [], "date": "", "target": "", "covariates": []},
    # drop_negative_rows: rows whose target is negative (returns) are removed
    # before aggregating.
    "aggregation": {
        "frequency": "W",
        "agg": "sum",
        "top_n_series": DEFAULT_TOP_N,
        "drop_negative_rows": False,
    },
    "horizon": 4,
    "business": {"under_penalty": 1.0},
    "evaluation": {
        "metric": "asym_wmape",
        "point_quantile": None,  # null = auto from under_penalty
        "n_cutoffs": 6,
        "cutoff_step": None,  # null = horizon
        "final_test_periods": None,  # null = 13 if weekly, else 3 x horizon
        "season_length": None,  # null = 52 / 7 / 12
        "moving_average_window": 8,
        "allow_negative": False,
        "seed": 42,
        "arima_baseline": True,  # ARIMA as a third baseline
        "arima_time_budget_s": 120,  # one budget for all ARIMA fits of a run
        "arima_max_history": 260,  # periods of history before each cutoff
    },
    "timesfm": {
        "version": DEFAULT_TIMESFM_VERSION,
        "max_context": 512,
        # 2.5: XReg for known-in-advance; 3.0: past_future_covariates
        "use_covariates": True,
        # 3.0 only: past_only_covariates (2.5 ignores past-only columns)
        "use_past_only_covariates": True,
        "xreg_mode": "xreg + timesfm",  # 2.5 only
        "batch_size": 64,
    },
    # The saved setup this run started from; not part of the run ID.
    "profile": None,
}

# Fields that do not change the numbers a run produces; excluded from the
# run-ID hash.
NON_RESULT_FIELDS = [
    ("title",),
    ("outputs",),
    ("data_source", "max_gb"),
    ("timesfm", "batch_size"),
    ("timesfm", "compute"),
    ("profile",),
]

# Keys of `defaults` accepted by with_defaults(), with their built-in values.
CALLER_DEFAULTS = {
    "timesfm_version": DEFAULT_TIMESFM_VERSION,
    "max_gb": 20,
    "arima_baseline": True,
    "arima_time_budget_s": 120,
}


class SpecError(ValueError):
    pass


def _strict_int(value: Any) -> int:
    """Whole number (rejecting None, bool, non-finite floats, and fractional values)."""
    if value is None or isinstance(value, bool):
        raise TypeError("a whole number is required")
    if isinstance(value, numbers.Integral):
        return int(value)
    if isinstance(value, numbers.Real):
        f = float(value)
        if not math.isfinite(f) or not f.is_integer():
            raise ValueError("expected a finite whole number")
        return int(f)
    if isinstance(value, str):
        s = value.strip()
        if not s:
            raise ValueError("expected a whole number")
        try:
            return int(s)
        except ValueError:
            f = float(s)
            if not math.isfinite(f) or not f.is_integer():
                raise ValueError("expected a finite whole number") from None
            return int(f)
    raise TypeError("a whole number is required")


def _finite_float(value: Any) -> float:
    """Finite float (rejecting None, bool, NaN, and +-Inf)."""
    if value is None or isinstance(value, bool):
        raise TypeError("a finite number is required")
    f = float(value)
    if not math.isfinite(f):
        raise ValueError("expected a finite number")
    return f


def default_final_test_periods(freq: str, horizon: int) -> int:
    """Spec default: 13 if weekly, else 3 x horizon; never below the horizon."""
    h = int(horizon)
    return max(13 if freq == "W" else 3 * h, h)


def normalise_version(version: Any) -> str:
    """Canonical TimesFM version ('2.5' or '3.0'), or ValueError."""
    v = str(version or DEFAULT_TIMESFM_VERSION).strip()
    if v in ("3", "3.0", "3.0.0"):
        return "3.0"
    if v in ("2", "2.5", "2p5", "2.5.0"):
        return "2.5"
    raise ValueError(f"TimesFM version must be 2.5 or 3.0 (got {version!r}).")


def split_table_id(table: str) -> tuple[str, str, str]:
    """Split a validated `project.dataset.table` ID into `(project, dataset, table)`.

    Supports hyphens and `$` partition decorators in table names and
    domain-scoped project IDs such as `google.com:my-proj.dataset.table`.
    """
    cleaned = str(table or "").strip().strip("`")
    if not TABLE_RE.fullmatch(cleaned):
        raise ValueError("BigQuery table must look like project.dataset.table.")
    project, dataset, table_name = cleaned.rsplit(".", 2)
    return project, dataset, table_name


def normalize_bucket(bucket: str | None) -> str:
    """Canonical bucket name (strips whitespace, one `gs://`/`local://` prefix, trailing `/`)."""
    raw = str(bucket or "").strip()
    for prefix in ("gs://", "local://"):
        if raw.startswith(prefix):
            raw = raw[len(prefix) :]
            break
    cleaned = raw.rstrip("/")
    if not cleaned or ".." in cleaned or not BUCKET_RE.fullmatch(cleaned):
        raise ValueError(f"Invalid storage bucket: {bucket!r}")
    return cleaned


def validate_run_id(run_id_value: str) -> str:
    """Ensure `run_id_value` is a safe slug with no path separators or traversal."""
    rid = str(run_id_value or "")
    if not RUN_ID_RE.fullmatch(rid):
        raise ValueError(f"Invalid run_id: {run_id_value!r}")
    return rid


def deep_merge(base: dict, override: dict) -> dict:
    out = copy.deepcopy(base)
    for k, v in (override or {}).items():
        if isinstance(v, dict) and isinstance(out.get(k), dict):
            out[k] = deep_merge(out[k], v)
        else:
            out[k] = copy.deepcopy(v)
    return out


def slugify(text: str, max_len: int = 40) -> str:
    s = re.sub(r"[^a-z0-9]+", "-", str(text).lower()).strip("-")
    return (s[:max_len].rstrip("-")) or "forecast"


def source_short(ds: dict) -> str:
    """A short word for the data source: dataset_table."""
    table = str((ds or {}).get("table") or "").strip().strip("`")
    try:
        _, dataset, tbl = split_table_id(table)
        return f"{dataset}_{tbl}"
    except ValueError:
        parts = table.rsplit(".", 2)
        return "_".join(parts[1:]) if len(parts) > 1 else "bigquery"


def default_name(spec: dict) -> str:
    """From source + target, each word once (e.g. iowa-liquor-sales-sale-dollars)."""
    words = slugify(
        f"{source_short(spec.get('data_source') or {})} "
        f"{(spec.get('columns') or {}).get('target') or ''}",
        200,
    ).split("-")
    return slugify(" ".join(dict.fromkeys(words)))


def with_defaults(spec: dict, defaults: dict | None = None) -> dict:
    """Every field filled.

    `defaults` may override the CALLER_DEFAULTS keys (the deployment's
    TimesFM version, BigQuery cap and ARIMA settings). Values set in `spec`
    always win.
    """
    spec = copy.deepcopy(spec or {})
    cdef = {**CALLER_DEFAULTS, **(defaults or {})}
    base: dict = copy.deepcopy(DEFAULTS)
    base["timesfm"]["version"] = cdef["timesfm_version"]
    base["data_source"]["max_gb"] = cdef["max_gb"]
    base["evaluation"]["arima_baseline"] = cdef["arima_baseline"]
    base["evaluation"]["arima_time_budget_s"] = cdef["arima_time_budget_s"]
    tf_in = spec.get("timesfm")
    if isinstance(tf_in, dict) and tf_in.get("version") is not None:
        try:
            tf_in["version"] = normalise_version(tf_in["version"])
        except ValueError:
            tf_in["version"] = str(tf_in["version"])
    for section in (
        "data_source",
        "columns",
        "timesfm",
        "evaluation",
        "aggregation",
        "business",
    ):
        val = spec.get(section)
        if val is None or not isinstance(val, dict):
            spec.pop(section, None)
        elif section != "columns":
            # Explicit nulls fall back to the defaults.
            spec[section] = {
                k: v
                for k, v in val.items()
                if v is not None or k in ("point_quantile", "start_date")
            }
    full = deep_merge(base, spec)
    freq = str(full["aggregation"].get("frequency") or "W").upper()[:1]
    full["aggregation"]["frequency"] = freq
    raw_h = full.get("horizon")
    try:
        h_int = _strict_int(raw_h)
        full["horizon"] = h_int
    except (TypeError, ValueError, OverflowError):
        h_int = 1
    ev = full["evaluation"]
    if freq in FREQUENCIES and not ev.get("season_length"):
        ev["season_length"] = FREQUENCIES[freq][1]
    if not ev.get("cutoff_step"):
        ev["cutoff_step"] = max(h_int, 1)
    if not ev.get("final_test_periods"):
        ev["final_test_periods"] = default_final_test_periods(
            freq, max(h_int, 1)
        )
    covs = []
    raw_covs = full["columns"].get("covariates")
    if not isinstance(raw_covs, list):
        raw_covs = []
    for c in raw_covs:
        if isinstance(c, str):
            item: dict[str, Any] = {"name": c}
        elif isinstance(c, dict):
            item = c
        else:
            covs.append(
                {
                    "name": None,
                    "known_in_advance": None,
                    "type": "numeric",
                }
            )
            continue
        covs.append(
            {
                "name": item.get("name"),
                "known_in_advance": item.get("known_in_advance"),
                "type": item.get("type") or "numeric",
            }
        )
    full["columns"]["covariates"] = covs
    if isinstance(full["columns"].get("series_ids"), str):
        full["columns"]["series_ids"] = [
            s.strip()
            for s in full["columns"]["series_ids"].split(",")
            if s.strip()
        ]
    full["columns"]["series_ids"] = list(
        full["columns"].get("series_ids") or []
    )
    if not full.get("name"):
        full["name"] = default_name(full)
    full["name"] = slugify(full["name"])
    return full


def validate(spec: dict) -> list[str]:
    """Return plain-language problems. Empty list = valid.

    Expects with_defaults() output.
    """
    p = []
    if spec.get("schema_version") != SCHEMA_VERSION:
        p.append(f"schema_version must be {SCHEMA_VERSION}.")
    ds = spec.get("data_source") or {}
    t = ds.get("type")
    if t not in SOURCE_TYPES:
        p.append("data_source.type must be bigquery.")
    elif t == "bigquery":
        table = str(ds.get("table") or "").strip().strip("`")
        if not TABLE_RE.fullmatch(table):
            p.append("data_source.table must look like project.dataset.table.")
        try:
            if _finite_float(ds.get("max_gb", 20)) <= 0:
                p.append("data_source.max_gb must be positive.")
        except (TypeError, ValueError):
            p.append("data_source.max_gb must be a finite number.")
    if ds.get("start_date") not in (None, ""):
        sd_raw = str(ds.get("start_date")).strip()
        if not re.fullmatch(r"\d{4}-\d{2}-\d{2}", sd_raw):
            p.append("data_source.start_date must be YYYY-MM-DD (or empty).")
        else:
            try:
                datetime.date.fromisoformat(sd_raw)
            except ValueError:
                p.append(
                    f"data_source.start_date '{sd_raw}' is not a valid calendar date."
                )
    cols = spec.get("columns") or {}
    if not cols.get("date"):
        p.append("columns.date is required (which column holds the date).")
    if not cols.get("target"):
        p.append("columns.target is required (what to forecast).")
    ids = cols.get("series_ids") or []
    used = set(ids) | {cols.get("date"), cols.get("target")}
    if cols.get("target") in ids or cols.get("date") in ids:
        p.append(
            "The date and target columns cannot also be series ID columns."
        )
    if cols.get("date") and cols.get("date") == cols.get("target"):
        p.append("The date column and the target column must be different.")
    seen_covs: set[str] = set()
    for c in cols.get("covariates") or []:
        if not isinstance(c, dict) or not c.get("name"):
            p.append("Every covariate needs a name.")
            continue
        cname = str(c["name"])
        if cname in used:
            p.append(
                f"Covariate {cname} is already used as date/target/series ID."
            )
        clow = cname.lower()
        if clow in seen_covs:
            p.append(f"Duplicate covariate name: {cname}.")
        else:
            seen_covs.add(clow)
        if c.get("known_in_advance") not in (True, False):
            p.append(
                f"Covariate {cname}: answer 'known in advance?' with yes or no."
            )
        if c.get("type") not in COVARIATE_TYPES:
            p.append(f"Covariate {cname}: type must be numeric or categorical.")
    agg = spec.get("aggregation") or {}
    if agg.get("frequency") not in FREQUENCIES:
        p.append(
            "aggregation.frequency must be W (weekly), D (daily) or M (monthly)."
        )
    if agg.get("agg") not in AGGS:
        p.append("aggregation.agg must be sum or mean.")
    try:
        if _strict_int(agg.get("top_n_series")) < 0:
            p.append(
                "aggregation.top_n_series must be a whole number: 0 (all "
                "series) or at least 1."
            )
    except (TypeError, ValueError):
        p.append(
            "aggregation.top_n_series must be a whole number: 0 (all "
            "series) or at least 1."
        )
    if not isinstance(agg.get("drop_negative_rows"), bool):
        p.append("aggregation.drop_negative_rows must be true or false.")
    try:
        h = _strict_int(spec.get("horizon"))
        if h < 1 or h > 256:
            p.append("horizon must be between 1 and 256 periods.")
    except (TypeError, ValueError):
        p.append("horizon must be a whole number of periods.")
    try:
        u = _finite_float((spec.get("business") or {}).get("under_penalty"))
        if u <= 0 or u > 100:
            p.append(
                "business.under_penalty must be above 0 and at most 100 "
                "(1 = equal cost)."
            )
    except (TypeError, ValueError):
        p.append("business.under_penalty must be a finite number.")
    ev = spec.get("evaluation") or {}
    if ev.get("metric") not in METRICS:
        p.append("evaluation.metric must be asym_wmape or wmape.")
    pq = ev.get("point_quantile")
    if pq is not None:
        try:
            if not 0.05 <= _finite_float(pq) <= 0.95:
                p.append(
                    "evaluation.point_quantile must be between 0.05 and 0.95 "
                    "(or empty for auto)."
                )
        except (TypeError, ValueError):
            p.append(
                "evaluation.point_quantile must be a number (or empty for auto)."
            )
    for key, lo in (
        ("n_cutoffs", 1),
        ("cutoff_step", 1),
        ("final_test_periods", 1),
        ("season_length", 1),
        ("moving_average_window", 1),
    ):
        try:
            if _strict_int(ev.get(key)) < lo:
                p.append(f"evaluation.{key} must be at least {lo}.")
        except (TypeError, ValueError):
            p.append(f"evaluation.{key} must be a whole number.")
    try:
        if _strict_int(ev.get("final_test_periods")) < _strict_int(
            spec.get("horizon")
        ):
            p.append(
                "evaluation.final_test_periods cannot be shorter than the "
                "horizon."
            )
    except (TypeError, ValueError):
        pass
    if not isinstance(ev.get("allow_negative"), bool):
        p.append("evaluation.allow_negative must be true or false.")
    if not isinstance(ev.get("arima_baseline"), bool):
        p.append("evaluation.arima_baseline must be true or false.")
    try:
        if not 1 <= _finite_float(ev.get("arima_time_budget_s")) <= 3600:
            p.append(
                "evaluation.arima_time_budget_s must be between 1 and 3600 "
                "seconds."
            )
    except (TypeError, ValueError):
        p.append("evaluation.arima_time_budget_s must be a number of seconds.")
    try:
        if _strict_int(ev.get("arima_max_history")) < 24:
            p.append(
                "evaluation.arima_max_history must be at least 24 periods."
            )
    except (TypeError, ValueError):
        p.append("evaluation.arima_max_history must be a whole number.")
    try:
        _strict_int(ev.get("seed"))
    except (TypeError, ValueError):
        p.append("evaluation.seed must be a whole number.")
    tf = spec.get("timesfm") or {}
    version = str(tf.get("version"))
    if version not in TIMESFM_VERSIONS:
        p.append('timesfm.version must be "2.5" (default) or "3.0".')
    try:
        mc = _strict_int(tf.get("max_context"))
        if mc < 32 or mc % 32 or mc > MAX_CONTEXT["2.5"]:
            p.append(
                "timesfm.max_context must be a multiple of 32 between 32 and "
                "16384."
            )
        elif version == "3.0" and mc > MAX_CONTEXT["3.0"]:
            p.append(
                "timesfm.max_context must be at most 15360 for TimesFM 3.0."
            )
    except (TypeError, ValueError):
        p.append("timesfm.max_context must be a whole number.")
    for key in ("use_covariates", "use_past_only_covariates"):
        if not isinstance(tf.get(key), bool):
            p.append(f"timesfm.{key} must be true or false.")
    if tf.get("xreg_mode") not in XREG_MODES:
        p.append(
            "timesfm.xreg_mode must be 'xreg + timesfm' or 'timesfm + xreg'."
        )
    try:
        if _strict_int(tf.get("batch_size")) < 1:
            p.append("timesfm.batch_size must be at least 1.")
    except (TypeError, ValueError):
        p.append("timesfm.batch_size must be a whole number.")
    prof = spec.get("profile")
    if prof is not None and not re.fullmatch(
        r"[a-z0-9][a-z0-9-]{0,39}", str(prof)
    ):
        p.append(
            "profile must be a saved setup name (lowercase letters, digits and "
            "dashes) or empty."
        )
    return p


def checked(spec: dict, defaults: dict | None = None) -> dict:
    """with_defaults() + validate(); raises SpecError listing every problem."""
    full = with_defaults(spec, defaults)
    problems = validate(full)
    if problems:
        raise SpecError("The setup is not valid:\n- " + "\n- ".join(problems))
    return full


def normalised(spec: dict) -> dict:
    """Canonical result-affecting spec (the input to the run ID).

    Defaults filled, non-result fields removed, covariates sorted by name,
    keys sorted.
    """
    full = with_defaults(spec)
    # Drop unknown/legacy top-level keys so removed fields never drift run IDs.
    full = {k: v for k, v in full.items() if k in DEFAULTS}
    # Two keys of the data source that was removed (files), kept as null in
    # the hashed form: without them the run ID and the snapshot key of every
    # BigQuery setup would change.
    if isinstance(full.get("data_source"), dict):
        full["data_source"].setdefault("artifact", None)
        full["data_source"].setdefault("path", None)
    for path in NON_RESULT_FIELDS:
        node = full
        for k in path[:-1]:
            node = node.get(k, {})
        if isinstance(node, dict):
            node.pop(path[-1], None)
    full["columns"]["covariates"] = sorted(
        full["columns"]["covariates"], key=lambda c: c["name"] or ""
    )
    if full["aggregation"].get("drop_negative_rows") is False:
        # Left out when off, so run IDs of specs written before this key
        # existed do not change.
        full["aggregation"].pop("drop_negative_rows")
    if full["evaluation"].get("arima_baseline") is False:
        # Left out when ARIMA is off, so run IDs of specs written before ARIMA
        # existed do not change.
        for k in ARIMA_KEYS:
            full["evaluation"].pop(k, None)
    return json.loads(json.dumps(full, sort_keys=True, default=str))


def known_covariates(spec: dict) -> list[str]:
    return [
        c["name"]
        for c in spec["columns"]["covariates"]
        if c.get("known_in_advance") is True
    ]


def past_only_covariates(spec: dict) -> list[str]:
    return [
        c["name"]
        for c in spec["columns"]["covariates"]
        if c.get("known_in_advance") is False
    ]


def categorical_covariates(spec: dict) -> list[str]:
    return [
        c["name"]
        for c in spec["columns"]["covariates"]
        if c.get("type") == "categorical"
    ]


def top_n_limit(spec: dict) -> int | None:
    """aggregation.top_n_series as a limit: None when it is 0 (= all series)."""
    n = int((spec.get("aggregation") or {}).get("top_n_series") or 0)
    return n if n > 0 else None


def drop_negative_rows(spec: dict) -> bool:
    """aggregation.drop_negative_rows: remove negative-target rows first."""
    return (spec.get("aggregation") or {}).get("drop_negative_rows") is True


def top_n_text(n) -> str:
    """'all series' for 0, else 'the largest N series'."""
    n = int(n or 0)
    return "all series" if n <= 0 else f"the largest {n} series"


def under_penalty(spec: dict) -> float:
    return float((spec.get("business") or {}).get("under_penalty") or 1.0)


def point_quantile(spec: dict) -> float:
    """The quantile used as the point forecast.

    The override when set, else u/(u+1) when the running-out penalty u != 1,
    else 0.5 (the median).
    """
    pq = (spec.get("evaluation") or {}).get("point_quantile")
    if pq is not None:
        return float(pq)
    u = under_penalty(spec)
    return 0.5 if u == 1 else u / (u + 1.0)


def point_quantile_source(spec: dict) -> str:
    """'override', 'auto' (from under_penalty) or 'median'."""
    if (spec.get("evaluation") or {}).get("point_quantile") is not None:
        return "override"
    return "median" if under_penalty(spec) == 1 else "auto"


def timesfm_version(spec: dict) -> str:
    v = str(
        ((spec or {}).get("timesfm") or {}).get("version")
        or DEFAULT_TIMESFM_VERSION
    )
    return v if v in TIMESFM_VERSIONS else DEFAULT_TIMESFM_VERSION


# ---------------------------------------------------------------------------
# Run IDs and GCS locations
# ---------------------------------------------------------------------------


def run_id(spec: dict, fingerprint: str) -> str:
    """<name slug>-<first 8 hex of sha256(json(normalised spec) + fingerprint)>.

    The same spec on the same data gives the same run ID, so a finished run is
    reused.
    """
    norm = normalised(spec)
    blob = json.dumps(norm, sort_keys=True) + str(fingerprint)
    digest = hashlib.sha256(blob.encode("utf-8")).hexdigest()[:8]
    return f"{slugify(norm['name'])}-{digest}"


def short(run_id_value: str) -> str:
    """The 8-hex part of a run ID."""
    return str(run_id_value).rsplit("-", 1)[-1]


def run_uri(bucket: str, run_id_value: str) -> str:
    clean_bucket = normalize_bucket(bucket)
    clean_run_id = validate_run_id(run_id_value)
    return f"gs://{clean_bucket}/{PREFIX}/runs/{clean_run_id}"


def snapshot_uri(bucket: str, fingerprint: str) -> str:
    clean_bucket = normalize_bucket(bucket)
    fp = str(fingerprint or "")
    if not fp or ".." in fp or not SEGMENT_RE.fullmatch(fp):
        raise ValueError(f"Invalid snapshot fingerprint: {fingerprint!r}")
    return f"gs://{clean_bucket}/{PREFIX}/snapshots/{fp}"
