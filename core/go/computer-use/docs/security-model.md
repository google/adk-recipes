# Security model

This page lists what ADK Computer Use always blocks, what it blocks only when you turn a setting on, and what it does not protect against. Read it before you run the agent on your own computer.

The server treats everything on your screen (web pages, emails, chat, PDFs, notifications), model outputs, and open browser tabs as untrusted input.

## Data and privacy

While a session is active, ADK Computer Use sends screenshots, accessibility labels (active app, window title, visible controls), and microphone audio to Google through your configured backend:

- **Google AI Studio (default):** governed by the [Gemini API Additional Terms of Service](https://aistudio.google.com/docs/terms) (free-tier and paid-tier data handling differ).
- **Vertex AI:** governed by the [Google Cloud Service Specific Terms](https://cloud.google.com/terms/service-terms) and [Gemini platform data governance](https://docs.cloud.google.com/gemini/platform/resources/zero-data-retention).

On macOS, denylisted password managers are excluded from ScreenCaptureKit frames, and focusing a denylisted app or `SecureInput` pauses capture and model calls (`PrivacyPaused`).

## At a glance

| Protection | Mode | Where it runs |
|---|---|---|
| Loopback-only server, admin token, HMAC host sockets, 6-digit pairing | Always on | `internal/server/auth.go`, `internal/server/http_api.go` |
| Always-on deny list (`<100 us`): password fields, password managers, payment cards, destructive shell commands, restricted hotkeys, unsafe URLs, destructive dialogs | Always on | `internal/safety/hard_deny.go` |
| Runaway rate and consecutive-action guard (`RunawayGuard`) | Always on | `internal/safety/runaway_guard.go` |
| Barge-in mutation hold while you interrupt (`HoldMutations`) | Always on | `internal/server/turn_ingress.go`, `internal/actions/actions.go` |
| `browser_act` fail-closed tab, vault, and sensitive-field guards | Always on when CDP attached | `internal/live/planner_browser_act.go`, `internal/host/cdp/act.go` |
| Sandboxed Node.js JS Canvas worker and pinned `ApplyDecision` | Always on | `internal/jscanvas/worker_proc.go`, `internal/jscanvas/decision.go` |
| Privacy pause (`PrivacyPaused`) on vaults, `SecureInput`, and locked screen | Always on | `internal/jscanvas/canvas.go`, `internal/server/server.go` |
| Model-based safety probe, local rules, `pre_move`, and `CropDHash` target check | Opt-in (`safety_probe: true`) | `internal/safety/safety.go`, `internal/actions/actions.go` |
| Physical-click-only approval for confirmation gates and review pauses | Always on when a gate triggers | `internal/safety/review_pause.go`, `macos/Sources/AdkComputerUseMac/HudPanel.swift` |
| Secret-file `O_NOFOLLOW`, header-only API keys, `MEMORY.md` scrubbing and 500-token cap | Always on | `cmd/adk-computer-use/secret_file_unix.go`, `internal/store/memory_file.go` |
| Strict CSP, zero raw HTML sinks, sanitized SVGs, redacted status and replays | Always on | `internal/server/auth.go`, `internal/recorder/sessions.go` |

## Network and pairing

### Server bind and request checks

- **Loopback only by default.** `adk-computer-use serve` listens on `127.0.0.1:4848` by default (`--addr` or `ADK_COMPUTER_USE_ADDR`) and refuses non-loopback addresses. Code: `cmd/adk-computer-use/main.go`.
- **Container bind option.** Setting `ADK_COMPUTER_USE_CONTAINER_BIND=1` allows binding `0.0.0.0` (or `:port`) inside a container. Arbitrary LAN IPs remain rejected, the loopback `Host` header allowlist stays on, and the server stops sending the `Set-Cookie` admin UI cookie.
- **DNS-rebinding defense.** Every HTTP request must carry a `Host` header for `127.0.0.1`, `localhost`, or `[::1]` with an optional valid port (`1..65535`). Any other `Host` gets `403 Forbidden`. Code: `internal/server/auth.go`, `internal/server/http_api.go`.
- **Cross-origin write checks.** Mutating `/api/` requests (`POST`, `PUT`, `PATCH`, `DELETE`) must send `Content-Type: application/json`, or the server returns `415 Unsupported Media Type`. The one exception is `POST /api/stop`, which accepts either `Content-Type: application/json` or an absent/loopback `Origin` header (`403 Forbidden` if neither matches).

### Admin token and cookie

The server loads its admin token from `--admin-token-file` or `ADK_COMPUTER_USE_ADMIN_TOKEN`, or generates a random 32-byte hex token and writes it atomically at `0600` to `<dataDir>/admin_token` (deleted on exit). It compares tokens in constant time (`subtle.ConstantTimeCompare`). Code: `cmd/adk-computer-use/main.go`, `internal/server/auth.go`.

| Route group | Routes | Required credential |
|---|---|---|
| Triggering a goal | `POST /api/run` | `X-ADK-CU-Admin-Token` header only (cookies are rejected so a browser tab cannot start desktop goals) |
| Protected writes | `/api/pair/approve`, `/api/settings`, `/api/app-notes*`, `/api/memory/*`, `/api/hosts/*` | `X-ADK-CU-Admin-Token` header, or `HttpOnly` `SameSite=Strict` cookie `adk_cu_admin_<port>` (or `adk_cu_admin` when no port is present) |
| Protected reads (`GET`, `HEAD`) | `/api/sessions*`, `/api/audit`, `/api/memory*`, `/api/app-notes`, `/api/settings`, `/api/hosts`, `/api/overlays`, `/api/pair/status` (without `pair_id`), `/api/frame/latest` | Same header or cookie as protected writes |
| Health and status | `GET /api/status` | None for basic liveness (`enabled`, `host_connected`, `mode`, `wake_*`); admin auth required for `session_context`, `turn_controller`, `hosts`, `pending_pairs`, and `recording_dir` |

Port-scoping the cookie as `adk_cu_admin_<port>` avoids cookie-name collisions when you run multiple local servers on different ports.

### WebSockets and host pairing

| Socket or flow | Rules enforced |
|---|---|
| `/ws` (observer) | Restricts `OriginPatterns` to loopback, checks admin token or cookie when configured, caps reads at `64 KiB`, and allows text frames only. Accepts only `ping`, `stop`, `dismiss_overlay`, and `clear_overlays`; rejects prompts, actions, and safety confirmations. |
| `/host` and `/frames` | Restricts `OriginPatterns` to `127.0.0.1:*`, `localhost:*`, and `[::1]:*`. Runs a per-host challenge-response handshake (10 s timeout) verifying `HMAC-SHA256(secret, host_id + ":" + nonce)` via `crypto/hmac.Equal`. Failed auth closes with custom status `4403` (`StatusAuthFailed`). |
| Host pairing (`/api/pair/start`, `/api/pair/approve`) | Requires explicit user approval of a 6-digit code with a 5-minute TTL (`defaultPairTTL = 5m`, up to 16 pending sessions). Public pending-pair listings omit the code. Five wrong guesses (`maxPairCodeAttempts = 5`) invalidate and delete the pairing session. |

Code: `internal/server/ws_observer.go`, `internal/server/ws_host.go`.

## The always-on deny list

Every mutating action runs through the deny list (`safety.EvaluateHardDenyFloor`, `<100 us`) and the runaway guard (`RunawayGuard`) before execution, even when `safety_probe` is `false`. Code: `internal/safety/hard_deny.go`, `internal/safety/safety.go`.

| Boundary | What is blocked or gated |
|---|---|
| Unsafe URLs (`open_url`) | Allows only clean `http://` and `https://` URLs (`<= 4096` bytes) with no userinfo, control/format characters, whitespace, or shell metacharacters. Local `file:///` viewer URLs (images, PDF, HTML, with no `..`) are allowed only in `minimal` safety mode with `AllowSudo`. Code: `internal/safety/url_luhn.go`. |
| Password fields (`AXSecureTextField`, `SecureInput`) | Any action targeting `AXSecureTextField` blocks immediately. When macOS reports system-wide `SecureInput`, keyboard actions (`type_text`, `press_key`, `hotkey`) block everywhere, while pointer actions block only when the target itself looks sensitive so unrelated windows stay usable. |
| Password vaults and Privacy/Security panes | Blocks actions inside or opening (`open_app`) protected apps and panes (tables below). On macOS, `ScreenCaptureEngine` also excludes vault apps via `SCContentFilter(display:excludingApplications:)`, and entering a denylisted app atomically wipes cached accessibility controls, cursor state, and insights. |
| Restricted system hotkeys | Blocks system-disruptive shortcuts mapped to `TierBlock` in `HotkeyRules`, including lock screen (`ctrl+cmd+q`), force quit (`cmd+opt+esc`), instant logout (`cmd+opt+shift+q`), `ctrl+opt+delete`, `ctrl+opt+backspace`, and Linux VT switches (`ctrl+opt+f1` through `ctrl+opt+f12`). Code: `internal/safety/local_rules.go`. |
| Destructive shell commands | Normalizes and tokenizes shell lines in both `type_text` and `run_shell` to block catastrophic commands: `rm -rf /` and critical root or home wipes, `sudo` (unless `AllowSudo`), `curl` or `wget` piped to or executed by `sh`/`bash`/`zsh`, `mkfs`, and `dd if=`. Code: `internal/safety/shell_rules.go`. |
| Payment card numbers | Blocks 13-19 digit Luhn-valid payment card numbers in `type_text` and `run_shell`, while allowing non-Luhn order and invoice numbers. Code: `internal/safety/url_luhn.go`. |
| Destructive, payment, and permission dialogs | Clicking any non-dismiss button or pressing `Return` or `Space` inside a destructive, irreversible, payment, or permission dialog escalates to `TierConfirmRequired`, even with `safety_probe: false`. |
| Runaway rate and count guard (`RunawayGuard`) | Limits the agent to 30 actions/s, 4,000 chars/s, and 100 consecutive mutating actions without user input (300 in `minimal` mode with `AllowSudo`), escalating to confirmation when exceeded. Code: `internal/safety/runaway_guard.go`. |
| Barge-in mutation hold (`HoldMutations`) | When you speak during an active turn, the server acquires a ref-counted hold (`Executor.HoldMutations`) before the decision gate classifies your words. While held, `Executor.WaitMutationHold` pauses every new mutating OS action so a running script cannot act before a stop, cancel, replace, or correction is classified. Code: `internal/server/turn_ingress.go`, `internal/actions/actions.go`. |

Protected apps and System Settings panes covered by the deny list (`internal/safety/hard_deny.go`):

| Category | Blocked names |
|---|---|
| Password managers | `1Password`, `Bitwarden`, `Keychain Access`, `LastPass`, `KeePass`, `Dashlane`, `Proton Pass`, `Enpass`, `NordPass`, `Apple Passwords` (`Passwords`), `Keeper` |
| OS authentication processes | `loginwindow`, `SecurityAgent`, `AuthHost` |
| Sensitive System Settings panes | `Privacy`, `Security`, `Accessibility`, `Screen Recording`, `Input Monitoring`, `Full Disk Access`, `FileVault`, `Passwords`, `Touch ID`, `Login` |

## Shell commands

`runShell` is an optional JS Canvas function (action kind `run_shell`). A script calls it inside `run_js`, and the Canvas passes the raw plaintext command to `actions.Executor`, which runs `safety.EvaluateHardDenyFloor`, `RunawayGuard`, and (when enabled) the full safety pipeline before the host runs it. It also blocks broad `pkill` commands, clamps command timeouts to `1..240` seconds (default `30` s), and kills the process group at the timeout. Code: `internal/jscanvas/host_tools.go`.

Any future tool that sends commands or code through base64 or another wrapper must run `safety.EvaluateHardDenyFloor` on the raw plaintext before encoding, so destructive shell commands or payment card numbers cannot be hidden.

## Direct browser actions (`browser_act`)

`browserAct` is an optional JS Canvas function (`browser_act` in logs). It talks directly to Chrome DevTools Protocol instead of sending OS pointer events. The planner enforces parallel guards before any DOM call reaches Chrome, and caps each batch at 20 ops. Code: `internal/live/planner_browser_act.go`, `internal/host/cdp/act.go`.

| Guard | What it does |
|---|---|
| Dry-run preview | Returns a preview result with zero DOM changes when dry-run mode is on. |
| Fail-closed tab check | Calls `InspectTabs` before any mutating op and blocks the whole batch (`browser_act blocked (fail-closed)`) if tab inspection fails. |
| Browser password vaults | Blocks mutations on `chrome://password-manager`, `chrome://settings/passwords`, `edge://settings/passwords`, `edge://wallet/passwords`, `brave://settings/passwords`, and `about:logins`. |
| Per-op safety checks | Runs `safety.EvaluateHardDenyFloor` and (when enabled) `safetyEng.Evaluate` on every mutating op (`fill`, `replace_text`, `select`, `press`, `click`), refusing the batch on `TierBlock` or `TierConfirmRequired`. |
| Host pause fence | Aborts mutating batches right away when the host safety state is yielded or paused. |
| DOM sensitive fields | Inside the page (`isSensitiveField`), refuses edits and key presses on `input[type="password"]` and elements with `autocomplete` tokens `cc-*`, `one-time-code`, `current-password`, or `new-password`, including shadow DOM and active-element focus. |
| Scope limits | Disables `browser_act` on point-only turns, question-only turns, dynamic screens, and goals that forbid CDP or browser devtools. The decision gate never calls `browser_act` directly. |

## The JS Canvas sandbox

All `run_js`, `uncomment_stage`, and `ApplyDecision` blocks run inside one warm Node.js subprocess communicating with Go over newline-delimited JSON RPCs. Every OS action flows back through `actions.Executor`. Code: `internal/jscanvas/worker_proc.go`, `internal/jscanvas/worker.js`.

### Node.js subprocess and VM isolation

| Control | Setting or limit | What it prevents |
|---|---|---|
| `--permission` | Enabled when Node >= 22.13 supports it | Restricts filesystem, `child_process`, and worker thread access in the Node subprocess. `--permission` does not block outbound sockets by itself; network access is blocked inside the VM context by omitting `fetch` and network globals. |
| `--disallow-code-generation-from-strings` | Always on | Blocks `eval()` and `new Function()` across outer and inner V8 realms so constructor-chain VM escapes fail. |
| `--max-old-space-size=128` | `128 MiB` | Caps V8 heap memory per worker subprocess. |
| `vm.createContext` options | `codeGeneration: { strings: false, wasm: false }` | Disables dynamic code generation and WebAssembly inside the VM context. |
| Stripped `cmd.Env` | `PATH`, `HOME`, `TMPDIR` (plus Windows system essentials on Windows) | Keeps `GEMINI_API_KEY`, admin tokens, and cloud credentials out of the Node process. |
| Linux `Pdeathsig` | `syscall.SIGKILL` (`internal/jscanvas/worker_proc_linux.go`) | Kills the Node worker immediately if the Go server exits unexpectedly. |
| Eval timeout kill | Worker killed and respawned on timeout | Breaks synchronous CPU infinite loops (`while (true) {}`) without hanging later turns. |

Inside the sandbox:

- **Read-only globals and JSON-only RPCs.** `worker.js` hides the internal `__rpc` hook in a closure and deletes `globalThis.__rpc`. It round-trips every RPC payload and error through `JSON.stringify` and `JSON.parse` so outer-realm objects cannot leak in. Every Screen-JS global is non-writable, non-configurable, and excluded from top-level binding hoisting.
- **Per-eval `req_id` isolation and RPC cap.** `worker.js` tracks active evals with `AsyncLocalStorage` and a monotonic `req_id`, aborting leftover pending RPCs when a block finishes or fails. Go drops any call whose `SessionID` or `ReqID` does not match the active eval. Both sides cap pending RPCs at `32` (`MAX_PENDING_RPCS` and `maxPendingRPCs`).

### Stage risk, comment parsing, and privacy pause

- **No final step that you did not ask for.** Before a planner script, a correction of the deep check or a stage runs, the decision gate reads your words, the script with the names of its controls, and what was done so far. A script that sends, buys, deletes, closes or accepts something you did not ask for does not run (`unasked` at 0.70 or more); the second time in a turn you are asked. Words you say while it runs are checked once before its next action, and stop it if they hold back a step still ahead. This check needs the network, and without an answer within 2.5 seconds the script runs. Turns that the planner only hears (`ADK_COMPUTER_USE_DIRECT_AUDIO=1`) have no words to check against and skip it. So it does not replace the deny list. Code: `internal/live/script_check.go`.
- **Fail-closed stage risk.** Every `// @stage:` defaults to `risk = "commit"`. Only an explicit `[risk=low]` tag with zero conflicting or malformed `[risk` tokens enters `DecisionManifest`. Code: `internal/jscanvas/stages.go`.
- **Pinned `ApplyDecision` checks.** `Canvas.ApplyDecision` validates all checks atomically before changing state. It checks that `Epoch` matches, `FrameID` is newer than the last committed frame, and no other block is running or queued. For staged runs it verifies `SlotRef` ID and SHA-256 `Hash`, `Risk == "low"`, and non-withheld status. It refuses to auto-tick the last open checklist item, and partial transcripts may run only `OpClick` or `OpScroll` with no checklist tick. Code: `internal/jscanvas/decision.go`.
- **Lexical comment scanner.** `scanJSCommentsAndClear` lexes single-quoted strings, double-quoted strings, template literals (including nested `${...}` expressions), block comments, and regex literals. Only genuine top-level whole-line `//` comments can update the plan (`// PLAN:`), checklist (`// [ ]`), ignore list (`// @ignore:`), or stages (`// @stage:`). `Canvas.AppendNote` escapes `@stage:` directives and scrubs secrets.
- **Full block during `PrivacyPaused`.** When you enter a denylisted app, `SecureInput` turns on, or the screen locks, the Canvas blocks reads, notes, manifest generation, `ApplyDecision`, transactional `store()` commits, and `classify()`. A blocked `classify()` returns `status: "privacy_paused"` without calling the model or attaching screenshots. In parallel, voice routing, the turn loop, and the stage watcher skip DOM/AX inspection, screenshots, and decision-gate calls, and `clickdriver.IsSensitiveControl` masks credential and PII fields before boxes reach the decision gate. Code: `internal/jscanvas/canvas.go`, `internal/decisions/clickdriver/sensitive.go`.

## Optional model checks and confirmations

### Default fast mode vs `safety_probe: true`

`safety_probe` defaults to `false`. That keeps the always-on deny list and `RunawayGuard` active while skipping `pre_move` and `CropDHash` round-trips (saving about 150-250 ms per click). Code: `internal/protocol/protocol.go`, `internal/server/server.go`.

Setting `safety_probe: true` turns on the full `safety.Engine` pipeline in order (`internal/safety/safety.go`):

1. **Deterministic local rules and runaway guard.** Runs `EvaluateLocalRules` (`internal/safety/local_rules.go`) alongside `RunawayGuard`.
2. **Tier-1 model probe (`DecisionsProbe`).** Classifies the action on the decision gate (`gemini-decision-2` via `internal/decisions/client.go`), falling back to `gemini-helium` if the Decisions endpoint returns HTTP 404 or 403.
3. **Tier-2 reasoning check (`ReasoningVerifier`).** Escalates uncertain Tier-1 verdicts to the planner (`gemini-helium`).
4. **Fail-closed fallback.** Timeouts, HTTP errors, missing credentials, or invalid responses return `TierConfirmRequired` (`SourceFailClosed`) in `standard` safety mode.

### Anti-stale target check and physical-click confirmation

- **Target crop preview and anti-stale verification.** Pointer actions returning `TierConfirmRequired` attach a clamped `240x108` JPEG crop (`target_crop_b64`, `target_crop_x`, `target_crop_y`) for the HUD crosshair preview. At commit time, the executor checks both `CropDHash` and the per-pixel L1 RGB delta (`patchL1PixelThreshold = 84`, tolerating at most `min(320, 0.3%)` changed pixels) and aborts if the target shifted or swapped. Code: `internal/actions/actions.go`.
- **Physical-click-only approval.** `safety.ErrNonPhysicalConfirmation` blocks voice transcripts and model tool calls from approving a confirmation gate or skipping a 3-second review pause (`ReviewPauseController`). On macOS, both `confirm_required` and `review_skip` require a recent untagged physical mouse-down (`lastPhysicalHudDown`) inside the button rect. `SafetyMonitor` suspends `user_yield` while a gate is open so moving your mouse to click "Allow once" never cancels it. Code: `internal/safety/review_pause.go`, `macos/Sources/AdkComputerUseMac/SafetyMonitor.swift`.

## Secrets on disk and memory

### Secret files, private directories, and API keys

- **No-symlink secret loading.** `--local-token-file`, `--admin-token-file`, and `--api-key-file` open files with `O_RDONLY|O_NOFOLLOW|O_NONBLOCK` on Unix, verify regular file mode and `0600` permissions (on Unix/macOS), read the secret, and delete the file immediately. Code: `cmd/adk-computer-use/main.go`, `cmd/adk-computer-use/secret_file_unix.go`.
- **Private runtime paths and permissions.** The server creates its data directory at `0700` and writes `admin_token` atomically at `0600`. When `~/Desktop` is absent, saved clips fall back to a per-user `0700` directory (`$XDG_RUNTIME_DIR/adk-computer-use/clips`, `~/.cache/adk-computer-use/clips`, or `<temp>/adk-computer-use-clips-<uid>`), and the host writes clip files with `O_CREATE|O_EXCL` at `0600`. On macOS, temporary secret files use `O_CREAT|O_EXCL` at `0600`, log and config writes use `O_NOFOLLOW` at `0600`, and setup scripts use `umask 077`. Code: `internal/host/hostcore/clip.go`.
- **Header-only API keys.** Model clients send Google AI Studio API keys only in the `x-goog-api-key` header, never in URL query strings, and strip the header on cross-host redirects. Code: `internal/decisions/client.go`, `internal/safety/safety.go`.

### SQLite memory and `MEMORY.md`

- **SQLite memory facts require approval.** Model-proposed memory facts enter SQLite with `approved=0` and stay out of prompts until you approve them via `POST /api/memory/{id}/approve`. Code: `internal/store/store.go`.
- **`MEMORY.md` updates without approval.** When a session with at least 2 user turns stops, one middle-actor (`gemini-3.5-flash-lite`) call merges durable preferences into `MEMORY.md` next to the database, and the planner reads it on every turn. Because there is no approval click, these code limits apply:
  - **User speech only.** The model sees only the current `MEMORY.md` and what you said or typed (`SessionContext.UserUtterances`). `SessionContext` keeps the 12 most recent interleaved user and assistant turns (typically up to about 6 user turns), including goals sent to `POST /api/run`. It never sees screen, DOM, AX, tool, or assistant text. The server excludes proactive directives built from screen content, ambient speech, transcripts rejected or replaced by Shadow STT, and speech during `PrivacyPaused`. Distillation skips any session that is privacy-paused or that connected to an OSWorld bridge host since the last context wipe. Code: `internal/live/session_context.go`, `internal/live/memory_distill.go`.
  - **Scrubbed, capped, atomic storage.** `WriteMemoryFile` runs `ScrubSecrets`, caps the file at 500 tokens (`2,000` characters), and replaces it atomically at `0600`. Reads refuse symlinks (`O_NOFOLLOW`) and apply the same scrub and cap, so text past the cap is ignored and dropped on the next write. The store discards an update if the file changed on disk while the model was running. Code: `internal/store/memory_file.go`.
  - **Resetting.** Review or clear `MEMORY.md` in Settings or on disk. `POST /api/memory/reset` clears `MEMORY.md`, SQLite facts, and the action audit log together.

## Web UI, overlays and recordings

- **Zero raw HTML sinks.** `web/src/` contains no `{@html}`, `innerHTML`, or `outerHTML` sinks. `web/src/lib/security.test.ts` scans all UI source files to block `{@html` and `innerHTML`.
- **Strict Content Security Policy.** The server attaches `StrictCSP`, `X-Content-Type-Options: nosniff`, and `X-Frame-Options: DENY` to every served HTML response, and `web/index.html` and `web/computer-use.html` include a matching `<meta>` CSP tag. `connect-src` allows only `'self'` and loopback WebSockets (`ws://127.0.0.1:*`, `ws://localhost:*`). Both policies set `object-src 'none'`, `frame-src 'none'`, `base-uri 'none'`, and `form-action 'none'`; the HTTP header also sets `frame-ancestors 'none'`. Code: `internal/server/auth.go`, `internal/server/http_api.go`.
- **Sanitized SVG and safe Swift bridges.** `overlays.SanitizeSVG` allowlists XML elements and attributes server-side, and the UI renders SVGs only inside `<img src="data:image/svg+xml;...">`. On macOS, `HudPanel.swift` and `OverlayManager.swift` pass structured arguments through `WKWebView.callAsyncJavaScript(..., arguments:)` instead of string-interpolating `evaluateJavaScript`. Code: `internal/overlays/overlays.go`, `macos/Sources/AdkComputerUseMac/HudPanel.swift`.
- **Status and replay redaction.** `GET /api/status` scrubs `SessionContextSnapshot`. `GET /api/sessions` and `GET /api/sessions/{id}` validate session IDs (`recorder.ValidSessionID`) against `^[a-zA-Z0-9._-]+$` (at most 128 characters) and check `filepath.Rel` against path traversal. Both routes strip Bearer tokens, API keys, emails, passwords, and payment card numbers with `recorder.ScrubSecrets`. Code: `internal/recorder/sessions.go`, `internal/server/http_api.go`.

## What this does not protect against

- **Untrusted services on the same computer.** Browsers share cookies across ports on `localhost` and `127.0.0.1`. `adk_cu_admin_<port>` prevents name collisions between multiple local servers, so you still need to trust other services running on your local host.
- **Routine risky actions when `safety_probe` is off.** By default (`safety_probe: false`), model safety checks, `pre_move`, and `CropDHash` target verification are disabled. Routine actions outside the deny list (such as sending an ordinary message or clicking a button outside a destructive dialog) run without pausing for approval unless you turn on `safety_probe: true`.
- **Residual risks in `MEMORY.md`.** `ScrubSecrets` is pattern-based, and the instruction to skip credentials, personal data, and rules that weaken safety checks is a prompt rather than a hard guarantee. Speech the microphone picks up from other people or media can enter `MEMORY.md` if the ambient filter accepts it. Text in `MEMORY.md` still cannot turn off the deny list or physical confirmations, which run in code.
- **Node.js versions before 22.13.** The server passes `--permission` only when the installed `node` binary supports it. Older Node versions still run with `--disallow-code-generation-from-strings`, the 128 MiB heap cap, and the stripped environment, without Node's permission model.
- **Lab setups with `AllowSudo` in `minimal` safety mode.** Enabling `AllowSudo` in `minimal` mode allows `sudo` commands and local `file:///` viewer URLs (images, PDF, HTML) through the deny list and raises the runaway consecutive-action cap from 100 to 300.
