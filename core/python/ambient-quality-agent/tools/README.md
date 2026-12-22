## Running an investigation locally

Two ways to run the real investigation graph on your workstation:

1. `make standalone` runs AQuA and the dashboard against your deployed agent's
   telemetry, with storage in the AQuA process. See "Run locally" in the
   top-level `README.md`.
2. `uv run python tools/local_run.py` runs one investigation and prints its
   workflow events, with no dashboard. It writes to AQuA's BigQuery dataset
   unless `AQA_STANDALONE=1` is set, in which case storage is in memory.

`make standalone` reads `src/ambient_quality_agent/.env`; `local_run.py` reads
only the environment. `.env.example` at the repository root lists the settings.
For access to the agent's source snapshot, also set
`AQA_SOURCE_GCS_BUCKET`.

## Running the dashboard on generated data

Visualization work needs a deployment with a history — ours has two
investigations and one failure, which is not enough to tell a chart that works
from one that happens to look right. `tools/mock_ui.sh` gives you a month of it
in about a second, with no cloud, no credentials and no model:

```
tools/mock_ui.sh                  # http://localhost:8080
```

It runs three pieces, each useful on its own:

| Script | What it does |
|---|---|
| `mock_aqa_data.py` | writes a generated deployment to JSON — automatic investigations on a schedule, their stage counters, and the insights and occurrences they produced |
| `mock_aqa_server.py` | serves that file over AQuA's **command and A2A routes**, so the dashboard's existing local-agent backend talks to it unchanged |
| `mock_ui.sh` | both of the above, then hands off to `local_ui.sh`, which finds the server already listening and starts only the UI |

**AQuA does not run, on purpose.** Every dashboard action is an HTTP command
route that AQuA answers by calling one tool and returning its result, so
the surface the UI depends on is a lookup table. An ADK agent in
front of that would add a Gemini round-trip, cloud credentials and a startup
minute to a dictionary lookup, and make the fixture non-deterministic besides.
What the mock *does* imitate exactly is the wire: `AdkHttpClient` and the
chat's A2A client run for real, so nothing in the UI is mock-aware.

Fidelity, where it matters:

- every record is built as AQuA's own model and serialized by AQuA's
  own presenter (`format_investigation`, `InsightView`, `InsightOccurrence`), so the
  payloads are not copies of the real shapes — they are the real shapes, and a
  model change breaks the generator rather than yielding a fixture that lies;
- the counters hold the funnel relations the nodes produce (sampled = ingested +
  partial + dropped, evaluated = ingested + partial, passed + failed + errored =
  evaluated, new + recurring = insights seen), so a flow chart drawn from them
  conserves what it should;
- the investigations list is served in pages, as
  `InvestigationStore.list_recent_page` serves it: 50 investigations a page by
  default and at most 100, the newest page first, with a `status` filter, a
  `page` number or a `page_token`, and the `total` of every match; the totals
  are summed over *every* investigation, not over a page — so a table or a
  period-scoped chart meets the same pages and counts here as in production;
- `tools/test_mock_aqa.py` pins all of that, plus the A2A framing.

The generated month is deliberately not uniform, because uniform data hides
bugs: traffic follows a working week and a working day, the per-metric budget
bites during peak windows (so "All trajectories" and "Sampled" genuinely
differ), a regression lands three days before the end (failure rate ~8% → ~30%,
with three brand-new insights), two early defects were fixed and their insights
have aged into `RESOLVED`, one investigation is still `running`, one `failed`, one was
`skipped` as a duplicate trigger, and one lost findings to a clustering error.

The trajectories are written by the server, from the id alone. Most are two
turns and one tool call. About one in twelve is long: 30 to 60 turns with
hand-overs to the expense and the policy agent, a batch of ten or more tool
calls in one turn, failed calls, a tool answer of several kilobytes, a very
long message of the user and pauses of minutes and of hours. A trajectory
that is a stored example of an insight shows the event its finding describes:
the generator scripts it for each seeded insight and each request (the
request, the hand-over, the calls with the value the finding quotes, the
tool's answers and the agent's reply). A short trajectory holds that event
instead of its generic turns, a long one ends with it, and a trajectory
with several findings shows one event for each. A trajectory opened from
an investigation is dated inside that investigation's window. An occurrence
keeps up to 10 findings with their words, one per trajectory first, as
AQuA does; a trajectory with a finding text is always archived and not
expired, and those two states stay on trajectories listed without one. The
sampling measures beside a transcript ("Picked for", the slowest turn,
the most calls to one tool in a turn, the tokens) are measured on its turns.

```
uv run --frozen python tools/mock_aqa_data.py --days 60 --runs-per-day 8 --seed 3   # a bigger deployment
uv run --frozen python tools/mock_aqa_data.py --incident-days-ago 10                # move the regression
MOCK_KEEP=1 tools/mock_ui.sh                                 # reuse the last file
```

Two knobs generate a **degenerate** deployment instead, and they matter more
than they look: a healthy customer's account has nothing in it, the generated
month always has plenty, and a view that only works against the busy one breaks
where nobody is watching.

```
uv run --frozen python tools/mock_aqa_data.py --failure-rate 0    # nothing fails: no findings, no insights
uv run --frozen python tools/mock_aqa_data.py --drop-rate 1       # nothing survives ingestion
MOCK_FAILURE_RATE=0 tools/mock_ui.sh       # the same two, through the dashboard
MOCK_DROP_RATE=1    tools/mock_ui.sh
```

A month of scheduled investigations is rows that look alike, so `--ui-states`
adds the ones a deployment has one or two of at a time: investigations a user
or a deployment started, a failed, a canceled, a stalled and a waiting one,
and scheduled ones whose counters are at a limit (all passed, all failed, a
third of the sample lost, nothing evaluated, four empty windows in a row, a
week of more than a million trajectories). The generator prints the page of
each.

```
uv run --frozen python tools/mock_aqa_data.py --ui-states         # every state of an investigation
MOCK_UI_STATES=1 tools/mock_ui.sh          # the same, through the dashboard
```

The chat starts with a few past chats, dated today, yesterday and earlier,
whose links open insights, investigations and trajectories of the file. The
server seeds them with `--seed-chats`, which `mock_ui.sh` passes unless
`MOCK_SEED_CHATS` is `0` or `false`.

```
uv run --frozen python tools/mock_aqa_server.py --dataset scratch/mock_aqa.json --seed-chats
MOCK_SEED_CHATS=0 tools/mock_ui.sh         # start with an empty chat history
```

`--failure-rate` overrides the baseline *and* the incident spike *and* the
per-investigation jitter, so 0 really means none: a knob that still produced
the odd failure would not be worth having.

The history is anchored at generation time, so "the last 7 days" is always the
7 days before you look — which is why `mock_ui.sh` regenerates on every start
and the server warns when it is handed a stale file.

**The server keeps the schedule.** The state of Monitoring is decided from how
recent the newest scheduled investigation is, as in a deployment, so a demo
needs new ones to stay "Watching". At each time of the schedule the
Configuration page shows, the server starts an investigation, generated by
`mock_aqa_data.py` for the window since the last, and ends it at the finish
time the generator gives it, some minutes later: same funnel, estimates and
insights as the rest of the file, and a `--failure-rate 0` or `--drop-rate 1`
deployment stays one. What follows:

- A demo left open gets one investigation per interval and reads "Watching" at
  any time of day.
- A file loaded again later (`MOCK_KEEP=1`) is caught up when the server
  starts: the times it missed while closed get their investigations, when
  the first missed time is at most the look-back (7 days) back, and at most
  the newest 200 of them; the first one then reads the whole gap, so the
  days of the gap before the filled times show no investigation. A file
  closed for longer than the look-back is not caught up: it reads "Overdue"
  until the next time of the schedule, which starts an investigation again.
- Nothing is started while the schedule is off. Monitoring then reads
  "Paused"; switched on again it reads "Overdue" until the next time of the
  schedule, because the times it missed are not made up.
- A saved cron is the one kept, when it restricts only the minute and the
  hour; for any other the interval the file was generated on continues.
- A time that finds the last scheduled investigation still running starts
  none, as AQuA skips that trigger. At very high rates (an
  investigation every minute) that is about every second time, so the days
  the server adds hold fewer investigations than the days of the file.
- The investigation the file left `running` ends as the added ones do: at the
  finish time the generator gives it, or at start when that has passed.
- The server loads the generator before it listens, which takes some seconds.
  If it cannot, it says so on stderr, keeps no schedule and serves the file.
- `--no-schedule` holds the file still, as a snapshot of the moment it was
  generated for: nothing is added, and the state of Monitoring is judged
  for that moment, so the state and the `running` investigation of the
  file do not change with the time of day or with the time the file is
  loaded. An investigation started from the dashboard is judged by the
  clock. The generator is not loaded, so the server starts at once; a
  `running` investigation of the file that was younger than 30 minutes when
  the file was generated ends after `--settle-seconds` (at load when that is
  0) with no insight counted. Times and ages on the dashboard still follow
  the clock, so on a snapshot they stop matching the state of Monitoring after one
  interval of the schedule: it is for tests. A demo meant to stay open
  keeps its schedule. The browser tests pass the switch.
- Only the switch makes a snapshot. `--settle-seconds 0` alone keeps no
  schedule either, leaves an investigation started from the dashboard
  pending, and is still judged by the clock.

## Inspecting what an investigation fed the clustering model

`uv run python tools/local_run.py --dump-dir scratch/<label>` runs the investigation graph and
writes `finding_sets.json` (one set per fetched page, before merging),
`findings.json` (the merged findings, in the order clustering indexes them), and
every session-review prompt and its findings under `reviews/`. Diffing two
labels is how a telemetry-source or prompt change gets compared.

## Load-testing clustering and correlation

`tools/insights_load_test.py` runs the insight pipeline's two LLM stages on a
corpus it generates itself, so a run needs no telemetry, no evaluation and no
observed agent — and its size is a flag:

```
GOOGLE_CLOUD_PROJECT=my-project \
    uv run --frozen python tools/insights_load_test.py --sizes 250,1000,5000
```

The corpus is eval pages minted round-robin from a fixed catalog of defects, so
every rubric's true cluster is known and the run can score the model's grouping,
not just whether it answered. Pages rather than rubric tuples, because the run
then goes through the node's own sequence — `extract_failed_rubrics`,
`cluster_and_label`, `validate_clusters`, `attach_examples`, `merge_clusters` —
and inherits the ids extraction mints. A corpus that built tuples directly would
bring its own id scheme, and id length is one of the things being measured.

`--fake-model` answers from the ground truth instead of calling Gemini: it
checks that plumbing in seconds and measures nothing about the model, so its
rows are marked `fake`.

`cluster_and_label` splits each agent's rubrics into `clustering.CHUNK_SIZE`-rubric
chunks and clusters them `CHUNK_CONCURRENCY` at a time (each retried up to
`CHUNK_ATTEMPTS`),
so a response only ever has to echo back its own chunk's ids — the thing that
used to truncate a whole investigation. What that costs is deduplication: a
chunk cannot see the others, so one defect comes back once per chunk under its own wording,
and `merge_clusters` (in `insights/merge.py`) folds those back with one small
labels-only call. The report's `chunks` column is the calls an investigation
took and `pre` is the candidates they produced before the merge — `pre` above the defect
count is exactly what the merge exists to fold. Read `ids`/coverage rather than
the cluster count: a chunk lost to a `503` or classed `truncated` is thousands of
rubrics that reached no cluster while the survivors still look clean.

Correlation runs against real BigQuery: the clusters are written as insights
under a throwaway agent name and then re-matched against themselves. The store
is read with a plain `SELECT` and the judging is `generateContent`, so the cost
is `|candidates| x ceil(|insights| / batch)` model calls at worst and one per
candidate at best. Every candidate must match, so anything less is a duplicate
insight in production. The throwaway rows are deleted afterwards unless you pass
`--keep`; `--no-correlate` skips the stage and its BigQuery prerequisites
entirely.
