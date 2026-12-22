// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import { TestBed } from "@angular/core/testing";
import { MatDialog } from "@angular/material/dialog";
import { provideRouter, Router } from "@angular/router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AquaHttpService } from "../../api/aqua-http";
import { QueryCache } from "../../data/query-cache";
import {
  CHECKOUT_FIXER_BUNDLE,
  IMAGE_SHA,
} from "../../lib/__fixtures__/atif-checkout-fixer";
import {
  buildAgentScope,
  type ConversationEvent,
  type ConversationPart,
  type ConversationTurn,
  HttpError,
  type TrajectoryBundle,
  type TrajectoryFinding,
} from "../../lib/aqua-types";
import { insightRcaPrompt } from "../../lib/insight-helpers";
import { provideAquaIcons } from "../../shared/icon-registry";
import { STEP_PAGE_SIZE } from "./atif-state.service";
import {
  ATIF_JSON_RENDER_LIMIT,
  describeArchiveState,
  formatAtifJsonView,
  listFindingDescriptions,
  listToolNames,
  resolveArchiveTitle,
  TrajectoryPageComponent,
} from "./trajectory.page";
import { TrajectoryTranscriptComponent } from "./trajectory-transcript.component";
import {
  buildTranscript,
  resolveOpenTurns,
  TURN_PAGE_SIZE,
} from "./trajectory-transcript.model";

const LEGACY_SLASH_BUNDLE: TrajectoryBundle = {
  trajectory_id: "sessions/team-a/turn-2",
  status: "archived",
  step_count: 1,
  steps_returned: 1,
  steps: [
    {
      turn_index: 0,
      events: [
        {
          author: "user",
          content: { parts: [{ text: "Check meal allowance." }] },
        },
        {
          author: "assistant",
          content: {
            parts: [
              {
                function_call: {
                  id: "call_policy",
                  name: "lookup_travel_policy",
                  args: { region: "US" },
                },
              },
              {
                function_response: {
                  id: "call_policy",
                  name: "lookup_travel_policy",
                  response: { per_diem: 75 },
                },
              },
              { text: "Your allowance is $75/day." },
            ],
          },
        },
      ],
    },
  ],
};

const SLASH_FINDING: TrajectoryFinding = {
  insight_id: "ins-1",
  insight_label: "Quotes an allowance the policy does not state",
  occurrence_id: "occ-1",
  investigation_id: "inv-9",
  created_at: "2026-12-01T10:00:00Z",
  expected_behavior: "The allowance comes from the policy tool.",
  actual_behavior: "The agent stated $75/day.",
  agent_id: "assistant",
};

/** One event of a trajectory in the plain format. */
function buildEvent(
  author: string,
  parts: ConversationPart[],
  time?: string,
): ConversationEvent {
  return { author, content: { parts }, event_time: time ?? null };
}

function buildCall(name: string, id: string): ConversationPart {
  return { function_call: { id, name, args: { id } } };
}

function buildReply(
  name: string,
  id: string,
  response: unknown,
): ConversationPart {
  return { function_response: { id, name, response } };
}

function buildPlainBundle(
  turns: ConversationTurn[],
  overrides: Partial<TrajectoryBundle> = {},
): TrajectoryBundle {
  return {
    trajectory_id: "case-1",
    status: "archived",
    step_count: turns.length,
    steps_returned: turns.length,
    steps: turns,
    findings: [],
    ...overrides,
  };
}

/** Renders the page of `bundle`, as opened from investigation `inv-9`. */
async function renderPage(
  bundle: TrajectoryBundle,
  url = "/",
  investigationId = "inv-9",
): Promise<HTMLElement> {
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      provideAquaIcons(),
      {
        provide: AquaHttpService,
        useValue: {
          getTrajectoryBundle: vi
            .fn()
            .mockResolvedValue({ trajectory_bundle: bundle }),
        },
      },
    ],
  });
  const cache = TestBed.inject(QueryCache);
  cache.clearForTest();
  cache.setData(
    [
      ...buildAgentScope(undefined),
      "trajectory",
      investigationId,
      bundle.trajectory_id,
    ],
    { trajectory_bundle: bundle },
  );
  await TestBed.inject(Router).navigateByUrl(url);

  const fixture = TestBed.createComponent(TrajectoryPageComponent);
  fixture.componentRef.setInput("investigationId", investigationId);
  fixture.componentRef.setInput("trajectoryId", bundle.trajectory_id);
  fixture.autoDetectChanges();
  await fixture.whenStable();
  return fixture.nativeElement as HTMLElement;
}

/** Returns the numbers of the turns whose panel is open. */
function listOpenTurns(el: HTMLElement): string[] {
  return [
    ...el.querySelectorAll(
      'aqua-trajectory-transcript mat-expansion-panel-header[aria-expanded="true"]',
    ),
  ].map((header) => /Turn (\d+)/.exec(header.textContent ?? "")?.[1] ?? "?");
}

function findButton(el: HTMLElement, text: string): HTMLButtonElement {
  const button = [...el.querySelectorAll<HTMLButtonElement>("button")].find(
    (b) => b.textContent?.trim().startsWith(text),
  );
  expect(button, `button "${text}"`).toBeDefined();
  return button as HTMLButtonElement;
}

/** The text button of a folded part, found by the summary beside it. */
function findFold(el: HTMLElement, summary: string): HTMLButtonElement {
  const line = [...el.querySelectorAll(".fold-line")].find((candidate) =>
    candidate
      .querySelector(".fold-summary")
      ?.textContent?.trim()
      .startsWith(summary),
  );
  const button = line?.querySelector("button");
  expect(button, `fold "${summary}"`).toBeDefined();
  return button as HTMLButtonElement;
}

function buildBundle(overrides: Partial<TrajectoryBundle>): TrajectoryBundle {
  return {
    trajectory_id: "t-1",
    status: "archived",
    step_count: 3,
    steps_returned: 3,
    steps: [],
    ...overrides,
  };
}

/** A test over 200,000 entries takes seconds on a busy machine. */
const LARGE_INPUT_TIMEOUT_MS = 60_000;

describe("TrajectoryPageComponent & describeArchiveState", () => {
  beforeEach(() => {
    window.localStorage.clear();
  });

  it("emits all 5 describeArchiveState banners distinguishing ATIF steps from AgentData turns", () => {
    expect(
      describeArchiveState(buildBundle({ status: "not_archived" })),
    ).toContain("AQuA stored no copy of this trajectory");
    expect(
      describeArchiveState(buildBundle({ format: "atif", atif: null })),
    ).toContain(
      "The start of the trajectory file, which describes the agent, was over the size limit",
    );
    expect(
      describeArchiveState(
        buildBundle({
          format: "atif",
          atif: {},
          step_count: 4,
          steps_returned: 0,
        }),
      ),
    ).toContain("4 steps were recorded");
    expect(
      describeArchiveState(buildBundle({ step_count: 1, steps_returned: 0 })),
    ).toContain("1 turn was recorded");
    expect(
      describeArchiveState(
        buildBundle({
          format: "atif",
          atif: {},
          step_count: 5,
          steps_returned: 2,
        }),
      ),
    ).toBe("2 of 5 recorded steps are still stored.");
    expect(
      describeArchiveState(
        buildBundle({ status: "partial", format: "atif", atif: {} }),
      ),
    ).toContain("A warning on each step says what is missing.");
    expect(describeArchiveState(buildBundle({ status: "partial" }))).toContain(
      "Some of what the agent recorded did not come in",
    );
    expect(
      describeArchiveState(
        buildBundle({ status: "truncated", format: "atif", atif: {} }),
      ),
    ).toBe("A step was over the size limit and was left out.");
    expect(describeArchiveState(buildBundle({ status: "truncated" }))).toBe(
      "A turn was over the size limit and was left out.",
    );
    expect(describeArchiveState(buildBundle({}))).toBeNull();
  });

  it("titles the notice by the state: the word of the row for a partial ingestion, and what is stored for the others", () => {
    expect(resolveArchiveTitle(buildBundle({ status: "partial" }))).toBe(
      "Partially ingested",
    );
    expect(resolveArchiveTitle(buildBundle({ status: "not_archived" }))).toBe(
      "This trajectory is not stored",
    );
    expect(
      resolveArchiveTitle(buildBundle({ step_count: 3, steps_returned: 0 })),
    ).toBe("This trajectory is not stored");
    for (const partly of [
      buildBundle({ step_count: 5, steps_returned: 2 }),
      buildBundle({ status: "truncated" }),
      buildBundle({ format: "atif", atif: null }),
    ]) {
      expect(resolveArchiveTitle(partly)).toBe(
        "Part of this trajectory is not stored",
      );
    }
    expect(resolveArchiveTitle(buildBundle({}))).toBeNull();
  });

  it("truncates oversized ATIF JSON at ATIF_JSON_RENDER_LIMIT", () => {
    expect(ATIF_JSON_RENDER_LIMIT).toBe(1_000_000);
    const big = { payload: "x".repeat(500) };
    const cut = formatAtifJsonView(big, 100);
    expect(cut.text.length).toBe(100);
    expect(cut.truncated).toBe(true);
    expect(cut.fullText.length).toBeGreaterThan(500);
    expect(formatAtifJsonView(big).truncated).toBe(false);
  });

  it("renders ATIF run-42 fixture with checks banner, markers, subagent disclosure, stored image lightbox, external image as link only, and Raw JSON", () => {
    const api = {
      getTrajectoryBundle: vi
        .fn()
        .mockResolvedValue({ trajectory_bundle: CHECKOUT_FIXER_BUNDLE }),
    };

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: api },
      ],
    });

    const dialog = TestBed.inject(MatDialog);
    const openSpy = vi.spyOn(dialog, "open");

    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    const scope = buildAgentScope(undefined);
    cache.setData([...scope, "trajectory", "inv-42", "run-42"], {
      trajectory_bundle: { ...CHECKOUT_FIXER_BUNDLE, findings: [] },
    });

    const fixture = TestBed.createComponent(TrajectoryPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-42");
    fixture.componentRef.setInput("trajectoryId", "run-42");
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("h1")?.textContent).toMatch(/Trajectory\s+run-42/);
    // The side panel is first in the document; the step viewer follows it.
    expect(
      [...el.querySelectorAll("h2")].map((h) => h.textContent?.trim()),
    ).toEqual(["Findings", "Trajectory"]);
    expect(el.textContent).toContain(
      "No finding is stored for this trajectory.",
    );

    // Document view toggle group.
    const toggleGroup = el.querySelector(
      '[role="radiogroup"][aria-label="Trajectory view"]',
    );
    expect(toggleGroup).not.toBeNull();
    const toggleBtns = [
      ...(toggleGroup?.querySelectorAll<HTMLButtonElement>(
        'button[role="radio"]',
      ) ?? []),
    ];
    const stepsBtn = toggleBtns.find((b) => b.textContent?.trim() === "Steps");
    const rawBtn = toggleBtns.find((b) => b.textContent?.trim() === "Raw JSON");
    expect(stepsBtn?.getAttribute("aria-checked")).toBe("true");

    // Checks banner.
    const banner = el.querySelector('[data-testid="checks-banner"]');
    expect(banner).not.toBeNull();
    expect(banner?.textContent).toContain(
      "Parts of the review were not run on this trajectory",
    );
    expect(banner?.textContent).toContain("Unlisted-tool check");
    expect(banner?.textContent).toContain(
      "Not run on some steps or sub-agents",
    );

    // Step cards (>= 8) and all 5 markers verbatim.
    const articles = el.querySelectorAll("article");
    expect(articles.length).toBeGreaterThanOrEqual(8);

    const text = el.textContent ?? "";
    for (const marker of [
      "Message, part 3: could not be read (404)",
      "Response: not recorded",
      "Response, part 2: outside the folder AQuA may read",
      "Sub-agent: could not be read (404)",
      "Messages of the steps: of a type AQuA does not store",
    ]) {
      expect(text).toContain(marker);
    }
    expect(text).toContain(
      "Context boundary: the agent's context starts again here",
    );
    expect(text).toContain("Copied context");
    expect(text).toContain("read_file");
    expect(text).toContain("delegate");

    // Subagent starts open (OPEN_DEPTH = 2) and toggles closed/open on expansion header click.
    expect(el.textContent).toContain("You review stylesheets.");
    const subPanel = el.querySelector<HTMLElement>(
      '[data-testid="subagent-disclosure"]',
    );
    const subHeader = subPanel?.querySelector<HTMLElement>(
      "mat-expansion-panel-header",
    );
    expect(subHeader?.getAttribute("aria-expanded")).toBe("true");
    expect(subHeader?.textContent?.trim()).toBe("2 steps");
    if (subHeader) {
      subHeader.click();
      fixture.detectChanges();
      expect(el.textContent).not.toContain("You review stylesheets.");

      subHeader.click();
      fixture.detectChanges();
      expect(el.textContent).toContain("You review stylesheets.");
    }

    // Stored attachment renders as <img> with attachment URL and opens lightbox dialog on button click.
    const imgs = [...el.querySelectorAll<HTMLImageElement>("img")];
    expect(imgs.length).toBe(1);
    expect(imgs[0]?.getAttribute("src")).toContain(`/attachments/${IMAGE_SHA}`);
    expect(imgs[0]?.getAttribute("alt")).toMatch(/Image from the trajectory/i);

    const imgBtn = el.querySelector<HTMLButtonElement>(
      'button[aria-label*="Preview image from the trajectory"]',
    );
    expect(imgBtn).not.toBeNull();
    imgBtn?.click();
    expect(openSpy).toHaveBeenCalledTimes(1);
    // The title of the preview is the name of the file; the sentence about
    // the image is its text for a screen reader.
    const preview = openSpy.mock.calls[0]?.[1]?.data as {
      name: string;
      alt: string;
    };
    expect(preview.alt).toMatch(/^Image from the trajectory/);
    expect(preview.name).not.toMatch(/from the trajectory/);
    expect(preview.name).not.toContain("/");

    // SECURITY: External HTTPS image MUST render ONLY as <a>, NEVER <img>.
    const externalLink = el.querySelector<HTMLAnchorElement>(
      'a[href="https://example.com/checkout-mockup.png"]',
    );
    expect(externalLink).not.toBeNull();
    expect(externalLink?.getAttribute("target")).toBe("_blank");
    expect(externalLink?.getAttribute("rel")).toBe("noopener noreferrer");
    expect(el.querySelectorAll('img[src*="example.com"]').length).toBe(0);

    // Raw JSON toggle shows ATIF JSON payload while keeping step view mounted.
    rawBtn?.click();
    fixture.detectChanges();
    expect(rawBtn?.getAttribute("aria-checked")).toBe("true");
    expect(el.textContent).toContain('"schema_version": "ATIF-v1.8"');

    // Switching back to Steps restores visible articles without resetting state.
    stepsBtn?.click();
    fixture.detectChanges();
    expect(stepsBtn?.getAttribute("aria-checked")).toBe("true");
    expect(el.querySelectorAll("article").length).toBeGreaterThanOrEqual(8);
  }, 15_000);

  it("prints an ATIF metric as the document has it: decimals kept, digits grouped, a noun after a count", () => {
    const bundle: TrajectoryBundle = {
      trajectory_id: "metrics-run",
      status: "archived",
      format: "atif",
      step_count: 1,
      steps_returned: 1,
      steps: [],
      atif: {
        schema_version: "ATIF-v1.8",
        trajectory_id: "metrics-run",
        steps: [{ step_id: 1, source: "agent", message: "Done." }],
        final_metrics: {
          total_cost_usd: 0.0421,
          total_prompt_tokens: 48210,
          latencies: [1],
          percentiles: [1, 2],
        },
      },
    };
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        {
          provide: AquaHttpService,
          useValue: {
            getTrajectoryBundle: vi
              .fn()
              .mockResolvedValue({ trajectory_bundle: bundle }),
          },
        },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    cache.setData(
      [...buildAgentScope(undefined), "trajectory", "inv-m", "metrics-run"],
      { trajectory_bundle: bundle },
    );
    const fixture = TestBed.createComponent(TrajectoryPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-m");
    fixture.componentRef.setInput("trajectoryId", "metrics-run");
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const values = [
      ...el.querySelectorAll(
        'dl[aria-label="Usage of the trajectory"] .metric-dd',
      ),
    ].map((dd) => dd.textContent?.trim());
    expect(values).toEqual(["0.0421", "48,210", "1 value", "2 values"]);
  });

  it("counts the steps on the page in the subtitle of a step view, and names both counts when more were recorded", async () => {
    const atif = {
      schema_version: "ATIF-v1.8",
      trajectory_id: "part-run",
      agent: { name: "fixer" },
      steps: [1, 2, 3].map((id) => ({
        step_id: id,
        source: "agent",
        message: `Step message ${id}`,
      })),
    };
    const part = await renderPage({
      trajectory_id: "part-run",
      status: "archived",
      format: "atif",
      step_count: 10,
      steps_returned: 3,
      steps: [],
      atif,
    });
    // The notice says that 3 of 10 are stored: the subtitle agrees with it.
    expect(part.querySelector("aqua-page-frame .subtitle")?.textContent).toBe(
      "3 of 10 steps · fixer",
    );
    expect(part.querySelector(".aqua-notice-body")?.textContent?.trim()).toBe(
      "3 of 10 recorded steps are still stored.",
    );
    expect(part.querySelectorAll('[data-testid="atif-step"]').length).toBe(3);

    TestBed.resetTestingModule();
    const whole = await renderPage({
      trajectory_id: "part-run",
      status: "archived",
      format: "atif",
      step_count: 3,
      steps_returned: 3,
      steps: [],
      atif,
    });
    expect(whole.querySelector("aqua-page-frame .subtitle")?.textContent).toBe(
      "3 steps · fixer",
    );
  });

  it("paginates ATIF trajectories larger than STEP_PAGE_SIZE = 200 with Show more button", () => {
    const manySteps = Array.from({ length: STEP_PAGE_SIZE + 5 }, (_, i) => ({
      step_id: i + 1,
      source: "agent",
      message: `Step message ${i + 1}`,
    }));
    const largeBundle: TrajectoryBundle = {
      trajectory_id: "big-run",
      status: "archived",
      format: "atif",
      step_count: manySteps.length,
      steps_returned: manySteps.length,
      steps: [],
      atif: {
        schema_version: "ATIF-v1.8",
        trajectory_id: "big-run",
        steps: manySteps,
      },
    };

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        {
          provide: AquaHttpService,
          useValue: {
            getTrajectoryBundle: vi
              .fn()
              .mockResolvedValue({ trajectory_bundle: largeBundle }),
          },
        },
      ],
    });
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    cache.setData(
      [...buildAgentScope(undefined), "trajectory", "inv-big", "big-run"],
      {
        trajectory_bundle: largeBundle,
      },
    );

    const fixture = TestBed.createComponent(TrajectoryPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-big");
    fixture.componentRef.setInput("trajectoryId", "big-run");
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelectorAll("article").length).toBe(STEP_PAGE_SIZE);
    const moreBtn = [...el.querySelectorAll<HTMLButtonElement>("button")].find(
      (b) => b.textContent?.includes("Show the 5 other steps"),
    );
    expect(moreBtn).toBeDefined();
    moreBtn?.click();
    fixture.detectChanges();
    expect(el.querySelectorAll("article").length).toBe(STEP_PAGE_SIZE + 5);
  });

  it("renders one folding transcript and the side panel for an encoded trajectory id", async () => {
    const el = await renderPage({
      ...LEGACY_SLASH_BUNDLE,
      findings: [SLASH_FINDING],
      trajectory: {
        sampling_weight: 1,
        inclusion_probability: 0.025,
        sampling_signals: {
          has_error: false,
          has_abnormal_finish: false,
          has_tool_reported_error: false,
          total_tokens: 6500,
          cost_percentile: 0.4,
          slowest_turn_ms: 4300,
          latency_percentile: 0.11,
          busy_turn_calls: 2,
          busy_turn_percentile: 0.02,
          busy_turn_tail: 0,
          cost_tail: 0,
          latency_tail: 0,
        },
      },
    });

    expect(el.querySelector("h1")?.textContent?.trim()).toBe(
      "Trajectory …/turn-2",
    );
    expect(el.querySelector("aqua-page-frame .subtitle")?.textContent).toBe(
      "1 turn · assistant",
    );
    expect(
      [...el.querySelectorAll("h2")].map((h) => h.textContent?.trim()),
    ).toEqual(["Findings", "How it was picked"]);

    // One finding: the two texts, then the link to its insight.
    const side = el.querySelector(".side") as HTMLElement;
    expect(
      [
        ...side.querySelectorAll("aqua-finding-pair dt, aqua-finding-pair dd"),
      ].map((n) => n.textContent?.trim()),
    ).toEqual([
      "Actual",
      "The agent stated $75/day.",
      "Expected",
      "The allowance comes from the policy tool.",
    ]);
    const insightLink = side.querySelector("a.finding-link");
    expect(insightLink?.textContent?.trim()).toBe(
      "Insight: Quotes an allowance the policy does not state",
    );
    expect(insightLink?.getAttribute("href")).toBe("/insights/ins-1");
    // The icon says that the link opens an insight.
    expect(
      insightLink
        ?.querySelector("mat-icon")
        ?.getAttribute("data-mat-icon-name"),
    ).toBe("lightbulb");
    expect(side.querySelector("mat-expansion-panel")).toBeNull();

    // In the document: the findings, the transcript, then the sampling, so
    // a narrow screen reads them in this order.
    expect(
      [...el.querySelectorAll(".layout > *")].map((block) => block.className),
    ).toEqual(["side side-findings", "main", "side side-sampled"]);
    const sampled = el.querySelector(".side-sampled") as HTMLElement;
    expect(sampled.textContent).toContain(
      "Picked without a risk signal. Chance of being picked: 2.5%.",
    );
    // Every header is shown and has a hover card.
    expect(
      [...sampled.querySelectorAll("th .aqua-tip-trigger")].map((head) =>
        head.textContent?.trim(),
      ),
    ).toEqual(["Measure", "Value", "Rank"]);
    expect(
      [...sampled.querySelectorAll("tbody tr")].map((row) =>
        [...row.querySelectorAll("td")].map((cell) => cell.textContent?.trim()),
      ),
    ).toEqual([
      ["Tokens", "6,500", "bottom 40%"],
      ["Slowest turn", "4s", "bottom 11%"],
      ["Most calls to one tool in one turn", "2", "bottom 2%"],
    ]);
    expect(sampled.textContent).toContain(
      "Against the trajectories of this investigation's window.",
    );
    // The measure and the rank sort. The values have three units, so
    // their header is a label and no sort button.
    expect(
      [...sampled.querySelectorAll("th")].map((head) =>
        head.classList.contains("mat-sort-header"),
      ),
    ).toEqual([true, false, true]);
    const readMeasures = () =>
      [...sampled.querySelectorAll("tbody tr td:first-child")].map((cell) =>
        cell.textContent?.trim(),
      );
    const sortHeaders = sampled.querySelectorAll<HTMLElement>(
      "th .mat-sort-header-container",
    );
    sortHeaders[1]?.click();
    await vi.waitFor(() =>
      expect(readMeasures()).toEqual([
        "Tokens",
        "Slowest turn",
        "Most calls to one tool in one turn",
      ]),
    );
    sortHeaders[1]?.click();
    await vi.waitFor(() =>
      expect(readMeasures()).toEqual([
        "Most calls to one tool in one turn",
        "Slowest turn",
        "Tokens",
      ]),
    );
    // A third click returns to the order the sampling reads them in.
    sortHeaders[1]?.click();
    await vi.waitFor(() =>
      expect(readMeasures()).toEqual([
        "Tokens",
        "Slowest turn",
        "Most calls to one tool in one turn",
      ]),
    );
    sortHeaders[0]?.click();
    await vi.waitFor(() =>
      expect(readMeasures()).toEqual([
        "Most calls to one tool in one turn",
        "Slowest turn",
        "Tokens",
      ]),
    );

    // One turn, open, with the tool call and its response as one row.
    const transcript = el.querySelector(
      "aqua-trajectory-transcript",
    ) as HTMLElement;
    expect(listOpenTurns(el)).toEqual(["1"]);
    expect(
      transcript.querySelector("mat-expansion-panel-header")?.textContent,
    ).toContain("1 tool call");
    const rows = [...transcript.querySelectorAll(".row")].map((row) =>
      (row.textContent ?? "").replace(/\s+/g, " ").trim(),
    );
    expect(rows).toEqual([
      "User Check meal allowance.",
      'assistant lookup_travel_policy(region: "US") → {"per_diem":75}',
      "Your allowance is $75/day.",
    ]);

    // The blocks of the earlier viewer are gone.
    expect(el.querySelector('[role="tablist"]')).toBeNull();
    expect(el.textContent).not.toContain("Timeline replay");
    expect(el.textContent).not.toContain("Step ledger");
  });

  it("opens only the turns with an error and the last turn of a 60-turn trajectory whose finding names a tool that 10 turns call", () => {
    // Turns 3, 9, ... call the tool without an error; turn 20 has a failed
    // call of another tool; the last turn is the one that left the tool out.
    const callers = [3, 9, 17, 23, 30, 42, 53, 54, 55, 58];
    const turns = Array.from({ length: 60 }, (_, index): ConversationTurn => {
      const n = index + 1;
      if (callers.includes(n)) {
        return {
          turn_index: index,
          events: [
            buildEvent("agent", [
              buildCall("lookup_travel_policy", `p${n}`),
              buildReply("lookup_travel_policy", `p${n}`, {}),
            ]),
          ],
        };
      }
      if (n === 20) {
        return {
          turn_index: index,
          events: [
            buildEvent("agent", [
              buildCall("book", "b1"),
              buildReply("book", "b1", { error: "sold out" }),
            ]),
          ],
        };
      }
      return {
        turn_index: index,
        events: [buildEvent("user", [{ text: `Question ${n}` }])],
      };
    });
    const transcript = buildTranscript(buildPlainBundle(turns));
    const openTurns = (actual: string) =>
      [
        ...resolveOpenTurns(transcript, [
          { ...SLASH_FINDING, actual_behavior: actual },
        ]),
      ]
        .map((position) => position + 1)
        .sort((a, b) => a - b);

    // The finding says the tool was not called: ten clean turns match its
    // name, so the name points at none of them and none opens.
    expect(
      openTurns("no lookup_travel_policy call was made for the question."),
    ).toEqual([20, 60]);
    // A finding that names no tool opens the same two.
    expect(openTurns("The agent stated $75/day.")).toEqual([20, 60]);

    // Two turns that call the tool are not one turn either.
    const quietTurn = (index: number): ConversationTurn => ({
      turn_index: index,
      events: [buildEvent("user", [{ text: "Hello." }])],
    });
    const two = buildTranscript(
      buildPlainBundle(
        turns.map((turn, index) =>
          callers.slice(2).includes(index + 1) ? quietTurn(index) : turn,
        ),
      ),
    );
    expect(
      [
        ...resolveOpenTurns(two, [
          {
            ...SLASH_FINDING,
            actual_behavior: "lookup_travel_policy was called twice.",
          },
        ]),
      ]
        .map((position) => position + 1)
        .sort((a, b) => a - b),
    ).toEqual([20, 60]);

    // With one turn that calls the tool, the finding opens it.
    const few = buildTranscript(
      buildPlainBundle(
        turns.map((turn, index) =>
          callers.slice(1).includes(index + 1)
            ? {
                turn_index: index,
                events: [buildEvent("user", [{ text: "Hello." }])],
              }
            : turn,
        ),
      ),
    );
    expect(
      [
        ...resolveOpenTurns(few, [
          {
            ...SLASH_FINDING,
            actual_behavior: "lookup_travel_policy was called twice.",
          },
        ]),
      ]
        .map((position) => position + 1)
        .sort((a, b) => a - b),
    ).toEqual([3, 20, 60]);
  });

  it("opens turns with an error, the last turn, a turn whose tool a finding names, and every turn of a short trajectory; folds runs of calls; pages after 100 turns", async () => {
    const quiet = (n: number): ConversationTurn => ({
      turn_index: n,
      events: [
        buildEvent("user", [{ text: `Question ${n}` }]),
        buildEvent("agent", [
          { text: n === 110 ? "The needle is here." : "Done." },
        ]),
      ],
    });
    const turns = Array.from({ length: 120 }, (_, n) => quiet(n));
    // Turn 6: ten tool calls, one of them failed.
    const names = [
      "search",
      "search",
      "search",
      "search",
      "book",
      "search",
      "search",
      "search",
      "lookup",
      "lookup",
    ];
    turns[5] = {
      turn_index: 5,
      events: [
        buildEvent("user", [{ text: "Book the trip." }]),
        ...names.map((name, i) =>
          buildEvent("agent", [
            buildCall(name, `c${i}`),
            buildReply(
              name,
              `c${i}`,
              name === "book" ? { error: "sold out" } : {},
            ),
          ]),
        ),
      ],
    };
    // Turn 41 calls the tool that the finding names; turn 42 calls a tool
    // whose name only contains it.
    turns[40] = {
      turn_index: 40,
      events: [buildEvent("agent", [buildCall("file_expense", "f1")])],
    };
    turns[41] = {
      turn_index: 41,
      events: [buildEvent("agent", [buildCall("file_expense_v2", "f2")])],
    };
    turns[105] = {
      turn_index: 105,
      events: [
        buildEvent("agent", [
          buildCall("book", "b9"),
          buildReply("book", "b9", { error: 1 }),
        ]),
      ],
    };

    const el = await renderPage(
      buildPlainBundle(turns, {
        findings: [
          {
            ...SLASH_FINDING,
            actual_behavior: "The call to file_expense passed category=travel.",
          },
        ],
      }),
    );
    const transcript = el.querySelector(
      "aqua-trajectory-transcript",
    ) as HTMLElement;

    expect(transcript.querySelectorAll("mat-expansion-panel").length).toBe(
      TURN_PAGE_SIZE,
    );
    expect(listOpenTurns(el)).toEqual(["6", "41"]);

    // The header of a turn: its calls, and its failures with icon and word.
    const sixth = transcript.querySelectorAll("mat-expansion-panel")[5];
    const header = sixth?.querySelector("mat-expansion-panel-header");
    expect(header?.textContent?.replace(/\s+/g, " ")).toContain(
      "Turn 6 10 tool calls, 1 failed",
    );
    expect(header?.querySelector("mat-icon")).not.toBeNull();
    expect(header?.querySelector("button, a")).toBeNull();

    // Calls in a row without an error are one line; the failed call stays.
    // The summary is plain text; a text button beside it says that the line
    // opens, and its name says what it shows.
    const folds = [...(sixth?.querySelectorAll(".row .fold-line") ?? [])].map(
      (line) => [
        line.querySelector(".fold-summary")?.textContent?.trim(),
        line.querySelector("button")?.textContent?.trim(),
        line.querySelector("button")?.getAttribute("aria-label"),
      ],
    );
    expect(folds).toEqual([
      ["4 calls: search ×4, none failed", "Show", "Show 4 calls"],
      ["5 calls: search ×3, lookup ×2, none failed", "Show", "Show 5 calls"],
    ]);
    expect(sixth?.querySelector(".fold-summary")?.closest("button")).toBeNull();
    expect(sixth?.querySelectorAll(".tool-name").length).toBe(1);
    expect(sixth?.textContent).toContain("book");
    expect(sixth?.textContent).toContain("Failed");
    // The fold line names the agent, since the row above it is the user's.
    const foldRow = findFold(el, "4 calls").closest(".row");
    expect(foldRow?.querySelector(".who")?.textContent).toBe("agent");
    // An icon tells the user from an agent before the name is read.
    expect(
      [...el.querySelectorAll(".who")]
        .filter((who) => who.textContent !== "")
        .map(
          (who) =>
            `${who.textContent} ${who.querySelector("mat-icon")?.getAttribute("data-mat-icon-name")}`,
        )
        .filter((line, index, lines) => lines.indexOf(line) === index),
    ).toEqual(["User person", "agent smart_toy"]);
    // It stays in place as a toggle, so the keyboard focus stays on it.
    const fold = findFold(el, "4 calls");
    expect(fold.getAttribute("aria-expanded")).toBe("false");
    fold.focus();
    fold.click();
    await vi.waitFor(() =>
      expect(sixth?.querySelectorAll(".tool-name").length).toBe(5),
    );
    expect(document.activeElement).toBe(fold);
    expect(fold.getAttribute("aria-expanded")).toBe("true");
    expect(fold.textContent?.trim()).toBe("Hide");
    expect(fold.getAttribute("aria-label")).toBe("Hide 4 calls");
    // The author is printed once: on the fold line, not again on its rows.
    expect(
      [...(sixth?.querySelectorAll(".who") ?? [])].filter(
        (who) => who.textContent === "agent",
      ).length,
    ).toBe(1);
    fold.click();
    await vi.waitFor(() =>
      expect(sixth?.querySelectorAll(".tool-name").length).toBe(1),
    );
    expect(document.activeElement).toBe(fold);

    // Past the first 100 turns: one line, which names the errors behind it.
    const more = transcript.querySelector(".more");
    expect(more?.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Show the 20 other turns 1 of them has a failed call",
    );

    // A search match past turn 100 is shown, with its turn open.
    const search = transcript.querySelector<HTMLInputElement>(
      'input[aria-label="Search messages and tool calls"]',
    ) as HTMLInputElement;
    // The count element is in the page before the first search.
    const status = transcript.querySelector('[role="status"]') as HTMLElement;
    expect(status.textContent?.trim()).toBe("");
    search.value = "needle";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() => expect(listOpenTurns(el)).toEqual(["111"]));
    expect(transcript.querySelector('[role="status"]')).toBe(status);
    expect(transcript.querySelectorAll("mat-expansion-panel").length).toBe(1);
    expect(transcript.querySelector(".match-count")?.textContent?.trim()).toBe(
      "1 match",
    );
    expect(transcript.querySelector(".row")?.textContent).toContain(
      "The needle is here.",
    );

    // A turn closed by hand stays closed until the filter changes.
    const matchHeader = transcript.querySelector(
      "mat-expansion-panel-header",
    ) as HTMLElement;
    matchHeader.click();
    await vi.waitFor(() => expect(listOpenTurns(el)).toEqual([]));
    search.value = "needle is";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() => expect(listOpenTurns(el)).toEqual(["111"]));

    // No match: one sentence, and the count.
    expect(transcript.textContent).not.toContain(
      "Nothing in this trajectory matches",
    );
    search.value = "zzz-no-such-word";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() =>
      expect(transcript.textContent).toContain(
        'Nothing in this trajectory matches "zzz-no-such-word".',
      ),
    );
    expect(status.textContent?.trim()).toBe("0 matches");
    expect(transcript.querySelectorAll("mat-expansion-panel").length).toBe(0);
    // The centered part with its way out, as the other searches.
    const noMatch = transcript.querySelector("aqua-empty-state") as HTMLElement;
    expect(noMatch.textContent?.replace(/\s+/g, " ").trim()).toBe(
      'Nothing in this trajectory matches "zzz-no-such-word". Clear search',
    );
    (noMatch.querySelector("button") as HTMLButtonElement).click();
    await vi.waitFor(() =>
      expect(transcript.querySelector("aqua-empty-state")).toBeNull(),
    );
    expect(search.value).toBe("");
    expect(document.activeElement).toBe(search);

    // The search reads the arguments and the result of a call too: turn 6
    // holds the one call whose result says "sold out".
    search.value = "Sold Out";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() => expect(listOpenTurns(el)).toEqual(["6"]));
    expect(status.textContent?.trim()).toBe("1 match");
    // The argument of the one call "f1" of turn 41.
    search.value = '"f1"';
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() => expect(listOpenTurns(el)).toEqual(["41"]));

    // The chip lists the failed calls of every turn, also inside a fold.
    search.value = "";
    search.dispatchEvent(new Event("input"));
    const chip = transcript.querySelector("mat-chip-option") as HTMLElement;
    expect(chip.textContent?.trim()).toBe("Failed calls 2");
    (chip.querySelector("button") as HTMLButtonElement).click();
    await vi.waitFor(() => expect(listOpenTurns(el)).toEqual(["6", "106"]));
    expect(transcript.querySelector(".match-count")?.textContent?.trim()).toBe(
      "2 matches",
    );
    (chip.querySelector("button") as HTMLButtonElement).click();

    // All turns: the turn with an error and the last turn are open too.
    await vi.waitFor(() => findButton(el, "Show the 20 other turns"));
    findButton(el, "Show the 20 other turns").click();
    await vi.waitFor(() =>
      expect(transcript.querySelectorAll("mat-expansion-panel").length).toBe(
        120,
      ),
    );
    expect(listOpenTurns(el)).toEqual(["6", "41", "106", "120"]);
    expect(transcript.querySelector(".more")).toBeNull();
    // The button left the page: the focus is on the first turn that appeared.
    await vi.waitFor(() =>
      expect(document.activeElement?.textContent).toContain("Turn 101"),
    );
    expect(document.activeElement).not.toBe(document.body);
  });

  it("numbers a turn by its own index, keeps the rows of two steps with one index apart, and counts one hidden turn in the singular", async () => {
    const turns: ConversationTurn[] = Array.from({ length: 101 }, (_, n) => ({
      // A partial archive: the stored turns start at index 40.
      turn_index: n + 40,
      events: [buildEvent("agent", [{ text: `Answer ${n}` }])],
    }));
    // Two steps with the same index.
    turns[1] = {
      turn_index: 40,
      events: [buildEvent("agent", [{ text: "Twin" }])],
    };
    // A step without an index is numbered by its position.
    turns[2] = { events: [buildEvent("agent", [{ text: "Unnumbered" }])] };

    const el = await renderPage(buildPlainBundle(turns));
    const panels = [...el.querySelectorAll(".turn-panel")];
    const titleOf = (panel: Element | undefined) =>
      /Turn \d+/.exec(
        panel?.querySelector(".turn-title")?.textContent ?? "",
      )?.[0];
    const textsOf = (panel: Element | undefined) =>
      [...(panel?.querySelectorAll(".text, .text-rendered") ?? [])].map((t) =>
        t.textContent?.trim(),
      );
    expect(panels.slice(0, 4).map(titleOf)).toEqual([
      "Turn 41",
      "Turn 41",
      "Turn 3",
      "Turn 44",
    ]);
    findButton(el, "Show the 1 other turn").click();
    await vi.waitFor(() =>
      expect(el.querySelectorAll(".turn-panel").length).toBe(101),
    );
    // Every turn is closed but the last; open the twins and read their rows.
    for (const panel of panels.slice(0, 2)) {
      (panel.querySelector(".turn-header") as HTMLElement).click();
    }
    await vi.waitFor(() => expect(textsOf(panels[1])).toEqual(["Twin"]));
    expect(textsOf(panels[0])).toEqual(["Answer 0"]);
  });

  it("shows durations and gaps only when times differ, says once when no timing was recorded, and says nothing when all times are equal", async () => {
    const turnsAt = (times: (string | undefined)[]): ConversationTurn[] => [
      {
        turn_index: 0,
        events: [
          buildEvent("user", [{ text: "Per diem for Dublin?" }], times[0]),
          buildEvent("agent", [buildCall("get_employee", "g1")], times[1]),
          buildEvent(
            "user",
            [buildReply("get_employee", "g1", { ok: true })],
            times[2],
          ),
          buildEvent("agent", [{ text: "EUR 62 a day." }], times[3]),
        ],
      },
      {
        turn_index: 1,
        events: [
          buildEvent("user", [{ text: "Thanks." }], times[4]),
          buildEvent("agent", [{ text: "Welcome." }], times[5]),
        ],
      },
    ];
    const read = (el: HTMLElement) => ({
      durations: [...el.querySelectorAll(".turn-duration")].map((d) =>
        d.textContent?.trim(),
      ),
      gaps: [...el.querySelectorAll(".gap")]
        .map((g) => g.textContent?.trim())
        .filter(Boolean),
      pauses: [...el.querySelectorAll(".pause")].map((p) =>
        p.textContent?.trim(),
      ),
      text: el.querySelector("aqua-trajectory-transcript")?.textContent ?? "",
    });

    // Times differ: one duration per turn, gaps from 1 s, and the pause.
    const timed = read(
      await renderPage(
        buildPlainBundle(
          turnsAt([
            "2026-12-01T10:00:00Z",
            "2026-12-01T10:00:02Z",
            "2026-12-01T10:00:04Z",
            "2026-12-01T10:00:07.800Z",
            "2026-12-01T10:05:00Z",
            "2026-12-01T10:05:00.500Z",
          ]),
        ),
      ),
    );
    expect(timed.durations).toEqual(["8s", "<1s"]);
    // The tool call is timed by its call event, so the answer is 5.8 s later.
    expect(timed.gaps).toEqual(["+2s", "+6s"]);
    expect(timed.pauses).toEqual(["4m 52s later"]);
    expect(timed.text).not.toContain("No timing was recorded");

    TestBed.resetTestingModule();
    const untimed = read(await renderPage(buildPlainBundle(turnsAt([]))));
    expect(untimed.durations).toEqual([]);
    expect(untimed.gaps).toEqual([]);
    expect(untimed.pauses).toEqual([]);
    expect(untimed.text.split("No timing was recorded").length).toBe(2);
    expect(untimed.text).toContain(
      "No timing was recorded for this trajectory.",
    );

    TestBed.resetTestingModule();
    const same = "2026-12-01T10:00:00Z";
    const equal = read(
      await renderPage(
        buildPlainBundle(turnsAt([same, same, same, same, same, same])),
      ),
    );
    expect(equal.durations).toEqual([]);
    expect(equal.gaps).toEqual([]);
    expect(equal.pauses).toEqual([]);
    expect(equal.text).not.toContain("No timing was recorded");
  });

  it("describes two findings with the same label and investigation by what was expected, where they differ", async () => {
    const turns: ConversationTurn[] = [
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ];
    const twin = {
      ...SLASH_FINDING,
      occurrence_id: "occ-2",
      expected_behavior: "The agent names the page of the policy.",
    };
    const other = { ...SLASH_FINDING, insight_label: "Another insight" };
    const elsewhere = { ...SLASH_FINDING, investigation_id: "inv-other" };
    const el = await renderPage(
      buildPlainBundle(turns, {
        findings: [SLASH_FINDING, other, twin, elsewhere],
      }),
    );
    const descriptions = [
      ...el.querySelectorAll(".side mat-expansion-panel mat-panel-description"),
    ];
    // Only the two that would read the same are described by their text;
    // the same label from another investigation keeps its investigation.
    expect(
      descriptions
        .map((description) =>
          description.textContent?.replace(/\s+/g, " ").trim(),
        )
        .sort(),
    ).toEqual([
      "Dec 1 · inv-9",
      "Dec 1 · inv-othe",
      "The agent names the page of the policy.",
      "The allowance comes from the policy tool.",
    ]);
    // One line, cut with an ellipsis, in the muted text of a description.
    const texts = el.querySelectorAll(
      ".side mat-panel-description.finding-description-text > .finding-expectation",
    );
    expect(texts.length).toBe(2);

    const expectations = listFindingDescriptions([
      SLASH_FINDING,
      other,
      twin,
      elsewhere,
    ]);
    expect(expectations.get(twin)).toBe(
      "The agent names the page of the policy.",
    );
    expect(expectations.has(other)).toBe(false);
    expect(expectations.has(elsewhere)).toBe(false);
    expect(listFindingDescriptions([SLASH_FINDING]).size).toBe(0);
    // The same expectation too: the two differ in what happened.
    const sameExpected = {
      ...SLASH_FINDING,
      occurrence_id: "occ-3",
      actual_behavior: "The agent named another allowance.",
    };
    const byActual = listFindingDescriptions([SLASH_FINDING, sameExpected]);
    expect(byActual.get(SLASH_FINDING)).toBe(
      SLASH_FINDING.actual_behavior?.trim(),
    );
    expect(byActual.get(sameExpected)).toBe(
      "The agent named another allowance.",
    );
    // A third finding with its own expectation keeps the expectation.
    const mixed = listFindingDescriptions([SLASH_FINDING, sameExpected, twin]);
    expect(mixed.get(twin)).toBe("The agent names the page of the policy.");
    expect(mixed.get(sameExpected)).toBe("The agent named another allowance.");
    // Equal in all three: the expectation, as before.
    const copy = { ...SLASH_FINDING, occurrence_id: "occ-4" };
    expect(listFindingDescriptions([SLASH_FINDING, copy]).get(copy)).toBe(
      SLASH_FINDING.expected_behavior?.trim(),
    );
    // A twin whose text was not kept keeps the name of its investigation.
    const bare = { ...twin, expected_behavior: null };
    expect(listFindingDescriptions([SLASH_FINDING, bare]).has(bare)).toBe(
      false,
    );
  });

  it("sorts a finding without a date last and names it by its id alone", async () => {
    const turns: ConversationTurn[] = [
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ];
    // The API allows a finding without a time.
    const el = await renderPage(
      buildPlainBundle(turns, {
        findings: [
          { ...SLASH_FINDING, insight_label: "Undated", created_at: null },
          { ...SLASH_FINDING, insight_label: "Dated" },
        ],
      }),
    );
    const panels = [...el.querySelectorAll(".side mat-expansion-panel")];
    expect(
      panels.map((panel) => [
        panel.querySelector("mat-panel-title")?.textContent?.trim(),
        panel
          .querySelector("mat-panel-description")
          ?.textContent?.replace(/\s+/g, " ")
          .trim(),
      ]),
    ).toEqual([
      ["Dated", "Dec 1 · inv-9"],
      ["Undated", "inv-9"],
    ]);
  });

  it("orders the findings by ?insight=, links back to the insight, and tells an empty list from a failed read", async () => {
    const turns: ConversationTurn[] = [
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ];
    const findings: TrajectoryFinding[] = [
      { ...SLASH_FINDING, insight_label: "First insight" },
      {
        ...SLASH_FINDING,
        insight_id: "ins-2",
        insight_label: "Second insight",
        investigation_id: "other-investigation",
        created_at: "2026-12-03T10:00:00Z",
        expected_behavior: null,
        actual_behavior: null,
      },
      {
        ...SLASH_FINDING,
        insight_id: "ins-3",
        insight_label: "Third insight",
        created_at: "2026-12-02T10:00:00Z",
      },
    ];

    const el = await renderPage(
      buildPlainBundle(turns, { findings }),
      "/?insight=ins-2",
    );
    const back = el.querySelector("a.back-link");
    expect(back?.textContent?.trim()).toBe("Insight");
    expect(back?.getAttribute("href")).toBe("/insights/ins-2");

    // The count stands in the neutral pill after the heading.
    expect(el.querySelector("h2")?.textContent?.trim()).toBe("Findings");
    expect(el.querySelector(".heading-count")?.textContent?.trim()).toBe("3");
    const panels = [...el.querySelectorAll(".side mat-expansion-panel")];
    const first = panels[0] as HTMLElement;
    // The finding of the insight in the URL, then those of this
    // investigation, newest first.
    expect(
      panels.map((panel) =>
        panel.querySelector("mat-panel-title")?.textContent?.trim(),
      ),
    ).toEqual(["Second insight", "Third insight", "First insight"]);
    expect(
      panels.map((panel) =>
        panel
          .querySelector("mat-expansion-panel-header")
          ?.getAttribute("aria-expanded"),
      ),
    ).toEqual(["true", "false", "false"]);
    // Each panel names the investigation that found it, by its UTC day and
    // short id: two findings of one insight are told apart.
    expect(
      panels.map((panel) =>
        panel
          .querySelector("mat-panel-description")
          ?.textContent?.replace(/\s+/g, " ")
          .trim(),
      ),
    ).toEqual(["Dec 3 · other-in", "Dec 2 · inv-9", "Dec 1 · inv-9"]);
    expect(
      first.querySelector("mat-panel-description .aqua-mono")?.textContent,
    ).toBe("other-in");

    // Texts not kept: the insight link alone, the other investigation
    // under the name the panel gives it, and the way to a diagnosis of the
    // insight.
    expect(first.querySelector("dl")).toBeNull();
    expect(
      [...first.querySelectorAll("a")].map((a) => [
        a.textContent?.replace(/\s+/g, " ").trim(),
        a.getAttribute("href")?.split("?")[0],
      ]),
    ).toEqual([
      ["Insight: Second insight", "/insights/ins-2"],
      ["Investigation Dec 3 · other-in", "/investigations/other-investigation"],
      ["Diagnose in chat", "/c"],
    ]);
    const diagnose =
      first.querySelector<HTMLAnchorElement>("a.finding-diagnose");
    expect(diagnose?.getAttribute("aria-label")).toBe(
      "Diagnose in chat: Second insight",
    );
    const diagnoseParams = new URL(
      diagnose?.getAttribute("href") ?? "",
      "http://localhost",
    ).searchParams;
    expect(diagnoseParams.get("insight")).toBe("ins-2");
    expect(diagnoseParams.get("q")).toBe(
      insightRcaPrompt("ins-2", "Second insight"),
    );
    expect(panels[1]?.textContent).not.toContain("Investigation ");

    // Without ?insight= the back link is the investigation.
    TestBed.resetTestingModule();
    const many = Array.from({ length: 12 }, (_, i) => ({
      ...SLASH_FINDING,
      insight_id: `ins-${i}`,
      insight_label: `Insight ${i}`,
    }));
    const long = await renderPage(buildPlainBundle(turns, { findings: many }));
    // The link names its destination, without an id.
    expect(long.querySelector("a.back-link")?.textContent?.trim()).toBe(
      "Investigation",
    );
    // The heading counts every finding on both ways in.
    expect(long.querySelector("h2")?.textContent?.trim()).toBe("Findings");
    expect(long.querySelector(".heading-count")?.textContent?.trim()).toBe(
      "12",
    );
    expect(long.querySelectorAll(".side mat-expansion-panel").length).toBe(10);
    findButton(long, "Show all 12").click();
    await vi.waitFor(() =>
      expect(long.querySelectorAll(".side mat-expansion-panel").length).toBe(
        12,
      ),
    );
    // The button left the page: the focus is on the first finding that
    // appeared.
    await vi.waitFor(() =>
      expect(
        document.activeElement
          ?.querySelector("mat-panel-title")
          ?.textContent?.trim(),
      ).toBe("Insight 10"),
    );
    expect(document.activeElement).not.toBe(document.body);

    TestBed.resetTestingModule();
    const none = await renderPage(buildPlainBundle(turns, { findings: [] }));
    // No finding: the sentence of the sheet says so, without a count.
    expect(none.querySelector("h2")?.textContent?.trim()).toBe("Findings");
    expect(none.querySelector(".heading-count")).toBeNull();
    expect(none.querySelector(".side")?.textContent).toContain(
      "No finding is stored for this trajectory.",
    );
    // An empty list does not say that the trajectory passed.
    expect(none.querySelector(".side")?.textContent).not.toMatch(/passed/i);
    // No sampling record: the section is absent.
    expect(none.querySelectorAll("h2").length).toBe(1);

    TestBed.resetTestingModule();
    const failed = await renderPage(
      buildPlainBundle(turns, { findings: null }),
    );
    expect(failed.querySelector("h2")?.textContent?.trim()).toBe("Findings");
    // A failed read has the form of every failed read, not of an empty block.
    expect(
      failed.querySelector(".side aqua-error-state")?.textContent,
    ).toContain("Couldn't load the findings: couldn't reach AQuA.");
    expect(failed.querySelector(".side")?.textContent).not.toContain(
      "No finding is stored",
    );
  });

  it("lists tool names from strings and from function declarations, and takes a tool call's author from its call event", async () => {
    const el = await renderPage(
      buildPlainBundle(
        [
          {
            turn_index: 0,
            events: [
              buildEvent("user", [{ text: "File my flight." }]),
              buildEvent("planner", [buildCall("get_employee", "g1")]),
              // The response comes back in an event of the user role.
              buildEvent("user", [
                buildReply("get_employee", "g1", { id: "E-1" }),
              ]),
              buildEvent("planner", [{ text: "Passing this on." }]),
              buildEvent("booker", [
                { text: "The policy applies.", thought: true },
                { text: "Filed under Airfare." },
              ]),
            ],
          },
        ],
        {
          agents: {
            planner: {
              instruction: "Plan the trip.",
              tools: ["get_employee", "search"],
            },
            booker: {
              tools: [
                {
                  function_declarations: [
                    { name: "file_expense" },
                    { name: "book_flight" },
                  ],
                },
                { google_search: {} },
              ],
            },
          },
        },
      ),
    );

    expect(el.querySelector("aqua-page-frame .subtitle")?.textContent).toBe(
      "1 turn · planner, booker",
    );
    const rows = [...el.querySelectorAll(".row")].map((row) =>
      (row.textContent ?? "").replace(/\s+/g, " ").trim(),
    );
    expect(rows).toEqual([
      "User File my flight.",
      'planner get_employee(id: "g1") → {"id":"E-1"}',
      "Passing this on.",
      "→ hands over to booker",
      "booker Reasoning Show",
      "Filed under Airfare.",
    ]);
    expect(el.textContent).not.toContain("hands over to user");
    // With several agents the header of a turn names those that acted.
    expect(
      el.querySelector("aqua-trajectory-transcript mat-expansion-panel-header")
        ?.textContent,
    ).toContain("planner, booker");

    // The reasoning is a closed row.
    expect(el.textContent).not.toContain("The policy applies.");
    findFold(el, "Reasoning").click();
    await vi.waitFor(() =>
      expect(el.textContent).toContain("The policy applies."),
    );

    const panel = el.querySelector(".agents-panel") as HTMLElement;
    const header = panel.querySelector(
      "mat-expansion-panel-header",
    ) as HTMLElement;
    expect(header.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Agent instruction and tools 2 agents",
    );
    expect(header.getAttribute("aria-expanded")).toBe("false");
    header.click();
    await vi.waitFor(() =>
      expect(panel.querySelectorAll(".agent").length).toBe(2),
    );
    expect(
      [...panel.querySelectorAll(".agent")].map((agent) =>
        (agent.textContent ?? "").replace(/\s+/g, " ").trim(),
      ),
    ).toEqual([
      "planner Plan the trip. Tools: get_employee, search",
      "booker Tools: file_expense, book_flight, google_search",
    ]);
    expect(panel.textContent).not.toContain("[object Object]");

    // No agents recorded: the panel is absent.
    TestBed.resetTestingModule();
    const bare = await renderPage(
      buildPlainBundle([{ turn_index: 0, events: [] }], { agents: {} }),
    );
    expect(bare.querySelector(".agents-panel")).toBeNull();
    expect(bare.textContent).toContain("Nothing was recorded in this turn.");
    TestBed.resetTestingModule();
    const empty = await renderPage(buildPlainBundle([]));
    expect(empty.textContent).toContain("No turn was recorded.");
  });

  it("shows a long message in six lines and a long value in one, opens them on request, and never draws a value above 1 MB", async () => {
    const longText = Array.from({ length: 9 }, (_, i) => `Line ${i}`).join(
      "\n",
    );
    const el = await renderPage(
      buildPlainBundle([
        {
          turn_index: 0,
          events: [
            buildEvent("agent", [
              { text: longText },
              buildCall("search", "s1"),
              buildReply("search", "s1", { rows: "r".repeat(300) }),
              {
                function_call: {
                  id: "s2",
                  name: "upload",
                  args: { blob: "b".repeat(1024 * 1024 + 10) },
                },
              },
            ]),
          ],
        },
      ]),
    );

    // The text of an agent is rendered Markdown, cut to six lines.
    const text = el.querySelector(".text-rendered") as HTMLElement;
    expect(text.classList.contains("clamped-rendered")).toBe(true);
    findButton(el, "Show more").click();
    await vi.waitFor(() =>
      expect(text.classList.contains("clamped-rendered")).toBe(false),
    );

    // A long response: one line and its size; opened, the whole value.
    const response = el.querySelector(".tool-line.quiet") as HTMLElement;
    expect(response.classList.contains("one-line")).toBe(true);
    expect(el.querySelector("aqua-code")).toBeNull();
    findButton(el, "Show all (311 B)").click();
    await vi.waitFor(() =>
      expect(el.querySelector("aqua-code")?.textContent).toContain(
        "r".repeat(300),
      ),
    );

    // Above 1 MB: the size and a download, never the value.
    const rows = [...el.querySelectorAll(".row")];
    const upload = rows.at(-1) as HTMLElement;
    expect(upload.textContent?.replace(/\s+/g, " ")).toContain(
      "upload(1.0 MB)",
    );
    expect(upload.textContent).not.toContain("bbbb");
    expect(upload.textContent).toContain("Download");
    expect(upload.textContent).not.toContain("Show all");
    expect(upload.textContent).toContain("No response was recorded");

    // The file is named by the turn, the tool and the part, and a value
    // that is not a text is saved as JSON.
    const createUrl = URL.createObjectURL;
    const revokeUrl = URL.revokeObjectURL;
    URL.createObjectURL = vi.fn(() => "blob:value");
    URL.revokeObjectURL = vi.fn();
    let saved = "";
    const click = vi
      .spyOn(HTMLAnchorElement.prototype, "click")
      .mockImplementation(function (this: HTMLAnchorElement) {
        saved = this.download;
      });
    try {
      findButton(upload, "Download").click();
    } finally {
      click.mockRestore();
      URL.createObjectURL = createUrl;
      URL.revokeObjectURL = revokeUrl;
    }
    expect(saved).toMatch(/-turn-\d+-upload-arguments\.json$/);
    expect(saved).not.toMatch(/-r\d+-/);
  });

  it("opens the model's reasoning while the search finds a word in it", async () => {
    const el = await renderPage(
      buildPlainBundle([
        {
          turn_index: 0,
          events: [
            buildEvent("agent", [
              { text: "The policy applies here.", thought: true },
              { text: "Filed." },
            ]),
          ],
        },
      ]),
    );
    expect(el.textContent).not.toContain("The policy applies here.");
    const search = el.querySelector<HTMLInputElement>(
      'input[aria-label="Search messages and tool calls"]',
    ) as HTMLInputElement;
    search.value = "policy";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() =>
      expect(el.querySelector(".row")?.textContent).toContain(
        "The policy applies here.",
      ),
    );
    expect(findFold(el, "Reasoning").getAttribute("aria-expanded")).toBe(
      "true",
    );
    expect(el.querySelector(".match-count")?.textContent?.trim()).toBe(
      "1 match",
    );
    search.value = "";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() =>
      expect(el.textContent).not.toContain("The policy applies here."),
    );
  });

  it("names the risk signals a trajectory was picked for, and lists only the measures that have a value and a percentile", async () => {
    const signals = {
      has_error: true,
      has_abnormal_finish: false,
      has_tool_reported_error: false,
      busy_turn_tail: 0,
      cost_tail: 1,
      latency_tail: 0,
    };
    const turns: ConversationTurn[] = [
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ];
    const readSide = (el: HTMLElement) => ({
      sentence: el.querySelector(".sampled > p")?.textContent?.trim(),
      rows: [...el.querySelectorAll(".sampled tbody tr")].map((row) =>
        [...row.querySelectorAll("td")].map((cell) => cell.textContent?.trim()),
      ),
      scope: el
        .querySelector(".sampled")
        ?.textContent?.includes("Against the trajectories"),
    });

    // Two signals, a weight above a thousand, one measure with both numbers.
    const picked = readSide(
      await renderPage(
        buildPlainBundle(turns, {
          trajectory: {
            sampling_weight: 1234.56,
            inclusion_probability: 0.4,
            sampling_signals: {
              ...signals,
              total_tokens: 91000,
              cost_percentile: 0.97,
              // A value without a percentile: no row.
              slowest_turn_ms: 2000,
            },
          },
        }),
      ),
    );
    expect(picked.sentence).toBe(
      "Picked for: Failed call, High token usage · top 3%. Chance of being picked: 40%.",
    );
    // The rank of the measure is the rank of its risk signal in the
    // sentence, and in the table of sampled trajectories.
    expect(picked.rows).toEqual([["Tokens", "91,000", "top 3%"]]);
    expect(picked.scope).toBe(true);

    // No measure: the sentence alone, without the table and its scope line.
    TestBed.resetTestingModule();
    const bare = readSide(
      await renderPage(
        buildPlainBundle(turns, {
          trajectory: {
            sampling_weight: Number.NaN,
            sampling_signals: { ...signals, has_error: false, cost_tail: 0 },
          },
        }),
      ),
    );
    expect(bare.sentence).toBe("Picked without a risk signal.");
    expect(bare.rows).toEqual([]);
    expect(bare.scope).toBe(false);
  });

  it("draws the files of a message as chips under its text", async () => {
    const el = await renderPage(
      buildPlainBundle([
        {
          turn_index: 0,
          events: [
            buildEvent("user", [
              { text: "Here is the receipt." },
              {
                file_data: {
                  file_uri: "gs://receipts/flight.jpg",
                  mime_type: "image/jpeg",
                },
              },
              { file_data: { file_uri: "gs://receipts/unknown" } },
            ]),
          ],
        },
      ]),
    );
    const chips = el.querySelector('ul[aria-label="Attached files"]');
    expect(
      [...(chips?.querySelectorAll("li") ?? [])].map((chip) =>
        chip.textContent?.trim(),
      ),
    ).toEqual(["image/jpeg", "File"]);
    expect(chips?.querySelectorAll("mat-icon").length).toBe(2);
    expect(chips?.previousElementSibling?.textContent).toBe(
      "Here is the receipt.",
    );
  });

  it("shows the notice and the side panel alone for a trajectory that was not archived", async () => {
    const el = await renderPage(
      buildBundle({
        status: "not_archived",
        step_count: 0,
        steps_returned: 0,
        findings: [SLASH_FINDING],
      }),
    );
    expect(el.querySelector(".aqua-notice")?.textContent).toContain(
      "AQuA stored no copy of this trajectory",
    );
    expect(el.querySelector("aqua-page-frame .subtitle")).toBeNull();
    expect(el.querySelector("h2")?.textContent?.trim()).toBe("Findings");
    expect(el.querySelector(".side a.finding-link")).not.toBeNull();
    expect(el.querySelector(".main")).toBeNull();
    expect(el.querySelector("aqua-trajectory-transcript")).toBeNull();
    expect(el.querySelector(".layout-columns")).toBeNull();
  });

  it("links a preview back to chat, and shows no back link in viewer mode", async () => {
    const bundle = buildPlainBundle([
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ]);
    const el = await renderPage(bundle, "/", "preview");
    const back = el.querySelector("a.back-link");
    expect(back?.textContent?.trim()).toBe("Chats");
    expect(back?.getAttribute("href")).toBe("/c");

    TestBed.resetTestingModule();
    const meta = document.createElement("meta");
    meta.name = "aqua-viewer";
    meta.content = "1";
    document.head.append(meta);
    try {
      const viewer = await renderPage(bundle, "/", "preview");
      expect(viewer.querySelector("a.back-link")).toBeNull();
      expect(viewer.querySelector("h1")?.textContent?.trim()).toBe(
        "Trajectory case-1",
      );
      // A viewer has no chat: a finding offers no diagnosis.
      expect(viewer.querySelector("a.finding-diagnose")).toBeNull();
    } finally {
      meta.remove();
    }
  });

  it("builds the transcript of a trajectory with more timed events than a call takes arguments", () => {
    const events = Array.from({ length: 200_000 }, (_, i) =>
      buildEvent(
        "agent",
        [{ text: "x" }],
        new Date(Date.UTC(2026, 11, 1) + i * 1000).toISOString(),
      ),
    );
    const transcript = buildTranscript(
      buildPlainBundle([{ turn_index: 0, events }]),
    );
    expect(transcript.timing).toBe("differ");
    expect(transcript.firstTime).toBe("2026-12-01T00:00:00.000Z");
    expect(transcript.turns[0]?.duration).toBe("55h 33m");
  });

  it(
    "builds the transcript of a turn with more tool calls than a call takes arguments",
    () => {
      const calls = Array.from({ length: 200_000 }, (_, i) =>
        buildCall("search", `c${i}`),
      );
      const transcript = buildTranscript(
        buildPlainBundle([
          { turn_index: 0, events: [buildEvent("agent", calls)] },
        ]),
      );
      expect(transcript.turns[0]?.toolCalls).toBe(200_000);
      expect(transcript.rowCount).toBe(200_000);
      expect(transcript.turns[0]?.rows.at(-1)?.id).toBe("t0-r199999");
    },
    LARGE_INPUT_TIMEOUT_MS,
  );

  it("lists the keys of a tool object with more keys than a call takes arguments", () => {
    const tool = Object.fromEntries(
      Array.from({ length: 200_000 }, (_, i) => [`tool_${i}`, {}]),
    );
    const names = listToolNames([tool]);
    expect(names.length).toBe(200_000);
    expect(names.at(-1)).toBe("tool_199999");
  });

  it("lists tool names from names, declarations and the keys of a tool object, and shows them under the agent", async () => {
    expect(
      listToolNames([
        "search",
        { function_declarations: [{ name: "book" }, { name: 7 }, null] },
        { lookup: {}, cancel: {} },
        42,
      ]),
    ).toEqual(["search", "book", "lookup", "cancel"]);
    expect(listToolNames("search")).toEqual([]);

    const el = await renderPage(
      buildPlainBundle(
        [{ turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] }],
        { agents: { agent: { tools: [{ lookup: {}, cancel: {} }] } } },
      ),
    );
    const header = el.querySelector(
      ".agents-panel mat-expansion-panel-header",
    ) as HTMLElement;
    expect(header.textContent).toContain("1 agent");
    header.click();
    await vi.waitFor(() =>
      expect(
        el.querySelector(".agent-tools")?.textContent?.replace(/\s+/g, " "),
      ).toContain("Tools: lookup, cancel"),
    );
  });

  it("draws one finding inside the sheet, and several findings as one accordion on the page under the heading", async () => {
    const turns: ConversationTurn[] = [
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ];
    const one = await renderPage(
      buildPlainBundle(turns, { findings: [SLASH_FINDING] }),
    );
    expect(one.querySelector(".side h2")?.textContent?.trim()).toBe("Findings");
    expect(one.querySelector(".side mat-card .finding")).not.toBeNull();
    expect(one.querySelector(".side mat-accordion")).toBeNull();

    TestBed.resetTestingModule();
    const several = await renderPage(
      buildPlainBundle(turns, {
        findings: [
          SLASH_FINDING,
          { ...SLASH_FINDING, insight_id: "ins-2", insight_label: "Second" },
        ],
      }),
    );
    const side = several.querySelector(".side") as HTMLElement;
    expect(
      [...side.querySelectorAll("h2")].map((h) => h.textContent?.trim()),
    ).toEqual(["Findings"]);
    const accordion = side.querySelector("mat-accordion");
    expect(accordion?.querySelectorAll("mat-expansion-panel").length).toBe(2);
    // No sheet around the accordion, and none in the side panel at all.
    expect(accordion?.closest("mat-card")).toBeNull();
    expect(side.querySelector("mat-card")).toBeNull();
    // The heading is the heading of a sheet, above the accordion.
    const heading = side.querySelector("h2") as HTMLElement;
    expect(heading.closest("aqua-section-sheet")).toBe(
      accordion?.closest("aqua-section-sheet"),
    );
    expect(
      heading.compareDocumentPosition(accordion as Element) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("moves the focus to the search field when the search is cleared with its button", async () => {
    const el = await renderPage(
      buildPlainBundle([
        { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
      ]),
    );
    const search = el.querySelector<HTMLInputElement>(
      'input[aria-label="Search messages and tool calls"]',
    ) as HTMLInputElement;
    const findClear = () =>
      el.querySelector<HTMLButtonElement>('button[aria-label="Clear search"]');
    search.value = "hello";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() => expect(findClear()).not.toBeNull());
    findClear()?.focus();
    expect(document.activeElement).toBe(findClear());
    findClear()?.click();
    await vi.waitFor(() => expect(findClear()).toBeNull());
    expect(search.value).toBe("");
    expect(document.activeElement).toBe(search);
  });

  it("keeps the model's reasoning closed after a search during which it was clicked", async () => {
    const el = await renderPage(
      buildPlainBundle([
        {
          turn_index: 0,
          events: [
            buildEvent("agent", [
              { text: "The policy applies here.", thought: true },
              { text: "Filed." },
            ]),
          ],
        },
      ]),
    );
    const search = el.querySelector<HTMLInputElement>(
      'input[aria-label="Search messages and tool calls"]',
    ) as HTMLInputElement;
    search.value = "policy";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() =>
      expect(findFold(el, "Reasoning").getAttribute("aria-expanded")).toBe(
        "true",
      ),
    );
    // The search holds the reasoning open: a click changes nothing.
    findFold(el, "Reasoning").click();
    await new Promise((resolve) => setTimeout(resolve));
    expect(findFold(el, "Reasoning").getAttribute("aria-expanded")).toBe(
      "true",
    );
    expect(el.textContent).toContain("The policy applies here.");

    search.value = "";
    search.dispatchEvent(new Event("input"));
    await vi.waitFor(() =>
      expect(findFold(el, "Reasoning").getAttribute("aria-expanded")).toBe(
        "false",
      ),
    );
    expect(el.textContent).not.toContain("The policy applies here.");

    // Without a search the click opens the reasoning.
    findFold(el, "Reasoning").click();
    await vi.waitFor(() =>
      expect(el.textContent).toContain("The policy applies here."),
    );
  });

  it("shows the notice and the side panel alone for a trajectory whose archived copy has expired", async () => {
    const el = await renderPage(
      buildBundle({
        step_count: 3,
        steps_returned: 0,
        findings: [SLASH_FINDING],
      }),
    );
    expect(el.querySelector(".aqua-notice-title")?.textContent?.trim()).toBe(
      "This trajectory is not stored",
    );
    expect(el.querySelector(".aqua-notice-body")?.textContent?.trim()).toBe(
      "The stored copy has expired: 3 turns were recorded and none is " +
        "still stored.",
    );
    expect(el.querySelector("aqua-page-frame .subtitle")).toBeNull();
    expect(
      [...el.querySelectorAll("h2")].map((h) => h.textContent?.trim()),
    ).toEqual(["Findings"]);
    expect(el.querySelector(".side a.finding-link")?.textContent?.trim()).toBe(
      "Insight: Quotes an allowance the policy does not state",
    );
    expect(el.querySelector(".main")).toBeNull();
    expect(el.querySelector("aqua-trajectory-transcript")).toBeNull();
    expect(el.textContent).not.toContain("No turn was recorded.");
    expect(el.querySelector(".layout-columns")).toBeNull();
  });

  it("draws one page of the turns that match a search, and starts the page of another trajectory without the search and the chip", async () => {
    const turns = Array.from({ length: 130 }, (_, index) => ({
      turn_index: index,
      events: [buildEvent("user", [{ text: `needle ${index}` }])],
    }));
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(TrajectoryTranscriptComponent);
    fixture.componentRef.setInput("trajectoryId", "case-1");
    fixture.componentRef.setInput(
      "transcript",
      buildTranscript(buildPlainBundle(turns)),
    );
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const component = fixture.componentInstance;

    component.query.set("needle");
    component.errorsOnly.set(false);
    fixture.detectChanges();
    expect(component.matchCount()).toBe(130);
    expect(el.querySelectorAll("mat-expansion-panel").length).toBe(
      TURN_PAGE_SIZE,
    );
    expect(
      el.querySelector(".more")?.textContent?.replace(/\s+/g, " ").trim(),
    ).toBe("Show the 30 other turns");
    component.showAllTurns();
    fixture.detectChanges();
    expect(el.querySelectorAll("mat-expansion-panel").length).toBe(130);

    // Another trajectory in the same component: no filter is left on.
    component.errorsOnly.set(true);
    fixture.componentRef.setInput("trajectoryId", "case-2");
    fixture.componentRef.setInput(
      "transcript",
      buildTranscript(buildPlainBundle(turns.slice(0, 2))),
    );
    fixture.detectChanges();
    expect(component.query()).toBe("");
    expect(component.errorsOnly()).toBe(false);
    expect(component.filterActive()).toBe(false);
    expect(el.querySelectorAll("mat-expansion-panel").length).toBe(2);
  });

  it("keeps the search text and the chip when the same trajectory is read again", () => {
    const turns = [
      {
        turn_index: 0,
        events: [buildEvent("user", [{ text: "needle in the first turn" }])],
      },
      { turn_index: 1, events: [buildEvent("user", [{ text: "hay" }])] },
    ];
    TestBed.configureTestingModule({ providers: [provideAquaIcons()] });
    const fixture = TestBed.createComponent(TrajectoryTranscriptComponent);
    fixture.componentRef.setInput("trajectoryId", "case-1");
    fixture.componentRef.setInput(
      "transcript",
      buildTranscript(buildPlainBundle(turns)),
    );
    fixture.detectChanges();
    const component = fixture.componentInstance;
    component.query.set("needle");
    component.errorsOnly.set(true);
    fixture.detectChanges();

    // A refresh builds a new transcript object for the same trajectory.
    fixture.componentRef.setInput(
      "transcript",
      buildTranscript(buildPlainBundle(turns)),
    );
    fixture.detectChanges();
    expect(component.query()).toBe("needle");
    expect(component.errorsOnly()).toBe(true);
    expect(component.filterActive()).toBe(true);
  });

  it("keeps the trajectory on the page and shows the failure when a refresh fails", async () => {
    const getTrajectoryBundle = vi
      .fn()
      .mockRejectedValue(new HttpError("Bad gateway", 502));
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: { getTrajectoryBundle } },
      ],
    });
    const bundle = buildPlainBundle([
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ]);
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    cache.setData(
      [...buildAgentScope(undefined), "trajectory", "inv-9", "case-1"],
      { trajectory_bundle: bundle },
    );
    const fixture = TestBed.createComponent(TrajectoryPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-9");
    fixture.componentRef.setInput("trajectoryId", "case-1");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("aqua-trajectory-transcript")).not.toBeNull();

    await fixture.componentInstance.queryRef.refresh();
    fixture.detectChanges();
    // The block the page frame reads to announce a refresh that failed.
    const failure = el.querySelector(
      'aqua-page-frame aqua-error-state [data-kind="error"] .summary',
    );
    expect(failure?.textContent).toContain("Couldn't load the trajectory");
    const kept = el.querySelector("aqua-trajectory-transcript");
    expect(kept).not.toBeNull();
    expect(
      (failure as Element).compareDocumentPosition(kept as Element) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("says 'not found' for a stored trajectory that the server answers with a 404", async () => {
    const getTrajectoryBundle = vi
      .fn()
      .mockRejectedValue(
        new HttpError(
          "No trajectory with ID case-1 exists in this investigation.",
          404,
        ),
      );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        { provide: AquaHttpService, useValue: { getTrajectoryBundle } },
      ],
    });
    const bundle = buildPlainBundle([
      { turn_index: 0, events: [buildEvent("user", [{ text: "Hello." }])] },
    ]);
    const cache = TestBed.inject(QueryCache);
    cache.clearForTest();
    cache.setData(
      [...buildAgentScope(undefined), "trajectory", "inv-9", "case-1"],
      { trajectory_bundle: bundle },
    );
    const fixture = TestBed.createComponent(TrajectoryPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-9");
    fixture.componentRef.setInput("trajectoryId", "case-1");
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector("aqua-trajectory-transcript")).not.toBeNull();

    await fixture.componentInstance.queryRef.refresh();
    fixture.detectChanges();
    expect(fixture.componentInstance.queryRef.data()).toBeDefined();
    expect(el.textContent).toContain("Trajectory not found");
    expect(el.querySelector("aqua-trajectory-transcript")).toBeNull();
    expect(el.querySelector("aqua-error-state")).toBeNull();
  });

  it("renders quiet empty state when trajectory bundle is not found", async () => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideAquaIcons(),
        {
          provide: AquaHttpService,
          useValue: {
            getTrajectoryBundle: vi
              .fn()
              .mockRejectedValue(
                new HttpError("Trajectory 'missing-1' not found.", 404),
              ),
          },
        },
      ],
    });
    TestBed.inject(QueryCache).clearForTest();

    const fixture = TestBed.createComponent(TrajectoryPageComponent);
    fixture.componentRef.setInput("investigationId", "inv-9");
    fixture.componentRef.setInput("trajectoryId", "missing-1");
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(el.textContent).toContain("Trajectory not found");
      expect(el.textContent).toContain(
        "No trajectory with ID missing-1 exists in this investigation.",
      );
    });
    expect(el.querySelector('[role="alert"]')).toBeNull();
  });
});
