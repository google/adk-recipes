<div align="center">
  <img src="macos/Resources/AppIcon.png" alt="ADK Computer Use icon" width="84" />
  <h1><code>adk-computer-use</code></h1>
  <p>An agent you talk to that clicks and types on your computer.</p>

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

This recipe shows how to build a desktop agent with Gemini and [ADK for Go](https://pkg.go.dev/google.golang.org/adk/v2). When you speak or type a request, the agent reads your screen and writes JavaScript to point, click, and type for you. You can run it on macOS, on Linux, or in a Chrome sandbox.

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/demo-journey.gif" alt="Animated workflow illustration: someone asks the agent to sketch App, API, Cache and DB on a whiteboard and ask Gemini to describe it. The agent draws the four boxes and arrows, captures a screenshot, switches to the Gemini tab, pastes the image and sends the prompt, and Gemini describes the diagram." width="860" />
  <p><em>Animated illustration of an end-to-end whiteboard-to-Gemini workflow (not a raw screen recording).</em></p>
</div>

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
git clone --depth 1 --filter=blob:none --sparse https://github.com/google/adk-recipes.git && cd adk-recipes && git sparse-checkout set contrib/go/computer-use && ./contrib/go/computer-use/macos/build-app.sh
```

**Linux or Chrome sandbox** (installs directly with Go; UI at `http://127.0.0.1:4848/`):

```bash
go install github.com/google/adk-recipes/contrib/go/computer-use/cmd/adk-computer-use@main
adk-computer-use serve

# Second terminal: isolated Chrome sandbox OR Linux desktop (pair at :4848/#setup)
adk-computer-use host sandbox --fixture /2048
adk-computer-use host linux --overlay
```

**CLI or coding agent** ([bundled skill](skills/computer-use/SKILL.md)):

```bash
adk-computer-use run --point-only --json "Point to the Compose button"
adk-computer-use run --dry-run --json "Draft a reply to Ana"
adk-computer-use stop
```

Shortcuts and offline tests: [docs/quickstart.md](docs/quickstart.md).

## How it works

Instead of choosing one click at a time, the agent writes JavaScript that does the clicking. That script is the **JavaScript Canvas**, or JS Canvas for short, and it stays alive between your requests.

<div align="center">
  <img src="https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/how-it-works.gif" alt="Someone asks to log three expenses. The planner writes one script, which does 15 clicks and keystrokes. They then ask to export, and the fast model adds one line of code for that single click." width="860" />
</div>

**You ask for something long.** "Log taxi 42.10, hotel 310 and lunch 18.50." The planner writes a loop:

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

That is 15 clicks and keystrokes from one model call.

**You ask for something small.** "Now export it." A fast model picks the button in about 150 ms and adds one line:

```js
await click({ x: 850, y: 89, verify: true });
```

**Something might go wrong later.** The planner can leave a rule in the script, and the fast model runs it when the screen matches:

```js
// @stage:retry [risk=low] when: an error banner is visible
// await click("Retry");
```

The script also keeps the plan and a checklist as comments, so on your next request the agent still knows what is done.

For the model names and the code behind each step, read the [architecture guide](docs/architecture.md).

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

> Using `agents-cli` and this reference (https://github.com/google/adk-recipes/tree/main/contrib/go/computer-use), help me build a desktop or browser agent that **\<does xyz\>**.

Also point your coding agent at [`AGENTS.md`](AGENTS.md), which lists where each part of the code starts.

## Docs

- [Quickstart](docs/quickstart.md): Vertex AI, Linux, shortcuts and tests
- [Architecture](docs/architecture.md): how a request moves through the code
- [Configuration](docs/configuration.md): models, regions and settings
- [Extending](docs/extending.md): add a tool, a model or another operating system
- [Tuning](docs/hillclimbing.md) and [evals](evals/README.md): measure a change before you keep it
