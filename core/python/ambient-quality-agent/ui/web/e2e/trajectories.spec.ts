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

import { type APIRequestContext, expect, test } from "@playwright/test";
import { trackPageErrors } from "./helpers/mock-stack";

interface InsightsListPayload {
  insights: Array<{ insight_id: string }>;
}

interface InsightDetailPayload {
  occurrences: Array<{
    investigation_id: string;
    trajectory_ids?: string[];
    evidence_trajectory_ids?: string[];
  }>;
}

interface InvestigationsListPayload {
  investigations: Array<{ investigation_id: string; status: string }>;
}

interface SampledTrajectoriesPayload {
  investigation_trajectories: Array<{ trajectory_id: string; outcome: string }>;
  total?: number | null;
}

interface TrajectoryPayload {
  trajectory_bundle: { steps: unknown[]; findings?: unknown[] | null };
}

const ATIF_TRAJECTORY_ID = "run-42";
// Deterministic trajectory ID containing "/" whose mock hash produces an
// archived, non-expired trajectory with tool calls.
const ENCODED_TRAJECTORY_ID = "sessions/team-a/turn-2";

/**
 * Locates the insight that references the ATIF fixture trajectory `run-42`,
 * and the investigation of the occurrence that lists it.
 */
async function findRun42Occurrence(
  request: APIRequestContext,
): Promise<{ insightId: string; investigationId: string }> {
  const insightsRes = await request.get("/api/insights?pageSize=30");
  expect(insightsRes.ok()).toBeTruthy();
  const { insights } = (await insightsRes.json()) as InsightsListPayload;

  let insightId = "";
  let investigationId = "";
  for (const insight of insights) {
    const detailRes = await request.get(
      `/api/insights/${encodeURIComponent(insight.insight_id)}`,
    );
    const detail = (await detailRes.json()) as InsightDetailPayload;
    const occurrence = (detail.occurrences ?? []).find((occ) =>
      [
        ...(occ.trajectory_ids ?? []),
        ...(occ.evidence_trajectory_ids ?? []),
      ].includes(ATIF_TRAJECTORY_ID),
    );
    if (occurrence) {
      insightId = insight.insight_id;
      investigationId = occurrence.investigation_id;
      break;
    }
  }
  expect(insightId).toBeTruthy();
  expect(investigationId).toBeTruthy();
  return { insightId, investigationId };
}

interface BundlePart {
  text?: string;
  function_call?: { name?: string; args?: unknown };
  function_response?: { name?: string; response?: unknown };
}

interface BundleTurn {
  events?: Array<{ author?: string; content?: { parts?: BundlePart[] } }>;
}

interface LongBundle {
  steps: BundleTurn[];
  findings?: Array<{
    expected_behavior?: string | null;
    actual_behavior?: string | null;
  }> | null;
}

/** The parts of a turn, in order. */
function listParts(turn: BundleTurn): BundlePart[] {
  return (turn.events ?? []).flatMap((event) => event.content?.parts ?? []);
}

/** The least and most turns of a long trajectory: more than a short one,
 *  which opens whole, and one page of turns at most. */
const LONG_TURNS_MIN = 30;
const LONG_TURNS_MAX = 100;

/** The trajectories tried for the preferred shape before the first one
 *  that fits is taken. */
const PREFERRED_SEARCH_LIMIT = 200;

/**
 * Finds an example trajectory of an insight by its shape: 30 to 100
 * turns, more than one agent, and a tool call. Every example of every
 * occurrence of every insight is tried until one fits. Among the first
 * trajectories tried, one whose finding names a tool that several turns
 * call is preferred: it shows that such a name opens no turn.
 */
async function findLongTrajectory(
  request: APIRequestContext,
): Promise<{ url: string; bundle: LongBundle }> {
  const insightsRes = await request.get("/api/insights?pageSize=50");
  expect(insightsRes.ok()).toBeTruthy();
  const { insights } = (await insightsRes.json()) as InsightsListPayload;
  let tried = 0;
  let fallback: { url: string; bundle: LongBundle } | null = null;
  for (const insight of insights) {
    const detailRes = await request.get(
      `/api/insights/${encodeURIComponent(insight.insight_id)}`,
    );
    if (!detailRes.ok()) continue;
    const detail = (await detailRes.json()) as {
      occurrences?: Array<{
        investigation_id: string;
        examples?: Array<{
          trajectory_id?: string;
          finding?: { trajectory_id?: string };
        }>;
      }>;
    };
    const seen = new Set<string>();
    for (const occurrence of detail.occurrences ?? []) {
      for (const example of occurrence.examples ?? []) {
        const id = example.trajectory_id ?? example.finding?.trajectory_id;
        const path = `/investigations/${encodeURIComponent(occurrence.investigation_id)}/trajectories/${encodeURIComponent(id ?? "")}`;
        if (!id || seen.has(path)) continue;
        if (fallback && tried >= PREFERRED_SEARCH_LIMIT) return fallback;
        seen.add(path);
        tried += 1;
        const res = await request.get(`/api${path}`);
        if (!res.ok()) continue;
        const bundle = (
          (await res.json()) as { trajectory_bundle?: LongBundle }
        ).trajectory_bundle;
        if (!bundle || !Array.isArray(bundle.steps)) continue;
        const agents = new Set(
          bundle.steps.flatMap((turn) =>
            (turn.events ?? [])
              .map((event) => event.author)
              .filter((author) => author && author !== "user"),
          ),
        );
        const hasCall = bundle.steps.some((turn) =>
          listParts(turn).some((part) => part.function_call),
        );
        if (
          bundle.steps.length >= LONG_TURNS_MIN &&
          bundle.steps.length <= LONG_TURNS_MAX &&
          agents.size > 1 &&
          hasCall
        ) {
          const fit = {
            url: `${path}?insight=${encodeURIComponent(insight.insight_id)}`,
            bundle,
          };
          if (listNamedTurns(bundle).length > 1) return fit;
          fallback ??= fit;
        }
      }
    }
  }
  if (fallback) return fallback;
  throw new Error(
    `The data set has no example trajectory of ${LONG_TURNS_MIN} to ${LONG_TURNS_MAX} turns with several agents and a tool call (${tried} trajectories of ${insights.length} insights tried).`,
  );
}

/** The turns that call a tool whose name a finding of the bundle states
 *  as a whole word. */
function listNamedTurns(bundle: LongBundle): number[] {
  const texts = (bundle.findings ?? []).flatMap((finding) => [
    finding.expected_behavior ?? "",
    finding.actual_behavior ?? "",
  ]);
  const isNamed = (name: string) => {
    const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    const pattern = new RegExp(`(^|[^\\w])${escaped}([^\\w]|$)`);
    return texts.some((text) => pattern.test(text));
  };
  return bundle.steps.flatMap((turn, index) =>
    listParts(turn).some((part) => {
      const name = part.function_call?.name ?? part.function_response?.name;
      return name ? isNamed(name) : false;
    })
      ? [index]
      : [],
  );
}

/**
 * Computes the turns a long trajectory opens at load, from its bundle:
 * the turns with a failed call (a response that is an object with an `error`
 * key), the last turn, and the turn that calls a tool a finding names, when
 * exactly one turn calls such a tool.
 */
function listExpectedOpenTurns(bundle: LongBundle): number[] {
  const open = new Set<number>([bundle.steps.length - 1]);
  bundle.steps.forEach((turn, index) => {
    const failed = listParts(turn).some((part) => {
      const response = part.function_response?.response;
      return (
        typeof response === "object" && response !== null && "error" in response
      );
    });
    if (failed) open.add(index);
  });
  const named = listNamedTurns(bundle);
  if (named.length === 1) open.add(named[0] as number);
  return [...open].sort((a, b) => a - b);
}

/**
 * Picks a word that stands in an argument or a response of a tool call of the
 * bundle and in no message and no tool name, with the turns that hold it.
 * A search that finds it reads what the calls say.
 */
function pickCallOnlyWord(bundle: LongBundle): {
  text: string;
  turns: number[];
} {
  const turnTexts = bundle.steps.map((turn) => {
    const parts = listParts(turn);
    return {
      plain: parts
        .flatMap((part) => [
          part.text ?? "",
          part.function_call?.name ?? "",
          part.function_response?.name ?? "",
        ])
        .join("\n")
        .toLowerCase(),
      calls: parts
        .flatMap((part) => [
          part.function_call ? JSON.stringify(part.function_call.args) : "",
          part.function_response
            ? JSON.stringify(part.function_response.response)
            : "",
        ])
        .join("\n")
        .toLowerCase(),
    };
  });
  const plain = turnTexts.map((turn) => turn.plain).join("\n");
  for (const turn of turnTexts) {
    for (const candidate of turn.calls.match(/[a-z_]{6,}/g) ?? []) {
      if (plain.includes(candidate)) continue;
      return {
        text: candidate,
        turns: turnTexts.flatMap((other, index) =>
          other.calls.includes(candidate) ? [index] : [],
        ),
      };
    }
  }
  throw new Error(
    "No argument or result of a tool call of the trajectory holds a word that its messages and tool names do not hold.",
  );
}

test.describe("Trajectory views (ATIF + encoded trajectory IDs)", () => {
  test("The insight page links to trajectory run-42", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);
    const { insightId } = await findRun42Occurrence(request);

    // Open the insight and follow the `run-42` link of its evidence. The
    // stream shows five trajectories first, and the rest is behind "Show all";
    // trajectories without finding text stand in a closed panel below.
    await page.goto(`/insights/${insightId}`);
    const main = page.getByRole("main");
    const evidence = main
      .locator("aqua-section-sheet")
      .filter({ has: page.getByRole("heading", { name: "Evidence" }) });
    await expect(
      evidence.locator("li.evidence-item, .evidence-bare").first(),
    ).toBeVisible();
    const showAll = evidence.getByRole("button", { name: /^Show all \d+$/ });
    if ((await showAll.count()) > 0) await showAll.click();
    const showBare = evidence.getByRole("button", {
      name: "Show the trajectories without finding text",
    });
    if ((await showBare.count()) > 0) await showBare.click();
    const barePanelHeader = main.locator(
      ".bare-panel mat-expansion-panel-header",
    );
    if ((await barePanelHeader.count()) > 0) await barePanelHeader.click();
    const run42Link = main
      .getByRole("link", { name: ATIF_TRAJECTORY_ID, exact: true })
      .first();
    await expect(run42Link).toBeVisible();
    await run42Link.click();

    // The link carries the insight, so the trajectory can show its finding.
    await expect(page).toHaveURL(
      new RegExp(
        `/investigations/[^/]+/trajectories/${ATIF_TRAJECTORY_ID}\\?(.*&)?insight=${insightId}$`,
      ),
    );

    errors.assertClean();
  });

  test("An evidence row of an insight opens the trajectory with the finding of that insight first, and a way back", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    // Any open insight: its page lists the trajectories that show it.
    const insightsRes = await request.get(
      "/api/insights?status=RECURRING&pageSize=1",
    );
    expect(insightsRes.ok()).toBeTruthy();
    const { insights } = (await insightsRes.json()) as InsightsListPayload;
    const insightId = insights[0]?.insight_id ?? "";
    expect(insightId).toBeTruthy();

    await page.goto(`/insights/${insightId}`);
    const main = page.getByRole("main");
    const evidence = main.getByRole("region", { name: "Evidence" });
    await expect(evidence).toBeVisible();

    // A group header names its investigation by its UTC day and short id, the
    // name the list of investigations and the page of the investigation print,
    // after the word its icon stands for, which a screen reader reads.
    await expect(
      evidence
        .locator(".evidence-group-head")
        .first()
        .locator('a[href^="/investigations/"]:not([href*="/trajectories/"])'),
    ).toHaveText(
      /^\s*Investigation\s+[A-Z][a-z]{2} \d{1,2} · [0-9a-z-]{1,8}\s*$/,
    );

    // The link of an item carries the insight to the trajectory.
    const bundleResponse = page.waitForResponse(
      (res) =>
        /\/api\/investigations\/[^/]+\/trajectories\//.test(res.url()) &&
        res.ok(),
    );
    await evidence.locator("li.evidence-item a.evidence-conv").first().click();
    await expect(page).toHaveURL(
      new RegExp(
        `/investigations/[^/]+/trajectories/[^?]+\\?(.*&)?insight=${insightId}$`,
      ),
    );
    const { trajectory_bundle: bundle } = (await (
      await bundleResponse
    ).json()) as TrajectoryPayload;
    // The trajectory is evidence of the insight: it holds a finding of it.
    const findings = (bundle.findings ?? []) as Array<{ insight_id?: string }>;
    expect(findings.some((f) => f.insight_id === insightId)).toBe(true);

    // The finding of the insight stands first, whatever the others are.
    await expect(
      main.getByRole("heading", { name: "Findings", level: 2, exact: true }),
    ).toBeVisible();
    const insightLinks = main.getByRole("link", { name: /^Insight: / });
    await expect(insightLinks.first()).toBeVisible();
    await expect(insightLinks.first()).toHaveAttribute(
      "href",
      new RegExp(`/insights/${insightId}(\\?|$)`),
    );

    // The heading counts every finding of the trajectory, and a panel of
    // several findings names the investigation that found it.
    await expect(
      main.getByRole("heading", { name: "Findings", level: 2, exact: true }),
    ).toBeVisible();
    await expect(main.locator(".side-findings .heading-count")).toHaveText(
      String(findings.length),
    );
    if (findings.length > 1) {
      // Findings with the same label and investigation are described by
      // the text in which they differ, on one line: what was expected, or
      // what happened when the expectation is the same too. Any other
      // finding is described by its investigation.
      type Twin = {
        insight_label?: string;
        investigation_id?: string;
        expected_behavior?: string | null;
        actual_behavior?: string | null;
      };
      const all = findings as Twin[];
      const read = (text?: string | null) => text?.trim() ?? "";
      const texts = all.map((finding) => {
        const group = all.filter(
          (other) =>
            other !== finding &&
            other.insight_label === finding.insight_label &&
            other.investigation_id === finding.investigation_id,
        );
        if (group.length === 0) return "";
        const expected = read(finding.expected_behavior);
        const actual = read(finding.actual_behavior);
        const twins = group.filter(
          (other) => read(other.expected_behavior) === expected,
        );
        return twins.length > 0 &&
          actual !== "" &&
          twins.every((other) => read(other.actual_behavior) !== actual)
          ? actual
          : expected;
      });
      const description = main
        .locator(".side-findings mat-panel-description")
        .first();
      const shown = read(await description.textContent()).replace(/\s+/g, " ");
      const byText = texts
        .filter((text) => text !== "")
        .map((text) => text.replace(/\s+/g, " "));
      if (byText.includes(shown)) {
        expect(
          await description.locator(".finding-expectation").evaluate((el) => {
            const style = getComputedStyle(el);
            return [style.whiteSpace, style.textOverflow];
          }),
        ).toEqual(["nowrap", "ellipsis"]);
      } else {
        // Not every finding has a twin: this one names its investigation.
        expect(texts).toContain("");
        expect(shown).toMatch(/[A-Z][a-z]{2} \d{1,2} · [0-9a-z-]{1,8}/);
      }
    }

    // The trajectory was opened from an insight: the rail marks Insights.
    await expect(
      page
        .getByRole("navigation", { name: "Primary navigation" })
        .locator('a[aria-current="page"]'),
    ).toHaveText(/Insights/);

    // Beside the transcript from 1200px; under it the page reads Findings,
    // Transcript, How it was picked.
    const readBlocks = () =>
      main.locator(".layout").evaluate((layout) =>
        [...layout.children].map((block) => {
          const box = block.getBoundingClientRect();
          return {
            name: block.className.replace("side ", ""),
            top: Math.round(box.top),
            left: Math.round(box.left),
          };
        }),
      );
    const wide = await readBlocks();
    expect(wide.map((block) => block.name).slice(0, 2)).toEqual([
      "side-findings",
      "main",
    ]);
    expect(wide[0]?.left).toBeGreaterThan(wide[1]?.left ?? 0);
    await page.setViewportSize({ width: 390, height: 844 });
    const narrow = await readBlocks();
    expect(narrow.map((block) => block.name)).toEqual(
      wide.map((block) => block.name),
    );
    for (let index = 1; index < narrow.length; index++) {
      expect(narrow[index]?.top).toBeGreaterThan(narrow[index - 1]?.top ?? 0);
      expect(narrow[index]?.left).toBe(narrow[0]?.left);
    }
    await page.setViewportSize({ width: 1440, height: 900 });

    // The way back leads to the insight, not to the investigation.
    await main.getByRole("link", { name: "Insight", exact: true }).click();
    await expect(page).toHaveURL(new RegExp(`/insights/${insightId}(\\?|$)`));
    await expect(evidence).toBeVisible();

    errors.assertClean();
  });

  test("ATIF trajectory run-42 renders step view, expandable subagent/reasoning, attachment (HTTP 200), and Raw JSON", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);
    const requestedUrls: string[] = [];
    const attachmentStatuses: number[] = [];

    page.on("request", (req) => requestedUrls.push(req.url()));
    page.on("response", (res) => {
      if (res.url().includes("/attachments/")) {
        attachmentStatuses.push(res.status());
      }
    });

    // Open the trajectory of the occurrence that references `run-42`.
    const { investigationId } = await findRun42Occurrence(request);
    await page.goto(
      `/investigations/${encodeURIComponent(investigationId)}/trajectories/${ATIF_TRAJECTORY_ID}`,
    );
    const main = page.getByRole("main");

    // Trajectory header, trajectory view toggle, and the banner of the review parts that were not run render.
    await expect(
      main.getByRole("heading", {
        name: new RegExp(`Trajectory\\s+${ATIF_TRAJECTORY_ID}`),
        level: 1,
      }),
    ).toBeVisible();
    await expect(
      main.getByRole("heading", { name: "Trajectory", level: 2 }),
    ).toBeVisible();
    // The side panel stands beside the step viewer, as on every trajectory.
    await expect(
      main.getByRole("heading", { name: "Findings", level: 2, exact: true }),
    ).toBeVisible();

    const docViewTabs = main.getByRole("radiogroup", {
      name: "Trajectory view",
    });
    await expect(
      docViewTabs.getByRole("radio", { name: "Steps", exact: true }),
    ).toHaveAttribute("aria-checked", "true");

    const checksBanner = main.getByRole("region", {
      name: "Parts of the review were not run on this trajectory",
    });
    await expect(checksBanner).toBeVisible();
    await expect(checksBanner).toContainText("Unlisted-tool check");
    await expect(checksBanner).toContainText(
      "Not run on some steps or sub-agents",
    );

    // Step cards, markers, context boundary, and copied context render.
    const stepCards = main.getByRole("article");
    await expect(stepCards.first()).toBeVisible();
    expect(await stepCards.count()).toBeGreaterThanOrEqual(8);

    for (const expectedMarker of [
      "Message, part 3: could not be read (404)",
      "Response: not recorded",
      "Response, part 2: outside the folder AQuA may read",
      "Sub-agent: could not be read (404)",
      "Messages of the steps: of a type AQuA does not store",
    ]) {
      await expect(main.getByText(expectedMarker).first()).toBeVisible();
    }
    await expect(
      main.getByText("Context boundary: the agent's context starts again here"),
    ).toBeVisible();
    await expect(main.getByText("Copied context").first()).toBeVisible();

    // Tool calls, expandable reasoning, and subagent disclosure toggle cleanly.
    await expect(main.getByText("read_file").first()).toBeVisible();
    await expect(main.getByText("delegate").first()).toBeVisible();

    const reasoningToggle = main
      .getByText("Reasoning", { exact: true })
      .first();
    await reasoningToggle.click();
    await expect(
      main.getByText(/The button color comes from a\.css/),
    ).toBeVisible();

    const subagentText = main.getByText("You review stylesheets.");
    await expect(subagentText).toBeVisible();
    const subagentToggle = main.getByText("2 steps", { exact: true });
    await subagentToggle.click();
    await expect(subagentText).toBeHidden();
    await subagentToggle.click();
    await expect(subagentText).toBeVisible();

    // Stored attachment image loads via the attachment route with HTTP 200 and
    // opens in a lightbox dialog.
    const storedImage = main
      .getByRole("img", { name: /Image from the trajectory/i })
      .first();
    await storedImage.scrollIntoViewIfNeeded();
    await expect(storedImage).toBeVisible();
    const imgSrc = await storedImage.getAttribute("src");
    expect(imgSrc).toContain("/attachments/");
    await expect
      .poll(() =>
        storedImage.evaluate(
          (img: HTMLImageElement) => img.complete && img.naturalWidth > 0,
        ),
      )
      .toBe(true);
    expect(attachmentStatuses).toContain(200);

    await main
      .getByRole("button", { name: /Preview image from the trajectory/i })
      .first()
      .click();
    const lightbox = page.getByRole("dialog");
    await expect(lightbox).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(lightbox).toBeHidden();

    // External HTTPS image is rendered as a link and never fetched automatically.
    const externalLink = main.getByRole("link", {
      name: /https:\/\/example\.com\/checkout-mockup\.png/i,
    });
    await expect(externalLink).toBeVisible();
    expect(
      requestedUrls.filter((url) => url.includes("example.com")),
    ).toHaveLength(0);

    // Raw JSON toggle displays the ATIF JSON payload.
    await docViewTabs
      .getByRole("radio", { name: "Raw JSON", exact: true })
      .click();
    await expect(
      main.getByText('"schema_version": "ATIF-v1.8"').first(),
    ).toBeVisible();

    await docViewTabs
      .getByRole("radio", { name: "Steps", exact: true })
      .click();
    await expect(stepCards.first()).toBeVisible();

    errors.assertClean();
  });

  test("Encoded trajectory ID renders one folding transcript and the side panel", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    const invRes = await request.get("/api/investigations");
    expect(invRes.ok()).toBeTruthy();
    const { investigations } =
      (await invRes.json()) as InvestigationsListPayload;
    const targetInv = [...investigations]
      .reverse()
      .find((r) => r.status === "done");
    expect(targetInv).toBeTruthy();

    const encodedId = encodeURIComponent(ENCODED_TRAJECTORY_ID);
    const bundleResponse = page.waitForResponse(
      (res) =>
        res
          .url()
          .includes(
            `/api/investigations/${targetInv?.investigation_id}/trajectories/${encodedId}`,
          ) && res.ok(),
    );

    await page.goto(
      `/investigations/${targetInv?.investigation_id}/trajectories/${encodedId}`,
    );
    const { trajectory_bundle: bundle } = (await (
      await bundleResponse
    ).json()) as TrajectoryPayload;

    const main = page.getByRole("main");
    await expect(page).toHaveTitle("Trajectory · AQuA");
    await expect(
      main.getByRole("heading", {
        name: "Trajectory …/turn-2",
        level: 1,
      }),
    ).toBeVisible();
    await expect(
      main.getByRole("button", { name: "Copy ID", exact: true }),
    ).toBeVisible();

    // The side panel: the findings the API returned, then the sampling facts.
    await expect(
      main.getByRole("heading", {
        name: "Findings",
        level: 2,
        exact: true,
      }),
    ).toBeVisible();
    await expect(
      main.getByRole("heading", { name: "How it was picked", level: 2 }),
    ).toBeVisible();
    await expect(main.getByRole("heading", { level: 2 })).toHaveCount(2);

    // The transcript: one panel per turn, and a tool call with its response.
    const transcript = main.locator("aqua-trajectory-transcript");
    await expect(transcript.locator("mat-expansion-panel")).toHaveCount(
      bundle.steps.length,
    );
    await expect(
      transcript.getByRole("button", { name: /^Turn 1\b/ }),
    ).toBeVisible();
    await expect(
      transcript
        .getByText(/lookup_travel_policy|get_employee|file_expense/)
        .first(),
    ).toBeVisible();

    // Search lists the turns that hold the word, and counts the matches.
    const search = transcript.getByRole("textbox", {
      name: "Search messages and tool calls",
    });
    await search.fill("zzz-no-such-word");
    await expect(transcript.getByRole("status")).toHaveText(
      /^\s*0 matches\s*$/,
    );
    await expect(transcript.locator("mat-expansion-panel")).toHaveCount(0);
    // A search without a match: the centered part and its way out.
    await transcript
      .getByRole("button", { name: "Clear search" })
      .last()
      .click();
    await expect(search).toHaveValue("");
    await expect(transcript.locator("mat-expansion-panel")).toHaveCount(
      bundle.steps.length,
    );

    // The blocks of the earlier viewer are gone.
    await expect(main.getByText("Timeline replay")).toHaveCount(0);
    await expect(main.getByText("Step ledger")).toHaveCount(0);
    await expect(
      page.getByRole("tablist", { name: "Trajectory detail tabs" }),
    ).toHaveCount(0);

    errors.assertClean();
  });

  test("A long trajectory opens only the turns its content calls for, finds a word that only a tool call holds, and folds on a phone", async ({
    page,
    request,
  }) => {
    test.setTimeout(180_000);
    const errors = trackPageErrors(page);

    // The trajectory is found by its shape, and what the page must show
    // is computed from its bundle: no text or id of the data set is named.
    const found = await findLongTrajectory(request);
    const { bundle } = found;
    const turns = bundle.steps;
    const expectedOpen = listExpectedOpenTurns(bundle);

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(found.url);
    const transcript = page
      .getByRole("main")
      .locator("aqua-trajectory-transcript");
    const panels = transcript.locator("mat-expansion-panel.turn-panel");
    await expect(panels).toHaveCount(turns.length);
    // Open at load: the turns with a failed call, the last turn, and the
    // turn that calls a tool a finding names when exactly one turn does.
    const opened = await panels.evaluateAll((all) =>
      all.flatMap((panel, index) =>
        panel.classList.contains("mat-expanded") ? [index] : [],
      ),
    );
    expect(opened).toEqual(expectedOpen);
    // Folding does its work: most turns of a long trajectory are closed.
    expect(opened.length).toBeLessThan(turns.length);

    // The search reads what the calls say: a word that stands in an
    // argument or a response of a call and in no message and no tool name.
    const word = pickCallOnlyWord(bundle);
    const search = transcript.getByRole("textbox", {
      name: "Search messages and tool calls",
    });
    await search.fill(word.text);
    await expect(transcript.getByRole("status")).toHaveText(
      /^\s*(?:1 match|(?:[2-9]|[1-9]\d+) matches)\s*$/,
    );
    const listed = await panels
      .locator(".turn-number")
      .evaluateAll((all) =>
        all.map((el) => Number((el.textContent ?? "").replace(/\D+/g, ""))),
      );
    expect(listed).toEqual(word.turns.map((index) => index + 1));
    await search.fill("");
    await expect(panels).toHaveCount(turns.length);

    // On a phone the duration of a closed turn closes its first line,
    // beside "Turn n", and a "Show" that wraps under its summary starts
    // flush with the text above it.
    await page.setViewportSize({ width: 390, height: 844 });
    const header = transcript
      .locator(".turn-panel:not(.mat-expanded) .turn-header-agents")
      .first();
    await expect(header).toBeVisible();
    const lines = await header.evaluate((el) => {
      const top = (selector: string) =>
        Math.round(
          (el.querySelector(selector) as HTMLElement).getBoundingClientRect()
            .top,
        );
      return {
        number: top(".turn-number"),
        duration: top(".turn-duration"),
        meta: top(".turn-meta"),
      };
    });
    expect(Math.abs(lines.duration - lines.number)).toBeLessThanOrEqual(4);
    expect(lines.meta).toBeGreaterThan(lines.number + 8);

    // A folded part of an open turn: turns are opened until one shows.
    const foldLines = transcript.locator(".fold-line");
    const closedHeaders = transcript.locator(
      ".turn-panel:not(.mat-expanded) .turn-header",
    );
    while ((await foldLines.count()) === 0) {
      expect(
        await closedHeaders.count(),
        "a turn of the long trajectory has a folded part",
      ).toBeGreaterThan(0);
      await closedHeaders.first().click();
      await expect(
        transcript.locator(".turn-panel.mat-expanded .row").first(),
      ).toBeVisible();
    }
    const folds = await foldLines.evaluateAll((all) =>
      all.map((line) => {
        const summary = (
          line.querySelector(".fold-summary") as HTMLElement
        ).getBoundingClientRect();
        const button = line.querySelector("button") as HTMLElement;
        const box = button.getBoundingClientRect();
        return {
          wrapped: box.top >= summary.bottom - 1,
          offset: Math.round(
            (
              button.querySelector(".mdc-button__label") ?? button
            ).getBoundingClientRect().left - summary.left,
          ),
        };
      }),
    );
    expect(folds.length).toBeGreaterThan(0);
    for (const fold of folds.filter((entry) => entry.wrapped)) {
      expect(Math.abs(fold.offset)).toBeLessThanOrEqual(1);
    }

    errors.assertClean();
  });

  test("The page of an investigation lists its sampled trajectories, filters them by outcome and opens one", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    // An investigation that has trajectories of more than one outcome.
    const invRes = await request.get("/api/investigations?status=done");
    expect(invRes.ok()).toBeTruthy();
    const { investigations } =
      (await invRes.json()) as InvestigationsListPayload;
    let investigationId = "";
    let rows: SampledTrajectoriesPayload["investigation_trajectories"] = [];
    let total = 0;
    for (const item of investigations) {
      const listRes = await request.get(
        `/api/trajectories?investigationId=${encodeURIComponent(item.investigation_id)}`,
      );
      const list = (await listRes.json()) as SampledTrajectoriesPayload;
      const outcomes = new Set(
        list.investigation_trajectories.map((row) => row.outcome),
      );
      if (outcomes.has("in_an_insight") && outcomes.has("no_insight")) {
        investigationId = item.investigation_id;
        rows = list.investigation_trajectories;
        total = list.total ?? rows.length;
        break;
      }
    }
    expect(investigationId).toBeTruthy();
    const inInsight = rows.filter((row) => row.outcome === "in_an_insight");

    // The count of sampled trajectories in the pipeline opens the panel.
    await page.goto(`/investigations/${encodeURIComponent(investigationId)}`);
    const panel = page.locator("#trajectories");
    await expect(panel).toBeVisible();
    await expect(panel.getByRole("table")).toHaveCount(0);
    await page
      .locator("aqua-pipeline-funnel")
      .getByRole("link", { name: /: Trajectories$/ })
      .first()
      .click();
    await expect(page).toHaveURL(/#trajectories$/);
    const table = panel.getByRole("table", {
      name: "Trajectories of this investigation",
    });
    await expect(table).toBeVisible();
    await expect(table.getByRole("columnheader")).toHaveText([
      "Trajectory",
      "Outcome",
      "Risk signals",
      "Tokens",
      "Slowest turn",
    ]);
    const bodyRows = table.locator("tbody tr");
    await expect(bodyRows).toHaveCount(Math.min(25, total));

    // The filter keeps the trajectories of one outcome.
    await panel
      .getByRole("radiogroup", { name: "Outcome" })
      .getByRole("radio", { name: "In an insight" })
      .click();
    await expect(bodyRows).toHaveCount(Math.min(25, inInsight.length));
    await expect(bodyRows.locator("td:nth-child(2)")).toHaveText(
      Array.from(
        { length: Math.min(25, inInsight.length) },
        () => "In an insight",
      ),
    );

    // The search reads the IDs; a search without a match offers its way out.
    await panel
      .getByRole("textbox", { name: "Search trajectory IDs" })
      .fill("no-such-trajectory");
    await expect(
      panel.getByText('No trajectory matches "no-such-trajectory".'),
    ).toBeVisible();
    await panel.getByRole("button", { name: "Clear filters" }).click();
    await expect(bodyRows).toHaveCount(Math.min(25, total));

    // A row opens the trajectory, and the trajectory leads back.
    const first = inInsight[0]?.trajectory_id ?? "";
    await panel
      .getByRole("textbox", { name: "Search trajectory IDs" })
      .fill(first);
    await expect(bodyRows).toHaveCount(1);
    await bodyRows.first().getByRole("link").click();
    await expect(page).toHaveURL(
      new RegExp(
        `/investigations/${investigationId}/trajectories/${encodeURIComponent(first)}`,
      ),
    );
    await expect(page.getByRole("heading", { level: 1 })).toContainText(
      "Trajectory",
    );
    await expect(
      page.getByRole("link", { name: "Investigation", exact: true }).first(),
    ).toBeVisible();

    errors.assertClean();
  });
});
