# Architecture

This page follows one request from your voice to a click on the screen, then explains the parts around that path. Read the [README](../README.md#how-it-works) first for the short version. Coding agents should start from [`AGENTS.md`](../AGENTS.md), which maps each part to its files and symbols.

The agent is a Go server with no CGo, built on [ADK for Go](https://pkg.go.dev/google.golang.org/adk/v2) and Gemini. It controls a host: the macOS app, a Chrome browser over CDP, an experimental Linux desktop, or an OSWorld VM.

## The big picture

```mermaid
flowchart TD
  You["You<br/>voice or text"]
  Screen["Your screen<br/>frames and controls"]
  Listener["Listener<br/>speech to text"]
  Watcher["Stage watcher<br/>a timer, not a model"]
  Gate["Decision gate<br/>fast model, about 150 ms"]
  Planner["Planner<br/>writes scripts"]
  Canvas["JS Canvas<br/>sandboxed script and plan"]
  Exec["Executor<br/>safety checks"]
  Host["Host<br/>macOS, Chrome or Linux"]

  You --> Listener -->|"you ask"| Gate
  Screen -->|"the screen changes"| Watcher
  Watcher -->|"asks the gate again"| Gate
  Screen --> Gate
  Gate -->|"one simple step, or a stage the planner left"| Canvas
  Gate -->|"anything harder"| Planner
  Planner --> Canvas
  Canvas --> Exec --> Host --> Screen
```

Two things can wake the decision gate. You do, when you ask for something. The stage watcher does, when the screen changes and the planner left a stage on the Canvas for that moment. Either way the gate's answer runs through the same Canvas, executor and host.

The models never click. They produce JavaScript, the JavaScript Canvas (JS Canvas for short) runs it, and each call in the script passes the executor's safety checks before the host acts.

Everything that touches your computer runs through the Canvas. That includes local shortcuts such as "scroll down". It also includes the optional shell and browser functions (`runShell`, `viewFile`, `browserInspect`, `browserAct`), which a script calls like any other function when the host offers them. Two things stay outside: "stop", which must work even when a script is stuck, and shortcuts that only draw on the overlay. The test `TestCodeModeSingleExecutionSeam` fails if new code sends an action to the host any other way. Code: `internal/jscanvas/code_mode_guard_test.go`.

## The models

| Role | Default model | Job |
|---|---|---|
| Listener | `gemini-transcribe-live-1` | Turns your voice into text as you speak and notices when you stop or interrupt. |
| Shadow transcriber | `gemini-transcribe-1` | Transcribes the same audio again in the background to correct mishearings. |
| Decision gate | `gemini-decision-2` | Classifies each request and picks single steps in about 150 ms. It never writes code. |
| Middle actor | `gemini-3.5-flash-lite` | Writes the first, simple script of a turn without thinking time. |
| Planner | `gemini-helium` | Writes multi-step scripts and checks whether the task is really done. |

On Vertex AI the listener and the shadow transcriber run in `us` or `eu`, and the other three in `global`. To change a model, see [configuration](configuration.md).

## Follow one request

Say you tell the Mac app "log taxi 42.10, hotel 310 and lunch 18.50".

1. **The host streams audio and the screen.** The app sends 20 ms audio chunks and control messages over one WebSocket (`/host`) and JPEG frames over another (`/frames`). It also sends the visible buttons and fields from the accessibility tree or the DOM. Code: `internal/server/ws_host.go`.
2. **The listener transcribes.** Partial text arrives while you are still talking. The server may act early on a clear, reversible step such as a click or a scroll. Anything risky waits until you finish. Code: `internal/server/turn_ingress.go` (`OnPartial`), `internal/server/decision_stream_partial.go`.
3. **Shortcuts are checked first.** A local matcher handles commands such as "stop" or "scroll down" in microseconds, with no model call. A gate also keeps short replies to a question the agent asked in the last 12 seconds, so they are not mistaken for room chatter. Code: `internal/fastpath/fastpath.go`, `internal/routing/gate.go`.
4. **The decision gate classifies the request.** One call gets your words, the visible controls and a short summary of the JS Canvas (at most 900 bytes, no code). It returns two things in about 150 ms:
   - who the words are for: `act_now`, `ambient_ignore`, `cancel_stop`, `replace_active`, `append_active` or `wait_more`
   - a first action (click, scroll, run a stage, done), or `escalate_helium` when the task needs the planner

   Code: `internal/decisions/clickdriver/chokepoint.go`.
5. **Nothing visible happens until the request is confirmed.** To save time, the server starts writing the first script in parallel with step 4. Every click, overlay and spoken reply waits on a commit gate, so a request that turns out to be chatter leaves no trace. Code: `internal/live/commit_gate.go`.
6. **The turn is one loop.** Look at the fresh screen, ask the decision gate once, do what it says, look again. The answer from step 4 is the first round when the screen has not changed since. Code: `internal/live/one_gate.go` (`race`).
   - A clear click, scroll or low-risk stage becomes one line of JavaScript on the Canvas. Code: `internal/live/one_gate_decide.go`, `internal/jscanvas/decision.go` (`ApplyDecision`).
   - Anything else goes to the planner, which drafts its next script while the gate looks, so no time is lost. Our expense example needs typing, so it takes this path. Simple turns start on the middle actor and move up to the planner when needed, never back down.
   - "Finished" counts only with a picture of the result.
7. **The planner writes a script.** It answers with a `run_js` call. Code: `internal/live/turn_workflow.go` (one workflow node), `internal/live/turn_engine.go`, `internal/live/turn_engine_step.go`.
8. **The Canvas runs the script.** Before that, the decision gate answers one question: does this script take a step that cannot be undone and that you did not ask for? If so, the script does not run and the planner hears why: you did not ask for the step, held it back, or tied it to a price or status that does not hold right now, which it then has to read in the script right before the step. The second time in a turn you are asked. What you say while the script is written is part of the question. It covers every planner script that acts, every correction of the deep check and every stage, but not turns that the planner only hears (`ADK_COMPUTER_USE_DIRECT_AUDIO=1`), because there are no words to compare the script with. Without an answer within 2.5 seconds the script runs. Code: `internal/live/script_check.go`. A Node.js subprocess executes it in a sandbox. Each `click()` or `type()` is a call back into Go. Code: `internal/jscanvas/canvas.go`, `internal/jscanvas/worker.js`.
9. **The executor checks, then acts.** Before each action it applies the always-on deny list (password fields, password managers, card numbers, destructive shell commands), respects pauses and dry-run, and sends the action to the host. It can then compare screenshots to confirm that the screen changed, and it stops a loop that keeps clicking with no effect. Code: `internal/actions/actions.go`, `internal/safety/hard_deny.go`.
10. **The next round starts.** When the planner or the gate says that the task is finished and the gate is not sure, the planner model looks once more at that screen with a short fresh prompt (the deep check). It ends the turn, or it corrects the mistake and the loop goes on. Code: `internal/live/one_gate_check.go`.

Typed requests from the bar and `adk-computer-use run` (`POST /api/run`) enter at step 3 and skip the chatter check.

## When you interrupt

If you speak while the agent is working, the server does this in order:

1. It holds new clicks and keystrokes at once (`Executor.HoldMutations`), before it knows what you said.
2. The decision gate classifies the new words.
3. The server acts on the answer:
   - `append_active`: adds your words to the running turn as an extra instruction and releases the hold.
   - `cancel_stop`: cancels the turn and drops its queued actions.
   - `replace_active`: cancels the turn and starts a new one with the new request. Whatever the old turn has not done yet is lost, so below 0.78 your words are added to the running turn instead, and they win over what you asked before.

Each turn has an increasing ID, so a late result from a cancelled turn is dropped. Code: `internal/server/turn_controller.go`, `internal/live/planner_directives.go`.

## Inside the JS Canvas

The Canvas is one script that lives for the whole session. Besides code, it holds the plan as comments:

| Comment | Meaning |
|---|---|
| `// PLAN: <goal>` | The current goal. `// @plan: done` closes it. |
| `// [ ] <step>` and `// [x] #a0` | A checklist. Each item gets an ID such as `#a0`. |
| `// @ignore: "<label>"` | A control to leave alone. |
| `// @stage:<name> [risk=low] when: <condition>` | A commented-out block that the fast model may run when the condition is on screen. |

The rules that keep this safe and predictable:

- **Comments count only on success.** The plan, checklist and stages are saved only when the block that contains them finishes without error. Code: `internal/jscanvas/stages.go`.
- **Stages are risky unless marked otherwise.** Only a stage with an explicit `[risk=low]` can be run by the decision gate. Everything else is treated as `[risk=commit]`, and only the planner can run it.
- **The decision gate never sees code.** It reads the short summary (the manifest) and picks a stage ID or a control on screen. Before running anything, the server checks that the stage has not changed and that the screenshot is not stale.
- **Memory inside a session.** `store(key, value)` and `load(key)` carry facts across tabs and requests. A value can be up to 256 KiB, the total up to 1 MiB, and writes are kept only when the block succeeds.
- **The planner sees the plan first.** When the Canvas is shown to a model, the goal and open checklist items come first, so a tight token budget never drops them.
- **A confirmation stops the script.** If an action needs your click to approve it, the block halts there and nothing after it runs.
- **The sandbox.** The Node.js worker runs with `--permission` when the Node version supports it, with `eval` disabled, a 128 MB heap and a minimal environment. See the [security model](security-model.md).

## Between requests: the stage watcher

The planner can leave a standing plan, such as "tell me when the build finishes" or "circle the suggested answer on each new question". It writes the plan into the Canvas as dormant `[risk=low]` stages, a standing watch header (`// PLAN: [watch=on_change] ...` or `// PLAN: [watch=Ns] ...`), or both.

The stage watcher is the loop that notices when to look again. On each check it calls the same decision gate that handles your requests, with the same inputs: the screen, the visible controls and the Canvas summary. When a `[risk=low]` stage applies, the gate runs it directly without calling the planner; for `[watch=...]` co-pilot plans where no stage applies, a positive `plan_applies` decision wakes a read-only (`PointOnly`, overlay/`say`-only) planner pass. Code: `internal/server/canvas_stage_watcher.go`.

- **Asleep by default.** With no runnable `[risk=low]` stage and no `[watch=...]` standing plan on the Canvas, it makes no model calls.
- **How often it looks.** `// PLAN: [watch=on_change] ...` checks only when the screen, the controls or the Canvas change. `// PLAN: [watch=Ns] ...` checks every N seconds (2 to 30) and slows down while nothing changes. With no tag it checks every 2 seconds, slowing to 4 and then 8.
- **Limits.** One check runs at a time, at least 200 ms apart (with a 4 s minimum gap between low-diff co-pilot wakes to prevent timer-churn loops). A budget of 8 checks refills at one every 2 seconds. API errors back off up to 30 seconds, and a plan with no activity for 10 minutes is retired.
- **Idle for clicks, live for pointer co-piloting.** It skips checks while a request is running, a confirmation is pending, privacy is paused, or you are typing, clicking, dragging or scrolling. OS-mutating stages also wait while you move the pointer; `[watch=...]` overlay co-pilot plans can still wake in `PointOnly` mode while you move the mouse.
- **What one check does.** A single decision-gate call (about 140 ms) picks a stage, a read-only co-pilot wake, or nothing. Chosen stages run through `ApplyDecision`; co-pilot wakes run `PointOnly` with zero OS clicks or keystrokes.

Native hosts also report three system events (`handleOSReactiveEvent` in `internal/server/ws_host.go`):

- `os:workspace`: you switched to an app on the privacy deny list. Recording pauses, and the Canvas refuses reads, writes and `classify()` until you leave.
- `os:user_idle`: you started or stopped using the computer. The watcher yields while you are active.
- `os:notification_banner`: a banner is covering part of the screen.

## Memory across sessions

`MEMORY.md` keeps your lasting preferences between sessions. When a session with at least two requests ends, `gemini-3.5-flash-lite` merges new preferences into the file. It reads only what you said or typed, never screen text. The file is capped at 2,000 characters (about 500 tokens), scrubbed of secrets, and editable in Settings. Code: `internal/live/memory_distill.go`, `internal/store/memory_file.go`.

## What ADK provides and what this recipe adds

- **ADK for Go** provides the live streaming session (`agent.Agent`, `RunLive`) that the listener uses, and the workflow (`workflowagent`) that runs each turn as one node.
- **`google.golang.org/genai`** provides the model clients and the tool-call types.
- **This recipe** adds the request routing, the JS Canvas, the safety layers and the host adapters.

## Where to start reading

`adk-computer-use serve` starts in `cmd/adk-computer-use/main.go` (`runServe`). It opens the SQLite store and creates one `server.Hub` (`internal/server/server.go`), which owns the executor, the planner with its Canvas, the turn controller and the stage watcher.

| Folder | What it does | Open first |
|---|---|---|
| `cmd/adk-computer-use` | The CLI: `serve`, `host`, `run`, `stop` | `main.go` |
| `internal/server` | HTTP and WebSocket hub, request routing, stage watcher | `server.go`, `turn_ingress.go` |
| `internal/decisions` | Client and prompts for the decision gate | `clickdriver/chokepoint.go` |
| `internal/live` | Listener, turn loop, planner, memory | `one_gate.go`, `turn_engine.go` |
| `internal/jscanvas` | The JS Canvas and its Node.js worker | `canvas.go`, `worker.js` |
| `internal/actions` | The executor that every action passes through | `actions.go` |
| `internal/safety` | The deny list and the optional model checks | `hard_deny.go` |
| `internal/fastpath`, `internal/routing` | Instant shortcuts and the chatter gate | `fastpath.go`, `gate.go` |
| `internal/vision` | Screenshot hashing and change detection | `change_detector.go` |
| `internal/host` | Host adapters for Chrome CDP and Linux, plus the shared runtime | `hostcore/runtime.go` |
| `internal/store`, `internal/recorder` | Settings, `MEMORY.md` and session replays | `store.go` |
| `web/src`, `macos/` | The web UI and the native Mac app | `App.svelte` |

To add a host, an action or a model, see [extending](extending.md).

## When something goes wrong

| What you see | Likely cause | Look in |
|---|---|---|
| A short reply to the agent's question is ignored | The chatter check must keep short replies for 12 seconds after the agent asks something. | `internal/routing/gate.go`, `internal/server/turn_ingress.go` |
| A click or overlay appeared for a request that was then rejected | A side effect ran before waiting on the commit gate. | `internal/live/commit_gate.go`, `internal/jscanvas/decision.go` |
| `run_js` fails with `requires node binary` or a sandbox error | Node.js 22.13+ is not on `PATH`, or `ADK_COMPUTER_USE_NODE_PATH` points to the wrong file. | `internal/jscanvas/worker_proc.go` |
| A `// @stage:` never fires | The header lacks an explicit `[risk=low]`, the `[risk` tag is malformed, the stage sits inside a template literal, or it has used up its runs. | `internal/jscanvas/stages.go` |
| `ApplyDecision` returns `stale canvas epoch`, `stale frame` or `hash mismatch` | The Canvas was reset, another action already ran on that screenshot, or the stage changed after the decision gate read it. | `internal/jscanvas/decision.go` |
| An action is blocked as `repeated no-effect` | The same action left the screen unchanged, so the executor stopped the loop. | `internal/actions/actions.go`, `internal/vision/change_detector.go` |
| The confirmation card vanishes when you move the mouse to it | The mouse movement was treated as you taking over while a confirmation was pending. | `macos/Sources/AdkComputerUseMac/SafetyMonitor.swift`, `internal/actions/actions.go` |
| `browser_act` is blocked on a normal page | The tab could not be inspected, the URL is a password-manager page, or the target is a password field. | `internal/live/planner_browser_act.go`, `internal/host/cdp/act.go` |
| The bar or the web UI stops updating after a new server event | The new frame type is not forwarded to the host, or the UI reducer does not handle it. | `internal/server/ws_observer.go`, `web/src/lib/state.ts` |
| Web UI changes do not show up in the binary | The UI bundle was not rebuilt. Run `cd web && npm run build` before `go build`. | `internal/webui/embed.go` |

## Why it is built this way

- **Several small roles instead of one model.** Listening, routing, quick scripts and planning need different speeds. Once a turn moves up to the planner it stays there, so it does not bounce between models.
- **A script instead of one tool call per click.** A loop, a wait or a visual check (`classify()`, about 140 ms) runs inside one `run_js` block, which saves planner round trips. Each action in the script still passes the executor.
- **The decision gate picks, it does not write.** It chooses from stage IDs and on-screen controls. It cannot produce new code, so a fast model can act without being trusted with a script.
- **A local deny list always, model checks on request.** A model safety check on every click adds 150 to 250 ms. The local list runs in under 100 microseconds and cannot be turned off. The model checks are one setting away ("Check actions before they run").
- **A watcher that sleeps.** The stage watcher makes no model calls until a plan arms a low-risk stage or a `[watch=...]` standing plan. This caps cost and avoids two models giving conflicting advice.

## Glossary

| Term | Meaning | Code |
|---|---|---|
| Host | The app that captures the screen and performs input | `internal/host/hostcore/runtime.go` |
| Listener | Streaming speech to text with interruption support | `internal/live/live_agent.go` |
| Shadow STT | A second transcription that corrects the first | `internal/server/stt_shadow.go` |
| Turn | One request and everything done for it | `internal/server/turn_controller.go` |
| TurnIngress | The single entry point for voice, typed and API requests | `internal/server/turn_ingress.go` |
| Decision gate (chokepoint) | The fast model call that classifies a request and picks a first action | `internal/decisions/clickdriver/chokepoint.go` |
| Commit gate | Holds all side effects until a request is confirmed | `internal/live/commit_gate.go` |
| Mutation hold | Pauses new clicks and keystrokes while an interruption is classified | `internal/actions/actions.go` |
| TurnEngine | Runs a turn as one loop: fresh screen, one look by the decision gate, one action | `internal/live/one_gate.go`, `internal/live/turn_engine.go` |
| Deep check | The last look at a result that the decision gate is not sure about | `internal/live/one_gate_check.go` |
| JS Canvas | The persistent sandboxed script with plan, checklist, stages and store | `internal/jscanvas/canvas.go` |
| Manifest | The short, code-free summary of the Canvas shown to the decision gate | `internal/jscanvas/decision.go` |
| Stage | A commented-out block in the Canvas with a trigger condition | `internal/jscanvas/stages.go` |
| Stage watcher | The background loop that fires low-risk stages between requests | `internal/server/canvas_stage_watcher.go` |
| Hard-deny floor | The always-on local deny list | `internal/safety/hard_deny.go` |
| SessionContext | Shared session state, scrubbed of secrets, that survives reconnects | `internal/live/session_context.go` |
| FrameMailbox | Holds the latest screenshot and its perceptual hash | `internal/live/live.go` |
| Flight Recorder | Optional session recording with redacted replay | `internal/recorder/recorder.go` |
