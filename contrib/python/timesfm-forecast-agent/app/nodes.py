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

"""Function nodes of the forecasting workflow.

Nodes append lines to the turn's reply buffer in session state; `say` emits
them as the turn's single model message.
"""

from __future__ import annotations

import collections
import logging
import threading
from typing import Any

import pandas as pd
from google.adk import Context, Event
from google.genai import types

from . import routing, settings
from .core import backtest, runs, setups, timesfm_model
from .core import bigquery as bq_lib
from .core import data as data_lib
from .core import quality as quality_lib
from .core import snapshot as snapshot_lib
from .core import spec as spec_lib
from .routing import Route as R

logger = logging.getLogger(__name__)

REPLY_KEY = routing.REPLY_KEY
BIGQUERY_PROBE_TIMEOUT_S = 20

# The panels loaded last, keyed by data fingerprint, so a forecast does not
# read its data back from storage. Nodes run in worker threads (see
# app/agent.py), hence the lock; the size is bounded so memory is too.
PANEL_CACHE_SIZE = 8
_PanelEntry = tuple[pd.DataFrame, dict[str, Any], str]
_PANEL_CACHE: collections.OrderedDict[str, _PanelEntry] = (
    collections.OrderedDict()
)
_PANEL_LOCK = threading.Lock()


def _cache_panel(fingerprint: str, entry: _PanelEntry) -> None:
    with _PANEL_LOCK:
        _PANEL_CACHE[fingerprint] = entry
        _PANEL_CACHE.move_to_end(fingerprint)
        while len(_PANEL_CACHE) > PANEL_CACHE_SIZE:
            _PANEL_CACHE.popitem(last=False)


def _cached_panel(fingerprint: str) -> _PanelEntry | None:
    with _PANEL_LOCK:
        entry = _PANEL_CACHE.get(fingerprint)
        if entry is not None:
            _PANEL_CACHE.move_to_end(fingerprint)
        return entry


def _user_id(ctx: Any) -> str:
    """Whose saved setups this turn reads and writes."""
    return str(getattr(ctx, "user_id", None) or "default")


def reply(state: Any, text: str) -> None:
    """Adds one paragraph to this turn's reply buffer."""
    routing.reply(state, text)


def _timesfm_line(versions: tuple[str, ...]) -> tuple[bool, str]:
    if not versions:
        return False, "TimesFM: not configured (TIMESFM_VERSIONS)."
    problem = timesfm_model.install_problem()
    if problem:
        return False, f"TimesFM: not usable. {problem}"
    return (
        True,
        "TimesFM: runs in this process on CPU (TimesFM "
        f"{', '.join(versions)}). The first forecast loads the model.",
    )


def _bigquery_line(project: str | None) -> tuple[bool, str]:
    if not project:
        return False, "BigQuery: not checked (GOOGLE_CLOUD_PROJECT is not set)."
    try:
        from google.cloud import bigquery

        client = bigquery.Client(project=project)
        job = client.query(
            "SELECT 1",
            job_config=bigquery.QueryJobConfig(dry_run=True),
            timeout=BIGQUERY_PROBE_TIMEOUT_S,
        )
        del job
    except Exception as exc:  # pylint: disable=broad-except
        logger.warning("BigQuery check failed in project %s: %r", project, exc)
        return (
            False,
            f"BigQuery: cannot run queries in {project} "
            f"({routing.error_text(exc)}).",
        )
    return True, f"BigQuery: queries can run in project {project}."


def _build_setups_prompt(
    state: Any, bucket: str | None, user_id: str
) -> list[str]:
    """Shows the `setup_choice` menu: a new forecast, or one of the user's
    saved setups. Sets the stage with it, so the menu's numbers are read as
    its choices."""
    routing.to_setup_choice(state)
    try:
        items = setups.list_setups(bucket or "local", user_id)
    except Exception as exc:  # pylint: disable=broad-except
        logger.warning("Could not list the saved setups: %r", exc)
        reply(
            state,
            f"The saved setups could not be read: {routing.error_text(exc)}",
        )
        items = []
    names = [str(item["name"]) for item in items if item.get("name")]
    state["setup_names"] = names
    options = ["Start a new forecast"]
    for item in items:
        options.append(f"Run saved setup: {item['name']}")
    prompt = "How would you like to begin?\n" + "\n".join(
        f"  {i + 1}. {opt}" for i, opt in enumerate(options)
    )
    state["pending_question"] = {
        "id": "setup_choice",
        "text": "How would you like to begin?",
        "options": options,
        "strict_options": False,
    }
    reply(state, prompt)
    return names


def check_setup(node_input: Any, ctx: Context) -> Event:
    """Reports what is configured and reachable."""
    del node_input
    cfg = settings.get()
    lines = ["Setup check:"]
    if cfg.problems:
        lines.append(f"- Configuration: {len(cfg.problems)} problem(s).")
        lines.extend(f"  - {p}" for p in cfg.problems)
    else:
        lines.append("- Configuration: complete.")
    if settings.stand_in_for("the TimesFM and BigQuery checks of the setup"):
        # Skipped checks pass, and say that they were skipped: nothing here
        # was found to work.
        timesfm_ok, timesfm_text = (
            True,
            "TimesFM: not checked (TFA_FAKE_BACKENDS=true puts a test "
            "stand-in in its place).",
        )
        bigquery_ok, bigquery_text = (
            True,
            "BigQuery: not checked (TFA_FAKE_BACKENDS=true skips this "
            "check; BigQuery itself is not faked).",
        )
    else:
        timesfm_ok, timesfm_text = _timesfm_line(cfg.timesfm_versions)
        bigquery_ok, bigquery_text = _bigquery_line(cfg.project)
    lines += [f"- {timesfm_text}", f"- {bigquery_text}"]
    ok = not cfg.problems and timesfm_ok and bigquery_ok
    ctx.state["setup_ok"] = ok
    reply(ctx.state, "\n".join(lines))
    if ok:
        _build_setups_prompt(ctx.state, cfg.bucket, _user_id(ctx))
    return Event(output={"setup_ok": ok})


def show_setups(node_input: Any, ctx: Context) -> Event:
    """Lists saved forecast setups and offers starting a new forecast."""
    del node_input
    cfg = settings.get()
    names = _build_setups_prompt(ctx.state, cfg.bucket, _user_id(ctx))
    return Event(output={"setups": names})


def _unsupported_setup_text(name: str, source_type: str) -> str:
    """Why a setup saved for a source type that no longer exists is refused."""
    return (
        f"Saved setup **{name}** was made for a `{source_type}` data source. "
        "This version reads BigQuery tables only, so the setup cannot be "
        "used. Start a new forecast on a BigQuery table instead."
    )


def _load_saved(
    bucket: str, name: str, user_id: str, defaults: dict
) -> tuple[dict[str, Any] | None, dict[str, Any] | None, str]:
    """(record, spec, why not) of a saved setup: the spec is None, with the
    reason in words, when the setup is missing or cannot be used."""
    try:
        record = setups.load_setup(bucket, name, user_id) if name else None
    except Exception as exc:  # pylint: disable=broad-except
        logger.warning("Could not read the saved setup %r: %r", name, exc)
        return (
            None,
            None,
            f"Saved setup {name!r} could not be read: "
            f"{routing.error_text(exc)}",
        )
    if record is None:
        return None, None, f"Saved setup {name!r} was not found."
    unsupported = setups.unsupported_source(record)
    if unsupported:
        return (
            record,
            None,
            _unsupported_setup_text(record["name"], unsupported),
        )
    try:
        return record, setups.build_spec(record, defaults=defaults), ""
    except spec_lib.SpecError as exc:
        return (
            record,
            None,
            f"Saved setup **{record['name']}** cannot be used: {exc}",
        )


def load_setup(node_input: Any, ctx: Context) -> Event:
    """Loads a saved setup by name and transitions to `prepare_data`."""
    del node_input
    cfg = settings.get()
    state = ctx.state
    user_id = _user_id(ctx)
    name = str(state.get("load_setup_name") or "").strip()
    record, spec, why_not = _load_saved(
        cfg.bucket or "local", name, user_id, cfg.spec_defaults()
    )
    if record is None or spec is None:
        reply(state, why_not)
        _build_setups_prompt(state, cfg.bucket, user_id)
        return Event(route=R.ASK, output={"loaded": False, "name": name})

    state["spec"] = spec
    state["saved_setup"] = {
        "name": record["name"],
        "is_rerun": True,
        # The run is added to the setup's history while the setup is run as
        # it was saved.
        "spec_hash": routing.spec_hash(spec),
    }
    if record.get("last_run_id"):
        state["previous_run"] = {
            "run_id": record.get("last_run_id", ""),
            "data_end": record.get("last_data_end", ""),
            "forecast_uri": record.get("last_forecast_uri", ""),
        }
    state["pending_question"] = None
    state["stage"] = "data"
    reply(
        state,
        f"Loaded saved setup **{record['name']}** ({setups.source_summary(spec)}).",
    )
    return Event(route=R.OK, output={"loaded": True, "name": record["name"]})


def _format_scan_card(est_bytes: int, spec: dict[str, Any]) -> str:
    gb = est_bytes / 1e9
    cost_usd = (est_bytes / 1e12) * 6.25
    table = (spec.get("data_source") or {}).get("table") or "BigQuery table"
    return (
        "**BigQuery scan approval required:**\n"
        f"- **Table:** `{table}`\n"
        f"- **Estimated scan:** {gb:.2f} GB ({est_bytes:,} bytes)\n"
        f"- **Estimated on-demand cost:** ~${cost_usd:.4f} USD\n\n"
        "Reply **yes** (approve) to run this query or **no** (decline) to change filters."
    )


def prepare_data(node_input: Any, ctx: Context) -> Event:
    """Builds or reuses the data snapshot and runs the quality gate."""
    del node_input
    cfg = settings.get()
    state = ctx.state
    spec = state.get("spec")
    if not isinstance(spec, dict):
        state["stage"] = "intake"
        reply(state, "No forecast specification is active yet.")
        return Event(route=R.ASK, output={"error": "missing_spec"})

    # The approval record names the estimate the user said yes to.
    approved = state.get(routing.APPROVED_KEY)
    approved_bytes = (
        int(approved.get("estimated_bytes") or 0)
        if isinstance(approved, dict)
        and routing.take_approval(state, "scan", spec)
        else None
    )

    ds = spec.get("data_source") or {}
    src_type = ds.get("type")
    bucket = cfg.bucket or "local"
    # Suggestions from an earlier quality check no longer apply.
    state["warn_reframes"] = None

    try:
        if src_type == "bigquery":
            client = bq_lib.bq_client(cfg.project)
            table_id = str(ds.get("table") or "")
            marker = bq_lib.change_marker(client, table_id)
            key = snapshot_lib.source_key(spec, marker)
            # A storage error stops here, before any scan is paid for.
            snap_uri = snapshot_lib.find_by_source(bucket, key)

            if snap_uri is None:
                plan = bq_lib.plan_bigquery(spec, client, location=None)
                est = int(plan.get("bytes") or plan.get("estimated_bytes") or 0)
                cap = cfg.scan_cap_bytes(spec)
                # No cap, or a cap that is not a positive size, lets no scan
                # run (BigQuery reads maximum_bytes_billed=0 as no limit).
                if cap is None or cap <= 0 or est > cap:
                    gb = est / 1e9
                    cap_gb = (cap or 0) / 1e9
                    reframes = bq_lib.over_cap_reframe(
                        spec, gb, max_cap_gb=(cfg.bq_max_bytes or 0) / 1e9
                    )
                    opts = [
                        r.get("label") or r.get("action") or str(r)
                        for r in reframes
                    ] or ["Use a later start date (2023-01-01)"]
                    reframe_changes = [r.get("changes") or {} for r in reframes]
                    if "Start over" not in opts:
                        opts.append("Start over")
                        reframe_changes.append({})
                    why = (
                        f"estimated {gb:.2f} GB exceeds the {cap_gb:.2f} GB cap."
                        if cap
                        else "the scan cap is not a positive size, so no "
                        "scan may run."
                    )
                    state["pending_question"] = {
                        "id": "over_cap",
                        "text": f"Query scan ({gb:.2f} GB) exceeds cap ({cap_gb:.2f} GB).",
                        "options": opts,
                        "reframe_changes": reframe_changes,
                        "strict_options": False,
                    }
                    reply(
                        state,
                        f"**BigQuery scan refused:** {why}\n"
                        "Suggested adjustments:\n"
                        + "\n".join(
                            f"  {i + 1}. {opt}" for i, opt in enumerate(opts)
                        ),
                    )
                    return Event(
                        route=R.ASK,
                        output={"over_cap": True, "estimated_bytes": est},
                    )
                # Ask before every scan. Only a deployment that sets
                # BQ_AUTO_APPROVE_BYTES above 0 lets a scan estimated at or
                # below that size run without asking. A yes covers the
                # estimate it was given for: a larger one is asked again.
                auto_approve = cfg.bq_auto_approve_bytes
                approved_scan = (
                    approved_bytes is not None and est <= approved_bytes
                )
                if not approved_scan and not (
                    auto_approve and est <= auto_approve
                ):
                    state["scan"] = {
                        "estimated_bytes": est,
                        "approved": False,
                    }
                    if approved_bytes is not None:
                        reply(
                            state,
                            "The scan estimate has grown since you approved "
                            f"it (it was {approved_bytes / 1e9:.2f} GB), so "
                            "I am asking again.",
                        )
                    routing.ask_approval(
                        state,
                        "scan",
                        _format_scan_card(est, spec),
                        spec,
                        estimated_bytes=est,
                    )
                    return Event(
                        route=R.ASK,
                        output={"gate": "scan", "estimated_bytes": est},
                    )
                state["scan"] = {"estimated_bytes": est, "approved": True}
                # The job's own limit is the lower of the deployment's cap
                # and the setup's, like the estimate check above.
                plan["cap_gb"] = cap / 1e9
                long_df, raw_stats = bq_lib.run_bigquery(
                    spec, client, plan, location=None
                )
                panel = data_lib.to_panel(long_df, spec, raw_stats)
                meta = snapshot_lib.build_meta(panel, spec)
                meta["stats"] = raw_stats
                try:
                    snap_uri = snapshot_lib.write(bucket, panel, meta, key=key)
                except Exception as write_exc:
                    logger.warning(
                        "Could not save the data snapshot to %s: %s",
                        bucket,
                        write_exc,
                    )
                    # Not saved: the data lives in this process only.
                    snap_uri = None
            else:
                panel, meta = snapshot_lib.load(snap_uri)
                raw_stats = meta.get("stats") or {}
        else:
            # Only reachable with a setup from an earlier version left in the
            # session: there is no other source to read.
            raise data_lib.DataError(
                f"the setup names a `{src_type}` data source, and this "
                "version reads BigQuery tables only"
            )
    except Exception as exc:
        # Keep the setup (with any changes already made) and offer to retry;
        # going back to the intake answers would undo those changes.
        logger.warning("Could not load the data of the setup: %r", exc)
        text = routing.error_text(exc)
        state["stage"] = "data"
        state["pending_question"] = {
            "id": "load_error",
            "text": "The data could not be loaded.",
            "options": ["Try again", "Start over"],
            "reframe_changes": [{}, {}],
            "strict_options": False,
        }
        hint = (
            " If the agent runs in a container, refresh the credentials file "
            "mounted into it."
            if "sign-in" in text
            else ""
        )
        reply(
            state,
            f"**Could not load data source:** {text}{hint}\n\n"
            "Reply **try again** once it is fixed, describe a change to the "
            "setup, or say **start over**.",
        )
        return Event(route=R.ASK, output={"error": text})

    q_report = quality_lib.run_checks(panel, spec, raw_stats)
    q_summary, q_md = quality_lib.render_report(q_report)
    fp = str(meta["fingerprint"])
    _cache_panel(fp, (panel, meta, q_md))

    state["snapshot"] = {
        "uri": snap_uri,
        "fingerprint": fp,
        "source_key": key,
        "n_series": int(meta.get("n_series") or 1),
        "n_rows": len(panel),
        "data_end": str(meta.get("last_ds") or ""),
    }
    state["quality"] = q_summary
    verdict = str(q_report.get("verdict") or "GO").upper()
    reframe_items = [
        r
        for _, _, items in quality_lib.grouped_reframes(q_report)
        for r in items
    ]

    # Last intake question, asked once the data is loaded: how far back to
    # test, with the quality check run for every choice. Skipped when every
    # choice stops for another reason; that STOP and its fixes come first.
    if state.get("ask_test_window"):
        choices = quality_lib.check_test_windows(panel, spec, raw_stats)
        if any(c["verdict"] != "STOP" for c in choices):
            return _ask_test_window(state, spec, meta, choices, reframe_items)

    if verdict == "GO":
        state["stage"] = "forecast_running"
        reply(
            state,
            f"Data quality gate: **{verdict}** — {meta.get('n_series', 1)} series, "
            f"{len(panel)} rows (through {meta.get('last_ds') or 'latest'}).",
        )
        return Event(route=R.GO, output=q_summary)

    if verdict == "WARN":
        state["stage"] = "quality_warn"
        # Kept so a typed suggestion ("Drop the negative rows ...") applies
        # with its exact changes; not numbered, since 1 and 2 mean yes and no.
        state["warn_reframes"] = {
            "options": [r.get("action") or str(r) for r in reframe_items],
            "changes": [r.get("changes") or {} for r in reframe_items],
        }
        card = (
            f"**Data quality warning (WARN):**\n{q_md}\n\n"
            "Reply **yes** (approve) to continue with the forecast, **no** "
            "(decline) to adjust the setup, or type one of the changes above."
        )
        routing.ask_approval(state, "quality_warn", card, spec)
        return Event(route=R.ASK, output=q_summary)

    # STOP verdict: offer the changes that clear it (or only starting over).
    state["stage"] = "data"
    reframe_opts = [
        r.get("label") or r.get("action") or str(r) for r in reframe_items
    ]
    reframe_changes = [r.get("changes") or {} for r in reframe_items]
    if "Start over" not in reframe_opts:
        reframe_opts.append("Start over")
        reframe_changes.append({})
    state["pending_question"] = {
        "id": "stop_reframe",
        "text": "Data quality check stopped (STOP). Pick an adjustment:",
        "options": reframe_opts,
        "reframe_changes": reframe_changes,
        "strict_options": False,
    }
    reply(
        state,
        f"**Data quality check stopped (STOP):**\n{q_md}\n\n"
        "Suggested adjustments:\n"
        + "\n".join(f"  {i + 1}. {opt}" for i, opt in enumerate(reframe_opts)),
    )
    return Event(route=R.ASK, output=q_summary)


def _window_label(
    choice: dict[str, Any], unit: tuple[str, str], common: set
) -> str:
    """One test-window choice with its quality verdict: '52 weeks (a year): GO'."""
    n = choice["periods"]
    tags = [
        t for t in (choice["hint"], "default" if choice["default"] else "") if t
    ]
    head = f"{n} {unit[0] if n == 1 else unit[1]}"
    if tags:
        head += f" ({', '.join(tags)})"
    notes = []
    for name, level in choice["problems"]:
        if (name, level) in common:
            continue  # said once for every choice
        if name == "history_length" and level == "STOP":
            notes.append(f"needs {choice['needs']} {unit[1]} of history")
        else:
            notes.append(f"{quality_lib.check_title(name)} ({level})")
    return f"{head}: {choice['verdict']}" + (
        f", {'; '.join(notes)}" if notes else ""
    )


def _ask_test_window(
    state: Any,
    spec: dict[str, Any],
    meta: dict[str, Any],
    choices: list[dict[str, Any]],
    reframe_items: list[dict[str, Any]],
) -> Event:
    """Asks how far back to test, each choice quality-checked on the data."""
    freq = (spec.get("aggregation") or {}).get("frequency")
    unit = (
        ("period", "periods")
        if freq is None
        else quality_lib.UNITS.get(freq, ("period", "periods"))
    )
    common = set.intersection(*(set(c["problems"]) for c in choices))
    labels = [_window_label(c, unit, common) for c in choices]
    state["stage"] = "data"
    state["pending_question"] = {
        "id": "test_window",
        "text": "How far back should the forecast be tested?",
        "options": labels,
        "option_values": [c["periods"] for c in choices],
        "option_verdicts": [c["verdict"] for c in choices],
        "free_number": True,
        "strict_options": False,
    }
    # A typed change to the setup ("drop the negatives") is applied too.
    state["warn_reframes"] = {
        "options": [r.get("action") or str(r) for r in reframe_items],
        "changes": [r.get("changes") or {} for r in reframe_items],
    }
    common_txt = ""
    if common:
        common_txt = (
            " Every choice has: "
            + ", ".join(
                f"{quality_lib.check_title(name)} ({level})"
                for name, level in sorted(common)
            )
            + ", which you can also fix by describing a change."
        )
    n_cutoffs = int((spec.get("evaluation") or {}).get("n_cutoffs") or 6)
    reply(
        state,
        f"Data loaded: {meta.get('n_series')} series, {choices[0]['history']} "
        f"{unit[1]} of history ({meta.get('first_ds')} to {meta.get('last_ds')}).\n\n"
        f"How far back should the forecast be tested? The last N {unit[1]} are "
        "held back as a final test the models never see, and the rolling "
        f"backtest adds {n_cutoffs} earlier test points. I ran the quality "
        f"check for each choice.{common_txt}\n"
        + routing.numbered(labels)
        + f"\n\nOr type another number of {unit[1]}.",
    )
    return Event(route=R.ASK, output={"question_id": "test_window"})


def check_test_window(
    state: Any, spec: dict[str, Any], periods: int
) -> dict[str, Any] | None:
    """Quality check of one test window on the data loaded for `spec`.

    None when that data is no longer available (the window is then not
    checked until the forecast's own quality check).
    """
    snap = state.get("snapshot") or {}
    cached = _cached_panel(str(snap.get("fingerprint") or ""))
    if cached is not None:
        panel, meta, _ = cached
    elif snap.get("uri"):
        try:
            panel, meta = snapshot_lib.load(str(snap["uri"]))
        except Exception as exc:  # pylint: disable=broad-except
            # Storage or a damaged file: whatever keeps the data from
            # loading, the forecast's own quality check still covers the
            # window.
            logger.warning(
                "Could not load %s to check a test window: %r",
                snap["uri"],
                exc,
            )
            return None
    else:
        return None
    raw_stats = meta.get("stats") or {}
    return quality_lib.check_test_windows(panel, spec, raw_stats, [periods])[0]


def resume_gate(node_input: Any, ctx: Context) -> Event:
    """Consumes a pending approval gate and routes to the gated stage."""
    del node_input
    state = ctx.state
    gate = state.get(routing.GATE_KEY)
    if not isinstance(gate, dict) or not gate.get("gate"):
        reply(state, "There is no pending approval gate to resume.")
        return Event(route=R.ASK, output={"resumed": None})

    gate_name = str(gate["gate"])
    state[routing.GATE_KEY] = None

    if gate_name == "scan":
        state[routing.APPROVED_KEY] = gate  # taken by prepare_data
        state["stage"] = "data"
        reply(state, "BigQuery scan approved.")
        return Event(route=R.DATA, output={"resumed": "scan"})
    state[routing.APPROVED_KEY] = None
    if gate_name == "quality_warn":
        state["warn_reframes"] = None
        state["stage"] = "forecast_running"
        reply(
            state,
            "Quality warning accepted. Proceeding to forecast and baselines.",
        )
        return Event(route=R.FORECAST, output={"resumed": "quality_warn"})

    reply(state, f"Unknown approval gate {gate_name!r}.")
    return Event(route=R.ASK, output={"resumed": None})


def decline_gate(node_input: Any, ctx: Context) -> Event:
    """Clears a declined gate and explains what happens instead."""
    del node_input
    state = ctx.state
    gate = state.get(routing.GATE_KEY) or {}
    gate_name = str(gate.get("gate") or "approval")
    state[routing.GATE_KEY] = None
    state[routing.APPROVED_KEY] = None

    state["stage"] = "intake"
    intake_answers = dict(state.get("intake_answers") or {})
    intake_answers.pop("confirmed", None)
    state["intake_answers"] = intake_answers
    opts, changes = _decline_choices(state, gate_name)
    state["warn_reframes"] = None  # now in the pending question
    state["pending_question"] = {
        "id": "reframe",
        "text": f"Declined `{gate_name}`. What would you like to change?",
        "options": opts,
        "reframe_changes": changes,
        "strict_options": False,
    }
    reply(
        state,
        f"Declined `{gate_name}`. Pick an adjustment or describe one:\n"
        + routing.numbered(opts),
    )
    return Event(output={"declined": gate_name})


def _decline_choices(
    state: Any, gate_name: str
) -> tuple[list[str], list[dict[str, Any]]]:
    """Changes to offer after a declined gate, each one a real change."""
    warn = state.get("warn_reframes") or {}
    if gate_name == "quality_warn" and warn.get("options"):
        # The quality check's own suggestions fit the warning best.
        opts = list(warn["options"])
        changes = list(warn.get("changes") or [{} for _ in opts])
    else:
        spec = state.get("spec") or {}
        horizon = int(spec.get("horizon") or 1)
        freq = (spec.get("aggregation") or {}).get("frequency")
        opts, changes = [], []
        if horizon > 1:
            opts.append(f"Shorten horizon to {horizon // 2}")
            changes.append({"horizon": horizon // 2})
        coarser = (
            None
            if freq is None
            else {"D": ("W", "weekly"), "W": ("M", "monthly")}.get(freq)
        )
        if coarser:
            opts.append(f"Switch to {coarser[1]} ({coarser[0]})")
            changes.append({"aggregation.frequency": coarser[0]})
        opts.append("Use a later start date (2023-01-01)")
        changes.append({"data_source.start_date": "2023-01-01"})
    opts.append("Start over")
    changes.append({})
    return opts, changes


def _fake_forecaster():
    """Lightweight deterministic forecaster used only when TFA_FAKE_BACKENDS=true."""
    import numpy as np

    class _Fake:
        def forecast(
            self,
            series_list,
            horizon,
            freq="W",
            quantiles=None,
            covariates=None,
            **kwargs,
        ):
            del freq, quantiles, covariates, kwargs
            means = []
            quants = []
            for s in series_list:
                arr = np.asarray(s, dtype=float)
                last = float(arr[-1]) if len(arr) else 100.0
                m = np.full(horizon, last, dtype=float)
                means.append(m)
                q_row = np.column_stack(
                    [m * (0.8 + 0.05 * i) for i in range(9)]
                )
                quants.append(q_row)
            return {
                "mean": np.asarray(means),
                "quantiles": np.asarray(quants),
            }

        def forecast_with_covariates(
            self,
            inputs,
            horizon=None,
            **kwargs,
        ):
            h = int(horizon or kwargs.get("max_horizon") or 4)
            return self.forecast(inputs, h)

    return _Fake()


def _run_forecast(
    cfg: settings.Settings,
    spec: dict[str, Any],
    snap: dict[str, Any],
    bucket: str,
    run_id: str,
) -> tuple[dict[str, Any], str]:
    """Runs TimesFM and the baselines on the loaded data and saves the
    outputs. Returns (result, TimesFM version)."""
    fp = str(snap.get("fingerprint") or "")
    runs.save_run_inputs(
        bucket=bucket,
        run_id=run_id,
        spec=spec,
        snapshot_uri=str(snap.get("uri") or ""),
        fingerprint=fp,
    )

    cached = _cached_panel(fp)
    if cached is not None:
        panel, meta, q_md = cached
    elif snap.get("uri"):
        panel, meta = snapshot_lib.load(str(snap["uri"]))
        q_md = ""
    else:
        raise data_lib.DataError(
            "the loaded data is no longer in memory and was not saved, so "
            "it has to be loaded again"
        )

    version = str(
        (spec.get("timesfm") or {}).get("version")
        or cfg.timesfm_default_version
        or ""
    )
    if not version:
        raise data_lib.DataError(
            "the setup names no TimesFM version and TIMESFM_DEFAULT_VERSION "
            "is not set"
        )
    forecaster: Any
    if settings.stand_in_for("TimesFM"):
        forecaster = _fake_forecaster()
    else:
        # The setup's model settings, as the backtest reads them.
        opts = backtest.options(spec, meta, int(meta.get("n_periods") or 0))
        try:
            forecaster = timesfm_model.load_forecaster(
                version,
                {
                    **cfg.timesfm_settings(),
                    "max_horizon": max(int(spec.get("horizon") or 4), 52),
                    "max_context": opts["max_context"],
                    "batch_size": opts["batch_size"],
                    "allow_negative": opts["allow_negative"],
                    "xreg_mode": opts["xreg_mode"],
                },
            )
        except ValueError as exc:
            # No weights are read yet: what the loader refuses here (a
            # version this deployment does not load, a setting out of
            # range) it says in words meant for the user.
            raise data_lib.DataError(str(exc)) from exc

    runs.write_status(
        bucket,
        run_id,
        "running",
        "backtest",
        50,
        "Running TimesFM and baselines",
    )
    result = backtest.run(
        panel, meta, spec, forecaster, log=lambda *_a, **_k: None
    )
    if q_md:
        result["quality_report_md"] = q_md
    runs.save_outputs(bucket, run_id, result)
    runs.write_status(bucket, run_id, "done", "done", 100, "Forecast complete")
    return result, version


def _forecast_failed(
    state: Any, bucket: str, run_id: str, exc: Exception
) -> Event:
    """Records a failed run and brings the conversation back to the data
    step, where the setup can be run again or changed. The log gets the
    error itself; the chat, the status file and the event get
    `routing.error_text`."""
    logger.exception("Forecast run %s failed", run_id)
    text = routing.error_text(exc)
    try:
        runs.write_status(bucket, run_id, "failed", "failed", 0, text)
    except Exception as status_exc:  # pylint: disable=broad-except
        logger.warning(
            "Could not record the failed run %s: %s", run_id, status_exc
        )
    state["stage"] = "data"
    state["pending_question"] = {
        "id": "forecast_error",
        "text": "The forecast run failed.",
        "options": ["Try again", "Start over"],
        "reframe_changes": [{}, {}],
        "strict_options": False,
    }
    reply(
        state,
        f"**The forecast run failed:** {text}\n\n"
        "Reply **try again** once it is fixed, describe a change to the "
        "setup, or say **start over**.",
    )
    return Event(output={"run_id": run_id, "error": text})


def start_forecast(node_input: Any, ctx: Context) -> Event:
    """Computes run_id, executes the TimesFM + baseline backtest, and records results."""
    del node_input
    cfg = settings.get()
    state = ctx.state
    spec = state.get("spec") or {}
    snap = state.get("snapshot") or {}
    fp = str(snap.get("fingerprint") or "")
    bucket = cfg.bucket or "local"

    run_id = runs.compute_run_id(spec, fp)
    state["run_id"] = run_id
    try:
        result, version = _run_forecast(cfg, spec, snap, bucket, run_id)
    except Exception as exc:  # pylint: disable=broad-except
        # Whatever failed (the model, storage, the backtest), the run is
        # marked failed and the chat is not left at "running".
        return _forecast_failed(state, bucket, run_id, exc)

    frames = result.get("frames") or {}
    fc_df = frames.get("forecast")
    if fc_df is None:
        fc_df = frames.get("forecast.csv")
    if fc_df is None:
        fc_df = result.get("forecast")

    # Session state must stay JSON: only the scores go in it. The report
    # reads the prediction tables back from the run folder.
    state["run_outputs"] = {
        "scores": runs.to_jsonable(result.get("scores") or {}),
    }
    state["last_run_id"] = run_id  # kept when a new forecast starts
    state["stage"] = "forecast_done"

    saved = state.get("saved_setup") or {}
    if saved.get("is_rerun") and saved.get("spec_hash") == routing.spec_hash(
        spec
    ):
        # A saved setup, run again as it was saved: its history gets the run.
        try:
            setups.save_setup(
                bucket=bucket,
                name=str(saved.get("name") or ""),
                spec=spec,
                run_id=run_id,
                data_end=str(snap.get("data_end") or ""),
                forecast_uri=f"{runs.run_uri(bucket, run_id)}/forecast.csv",
                user_id=_user_id(ctx),
            )
        except Exception as exc:  # pylint: disable=broad-except
            logger.warning(
                "Could not add run %s to the saved setup %s: %s",
                run_id,
                saved.get("name"),
                exc,
            )

    scores = result.get("scores") or {}
    ft = (scores.get("final_test") or {}).get("summary") or {}
    tfm_wmape = (ft.get("timesfm") or {}).get("wmape")
    sn_wmape = (ft.get("seasonal_naive") or {}).get("wmape")
    tfm_str = (
        f"{tfm_wmape * 100:.1f}%"
        if isinstance(tfm_wmape, (int, float))
        else "n/a"
    )
    sn_str = (
        f"{sn_wmape * 100:.1f}%"
        if isinstance(sn_wmape, (int, float))
        else "n/a"
    )
    n_fc = len(fc_df) if fc_df is not None else 0

    reply(
        state,
        f"**Forecast run `{run_id}` finished** (inline execution):\n"
        f"- **TimesFM {version} final-test WMAPE:** {tfm_str} (Seasonal Naive: {sn_str})\n"
        f"- **Forecast rows written:** {n_fc}\n\n"
        "Reply **status** to build and view the full HTML/PDF executive report "
        "with number-checked reading.",
    )
    return Event(output={"run_id": run_id, "stage": "forecast_done"})


def run_status(node_input: Any, ctx: Context) -> Event:
    """Checks run progress; routes DONE to `build_report` when complete."""
    del node_input
    cfg = settings.get()
    state = ctx.state
    bucket = cfg.bucket or "local"

    # "status of <setup>" asks about that setup's last run, whichever run
    # this chat has open. The request is used once.
    target = str(state.get("status_target") or "").strip()
    state["status_target"] = None
    if target:
        record, spec, why_not = _load_saved(
            bucket, target, _user_id(ctx), cfg.spec_defaults()
        )
        if record is not None and spec is not None:
            if record.get("last_run_id"):
                state["run_id"] = str(record["last_run_id"])
                state["spec"] = spec
                # What the chat holds about its own run is not about this one.
                for key in (
                    "run_outputs",
                    "quality",
                    "previous_run",
                    "snapshot",
                ):
                    state[key] = None
            else:
                why_not = (
                    f"Saved setup **{record['name']}** has not been run yet."
                )
        if why_not:
            reply(state, why_not)
            return Event(route=R.RUNNING, output={"status": "none"})

    run_id = str(state.get("run_id") or "")
    if not run_id:
        last_run = str(state.get("last_run_id") or "")
        if last_run:
            # "new forecast" cleared the active run; the last one still exists.
            msg = (
                "The new setup has not been run yet. The last run in this "
                f"chat was `{last_run}`; say **saved setups** to rerun a "
                "saved setup."
            )
        else:
            msg = "No forecast run has been started yet."
        question = state.get("pending_question") or {}
        if state.get("stage") == "intake" and question.get("text"):
            msg += (
                "\n\nTo continue the new setup:\n"
                f"{question['text']}\n{routing.numbered(question.get('options') or [])}"
            )
        reply(state, msg)
        return Event(route=R.RUNNING, output={"status": "none"})

    status_doc = runs.read_status(bucket, run_id) or {}
    run_state = str(status_doc.get("state") or "")
    if run_state == "done" or state.get("stage") in (
        "forecast_done",
        "report_done",
    ):
        return Event(
            route=R.DONE,
            output={"run_id": run_id, "status": "done"},
        )

    pct = status_doc.get("percent", 0)
    phase = status_doc.get("phase", "running")
    msg = status_doc.get("message", "In progress")
    reply(
        state,
        f"Run `{run_id}` status: **{run_state or 'running'}** — {pct}% ({phase}: {msg}).",
    )
    return Event(
        route=R.RUNNING,
        output={"run_id": run_id, "status": run_state or "running"},
    )


def save_setup(node_input: Any, ctx: Context) -> Event:
    """Saves the current spec and latest run metadata as a named setup."""
    del node_input
    cfg = settings.get()
    state = ctx.state
    spec = state.get("spec")
    if not isinstance(spec, dict):
        reply(state, "There is no forecast setup to save yet.")
        return Event(output={"saved": False})

    raw_name = str(
        state.get("save_setup_name") or spec.get("name") or "forecast-setup"
    ).strip()
    slug = setups.slugify_name(raw_name, spec)
    snap = state.get("snapshot") or {}
    run_id = str(state.get("run_id") or "")
    bucket = cfg.bucket or "local"
    try:
        rec = setups.save_setup(
            bucket=bucket,
            name=slug,
            spec=spec,
            run_id=run_id,
            data_end=str(snap.get("data_end") or ""),
            forecast_uri=f"{runs.run_uri(bucket, run_id)}/forecast.csv"
            if run_id
            else "",
            user_id=_user_id(ctx),
        )
    except Exception as exc:  # pylint: disable=broad-except
        logger.warning("Could not save the setup %s: %r", slug, exc)
        reply(
            state,
            f"The setup could not be saved: {routing.error_text(exc)}",
        )
        return Event(output={"saved": False})
    state["saved_setup"] = {"name": rec["name"], "is_rerun": False}
    state["save_setup_name"] = None  # a later "save setup" picks its own name
    names = list(state.get("setup_names") or [])
    if rec["name"] not in names:
        names.append(rec["name"])
    state["setup_names"] = names
    reply(
        state,
        f"Saved setup as **`{rec['name']}`**. "
        f"You can re-run it anytime with **rerun {rec['name']}**.",
    )
    return Event(output={"saved": True, "name": rec["name"]})


def say(node_input: Any, ctx: Context) -> Event:
    """Emits this turn's reply as one model message and clears the buffer."""
    del node_input
    text = routing.take_reply(ctx.state)
    message = types.Content(role="model", parts=[types.Part(text=text)])
    return Event(message=message)
