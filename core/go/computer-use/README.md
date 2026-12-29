<div align="center">
  <img src="macos/Resources/AppIcon.png" alt="ADK Computer Use icon" width="84" />
  <h1><code>adk-computer-use</code></h1>
  <p>Four Gemini models sharing one persistent JavaScript Canvas: ~150 ms desktop reflexes and long-horizon planning, without a specialized computer-use model.</p>

  <p>
    <a href="#quickstart">Quickstart</a> &nbsp;&nbsp;|&nbsp;&nbsp;
    <a href="#how-it-works">How it works</a> &nbsp;&nbsp;|&nbsp;&nbsp;
    <a href="#staying-in-control">Staying in control</a> &nbsp;&nbsp;|&nbsp;&nbsp;
    <a href="#hillclimbing-with-agents-cli">Hillclimbing</a> &nbsp;&nbsp;|&nbsp;&nbsp;
    <a href="#build-your-own-with-a-coding-agent">Build your own</a> &nbsp;&nbsp;|&nbsp;&nbsp;
    <a href="#docs">Docs</a>
  </p>
</div>

---

This recipe demonstrates a **Decision-Driven JS Canvas** architecture built with Gemini and [ADK Go Workflows](https://pkg.go.dev/google.golang.org/adk/v2/workflow). You speak or type; the agent sees your screen, draws click-through overlays, and drives your Mac, an isolated Chrome CDP sandbox, or Linux. Rather than relying on one slow vision model for every click, four specialized Gemini models collaborate in code mode around one living JavaScript script.

<details>
<summary>See what it can do (demos &amp; GIFs)</summary>

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/demo-journey.gif" alt="Animated workflow illustration: someone asks the agent to sketch App, API, Cache and DB on a whiteboard and ask Gemini to describe it. The agent draws the four boxes and arrows, captures a screenshot, switches to the Gemini tab, pastes the image and sends the prompt, and Gemini describes the diagram." width="860" />
  <p><em>End-to-end whiteboard-to-Gemini workflow (animated illustration).</em></p>
</div>

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/mouse-games-demo.gif" alt="Real-time mouse games arena demo showing fast desktop reflexes." width="860" />
  <p><em>Real-time desktop reflexes on interactive mouse games.</em></p>
</div>

</details>

> [!NOTE]
> Sample code for learning and experiments. Not an officially supported Google product.

## Quickstart

Needs **Go 1.26+**, **Node.js 22.13+** (older Node 22 builds lack `--permission` for the sandboxed `jscanvas` JS VM worker; also used to build `web/`), and a **[Google AI Studio API key](https://aistudio.google.com/apikey)** (or Vertex AI below). macOS 14.2+ also needs Xcode CLT (`xcode-select --install`).

### 1. Set credentials

```bash
export GEMINI_API_KEY="YOUR_AI_STUDIO_API_KEY"
```

<details>
<summary>Alternative: use Vertex AI instead of Google AI Studio</summary>

```bash
gcloud auth application-default login
export GOOGLE_GENAI_USE_VERTEXAI=true
export GOOGLE_CLOUD_PROJECT="YOUR_PROJECT_ID"
export ADK_COMPUTER_USE_LOCATION="us"
```

Note: on Vertex AI, `gemini-transcribe-live-1` and `gemini-transcribe-1` run on `us`/`eu`, while `gemini-decision-2`, `gemini-3.5-flash-lite`, and `gemini-helium` stay on `global`.

</details>

### 2. Install & run

**macOS** (downloads recipe, builds app + server + CLI; prompts for your key if unset; toggle with `Option+Space`):

```bash
git clone --depth 1 --filter=blob:none --sparse https://github.com/google/adk-recipes.git && cd adk-recipes && git sparse-checkout set core/go/computer-use && ./core/go/computer-use/macos/build-app.sh
```

**Linux or Chrome sandbox** (installs directly with Go; UI at `http://127.0.0.1:4848/`):

```bash
go install github.com/google/adk-recipes/core/go/computer-use/cmd/adk-computer-use@main
adk-computer-use serve

# Second terminal: isolated Chrome sandbox OR Linux desktop (pair at :4848/#setup)
adk-computer-use host sandbox --fixture /2048
adk-computer-use host linux --overlay
```

Verify your install, credentials, live LLM auth, and OS permissions (dry-run by default; add `--apply` to apply recommended fixes or open macOS Privacy panes):

```bash
adk-computer-use doctor                 # dry-run check (Node, Chrome, credentials, live LLM auth)
adk-computer-use doctor --apply         # create dirs (0700), tighten/save api_key (0600, macOS app), re-verify
adk-computer-use doctor permissions     # dry-run OS permission check
adk-computer-use doctor permissions --apply
```

### 3. Headless runs, UX studies, and coding-agent skill

Drive any URL headlessly for CI or UX studies (returns JSON; saves replays under `~/.local/share/adk-computer-use/recordings/`):

```bash
adk-computer-use host sandbox --fixture https://your-app.local --headless
adk-computer-use run --json "Sign up, create a project, and note any confusing UI steps"
adk-computer-use run --point-only --json "Point to the Compose button"
adk-computer-use run --dry-run --json "Draft a reply to Ana"
adk-computer-use stop
```

Install the [bundled skill](skills/computer-use/SKILL.md) so a coding agent can drive it directly:

```bash
npx skills add google/adk-recipes --skill computer-use
```

Shortcuts and offline tests: [docs/quickstart.md](docs/quickstart.md).

## How it works

Four Gemini models run concurrently inside an **ADK for Go workflow** (`RunLive` for streaming voice and a `workflowagent` graph routing `decision_gate` -> `helium_canvas`). Together they form a **code mode engine** around one persistent script called the **JavaScript Canvas** (JS Canvas).

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/how-it-works.gif" alt="Someone asks to log three expenses. The planner writes one script, which does 15 clicks and keystrokes. They then ask to export, and the fast model adds one line of code for that single click." width="860" />
</div>

| Role | Model | Thinking | Job |
|---|---|---|---|
| Listener | `gemini-transcribe-live-1` + `gemini-transcribe-1` | None | Streams speech, detects barge-in, fixes mishearings with UI labels. |
| Decision gate | `gemini-decision-2` | None | Routes in ~150 ms and runs clicks, scrolls, or `@stage` rules without writing code. |
| Fast actor | `gemini-3.5-flash-lite` | Minimal (0-thought) | Drafts Step 1 in parallel behind `TurnCommitGate`. |
| Planner | `gemini-helium` | Minimal / low | Writes multi-step loops, session state, and `@stage` rules; checks completion. |

**1. Loop (multi-step planning).** "Log taxi 42.10, hotel 310 and lunch 18.50." `gemini-helium` writes one loop onto the JS Canvas, turning 15 clicks and keystrokes into a single model call:

```js
// PLAN: log 3 expenses
for (const [item, cost] of [["Taxi", "42.10"], ["Hotel", "310.00"], ["Lunch", "18.50"]]) {
  await click("+ Add");
  await type(item);
  await press("Tab");
  await type(cost);
  await press("Return");
}
```

**2. Reflex (zero-code execution).** "Now export it." `gemini-decision-2` picks the button in ~150 ms from the Canvas manifest and appends one verified op:

```js
await click({ x: 850, y: 89, verify: true });
```

**3. Standing rule (event-driven autonomy).** `gemini-helium` leaves a dormant stage (or a `[watch=on_change]` co-pilot plan); when pixels or controls change, the Stage Watcher wakes `gemini-decision-2` (~140 ms) to fire matching stages directly or wake a `PointOnly` overlay pass when no stage applies:

```js
// @stage:retry [risk=low] when: an error banner is visible
// await click("Retry");
```

The Canvas keeps the plan, checklist, and `store`/`load` state across requests inside a single `--permission` Node VM seam.

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/code-mode-engine.webp" alt="Napkin diagram of the 4-model code mode engine: Voice and Screen enter Listener (transcribe-live + shadow STT), branching in parallel to Decision Gate (~150 ms, gemini-decision-2) and Fast Actor (flash-lite behind TurnCommitGate). Decision Gate commits or rejects Fast Actor, fires direct ops or @stages into JS Canvas, or escalates to Planner (gemini-helium) for loops and @stages. Fast Actor can also hand off mid-turn to Planner. Stage Watcher sleeps until the screen changes and wakes Decision Gate (~140 ms). JS Canvas executes through Executor and Host (<100 us hard-deny and pixel checks) on macOS, Chrome CDP, or Linux." width="860" />
</div>

Read the full request lifecycle in [docs/architecture.md](docs/architecture.md), or start from the six core code seams in [`AGENTS.md`](AGENTS.md).

## Staying in control

- Say something while it works. It holds the next click until it knows what you want.
- Press `Esc` twice on your Mac to stop it. In the Chrome sandbox, run `adk-computer-use stop`.
- Add `--dry-run` to a `run` command to see each action without sending it.
- It always blocks password fields, password managers, card numbers and destructive shell commands.
- Turn on "Check actions before they run" in Settings, and the riskiest actions wait for your mouse click.

Active sessions send screenshots, accessibility labels, and mic audio to Google ([Gemini API terms](https://aistudio.google.com/docs/terms), [Google Cloud terms](https://cloud.google.com/terms/service-terms)). Read the [security model](docs/security-model.md) before running on your own computer.

## Hillclimbing with Agents CLI

We tuned latency, grounding accuracy, and safety across paired A/B iterations using [Agents CLI (`agents-cli`)](https://pypi.org/project/google-agents-cli/) and [Agent Command Center](https://google.github.io/agents-cli/guide/command-center/), keeping wins and reverting regressions immediately. Alongside multi-tab Chrome CDP workflows and deterministic safety contracts, we stressed visual grounding on custom zero-accessibility mouse games:

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/mouse-games-demo.gif" alt="Live agent gameplay across six zero-accessibility mouse games: Precision Aim Trainer, Minesweeper, Tower of Hanoi, Tactical Chess, Precision Wire Maze, and 3x3 Sliding Puzzle" width="860" />
  <p><em>Playing six canvas-only mouse games with no accessibility labels: Aim Trainer, Minesweeper, Tower of Hanoi, Chess, Wire Maze, and Sliding Tile.</em></p>
</div>

This recipe ships example offline contract tests and a live Chrome CDP suite so you can run the same loop:

```bash
make eval-contracts                                              # 45 offline contract checks (no API key)
make eval                                                        # 8 live Chrome CDP scenarios -> Run Bundles
cd evals && agents-cli eval compare <baseline_id> <candidate_id> # Paired diff
make acc                                                         # Open Agent Command Center (google-agents-cli==2.0.0a2)
```

<table>
  <tr>
    <td width="50%" align="center" valign="top">
      <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/acc-runs-metric-overview.webp" alt="Agent Command Center Evaluations overview comparing latency and pass metrics across baseline and candidate runs" width="420" />
      <br />
      <sub><strong>Runs &amp; trend</strong><br />Compare mean latency, tool calls, and safety across iterations.</sub>
    </td>
    <td width="50%" align="center" valign="top">
      <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/acc-trace-waterfall.webp" alt="Agent Command Center ATIF 2.0 step trace waterfall showing each action, redacted typing, and grader check" width="420" />
      <br />
      <sub><strong>ATIF 2.0 trace waterfall</strong><br />Inspect every click, redacted type_text payload, and check.</sub>
    </td>
  </tr>
</table>

Full workflow and example datasets: [docs/hillclimbing.md](docs/hillclimbing.md) and [evals/README.md](evals/README.md).

## Build your own with a coding agent

With [uv](https://docs.astral.sh/uv/) installed, run `uvx google-agents-cli setup`. Then ask your coding agent:

> Using `agents-cli` and this reference (https://github.com/google/adk-recipes/tree/main/core/go/computer-use), help me build a desktop or browser agent that **\<does xyz\>**.

Also point your coding agent at [`AGENTS.md`](AGENTS.md), which lists where each part of the code starts.

## Docs

- [Quickstart](docs/quickstart.md): Vertex AI, Linux, shortcuts and tests
- [Architecture](docs/architecture.md): how a request moves through the code
- [Configuration](docs/configuration.md): models, regions and settings
- [Extending](docs/extending.md): add a tool, a model or another operating system
- [Tuning](docs/hillclimbing.md) and [evals](evals/README.md): measure a change before you keep it
