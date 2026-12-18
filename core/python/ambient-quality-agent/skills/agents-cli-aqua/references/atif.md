# ATIF Trajectories in AQuA

## Layout and attach

Put one observed agent's runs under one GCS prefix (or a local directory for `make standalone`), for example for an agent named `support-bot`:

```text
gs://acme-traces/support-bot/
  run-42.atif.json                 # root: *.atif.json here or in trajectories/
  trajectories/run-43.atif.json    # root
  subagents/helper.json            # loaded via trajectory_path
  images/shot.png                  # loaded via source.path
```

Minimal valid `gs://acme-traces/support-bot/run-42.atif.json` (`ATIF-v1.8`):

```json
{
  "schema_version": "ATIF-v1.8",
  "trajectory_id": "run-42",
  "agent": {"name": "support-bot", "version": "1.2", "model_name": "gemini-2.5-flash",
    "tool_definitions": [{"type": "function", "function": {"name": "get_order", "parameters": {"type": "object"}}}]},
  "steps": [
    {"step_id": 1, "source": "system", "timestamp": "2026-10-01T12:00:00Z", "message": "Answer order questions using get_order."},
    {"step_id": 2, "source": "user", "timestamp": "2026-10-01T12:00:01Z", "message": "Status of order 9?"},
    {"step_id": 3, "source": "agent", "timestamp": "2026-10-01T12:00:02Z", "message": "Checking order 9.",
      "reasoning_content": "Call get_order for id 9.", "metrics": {"prompt_tokens": 120, "completion_tokens": 25},
      "tool_calls": [{"tool_call_id": "c1", "function_name": "get_order", "arguments": {"id": "9"}}],
      "observation": {"results": [{"source_call_id": "c1", "content": "shipped", "extra": {"is_error": false}}]}}
  ],
  "final_metrics": {"total_prompt_tokens": 120, "total_completion_tokens": 25}
}
```

Attach the prefix with `--dry-run` first, then `--yes`:

```bash
agents-cli aqua attach support-bot --dry-run \
  --telemetry-source atif_files --atif-uri gs://acme-traces/support-bot/
agents-cli aqua attach support-bot --yes \
  --telemetry-source atif_files --atif-uri gs://acme-traces/support-bot/
```

- Pass `--atif-glob` for other layouts (for example `'**/agent/trajectory.json'`; paths are relative to `--atif-uri`, max two `**`, `--atif-glob ''` resets).
- Sweep windows filter by the root file's GCS `updated` time (or local `mtime`). Write subagent files and attachments before writing or updating the root file.
- If AQuA lacks bucket access, `attach` offers a bucket-wide `roles/storage.objectViewer` grant.

## Versions and Harbor compatibility

Baseline is Harbor v0.25.0 ([ATIF spec](https://github.com/harbor-framework/harbor/blob/main/rfcs/0001-trajectory-format.md)):

- `ATIF-v1.0` to `ATIF-v1.8` (or bare `1.7`, or omitted with `steps`): supported and validated strictly.
- `ATIF-v1.9` and later `1.x`: marked `ingested`. Assuming future `1.x` versions only add optional fields, AQuA discards unknown fields during review so new `1.x` versions work right away without upgrading AQuA.
- `ATIF-v2.0` and later: rejected (`upgrade AQuA`).
- Strict JSON: no `NaN`, `Infinity`, or nesting past 256 levels. Lone UTF-16 surrogates become `U+FFFD` (`partial`).
- `ATIF-v1.6` subagent refs with `session_id` only are accepted.
- If root `trajectory_id` is absent, AQuA uses the relative file path (never `session_id`; max 1,024 chars, unique per sweep).

## Errors and optional fields

- **Tool failures** (`observation.results[].extra`): write `extra.error` (a string or `{"type": "...", "message": "..."}`) or `extra.is_error: true` (optional `extra.error_type`). Never set both on the same result; other error keys are ignored.
- **Runs with zero tool failures:** AQuA turns off the tool-error check unless it knows you track tool errors. Set `extra.is_error: false` on successful results, or set `"extra": {"aqua": {"records_tool_errors": true}}` on the root.
- **Model or run failures:** write `extra.error` on a failed step (such as a model error) or on the root trajectory (a crashed run).
- **Optional fields:** omitting them never rejects a file; AQuA skips the matching check (`tool_definitions`, `system` step, `timestamp`, `model_name`, `reasoning_content`, `metrics`, `final_metrics`, tool errors; `agent.version` is required, so set `""` if unknown). Errors, `timestamp`, `metrics`/`final_metrics`, `tool_calls`, and `extra.finish_reason` feed weighted sampling (`--data-sampling uniform` opts out).

## Attachments, subagents, and limits

- **Native v1.8 media:** `text`, `image` (`jpeg`, `png`, `gif`, `webp`), and `audio` (`wav`, `mpeg`, `mp4`, `aac`, `ogg`, `flac`, `webm`, `aiff`).
- **Other files (PDF, video, HEIC/HEIF, plain text):** leave step `message` as `""` (or result `content` empty), then put all parts in `extra.aqua.message` or `extra.aqua.content` with at least one `{"type": "file", "source": {"media_type": "application/pdf", "path": "docs/invoice.pdf"}}`. Never put `extra.aqua` on `agent`, `metrics`, `final_metrics`, or `subagent_trajectory_ref`.
- **Paths:** AQuA copies relative paths (from the file's directory), `gs://` URLs under `--atif-uri`, and `data:` URLs (stripped from stored JSON). It keeps `http(s)://` as links without fetching them, skips other URL schemes (`out_of_scope`, stays `ingested`), and blocks absolute paths, `..` escapes, symlinks outside the prefix, and other `gs://` buckets (`partial`).
- **Subagents:** inline in `subagent_trajectories` (unique `trajectory_id`) or external via `trajectory_path` (embedded automatically, cycle-checked).
- **Limits:** 256 MiB doc + subagents, 64 MiB copied attachment (20 MiB for reviewer inspection on PDF, video, audio, PNG/JPEG/WebP/HEIC/HEIF, plain text), 1,000 refs, 8 subagent levels, 10 MiB BigQuery JSON column.

## Validate and limitations

```bash
uv run --no-project --with pydantic <skill_dir>/scripts/validate_atif.py path/to/run.atif.json
```

Run `agents-cli aqua attach support-bot --dry-run ...` to check bucket access and up to 5 root files (listing up to 10,000 objects). AQuA marks each run `ingested`, `partial` (unreadable ref or lone surrogate), or `not_ingested` (skipped, reason recorded).

Limitations: `atif_files` runs session review only (no SQL selectors, custom code metrics, Gemini platform evaluation service, or cluster verification), does not chain `continued_trajectory_ref`, rejects ATIF `v2.0+`, and can read files overwritten mid-run (latest `source_updated_at` wins).
