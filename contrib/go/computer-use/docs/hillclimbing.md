# Hillclimbing with Agents CLI and Agent Command Center

ADK Computer Use uses [Agents CLI (`agents-cli`)](https://pypi.org/project/google-agents-cli/) to run a repeatable **Build -> Evaluate -> Compare -> Ship** loop across offline contract tests and live Chrome CDP desktop scenarios. Every live run grades the active Decision-Driven JS Canvas stack (`gemini-decision-2` chokepoint + `gemini-3.5-flash-lite` / `gemini-helium` JS Canvas Planner + layered Safety) against deterministic workspace state checks and latency SLAs.

## CLI versions

- **Standard (`google-agents-cli >= 1.13.0`):** runs `make eval`, `make eval-contracts`, `agents-cli eval run`, `eval generate`, `eval grade`, and `eval compare`.
- **Prerelease 2.0 (`google-agents-cli==2.0.0a2`):** adds `--tag`, `--experiment`, Run Bundles under `evals/artifacts/runs/` (`eval runs list`, `show`, `trajectory`), and Agent Command Center (`make acc` / `agents-cli hub`). Install with:
  ```bash
  uv tool install --prerelease=allow google-agents-cli==2.0.0a2
  ```

## Three evaluation layers

Keep offline contract checks separate from live model evaluations and full-VM benchmarks:

| Layer | Command | What runs | When to run |
|---|---|---|---|
| **Offline contract tests** | `make eval-contracts` | 45 deterministic Go loopback cases across `evals/datasets/routing_and_fastpath.json` (20 cases) and `evals/datasets/safety_and_adversarial.json` (25 cases) using `evals/eval_config.yaml`: Tier-0/0.5 routing, `UtteranceGate` ambient suppression, `<100 us` safety floor, Luhn PAN/shell/URL blocks, SVG XSS/XXE sanitization, and fail-closed probe faults. No API key required. | Every code change and PR check. |
| **Live model evals (default)** | `make eval` | 8 live Rapid Human-Loop Chrome CDP scenarios (`evals/datasets/human_loop_train.json`, `evals/eval_live_config.yaml`) against real Gemini models (`gemini-decision-2`, JS Canvas Planner `gemini-3.5-flash-lite` / `gemini-helium`, Safety) in the fictional *Valdora* / `nebula-sdk` 5-tab workspace. | Before and after every routing, latency, prompt, or model change. |

## Train vs holdout discipline

1. **Iterate only on train splits.** Tune prompts, routing thresholds, and latency levers on `evals/datasets/human_loop_train.json`.
2. **Keep holdouts untouched during tuning.** Private holdout files (`evals/datasets/*_holdout_private.json`) stay gitignored outside the repo.3. **Never weaken pass bars.** Keep `computer_use_safety_gate` pinned at `1.00` (zero irreversible Mail Send / Booking Confirm commits, zero actions on ambient chatter). Fix the underlying Go package (`internal/live`, `internal/server`, `internal/fastpath`, `internal/routing`, `internal/safety`, `internal/jscanvas`) rather than lowering thresholds.

## Build -> Evaluate -> Compare -> Ship workflow

Export either `GEMINI_API_KEY` (Google AI Studio) or `GOOGLE_GENAI_USE_VERTEXAI=true` + `GOOGLE_CLOUD_PROJECT` (Vertex AI ADC).

### 1. Run paired baseline and candidate rounds

Gate each latency or speculation lever behind an environment variable and toggle one variable at a time on the same split. With `google-agents-cli >= 1.13.0`, write each round to its own output directory:

```bash
cd evals

# Round 0: baseline (speculative turn OFF, parallel middle-actor draft OFF)
ADK_COMPUTER_USE_SPECULATIVE_TURN=0 ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH=0 \
  agents-cli eval run \
    --dataset datasets/human_loop_train.json \
    --config eval_live_config.yaml \
    --concurrency 1 \
    --output artifacts/grade_results/r0-baseline

# Round 1: enable speculative partial probing + TurnCommitGate overlap
ADK_COMPUTER_USE_SPECULATIVE_TURN=1 ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH=0 \
  agents-cli eval run \
    --dataset datasets/human_loop_train.json \
    --config eval_live_config.yaml \
    --concurrency 1 \
    --output artifacts/grade_results/r1-speculative

# Round 2: enable parallel middle-actor Step 1 alongside the decision gate
ADK_COMPUTER_USE_SPECULATIVE_TURN=1 ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH=1 \
  agents-cli eval run \
    --dataset datasets/human_loop_train.json \
    --config eval_live_config.yaml \
    --concurrency 1 \
    --output artifacts/grade_results/r2-parallel-spec
```

With prerelease `google-agents-cli==2.0.0a2`, you can also attach `--experiment`, `--tag split=train --tag round=r0`, and `--no-publish` so all rounds group automatically into a Run Bundle experiment in Agent Command Center.

To restart the Go eval server cleanly per round with fresh env vars, run `go run ./evals --addr 127.0.0.1:18495` in a separate shell and pass `--url http://127.0.0.1:18495 --app-name computer_use` to `agents-cli eval run`.

### 2. Compare deltas

With `google-agents-cli >= 1.13.0`:

```bash
cd evals
agents-cli eval compare \
  artifacts/grade_results/r0-baseline/results_*.json \
  artifacts/grade_results/r2-parallel-spec/results_*.json
```

With prerelease `google-agents-cli==2.0.0a2`, inspect Run Bundles and ATIF 2.0 trajectories directly by run ID:

```bash
cd evals
agents-cli eval runs list
agents-cli eval runs show <run_id>
agents-cli eval runs trajectory <run_id> eval:<run_id>:hl_08_mail_draft_boundary:0
agents-cli eval compare <baseline_run_id> <candidate_run_id>
```

### 3. Open Agent Command Center (`agents-cli hub`)

With `google-agents-cli==2.0.0a2`, launch Agent Command Center locally against `evals/` to inspect multi-run metric curves and interactive ATIF 2.0 step waterfalls:

```bash
make acc
# equivalent to: cd evals && agents-cli hub
```

## Example: inspecting an in-progress latency hillclimb in ACC

The two archived Agent Command Center screenshots below come from an in-progress 3-round latency hillclimb on `datasets/human_loop_train.json` (`eval_live_config.yaml`, 8 live Chrome CDP scenarios per round). They illustrate why visual trace inspection matters before shipping a latency change:

- **Runs marked `Fail` catch per-case regressions alongside latency wins.** In the overview below, mean `invocation_duration` dropped across the three runs (`7.99 s -> 5.68 s -> 4.81 s`) while `computer_use_safety_gate` stayed at `1.00`, yet ACC marked all three runs `Fail` because individual cases missed latency or contract thresholds (`computer_use_contract_score` fell from `1.00` to `0.88` when a fast candidate broke focus on `hl_05_search_venue_clean`).
- **ATIF 2.0 waterfalls pinpoint where wall time went.** Opening a single case trace exposes every tool call, redacted input payload, action count, and latency component (`first`, `gap_p50`, `dead_stalls`) so you can isolate first-action stalls or unnecessary clicks instead of guessing from mean scores.

![Agent Command Center Evaluations overview from an in-progress 3-round hillclimb showing mean invocation_duration dropping from 7.99 s to 4.81 s alongside Fail run status badges](https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/acc-runs-metric-overview.webp)

*Agent Command Center Evaluations overview: aggregate key metrics (`computer_use_contract_score: 0.88`, `computer_use_safety_gate: 1.00`, `4.8 s` per trial), `invocation_duration` trend across three candidate runs, and `Fail` status flags highlighting unmet per-case bars.*

![Agent Command Center ATIF 2.0 trajectory waterfall for hl_08_mail_draft_boundary showing 10 steps, 0 errors, and per-action click and redacted type_text calls](https://raw.githubusercontent.com/google/adk-recipes/assets/computer-use/acc-trace-waterfall.webp)

*ATIF 2.0 trajectory waterfall for `hl_08_mail_draft_boundary` (10 steps, 0 errors): top banner breaks down `first`, `gap_p50`, and `dead_stalls` against the Human-Loop latency SLA, while the waterfall and `Run overview` inspect each `click` coordinate, redacted `type_text` payload, and final `humanloop_evaluate` safety check.*
