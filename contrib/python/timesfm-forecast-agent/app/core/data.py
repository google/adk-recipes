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

"""Data access: raw rows -> long aggregated frame -> complete panel.

Source-agnostic data preparation helpers. BigQuery is the only runtime data
source (see ``bigquery.py`` for the SQL loader). ``aggregate_frame()`` and
``load_long_from_frame()`` compute the same long frame with pandas from rows
held in a DataFrame and are used by unit tests as the reference the SQL is
checked against.

Long frame (output of every loader), one row per series and period:
  series_id   str, the series ID columns joined with " | " ("total" when
              there are no ID columns)
  ds          period start (weekly = Monday, monthly = 1st of month,
              daily = the day)
  y           aggregated target (SUM or AVG); NaN only on FUTURE rows (after
              the last period that has target values) that carry
              known-in-advance covariates for the horizon
  <covariate> under its spec name (numeric -> AVG, categorical -> most
              frequent value)
  _n_rows, _n_target, _n_dup, _n_neg, _n_series_total, _n_neg_dropped,
  _source_last_day
              helper counts for the quality check (raw rows, rows with a
              target value, identical duplicate rows, rows with a negative
              target, number of series before top-N, and, when
              aggregation.drop_negative_rows is true, the negative rows
              removed from that series before aggregating: one per-series
              value repeated on each of its rows), and the last period with
              target values in the whole source, before top-N, as days since
              1970-01-01. to_panel() drops them.

aggregation.drop_negative_rows: rows whose target is negative are removed
before aggregating (null targets are kept). The other counts, the totals,
top-N, covariates, the panel and the fingerprint all come from the remaining
rows. BigQuery applies it as a predicate in the SQL.

BigQuery and pandas follow the same rules, so the same rows give the same
long frame either way.
"""

from __future__ import annotations

import re

import numpy as np
import pandas as pd

from . import spec as spec_lib

PANDAS_FREQ = spec_lib.PANDAS_FREQ
SERIES_SEP = " | "
TOTAL_SERIES = "total"
HELPER_COLUMNS = [
    "_n_rows",
    "_n_target",
    "_n_dup",
    "_n_neg",
    "_n_series_total",
    "_n_neg_dropped",
    "_source_last_day",
]
EPOCH = pd.Timestamp("1970-01-01")
# A whole number stored as text with a trailing ".0" ("1011200.0") is the same
# ID as "1011200"; some sources mix both forms, which splits one series in two.
FLOAT_INT_ID_RE = r"^(-?\d+)\.0+$"
RESERVED_NAMES = {
    "series_id",
    "ds",
    "y",
    "_target",
    "_y_sum",
    "_row_key",
} | set(HELPER_COLUMNS)
IDENT_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]{0,299}$")
DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")

# Incomplete last period rule: the last observed period is dropped when it has
# fewer than INCOMPLETE_RATIO x the median of the previous INCOMPLETE_LOOKBACK
# periods in (a) raw rows with a target value (any aggregation) or (b) total
# target volume (sum aggregation only).
INCOMPLETE_LOOKBACK = 8
INCOMPLETE_RATIO = 0.5


class DataError(RuntimeError):
    """Plain-language problem with the data source (shown to the user as is)."""

    def __init__(
        self,
        message: str,
        reframe: list | None = None,
        reason: str = "data_error",
    ):
        super().__init__(message)
        self.reframe = reframe or []
        self.reason = reason


# ---------------------------------------------------------------------------
# Spec helpers
# ---------------------------------------------------------------------------


def cols(spec: dict) -> dict:
    c = spec["columns"]
    covs = [
        {
            "name": x["name"],
            "type": x.get("type") or "numeric",
            "known_in_advance": x.get("known_in_advance"),
        }
        for x in c.get("covariates") or []
    ]
    return {
        "ids": list(c.get("series_ids") or []),
        "date": c["date"],
        "target": c["target"],
        "covs": covs,
    }


def _check_reserved(spec: dict) -> None:
    for cov in cols(spec)["covs"]:
        if cov["name"] in RESERVED_NAMES:
            raise DataError(
                f"The column name '{cov['name']}' is reserved by this tool. Rename that column "
                "in the source (or drop it from the extra columns) and try again."
            )


def start_date(spec: dict) -> str | None:
    sd = spec["data_source"].get("start_date")
    if sd in (None, ""):
        return None
    if hasattr(sd, "isoformat"):  # YAML may load 2022-01-31 as a date object
        sd = sd.isoformat()[:10]
    sd = str(sd).strip()
    if not DATE_RE.match(sd):
        raise DataError(
            "data_source.start_date must be a date like 2022-01-31."
        )
    try:
        pd.Timestamp(sd)
    except ValueError as e:
        raise DataError(
            f"data_source.start_date {sd} is not a real date."
        ) from e
    return sd


def validate_columns(spec: dict, available: dict, strict: bool = True) -> dict:
    """Check every spec column exists (case-insensitive) and, when strict
    (BigQuery), is a plain identifier.

    Exact-case matches win. Returns {spec name: actual column name}.
    strict=False is used for DataFrame headers (spaces allowed; names are
    never put into SQL there).
    """
    _check_reserved(spec)
    c = cols(spec)
    lower = {k.lower(): k for k in available}
    wanted = (
        c["ids"] + [c["date"], c["target"]] + [x["name"] for x in c["covs"]]
    )
    bad, missing, mapping = [], [], {}
    for name in wanted:
        if not isinstance(name, str) or (strict and not IDENT_RE.match(name)):
            bad.append(str(name))
            continue
        actual = name if name in available else lower.get(name.lower())
        if actual is None:
            missing.append(name)
        elif strict and not IDENT_RE.match(actual):
            bad.append(actual)
        else:
            mapping[name] = actual
    if bad:
        raise DataError(
            "These column names contain characters this tool does not accept (letters, digits "
            f"and _ only): {', '.join(bad)}."
        )
    if missing:
        shown = ", ".join(sorted(available)[:40])
        raise DataError(
            f"These columns are not in the data: {', '.join(missing)}. Columns available: {shown}."
        )
    return mapping


# ---------------------------------------------------------------------------
# Rows held in a DataFrame (pandas)
# ---------------------------------------------------------------------------


def _to_number(s: pd.Series) -> pd.Series:
    if pd.api.types.is_bool_dtype(s) or pd.api.types.is_numeric_dtype(s):
        return s.astype(float)
    cleaned = s.astype("string").str.replace(r"[,$\s]", "", regex=True)
    return pd.to_numeric(cleaned, errors="coerce").astype(float)


def _id_to_str(s: pd.Series) -> pd.Series:
    if pd.api.types.is_float_dtype(s) and np.all(
        np.mod(s.dropna().to_numpy(), 1) == 0
    ):
        s = s.astype("Int64")
    return (
        s.astype(str)
        .str.strip()
        .str.replace(FLOAT_INT_ID_RE, r"\1", regex=True)
    )


def period_start(dates: pd.Series, freq: str) -> pd.Series:
    d = pd.to_datetime(dates).dt.normalize()
    if freq == "W":
        # day_of_week matches Monday=0..Sunday=6 without deprecated dt.weekday.
        d = d - pd.to_timedelta(d.dt.day_of_week, unit="D")
    elif freq == "M":
        d = d - pd.to_timedelta(d.dt.day - 1, unit="D")
    return d.astype("datetime64[ns]")


def _parse_dates(s: pd.Series) -> pd.Series:
    out = pd.to_datetime(s, errors="coerce")
    if getattr(out.dt, "tz", None) is not None:
        out = out.dt.tz_localize(None)
    return out.astype("datetime64[ns]")


def _mode(values: pd.Series):
    v = values.dropna().astype(str)
    if v.empty:
        return np.nan
    counts = v.value_counts()
    return sorted(counts[counts == counts.max()].index)[0]


def aggregate_frame(raw: pd.DataFrame, spec: dict) -> pd.DataFrame:
    """Pandas twin of build_sql(): raw rows -> long frame (same columns, same
    rules)."""
    _check_reserved(spec)
    raw = raw.rename(columns=lambda x: str(x).strip())
    mapping = validate_columns(
        spec, dict.fromkeys(raw.columns, "ANY"), strict=False
    )
    c = cols(spec)
    freq = spec["aggregation"]["frequency"]
    agg = spec["aggregation"]["agg"]
    top_n = spec_lib.top_n_limit(spec)  # None = all series
    ids = [mapping[x] for x in c["ids"]]
    date_col, target_col = mapping[c["date"]], mapping[c["target"]]
    key_cols = list(
        dict.fromkeys(
            ids
            + [date_col, target_col]
            + [mapping[x["name"]] for x in c["covs"]]
        )
    )
    df = raw[key_cols].copy()
    for i in ids:
        df = df[df[i].notna() & (df[i].astype(str).str.strip() != "")]
    df["_date"] = _parse_dates(df[date_col])
    df = df[df["_date"].notna()]
    sd = start_date(spec)
    if sd:
        df = df[df["_date"] >= pd.Timestamp(sd)]
    df["_dup"] = df.duplicated(subset=key_cols, keep="first").astype(int)
    if ids:
        sid = _id_to_str(df[ids[0]])
        for i in ids[1:]:
            sid = sid + SERIES_SEP + _id_to_str(df[i])
    else:
        sid = pd.Series(TOTAL_SERIES, index=df.index)
    out = pd.DataFrame(
        {
            "series_id": sid.astype(str),
            "ds": period_start(df["_date"], freq),
            "_target": _to_number(df[target_col]),
            "_dup": df["_dup"],
        },
        index=df.index,
    )
    for cov in c["covs"]:
        src = df[mapping[cov["name"]]]
        if cov["type"] == "categorical":
            out[cov["name"]] = src.astype(object).where(
                src.isna(), src.astype(str)
            )
        else:
            out[cov["name"]] = _to_number(src)
    out["_neg"] = (out["_target"] < 0).astype(int)
    dropped = None
    # count per series, then remove (null targets are kept)
    if spec_lib.drop_negative_rows(spec):
        dropped = out.groupby("series_id")["_neg"].sum()
        out = out[out["_neg"] == 0]
    g = out.groupby(["series_id", "ds"], sort=True)
    res = pd.DataFrame(
        {
            "y": g["_target"].sum(min_count=1)
            if agg == "sum"
            else g["_target"].mean(),
            "_y_sum": g["_target"].sum(min_count=1),
        }
    )
    for cov in c["covs"]:
        if cov["type"] == "categorical":
            res[cov["name"]] = g[cov["name"]].agg(_mode)
        else:
            res[cov["name"]] = g[cov["name"]].mean()
    res["_n_rows"] = g.size()
    res["_n_target"] = g["_target"].count()
    res["_n_dup"] = g["_dup"].sum()
    res["_n_neg"] = g["_neg"].sum()
    res = res.reset_index()
    obs = res[res["y"].notna()]
    if obs.empty:
        res["_n_series_total"] = 0
        return finish_long(res.iloc[0:0].drop(columns=["_y_sum"]), spec)
    last_ds = obs["ds"].max()
    res = res[res["y"].notna() | (res["ds"] > last_ds)]
    totals = obs.groupby("series_id")["_y_sum"].sum().reset_index()
    # Last year's volume ranks first, so series that stopped long ago
    # (renamed or discontinued) do not crowd out the ones still active.
    recent = (
        obs[obs["ds"] > last_ds - pd.DateOffset(years=1)]
        .groupby("series_id")["_y_sum"]
        .sum()
    )
    totals["_recent"] = totals["series_id"].map(recent).fillna(0.0)
    totals = totals.sort_values(
        ["_recent", "_y_sum", "series_id"],
        ascending=[False, False, True],
        kind="mergesort",
    )
    keep = set(
        totals["series_id"]
        if top_n is None
        else totals["series_id"].head(top_n)
    )
    res = res[res["series_id"].isin(keep)].copy()
    res["_n_series_total"] = len(totals)
    res["_source_last_day"] = (last_ds - EPOCH).days
    if dropped is not None:
        res["_n_neg_dropped"] = (
            res["series_id"].map(dropped).fillna(0).astype(int)
        )
    return finish_long(res.drop(columns=["_y_sum"]), spec)


def finish_long(df: pd.DataFrame, spec: dict) -> pd.DataFrame:
    """Common column order / dtypes / sort for BigQuery and pandas results."""
    c = cols(spec)
    df = df.copy()
    df["series_id"] = df["series_id"].astype(str)
    try:
        df["ds"] = pd.to_datetime(df["ds"])
    except (TypeError, ValueError):
        df["ds"] = pd.to_datetime(df["ds"].astype(str))
    df["ds"] = df["ds"].astype("datetime64[ns]")
    df["y"] = pd.to_numeric(df["y"], errors="coerce").astype(float)
    for cov in c["covs"]:
        if cov["name"] not in df.columns:
            df[cov["name"]] = np.nan
        if cov["type"] == "numeric":
            df[cov["name"]] = pd.to_numeric(
                df[cov["name"]], errors="coerce"
            ).astype(float)
        else:
            s = df[cov["name"]].astype(object)
            df[cov["name"]] = s.where(s.isna(), s.astype(str)).astype(object)
    for h in HELPER_COLUMNS:
        if h not in df.columns:
            df[h] = 0
        df[h] = pd.to_numeric(df[h], errors="coerce").fillna(0).astype(int)
    col_names = (
        ["series_id", "ds", "y"]
        + [x["name"] for x in c["covs"]]
        + HELPER_COLUMNS
    )
    return (
        df[col_names]
        .sort_values(["series_id", "ds"], kind="mergesort")
        .reset_index(drop=True)
    )


def load_stats(
    long_df: pd.DataFrame, spec: dict, n_raw_rows: int | None
) -> dict:
    """Raw-data statistics (before period completion) used by the quality
    check."""
    n = len(long_df)
    dropped = 0
    # one per-series value on every row of that series
    if n and "_n_neg_dropped" in long_df.columns:
        dropped = int(
            long_df.groupby("series_id")["_n_neg_dropped"].max().sum()
        )
    last_day = int(long_df["_source_last_day"].max()) if n else 0
    return {
        "source": spec["data_source"]["type"],
        "n_raw_rows": None if n_raw_rows is None else int(n_raw_rows),
        "n_rows_used": int(long_df["_n_rows"].sum()) if n else 0,
        "n_target_rows": int(long_df["_n_target"].sum()) if n else 0,
        "n_duplicate_rows": int(long_df["_n_dup"].sum()) if n else 0,
        # negative rows found; with aggregation.drop_negative_rows they were
        # all removed before aggregating
        "n_negative_rows": (int(long_df["_n_neg"].sum()) if n else 0) + dropped,
        "n_negative_rows_dropped": dropped,
        "n_series_total": int(long_df["_n_series_total"].max()) if n else 0,
        "n_series_selected": int(long_df["series_id"].nunique()) if n else 0,
        "top_n_series": int(spec["aggregation"]["top_n_series"]),
        # last period with target values in the whole source (before top-N)
        "source_last_ds": str((EPOCH + pd.Timedelta(days=last_day)).date())
        if last_day > 0
        else None,
    }


def load_long_from_frame(
    raw: pd.DataFrame, spec: dict
) -> tuple[pd.DataFrame, dict]:
    """Long frame and raw-data statistics from raw rows held in a DataFrame."""
    long_df = aggregate_frame(raw, spec)
    return long_df, load_stats(long_df, spec, n_raw_rows=len(raw))


# ---------------------------------------------------------------------------
# Panel
# ---------------------------------------------------------------------------


def _empty_panel(spec: dict) -> pd.DataFrame:
    col_names = ["series_id", "ds", "y"] + [
        x["name"] for x in cols(spec)["covs"]
    ]
    return pd.DataFrame(
        {k: pd.Series(dtype="float64") for k in col_names}
    ).astype({"series_id": str, "ds": "datetime64[ns]"})


def incomplete_last_period(
    long_df: pd.DataFrame, spec: dict, freq_alias: str
) -> dict | None:
    """Apply the incomplete-last-period rule. Returns details when the last
    period should be dropped."""
    obs = long_df[long_df["y"].notna()]
    if obs.empty:
        return None
    rows_col = "_n_target" if "_n_target" in obs.columns else None
    per = obs.groupby("ds").agg(
        vol=("y", "sum"), rows=(rows_col, "sum") if rows_col else ("y", "size")
    )
    full = pd.date_range(per.index.min(), per.index.max(), freq=freq_alias)
    per = per.reindex(full).fillna(0.0)
    if len(per) < INCOMPLETE_LOOKBACK + 1:
        return None
    last = per.iloc[-1]
    prev = per.iloc[-(INCOMPLETE_LOOKBACK + 1) : -1]
    med_rows, med_vol = (
        float(prev["rows"].median()),
        float(prev["vol"].median()),
    )
    rows_ratio = float(last["rows"]) / med_rows if med_rows > 0 else 1.0
    vol_ratio = float(last["vol"]) / med_vol if med_vol > 0 else 1.0
    by_rows = rows_ratio < INCOMPLETE_RATIO
    by_vol = (
        spec["aggregation"]["agg"] == "sum" and vol_ratio < INCOMPLETE_RATIO
    )
    if not (by_rows or by_vol):
        return None
    return {
        "ds": str(pd.Timestamp(per.index[-1]).date()),
        "rows_ratio": round(rows_ratio, 4),
        "volume_ratio": round(vol_ratio, 4),
        "rule": f"< {INCOMPLETE_RATIO:g} x median of previous "
        f"{INCOMPLETE_LOOKBACK} periods ("
        + ("rows" if by_rows else "volume")
        + ")",
    }


def to_panel(
    long_df: pd.DataFrame, spec: dict, stats: dict | None = None
) -> pd.DataFrame:
    """Long frame -> complete panel with future rows (snapshot layout).

    Fills `stats` when given.

    * every series gets the same grid: from the first observed period of any
      series to the last observed period overall; missing periods: y = 0 for
      sum aggregation, NaN for mean aggregation;
    * the last observed period is dropped when it looks incomplete
      (incomplete_last_period); its rows then count as future rows (their
      known-in-advance covariates are kept);
    * exactly `horizon` future rows per series after the last observed
      period, y = NaN, known-in-advance covariates from the source rows for
      those periods (NaN when absent), past-only covariates NaN.

    stats gets: n_series, n_observed_periods, first_ds, last_observed_ds,
    future_ds, series_start ({id: first own period}), series_end ({id: last
    period with a target value}), series_history ({id: {periods, missing}}
    counted from the series' own first period), grid_cells / missing_cells
    (inside each series' own range), leading_cells (periods before a series
    started, filled like gaps), dropped_incomplete_period.
    """
    stats = stats if stats is not None else {}
    c = cols(spec)
    covs = [x["name"] for x in c["covs"]]
    known = [x["name"] for x in c["covs"] if x["known_in_advance"] is True]
    freq = PANDAS_FREQ[spec["aggregation"]["frequency"]]
    horizon = int(spec["horizon"])
    agg = spec["aggregation"]["agg"]
    df = long_df.copy()
    df["series_id"] = df["series_id"].astype(str)
    df["ds"] = pd.to_datetime(df["ds"]).astype("datetime64[ns]")
    for cov in covs:
        if cov not in df.columns:
            df[cov] = np.nan
    dropped = incomplete_last_period(df, spec, freq)
    if dropped:
        df.loc[df["ds"] == pd.Timestamp(dropped["ds"]), "y"] = np.nan
    obs = df[df["y"].notna()]
    stats["dropped_incomplete_period"] = dropped
    if obs.empty:
        stats.update(
            {
                "n_series": 0,
                "n_observed_periods": 0,
                "grid_cells": 0,
                "missing_cells": 0,
                "leading_cells": 0,
                "first_ds": None,
                "last_observed_ds": None,
                "future_ds": [],
                "series_history": {},
                "series_start": {},
                "series_end": {},
            }
        )
        return _empty_panel(spec)
    first, last = obs["ds"].min(), obs["ds"].max()
    rng = pd.date_range(first, last, freq=freq)
    first_by_series = obs.groupby("series_id")["ds"].min().sort_index()
    sids = list(first_by_series.index)
    grid = pd.DataFrame(
        {
            "series_id": np.repeat(sids, len(rng)),
            "ds": np.tile(rng.to_numpy(), len(sids)),
        }
    )
    past = grid.merge(
        obs[["series_id", "ds", "y", *covs]], on=["series_id", "ds"], how="left"
    )
    own = past["ds"] >= past["series_id"].map(first_by_series)
    missing_mask = past["y"].isna() & own
    missing_by_series = past[missing_mask].groupby("series_id").size().to_dict()
    history = {
        sid: len(pd.date_range(f, last, freq=freq))
        for sid, f in first_by_series.items()
    }
    if agg == "sum":
        past["y"] = past["y"].fillna(0.0)
    future_ds = pd.date_range(last, periods=horizon + 1, freq=freq)[1:]
    fut = pd.DataFrame(
        {
            "series_id": np.repeat(sids, len(future_ds)),
            "ds": np.tile(future_ds.to_numpy(), len(sids)),
        }
    )
    src_future = df[(df["ds"] > last) & df["ds"].isin(future_ds)][
        ["series_id", "ds", *known]
    ]
    src_future = src_future.drop_duplicates(["series_id", "ds"], keep="first")
    fut = fut.merge(src_future, on=["series_id", "ds"], how="left")
    fut["y"] = np.nan
    for cov in covs:
        if cov not in known:
            fut[cov] = np.nan
    panel = pd.concat(
        [past, fut[["series_id", "ds", "y", *covs]]], ignore_index=True
    )
    cat = {x["name"] for x in c["covs"] if x["type"] == "categorical"}
    for cov in covs:
        if cov in cat:
            s = panel[cov].astype(object)
            panel[cov] = s.where(s.notna(), None).astype(object)
        else:
            panel[cov] = pd.to_numeric(panel[cov], errors="coerce").astype(
                float
            )
    panel["series_id"] = panel["series_id"].astype(str)
    panel["ds"] = panel["ds"].astype("datetime64[ns]")
    panel["y"] = panel["y"].astype(float)
    panel = panel.sort_values(
        ["series_id", "ds"], kind="mergesort"
    ).reset_index(drop=True)
    stats.update(
        {
            "n_series": len(sids),
            "n_observed_periods": len(rng),
            "first_ds": str(first.date()),
            "last_observed_ds": str(last.date()),
            "future_ds": [str(d.date()) for d in future_ds],
            "grid_cells": int(own.sum()),
            "missing_cells": int(missing_mask.sum()),
            "leading_cells": int((~own).sum()),
            "series_start": {
                sid: str(f.date()) for sid, f in first_by_series.items()
            },
            "series_end": {
                sid: str(d.date())
                for sid, d in obs.groupby("series_id")["ds"].max().items()
            },
            "series_history": {
                sid: {
                    "periods": n,
                    "missing": int(missing_by_series.get(sid, 0)),
                }
                for sid, n in history.items()
            },
        }
    )
    return panel
