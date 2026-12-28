# Extending ADK Computer Use

This page gives short recipes for adding a new host, a desktop action, a JS Canvas function, or a different model. Read [Architecture](architecture.md) first so you know how requests move through the server.

## 1. Add a new OS host adapter

The server sends desktop actions to any connected host through `actions.HostBridge`, implemented by `*server.Hub` over the authenticated `/host` and `/frames` WebSockets. Code: `internal/actions/actions.go`, `internal/server/host_bridge.go`.

To add a Go host target run as `adk-computer-use host <target>`:

1. Create a package under `internal/host/<target>/`. Use `internal/host/linux/linux.go` or `internal/host/cdp/cdp.go` as a reference.
2. Implement `hostcore.HostDriver` and pass it to `hostcore.NewHostRuntime(driver, hostcore.RuntimeConfig{...})`. Code: `internal/host/hostcore/runtime.go`.

   | Method | What it does |
   |---|---|
   | `Hello() map[string]any` | Return the host platform, version and capability flags. |
   | `CaptureFrame(ctx, force) error` | Capture a screenshot and submit it with `rt.PushFrame(ctx, hostcore.FrameInput{...})`. |
   | `CaptureCropPHash(ctx, x, y) (string, error)` | Return a 64-bit perceptual hash around normalized `(x, y)` to check for screen changes before acting. |
   | `ExecuteAction(ctx, cmd) (hostcore.ActionOutcome, error)` | Run one desktop action and return its status and ack. |

   `hostcore.HostRuntime` handles the `/host` and `/frames` WebSockets, a 1 s heartbeat, periodic and on-demand frame capture, diff-gated frame sending, control messages, a FIFO action queue with bounded deduplication, and cancellation.

3. Reuse the shared helpers in `internal/host/hostcore` and `internal/host/overlayrender` instead of rewriting pairing, WebSockets or pointer math:

   | Helper | File | What it does |
   |---|---|---|
   | `LoadCreds`, `SaveCreds`, `PairWithServer` | `internal/host/hostcore/creds.go` | Load, save and pair host credentials. |
   | `DialAuthenticatedWS` | `internal/host/hostcore/ws.go` | Open HMAC-SHA256 `/host` and `/frames` WebSockets. |
   | `NormalizeFrame`, `VerifyCropDHash` | `internal/host/hostcore/frame.go` | Resize frames to the wire cap and compare crop hashes. |
   | `BezierPath`, `ScaleNorm`, `YieldTracker` | `internal/host/hostcore/pointer.go` | Map `0..1000` coordinates to pixels, move smoothly and detect user takeover. |
   | `overlayrender.Render` | `internal/host/overlayrender/render.go` | Draw overlays into a native BGRA buffer. |

4. Follow the host safety rules:
   - **Never pass typed text in process `argv`.** Pipe it over stdin or use native OS input APIs.
   - **Release buttons and modifier keys in `defer`.** Use a fresh short `context.Background()` so cancellation never leaves a key stuck down.
   - **Send full `ax_info` snapshots.** Omitted fields must reset cleanly when focus moves to another app.
   - **Require physical user input for gates.** Only real mouse or keyboard input can approve `confirm_required` or `review_skip`.

5. Register the runner in `cmd/adk-computer-use/hosts.go` (or a build-tagged file in `cmd/adk-computer-use/`) with `RegisterHost("<target>", runHostTarget)`. Code: `cmd/adk-computer-use/main.go`.
6. Verify that pure-Go cross-OS builds and host tests pass:

   ```bash
   CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build ./cmd/adk-computer-use && CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go vet ./...
   CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build ./cmd/adk-computer-use && CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go vet ./...
   CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./cmd/adk-computer-use && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go vet ./...
   go test -short -race -count=1 ./internal/host/...
   ```

## 2. Add a desktop action

Add a host-executed `ActionKind` when the host needs a new low-level input or capture primitive.

1. Add the constant and include it in `ActionKind.Valid()`. Code: `internal/protocol/protocol.go`.
2. Add safety handling:
   - Update `safety.EvaluateHardDenyFloor` if the action can touch secrets, URLs, files or shell commands. Code: `internal/safety/hard_deny.go`.
   - Update `safety.EvaluateLocalRules` and `safety.IsSafeNavigationAction` to classify the action as mutating or non-mutating. Code: `internal/safety/local_rules.go`.
3. Wire execution, dry-run preview, visual change detection (`internal/vision/change_detector.go`) and no-effect circuit-breaker keys in `actions.Executor.Execute`. Code: `internal/actions/actions.go`.
4. Implement the action handler in each host:
   - macOS: `macos/Sources/AdkComputerUseMac/`
   - Linux: `internal/host/linux/linux.go`
   - Chrome CDP: `internal/host/cdp/cdp.go`
5. Test your changes:

   ```bash
   go test -race -count=1 ./internal/protocol/... ./internal/safety/... ./internal/actions/...
   ```

## 3. Add a JS Canvas function

The planner has two tools, `run_js` and `uncomment_stage`. Everything else it can do is a function that a script calls inside the JS Canvas. There are two kinds. Screen functions such as `click` are always available. Host functions are optional and exist only when the host offers them for the turn:

| Function | What it does |
|---|---|
| `runShell`, `viewFile` | Run a shell command or read a file on the host. |
| `recallDoc` | Read back long shell output saved earlier in the turn. |
| `waitSeconds` | Wait for a slow job without blocking the script timer. |
| `browserInspect`, `browserAct` | Read or change a Chrome page over CDP. |

### Add a screen function

1. Add the helper function in `internal/jscanvas/worker.js`, expose it on `screen` and `dslGlobals`, and add its name to `RESERVED_DSL_GLOBALS`.
2. Handle its RPC `op` in `Canvas.executeBlock`. Code: `internal/jscanvas/canvas.go`.
3. Add its TypeScript signature to `plannerJSScreenDTS` so the planner knows how to call it. Code: `internal/live/planner_js_act.go`.

### Add an optional host function

1. Add a callback field to `jscanvas.HostTools`. Code: `internal/jscanvas/host_tools.go`.
2. Handle its RPC `op` in `Canvas.executeBlock`. Refuse the call unless the turn turned the capability on (`AllowShell` or `AllowBrowser`), and refuse it during a privacy pause or a point-only turn. Code: `internal/jscanvas/canvas.go`.
3. Wire the per-turn callback in `TurnEngine.buildJSHostTools`. Code: `internal/live/turn_engine_step.go`.
4. Add its TypeScript signature to `plannerJSShellDTS` or `plannerJSBrowserDTS`. `applyJSActionsToToolsAndPrompt` appends those to the prompt only when the capability is on. Code: `internal/live/planner_js_act.go`.

Do not add a new top-level model tool. `TestCodeModeSingleExecutionSeam` keeps the tool list at `run_js` and `uncomment_stage` and fails if an action reaches the host outside the Canvas. Code: `internal/jscanvas/code_mode_guard_test.go`.

### Safety checklist for new handlers

Apply every requirement below to any new JS Canvas function:

- **Wait on the commit gate.** Call `TurnCommitGate.Wait(ctx)` before any mutating OS call, overlay update or visible side effect so a rejected speculative turn leaves no trace. Code: `internal/live/commit_gate.go`.
- **Honor dry-run.** If the handler bypasses `actions.Executor` (as `browser_act` does), check `Executor.IsDryRunContext(ctx)` or `Executor.IsDryRun()` and return a preview without changing state. Code: `internal/actions/actions.go`.
- **Run the deny list on plaintext.** Call `safety.EvaluateHardDenyFloor` on raw inputs before any encoding or wrapping. Code: `internal/safety/hard_deny.go`.
- **Run optional model checks.** When `safetyEng.ChecksEnabled()` is true, call `safetyEng.Evaluate(ctx, sctx)` and stop on block or confirmation verdicts. Code: `internal/safety/safety.go`.
- **Record completed actions.** Call `SessionContext.RecordAction` after each finished call so later turns and replays see it. Code: `internal/live/session_context.go`.

Add unit tests covering dry-run, deny-list blocking, commit-gate rejection and concurrent access, then run:

```bash
go test -race -count=1 ./internal/jscanvas/... ./internal/live/...
```

## 4. Swap models, workflow nodes or safety checks

The server resolves models in `internal/live/model_roster.go`, `internal/live/live.go` and `internal/live/planner_models.go`.

### Override models without rebuilding

Update `live_model`, `planner_model` or `decisions_model` in Control Center Settings or via `PATCH /api/settings`. Code: `internal/server/http_api.go`.

You can also override models and routing behavior with environment variables:

| Variable | Default | What it does |
|---|---|---|
| `ADK_COMPUTER_USE_LIVE_MODEL` | `gemini-transcribe-live-1` | Sets the listener model for streaming voice. |
| `ADK_COMPUTER_USE_DECISIONS_MODEL` | `gemini-decision-2` | Sets the decision gate model. |
| `ADK_COMPUTER_USE_FLASH_LITE_MIDDLE` | `1` (enabled) | Enables the `gemini-3.5-flash-lite` middle actor. Set `0` to disable it. |
| `ADK_COMPUTER_USE_PLANNER_MODEL` | `gemini-helium` | Sets the planner model. |
| `ADK_COMPUTER_USE_COMPLEX_MODEL` | `gemini-helium` | Sets the escalated planner model for multi-step and recovery turns. |
| `ADK_COMPUTER_USE_DEEP_THINKING` | `low` | Sets the thinking level (`low`, `medium` or `high`) for deep planner turns. |
| `ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH` | `1` (enabled) | Runs a speculative middle-actor draft in parallel with the decision gate. Set `0` to disable it. |
| `ADK_COMPUTER_USE_BITMAP_DECISION` | `1` (enabled) | Enables bitmap-grid grounding in the decision gate. Set `0` to disable it. |

Keep three rules when changing models:

- **Keep thinking level and image resolution steady during a turn.** Changing `thinking_level` or global `MediaResolution` mid-episode invalidates the KV cache, so only change them when escalating on a stall.
- **Keep the middle actor at zero thought with one-way escalation.** `gemini-3.5-flash-lite` runs at `ThinkingLevelMinimal` and escalates stickily to `gemini-helium` so a turn never oscillates between models.
- **Keep Vertex AI regions split.** The listener (`gemini-transcribe-live-1`) and shadow transcriber (`gemini-transcribe-1`) stay on `us` or `eu`, while the decision gate (`gemini-decision-2`), middle actor (`gemini-3.5-flash-lite`) and planner (`gemini-helium`) stay on `global`.

### Add a turn workflow node

1. Add a `workflow.NewFunctionNode` and wire its route in `NewTurnWorkflow`. Code: `internal/live/turn_workflow.go`.
2. Update `Planner.allowDecisionGate` if the new node changes when the decision gate runs. Code: `internal/live/step_runner.go`.
3. Test with `go test -race -count=1 ./internal/live/...`.

### Add a custom safety classifier

1. Implement `safety.Backend` (`Evaluate(ctx, sctx)`) for a Tier-1 check or `safety.Verifier` (`Evaluate(ctx, sctx, tier1)`) for a Tier-2 check. Code: `internal/safety/safety.go`.
2. Inject your implementation through `safety.EngineConfig` (`Probe` or `Verifier`).
3. Test with `go test -race -count=1 ./internal/safety/...`.

## 5. Add an evaluation case

All end-to-end evals run against local `httptest.NewServer` fixtures inside an isolated ephemeral Chrome CDP sandbox (`evalstack.Start` in `internal/evalstack/evalstack.go`, backed by `internal/host/cdp/cdp.go`), never touching real user profiles.

- **Offline deterministic contract regressions**: add JSON cases under `evals/datasets/` and run `make eval-contracts` (`agents-cli eval` against the offline loopback server; no API key required).
- **Live Chrome CDP evaluations**: extend the seeded fixtures in `internal/evalfix/humanloop/`, run `make eval`, and compare Run Bundles in Agent Command Center (`make acc`). See [docs/hillclimbing.md](hillclimbing.md) and [evals/README.md](../evals/README.md).

