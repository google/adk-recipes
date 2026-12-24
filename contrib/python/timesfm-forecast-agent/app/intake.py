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

"""Multi-turn conversational intake for building and validating a forecast spec.

Every question is a plain chat turn with numbered options stored in
`state['pending_question']`, and `save_spec` validates and normalises the
finished spec before handing off to `prepare_data`.
"""

from __future__ import annotations

import copy
import logging
import math
import re
from typing import Any

from google.adk import Context, Event

from . import routing, settings
from .core import bigquery as bq_lib
from .core import quality as quality_lib
from .core import spec as spec_lib
from .routing import Route as R

logger = logging.getLogger(__name__)

IOWA_TABLE = "bigquery-public-data.iowa_liquor_sales.sales"

# The try-out: weekly sales of the 20 largest items on the public Iowa liquor
# sales table, from 2021 on, four weeks ahead.
# tests/integration/test_live_iowa.py runs this setup on the real table.
TRY_OUT_SPEC: dict[str, Any] = {
    "name": "iowa-liquor-weekly",
    "data_source": {
        "type": "bigquery",
        "table": IOWA_TABLE,
        "start_date": "2021-01-01",
    },
    "columns": {
        "series_ids": ["item_description"],
        "date": "date",
        "target": "sale_dollars",
        "covariates": [],
    },
    "aggregation": {
        "frequency": "W",
        "agg": "sum",
        "top_n_series": 20,
        "drop_negative_rows": True,
    },
    "horizon": 4,
    "business": {"under_penalty": 1.0},
    "evaluation": {"n_cutoffs": 6, "cutoff_step": 4, "final_test_periods": 13},
}
WELCOME = "Welcome to the TimesFM Forecast Agent."
TABLE_QUESTION = (
    "Which BigQuery dataset and table should we forecast from? Give the "
    "table as `project.dataset.table`, or pick the option to try the agent "
    "out on public data."
)
TRY_OUT_OPTION = (
    f"Try it out on public data: `{IOWA_TABLE}`, weekly sales by item "
    "(you are asked before the BigQuery scan)"
)

# One field of one extra column, as the quality check names it:
# "columns.covariates[promo_planned].known_in_advance".
COVARIATE_KEY_RE = re.compile(
    r"columns\.covariates\[([^\]]+)\]\.([A-Za-z_][A-Za-z0-9_]*)"
)
# A typed test window: a number, with or without its unit, and nothing else.
WINDOW_RE = re.compile(
    r"(\d+)\s*(?:weeks?|days?|months?|periods?)?", re.IGNORECASE
)
VERSION_NOTES = {
    "2.5": "Apache-2.0 weights, XReg covariates",
    "3.0": "TimesFM non-commercial license",
}
HORIZON_INT_RE = re.compile(r"(\d+)")

# Changing an existing setup (after a STOP, a scan-cap refusal, a declined
# approval, a quality warning or a load error).
REFRAME_QIDS = ("stop_reframe", "over_cap", "reframe", "load_error")
START_OVER_WORDS = ("start over", "reset", "new forecast")
FREQ_DAYS = {"D": 1.0, "W": 7.0, "M": 365.25 / 12}
FREQ_WORDS = {"D": "daily", "W": "weekly", "M": "monthly"}
UNIT_WORDS = {"D": "days", "W": "weeks", "M": "months"}
# Values in scan-cap suggestions that are hints, not settings.
PLACEHOLDER_VALUES = {"YYYY-MM-DD", "fewer"}
FREQ_PATTERNS = {
    "W": re.compile(r"\bweekly\b|\bper week\b|\bby week\b|\bfrequency w\b|^w$"),
    "M": re.compile(
        r"\bmonthly\b|\bper month\b|\bby month\b|\bfrequency m\b|^m$"
    ),
    "D": re.compile(r"\bdaily\b|\bper day\b|\bby day\b|\bfrequency d\b|^d$"),
}
HORIZON_RE = re.compile(
    r"horizon(?:\s+(?:to|of|=|at))?\s+(\d+)"
    r"|(\d+)\s+(?:weeks?|days?|months?|periods?)\s+ahead"
)
NEG_DROP_RE = re.compile(
    r"\b(?:drop|remove|exclude|ignore|without|skip)\b.*\b(?:negatives?|returns?)\b"
    r"|\bno negatives?\b"
)
NEG_ALLOW_RE = re.compile(r"\ballow\b.*\bnegative|\bnegative forecasts?\b")
TOP_RE = re.compile(r"\btop\s+(\d+)\b|\b(\d+)\s+series\b")
DATE_RE = re.compile(r"(\d{4}-\d{2}-\d{2})")
START_DATE_OFF_RE = re.compile(
    r"\b(?:remove|drop|clear|no)\b.*\bstart date\b|\ball (?:available )?history\b"
)
CAP_RE = re.compile(
    r"\b(?:raise|increase|set)\s+the\s+(?:scan\s+)?cap\s+to\s+(\d+(?:\.\d+)?)"
)
NO_COVARIATES_RE = re.compile(
    r"fewer extra columns|\bno (?:covariates|extra columns)\b|\bwithout covariates\b"
)
TOTAL_SERIES_RE = re.compile(
    r"\b(?:single|one|overall|combined)\s+(?:total|series)\b"
    r"|\baggregate total\b|\btotal only\b"
)
CLAUSE_SPLIT_RE = re.compile(
    r"\s*(?:,|;|&|\band\b|\bplus\b|\balso\b|\bthen\b)\s*"
)
FILLER_RE = re.compile(r"^(?:please|ok|okay|thanks|thank you|now|done)$")
RETRY_RE = re.compile(r"\b(?:try again|retry|again|run it again)\b")
STOPWORDS = frozenset(
    {"the", "a", "an", "to", "of", "or", "for", "in", "on", "only", "with"}
    | {"use", "please", "instead", "it", "this", "my"}
)


def _ask(
    state: Any,
    qid: str,
    text: str,
    options: list[str],
    strict_options: bool = False,
    free_number: bool = False,
) -> Event:
    """Stores the pending question in state, writes to reply, and routes ASK.

    `free_number` marks a question that also takes a typed number (the
    horizon), so a number past the options is a value, not a wrong option.
    """
    state["stage"] = "intake"
    state["pending_question"] = {
        "id": qid,
        "text": text,
        "options": options,
        "strict_options": strict_options,
        "free_number": free_number,
    }
    numbered = "\n".join(f"  {i + 1}. {opt}" for i, opt in enumerate(options))
    msg = f"{text}\n{numbered}" if options else text
    routing.reply(state, msg)
    return Event(
        route=R.ASK,
        output={"question_id": qid, "options": options},
    )


def _preview_source(answers: dict[str, Any], state: Any) -> dict[str, Any]:
    """Reads the chosen BigQuery table's columns to offer real column names."""
    cached = state.get("intake_preview")
    src_id = answers.get("table")
    if isinstance(cached, dict) and cached.get("source_id") == src_id:
        return cached

    preview: dict[str, Any] = {
        "source_id": src_id,
        "columns": [],
        "targets": [],
        "dates": [],
        "series": [],
    }
    if answers.get("table"):
        table_id = str(answers["table"])
        try:
            cols = bq_lib.list_columns(
                table_id, client_project=settings.get().project
            )
            targets = [
                c["name"] for c in cols if c.get("role") == "target"
            ] or [
                c["name"]
                for c in cols
                if c.get("type")
                in (
                    "FLOAT",
                    "FLOAT64",
                    "NUMERIC",
                    "BIGNUMERIC",
                    "INTEGER",
                    "INT64",
                )
            ]
            dates = [c["name"] for c in cols if c.get("role") == "date"] or [
                c["name"]
                for c in cols
                if c.get("type") in ("DATE", "TIMESTAMP", "DATETIME")
            ]
            series = [
                c["name"]
                for c in sorted(
                    (c for c in cols if c.get("is_series_candidate")),
                    key=lambda c: c["series_rank"],
                )
            ] or [c["name"] for c in cols if c.get("type") == "STRING"]
            preview.update(
                {
                    "columns": [c["name"] for c in cols],
                    "targets": targets[:6],
                    "dates": dates[:4],
                    "series": series[:6],
                }
            )
        except Exception as exc:
            # core.bigquery words its own refusals (a DataError) for the
            # user; any other error is named in the log only.
            logger.warning("Could not read table %s: %r", table_id, exc)
            reason = routing.error_text(exc)
            preview["preview_error"] = (
                reason
                if isinstance(exc, routing.USER_ERRORS)
                else f"Could not open the BigQuery table {table_id}: {reason}."
            )
        if not preview["targets"] and table_id == IOWA_TABLE:
            preview.update(
                {
                    "columns": [
                        "date",
                        "county",
                        "city",
                        "category_name",
                        "sale_dollars",
                        "bottles_sold",
                        "volume_sold_liters",
                    ],
                    "targets": [
                        "sale_dollars",
                        "bottles_sold",
                        "volume_sold_liters",
                    ],
                    "dates": ["date"],
                    "series": ["county", "city", "category_name"],
                }
            )
    state["intake_preview"] = preview
    return preview


def _concrete(changes: Any) -> bool:
    """True for a suggestion whose changes can be applied as they are."""
    if not isinstance(changes, dict) or not changes:
        return False
    for key, val in changes.items():
        if isinstance(val, str) and val in PLACEHOLDER_VALUES:
            return False
        if key == "columns.covariates" and not isinstance(val, list):
            return False
    return True


def _offered_reframes(
    state: Any, question: dict[str, Any] | None
) -> list[tuple[str, dict[str, Any]]]:
    """The suggested changes on screen, as (label, changes) pairs."""
    q = question or {}
    pairs = list(
        zip(
            q.get("options") or [], q.get("reframe_changes") or [], strict=False
        )
    )
    warn = state.get("warn_reframes") or {}
    pairs += list(
        zip(warn.get("options") or [], warn.get("changes") or [], strict=False)
    )
    return [(str(label), ch) for label, ch in pairs if isinstance(ch, dict)]


def _span(n: Any, freq: str | None) -> str:
    unit = UNIT_WORDS.get(str(freq), "periods")
    return f"{n} {unit[:-1] if str(n) == '1' else unit}"


def _describe_changes(
    before: dict[str, Any], after: dict[str, Any]
) -> list[str]:
    """What changed between two specs, in words."""
    out: list[str] = []
    b_agg, a_agg = (
        before.get("aggregation") or {},
        after.get("aggregation") or {},
    )
    b_freq, a_freq = b_agg.get("frequency"), a_agg.get("frequency")
    if b_freq != a_freq:
        b_word = None if b_freq is None else FREQ_WORDS.get(b_freq, b_freq)
        a_word = None if a_freq is None else FREQ_WORDS.get(a_freq, a_freq)
        out.append(f"frequency {b_word} -> {a_word}")
    if before.get("horizon") != after.get("horizon") or b_freq != a_freq:
        out.append(
            f"horizon {_span(before.get('horizon'), b_freq)} -> "
            f"{_span(after.get('horizon'), a_freq)}"
        )
    if b_agg.get("top_n_series") != a_agg.get("top_n_series"):
        out.append(
            f"series kept: {spec_lib.top_n_text(b_agg.get('top_n_series'))} -> "
            f"{spec_lib.top_n_text(a_agg.get('top_n_series'))}"
        )
    if b_agg.get("drop_negative_rows") != a_agg.get("drop_negative_rows"):
        out.append(
            "negative rows dropped before aggregating"
            if a_agg.get("drop_negative_rows")
            else "negative rows kept"
        )
    b_ev, a_ev = before.get("evaluation") or {}, after.get("evaluation") or {}
    if b_ev.get("final_test_periods") != a_ev.get("final_test_periods"):
        out.append(
            f"test window {_span(b_ev.get('final_test_periods'), b_freq)} -> "
            f"{_span(a_ev.get('final_test_periods'), a_freq)}"
        )
    if b_ev.get("allow_negative") != a_ev.get("allow_negative"):
        out.append(
            "negative forecasts allowed"
            if a_ev.get("allow_negative")
            else "forecasts kept at zero or above"
        )
    if b_ev.get("n_cutoffs") != a_ev.get("n_cutoffs"):
        out.append(
            f"test points {b_ev.get('n_cutoffs')} -> {a_ev.get('n_cutoffs')}"
        )
    b_ds, a_ds = before.get("data_source") or {}, after.get("data_source") or {}
    if b_ds.get("start_date") != a_ds.get("start_date"):
        out.append(
            f"start date {a_ds['start_date']}"
            if a_ds.get("start_date")
            else "start date filter removed"
        )
    if b_ds.get("max_gb") != a_ds.get("max_gb"):
        out.append(f"scan cap {a_ds.get('max_gb')} GB")
    b_cols, a_cols = before.get("columns") or {}, after.get("columns") or {}
    if b_cols.get("series_ids") != a_cols.get("series_ids"):
        ids = a_cols.get("series_ids") or []
        out.append(
            f"series by {' x '.join(ids)}" if ids else "one total series"
        )
    b_covs = {c.get("name"): c for c in b_cols.get("covariates") or []}
    a_covs = {c.get("name"): c for c in a_cols.get("covariates") or []}
    if list(b_covs) != list(a_covs):
        out.append(
            f"extra columns: {', '.join(str(n) for n in a_covs)}"
            if a_covs
            else "extra columns removed"
        )
    for name, cov in a_covs.items():
        was = (b_covs.get(name) or cov).get("known_in_advance")
        if was != cov.get("known_in_advance"):
            out.append(
                f"`{name}` used as a future input"
                if cov.get("known_in_advance")
                else f"`{name}` no longer used as a future input"
            )
    return out


def _apply_changes_dict(
    spec: dict[str, Any], changes: dict[str, Any]
) -> list[str]:
    """Applies dotted-key changes to `spec` in place; returns what changed.

    A new frequency without a horizon keeps the same span of time (30 days
    become 5 weeks), and settings that depend on the period length are
    recomputed. Hint values ("YYYY-MM-DD") are skipped.

    Raises spec.SpecError, with `spec` left as it was, when the changes
    would not give a setup that can run (a horizon of 0, a scan cap of 0).
    """
    clean = {
        k: v
        for k, v in (changes or {}).items()
        if not (isinstance(v, str) and v in PLACEHOLDER_VALUES)
    }
    if not isinstance(clean.get("columns.covariates", []), list):
        clean.pop("columns.covariates")
    if not clean:
        return []
    before = copy.deepcopy(spec)
    old_freq = (spec.get("aggregation") or {}).get("frequency")
    new_freq = clean.get("aggregation.frequency")
    old_h = int(spec.get("horizon") or 1)
    old_window = int(
        (spec.get("evaluation") or {}).get("final_test_periods") or 0
    )
    window_chosen = (
        old_freq in FREQ_DAYS
        and old_window > 0
        and old_window
        != quality_lib.default_final_test_periods(old_freq, old_h)
    )
    if (
        new_freq in FREQ_DAYS
        and old_freq in FREQ_DAYS
        and new_freq != old_freq
        and "horizon" not in clean
    ):
        clean["horizon"] = max(
            1,
            math.ceil(old_h * FREQ_DAYS[old_freq] / FREQ_DAYS[new_freq]),
        )
    if (
        window_chosen
        # Implied by window_chosen; repeated so the type checker sees it.
        and old_freq in FREQ_DAYS
        and "evaluation.final_test_periods" not in clean
        and ("aggregation.frequency" in clean or "horizon" in clean)
    ):
        # A test window the user picked keeps its span (26 weeks -> 6 months)
        # while it still covers the horizon.
        to_freq = new_freq if new_freq in FREQ_DAYS else old_freq
        window = math.ceil(
            old_window * FREQ_DAYS[old_freq] / FREQ_DAYS[to_freq]
        )
        if window >= int(clean.get("horizon") or old_h):
            clean["evaluation.final_test_periods"] = window
    for dotted_key, val in clean.items():
        cov_key = COVARIATE_KEY_RE.fullmatch(dotted_key)
        if cov_key:
            for cov in (spec.get("columns") or {}).get("covariates") or []:
                if cov.get("name") == cov_key.group(1):
                    cov[cov_key.group(2)] = val
        elif "." in dotted_key:
            sec, key = dotted_key.split(".", 1)
            spec.setdefault(sec, {})[key] = val
        else:
            spec[dotted_key] = val
    if "aggregation.frequency" in clean or "horizon" in clean:
        ev = spec.setdefault("evaluation", {})
        for k in ("season_length", "cutoff_step", "final_test_periods"):
            if f"evaluation.{k}" not in clean:
                ev.pop(k, None)
    try:
        updated = spec_lib.checked(spec, settings.get().spec_defaults())
    except spec_lib.SpecError:
        spec.clear()
        spec.update(before)
        raise
    spec.clear()
    spec.update(updated)
    return _describe_changes(before, spec)


def _clause_changes(
    clause: str,
    spec: dict[str, Any],
    offered: list[tuple[str, dict[str, Any]]],
) -> dict[str, Any]:
    """Changes asked for in one clause of a message ('drop the negatives')."""
    del spec
    # "weekly instead of daily": the target is the frequency before "instead".
    text = re.sub(r"\binstead of \w+", "", clause)
    ch: dict[str, Any] = {}
    for freq, pattern in FREQ_PATTERNS.items():
        if pattern.search(text):
            offer = next(
                (
                    c
                    for _, c in offered
                    if c.get("aggregation.frequency") == freq and _concrete(c)
                ),
                None,
            )
            ch.update(offer or {"aggregation.frequency": freq})
            break
    m = HORIZON_RE.search(text)
    if m:
        ch["horizon"] = int(next(g for g in m.groups() if g))
    elif "shorter horizon" in text:
        ch["horizon"] = 4
    if NEG_DROP_RE.search(text):
        ch["aggregation.drop_negative_rows"] = True
    elif NEG_ALLOW_RE.search(text):
        ch["evaluation.allow_negative"] = True
    m = TOP_RE.search(text)
    if m:
        ch["aggregation.top_n_series"] = int(m.group(1) or m.group(2))
    m = DATE_RE.search(text)
    if START_DATE_OFF_RE.search(text):
        ch["data_source.start_date"] = None
    elif m:
        ch["data_source.start_date"] = m.group(1)
    elif "later start" in text or "start date" in text:
        ch["data_source.start_date"] = "2023-01-01"
    m = CAP_RE.search(text)
    if m:
        ch["data_source.max_gb"] = float(m.group(1))
    if NO_COVARIATES_RE.search(text):
        ch["columns.covariates"] = []
    if TOTAL_SERIES_RE.search(text):
        ch["columns.series_ids"] = []
    if not ch:
        # A suggestion typed in other words: every word of the clause is in it.
        words = set(re.findall(r"[a-z0-9]+", text)) - STOPWORDS
        if len(words) >= 2:
            for label, c in offered:
                if words <= set(re.findall(r"[a-z0-9]+", label.lower())):
                    if _concrete(c):
                        ch.update(c)
                        break
    return ch


def _parse_reframe(
    answer: str,
    spec: dict[str, Any],
    offered: list[tuple[str, dict[str, Any]]],
) -> tuple[dict[str, Any], list[str]]:
    """Changes asked for in a free-text message, and the parts not understood.

    Several changes can be asked for at once ("aggregate to weekly and drop
    the negatives"); suggestions on screen are used with their full changes.
    """
    low = answer.strip().lower()
    for label, ch in offered:  # the whole message is one suggestion
        if low == label.strip().lower():
            if _concrete(ch):
                return dict(ch), []
            low = label.lower()  # hint values: read the label's words below
            break
    changes: dict[str, Any] = {}
    for label, ch in offered:  # suggestions quoted inside a longer message
        lab = label.strip().lower()
        if lab and lab in low and _concrete(ch):
            changes.update(ch)
            low = low.replace(lab, " , ")
    unmatched: list[str] = []
    for raw_clause in CLAUSE_SPLIT_RE.split(low):
        clause = raw_clause.strip(" .!?()")
        if not clause or FILLER_RE.match(clause):
            continue
        ch = _clause_changes(clause, spec, offered)
        if ch:
            changes.update(ch)
        elif not RETRY_RE.search(clause):
            unmatched.append(clause)
    return changes, unmatched


def _choices_text(state: Any, question: dict[str, Any]) -> str:
    """How to answer while the setup is waiting for a change."""
    opts = (question or {}).get("options") or []
    if opts:
        return (
            "Pick one of these, or describe the change:\n"
            + routing.numbered(opts)
        )
    warn = (state.get("warn_reframes") or {}).get("options") or []
    text = (
        "Reply **yes** to go ahead as it is, **no** to see other options, "
        "or type a change"
    )
    return text + (
        " such as:\n" + "\n".join(f"- {o}" for o in warn) if warn else "."
    )


def _rerun_with(state: Any, spec: dict[str, Any]) -> Event:
    """Checks the (changed) setup again from the data step."""
    state["spec"] = spec
    state["pending_question"] = None
    state["warn_reframes"] = None
    state[routing.GATE_KEY] = None
    state[routing.APPROVED_KEY] = None
    state["stage"] = "data"
    return Event(route=R.DONE, output={"spec": spec})


def _change_setup(
    answer: str, spec: dict[str, Any], question: dict[str, Any], state: Any
) -> Event:
    """Applies a requested change to the current setup and re-checks it.

    Anything not understood is reported, and the setup is never rebuilt from
    the original intake answers (that would drop earlier changes).
    """
    changes, unmatched = _parse_reframe(
        answer, spec, _offered_reframes(state, question)
    )
    if not changes and not unmatched and RETRY_RE.search(answer.lower()):
        routing.reply(state, "Trying again with the same setup.")
        return _rerun_with(state, spec)
    try:
        applied = _apply_changes_dict(spec, changes)
    except spec_lib.SpecError as exc:
        routing.reply(
            state,
            f"That change cannot be applied. {exc}\n\n"
            f"{_choices_text(state, question)}",
        )
        return Event(route=R.ASK, output={"changed": False})
    if applied:
        msg = "Applied: " + "; ".join(applied) + "."
        if unmatched:
            msg += " Not understood, so not applied: " + ", ".join(
                f"'{u}'" for u in unmatched
            )
            msg += "."
        routing.reply(state, msg)
        return _rerun_with(state, spec)
    if changes:
        intro = "The setup already has that, so nothing changed."
    else:
        intro = (
            f"I couldn't turn '{answer.strip()}' into a change of the setup, "
            "so nothing changed."
        )
    routing.reply(state, f"{intro}\n\n{_choices_text(state, question)}")
    return Event(route=R.ASK, output={"changed": False})


def _choose_test_window(
    answer: str, spec: dict[str, Any], question: dict[str, Any], state: Any
) -> Event:
    """Records how far back to test, refusing a window the data can't support.

    Takes a listed choice or a typed number of periods ("20", "20 weeks");
    a typed window is quality-checked on the loaded data first. Anything
    else, a number inside other words included ("keep the top 20 series"),
    is read as a change to the setup, which reloads the data and asks again.
    """
    opts = question.get("options") or []
    values = question.get("option_values") or []
    verdicts = question.get("option_verdicts") or []
    freq = (spec.get("aggregation") or {}).get("frequency")
    units = UNIT_WORDS.get(str(freq), "periods")
    horizon = int(spec.get("horizon") or 1)
    text = answer.strip()
    idx = next(
        (i for i, o in enumerate(opts) if o.strip().lower() == text.lower()),
        None,
    )
    if idx is None and text.isdigit() and 1 <= int(text) <= len(opts):
        idx = int(text) - 1  # an option number, as in every numbered list
    number = WINDOW_RE.fullmatch(text)
    if idx is None and number:
        n = int(number.group(1))
        idx = values.index(n) if n in values else None
    elif idx is None:
        matched = routing.matches_option(text, opts)
        idx = opts.index(matched) if matched else None
    if idx is not None and idx < len(values):
        n = int(values[idx])
        verdict = verdicts[idx] if idx < len(verdicts) else None
        reason = opts[idx].split(": ", 1)[-1]
    elif number:
        n, verdict, reason = int(number.group(1)), None, ""
    else:
        # Not a window: a change to the setup ("drop the negatives").
        return _change_setup(answer, spec, question, state)
    choices = "\n" + routing.numbered(opts)
    if n < horizon:
        routing.reply(
            state,
            f"The test window must be at least as long as the horizon "
            f"({_span(horizon, freq)}). Pick one of these or type a larger "
            f"number:{choices}",
        )
        return Event(route=R.ASK, output={"test_window": None})
    if verdict is None:
        from . import nodes  # holds the loaded data; imported late (cycle)

        checked = nodes.check_test_window(state, spec, n)
        if checked is not None:
            verdict = checked["verdict"]
            notes = [
                f"needs {checked['needs']} {units} of history, the data has "
                f"{checked['history']}"
                if name == "history_length" and level == "STOP"
                else f"{quality_lib.check_title(name)} ({level})"
                for name, level in checked["problems"]
            ]
            reason = verdict + (f": {'; '.join(notes)}" if notes else "")
    if verdict == "STOP":
        routing.reply(
            state,
            f"Testing on the last {_span(n, freq)} doesn't fit your data "
            f"({reason}). Pick a shorter window:{choices}",
        )
        return Event(route=R.ASK, output={"test_window": None})
    spec.setdefault("evaluation", {})["final_test_periods"] = n
    state["ask_test_window"] = None
    routing.reply(
        state,
        f"Testing on the last {_span(n, freq)}: they are held back as the "
        "final test, with the rolling backtest before them.",
    )
    return _rerun_with(state, spec)


def save_spec(answers: dict[str, Any], state: Any) -> Event:
    """Normalises and validates the collected intake answers into `state['spec']`.

    Once the data is loaded, prepare_data asks how far back to test, with
    every choice quality-checked.
    """
    cfg = settings.get()
    data_source: dict[str, Any] = {
        "type": "bigquery",
        "table": answers.get("table", IOWA_TABLE),
    }
    if answers.get("start_date"):
        data_source["start_date"] = answers["start_date"]

    series_col = answers.get("series")
    series_ids = (
        []
        if not series_col or series_col.startswith("None")
        else [series_col.split()[0]]
    )

    raw_spec: dict[str, Any] = {
        # Empty: spec.with_defaults derives it from the source and target
        # (for example iowa-liquor-sales-sale-dollars).
        "name": answers.get("name") or "",
        "title": answers.get("title") or f"Forecast of {answers.get('target')}",
        "data_source": data_source,
        "columns": {
            "target": answers.get("target"),
            "date": answers.get("date"),
            "series_ids": series_ids,
            "covariates": [],
        },
        "aggregation": {
            "frequency": answers.get("frequency", "W"),
            "agg": "sum",
            "top_n_series": int(answers.get("top_n", 20)),
            "drop_negative_rows": bool(
                answers.get("drop_negative_rows", False)
            ),
        },
        "horizon": int(answers.get("horizon", 8)),
        "business": {
            "under_penalty": float(answers.get("under_penalty", 1.0)),
        },
        # Without an answer, with_defaults() below fills in the deployment's
        # version (TIMESFM_DEFAULT_VERSION).
        "timesfm": (
            {"version": answers["timesfm_version"]}
            if answers.get("timesfm_version")
            else {}
        ),
    }
    normalised = spec_lib.with_defaults(raw_spec, cfg.spec_defaults())
    problems = spec_lib.validate(normalised)
    if problems:
        # Not a setup that can run (a horizon of 0, one column in two
        # roles): say why, and go back to the summary to change it.
        routing.reply(
            state,
            "This setup cannot be run:\n"
            + "\n".join(f"- {p}" for p in problems),
        )
        answers.pop("confirmed", None)
        state["intake_answers"] = answers
        return _ask_recap(state, answers)
    state["spec"] = normalised
    state["pending_question"] = None
    state["ask_test_window"] = True
    state["stage"] = "data"
    return Event(route=R.DONE, output={"spec": normalised})


def _picked_try_out(answer: str, own_words: str) -> bool:
    """True when the user picked the try-out option of the table question.

    `answer` is the message as it was read (an option number or other words
    mapped onto the option); `own_words` is what the user typed. A table name
    the user typed is a table to set up, although the option names the same
    table. A fragment of the option's text ("sales") is not a pick either:
    without Gemini, any fragment of an option is read as that option.
    """
    option = TRY_OUT_OPTION.lower()
    own = own_words.strip().lower()
    if answer.strip().lower() != option:
        return False
    if own in ("", option):
        return True
    if spec_lib.TABLE_SEARCH_RE.search(own):
        return False
    return own not in option or own.startswith("try")


def _try_out(state: Any) -> Event:
    """Starts the try-out on the public Iowa table with TRY_OUT_SPEC.

    No setup questions. The setup goes to the data step like any other: the
    scan is estimated with a dry run and needs approval before it runs.
    """
    spec = spec_lib.with_defaults(
        copy.deepcopy(TRY_OUT_SPEC), settings.get().spec_defaults()
    )
    cols, agg = spec["columns"], spec["aggregation"]
    freq = agg["frequency"]
    start = spec["data_source"].get("start_date")
    routing.reply(
        state,
        f"**Try-out setup** on `{spec['data_source']['table']}`: "
        f"{FREQ_WORDS[freq]} `{cols['target']}` per "
        f"`{cols['series_ids'][0]}` "
        f"({spec_lib.top_n_text(agg['top_n_series'])}), "
        f"{f'from {start} on, ' if start else ''}"
        f"{_span(spec['horizon'], freq)} ahead, tested on the last "
        f"{_span(spec['evaluation']['final_test_periods'], freq)}. Rows with "
        "negative values are left out.",
    )
    state["spec"] = spec
    state["pending_question"] = None
    state["ask_test_window"] = False  # the setup names its test window
    state["stage"] = "data"
    return Event(route=R.DONE, output={"spec": spec})


def intake_step(node_input: Any, ctx: Context) -> Event:
    """Advances the intake question flow or saves the completed spec."""
    state = ctx.state
    turn_ans = ""
    if isinstance(node_input, dict):
        turn_ans = str(node_input.get("answer") or "").strip()
    if not turn_ans:
        turn_ans = str(
            state.get("last_turn_answer") or state.get("last_user_text") or ""
        ).strip()
    state["last_turn_answer"] = None

    answers: dict[str, Any] = dict(state.get("intake_answers") or {})
    question = state.get("pending_question") or {}
    qid = question.get("id")

    # Change the existing setup after a STOP, scan-cap refusal, declined
    # gate, quality warning or load error, or answer the test-window question
    # asked once the data is loaded.
    existing_spec = state.get("spec")
    if isinstance(existing_spec, dict) and (
        state.get("stage") in ("data", "quality_warn")
        or qid in (*REFRAME_QIDS, "test_window")
    ):
        if turn_ans.lower().strip(" .!") in START_OVER_WORDS:
            routing.reset_for_new_forecast(state)
            answers = {}
            qid = None
        elif qid == "test_window":
            return _choose_test_window(turn_ans, existing_spec, question, state)
        else:
            return _change_setup(turn_ans, existing_spec, question, state)

    # Record the answer to the current question if one was pending.
    if qid and turn_ans:
        low = turn_ans.lower()
        if qid == "bq_table":
            own = str(state.get("last_user_text") or "")
            if _picked_try_out(turn_ans, own):
                state["intake_answers"] = answers
                return _try_out(state)
            if low == TRY_OUT_OPTION.lower():
                # Read as the option, but not picked: the user's words count.
                turn_ans = own.strip()
            m = spec_lib.TABLE_SEARCH_RE.search(turn_ans)
            if m:
                answers["table"] = m.group(1)
            else:
                # Not a table name: say so; the question is asked again.
                routing.reply(
                    state,
                    f"`{turn_ans}` is not a BigQuery table name; it must "
                    "look like `project.dataset.table`.",
                )
        elif qid == "target":
            answers["target"] = turn_ans.split()[0]
        elif qid == "date":
            answers["date"] = turn_ans.split()[0]
        elif qid == "series":
            answers["series"] = (
                "" if low.startswith("none") else turn_ans.split()[0]
            )
            answers["top_n"] = 20
        elif qid == "frequency":
            if low.startswith("d") or "daily" in low:
                answers["frequency"] = "D"
            elif low.startswith("m") or "monthly" in low:
                answers["frequency"] = "M"
            else:
                answers["frequency"] = "W"
        elif qid == "horizon":
            m = HORIZON_INT_RE.search(turn_ans)
            answers["horizon"] = int(m.group(1)) if m else 8
        elif qid == "under_penalty":
            if "stockout" in low or "2.0" in low or "higher" in low:
                answers["under_penalty"] = 2.0
            elif "overstock" in low or "0.5" in low or "lower" in low:
                answers["under_penalty"] = 0.5
            else:
                answers["under_penalty"] = 1.0
        elif qid == "timesfm_version":
            answers["timesfm_version"] = "3.0" if "3.0" in low else "2.5"
        elif qid == "recap":
            if "start over" in low or "reset" in low:
                state["intake_answers"] = {}
                state["intake_preview"] = None
                answers = {}
            elif "change" in low:
                m_h = HORIZON_INT_RE.search(turn_ans)
                if m_h:
                    answers["horizon"] = int(m_h.group(1))
                else:
                    answers.pop("frequency", None)
                    answers.pop("horizon", None)
                answers.pop("confirmed", None)
            else:
                answers["confirmed"] = True

    state["intake_answers"] = answers

    # Step 1: BigQuery table (or the try-out on public data)
    if answers.get("table"):
        opened = _preview_source(answers, state)
        if opened.get("preview_error") and not opened["targets"]:
            # The table could not be read: say why and ask for it again,
            # instead of offering column names it does not have.
            routing.reply(state, opened["preview_error"])
            answers.pop("table")
            state["intake_answers"] = answers
            state["intake_preview"] = None

    if not answers.get("table"):
        if qid != "bq_table":  # not when the question is asked again
            routing.reply(state, WELCOME)
        return _ask(
            state,
            "bq_table",
            TABLE_QUESTION,
            [TRY_OUT_OPTION],
            strict_options=False,
        )

    preview = _preview_source(answers, state)

    # Step 2: Target column
    if "target" not in answers:
        targets = preview.get("targets") or ["weekly_sales"]
        return _ask(
            state,
            "target",
            "Which column is the target value you want to forecast?",
            targets,
            strict_options=False,
        )

    # Step 3: Date column
    if "date" not in answers:
        dates = preview.get("dates") or ["date"]
        return _ask(
            state,
            "date",
            "Which column contains the date or timestamp?",
            dates,
            strict_options=False,
        )

    # Step 4: Series ID column
    if "series" not in answers:
        series_opts = [
            f"{col} (top 20 series)"
            for col in (preview.get("series") or ["store_id"])
        ]
        series_opts.append("None (forecast a single aggregate total)")
        return _ask(
            state,
            "series",
            "Which column identifies each individual series (store, county, product)?",
            series_opts,
            strict_options=False,
        )

    # Step 5: Frequency
    if "frequency" not in answers:
        return _ask(
            state,
            "frequency",
            "What time frequency should the forecast use?",
            [
                "W (Weekly)",
                "D (Daily)",
                "M (Monthly)",
            ],
            strict_options=True,
        )

    # Step 6: Horizon
    if "horizon" not in answers:
        freq = answers.get("frequency", "W")
        unit = {"W": "weeks", "D": "days", "M": "months"}.get(freq, "periods")
        return _ask(
            state,
            "horizon",
            f"How many {unit} ahead would you like to forecast?",
            [
                f"8 {unit}",
                f"4 {unit}",
                f"12 {unit}",
            ],
            strict_options=False,
            free_number=True,
        )

    # Step 7: Loss asymmetry
    if "under_penalty" not in answers:
        return _ask(
            state,
            "under_penalty",
            "How should we weigh under-forecasting (stockouts) vs over-forecasting (overstock)?",
            [
                "Balanced (1.0 - equal weight)",
                "Stockout costs 2x more (2.0 - prefer higher forecast)",
                "Overstock costs 2x more (0.5 - prefer conservative forecast)",
            ],
            strict_options=True,
        )

    # Step 8: TimesFM version (when the deployment has more than one: a
    # version it cannot load is never offered)
    cfg = settings.get()
    if "timesfm_version" not in answers and len(cfg.timesfm_versions) > 1:
        return _ask(
            state,
            "timesfm_version",
            "Which TimesFM model version should we run?",
            [
                f"{v} ({VERSION_NOTES[v]}"
                f"{' - default' if v == cfg.timesfm_default_version else ''})"
                for v in cfg.timesfm_versions
            ],
            strict_options=True,
        )

    # Step 9: Recap & confirmation
    if not answers.get("confirmed"):
        return _ask_recap(state, answers)

    return save_spec(answers, state)


def _ask_recap(state: Any, answers: dict[str, Any]) -> Event:
    """Shows the setup summary and asks whether to run it."""
    recap_text = (
        "**Forecast setup summary:**\n"
        f"- **Source:** bigquery (`{answers.get('table')}`)\n"
        f"- **Target:** `{answers.get('target')}` by `{answers.get('date')}`\n"
        f"- **Series:** `{answers.get('series') or 'aggregate total'}`\n"
        f"- **Frequency & Horizon:** `{answers.get('frequency', 'W')}`, {answers.get('horizon', 8)} periods ahead\n"
        "- **Covariates:** `none`\n"
        f"- **Under-forecast penalty:** `{answers.get('under_penalty', 1.0)}`\n"
        "- **Backtest window:** chosen next, once the data is loaded; "
        "each choice is quality-checked against your data\n\n"
        "Ready to check data quality and run the forecast?"
    )
    return _ask(
        state,
        "recap",
        recap_text,
        [
            "Run forecast now",
            "Change horizon or frequency",
            "Start over",
        ],
        strict_options=True,
    )
