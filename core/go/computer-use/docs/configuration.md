# Configuration

This page lists every environment variable, CLI flag, and saved setting that controls ADK Computer Use. Read it when you want to switch backends or models, tune voice or the planner, or script the server.

For initial setup, see [quickstart](quickstart.md). For how each role fits together, see [architecture](architecture.md).

## Credentials and backend

Change these to switch between Google AI Studio and Vertex AI, pick Vertex regions, or set an API service tier.

Google AI Studio is the default whenever `GEMINI_API_KEY` or `GOOGLE_API_KEY` is set and no explicit Vertex AI setting is present.

| Name | Default | What it does |
|---|---|---|
| `GEMINI_API_KEY` / `GOOGLE_API_KEY` | empty | Enables Google AI Studio using this API key (sent in `x-goog-api-key`). |
| `GOOGLE_GEMINI_BASE_URL` | empty | Overrides the base URL for Gemini API endpoints when using an API key. |
| `GOOGLE_GENAI_USE_VERTEXAI` | `false` | Set `true` (or `1` / `yes`) to route all model clients through Vertex AI ADC. |
| `GOOGLE_CLOUD_PROJECT` / `ADK_COMPUTER_USE_PROJECT` | empty | Sets the GCP project ID for Vertex AI endpoints. |
| `ADK_COMPUTER_USE_BACKEND` | `auto` | Forces the backend to `auto`, `aistudio`, or `vertex`. |
| `ADK_COMPUTER_USE_LOCATION` | `us` (listener) / `global` (safety verifier fallback) | Sets the Vertex multi-region (`us` or `eu`) for the listener and fallback location for the safety verifier. |
| `ADK_COMPUTER_USE_TRANSCRIBE_LOCATION` | inherits `ADK_COMPUTER_USE_LOCATION` (`us`) | Overrides the Vertex multi-region (`us` or `eu`) for `gemini-transcribe-live-1` and `gemini-transcribe-1`. |
| `ADK_COMPUTER_USE_PLANNER_LOCATION` | `global` | Overrides the Vertex location for the planner and middle actor. |
| `ADK_COMPUTER_USE_DECISIONS_LOCATION` | `global` | Overrides the Vertex location for the decision gate. |
| `ADK_COMPUTER_USE_VERTEX_PRIORITY` | `1` (on) | Attaches Vertex Priority PayGo headers (`X-Vertex-AI-LLM-Request-Type: shared`, `X-Vertex-AI-LLM-Shared-Request-Type: priority`) to planner, decision-gate, and safety verifier requests (Live and Transcribe stay excluded). Priority PayGo bills at a higher per-token rate than Standard PayGo and `shared` routes directly to PayGo (bypassing Provisioned Throughput); set `0`, `false`, `off`, `no`, or `none` to disable. |
| `ADK_COMPUTER_USE_SERVICE_TIER` | `priority` (AI Studio) / ignored on Vertex | Sets the Google AI Studio `service_tier` (`priority` bills 75-100% above standard; override with `standard`, `flex`, or `off`/`none`/`unspecified`/`0`/`false`/`no`). Always omitted on Vertex AI. |

On Vertex AI, the listener and shadow transcriber stay on `us` or `eu` (passing `global` falls back to `us`), while the decision gate, middle actor, and planner stay on `global` unless overridden. Code: `internal/live/live.go`, `internal/decisions/client.go`.

## Models

Change these to test or pin a different Gemini model for any role in the core roster.

| Name | Default | What it does |
|---|---|---|
| `ADK_COMPUTER_USE_LIVE_MODEL` | `gemini-transcribe-live-1` | Sets the streaming voice listener model for speech detection, transcription, and barge-in. |
| `ADK_COMPUTER_USE_DECISIONS_MODEL` | `gemini-decision-2` | Sets the decision-gate model for turn classification, single-step clicks, grounding, safety probing, and stage checks. |
| `ADK_COMPUTER_USE_FLASH_LITE_MIDDLE` | `1` (on) | Enables the 0-thought `gemini-3.5-flash-lite` middle actor on Step 1 before sticky escalation to the planner; set `0`, `false`, `off`, or `no` to go straight to the planner. |
| `ADK_COMPUTER_USE_PLANNER_MODEL` / `ADK_COMPUTER_USE_MODEL` | `gemini-helium` | Overrides the planner model (`ADK_COMPUTER_USE_MODEL` beats saved `planner_model`, which beats `ADK_COMPUTER_USE_PLANNER_MODEL`, and setting either skips the middle actor). |
| `ADK_COMPUTER_USE_COMPLEX_MODEL` | `gemini-helium` | Sets the complex-tier reasoning model (set `gemini-4-neon` here to opt into it). |
| `ADK_COMPUTER_USE_ESCALATION_MODEL` | `gemini-4-neon` | Once-per-turn rescue actor invoked for up to 20 steps after a second real audit veto or a challenged infeasible refusal, reverting to `gemini-helium` on budget expiry, error, 404/403, or failover. Set `off`, `none`, `0`, or `false` to disable. |
| `ADK_COMPUTER_USE_SUPERVISOR_MODEL` | `gemini-helium` | Sets the background completion and quality supervisor model. |
| `ADK_COMPUTER_USE_VERIFIER_MODEL` | inherits `ADK_COMPUTER_USE_PLANNER_MODEL`, then `gemini-helium` | Overrides the Tier-2 safety reasoning verifier model. |
| `ADK_COMPUTER_USE_STT_MODEL` | `gemini-transcribe-1` | Sets the speech-to-text model for standalone transcription and as the fallback for Shadow STT. |

Code: `internal/live/model_roster.go`, `internal/live/planner_models.go`.

## Voice

Change these to adjust voice activity detection, language hints, Shadow STT verification, or early turn speculation while you speak.

| Name | Default | What it does |
|---|---|---|
| `ADK_COMPUTER_USE_FAST_HANDS` | `1` (on) | Routes voice turns from the listener through the decision gate and planner; set `0` for pure Live fallback. |
| `ADK_COMPUTER_USE_AGENT_MODE` | empty (listener + planner) | Set `live` for pure Live mode, or `direct` to route voice through STT, the decision gate, and the planner without Gemini Live. |
| `ADK_COMPUTER_USE_VAD_SILENCE_MS` | `500` (listener) / `550` (fallback) | Sets end-of-speech silence duration in milliseconds, clamped to `200..2000`. |
| `ADK_COMPUTER_USE_STT_LANGUAGES` | `en-US,en-GB` | Sets comma-separated BCP-47 language hints for transcription, or `auto` for automatic language detection. |
| `ADK_COMPUTER_USE_STT_SHADOW` | on | Runs background Shadow STT to fix mishearings (`0`/`false`/`off`/`no` disables; `auto` skips short plain utterances up to 14 characters and 2 words). |
| `ADK_COMPUTER_USE_STT_SHADOW_MODEL` | inherits `ADK_COMPUTER_USE_STT_MODEL`, then `gemini-transcribe-1` | Overrides the Shadow STT model. |
| `ADK_COMPUTER_USE_STT_APP_VOCAB` | on | Sends installed app names as custom vocabulary hints for transcription; set `0` or `false` to disable. |
| `ADK_COMPUTER_USE_SPECULATIVE_TURN` | on | Probes partial transcripts and overlaps Step 1 behind the commit gate; set `0`, `false`, `off`, or `no` to wait for final transcripts. |
| `ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH` | `1` (on) | Runs a speculative middle-actor Step 1 in parallel with the decision gate (requires `ADK_COMPUTER_USE_SPECULATIVE_TURN` and `ADK_COMPUTER_USE_FLASH_LITE_MIDDLE`); set `0`, `false`, `off`, or `no` to run sequentially. |
| `ADK_COMPUTER_USE_PREOPEN_HINT` | off | Set `1`, `true`, `yes`, or `on` to allow early app pre-open hints from local speech recognition. |
| `ADK_COMPUTER_USE_DIRECT_AUDIO` | off | Set `1`, `true`, `on`, or `yes` to skip Gemini Live and send local-VAD audio clips directly to the planner (when fast-hands mode is active and `voice_output` is `false`). |

Code: `internal/live/live_agent.go`, `internal/server/stt_shadow.go`.

## Server and storage

Change these to move the listen port or data directory, connect Chrome DevTools Protocol, run in a container, or enable dev session recording.

| Name | Default | What it does |
|---|---|---|
| `ADK_COMPUTER_USE_ADDR` | `127.0.0.1:4848` | Sets the loopback address for `adk-computer-use serve` (`--addr` overrides). |
| `ADK_COMPUTER_USE_SERVER` | `http://127.0.0.1:4848` | Sets the server base URL for `host`, `run`, and `stop` (`--server` overrides; otherwise discovers `local-server.url` in the data directory). |
| `ADK_COMPUTER_USE_CONTAINER_BIND` | `0` | Set `1` to allow binding `0.0.0.0` in containers while keeping the loopback `Host` header check and disabling the UI cookie. |
| `ADK_COMPUTER_USE_DATA_DIR` | `$XDG_DATA_HOME/adk-computer-use` or `~/.local/share/adk-computer-use` | Sets the directory for the SQLite database, `MEMORY.md`, credential files, and recordings. |
| `ADK_COMPUTER_USE_ADMIN_TOKEN` | generated `0600` file in data dir | Overrides the admin API token (prefer `--admin-token-file` over an environment variable). |
| `ADK_COMPUTER_USE_RECORD_SESSION` / `ADK_COMPUTER_USE_DEV` | off (`serve`) | Set either to `1` (or pass `--record-session`) to enable the dev Session Flight Recorder; `ADK_COMPUTER_USE_RECORD_SESSION=0` overrides `ADK_COMPUTER_USE_DEV`. |
| `ADK_COMPUTER_USE_APP_NOTES_PATH` | `~/.adk-computer-use/app_notes.json` | Overrides the JSON file path for per-app notes. |
| `ADK_COMPUTER_USE_CDP_URL` | empty (off) | Sets a loopback Chrome DevTools Protocol HTTP or WebSocket URL so `browser_act` can attach; personal Chrome sessions are never probed when unset. |
| `ADK_COMPUTER_USE_HOST` | empty | Set `cdp` to tell the planner to pre-warm Chrome CDP prompt caches before the first turn. |
| `ADK_COMPUTER_USE_CHROME_PATH` / `CHROME_BIN` | auto-detected | Sets a custom Chrome or Chromium binary path for the Chrome sandbox. |
| `ADK_COMPUTER_USE_CHROME_NO_SANDBOX` | auto (`true` on Linux when `uid == 0`) | Set `1`/`true`/`yes` to pass `--no-sandbox` to Chrome in containers, or `0`/`false`/`no` to keep the sandbox on. |
| `ADK_COMPUTER_USE_ACTION_TIMEOUT_MS` | `5000` | Sets the default per-action execution timeout in milliseconds (accepted range `1000..30000`). |
| `ADK_COMPUTER_USE_NATIVE_OVERLAY` | off | Set `1`, `true`, `on`, or `yes` to enable best-effort native X11 click-through overlays on Linux. |

### Server CLI flags

Pass these flags to `adk-computer-use serve` to override listen settings, pass secrets through `0600` files, or seed saved settings on startup.

| Flag | Default | What it does |
|---|---|---|
| `--addr` | `ADK_COMPUTER_USE_ADDR` or `127.0.0.1:4848` | Loopback HTTP and WebSocket listen address. |
| `--db` | `<data_dir>/adk-computer-use.db` | SQLite database file path. |
| `--backend` | empty | Sets `ADK_COMPUTER_USE_BACKEND` (`auto`, `aistudio`, or `vertex`). |
| `--project` | empty | Saves `project` into SQLite settings for Vertex AI. |
| `--location` | empty | Saves `location` into SQLite settings (`us` for listener, `global` for planner). |
| `--live-model` | empty | Saves `live_model` into SQLite settings. |
| `--planner-model` | empty | Saves `planner_model` into SQLite settings. |
| `--decisions-model` | empty | Saves `decisions_model` into SQLite settings. |
| `--local-token-file` | empty | Reads `host_id:secret` (or a raw secret) from a `0600` non-symlink file for local auto-pair, then deletes the file. |
| `--admin-token-file` | empty | Reads the admin API token from a `0600` non-symlink file, then deletes the file. |
| `--api-key-file` | empty | Reads `GEMINI_API_KEY` from a `0600` non-symlink file, then deletes the file. |
| `--record-session` | `false` | Enables the dev Session Flight Recorder (`mic.wav`, frames, `events.jsonl`, `replay.html`). |
| `--exit-on-stdin-eof` | `false` | Shuts down cleanly when stdin closes, preventing orphaned child servers. |

### Host, run, and stop CLI flags

Pass these flags to connect a host, send one command, or stop an active session.

| Command | Flag | Default | What it does |
|---|---|---|---|
| `host linux` | `--server` | discovered or `http://127.0.0.1:4848` | Server base URL. |
| `host linux` | `--name` | machine hostname | Display name shown in the UI. |
| `host linux` | `--overlay` | `false` | Launches an optional frameless Chrome HUD overlay window. |
| `host linux` | `--start` | `false` | Starts a live session right after connecting. |
| `host linux` | `--doctor` | `false` | Runs Linux desktop environment checks and exits. |
| `host sandbox` | `--server` | discovered or `http://127.0.0.1:4848` | Server base URL. |
| `host sandbox` | `--fixture` | `/2048` | Initial `http`/`https` URL or a built-in fixture path such as `/2048`, `/studio`, or `/mail`. |
| `host sandbox` | `--name` | `chrome-cdp-sandbox` | Display name for the isolated Chrome host. |
| `host sandbox` | `--headless` | `true` | Runs the isolated Chrome instance in headless mode. |
| `run` | `--server` / `--addr` | discovered or `http://127.0.0.1:4848` | Loopback server URL or listen address. |
| `run` | `--timeout` | `90s` | Command timeout duration, clamped to `5s..300s`. |
| `run` | `--point-only` | `false` | Draws on screen without clicking or typing. |
| `run` | `--dry-run` | `false` | Previews actions without sending OS input. |
| `run` | `--json` | `false` | Prints the full JSON response object instead of plain text. |
| `stop` | `--server` / `--addr` | discovered or `http://127.0.0.1:4848` | Server URL or listen address to emergency-stop. |

Code: `cmd/adk-computer-use/main.go`, `cmd/adk-computer-use/hosts.go`.

## The Mac app

Change these when running `adk-computer-use.app` on macOS to tune screen capture, single-app capture, push-to-talk, accessibility execution, or server binary lookup.

| Name | Default | What it does |
|---|---|---|
| `ADK_COMPUTER_USE_IDLE_FPS` | `5` | Sets the idle ScreenCaptureKit capture rate when not bursting, clamped to `1..30` fps. |
| `ADK_COMPUTER_USE_BURST_FPS` | `30` | Sets the ScreenCaptureKit burst capture rate, clamped to `1..30` fps (sends changed frames only). |
| `ADK_COMPUTER_USE_PRIVATE_APP` | empty | Filters screen capture to one app bundle ID for Single-App Private Capture. |
| `ADK_COMPUTER_USE_AX_PRESS` | on | Uses native macOS Accessibility press (`AXPress`) before synthetic clicks; set `0`, `false`, or `no` to disable. |
| `ADK_COMPUTER_USE_BG_AX` | off | Set `1`, `true`, `yes`, or `on` to enable background Accessibility execution without switching the frontmost app (falls back to saved `background_ax`). |
| `ADK_COMPUTER_USE_PTT` | off | Set `1`, `true`, `yes`, or `on` to enable Carbon hold-to-talk mode (falls back to saved `push_to_talk`). |
| `ADK_COMPUTER_USE_PTT_SHORTCUT` | `⌃⇧Space` (`Ctrl+Shift+Space`) | Sets the hold-to-talk hotkey string. |
| `ADK_COMPUTER_USE_LOCAL_STT` | on (if already authorized) | Uses on-device `SFSpeechRecognizer` for optional local fast-path commands on installs that already granted Speech Recognition (never prompts automatically on first mic click); set `0`, `false`, or `no` to disable. |
| `ADK_COMPUTER_USE_VOICE_PROCESSING` | on | Enables hardware 20 ms VPIO echo cancellation with automatic fallback; set `0`, `false`, or `no` to force off. |
| `ADK_COMPUTER_USE_SERVER_DIR` | `~/.local/share/adk-computer-use` | Overrides the directory checked first for `adk-computer-use-server` before falling back to the bundled binary. |

Code: `macos/Sources/AdkComputerUseMac/ScreenCaptureEngine.swift`, `macos/Sources/AdkComputerUseMac/LocalServerManager.swift`.

## The JS Canvas and planner

Change these to point the JS Canvas sandbox at a specific Node.js binary, or to tune planner step budgets, timeouts, thinking depth, click grounding, and caching.

| Name | Default | What it does |
|---|---|---|
| `ADK_COMPUTER_USE_NODE_PATH` | `node` on `PATH` (then standard install paths) | Sets an explicit Node.js 22.13+ binary path for the sandboxed JS Canvas worker. |
| `ADK_COMPUTER_USE_BITMAP_DECISION` | `1` (on) | Enables bitmap-grid coordinate grounding in the decision gate; set `0`, `false`, `off`, or `no` to disable. |
| `ADK_COMPUTER_USE_DEEP_THINKING` | `low` | Sets the thinking level (`low`, `medium`, or `high`) for high-confidence deep-reasoning complex-tier turns. |
| `ADK_COMPUTER_USE_MAX_STEPS` | `16` (`120` long-horizon) | Caps maximum planner steps per turn, clamped to `1..500`. |
| `ADK_COMPUTER_USE_HELIUM_STEP_TIMEOUT_MS` | `15000` (`20000` long-horizon; `35000` deep thinking) | Overrides the per-step HTTP timeout in milliseconds for `gemini-helium`. |
| `ADK_COMPUTER_USE_START_COMPLEX` | auto | Set `1` or `true` to start turns on the complex model tier (skipping the middle actor), or `0`, `false`, or `off` to disable automatic complex-tier start. |
| `ADK_COMPUTER_USE_DUAL_FIRE` | on | Set `0` to disable dual-lane HTTP/2 hedging on fast-tier deep-reasoning planner calls. |
| `ADK_COMPUTER_USE_BROWSER_STATE_DIFF` | on | Diffs browser state snapshots between planner steps; set `0` to disable. |
| `ADK_COMPUTER_USE_EXPLICIT_CACHE` | on | Enables explicit prompt prefix caching; set `0`, `false`, or `off` to disable. |
| `ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT` | off (falls back to saved `proactive_watch_act`) | Set `1`/`true`/`yes`/`on` to enable opt-in mutating standing watch plans (`[watch=..., mode=act]`), or `0`/`false`/`no`/`off` to force guidance-only fail-closed watches. |
| `ADK_COMPUTER_USE_DEMO_OBSERVE` | off (falls back to saved `demo_observe`) | Set `1`/`true`/`yes`/`on` to enable privacy-scrubbed manual demonstration capture into the short-lived `DemoBuffer`, or `0`/`false`/`no`/`off` to force off. |

Code: `internal/jscanvas/worker_proc.go`, `internal/live/planner.go`.

## Saved settings

Change these in the Settings UI or with `PATCH /api/settings` to persist runtime preferences in SQLite across restarts.

| Field | Default | Allowed values and behavior |
|---|---|---|
| `enabled` | `true` | `bool`; enables standalone UI and monitoring (actions still require a paired host). |
| `shortcut` | `"Ctrl+Space"` | Global toggle hotkey label. |
| `custom_instructions` | `""` | Extra user instructions appended to session context. |
| `model_speed` | `"default"` | `"default"` or `"fastest"`. |
| `action_speed` | `"fast"` | `"deliberate"`, `"balanced"`, or `"fast"` pointer and typing cadence. Use `"balanced"` or `"deliberate"` for animated pointer motion or apps that miss instant input. |
| `keep_focus` | `"automatic"` | `"automatic"`, `"always"`, or `"never"` window focus retention. |
| `pointer_tolerance` | `"standard"` | Physical mouse movement threshold for auto-yield: `"sensitive"` (5 px), `"standard"` (28 px), or `"controller"` (36 px). |
| `safety_probe` | `false` | `bool`; enables remote safety probing (the local deny list stays on in all modes). |
| `dry_run` | `false` | `bool`; previews actions without sending OS input. |
| `safety_mode` | `"standard"` | `"standard"`, `"strict"`, or `"minimal"` probing strictness. |
| `review_pause_s` | `3.0` | Review countdown before risky actions in seconds (`0..30`). |
| `voice` | `"Aoede"` | Gemini Live output voice name. |
| `voice_output` | `false` | `bool`; speaks assistant replies aloud when `true`. |
| `voice_activation` | `"smart"` | `"smart"` (automatic ambient speech filtering) or `"wake_word"`. |
| `wake_word` | `"Hey ADK"` | Wake phrase used with `"wake_word"` activation (up to 40 characters). |
| `overlay_fade_s` | `30.0` | Time in seconds before screen overlays fade (`0..120`). |
| `push_to_talk` | `false` | `bool`; enables hold-to-talk mode on supported hosts. |
| `background_ax` | `false` | `bool`; enables background Accessibility execution on macOS. |
| `proactive_watch_act` | `false` | `bool`; opt-in gate allowing `[watch=..., mode=act]` standing watch plans to execute mutating OS actions when the user's pointer is idle (fail-closed guidance-only when `false`; overridden by `ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT`). |
| `demo_observe` | `false` | `bool`; opt-in gate capturing privacy-scrubbed user manual demonstrations (soft-yield diffs, idle screen diffs, and sanitized click targets) into the ephemeral 2-minute `DemoBuffer` (overridden by `ADK_COMPUTER_USE_DEMO_OBSERVE`). |
| `starters_dismissed` | `false` | `bool`; hides the first-run starter scenarios card on the floating HUD once dismissed or after the first session. |
| `text_fg` | `"#ffffff"` | Overlay text color, validated as a safe CSS color. |
| `text_bg` | `"rgba(15, 23, 42, 0.88)"` | Overlay background color, validated as a safe CSS color (alpha allowed). |
| `live_model` | `""` | Overrides the listener model when non-empty. |
| `planner_model` | `""` | Overrides the planner model when non-empty. |
| `decisions_model` | `""` | Overrides the decision-gate model when non-empty. |
| `project` | `""` | Overrides the Vertex AI GCP project ID when non-empty. |
| `location` | `""` | Overrides the Vertex AI location when non-empty. |

Code: `internal/protocol/protocol.go`, `internal/store/store.go`.
