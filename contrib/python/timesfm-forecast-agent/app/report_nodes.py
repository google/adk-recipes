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

"""Report workflow nodes: `build_report`, `check_reading`, `publish_report`, `deliver`.

The report pipeline:
1. `build_report` loads the run outputs and computes `exec_facts`.
2. `write_reading` (in `llm_nodes.py`) drafts the 3-5 sentence reading.
3. `check_reading` verifies every number in the reading against `exec_facts`,
   routing `retry` up to `READING_RETRY_LIMIT` times before falling back to
   `report.template_reading(exec_facts)`.
4. `publish_report` renders the self-contained HTML dashboard and multi-page PDF
   report, attaches both to the chat as artifacts, saves a copy in the run
   folder, and marks `stage = "report_done"`.
5. `deliver` emits the single user-facing model message with headline numbers,
   the baseline comparison scoreboard, the verified reading, where the report
   files are, and next-step options.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import threading
from typing import Any

import pandas as pd
from google.adk import Context, Event
from google.genai import types

from . import routing, settings
from .core import report, runs
from .core import spec as spec_lib
from .routing import Route as R

logger = logging.getLogger(__name__)


def reading_retry_limit() -> int:
    """Maximum retries when `write_reading` outputs numbers not in
    `exec_facts` (READING_RETRY_LIMIT; no retry while it is not set)."""
    return settings.get().reading_retry_limit or 0


_RunOutputs = tuple[dict[str, Any], pd.DataFrame, pd.DataFrame | None]

# The outputs build_report loaded, kept for publish_report of the same
# report so the run folder is read once. Nodes run in worker threads.
_LOADED: dict[str, _RunOutputs] = {}
_LOADED_LOCK = threading.Lock()
_LOADED_MAX = 4


def _load_run_outputs(state: Any, cfg: settings.Settings) -> _RunOutputs:
    """`(scores, forecast_df, final_test_df)` of the run, from its folder."""
    run_id = str(state.get("run_id") or "")
    if run_id:
        try:
            loaded = runs.load_outputs(cfg.bucket or "local", run_id)
        except Exception as exc:  # pylint: disable=broad-except
            logger.warning(
                "Could not read the outputs of run %s: %s", run_id, exc
            )
        else:
            return (
                loaded.get("scores") or {},
                loaded["forecast_df"],
                loaded.get("final_test_df"),
            )
    return (
        {},
        pd.DataFrame(columns=["series_id", "period", "point", "p10", "p90"]),
        None,
    )


def _keep_loaded(run_id: str, outputs: _RunOutputs) -> None:
    with _LOADED_LOCK:
        if len(_LOADED) >= _LOADED_MAX:
            _LOADED.clear()
        _LOADED[run_id] = outputs


def _take_loaded(run_id: str) -> _RunOutputs | None:
    with _LOADED_LOCK:
        return _LOADED.pop(run_id, None)


def _normalise_reading_input(node_input: Any) -> dict[str, Any]:
    if hasattr(node_input, "model_dump"):
        return node_input.model_dump()
    if isinstance(node_input, dict):
        return node_input
    if isinstance(node_input, str):
        text = node_input.strip()
        if text.startswith("{"):
            try:
                parsed = json.loads(text)
                if isinstance(parsed, dict):
                    return parsed
            except ValueError:
                pass
        return {"text": text, "numbers_used": []}
    return {"text": "", "numbers_used": []}


def build_report(node_input: dict, ctx: Context) -> Event:
    """Load run outputs, compute `exec_facts`, and reset reading retry state."""
    del node_input
    cfg = settings.get()
    state = ctx.state
    spec = state.get("spec") or {}
    outputs = _load_run_outputs(state, cfg)
    scores, forecast_df, _final_test_df = outputs
    if state.get("run_id"):
        _keep_loaded(str(state["run_id"]), outputs)
        if not scores.get("run_id"):
            scores = {**scores, "run_id": state["run_id"]}

    exec_facts = report.build_exec_facts(
        spec=spec,
        scores=scores,
        forecast_df=forecast_df,
        quality_summary=state.get("quality"),
        previous_run=state.get("previous_run"),
    )
    state["exec_facts"] = exec_facts
    state["reading_attempts"] = 0
    state["reading_feedback"] = []
    return Event(output=exec_facts)


def check_reading(node_input: dict, ctx: Context) -> Event:
    """Accept the model reading only if every number matches `exec_facts`."""
    state = ctx.state
    facts = state.get("exec_facts") or {}
    parsed = _normalise_reading_input(node_input)
    text = str(parsed.get("text") or "").strip()
    unknown = report.unknown_numbers(parsed, facts)
    attempts = int(state.get("reading_attempts") or 0)
    limit = reading_retry_limit()

    if (unknown or not text) and attempts < limit:
        state["reading_attempts"] = attempts + 1
        state["reading_feedback"] = unknown or ["empty reading"]
        return Event(
            route=R.RETRY,
            output={"unknown_numbers": unknown, "attempts": attempts + 1},
        )

    state["reading_attempts"] = 0
    state["reading_feedback"] = []
    if unknown or not text:
        state["reading"] = {
            "text": report.template_reading(facts),
            "author": "template",
        }
    else:
        # The offline fallback hands in the template itself: keep its name.
        template = text == report.template_reading(facts).strip()
        state["reading"] = {
            "text": text,
            "author": "template" if template else "Gemini",
        }
    return Event(route=R.OK, output=state["reading"])


async def _save_session_artifact(
    ctx: Context, filename: str, data: bytes, mime_type: str
) -> str | None:
    """Attaches a file to the chat; returns why not, in words for the chat,
    when it fails (the log has the error itself)."""
    try:
        await ctx.save_artifact(
            filename=filename,
            artifact=types.Part.from_bytes(data=data, mime_type=mime_type),
        )
    except Exception as exc:  # pylint: disable=broad-except
        logger.warning("Could not attach %s to the chat: %r", filename, exc)
        return routing.error_text(exc)
    return None


def _render_report(state: Any, cfg: settings.Settings) -> dict[str, Any]:
    """Renders the HTML and PDF reports and saves a copy in the run folder.

    Blocking (charts, storage): publish_report runs it in a worker thread.
    """
    spec = state.get("spec") or {}
    scores, forecast_df, final_test_df = _take_loaded(
        str(state.get("run_id") or "")
    ) or _load_run_outputs(state, cfg)
    exec_facts = state.get("exec_facts") or report.build_exec_facts(
        spec=spec,
        scores=scores,
        forecast_df=forecast_df,
        quality_summary=state.get("quality"),
        previous_run=state.get("previous_run"),
    )
    reading = state.get("reading") or {
        "text": report.template_reading(exec_facts),
        "author": "template",
    }

    html_content = report.render_html(
        spec=spec,
        exec_facts=exec_facts,
        reading=reading,
        scores=scores,
        forecast_df=forecast_df,
        final_test_df=final_test_df,
        quality_summary=state.get("quality"),
        previous_run=state.get("previous_run"),
    )
    pdf_bytes = report.render_pdf(
        spec=spec,
        exec_facts=exec_facts,
        reading=reading,
        scores=scores,
        forecast_df=forecast_df,
        final_test_df=final_test_df,
        quality_summary=state.get("quality"),
        previous_run=state.get("previous_run"),
    )

    run_id = str(
        state.get("run_id")
        or exec_facts.get("run_id")
        or spec.get("name")
        or "forecast"
    )
    html_bytes = html_content.encode("utf-8")

    # A copy in the run folder: Cloud Storage, or local disk when
    # TFA_LOCAL_GCS_ROOT maps the bucket there. The paths shown are the
    # places the files were actually written.
    bucket = cfg.bucket or "local"
    storage_error = None
    html_path = pdf_path = ""
    try:
        runs.write_file(
            bucket,
            run_id,
            "exec_facts.json",
            json.dumps(runs.to_jsonable(exec_facts), indent=2).encode("utf-8"),
            "application/json",
        )
        html_path = runs.write_file(
            bucket,
            run_id,
            "dashboard.html",
            html_bytes,
            "text/html; charset=utf-8",
        )
        pdf_path = runs.write_file(
            bucket, run_id, "report.pdf", pdf_bytes, "application/pdf"
        )
    except Exception as exc:  # pylint: disable=broad-except
        logger.warning(
            "Could not save the report files for %s: %r", run_id, exc
        )
        storage_error = routing.error_text(exc)
    return {
        "exec_facts": exec_facts,
        "reading": reading,
        "run_id": run_id,
        "html_bytes": html_bytes,
        "pdf_bytes": pdf_bytes,
        "html_path": html_path,
        "pdf_path": pdf_path,
        "storage_error": storage_error,
    }


async def publish_report(node_input: dict, ctx: Context) -> Event:
    """Render HTML and PDF reports, attach them to the chat, save a copy."""
    del node_input
    state = ctx.state
    done = await asyncio.to_thread(_render_report, state, settings.get())
    state["exec_facts"] = done["exec_facts"]
    run_id = done["run_id"]
    html_bytes, pdf_bytes = done["html_bytes"], done["pdf_bytes"]
    html_artifact = f"{run_id}-dashboard.html"
    pdf_artifact = f"{run_id}-report.pdf"

    # Attached to the chat, so the dev UI and Gemini Enterprise can open them.
    html_error = await _save_session_artifact(
        ctx, html_artifact, html_bytes, "text/html"
    )
    pdf_error = await _save_session_artifact(
        ctx, pdf_artifact, pdf_bytes, "application/pdf"
    )

    report_info = {
        "run_id": run_id,
        "html_artifact": html_artifact,
        "pdf_artifact": pdf_artifact,
        "html_error": html_error,
        "pdf_error": pdf_error,
        "artifact_error": "; ".join(e for e in (html_error, pdf_error) if e)
        or None,
        "html_path": done["html_path"],
        "pdf_path": done["pdf_path"],
        "storage_error": done["storage_error"],
        "author": done["reading"].get("author", "template"),
        "html_size_bytes": len(html_bytes),
        "pdf_size_bytes": len(pdf_bytes),
    }
    state["report"] = report_info
    state["stage"] = "report_done"
    return Event(output=report_info)


def _files_text(rep: dict[str, Any]) -> str:
    """Where the report files are: attached to the chat and the saved copy."""
    files = (
        (
            "html_error",
            rep.get("html_artifact", "dashboard.html"),
            "HTML dashboard",
        ),
        ("pdf_error", rep.get("pdf_artifact", "report.pdf"), "PDF report"),
    )
    # Each file is reported on its own: one can attach while the other fails.
    attached = [
        f"`{name}` ({what})" for key, name, what in files if not rep.get(key)
    ]
    failed = [
        f"`{name}` ({what}): {rep[key]}"
        for key, name, what in files
        if rep.get(key)
    ]
    lines = []
    if attached:
        lines.append("- **Attached to this chat:** " + " and ".join(attached))
    if failed:
        lines.append("- **Not attached to this chat:** " + "; ".join(failed))
    if rep.get("storage_error"):
        lines.append(f"- **No saved copy:** {rep['storage_error']}")
    elif rep.get("html_path"):
        folder = os.path.dirname(str(rep["html_path"]))
        lines.append(
            f"- **Saved copy:** `{folder}/` (`dashboard.html`, `report.pdf`)"
        )
    return "\n".join(lines)


def deliver(node_input: dict, ctx: Context) -> Event:
    """Emit the final report message with scoreboard, reading, and next steps."""
    del node_input
    state = ctx.state
    spec = state.get("spec") or {}
    facts = state.get("exec_facts") or {}
    reading = state.get("reading") or {
        "text": report.template_reading(facts),
        "author": "template",
    }
    rep = state.get("report") or {}

    title = str(
        facts.get("title")
        or spec.get("title")
        or spec.get("name")
        or "Forecast"
    )
    run_id = str(rep.get("run_id") or facts.get("run_id") or "forecast")
    horizon = facts.get("horizon", 0)
    units = facts.get("units") or "periods"
    n_series = facts.get("series_count", 1)
    tot = report.fmt_num(facts.get("forecast_total"), 0)
    p10 = report.fmt_num(facts.get("forecast_p10_total"), 0)
    p90 = report.fmt_num(facts.get("forecast_p90_total"), 0)
    verdict_text = (facts.get("verdict") or {}).get("text") or ""

    methods = facts.get("methods") or [
        "timesfm",
        "seasonal_naive",
        "moving_average",
    ]
    labels = facts.get("method_labels") or {}
    ft_scores = (facts.get("final_test") or {}).get("scores") or {}
    bt_scores = (facts.get("backtest") or {}).get("scores") or {}
    winner = facts.get("winner_model")

    table_lines = [
        "| Method | Final Test Error | Rolling Backtest Error | Status |",
        "|---|---:|---:|---|",
    ]
    for m in methods:
        m_label = labels.get(m, m)
        ft_s = report.fmt_pct(ft_scores.get(m), 1)
        bt_s = report.fmt_pct(bt_scores.get(m), 1)
        status = "Winner" if m == winner else ""
        table_lines.append(f"| {m_label} | {ft_s} | {bt_s} | {status} |")

    author = str(reading.get("author") or "template")
    author_note = (
        "written by Gemini"
        if author.lower() in ("gemini", "written by gemini")
        else "template"
    )
    reading_text = str(reading.get("text") or "").strip()

    suggested_name = spec_lib.slugify(str(spec.get("name") or run_id), 32)
    sections: list[str] = []
    buffered = state.get(routing.REPLY_KEY) or []
    if buffered:
        sections.extend(str(line) for line in buffered if line)
        state[routing.REPLY_KEY] = []

    sections.append(
        f"### Forecast Report: {title} (`{run_id}`)\n"
        f"- **Expected total ({horizon} {units}, {n_series} series):** {tot} "
        f"(P10-P90 range: {p10} to {p90})\n"
        f"- **Verdict:** {verdict_text}"
    )
    prev = facts.get("previous_run") or state.get("previous_run") or {}
    if prev.get("run_id"):
        # A re-run of a saved setup: the run it follows, as in the report.
        data_end = (
            f" (data up to {prev['data_end']})" if prev.get("data_end") else ""
        )
        sections.append(
            "#### How the last forecast did\n"
            f"Previous run `{prev['run_id']}`{data_end}."
        )
    sections.append("#### Baseline Comparison\n" + "\n".join(table_lines))
    sections.append(f"#### Executive Reading ({author_note})\n{reading_text}")
    sections.append("#### Report Files\n" + _files_text(rep))
    sections.append(
        "#### Next Steps\n"
        f"- `save setup as {suggested_name}` to save this setup for future re-runs\n"
        "- `start a new forecast` to configure another dataset"
    )

    msg = "\n\n".join(sections)
    message = types.Content(
        role="model", parts=[types.Part.from_text(text=msg)]
    )
    return Event(message=message, output={"reply": msg})
