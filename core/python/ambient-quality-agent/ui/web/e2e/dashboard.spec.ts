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

import { expect, test } from "@playwright/test";
import { trackPageErrors } from "./helpers/mock-stack";
import { type DailyApiResponse, resolvePassRateNow } from "./helpers/pass-rate";

interface HealthPayload {
  verdict: "watching" | "overdue" | "never" | "failing" | "disabled";
}

interface InsightsApiResponse {
  insights: Array<{
    insight_id: string;
    label: string;
    refined_label?: string;
    diagnosis?: string;
    status: string;
  }>;
  total: number;
}

interface InsightDetailApiResponse {
  insight: { insight_id: string; label: string };
  occurrences: Array<{
    investigation_id: string;
    evidence_trajectory_ids?: string[];
    trajectory_ids?: string[];
  }>;
}

interface InvestigationsApiResponse {
  investigations: Array<{
    investigation_id: string;
    status: string;
  }>;
}

const VERDICT_LABELS: Record<HealthPayload["verdict"], RegExp> = {
  watching: /Watching/i,
  overdue: /Overdue/i,
  never: /Never run/i,
  failing: /Failing/i,
  disabled: /Paused/i,
};

test.describe("Core dashboard CUJs", () => {
  test("Home renders the summary tiles, the pass rate chart, what is failing now and the Demo data badge", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    const healthRes = await request.get("/api/health");
    expect(healthRes.ok()).toBeTruthy();
    const health = (await healthRes.json()) as HealthPayload;
    expect(health.verdict).toBeTruthy();

    const openTotals = await Promise.all(
      ["NEW", "RECURRING"].map(async (status) => {
        const res = await request.get(
          `/api/insights?status=${status}&pageSize=1`,
        );
        expect(res.ok()).toBeTruthy();
        return ((await res.json()) as InsightsApiResponse).total;
      }),
    );
    const openCount = openTotals.reduce((sum, total) => sum + total, 0);

    // The page reads the days of the automatic investigations once.
    const dailyResponse = page.waitForResponse(
      (res) =>
        res.url().includes("/api/daily") &&
        res.url().includes("trigger=ambient") &&
        res.ok(),
    );
    await page.goto("/");
    const daily = (await (await dailyResponse).json()) as DailyApiResponse;
    const main = page.getByRole("main");

    // Top-level heading and Demo data indicator.
    await expect(
      main.getByRole("heading", { name: "Overview", level: 1 }),
    ).toBeVisible();
    await expect(page.getByText("Demo data", { exact: true })).toBeVisible();

    // The summary tiles: the pass rate of the last days with evaluated trajectories, the
    // open insights, and the monitoring verdict of /api/health.
    const summary = main.getByRole("region", { name: "Monitoring summary" });
    await expect(summary).toBeVisible();
    await expect(summary).toContainText(VERDICT_LABELS[health.verdict]);
    await expect(
      summary.getByRole("link", { name: /Open insights/ }),
    ).toContainText(openCount.toLocaleString("en-US"));
    const expectedRate = resolvePassRateNow(daily.days);
    if (expectedRate !== null) {
      await expect(summary).toContainText(`${Math.round(expectedRate * 100)}%`);
    }

    // The sections under the tiles: the pipeline and the activity chart are
    // on other pages, and "Running now" is on the page only while an
    // investigation runs. The agent of the data set has sub-agents, so the
    // open insights are counted by them beside the chart, and each name
    // opens its insights.
    await expect(
      main
        .getByRole("heading", { level: 2 })
        .filter({ hasNotText: "Running now" }),
    ).toHaveText([
      "Pass rate per day",
      "Open insights by agent",
      "What is failing now",
      "Latest investigations",
    ]);
    // The latest five investigations close the page, with a way to all.
    const latest = main.locator("aqua-section-sheet").filter({
      has: page.getByRole("heading", { name: "Latest investigations" }),
    });
    await expect(latest.locator("tbody tr")).toHaveCount(5);
    await expect(
      latest.getByRole("link", { name: "All investigations" }),
    ).toHaveAttribute("href", /^\/investigations/);
    const subAgents = main.getByRole("list", {
      name: "Open insights by agent",
    });
    await expect(subAgents.getByRole("listitem").first()).toBeVisible();
    await expect(
      subAgents.getByRole("listitem").first().getByRole("link"),
    ).toHaveAttribute("href", /^\/insights\?subagent=/);
    for (const gone of ["Pipeline", "Activity"]) {
      await expect(
        main.getByRole("heading", { name: gone, exact: true }),
      ).toHaveCount(0);
    }

    // The chart is one keyboard stop: the arrow keys move between days and
    // the readout line follows.
    const plot = main.getByRole("listbox", { name: "Pass rate per day" });
    await expect(plot).toBeVisible();
    const readout = main.locator("aqua-rate-line-chart .aqua-chart-readout");
    const atRest = await readout.innerText();
    await plot.focus();
    const newestDay = await readout.innerText();
    expect(newestDay).not.toBe(atRest);
    await page.keyboard.press("ArrowLeft");
    await expect(readout).not.toHaveText(newestDay);
    await expect(plot).toHaveAttribute("aria-activedescendant", /.+/);

    // The same data as a table behind the toggle.
    await main
      .getByRole("button", { name: "View as table: Pass rate per day" })
      .click();
    const chartTable = main.getByRole("table", { name: "Pass rate per day" });
    await expect(chartTable).toBeVisible();
    await expect(chartTable).toHaveClass(/mat-mdc-table/);
    await main
      .getByRole("button", { name: "View as chart: Pass rate per day" })
      .click();
    await expect(plot).toBeVisible();

    // What is failing now: at most five rows, each a link to its insight.
    const failing = main.getByRole("table", { name: "What is failing now" });
    if (openCount > 0) {
      await expect(failing).toBeVisible();
      const rowLinks = failing.locator("tbody tr a.row-link");
      expect(await rowLinks.count()).toBe(Math.min(5, openCount));
      await expect(rowLinks.first()).toHaveAttribute(
        "href",
        /\/insights\/[^/?]+/,
      );
      await expect(
        main.getByRole("link", {
          name: `All ${openCount.toLocaleString("en-US")} open insights`,
        }),
      ).toBeVisible();
    }

    errors.assertClean();
  });

  test("The stalled link of the monitoring tile opens Investigations with the Failed or stalled filter on", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    // One investigation that started two hours ago and never said how far
    // it got: it is stalled whatever the demo runs at this moment. The read
    // of the investigations in flight returns it, on both pages.
    const listRes = await request.get("/api/investigations?pageSize=1");
    expect(listRes.ok()).toBeTruthy();
    const template = (
      (await listRes.json()) as { investigations: Record<string, unknown>[] }
    ).investigations[0];
    expect(template).toBeTruthy();
    const started = new Date(Date.now() - 2 * 3_600_000).toISOString();
    const stalled = {
      ...template,
      investigation_id: "stalled-for-the-test",
      status: "running",
      created_at: started,
      updated_at: started,
      finished_at: null,
      elapsed_seconds: null,
      progress: null,
      error: null,
    };
    await page.route(
      (url) =>
        url.pathname === "/api/investigations" &&
        (url.searchParams.get("status") ?? "").includes("running"),
      (route) =>
        route.fulfill({
          json: { investigations: [stalled], total: 1, next_page_token: null },
        }),
    );

    await page.goto("/");
    const tile = page
      .getByRole("main")
      .getByRole("region", { name: "Monitoring summary" })
      .locator(".tile")
      .filter({ hasText: "Monitoring" });
    const link = tile.getByRole("link", { name: /\bstalled\b/ });
    await expect(link).toBeVisible();
    await link.click();

    // The filter is on, in the URL and in the control, and the table lists
    // the stalled investigation.
    await expect(page).toHaveURL(/\/investigations\?(.*&)?attention=1(&|$)/);
    const main = page.getByRole("main");
    await expect(
      main
        .getByRole("listbox", { name: "Additional filters" })
        .getByRole("option", { name: "Failed or stalled" }),
    ).toHaveAttribute("aria-selected", "true");
    await expect(
      main.getByRole("table").getByRole("row").filter({ hasText: "Stalled" }),
    ).not.toHaveCount(0);

    errors.assertClean();
  });

  test("Agent selector switches agents via ?agent= and preserves selection across navigation", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);

    await page.route("**/api/agents", async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          default_agent_key: "travel_desk_agent",
          agents: [
            {
              agent_key: "travel_desk_agent",
              agent_name: "travel_desk_agent",
              project_id: null,
              default: true,
            },
            {
              agent_key: "billing-proj__billing_agent",
              agent_name: "billing_agent",
              project_id: "billing-proj",
              default: false,
            },
          ],
        }),
      });
    });

    await page.goto("/");

    const switcher = page.getByRole("button", { name: /Switch agent/i });
    await expect(switcher).toBeVisible();
    await switcher.click();

    const agentMenu = page.getByRole("menu");
    await expect(agentMenu).toBeVisible();

    const healthForBilling = page.waitForResponse(
      (res) =>
        res.url().includes("/api/health") &&
        res.url().includes("agent_key=billing-proj__billing_agent") &&
        res.ok(),
    );
    await agentMenu
      .getByRole("menuitemradio", { name: /billing_agent/i })
      .click();
    await healthForBilling;

    await expect(page).toHaveURL(/[?&]agent=billing-proj__billing_agent/);
    await expect(
      page.getByRole("button", {
        name: /Agent: billing_agent.*Switch agent/i,
      }),
    ).toBeVisible();

    // Navigating to another list retains ?agent=.
    await page
      .getByRole("link", { name: /^All [\d,]+ open insights$/ })
      .click();
    await expect(page).toHaveURL(
      /\/insights\?.*agent=billing-proj__billing_agent/,
    );

    // Switching back to the default agent drops ?agent= from the URL.
    await page.getByRole("button", { name: /Switch agent/i }).click();
    await page
      .getByRole("menu")
      .getByRole("menuitemradio", { name: /travel_desk_agent/i })
      .click();
    await expect(page).toHaveURL(/\/insights$/);

    errors.assertClean();
  });

  test("Insights list filters, searches, opens detail with Copy/Diagnose, and /v2/insights/:id 308-redirects", async ({
    page,
    context,
    request,
  }) => {
    const errors = trackPageErrors(page);
    await context.grantPermissions(["clipboard-read", "clipboard-write"]);

    await page.goto("/insights");

    // The page lists what is open now: no status tabs. The rows are grouped
    // by state, and by sub-agent through the toggle, which writes the URL.
    const main = page.getByRole("main");
    await expect(main.locator("a.row-link").first()).toBeVisible();
    await expect(page.getByRole("radiogroup", { name: "Status" })).toHaveCount(
      0,
    );
    const groupBy = page.getByRole("radiogroup", { name: "Group by" });
    await expect(groupBy).toBeVisible();
    await expect(
      groupBy.getByRole("radio", { name: "State", exact: true }),
    ).toHaveAttribute("aria-checked", "true");

    await groupBy
      .getByRole("radio", { name: "Sub-agent", exact: true })
      .click();
    await expect(page).toHaveURL(/[?&]group=agent/);
    await expect(
      groupBy.getByRole("radio", { name: "Sub-agent", exact: true }),
    ).toHaveAttribute("aria-checked", "true");
    await groupBy.getByRole("radio", { name: "State", exact: true }).click();
    await expect(page).toHaveURL(/\/insights$/);

    // The chip keeps the insights that are not diagnosed yet.
    const notDiagnosed = page.getByRole("option", { name: "Not diagnosed" });
    await notDiagnosed.click();
    await expect(page).toHaveURL(/[?&]hasRootCause=false/);
    await expect(notDiagnosed).toHaveAttribute("aria-selected", "true");
    await notDiagnosed.click();
    await expect(page).toHaveURL(/\/insights$/);

    // A bookmarked link with retired parameters opens the Resolved panel.
    await page.goto("/insights?status=resolved&sort=recent");
    await expect(page).toHaveURL(/\/insights$/);
    await expect(
      main.getByRole("button", { name: /^Resolved/ }),
    ).toHaveAttribute("aria-expanded", "true");
    await expect(main.locator("a.row-link").first()).toBeVisible();

    // Search insights through the Search dialog.
    await page.getByRole("button", { name: "Search" }).click();
    const searchInput = page.getByPlaceholder(
      /Search, or paste an insight or investigation ID/i,
    );
    await expect(searchInput).toBeVisible();
    await searchInput.fill("file_expense");
    const resultsList = page.getByRole("listbox", {
      name: "Search results",
    });
    await expect(
      resultsList.getByRole("option", { name: /file_expense/i }).first(),
    ).toBeVisible();
    await page.keyboard.press("Escape");

    // Open the first insight detail page.
    const firstInsightLink = main.locator("a.row-link").first();
    const href = await firstInsightLink.getAttribute("href");
    expect(href).toMatch(/^\/insights\/[^/?#]+/);
    const insightId = (href ?? "").replace(/^\/insights\//, "").split("?")[0];

    await firstInsightLink.click();
    await expect(page).toHaveURL(new RegExp(`/insights/${insightId}`));

    // The page of the insight: why, its impact per day, and what it looks like.
    await expect(main.getByRole("heading", { level: 1 })).toBeVisible();
    // The first insight of the list follows what the investigations of the
    // demo have found by now: only an insight with a text of an
    // investigation has "What went wrong", and only one whose chart holds
    // a day with a deployment has the table of deployments.
    const optionalHeadings = [
      "What went wrong",
      "Before and after a deployment",
    ];
    await expect
      .poll(async () =>
        (await main.getByRole("heading", { level: 2 }).allTextContents())
          .map((text) => text.trim())
          .filter((text) => !optionalHeadings.includes(text)),
      )
      .toEqual(["Diagnosis", "Impact per day", "Evidence"]);
    await expect(main.getByText("Latest occurrence")).toHaveCount(0);
    // One action of the block: "Diagnose in chat", or "Diagnose again" for
    // an insight that has a diagnosis.
    await expect(
      main.getByRole("button", { name: /Diagnose (in chat|again)/i }),
    ).toHaveCount(1);

    const copyButton = page.getByRole("button", {
      name: /Copy as bug report/i,
    });
    await expect(copyButton).toBeVisible();
    await copyButton.click();
    await expect(page.getByRole("button", { name: /Copied/i })).toBeVisible();

    const clipboardText = await page.evaluate(() =>
      navigator.clipboard.readText(),
    );
    expect(clipboardText).toContain("# [Bug report]");
    expect(clipboardText).toContain("**Observed agent:**");
    expect(clipboardText).toContain("**State:**");
    expect(clipboardText).toContain("**Link:**");
    expect(clipboardText).toContain(`/insights/${insightId}`);
    expect(clipboardText).toContain("## Diagnosis");

    // /v2/insights/:id returns HTTP 308 permanently redirecting to /insights/:id.
    const redirectRes = await request.get(`/v2/insights/${insightId}`, {
      maxRedirects: 0,
    });
    expect(redirectRes.status()).toBe(308);
    expect(redirectRes.headers()["location"]).toBe(`/insights/${insightId}`);

    await page.goto(`/v2/insights/${insightId}`);
    await expect(page).toHaveURL(new RegExp(`/insights/${insightId}$`));
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible();

    errors.assertClean();
  });

  test("Insights merge and dismiss controls work cleanly", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    // Pick three page-1 insights that do not carry the ATIF run-42 fixture so
    // trajectory tests continue to find run-42 intact.
    const listRes = await request.get(
      "/api/insights?pageSize=10&orderBy=impact",
    );
    expect(listRes.ok()).toBeTruthy();
    const listBody = (await listRes.json()) as InsightsApiResponse;
    expect(listBody.insights.length).toBeGreaterThanOrEqual(4);

    // The page lists open insights: a resolved one has no row to pick.
    const openInsights = listBody.insights.filter(
      (insight) => insight.status === "NEW" || insight.status === "RECURRING",
    );
    const safeInsights: InsightsApiResponse["insights"] = [];
    for (const candidate of [...openInsights].reverse()) {
      const detailRes = await request.get(
        `/api/insights/${encodeURIComponent(candidate.insight_id)}`,
      );
      const detail = (await detailRes.json()) as InsightDetailApiResponse;
      const carriesRun42 = (detail.occurrences ?? []).some((occ) =>
        [
          ...(occ.trajectory_ids ?? []),
          ...(occ.evidence_trajectory_ids ?? []),
        ].includes("run-42"),
      );
      if (!carriesRun42) {
        safeInsights.push(candidate);
      }
      if (safeInsights.length === 3) break;
    }
    expect(safeInsights.length).toBe(3);
    const [mergeTarget, mergeDuplicate, dismissTarget] = safeInsights;

    await page.goto("/insights");
    await expect(
      page.getByRole("button", { name: /Merge duplicates/i }),
    ).toBeVisible();

    // Enter merge mode and verify cancel resets cleanly.
    await page.getByRole("button", { name: /Merge duplicates/i }).click();
    const mergeRegion = page.getByRole("region", {
      name: "Merge duplicate insights",
    });
    await expect(mergeRegion).toBeVisible();
    await mergeRegion
      .getByRole("button", { name: "Cancel", exact: true })
      .click();
    await expect(mergeRegion).toBeHidden();

    // Re-enter merge mode, select two insights, and keep mergeTarget.
    await page.getByRole("button", { name: /Merge duplicates/i }).click();
    await expect(mergeRegion).toBeVisible();

    // A row names its insight by the refined label, else the label; the
    // merge bar names the diagnosis that survives.
    const rowLabel = (insight: InsightsApiResponse["insights"][number]) =>
      insight.refined_label || insight.label;
    const targetLabel = mergeTarget.diagnosis || mergeTarget.label;
    await page
      .getByRole("checkbox", {
        name: `Select insight: ${rowLabel(mergeTarget)}`,
        exact: true,
      })
      .check();
    await page
      .getByRole("checkbox", {
        name: `Select insight: ${rowLabel(mergeDuplicate)}`,
        exact: true,
      })
      .check();

    const keepTargetButton = mergeRegion.getByRole("button", {
      name: new RegExp(`Keep:.*${escapeRegex(targetLabel.slice(0, 40))}`),
    });
    await expect(keepTargetButton).toBeEnabled();

    const mergeResponse = page.waitForResponse(
      (res) =>
        res.request().method() === "POST" &&
        res
          .url()
          .includes(`/api/insights/${mergeDuplicate.insight_id}/merge`) &&
        res.ok(),
    );
    await keepTargetButton.click();
    await mergeResponse;
    await expect(mergeRegion).toBeHidden();

    // Dismiss one non-run-42 insight via the inline row action button and verify the mutation succeeds.
    const dismissButton = page.getByRole("button", {
      name: `Dismiss insight: ${rowLabel(dismissTarget)}`,
      exact: true,
    });
    await expect(dismissButton).toBeVisible();

    const dismissResponse = page.waitForResponse(
      (res) =>
        res.request().method() === "POST" &&
        res
          .url()
          .includes(`/api/insights/${dismissTarget.insight_id}/dismiss`) &&
        res.ok(),
    );
    await dismissButton.click();
    await dismissResponse;
    await expect(dismissButton).toBeHidden();

    errors.assertClean();
  });

  test("Investigations list, the page of one investigation, and Run investigation button work", async ({
    page,
    request,
  }) => {
    const errors = trackPageErrors(page);

    const invRes = await request.get("/api/investigations");
    expect(invRes.ok()).toBeTruthy();
    const invBody = (await invRes.json()) as InvestigationsApiResponse;
    const doneRun = [...invBody.investigations]
      .reverse()
      .find((r) => r.status === "done");
    expect(doneRun).toBeTruthy();

    await page.goto("/investigations");
    await expect(
      page.getByRole("heading", { name: "Investigations", level: 1 }),
    ).toBeVisible();
    await expect(
      page.getByRole("heading", { name: "Investigations per day", level: 2 }),
    ).toBeVisible();
    await expect(
      page.getByRole("heading", { name: "Pipeline", level: 2 }),
    ).toBeVisible();
    await expect(page.getByRole("heading", { name: /Totals/i })).toHaveCount(0);
    await expect(
      page.getByRole("heading", { name: "Evaluated trajectories per day" }),
    ).toHaveCount(0);
    const filters = page.getByRole("listbox", { name: "Additional filters" });
    await expect(
      filters.getByRole("option", { name: "Failed or stalled" }),
    ).toBeVisible();

    const table = page.getByRole("table");
    await expect(table).toBeVisible();
    const allRowCount = await table.getByRole("row").count();
    expect(allRowCount).toBeGreaterThan(1);

    // The trigger switch and the filter chips are URL state.
    const triggerGroup = page.getByRole("radiogroup", { name: "Trigger" });
    await triggerGroup.getByRole("radio", { name: "Scheduled" }).click();
    await expect(page).toHaveURL(/[?&]trigger=scheduled/);
    await triggerGroup.getByRole("radio", { name: "All", exact: true }).click();
    await expect(page).not.toHaveURL(/trigger=/);

    const needsAttention = filters.getByRole("option", {
      name: "Failed or stalled",
    });
    await needsAttention.click();
    await expect(page).toHaveURL(/[?&]attention=1/);
    await needsAttention.click();
    await expect(page).not.toHaveURL(/attention=/);

    // Open a completed investigation: what it saw and which metric fails
    // most, with the details in three closed panels.
    await page.goto(`/investigations/${doneRun?.investigation_id}`);
    await expect(
      page.getByRole("heading", {
        name: new RegExp(`Investigation ${doneRun?.investigation_id}`),
        level: 1,
      }),
    ).toBeVisible();
    const main = page.getByRole("main");
    await expect(main.locator("aqua-pipeline-funnel")).toBeVisible();
    await expect(
      main.getByRole("heading", {
        name: "Insights seen in this investigation",
        level: 2,
      }),
    ).toBeVisible();
    await expect(
      main.getByRole("heading", { name: "Metrics", level: 2 }),
    ).toBeVisible();
    for (const panel of [
      "Counters by stage",
      "Warnings",
      "Raw investigation",
    ]) {
      await expect(
        main.getByRole("button", { name: new RegExp(`^${panel}`) }),
      ).toHaveAttribute("aria-expanded", "false");
    }
    for (const gone of [
      "Investigation counters",
      "Workflow narrative",
      "Step ledger",
    ]) {
      await expect(main.getByRole("heading", { name: gone })).toHaveCount(0);
    }

    // A panel opens in place and holds its content.
    await main.getByRole("button", { name: /^Counters by stage/ }).click();
    await expect(
      main.getByRole("heading", { name: "Evaluation", level: 3 }),
    ).toBeVisible();

    // Return to /investigations and click Run investigation.
    await main
      .getByRole("link", { name: "Investigations", exact: true })
      .click();
    await expect(page).toHaveURL(/\/investigations$/);

    const runButton = page.getByRole("button", { name: "Run investigation" });
    await expect(runButton).toBeEnabled({ timeout: 15_000 });

    const scheduleRes = page.waitForResponse(
      (res) =>
        res.request().method() === "POST" &&
        res.url().endsWith("/api/investigations") &&
        res.ok(),
    );
    await runButton.click();
    const scheduled = await scheduleRes;
    const scheduledBody = (await scheduled.json()) as {
      investigation?: { investigation_id?: string };
      ok?: boolean;
    };
    expect(
      Boolean(
        scheduledBody.investigation?.investigation_id || scheduledBody.ok,
      ),
    ).toBeTruthy();

    // The button keeps its name while that investigation runs, and the
    // Overview lists it under the tiles with its way to cancel.
    await expect(runButton).toBeEnabled();
    await page.goto("/");
    const running = page
      .getByRole("main")
      .getByRole("region", { name: "Investigations in progress" });
    await expect(running).toBeVisible();
    await expect(
      page.getByRole("main").getByRole("heading", { name: "Running now" }),
    ).toBeVisible();
    await expect(
      running.getByRole("button", { name: "Cancel" }).first(),
    ).toBeVisible();
    await expect(
      page.getByRole("button", { name: "Run investigation" }),
    ).toBeEnabled();

    errors.assertClean();
  });

  test("Theme toggle switches between dark and light themes and persists across reload", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);

    await page.goto("/");
    const appearanceBtn = page.getByRole("button", {
      name: "Appearance settings",
    });
    await expect(appearanceBtn).toBeVisible();
    await appearanceBtn.click();

    const darkBtn = page.getByRole("menuitemradio", { name: "Dark theme" });
    const lightBtn = page.getByRole("menuitemradio", { name: "Light theme" });
    const systemBtn = page.getByRole("menuitemradio", { name: "System theme" });

    // Switch to dark theme and verify computed background color changes.
    await darkBtn.click();
    await expect
      .poll(() =>
        page.evaluate(() => ({
          attr: document.documentElement.getAttribute("data-theme"),
          bg: getComputedStyle(document.body).backgroundColor,
        })),
      )
      .toEqual({ attr: "dark", bg: "rgb(17, 17, 17)" });

    // Reload with dark theme selected and confirm persistence + rendered color.
    await page.reload();
    await expect
      .poll(() =>
        page.evaluate(() => ({
          attr: document.documentElement.getAttribute("data-theme"),
          bg: getComputedStyle(document.body).backgroundColor,
        })),
      )
      .toEqual({ attr: "dark", bg: "rgb(17, 17, 17)" });
    await page.getByRole("button", { name: "Appearance settings" }).click();
    await expect(darkBtn).toHaveAttribute("aria-checked", "true");

    // Switch to light theme and confirm computed background switches back.
    await lightBtn.click();
    await expect
      .poll(() =>
        page.evaluate(() => ({
          attr: document.documentElement.getAttribute("data-theme"),
          bg: getComputedStyle(document.body).backgroundColor,
        })),
      )
      .toEqual({ attr: "light", bg: "rgb(252, 251, 250)" });
    await page.getByRole("button", { name: "Appearance settings" }).click();
    await expect(lightBtn).toHaveAttribute("aria-checked", "true");

    // Restore system default.
    await systemBtn.click();
    await page.getByRole("button", { name: "Appearance settings" }).click();
    await expect(systemBtn).toHaveAttribute("aria-checked", "true");

    errors.assertClean();
  });
});

function escapeRegex(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}
