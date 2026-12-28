# adk-computer-use HTTP API reference

## Base URL and authentication

- **Base URL:** `http://127.0.0.1:4848` (loopback-only; override via `ADK_COMPUTER_USE_SERVER` or `ADK_COMPUTER_USE_ADDR`).
- **Admin token header:** `X-ADK-CU-Admin-Token: <token>` (UI sessions on loopback also receive an `HttpOnly` `SameSite=Strict` `adk_cu_admin_<port>` cookie; `POST /api/run` strictly requires the header and rejects cookie auth).
- **Token source:** `ADK_COMPUTER_USE_ADMIN_TOKEN`, or the `0600` file written by `adk-computer-use serve` at:
  1. `$ADK_COMPUTER_USE_DATA_DIR/admin_token`
  2. `$XDG_DATA_HOME/adk-computer-use/admin_token`
  3. `~/.local/share/adk-computer-use/admin_token`
- **Mutating request headers:** Every `POST`/`PATCH`/`PUT`/`DELETE` under `/api/*` requires a loopback `Host` header and `Content-Type: application/json` (`/api/stop` also accepts an absent or loopback `Origin`).

## Endpoints

| Method & Path | Admin Auth | Purpose |
|---|---|---|
| `GET /api/status` | Partial (public liveness; admin for context) | Always returns basic server/host liveness (`enabled`, `host_connected`, `mode`, `wake_*`); includes `turn_controller`, `hosts`, `pending_pairs`, `recording_dir`, and scrubbed `session_context` only with admin auth |
| `POST /api/run` | Yes (header only; cookie rejected) | Synchronously execute one desktop instruction through `TurnIngress`, `TurnController`, `Safety`, and `TurnEngine` |
| `GET /api/settings` | Yes | Read current persisted settings and `backend_info` |
| `PATCH /api/settings`, `PUT /api/settings` | Yes | Partially update settings (`dry_run`, `safety_probe`, `voice_activation`, etc.) |
| `POST /api/stop` | No | Emergency-stop active turns, cancel pending confirmations, and clear transient overlays |
| `GET /api/memory/file` | Yes | Read plain-Markdown `MEMORY.md` (`path`, `content`, `used_tokens`, `max_tokens`) |
| `PUT /api/memory/file` | Yes | Update plain-Markdown `MEMORY.md` (`{"content": "..."}`; secret-scrubbed and capped at 500 tokens / 2000 chars) |
| `GET /api/memory`, `POST /api/memory/{id}/approve`, `DELETE /api/memory/{id}`, `POST /api/memory/reset` | Yes | List (`?limit=100`, max `500`), approve, delete, or reset structured memory (`reset` also clears `MEMORY.md`) |
| `GET /api/app-notes`, `POST /api/app-notes`, `DELETE /api/app-notes/{bundle_id}` | Yes | Read, save, or delete per-app notes (`DELETE /api/app-notes` also accepts `?bundle_id=` or JSON body) |
| `GET /api/overlays` | Yes | Read current active screen overlay snapshot |
| `GET /api/frame/latest` | Yes | Read latest captured JPEG frame (`204 No Content` when privacy-paused or empty) |
| `POST /api/pair/start`, `GET /api/pair/poll/{id}`, `GET /api/pair/status?pair_id=<id>` | No | Host pairing handshake and single-pair status polling |
| `GET /api/pair/status` (no `pair_id`) | Yes | List all pending pairs and paired hosts |
| `POST /api/pair/approve` | Yes | Approve a pending 6-digit host pairing code (`{"code": "123456"}`) |
| `GET /api/hosts`, `DELETE /api/hosts/{id}` | Yes | List paired/local hosts or revoke a paired host |
| `GET /api/sessions`, `GET /api/sessions/{id}` | Yes | List Flight Recorder sessions (`?limit=30`, max `200`) or read one session detail |
| `GET /api/audit` | Yes | Read paginated audit entries (`?limit=50&before_seq=0`, max `500`) |

## Contracts

### `POST /api/run`

Request:

```json
{
  "text": "Open System Settings and show Displays",
  "point_only": false,
  "dry_run": false,
  "timeout_s": 90
}
```

- `text`: required, non-blank, max `4096` bytes.
- `point_only`: optional bool; draws overlays without OS clicks or keystrokes.
- `dry_run`: optional bool; enforces per-request dry-run previews without mutating global `dry_run`.
- `timeout_s`: optional int clamped to `[5..300]` (default `90`).

Response (`200` on turn completion/refusal/cancel; `504` on timeout; `error` omitted when empty):

```json
{
  "ok": true,
  "reply": "Opened Displays in System Settings.",
  "steps": 2,
  "actions": ["click", "type_text"],
  "cancelled": false
}
```

### `GET /api/status`

Key response fields:

- `host_connected` (bool), `host_name`, `host_platform`, `mode` (`idle|observing|acting|paused`), `session_active` (bool).
- `turn_controller`: `active`, `active_count`, `turn_id`, `turn_seq`, `turn_gen`.
- `session_context` (secret-scrubbed): `active_app`, `active_window`, `active_goal`, `last_completed_goal`, `denylisted`, `secure_input`, `screen_locked`.

### `PATCH /api/settings`

Send a partial JSON object; returns the updated full settings object. Common keys:

| Key | Type | Notes |
|---|---|---|
| `dry_run` | bool | Global Practice / Dry-Run Preview mode |
| `safety_probe` | bool | Enable Tier-1/Tier-2 safety checks and `confirm_required` gates |
| `safety_mode` | string | `"standard"`, `"strict"`, or `"minimal"` |
| `review_pause_s` | float | Pre-commit review countdown seconds (`0` disables) |
| `voice_activation` | string | `"smart"` or `"wake_word"` |
| `voice_output` | bool | Enable spoken Live voice replies |

### `GET /api/memory/file` and `PUT /api/memory/file`

Plain-Markdown standing memory (`MEMORY.md`, 500-token / 2000-character budget, stored beside the SQLite database with `0600` `O_NOFOLLOW` permissions):

`GET /api/memory/file` response (`200`):

```json
{
  "path": "/path/to/MEMORY.md",
  "content": "- Prefer concise replies.\n",
  "used_tokens": 6,
  "max_tokens": 500
}
```

`PUT /api/memory/file` request (`Content-Type: application/json`):

```json
{
  "content": "- Prefer concise replies.\n- Use Chrome for localhost testing.\n"
}
```

- `content`: required string (`400` if omitted or invalid JSON).
- Server scrubs secrets, normalizes line endings, and caps at `500` tokens (`2000` characters, cutting on a line boundary when possible), then returns the same `200` JSON payload as `GET /api/memory/file`.

### `POST /api/stop`

Request: `{"reason": "agent_abort"}` (body optional). Response (`200`): `{"ok": true}`.

### `GET /api/sessions` and `GET /api/audit`

- `GET /api/sessions?limit=30` -> `{"items": [...]}`. `GET /api/sessions/{id}` returns session detail (`400` invalid ID, `404` missing).
- `GET /api/audit?limit=50&before_seq=0` -> `{"items": [{"seq", "ts", "kind", "summary", "detail"}]}`.

## Failure modes

| Status / Signal | Meaning | Action |
|---|---|---|
| `401` `admin authentication required` | Missing `X-ADK-CU-Admin-Token` header | Read `<data-dir>/admin_token` or export `ADK_COMPUTER_USE_ADMIN_TOKEN` |
| `403` `invalid admin token` / `forbidden host header` | Stale token or non-loopback `Host` | Re-read `admin_token` from the live server and call `127.0.0.1` |
| `400` | Blank `text`, `text > 4096` bytes, or malformed JSON | Fix payload or split the instruction |
| `415` | Missing `Content-Type: application/json` | Add `Content-Type: application/json` |
| `503` `{"error":"no host connected"}` | Server has no connected desktop host | Start platform host (`adk-computer-use host linux` or macOS app) and re-check `/api/status` |
| `504` (`cancelled: true`) | Turn exceeded `timeout_s` | Break the goal into smaller calls or raise `timeout_s` up to `300` |
| `200` with `ok: false` (`confirm_required` / hard-deny) | Safety gate or always-on hard-deny floor stopped execution | On `confirm_required`, ask the human to click **Allow once** physically; on hard-deny blocks, stop and report `error` |
