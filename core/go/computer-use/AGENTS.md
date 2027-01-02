# ADK Computer Use: agent guide

This guide maps every core interface, entry point, build command, and invariant of the ADK Computer Use recipe, a real-time voice, vision, and overlay desktop agent built on `google.golang.org/adk/v2` and Gemini. It defaults to Google AI Studio (`GEMINI_API_KEY`) with opt-in Vertex AI (listener and Shadow STT on `us`/`eu`; decision gate, middle actor, and planner on `global`). It supports native macOS (`14.2+`), experimental Linux (X11/Wayland), and an isolated Chrome CDP sandbox, and the pure-Go server also cross-compiles on Windows.

If you are an agent looking to drive a live desktop through a running `adk-computer-use` server, read [`skills/computer-use/SKILL.md`](skills/computer-use/SKILL.md).

This file has two halves: [Studying the recipe](#what-this-recipe-teaches) and [Maintaining the code](#maintaining-the-code).

| Role | Model |
|---|---|
| Listener | `gemini-transcribe-live-1` |
| Shadow STT | `gemini-transcribe-1` |
| Decision gate | `gemini-decision-2` |
| Middle actor | `gemini-3.5-flash-lite` |
| Planner | `gemini-helium` |
| Rescue | `gemini-4-neon` (fails over to `gemini-helium`) |

## What this recipe teaches

### 1. Turn ingress, decision chokepoint and speculative commit

Routes voice, typed, and API requests through one turn lifecycle so no action executes before the request is confirmed.

**Start here**
- `internal/server/turn_ingress.go` -> `TurnIngress`
- `internal/server/turn_controller.go` -> `TurnController`, `TurnLease`
- `internal/decisions/clickdriver/chokepoint.go` -> `EvaluateChunkChokepoint`
- `internal/live/commit_gate.go` -> `TurnCommitGate`

**Copy this**
- Monotonic turn IDs and generations.
- Single-pass hedged chokepoint (~148 ms).
- `HoldMutations` barge-in pause.
- Zero-side-effect commit gating before any tool mutates external state.

**Specific to this recipe**
- Shadow STT (`internal/server/stt_shadow.go`).
- Streaming partial probing (`internal/server/decision_stream_partial.go`).
- Live voice `TurnInbox` patching (`internal/live/turn_inbox.go`).

Deep dive: [docs/architecture.md#follow-one-request](docs/architecture.md#follow-one-request) and [docs/architecture.md#when-you-interrupt](docs/architecture.md#when-you-interrupt).

### 2. Step execution and JS Canvas

Unites fast single-step decision-gate actions with multi-step planner code execution on one persistent sandboxed JS Canvas.

**Start here**
- `internal/live/turn_workflow.go` -> `NewTurnWorkflow`, `runTurnWorkflow`
- `internal/server/turn_workflow.go` -> `Hub.TurnWorkflowAgent`
- `internal/live/turn_engine.go` -> `TurnEngine`
- `internal/live/one_gate.go` -> `race` (one round), `one_gate_decide.go` -> `accept`, `one_gate_check.go` -> `finishDeepCheck`, `script_check.go` -> `refuseScript` (no final step that the user did not ask for)
- `internal/jscanvas/canvas.go` -> `Canvas`
- `internal/jscanvas/decision.go` -> `ApplyDecision`

**Copy this**
- One loop per turn: fresh screen, one look by the decision gate while the planner already drafts, one action, fresh screen.
- ADK Go v2 `workflowagent` with that loop as its one node (`turn_loop`).
- Fast decision-gate ops (`ApplyDecision`) paired with planner code synthesis (`run_js`, `uncomment_stage`) on a warm `--permission` Node.js 22.13+ VM (`internal/jscanvas/worker_proc.go`).
- Zero-thought middle actor (`gemini-3.5-flash-lite`) escalating stickily to the planner (`gemini-helium`), which also takes a last look at results the gate is not sure about.

**Specific to this recipe**
- 0..1000 Screen-JS DSL.
- `32x20` and `8x8` bitmap-grid grounding (`internal/decisions/clickdriver/bitmap_grid.go`).
- Optional host functions inside the Canvas: `runShell`, `viewFile`, `recallDoc`, `waitSeconds`, `browserInspect`, `browserAct` (`internal/jscanvas/host_tools.go`).

Deep dive: [docs/architecture.md#inside-the-js-canvas](docs/architecture.md#inside-the-js-canvas).

### 3. Layered desktop and VM safety

Combines an always-on local deny list, optional fail-closed model checks, physical confirmations, and a hardened Node VM sandbox.

**Start here**
- `internal/safety/hard_deny.go` -> `EvaluateHardDenyFloor`
- `internal/safety/safety.go` -> `Engine`, `Backend`, `Verifier`
- `internal/jscanvas/stages.go` -> `scanJSCommentsAndClear`

**Copy this**
- Always-on `< 100 us` deny list (`internal/safety/shell_rules.go` shell tokenizer, `internal/safety/url_luhn.go` URL and Luhn checks, password vaults).
- Fail-closed model probe (`DecisionsProbe` in `internal/safety/safety.go`).
- Physical-click confirmation (`ReviewPauseController` in `internal/safety/review_pause.go`).
- Hardened Node VM (`--permission`, `--disallow-code-generation-from-strings`, fail-closed `[risk=low]` stages).

**Specific to this recipe**
- macOS `SecureInput` and AX password-field detection.
- OS runaway guardrails.

Deep dive: [docs/security-model.md](docs/security-model.md).

### 4. Action executor, host runtime and overlays

Decouples safety-checked desktop execution from OS-specific host adapters over an authenticated transport.

**Start here**
- `internal/actions/actions.go` -> `Executor`, `HoldMutations`, `HostBridge`, `Execute`, `ExecuteContinuation`
- `internal/host/hostcore/runtime.go` -> `HostRuntime`, `HostDriver`
- `internal/vision/change_detector.go` -> `Changed`
- `internal/overlays/catalog.json`

**Copy this**
- Narrow `HostDriver` port behind shared `HostRuntime`.
- Ref-counted `HoldMutations` and dry-run preview (`actions.WithDryRun`).
- No-effect circuit breaker and secret redaction (`RedactArgs`).
- HMAC `/host` transport.

**Specific to this recipe**
- Unified `vision.Changed` (dHash, RGB delta, ROI pixel hash).
- `240x108` confirm crops.
- Shared overlay primitive catalog (`internal/overlays/catalog.json`).

Deep dive: [docs/extending.md](docs/extending.md).

### 5. Shared state, frame mailbox and standing memory

Keeps session context, the latest screenshot, the JS Canvas head, and durable user preferences bounded and scrubbed across reconnects.

**Start here**
- `internal/live/session_context.go` -> `SessionContext`
- `internal/live/live.go` -> `FrameMailbox`, `ResolveLiveConfig`
- `internal/store/memory_file.go` -> `ReadMemoryFile`, `WriteMemoryFile`
- `internal/live/memory_distill.go` -> `DistillSessionMemory`

**Copy this**
- Bounded, secret-scrubbed, reconnect-safe session context.
- Lock-free latest-frame mailbox.
- Persistent Canvas head (`RenderDocument` in `internal/jscanvas/canvas.go`) and transactional `store`/`load`.
- Plain-Markdown `MEMORY.md` with 500-token standing preferences auto-distilled from user turns only.

**Specific to this recipe**
- Perceptual `dHash` motion gating.
- Atomic denylist wipe when a sensitive app takes focus.

Deep dive: [docs/architecture.md#memory-across-sessions](docs/architecture.md#memory-across-sessions).

### 6. Event-driven Canvas stage watcher

Drives pre-authored low-risk JS Canvas stages between user turns without waking the planner.

**Start here**
- `internal/server/canvas_stage_watcher.go` -> `canvasStageWatcher`
- `internal/decisions/clickdriver/chokepoint.go` -> `EvaluateCanvasTick`

**Copy this**
- Event-driven, single-flight background stage watcher (`< 1 us` idle cost, zero API calls when unarmed).
- Pre-authored `[risk=low]` stages executed via `EvaluateCanvasTick` -> `Canvas.ApplyDecision` (~150 ms).
- Token-bucket rate limiting and exponential error backoff.

**Specific to this recipe**
- Perceptual dHash wake gating.
- `2s->4s->8s` static fallback heartbeat.

Deep dive: [docs/architecture.md#between-requests-the-stage-watcher](docs/architecture.md#between-requests-the-stage-watcher).

## Maintaining the code

Always rebuild `web/` after editing `web/src/` because `internal/webui` embeds `internal/webui/dist/` via `go:embed`.

```bash
# 1. Web UI typecheck, security tests (zero {@html}, strict CSP), and embedded bundle
cd web && npm run check && npm test && npm run build

# 2. Cross-OS pure-Go build & vet
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build ./cmd/adk-computer-use && CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go vet ./...
CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build ./cmd/adk-computer-use && CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go vet ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./cmd/adk-computer-use && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go vet ./...

# 3. Offline Go tests with race detector
go test -short -race -parallel=4 -count=1 ./...

# 4. Offline deterministic Agents CLI contract checks (no API key required; see docs/hillclimbing.md for `make eval` / `make acc`)
make eval-contracts

# 5. Native macOS companion app (macOS 14.2+, Swift 5.9+)
macos/build-app.sh --logs
```

### Key invariants

- **JS Canvas and decision gate boundary**
  - Every direct decision-gate action (`OpRun`, `OpClick`, `OpScroll`, `OpIgnore`, checklist tick) must enter `jscanvas.Canvas` through `ApplyDecision`.
  - Never execute raw JS from `gemini-decision-2`.
  - Every OS action, optional host function and OS-mutating shortcut runs through `jscanvas.Canvas`; model tools stay `run_js` and `uncomment_stage` only (`TestCodeModeSingleExecutionSeam` in `internal/jscanvas/code_mode_guard_test.go`). `stop` and overlay-only shortcuts stay outside the Canvas queue.
  - Never bypass `Epoch`, `FrameID`, `SlotRef` hash, `[risk=low]`, or `PrivacyPaused` checks.
  - Keep Node VM workers on `--permission`, `--disallow-code-generation-from-strings`, `--max-old-space-size=128`, stripped env (`minimalWorkerEnv`), and Linux `Pdeathsig: SIGKILL`.

- **Barge-in and standing memory**
  - Active-turn voice routing in `TurnIngress` acquires `Executor.HoldMutations()` before `EvaluateChunkChokepoint`.
  - `MEMORY.md` stays capped at 500 tokens (`2000` chars).
  - `MEMORY.md` is scrubbed of secrets, read with `O_NOFOLLOW`, and written atomically with `0600`.
  - `MEMORY.md` receives only user turns, never untrusted screen text, and never overrides safety rules.

- **Loopback and auth**
  - The server binds loopback by default.
  - `ADK_COMPUTER_USE_CONTAINER_BIND=1` allows container `0.0.0.0` port-forwarding while keeping strict loopback `Host` checks and suppressing UI `Set-Cookie`.
  - `POST /api/run` requires the `X-ADK-CU-Admin-Token` header only; cookies are rejected.
  - Protected mutating and sensitive read routes (`GET /api/sessions*`, `/api/audit`, `/api/memory*`, `/api/app-notes`, `/api/settings`, `/api/hosts`, `/api/overlays`, bare `/api/pair/status`, `/api/frame/latest`) require `X-ADK-CU-Admin-Token` or the port-scoped `adk_cu_admin_<port>` cookie.
  - `GET /api/status` stays open for basic preflight/health probes and returns `session_context`, `turn_controller`, `hosts`, `pending_pairs`, and `recording_dir` only with admin auth.
  - Never skip the always-on deny list (hard-deny floor) or physical-click confirmation checks (`confirm_required`, `review_skip`).

- **Cross-layer frames**
  - Forward any HUD state frame added on the server to `/host` in `Hub.broadcastAll` (`internal/server/ws_observer.go`).
  - Handle every forwarded frame in `macos/Sources/AdkComputerUseMac/HostClient.swift`, `web/src/lib/state.ts` (`reduceComputerUseFrame`, ending with `default: return state`), and `web/src/lib/client.svelte.ts`.

- **Web UI security**
  - Keep zero `{@html}`, `innerHTML`, or `outerHTML` in `web/src/` (`{@html` and `innerHTML` are enforced by `web/src/lib/security.test.ts`).
  - Never interpolate JSON into `WKWebView.evaluateJavaScript`; use `callAsyncJavaScript(..., arguments:)`.

- **macOS Accessibility**
  - Never call `AXUIElementSetMessagingTimeout` on `AXUIElementCreateSystemWide()`.
  - Scope short timeouts to individual app, window, or element refs.
  - Keep `HudPanel` and `OverlayWindow` non-activating, with `sharingType = .none` on `HudPanel`.

- **Zero hardcoded keyword tables**
  - Keep routing and safety logic structural or model-driven, without hardcoded English phrase lists.

- **License headers**
  - Every tracked source file (`.go`, `.ts`, `.js`, `.svelte`, `.swift`, `.py`, `.sh`, `.css`, `.html`, `.yaml`, excluding `internal/webui/dist/`) carries the `Copyright 2026 Google LLC` Apache-2.0 header.
