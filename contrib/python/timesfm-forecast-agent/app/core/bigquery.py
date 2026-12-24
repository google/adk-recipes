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

"""BigQuery source: checked, dry-run-first, capped query -> long frame.

The SQL computes the same long frame that ``data.aggregate_frame()`` computes
with pandas (same columns, same rules; see ``data.py``). Every column name and
type is validated against the table schema before any query, identifiers are
quoted with backticks, the query is always dry-run first and then run with
``maximum_bytes_billed`` and a server-side ``job_timeout_ms``.

Key behaviors:
- Every query job sets a server-side ``job_timeout_ms`` and waits at most
  ``timeout_s`` seconds for its result (default ``QUERY_TIMEOUT_S``).
- ``data_source.start_date`` is passed as the ``DATE`` query parameter
  ``@start_date`` and included in the plan comment on the first SQL line so
  the SQL text still changes with the start date.
- ``bq_client()`` takes the billing project explicitly, and tests pass a fake
  client.
- ``change_marker()`` reports when a table last changed so an unchanged
  snapshot can be reused.
"""

from __future__ import annotations

import datetime
import json
import logging
import math
import re
from typing import Any, TypedDict

import pandas as pd

from . import spec as spec_lib
from .data import (
    IDENT_RE,
    SERIES_SEP,
    TOTAL_SERIES,
    DataError,
    cols,
    finish_long,
    load_stats,
    start_date,
    validate_columns,
)

logger = logging.getLogger(__name__)

TABLE_RE = spec_lib.TABLE_RE
TABLE_SEARCH_RE = spec_lib.TABLE_SEARCH_RE
split_table_id = spec_lib.split_table_id

GB = 1e9
DEFAULT_MAX_GB = 20.0
# Default of the `timeout_s` arguments (seconds): the server-side job timeout
# and the longest wait for a query result.
QUERY_TIMEOUT_S = 300.0

BQ_NUMERIC = {
    "INTEGER",
    "INT64",
    "FLOAT",
    "FLOAT64",
    "NUMERIC",
    "BIGNUMERIC",
    "DECIMAL",
    "BIGDECIMAL",
}
# Column types BigQuery cannot cast to text / group by / compare. Rejected for
# series IDs, the target, and extra columns before any query runs.
BQ_NON_GROUPABLE = {
    "GEOGRAPHY",
    "JSON",
    "RECORD",
    "STRUCT",
    "BYTES",
    "INTERVAL",
    "RANGE",
}
TYPE_WORDS = {
    "GEOGRAPHY": "a map location (GEOGRAPHY)",
    "JSON": "a JSON document",
    "RECORD": "a nested record (STRUCT)",
    "STRUCT": "a nested record (STRUCT)",
    "BYTES": "binary data (BYTES)",
    "INTERVAL": "a time interval (INTERVAL)",
    "RANGE": "a date range (RANGE)",
}


def max_gb(spec: dict) -> float:
    return float(spec["data_source"].get("max_gb") or DEFAULT_MAX_GB)


def bq_client(project: str | None):
    """A BigQuery client billed to `project`, which the caller passes."""
    from google.cloud import bigquery  # pylint: disable=g-import-not-at-top

    return bigquery.Client(project=project or None)


def _bq_job_config(**kw):
    try:
        from google.cloud import bigquery  # pylint: disable=g-import-not-at-top

        return bigquery.QueryJobConfig(**kw)
    except ImportError:  # pragma: no cover - a declared dependency
        return type("QueryJobConfig", (), kw)()


def table_fields(client, table: str) -> dict:
    """{column name: {"type", "mode"}} from client.get_table (metadata only,
    no bytes scanned)."""
    try:
        t = client.get_table(table)
    except Exception as e:  # pylint: disable=broad-except
        logger.warning("BigQuery get_table failed for %s: %s", table, e)
        raise DataError(
            f"Could not open the BigQuery table {table}: {_bq_error_text(e)}."
        ) from e
    return {
        f.name: {
            "type": str(f.field_type).upper(),
            "mode": str(getattr(f, "mode", None) or "NULLABLE").upper(),
        }
        for f in t.schema
    }


def change_marker(client, table: str) -> str | None:
    """When `table` last changed (ISO timestamp), to tell whether an earlier
    result can be reused. None when there is no reliable marker: views,
    materialized views, external tables and any other type that is not
    TABLE. Metadata only, no query."""
    try:
        t = client.get_table(table)
    except Exception as e:  # pylint: disable=broad-except
        logger.warning("BigQuery change_marker failed for %s: %s", table, e)
        raise DataError(
            f"Could not open the BigQuery table {table}: {_bq_error_text(e)}."
        ) from e
    if t.table_type != "TABLE" or t.modified is None:
        return None
    return t.modified.isoformat()


def _norm_fields(schema: dict) -> dict:
    return {
        k: (
            v
            if isinstance(v, dict)
            else {"type": str(v).upper(), "mode": "NULLABLE"}
        )
        for k, v in schema.items()
    }


def check_column_types(
    spec: dict, schema: dict, mapping: dict | None = None
) -> None:
    """Reject GEOGRAPHY / JSON / STRUCT / REPEATED / BYTES / INTERVAL / RANGE
    columns as series ID, target or extra column. Runs before any query
    (metadata only)."""
    fields = _norm_fields(schema)
    m = mapping or {}
    c = cols(spec)
    roles = (
        [(x, "series ID") for x in c["ids"]]
        + [(c["target"], "column to forecast")]
        + [(x["name"], "extra column") for x in c["covs"]]
    )
    problems = []
    for name, role in roles:
        f = fields.get(m.get(name, name))
        if f is None:
            continue
        if f["mode"] == "REPEATED":
            problems.append(
                f"{m.get(name, name)} (used as {role}) holds a list of values per row (REPEATED)"
            )
        elif f["type"] in BQ_NON_GROUPABLE:
            problems.append(
                f"{m.get(name, name)} (used as {role}) is {TYPE_WORDS.get(f['type'], f['type'])}"
            )
    if problems:
        raise DataError(
            "These columns cannot be used for forecasting because BigQuery cannot group or "
            "compare them: "
            + "; ".join(problems)
            + ". Pick a text, number or date column "
            "instead (for example a store number or county instead of a store location).",
            reason="bad_column_type",
        )


def _q(name: str) -> str:
    if not IDENT_RE.match(name):
        raise DataError(f"Invalid column name: {name}")
    return f"`{name}`"


def _date_expr(col: str, bq_type: str) -> str:
    if bq_type == "DATE":
        return _q(col)
    if bq_type in ("DATETIME", "TIMESTAMP"):
        return f"DATE({_q(col)})"
    if bq_type == "STRING":
        return f"SAFE_CAST({_q(col)} AS DATE)"
    raise DataError(
        f"The date column {col} has type {bq_type}; it must be a DATE, DATETIME, TIMESTAMP "
        "or a text column with dates like 2024-01-31.",
        reason="bad_column_type",
    )


def _num_expr(col: str, bq_type: str) -> str:
    if bq_type in BQ_NUMERIC:
        return f"CAST({_q(col)} AS FLOAT64)"
    if bq_type in ("BOOL", "BOOLEAN"):
        return f"CAST({_q(col)} AS INT64)"
    return f"SAFE_CAST({_q(col)} AS FLOAT64)"


def query_plan(spec: dict, mapping: dict | None = None) -> dict:
    """Small JSON-able description of the query (also written as a comment on
    the first SQL line)."""
    c = cols(spec)
    m = mapping or {}
    agg = spec["aggregation"]
    return {
        "table": spec["data_source"].get("table"),
        "series_ids": [m.get(x, x) for x in c["ids"]],
        "date": m.get(c["date"], c["date"]),
        "target": m.get(c["target"], c["target"]),
        "covariates": [
            {
                "name": x["name"],
                "source": m.get(x["name"], x["name"]),
                "type": x["type"],
            }
            for x in c["covs"]
        ],
        "frequency": agg["frequency"],
        "agg": agg["agg"],
        "top_n_series": int(agg["top_n_series"]),
        "start_date": start_date(spec),
        # only when on, so the SQL (and its cache key) of a run without the
        # filter does not change
        **(
            {"drop_negative_rows": True}
            if spec_lib.drop_negative_rows(spec)
            else {}
        ),
    }


def query_parameters(spec: dict) -> list:
    """Query parameters referenced by ``build_sql()`` (``@start_date``)."""
    sd = start_date(spec)
    if not sd:
        return []
    from google.cloud import bigquery  # pylint: disable=g-import-not-at-top

    return [
        bigquery.ScalarQueryParameter(
            "start_date", "DATE", datetime.date.fromisoformat(sd)
        )
    ]


def build_sql(spec: dict, schema: dict) -> str:
    """BigQuery SQL for the long frame. Column names and types are validated
    against `schema` first."""
    # The SQL text holds only identifiers checked by IDENT_RE / TABLE_RE (and
    # quoted), whole numbers and fixed text; the start date is the
    # @start_date query parameter (query_parameters()).
    fields = _norm_fields(schema)
    types = {k: v["type"] for k, v in fields.items()}
    mapping = validate_columns(spec, types)
    check_column_types(spec, fields, mapping)
    c = cols(spec)
    table = str(spec["data_source"].get("table") or "")
    if not TABLE_RE.fullmatch(table):
        raise DataError(
            "data_source.table must look like project.dataset.table."
        )
    freq = spec["aggregation"]["frequency"]
    agg_fn = "SUM" if spec["aggregation"]["agg"] == "sum" else "AVG"
    top_n = spec_lib.top_n_limit(spec)  # None = all series
    ids = [mapping[x] for x in c["ids"]]
    date_col, target_col = mapping[c["date"]], mapping[c["target"]]
    date_raw = _date_expr(date_col, types[date_col])
    if freq == "W":
        period = f"DATE_TRUNC({date_raw}, WEEK(MONDAY))"
    elif freq == "M":
        period = f"DATE_TRUNC({date_raw}, MONTH)"
    else:
        period = date_raw
    if ids:
        # TRIM + "1011200.0" -> "1011200", as data._id_to_str does in pandas.
        sid = (
            "ARRAY_TO_STRING(["
            + ", ".join(
                f"REGEXP_REPLACE(TRIM(CAST({_q(i)} AS STRING)), "
                r"r'^(-?[0-9]+)[.]0+$', r'\1')"
                for i in ids
            )
            + f"], '{SERIES_SEP}')"
        )
    else:
        sid = f"'{TOTAL_SERIES}'"
    src_cols = [
        f"    {sid} AS series_id",
        f"    {period} AS ds",
        f"    {_num_expr(target_col, types[target_col])} AS _target",
    ]
    per_cols = [f"    {agg_fn}(_target) AS y", "    SUM(_target) AS _y_sum"]
    for cov in c["covs"]:
        src = mapping[cov["name"]]
        if cov["type"] == "categorical":
            cov_q = _q(cov["name"])
            src_cols.append(f"    CAST({_q(src)} AS STRING) AS {cov_q}")
            per_cols.append(
                "".join(
                    [
                        "    (SELECT x.value FROM UNNEST(",
                        f"APPROX_TOP_COUNT({cov_q}, 2)) AS x ",
                        "WHERE x.value IS NOT NULL ",
                        f"ORDER BY x.count DESC, x.value LIMIT 1) AS {cov_q}",
                    ]
                )
            )
        else:
            src_cols.append(
                f"    {_num_expr(src, types[src])} AS {_q(cov['name'])}"
            )
            per_cols.append(f"    AVG({_q(cov['name'])}) AS {_q(cov['name'])}")
    key_cols = list(
        dict.fromkeys(
            ids
            + [date_col, target_col]
            + [mapping[x["name"]] for x in c["covs"]]
        )
    )
    src_cols.append(
        "    TO_JSON_STRING(STRUCT("
        + ", ".join(_q(k) for k in key_cols)
        + ")) AS _row_key"
    )
    per_cols += [
        "    COUNT(*) AS _n_rows",
        "    COUNT(_target) AS _n_target",
        "    COUNT(*) - COUNT(DISTINCT _row_key) AS _n_dup",
        "    COUNTIF(_target < 0) AS _n_neg",
    ]
    where = [
        f"{_q(i)} IS NOT NULL AND TRIM(CAST({_q(i)} AS STRING)) != ''"
        for i in ids
    ] + [f"{date_raw} IS NOT NULL"]
    sd = start_date(spec)
    if sd:  # the date itself is the @start_date query parameter
        where.append(f"{date_raw} >= @start_date")
    out_cols = (
        ["p.series_id", "p.ds", "p.y"]
        + [f"p.{_q(x['name'])}" for x in c["covs"]]
        + [
            "p._n_rows",
            "p._n_target",
            "p._n_dup",
            "p._n_neg",
            "n._n_series_total",
            "UNIX_DATE(lo.last_ds) AS _source_last_day",
        ]
    )
    drop_neg = spec_lib.drop_negative_rows(spec)
    # negative rows are counted per series in `dropped`, then left out of
    # `periods`
    if drop_neg:
        out_cols.append("IFNULL(d._n_neg_dropped, 0) AS _n_neg_dropped")
        dropped_cte = [
            "dropped AS (",
            "  SELECT series_id, COUNT(*) AS _n_neg_dropped",
            "  FROM src",
            "  WHERE _target < 0",
            "  GROUP BY series_id",
            "),",
        ]
    else:
        dropped_cte = []
    plan = json.dumps(
        query_plan(spec, mapping), sort_keys=True, separators=(",", ":")
    )
    return "\n".join(
        [
            f"-- tfc-plan: {plan}",
            "WITH src AS (",
            "  SELECT",
            ",\n".join(src_cols),
            f"  FROM `{table}`",
            "  WHERE " + "\n    AND ".join(where),
            "),",
            *dropped_cte,
            "periods AS (",
            "  SELECT",
            "    series_id,",
            "    ds,",
            ",\n".join(per_cols),
            "  FROM src",
            *(
                [
                    "  WHERE _target IS NULL OR _target >= 0  -- aggregation.drop_negative_rows"
                ]
                if drop_neg
                else []
            ),
            "  GROUP BY series_id, ds",
            "),",
            "last_observed AS (",
            "  SELECT MAX(ds) AS last_ds FROM periods WHERE y IS NOT NULL",
            "),",
            "n_series AS (",
            "  SELECT COUNT(DISTINCT series_id) AS _n_series_total FROM periods WHERE y IS NOT NULL",
            "),",
            "top_series AS (",
            "  SELECT series_id",
            "  FROM periods",
            "  CROSS JOIN last_observed lo",
            "  GROUP BY series_id",
            "  HAVING COUNT(y) > 0",
            # last year's volume first (as data.aggregate_frame), so series
            # that stopped long ago do not crowd out the ones still active
            "  ORDER BY SUM(IF(ds > DATE_SUB(lo.last_ds, INTERVAL 1 YEAR), _y_sum, 0)) DESC,",
            "    SUM(_y_sum) DESC, series_id",
            *([f"  LIMIT {top_n}"] if top_n else []),
            ")",
            "SELECT " + ", ".join(out_cols),
            "FROM periods p",
            "JOIN top_series USING (series_id)",
            *(["LEFT JOIN dropped d USING (series_id)"] if drop_neg else []),
            "CROSS JOIN last_observed lo",
            "CROSS JOIN n_series n",
            "WHERE p.y IS NOT NULL OR p.ds > lo.last_ds",
            "ORDER BY p.series_id, p.ds",
        ]
    )


def _query_kw(location: str | None) -> dict:
    return {"location": location} if location else {}


def _job_kw(spec: dict, timeout_s: float) -> dict:
    """Server-side job timeout and bound query parameters."""
    kw: dict[str, object] = {"job_timeout_ms": int(timeout_s * 1000)}
    params = query_parameters(spec)
    if params:
        kw["query_parameters"] = params
    return kw


def plan_bigquery(
    spec: dict,
    client,
    location: str | None = None,
    timeout_s: float = QUERY_TIMEOUT_S,
) -> dict:
    """Validate columns and types, build the SQL and DRY RUN it. Returns
    {sql, bytes, gb, cap_gb}."""
    fields = table_fields(client, spec["data_source"]["table"])
    sql = build_sql(spec, fields)
    try:
        dry = client.query(
            sql,
            job_config=_bq_job_config(
                dry_run=True, use_query_cache=False, **_job_kw(spec, timeout_s)
            ),
            **_query_kw(location),
        )
    except Exception as e:  # pylint: disable=broad-except
        logger.warning(
            "BigQuery dry run failed for %s: %s",
            spec["data_source"].get("table"),
            e,
        )
        raise DataError(
            f"BigQuery could not check the query (dry run failed): {_bq_error_text(e)}."
        ) from e
    nbytes = int(getattr(dry, "total_bytes_processed", 0) or 0)
    return {
        "sql": sql,
        "bytes": nbytes,
        "gb": nbytes / GB,
        "cap_gb": max_gb(spec),
    }


def over_cap_reframe(
    spec: dict, gb: float, *, max_cap_gb: float | None = None
) -> list[dict]:
    options: list[dict[str, Any]] = [
        {
            "action": "Use a later start date so less data is read",
            "spec_field": "data_source.start_date",
            "value": "YYYY-MM-DD",
            "why": "Less history means fewer bytes, if the table is partitioned by date.",
            "changes": {"data_source.start_date": "YYYY-MM-DD"},
        }
    ]
    covariates = ((spec or {}).get("columns") or {}).get("covariates") or []
    if covariates:
        options.append(
            {
                "action": "Use fewer extra columns",
                "spec_field": "columns.covariates",
                "value": "fewer",
                "why": "Every column read adds to the scan.",
                "changes": {"columns.covariates": "fewer"},
            }
        )
    can_raise = math.isfinite(gb) and (
        max_cap_gb is None
        or (math.isfinite(max_cap_gb) and max_cap_gb > 0 and gb <= max_cap_gb)
    )
    if can_raise:
        suggested = round(gb * 1.2 + 1, 1)
        if max_cap_gb is not None and suggested > max_cap_gb:
            suggested = max_cap_gb
        options.append(
            {
                "action": f"Raise the cap to {suggested:g} GB if the cost is acceptable",
                "spec_field": "data_source.max_gb",
                "value": suggested,
                "why": "The cap protects you from an unexpectedly large bill.",
                "changes": {"data_source.max_gb": suggested},
            }
        )
    return options


def run_bigquery(
    spec: dict,
    client,
    plan: dict,
    location: str | None = None,
    timeout_s: float = QUERY_TIMEOUT_S,
    *,
    max_cap_gb: float | None = None,
) -> tuple[pd.DataFrame, dict]:
    """Run the planned query with a hard maximum_bytes_billed cap. Refuses
    when the dry run is over cap or when the cap is invalid."""
    raw_cap = plan.get("cap_gb")
    if raw_cap is None or isinstance(raw_cap, bool):
        cap_gb = math.nan
    else:
        try:
            cap_gb = float(raw_cap)
        except (TypeError, ValueError):
            cap_gb = math.nan
    plan_gb = float(plan.get("gb") or 0.0)
    if not math.isfinite(cap_gb) or cap_gb <= 0 or int(cap_gb * GB) < 1:
        raise DataError(
            f"The BigQuery scan cap ({raw_cap}) must be positive, so the query was not run.",
            reframe=over_cap_reframe(spec, plan_gb, max_cap_gb=max_cap_gb),
            reason="scan_over_cap",
        )
    max_bytes_billed = int(cap_gb * GB)
    if plan_gb > cap_gb:
        raise DataError(
            f"The query would scan {plan_gb:.2f} GB, more than the cap of {cap_gb:g} GB, so it "
            "was not run.",
            reframe=over_cap_reframe(spec, plan_gb, max_cap_gb=max_cap_gb),
            reason="scan_over_cap",
        )
    try:
        job = client.query(
            plan["sql"],
            job_config=_bq_job_config(
                maximum_bytes_billed=max_bytes_billed,
                **_job_kw(spec, timeout_s),
            ),
            **_query_kw(location),
        )
        df = job.result(timeout=timeout_s).to_dataframe()
    except Exception as e:  # pylint: disable=broad-except
        msg = str(e)
        if "bytes billed" in msg.lower() or "bytesbilled" in msg.lower():
            raise DataError(
                f"BigQuery stopped the query because it would bill more than {cap_gb:g} GB. "
                "Use a later start date or fewer extra columns.",
                reframe=over_cap_reframe(spec, plan_gb, max_cap_gb=max_cap_gb),
                reason="scan_over_cap",
            ) from e
        logger.warning(
            "BigQuery query failed for %s: %s",
            spec["data_source"].get("table"),
            e,
        )
        raise DataError(
            f"The BigQuery query failed: {_bq_error_text(e)}."
        ) from e
    long_df = finish_long(df, spec)
    stats = load_stats(long_df, spec, n_raw_rows=None)
    stats.update({"gb_scanned": round(plan_gb, 4), "cap_gb": cap_gb})
    return long_df, stats


# ---------------------------------------------------------------------------
# Metadata-only browsing and column ranking
# ---------------------------------------------------------------------------

LIST_TIMEOUT_S = 30.0

BQ_DATE_TYPES = {"DATE", "DATETIME", "TIMESTAMP"}

_DATE_NAME_RE = re.compile(
    r"(^|_)(date|day|week|month|ds|time|timestamp|period)($|_)", re.I
)
_MONEY_NAME_RE = re.compile(
    r"dollar|dollars|revenue|sales|sale_dollars|sale_amount|amount|value|"
    r"total_sales|gross|net_sales|turnover|spend|gmv",
    re.I,
)
_AMOUNT_NAME_RE = re.compile(
    r"sold|units|qty|quantity|bottles|volume|demand|orders|shipments|"
    r"headcount|visits|clicks|conversions|target|^y$|weekly_sales",
    re.I,
)
_NOT_AMOUNT_RE = re.compile(
    r"price|cost|retail|_ml$|size|pack|(^|_)id$|number|code|rate|pct|percent|"
    r"temp|lat|lon|zip|year|month|day",
    re.I,
)
_KEY_NAME_RE = re.compile(
    r"invoice|transaction|uuid|guid|record|"
    r"(^|_)(row|line|order)_?(id|no|num|number)?($|_)|"
    r"(^|_)key($|_)",
    re.I,
)
_CODE_SUFFIX_RE = re.compile(r"(_id|_number|_no|_code|^id)$", re.I)

GROUP_WORDS = (
    "category",
    "product",
    "item",
    "sku",
    "store",
    "region",
    "country",
    "segment",
    "customer",
    "brand",
    "department",
    "family",
    "channel",
    "vendor",
    "supplier",
    "market",
    "location",
    "branch",
    "shop",
    "city",
    "county",
    "state",
    "zone",
    "group",
    "class",
    "type",
)


def _bq_error_text(e: Exception) -> str:
    """Plain-language reason for a failed BigQuery call."""
    name, msg = type(e).__name__, str(e)
    if (
        name in ("Forbidden", "PermissionDenied")
        or "403" in msg
        or "ermission" in msg
    ):
        return (
            "your Google account does not have permission to see them "
            "(BigQuery Data Viewer is needed)"
        )
    if name == "NotFound" or "404" in msg or "ot found" in msg:
        return "it was not found; check the spelling"
    if name == "RefreshError":
        return (
            "the Google sign-in has expired or was revoked; sign in again "
            "with `gcloud auth application-default login` and try again"
        )
    if name == "DefaultCredentialsError":
        return "no Google sign-in was found"
    if name in ("TimeoutError", "DeadlineExceeded"):
        return "the request timed out; try again or narrow the date range"
    return "the details are in the service log"


def _bq_column_type(field) -> str:
    """Upper-case BigQuery type of a schema field; REPEATED columns return REPEATED."""
    if str(getattr(field, "mode", "") or "").upper() == "REPEATED":
        return "REPEATED"
    t = str(getattr(field, "field_type", "") or "").upper()
    return (
        t.split("<", 1)[0] if t.startswith(("ARRAY", "RANGE", "STRUCT")) else t
    )


class _RankedColumn(TypedDict):
    """What _rank_bq_column() returns for one column."""

    name: str
    type: str
    bq_type: str
    mode: str
    role: str
    date_rank: int
    target_rank: int
    series_rank: int
    is_date_candidate: bool
    is_target_candidate: bool
    is_series_candidate: bool
    _sort_key: tuple[int, int, int, int]


def _rank_bq_column(
    name: str, bq_type: str, mode: str, idx: int
) -> _RankedColumn:
    """Compute role and rank scores for a BigQuery schema column."""
    is_unusable = (
        mode == "REPEATED"
        or bq_type in BQ_NON_GROUPABLE
        or bq_type == "REPEATED"
    )

    # Date rank: DATE/DATETIME/TIMESTAMP first (0 if date-named, 1 otherwise),
    # then date-named STRING (2).
    if is_unusable:
        date_rank = 99
    elif bq_type in BQ_DATE_TYPES:
        date_rank = 0 if _DATE_NAME_RE.search(name) else 1
    elif bq_type == "STRING" and _DATE_NAME_RE.search(name):
        date_rank = 2
    else:
        date_rank = 99

    # Target rank: money columns (0), volume/amount columns (1), other numeric (2),
    # price/cost/id/pack numeric (3).
    if is_unusable or bq_type not in BQ_NUMERIC:
        target_rank = 99
    elif _MONEY_NAME_RE.search(name) and not _NOT_AMOUNT_RE.search(name):
        target_rank = 0
    elif _AMOUNT_NAME_RE.search(name) and not _NOT_AMOUNT_RE.search(name):
        target_rank = 1
    elif not _NOT_AMOUNT_RE.search(name):
        target_rank = 2
    else:
        target_rank = 3

    # Series rank: grouping text columns first (readable label before code),
    # then other text columns, then row keys last.
    low = name.lower()
    group_idx = next(
        (i for i, w in enumerate(GROUP_WORDS) if w in low), len(GROUP_WORDS)
    )
    is_code_name = 1 if _CODE_SUFFIX_RE.search(name) else 0
    if is_unusable or bq_type in BQ_DATE_TYPES:
        series_rank = 99
    elif bq_type == "STRING":
        if _KEY_NAME_RE.search(name):
            series_rank = 2
        elif group_idx < len(GROUP_WORDS):
            series_rank = 0
        else:
            series_rank = 1
    elif (
        bq_type in ("INTEGER", "INT64")
        and group_idx < len(GROUP_WORDS)
        and not _AMOUNT_NAME_RE.search(name)
        and not _MONEY_NAME_RE.search(name)
    ):
        series_rank = 2
    else:
        series_rank = 99

    if is_unusable:
        role = "unusable"
        role_order = (4, 99, 99, idx)
    elif date_rank <= 1:
        role = "date"
        role_order = (0, date_rank, 0, idx)
    elif target_rank < 99:
        role = "target"
        role_order = (1, target_rank, 0, idx)
    elif series_rank < 99:
        role = "series"
        role_order = (2, series_rank, group_idx * 2 + is_code_name, idx)
    elif date_rank < 99:
        role = "date"
        role_order = (0, date_rank, 0, idx)
    else:
        role = "other"
        role_order = (3, 99, 99, idx)

    return {
        "name": name,
        "type": bq_type,
        "bq_type": bq_type,
        "mode": mode,
        "role": role,
        "date_rank": date_rank,
        "target_rank": target_rank,
        "series_rank": series_rank,
        "is_date_candidate": date_rank < 99,
        "is_target_candidate": target_rank < 99,
        "is_series_candidate": series_rank < 99,
        "_sort_key": role_order,
    }


def list_columns(
    project: str,
    dataset: str = "",
    table: str = "",
    client=None,
    client_project: str | None = None,
) -> list[dict]:
    """List columns of `project.dataset.table` (metadata only), ranking
    DATE/TIMESTAMP columns first for dates and money/numeric columns first
    for targets."""
    proj = str(project or "").strip().strip("`")
    ds = str(dataset or "").strip().strip("`")
    tbl_name = str(table or "").strip().strip("`")
    raw_full = proj if (not ds and not tbl_name) else f"{proj}.{ds}.{tbl_name}"
    try:
        proj, ds, tbl_name = split_table_id(raw_full)
    except ValueError as e:
        raise DataError(str(e)) from e
    full_table = f"{proj}.{ds}.{tbl_name}"
    try:
        bq = client or bq_client(client_project or proj)
        tbl = bq.get_table(full_table, timeout=LIST_TIMEOUT_S)
    except DataError:
        raise
    except Exception as e:  # pylint: disable=broad-except
        logger.warning("BigQuery list_columns failed for %s: %s", full_table, e)
        raise DataError(
            f"Could not open the BigQuery table {full_table}: {_bq_error_text(e)}."
        ) from e

    schema = list(getattr(tbl, "schema", []) or [])
    ranked = []
    for idx, field in enumerate(schema):
        col_name = str(getattr(field, "name", ""))
        mode = str(getattr(field, "mode", None) or "NULLABLE").upper()
        bq_type = _bq_column_type(field)
        ranked.append(_rank_bq_column(col_name, bq_type, mode, idx))

    ranked.sort(key=lambda item: item["_sort_key"])
    out: list[dict] = []
    for item in ranked:
        clean = {k: v for k, v in item.items() if k != "_sort_key"}
        out.append(clean)
    return out
